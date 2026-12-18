package hemma

// The approval signature (docs/homelab.md in the Hemma repo, "The signed
// text"): the enrolled phone signs a fixed text naming one request round and
// its decision with its P-256 key; the homelab rebuilds that text from the
// decision's own fields and verifies the signature against the key it
// enrolled itself, never against a key a prompt or the hub names.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Decisions a phone signs.
const (
	DecisionApprove = "approve"
	DecisionDeny    = "deny"
)

// Approval verification and key errors.
var (
	// ErrBadSignature is Verify's refusal: the key, the signature or the text
	// does not check out.
	ErrBadSignature = errors.New("hemma: the signature does not verify")
	// ErrInvalidKey is CheckPublicKey's refusal: the public key is not an
	// unpadded base64url SPKI DER of a P-256 key whose SHA-256 hex is keyID.
	ErrInvalidKey = errors.New("hemma: the public key or key id does not check out")
)

// SignedText is the exact text a phone signs for decision ("approve" or
// "deny") on round of request, whose park has fingerprint and whose prompt
// expires at the unix second expires. Lines are joined by \n with none
// after the last.
func SignedText(request string, round int64, fingerprint, decision string, expires int64) string {
	return strings.Join([]string{
		"hemma-approval-v1",
		"request=" + request,
		"round=" + strconv.FormatInt(round, 10),
		"step=" + fingerprint,
		"decision=" + decision,
		"expires=" + strconv.FormatInt(expires, 10),
	}, "\n")
}

// Scopes of an approve decision (docs/whole-request-approval.md in
// homelab-peer): the parked step once, or the whole request.
const (
	ScopeStep    = "step"
	ScopeRequest = "request"
)

// SignedTextRequest is the exact text a phone signs to approve round of
// request for the whole request: the parked step (fingerprint) once, and
// the rest of the request whose content hash (RequestContentHash) is
// content. Its first line differs from SignedText's, so neither signature
// verifies as the other. There is no deny form: a deny is always signed
// with SignedText.
func SignedTextRequest(request string, round int64, fingerprint, content string, expires int64) string {
	return strings.Join([]string{
		"hemma-approval-v2",
		"request=" + request,
		"round=" + strconv.FormatInt(round, 10),
		"step=" + fingerprint,
		"scope=" + ScopeRequest,
		"content=" + content,
		"decision=" + DecisionApprove,
		"expires=" + strconv.FormatInt(expires, 10),
	}, "\n")
}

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

// RequestContentHash is the lowercase hex SHA-256 of RequestContentText.
func RequestContentHash(id, sender, host, text string) string {
	sum := sha256.Sum256([]byte(RequestContentText(id, sender, host, text)))
	return hex.EncodeToString(sum[:])
}

// Bounds shared by approval prompts and the whole-request offer
// (docs/whole-request-approval.md): Hemma counts JavaScript string length
// (UTF-16 units), and blank runs are capped so text cannot be pushed out of
// sight on the phone.
const (
	MaxPromptText = 4000
	MaxBlankRun   = 16
)

// FitsPromptText reports whether s is valid UTF-8 and fits uncut in a Hemma
// prompt (at most MaxPromptText UTF-16 units).
func FitsPromptText(s string) bool {
	return utf8.ValidString(s) && len(utf16.Encode([]rune(s))) <= MaxPromptText
}

// SignedToken reports 1 to 64 printable ASCII characters without spaces:
// what every side passes through unchanged onto one line of signed text.
func SignedToken(s string) bool {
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

// PlainText reports a text the phone shows as it is hashed, so nothing the
// operator approves is out of sight: every character visible, a space, a
// tab or a newline (no control, format, private-use or unassigned
// characters, so no bidi controls, zero-width or tag characters, and no
// other spaces or blank fillers), at most MaxBlankRun blank characters in
// a row, and never two blank lines in a row. Hemma's phone applies the
// same rule (ApprovalText.plainText).
func PlainText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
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

// DecodeB64URL decodes unpadded base64url strictly: only [A-Za-z0-9_-], no
// padding, no whitespace (Go's decoder skips \r and \n on its own), and no
// stray bits.
func DecodeB64URL(s string) ([]byte, error) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return nil, errors.New("hemma: not unpadded base64url")
		}
	}
	return base64.RawURLEncoding.Strict().DecodeString(s)
}

// KeyID is a key's id: the lowercase hex SHA-256 of its SPKI DER bytes.
func KeyID(spkiDER []byte) string {
	sum := sha256.Sum256(spkiDER)
	return hex.EncodeToString(sum[:])
}

func parsePublicKey(publicKey string) (*ecdsa.PublicKey, []byte, error) {
	der, err := DecodeB64URL(publicKey)
	if err != nil || len(der) == 0 {
		return nil, nil, ErrInvalidKey
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, nil, ErrInvalidKey
	}
	k, ok := pub.(*ecdsa.PublicKey)
	if !ok || k.Curve != elliptic.P256() {
		return nil, nil, ErrInvalidKey
	}
	return k, der, nil
}

// CheckPublicKey accepts only an unpadded base64url SPKI DER of an ECDSA
// P-256 public key whose lowercase hex SHA-256 is keyID.
func CheckPublicKey(publicKey, keyID string) error {
	_, der, err := parsePublicKey(publicKey)
	if err != nil {
		return ErrInvalidKey
	}
	if subtle.ConstantTimeCompare([]byte(KeyID(der)), []byte(keyID)) != 1 {
		return ErrInvalidKey
	}
	return nil
}

// Verify checks that signature (ASN.1 DER ECDSA, unpadded base64url) signs
// text with SHA-256 under publicKey (P-256 SPKI DER, unpadded base64url).
func Verify(publicKey, text, signature string) error {
	k, _, err := parsePublicKey(publicKey)
	if err != nil {
		return ErrBadSignature
	}
	sig, err := DecodeB64URL(signature)
	if err != nil || len(sig) == 0 {
		return ErrBadSignature
	}
	sum := sha256.Sum256([]byte(text))
	if !ecdsa.VerifyASN1(k, sum[:], sig) {
		return ErrBadSignature
	}
	return nil
}
