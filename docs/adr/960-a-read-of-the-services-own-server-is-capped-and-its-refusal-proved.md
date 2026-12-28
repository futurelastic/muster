# 960. A read of the service's own server is capped, and its refusal proved

**Status:** accepted (2026-12-28). Takes up what ADR 828 left: a read of the service's own server, and a change
the default server refuses.

## Context

A read of the service's own server, run as its own process, had no bound on the wait for its output: a stopped
server holds that pipe, so the caller came back only once the server ran again. Every verb reads before it changes.

Giving the caller up at its deadline is not enough on its own. A killed client keeps its place in the stopped
server's accept queue, and on macOS a full queue answers `no server running on <path>`, which a listing believes:
every session on the machine would read as gone. The same words refused a change, and a `close` then read as no
such session.

## Decision

- Reads of the service's own server go through the gate reads of the default server have (muster #868): the caller
  leaves at its deadline, the client is left waiting, and at most eight wait at once. Its gate is its own, so a
  stopped default server does not use up its places.
- Nothing is refused early there because a read has been abandoned. This server carries every session, so a read
  waits for a place until its own deadline.
- A screen capture takes no place. A killed one hands back what it had printed, which the listing uses; it is
  killed at its deadline and gives up on the pipe half a second later.
- A `no server running` refusal, of a read or of a change, on either server, is believed only when the server is
  shown to be gone. An unproven read is `unreachable`; an unproven change is `outcome-unknown`.

## Rejected

- **Kill at the deadline, prove the refusal, no cap.** The answers would be right and the queue would fill, and a
  full queue also refuses the commands a person types.
- **One gate for both servers.** A stopped default server would hold the places the service's own reads need.
- **Refuse new reads once one is abandoned**, as for the default server. One slow client would make the whole
  machine unreachable.

## Consequences

- At most eight reads of the own server run at once, where there was no limit. A ninth waits, within its deadline.
- A client that never returns while its server is healthy keeps its place until the service stops; eight of them
  would leave the machine unreadable until a restart. Before, each was killed at its deadline.
- Captures and changes that are killed still take places in a stopped server's queue. That no longer changes an
  answer.
- Not covered: on multiplexer 3.6a a stopped server dies on resume when the command channel has closed a client
  that dialled it while stopped (muster #982). The reads decided here do not cause it and do not prevent it.
- Not covered: the service's doctor probe of a server still believes the refusal. What a create does on macOS
  when a full queue refuses its `new-session` was not measured.
