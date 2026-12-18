package hemma

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixture is testdata/approval-signing.json, copied verbatim from the Hemma
// repo (fixtures/approval-signing.json) with its .txt sibling.
type fixture struct {
	Request   string `json:"request"`
	Round     int64  `json:"round"`
	Step      string `json:"step"`
	Decision  string `json:"decision"`
	Expires   int64  `json:"expires"`
	PublicKey string `json:"public_key"`
	KeyID     string `json:"key_id"`
	Signature string `json:"signature"`
}

func loadFixture(t *testing.T) (fixture, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "approval-signing.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	txt, err := os.ReadFile(filepath.Join("testdata", "approval-signing.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return f, string(txt)
}

func TestFixtureTextMatchesByteForByte(t *testing.T) {
	t.Parallel()
	f, txt := loadFixture(t)
	if got := SignedText(f.Request, f.Round, f.Step, f.Decision, f.Expires); got != txt {
		t.Fatalf("signed text\n%q\nwant\n%q", got, txt)
	}
}

func TestFixtureKeyID(t *testing.T) {
	t.Parallel()
	f, _ := loadFixture(t)
	der, err := DecodeB64URL(f.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if got := KeyID(der); got != f.KeyID {
		t.Fatalf("key id = %s, want %s", got, f.KeyID)
	}
	sum := sha256.Sum256(der)
	if hex.EncodeToString(sum[:]) != f.KeyID {
		t.Fatal("KeyID is not the lowercase hex sha256 of the DER")
	}
}

func TestFixtureSignatureVerifies(t *testing.T) {
	t.Parallel()
	f, txt := loadFixture(t)
	if err := Verify(f.PublicKey, txt, f.Signature); err != nil {
		t.Fatalf("fixture signature: %v", err)
	}
}

func TestVerifyRefuses(t *testing.T) {
	t.Parallel()
	f, txt := loadFixture(t)
	flipped := []byte(txt)
	flipped[len(flipped)-1] ^= 1
	std := strings.NewReplacer("-", "+", "_", "/").Replace(f.PublicKey)
	if std == f.PublicKey {
		t.Fatal("fixture key has no base64url-only characters; the standard-base64 case proves nothing")
	}
	sigStd := strings.NewReplacer("-", "+", "_", "/").Replace(f.Signature)
	cases := map[string]struct{ key, text, sig string }{
		"flipped text byte":     {f.PublicKey, string(flipped), f.Signature},
		"other decision":        {f.PublicKey, SignedText(f.Request, f.Round, f.Step, "deny", f.Expires), f.Signature},
		"padded signature":      {f.PublicKey, txt, f.Signature + "=="},
		"padded key":            {f.PublicKey + "=", txt, f.Signature},
		"standard-base64 key":   {std, txt, f.Signature},
		"standard-base64 sig":   {f.PublicKey, txt, sigStd},
		"empty signature":       {f.PublicKey, txt, ""},
		"signature with spaces": {f.PublicKey, txt, " " + f.Signature},
	}
	if sigStd == f.Signature {
		delete(cases, "standard-base64 sig")
	}
	for name, c := range cases {
		if err := Verify(c.key, c.text, c.sig); err == nil {
			t.Errorf("%s: verified, want refused", name)
		}
	}
}

func TestDecodeB64URLIsStrict(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"QQ==", "QQ=", "a+b", "a/b", "QQ\n", "QR"} {
		if _, err := DecodeB64URL(s); err == nil {
			t.Errorf("%q decoded, want refused", s)
		}
	}
	if b, err := DecodeB64URL("QQ"); err != nil || string(b) != "A" {
		t.Fatalf("QQ = %q, %v", b, err)
	}
}

// fixtureV2 is testdata/approval-signing-v2.json (Hemma's
// fixtures/approval-signing-v2.json): a whole-request approval.
type fixtureV2 struct {
	fixture
	Scope   string `json:"scope"`
	Sender  string `json:"sender"`
	Host    string `json:"host"`
	Text    string `json:"text"`
	Content string `json:"content"`
}

