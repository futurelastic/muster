# ADR 914 — A create may carry the calling session's credential, as proof only

**Status:** accepted, built (muster #914)
**Issue:** muster #914 · builds on ADR 637 (a session holds its own credential)
and ADR 611 (who opened a session) · follows ADR 860 (a relayed call is judged by
what the peer grants the relaying machine)

## Context

`parent` and `openedBy` are filled only when a host holding `acting-person` names
the session it acts for. An agent that opens a session from inside its own
session calls with a client token that many sessions share, so its create reads
`openedBy.kind: unknown` with no `parent`, and no client can show which session
opened which. On one installation not one of nearly twenty thousand sessions had
a `parent`.

Which session is calling can only be checked by the service that made that
session's credential. A setting can name a principal's kind, not the session
behind one request.

## Decision

1. **The header is `Fleet-Session-Proof`**, on `POST …/sessions` alone, holding
   the token read from `MUSTER_SESSION_TOKEN_FILE`. It travels **beside** the
   normal bearer. The bearer alone decides whether the create is allowed: the
   proof adds no right, and the session credential presented as the bearer of a
   create is refused as before.
2. **Verified, it sets `parent`** to that session: this machine, the id, and the
   run's start time. `openedBy` follows the order it had: an honoured acting
   person first, then the session.
3. **The start time is left out rather than guessed.** It is the credential's
   own, else the one on the service's record of the run. Before either has one,
   and while the parent's own create is still running, `parent` names no
   `startedAt`.
4. **A proof that is no use is dropped**, and the create goes on under its
   bearer: not exactly one token-shaped value, on a relayed call, or naming no
   live session of this machine (unknown, or ended). Each drop is an `audit:`
   line that says why and never holds the value. The proof then adds no `parent`;
   an acting-session claim the service honours still stands on its own grant.
5. **Two sessions named, neither recorded.** A proof and an honoured
   acting-session claim for different sessions (another machine, another id, or
   two start times that differ) give no `parent`, and the log says so. A claim
   for the same session agrees with the proof.
6. **The proof is judged once**, just before the driver is asked. A parent that
   closes while the create runs was still the caller, and stays recorded; its
   start time keeps a later session of the same id apart from it.
7. **The credential never leaves its machine.** For a create on a peer, the
   entering machine checks the proof and forwards only the session it named, as
   `Fleet-Acting-Session` (ADR 611). The peer judges that claim by its existing
   rule: it records it only where it grants the relaying machine
   `acting-person`. Elsewhere it creates the session without a `parent`. A peer
   built before #612 ignores the header and does the same. Neither refuses, and
   the answer says which happened by carrying a `parent` or not.
8. **With `sessionCredentials` off the header is not read.**

A caller keeps the value off command lines by handing the header to its HTTP
client on standard input or from an owner-only file (`docs/install.md`).

## Alternatives rejected

- **A `parent` in the create body.** A claim, not a proof: any caller with
  `create` could name any session.
- **Let the session credential create sessions by itself.** It would widen what
  text a session reads can make it do (ADR 637), and the question was only who is
  calling.
- **A peer records a relaying machine's own sessions without `acting-person`.**
  It would change what a peer believes about another machine, for a fact the
  operator can already allow with the grant that exists.
- **A response header saying the proof was dropped.** The missing `parent` says
  it, and a peer built before would not send one.

## Consequences

- A host that holds `create` and another session's token can name that session as
  parent. That needs the token file, which is as private as the state directory
  (ADR 637): an unconfined session runs as the service user and can read it. It
  records provenance and grants nothing.
- A session that has exited and that no listing has seen go still verifies, as
  its credential does for a send.
- A caller must send the proof only to the service on the session's own machine,
  naming a peer in the path. Sent to another machine it proves nothing there, and
  the token has been disclosed to it.
