package peer

// Whole-thread approvals (docs/threads.md, docs/whole-request-approval.md).
// A step park the listener's untrusted-sender (or --require-approval) rule
// caused may be approved for the whole thread: the parked call runs once, as
// for a step approval, and the thread is granted from then on across later
// turns and later starter messages. The listener hands a granted thread's runs
// the grant, and its hook then stops parking every call outside the allow list;
// the classifier, the deny list and the allowance still apply. The grant lasts
// until the thread is closed, cancelled or expires, or until the approver
// phone changes; a deny stops one run only, not the grant.

import (
	"github.com/ogglord/homelab-peer/internal/hemma"
)

// UntrustedSender is the sender whose threads always park on every call
// outside the allow list (peerclient.UntrustedSender; a test keeps the two
// equal). Its threads, and threads explicitly marked RequireApproval, may be
// approved whole.
const UntrustedSender = "homeassistant"

// toHemmaMsgs converts thread messages (filtered to seq <= maxSeq when
// maxSeq > 0) to the hemma wire representation.
func toHemmaMsgs(msgs []ThreadMessage, maxSeq int64) []hemma.ThreadMsg {
	out := make([]hemma.ThreadMsg, 0, len(msgs))
	for _, m := range msgs {
		if maxSeq > 0 && m.Seq > maxSeq {
			continue
		}
		out = append(out, hemma.ThreadMsg{Seq: m.Seq, Side: string(m.Side), Text: m.Text})
	}
	return out
}

// WholeThreadOffered reports whether parked thread r with messages msgs may be
// approved for the whole thread: a step park the listener marked grantable, on
// a thread from UntrustedSender or marked RequireApproval with no grant yet,
// whose id, sender and host fit one line of the signed text and whose starter
// messages (up to r.ParkedSeq when set) all fit uncut on the phone and are
// PlainText.
func WholeThreadOffered(r Request, msgs []ThreadMessage) bool {
	if r.State != ReqParked || r.ParkKind != ParkStep || !r.ParkGrantable || r.GrantedRound != 0 {
		return false
	}
	if r.Sender != UntrustedSender && !r.RequireApproval {
		return false
	}
	if !hemma.SignedToken(r.ID) || !hemma.SignedToken(r.Sender) || !hemma.SignedToken(r.Target) {
		return false
	}
	return hemma.FitsThreadPrompt(toHemmaMsgs(msgs, r.ParkedSeq))
}
