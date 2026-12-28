# 890 — a keeper process holds an agent's pipes and journal

Status: **accepted, built** (muster #890, first child of the #805 work). The
code is `internal/keeper/`. This record is not specific to one agent protocol,
so #901 (one agent server or one per session) can cite it.

## Context

A restart is how every change reaches a machine. The native opencode driver
keeps turns running across one; an agent on standard input and output does not,
because it exits when whoever holds the pipe does. The service's units already
leave what it started running when it stops, so a small process that holds the
pipe survives — and a driver that holds the pipe itself would end every running
turn at every update, and would be a second supervisor to keep in step
([ADR 805](805-one-runtime-for-agents-that-speak-the-agent-client-protocol.md)
§ 3).

The keeper is that process: a subcommand of the service's own binary, one per
**agent server**, that starts an agent, holds its standard input and output, and
writes every line in both directions to a journal before forwarding it. It knows
line boundaries, bytes, a journal and a socket, and nothing of what a line
means.

It serves two drivers — the Agent Client Protocol one and the Codex one (#899) —
which both speak JSON-RPC, one message a line, on standard input and output. So
nothing here may depend on either, and it lives outside both drivers' folders.
`internal/keeper` imports no driver (proved by a test).

## The frozen surface

A keeper outlives updates of its own binary: a build meets keepers and files an
earlier or later build made. Every later build must honour all of the following.

1. **The wire protocol** (§ 3). In `hello`, the names `k` and `protocols` and
   their meanings never change.
2. **The lock.** File `keeper.lock` in the keeper directory, taken with
   whole-file `flock(2)` — another kind of lock would not see it.
3. **The socket path.** `<state>/k/<first 16 hex of SHA-256 of the keeper
   directory's cleaned absolute path>.s`, mode 0600 in a 0700 folder outside
   every session grant. A reader takes the path from `run.json`; nothing may
   guess it. About 103 bytes are allowed on macOS and 107 on Linux; a longer
   path is refused by name (`socket-path-too-long`), never moved elsewhere. A
   folder that others can enter is refused (`start-failed`).
4. **`run.json`**, replaced atomically:
   `{"v":1,"boot","run","socket","keeper":{"pid","started"},"agent":{"pid","started","pgrp"}|null,"exit":{"code"|"signal"}|null}`,
   and, only from a keeper that is a reaper (§ 5), `"tree":"clear"|"lost"`.
   **Only ever added to:** no later version renames, removes or changes a field,
   so any build can read any `run.json` well enough to stop the keeper and check
   the agent. Both `started` values are the process start time of § 5: they are
   compared, never read as a time.
5. **The journal's format** (§ 6): segments and a floor file, each carrying its
   version.

The exact bytes of every version 1 message, record and file are in
`internal/keeper/testdata/v1/`, and a test compares them.

The keeper's `hello` carries a snapshot; nothing about a `send` is decided from
it. The start spec (§ 1) and the exec spec are **not** frozen: starter and
keeper are the same build at that moment.

## 1. Who starts what

`muster __keeper` is dispatched in `main` right after the sandbox launcher,
before any configuration is read. The service starts it with `keeper.Start`:

- in a session of its own (`setsid`), in the folder `/`, with an environment that
  holds a system `PATH` and nothing of the service's, and placed in the session
  slice where there is one. If the placed start ends without an answer, it is
  started once more without the slice, as the subprocess driver does; a refusal is
  an answer and is not retried;
- the start spec (argv with the driver's sandbox prefix, environment, folder,
  limits, masks, socket path) goes over the keeper's **standard input**, never
  argv or disk;
- the keeper answers one line on standard output: `{"ready":true}`, or a refusal
  with a code (`held`, `agent-not-gone`, `socket-path-too-long`, `journal`,
  `journal-newer`, `start-failed`) and, for a person, the reason. A keeper that
  does not answer within 60 s is ended.

The service that started a keeper collects it when it ends; after a restart of the
service the system does.

Order inside the keeper: take the lock → confirm an earlier agent is gone (§ 5)
→ check the journal's version, then repair its tail → where the driver asked for it,
become the reaper of what the agent will start (§ 5) → write `run.json` → listen
→ start the agent **held** → record its pid and start time in `run.json` and the
journal → release it → answer ready. Listening before the agent starts is what
makes `ready` a promise a service can act on.

*Held:* the child is `muster __keeper-exec`. It reads the exec spec from an
inherited pipe (fd 3), then waits for one byte on a second pipe (fd 4) and only
then execs the real argv; if the release pipe closes first, it exits without
running the program. Pid and start time do not change across the exec, so no
agent ever runs that no file names. The agent gets exactly the environment and the
folder the driver named (`/` when it named none) and a group of its own; no signal
is ignored in it because the keeper takes no notice of one. Its program and its
folder are absolute paths.

## 2. What belongs to what: one session or several

The unit is a **keeper directory**, exactly one per agent home. The driver
chooses it; the keeper only receives a path.

| | One server per session | One server shared by sessions |
|---|---|---|
| Keeper directory | inside the session's directory | inside the account's directory |
| Lock | that session's agent | that account's agent; a second session **attaches through the driver**, never starts a keeper |
| Journal | **is** the sessions' record; never trimmed by the driver | a transport log. The driver knows which thread a line is for, copies it to that session's own record, then sends `trim` |
| Size limit | per session | per agent server; per-session limits are on the driver's own records |
| Close one session | stop the keeper, delete the directory | close the thread, copy what is left, `trim`, wait for `trimmed`, delete the record; the last one stops the keeper |

The protocol has **no session field**, and `trim` is in version 1. So #901's
answer changes which directory a driver passes and whether it calls `trim`, and
no message.

## 3. Socket protocol version 1

A unix stream socket, mode 0600, in a 0700 folder outside every session grant.

**One encoding for wire and disk:** a JSON head on one line ending in LF. If the
head has `n`, a body of `n` raw bytes (`n`+`r` for a `send` that also carries a
recorded form) follows, then one LF. No field other than `n` and `r` ever gives
a length, so a message nobody knows can still be skipped. An agent's line is
always raw body bytes, never JSON inside JSON, and never holds its ending LF. A
number that is 0, an empty text and a null are left out of a head, with two
exceptions: `r` is written as `0` for an empty recorded form, because leaving it
out means "record the line", and an exit `code` is written as `0`. One body is at
most 128 MiB and one head on the wire 4 MiB.

**Handshake.** The keeper speaks first:
`{"k":"hello","protocols":[1],"run","pid","build","agent","first","last","exited"}`.
The service answers `attach` with the highest common version. With none in
common it does not attach: it stops the keeper by signal (§ 5), which needs no
protocol, and the driver resumes the session. `first` is the oldest sequence kept,
`last` the newest, and `exited` is this run's exit, never an earlier run's.

| Service → keeper | Meaning |
|---|---|
| `attach {protocol, from}` | the first and only message allowed before attaching. `from` is the first sequence wanted, at most `last`+1; `0` asks for everything, and a `drop` stands for what is gone |
| `send {id, n, r, mask}` | the line, then the `r` bytes to record in its place (`r` absent: record the line). `id` is the driver's, never empty and never reused within one keeper directory |
| `trim {through}` | the service has its own copy up to here (§ 6) |
| `stop {graceMs}` | close the agent's input, wait half of the grace, terminate its group, wait the other half, kill it; record the exit; end. `0` is the start spec's grace (5 s) |

| Keeper → service | Meaning |
|---|---|
| `attached {last, writing}` | the answer to a valid `attach`. `last`: newest sequence at the cut-off. `writing`: the `in` record whose outcome is not yet in the journal, or null |
| journal records, exactly as on disk | `start`, `in`, `sent`, `fail`, `out`, `cut`, `exit` (§ 6) |
| `drop {through, trimmed, lines, bytes}` | stands for records that are gone (§ 6) |
| `live {last}` | everything kept has been sent; what follows is new |
| `result {id, error}` | a `send` is **refused**: nothing is recorded and nothing ever will be. `bad-line` (the line or its form holds a LF), `too-large` (either is over the line limit), `busy`, `journal`, `mask`, `closed` (the agent has ended or is being stopped), `unknown` |
| `trimmed {through, error}` | the trim is done, or `journal` |
| `status {blocked}` | the journal cannot be written, or can again. A connection that attaches while it cannot is told so right after `attached`. Its place among the records is not promised: a line recorded once the disk is back can come before `blocked: false` (muster #962) |
| `stderr {n}` | the masked tail of standard error, at most 4 KiB, right after the `exit` record; never on disk |
| `bye {reason}` | `replaced`, `bad-cursor`, `bad-message`, `stopping`. After `stopping` everything in the journal has been sent, unless the service did not read it within 2 s |

Unknown fields are ignored. An unknown message is ignored by the service; the
keeper answers one that has an `id` with `result … unknown`. An unknown error
code means refused. **Anything unsafe to ignore is a new version**, and a keeper
offers every version it speaks, so an older service after a rollback still
attaches.

## 4. Secrets: the driver supplies them, the keeper only compares bytes

- **The recorded form.** For a line that holds secrets (a tool server's
  environment or headers), the driver, which built the line, also builds the
  copy with names only and sends both. The journal gets the copy, the agent gets
  the line.
- **Masks.** `mask: [{name, value}]` on that `send`, and in the start spec for
  the agent's own environment. The keeper holds the values in memory for the
  run, registers a send's masks before it records or writes that line, and
  replaces each value of **8 bytes or more** with `[secret:NAME]` in every later
  line, both ways, before writing it. That includes the recorded form: a later
  line's form that repeats an earlier line's secret is masked too. Values that
  overlap are replaced as one, under the name of the longest, so none leaves a
  part.
- **Replacement comes before any cut.** For `cut` and the standard-error tail
  the keeper holds at least 4 KiB plus the longest mask, replaces, then cuts. The
  last bytes it holds (for the tail, the first), one fewer than the longest mask,
  may be a part of a value whose rest is not there to be recognised; they are left
  out. So no part of a value is left at an edge, and either can be shorter than
  4 KiB.
- A value with a quote or backslash is spelled differently inside JSON: the
  driver passes that spelling as a second mask under the same name.
- **Fails closed:** a recorded form that still contains one of the send's values
  of 8 bytes or more is refused `mask`, with nothing written or forwarded.
- **Limits.** Another encoding of a value is not recognised, and values under
  8 bytes are protected by the recorded form only — replacing `1` everywhere
  would break an ordinary line.
- The service reads the agent's lines *from the journal*, so it receives the
  masked form too.

## 5. Lock, and a keeper that dies

- The lock's platform code lives in `internal/filelock`, used by both the keeper
  and the state directory; the state directory's behaviour and wording do not
  change.
- **When a keeper dies, nobody holds the lock.** A free lock proves only that no
  keeper runs, **not** that the agent is gone. The next keeper takes the lock
  and settles that first, from `run.json`:

| Found | Done |
|---|---|
| another boot, or no process with that pid and an empty group | gone; go on |
| the pid with the same start time | stop the group, wait, go on; still there: refuse `agent-not-gone` |
| the pid with **another** start time | the id was reused: signal nothing; go on |
| the leader gone, the group not empty | stop it only if every member is this user's and started no earlier than the agent; else refuse |
| it cannot be told: `run.json` does not parse, or a start time is missing or cannot be read | refuse `agent-not-gone` |

- A process that has ended and was not collected yet counts as gone everywhere
  here: it runs nothing. **On Linux its state alone does not say that** (muster #925): a
  process whose main thread has ended reads `Z` while its other threads run, so it is gone
  only when no second thread is counted. The group is asked with SIGTERM, given 5 s, then
  killed.
- **Boot id:** Linux `/proc/sys/kernel/random/boot_id`; macOS
  `kern.bootsessionuuid` (`syscall.Sysctl`), not the boot time, which moves when
  the clock is corrected. **Start time:** Linux `/proc/<pid>/stat` field 22;
  macOS `ps -o lstart=` run with `TZ=UTC` and `LC_ALL=C`, stored as RFC 3339.
  Both are frozen as part of `run.json`.
- An agent normally exits by itself when its pipe closes; this covers one that
  does not. Processes that left the group stay the drivers' job (their stray
  sweeps, as in #763), unless the driver asked for the reaper.
- **The reaper** (`StartOptions.Reap`, Linux only, muster #917; elsewhere `Start`
  answers unsupported). The keeper makes itself the parent of last resort of all its
  agent starts (`PR_SET_CHILD_SUBREAPER`) and collects every child. When the agent has
  ended, by itself or by a stop, the keeper ends the rest before it records the exit:
  SIGTERM for up to 2 s, then SIGKILL for up to 3 s, each process by its own id and only
  while its start time matches, whatever its state: to signal one that has ended is
  harmless. **The proof is the kernel's answer that no child is
  left**; the process list only says whom to signal.
- `tree` in `run.json` is that proof. `clear`: nothing that was started in this directory
  in this boot still runs. It is there before an agent exists, is taken out when one is
  started, and comes back with the exit. `lost`: an earlier run here, in this boot, was
  not shown to have ended with all it started, so no later one can say `clear`. Absent:
  not shown. `keeper.Cleared(dir)` reads it: true for `clear`, for another boot and for a
  directory where no keeper wrote a `run.json`; a file that cannot be read is an error and
  not a "no". A driver that confines its agent can rely on it, because a confined process
  cannot leave the tree; one that does not cannot (an agent may ask another service to
  start something).
- `End` starts a short keeper to settle an agent whose keeper died. That one is no reaper
  and never writes `clear`. It is not started where `Cleared` is already true.
- **A keeper that starts late** (muster #925). A free lock does not say that none is on its
  way: the service that started one can end before it takes the lock, and the next service
  then finds a directory where nothing ran. So a keeper that reaps, the one `End`
  starts, and one whose directory is the caller's to make (`StartOptions.CallersDir`, on every
  system, muster #906) **does not make its own directory**: if it is gone, the keeper refuses
  `start-failed` and starts no agent. `keeper.Hold(dir)` is `End` that comes back with the
  lock taken; the driver judges the directory, and `Retire` then takes its name away in one
  step (a rename to `<dir>.ended`, which the driver removes). A late keeper finds the lock
  held or no directory. One that opened the lock file before that and locked it after sees
  that the file has lost its name, and refuses too. Rejected: removing the directory under
  the lock, file by file: once the lock file has gone and the directory has not, a late
  keeper makes a new one and locks that.
- `keeper.Stop(dir)` uses `stop` when it can attach. With no common version, no
  socket, or no effect it signals the keeper, only if boot, pid **and** start time
  match `run.json`. It returns nil once the lock is free, and an error if that does
  not happen; at once when `run.json` may not be read, so that the caller can repair it.
- `Stop` ends a running keeper and its agent. It does **not** settle an agent whose
  keeper died; the next `Start` on the directory does. So a driver that finds a
  session's keeper gone must not delete the directory on the strength of `Stop`
  alone: `run.json` is what names the agent.
- The keeper on SIGTERM does what `stop` does. SIGHUP and SIGPIPE do nothing to it.

## 6. Journal

**Files.** `<dir>/journal/<first seq>.j`, owner-only segments of about 8 MiB,
each opening with the line `{"journal":1}`; and `<dir>/journal/floor`. A
record's head has `k`, `s` (sequence), `t` (time) and, with a body, `n` and `c`
(CRC-32 of the body). The sequence never restarts in a directory and has no hole
above the floor. A file is named by the sequence its first record had when the file
was made; a rewrite (below) keeps the name, so the first record in it can be a later
one.

**The files are the journal.** The keeper remembers one small entry per segment and
reads records from the files when a service wants them, so its memory does not grow
with the journal (*Measured*, below).

| Record | Holds |
|---|---|
| `start {run, agent, build}` | a new keeper run, one record |
| `in {id}` + body | the recorded form of a line about to be written to the agent |
| `sent {of}` | the whole line of `in` number `of` was accepted by the agent's input pipe. It is not proof the agent read it |
| `fail {of, error}` | that line was not wholly written, and why |
| `out` + body | a line from the agent. What an agent wrote without a last LF before it ended is a line too |
| `cut {size}` + body | an oversize line (default over 32 MiB): read to its end without being held, recorded as its size and at most its first 4 KiB. A line *to* the agent over the limit is refused |
| `exit {code or signal}` | the last record of a run, after every line the agent wrote. Also in `run.json`, so it outlives a trim |

A process the agent leaves behind can hold its output open for ever. Once the agent
itself has ended, the keeper reads what was already in the pipe and no more.

**Versions.** A v1 reader ignores unknown fields, skips unknown record kinds and
keeps their bytes through a rewrite. A change unsafe to ignore is version 2. A
build that meets a higher version writes, trims and deletes nothing: `start` is
refused `journal-newer`, `OpenJournal` errors the same, `Stop` still works (it
needs only `run.json` and the lock). Rolling forward restores the session. So a
new version is read by one release before any release writes it.

**Order: journal, then forward**, both ways. No fsync per line: what a power cut
can lose, the agent did not survive either. A segment is synced when it is closed,
before the next one is made, so only the newest can be damaged by that. The newest
is cut at its **first** bad record at the next open, with whatever follows it; a bad
record anywhere else, or a segment missing from the middle, is refused `journal`. An
open with nothing to repair writes nothing.

**`drop` is not a record.** It has no sequence number. The floor file holds
`{"journal":1,"through","trimmed","lines","bytes"}`: everything up to `through`
is gone (it only grows); `trimmed` is the highest the service itself trimmed (by
trimming it has accounted for everything up to there, an earlier `drop`
included); `lines` and `bytes` count, cumulatively, what the **bound**
discarded: its `in`, `out` and `cut` records and the size of their bodies. A connection is sent `drop` only when the record it is due next is at
or below `through`: at attach, or mid-stream when the bound overtakes a slow
reader. One `drop` stands for all of it and the stream goes on at `through`+1,
so any number of drops read as one. If `through` ≤ `trimmed`, the reader lost
nothing it did not take; otherwise the records after the later of its cursor and
`trimmed`, up to `through`, are lost.

**Bound** (default 128 MiB): whole oldest segments go, before a record that would
not fit is written. The segment being written is never one of them, so a journal
can pass the bound by at most that segment. The keeper cannot know where a turn
begins, so the *driver* skips to the next whole turn.

**`trim {through: T}` guarantees:** when `trimmed` arrives, no file under the
keeper directory holds a byte of any record numbered T or lower. Segments wholly
covered are deleted; the one partly covered, **the open one included**, is
rewritten without those records (new file, sync, rename over the old one) and
appending goes on in the new one. The rest is copied byte for byte, and no other
segment is touched. It costs at most one segment's copy. T above `last` is `bye
bad-cursor` and trims nothing; T at or below the floor is answered at once; a
connection lost before `trimmed` just sends it again. It is a promise about
files, not about erased disk blocks.

**Crash safety.** The floor file is replaced first, then files are deleted or
rewritten; the next open finishes the work and removes leftover temporary files.
The next sequence is one above the higher of the floor and the newest record, so
an emptied journal does not restart the count. A floor file that cannot be written
deletes nothing. A trim that failed half way is answered `trimmed … journal` and can
be sent again.

**The journal cannot be written** (disk full): nothing unrecorded is forwarded.
An agent's line is held, the agent is not read, `status` is sent and the write
retried; a `send` is refused `journal` when its turn comes; an outcome that cannot
be recorded yet stays `writing` until it can. A write that got half way is taken
back and uses up no sequence number. The keeper finds out by itself when the disk
takes writes again. `stop` still works: it goes on trying to record the exit for 3 s
and then ends without it. A keeper whose agent has ended and whose directory was
deleted ends without it at once: that write can never succeed. While the agent still
runs, deleting the directory ends nothing, so a driver stops the keeper first.

After an exit the keeper stays up to 30 s for a service that has not yet been
sent the `exit`, and ends as soon as one has. Limits come in the start spec, so changing a default is not a
protocol change.

## 7. Attach, handover and replay

- The sender to a connection always reads **from the journal**, old records
  first, then new ones as they are written. So there is no gap between replay
  and live, no queue that grows, and a slow or absent service never slows the
  agent. Nothing but that sender writes to the connection, so nothing else waits
  for a service to read. When 64 answers wait for a service that does not read
  them, its own messages are left unread until it does.
- **Connecting changes nothing.** Any connection gets `hello`. Until it sends a
  valid `attach` it can do nothing else: any other message, a protocol not
  offered or a cursor out of range ends *that* connection only. Unattached
  connections are closed after 10 s, and there are at most 16 of them.
- **A valid `attach` is the only cut-off.** In one step under the keeper's state
  lock: the old connection is no longer read (`bye replaced`), its waiting lines
  are discarded, and `last` and `writing` are taken. A line is taken from the queue
  and recorded in one step under the same lock, and a message still in the old
  connection's buffer is looked at under it and dropped. So a line is in the journal
  up to `last` or never will be. A disconnect alone discards nothing.
- **The journal cannot tell a session-load replay from ordinary agent output.**
  A `session/load` makes the agent resend its history; the keeper records every
  line, so that replay **is** in the journal. A driver that drives a load sees the
  request and its answer, so it must not **serve** that replay a second time from
  the journal (muster #895).
- **Writing to the agent** has its own goroutine: one line in progress, up to 16
  waiting and no more bytes among them than one line may hold, then `busy`. **Waiting lines are not in the journal.** When a line's
  turn comes, the keeper appends `in` under the same state lock — so a line is
  either recorded before a cut-off or dropped by it — writes the line, then
  appends `sent` or `fail`. The `in` order is therefore the order the agent got
  them. An agent that stops reading cannot block `stop`.
- **What a new connection knows** about each id the service had sent (the driver
  records an id before sending it):

| In the journal | Meaning |
|---|---|
| no `in` with the id up to `attached.last`, and the journal is complete back to the driver's cursor | it never reached the agent and never will |
| `in`, then `sent` | written |
| `in`, then `fail` | not wholly written, with the reason |
| `in` is `attached.writing` | still being written; its `sent` or `fail` follows on this connection |
| `in` with neither, and the keeper that wrote it is gone | cannot be told: the `unknown` of ADR 805 § 5 |
| a `drop` covers the id's sequence | cannot be told: the records are gone, so an `in` may have been among them |

- The driver keeps its own cursor **and the `run` id it belonged to**. If a
  `drop` shows records lost (§ 6), its state is unknown and it stops and
  resumes; it must also not trust a saved cursor alone when `run.json`'s `run`
  has changed, because the lost tail's sequence numbers were reused.

## 8. What the drivers get

`Start`, `Attach` (`Send`, `Next`, `Trim`, `Stop`), `Stop(dir)`, `Inspect(dir)`
(alive, ended with its exit, or gone; an error when it cannot be told; alive only while the process runs **and** holds
the lock, because a killed keeper's lock is free a moment before its process is gone, muster #961) and
`OpenJournal(dir)`, which reads without a keeper, applies the floor the same way and
returns what a `drop` would say with the records it kept. `ReadJournal(dir, from, to, each)` (muster #931) reads the
records between two numbers one at a time, also while the keeper writes, and returns the number up to which records are
gone; a record that is not finished is left out. `internal/keeper` imports no driver.
A `Send` has a limit on its write (5 s, or what the driver names): a line longer than the socket's buffer is written
only as fast as the keeper reads it. A `Send` that fails ends the connection, because part of the line may be on it,
and a keeper takes no line it has only part of (muster #942).
Linux and macOS; on Windows it compiles and `Start` answers unsupported.

## Decisions the plan review asked to settle in this record

- **A short secret value is not refused.** The `mask` refusal in § 4 applies
  only to values of 8 bytes or more, the same limit as the replacement — a
  recorded form is not searched for a `1`, or a tool server with `DEBUG=1` would
  be refused every time. A send whose only masks are shorter than 8 bytes goes
  through, protected by the recorded form alone.
- **"No `in` means it never reached the agent" holds only where the journal is
  complete** back to the driver's cursor. § 7 adds the `drop` row: where records
  were discarded, the outcome cannot be told, and no driver may send a prompt
  twice on the strength of a missing `in`.
- **A power cut.** Segments are synced when closed, and the newest is cut at its
  first bad record; a bad record anywhere else is refused `journal` rather than
  silently dropped. The driver that saved a
  cursor saves the `run` id with it (§ 7).

## Limits

- **The reaper proves nothing for a keeper that died**: what its agent started then
  belongs to the system, and nothing finds it for certain. It is `lost` until the next
  boot.
- **Masks** miss a value re-encoded (base64, escaped), and values under 8 bytes
  are covered by the recorded form only.
- **Section 5, last row:** if the agent's group emptied, its number went to a
  new group and that group's leader has also gone, the unrelated members pass the
  test and are stopped. It needs pid reuse within one boot.
- **The two size defaults (32 MiB a line, 128 MiB a session) are estimates**, not
  frozen; #893 should measure a long session. The line limit can be set to 64 MiB
  at most, because a line and its recorded form share one body.
- **Frequent trims** each copy up to one segment; a driver that trims after every
  turn pays that, unmeasured.
- **The sandbox** must refuse the socket and the journal folder from inside a
  session; #896 proves it here.
- **Updates.** A keeper outlives an update of its own binary — it is the first
  process here that does. The documented installs rename the new file into place,
  which is safe. **Overwriting the running binary's file in place is not**:
  roll out the way the install does.

## Measured

On Linux, the released form of the binary (no race detector), resident memory of one
keeper: 15 MB idle with an empty journal, of which 3 MB is its own and the rest the
binary's shared pages; 22 MB after 160 MB of 4 KB lines had gone through it, with the
journal at its 128 MiB bound; 22 MB after replaying those 121 MiB to a second service.

**How large the journal of a long session grows** (muster #897): one `acp` session with the
`opencode` profile (1.19.6, Linux x64) over 60 turns, each answered with 2,000 characters
in pieces of four, every third one after a shell call. A stand-in model server set the
pieces, so that the count is the agent's and the keeper's own and not one model's.

| Turns | Journal |
|---|---|
| start only | 8 KB |
| 1 | 165 KB |
| 10 | 1.6 MB |
| 60 | 9.6 MB (30,000 text updates, 20 tool calls) |

About 160 KB a turn, growing in a straight line. Each text update is a journal line of
about 230 bytes whatever it carries, so the size follows how finely a model streams more
than how much it says. At this rate the 128 MiB bound holds about 800 turns; past it the
oldest whole segment of an `acp` session's record goes.

## Not verified

- **Survival under the real service units.** The tests kill a service process;
  survival under the systemd and launchd units is shown when a driver uses this
  (#897).
- **A disk that is really full, and a power cut.** The tests take away the right to
  create files from a running keeper, make a write fail half way, stop a trim at each
  of its steps, and damage the files.
- **macOS** has its own process identity (`kern.bootsessionuuid`, `ps -o lstart=`)
  and socket path limit. They are exercised only by the keeper step of the macOS CI
  workflow (`.github/workflows/ci-macos.yml`), which a branch push may get no runner
  for; the hand-off of a change here says which run showed it. A start time there is
  to the second, so an id given to another process within the same second as the agent
  started would be taken for the agent.

## Rejected

A session field in the protocol (the keeper would have to parse, or be told
after the fact); JSON-escaped lines (changes bytes, costs size); masks alone
(short values) or the recorded form alone (echoes); an environment marker to
find a lost agent (macOS hides it for some programs; the held start needs none);
the agent inheriting the lock; a token on the socket; one keeper for all agents;
a `drop` as a numbered record (a later drop would have to rewrite it); a `trim`
that only hides records (a closed session's bytes would stay); recording waiting
lines on arrival (the journal would claim lines the agent never got); refusing a
newer `run.json` (a rolled-back build could not stop the keeper); the service
holding the pipes itself (ADR 805 § 3).
