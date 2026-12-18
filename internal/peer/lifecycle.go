package peer

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
	"github.com/ogglord/homelab-peer/internal/store"
)

// transitionName identifies one row of lifecycleTable.
type transitionName string

const (
	trSend       transitionName = "send"
	trDeliver    transitionName = "deliver"
	trRequeue    transitionName = "requeue"
	trClaim      transitionName = "claim"
	trPark       transitionName = "park"
	trResult     transitionName = "result"
	trLose       transitionName = "lose"
	trRejectGate transitionName = "reject_gate"
	trApprove    transitionName = "approve"
	trDeny       transitionName = "deny"
	trCancel     transitionName = "cancel"
	trExpire     transitionName = "expire"
)

type transitionDef struct {
	name transitionName
	from []RequestState // empty for creation (send)
	to   []RequestState
}

// lifecycleTable is the single source of truth for request states and every
// transition between them. Terminal/ended states, open states, valid query
// states, PrunePeerRequests, ClearPeerRequestGrants and every compare-and-set
// from-list read this table.
var lifecycleTable = []transitionDef{
	{trSend, nil, []RequestState{ReqWaiting}},
	{trDeliver, []RequestState{ReqWaiting, ReqApproved}, []RequestState{ReqDelivered}},
	{trRequeue, []RequestState{ReqDelivered}, []RequestState{ReqWaiting, ReqApproved}},
	{trClaim, []RequestState{ReqWaiting, ReqDelivered, ReqApproved}, []RequestState{ReqRunning}},
	{trPark, []RequestState{ReqRunning}, []RequestState{ReqParked}},
	{trResult, []RequestState{ReqRunning}, []RequestState{ReqDone, ReqFailed}},
	{trLose, []RequestState{ReqRunning}, []RequestState{ReqFailed}},
	{trRejectGate, []RequestState{ReqWaiting, ReqDelivered}, []RequestState{ReqFailed}},
	{trApprove, []RequestState{ReqParked}, []RequestState{ReqApproved}},
	{trDeny, []RequestState{ReqParked}, []RequestState{ReqDenied}},
	{trCancel, []RequestState{ReqWaiting, ReqDelivered, ReqRunning, ReqParked, ReqApproved}, []RequestState{ReqCancelled}},
	{trExpire, []RequestState{ReqWaiting, ReqDelivered, ReqParked, ReqApproved}, []RequestState{ReqExpired}},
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

// AllStates returns every request state named in the transition table.
func AllStates() []string { return stateStrings(allStates) }

// EndedStates returns every ended (terminal) request state: states that no
// transition leaves.
func EndedStates() []string { return stateStrings(endedStates) }

// OpenStates returns every non-ended request state: states that at least one
// transition leaves.
func OpenStates() []string { return stateStrings(openStates) }

func stateStrings(ss []RequestState) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = string(s)
	}
	return out
}

// Terminal reports whether s is an ended state.
func (s RequestState) Terminal() bool { return endedStateSet[s] }

func (s RequestState) valid() bool { return validStateSet[s] }

func (s RequestState) claimable() bool { return slices.Contains(fromStates(trClaim), s) }

// transitionReport records what actually changed in one transition so
// applyEffects derives after-effects from the outcome rather than the guard.
type transitionReport struct {
	from      RequestState
	to        RequestState
	req       Request
	usageOnly bool // listener park report added usage to an already-parked request
}

