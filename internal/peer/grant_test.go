package peer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
)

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
	// A trusted sender with RequireApproval gets the same whole-request offer
	// and PlainText / FitsPromptText checks as UntrustedSender.
	trusted := base
	trusted.Sender, trusted.RequireApproval = "devbox", true
	if !WholeRequestOffered(trusted) {
		t.Error("trusted sender with RequireApproval: not offered")
	}
	trusted.Text = "check\u200bthe disks"
	if WholeRequestOffered(trusted) {
		t.Error("trusted sender with RequireApproval and non-PlainText: offered")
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
// phone's v2 signature binds the stored request's content; applied, it
// approves the step once and grants the request, which later rounds cannot
// grant again.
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
	exp := clk.now().Add(time.Minute)
	refused := func(d hemma.Decision, want DecisionRefused) {
		t.Helper()
		_, err := h.svc.ApplyDecision(ctx, d)
		var got DecisionRefused
		if !errors.As(err, &got) || got != want {
			t.Fatalf("%+v: %v, want %v", d, err, want)
		}
	}

	// Phone shown another text: content hash differs, signature fails.
	otherText := parked
	otherText.Text = "just check uptime"
	refused(defaultPhone.wholeDecision(t, otherText, 1, stepHash, exp), RefusedBadSignature)

	// Step signature upgraded to scope=request fails signature check.
	upgraded := defaultPhone.stepDecision(t, "r1", 1, stepHash, hemma.DecisionApprove, exp)
	upgraded.Scope = hemma.ScopeRequest
	refused(upgraded, RefusedBadSignature)

	// Whole-request signature with scope dropped (old Hemma hub) fails closed.
	dropped := defaultPhone.wholeDecision(t, parked, 1, stepHash, exp)
	dropped.Scope = ""
	refused(dropped, RefusedBadSignature)

	// Whole-request deny and unknown scope are refused as bad scope.
	wholeDeny := defaultPhone.wholeDecision(t, parked, 1, stepHash, exp)
	wholeDeny.Decision = hemma.DecisionDeny
	refused(wholeDeny, RefusedBadScope)

	badScope := defaultPhone.wholeDecision(t, parked, 1, stepHash, exp)
	badScope.Scope = "everything"
	refused(badScope, RefusedBadScope)

	refused(defaultPhone.wholeDecision(t, parked, 2, stepHash, exp), RefusedStale)
	unknown := parked
	unknown.ID = "nope"
	refused(defaultPhone.wholeDecision(t, unknown, 1, stepHash, exp), RefusedUnknown)
	if r := h.req(t, "r1"); r.State != ReqParked || r.Granted() || !r.UpdatedAt.Equal(parked.UpdatedAt) {
		t.Fatalf("a refused decision changed the request: %+v", r)
	}

	wholeD := defaultPhone.wholeDecision(t, parked, 1, stepHash, exp)
	r, err := h.svc.ApplyDecision(ctx, wholeD)
	if err != nil || r.State != ReqApproved || r.StepHash != stepHash || !r.Granted() || r.GrantedRound != 1 {
		t.Fatalf("whole-request approve: %+v %v", r, err)
	}
	if out := requestOut(r); !out.Granted {
		t.Fatalf("request JSON: %+v", out)
	}
	// Exact replay of the whole-request approval is idempotent; a step
	// decision for the same round is not a replay and is refused.
	if rep, err := h.svc.ApplyDecision(ctx, wholeD); err != nil || rep.State != ReqApproved || !rep.Granted() {
		t.Fatalf("replay whole-request approve: %+v %v", rep, err)
	}
	refused(defaultPhone.stepDecision(t, "r1", 1, stepHash, hemma.DecisionApprove, exp), RefusedNotParked)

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
	refused(defaultPhone.wholeDecision(t, again, again.ApprovalCycles, sha("rm y"), exp), RefusedScope)
	if r, err := h.decide(t, "r1", true); err != nil || r.State != ReqApproved || r.GrantedRound != 1 {
		t.Fatalf("step approval of a granted request: %+v %v", r, err)
	}

	// A park the listener did not mark grantable takes the step only.
	h.haRequest(t, "r2")
	p2 := h.parkGrantable(t, homelab, labInst, "r2", testStep, false)
	refused(defaultPhone.wholeDecision(t, p2, 1, stepHash, exp), RefusedScope)
	if r, err := h.decide(t, "r2", true); err != nil || r.State != ReqApproved || r.Granted() {
		t.Fatalf("step approval: %+v %v", r, err)
	}
	// A whole-request approval after the round's step approval is not a replay.
	refused(defaultPhone.wholeDecision(t, p2, 1, stepHash, exp), RefusedNotParked)
	if r := h.req(t, "r2"); r.Granted() {
		t.Fatalf("granted after the round was decided: %+v", r)
	}

	// Old phone (v1 step approval on a grantable park) approves step only, grants nothing.
	h.haRequest(t, "r5")
	p5 := h.parkGrantable(t, homelab, labInst, "r5", testStep, true)
	if r, err := h.svc.ApplyDecision(ctx, defaultPhone.stepDecision(t, "r5", 1, stepHash, hemma.DecisionApprove, exp)); err != nil || r.State != ReqApproved || r.Granted() {
		t.Fatalf("old phone v1 step approval on grantable park: %+v %v", r, err)
	}
	refused(defaultPhone.wholeDecision(t, p5, 1, stepHash, exp), RefusedNotParked)

	// Another sender's request is never offered whole, even if its run
	// marks the park grantable: no listener rule would lift.
	h.request(t, "r4", "homeassistant")
	p4 := h.parkGrantable(t, haCaller, haInst, "r4", testStep, true)
	if WholeRequestOffered(p4) {
		t.Fatalf("homelab's request offered whole: %+v", p4)
	}
	refused(defaultPhone.wholeDecision(t, p4, 1, stepHash, exp), RefusedScope)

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
		r, err := h.svc.ApplyDecision(ctx, defaultPhone.wholeDecision(t, p, 1, stepHash, clk.now().Add(time.Minute)))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	openReq := grant("open")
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

	otherPhone.enrol(t, h, "iPhone")
	if r := h.req(t, "open"); r.Granted() {
		t.Fatalf("open request kept its grant: %+v", r)
	}
	if r := h.req(t, "ended"); !r.Granted() {
		t.Fatalf("ended request lost its grant: %+v", r)
	}
	if r := h.req(t, "parked"); r.ApprovalCycles != 2 || !WholeRequestOffered(r) {
		t.Fatalf("parked request after the new phone: %+v", r)
	}
	grantAgain := defaultPhone.wholeDecision(t, openReq, 1, stepHash, clk.now().Add(time.Minute))
	if _, err := h.svc.ApplyDecision(ctx, grantAgain); err == nil {
		t.Fatal("an old decision granted the request again")
	}
	if r := h.req(t, "open"); r.Granted() {
		t.Fatalf("open request was granted again: %+v", r)
	}
	// Even if the original phone key is re-enrolled, replaying the round-1
	// whole-request decision is read-only and never restores the cleared grant.
	defaultPhone.enrol(t, h, "Original iPhone")
	if rep, err := h.svc.ApplyDecision(ctx, grantAgain); err != nil || rep.Granted() {
		t.Fatalf("replay after re-enrol: %+v %v", rep, err)
	}
	if r := h.req(t, "open"); r.Granted() {
		t.Fatalf("open request had its grant restored by replay: %+v", r)
	}
}

