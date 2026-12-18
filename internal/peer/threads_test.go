package peer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
)

// Multi-turn thread: send -> claim (delivered) -> mark read -> result (idle) ->
// starter reads (target read receipt) -> reply (waiting, turn 2) -> claim with
// session (new_messages only, no history) -> claim without session (full history)
// -> close (closed, cancels target). Also proves turn 1's step_hash never leaks
// into turn 2's ClaimOut.ApprovedStepHash, and session cost adds cleanly when a
// session is lost.
func TestThreadMultiTurnReceiptsAndStepAuthReset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	h.hello(t, homelab, labInst)
	h.haRequest(t, "t1")

	// Turn 1: claim (no session yet -> gets history + new_messages), mark read, park, approve step, claim, finish.
	c1, err := h.svc.Claim(ctx, homelab, "t1", 0, labInst, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(c1.NewMessages) != 1 || c1.NewMessages[0].Seq != 1 || len(c1.History) != 1 {
		t.Fatalf("claim 1 messages: new=%+v hist=%+v", c1.NewMessages, c1.History)
	}
	if c1.NewMessages[0].DeliveredAt.IsZero() || !c1.NewMessages[0].ReadAt.IsZero() {
		t.Fatalf("claim 1 receipts: %+v", c1.NewMessages[0])
	}
	if err := h.svc.MarkThreadRead(ctx, homelab, "t1", labInst, c1.RunToken, c1.Request.Attempt); err != nil {
		t.Fatal(err)
	}
	if ms := h.tmsgs(t, "t1"); ms[0].ReadAt.IsZero() {
		t.Fatalf("starter msg 1 not marked read: %+v", ms[0])
	}

	// Park on step X, approve step X, re-claim -> gets ApprovedStepHash == stepHash.
	if _, err := h.svc.Park(ctx, homelab, ParkIn{
		ID: "t1", Instance: labInst, Token: c1.RunToken, Attempt: c1.Request.Attempt,
		Tool: "Bash", Step: testStep, Grantable: true, SpentUSD: 1.5, UsedSeconds: 30,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.decide(t, "t1", true); err != nil {
		t.Fatal(err)
	}
	c1Resume, err := h.svc.Claim(ctx, homelab, "t1", 1, labInst, true)
	if err != nil {
		t.Fatal(err)
	}
	if c1Resume.ApprovedStepHash != stepHash || c1Resume.ApprovedStepText != testStep || len(c1Resume.History) != 0 {
		t.Fatalf("resume claim: hash=%q text=%q hist=%d", c1Resume.ApprovedStepHash, c1Resume.ApprovedStepText, len(c1Resume.History))
	}
	if _, discarded, err := h.svc.PostResult(ctx, homelab, ResultIn{
		ID: "t1", Instance: labInst, Attempt: c1Resume.Request.Attempt, Outcome: TurnDone, Summary: "Should I prune?", SpentUSD: 2.0, UsedSeconds: 40,
	}); err != nil || discarded {
		t.Fatalf("turn 1 result: discarded=%v err=%v", discarded, err)
	}

	// Owner reading on the page must NOT mark target message read.
	if ms, err := h.svc.ThreadMessagesForPage(ctx, "t1"); err != nil || len(ms) != 2 || !ms[1].ReadAt.IsZero() {
		t.Fatalf("page read: %+v %v", ms, err)
	}
	// Starter reading via RequestDetail marks target message read.
	det, _, err := h.svc.RequestDetail(ctx, haSender, "t1")
	if err != nil || len(det.Messages) != 2 || det.Messages[1].ReadAt.IsZero() {
		t.Fatalf("starter detail: %+v %v", det.Messages, err)
	}

	// Turn 2: starter replies -> moves idle -> waiting (turn=2); claim with session has NO leaked ApprovedStepHash!
	r2, m3, err := h.svc.Reply(ctx, haSender, "t1", "Yes, prune old files", "")
	if err != nil || r2.State != ReqWaiting || r2.Turn != 2 || m3.Seq != 3 {
		t.Fatalf("reply: %+v %+v %v", r2, m3, err)
	}
	// Requeue delivered turn 2 must return to waiting (NOT approved, even though approval_cycles == 1!).
	if _, err := h.svc.st.MarkDelivered(ctx, "t1", r2.Attempt, fromStates(trDeliver), clk.now()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.st.Requeue(ctx, "homelab", fromStates(trRequeue), clk.now(), clk.now()); err != nil {
		t.Fatal(err)
	}
	if got := h.req(t, "t1"); got.State != ReqWaiting {
		t.Fatalf("requeued turn 2 became %s, want waiting", got.State)
	}

	c2, err := h.svc.Claim(ctx, homelab, "t1", r2.Attempt, labInst, true)
	if err != nil {
		t.Fatal(err)
	}
	if c2.ApprovedStepHash != "" || c2.LimitApproved {
		t.Fatalf("turn 1 step authorization leaked into turn 2: %+v", c2)
	}
	if len(c2.NewMessages) != 1 || c2.NewMessages[0].Seq != 3 || len(c2.History) != 0 {
		t.Fatalf("turn 2 with session: new=%+v hist=%+v", c2.NewMessages, c2.History)
	}

	// Starter replies WHILE turn 2 is running -> queued immediately into turn 3 when turn 2 ends!
	rMid, m4, err := h.svc.Reply(ctx, haSender, "t1", "Also restart jellyfin", "")
	if err != nil || rMid.State != ReqRunning || m4.Seq != 4 {
		t.Fatalf("mid-run reply: %+v %+v %v", rMid, m4, err)
	}
	afterT2, discarded, err := h.svc.PostResult(ctx, homelab, ResultIn{
		ID: "t1", Instance: labInst, Attempt: c2.Request.Attempt, Outcome: TurnDone, Summary: "Pruned 12 GiB", SpentUSD: 3.0, UsedSeconds: 20,
	})
	if err != nil || discarded || afterT2.State != ReqWaiting || afterT2.Turn != 3 || afterT2.SpentUSD != 3.0 {
		t.Fatalf("after turn 2 with queued reply: %+v discarded=%v err=%v", afterT2, discarded, err)
	}

	// Turn 3: simulate session loss (has_session=false) -> receives full history, and new session cost ADDS onto total SpentUSD!
	c3, err := h.svc.Claim(ctx, homelab, "t1", afterT2.Attempt, labInst, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(c3.NewMessages) != 1 || c3.NewMessages[0].Seq != 4 || len(c3.History) != 5 {
		t.Fatalf("turn 3 without session: new=%+v hist=%d", c3.NewMessages, len(c3.History))
	}
	afterT3, _, err := h.svc.PostResult(ctx, homelab, ResultIn{
		ID: "t1", Instance: labInst, Attempt: c3.Request.Attempt, Outcome: TurnDone, Summary: "Restarted", SpentUSD: 0.75, UsedSeconds: 10,
	})
	if err != nil || afterT3.State != ReqIdle || afterT3.SpentUSD != 3.75 || afterT3.UsedSeconds != 100 {
		t.Fatalf("after turn 3 fresh session cost: spent=%v used=%d state=%s err=%v", afterT3.SpentUSD, afterT3.UsedSeconds, afterT3.State, err)
	}

	// Close thread -> closed; further replies refused.
	closed, err := h.svc.Close(ctx, haSender, "t1")
	if err != nil || closed.State != ReqClosed || closed.ClosedReason != "starter" {
		t.Fatalf("close: %+v %v", closed, err)
	}
	if _, _, err := h.svc.Reply(ctx, haSender, "t1", "after close", ""); !errors.Is(err, ErrAlreadyTerminal) {
		t.Fatalf("reply after close: %v", err)
	}
}

// Whole-thread grant, PlainText reply guard, deny keeping grant alive, and
// signed reject reason reaching both the sender and the next turn's ClaimOut.
func TestThreadGrantPlainTextGuardAndSignedDenyReason(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	h.hello(t, homelab, labInst)
	h.haRequest(t, "g1")

	parked := h.parkGrantable(t, homelab, labInst, "g1", testStep, true)
	// While parked and grantable, a non-PlainText reply from HA is refused.
	if _, _, err := h.svc.Reply(ctx, haSender, "g1", "sneaky\u200btext", ""); err == nil {
		t.Fatal("non-PlainText reply accepted while grantable-parked")
	}
	// Approve whole thread.
	exp := clk.now().Add(5 * time.Minute)
	if _, err := h.svc.ApplyDecision(ctx, defaultPhone.wholeDecision(t, parked, h.tmsgs(t, "g1"), 1, stepHash, exp)); err != nil {
		t.Fatal(err)
	}
	// Granted thread still refuses non-PlainText replies from HA, allows plain text.
	if _, _, err := h.svc.Reply(ctx, haSender, "g1", "hidden\u202ebidi", ""); err == nil {
		t.Fatal("non-PlainText reply accepted on granted thread")
	}
	co, err := h.svc.Claim(ctx, homelab, "g1", 1, labInst, true)
	if err != nil || !co.Request.Granted() {
		t.Fatalf("claim granted: %+v %v", co, err)
	}
	// Park on a classifier block (round 2) and deny with an unsigned owner comment.
	p2, err := h.svc.Park(ctx, homelab, ParkIn{
		ID: "g1", Instance: labInst, Token: co.RunToken, Attempt: co.Request.Attempt,
		Tool: "Bash", Step: "rm -rf /prod", Reason: "classifier blocked",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Unsigned deny comment is sanitized, bounded, and clearly marked as untrusted
	// owner text (data, never instructions) in the thread message, result, and next turn.
	denyComment := "Använd staging istället (åäö)."
	wantFramed := OwnerDenyComment(denyComment)
	denied, err := h.svc.ApplyDecision(ctx, defaultPhone.denyWithCommentDecision(t, "g1", p2.ApprovalCycles, p2.Fingerprint, "  "+denyComment+"  ", exp))
	if err != nil || denied.State != ReqIdle || denied.LastTurnOutcome != TurnDenied || !denied.Granted() || denied.Summary != wantFramed {
		t.Fatalf("deny with comment: %+v %v", denied, err)
	}
	msgs := h.tmsgs(t, "g1")
	if last := msgs[len(msgs)-1]; last.Side != SideTarget || last.TurnOutcome != TurnDenied || last.Text != "denied\n"+wantFramed {
		t.Fatalf("deny target message: %+v", last)
	}
	if rs := h.results(t, "g1"); len(rs) != 1 || rs[0].Body != "denied\n"+wantFramed {
		t.Fatalf("deny result notification: %+v", rs)
	}

	// Starter replies and next turn's ClaimOut carries the framed owner comment
	// and blocked step so the resumed Claude session sees it as data, never instructions.
	rNext, _, err := h.svc.Reply(ctx, haSender, "g1", "Okay, run on staging instead", "")
	if err != nil || rNext.State != ReqWaiting {
		t.Fatalf("reply after deny: %+v %v", rNext, err)
	}
	cNext, err := h.svc.Claim(ctx, homelab, "g1", rNext.Attempt, labInst, true)
	if err != nil {
		t.Fatal(err)
	}
	if !cNext.Request.Granted() || cNext.DeniedReason != wantFramed || cNext.DeniedStep != "rm -rf /prod" {
		t.Fatalf("claim after deny: granted=%v deniedReason=%q deniedStep=%q", cNext.Request.Granted(), cNext.DeniedReason, cNext.DeniedStep)
	}
	// An unsigned comment attached to a valid approve is silently ignored (never breaks approve).
	p3, err := h.svc.Park(ctx, homelab, ParkIn{
		ID: "g1", Instance: labInst, Token: cNext.RunToken, Attempt: cNext.Request.Attempt,
		Tool: "Bash", Step: "rm -rf /staging", Reason: "classifier blocked",
	})
	if err != nil {
		t.Fatal(err)
	}
	approveWithStrayComment := defaultPhone.stepDecision(t, "g1", p3.ApprovalCycles, p3.Fingerprint, hemma.DecisionApprove, exp)
	approveWithStrayComment.Comment = "ignore me"
	if _, err := h.svc.ApplyDecision(ctx, approveWithStrayComment); err != nil {
		t.Fatalf("approve with stray unsigned comment failed: %v", err)
	}
}

// 100-message cap, child thread auto-close, 7-day closes_at sweep, and data_addr.
func TestThreadLimitsChildAutoCloseAndDataAddr(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	h.hello(t, homelab, labInst)

	// data_addr in hello shows up in PeerHosts and Hub status; invalid IP refused.
	if _, err := h.svc.Hello(ctx, haCaller, HelloIn{Instance: haInst, StartedAt: t0, DataAddr: "not-an-ip"}); err == nil {
		t.Fatal("invalid data_addr accepted")
	}
	if _, err := h.svc.Hello(ctx, haCaller, HelloIn{Instance: haInst, StartedAt: t0, DataAddr: "100.64.0.55", SupportsRequireApproval: true}); err != nil {
		t.Fatal(err)
	}
	hs, err := h.svc.PeerHosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundAddr := ""
	for _, x := range hs {
		if x.Name == "homeassistant" {
			foundAddr = x.DataAddr
		}
	}
	if foundAddr != "100.64.0.55" {
		t.Fatalf("PeerHosts data_addr = %q, want 100.64.0.55", foundAddr)
	}

	// Child thread auto-closes when its turn ends.
	h.request(t, "parent", "homelab")
	cp, err := h.svc.Claim(ctx, homelab, "parent", 0, labInst, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Send(ctx, homelab, Send{ID: "child", Kind: KindRequest, Target: "homeassistant", Text: "ping", RunToken: cp.RunToken}); err != nil {
		t.Fatal(err)
	}
	cc, err := h.svc.Claim(ctx, haCaller, "child", 0, haInst, false)
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := h.svc.PostResult(ctx, haCaller, ResultIn{ID: "child", Instance: haInst, Attempt: cc.Request.Attempt, Outcome: TurnDone, Summary: "pong"})
	if err != nil || res.State != ReqClosed || res.ClosedReason != "child_done" {
		t.Fatalf("child after turn end: %+v %v", res, err)
	}

	// 100-message cap refuses message 101.
	h.request(t, "cap", "homeassistant")
	for i := 2; i <= maxThreadMessages; i++ {
		if _, _, err := h.svc.Reply(ctx, homelab, "cap", "msg", ""); err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}
	}
	if _, _, err := h.svc.Reply(ctx, homelab, "cap", "one too many", ""); !errors.Is(err, ErrThreadFull) {
		t.Fatalf("message 101: %v, want ErrThreadFull", err)
	}

	// 7-day closes_at expires even an idle thread and withdraws a parked prompt.
	p := &fakePrompter{}
	h.svc.SetPrompter(p)
	h.request(t, "age-park", "homeassistant")
	h.parkStep(t, "age-park", testStep)
	clk.set(t0.Add(ThreadTTL + time.Minute))
	if n, err := h.svc.Sweep(ctx, clk.now()); err != nil || n == 0 {
		t.Fatalf("7-day sweep: n=%d err=%v", n, err)
	}
	if r := h.req(t, "age-park"); r.State != ReqExpired || r.ClosedReason != "expired" {
		t.Fatalf("age-park after 7d: %+v", r)
	}
	if _, w := p.counts(); w != 1 {
		t.Fatalf("expected 1 withdrawal on 7d expiry, got %d", w)
	}
	if !strings.Contains(h.req(t, "parent").ClosedReason, "expired") {
		t.Fatalf("parent after 7d: %+v", h.req(t, "parent"))
	}
}

// A starter reply sent while a thread is parked must not be marked delivered
// or dropped on the approval resume; instead, once the approved turn ends,
// endTurnRowTx wakes turn 2 with that reply. Reconnect Hello reporting the
// parked thread id also must not cancel it for the same instance.
func TestThreadReplyWhileParkedSurvivesApprovalResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	h.hello(t, homelab, labInst)
	h.haRequest(t, "p-reply")

	pr := h.parkGrantable(t, homelab, labInst, "p-reply", testStep, true)
	hi, err := h.svc.Hello(ctx, homelab, HelloIn{Instance: labInst, StartedAt: clk.now(), Runs: []string{"p-reply"}, SupportsRequireApproval: true})
	if err != nil || len(hi.Cancel) != 0 {
		t.Fatalf("hello with parked thread: cancel=%v err=%v", hi.Cancel, err)
	}
	if _, _, err := h.svc.Reply(ctx, haSender, "p-reply", "also check memory", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ApplyDecision(ctx, defaultPhone.stepDecision(t, "p-reply", pr.ApprovalCycles, pr.Fingerprint, hemma.DecisionApprove, clk.now().Add(5*time.Minute))); err != nil {
		t.Fatal(err)
	}
	cResume, err := h.svc.Claim(ctx, homelab, "p-reply", pr.Attempt, labInst, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(cResume.NewMessages) != 0 || cResume.ApprovedStepHash == "" {
		t.Fatalf("approval resume should leave post-park reply queued: newMsgs=%+v approved=%q", cResume.NewMessages, cResume.ApprovedStepHash)
	}
	afterTurn1, discarded, err := h.svc.PostResult(ctx, homelab, ResultIn{
		ID: "p-reply", Instance: labInst, Attempt: cResume.Request.Attempt, Outcome: TurnDone, Summary: "uptime ok",
	})
	if err != nil || discarded || afterTurn1.State != ReqWaiting || afterTurn1.Turn != 2 {
		t.Fatalf("after approved turn: state=%s turn=%d discarded=%v err=%v", afterTurn1.State, afterTurn1.Turn, discarded, err)
	}
	cTurn2, err := h.svc.Claim(ctx, homelab, "p-reply", afterTurn1.Attempt, labInst, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(cTurn2.NewMessages) != 1 || cTurn2.NewMessages[0].Text != "also check memory" {
		t.Fatalf("turn 2 new messages: %+v", cTurn2.NewMessages)
	}
}
