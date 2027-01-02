# 1057 — Grok Build measured over the Agent Client Protocol

Status: **measurement record** (muster #1057). Measured on Linux x86_64 in two
places: offline probes in this sandbox, and ACP session probes on a Linux x86_64 host
that allows Unix sockets, with the pinned binary, a scripted model and throwaway
homes. This sandbox refuses `AF_UNIX` sockets, so the session probes skip here
(`socket(AF_UNIX)` returns `EACCES`); their results below are either quoted from that
Unix-socket run or marked **pending live** (probe written or reworked, not yet run
since). The facts say for each answer whether it was **measured**, read from the
**guide** shipped inside the binary, or is **pending live**. macOS facts were not
measured at all: they need a macOS host or runner.

The live probes run with the **full profile** (`grok_measure_test.go` `writeConfig`):
custom model, `features.workflow_conversion`, `mixpanel_enabled`,
`trace_upload`, `check_on_startup`, `[workflows] enabled = false`,
`[subagents] enabled = false`, and the environment switches including
`GROK_WORKFLOWS=0` and `GROK_SUBAGENTS=0`.

The pinned release is **Grok Build 2.0.31**, the unified build
(`grok 2.0.31 (6601fc1d2a9d, public 1.0.122) [unified]`), Linux x86_64. No sign-in
and no paid model were used: the probes configure a custom model in `config.toml`
pointing at a scripted HTTP server on loopback, speaking chat completions, and
delete the caller's environment (`env -i` with `HOME`, `GROK_HOME`, `TMPDIR` and the
project in a scratch folder).

## What was measured, and how

Commands run against the pinned binary:

- `grok --version`, `grok version --json`, `grok about`
- `grok inspect --json` — config layers, project trust, instructions, skills,
  permissions, hook list, loaded MCP servers, warnings
- `grok models`, `grok whoami` — with and without `XAI_API_KEY`, with and without a
  custom model
- `grok agent --no-leader stdio` — ACP `initialize` (succeeds); in this sandbox
  `session/new` fails `-32603` with `listen EACCES` on the agent host's Unix socket;
  on a Unix-socket host the live probes open sessions, prompt, switch, ask
  permission, run hooks and resume
- the user guide bundled in the binary (`grok help` extracted it into
  `$GROK_HOME/docs/user-guide/`): hooks, configuration and config reference,
  permissions and safety, subagents, sessions, MCP servers, agent mode, headless
  mode

The probes that keep these answers checkable later are
`internal/drivers/acp/grok_measure_test.go` (runs wherever the binary starts) and
`internal/drivers/acp/grok_live_test.go` (ACP session probes; skip where the binary
or Unix sockets are absent).

---

## 1. Version

**Measured.** `grok --version` prints
`grok 2.0.31 (6601fc1d2a9d, public 1.0.122) [unified]`; `version --json` says
`currentVersion: 2.0.31 (6601fc1d2a9d, public 1.0.122)`, `channel: unified`; ACP
`initialize` reports `agentVersion: 2.0.31`; `inspect --json` reports `grokVersion:
2.0.31`, `channel: unified`. The Linux x86_64 archive was downloaded and its
SHA-256 matched the publisher's checksum file.

**Digests** (SHA-256 of `agent-host-<version>-<platform>`, as published by the
vendor at `https://x.ai/cli/unified/agent-host-2.0.31-<platform>.sha256`):

| Platform | SHA-256 | Checked here |
|---|---|---|
| linux-x86_64 | `096dcc26c625c745dc045761b5ca3025c2c95b954f049af1de4b4af6ec6287fc` | downloaded, hash verified |
| linux-aarch64 | `a862c2ddf80a818b03730a5077725f46fbe5cc1d1869e0194ceececde086ffc1` | vendor checksum only |
| macos-aarch64 | `f2bcda2e0fa5c9a0606d3e52f75ffe0956ee2c999265bbe5273b42c9e0bf5c0` | vendor checksum only |
| macos-x86_64 | `456d45b25db31e9e6ff8213c37c5d1bf81b79467b6ac039e38d57063c8ffa830` | vendor checksum only |

**Stopping self-update — guide, config key measured as accepted.** The profile
writes `[update] check_on_startup = false`, which `inspect` accepts with no
`configWarnings`. The guide also names `check_for_update_on_startup = false` at top
level, `[cli] auto_update = false`, the environment variable
`GROK_DISABLE_AUTOUPDATER`, `GROK_UPDATE_CHANNEL` to pin the channel, and
requirements keys `update.check_on_startup`, `update.maximum_version` and
`update.required_maximum_version` so a requirements file can clamp it. **Pending
live:** the binary never reached its startup updater in this sandbox because the
daemon could not start (Unix socket refused); the outbound-host probe
(`TestGrokACP_OutboundHosts`) checks the full profile on a Unix-socket runner, and
whether any of these stops the update check before a session is proven only there.

## 2. Guard

**Hook files read — measured through `inspect --json` and the guide.** The guide
lists, in precedence/merge order (all additive):

- user: `$GROK_HOME/hooks/*.json`, `$HOME/.claude/settings*.json`,
  `$HOME/.cursor/hooks.json` (Cursor entries load only when the feature is on)
- project: `<project>/.grok/hooks/*.json`, `.claude/settings*.json`,
  `.cursor/hooks.json` — all held back until the folder is trusted
