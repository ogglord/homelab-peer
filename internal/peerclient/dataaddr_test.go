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
