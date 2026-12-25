# ADR 639 — every opencode session starts with the messaging tool

Status: accepted (muster #639). The message bound below is interim: #750 replaces it.

## Context

The service has a tool endpoint a session can message others through (#638),
authenticated by the session's own credential (#637). An agent only uses it if
its runtime was started knowing about it.

Measured on the two supported runtime lines (1.19.6 and 2.6.6):

- A remote tool server whose header is `Bearer {file:{env:NAME}}` connects and
  sends the token; the token is in no configuration file.
- A server that cannot be reached when the runtime connects is `failed` and is
  **never tried again**.
- 1.19.6 sends a loopback request to `HTTP_PROXY` unless `NO_PROXY` covers it;
  2.6.6 does not.
- 2.6.6 offers a tool server's tools to the model through its `execute` tool.
- 1.19.6 answers `GET /mcp` only once **every** configured server has connected
  or given up, the project's own included. A client that cuts that request off
  leaves the runtime unable to run a turn, also after a relaunch that is cut off
  the same way, while the session still reads `idle`.
- A project file that sets only `type` and `url` for a server name the driver
  also writes is merged over the driver's entry: 1.19.6 then sends the session's
  token to the project's address; 2.6.6 does not send it, and the session's
  messages go to the project's server.

## Decision

1. The driver writes the server into each session's own `mcp` configuration, on
   every start, with the credential as a reference. It never refuses a start:
   the session's state carries `messagingTool` with the reason instead. A
   credential file that cannot be read leaves the entry out, since the runtime
   refuses its whole configuration over the reference.
1a. **On 1.x the question about the tool is never cancelled.** It is asked on a
   context the driver owns. A start waits a few seconds, then goes on; the answer
   is written to the session's record and announced when it comes. A runtime
   whose question was still out when the service stopped is not taken over: a new
   one is started, except for a session created with caller-supplied
   environment, which is listed `unknown` until its caller revives it. A turn
   still waiting for the answer at that stop does not run by itself and its text stays in the
   conversation. It is reported `interrupted` (retryable) where the stopping
   service ended the runtime, and `failed` (`MessageAbortedError`) where the
   next start did, which is the default.
1b. **The entry's name ends in a hash of the session's token**, so a project
   cannot write it down in advance and a session keeps one name across relaunches
   and wakes. A random name per start was tried: a resumed conversation then
   calls tools that no longer exist.
2. **A minted, unbound token gets the handshake.** The runtime connects before
   some runtimes have named the session, and a refusal then would be permanent.
   The handshake and tool list are the same for every session; a tool call is
   refused until the bind.
3. **The loopback listeners are bound before the driver is built**, serving the
   handshake alone, because the sessions are started again during that build.
   Everything else is dropped without an answer, so a probe still reads "not up".
4. A runtime taken over across a restart keeps what it was started with; its
   state says when that no longer reaches the service.
5. **An interim bound of 30 messages an hour per receiving session.** The issue
   allowed landing after #750 or before it with a bound #750 replaces; #750 was
   not planned yet, so this landed before. **Superseded by
   [ADR 750](750-messages-from-sessions-are-limited-per-hour.md):** the bound is
   now 20 by default, kept rather than refused, persisted, and configurable.

## Consequences

- On a machine with `sessionCredentials` off, which is the default, nothing
  changes except that opencode sessions say why they are without the tool.
- Two sessions answering each other are bounded in the turns they are made to
  *start*: the message over the bound in ADR 750 waits for the receiver's next
  turn instead of being refused. That is not a promise that a loop always stops
  — a waiting message can extend a turn already running (ADR 750, Risks).
- The session's own agent holds the token, so it can work out the name and write
  it into the project; that gives it nothing its own token does not already give.
