package peerclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Runs turns the requests pushed to this host into headless runs. A
// Listener without Runs only receives messages.
type Runs struct {
	// Launcher starts each run. The listener sets its Hub to this client's
	// run operations and adds PEER_HUB_URL to its Env, so the run's peer
	// commands and its park hook reach the same hub.
	Launcher Launcher
	// Checkout, when set, is the git checkout each request runs in a
	// worktree of: RunsDir/<request>, made at the checkout's HEAD on the
	// request's first run, kept across its resumes and removed when it
	// ends. Without it runs use Launcher.Dir.
	Checkout string
	// Checkouts maps named repos (from `send request --repo <name>`) to git
	// checkouts on this host.
	Checkouts map[string]string
	// RunsDir holds one entry per request in progress (RunsDirName): its
	// worktree, or an empty marker without a checkout, so the listener can
	// delete the request's worktree and Claude session once the hub ends
	// it. Required with Checkout; empty keeps no record.
	RunsDir string
	// Outbox holds results and parks the hub has not taken yet.
	Outbox *Outbox
	// Files, when set, is this listener's data plane: a claim moves the
	// thread's received files into the run's directory (FilesDir).
	Files *DataPlane
	// CanaryRetry is the wait before the canary runs again after an
	// inconclusive result; it doubles up to MaxCanaryRetry. Zero means
	// DefaultCanaryRetry.
	CanaryRetry time.Duration
}

// resultPostTimeout bounds one result post when the listener is stopping.
const resultPostTimeout = 30 * time.Second

// sweepEvery is how often an idle listener asks the hub about the requests
// it keeps a worktree or session for (one parked, then denied or expired,
// gets no frame).
const sweepEvery = 10 * time.Minute

// Canary retry backoff while the gate is unverified.
const (
	DefaultCanaryRetry = time.Minute
	MaxCanaryRetry     = 15 * time.Minute
)

// gate is the canary's verdict.
type gate int

const (
	gatePending gate = iota
	gateVerified
	gateUnverified
)

// runner executes pushed requests one at a time per host: frames queue
// in arrival order, the head is claimed at its frame's attempt, and a claim
// the hub refuses (busy, not claimable) is dropped until the next push.
type runner struct {
	cfg      Runs
	launcher Launcher
	client   *Client
	hub      HubRunAPI
	instance string
	log      *slog.Logger

	mu        sync.Mutex
	queue     []RequestFrame
	wake      chan struct{}
	gate      gate
	flipped   chan struct{} // signalled when unverified() changes
	current   RequestFrame  // frame claimed or running; zero ID when idle
	cancel    context.CancelFunc
	cancelled bool
	terminal  bool          // current run's thread ended (close/cancel/expire): remove worktree/session
	ended     chan struct{} // signalled when a run (or refused claim) ends
	stopping  bool          // nothing more is claimed: the listener restarts
}

func newRunner(cfg Runs, client *Client, instance string, log *slog.Logger) *runner {
	hub := client.RunAPI()
	l := cfg.Launcher
	l.Env = append(slices.Clone(l.Env), EnvHubURL+"="+client.Base())
	if l.Log == nil {
		l.Log = log
	}
	return &runner{cfg: cfg, launcher: l, client: client, hub: hub, instance: instance, log: log,
		wake: make(chan struct{}, 1), flipped: make(chan struct{}, 1), ended: make(chan struct{}, 1)}
}

