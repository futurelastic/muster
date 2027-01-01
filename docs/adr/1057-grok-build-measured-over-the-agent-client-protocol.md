# 1057 — Grok Build measured over the Agent Client Protocol

Status: **measurement record** (muster #1057). Partial on the measuring runner: the
unified build's agent host listens on a local Unix socket before it opens a session,
and that runner refuses `AF_UNIX` sockets, so `session/new` and everything that
follows it (`session/prompt`, hooks firing, permission requests, resume, workflows
and tool servers, live outbound capture) could not run there. The probes for those
parts are in `internal/drivers/acp/grok_live_test.go` and skip where Unix sockets are
refused; the facts below say for each answer whether it was **measured**, read from
the **guide** shipped inside the binary, or is **unverified live** (probe written,
not run). macOS facts were not measured at all: they need a macOS host or runner.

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
- `grok agent --no-leader stdio` — ACP `initialize` (succeeds); `session/new` fails
  `-32603` with `listen EACCES` on the agent host's Unix socket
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
`update.required_maximum_version` so a requirements file can clamp it. **Unverified
live:** the binary never reached its startup updater here because the daemon would
not start (Unix socket refused); whether any of these stops the update check before
a session is proven only on a runner where the daemon starts.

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

**Failure modes — guide, not live.** `PreToolUse` is blocking: exit 0 allows, exit 2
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

**Do hooks run under `grok agent --no-leader stdio`?** **Unverified live.** The
probes (`TestGrokACP_HookShellFailureModes`, `TestGrokACP_HookCoversFileEdits`,
`TestGrokACP_HookCoversToolServerCalls`, `TestGrokACP_HookCoversSubagentShell`,
`TestGrokACP_UntrustedProjectHookDoesNotRun`) were written and skip here because
`session/new` cannot open its Unix socket. Each first proves the hook is listed by
`inspect`, then drives a scripted model to call shell / file edit / tool-server /
sub-agent tools and checks whether the command/file/tool ran and whether the hook
was called. They cover deny (exit 2), crash (exit 1), hang (timeout 1), and a
missing/unreadable command, each with `failClosed` unset and set.

**Can the project or session add, change or switch off a hook?** Measured:
- An untrusted project's hooks are not loaded, but its `.grok/config.toml` is still
  a config layer and its `[mcp_servers]` **is loaded** (an untrusted project can
  name a tool server that the agent starts; the live start is unverified). Its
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
  session's reach; not measured live.

**What proves at start that the guard is loaded?** `grok inspect --json` lists each
loaded hook with `event`, `matcher`, `target`, `source.type`, `source.path` and
`waitsForFolderTrust`; it does **not** show `failClosed` or `timeout`. ACP
`initialize` reports only the hook contract, not that a hook loaded. No nonce or
receipt protocol was found. `inspect` is evidence of what the configuration loads,
not proof that a hook ran this start. A probe turn through a blocking
`UserPromptSubmit` (or `PreToolUse`) hook that echoes a start nonce and blocks the
prompt would be the analogue of ADR 901's receipt; the guide documents that a
blocking hook can stop a prompt, but that probe was not built or measured. This
does **not** satisfy ADR 805 §6 item 3 as written.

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
sign-in was performed, and `session/new` could not start). **Unverified live:**
that sign-in itself lives under `GROK_HOME` and moves with it; auth path is
guide-only.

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
permission rules or hooks. Once trusted, the project adds instructions (`AGENTS.md`
with `scope: project`, `.grok/rules/*.md`), skills (`.grok/skills/...`), permission
sources, hooks (`.grok/hooks`, `.claude/settings.json` with vendor `claude`),
MCP servers and model settings. `.cursor` hooks stay off. The profile setting
`[permission]`, `[models]` and other keys parse without warnings; an unrecognised
section is reported in `permissions.skipped`.

## 4. What leaves the machine

**Not live-captured here**: the daemon and sessions could not start, so no
outbound capture over a session exists. What is recorded is (a) every host string
embedded in the binary (strings of the release binary, not a live capture) and
(b) the guide's switches for telemetry, trace upload, feedback and remote fetch.
The hosts were checked against the guide's endpoint keys.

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
  `GROK_REMOTE_FETCH=0`, `GROK_FEEDBACK_ENABLED=0`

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
to leave the machine here, and **live capture is pending** on a runner where the
daemon starts.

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

