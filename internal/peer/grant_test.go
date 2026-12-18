package peer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
	"github.com/ogglord/homelab-peer/internal/peerdata"
)

func TestWholeThreadOffered(t *testing.T) {
	t.Parallel()
	base := Request{ID: "r1", Sender: "homeassistant", Target: "homelab", Text: "check the disks",
		State: ReqParked, ParkKind: ParkStep, ParkGrantable: true, ParkedSeq: 1, RequireApproval: true}
	msg1 := func(text string) []ThreadMessage {
		return []ThreadMessage{{ThreadID: "r1", Seq: 1, Side: SideStarter, Text: text}}
	}
	if !WholeThreadOffered(base, msg1(base.Text)) {
		t.Fatal("a grantable step park is not offered")
	}
	at := func(n int) string { return strings.Repeat("a", n) }
	for name, change := range map[string]func(*Request, *[]ThreadMessage){
		"not grantable":         func(r *Request, _ *[]ThreadMessage) { r.ParkGrantable = false },
		"limit park":            func(r *Request, _ *[]ThreadMessage) { r.ParkKind = ParkLimit },
		"granted already":       func(r *Request, _ *[]ThreadMessage) { r.GrantedRound = 1 },
		"approved, not parked":  func(r *Request, _ *[]ThreadMessage) { r.State = ReqApproved },
		"text over 4000 units":  func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = strings.Repeat("😀", 2000) + "a" },
		"invalid UTF-8":         func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "a\xffb" },
		"sender with a space":   func(r *Request, _ *[]ThreadMessage) { r.Sender = "home assistant" },
		"host with a newline":   func(r *Request, _ *[]ThreadMessage) { r.Target = "homelab\nx" },
		"id of 65 characters":   func(r *Request, _ *[]ThreadMessage) { r.ID = at(65) },
		"empty sender":          func(r *Request, _ *[]ThreadMessage) { r.Sender = "" },
		"no require_approval":   func(r *Request, _ *[]ThreadMessage) { r.RequireApproval = false },
		"non-ASCII target name": func(r *Request, _ *[]ThreadMessage) { r.Target = "hömelab" },
		"tag characters":        func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "check the disks\U000E0072\U000E006D" },
		"zero-width space":      func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "check\u200bthe disks" },
		"bidi override":         func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "check \u202edisks" },
		"control character":     func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "check\rthe disks" },
		"private use":           func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "check \ue000" },
		"em space":              func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "check\u2003the disks" },
		"hangul filler":         func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "check\n\u3164\n\u3164\nrm -rf /" },
		"two blank lines":       func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "check the disks\n\n \nthen rm -rf /" },
		"17 spaces":             func(_ *Request, ms *[]ThreadMessage) { (*ms)[0].Text = "check" + strings.Repeat(" ", 17) + "x" },
		"no starter messages":   func(_ *Request, ms *[]ThreadMessage) { *ms = nil },
		"21 starter messages": func(r *Request, ms *[]ThreadMessage) {
			r.ParkedSeq = 21
			*ms = nil
			for i := int64(1); i <= 21; i++ {
				*ms = append(*ms, ThreadMessage{ThreadID: "r1", Seq: i, Side: SideStarter, Text: "ok"})
			}
		},
	} {
		r := base
		ms := msg1(base.Text)
		change(&r, &ms)
		if WholeThreadOffered(r, ms) {
			t.Errorf("%s: offered", name)
		}
	}
	for _, text := range []string{
		"", "Kolla diskutrymmet på homelab.\n\nSvara med det du hittar.\n",
		"step 1:\n\tgit log -5\n" + strings.Repeat(" ", 16) + "indented", "日本語のテキスト ✓",
	} {
		if !WholeThreadOffered(base, msg1(text)) {
			t.Errorf("text %q: not offered", text)
		}
	}
	r := base
	r.ID = at(64)
	if !WholeThreadOffered(r, msg1(strings.Repeat("😀", 2000))) {
		t.Error("exactly 4000 UTF-16 units and a 64-character id: not offered")
	}
	// Trusted sender with RequireApproval gets the same whole-thread offer.
	trusted := base
	trusted.Sender, trusted.RequireApproval = "devbox", true
	if !WholeThreadOffered(trusted, msg1("check the disks")) {
		t.Error("trusted sender with RequireApproval: not offered")
	}
	if WholeThreadOffered(trusted, msg1("check\u200bthe disks")) {
		t.Error("trusted sender with RequireApproval and non-PlainText: offered")
	}
}