// push queues a pushed request frame. A frame for the request already
// claimed or running is a repeat unless it is newer than the one that run
// started from: an approval can arrive while the run that parked is still
// winding down (the hook reports the park first), and that frame runs once
// the current run ends. A frame for a request already queued replaces it
// unless it is older. Once the gate is unverified nothing is queued: the
// request stays on the hub, unclaimed, until it expires or another listener
// takes it.
func (r *runner) push(f RequestFrame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f.ID == r.current.ID && !newerFrame(f, r.current) {
		return
	}
	if r.gate == gateUnverified {
		r.log.Warn("not claiming request: the gate is unverified on this host", "request", f.ID, "sender", f.Sender)
		return
	}
	if i := slices.IndexFunc(r.queue, func(q RequestFrame) bool { return q.ID == f.ID }); i >= 0 {
		if !newerFrame(r.queue[i], f) {
			r.queue[i] = f
		}
		return
	}
	r.queue = append(r.queue, f)
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// newerFrame reports whether f moved its thread on from was: a later turn,
// attempt or approval cycle, or an approval of the same attempt.
func newerFrame(f, was RequestFrame) bool {
	switch {
	case f.Turn != was.Turn:
		return f.Turn > was.Turn
	case f.Attempt != was.Attempt:
		return f.Attempt > was.Attempt
	case f.ApprovalCycles != was.ApprovalCycles:
		return f.ApprovalCycles > was.ApprovalCycles
	default:
		return f.State == StateApproved && was.State != StateApproved
	}
}

// active is the lease report for hello: the request claimed or running,
// and every request whose result or park is still in the outbox.
func (r *runner) active() []string {
	r.mu.Lock()
	current := r.current.ID
	r.mu.Unlock()
	ids := r.cfg.Outbox.Pending()
	if current != "" && !slices.Contains(ids, current) {
		ids = append(ids, current)
	}
	return ids
}

// unverified is the gate state hello reports.
func (r *runner) unverified() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gate == gateUnverified
}

// cancelRuns stops runs the hub no longer holds (from Hello's lease check)
// and drops their outbox reports. Open threads (e.g. an idle thread whose
// late PostResult was still in the outbox) keep their worktree and session
// until either closeThreads (SSE cancel) or sweep confirms they are terminal.
func (r *runner) cancelRuns(ids []string) {
	r.stopRuns(ids, false)
}

// closeThreads handles terminal thread notifications (SSE cancel on close,
// cancel, or expire): stops any running turn, drops outbox reports, and
// removes the local worktree and Claude session.
func (r *runner) closeThreads(ids []string) {
	r.stopRuns(ids, true)
}

func (r *runner) stopRuns(ids []string, terminal bool) {
	if len(ids) == 0 {
		return
	}
	r.cfg.Outbox.Drop(ids)
	var cleanup []string
	r.mu.Lock()
	r.queue = slices.DeleteFunc(r.queue, func(f RequestFrame) bool { return slices.Contains(ids, f.ID) })
	runningID := r.current.ID
	if runningID != "" && slices.Contains(ids, runningID) {
		r.log.Warn("the hub no longer holds this run; cancelling it", "request", runningID)
		r.cancelled = true
		if terminal {
			r.terminal = true
		}
		r.cancel()
	}
	if terminal {
		for _, id := range ids {
			if id != "" && id != runningID {
				cleanup = append(cleanup, id)
			}
		}
	}
	r.mu.Unlock()
	if terminal {
		for _, id := range ids {
			r.cfg.Files.forget(id) // received files of a thread that ended before its claim
		}
	}
	if r.cfg.RunsDir != "" && len(cleanup) > 0 {
		cctx, cancel := context.WithTimeout(context.Background(), resultPostTimeout)
		defer cancel()
		for _, id := range cleanup {
			entry := filepath.Join(r.cfg.RunsDir, runDirName(id))
			if _, err := os.Stat(entry); err == nil {
				r.finish(cctx, id, "")
			}
		}
	}
}

// flush posts the outbox's stored reports (on every reconnect, before the
// hello).
func (r *runner) flush(ctx context.Context) {
	left, err := r.cfg.Outbox.Flush(ctx, r.hub)
	if err != nil || left > 0 {
		r.log.Warn("reports left in the outbox", "left", left, "error", err)
	}
}

// setGate records the canary's verdict. An unverified gate drops the queue
// (nothing is claimed); a change of unverified() signals flipped, so the
// listener says hello again.
func (r *runner) setGate(g gate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	was := r.gate == gateUnverified
	r.gate = g
	if g == gateUnverified {
		for _, f := range r.queue {
			r.log.Warn("not claiming request: the gate is unverified on this host", "request", f.ID, "sender", f.Sender)
		}
		r.queue = nil
	}
	if was != (g == gateUnverified) {
		select {
		case r.flipped <- struct{}{}:
		default:
		}
	}
}

