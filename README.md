# muster

**One API for every coding-agent session you are running — on every machine you
are running them on.**

Go, standard library only, no dependencies. MIT.

You have coding agents running in terminals. Probably several. Possibly on more
than one machine. Right now the only way to know what any of them is doing is to
look at it, and the only way to answer one is to walk over to it.

`muster` is a machine-local service that **owns** those sessions and puts
them behind an HTTP API — list them, read what state each one is in, send one an
instruction, answer the permission dialog one is stuck on. Peer instances
federate, so a session on the machine in the other room is one call away and
looks exactly like a local one.

The goal is any agent engine behind that one API. **Claude Code** and
**opencode** run today; **Codex** and **DeepSeek Harness** are work in
progress (WIP) — see [Engines](#engines).

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/img/muster-architecture-dark.svg">
  <img src="docs/img/muster-architecture-light.svg" alt="How the parts of muster fit together, and how one message travels through them and comes back as an event" width="100%">
</picture>

*A session driver is an interface. The remote peer is just another driver —
which is why federation cost nothing to add.*

---

## How the parts fit together

One `muster` process runs per machine. Reading the figure from the top:

| Part | What it does | Where |
|---|---|---|
| **Callers** | A client with a bearer token or a signing key, a session acting as itself through the messaging tool, or a peer `muster` with a signed request | — |
| **Front door** | The `/v1` HTTP API. Every route is authenticated; a principal holds grants per verb; the text of every input is recorded before the driver is called | `internal/service` |
| **Service core** | Session create policy, labels and closed-session records · input, with a queue that holds text a session cannot take yet · the event hub · paced relaunch and automatic close · the registry of drivers by runtime and by machine | `internal/service` |
| **Drivers** | One interface, eleven methods. A terminal driver (Claude Code), a subprocess driver (opencode), and a remote driver that turns a peer into one more runtime | `internal/driver`, `internal/drivers/*` |
| **What a driver runs** | Its own `tmux` server with one Claude Code pane per session · one opencode server process per session · a peer's public API | outside the process |
| **Kept on the machine** | A state directory with one atomic file per concern, the configuration, and one provider sign-in that only the service renews | `internal/state`, `internal/grant` |

**The path of one message.** A client posts text to a session. The service
authenticates the caller and checks the grant, stamps who is asking, and writes
the audit row as `pending`. The driver takes the session's composer lock and
picks a path: the terminal (paste, confirm it landed, submit, confirm from the
transcript), an optional delivery module, or a call to the agent's own server.
The receipt says what happened, never just "sent". If the session cannot take
the text yet, the service holds it and writes it itself later, in order. When
the agent's turn changes the session's state, the driver observes it, the event
hub stamps a cursor on it, and every subscriber of `GET /v1/events` hears it.

The same walk, with the start-up order, the files in the state directory and the
background loops, is [`docs/architecture.md`](docs/architecture.md).

---

## What problem this actually solves

A fleet of coding agents needs two separable things: something that decides
**what work should happen**, and something that knows **how a session is
actually run and where**. Most implementations fuse them — the supervisor shells
out to a terminal multiplexer, scrapes the screen to guess what the agent is
doing, and is thereby permanently bound to one runtime on one host. (Survey of
comparable projects, and what that split buys: [`docs/positioning.md`](docs/positioning.md).)

`muster` is the second half, extracted. Supervisors become clients.

Three properties fall out of that one decision:

- **Runtime independence.** A driver is an interface, not a hardcoded
  subprocess. Three exist today: a terminal multiplexer driving Claude Code,
  opencode spawned as a subprocess and spoken to over HTTP, and a peer service
  on another machine.
- **Machine-to-machine is free.** A remote peer is *just another driver*. There
  was no separate federation feature to build.
- **Churn is contained.** When a runtime changes underneath you, the damage
  lands on one driver instead of everywhere.

That last one matters more than it looks. The value of the abstraction does not
depend on any particular runtime being good; it is what makes betting on one
affordable.

## What it will never own

Version control state, worktrees, issue trackers, work claims, planning, or any
judgement about whether work is finished.

> **muster knows a session has a working directory.
> It does not know what a worktree is.**

A fleet layer that learns what an issue is has become a second supervisor, and
now two components believe they are in charge. Every field in this API is tested
against that sentence.

What that means for a consumer — a dashboard that claims issues, spawns sessions
and merges branches, say — is that the dependency runs one way:

- **Work vocabulary is layered above, never pushed down.** A consumer that needs
  repositories, issues, claims, worktrees, locks or leases keeps them itself. The
  only places its vocabulary can appear here are opaque, caller-supplied fields —
  a session's `labels`, set at create or changed later — which the service bounds
  in size, carries and returns without interpreting.
- **Consumers feature-detect and degrade.** What a machine can do is read, not
  assumed: `GET /v1/runtimes` says which runtimes are wired, and `build` on
  `GET /v1/machines` says which version answers. A consumer that finds a
  capability missing does less, rather than failing.
- **This service never calls a consumer back.** It opens connections to its own
  runtimes and its peers, and, where the operator has linked a provider
  sign-in, to that provider to renew it. A consumer that wants to hear about
  change subscribes to `GET /v1/events`; nothing here holds a consumer's address.

---

## The parts that are unusual

Most tools in this space manage sessions on one laptop, for one vendor's agent,
behind a TUI. These are the properties that turned out to be rare — all of them
consequences of taking failure seriously. Each is worked through, with its state
and delivery diagrams, in [`docs/unusual-parts.md`](docs/unusual-parts.md); the
survey behind "rare" is [`docs/positioning.md`](docs/positioning.md).

- **A session has a state, not a pulse.** Finished, out of quota, died on an
  error and holding unsent text all look like a quiet terminal; here they are
  different states (`starting`, `working`, `waiting_input`, `idle`,
  `quota_blocked`, `dead`, `unknown`), each saying whether it was `observed` or
  `inferred`.
- **Sending a prompt is not fire-and-forget.** A send returns a receipt with an
  outcome. `submitted`, `queued` and `delivered` mean the text was accepted;
  `deferred` means it was accepted and the service holds it, then writes it
  itself, in order, when the session can take it; `refused`, `stalled` and
  `ended` mean nothing was written and say why; `unknown` means the outcome
  could not be verified, and a retry never resubmits a human's text. The full
  list is in [`docs/api.md`](docs/api.md).
- **A session blocked on a dialog can be answered remotely** — by option index,
  carrying a nonce so the answer cannot land on a question that changed.
- **Every route is authenticated.** No unauthenticated mode, loopback bind by
  default, named principals with per-verb grants. With a principal table every
  mutation is logged with who made it and what happened; the text of every
  input is recorded either way.
- **A session can act as itself.** Where the operator turns it on, each session
  gets its own credential, limited to listing sessions and sending a message,
  and a messaging tool on loopback. A message from another session arrives
  marked with who sent it, and a reply finds its way back.

---

## What is in it today

| Area | What you get |
|---|---|
| Sessions | Create (idempotent), list across machines, read state, rename, label, close; a record of every closed session, kept 14 days by default |
| Input | Send with a receipt, a hold queue per session, a message that waits for the session's next turn, discard and interrupt, raw keys for a screen nothing classifies |
| Dialogs | The question, its options and a nonce in the session's state; answer by index |
| Events | Server-sent events with a cursor, an epoch, retention and an announced resync; a long-poll watch for the list |
| Records | A session's turns and its full record, read through the API |
| Runtimes | Which are wired and what each can do; change a session's model or effort; a paced relaunch of every session on a runtime |
| Credentials | Link an API key or a provider sign-in for the subprocess runtime, through the API; a machine-declared session environment |
| Safety | A sandbox around the agent (macOS and Linux), a create policy the operator sets, folder-trust answers limited to configured roots |
| Federation | Peers by address or by an owner-signed machine list; requests between machines signed with a per-machine key |
| Operations | `GET /v1/openapi.json` (every route of the running build), `GET /v1/metrics` (JSON or Prometheus text), `muster doctor`, `muster compat`, a per-user service unit |

## Engines

| Engine | Driver | State |
|---|---|---|
| Claude Code | Terminal (`tmux`) | supported |
| opencode 1.19.6 and 2.6.6 | Subprocess | supported |
| Codex | A driver of its own ([ADR 901](docs/adr/901-codex-runs-on-a-driver-of-its-own-with-one-sign-in-per-session.md)) | **WIP**: on Linux and macOS accounts can be signed in, and a session is created, takes messages, asks for approvals, is stopped, comes back when its server ended and is closed, its usage and the plan's limits are reported, and its record and turns can be read; the proof against a real server is still open ([#899](https://github.com/futurelastic/muster/issues/899)) |
| DeepSeek Harness | A general Agent Client Protocol driver ([ADR 805](docs/adr/805-one-runtime-for-agents-that-speak-the-agent-client-protocol.md)) | **WIP**: the driver creates sessions, sends them messages, asks for approvals, interrupts, closes and resumes them and serves their record, inside the service's sandbox when asked, with profiles for opencode's ACP mode and DeepSeek Harness `0.3.0-rc.5`. The DeepSeek Harness profile is exercised only in the hermetic suite with a scripted model; real sessions wait for the owner's go ([#819](https://github.com/futurelastic/muster/issues/819)) |

You install each engine yourself, and its vendor's terms apply to the account or
API key you give it. Product names belong to their owners. This project is not
affiliated with, or endorsed by, any of them.

## Platforms

| | macOS | Linux | Windows |
|---|---|---|---|
| Terminal driver | yes | yes | no — see [`docs/install.md`](docs/install.md#windows) |
| Subprocess driver | yes | yes | yes |
| Remote driver | yes | yes | yes |
| Sandbox | yes | kernel 6.12 or newer | no |
| Memory limits and a session slice | no | yes | no |

---

## Install

Published to npm. Needs Node 18 or newer to *launch* the service — the service
itself is a static Go binary and needs nothing else.

```sh
npx @futurelastic/muster serve        # run it once, nothing installed
npm i -g @futurelastic/muster         # or install the `muster` command
muster --version                      # muster <version> (...)
```

`@futurelastic/muster` is a small launcher: npm installs exactly one platform
package beside it and runs that binary. Nothing is downloaded at install time,
and every release carries npm provenance. Release candidates publish under the
`next` dist-tag; `latest` only moves to a final release. Windows (x64 and arm64)
installs the same way, and every release is run on Windows before and after it
is published.

A release host is the second way in: where one is configured, every final's
macOS and Linux builds are also published there with an installer script —
[`docs/install.md`](docs/install.md#from-the-release-host).

On one macOS or Linux machine, `muster service install` sets up a service that
survives a reboot for the current user, on `127.0.0.1:9470`, and checks it with
`muster doctor`. The long form is [`docs/install.md`](docs/install.md). Build
from source only to hack on it.

## Quickstart

Building from source: Go 1.26 or newer. No dependencies.

```sh
go build ./... && go test ./...
```

### One machine

```sh
export FLEET_MACHINE=machine-a
export FLEET_TOKEN="$(openssl rand -hex 32)"
export FLEET_ADDR=127.0.0.1:9000
export FLEET_ALLOW_MUTATIONS=1        # without it this demo can only read
go run ./cmd/muster serve
```

```sh
curl -s -H "Authorization: Bearer $FLEET_TOKEN" http://127.0.0.1:9000/v1/health
```

`serve` has no default port — pick one and keep it. The default bind is loopback
on an ephemeral port, so a service you have not deliberately configured is
reachable only from its own machine. A single shared token can read; it can
create, send and close only with `FLEET_ALLOW_MUTATIONS=1`. A real installation
uses a principal table instead, where every grant is named.

### Two machines

Federating two instances is four steps — a credential per machine, the owner's
bind address, the caller's peer list, and one `GET /v1/machines` to verify. The
full walk-through is [`docs/multi-machine.md`](docs/multi-machine.md); what a
caller can then do (one fleet-wide session list, input and dialog answers sent
across the hop) is [`docs/driving-a-machine.md`](docs/driving-a-machine.md).

> **This is a demo, not an install.** Every process above ends with its shell.
> A service that survives a reboot — a principal table, a state directory, a
> service unit, and a `muster doctor` run that checks all of it — is
> [`docs/install.md`](docs/install.md).

## The command

| Command | What it does |
|---|---|
| `muster serve` | Starts the service. Configured by the `FLEET_*` environment and an optional config file |
| `muster service install \| status \| restore \| uninstall` | A per-user service unit: launchd on macOS, `systemd --user` on Linux |
| `muster guide [setup \| repair \| api]` | How to set up, repair and call the service, from the binary alone |
| `muster run-default -- <command>` | Start a command on the machine's default account, for a program that is not a session (macOS and Linux) |
| `muster doctor` | A read-only check of an installation; exits 1 on any failing row |
| `muster principal add \| list \| grant \| revoke \| ensure` | Enrol a client, change its grants, or add what its needs file asks for; a running service picks a principal change up |
| `muster human-proof trust \| untrust \| list` | The key lists whose signed proofs that a person asked are believed |
| `muster key init \| show \| rotate` | This machine's key for signed requests to peers |
| `muster machine-list …` | The owner-signed list of machines, peers and grants |
| `muster grant login \| import \| status \| logout` | One provider sign-in per machine, for the subprocess runtime |
| `muster compat --claude PATH \| --opencode PATH \| --codex DIR` | Checks a candidate runtime build in isolation and prints a versioned report |

`muster <command> --help` describes one command, with an example.

## Who it serves

Clients, not end users. Three kinds are in mind, and the API treats them alike:

- **Session dashboards** — a view over every session on every machine, with the
  state each one is in and a way to answer the one that is stuck.
- **Coordinators** — programs that decide what work should happen and need a
  session to run it on; they hold the work vocabulary, this service holds the
  session.
- **Desktop and command-line apps** — a launcher or picker that lists sessions
  and attaches to one.

Which of these you are building decides where to start in
[`docs/client-guide.md`](docs/client-guide.md).

## Layout

| Path | What lives there |
|---|---|
| `.` (package `fleet`) | The wire and domain types, and nothing else. A client written in Go can import it without pulling in a driver |
| `cmd/muster/` | The `muster` binary — the commands above |
| `internal/service/` | The HTTP API, authentication, the hold queue, the event hub, relaunch, federation routing |
| `internal/driver/` | The driver interface and what a driver may declare about itself |
| `internal/drivers/` | `tmux` (terminal, Claude Code), `opencode` (subprocess), `remote` (a peer), `stub` (tests) |
| `internal/…` | What the drivers and the service share: state store, sandbox, session environment and credentials, provider sign-in, peer keys, the machine list, delivery modules, compat checks |
| `e2e/live/` | An end-to-end suite run by hand against a real fleet |
| `clients/` | A reference shell client — [`clients/README.md`](clients/README.md) |
| `scripts/` | Gate, smoke, build and release scripts |
| `npm/` | The launcher and platform packages published to npm |
| `docs/` | API reference, specs, install and deploy procedures, ADRs — see [Documentation](#documentation) |

---

## Documentation

| If you want to | Read |
|---|---|
| See how the parts fit | [`docs/architecture.md`](docs/architecture.md) — the parts, the path of a message, start-up, what is kept on disk |
| Call the API | [`docs/api.md`](docs/api.md) — every endpoint at a glance |
| Write a client | [`docs/client-guide.md`](docs/client-guide.md) — a walkthrough, every example taken from a running service |
| Understand the design | [`docs/spec/session-abstraction.md`](docs/spec/session-abstraction.md) — the domain model. If you read one section, read §5.7 |
| Know the wire protocol exactly | [`docs/spec/api-http.md`](docs/spec/api-http.md) — normative |
| Design a setting | [`docs/adr/settings-without-screens.md`](docs/adr/settings-without-screens.md) — a setting gets a command, not a screen; a screen only where an agent cannot or must not act for the person |
| Know what Muster owns among its callers | [`docs/adr/place-among-its-callers.md`](docs/adr/place-among-its-callers.md) — Muster is the hands; a caller keeps no second copy of what Muster owns |
| Adopt this in an existing system | [`docs/adoption.md`](docs/adoption.md) — staged so each step is reversible; §2 is the precondition that surprised us |
| Work on the service | [`docs/internals.md`](docs/internals.md) — measurements, decided questions, known gaps |
| Check a runtime build before the fleet takes it | [`docs/compat.md`](docs/compat.md) — `muster compat`: a versioned report of whether a candidate build still behaves as this service assumes |
| Set up two machines | [`docs/multi-machine.md`](docs/multi-machine.md) — credentials, bind address, peer list, verify; then [`docs/driving-a-machine.md`](docs/driving-a-machine.md) for what a caller can do across the hop |
| Run many machines from one signed list | [`docs/machine-list.md`](docs/machine-list.md) — the owner-signed list of machines, peers and grants |
| Install it on a new machine | [`docs/install.md`](docs/install.md) — from nothing to a running service, ending with `muster doctor` |
| Deploy it | [`docs/deploy.md`](docs/deploy.md) — from a merged commit to a service that already runs |
| Release it | [`docs/release-host.md`](docs/release-host.md) — how a final reaches the release host as well as npm, and the one-time setup |
| Measure it | [`docs/metrics.md`](docs/metrics.md) — what `GET /v1/metrics` reports, per route, stream and loop |
| Run the live end-to-end suite | [`docs/live-suite.md`](docs/live-suite.md) — prerequisites, tiers, environment, reading the report |
| Read what changed between releases | [`docs/release-notes.md`](docs/release-notes.md) — deprecations and behaviour changes, by version; not yet filed: [`docs/release-notes.d/`](docs/release-notes.d/) |
| Declare a machine-wide session identity | [`docs/session-identity.md`](docs/session-identity.md) — `sessionEnv`, precedence against a caller, verification |
| See what this is positioned against | [`docs/positioning.md`](docs/positioning.md) — a survey of comparable projects: category, what turned out rare, trajectory |

The specs carry the reasoning; the code is a transcription of them, not the
other way round. The session spec is organised so you can tell current truth
from history: **§1–§13 are normative**, **§14 lists what the document requires
but cannot enforce** — read it before trusting any guarantee — and **Appendix A
is the findings log**, the measurements and bugs that produced the rules.

That appendix is kept rather than smoothed away on purpose. A reader who knows
only a rule will restate it; a reader who knows how it was violated will
recognise the next instance.

---

## Where this is going

Done, in order, each one having changed the specification rather than merely
implemented it:

- ✅ **A first working driver** — a terminal multiplexer running Claude Code.
  It amended four sections of the spec and found one defect the spec
  cannot fix on its own.
- ✅ **Event subscription** — served as SSE with cursors, epoch, retention and
  announced resync. No polling anywhere.
- ✅ **A second driver: a remote peer** — federation, proven; neither service
  needed a special case.
- ✅ **Answering, not just observing** — enumerated options, a nonce, and
  verification that the prompt actually cleared.
- ✅ **A second *local* driver** — opencode spawned as a subprocess, the
  first able to declare `observesState: true`.
- ✅ **State that survives a restart** — idempotency keys, event epoch and
  cursor, and driver session records persisted atomically.
- ✅ **A supervisor as a client** — a supervisor now talks to this service
  instead of to the terminal multiplexer. The plan that got there, including the
  precondition that could not be discharged from inside this repository, is
  [`docs/adoption.md`](docs/adoption.md).
- ✅ **A release path** — npm with release candidates and finals, a release
  host, and Windows packages that are run on Windows before they are published
  and installed from the registry on Windows after.
- ✅ **Text that waits its turn** — a hold queue per session: text a session
  cannot take yet is kept, written in order, and never sent twice.
- ✅ **Signed peers and one list of machines** — a key per machine, signed
  requests between peers, and an owner-signed machine list that a running
  service picks up.
- ✅ **A sandbox around the agent** — on macOS and Linux, offered only after the
  host passes a self-test.
- ✅ **A provider sign-in the service keeps** — one per machine for the
  subprocess runtime, renewed only by the service, with plan usage reported.
- ✅ **Metrics** — per route, stream and loop, as JSON or Prometheus text.
- ✅ **Grants changed by a command** — `muster principal grant` and `revoke`,
  applied to a running service.
- ✅ **A usage limit and the sessions it cut off as two facts** — and cut-off
  sessions resumed after the reset, one first, when the operator opts in or a
  person asks.

Next:

- ⬜ **Every session can message as itself** — opencode sessions start with the
  messaging tool, and how often sessions can wake each other is limited. Still
  open: the same for every Claude Code session, and telling a session that asked
  when the other one stops without replying (#636).
- ⬜ **opencode at parity with Claude Code** — the 2.x line is supported beside
  1.x. Still open there: proof on macOS that no
  tool server outlives its session (#654, #666).
- ⬜ **More engines** — one general driver for agents that speak the Agent Client
  Protocol, with profiles for opencode's ACP mode and DeepSeek Harness (#817,
  #819), and a driver for Codex.
- ⬜ **Credential lifecycle.** Principal tokens do not expire, and removing a
  principal is still a file edit. Peer signing keys can be rotated.
- ⬜ **Spawn cost.** Subprocess spawn cost is known to degrade with host load —
  8× on a machine under heavy load — and the metrics do not cover it yet.
- ⬜ **An interactive-terminal driver on Windows.** Windows installs from npm and
  runs the subprocess runtime; the multiplexer driver is not available there.

The honest list of what is missing is in
[`docs/internals.md`](docs/internals.md), kept current on purpose.

---

## License

[MIT](LICENSE). Copy it, run it, change it — the adoption path in
[`docs/adoption.md`](docs/adoption.md) exists for people who are not us, and a
documented adoption path with no licence grants them nothing.
