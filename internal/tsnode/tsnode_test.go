package tsnode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/peer"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
)

func TestCallerFromWhoIs(t *testing.T) {
	t.Parallel()
	caps := func(raw ...string) tailcfg.PeerCapMap {
		vals := make([]tailcfg.RawMessage, 0, len(raw))
		for _, r := range raw {
			vals = append(vals, tailcfg.RawMessage(r))
		}
		return tailcfg.PeerCapMap{peer.CapName: vals}
	}
	grant := `{"role":"limited"}`
	for _, tc := range []struct {
		name     string
		who      *apitype.WhoIsResponse
		wantErr  error
		wantNode string
	}{
		{name: "nil response", who: nil, wantErr: peer.ErrUnknownCaller},
		{name: "nil node", who: &apitype.WhoIsResponse{CapMap: caps(grant)}, wantErr: peer.ErrUnknownCaller},
		{name: "malformed cap", who: &apitype.WhoIsResponse{
			Node:   &tailcfg.Node{ComputedName: "laptop"},
			CapMap: caps(`{"host":`),
		}, wantErr: peer.ErrNoCapability},
		{name: "grants give different roles", who: &apitype.WhoIsResponse{
			Node:   &tailcfg.Node{ComputedName: "laptop"},
			CapMap: caps(grant, `{"role":"trusted"}`),
		}, wantErr: peer.ErrNoCapability},
		{name: "legacy grant", who: &apitype.WhoIsResponse{
			Node:   &tailcfg.Node{ComputedName: "laptop"},
			CapMap: caps(`{"host":"laptop","kinds":["status"]}`),
		}, wantErr: peer.ErrNoCapability},
		{name: "valid grant", who: &apitype.WhoIsResponse{
			Node:   &tailcfg.Node{ComputedName: "laptop", Name: "laptop.tail1234.ts.net."},
			CapMap: caps(grant),
		}, wantNode: "laptop"},
		{name: "empty computed name falls back to name", who: &apitype.WhoIsResponse{
			Node:   &tailcfg.Node{Name: "laptop.tail1234.ts.net."},
			CapMap: caps(grant),
		}, wantNode: "laptop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := callerFromWhoIs(tc.who)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.Node != tc.wantNode || c.Host != "laptop" || c.Role != "limited" {
				t.Fatalf("caller = %+v", c)
			}
		})
	}
}

// A role entry: the node speaks for its machine name, and an untagged node
// carries its user's login.
func TestCallerFromWhoIsRole(t *testing.T) {
	t.Parallel()
	caps := tailcfg.PeerCapMap{peer.CapName: {`{"role":"trusted"}`}}
	user := &tailcfg.UserProfile{LoginName: "owner@github"}
	c, err := callerFromWhoIs(&apitype.WhoIsResponse{
		Node: &tailcfg.Node{ComputedName: "macbook"}, UserProfile: user, CapMap: caps,
	})
	if err != nil || c.Host != "macbook" || c.Role != "trusted" || c.User != "owner@github" {
		t.Fatalf("untagged caller = %+v, %v", c, err)
	}
	c, err = callerFromWhoIs(&apitype.WhoIsResponse{
		Node:        &tailcfg.Node{ComputedName: "homeassistant", Tags: []string{"tag:peer-limited"}},
		UserProfile: &tailcfg.UserProfile{LoginName: "tagged-devices"},
		CapMap:      tailcfg.PeerCapMap{peer.CapName: {`{"role":"limited"}`}},
	})
	if err != nil || c.Host != "homeassistant" || c.Role != "limited" || c.User != "" {
		t.Fatalf("tagged caller = %+v, %v", c, err)
	}
	if _, err := callerFromWhoIs(&apitype.WhoIsResponse{
		Node:   &tailcfg.Node{ComputedName: "x"},
		CapMap: tailcfg.PeerCapMap{peer.CapName: {`{"role":"trusted"}`, `{"role":"limited"}`}},
	}); !errors.Is(err, peer.ErrNoCapability) {
		t.Fatalf("two roles: %v", err)
	}
}

func TestReadClientSecretTreatsAbsentAndPlaceholderAsDisabled(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, v string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, p := range map[string]string{
		"empty path":       "",
		"absent file":      filepath.Join(dir, "missing"),
		"empty value":      write("empty", " \n"),
		"placeholder":      write("placeholder", "PLACEHOLDER\n"),
		"placeholder mark": write("placeholder-mark", "PLACEHOLDER_SET_ME\n"),
	} {
		if s, ok, err := ReadClientSecret(p); ok || err != nil || s != "" {
			t.Errorf("%s: (%q, %v, %v), want disabled without error", name, s, ok, err)
		}
	}
	if s, ok, err := ReadClientSecret(write("real", "tskey-client-abc\n")); !ok || err != nil || s != "tskey-client-abc" {
		t.Errorf("real secret: (%q, %v, %v)", s, ok, err)
	}
}

type fakeStatusClient struct {
	st      *ipnstate.Status
	stErr   error
	current ipn.LoginProfile
	all     []ipn.LoginProfile
	profErr error
}

func (f fakeStatusClient) StatusWithoutPeers(context.Context) (*ipnstate.Status, error) {
	return f.st, f.stErr
}

func (f fakeStatusClient) ProfileStatus(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
	return f.current, f.all, f.profErr
}

func newTestLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil)).With("component", "peer")
}

