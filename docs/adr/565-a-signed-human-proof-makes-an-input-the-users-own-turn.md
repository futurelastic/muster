# ADR: a signed human proof, not the client's grant, makes an input the user's own turn

**Issue:** #565
**Status:** decided — on the issue's plan. Amends ADR 349 and ADR 524.
**Amends:** [349](349-an-acting-person-is-attribution-with-its-own-grant.md), [524](524-a-listed-person-is-a-human-relay.md)

## Context

Whether an input is the user's own turn was decided by which client sent it: the
`human-relay` grant, a principal's `humanRelayFor` list matched against a claim the
client itself made (ADR 524), or a configured peer's `Fleet-Human-Relay`
assertion. The service cannot check any of it. Measured on two machines in one
fleet: a frontend holding `human-relay` had 17 of 17 sends recorded
`humanRelay: true` with no person, and that frontend also accepts its install
secret from scripts, so a script passes as the person. A second frontend without
the grant could not pass its signed-in operator's typing as human at all.

## Decision

1. **A signed proof decides.** `Fleet-Human-Proof` carries a statement signed by an
   identity service on the machine: this person, signed in, asked for this verb on
   this session of this machine with exactly this text, for the next minute at most.
   The format, the ordered checks and the refusal codes are the issuer's contract;
   `internal/humanproof/testdata` holds its 25 published vectors (regenerated with neutral names, see the README there) and its tests
   run all of them. The codes are the issuer's `human-proof-*`, not the `proof-*` the
   first version of the issue guessed.
2. **Checked on the machine that owns the session, offline.** The audience is that
   machine's id, so a proof for one machine is useless on another. The verifier needs
   no network and keeps no state but a bounded set of spent ids, kept until
   `exp` + skew and **failing closed**: a full cache refuses the proof rather than
   forgetting an id.
3. **Trust is a list of files the operator names** (`humanProof.trust`), each
   re-read when it changes. A file that is missing, unreadable or unparseable
   contributes nothing, and no list means no proof verifies. A fingerprint written
   in a file is never believed: it is recomputed from the key. `doctor` has a row for
   each file.
4. **Valid ⇒ the user's own turn; anything else ⇒ labelled, never dropped.** The audit
   row of a valid proof reads `humanRelay: true`, `person`, `issuer`, `via: "proof"`;
   of a refused one, `proofRefused: <code>`. The code is never returned to the caller,
   who could use it to find which check a forgery passes.
5. **A proof never widens or narrows a grant.** It is not an authorization: the
   principal's verb grants still decide whether the call is allowed, and a principal
   that already holds `human-relay` (or lists the person) is a human relay with a
   wrong proof too. Retiring those paths is the sibling issue, once every sender
   carries proofs; ADR 349 point 2 and ADR 524 stand until then.
6. **Across a peer relay** the entering machine forwards the header unchanged and does
   not judge it, and does not put its own label on the input ahead of the owner
   (which labels when it refuses). The header joins the signature's assertion lines
   **only when present**, so a request without one is signed as it always was and an
   older peer still verifies it; one with a proof is refused by an older peer, which is
   the safe direction for a claim about a person.

## Consequences

- Rotating the issuer's key is an edit of a file, no restart; which files are trusted
  is restart-only (`restartOnly` names `humanProof`).
- A relayed input whose proof the owner refuses is labelled with the relayed
  principal but not with the entering machine, which never labelled it.
- A proof lives 60 seconds at most, so a captured one is useful for one replay of one
  text to one session, and the spent-id set stops even that.
