package peerclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ogglord/homelab-peer/internal/peerdata"
)

var (
	tailnetIPv4Prefix = netip.MustParsePrefix("100.64.0.0/10")
	tailnetIPv6Prefix = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// IsTailnetIP reports whether raw is a Tailscale IPv4 (CGNAT) or IPv6 (ULA) address.
func IsTailnetIP(raw string) bool {
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return tailnetIPv4Prefix.Contains(addr) || tailnetIPv6Prefix.Contains(addr)
}

func unixClient(socket string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}
}

// DataAddrFromSocket queries a local tailscaled unix socket's LocalAPI
// (GET /localapi/v0/status) and returns Self.TailscaleIPs' first IPv4 address.
// Returns "" on any error or when no IPv4 address is reported.
func DataAddrFromSocket(ctx context.Context, socket string) string {
	if socket == "" {
		return ""
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	hc := unixClient(socket)
	defer hc.CloseIdleConnections()
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/status", nil)
	if err != nil {
		return ""
	}
	resp, err := hc.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var status struct {
		Self struct {
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}
	if json.NewDecoder(resp.Body).Decode(&status) != nil {
		return ""
	}
	for _, raw := range status.Self.TailscaleIPs {
		if addr, err := netip.ParseAddr(raw); err == nil && addr.Is4() {
			return addr.String()
		}
	}
	return ""
}

// LocalWhoIs queries the local tailscaled (LocalAPI unix socket on Linux, or
// `tailscale whois --json` on macOS) for addr and returns the resolved node
// name. When socket is non-empty, that unix socket is used directly.
func LocalWhoIs(ctx context.Context, socket, addr string) (string, error) {
	w, err := whoIs(ctx, socket, addr)
	return w.Node, err
}

// whoIsAnswer is what the data port needs from a WhoIs answer: the node, its
// tailnet addresses and the peer capability entries the policy gives it
// towards this host.
type whoIsAnswer struct {
	Node      string
	Addresses []netip.Prefix
	Caps      []peerdata.CapEntry
}

// errUnknownPeer is a WhoIs for an address that is no tailnet node.
var errUnknownPeer = errors.New("not a tailnet node")

// whoIs asks the local tailscaled who addr (ip or ip:port) is.
func whoIs(ctx context.Context, socket, addr string) (whoIsAnswer, error) {
	if addr == "" {
		return whoIsAnswer{}, errors.New("address is empty")
	}
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if socket != "" {
		return whoIsSocket(tctx, socket, addr)
	}
	if runtime.GOOS == "darwin" {
		return whoIsCLI(tctx, addr)
	}
	for _, s := range []string{"/run/tailscale/tailscaled.sock", "/var/run/tailscale/tailscaled.sock"} {
		if _, err := os.Stat(s); err != nil {
			continue
		}
		return whoIsSocket(tctx, s, addr)
	}
	return whoIsAnswer{}, errors.New("tailscaled socket not found")
}

func whoIsSocket(ctx context.Context, socket, addr string) (whoIsAnswer, error) {
	hc := unixClient(socket)
	defer hc.CloseIdleConnections()
	// proto=tcp: a userspace tailscaled also maps the UDP it forwards, and a
	// local process could connect over TCP from such a port.
	u := "http://local-tailscaled.sock/localapi/v0/whois?proto=tcp&addr=" + url.QueryEscape(addr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return whoIsAnswer{}, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return whoIsAnswer{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return whoIsAnswer{}, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return whoIsAnswer{}, errUnknownPeer
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return whoIsAnswer{}, fmt.Errorf("localapi whois %d: %s", resp.StatusCode, msg)
	}
	return parseWhoIs(body)
}

func whoIsCLI(ctx context.Context, addr string) (whoIsAnswer, error) {
	out, err := exec.CommandContext(ctx, "tailscale", "whois", "--json", addr).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			msg := strings.TrimSpace(string(ee.Stderr))
			if strings.Contains(msg, "not found") || strings.Contains(msg, "no match") {
				return whoIsAnswer{}, errUnknownPeer
			}
			if msg != "" {
				return whoIsAnswer{}, fmt.Errorf("tailscale whois: %s", msg)
			}
		}
		return whoIsAnswer{}, fmt.Errorf("tailscale whois: %w", err)
	}
	return parseWhoIs(out)
}

func parseWhoIs(raw []byte) (whoIsAnswer, error) {
	var res struct {
		Node *struct {
			ComputedName string   `json:"ComputedName"`
			Name         string   `json:"Name"`
			Addresses    []string `json:"Addresses"`
		} `json:"Node"`
		CapMap map[string][]json.RawMessage `json:"CapMap"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return whoIsAnswer{}, fmt.Errorf("decode whois: %w", err)
	}
	if res.Node == nil {
		return whoIsAnswer{}, errUnknownPeer
	}
	var w whoIsAnswer
	w.Node = strings.TrimSuffix(res.Node.ComputedName, ".")
	if w.Node == "" {
		w.Node = strings.TrimSuffix(res.Node.Name, ".")
	}
	if w.Node == "" {
		return whoIsAnswer{}, errors.New("whois returned empty node name")
	}
	for _, a := range res.Node.Addresses {
		if p, err := netip.ParsePrefix(a); err == nil {
			w.Addresses = append(w.Addresses, p)
		}
	}
	for _, raw := range res.CapMap[peerdata.CapName] {
		var e peerdata.CapEntry
		if err := json.Unmarshal(raw, &e); err != nil {
			return whoIsAnswer{}, fmt.Errorf("decode %s: %w", peerdata.CapName, err)
		}
		w.Caps = append(w.Caps, e)
	}
	return w, nil
}

// sender is the one place the data plane decides from the policy who may push
// here: the peer host the node pushes as, or an error when it may not. Keep
// every capability check here, so a change of the policy model stays local.
func (w whoIsAnswer) sender() (string, error) {
	host, kinds, err := peerdata.Combine(w.Caps)
	if err != nil {
		return "", err
	}
	if !slices.Contains(kinds, peerdata.KindDeliver) {
		return "", fmt.Errorf("%s gives %s no %q kind", peerdata.CapName, w.Node, peerdata.KindDeliver)
	}
	return host, nil
}

// owns reports whether ip is one of the node's tailnet addresses.
func (w whoIsAnswer) owns(ip string) bool {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range w.Addresses {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