// loop proves the gate, then runs queued requests until ctx ends.
func (r *runner) loop(ctx context.Context) {
	if !r.proveGate(ctx) {
		return
	}
	r.sweep(ctx)
	tick := time.NewTicker(sweepEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			r.sweep(ctx)
			continue
		case <-r.wake:
		}
		for ctx.Err() == nil {
			f, runCtx, ok := r.next(ctx)
			if !ok {
				break
			}
			r.handle(runCtx, f)
			r.done()
		}
	}
}

// proveGate runs the canary until it verifies the gate (true), proves it
// broken or ctx ends (false). While the canary is inconclusive the gate is
// unverified, nothing is claimed, and the canary runs again on a capped
// backoff; a broken gate stays unverified until the listener restarts.
func (r *runner) proveGate(ctx context.Context) bool {
	retry := r.cfg.CanaryRetry
	if retry <= 0 {
		retry = DefaultCanaryRetry
	}
	for {
		err := r.canary(ctx)
		if err == nil {
			r.setGate(gateVerified)
			r.log.Info("gate verified: the hook's deny blocks and a classifier block reaches the denied hook")
			return true
		}
		r.setGate(gateUnverified)
		if ctx.Err() != nil {
			return false
		}
		if errors.Is(err, ErrGateBroken) {
			r.log.Error("gate unverified: the canary proved it broken; no requests will be claimed until the listener restarts", "error", err)
			return false
		}
		r.log.Error("gate unverified: the canary was inconclusive; no requests will be claimed until it passes", "error", err, "retry_in", retry.String())
		select {
		case <-ctx.Done():
			return false
		case <-time.After(retry):
		}
		retry = min(retry*2, MaxCanaryRetry)
	}
}

// canary runs the gate proof where a request would run: a fresh worktree of
// the checkout (RunsDir/.canary, removed after), else Launcher.Dir.
func (r *runner) canary(ctx context.Context) error {
	l := r.launcher
	if r.cfg.Checkout != "" {
		l.Dir = filepath.Join(r.cfg.RunsDir, canaryDirName)
		_ = RemoveRunWorktree(ctx, r.cfg.Checkout, l.Dir) // a stale one from a killed listener
		if err := PrepareRunWorktree(ctx, r.cfg.Checkout, l.Dir); err != nil {
			return fmt.Errorf("preparing the canary worktree: %w", err)
		}
		defer func() {
			if err := RemoveRunWorktree(context.WithoutCancel(ctx), r.cfg.Checkout, l.Dir); err != nil {
				r.log.Warn("removing the canary worktree failed", "error", err)
			}
		}()
	}
	_, err := Canary(ctx, l, "")
	return err
}

// canaryDirName is the canary's worktree under RunsDir; no request's
// (runDirName never starts with a dot).
const canaryDirName = ".canary"

// checkoutFor returns the git checkout path to use for repo (nil/empty means
// the default Checkout). An unconfigured repo name returns an error.
func (r *runner) checkoutFor(repo *string) (string, error) {
	if repo == nil || *repo == "" {
		return r.cfg.Checkout, nil
	}
	if p := r.cfg.Checkouts[*repo]; p != "" {
		return p, nil
	}
	return "", fmt.Errorf("unknown repo %q on this host", *repo)
}

// runDir is the working directory of request id's runs: its worktree with a
// checkout (created on its first run), else Launcher.Dir with an empty
// marker in RunsDir, so the sweep finds the request.
func (r *runner) runDir(ctx context.Context, id, checkout string) (string, error) {
	if r.cfg.RunsDir == "" {
		return r.sharedDir(), nil
	}
	entry := filepath.Join(r.cfg.RunsDir, runDirName(id))
	if checkout != "" {
		return entry, PrepareRunWorktree(ctx, checkout, entry)
	}
	return r.sharedDir(), os.MkdirAll(entry, 0o700)
}

// sharedDir is where a run without a worktree works: the launcher's
// directory, or the listener's own (a run's files open it as a root).
func (r *runner) sharedDir() string { return cmp.Or(r.launcher.Dir, ".") }