// --require-approval records immutably on the hub row, gives a trusted sender
// the same whole-request offer and grant bounds as UntrustedSender, and fails
// clearly instead of running silently when the target listener does not
// advertise support.
func TestRequireApprovalHubAndOldListener(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	devbox := caller("devbox", allKinds)
	h.hello(t, homelab, labInst)

	// Status messages reject require_approval.
	if _, err := h.svc.Send(ctx, devbox, Send{ID: "st-ra", Kind: KindStatus, Target: "homelab", Phase: "info", RequireApproval: true}); err == nil {
		t.Fatal("status with RequireApproval accepted")
	}

	// Trusted sender with RequireApproval: stored on row, retry without flag
	// cannot loosen it, park offers whole-request approval, grant applies.
	if res, err := h.svc.Send(ctx, devbox, Send{ID: "ra1", Kind: KindRequest, Target: "homelab", Text: "run uptime then df -h /", RequireApproval: true}); err != nil || res.State != OutcomeStored {
		t.Fatalf("send require_approval: %+v %v", res, err)
	}
	if res, err := h.svc.Send(ctx, devbox, Send{ID: "ra1", Kind: KindRequest, Target: "homelab", Text: "run uptime then df -h /", RequireApproval: false}); err != nil || !res.Replayed {
		t.Fatalf("replay without flag: %+v %v", res, err)
	}
	if r := h.req(t, "ra1"); !r.RequireApproval || !requestOut(r).RequireApproval {
		t.Fatalf("RequireApproval lost or omitted on wire: %+v", r)
	}
	parked := h.parkGrantable(t, homelab, labInst, "ra1", testStep, true)
	if !WholeRequestOffered(parked) {
		t.Fatalf("require_approval park not offered whole: %+v", parked)
	}
	approved, err := h.svc.ApplyDecision(ctx, defaultPhone.wholeDecision(t, parked, 1, stepHash, clk.now().Add(time.Minute)))
	if err != nil || approved.State != ReqApproved || !approved.Granted() {
		t.Fatalf("whole-request approve on require_approval: %+v %v", approved, err)
	}
	_, token, err := h.svc.Claim(ctx, homelab, "ra1", approved.Attempt, labInst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Send(ctx, homelab, Send{ID: "ra-child", Kind: KindRequest, Target: "devbox", Text: "x", RunToken: token}); !errors.Is(err, ErrGrantedRequest) {
		t.Fatalf("granted require_approval run sent a child request: %v", err)
	}

	// Old listener (hello without supports_require_approval):
	// 1. Queued while target is offline, then old listener connects -> fails clearly.
	if res, err := h.svc.Send(ctx, devbox, Send{ID: "ra-queued", Kind: KindRequest, Target: "homeassistant", Text: "uptime", RequireApproval: true}); err != nil || res.State != OutcomeStored {
		t.Fatalf("send queued require_approval: %+v %v", res, err)
	}
	if r := h.req(t, "ra-queued"); r.State != ReqWaiting {
		t.Fatalf("offline target should stay waiting, got %+v", r)
	}
	// Normal HA request without RequireApproval stays claimable by an old listener.
	h.request(t, "normal-old", "homeassistant")
	if _, err := h.svc.Hello(ctx, haCaller, HelloIn{Instance: haInst, StartedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "ra-queued"); r.State != ReqFailed || r.Reason != FailGateUnverified || !strings.Contains(r.Summary, "--require-approval") {
		t.Fatalf("queued require_approval on old listener: %+v", r)
	}
	if r := h.req(t, "normal-old"); r.State != ReqWaiting {
		t.Fatalf("normal request failed on old listener: %+v", r)
	}
	// 2. Sent while old listener is already connected -> fails immediately.
	if _, err := h.svc.Send(ctx, devbox, Send{ID: "ra-live-old", Kind: KindRequest, Target: "homeassistant", Text: "uptime", RequireApproval: true}); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "ra-live-old"); r.State != ReqFailed || r.Reason != FailGateUnverified || !strings.Contains(r.Summary, "--require-approval") {
		t.Fatalf("live require_approval on old listener: %+v", r)
	}
	// 3. Defense in depth: an approved require_approval request cannot be claimed
	// after the target downgrades to an old listener.
	h.hello(t, haCaller, "ha-new")
	if _, err := h.svc.Send(ctx, devbox, Send{ID: "ra-down", Kind: KindRequest, Target: "homeassistant", Text: "uptime", RequireApproval: true}); err != nil {
		t.Fatal(err)
	}
	pDown := h.parkGrantable(t, haCaller, "ha-new", "ra-down", testStep, true)
	if _, err := h.svc.ApplyDecision(ctx, defaultPhone.stepDecision(t, "ra-down", 1, pDown.Fingerprint, hemma.DecisionApprove, clk.now().Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Hello(ctx, haCaller, HelloIn{Instance: "ha-old-2", StartedAt: t0.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.svc.Claim(ctx, haCaller, "ra-down", 1, "ha-old-2"); !errors.Is(err, ErrNotClaimable) {
		t.Fatalf("old listener claimed approved require_approval request: %v", err)
	}
	// 4. An old listener's stream skips approved require_approval requests
	// during replay while still receiving normal requests.
	sub, err := h.svc.Subscribe(ctx, haCaller, "ha-old-2", 0)
	if err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithCancel(ctx)
	var pushed []string
	if err := sub.Run(sctx, func(Message) error { return nil }, func(r Request) error {
		pushed = append(pushed, r.ID)
		cancel()
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	if len(pushed) != 1 || pushed[0] != "normal-old" {
		t.Fatalf("old listener stream pushed %v, want [normal-old] only", pushed)
	}
	if r := h.req(t, "ra-down"); r.State != ReqApproved {
		t.Fatalf("ra-down state changed on old listener stream: %+v", r)
	}
}
