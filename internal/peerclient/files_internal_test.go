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

// whoisRole is node with role towards this host: it speaks for its name.
func whoisRole(node, role string) string { return whoisCaps(node, peerdata.CapEntry{Role: role}) }

func whoisCaps(node string, caps ...peerdata.CapEntry) string {
	b, _ := json.Marshal(map[string]any{
		"Node":   map[string]any{"ComputedName": node, "Addresses": []string{"127.0.0.1/32"}},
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
// the tailnet says is calling and only with a peer role; what it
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

	tn.set(whoisRole("devbox", peerdata.RoleTrusted))
	if got := put(f, body); got != http.StatusNotFound {
		t.Fatalf("not announced: %d, want 404", got)
	}
	d.frame(f)
	tn.set("")
	if got := put(f, body); got != http.StatusForbidden {
		t.Fatalf("not a tailnet node: %d, want 403", got)
	}
	tn.set(whoisCaps("devbox", peerdata.CapEntry{}))
	if got := put(f, body); got != http.StatusForbidden {
		t.Fatalf("no role: %d, want 403", got)
	}
	tn.set(whoisRole("homeassistant", peerdata.RoleTrusted))
	if got := put(f, body); got != http.StatusNotFound {
		t.Fatalf("another host than announced: %d, want 404", got)
	}
	tn.set(whoisRole("devbox", peerdata.RoleLimited))
	if got := put(f, body); got != http.StatusNotFound {
		t.Fatalf("a limited host's request file: %d, want 404", got)
	}
	tn.set(whoisRole("devbox", peerdata.RoleTrusted))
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
	status, _, err := d.pushOnce(t.Context(), f)
	if err != nil || status != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("push = %d, %v, body %q", status, err, got)
	}
	cleanup()
	if _, _, err := d.pushOnce(t.Context(), f); !os.IsNotExist(err) && !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("push after cleanup: %v", err)
	}
}