func loadFixtureV2(t *testing.T) (fixtureV2, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "approval-signing-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f fixtureV2
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	txt, err := os.ReadFile(filepath.Join("testdata", "approval-signing-v2.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return f, string(txt)
}

func TestFixtureV2(t *testing.T) {
	t.Parallel()
	f, txt := loadFixtureV2(t)
	if f.Scope != ScopeRequest || f.Decision != DecisionApprove {
		t.Fatalf("fixture scope %q decision %q", f.Scope, f.Decision)
	}
	contentTxt, err := os.ReadFile(filepath.Join("testdata", "approval-content-v1.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.Text, "\n") || !strings.ContainsRune(f.Text, 'å') {
		t.Fatal("the fixture's text should carry a newline and a non-ASCII letter")
	}
	if got := RequestContentText(f.Request, f.Sender, f.Host, f.Text); got != string(contentTxt) {
		t.Fatalf("content text\n%q\nwant\n%q", got, contentTxt)
	}
	if got := RequestContentHash(f.Request, f.Sender, f.Host, f.Text); got != f.Content {
		t.Fatalf("content hash %s, want %s", got, f.Content)
	}
	if got := SignedTextRequest(f.Request, f.Round, f.Step, f.Content, f.Expires); got != txt {
		t.Fatalf("signed text\n%q\nwant\n%q", got, txt)
	}
	if err := CheckPublicKey(f.PublicKey, f.KeyID); err != nil {
		t.Fatalf("CheckPublicKey: %v", err)
	}
	if err := Verify(f.PublicKey, txt, f.Signature); err != nil {
		t.Fatalf("fixture signature: %v", err)
	}
}

func TestCheckPublicKey(t *testing.T) {
	t.Parallel()
	f, _ := loadFixture(t)
	if err := CheckPublicKey(f.PublicKey, f.KeyID); err != nil {
		t.Fatalf("valid key refused: %v", err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384DER, err := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	p384Pub := base64.RawURLEncoding.EncodeToString(p384DER)
	std := strings.NewReplacer("-", "+", "_", "/").Replace(f.PublicKey)
	for name, tc := range map[string]struct{ pub, id string }{
		"empty":           {"", f.KeyID},
		"wrong key id":    {f.PublicKey, strings.Repeat("0", 64)},
		"padded key":      {f.PublicKey + "=", f.KeyID},
		"standard base64": {std, f.KeyID},
		"p384 curve":      {p384Pub, KeyID(p384DER)},
		"not der":         {"YWJj", KeyID([]byte("abc"))},
	} {
		if err := CheckPublicKey(tc.pub, tc.id); err == nil {
			t.Errorf("%s: accepted, want refused", name)
		}
	}
}

// A step signature never verifies as a whole-request one, nor the reverse,
// and a whole-request signature binds the content hash.
func TestV2AndV1SignaturesDoNotCross(t *testing.T) {
	t.Parallel()
	v1, v1txt := loadFixture(t)
	f, _ := loadFixtureV2(t)
	other := strings.Repeat("0", 64)
	cases := map[string]struct{ key, text, sig string }{
		"v2 signature as a v1 approve":   {f.PublicKey, SignedText(f.Request, f.Round, f.Step, DecisionApprove, f.Expires), f.Signature},
		"v2 signature on other content":  {f.PublicKey, SignedTextRequest(f.Request, f.Round, f.Step, other, f.Expires), f.Signature},
		"v2 signature on another round":  {f.PublicKey, SignedTextRequest(f.Request, f.Round+1, f.Step, f.Content, f.Expires), f.Signature},
		"v2 signature on another expiry": {f.PublicKey, SignedTextRequest(f.Request, f.Round, f.Step, f.Content, f.Expires+1), f.Signature},
		"v1 signature as a v2 approve":   {v1.PublicKey, SignedTextRequest(v1.Request, v1.Round, v1.Step, f.Content, v1.Expires), v1.Signature},
	}
	for name, c := range cases {
		if err := Verify(c.key, c.text, c.sig); err == nil {
			t.Errorf("%s: verified, want refused", name)
		}
	}
	if Verify(v1.PublicKey, v1txt, v1.Signature) != nil {
		t.Fatal("the v1 fixture no longer verifies")
	}
}
