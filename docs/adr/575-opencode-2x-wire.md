# 575 — the opencode 2.x server is a second wire protocol: the measured mapping, and where it is translated

Part `probe` of the plan on #575, measured under #668. Nothing here changes the driver;
every statement is something a real 2.x server did, answering a stub model provider on
loopback with no credential and no spend. The harness that made them is
`internal/drivers/opencode/v2probe_integration_test.go` (gated; see *Reproducing*), and
the recorded wire is in `internal/drivers/opencode/testdata/v2`.

## What was measured

| | |
|---|---|
| 2.x | **2.6.6**, the newest 2.6 release on 2026-12-21, official `opencode-linux-x64.tar.gz`. Archive sha256 `66c939505a2f03124afbe472501be419ab12c41458563ae09932c8bc6aa5072e` (matches the release's published digest); the extracted binary is `5328c4344c275168580a3c44657079ecfa4edd5d63602cf98acd3aec76463134` |
| 1.x | **1.19.6**, official `opencode-linux-x64.tar.gz`, archive sha256 `47734e08968b30cc22a0bffb6d9feeed76ad4aa743213a12122040392d09a057` (matches the published digest); extracted binary `aab0a58cd7fc5a1f17495b76c08e79989d331653d8b63156aca2f6e9e36d1173` |
| macOS arm64 archives | `opencode-darwin-arm64.zip`: 2.6.6 sha256 `bb743972e90a818371c432e7076646b7fb2872b94c8b3ebd31717de4c636253d`, 1.19.6 sha256 `c0be3f34dde2fdcb31b25120f303c6ed5b69b828f16e5e0fbecff21a882adda1` (both match the release's published digest; recorded after the measurements below, which are Linux ones; `scripts/opencode-releases.sha256` is the list the workflows check) |
| Machine | Linux x64, 16 cores, a shared machine under other load (load average 8 to 28 while measuring); both versions ran in turn on it, never apart |
| Provider | an OpenAI-compatible stub in the test process: text, a tool call, a slow stream, a 400 |

The earlier measurements on 2.5.1 were repeated on 2.6.6. Unchanged: `--log-level WARN`
is refused (lower case only), `--pure` is not a flag, the basic-auth user is always
`opencode` (`OPENCODE_SERVER_USERNAME=someone` makes the right user answer `401`), `GET
/session` answers `200` and a web page with no password, and `auth.json` is read once.

## 1. Fixtures

`testdata/v2/*.json`, one file per case: `text-turn`, `tool-call`, `permission-ask`,
`permission-reject`, `question-form`, `abort`, `failed-turn`. Each holds the requests the
harness made, the server's answers, and the session's events in order, with ids,
times, paths and the version replaced by placeholders. `TestV2Probe_Fixtures` runs the
same steps against a real 2.x server and compares; it passed five runs in a row on the
recording machine.

What the cases show that the rest of this page depends on:

- A prompt returns when the message is *queued*, not when the agent is done. The turn is
  over when the session's newest message is `{type:"idle", outcome}` (`succeeded`, `failed`,
  `interrupted`) and the event `session.execution.succeeded|failed|interrupted` has
  been sent.
- A shell tool call is named `shell` on 2.x. A provider that says `bash` is answered by
  a repair that runs it as `shell` and puts a `<tool-repair>` note in the result.
- A refused ask (`reject`, optional `message`) ends the tool as `failed` with the message,
  and the turn goes on.
- A failed turn is `session.step.failed` then `session.execution.failed` with
  `error:{type:"provider.invalid-request", message, status, response.body}`. A provider
  error that can be retried (a 5xx, an error object inside a `200` stream) is *not*
  a failure: it is `session.retry.scheduled {attempt, at, error}` over and over, with
  the session still active.
- An abort ends with `session.text.ended` (the text so far is kept), `session.step.failed
  {type:"aborted"}`, `session.execution.interrupted {reason:"user"}`, and the idle
  marker `outcome:"interrupted"`.

## 2. Permission rules: when they are in force

**Finding.** The server answers HTTP before its configuration is loaded. For about one to
two seconds after `GET /api/info` first answers (under load it was 2.6 s), the default agent holds only the
default rules (`* allow`; a rule only the configuration names is missing from
`GET /api/agent/build`). The configuration arrives with the events `agent.updated`,
`provider.updated`, `model.updated`, `integration.updated` (together, 1.1 to 2.6 s after the
server started in the runs watched by hand). This is what 2.5.1 showed as `allow`
for rules the configuration denies.

**The load is per folder and starts on first use (muster #704 finding 5, rework 3).**
A comment written while fixing finding 4 said a working directory reached through a
symbolic link does not get the session's configuration, so its rules never enter force.
That is not the cause. Measured on 2.6.6: for a folder reached through a link the
readiness marker is missing when the agent list is first read (375 ms after it was used)
and present a moment later (619 ms), and a real folder with no relation to a running
session behaves the same. The runtime loads a folder's configuration the first time that
folder is used, so what a create sees depends on how long after the first read it looks
— which is exactly why the start waits for the marker (its readiness-marker poll) instead
of trusting the first answer. The link is not the cause; the per-folder load is.

**What holds from the first prompt, measured (`TestV2Probe_PermissionRulesHoldFromFirstPrompt`:
4 fresh servers per arm, a prompt sent the moment the server answered):**

- **Rules sent in the session-create body** (`permissions:[{action,resource,effect}]`,
  `effect` is `allow|deny|ask`, applied on top of the agent's rules) were in force:
  4 of 4 raised the ask, none ran the tool unasked.
- **Rules in the configuration file** also held: 4 of 4 raised the ask, because the
  server **holds the first prompt** until the configuration is loaded (the prompt is
  accepted after about 0.7 s median and 3 s p95, against milliseconds later in the
  session; table in section 5). The default agent did lack the configuration's rule when
  the server first answered in all four, so the window is real and the hold is what
  closes it. 2.5.1 answering `allow` is not reproduced on 2.6.6 in these 8 starts; it
  was seen twice in a small number of starts, so a hold that fails under heavier load is
  not excluded, which is the reason to send the rules on the create body.

**Answer (ruling on #697, option A).** Send **no** rule list in the session-create body.
The measured stop condition below is decisive: a create-body list of the parent agent's
rules made a subagent run under the *parent's* rules (the denied command ran in 4 of 4),
while with **no** `permissions` in the body the child ran under its own agent's deny (0 of
4). So the body carries no rules. The rules a session runs under are the ones the server
resolves from its configuration for *that session's agent*; #696's start already waits for
the configuration to load (the readiness-marker poll), so the load-order window the
create-body list once guarded against is closed by that wait, not by the body.

Before it creates, the driver *proves the rules are in force* rather than trusting the
window it cannot see: it reads `GET /agent?location[directory]=<dir>` for the session's own
directory and requires the start's own marker rule — the inert `permission.external_directory`
deny #696 wrote — to appear in the rules of the session's own agent **and every other listed
agent**, because any listed agent can become a subagent. If a listed agent never carries the
marker by design, that is the stop condition on this issue: the driver refuses and reports,
it does not skip the agent silently.

Rule names are 2.x's own: `bash` is `shell`, a subagent is `subagent` (the driver's
`task`), `edit`, `read`, `webfetch`, `question` are as before, and a `deny` on a tool
removes it from the model's tool list (the model is then told `No tool named "shell"`).

**In the driver (part `rules`, #697).** A create sends no `permissions` at all. Before it,
the driver runs the marker proof above and refuses the create when the agent list is
unreadable or empty, when a *named* agent is not listed (matched by `id`, the runtime's own
key — 2.6.6 lists the default as `id:"build"`, `name:"Build"`), or when the server wrote no
marker. The default agent is the configuration's own default, and `build` only when the
configuration names none. A create whose answer holds *any* stored rule list is refused: the
runtime stores no rules the driver did not send, so a non-empty list means the server applied
a posture the operator did not choose. On a relaunch the same proof runs, the session's
stored list is cleared with `PATCH /api/session/{id}` `{"permissions":[]}` (measured: answers
`204`), and the session is read back — the hook stops if any rule remains. That clearing of
an old stored list and the read-back are the facts the probe did not measure; the gated test
on #697 covers them, and the report states what remains unverified without the binary.

**Landing review, 2026-12-21 — the create-body answer, and the ruling on it.** Measured on
2.6.6 with a stub model provider and a parent agent that allows the shell against a child
agent that denies it (the child started by the runtime's own `subagent` tool, 4 fresh servers
per arm): a create-body list of the parent agent's rules let the denied command run in the
child in **4 of 4**, and the child's stored list became the parent's; with **no**
`permissions` in the create body the denied command ran in **0 of 4** and the child ran
under its own agent's deny. A rule list in the create body therefore makes a subagent run
under its parent's rules, not its own — the stop condition on this issue. The route and
correctness facts below are settled regardless: the agent list takes the directory as
`location[directory]`, a create names an agent by its `id` (2.6.6 lists the default as
`id:"build"`, `name:"Build"`), and `PATCH /api/session/{id}` answers `204` and reads back.
**The ruling is option A** — send no rule list in the create body, prove the marker is in
force before the create, refuse a create whose answer holds a stored list, and clear the
stored list on a relaunch — recorded on #697.

**The 2.x line ships no outside-directory ask (muster #709).** 1.19.6 gives every agent
`external_directory` `*` = `ask`. On 2.6.6 a server this driver did not configure gives
`build`, and an agent that sets no permissions, no `external_directory` rule at all, so its
`*` = `allow` applies — there is no default ask. Measured on 2.6.6 with the stub model
provider, the `write` tool given an absolute path outside the session's directory and each
start a fresh server created through the driver, 20 starts per arm:

| session | file written | asked |
|---|---|---|
| ordinary, agent sets no outside rule | 20 of 20 | 0 |
| ordinary, agent sets `external_directory` `*` = `ask` | 0 of 20 | 20 |
| ordinary, agent sets `external_directory` `*` = `deny` | 0 of 20 | 0 |
| pre-approved in a sandbox (the driver writes deny plus the opened roots) | 0 of 20 | 0 |

A configured rule holds every time, so only the missing default is at fault. The driver
therefore writes it: for a 2.x session that is **not** pre-approved, `external_directory`
`*` = `ask` goes into the session's own configuration, then an `allow` for each of the
runtime's own output directories (below, muster #725), then the read roots (#509), then the
readiness marker, so the runtime's last-match-wins order lets the runtime read its own
output and a named read root still be read, and an agent's own `external_directory` rule
still override the default. It is written only on the 2.x wire; the 1.x configuration is
byte-for-byte what it was, which a unit test pins. Whether the runtime merges an agent's
own rule *after* the session default
(so the agent wins, as #697's arms assume) is the fact the gated arms `outside-default-ask`
and `outside-override-allow` settle on a real 2.6.6. The accept note on #709 — that the 1.x
default ask ships with `allow` for the runtime's own `tool-output` and temporary directories,
which a `*` = `ask` from the configuration might win, re-parking a session that reads its own
saved tool output — is measured on 2.6.6 (muster #725). A shell command whose output is too
large to show inline is saved under `<dir>/xdg/data/opencode/shell/<hash>/sh_<id>.out`; a read
of it names a path outside the session's working directory, and under the `*` = `ask` alone the
read parks on the ask (reproduced against a real 2.6.6). Writing `*` = `ask` and then an
`allow` for `<dir>/xdg/data/opencode/shell/*` before the readiness marker leaves the read
unparked while a read of any other outside path still asks. The temporary directory is **not**
where the runtime puts tool output on this line: a read under `<dir>/tmp` still parks, and the
runtime itself created only a loader file there. `tool-output` is allow-listed beside `shell`
because the runtime names it as the other store, but no run exercised it — a large `read`
produced no saved output, the result stayed inline — so its allow is written but unverified.
The allow covers the two output directories and **not** the data directory that holds them:
the session's credentials and its conversation database stay behind the ask, which a unit test
pins. The gated test `TestV2Wire_ASessionReadsItsOwnSavedOutputWithoutAsking` covers both the
parking control and the unparked read.

**The outside-directory ask does not follow a symbolic link, on either line
(muster #704 finding 2).** The ask judges the path as it is written, so a link
inside the session's working directory that names a file outside it is read and
written with **no** ask. The ask is therefore not a boundary between a session and
the rest of the machine; a sandbox is. Measured on both lines, the same result for
a link to a file and a link to a directory, and for reads and writes:

| Line | Rule | Outside path, named directly | Through a link in the working directory |
|---|---|---|---|
| 1.19.6 | none | ask | **no ask** |
| 1.19.6 | catch-all ask | ask | **no ask** |
| 2.6.6 | none | no ask | **no ask** |
| 2.6.6 | catch-all ask | ask | **no ask** |

Through the driver's own `Create` on 2.6.6, the catch-all ask the driver writes
holds for a **direct** outside path — reads ask for the runtime's default agent,
`build`, `plan` and an operator's agent, and a write asks for the default agent —
but **not** for a link: a read through a link returned the private file with no ask
for all four agents, also through a link under the session's own `shell/` directory,
and after a 1.x-origin session was relaunched on 2.6.6; a write through a link
changed the outside file with no ask. This is **not a regression** on the 2.x line —
1.19.6 does the same — so it does not block admitting 2.6.6, but no statement that
such a path "is not exposed here" can stand against it. The gated test
`TestV2Wire_AnOutsideAskDoesNotFollowASymbolicLink` pins the behaviour through
`Create`, with a direct-path control, so a runtime that starts resolving links is
noticed.

## 3. The mapping

*Routes.* Every 2.x route is under `/api/`, answers `{data: ...}` (a list also carries
`cursor`; routes that read a directory also carry `location`), and a missing or wrong
password is `401 {"_tag":"UnauthorizedError"}`. The driver today reads 1.x answers
unwrapped.

| 1.x (what the driver calls) | 2.x | Notes |
|---|---|---|
| `GET /session` as readiness | `GET /api/info` → `{version, pid, urls, paths, capabilities}` | 1.x readiness is an accident; 2.x has a real route, and it needs the password. `GET /session` here is a web page, `200`, no password |
| `POST /session?directory=` `{title, agent, model:{providerID,id}}` | `POST /api/session` `{title, agent, model:{providerID,id,variant}, location:{directory}, permissions, metadata, id, parentID}` | `id` makes a retry safe (the same id returns the same session). `directory` moves into the body |
| `GET /session/{id}` | `GET /api/session/{id}` | gains `outcome` (`succeeded|failed|interrupted`), `time.busy`, `time.idle`, `tokens`, `cost` |
| `GET /session?directory=` | `GET /api/session` (`directory`, `limit`, `order`, `cursor`, `search`, `parentID` as query) | paged |
| `DELETE /session/{id}` | `DELETE /api/session/{id}` | |
| `GET /session/status` | `GET /api/session/active` → `{data:{<id>:{type:"running"}}}` | only running sessions are listed; a session parked on an ask or a form is still `running` |
| `POST /session/{id}/prompt_async` `{parts, agent, system}` | `POST /api/session/{id}/prompt` `{text, files, agents, skills, metadata, delivery, id, resume}` | **No `agent` and no `system` per prompt.** The agent is a session setting (`POST /api/session/{id}/agent`); the system text is a session instruction entry (`PUT /api/experimental/session/{id}/instructions/entries/{key}`), which lasts, where the 1.x field applied to the one prompt that carried it |
| `POST /session/{id}/abort` | `POST /api/session/{id}/interrupt` → `{interrupted:true|false}` | `false` means nothing was running |
| `GET /session/{id}/message[?limit=]` | `GET /api/session/{id}/message` (`limit`, `order`, `cursor`, `type`) | a different shape: newest first, a list of `idle`, `assistant {content:[text\|tool\|…], finish, tokens, time}` and `user {text}` messages, not `{info, parts}`. Paged: no `limit` gives 50 a page, `limit` accepts at most `200` (`limit=1000` is `InvalidRequestError: at most 200`), and the answer carries `cursor.next` even on the last page, whose following page is empty. A whole record is read by asking again with each `cursor.next`; a `limit` bounds how much is read, so it is kept on every page. Reading `cursor.next` alongside `limit` is measured (muster #699): a 110-turn session read whole as 220 messages, and `limit` 1, 2, 32, 100, 128, 201 and 512 each returned a page whose newest message is the newest (the driver clamps `limit` to 200 before sending it) |
| `GET /session/{id}/message/{mid}` | `GET /api/session/{id}/message/{messageID}` | |
| `GET /permission` | `GET /api/permission/request` and `GET /api/session/{id}/permission` | `{id, sessionID, action, resources, save, source:{type:"tool",messageID,id}}` |
| `POST /permission/{id}/reply {reply}` | `POST /api/session/{sid}/permission/{rid}/reply {decision, message}` → `204` | `once|always|reject`; the session id moves into the path. `save` carries the pattern an `always` would store (such as `echo *`); `GET /api/permission/saved` lists them (storing was not tried) |
| `GET /question` | `GET /api/form`, `GET /api/session/{id}/form` | a question is a form with `metadata.kind:"question"` and fields `q0…` with `options` and `custom`. No other form kind was seen |
| `POST /question/{id}/reply` | `POST /api/session/{sid}/form/{fid}/reply {answer:{q0:"A"}}` → `204` | |
| reject a question | `DELETE /api/session/{sid}/form/{fid}?message=` → `204` | the tool ends `failed` with that message; with no `message` it ends as dismissed and the turn is interrupted (muster #812) |
| `GET /config/providers` | **none that lists a provider the configuration defines** | `GET /api/provider` entries carry `id` and no `models`; `GET /api/model` entries carry `id`, `modelID`, `providerID`. On a driver-started server neither route carries the configured provider from the first read: right after `/api/info` answers they answer from the model list built into the binary (the runtime's own `opencode` provider), and the configured provider's entries (`/api/provider` still with no `models`) appear a moment later — on an idle host within ~10 ms of readiness, but under load still the built-in list up to ~450 ms after readiness (measured on 2.6.6, muster #710), not once a turn loads the provider. `GET /api/config` returns the configured provider under `info.providers` from the first read, so a reader can tell the two apart; a reader of the two routes must settle until they name the configured provider before judging a model or an effort (muster #384, #710) — except a provider the configuration's own `policies` deny, which no route ever lists and so must not be waited for. The `policies` the configuration resolves (`disabled_providers`, `enabled_providers` and the driver's own provider policy) arrive as `{action:"provider.use", effect:"allow"|"deny", resource:"<pattern>"}` entries, `resource` being the configured text as written and read as a pattern over provider ids (measured on 2.6.6, muster #748: `*` is any run of characters, none and `/` included; `?` is exactly one; a `\` on either side reads as `/`; a pattern ending in ` *` also matches without that tail; every other character, brackets and braces included, is literal; case-sensitive; there is no escape), one list per document: the HIGHER-precedence document wins a provider's rule, and within one document the LAST matching rule wins, so `deny *` then `allow stub` allows stub (measured on 2.6.6, muster #710). The catalog needs its own source, not a route swap (muster #657). A model's reasoning-effort variants ARE carried, from two places (muster #710): `GET /api/config`'s `info.providers.<providerID>.models.<modelID>.variants` is an ARRAY of `{id, settings}` and names the DECLARED variants from the first read — the operator's object form is normalised to this array, and the key is absent when none are declared — while `GET /api/model` carries the full accepted set once the route has picked up the configuration, a moment after readiness and still before any session exists — measured on 2.6.6, not once a turn has loaded the provider (the declared set, or the runtime's own auto-generated `low|medium|high` when none were declared). Each variant's effect is whatever its `settings` say, not its id: a variant whose `settings` is empty applies nothing, so a variant id in the record is necessary but not sufficient proof the effort reached the provider |
| `GET /config`, `GET /agent`, `GET /mcp` | `GET /api/config`, `GET /api/agent`, `GET /api/mcp` | directory is `?location[directory]=`; a bare `?location=<dir>` is `400 Expected object at ["location"]`. `/api/config` is a list of `{type:"directory"}` and several `{type:"document", info}` entries in precedence order (the service's own file, the project's `opencode.json`, the inline configuration); the document's `model` is an object `{providerID, model}`, and `/api/mcp` is an array of `{name, status:{status, error?}}`. Each `/api/agent` element is `{id, name, mode, hidden, description, system, model:{id, providerID}, request:{body, headers, settings}}`: the prompt is `system` and the temperature is `request.body.temperature`, not top-level `prompt`/`temperature` fields |
| `GET /event` | `GET /api/event` (SSE, `: heartbeat` lines) | see below |
| `auth.json` rewritten by the driver | **ignored after the first read** | see *Sign-in* |
| start flags `--print-logs --log-level WARN --pure` | `--log-level warn` (lower case); `--pure` does not exist | server logs print only with `--standalone` on the CLI; `serve` writes `server listening on …` |

*A question's reply* (muster #812, measured on 2.6.6 and on 1.19.6). Both lines take one reply for
the whole ask, several questions and a multiple choice included (2.x `{answer:{q0:"…",q1:["…"]}}`,
1.x `{answers:[["…"],["…"]]}`), and words that are no option's reach the model. **Both also accept a
reply that leaves questions out**, and tell the model they are `Unanswered`. A second reply is `409
FormAlreadySettledError` on 2.x and `404 QuestionNotFoundError` on 1.x.

*Events.* A 2.x event is `{id, created, type, location?, data, durable?}`. Both
lines name the session in the payload.

| 1.x event | 2.x event | Notes |
|---|---|---|
| `session.status {busy}` | `session.execution.started` | |
| `session.status {idle}`, `session.idle` | `session.execution.succeeded` / `.failed` / `.interrupted` | 2.x names which of the three ended the turn |
| `session.status {retry}` | `session.retry.scheduled {attempt, at, error}` | |
| `session.error` | `session.step.failed {error}` then `session.execution.failed {error}` | |
| `message.updated` (assistant, tokens, finish, error) | `session.step.started {assistantMessageID, agent, model}` and `session.step.ended {finish, tokens, cost}` | `session.step.first-token` and `session.step.streamed` are new; `session.usage.updated` is the running total |
| `message.part.updated` + `message.part.delta` (text) | `session.text.started {ordinal}`, `.delta {ordinal, delta}`, `.ended {ordinal, text}` | one text block per `ordinal` |
| `message.part.updated` (reasoning) | `session.reasoning.started|delta|ended` | named in the schema; not produced by the stub |
| `message.part.updated` (tool: pending, running, completed, error) | `session.tool.input.started {id,name}`, `.input.delta`, `.input.ended {text}`, `session.tool.called {input}`, `session.tool.progress {metadata}`, `session.tool.success {content, metadata}` / `session.tool.failed {error}` | a tool is announced three or four times, not once with a state; `executed` says the runtime itself ran it |
| `permission.asked` / `.updated` | `permission.asked {id, action, resources, save, source}` | |
| `permission.replied` | `permission.replied {requestID, reply}` | |
| `question.asked` / `.replied` / `.rejected` | `form.created {form}` / `form.replied {id, answer}` / `form.cancelled {id}` | |
| `session.created` / `.updated` / `.deleted` | `session.created {slug, version, title, permissions, model, …}` / `session.renamed` / `session.deleted` | |
| `message.removed`, `message.part.removed` | none seen | 2.x has `session.revert.staged|committed|cleared` |
| `session.diff` | `GET /api/session/{id}/diff` | no event |
| part `subtask`, `patch`, `snapshot`, `file`, `compaction` | `session.compaction.*`; a subtask is a child session created with `parentID` that reports to its parent as a `<background-result kind="subagent">` message | measured: the parent's call is a `subagent` tool that ends at once as `state.status` `completed` while its `state.metadata.status` stays `running` and `state.metadata.sessionID` names the child — so the call's own content text ("working in the background") is never its output; the child reports back as a `type:"synthetic"` message carrying `metadata.source:"subagent"`, `metadata.childID` and `metadata.state`, its text a `<background-result kind="subagent" sessionID=… state=… description=…>` body. The stub starts a subagent from a `subagent` tool call |

Skipped on purpose, because the stub cannot produce them or they are timing noise:
`session.inbox.*`, `session.instructions.updated`, `session.tool.progress` (present or
absent by timing), the many `*.updated` configuration events.

*Sign-in renewal and removal.* The driver renews a ChatGPT sign-in by rewriting
`auth.json` in the session's data directory, which 1.x reads before every request. On
2.6.6 the file is read **once**: a rewrite changed nothing on the same server or after a
restart (the first value stays in the server's database). The 2.x routes:

- store: `POST /api/credential {id, integrationID, label, value:{type:"oauth", methodID, refresh, access, expires}, activate}`
  - measured: `integrationID` is `"openai"` and `methodID` is `"chatgpt-browser"` (the
    sign-in method the ChatGPT subscription flow registers).
  - the account id lives at `value.metadata.accountID`, beside `type`/`methodID`/... — not
    inside `refresh`/`access`. A sign-in with no account id stores no `metadata`.
- renew: store a second credential with `activate:true` (the first goes `active:false`),
  then `DELETE /api/credential/{id}` the old one. `PATCH` changes only the label.
- remove: `DELETE /api/credential/{id}` → `204`; the list is empty after.
- measured effect: a stored sign-in makes `openai` appear with base URL
  `https://chatgpt.com/backend-api/codex` and a `chatgpt-account-id` request header; the
  provider and integration routes report it against the project's directory. The provider
  route's `location` is an **object**: `GET /api/provider?location=<dir>` is refused with
  `400 Expected object at ["location"]`, while `GET /api/provider?location[directory]=<dir>`
  answers `200`. Removing the credential takes both away.
- **`GET /api/credential` returns every stored secret in clear** to whoever holds the server
  password. The password is the driver's own, but a driver that logs this route's body, or a
  second client of the server, reads the tokens.

## 4. Tool processes and the server

A process the model starts through the shell tool (`TestV2Probe_ToolProcessesDieWithServer`),
with the server ended by `SIGKILL` to its process group (the way a supervisor ends it) and by
`SIGTERM` to the server alone:

| | foreground, long | backgrounded with `&` | detached with `setsid nohup` |
|---|---|---|---|
| 2.6.6, either way | **ends** | survives | survives |
| 1.19.6, either way (measured by hand) | survives | survives | survives |

2.x runs shell commands under a small `opencode-pty` daemon (its own process group,
unpacked into the cache), and that daemon ends with the server and takes the foreground
command with it. A command the model sends to the background or detaches is a child of
nothing and survives on both lines, as it does on 1.x. 2.x is better than 1.19.6 here and
not complete: whatever the driver does today about orphaned tool processes is still
needed.

## 5. Speed, freeze and memory

Twenty runs of every arm, `TestV2Probe_Speed`, one server at a time, each a fresh server
in an empty directory, the five arms taking turns so a slow minute on the machine falls on
all of them. Milliseconds, median / p95. "Start to ready" is the first `200` from each line's
own readiness route (see the mapping: they are not the same event). "Event lag" is the time
from the server's own end-of-answer stamp to the arrival of the idle event on the stream.
Memory is the server's own resident size (`ps -o rss`), not its children, 2 s after the
first turn and after 30 further turns that each run a shell command.

| arm | runs | froze | start to ready | prompt accepted | to first token | to idle | event lag | RSS after start, MiB | RSS after 30 turns, MiB |
|---|---|---|---|---|---|---|---|---|---|
| 1.19.6 as the driver starts it | 20 | 0 | 4221 / 4632 | 11 / 17 | 1259 / 1795 | 1259 / 1796 | 17 / 249 | 724 / 811 | 1567 / 3231 |
| 1.19.6 + `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER` | 20 | 0 | 4250 / 5077 | 10 / 43 | 1584 / 2152 | 1584 / 2152 | 13 / 295 | 750 / 862 | 1061 / 2199 |
| 2.6.6 default | 20 | 0 | 303 / 810 | 704 / 2988 | 1341 / 3248 | 1341 / 3249 | 16 / 40 | 439 / 451 | 393 / 487 |
| 2.6.6 + `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER` | 20 | 0 | 335 / 879 | 753 / 2881 | 1478 / 3026 | 1478 / 3026 | 21 / 536 | 440 / 451 | 399 / 490 |
| 2.6.6 + `OPENCODE_DISABLE_FILEWATCHER` | 20 | 0 | 304 / 407 | 710 / 1921 | 1195 / 2243 | 1203 / 2243 | 13 / 561 | 435 / 444 | 438 / 492 |

Reading it:

- **To the first streamed token the two lines are the same** (about 1.2 to 1.5 s median on
  this loaded machine). 2.x answers its readiness route in 0.3 s instead of 4.2 s, but then
  holds the first prompt until its configuration is loaded (0.7 s median to accept, 3 s
  p95), so the time a caller waits from start to first token does not improve. After the
  first turn a prompt is accepted in milliseconds on both.
- **Event delivery** is the same order on both (median 13 to 21 ms). The p95 of 250 to
  560 ms is a few runs on a loaded machine, in every arm.
- **Memory is the difference.** 1.19.6 starts at 0.7 GiB and grows to a median 1.5 GiB (p95
  3.2 GiB) after 30 short turns; 2.6.6 starts at 0.44 GiB and does not grow (0.39 to 0.44 GiB).
  This is one server on its own with one long session, not the many-connections case the 2.x
  bounded queue is for.
- No server in these 100 runs froze. The freeze needs servers starting together, next.

**Started together** (`TestV2Probe_StartedTogether`): 10 servers started at the same moment,
each in its own `git worktree` of a repository of 3000 small files, each given one turn;
two rounds, so 20 servers per arm. A server counts as frozen when it did not finish the turn
in 40 s. Silence is the longest gap in a probe sent every 250 ms; the busiest second is the
server's own CPU in cores.

| arm | servers | froze | to first token, ms (median / p95) | longest silence, ms (median / max) | busiest second, cores (median / max) | children left unreaped |
|---|---|---|---|---|---|---|
| 1.19.6 as the driver starts it | 20 | **20** | none | whole run | n/a | 0 |
| 1.19.6 + `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER` | 20 | 0 | 4177 / 4921 | 1686 / 2295 | 1.12 / 1.66 | 0 |
| 2.6.6 default | 20 | **20** | none | whole run | n/a | 0 |
| 2.6.6 + `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER` | 20 | **20** | none | whole run | n/a | 0 |
| 2.6.6 + `OPENCODE_DISABLE_FILEWATCHER` | 20 | 0 | 3352 / 3683 | 1632 / 2176 | 1.38 / 1.53 | 0 |

- **2.6.6 freezes exactly as 1.19.6 does** when servers start together, and **the variable
  that repairs 1.19.6 (#682) does nothing to 2.6.6**. The one that does is
  `OPENCODE_DISABLE_FILEWATCHER`: 0 of 20 against 20 of 20. Checked by hand on the frozen
  servers: the main thread waits on a futex at about 0 % CPU, there is no child, and one TLS
  connection to the models catalog host holds unread bytes; the log's last line is the
  watcher subscribing. The first-turn freeze of #666 therefore is **not** fixed by moving
  to 2.x, and a repaired 1.19.6 is as good as a repaired 2.6.6 for it.
- Alone, in an empty directory, a server did not freeze in any of 60 runs (above). An
  earlier small run, taken while other servers were starting on the machine, froze 2 of 2 on
  2.6.6 default. Starting together, or under load, is what brings it on.
- No unreaped child was seen after a finished turn on any arm. The busy second of the
  repaired arms is a core and a bit while a turn starts; no stretch of a full core with no
  answer was seen in the arms that finished (the longest silence was 2.3 s). The period of
  10 to 110 s seen on 1.19.6 in #682 is the freeze itself: here it is a server that never
  answers again, at no CPU.

## 6. Session data

`TestV2Probe_SessionDataBothWays`, on copies of the data directory. A 1.19.6 session
that held two turns (five messages, one with a tool call) was opened on 2.6.6: it was
listed, its messages were read (six: the idle marker is one), and a new prompt continued
it. The 2.x migration reports `{"status":"completed"}` at `GET /api/experimental/migration/v1`.
The same directory opened again on 1.19.6 afterwards still started and read its five
messages, as did an untouched copy. Forward-only migrations were the worry in the 2.6.0
notes; for this size of session nothing was lost in either direction.

**A large session** (muster #770, first author's runs). Histories of synthetic
user/assistant messages of 8,000 characters each, moved by 2.6.6 through the driver:

| messages / database | move |
|---|---|
| 30,000 / 328 MB | relaunched, 6.2 s |
| 60,000 / 657 MB | relaunched, 19.6 s |
| 120,000 / 1.3 GB | **failed every time** at the ~24 s relaunch deadline |

Outside the driver that 1.3 GB move took 78 s, with a peak engine RSS of 2.9 GB and the
session's directory growing to about 2.8 times the database. 2.6.6 mostly answers nothing
while it moves; once `/api/info` answered first and the session then read `404` for 78 s.
**An interrupted move keeps nothing**: after the killed starts the new tables held 0 rows
and the old messages were intact, so every retry starts from zero.

So a first move is now given a budget sized to the history — 1 s per 4 MB of
`opencode.db` + `opencode.db-wal`, capped at 10 minutes — instead of the ordinary relaunch
deadline, and the move runs detached from the request that started it. While it runs the
session reads `unknown`, "its history is being moved to the runtime's 2.x store", a send
is refused with that cause, and a revive, interrupt or restart answers retryable (a repeat
joins the move). A move that needs more than 10 minutes still never finishes; nothing past
1.3 GB was measured. See `docs/install.md`.

## Decision: where 2.x is translated

**At the transport, as the plan on #575 chose, with two exceptions that are not a
transport matter.**

For the transport: every read and write the driver makes has a 2.x route that carries the
same fact, and the fixtures show the facts survive the move: the idle state and its
cause, the failure and its error, an abort, an ask with its choices, a form with its
fields, a tool call with its input and output. The 2.x answers are bigger and arrive in
other shapes, but nothing the driver reads was found missing from them, so a translator
in `exchange` that returns the 1.x shapes keeps the call sites, and with them the
nineteen files and the 1.x requests byte for byte.

The two that need the driver to know it is talking to 2.x:

1. **The model catalog.** 2.x lists no provider that the configuration defines. The
   catalog check (a model outside the catalog is refused) needs the configuration's own
   document, and what is in it is not what the catalog route answered. That is a new
   source, to be read through a seam in `catalog.go`.
2. **The per-prompt `agent` and `system`.** 1.x applies them to the one prompt. 2.x has
   session state. A translator can send a state change and then the prompt, under the
   session lock the driver already holds, but the *meaning* changes (the system text lasts)
   and the driver must clear it when a prompt without one follows. That belongs in the
   driver's prompt path, not in a byte-level translation.

**What would overturn this**: an event the driver depends on with no 2.x source. None was
found among those it reads today (`part.removed` and `message.removed` are used for
bookkeeping on 1.x and have no 2.x counterpart; whether the driver needs them was not
checked), and a subagent's record, which is measured in §3 and read by the carry below.
Both are for the `transcript` part to settle; if either needs a decision the transcript
reader cannot make from 2.x events, that part is where the seam widens.

## Reading a sub-agent's record on 2.x (muster #699)

The measured sub-task facts in §3 (the last event-table row) put the reader in a shape 1.x
never produces. The runtime stamps the parent's `subagent` call `completed` the moment it
is handed off and finishes the parent's message then, while the child still works and
reports back later as a `<background-result>` message. On 1.x the equivalent call belongs
to a message still in flight (no completion time), so the record keeps reading it until it
settles; on 2.x the open call sits inside a message the runtime has already finished, the
shape a cut-off turn has (#282), which everywhere else the record reads as an interrupted
remnant.

**Decision.** The translator marks the held call (`background`, a key 1.x never writes)
and the record CARRIES it past its message: the cursor names the message, and a later
`since` read resolves the call from the whole list — wherever the cursor has moved — and
emits the completed call (the same `tool.id`) and the child's remaining entries in front of
what is new. The rules the carry keeps:

- Only a marked call is carried. Every other unfinished call in a finished message is an
  interrupted remnant, exactly as before; the 1.x record tests are unchanged, and a cursor
  issued before the mark still decodes to the same meaning.
- A carried call counts toward the same limit (64) and passes the same validation as a
  live one; at the limit the read waits, it never drops a call.
- The read's window holds the OLDEST carried message, not only the cursor's own, or a
  carried call looks deleted once its message falls out of the widened tail. A carried
  call is let go only when the whole record is read and no longer holds it.
- A carried call whose child can no longer report (its session is gone, or it named none)
  ends as an interrupted call and is let go; it is never carried for ever.
- A backward page keeps its rule: a call whose result lies at or after the `before` cursor
  is not served again as `running`.

**A later page that cannot be decoded** fails the read (`wire2MessagePages`), rather than
returning the pages before it as the whole list.

**A user prompt's `files`** (`{data, mime, source:{type:"inline"}, name}`, the base64 with
no data-URL prefix) become a 1.x `file` part after the text part, its `url` rebuilt as
`data:<mime>;base64,<data>`; a tool's returned image (`state.content` `{type:"file", mime,
name, uri}`) becomes a `state.attachments` entry, which is what the media read
(`recordmedia.go`) extracts. The record lists both; the media read returns the bytes.

**A child that failed** reports a `metadata.state` other than `completed`, and the call
reads as a failed (`error`) tool carrying the child's body as its result, not as a
completed one.

## Reasoning effort on 2.x (muster #710)

On 1.x a reasoning effort rides as a top-level `variant` on every prompt. On 2.x it rides
in the CREATE body only, as the model's `variant` (`{model:{providerID,id,variant}}`); the
prompt route carries no variant, so a later send takes the effort the session was created
with. Measured on 2.6.6, a session created with `model.variant:"high"` makes the runtime
send a top-level `reasoning_effort:"high"` in the request to the provider — the provider's
OWN body, not the server's echo — on the opening prompt AND on a later send; a create that
pins no effort sends none (`TestV2Wire_EffortReachesTheProvider`).

What decides the applied effort is the variant's `settings`, not the variant's id: a
variant named `turbo` whose settings say `reasoningEffort:"high"` applies `high`, and a
declared variant whose settings are empty applies none even though the record still names
it. The driver does not require the key to be spelled `reasoningEffort` — any non-empty
`settings` object counts as applying something; only a `settings` object that is present
and empty is dropped. So a variant id in the record is necessary but not sufficient proof
the effort reached the provider.

The accepted set: with variants declared, it is EXACTLY the declared ids — a create asking
for an undeclared one still answers 200, but the turn then fails with a
`provider.no-route` (`"Variant unavailable for <provider>/<model>: <id>"`) and no provider
request is made. With none declared, the runtime auto-generates `low|medium|high` and
accepts those. The driver reads the declared variants from `GET /api/config`
(`info.providers.<providerID>.models.<modelID>.variants`, an array of `{id, settings}`,
present from the first read) and the full set from `GET /api/model`. On a
driver-started 2.6.6 server that route is NOT complete at the first read — right after
readiness it answers from the model list built into the binary, and the configured
provider's models with their variants appear a moment later (within ~10 ms of readiness
on an idle host, but under load still the built-in list up to ~450 ms after readiness;
muster #710, the mapping row above) — so the driver re-reads until the routes name the
configured provider, rather than judging the first answer. A provider the configuration's
own `policies` deny is never listed, so the re-read does not wait for it; and the wait is
paid at most once per server, so a rule the driver cannot read cannot hold every later
read for the whole window. So a create can refuse an effort the model does not
take before it starts, rather than leaving the runtime to fail the turn.

The pin's evidence on 2.x: the assistant message record carries
`model:{id, providerID, variant}` — the variant the turn ran with — which is what resolves
the effort pin. The driver maps that `model.variant` to the message's variant; the runtime
echoes the variant it was handed, so the same empty-settings caveat above applies to what
the pin may read as honoured.

## Plugins on 2.x (muster #754)

Measured on 2.6.6, Linux x64, on a server the test starts itself with the file watcher off
(as the driver must start it), a stub model provider, and a guard plugin that is a plain
object with no import. The tests are `TestV2Plugin_*` in
`v2probe_plugin_integration_test.go`, and `TestV2Plugin_UnderTheSandbox` in
`v2probe_plugin_linux_integration_test.go`.

| Question | Result | Test (`TestV2Plugin_…`) |
|---|---|---|
| **1. Is a plugin named in the configuration loaded, from which paths, which file types?** | Yes, from the `plugins` list (1.x's `plugin` key is read too and joined to it), when the entry is a **directory**: an absolute path, a `file://` URL, a path relative to the configuration file, or `{package, options}` (the options reach `setup`). The entry file may be `index.js`, `.ts` or `.mjs`, or what `package.json` `exports` names. Also loaded with no listing: `.js` and `.ts` files and directories under `plugin/` or `plugins/` of a configuration directory (a lone `.mjs` there is not). **A listed single file, as a path or a `file://` URL, is ignored**: not listed, only a warning in the runtime's log. The module is `export default {id, setup}`; `@opencode/plugin` is supplied by the runtime, with nothing to install. | `WhichListedFilesAreLoaded` |
| **2. Is it loaded before the first prompt is accepted?** | Yes. A prompt is held until every plugin's `setup` has ended, and so is the first prompt in each further folder: with a 4 s `setup`, 4 of 4 fresh servers refused the first call, and 4 of 4 second folders. A `setup` that never ends left the prompt request unanswered, with no provider request, for the 60 s it was watched. `GET /api/plugin` does not wait: it names a plugin once its `setup` has ended, with or without a prompt. | `TheFirstPromptWaitsForASlowPlugin`, `ASetupThatNeverEndsHoldsTheTurn`, `TheListNamesAPluginWithoutAPrompt` |
| **3. Does its hook before a tool call run, and does a refusal stop the call?** | Yes. `ctx.tool.hook("execute.before", …)`; a throw or a rejection fails that call alone, the model is told why, and the turn goes on. It held for `shell` (1.x's `bash` never matches), `write`, a subagent's own calls and the calls a Code Mode script makes; a bug in the hook refuses too. **It is not asked about** an HTTP `fetch` from inside a Code Mode script, nor the shell command an automation runs later (only the `automation_create` call is). | `ARefusalInTheHookStopsTheCall`, `AWrongGuard`, `WhatTheHookIsAskedAbout` |
| **4. Is a plugin that fails to load reported, or silently ignored?** | Reported, mostly. `GET /api/plugin?location[directory]=` lists it `failed` with a reason, and the runtime's log warns, for: a syntax error, a `setup` that throws, the 1.x shape, a missing import, a directory that is not there, an unknown hook name. Nothing goes to stdout or stderr. A directory with no entry file is not listed at all. **In every case the session starts and its calls run unguarded.** | `AFailureIsListedAndTheSessionRunsAnyway`, `AWrongGuard` |
| **5. The same under the sandbox, with the plugin copied into the session's own folder?** | Yes, under the driver's own Linux profile: the copy loads and refuses with the network open, and loads with it closed (no package is fetched; a closed Linux profile allows no outbound connection, so no turn was run there). A listed directory outside the grants is left out with **no** entry. The session's shell can overwrite the copy: the folder already loaded keeps the old one, while a folder first used afterwards, and a restarted server, take the new one. | `UnderTheSandbox`, `ARunningSessionAndARewrittenGuard` |
| **6. Do a project's own plugins load beside it, and can that be prevented?** | They load: `.opencode/plugin(s)` of the project and of the folders above it (not `.claude` or `.agents`). **A project can also switch the guard off**: `"plugins": ["-<id>"]` in its `opencode.json` removes a guard listed in the server's own configuration file, and a project plugin with the guard's id takes its place wherever the guard is listed. Two ways to prevent it, below. | `AProjectsOwnPlugins` |

**Keeping a project's plugins away from a guard.** Either of these held against a project
that removes the guard, one that takes its id, and one whose own policy allows every plugin:

- A `plugin.use` policy in the server's own configuration file, deny `*` then allow the
  guard's directory (a project's policy ranks below it), **and** the guard listed in
  `OPENCODE_CONFIG_CONTENT`, which is applied after the project's configuration. The policy
  alone does not stop removal by id; the inline listing alone does not stop a plugin taking
  the id. A project's `"-*"` removes the built-in tools and instructions too, which leaves a
  session that cannot do its work; through the driver such a start is refused at the
  configuration step rather than run.
- `OPENCODE_DISABLE_PROJECT_CONFIG=1`. Simpler, and it also keeps the project's
  `AGENTS.md` from the model, which the driver puts back itself (the next section).

**Chosen: the policy plus the inline listing, and the project's configuration stays on.**
A 2.x session that names a plugin is an ordinary session, so disabling the project's
configuration would also take away the project's permission rules, agents, commands and tool
servers, and put back only its `AGENTS.md` (#778): that is a different session, not this one.
Instead the server's own file carries the deny-then-allow policy and the `plugins` list, and
the same directories are appended to `OPENCODE_CONFIG_CONTENT`, merged into a session's
existing inline object rather than replacing it, so the inline configuration still outranks a
project's removal by id. The cost is stated: such a session loads no project or user plugin,
because the policy denies `*`; an ordinary 1.x session still loads them. The inline object is
the session's documented per-agent environment entry; one that is not a plain JSON object
(comments included) refuses the start, naming the variable and never its value.

**Verdict (the state before muster #781): plugins can be offered on 2.x, and must stay
refused until the driver does more than lift the refusal.** The loader the driver writes
today (a single file, listed under
`plugin`) would be ignored without an error, and the session would start unguarded. Offering
them needs all of:

1. A directory per plugin, listed under `plugins`, holding a 2.x-shaped module. A 1.x plugin
   does not load and has to be rewritten: another export shape, hook name and tool name.
2. A start that waits, with a limit, until `GET /api/plugin` lists every named plugin
   `active`, and refuses otherwise. Nothing else stops a start whose guard did not load.
   Match each by its **source path**, not its id: when a project's plugin takes the id,
   the list shows the project's as `active` under it and the operator's as `failed`.
3. The project kept away from it, one of the two ways above. With the inline listing the
   driver has to own `OPENCODE_CONFIG_CONTENT`, which a session's environment entry can
   supply today.
4. The same limit as on 1.x, stated: a guard is not a boundary against a session that sets
   out to defeat it. It can rewrite its copy, and the sandbox grants it that directory.
5. For a guard meant to stand alone, with no asks (muster #656): it must also deal with
   `execute` and `automation_create`, because a hook on `shell` sees neither a script's
   `fetch` nor a scheduled command.

This driver does 1 to 4 (muster #781) and, for an `auto` session, 5 (muster #798, below).
`writePlugins` writes the directory per
plugin with a 2.x-shaped copy; the start holds on `GET /api/plugin` until every named
plugin's directory is listed `active`, and refuses on a `failed` one, on one whose `setup`
did not end within the budget, and on a caller that gives up; the policy and the inline
merge keep a project from removing or replacing the guard; and the docs state the limits
that remain.

Not measured: macOS; a plugin named as a package; a server with the file watcher on; and
whether a sandbox can hold the copy read-only.

## A guard that stands alone (muster #798)

An `auto` session asks nothing, so everything that runs has to pass the guard's hook or be
off. Measured on 2.6.6, Linux x64, with a stub model
(`v2probe_plugin_integration_test.go`, `TestV2Plugin_M1_…` to `M6`):

- **With nothing denied** the model is offered `execute`, a script's `fetch` reaches a
  listener with no ask and no hook call of its own, and an automation the script stores
  runs a shell command.
- **A top-level deny removes the tool.** A rule `{action, resource: "*", effect: "deny"}`
  under `permissions` takes the tool out of the offer, and a call answers `No tool named`.
  With only `execute` denied, what a script could call is offered directly instead: six
  `automation_*` tools (`create`, `delete`, `list`, `pause`, `resume`, `update`) and
  `opencode_worktree_create`, among others. All three actions have to be denied.
- **A universal rule replaces, a narrower one adds** (read from its source). A later rule
  whose resource is `*`, `**` or `* *` replaces what came before for its action, and a
  narrower one is added beside it. The action of a rule is matched as a wildcard: measured,
  `*`, `execute *` and `exec?te` all reach `execute`.
- **Agent rules come after the top-level ones**, so an agent definition can allow a denied
  tool again, and a subagent can run as any listed agent.
- **`automations: false`** stops a stored automation. A restarted server runs one that
  is due about a minute after it starts; with automations off in the server's file and
  inline none ran in 150 s. The inline value off beside a file that says on is off too.
- **What is left is all asked about.** With one tool server, the offer is `classify`,
  `edit`, `generate_image`, `generate_video`, `glob`, `grep`, eleven `opencode_*` tools,
  `<server>_<tool>`, `question`, `read`, `shell`, `skill`, `subagent`, `webfetch`,
  `websearch` and `write`, and `execute.before` is called for each. A subagent is offered
  the same without `question`.
- **The plugin list does not say what was registered.** A directory whose entry imports
  the plugin and wraps its `setup` loads as the plugin did (`.js`, `.ts`, `.mjs`, one
  importing the plugin package, one with no hook), keeps its options, and can say whether
  `ctx.tool.hook("execute.before", …)` was called.


## A pre-approved session and the project's instructions (muster #778)

The driver starts a pre-approved 2.x session with `OPENCODE_DISABLE_PROJECT_CONFIG=1`
and `OPENCODE_CONFIG_PROJECT_DISABLE=1`. Both, because 2.6.6 reads the second name first
and falls back to the first only when the second is not set at all. Measured on 2.6.6,
Linux x64, through the driver (muster #886): with only the first name set by the driver, a
create whose environment held `OPENCODE_CONFIG_PROJECT_DISABLE` empty or `0` loaded the
project's plugin into the pre-approved session; with both set, it does not
(`TestV2Wire_NoPluginPackageInAPreApprovedSession`).
Measured on 2.6.6, Linux x64, with `OPENCODE_DISABLE_CLAUDE_CODE=1` (which the driver
sets on every session), markers looked for in the request the stub provider received:

| What the project holds | Ordinary session | With the project configuration disabled |
|---|---|---|
| `AGENTS.md` in the working directory and in each folder up to the git root | given, nearest first | **not given** |
| `AGENTS.md` above the git root | not given | not given |
| outside git: `AGENTS.md` above the working directory | not given | not given |
| `AGENTS.md` in a subfolder, after the `read` tool reads a file there | attached | attached |
| `CLAUDE.md`, `CONTEXT.md`, `.opencode/AGENTS.md`, `AGENTS.local.md` | not given | not given |
| the `instructions` list of the project's `opencode.json` | given | not given |
| the `instructions` list of the server's own configuration | given | given |
| an `AGENTS.md` that links outside the project | followed | not given |

So a pre-approved 2.x session reads the project's `AGENTS.md` (working directory up to
the git root), no other file of the project's configuration, and a subfolder's
`AGENTS.md` on a read; a pre-approved 1.x session reads what an ordinary one does,
because `--pure` leaves the project's configuration on.

**The driver copies those files into the session's own directory and names the copies in
the server's configuration** (`projectinstructions.go`), which still reaches the model
with the project's configuration disabled, ahead of the operator's files. The plugins, agents and `opencode.json` stay out, which follows
the parity ruling on #654: a session that asks nothing is not held to less of its
project's instructions than one that asks. Because the driver reads as the service user,
outside any sandbox, it refuses a link that leaves the project and gives a confined
session nothing its sandbox does not open. A file it cannot give is logged and left out;
it does not refuse the create. The text is a snapshot, taken again at each relaunch.

The other way, keeping the project's configuration on and denying its plugins by
policy (above), was not taken: it would still load the project's agents and
`opencode.json`.

Tests: the table is `TestV2Probe_WhatOfAProjectsInstructionsReachesTheModel` (the link
row is in `TestV2Wire_APreApprovedSessionReadsTheProjectsInstructionsAndNothingElse`; an
ordinary session following such a link was seen once, by hand). The driver is covered by
the rest of `projectinstructions_integration_test.go` (gated; 1.19.6 and 2.6.6, create and
relaunch, with an ordinary session as the control) and `projectinstructions_test.go`.
Not measured: macOS; whether the runtime's own attaching of a subfolder's file follows a
link.

## The freeze is not fixed by 2.x

With servers started together, 2.6.6 freezes as 1.19.6 does (20 of 20 each), and the
variable 1.19.6 takes (#682, `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER`) has **no effect**
on 2.6.6. 2.x takes `OPENCODE_DISABLE_FILEWATCHER` (so does `OPENCODE_FILEWATCHER_DISABLE`,
tried by hand: 6 of 6 answered). Any launch of 2.x must set that one; the `launch` part that
builds the environment owns it. A launch that set only the 1.x name would pass every unit
test and freeze in service.

## Reproducing

```sh
export FLEET_OPENCODE_INTEGRATION=1
export FLEET_OPENCODE_V2_BIN=/path/to/opencode-2.6.6
export FLEET_OPENCODE_V1_BIN=/path/to/opencode-1.19.6
go test ./internal/drivers/opencode -run 'TestV2Probe_(Binary|Fixtures|Permission|Tool)' -v
go test ./internal/drivers/opencode -run 'TestV2Plugin_' -v          # plugins (muster #754), about 5 min
FLEET_OPENCODE_V2_RECORD=1 go test … -run TestV2Probe_Fixtures    # rewrite testdata/v2
FLEET_OPENCODE_V2_BENCH=20 go test … -run 'TestV2Probe_(Speed|StartedTogether)' -v -timeout 2h
```

The tests skip without the gate and a binary. They are Unix-only (`//go:build unix`; the
sandbox one is Linux-only).

On macOS the whole driver suite runs on a hosted runner, started by hand (muster #753):
`gh workflow run opencode-macos.yml --ref <branch>`. It sets the first three variables
above, puts 1.19.6 on `PATH`, and sets none that spends money.

## Consequences

- The probe adds no code to the service and no dependency. No CI that runs on a push
  runs it; only the hand-started macOS workflow above does (muster #753).
- The `launch` part starts from this table: the flags, the readiness route, the file
  watcher variable, the credential route, and the rule that a create sends **no** rule list
  (the marker proof stands in for the load-order window the create body once carried).
- Building 2.x support is not scheduled by this page; speed does not decide it (the owner
  on #666). What would stop it: unsafe permission rules (a rule list on the create body did
  let a subagent run under its parent's rules — the stop condition the ruling on #697 fixes
  by sending none) or lost session data (not seen on the session tried).
