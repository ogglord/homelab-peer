package peer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
	"github.com/ogglord/homelab-peer/internal/store"
)

// transitionName identifies one row of lifecycleTable.
type transitionName string

const (
	trSend         transitionName = "send"
	trReceived     transitionName = "received"
	trFileFail     transitionName = "file_fail"
	trDeliver      transitionName = "deliver"
	trRequeue      transitionName = "requeue"
	trClaim        transitionName = "claim"
	trPark         transitionName = "park"
	trResult       transitionName = "result"
	trLose         transitionName = "lose"
	trRejectGate   transitionName = "reject_gate"
	trApprove      transitionName = "approve"
	trDeny         transitionName = "deny"
	trExpireTurn   transitionName = "expire_turn"
	trReply        transitionName = "reply"
	trClose        transitionName = "close"
	trCancel       transitionName = "cancel"
	trExpireThread transitionName = "expire_thread"
)

type transitionDef struct {
	name transitionName
	from []RequestState // empty for creation (send)
	to   []RequestState
}

// lifecycleTable is the single source of truth for thread states and every
// transition between them. Terminal/ended states, open states, valid query
// states, PrunePeerRequests, ClearPeerRequestGrants and every compare-and-set
// from-list read this table.
var lifecycleTable = []transitionDef{
	{trSend, nil, []RequestState{ReqWaiting, ReqReceiving}},
	{trReceived, []RequestState{ReqReceiving}, []RequestState{ReqWaiting}},
	{trFileFail, []RequestState{ReqReceiving}, []RequestState{ReqIdle, ReqClosed}},
	{trDeliver, []RequestState{ReqWaiting, ReqApproved}, []RequestState{ReqDelivered}},
	{trRequeue, []RequestState{ReqDelivered}, []RequestState{ReqWaiting, ReqApproved}},
	{trClaim, []RequestState{ReqWaiting, ReqDelivered, ReqApproved}, []RequestState{ReqRunning}},
	{trPark, []RequestState{ReqRunning}, []RequestState{ReqParked}},
	{trResult, []RequestState{ReqRunning}, []RequestState{ReqIdle, ReqWaiting, ReqClosed}},
	{trLose, []RequestState{ReqRunning}, []RequestState{ReqIdle, ReqWaiting, ReqClosed}},
	{trRejectGate, []RequestState{ReqReceiving, ReqWaiting, ReqDelivered}, []RequestState{ReqIdle, ReqClosed}},
	{trApprove, []RequestState{ReqParked}, []RequestState{ReqApproved}},
	{trDeny, []RequestState{ReqParked}, []RequestState{ReqIdle, ReqWaiting, ReqClosed}},
	{trExpireTurn, []RequestState{ReqReceiving, ReqWaiting, ReqDelivered, ReqParked, ReqApproved}, []RequestState{ReqIdle, ReqClosed}},
	{trReply, []RequestState{ReqReceiving, ReqWaiting, ReqDelivered, ReqRunning, ReqParked, ReqApproved, ReqIdle}, []RequestState{ReqReceiving, ReqWaiting, ReqDelivered, ReqRunning, ReqParked, ReqApproved}},
	{trClose, []RequestState{ReqReceiving, ReqWaiting, ReqDelivered, ReqRunning, ReqParked, ReqApproved, ReqIdle}, []RequestState{ReqClosed}},
	{trCancel, []RequestState{ReqReceiving, ReqWaiting, ReqDelivered, ReqRunning, ReqParked, ReqApproved, ReqIdle}, []RequestState{ReqCancelled}},
	{trExpireThread, []RequestState{ReqReceiving, ReqWaiting, ReqDelivered, ReqRunning, ReqParked, ReqApproved, ReqIdle}, []RequestState{ReqExpired}},
}

var (
	transitionByName map[transitionName]transitionDef
	allStates        []RequestState
	openStates       []RequestState
	endedStates      []RequestState
	validStateSet    map[RequestState]bool
	endedStateSet    map[RequestState]bool
)

