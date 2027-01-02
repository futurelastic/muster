# Architecture — how the parts fit and what moves between them

This page is the map. It says which part does what, what calls what at run time,
and what happens, in order, when the service starts and when a message is sent.
It describes the code as it is; the reasoning behind each choice is in
[`spec/session-abstraction.md`](spec/session-abstraction.md) and the
[ADRs](adr/), and the measurements are in [`internals.md`](internals.md).

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="img/muster-architecture-dark.svg">
  <img src="img/muster-architecture-light.svg" alt="How the parts of muster fit together, and how one message travels through them and comes back as an event" width="100%">
</picture>

## 1. The parts

One `muster` process runs per machine. It is one binary with no dependencies
outside the Go standard library.

| Part | Package | What it owns |
|---|---|---|
| Wire and domain types | `.` (package `fleet`) | `SessionSpec`, `Session`, `SessionState`, `DeliveryReceipt`, `Event`, `MachineInfo` and the rest of the vocabulary. Imports nothing under `internal/` |
| The command | `cmd/muster` | `serve` and the operator commands; reads the configuration; builds and wires every other part; owns the listeners and the reload loop |
| Front door and core | `internal/service` | The `/v1` routes, authentication and grants, the audit, create policy, labels, closed-session records, the hold queue, the event hub, relaunch, the closer, the messaging tool, and routing by machine |
| Driver interface | `internal/driver` | The eleven methods every driver has, and the optional interfaces a driver may add |
| Terminal driver | `internal/drivers/tmux` | Its own `tmux` server, one pane per session, reading the screen and typing into it |
| Subprocess driver | `internal/drivers/opencode` | One agent server process per session, spoken to over HTTP and SSE |
| Remote driver | `internal/drivers/remote` | One per peer: every operation becomes a call to the peer's public API |
| Stub driver | `internal/drivers/stub` | Answers "unsupported" to everything; for tests of routing and error mapping |
| Agent pipe-holder | `internal/keeper` | One process per agent server: starts the agent held, holds its pipes, journals both directions, and serves the versioned socket protocol so a turn survives a service restart (#890). Imports no driver |
| State store | `internal/state` | The state directory: one atomic file per concern, one lock |
| File locks | `internal/filelock` | Whole-file advisory locks, used by the state directory and by the keeper's one-lock-per-agent-home rule (#890, #507) |
| Shared by drivers | `internal/sandbox`, `sessionenv`, `sessioncred`, `grant`, `agentdef`, `compat`, `delivery` | The sandbox, the session's environment and credential, the provider sign-in, agent definitions, compat checks, delivery modules |
| Shared by the service | `internal/peerkey`, `machinelist`, `humanproof`, `createpolicy`, `telemetry` | Signed peer requests, the signed machine list, proof that a person asked, the operator's create policy, timings |

The dependency runs one way: `cmd/muster` → `internal/service` → `internal/driver`
← the drivers. The service never imports a driver; the command hands each driver
to the service's registry at start-up.

## 2. Who may call, and as whom

Every route is authenticated. A request is resolved to one identity, tried in
this order:

1. **A session's own token** — only where the operator has turned per-session
   credentials on. It opens a short allow-list of routes: list sessions and send.
2. **A signed request** — a peer, or a client enrolled with a public key. The
   signature covers the method, path, body digest, target, time and a nonce.
3. **A bearer token** matched against the principal table. Each principal holds
   named grants; every grant defaults to denied.
4. **The single shared token**, when there is no principal table. It can read;
   it can change sessions only if the operator set `FLEET_ALLOW_MUTATIONS`, and
   relay to a peer only with `FLEET_ALLOW_RELAY`.

A change aimed at another machine needs the relay grant here. That machine then
checks the verb's own grant against what it grants the relaying machine, not the
caller. With a principal table, every mutation is logged with the principal, the
grant used and what happened; a denial is logged too. Input is also recorded in
a durable input audit: a `pending` row before the driver is called, the outcome
after.

## 3. The path of one message

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant S as Service
    participant D as Driver
    participant A as Agent session
    C->>S: POST …/sessions/{id}/input
    S->>S: authenticate, check the grant
    S->>S: stamp the sender, write the audit row (pending)
    S->>D: Send
    D->>A: terminal path, module lane, or a call to the agent's server
    D-->>S: delivery receipt (outcome)
    S-->>C: receipt, audit row finished
    A->>A: runs a turn
    D->>S: observes the change (screen and transcript, or status API)
    S-->>C: event on GET /v1/events, with a cursor
```

What each step is in the code:

- **Stamp the sender.** Text from another session arrives headed with who sent
  it. Text that carries a valid proof from a named person arrives as that
  person's own turn (`internal/humanproof`).
- **Send.** The service resolves the driver from the machine and the session's
  runtime and calls `Send`. The driver, not the service, picks the path.
- **The terminal path** takes the session's composer lock, checks that the
  composer can receive, pastes, confirms the paste landed, submits, and confirms
  from the transcript or the screen. Text sent down one path and left
  unconfirmed is never sent again down another.
- **The receipt** carries an outcome. Accepted: `submitted`, `queued`,
  `delivered`, `deferred`. Not written: `refused`, `stalled`, `ended`. Not
  verifiable: `unknown`.
- **Deferred** is the hold queue. When a session cannot take text yet, the
  service keeps it and a loop retries the head of that session's queue, in
  order. A hold expires after 24 hours by default. An attempt that was
  interrupted ends `unknown` and is never sent again.
- **Observing.** The terminal driver classifies the screen and corrects it from
  the agent's own transcript and process records; its states are `inferred`.
  The subprocess driver reads a status API; its states are `observed`.
- **Events.** One subscription per driver is shared by every subscriber. The
  hub stamps a cursor and an epoch, keeps a window in memory, and sends an
  announced resync when a cursor is too old or the epoch changed.

## 4. Start-up, in order

`muster serve` does this, and refuses to start rather than guess:

1. Reads the configuration and refuses a service with no credential.
2. Takes the lock on the state directory (one service per directory) and opens
   the store.
3. Builds the service, which reloads labels, closed-session history, the input
   audit, peer keys, open requests, holds, relaunch runs and the event cursor.
4. Builds the primary driver for `FLEET_RUNTIME` and registers it. The terminal
   driver is the default; on Windows the default is none.
5. Starts the optional subprocess runtime if it is enabled. A missing binary is
   reported as unavailable; it does not stop the service.
6. Resolves the peers — from the environment, the config file or the signed
   machine list — and builds one remote driver per peer. No peer has to be
   reachable.
7. Builds the principal table and the routes.
8. Takes a baseline of the sessions that exist and refuses session changes.
9. **Opens the listeners.** From here the service answers reads.
10. In the background: reconciles what it recorded against what is running,
    restores delivery lanes, starts delivery modules, then accepts changes,
    continues unfinished relaunch runs and sweeps.

On a stop signal it marks the run as ended on purpose, stops relaunches, closes
the listeners, stops the modules and the optional runtime, and writes the exact
event cursor. Terminal sessions keep running: `tmux` owns them, and the next
start finds them again.

## 5. What is kept on the machine

Everything durable is in the state directory, one file per concern, each written
atomically. With no state directory the service runs from memory only.

| Kept | Used for |
|---|---|
| Event cursor and epoch | A subscriber can resume after a restart, or is told to resync |
| Labels, closed-session history, exit screens | What a session was, after it is gone (14 days by default) |
| Holds and open requests | Text waiting for a session; replies that still have somewhere to go |
| Input audit | What was sent to which session, by whom, with what outcome |
| Idempotency keys and driver session records | A repeated create returns the same session; sessions are found again after a restart |
| Quota blocks | A usage limit is one fact per credential, not one per session |
| Relaunch runs | An unfinished run continues after a restart |
| Peer keys, session-credential hashes | Who a signed request or a session token belongs to. Tokens themselves are not stored |

Not kept: the in-memory event window, list snapshots, timings, and environment
values a caller supplied for one create.

Only principals, peers and the contents of the machine list reload while the
service runs. A change to any other configuration key is refused until restart.

## 6. Background work

| Loop | Runs | Does |
|---|---|---|
| Hold loop | while a hold is open | Retries the head of each session's queue |
| Strand loop | while text is stranded | Finishes text the service itself left unsubmitted |
| Relaunch loop | while a run is open | Closes and recreates sessions in batches that grow while clean; skips a session that is working, asking, or has unsent text |
| Closer | while a session is marked for it | Closes sessions labelled as done or idle |
| Event pumps | one per driver subscription | Feed the hub, with backoff |
| Reload | always | Picks up principals, peers and the machine list |
| Listener retry | always | Re-opens an address that could not be bound |
| Sign-in refresher and usage poller | with the subprocess runtime and a state directory | Renew the provider sign-in; read plan usage |
| Down-peer probe | per unreachable peer | Fails calls fast, probes health with backoff, clears on any answer |

## 7. The driver interface

Eleven methods: `Create`, `Close`, `Rename`; `State`, `List`; `Send`, `Discard`,
`Interrupt`; `Respond`; `Subscribe`; `Capabilities`. Everything else is an
optional interface the service discovers by asking — reading a record or the
composer, sending raw keys, changing the model, reporting credentials, reviving
a session after a restart. A driver that lacks one makes the route answer
"unsupported"; a client reads `GET /v1/runtimes` and does less.

**Terminal driver.** The service's own `tmux` server, named from the state
directory, with one pane per session running a login shell that starts the
agent CLI. The agent's process does not see the multiplexer's environment
variables, so a command in a pane has no path to the server. Sessions on the
default server are still read until it is empty. Create wraps only the agent in
the sandbox; the shell and `tmux` stay outside.

**Subprocess driver.** One agent server per session, each with its own port,
generated credential, process group and directories, and an environment that is
built rather than inherited. With a state directory, a clean stop leaves the
servers running and the next start adopts them.

**Remote driver.** One per peer. It learns what the peer can do from the peer's
own routes, signs its requests with this machine's key, and names the original
caller. It subscribes to the peer's local events only, so an event travels one
hop and cannot loop. After three failed calls it answers `unreachable` at once
and probes until the peer is back.

## 8. Platforms

| | macOS | Linux | Windows |
|---|---|---|---|
| Terminal driver | yes | yes | no ([ADR 303](adr/303-windows-ships-without-an-interactive-terminal-driver.md)) |
| Subprocess driver | yes | yes | yes |
| Remote driver | yes | yes | yes |
| Sandbox | `sandbox-exec` | Landlock and seccomp, kernel 6.12 or newer | no |
| Memory limits, session slice | no | yes | no |

The sandbox is offered only after the host passes a self-test. Network is `open`
or `closed`; closed leaves loopback reachable on macOS, where the machine's own
network addresses count as loopback, and nothing reachable on Linux.
