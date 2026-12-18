package peer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ogglord/homelab-peer/internal/peerdata"
	"github.com/ogglord/homelab-peer/internal/store"
)

// dbStore is the SQL and row-mapping layer over store.Store. Domain rules and
// transition guards live in lifecycle.go.
type dbStore struct{ s *store.Store }

func (d dbStore) tx(ctx context.Context, fn func(*store.Queries) error) error {
	return d.s.Tx(ctx, fn)
}

func (d dbStore) Hello(ctx context.Context, host, instance string, startedAt, now time.Time) (bool, error) {
	n, err := d.s.Queries().PeerHello(ctx, store.PeerHelloParams{
		Name: host, Instance: instance, InstanceStartedAt: startedAt.UnixMilli(), LastSeenAt: now.UnixMilli(),
	})
	return n > 0, err
}

// PinRole checks c against its host name's pinned role, and pins the name
// the first time (a trusted caller raises a limited name): a limited caller
// for a name pinned trusted is ErrRoleMismatch.
func (d dbStore) PinRole(ctx context.Context, c Caller) error {
	pinned, err := d.s.Queries().GetPeerRole(ctx, c.Host)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	switch {
	case pinned == peerdata.RoleTrusted && c.Role == peerdata.RoleLimited:
		return ErrRoleMismatch
	case pinned == c.Role || pinned == peerdata.RoleTrusted:
		return nil
	}
	return d.s.Queries().PinPeerRole(ctx, store.PinPeerRoleParams{Host: c.Host, Role: c.Role})
}

func (d dbStore) Host(ctx context.Context, name string) (Host, bool, error) {
	return getHost(ctx, d.s.Queries(), name)
}

func getHost(ctx context.Context, q *store.Queries, name string) (Host, bool, error) {
	h, err := q.GetPeerHost(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return Host{}, false, nil
	}
	if err != nil {
		return Host{}, false, err
	}
	return hostFrom(h), true, nil
}

func (d dbStore) Hosts(ctx context.Context) ([]Host, error) {
	rows, err := d.s.Queries().ListPeerHosts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Host, 0, len(rows))
	for _, h := range rows {
		out = append(out, hostFrom(h))
	}
	return out, nil
}

func (d dbStore) Ack(ctx context.Context, host string, seq int64) error {
	return d.s.Tx(ctx, func(q *store.Queries) error {
		if err := q.AdvancePeerAckedSeq(ctx, store.AdvancePeerAckedSeqParams{Seq: seq, Name: host}); err != nil {
			return err
		}
		return q.MarkPeerMessagesDelivered(ctx, store.MarkPeerMessagesDeliveredParams{Target: host, Seq: seq})
	})
}

