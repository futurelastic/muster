# 749: a waiting message joins the next turn, and never starts one

## Context

Every send starts a turn in an idle session. For news that need not be acted on now — a build finished,
a neighbour changed something — the turn is pure cost, and a session woken often enough spends a usage
limit on reading notices. A sender needs a way to say: tell it the next time it is doing something anyway.

Holds (ADR 588) already keep a message and deliver it later, but they deliver it by sending it, which
starts a turn.

## Decision

`turn: "next"` on a send. The service keeps the message and answers `deferred`; the session's runtime
delivers it inside a turn something else starts.

- **A queue of its own**, with the rules of a hold and a document of its own in the state directory. It
  therefore never holds back an ordinary send, and a build that does not know the field never loads one and
  releases it as a send.
- **The driver delivers, the service keeps.** `driver.NextTurnDeliverer` is optional. A runtime without it
  is refused; nothing is turned into an ordinary send.
- **Files between the service and whoever delivers** (`internal/nextturn`): a message is waiting, taken or
  done, and every step is a rename. Withdrawing a waiting one is final; a taken one can only end. A
  withdrawal renames the file away before removing it, so that it and a take are decided by the same step.
  A listing can miss a file that is being renamed, so a queued message also has a mark that never moves:
  one that is marked and found nowhere is neither reported as never written nor queued a second time.
  A withdrawal takes the mark off before that rename and puts it back if the rename fails, so a service
  that stops in between leaves a message that is withdrawn or one it queues again (muster #864).
- **A relaying machine sends the choice on only to a peer whose health says it carries it.** The same
  check covers a session's `GET …/holds` across a relay: an older peer would hand it every caller's list.
- **A session's own credential may read `…/holds`** (this widens ADR 637's list by one read). A sender
  has to be able to learn that its message expired, and the sender is usually a session. The list shows
  the caller's own sends and never their text, and numbers them among themselves only; from a relay the
  owner does not trust, a session is shown none, because the holds of every session behind it are kept
  under one name.
- **The queue is bounded.** At most 50 messages or 256 KiB wait for one session, of which one sender has
  at most half, so that no sender can shut the others out; and one sender has at most 100 messages or
  512 KiB across sessions. A send past a bound is refused, naming it.
- **A message is kept for one run of a session.** A later session under the same name is not given it.
- **A rename is not an end.** A pass that finds no session under a name checks, before ending anything,
  whether this service is renaming it or has moved the message, and for a numbered message what its
  handle resolves to.
- **A message nobody can be asked about still expires.** A runtime that is not configured any more keeps no
  place in anybody's queue.