func init() {
	transitionByName = make(map[transitionName]transitionDef, len(lifecycleTable))
	validStateSet = make(map[RequestState]bool)
	openSet := make(map[RequestState]bool)
	for _, tr := range lifecycleTable {
		transitionByName[tr.name] = tr
		for _, s := range tr.from {
			if !openSet[s] {
				openSet[s] = true
				openStates = append(openStates, s)
			}
			if !validStateSet[s] {
				validStateSet[s] = true
				allStates = append(allStates, s)
			}
		}
		for _, s := range tr.to {
			if !validStateSet[s] {
				validStateSet[s] = true
				allStates = append(allStates, s)
			}
		}
	}
	endedStateSet = make(map[RequestState]bool)
	for _, s := range allStates {
		if !openSet[s] {
			endedStateSet[s] = true
			endedStates = append(endedStates, s)
		}
	}
}

func fromStates(name transitionName) []RequestState { return transitionByName[name].from }

// AllStates returns every thread state named in the transition table.
func AllStates() []string { return stateStrings(allStates) }

// EndedStates returns every ended (terminal) thread state: states that no
// transition leaves (closed, cancelled, expired).
func EndedStates() []string { return stateStrings(endedStates) }

// OpenStates returns every non-ended thread state: states that at least one
// transition leaves.
func OpenStates() []string { return stateStrings(openStates) }

func stateStrings(ss []RequestState) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = string(s)
	}
	return out
}

// Terminal reports whether s is an ended thread state.
func (s RequestState) Terminal() bool { return endedStateSet[s] }

func (s RequestState) valid() bool { return validStateSet[s] }

func (s RequestState) claimable() bool { return slices.Contains(fromStates(trClaim), s) }

// transitionReport records what actually changed in one transition so
// applyEffects derives after-effects from the outcome rather than the guard.
type transitionReport struct {
	from        RequestState
	to          RequestState
	req         Request
	turnOutcome TurnOutcome
	usageOnly   bool // listener park report added usage to an already-parked thread
}

// applyEffects runs the after-effects of one transition from what changed:
//
//   - left running, entered approved, or entered waiting (new turn): wake
//     waiters, push the host's queue
//   - entered parked: prompt the phone
//   - left parked without a phone decision (closed/cancelled/expired/turn expired):
//     withdraw the prompt with the reason
//   - entered any ended state (closed/cancelled/expired): notify the target's
//     stream to stop a run and clean up its worktree/session
//   - anything else: wake waiters
func (s *Service) applyEffects(ctx context.Context, rep transitionReport) {
	s.changed(rep.req.ID)
	if rep.usageOnly {
		return
	}
	if rep.from == ReqRunning || rep.to == ReqApproved || (rep.to == ReqWaiting && rep.from != ReqWaiting) {
		s.pushQueued(ctx, rep.req.Target)
	}
	if rep.to == ReqParked {
		// The hook's report ends when the listener stops the run, so its
		// context must not cut the prompt short (#3).
		s.prompt(context.WithoutCancel(ctx), rep.req)
	}
	if rep.from == ReqParked {
		switch {
		case rep.to == ReqClosed && rep.turnOutcome == TurnExpired:
			s.withdraw(ctx, rep.req, WithdrawExpired)
		case rep.to == ReqClosed || rep.to == ReqCancelled:
			s.withdraw(ctx, rep.req, WithdrawCancelled)
		case rep.to == ReqExpired || rep.turnOutcome == TurnExpired:
			s.withdraw(ctx, rep.req, WithdrawExpired)
		}
	}
	if rep.from == ReqReceiving && rep.to != ReqReceiving && rep.to != ReqWaiting {
		s.dropFiles(ctx, rep.req)
	}
	if rep.to.Terminal() {
		s.broker.publishCancel(rep.req.Target, rep.req.ID)
	}
}

