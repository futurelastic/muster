# `muster compat` — does this runtime build still behave the way this service assumes?

`muster compat` runs this service's assumptions about the agent runtime
against **one candidate binary** and prints a versioned report. It exists to be
run *before* a fleet takes a new runtime build, not after something has already
quietly stopped working.

It checks one of three runtimes this service drives: the terminal runtime
(`--claude`), the HTTP runtime (`--opencode`) and the Codex app-server runtime
(`--codex`). All are checked the same way — against the candidate by its own
absolute path, in isolation, and judged against a catalogue of the assumptions this
service makes — but they are different drivers, so what each run touches differs and
is described below.

It only reports. Installing, pinning, switching and promoting a runtime build are
the caller's decision; nothing here changes any of them.

## Why it exists

This service does not call a runtime's public API for the terminal runtime. It
drives it through a terminal and reads a small set of things the runtime writes:
the screen grammar its classifiers read, the composer's geometry and wrap width,
how a bracketed paste is handled, the shape of the transcript entries, and the
fields of the runtime's per-process session record. For the HTTP runtime it
speaks the runtime's own HTTP API and decodes the JSON it answers with: the
session record, the session-status map, the message envelope, the permission and
agent lists, the provider catalog and merged configuration, and the event
stream. **No public contract guarantees any of them**, and a new release can
change any of them without raising an error — a changed glyph silently
reclassifies, a moved field silently stops joining, a renamed JSON key silently
decodes to zero. The first sign is a fleet that has quietly stopped delivering or
classifying.

The remedy is to pin one supported build and to test every candidate before the
fleet takes it. This command is the part of that gate that belongs here: the
part that knows what *this service* relies on. What to do with the answer is not
its business.

## Usage

```
muster compat --claude   <absolute path to a claude binary>
                    |  --opencode <absolute path to an opencode binary>
                    |  --codex <absolute path of an unpacked codex app-server package>
                       [--json] [--pack <dir>] [--only <id[,id…]>] [--timeout <duration>]
```