// applyEffects runs the after-effects of one transition from what changed:
//
//   - left running: wake waiters, push the host's queue
//   - entered approved: wake waiters, push the host's queue
//   - entered parked: prompt the phone
//   - left parked without a decision: withdraw the prompt with the reason
//   - entered cancelled: notify the target's stream to drop or stop it
//   - anything else: wake waiters
func (s *Service) applyEffects(ctx context.Context, rep transitionReport) {
	s.changed(rep.req.ID)
	if rep.usageOnly {
		return
	}
	if rep.from == ReqRunning || rep.to == ReqApproved {
		s.pushQueued(ctx, rep.req.Target)
	}
	if rep.to == ReqParked {
		// The hook's report ends when the listener stops the run, so its
		// context must not cut the prompt short (#3).
		s.prompt(context.WithoutCancel(ctx), rep.req)
	}
	if rep.from == ReqParked {
		switch rep.to {
		case ReqCancelled:
			s.withdraw(ctx, rep.req, WithdrawCancelled)
		case ReqExpired:
			s.withdraw(ctx, rep.req, WithdrawExpired)
		}
	}
	if rep.to == ReqCancelled {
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

// transitionClaim runs waiting|delivered|approved -> running. If the request
// is claimable but the host already has a running request, delivered requests
// for that host are requeued and ErrBusy is returned.
func (s *Service) transitionClaim(ctx context.Context, c ClaimSpec) (transitionReport, error) {
	from := fromStates(trClaim)
	var rep transitionReport
	var refused error
	err := s.st.tx(ctx, func(q *store.Queries) error {
		rep, refused = transitionReport{}, nil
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
		deadline := c.Now.Add(time.Duration(r.RemainingSeconds())*time.Second + c.Grace)
		won, err := claimRowTx(ctx, q, from, c, deadline)
		if err != nil {
			return err
		}
		if won {
			updated, _, err := getRequest(ctx, q, c.ID)
			if err != nil {
				return err
			}
			rep = transitionReport{from: r.State, to: ReqRunning, req: updated}
			return nil
		}
		// Claimable at this attempt, so another request is already running on
		// the host: return delivered requests to the queue so they push again
		// when that run ends.
		refused = ErrBusy
		_, err = requeueRowsTx(ctx, q, fromStates(trRequeue), c.Host, c.Now, c.Now)
		return err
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

// transitionPark runs running -> parked, or records usage on an already-parked
// request when the listener reports cost after the run's hook parked it.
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
			won, err := parkRowTx(ctx, q, from, p, fp)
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

// transitionResult runs running -> done|failed for a listener's result. If the
// request is no longer running, the result is discarded and the current row is
// returned.
func (s *Service) transitionResult(ctx context.Context, rs ResultSpec) (Request, bool, error) {
	from := fromStates(trResult)
	var rep transitionReport
	var out Request
	var discarded bool
	var refused error
	err := s.publishing(func() (*Message, error) {
		var msg *Message
		err := s.st.tx(ctx, func(q *store.Queries) error {
			rep, out, msg, discarded, refused = transitionReport{}, Request{}, nil, false, nil
			r, ok, err := getRequest(ctx, q, rs.ID)
			if err != nil {
				return err
			}
			gerr := guardRun(r, ok, rs.Host, rs.Attempt, rs.Instance)
			switch {
			case errors.Is(gerr, ErrNotRunning):
				// Ended, parked or re-queued: the result changes nothing.
				out, discarded = r, true
				return nil
			case gerr != nil:
				refused = gerr
				return nil
			}
			if err := addUsageTx(ctx, q, r.ID, rs.SpentUSD, rs.UsedSeconds); err != nil {
				return err
			}
			spec := runFinish(r, rs.State, rs.Reason, rs.Now)
			spec.Summary = rs.Summary
			won, updated, m, err := finishRowTx(ctx, q, from, spec)
			if err != nil {
				return err
			}
			if !won {
				return errors.New("peer: result finish lost its own transaction")
			}
			out, msg = updated, m
			rep = transitionReport{from: r.State, to: rs.State, req: updated}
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
	}
	return out, discarded, nil
}

// transitionDecide verifies a signed decision against the enrolled approver
// and runs parked -> approved (trApprove) or parked -> denied (trDeny) in one
// transaction. An exact replay of the row's last applied decision returns
// (r, true, nil) without writing or firing after-effects.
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
			case hemma.ScopeRequest:
				if d.Decision != hemma.DecisionApprove {
					refused = RefusedBadScope
					return nil
				}
				scope = hemma.ScopeRequest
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
				content := hemma.RequestContentHash(r.ID, r.Sender, r.Target, r.Text)
				signed := hemma.SignedTextRequest(d.Request, d.Round, d.Fingerprint, content, d.ExpiresAt)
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
			case !now.Before(time.Unix(d.ExpiresAt, 0)) || !now.Before(r.DeadlineAt):
				refused = RefusedExpired
				return nil
			case scope == hemma.ScopeRequest && !WholeRequestOffered(r):
				refused = RefusedScope
				return nil
			}

			if d.Decision == hemma.DecisionDeny {
				won, _, m, err := finishRowTx(ctx, q, fromStates(trDeny), FinishSpec{
					ID: r.ID, To: ReqDenied, Now: now,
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
				rep = transitionReport{from: r.State, to: ReqDenied, req: updated}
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
			if scope == hemma.ScopeRequest {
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

// transitionCancel runs open -> cancelled in one transaction. Cancelling an
// already-cancelled request is idempotent; cancelling a request in another
// ended state returns ErrAlreadyTerminal.
func (s *Service) transitionCancel(ctx context.Context, host, id string, now time.Time) (Request, RequestState, bool, error) {
	from := fromStates(trCancel)
	var rep transitionReport
	var out Request
	var changed bool
	var refused error
	err := s.publishing(func() (*Message, error) {
		var msg *Message
		err := s.st.tx(ctx, func(q *store.Queries) error {
			rep, out, msg, changed, refused = transitionReport{}, Request{}, nil, false, nil
			r, ok, err := getRequest(ctx, q, id)
			switch {
			case err != nil:
				return err
			case !ok:
				refused = ErrUnknownRequest
				return nil
			case r.Sender != host:
				refused = ErrNotPermitted
				return nil
			case r.State == ReqCancelled:
				out = r
				return nil
			case !slices.Contains(from, r.State):
				refused = ErrAlreadyTerminal
				return nil
			}
			won, updated, m, err := finishRowTx(ctx, q, from, FinishSpec{
				ID: id, To: ReqCancelled, Now: now,
			})
			if err != nil {
				return err
			}
			if !won {
				return errors.New("peer: cancel lost its own transaction")
			}
			out, msg, changed = updated, m, true
			rep = transitionReport{from: r.State, to: ReqCancelled, req: updated}
			return nil
		})
		return msg, err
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

// transitionFinish runs a hub-initiated ended transition (trLose, trExpire,
// trRejectGate) in one transaction: read, guard against the table's
// from-states and spec guards, compare-and-set write with result message, then
// applyEffects from what actually changed.
func (s *Service) transitionFinish(ctx context.Context, tr transitionName, spec FinishSpec) (bool, error) {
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
			ok, updated, m, err := finishRowTx(ctx, q, from, spec)
			if err != nil || !ok {
				return err
			}
			won, msg = true, m
			rep = transitionReport{from: r.State, to: spec.To, req: updated}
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
