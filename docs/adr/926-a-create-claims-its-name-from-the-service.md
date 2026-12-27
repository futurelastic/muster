# 926 — a create claims its name from the service

Status: **accepted, built** (muster #926).

## Context

ADR 870 says a create whose name is taken appends a number, against the current
names of live sessions, and that the driver owns sanitizing and numbering. A
driver sees only its own sessions, and a runtime with ids of its own numbered
nothing. Since muster #872 the service holds names a driver cannot see, so a
create could share a name with a live session. A read by that name then answered
`409 ambiguous-name`, or, on a runtime whose id is its name, silently reached the
new session, because an id is matched before a current name.

## Decision

**The driver still numbers; the service grants each candidate.** The create's
context carries a claim (`driver.WithNameClaim`). A driver asks it about the
final string, after sanitizing and marking, and numbers on when refused
(`ClaimName`, `ClaimNumbered`). A context with no claim grants every name.

**A grant is a reservation.** Checking and taking are one step under the history
store's lock, so two creates, or a create and a rename, cannot take one name. It
is released once the session is recorded. A rename that moves an id reserves its
target the same way while the runtime makes the move.

**A runtime whose ids move is not held to its own recorded sessions.** Its driver
lists them itself, and a record of one that has ended would number a free name.
So such a driver MUST refuse its own live names, and names of its own creates
still in progress, before it asks for a claim.

**An unknown outcome keeps the name for ten minutes**, for a retry of the same
create: the same `Idempotency-Key`, or the same row of a relaunch run, whose key
is new on every try.

**The machine that owns the session numbers it.** A relay attaches no claim.

## Rejected

- **Numbering in the service before `Create`.** The service cannot know the final
  string: drivers sanitize and mark differently.
- **Numbering after `Create`.** The new session would already have been announced
  under the taken name.
- **Refusing the create.** ADR 870 says a create is numbered.

## Consequences

- Two creates of one name on a runtime with ids of its own now give `web` and
  `web-2`.
- Reservations are in memory. A restart of the service forgets a kept name.
- Not counted: a session the service has not yet listed. That includes one whose
  create returned an error after the session existed, until the next listing.
- A title a runtime generates for a create with no `name` is not numbered.
- Muster #873 gives the terminal runtime fixed ids; the rule for a runtime whose
  ids move must be read again then.