// finish deletes what request id kept on this host once it has ended: its
// Claude session (transcript included: it holds every value the run was
// handed) and its worktree or marker.
func (r *runner) finish(ctx context.Context, id, checkout string) {
	dir := r.sharedDir()
	entry := ""
	if r.cfg.RunsDir != "" {
		entry = filepath.Join(r.cfg.RunsDir, runDirName(id))
		if checkout != "" {
			dir = entry
		}
	}
	err := r.launcher.Forget(dir, id)
	r.cfg.Files.forget(id)
	if r.cfg.Files != nil {
		// Without a worktree the files sit in the shared directory.
		err = errors.Join(err, removeTaken(dir, id))
	}
	if entry != "" {
		if checkout != "" {
			err = errors.Join(err, RemoveRunWorktree(ctx, checkout, entry))
		} else {
			// If entry was a worktree of a named checkout whose request was
			// pruned or removed from config, forget its session under entry too.
			err = errors.Join(err, r.launcher.Forget(entry, id), os.RemoveAll(entry))
			for _, c := range r.allCheckouts() {
				_ = RemoveRunWorktree(ctx, c, entry)
			}
		}
	}
	if err != nil {
		r.log.Warn("cleaning up after the request failed", "request", id, "error", err)
	}
}

func (r *runner) allCheckouts() []string {
	var out []string
	if r.cfg.Checkout != "" {
		out = append(out, r.cfg.Checkout)
	}
	for _, p := range r.cfg.Checkouts {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// sweep asks the hub about every request with an entry in RunsDir but the
// one running, and finishes those that ended (or that the hub no longer
// knows). One the hub cannot answer for now stays until the next sweep.
func (r *runner) sweep(ctx context.Context) {
	if r.cfg.RunsDir == "" {
		return
	}
	entries, err := os.ReadDir(r.cfg.RunsDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			r.log.Warn("listing the runs directory failed", "error", err)
		}
		return
	}
	for _, e := range entries {
		id := runIDOf(e.Name())
		r.mu.Lock()
		busy := id == r.current.ID || slices.ContainsFunc(r.queue, func(f RequestFrame) bool { return f.ID == id })
		r.mu.Unlock()
		if id == "" || busy || ctx.Err() != nil {
			continue
		}
		req, err := r.client.Request(ctx, id)
		if err == nil && !req.Terminal() {
			continue
		}
		if err != nil && !IsProblem(err, "unknown_request") {
			continue
		}
		r.log.Info("request ended; removing its worktree and session", "request", id, "state", req.State)
		var checkout string
		if err == nil {
			checkout, _ = r.checkoutFor(req.Repo)
		}
		r.finish(ctx, id, checkout)
	}
}

// next pops the head of the queue and marks it current before the claim, so
// a hello in between reports the claim in flight.
func (r *runner) next(ctx context.Context) (RequestFrame, context.Context, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queue) == 0 || r.stopping {
		return RequestFrame{}, nil, false
	}
	f := r.queue[0]
	r.queue = r.queue[1:]
	runCtx, cancel := context.WithCancel(ctx)
	r.current, r.cancel, r.cancelled, r.terminal = f, cancel, false, false
	return f, runCtx, true
}

func (r *runner) done() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancel()
	r.current, r.cancel, r.cancelled, r.terminal = RequestFrame{}, nil, false, false
	select {
	case r.ended <- struct{}{}:
	default:
	}
}

// stopIfIdle stops claiming and reports true when nothing is claimed or
// running (a parked request holds no run); false leaves the runner as is.
func (r *runner) stopIfIdle() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current.ID != "" {
		return false
	}
	r.stopping = true
	return true
}

func (r *runner) wasCancelled() (cancelled, terminal bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancelled, r.terminal
}

