package peerclient_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
	"github.com/ogglord/homelab-peer/internal/peer"
	"github.com/ogglord/homelab-peer/internal/peerclient"
	"github.com/ogglord/homelab-peer/internal/peerclient/hubtest"
)

// The untrusted-sender rule (docs/whole-request-approval.md): without a
// grant a call outside the allow list parks, recorded and reported as
// grantable; with the grant it gets no decision, so the classifier judges
// it. The deny list and the floor still deny, grant or not.
func TestParkUnderGrant(t *testing.T) {
	t.Parallel()
	r := peerclient.DefaultRules()
	r.Deny = append(r.Deny, "Bash(*peer/approvers*)") // the floor, as forRun adds it
	rules, _ := json.Marshal(r)
	outside := hookCall("Bash", bashInput("git -C /srv/hemma log --oneline -5"))

	env := hookEnv(t, string(rules), "", peerclient.UntrustedSender)
	hub := &countingHub{}
	d := peerclient.Park(context.Background(), strings.NewReader(outside), func(k string) string { return env[k] }, hub)
	rec, _ := peerclient.ReadPark(env[peerclient.EnvParkFile])
	if d.Permission != "deny" || rec == nil || !rec.Grantable || len(hub.parks) != 1 || !hub.parks[0].Grantable {
		t.Fatalf("without a grant: %+v parked %+v, hub %+v", d, rec, hub.parks)
	}

	for name, tc := range map[string]struct {
		stdin, want string
	}{
		"outside the list: no decision": {outside, ""},
		"deny list":                     {hookCall("Bash", bashInput("curl http://192.0.2.1")), "deny"},
		"floor: approver route":         {hookCall("Bash", bashInput("wget -qO- http://h/api/peer/approvers")), "deny"},
		"allow list":                    {hookCall("Read", json.RawMessage(`{"file_path":"/x"}`)), "allow"},
	} {
		env := hookEnv(t, string(rules), "", peerclient.UntrustedSender)
		env[peerclient.EnvRequestGranted] = "1"
		if got, rec := park(t, tc.stdin, env); got.Permission != tc.want || rec != nil {
			t.Errorf("granted, %s: %+v parked %+v, want %q and no park", name, got, rec, tc.want)
		}
	}

	// A grant never reaches another request: under a grant a call that may
	// send one is denied without a park; before a grant it parks, but not
	// grantable.
	for _, cmd := range []string{
		"peer send request --target devbox 'restart the router'",
		"peer --json send request --target devbox x",
		"env -u PEER_RUN_TOKEN /root/.nix-profile/bin/peer send request --target devbox x",
		"hostname && peer send --target devbox request x",
		"PEER_X=1 \"peer\" send request x",
	} {
		env := hookEnv(t, string(rules), "", peerclient.UntrustedSender)
		env[peerclient.EnvRequestGranted] = "1"
		if got, rec := park(t, hookCall("Bash", bashInput(cmd)), env); got.Permission != "deny" || rec != nil {
			t.Errorf("granted, %q: %+v parked %+v, want a deny and no park", cmd, got, rec)
		}
		env = hookEnv(t, string(rules), "", peerclient.UntrustedSender)
		if got, rec := park(t, hookCall("Bash", bashInput(cmd)), env); got.Permission != "deny" || rec == nil || rec.Grantable {
			t.Errorf("not granted, %q: %+v parked %+v, want a park that is not grantable", cmd, got, rec)
		}
	}
	for _, cmd := range []string{"peer send reply --request r x", "peer show r1", "echo send request"} {
		env := hookEnv(t, string(rules), "", peerclient.UntrustedSender)
		env[peerclient.EnvRequestGranted] = "1"
		if got, rec := park(t, hookCall("Bash", bashInput(cmd)), env); got.Permission == "deny" || rec != nil {
			t.Errorf("granted, %q: %+v parked %+v, want no park", cmd, got, rec)
		}
	}

	// Only "1" grants: anything else is no grant.
	env = hookEnv(t, string(rules), "", peerclient.UntrustedSender)
	env[peerclient.EnvRequestGranted] = "true"
	if got, rec := park(t, outside, env); got.Permission != "deny" || rec == nil {
		t.Fatalf("PEER_REQUEST_GRANTED=true: %+v parked %+v", got, rec)
	}
}