- **A close takes messages back before the runtime closes**, while it still knows which were already
  handed over: those end `unknown`, the rest `ended`. A paced relaunch (muster #714) carries what was not
  handed over to the run it starts, keeping its reply number where the relaunch moved the session's
  request records (muster #766) and with a new one where it did not; if the session does not come back
  they end `ended`.
- **A waiting message does not keep a session open.** Auto-close (muster #607) does not ask about it: it
  starts nothing, so it is not work the session still has. It ends `ended`, which the sender can read.

### The terminal runtime (`claude-code`)

#### Which role the text arrives in

The words are another session's, so the role the model is given them in matters. Measured on version
2.1.358 against a stand-in model endpoint, reading the request the engine sends:

| How a hook hands the text over | Role the model receives |
|---|---|
| `UserPromptSubmit` added context | `system` on the newer models measured, `user` on two older ones |
| `UserPromptSubmit` plain standard output | `system` |
| `PreToolUse`, `PostToolUse`, `PostToolBatch` added context | `system` |
| `PostToolUse` `decision: block`, or exit 2 | `system` |
| an `async` or `asyncRewake` hook | `system` |
| `Stop` added context | `system` |
| `Stop` `decision: block` | `user`, and a second copy as `system` |
| **`Stop` exit 2** | **`user` only**, on every model measured |
| `PostToolUse` replacing the tool's result | `user`, inside that tool's result |
| `UserPromptSubmit` replacing the prompt | the model never receives it |

Settings that switch off experimental request features changed none of these. An interactive session gave
the same transcript rows as a print-mode one. A newer build that hands a `Stop` hook's text over in another
role fails `muster compat --claude`, check `F-HOOKROLE`.

So the handover is a `Stop` hook that exits 2, and nothing else. Replacing a tool's result also gives
`user`, but puts other senders' words where the model reads what its own tool said.

#### How it works

The session is started with `SessionStart` and `Stop` hooks that run this service's binary with the
session's directory. `SessionStart` records that the hooks run and writes the conversation identifier
the runtime reported, in the session's own box (muster #1020). At the end of a turn the `Stop` hook
takes what waits, writes it to standard error and exits 2; the engine gives it to the model as a `user`
message, inside its own words saying that what a hook relays is data, and the turn goes on for one more
step. Nothing is typed.

#### The directory belongs to the start command

The hooks carry their directory's path from the moment the start is asked, on the command line or in the
status line's settings file, and keep it for the session's whole life. So the directory is one more of a
session's private directories (muster #755): it is made under the create's own id, and it is found through
the command the session was started with, never through the name the session has now.

- **A session's directory is the one its start command gives it**: the settings file under that id, ending
  an argument. A path that only mentions the id keeps the directory and gives the session nothing.
- **A rename moves nothing**, through this service or behind it. A message with a reply number follows the
  session to its new name, where the directory still is. One without is looked for under the old name, and
  ends `ended`, or `unknown` when it was staged and cannot be taken back.
- **A kept message names its run**, not only its directory: an id is given out again once its directories
  are gone, so the directory holds a token of the run it was made for.
- **A start that got no answer** may still arrive (muster #757), and no start command names it until it
  does. The attempt records its id with the idempotency key, and the sweep leaves that id while the key is
  pending and no hook has run there. A retry that starts is another create, with a directory of its own.
- **A directory that still holds something** when its session is gone is kept for the service to read, for
  48 hours counted from when its run was marked over, and is given nothing more.
- **Start commands that cannot be read are no answer**: the session is not taken to be gone, and is not
  refused as one without the hook.

- **Once a turn.** A turn that a handover keeps going is left to end, so no sender can keep a session
  running by sending more. What did not fit, or arrived meanwhile, waits for the next turn.
- **The hook's exit status is its own.** The binary exits 10 when it has something to hand over, and only
  that becomes 2. A crash, or a binary that has moved, is 0.
- **One batch is capped** at 10,000 characters, 9,300 for one message. The engine takes far more; the cap
  keeps one delivery a small part of the context.
- **The batch says whose words are whose.** It opens by saying the text is relayed, not the user's and not
  the system's. Each message then opens with a line holding the batch's marker and its number; the marker
  is made after the messages were written and is removed from their text, so no body can open one.
- **What proves arrival** is two rows after the point the batch was made: the one the engine writes for a
  `Stop` hook's text (`user`, marked `isMeta`, opening `Stop hook feedback:`), and after it a response of
  the model's own. A marker quoted anywhere else proves nothing, and neither does the row the engine
  writes for a failed request. A batch with a row and no response is in the conversation: it is not handed
  over again, and is delivered when a later turn answers, or ends `unknown`. A batch with no row by the
  next turn is offered once more, then `unknown`.

#### What was measured about the end of a turn

Version 2.1.358, against a stand-in model endpoint.

| The turn | `Stop` runs | What becomes of a waiting message |
|---|---|---|
| ends normally | yes | handed over |
| ends on a refusal, an API error or a usage limit | no | stays waiting |
| is interrupted from the keyboard | no | stays waiting |
| the request **after** the handover fails | already ran | in the conversation; the next turn carries it, as `user`; reported when that turn answers |
| another `Stop` hook answers `continue: false` | yes | the same |

The person's own `Stop` hooks and a create's still run and keep their own result: both sets of text arrive.
A hook that runs on the extra step sees `stop_hook_active`, as it would after any hook that kept the turn
going.

#### What a sandboxed session may write

The session's directory has two levels. The service keeps the run's token and the launch settings at the top,
which a sandbox grants to read; the files that carry messages are in `box/`, the only part it may write.
The service treats `box/` as hostile: it reaches it only through a root that no link can leave, takes only
regular files, opens nothing in a way that can wait, reads and lists no more than a bound, and reads the
transcript the service resolves itself, not one a file names.

Not used: the runtime's peer-message route (removed in #600); typing into the composer, which starts a
turn when idle and mixes with a person's draft; channel notifications, which start a turn.

### `opencode`

The message is recorded as a user message that starts no turn: `noReply: true` on 1.x, `resume: false` on
2.x. It is posted just before a prompt this service sends, and as soon as the session is seen busy with a
turn something else started. It is not posted to an idle session, where it could no longer be cancelled.

Measured on 1.19.6 and 2.6.6, against a stand-in model endpoint:

- Posted to an idle session: no model request. The next prompt's request carries it.
- Posted while a tool runs: the running turn's next request carries it; no new turn.
- Posted on 2.6.6 while the model is streaming: one more model step inside the same execution.

Not measured: the streaming case on 1.19.6 (the build would not complete a second turn on the measuring
machine, with or without such a post).

### The whole path, after it was built

- Terminal runtime 2.1.358, through the built service and its HTTP API on a scratch multiplexer server,
  against a stand-in model endpoint: nothing is written to an idle session; an ordinary send goes at once
  and the request at the end of its turn carries the waiting message as `user`; the same after a service
  restart and after a paced relaunch; a cancelled message never reaches the model; a close ends one
  `ended`. A message with a reply number still reached the model as `user` after its
  session was renamed on the multiplexer itself, one without ended `ended`, and a new session under the old
  name kept a directory of its own.
- The terminal runtime's hook inside the Linux sandbox (`FLEET_TMUX_INTEGRATION=1`): it is handed what
  waits, and the session can write neither the directory's run token nor its settings, nor read another
  session's box.
- `opencode` 1.19.6 and 2.6.6, at the driver (`FLEET_OPENCODE_INTEGRATION=1`): nothing is posted to an
  idle session, the next prompt carries it, and a running tool call reads it.

Expiry and the relay to a peer are covered by tests with stand-in drivers, not by these runs.

## Consequences

- A session started before this, or not by this service, cannot take a waiting message on the terminal
  runtime until it is started again through it. It is refused with that reason.
- The terminal runtime's hooks must be allowed to run. A session whose settings switch hooks off never
  reports them, and is refused.
- On the terminal runtime a waiting message is read at the **end** of a turn, not while it runs, and
  costs that turn one more model step.
- On the terminal runtime the engine shows the handover on the session's screen as a `Stop` hook reporting
  a problem, with the text. The batch's first words say it is not an error. It is not typed input.
- A message offered to a session that then ends, with no proof either way, is `unknown`.

## Alternatives rejected

- **Added context from the hooks a turn already runs** (`UserPromptSubmit`, `PostToolUse`), which is what
  was first built. It reaches the newer models as `system`: another session's words with more weight than
  the person's own.
- **Release a hold only when the session is working.** A send into a working session is queued by the
  runtime and becomes a turn of its own after this one, which is what the caller asked to avoid.
- **One queue with a flag.** An older build would read the file and release the message as a send.
- **A directory found by the session's name, moved at a rename and reused by a retry**, which is what was
  built before muster #755. A sweep could retire or remove a live renamed session's directory, and a
  rename made outside the service left it behind.
- **Deliver on the next ordinary send by joining the texts.** A turn a person starts at the terminal would
  miss it, and the sender's label could no longer be told from the other sender's text.
