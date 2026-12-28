# 828. A change nobody answered is not known

**Status:** accepted (2026-12-28). Takes up the commands that change something, which muster #868 left as they were
when it gave reads of the default server their own rule.

## Context

A multiplexer client hands its output descriptors to the server. Killing the client at its deadline therefore did
not close the pipe the caller was reading, and a change sent to a stopped or wedged server held its caller until the
server ran again. Giving the caller up is the easy half. The answer is the hard one: only a create could say "outcome
unknown", and every other verb turned a failed command into an error that reads as "nothing happened".

A client that was killed had already sent its command. A stopped server runs it once it runs again, and so does the
session it asked for, the key it pressed or the text it pasted.

## Decision

- One rule, in the command runner, for every invocation that may change something. It is judged by how the client
  ended: exited 0 worked; exited with the multiplexer's own words was refused; anything else is unanswered; never
  started is left as it was.
- A change is killed at its deadline as before. What is new is that the wait for the pipe ends half a second later.
- The answer uses what each verb already has: the `unknown` receipt for a delivery, a create's
  `create-outcome-unknown`, and `504` `outcome-unknown`, retryable, for the rest.
- A caller that would have read the answer as "did nothing" is told apart at its own site: the fall-through to the
  default server, the remote-control toggle, a model switch, a paced relaunch's close, the sign-in code.
- A send that got no answer is remembered as stranded, so a resume submits what arrived instead of pasting beside it.

## Rejected

- **Return early from a read of the service's own server too.** It frees the caller to ask again, each killed client
  keeps a place in the stopped server's accept queue, and a full queue answers `no server running`, which that
  server's listing believes: its sessions would read as gone. muster #868 solved this for the default server with a
  cap; the service's own server was left to muster #960, which did the same for it (ADR 960).
- **Leave a change waiting instead of killing it**, as #868 does for a read. The caller's deadline is what this is
  about, and a command left alive holds nothing that a later read could not tell.
- **Answer it as not retryable.** A call that ran out of time is already documented as retryable. The reason tells
  the caller to read the session before repeating it.

## Consequences

- A caller can be answered `outcome-unknown` for a change that later takes effect. It reads the session first.
- A rename that lands late can be undone by the pass that re-asserts names, and a late kill of an ended session loses
  its exit status.
- A verb reads before it changes, so one asked of a server that is already stopped could still wait on that read
  (closed by muster #960, ADR 960).
