package approvals

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
	"github.com/ogglord/homelab-peer/internal/peer"
	"github.com/ogglord/homelab-peer/internal/store"
)

// phone is a test approver key.
type phone struct {
	key *ecdsa.PrivateKey
	a   peer.Approver
}

func newPhone(t *testing.T, name string) phone {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return phone{k, peer.Approver{KeyID: hemma.KeyID(der), PublicKey: base64.RawURLEncoding.EncodeToString(der), Name: name}}
}

// decide signs a decision the way the phone does.
func (p phone) decide(t *testing.T, seq int64, request string, round int64, fp, decision string, expires int64) hemma.Decision {
	t.Helper()
	sum := sha256.Sum256([]byte(hemma.SignedText(request, round, fp, decision, expires)))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return hemma.Decision{Seq: seq, ID: fmt.Sprintf("ap_%d", seq), Request: request, Round: round, Fingerprint: fp,
		Decision: decision, ExpiresAt: expires, KeyID: p.a.KeyID, Signature: base64.RawURLEncoding.EncodeToString(sig)}
}

// fakeHub is the peer service side for poller and prompter unit tests.
type fakeHub struct {
	mu       sync.Mutex
	approver *peer.Approver
	applied  []hemma.Decision
	refuse   error // ApplyDecision's answer
}

func (h *fakeHub) Approver(context.Context) (peer.Approver, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.approver == nil {
		return peer.Approver{}, false, nil
	}
	return *h.approver, true, nil
}

func (h *fakeHub) ApplyDecision(_ context.Context, d hemma.Decision) (peer.Request, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.refuse != nil {
		return peer.Request{}, h.refuse
	}
	h.applied = append(h.applied, d)
	return peer.Request{ID: d.Request}, nil
}

func (h *fakeHub) appliedCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.applied)
}

type stateCall struct{ id, state, note string }

// hemmaHub is a fake Hemma hub: it hands out queued decisions after a
// cursor and records state reports; reported answers 409 for an approval
// reported before, as the hub does.
type hemmaHub struct {
	mu        sync.Mutex
	decisions []hemma.Decision
	afters    []string
	states    []stateCall
	reported  map[string]bool
	prompts   []map[string]any
	status    int // non-zero: every call answers it
}

