package approvals

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
	"github.com/ogglord/homelab-peer/internal/peer"
	"github.com/ogglord/homelab-peer/internal/peerclient/hubtest"
	"github.com/ogglord/homelab-peer/internal/store"
)

// signPrompt signs prompt pr as the phone does, from the fields it shows:
// scope "request" hashes the prompt's request, sender, host and text itself
// (docs/whole-request-approval.md, "The signed fields"); "" signs a v1 step
// decision.
func (p phone) signPrompt(t *testing.T, seq int64, pr map[string]any, scope, decision string) hemma.Decision {
	t.Helper()
	str := func(k string) string { s, _ := pr[k].(string); return s }
	num := func(k string) int64 { f, _ := pr[k].(float64); return int64(f) }
	request, fp, round, expires := str("request"), str("fingerprint"), num("round"), num("expires_at")
	text := hemma.SignedText(request, round, fp, decision, expires)
	if scope == hemma.ScopeThread {
		var msgs []hemma.ThreadMsg
		if raw, ok := pr["thread"].([]any); ok {
			for _, it := range raw {
				m, _ := it.(map[string]any)
				s, _ := m["side"].(string)
				txt, _ := m["text"].(string)
				sq, _ := m["seq"].(float64)
				msgs = append(msgs, hemma.ThreadMsg{Seq: int64(sq), Side: s, Text: txt})
			}
		}
		content := hemma.ThreadContentHash(request, str("sender"), str("host"), msgs)
		text = hemma.SignedTextThread(request, round, fp, content, expires)
	}
	sum := sha256.Sum256([]byte(text))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return hemma.Decision{Seq: seq, ID: fmt.Sprintf("ap_%d", seq), Request: request, Round: round, Fingerprint: fp,
		Decision: decision, Scope: scope, ExpiresAt: expires, KeyID: p.a.KeyID, Signature: base64.RawURLEncoding.EncodeToString(sig)}
}

// grantEnv is the real hub service and store, prompting a fake Hemma hub
// through the real Prompter and applying decisions through the real Poller.
type grantEnv struct {
	hub    *hubtest.Hub
	hemma  *hemmaHub
	phone  phone
	poller *Poller
	meta   *store.Store
	logs   *logBuffer
	ha     peer.Caller
	homel  peer.Caller
	seq    int64
}

func newGrantEnv(t *testing.T) *grantEnv {
	t.Helper()
	ctx := context.Background()
	h := hubtest.New(t)
	hh, client := newHemmaHub(t)
	ph := newPhone(t, "iPhone")
	svc := h.Service()
	if _, err := svc.EnrolApprover(ctx, peer.EnrolIn{Code: svc.MintApproverCode().Code, PublicKey: ph.a.PublicKey, KeyID: ph.a.KeyID, Name: ph.a.Name}); err != nil {
		t.Fatal(err)
	}
	svc.SetPrompter(&Prompter{Client: client, Approvers: svc})
	meta := openStore(t, filepath.Join(t.TempDir(), "meta.db"))
	t.Cleanup(func() { meta.Close() })
	logs := &logBuffer{}
	e := &grantEnv{hub: h, hemma: hh, phone: ph, meta: meta, logs: logs,
		poller: &Poller{Client: client, Hub: svc, Meta: meta, Log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))},
		ha:     hubtest.Caller("homeassistant", "request", "status", "result"),
		homel:  hubtest.Caller("homelab", "request", "status", "result"),
	}
	if _, err := svc.Hello(ctx, e.homel, peer.HelloIn{Instance: "homelab-1", StartedAt: time.Now(), SupportsRequireApproval: true}); err != nil {
		t.Fatal(err)
	}
	return e
}

// park sends a request from Home Assistant to homelab, claims it and parks
// it as the listener's untrusted-sender rule does (grantable), and returns
// the prompt Hemma got.
func (e *grantEnv) park(t *testing.T, id, text string, grantable bool) map[string]any {
	t.Helper()
	ctx := context.Background()
	e.hub.Request(e.ha, id, "homelab", text)
	svc := e.hub.Service()
	co, err := svc.Claim(ctx, e.homel, id, e.hub.Get(id).Attempt, "homelab-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Park(ctx, e.homel, peer.ParkIn{ID: id, Instance: "homelab-1", Token: co.RunToken, Attempt: co.Request.Attempt,
		Tool: "Bash", Step: "git -C /srv/hemma log --oneline -5", Grantable: grantable}); err != nil {
		t.Fatal(err)
	}
	e.hemma.mu.Lock()
	defer e.hemma.mu.Unlock()
	pr := e.hemma.prompts[len(e.hemma.prompts)-1]
	if pr["request"] != id {
		t.Fatalf("last prompt is for %v", pr["request"])
	}
	return pr
}