// ── transition guards and runners ───────────────────────────────────────

// guardRun checks that r exists, targets host, is running, and matches
// attempt and instance.
func guardRun(r Request, ok bool, host string, attempt int64, instance string) error {
	switch {
	case !ok:
		return ErrUnknownRequest
	case r.Target != host:
		return ErrNotPermitted
	case r.State != ReqRunning:
		return ErrNotRunning
	case r.Attempt != attempt || r.Instance != instance:
		return ErrSuperseded
	}
	return nil
}

// transitionClaim runs waiting|delivered|approved -> running. Consumes any
// per-claim authorization (authorized_step_hash, authorized_limit), marks
// undelivered starter messages delivered, and returns new_messages (and full
// history when !c.HasSession). If claimable but busy, requeues delivered turns
// and returns ErrBusy.
func (s *Service) transitionClaim(ctx context.Context, c ClaimSpec) (ClaimOut, error) {
	from := fromStates(trClaim)
	var rep transitionReport
	var out ClaimOut
	var refused error
	err := s.st.tx(ctx, func(q *store.Queries) error {
		rep, out, refused = transitionReport{}, ClaimOut{}, nil
		r, ok, err := getRequest(ctx, q, c.ID)
		switch {
		case err != nil:
			return err
		case !ok:
			refused = ErrUnknownRequest
			return nil
		case r.Target != c.Host:
			refused = ErrNotPermitted
			return nil
		}
		h, ok, err := getHost(ctx, q, c.Host)
		switch {
		case err != nil:
			return err
		case !ok:
			refused = ErrHelloRequired
			return nil
		case h.Instance != c.Instance:
			refused = ErrSuperseded
			return nil
		}
		if !slices.Contains(from, r.State) || r.Attempt != c.Attempt {
			refused = ErrNotClaimable
			return nil
		}
		if r.RequireApproval && !s.broker.supportsRequireApproval(c.Host, c.Instance) {
			refused = ErrNotClaimable
			return nil
		}
		isApprovalResume := r.AuthorizedStepHash != "" || r.AuthorizedLimit
		// Read unseen starter messages before marking them delivered — except
		// on an approval resume, which only resumes the parked step/limit and
		// leaves any post-park reply queued for the next turn.
		var newMsgs []ThreadMessage
		if !isApprovalResume {
			newMsgs, err = listUndeliveredStarterTx(ctx, q, c.ID)
			if err != nil {
				return err
			}
		}
		deadline := c.Now.Add(time.Duration(r.RemainingSeconds())*time.Second + c.Grace)
		won, err := claimRowTx(ctx, q, from, c, deadline)
		if err != nil {
			return err
		}
		if won {
			if !isApprovalResume {
				if _, err := q.MarkStarterMessagesDelivered(ctx, store.MarkStarterMessagesDeliveredParams{
					Now: msp(c.Now), ThreadID: c.ID,
				}); err != nil {
					return err
				}
				for i := range newMsgs {
					newMsgs[i].DeliveredAt = c.Now
				}
			}
			var history []ThreadMessage
			if !c.HasSession {
				if isApprovalResume && r.ParkedSeq > 0 {
					history, err = listThreadMessagesUpToTx(ctx, q, c.ID, r.ParkedSeq)
				} else {
					history, err = listThreadMessagesTx(ctx, q, c.ID)
				}
				if err != nil {
					return err
				}
			}
			updated, _, err := getRequest(ctx, q, c.ID)
			if err != nil {
				return err
			}
			out = ClaimOut{
				Request:          updated,
				ApprovedStepHash: r.AuthorizedStepHash,
				LimitApproved:    r.AuthorizedLimit,
				NewMessages:      newMsgs,
				History:          history,
			}
			if r.AuthorizedStepHash != "" {
				out.ApprovedStepText = r.Step
			}
			// If the prior turn ended with an operator deny and we are now
			// starting a new turn, hand the deny reason and blocked step to the
			// listener so a resumed Claude session knows why the prior run stopped.
			if r.AuthorizedStepHash == "" && !r.AuthorizedLimit && r.LastTurnOutcome == TurnDenied && len(newMsgs) > 0 {
				allMsgs := history
				if len(allMsgs) == 0 {
					if allMsgs, err = listThreadMessagesTx(ctx, q, c.ID); err != nil {
						return err
					}
				}
				out.DeniedStep = r.Step
				out.DeniedReason = "the operator denied the parked step"
				for i := len(allMsgs) - 1; i >= 0; i-- {
					if allMsgs[i].Side == SideTarget && allMsgs[i].TurnOutcome == TurnDenied {
						if comment, ok := strings.CutPrefix(allMsgs[i].Text, "denied\n"); ok && comment != "" {
							out.DeniedReason = comment
						}
						break
					}
				}
			}
			rep = transitionReport{from: r.State, to: ReqRunning, req: updated}
			return nil
		}
		// Claimable at this attempt, so another thread is already running on
		// the host: return delivered turns to the queue so they push again
		// when that run ends.
		refused = ErrBusy
		_, err = requeueRowsTx(ctx, q, fromStates(trRequeue), c.Host, c.Now, c.Now)
		return err
	})
	if err != nil {
		return ClaimOut{}, err
	}
	if refused != nil {
		return ClaimOut{}, refused
	}
	s.applyEffects(ctx, rep)
	return out, nil
}