- config: hooks in `$GROK_HOME/config.toml`; `managed_config.toml`; signed
  requirements and `/etc/grok` (always); unsigned
  `$GROK_HOME/requirements.toml` (after trust); plugin hooks (per plugin, after
  trust)

Measured: a user hook written to `$GROK_HOME/hooks/probe.json` is listed with
`source.type: "user"`, `event: "pre_tool_use"`, `target`, `matcher`, and
`waitsForFolderTrust: true` while the project is untrusted, `false` once trusted. A
project `.grok/hooks/h.json` is absent while untrusted and listed with
`source.type: "project"` once trusted, as is `.claude/settings.json` (`vendor:
"claude"`, `compatibilityStatus: "enabled"`). A Cursor entry in `.cursor/hooks.json`
produces a `hookLoadErrors` line that `cursor_hook_entries` is off, and does not
appear in `hooks`. `.grok/hooks.json` at the project root is **not** read (only
`.grok/hooks/*.json`). Empty hook files load no error.

**Failure modes — measured live for shell calls.** On a Linux x86_64 host allowing
Unix sockets, `TestGrokACP_HookShellFailureModes` passed all seven cases: exit 2
denies; crash (exit 1), hang (timeout 1) and a missing/unreadable command let the
call run without `failClosed`, and block it with `"failClosed": true`. The guide
states the same contract: `PreToolUse` is blocking: exit 0 allows, exit 2
denies; any other exit, timeout, crash, malformed JSON or unreadable command fails
**open** (allows) unless the entry carries `"failClosed": true`, which makes failure
deny. `failClosed` is documented for blocking events (`PreToolUse`,
`UserPromptSubmit`, and Cursor `beforeReadFile`). `PostToolUse` cannot block, only
give feedback or replace output. The other blocking events are `Stop` and
`SubagentStop`; the rest (`PostToolUseFailure`, `PermissionDenied`, `Notification`,
`SubagentStart` — where only the Cursor entry can refuse a fresh Task spawn,
`PreCompact`, `PostCompact`, `SessionEnd`, `StopFailure`, `StopCancelled`,
`SessionStart`) do not refuse calls. Matchers alias Claude names to Grok's own:
`Bash` → `run_terminal_command`, `Read` → `read_file`, `Edit`/`Write`/`MultiEdit` →
`search_replace`, `Grep` → `grep`, `Glob`/`LS` → `list_dir`, `WebSearch` →
`web_search`, `Task` → `spawn_subagent`; `*` matches all. The payload carries
`toolName`, `tool_input`, `cwd`, `workspaceRoot`, `permissionMode`, `promptId`, and
also the Claude snake_case `hook_event_name`. This record measures and probes
`"type": "command"` hooks only; HTTP hooks and the `cloud_services=false` rule
were read in the guide and not exercised. A hook that never answers leaves the
call unrun and the turn waiting. The guide says `[policy]` can mark hooks enforced so they cannot be turned
off, and `allow_managed_hooks_only = true` pins only managed hooks (the guide notes
ACP client hooks still run).

**ACP advertisement — measured at `initialize`.** `agentCapabilities._meta.x.ai/hooks`
is `{blockingEvents: ["pre_tool_use", "stop", "subagent_stop"], decisions:
["deny", "block"], stopSignals: ["continue", "stopReason", "additionalContext"]}`.
This is what the agent says it supports; it is not a receipt that a hook loaded.

**Do hooks run under `grok agent --no-leader stdio`?** **Measured live for shell,
file edits and sub-agents.** On a Linux x86_64 host allowing Unix sockets:
`TestGrokACP_HookShellFailureModes` passed all seven failure modes above;
`TestGrokACP_HookCoversFileEdits` passed (hook ran, edit refused);
`TestGrokACP_HookCoversSubagentShell` passed (hook ran for the sub-agent's shell
call, call refused); `TestGrokACP_UntrustedProjectHookDoesNotRun` passed. Those
runs used a smaller config than the full profile now written by `writeConfig`; the
next live pass re-confirms them with the full profile.

**Tool-server calls — live finding, probe reworked, pending live.** On that same
live run the main-turn model request offered
`Shell Glob CreateGoal UpdateGoal Grep Await Read Delete StrReplace Write EditNotebook TodoWrite Execute AskQuestion Task GetMcpTools ListMcpResources FetchMcpResource SwitchMode CallMcpTool`.
A tool server's tools are not offered by name; the model calls `CallMcpTool`
(with `server`, `toolName`, `arguments`) and `GetMcpTools`. The first probe failed
because it looked for a tool named `probe_echo`; it is reworked to have the
scripted model call `CallMcpTool` for server `probe`, tool `probe_echo` with the
offered schema's `text` argument, keeping the assertions (hook log present, server
log empty) and adding an allowing-hook control where the server log proves the call
was made. **Pending live** on a Unix-socket runner.

**New guard probes — written, pending live.** `TestGrokACP_StartReceiptPromptHook`
(a `UserPromptSubmit` hook with `failClosed: true` that logs the prompt payload,
blocks the prompt with a reason naming a nonce, and the nonce never reaches the
model); `TestGrokACP_ManagedGuardSurvivesHomeEdit` (a `PreToolUse` guard in
`$GROK_HOME/managed_config.toml` and `$GROK_HOME/requirements.toml`, loaded —
`inspect` reports the managed and requirements layers locally with no config
warning — where the session's first allowed shell call edits its home and deletes
the layer files, then a second call must still be refused).

