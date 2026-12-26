# ADR: a session that asked is told when the other stops without replying

**Issue:** #718
**Status:** decided (design of record; implementation is landing in stages — see
"Status of this landing")

## Context

A session that sends a message and expects an answer is told nothing when the
receiving session stops without replying. The receiver finishes in its own
conversation; the sender stays idle until a person types. The service can see
both sessions, no setting can link a message to its sender or decide when the
turn that took it ended, so the service does it itself and the receiving agent
takes no action. It builds on the request record (#638).

Deciding "the receiving session stopped without replying" needs facts about the
receiver's own turn — did it answer, fail, hit a usage limit, or end with a
helper still running — and only the runtime's driver can read those. The service
never reads a screen for this.

## Decision 1 — turn facts live behind an optional driver interface

`internal/driver/stops.go` adds `StopPoller`, optional the same way
`TurnReader` and `ComposerReader` are: a runtime that keeps no record the
service can read does not implement it, and the service reports the absence
honestly rather than forcing a stub on every driver.

```
StopCheck(ctx, ref) -> {instance, scan} or a reason no turn fact can be told
StopPoll(ctx, ref, instance, []{number, delivery, own, scan})
  -> per entry: waiting | running | finished | failed | usage_limit | unknown
                limited bool, answer {text, truncated} or a noAnswer reason
                scan (the driver's own resumable state, opaque to the service)
```

All helper logic stays inside the driver. On the terminal runtime the signal is
the `Stop` hook's `background_tasks`: a turn that ends with a helper still
running lists it, and each helper that ends starts a further turn whose `Stop`
lists the rest, then nothing. `UserPromptSubmit` is deliberately **not** the
signal: it fires at queue time under a running turn and would send a false
`finished`. A missing `background_tasks` field (an older engine) is `unknown`,
never "nothing running" — unknown is not "none". A driver that cannot tell says
so per call (the `cannot` reason: not started by this service with hooks, hooks
off, no transcript).

### The turn window (plan revision 2)

The facts a driver reads are about one **turn window**: the span of the
receiving session's conversation that can belong to this request. It opens at
the row (on the server runtime, the message) that holds this request's label,
once a model response or an API-error row follows it. Everything below is judged
inside it, so a later, unrelated turn that fails is never reported as this one.

**Which outcome wins.** The newest outcome inside the window decides the state:

| Newest outcome in the window | State | Request |
|---|---|---|
| none yet | `running` | open |
| a usage-limit refusal | `usage_limit` | open |
| any other error | `failed` | closed |
| a model response | `finished`, once the turn ended and no helper runs; until then `running` | closed |

An error counts only while no later model response follows it. Any usage-limit
refusal in the window also sets `limited`, which stays set — so one pass that
sees both the limit and a finished, resumed turn reports **both** notices, usage
limit first.

**Where the window ends.** At the first new turn anything other than the session
itself starts, with two exceptions: while the newest outcome is a usage-limit
refusal the next prompt is the resume, whoever writes it, and the window goes on;
and a window with no outcome yet does not end (an Escape before any output, then
new input, goes on). Where the window closes, the outcome is bounded with it.

**When an answer is kept.** The answer is the last model text inside the window,
kept only when it can be attributed to this sender alone:

| After the message was taken | Window | Answer |
|---|---|---|
| model text, tool calls and results; the session's own helper reports; another `Stop` hook's feedback | goes on | kept |
| usage limit, then the service's resume text or a person's prompt | goes on | kept: the resumed turn's text |
| usage limit, then another session's labelled message | goes on | none |
| a message of the same sender absorbed mid-turn | goes on | kept |
| anyone else's message absorbed mid-turn | goes on | none |
| a hand-over batch without this request; a new turn; an interrupted turn then new input | ends | none |

How the message **arrived** also matters: one that opens a turn is `kept`; one
in a hand-over batch opens the window at its row and its answer is kept only if
every message in the batch is this sender's; one absorbed into a turn already
running is `none` — that turn was working on something else. `none` means the
answer cannot be attributed to this request, and `read_answer` says so; the
`finished` notice is sent all the same. The text is copied into the driver's
`scan` as it is seen, so a later turn cannot change or remove it.

A relaying driver does not implement it: the turn facts belong to the machine
that owns the session. A peer's watch is relayed as a notice, not read.

## Decision 2 — one durable watch per inbound request, at most once per reason

The receiving session's machine keeps `internal/service/stops.go`, one document
(`stops`) holding one watch per inbound request, keyed by
`(handle, origin, request)`:

- The watch is **armed** when the send's outcome was accepted or `unknown`,
  never when it was refused: a refused message was never written, so there is
  nothing to be told about. `expectsReply: false` and replies record no request,
  so they are silent by construction; a notice records none either.
- It is **disarmed** by an accepted reply (the sender got its answer), by a
  final reason, and by the request record expiring.
- Each `(request, reason)` is written durably **before** it is relayed. A
  restart in the middle of a relay reads the notice as pending and sends it
  again rather than losing it; a confirmed notice is never repeated. This is the
  "at most once" the issue asks for, and it survives a restart and a repeated
  relay.

## Decision 3 — the notice is one line, composed wholly by the sender's machine

```
request #3: session <id> on <machine> stopped: finished
```

`<id>` is the id the send named, cleaned as a label is (`driver.LabelName`),
falling back to `unidentified` when it cannot be rendered safely; no other
peer-supplied text is carried. The reason is one of `finished`, `failed`,
`session closed`, `waiting for an answer`, `usage limit`. There is no result
text and no instructions.

| Seen | Reason | Request |
|---|---|---|
| its credential record ended (not a paced relaunch) | `session closed` | closed |
| reads blocked on a prompt, the same on two passes, after the message was taken | `waiting for an answer` | open |
| a usage-limit refusal after taken, or the driver's `limited` | `usage limit` | open |
| driver `finished` / `failed` | `finished` / `failed` | closed |

`finished` means the turn that took the message ended and no helper of that
session is still running. It says nothing about the quality of the work. A
long-lived background command holds `finished` back for as long as it runs;
scheduled wake-ups are not running helpers and do not count.

## Decision 4 — one poll loop, with a per-watch backoff

A loop of the service's own, started after `StartHolds` so a restart never reads
an unreconciled listing as "closed". Each watch has its own due time: short while
its receiver reads working or waiting, doubling on every unchanged pass up to a
ceiling (no turn facts, `unknown`, interrupted, limited and not resumed, parked).
A pass lists only the runtimes that have a due watch, once each. Pending relays
back off the same way. With no armed watch and no pending relay the goroutine
returns; the next send starts it. This is the answer to the loop-cost note in
the plan review: a request that never resumes does not keep a 2 s poll running
for its whole life.

## Decision 5 — the relay, and the sender's machine

Same machine: a direct call. Across a peer: `POST
/v1/machines/{origin}/requests/{request}/stop`, body `{reason}` only, accepted
only from the peer the request was sent to. `grantForVerb` needs a `/stop` case
mapped to send — an unlisted POST reads as read. Unreachable, 5xx or "not
written" is retried with backoff until the record expires (that is "sent on
reconnect"); a bare `404` (no such request, or an older sender machine) and
"sender closed" drop it.

The sender's machine keeps `outbound.Notified[reason]`, set before the send and
cleared only when the receipt is `refused`, so a repeated relay answers `200` and
a crash loses at most that one notice. Delivery goes through `serveSend` with a
`notice` target beside `reply` (a synthetic internal request, as the MCP tool
layer already replays), so it gets the same hold, FIFO order, turn limit, audit,
events, relaunch guard and rename following. The notice is labelled `from` agent
`muster` and carries no reply number.

`ReplyReceipt` gains `notice` (bool) and `noticeReason`, set by the receiver's
machine, so a sender is told a notice cannot come (an older peer leaves them
absent). A session with no turn facts still gets `session closed`.

## Decision 6 — reading the receiver's final answer

`GET /v1/machines/{origin}/requests/{request}/final-message`, and the tool
`read_answer {number, machine?}`. The text is a **snapshot taken when
`finished`/`failed` was detected**, never "the session's latest message" read
later (which could be another conversation). It is bounded (16 KiB, with a
`truncated` flag) and kept on the receiver's machine in its own state document
with a total bound. Before an end it says "not finished". The `sessionGate`
admits it only when the caller's handle equals the outbound record's handle;
across a peer the origin machine is trusted to have made that check, as for a
reply. An answer is kept only when it can be attributed to the asking sender
alone: an answer to another session's message, or to a turn the request was only
absorbed into, is withheld and the `read_answer` reason says so.

## Status of this landing

Design of record. Landing in stages per the plan's order of work:

- **Landed:** the optional `StopPoller` interface with its types
  (`internal/driver/stops.go`); the durable watch store, the notice words and
  the ordered state→reason mapping (`internal/service/stops.go`), wired into the
  service so the document is loaded from and saved to the state directory; the
  loop's in-memory state (per-watch backoff, the total-document size bound, the
  oldest-first relay order); the `ReplyReceipt` `notice`/`noticeReason` fields
  and their copy across a peer hop (`delivery.go`, `internal/service/reply.go`);
  and the origin's at-most-once relay record plus the request numbers one sender
  holds (`internal/service/requests.go`).
- **Not yet landed (needs a real engine or a later step):** the server-runtime
  measurements (step 0); the `StopPoll`/`StopCheck` implementations for the two
  shipped runtimes and their recorded fixtures; the poll loop that reads turn
  facts and relays notices; the peer `/stop` route
  and relay; the `final-message` route and the `read_answer` tool; the
  `F-STOPTASKS` compat check; and the `docs/api.md`, `docs/client-guide.md` and
  `docs/spec/api-http.md` updates.

The terminal runtime's early-`finished` risk is the reason step 0 exists: the
plan's measured signal is `Stop.background_tasks`, and a runtime that cannot
report it is `unknown`, not finished. That measurement needs a real engine and
is not reproduced here.