// transitionPark runs running -> parked, or records usage on an already-parked
// thread when the listener reports cost after the run's hook parked it.
func (s *Service) transitionPark(ctx context.Context, p ParkSpec) (transitionReport, error) {
	from := fromStates(trPark)
	var rep transitionReport
	var refused error
	err := s.publishing(func() (*Message, error) {
		return nil, s.st.tx(ctx, func(q *store.Queries) error {
			rep, refused = transitionReport{}, nil
			r, ok, err := getRequest(ctx, q, p.ID)
			if err != nil {
				return err
			}
			gerr := guardRun(r, ok, p.Host, p.Attempt, p.Instance)
			if errors.Is(gerr, ErrNotRunning) && r.State == ReqParked &&
				r.Attempt == p.Attempt && r.Instance == p.Instance && r.TokenHash == p.TokenHash {
				// The run's hook parked it; this is the listener's report with
				// the run's cost, which the hook could not know.
				if err := addUsageTx(ctx, q, p.ID, p.SpentUSD, p.UsedSeconds); err != nil {
					return err
				}
				updated, _, err := getRequest(ctx, q, p.ID)
				if err != nil {
					return err
				}
				rep = transitionReport{from: ReqParked, to: ReqParked, req: updated, usageOnly: true}
				return nil
			}
			if gerr != nil {
				refused = gerr
				return nil
			}
			if r.TokenHash != p.TokenHash {
				refused = ErrRunToken
				return nil
			}
			fp := p.StepHash
			if p.Kind == ParkLimit {
				fp = limitFingerprint(r.ApprovalCycles + 1)
			}
			parkedSeq, err := q.MaxThreadMessageSeq(ctx, p.ID)
			if err != nil {
				return err
			}
			if parkedSeq < 1 {
				parkedSeq = 1
			}
			won, err := parkRowTx(ctx, q, from, p, fp, parkedSeq)
			if err != nil {
				return err
			}
			if !won {
				return errors.New("peer: park lost its own transaction")
			}
			updated, _, err := getRequest(ctx, q, p.ID)
			if err != nil {
				return err
			}
			rep = transitionReport{from: r.State, to: ReqParked, req: updated}
			return nil
		})
	})
	if err != nil {
		return transitionReport{}, err
	}
	if refused != nil {
		return transitionReport{}, refused
	}
	s.applyEffects(ctx, rep)
	return rep, nil
}