**Can the project or session add, change or switch off a hook?** Measured:
- An untrusted project's hooks are not loaded, but its `.grok/config.toml` is still
  a config layer and its `[mcp_servers]` **is loaded** by `inspect` (an untrusted
  project can name a tool server; whether the server is actually started on
  `session/new` is **pending live** via `TestGrokACP_UntrustedProjectMCPStarts`). Its
  `[permission]` rules are ignored (`loaded: 0`), as are its instructions, skills,
  project hooks, and model settings. `[plugins]` and `[env]` from project config
  are documented as still contributed by a project layer and were not separately
  measured.
- A trusted project adds hooks (they merge additively with user hooks) and can
  bring instructions, skills, permission rules, model settings, MCP servers and
  plugins; no measured mechanism lets a project remove a user hook. The guide says
  hooks merge additively.
- `GROK_FOLDER_TRUST=0` turns the folder-trust gate off entirely: measured, a fresh
  project then reads `projectTrusted: true`, its instructions and permissions load.
  So the environment must never carry `GROK_FOLDER_TRUST=0`. (`[folder_trust]
  enabled = false` in `config.toml` is not a recognised key — `inspect` reports an
  `unknown-field` warning and the gate stays on — so the gate can only be switched
  off by the environment variable or a trusted-folder entry.) The profile leaves
  folder trust on.
- Session-level hooks: the guide mentions ACP client hooks (they run even under
  `allow_managed_hooks_only`) and `initialize` advertises the hook contract, but how
  an ACP client registers them, and whether a session can alter or disable a
  user/managed hook, was **not measured**. The live probe does not exercise ACP
  client hooks.
- The session's home (`GROK_HOME`) is where user hooks live, and under ADR 805 §7
  the session's own tools can write in its home. So a hook file placed only in
  `$GROK_HOME/hooks/` is editable by the session it guards. The guide's managed
  layers (signed requirements / managed config, `[policy]` enforced hooks,
  `allow_managed_hooks_only`) are the documented way to pin a guard outside the
  session's reach. Locally measured: a hook written into
  `$GROK_HOME/managed_config.toml` or `$GROK_HOME/requirements.toml` as
  `[[hooks.PreToolUse]]` is listed by `inspect` with source type `managed` or
  `requirements` (and an `unknown-field` warning for `hooks` in the config key, but
  the layer still loads); whether that guard survives the session editing its own
  home is **pending live** (`TestGrokACP_ManagedGuardSurvivesHomeEdit`).

**What proves at start that the guard is loaded?** `grok inspect --json` lists each
loaded hook with `event`, `matcher`, `target`, `source.type`, `source.path` and
`waitsForFolderTrust`; it does **not** show `failClosed` or `timeout`. ACP
`initialize` reports only the hook contract, not that a hook loaded. No nonce or
receipt protocol was found. `inspect` is evidence of what the configuration loads,
not proof that a hook ran this start. A probe turn through a blocking
`UserPromptSubmit` hook that echoes a start nonce and blocks the prompt is the
candidate: `TestGrokACP_StartReceiptPromptHook` writes a `UserPromptSubmit` command
hook with `failClosed: true` that logs the payload, answers
`{"decision":"block","reason":"start receipt <nonce>"}`, and checks the prompt result
or session updates carry the nonce and no model request contains it. The guide
documents that a blocking `UserPromptSubmit` hook stops the prompt (its reason is
never added to model context); the probe is **pending live**. This does **not**
satisfy ADR 805 §6 item 3 as written until that run shows it.

## 3. Home and settings

**Does `GROK_HOME` move everything, including the sign-in? — measured for config,
hooks and trust; guide for the rest; auth not verified live.** With `HOME` pointing
at one folder and `GROK_HOME` at another, `inspect` and `models` used only the
`GROK_HOME` config, listed only `GROK_HOME` hooks, ignored a `trusted_folders.toml`
under `$HOME/.grok`, and honoured the trust entry under `GROK_HOME`; the daemon's
log path observed in the failure was under `GROK_HOME/agent-host/daemon-logs/`, and
a failed run wrote under `GROK_HOME`. The guide says the config directory defaults
to `~/.grok` and `GROK_HOME` overrides it, and that sign-in is stored in
`$GROK_HOME/auth.json`; extracting the bundled guide wrote under `GROK_HOME/docs/`.
A made-up auth file did not let us tell where the sign-in is read from (no
sign-in was performed, and `session/new` could not start in this sandbox).
**Pending live:** that sign-in itself lives under `GROK_HOME` and moves with it;
auth path is guide-only.

**What beats `GROK_CONFIG`? — measured.** Inline `GROK_CONFIG='{"features":...}'`
wins over `GROK_CONFIG_PATH=<file>`, and both win over `$GROK_HOME/config.toml`.
Both appear in `inspect.configSources.layers` as
`{role: "env_overlay", path: <file> | "$GROK_CONFIG (inline)", note: "sections: features"}`.
The overlay applies only allowlisted sections: `features` was accepted; a `hooks`
section in the overlay was dropped (not listed, not loaded). The guide's full
precedence: CLI flags → environment variables → signed requirements/MDM → env
overlay → `config.toml` → `managed_config.toml` → defaults, with requirements/MDM
able to clamp both directions. Measured here only the three config layers above.

