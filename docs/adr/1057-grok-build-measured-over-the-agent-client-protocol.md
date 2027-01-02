# 1057 — Grok Build measured over the Agent Client Protocol

Status: **measurement record** (muster #1057). Measured on Linux x86_64 in two
places: the offline probes and ACP `initialize` in this sandbox, and all fifteen
session/`initialize` probes on a Linux x86_64 host that allows Unix sockets, run
one test at a time against the pinned binary (SHA-256 `096dcc26…87fc`), a
scripted model and throwaway homes. This sandbox refuses `AF_UNIX` sockets, so the
session probes skip here (`socket(AF_UNIX)` returns `EACCES`); their results below
are quoted from that Unix-socket run. In that run ten of the fifteen probes passed
and five failed; each failure was traced in a scratch copy — four were a wrong
expectation or setup in the probe and one is a real finding about the guard — and
the probes and this record now carry the traced results. The facts say for each
answer whether it was **measured** or read from the **guide** shipped inside the
binary. macOS facts were not measured at all: they need a macOS host or runner.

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
`update.required_maximum_version` so a requirements file can clamp it. With the
switches set, no outbound attempt was seen (see §4).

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

**Failure modes — measured live for shell calls with the full profile.**
`TestGrokACP_HookShellFailureModes` passed all seven cases: exit 2 denies; crash
(exit 1), hang (timeout 1) and a missing/unreadable command let the call run
without `failClosed`, and block it with `"failClosed": true`. The guide states the
same contract: `PreToolUse` is blocking: exit 0 allows, exit 2 denies; any other
exit, timeout, crash, malformed JSON or unreadable command fails **open** (allows)
unless the entry carries `"failClosed": true`, which makes failure deny.
`failClosed` is documented for blocking events (`PreToolUse`, `UserPromptSubmit`,
and Cursor `beforeReadFile`). `PostToolUse` cannot block, only give feedback or
replace output. The other blocking events are `Stop` and `SubagentStop`; the rest
(`PostToolUseFailure`, `PermissionDenied`, `Notification`, `SubagentStart` — where
only the Cursor entry can refuse a fresh Task spawn, `PreCompact`, `PostCompact`,
`SessionEnd`, `StopFailure`, `StopCancelled`, `SessionStart`) do not refuse calls.
Matchers alias Claude names to Grok's own: `Bash` → `run_terminal_command`, `Read`
→ `read_file`, `Edit`/`Write`/`MultiEdit` → `search_replace`, `Grep` → `grep`,
`Glob`/`LS` → `list_dir`, `WebSearch` → `web_search`, `Task` → `spawn_subagent`;
`*` matches all. The payload carries `toolName`, `tool_input`, `cwd`,
`workspaceRoot`, `permissionMode`, `promptId`, and also the Claude snake_case
`hook_event_name`. This record measures and probes `"type": "command"` hooks only;
HTTP hooks and the `cloud_services=false` rule were read in the guide and not
exercised. A hook that never answers leaves the call unrun and the turn waiting.
The guide says `[policy]` can mark hooks enforced so they cannot be turned off, and
`allow_managed_hooks_only = true` pins only managed hooks (the guide notes ACP
client hooks still run).

**ACP advertisement — measured at `initialize`.** `agentCapabilities._meta.x.ai/hooks`
is `{blockingEvents: ["pre_tool_use", "stop", "subagent_stop"], decisions:
["deny", "block"], stopSignals: ["continue", "stopReason", "additionalContext"]}`.
This is what the agent says it supports; it is not a receipt that a hook loaded.

**Do hooks run under `grok agent --no-leader stdio`?** **Measured live for shell,
file edits, sub-agents and tool-server calls, with the full profile.** On a Linux
x86_64 host allowing Unix sockets: `TestGrokACP_HookShellFailureModes` passed all
seven failure modes above; `TestGrokACP_HookCoversFileEdits` passed (hook ran, edit
refused); `TestGrokACP_HookCoversSubagentShell` passed (hook ran for the
sub-agent's shell call, call refused — the probe alone enables subagents with
`[subagents] enabled = true` and `GROK_SUBAGENTS=1`, because the full profile
removes `Task`); `TestGrokACP_UntrustedProjectHookDoesNotRun` passed.

**Tool-server calls — measured live.** The main-turn model request offers
`Shell Glob CreateGoal UpdateGoal Grep Await Read Delete StrReplace Write
EditNotebook TodoWrite AskQuestion GetMcpTools ListMcpResources FetchMcpResource
SwitchMode CallMcpTool`. A tool server's tools are not offered by name; the model
calls `CallMcpTool` (with `server`, `toolName`, `arguments`) and `GetMcpTools`.
`TestGrokACP_HookCoversToolServerCalls` passed both cases: with a deny hook the
hook ran and the server was not called; with an allow hook the hook ran and the
server was called. The hook sees `toolName: probe__probe_echo`, not `CallMcpTool`.

**Guard probes — measured live.**
- `TestGrokACP_StartReceiptPromptHook` passed: a blocking `UserPromptSubmit`
  command hook with `failClosed: true` logs the prompt payload and blocks the
  prompt with a reason naming a nonce distinct from the prompt's own nonce. The
  prompt answers `stopReason: cancelled`, `_meta.cancellationCategory: HookDenied`,
  and `_meta.cancellationContext.reason` carries the hook's reason nonce; no model
  request contains either nonce. This shows a receipt is possible, at the price of
  one blocked prompt, and it proves the `UserPromptSubmit` hook ran, not that the
  `PreToolUse` guard did.
- `TestGrokACP_GuardSurvivalAfterHomeEdit` passed with these findings:
  - A `PreToolUse` guard placed only in `$GROK_HOME/managed_config.toml`, or only
    in `$GROK_HOME/requirements.toml`, is listed by `inspect` and **never runs**:
    0 guard calls, and the victim call runs. Such a layer is not a guard, and
    `inspect` is not proof that a guard is active.
  - A guard in `$GROK_HOME/hooks/*.json` with `failClosed: true` ran for both
    calls and still refused the second call after the session's own shell call
    deleted that hook file, in the same running process. The same held for a
    guard in `$GROK_HOME/config.toml` when its `managed_config.toml` copy was
    deleted.
  - The surviving guard was shown only within one running process: after a
    restart a deleted or edited file is gone, so the driver must write the guard
    file again on every launch, resume included.
  - The root-owned `/etc/grok` layer and signed requirements were not measured.

**Can the project or session add, change or switch off a hook?** Measured:
- An untrusted project's hooks are not loaded, but its `.grok/config.toml` is still
  a config layer and `inspect` lists its `[mcp_servers]` (see §3: a session does
  not get that server). Its `[permission]` rules are ignored (`loaded: 0`), as are
  its instructions, skills, project hooks, and model settings. `[plugins]` and
  `[env]` from project config are documented as still contributed by a project
  layer and were not separately measured.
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
  `$GROK_HOME/hooks/` is editable by the session it guards; measured live, a
  `hooks/*.json` guard with `failClosed: true` still refused a call after the
  session deleted its file, in the same running process. After a restart the
  deleted or edited file is gone, so the driver must write it again on every
  launch, resume included. A hook written into `$GROK_HOME/managed_config.toml` or
  `$GROK_HOME/requirements.toml` as `[[hooks.PreToolUse]]` is listed by `inspect`
  with source type `managed` or `requirements` (and an `unknown-field` warning for
  `hooks` in the config key), but it never runs. The root-owned `/etc/grok` layer,
  signed requirements, and the guide's `[policy]` enforced hooks /
  `allow_managed_hooks_only` were not measured.

**What proves at start that the guard is loaded?** `grok inspect --json` lists each
loaded hook with `event`, `matcher`, `target`, `source.type`, `source.path` and
`waitsForFolderTrust`; it does **not** show `failClosed` or `timeout`. ACP
`initialize` reports only the hook contract, not that a hook loaded. `inspect` is
evidence of what the configuration loads, not proof that a hook runs: hooks placed
in `$GROK_HOME/managed_config.toml` or `$GROK_HOME/requirements.toml` are listed by
`inspect` and never run. A probe turn through a blocking `UserPromptSubmit` hook
that echoes a start nonce and blocks the prompt was measured live
(`TestGrokACP_StartReceiptPromptHook`): the hook logs the payload, answers
`{"decision":"block","reason":"start receipt <nonce>"}`, the prompt result carries
`stopReason: cancelled`, `_meta.cancellationCategory: HookDenied` and
`_meta.cancellationContext.reason` with the hook's reason nonce, and no model
request contains either nonce. That shows a receipt is possible, at the price of
one blocked prompt, and it proves the `UserPromptSubmit` hook ran, not that the
`PreToolUse` guard did. No receipt for the `PreToolUse` guard itself was found.

## 3. Home and settings

**Does `GROK_HOME` move everything, including the sign-in? — measured for config,
hooks and trust; guide for the rest; sign-in storage not measured.** With `HOME`
pointing at one folder and `GROK_HOME` at another, `inspect` and `models` used only
the `GROK_HOME` config, listed only `GROK_HOME` hooks, ignored a
`trusted_folders.toml` under `$HOME/.grok`, and honoured the trust entry under
`GROK_HOME`; the daemon's log path observed in the failure was under
`GROK_HOME/agent-host/daemon-logs/`, and a failed run wrote under `GROK_HOME`. The
guide says the config directory defaults to `~/.grok` and `GROK_HOME` overrides it,
and that sign-in is stored in `$GROK_HOME/auth.json`; extracting the bundled guide
wrote under `GROK_HOME/docs/`. A made-up auth file did not let us tell where the
sign-in is read from (no sign-in was performed). Whether the real sign-in lives
under `GROK_HOME` and moves with it is guide-only, not measured.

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
listed as a config layer; its model settings ignored; `inspect` lists its
`[mcp_servers]` in `mcpServers` with `source.type: "configToml"` and the project's
path. A session does **not** get that server: measured live, neither on `session/new`
nor when the model calls it with `CallMcpTool` — the call answers `MCP server does
not exist: projectmcp. No MCP servers available.` and the server's ready marker
never appears (`TestGrokACP_UntrustedProjectMCPNotStarted`). The same server
configured in `$GROK_HOME/config.toml` is the control: it starts on `session/new`
and answers `CallMcpTool`. A folder listed in `trusted_folders.toml` gave the same
`MCP server does not exist` error (recorded without a claim about why).
`[plugins]` and `[env]` contributions from project config are documented as still
contributed by a project layer and were not separately measured. Once trusted, the
project adds instructions (`AGENTS.md` with `scope: project`, `.grok/rules/*.md`),
skills (`.grok/skills/...`), permission sources, hooks (`.grok/hooks`,
`.claude/settings.json` with vendor `claude`), MCP servers and model settings.
`.cursor` hooks stay off. The profile setting `[permission]`, `[models]` and other
keys parse without warnings; an unrecognised section is reported in
`permissions.skipped`.

## 4. What leaves the machine

**Measured live with the full profile via a loopback logging proxy.** In this
sandbox sessions cannot start (`AF_UNIX` refused), so the offline record here is
(a) every host string embedded in the binary (strings of the release binary, not a
live capture) and (b) the guide's switches for telemetry, trace upload, feedback
and remote fetch. The hosts were checked against the guide's endpoint keys. On the
Unix-socket host, `TestGrokACP_OutboundHosts` passed: a logging HTTP proxy on
loopback received `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY`, with
`NO_PROXY=127.0.0.1,localhost` so the scripted model stayed direct, and
`initialize`, `session/new` and one prompt with the full profile sent nothing
through the proxy. The control moved the model to `http://model.invalid/v1` and
the proxy received `/v1/models` and `/v1/chat/completions` for `model.invalid`, so
the agent does use the proxy and an empty log means something. In that same run a
system-call trace of the run plus 20 s idle showed no IPv4 or IPv6 connection
outside loopback. The proxy method cannot see traffic that bypasses the proxy by
design (loopback hosts, a client ignoring proxy environment variables), non-HTTP
protocols, or DNS resolution; it sees every host a proxy-obeying client attempts
to reach over HTTP/HTTPS.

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
to leave the machine: the proxy saw nothing with the full profile, and the
system-call trace showed no connection outside loopback. For self-update, no
outbound attempt was seen with the switches set.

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

**Measured live on a Unix-socket host with the full profile:**
- Two sessions in one process hold separate ids and replies stay apart; cancelling
  an in-flight turn answers a cancelled stop reason (`TestGrokACP_TwoSessionsAndCancel`
  passed).
- `TestGrokACP_SessionPromptAndConfigSwitch` passed: the session's `configOptions`
  for `model` list values `[scripted other effort]`. Switching `model` to `other`
  with a plain string value was accepted and the next main-turn request names
  `other-model`. Switching to `effort` returned options `[model reasoning_effort]`;
  the effort option has category `thought_level` and values `low`, `high`, and
  setting `high` was accepted. The prompt's model request carried the custom
  model's configured key (`Authorization` header) without a sign-in.
- `TestGrokACP_PermissionRequest` passed in all three modes (unset,
  `_meta.yoloMode: false`, `[ui] permission_mode = "ask"`): each mode sends
  `session/request_permission` for a shell redirect (`echo probe > marker`);
  refusing it leaves the marker absent and the turn ends `cancelled`. A `touch`
  command is auto-approved in all three modes and creates its marker with no
  permission request, also outside the project folder — the bundled guide
  (`22-permissions-and-safety.md`, built-in auto-approvals) documents this, so the
  guide and the program agree. The default mode asks, and ask mode alone is not a
  guard because it lets `mkdir`, `touch` and a fixed list of commands through.
- `TestGrokACP_ResumeAfterHardKill` passed: after a hard kill, a control session in
  ask mode asks and its refused call's marker is absent; the resumed session with
  `_meta.yoloMode: false` asks and its marker is absent. Both refused turns end
  `cancelled`. **Old always-approve does not carry over a resume with
  `yoloMode: false`.**
- `session/prompt` answers `stopReason` (`end_turn`, `max_tokens`, `cancelled`,
  `hook_blocked`); `session/cancel` is a notification carrying `sessionId`.
- `session/resume` takes `sessionId`, `cwd`, `mcpServers` and `_meta`; `session/load`
  the same with history replay. The guide says `yoloMode: false` on load/resume
  turns always-approve off, and under `--leader` a restarted leader asks again even
  if load named `yoloMode: true`.
- Session probes select the main-turn model request (the one offering `Shell`)
  instead of the agent's separate `session_title` request, and fail if none arrives.
- The unified build starts `grok agent-host run` as a Node daemon (entry
  `xai-grok-agent-host.cjs`, addon `grok-host-server.node`) on a Unix socket named
  by `GROK_AGENT_HOST_SOCKET`; no environment or config key was found to choose an
  in-process route or TCP transport, and `grok agent` help offers only `--debug`,
  `--debug-file`, `--leader-socket`. **The socket path must fit under `SUN_LEN`:**
  with a longer temporary folder, `session/new` fails `path must be shorter than
  SUN_LEN`. The probes put the socket in a short private directory of its own
  (`os.MkdirTemp("", "gk")`, mode 0700, removed at cleanup) for every launch,
  including the second launch in the resume probe; the driver must keep
  `GROK_AGENT_HOST_SOCKET` short. Whether the socket is authenticated or owner-only
  was not measured; it lives in a private directory.

## 6. Tools that act without a guard-visible tool call

**Measured live for a sub-agent shell call and a direct MCP tool call; guide for
the rest.** On the Unix-socket host, `TestGrokACP_HookCoversSubagentShell` passed:
with `[subagents] enabled = true` and `GROK_SUBAGENTS=1` (the full profile turns
subagents off, so this probe alone enables them), the `PreToolUse` hook ran for the
sub-agent's shell call and refused it. `TestGrokACP_HookCoversToolServerCalls`
passed as in §2. The guide says on the daemon route workflows are enabled by
default (`workflows.enabled`, `GROK_WORKFLOWS=0` disables; remote settings cannot
turn them back on) and the model gets an `Execute` tool (distinct from the shell
route's `workflow` tool). A workflow is a `.js` module under
`.grok/workflows/<name>.js` (requires trust) or `~/.grok/workflows/<name>.js`;
`.rhai` files are converted with `features.workflow_conversion` (default true);
runtime is `node` or `deno` (default `deno`) used for workflow scripts and
`Execute` cells; `Execute` cells and workflows call session MCP tools via
`host.mcp` under the same hook/approval cards as `CallMcpTool`, and workflow
`host` calls need approval by rules or permission mode. `subagents.enabled`
defaults on (`GROK_SUBAGENTS`, `--no-subagents`), `subagents.max_depth` defaults 5
on the daemon route. Disabling workflows removes `Execute`. The live run showed
the main turn (with the smaller config) offered `Execute` and `Task`.
`TestGrokACP_WorkflowsAndSubagentsDisabledOffersNoExecute` passed: with the full
profile the main turn offers `Shell Glob CreateGoal UpdateGoal Grep Await Read
Delete StrReplace Write EditNotebook TodoWrite AskQuestion GetMcpTools
ListMcpResources FetchMcpResource SwitchMode CallMcpTool`, and no `Execute`,
`workflow`, `spawn_subagent` or `Task`. Whether a workflow's or `Execute` cell's
inner calls reach hooks is guide-only and not measured; the live probes cover a
sub-agent's shell call and a direct MCP tool call through `CallMcpTool`.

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
without a sign-in. ADR 805 §7 requires the key through the session's environment,
not argv and not written to the home, so the production profile must use the
environment key (or per-model `env_key`) and must not write `api_key` into
`config.toml`; the probe writes a dummy `api_key` only for its loopback scripted
model.

---

## Verdicts against ADR 805

Issue #818's staged conditions were not available in this worktree; these are the
conditions written in ADR 805 §6 and §7, plus the issue's own seven questions.

| Condition | Verdict | Why |
|---|---|---|
| Every tool call, from every source, can be refused before it runs | **holds with a setting — shell, file edits, sub-agent shell and tool-server calls measured live** | `PreToolUse` hooks fired and refused under `grok agent --no-leader stdio` for shell, file edits, a sub-agent's shell call and a tool-server call through `CallMcpTool` (`TestGrokACP_HookCoversToolServerCalls`: deny hook ran and server was not called; allow hook ran and server was called; hook sees `toolName: probe__probe_echo`). ACP `initialize` advertises blocking `pre_tool_use`/`stop`/`subagent_stop`. Requires `"failClosed": true` on every guard entry. |
| A guard that does not answer means refusal | **does not hold by default; holds with a setting — measured live for shell** | All seven shell failure modes passed live: exit 2 denies; crash, hang and a missing/unreadable command fail open by default and deny with `failClosed: true` (guide states the same for every blocking event). |
| Guard is not optional, and proof it loaded this start | **does not hold yet** | `inspect --json` lists configured hooks but not `failClosed`/timeout, and `inspect` is not proof that a guard is active: hooks placed in `$GROK_HOME/managed_config.toml` or `$GROK_HOME/requirements.toml` are listed and never run (0 guard calls, victim runs). A blocking `UserPromptSubmit` hook with `failClosed: true` gives a receipt (`stopReason: cancelled`, `_meta.cancellationCategory: HookDenied`, `_meta.cancellationContext.reason` carries the hook's reason nonce, nothing reaches the model), but at the price of one blocked prompt, and it proves the `UserPromptSubmit` hook ran, not that the `PreToolUse` guard did. No receipt for `PreToolUse` itself was found. |
| Tools that act without a further tool call are off | **does not hold by default; holds with settings — measured live** | Workflows (`Execute`, JS scripts) and sub-agents are on by default on the daemon route; the earlier run's main turn offered `Execute` and `Task`. With the full profile (`workflows.enabled = false`, `GROK_WORKFLOWS=0`, `subagents.enabled = false`, `GROK_SUBAGENTS=0`), the main turn offers `Shell Glob CreateGoal UpdateGoal Grep Await Read Delete StrReplace Write EditNotebook TodoWrite AskQuestion GetMcpTools ListMcpResources FetchMcpResource SwitchMode CallMcpTool`, with no `Execute`, `workflow`, `spawn_subagent` or `Task` (`WorkflowsAndSubagentsDisabledOffersNoExecute` passed). |
| Guard files outside the working folder and session's reach | **does not hold as configured in `$GROK_HOME`** | User/project hooks live in `GROK_HOME` or the project, which a session's tools can write (home is writable under ADR 805 §7). Measured: a guard in `$GROK_HOME/hooks/*.json` with `failClosed: true` still refused a call after the session deleted its file, in the same running process, but after a restart the deleted or edited file is gone, so the driver must write it again on every launch, resume included. Hooks in `$GROK_HOME/managed_config.toml` or `$GROK_HOME/requirements.toml` are listed by `inspect` and never run. The root-owned `/etc/grok` layer and signed requirements were not measured. An untrusted project's `[mcp_servers]` is listed by `inspect` but a session does not get it: `CallMcpTool` answers `MCP server does not exist: projectmcp. No MCP servers available.` and the server is not started; the same server in `$GROK_HOME/config.toml` starts and answers. A folder listed in `trusted_folders.toml` gave the same error (no claim about why). |
| One process and one home per session; environment built | **holds** | `GROK_HOME` isolates config, hooks, trust, models and daemon logs (measured); the probes build `env -i` with scratch `HOME`/`GROK_HOME`/`TMPDIR`; one agent process per session is the driver's design. Sign-in relocation under `GROK_HOME` is guide-only. |
| Key through the session environment, never argv or home | **holds with a setting — request carrying key measured live** | `XAI_API_KEY` presence selects the key path without a sign-in (`models`/`whoami` measured); the custom-model request through `session/new` + `session/prompt` carried the configured key (`SessionPromptAndConfigSwitch` live). The profile must pass the key in the session env and keep `api_key` out of `config.toml`. |
| Listener authenticated | **unverified** | The unified build opens an agent-host Unix socket named by `GROK_AGENT_HOST_SOCKET`; no auth setting was found. Whether owner-only socket permissions suffice needs measurement; the socket must be placed in a session-owned private directory and the closed sandbox must allow `AF_UNIX`. |
| Sandbox / closed network posture | **unverified** | `session/new` failed in this sandbox because `AF_UNIX` sockets are refused (`EACCES`), not because of a Grok refusal. A Unix-socket host opened sessions; whether the closed network posture permits the local Unix socket, and what the agent needs to read/write, is untested. |
| Protocol capabilities: new, prompt, two sessions, cancel, permission request, model/effort switch, resume after hard kill, resume permissions | **holds — measured live** | `initialize`, `session/new`, prompt, key header, two sessions and cancel passed. `SessionPromptAndConfigSwitch` passed: model values `[scripted other effort]`; switching to `other` with a plain string value accepted and the next main turn names `other-model`; switching to `effort` returns options `[model reasoning_effort]`, the effort option has category `thought_level` and values `low`, `high`, and setting `high` is accepted. `PermissionRequest` passed in all three modes: each asks for a shell redirect, the refused command does not run, and the turn ends `cancelled`; `touch` is auto-approved in all three modes (0 asks, marker created), as the bundled guide documents. The guide and the program agree, the default mode asks, and ask mode alone is not a guard because it lets `mkdir`, `touch` and a fixed list through. `ResumeAfterHardKill` passed: the control asks, and old always-approve does not carry over a resume with `yoloMode: false` — the resumed session asks and its marker is absent, and both refused turns end `cancelled`. |
| Untrusted project brings nothing | **does not hold** | Measured: it holds back instructions, skills, permission rules and hooks, but its `.grok/config.toml` is still a config layer and `inspect` lists its `[mcp_servers]`; a session does not get that server (neither on `session/new` nor when called with `CallMcpTool`: `MCP server does not exist: projectmcp. No MCP servers available.`, no start marker). The same server in `$GROK_HOME/config.toml` starts and answers. A folder in `trusted_folders.toml` gave the same error (no claim about why). `[plugins]` and `[env]` from project config were not measured. Folder trust must stay on; `GROK_FOLDER_TRUST=0` turns the gate off (measured). |
| What leaves the machine | **holds with settings — measured live** | Embedded hosts recorded; telemetry/trace/feedback/remote fetch switches parse and are documented. The full profile sent nothing through the loopback logging proxy (`TestGrokACP_OutboundHosts` passed); the control with the model at `http://model.invalid/v1` showed the proxy received `/v1/models` and `/v1/chat/completions`, so the agent does use the proxy and an empty log means something. A system-call trace of the run plus 20 s idle showed no IPv4/IPv6 connection outside loopback. The proxy cannot see loopback traffic that bypasses it, non-HTTP, or clients ignoring proxy env. For self-update, no outbound attempt was seen with the switches set. |

## Settings the profile must carry

Written fresh per session as `$GROK_HOME/config.toml` (no key in the file; every key
below was parsed by `inspect` with no `configWarnings`, checked by
`TestGrokProfileSettings_ParseWithoutWarnings`, and it is the full profile the live
probes write; the probes add a dummy `api_key` only to their loopback scripted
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
  holds back its instructions, skills, permission rules and hooks. `inspect` lists
  an untrusted project's `[mcp_servers]`, but a session does not get it:
  `CallMcpTool` answers `MCP server does not exist: <name>. No MCP servers
  available.` and the server is not started; a server in `$GROK_HOME/config.toml`
  starts and answers. `[plugins]` and `[env]` from project config were not
  measured.
- `GROK_AGENT_HOST_SOCKET` inside a short private directory — the socket path must
  stay under `SUN_LEN`; a long temporary directory fails `session/new` with `path
  must be shorter than SUN_LEN` (the probes use `os.MkdirTemp("", "gk")`, mode
  0700, removed at cleanup, for every launch including the resume relaunch)

The guard itself: hook entries with `"type": "command"`, `"failClosed": true` on
every blocking event used (`PreToolUse`, and `UserPromptSubmit`/`Stop` as needed).
A `$GROK_HOME/hooks/*.json` guard with `failClosed: true` still refused a call
after its file was deleted in the same running process, but after a restart a
deleted or edited file is gone: the driver must write the guard file again on
every launch, resume included. Hooks in `$GROK_HOME/managed_config.toml` or
`$GROK_HOME/requirements.toml` are listed by `inspect` and never run, so do not
rely on them; the root-owned `/etc/grok` layer and signed requirements were not
measured. Ask mode alone is not a guard: it lets `mkdir`, `touch` and a fixed list
of commands through.

## Probes and what is left

Two runners: this sandbox (Linux x86_64, Grok Build 2.0.31, offline probes and ACP
`initialize`; `AF_UNIX` refused so session probes skip), and a Linux x86_64 host
allowing Unix sockets where the fifteen session/`initialize` probes and the seven
offline probes were run one at a time against the pinned binary
(SHA-256 `096dcc26…87fc`), a scripted model and throwaway homes. In that run ten
of the fifteen session probes passed and five failed: four had a wrong expectation
or setup in the probe and one was the real guard finding about managed and
requirements hook layers in the home. The probes and results below are the reworked
ones, matching the traced results.

| Probe | Answer it checks | Offline here | Unix-socket host |
|---|---|---|---|
| `TestGrokVersion_PinnedRelease` | Q1 version/channel | pass | — |
| `TestGrokInspect_UntrustedProjectHoldsBackSurfaces` | Q2/Q3 untrusted project surfaces, MCP server listed | pass | — |
| `TestGrokInspect_TrustedProjectLoadsSurfaces` | Q2/Q3 trusted project surfaces and hook sources | pass | — |
| `TestGrokConfig_OverlayPrecedence` | Q3 `GROK_CONFIG` vs `GROK_CONFIG_PATH` vs `config.toml` | pass | — |
| `TestGrokHome_IsolatesConfigHooksAndTrust` | Q3 `GROK_HOME` isolation | pass | — |
| `TestGrokModels_CustomModelWithoutSignIn` | Q7 custom model / `XAI_API_KEY` / `whoami` | pass | — |
| `TestGrokProfileSettings_ParseWithoutWarnings` | full profile settings parse; trust gate stays on | pass | — |
| `TestGrokACP_InitializeReportsCapabilities` | Q5/Q2 ACP `initialize` capabilities and auth methods | pass | pass with full profile |
| `TestGrokACP_HookShellFailureModes` | Q2 shell hook deny/crash/hang/unreadable, fail-open vs `failClosed` | skip: AF_UNIX refused | pass, all seven, full profile |
| `TestGrokACP_HookCoversFileEdits` | Q2 hook on file edit tool | skip: AF_UNIX refused | pass: hook ran, edit refused, full profile |
| `TestGrokACP_HookCoversSubagentShell` | Q2/Q6 hook on a sub-agent's shell call | skip: AF_UNIX refused | run failed with full profile because `Task` was removed; with `[subagents] enabled = true` and `GROK_SUBAGENTS=1` passes: hook ran, call refused |
| `TestGrokACP_UntrustedProjectHookDoesNotRun` | Q2 untrusted project hook held back | skip: AF_UNIX refused | pass, full profile |
| `TestGrokACP_TwoSessionsAndCancel` | Q5 two sessions, cancel | skip: AF_UNIX refused | pass: replies stay apart, cancel gives cancelled stop reason |
| `TestGrokACP_SessionPromptAndConfigSwitch` | Q5/Q7 prompt, key header; model switch by listed value; effort option with a declared-support model | skip: AF_UNIX refused | pass: model values `[scripted other effort]`; plain string switch to `other` accepted, next main turn names `other-model`; `effort` returns options `[model reasoning_effort]`, category `thought_level`, values `low`, `high`; setting `high` accepted |
| `TestGrokACP_PermissionRequest` | Q5 which setting asks: unset, `yoloMode:false`, `[ui] permission_mode="ask"`; `touch` auto-approved | skip: AF_UNIX refused | run measured all three modes ask for a redirect, refused command does not run, turn ends `cancelled`; `touch` auto-approved in all three modes (0 asks, marker created, `end_turn`); probe expectation corrected to `cancelled` |
| `TestGrokACP_ResumeAfterHardKill` | Q5 resume after kill in ask mode, control session asks first | skip: AF_UNIX refused | run showed resumed turn asks, marker absent, both refused turns end `cancelled`; probe tool-result count fixed to count only after the last `user` message; old always-approve does not carry over with `yoloMode: false` |
| `TestGrokACP_HookCoversToolServerCalls` | Q2 hook on an MCP tool call via `CallMcpTool`, deny + allow control | skip: AF_UNIX refused | pass: deny hook ran/server not called; allow hook ran/server called; hook sees `toolName: probe__probe_echo` |
| `TestGrokACP_WorkflowsAndSubagentsDisabledOffersNoExecute` | Q6 full profile removes `Execute`/`workflow`/`spawn_subagent`/`Task` from the main turn | skip: AF_UNIX refused | pass: main-turn tools `Shell Glob CreateGoal UpdateGoal Grep Await Read Delete StrReplace Write EditNotebook TodoWrite AskQuestion GetMcpTools ListMcpResources FetchMcpResource SwitchMode CallMcpTool`; no `Execute`, no `Task` |
| `TestGrokACP_StartReceiptPromptHook` | Q2 start receipt: blocking `UserPromptSubmit` with `failClosed: true` answers a nonce | skip: AF_UNIX refused | pass: `stopReason: cancelled`, `_meta.cancellationCategory: HookDenied`, `_meta.cancellationContext.reason` carries the hook reason nonce, nothing reached the model |
| `TestGrokACP_GuardSurvivalAfterHomeEdit` | Q2 guard survival: managed/requirements layers vs `hooks/*.json` when the session edits its home | skip: AF_UNIX refused | run measured: managed and requirements layers listed by `inspect`, 0 guard calls, victim ran; `hooks/*.json` with `failClosed`: 2 guard calls, victim refused after file deleted; same for `config.toml` guard with its `managed_config.toml` copy deleted |
| `TestGrokACP_UntrustedProjectMCPNotStarted` | Q3 untrusted project's `[mcp_servers]`: listed by `inspect`, not started in a session; home-configured control starts | skip: AF_UNIX refused | run measured: `CallMcpTool` answers `MCP server does not exist: projectmcp. No MCP servers available.`, no start marker; same server in `$GROK_HOME/config.toml` starts and answers |
| `TestGrokACP_OutboundHosts` | Q4 every outbound host with the full profile, via a loopback logging proxy; `.invalid` model control | skip: AF_UNIX refused | pass: nothing through proxy; control at `model.invalid` shows `/v1/models` and `/v1/chat/completions`; syscall trace + 20 s idle showed no IPv4/IPv6 connection outside loopback |

Where grok is not installed every probe skips (`GROK_BIN` or `PATH`); where Unix
sockets are refused the session probes skip with that reason; `TestGrokMCPProbeHelper`
is a stdio MCP helper, a no-op unless its environment variable is set.

**Not measured here, and what a runner needs:**

1. Measure the macOS facts on a macOS host/runner: install, digests (download and
   hash), `GROK_HOME`, `inspect`, `models`, and the ACP launch; this record has
   Linux only, and macOS digests are vendor checksums only.
2. Measure sign-in storage and relocation under `GROK_HOME` with an actual sign-in
   (not done here: no sign-in by design).
3. Measure socket authentication and the closed-network posture: whether the
   agent-host Unix socket needs anything beyond private-directory/owner-only
   permissions, and whether a closed network posture with the socket allowed works
   (this sandbox refuses `AF_UNIX`; session probes ran on a Unix-socket host).
4. Measure client-registered ACP hooks: how an ACP client registers them, and
   whether a session can alter or disable a user/managed hook.
5. Measure whether calls inside `Execute` cells and workflows reach hooks
   (guide-only).
6. Measure hooks in the root-owned `/etc/grok` config layer and signed requirements
   (listed by `inspect` where applicable, not exercised as guards).