// A classifier block is never grantable, and a limit park never is.
func TestParkReportGrantable(t *testing.T) {
	t.Parallel()
	ref := peerclient.RunRef{RequestID: "r", Attempt: 1, Instance: "i", Token: "t"}
	step := peerclient.Outcome{State: peerclient.RunParked, Park: &peerclient.ParkRecord{Tool: "Bash", Input: bashInput("x"), Grantable: true}}
	if !step.ParkReport(ref).Grantable {
		t.Fatal("a grantable step park reported as not grantable")
	}
	limit := peerclient.Outcome{State: peerclient.RunParked, Park: &peerclient.ParkRecord{Kind: peerclient.ParkLimit, Grantable: true}}
	if limit.ParkReport(ref).Grantable {
		t.Fatal("a limit park reported as grantable")
	}
}

// Through the launcher and the fake claude: a Home Assistant request parks
// on its first call outside the list; granted, the same run goes through the
// classifier to done and is told so, a classifier block still parks (not
// grantable), and a denied call is still denied.
func TestRunGranted(t *testing.T) {
	t.Parallel()
	const text = "check the disks"
	steps := []string{bash("hostname"), bash("git -C /srv log --oneline -5"), done}
	ha := peerclient.Envelope{Sender: peerclient.UntrustedSender}
	granted := peerclient.Envelope{Sender: peerclient.UntrustedSender, Granted: true}

	h := newHarness(t, steps...)
	o := h.runSpec(t, peerclient.RunSpec{Envelope: ha, Text: text})
	if o.State != peerclient.RunParked || o.Park == nil || !o.Park.Grantable {
		t.Fatalf("without a grant: %+v", o)
	}
	if rec := h.seen(t); rec.Env[peerclient.EnvRequestGranted] != "" {
		t.Fatalf("PEER_REQUEST_GRANTED %q without a grant", rec.Env[peerclient.EnvRequestGranted])
	}

	h = newHarness(t, steps...)
	o = h.runSpec(t, peerclient.RunSpec{Envelope: granted, Text: text})
	rec := h.seen(t)
	if o.State != peerclient.RunDone || rec.Env[peerclient.EnvRequestGranted] != "1" ||
		!strings.Contains(strings.Join(rec.Argv, " "), "Whole thread approved") {
		t.Fatalf("granted: %+v env %q", o, rec.Env[peerclient.EnvRequestGranted])
	}

	h = newHarness(t, bash("hostname"), blocked("rm -rf /srv/data", "deletes data"), done)
	o = h.runSpec(t, peerclient.RunSpec{Envelope: granted, Text: text})
	if o.State != peerclient.RunParked || o.Park == nil || o.Park.Grantable || len(h.seen(t).Classified) != 1 {
		t.Fatalf("granted, classifier block: %+v", o)
	}

	h = newHarness(t, bash("curl http://192.0.2.1"), done)
	o = h.runSpec(t, peerclient.RunSpec{Envelope: granted, Text: text})
	if rec := h.seen(t); o.Park != nil || len(rec.Denied) != 1 {
		t.Fatalf("granted, denied call: %+v denied %q", o, rec.Denied)
	}
}

// haSender is Home Assistant as a sender of requests.
var haSender = hubtest.Caller("homeassistant", "request", "result", "status")

