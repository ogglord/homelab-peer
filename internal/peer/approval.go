package peer

// Approval rounds. A park starts a round: the request is parked with a kind
// (step or limit) and a fingerprint, and the Prompter delivers the approval
// prompt to the operator. The operator's decision is signed by the enrolled
// approver phone and handed to ApplyDecision, which verifies the signature
// against the enrolled key and applies it to the round and fingerprint it
// names in one transaction. Rounds are unbounded.
//
// What a prompt carries is up to the Prompter; the hub hands it the request
// row.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ogglord/homelab-peer/internal/hemma"
)

// ParkKind is what a park waits for.
type ParkKind string

const (
	ParkStep  ParkKind = "step"  // a blocked tool call
	ParkLimit ParkKind = "limit" // the run's cost or time allowance ran out
)

// Allowance: a request starts with these (the column defaults), and each
// approved limit park adds them again.
const (
	AllowanceUSD     = 10.0
	AllowanceSeconds = 7200
	// maxParkReason bounds a park's reason, in runes.
	maxParkReason = 300
)

// limitFingerprint is the fingerprint of a limit park at round.
func limitFingerprint(round int64) string { return sha256Hex("limit:" + strconv.FormatInt(round, 10)) }

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// WithdrawReason says why a parked approval prompt was withdrawn without a
// decision.
type WithdrawReason string

const (
	WithdrawExpired        WithdrawReason = "expired"
	WithdrawCancelled      WithdrawReason = "cancelled"
	WithdrawApproverChange WithdrawReason = "approver_changed"
)

// Prompter delivers approval prompts. The hub calls it outside any
// transaction; a nil Prompter (the default) delivers nothing and parked
// threads wait on the dashboard.
type Prompter interface {
	// SendPrompt delivers the prompt for parked thread r's current round
	// (r.ApprovalCycles, r.Fingerprint) with its thread messages up to
	// r.ParkedSeq and returns the prompt's id. An error leaves the round
	// unprompted; the sweep calls it again every SweepEvery. Delivery must
	// be idempotent per thread, round and fingerprint.
	SendPrompt(ctx context.Context, r Request, msgs []ThreadMessage) (promptID string, err error)
	// Withdraw reports that parked thread r left parked without a decision,
	// with why (expired, cancelled or approver changed). r carries the
	// round's PromptID.
	Withdraw(ctx context.Context, r Request, reason WithdrawReason)
}

// SetPrompter makes parks send approval prompts.
func (s *Service) SetPrompter(p Prompter) { s.prompter = p }

// DecisionRefused is ApplyDecision's refusal: nothing changed. Its value is
// a fixed note for the approval's state report.
type DecisionRefused string

const (
	RefusedNoApprover   DecisionRefused = "no phone is enrolled on the homelab"
	RefusedNotEnrolled  DecisionRefused = "signed by a phone that is not enrolled"
	RefusedBadSignature DecisionRefused = "the signature does not verify"
	RefusedBadDecision  DecisionRefused = "unknown decision"
	RefusedBadScope     DecisionRefused = "unknown scope, or a whole-thread deny"
	RefusedUnknown      DecisionRefused = "unknown request"
	RefusedNotParked    DecisionRefused = "the request is not waiting for a decision"
	RefusedStale        DecisionRefused = "the request is no longer at this round and fingerprint"
	RefusedExpired      DecisionRefused = "the decision or the park has expired"
	RefusedScope        DecisionRefused = "this park cannot be approved for the whole thread"
)

func (r DecisionRefused) Error() string { return "peer: decision refused: " + string(r) }

// ApplyDecision verifies a signed decision against the enrolled approver key
// and applies it to the round and fingerprint it names in one transaction.
// An exact repeat of the request's last applied decision succeeds without
// changing state; otherwise it holds only while the request is parked at
// d.Round with d.Fingerprint, before the decision's and the park's deadline,
// or returns a DecisionRefused and changes nothing.
//
// Approve moves parked to approved: a step park's step hash is the one call
// the next run may make, and a limit park raises the allowance by
// AllowanceUSD and AllowanceSeconds. A whole-thread approval also grants
// the thread. Deny ends the current turn as denied (moving the thread to idle
// unless it is a child thread or a starter reply is already waiting).
func (s *Service) ApplyDecision(ctx context.Context, d hemma.Decision) (Request, error) {
	r, replayed, err := s.transitionDecide(ctx, d, s.now())
	if err != nil {
		return Request{}, err
	}
	if !replayed {
		s.log.Info("peer request decided", "request_id", r.ID, "approve", d.Decision == hemma.DecisionApprove, "scope", r.DecidedScope, "round", d.Round, "kind", r.ParkKind)
	}
	return r, nil
}

// prompt sends parked thread r's prompt and records its delivery.
func (s *Service) prompt(ctx context.Context, r Request) {
	if s.prompter == nil || r.State != ReqParked {
		return
	}
	msgs, err := s.st.ThreadMessagesUpTo(ctx, r.ID, r.ParkedSeq)
	if err != nil {
		s.log.Warn("peer approval prompt: reading thread messages failed", "request_id", r.ID, "error", err)
		return
	}
	id, err := s.prompter.SendPrompt(ctx, r, msgs)
	if err != nil {
		s.log.Warn("peer approval prompt not delivered; the sweep retries", "request_id", r.ID, "round", r.ApprovalCycles, "error", err)
		return
	}
	if _, err := s.st.MarkNotified(ctx, r.ID, r.ApprovalCycles, id, s.now()); err != nil {
		s.log.Warn("peer approval prompt: recording the delivery failed", "request_id", r.ID, "error", err)
	}
}

// withdraw reports that r left parked without a decision.
func (s *Service) withdraw(ctx context.Context, r Request, reason WithdrawReason) {
	if s.prompter != nil {
		s.prompter.Withdraw(ctx, r, reason)
	}
}

// SweepApprovals sends the prompt again for every parked request whose
// current round was never delivered (the process ended between the park
// and its prompt, or delivery failed). It runs every SweepEvery.
func (s *Service) SweepApprovals(ctx context.Context, _ time.Time) error {
	if s.prompter == nil {
		return nil
	}
	parked, err := s.st.UnnotifiedParked(ctx)
	if err != nil {
		return err
	}
	for _, r := range parked {
		s.prompt(ctx, r)
	}
	return nil
}

// Bounded flattens s to one line and cuts it to max runes.
func Bounded(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max-1]) + "…"
}
