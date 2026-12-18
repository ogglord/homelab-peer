package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/peerclient"
	"github.com/ogglord/homelab-peer/internal/peerclient/hubtest"
)

var (
	homelabCaller = hubtest.Caller("homelab", "request", "result", "status")
	haCaller      = hubtest.Caller("homeassistant", "result", "status")
)

type result struct {
	code        int
	out, stderr string
}

func (r result) json(t *testing.T, s string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("not JSON: %q", s)
	}
	return v
}

func (r result) lastJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) == 0 || lines[len(lines)-1] == "" {
		t.Fatalf("empty JSON lines: %q", s)
	}
	return r.json(t, lines[len(lines)-1])
}

// cliMu serialises in-process CLI runs: urfave/cli writes its shared
// help and version flags on every run, a data race between parallel tests.
var cliMu sync.Mutex

func peerCmd(stdin string, args ...string) result {
	cliMu.Lock()
	defer cliMu.Unlock()
	var out, errb bytes.Buffer
	code := run(append([]string{"peer"}, args...), strings.NewReader(stdin), &out, &errb)
	return result{code, out.String(), errb.String()}
}

// The removed secret commands are gone from the CLI.
func TestNoSecretCommands(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--hub", "http://127.0.0.1:1", "send", "secret", "--target", "homelab", "--name", "a/B", "--value-stdin"},
		{"--hub", "http://127.0.0.1:1", "secret", "get", "a/B"},
	} {
		if r := peerCmd("v\n", args...); r.code == 0 {
			t.Errorf("%v exited 0: %+v", args, r)
		}
	}
}

func TestSendStatusHubUnreachable(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hub := "http://" + ln.Addr().String()
	ln.Close()

	r := peerCmd("", "--json", "--hub", hub, "send", "status", "--target", "homelab", "--phase", "info", "hello")
	if r.code == 0 {
		t.Fatalf("exit 0: %+v", r)
	}
	got := r.json(t, r.stderr)
	if got["success"] != false || got["code"] != "hub_unreachable" || got["hub"] != hub || !strings.Contains(got["error"].(string), "unreachable") {
		t.Fatalf("problem %v", got)
	}
}

func TestInboxAndResult(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	ha, lab := h.Serve(haCaller), h.Serve(homelabCaller)
	if r := peerCmd("", "--json", "--hub", lab.URL(), "send", "status", "--target", "homeassistant",
		"--phase", "done", "--request", "req-1", "--id", "st-1", "frigate", "user", "created"); r.code != 0 {
		t.Fatalf("send: %+v", r)
	}

	inbox := func() []any {
		r := peerCmd("", "--json", "--hub", ha.URL(), "inbox")
		if r.code != 0 {
			t.Fatalf("inbox: %+v", r)
		}
		return r.json(t, r.out)["messages"].([]any)
	}
	ms := inbox()
	if len(ms) != 1 {
		t.Fatalf("inbox %v", ms)
	}
	m := ms[0].(map[string]any)
	if m["id"] != "st-1" || m["sender"] != "homelab" || m["phase"] != "done" || m["body"] != "frigate user created" || m["request_id"] != "req-1" {
		t.Fatalf("message %v", m)
	}

	r := peerCmd("", "--json", "--hub", ha.URL(), "result", "homelab", "st-1")
	if r.code != 0 {
		t.Fatalf("result: %+v", r)
	}
	if got := r.json(t, r.out)["message"].(map[string]any); got["id"] != "st-1" || got["read"] != true {
		t.Fatalf("result message %v", got)
	}
	if ms := inbox(); len(ms) != 0 {
		t.Fatalf("read message still in inbox: %v", ms)
	}
}

