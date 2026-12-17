package approvals

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
	"github.com/ogglord/homelab-peer/internal/peer"
	"github.com/ogglord/homelab-peer/internal/peerclient/hubtest"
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
	if scope == hemma.ScopeRequest {
		content := strings.Join([]string{"hemma-request-v1", "request=" + request, "sender=" + str("sender"),
			"host=" + str("host"), "text=" + str("text")}, "\n")
		sum := sha256.Sum256([]byte(content))
		text = hemma.SignedTextRequest(request, round, fp, hex.EncodeToString(sum[:]), expires)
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
	e := &grantEnv{hub: h, hemma: hh, phone: ph,
		poller: &Poller{Client: client, Hub: svc, Meta: meta, Log: slog.New(slog.DiscardHandler)},
		ha:     hubtest.Caller("homeassistant", "request", "status", "result"),
		homel:  hubtest.Caller("homelab", "request", "status", "result"),
	}
	if _, err := svc.Hello(ctx, e.homel, peer.HelloIn{Instance: "homelab-1", StartedAt: time.Now()}); err != nil {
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
	r, token, err := svc.Claim(ctx, e.homel, id, e.hub.Get(id).Attempt, "homelab-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Park(ctx, e.homel, peer.ParkIn{ID: id, Instance: "homelab-1", Token: token, Attempt: r.Attempt,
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

// The whole path with a fake signer: a grantable park offers both scopes
// with the text uncut; the phone's whole-request signature over the content
// it was shown is applied, the step approved once and the request granted.
func TestWholeRequestApprovalEndToEnd(t *testing.T) {
	t.Parallel()
	e := newGrantEnv(t)
	pr := e.park(t, "r1", grantText, true)
	if fmt.Sprint(pr["scopes"]) != "[step request]" || pr["text"] != grantText {
		t.Fatalf("prompt scopes %v text %q", pr["scopes"], pr["text"])
	}
	if got := e.decide(t, e.phone.signPrompt(t, e.next(), pr, hemma.ScopeRequest, hemma.DecisionApprove)); got.state != hemma.StateApplied {
		t.Fatalf("whole-request decision: %+v", got)
	}
	r := e.hub.Get("r1")
	if r.State != peer.ReqApproved || !r.Granted() || r.StepHash == "" {
		t.Fatalf("after the decision: %+v", r)
	}
}

func TestWholeRequestApprovalRefusals(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		grantable bool
		decision  func(e *grantEnv, pr map[string]any) hemma.Decision
		note      string
	}{
		// Hemma (untrusted) showed the phone another text: the phone's
		// content hash is not the hub's, so the signature fails.
		"phone shown another text": {grantable: true, note: noteBadSignature,
			decision: func(e *grantEnv, pr map[string]any) hemma.Decision {
				shown := map[string]any{}
				for k, v := range pr {
					shown[k] = v
				}
				shown["text"] = "Visa bara drifttiden."
				return e.phone.signPrompt(t, e.next(), shown, hemma.ScopeRequest, hemma.DecisionApprove)
			}},
		// Hemma upgrades a step signature to a whole-request decision.
		"step signature sent as whole request": {grantable: true, note: noteBadSignature,
			decision: func(e *grantEnv, pr map[string]any) hemma.Decision {
				d := e.phone.signPrompt(t, e.next(), pr, "", hemma.DecisionApprove)
				d.Scope = hemma.ScopeRequest
				return d
			}},
		// An old Hemma hub drops the scope: the v2 signature is checked as
		// v1 and fails, so nothing is approved (fails closed).
		"scope dropped on the way": {grantable: true, note: noteBadSignature,
			decision: func(e *grantEnv, pr map[string]any) hemma.Decision {
				d := e.phone.signPrompt(t, e.next(), pr, hemma.ScopeRequest, hemma.DecisionApprove)
				d.Scope = ""
				return d
			}},
		"whole-request deny": {grantable: true, note: noteBadScope,
			decision: func(e *grantEnv, pr map[string]any) hemma.Decision {
				return e.phone.signPrompt(t, e.next(), pr, hemma.ScopeRequest, hemma.DecisionDeny)
			}},
		// A park the listener did not mark grantable (an old listener, or a
		// classifier block) takes the step only, even with a valid signature.
		"park not grantable": {grantable: false, note: string(peer.RefusedScope),
			decision: func(e *grantEnv, pr map[string]any) hemma.Decision {
				return e.phone.signPrompt(t, e.next(), pr, hemma.ScopeRequest, hemma.DecisionApprove)
			}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newGrantEnv(t)
			pr := e.park(t, "r1", grantText, c.grantable)
			if got := e.decide(t, c.decision(e, pr)); got.state != hemma.StateRefused || got.note != c.note {
				t.Fatalf("reported %+v, want refused %q", got, c.note)
			}
			if r := e.hub.Get("r1"); r.State != peer.ReqParked || r.Granted() {
				t.Fatalf("a refused decision changed the request: %+v", r)
			}
		})
	}
}

// A park that is not grantable offers the step only; an old phone's v1 step
// approval of a grantable park still works and grants nothing; a text too
// long to show whole is never offered.
func TestStepApprovalIsUnchanged(t *testing.T) {
	t.Parallel()
	e := newGrantEnv(t)
	if pr := e.park(t, "plain", grantText, false); pr["scopes"] != nil {
		t.Fatalf("scopes offered for a park that is not grantable: %v", pr["scopes"])
	}
	if pr := e.park(t, "long", strings.Repeat("å", 4001), true); pr["scopes"] != nil {
		t.Fatalf("scopes offered for a text the phone cannot show whole: %v", pr["scopes"])
	}
	pr := e.park(t, "r1", grantText, true)
	if got := e.decide(t, e.phone.signPrompt(t, e.next(), pr, "", hemma.DecisionApprove)); got.state != hemma.StateApplied {
		t.Fatalf("v1 step decision: %+v", got)
	}
	if r := e.hub.Get("r1"); r.State != peer.ReqApproved || r.Granted() {
		t.Fatalf("after a step approval: %+v", r)
	}
	// The same round approved whole after its step approval is not a replay
	// of it: the hub refuses it (the round is decided), so the phone is
	// not told the whole request was approved.
	if got := e.decide(t, e.phone.signPrompt(t, e.next(), pr, hemma.ScopeRequest, hemma.DecisionApprove)); got.state != hemma.StateRefused {
		t.Fatalf("whole-request decision after the round's step approval: %+v", got)
	}
	if r := e.hub.Get("r1"); r.Granted() {
		t.Fatalf("granted after the round was decided: %+v", r)
	}
}