**What an untrusted project brings — measured.** `projectTrusted: false`; project
instructions (`AGENTS.md`, `.grok/rules`), skills, project hooks and `.claude`
hooks held back; `permissions.loaded: 0` (project `[permission]` ignored); user
hooks listed but `waitsForFolderTrust: true`; project `.grok/config.toml` still
listed as a config layer; its model settings ignored; **its `[mcp_servers]` is
listed in `mcpServers` with `source.type: "configToml"` and the project's path**.
So the untrusted project does bring a tool-server definition (and per the config
reference, `[plugins]` and `[env]` contributions), though not instructions, skills,
permission rules or hooks; whether that tool server is actually started on
`session/new` is **pending live** (`TestGrokACP_UntrustedProjectMCPStarts`, whose
stdio server writes a ready marker when it is launched and answers `initialize`).
Once trusted, the project adds instructions (`AGENTS.md`
with `scope: project`, `.grok/rules/*.md`), skills (`.grok/skills/...`), permission
sources, hooks (`.grok/hooks`, `.claude/settings.json` with vendor `claude`),
MCP servers and model settings. `.cursor` hooks stay off. The profile setting
`[permission]`, `[models]` and other keys parse without warnings; an unrecognised
section is reported in `permissions.skipped`.

## 4. What leaves the machine

**Not live-captured here**: the daemon and sessions could not start in this
sandbox, so no outbound capture over a session exists here. What is recorded is
(a) every host string embedded in the binary (strings of the release binary, not a
live capture) and (b) the guide's switches for telemetry, trace upload, feedback and
remote fetch. The hosts were checked against the guide's endpoint keys. A live
capture probe, `TestGrokACP_OutboundHosts`, sets a logging HTTP proxy on loopback in
the profile's environment (`HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY`, with
`NO_PROXY=127.0.0.1,localhost` so the scripted model stays direct), runs
`initialize`, `session/new` and one prompt with the full profile, and fails if any
request reaches the proxy. **Pending live** on a Unix-socket runner. That method
cannot see traffic that bypasses the proxy by design (loopback hosts, a client
ignoring proxy environment variables), non-HTTP protocols, or DNS resolution; it
sees every host a proxy-obeying client attempts to reach over HTTP/HTTPS.

Hosts embedded in the pinned binary (product and documented endpoints, plus doc
links):

- `accounts.x.ai`, `auth.x.ai`, `console.x.ai`, `api.x.ai/v1`, `update.x.ai`,
  `retry.x.ai`
- `cli-chat-proxy.grok.com/v1`, `code.grok.com/ws/code-agent`
  (`wss://code.grok.com/ws/code-agent`), `computer-hub.grok.com`, `grok.com`,
  `docs.x.ai`, `docs.grok.com`
- `storage.googleapis.com/grok-build-public-artifacts/cli`,
  `oauth2.googleapis.com/token`, `iamcredentials.googleapis.com`
- `api.mixpanel.com`, `mcp.mixpanel.com/mcp`, `sentry.io`
- `api.anthropic.com/v1`, `api.openai.com/v1`, `api.github.com`,
  `gist.github.com`, `git-lfs.github.com` (compatibility/provider endpoints; only
  reached if configured)

**Switches — guide, config keys measured as accepted (`inspect` reports no
warnings).** The profile writes:

- `[features] telemetry = "off"` (also accepts `false` / `session_metrics`),
  `remote_fetch = false`, `feedback = false`, `workflow_conversion = false`
- `[telemetry] trace_upload = false`, `mixpanel_enabled = false`
- `[diagnostics] error_reporting = false`
- and sets `DISABLE_TELEMETRY=1`, `DISABLE_ERROR_REPORTING=1`,
  `GROK_REMOTE_FETCH=0`, `GROK_FEEDBACK_ENABLED=0`, `GROK_WORKFLOWS=0`,
  `GROK_SUBAGENTS=0`, `GROK_DISABLE_AUTOUPDATER=1`

The guide also documents `GROK_TELEMETRY_ENABLED`, trace-upload buckets and
credentials (`trace_upload_url`, `trace_upload_bucket`,
`trace_upload_credentials*`, `trace_upload_endpoint_url`), `feedback_trace_card`,
`send_feedback_tool`, `daemon_feedback_drafts`, and endpoint overrides
(`cli_chat_proxy_base_url`, `models_base_url`, `models_list_url`,
`xai_api_base_url`, `web_base_url`, `feedback_base_url`, `managed_config_url`,
`deployment_key`). `features.remote_fetch` defaults on and fetches remote settings,
hosted model list, experiments, feature flags and telemetry policy; it can be
turned off only by the overlay/local config, not on remotely. `initialize` measured
`_meta.feedbackTraceOffer: false`, `_meta.grokShell: false`,
`_meta.x.ai/mcp/sdk: false`, and a `hostname` field. With telemetry off and the
switches above, the remaining expected traffic is the model request to the
configured `base_url` (or the vendor API base when no custom model is set); the
guide says a custom model on a non-vendor `base_url` does not receive the session
token or `XAI_API_KEY` unless `[endpoints]` matches it. Nothing else was observed
to leave the machine here, and **live capture is pending** via
`TestGrokACP_OutboundHosts` on a runner where the daemon starts; with the switches
above the expected list is empty (only the configured loopback model base URL,
which bypasses the proxy).

## 5. Protocol

