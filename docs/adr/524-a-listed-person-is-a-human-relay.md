# ADR: a principal can name the acting persons whose input is the user's own turn

**Issue:** #524
**Status:** decided — on the issue's plan. Amends ADR 349 point 2.
**Amends:** [349](349-an-acting-person-is-attribution-with-its-own-grant.md)

## Context

A session-viewer frontend authenticates as one principal and carries two kinds of
sender: a signed-in person, and scripts holding the frontend's install secret.
Every input from that principal arrived labelled, so the agent read the person's
own words as a relay from another agent. Granting `human-relay` to the principal
would fix the first kind and break the second: a grant is all-or-nothing, and any
script holding the secret would pass as the person.

The service can already tell the kinds apart. The frontend verifies a person
itself and sends `Fleet-Acting-Person` / `Fleet-Acting-Issuer`; the principal
holds `acting-person`, so the claim is honoured (ADR 349). A script carries no
person.

## Decision

1. **`humanRelayFor` on a principal**: a list of `"<id>@<issuer>"`. An input is a
   human relay when its acting-person claim was *honoured* and names a listed
   person. Policy is configuration; the request only supplies the claim the
   service has already judged.
2. **Everything else stays labelled**: an unlisted person, no person, a claim
   dropped for any reason, a machine with no principal table. A raw header on a
   principal without `acting-person` is dropped before this is asked.
3. **ADR 349 point 2 narrows.** "`acting-person` changes nothing about delivery"
   becomes: it changes nothing *unless the operator lists the person*. Without
   the list, nothing differs from before.
4. **Across a relay the entering machine decides, the owner verifies the claim.**
   The entering machine matches its own principal's list and asserts
   `Fleet-Human-Relay: person` (the grant keeps `1`). The owner honours `person`
   only when the claim travelling with it is honoured on the owner too: the
   relaying machine is a configured peer and holds `acting-person` there. A peer
   without the grant has the claim dropped, so the assertion has nothing behind
   it and the input is labelled. A list on a *peer's* principal on the owner is
   not consulted for relayed-in requests.
5. **Load-time validation** of each entry (`<id>@<issuer>`, split at the last
   `@`, both halves under the claim's own limits), and a `doctor` row that warns
   on an entry the principal can never match (no `acting-person`), or one that
   narrows nothing (the principal also holds `human-relay`).

## Alternatives not taken

- **Grant `human-relay` to the frontend.** Rejected in the context: all-or-nothing.
- **The owner keeps its own list for the peer.** It would need the entering
  machine not to label while the owner re-labels what it declines, and two lists
  to keep in step. The existing human-relay assertion is already decided by the
  entering machine and trusted by the owner as far as it trusts the peer; this
  keeps that shape and adds the one stricter condition (the honoured claim).
- **Reuse `1` for the person form.** Then a peer lacking `acting-person` would
  still have its assertion honoured, which the issue rules out.

## Consequences

- A peer built before this change ignores `person` and labels the input: the safe
  direction. Upgrade peers together to get the unlabelled path across a relay.
- A listed person is as trustworthy as the frontend that vouched for them, as in
  ADR 349. An operator lists only persons whose frontend they trust to verify.
- The config key is `principals[].humanRelayFor`. It is read on a reload, so no
  restart is needed. Removing the stopgap `human-relay` grant from a frontend
  principal and listing its owner here is the intended migration.
