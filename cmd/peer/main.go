// Command peer is the agent-side client of the homelab peer hub: send a
// request or a status to another host, wait for a request's outcome, read
// this host's inbox, and run the listener that receives status and results
// and, with --claude, runs the requests pushed to this host. A run calls
// back into it: `peer park` is the run's PreToolUse hook. The same static
// binary runs on homelab and the MacBook (installed with `nix profile
// install`, its listener a user service from `peer service install`,
// install.go) and in the Home Assistant SSH add-on, where it is copied into
// the add-on's persistent data directory with a peer.json beside it
// ({"hub": "http://<hub tailnet IPv4>:7790", ...}) and started from an init
// command that returns once a detached supervisor runs the listener
// (service.go):
//
//	/data/peer service
//
// There, doctor also checks that dashboard mutations cannot get through
// (elsewhere it skips that probe):
//
//	/data/peer --hub http://<hub tailnet IPv4>:7790 doctor --dashboard https://homelab.example.com
//
// listen exits 3 when a newer listener for this host took over (the user
// service and `peer service` do not restart on it), 0 when
// --restart-on-upgrade saw a newer peer installed (both restart it), 1 on
// any other failure.
//
// The hub is dialled by its tailnet address (--hub, else PEER_HUB_URL, else
// the hub in peer.json beside the binary, else ~/.config/peer/hub, which
// `service install` writes), never
// MagicDNS. Which host this client speaks for is decided by the hub from the
// tailnet connection, never configured here. Put --json before the command.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ogglord/homelab-peer/internal/peerclient"
	"github.com/urfave/cli/v2"
)

// version is the commit this binary was built from, set by the flake's
// package (-X main.version=<short rev>); "dev" in local builds.
var version = "dev"

func main() {
	os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
}

// errReported is a failure whose output was already written.
var errReported = errors.New("reported")

// exitParked is wait's exit status when --return-on-park returns on a parked
// request.
const exitParked = 2

// exitSuperseded is listen's exit status when a newer listener took over;
// the user service does not restart on it.
const exitSuperseded = 3

// exitStatus is a command's exit status whose output was already written.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func exitCode(err error) int {
	var st exitStatus
	switch {
	case err == nil:
		return 0
	case errors.As(err, &st):
		return int(st)
	case errors.Is(err, peerclient.ErrSuperseded):
		return exitSuperseded
	default:
		return 1
	}
}

