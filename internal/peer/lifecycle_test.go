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

// reachState puts request id on target into want using only real Service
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
	if want == ReqCancelled {
		if _, err := h.svc.Cancel(ctx, homelab, id); err != nil {
			t.Fatal(err)
		}
		return ""
	}
	if want == ReqExpired {
		clk.set(clk.now().Add(QueueTTL + time.Minute))
		if n, err := h.svc.Sweep(ctx, clk.now()); err != nil || n == 0 {
			t.Fatalf("expire %s: n=%d err=%v", id, n, err)
		}
		return ""
	}
	_, token, err := h.svc.Claim(ctx, target, id, 0, inst)
	if err != nil {
		t.Fatalf("claim %s: %v", id, err)
	}
	if want == ReqRunning {
		return token
	}
	if want == ReqDone || want == ReqFailed {
		var reason FailReason
		if want == ReqFailed {
			reason = FailRunFailed
		}
		if _, discarded, err := h.svc.PostResult(ctx, target, ResultIn{
			ID: id, Instance: inst, Attempt: 1, State: want, Reason: reason,
		}); err != nil || discarded {
			t.Fatalf("result %s: discarded=%v err=%v", want, discarded, err)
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
	if want == ReqApproved || want == ReqDenied {
		if _, err := h.decide(t, id, want == ReqApproved); err != nil {
			t.Fatal(err)
		}
		return token
	}
	t.Fatalf("unsupported state %q", want)
	return ""
}

// The SQLite peer_requests table's state CHECK constraints must match the
// Go transition table's states and ended states.
func TestSchemaStateCheckMatchesLifecycleTable(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	ddl, err := h.st.TableSQL(context.Background(), "peer_requests")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`state IN \(([^)]+)\)`)
	matches := re.FindAllStringSubmatch(ddl, -1)
	if len(matches) != 2 {
		t.Fatalf("expected 2 state IN (...) clauses in peer_requests DDL, got %d:\n%s", len(matches), ddl)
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
	wantEnded := EndedStates()
	slices.Sort(wantEnded)
	if got := parse(matches[1][1]); !slices.Equal(got, wantEnded) {
		t.Fatalf("schema ended CHECK %v != Go EndedStates %v", got, wantEnded)
	}
}

// Every row of lifecycleTable is exercised: an allowed from-state transitions
// to the expected to-state, and a disallowed from-state is refused without
// changing the row. All subtests share one in-memory hub with distinct hosts
// and request ids so the test stays fast.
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
				r, tok, err := h.svc.Claim(ctx, e.target, e.id, 0, e.inst)
				if err != nil || tok == "" || r.State != ReqRunning {
					t.Fatalf("claim: %+v %v", r, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqParked)
				if _, _, err := h.svc.Claim(ctx, e.target, e.id, 1, e.inst); err != ErrNotClaimable {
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
				r, discarded, err := h.svc.PostResult(ctx, e.target, ResultIn{ID: e.id, Instance: e.inst, Attempt: 1, State: ReqDone})
				if err != nil || discarded || r.State != ReqDone {
					t.Fatalf("result: %+v discarded=%v err=%v", r, discarded, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqParked)
				r, discarded, err := h.svc.PostResult(ctx, e.target, ResultIn{ID: e.id, Instance: e.inst, Attempt: 1, State: ReqDone})
				if err != nil || !discarded || r.State != ReqParked {
					t.Fatalf("result from parked: %+v discarded=%v err=%v", r, discarded, err)
				}
			},
		},
		trLose: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqRunning)
				now := clk.now().Add(runExpiry)
				won, err := h.svc.transitionFinish(ctx, trLose, FinishSpec{ID: e.id, DueBy: &now, To: ReqFailed, Reason: FailTimeout, Now: now})
				if err != nil || !won || h.req(t, e.id).State != ReqFailed {
					t.Fatalf("lose: won=%v err=%v state=%s", won, err, h.req(t, e.id).State)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				won, err := h.svc.transitionFinish(ctx, trLose, FinishSpec{ID: e.id, To: ReqFailed, Reason: FailListenerLost, Now: clk.now()})
				if err != nil || won || h.req(t, e.id).State != ReqWaiting {
					t.Fatalf("lose from waiting: won=%v err=%v state=%s", won, err, h.req(t, e.id).State)
				}
			},
		},
		trRejectGate: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				h.svc.failGateUnverified(ctx, e.id)
				if r := h.req(t, e.id); r.State != ReqFailed || r.Reason != FailGateUnverified {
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
				if r, err := h.decide(t, e.id, false); err != nil || r.State != ReqDenied {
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
		trCancel: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				if r, err := h.svc.Cancel(ctx, homelab, e.id); err != nil || r.State != ReqCancelled {
					t.Fatalf("cancel: %+v %v", r, err)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqDone)
				if _, err := h.svc.Cancel(ctx, homelab, e.id); err != ErrAlreadyTerminal {
					t.Fatalf("cancel from done: %v", err)
				}
			},
		},
		trExpire: {
			allow: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqWaiting)
				now := clk.now().Add(QueueTTL + time.Minute)
				won, err := h.svc.transitionFinish(ctx, trExpire, FinishSpec{ID: e.id, DueBy: &now, To: ReqExpired, Now: now})
				if err != nil || !won || h.req(t, e.id).State != ReqExpired {
					t.Fatalf("expire: won=%v err=%v state=%s", won, err, h.req(t, e.id).State)
				}
			},
			deny: func(t *testing.T, e env) {
				reachState(t, h, clk, e.target, e.inst, e.id, ReqDone)
				won, err := h.svc.transitionFinish(ctx, trExpire, FinishSpec{ID: e.id, To: ReqExpired, Now: clk.now()})
				if err != nil || won || h.req(t, e.id).State != ReqDone {
					t.Fatalf("expire from done: won=%v err=%v state=%s", won, err, h.req(t, e.id).State)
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

// Behaviour fix #1: cancelling a request that was not running (waiting or
// parked) does not push the host's queue; cancelling a running request does.
func TestCancelNonRunningDoesNotPushQueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Waiting request cancelled: a delivered sibling stays delivered (no requeue/push).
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

	// Parked request cancelled: sibling delivered after the park stays delivered.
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

	// Running request cancelled: host queue IS pushed (delivered sibling requeues to waiting).
	reachState(t, h, clk, haCaller, haInst, "r-run", ReqRunning)
	if _, err := h.svc.Cancel(ctx, homelab, "r-run"); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "r-deliv"); r.State != ReqWaiting {
		t.Fatalf("cancelling running did not push queue: r-deliv state = %s, want waiting", r.State)
	}
}

// Cancelling a request that was previously parked, then approved and claimed
// again (now running), must not withdraw the already-decided prompt.
func TestCancelApprovedRunningDoesNotWithdrawOldPrompt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	p := &fakePrompter{}
	h.svc.SetPrompter(p)
	h.hello(t, haCaller, haInst)
	reachState(t, h, clk, haCaller, haInst, "r1", ReqApproved)
	if _, _, err := h.svc.Claim(ctx, haCaller, "r1", 1, haInst); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Cancel(ctx, homelab, "r1"); err != nil {
		t.Fatal(err)
	}
	if _, withdrawn := p.counts(); withdrawn != 0 {
		t.Fatalf("cancelling a running re-run withdrew %d old prompts: %+v", withdrawn, p.withdrawn)
	}
}