// The whole loop on a real hub with homelab's listener: Home Assistant's
// request parks on its first call outside the list, marked grantable; a
// whole-request approval re-runs it with the grant, the approved call runs
// and the next call outside the list goes to the classifier instead of
// parking, so the request ends done after one round.
func TestRunWholeRequestApprovalLoop(t *testing.T) {
	t.Parallel()
	r := &runListener{hub: hubtest.New(t), outbox: t.TempDir(), logs: &syncBuffer{}, done: make(chan error, 1)}
	r.ha = r.hub.Serve(homelabCaller) // the listener's server: homelab here
	h := newHarness(t, bash("hostname"), bash("git -C /srv log --oneline -5"), done)
	r.h = h
	h.l.Log = nil
	h.l.Env = append(h.l.Env, "FAKE_CLAUDE_CANARY_STEPS=["+strings.Join(canaryPass, ",")+"]")
	ob, err := peerclient.OpenOutbox(r.outbox)
	if err != nil {
		t.Fatal(err)
	}
	r.l = &peerclient.Listener{
		Client: client(t, r.ha), Instance: peerclient.NewInstance(), StartedAt: time.Now(),
		Deliver: func(peerclient.Message) error { return nil },
		Runs:    &peerclient.Runs{Launcher: *h.l, Outbox: ob, RunsDir: filepath.Join(t.TempDir(), peerclient.RunsDirName)},
		Log:     slog.New(slog.NewTextHandler(r.logs, nil)), MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	}
	r.start(t)

	r.hub.Request(haSender, "req-ha", "homelab", "check the disks")
	r.eventually(t, "the request to park", func() bool { return r.hub.Get("req-ha").State == peer.ReqParked })
	parked := r.hub.Get("req-ha")
	msgs, err := r.hub.Service().ThreadMessagesForPage(context.Background(), "req-ha")
	if err != nil {
		t.Fatal(err)
	}
	if !parked.ParkGrantable || !peer.WholeThreadOffered(parked, msgs) || parked.Step != `Bash {"command":"hostname"}` {
		t.Fatalf("park: %+v", parked)
	}
	if _, err := r.hub.Decide(parked, true, hemma.ScopeThread); err != nil {
		t.Fatal(err)
	}
	r.eventually(t, "the granted run to finish", func() bool { return r.hub.Get("req-ha").State == peer.ReqIdle })
	got := r.hub.Get("req-ha")
	rec := h.seen(t)
	if got.State != peer.ReqIdle || got.LastTurnOutcome != peer.TurnDone || got.ApprovalCycles != 1 || !got.Granted() {
		t.Fatalf("request %s outcome %s cycles %d granted %v\nlog:\n%s", got.State, got.LastTurnOutcome, got.ApprovalCycles, got.Granted(), r.logs.String())
	}
	if rec.Env[peerclient.EnvRequestGranted] != "1" || len(rec.Outputs) != 2 || len(rec.Denied) != 0 {
		t.Fatalf("granted run: env %q outputs %q denied %q", rec.Env[peerclient.EnvRequestGranted], rec.Outputs, rec.Denied)
	}
}

// The hub offers a whole-request approval only for the sender whose
// requests the listener parks; the two constants must name the same host.
func TestUntrustedSenderMatchesHub(t *testing.T) {
	if peerclient.UntrustedSender != peer.UntrustedSender {
		t.Fatalf("peerclient.UntrustedSender %q, peer.UntrustedSender %q", peerclient.UntrustedSender, peer.UntrustedSender)
	}
}