func (d dbStore) AcceptStatus(ctx context.Context, m Message) (int64, *Outcome, error) {
	var seq int64
	var prev *Outcome
	err := d.s.Tx(ctx, func(q *store.Queries) error {
		o, err := q.GetPeerMessageOutcome(ctx, store.GetPeerMessageOutcomeParams{Sender: m.Sender, ID: m.ID})
		if err == nil {
			p := outcomeFrom(o)
			prev = &p
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		seq, err = q.InsertPeerMessage(ctx, store.InsertPeerMessageParams{
			ID: m.ID, Kind: string(m.Kind), RequestID: optional(m.RequestID), Sender: m.Sender, Target: m.Target,
			Phase: optional(string(m.Phase)), Body: optional(m.Body), CreatedAt: m.CreatedAt.UnixMilli(),
		})
		if err != nil {
			return err
		}
		return q.InsertPeerMessageOutcome(ctx, store.InsertPeerMessageOutcomeParams{
			Sender: m.Sender, ID: m.ID, Kind: string(m.Kind), Target: m.Target, RequestID: optional(m.RequestID),
			Outcome: string(OutcomeStored), CreatedAt: m.CreatedAt.UnixMilli(),
		})
	})
	return seq, prev, err
}

func (d dbStore) Message(ctx context.Context, sender, id string) (Message, bool, error) {
	m, err := d.s.Queries().GetPeerMessage(ctx, store.GetPeerMessageParams{Sender: sender, ID: id})
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	return messageFrom(m), true, nil
}

func (d dbStore) Replay(ctx context.Context, target string, after int64, limit int) ([]Message, error) {
	rows, err := d.s.Queries().ReplayPeerMessages(ctx, store.ReplayPeerMessagesParams{Target: target, After: after, Limit: int64(limit)})
	return messagesFrom(rows), err
}

func (d dbStore) Inbox(ctx context.Context, target string, limit int) ([]Message, error) {
	rows, err := d.s.Queries().ListPeerInbox(ctx, store.ListPeerInboxParams{Target: target, Limit: int64(limit)})
	return messagesFrom(rows), err
}

func (d dbStore) MarkRead(ctx context.Context, seq int64) error {
	return d.s.Queries().MarkPeerMessageRead(ctx, seq)
}

func (d dbStore) MarkRequestResultRead(ctx context.Context, requestID, target string) error {
	return d.s.Queries().MarkPeerRequestResultRead(ctx, store.MarkPeerRequestResultReadParams{
		RequestID: &requestID, Target: target,
	})
}

func (d dbStore) RequestMessages(ctx context.Context, requestID string) ([]Message, error) {
	rows, err := d.s.Queries().ListPeerMessagesForRequest(ctx, &requestID)
	return messagesFrom(rows), err
}

func (d dbStore) RequestMessagesAfter(ctx context.Context, requestID string, after int64) ([]Message, error) {
	rows, err := d.s.Queries().ListPeerMessagesForRequestAfter(ctx, store.ListPeerMessagesForRequestAfterParams{
		RequestID: &requestID, After: after,
	})
	return messagesFrom(rows), err
}

// ── threads & messages ──────────────────────────────────────────────────

func (d dbStore) CreateRequest(ctx context.Context, r Request, files []peerdata.File) (*Outcome, *Request, error) {
	var prev *Outcome
	var existing *Request
	err := d.s.Tx(ctx, func(q *store.Queries) error {
		prev, existing = nil, nil
		o, err := q.GetPeerMessageOutcome(ctx, store.GetPeerMessageOutcomeParams{Sender: r.Sender, ID: r.ID})
		if err == nil {
			p := outcomeFrom(o)
			prev = &p
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		row, err := q.GetPeerRequest(ctx, r.ID)
		if err == nil {
			e := requestFrom(row)
			existing = &e
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := r.CreatedAt.UnixMilli()
		if err := q.InsertPeerRequest(ctx, store.InsertPeerRequestParams{
			ID: r.ID, Sender: r.Sender, Target: r.Target, Text: r.Text, Repo: optional(r.Repo),
			State: string(r.State), DeadlineAt: msp(r.DeadlineAt), ClosesAt: msp(r.ClosesAt),
			ParentID: optional(r.ParentID), RequireApproval: r.RequireApproval, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := insertThreadMessageTx(ctx, q, ThreadMessage{
			ThreadID: r.ID, Seq: 1, Side: SideStarter, Text: r.Text, CreatedAt: r.CreatedAt,
		}); err != nil {
			return err
		}
		for _, f := range files {
			if err := q.InsertPeerFile(ctx, store.InsertPeerFileParams{
				ThreadID: r.ID, Seq: 1, Name: f.Name, Size: f.Size, Sha256: f.SHA256,
				FromHost: r.Sender, ToHost: r.Target, State: string(FilePending), CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		return q.InsertPeerMessageOutcome(ctx, store.InsertPeerMessageOutcomeParams{
			Sender: r.Sender, ID: r.ID, Kind: string(KindRequest), Target: r.Target, RequestID: &r.ID,
			Outcome: string(OutcomeStored), CreatedAt: now,
		})
	})
	return prev, existing, err
}

func insertThreadMessageTx(ctx context.Context, q *store.Queries, m ThreadMessage) error {
	return q.InsertThreadMessage(ctx, store.InsertThreadMessageParams{
		ThreadID:    m.ThreadID,
		Seq:         m.Seq,
		Side:        string(m.Side),
		Text:        m.Text,
		TurnOutcome: optional(string(m.TurnOutcome)),
		TurnReason:  optional(string(m.TurnReason)),
		CreatedAt:   m.CreatedAt.UnixMilli(),
		DeliveredAt: msp(m.DeliveredAt),
		ReadAt:      msp(m.ReadAt),
	})
}

func (d dbStore) ThreadMessages(ctx context.Context, threadID string) ([]ThreadMessage, error) {
	return listThreadMessagesTx(ctx, d.s.Queries(), threadID)
}

func (d dbStore) ThreadMessagesUpTo(ctx context.Context, threadID string, maxSeq int64) ([]ThreadMessage, error) {
	return listThreadMessagesUpToTx(ctx, d.s.Queries(), threadID, maxSeq)
}

func listThreadMessagesTx(ctx context.Context, q *store.Queries, threadID string) ([]ThreadMessage, error) {
	rows, err := q.ListThreadMessages(ctx, threadID)
	if err != nil {
		return nil, err
	}
	return attachFilesTx(ctx, q, threadID, threadMessagesFrom(rows))
}

func listThreadMessagesUpToTx(ctx context.Context, q *store.Queries, threadID string, maxSeq int64) ([]ThreadMessage, error) {
	if maxSeq <= 0 {
		return listThreadMessagesTx(ctx, q, threadID)
	}
	rows, err := q.ListThreadMessagesUpTo(ctx, store.ListThreadMessagesUpToParams{
		ThreadID: threadID, MaxSeq: maxSeq,
	})
	if err != nil {
		return nil, err
	}
	return attachFilesTx(ctx, q, threadID, threadMessagesFrom(rows))
}

func listUndeliveredStarterTx(ctx context.Context, q *store.Queries, threadID string) ([]ThreadMessage, error) {
	rows, err := q.ListUndeliveredStarterMessages(ctx, threadID)
	if err != nil {
		return nil, err
	}
	return attachFilesTx(ctx, q, threadID, threadMessagesFrom(rows))
}

func (d dbStore) MarkStarterRead(ctx context.Context, threadID string, now time.Time) (int64, error) {
	return d.s.Queries().MarkStarterMessagesRead(ctx, store.MarkStarterMessagesReadParams{
		Now: msp(now), ThreadID: threadID,
	})
}

func (d dbStore) MarkTargetRead(ctx context.Context, threadID string, now time.Time) (int64, error) {
	return d.s.Queries().MarkTargetMessagesRead(ctx, store.MarkTargetMessagesReadParams{
		Now: msp(now), ThreadID: threadID,
	})
}

func (d dbStore) CountThreadMessages(ctx context.Context, ids []string) (map[string]int, error) {
	b, _ := json.Marshal(ids)
	rows, err := d.s.Queries().CountThreadMessagesByIDs(ctx, string(b))
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.ThreadID] = int(r.Cnt)
	}
	return out, nil
}

func (d dbStore) Request(ctx context.Context, id string) (Request, bool, error) {
	return getRequest(ctx, d.s.Queries(), id)
}

func getRequest(ctx context.Context, q *store.Queries, id string) (Request, bool, error) {
	row, err := q.GetPeerRequest(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Request{}, false, nil
	}
	if err != nil {
		return Request{}, false, err
	}
	return requestFrom(row), true, nil
}

func (d dbStore) RequestByToken(ctx context.Context, tokenHash string) (Request, bool, error) {
	row, err := d.s.Queries().GetPeerRequestByToken(ctx, &tokenHash)
	if errors.Is(err, sql.ErrNoRows) {
		return Request{}, false, nil
	}
	if err != nil {
		return Request{}, false, err
	}
	return requestFrom(row), true, nil
}

func (d dbStore) PushableRequests(ctx context.Context, target string, states []RequestState) ([]Request, error) {
	rows, err := d.s.Queries().ListPushablePeerRequests(ctx, store.ListPushablePeerRequestsParams{
		Target: target, FromStates: statesJSON(states),
	})
	return requestsFrom(rows), err
}

func (d dbStore) MarkDelivered(ctx context.Context, id string, attempt int64, from []RequestState, now time.Time) (bool, error) {
	n, err := d.s.Queries().MarkPeerRequestDelivered(ctx, store.MarkPeerRequestDeliveredParams{
		Now: msp(now), ID: id, Attempt: attempt, FromStates: statesJSON(from),
	})
	return n > 0, err
}

func (d dbStore) Requeue(ctx context.Context, target string, from []RequestState, deliveredBefore, now time.Time) ([]string, error) {
	return requeueRowsTx(ctx, d.s.Queries(), from, target, deliveredBefore, now)
}

func requeueRowsTx(ctx context.Context, q *store.Queries, from []RequestState, target string, deliveredBefore, now time.Time) ([]string, error) {
	return q.RequeuePeerRequests(ctx, store.RequeuePeerRequestsParams{
		Now: now.UnixMilli(), FromStates: statesJSON(from), DeliveredBefore: msp(deliveredBefore), Target: optional(target),
	})
}

func claimRowTx(ctx context.Context, q *store.Queries, from []RequestState, c ClaimSpec, deadline time.Time) (bool, error) {
	n, err := q.ClaimPeerRequest(ctx, store.ClaimPeerRequestParams{
		Instance: &c.Instance, TokenHash: &c.TokenHash, Now: msp(c.Now), DeadlineAt: msp(deadline),
		HasSession: c.HasSession, ID: c.ID, Target: c.Host, Attempt: c.Attempt, FromStates: statesJSON(from),
	})
	return n == 1, err
}

func parkRowTx(ctx context.Context, q *store.Queries, from []RequestState, p ParkSpec, fingerprint string, parkedSeq int64) (bool, error) {
	params := store.ParkPeerRequestParams{
		ParkKind: optional(string(p.Kind)), ParkReason: optional(p.Reason), ParkGrantable: p.Grantable,
		ParkedSeq: &parkedSeq,
		SpentUsd:  p.SpentUSD, UsedSeconds: p.UsedSeconds, DeadlineAt: msp(p.DeadlineAt), Now: p.Now.UnixMilli(),
		ID: p.ID, FromStates: statesJSON(from), Attempt: p.Attempt, Instance: &p.Instance, TokenHash: &p.TokenHash,
		Fingerprint: optional(fingerprint),
	}
	if p.Kind == ParkStep {
		params.Tool, params.Step, params.StepHash = &p.Tool, &p.Step, &p.StepHash
	}
	n, err := q.ParkPeerRequest(ctx, params)
	return n == 1, err
}

func addUsageTx(ctx context.Context, q *store.Queries, id string, spentUSD float64, usedSeconds int64) error {
	return q.AddPeerRequestUsage(ctx, store.AddPeerRequestUsageParams{
		SpentUsd: spentUSD, UsedSeconds: usedSeconds, ID: id,
	})
}

func approveRowTx(ctx context.Context, q *store.Queries, from []RequestState, id string, round int64, fingerprint string, deadline, now time.Time, addUSD float64, addSeconds int64) (bool, error) {
	n, err := q.ApprovePeerRequest(ctx, store.ApprovePeerRequestParams{
		DeadlineAt: msp(deadline), Now: now.UnixMilli(), AddUsd: addUSD, AddSeconds: addSeconds,
		ID: id, FromStates: statesJSON(from), Round: round, Fingerprint: &fingerprint,
	})
	return n == 1, err
}

func grantRowTx(ctx context.Context, q *store.Queries, id string, round int64) (bool, error) {
	n, err := q.GrantPeerRequest(ctx, store.GrantPeerRequestParams{ID: id, Round: round})
	return n == 1, err
}

func recordDecisionTx(ctx context.Context, q *store.Queries, id string, round int64, fingerprint, scope, decision string) error {
	return q.RecordPeerRequestDecision(ctx, store.RecordPeerRequestDecisionParams{
		Round:       &round,
		Fingerprint: &fingerprint,
		Scope:       &scope,
		Decision:    &decision,
		ID:          id,
	})
}

// endTurnRowTx ends the current turn of an open thread in the caller's
// transaction: determines the next state (closed for a child thread, waiting
// if undelivered starter messages arrived while working, else idle), appends
// the target message to peer_thread_messages, and writes a result notification
// in peer_messages.
func endTurnRowTx(ctx context.Context, q *store.Queries, from []RequestState, cur Request, spec TurnEndSpec) (bool, Request, *Message, error) {
	if spec.MarkDelivered {
		if _, err := q.MarkStarterMessagesDelivered(ctx, store.MarkStarterMessagesDeliveredParams{
			Now: msp(spec.Now), ThreadID: spec.ID,
		}); err != nil {
			return false, Request{}, nil, err
		}
	}
	toState := ReqIdle
	var nextDeadline *int64
	var closedReason *string
	if cur.ParentID != "" {
		toState = ReqClosed
		cr := "child_done"
		closedReason = &cr
	} else if !spec.MarkDelivered {
		pending, err := listUndeliveredStarterTx(ctx, q, spec.ID)
		if err != nil {
			return false, Request{}, nil, err
		}
		if len(pending) > 0 {
			toState = ReqWaiting
			nextDeadline = msp(spec.Now.Add(QueueTTL))
		}
	}
	outcomeStr := string(spec.Outcome)
	n, err := q.EndPeerTurn(ctx, store.EndPeerTurnParams{
		ToState:       string(toState),
		Reason:        optional(string(spec.Reason)),
		Summary:       optional(spec.Summary),
		TurnOutcome:   &outcomeStr,
		DeadlineAt:    nextDeadline,
		ClosedReason:  closedReason,
		Now:           spec.Now.UnixMilli(),
		ID:            spec.ID,
		FromStates:    statesJSON(from),
		Attempt:       spec.Attempt,
		Instance:      spec.Instance,
		DueBy:         msp(ptrTime(spec.DueBy)),
		ClaimedBefore: msp(ptrTime(spec.ClaimedBefore)),
	})
	if err != nil || n == 0 {
		return false, Request{}, nil, err
	}
	maxSeq, err := q.MaxThreadMessageSeq(ctx, spec.ID)
	if err != nil {
		return false, Request{}, nil, err
	}
	msgSeq := maxSeq + 1
	if err := insertThreadMessageTx(ctx, q, ThreadMessage{
		ThreadID:    spec.ID,
		Seq:         msgSeq,
		Side:        SideTarget,
		Text:        targetMessageText(spec.Outcome, spec.Reason, spec.Summary),
		TurnOutcome: spec.Outcome,
		TurnReason:  spec.Reason,
		CreatedAt:   spec.Now,
		DeliveredAt: spec.Now,
	}); err != nil {
		return false, Request{}, nil, err
	}
	r, _, err := getRequest(ctx, q, spec.ID)
	if err != nil {
		return false, Request{}, nil, err
	}
	m := Message{
		ID: resultMessageID(r.ID, msgSeq), Kind: KindResult, RequestID: r.ID, Sender: r.Target, Target: r.Sender,
		Body: resultBody(spec.Outcome, spec.Reason, spec.Summary), CreatedAt: spec.Now,
	}
	if m.Seq, err = q.InsertPeerMessage(ctx, store.InsertPeerMessageParams{
		ID: m.ID, Kind: string(m.Kind), RequestID: &m.RequestID, Sender: m.Sender, Target: m.Target,
		Body: optional(m.Body), CreatedAt: m.CreatedAt.UnixMilli(),
	}); err != nil {
		return false, Request{}, nil, err
	}
	return true, r, &m, nil
}

// closeRowTx is the only writer of ended thread states (closed, cancelled,
// expired).
func closeRowTx(ctx context.Context, q *store.Queries, from []RequestState, id string, to RequestState, closedReason string, closesBy *time.Time, now time.Time) (bool, Request, error) {
	if !to.Terminal() {
		return false, Request{}, errors.New("peer: close to a non-ended state")
	}
	n, err := q.ClosePeerThread(ctx, store.ClosePeerThreadParams{
		ToState:      string(to),
		ClosedReason: optional(closedReason),
		Now:          now.UnixMilli(),
		ID:           id,
		FromStates:   statesJSON(from),
		ClosesBy:     msp(ptrTime(closesBy)),
	})
	if err != nil || n == 0 {
		return false, Request{}, err
	}
	r, _, err := getRequest(ctx, q, id)
	return true, r, err
}

func (d dbStore) RunningRequests(ctx context.Context, target string) ([]Request, error) {
	rows, err := d.s.Queries().ListPeerRequestsInState(ctx, store.ListPeerRequestsInStateParams{Target: target, State: string(ReqRunning)})
	return requestsFrom(rows), err
}

func (d dbStore) DueRequests(ctx context.Context, now time.Time) ([]Request, error) {
	rows, err := d.s.Queries().ListDuePeerRequests(ctx, msp(now))
	return requestsFrom(rows), err
}

func (d dbStore) ClosingThreads(ctx context.Context, now time.Time) ([]Request, error) {
	rows, err := d.s.Queries().ListClosingPeerThreads(ctx, msp(now))
	return requestsFrom(rows), err
}

func (d dbStore) RunningHosts(ctx context.Context) ([]string, error) {
	return d.s.Queries().ListPeerHostsRunning(ctx)
}

// ── approvals ───────────────────────────────────────────────────────────

func (d dbStore) UnnotifiedParked(ctx context.Context) ([]Request, error) {
	rows, err := d.s.Queries().ListUnnotifiedParkedPeerRequests(ctx)
	return requestsFrom(rows), err
}

func (d dbStore) MarkNotified(ctx context.Context, id string, round int64, promptID string, now time.Time) (bool, error) {
	n, err := d.s.Queries().SetPeerRequestNotified(ctx, store.SetPeerRequestNotifiedParams{
		Now: msp(now), PromptID: optional(promptID), ID: id, Round: round,
	})
	return n > 0, err
}

// metaApprover is the meta key holding the enrolled approver (JSON).
const metaApprover = "peer_approver"

func (d dbStore) Approver(ctx context.Context) (Approver, bool, error) {
	return getApproverTx(ctx, d.s.Queries())
}

func getApproverTx(ctx context.Context, q *store.Queries) (Approver, bool, error) {
	v, err := q.GetMeta(ctx, metaApprover)
	if errors.Is(err, sql.ErrNoRows) {
		return Approver{}, false, nil
	}
	if err != nil {
		return Approver{}, false, err
	}
	var a Approver
	if err := json.Unmarshal([]byte(v), &a); err != nil {
		return Approver{}, false, err
	}
	return a, true, nil
}

func (d dbStore) SetApprover(ctx context.Context, a *Approver, now time.Time) ([]Request, error) {
	var value string
	if a != nil {
		b, err := json.Marshal(a)
		if err != nil {
			return nil, err
		}
		value = string(b)
	}
	var parked []Request
	err := d.s.Tx(ctx, func(q *store.Queries) error {
		var err error
		if a != nil {
			err = q.SetMeta(ctx, store.SetMetaParams{Key: metaApprover, Value: value})
		} else {
			err = q.DeleteMeta(ctx, metaApprover)
		}
		if err != nil {
			return err
		}
		if _, err := q.ClearPeerRequestGrants(ctx, statesJSON(openStates)); err != nil {
			return err
		}
		rows, err := q.ListParkedPeerRequests(ctx)
		if err != nil {
			return err
		}
		parked = requestsFrom(rows)
		for _, r := range parked {
			fp := r.Fingerprint
			if r.ParkKind == ParkLimit { // a limit park's fingerprint names its round
				fp = limitFingerprint(r.ApprovalCycles + 1)
			}
			if _, err := q.ReroundPeerRequest(ctx, store.ReroundPeerRequestParams{
				Fingerprint: optional(fp), Now: now.UnixMilli(), ID: r.ID, Round: r.ApprovalCycles,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return parked, nil
}

func (d dbStore) ListRequests(ctx context.Context, state RequestState, host string, limit int) ([]Request, error) {
	rows, err := d.s.Queries().ListPeerRequests(ctx, store.ListPeerRequestsParams{
		State: optional(string(state)), Host: optional(host), Limit: int64(limit),
	})
	return requestsFrom(rows), err
}

func statesJSON(states []RequestState) string {
	b, _ := json.Marshal(states)
	return string(b)
}

func msp(t time.Time) *int64 {
	if t.IsZero() {
		return nil
	}
	ms := t.UnixMilli()
	return &ms
}

func ptrTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func timeFrom(ms *int64) time.Time {
	if ms == nil {
		return time.Time{}
	}
	return time.UnixMilli(*ms)
}

func requestFrom(r store.PeerRequest) Request {
	return Request{
		ID: r.ID, Sender: r.Sender, Target: r.Target, Text: r.Text, Repo: deref(r.Repo),
		State: RequestState(r.State), Attempt: r.Attempt, Turn: r.Turn,
		Instance: deref(r.Instance), TokenHash: deref(r.RunTokenHash),
		DeliveredAt: timeFrom(r.DeliveredAt), ClaimedAt: timeFrom(r.ClaimedAt),
		DeadlineAt: timeFrom(r.DeadlineAt), ClosesAt: timeFrom(r.ClosesAt),
		ClosedReason:   deref(r.ClosedReason),
		ApprovalCycles: r.ApprovalCycles, Tool: deref(r.Tool), Step: deref(r.Step), StepHash: deref(r.StepHash),
		AuthorizedStepHash: deref(r.AuthorizedStepHash), AuthorizedLimit: r.AuthorizedLimit,
		ParkedSeq: deref64(r.ParkedSeq),
		ParentID:  deref(r.ParentID), NotifiedAt: timeFrom(r.NotifiedAt), PromptID: deref(r.PromptID),
		Reason: FailReason(deref(r.Reason)), Summary: deref(r.Summary),
		LastTurnOutcome: TurnOutcome(deref(r.LastTurnOutcome)),
		CreatedAt:       time.UnixMilli(r.CreatedAt), UpdatedAt: time.UnixMilli(r.UpdatedAt),
		ParkKind: ParkKind(deref(r.ParkKind)), Fingerprint: deref(r.Fingerprint), ParkReason: deref(r.ParkReason),
		SpentUSD: r.SpentUsd, SessionSpentUSD: r.SessionSpentUsd, UsedSeconds: r.UsedSeconds,
		AllowanceUSD: r.AllowanceUsd, AllowanceSeconds: r.AllowanceSeconds,
		ParkGrantable: r.ParkGrantable, GrantedRound: deref64(r.GrantedRound), GrantedScope: deref(r.GrantedScope),
		RequireApproval: r.RequireApproval,
		DecidedRound:    deref64(r.DecidedRound), DecidedFingerprint: deref(r.DecidedFingerprint),
		DecidedScope: deref(r.DecidedScope), DecidedDecision: deref(r.DecidedDecision),
	}
}

func threadMessageFrom(m store.PeerThreadMessage) ThreadMessage {
	return ThreadMessage{
		ThreadID:    m.ThreadID,
		Seq:         m.Seq,
		Side:        ThreadSide(m.Side),
		Text:        m.Text,
		TurnOutcome: TurnOutcome(deref(m.TurnOutcome)),
		TurnReason:  FailReason(deref(m.TurnReason)),
		CreatedAt:   time.UnixMilli(m.CreatedAt),
		DeliveredAt: timeFrom(m.DeliveredAt),
		ReadAt:      timeFrom(m.ReadAt),
	}
}

func threadMessagesFrom(rows []store.PeerThreadMessage) []ThreadMessage {
	out := make([]ThreadMessage, 0, len(rows))
	for _, r := range rows {
		out = append(out, threadMessageFrom(r))
	}
	return out
}

func deref64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func requestsFrom(rows []store.PeerRequest) []Request {
	out := make([]Request, 0, len(rows))
	for _, r := range rows {
		out = append(out, requestFrom(r))
	}
	return out
}

func (d dbStore) RecentMessages(ctx context.Context, limit int) ([]Message, error) {
	rows, err := d.s.Queries().ListRecentPeerMessages(ctx, int64(limit))
	return messagesFrom(rows), err
}

func (d dbStore) RecentOutcomes(ctx context.Context, limit int) ([]Outcome, error) {
	rows, err := d.s.Queries().ListRecentPeerOutcomes(ctx, int64(limit))
	if err != nil {
		return nil, err
	}
	out := make([]Outcome, 0, len(rows))
	for _, o := range rows {
		out = append(out, outcomeFrom(o))
	}
	return out, nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func hostFrom(h store.PeerHost) Host {
	return Host{
		Name: h.Name, Instance: h.Instance, InstanceStartedAt: time.UnixMilli(h.InstanceStartedAt),
		LastSeenAt: time.UnixMilli(h.LastSeenAt), AckedSeq: h.AckedSeq,
	}
}

func messageFrom(m store.PeerMessage) Message {
	return Message{
		Seq: m.Seq, ID: m.ID, Kind: Kind(m.Kind), Sender: m.Sender, Target: m.Target, Phase: Phase(deref(m.Phase)),
		Body: deref(m.Body), RequestID: deref(m.RequestID), CreatedAt: time.UnixMilli(m.CreatedAt),
		Delivered: m.Delivered, Read: m.Read,
	}
}

func messagesFrom(rows []store.PeerMessage) []Message {
	out := make([]Message, 0, len(rows))
	for _, m := range rows {
		out = append(out, messageFrom(m))
	}
	return out
}

func outcomeFrom(o store.PeerMessageOutcome) Outcome {
	return Outcome{
		Sender: o.Sender, ID: o.ID, Kind: Kind(o.Kind), Target: o.Target,
		RequestID: deref(o.RequestID), State: OutcomeState(o.Outcome), CreatedAt: time.UnixMilli(o.CreatedAt),
	}
}