**Guide + probes (skip here, unverified live):**
- `session/new` returns `sessionId` and `configOptions`; options seen in the guide
  are `model` and `reasoning_effort`. `session/set_config_option` takes `configId`
  and `value`; the guide shows both `{"value": "..."}` and a bare string, so the
  probe tries the object form then the string form and logs which is accepted.
- `_meta.yoloMode` / `autoMode` on `session/new` select always-approve/auto mode per
  session; without yolo mode a tool call asks through
  `session/request_permission`, answered with an `optionId` (`allow*` / `reject*`),
  or `cancelled`.
- `session/prompt` answers `stopReason` (`end_turn`, `max_tokens`, `cancelled`,
  `hook_blocked`); `session/cancel` is a notification carrying `sessionId`.
- `session/resume` takes `sessionId`, `cwd`, `mcpServers` and `_meta`; `session/load`
  the same with history replay. The guide says `yoloMode: false` on load/resume
  turns always-approve off, and under `--leader` a restarted leader asks again even
  if load named `yoloMode: true`. The probe launches `grok agent --no-leader stdio`;
  the unified build still starts an agent-host daemon on a Unix socket. The probe
  hard-kills the process, relaunches on the same `GROK_HOME`,
  resumes with `yoloMode: false`, and asserts whether a permission request is
  asked again (`TestGrokACP_ResumeAfterHardKill`). **Not measured live.**
- Two sessions in one process hold separate ids and replies; cancellation of an
  in-flight turn answers a cancelled stop reason (`TestGrokACP_TwoSessionsAndCancel`).
- The unified build starts `grok agent-host run` as a Node daemon (entry
  `xai-grok-agent-host.cjs`, addon `grok-host-server.node`) on a Unix socket named
  by `GROK_AGENT_HOST_SOCKET`; no environment or config key was found to choose an
  in-process route or TCP transport, and `grok agent` help offers only `--debug`,
  `--debug-file`, `--leader-socket`. Whether the socket is authenticated or
  owner-only was not measured; it lives in a scratch directory here.

## 6. Tools that act without a guard-visible tool call

