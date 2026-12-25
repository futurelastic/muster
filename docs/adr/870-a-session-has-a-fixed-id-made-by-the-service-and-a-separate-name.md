# 870 — a session has a fixed id made by the service, and a separate name

Status: **accepted, not built** (muster #870, the contract of the epic whose
build issues are #871–#873). No code exists. Every statement about what the
service does is a decision to be built; the build issues are named where the
contract stops and their work begins.

## Context

An id is, today, the name. `create` takes a `name`, the driver owns the naming
rules and resolves it — sanitizing, numbering against live sessions, appending a
marker — and the resolved string **is** the `id` (api-http.md §3.1, "`name` is a
request, not the id … read the returned `id`"). On the terminal runtime that id
is the multiplexer session's own name, the thing an operator sees and every
command targets. So `rename` moves the id
(session-abstraction.md §3), and the id is therefore **mutable as well as
recyclable** (§2.2).

Three costs have been paid for this, each measured:

- A subscriber that filters by id must re-key on every rename or silently stop
  matching a session that is still alive (api-http.md §4).
- A caller that assumes the name it sent is the id it got addresses the wrong
  session the first time two sessions carry the same name (api-http.md §3.1).
- A rename changes a session's **address**, so every holder must be told, and
  #97 measured a rename that returned `202`, read back correct for roughly half
  an hour, then reverted with nothing on the stream saying so (ADR 103, §3.3).

The owner ruled the shape out: **the id is made by the service and is fixed; the
name is a separate field.** The id stops being the human handle, and a rename
stops being an address change.

## Decision

**At create the service mints an opaque id, scoped to `(machine, runtime)` and
fixed for the session's life; the `name` is a separate, mutable, human-facing
handle.** The id is not derived from the name and does not change when the name
does. `rename` changes the name and nothing else.

- The driver keeps the substrate handle — the multiplexer session's name, the
  runtime's own title — and that handle is the `name`. The driver no longer
  decides the id.
- The service keeps the mapping `id ↔ substrate handle` in its own durable
  state. An id is opaque: a caller must never parse it, and must never treat it
  as globally unique (§2.2 — a fixed id is fixed for the life of the session,
  not forever; it may be recycled after the session closes).
- The name still follows the rules it always did: the driver owns sanitizing
  and numbering (api-http.md §3.1), a create that finds its name taken appends a
  number, and a rename's name is refused rather than mangled (muster #223).

This is what "a session has a fixed id made by the service, and a separate name"
means, and every section below is a consequence of it.

### Addresses, in order

A session is addressed, on every session-addressed call, by:

1. its **id** — the primary, fixed address;
2. its **current name**;
3. an **old name** — a name it held earlier in this open session.

The service resolves in that order. The id is tried first so that an id and a
name that happen to be the same string cannot be confused: the id wins, and a
caller that meant the name must say so another way. A current name wins over an
old one, so when a newer session takes a name an older one left, the name
resolves to the newer session (see *Old names* below).

### The conversation id is not an address

A conversation id is not promoted to a fourth address. A call addressed by a
live session's conversation id keeps exactly the refusal it has today
(api-http.md §2, muster #268, #845): `not_found` with `reason:
"conversation-id"` and the live session's ids in `sessionIds`. It stands beside
the three addresses as a string the service can recognise and still refuses —
the session exists, the caller used the wrong kind of id. `rename` (which takes
the session by id) and every other session-addressed verb read the conversation
id the same way; only `close` and `interrupt` carry the `conversation-id` reason
today (#845) and the rest answer the same `not_found` with the same reason as
they are brought in line. This is unchanged by this contract.

### Authority does not depend on which address was used

Resolving an address is not, itself, an authorisation. The service resolves the
address to a session first, then runs **every check on the session it found**,
exactly as if the caller had given the id: the verb's grant, a session
credential's narrow authority (#637), and the limit on how often messages from
other sessions may start a turn (#750). **An old name must never open a session
its caller could not address by that session's present id.** The old name is a
convenience for finding the session; it grants nothing.

A caller that may not see the session the address resolved to is answered as if
the address had resolved to nothing — the same `not_found` a string matching no
session gets — and **the refusal names only the address the caller gave, never
the session or any of its names.** An old name must not become a way to probe
for sessions a caller may not read by watching which names answer differently
from which.

### What `session.renamed` carries when only the name changes

The event keeps its kind (`session.renamed` — never `session.created`) and its
payload gains the unchanging id and both names:

```
{ "machine", "id", "name", "previousName", "startedAt"?, "corroboration" }
```

- `id` — the session's fixed id. **Unchanged by the event.**
- `name` — the name it now has.
- `previousName` — the name it had; absent if it had none.
- `startedAt`, `corroboration` — as today (§2.14, ADR 103).

`from` and `to` are **not** reused. They named the *id* that changed, and a
subscriber written before this contract re-keys its id→session map on them;
putting a *name* in `to` would make that subscriber manufacture a session it
never saw born — a rename read as a death and a birth, the one reading §3 says a
rename must never produce. New keys leave that subscriber with no `from`/`to`
to re-key on: it keeps matching by the `id` it already holds, which did not
change, and it does not read the frame as a new session. A subscriber that
tracks names updates from `previousName` to `name`; one that tracks ids does
nothing.

### How a caller learns it used an old name

- A caller that holds the id learns nothing, because nothing changed: the id is
  the same before and after.
- A read addressed by an old name answers the session, whose `name` is current
  and whose `previousNames` lists the names it used to have, newest first
  (absent when there are none). A caller that sees the string it used inside
  `previousNames` knows it used an old name.
- A call that is not a read — a send, and anything else that answers with a
  receipt rather than a session — carries the response header
  `Fleet-Name-Moved: <the current name>`, present **exactly when** the address
  resolved through an old name. Its presence is the signal; the value is the
  name to use from now on.

### The refusal reason for a destructive verb

A **destructive** verb — today `close`, and any verb the spec marks destructive
— addressed through an **old name** is refused `conflict` (409), `reason:
"stale-name"`, and the message names the session's current name and its id.
Nothing is destroyed. The caller re-addresses by the id (or the current name)
and corroborates with `startedAt` as §5.4 requires.

The rule is deliberately not "the name looked current enough": it is that
**destruction rests on the session the address was resolved to, checked by
§5.4's corroboration, and never on the text of the name.** A name is a handle,
not an identity, and a name that is no longer current is exactly the weak
address §5.4 forbids acting on. This is the rule that #856 and #863 (two open
faults in closing by name) must be built to satisfy: a close by any name
resolves to a session and then corroborates against **that session**; it never
destroys from a name-string match.

### Old names: given again, and how long they live

- **Only a current name is taken.** A create that finds its name taken appends a
  number, numbering against the current names of live sessions only. A name that
  only an *open* session *used to* have is **not** taken: a newer session may
  take it. The contract is that a name is a handle, so a session that has moved
  off a name holds nothing on it.
- **A current name wins over an old one.** When a newer session takes a name an
  open session left, that name resolves to the newer session, and the older
  session's old name is shadowed. The older session stays addressable by its id
  and by its current name.
- **A held message does not move.** A message already held for the old name
  stays bound to the session it was held for — a hold is bound to the session,
  not to its name (api-http.md §3.2) — and is never re-pointed to the session
  that later takes the name.
- **An old name lives for the open session only.** The service keeps a session's
  name history while it is open and discards it when the session closes. After
  the close, a name resolves to nothing: a read by any of the session's former
  names answers `not_found`, exactly as any string matching no live session
  does. Names do not address closed records; the record is read by id. The
  closed record keeps the session's final name as it does today, but not the
  chain of names before it. Answering `dead` for a name is wrong here: `dead` is
  a claim about a session's history (§2, `ErrNoSuchSession`), and a name is not
  a history.

### A session made before this contract, and a rolled-back build

**A session is old-contract or new-contract by when it was made, and it stays
that way until it closes.** A session created before the upgrade keeps the old
behaviour: its id is the resolved name, and a rename moves it. The new build
adopts such a session without rewriting its id, so its existing id simply
becomes the fixed id it is read under from then on. Only sessions created by a
build that understands this contract have a fixed id separate from a name.

**A rolled-back build.** A build that predates this contract does not mint
service ids and does not know them. It serves a fixed-id session by its driver
handle — its name: reads, sends, state, list and close by that name work as they
always did; a call addressed by the fixed id answers `not_found`, because that
build has never seen the string. Its `rename` moves the handle, which is the
name, and leaves the fixed id alone (it does not track it). The fixed id is
unchanged when the machine is forward again: the service re-attaches it to the
substrate handle at reconciliation (§12), matched by the session's `startedAt`
(§5.4), never by a name alone. A rollback must never serve a different session
under a fixed id or lose the mapping; that is the one thing the marker in the
service's own state exists to protect.

## The four options this rejects

**The conversation id as the id.** A conversation outlives a session: resume it
and the new session keeps the conversation id (ADR 182). So two sessions — the
one that closed and the one that resumed it — would share an id, and an id that
does not name one session is not an id. The conversation id stays what it is: a
thing the service recognises and refuses as an address (above).

**The start time as the id.** Live sessions share a start time: 7 pairs on one
fleet were measured starting in the same second. An id two live sessions can
share cannot address one of them. `startedAt` stays what it is: §5.4's
corroborating attribute, and the identity a rename is matched against.

**A second field beside today's id.** Keeping the mutable id and adding a fixed
one beside it gives every session **two addresses for ever**: every holder must
track both, every event must carry both, and the pair must be kept in step
across a rename, a revert and a reconciliation. One fixed address is the smaller
and the only one that makes "the id does not change" true rather than
aspirational.

**Each runtime's own id.** Letting each driver name its own id brings each
runtime's own rules for what an id is, how it is made and when it changes — the
exact per-substrate divergence this contract exists to remove. The service mints
the id uniformly; a driver supplies only the substrate handle, which is the
name.

## Consequences

- `SessionRef` and the session body gain `previousNames` (absent when none); the
  wire form of `session.renamed` changes as above; a new response header
  `Fleet-Name-Moved` and a new error reason `stale-name` are added. All are
  additive except `session.renamed`'s payload, whose `from`/`to` are removed —
  see the older-subscriber rule above for why that is safe.
- `rename`'s `202` `RenameAck` no longer reports an id change; its `accepted`
  half is the name change and its `title` half is unchanged (§2.5a).
- The id is stable, so a subscriber that filters by id never re-keys again; a
  client that keys by name updates on `session.renamed`.
- The service, not the driver, owns id minting and the `id ↔ handle` mapping;
  this is new service state, built by #871–#873.
- Sessions made before the upgrade keep the old behaviour until they close, so
  the change is rolled out per session, not per machine.
- ADR 805 is amended: its driver table has `Rename` as unsupported and did not
  say where the session id comes from.

## What #871–#873 build from this

- The minting and the mapping, and the read/send/list paths that resolve id →
  current name → old name, with the conversation-id refusal unchanged.
- The `session.renamed` payload, `previousNames`, `Fleet-Name-Moved`, and the
  `stale-name` refusal on a destructive verb.
- The create/rename numbering against current names only, the hold binding, and
  the discard of a name history at close.

## Open questions

- Whether the name history survives a restart of the service while the session
  stays open, or is only as durable as the process that saw the rename. Nothing
  in #871–#873 needs the answer; the safe degradation is that an old name is
  simply unknown after a restart, while the id and the current name still work.
  Noted for whoever builds the mapping.
