package peerclient_test

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/ogglord/homelab-peer/internal/peerclient"
)

func TestDataAddrFromSocket(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sock := filepath.Join(dir, "tailscaled.sock")
	var body string
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/localapi/v0/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	ctx := context.Background()
	body = `{"Self":{"TailscaleIPs":["fd7a:115c:a1e0::42","100.64.0.42"]}}`
	if got := peerclient.DataAddrFromSocket(ctx, sock); got != "100.64.0.42" {
		t.Fatalf("got %q, want 100.64.0.42", got)
	}

	body = `{"Self":{"TailscaleIPs":["fd7a:115c:a1e0::42"]}}`
	if got := peerclient.DataAddrFromSocket(ctx, sock); got != "" {
		t.Fatalf("ipv6-only got %q, want empty", got)
	}

	if got := peerclient.DataAddrFromSocket(ctx, filepath.Join(dir, "missing.sock")); got != "" {
		t.Fatalf("missing socket got %q, want empty", got)
	}
	if got := peerclient.DataAddrFromSocket(ctx, ""); got != "" {
		t.Fatalf("empty socket got %q, want empty", got)
	}
}

func TestIsTailnetIP(t *testing.T) {
	t.Parallel()
	for ip, want := range map[string]bool{
		"100.64.0.1":        true,
		"100.103.115.104":   true,
		"100.127.255.254":   true,
		"fd7a:115c:a1e0::1": true,
		"127.0.0.1":         false,
		"192.168.1.1":       false,
		"::1":               false,
		"not-an-ip":         false,
		"":                  false,
	} {
		if got := peerclient.IsTailnetIP(ip); got != want {
			t.Errorf("IsTailnetIP(%q) = %v, want %v", ip, got, want)
		}
	}
}

func TestLocalWhoIsSocket(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sock := filepath.Join(dir, "tailscaled.sock")
	var status int
	var body string
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/localapi/v0/whois" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	ctx := context.Background()
	status, body = http.StatusOK, `{"Node":{"ComputedName":"devbox","Name":"devbox.tail.ts.net."}}`
	if got, err := peerclient.LocalWhoIs(ctx, sock, "100.103.115.104"); err != nil || got != "devbox" {
		t.Fatalf("ComputedName: got %q, %v", got, err)
	}

	status, body = http.StatusOK, `{"Node":{"Name":"hemma-agent.tail.ts.net."}}`
	if got, err := peerclient.LocalWhoIs(ctx, sock, "100.94.35.9"); err != nil || got != "hemma-agent.tail.ts.net" {
		t.Fatalf("Name fallback: got %q, %v", got, err)
	}

	status, body = http.StatusNotFound, `peer not found`
	if _, err := peerclient.LocalWhoIs(ctx, sock, "100.64.0.99"); err == nil {
		t.Fatal("404 should fail")
	}
}
