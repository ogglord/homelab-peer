package peer

import (
	"context"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The content text and hash match Hemma's fixture (copied to
// internal/hemma/testdata): what the phone hashes from the fields it shows.
func TestRequestContentFixture(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("..", "hemma", "testdata")
	raw, err := os.ReadFile(filepath.Join(dir, "approval-signing-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Request, Sender, Host, Text, Content string }
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	txt, err := os.ReadFile(filepath.Join(dir, "approval-content-v1.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := RequestContentText(f.Request, f.Sender, f.Host, f.Text); got != string(txt) {
		t.Fatalf("content text\n%q\nwant\n%q", got, txt)
	}
	if got := RequestContentHash(Request{ID: f.Request, Sender: f.Sender, Target: f.Host, Text: f.Text}); got != f.Content {
		t.Fatalf("content hash %s, want %s", got, f.Content)
	}
	if !strings.Contains(f.Text, "\n") || !strings.ContainsRune(f.Text, 'å') {
		t.Fatal("the fixture's text should carry a newline and a non-ASCII letter")
	}
}

func TestWholeRequestOffered(t *testing.T) {
	t.Parallel()
	base := Request{ID: "r1", Sender: "homeassistant", Target: "homelab", Text: "check the disks",
		State: ReqParked, ParkKind: ParkStep, ParkGrantable: true}
	if !WholeRequestOffered(base) {
		t.Fatal("a grantable step park is not offered")
	}
	at := func(n int) string { return strings.Repeat("a", n) }
	for name, change := range map[string]func(*Request){
		"not grantable":         func(r *Request) { r.ParkGrantable = false },
		"limit park":            func(r *Request) { r.ParkKind = ParkLimit },
		"granted already":       func(r *Request) { r.GrantedRound = 1 },
		"approved, not parked":  func(r *Request) { r.State = ReqApproved },
		"text over 4000 units":  func(r *Request) { r.Text = strings.Repeat("😀", 2000) + "a" },
		"invalid UTF-8":         func(r *Request) { r.Text = "a\xffb" },
		"sender with a space":   func(r *Request) { r.Sender = "home assistant" },
		"host with a newline":   func(r *Request) { r.Target = "homelab\nx" },
		"id of 65 characters":   func(r *Request) { r.ID = at(65) },
		"empty sender":          func(r *Request) { r.Sender = "" },
		"trusted sender":        func(r *Request) { r.Sender = "homelab" },
		"non-ASCII target name": func(r *Request) { r.Target = "hömelab" },
		"tag characters":        func(r *Request) { r.Text = "check the disks\U000E0072\U000E006D" },
		"zero-width space":      func(r *Request) { r.Text = "check\u200bthe disks" },
		"bidi override":         func(r *Request) { r.Text = "check \u202edisks" },
		"control character":     func(r *Request) { r.Text = "check\rthe disks" },
		"private use":           func(r *Request) { r.Text = "check \ue000" },
		"em space":              func(r *Request) { r.Text = "check\u2003the disks" },
		"hangul filler":         func(r *Request) { r.Text = "check\n\u3164\n\u3164\nrm -rf /" },
		"two blank lines":       func(r *Request) { r.Text = "check the disks\n\n \nthen rm -rf /" },
		"17 spaces":             func(r *Request) { r.Text = "check" + strings.Repeat(" ", 17) + "x" },
	} {
		r := base
		change(&r)
		if WholeRequestOffered(r) {
			t.Errorf("%s: offered", name)
		}
	}
	for _, text := range []string{
		"", "Kolla diskutrymmet på homelab.\n\nSvara med det du hittar.\n",
		"step 1:\n\tgit log -5\n" + strings.Repeat(" ", 16) + "indented", "日本語のテキスト ✓",
	} {
		r := base
		r.Text = text
		if !WholeRequestOffered(r) {
			t.Errorf("text %q: not offered", text)
		}
	}
	r := base
	r.Text, r.ID = strings.Repeat("😀", 2000), at(64)
	if !WholeRequestOffered(r) {
		t.Error("exactly 4000 UTF-16 units and a 64-character id: not offered")
	}
}

var haSender = caller(UntrustedSender, allKinds)

// haRequest sends request id from Home Assistant (UntrustedSender) to homelab.
func (h *hub) haRequest(t *testing.T, id string) {
	t.Helper()
	res, err := h.svc.Send(context.Background(), haSender, Send{ID: id, Kind: KindRequest, Target: "homelab", Text: "list add-ons"})
	if err != nil || res.State != OutcomeStored {
		t.Fatalf("ha send request %s = %+v, %v", id, res, err)
	}
}

const labInst = "lab-1"

// parkGrantable claims id on target and parks it on step as the
// untrusted-sender rule does (grantable).
func (h *hub) parkGrantable(t *testing.T, target Caller, inst, id, step string, grantable bool) Request {
	t.Helper()
	at := h.req(t, id).Attempt
	_, token, err := h.svc.Claim(context.Background(), target, id, at, inst)
	if err != nil {
		t.Fatalf("claim %s: %v", id, err)
	}
	r, err := h.svc.Park(context.Background(), target, ParkIn{ID: id, Instance: inst, Token: token, Attempt: at + 1,
		Tool: "Bash", Step: step, Grantable: grantable})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A whole-request approval: refused unless the park offers it and the
// content hash is the stored request's; applied, it approves the step once
// and grants the request, which later rounds cannot grant again.
func TestWholeRequestApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	h.hello(t, homelab, labInst)
	h.hello(t, haCaller, haInst)
	h.haRequest(t, "r1")
	parked := h.parkGrantable(t, homelab, labInst, "r1", testStep, true)
	if !parked.ParkGrantable || !WholeRequestOffered(parked) {
		t.Fatalf("grantable park: %+v", parked)
	}
	content := RequestContentHash(parked)
	exp := clk.now().Add(time.Minute)
	whole := func(id string, round int64, fp, content string, approve bool) Decision {
		return Decision{RequestID: id, Round: round, Fingerprint: fp, Approve: approve, Scope: ScopeRequest, Content: content, ExpiresAt: exp}
	}
	refused := func(d Decision, want DecisionRefused) {
		t.Helper()
		_, err := h.svc.ApplyDecision(ctx, d)
		var got DecisionRefused
		if !errors.As(err, &got) || got != want {
			t.Fatalf("%+v: %v, want %v", d, err, want)
		}
	}
	refused(whole("r1", 1, stepHash, strings.Repeat("0", 64), true), RefusedContent)
	refused(whole("r1", 1, stepHash, content, false), RefusedScope)
	refused(Decision{RequestID: "r1", Round: 1, Fingerprint: stepHash, Approve: true, Scope: "everything", ExpiresAt: exp}, RefusedScope)
	refused(whole("r1", 2, stepHash, content, true), RefusedStale)
	if r := h.req(t, "r1"); r.State != ReqParked || r.Granted() || !r.UpdatedAt.Equal(parked.UpdatedAt) {
		t.Fatalf("a refused decision changed the request: %+v", r)
	}

	r, err := h.svc.ApplyDecision(ctx, whole("r1", 1, stepHash, content, true))
	if err != nil || r.State != ReqApproved || r.StepHash != stepHash || !r.Granted() || r.GrantedRound != 1 {
		t.Fatalf("whole-request approve: %+v %v", r, err)
	}
	if out := requestOut(r); !out.Granted {
		t.Fatalf("request JSON: %+v", out)
	}

	// The next run claims it with the grant and parks again (a classifier
	// block, or a forged grantable park): no second grant, the step only.
	claimed, token, err := h.svc.Claim(ctx, homelab, "r1", r.Attempt, labInst)
	if err != nil || !claimed.Granted() {
		t.Fatalf("claim of a granted request: %+v %v", claimed, err)
	}
	// A granted run may not send a request, whatever form the call took.
	if _, err := h.svc.Send(ctx, homelab, Send{ID: "child", Kind: KindRequest, Target: "devbox", Text: "x", RunToken: token}); !errors.Is(err, ErrGrantedRequest) {
		t.Fatalf("a granted run sent a request: %v", err)
	}
	again, err := h.svc.Park(ctx, homelab, ParkIn{ID: "r1", Instance: labInst, Token: token, Attempt: claimed.Attempt,
		Tool: "Bash", Step: "rm y", Grantable: true})
	if err != nil || !again.Granted() || WholeRequestOffered(again) {
		t.Fatalf("second park of a granted request: %+v %v", again, err)
	}
	refused(whole("r1", again.ApprovalCycles, sha("rm y"), RequestContentHash(again), true), RefusedScope)
	if r, err := h.decide(t, "r1", true); err != nil || r.State != ReqApproved || r.GrantedRound != 1 {
		t.Fatalf("step approval of a granted request: %+v %v", r, err)
	}

	// A park the listener did not mark grantable takes the step only.
	h.haRequest(t, "r2")
	p2 := h.parkGrantable(t, homelab, labInst, "r2", testStep, false)
	refused(whole("r2", 1, stepHash, RequestContentHash(p2), true), RefusedScope)
	if r, err := h.decide(t, "r2", true); err != nil || r.State != ReqApproved || r.Granted() {
		t.Fatalf("step approval: %+v %v", r, err)
	}

	// Another sender's request is never offered whole, even if its run
	// marks the park grantable: no listener rule would lift.
	h.request(t, "r4", "homeassistant")
	p4 := h.parkGrantable(t, haCaller, haInst, "r4", testStep, true)
	if WholeRequestOffered(p4) {
		t.Fatalf("homelab's request offered whole: %+v", p4)
	}
	refused(whole("r4", 1, stepHash, RequestContentHash(p4), true), RefusedScope)

	// A limit park is never grantable.
	h.haRequest(t, "r3")
	_, token, err = h.svc.Claim(ctx, homelab, "r3", 0, labInst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Park(ctx, homelab, ParkIn{ID: "r3", Instance: labInst, Token: token, Attempt: 1, Kind: ParkLimit, Grantable: true}); err == nil {
		t.Fatal("a grantable limit park was taken")
	}
}

// An approver change clears the grant of every request that has not ended;
// an ended one keeps it as history. Its parked rounds stay grantable for
// the new phone.
func TestApproverChangeClearsGrants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	h.hello(t, homelab, labInst)
	grant := func(id string) Request {
		t.Helper()
		h.haRequest(t, id)
		p := h.parkGrantable(t, homelab, labInst, id, testStep, true)
		r, err := h.svc.ApplyDecision(ctx, Decision{RequestID: id, Round: 1, Fingerprint: stepHash, Approve: true,
			Scope: ScopeRequest, Content: RequestContentHash(p), ExpiresAt: clk.now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	grant("open")
	ended := grant("ended")
	claimed, _, err := h.svc.Claim(ctx, homelab, "ended", ended.Attempt, labInst)
	if err != nil {
		t.Fatal(err)
	}
	if _, discarded, err := h.svc.PostResult(ctx, homelab, ResultIn{ID: "ended", Instance: labInst, Attempt: claimed.Attempt, State: ReqDone}); err != nil || discarded {
		t.Fatalf("finish ended: discarded=%v err=%v", discarded, err)
	}
	h.haRequest(t, "parked")
	h.parkGrantable(t, homelab, labInst, "parked", testStep, true)

	pub, keyID, _ := phoneKey(t, elliptic.P256())
	if _, err := h.svc.EnrolApprover(ctx, EnrolIn{Code: h.svc.MintApproverCode().Code, PublicKey: pub, KeyID: keyID, Name: "iPhone"}); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "open"); r.Granted() {
		t.Fatalf("open request kept its grant: %+v", r)
	}
	if r := h.req(t, "ended"); !r.Granted() {
		t.Fatalf("ended request lost its grant: %+v", r)
	}
	if r := h.req(t, "parked"); r.ApprovalCycles != 2 || !WholeRequestOffered(r) {
		t.Fatalf("parked request after the new phone: %+v", r)
	}
	grantAgain := Decision{RequestID: "open", Round: 1, Fingerprint: stepHash, Approve: true, Scope: ScopeRequest,
		Content: RequestContentHash(h.req(t, "open")), ExpiresAt: clk.now().Add(time.Minute)}
	if _, err := h.svc.ApplyDecision(ctx, grantAgain); err == nil {
		t.Fatal("an old decision granted the request again")
	}
}