// decide hands d to the poller and returns the state it reported.
func (e *grantEnv) decide(t *testing.T, d hemma.Decision) stateCall {
	t.Helper()
	e.hemma.mu.Lock()
	e.hemma.decisions = append(e.hemma.decisions, d)
	e.hemma.mu.Unlock()
	if err := e.poller.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := e.hemma.stateCalls()
	return calls[len(calls)-1]
}

func (e *grantEnv) next() int64 { e.seq++; return e.seq }

const grantText = "Kolla diskutrymmet på homelab.\nSvara med det du hittar."

// End-to-end with the real hub service, Prompter and Poller: a grantable
// park offers both scopes with the text uncut; the phone's v2 signature
// applies and grants the request; replaying the same decision (as after a
// Hemma restore) is quiet and reports applied again without a refusal.
func TestWholeThreadApprovalEndToEnd(t *testing.T) {
	t.Parallel()
	e := newGrantEnv(t)
	pr := e.park(t, "r1", grantText, true)
	if fmt.Sprint(pr["scopes"]) != "[step thread]" || pr["text"] != grantText {
		t.Fatalf("prompt scopes %v text %q", pr["scopes"], pr["text"])
	}
	d := e.phone.signPrompt(t, e.next(), pr, hemma.ScopeThread, hemma.DecisionApprove)
	if got := e.decide(t, d); got.state != hemma.StateApplied {
		t.Fatalf("whole-thread decision: %+v", got)
	}
	r := e.hub.Get("r1")
	if r.State != peer.ReqApproved || !r.Granted() || r.StepHash == "" {
		t.Fatalf("after the decision: %+v", r)
	}
	// Replay from cursor 0: row-level replay guard reports applied again,
	// Hemma answers 409, and zero warnings are logged.
	if err := e.meta.SetMeta(context.Background(), MetaCursor, "0"); err != nil {
		t.Fatal(err)
	}
	if err := e.poller.poll(context.Background()); err != nil {
		t.Fatalf("replay: %v", err)
	}
	calls := e.hemma.stateCalls()
	if len(calls) != 2 || calls[1].state != hemma.StateApplied {
		t.Fatalf("states = %+v, want applied reported again (answered 409)", calls)
	}
	if l := e.logs.String(); l != "" {
		t.Fatalf("replay logged: %s", l)
	}
}

// Applied on the hub, then the state report to Hemma fails (503): the cursor
// stays put, and the next poll retries via the row's replay guard and
// reports applied without failing or re-mutating the request.
func TestStateReportFailureRetriesWithoutReapplying(t *testing.T) {
	t.Parallel()
	e := newGrantEnv(t)
	pr := e.park(t, "r1", grantText, true)
	d := e.phone.signPrompt(t, e.next(), pr, "", hemma.DecisionApprove)
	e.hemma.mu.Lock()
	e.hemma.decisions = append(e.hemma.decisions, d)
	e.hemma.mu.Unlock()

	failing := &failingState{hemmaHub: e.hemma, failures: 1}
	srv := httptest.NewServer(failing)
	t.Cleanup(srv.Close)
	e.poller.Client.BaseURL = srv.URL

	if err := e.poller.poll(context.Background()); err == nil {
		t.Fatal("a failed state report is not an error")
	}
	if v, ok, _ := e.meta.Meta(context.Background(), MetaCursor); ok && v != "0" {
		t.Fatalf("cursor stored as %q after a failed report", v)
	}
	before := e.hub.Get("r1")
	if before.State != peer.ReqApproved {
		t.Fatalf("state after first poll = %s, want approved", before.State)
	}
	if err := e.poller.poll(context.Background()); err != nil {
		t.Fatalf("retry poll: %v", err)
	}
	if after := e.hub.Get("r1"); !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("retry mutated request: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}
	if got := e.hemma.stateCalls(); len(got) != 1 || got[0].state != hemma.StateApplied {
		t.Fatalf("states = %+v", got)
	}
}

// An old phone's v1 step approval of a grantable park still works and grants
// nothing; a later whole-request approval for the same round is refused.
func TestStepApprovalIsUnchanged(t *testing.T) {
	t.Parallel()
	e := newGrantEnv(t)
	pr := e.park(t, "r1", grantText, true)
	if got := e.decide(t, e.phone.signPrompt(t, e.next(), pr, "", hemma.DecisionApprove)); got.state != hemma.StateApplied {
		t.Fatalf("v1 step decision: %+v", got)
	}
	if r := e.hub.Get("r1"); r.State != peer.ReqApproved || r.Granted() {
		t.Fatalf("after a step approval: %+v", r)
	}
	if got := e.decide(t, e.phone.signPrompt(t, e.next(), pr, hemma.ScopeThread, hemma.DecisionApprove)); got.state != hemma.StateRefused {
		t.Fatalf("whole-thread decision after the round's step approval: %+v", got)
	}
	if r := e.hub.Get("r1"); r.Granted() {
		t.Fatalf("granted after the round was decided: %+v", r)
	}
}
