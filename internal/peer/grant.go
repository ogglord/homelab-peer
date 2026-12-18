package peer

// Whole-request approvals (docs/whole-request-approval.md). A step park the
// listener's untrusted-sender rule caused may be approved for the whole
// request: the parked call runs once, as for a step approval, and the
// request is granted from then on. The listener hands a granted request's
// runs the grant, and its hook then stops parking every call outside the
// allow list; the classifier, the deny list and the allowance still apply.
// The grant lasts until the request ends and is cleared when the approver
// phone changes.

import (
	"github.com/ogglord/homelab-peer/internal/hemma"
)

// UntrustedSender is the sender whose requests always park on every call
// outside the allow list (peerclient.UntrustedSender; a test keeps the two
// equal). Its requests, and requests explicitly marked RequireApproval, may
// be approved whole.
const UntrustedSender = "homeassistant"

// WholeRequestOffered reports whether parked request r may be approved for
// the whole request: a step park the listener marked grantable, on a
// request from UntrustedSender or marked RequireApproval with no grant yet,
// whose id, sender and host fit one line of the signed text and whose text
// the phone can show whole and hash as the hub does.
func WholeRequestOffered(r Request) bool {
	return r.State == ReqParked && r.ParkKind == ParkStep && r.ParkGrantable && r.GrantedRound == 0 &&
		(r.Sender == UntrustedSender || r.RequireApproval) &&
		hemma.SignedToken(r.ID) && hemma.SignedToken(r.Sender) && hemma.SignedToken(r.Target) &&
		hemma.FitsPromptText(r.Text) && hemma.PlainText(r.Text)
}
