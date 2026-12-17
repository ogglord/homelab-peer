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
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Scope is what an approve decision covers.
type Scope string

const (
	// ScopeStep approves the parked call once (the default, and the only
	// scope of a deny).
	ScopeStep Scope = "step"
	// ScopeRequest approves the parked call once and grants the rest of
	// the request.
	ScopeRequest Scope = "request"
)

// MaxGrantText bounds the text of a request that may be granted, in UTF-16
// units: the phone must show it whole, and Hemma's prompt carries at most
// this much.
const MaxGrantText = 4000

// RequestContentText is the text whose SHA-256 a whole-request approval
// signs: the fields the phone shows, the text last and verbatim. Lines are
// joined by \n with none after the last.
func RequestContentText(id, sender, host, text string) string {
	return strings.Join([]string{
		"hemma-request-v1",
		"request=" + id,
		"sender=" + sender,
		"host=" + host,
		"text=" + text,
	}, "\n")
}

// RequestContentHash is r's content hash: lowercase hex SHA-256 of its
// RequestContentText.
func RequestContentHash(r Request) string {
	sum := sha256.Sum256([]byte(RequestContentText(r.ID, r.Sender, r.Target, r.Text)))
	return hex.EncodeToString(sum[:])
}

// UntrustedSender is the sender whose requests park on every call outside
// the allow list (peerclient.UntrustedSender; a test keeps the two equal).
// Only its requests may be approved whole: a run of another sender's
// request could mark its park grantable, but no listener rule would lift.
const UntrustedSender = "homeassistant"

// WholeRequestOffered reports whether parked request r may be approved for
// the whole request: a step park the listener marked grantable, on a
// request from UntrustedSender with no grant yet, whose id, sender and host fit one line of the
// signed text and whose text the phone can show whole and hash as the hub
// does.
func WholeRequestOffered(r Request) bool {
	return r.State == ReqParked && r.ParkKind == ParkStep && r.ParkGrantable && r.GrantedRound == 0 &&
		r.Sender == UntrustedSender &&
		signedToken(r.ID) && signedToken(r.Sender) && signedToken(r.Target) &&
		utf8.ValidString(r.Text) && len(utf16.Encode([]rune(r.Text))) <= MaxGrantText && PlainText(r.Text)
}

// MaxBlankRun bounds a run of blank characters (spaces, tabs, fillers) in
// a text that may be granted, so a blank run cannot push a paragraph out of
// sight on the phone.
const MaxBlankRun = 16

// PlainText reports a text the phone shows as it is hashed, so nothing the
// operator approves is out of sight: every character visible, a space, a
// tab or a newline (no control, format, private-use or unassigned
// characters, so no bidi controls, zero-width or tag characters, and no
// other spaces or blank fillers), at most MaxBlankRun blank characters in
// a row, and never two blank lines in a row. Hemma's phone applies the
// same rule (ApprovalText.plainText).
func PlainText(s string) bool {
	run, blankLines := 0, 0
	for _, line := range strings.Split(s, "\n") {
		visible := false
		for _, r := range line {
			switch {
			case r == ' ' || r == '\t':
				if run++; run > MaxBlankRun {
					return false
				}
			case unicode.IsGraphic(r) && !unicode.Is(unicode.Zs, r) && !blankFiller(r):
				run, visible = 0, true
			default:
				return false
			}
		}
		run = 0
		if visible {
			blankLines = 0
		} else if blankLines++; blankLines > 1 {
			return false
		}
	}
	return true
}

// blankFiller reports a letter or symbol that renders as blank space.
func blankFiller(r rune) bool {
	switch r {
	case '\u115f', '\u1160', '\u3164', '\uffa0', '\u2800':
		return true
	}
	return false
}

// signedToken reports 1 to 64 printable ASCII characters without spaces:
// what every side passes through unchanged onto one line.
func signedToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
