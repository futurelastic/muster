# ADR: a session has one sleep time, and its engine is stopped and started around it

**Status:** Accepted, not built.
**Extends:** ADR 421, which parks an idle opencode server by one time for the whole machine.

## Context

An idle session keeps its agent program in memory. In a chat, people write for a few minutes, leave, and come back later. Closing the
session loses its address; keeping it holds hundreds of megabytes for nothing. ADR 421 solved this for one runtime, with one bound per
machine and no less than five minutes.

Three words are used here. The **session** is the conversation: its address, record, permissions and state. The **driver** runs an agent
program and talks to it; `runtime` names the driver. The **engine** is the agent program. Two drivers can run the same engine.

## Decision

1. **One sleep time per session.** `sleepAfter` on a create is a duration (`"5m"`), `"0s"` (sleep as soon as the answer is finished) or
   `"never"`. Absent takes the machine's default, which is `never`. `POST /v1/machines/{machine}/sessions/{id}/sleep` changes it.
2. **Asleep: the engine is stopped and the session stays.** `state.status` reads `idle`. An additive `state.engine` says
   `waking`, `awake` or `asleep`, and since when. A sleeping session is never `dead` or `unknown` and announces no close.
3. **The next message wakes it,** on the same conversation, with the same permissions and sandbox. A read never does.
4. **The clock starts when an answer is finished.** The engine does not sleep during a turn, with a message waiting, with a question or an
   approval open, with a background task the driver can see, or with a terminal attached. If the driver cannot tell, it stays awake.
5. **Sleep and send take the same lock, one per session.** A message is either taken before the sleep starts, which cancels it, or waits
   for the sleep to end and wakes the engine.
6. **An engine is put to sleep by closing its input, not by a signal.** A signal is only for an engine that owes nothing and still does not
   end. An engine that turns out to be working is left to finish.
7. **A driver declares it.** Capability `sleep` says whether sleep is supported. A create that asks a driver for a sleep it cannot do is
   refused `unsupported`. The terminal runtime does not support it in the first version.
8. **The operator sets the bounds** in the service configuration: the default, a shortest and a longest time, and how many engines may be
   awake. At that number the engine that has been quiet longest sleeps first. If all are working, a message is `deferred`.
9. **The service never repeats a turn by itself.** The turn may already have changed something. The caller decides.
10. **Sleep survives a restart of the service.** What was asleep stays asleep.

`FLEET_OPENCODE_IDLE_STOP` stays as the default for opencode sessions until a release note retires it.

## Why closing the input

Measured on Claude Code 2.1.358 over a pipe, macOS, small model, with a message sent just before the engine was stopped:

| How it was stopped | Runs | The message was |
|---|---|---|
| Its input was closed | 4 | answered once, every time |
| A termination signal, 0 to 700 ms after a longer request | 4 | confirmed and in the record, but **never answered** |

A confirmed message is therefore not proof of an answer, and a signal can lose one.

## Rejected

- **Sleep at once, always.** It is only the case `0s`. In a lively chat every message would pay for a start.
- **One time for the whole machine.** A chat and a coding session on one machine need different times.
- **Close and resume the session.** The address changes hands, and the caller has to rebuild what the service already knows.
- **A new status `asleep`.** Every client that reads `idle` as "can take a message" would break, and that is still true.
