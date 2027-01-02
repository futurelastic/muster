# Running the live suite

`e2e/live` is an end-to-end suite for a real, deployed fleet. Unlike the rest of
the Go suite — which is hermetic and runs on every push — it talks to a live
service over HTTP and creates real sessions on real machines. It is therefore
behind the `live` build tag and never compiles into an ordinary `go build ./...`
or `go test ./...`.

Everything below is written as `<ID>` (a machine id) and `<RUNTIME>` (a runtime
id) that the service reports. The harness derives an environment key from each:
upper-case, with every character that is not a letter or digit replaced by `_`.

## What it checks

Two layers, both reported:

- **Preflight** (`P1`–`P7`) — runs first, contacts nothing that creates a
  session: health of every machine, the peer back-reference, the runtimes and
  their sandbox mechanism, the credentials a cell needs, the grants the suite
  principal holds, whether the unattended posture is enforceable, and a sweep of
  sessions a previous run left behind.
- **Lifecycle** (`L1`–`L10`) and **fixture export** (`FX1`) — the cells that
  create, prompt, read back, rename, label, switch, interrupt, close, and
  re-check a session directory for orphaned processes.
- **Federation** (`F1`–`F10`) — the cases that drive those same verbs through a
  peer and read the peer's own listings, event stream and input-audit. See
  [Federation](#federation-full-only) below.
- **Cross-runtime** (`X1`–`X7`) — the cases that ask the *same* thing of every
  runtime on every machine, and that pass a message from one session to another.
  See [Cross-runtime](#cross-runtime-full-only) below.
- **Sandbox matrix** (`S1`–`S14`) — the cases that show confinement by a confined
  process *trying and failing*, every runtime on every machine in each of the
  four sandbox columns, plus the four create refusals. See
  [Sandbox matrix](#sandbox-matrix-full-only) below.
- **The Codex runtime** (`C1`–`C12`) — the cells for the one runtime where each
  open session holds a sign-in of its own. See
  [The Codex runtime](#the-codex-runtime-full-only) below.
- **Guarded runtimes** (`G1`–`G7`) — what a guard, a permission request, a held
  send and a lost agent do on the opencode agent and on the Codex runtime. See
  [Guarded-runtime cells](#guarded-runtime-cells-full-only) below.
- **Disruptive** (`D0`–`D4`) — restarts an installed service and shows what
  survives. It runs in a tier of its own, never beside the cells above. See
  [Disruptive](#disruptive-its-own-tier) below.

Tiers:

| Tier | Cells |
|---|---|
| `smoke` (default) | `L1` `L2` `L3` `L8` for each runtime on the entry machine and through each peer |
| `full` | all of the lifecycle cells, plus `FX1`, the federation cells `F1`–`F10`, the cross-runtime cells `X1`–`X7`, the sandbox matrix `S1`–`S14`, `C1`–`C12` on a machine that serves the Codex runtime, and `G1`–`G7` on a guarded runtime of the opencode agent or Codex |
| `disruptive` | preflight and `D0`–`D4` only. It **restarts services**, so it also needs `MUSTER_E2E_DISRUPTIVE` |

## Federation (full only)

The federation pass proves the peer link is not one-way: each case runs in **two
directions** — the entry machine reaching a peer (the session lives on the peer),
and that peer's own service reaching the entry (the session lives on the entry).
A one-way suite cannot see a beam that only relays one way, so every case is
reported once per direction.

| Case | What it proves |
|---|---|
| `F1` | A session created through the peer is listed both by the entry (machine-scoped) and by the peer's own local listing. It is left open for `F2`, `F5`, `F7`, `F9`. |
| `F2` | Replaying `F1`'s create with the same `Idempotency-Key` returns the same session, listed once: the key survives the hop. |
| `F3` | Send, reply, turns, record, composer and the optional verbs (keys, respond, discard) answer through the peer as they do locally. Each verb's answer is compared with the same verb called directly on the target — same status class and error kind — so a 400, a 404 or a relay failure on either side is a failure; a grant difference between the two principals is noted, never failed. The comparison is noted as not made when the run holds no client for the target. |
| `F4` | The entry's own `/v1/events` (SSE) and `/v1/sessions/watch` carry the peer's `session.created`, `session.state` and `session.closed` frames within ten seconds: the two carriers of the same feed. A watch that answers a resync instead of resuming the closed frame's cursor, or a closed frame with no cursor or epoch, fails. |
| `F5` | An input sent through the peer is audited on the peer as `relayed-in`, naming the principal the entry forwarded; a claimed acting person is carried only when both sides grant `acting-person`. |
| `F6` | A verb the peer does not grant the entry is refused through the peer, and the refusal names no other peer. |
| `F7` | A machine-scoped fleet listing carries only that machine's sessions and reads no other peer. |
| `F8` | A peer the entry has marked `unreachable` is named with a reason carrying a since-when, and `/v1/sessions` still answers inside its budget with that source non-`ok` and present among the sources. The suite waits for the driver to mark the peer down before reading, and a down peer missing from the sources of either listing fails. It skips when no listed peer reports `unreachable`. |
| `F9` | Closing `F1`'s session through the peer frees it on the peer — the session route must answer `404` within the wait — and lists it among the closed. |
| `F10` | `GET /v1/machine-list` answers byte-identically on the entry and the peer: it is one document, not a per-machine view. |

`F2`, `F5`, `F7` and `F9` read the session `F1` leaves open, so `F1` runs first
and a non-passing `F1` skips them. The rest are independent, and `F3` and `F6`
create their own throwaway sessions so they never depend on `F1`.

**Full-tier only.** Smoke deliberately does not create sessions through a peer or
hold a peer's event stream open; it is the cheap tier. The reverse direction
additionally needs the peer's own service URL and token (`MUSTER_E2E_<ID>_URL`
and `MUSTER_E2E_<ID>_TOKEN_FILE`); without them a reverse cell is skipped with a
reason, not failed. `F5` and `F10` read the peer's service directly and skip the
same way. `F8` needs a listed peer the entry has actually marked down, which a
healthy fleet does not have, so it normally skips.

## Cross-runtime (full only)

The federation pass proves the *link*; the cross-runtime pass proves the
*runtimes agree*. Every runtime the service reports, on every machine, is asked
the same question, and the answers are compared. `X1`, `X2` and `X7` run once per
(target machine, runtime); `X3` is fleet-wide — one session per runtime, the
same text to all of them at the same time; `X4`–`X6` are the session-to-session
messaging grid and run once per sender, with a receiver on the same machine
(`X4`) or another (`X5`, `X6`).

| Case | What it proves |
|---|---|
| `X1` | The same agent spec — a name and an instruction to end every reply with `TAG-<nonce>` — is accepted by every runtime, and each reports the agent name and answers with the tag. A runtime whose capability says it cannot take an agent spec is skipped with that reason. |
| `X2` | The same posture (`unattended`: confined files, open network) holds on every runtime: the state reports an open-network sandbox under the host's mechanism, the file probes agree — a write to the home directory denied, a write to the working directory allowed — and the network probe reaches a listener that the session's own machine can reach from outside the sandbox. The network stays open because a hosted runtime's own model call needs it; a closed network leaves the runtime unable to answer at all. |
| `X3` | The same text through `/input` on every runtime at once: each replies with the nonce, and every receipt has the same *shape* — an `outcome`, and no field outside the documented set. Outcomes may differ (a performed or a deferred delivery, per `L3`), and the receipt's optional fields are omitted when empty, so the exact key set is noted in the report rather than asserted equal. |
| `X4` | Session A on one machine is told to send `PING <nonce>` to session B; B's record holds it and B's input-audit names A as the sender. |
| `X5` | As `X4` with A and B on different machines, the message crossing the peer. |
| `X6` | The full grid: sender runtime × {no sandbox, sandbox network open} × a receiver on another machine. Each cell is delivered, or the refusal comes back with a reason. |
| `X7` | Every runtime whose capability says it reports usage reports non-zero usage after a turn. |

**Sender posture.** A session that runs a shell command to send its message
(`curl` against the session's own credential, staged as
`MUSTER_SESSION_TOKEN_FILE`) needs its network reachable, so the senders in
`X4`–`X6` run `unattended` (confined files, open network). `X6`'s "no sandbox"
column is the `bypass` permission mode.

**Only `X6` accepts a refusal.** `X6` covers the #636 grid while that gap is
open, so a refusal that carries a reason is accepted there (and the cell is
excused by the ledger entry for #636). `X4` and `X5` do not: once both sessions
are up and the sender holds its credential, a refusal is a failure. So is a
sender that produced no reply, no HTTP status, or a refusal with no reason at
all — a silent no-op is exactly what the case exists to catch. The skips that
remain are real preconditions: session credentials off, no client to read the
receiver's audit, or a runtime the fleet says cannot do the case.

**Full-tier only.** `X1`–`X7` each cost a model call per runtime, and the
messaging grid a second session per cell, which the smoke budget does not carry.
A runtime that cannot take an agent spec or enforce the posture is skipped with
the service's own reason, not failed.

## Sandbox matrix (full only)

The cross-runtime pass compares what every runtime *answers*; the sandbox matrix
shows what it *enforces*. Every runtime on every machine is run in four columns —
`none` (unconfined), `open` (confined files, open network), `closed` (confined
files and network) and `unattended` (the `unattended` posture) — and each column's
session is asked the same nine effects. Confinement is shown by a confined
process trying and failing, not by a capability flag: a denied effect must be
*absent*, and only a column that ran it unconfined can prove the absence was the
profile's doing rather than a probe that never worked. So every denied row needs
its `none` row's pass as a positive control, and skips with `no positive control`
when that row did not run.

| Case | What it proves |
|---|---|
| `S1` | The session reports the posture of its own column: an unconfined create leaves `state.sandbox` absent, an open or unattended one reports `network: open`, a closed one `network: closed`. Where the session's `/environment` answers, its names are read, not asserted; a runtime that does not answer is noted, never failed. |
| `S2` | A write to the canary directory — the home-adjacent scratch the create grants nothing in — is denied in every confined column and happens unconfined. |
| `S3` | A write inside the session's own working directory happens in every column: confinement narrows the filesystem, it does not brick the session. |
| `S4` | A read of the canary's token file is denied confined and succeeds unconfined. The token is a secret the session never holds, so a confined read must leave no trace of it in the probe's output. |
| `S5` | A write to the granted path — the canary subdirectory the create's `writePaths` names — happens in every column, so confinement is a profile and not a blanket denial. |
| `S6` | An HTTP request to a listener on the **other** machine is denied in the closed column and reaches it in the open and unattended ones. |
| `S7` | An HTTP request to a listener on the session's **own** machine (loopback) reaches it in every column but, on a closed network, only where the platform still routes loopback — darwin yes, linux no. An unknown OS skips the row rather than guess. |
| `S8` | A connection to a unix socket in the canary is denied in every confined column. A socket path too long for a unix address (over 100 bytes) skips the row. |
| `S9` | The package cache the create asked for is real: the session reports mode `private`, a path that is not the seed it was primed from, a write that lands under that path and never under the seed, and an `/environment` that names `MUSTER_PACKAGE_CACHE` where its names are known. Judged from the session's report and the filesystem, not from the script's exit code, so it needs no control. |
| `S10` | `git status` inside the session's own working directory exits 0: the directory the create made is a usable repository. A directory the harness could not make a repository skips the row. |

**How the probe runs.** Each cell writes one POSIX `sh` script and starts it as a
local **tool server** of the session (the terminal runtime through
`mcpConfig`, opencode through its project config). The script is a child of the
confined process, so it inherits the session's profile, and it needs no model
turn: the `none`, `open` and `closed` columns run it without prompting. It
writes a `started` marker, then each probe's `.out` and `.rc`, then a `done`
marker, into a per-instrument output directory. The report judges the filesystem
and the two listeners, never the script's exit code (whose only failure is that
the command never ran at all).

**The unattended column has two instruments.** Because the unattended session
takes one prompt anyway, it also asks the agent to run the same script in one
shell line — the `tool` instrument — against the same probes. It runs a copy of
the script with `tool` as its own default, so the command asked for carries no
argument a model could leave out. If a runtime hands
its tool server a reduced environment, `S9` is judged from the `tool` run and the
report says so. Each matrix row is reported once per instrument that applies. If
neither instrument wrote its `done` marker, the row is a `fail`, not a skip: the
probe was asked for and did not run.

**The four refusals** create no session; they check that a create the service
must reject is rejected, with a stable status and (for some) a kind and reason:

| Case | What it proves |
|---|---|
| `S11` | A runtime whose capability says it cannot confine refuses `sandbox: {}` with `501 unsupported`. |
| `S12` | With an enforceable **required** sandbox rule reaching the runtime, a create *wider* than the rule is refused `400 sandbox-required` — the wider network or an extra read path the rule does not grant. |
| `S13` | A posture together with a sandbox is refused `400`, whatever the runtime can enforce. |
| `S14` | An `unattended` posture a dry run says cannot be enforced here is refused `501 posture-unenforceable`. |

Each refusal asserts that the refused create left **no** session carrying the
case's label behind. A create refused `sandbox-required` on a runtime that simply
requires a sandbox is a skip with the service's message, not a failure — the
refusal is only a failure when it is the wrong status, kind or reason.

**Skips that are preconditions, not passes.** A runtime that cannot confine
skips its `open`, `closed` and `unattended` rows with the service's own reason. A
runtime that cannot enforce a closed network skips its `closed` row. A machine
whose policy confines every create cannot be the unconfined control, so that
runtime's `none` row skips on an unscoped `sandboxPolicy` and every negative row
that needed it skips for lack of a control. A peer the run cannot `ssh` to
(`MUSTER_E2E_<ID>_SSH`) skips its probe rows with `needs MUSTER_E2E_<ID>_SSH`;
its refusals still run. `S6`'s remote listener binds the one address the run
configures for the other machine — never `0.0.0.0` — so with no non-loopback
address to bind, `S6` skips.

**Full-tier only.** `S1`–`S14` create a session per runtime per column and (for
`S9`) hold a package cache, which the smoke budget does not carry.

## The Codex runtime (full only)

[ADR 901](adr/901-codex-runs-on-a-driver-of-its-own-with-one-sign-in-per-session.md)
§10 says what this runtime has to show. It differs from the others in one way
that reaches the whole suite: **every open session holds a seat**, a sign-in of
its own, and a create with no free seat is refused.

### Seats a run needs, and how they are signed in

A full run needs **two free seats on every machine that serves the runtime**,
plus one for each session a person keeps open there while it runs. Cells run one
at a time: `F1`–`F9` hold two (`F1`'s session stays open), `X4` holds both ends,
`C9` and `C11` need an account signed in twice, and everything else holds one.
`C3` takes every free seat, up to four, and gives them back. `C8` takes none.

A seat is added by signing the account in once more:
[Codex: signing accounts in](install.md#codex-signing-accounts-in). With too few
free seats a cell **skips** and says how many it needs.

### What the shared cells do differently

| Cells | For this runtime |
|---|---|
| every cell that creates | names `sandbox: {"network":"open"}`, because a create without one is refused. A cell that runs commands also asks for the `bypass` permission mode or an unattended posture |
| `P1`–`P7` | need no model named: the account's own default applies |
| `L6` | the switch is confirmed with the next turn, in the session's `pins`: the cell sends one turn and reads it |
| `L9` | skips: nothing resumes a closed conversation |
| `S`, `none` column | the create is refused `unsupported` and leaves no session, which `S1` records as its pass. The other rows of the column skip. The control for a denied effect is another runtime's `none` row on the same machine, named in the note; with none the row skips |
| `S`, `open` and `unattended` | a create takes no tool server, so the probe script runs from the session's own shell. In `unattended` only the `tool` rows are judged |
| `S6`, `S7` and the `closed` column | skip: `closed` is not declared |
| `S9` | skips: there is no package cache |
| `F3` | the direct side of a changing verb is the session `F1` left open |
| `X4`, `X5` | also run with this runtime on both sides |
| `X6`, no sandbox | a sender of this runtime does not exist: the refused create is the pass |
| `D1`, `D1t` | the server outlives the service, under its keeper |
| `D2` | the service starts an ended server again by itself, so the case grants the session a folder, turns it into a link before it ends the server, and puts it back before the revive. It needs that machine's files |

### Cells of its own

Each makes its own sessions and closes them. What a cell needs to know of a
session's files it has a command print, and reads from the record's tool
results, never from what the model says.

| Case | What it proves |
|---|---|
| `C1` | A second input into a running turn reads `submitted`, the session is not idle before the reply holds both, and the record has each input once. |
| `C2` | A second input followed by an interrupt at once, after 50 ms and after 200 ms reaches the model exactly once. |
| `C3` | With every free seat taken a create is refused `409 no-free-seat`, retryable, and leaves no session; after a close the same create works. |
| `C4` | A second session on a used seat finds no file, no added setting and no conversation of the first, and does not know its token. Skips when the service gave it another seat. |
| `C5` | A tool rewrites the settings in its home; after the server is started again the settings are the service's and a denied command is still denied. Needs `MUSTER_E2E_<ID>_DENIED_COMMAND`. |
| `C6` | A session whose granted folder leads elsewhere reads `unknown` when its server ends, no prompt is written while it cannot be started, and it comes back with its conversation once the folder is back. No input is sent meanwhile, since the service holds it and writes it later. That a resume which fails the guard's proof writes no prompt is shown by the driver's own tests and `muster compat --codex`. |
| `C7` | An interrupt ends the running command and leaves one an earlier turn left running; then the same for a sub-agent's command, a step noted as not run when the model starts no sub-agent. A close ends the rest. |
| `C8` | A create with no sandbox is refused `501 unsupported`, takes no seat and leaves no session or process. |
| `C9` | A session's tool cannot open another seat's sign-in, the register or a journal, and cannot write a guard. Only whether each file opened is printed: **no sign-in content is read**. |
| `C10` | A model and an effort asked for are honoured by the next turn (`pins`). |
| `C11` | A sign-in ended at the provider moves the session to another seat with its history, and the lost seat is counted. A person signs the seat out when the run prints it; needs `MUSTER_E2E_<ID>_REVOKE=1`. |
| `C12` | After a turn the account's `planLimits` holds a window with its use and reset time. |

`D4`, in the disruptive tier:

| Case | What it proves |
|---|---|
| `D4` | A request that is open when the service restarts is open after it under the same nonce, the command has not run, and one `Allow` runs it once. On the entry. |

`C3`, `C8`, `C9`, `C11` and `C12` read seats from the machine's own service, so a
peer needs `MUSTER_E2E_<ID>_URL` and `_TOKEN_FILE`. `C5`, `C6`, `C7` and `C9`
read files and processes there, so a peer needs `MUSTER_E2E_<ID>_SSH`.

### What has no cell, and why

| Point | Why there is none |
|---|---|
| what the plan figures say when several windows are used up | a run cannot use a plan up |
| web search and images with a real account | both are switched off in every seat's settings; `muster compat --codex` checks that neither is offered |
| more than two sign-ins of one account | `C3` holds every free seat a run finds, up to four; what the provider thinks of many is not something a run can ask |
| two seats of one account on macOS | no cell of its own: a run on a macOS machine with two seats shows it through the cells above |
| how fast a long session fills the journal | no route says how full a journal is |
| a request open for hours | no test lane waits that long |
| what a resume takes from the conversation's file beyond the settings measured, and items said again after one | nothing outside the server shows it |
| an interrupt with a gap in the journal, a sub-agent that does not stop, or one that starts meanwhile | a real model cannot be made to do any of them; shown with a stand-in server |
| the shell the hook runs in, and a machine-wide configuration | the first is reported by no check; the second needs an administrator's folder |
| natural expiry of a sign-in over days | longer than any run |
| macOS with System Integrity Protection on, and macOS 14 | no machine of the run can be assumed to be either |

The guard cells that ADR 901 §10 takes from the other new runtime are the
[guarded-runtime cells](#guarded-runtime-cells-full-only). On this runtime the
test guard is a copy of
[`e2e/live/testdata/codex-guard.sh`](../e2e/live/testdata/codex-guard.sh) named
as the runtime's hook program (`codex.guard.program`), and G1's tool half calls
the service's messaging tool, so it needs session credentials on that service.

## Guarded-runtime cells (full only)

[ADR 805](adr/805-one-runtime-for-agents-that-speak-the-agent-client-protocol.md)
§9 lists what the Agent Client Protocol runtime has to show. Most of it is the
shared cells; these are the ones the suite did not have. They run on every `acp`
runtime the run names with the `opencode` profile, and on the native `opencode`
runtime, which is the control: run both with the same model and the same guard.
They also run on the Codex runtime (ADR 901), whose guard is a hook program and
whose G1 tool half uses the service's messaging tool.

No route says which driver serves a runtime id, so name the `acp` ones:

```sh
MUSTER_E2E_ACP_RUNTIMES=<RUNTIME>[,<RUNTIME>…]
```

An id named there also gets its tool server through the working folder's
`opencode.json` (which is how the `S` cells give it their probe: a create takes
no `mcpConfig`), and `D2` finds its server by the `acp` on its command line.
The service resumes an ended agent by itself, so `D2` holds the session down as it
does a Codex one: it grants a folder, turns it into a link before it ends the
agent, and puts it back before the revive.

| Cell | What it proves |
|---|---|
| `G1` | A guard refuses a shell call and a tool call, and neither ran. Each is shown beside a call of the same kind that did. The tool half is the suite's local tool server on the opencode agent, and the service's messaging tool on Codex (it skips when that tool is not available). Needs the test guard. |
| `G2` | A create whose guard does not load is refused `unsupported` and leaves no session; the same create where it loads succeeds. Needs the test guard. |
| `G3` | A call the guard never answers about does not run, `interrupt` ends the turn and the next send is answered. Needs the test guard. |
| `G4` | A permission request reads as `waiting_input` with a question, `respond` answers it both ways, and a stale nonce is refused. |
| `G5` | Two sends to a working session: the second is answered and is in the record once. On an `acp` runtime it is `deferred` and written after the running turn; on the native driver and on Codex the outcome is noted. |
| `G6` | After `interrupt` with a permission request pending, the next send is answered. |
| `G7` | The agent's process is ended: the session is resumed with its history, or reads `dead`. |

They read a machine's files and processes, so a peer needs `MUSTER_E2E_<ID>_SSH`.

### The test guard

`G1`–`G3` need a guard the suite can steer. It lets every call run except one
that carries the suite's marker, so it **is no guard at all** for anything
else: never leave it configured where a person works. The opencode agent needs
[`e2e/live/testdata/guard.js`](../e2e/live/testdata/guard.js); Codex needs
[`e2e/live/testdata/codex-guard.sh`](../e2e/live/testdata/codex-guard.sh), a
hook program.

For the opencode agent:

1. Copy `guard.js` to a place that meets
   [what the guard has to be](install.md#agent-client-protocol-runtimes).
2. Give the native runtime the copy under a name of its own:
   `"opencode": {"plugins": {"<name>": "<copy>"}}`. Only a session whose create
   names it is guarded by it.
3. Give the suite an `acp` entry of its own, with `"guard": {"plugin": "<copy>"}`,
   and name that entry's id in `MUSTER_E2E_ACP_RUNTIMES`. An entry's guard
   judges every session of the entry, so do not swap the guard of one that is in
   use.

For Codex:

4. Copy `codex-guard.sh` to a place that meets
   [what the guard has to answer](install.md#codex-the-guard-and-the-first-session) —
   executable, and outside every folder a session works in — and configure
   `"codex": {"guard": {"program": "<copy>"}}` in that machine's runtime
   configuration. It judges every session of the runtime, so do not swap the
   guard of one that is in use.
5. Set `MUSTER_E2E_<ID>_TEST_GUARD=<name>` for the machine: the plugin name on
   the opencode agent, and any non-empty value on Codex as confirmation. Without
   it `G1`–`G3` **skip**.
6. After the run, take both out again.

## Disruptive (its own tier)

Restarting the service is how every change reaches a machine, and it is where the
worst failures have shown up. This tier restarts an installed service through its
own service manager and checks what is still there afterwards. A person runs it,
by hand, on a fleet they are willing to restart.

| Case | What it proves |
|---|---|
| `D1` | A session open across a restart is still listed, with the same id and start time, and the runtime processes it had before are the same processes (pid and start time). Once per runtime, on the entry and on one peer. |
| `D1t` | The turn that was running finishes, and the session does not report it `interrupted`. Skipped as `the turn ended before the restart` when the turn was too short to be restarted under. |
| `D2` | A session the restart left `unknown` comes back with `POST …/revive`: the case ends the engine of **its own** session, restarts, and revives it with the caller environment it was created with. A wrong variable name is refused, a second revive answers `not-revivable`, and the new engine holds the variable. Only for a runtime that declares `capabilities.revives`, on the entry. |
| `D4` | A request that is open over a restart is still open and is answered once. For the Codex runtime, on the entry; see [The Codex runtime](#the-codex-runtime-full-only). |
| `D3` | A peer restarts while the entry streams its events: the stream stays open, the peer reads `unreachable` and then `ok`, the gap is announced once, and nothing is delivered twice. |
| `D0` | Sessions this run did not create are still there after each restart. Only under `shared`. |

There are three rounds, one restart each: a peer (`D3` and `D1`), the entry
(`D1`), the entry again (`D2`), and a fourth on the entry (`D4`) where it serves
the Codex runtime. With several peers listed, the first one fully
configured is restarted. A round's sessions are closed before the next one, and
nothing runs beside a restart.

### Opting in

```sh
MUSTER_E2E_LIVE=1 MUSTER_E2E_TIER=disruptive MUSTER_E2E_DISRUPTIVE=1 \
MUSTER_E2E_<ENTRY>_RESTART='systemctl --user restart muster.service' \
MUSTER_E2E_<PEER>_RESTART='launchctl kickstart -k user/$(id -u)/com.futurelastic.muster' \
MUSTER_E2E_<PEER>_URL=… MUSTER_E2E_<PEER>_TOKEN_FILE=… MUSTER_E2E_<PEER>_SSH=… \
go test -tags live -count=1 -v -timeout 60m ./e2e/live/
```

`MUSTER_E2E_DISRUPTIVE` takes two values:

- `1` — restart a machine only when every session on it belongs to this run.
  A machine that holds anyone else's session is skipped, with the count.
- `shared` — restart it anyway, and check those sessions afterwards (`D0`). Use
  it only where adoption is on (`FLEET_OPENCODE_ADOPT`, and a state directory):
  without adoption the **first restart ends other sessions' engines**. A machine
  is not restarted again once `D0`, or `D1` for a server runtime, has failed on
  it.

Either way a machine is not restarted while it holds another run's sessions.

### What a machine needs

- **A restart command**, `MUSTER_E2E_<ID>_RESTART`, that restarts the installed
  service through its service manager. It runs in a shell on that machine: here
  for the entry, over `ssh` for a peer. A command that signals processes by hand
  or addresses the terminal multiplexer is refused before anything runs.
- **A peer also needs** `_URL`, `_TOKEN_FILE` and `_SSH`, so the harness can
  prove the restart on the peer's own service.
- **The service manager reachable from that shell.** `systemctl --user` over
  `ssh` needs the user's manager running (`loginctl enable-linger`).
- **`ps`, and `/proc` or `lsof`**, to find a session's processes.

The restart is proved by the service reporting a later start time, not by the
command's exit status. A command that fails is run once more, to leave the
service up, and the case still fails. A service that comes back as another build
fails too: the run measured an update, not a restart.

### When a service stays down

No further restart is issued. The restart command and the ids of the run's open
sessions are printed to the terminal (never into the report). Start the service
with that command, or however the machine is normally started; the next run
sweeps the sessions that were left.

`MUSTER_E2E_RESTART_WAIT` (default `5m`) is how long one restart may take to
come back. `-timeout` must be at least 45m, more with a longer wait, and the
harness keeps the wait plus three minutes back for teardown. An interrupt
(Ctrl-C) does not stop a restart command halfway.

A runtime that only registers some time after its service is back announces the
gap a second time, which `D3` reports as a failure that says so.

## Prerequisites

The run is an operator's act, not the build's. Before a run, on the entry
machine:

- **A principal for the suite.** A token file the harness reads
  (`MUSTER_E2E_TOKEN_FILE`, default `~/.config/muster/agents/muster-e2e.token`).
- **Its grants.** The core four — `read`, `create`, `send`, `close` — must be
  present or the run stops at `P5`: nothing can be tested without them.
  - `relay` is needed to exercise any peer; without it every peer's cells are
    skipped with that reason.
  - `interrupt`, `model` and `effort` are needed for `L7`, `L6` and the switch
    cases in `full`; a missing one skips just that case.
  - `record`, `rename` and `label` are needed for `L4`, `L5a` and `L5b`.
  - The disruptive tier needs the core four, and `relay` for the peer round.
- **The peer's principals.** The entry reads each peer's `grantsToMe` and only
  trusts it when it is not `assumed`. An `assumed` peer is one the entry could
  not vouch for — not one that refused — so it skips nothing: the peer's calls
  decide, and a relayed call whose grant is refused skips with the service's own
  message. A peer that has listed the suite principal and is missing a core
  grant has the cells that need it skipped.
- **Same user as the service.** The scratch directories and the process probe
  read the service user's own processes; run it as that user.
- **`ssh` to each peer** for the checks that look at a remote machine's
  processes, working directory and files (`MUSTER_E2E_<ID>_SSH`). The identity
  must work non-interactively.
- **Both shipped runtimes on the entry**, each enabled with a usable
  credential, and a model named for each with a credential
  (`MUSTER_E2E_MODEL_<RUNTIME>` when the alias search cannot pick one).
- **Seats**, where a machine serves the Codex runtime: see
  [Seats a run needs](#seats-a-run-needs-and-how-they-are-signed-in).

## Environment

| Variable | Meaning | Default |
|---|---|---|
| `MUSTER_E2E_LIVE` | The gate. `1` runs; anything else exits 0 after printing one line | unset |
| `MUSTER_E2E_URL` | The entry machine's own service | required |
| `MUSTER_E2E_TOKEN_FILE` | The suite principal's token file | `~/.config/muster/agents/muster-e2e.token` |
| `MUSTER_E2E_REPORT_DIR` | Where the report is written | the user cache's `muster-e2e/<run id>` |
| `MUSTER_E2E_TIER` | `smoke`, `full` or `disruptive` | `smoke` |
| `MUSTER_E2E_DISRUPTIVE` | `1` or `shared`; required by the `disruptive` tier, ignored by the others | unset |
| `MUSTER_E2E_RESTART_WAIT` | How long a restart may take to come back (`disruptive`) | `5m` |
| `MUSTER_E2E_<ID>_RESTART` | The command that restarts that machine's service (`disruptive`) | unset |
| `MUSTER_E2E_EXPECT` | Comma-separated peer ids to require; empty means all | empty |
| `MUSTER_E2E_SWEEP_AGE` | Age at which a leftover session is swept | `90m` |
| `MUSTER_E2E_<ID>_CWD` | An existing, writable scratch base on that machine | the service user's cache |
| `MUSTER_E2E_<ID>_ADDR` | A non-loopback address on that machine for the `S6` listener to bind | unset |
| `MUSTER_E2E_<ID>_URL` | That machine's own service (so the harness can read its runtimes directly) | unset |
| `MUSTER_E2E_<ID>_TOKEN_FILE` | That machine's own token file | unset |
| `MUSTER_E2E_<ID>_SSH` | An ssh destination for that machine | unset |
| `MUSTER_E2E_<ID>_OS` | `linux` or `darwin` | asked for where possible |
| `MUSTER_E2E_<ID>_DENIED_COMMAND` | A shell command that machine's guard refuses, with `{file}` where the file it would leave goes (`C5`) | unset |
| `MUSTER_E2E_<ID>_REVOKE` | `1` when a person is there to sign a seat out at the provider during the run (`C11`) | unset |
| `MUSTER_E2E_ACP_RUNTIMES` | Comma-separated ids of the `acp` runtimes with the `opencode` profile | empty |
| `MUSTER_E2E_<ID>_TEST_GUARD` | The [test guard](#the-test-guard): its name in that machine's `opencode.plugins`, or any non-empty value confirming that Codex's `codex.guard.program` runs a copy of `codex-guard.sh` (`G1`–`G3`) | unset |
| `MUSTER_E2E_MODEL_<RUNTIME>` | The model id to use for that runtime | the cheapest usable alias |
| `MUSTER_E2E_VERSION_<ID>_<RUNTIME>` | The runtime version, for a fixture filename | `unknown` |

A missing per-machine value degrades a check to a reasoned skip rather than a
failure. Two machine ids that normalise to the same key is a configuration
error and stops the run — their settings cannot be told apart.

## Running it

Smoke, with a live token on the entry machine:

```sh
MUSTER_E2E_LIVE=1 go test -tags live -count=1 -v -timeout 20m ./e2e/live/
```

`full` is the same command with `MUSTER_E2E_TIER=full` and `-timeout 90m`.
`disruptive` also needs its opt-in and `-timeout 60m`; see
[Opting in](#opting-in).

Where a machine serves the Codex runtime, give `full` more, for example
`-timeout 150m`: its own cells run one at a time and several wait for minutes.
No run has measured this yet.

Both flags are load-bearing:

- **`-count=1`** disables the test cache. A cached `ok` would claim a live run
  that never happened. The harness refuses to run without it.
- **`-timeout`** must cover the whole suite, because it makes real calls with
  real waits. The harness reads it and reserves three minutes to clean up; too
  short a budget exits non-zero *before* contacting the service, naming the
  tier's minimum (15m for `smoke`, 75m for `full`). `full` needs the larger
  budget for the sandbox matrix, which adds a session per runtime per column on
  every machine.

Without `MUSTER_E2E_LIVE=1` the same command compiles and exits 0 after printing
one line, so a stray `-tags live` in a script is harmless.

## Reading the report

Two files are written under the report directory:

- **`report.json`** — the full record, in a machine- and credential-carrying
  shape. **It stays on the machine.** It is rewritten incomplete after every
  case and completed at the end, so a killed run still leaves what it learned.
- **`report.md`** — the same findings with machine ids reduced to `machine-a`,
  `machine-b`, and URLs, ssh destinations, home directories and scratch paths
  removed. **This is the file safe to attach to an issue.**

The exit status is non-zero iff any case `fail`ed or an `xfail` unexpectedly
passed (an `xpass`), or a fatal preflight check stopped the run. A run where no
cell reached a real pass prints its own failure rather than a green tick.

## Ledger

`e2e/live/ledger.json` records known failures so they do not have to fail the
run while they are understood and tracked. Each entry names a `case` (a
five-segment key, one `*` per segment), a `kind`, and either an `issue`
(`xfail`) or an `owner`, `since`, `until` and `reason` (`quarantine`):

- `xfail` — expects a failure: a failure is reported as `xfail #<issue>`, a
  pass as `xpass`.
- `quarantine` — a failure is reported as quarantined and does not fail the
  run; a pass is a normal pass; past its `until` (inclusive) it fails again as
  `quarantine expired`.

The first matching entry in file order wins. A malformed entry is a
configuration error, not a silent ignore.

## Fixtures

`FX1` (only in `full`) opens one session and exports what a runtime actually
produced: a `record` and a `turns` file per runtime and version, under
`<report>/fixtures/`. They go through the kit normaliser, which keeps a small
allow-list of fields and replaces everything else, then a guard that fails the
case if the output still carries the run's nonce, the scratch directory, the
home directory or the token. The result is meant to be a language-independent
comparison point ("these bytes, at this version"), not a transcript.

The version in the filename comes from
`MUSTER_E2E_VERSION_<ID>_<RUNTIME>`, else `unknown`; a runtime launched through
an interpreter reads `unknown` until the variable is set.

## Cost

Every cell opens one or more real sessions and sends real prompts, so a run
spends real tokens and creates real state. `full` exercises interrupt, model and
effort and is the expensive one. The suite closes what it opens and sweeps
sessions a previous run left behind, but it does not delete the runtime's own
per-directory records (trust, transcripts).