// handle claims one thread turn, runs it and reports its outcome, a park or a
// done or failed result, through the outbox. The worktree and Claude session
// stay until the thread ends (closed, cancelled, expired, or child auto-close).
func (r *runner) handle(ctx context.Context, f RequestFrame) {
	log := r.log.With("request", f.ID, "sender", f.Sender)
	checkout, checkoutErr := r.checkoutFor(f.Repo)
	sessionDir := r.launcher.Dir
	if r.cfg.RunsDir != "" && checkout != "" {
		sessionDir = filepath.Join(r.cfg.RunsDir, runDirName(f.ID))
	}
	hasSession := checkoutErr == nil && r.launcher.HasSession(sessionDir, f.ID)

	claim, err := r.client.Claim(ctx, f.ID, f.Attempt, r.instance, hasSession)
	if err != nil {
		if IsProblem(err, CodeBusy) || IsProblem(err, CodeNotClaimable) {
			log.Info("not claimed; waiting for the next push", "attempt", f.Attempt, "error", err)
		} else {
			log.Warn("claim failed", "attempt", f.Attempt, "error", err)
		}
		return
	}
	req := claim.Request
	ref := RunRef{RequestID: req.ID, Attempt: int(req.Attempt), Instance: r.instance, Token: claim.RunToken}
	log.Info("claimed", "attempt", ref.Attempt, "turn", req.Turn, "has_session", hasSession, "remaining_usd", claim.RemainingUSD, "remaining_seconds", claim.RemainingSeconds)

	env := Envelope{
		RequestID:       req.ID,
		Sender:          req.Sender,
		Granted:         req.Granted,
		RequireApproval: req.RequireApproval,
		DeniedReason:    claim.DeniedReason,
		DeniedStep:      claim.DeniedStep,
		NewMessages:     claim.Thread.NewMessages,
		History:         claim.Thread.History,
	}
	if req.ParentID != nil {
		env.Parent = *req.ParentID
	}
	if claim.ApprovedStepHash != "" {
		env.ApprovedStep = stepHashPrefix + claim.ApprovedStepHash // the hook's StepHash form
		env.ApprovedStepText = claim.ApprovedStepText
	} else if claim.LimitApproved {
		env.LimitApproved = true
	}

	checkout, checkoutErr = r.checkoutFor(req.Repo)
	var o Outcome
	var dir string // the run's directory, once prepared
	if checkoutErr != nil {
		o = Outcome{State: RunFailed, Code: ReasonRunFailed, Reason: checkoutErr.Error()}
	} else if claim.RemainingUSD <= 0 || claim.RemainingSeconds <= 0 {
		// Nothing left to run on: ask for more instead of starting.
		reason := "the request's cost or time allowance is used up"
		o = Outcome{State: RunParked, Reason: reason, Park: &ParkRecord{Kind: ParkLimit, Reason: reason, At: time.Now().UTC()}}
	} else if dir, err = r.runDir(ctx, req.ID, checkout); err != nil {
		dir = ""
		o = Outcome{State: RunFailed, Code: ReasonRunFailed, Reason: "preparing the run worktree: " + err.Error()}
	} else if env.Files, err = r.takeFiles(ctx, dir, checkout, req.ID, claim.Thread); err != nil {
		o = Outcome{State: RunFailed, Code: ReasonRunFailed, Reason: "the starter's files: " + err.Error()}
	} else {
		if r.cfg.Files != nil {
			env.OutDir = outDir(req.ID)
			if claim.ApprovedStepHash == "" && !claim.LimitApproved {
				// A new turn: an earlier turn's leftovers are not this one's result.
				_ = clearOut(dir, req.ID)
			}
		}
		// Best-effort read receipt as the run starts with the messages in its envelope.
		_ = r.client.MarkThreadRead(ctx, ref)
		o = r.launcher.Run(ctx, RunSpec{
			Ref: ref, Envelope: env, Text: req.Text, Dir: dir,
			BudgetUSD: claim.RemainingUSD, Deadline: time.Duration(claim.RemainingSeconds) * time.Second,
		})
	}
	if cancelled, terminal := r.wasCancelled(); cancelled {
		log.Info("run cancelled by the hub; no result posted", "outcome", o.State, "terminal", terminal)
		if terminal {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resultPostTimeout)
			r.finish(cctx, req.ID, checkout)
			cancel()
		}
		return
	}

	// Report even when the listener is stopping: the hub is still there.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resultPostTimeout)
	defer cancel()
	if o.State == RunParked {
		// A step park was reported by the hook already unless the hub was
		// unreachable then; a second report finds the request no longer
		// running. The worktree and session stay for the resume.
		err := r.cfg.Outbox.PostPark(pctx, r.hub, o.ParkReport(ref))
		if err != nil && !IsProblem(err, CodeNotRunning) {
			log.Warn("reporting the park failed; kept in the outbox when retryable", "error", err)
		}
		log.Info("run parked", "kind", o.ParkReport(ref).Kind, "tool", o.Park.Tool, "session", o.SessionID,
			"spent_usd", o.SpentUSD, "used_seconds", o.UsedSeconds)
		return
	}
	// A child thread closes automatically when its turn ends; an ordinary
	// thread stays open (keeping its worktree and session until closed).
	if req.ParentID != nil && *req.ParentID != "" {
		defer r.finish(pctx, req.ID, checkout)
	}
	result := o.Result(ref)
	if dir != "" && r.cfg.Files != nil {
		files, skipped := r.cfg.Files.SpoolResults(req.ID, dir)
		result.Files = files
		if len(skipped) > 0 {
			log.Warn("result files not sent", "skipped", strings.Join(skipped, "; "))
			result.Summary = truncRunes(strings.TrimSpace(result.Summary+"\n\n(Files not sent: "+strings.Join(skipped, "; ")+")"), maxSummaryRunes)
		}
		_ = clearOut(dir, req.ID)
	}
	if err := r.cfg.Outbox.Post(pctx, r.hub, result); err != nil {
		log.Warn("posting the result failed; kept in the outbox when retryable", "outcome", o.State, "error", err)
		return
	}
	log.Info("run finished", "outcome", o.State, "session", o.SessionID, "spent_usd", o.SpentUSD, "used_seconds", o.UsedSeconds)
}

