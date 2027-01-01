# 805 — one runtime for agents that speak the Agent Client Protocol

Status: **accepted; built and proven on Linux for the `opencode` profile** (muster #805, first child of
#817; proof in §9; the `F9` failure recorded there was fixed in muster #1055, and on 2027-01-02 the
native driver passed `F9` in both directions with the `acp` runtime configured; the live `acp` rerun
is still to be done). The driver creates and
closes sessions with the `opencode` profile (muster #892), runs their turns, with resume
after a restart (muster #893), lists their models (muster #919), shows and answers their
permission requests (muster #894), serves their record and turns (muster #895), switches a
running session's model and effort, reports its environment and credentials (muster #936), and
puts the service's sandbox around a session that asks for one (muster #896).
§9 says what the proof run showed. A statement neither listed here nor measured is a decision, not
a report. Statements under *What was measured* are things an agent did.

Measured while building the first part (opencode 1.19.6, Linux x64): with the configuration
folder read-only the runtime installs no packages into the home, and a first `session/new`
takes about a second without a network, where it took over two minutes installing them; the
guard still loads and writes its receipt. A guard plugin therefore cannot rely on a package
being installed for it.

Measured while building the model probe (opencode 1.19.6, Linux x64, no credential): `session/new`
answered in about 1.6 s with a `model` option listing provider/model ids, the runtime's own free ones
where no provider was configured, and its `currentValue` the one a session gets when none is chosen.

Measured while building the switch (opencode 1.19.6, Linux x64, the same stub):

- `session/set_config_option` answers with the whole list of config options. A model that has effort
  levels brings an `effort` option of category `thought_level`, at its first level; one without has
  none. So a model's levels are listed only while it is chosen.
- A model the agent does not know is answered `-32602`.
- `session/resume` in a new process answers with the configured default model, not the one the session
  was switched to.
- After the model and the level are set, the model server is asked with both, and is again after the
  agent was killed, resumed and given them again.

Measured while building turns (opencode 1.19.6, Linux x64, against a model that was a stub on
loopback):

- A prompt opening with `/`, also after white space or a line end, runs one of the agent's commands;
  a name it does not know ends the turn with `end_turn` and no request to the model. `!` is text.
- `session/resume` and `session/load` answer with the config options and no session id. A load
  replays the conversation as updates before its answer; resume replays nothing. The guard is loaded
  and writes its receipt after a resume.
- A permission request left unanswered keeps a cancelled turn open; `session/cancel` followed by the
  answer `cancelled` ends it, and the next prompt is answered.
- With a guard hook that never returns, the call does not run; `session/cancel` ends the turn
  `cancelled` within seconds, and the next prompt is answered without a new process.
- A tool server given over HTTP in `session/new` is connected before the answer, and the protocol
  says nothing of whether it was. Its tools are named `<server>_<tool>`, and are run without asking
  where the session's configuration allows that pattern.
- A failed turn answers with a JSON-RPC error whose message holds the provider's own text.

Measured while building permission requests (opencode 1.19.6, Linux x64, the same stub):

- A request for a shell call and one for a file write each carry the call id, a title, a kind, raw
  input and `Allow once`, `Always allow`, `Reject`. Request ids start at 0 in every process.
- The request's raw input repeats only a part of the call's: a shell call's has `command`, and
  `description` and `cwd` come in a `tool_call_update` that is written sometimes before the request
  and sometimes after it.
- `Allow once` runs the call. `Reject` and `cancelled` leave it unrun and end the turn `end_turn`
  with no further request to the model.

## Context

The owner ruled that after the opencode runtime, further agents come in through one
driver that speaks the Agent Client Protocol (ACP: JSON-RPC, one message a line, over
the agent's standard input and output), not one driver per vendor, except where an
agent's own interface is much richer. The design is proved on opencode's own ACP mode,
beside the native opencode driver, before a new agent depends on it.

ACP gives a way to start a session, send it a prompt, cancel it, and be asked for
permission. It does not give a queue, a record that outlives the agent, a hook that can
refuse a tool call, or summed token counts. Most of this record is what the service
does about those four.

## What was measured

**opencode 1.19.6, `opencode acp`** (Linux x64, a throwaway ACP client, an
OpenAI-compatible stub model on loopback, a scratch home; no credential, no spend).
The 2.x line's ACP mode was not measured.

| Subject | Measured |
|---|---|
| `initialize` | protocol version 1; `loadSession`; session capabilities `close`, `fork`, `list`, `resume`; MCP over `http` and `sse` (stdio is the protocol's baseline); prompt `image` and `embeddedContext`; one auth method, a terminal login |
| `session/new` | a session id and two config options, `model` (the catalog) and `mode` (`build`, `plan`). `session/set_config_option` changes the model; an unknown id answers `-32602` |
| A turn | `agent_message_chunk` token deltas, `tool_call`, `tool_call_update`, `usage_update`; the `session/prompt` answer comes when the turn ends, with a stop reason. A provider's `400` answers the prompt with a JSON-RPC error carrying the message |
| `session/cancel` | the prompt settles `cancelled` in about 50 ms and the next one works |
| Permission | the request carries the call id, title, kind and raw input, and three options (`allow_once`, `allow_always`, `reject_once`). `reject`, `cancelled`, an unknown option id and an error reply all left the call unrun |
| Cancel with a permission request pending | the turn settles `cancelled`; if the client never answers the request, **the next prompt is never answered** (2 of 2). Answering it `cancelled` or `reject` keeps the session usable |
| A second prompt while one is in flight | sent while a turn was streaming, on the same session (6 of 6) or on another session of the same process (3 of 3), it left the process **at full CPU and answering nothing further**. Sent once while a permission request was pending, it was answered `end_turn` and never reached the model. Sequential turns on two sessions were all answered |
| Restart | after a hard kill a new process lists the session; `session/load` replays its history as updates and then answers; `session/resume` replays nothing; a pending permission request is not sent again |
| One home, two processes | a second process resumed and prompted a session while the first still held it. **Nothing refuses it** |
| Standard input closed | the process exits |
| Its own HTTP server | ACP mode also serves opencode's HTTP API on loopback, **with no password**. With `OPENCODE_SERVER_PASSWORD` set it answers `401` without it, and ACP still works |
| The tool shell | reads the process's whole environment, the server password and any provider key included |
| A guard plugin (`tool.execute.before`) | a throw refuses the call, the update says `failed` and the reason reaches the model; a tool server passed by the client goes through it too. A hook that never returns leaves the call unrun and the turn open until cancel |
| A guard that does not load | a syntax error or a throwing initialiser: **the session starts and runs everything, and nothing on the protocol says so**. `--pure` drops plugins the same way |
| A load receipt | a file written by the plugin's initialiser exists when `session/new` has answered |
| Usage | `usage_update` gives the newest request's size and the model's window; after a failed turn it says `used: 0`. The `usage` in the prompt answer is **the last request's only**, not the turn's: a turn of two requests of 1000 and 2000 input tokens reported 2000 |
| Cost of a process | about 465 MB resident for one process; with a plugin, the first `session/new` in an empty home took 69 to 130 s while the runtime installed packages |

**DeepSeek Harness 0.3.0-rc.5** (measured on #805 by its author, twice): `new`,
`prompt`, `cancel`, `close`, `list`, `resume`, model switch and client-given tool
servers work; no replay and no token deltas; a permission request carries a call id and
two options, no text; a busy session refuses a second prompt with an error while a
second session in the same process answers; its shipped hook bridge lets a call run when
the hook crashes or hangs, while a plugin with a second, final check refused in every
failure tried; a plugin that does not load gives one warning and the agent starts
unguarded unless the ACP server's entry requires it; a second process may share a home
and is refused a session in use; about 270 MB a process; context size only over ACP,
token counts per step in session events a plugin can read; a tool runs model-written
script with no further tool call.

## The shape

**One driver, one runtime row per agent the operator configures, and one profile per
qualified agent.**

- The driver (`acp`) knows the protocol and nothing about a vendor.
- A **profile** is compiled into the driver, one per agent that has been measured: how
  the guard attaches and is verified, the home and environment variables, the options
  that must be set or never passed, the tools turned off, the version range measured,
  and where usage can be read. The first is `opencode`.
- The operator's configuration names each runtime, its profile, its binary, its guard
  and its models' credentials. A create names the runtime and never a command.

Capabilities are declared per runtime (§4.3), and agents differ, so each agent is its
own runtime row.

Rejected: **one `acp` runtime with the agent picked per session**, which would make
every capability a per-session fact and overload `agent`, which names a persona.
Rejected: **a configuration entry with a bare command and no profile**, which leaves
nothing that can check a guard, so the agent would run unguarded. Rejected: **a command
in the create**, which lets a caller who may only start sessions make the machine launch
any process (the ruling of ADR 631 for tool servers). Rejected: **one driver per
vendor**, the owner's ruling. A profile is a list of facts and a guard check, not a
second driver; an agent that needs more than that is one of the "much richer" interfaces
the ruling leaves to a driver of its own.

## 1. Mapping

### The eleven driver methods

| Method | Answer | Limit |
|---|---|---|
| `Capabilities` | served | from the profile; see below |
| `Create` | served | the refusals below; the guard check of §6 before any prompt |
| `Send` | served | one turn at a time (§5); `submit:false` unsupported, as there is no composer |
| `State` | served | from the driver's own view of the protocol (§2), no round trip |
| `Respond` | served with a stated limit | permission requests only; `choice` or `cancel` (§4) |
| `Interrupt` | served | `session/cancel`, and every pending permission request answered `cancelled`. A turn that has not settled within the deadline: the process is stopped and the session resumed |
| `Close` | served | `session/close` where declared, then the process group is stopped. It closes even when the agent cannot be asked, and the `Ack` says so (ADR 473) |
| `Discard` | unsupported | no composer |
| `Rename` | unsupported | no substrate handle to rename; `rename` is served by the service, which changes the name it holds (muster #870) |
| `List` | served | the driver's own records; no call to any agent |
| `Subscribe` | served | frames from the driver's record as it grows; nothing is polled from the agent |

**The session id is fixed and is never the name; here the service adopts the
runtime's own session id.** The id a `session/new`, `session/resume` or
`session/load` returns is the **runtime's own session id**, which does not move on
a rename and is already separate from the session's `name`. Because this runtime's
sessions already have a fixed id of their own, the service **adopts it** as the
session's id rather than mint one over it — the exception to "the service mints
the id" (muster #870; ADR
`870-a-session-has-a-fixed-id-made-by-the-service-and-a-separate-name`, *Each
runtime's own id*). This profile has no readable substrate handle, so the name
lives only in the service. `rename` is therefore served by the **service**, not
the driver — the service changes the name it holds — and the runtime's own title
is set where it has one. The driver's `Rename` stays `unsupported` because there
is nothing at the substrate to rename; that does not stop the service's rename.
The driver never reports the runtime's own session id as the name.

A create serves `cwd`, `name`, `labels`, `prompt`, `model`, `effort` (where
listed), `env`, `isolateEnvironment`, `sandbox` and `permissionMode`. It refuses
`unsupported`, before anything is started: `agent`, `agentSpec`, `resume`,
`conversationId`, `mcpConfig`, `settings`, `isolateConfiguration`, `remoteControl:
true`, `statusLinePlanLimits: true`, and `contextRef` until the profile has a measured
way to give the agent an instruction file. Sending the file's text as part of the first
prompt is rejected: it would be read back as something a person said, which the native
opencode driver avoids on purpose.

Tool servers are the operator's, passed in `session/new`, as ADR 466 has it. The
service's messaging tool is one more, on the terms of ADR 639: passed with the session's
own credential where that is on, never a reason to refuse a start, reported in
`state.messagingTool`, under the service's own message bound. The guard sees its calls
like any other.

### Optional interfaces

| Interface | Answer |
|---|---|
| `RecordHolder`, `DeliveryLinker`, `EnvironmentReporter` (names only), `ReservedEnvReporter`, `ModelsReporter`, `RuntimeRefusalReporter`, `CredentialReporter`, `FinalUsageReporter` (only where a figure exists) | served |
| `TurnReader`, `RecordReader` | served from the driver's record (§3); thoughts only where the agent sends them |
| `Reviver`, `RecreationReporter` | served, as the opencode driver, where the agent can resume |
| `Switcher` | model served where the agent lists a `model` option; effort only where it lists one of category `thought_level` |
| `KeySender`, `ComposerReader`, `RemoteControlSetter`, `TitleSyncer`, `StrandFinisher` | unsupported: no screen, composer, control channel or title. A prompt is a request, so nothing is ever stranded |
| `GrantReporter` | reports nothing: the runtime holds no provider sign-in |
| `RecordMediaReader`, `CredentialManager`, `CredentialLoginCoder`, `CredentialLoginReader`, `AccountManager`, `AccountAdder`, `QuotaResumer` | unsupported in this design. ACP's `authenticate` is never driven, and it has no quota signal |
| `SessionProber`, `ExitReporter`, `CounterReporter`, `AgentProgramReporter`, `ReservedEnvPrefixReporter` | not implemented: `RecordHolder`, the kept `dead` session and the start-up probe cover them |
| `ClosedLister`, `LabelRelayer`, `HoldRelayer`, `BuildReporter`, `PeerDownReporter`, `MaxInputBytesReporter`, `PeerStandingReporter`, `AddressReporter`, `PeerRuntimesReporter`, `CapabilityRefresher` | a peer driver's; not applicable |

**As built** (muster #936), over the rows above for `Switcher`, `EnvironmentReporter` and
`CredentialReporter`:

- A switch is `session/set_config_option`, and the agent's answer confirms it (`submitted`). It is kept
  in the session's record and set again at every start of the agent, after the guard is proved.
- It is **not made under a turn or an open permission request**: `refused`, clearing by itself. What
  the agent does with a setting during a turn was not measured, and a second request beside a prompt
  has wedged one measured agent. Rejected: queuing it in the driver, which holds nothing (§5).
- A value is data, never typed, so these runtimes are not held to the plain-token rule of a typed
  switch: a `provider/model` id passes. Rejected: loosening that rule for every runtime, since the
  terminal runtime types the value into a session.
- A model's effort levels are read by the start-up probe, which chooses each listed model once (at
  most 256, inside the start's bound). The row declares the levels of all models together and the
  session's own model is judged at the switch. Rejected: declaring the default model's levels alone,
  which hides every other model's; and learning them from sessions, whose environment and working
  folder can change them.
- A model switch keeps the session's level where the new model takes it, setting it again, and drops
  it where not: the receipt says so and `effort` is no longer reported. Rejected: refusing the model
  switch, which would leave a session with no way to a model without levels.
- A create takes `effort` (muster #956), as §2.1 of the session spec has it for a level that is a
  model's own: it needs a `model`, and it is judged against the probe's levels for that model before
  anything starts. Where the probe has none for the model it is carried, and the new session's own
  answer judges it. It is set after the model, kept in the session's record and set again at every
  start. An agent that answers and names another level refuses the create. `supportsPin.effort` is
  true once the probe has read a level on any model. Rejected: judging only after the agent has
  started, which makes and removes a session for a level already known to be wrong; and letting an
  `effort` apply to the agent's default model, which a working folder's configuration can change.
- The environment is the names and `PATH` of what the newest start gave the agent; the credential rows
  are the `operator-env` keys the profile's agent reads by name.

### What is declared

| Capability | Value |
|---|---|
| `observesState` | true |
| `deliversRawKeys`, `observesControlChannel`, `observesStall`, `reportsRuntimeSurface`, `reportsAgent`, `reportsModelFacts` | false |
| `createPermissionModes` | `default`, `auto`, `bypass` |
| `observesPermissionMode` | true: the driver set it |
| `permissionModeChange` | `{live: false}` |
| `respond` | `{kinds: ["tool-permission"], unclassified: false}` |
| `confirmsDelivery` | false (§5) |
| `supportsResume` | true where the agent declares `loadSession` or `sessionCapabilities.resume` and the driver has a state directory |
| `revives`, `relaunches` | `revives` as `supportsResume`; `relaunches` false: a close removes the home the conversation is in |
| `supportsPin` | `model` and `effort` where the agent lists the option (`effort` once the probe has read a level); `agent` false |
| `validatesModel` | true where the agent lists models; checked against the list before the first prompt |
| `switch` | from the same list; absent where there is none |
| `supportsAgentSpec` | false; `agentSpecParts` not declared |
| `readsTurns`, `readsRecord`, `recordFormat`, `reportsConversation` | true, true, the current format, true |
| `reportsContext` | true where the agent sends `usage_update` |
| `reportsUsage` | false unless the profile names a source that counts every request (§8) |
| `reportsMemory` | true on Linux |
| `isolatesEnvironment` | true |
| `isolatesConfiguration` | false: a project's own configuration in the working directory still loads |
| `sandbox` | as for opencode: declared only where the agent was measured to start under the policy (§4.3, muster #456) |

`bypass` and `auto` start the same session here: nothing asks a person and the guard
still judges every call. `bypass` is declared because an unattended posture lowers to it
(a runtime without it cannot take one), and `auto` because it is the truthful name for
a session something other than a person decides for. Rejected: declaring neither, which
would refuse every unattended create. `default` leaves the agent's own rules in force,
and what it asks surfaces as a prompt. `plan` is added per profile once measured.

### How it changes per agent after `initialize`

The profile states the most an agent may be declared to do, from measurement.
`initialize` can only lower it; nothing is declared from an agent's name.

| From `initialize` | Effect |
|---|---|
| `protocolVersion` other than 1 | the runtime is unavailable |
| `agentInfo.version` outside the profile's measured range | refused, as `RuntimeRefusalReporter` |
| neither `loadSession` nor `resume` | `supportsResume` and `revives` false; a session whose process is gone is `dead` |
| no `sessionCapabilities.close` | close is the process stop alone |
| `mcpCapabilities` | an operator tool server whose transport the agent does not take refuses the create |
| `authMethods`, prompt capabilities, `fork`, `list` | unused |

The model catalog, pins and switches come from the config options `session/new`
returns, so the start-up probe opens one scratch session and records the models.

**The probe** (muster #919). After a start of the service, one scratch session is opened with the same
launch and guard check as any other, given no tool and no prompt, never listed, and removed whole. Its
record never gets a session id, so a start of the service removes what a killed one left. A probe that
fails is tried again, and a create or a resume has an old list read anew. A service runs for weeks, so
the list is also read anew when it is half a day old (muster #1003, the timing of `internal/refresh`);
such a later read that fails keeps the list and is made again an hour later. The list is kept for a
restart. A create or a resume records nothing from its own options: the caller's environment and the
working folder's configuration can change them.

**The capabilities are `source: observed` also before a probe has answered.** An earlier form of this
record said `assumed` until then, which would have left a `default` sandbox rule to put a sandbox into
a create that the machine may not be able to keep. What is declared comes from the profile's
measurement, not from the probe; `sandbox` is declared once the agent answered its version from inside
the sandbox on this host.

## 2. State

| Status | Observed as |
|---|---|
| `starting` | from the process start until `session/new` (or the resume) has answered and the guard check has passed |
| `working` | a `session/prompt` is unanswered and no permission request is pending |
| `waiting_input` | a permission request from the agent is unanswered |
| `idle` | the session exists and no prompt is unanswered |
| `dead` | the process exited, with its status; or it is gone and cannot be resumed |
| `unknown` | after a restart before the record is reconciled, waiting on a caller's environment (revive), or a live process that does not answer the protocol within the deadline |

Every one is `confidence: observed`: each is read from the protocol's own messages or
the process's exit, never inferred from content. `quota_blocked` is never produced, as
the protocol has no such signal, and `stalled` is not judged, as a long tool call sends
nothing.

A turn that ends `max_tokens`, `max_turn_requests`, `refusal`, or with a JSON-RPC error
is `idle` with `lastTurn.outcome: "failed"` and the reason. A `cancelled` turn is the
interrupted one. **A limit:** an agent may settle a prompt that a guard refused as a
plain `end_turn` (measured on one), so a refusal is not visible in state; it is in the
record where the agent reports the call as failed.

Updates that arrive with no prompt in flight are recorded and do not change the status.
A profile turns off an agent's scheduled or background turns; one that cannot does not
qualify, because work would run while the session reads `idle`.

## 3. The record, and a restart

**A keeper process owns each agent's pipes, and its journal is the record.** The keeper
is specified in ADR
`890-a-keeper-holds-an-agents-pipes-and-journal`; this section is the ACP driver's use
of it. Where the two disagree, ADR 890 is the specification.

The keeper is a subcommand of the service's own binary, one per agent server. It starts
the agent (through the sandbox launcher where there is one), and copies lines both ways
between the agent and a socket the service connects to. It writes every line, in both
directions, to the agent's journal before forwarding it, and writes the agent's exit
status at the end. It reads nothing but line boundaries, so an update of the service
does not need a new keeper. Its socket protocol is small, versioned and frozen; a
service that finds a version it does not speak stops that keeper and resumes the
session.

This is needed because a restart is how every change reaches a machine. The native
driver keeps turns running across one (adoption is on by default), and an agent on
standard input and output exits when whoever holds the pipe does. The service's units
already leave what it started running when it stops, so a keeper survives.

- **Where:** in the session's directory under the service's state directory, owner-only,
  outside every path the session may write. Not in the agent's home, and not the
  service's input audit.
- **What it holds:** everything received and sent, **except secret values**: the headers
  and environment of tool servers in `session/new`, `load` and `resume` are written as
  their names only, so the session's token never reaches disk this way. The service hands
  the keeper the form to write with each such line. The record routes read it: the
  service's own prompts as the user's turns (an agent need not echo them), messages
  joined by `messageId`, thoughts, tool calls by `toolCallId` with their last state,
  plans, usage and stop reasons. An agent that sends no token deltas yields whole
  messages, with no difference to a reader.
- **Bounds:** per line and per session; past the session bound the oldest records are
  dropped and a `drop` stands for them (ADR 890 §6). The keeper cannot know where a turn
  begins, so the **driver** skips to the next whole turn after a `drop`.
- **Lifetime:** removed when the session is closed, after the closed-session figures are
  taken.

**What the record holds, and what had to be decided to read it** (muster #895, opencode 1.19.6).

- The agent's messages and thoughts come in pieces with a `messageId` and **nothing says that a
  message has ended**. An entry is there once something else begins: a new tool call, a plan, the
  end of the turn or of the agent, the next prompt. Not another message's piece, since two ids may
  interleave. So a message still being written is not in the record yet, and a poll never sees a
  half of one. An agent that gives no `messageId` has its pieces joined by their kind: two messages
  of such an agent with nothing between them read as one.
- A tool call is an entry at its first notice that does not say `pending`, at its next one, or when
  a permission is asked for it: the measured agent says what a call was given only after it
  announced it. Its name is the first title, since the agent later puts a description there.
- **A request says of its call too** (muster #954). The measured request holds the command, which
  the notices before it often do not, so the entry of a call that was asked about joins the input of
  the request and of every notice, field by field, as the question does (§ 4). A call nobody asked
  about holds the input of its newest notice. A request for a call that is an entry already makes it
  one again, up to the request: a page lists the call once, and a poll is given it again.
- **A limit:** what the agent says of a call only in a notice after its request (measured:
  `description`) is not in the entry while the call waits. The question has it, and so does the
  entry of the call's result. Kept: an entry at each later notice would give a running call to a
  poll again and again, for a part the question already shows.
- A `plan` is an assistant `text` entry and not a turn. A turn that did not end `end_turn` adds a
  `system` entry with the service's own words for why, never the agent's error text.
- After a `drop` the record starts at the first prompt that is whole, with a `system` entry before
  it that says earlier entries are gone. No new entry kind: a reader that skips unknown kinds would
  skip exactly the notice it needs. The turns say nothing of it, and a cursor behind what was
  dropped is refused `conflict`.
- The service keeps marks that say where each entry is, and no text. A page reads the journal's
  files. So a restart cannot change what is served.

**Reconciliation after a restart of the service**, per session record:

1. The keeper is alive (process id and start time both match) and answers: attach, read
   the journal from the driver's own cursor — the start, where it has none — and rebuild
   state. A prompt without an answer is `working`; an agent request without an answer is
   `waiting_input`, and can still be answered. The session is **adopted**.
2. No live keeper, and the agent can resume: start a new one on the same home, with the
   guard checked again, and `session/resume` where declared, else `session/load`. A
   load's replay **is** in the journal, because the keeper cannot tell one record from
   another; the driver, which sees the load request and its answer, does not **serve** it
   again (muster #895). The turn in flight when the process was lost is `lastTurn`
   interrupted, and its pending permission request is gone. A caller-environment session
   is `unknown` until revived.
3. No live keeper and no way to resume: `dead`, with evidence.

A second process is never started on a session while the first is not confirmed gone:
one lock per agent home, held by its keeper, because the agent itself may not refuse
(measured).

**`session/load` against the agent** (muster #897, 1.19.6, a stand-in model server). The
measured agent declares `resume`, so a build made to pass `resume` over was run for this.
After the agent was killed the next send loaded the session: the agent gave back a token
from before, the record held the earlier entries unchanged and gained the two new ones,
and nothing the replay held was served again. The replay itself sends each message as one
piece, with tool calls, before the load is answered.

Rejected: **the service holding the pipes itself.** It is the smaller build, and it ends
every running turn at every update. Rejected: **relying on the agent to keep the record** — one of the two
measured restores without replay, and `load` replay carries none of the service's own
delivery facts. Rejected: **a keeper that speaks ACP**, which would be a second driver
to keep in step across versions.

## 4. Dialogs

A `session/request_permission` becomes `state.prompt`:

- `kind`: `tool-permission`. `question`: the call's title, kind and raw input, bounded.
  Where the request carries only a call id, the driver joins it to the earlier
  `tool_call` or `tool_call_update` with that `toolCallId` and shows that. Where there
  is none, the question says that the agent described nothing about call `<id>`, and the
  options are still offered.
- `options`: the agent's option names, in its order. `selected` is absent: the protocol
  has no highlight.
- `nonce`: a digest of the process run, the request id, the call id and the options.
- Several pending requests are shown one at a time, oldest first.

`Respond`: `choice` answers `selected` with that option's id; `cancel` answers
`cancelled`. A stale nonce is refused with nothing sent. `text` and `choices` are
refused. A response with neither `choice` nor `cancel` is refused, as there is no
highlighted option to accept. `allow_always` is offered as the agent offers it: it
widens what the agent asks about, never what the guard judges.

**As built** (muster #894), over the rules above:

- The input's fields are joined, the later word over the earlier, from the `tool_call`, its updates
  and the request, also where the request has an input of its own: the measured agent repeats only
  a part there, and sends the rest before or after it (measured). Title and kind: the later word.
- Of a title or an input longer than its bound the middle is left out and the question says so.
  The options stay: they are the agent's, and the permission request is not a boundary (§6).
- The `nonce` also covers the whole question, which can change while a request is open, and the
  request's place in the journal, since an agent counts its requests anew at each start.
- A `choice` without a nonce is refused, as the options are the same from one request to the next.
- The receipt of a written answer is `queued`, as a send's: the protocol confirms nothing.

A request is never answered by the service on its own, except the `cancelled` of an
interrupt or a close. An unanswered one blocks the call, which is the safe side. Any
other request from the agent (files, terminals: the driver declares it offers neither)
is answered with a JSON-RPC error at once and never left open.

Rejected: **treating absent `choice` as reject**, a silent decision about someone
else's session. Rejected: **answering from a rule of the service's own**, which would be
a second permission system beside the guard.

## 5. Delivery

**The driver never writes a second `session/prompt` while one is unanswered**, whatever
the agent would do with it. One measured agent refuses it; the other stops answering.

| When a send arrives | Receipt |
|---|---|
| idle | written; `queued` |
| a turn in flight, or a permission request pending | `refused`, clears by itself, so the service holds it and answers `deferred` with a `holdId` (ADR 588). It is written when the turn ends, in order |
| starting | the retryable `session-not-ready` |
| the process exits while the line is being written | `ended` |
| the write fails with the process alive, or the outcome cannot be told | `unknown` |
| a `dead` session | refused |
| `route` naming a module, `submit:false`, `resumeIfStranded`, `replaceIfStranded` | refused or unsupported, nothing written |

The hold queue is the whole answer to "one prompt at a time": no second queue in the
driver, no queue assumed in the agent. `delivery.route` is absent: there is one path.
A send during a pending permission request is held too, though the terminal runtime
refuses a send at a dialog outright: here there is no screen the text could land on, it
is not read as an answer, and holding it loses nothing.

`confirmsDelivery` is false. The protocol answers a prompt only when the turn is over,
and an agent that sends whole messages sends nothing until the first one is finished, so
a confirm window would mostly run out. A later update of the turn and its end are on the
event stream.

The create's `prompt` is the first send, after the guard check; its `PromptDelivery`
resolves the same way. The service's rules on leading command syntax, sender labels and
person lines apply as on the other runtimes; the profile names which leading characters
its agent reads as commands.

Rejected: **interrupting the running turn to deliver**, and **appending to the agent's
own busy queue**, which the protocol does not have.

## 6. Where a guard attaches

ACP has no hook of its own, and its permission request is not one: an agent asks only
when it decides to (one only for its configured ask rules, the other only when its own
sandbox must be widened).

**The rule.** An agent qualifies only if **every tool call, from every source, can be
refused before it runs, and a guard that does not answer means refusal.** A guard that
the agent may skip on failure, load optionally or be started without is not one.
Qualification is a property of a profile, measured, in code; an operator picks a profile
and cannot assert it.

**An agent whose hooks fail open does not qualify by its hooks.** Command hooks that let
the call go on when the hook crashes or cannot be read are of this kind.

**The guard is not optional.** There is no ACP session without one: a runtime with no
guard configured refuses every create and `doctor` says so.

**What the driver checks**, at create and at every later start of the same session,
before any prompt is written:

1. The profile is qualified and the agent's version is inside the measured range.
2. The guard is written fresh into the session's directory, outside the working
   directory and every write grant. A `cwd` or `writePaths` that contains the session's
   guard or home is refused.
3. **Proof that it loaded this time:** a receipt carrying this start's nonce, written by
   the guard's own loader (ADR 631, ADR 656), present when the session has answered. An
   agent with a setting that makes a guard required has it set and read back as well.
4. Tools that act without a further tool call (running model-written script inside the
   agent) are off.
5. Flags that drop plugins are never passed.

Any failure stops the process and refuses the create `unsupported`. It is never retried
without the guard, and the refusal names nothing to leave out.

**The two agents measured:**

| | How it qualifies |
|---|---|
| opencode 1.19.6 | a plugin's `tool.execute.before`, proved by receipt; never `--pure` |
| DeepSeek Harness 0.3.0-rc.5 | a guard plugin with a second, final check, **required** by the ACP server's entry; its script-running tool off; guard files and its home outside the writable folders. Not by its shipped hook bridge, which fails open |

A hook that never answers leaves the call unrun, which is refusal in effect; the session
reads `working` until it is interrupted. The driver puts no timer on a tool call, since
it cannot tell a stuck guard from a long tool.

**Limits.** As ADR 631 and ADR 656: whether a guard's rules are good is the operator's
judgement, and a guard is not a boundary against a session set on defeating it. Without
a sandbox a session with a shell can read its environment, call the agent's own local
server to answer its own permission request, and write what the service user can. The
guard hook holds inside the agent; the permission request is not a boundary.

Rejected: **the permission request as the guard**; **trusting a clean start** (measured
silent failure); **requiring the guard only for unattended sessions**, which leaves an
attended session's unasked calls to nothing.

## 7. Process, home and credentials

- **One agent process and one home per session.** A guard, its receipt, an environment
  and a key are per session, a crash costs one session, and one measured agent stops
  answering with two turns in one process. Rejected: **one process serving many
  sessions** — far cheaper for an agent that allows it (four more short sessions in one
  process added about 2 MB, against 270 MB a process), but one environment, key, guard
  and home for all of them.
- **Environment built, never inherited**, as in isolated opencode mode (§4.3): system
  `PATH` and allow-listed directories, `LANG`, `HOME`, `TMPDIR` and the `XDG_*`
  directories inside the session's directory, the profile's own variables, this
  machine's `sessionEnv` entries that apply, then the create's `env`, and the session's
  own service credential where that is on (ADR 637), which sends between sessions need.
  The profile's names are reserved.
- **A key arrives through the session's environment**, from the operator or the caller.
  It is never in argv and the driver never writes it to the home. The session's tools
  can read it (measured), so give each lane a spend-capped key. ACP's login methods are
  not used.
- **A listener the agent opens must be authenticated** with a per-session secret
  (opencode: `OPENCODE_SERVER_PASSWORD`). A profile whose agent listens and cannot be
  given one does not qualify. The session's own tools can still read the secret.
- **The sandbox** is the service's (§4.3), around the keeper's child, so the agent and
  everything it starts. The home is inside the session's directory and writable by the
  process; the guard and the journal are not writable by it. An agent's own sandbox may
  be turned on as well by its profile; `state.sandbox` reports only the service's.
  Built (muster #896), and measured for `opencode` 1.19.6 on Linux: it needs no grant besides its
  working folder, its home and the receipt's folder to write, and the system, its install, the
  guard's copy and its own credential to read. Its ACP mode starts a server on loopback TCP and is
  that server's client, with no way to do without it, so **under the Linux closed posture
  `session/new` fails**: there only `open` is declared, and `closed` is refused. Rejected: a Landlock
  connect rule for the agent's port (the rules are by port and not by address, so a tool could reach
  that port on any host, and `closed` would mean less than it says); a network namespace of its own (a
  new mechanism, which a host that refuses unprivileged user namespaces cannot run). macOS declares
  both postures; its closed profile allows loopback.
- **Exclusivity and clean-up** are the service's: one lock per agent home, process-group
  stops, the memory bound and the session slice as for other runtimes, and the home and
  journal removed on close.

A profile may need to seed the home: the first `session/new` of one measured agent in an
empty home with a plugin installed packages for over a minute, which a create's
deadline, and a closed network, have to allow for or avoid.

## 8. Usage

The protocol's `usage_update` gives the size of the context and, where the agent knows
it, the window. That is what is reported:

- `reportsContext` true; `usage.context` from the newest `usage_update`, `window` as the
  agent states it. A `used` of 0 is read as "not said", never as an empty context.
- `reportsUsage` false, and the `usage` block carries `context`, `source` and `asOf` with
  **no sums**. Today `input`, `output`, `cacheRead` and `cacheWrite` are always written,
  so the build makes the four optional on the wire: absent is "not reported", never zero,
  the rule `reasoning` and `cost` already follow. A client must not read an absent sum as
  nothing spent. Rejected: zeros, or one request's numbers, in the sums (a false count);
  no `usage` at all until sums exist (throws away the one figure the protocol gives); a
  second field outside `usage` for the same size.
- Sums are added per profile from a source that sees every request: the guard plugin
  reporting each step's counts, or the agent's session events.
- Cost is what the agent says, once it is measured whether its figure is a sum. Never a
  price table.

Rejected: **the prompt answer's `usage`** (measured: the last request only). Rejected:
**reading the agent's own store or HTTP API**, which is what the native driver already
does and would make this a vendor driver.

## 9. Proof

Run the two runtimes on the same machine, the native `opencode` and an `acp` runtime
with the `opencode` profile and the same model and guard. The native run is the control.

**Live-suite cells the ACP runtime must pass** (`docs/live-suite.md`):

| Cells | Note |
|---|---|
| `P1`–`P7` | preflight |
| `L1`, `L2`, `L3`, `L4`, `L5b`, `L6`, `L7`, `L8`, `L10` | `L9` skips on both (no resume); `L5a` skipped too until rename was served (muster #872). `L6` runs on `acp` only: the native driver offers no switch, so it has no control |
| `F1`–`F9` | through a peer, both directions |
| `X2`–`X6` | unattended posture and session-to-session sends. `X1` skips (no agent spec yet), `X7` skips (no usage yet) |
| `S1`–`S8`, `S10`–`S14` | `S9` skips (no package cache yet) |
| `D1`, `D1t`, `D2`, `D3`, `D0` | `D1` and `D1t` need the keeper |

The sandbox probe runs as a tool server of the session, so the suite needs a way to
give this runtime one.

**Cells to add**, because the live suite has none of them and each is a measured risk:

1. A guard refuses a shell call and a tool-server call, and the command did not run.
2. A guard that fails to load: the create is refused and no session is left.
3. A guard that never answers: the call did not run; interrupt settles the turn; the
   next send is answered.
4. A permission request reads as `waiting_input` with a question, is answered through
   `respond` both ways, and a stale nonce is refused.
5. Two sends to a working session: the second is `deferred`, is written after the turn
   and is answered. The process never holds two prompts.
6. Interrupt with a permission request pending: the next send is answered.
7. A killed agent process: the session is resumed with its history, or reads `dead`.

**Results** (muster #897, 2026-12-31 and 2027-01-01): opencode 1.19.6 on Linux x64, one free hosted
model and the same test guard for both runtimes. The two "machines" were two services on one host,
each with a state directory of its own, so no cell crossed a real network, and macOS was not run.

| Cells | `acp` | native (control) |
|---|---|---|
| `P1`–`P7` | pass | pass |
| `L1`–`L4`, `L5a`, `L5b`, `L7`, `L8`, `L10`, `FX1` | pass | pass |
| `L6` | pass; the effort switch was not exercised, the model takes no level | skip: nothing to switch |
| `L9` | skip: no resume | skip: no resume |
| `F1`–`F8`, both directions | pass | pass |
| `F9`, both directions | **not rerun** after muster #1055 | **pass** (2027-01-02, muster #1055), with the `acp` runtime configured |
| `F10` | skip: no machine list is served | same |
| `X2`–`X6` | pass | `X2`, `X3` pass; `X4` and `X5` run once, from the `acp` runtime; `X6` skips: no environment report |
| `X1`, `X7` | skip: no agent spec, no usage | pass |
| `S1`–`S7`, `S10`, `none`, `open`, `unattended` (with `S2t`–`S10t`) | pass | pass |
| `S1`–`S8`, `S10`, `closed` | skip: a closed network is not declared | pass |
| `S8` | pass on the entry; skips through a peer, where the suite places no unix listener | same |
| `S9` | skip: no package cache | pass; skips in the `none` column, which asks for none |
| `S11`, `S12`, `S14` | skip: confinement and `unattended` can be enforced, and no required rule reaches the runtime | same |
| `S13` | pass | pass |
| `G1`–`G7` | pass | pass |
| `D1`, `D1t`, `D2` | pass (`D2` on the entry) | pass |
| `D3` | pass | no row: it runs once per peer, from the `acp` runtime |
| `D0` (`shared`, both services) | pass, against a stand-in model server | pass, the same |

`D0` judges which sessions a restart leaves, and the free model's allowance had run out, so that one
run used a stand-in model server. `D1`–`D3` passed against the hosted model before it.

`F9` was a fault of the service, not of the runtime's work: a bare id that no runtime holds, such as
one just closed, answered 400 where 404 is due, because the `acp` driver's "no such session" was read
as "could not be asked"; muster #1055 fixed it. On 2027-01-02 `F9` was rerun on a build containing
that fix, with the `acp` runtime configured beside the native driver and a default runtime set: the
native `F9` passed in both directions. The `acp` cells were not run in that environment (its sandbox
does not allow the unix socket the agent keeper listens on), so the `acp` rerun is still owed. No
capability is declared unsupported for it. `?runtime=` answers 404.

Two things the run taught about the suite, both fixed in it: a model may run the probe script without
its argument, so the tool run has a script of its own; and the service resumes an ended `acp` agent,
so `D2` has to keep it from starting. A refused model call shows as a turn that keeps retrying, so
in a report it reads as "no reply".

## Build issues that follow

Filed, keeper first: #890 to #897. The epic's order holds: the open gaps of the opencode
runtime come first.

1. **The keeper (#890):** one process per agent server, holding the pipes, journaling both
   directions and serving the versioned socket protocol, so turns and pending requests
   survive a restart. Specified in ADR
   `890-a-keeper-holds-an-agents-pipes-and-journal`.
2. **The `acp` driver and the `opencode` profile:** runtime configuration and probe,
   create with the guard check, environment and home, state, send and hold, interrupt,
   close, list, subscribe, resume after a restart, `doctor` rows, the messaging tool, and
   context size with the sums optional on the wire. A session without a guard is never
   possible, so the guard is not a later step.
3. **Permission requests** as `state.prompt` and `respond`.
4. **The record routes** (`turns`, `record`) from the keeper's journal.
5. **The sandbox** around ACP sessions, measured per profile.
6. **The proof:** the new live-suite cells, the way to run the sandbox probe, and the run
   beside the native driver. New agents wait for it.
7. **The DeepSeek Harness profile** (#817).
8. Later: summed usage, `agentSpec`, an instruction file for
   `contextRef`, a package cache, `plan`.

## Not verified

- opencode 2.x's ACP mode. A profile for it needs its own measurement, and ADR 656's
  reason for refusing a guard there (tools a hook on the shell does not see) stands.
- That the guard reaches a sub-agent over ACP. ADR 656 measured it on the server mode.
- That the macOS developer toolchain grant is enough where a versioned Xcode is selected; the rule
  is the one the opencode driver uses.
- `session/request_permission` for tools other than the shell.
- A tool server given over `http` with a header, and whether a project's own configuration
  can redefine one the client passed. ADR 639 measured that for the server mode's
  configuration, not for `session/new`.
- The cause of the stall on a second prompt. The decision does not depend on it.