func TestDoctorReportsChecksAndIdentity(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	ha := h.Serve(haCaller)
	caddy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "dashboard mutations are refused from the Home Assistant box", http.StatusForbidden)
		}
	}))
	defer caddy.Close()

	r := peerCmd("", "--json", "--hub", ha.URL(), "doctor", "--dashboard", caddy.URL)
	if r.code != 0 {
		t.Fatalf("doctor: %+v", r)
	}
	got := r.json(t, r.out)
	var names []string
	for _, c := range got["checks"].([]any) {
		c := c.(map[string]any)
		names = append(names, c["name"].(string))
		if c["ok"] != true {
			t.Fatalf("check failed: %v", c)
		}
	}
	if want := "tailnet_reach hub_http identity capability dashboard_mutations_unreachable local_whois data_port"; strings.Join(names, " ") != want {
		t.Fatalf("checks %v, want %s", names, want)
	}
	id := got["identity"].(map[string]any)
	if id["host"] != "homeassistant" || id["node"] != "homeassistant-node" || len(id["kinds"].([]any)) != 2 {
		t.Fatalf("identity %v", id)
	}

	// Anything but Caddy's refusal means a mutation would get through.
	open := httptest.NewServer(http.NotFoundHandler())
	defer open.Close()
	r = peerCmd("", "--json", "--hub", ha.URL(), "doctor", "--dashboard", open.URL)
	if r.code == 0 || !strings.Contains(r.out, `"name":"dashboard_mutations_unreachable","ok":false`) {
		t.Fatalf("open dashboard: %+v", r)
	}
}

func TestDoctorLocalWhoIsAndDataPort(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	ha := h.Serve(haCaller)

	// Fake tailscaled unix socket answering /localapi/v0/whois.
	sock := filepath.Join(t.TempDir(), "tailscaled.sock")
	lnSock, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	whoisStatus := http.StatusOK
	whoisSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(whoisStatus)
		if whoisStatus == http.StatusOK {
			_, _ = w.Write([]byte(`{"Node":{"ComputedName":"homeassistant-node"}}`))
		} else {
			_, _ = w.Write([]byte(`peer not found`))
		}
	})}
	go func() { _ = whoisSrv.Serve(lnSock) }()
	t.Cleanup(func() { _ = whoisSrv.Close() })

	// Open an ephemeral TCP port and advertise it in hello.
	dataLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dataLn.Close() })
	port := dataLn.Addr().(*net.TCPAddr).Port

	cl, err := peerclient.New(ha.URL())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Hello(context.Background(), peerclient.Hello{
		Instance:  "ha-1",
		StartedAt: time.Now(),
		Data:      peerclient.DataCaps{Receive: true, Port: port, Features: []string{"files"}},
	}); err != nil {
		t.Fatal(err)
	}

	r := peerCmd("", "--json", "--hub", ha.URL(), "doctor", "--tailscale-socket", sock)
	if r.code != 0 {
		t.Fatalf("doctor ok: %+v", r)
	}
	if !strings.Contains(r.out, `"name":"local_whois","ok":true`) || !strings.Contains(r.out, `"name":"data_port","ok":true`) {
		t.Fatalf("doctor checks: %s", r.out)
	}

	// peer hosts shows address, port, and receive features.
	rh := peerCmd("", "--hub", ha.URL(), "hosts")
	if rh.code != 0 || !strings.Contains(rh.out, fmt.Sprintf("data=127.0.0.1:%d", port)) || !strings.Contains(rh.out, "recv=files") {
		t.Fatalf("peer hosts: %+v", rh)
	}

	// Closing the data port and failing WhoIs both fail doctor.
	_ = dataLn.Close()
	whoisStatus = http.StatusNotFound
	r = peerCmd("", "--json", "--hub", ha.URL(), "doctor", "--tailscale-socket", sock)
	if r.code == 0 || !strings.Contains(r.out, `"name":"local_whois","ok":false`) || !strings.Contains(r.out, `"name":"data_port","ok":false`) {
		t.Fatalf("doctor fail: %+v", r)
	}
}

// dashboardCheck runs doctor with args and returns its exit code and the
// dashboard_mutations_unreachable check.
func dashboardCheck(t *testing.T, hub string, args ...string) (int, map[string]any) {
	t.Helper()
	r := peerCmd("", append([]string{"--json", "--hub", hub, "doctor"}, args...)...)
	for _, c := range r.json(t, r.out)["checks"].([]any) {
		if c := c.(map[string]any); c["name"] == "dashboard_mutations_unreachable" {
			return r.code, c
		}
	}
	t.Fatalf("no dashboard check: %+v", r)
	return 0, nil
}