// transitionResult runs running -> idle|waiting|closed for a listener's turn
// result. If the thread is no longer running, the result is discarded and the
// current row is returned.
func (s *Service) transitionResult(ctx context.Context, rs ResultSpec) (Request, bool, error) {
	from := fromStates(trResult)
	var rep transitionReport
	var out Request
	var discarded bool
	var refused error
	var drops []FileFrame
	err := s.publishing(func() (*Message, error) {
		var msg *Message
		err := s.st.tx(ctx, func(q *store.Queries) error {
			rep, out, msg, discarded, refused, drops = transitionReport{}, Request{}, nil, false, nil, nil
			r, ok, err := getRequest(ctx, q, rs.ID)
			if err != nil {
				return err
			}
			gerr := guardRun(r, ok, rs.Host, rs.Attempt, rs.Instance)
			switch {
			case errors.Is(gerr, ErrNotRunning):
				// Ended, idle, parked or re-queued: the result changes nothing.
				out, discarded = r, true
				return nil
			case gerr != nil:
				refused = gerr
				return nil
			}
			if err := addUsageTx(ctx, q, r.ID, rs.SpentUSD, rs.UsedSeconds); err != nil {
				return err
			}
			spec := runTurnEnd(r, rs.Outcome, rs.Reason, rs.Now)
			spec.Summary = rs.Summary
			won, updated, m, err := endTurnRowTx(ctx, q, from, r, spec)
			if err != nil {
				return err
			}
			if !won {
				return errors.New("peer: result finish lost its own transaction")
			}
			if len(rs.Files) > 0 {
				seq, err := q.MaxThreadMessageSeq(ctx, r.ID) // the target message just added
				if err != nil {
					return err
				}
				if drops, err = s.resultFilesTx(ctx, q, updated, seq, rs.Files, rs.Now); err != nil {
					return err
				}
			}
			out, msg = updated, m
			rep = transitionReport{from: r.State, to: updated.State, req: updated, turnOutcome: rs.Outcome}
			return nil
		})
		return msg, err
	})
	if err != nil {
		return Request{}, false, err
	}
	if refused != nil {
		return Request{}, false, refused
	}
	if !discarded {
		s.applyEffects(ctx, rep)
		if len(rs.Files) > 0 {
			for _, fr := range drops {
				s.broker.publishFile(fr)
			}
			s.offerFiles(ctx, out.Target)
		}
	}
	return out, discarded, nil
}

// transitionReply appends a starter message to an open thread. If the thread
// is idle, it transitions idle -> waiting and pushes to the target's queue.
func (s *Service) transitionReply(ctx context.Context, host, id, text, runParent string, now time.Time) (Request, ThreadMessage, error) {
	from := fromStates(trReply)
	var rep transitionReport
	var out Request
	var tm ThreadMessage
	var refused error
	err := s.st.tx(ctx, func(q *store.Queries) error {
		rep, out, tm, refused = transitionReport{}, Request{}, ThreadMessage{}, nil
		r, ok, err := getRequest(ctx, q, id)
		switch {
		case err != nil:
			return err
		case !ok:
			refused = ErrUnknownRequest
			return nil
		case r.ParentID != "":
			if runParent == "" || runParent != r.ParentID {
				refused = ErrNotPermitted
				return nil
			}
		case runParent != "" || r.Sender != host:
			refused = ErrNotPermitted
			return nil
		case !slices.Contains(from, r.State):
			refused = ErrAlreadyTerminal
			return nil
		}
		if err := validGrantedReplyText(r, text); err != nil {
			refused = err
			return nil
		}
		maxSeq, err := q.MaxThreadMessageSeq(ctx, id)
		if err != nil {
			return err
		}
		if maxSeq >= maxThreadMessages {
			refused = ErrThreadFull
			return nil
		}
		nextSeq := maxSeq + 1
		tm = ThreadMessage{
			ThreadID: id, Seq: nextSeq, Side: SideStarter, Text: text, CreatedAt: now,
		}
		if err := insertThreadMessageTx(ctx, q, tm); err != nil {
			return err
		}
		if r.State == ReqIdle {
			n, err := q.WakePeerThread(ctx, store.WakePeerThreadParams{
				DeadlineAt: msp(now.Add(QueueTTL)), Now: now.UnixMilli(), ID: id,
			})
			if err != nil {
				return err
			}
			if n != 1 {
				return errors.New("peer: wake thread lost its own transaction")
			}
		} else {
			if err := q.TouchPeerThread(ctx, store.TouchPeerThreadParams{Now: now.UnixMilli(), ID: id}); err != nil {
				return err
			}
		}
		updated, _, err := getRequest(ctx, q, id)
		if err != nil {
			return err
		}
		out = updated
		rep = transitionReport{from: r.State, to: updated.State, req: updated}
		return nil
	})
	if err != nil {
		return Request{}, ThreadMessage{}, err
	}
	if refused != nil {
		return Request{}, ThreadMessage{}, refused
	}
	s.applyEffects(ctx, rep)
	return out, tm, nil
}