type env struct {
	in       io.Reader
	out, err io.Writer
	args     []string // the command line, for `service` to re-exec itself
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	e := env{in: stdin, out: stdout, err: stderr, args: args}
	app := &cli.App{
		Name:           "peer",
		Usage:          "Send requests and status through the homelab peer hub, and listen for messages",
		Version:        version,
		Reader:         stdin,
		Writer:         stdout,
		ErrWriter:      stderr,
		ExitErrHandler: func(*cli.Context, error) {},
		// Rules hold commas (Bash(echo a,b)); every repeat is one value.
		DisableSliceFlagSeparator: true,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "json", Usage: "output as JSON"},
			&cli.StringFlag{Name: "hub", EnvVars: []string{peerclient.EnvHubURL}, Usage: "hub origin by tailnet IPv4, e.g. http://100.64.0.1:7790 (else peer.json beside this binary, else ~/.config/peer/hub)"},
		},
		Before: func(c *cli.Context) error {
			if c.String("hub") == "" {
				if h := savedHub(); h != "" {
					return c.Set("hub", h)
				}
			}
			return nil
		},
		Commands: []*cli.Command{
			{
				Name:  "send",
				Usage: "Send a message to another host",
				Subcommands: []*cli.Command{
					{
						Name:      "request",
						Usage:     "Send a request for another host's agent to run; the text from the arguments, or stdin with -",
						ArgsUsage: "<text...|->",
						Flags: []cli.Flag{
							&cli.StringFlag{Name: "target", Required: true, Usage: "host whose agent runs the request"},
							&cli.StringFlag{Name: "repo", Usage: "named checkout on the target host to build the run's worktree from"},
							&cli.StringFlag{Name: "id", Usage: "request id (a retry with the same id has no second effect)"},
							&cli.BoolFlag{Name: "wait", Usage: "wait for the outcome, as `peer wait`"},
							&cli.DurationFlag{Name: "timeout", Value: defaultWaitTimeout, Usage: "with --wait, how long to wait"},
							&cli.BoolFlag{Name: "return-on-park", Usage: "with --wait, exit 2 as soon as the request parks for approval"},
							&cli.BoolFlag{Name: "require-approval", Usage: "park on every call outside the allow list for phone approval, even from a trusted sender"},
							&cli.StringFlag{Name: "out", Usage: "with --wait and the turn done, copy the target's result files into this folder"},
							&cli.StringSliceFlag{Name: "file", Usage: "file to send with the request, pushed host to host (repeatable; at most 16 files, 32 MiB each, 64 MiB in all)"},
						},
						Action: e.sendRequest,
					},
					{
						Name:      "status",
						Usage:     "Send a status update",
						ArgsUsage: "<text>",
						Flags: []cli.Flag{
							&cli.StringFlag{Name: "target", Required: true, Usage: "host the status is for"},
							&cli.StringFlag{Name: "phase", Required: true, Usage: strings.Join(peerclient.Phases, "|")},
							&cli.StringFlag{Name: "request", Usage: "request id this status belongs to"},
							&cli.StringFlag{Name: "id", Usage: "message id (a retry with the same id has no second effect)"},
						},
						Action: e.sendStatus,
					},
				},
			},
			{
				Name:      "reply",
				Usage:     "Send a follow-up message in an open thread; the text from the arguments, or stdin with -",
				ArgsUsage: "<id> <text...|->",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "wait", Usage: "wait for the target's next message, as `peer wait`"},
					&cli.DurationFlag{Name: "timeout", Value: defaultWaitTimeout, Usage: "with --wait, how long to wait"},
					&cli.BoolFlag{Name: "return-on-park", Usage: "with --wait, exit 2 as soon as the thread parks for approval"},
					&cli.StringFlag{Name: "out", Usage: "with --wait and the turn done, copy the target's result files into this folder"},
				},
				Action: e.reply,
			},
			{
				Name:        "wait",
				Usage:       "Wait for a thread's next target message (or close) and stream state changes and progress notes",
				ArgsUsage:   "<id>",
				Description: "Exits 0 when the turn is done, 2 when it parks with --return-on-park, 1 when the turn failed, was denied or expired, or is still running at the timeout.",
				Flags: []cli.Flag{
					&cli.DurationFlag{Name: "timeout", Value: defaultWaitTimeout, Usage: "how long to wait"},
					&cli.BoolFlag{Name: "return-on-park", Usage: "exit 2 as soon as the thread parks for approval"},
					&cli.StringFlag{Name: "out", Usage: "with the turn done, copy the target's result files into this folder"},
				},
				Action: e.wait,
			},
			{
				Name:      "status",
				Usage:     "Show a thread's recorded status (turn, attempts, approval rounds, blocked step, expiry, reason, summary)",
				ArgsUsage: "<id>",
				Action:    e.status,
			},
			{
				Name:      "show",
				Usage:     "Show a thread's messages, receipts, grant and timeline (marks target messages read)",
				ArgsUsage: "<id>",
				Action:    e.show,
			},
			{
				Name:      "close",
				Usage:     "Close an open thread sent by this host (stops any running turn and frees the target's worktree)",
				ArgsUsage: "<id>",
				Action:    e.closeThread,
			},
			{
				Name:      "cancel",
				Usage:     "Cancel an open thread sent by this host",
				ArgsUsage: "<id>",
				Action:    e.cancel,
			},
			{
				Name:   "hosts",
				Usage:  "List peer hosts, their listener status, version, gate state and purpose",
				Action: e.hosts,
			},
			{
				Name:   "park",
				Usage:  "The PreToolUse hook of a peer run, or with --denied its PermissionDenied hook (reads the hook input on stdin)",
				Hidden: true,
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "denied", Usage: "the PermissionDenied hook: record the classifier's block as a park"},
				},
				Action: e.park,
			},
			{
				Name:  "list",
				Usage: "List recent requests across every host, one line per request (read-only)",
				Flags: []cli.Flag{
					&cli.IntFlag{Name: "limit", Usage: "most requests to show (1-500; default: the hub's, 50)"},
					&cli.StringFlag{Name: "state", Usage: "only requests in this state, e.g. parked or running"},
					&cli.StringFlag{Name: "host", Usage: "only requests sent by or targeting this host"},
				},
				Action: e.list,
			},
			{Name: "inbox", Usage: "List unread status and results for this host", Action: e.inbox},
			{
				Name:      "result",
				Usage:     "Show one message by sender and id, marking it read",
				ArgsUsage: "<sender> <id>",
				Action:    e.result,
			},
			{
				Name:  "listen",
				Usage: "Receive status and results, one JSON line per message on stdout; with --claude, run requests",
				Description: "Exits 3 when a newer listener for this host took over, 1 on any other failure.\n\n" +
					"With --restart-on-upgrade, once that path resolves to another binary than this one and no run is " +
					"claimed or running, it stops claiming and exits 0 for its supervisor to restart it, after " +
					"`systemctl --user daemon-reload` when it runs as a systemd unit.\n\n" +
					"With --claude, each request pushed to this host is run, one at a time, as a headless Claude Code run in auto mode " +
					"once a startup canary has proved the tool gate; without it requests are not claimed. A run's budget and " +
					"deadline are its request's remaining allowance on the hub.",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "claude", Usage: "claude binary; enables request runs"},
					&cli.StringFlag{Name: "run-dir", Usage: "working directory of runs without --checkout (default: the current directory)"},
					&cli.StringFlag{Name: "checkout", Usage: "git checkout each request runs in a worktree of (<state-dir>/" + peerclient.RunsDirName + "/<request>), kept until the request ends"},
					&cli.StringSliceFlag{Name: "checkouts", Usage: "named git checkout name=path for requests with --repo <name> (repeatable)"},
					&cli.StringFlag{Name: "state-dir", EnvVars: []string{"STATE_DIRECTORY"}, Usage: "result outbox and worktree location (default: $XDG_STATE_HOME/homelab-peer)"},
					&cli.StringSliceFlag{Name: "allow", Usage: "tool rule a run may use without classification or approval (repeatable; none: the default list; the reply verbs are always allowed)"},
					&cli.StringSliceFlag{Name: "deny", Usage: "tool rule a run may never use (repeatable; none: the default list; the hard-deny floor is always added)"},
					&cli.StringFlag{Name: "policy-file", Usage: `auto-mode policy, JSON {"environment":[...],"allow":[...],"hard_deny":[...]} (default: Claude Code's defaults plus the approver rule)`},
					&cli.StringFlag{Name: "model", Usage: "model for runs (default: claude's)"},
					&cli.StringFlag{Name: "description", Usage: "short line describing what this host is for (shown in `peer hosts`)"},
					&cli.StringFlag{Name: "data-addr-socket", Usage: "tailscaled unix socket to read this host's data address from (Home Assistant add-on)"},
					&cli.StringFlag{Name: "restart-on-upgrade", Usage: "installed peer binary to watch, e.g. /run/current-system/sw/bin/peer; exit 0 to be restarted once it is a newer one and no run is in progress"},
					&cli.StringFlag{Name: "peer", Hidden: true, Usage: "peer binary the run hook calls (default: this executable)"},
				},
				Action: e.listen,
			},
			serviceCommand(e),
			policyCommand(e),
			updateCommand(e),
			{
				Name:  "doctor",
				Usage: "Check the path to the hub, this host's identity and, with --dashboard, that dashboard mutations are unreachable",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "dashboard", Usage: "dashboard origin to probe, e.g. https://homelab.example.com (on the Home Assistant box); unset skips the probe"},
					&cli.StringFlag{Name: "tailscale-socket", Usage: "tailscaled unix socket for local WhoIs check (default: /run/tailscale/tailscaled.sock)"},
				},
				Action: e.doctor,
			},
		},
	}
	err := app.Run(args)
	var st exitStatus
	if err != nil && !errors.Is(err, errReported) && !errors.As(err, &st) {
		renderError(stderr, slices.Contains(args[1:], "--json"), err)
	}
	return exitCode(err)
}

func jsonFlag(c *cli.Context) bool {
	for _, ctx := range c.Lineage() {
		if ctx.Bool("json") {
			return true
		}
	}
	return false
}

// hubClient builds the hub client; inside a peer run it carries the run's
// token (PEER_RUN_TOKEN) so sends bind to the run's request.
func hubClient(c *cli.Context) (*peerclient.Client, error) {
	cl, err := peerclient.New(c.String("hub"))
	if err != nil {
		return nil, err
	}
	cl.RunToken = os.Getenv(peerclient.EnvRunToken)
	return cl, nil
}

