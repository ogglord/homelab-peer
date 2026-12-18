package peer

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
)

// reachState puts thread id on target into want using only real Service
// transitions (no raw SQL state writes). Returns the latest run token when
// want is running or parked.
func reachState(t *testing.T, h *hub, clk *clock, target Caller, inst, id string, want RequestState) string {
	t.Helper()
	ctx := context.Background()
	h.request(t, id, target.Host)
	if want == ReqWaiting {
		return ""
	}
	if want == ReqDelivered {
		if _, err := h.svc.st.MarkDelivered(ctx, id, 0, fromStates(trDeliver), clk.now()); err != nil {
			t.Fatal(err)
		}
		return ""
	}
	if want == ReqClosed {
		if _, err := h.svc.Close(ctx, homelab, id); err != nil {
			t.Fatal(err)
		}
		return ""
	}
	if want == ReqCancelled {
		if _, err := h.svc.Cancel(ctx, homelab, id); err != nil {
			t.Fatal(err)
		}
		return ""
	}
	if want == ReqExpired {
		clk.set(clk.now().Add(ThreadTTL + time.Minute))
		if n, err := h.svc.Sweep(ctx, clk.now()); err != nil || n == 0 {
			t.Fatalf("expire %s: n=%d err=%v", id, n, err)
		}
		return ""
	}
	co, err := h.svc.Claim(ctx, target, id, 0, inst, false)
	if err != nil {
		t.Fatalf("claim %s: %v", id, err)
	}
	token := co.RunToken
	if want == ReqRunning {
		return token
	}
	if want == ReqIdle {
		if _, discarded, err := h.svc.PostResult(ctx, target, ResultIn{
			ID: id, Instance: inst, Attempt: 1, Outcome: TurnDone, Summary: "done",
		}); err != nil || discarded {
			t.Fatalf("result idle: discarded=%v err=%v", discarded, err)
		}
		return token
	}
	if _, err := h.svc.Park(ctx, target, ParkIn{
		ID: id, Instance: inst, Token: token, Attempt: 1, Tool: "Bash", Step: testStep,
	}); err != nil {
		t.Fatal(err)
	}
	if want == ReqParked {
		return token
	}
	if want == ReqApproved {
		if _, err := h.decide(t, id, true); err != nil {
			t.Fatal(err)
		}
		return token
	}
	t.Fatalf("unsupported state %q", want)
	return ""
}

// The SQLite peer_requests table's state CHECK constraints must match the
// Go transition table's states, turn-less states (idle + ended) and ended states.
func TestSchemaStateCheckMatchesLifecycleTable(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	ddl, err := h.st.TableSQL(context.Background(), "peer_requests")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`state IN \(([^)]+)\)`)
	matches := re.FindAllStringSubmatch(ddl, -1)
	if len(matches) != 3 {
		t.Fatalf("expected 3 state IN (...) clauses in peer_requests DDL, got %d:\n%s", len(matches), ddl)
	}
	parse := func(list string) []string {
		var out []string
		for _, part := range strings.Split(list, ",") {
			out = append(out, strings.Trim(strings.TrimSpace(part), "'"))
		}
		slices.Sort(out)
		return out
	}
	wantAll := AllStates()
	slices.Sort(wantAll)
	if got := parse(matches[0][1]); !slices.Equal(got, wantAll) {
		t.Fatalf("schema state CHECK %v != Go AllStates %v", got, wantAll)
	}
	wantNoDeadline := append([]string{string(ReqIdle)}, EndedStates()...)
	slices.Sort(wantNoDeadline)
	if got := parse(matches[1][1]); !slices.Equal(got, wantNoDeadline) {
		t.Fatalf("schema deadline CHECK %v != Go idle+EndedStates %v", got, wantNoDeadline)
	}
	wantEnded := EndedStates()
	slices.Sort(wantEnded)
	if got := parse(matches[2][1]); !slices.Equal(got, wantEnded) {
		t.Fatalf("schema ended CHECK %v != Go EndedStates %v", got, wantEnded)
	}
}