var haSender = roleCaller("homeassistant", peerdata.RoleLimited)

// haRequest sends thread id from Home Assistant (a limited host) to homelab.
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
	co, err := h.svc.Claim(context.Background(), target, id, at, inst, false)
	if err != nil {
		t.Fatalf("claim %s: %v", id, err)
	}
	r, err := h.svc.Park(context.Background(), target, ParkIn{ID: id, Instance: inst, Token: co.RunToken, Attempt: at + 1,
		Tool: "Bash", Step: step, Grantable: grantable})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (h *hub) tmsgs(t *testing.T, id string) []ThreadMessage {
	t.Helper()
	ms, err := h.svc.st.ThreadMessages(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

// A whole-thread approval: refused unless the park offers it and the phone's
// v2 signature binds the stored starter messages; applied, it approves the
// step once and grants the thread, which later rounds cannot grant again.
func TestWholeThreadApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	h.hello(t, homelab, labInst)
	h.hello(t, haCaller, haInst)
	h.haRequest(t, "r1")
	parked := h.parkGrantable(t, homelab, labInst, "r1", testStep, true)
	msgs1 := h.tmsgs(t, "r1")
	if !parked.ParkGrantable || !WholeThreadOffered(parked, msgs1) {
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
	otherMsgs := []ThreadMessage{{ThreadID: "r1", Seq: 1, Side: SideStarter, Text: "just check uptime"}}
	refused(defaultPhone.wholeDecision(t, parked, otherMsgs, 1, stepHash, exp), RefusedBadSignature)

	// Step signature upgraded to scope=thread fails signature check.
	upgraded := defaultPhone.stepDecision(t, "r1", 1, stepHash, hemma.DecisionApprove, exp)
	upgraded.Scope = hemma.ScopeThread
	refused(upgraded, RefusedBadSignature)

	// Whole-thread signature with scope dropped fails closed.
	dropped := defaultPhone.wholeDecision(t, parked, msgs1, 1, stepHash, exp)
	dropped.Scope = ""
	refused(dropped, RefusedBadSignature)

	// Whole-thread deny and unknown scope are refused as bad scope.
	wholeDeny := defaultPhone.wholeDecision(t, parked, msgs1, 1, stepHash, exp)
	wholeDeny.Decision = hemma.DecisionDeny
	refused(wholeDeny, RefusedBadScope)

	badScope := defaultPhone.wholeDecision(t, parked, msgs1, 1, stepHash, exp)
	badScope.Scope = "request" // retired scope
	refused(badScope, RefusedBadScope)

	refused(defaultPhone.wholeDecision(t, parked, msgs1, 2, stepHash, exp), RefusedStale)
	unknown := parked
	unknown.ID = "nope"
	refused(defaultPhone.wholeDecision(t, unknown, msgs1, 1, stepHash, exp), RefusedUnknown)
	if r := h.req(t, "r1"); r.State != ReqParked || r.Granted() || !r.UpdatedAt.Equal(parked.UpdatedAt) {
		t.Fatalf("a refused decision changed the thread: %+v", r)
	}

	wholeD := defaultPhone.wholeDecision(t, parked, msgs1, 1, stepHash, exp)
	r, err := h.svc.ApplyDecision(ctx, wholeD)
	if err != nil || r.State != ReqApproved || r.StepHash != stepHash || !r.Granted() || r.GrantedRound != 1 || r.GrantedScope != hemma.ScopeThread {
		t.Fatalf("whole-thread approve: %+v %v", r, err)
	}
	if out := requestOut(r); !out.Granted || out.GrantedScope == nil || *out.GrantedScope != hemma.ScopeThread {
		t.Fatalf("request JSON: %+v", out)
	}
	// Exact replay of the whole-thread approval is idempotent; a step decision
	// for the same round is not a replay and is refused.
	if rep, err := h.svc.ApplyDecision(ctx, wholeD); err != nil || rep.State != ReqApproved || !rep.Granted() {
		t.Fatalf("replay whole-thread approve: %+v %v", rep, err)
	}
	refused(defaultPhone.stepDecision(t, "r1", 1, stepHash, hemma.DecisionApprove, exp), RefusedNotParked)

	// The next run claims it with the grant and parks again (a classifier
	// block, or a forged grantable park): no second grant, the step only.
	co, err := h.svc.Claim(ctx, homelab, "r1", r.Attempt, labInst, true)
	if err != nil || !co.Request.Granted() || co.ApprovedStepHash != stepHash {
		t.Fatalf("claim of a granted thread: %+v %v", co, err)
	}
	// A granted run may not send a request, whatever form the call took.
	if _, err := h.svc.Send(ctx, homelab, Send{ID: "child", Kind: KindRequest, Target: "devbox", Text: "x", RunToken: co.RunToken}); !errors.Is(err, ErrGrantedRequest) {
		t.Fatalf("a granted run sent a request: %v", err)
	}
	again, err := h.svc.Park(ctx, homelab, ParkIn{ID: "r1", Instance: labInst, Token: co.RunToken, Attempt: co.Request.Attempt,
		Tool: "Bash", Step: "rm y", Grantable: true})
	if err != nil || !again.Granted() || WholeThreadOffered(again, h.tmsgs(t, "r1")) {
		t.Fatalf("second park of a granted thread: %+v %v", again, err)
	}
	refused(defaultPhone.wholeDecision(t, again, h.tmsgs(t, "r1"), again.ApprovalCycles, sha("rm y"), exp), RefusedScope)
	if r, err := h.decide(t, "r1", true); err != nil || r.State != ReqApproved || r.GrantedRound != 1 {
		t.Fatalf("step approval of a granted thread: %+v %v", r, err)
	}

	// A park the listener did not mark grantable takes the step only.
	h.haRequest(t, "r2")
	p2 := h.parkGrantable(t, homelab, labInst, "r2", testStep, false)
	msgs2 := h.tmsgs(t, "r2")
	refused(defaultPhone.wholeDecision(t, p2, msgs2, 1, stepHash, exp), RefusedScope)
	if r, err := h.decide(t, "r2", true); err != nil || r.State != ReqApproved || r.Granted() {
		t.Fatalf("step approval: %+v %v", r, err)
	}
	refused(defaultPhone.wholeDecision(t, p2, msgs2, 1, stepHash, exp), RefusedNotParked)
	if r := h.req(t, "r2"); r.Granted() {
		t.Fatalf("granted after the round was decided: %+v", r)
	}

	// Old phone (v1 step approval on a grantable park) approves step only, grants nothing.
	h.haRequest(t, "r5")
	p5 := h.parkGrantable(t, homelab, labInst, "r5", testStep, true)
	if r, err := h.svc.ApplyDecision(ctx, defaultPhone.stepDecision(t, "r5", 1, stepHash, hemma.DecisionApprove, exp)); err != nil || r.State != ReqApproved || r.Granted() {
		t.Fatalf("old phone v1 step approval on grantable park: %+v %v", r, err)
	}
	refused(defaultPhone.wholeDecision(t, p5, h.tmsgs(t, "r5"), 1, stepHash, exp), RefusedNotParked)

	// Another sender's thread is never offered whole, even if its run marks
	// the park grantable: no listener rule would lift.
	h.request(t, "r4", "homeassistant")
	p4 := h.parkGrantable(t, haCaller, haInst, "r4", testStep, true)
	if WholeThreadOffered(p4, h.tmsgs(t, "r4")) {
		t.Fatalf("homelab's thread offered whole: %+v", p4)
	}
	refused(defaultPhone.wholeDecision(t, p4, h.tmsgs(t, "r4"), 1, stepHash, exp), RefusedScope)

	// A limit park is never grantable.
	h.haRequest(t, "r3")
	co3, err := h.svc.Claim(ctx, homelab, "r3", 0, labInst, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Park(ctx, homelab, ParkIn{ID: "r3", Instance: labInst, Token: co3.RunToken, Attempt: 1, Kind: ParkLimit, Grantable: true}); err == nil {
		t.Fatal("a grantable limit park was taken")
	}
}

// An approver change clears the grant of every open thread (including idle);
// a closed thread keeps it as history. Parked rounds stay grantable for the
// new phone.
func TestApproverChangeClearsGrants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	h.hello(t, homelab, labInst)
	grant := func(id string) Request {
		t.Helper()
		h.haRequest(t, id)
		p := h.parkGrantable(t, homelab, labInst, id, testStep, true)
		r, err := h.svc.ApplyDecision(ctx, defaultPhone.wholeDecision(t, p, h.tmsgs(t, id), 1, stepHash, clk.now().Add(time.Minute)))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	openReq := grant("open")
	idleReq := grant("idle")
	coIdle, err := h.svc.Claim(ctx, homelab, "idle", idleReq.Attempt, labInst, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, discarded, err := h.svc.PostResult(ctx, homelab, ResultIn{ID: "idle", Instance: labInst, Attempt: coIdle.Request.Attempt, Outcome: TurnDone}); err != nil || discarded {
		t.Fatalf("finish idle turn: discarded=%v err=%v", discarded, err)
	}
	ended := grant("ended")
	coEnd, err := h.svc.Claim(ctx, homelab, "ended", ended.Attempt, labInst, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, discarded, err := h.svc.PostResult(ctx, homelab, ResultIn{ID: "ended", Instance: labInst, Attempt: coEnd.Request.Attempt, Outcome: TurnDone}); err != nil || discarded {
		t.Fatalf("finish ended turn: discarded=%v err=%v", discarded, err)
	}
	if _, err := h.svc.Close(ctx, haSender, "ended"); err != nil {
		t.Fatal(err)
	}
	h.haRequest(t, "parked")
	h.parkGrantable(t, homelab, labInst, "parked", testStep, true)

	otherPhone.enrol(t, h, "iPhone")
	if r := h.req(t, "open"); r.Granted() || r.GrantedScope != "" {
		t.Fatalf("open thread kept its grant: %+v", r)
	}
	if r := h.req(t, "idle"); r.Granted() || r.GrantedScope != "" {
		t.Fatalf("idle thread kept its grant: %+v", r)
	}
	if r := h.req(t, "ended"); !r.Granted() {
		t.Fatalf("closed thread lost its grant: %+v", r)
	}
	if r := h.req(t, "parked"); r.ApprovalCycles != 2 || !WholeThreadOffered(r, h.tmsgs(t, "parked")) {
		t.Fatalf("parked thread after the new phone: %+v", r)
	}
	grantAgain := defaultPhone.wholeDecision(t, openReq, h.tmsgs(t, "open"), 1, stepHash, clk.now().Add(time.Minute))
	if _, err := h.svc.ApplyDecision(ctx, grantAgain); err == nil {
		t.Fatal("an old decision granted the thread again")
	}
	// Re-enrolling the original phone and replaying round 1 is read-only and
	// never restores the cleared grant.
	defaultPhone.enrol(t, h, "Original iPhone")
	if rep, err := h.svc.ApplyDecision(ctx, grantAgain); err != nil || rep.Granted() {
		t.Fatalf("replay after re-enrol: %+v %v", rep, err)
	}
	if r := h.req(t, "open"); r.Granted() {
		t.Fatalf("open thread had its grant restored by replay: %+v", r)
	}
}

// --require-approval records immutably on the hub row, gives a trusted sender
// the same whole-thread offer and grant bounds as a limited host's, and fails
// clearly instead of running silently when the target listener does not
// advertise support.
func TestRequireApprovalHubAndOldListener(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	devbox := caller("devbox", allKinds)
	h.hello(t, homelab, labInst)

	if _, err := h.svc.Send(ctx, devbox, Send{ID: "st-ra", Kind: KindStatus, Target: "homelab", Phase: "info", RequireApproval: true}); err == nil {
		t.Fatal("status with RequireApproval accepted")
	}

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
	if !WholeThreadOffered(parked, h.tmsgs(t, "ra1")) {
		t.Fatalf("require_approval park not offered whole: %+v", parked)
	}
	approved, err := h.svc.ApplyDecision(ctx, defaultPhone.wholeDecision(t, parked, h.tmsgs(t, "ra1"), 1, stepHash, clk.now().Add(time.Minute)))
	if err != nil || approved.State != ReqApproved || !approved.Granted() {
		t.Fatalf("whole-thread approve on require_approval: %+v %v", approved, err)
	}
	co, err := h.svc.Claim(ctx, homelab, "ra1", approved.Attempt, labInst, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Send(ctx, homelab, Send{ID: "ra-child", Kind: KindRequest, Target: "devbox", Text: "x", RunToken: co.RunToken}); !errors.Is(err, ErrGrantedRequest) {
		t.Fatalf("granted require_approval run sent a child request: %v", err)
	}

	// Old listener (hello without supports_require_approval):
	if res, err := h.svc.Send(ctx, devbox, Send{ID: "ra-queued", Kind: KindRequest, Target: "homeassistant", Text: "uptime", RequireApproval: true}); err != nil || res.State != OutcomeStored {
		t.Fatalf("send queued require_approval: %+v %v", res, err)
	}
	if r := h.req(t, "ra-queued"); r.State != ReqWaiting {
		t.Fatalf("offline target should stay waiting, got %+v", r)
	}
	h.request(t, "normal-old", "homeassistant")
	if _, err := h.svc.Hello(ctx, haCaller, HelloIn{Instance: haInst, StartedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "ra-queued"); r.State != ReqIdle || r.LastTurnOutcome != TurnFailed || r.Reason != FailGateUnverified || !strings.Contains(r.Summary, "--require-approval") {
		t.Fatalf("queued require_approval on old listener: %+v", r)
	}
	if r := h.req(t, "normal-old"); r.State != ReqWaiting {
		t.Fatalf("normal request failed on old listener: %+v", r)
	}
	if _, err := h.svc.Send(ctx, devbox, Send{ID: "ra-live-old", Kind: KindRequest, Target: "homeassistant", Text: "uptime", RequireApproval: true}); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "ra-live-old"); r.State != ReqIdle || r.LastTurnOutcome != TurnFailed || r.Reason != FailGateUnverified || !strings.Contains(r.Summary, "--require-approval") {
		t.Fatalf("live require_approval on old listener: %+v", r)
	}
	// Defense in depth: approved require_approval cannot be claimed after downgrade.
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
	if _, err := h.svc.Claim(ctx, haCaller, "ra-down", 1, "ha-old-2", false); !errors.Is(err, ErrNotClaimable) {
		t.Fatalf("old listener claimed approved require_approval request: %v", err)
	}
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
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(pushed) != 1 || pushed[0] != "normal-old" {
		t.Fatalf("old listener stream pushed %v, want [normal-old] only", pushed)
	}
	if r := h.req(t, "ra-down"); r.State != ReqApproved {
		t.Fatalf("ra-down state changed on old listener stream: %+v", r)
	}
}