// renderError prints a failure: with --json one object on stderr carrying
// success, error and, for a hub problem, status, code and detail.
func renderError(w io.Writer, asJSON bool, err error) {
	if !asJSON {
		fmt.Fprintf(w, "Error: %v\n", err)
		return
	}
	out := map[string]any{"success": false, "error": err.Error()}
	var p *peerclient.Problem
	var u *peerclient.UnreachableError
	switch {
	case errors.As(err, &p):
		out["status"], out["code"] = p.Status, p.Code
		if p.Detail != "" {
			out["detail"] = p.Detail
		}
	case errors.As(err, &u):
		out["code"], out["hub"] = "hub_unreachable", u.Hub
	}
	_ = json.NewEncoder(w).Encode(out)
}

func writeJSON(w io.Writer, v any) { _ = json.NewEncoder(w).Encode(v) }

// ── send ────────────────────────────────────────────────────────────────

func (e env) sendStatus(c *cli.Context) error {
	text := strings.Join(c.Args().Slice(), " ")
	if text == "" {
		return errors.New("status text is required")
	}
	if !slices.Contains(peerclient.Phases, c.String("phase")) {
		return fmt.Errorf("--phase must be one of %s", strings.Join(peerclient.Phases, ", "))
	}
	return e.send(c, peerclient.Send{
		Kind: peerclient.KindStatus, Target: c.String("target"), Phase: c.String("phase"),
		Body: text, RequestID: c.String("request"), ID: c.String("id"),
	})
}

// send makes one synchronous attempt. The id is fixed before it, so the
// caller can retry with --id and get the first outcome back.
func (e env) send(c *cli.Context, s peerclient.Send) error {
	if s.ID == "" {
		s.ID = peerclient.NewID()
	}
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	res, err := cl.Send(c.Context, s)
	if err != nil {
		return fmt.Errorf("sending %s %s: %w", s.Kind, s.ID, err)
	}
	return e.sendOutput(c, res)
}

// sendOutput shows a send's outcome; a refused or failed one exits 1.
func (e env) sendOutput(c *cli.Context, res peerclient.SendResult) error {
	ok := res.Accepted()
	if jsonFlag(c) {
		writeJSON(e.out, struct {
			Success bool `json:"success"`
			peerclient.SendResult
		}{ok, res})
	} else {
		line := fmt.Sprintf("%s %s %s", res.Kind, res.ID, res.Outcome)
		if res.Seq != nil {
			line += fmt.Sprintf(" (seq %d)", *res.Seq)
		}
		if res.Replayed {
			line += " (replayed)"
		}
		fmt.Fprintln(e.out, line)
	}
	if !ok {
		return errReported
	}
	return nil
}

func (e env) sendRequest(c *cli.Context) error {
	text, fromStdin, err := e.requestText(c)
	if err != nil {
		return err
	}
	if c.Bool("wait") && !fromStdin {
		if fields := strings.Fields(text); len(fields) > 0 {
			if d, err := time.ParseDuration(fields[0]); err == nil && d > 0 {
				return fmt.Errorf("--wait takes no value (use --timeout %s); refusing task starting with duration %q (pass the task on stdin with - if intentional)", fields[0], fields[0])
			}
		}
	}
	if hasEmptyBacktickPair(text) {
		fmt.Fprintln(e.err, "warning: request text contains empty backticks (``); if your shell expanded a command, pass the task on stdin with - <<'EOF'")
	}
	id := c.String("id")
	if id == "" {
		id = peerclient.NewID()
	}
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	// The copies wait in the spool until this host's listener has pushed
	// them; a send the hub did not take removes them.
	files, unspool, err := peerclient.SpoolFiles(id, c.StringSlice("file"))
	if err != nil {
		return err
	}
	res, err := cl.Send(c.Context, peerclient.Send{
		ID:              id,
		Kind:            peerclient.KindRequest,
		Target:          c.String("target"),
		Text:            text,
		Repo:            c.String("repo"),
		RequireApproval: c.Bool("require-approval"),
		Files:           files,
	})
	if err != nil {
		var p *peerclient.Problem
		if errors.As(err, &p) {
			unspool()
		}
		return fmt.Errorf("sending request %s: %w", id, err)
	}
	if !res.Accepted() {
		unspool()
	}
	if !res.Accepted() || !c.Bool("wait") {
		return e.sendOutput(c, res)
	}
	if !jsonFlag(c) {
		fmt.Fprintf(e.out, "request %s stored; waiting\n", id)
	}
	return e.waitFor(c, cl, id, c.Duration("timeout"), c.Bool("return-on-park"))
}

func (e env) reply(c *cli.Context) error {
	args := c.Args().Slice()
	if len(args) < 2 {
		return errors.New("usage: peer reply <id> <text...|->")
	}
	id := args[0]
	text, fromStdin, err := e.textFromArgs(args[1:])
	if err != nil {
		return err
	}
	if c.Bool("wait") && !fromStdin {
		if fields := strings.Fields(text); len(fields) > 0 {
			if d, err := time.ParseDuration(fields[0]); err == nil && d > 0 {
				return fmt.Errorf("--wait takes no value (use --timeout %s); refusing reply starting with duration %q (pass the text on stdin with - if intentional)", fields[0], fields[0])
			}
		}
	}
	if hasEmptyBacktickPair(text) {
		fmt.Fprintln(e.err, "warning: reply text contains empty backticks (``); if your shell expanded a command, pass the text on stdin with - <<'EOF'")
	}
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	res, err := cl.Reply(c.Context, id, text)
	if err != nil {
		return fmt.Errorf("replying to thread %s: %w", id, err)
	}
	if !c.Bool("wait") {
		if jsonFlag(c) {
			writeJSON(e.out, map[string]any{"success": true, "request": res.Request, "message": res.Message})
		} else {
			fmt.Fprintf(e.out, "thread %s message #%d stored (%s)\n", res.Request.ID, res.Message.Seq, res.Request.State)
		}
		return nil
	}
	if !jsonFlag(c) {
		fmt.Fprintf(e.out, "thread %s message #%d stored; waiting\n", res.Request.ID, res.Message.Seq)
	}
	return e.waitFor(c, cl, id, c.Duration("timeout"), c.Bool("return-on-park"))
}

// requestText is the request's text: the arguments, or stdin for a lone -.
func (e env) requestText(c *cli.Context) (text string, fromStdin bool, err error) {
	return e.textFromArgs(c.Args().Slice())
}