// Every row of lifecycleTable is exercised: an allowed from-state transitions
// to the expected to-state, and a disallowed from-state is refused without
// changing the row. All subtests share one in-memory hub with distinct hosts
// and thread ids so the test stays fast.
func TestLifecycleTransitionTable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)

	type env struct {
		target Caller
		inst   string
		id     string
	}
	mkEnv := func(t *testing.T, name string) env {
		t.Helper()
		host := "host-" + name
		c := caller(host, []Kind{KindResult, KindStatus})
		inst := "inst-" + name
		h.hello(t, c, inst)
		return env{target: c, inst: inst, id: "req-" + name}
	}

	type rowCase struct {
		allow func(t *testing.T, e env)
		deny  func(t *testing.T, e env)
	}
	cases := map[transitionName]rowCase{
		trSend: {
			allow: func(t *testing.T, e env) {
				res, err := h.svc.Send(ctx, homelab, Send{ID: e.id, Kind: KindRequest, Target: e.target.Host, Text: "hi"})
				if err != nil || res.State != OutcomeStored || h.req(t, e.id).State != ReqWaiting {
					t.Fatalf("send: %+v %v", res, err)
				}
			},
			deny: func(t *testing.T, e env) {
				if _, err := h.svc.Send(ctx, e.target, Send{ID: e.id, Kind: KindRequest, Target: "homelab", Text: "hi"}); err != ErrNotPermitted {
					t.Fatalf("unpermitted send: %v", err)
				}
			},
		},
		trReceived: {
			allow: func(t *testing.T, e env) {
				h.connect(t, e.target, e.inst, true)
				h.connect(t, homelab, "homelab-lc", false)
				h.sendFiles(t, e.id, e.target.Host, fileA)
				h.report(t, e.target, e.id, fileA, ReportReceived)
				if r := h.req(t, e.id); r.State != ReqWaiting {
					t.Fatalf("received: %s", r.State)
				}
			},
			deny: func(t *testing.T, e env) {
				h.connect(t, e.target, e.inst, true)
				h.connect(t, homelab, "homelab-lc", false)
				h.sendFiles(t, e.id, e.target.Host, fileA)
				if _, err := h.svc.Close(ctx, homelab, e.id); err != nil {
					t.Fatal(err)
				}
				h.report(t, e.target, e.id, fileA, ReportReceived)
				if r := h.req(t, e.id); r.State != ReqClosed {
					t.Fatalf("received after close: %s", r.State)
				}
			},
		},
		trFileFail: {
			allow: func(t *testing.T, e env) {
				h.connect(t, e.target, e.inst, true)
				h.connect(t, homelab, "homelab-lc", false)
				h.sendFiles(t, e.id, e.target.Host, fileA)
				h.report(t, e.target, e.id, fileA, ReportHashMismatch)
				if r := h.req(t, e.id); r.State != ReqIdle || r.Reason != FailFileFailed {
					t.Fatalf("file_fail: %+v", r)
				}
			},
			deny: func(t *testing.T, e env) {
				h.connect(t, e.target, e.inst, true)
				h.connect(t, homelab, "homelab-lc", false)
				h.sendFiles(t, e.id, e.target.Host, fileA)
				if _, err := h.svc.Cancel(ctx, homelab, e.id); err != nil {
					t.Fatal(err)
				}
				h.report(t, homelab, e.id, fileA, ReportMissing)
				if r := h.req(t, e.id); r.State != ReqCancelled {
					t.Fatalf("file_fail after cancel: %s", r.State)
				}
			},
		},
		trDeliver: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				ok, err := h.svc.st.MarkDelivered(ctx, e.id, 0, fromStates(trDeliver), clk.now())
				if err != nil || !ok || h.req(t, e.id).State != ReqDelivered {
					t.Fatalf("deliver: ok=%v err=%v state=%s", ok, err, h.req(t, e.id).State)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqRunning)
				ok, err := h.svc.st.MarkDelivered(ctx, e.id, 1, fromStates(trDeliver), clk.now())
				if err != nil || ok || h.req(t, e.id).State != ReqRunning {
					t.Fatalf("deliver from running: ok=%v err=%v state=%s", ok, err, h.req(t, e.id).State)
				}
			},
		},
		trRequeue: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqDelivered)
				hosts, err := h.svc.st.Requeue(ctx, e.target.Host, fromStates(trRequeue), clk.now(), clk.now())
				if err != nil || len(hosts) != 1 || h.req(t, e.id).State != ReqWaiting {
					t.Fatalf("requeue: hosts=%v err=%v state=%s", hosts, err, h.req(t, e.id).State)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqParked)
				hosts, err := h.svc.st.Requeue(ctx, e.target.Host, fromStates(trRequeue), clk.now(), clk.now())
				if err != nil || len(hosts) != 0 || h.req(t, e.id).State != ReqParked {
					t.Fatalf("requeue from parked: hosts=%v err=%v state=%s", hosts, err, h.req(t, e.id).State)
				}
			},
		},
		trClaim: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				co, err := h.svc.Claim(ctx, e.target, e.id, 0, e.inst, false)
				if err != nil || co.RunToken == "" || co.Request.State != ReqRunning {
					t.Fatalf("claim: %+v %v", co, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqParked)
				if _, err := h.svc.Claim(ctx, e.target, e.id, 1, e.inst, false); err != ErrNotClaimable {
					t.Fatalf("claim from parked: %v", err)
				}
			},
		},
		trPark: {
			allow: func(t *testing.T, e env) {
				tok := reachState(t, h, clk, e.target, e.inst, e.id, ReqRunning)
				r, err := h.svc.Park(ctx, e.target, ParkIn{ID: e.id, Instance: e.inst, Token: tok, Attempt: 1, Tool: "Bash", Step: testStep})
				if err != nil || r.State != ReqParked {
					t.Fatalf("park: %+v %v", r, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				if _, err := h.svc.Park(ctx, e.target, ParkIn{ID: e.id, Instance: e.inst, Token: "tok", Attempt: 1, Tool: "Bash", Step: testStep}); err != ErrNotRunning {
					t.Fatalf("park from waiting: %v", err)
				}
			},
		},
		trResult: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqRunning)
				r, discarded, err := h.svc.PostResult(ctx, e.target, ResultIn{ID: e.id, Instance: e.inst, Attempt: 1, Outcome: TurnDone})
				if err != nil || discarded || r.State != ReqIdle || r.LastTurnOutcome != TurnDone {
					t.Fatalf("result: %+v discarded=%v err=%v", r, discarded, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqParked)
				r, discarded, err := h.svc.PostResult(ctx, e.target, ResultIn{ID: e.id, Instance: e.inst, Attempt: 1, Outcome: TurnDone})
				if err != nil || !discarded || r.State != ReqParked {
					t.Fatalf("result from parked: %+v discarded=%v err=%v", r, discarded, err)
				}
			},
		},
		trLose: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqRunning)
				now := clk.now().Add(runExpiry)
				won, err := h.svc.transitionEndTurn(ctx, trLose, TurnEndSpec{ID: e.id, DueBy: &now, Outcome: TurnFailed, Reason: FailTimeout, Now: now})
				if err != nil || !won || h.req(t, e.id).State != ReqIdle || h.req(t, e.id).Reason != FailTimeout {
					t.Fatalf("lose: won=%v err=%v req=%+v", won, err, h.req(t, e.id))
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				won, err := h.svc.transitionEndTurn(ctx, trLose, TurnEndSpec{ID: e.id, Outcome: TurnFailed, Reason: FailListenerLost, Now: clk.now()})
				if err != nil || won || h.req(t, e.id).State != ReqWaiting {
					t.Fatalf("lose from waiting: won=%v err=%v state=%s", won, err, h.req(t, e.id).State)
				}
			},
		},
		trRejectGate: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				h.svc.failGateUnverified(ctx, e.id)
				if r := h.req(t, e.id); r.State != ReqIdle || r.Reason != FailGateUnverified {
					t.Fatalf("reject_gate: %+v", r)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqRunning)
				h.svc.failGateUnverified(ctx, e.id)
				if r := h.req(t, e.id); r.State != ReqRunning {
					t.Fatalf("reject_gate from running: %+v", r)
				}
			},
		},
		trApprove: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqParked)
				if r, err := h.decide(t, e.id, true); err != nil || r.State != ReqApproved {
					t.Fatalf("approve: %+v %v", r, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqRunning)
				if _, err := h.svc.ApplyDecision(ctx, defaultPhone.stepDecision(t, e.id, 1, stepHash, hemma.DecisionApprove, clk.now().Add(time.Minute))); err != RefusedNotParked {
					t.Fatalf("approve from running: %v", err)
				}
			},
		},
		trDeny: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqParked)
				if r, err := h.decide(t, e.id, false); err != nil || r.State != ReqIdle || r.LastTurnOutcome != TurnDenied {
					t.Fatalf("deny: %+v %v", r, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				if _, err := h.svc.ApplyDecision(ctx, defaultPhone.stepDecision(t, e.id, 1, stepHash, hemma.DecisionDeny, clk.now().Add(time.Minute))); err != RefusedNotParked {
					t.Fatalf("deny from waiting: %v", err)
				}
			},
		},
		trExpireTurn: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				now := clk.now().Add(QueueTTL + time.Minute)
				won, err := h.svc.transitionEndTurn(ctx, trExpireTurn, TurnEndSpec{ID: e.id, DueBy: &now, Outcome: TurnExpired, MarkDelivered: true, Now: now})
				if err != nil || !won || h.req(t, e.id).State != ReqIdle || h.req(t, e.id).LastTurnOutcome != TurnExpired {
					t.Fatalf("expire_turn: won=%v err=%v req=%+v", won, err, h.req(t, e.id))
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqClosed)
				won, err := h.svc.transitionEndTurn(ctx, trExpireTurn, TurnEndSpec{ID: e.id, Outcome: TurnExpired, Now: clk.now()})
				if err != nil || won || h.req(t, e.id).State != ReqClosed {
					t.Fatalf("expire_turn from closed: won=%v err=%v state=%s", won, err, h.req(t, e.id).State)
				}
			},
		},
		trReply: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqIdle)
				r, m, err := h.svc.Reply(ctx, homelab, e.id, "follow up", "")
				if err != nil || r.State != ReqWaiting || r.Turn != 2 || m.Seq != 3 {
					t.Fatalf("reply: %+v %+v %v", r, m, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqClosed)
				if _, _, err := h.svc.Reply(ctx, homelab, e.id, "too late", ""); err != ErrAlreadyTerminal {
					t.Fatalf("reply to closed: %v", err)
				}
			},
		},
		trClose: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqIdle)
				if r, err := h.svc.Close(ctx, homelab, e.id); err != nil || r.State != ReqClosed {
					t.Fatalf("close: %+v %v", r, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqCancelled)
				if _, err := h.svc.Close(ctx, homelab, e.id); err != ErrAlreadyTerminal {
					t.Fatalf("close from cancelled: %v", err)
				}
			},
		},
		trCancel: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				if r, err := h.svc.Cancel(ctx, homelab, e.id); err != nil || r.State != ReqCancelled {
					t.Fatalf("cancel: %+v %v", r, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqClosed)
				if _, err := h.svc.Cancel(ctx, homelab, e.id); err != ErrAlreadyTerminal {
					t.Fatalf("cancel from closed: %v", err)
				}
			},
		},
		trExpireThread: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqIdle)
				now := clk.now().Add(ThreadTTL + time.Minute)
				won, err := h.svc.transitionExpireThread(ctx, e.id, now)
				if err != nil || !won || h.req(t, e.id).State != ReqExpired {
					t.Fatalf("expire_thread: won=%v err=%v state=%s", won, err, h.req(t, e.id).State)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqClosed)
				won, err := h.svc.transitionExpireThread(ctx, e.id, clk.now().Add(ThreadTTL+time.Minute))
				if err != nil || won || h.req(t, e.id).State != ReqClosed {
					t.Fatalf("expire_thread from closed: won=%v err=%v state=%s", won, err, h.req(t, e.id).State)
				}
			},
		},
	}

	if len(cases) != len(lifecycleTable) {
		t.Fatalf("test covers %d transitions, lifecycleTable has %d", len(cases), len(lifecycleTable))
	}
	for _, tr := range lifecycleTable {
		tc, ok := cases[tr.name]
		if !ok {
			t.Fatalf("lifecycleTable row %q has no test case", tr.name)
		}
		t.Run(string(tr.name)+"/allow", func(t *testing.T) { tc.allow(t, mkEnv(t, string(tr.name)+"-allow")) })
		t.Run(string(tr.name)+"/deny", func(t *testing.T) { tc.deny(t, mkEnv(t, string(tr.name)+"-deny")) })
	}
}

