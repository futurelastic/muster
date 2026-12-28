# 870 — a session has a fixed id made by the service, and a separate name

Status: **accepted, built** (muster #870, the contract of the epic whose
build issues are #871–#873). Muster **#871 has landed**: resolving an address
through an earlier name, `previousNames` on a session, the `Fleet-Name-Moved`
header, and the five verbs refused through an old name. Muster **#872 has landed**:
`rename` is served on every runtime, and a runtime with ids of its own keeps the id
and gets the fixed-id event form (its `202` carries that `id`, and capabilities say
`renames`). Muster **#873 has landed**: the minted id on the terminal runtime,
behind `FLEET_TMUX_FIXED_IDS=on`, off by default.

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

- The service holds the `name`. Where a runtime has its own substrate handle —
  the multiplexer session's name, the runtime's own title — the driver moves that
  handle to match, but the name is the service's to keep; on a runtime with no
  readable handle (an agent runtime that speaks a protocol, ADR 805) the name
  lives only in the service. The driver no longer decides the id; where a runtime
  already addresses its sessions by a fixed id of its own (the subprocess
  runtime), the service adopts that id rather than mint one over it, and elsewhere
  the id is the service's (see *Each runtime's own id*). The runtime's own session
  id is never the name.
- The id has a fixed form: **10 characters, lower-case letters and digits,
  URL-safe** (muster #869). It is opaque — a caller must never parse it and must
  never treat it as globally unique — but it is **never given to another
  session**: once a session closes, its id is not reused. Only ids minted before
  this contract (which *were* the resolved name) can recur, because a name can be
  taken again (§2.2). §5.4 still forbids destroying on an id match alone, but
  that rule rests on an id not being an identity a caller can corroborate by
  itself, not on a service-made id being reused.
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
  name to use from now on. The value is the current name **percent-encoded UTF-8**
  (`url.PathEscape`), so a caller percent-decodes it (or uses it as it stands as
  the `{id}` path segment).

### The refusal reason for the verbs that may not act through an old name

The five verbs that must not act through an old name — `close`, `discard`,
`keys`, `rename` and `interrupt` (#869, #871) — addressed through an **old name**
are refused
`conflict` (409), `reason: "stale-name"`, and the message names the session's
**id** (and its current name). Nothing is destroyed or changed. The caller
re-addresses by the id (or the current name) and corroborates with `startedAt` as
§5.4 requires.

**The other verbs act.** `interrupt` joins the refused set because it destroys
work in progress, and §5.4's corroboration cannot undo a killed turn. The rest — a
`respond` to a request a session sent, setting or deleting `label`s, a switch of
`model` or `effort`, and toggling `remote-control` — act on the session the
address resolved to, because each carries its own guard on what it acts on: a
`respond` a request **nonce**, a label the session it is bound to, a
`remote-control` toggle its own nonce and a state that can be turned back off.
None of them needs the name to be current, so none is refused for the name alone.

The rule is deliberately not "the name looked current enough": it is that
**the action rests on the session the address was resolved to, checked by §5.4's
corroboration, and never on the text of the name.** A name is a handle, not an
identity, and a name that is no longer current is exactly the weak address §5.4
forbids acting on. This is the rule that #856 and #863 (two open faults in closing
by name) must be built to satisfy: a close by any name resolves to a session and
then corroborates against **that session**; it never destroys from a name-string
match.

### An old name that fits several live sessions

Because a name an open session has moved off can be taken by a newer one, one
string can be an **old name of more than one open session** at once. A call
addressed by such a string is refused `conflict` (409), `reason:
"ambiguous-name"`, with the candidates in a `candidates` field — the `SessionRef`s
of the live sessions the string names, newest first. The caller re-addresses by a
specific id. Only sessions the caller may see appear in `candidates` (the rule
above): a caller that may see none is answered the same `not_found` a string
matching no live session gets.

### Through a peer

- The machine that **owns** the session resolves the address — id, current name or
  old name — and runs every check on the session it found; a relay does no
  resolution of its own.
- A refusal the owner produces passes through the relay **unchanged**:
  `Fleet-Name-Moved`, `stale-name` and `ambiguous-name` (with `candidates`) reach
  the caller exactly as the owner sent them.
- An **older peer** that predates this contract knows no old names, so a call
  addressed by one is answered `not_found`, as today.

### Old names: given again, and how long they live

- **Only a current name is taken.** A create that finds its name taken appends a
  number, numbering against the current names of live sessions only. A name that
  only an *open* session *used to* have is **not** taken: a newer session may
  take it. The contract is that a name is a handle, so a session that has moved
  off a name holds nothing on it.
- **A current name wins over an old one.** When a newer session takes a name an
  open session left, that name resolves to the newer session, and the older
  session's old name is shadowed. The older session stays addressable by its id
  and by its current name. Only a string that is current for **no** session and
  an old name of **more than one** is refused as ambiguous (above).
- **A held message does not move.** A message already held for the old name
  stays bound to the session it was held for — a hold is bound to the session,
  not to its name (api-http.md §3.2) — and is never re-pointed to the session
  that later takes the name.
- **An old name lives for the open session only.** The service keeps a session's
  name history while it is open and discards it when the session closes. It is
  kept **durably, for the life of the session, across a restart** of the service
  (muster #871). After the close, a name resolves to nothing: a read by any of the
  session's former names answers `not_found`, exactly as any string matching no
  live session does. Names do not address closed records; the record is read by
  id. The closed record keeps the session's final name as it does today, but not
  the chain of names before it. Answering `dead` for a name is wrong here: `dead` is
  a claim about a session's history (§2, `ErrNoSuchSession`), and a name is not
  a history.

### The setting

Fixed ids on the terminal runtime come behind a **setting, off by default**
(muster #873). With it off, **nothing on the wire changes**: a session keeps the
old shape — its id is the resolved name, a rename moves it, and `session.renamed`
carries `from`/`to` — and a caller sees today's behaviour.

- **Holds without the setting:** tracking earlier names and refusing the five
  verbs through one (#871), and `rename` being served on every runtime by the
  service (#872).
- **Needs the setting:** a service-minted fixed id separate from the name, on the
  terminal runtime.
- **Ids already fixed stay fixed.** A session created while the setting was on
  keeps its fixed id; turning the setting off does not un-fix it.

The setting is `FLEET_TMUX_FIXED_IDS=on` (install.md). Three points it settles:

- A create that asks for a live id as its name is not given it: the name is
  numbered, like a name a live session holds. A rename onto one is `409 conflict`.
- A session this service had recorded before the setting was turned on keeps its
  name as its id. One it has never recorded is adopted and gets an id.
- A session whose two copies of the id disagree is listed and addressed by its
  name, and reads `unknown`.

### A session made before the setting, and a rolled-back build

**A session is old-shape or fixed-id by when it was made, and it stays that way
until it closes.** A session created with the setting off keeps the old
behaviour: its id is the resolved name, and a rename moves it. Such a session's
`session.renamed` therefore carries `from`/`to` (the id did change), **not**
`id`/`name`/`previousName`; a subscriber tells the two forms apart by which keys
are present. The service never rewrites such a session's id; only a session
created while the setting was on has a fixed id separate from a name.

**A rolled-back build.** A build that predates this contract does not mint
service ids and does not know them. It serves a fixed-id session by the name it
sees (the driver's substrate handle): reads, sends, state, list and close by that
name work as they always did; a call addressed by the fixed id answers
`not_found`, because that build has never seen the string. Its `rename` moves the
name and leaves the fixed id alone (it does not track it).

The id is a value stored in **two places** — on the multiplexer session itself,
as a value the driver reads and writes and **never the session's name**, and in
the service's own state. The fixed id is unchanged when the machine is forward
again: the service re-attaches it to the session at reconciliation (§12) by
finding it **in either place**, never by a name and never by `startedAt`, which is
§5.4's corroborating attribute for a destructive call, not an identity.

- **Either copy alone is enough.** One copy finds the session, and the missing
  copy is written again.
- **Only two copies that name different ids are a disagreement.** Then the
  mapping is unproven and the session is reconciled `unknown`, rather than served
  under a fixed id the service cannot confirm.
- **A live session with neither copy is adopted** like any session the service
  did not start, and gets an id then, under the rules of #873.

A rollback must never serve a different session under a fixed id or lose the
mapping; that is the one thing the marker in the service's own state exists to
protect.

## The options this rejects, and the one exception

**The conversation id as the id.** A conversation outlives a session: resume it
and the new session keeps the conversation id (ADR 182). So two sessions — the
one that closed and the one that resumed it — would share an id, and an id that
does not name one session is not an id. The conversation id stays what it is: a
thing the service recognises and refuses as an address (above).

**The start time as the id.** Live sessions share a start time: 7 pairs on one
fleet were measured starting in the same second. An id two live sessions can
share cannot address one of them. `startedAt` stays what it is: §5.4's
corroborating attribute for a destructive call — never an identity a session is
found by.

**A second field beside today's id.** Keeping the mutable id and adding a fixed
one beside it gives every session **two addresses for ever**: every holder must
track both, every event must carry both, and the pair must be kept in step
across a rename, a revert and a reconciliation. One fixed address is the smaller
and the only one that makes "the id does not change" true rather than
aspirational.

**Each runtime's own id.** Letting each driver name its own id brings each
runtime's own rules for what an id is, how it is made and when it changes — the
exact per-substrate divergence this contract exists to remove. The service mints
the id where a runtime has none of its own; a driver supplies only the name it can
move (the substrate handle), and where it has none the name is the service's alone.

**The exception: a runtime whose sessions already have a fixed id of their own
keeps it.** What is rejected is each driver *defining* the rules for an id, not
using one a runtime already has. The subprocess runtime is the case in hand: its
session is addressed by the runtime's own session id, which does not move on a
rename and is already separate from the name, so the service adopts that id rather
than mint a new one over it — replacing an id that never had the problem would
churn the addresses of sessions that never moved. Such a session's
`session.renamed` takes the **fixed form** (unchanged `id`, both names) whatever
the setting, because that id does not move; the setting only decides whether the
terminal runtime, which has no id of its own, mints one. The fixed form arrives
with **#872** for such a runtime and with **#873** for the terminal runtime while
the setting is on; every other session keeps `from`/`to`, and **#871 does not
change the event**.

## Consequences

- `SessionRef` and the session body gain `previousNames` (absent when none); the
  wire form of `session.renamed` changes as above; a new response header
  `Fleet-Name-Moved` and two new error reasons — `stale-name` (the five verbs
  through an old name) and `ambiguous-name` (an old name fitting several live
  sessions, with `candidates`) — are added. All are additive except
  `session.renamed`'s payload, whose `from`/`to` are removed for a fixed-id
  session — see the older-subscriber rule above for why that is safe.
- `rename`'s `202` `RenameAck` no longer reports an id change; its `accepted`
  half is the name change and its `title` half is unchanged (§2.5a).
- The id is stable, so a subscriber that filters by id never re-keys again; a
  client that keys by name updates on `session.renamed`.
- The service, not the driver, owns the name, id minting and the mapping; this is
  new service state, built by #871–#873.
- Fixed ids come behind a setting, off by default, so a session made with it off
  keeps the old behaviour until it closes and the change is rolled out per
  session, not per machine; an id already fixed stays fixed.
- ADR 805 is amended: its driver table has `Rename` as unsupported and did not
  say where the session id comes from.

## What #871–#873 build from this

- #871: tracking earlier names durably for the life of a session; resolving id →
  current name → old name; the `stale-name` refusal for the five verbs; the
  `ambiguous-name` refusal with `candidates`.
- #872: `rename` served by the service on every runtime — the name changes even
  where there is no substrate handle to move — with the runtime's own title set
  where it has one.
- #873: the setting (off by default), the id form, and the minting and mapping.
- The `session.renamed` payload in its fixed form — served by #872 for a runtime
  whose id is already fixed and by #873 for the terminal runtime, while #871
  leaves the event alone — plus `previousNames` and `Fleet-Name-Moved`; the
  create/rename numbering against current names only, the hold binding, and the
  discard of a name history at close.