func (e env) textFromArgs(args []string) (text string, fromStdin bool, err error) {
	if len(args) == 1 && args[0] == "-" {
		fromStdin = true
		raw, err := io.ReadAll(io.LimitReader(e.in, maxRequestText+1))
		if err != nil {
			return "", true, err
		}
		if len(raw) > maxRequestText {
			return "", true, fmt.Errorf("request text is longer than %d bytes", maxRequestText)
		}
		args = []string{strings.TrimRight(string(raw), "\n")}
	}
	text = strings.Join(args, " ")
	if strings.TrimSpace(text) == "" {
		return "", fromStdin, errors.New("request text is required (or - to read it from stdin)")
	}
	return text, fromStdin, nil
}

// hasEmptyBacktickPair reports whether s contains a run of exactly two
// backticks (“), which suggests a shell expanded an inline command
// substitution to nothing. Longer runs such as markdown ``` fences are ignored.
func hasEmptyBacktickPair(s string) bool {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i + 1
		for j < len(s) && s[j] == '`' {
			j++
		}
		if j-i == 2 {
			return true
		}
		i = j
	}
	return false
}

// maxRequestText is the hub's limit (16384 characters), checked in bytes
// here and in characters by the hub.
const maxRequestText = 64 << 10

// defaultWaitTimeout bounds `wait` and `send request --wait`.
const defaultWaitTimeout = 10 * time.Minute

func (e env) wait(c *cli.Context) error {
	if c.NArg() != 1 {
		return errors.New("usage: peer wait <id>")
	}
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	return e.waitFor(c, cl, c.Args().First(), c.Duration("timeout"), c.Bool("return-on-park"))
}

// errStopWatch ends WatchRequest cleanly when the caller wants to stop early
// (e.g. terminal state or --return-on-park).
var errStopWatch = errors.New("stop watch")

type waitStateKey struct {
	state          string
	attempt        int64
	approvalCycles int64
	step           string
	parkReason     string
}

func makeWaitStateKey(r peerclient.Request) waitStateKey {
	return waitStateKey{
		state: r.State, attempt: r.Attempt, approvalCycles: r.ApprovalCycles,
		step: derefStr(r.Step), parkReason: derefStr(r.ParkReason),
	}
}

