// Package humanproof verifies a signed human proof (muster #565): a short-lived
// statement, signed by an identity service, that a named person who is signed in
// asked for one verb on one session with exactly one text.
//
// The contract belongs to the issuer, not to this repo: the claims, the order of
// the checks and the refusal codes below are what its published vectors pin, and
// testdata/ holds a copy of them that this package's tests run. A proof is checked
// offline against a key list the operator trusts, so an input never waits on the
// issuer.
//
// # What decides
//
// The proof, never the client. Whether an input is the user's own turn used to be
// read off which client sent it (a grant, or a list the client's own claim was
// matched against); here a signature the service checks itself decides, and it
// decides that one input only: the proof is bound to the session, the verb, the
// machine and the text, and is good once.
//
// # What a refusal means
//
// A proof that fails any check changes nothing about delivery except that the
// input arrives labelled, as every input from a client without a grant does. The
// code is returned for the audit record and is never echoed to the caller, who
// could otherwise use it to probe which check a forged proof passes.
package humanproof

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// The refusal codes, in the order the checks run. They are the issuer's.
const (
	CodeMalformed        = "human-proof-malformed"
	CodeTypeWrong        = "human-proof-type-wrong"
	CodeIssuerUnknown    = "human-proof-issuer-unknown"
	CodeSignatureInvalid = "human-proof-signature-invalid"
	CodeAudienceMismatch = "human-proof-audience-mismatch"
	CodeTargetMismatch   = "human-proof-target-mismatch"
	CodeVerbMismatch     = "human-proof-verb-mismatch"
	CodeBodyMismatch     = "human-proof-body-mismatch"
	CodeLifetimeInvalid  = "human-proof-lifetime-invalid"
	CodeNotYetValid      = "human-proof-not-yet-valid"
	CodeExpired          = "human-proof-expired"
	CodeReplayed         = "human-proof-replayed"
	// CodeCacheFull is this service's own: the replay cache has no room left, so
	// a proof that cannot be remembered is not accepted (never forget an id).
	CodeCacheFull = "human-proof-replay-cache-full"
)

const (
	// Type is the claim every proof carries as `typ`.
	Type = "human-proof"
	// SkewMs is the clock tolerance on either side of a proof's window.
	SkewMs = 5000
	// MaxLifetimeMs is the longest `exp - iat` the contract allows.
	MaxLifetimeMs = 60000
)

// spkiPrefix is the 12 bytes in front of a raw Ed25519 public key in its SPKI
// DER form, which is how a key list writes a key.
var spkiPrefix = []byte{0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00}

// Fingerprint is "SHA256:" and the unpadded base64 of SHA-256 over the raw 32-byte
// key: what a proof's `iss` names.
func Fingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// BodyHash is the `bodyHash` claim of a proof for exactly this text: "sha256:"
// and the lower-case hex SHA-256 of its UTF-8 bytes.
func BodyHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// KeyList is a set of trusted issuer keys by fingerprint.
type KeyList map[string]ed25519.PublicKey