| Flag | Meaning |
|---|---|
| `--claude PATH` | The candidate terminal runtime. It must be an **absolute** path to an executable file. It is resolved through symlinks once and launched by that resolved path — never looked up on `PATH`, because a login shell's `PATH` would silently put the installed build back in front of the candidate. |
| `--opencode PATH` | The candidate HTTP runtime. Also an absolute path, resolved and launched the same way. Exactly one of `--claude`, `--opencode` and `--codex` is required; giving more is a usage error. |
| `--codex DIR` | The candidate Codex package: the absolute path of the **folder** the whole download was unpacked in, not of the server in it. See [below](#isolation--the-codex-runtime---codex). |
| `--json` | Print the schema 1 report as JSON on stdout (and nothing else on stdout). Without it, a table. |
| `--pack DIR` | Save the raw evidence each check produced (see [Pack layout](#pack-layout)). The directory must be new or empty. |
| `--only IDS` | Run only these check IDs, comma-separated. The probes they need are pulled in automatically. The report then carries an `only` field: a partial run is not a certification. An ID that is unknown, or known but not implemented in this build, is a usage error. |
| `--timeout D` | Overall limit for the whole run. Default `20m`. |

Both `--flag=value` and `--flag value` are accepted. Progress goes to stderr, so
`--json` output can be piped.

### Exit codes

| Code | Meaning |
|---|---|
| `0` | Every `must` check passed. |
| `1` | A `must` check **failed**: the candidate does something this service does not expect. |
| `2` | Could not certify: a `must` check could not run (see `error` below), or the invocation was bad. A bad invocation prints no report. |

When a `must` check has failed *and* another `must` check could not run, the exit
code is `1`: a proven failure outranks "could not certify", because retrying
cannot clear it.

## Isolation — the terminal runtime (`--claude`)

A check that needs a session runs it in a **private multiplexer server** started
for that run alone:

- **One door.** The driver is built with a small wrapper script as its multiplexer
  binary, and that script is the only thing that names a socket:
  `env -i <minimal environment> tmux -L <label> -f /dev/null "$@"`. `env -i` matters
  as much as `-L`: it drops `$TMUX`, so no command can fall back to an implicit
  "current server", and it makes the server's own environment — which every
  session inherits — exactly the minimal set below. The harness never runs the
  multiplexer except through that script.
- **Proven before it is trusted.** The server must report the expected socket path
  and list only its own keeper session, or the run stops and every check that
  needs a session is `error`.
- **A minimal environment.** `HOME`, `USER`, `LOGNAME`, `SHELL`, `LANG`, `TMPDIR`,
  `TERM`, a bare `PATH`, and `DISABLE_UPDATES=1` and `DISABLE_AUTOUPDATER=1`, so a
  check can never update the binary it is checking. Nothing else is inherited: not
  the caller's variables, and no `CLAUDE_*` names.
- **Throwaway working directories** under a scratch directory (`/tmp/cfc-<nonce>`):
  a trusted root, with folder trust seeded through the driver's own path so that
  path is exercised too, and two directories outside it — one that is *not* trusted,
  and one the harness trusts itself while leaving the external-imports question
  standing (see [The external-imports question](#the-external-imports-question)).
  Every one carries a project-local setting that turns remote control off — a
  project-local `false` wins over the user's own setting — so no check registers
  anything outside the machine.
- **The candidate by its resolved path**, as the first word of the command line —
  never `claude` looked up on `PATH`.
- **Cheap model settings** for the few checks that need a turn: the smallest model at
  low effort, synthetic nonce-tagged prompts only. The report's `turns` counts them.
- **The service's own sessions are never addressed.** The harness only ever talks
  to the server it started, and finds its own processes by asking that server, not
  the process table. A test runs the whole thing with `$TMUX` pointing at a
  stand-in server that has a session of its own, and requires that server's session
  ids and panes to be identical afterwards.

### Teardown always runs

On failure, on a panic, and on `SIGINT`, `SIGTERM` or `SIGHUP`, on its own deadline
(so a cancelled run still cleans up): the private server is killed, the socket
removed, the throwaway transcript directories and per-process records deleted, any
straggling process ended (only after its pid *and* start time are verified
unchanged, so a recycled pid is never touched), and the scratch directory removed.
Before it stops a session, teardown lets the youngest one reach an age of fifteen
seconds — see [A session must not be killed young](#a-session-must-not-be-killed-young).
Every step is attempted, and every failure is reported: the report is still printed,
the problems go to stderr, and the exit code is `2`. Every deletion is guarded by
the run's own nonce, so a path that does not carry it is never removed. For the one
case teardown cannot cover — the process being killed outright with `SIGKILL` — the
keeper session runs a small watchdog that waits for the process to disappear and then
removes what it left.

### A session must not be killed young

The runtime records every launch in a machine-wide state file and clears the record
once the launch has been alive for about ten seconds, which also clears the count of
failed launches. A launch that dies sooner is counted as a **failed start** by the
next launch, and enough of those switch the runtime's fullscreen renderer off for that
version on the whole machine. That was measured, not inferred: the record appeared one
second after a session started and was cleared, together with the count, at eleven.

A compat run that stopped short-lived sessions could therefore change how every real
session on the machine renders, silently and durably. So teardown lets every session
it started reach fifteen seconds of age before stopping it. It judges by age, not by
reading the runtime's private state, so it does not depend on a key name that may
change. A full run lasts minutes and never waits; only a run that ends within seconds
of a boot does, and only for as long as it has to. The one case this cannot cover is
the process being killed outright (`SIGKILL`), which the watchdog handles without the
courtesy of waiting — at worst one failed start is left behind, which the next
healthy launch clears.

### What a run does leave

- **One folder-trust entry for each trusted throwaway directory a run launched a session
  in** in the runtime's own state file — three in a full run (measured: the file went from
  876 project entries to 879). There is no API to remove one, and editing that file while
  live sessions rewrite it is the race the trust seeder exists to survive. The third entry
  is the imports directory's, and it carries the trust answer only, on purpose.
- **The model turns it spent**, against whatever account the runtime is signed in to.
- While it runs, the throwaway sessions are visible to anything that lists the
  runtime's per-process records, as any session is. They are removed afterwards.

Two lines on stderr are expected in every full run and are not a problem:
`tmux: trust-seed: trustseed: refusing …/u: outside every configured root`, and the same for
`…/i`. That is the driver's trust seeder declining the two directories that sit outside its
root on purpose: `u`, which lets the folder-trust dialog appear, and `i`, which the harness
trusts itself so that only the external-imports dialog can appear.

A run restricted with `--only` to checks that need no session (the static ones) never
starts a server and creates no scratch directory.

## Isolation — the HTTP runtime (`--opencode`)

The candidate's own version chooses the wire, as it does for a session: a 1.x
build is checked over the 1.x routes and a 2.x build over `/api/…`
([ADR 575](adr/575-opencode-2x-wire.md)), under the same eight check IDs. A build
the service does not yet run is judged too — certifying is not supporting, and the
set of versions a machine may run is unchanged.

The HTTP runtime is driven through its own server, started for that run alone and
never the service's own:

- **A server of its own.** The harness starts `opencode serve` on a free port with
  its own throwaway working directory, and talks only to that server. It never
  addresses the service's sessions or any other server.
- **A minimal environment.** The server is started with a small environment built
  for the run — a session `HOME`, `TMPDIR` and `XDG_*` inside the scratch
  directory, a bare `PATH`, and `OPENCODE_DISABLE_AUTOUPDATE=1`, so a check can
  never update the binary it is checking. Nothing else is inherited.
- **The version probe is isolated too.** `<candidate> --version` is run in a
  scratch directory of its own, with `HOME`, `TMPDIR` and `XDG_*` pointing inside
  it, so a runtime that writes a cache or a config while answering the probe
  cannot touch the caller's home.
- **The candidate by its resolved path**, as the first word of the serve command —
  never `opencode` looked up on `PATH`.
- **The service's own server is never addressed.** The harness only ever talks to
  the port it started.
- **Teardown always runs**, on failure, on a panic, and on the run's own deadline:
  the server is stopped and the scratch directory removed.

The static check (`O-SESSIONCONFIG`) needs no server at all: it drives the
driver's own `writeSessionConfig` into a throwaway directory and reads what it
wrote, and reads the serve command the driver would build for a bypass session —
neither of which starts anything. A run restricted with `--only` to it never
starts a server.

### A 2.x candidate runs one turn, against a model the check serves

2.x stores no user message unless a turn runs, so a 2.x run makes one. The model
is a small server inside the check, on a loopback port: the session's
configuration names it and disables every other provider, the runtime's hosted one
included. No credential and no account is used and nothing is spent, so the
report's `turns` stays `0`.

The turn asks for one shell call (`echo`) from an agent that must ask first. The
check therefore sees a real permission ask, answers it, sees the session listed as
running while it is parked, and reads the finished messages and the turn's events.

Each 2.x answer is judged twice: as the runtime sent it, so a change is named by
its 2.x path (`data[0].action`), and as the driver's translation hands it on,
against the 1.x shape the driver decodes.

| Check | 1.x | 2.x |
|---|---|---|
| `O-SESSION` | `POST /session`, `GET /session/{id}` | `POST /api/session`, `GET /api/session/{id}`; a new session must hold no stored permission rules |
| `O-STATUS` | `GET /session/status` (normally empty) | `GET /api/session/active`, with the parked session in it |
| `O-MESSAGE` | a seeded user message and tool call | `GET /api/session/{id}/message`, after the turn |
| `O-PERMISSION` | `GET /permission` (empty) | `GET /api/permission/request` with the ask, and the reply to it |
| `O-AGENT` | `GET /agent` | `GET /api/agent`; every agent carries the configuration's marker rule |
| `O-CONFIG` | `GET /config/providers`, `GET /config` | `GET /api/config`, `/api/provider`, `/api/model`, each naming the check's model |
| `O-EVENT` | the first frame of `GET /event`, if any | the events of the turn on `GET /api/event` |
| `O-SESSIONCONFIG` | the written configuration, argv, and a session that names a plugin | the written configuration, argv, environment, and a session that names a plugin |

**Not checked on 2.x:** a failed or interrupted message, attached files, reasoning,
model variants, question forms, sub-agents, message paging, and the routes that set a
session's agent, context and instructions. The candidate may refresh its public
model list when it starts. A pre-release version string may not match the one its
`/api/info` reports, and such a build reads "could not run", as it would for a
session. Measured on Linux; not on macOS or Windows.

### What an HTTP run does not claim on 1.x

The message envelope is pinned on a real record: before the list is read, the
probe asks the runtime to store a user message and a tool call — `POST
/session/{id}/message` with `noReply`, and `POST /session/{id}/shell` — neither
of which runs a model turn, and `O-MESSAGE` passes only when the list holds both.
Those two calls still need the runtime to resolve a model, so the compat session
enables the built-in provider its own default policy would disable; a runtime
with no provider available answers them `500` and the seeding probe reports it, so
`O-MESSAGE` reads `error`, never a pass on an empty list. A list the runtime left
empty is an `error` too: there would be nothing in it to compare. What those two
calls do not produce — assistant summaries and `step-finish` parts — is named
under [Not checked](#not-checked). No probe can make the runtime park on a
permission ask, so `O-PERMISSION` pins the ask shape on an empty list and its
detail says the entry shape was not observed; the same holds for an empty
session-status map in `O-STATUS`. `O-EVENT` is warn-only for the same reason: an
event arrives only when something happens, and none may arrive within a check's
window. The checks judge the shape of what the runtime answers; whether a given
turn would populate every field is out of scope.

## Isolation — the Codex runtime (`--codex`)

The checks run **this service's own driver** on the candidate: a session is created, written
to, killed and started again as the service does it, with the real keeper and the real
sandbox ([ADR 901](adr/901-codex-runs-on-a-driver-of-its-own-with-one-sign-in-per-session.md)).
What they protect above all is the guard, the operator's program that judges every tool call:
a build that quietly stops asking it would run sessions with none. The rest ask whether what
the driver reads from the server still comes as it reads it: the delivery of a message, the
refusals in words, an interrupt, the approval requests, the messaging tool, models, the record,
usage and a lost sign-in. A run takes about half a minute on the pinned release.

### Getting a candidate

Download `codex-app-server-package-<system>.tar.gz` of the release for the system you check,
compare its digest with the published one, and unpack it whole into a new folder: the
programs beside the server are what runs a tool call.

```
mkdir candidate && tar -xzf codex-app-server-package-<system>.tar.gz -C candidate
muster compat --codex "$PWD/candidate"
```

`scripts/codex-package.sh <folder>` does it for the release this service runs now. A release
has a build for each system, and a pass on one says nothing of another: run it on each system
that is to take the build. The host must be able to confine a session, as for the runtime
itself; on one that cannot, every check is `error`.

The candidate may be of any version. The service runs its one supported release only and goes
on refusing every other, whatever this command says of it.

### What a run touches

- **A state directory of its own**, in a new private folder under the system's temporary one,
  with a guard, the sessions' working folders and a record of what the guard was asked. The
  service's sessions, sign-ins and files are not touched.
- **No account and nothing spent.** The sign-in is made up. The model, and the few routes of
  the provider's backend the server asks, are served by the check on loopback: each scripted
  message has the model call a tool and then end. The driver still demands the provider it
  always demands; only that provider's address is another. `turns` stays `0`.
- **The model does what a check set.** A scripted message has it call tools, start a sub-agent,
  or be refused by a usage limit or its sign-in. Some checks keep a session of their own.
- **No other network.** The server gets a proxy that refuses everything and writes down which
  host was asked for, and any host fails `CX-HOSTED`. A program that ignores its proxy
  settings is not caught that way.
- **One start outside the sandbox.** The control of `CX-RESUMEFILE` starts the server twice as
  a sign-in does, on a home of the check's own, and asks it one question. No turn runs in it.
- **Teardown always runs**, also after a failed check, a panic or a signal: the sessions are
  closed as the service closes them, and the private folder is removed.

### What counts as evidence

A denied call that left no file proves nothing if the call was never made. So a check passes
only when the guard's own record shows that it was asked and the model was told of the
refusal, and calls the guard allows are made beside it and must run. Where that evidence is
missing the check is an `error`. A session that is refused at its start is a **failure** of
`CX-PROOF`, and the checks that need a session are then `error`.

`CX-RESUMEFILE` needs a control for the same reason. It changes the conversation's file in the
form the pinned release reads settings from, and a resume that names no setting must then
follow the file. If it does not, the change did not reach this build, and nothing is known of
what the build would take from the file: that is an `error` for a person to look at, not a pass.

The checks of turns read what a call leads to, so they first show that a command the model calls
runs at all. Where it does not, they are `error` and not `fail`.

`CX-ITEMS` and `CX-TOOLS` only warn, and a run where they alone fail exits `0`. A failure of
`CX-TOOLS` names a tool the guard was not asked about: read it before you take the build.

### What a Codex run does not claim

- It proves the program and not a model's habits: what a real model does with these tools is
  outside it.
- Nothing of a real account: plans, its list of models, several limits at once, a sign-in that
  is renewed or revoked. A lost sign-in is played by a refused renewal.
- `CX-HOSTED` knows the hosted tools by the names the pinned release gives them. A tool with a
  name this service does not know does not fail the check. It is named in the detail, for a
  person to look at.
- That a message around a turn's end is never lost or doubled: `CX-DELIVERY` sends 40 of them.
  One that comes back after its turn's end fails the check, and none in 40 is a sample, not a
  proof. The detail says how many were taken.
- Which shell runs the guard is not reported. `CX-HOOKENV` names the shell of the tools, and
  shows that whatever runs the guard reads neither the home nor the settings meant for them.

A gate that fails because `account/read` did, on a build that is otherwise fine, most likely
means that the check's stand-in for the provider's backend is out of date, and the detail says so.

## The report

The report is a **public, versioned contract**. This is a complete example:

```json
{
  "schema": 1,
  "claude": {
    "path": "/path/to/claude",
    "version": "9.9.9",
    "resolved": "/path/to/versions/9.9.9",
    "sha256": "0000000000000000000000000000000000000000000000000000000000000000",
    "arch": "x86_64"
  },
  "colabFleet": {
    "version": "v0.0.0",
    "commit": "abc1234"
  },
  "checks": [
    {
      "id": "F-LIMIT",
      "gate": "warn",
      "pass": true,
      "error": false,
      "detail": "all 4 marker strings are present · relied on by: internal/drivers/tmux/classify.go#usageLimit",
      "reliedOn": ["internal/drivers/tmux/classify.go#usageLimit"]
    }
  ],
  "turns": 0,
  "pass": true,
  "durationMs": 1075
}
```

<!-- compat:fields:begin -->
| Field | Type | Required |
|---|---|---|
| `schema` | integer | required |
| `claude` | object | required |
| `claude.path` | string | required |
| `claude.version` | string | required |
| `claude.resolved` | string | additive |
| `claude.sha256` | string | additive |
| `claude.arch` | string | additive |
| `runtime` | string | additive |
| `opencode` | object | additive |
| `opencode.path` | string | additive |
| `opencode.version` | string | additive |
| `opencode.resolved` | string | additive |
| `opencode.sha256` | string | additive |
| `opencode.arch` | string | additive |
| `codex` | object | additive |
| `codex.path` | string | additive |
| `codex.version` | string | additive |
| `codex.resolved` | string | additive |
| `codex.sha256` | string | additive |
| `codex.arch` | string | additive |
| `colabFleet` | object | additive |
| `colabFleet.version` | string | additive |
| `colabFleet.commit` | string | additive |
| `colabFleet.modified` | boolean | additive |
| `checks` | array | required |
| `checks[].id` | string | required |
| `checks[].gate` | string | additive |
| `checks[].pass` | boolean | required |
| `checks[].error` | boolean | additive |
| `checks[].detail` | string | required |
| `checks[].reliedOn` | array | additive |
| `turns` | integer | additive |
| `pass` | boolean | required |
| `only` | array | additive |
| `durationMs` | integer | additive |
<!-- compat:fields:end -->

The **required core** — the fields a caller may rely on — is `schema`,
`claude.path`, `claude.version`, `checks[].id`, `checks[].pass`, `checks[].detail`
and the top-level `pass`. Everything else is additive: a caller must ignore
fields it does not know.

The report always carries the `claude` object, because it was the first runtime
and its fields are the required core; an `--opencode` run leaves it empty and
fills the additive `opencode` object with the same candidate identity, and sets
`runtime` to `opencode` so a caller can tell which runtime the report judged. A
`--codex` run does the same with `codex`: `path` is the package's folder, `version` the one
in its description, and `sha256` and `arch` are those of the server program in it.
The checks are the ones that runtime's suite implements, drawn from the same
catalogue.

### `error` is not a failure

`pass: false, error: false` means the candidate **behaved differently** from what
this service expects. `error: true` means the check **could not run** — the
environment failed, a timeout left no evidence either way, or a probe it depends
on did not complete. The two are reported apart on purpose so a caller can retry
an error and reject a failure. `error: true` always comes with `pass: false`.

### Gates

Each check has a gate, taken from the catalogue and never chosen by the check:

- **`must`** — anything the driver needs in order to deliver, confirm, classify a
  dialog or identify a session. A `must` check that fails or cannot run keeps
  the top-level `pass` `false`.
- **`warn`** — cosmetic, or a path that is not live yet. Reported; never changes
  the verdict or the exit code.

The top-level `pass` is true when every `must` check passed with no `must` error.
A report that judged no check at all does not pass.

### Partial runs

A run restricted with `--only` carries an `only` array. Its `pass` says the checks
it ran passed; it says nothing about the rest, and is not a certification.

## Versioning

- **Any change to the shape bumps `schema`.** That means removing, renaming or
  retyping a field, or changing what a field means.
- **Adding a field does not.** Callers ignore what they do not know.
- **A check ID is stable once shipped.** Renaming or removing one is a schema bump.
  The list of shipped IDs is `internal/compat/testdata/shipped-ids.txt`, and a test
  fails when a listed ID is missing from the catalogue, when a catalogue ID is not
  listed, or when the file's `schema` header does not match the code — so a rename
  cannot happen by accident.
- A check's `gate` may change without a bump; the gate is data, not shape.

| Schema | What changed |
|---|---|
| 1 | The first version. |

## The check catalogue

Every check names the driver code that depends on the behaviour it asserts. That
text is written once, in the catalogue in `internal/compat/catalogue.go`, and
appears in three places that tests hold together: the ` · relied on by: …` suffix
of every report `detail`, the additive `reliedOn` array, and this table. A
rename in the driver that leaves a `relied on` entry pointing at nothing fails the
build.

<!-- compat:catalogue:begin -->
| ID | Gate | What it asserts | Relied on by |
|---|---|---|---|
| `F-LIMIT` | warn | The candidate still contains the usage-limit notice wording the screen classifier recognises. Static text only: the screen cannot be produced on demand. | `internal/drivers/tmux/classify.go#usageLimit` |
| `F-APIERR` | warn | The candidate still contains the API-error wording the classifier reads to tell a failed turn from a finished one. Static text only: the screen cannot be produced on demand. | `internal/drivers/tmux/classify.go#lastTurnFailed` |
| `H-RC` | warn | The candidate still contains the four remote-control footer labels the control-channel reader maps. Static text only: a check never attaches a bridge, and the wording being present does not prove where the runtime draws it. | `internal/drivers/tmux/controlchannel.go#controlStates` |
| `H-RCREC` | warn | The candidate still contains the wording of the entries the control-channel reader takes from the runtime's own record: the one written when the channel comes up, the one written when it is disconnected, and the record's subtype for the first. Static text only: a check never attaches a bridge, and the wording being present does not prove where the runtime draws a label. | `internal/drivers/tmux/controlchannelrecord.go#classifyControlRecordLine` |
| `F-FEEDBACK` | warn | The candidate still contains the wording of the feedback-draft card's states the driver recognises: the send confirmation, the send error, the question about turning drafts off, the queued count and the /feedback panel's title. Static text only: no probe can make an agent draft feedback. | `internal/drivers/tmux/feedbackcard.go#parseFeedbackStatus` |
| `F-USAGE` | warn | The candidate still contains the names of the per-request usage fields the driver reads from the runtime's record — the input, output, cache-read and cache-write token counts — and the marking that sets a delegated agent's own requests apart from the session's. Static text only: the record is written by a live turn and a check never has one, and the names being present does not prove where the runtime writes them. | `internal/drivers/tmux/usagerecord.go#usageEntry` |
| `F-OPENTASKS` | warn | The candidate still contains the wording the driver reads background tasks from in the runtime's record: the result fields of a command or agent sent to the background, the sentence of an MCP call moved there, the completion notice's tag, the mark of an agent's interim notice and the row a cleared conversation leaves. A reworded one makes a session read as waiting for nothing. Static text only: the record is written by live turns and a check never has one, and the words being present does not prove where the runtime writes them. | `internal/drivers/tmux/opentasks.go#openTaskRow` |
| `F-DIALOG` | warn | The candidate still contains the reason the runtime prints on the overflow row of a write-permission dialog a hook flagged, which the classifier needs to read past that row to the dialog's footer. Static text only: no probe can make a hook flag a write, and the footer's own words are composed at run time and cannot be searched. | `internal/drivers/tmux/classify.go#isDialogOverflowNotice` |
| `F-SIGNIN` | warn | The candidate still contains the wording of the two options of the screen a new session stops on when its credential is refused ("Retry now" and "Sign in again"), which the classifier names as a sign-in-required prompt. Static text only: no check can make a credential be refused, and the words being present does not prove they sit on one screen. | `internal/drivers/tmux/classify.go#classifyPromptKind` |
| `F-ACCOUNT` | warn | The candidate still contains the wording of the account-changed dialog's options ("Change login" and "Continue, and don't ask again for"), which the classifier names as an account-changed prompt rather than a tool permission. Static text only: no check can cause an account change, and the words being present does not prove they sit on one screen. | `internal/drivers/tmux/classify.go#classifyPromptKind` |
| `F-HOOKROLE` | must | What a Stop hook writes and exits 2 with reaches the model in the `user` role and no other: how a message that waits for a session's next turn is handed over (#749). The candidate is run once in print mode against a stand-in model endpoint on loopback, with a home directory of its own, so no account is used. | `internal/nextturn/hook.go#isStopFeedback`, `internal/drivers/tmux/nextturn.go#nextTurnCommand` |
| `F-STOPTASKS` | must | A Stop hook is told, in `background_tasks`, of a background command and of a sub-agent that still run when a turn ends, and of none once both have ended: how a session that waits for an answer is told that the other one is finished, and not before (#718). A runtime that leaves a running helper out would have it told too early. The candidate is run once in print mode against a stand-in model endpoint on loopback, with a home directory of its own, so no account is used. | `internal/nextturn/hook.go#HookInput`, `internal/drivers/tmux/stops.go#stopReading` |
| `F-PERM` | must | After Tab on the highlighted "Yes" of a tool-permission dialog, that row — and no other — draws the one-cell reverse-video cursor by which respond tells a text row from a chosen one (#846). The candidate is run against a stand-in model endpoint on loopback that answers a marked prompt with one Bash tool call, so the runtime asks permission for it; the session gets a home directory of its own, so no account is used and nothing is spent. | `internal/drivers/tmux/respond_freetext.go#textCursorOnHighlight`, `internal/drivers/tmux/respond_freetext.go#drawsCursor` |
| `F-PROMPTHOOK` | warn | A `PermissionRequest` hook is handed a question, a new file and a sub-agent's command under the field names this driver reads, each matching the dialog the candidate draws for it, and `PostToolUse` and `UserPromptSubmit` run as read: how a prompt's words are taken from the runtime while the screen wraps or cuts them off (#663). A renamed or dropped field leaves the prompt read from the screen alone, which is why this warns and does not gate. The candidate is run against a stand-in model endpoint on loopback, with a home directory of its own, so no account is used and nothing is spent. | `internal/promptevent/spool.go#HookInput`, `internal/promptevent/match.go#Apply`, `internal/drivers/tmux/promptfacts.go#promptHooks` |
| `F-MODE` | warn | The driver reads the permission mode a live session shows: a session created with the permission mode `default` reads as default and one started in bypass-permissions mode reads as bypass, and the candidate still contains the wording of the accept-edits, plan and auto indicator rows. What a session created without a mode comes up in is reported as an observation and never judged: it is the runtime's own default. The other three modes cannot be entered without pressing keys in a session other checks share, so their wording is checked statically. | `internal/drivers/tmux/permissionmode.go#permissionModeOf` |
| `C1` | must | A working directory the driver seeds as trusted starts without the folder-trust dialog, and without the external-imports dialog although its instruction file imports a file from outside it, so a session created there reaches its composer on its own. | `internal/trustseed/trustseed.go#Seeder`, `internal/trustseed/trustseed.go#seededKeys` |
| `F-STATELOCK` | must | A save of the runtime's state file waits while the lock the service writes under (`<state file>.lock`, beside the path the runtime is given) is held, then lands in that same file and keeps what was written under the lock: how the folder-trust answer of a create survives the saves of the sessions already running (#981, #1002). The candidate saves with `mcp add` in home directories of its own, once into a default state file that is a link and once into an account folder's, so no account is used and nothing is spent. | `internal/trustseed/lock.go#LockRuntimeState`, `internal/accountfolder/accountfolder.go#Folders` |
| `F-TRUST` | must | A directory outside the trust root shows the folder-trust dialog, which the driver classifies as such, reads as an unnumbered menu, and can find exactly one affirmative option in. Observed only: the dialog is never answered. | `internal/drivers/tmux/classify.go#classifyPromptKind`, `internal/drivers/tmux/tmux.go#affirmativeOption` |
| `F-IMPORTS` | must | A directory that is trusted but was never approved to import from outside itself, and whose instruction file does, shows the external-imports dialog, which the driver classifies as such, reads as an unnumbered menu with the decline highlighted, and can find exactly one affirmative option in. Observed only: the dialog is never answered. | `internal/drivers/tmux/classify.go#classifyPromptKind`, `internal/drivers/tmux/tmux.go#consentableKinds`, `internal/drivers/tmux/tmux.go#affirmativeOption` |
| `B5` | must | A session started in bypass-permissions mode reaches its composer with no acceptance screen in the way; the driver's own launch settings carry the setting that suppresses it (#601). | `internal/drivers/tmux/tmux.go#claudeCodeCommand`, `internal/drivers/tmux/launchsettings.go#withBypassConsentSuppressed` |
| `F-BYPASS` | warn | The bypass-acceptance screen, when it can be produced, is classified as such; otherwise the wording of its two options is still present in the candidate. Observed only: it is never answered. | `internal/drivers/tmux/tmux.go#acceptanceScreen` |
| `B-CONFIG` | must | A session started with only the configuration its create names (--setting-sources project and --strict-mcp-config) runs the working directory's project-settings hook and starts the tool server named with --mcp-config, and runs neither a local-settings hook nor a tool server from the project's own .mcp.json; the same session without those two switches runs all four. The user settings layer is excluded by the same switch but cannot be planted here, because the run shares the real account's settings, so the local layer stands for it. | `internal/drivers/tmux/tmux.go#claudeCodeCommand` |
| `D1` | must | The runtime's per-process session record appears within fifteen seconds of launch carrying the fields this service reads, with the expected types and values. | `internal/drivers/tmux/terminalpath2_transcript.go#processSessionRecord` |
| `D3` | must | The record's process start time (UTC text, or on Linux clock ticks since boot) corroborates the running process, so the record can be trusted to belong to that process and not to a recycled pid. | `internal/drivers/tmux/terminalpath2_transcript.go#parseProcessSessionRecordStartTime` |
| `D4` | must | With remote control off, the record carries no bridge id and the screen shows no control-channel label. The negative half only: the positive half needs a bridge, which a check never creates. | `internal/drivers/tmux/controlchannel.go#controlChannelOf` |
| `F-COMPOSER` | must | The composer is the prompt glyph between two rules, an empty composer reads as empty even when a dim placeholder is painted in it, and a typed draft reads back exactly. | `internal/drivers/tmux/classify.go#composerText` |
| `F-MLDRAFT` | must | A multi-line draft pasted into the composer reads back as the text that was pasted. | `internal/drivers/tmux/composertext.go#composerMatchesText` |
| `F-PASTEMARK` | must | A long multi-line paste collapses to a [Pasted text #N +M lines] marker and one long line to a bare [Pasted text #N] marker, and both are counted the way delivery confirmation counts them. | `internal/drivers/tmux/tmux.go#markerCounts`, `internal/drivers/tmux/tmux.go#composerHoldsCollapsedPaste` |
| `F-WRAP` | must | A draft longer than a row wraps onto rows of one width, and the wrapped rows read back as the text that was pasted. | `internal/drivers/tmux/composertext.go#composerRegion` |
| `G6` | must | The prompt-mode characters behave as the input guard and the classifier assume: a leading ! in an empty composer enters shell mode, which the driver reads as a composer holding input that opens with "!" (unsent input), while the same text after a space, and a slash after a space, stay plain prompt text. | `internal/drivers/tmux/inputguard.go#refuseAsRuntimeSyntax`, `internal/drivers/tmux/classify.go#isShellModeRow` |
| `G1` | must | A send lands in an idle session and is confirmed as its own user turn by the runtime's transcript, exactly once, for short, long, multi-line and control-byte text, and the session comes back to an empty composer. | `internal/drivers/tmux/terminalpath2_transcript.go#transcriptTailScan` |
| `G2` | must | Bracketed paste is on at the composer, and a long single line, a long multi-line paste and text with control bytes each arrive whole and exactly once, with the control bytes removed as the sanitiser assumes. The flag is read through the multiplexer, so on tmux 3.7 or newer it must read `1`. On an older tmux it reads empty and cannot be asked (#333); the check then asks for the evidence only a bracketed paste leaves — a 40-line paste and a 900-byte single line each collapse into the runtime's one paste marker — on top of the same exactly-once sends (#334). That is how a send on an older tmux is proven: run `muster compat` with `FLEET_TMUX_BIN` pointing at it. An unbracketed arrival was measured to look different (a long paste lands as raw rows with no marker, and nothing submits it by itself), which is what lets this check tell the two apart; a short paste lands the same either way, and a send's own pre-Enter read-back is not claimed to catch the long one. | `internal/drivers/tmux/terminalpath2.go#sanitizeForBracketedPaste` |
| `E-USER` | must | The user turn the runtime records for a send carries the fields delivery confirmation reads: message content, a human origin, a typed or queued prompt source, and no meta, sidechain or summary marking; and the `uuid` and `timestamp` that tie a delivery to its entry. | `internal/drivers/tmux/terminalpath2_transcript.go#extractTranscriptCandidate`, `internal/drivers/tmux/deliverylink.go#linkCandidates` |
| `E-PASTE` | must | A long or collapsed paste is recorded as the real text, wrapped or not, and unwraps to exactly the text that was sent; a marker alone is not enough. | `internal/drivers/tmux/terminalpath2_transcript.go#normalizeTranscriptText` |
| `E-NAME` | must | The transcript is a file named for the session id whose custom-title is the session's name, within the lines the driver reads. | `internal/drivers/tmux/conversation.go#readRecordEntry` |
| `E-SLUG` | must | A working directory containing a dot, an underscore, a space and a non-ASCII letter is recorded in the directory the driver derives by replacing every non-alphanumeric character. | `internal/drivers/tmux/conversation.go#recordDirFor` |
| `B2` | must | The -n value names the per-process record and the transcript's title, and the driver joins the session to its conversation by that name, with remote control off. | `internal/drivers/tmux/conversation.go#conversationStore` |
| `B7a` | must | A system-prompt file passed with --append-system-prompt-file is honoured: an instruction in it shows in the reply. | `internal/drivers/tmux/tmux.go#claudeCodeCommand` |
| `D2` | warn | The record's status moves off idle while a turn runs and back, with statusUpdatedAt advancing at each change. Nothing in this driver reads it yet, so this is warn-only: it is the record's own liveness signal. | `internal/drivers/tmux/terminalpath2_transcript.go#processSessionRecord` |
| `H-RENAME` | warn | Whether, and after how long, a programmatic rename — the driver's own Rename followed by its own SyncTitle, delivered via the composer exactly as the service delivers it — is followed by a custom-title transcript entry naming the session's new id. SyncTitle already degrades honestly to pending when this has not happened within its own four-second window; this is warn-only because that degradation, not this finding, is what the driver relies on. It reads for far longer than that window so a runtime that is merely slow to write the entry is not reported the same as one that never does. | `internal/drivers/tmux/titlesync.go#transcriptTitleScan` |
| `M-SEND-RO` | must | A send into a session delivers while a read-only client is attached to the multiplexer, as the service's own control clients are and as a person's read-only watch is. On tmux 3.7c a send that names no client of its own is refused with "client is read-only" whenever one is attached, which is every send to every session (#543). This judges the multiplexer, not the candidate, so run it against each multiplexer the service is deployed on, with `FLEET_TMUX_BIN` pointing at it. | `internal/drivers/tmux/cmdchannel.go#withoutTargetClient` |
| `O-SESSION` | must | The candidate's session record still carries the fields this driver reads — id, directory (`location.directory` on 2.x), title, agent, parentID and the created and updated times — on the create response and on a read-back, so a session can be created and joined to its directory. | `internal/drivers/opencode/client.go#wireSession`, `internal/drivers/opencode/client.go#wireTime`, `internal/drivers/opencode/wire2_session.go#wire2SessionToWire1` |
| `O-STATUS` | must | The candidate still says which sessions are running in the shape this driver reads — on 1.x an object keyed by session id with a type string and the retry fields beside it, on 2.x the map of running sessions, observed with a session parked on an ask in it — so a supervisor can tell a running turn from an idle one. | `internal/drivers/opencode/client.go#wireStatus`, `internal/drivers/opencode/client.go#statusMap`, `internal/drivers/opencode/wire2_session.go#wire2ActiveToStatus` |
| `O-MESSAGE` | must | The candidate's message list still answers in the shape this driver reads — on 1.x the {info, parts} envelope, on 2.x a list of entries told apart by type, which the driver turns into that envelope, checked on one real turn's user message and completed shell call — so delivery confirmation and usage can be read from the runtime's own record. | `internal/drivers/opencode/client.go#wireMessage`, `internal/drivers/opencode/client.go#wireMessageInfo`, `internal/drivers/opencode/client.go#wirePart`, `internal/drivers/opencode/wire2_message.go#wire2MessageToWire1` |
| `O-PERMISSION` | must | The candidate's permission list still answers with the ask shape this driver reads — id, sessionID, and permission and patterns (`action` and `resources` on 2.x, observed on a real ask that is then answered) — so a session parked on a tool ask can be told apart from one that is merely busy. | `internal/drivers/opencode/permission.go#wirePermissionAsk`, `internal/drivers/opencode/wire2_ask.go#wire2PermissionListRoute`, `internal/drivers/opencode/wire2_ask.go#wire2PermissionReplyRequest` |
| `O-AGENT` | must | The candidate's agent list still answers with the entry shape this driver reads — a name, a model pin of provider and model id when the agent carries one, and on 2.x the configuration's own rules on every agent — so an agent pin can be judged before a session is created. | `internal/drivers/opencode/agents.go#wireAgent`, `internal/drivers/opencode/wire2_create.go#wire2AgentListRoute`, `internal/drivers/opencode/wire2_create.go#wire2CarriesMarker` |
| `O-CONFIG` | must | The candidate's provider catalog and merged configuration still answer with the shapes this driver reads — on 1.x a providers list with a per-provider default and a configuration object that may name a model, on 2.x the configuration's documents, the provider list and the model list — so a create can be checked against what the runtime would accept. | `internal/drivers/opencode/catalog.go#wireProviders`, `internal/drivers/opencode/catalog.go#wireConfig`, `internal/drivers/opencode/wire2_config.go#wire2ConfigRoute`, `internal/drivers/opencode/wire2_config.go#wire2ProviderSet`, `internal/drivers/opencode/wire2_config.go#wire2ModelList` |
| `O-EVENT` | warn | The candidate's event stream still frames each event as this driver reads it — a type and a properties object on 1.x; a type and a data object on 2.x, where the events of one turn must arrive. Warn-only: on 1.x an event arrives only when something happens, and none may arrive within a check's window. | `internal/drivers/opencode/subscribe.go#busEvent`, `internal/drivers/opencode/wire2_event.go#wire2BusEvents` |
| `O-SESSIONCONFIG` | must | The configuration this driver writes for a session still carries what it must: opencode.json under the session's own config directory has the schema, the permission block with the outside-directory rules, the agent definitions, the instructions and the tool servers; a bypass session's serve command carries no --mdns and, on 1.x, --pure, while on 2.x it takes neither --pure nor --print-logs and the environment disables the project's configuration; and a session that names a plugin lists it, on 2.x as a directory under plugins that a plugin.use policy allows and that the inline configuration names again. | `internal/drivers/opencode/permission.go#writeSessionConfig`, `internal/drivers/opencode/permission.go#bypassArgs`, `internal/drivers/opencode/permission.go#bypassSessionEnv`, `internal/drivers/opencode/operatorplugins.go#writePlugins` |
| `CX-PROOF` | must | The hook the service gives a thread runs in it: at the start the guard answers the probe with this start's nonce and this thread's id, and no model is asked. Without it a session would run with no guard and say nothing. | `internal/drivers/codex/gate.go#isProof`, `internal/drivers/codex/guard.go#threadConfig` |
| `CX-DENY` | must | A call the guard denies does not run: a command, a patch, a call of a tool server, and a command of a sub-agent. Starting a sub-agent and waiting for one reach the guard too. | `internal/drivers/codex/guard.go#threadConfig` |
| `CX-CRASH` | must | A call on which the guard crashes does not run. | `internal/drivers/codex/guard.go#threadConfig` |
| `CX-TYPED` | must | Text typed into a terminal does not run, in the thread and in a sub-agent, because no terminal can be opened. The guard is not asked about such text. | `internal/drivers/codex/guard.go#threadConfig` |
| `CX-HOOKENV` | must | Nothing of the session reaches the shell the guard is started with: not the start-up files a tool leaves in its home, and not the environment the thread's settings give the tools. | `internal/drivers/codex/env.go#sessionEnviron`, `internal/drivers/codex/guard.go#guardCommand` |
| `CX-HOSTED` | must | No tool that runs on the provider's side is offered to the model, and the server asks for no provider tool server, no plugins and no other host. | `internal/drivers/codex/seat.go#seatSettings` |
| `CX-RESUME` | must | After its server was killed a session comes back with its conversation, its guard and its tool server, from the conversation's file alone, and that file is where and named as the driver expects. The same holds for a session that had only the probe. The developer instructions a session was given are there after a resume and after a compaction. | `internal/drivers/codex/rollout.go#rolloutPath`, `internal/drivers/codex/gate.go#threadParams` |
| `CX-RESUMEFILE` | must | A resume takes nothing the driver names from the conversation's file, which the session's tools can write: not who approves, not the sandbox, not the provider. A resume that names nothing shows that the change in the file was read. | `internal/drivers/codex/gate.go#threadParams`, `internal/drivers/codex/gate.go#madeThread` |
| `CX-UNKNOWN` | must | A resume of a conversation the server has no file of is refused with the words the driver reads as final. | `internal/drivers/codex/gate.go#threadUnknown` |
| `CX-DELIVERY` | must | A message comes back with the id it was written with, before its turn's end: one that starts a turn, one that joins it, and every one the server takes around a turn's end. A message that joined a turn which was then stopped reaches the model exactly once. | `internal/drivers/codex/send.go#newMessageID`, `internal/drivers/codex/view.go#view` |
| `CX-WORDS` | must | The refusals of a message and of an interrupt come in the words the driver reads: no turn, another turn, a thread nobody has, and a turn that takes no message, as during a compaction. A message sent during a compaction is refused as one that clears by itself, so the service holds it. | `internal/drivers/codex/send.go#whyNotTaken`, `internal/drivers/codex/interrupt.go#turnIsOver`, `internal/drivers/codex/interrupt.go#threadIsGone` |
| `CX-COMMANDS` | must | A command of a running turn is listed under its item and can be ended by an interrupt, and a command an earlier turn left running goes on. An interrupt also stops a sub-agent that works, which the server names as working, and ends its command. | `internal/drivers/codex/interrupt.go#commandsToEnd`, `internal/drivers/codex/interrupt.go#interrupted`, `internal/drivers/codex/session.go#workingSubs` |
| `CX-ASK` | must | The three approval requests come as the driver reads them, a tool call without arguments, a tool the server marks `readOnlyHint` and a sub-agent's request among them, and the item of a change of a file before its request. Allowing is for one call; a refusal and a cancel do what the driver says they do; an interrupt takes the request back, a sub-agent's too, and the next message is read. A form marked as a call of another tool of its own server is declined without being shown and no person is asked about it. | `internal/drivers/codex/approval.go#newAsk`, `internal/drivers/codex/approval.go#askChange` |
| `CX-MESSAGING` | must | The session's tool server is called with the session's credential in its header, the notice of it names the thread and the server, nobody is asked about its tools where everything else is asked about, and the credential is written in no file of the session. | `internal/drivers/codex/messaging.go#messagingRecord` |
| `CX-SERVERS` | must | A local stdin/stdout operator tool server and a remote one run in the mode that asks nobody, each with its own credential; the guard sees each call; a call the guard denies reaches neither server; both are called again after the server is killed and restarted; and neither credential is in a file of the seat or the session. | `internal/drivers/codex/toolservers.go#toolServersStart`, `internal/drivers/codex/toolservers.go#renderToolServer`, `internal/drivers/codex/gate.go#waitToolServers` |
| `CX-MODEL` | must | The list of models can be read, and the model and effort a turn names, also after a resume, reach the model and the thread's settings. | `internal/drivers/codex/models.go#model`, `internal/drivers/codex/switch.go#switches` |
| `CX-GAP` | must | A thread with a running turn reads active, and the newest turn listed is that one. The driver asks this when records of its journal are gone. | `internal/drivers/codex/session.go#runningTurn` |
| `CX-USAGE` | must | A session's figures are what the model reported for each request of its thread and its sub-agents, once; a turn's count comes before its end; a request a usage limit refuses costs nothing and leaves the session blocked until the limit's reset; a close keeps the figure; and the provider's id of the account is written in no file of the session's folder. | `internal/drivers/codex/usage.go#ledger`, `internal/drivers/codex/usage.go#limitRefusal`, `internal/drivers/codex/env.go#providerMasks` |
| `CX-SIGNIN` | must | A renewal of the sign-in that is refused ends the turn as unauthorized, the server then names no account, and the session goes on, with its conversation, in another signed-in home of the account. | `internal/drivers/codex/session.go#whyLeft`, `internal/drivers/codex/resume.go#noSeatLost` |
| `CX-ITEMS` | warn | The messages the record of a session reads come as they are read: a hook's run id ends with the call's, also for a refused call; a command an interrupt ends completes; and a sub-agent comes as its own kind of item. | `internal/drivers/codex/record.go#entryOf`, `internal/drivers/codex/record.go#blockedCall` |
| `CX-TOOLS` | warn | The other tools of the program that run on this machine reach the guard, and a turn goes on after a question to the user. | `internal/drivers/codex/guard.go#threadConfig` |
<!-- compat:catalogue:end -->

## The state file's lock

The service writes the answers above into the runtime's state file while sessions that are
already running save that file. A save reads the whole file and writes the whole file, so one
that read before the service's write and wrote after it takes the answer away again, and the
new session stops on the folder-trust dialog (#981). The service therefore writes under the
runtime's own lock of the file: the directory `<state file>.lock`, beside the path the runtime
is given (beside a link, not beside what it leads to), which the runtime itself takes over after
about ten seconds. All of that was read from one build; none of it is a documented contract.

- **`C1`** shows that the answer is honoured. It cannot show that it survives, because nothing
  saves the file while it runs.
- **`F-STATELOCK`** shows that it survives. In a home directory of its own the candidate saves
  its state file once with the lock free, then again while the check holds the lock and writes a
  folder-trust answer under it, as a create does. It fails when the file is rewritten while the
  lock is held, when the save gives up instead of waiting, when it lands in another file than the
  one the service writes, when the answer is gone afterwards (the candidate read the file before
  it had the lock), or when a save leaves the lock behind. It does this twice: for a default state
  file that is a link, and for an account folder's (`CLAUDE_CONFIG_DIR`).

The save is made with `mcp add`, which needs no account and no model. The lock is held for two
seconds, or four times what the free save took when that is longer; a candidate so slow that this
would pass six seconds makes the check `error`, because a save that has not yet reached the lock
looks like one that waits. So does a candidate whose `mcp add` fails: the check could not make it
save. Measured on a supported build: a lock held 4 s delayed the save to 9 s and what was written
under it was kept; the whole check takes about 6 seconds.

## The external-imports question

A directory whose instruction file imports a file from outside it raises a second boot
question after the trust one: whether the runtime may follow the import. The service
classifies it (`external-imports`), seeds its answer ahead of time under the configured
trust roots, and answers it on consent. All of that rests on three facts about one build —
the two option labels and the shape of the menu, and the two per-project state keys the
seeder writes — and two checks pin them from opposite sides:

- **`C1`** — the seeded directory's instruction file imports a file from outside it, so the
  question would appear if the seeder's answer did not hold. It reaches its composer with no
  dialog only while the runtime still honours the keys the seeder writes. When it does not, the
  report says the directory *still asks about that import* and names the two keys.
- **`F-IMPORTS`** — the other half: a directory that is trusted but was never approved to
  import, and does, shows the dialog, classified as such, as an unnumbered menu with the
  decline highlighted and exactly one affirmative option. Observed only; never answered.

A directory the harness seeds through the driver can never show this dialog, because the seeder
writes both answers. So the imports directory sits outside the trust root, where the driver's
seeder refuses it, and the harness writes its trust answer itself through the same writer the
seeder uses, with the keys narrowed to that one. That is the extra entry described under
[What a run does leave](#what-a-run-does-leave).

`F-IMPORTS` is a `must` for the same reason `F-TRUST` is: classifying a dialog is something the
driver needs in order to answer it. A build that simply stops asking also fails it, with the
words "no dialog appeared" — the seeder and the consent are then harmless dead weight, and a
maintainer who decides that is fine can lower the gate, which is data and not shape.

## Probes, stages and cost

A check never drives anything itself. A **probe** drives one shared session into a
state and records what it saw; a **check** judges the record. One booted session
therefore serves every check that reads it, and the expensive parts are paid once.
A probe fails only when the *environment* did — a multiplexer error, a timeout. What
the candidate did is evidence however surprising, so the check that reads it can say
"behaves differently" (a failure) instead of "could not run" (an `error`). Two cases
follow from that and are worth knowing: a candidate that never shows a composer, and
one whose composer cannot be cleared, **fail** the checks that depend on them, with the
reason; they do not report them as unable to run.

| Stage | What runs | Model turns |
|---|---|---|
| 0 | One scan of the candidate for the wording the screen classifiers read (F-LIMIT, F-APIERR, H-RC, H-RCREC, F-FEEDBACK, F-USAGE, F-DIALOG, F-SIGNIN, F-ACCOUNT, F-OPENTASKS, F-MODE, and F-BYPASS as a fallback). | 0 |
| 1 | The isolated multiplexer server, and one pane that reads input with a read-only client attached to it, which a send is made into (M-SEND-RO). The candidate runs in print mode, twice, against a stand-in model on loopback (F-HOOKROLE, F-STOPTASKS), and makes four saves of state files of its own, two of them against a held lock (F-STATELOCK). | 0 |
| 2 | Ten sessions: a trusted directory started with `--permission-mode default` whose instruction file imports a file from outside it (C1, D1, D3, D4, B2, E-*…), an untrusted one (F-TRUST), a trusted one never approved to import (F-IMPORTS), two in bypass mode (B5, F-BYPASS; and F-MODE reads the default-mode and bypass sessions' indicator rows, and reports the row of a session that names no mode, after giving each up to ten seconds to paint it — measured: the composer is up about a second before the row under it), a trusted directory started with a home directory of its own and `--permission-mode default` against a loopback model on the other end, so F-PERM can open a real tool-permission dialog with no account (one model turn against the stand-in), and a pair of trusted directories that carry the same four sources of ambient configuration (a project-settings hook, a local-settings hook, a tool server in the project's own `.mcp.json`, and one named with `--mcp-config`), one session started with only the configuration its create names and one without (B-CONFIG: each source touches a file when it runs, so no model turn is spent; the pair is watched up to 15 seconds for what must run and 3 seconds more for what must not, and a control that shows fewer than all four makes the check `error`, not `pass`), a session with a home directory and a loopback model of its own that runs the prompt hooks and is asked a question, a new file and a sub-agent's command (F-PROMPTHOOK; every turn is against the stand-in), and last the session that names no permission mode, which stage 3 types into. | 1 |
| 3 | Drafts pasted into the composer and cleared again (F-COMPOSER, F-MLDRAFT, F-PASTEMARK, F-WRAP), and the session booted without a mode used once to enter shell mode (G6). | 0 |
| 4 | Five sends on the trusted session: a first one that creates the transcript, then a short one, a single line over 800 bytes, a 40-line paste, and text with control bytes and a tab (G1, G2, E-USER, E-PASTE, E-NAME, E-SLUG, B2, B7a, D2). | 5 |
| 5 | One programmatic rename of the trusted session — the driver's own Rename then its own SyncTitle, the same two calls and order the service uses (H-RENAME). No model turn: a rename is a driver-level call, not a prompt. | 0 |

Measured on one full run against a current supported build, before M-SEND-RO (a second of multiplexer work, no model turn) was added: **27 checks, 5 model turns,
about 46 seconds** when the rename resolves quickly, **up to `compatRenameWait` (30s) longer**
when it does not — H-RENAME keeps reading the transcript for that long before it reports
the runtime never wrote a custom-title, so a slow "no" costs wall time even though it spends
no model turn. Every turn is a synthetic, nonce-tagged prompt at the smallest model
and lowest effort. The first send is made only to create the transcript, because the
runtime writes it at the first turn and the driver confirms a send by the screen until it
exists; the confirmation checks are asserted on the sends after it.

`B-CONFIG` (#392) was added after that run and is not in its numbers: it adds two boot
sessions and no model turn. Run alone against a current supported build
(`--only B-CONFIG`) it took about 21 seconds, most of it the teardown's wait for the
youngest session to reach a safe age.

## Multiplexer versions

The service sends keys with a separate `tmux send-keys` process that is attached to
nothing. What that process does about clients depends on the multiplexer's version, and
**M-SEND-RO** (#543) pins the difference:

| tmux | A bare `send-keys` while a read-only client is attached |
|---|---|
| 3.6 and older | Delivers. The command has no client check. |
| 3.7 and newer (measured on 3.7c) | **Refused with `client is read-only`**, to every session, including one the client is not attached to. With no `-c`, the command resolves its own target client as the most recently active attached client of the best session, and refuses when that one is read-only. The service's own control clients are attached read-only, and so is a person's `attach -r` watch. |

So the driver never lets a send resolve one: every `send-keys` is run with `-c <a name no
client has>`. For `send-keys` an unknown client name is not an error — the command runs
with no client, which is also what happens on a server nobody is attached to — so a send
no longer depends on who is attached, now or later. A multiplexer older than 3.4 has no `-c`
on `send-keys` (it answers `unknown flag -c` and sends nothing); the driver repeats the
send plainly, once, and remembers that for the binary. Nothing else the driver runs is
affected: `paste-buffer` and the buffer commands have no client check.

The control clients keep `read-only`, so "the service never types through its own
clients" still holds in the multiplexer and not only in the code.

To prove a multiplexer, run `muster compat` with `FLEET_TMUX_BIN` pointing at it
(M-SEND-RO needs nothing else; `--only M-SEND-RO` runs it alone). CI runs the same
sends against 3.6 and 3.7c built from source.

## Pack layout

`--pack DIR` saves what the checks were judged on, so a tool outside this repository can
replay its own classifiers over the same states without driving the candidate again. What
those tools are is none of this repository's business. The directory must be new or empty.

### The terminal runtime's pack

```
manifest.json                     what the pack holds, file by file
report.json                       the report this run printed
states/<name>/pane.txt            the pane as the driver captured it, redacted
states/<name>/pane.ansi.txt       the same, with escape sequences, redacted
states/<name>/pane.json           width, height, bracketed-paste flag, driver status
sessions/a/record.json            the per-process record, home directory rewritten
sessions/a/transcript.jsonl       the transcript entries the checks read
```

States are `boot`, `trust-dialog`, `imports-dialog`, `boot-bypass`, `bypass-attempt`, `shell-mode`, and one
`draft-<name>` per draft. Pane captures pass through `RedactCapture`, which keeps only fixed
runtime vocabulary and layout and discards everything else, so a pane's prose — a path, a
name, a reply — never reaches the pack. The record and transcript have the home directory
and the scratch path rewritten, and only `user`, `assistant`, `queue-operation`,
`custom-title` and `system` entries are kept: the runtime's other entries (attachments,
snapshots) can carry environment content. The pack is local data, created `0700`.

### The HTTP runtime's pack

```
manifest.json                     what the pack holds, file by file
report.json                       the report this run printed
captures/<name>.json              one runtime answer: method, route, status, content type, body
session/opencode.json             the configuration this driver wrote for the session
session/config-error.txt          why that configuration could not be written, if it could not
session/serve-args.json           the serve command's argv as the driver would build it
```

Each capture is the runtime's own JSON, so an outside decoder can replay it without
starting a server. The session's private directory is rewritten to `<session>` in every
route and body (in raw and URL-escaped form), and the written `opencode.json` and serve
argv are scrubbed the same way. The pack is local data, created `0700`.

### The Codex runtime's pack

```
report.json                       the report this run printed
guard.jsonl                       what the guard was asked, as Codex gave it, a line each
shells.txt                        the commands the tools' shells ran
model-requests.jsonl              every request for the model, a line each
other-requests.txt                every other request to the check's stand-in for the backend
```

The files are as they came, with the paths of the run's private folder in them, and no
credential but the made-up ones. The folder is created `0700`.

Every layout records the candidate path exactly as it was given.

## Proving the command can fail

A check is only worth having if it can fail, and fail with the right ID. The test suite
does this against a synthetic runtime (`internal/drivers/tmux/testdata/faketui.py`) that
takes opt-in knobs, all defaulting to ordinary behaviour:

| Knob | What it breaks |
|---|---|
| `FAKE_GLYPH=<char>` | The prompt glyph the driver looks for. |
| `FAKE_NO_BRACKET=1` | Bracketed paste is never switched on. |
| `FAKE_PLACEHOLDER=1` / `plain` | A placeholder painted dim (read as empty), or not dim (read as a draft). |
| `FAKE_IMPORTS=1` / `reworded` / `allow-highlighted` | Asks the external-imports question in a directory that imports from outside it (unless the state file's answer says otherwise): as measured, with options nobody has seen, or with the allow row highlighted. Unset, the candidate never asks — a build that stopped. |
| `FAKE_IMPORTS_KEY=<name>` | The key the synthetic runtime reads the answer from, so a candidate that records it under another name can be shown to fail C1. |
| `FAKE_STATE_LOCK=<fault>` | How `mcp add` saves the state file: `none` takes no lock, `renamed` another lock name, `target` the lock beside what a link leads to, `read-first` reads before it has the lock, `quits` fails instead of waiting, `stuck` leaves the lock behind, `elsewhere` saves another file. Each fails F-STATELOCK. |

With them, a healthy synthetic candidate passes the composer checks and each broken one fails
exactly the checks that depend on the broken behaviour, with exit `1` and a reason. To try it
against a real build, wrap the binary in a small script that changes one behaviour and pass the
script as `--claude`. These tests need a multiplexer and are gated behind
`FLEET_TMUX_INTEGRATION=1`, like the driver's other multiplexer tests. The F-STATELOCK ones
start no multiplexer and run with the ordinary tests.

The HTTP runtime is proved the same way, without a binary: the test suite stands a synthetic
server up and answers the routes the driver reads, then mutates one shape — a numeric field
made a string, a key renamed — and requires the check that pins it to fail with that field
named in its detail and exit `1`. `internal/drivers/opencode/compat_test.go` carries the
pinned-shape pass and the changed-shape fail for 1.x, and `compat_wire2_test.go` the same
for 2.x, on answers recorded from 2.6.6.

The Codex runtime is proved with a stand-in server the tests build: the whole suite runs
against it, with the real driver, keeper and sandbox. `TestCompat_EveryCheckCanFail` breaks
one behaviour at a time and requires exactly the checks that depend on it to fail; a check
with no such row fails the test. CI also runs the command on the pinned release itself, on
Linux and macOS.

## Not checked

The checks above are the ones that were built. Everything else the runtime does is out of
scope **by the maintainers' ruling**, not deferred — delivery is now confirmed from the
transcript rather than the screen, so the checks that existed to guard the screen path are
not needed. If one is ever needed it gets a new issue. Not built for the terminal runtime:

- launch and resume: `--resume` continuing the same conversation (**B1**);
- busy-session delivery and its queue entries (**G4**, **E-QUEUE**), interrupt (**G7**), and
  pasted text not answering an open dialog (**G5**) — so the queue line's time and the
  `sentAtMs` that repeats it, which name the sender of a queued message (muster #738), are
  not measured here: if a release drops them those entries lose their `sender`, never gain
  a wrong one;
- the spinner and the question and multi-select dialogs (**F-SPIN**,
  **F-ASKQ**, **F-MULTI**), and the respond and multi-select key paths (**G3**);
- local-command entries in general (**E-CMD**) — `/rename` itself is now measured (**H-RENAME**);
- the umbrella comparison of every transcript entry type's key paths (**E-SCHEMA**), and replay of
  the committed classifier corpus against a candidate (**F-CORPUS**).
The HTTP runtime's checks pin the shapes the driver decodes. What follows is the
1.x line; the 2.x line's list is [above](#a-2x-candidate-runs-one-turn-against-a-model-the-check-serves). `O-MESSAGE` is
judged against a real record — the probe asks the runtime to store a user message
and a tool call, neither of which runs a model turn — but that record carries no
assistant summary and no `step-finish` part, so **summaries and `step-finish`
parts are not observed**. The permission ask is pinned by shape only: no probe
can make the runtime park on an ask, so an empty list is a pass whose detail says
the entry shape was not observed. The event stream is warn-only, since an event
may simply not arrive. And the configuration echo — whether the runtime reflects
the driver-written `opencode.json` back in its own configuration answer — is not
asserted, only that the file this driver writes is well-formed and complete.

Also outside every version of this command, on purpose: paths that register a bridge with an outside
service (a check never attaches one, so the remote-control checks are static or negative-only), quota and API-error
screens, which cannot be produced on demand and are checked as wording only.