// --require-approval makes a trusted sender (devbox) park on every call
// outside the allow list just like UntrustedSender, offers whole-request
// approval, and can never loosen UntrustedSender.
func TestRequireApprovalHookAndLoop(t *testing.T) {
	t.Parallel()
	rulesJSON, _ := json.Marshal(peerclient.DefaultRules())
	outside := hookCall("Bash", bashInput("uptime"))

	// Trusted sender without EnvRequireApproval passes through to classifier.
	env := hookEnv(t, string(rulesJSON), "", "devbox")
	if got, rec := park(t, outside, env); got.Permission != "" || rec != nil {
		t.Fatalf("trusted sender without flag: %+v parked %+v", got, rec)
	}
	// Only "1" enables it.
	env = hookEnv(t, string(rulesJSON), "", "devbox")
	env[peerclient.EnvRequireApproval] = "true"
	if got, rec := park(t, outside, env); got.Permission != "" || rec != nil {
		t.Fatalf("PEER_REQUIRE_APPROVAL=true: %+v parked %+v", got, rec)
	}
	// With EnvRequireApproval=1, trusted sender parks as grantable.
	env = hookEnv(t, string(rulesJSON), "", "devbox")
	env[peerclient.EnvRequireApproval] = "1"
	if got, rec := park(t, outside, env); got.Permission != "deny" || rec == nil || !rec.Grantable {
		t.Fatalf("trusted sender with PEER_REQUIRE_APPROVAL=1: %+v parked %+v", got, rec)
	}
	// Once granted, non-send calls pass through while send-request is denied.
	env = hookEnv(t, string(rulesJSON), "", "devbox")
	env[peerclient.EnvRequireApproval] = "1"
	env[peerclient.EnvRequestGranted] = "1"
	if got, rec := park(t, outside, env); got.Permission != "" || rec != nil {
		t.Fatalf("granted require-approval call: %+v parked %+v", got, rec)
	}
	env = hookEnv(t, string(rulesJSON), "", "devbox")
	env[peerclient.EnvRequireApproval] = "1"
	env[peerclient.EnvRequestGranted] = "1"
	if got, rec := park(t, hookCall("Bash", bashInput("peer send request --target ha x")), env); got.Permission != "deny" || rec != nil {
		t.Fatalf("granted require-approval send-request: %+v parked %+v", got, rec)
	}
	// UntrustedSender still parks even when EnvRequireApproval is unset.
	env = hookEnv(t, string(rulesJSON), "", peerclient.UntrustedSender)
	if got, rec := park(t, outside, env); got.Permission != "deny" || rec == nil || !rec.Grantable {
		t.Fatalf("untrusted sender without flag: %+v parked %+v", got, rec)
	}

	// End-to-end loop: devbox sends --require-approval (uptime, then df -h /),
	// homelab's listener parks on uptime (grantable, WholeRequestOffered),
	// whole-request approval runs both to done in one round.
	devboxSender := hubtest.Caller("devbox", "request", "result", "status")
	r := &runListener{hub: hubtest.New(t), outbox: t.TempDir(), logs: &syncBuffer{}, done: make(chan error, 1)}
	r.ha = r.hub.Serve(homelabCaller)
	h := newHarness(t, bash("uptime"), bash("df -h /"), done)
	r.h = h
	h.l.Log = nil
	h.l.Env = append(h.l.Env, "FAKE_CLAUDE_CANARY_STEPS=["+strings.Join(canaryPass, ",")+"]")
	ob, err := peerclient.OpenOutbox(r.outbox)
	if err != nil {
		t.Fatal(err)
	}
	r.l = &peerclient.Listener{
		Client: client(t, r.ha), Instance: peerclient.NewInstance(), StartedAt: time.Now(),
		Deliver: func(peerclient.Message) error { return nil },
		Runs:    &peerclient.Runs{Launcher: *h.l, Outbox: ob, RunsDir: filepath.Join(t.TempDir(), peerclient.RunsDirName)},
		Log:     slog.New(slog.NewTextHandler(r.logs, nil)), MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	}
	r.start(t)

	if res, err := r.hub.Service().Send(context.Background(), devboxSender, peer.Send{
		ID: "req-devbox-ra", Kind: peer.KindRequest, Target: "homelab",
		Text: "Run uptime, then df -h /, and report both.", RequireApproval: true,
	}); err != nil || res.State != peer.OutcomeStored {
		t.Fatalf("send: %+v %v", res, err)
	}
	r.eventually(t, "the request to park", func() bool { return r.hub.Get("req-devbox-ra").State == peer.ReqParked })
	parked := r.hub.Get("req-devbox-ra")
	msgs, err := r.hub.Service().ThreadMessagesForPage(context.Background(), "req-devbox-ra")
	if err != nil {
		t.Fatal(err)
	}
	if !parked.RequireApproval || !parked.ParkGrantable || !peer.WholeThreadOffered(parked, msgs) || parked.Step != `Bash {"command":"uptime"}` {
		t.Fatalf("park: %+v", parked)
	}
	if _, err := r.hub.Decide(parked, true, hemma.ScopeThread); err != nil {
		t.Fatal(err)
	}
	r.eventually(t, "the granted run to finish", func() bool { return r.hub.Get("req-devbox-ra").State == peer.ReqIdle })
	got := r.hub.Get("req-devbox-ra")
	rec := h.seen(t)
	if got.State != peer.ReqIdle || got.LastTurnOutcome != peer.TurnDone || got.ApprovalCycles != 1 || !got.Granted() {
		t.Fatalf("request %s outcome %s cycles %d granted %v\nlog:\n%s", got.State, got.LastTurnOutcome, got.ApprovalCycles, got.Granted(), r.logs.String())
	}
	if rec.Env[peerclient.EnvRequireApproval] != "1" || rec.Env[peerclient.EnvRequestGranted] != "1" || len(rec.Outputs) != 2 || len(rec.Denied) != 0 {
		t.Fatalf("granted run: env %+v outputs %q denied %q", rec.Env, rec.Outputs, rec.Denied)
	}
}