// Without --dashboard the probe is skipped and doctor still succeeds.
func TestDoctorSkipsDashboardProbeByDefault(t *testing.T) {
	t.Parallel()
	ha := hubtest.New(t).Serve(haCaller)
	code, c := dashboardCheck(t, ha.URL())
	if code != 0 || c["ok"] != true || c["skipped"] != true || !strings.HasPrefix(c["detail"].(string), "skipped") {
		t.Fatalf("exit %d, check %v", code, c)
	}
}

// A refused TCP connect proves the dashboard unreachable; a DNS or TLS
// failure is inconclusive and fails the check.
func TestDoctorDashboardProbeErrors(t *testing.T) {
	t.Parallel()
	ha := hubtest.New(t).Serve(haCaller)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + ln.Addr().String()
	ln.Close()
	if code, c := dashboardCheck(t, ha.URL(), "--dashboard", closed); code != 0 || c["ok"] != true {
		t.Fatalf("refused connect: exit %d, check %v", code, c)
	}

	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	defer untrusted.Close()
	for origin, class := range map[string]string{
		"https://peer-doctor-probe.invalid": "dns",
		untrusted.URL:                       "tls",
	} {
		code, c := dashboardCheck(t, ha.URL(), "--dashboard", origin)
		if code == 0 || c["ok"] != false || !strings.HasPrefix(c["detail"].(string), "inconclusive: "+class) {
			t.Fatalf("%s: exit %d, check %v", origin, code, c)
		}
	}
}

