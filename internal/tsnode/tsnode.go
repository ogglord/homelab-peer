// Package tsnode is the hub's own tailnet node: it brings a tsnet node up
// with the hub's OAuth client, serves the agent operations on it, and
// identifies each caller by WhoIs and its peer capability. It is apart from
// internal/peer so nothing else links tailscale.com.
package tsnode

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ogglord/homelab-peer/internal/peer"
	"github.com/ogglord/homelab-peer/internal/peerdata"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
)

// NodeConfig is the hub's tailnet node.
type NodeConfig struct {
	Hostname string
	Tag      string
	StateDir string
	Port     int // plain-HTTP port of the agent operations, on the node only
	WGPort   int // WireGuard UDP port
}

// upWait bounds each wait for the node to reach running before its state is
// reported; while the node stays stuck, reportNotUp runs again every upWait.
const upWait = 60 * time.Second

// statusClient is the slice of *local.Client used to inspect the node's
// backend state and saved profile while waiting to come up.
type statusClient interface {
	StatusWithoutPeers(context.Context) (*ipnstate.Status, error)
	ProfileStatus(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error)
}

// ReadClientSecret reads the OAuth client secret. ok is false, with no
// error, when the path is empty, the file is absent, or it holds an empty or
// placeholder value: the hub then stays disabled.
func ReadClientSecret(path string) (secret string, ok bool, err error) {
	if path == "" {
		return "", false, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	s := strings.TrimSpace(string(raw))
	if s == "" || strings.Contains(s, "PLACEHOLDER") {
		return "", false, nil
	}
	return s, true, nil
}

// Node is the hub's own tailnet node serving AgentHandler.
type Node struct {
	cfg    NodeConfig
	secret string
	svc    *peer.Service
	log    *slog.Logger
	lc     atomic.Pointer[local.Client]
}

// NewNode prepares the node; Run brings it up.
func NewNode(cfg NodeConfig, clientSecret string, svc *peer.Service, log *slog.Logger) *Node {
	return &Node{cfg: cfg, secret: clientSecret, svc: svc, log: log}
}

// Run brings the node up and serves the agent operations on it until ctx
// ends. Problems are logged and shown in the hub state; Run returns when
// the node cannot serve, and the hub process exits for systemd to restart
// it.
func (n *Node) Run(ctx context.Context) {
	srv := &tsnet.Server{
		Dir:      n.cfg.StateDir,
		Hostname: n.cfg.Hostname,
		// A durable, pre-approved node: the OAuth resolver defaults to
		// ephemeral nodes.
		ClientSecret:  n.secret + "?ephemeral=false&preauthorized=true",
		AdvertiseTags: []string{n.cfg.Tag},
		Port:          uint16(n.cfg.WGPort),
		UserLogf:      func(format string, a ...any) { logUser(n.log, format, a...) },
	}
	defer srv.Close()

	n.svc.SetState(peer.StateStarting, "", nil)
	lc, err := srv.LocalClient()
	if err != nil {
		n.fail("start tailnet node", err)
		return
	}
	n.lc.Store(lc)

	st, err := n.waitUntilUp(ctx, srv.Up, lc, upWait)
	if err != nil {
		if ctx.Err() == nil {
			n.fail("bring tailnet node up", err)
		}
		return
	}

	ln, err := srv.Listen("tcp", fmt.Sprintf(":%d", n.cfg.Port))
	if err != nil {
		n.fail("listen on tailnet node", err)
		return
	}
	ips := make([]string, 0, len(st.TailscaleIPs))
	for _, ip := range st.TailscaleIPs {
		ips = append(ips, ip.String())
	}
	n.svc.SetState(peer.StateRunning, "", ips)
	n.logListening(ctx, lc, st, ips)

	hs := &http.Server{
		Handler:           peer.AgentHandler(n.svc, tsnetIdentity{n}, n.log),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      0, // the push stream is long-lived
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		n.fail("serve peer hub", err)
	}
}

// waitUntilUp waits for the node to reach running, reporting its backend
// state and saved tailnet every wait interval while it remains stuck.
func (n *Node) waitUntilUp(ctx context.Context, up func(context.Context) (*ipnstate.Status, error), lc statusClient, wait time.Duration) (*ipnstate.Status, error) {
	for {
		upCtx, cancel := context.WithTimeout(ctx, wait)
		st, err := up(upCtx)
		cancel()
		if err == nil {
			return st, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		n.reportNotUp(ctx, lc, err)
		if !errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
	}
}

// logListening logs the tailnet, node name, IPs and port once the node is up.
func (n *Node) logListening(ctx context.Context, lc statusClient, st *ipnstate.Status, ips []string) {
	tailnet := tailnetFromStatus(st)
	if tailnet == "" && lc != nil {
		tailnet = savedTailnet(ctx, lc)
	}
	node := nodeNameFromStatus(st, n.cfg.Hostname)
	attrs := make([]any, 0, 8)
	if tailnet != "" {
		attrs = append(attrs, "tailnet", tailnet)
	}
	attrs = append(attrs, "node", node, "ips", ips, "port", n.cfg.Port)
	n.log.Info("peer hub listening", attrs...)
}

// reportNotUp records why the node is not running after a bounded wait.
func (n *Node) reportNotUp(ctx context.Context, lc statusClient, upErr error) {
	state, detail := peer.StateStarting, "tailnet node not running yet"
	backendState := "unknown"
	var tailnet string

	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if lc != nil {
		if st, err := lc.StatusWithoutPeers(sctx); err == nil && st != nil {
			if st.BackendState != "" {
				backendState = st.BackendState
			}
			tailnet = tailnetFromStatus(st)
			switch st.BackendState {
			case "NeedsLogin", "NeedsMachineAuth":
				state, detail = peer.StateUnauthorized, "tailnet node is not authorised ("+st.BackendState+")"
			default:
				if st.BackendState != "" {
					detail = "tailnet node not running yet (" + st.BackendState + ")"
				}
			}
		}
		if tailnet == "" {
			tailnet = savedTailnet(sctx, lc)
		}
	}

	attrs := []any{"state", state, "backend_state", backendState}
	if tailnet != "" {
		attrs = append(attrs, "tailnet", tailnet)
	}
	attrs = append(attrs, "error", upErr)
	n.log.Warn("peer hub node not running", attrs...)
	if n.svc != nil {
		n.svc.SetState(state, detail, nil)
	}
}

func savedTailnet(ctx context.Context, lc statusClient) string {
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cur, all, err := lc.ProfileStatus(pctx)
	if err != nil {
		return ""
	}
	return tailnetFromProfiles(cur, all)
}

func tailnetFromStatus(st *ipnstate.Status) string {
	if st == nil {
		return ""
	}
	if st.CurrentTailnet != nil {
		if st.CurrentTailnet.Name != "" {
			return st.CurrentTailnet.Name
		}
		if st.CurrentTailnet.MagicDNSSuffix != "" {
			return st.CurrentTailnet.MagicDNSSuffix
		}
	}
	return st.MagicDNSSuffix
}

func tailnetFromProfiles(current ipn.LoginProfile, all []ipn.LoginProfile) string {
	if t := tailnetFromProfile(current); t != "" {
		return t
	}
	for _, p := range all {
		if t := tailnetFromProfile(p); t != "" {
			return t
		}
	}
	return ""
}

func tailnetFromProfile(p ipn.LoginProfile) string {
	if p.NetworkProfile.DomainName != "" {
		return p.NetworkProfile.DomainName
	}
	if p.NetworkProfile.MagicDNSName != "" {
		return p.NetworkProfile.MagicDNSName
	}
	return p.NetworkProfile.DisplayName
}

func nodeNameFromStatus(st *ipnstate.Status, fallback string) string {
	if st != nil && st.Self != nil {
		if dns := strings.TrimSuffix(st.Self.DNSName, "."); dns != "" {
			return dns
		}
		if st.Self.HostName != "" {
			return st.Self.HostName
		}
	}
	return fallback
}

// logUser forwards tsnet's UserLogf messages to log, dropping lines that
// contain URLs or Tailscale keys so login URLs, auth keys and client secrets
// are never logged.
func logUser(log *slog.Logger, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if containsSensitiveLog(msg) {
		return
	}
	log.Info(msg)
}

func containsSensitiveLog(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "http://") ||
		strings.Contains(lower, "https://") ||
		strings.Contains(lower, "tskey-")
}

func (n *Node) fail(what string, err error) {
	n.log.Error("peer hub stopped", "step", what, "error", err)
	n.svc.SetState(peer.StateError, what+" failed", nil)
}

// tsnetIdentity identifies a caller with WhoIs on the node's local client.
type tsnetIdentity struct{ n *Node }

func (t tsnetIdentity) Identify(ctx context.Context, remoteAddr string) (peer.Caller, error) {
	lc := t.n.lc.Load()
	if lc == nil {
		return peer.Caller{}, peer.ErrUnknownCaller
	}
	who, err := lc.WhoIs(ctx, remoteAddr)
	if err != nil {
		return peer.Caller{}, fmt.Errorf("%w: %w", peer.ErrUnknownCaller, err)
	}
	return callerFromWhoIs(who)
}

// callerFromWhoIs maps a WhoIs answer to the caller it names.
func callerFromWhoIs(who *apitype.WhoIsResponse) (peer.Caller, error) {
	if who == nil || who.Node == nil {
		return peer.Caller{}, peer.ErrUnknownCaller
	}
	entries, err := tailcfg.UnmarshalCapJSON[peer.CapEntry](who.CapMap, peer.CapName)
	if err != nil {
		return peer.Caller{}, fmt.Errorf("%w: %w", peer.ErrNoCapability, err)
	}
	c, err := peer.CallerFromCaps(peerdata.HostName(who.Node.ComputedName, who.Node.Name), entries)
	if err == nil && !who.Node.IsTagged() && who.UserProfile != nil {
		c.User = who.UserProfile.LoginName
	}
	return c, err
}
