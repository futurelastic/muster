# ADR: a proof-only mode retires the client-vouched human relay

**Issue:** #566
**Status:** decided (muster #566). Amends ADR 565.
**Amends:** [349](349-an-acting-person-is-attribution-with-its-own-grant.md), [524](524-a-listed-person-is-a-human-relay.md), [565](565-a-signed-human-proof-makes-an-input-the-users-own-turn.md)

## Context

ADR 565 added a signed proof and left the older paths live: the `human-relay`
grant, a principal's `humanRelayFor` matched against a claim the client made, a
trusted peer's `Fleet-Human-Relay` assertion, and the shared-token relay of a
machine with no principal table. A proof never narrowed them, so on a fleet that
now ships proofs any script with one of those credentials still passes as the
person. ADR 565 point 5 left retiring them to this issue.

The setting must be per machine: an operator migrates the clients on one machine
at a time, and a fleet-wide switch would either strand machines that have not
upgraded or make the setting lie about them.

## Decision

1. **A closed, per-machine mode.** The config file's `humanRelay` is `"grant"`
   (the default, and what an absent key means) or `"proof-only"`. Any other value
   is refused at start, so a typo cannot silently keep the wide behaviour an
   operator meant to retire. It is read at start: changing it needs a restart
   (`restartOnly` compares the mode, so an absent key and an explicit `"grant"`
   are the same edit).
2. **`"proof-only"` retires every vouched path.** The `human-relay` grant, every
   `humanRelayFor` entry, a trusted peer's `Fleet-Human-Relay` assertion (both
   `1` and `person`), and the shared-token relay of a machine with no principal
   table no longer make an input the user's own turn. Only a valid
   `Fleet-Human-Proof` does. An input without one is delivered **labelled**,
   never dropped. The wire format is unchanged: the mode is a receiver's policy,
   so peers do not need to agree on it.
3. **`"proof-only"` with no `humanProof.trust` is refused at start.** Nothing
   would verify, so every input would be labelled and a slash command that needs
   the human-relay fact (any beyond the session-management set, and `/rc` for a
   caller without `remote-control`) could never be delivered; that is a
   configuration mistake, not a mode. The
   refusal is `parseConfig`'s, so `config.load` is the doctor row that fails and
   names both `humanRelay` and `humanProof.trust`.
4. **The audit says which path.** `InputRecord.Via` now names the path that made
   a call a human relay — `"proof"`, `"grant"`, `"list"` or `"peer"` — and is
   empty when the call was labelled. A valid proof still overwrites it with
   `"proof"`, and `issuer`/`proofRefused` keep their #565 meanings. A grant with
   a malformed proof under `"grant"` records `via: "grant"` and the refusal; under
   `"proof-only"` it is labelled and records the refusal with no `via`.
5. **The human-relay fact only.** Verb grants are untouched, and the
   `remote-control` grant still unlocks `/rc` and `/remote-control` through
   `input` under either mode.
6. **The doctor reports the migration.** One row, `humanRelay`, cites #566, #565
   and #524. Under `"grant"` it warns and names every principal whose grant or
   `humanRelayFor` is still live, and passes when none is. Under `"proof-only"`
   it warns that the same entries are now inert, and passes when there are none.
   It is a skip until `config.load` passes, and a machine with no config file
   has no row (its mode is the default). Warnings do not fail the run.
7. **A peer's `person` assertion keeps its refinement across another hop.** The
   audit says `via: "peer"` for both forms, but `HumanRelayPerson` stays true for
   the `person` form: a further owner must still require the acting-person claim
   to be honoured there, and downgrading it to `1` would drop that check (#524).
   Under `"proof-only"` the assertion is retired with the rest.

## Consequences

- Default behaviour is unchanged: an absent key is `"grant"`, and every client
  that worked before still works.
- A machine that flips to `"proof-only"` before every sender forwards a proof
  labels those inputs. That is visible in the audit (`humanRelay: false`, no
  `via`) and in the doctor's inert-entry warning; it is not a delivery failure.
- ADR 565 point 5's sibling issue is closed: the paths it left standing can now
  be retired, and ADR 349 point 2 and ADR 524 hold only in `"grant"` mode.
