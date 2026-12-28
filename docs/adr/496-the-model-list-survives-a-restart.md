# ADR: the model list survives a restart, and the service reads the catalogue when it starts

**Issue:** #496
**Status:** decided — the owner's direction (2026-11-17): this service is the only component that starts a
runtime, so it stores and serves the runtime's facts; clients store only what people choose. The issue left
how to this plan; the choices below are the implementing session's and are reversible.
**Amended by #999** (below): the service now also reads the catalogue on a daily schedule.

## Context

`GET /v1/runtimes` lists the models a create on the opencode runtime would accept, from the last catalogue
read (ADR 400). That read lived only in memory and only a create made one, so every restart — every update —
put the row back at `source: "none"` until somebody created a session through the API. A client that offers
no picker for a runtime with no list never made that create. Measured: after an update that relaunched six
sessions, the row still read `none` more than an hour later; one create filled it; a second machine showed
the same gap after its own restart.

## Decision

- **Every usable read is kept** in the state directory (`opencode/catalog.json`: ids, the runtime's own
  default per provider, the time). It is written by the one function that records a read (`noteCatalog`),
  under the lock that guards the in-memory copy, so the file always says what the memory says. It sits beside
  the session records and the session directories and in neither, because the sweeps of those two read every
  entry as a session's.
- **At start-up the stored read is the list** until a read of this run replaces it. It is served as the same
  `source: "runtime"`, with its **original** `readAt`, plus an additive `stored: true`. A new `source` value
  was rejected for the reason the issue gives: the set is open on read and an unknown source reads as `none`,
  which is the bug. `stored` is omitted when false, so a client that never heard of it sees what it always saw.
- **The policy is applied when the list is built, not when it is stored** (`within`, the one filter ADR 400
  names). The file holds the runtime's raw answer, so a policy narrowed across a restart narrows the stored
  list, and widened again restores it; nothing is lost from the file by a narrower policy.
- **The service reads the catalogue once it is up**, in the background: from a relaunched session's server
  when one is running, else from one short-lived server of its own started like a create with no agent and
  no model (the same credentials a create would have), with no session on it, so no prompt and no spend. It
  is stopped as soon as it has answered, and Shutdown ends the read and waits for it. Sessions that are
  parked are never started for it. Background, so a slow runtime cannot hold the service's start, and the
  stored list is already being served meanwhile.
- **The read settles**: it asks again until two answers agree (or the settle window ends), because a server
  that has only just started can answer with the list built into its binary before it has fetched a newer
  one (#384). A create keeps its own settle, which exists for a different question.
- **A start-up read that lists no model replaces nothing that lists some** ("a restart never empties a runtime
  that had a list"). Where nothing was held, a positive empty answer is recorded, as a create's is. The
  create-time check, which reads for itself, stays the authority and refuses a model the runtime no longer has.
- **A stored read always yields to a fresh one**, whatever its time says: it is another run's clock, and a
  clock that was ahead must not hold the list for ever.
- **A file that cannot be used** — not readable, not JSON, another version, an id that is not
  `provider/model`, no time, over 4 MiB — reads as `none`, one notice is logged, and the next read replaces
  it. It is never an error. A write that fails is logged once when it starts failing and once when it stops,
  and never fails the read that was made.
- **With no state directory** nothing is stored and nothing is read at start-up (as for every other thing the
  driver does at a start); the list is as it was before this change.

## Rejected

- *A new `source` such as `"stored"`*: reads as `none` to every client that predates it.
- *Reading at start-up before the service is up*: holds the start behind a runtime that may be slow, to
  produce a list the stored one already gave.
- *Asking a parked session's server*: it has none, and starting it to ask would undo the park.
- *Expiring the stored list*: ADR 400's reason holds — a picker that vanishes on an idle machine is worse
  than a dated one, and `readAt` is honest.
- *Writing the file only when the ids change*: the time would go stale, and `readAt` is what lets a client
  show an honest age.

## Consequences

- ADR 400's two *Rejected* items "a probe server" and "a persisted file" are reversed, for one read at
  start-up and not a timer.
- A peer's row carries `stored` through unchanged (the row is passed through as a value); the peer's
  `readAt` stays on the peer's clock.

## Amendment (#999): a list is at most a day old

**Status:** decided — the owner's contract on #996 (2026-12-29) is that a list is at most a day old. It
replaces "one read at start-up and not a timer".

**Why one read is not enough, and why reading again is not either.** Two machines with the same provider listed
371 and 366 models, 72 of the first not on the second, with a `readAt` hours old. A read says when a server was
asked, not how old the catalogue it answered from is. Measured on 1.19.6 and 2.6.6, against a catalogue
served by the test:

| | 1.19.6 | 2.6.6 |
|---|---|---|
| Where the catalogue is kept | `$XDG_CACHE_HOME/opencode/models*.json` | its database, under `$XDG_DATA_HOME` |
| When it is fetched | at start, then hourly | on the first request that needs it, then repeatedly |
| What a failed fetch leaves | no file | no stored row |
| A running server's list after a fetch | **unchanged**: built once | picks the new one up |
| A server with an empty directory asked before the fetch ends | the list compiled into the binary, for as long as it runs | the list compiled into the binary, until the fetch ends |

Every server the driver starts has its own cache and data directory (ADR 280), so the service user's own
catalogue file is read by none of them: its age says nothing about this list.

**Decision.**

- **A refresh is a server of the service's own on an empty directory**, read only after the runtime has shown
  that it fetched: the models file (1.x), the stored row (2.x). No evidence in 45 s is a failed refresh, and
  the list held stays. On 1.x nothing is asked about models before the file is there.
- **Schedule:** at start-up, then 12 h after a refresh that worked and 1 h after one that failed, judged on the
  wall clock so that time asleep counts (`internal/refresh`, for any driver that has to do the same).
- **The fetched 1.x file is kept** (`opencode/catalog-source/`) and copied into the directory of every server
  started or relaunched, with the time it was fetched, so a create accepts what the list shows. Nothing is
  written where a link stands in a session's directory.
- **A create's read does not put the list back:** where a refreshed list is held, an answer that lists one of
  its providers and leaves out a model it has for it is older, and is not recorded.
- **`catalog.json` also holds** when the catalogue was fetched and when a refresh last failed; `muster doctor`
  row `runtime.opencode.models` warns past 48 hours.
- **An operator's own catalogue** (`OPENCODE_MODELS_PATH`, or `OPENCODE_DISABLE_MODELS_FETCH`, in
  `sessionEnv`) is read as it is: there is no fetch to wait for.

**Rejected.** *`opencode models --refresh`*: 1.x only, and it exits 0 when the fetch failed. *Asking a
session's server*: its list is fixed on 1.x. *Disposing a running server's instance*: it disturbs the
session. *The service fetching the catalogue itself*: a second copy of two formats and two addresses.

**Limits.** The list is what a create with no environment of its own is offered: a provider reachable only
with a key one create carried drops out at the next refresh. A 1.x session already running keeps the models it started with, and its own server refuses a turn
naming a newer one. A model removed upstream stays listed until the next refresh. The evidence on 2.x is a
key in the runtime's database: a version that stores it otherwise reads as a failed refresh, never as fresh.
The *Decision* above that a relaunched session's server is asked at start-up now holds only where no refresh
worked and no list is held.