**Guide, not measured live.** On the daemon route (the one this unified build
uses), workflows are enabled by default (`workflows.enabled`, `GROK_WORKFLOWS=0`
disables; remote settings cannot turn them back on) and the model gets an
`Execute` tool (distinct from the shell route's `workflow` tool). A workflow is a
`.js` module under `.grok/workflows/<name>.js` (requires trust) or
`~/.grok/workflows/<name>.js`; `.rhai` files are converted with
`features.workflow_conversion` (default true); runtime is `node` or `deno`
(default `deno`) used for workflow scripts and `Execute` cells; `Execute` cells
and workflows call session MCP tools via `host.mcp` under the same hook/approval
cards as `CallMcpTool`, and workflow `host` calls need approval by rules or
permission mode. `subagents.enabled` defaults on (`GROK_SUBAGENTS`,
`--no-subagents`), `subagents.max_depth` defaults 5 on the daemon route. Disabling
workflows removes `Execute`. The probe
`TestGrokACP_WorkflowsAndSubagentsDisabledOffersNoExecute` sets
`[workflows] enabled = false`, `[subagents] enabled = false` and
`workflow_conversion = false`, then checks the model request's tool list contains no
`Execute`, `workflow` or `spawn_subagent`; it skips here. **Whether a sub-agent's
inner shell/file/MCP calls each reach a `PreToolUse` hook** is the point of
`TestGrokACP_HookCoversSubagentShell` and is **unverified live**; the guide's
workflow wording (calls run under the same hooks as direct MCP calls) is not a
measurement.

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
still reports no sign-in. **Unverified live:** a model request actually carrying
that key through `session/new` + `session/prompt`; the probe
`TestGrokACP_SessionPromptAndConfigSwitch` checks the Authorization header carries
the configured key and skips here. ADR 805 §7 requires the key through the
session's environment, not argv and not written to the home, so the profile must
use the environment key (or per-model `env_key`) and must not write `api_key` into
`config.toml`.

---

## Verdicts against ADR 805

Issue #818's staged conditions were not available in this worktree; these are the
conditions written in ADR 805 §6 and §7, plus the issue's own seven questions.

| Condition | Verdict | Why |
|---|---|---|
| Every tool call, from every source, can be refused before it runs | **holds with a setting — not proven live** | `PreToolUse` hooks cover shell, file edits, tool-server calls and sub-agents per the guide, and ACP `initialize` advertises blocking `pre_tool_use`/`stop`/`subagent_stop`. Requires `"failClosed": true` on every guard entry and the hooks actually firing under `grok agent --no-leader stdio`; the live probes for all four call kinds skip on this runner. |
| A guard that does not answer means refusal | **does not hold by default; holds with a setting** | Command hooks fail open on crash/timeout/malformed/unreadable by default; `failClosed: true` makes them deny (guide). Not measured live. |
| Guard is not optional, and proof it loaded this start | **does not hold yet** | `inspect --json` lists configured hooks but not `failClosed`/timeout; `initialize` advertises the hook contract only. No nonce receipt exists; a blocking `UserPromptSubmit` probe turn is the candidate and is unbuilt/unmeasured. |
| Tools that act without a further tool call are off | **does not hold by default; holds with settings** | Workflows (`Execute`, JS scripts) and sub-agents are on by default on the daemon route; `workflows.enabled = false`, `workflows` env off, `subagents.enabled = false` remove `Execute` and the sub-agent tool per the guide and the probe `TestGrokACP_WorkflowsAndSubagentsDisabledOffersNoExecute` (skipped here). |
| Guard files outside the working folder and session's reach | **does not hold as configured in `$GROK_HOME`** | User/project hooks live in `GROK_HOME` or the project, which a session's tools can write (home is writable under ADR 805 §7). Pinning via managed config / signed requirements / `[policy]` is documented, not measured. Untrusted project contributes `[mcp_servers]` (measured). |
| One process and one home per session; environment built | **holds** | `GROK_HOME` isolates config, hooks, trust, models and daemon logs (measured); the probes build `env -i` with scratch `HOME`/`GROK_HOME`/`TMPDIR`; one agent process per session is the driver's design. Sign-in relocation under `GROK_HOME` is guide-only. |
| Key through the session environment, never argv or home | **holds with a setting — not proven live** | `XAI_API_KEY` presence selects the key path without a sign-in (`models`/`whoami` measured); the profile must pass the key in the session env and keep `api_key` out of `config.toml`. Custom-model request carrying the key is probe-only here. |
| Listener authenticated | **unverified** | The unified build opens an agent-host Unix socket named by `GROK_AGENT_HOST_SOCKET`; no auth setting was found. Whether owner-only socket permissions suffice needs measurement; on a runner with Unix sockets it must be placed in a session-owned private directory and the closed sandbox must allow `AF_UNIX`. |
| Sandbox / closed network posture | **unverified** | `session/new` failed in this sandbox because `AF_UNIX` sockets are refused (`EACCES`), not because of a Grok refusal. Whether the closed network posture permits the local Unix socket, and what the agent needs to read/write, is untested. |
| Protocol capabilities: new, prompt, two sessions, cancel, permission request, model/effort switch, resume after hard kill, resume permissions | **unverified live** | `initialize` measured. `session/new` failed on the socket here; guide and probes cover the rest. Guide says resume/load with `yoloMode: false` uses the new launch's setting; probe asserts it. |
| Untrusted project brings nothing | **does not hold** | Measured: it holds back instructions, skills, permission rules and hooks, but its `[mcp_servers]` is still loaded (and the guide also lists `[plugins]` and `[env]`). Folder trust must stay on; `GROK_FOLDER_TRUST=0` turns the gate off (measured). |
| What leaves the machine | **holds with settings — live capture pending** | Embedded hosts recorded; telemetry/trace/feedback/remote fetch switches parse and are documented. No live outbound capture was possible here. |

## Settings the profile must carry

Written fresh per session as `$GROK_HOME/config.toml` (no key in the file; every key
below was parsed by `inspect` with no `configWarnings`, checked by
`TestGrokProfileSettings_ParseWithoutWarnings`):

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

Run on this runner (Linux x86_64, Grok Build 2.0.31, `AF_UNIX` refused):

| Probe | Answer it checks | Result here |
|---|---|---|
| `TestGrokVersion_PinnedRelease` | Q1 version/channel | pass |
| `TestGrokInspect_UntrustedProjectHoldsBackSurfaces` | Q2/Q3 untrusted project surfaces, MCP server loaded | pass |
| `TestGrokInspect_TrustedProjectLoadsSurfaces` | Q2/Q3 trusted project surfaces and hook sources | pass |
| `TestGrokConfig_OverlayPrecedence` | Q3 `GROK_CONFIG` vs `GROK_CONFIG_PATH` vs `config.toml` | pass |
| `TestGrokHome_IsolatesConfigHooksAndTrust` | Q3 `GROK_HOME` isolation | pass |
| `TestGrokModels_CustomModelWithoutSignIn` | Q7 custom model / `XAI_API_KEY` / `whoami` | pass |
| `TestGrokProfileSettings_ParseWithoutWarnings` | profile settings parse; trust gate stays on | pass |
| `TestGrokACP_InitializeReportsCapabilities` | Q5/Q2 ACP `initialize` capabilities and auth methods | pass |
| `TestGrokACP_SessionPromptAndConfigSwitch` | Q5/Q7 prompt, model + effort switch, key header | skip: AF_UNIX refused |
| `TestGrokACP_TwoSessionsAndCancel` | Q5 two sessions, cancel | skip: AF_UNIX refused |
| `TestGrokACP_PermissionRequest` | Q5 permission request and refusal | skip: AF_UNIX refused |
| `TestGrokACP_ResumeAfterHardKill` | Q5 resume after kill, old permissions vs new `yoloMode:false` | skip: AF_UNIX refused |
| `TestGrokACP_HookShellFailureModes` | Q2 shell hook deny/crash/hang/unreadable, fail-open vs `failClosed` | skip: AF_UNIX refused |
| `TestGrokACP_UntrustedProjectHookDoesNotRun` | Q2 untrusted project hook held back | skip: AF_UNIX refused |
| `TestGrokACP_HookCoversFileEdits` | Q2 hook on file edit tool | skip: AF_UNIX refused |
| `TestGrokACP_HookCoversToolServerCalls` | Q2 hook on MCP tool server call | skip: AF_UNIX refused |
| `TestGrokACP_HookCoversSubagentShell` | Q2/Q6 hook on a sub-agent's shell call | skip: AF_UNIX refused |
| `TestGrokACP_WorkflowsAndSubagentsDisabledOffersNoExecute` | Q6 settings remove `Execute`/sub-agent tools | skip: AF_UNIX refused |

Where grok is not installed every probe skips (`GROK_BIN` or `PATH`); where Unix
sockets are refused the session probes skip with that reason.

**Not done here, and what a runner needs:**

1. Run the live probes on a host where the agent host can open a Unix socket
   (Linux or macOS), and record their `MEASURED` log lines back into this ADR:
   hooks firing for shell/file/MCP/subagent, failure modes with and without
   `failClosed`, permission request and refusal, two sessions and cancel, model
   and effort switch value shape, resume after a hard kill with `yoloMode:false`,
   and the tool list with workflows/subagents disabled.
2. Measure the macOS facts on a macOS host/runner: install, digests (download and
   hash), `GROK_HOME`, `inspect`, `models`, and the ACP launch; this record has
   Linux only.
3. Capture live outbound traffic with telemetry/trace/feedback/off settings on a
   runner with the daemon up, and check it against the embedded-host list in §4.
4. Find or build a start receipt for the guard (a blocking `UserPromptSubmit` nonce
   probe is the first candidate) and measure whether managed/requirements policy can
   pin hooks outside the session-writable home (ADR 805 §6 item 3 and §7).
5. Measure a sandbox/closed-network posture with the agent host's Unix socket
   allowed and owner-only, and whether the socket needs anything beyond directory
   permissions for authentication.
6. Measure whether the `[update]`/env switches stop the self-update on a live start,
   and whether auth storage moves with `GROK_HOME` using an actual sign-in (not
   done here: no sign-in by design).
7. Measure whether an untrusted project's `[mcp_servers]` actually starts a server
   on `session/new`; `inspect` lists it, the session could not start here.
