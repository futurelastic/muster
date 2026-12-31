# ADR: Claude Code gets a second driver, over a pipe

**Status:** Accepted, not built. Off by default in the release that introduces it.
**Builds on:** ADR 890 (the keeper). **Needed by:** the ADR on engine sleep.

## Context

Claude Code runs in a terminal today, and much of its state is read from the screen. That is right for a person who opens the session. A chat
or a program needs no screen, and an engine that sleeps and wakes often should start without one. Claude Code can also
read and write JSON lines over a pipe, and says there when it took a message and when an answer is finished.

## Decision

1. **A second runtime, `claude-code-pipe`,** beside `claude-code-tmux`. A create chooses it; the default does not change.
2. **`GET /v1/runtimes` gains `engine`** on every row (`claude-code` for both). A client groups engines by it and stops reading the runtime's name.
3. **One process per awake engine, held by the keeper,** so a restart of the service does not end a running turn. The process is started on
   a new conversation or an existing one and reads messages until its input is closed.
4. **Delivery is confirmed.** A message is `delivered` when the engine repeats it back. One sent during an answer joins that answer.
5. **The end of a turn is the engine's own `result`,** never a quiet stream. The record is read from the conversation file, as for the terminal runtime.
6. **Each turn is accounted for:** start, end, outcome, a named reason when it was lost or stopped, and usage. Two limits apply, one for the whole
   turn and one for silence. A running tool is not silence.
7. **The same sandbox, accounts and settings as the terminal runtime.** The operator's hooks run. A create may give a closed list of allowed tools.
8. **No questions in the first version.** What would need an approval is refused, and the turn says so. The capability says it cannot respond.
9. **Tools before the first message.** After a start, the message waits until the tool servers the session was created with have connected or
   failed, up to a bound. The state names any that are missing.
10. **One writer per conversation.** Both runtimes share the conversation file, so a conversation open in one is refused in the other.
11. **No terminal to attach to.** The attach hint says so.

## Measured

Claude Code 2.1.358, macOS, small model, short conversations. Linux is not measured.

| Question | Result |
|---|---|
| Keeper: start, stop, start again in the same folder | 6 starts, no failure; ready in 0.05 to 0.10 s, stopped in 0.7 to 0.8 s |
| Service gone in the middle of a tool call, a new one attaches | The turn went on and its answer was read |
| Sandbox with an open network | A read outside the granted folders was refused; a write in the session's folder worked |
| Operator's hook | It ran and blocked the command |
| Background task | Announced when it starts and ends; the engine opens a new turn by itself when it ends |
| Input closed while a background task runs | The engine stayed until the task ended and answered |
| Answer from a sleeping engine, compared with an awake one | About 1.4 s and 0.8 s, with a full agent definition |
| Tool servers at the first message after a start | Local ones connected; 3 of 7 (remote) still connecting |

One wake of six in the sandbox took 6 s instead of about 1.2 s, cause unknown. A long conversation was not tried.

## Rejected

- **A process for each message.** An engine that is awake answers sooner and can take a message during an answer. `sleepAfter: "0s"` still gives this where it is wanted.
- **Replacing the terminal runtime.** People open, watch and take over those sessions.
- **One driver for every engine's one-shot command.** Other engines lose their conversation or approvals there; each has a protocol of its own.
- **Guessing the end of an answer from silence.** A long tool call is silent too.