// transitionDecide verifies a signed decision against the enrolled approver
// and runs parked -> approved (trApprove) or parked -> idle|waiting|closed
// (trDeny) in one transaction. An exact replay of the row's last applied
// decision returns (r, true, nil) without writing or firing after-effects.
// Deny stops only the current turn and does NOT clear a whole-thread grant.
func (s *Service) transitionDecide(ctx context.Context, d hemma.Decision, now time.Time) (Request, bool, error) {
	var rep transitionReport
	var out Request
	var replayed bool
	var refused error
	err := s.publishing(func() (*Message, error) {
		var msg *Message
		err := s.st.tx(ctx, func(q *store.Queries) error {
			rep, out, msg, replayed, refused = transitionReport{}, Request{}, nil, false, nil
			a, ok, err := getApproverTx(ctx, q)
			switch {
			case err != nil:
				return err
			case !ok:
				refused = RefusedNoApprover
				return nil
			case d.KeyID != a.KeyID:
				refused = RefusedNotEnrolled
				return nil
			case d.Decision != hemma.DecisionApprove && d.Decision != hemma.DecisionDeny:
				refused = RefusedBadDecision
				return nil
			}
			scope := hemma.ScopeStep
			switch d.Scope {
			case "", hemma.ScopeStep:
			case hemma.ScopeThread:
				if d.Decision != hemma.DecisionApprove {
					refused = RefusedBadScope
					return nil
				}
				scope = hemma.ScopeThread
			default:
				refused = RefusedBadScope
				return nil
			}

			readReq := func() (Request, bool, error) {
				if d.Request == "" || len(d.Request) > maxID {
					return Request{}, false, nil
				}
				return getRequest(ctx, q, d.Request)
			}

			var r Request
			var msgs []ThreadMessage
			if scope == hemma.ScopeStep {
				signed := hemma.SignedText(d.Request, d.Round, d.Fingerprint, d.Decision, d.ExpiresAt)
				if hemma.Verify(a.PublicKey, signed, d.Signature) != nil {
					refused = RefusedBadSignature
					return nil
				}
				var found bool
				r, found, err = readReq()
				if err != nil {
					return err
				}
				if !found {
					refused = RefusedUnknown
					return nil
				}
			} else {
				var found bool
				r, found, err = readReq()
				if err != nil {
					return err
				}
				if !found {
					refused = RefusedUnknown
					return nil
				}
				msgs, err = listThreadMessagesUpToTx(ctx, q, r.ID, r.ParkedSeq)
				if err != nil {
					return err
				}
				content := hemma.ThreadContentHash(r.ID, r.Sender, r.Target, toHemmaMsgs(msgs, r.ParkedSeq))
				signed := hemma.SignedTextThread(d.Request, d.Round, d.Fingerprint, content, d.ExpiresAt)
				if hemma.Verify(a.PublicKey, signed, d.Signature) != nil {
					refused = RefusedBadSignature
					return nil
				}
			}

			if r.DecidedRound > 0 && r.DecidedRound == d.Round &&
				r.DecidedFingerprint == d.Fingerprint &&
				r.DecidedScope == scope &&
				r.DecidedDecision == d.Decision {
				out, replayed = r, true
				return nil
			}

			switch {
			case r.State != ReqParked:
				refused = RefusedNotParked
				return nil
			case r.ApprovalCycles != d.Round || r.Fingerprint == "" || r.Fingerprint != d.Fingerprint:
				refused = RefusedStale
				return nil
			case !now.Before(time.Unix(d.ExpiresAt, 0)) || !now.Before(r.DeadlineAt) || (!r.ClosesAt.IsZero() && !now.Before(r.ClosesAt)):
				refused = RefusedExpired
				return nil
			case scope == hemma.ScopeThread && !WholeThreadOffered(r, msgs):
				refused = RefusedScope
				return nil
			}

			if d.Decision == hemma.DecisionDeny {
				var summary string
				if c := hemma.SanitizeDenyComment(d.Comment); c != "" {
					summary = OwnerDenyComment(c)
				}
				won, _, m, err := endTurnRowTx(ctx, q, fromStates(trDeny), r, TurnEndSpec{
					ID: r.ID, Outcome: TurnDenied, Summary: summary, Now: now,
				})
				if err != nil {
					return err
				}
				if !won {
					return errors.New("peer: deny lost its own transaction")
				}
				if err := recordDecisionTx(ctx, q, r.ID, d.Round, d.Fingerprint, scope, d.Decision); err != nil {
					return err
				}
				updated, _, err := getRequest(ctx, q, r.ID)
				if err != nil {
					return err
				}
				out, msg = updated, m
				rep = transitionReport{from: r.State, to: updated.State, req: updated, turnOutcome: TurnDenied}
				return nil
			}

			var addUSD float64
			var addSeconds int64
			if r.ParkKind == ParkLimit {
				addUSD, addSeconds = AllowanceUSD, AllowanceSeconds
			}
			won, err := approveRowTx(ctx, q, fromStates(trApprove), r.ID, r.ApprovalCycles, r.Fingerprint, now.Add(QueueTTL), now, addUSD, addSeconds)
			if err != nil {
				return err
			}
			if !won {
				return errors.New("peer: approve lost its own transaction")
			}
			if scope == hemma.ScopeThread {
				if won, err = grantRowTx(ctx, q, r.ID, r.ApprovalCycles); err != nil {
					return err
				}
				if !won {
					return errors.New("peer: grant lost its own transaction")
				}
			}
			if err := recordDecisionTx(ctx, q, r.ID, d.Round, d.Fingerprint, scope, d.Decision); err != nil {
				return err
			}
			updated, _, err := getRequest(ctx, q, r.ID)
			if err != nil {
				return err
			}
			out = updated
			rep = transitionReport{from: r.State, to: ReqApproved, req: updated}
			return nil
		})
		return msg, err
	})
	if err != nil {
		return Request{}, false, err
	}
	if refused != nil {
		return Request{}, false, refused
	}
	if replayed {
		return out, true, nil
	}
	s.applyEffects(ctx, rep)
	return out, false, nil
}