// Behaviour fix #1: cancelling a thread that was not running (waiting or
// parked) does not push the host's queue; cancelling a running thread does.
func TestCancelNonRunningDoesNotPushQueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	h, clk := reqHub(t)
	h.hello(t, haCaller, haInst)
	reachState(t, h, clk, haCaller, haInst, "r-wait", ReqWaiting)
	reachState(t, h, clk, haCaller, haInst, "r-deliv", ReqDelivered)
	if _, err := h.svc.Cancel(ctx, homelab, "r-wait"); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "r-deliv"); r.State != ReqDelivered {
		t.Fatalf("cancelling waiting pushed queue: r-deliv state = %s, want delivered", r.State)
	}

	reachState(t, h, clk, haCaller, haInst, "r-park", ReqParked)
	if _, err := h.svc.st.MarkDelivered(ctx, "r-deliv", 0, fromStates(trDeliver), clk.now()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Cancel(ctx, homelab, "r-park"); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "r-deliv"); r.State != ReqDelivered {
		t.Fatalf("cancelling parked pushed queue: r-deliv state = %s, want delivered", r.State)
	}

	reachState(t, h, clk, haCaller, haInst, "r-run", ReqRunning)
	if _, err := h.svc.Cancel(ctx, homelab, "r-run"); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "r-deliv"); r.State != ReqWaiting {
		t.Fatalf("cancelling running did not push queue: r-deliv state = %s, want waiting", r.State)
	}
}

// Cancelling a thread that was previously parked, then approved and claimed
// again (now running), must not withdraw the already-decided prompt.
func TestCancelApprovedRunningDoesNotWithdrawOldPrompt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	p := &fakePrompter{}
	h.svc.SetPrompter(p)
	h.hello(t, haCaller, haInst)
	reachState(t, h, clk, haCaller, haInst, "r1", ReqApproved)
	if _, err := h.svc.Claim(ctx, haCaller, "r1", 1, haInst, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Cancel(ctx, homelab, "r1"); err != nil {
		t.Fatal(err)
	}
	if _, withdrawn := p.counts(); withdrawn != 0 {
		t.Fatalf("cancelling a running re-run withdrew %d old prompts: %+v", withdrawn, p.withdrawn)
	}
}