// ParseKeyList reads `{"v":1,"keys":[{"alg":"ed25519","publicKey":"<base64url SPKI>"}]}`.
// It never fails: a list that is not that shape, or an entry that is not a usable
// Ed25519 key, trusts nothing. The fingerprint a list writes is never believed; it
// is recomputed from the key, so a list cannot name one key as another.
func ParseKeyList(raw []byte) KeyList {
	out := KeyList{}
	var doc struct {
		V    int `json:"v"`
		Keys []struct {
			PublicKey string `json:"publicKey"`
			Alg       string `json:"alg"`
		} `json:"keys"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.V != 1 {
		return out
	}
	for _, k := range doc.Keys {
		if k.Alg != "ed25519" || !isB64URL(k.PublicKey) {
			continue
		}
		der, err := base64.RawURLEncoding.DecodeString(k.PublicKey)
		if err != nil || len(der) != len(spkiPrefix)+ed25519.PublicKeySize || string(der[:len(spkiPrefix)]) != string(spkiPrefix) {
			continue
		}
		pub := ed25519.PublicKey(append([]byte(nil), der[len(spkiPrefix):]...))
		out[Fingerprint(pub)] = pub
	}
	return out
}

func isB64URL(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// Claims is what a verified proof yields.
type Claims struct {
	Person string
	App    string
	Sid    string
	ID     string
	Iss    string
	// ExpMs is the proof's expiry; its id is remembered until ExpMs + SkewMs.
	ExpMs int64
}

// Input is what the verifier knows about the call, never what the proof says.
type Input struct {
	// Aud is this machine's own id: the machine that owns the target.
	Aud string
	// Target is the session the input is for, as the path names it.
	Target string
	// Verb is what was called ("input").
	Verb string
	// Body is the exact text of the input.
	Body  string
	NowMs int64
}

type rawClaims struct {
	V        *int    `json:"v"`
	Typ      *string `json:"typ"`
	Iss      *string `json:"iss"`
	Person   *string `json:"person"`
	App      *string `json:"app"`
	Sid      *string `json:"sid"`
	Aud      *string `json:"aud"`
	Target   *string `json:"target"`
	Verb     *string `json:"verb"`
	BodyHash *string `json:"bodyHash"`
	Iat      *int64  `json:"iat"`
	Exp      *int64  `json:"exp"`
	ID       *string `json:"id"`
}

// Verify runs the contract's checks in its order; the first failure wins and is
// returned as its code. seen reports whether an id was already accepted; nil
// means none was. A true result is not yet single-use: the caller must also record
// the id (Replay.Claim) in the same step, or two copies of one proof racing each
// other would both pass.
func Verify(proof string, keys KeyList, in Input, seen func(id string) bool) (Claims, string) {
	parts := strings.Split(proof, ".")
	if len(parts) != 2 || !isB64URL(parts[0]) || !isB64URL(parts[1]) {
		return Claims{}, CodeMalformed
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Claims{}, CodeMalformed
	}
	var c rawClaims
	if json.Unmarshal(payload, &c) != nil || c.V == nil || *c.V != 1 {
		return Claims{}, CodeMalformed
	}
	for _, s := range []*string{c.Typ, c.Iss, c.Person, c.App, c.Sid, c.Aud, c.Target, c.Verb, c.BodyHash, c.ID} {
		if s == nil || *s == "" {
			return Claims{}, CodeMalformed
		}
	}
	if c.Iat == nil || c.Exp == nil {
		return Claims{}, CodeMalformed
	}
	if *c.Typ != Type {
		return Claims{}, CodeTypeWrong
	}
	pub, ok := keys[*c.Iss]
	if !ok {
		return Claims{}, CodeIssuerUnknown
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	// The signature covers the ASCII bytes of the first part exactly as sent;
	// nothing is decoded and re-encoded.
	if err != nil || len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, []byte(parts[0]), sig) {
		return Claims{}, CodeSignatureInvalid
	}
	switch {
	case *c.Aud != in.Aud:
		return Claims{}, CodeAudienceMismatch
	case *c.Target != in.Target:
		return Claims{}, CodeTargetMismatch
	case *c.Verb != in.Verb:
		return Claims{}, CodeVerbMismatch
	case *c.BodyHash != BodyHash(in.Body):
		return Claims{}, CodeBodyMismatch
	case *c.Exp-*c.Iat <= 0 || *c.Exp-*c.Iat > MaxLifetimeMs:
		return Claims{}, CodeLifetimeInvalid
	case *c.Iat > in.NowMs+SkewMs:
		return Claims{}, CodeNotYetValid
	case in.NowMs >= *c.Exp+SkewMs:
		return Claims{}, CodeExpired
	}
	if seen != nil && seen(*c.ID) {
		return Claims{}, CodeReplayed
	}
	return Claims{Person: *c.Person, App: *c.App, Sid: *c.Sid, ID: *c.ID, Iss: *c.Iss, ExpMs: *c.Exp}, ""
}