// waitFor streams state changes and linked progress notes until the request
// ends, parks (with returnOnPark), or timeout passes. Exits 0 on done, 2 on
// parked with --return-on-park, 1 otherwise.
func (e env) waitFor(c *cli.Context, cl *peerclient.Client, id string, timeout time.Duration, returnOnPark bool) error {
	deadline := time.Now().Add(timeout)
	asJSON := jsonFlag(c)
	var (
		lastReq       peerclient.Request
		haveReq       bool
		lastSeq       int64
		lastKey       waitStateKey
		haveKey       bool
		printedParked bool
	)

	handleMsg := func(m peerclient.Message) error {
		if m.Seq > lastSeq {
			lastSeq = m.Seq
		}
		if m.Kind != peerclient.KindStatus {
			return nil
		}
		if asJSON {
			writeJSON(e.out, map[string]any{"event": "message", "message": m})
			return nil
		}
		phase := "info"
		if m.Phase != nil && *m.Phase != "" {
			phase = *m.Phase
		}
		fmt.Fprintf(e.out, "[%s] %s: %s\n", phase, m.Sender, derefStr(m.Body))
		return nil
	}

	handleState := func(r peerclient.Request) error {
		lastReq = r
		haveReq = true
		if r.TurnEnded() {
			return errStopWatch
		}
		if returnOnPark && r.State == peerclient.StateParked {
			return errStopWatch
		}
		k := makeWaitStateKey(r)
		if haveKey && k == lastKey {
			return nil
		}
		lastKey = k
		haveKey = true
		// Don't spam waiting/delivered unless we want state transitions; emit
		// running, parked, approved as they happen.
		if r.State == "waiting" || r.State == "delivered" {
			return nil
		}
		if asJSON {
			writeJSON(e.out, map[string]any{"event": "state", "request": r})
			return nil
		}
		switch r.State {
		case "running":
			fmt.Fprintf(e.out, "request %s running (attempt %d)\n", r.ID, r.Attempt)
		case peerclient.StateParked:
			printedParked = true
			line := fmt.Sprintf("request %s parked (round %d)", r.ID, r.ApprovalCycles)
			if r.ParkReason != nil && *r.ParkReason != "" {
				line += ": " + *r.ParkReason
			}
			if r.Step != nil && *r.Step != "" {
				line += "\nblocked on: " + *r.Step
			}
			fmt.Fprintln(e.out, line)
		case peerclient.StateApproved:
			fmt.Fprintf(e.out, "request %s approved (round %d)\n", r.ID, r.ApprovalCycles)
		}
		return nil
	}

	for {
		if time.Until(deadline) <= 0 {
			break
		}
		wctx, cancel := context.WithDeadline(c.Context, deadline)
		err := cl.WatchRequest(wctx, id, lastSeq, true, 0, handleState, handleMsg)
		cancel()
		if errors.Is(err, errStopWatch) || err == nil {
			if haveReq && (lastReq.TurnEnded() || (returnOnPark && lastReq.State == peerclient.StateParked)) {
				break
			}
			// Stream closed cleanly before turn ended (e.g. hub restart); brief
			// pause before reconnecting from lastSeq.
			if c.Context.Err() != nil {
				return c.Context.Err()
			}
			if !sleepUntil(c.Context, min(time.Second, time.Until(deadline))) {
				return c.Context.Err()
			}
			continue
		}
		if c.Context.Err() != nil {
			return c.Context.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || time.Now().After(deadline) {
			break
		}
		var u *peerclient.UnreachableError
		var se *peerclient.StreamError
		if errors.As(err, &u) || errors.As(err, &se) {
			// Transient drop: brief pause then reconnect from lastSeq.
			if !sleepUntil(c.Context, min(time.Second, time.Until(deadline))) {
				return c.Context.Err()
			}
			continue
		}
		return fmt.Errorf("waiting for request %s: %w", id, err)
	}

	if !haveReq {
		r, err := cl.Request(c.Context, id)
		if err != nil {
			return fmt.Errorf("waiting for request %s: %w", id, err)
		}
		lastReq = r
	}

	if returnOnPark && lastReq.State == peerclient.StateParked {
		if asJSON {
			writeJSON(e.out, map[string]any{"success": false, "terminal": false, "parked": true, "request": lastReq})
		} else {
			line := fmt.Sprintf("request %s parked (round %d)", lastReq.ID, lastReq.ApprovalCycles)
			if lastReq.ParkReason != nil && *lastReq.ParkReason != "" {
				line += ": " + *lastReq.ParkReason
			}
			if lastReq.Step != nil && *lastReq.Step != "" {
				line += "\nblocked on: " + *lastReq.Step
			}
			fmt.Fprintln(e.out, line)
		}
		return exitStatus(exitParked)
	}

	outcome := derefStr(lastReq.LastTurnOutcome)
	ok := (lastReq.State == peerclient.StateIdle || (lastReq.State == peerclient.StateClosed && derefStr(lastReq.ClosedReason) == "child_done")) && outcome == peerclient.StateDone
	var files []resultFile
	if lastReq.TurnEnded() {
		var err error
		if files, err = e.resultFiles(c, cl, id, deadline); err != nil {
			fmt.Fprintln(e.err, "result files:", err)
			ok = false
		}
	}
	if asJSON {
		writeJSON(e.out, map[string]any{"success": ok, "terminal": lastReq.Terminal(), "request": lastReq, "result_files": files})
	} else {
		status := lastReq.State
		if lastReq.State == peerclient.StateIdle && outcome != "" {
			status = outcome
		}
		line := fmt.Sprintf("request %s %s", lastReq.ID, status)
		if lastReq.Reason != nil {
			line += ": " + *lastReq.Reason
		}
		if !lastReq.TurnEnded() {
			line += fmt.Sprintf(" (still open after %s)", timeout)
		}
		if lastReq.State == peerclient.StateParked && lastReq.Step != nil && !printedParked {
			line += "\nblocked on: " + *lastReq.Step
		}
		// Prefer the latest target thread message text when available.
		body := derefStr(lastReq.Summary)
		if body == "" {
			for i := len(lastReq.Messages) - 1; i >= 0; i-- {
				if lastReq.Messages[i].Side == "target" {
					body = lastReq.Messages[i].Text
					break
				}
			}
		}
		if body != "" {
			line += "\n" + body
		}
		fmt.Fprintln(e.out, line)
		for _, f := range files {
			fmt.Fprintf(e.out, "file %q %d bytes [%s]", f.Name, f.Size, f.State)
			if f.Path != "" {
				fmt.Fprintf(e.out, " %s", f.Path)
			}
			fmt.Fprintln(e.out)
		}
	}
	if !ok {
		return errReported
	}
	return nil
}

// resultFile is one result file of the target's last message as `peer wait`
// reports it: Path is set once it is on this host (in --out when given).
type resultFile struct {
	peerclient.FileInfo
	Path string `json:"path,omitempty"`
}

// resultFiles waits until the files of thread id's last target message are
// no longer pending (or deadline, or their hour is over), and returns them
// with their local paths, checked against their SHA-256 and copied into
// --out when given. A file that did not arrive is an error only with --out.
func (e env) resultFiles(c *cli.Context, cl *peerclient.Client, id string, deadline time.Time) ([]resultFile, error) {
	var last peerclient.ThreadMessage
	for {
		r, err := cl.Request(c.Context, id)
		if err != nil {
			return nil, err
		}
		last = peerclient.ThreadMessage{}
		for _, m := range r.Messages {
			if m.Side == "target" {
				last = m
			}
		}
		pending := slices.ContainsFunc(last.Files, func(f peerclient.FileInfo) bool { return f.State == peerclient.FilePending })
		if !pending || !time.Now().Before(deadline) || time.Since(last.CreatedAt) > peerclient.ResultFileTTL {
			break
		}
		if !sleepUntil(c.Context, min(time.Second, time.Until(deadline))) {
			return nil, c.Context.Err()
		}
	}
	if len(last.Files) == 0 {
		return nil, nil
	}
	dir, err := peerclient.ResultsDir()
	if err != nil {
		return nil, err
	}
	var files []resultFile
	var missing []string
	for _, f := range last.Files {
		rf := resultFile{FileInfo: f}
		if f.State == peerclient.FileReceived {
			p, ok, err := peerclient.ResultFile(dir, id, last.Seq, f, c.String("out"))
			if err != nil {
				return nil, fmt.Errorf("file %q: %w", f.Name, err)
			}
			if ok {
				rf.Path = p
			}
		}
		if rf.Path == "" {
			missing = append(missing, strconv.Quote(f.Name))
		}
		files = append(files, rf)
	}
	if c.String("out") != "" && len(missing) > 0 {
		return files, fmt.Errorf("not on this host: %s", strings.Join(missing, ", "))
	}
	return files, nil
}

// ── status / show / hosts ───────────────────────────────────────────────

func (e env) status(c *cli.Context) error {
	if c.NArg() != 1 {
		return errors.New("usage: peer status <id>")
	}
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	r, err := cl.Request(c.Context, c.Args().First())
	if err != nil {
		return err
	}
	if jsonFlag(c) {
		writeJSON(e.out, map[string]any{"success": true, "request": r})
		return nil
	}
	fmt.Fprintf(e.out, "request %s (%s -> %s)\n", r.ID, r.Sender, r.Target)
	if r.Repo != nil && *r.Repo != "" {
		fmt.Fprintf(e.out, "  repo:            %s\n", *r.Repo)
	}
	if r.RequireApproval {
		fmt.Fprintf(e.out, "  require approval: true\n")
	}
	fmt.Fprintf(e.out, "  state:           %s\n", r.State)
	if r.LastTurnOutcome != nil && *r.LastTurnOutcome != "" {
		fmt.Fprintf(e.out, "  last turn:       %s\n", *r.LastTurnOutcome)
	}
	fmt.Fprintf(e.out, "  turn:            %d\n", r.Turn)
	fmt.Fprintf(e.out, "  attempts:        %d\n", r.Attempt)
	fmt.Fprintf(e.out, "  approval rounds: %d\n", r.ApprovalCycles)
	if r.Granted {
		fmt.Fprintf(e.out, "  granted:         true (%s)\n", derefStr(r.GrantedScope))
	}
	if r.ClosedReason != nil && *r.ClosedReason != "" {
		fmt.Fprintf(e.out, "  closed reason:   %s\n", *r.ClosedReason)
	}
	if r.ClosesAt != nil {
		rem := time.Until(*r.ClosesAt).Truncate(time.Second)
		fmt.Fprintf(e.out, "  closes:          %s (in %s)\n", r.ClosesAt.Local().Format(time.DateTime), rem)
	}
	if r.Step != nil && *r.Step != "" {
		stepLine := *r.Step
		if r.Tool != nil && *r.Tool != "" && !strings.HasPrefix(stepLine, *r.Tool) {
			stepLine = *r.Tool + ": " + stepLine
		}
		fmt.Fprintf(e.out, "  blocked step:    %s\n", stepLine)
		if r.ParkReason != nil && *r.ParkReason != "" {
			fmt.Fprintf(e.out, "  park reason:     %s\n", *r.ParkReason)
		}
	} else if r.ParkKind != nil && *r.ParkKind != "" {
		fmt.Fprintf(e.out, "  blocked step:    (%s park) %s\n", *r.ParkKind, derefStr(r.ParkReason))
	} else {
		fmt.Fprintf(e.out, "  blocked step:    none\n")
	}
	if r.ExpiresAt != nil {
		rem := time.Until(*r.ExpiresAt).Truncate(time.Second)
		fmt.Fprintf(e.out, "  expires:         %s (in %s)\n", r.ExpiresAt.Local().Format(time.DateTime), rem)
	} else {
		fmt.Fprintf(e.out, "  expires:         none\n")
	}
	if r.Reason != nil && *r.Reason != "" {
		fmt.Fprintf(e.out, "  reason:          %s\n", *r.Reason)
	} else if r.State == peerclient.StateExpired || r.State == peerclient.StateFailed {
		fmt.Fprintf(e.out, "  reason:          unknown (not recorded)\n")
	}
	if r.AllowanceUSD > 0 || r.SpentUSD > 0 || r.UsedSeconds > 0 {
		fmt.Fprintf(e.out, "  usage:           $%.4f / $%.2f, %ds / %ds\n", r.SpentUSD, r.AllowanceUSD, r.UsedSeconds, r.AllowanceSeconds)
	}
	if r.Summary != nil && *r.Summary != "" {
		fmt.Fprintf(e.out, "  summary:\n%s\n", *r.Summary)
	}
	return nil
}

func (e env) show(c *cli.Context) error {
	if c.NArg() != 1 {
		return errors.New("usage: peer show <id>")
	}
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	d, err := cl.RequestDetail(c.Context, c.Args().First())
	if err != nil {
		return err
	}
	if jsonFlag(c) {
		writeJSON(e.out, map[string]any{"success": true, "request": d.Request, "messages": d.Messages})
		return nil
	}
	r := d.Request
	fmt.Fprintf(e.out, "request %s (%s -> %s) [%s]\n", r.ID, r.Sender, r.Target, r.State)
	fmt.Fprintf(e.out, "turn: %d  attempts: %d  approval rounds: %d", r.Turn, r.Attempt, r.ApprovalCycles)
	if r.Granted {
		fmt.Fprintf(e.out, "  granted: %s", derefStr(r.GrantedScope))
	}
	if r.Reason != nil && *r.Reason != "" {
		fmt.Fprintf(e.out, "  reason: %s", *r.Reason)
	} else if r.State == peerclient.StateExpired || derefStr(r.LastTurnOutcome) == peerclient.StateFailed {
		fmt.Fprintf(e.out, "  reason: unknown (not recorded)")
	}
	if r.ClosedReason != nil && *r.ClosedReason != "" {
		fmt.Fprintf(e.out, "  closed: %s", *r.ClosedReason)
	}
	fmt.Fprintln(e.out)
	if r.ExpiresAt != nil {
		fmt.Fprintf(e.out, "turn expires: %s\n", r.ExpiresAt.Local().Format(time.DateTime))
	}
	if r.ClosesAt != nil {
		fmt.Fprintf(e.out, "thread closes: %s\n", r.ClosesAt.Local().Format(time.DateTime))
	}
	if len(r.Messages) > 0 {
		fmt.Fprintln(e.out, "\nMessages:")
		for _, tm := range r.Messages {
			receipt := "sent"
			if tm.ReadAt != nil {
				receipt = "read"
			} else if tm.DeliveredAt != nil {
				receipt = "delivered"
			}
			who := r.Sender
			if tm.Side == "target" {
				who = r.Target
			}
			extra := ""
			if tm.TurnOutcome != nil && *tm.TurnOutcome != "" {
				extra = " (" + *tm.TurnOutcome
				if tm.TurnReason != nil && *tm.TurnReason != "" {
					extra += ": " + *tm.TurnReason
				}
				extra += ")"
			}
			fmt.Fprintf(e.out, "  #%d %s %s [%s]%s\n%s\n", tm.Seq, tm.CreatedAt.Local().Format(time.DateTime), who, receipt, extra, tm.Text)
			for _, f := range tm.Files {
				fmt.Fprintf(e.out, "    file %q %d bytes sha256 %s… [%s]", f.Name, f.Size, f.SHA256[:min(12, len(f.SHA256))], f.State)
				if dir, err := peerclient.ResultsDir(); err == nil && tm.Side == "target" && f.State == peerclient.FileReceived {
					if p, ok, _ := peerclient.ResultFile(dir, r.ID, tm.Seq, f, ""); ok {
						fmt.Fprintf(e.out, " %s", p)
					}
				}
				fmt.Fprintln(e.out)
			}
		}
	} else {
		fmt.Fprintf(e.out, "\nPrompt:\n%s\n", r.Text)
	}
	if r.Step != nil && *r.Step != "" {
		fmt.Fprintf(e.out, "\nLast blocked step:\n%s\n", *r.Step)
		if r.ParkReason != nil && *r.ParkReason != "" {
			fmt.Fprintf(e.out, "Park reason: %s\n", *r.ParkReason)
		}
	}
	if r.Summary != nil && *r.Summary != "" && len(r.Messages) == 0 {
		fmt.Fprintf(e.out, "\nResult:\n%s\n", *r.Summary)
	}
	fmt.Fprintln(e.out, "\nTimeline:")
	fmt.Fprintf(e.out, "  %s  created by %s\n", r.CreatedAt.Local().Format(time.DateTime), r.Sender)
	if r.DeliveredAt != nil {
		fmt.Fprintf(e.out, "  %s  delivered to %s\n", r.DeliveredAt.Local().Format(time.DateTime), r.Target)
	}
	if r.ClaimedAt != nil {
		fmt.Fprintf(e.out, "  %s  claimed (attempt %d)\n", r.ClaimedAt.Local().Format(time.DateTime), r.Attempt)
	}
	if r.NotifiedAt != nil {
		fmt.Fprintf(e.out, "  %s  approval prompt sent (round %d)\n", r.NotifiedAt.Local().Format(time.DateTime), r.ApprovalCycles)
	}
	for _, m := range d.Messages {
		phase := ""
		if m.Phase != nil && *m.Phase != "" {
			phase = " [" + *m.Phase + "]"
		}
		fmt.Fprintf(e.out, "  %s  %s%s from %s: %s\n", m.CreatedAt.Local().Format(time.DateTime), m.Kind, phase, m.Sender, peerclient.OneLine(derefStr(m.Body), 120))
	}
	if !r.UpdatedAt.Equal(r.CreatedAt) {
		fmt.Fprintf(e.out, "  %s  state=%s\n", r.UpdatedAt.Local().Format(time.DateTime), r.State)
	}
	return nil
}

func (e env) closeThread(c *cli.Context) error {
	if c.NArg() != 1 {
		return errors.New("usage: peer close <id>")
	}
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	r, err := cl.Close(c.Context, c.Args().First())
	if err != nil {
		return err
	}
	if jsonFlag(c) {
		writeJSON(e.out, map[string]any{"success": true, "request": r})
		return nil
	}
	fmt.Fprintf(e.out, "thread %s %s\n", r.ID, r.State)
	return nil
}

func (e env) cancel(c *cli.Context) error {
	if c.NArg() != 1 {
		return errors.New("usage: peer cancel <id>")
	}
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	r, err := cl.Cancel(c.Context, c.Args().First())
	if err != nil {
		return err
	}
	if jsonFlag(c) {
		writeJSON(e.out, map[string]any{"success": true, "request": r})
		return nil
	}
	fmt.Fprintf(e.out, "request %s %s\n", r.ID, r.State)
	return nil
}

func (e env) hosts(c *cli.Context) error {
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	hs, err := cl.Hosts(c.Context)
	if err != nil {
		return err
	}
	if jsonFlag(c) {
		writeJSON(e.out, map[string]any{"success": true, "hosts": hs})
		return nil
	}
	if len(hs) == 0 {
		fmt.Fprintln(e.out, "No hosts registered.")
		return nil
	}
	tw := tabwriter.NewWriter(e.out, 0, 2, 2, ' ', 0)
	for _, h := range hs {
		up := "down"
		if h.Up {
			up = "up"
		}
		busy := "idle"
		if h.Busy {
			busy = "busy"
		}
		ver := "-"
		if h.Version != "" {
			ver = h.Version
			if h.VersionState != "" && h.VersionState != "unknown" {
				ver += " (" + h.VersionState + ")"
			}
		}
		seen := "-"
		if !h.LastSeenAt.IsZero() {
			ago := time.Since(h.LastSeenAt).Truncate(time.Second)
			if ago < 0 {
				ago = 0
			}
			seen = ago.String() + " ago"
		}
		data := ""
		if h.DataAddr != "" {
			if h.Data.Port > 0 {
				data = "data=" + net.JoinHostPort(h.DataAddr, strconv.Itoa(h.Data.Port))
			} else {
				data = "data=" + h.DataAddr
			}
		}
		recv := "recv=no"
		if h.Data.Receive {
			if len(h.Data.Features) > 0 {
				recv = "recv=" + strings.Join(h.Data.Features, ",")
			} else {
				recv = "recv=yes"
			}
		} else if len(h.Data.Features) > 0 {
			recv = "recv=no(" + strings.Join(h.Data.Features, ",") + ")"
		}
		role := "role=" + cmp.Or(h.Role, "-")
		if h.User != "" {
			role += "(" + h.User + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\tgate=%s\tver=%s\tseen=%s\t%s\t%s\t%s\n",
			h.Name, up, busy, role, h.Gate, ver, seen, data, recv, h.Description)
	}
	_ = tw.Flush()
	return nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func sleepUntil(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// ── run side ────────────────────────────────────────────────────────────

// park is the run's PreToolUse hook, or with --denied its PermissionDenied
// hook. Every PreToolUse failure denies the call; the hub report is best
// effort (the park file decides the outcome). The PermissionDenied hook
// writes nothing to stdout, so Claude Code does not retry the call.
func (e env) park(c *cli.Context) error {
	var hub peerclient.HubRunAPI
	if cl, err := hubClient(c); err == nil {
		hub = cl.RunAPI()
	}
	if c.Bool("denied") {
		if err := peerclient.ParkDenied(c.Context, e.in, os.Getenv, hub); err != nil {
			fmt.Fprintln(e.err, err)
		}
		return nil
	}
	if code := peerclient.Park(c.Context, e.in, os.Getenv, hub).Emit(e.out, e.err); code != 0 {
		return exitStatus(code)
	}
	return nil
}

// ── inbox / result ──────────────────────────────────────────────────────

func (e env) inbox(c *cli.Context) error {
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	ms, err := cl.Inbox(c.Context)
	if err != nil {
		return err
	}
	if ms == nil {
		ms = []peerclient.Message{}
	}
	if jsonFlag(c) {
		writeJSON(e.out, map[string]any{"success": true, "messages": ms})
		return nil
	}
	if len(ms) == 0 {
		fmt.Fprintln(e.out, "No unread messages.")
	}
	for _, m := range ms {
		fmt.Fprintln(e.out, summary(m))
	}
	return nil
}

func (e env) list(c *cli.Context) error {
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	a, err := cl.ListFiltered(c.Context, c.Int("limit"), c.String("state"), c.String("host"))
	if err != nil {
		return err
	}
	if jsonFlag(c) {
		writeJSON(e.out, map[string]any{"success": true, "requests": a.Requests, "messages": a.Messages})
		return nil
	}
	if len(a.Requests) == 0 {
		fmt.Fprintln(e.out, "No requests.")
		return nil
	}
	for _, raw := range a.Requests {
		var r struct {
			ID, Sender, Target, State, Text string
			CreatedAt                       time.Time `json:"created_at"`
			Reason, Summary                 *string
			LastTurnOutcome                 *string `json:"last_turn_outcome"`
			MessageCount                    int     `json:"message_count"`
		}
		_ = json.Unmarshal(raw, &r)
		snippet := r.Text
		if r.Summary != nil && *r.Summary != "" {
			snippet = *r.Summary
		} else if r.Reason != nil && *r.Reason != "" {
			snippet = *r.Reason
		}
		st := r.State
		if r.State == peerclient.StateIdle && r.LastTurnOutcome != nil && *r.LastTurnOutcome != "" {
			st = "idle/" + *r.LastTurnOutcome
		}
		msgs := ""
		if r.MessageCount > 0 {
			msgs = fmt.Sprintf(" (%d msg)", r.MessageCount)
		}
		fmt.Fprintf(e.out, "%s %s %s->%s [%s]%s %s\n",
			r.CreatedAt.Local().Format(time.DateTime), r.ID, r.Sender, r.Target, st, msgs, peerclient.OneLine(snippet, 80))
	}
	return nil
}

func (e env) result(c *cli.Context) error {
	if c.NArg() != 2 {
		return errors.New("usage: peer result <sender> <id>")
	}
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	m, err := cl.Read(c.Context, c.Args().Get(0), c.Args().Get(1))
	if err != nil {
		return err
	}
	if jsonFlag(c) {
		writeJSON(e.out, map[string]any{"success": true, "message": m})
		return nil
	}
	fmt.Fprintln(e.out, summary(m))
	return nil
}

func summary(m peerclient.Message) string {
	s := fmt.Sprintf("#%d %s %s from %s (id %s", m.Seq, m.CreatedAt.Local().Format(time.DateTime), m.Kind, m.Sender, m.ID)
	if m.RequestID != nil {
		s += ", request " + *m.RequestID
	}
	s += ")"
	if m.Phase != nil {
		s += " [" + *m.Phase + "]"
	}
	if m.Body != nil {
		s += " " + *m.Body
	}
	return s
}

// ── listen ──────────────────────────────────────────────────────────────

func (e env) listen(c *cli.Context) error {
	cl, err := hubClient(c)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(c.Context, os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(e.err, nil))
	enc := json.NewEncoder(e.out)
	l := &peerclient.Listener{
		Client: cl, Instance: peerclient.NewInstance(), StartedAt: time.Now(), Log: log,
		Deliver: func(m peerclient.Message) error { return enc.Encode(m) },
		OnHello: func(id peerclient.Identity) {
			attrs := []any{"host", id.Host, "node", id.Node, "role", id.Role, "kinds", strings.Join(id.Kinds, ",")}
			if id.DataAddr != "" {
				attrs = append(attrs, "data_addr", id.DataAddr)
			}
			log.Info("hello", attrs...)
		},
		UpgradeWatch:   c.String("restart-on-upgrade"),
		Version:        version,
		Description:    c.String("description"),
		DataAddrSocket: c.String("data-addr-socket"),
	}
	if c.String("claude") != "" {
		if l.Runs, err = runsConfig(c, log); err != nil {
			return err
		}
	}
	if l.Files, err = filesConfig(c, log, l.Runs != nil); err != nil {
		return err
	}
	if l.Runs != nil {
		l.Runs.Files = l.Files
	}
	log.Info("listening", "hub", cl.Base(), "instance", l.Instance, "runs", l.Runs != nil)
	err = l.Run(ctx)
	if errors.Is(err, peerclient.ErrUpgraded) {
		reloadUserManager(log)
		return nil
	}
	return err
}

// reloadUserManager runs `systemctl --user daemon-reload` before an upgrade
// restart when this listener is a systemd unit (INVOCATION_ID set), so the
// restart runs the changed unit's ExecStart. Best effort: a failure is
// logged.
func reloadUserManager(log *slog.Logger) {
	if os.Getenv("INVOCATION_ID") == "" {
		return
	}
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, systemctl, "--user", "daemon-reload").CombinedOutput(); err != nil {
		log.Warn("systemctl --user daemon-reload failed; the restart may run the old unit", "error", err, "output", strings.TrimSpace(string(out)))
	}
}

// runsConfig is the listener's run configuration. A run's budget and
// deadline come from each claim (the request's remaining allowance): the
// hub fails a running request as timed out only after its remaining time
// plus a grace, so the listener's deadline, its remaining time, ends the run
// first.
func runsConfig(c *cli.Context, log *slog.Logger) (*peerclient.Runs, error) {
	var policy peerclient.Policy
	if p := c.String("policy-file"); p != "" {
		var err error
		if policy, err = peerclient.LoadPolicy(p); err != nil {
			return nil, err
		}
	}
	state, err := stateDir(c)
	if err != nil {
		return nil, err
	}
	outbox, err := peerclient.OpenOutbox(filepath.Join(state, "outbox"))
	if err != nil {
		return nil, fmt.Errorf("opening the result outbox: %w", err)
	}
	rules := peerclient.DefaultRules()
	if allow := c.StringSlice("allow"); len(allow) > 0 {
		rules.Allow = allow
	}
	if deny := c.StringSlice("deny"); len(deny) > 0 {
		rules.Deny = deny
	}
	checkouts, err := parseCheckouts(c.StringSlice("checkouts"))
	if err != nil {
		return nil, err
	}
	return &peerclient.Runs{
		Launcher: peerclient.Launcher{
			Claude: c.String("claude"), Peer: c.String("peer"), Dir: c.String("run-dir"), Rules: rules, Policy: policy,
			Model: c.String("model"), Log: log,
		},
		Checkout:  c.String("checkout"),
		Checkouts: checkouts,
		RunsDir:   filepath.Join(state, peerclient.RunsDirName),
		Outbox:    outbox,
	}, nil
}

// stateDir is the listener's state directory: --state-dir, else
// homelab-peer under the user's state home.
func stateDir(c *cli.Context) (string, error) {
	if s := c.String("state-dir"); s != "" {
		return s, nil
	}
	dir, err := stateHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "homelab-peer"), nil
}

// filesConfig is the listener's data plane: it pushes what `peer send
// --file` and finished runs spooled on this host, receives the result files
// of the threads this host starts, and receives a starter's files when this
// listener runs requests itself. The Home Assistant add-on
// (--data-addr-socket) receives on 127.0.0.1 behind its own tailscaled, with
// lower limits (docs/p2p-data-plane.md, section 3).
func filesConfig(c *cli.Context, log *slog.Logger, runs bool) (*peerclient.DataPlane, error) {
	d := &peerclient.DataPlane{Log: log}
	if spool, err := peerclient.SpoolDir(); err != nil {
		log.Warn("not pushing files", "error", err)
	} else {
		d.Spool = spool
	}
	if sock := c.String("data-addr-socket"); sock != "" {
		d.Loopback, d.WhoIsSocket, d.Limits = true, sock, &peerclient.HALimits
	}
	results, err := peerclient.ResultsDir()
	if err != nil {
		return nil, err
	}
	d.Results = results
	if runs {
		state, err := stateDir(c)
		if err != nil {
			return nil, err
		}
		d.Quarantine = filepath.Join(state, "files", "in")
	}
	return d, nil
}

func validCheckoutName(name string) bool {
	if name == "" || len(name) > 64 || name == "." || name == ".." {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// parseCheckouts parses repeatable "name=path" checkout entries into a map of
// repo name to absolute path.
func parseCheckouts(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		name, path, ok := strings.Cut(entry, "=")
		if !ok || name == "" || path == "" {
			return nil, fmt.Errorf("--checkouts entry %q must be name=path", entry)
		}
		if !validCheckoutName(name) {
			return nil, fmt.Errorf("--checkouts name %q is not a valid repo name", name)
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		out[name] = abs
	}
	return out, nil
}

func stateHome() (string, error) {
	if d := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(d) {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("no state directory: pass --state-dir (%w)", err)
	}
	return filepath.Join(home, ".local", "state"), nil
}