func TestLogListeningIncludesTailnetNodeIPsAndPort(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	n := NewNode(NodeConfig{Hostname: "homelab-hub", Port: 7790}, "tskey-client-supersecret", nil, newTestLogger(&buf))
	st := &ipnstate.Status{
		BackendState: "Running",
		AuthURL:      "https://login.tailscale.com/a/never-log-this",
		CurrentTailnet: &ipnstate.TailnetStatus{
			Name:           "example.com",
			MagicDNSSuffix: "tail1234.ts.net",
		},
		Self: &ipnstate.PeerStatus{
			HostName: "homelab-hub",
			DNSName:  "homelab-hub.tail1234.ts.net.",
		},
	}

	n.logListening(context.Background(), fakeStatusClient{}, st, []string{"100.64.0.10", "fd7a:115c:a1e0::1"})
	got := buf.String()
	for _, want := range []string{
		`msg="peer hub listening"`,
		`tailnet=example.com`,
		`node=homelab-hub.tail1234.ts.net`,
		`ips="[100.64.0.10 fd7a:115c:a1e0::1]"`,
		`port=7790`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("log missing %q:\n%s", want, got)
		}
	}
	for _, forbidden := range []string{"tskey-client-supersecret", "login.tailscale.com", "never-log-this"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("log leaked %q:\n%s", forbidden, got)
		}
	}
}

func TestReportNotUpLogsBackendStateAndSavedTailnet(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		client    fakeStatusClient
		want      []string
		forbidden []string
	}{
		{
			name: "stuck in NoState with saved profile tailnet",
			client: fakeStatusClient{
				st: &ipnstate.Status{BackendState: "NoState"},
				current: ipn.LoginProfile{
					NetworkProfile: ipn.NetworkProfile{
						DomainName:   "old.example.com",
						MagicDNSName: "tail9999.ts.net",
					},
				},
			},
			want: []string{
				`msg="peer hub node not running"`,
				`state=starting`,
				`backend_state=NoState`,
				`tailnet=old.example.com`,
				`error="tsnet.Up: context deadline exceeded"`,
			},
		},
		{
			name: "NeedsLogin with AuthURL and tailnet in all profiles",
			client: fakeStatusClient{
				st: &ipnstate.Status{
					BackendState: "NeedsLogin",
					AuthURL:      "https://login.tailscale.com/a/secret-login-url",
				},
				all: []ipn.LoginProfile{{
					NetworkProfile: ipn.NetworkProfile{MagicDNSName: "tail5555.ts.net"},
				}},
			},
			want: []string{
				`state=unauthorized`,
				`backend_state=NeedsLogin`,
				`tailnet=tail5555.ts.net`,
			},
			forbidden: []string{"login.tailscale.com", "secret-login-url"},
		},
		{
			name: "fresh state with no saved tailnet",
			client: fakeStatusClient{
				st: &ipnstate.Status{BackendState: "Starting"},
			},
			want: []string{
				`state=starting`,
				`backend_state=Starting`,
			},
			forbidden: []string{"tailnet="},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			n := NewNode(NodeConfig{Hostname: "homelab-hub", Port: 7790}, "tskey-client-secret", nil, newTestLogger(&buf))
			n.reportNotUp(context.Background(), tc.client, fmt.Errorf("tsnet.Up: %w", context.DeadlineExceeded))
			got := buf.String()
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("log missing %q:\n%s", want, got)
				}
			}
			for _, bad := range append(tc.forbidden, "tskey-client-secret") {
				if strings.Contains(got, bad) {
					t.Errorf("log must not contain %q:\n%s", bad, got)
				}
			}
		})
	}
}

func TestWaitUntilUpKeepsReportingWhileStuck(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	n := NewNode(NodeConfig{Hostname: "homelab-hub", Port: 7790}, "tskey-client-secret", nil, newTestLogger(&buf))
	client := fakeStatusClient{
		st: &ipnstate.Status{BackendState: "NoState"},
		current: ipn.LoginProfile{
			NetworkProfile: ipn.NetworkProfile{DomainName: "old.example.com"},
		},
	}

	var calls int
	wantStatus := &ipnstate.Status{
		BackendState:   "Running",
		CurrentTailnet: &ipnstate.TailnetStatus{Name: "new.example.com"},
	}
	st, err := n.waitUntilUp(context.Background(), func(ctx context.Context) (*ipnstate.Status, error) {
		calls++
		if calls < 3 {
			<-ctx.Done()
			return nil, fmt.Errorf("tsnet.Up: %w", ctx.Err())
		}
		return wantStatus, nil
	}, client, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("waitUntilUp error = %v", err)
	}
	if st != wantStatus {
		t.Fatalf("status = %v, want %v", st, wantStatus)
	}
	if got := strings.Count(buf.String(), `msg="peer hub node not running"`); got != 2 {
		t.Fatalf("got %d stuck log lines, want 2:\n%s", got, buf.String())
	}
}

func TestLogUserDropsLoginURLsAndKeys(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	log := newTestLogger(&buf)

	logUser(log, "Authkey is set; but state is %v. Ignoring authkey.", "NoState")
	logUser(log, "To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", "https://login.tailscale.com/a/secret123")
	logUser(log, "bad key tskey-auth-abc123")
	logUser(log, "bad client secret tskey-client-xyz789")

	got := buf.String()
	if !strings.Contains(got, "Authkey is set; but state is NoState. Ignoring authkey.") {
		t.Errorf("expected safe tsnet message to be logged:\n%s", got)
	}
	for _, forbidden := range []string{"login.tailscale.com", "secret123", "tskey-auth-", "tskey-client-"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("logUser leaked %q:\n%s", forbidden, got)
		}
	}
}