// transitionClose runs open -> closed|cancelled in one transaction. host is
// required for starter-initiated close/cancel and empty for owner-initiated
// cancel on the page. Repeating the same ended state is idempotent; another
// ended state returns ErrAlreadyTerminal.
func (s *Service) transitionClose(ctx context.Context, tr transitionName, host, id string, to RequestState, closedReason string, now time.Time) (Request, RequestState, bool, error) {
	from := fromStates(tr)
	var rep transitionReport
	var out Request
	var changed bool
	var refused error
	err := s.st.tx(ctx, func(q *store.Queries) error {
		rep, out, changed, refused = transitionReport{}, Request{}, false, nil
		r, ok, err := getRequest(ctx, q, id)
		switch {
		case err != nil:
			return err
		case !ok:
			refused = ErrUnknownRequest
			return nil
		case host != "" && r.Sender != host:
			refused = ErrNotPermitted
			return nil
		case r.State == to:
			out = r
			return nil
		case !slices.Contains(from, r.State):
			refused = ErrAlreadyTerminal
			return nil
		}
		won, updated, err := closeRowTx(ctx, q, from, id, to, closedReason, nil, now)
		if err != nil {
			return err
		}
		if !won {
			return errors.New("peer: close lost its own transaction")
		}
		out, changed = updated, true
		rep = transitionReport{from: r.State, to: to, req: updated}
		return nil
	})
	if err != nil {
		return Request{}, "", false, err
	}
	if refused != nil {
		return Request{}, "", false, refused
	}
	if changed {
		s.applyEffects(ctx, rep)
	}
	return out, rep.from, changed, nil
}

