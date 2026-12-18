package peerclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/peerdata"
)

// fakeTailnet answers WhoIs for 127.0.0.1 with whatever whois holds.
type fakeTailnet struct {
	mu    sync.Mutex
	whois string // "" answers 404
}

func (f *fakeTailnet) set(body string) { f.mu.Lock(); f.whois = body; f.mu.Unlock() }

func (f *fakeTailnet) socket(t *testing.T) string {
	sock := filepath.Join(t.TempDir(), "ts.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		body := f.whois
		f.mu.Unlock()
		if body == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

func whoisBody(host string, kinds ...string) string {
	caps := []peerdata.CapEntry{{Host: host, Kinds: kinds}}
	b, _ := json.Marshal(map[string]any{
		"Node":   map[string]any{"ComputedName": host, "Addresses": []string{"127.0.0.1/32"}},
		"CapMap": map[string]any{peerdata.CapName: caps},
	})
	return string(b)
}

// fakeHub records file reports.
type fakeHub struct {
	mu      sync.Mutex
	reports []string
}

func (h *fakeHub) client(t *testing.T) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Seq   int64  `json:"seq"`
			State string `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		h.mu.Lock()
		h.reports = append(h.reports, b.State)
		h.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (h *fakeHub) waitFor(t *testing.T, want ...string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.mu.Lock()
		got := strings.Join(h.reports, ",")
		h.mu.Unlock()
		if got == strings.Join(want, ",") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reports = %q, want %q", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// The data port takes only the exact bytes the hub announced, from the host
// the tailnet says is calling and only with the deliver capability; what it
// takes waits in the quarantine until a claim moves it.
func TestDataPortReceives(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tn := &fakeTailnet{}
	hub := &fakeHub{}
	d := &DataPlane{Client: hub.client(t), Quarantine: filepath.Join(t.TempDir(), "q"), WhoIsSocket: tn.socket(t)}
	d.start(ctx)
	d.setHost("homelab")
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/files/{thread}/{seq}/{sha}", d.receive)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	body := []byte("hello, homelab\n")
	f := FileFrame{ThreadID: "t1", Seq: 1, Name: "notes.txt", Size: int64(len(body)), SHA256: sum(body),
		From: "devbox", FromAddr: "127.0.0.1", To: "homelab", ExpiresAt: time.Now().Add(time.Hour)}
	put := func(f FileFrame, b []byte) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/files/"+f.ThreadID+"/1/"+f.SHA256, bytes.NewReader(b))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	tn.set(whoisBody("devbox", peerdata.KindDeliver))
	if got := put(f, body); got != http.StatusNotFound {
		t.Fatalf("not announced: %d, want 404", got)
	}
	d.frame(f)
	tn.set("")
	if got := put(f, body); got != http.StatusForbidden {
		t.Fatalf("not a tailnet node: %d, want 403", got)
	}
	tn.set(whoisBody("devbox", "send"))
	if got := put(f, body); got != http.StatusForbidden {
		t.Fatalf("no deliver capability: %d, want 403", got)
	}
	tn.set(whoisBody("homeassistant", peerdata.KindDeliver))
	if got := put(f, body); got != http.StatusNotFound {
		t.Fatalf("another host than announced: %d, want 404", got)
	}
	tn.set(whoisBody("devbox", peerdata.KindDeliver))
	if got := put(f, body[:3]); got != http.StatusBadRequest {
		t.Fatalf("short body: %d, want 400", got)
	}
	bad := bytes.ToUpper(body)
	if got := put(f, bad); got != http.StatusUnprocessableEntity {
		t.Fatalf("other bytes: %d, want 422", got)
	}
	hub.waitFor(t, FileHashMismatch)
	if _, err := os.Stat(d.quarantinePath(keyOf(f))); !os.IsNotExist(err) {
		t.Fatalf("a mismatched file stayed: %v", err)
	}
	if got := put(f, body); got != http.StatusOK {
		t.Fatalf("announced bytes: %d, want 200", got)
	}
	hub.waitFor(t, FileHashMismatch, FileReceived)
	if got := put(f, body); got != http.StatusOK {
		t.Fatalf("again: %d, want 200 (already here)", got)
	}
	hub.waitFor(t, FileHashMismatch, FileReceived, FileReceived)

	// The claim moves it into the run's directory; a resume finds it there.
	dir := t.TempDir()
	info := []FileInfo{{Name: f.Name, Size: f.Size, SHA256: f.SHA256}}
	for range 2 {
		paths, err := d.Take("t1", 1, info, dir, "in")
		if err != nil || len(paths) != 1 {
			t.Fatalf("Take = %v, %v", paths, err)
		}
		if got, _ := os.ReadFile(paths[0]); !bytes.Equal(got, body) {
			t.Fatalf("taken file = %q", got)
		}
	}
	if _, err := d.Take("t1", 1, []FileInfo{{Name: "other", Size: 1, SHA256: sum([]byte("x"))}}, dir, "in"); err == nil {
		t.Fatal("Take of a file never received succeeded")
	}
	// A taken file a run changed is not the file the starter sent.
	if err := os.WriteFile(filepath.Join(dir, "in", f.Name), []byte("changed by the run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Take("t1", 1, info, dir, "in"); err == nil {
		t.Fatal("Take accepted a changed copy")
	}
	// Nor does a FIFO in its place stall the listener.
	_ = os.Remove(filepath.Join(dir, "in", f.Name))
	if err := syscall.Mkfifo(filepath.Join(dir, "in", f.Name), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Take("t1", 1, info, dir, "in"); err == nil {
		t.Fatal("Take accepted a FIFO")
	}

	// A link a run left in its directory never leads a write outside it.
	outside := t.TempDir()
	runDir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(runDir, ".peer")); err != nil {
		t.Fatal(err)
	}
	f3 := f
	f3.ThreadID = "t3"
	d.frame(f3)
	if got := put(f3, body); got != http.StatusOK {
		t.Fatalf("t3: %d", got)
	}
	if _, err := d.Take("t3", 1, info, runDir, ".peer/in/t3/1"); err == nil {
		t.Fatal("Take wrote through a link out of the run directory")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("written outside the run directory: %v", entries)
	}
	if err := os.MkdirAll(filepath.Join(outside, "in", "t3"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = removeTaken(runDir, "t3")
	if _, err := os.Stat(filepath.Join(outside, "in", "t3")); err != nil {
		t.Fatalf("removed outside the run directory: %v", err)
	}

	// An expired announcement takes nothing.
	f2 := f
	f2.Seq, f2.ExpiresAt = 2, time.Now().Add(-time.Second)
	d.frame(f2)
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/files/t1/2/"+f.SHA256, bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired announcement: %d, want 404", resp.StatusCode)
	}
}

// send --file copies into the spool, and the listener pushes the copy.
func TestSpoolAndPush(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if os.Geteuid() == 0 {
		t.Skip("root spools under /run/peer")
	}
	src := filepath.Join(t.TempDir(), "report.csv")
	body := []byte("a,b\n1,2\n")
	if err := os.WriteFile(src, body, 0o600); err != nil {
		t.Fatal(err)
	}
	files, cleanup, err := SpoolFiles("t9", []string{src})
	if err != nil || len(files) != 1 || files[0].SHA256 != sum(body) || files[0].Name != "report.csv" {
		t.Fatalf("SpoolFiles = %+v, %v", files, err)
	}
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(big, peerdata.MaxFileSize+1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SpoolFiles("t10", []string{big}); err == nil {
		t.Fatal("a file over 32 MiB was spooled")
	}

	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/files/t9/1/"+sum(body) || r.ContentLength != int64(len(body)) {
			http.NotFound(w, r)
			return
		}
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(r.Body)
		got = buf.Bytes()
	}))
	t.Cleanup(srv.Close)
	spool, _ := SpoolDir()
	d := &DataPlane{Spool: spool}
	d.start(t.Context())
	f := FileFrame{ThreadID: "t9", Seq: 1, Name: files[0].Name, Size: files[0].Size, SHA256: files[0].SHA256,
		ToAddr: strings.TrimPrefix(srv.URL, "http://"), ExpiresAt: time.Now().Add(time.Hour)}
	status, err := d.pushOnce(t.Context(), f)
	if err != nil || status != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("push = %d, %v, body %q", status, err, got)
	}
	cleanup()
	if _, err := d.pushOnce(t.Context(), f); !os.IsNotExist(err) && !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("push after cleanup: %v", err)
	}
}