// A run's .peer/out files go into the spool for the result: plain files
// only, within the limits; the starter's listener keeps what it receives
// among its results, through os.Root.
func TestResultFiles(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runDir, spool := t.TempDir(), t.TempDir()
	out := filepath.Join(runDir, outDir("t5"))
	if err := os.MkdirAll(filepath.Join(out, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte("result,1\n")
	for name, b := range map[string][]byte{"b.csv": body, "a.txt": []byte("a\n"), "c.txt": body} {
		if err := os.WriteFile(filepath.Join(out, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(out, "link")); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("not the run's\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(out, "hard")); err != nil {
		t.Fatal(err)
	}
	d := &DataPlane{Spool: spool}
	files, skipped := d.SpoolResults("t5", runDir)
	if len(files) != 2 || files[0].Name != "a.txt" || files[1].Name != "b.csv" || files[1].SHA256 != sum(body) {
		t.Fatalf("result files = %+v", files)
	}
	if len(skipped) != 4 { // c.txt repeats b.csv, hard is a hard link, link and sub are not plain files
		t.Fatalf("skipped = %q", skipped)
	}
	if c := d.resultCopies(FileFrame{ThreadID: "t5", SHA256: sum(body), Result: true}); len(c) != 1 {
		t.Fatalf("spool copies: %q", c)
	}
	if err := clearOut(runDir, "t5"); err != nil {
		t.Fatal(err)
	}
	// An out folder that is a link (to the home folder, say) sends nothing.
	if err := os.MkdirAll(filepath.Join(runDir, ".peer", "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(secret), out); err != nil {
		t.Fatal(err)
	}
	if files, _ := d.SpoolResults("t5", runDir); len(files) != 0 {
		t.Fatalf("sent through a linked out folder: %+v", files)
	}
	_ = os.Remove(out)
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("out folder kept: %v", err)
	}

	// The starter's side: received result files land in Results.
	tn := &fakeTailnet{}
	tn.set(whoisRole("homelab", peerdata.RoleLimited)) // a limited host may push result files
	hub := &fakeHub{}
	results := t.TempDir()
	recv := &DataPlane{Client: hub.client(t), Results: results, WhoIsSocket: tn.socket(t)}
	recv.start(ctx)
	recv.setHost("devbox")
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/files/{thread}/{seq}/{sha}", recv.receive)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f := FileFrame{ThreadID: "t5", Seq: 2, Name: "b.csv", Size: int64(len(body)), SHA256: sum(body), From: "homelab",
		FromAddr: "127.0.0.1", To: "devbox", ExpiresAt: time.Now().Add(time.Hour), Result: true}
	recv.frame(f)
	// A link a run left in the results folder does not lead the write away.
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(results, "t5")); err != nil {
		t.Fatal(err)
	}
	put := func() int {
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/files/t5/2/"+f.SHA256, bytes.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := put(); got == http.StatusOK {
		t.Fatal("a result was written through a link")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("written outside the results folder: %v", entries)
	}
	_ = os.Remove(filepath.Join(results, "t5"))
	if got := put(); got != http.StatusOK {
		t.Fatalf("result push: %d", got)
	}
	hub.waitFor(t, FileReceived)
	if got, _ := os.ReadFile(ResultPath(results, "t5", 2, "b.csv")); !bytes.Equal(got, body) {
		t.Fatalf("result file = %q", got)
	}
	info := FileInfo{Name: "b.csv", Size: int64(len(body)), SHA256: sum(body), State: FileReceived}
	dst := t.TempDir()
	if p, ok, err := ResultFile(results, "t5", 2, info, dst); !ok || err != nil || p != filepath.Join(dst, "b.csv") {
		t.Fatalf("ResultFile --out = %q %v %v", p, ok, err)
	}
	// Changed bytes are not the result, and are not copied.
	if err := os.WriteFile(ResultPath(results, "t5", 2, "b.csv"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ResultFile(results, "t5", 2, info, ""); ok {
		t.Fatal("a changed result file passed")
	}
}

// The janitor keeps each root's rules to itself and deletes nothing through
// a link.
func TestJanitor(t *testing.T) {
	t.Parallel()
	spool, results, outside := t.TempDir(), t.TempDir(), t.TempDir()
	now := time.Now()
	old := now.Add(-3 * time.Hour)
	write := func(p string, at time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(spool, "t", "r-1-aa"), old)              // a result copy past its two hours
	write(filepath.Join(spool, "t", "1-aa"), old)                // a starter's copy within 25 h
	write(filepath.Join(results, "t", "2", "r-report.txt"), old) // a result named like a copy
	write(filepath.Join(results, ".part", "t-2-aa"), old)        // a partial write
	write(filepath.Join(outside, "src", "main.go"), now.Add(-30*24*time.Hour))
	if err := os.Symlink(outside, filepath.Join(results, "u")); err != nil {
		t.Fatal(err)
	}
	d := &DataPlane{Spool: spool, Results: results}
	d.janitor(now)
	for p, want := range map[string]bool{
		filepath.Join(spool, "t", "r-1-aa"):              false,
		filepath.Join(spool, "t", "1-aa"):                true,
		filepath.Join(results, "t", "2", "r-report.txt"): true,
		filepath.Join(results, ".part", "t-2-aa"):        false,
		filepath.Join(outside, "src", "main.go"):         true,
	} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s kept = %v, want %v", p, err == nil, want)
		}
	}
}

// Behind a userspace tailscaled (the Home Assistant add-on) the caller is
// 127.0.0.1 to the listener; WhoIs names it by its port, so only the
// announced address is checked against the node.
func TestLoopbackReceives(t *testing.T) {
	t.Parallel()
	body := []byte("for the box\n")
	tn := &fakeTailnet{}
	b, _ := json.Marshal(map[string]any{
		"Node":   map[string]any{"ComputedName": "devbox", "Addresses": []string{"100.103.115.104/32"}},
		"CapMap": map[string]any{peerdata.CapName: []peerdata.CapEntry{{Role: peerdata.RoleTrusted}}},
	})
	tn.set(string(b))
	sock := tn.socket(t)
	f := FileFrame{ThreadID: "t7", Seq: 1, Name: "x.yaml", Size: int64(len(body)), SHA256: sum(body),
		From: "devbox", FromAddr: "100.103.115.104", To: "homeassistant", ExpiresAt: time.Now().Add(time.Hour)}
	for _, loopback := range []bool{false, true} {
		hub := &fakeHub{}
		d := &DataPlane{Client: hub.client(t), Quarantine: t.TempDir(), WhoIsSocket: sock, Loopback: loopback, Limits: &HALimits}
		d.start(t.Context())
		d.setHost("homeassistant")
		d.frame(f)
		mux := http.NewServeMux()
		mux.HandleFunc("PUT /v1/files/{thread}/{seq}/{sha}", d.receive)
		srv := httptest.NewServer(mux)
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/files/t7/1/"+f.SHA256, bytes.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		srv.Close()
		if want := map[bool]int{false: http.StatusNotFound, true: http.StatusOK}[loopback]; resp.StatusCode != want {
			t.Fatalf("loopback=%v: %d, want %d", loopback, resp.StatusCode, want)
		}
	}
	// A local process: tailscaled knows no peer for its port.
	tn.set("")
	hub := &fakeHub{}
	d := &DataPlane{Client: hub.client(t), Quarantine: t.TempDir(), WhoIsSocket: sock, Loopback: true, Limits: &HALimits}
	d.start(t.Context())
	d.setHost("homeassistant")
	f.ThreadID = "t8"
	d.frame(f)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/files/{thread}/{seq}/{sha}", d.receive)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/files/t8/1/"+f.SHA256, bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("local process: %d, want 403", resp.StatusCode)
	}
	d = &DataPlane{Loopback: true, Results: t.TempDir()}
	if caps := d.caps(t.Context(), ""); caps.Receive {
		t.Fatal("receiving on loopback without a data address to report")
	}
}

// A listener without --checkout runs in its own working directory
// (Launcher.Dir ""): a run's files still have a directory to go to.
func TestRunDirWithoutLauncherDir(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Runs{RunsDir: t.TempDir()}}
	dir, err := r.runDir(context.Background(), "t1", "")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("run dir %q: %v", dir, err)
	}
	root.Close()
}