// A listener that a newer instance holds the host against exits 3, which
// the unit does not restart on.
func TestListenSupersededExitsThree(t *testing.T) {
	t.Parallel()
	ha := hubtest.New(t).Serve(haCaller)
	cl, err := peerclient.New(ha.URL())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Hello(context.Background(), peerclient.Hello{Instance: "newer", StartedAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if r := peerCmd("", "--hub", ha.URL(), "listen"); r.code != exitSuperseded || exitSuperseded != 3 {
		t.Fatalf("exit %d, want 3: %+v", r.code, r)
	}
}

func TestListPrintsRequestsAndMessages(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	ha, lab := h.Serve(haCaller), h.Serve(homelabCaller)
	h.Request(homelabCaller, "req-1", "homeassistant", "make a user")
	if r := peerCmd("", "--json", "--hub", lab.URL(), "send", "status", "--target", "homeassistant",
		"--phase", "done", "--request", "req-1", "--id", "st-1", "done"); r.code != 0 {
		t.Fatalf("send: %+v", r)
	}
	r := peerCmd("", "--json", "--hub", ha.URL(), "list", "--limit", "10")
	if r.code != 0 {
		t.Fatalf("list: %+v", r)
	}
	got := r.json(t, r.out)
	rs, ms := got["requests"].([]any), got["messages"].([]any)
	if len(rs) != 1 || rs[0].(map[string]any)["id"] != "req-1" || rs[0].(map[string]any)["state"] == nil {
		t.Fatalf("requests %v", rs)
	}
	if len(ms) != 1 || ms[0].(map[string]any)["request_id"] != "req-1" {
		t.Fatalf("messages %v", ms)
	}
	r = peerCmd("", "--json", "--hub", ha.URL(), "list", "--state", "idle")
	if r.code != 0 || len(r.json(t, r.out)["requests"].([]any)) != 0 {
		t.Fatalf("filtered list: %+v", r)
	}
}

func TestSendRequestRefusesDurationAfterWait(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	lab := h.Serve(homelabCaller)

	for _, args := range [][]string{
		{"--hub", lab.URL(), "send", "request", "--target", "homeassistant", "--wait", "8m", "check", "status"},
		{"--hub", lab.URL(), "send", "request", "--target", "homeassistant", "--wait", "15m", "-"},
		{"--hub", lab.URL(), "send", "request", "--target", "homeassistant", "--wait", "3m"},
	} {
		r := peerCmd("stdin task\n", args...)
		if r.code == 0 {
			t.Fatalf("%v unexpectedly succeeded: %+v", args, r)
		}
		if !strings.Contains(r.stderr, "--timeout") {
			t.Fatalf("%v stderr = %q, want hint about --timeout", args, r.stderr)
		}
	}

	// Ensure no request was actually sent to the hub.
	r := peerCmd("", "--json", "--hub", lab.URL(), "list")
	if r.code != 0 {
		t.Fatalf("list: %+v", r)
	}
	if rs := r.json(t, r.out)["requests"].([]any); len(rs) != 0 {
		t.Fatalf("refused requests still reached hub: %v", rs)
	}
}

func TestSendRequestWarnsOnEmptyBackticks(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	lab := h.Serve(homelabCaller)

	// Empty backtick pair warns on stderr but still sends.
	r := peerCmd("", "--hub", lab.URL(), "send", "request", "--target", "homeassistant", "--id", "bt-1", "run `` on homelab")
	if r.code != 0 {
		t.Fatalf("send with empty backticks failed: %+v", r)
	}
	if !strings.Contains(r.stderr, "warning:") || !strings.Contains(r.stderr, "EOF") {
		t.Fatalf("expected backtick warning on stderr, got %q", r.stderr)
	}

	// Triple-backtick code fence does NOT warn.
	r = peerCmd("check this:\n```sh\nhostname\n```\n", "--hub", lab.URL(), "send", "request", "--target", "homeassistant", "--id", "bt-2", "-")
	if r.code != 0 {
		t.Fatalf("send with code fence failed: %+v", r)
	}
	if strings.Contains(r.stderr, "warning:") {
		t.Fatalf("unexpected warning on code fence: %q", r.stderr)
	}
}

func TestWaitLiveProgressReturnOnParkAndMarksResultRead(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	ha, lab := h.Serve(haCaller), h.Serve(homelabCaller)
	haCl, err := peerclient.New(ha.URL())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := haCl.Hello(context.Background(), peerclient.Hello{Instance: "ha-1", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	// Send request and drive it through claim -> status -> park -> wait --return-on-park.
	h.Request(homelabCaller, "req-live", "homeassistant", "check sensors")
	claim, err := haCl.Claim(context.Background(), "req-live", 0, "ha-1", false)
	if err != nil {
		t.Fatal(err)
	}
	// Send a linked progress note.
	haCl.RunToken = claim.RunToken
	if _, err := haCl.Send(context.Background(), peerclient.Send{
		ID: "st-prog-1", Kind: peerclient.KindStatus, Target: "homelab", Phase: "progress",
		RequestID: "req-live", Body: "reading sensors",
	}); err != nil {
		t.Fatal(err)
	}
	haCl.RunToken = ""

	// Park the request and verify --return-on-park exits 2 immediately.
	if _, err := haCl.Park(context.Background(), peerclient.ParkPost{
		RequestID: "req-live", Attempt: claim.Request.Attempt, Instance: "ha-1", RunToken: claim.RunToken,
		Tool: "Bash", Step: "Bash(rm /tmp/x)", Reason: "dangerous",
	}); err != nil {
		t.Fatal(err)
	}

	r := peerCmd("", "--hub", lab.URL(), "wait", "--return-on-park", "--timeout", "5s", "req-live")
	if r.code != exitParked {
		t.Fatalf("wait --return-on-park exit = %d, want %d: %+v", r.code, exitParked, r)
	}
	if !strings.Contains(r.out, "[progress] homeassistant: reading sensors") || !strings.Contains(r.out, "blocked on: Bash(rm /tmp/x)") {
		t.Fatalf("wait output missing progress or blocked step: %q", r.out)
	}

	// JSON lines mode with --return-on-park.
	rj := peerCmd("", "--json", "--hub", lab.URL(), "wait", "--return-on-park", "--timeout", "5s", "req-live")
	if rj.code != exitParked {
		t.Fatalf("wait --json --return-on-park exit = %d, want %d: %+v", rj.code, exitParked, rj)
	}
	lines := strings.Split(strings.TrimSpace(rj.out), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected JSON lines (message + parked result), got %d: %q", len(lines), rj.out)
	}
	last := rj.json(t, lines[len(lines)-1])
	if last["parked"] != true || last["success"] != false {
		t.Fatalf("last JSON line = %v", last)
	}

	// Now test a request that completes and verify `peer wait` marks its result read.
	h.Request(homelabCaller, "req-done", "homeassistant", "say hi")
	claim2, err := haCl.Claim(context.Background(), "req-done", 0, "ha-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := haCl.PostResult(context.Background(), peerclient.ResultPost{
		RequestID: "req-done", Attempt: claim2.Request.Attempt, Instance: "ha-1",
		Outcome: peerclient.StateDone, Summary: "hello from ha",
	}); err != nil {
		t.Fatal(err)
	}
	// Before wait: result message is unread in homelab's inbox.
	ibBefore := peerCmd("", "--json", "--hub", lab.URL(), "inbox")
	if !strings.Contains(ibBefore.out, "req-done") {
		t.Fatalf("expected unread result for req-done in inbox before wait: %s", ibBefore.out)
	}
	// Wait finishes and marks the result read.
	wd := peerCmd("", "--hub", lab.URL(), "wait", "--timeout", "5s", "req-done")
	if wd.code != 0 || !strings.Contains(wd.out, "hello from ha") {
		t.Fatalf("wait done: %+v", wd)
	}
	ibAfter := peerCmd("", "--json", "--hub", lab.URL(), "inbox")
	if strings.Contains(ibAfter.out, "req-done") {
		t.Fatalf("result for req-done still unread in inbox after wait: %s", ibAfter.out)
	}
}

func TestStatusShowListAndHosts(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	ha, lab := h.Serve(haCaller), h.Serve(homelabCaller)
	haCl, err := peerclient.New(ha.URL())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := haCl.Hello(context.Background(), peerclient.Hello{
		Instance: "ha-1", StartedAt: time.Now(), Version: "abc1234", Description: "Home Assistant box",
	}); err != nil {
		t.Fatal(err)
	}

	// Create two requests: one homelab->homeassistant with multiline summary, one homelab->other.
	h.Request(homelabCaller, "req-s1", "homeassistant", "line 1\nline 2 prompt")
	h.Request(homelabCaller, "req-s2", "otherhost", "other prompt")
	claim, err := haCl.Claim(context.Background(), "req-s1", 0, "ha-1", false)
	if err != nil {
		t.Fatal(err)
	}

	// While ha is running req-s1, peer hosts shows homeassistant busy and its description.
	rh := peerCmd("", "--hub", lab.URL(), "hosts")
	if rh.code != 0 {
		t.Fatalf("hosts: %+v", rh)
	}
	if !strings.Contains(rh.out, "homeassistant") || !strings.Contains(rh.out, "busy") || !strings.Contains(rh.out, "Home Assistant box") {
		t.Fatalf("hosts output = %q", rh.out)
	}

	// Finish req-s1 with a multi-line summary.
	if _, err := haCl.PostResult(context.Background(), peerclient.ResultPost{
		RequestID: "req-s1", Attempt: claim.Request.Attempt, Instance: "ha-1",
		Outcome: peerclient.StateDone, Summary: "first summary line\nsecond summary line\nthird line",
	}); err != nil {
		t.Fatal(err)
	}

	// peer status <id>
	rs := peerCmd("", "--hub", lab.URL(), "status", "req-s1")
	if rs.code != 0 {
		t.Fatalf("status: %+v", rs)
	}
	for _, want := range []string{"state:           idle", "last turn:       done", "attempts:        1", "approval rounds: 0", "first summary line"} {
		if !strings.Contains(rs.out, want) {
			t.Fatalf("status missing %q:\n%s", want, rs.out)
		}
	}

	// peer show <id>
	rshow := peerCmd("", "--hub", lab.URL(), "show", "req-s1")
	if rshow.code != 0 {
		t.Fatalf("show: %+v", rshow)
	}
	for _, want := range []string{"line 1\nline 2 prompt", "first summary line\nsecond summary line", "Timeline:", "created by homelab"} {
		if !strings.Contains(rshow.out, want) {
			t.Fatalf("show missing %q:\n%s", want, rshow.out)
		}
	}

	// peer list: one line per request, --host filters, no multi-line dump.
	rl := peerCmd("", "--hub", lab.URL(), "list", "--host", "homeassistant")
	if rl.code != 0 {
		t.Fatalf("list --host: %+v", rl)
	}
	listLines := strings.Split(strings.TrimSpace(rl.out), "\n")
	if len(listLines) != 1 || !strings.Contains(listLines[0], "req-s1") || strings.Contains(rl.out, "req-s2") {
		t.Fatalf("list --host homeassistant = %q, want 1 line for req-s1", rl.out)
	}
}

func TestCancelSenderOnlyQueueFreeAndRaceGuard(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	ha, lab := h.Serve(haCaller), h.Serve(homelabCaller)
	haCl, err := peerclient.New(ha.URL())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := haCl.Hello(context.Background(), peerclient.Hello{Instance: "ha-1", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	h.Request(homelabCaller, "req-c1", "homeassistant", "long task")
	h.Request(homelabCaller, "req-c2", "homeassistant", "queued task")
	claim, err := haCl.Claim(context.Background(), "req-c1", 0, "ha-1", false)
	if err != nil {
		t.Fatal(err)
	}

	// Target cannot cancel (sender only).
	if r := peerCmd("", "--json", "--hub", ha.URL(), "cancel", "req-c1"); r.code == 0 {
		t.Fatalf("target cancel succeeded: %+v", r)
	}

	// Sender cancels running req-c1.
	rc := peerCmd("", "--json", "--hub", lab.URL(), "cancel", "req-c1")
	if rc.code != 0 {
		t.Fatalf("sender cancel: %+v", rc)
	}
	if got := rc.json(t, rc.out)["request"].(map[string]any); got["state"] != "cancelled" {
		t.Fatalf("cancelled request = %v", got)
	}

	// Cancelling again is idempotent.
	if rc2 := peerCmd("", "--hub", lab.URL(), "cancel", "req-c1"); rc2.code != 0 || !strings.Contains(rc2.out, "cancelled") {
		t.Fatalf("idempotent cancel: %+v", rc2)
	}

	// Late PostResult from the cancelled run is discarded.
	ack, err := haCl.PostResult(context.Background(), peerclient.ResultPost{
		RequestID: "req-c1", Attempt: claim.Request.Attempt, Instance: "ha-1",
		Outcome: peerclient.StateDone, Summary: "too late",
	})
	if err != nil || !ack.Discarded || ack.Request.State != peerclient.StateCancelled {
		t.Fatalf("late result after cancel: %+v, %v", ack, err)
	}

	// Target's queue is freed: req-c2 can now be claimed and finished!
	claim2, err := haCl.Claim(context.Background(), "req-c2", 0, "ha-1", false)
	if err != nil {
		t.Fatalf("claim req-c2 after cancel: %v", err)
	}
	if _, err := haCl.PostResult(context.Background(), peerclient.ResultPost{
		RequestID: "req-c2", Attempt: claim2.Request.Attempt, Instance: "ha-1",
		Outcome: peerclient.StateDone, Summary: "finished",
	}); err != nil {
		t.Fatal(err)
	}
	if rClose := peerCmd("", "--json", "--hub", lab.URL(), "close", "req-c2"); rClose.code != 0 {
		t.Fatalf("close req-c2: %+v", rClose)
	}

	// Cancelling an already-closed thread returns 409 already_terminal.
	rcDone := peerCmd("", "--json", "--hub", lab.URL(), "cancel", "req-c2")
	if rcDone.code == 0 || rcDone.json(t, rcDone.stderr)["code"] != "already_terminal" {
		t.Fatalf("cancel already closed: %+v", rcDone)
	}
}

func TestSendRequestWithRepoFlag(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	lab := h.Serve(homelabCaller)

	r := peerCmd("check repo\n", "--json", "--hub", lab.URL(), "send", "request", "--target", "homeassistant", "--repo", "infra", "--id", "req-repo", "-")
	if r.code != 0 {
		t.Fatalf("send --repo: %+v", r)
	}
	rs := peerCmd("", "--json", "--hub", lab.URL(), "status", "req-repo")
	if rs.code != 0 {
		t.Fatalf("status: %+v", rs)
	}
	if got := rs.json(t, rs.out)["request"].(map[string]any); got["repo"] != "infra" {
		t.Fatalf("request repo = %v, want infra", got["repo"])
	}

	// Invalid repo name is rejected by the hub.
	rBad := peerCmd("", "--hub", lab.URL(), "send", "request", "--target", "homeassistant", "--repo", "../etc", "--id", "req-bad-repo", "hi")
	if rBad.code == 0 {
		t.Fatalf("invalid repo succeeded: %+v", rBad)
	}
}

func TestSendRequestWithRequireApprovalFlag(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	lab := h.Serve(homelabCaller)

	r := peerCmd("", "--json", "--hub", lab.URL(), "send", "request", "--target", "homeassistant", "--require-approval", "--id", "req-ra", "run uptime")
	if r.code != 0 {
		t.Fatalf("send --require-approval: %+v", r)
	}
	rs := peerCmd("", "--json", "--hub", lab.URL(), "status", "req-ra")
	if rs.code != 0 {
		t.Fatalf("status json: %+v", rs)
	}
	if got := rs.json(t, rs.out)["request"].(map[string]any); got["require_approval"] != true {
		t.Fatalf("request require_approval = %v, want true", got["require_approval"])
	}
	rt := peerCmd("", "--hub", lab.URL(), "status", "req-ra")
	if rt.code != 0 || !strings.Contains(rt.out, "require approval: true") {
		t.Fatalf("status text: %+v", rt)
	}
}

func TestReplyCloseAndShowThread(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	ha, lab := h.Serve(haCaller), h.Serve(homelabCaller)
	haCl, err := peerclient.New(ha.URL())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := haCl.Hello(context.Background(), peerclient.Hello{Instance: "ha-1", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	// Turn 1: send, claim, post done.
	h.Request(homelabCaller, "thr-1", "homeassistant", "check nginx")
	claim1, err := haCl.Claim(context.Background(), "thr-1", 0, "ha-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := haCl.PostResult(context.Background(), peerclient.ResultPost{
		RequestID: "thr-1", Attempt: claim1.Request.Attempt, Instance: "ha-1",
		Outcome: peerclient.StateDone, Summary: "nginx is up",
	}); err != nil {
		t.Fatal(err)
	}

	// Turn 2: starter sends a reply via CLI, target answers.
	rep := peerCmd("", "--json", "--hub", lab.URL(), "reply", "thr-1", "check", "caddy", "too")
	if rep.code != 0 {
		t.Fatalf("reply: %+v", rep)
	}
	claim2, err := haCl.Claim(context.Background(), "thr-1", claim1.Request.Attempt, "ha-1", true)
	if err != nil {
		t.Fatalf("claim turn 2: %v", err)
	}
	if _, err := haCl.PostResult(context.Background(), peerclient.ResultPost{
		RequestID: "thr-1", Attempt: claim2.Request.Attempt, Instance: "ha-1",
		Outcome: peerclient.StateDone, Summary: "caddy is up",
	}); err != nil {
		t.Fatal(err)
	}

	// peer show displays all 4 messages across both turns.
	show := peerCmd("", "--hub", lab.URL(), "show", "thr-1")
	if show.code != 0 {
		t.Fatalf("show: %+v", show)
	}
	for _, want := range []string{"check nginx", "nginx is up", "check caddy too", "caddy is up"} {
		if !strings.Contains(show.out, want) {
			t.Fatalf("show missing %q:\n%s", want, show.out)
		}
	}

	// peer close closes the thread; replying after close fails with already_terminal.
	cl := peerCmd("", "--json", "--hub", lab.URL(), "close", "thr-1")
	if cl.code != 0 || cl.json(t, cl.out)["request"].(map[string]any)["state"] != "closed" {
		t.Fatalf("close: %+v", cl)
	}
	repAfter := peerCmd("", "--json", "--hub", lab.URL(), "reply", "thr-1", "too late")
	if repAfter.code == 0 || repAfter.json(t, repAfter.stderr)["code"] != "already_terminal" {
		t.Fatalf("reply after close: %+v", repAfter)
	}
}
