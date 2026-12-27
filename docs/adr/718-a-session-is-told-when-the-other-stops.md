# ADR: a session that asked is told when the other stops without replying

**Issue:** #718
**Status:** accepted, implemented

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
`finished`. A missing `background_tasks` field (an older engine) never
reads as "nothing running" — unknown is not "none" — so `finished` is not told
there; `muster compat --claude` fails such an engine (`F-STOPTASKS`). A driver that cannot tell says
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
| a hand-over batch without this request | ends | kept: the text before it; none if a helper was still running |
| a new turn | ends | kept: the text before it; none if a helper was still running |
| an interrupted turn then new input | ends | none |

How the message **arrived** also matters: one that opens a turn is `kept`; one
in a hand-over batch opens the window at its row and its answer is kept only if
every message in the batch is this sender's; one absorbed into a turn already
running is `none` — that turn was working on something else. `none` means the
answer cannot be attributed to this request, and `read_answer` says so; the
`finished` notice is sent all the same. The text is copied into the driver's
`scan` as it is seen, so a later turn cannot change or remove it.

The rules above are one type, `driver.StopWindow`, that both runtimes' readers
feed: what differs between them is only how a message, an answer and a helper look
in their records.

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
an unreconciled listing as "closed". Each watch has its own due time: 2 s while
its receiver is working or has just met a prompt, doubling on every other pass up
to 60 s (no turn facts, `unknown`, interrupted, limited and not resumed, parked,
or at rest with a helper that runs on).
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
layer already replays), so it gets the same hold, FIFO order, audit, events, relaunch guard and rename following. The notice is labelled `from` agent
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

## What the engines were measured to do

Recorded from real engines against a stand-in model, and kept as test data beside
each driver's tests (`testdata/stops`).

**The terminal runtime.** The `Stop` hook lists running shells and sub-agents, and
the end of each starts a turn. An interrupted turn runs no hook, so its request
stays open and a later turn's end closes it, with no answer. A failed request
writes an error row and runs no `Stop`.

**The server runtime, 1.x.** A running sub-task or shell keeps the session busy, so
the status alone says that something runs. A usage limit is retried for as long as
it lasts and shows only in the status, as `retry` with an attempt number; from the
third attempt it is read as a limit. A turn aborted there leaves an empty message
that says nothing of it, which is why the limit is remembered in the watch.

**The server runtime, 2.x.** The session is idle while its background shells and
sub-tasks run. Each is named in the tool call that started it, and its end is a
message of its own that starts a turn. A used-up plan (`provider.quota`) fails at
once and is a usage limit. A plain "too many requests" is retried and said only on
the event stream, so the driver follows the events of a session it is asked about;
a limit that came and went while no follow was open is not told. A server that
stops takes its helpers with it and never writes their end: a helper started
before the server's present run is not running.

## Known limits

- A message that joins a turn already running gets no answer text. The turn's last
  words, handed to one sender, could be words written for another.
- A background command that is left running holds `finished` back. Scheduled
  wake-ups do not count.
- A helper stopped by hand may start no turn: `finished` is then late, never early.
- An interrupted turn reads `failed` on the server runtime and stays open on the
  terminal one.
- A person's prompt right after a usage limit is taken as the resume, even if it
  asks for something else.
- A held message that ends undelivered is not told as a stop; its hold says so.
- A message carried by an external delivery module counts as taken only when the
  runtime's record shows it with the service's first line. This repository has no
  such module to measure.
- A peer's sender is not known to the receiving machine, so two messages of one
  remote session count as two senders'.
- On the terminal runtime the record of what a `Stop` said is the session's own to
  write. It can falsify only what is said of its own helpers.
