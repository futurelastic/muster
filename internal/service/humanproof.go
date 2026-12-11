package service

import (
	"net/http"
	"time"

	"github.com/futurelastic/muster/internal/humanproof"
)

// humanProofHeader carries a signed human proof on /input (muster #565, ADR 565).
// The proof, not the client, says that an input is the user's own turn: it is
// checked against a key list this machine's operator trusts, and it is bound to
// one session, one verb, this machine and one text, so it cannot be moved to
// another input.
const humanProofHeader = "Fleet-Human-Proof"

// maxHumanProofBytes bounds the header. A proof is two base64url parts of a
// small JSON object and a 64-byte signature, about 700 bytes; a header this much
// larger is not one, and it must not reach the audit log or a peer request.
const maxHumanProofBytes = 4096

// inputVerb is the verb a proof for /input names.
const inputVerb = "input"

// codeProofOff is recorded when a proof arrives on a machine that trusts no key
// list. It is this service's own code, not the issuer's.
const codeProofOff = "human-proof-not-configured"

// SetHumanProof gives the service the verifier for the Fleet-Human-Proof header.
// Without it no proof verifies and every input falls back to its grants. Set at
// start, before the service takes requests.
func (s *Service) SetHumanProof(v *humanproof.Verifier) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.humanProof = v
}

func (s *Service) humanProofVerifier() *humanproof.Verifier {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.humanProof
}

// SetHumanRelayProofOnly retires the client-vouched paths to human relay
// (muster #566): with it on, the human-relay grant, humanRelayFor and a trusted
// peer's assertion no longer make an input the user's own turn — only a valid
// Fleet-Human-Proof does. Set at start, before the service takes requests.
func (s *Service) SetHumanRelayProofOnly(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.humanRelayProofOnly = on
}

func (s *Service) relayProofOnly() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.humanRelayProofOnly
}

// proofDecision is what this machine concluded about an /input call's proof.
type proofDecision struct {
	// Header is the value as sent ("" when the call carried none).
	Header string
	// Forward is true when the session is another machine's: this machine does
	// not judge the proof (its audience is the owner), it passes it on.
	Forward bool
	// Valid is true when the proof verified here and its id is now spent.
	Valid  bool
	Claims humanproof.Claims
	// Refused is the code of the first failed check, when a proof was sent and
	// did not verify. Never returned to the caller.
	Refused string
}

// humanProofOf judges the proof on an /input call for session id on machine, with
// text. It never fails the call: a proof that does not verify only means the input
// is delivered as it would be without one.
func (s *Service) humanProofOf(r *http.Request, machineID, id, text string) proofDecision {
	header := r.Header.Get(humanProofHeader)
	if header == "" {
		return proofDecision{}
	}
	if string(s.Self()) != machineID {
		return proofDecision{Header: header, Forward: len(header) <= maxHumanProofBytes}
	}
	if len(header) > maxHumanProofBytes {
		return proofDecision{Header: header, Refused: humanproof.CodeMalformed}
	}
	v := s.humanProofVerifier()
	if v == nil {
		return proofDecision{Header: header, Refused: codeProofOff}
	}
	claims, code := v.Verify(header, humanproof.Input{
		Aud: machineID, Target: id, Verb: inputVerb, Body: text, NowMs: time.Now().UnixMilli(),
	})
	if code != "" {
		return proofDecision{Header: header, Refused: code}
	}
	return proofDecision{Header: header, Valid: true, Claims: claims}
}

// withProof copies a proof decision into the record.
func (rec InputRecord) withProof(p proofDecision) InputRecord {
	switch {
	case p.Valid:
		rec.Via = inputViaProof
		rec.Person = p.Claims.Person
		rec.Issuer = p.Claims.Iss
	case p.Refused != "":
		rec.ProofRefused = p.Refused
	}
	return rec
}