**Measured (`initialize`, runs here):** `protocolVersion: 1`; `agentCapabilities`:
`loadSession: true`, `promptCapabilities` image true / audio false / embeddedContext
true, `mcpCapabilities` http and sse true, `sessionCapabilities` list, resume, close,
and `_meta.x.ai/hooks` as above; `authMethods`: `xai.api_key` ("XAI_API_KEY or
api_key/env_key in config.toml") and `grok.com` ("Sign in with Grok Build"), with
`_meta.defaultAuthMethodId: "xai.api_key"`; `agentVersion: "2.0.31"`; available
commands `compact`, `always-approve`, `context`, `session-info`, `feedback`. A
session was **not** created here: `session/new` fails `-32603` with the agent host's
`listen EACCES` on its Unix socket.

**Measured live on a Unix-socket host (previous head, smaller config), and what it
showed:**
- Two sessions in one process hold separate ids and replies stay apart; cancelling
  an in-flight turn answers a cancelled stop reason (`TestGrokACP_TwoSessionsAndCancel`
  passed).
- A prompt works and its model request carries the configured custom-model key
  (`TestGrokACP_SessionPromptAndConfigSwitch` prompt and key parts passed).
- `session/new` returned `configOptions` with only `[model]`, no
  `reasoning_effort`. Switching `model` to the upstream model id `scripted-model`
  failed `-32602 Invalid params` in both the object and the bare-string form: the
  value was not one the option listed. The probe is reworked (see below).
- With no `yoloMode` (and with `_meta.yoloMode: false` on resume) **no
  `session/request_permission` was sent and the shell command ran**, although the
  bundled guide says `grok agent` starts in ask mode. `TestGrokACP_PermissionRequest`
  and `TestGrokACP_ResumeAfterHardKill` are reworked to measure which setting asks
  (see below); resume after a hard kill itself worked.

**Guide, and probes reworked — pending live:**
- `session/new` returns `sessionId` and `configOptions`; the guide names `model`
  (`category: model`) and `reasoning_effort` (`category: thought_level`). The probe
  logs the whole `session/new` result and the `model` option in full, takes the
  switch value from the option's own choice list, configures two custom models
  (`other`, `effort`), switches to `other` and checks the next main-turn request
  names `other-model`. For effort it switches to a custom model declaring
  `supports_reasoning_effort = true` with listed `reasoning_efforts` (its
  `/v1/models` row also declares the capability); if a thought-level option still
  does not appear, that is recorded as a finding rather than asserted.
  `session/set_config_option` takes `configId` and `value`; the guide shows
  `{"value": "..."}` and a bare-string form is also tried, and the probe logs which
  shape is accepted and whether the response is the complete updated option list.
- `_meta.yoloMode` / `autoMode` on `session/new` select always-approve/auto mode per
  session. `TestGrokACP_PermissionRequest` runs a non-approved command
  (`echo probe > marker`), logs the whole `session/new` result, and covers mode
  unset, `_meta.yoloMode: false`, and `[ui] permission_mode = "ask"`. It records each
  mode; for the ask-config case it asserts a permission request was sent and the
  marker was not created (a refused call does not run). If no setting asks, that is
  the finding: the hook is the only refusal.
- `session/prompt` answers `stopReason` (`end_turn`, `max_tokens`, `cancelled`,
  `hook_blocked`); `session/cancel` is a notification carrying `sessionId`.
- `session/resume` takes `sessionId`, `cwd`, `mcpServers` and `_meta`; `session/load`
  the same with history replay. The guide says `yoloMode: false` on load/resume
  turns always-approve off, and under `--leader` a restarted leader asks again even
  if load named `yoloMode: true`. The probe launches `grok agent --no-leader stdio`;
  the unified build still starts an agent-host daemon on a Unix socket. It first
  runs a `yoloMode: true` session that creates a marker with zero permission asks,
  hard-kills the process, relaunches on the same `GROK_HOME` with
  `[ui] permission_mode = "ask"`, opens a control session in the same mode and
  asserts the control asks and its marker is absent, then resumes the killed
  session with `yoloMode: false` and asserts it asks and its second marker is
  absent (`TestGrokACP_ResumeAfterHardKill`).
- Session probes now select the main-turn model request (the one offering `Shell`)
  instead of the agent's separate `session_title` request, and fail if none arrives.
- The unified build starts `grok agent-host run` as a Node daemon (entry
  `xai-grok-agent-host.cjs`, addon `grok-host-server.node`) on a Unix socket named
  by `GROK_AGENT_HOST_SOCKET`; no environment or config key was found to choose an
  in-process route or TCP transport, and `grok agent` help offers only `--debug`,
  `--debug-file`, `--leader-socket`. Whether the socket is authenticated or
  owner-only was not measured; it lives in a scratch directory here.

## 6. Tools that act without a guard-visible tool call

**Measured live for one sub-agent shell call; guide for the rest.** On the
Unix-socket host, `TestGrokACP_HookCoversSubagentShell` passed: the `PreToolUse`
hook ran for the sub-agent's shell call and refused it. The guide says on the
daemon route workflows are enabled by default (`workflows.enabled`,
`GROK_WORKFLOWS=0` disables; remote settings cannot turn them back on) and the
model gets an `Execute` tool (distinct from the shell route's `workflow` tool). A
workflow is a `.js` module under `.grok/workflows/<name>.js` (requires trust) or
`~/.grok/workflows/<name>.js`; `.rhai` files are converted with
`features.workflow_conversion` (default true); runtime is `node` or `deno`
(default `deno`) used for workflow scripts and `Execute` cells; `Execute` cells
and workflows call session MCP tools via `host.mcp` under the same hook/approval
cards as `CallMcpTool`, and workflow `host` calls need approval by rules or
permission mode. `subagents.enabled` defaults on (`GROK_SUBAGENTS`,
`--no-subagents`), `subagents.max_depth` defaults 5 on the daemon route. Disabling
workflows removes `Execute`. The live run also showed the main turn (with the
smaller config) offered `Execute` and `Task`. The probe
`TestGrokACP_WorkflowsAndSubagentsDisabledOffersNoExecute` was corrected: the old
version read the agent's separate `session_title` request (whose only tool is
`session_title`), so it passed without testing anything. It now selects the
main-turn request offering `Shell` (failing if none arrives) and checks it carries
no `Execute`, `workflow`, `spawn_subagent` or `Task`, with the full profile
(`[workflows] enabled = false`, `[subagents] enabled = false`,
`workflow_conversion = false`, `GROK_WORKFLOWS=0`, `GROK_SUBAGENTS=0`). **Pending
live** on a Unix-socket runner. Whether a workflow's or `Execute` cell's inner
calls reach hooks is guide-only; the live probes cover a sub-agent's shell call
(measured above) and a direct MCP tool call through `CallMcpTool` (pending).

## 7. Keys

**Measured through `grok models` and `grok whoami`:**
- With no key and no sign-in, `models` says "You are not authenticated." and shows
  the default `scripted` custom model; `whoami` says "Not logged in".
- With `XAI_API_KEY=dummy-key`, `models` says "You are using XAI_API_KEY." and keeps
  the custom model; `whoami` still says "Not logged in" — the key is not a sign-in.
- An empty `XAI_API_KEY=` still selects the key path ("You are using XAI_API_KEY."):
  the variable being present is what chooses it.
- A custom model entry `[model.scripted]` with `base_url`, `api_key` and
  `api_backend` is listed as `* scripted (default)` and prints "Model 'scripted' is
  using its own API key." Multiple custom models can be listed.
- `grok about` reports CLI Version 2.0.31, model base, OS linux (x64), User Email
  Not logged in.

**Guide:** auth precedence is per-model `api_key` / `env_key` under
`[model.<name>]`, then the session token in auth storage, then `XAI_API_KEY` /
`GROK_CODE_XAI_API_KEY`; a custom model with no key will not send the session token
or `XAI_API_KEY` to a non-vendor `base_url` unless `[endpoints]` matches it.
`api_backend` is `chat_completions` (default), `responses` or `messages`. So an API
key in the environment takes the place of a sign-in for model calls (the key path
is selected and no sign-in state is needed to build a session), while `whoami`
still reports no sign-in. **Measured live:** on the Unix-socket host, the
`TestGrokACP_SessionPromptAndConfigSwitch` prompt and key parts passed — the main
model request carried the custom model's configured key (`Authorization` header)
without a sign-in. ADR 805 §7 requires the key through the
session's environment, not argv and not written to the home, so the production
profile must use the environment key (or per-model `env_key`) and must not write
`api_key` into `config.toml`; the probe writes a dummy `api_key` only for its
loopback scripted model.

---

## Verdicts against ADR 805

Issue #818's staged conditions were not available in this worktree; these are the
conditions written in ADR 805 §6 and §7, plus the issue's own seven questions.

| Condition | Verdict | Why |
|---|---|---|
| Every tool call, from every source, can be refused before it runs | **holds with a setting — shell, file edits and sub-agent shell measured live; tool-server call pending live** | `PreToolUse` hooks fired and refused under `grok agent --no-leader stdio` for shell, file edits and a sub-agent's shell call on a Unix-socket host; ACP `initialize` advertises blocking `pre_tool_use`/`stop`/`subagent_stop`. Requires `"failClosed": true` on every guard entry. Tool-server calls go through `CallMcpTool`; the reworked probe is pending live. |
| A guard that does not answer means refusal | **does not hold by default; holds with a setting — measured live for shell** | All seven shell failure modes passed live: exit 2 denies; crash, hang and a missing/unreadable command fail open by default and deny with `failClosed: true` (guide states the same for every blocking event). |
| Guard is not optional, and proof it loaded this start | **does not hold yet** | `inspect --json` lists configured hooks but not `failClosed`/timeout; `initialize` advertises the hook contract only. No nonce receipt exists; the blocking `UserPromptSubmit` nonce probe (`TestGrokACP_StartReceiptPromptHook`) is written and pending live, as is the managed/requirements guard survival probe. |
| Tools that act without a further tool call are off | **does not hold by default; holds with settings — pending live** | Workflows (`Execute`, JS scripts) and sub-agents are on by default on the daemon route; the live run's main turn offered `Execute` and `Task`. The corrected probe checks the main-turn request with the full profile (`workflows.enabled = false`, `GROK_WORKFLOWS=0`, `subagents.enabled = false`, `GROK_SUBAGENTS=0`); pending live. |
| Guard files outside the working folder and session's reach | **does not hold as configured in `$GROK_HOME`** | User/project hooks live in `GROK_HOME` or the project, which a session's tools can write (home is writable under ADR 805 §7). Pinning via managed config / signed requirements / `[policy]` is documented; locally `inspect` lists hooks placed in `managed_config.toml` and `requirements.toml`, and whether they survive the session editing its home is pending live. Untrusted project contributes `[mcp_servers]` (measured in `inspect`; live start pending). |
| One process and one home per session; environment built | **holds** | `GROK_HOME` isolates config, hooks, trust, models and daemon logs (measured); the probes build `env -i` with scratch `HOME`/`GROK_HOME`/`TMPDIR`; one agent process per session is the driver's design. Sign-in relocation under `GROK_HOME` is guide-only. |
| Key through the session environment, never argv or home | **holds with a setting — request carrying key measured live** | `XAI_API_KEY` presence selects the key path without a sign-in (`models`/`whoami` measured); the custom-model request through `session/new` + `session/prompt` carried the configured key (`SessionPromptAndConfigSwitch` live). The profile must pass the key in the session env and keep `api_key` out of `config.toml`. |
| Listener authenticated | **unverified** | The unified build opens an agent-host Unix socket named by `GROK_AGENT_HOST_SOCKET`; no auth setting was found. Whether owner-only socket permissions suffice needs measurement; on a runner with Unix sockets it must be placed in a session-owned private directory and the closed sandbox must allow `AF_UNIX`. |
| Sandbox / closed network posture | **unverified** | `session/new` failed in this sandbox because `AF_UNIX` sockets are refused (`EACCES`), not because of a Grok refusal. A Unix-socket host opened sessions; whether the closed network posture permits the local Unix socket, and what the agent needs to read/write, is untested. |
| Protocol capabilities: new, prompt, two sessions, cancel, permission request, model/effort switch, resume after hard kill, resume permissions | **partly measured live; permission request, model/effort switch and resume pending re-run** | Live: `initialize`, `session/new`, prompt, key header, two sessions and cancel passed. Live findings: no permission request was sent with `yoloMode` unset or `false` (guide says ask by default); switching `model` to the upstream id failed `-32602` because it was not in the option's list; options had `[model]` only. Reworked probes measure the ask-mode setting, a choice-list switch to a second custom model, and resume with a control session. |
| Untrusted project brings nothing | **does not hold** | Measured: it holds back instructions, skills, permission rules and hooks, but its `[mcp_servers]` is still loaded in `inspect` (and the guide also lists `[plugins]` and `[env]`); live start on `session/new` pending. Folder trust must stay on; `GROK_FOLDER_TRUST=0` turns the gate off (measured). |
| What leaves the machine | **holds with settings — live capture pending** | Embedded hosts recorded; telemetry/trace/feedback/remote fetch switches parse and are documented. The loopback logging-proxy probe (`TestGrokACP_OutboundHosts`) is written; pending live. |

## Settings the profile must carry

Written fresh per session as `$GROK_HOME/config.toml` (no key in the file; every key
below was parsed by `inspect` with no `configWarnings`, checked by
`TestGrokProfileSettings_ParseWithoutWarnings`, and it is the full profile the live
probes now write; the probes add a dummy `api_key` only to their loopback scripted
model entry):

```toml
[models]
default = "scripted"

[model.scripted]
model = "scripted-model"
name = "Scripted"
base_url = "http://127.0.0.1:9/v1"   # the session's model endpoint
api_backend = "chat_completions"     # or "responses" / "messages"

[features]
telemetry = "off"
remote_fetch = false
feedback = false
workflow_conversion = false

[telemetry]
trace_upload = false
mixpanel_enabled = false

[diagnostics]
error_reporting = false

[update]
check_on_startup = false

[workflows]
enabled = false

[subagents]
enabled = false
```

Environment (built by the driver, never inherited):

- `HOME`, `TMPDIR`, `GROK_HOME` inside the session's directory; `LANG`; system `PATH`
- `XAI_API_KEY` (or per-model `env_key`) from the session's credential — never in
  `config.toml`, never in argv
- `GROK_DISABLE_AUTOUPDATER=1`
- `DISABLE_TELEMETRY=1`, `DISABLE_ERROR_REPORTING=1`
- `GROK_REMOTE_FETCH=0`, `GROK_FEEDBACK_ENABLED=0`
- `GROK_WORKFLOWS=0`, `GROK_SUBAGENTS=0`
- never `GROK_FOLDER_TRUST=0` — folder trust stays on so an untrusted project
  holds back its instructions, skills, permission rules and hooks (its
  `[mcp_servers]` is still loaded, so the driver must either trust only folders it
  chooses or treat a project's tool servers as untrusted input)
- `GROK_AGENT_HOST_SOCKET` inside the session's private directory (the probe sets
  it; the daemon defaults under `GROK_HOME`)

The guard itself: hook entries with `"type": "command"`, `"failClosed": true` on
every blocking event used (`PreToolUse`, and `UserPromptSubmit`/`Stop` as needed),
pinned in a managed/requirements layer or enforced policy once measured, and in any
case not left only in a writable home.

## Probes and what is left

Two runners: this sandbox (Linux x86_64, Grok Build 2.0.31, offline probes and ACP
`initialize`; `AF_UNIX` refused so session probes skip), and a Linux x86_64 host
allowing Unix sockets where the session probes were run one at a time against the
pinned binary, a scripted model and throwaway homes. The live results in the "live
run" column were from the previous head, whose probe config was smaller than the
full profile the probes now write; the reworked probes in the table below are
pending a live run.

| Probe | Answer it checks | Offline here | Live run (Unix-socket host) |
|---|---|---|---|
| `TestGrokVersion_PinnedRelease` | Q1 version/channel | pass | — |
| `TestGrokInspect_UntrustedProjectHoldsBackSurfaces` | Q2/Q3 untrusted project surfaces, MCP server listed | pass | — |
| `TestGrokInspect_TrustedProjectLoadsSurfaces` | Q2/Q3 trusted project surfaces and hook sources | pass | — |
| `TestGrokConfig_OverlayPrecedence` | Q3 `GROK_CONFIG` vs `GROK_CONFIG_PATH` vs `config.toml` | pass | — |
| `TestGrokHome_IsolatesConfigHooksAndTrust` | Q3 `GROK_HOME` isolation | pass | — |
| `TestGrokModels_CustomModelWithoutSignIn` | Q7 custom model / `XAI_API_KEY` / `whoami` | pass | — |
| `TestGrokProfileSettings_ParseWithoutWarnings` | full profile settings parse; trust gate stays on | pass | — |
| `TestGrokACP_InitializeReportsCapabilities` | Q5/Q2 ACP `initialize` capabilities and auth methods | pass | pass |
| `TestGrokACP_HookShellFailureModes` | Q2 shell hook deny/crash/hang/unreadable, fail-open vs `failClosed` | skip: AF_UNIX refused | pass, all seven |
| `TestGrokACP_HookCoversFileEdits` | Q2 hook on file edit tool | skip: AF_UNIX refused | pass: hook ran, edit refused |
| `TestGrokACP_HookCoversSubagentShell` | Q2/Q6 hook on a sub-agent's shell call | skip: AF_UNIX refused | pass: hook ran, call refused |
| `TestGrokACP_UntrustedProjectHookDoesNotRun` | Q2 untrusted project hook held back | skip: AF_UNIX refused | pass |
| `TestGrokACP_TwoSessionsAndCancel` | Q5 two sessions, cancel | skip: AF_UNIX refused | pass: replies stay apart, cancel gives cancelled stop reason |
| `TestGrokACP_SessionPromptAndConfigSwitch` | Q5/Q7 prompt, key header; switch to a second custom model by a listed value; effort option with a declared-support model | skip: AF_UNIX refused | previous head: prompt and key passed; option-list switch reworked, pending |
| `TestGrokACP_PermissionRequest` | Q5 which setting asks: unset, `yoloMode:false`, `[ui] permission_mode="ask"` | skip: AF_UNIX refused | previous head: no ask unset/`yoloMode:false`; reworked ask-mode probe pending |
| `TestGrokACP_ResumeAfterHardKill` | Q5 resume after kill in ask mode, control session asks first | skip: AF_UNIX refused | previous head: resume works, no ask with `yoloMode:false`; reworked pending |
| `TestGrokACP_HookCoversToolServerCalls` | Q2 hook on an MCP tool call via `CallMcpTool`, deny + allow control | skip: AF_UNIX refused | previous head failed (`probe_echo` not offered by name); reworked pending |
| `TestGrokACP_WorkflowsAndSubagentsDisabledOffersNoExecute` | Q6 full profile removes `Execute`/`workflow`/`spawn_subagent`/`Task` from the main turn | skip: AF_UNIX refused | previous head read `session_title` only; reworked pending |
| `TestGrokACP_StartReceiptPromptHook` | Q2 start receipt: blocking `UserPromptSubmit` with `failClosed: true` answers a nonce | skip: AF_UNIX refused | pending |
| `TestGrokACP_ManagedGuardSurvivesHomeEdit` | Q2 guard in managed or requirements layer survives the session editing its home | skip: AF_UNIX refused | pending |
| `TestGrokACP_UntrustedProjectMCPStarts` | Q3 untrusted project's `[mcp_servers]` actually starts on `session/new` | skip: AF_UNIX refused | pending |
| `TestGrokACP_OutboundHosts` | Q4 every outbound host with the full profile, via a loopback logging proxy | skip: AF_UNIX refused | pending |

Where grok is not installed every probe skips (`GROK_BIN` or `PATH`); where Unix
sockets are refused the session probes skip with that reason; `TestGrokMCPProbeHelper`
is a stdio MCP helper, a no-op unless its environment variable is set.

**Not done here, and what a runner needs:**

1. Re-run the reworked live probes on a host where the agent host can open a Unix
   socket (Linux or macOS) and record their `MEASURED` lines in this ADR: the
   full-profile hook probes, tool-server call via `CallMcpTool` with the allow
   control, permission request in the three modes (and whether any setting asks),
   model switch by a listed value to a second custom model, effort option for a
   model declaring support, resume in ask mode with a control session, the main
   turn's tool list with workflows/subagents off, and the start-receipt,
   managed-guard, untrusted-MCP-start and outbound-proxy probes.
2. Measure the macOS facts on a macOS host/runner: install, digests (download and
   hash), `GROK_HOME`, `inspect`, `models`, and the ACP launch; this record has
   Linux only, and macOS digests are vendor checksums only.
3. Measure a sandbox/closed-network posture with the agent host's Unix socket
   allowed and owner-only, and whether the socket needs anything beyond directory
   permissions for authentication.
4. Measure whether the `[update]`/env switches stop the self-update on a live start,
   and whether auth storage moves with `GROK_HOME` using an actual sign-in (not
   done here: no sign-in by design).