func newHemmaHub(t *testing.T) (*hemmaHub, *hemma.Client) {
	t.Helper()
	h := &hemmaHub{reported: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(srv.Close)
	tok := filepath.Join(t.TempDir(), "TOKEN")
	if err := os.WriteFile(tok, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	return h, &hemma.Client{BaseURL: srv.URL, TokenFile: tok}
}

func (h *hemmaHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.status != 0 {
		w.WriteHeader(h.status)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/homelab/decisions":
		after := r.URL.Query().Get("after")
		h.afters = append(h.afters, after)
		var n int64
		_, _ = fmt.Sscan(after, &n)
		out := hemma.Decisions{Decisions: []hemma.Decision{}, Cursor: n}
		for _, d := range h.decisions {
			if d.Seq > n {
				out.Decisions = append(out.Decisions, d)
				out.Cursor = d.Seq
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/state"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/homelab/approvals/"), "/state")
		var b struct{ State, Note string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		h.states = append(h.states, stateCall{id, b.State, b.Note})
		if h.reported[id] {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"state cannot change that way"}`)
			return
		}
		h.reported[id] = true
		_, _ = io.WriteString(w, `{}`)
	case r.Method == http.MethodPost && r.URL.Path == "/homelab/approvals":
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		h.prompts = append(h.prompts, b)
		_, _ = io.WriteString(w, `{"id":"ap_new","repeat":false,"sent":1,"failed":0}`)
	default:
		http.NotFound(w, r)
	}
}

func (h *hemmaHub) stateCalls() []stateCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]stateCall(nil), h.states...)
}

func openStore(t *testing.T, path string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// logBuffer collects warnings and errors: replays must leave none.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type pollerEnv struct {
	hemma  *hemmaHub
	hub    *fakeHub
	phone  phone
	poller *Poller
	meta   *store.Store
	logs   *logBuffer
	dbPath string
}

func newPollerEnv(t *testing.T) *pollerEnv {
	t.Helper()
	hh, client := newHemmaHub(t)
	ph := newPhone(t, "Admin")
	a := ph.a
	fh := &fakeHub{approver: &a}
	dbPath := filepath.Join(t.TempDir(), "homelab.db")
	st := openStore(t, dbPath)
	t.Cleanup(func() { st.Close() })
	logs := &logBuffer{}
	p := &Poller{Client: client, Hub: fh, Meta: st, Wait: 0,
		Log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	return &pollerEnv{hemma: hh, hub: fh, phone: ph, poller: p, meta: st, logs: logs, dbPath: dbPath}
}

const fp = "b5bb9d8014a0f9b1d61e21e796d78dccdf1352f23cd32812f4850b878ae4944c"

var future = time.Now().Add(time.Hour).Unix()

func TestValidDecisionIsAppliedReportedAndCursorStored(t *testing.T) {
	t.Parallel()
	e := newPollerEnv(t)
	want := e.phone.decide(t, 3, "req_1", 2, fp, hemma.DecisionApprove, future)
	e.hemma.decisions = []hemma.Decision{want}
	if err := e.poller.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.hub.applied) != 1 || e.hub.applied[0] != want {
		t.Fatalf("applied = %+v, want %+v", e.hub.applied, want)
	}
	if got := e.hemma.stateCalls(); len(got) != 1 || got[0] != (stateCall{"ap_3", hemma.StateApplied, ""}) {
		t.Fatalf("states = %+v", got)
	}
	if v, ok, _ := e.meta.Meta(context.Background(), MetaCursor); !ok || v != "3" {
		t.Fatalf("cursor = %q (set %v), want 3", v, ok)
	}
}

func TestRefusedDecisionReportsRefusedAndAdvancesCursor(t *testing.T) {
	t.Parallel()
	e := newPollerEnv(t)
	e.hub.refuse = peer.RefusedStale
	e.hemma.decisions = []hemma.Decision{e.phone.decide(t, 1, "req_1", 2, fp, hemma.DecisionApprove, future)}
	if err := e.poller.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.hub.applied) != 0 {
		t.Fatalf("applied %+v", e.hub.applied)
	}
	if got := e.hemma.stateCalls(); len(got) != 1 || got[0] != (stateCall{"ap_1", hemma.StateRefused, string(peer.RefusedStale)}) {
		t.Fatalf("states = %+v", got)
	}
	if v, _, _ := e.meta.Meta(context.Background(), MetaCursor); v != "1" {
		t.Fatalf("cursor = %q, want 1", v)
	}
}

// failingState answers 503 to the first failures state reports.
type failingState struct {
	*hemmaHub
	mu       sync.Mutex
	failures int
}

func (f *failingState) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	fail := strings.HasSuffix(r.URL.Path, "/state") && f.failures > 0
	if fail {
		f.failures--
	}
	f.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	f.serve(w, r)
}

func TestCursorSurvivesRestart(t *testing.T) {
	t.Parallel()
	e := newPollerEnv(t)
	e.hemma.decisions = []hemma.Decision{e.phone.decide(t, 41, "req_1", 2, fp, hemma.DecisionApprove, future)}
	if err := e.poller.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.meta.Close()
	st := openStore(t, e.dbPath)
	t.Cleanup(func() { st.Close() })
	p := &Poller{Client: e.poller.Client, Hub: e.hub, Meta: st, Log: e.poller.Log}
	if err := p.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.hemma.mu.Lock()
	afters := append([]string(nil), e.hemma.afters...)
	e.hemma.mu.Unlock()
	if len(afters) != 2 || afters[0] != "0" || afters[1] != "41" {
		t.Fatalf("afters = %v, want [0 41]", afters)
	}
	if e.hub.appliedCount() != 1 {
		t.Fatalf("applied %d times", e.hub.appliedCount())
	}
}

func TestStoreFailureKeepsCursor(t *testing.T) {
	t.Parallel()
	e := newPollerEnv(t)
	e.hemma.decisions = []hemma.Decision{e.phone.decide(t, 5, "req_1", 2, fp, hemma.DecisionApprove, future)}
	e.hub.refuse = errors.New("database is locked")
	if err := e.poller.poll(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if _, ok, _ := e.meta.Meta(context.Background(), MetaCursor); ok {
		t.Fatal("cursor stored after a failed apply")
	}
	if len(e.hemma.stateCalls()) != 0 {
		t.Fatal("state reported for a decision that was not processed")
	}
}

func TestRunStopsWithContext(t *testing.T) {
	t.Parallel()
	e := newPollerEnv(t)
	e.hemma.status = http.StatusServiceUnavailable
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.poller.Run(ctx); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestBackoffIsCapped(t *testing.T) {
	t.Parallel()
	var d time.Duration
	for i := 0; i < 20; i++ {
		d = nextBackoff(d)
	}
	if d != maxBackoff {
		t.Fatalf("backoff = %v, want %v", d, maxBackoff)
	}
	if nextBackoff(0) != minBackoff {
		t.Fatalf("first backoff = %v", nextBackoff(0))
	}
}