// transitionExpireThread runs open -> expired when a thread reaches its 7-day
// closes_at deadline.
func (s *Service) transitionExpireThread(ctx context.Context, id string, now time.Time) (bool, error) {
	from := fromStates(trExpireThread)
	var rep transitionReport
	var won bool
	err := s.st.tx(ctx, func(q *store.Queries) error {
		rep, won = transitionReport{}, false
		r, ok, err := getRequest(ctx, q, id)
		if err != nil || !ok {
			return err
		}
		if !slices.Contains(from, r.State) {
			return nil
		}
		if r.ClosesAt.IsZero() || r.ClosesAt.After(now) {
			return nil
		}
		ok, updated, err := closeRowTx(ctx, q, from, id, ReqExpired, "expired", &now, now)
		if err != nil || !ok {
			return err
		}
		won = true
		rep = transitionReport{from: r.State, to: ReqExpired, req: updated}
		return nil
	})
	if err != nil || !won {
		return false, err
	}
	s.applyEffects(ctx, rep)
	return true, nil
}

// transitionEndTurn runs a hub-initiated turn end (trLose, trExpireTurn,
// trRejectGate) in one transaction: read, guard against from-states and spec
// guards, append the target message, move to idle/waiting/closed, and fire
// after-effects from what changed.
func (s *Service) transitionEndTurn(ctx context.Context, tr transitionName, spec TurnEndSpec) (bool, error) {
	from := fromStates(tr)
	var rep transitionReport
	var won bool
	err := s.publishing(func() (*Message, error) {
		var msg *Message
		err := s.st.tx(ctx, func(q *store.Queries) error {
			rep, msg, won = transitionReport{}, nil, false
			r, ok, err := getRequest(ctx, q, spec.ID)
			if err != nil || !ok {
				return err
			}
			if !slices.Contains(from, r.State) {
				return nil
			}
			if spec.Attempt != nil && r.Attempt != *spec.Attempt {
				return nil
			}
			if spec.Instance != nil && r.Instance != *spec.Instance {
				return nil
			}
			if spec.DueBy != nil && (r.DeadlineAt.IsZero() || r.DeadlineAt.After(*spec.DueBy)) {
				return nil
			}
			if spec.ClaimedBefore != nil && (r.ClaimedAt.IsZero() || r.ClaimedAt.UnixMilli() >= spec.ClaimedBefore.UnixMilli()) {
				return nil
			}
			ok, updated, m, err := endTurnRowTx(ctx, q, from, r, spec)
			if err != nil || !ok {
				return err
			}
			won, msg = true, m
			rep = transitionReport{from: r.State, to: updated.State, req: updated, turnOutcome: spec.Outcome}
			return nil
		})
		return msg, err
	})
	if err != nil || !won {
		return false, err
	}
	s.applyEffects(ctx, rep)
	return true, nil
}