// filesDirName holds a thread's files in its run's directory:
// .peer/in/<thread>/<seq>/<name>.
const filesDirName = ".peer"

// takeFiles moves the files of the turn's new messages from the quarantine
// into dir/.peer/in/<thread>/<seq>/ and returns them for the envelope, with
// paths relative to dir. Files of earlier messages (a history after a lost
// session) are listed when they are still there.
func (r *runner) takeFiles(ctx context.Context, dir, checkout, id string, t ClaimThread) ([]EnvelopeFile, error) {
	var out []EnvelopeFile
	add := func(m ThreadMessage, must bool) error {
		if len(m.Files) == 0 || m.Side != "starter" {
			return nil
		}
		rel := filepath.Join(filesDirName, "in", runDirName(id), strconv.FormatInt(m.Seq, 10))
		_, err := r.cfg.Files.Take(id, m.Seq, m.Files, dir, rel)
		if err != nil {
			if must {
				return err
			}
			return nil
		}
		for _, f := range m.Files {
			e := EnvelopeFile{Path: filepath.Join(rel, f.Name), Size: f.Size, SHA256: f.SHA256}
			if !slices.Contains(out, e) {
				out = append(out, e)
			}
		}
		return nil
	}
	for _, m := range t.NewMessages {
		if err := add(m, true); err != nil {
			return nil, err
		}
	}
	for _, m := range t.History {
		_ = add(m, false)
	}
	if len(out) > 0 {
		excludeFilesDir(ctx, checkout)
	}
	return out, nil
}

// excludeFilesDir keeps .peer/ out of git in the checkout's worktrees, so a
// run's commit does not take the files along. Best effort. The path comes
// from the configured checkout, never from the run's directory, and the
// write goes through os.Root: a run can write to the shared git directory.
func excludeFilesDir(ctx context.Context, checkout string) {
	if checkout == "" {
		return
	}
	common, err := git(ctx, checkout, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return
	}
	root, err := os.OpenRoot(common)
	if err != nil {
		return
	}
	defer root.Close()
	const exclude = "info/exclude"
	line := "/" + filesDirName + "/"
	raw, err := root.ReadFile(exclude)
	if err != nil && !errors.Is(err, os.ErrNotExist) || slices.Contains(strings.Split(string(raw), "\n"), line) {
		return
	}
	if len(raw) > 0 && !strings.HasSuffix(string(raw), "\n") {
		line = "\n" + line
	}
	_ = root.MkdirAll("info", 0o755)
	f, err := root.OpenFile(exclude, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line + "\n")
	_ = f.Close()
}
