# HTTP API — specification

Concrete wire protocol for the model in
[`session-abstraction.md`](session-abstraction.md). Where the two disagree, the
abstraction wins and this document is the bug.

**Status:** implemented and running, across two machines. The surface is not
frozen — it has changed several times under contact with a real driver, and it
will change again — but it is no longer aspirational: every endpoint below is
served, and the federated ones have been exercised peer to peer.

---

## 1. Conventions

- JSON in, JSON out. `Content-Type: application/json`.
- Timestamps are RFC 3339 with offset, in the **stamping machine's** clock
  (§11). Every response carries `Fleet-Clock: <rfc3339>` so callers can compute
  skew.
- Sessions are addressed positionally — `/machines/{machine}/sessions/{id}` —
  rather than by a composite identifier in one path segment. There is no
  fleet-wide id to encode (§7.1), and the hierarchy makes the machine scope
  visible at every call site. The segment is a session **address**, not only the
  service id: the service resolves it by the id first, then the session's current
  name, then a name the open session used to hold (§3's `rename` entry).
- A call that resolves a local session driver carries `Fleet-Runtime:
  <runtime-id>`, and `Fleet-Runtime-Resolution: default` when a configured
  default runtime was the tiebreak (session-abstraction.md §7.1a). See §3.3's
  `rename` entry for the full rule.
- A `runtime` query parameter on a session-addressed call to a **peer** is
  forwarded to it unchanged, so the peer's own resolution can use it (§3.3's
  `rename` entry); a call that gave none is forwarded exactly as before.

## 2. Error model

```json
{
  "error": {
    "kind": "not_found",
    "message": "no session with that id",
    "machine": "<machine-id>",
    "retryable": false
  }
}
```

A refusal may carry more fields beside these. `reason` narrows `kind` (below),
and `sessions` lists the sessions that stand in the way of a remove of an account
(`reason: "account-in-use"`, muster #796): each a `SessionRef`.

| `kind` | HTTP | Meaning |
|---|---|---|
| `invalid` | 400 | Malformed request; or a request the runtime itself refused (a 4xx of its own, with its words in `message`). Never a failure that is not a refusal: see `unreachable` |
| `unauthorized` | 401 / 403 | Caller not permitted for this verb on this machine; or a principal pinned to this machine that named another (`reason: "local-only"`, §5) — no grant would help |
| `not_found` | 404 | The machine answered, and there is no such session |
| `conflict` | 409 | Idempotency key reused with a different body; a replayed key whose session has since ended (`reason: "replay-of-ended-session"`, §3.3); a create on the terminal runtime that could not read the session names and found a session of the name it resolved already running; or a destructive request whose `startedAt` disagrees with the live session (§5.4); or one of the five verbs that may not act through a name the session used to hold — `close`, `discard`, `keys`, `rename`, `interrupt` — addressed through an old name (`reason: "stale-name"`, §3); or an old name that fits several live sessions (`reason: "ambiguous-name"`, `candidates` in the body, §3) — the request is well formed, the caller's belief is stale. |
| `unsupported` | 501 | Driver lacks the capability (§4.3 of the model) — for a portable agent definition, `reason: "agent-spec-unsupported"`, and no reason when the definition names a plugin (§2.1 of the model); or a runtime this machine's operator enabled has no working driver and no retry under way (`reason: "runtime-unavailable"`, §3.1); or, on macOS, a create that would start the terminal runtime's session server from a context other than `Background` (`reason: "unsafe_server_context"`, `retryable: false`, §3.1); or a create whose `posture` the resolved runtime cannot enforce (`reason: "posture-unenforceable"`, `retryable: false`, §3.2); or a create on a machine whose operator REQUIRES a sandbox the resolved runtime cannot enforce (`reason: "sandbox-required"`, `retryable: false`, §3.2); or the record route on a machine whose operator refused it (`reason: "record-off"`, §3.2) — no grant would help; or a create whose runtime could not be started because its executable (or the sandbox launcher, or the directory it starts in) is missing or may not be run on this machine (`retryable: false`, §3.3) — nothing in the request was wrong, and it stays so until the machine is put right |
| `unreachable` | 504 | **The machine did not answer.** Nothing is known. Also a call that would change one of this machine's own sessions, made while it is still reconciling what it found at start (`reason: "reconciling"`, `retryable: true`, with `Retry-After`; reads are answered); a runtime that is enabled and still being retried (`reason: "runtime-unavailable"`, `retryable: true`, §3.1); and a call that ran out of time — the request's deadline, a step's own budget (the message names it, §3.3), a wait for an operator's tool server (§3.3), or a caller that hung up — with `retryable: true`, **never `invalid`**: running out of time refuses nothing the caller asked for. Also a create whose start call on the terminal runtime got no answer, so its session may or may not exist (`reason: "create-outcome-unknown"`, `retryable: true`, §3.3). Likewise a runtime that **failed** on this machine without refusing anything: one that exited before it answered on every start attempt, that answered a request with a 5xx, or that could not be started at all for want of a process, memory, descriptor, port or sandbox prefix — `retryable: true`, never `invalid` (the machine could not do it now; a client that treats a 400 as final stops asking). The message names the status, the attempts or the step that failed, and never the runtime's own text, its path, a directory or an address |

**A request no route takes is refused in the same envelope (muster #744).** A
path the service has no route for is `404 not_found` with
`reason: "no-such-route"`. A path it serves, asked with a method it does not
serve, is `405 invalid` with `reason: "method-not-allowed"` and an `Allow` header
naming the methods it does; this is the other refusal, besides `not-loopback`
(§3.4), whose status departs from its kind's. Both messages name
`GET /v1/openapi.json`. Neither is about a session or a machine: nothing was read
or changed. No handler runs for either, so they are answered **with or without a
credential**, and they are neither audited nor timed. A redirect to a cleaned
path is unchanged.

A service relaying to a peer **must** read either reason as "that peer's build
has no such route", exactly as it reads the bare `404` or `405`, with no
envelope, of a build that predates these reasons. It **must not** read any other
enveloped `404` that way.

**An answer the service cannot encode is an `unreachable`, never a success with
no body** (muster #774): the service logs the encoder's error and answers 504
with `retryable: false`. The call may already have been carried out, so read the
session before repeating one that changes it; a create repeated under the same
`Idempotency-Key` answers for the same session.

**`not_found` and `unreachable` must never be conflated.** One means the fleet
knows the session does not exist; the other means the fleet knows nothing at
all. This is §5.7 expressed at the wire, and it is the single most important
line in this document: a client that treats 504 as 404 will confidently report
work as gone while it is running fine on an unreachable host.

**`reason` further classifies some bodies beyond what `kind` alone
distinguishes**, so a caller can branch without parsing `message`. Absent
unless a case documents one. Among them:

- `idempotency-key-reused` on a `conflict` — a create whose `Idempotency-Key`
  was first used with another body (§3.3, muster #758).
- `outcome-unknown` on an `unreachable` (muster #828, terminal runtime) — a
  `close`, `rename`, `interrupt`, `discard` or other change was asked of the
  multiplexer and got no answer by the deadline: a stopped or wedged session
  server. **It may have happened, and may still happen** once the server answers
  again, so read the session before repeating it. It never means the change was
  refused, and never that there is no such session. `retryable: true`. A send,
  `respond` or `keys` answers `200` with the `unknown` receipt instead, a create
  its own `create-outcome-unknown`, and a model or effort switch the `unknown`
  receipt with what was typed. A send whose text got as far as the multiplexer
  is remembered, so `resumeIfStranded` submits it if it turns up in the
  composer. A change the multiplexer refused keeps its usual answer, except a
  `no server running` refusal from a server not shown to be gone, which is one
  of these (muster #960). A read is not covered by this reason.
- `replay-of-ended-session` on a `conflict` — `create`'s own (§3.3). It also
  carries `session` (the ended session's own ref) and `closedAt` (when this
  machine observed the absence, an upper bound on the true end — the same rule
  `GET .../sessions/closed`'s own `closedAt` follows for a `ClosedByAbsent`
  tombstone, §3.2).
- `reconciling` on an `unreachable` (muster #508) — a call that would change one
  of this machine's own sessions, made while the service is still reconciling
  what it found at start. `retryable: true`, with a `Retry-After` header. Reads
  are answered throughout; a call relayed to a peer is not held. Nothing in the
  request was wrong — ask again. See session-abstraction.md §12, *Serving while
  reconciling*.
- `session-not-ready` on a `conflict` (muster #537) — an input to a session
  created a moment ago, whose delivery lane is still waiting for the agent
  process to come up after the service held the send for a bounded time (about
  three seconds, less the caller's own deadline). `retryable: true`, with a
  `Retry-After` header. Nothing was typed or enqueued on any path, so sending
  again cannot deliver twice. The request was well formed — never `invalid`.
- `relaunching` on a `conflict` (muster #714) — a call that would change a
  session while a paced relaunch is closing and resuming that session
  (§3.5). `retryable: true`. Reads are answered. Nothing
  was done; ask again once the session's row has ended.
- `runtime-unavailable` on an `unreachable` or an `unsupported` (muster #297)
  — a call named, or was routed to, a runtime the operator enabled and that has
  no working driver at this moment. See §3.1 for which kind carries it and why.
- `runtime-silent` on an `unreachable` (muster #673) — the request reached this
  machine, which is up and answered for its other sessions, but the **session's
  own runtime** behind it gave no answer: it accepted the connection and went
  silent past the deadline, or the request could not be delivered to it at all.
  The distinction is the point: a bare `unreachable` reads as "the machine did
  not answer", and a viewer then shows the whole host as down when only one
  session's runtime is stuck. `retryable: true`. Absent when the caller itself
  hung up (that says nothing about the runtime), on a send a close of the session
  stopped before anything was written (muster #987), and on the answers the service
  gives because it is stopping. On an answer relayed from a peer the reason is the peer's, passed on unchanged, and speaks
  of the peer's runtime; a peer that does not answer at all has no reason. See
  §3.3.
- `unsafe_server_context` on an `unsupported` (muster #336) — a `create` that
  would start the terminal runtime's session server from a macOS context other
  than `Background`. `retryable: false`; see §3.1.
- `posture-unenforceable` on an `unsupported` (muster #344) — a `create` whose
  `posture` the runtime it resolved cannot enforce; `message` names what is
  missing. `retryable: false`; see §3.2.
- `sandbox-required` on an `unsupported` or an `invalid` (muster #438) — a `create` on
  a machine whose operator requires a sandbox (`createPolicy`, docs/install.md): the
  `unsupported` is a runtime that cannot enforce the required profile, the `invalid` a
  create whose own `sandbox` (or confining `posture`) grants more than the profile does.
  `retryable: false`; `message` names the grant and what would be accepted. See §3.2.
- `account-in-use` on a `conflict` and `new-default-required` on an `invalid` (muster #796) —
  a remove of an account: sessions are bound to it (`sessions` in the error lists them), or it is
  the default and the call did not say what takes its place. See *The accounts of a runtime*.
- `account-unknown` on an `invalid`, and `default-account-gone` and `account-bound` on a
  `conflict` (muster #795) — a `create` naming an account the machine does not hold, naming none
  while the chosen default is no longer held, or resuming a conversation on another account than
  its own. All `retryable: false`, and nothing is started. See §3.3.
- `no-free-seat` and `sign-in-required` on a `conflict` (muster #911) — a `create`
  on a runtime where each open session needs a sign-in of its own (a seat): the
  first (`retryable: true`) when every seat of the account is in use, with how
  many there are, the second (`retryable: false`) when the account has no working
  sign-in. The account is the one the create names, or the default one; another
  one is never used instead (muster #921).
- `not-revivable` on a `conflict` (muster #427) — a `revive` of a session that is
  not one a revive can bring back: it is running, or it is `unknown` for a cause
  the environment has nothing to do with, or the runtime no longer holds it.
  `retryable: false`; `message` says which. See §3.3, `revive`.
- `machine-list-*` on `invalid`, `unsupported`, `not_found` and `conflict`
  (muster #352) — the machine-list routes' own refusals, one reason per failed
  check (§3.1, *The machine list*). The kind says whose fault it is; the reason
  says which check, so a caller does not parse `message` to learn whether to
  re-sign the list, ask an operator, or try again.

**An id that is a live session's conversation id (muster #268).** `{id}` is
always this service's session `id`; a session's *conversation* id (the runtime's
own, `conversation.id` on a session read) is not an address and is never
accepted as one — it is not a stable handle, because a runtime can start a new
conversation inside the same process and two live sessions can hold one
conversation after a resume. But a session knows its own conversation id and not
its session id, so a reply-to address written by one session tends to carry the
wrong kind, and a bare "no session with this id" reads as "the session is gone".
So when `{id}` matches no session id, is UUID-shaped, and equals the
`conversation.id` of one or more **live** sessions on that machine, the refusal
says so and names the id to use. It applies to every route keyed by a session id.

- A **send** (`/input`, `/respond`) is still `200 { "outcome": "refused" }`
  with nothing written. `reason` is prose (do not parse it) saying the value is
  a conversation id and naming the session id(s); the same ids arrive in
  `sessionIds` (sorted, every candidate when several sessions hold the
  conversation). Retry with one of them.
- A **read** (the single-session GET, `/turns`, `/keys`, close, interrupt, rename) is still
  `404 not_found`, with `reason: "conversation-id"` and `sessionIds`.
- An id that matches neither a session id nor a live session's conversation —
  including a UUID that is nobody's — keeps today's answer: reason
  `"no session with this id"` on a send, plain `not_found` on a read, and
  neither `sessionIds` nor the `conversation-id` reason. A client may rely on
  that: the session-gone-or-never-existed answer is the only one without them.

## 3. Endpoints

### 3.1 Service and topology

```
GET /v1/health
→ 200 { "epoch": "...", "cursor": 12904, "startedAt": "...",
        "build": { "known": true, "revision": "...", "modified": false,
                   "time": "...", "go": "go1.26.5",
                   "version": "v0.1.0-2-g3ce7e27" },  ← null when unstamped
        "maxInputBytes": 32768,
        "labels": { "maxKeys": 16, "maxKeyBytes": 128, "maxValueBytes": 128 },
        "supportsConversationId": true,
        "supportsIsolateEnvironment": true,
        "supportsIsolateConfiguration": true,
        "supportsSandbox": true,
        "supportsLaunchSettings": true,
        "supportsStatusLinePlanLimits": true,
        "supportsNextTurn": true,
        "supportsAccount": true,
        "launchSettingsOutsideBypass": ["crossSessionInbound"],
        "drivers": [ { "machine": "...", "runtime": "...",
                       "status": "available",
                       "capabilities": { ... } },
                     { "machine": "...", "runtime": "...",   ← enabled, no working driver
                       "status": "unavailable",
                       "cause": "probe-timeout",
                       "reason": "the ... runtime is enabled, but ...",
                       "capabilities": { "deadlineMs": 30000,
                                         "source": "assumed" } } ],
        "listSnapshot": { "served": 0, "built": 0, "bypassed": 0 },   ← §3.2, counted since start
        "needsRecreation": { "<runtime>": { "leftAtStart": 3,   ← only when a runtime's last start left sessions
                                            "stillWaiting": 2 } },  waiting for their callers' environment (#510)
        "stateBehind": { "labels": {                  ← only while a state document could not be saved (#776)
                           "since": "..." } },
        "modules": { "enabled": ["relay-a", "relay-b"],   ← only when a delivery module is configured (#414)
                     "loaded": ["relay-a"],
                     "skipped": [ { "name": "relay-b",
                                    "reason": "no executable installed" } ] } }

GET /v1/machines[?verify=1]
// A principal pinned to this machine (§5, #395) is answered with the self item
// and its one source only, and no peer is probed — `verify` included.
→ 200 { "items": [ { "machine": "...", "self": true, "status": "ok",
                     "observedAt": "...",
                     "build": { "known": true, "revision": "...",
                                "modified": false, "time": "...",
                                "go": "go1.26.5",
                                "observedAt": "..." },   ← when this build was learned (#592)
                     "maxInputBytes": 32768,
                     "maxInputBytesObservedAt": "...",   ← when this limit was learned (#592)
                     "address": "http://...",   ← a peer configured with several only
                     "peer": { "listsMeBack": true,
                               "grantsToMe": ["read", "send"],
                               "source": "observed",
                               "observedAt": "...",
                               "auth": "key" } } ],   ← "key" | "token"; absent on self (#350)
        "sources": [...], "complete": true }

GET /v1/runtimes
→ 200 { "items": [ { "machine": "...", "runtime": "...",
                     "engine": "claude-code",   ← the agent program this runtime runs (#1025);
                                                  absent when nobody said
                     "status": "available",
                     "capabilities": { "observesState": true,
                                       "deliversRawKeys": true,
                                       "confirmsDelivery": true,
                                       "deliversNextTurn": true,    ← a send may wait for the session's next
                                                                       turn (§3.3, #749); absent = it cannot
                                       "supportsResume": false,
                                       "isolatesEnvironment": false,
                                       "isolatesConfiguration": true,
                                       "sandbox": { "mechanism": "macos-sandbox-exec",   ← or "linux-landlock-seccomp" (#439)
                                                    "denies": ["files", "unixSockets", "systemServices"],
                                                    "network": ["open", "closed"],
                                                    "packageCache": ["shared", "private"],
                                                    "packageManagers": ["cargo", "go", "npm"] },  ← absent where cannot (#432)
                                       "sandboxUnavailable": "…",   ← why it is absent, where it could in principle be offered (#345)
                                       "supportsPin": { "model": true,
                                                        "effort": false,
                                                        "agent": true },
                                       "validatesModel": true,
                                       "remoteControl": { "toggle": true,
                                                          "off": true },
                                       "switch": { "model":  { "values": ["opus", "sonnet"] },
                                                   "effort": { "values": ["low", "high"] } },
                                                        ← absent where the runtime cannot switch either; a field
                                                          inside is absent for the one it cannot (#526)
                                       "readsTurns": true,          ← these seven are absent when the runtime
                                       "readsRecord": true,            did not declare them: NOT DECLARED,
                                       "recordFormat": 1,              never "cannot" (#379, #441, #444);
                                       "supportsAgentSpec": true,      ← absent = NOT DECLARED too (#509)
                                       "agentSpecParts": { "commands": true,    ← which parts of a definition are
                                                           "mcpServers": true,     translated; absent = none may be
                                                           "plugins": true },      used (#631)
                                       "reportsConversation": true,    recordFormat is present exactly when
                                                                       readsRecord is true
                                       "revives": true,             ← POST …/revive can bring back a session a
                                                                       restart left `unknown` (#427); absent =
                                                                       not declared
                                       "respond": { "kinds": ["tool-permission"],
                                                    "unclassified": true },
                                       "permissionModeChange": { "live": false },
                                       "source": "observed",
                                       "observedAt": "..." },
                     "posture": { "unattended": true, "files": true,   ← what `posture` can ask of it (#344);
                                  "network": ["open", "closed"],        absent on a peer not yet reached
                                  "isolatedEnvironment": true,
                                  "packageCache": ["shared", "private"],   ← the modes and managers a posture's
                                  "packageManagers": ["cargo", "go", "npm"] },  package-cache seed may use (#432)
                     "models": { "source": "runtime",           ← "runtime" | "declared" | "none" (#400)
                                 "readAt": "...",                ← only when "runtime"
                                 "stored": true,                 ← only when an earlier run read it (#496)
                                 "ids": ["deepseek/deepseek-flash"],
                                 "default": null },
                     "grants": [ { "provider": "openai",        ← a provider sign-in this machine holds (#451);
                                   "state": "ok",                 absent when none; this machine's own rows only
                                   "accessExpiresAt": "...",
                                   "refreshedAt": "...",
                                   "quota": { "state": "limited", ... } } ],   ← only while the provider refuses the sign-in (#458)
                     "credentials": [ { "provider": "openai",      ← which provider credentials this machine can give a
                                        "kind": "api-key",            session (#497); absent when the runtime cannot say,
                                        "source": "operator-env",     this machine's own rows only
                                        "state": "usable",
                                        "planLimits": { "available": false,   ← how much of the plan is used (#532);
                                                        "reason": "..." } } ],         an API key has no plan
                     "sandboxPolicy": [ { "mode": "required",   ← the operator's sandbox rules that reach this
                                          "appliesTo": { "agents": ["…"] },   runtime, in the order tried (#438);
                                          "readPaths": ["/abs"],              absent when none; appliesTo
                                          "writePaths": ["/abs"],             absent for a rule on every create
                                          "network": "closed",                ← `appliesTo.markers` is DEPRECATED (#934),
                                          "enforceable": true } ],            in this list and the next
                     "packageCachePolicy": [ { "seed": "/abs",  ← the operator's default package-cache seeds
                                               "managers": ["go"],   that reach this runtime, in the order
                                               "allowFullCopy": false,   tried (#499); absent when none
                                               "appliesTo": { "agents": ["…"] },
                                               "enforceable": true } ] },
                   { "machine": "...", "runtime": "...",         ← enabled, no working driver
                     "engine": "claude-code",   ← named even while the runtime has no
                                                   driver, from its registration (#1025)
                     "status": "unavailable",
                     "cause": "probe-timeout",
                     "reason": "the ... runtime is enabled, but its version check did not answer in time; retrying in the background (attempt 3 failed)",
                     "capabilities": { "deadlineMs": 30000,
                                       "source": "assumed" },
                     "models": { "source": "none", "ids": [], "default": null } } ],
        "sources": [...], "complete": true }

POST /v1/posture/dry-run                                        ← needs only `read` (#344)
{ "posture": { "attendance": "unattended", "files": {"writePaths": ["/abs"]}, "network": "closed" } }
→ 200 { "runtimes": [ { "machine": "...", "runtime": "...", "enforceable": true, "known": true,
                        "mapping": { "permissionMode": "bypass",
                                     "sandbox": {"writePaths": ["/abs"], "network": "closed"},
                                     "isolateEnvironment": false,
                                     "isolateConfiguration": false } },
                      { "machine": "...", "runtime": "...", "enforceable": false, "known": true,
                        "reason": "create: posture cannot be enforced by this runtime: ..." } ] }

POST /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check      ← needs only `read` (#1040)
{ "agentSpec": { "name": "reviewer", "mcpServers": ["docs", "search"] } }
→ 200 { "machine": "...", "runtime": "...", "checkedAt": "...",
        "servers": [ { "name": "docs",
                       "available": { "state": "yes" },
                       "reachable": { "state": "yes", "evidence": "program-found", "checkedAt": "..." } },
                     { "name": "search",
                       "available": { "state": "yes" },
                       "reachable": { "state": "no", "reason": "cannot-connect", "checkedAt": "..." } } ] }

GET /v1/whoami[?machine=<id>][&peer=<id>]
→ 200 { "principal": "...", "machine": "...", "grants": ["read", "send"],
        "source": "observed", "scope": "fleet", "listsYou": null,
        "session": { "machine": "...", "id": "..." } }
```

`session` is present only when the presented credential is a session's own
(muster #637, ADR 637): it names the session that credential belongs to, on this
machine. It carries no `name` — the credential is minted before a name belongs
to the session — and is omitted for every other caller.

`scope` is `"local"` for a principal pinned to this machine (§5, muster #395)
and `"fleet"` for every other, including a machine in single-token mode. It is
present when the report is about the machine that answered and omitted when it
names a peer, where this service cannot know. A pinned principal that names a
peer is refused (`401`, `reason: "local-only"`), not given the `assumed` answer.

**`/v1/whoami` reports the presented credential's own grants, and nothing
about any other principal** (muster #106, session-abstraction.md §7.7).
Unlike every other read route, it does not require the `read` grant — see §5
— because a principal holding no grants at all is exactly the caller who
needs it most. `machine` defaults to this service's own id; naming a peer
always answers `source: "assumed"`, `grants: []`, the same conservative-floor
meaning `/v1/runtimes` already gives an unreached peer's capabilities —
reused rather than reinvented, because it is the identical "nobody has told
me anything" fact. This service has no mechanism to learn what a peer has
granted a credential (unlike a peer's driver capabilities, which are probed
and cached), so a peer's real answer must be read from that machine directly.

**`peer=<id>` is how a service asks a machine whether it is listed there**
(muster #154). When the report is about this machine and the credential
holds `read`, `listsYou` is `true` or `false` — whether `<id>` is in this
machine's own peer roster. Otherwise it is `null`: nothing asked, a report
about another machine, or a credential without `read`, because the roster is
this machine's configuration and `read` is what guards it. The key is
**always present** on a build that has it, so an absent key means only "this
build predates the field". The id is the caller's assertion; that is
acceptable because the answer is a report and grants nothing.

Clients **must** consult `/v1/runtimes` before relying on a capability, and
degrade rather than assume. A driver never emulates (§5.6).

**A peer is listed as one row per runtime it runs** (muster #459). A machine
that runs more than one runtime shows up here as several items with the same
`machine` and different `runtime`, in runtime-id order, each with its own
`capabilities`, `posture` and `models`; one that runs a single runtime shows one
row, as before. The rows of a peer come from the one read of that peer's own
`/v1/runtimes` that this machine caches, so they are observed together and go
stale together: past the cache's age every row of that peer reads
`source: "assumed"` with no `posture` and `models` of `none`, and its one entry
in `sources` is `degraded`. A runtime the peer lists as `unavailable` (#297) is
not a row of that peer here, and a peer that has not answered has no row at
all, only its `degraded` source — a client never sees a runtime nobody named.
What is true of the machine rather than of a runtime — whether it answers, which
build it runs, what this machine may do there — is reported once, in
`/v1/machines`.

**`engine` is the agent program the runtime runs** (muster #1025): the
`runtime` id names the driver, and `engine` names the agent program behind it,
so a client groups runtimes by engine instead of comparing runtime names. Two
runtimes may name the same engine — the terminal and the pipe Claude Code
runtimes both run `claude-code`. It is set on every row this machine emits for a
runtime whose driver can say, an enabled runtime with no working driver included;
a driver that cannot say, and a peer's row that carried none, leave it absent,
which reads as "nobody said", never as "no engine". A peer's row is passed on
exactly as that peer sent it.

**`models` is which models a create on that runtime may name** (muster #400), so a
client can offer a picker instead of a free-text box.

```
RuntimeModels {
  source   : "runtime" | "declared" | "none"
  readAt?  : Timestamp           // only for "runtime": when the runtime last answered with this list
  stored?  : true                // only for "runtime", and only when an earlier run of the service read it (#496)
  ids      : string[]            // the runtime's own spelling; [] (never null) when source is "none"
  labels?  : map<string, string> // display name per id (#536, #997); an id with no entry is its own name
  makers?  : map<string, string> // who made the model, per id (#997); no entry: not known
  default  : string | null       // what the runtime uses when a create names no model, if known
  efforts? : { string: string[] } // model id -> the reasoning-effort values it takes (#657); see below
  input?   : { string: string[] } // model id -> the input modalities it takes (#665); see below
  context? : { string: int }      // model id -> the largest input it takes, in tokens (#665); see below
}
```

**`efforts` is the reasoning-effort values each listed model accepts** (muster
#657), so a client can offer a level per model rather than a free-text box — the
create stays the authority, as it does for `ids`. A key **present with an empty
list** means the runtime listed that model and named no effort for it, so it
takes none; a key **absent** means the read did not carry effort names for that
model, which a client must treat as **"not known"**, never as "takes none". The
field is omitted entirely when the source is not `runtime`, or when the read
carried no effort names at all, so a client that does not know the field reads
the same row it always did. An Agent Client Protocol runtime (muster #936) reads
them too: its agent lists a model's levels only while that model is chosen, so
the scratch session chooses each in turn (the first 256, inside the start's
bound), and a model it did not reach has no key. On 2.x the read does carry them (muster #710): a
model's declared variants from `GET /api/config`'s configuration document, and
the full accepted set from `GET /api/model`, which on a driver-started 2.6.6
server answers from the model list built into the binary right after readiness
and only picks up the configured provider's models a moment later (within ~10 ms
of readiness on an idle host, up to ~450 ms under load), so the driver re-reads
until the routes name the configured provider — before any session exists, not
once a turn has loaded the provider. A provider the configuration's own
`policies` deny is never listed, so the re-read does not wait for it (and the
wait is paid at most once per server). A variant whose `settings` is present and
empty applies nothing, so the driver leaves it out of the values the model is
said to take (see `docs/adr/575-opencode-2x-wire.md`).

**`input` is the input modalities each listed model takes** (muster #665), in the
runtime's own spelling, in a fixed order the driver imposes (the runtime reports
them as an unordered object of booleans), so a client can tell a model that takes
images from one that does not before binding a task to it. A key **present** means
the runtime named this model's modalities, so a modality missing from the list is a
modality the model does not take; a key **absent** means the read carried no
modality names for that model, which a client must treat as **"not known"**,
never as "takes no image". The field is omitted entirely when the source is not
`runtime`, or when the read carried no modality names at all (a 2.x read, which
carries no per-model metadata; see `docs/adr/575-opencode-2x-wire.md`). Whether
the driver reads this at all — as opposed to the runtime naming none — is
`reportsModelFacts` in §4.3.

**`context` is the largest input each listed model takes, in tokens** (muster
#665) — its own input budget where the runtime reports one, else its whole
window — so a client can tell a model that takes a long context from one that does
not. A key **present** means the runtime named a positive size for this model; a
key **absent** means the read carried none, which a client must treat as **"not
known"**, never as **"unbounded"** or **"zero"**. The field is omitted entirely when
the source is not `runtime`, or when the read carried no sizes at all (a 2.x read;
see `docs/adr/575-opencode-2x-wire.md`). As with `input`, whether the driver reads
it at all is `reportsModelFacts` in §4.3.

- `runtime` — the runtime itself listed these when it was last asked. The ids are
  exactly the ones a create on this machine would accept at the time of that
  read, so a client may offer them as the choices. The create stays the
  authority: the list can lag a change of credentials or of the runtime's own
  catalogue, and it is empty of any model the machine's operator does not
  permit.
- `declared` — the runtime has no catalogue to ask, so the operator's
  configuration, or the aliases the runtime documents, name these. For Claude
  Code that is every alias its CLI documents, the 1M-context variants and the
  plan alias included, and each carries a display name in `labels`. A declared
  list replaces them; an id of it that is one of those aliases keeps its name. A value outside the list may still work, and **a client must still
  accept one**.
- `stored` — present, and `true`, on a `runtime` list that **an earlier run of the
  service read and this one has not yet replaced** (#496). The service keeps each
  catalogue it reads and serves it again after a restart, so an update does not put
  the row back to `none` until somebody creates a session. It is a marker on the
  list, never a source of its own: a client that does not know it reads the same
  `runtime` list it always did, which is the point — a new `source` value would read
  as `none` to every client that predates it. `readAt` is the original read's, not
  the restart's, so the age a client shows is true. The ids are filtered by the
  provider policy **in force now**, so a policy narrowed across the restart narrows
  the stored list. The service reads the catalogue again once it is up, and that
  read — or a create's — replaces the stored list and takes the marker off. A
  start-up read that lists no models does not replace a list that had some; the
  create is the authority, and refuses a model the runtime no longer has. A stored
  file that cannot be used is read as `none`, never as an error.
- **An opencode list is at most a day old** (#999). The service refreshes it at
  start-up, then every 12 hours, and an hour after a refresh that failed. A refresh
  is one short-lived server of the service's own, on an empty directory, with no
  prompt and no spend, read only once the runtime has shown it fetched its model
  catalogue. No session is asked, restarted or stopped. A refresh that fails keeps
  the list; `muster doctor` warns when the list is more than two days old. A
  create's read that lists a provider of a refreshed list and leaves out one of its
  models is older than that list, and does not replace it. A session already
  running keeps the models it started with where the runtime does (1.x).
- **A Codex list and an Agent Client Protocol list are at most a day old too**
  (#1003). Each is read again when it is half a day old, in
  the background and the way the read after a start is made: no prompt, no turn, no
  session asked or disturbed, and a create is not refused because of it (the Codex
  read gives up its signed-in home to one; the other runs beside it). A read that
  fails keeps the list, is logged once and is made again after an hour, so a list is
  older than a day only when the reads keep failing. A create's read (Codex), or the
  read a create or a resume asks for once the list is over an hour old (Agent Client Protocol), may replace it sooner. Where
  an Agent Client Protocol runtime has read nothing since the start of the service,
  it serves the stored list and tries at least every 10 minutes. Where every Codex
  signed-in home is taken, the read waits for a free one. `readAt` says how old any
  list is.
- `none` — this runtime cannot say, or has not yet (nothing has been read, and
  nothing is stored from an earlier run). `ids` is `[]`. A client keeps free text.
- **The set of `source` values is open on read:** a client must treat one it
  does not know as `none`. A row from a build that predates the field has no
  `models` at all, and that reads as `none`, never as "no model works".
- No request is made to build the list: it is answered from what the service
  already holds, as the rest of the row is. For a peer it comes from the same
  cached row as its `capabilities`, so it is `none` while that cache is unreached
  or stale. A peer's `readAt` is on **that peer's** clock and is passed through
  unchanged.
- `readAt` is omitted, not null, where nothing was read. `default` is always
  present and is null when it is not known with certainty.
- `labels` (muster #536, #997) is an optional display name per id, so a client shows a
  readable name instead of the raw id (`opus[1m]` → "Opus (1M context)"). An id with no entry is its own name; a client that does not know
  the key reads the same `ids` it always did. The id, never the label, is what a
  create or a switch names. The name is the runtime's own, as it gives it: the
  opencode runtime's is the one in its provider catalogue, Codex's the
  `displayName` of its model list, an Agent Client Protocol runtime's the name its
  agent sends with the model (which may open with the provider's name), and Claude
  Code's the alias name above.
- `makers` (muster #997) says who made each model, so a client can group a long
  list. It is a short token in the runtime's own spelling, not a display name: for
  the opencode runtime the provider, except for an id of the shape
  `provider/maker/model` (a reseller, such as `openrouter/anthropic/…`), where it is
  the middle part without a leading `~` (a longer id is a provider's own path, so
  its maker stays the provider); for an Agent Client Protocol runtime running
  opencode the same rule, and no entry for an id it cannot be read from; `openai`
  for Codex; `anthropic` for Claude Code, declared ids included. A peer's `labels`
  and `makers` are passed through. A name or maker that is empty or over 200 bytes
  is left out, and either key is absent when it would be empty. A list kept by a
  build from before these keys is served without what it did not keep, until it is
  read again.

**`grants` is where a provider sign-in this machine holds for the runtime stands** (muster
#451), so "every turn on this provider fails" has a reason a client can read.

```
RuntimeGrant {
  provider         : string       // the runtime's own id for the provider ("openai")
  state            : "ok" | "signed-out" | "degraded" | "revoked"
  accessExpiresAt? : Timestamp    // when the stored access token stops working; absent when signed out
  refreshedAt?     : Timestamp    // when the sign-in was last renewed, else when it was made
  reason?          : string       // one sentence for a person; present unless state is "ok"
  quota?           : GrantQuota   // present only while the provider keeps refusing requests made with the sign-in (#458)
}

GrantQuota {
  state      : "limited"    // the set is open on read: treat one you do not know as limited
  since      : Timestamp    // when the first session on the sign-in was seen refused, in this episode
  observedAt : Timestamp    // when this service last saw it still so
  sessions?  : integer      // how many sessions on the sign-in are refused right now; absent when the answer is read from a stored mark
  message?   : string       // the provider's own message as the runtime reported it, cut short; never parsed
}
```

- `ok` — signed in and renewing; a session created now gets a working token.
  `degraded` — the last renewal failed for a reason that is not the sign-in's fault (the
  provider unreachable or failing) and is being retried; the token in sessions may still
  be good until `accessExpiresAt`. `revoked` — the provider refused the stored refresh
  token; nothing renews it and a person signs in again. `signed-out` — none is stored.
- The key is **absent**, not `[]`, on a runtime that holds no sign-in, on a machine whose
  provider policy does not allow the provider, and on every peer's row (nobody reported).
  Absent never reads "signed out". **The set of `state` values is open on read:** treat
  one you do not know as not usable.
- It never carries a credential, and it is answered from what the service holds: no
  request is made to a provider to build it.
- **`quota` is a state of the sign-in, not of any one session** (muster #458). Every
  session on a subscription shares one plan and its usage windows, so when the window
  runs out it runs out for all of them at once and they recover together. The runtime
  does not fail such a turn: it keeps retrying a usage-limit answer with a growing delay, so a session
  waits in its own retry loop (`status: "working"`, `lastTurn.retryable`). `quota` is
  that wait, said once for the account: it is present while at least one session on the
  subscription has been refused repeatedly (the runtime's retry attempt is 3 or more), and
  absent the moment none is. The signal is what the runtime states and the cause is **not
  parsed**: an exhausted plan window is the case it exists for, and `message` is the
  provider's own words for which it was. It does not change `state` — a limited plan is
  still a good sign-in — and it is not the session-level `quota` block of a session on a
  refused credential. Those are two neighbouring facts (#622): a session's `quota` says the
  credential it runs on is blocked, while `status: "quota_blocked"` says THIS session's own
  record shows the runtime refused it. Every session on the credential carries `quota`;
  only a refused one reads the status, and `quota.cutOffAt`/`quota.lifted` tell the cases
  apart. Sessions on an API key are not
  counted: their limits are per token and theirs alone.

**`credentials` is which provider credentials this machine can give a session of the
runtime** (muster #497). The service is the one party that starts the runtime and holds
its key files, its sign-in and its provider policy, so it is the one that says; a client
that wants to know whether a runtime can use a provider asks here and never runs the
runtime's own programs, from its own `PATH` and its own home, to find out. A client
stores what people choose and checks the choice against this list when it creates a
session.

```
RuntimeCredential {
  provider : string                                    // the runtime's own id for the provider ("openai")
  kind     : "api-key" | "subscription"                // the way in, as `usage.credential` names it (#458)
  source   : "operator-env" | "grant" | "linked" | "engine-store" // open on read
  state    : "usable" | "signed-out" | "revoked" | "degraded"   // open on read
  reason?  : string                                    // one sentence for a person; present unless state is "usable"
  planLimits? : PlanLimits                             // how much of the plan is used (#532); see below
  account? : RuntimeCredentialAccount                  // which sign-in the row names (#632); see below
}

RuntimeCredentialAccount {
  email : string          // the signed-in account's email address; present on a row that names one
  plan  : string | null   // "pro" | "max" | "ultra" | "max_5x" | "max_20x" | ... the engine's own plan name; open on read; null when it names none
}

PlanLimits {
  available   : bool            // true only when `windows` holds figures the service read
  reason?     : string          // one sentence for a person; present when available is false
  windows?    : PlanWindow[]    // one per usage window; present only when available
  fetchedAt?  : timestamp       // when the service read the figures; present when available
}

PlanWindow {
  window      : string          // "5h" | "weekly" | "<model>-<window>" ... open on read
  usedPercent : number          // 0-100 (may exceed 100 while the plan is over its limit)
  resetsAt    : timestamp       // ISO-8601 UTC
}
```

- **Names and states only.** A key, a token or the path of a key file never leaves the
  service, and neither does a `reason`: it names the variable an operator declared
  (`OPENAI_API_KEY`) and never the file behind it or any of its content. The one identifier
  that does leave is `account.email` on the engine-store rows (#632): the address the machine's
  own sign-in holds, which a client needs to tell the accounts apart. It is read from the
  engine's account metadata and never logged.
- **It is answered from what the service holds, with no request to the runtime or to a
  provider** (`planLimits` is the last reading of an interval the service keeps, below),
  like the rest of the row, so it is the same with the runtime's program off
  every `PATH`. The one read it makes is of each declared key file, to say whether a
  session created now would find a usable value there; it is read fresh, as a create
  reads it, so a repaired or rotated file shows at the next listing.
- `source: "operator-env"` is an entry the operator declared in `sessionEnv` (§5) that
  supplies a provider's API key (`kind: "api-key"`). The variable is matched to a
  provider by the runtime's own convention for the names it reads; a variable the
  service does not know the provider of is **not listed**, never guessed, and one name
  that several providers read (two providers share one name) is not listed either. An
  entry whose `appliesTo` names other runtimes does not appear on this row; one that
  narrows by agent or marker (`markers`,
  deprecated, muster #934) does, because the row is of the runtime and a session in
  that scope gets the key. A key file that is missing, unreadable, empty or malformed
  reads `degraded` with a reason, whether the entry is required or not — the reason says
  which of the two it is for a create — and a key file the service can read reads
  `usable`. Two variables for one provider (the names the runtime accepts for it) are
  one row, and it reads the better of the two.
- `source: "linked"` is an API key a client linked through the credentials routes
  (§3.1.3, muster #498): the service wrote it into its own state and supplies it to a
  session itself, so a client may unlink it. A key the operator declared is
  `operator-env` and a client cannot remove it. A linked key whose file went missing or
  unusable reads `degraded`, and its reason says to link it again.
- An Agent Client Protocol runtime (muster #936) reports `operator-env` rows only: the
  entries its sessions are given, matched by the names its profile's agent reads. It
  stores no sign-in and takes no linked key.
- `source: "grant"` is the subscription sign-in this service stores and renews (muster
  #451), `kind: "subscription"`. Its `state` is the grant's own, with `ok` read as
  `usable`, and its `reason` is the grant's.
- **`planLimits` says how much of the credential's subscription plan is used** (muster
  #532): the 5-hour window, the weekly window, and any window the plan keeps for one
  model, each with `usedPercent` and `resetsAt`. It is machine-level, one entry set per
  credential row, never per session. Every row carries it, so a client never reads a
  missing figure as zero: a row with no figure says `{available: false, reason}` — an API
  key (billed by use, no plan), a sign-in that is out or refused, a machine that reads no
  usage, the provider's usage endpoint down or answering in a shape the service does not
  read, or no reading made yet. A key with no `planLimits` at all comes from a build that
  predates #532. **`window` is an open set**: render a name you do not know as it is and
  never drop the entry. **A client's GET never makes the request.** The service reads the
  figures on an interval of its own (five minutes) from the provider, with the sign-in's
  access token it already holds and renews, and the listing returns the last reading;
  `fetchedAt` says how old it is, so treat a `fetchedAt` older than a few intervals as
  stale. The provider's usage endpoint is undocumented and may change without notice;
  that reads as `available: false`, never an error. No token, header, path or raw answer
  is in the field, an event or a log. The `grant` row (the ChatGPT sign-in) carries figures
  from the provider. **The terminal runtime's rows carry them from the engine's status
  line, and only by opt-in** (muster #577): `provider: "anthropic"`, `kind: "subscription"`,
  `source: "engine-store"`, `state: "usable"`. The engine puts
  `rate_limits.<window>.{used_percentage, resets_at}` in the JSON its status line command
  receives once it has seen a window (`five_hour` → `5h`, `seven_day` → `weekly`,
  `seven_day_<model>` → `<model>-weekly`), so a session reports them only when it was started
  with `statusLinePlanLimits` (§3.3) and the service's relay was its status line. The rows are
  the machine's own sign-in and its account folders (§3.1.3, muster #793): a session on an
  account folder reports under that folder's sign-in, and a figure is taken from it only when
  it is stamped with the address the folder is signed in to now. Figures reported by sessions
  that were handed a token are not used. **There is one row per account the machine has been signed in to** (muster
  #632): a session keeps each account's figures under that account, so a login switch leaves
  the account that is gone its own row rather than merging the two. Each row names its account
  in `account: {email, plan}` — the email the engine's own account metadata holds and the plan
  it reports (`plan` is always present and null when it names none; a bare `max` means the engine
  named no rate-limit tier) — and carries only that account's
  `planLimits`. The row of the sign-in that is current is always present, with
  `{available: false, reason}` when it has no figures of its own. The engine's status line
  carries the figures of a session's last answer and is redrawn without a new one, so **a redraw
  is not a reading** (muster #772): a session's figures are taken only from a redraw that shows a
  new answer — the engine's API time counter (`cost.total_api_duration_ms`) grew since the last
  redraw of the same conversation under the same signed-in account — with one exception (muster
  #777): a refused request leaves the counter where it was, so at an unchanged counter a window
  whose percentage went up, or whose reset time moved later, is read too. A session therefore adds
  no figure until its first answer, or first refused request, after it starts or after a
  conversation is cleared. After a login switch it takes an answer; the first one seen together
  with the switch is skipped, so it can take until the second. It can also take until the second
  answer after the service is upgraded from a build that kept no record of the counter. A relay
  that finishes after a later one does not move that record back. Each window carries the time it
  was last read that way, and for each window the latest
  such reading for that account wins, not the latest redraw and not the highest percent (a window
  may be reset before its `resetsAt`). Figures saved by a build before this rule have no read
  time: they rank below any figure that has one and show only when there is nothing else. A window
  whose `resetsAt` has passed is left out, and `fetchedAt` is the newest read time used — so a
  client tells which rows have current figures by comparing each `fetchedAt` against now. With
  nothing to report a row says
  `{available: false, reason}`: the reason names the opt-in when
  nobody has opted in, says nothing was reported yet when somebody has, and says so when only
  sessions on credentials of their own did. The listing reads files the relay left in the
  service's own state directory and makes no request to the engine or a provider.
- **The Codex runtime's rows are its accounts** (muster #905): `provider: "openai"`, `kind: "subscription"`,
  `source: "engine-store"`, with `account: {email, plan}`. The windows are the newest any session of that account
  was told, so a figure moves only while one works, and `fetchedAt` is the time of the newest one shown. They
  stay when no session is open. A limit of one model is a window of its own, `<limit>-5h`. An account at its limit is
  still `usable` here; the account list says `limited`, with `resetsAt`.
- `source: "engine-store"` is the runtime's own credential store, and it is
  **listed only where sessions actually read it** under this service's isolation. The
  opencode runtime's sessions each run with a data directory of their own, so the store
  a person signed in to on this machine is under none of them and is never listed; a
  runtime in shared mode (one this service did not start) lists no credentials at all.
- **The provider policy applies exactly as it does to `grants`**: a credential for a
  provider `FLEET_OPENCODE_PROVIDERS` does not allow is absent. A credential makes a
  provider usable; it does not allow it.
- **`grants` stays as it is**, for the clients that read it; `credentials` carries the
  same sign-in as one more row (`source: "grant"`), alongside the API keys the `grants`
  field never held, and the two agree about it. `grants` keeps what only a sign-in has
  (`accessExpiresAt`, `refreshedAt`, `quota`).
- **A listed credential is held, not necessarily the one a session gets.** When a
  provider has both an API key and a sign-in, which a session runs on is the operator's
  `providerCredentials` rule (#458); the listing says what exists and whether it works,
  and `usage.credential` says what a session ran on.
- **Absent never reads "none held".** The key is absent on a runtime that cannot say
  (the terminal runtime reports none), on a machine with nothing configured, on an
  `unavailable` row, and on every peer's row (a peer's credentials are that peer's to
  say, asked of that machine). **The sets of `source` and `state` are open on read:** a
  client treats a state it does not know as not usable, and a source it does not know as
  one it cannot reason about.

**A runtime the operator enabled is listed even when it has no working
driver** (muster #297). It used to be omitted — a runtime whose version check
was killed by its own deadline, on a machine busy restarting, simply was not
there until the next restart, and from outside that read exactly like a
runtime nobody had ever configured. Now:

- `status` is `available` or `unavailable`. A row from a build that predates
  the field has no `status`, and **an absent `status` means available**: such a
  build only listed runtimes with a working driver.
- An `unavailable` row also carries `cause` and `reason`. `cause` is one of
  `not-installed` (the runtime's binary was not found), `not-executable` (it is
  there and cannot be run), `probe-timeout` (its version check did not answer
  within its deadline), `probe-failed` (the check ran and failed some other
  way), `start-failed` (the runtime was refused for a reason that is not its
  binary: its configuration, or the platform), `unsupported-version` (the
  binary is a version this service does not support — muster #667). **The set
  is open on read:** a client must treat a `cause` it does not know as
  "unavailable, reason unstated". `reason` is a sentence for people and never
  carries a path.
- **Only `probe-timeout` is retried by the service on its own.** The service
  tries again in the background, with a doubling wait, without an attempt
  limit; when the check answers, the runtime is registered and its row becomes
  `available` — no restart. The other causes need somebody to change something,
  and the row stays until they do — but not until the service restarts: the
  causes read from the machine, the agent program a session runs and the
  runtime's version, are judged again when what they read changes (the program
  is installed, the binary is replaced), as the next bullets say.
- **`available` means a session can start** (muster #342). A runtime whose
  driver registers without the program each session runs — the terminal
  runtime needs only its multiplexer — is listed `unavailable` with
  `cause: "not-installed"` while that program is not found where a session
  starts it, after the rows that work. This cause is not remembered: the
  service re-checks (briefly cached), so the row is `available` again once the
  program is installed, with no restart. A check that could not be made leaves
  the row `available`. A create naming or routed to it is refused with `501`
  `unsupported`, `reason: "runtime-unavailable"`, before any session exists.
- **A runtime binary outside the version range the driver supports is the
  second such cause** (muster #667). It is listed `unavailable` with
  `cause: "unsupported-version"` and a `reason` naming the version found and
  the versions supported (never a path), and a create or revive naming or
  routed to it is refused like the row above — `501 unsupported`,
  `reason: "runtime-unavailable"` — before any session exists. The verdict is
  keyed to the binary file itself, so one replaced under a running service is
  judged again: the next create is refused the same way, with no restart. A
  version that could not be read (the file is gone, the probe did not answer)
  leaves the row `available`; that case still reaches the driver's own typed
  start failure.
- An unavailable row's `capabilities` are the conservative floor — every flag
  false, `source: "assumed"`, the deadline its driver will declare. They
  describe nothing the runtime can do; do not act on them.
- **Row order is part of the contract:** rows for runtimes with a working
  driver come first, then unavailable rows, then peer rows. A reader that takes
  the first row for a machine — an older peer driver does — therefore never
  takes an unavailable one.

**A call that names, or is routed to, an unavailable runtime says so**,
instead of the `not_found "unknown runtime"` an id nobody enabled gets. The
error carries `reason: "runtime-unavailable"`: `unreachable` (504) with
`retryable: true` while the runtime is being retried — nothing is known yet,
ask again — and `unsupported` (501) with `retryable: false` for a cause that
needs somebody's hands. The runtime's `cause` is on `GET /v1/runtimes`.

**`drivers` on `GET /v1/health` lists an enabled runtime with no working
driver too** (muster #300), with the same `status`, `cause` and `reason`, in
the same order (registered first, then unavailable, each by runtime id), and
the same conservative `capabilities`. Absence there would read as "never
enabled" for the same reason it did on `GET /v1/runtimes`. A `drivers` row from
a build that predates #300 has no `status` and is available; a reader that
needs to know whether a runtime can serve reads `status`, never the row's
presence.

**`modules` on `GET /v1/health` says what became of the external delivery modules
the operator enabled** (muster #414; `FLEET_DELIVERY_MODULES`, #185). A module
that is enabled and not found is not an error: the daemon logs one line, answers
`ok`, and sends through the built-in terminal path. Before this key, nothing but
that line told an updater or a monitor that a delivery lane had gone. `enabled`
is every valid name the operator listed, in their order of preference; `loaded`
is the subset whose executable was found and passed the checks at startup; and
`skipped` is each name that was not loaded with a short `reason` — a fixed phrase
(`no executable installed`, `modules directory absent`, …), never a path. A listed
name that is not a legal module name is never in `enabled`, but is in `skipped`
(reason `not a legal module name`): it was configured and dropped the same way. A
reader that wants "something configured is not running" tests `skipped` for
non-empty. The three are arrays, never `null`. **The key is absent when no module
is configured**, so a machine that does not use the feature answers as it always
did, and absence reads "none configured", never "none skipped". `loaded` is a
statement about discovery at startup, not about whether the module process is
answering now; a send's receipt names the route that delivered it
(`delivery.route`, §3.2). A build that
predates #414 has no key and a reader treats that as "unknown", not as "fine".

**`needsRecreation` on `GET /v1/health` says what the last start left waiting for its
callers** (muster #510). A session created with caller-supplied environment is never
relaunched by a restart (§3.3, `POST …/revive`): it is listed `unknown`, "needs
re-creation", until its caller revives it or closes it. A restart therefore costs a
supervisor that passes per-session credentials every one of its sessions, and until this
key that cost was visible only in the restart log, or in `muster doctor`, which reads the
records offline and cannot say what a start did. It is a map from runtime id to two
counts, and nothing else:

- `leftAtStart` — how many sessions the start of this service left `unknown` for want of
  their callers' environment. It is fixed for the life of the process and is the figure the
  restart log line gives.
- `stillWaiting` — how many of those are still so. A **revive** takes a session out of it,
  and so does a **close**; it falls from `leftAtStart` towards `0` and never exceeds it. A
  session created since the start is never in either count (it has a server), and a session
  that is `unknown` for any **other** cause — its relaunch failed, its record cannot be read,
  its context file is gone — is in neither: supplying the environment would not bring it back,
  and its listing carries the reason.

**A count and never an id, a name, a path or a variable name**: the response says how many
sessions wait, and the listing (`GET …/sessions`, `status=unknown`) is what says which.
**The key is absent when nothing was left**, and so is a runtime's entry: a runtime whose
driver cannot leave a session waiting (it keeps nothing across a restart), and one whose last
start left none, say nothing, so a machine that never had the problem answers as it always
did. An entry whose `stillWaiting` has fallen to `0` is **kept**, not removed: a monitor
that reads `leftAtStart: 3, stillWaiting: 0` knows the upgrade's cost was met, and one that
reads the key vanish cannot tell that from a machine that never had any. The next start
resets both: it counts what *it* left, and a session revived in the meantime is left again
(the environment is never kept). A build that predates #510 has no key, and a reader treats
that as "unknown", not as "none".

**`stateBehind` on `GET /v1/health` says which state documents could not be saved**
(muster #776). The service keeps session labels and the session history in memory and writes
each to a document in its state directory; a restart reads the documents. A save that fails
(a full disk, a permission change, a value that will not encode) does not fail the request
that caused it, so what the document lacks is in force until the process ends and then lost.
The key is a map from document name — `labels`, `session-history`, or `session-states` (the
last state read of each live session, muster #993) — to:

- `since` — when the first save of the current run of failures happened. It does not move
  while saves keep failing.

An entry goes away with the next save of that document that succeeds. The service retries
nothing by itself for this: a document is saved again when what it holds changes (the
history also at a listing, five minutes after the last try), so an entry can outlast the
fault. **The key is absent while no document is behind**, and on a service with no
state directory, which saves nothing. It carries no error text; the service log has that,
one line when a document's saves start failing and one when they succeed again. A build that
predates #776 has no key, and a reader treats that as "unknown", not as "up to date".

**`quotaResume` on `GET /v1/health` says whether this service resumes cut-off
sessions itself** (muster #623, §3.6): `{mode, runs}`. `mode` is `off` or `on`,
the machine's `quota.resumeAfterReset`; `runs` is the latest run per runtime and
credential (empty, never absent), in the shape of §3.6. Another scheduler on the
same machine reads it to stand aside. A build that predates #623 has no key.

**`capabilities.serverContext` on a macOS host's terminal runtime names the
security-session context its sessions run in** (muster #336). Every process in a
session server inherits the context of whoever started the server, and an agent
runtime that moves its saved login into the login Keychain loses it when the
same sessions are reached from the `Background` context. The field is
`{ "service": "Background", "server": { "pid": 4242, "context": "Background" },
"warning": "..." }`: `service` is this service's own context (`launchctl
managername`), `server` is the running session server's (absent when none is
running), and each is `"unknown"` when it could not be read. `warning` is set
whenever either is not `Background`. **A server already running in a desktop
(`Aqua`) context is a warning even when the service is fine**, because the
service attaches to an existing server and cannot change its context. The
field is absent on every other platform and runtime, which means nothing was
measured, not that the context is safe.

**A create never starts the session server from a context other than exactly
`Background`.** When no server is running and this service's context is
`Aqua`, another launchd session, or one it cannot read, the create is refused
`unsupported` (501), `retryable: false`, `reason: "unsafe_server_context"`,
before any side effect. A create into a server that already exists starts
nothing and is not refused. An operator may override the refusal only with an
explicit setting (`FLEET_TMUX_ALLOW_DESKTOP_SERVER=1`), never by default.

Since the sessions run on a server of their own (muster #545), "a server that
already exists" means *that* server. A service in the desktop context whose own
server is not there (an update that moved it off the default server, a server that
ended) can therefore create nothing at all, while the sessions already running
keep working: the outage is silent until something needs a new session (muster
#567). Four things make it visible and name the way out, and none of them
loosens the refusal: the `message` names `muster service restore` and the `muster
doctor` rows `service.domain` and `service.unit`; `service.domain` **fails**, not
warns, when the unit is loaded only in `gui/<uid>` and no session server is running;
`service.unit` fails when the installed unit lacks `LimitLoadToSessionType=Background`,
the usual reason launchd refuses the load into the Background domain with an I/O error
(`muster service status` has the same `limit` row); and `muster service install`
refuses, before it writes anything or replaces the installed binary, to update a unit
in `gui/<uid>` that it cannot move.

They must also consult `source`. `assumed` means nobody has confirmed these
values and they are a conservative floor — reading them as the runtime's answer
is how a temporarily unreachable peer becomes a permanently incapable one.

**`build` identifies the code, and `known: false` is not a match.** Two
services that disagree may be two services running different vintages, and
those need opposite responses: one is a bug, the other is a deploy. A client
comparing builds **must** treat an unstamped or `modified` build as
*unverifiable* rather than as equal — an unmodified pair of equal revisions is
the only comparison that means anything, and the failure this field exists to
catch is precisely a confident conclusion drawn from an absent measurement.

**`build.version` answers a different question than `revision`** (muster
#161): not "is this exact commit running?" but "is this at least release X?".
It is `git describe --tags` at the built commit, stamped at link time — the
toolchain records no tag, so it cannot be derived at runtime. A service
**must** report `null` when unstamped and **must not** substitute a default
such as `v0.0.0`, which a version floor would compare against on no evidence.
A client enforcing a floor **must** treat `null` or an absent field as
*unverifiable*, distinct from "below the floor". The release is the tag part;
a trailing `-N-g<sha>` means N commits after it. `version` never participates
in build equality.

**`/v1/machines` carries the same `build` object per entry** (muster
#121) — self is always known (read once at startup), a peer is whatever the
last successful probe learned. This is the answer to "is a merged guard live
here": compare `revision` against the commit that added the guard, or two
peers' `build` objects against each other with `Build.SameAs` — never by
sending the input the guard exists to reject just to observe whether it is
rejected. Before a peer has ever been reached, or for a peer driver that
cannot report one, its entry carries the zero value (`known: false`) — that
means "not yet observed", the same meaning `assumed` carries elsewhere on
this page, not "running old code."

**An entry's `observedAt` dates its `status`, and nothing else in it** (muster
#592). A peer's `build` and `maxInputBytes` are read from what an earlier probe
learned, so each carries its own time: `build.observedAt` and
`maxInputBytesObservedAt`, on the answering machine's clock, being when the
health answer carrying the value arrived. A time the peer wrote itself is
discarded. For self both are the time of the read. They are absent when nothing
was learned: a peer never reached, or a driver that cannot say. `known: false`
*with* a time means the peer answered and its build is unstamped. A peer
reported `unreachable` keeps its last known values with their old times.
`GET /v1/health` states its own `build` without `observedAt`.

So **a client checking a rollout compares `build` and reads `build.observedAt`,
not the entry's `observedAt`**: an old build beside a time from before the
restart means "not read again yet", not "still on the old version".

**A peer that restarts is read again** (muster #592; the rule is
`session-abstraction.md` §4.3). The service compares the `startedAt` of the
peer's `GET /v1/health` with the one it last read: when a run of failed calls
ends, when its event stream to the peer reconnects, and when a call reaches the
peer more than 5 s after its health was last read. A changed value re-reads
health and capabilities. With traffic, polling or a live stream, the new build
therefore shows within seconds of the peer answering again; after an outage long
enough to mark the peer down, up to one backoff interval more. Where nothing has
reached the peer since it restarted, the first read may still show the old
build, with its old time, and that read starts the check. A check the peer does
not answer is retried after 0.5, 1 and 2 s, and never counts toward marking the
peer down.

**`maxInputBytes` is this machine's effective limit on `prompt` (create) and
`text` (input)** (muster #130) — the same ask-do-not-infer move #121
made for `build`, applied to the length cap §3.3 documents below: a caller
sizing a dispatch brief can ask rather than discover the boundary by
exceeding it. It matters more once the value is machine-local (§3.3 again)
and can differ across the fleet — a caller talking to two machines cannot
assume one number. `GET /v1/health` reports this machine's own value
directly; `/v1/machines` carries it per entry the same way it carries
`build`: self is always known and positive, a peer is whatever the last
successful probe learned, dated by `maxInputBytesObservedAt` (absent whenever
`maxInputBytes` is). Unlike `build`, an unanswered peer's entry needs
no separate `known` flag — a real effective limit is never zero, so the
zero value is unambiguous on its own as "not yet observed."

**`address` on a `/v1/machines` item is the address this service is using to
reach that machine** (muster #335): the one that answered last, for a peer
configured with more than one. It is omitted — not empty — for self and for a
peer with a single address, which has nothing to say its configuration does not
already. A request is tried on the next address only when no connection could be
made to the current one; once connected it is never replayed elsewhere, because
the peer may already have acted on it.

**`peer` on each `/v1/machines` item is this service's own standing on that
machine** (muster #154) — the one credential a service holds that a peer
knows, its own, and whether that peer's roster lists it back. Federation is
two hand-kept halves of configuration, and before this their disagreement was
discoverable only by a 403 at the moment of need.

```
PeerStanding {
  listsMeBack : boolean | null   // that machine's roster names this service
  grantsToMe  : string[]         // grants that machine gives the credential this service presents
  source      : "observed" | "assumed"
  observedAt? : Timestamp        // this machine's clock; absent under "assumed"
  auth?       : "key" | "token"  // how this service authenticates to that machine (#350); a fact of
                                 // this machine's own configuration, so present under "assumed" too
}
```

It is gathered on the peer probe that already learns `build` and
`maxInputBytes`, by calling that peer's `GET /v1/whoami?peer=<self>` with the
credential this service presents there — so it adds no request class a peer
has not already accepted, and needs no grant beyond `read` to be read here.
Three answers **must not** collapse into one another:

- `observed`, `listsMeBack: false` — the peer answered, and does not list this
  service. Its fleet reads and relays never reach this machine.
- `observed`, `grantsToMe: []` — the peer answered, and this credential holds
  nothing there. A `401` from that whoami is this answer: whoami requires only
  authentication, so the only thing a 401 can mean is that the credential
  matches no principal there. A real negative.
- `assumed`, `listsMeBack: null`, `grantsToMe: []` — **nobody could tell**: the
  peer was never reached; the last answer is older than the capability
  staleness bound; this service presents no credential of its own there
  (single-token mode, where the credential is whichever caller's request
  triggered the probe); or the peer runs a build that predates the field. A
  whoami answer without `listsYou` **must** read as `assumed`, never as
  `listsMeBack: false` — that would report a registration problem no one has.

The `self` item reports `listsMeBack: true` and, as `grantsToMe`, what this
machine's own table grants the credential it presents to its peers —
`observed`, and `[]` when that credential matches nothing here — so the same
fact is comparable when read from either machine. `?verify=1` re-probes every
peer before answering instead of using the cached cycle; concurrent verifies
are serialized, so a caller holding only `read` cannot multiply probes.

`?verify=1` is **not** by itself a rollout check (muster #592). It is opt-in, so
whatever polls the plain route does not get it; a probe that fails is not
reported, so the old build is returned beside a fresh entry `observedAt`; a peer
whose `/v1/runtimes` fails or lists no available runtime, as one still starting
may, is not asked for its health by it; and it does not dial a peer marked down.
It is the one-shot "ask now" read, and `build.observedAt` says whether the answer
is fresh.

**`labels` on `/v1/health` is the bounds this machine enforces on session
labels** (muster #153; §3.3's `labels`), and its presence is how a
relaying service learns that a peer stores labels at all. A service relaying a
create that carries labels **must** refuse it `unsupported`, before sending
anything, to a peer whose health omits this field: that peer would decode the
body, ignore the field it does not know, and answer `201` for a session bound to
nothing. Only a positive answer may be cached; a relaying service asks again
before refusing, so a peer that has since upgraded is not refused on stale
evidence.

**`GET /v1/openapi.json` describes the API of the running build** (muster #744):
an OpenAPI 3.1 document naming every `/v1` route this build serves, with its
parameters, request body, answers and the error envelope. The set of routes in it
**must** equal the set the service registers, and a body's shape **must** be the
one the handler reads or writes. It needs a bearer token and **no grant**, a
session credential included; it is never relayed, and it **must** carry nothing
about the machine that serves it: no name, peer, address, path or configured
limit. `info.version` is the API's version, not the build's (`GET /v1/health`
says the build).

### 3.1.1 The machine list

An owner-signed list of the machines in a fleet (docs/machine-list.md) can be
handed from one machine to another over this API. The list is signed, so the
channel proves nothing about it; what these routes decide is who may use the
channel and in what order. Neither route is relayed: they always mean the machine
that was addressed, so there is no `{machine}` segment.

```
GET /v1/machine-list
→ 200 <the list this machine has IN FORCE, byte for byte as it was signed;
       Content-Type: application/json>
→ 404 not_found    reason "machine-list-none"  — a mode is on and nothing is in force
→ 501 unsupported  reason "machine-list-off"   — this machine uses no list
→ 401 unauthorized reason "local-only"         — a principal pinned to this machine (§5);
                   the same answer for PUT

PUT /v1/machine-list
   <body: the signed envelope, byte for byte, at most 1 MiB>
→ 200 MachineListReceipt
→ 400 invalid      reasons "machine-list-too-large" | "machine-list-malformed" |
                   "machine-list-signer-not-pinned" | "machine-list-signature" |
                   "machine-list-other-fleet" | "machine-list-grant"
→ 401 unauthorized — no credential, or the principal lacks `push-list`
→ 409 conflict     reason "machine-list-not-newer"
→ 501 unsupported  reasons "machine-list-off" | "machine-list-no-state-dir" |
                   "machine-list-unsupported" | "machine-list-not-applied" |
                   "machine-list-not-writable"

MachineListReceipt {
  fleet       : string
  seq         : integer   // the sequence now in force on this machine
  previousSeq : integer   // the highest this machine had accepted before; 0 when none
  mode        : "shadow" | "prefer" | "only"   // shadow: in force for reporting only
  machines    : integer   // how many machines the list names
}
```

**Serving.** `GET` needs only the `read` grant. It answers with the list in
force, not the file on disk (which may be a candidate this machine refused), so
what a peer fetches is what this machine is running on.

**Accepting.** `PUT` needs the `push-list` grant (§5) and checks, in this order,
refusing at the first that fails: the credential; the grant; whether this machine
uses a list at all and, in `prefer` and `only`, has a state directory to remember
the highest accepted sequence in; the size (`Content-Length`, then a read bounded
at 1 MiB). **Nothing up to the size check reads the body**, signed callers
included (§5). Only then is the list verified, against the signer an operator
pinned on THIS machine, and only if its `seq` is **strictly higher** than the
highest this machine has accepted is it written (atomically, temp file and
rename) and put in force through the same reload a changed file gets, without a
restart. `200` therefore means written **and** in force; any other answer means
nothing changed, on disk or in memory. A list is never trusted for having been
delivered by a peer, and a push cannot change the pinned signers, the mode or the
path.

**The highest accepted sequence** is the higher of the mark recorded in the state
directory and the sequence of the list in force. Equal is refused, not accepted
as a no-op: a list is replaced only by a newer one.

### 3.1.2 The profiling endpoint

A service that is slow cannot be sampled from outside: the process-table CPU
figure is a decaying average on some platforms and has pointed an investigation
at the wrong process. These routes let an operator take a sample from inside a
running service, release build included, without rebuilding it. They read the
service's own process; they change nothing and return no session content. Like
the machine-list routes they are never relayed: they always mean the machine
that was addressed, so there is no `{machine}` segment.

```
GET /v1/debug/pprof/
→ 200 { "profiles": [ { "name": string, "description": string } ] }

GET /v1/debug/pprof/{name}
→ 200 <the profile, application/octet-stream unless noted below>
→ 400 invalid      — `seconds` outside 1..120 or not a whole number; `debug` not 0, 1 or 2
→ 401 unauthorized — no credential, no principal table, or the principal lacks `debug`
→ 404 not_found    — `name` is not one of the profiles below
→ 409 conflict     — a profile or trace is already being taken; retryable
→ 501 unsupported  — this machine has not switched the endpoint on
```

| `name` | What it is | Query |
|---|---|---|
| `profile` | CPU profile, gzip'd pprof protobuf | `seconds` 1..120, default 30 |
| `trace` | execution trace | `seconds` 1..120, default 1 |
| `heap` | live heap allocations, pprof | `gc=1` collects first; `debug=1` for text |
| `allocs` | every allocation since start, pprof | `debug=1` for text |
| `goroutine` | goroutine stacks, pprof | `debug=1` or `2` for text |
| `threadcreate` | what led to a new OS thread, pprof | `debug=1` for text |

Nothing else is served: not the process's command line (configuration an
operator did not agree to publish) and not a symbol lookup (a profile this
service writes already carries its function names, resolved inside the process
from the runtime's own tables, so a stripped release binary needs no symbol file
shipped beside it).

**Two independent locks, both closed by default.** The caller needs the
`debug` grant (§5), **and** the machine's operator must have switched the
endpoint on (`profilingEndpoint` in the config file, read at start; off when
absent). The grant is checked first, so a caller without it learns nothing about
how the machine is configured; a holder on a machine that has not switched it on
is told, in the `501`, which switch is missing. A machine with no principal
table refuses every request: nobody can hold the grant.

**The cost is bounded and visible.** `profile` and `trace` occupy the process's
single profiler or tracer for up to the `seconds` asked, at most 120, and a
second request while one runs is a `409`, not a queue. A caller that disconnects
ends the sampling at once. Every request, served or refused, is in the audit
trail (§5) as `verb=debug`, and a served one carries `took=` — for a timed profile,
the length of the sample.

The credential travels as an `Authorization` header like every other request,
which a bare `go tool pprof <url>` cannot send. Fetch the file with the header,
then open it: `curl -H "Authorization: Bearer …" -o cpu.pb.gz
"$BASE/v1/debug/pprof/profile?seconds=30"`, then `go tool pprof cpu.pb.gz`.

### 3.1.3 The credentials routes

Link and unlink a runtime's provider credentials (muster #498). The service is the one
party that starts the runtime, so it is the one that writes the credentials it starts it
with; the view that says what exists is `credentials` on a runtime row (§3.1, #497), and
this is its write side. A client stores what people choose and asks here to make a
credential exist; it never runs the runtime's own programs or this service's command line
on the machine.

Every route is under `/v1/runtimes/{runtime}/credentials/{provider}/…`, or, for saved token
files, `/v1/runtimes/{runtime}/saved-credentials` (below), needs the
**`credentials`** grant (§5), and is **local**: the path names no machine, so it is never
relayed to a peer — a peer's credentials are changed on that peer, by a principal that
holds the grant there. `{runtime}` is a runtime id this machine has (`GET /v1/runtimes`),
`{provider}` the runtime's own id for the provider.

| Method | Path under `…/credentials/{provider}/` | Does |
|---|---|---|
| `PUT` | `api-key` | Store the key; replaces a key linked before (this is also how one is rotated) |
| `DELETE` | `api-key` | Remove a linked key |
| `POST` | `subscription/login` | Start the subscription sign-in; answers the address to show a person (and, for a device flow, the code) |
| `GET` | `subscription/login` | The sign-in state with no attempt id: what this machine's sessions sign in as |
| `GET` | `subscription/login/{id}` | Where one attempt stands |
| `PUT` | `subscription/login/{id}` | Answer a pending attempt with the code the person was given |
| `DELETE` | `subscription` | Sign out: forget the stored sign-in, and on the terminal runtime revoke it |

**`PUT …/api-key`** takes `{"value": "<the key>"}` and nothing else, at most 8 KiB, and
answers the `RuntimeCredential` row the view now shows (`source: "linked"`). The value is
one printable token of 1 to 4096 characters with no space or line break (one trailing
newline is dropped). The service writes it owner-only into its own state and supplies it
to sessions as the variable the runtime reads for that provider; it is read fresh at each
create, so a second `PUT` is in the next session with nothing to restart. **The value is
passed once and is never logged, echoed or readable back**: no response, error or audit
line carries it, a malformed body is refused with a fixed sentence that quotes nothing,
and the view says only that a key exists and whether it works. Sessions already running
keep the key they started with; the change reaches the next create.

- The provider must be one the service knows the variable of (the same short table the
  view uses, §3.1); any other is `400 invalid` naming the supported providers. A provider
  that has several accepted variable names is linked under one of them.
- **A provider the machine's policy does not permit is refused** (`400 invalid`): a
  linked key makes a provider usable, it never allows it, and a key for a provider no
  session may use would be invisible in the view.
- **The operator's declaration wins.** A variable the operator declared in `sessionEnv`
  for this runtime is refused (`409 conflict`) — change that entry in the config instead.
  A declaration added after a key was linked shadows it: the view shows the operator's
  credential, and `DELETE` still removes the linked file.
- A machine with no state directory, or a runtime this service did not start (shared
  mode), or one whose **API keys** the service cannot write — the terminal runtime — answers
  `501 unsupported`. The terminal runtime's own subscription sign-in and sign-out *are* served
  here.

**`DELETE …/api-key`** answers `{provider, kind, removed}` and is idempotent: nothing
linked is `removed: false`, not an error. It removes a *linked* key only.

**The subscription sign-in** is a start and a poll, because a person takes minutes to
approve. Which providers it exists for is the runtime's: `openai` (the ChatGPT device
flow, below) and the terminal runtime's own subscription, `anthropic` (#617). Any other
provider is `400 invalid`; a provider the runtime's implementation does not offer these
routes for is `501 unsupported`.

**The device flow** (`openai`) is the `muster grant login` flow:

```
POST …/subscription/login  →  200
{ "id": "…", "state": "pending", "url": "https://…/codex/device", "code": "ABCD-1234", "expiresAt": "…" }

GET  …/subscription/login/{id}  →  200
{ "id": "…", "state": "pending" | "approved" | "expired" | "failed", "url"?, "code"?, "expiresAt"?, "reason"? }
```

`url` and `code` are what to show a person (open the address on any device, type the
code, approve); they are present only while `state` is `pending`. One attempt is pending
at a time: a second `POST` returns the one already waiting rather than a second code.
Approval stores the sign-in, and the `credentials` row reads `usable` at once; the
service's renewal picks it up within half a minute and live sessions get the new access
token then, exactly as after `muster grant login`. `expired` is nobody approving within
15 minutes; `failed` carries a `reason` sentence with no token in it. Only the latest
attempt is kept, and a restart forgets a pending one: its id answers `404 not_found` and
the client starts again. No answer here ever carries a token.

**The terminal runtime's sign-in** (`anthropic`, #617) is the runtime's *own* sign-in run
**in the sessions' own context**, because that is the only place the credential it stores
is the credential its sessions use:

```
POST …/subscription/login  →  200
{ "id": "…", "state": "pending", "needsCode": true, "url": "https://…/oauth/authorize?…", "expiresAt": "…" }

PUT  …/subscription/login/{id}  →  200   {"code": "ABCD-1234#WXYZ-5678"}
{ "id": "…", "state": "pending", "needsCode": true, "url": "…", "expiresAt": "…" }

GET  …/subscription/login/{id}  →  200
{ "id": "…", "state": "pending" | "proving" | "approved" | "expired" | "failed",
  "needsCode"?, "url"?, "expiresAt"?, "authMethod"?, "account"?: {"email": "…", "plan"?}, "reason"?,
  "proof"?: {"state": "passed" | "failed", "reason"?, "at"?} }

GET  …/subscription/login  →  200
{ "state": "signed-out" | "shadowed" | "proving" | "approved" | "failed",
  "authMethod"?, "account"?, "proof"?, "reason"? }
```

There is **no `code` for the service to print**: the person opens `url`, approves, and
copies the code the page shows back with `PUT`. `needsCode` says an attempt is waiting
for that. The code is 1 to 1024 printable non-space characters with a `#` and text on
both sides of the first one — anything else is `400 invalid` (the reason says to copy all
of the code, the `#` included), nothing is delivered and the attempt is still `pending`.
An unknown attempt id is `404 not_found`; one that is no longer `pending` is `409
conflict`. The answer to a `PUT` is the attempt — still `pending` — and the client keeps
polling.

- **`POST` is refused before it starts anything.** A `409 conflict` names the reason: a
  variable the sessions' environment (the operator's `sessionEnv`, or what the service
  injects for this runtime) already carries that would shadow a subscription sign-in
  (`ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN`), or a sign-in
  method the runtime already reports that is not this subscription. Nothing is started,
  so there is no attempt to poll.
- **The code is delivered into the attempt's own pane and nowhere else.** It is not on a
  command line, never logged, echoed or readable back, and the owner-only staging file it
  passes through is removed as soon as it is delivered. No response, error or audit line
  carries it, and no pane text — which does contain the code, because the runtime echoes
  what it reads — is ever returned or logged.
- **`approved` needs two facts, not one.** The runtime's own status must report the
  subscription — `claude.ai` over `firstParty`, read in the sessions' context — and a
  throwaway run of the runtime's program must answer (`proof.state: "passed"`); the
  account's email and plan come from that status read. `proving` is the attempt while that
  run is in flight. Another method fails the attempt with a reason naming it, and
  `shadowed` (below) carries that `authMethod`. A code the runtime rejects, and a sign-in
  session that ends before the runtime reports anything, are `failed` too — the reason for a
  rejected code says to start again for a new address. So is a sign-in whose login shell
  ended without starting the runtime's program, whatever status it ended with and whatever
  the machine's sign-in already was (muster #836). `expired` is 15 minutes. The scratch
  session is ended in every case, and the service never runs the runtime's **sign-out**
  program.
- **The id-less `GET` never waits for a proof.** A live attempt is answered as it is;
  otherwise a result younger than 5 minutes; otherwise `proving` while one shared refresh
  runs, and the next read has that result. A refresh ends `signed-out` (nothing stored, and
  no proof run), `shadowed` with the `authMethod` that shadows the subscription — the answer
  on a machine that is signed in some other way, an operator-supplied token included: no
  proof run and no account — or `approved` with account and proof, or `failed`.

**`DELETE …/subscription` signs out.** What that does is the runtime's.

For `openai` it forgets the stored sign-in and answers `{provider, kind, removed}`. It is
idempotent, sessions already running keep the access token they hold until it lapses, and it
takes no `account` (`400 invalid`).

**For the terminal runtime (`anthropic`, #628) it revokes the login at the provider.** The
service runs the runtime's own sign-out for one account, in the context that account's
sessions run in. If the provider issued the login to several machines, **they all lose it**,
and nothing undoes that. Removing an account from a machine without revoking it is a
different action and not this route.

```
DELETE …/anthropic/subscription?confirmRevoke=true&account=_primary  →  200
{ "provider": "anthropic", "kind": "subscription", "removed": true, "state": "signed-out",
  "accountId": "_primary", "account": {"email": "…", "plan"?: "…"},
  "loginKind": "interactive", "revocation": "confirmed", "sessions": 2,
  "stillSignedInBy"?: ["CLAUDE_CODE_OAUTH_TOKEN"], "reason"?: "…" }
```

- **`confirmRevoke=true` is required.** Without it, `400 invalid`, `reason:
  "confirm-revoke-required"`, and nothing is run.
- **`account`** is an id from `GET …/accounts`. It may be left out only where the machine
  holds one account; otherwise `400 invalid`, `reason: "account-required"`. An id the machine
  does not hold is `404 not_found`, `reason: "account-unknown"`. The call never picks one.
- **`state` is the proof.** `signed-out` means the runtime then read nobody signed in **and**
  a throwaway run in the same context was refused. `failed` means the sign-in is still there
  (`removed: false`). `shadowed` means the subscription sign-in is gone and something else
  still signs the runtime in (`removed: true`). Nobody signed in to begin with is
  `removed: false`, `state: "signed-out"`, and nothing is run.
- **A proof that could not be made is not "signed out"**: `502 unreachable`, `reason:
  "outcome-unknown"`. The sign-out was run; read `GET …/accounts` before running it again.
- **`revocation`** is `confirmed` only when the runtime said so and said nothing else.
  `unconfirmed` means the machine may be signed out while the login still works until it is
  revoked at the provider; `reason` says so.
- **`loginKind`** is `interactive` (a sign-in a person approved) or `long-lived-token` (a
  token kept as the stored sign-in). It is `long-lived-token` only when the stored sign-in can
  be read and shows no way to renew itself; where it is kept somewhere the service does not
  read, it is `interactive`.
- **A token handed to sessions by their environment is not a stored sign-in.** The sign-out
  runs without it and never revokes it; `stillSignedInBy` names the variables the operator's
  `sessionEnv` hands a session that names no account, so such sessions are still signed in.
- A runtime that reads signed in some other way, such as a key helper or a cloud provider,
  is `409 conflict` and nothing is run.
- **No session is moved or closed**, and the call is not refused for one. `sessions` is how
  many live sessions were on the account just before; they run until the provider refuses
  them. It is absent when they could not be counted.
- **One at a time, and not beside a sign-in.** While a sign-in or an account add is pending,
  and while another sign-out or a remove of an account runs, the call is `409 conflict`, and so is starting a sign-in
  while a sign-out runs.
- On macOS a sign-out of an account other than the machine's own is `501 unsupported`,
  `reason: "unsafe_server_context"`, outside the Background context.
- The call answers when the proof is done, which can take some minutes, and a caller that
  goes away does not stop it.
- The runtime's own sign-out may also clear other sign-ins it keeps beside this one, such as
  those of connected tool servers.

#### Saved token files

Token files on the machine that belong to **no account**, listed and removed by digest. They
are behind the `credentials` grant and local, like the rest of this section; a `machine` query
naming another machine is `501 unsupported`. A runtime that keeps none answers `501`.

```
GET /v1/runtimes/{runtime}/saved-credentials  →  200
{ "machine": "…", "runtime": "…", "complete": true, "reason"?: "…",
  "credentials": [ { "digest": "c-0123456789ab", "kind": "long-lived-token", "copies": 1,
                     "modifiedAt": "…", "referencedBy"?: [{"variable": "…", "required": true}] } ] }

DELETE /v1/runtimes/{runtime}/saved-credentials/{digest}[?force=true]  →  200
{ "digest": "c-0123456789ab", "kind": "long-lived-token", "removed": true,
  "copiesRemoved": 1, "copiesLeft": 0, "revoked": false, "referencedBy"?: […], "reason"?: "…" }
```

- **Where the terminal runtime looks:** the files the operator's `sessionEnv` hands it
  `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN` or `CLAUDE_CODE_OAUTH_TOKEN` from, and the plain
  files directly beside them. A file beside them counts only when its whole content is one
  token of a shape the provider issues. A declared file is listed whatever its shape. The
  account folders, the default folder's sign-in and the service's state directory are never
  looked at, and the stores of other programs are not read.
- **Never a value, never a path.** `digest` is the name a session handed that token has its
  limits kept under. `kind` is `api-key`, `long-lived-token` or `auth-token`.
- **`complete: false`** means a place could not be read whole, so the list may be short. The
  bounds are 16 folders, 1000 names a folder and 4 KiB a file.
- **`DELETE` removes the local copies and revokes nothing** (`revoked` is always `false`). Each
  file is read and matched again just before it is removed; one that changed is kept and
  counted in `copiesLeft`.
- **A file `sessionEnv` points at** — for any variable and any runtime — is `409 conflict`,
  `reason: "credential-referenced"`, naming the variables, unless `force=true`. Removing a
  required one makes creates fail until a file is put there.
- **A configured path that is a link** is `409 conflict` even with `force`: removing the link
  would leave the token where it leads.
- An unknown digest is `404 not_found`; where not every place could be read, `502
  unreachable` instead, since the file may be in the part that was not.

An attempt's code is what signs this machine in to whichever account approves it, so
**reading an attempt needs the grant too**, not only starting one.

**The audit line** for every request on these routes — permitted, refused for the grant,
or refused by the driver — is
`audit: actor=… verb=credentials route=… target=<machine>/<runtime> provider=… kind=… action=link|unlink|login-start|login-current|login-status|login-code|sign-out outcome=…`.
It names what was done and to which provider and kind, and never a value, a code or an
attempt id. A revoking sign-out adds `account=<digest>` and, once known, `login=<loginKind>`
after `action`. The saved-file routes write `kind=… digest=… action=saved-list|saved-remove`
in place of the provider and kind, `-` where none was reached. None carries an address or a
path.

#### The accounts of a runtime

A machine can hold more than one account of one person for a runtime (muster #792). The
routes below list them, name the default one and add one. The shape is the same for every
runtime and names nothing of any one. A fourth removes one (muster #796).

| Method | Path | Grant | Does |
|---|---|---|---|
| `GET` | `/v1/runtimes/{runtime}/accounts` | `read` | The accounts this machine holds for the runtime |
| `PUT` | `/v1/runtimes/{runtime}/accounts/default` | `credentials` | Name the default account |
| `POST` | `/v1/runtimes/{runtime}/accounts/login` | `credentials` | Start adding an account, or answer the add already waiting (muster #794) |
| `GET` | `/v1/runtimes/{runtime}/accounts/login/{id}` | `credentials` | Where an add stands |
| `PUT` | `/v1/runtimes/{runtime}/accounts/login/{id}` | `credentials` | Hand the sign-in page's code to an add |
| `DELETE` | `/v1/runtimes/{runtime}/accounts/{id}` | `credentials` | Remove an account from this machine (muster #796) |

```
RuntimeAccounts {
  machine  : string
  runtime  : string
  accounts : RuntimeAccount[]     // empty when the runtime has no sign-in
}

RuntimeAccount {
  id        : string              // stable on this machine; opaque
  provider  : string              // the runtime's own id for the provider
  account?  : RuntimeCredentialAccount   // the address and plan as the runtime reports them
  state     : "ok" | "limited" | "sign-in-required" | "unknown"   // open on read
  resetsAt? : timestamp           // when a limited account's limit lifts, when the runtime said
  reason?   : string              // one sentence for a person; present unless state is "ok"
  default   : bool                // the default account for new sessions
  sessions? : number              // live sessions this service started on it; absent when unknown
  planLimits? : PlanLimits        // this account's plan figures and reset times (muster #793)
  seats?      : number            // muster #911: sign-ins held for it, where each open session needs its own
  seatsFree?  : number            // of those, how many a session could take now
  seatsSignInRequired? : number   // of those, how many a person has to sign in again
}

AccountDefault {
  id : string                     // the request body of the PUT, and its answer
}

AccountRemoval {                  // the answer of the DELETE (muster #796)
  id       : string
  removed  : bool
  default? : string               // the default account afterwards; absent when there is none
  stillSignedInBy? : string[]     // machine environment variables that still sign a session in
  reason?  : string               // what the remove could not take away
}
```

- **An address appears only here** and on the credentials view (#632): in no log line and in no
  event. This is why the list is an authenticated read and a session's own credential does not
  reach it.
- **`state`.** `limited` is the credential's usage-limit block (`QuotaBlock`, §3.6 of the
  abstraction); a `resetsAt` in the past means the service has not yet seen the account serve
  again. `sign-in-required` is a sign-in the service finds missing, or one the provider was seen
  to refuse. `unknown` is a sign-in the service could not read or cannot judge: it is not `ok`
  and not signed out. A client treats a state it does not know as not usable. The list is read from what the
  service already holds: it runs no program of the runtime and asks no provider, so a sign-in
  revoked elsewhere reads `ok` until a session is refused on it.
- **A refused account stays `sign-in-required` after a new sign-in until a session on it is
  served**: seen working, or answered in its record. The session that was refused leaving its
  screen into a turn ends it too. For an account folder, a new sign-in is read from that folder:
  from its sign-in file on Linux, and elsewhere from its state file, which the runtime also
  writes for other reasons.
- **`planLimits` is this account's own** (muster #793): the value a `credentials` row carries,
  with the same windows, `resetsAt` and `fetchedAt`. On the terminal runtime it is read from the
  sessions running on this account's sign-in: the machine's own, or an account folder's. A
  session handed a token reports for the token, so it speaks for no account here. Only figures
  stamped with the address the account is signed in to now are shown (and those the relay could
  not stamp). A session on an account folder started by a build before this one stamps its
  figures with the machine's own address for as long as it runs, so they are shown nowhere.
  Every row of the terminal runtime carries the field, saying `available: false` and why when
  there is no figure; a row without it comes from a build before this one. A runtime with one
  sign-in carries its `credentials` row's value.
- **A usage limit is the account's.** A block is kept under the credential whose session was
  refused, marks that account and its sessions alone, survives a restart, and ends only on
  evidence from that same credential.
- **`sessions`** counts the live sessions this service started on the account. A session handed
  a token and nothing else is bound to the token and counts on none. A session this service did
  not start is never guessed at. **Absent is not zero.** When the sessions cannot be listed the
  whole request fails (`unreachable`); it never answers with counts of zero.
- **At most one account is the default.** A client does not assume that one is, or that the
  machine's own sign-in (`_primary`) is listed: removing accounts (muster #796) may leave a
  machine with neither, and a machine with no default refuses a create that names no account. The terminal runtime marks the machine's own sign-in until another is
  named, and marks none when the named one is no longer held. Naming the default writes one record
  and touches no running session. **A create that names no account starts on it** (§3.3,
  muster #795), and is refused when it is no longer held.
- **A runtime with one sign-in** lists it, built from its `credentials` rows: the subscription
  sign-in only (a key is not an account), `default` when it is the only one, no `sessions`.
  Naming its default answers `501 unsupported`. A runtime that reports no `credentials` at all
  answers `501 unsupported` to the list too: saying nothing is not "none held".
- **The terminal runtime** lists the machine's own sign-in first, then one account per account
  folder. A folder nobody has signed in to is listed `sign-in-required`, without an address. The
  machine's own sign-in with no account named reads `unknown`, not signed out: a session may be
  signed in by a token in its environment.
- **Local only**, like the credentials routes. A request whose `machine` query names another
  machine is refused `501 unsupported`, and nothing is relayed to a peer.
- **The `PUT` refuses** a body that is not one JSON object `{"id": "<id>"}` with a non-empty
  id, no other field and nothing after it, or that is over 8 KiB, with `400 invalid`; an id this
  machine holds no account under is `404 not_found`. Neither changes the default.
- **The audit line** of the `PUT`:
  `audit: actor=… verb=credentials route=… target=<machine>/<runtime> account=<digest> action=default-account outcome=…`.
  `account` is the account's opaque credential digest (`-` when none was reached), never its
  address.

The `credentials` rows of `GET /v1/runtimes` keep their shape; on the terminal runtime they
now include the account folders' accounts (muster #793).

**Removing an account** (muster #796) deletes what this machine stores of it: the stored
sign-in and the account's folder. **Nothing is revoked at the provider** and no sign-out is run,
so the same account keeps working on other machines. Revoking is the sign-out of §3.1.3, a
separate action with its own confirmation.

```
DELETE …/accounts/{id}[?newDefault=<id> | ?noDefault=true]  →  200  AccountRemoval
```

| the call | the answer |
|---|---|
| no session is bound to the account | `200`; it is gone from the list, and a create naming it is `400 invalid`, `account-unknown` |
| a session is bound to it | `409 conflict`, `reason: "account-in-use"`; `error.sessions` lists them. Nothing is removed and no session is moved or closed |
| a create or another remove is under way on it, or a sign-in, add or sign-out that could touch it | `409 conflict`, `retryable: true` |
| it is the default, and neither parameter is given | `400 invalid`, `reason: "new-default-required"` |
| `newDefault` is not another account the machine holds | `400 invalid`, `reason: "account-unknown"` |
| it is not the default, and a parameter is given; or both are | `400 invalid` |
| the machine holds no account with that id | `404 not_found`, `reason: "account-unknown"` |

- **The default is decided by the caller.** Removing the default account takes `newDefault` or
  `noDefault=true`. With `noDefault` the machine has no default until one is named: a create that
  names no account is `409 conflict`, `default-account-gone`, and nothing picks one for it.
- **Bound** means a live session the list counts on the account, a create on it whose outcome is
  not known, and, on a running paced relaunch (§3.5), a session closed, or with a close nobody has
  answered, and not yet started again. A
  closed conversation that could be resumed does not block: resuming it on a removed account is
  refused. A session this service did not start is not seen.
- **No other account's sign-in is read or written.** Links in an account folder are removed, never
  followed: the history and settings it shares with other accounts stay.
- **The terminal runtime's `_primary`** is removable only on Linux, where its sign-in is a file:
  that file alone is deleted, and the runtime's configuration folder and state file stay.
  `_primary` is then not listed until a sign-in file is there again. Where the system can keep the
  sign-in in its own store (macOS) the call is `501 unsupported`. `stillSignedInBy` names the
  variables of the machine's `sessionEnv` that still sign in a session naming no account.
- **An account folder on macOS:** the system's own store is not read or changed. A folder that
  held no sign-in file says so in `reason`.
- **The Codex runtime** removes every seat of the account. A seat held by a session refuses the
  remove, and so does a sign-in in progress; a seat kept back after its session
  (`409`, `retryable: true`) is waited for.
- **The audit line**, one for each call:
  `audit: actor=… verb=credentials route=DELETE /v1/runtimes/{runtime}/accounts/{id} target=<machine>/<runtime> account=<digest> action=remove-account outcome=…`.
  `account` is `-` when no account was found, never the address.

**Adding an account** (muster #794) is the runtime's own sign-in, run for a new account in the
sessions' context. Nothing of the machine's own sign-in is read or written by it.

```
POST …/accounts/login  →  200     (no body)
{ "id": "…", "state": "pending", "needsCode": true, "url": "https://…", "expiresAt": "…" }

PUT  …/accounts/login/{id}  →  200   {"code": "…"}

GET  …/accounts/login/{id}  →  200
{ "id": "…", "state": "pending" | "proving" | "approved" | "expired" | "failed",
  "needsCode"?, "url"?, "expiresAt"?, "account"?: {"email": "…", "plan"?}, "reason"?,
  "proof"?: {"state": "passed" | "failed", "reason"?, "at"?},
  "accountId"?: "…" }              // only on approved: the id in the account list
```

The attempt behaves as the runtime's sign-in of §3.1.3 does: the same code rules, the same
`400`, `404` and `409` on the `PUT`, one attempt pending at a time (a second `POST` returns
it), `expired` after 15 minutes. It is a separate attempt: the credentials routes neither
answer for it nor are changed by it. It differs in this:

- **An account is listed only once it is proved.** It is in the list after `approved`, never
  before: not while the attempt is pending or proving, and not after a restart, which forgets
  the attempt (`404 not_found`) and removes what it left.
- **An abandoned or failed add leaves nothing** — no account, no folder, no session. `reason`
  says why, and names no address. The proof needs an answer from the model, so an account at its
  usage limit is expected to fail it.
- **An address the machine already holds renews that account.** `accountId` is its existing id;
  its default mark and the sessions on it stay, and no session is moved. Two organisations
  under one address are one account.
- **The machine's own address is refused** (`failed`): renewing the machine's own sign-in is
  the credentials sign-in's job.
- **`POST` is refused before it starts anything**: `409 conflict` for a variable or a setting
  that would shadow a subscription sign-in, as in §3.1.3; `501 unsupported` for a runtime
  that adds no account, and, on macOS, when the sign-in would run outside the Background
  context (`reason: "unsafe_server_context"`), where it could be stored in the system's
  keychain. The operator's override of that guard does not apply to an add. A context or a
  status that cannot be read is a retryable `unreachable`.
- **The Codex runtime differs** (muster #911), because each of its sessions needs a sign-in of
  its own, a seat:
  - The attempt carries `code` and `needsCode` is absent: the person types that code on the page
    at `url`, and the `PUT` answers `409 conflict`. The account must allow device-code sign-in,
    which is off by default.
  - **An account is listed without a model turn**: `approved` means Codex named the account. So
    an account at its usage limit can be added.
  - **Signing in an address the machine already holds adds a seat to that account**; it renews
    nothing. The seat counts above are present on its rows only.
  - The first account signed in is the default. There is no machine's own sign-in to refuse.
  - The routes also work while the runtime's row reads `unavailable` for want of a guard or of a
    sandbox this machine can enforce. On another system, or with a server package that cannot be used,
    they answer `501 unsupported`, `reason: "runtime-unavailable"`, saying why.
- **Local only**, as above.
- **The audit lines.** Each request writes
  `… account=- action=account-login-start|account-login-status|account-login-code outcome=…`,
  with no attempt id, code or address. An account added or renewed writes one line more,
  naming who started the add:
  `audit: actor=… verb=credentials route=POST /v1/runtimes/{runtime}/accounts/login target=<machine>/<runtime> account=<digest> action=add-account outcome=performed`.

### 3.1.4 The metrics endpoint

The service times every route it serves and its own internal loops, per caller,
and reports the last hour and the last day. It needs the **`read`** grant (§5)
and is local: the path names no machine, so it is never relayed and always
reports the process that was addressed. Every figure resets on a restart.

```
GET /v1/metrics[?format=json|prometheus]
→ 200 <JSON by default; Prometheus text with ?format=prometheus or Accept: text/plain>
→ 400 invalid      — `format` is anything but `json` or `prometheus`
→ 401 unauthorized — no credential, or the principal lacks `read`
```

The fields — `rows`, `process`, `engines`, the two windows, how `p50`/`p95` are
read, the closed set of reasons a pane pass is filed under and the `panes` figure
those rows carry — are defined in [`metrics.md`](../metrics.md); this
specification repeats none of them.

### 3.1.5 The tool server check (muster #1040)

A client about to move an agent to a machine asks whether the tool servers the
agent definition names are available on a runtime there and can be reached,
**without starting a session or any process**:

```
POST /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check
{ "agentSpec": { "name": "reviewer", "access": "ask",
                 "mcpServers": ["docs", "search", "wiki", "cards"] },
  "permissionMode": "default", "posture": {}, "sandbox": {} }
→ 200 { "machine": "...", "runtime": "...", "checkedAt": "...",
        "servers": [ { "name": "docs",
                       "available": { "state": "yes" },
                       "reachable": { "state": "yes", "evidence": "program-found", "checkedAt": "..." } },
                     { "name": "search",
                       "available": { "state": "yes" },
                       "reachable": { "state": "no", "reason": "cannot-connect", "checkedAt": "..." } },
                     { "name": "wiki",
                       "available": { "state": "no", "reason": "not-configured" },
                       "reachable": { "state": "not-known", "reason": "not-available" } } ] }
→ 400 invalid      — malformed or unknown field, missing agentSpec or mcpServers, or the create's own request refusal
→ 413 invalid      — body over 1 MiB
→ 401 unauthorized — no credential, or the principal lacks `read`
→ 404 not_found    — unknown machine or runtime
```

It needs only the **`read`** grant (§5), like `POST /v1/posture/dry-run`: it
changes nothing, starts no process, and picks no address for the caller. The
only work it adds beyond a read of `GET /v1/runtimes` is a bounded,
credential-less request to a server the operator already configured.

**Request.** The body holds `agentSpec`, `permissionMode`, `posture` and
`sandbox`, and no other field: a field this endpoint does not define — `marker`,
`sleepAfter`, `handler` included — is `400`, never ignored. `agentSpec` is
required, `agentSpec.name` is required, and `agentSpec.mcpServers` must name at
least one server. Each shape check a create runs against these fields — the
permission mode, the definition's shape, the posture/sandbox combination — runs
here in the create's order and answers with the create's own `400` message.
Only then is the definition trimmed to `name`, `access`, `mcpServers` and
`plugins`: no prompt, instructions, knowledge, model or other field is judged or
forwarded to a peer.

**Answer.** One row per requested name, in request order, every requested name
present. Each of `available` (would a create accept this server on this runtime)
and `reachable` (can it be reached now) is a `ToolServerJudgement`:

```
{ "state": "yes" | "no" | "not-known",
  "reason": "<fixed code>",          // present unless state is yes
  "evidence": "answered" | "program-found",  // only on reachable: yes
  "checkedAt": "<rfc3339>" }         // reachable only; omitted on machine-* rows
```

`state` is a string, so **not known can never be read as `false`** — §5.2 and
§5.7. `reason` is a fixed code; no credential, URL, command, header or error
text appears anywhere in an answer. `evidence` says what a `reachable: yes`
rests on: `answered` (a remote server answered a request) or `program-found` (a
local server's program exists as a regular executable file; it was not started).
A row whose `available` is `not-known` never knows more about `reachable`: that
field reads `not-available` or the same not-known reason. The top-level
`checkedAt` is how old the whole answer is, and is **absent when the owning
machine did not answer** (any `machine-*` reason).

The closed sets of reasons (exact spellings in [`../api.md`](../api.md)):

| Field | State | Reasons |
|---|---|---|
| `available` | `no` | `not-configured`, `outside-selector`, `runtime-takes-none` |
| `available` | `not-known` | `runtime-unavailable`, `runtime-cannot-tell`, `create-refused`, `depends-on-marker`, the four `machine-*` codes |
| `reachable` | `no` | `cannot-connect`, `server-unavailable`, `program-missing`, `program-not-executable`, `credential-missing`, `network-closed` |
| `reachable` | `not-known` | `not-available`, `timed-out`, `unclear-answer`, `check-not-made`, `credential-depends-on-folder`, any `available` not-known reason |
| either | any | `other`: a reason a newer peer sent that this build does not know |

The `machine-*` codes are `machine-unreachable`, `machine-predates-check`,
`machine-refused` and `machine-answer-unusable`.

**The create stays the authority.** The check builds, per marker candidate, the
session a create would build for this request — the operator's `createPolicy`
access rule, `posture` lowering and sandbox policy — and asks the runtime's own
decision, mirroring the create rather than copying its refusal text:

- `not-configured` / `outside-selector`: the server is not defined on the
  machine, or its `appliesTo` selector does not include this session.
- `runtime-takes-none`: the runtime does not declare `supportsAgentSpec` or
  does not translate a part the definition uses — the create is certain to
  refuse.
- `runtime-cannot-tell`: the runtime declares that it translates definitions,
  but this build cannot check tool servers for it.
- `runtime-unavailable`: the runtime is enabled but down, starting, retrying, or
  its kept host answer is that it cannot confine.
- `create-refused`: the create would refuse the session (its posture, sandbox
  policy, a missing plugin, a name the runtime will not accept, and so on); the
  check starts nothing, so it reports `not-known` rather than the refusal text.
- `depends-on-marker`: availability differs between the candidate markers the
  request does not pin down (a marker no request field names), because a tool
  server selector, session-env entry or policy rule is marker-scoped. The marker
  is part of the session's name; a client that wants a definite answer sends the
  marker as part of the create's name and checks that name.

Only when every candidate is refused as `invalid` does the route answer `400`
with the create's own error; a refused candidate beside an allowed one
contributes `create-refused` rows, and when every candidate is refused (not all
of them `invalid`) every row reads `create-refused`. Each server is checked once
and its answer merged across candidates; a field all candidates agree on keeps
that answer, and one they disagree on becomes `not-known` with
`depends-on-marker` (when availability differs, reachability also reads
`depends-on-marker`, even where its answers agree).

**Reachability rules.**

- A **local** server is looked at, never started: `program-found` means its
  program exists as a regular executable file; `program-missing` or
  `program-not-executable` say it does not.
- A **remote** server gets one `GET` to its configured URL **without
  credentials**, on the driver's own context with its own transport (no proxy,
  no keep-alive reuse, redirects not followed, TLS verification on). A 2xx, or a
  4xx other than 404/407/408/410 (including **401**, a wrong credential shows
  only at the create), is `yes` with `answered`. 502/503/504 are
  `server-unavailable`; a refused connection, no route, an unknown name or the
  network down are `cannot-connect`; a timeout is `timed-out` (never a negative
  answer — late is not failed); a redirect, 404, 407, 408, 410, another 5xx, a
  TLS or malformed-HTTP failure is `unclear-answer`.
- `credential-missing`: a referenced `{env:…}` value is not supplied to this
  session; no request is made. `credential-depends-on-folder`: only a
  `sessionEnv` entry scoped by a folder could supply it, and the check accepts no
  `cwd` (accepting one would let a `read` caller learn which folders exist).
- `network-closed`: the session's sandbox would close the network (from the
  request or the operator's policy), so a remote server cannot be reached.
- `check-not-made`: the check could not be made now — a proxy variable in the
  session's environment (the check has no proxy, as sessions do not inherit
  one), no free slot, or a cached answer too old to serve.
- `not-available`: reachability of a server whose availability is already
  `not-known`.

Remote answers are cached per server name for 30 seconds; one check is in
flight per server and at most four run at once on a driver. An outbound check
may run for 10 seconds on its own context; the request waits for the shorter of
5 seconds and 90% of its own deadline, and a late answer serves the next ask.
`Shutdown` cancels checks in flight. A check sends no credential, logs no URL or
value, and names no server the caller did not name.

**Peers.** A runtime that resolves to a peer is forwarded only the trimmed
request, with the peer judged by the `read` grant it gives the relaying
machine. The peer's answer is read with a 64 KiB limit and rebuilt from the
request: machine, runtime and names come from the request; states and evidence
must be in the closed sets and times must parse; an unknown reason with a valid
state becomes `other`; a missing, repeated or contradictory row, an oversized or
malformed body, or any other error is `machine-answer-unusable`. A peer that
does not answer at all is `machine-unreachable`; a peer whose build predates
this route is `machine-predates-check`; a peer that refuses the relaying
credential is `machine-refused`; a peer's `404` that is not a missing route is
this service's own `404` (`"unknown runtime"`). A relayed call's default
deadline is 3 seconds.

**What the check does not promise.** It covers the named servers only, and only
the availability and reachability those rules can see. A create can still fail
for another reason: another applicable server the operator's selector gives the
session that it cannot be given; on Codex a named server with a short credential
or a program outside the session's folders; a definition named like a built-in
or operator agent (`plan`, `build`); a plugin that is not configured; under a
required sandbox policy, `knowledge.home` outside the allowed folders (the check
drops `knowledge`); or any refusal unrelated to tool servers. A local program
that exists but exits at once, or cannot run inside the session's sandbox, reads
`program-found` and `yes`; only the create sees that. A host that silently drops
packets reads `timed-out`, never `no`. A kept host answer can be old: a host
that stopped confining since it was last looked at reads as before until a
create looks again, as `GET /v1/runtimes` does. **On Codex `reachable` is not
measured at all**: it reads `not-known` with `runtime-cannot-tell` (or
`not-available` when availability is not `yes`), because Codex makes no
start-less probe of its servers.

### 3.2 Sessions

```
GET /v1/sessions?scope=fleet|local&machine=&status=&agent=&cwdPrefix=&label=key:value&detail=summary|list|full
→ 200 Collection<Session>
```

Returns the envelope of §9 — `items`, `sources`, `complete` — never a bare
array. An unreachable machine appears in `sources` with `status: "unreachable"`;
it never contributes silence to `items`.

**`scope` defaults to `fleet` for clients and MUST be `local` for proxied
calls** (§13.1). A service querying a peer always asks `scope=local`; a peer
receiving `scope=local` answers for itself and never forwards. This is what
keeps fan-out one hop deep, and it is the only thing preventing two
mutually-configured peers from querying each other forever.

**The default is a default for a principal, not a promise to every caller.** A
principal configured `"scope": "local"` (§5, muster #395) is answered as if it
had asked `scope=local`, whatever it asked and whether it asked at all: the
`scope` it sends is validated (`400` when malformed) and then ignored in favour
of `local`. The same holds for `GET /v1/sessions/closed`, `GET
/v1/sessions/watch` and `GET /v1/events`. A fleet-scoped read is clamped rather
than refused because it is what a client that never set `scope` sent; a path
naming another machine is refused (§5).

A `scope=local` response carries exactly one `SourceStatus`. The proxying
service **adopts** that record rather than synthesizing a fresh one (§13.2) — a
peer that answers promptly while reporting itself `degraded` must not be
relayed as `ok`.

**A runtime that is enabled and still being retried (§3.1, muster #300) makes
the list say so.** Such a runtime has no driver, so no driver listed it — and a
runtime that persists its sessions has them on disk the whole time. The list
therefore carries one more source for this machine, `status: "degraded"`, per
runtime in that state, whose `error` names the runtime, its `cause` and the
same `reason` sentence `GET /v1/runtimes` gives. Its sessions are absent from
`items`; the source is how a reader knows, and `complete` is `false` for as
long as it is there — "could not list this runtime yet" is a different fact
from "has no sessions" (§5.7). The source disappears when the runtime
registers, with no restart. A runtime whose cause is not retried (not
installed, not executable, a refused configuration) is **not** reported here:
nothing is on its way, and a source that stays degraded for ever would stop
`complete` meaning anything on a machine that merely has a runtime enabled it
does not have. That runtime is on `GET /v1/runtimes` and `GET /v1/health` with
its cause. With no registered driver at all, the service's own `ok` source
(*"nothing here"*) is withheld while a runtime is pending: the one source is
the degraded one.

**`machine=` keeps only the sessions of that machine, and reads no other**
(muster #574). It names this machine or, for a fleet read, one of its
configured peers; naming a machine the read cannot reach — one nobody
configured, or a peer under `scope=local`, which never reads one — is `404
not_found`, as it is on a path (§3.3). The point is the read it saves, not the
rows it hides: a machine that was not named is not asked, so it contributes no
source to `sources` and the answer's `complete` says nothing about it. A
fleet read naming this machine therefore asks no peer at all. It composes with
the other filters by AND. An empty `machine` narrows nothing.

**`detail=summary` leaves out what a list that is only drawn does not use**
(muster #574): every `evidence` sentence, wherever a row carries one (the
state's, and each record's — a pin, an identity assertion, a delivery lane, a
resume outcome, …), and `attach`, whose two argv arrays are repeated per
session. Every other field of the row, and the envelope, are as in the full
answer; a `label` keyed `evidence` is the caller's and stays. `detail=full`, or
no `detail`, is the whole row — the default, so a client that reads `evidence`
or `attach` from the list is not broken by this existing. The single-session
read (§3.3) is always the whole record.

**`detail=list` leaves out what `summary` does, and `state.usage.lastTurn`**
(muster #608), the spend figures of the most recent completed turn. The rest of
`state.usage` stays under the same names — the cumulative figures,
`credential`, `source`, `asOf` and `context` (with `"window": null` where the
size is not known) — so it decodes as the same object. `state.lastTurn`, how
the last turn ended, is another field and stays. An absent `usage.lastTurn` in
a `list` row therefore says nothing about whether a turn has completed; a
client that needs that reads the session (§3.3), `summary` or `full`. `list` is
a value of its own, not a change to `summary`, which promises every other field.

The three shapes have their own validators (below). Any other value is `400
invalid`, which is also what a service that predates `list` answers to it, so a
client that talks to mixed versions falls back to `summary` (a service that
predates both ignores `detail` and answers in full). `detail` shapes this
listing only, and the service that answers applies it: a peer is not sent it,
and `/v1/sessions/watch` and `/v1/events` are unaffected. A client that needs
less than this still pays for the rest of a row: the usage totals,
`state.sandbox` and the conversation, identity and delivery records are the
largest of what stays.

**`label=key:value` keeps only sessions carrying that pair** (muster
#153). Repeatable, and every pair must match; exact on key and value; the split
is on the first `:`, which a key may not contain. A pair with no `:`, an invalid
key, or one key named twice with different values is `400 invalid` — the last
because it could never match anything. A proxying service forwards the filter
so each peer narrows its own answer, **and applies it again** to what comes
back. A peer on a build that predates labels ignores the parameter and returns
every session it has, none carrying `labels`: the proxying service **must**
report that source `degraded` with no items, never count its sessions as
matches and never report it as an empty `ok` — "could not answer this
question" is a different fact from "has no such session" (§5.7). The fleet
answer is therefore `complete: false` whenever any machine could not apply the
filter, exactly as when it could not be reached.

**`agent=name` keeps only sessions whose `agent` is that value** (muster
#301). `agent` on a session is the persona its runtime was started with, read
back from the runtime's own process — so it holds for a session this service did
not create and for one far older than its create record, and the filter matches
the same value. A session whose runtime was started without an agent omits the
field (it is never an empty string) and matches no `agent=` filter. Whether a
machine can report it at all is `reportsAgent` in `/v1/runtimes`; on a machine
that cannot, `agent=` matches nothing however many sessions run that persona,
and an unreached peer reports the flag `assumed`. When a machine that can report
it fails to read it for one listing, that source is `degraded` and the fleet
answer `complete: false` — an empty `agent=` result then means "could not say",
never "none".

**The envelope may also carry `feed`, and that is how a snapshot becomes a
mirror:**

```json
{ "items": [...], "sources": [...], "complete": true,
  "feed": { "cursor": 12904, "epoch": "..." } }
```

`feed` is where this snapshot sits in the event sequence (§4). A client lists
once, then watches from that cursor, and never polls again.

The cursor is read **before** the enumeration begins, deliberately. A snapshot
may therefore already contain changes newer than the cursor it carries, and
replaying from that cursor re-applies them. That overlap is the point: applying
an event twice to a mirror keyed by session id changes nothing, while missing
one leaves a mirror that is wrong permanently and cannot tell. The design
produces the recoverable failure, the same way §7.3 insists a gap be announced
rather than skipped.

**`feed` is ABSENT when the cursor is not a resume point**, and absent is a real
answer (§5.7), not zero. A service advances its sequence only while it is
actually observing a driver; with nothing subscribed the cursor is frozen while
the fleet keeps moving, so a number handed out then would look resumable and
would silently skip everything before the first subscription. A client that
finds no `feed` has its ordering backwards: **watch first, list second.**

**The list carries a validator when the service can keep its answer current**
(muster #464).

```
GET /v1/sessions?...                          If-None-Match: "<validator>"
→ 200 Collection<Session>   ETag: "<validator>"
→ 304                       ETag: "<validator>"      (no body)
```

A response MAY carry a strong `ETag`. It is opaque — send it back, do not read
it — and it names one built answer to one question: the scope and the filter are
part of it, so a request with another `status`, `agent`, `cwdPrefix` or `label`
set has another validator — as has one with another `machine` or `detail` — and
one question's validator never matches another's.
A request whose `If-None-Match` names the **current** validator is answered `304
Not Modified` with the `ETag` and no body, and the service does not enumerate
its drivers to say so. The header may be a list (`"a", "b"`), `*` matches any
current answer, and a `W/` prefix is ignored — the weak comparison RFC 9110
§13.1.2 prescribes for this header. A validator that is not current is not an
error: the answer is a `200` with the body and the new validator. Both carry
`Cache-Control: private, no-cache` (a stored copy must be revalidated before it
is used) and `Vary: Authorization` (a principal pinned to this machine is
answered locally for the same URL, see above).

**What a validator promises:** that nothing this service can observe has changed
since the body was built, and that the fields nothing observes are at most five
seconds old. The service keeps its last answer for each question and drops it
when any of these happens:

- an event is stamped into the sequence of §4 — any event, for any session;
- a request that creates, changes or ends a session is admitted: the answer is
  dropped before that request's response can be read, so a client that closes a
  session and then lists is never told it is still there, whether or not the
  driver's own event has arrived yet;
- a runtime registers, or the retry state of one that has not registered
  changes (§3.1, #300);
- a peer is configured or removed;
- this service's watch of its own machine starts, stops, or loses a driver's
  subscription;
- five seconds have passed.

The five seconds are not decoration. Some fields of a row change without an
event — a driver reports a state change only when it is material, and
`conversation`, `model` and the like are read when the listing is built — so a
kept answer can be up to five seconds behind in exactly those. `observedAt` in
`sources` is when it was built. A client that needs the changes themselves, not
a recent list, should build a mirror (§4.1) rather than poll with a validator.

**When there is no validator.** The `ETag` is absent, and the read is exactly
what it was before validators existed — every driver enumerated, every row
built — when:

- **nothing is watching this service.** Its sequence is frozen while the world
  moves (the reason `feed` is absent, above), so it has no way to know that an
  answer is unchanged. A client that wants validators from a service it does not
  otherwise watch has to watch it (§4.1);
- **the watch does not cover every local runtime**: it is narrowed to named
  sessions, or a driver's subscription is down, unsupported or not yet attached
  (a runtime that registers while the watch runs is subscribed at once, §4, and is
  read without a validator only until that subscription is up);
- **a driver that was asked did not answer `ok`**, including one the caller's
  `Fleet-Deadline-Ms` cost it. Only a clean answer is kept; a later reader never
  inherits a degraded one;
- **`scope=fleet` and at least one peer is configured.** A peer is asked
  afresh each time, on the caller's behalf (under one shared token, with the
  caller's own credential; session-abstraction.md §13), so one kept answer is
  not shared between callers, and this service hears a peer's changes only while
  a fleet-scoped watcher exists, so it could not promise that the validator moves
  when a peer's row does. With no peer configured a fleet read **is** the local
  read, and carries the same validator as `scope=local`.

An answer that has a validator always carries `feed` as well, and a `304` means
the `feed` the client already holds is still the current position: nothing has
been stamped since. `GET /v1/health` reports `listSnapshot` — reads answered
from a kept answer, answers built, and reads that could not use one — counted
since start, so a deployment can read its own hit rate.

#### Closed sessions

```
GET /v1/sessions/closed?scope=fleet|local&since=<RFC3339>&before=<RFC3339>&limit=<n>&label=key:value
→ 200 Collection<ClosedSession>
```

A service keeps **one record per local session that ended**, for a configured
retention period, across restarts (muster #179). It is deliberately not a
persisted event window: the record carries only the metadata the live record
already carried as last seen (`machine`, `id`, `name`, `runtime`, `cwd`,
`startedAt`, `agent` when a sighting reported one, `account` when the session was bound to one
(muster #795), `model`, `effort`,
`modelObserved`, `openedBy` and `parent` when known (session-abstraction.md
§2.12a), `labels` as of the last sighting, and `conversation` when it
was known), never content, plus
`lastSeenAt`, `closedAt`, `closedBy`, `evidence`, `usage` when the runtime reported
any (#485, below), and — only for `closedBy: "exit"` — `exit` (#235, below).

`closedBy` separates observation from inference (session-abstraction.md §5.2):

- `close` — a close through this service was accepted by the driver;
  `closedAt` is that moment. Withdrawn if a later read finds the same session
  (same id and `startedAt`) still running.
- `absent` — the session was missing from a **complete, unfiltered** read of
  its runtime, or its id now names a session with a different `startedAt`
  (§5.4). `closedAt` is when the absence was observed; the end lies after
  `lastSeenAt`. A filtered or partial read never ends anything (§5.7).
  Withdrawn like a `close` if the same session is found running again, which
  then has what it was asked and who opened it, as before.
- `exit` — a driver capable of it (an `ExitReporter`) captured the session's
  own process exit — status and last screen — before removing the session,
  and reported it in the same pass (#235). `closedAt` is exact, like `close`:
  it is the moment the driver captured the pane, not an upper bound inferred
  from a later listing. The record carries `exit: {status, at, screenPath}`:
  `status` is the process's own exit status; `screenPath` names a file kept
  on that machine's own disk holding the pane's last lines — never the text
  itself, which this route never serves (pane text can hold anything the
  runtime printed, and putting it on the API is a data-exposure surface this
  route deliberately does not open). `exit` is absent for every other
  `closedBy`.

**What it was doing, and how it came to end (muster #993).** A record also
carries, each **absent when not known** and from a service that predates it —
absent never means idle, false or "a person":

```
LastState {
  status : SessionStatus   // as last read; never `unknown` or `dead`
  at     : Timestamp       // when it was read
}

ClosedFor {
  kind     : "person" | "session" | "service" | "channel" | "unknown"
  id?      : string        // the person, the session, or the principal
  issuer?  : string        // a person only
  machine? : MachineId     // where that session is, or where the call entered
  reason?  : string        // the close's own label
}
```

- `lastState` (`LastState`) is the last status the service read of the run: from
  a listing, a state frame of a driver's stream, or its own closer's read.
  `unknown` and `dead` replace nothing. A service **must** read each local
  runtime often enough that the state it keeps across a restart is at most about
  a minute old, whether or not anyone is listing or subscribed, and **must not**
  write once per state change. A runtime that cannot be read keeps its states,
  and `at` says how old they are.
- `foundAtStart` (boolean) is `true` when the service learned the end of a
  session it held from before it started and never saw alive since. A record
  this build writes otherwise carries `false`. While a service is stopping it
  **must not** end a session by its absence or take a new state: what is gone by
  then is the next start's finding.
- `closedFor` (`ClosedFor`) is on a `closedBy: "close"` record only. `kind`,
  `id`, `issuer` and `machine` are decided by the close request with the rule
  `openedBy` has for a create (session-abstraction.md §2.12a). The service's own
  closer records `service` `muster` with `reason` `done` or `idle-lease`; a paced
  relaunch records whoever started the run, with `reason` `relaunch`.

`usage` (muster #485) is what the session had spent when it ended, as its runtime
reported it — the figures `state.usage` carries while it lives, read once more at the
end and kept, because the runtime's own record of them goes with the session's
directory when it closes:
`{"input":311,"output":42,"cacheRead":3013,"cacheWrite":60,"reasoning":12,"cost":0.76,
"credential":"subscription","provider":"…","model":"…","source":"observed","asOf":"…"}`.
The figures are the **sum over every request**, never the last one's; `reasoning` and
`cost` are present only when the runtime reports them, and nothing is priced here.
Each of the four sums is absent when the runtime did not report it, never zero (#891).
`provider` and `model` are those of the newest request that reported usage — a session
that changed model part-way has earlier spend on others, and the figures are not split
by model. `asOf` is the moment of the runtime's own newest entry counted, not the time
the session ended. The session's start and end are the record's own `startedAt` and
`closedAt`, with the exactness `closedBy` gives. Figures only, never content.
**Absent means no figure was read, never zero**: a driver that reports none, a session
that ended before any request was recorded, or one whose process was already gone and
whose usage had not been read since the service started. It is kept with the record
for the same retention period and survives a restart of the service. A peer built
before the field sends no key, and a relay passes the record through untouched.

A session missing under its old id while exactly one newly-seen session of the
same runtime carries its `startedAt` is a **rename**, not an end; with more than
one such candidate nothing is carried and the old id is recorded as ended —
guessing would attribute one session's history to another. This inference is for
an old-shape session whose id moved with its name, as every session does today.
An old-shape session is one made with the
fixed-id setting off (muster #870, #873); a fixed-id session keeps its id across a
rename, so a missing id is an end and nothing is carried. It is also how a build
that predates the setting is reconciled — the forward build re-attaches the fixed
id to the session it finds by the id stored on the multiplexer session itself
(never by its name) and in the service's own state, never by `startedAt` (§5.4),
rather than reading the moved name as a new session. Either copy alone is enough
and the missing copy is written again; only two copies that name different ids are
a disagreement, and then the session is reconciled `unknown`; a live session with
neither copy is adopted like any session the service did not start and gets an id
under #873.

Records older than the retention period are neither returned nor kept. `since`
keeps records with `closedAt` at or after it; a malformed value is
`400 invalid`. `scope` has the live list's meaning and the same one-hop rule
(§13.1). A peer whose router has no such route says so (§2); the
proxying service **must** report that source `degraded` with no items, never as
an `ok` peer with nothing closed.

**`label=key:value` keeps only records carrying that pair** (muster #613), with
the live list's semantics exactly: repeatable, every pair must match, exact on
key and value, split on the first `:` which a key may not contain, and a pair
with no `:`, an invalid key, or one key named twice with different values is
`400 invalid`. The record carries `labels` as of its last sighting, written
always as an object — `{}` when the session carried none — so an absent key
stays reserved for a service built before the field. A proxying service forwards
the filter so each peer narrows its own answer, **and applies it again** to what
comes back. A peer on a build that predates closed-session labels ignores the
parameter and returns every record it has, none carrying `labels`: the proxying
service **must** report that source `degraded` with no items, never count its
records as matches and never report it as an empty `ok` (§5.7). The fleet answer
is therefore `complete: false` whenever any machine could not apply the filter.

**A record's `labels` are what the session carried at its last sighting**, not a
live value. A session that ended while the service was down is recorded with the
labels from the last listing that saw it; a `POST …/labels` accepted after that
sighting reaches the record the next time the service reads the session, or — for
a session that then ends without another listing — is folded into the record as
it is written. A record for a session this service never sighted has no labels
and reads `{}`, which is the truth: nothing was ever known.

**A bounded read: `limit` and `before`** (muster #482). The list is newest first,
and a first read that needs only the latest records asks for them:

- `limit=<n>` keeps the newest `n` records. It is a positive integer; `0`, a
  negative number or anything else is `400 invalid`. It is not capped: the
  retention period already bounds the list.
- `before=<RFC 3339>` keeps records with `closedAt` **strictly before** it, the
  mirror of `since` (which is at or after it). Fractional seconds are accepted
  and are significant: a client continues from the `closedAt` of the last row
  exactly as the response printed it.
- The two combine, and either may be sent with `since` or alone. A call that
  names neither is answered exactly as it was before they existed.

To read the next page, send `before=<closedAt of the last row>` with the same
`limit`. A page that holds fewer than `limit` rows is the last one; a page with
`limit` or more may be followed by another, which is empty when the list ended
exactly there. No field of a row is removed or shortened, and the envelope
carries no new field — the cursor is a value the rows already carry.

**A page never splits records that closed at one instant.** Records are ordered
`closedAt` descending, then `id`, then `machine`, then `runtime`, so the same
read gives the same order. When `limit` falls inside a run of records sharing
one `closedAt`, the whole run is returned and the page is longer than `limit`.
Without this, a cursor that is only a timestamp could not name "the third of
five records at this instant", and the rest of the run would be skipped by the
next page. (A single sweep that finds several sessions gone stamps them all
with one time, so such runs are ordinary.)

**A fleet read bounds the merge, not just each machine.** A proxying service
sends `limit` and `before` to each peer along with `scope=local`, merges what
comes back with its own records, and applies both once more to the merged list:
the newest `limit` of the union are among the newest `limit` of the machine
that holds each one, so a peer's page is enough. A peer on a build that
predates the parameters ignores them and returns every record it has. That is
**not** an error and not a degraded source: the answer is the same, only
slower, because the proxying service applies `before` and `limit` itself to
everything it received.

#### Input audit

```
GET /v1/machines/{machine}/input-audit?session=&sha256=&since=&until=&principal=&limit=
→ 200 {records[], truncated?, coveredFrom, durable}
```

One record per `input` call that reached a driver (muster #330), and one per
create that carried a `prompt` (muster #743, written under the id of the session
it made): `id`, `at`,
`principal`, `machine`, `session`, `sha256` and `bytes` of the delivered text
(never the text), `humanRelay`, `route`, `direction`, `outcome`, and, when the
caller named the person it acted for, `person` or `personDropped` (§5, *Acting
person*). A create's `outcome` is its initial prompt's own delivery: the
`promptDelivery` the driver reported at the `201`, replaced by what the driver
reported when the prompt settled later (muster #751). On the terminal runtime it
reads `pending` until then, and `unknown` if the service restarts first; on
`opencode` it is `queued`, `refused` or `unknown` as the runtime answered, and a
runtime failure answered after the text was written stays `error`. Its
`route` and `direction` are the create's; and a proof it carries names `verb`
`create` and targets the request's `Idempotency-Key`, not a session, because the
session has no id yet (§3.3). It exists so a
client can show that a prompt in a session was, or was not, sent by an agent
principal: the engine's transcript marks every user turn alike, and the sender
controls any label in the text.

- `humanRelay` is the service's own finding (§5, `human-relay`), never a caller
  statement. `principal` is the credential that authenticated; for a relayed
  call it is `<asserted principal> via <relaying peer>`, and an assertion from a
  caller that is not a configured peer is not repeated.
- `via` names the path that made the call a human relay — `proof`, `grant`,
  `list` or `peer` — and is empty when the call was labelled. `issuer` and
  `proofRefused` belong to a signed human proof (§3.3); both are absent
  otherwise (muster #565, #566, #743).
- `direction` is `local`, `relayed-out` or `relayed-in`. A relayed call is
  recorded on both ends; the machine it entered holds the original principal.
  `finished` (muster #589) marks the record of a stranded delivery the service
  submitted on its own: it has no request behind it, so no principal and no
  text hash, only the session and the outcome the submit got.
- A record is appended **before** the driver is asked to deliver and completed
  after. A call the process died in the middle of reads `outcome: "unknown"`; a
  driver failure after the attempt reads `error`. A request refused for its own
  shape never reached a driver and leaves no record. A create that carries a
  `prompt` follows the same two phases (muster #743): it is written before the
  prompt is handed over (the key's first create under an id derived from the
  request's `Idempotency-Key`, since a session has no id yet; a later one under
  a fresh id), and completed with the new
  session's id and the initial prompt's delivery as above — so a create whose
  prompt never reached a driver still leaves a record (`error` if the driver
  failed after the attempt, `unknown` if the process died). A replay of a spent
  key hands nothing over and leaves no record of its own. It changes an earlier
  one only when the driver names that call as the one whose prompt the session
  was handed: a record with no session id then gets it, and the replay's settled
  outcome if it had none. A record whose prompt is already known to be `refused`
  (by the record or by the replay), a call that delivered nothing, and any call
  behind an adopted session (§3.3) are never linked, and a session id once set
  never changes. A replay made while the prompt is still in flight can link a
  record that reads `refused` later. A create refused for its own
  shape (a missing `Idempotency-Key`, a prompt over the cap, an unresolvable
  runtime) never reaches a driver and leaves none.
- **A relayed create is recorded on both ends, as a relayed `input` is** (muster
  #751). The entry machine writes its record before forwarding and completes it
  with the answer, and records nothing for a call the owner says was a replay or
  asked nothing (the headers: §5). The owner also tells it which of its own
  records delivered the session's prompt. The entry machine records what the
  answer said, as for an `input`: a prompt still `pending` there is settled only
  on the owner. An owner built before this says neither: the entry machine then
  records the session against a create only when it had no record for the key,
  adds nothing when the key's first record there has a session, and otherwise
  keeps a repeat's record with outcome `unknown` and no session id. An entry
  machine built before it records as it did: once, on success.
- `coveredFrom` is the earliest instant the record is complete for. An empty
  answer to a window that begins before it is **not** an absence proof. It moves
  forward with retention, with a record cap, and with any write the service
  failed to make; a failed write never fails the input.
- The route is machine-local (`400 invalid` for another machine), needs `read`,
  and requires at least one of `session`, `sha256` or `since`.

#### Speaker

```
GET /v1/machines/{machine}/sessions/{id}/speaker
→ 200 {person, issuer, inputId, at} | 200 {person: null}
```

Who typed the input the session is now acting on (muster #605, ADR 605).
`person`, `issuer` and `at` come from the input that was handed over, `inputId`
is its input-audit record. It **must** name a person only for an input whose
human proof verified (§3.3), written to this run of the session, and **must**
answer `{"person": null}` whenever it cannot tell whose text the session is
acting on. The answer carries `Cache-Control: no-store`.

- It is machine-local (`400 invalid` for another machine). A session credential
  **must** be served for its own session and refused for every other
  (`401`, reason `session-credential`); any other caller needs `read`.
- No such session is `404`; a session that could not be read is an error, never
  `person: null`.
- A send that wrote nothing changes nothing. A send with no proof that wrote, or
  may have written, **must** end an earlier person's name. While a send is in
  flight the name is the one it will have, or `null`.
- A driver says when it starts writing. A send that never says so names nobody.
- Input typed at the terminal, `keys`, and `turn: "next"` change no name.
- The name moves with a rename, is kept across a restart of the service, and ends
  with its session.

### 3.3 Deadlines

Every request carries an effective deadline:

```
Fleet-Deadline-Ms: 3000        (request header, optional)
```

A caller may shorten a driver's declared `deadlineMs`, never extend it. On
expiry the service returns the envelope with that source marked
`unreachable`, `error` naming the elapsed time — **not** an open connection and
not a 5xx for the whole call. One unresponsive peer degrades an envelope; it
never fails a fleet-wide query.

**A peer that stops answering is remembered** (#237). A deadline bounds one
call; it does not stop the next call from dialling a machine that has just
failed, and a sleeping peer would otherwise cost every read the full bound.
After **3 consecutive** transport failures (a dial error, or a deadline this
service itself enforced) the peer is marked down: a call that would have
dialled it fails at once with the same retryable `unreachable`, the
`sources[].error` names when the peer began failing, and `GET /v1/machines`
reports the peer `unreachable` from that memory without dialling. A background
probe (`GET /v1/health`) retries on a doubling backoff from 2 s to 30 s, and
the first answer of any kind — even a refusal — clears the state. A deadline
the *caller* shortened below the service's own bound, and a caller that hangs
up, are not evidence about the peer and never count by themselves. They do
prompt the service to ask for itself: it sends its own `GET /v1/health` under
its own budget (at most one in flight per peer) and counts *that* outcome, so
a peer that went dark is marked down even when every caller gives up sooner
than the service's bound, while a slow peer that answers inside the service's
own budget is never marked down, whatever its callers' timeouts. `scope=local`
never touches a peer in any state. The wire shape is unchanged; only the wait is.
An answer that ends a run of failures also prompts the service to check whether
the peer is a new process, and to read it again if it is (#592; §3.1).
While a peer is marked down, mutations to it are refused the same way, so a
false positive costs at most one backoff interval.

A service relaying a call to a peer announces *less* than it enforces: its
remaining budget minus a transit reserve (the smaller of 250 ms and one fifth
of what remains), never below 1 ms. The peer therefore sees a smaller value
than the original caller sent. This is deliberate: a peer told the exact bound
the relay enforces runs out at the same instant the relay does, so its own
answer — often an honest `degraded` or `unreachable` report about its local
source — is still in transit when the relay gives up, and the relay reports a
machine that answered as one that did not. A relayed call whose context has a
deadline always carries the header; a remaining budget too small to announce
is sent as 1 ms rather than dropped, because no header means no bound at all.

**The message names the budget that ended the call** (muster #476). Most calls
are bounded only by the effective deadline, and the answer then reads `no answer
within <deadline>`. A step that has a budget of its own shorter than the
deadline — the wait for a runtime to become ready after it was started — can end
a call first, and the answer then names that step and its budget (`... ran past
its own budget of 23.8s (the request's deadline of 30s had not run out)`) instead
of blaming the deadline; the operator looks at the step, not at the caller. That
wait is 10s at least, and when the deadline leaves more it takes what the
deadline leaves less a reserve of 6s for the model catalog, the agent check and
the session create that follow (muster #478): on a busy machine a runtime was
measured taking up to 10s to answer, and a fixed 10s ended creates that had 20s
of their deadline unused. A runtime that never answers therefore holds a create
for that longer budget, not for the whole deadline. A
deadline that ended a call during a named step says which (`no answer within
30s (the deadline ran out during ...)`), and a caller that hangs up before the
answer is told so (`the request was cancelled ...`). All three are `unreachable`,
504 and `retryable: true`: a client that treats a 400 as final must not meet one
for a create that only needed more time.

**A wait for a tool server that ran out is answered the same way** (muster #764).
Where the machine's operator gives a runtime tool servers, a create is not answered
until each of them is connected, which can hold it for about 25 seconds with the
default deadline ([`install.md`](../install.md#tool-servers-the-operator-gives-opencode-sessions)).
A server the runtime still reports as on its way, or does not list yet, when the
wait ends is `unreachable`, 504 and `retryable: true`; the message names the server,
the runtime's status word and the time waited. No session was created, so the same
key may be sent again. A server the runtime has settled on as not connected
(`failed`, `disabled`, `needs_auth`), and one that cannot be given to the session at
all, stay `unsupported`, 501 and `retryable: false`: an operator has to act. The
same two kinds answer a relaunch and a `revive`.

Two failures that are not out of time are answered the same way (muster #477):
a create whose runtime exited before it answered on all of its start attempts
(`opencode: server did not become ready after 3 attempts: ...`), and a request
the runtime answered with a status of 500 or above (`opencode: POST /session: the
runtime answered 503`). Neither is a request the caller got wrong, so neither is
`invalid`; both are `unreachable`, 504 and `retryable: true`. A status of 400 to
499 is the runtime refusing what it was asked and stays `invalid`, with the
runtime's words. The message of the 5xx names the method, the path without its
query and the status; the runtime's body is not repeated, and the path's query
(which names a create's working directory) is cut. A launcher that declined to
start the runtime keeps its own answer: the same start refuses the same way.

**A run out of time names the runtime, not the machine, when the runtime is the
silent part** (muster #673). A `504 unreachable` on a read would otherwise read
as "the machine did not answer", and a viewer shows the whole host as down while
it is up and serving every other session. So a call whose park of the silence is
one session's **own runtime** — it accepted the connection and never answered
past the deadline — carries `reason: "runtime-silent"`: same `kind`, same 504,
same `retryable: true`, but a caller can show "this session's runtime is not
answering" rather than "the machine is unreachable". It is absent when the caller
hung up (that says nothing about the runtime), and on a send that a close of the
session stopped before anything was written (muster #987). A relaying service passes a peer's
reason on unchanged, and it speaks of the peer's runtime; a peer that does not
answer at all has no reason. A runtime the service could not reach at
all — nothing was listening — is the same `runtime-silent`: the machine is up,
the runtime is not taking the request.

**A send the runtime was handed but did not answer for is `unknown`, never
`unreachable`** (muster #670). The runtime starts a turn the moment it accepts
the request, before it answers; a caller whose deadline runs out after the
request was written but before the answer came back has no way to tell whether it
landed. Answering `unreachable` there invites a retry, and every retry that
landed starts its own turn — three attempts, three turns, one intended message.
So such a send is answered `200 { "outcome": "unknown" }` (the receipt's own
rule, api.md §3.2) and a repeat of the same text from the same sender joins the
first send rather than reaching the runtime again; a reply is a repeat only of a
reply to the same request (§3.4). Two people are two senders: a send with a verified
human proof is a repeat only of one with the same person's proof, whether or not a
person line is printed (muster #738; the same holds for a held message and for the
module lane below). A runtime that **cannot be
connected to at all** — nothing was written — is still `unreachable` (504,
`retryable: true`) here: nothing reached the runtime, so the caller's remedy
really is to try again, and it carries the same `reason: "runtime-silent"` as
above (the machine is up; that session's runtime is not taking the request),
absent when the caller hung up or a close of the session stopped the send
(muster #987). That includes a caller whose **deadline** ran out
before the message was written — a request the runtime needs first was never
answered, or there was no free place among its requests: the deadline is not a
hang-up.

A create that fails before the runtime ever runs is answered the same way
(muster #479): there was no port or credential to be had, the sandbox's command
prefix did not build on that attempt, the exec did not happen, or the child
could not be put under control. None of those is a request the caller got wrong,
so none is `invalid`. The usual causes pass (no process, memory or descriptor to
spare), so the answer is `unreachable`, 504 and `retryable: true`. The one cause
that lasts is the exec reporting that the executable, the sandbox launcher or the
directory it starts in is missing, or that the executable may not be run; that is
`unsupported`, 501 and `retryable: false`, the shape a runtime with no working
driver has, and it carries no `reason`. An exec that fails for a cause not listed
here is answered as the first: asking again costs a client one bounded retry,
where a failure wrongly called final makes it stop asking. The sandbox prefix is
never one that lasts: a plan that cannot be written down is refused as `invalid`
before any process exists, so the same plan failing to render later is not about
the request. The message names the step that failed and, in fixed words, why
(`create: the runtime could not be started: starting the process failed: the
machine had no process or memory to spare; ask again`); it never carries the
runtime's path or the exec's own wording.

Absent the header, the driver's declared `deadlineMs` applies. There is no
configuration in which a call has no deadline: measured against a stopped peer,
an undeadlined request was still blocked after seven seconds with no result,
and no mainstream HTTP client defaults to protecting you from that.

```
POST /v1/machines/{machine}/sessions
Idempotency-Key: <caller-supplied, required>
{ "runtime": "...", "cwd": "/abs/path", "agent": "...", "model": "...",
  "agentSpec": {"name": "...", "prompt": "...", "instructions": ["..."],
                "knowledge": {"index": "/abs/m/MEMORY.md", "home": "/abs/m"},
                "model": "...", "access": "ask",    ← instead of `agent` (#509)
                "mcpServers": ["name"], "plugins": ["name"],        ← names the operator configured (#631)
                "commands": [{"name": "...", "prompt": "..."}]},
  "effort": "...", "name": "...", "marker": "...", "remoteControl": true,   ← `marker` is DEPRECATED (#934)
  "prompt": "...", "contextRef": "/abs/path", "trustCwd": false,
  "env": {"NAME": "value"}, "isolateEnvironment": true, "isolateConfiguration": true,
  "statusLinePlanLimits": false,                            ← opt in/out of the status line relay (#577)
  "sandbox": {"readPaths": ["/abs"], "writePaths": ["/abs"], "network": "open",
              "packageCache": {"path": "/abs/cache", "mode": "private"}},
  "posture": {"attendance": "unattended", "files": {"writePaths": ["/abs"], "readPaths": ["/abs"]},
              "network": "closed", "isolatedEnvironment": true,
              "configuration": "given"},   ← instead of the fields above (#344, #392)
  "account": "<account id>",                                ← optional: the account the session runs on (#795, below)
  "sleepAfter": "never",                                    ← a duration or "never", held to the machine's bounds (#1026, below)
  "resume": "<conversation id>", "conversationId": "<caller-chosen uuid>",
  "permissionMode": "bypass", "consents": ["folder-trust"],
  "mcpConfig": ["/abs/servers.json"],
  "settings": {"crossSessionInbound": "accept"}, "labels": {"issue": "153"} }

→ 201 { "machine": "...", "id": "...", "name": "...", "runtime": "...",
        "marker": "...",
        "runtimeSurface": {"known": null, "evidence": "..."},
        "promptDelivery": {"outcome": null, "evidence": "..."},
        "identityAssertion": {"asserted": "...", "drifted": null, "evidence": "..."},
        "state": {...} }
→ 200 (same body) if the key was already seen — the existing session
→ 409 { "kind": "conflict", "reason": "idempotency-key-reused" }
        if the key was seen with a different body
→ 409 { "kind": "conflict", "reason": "replay-of-ended-session",
        "session": {"machine": "...", "id": "...", "name": "..."},
        "closedAt": "..." } if the key was already seen with the SAME body and
        that session no longer exists
```

`Idempotency-Key` is **required, not optional**. A create without one is
rejected with `invalid`. The rationale is §10: a timed-out federated create
that gets retried produces two agents writing to the same working directory,
and the caller cannot detect it afterwards.

**The account a session runs on (muster #795).** `account` is an id from the runtime's account
list (*The accounts of a runtime*, above). It chooses among accounts the machine already holds, so
it needs `create` and no other grant. A session is bound to one account for its life, and no route
changes it.

| the create | the session |
|---|---|
| names an account the machine holds | runs on it |
| names an id the machine does not hold | `400 invalid`, `reason: "account-unknown"`; nothing is started |
| names none, and a default account was chosen | runs on the default |
| names none, and the chosen default is no longer held | `409 conflict`, `reason: "default-account-gone"`, `retryable: false`; nothing is started |
| names none, and the machine was left with no default (muster #796) | the same `409` |
| names none, and no default was chosen | starts as it did before this field |
| names none, and hands the session a token or a configuration folder of its own (`env`, `settings.env`, `settings.apiKeyHelper`) | runs on what it was handed; no default is applied |
| names one, and also hands it a token or another configuration folder | `400 invalid`; nothing is started |

- **The session runs on that account and nothing else.** When it names an account, or starts on a
  chosen default, no `sessionEnv` entry that names a token or the configuration folder reaches it,
  a `required` one included, and the same variables are removed from what the login shell or the
  service's own environment would hand the agent. The machine's shared settings are not: an `env`
  token or an `apiKeyHelper` written there applies to every account, and no create can undo it.
- **The answer says it.** `account` is on the `201`, on the session in every listing, and on its
  closed record. It is absent when the session is bound to none the service can name: it was handed
  a token, was started outside this service, or runs on the machine's own sign-in without having
  been put there. An absent `account` never means the default.
- **A resume keeps it.** A create that resumes a conversation and names no account runs on the
  account the conversation's session ran on, and reports it in `carried.account`. One that names
  another is refused `409 conflict`, `reason: "account-bound"`. A conversation that ran on none
  stays on none: a default chosen since does not move it. What a conversation ran on is kept for as
  long as closed records are.
- **A relaunch keeps it** (§4), and checks before it closes anything that the account is still held.
- **An account at its usage limit is not skipped.** The create starts the session on it and the
  `201` carries `state.quota`, with `resetsAt` when the runtime gave one. It is never started on
  another account. An account that needs a new sign-in is not skipped either.
- **The terminal runtime and `codex` bind a session to a named account** (muster #795, #921).
  Every other runtime answers a create that names one `501 unsupported`.
- **On `codex` the account is that of the session's seat** (session-abstraction.md §4.6), and every
  session has one, so `account` is on every `codex` session, one that named none included. Such a
  session is handed no sign-in of the caller's, so the two rows above about a token or a
  configuration folder do not arise. A named account with no free seat is `409 no-free-seat`, one
  with no working sign-in `409 sign-in-required`. A create that names none, on a machine with no
  default, is `409 sign-in-required`, not `default-account-gone`.
- **One audit line per bind**, with who asked, the session and the account's digest.
- **Across a relay**, a create that names an account is sent only to a peer whose health says
  `supportsAccount`; otherwise it is refused `501 unsupported` before the peer sees it. A create
  that names none is relayed as before, and the peer applies its own default.

**A create that got no answer keeps its key (terminal runtime, muster #757).**
When the call that starts the session ends without an answer (the deadline, a
killed or disconnected client), the session may exist. The create answers `504`
`unreachable`, `reason: "create-outcome-unknown"`, `retryable: true`, and the
key is **not** released. A later call with the same key and body then does one of
these:

| what the service finds | answer |
|---|---|
| the session that create started, under its name or a new one | `201`, that session, as a replay. It is finished as the create would have finished it: its options, any consented start-up question, its labels (the first create's). The `model`, `effort`, opener and parent of the create are not restored |
| nothing, within 30 seconds of the unanswered call (or of the service's start, for a call still unanswered when the service stopped) | `504` `create-outcome-unknown`, with `Retry-After` |
| nothing, later | a new attempt under the same name, so a session that arrives late is refused by the multiplexer as a duplicate, or found and adopted |
| the sessions cannot be read | `504` `create-outcome-unknown`; nothing is started |

Only a session that carries the mark this create put in its start command is
adopted; a stranger of the same name never is. **An adopted create never types
its `prompt`**: it answers `promptDelivery` `refused`, and the caller sends the
text with `input` if the session still needs it. A session that was deleted
between the two calls reads as absent, so a new one is started. A session that
arrived late was usually started after the service stopped waiting to give it
its own service credential. The key is remembered for 30 minutes from the last
unanswered call. A start the multiplexer clearly refused frees the key at once,
as before, unless an earlier call under it is still unanswered.

**Which session a listed `sandbox` describes (muster #834, #838, #755).** What
this service keeps for a confined session is kept in a private directory of its
own, which the command the session was started with names. `sandbox` is listed
only for a session started that way. So it stays listed through a `rename`
(§4) and a restart of the service, and a session made by hand under an earlier
session's name is listed without it. A create never reads or writes what an
earlier session or an unanswered create left, whatever name it takes. A working
directory inside another session's private directory does not make a session one
of its kind. Where two sessions started by an earlier build share a directory,
the one that started before the report in it was written is listed without
`sandbox`. A directory made for one session alone is not judged by those times,
so a clock set back during the create does not hide it (muster #856). Where the
start commands cannot be read, `sandbox` is left out of that answer and read
again for the next one. A listed `sandbox` is a report of what the session was
started under, not a permission: nothing is to be allowed because of it.

**A `close` on the terminal runtime ends the session it checked, or nothing
(muster #856, #863).** Where that session ends before the kill, the answer is
`404 not_found`, and no session whose name merely begins with the id is touched.
Where another session takes the name while the close is reading, the answer is
`409 conflict` or `404 not_found`, and the new session runs on.

**A person's own `prompt` is delivered as one (muster #951).** Where the machine
that runs the session finds the create to be a person's own turn — by the same
rules as for an `input`: the `human-relay` grant, a listed acting person, a
trusted relay's assertion of either, or a valid proof (below, and the `route`
table further on) — a driver that refuses a message beginning with `/` from
anyone else **must** deliver that `prompt` as typed. Without that finding it **must** refuse it as it
refuses an `input`, and nothing in the request body may supply the finding. The
finding stays with the prompt while it waits for the session to be ready and
covers any retry; an `Idempotency-Key` replay delivers nothing a second time. A
leading `!` is refused as on `input`. On the agent-protocol runtimes the
refusal is of the create itself (`invalid`, no session is made), and with the
finding the command-shaped `prompt` is delivered as typed (muster #983).

**A `prompt` may carry a signed human proof (`Fleet-Human-Proof`, muster
#743).** The header is read and judged exactly as it is on `input` — the same
checks in the same order — with two values of the create's own. `verb` is
`create`, not `input`, and the two never stand in for each other: a proof minted
for an `input` is refused here (`verb-mismatch`, recorded as `proofRefused`), and
one minted for a create is refused on an `input`. `target` is **this request's
`Idempotency-Key`** — a create has no session id yet — so a proof whose `target`
is a session id never matches; `bodyHash` covers the exact `prompt` bytes. A
valid proof makes the prompt the user's own turn and writes the input-audit
record above (`via: "proof"`, `person`, `issuer`); a missing or invalid proof
**never fails the create** — the prompt is delivered exactly as it is without
one, and the record says why (`proofRefused: <code>`). Across a relay the
header is forwarded unchanged and the machine that will own the session judges
it against its own trust list and its own id, as for `input`. The record is
written before the prompt is handed to the driver and completed with the new
session's id and the initial prompt's delivery, at the `201` or when it settles
(§3.2, *Input audit*), so a create that fails after the handover still leaves an
`error` record. A replay of a spent `Idempotency-Key` hands nothing over: its own
pending record is dropped. A create that failed or timed out after possible
delivery keeps its record (text hash, its own judged proof, outcome `error` or
`unknown`, no session id) until a replay names that very call as the one whose
prompt the session was handed (muster #751). A replay alone says which session
the key has, not which call's text reached it, and a missing session id is a
smaller error than a session recorded as proven when a create without a proof
delivered it. A repeat
that asked the runtime for nothing (`create-outcome-unknown` before any new
start, or one that gave up waiting for the first call) leaves no record and does
not use up the first create's decision, unless the record it holds is the key's
first (a first call that was overtaken and only waited): that record stays, with
outcome `error`. Every
proof is judged before the driver answers, so a valid one is spent even when the
call turns out to be a replay. One case takes an earlier decision instead of
"the proof's id is spent": an **exact retry** of the key's first create (same
text, same proof header) that **itself delivers**, while the key has not been
seen to have a session and the service has not restarted. Its prompt is
delivered by that same decision (muster #951), so the record and the delivery
agree. An expired header is still refused as expired. A peer that verifies
signed relays but
predates #565 refuses a relayed create that carries the header (401, the header
read as an unauthenticated assertion); a peer that has #565 but not #743 accepts
it and ignores the header. The owning machine is the caller's to know, and the
"never fails the create" promise holds only there (§5).

**A key belongs to the body it was first used with (muster #758).** A repeat
under the same key with a different body is `409` `conflict`, `reason:
"idempotency-key-reused"`, `retryable: false`: nothing is started and nothing is
delivered, and the key keeps its first meaning. This holds while the first
create is still running (the second call waits for it first), while its outcome
is unsettled (below), and after its session has ended. Send the first body again
to get the first answer, or mint a fresh key for the new request.

"The same body" is the same request, not the same bytes. Key order and white
space do not matter; a member this service does not read is ignored; a field
left out is the same as its zero value or an empty list or object.
`remoteControl` and `statusLinePlanLimits` keep the difference between absent
and `false`. The comparison is made on the body as received, before this
machine's posture lowering and create policies, so a policy that changed between
two calls does not turn a repeat into another request. Headers are not part of
the body. On a relayed create the owning machine compares the body the relaying
machine sent it.

A key stored without a body digest — written by an earlier version, or by a
create the service issued itself — is answered as a repeat. The terminal runtime
keeps the digest across a restart; a runtime that keeps its keys in memory only
forgets both together. Keys are per runtime, so the same key sent to another
runtime is not compared.

**A replay whose recorded session has since ended is `409`, not the ordinary
`201` (muster #234).** Before this, a same-key-same-body replay answered
201 with the dead session's own id — the identical shape a live create
returns — so a caller checking only the status code could not tell "your
session is running" from "your session died earlier and this key produced
nothing just now". `reason` is `"replay-of-ended-session"`; `session` is the
ended session's own ref; `closedAt` is when THIS machine observed the
absence, an upper bound on the true end (the same rule `GET
.../sessions/closed`'s own tombstones follow for `ClosedByAbsent`, §3.2 —
this driver does not poll for a precise end time on your behalf). The key
itself is untouched by this: it stays spent for its normal retention, so a
third call with the same key gets the same 409, not a silently fresh session.
The caller's fix is to mint a **new** `Idempotency-Key` — retrying this one is
asking the same already-answered question again.

**`prompt` is capped by this machine's effective limit** — 32768 bytes by
default, and a machine setting rather than a compiled-in constant since
muster #130 (see `maxInputBytes` in §3.1 for how to read it without
triggering it). Over that, the create is rejected outright — `invalid`
(400) naming the limit and the caller's actual size — instead of being
accepted and left to strand in the composer with no delivery receipt to
explain why (muster #114, #110, #112: the creation path measurably
strands even shorter prompts than `input` does). The default was 1024 until
muster #412: a conservative guess, not the bisected true failure boundary,
which #114 leaves as open work and #130 argues may be startup timing rather
than size at all. The field settled the number instead — a client that opens
sessions with a real briefing sends 8–15 KB, every one of them was refused
on a fresh install, and the machines that had set 32768 by hand ran that way
without the stranding the cap was written to prevent. The cap and the refusal
are unchanged, and the setting still moves either way: a smaller value
refuses more, and `muster doctor` still validates it. A caller with more to
send than a briefing should write it somewhere the agent can read
deliberately and pass only a short pointer here — the same workaround #112
already adopted ad hoc.

**`state` on a `201` always names a status** (muster #774). When the service
cannot read the new session's state inside the create — the read fails, runs
out of time or comes back incomplete, or the session's process ended at once —
the create still answers `201` with the session's `id`, and `state` is `unknown`
with `confidence: inferred` and the cause in `evidence`. `unknown` is not `dead`:
read the session again to learn which it is; that read answers `not_found` for a
session this machine never observed running.

**The driver that served the create builds this response** (muster #84, #85,
#86) — `agent` on it is what the runtime is actually using, when the driver can
tell, never an echo of what was requested. The service adds its own record to
it: `model` and `effort` as asked, `modelObserved` when the runtime has named
one, `openedBy` and `parent` (muster #611, #612; session-abstraction.md
§2.12a). Whether a request was honoured is in `pins`. The three paragraphs
below are one recurring shape, not three unrelated notes: a 201 is a receipt
for the CREATE call succeeding, never proof that everything the create asked
for was applied.

**A 201 for a `resume` create is not proof the resume was honoured** — a
concurrent burst can have the runtime silently start a fresh conversation
instead, with no refusal and no degraded status (muster #72). Poll the
session afterward and read `resumeOutcome` (§2.10) once its `conversation`
resolves; do not infer success from the create response alone.

**A 201 for a `conversationId` create is the opposite case: `conversation`
already resolves on the create response itself** (muster #224),
`known: true` with `source: "captured"` (§2.9) — this service told the runtime
which id to start under, so there is nothing to poll for. `conversationId` and
`resume` answer the same question two incompatible ways and are refused
`invalid` together; a malformed id or one already recorded for this `cwd` is
also `invalid`; a runtime or peer that predates the field is `unsupported`
(§3.1's `supportsConversationId`) rather than silently forwarding it to be
dropped. If a *later* read's own resolution disagrees with the id that was
requested, that is reported as a fresh, named mismatch — `conversation` reads
`known: false` naming both ids — never a silent overwrite of one with the
other.

**`isolateEnvironment: true` is a requirement, and a driver that cannot meet it answers
`unsupported`** (muster #280; session-abstraction.md §2.1 and §4.3). A runtime that starts each
session in a process of its own with a built environment reports `isolatesEnvironment: true` in
`/v1/runtimes`; against any other the create is refused before anything is started, and a relay to a
peer whose `/v1/health` lacks `supportsIsolateEnvironment` is refused on this side, before the peer
sees it. The flag needs only `create`: it narrows what the session gets and grants nothing. Be exact
about what a `201` then means — the session holds *only* the variables the create (and this
machine's `sessionEnv`) named, **including the model-provider key it needs, which isolation cannot
hide from the session's own tool shell**; give each lane its own spend-capped key.

**`statusLinePlanLimits` opts a session in or out of the status line relay, off by default** (muster
#577). `true` starts the session with the service's own command as the agent CLI's status line, which
is the only place the CLI reports the plan's usage windows (§3.2, `planLimits`); `false` starts it
without; absent follows the machine, which is off unless the service's configuration sets
`statusLinePlanLimits: true` (read at start; an edit is refused until a restart, like the settings listed
under reload). **With it off the service changes nothing about the CLI's status line.** With it on the
person's own status line keeps working: the relay passes the CLI's document on to the status line command
the CLI would otherwise have run, found in the managed settings, the working directory's local and project
settings and the user's (a session started with `isolateConfiguration` reads the managed and project layers
only), and prints what it prints. A status line command's `padding` is not carried. The relay records only
window names, percentages, reset and read times, the signed-in account's email and plan, and the
conversation id and API time counter that tell a new answer from a redraw (§3.2), owner-only, and never
fails the line for a reason of its own.
The CLI applies one `--settings`, so the create's `settings` and the relay are written to one file and that
is the only `--settings` the session gets; `settings` that name `statusLine` are `invalid` when the
opt-in is on. A driver that cannot relay answers an explicit `true` `unsupported` (a machine default it
cannot honour is not a refusal). It needs only `create`.

**A resume keeps the opt-in** (muster #594). A create that resumes a conversation whose session was started
with the relay, and does not say `statusLinePlanLimits`, starts with the relay. Precedence: the create's
explicit value, then the remembered opt-in, then the machine's setting. The remembered opt-in is "when you
can", as the machine's is: it is never a refusal, and it does not apply when the create's own `settings`
name `statusLine`. Only an opt-in is remembered (kept 90 days from the last time a session on the
conversation was seen); a conversation that ran without it follows the machine at the resume.

**`supportsStatusLinePlanLimits` in `/v1/health`** is present and `true` on a build whose create endpoint
understands `statusLinePlanLimits`. A relay to a peer whose `/v1/health` lacks it, for a create that says
`statusLinePlanLimits: true`, is refused `unsupported` on this side, naming the field, before the peer sees
it; an older peer would drop the field and start the session without the relay. A create that says `false`
or nothing is forwarded.

**`isolateConfiguration: true` is a requirement, and a driver that cannot meet it answers
`unsupported`** (muster #392; session-abstraction.md §2.1 and §4.3). The session then loads only the
configuration the create names — its `settings`, `mcpConfig` and `contextRef` plus the working
directory's own project settings (`.claude/settings.json`, not the per-machine
`.claude/settings.local.json`) — and nothing from the account the service runs as: no user-level
hooks, plugins, permission rules or enabled tools, and no tool server the create did not list but the
service's own messaging tool (muster #640). A
runtime that can start a session so reports `isolatesConfiguration: true` in `/v1/runtimes`; against
any other the create is refused before anything is started, and a relay to a peer whose `/v1/health`
lacks `supportsIsolateConfiguration` is refused on this side, before the peer sees it. It needs only
`create`: it narrows what the session loads and grants nothing. Three things to plan for. An `agent`
the create names must be defined in the working directory's `.claude/agents`; one defined only at
user level is not loaded and the terminal runtime's agent refuses to start (visible, not a degraded
session). `unattended` lowers to `bypass`, and isolation stops loading the user-level setting that
suppresses the acceptance screen; the driver merges `skipDangerousModePermissionPrompt: true` into the
session's own launch settings (#601) so the screen is suppressed without a consent (`consents:
["bypass-permissions"]` remains accepted for a runtime build that shows it anyway). And
a `resume` that names no `posture.configuration` carries `given` forward from the conversation's
previous session (a resume must not come back loading the owner's tool servers); `posture.configuration:
"inherit"` is the explicit way back, and a runtime that cannot give it refuses the resume instead.

**`sandbox` is a requirement, and a driver that cannot enforce it answers `unsupported`** (muster
#281; session-abstraction.md §2.1 and §4.3). A runtime that can confine a session reports a
`sandbox` object in `/v1/runtimes`; against any other the create is refused before anything is
started, naming what is missing, and a relay to a peer whose `/v1/health` lacks `supportsSandbox` is
refused on this side — an older peer would drop the field and answer `201` for a session with
nothing confined. A malformed `sandbox` (a relative or unclean path, a writable shared temporary
directory, an unknown posture) is `400` on any machine; a grant that is or contains the service
user's home directory is `400` where the session runs. It needs only `create`: it narrows what the
session reaches and grants nothing. A `201` then means the session runs under the profile that
`state.sandbox` reports on every read; it does **not** make the working directory trustworthy
afterwards (§2.1: run any git against it inside the same profile). The mechanism is named in
`sandbox.mechanism`; where it is `linux-landlock-seccomp` (muster #439) a `closed` network is
stricter than "loopback only" (§2.1), and a `readPaths`/`writePaths` entry that does not exist is
`400`, because that mechanism grants a path by opening it.

**`posture` is the engine-neutral spelling of `permissionMode`, `sandbox`, `isolateEnvironment`
and `isolateConfiguration`** (muster #344, #392). It says what the work needs and never how a runtime
spells it: `attendance` (`attended`, the default, or `unattended` — no permission prompts),
`files` (present: file access confined to the working directory and the session's private
directory plus the `writePaths` and `readPaths` named), `network` (`open` or `closed`),
`isolatedEnvironment`, `configuration` (`inherit`, the default, or `given`: the session loads
only the configuration the create names) and `packageCache` (muster #432: a `seed` directory, a `mode`
of `private` — the default, a per-session copy — or `shared`, and the `managers` of `cargo`, `go`,
`npm` the session uses, each handed the variable it reads, pointing into the session's copy; and
`allowFullCopy` (muster #448, default `false`), without which a seed on another volume than the
session's directory is refused `invalid` before it is copied; naming a
seed implies a confined session, like `unattended`; `none: true` instead asks for no package cache, even where this machine's operator gives one by default (muster #499), grants nothing, confines nothing and excludes the other four; see api.md). Every field present is a requirement. The service lowers
it onto the per-runtime fields using only what the resolved runtime declares in `/v1/runtimes`
(`posture` on each row says which parts it can enforce), and **refuses with `unsupported`,
`reason: "posture-unenforceable"`, before anything is started** when it cannot enforce all of
it — never a weaker posture under the same name. Two rules shape the mapping. **`unattended`
always implies a confined session** (`permissionMode: "bypass"` inside the sandbox, with
the `files` and `network` asked for on top): a prompt-free session that can read the whole user
account is the posture this field exists to prevent, so a runtime without a sandbox refuses it;
`permissionMode: "bypass"` stays for a caller that really wants prompt-free and unconfined. And
the terminal runtime, whose sessions run in the user's own multiplexer, declares a sandbox **only
on a host where its agent CLI was measured to start and authenticate inside the profile** (muster
#345; session-abstraction.md §4.3): the multiplexer's server stays outside the profile and only the
agent program inside the pane is wrapped. On any other host it enforces only an empty or `attended`
posture and refuses the rest, and the refusal carries the reason the measurement failed
(`sandboxUnavailable` on that runtime's capabilities). A peer that has not been
reached is not refused locally: the lowered fields are forwarded and the peer's own refusals
apply. A create addressed at a peer that names a `runtime` is lowered against **that runtime's** row
of the table the peer reports on `GET /v1/runtimes` (one row per runtime it runs), not against the
first row; a body that names none keeps the first row, as before, and a named runtime the table
does not list is treated like a peer not yet reached (the peer decides, muster #460). `posture` is
**mutually exclusive** with the fields it replaces (`400`); a malformed
one (a relative or unclean path, a writable shared temporary directory, an unknown value) is `400`
on any machine. `unattended` needs the `send` grant on top of `create`, as `bypass` does; a posture
that only narrows needs `create`. `POST /v1/posture/dry-run` takes `{"posture": {...}}` and
returns, per runtime, whether it is enforceable and the fields it lowers to, changing nothing; it is
the same function a create runs. `permissionMode`, `sandbox` and `isolateEnvironment` keep working
unchanged for one release and are **deprecated** in favour of `posture`; `isolateConfiguration` is
the per-runtime spelling a relay forwards and is not deprecated, but a client states it through
`posture.configuration`.

**A 201 for a create that asked to pin `agent`/`model`/`effort` is not proof
the pin was applied** — a value this driver cannot pass through safely is
refused outright (`invalid`, naming the field), but a value that *reaches*
the runtime intact can still be defaulted or ignored there with nothing
reported back except by reading `pins` (muster #84).

**`effort` is a request that needs a `model` to apply to on a runtime that takes
a reasoning effort as the model's own property.** A driver for such a runtime
(session-abstraction.md §2.1; the opencode driver, muster #657) carries the
effort alongside the model and, when its catalog names the effort values a model
accepts, refuses `unsupported` an effort the model does not take — naming the
values it does — and refuses `invalid` an effort with no model at all. Where the
catalog could not be read the effort is carried unchecked, as every model hint
is. The effort pin resolves from the turn's own record of the variant it ran
with — staying unresolved only where the create could not check the effort
against the model's listed values, since the runtime will record a variant it
cannot run. On 1.x the effort is chosen per message, so the driver carries it on
every prompt; on 2.x it is carried in the create body as the model's `variant`
and stored as session state, so a later send takes the effort the session was
created with (muster #710).

**A 201 for a create that requested remote control is not proof a
runtime-hosted surface exists yet** — the runtime registers it, if it does at
all, asynchronously after the process starts, so `runtimeSurface` (§2.13) is
legitimately `known: null` on the create response and may take a read or two
to resolve. `known: false` is different and final: the create opted out
(`remoteControl: false`), or the runtime declined, and a caller polling for
one may stop (muster #85).

**A 201 for a create that carried a `prompt` is not a delivery receipt for
it** — the prompt is sent after the process starts, so the 201 is written
before delivery can be known. Read `promptDelivery` (session-abstraction.md
§2.11): `outcome: null` means still in flight, and is never evidence the
prompt was lost — a session polled moments later reading `idle` with
"composer empty, no turn yet" looked identical, before muster #111, to
one that never had a prompt at all (muster #86). Read `state.turns`
alongside it now: `turns: 0` is what a session that never took a turn looks
like, and a nonzero count is proof of the opposite — the prompt was received
and at least one turn against it has already completed. Do not re-send
through `input` while `promptDelivery` still holds. While it does,
`waitingOn` (muster #126) is the machine-readable class for `evidence` —
`prompt`, `unsent-input`, or `starting` — so a caller can branch on WHY
without parsing the prose; absent means this driver has not classified this
particular wait.

**A 201's `name` is what this machine asserted, not proof the runtime still
carries it.** Nothing has read the session back yet, so `identityAssertion`
(§2.14) legitimately reads `drifted: null` on the create response — the same
"asserted, not yet corroborated" state a rename can also produce, and the
one whose absence a prose-only sentence used to leave undetectable
(muster #97, #102).

**`runtime` on the response is the runtime that actually served this
create** — not an echo of the request body's own `runtime`, which is
commonly absent (session-abstraction.md §7.1a: a caller with one local
runtime, or one relying on the configured default, sends no hint at all).
See `Fleet-Runtime` above for the same fact carried on every other
session-addressed call, not only `create`.

`contextRef` is a path. Inline context is not accepted, and context never
reaches a command line (§5.3). The file's text is the session's system context
for its whole life, on every runtime that accepts the field; one that cannot
honour it refuses `unsupported`. A path that is not absolute is refused
`invalid` before anything starts, and so is one a driver that reads the file
itself (the opencode driver, session-abstraction.md §5.3) cannot use.

**`name` is a request, not the id.** The driver owns the naming rules
(session-abstraction.md §2.1) and may sanitize the name, number it against
sessions already live, or append `marker` (**deprecated**, muster #934: put the
icon at the end of `name`; numbering goes in front of it). A marker is carried, never
stacked, whatever alphabet it is drawn from — a name that already ends in
the one sent keeps the one it has, so a caller resuming an already-marked
name may send the same `marker` again without growing it (muster #88).
The resolved string is the session's **`name`**, its human-facing handle. **As
built today it is also the id** — a caller reads the returned `id`, and a rename
moves it, so it can be taken again by a later session.

**A create numbers around every name on the machine** (muster #926), not only
its own runtime's: a name another live session answers to, as its id or as its
current name, is taken, as is one that a create or rename still in progress has
claimed. The new session gets the next free number (`web-2`, the number before a
marker); it is not refused for the name. A create whose outcome is unknown
(`create-outcome-unknown`) keeps its name for ten minutes, so that the retry
under the same `Idempotency-Key` gets it; another create numbers past it. The
claim is in memory: it does not survive a restart of the service. A session the
service has not yet listed is not counted, and a create with no `name` is not
numbered against a runtime's own default title.

> **With the fixed-id setting on** (muster #869 / #870 / #873) the two are separate:
> the service mints the `id` itself — 10 characters, lower-case letters and
> digits, URL-safe (muster #869) — opaque, fixed for the session's life, and
> never given to another session (session-abstraction.md §2.2, muster #870).
> **Read the returned `id`** — it is what every later call should address, and it
> never changes; read the returned `name` for the handle an operator sees. A
> caller that assumes the name it sent is the id it got will address the wrong
> session the first time two carry the same name, and a caller that assumes a
> rename changes the id is wrong for the same reason. With the setting off, which is
> the default, the resolved name is the `id`, as described above.

**`remoteControl` omitted is not `false`.** Omitted means "whatever a
first-class session on this substrate gets". Send `false` only to deliberately
create a session that cannot be reached remotely.

**`trustCwd` is consent to one question about the `cwd` in this same request**:
the runtime's folder-trust dialog, which on some runtimes stands between a new
session and doing anything at all. With it, the driver answers that dialog by
locating the option that grants trust and choosing it by index — never by
accepting the highlighted default, which on a neighbouring boot screen means
`No, exit` — and answers nothing if the wording is ambiguous. Absent means the
driver answers nothing, which is what every caller written before this field
already gets.

It requires the **`send` grant in addition to `create`** (§6): answering a
dialog is a keypress, it is the same blast radius as `respond`, and folding it
into `create` would make this route a second, unreviewed way to drive a
session. On a relayed create the check belongs to the peer serving it, by the
grants it gives the relaying machine; the entry machine checks `relay` alone
(§5).

**`consents` generalises `trustCwd`**, which remains valid and means exactly
`["folder-trust"]`. Each entry is a `PromptKind` the driver can RECOGNISE; the
affirmative option is then found by reading the runtime's own option text, and an
unrecognised or ambiguously-worded screen is answered not at all. Not every kind
is consentable: `resume-chooser` is refused, because its options are summaries of
prior conversations and nothing in them identifies the one the caller named —
consent there would be a coin flip, and losing it resumes a stranger's work. Same
`send` grant as `trustCwd`.

`external-imports` is consentable: the runtime's second boot question about a
directory, "allow external imports", raised when the instruction files its
working directory loads import a file from outside it. Its highlight defaults to
the decline, so it is answered by index like every other consent. It is a wider
agreement than folder trust — the caller vouches for the directory, not for a
listed set of files, and the question's own warning is never to allow it for a
repository the caller does not own — so pass it only for a directory you own.
Its scope is unchanged: this one question, on the one session being created,
nothing standing. A consent names a question, so `["folder-trust"]` leaves this
one standing and the reverse. A create carrying only a consent, with no `prompt`
and no `trustCwd`, is answered too.

`bypass-permissions` remains consentable only when the same request launches in
bypass mode, but the terminal runtime's driver now writes
`skipDangerousModePermissionPrompt: true` into every bypass launch's own settings
(#601), so its sessions reach the composer without the acceptance screen and a
client normally needs no such consent. It stays accepted for a runtime build
that ignores the setting or shows the screen anyway.

**`env` is delivered out of band, never on a command line.** Values are staged in
a 0600 file the session reads and unlinks; nothing reaches an argv, because the
payload likeliest to be a credential must not be the one exception to §5.3. Names
must look like variable names and may not begin `fleet_env_` (the create
wrapper's own), and a value may not contain a newline or NUL — the
staging format is line-oriented, and a newline would arrive as a second variable
invented out of value content. Violations are `invalid`, never truncated. A driver
with no out-of-band channel refuses the create rather than starting a session
missing its identity.

**A non-empty `env` requires the `send` grant in addition to `create`** (§6,
muster #858). The environment a process is started with can do as much as any
other field that takes `send` — it can change which programs run, which settings
and credentials they read, and what runs before the agent does — and no list of
the harmful names is ever complete, so the grant is by field, not by name. An
absent, `null` or empty `env` needs `create` alone. The refusal names the field.
On a relayed create the peer serving it judges, against its own grants for the
relaying machine, as for every other field that takes `send`.

**A session with staged variables does not run without them** (muster #836). The
terminal runtime keeps the staged file for 20 s after the session is made and then
withdraws it, so that a file of values does not wait for a shell that may never
come. A login shell whose startup takes longer than that — a slow startup file, or
a loaded machine — finds nothing, and does not start the agent: the pane says why
and the process ends with exit status 78. Until then it was started with none of
the variables, which for an account folder meant running on the machine's own
account. The same holds for one variable the shell will not set, where the agent
would run on the machine's own value: the pane names the variable, never its
value, and the status is 78. A shell holds some names read-only itself (bash:
`UID`, `EUID`, `PPID`, `SHELLOPTS`, `BASHOPTS`, `BASH_VERSINFO`; bash 3.2 also
`GROUPS` and `FUNCNAME`; other shells have their own, such as `status` in zsh),
and a startup file can make any name read-only. A create that passes such a name
is refused this way, so **a client must not copy a whole environment into
`env`**: pass the variables the session needs. The
`201` has been answered before the shell runs, so it cannot carry either. A
caller learns a late shell from the session's environment read below, whose `reason`
says the environment was withdrawn, and from the session's closed record, whose
exit status is 78; a variable that could not be set is told by that status and the
pane, and the environment read does not name it. "Staged" is everything that travels in the file: the caller's
`env`, the operator's `sessionEnv`, an account folder, and what the service adds
for a session credential or a delivery module. A session with none of these has
nothing to wait for. A service that restarts inside the window withdraws the file
the same way, and the exit status is then the whole report.

**`resume` continues a prior conversation.** Not to be confused with
`supportsResume` in `/v1/runtimes`, which answers whether sessions survive a
service restart — a different question with an unfortunately similar name. A
resumed session commonly meets the resume chooser; see `consents` for why that
one is yours to answer.

**`conversationId` starts a NEW one under a caller-chosen id** (muster
#224) — `resume`'s mirror, and mutually exclusive with it. Must be
UUID-shaped, and refused `invalid` if it already names a conversation this
machine has on record for the same `cwd`: starting a second conversation under
it would make two conversations share one transcript. Unlike `resume`, a
driver that honours it reports the id back as `conversation` on the `201`
itself, `source: "captured"` — see the create endpoint's own note above for
why that is the whole point of the field.

**`agentSpec` carries an agent's definition where `agent` names one that must already exist** (muster
#509; session-abstraction.md §2.1 has the shape and the limits). Each driver translates it into its
runtime's own form for that one session; nothing is written into an account's or project's
configuration. It is refused `invalid` together with `agent`, together with a second `model`, and with
`permissionMode`, `posture` or `sandbox` when it names an `access`; a malformed one is `invalid` on any
machine, naming the field. A runtime that has not declared `capabilities.supportsAgentSpec: true`
refuses it `unsupported` with `reason: "agent-spec-unsupported"`, before any side effect, which is the
cue to fall back to `agent` by name (a definition that names a plugin is refused with no reason, below:
there is nothing to fall back to that keeps the plugin); a relay to a peer runtime that has not declared it is refused the
same way before anything is sent, because a peer on an older build would drop the field and start a
session that follows none of the definition. The definition travels to a peer untouched: the machine
that runs the session applies its own operator policy to `access` (`createPolicy`, the operator's value
wins) and lowers it onto `permissionMode` and an unattended `posture` — `allow` and `sandboxed` need the
`send` grant whoever chose them — so a host that cannot enforce the result refuses with the reason
that field already gives (`posture-unenforceable`) and never weakens it.

**`mcpServers`, `commands` and `plugins`** (muster #631; session-abstraction.md §2.1) are the optional
parts of a definition. A runtime declares each it translates in `capabilities.agentSpecParts`, and a
create using a part it does not declare `true` is refused `unsupported`, naming the part, before any
side effect, with reason `agent-spec-unsupported` when the definition names no plugin; a relay to a
peer is refused the same way and nothing is sent. Server and plugin names refer to what the serving machine's operator
configured: an unknown one is refused `invalid`, as is a tool server whose selector does not include
the session. A client calling a build that predates the parts must read `agentSpecParts` first: that
build ignores the fields and starts a session without them. A named plugin that cannot be given to the
session, or that did not load, is `unsupported` with **no** `agent-spec-unsupported` reason, and so is
every other refusal of a definition that names one (session-abstraction.md §2.1).

**A machine's operator may give `sandbox` a default or require it** (muster #438). The `createPolicy` of
the machine's configuration (docs/install.md) may carry a `sandbox` rule — `mode` `default` or `required`,
the grants it adds (`readPaths`, `writePaths`, `network`) and a scope shaped like a `sessionEnv` entry's —
and it is applied to a create this machine serves, **after** `posture` is lowered, so a sandbox a posture
asked for is the create's own. A create that names no sandbox gets the matching rule's profile. Under
`default` a create's own sandbox stands, wider or narrower. Under `required` it is accepted only when it
grants nothing the profile does not: a network that is no more open (a create that names none is given the profile's), every writable path inside a writable
path of the profile, every readable path inside a readable or writable one, a `shared` package cache counting
as a write and a `private` one as a read; the comparison is on the paths as written. A wider one is
refused `invalid` with `reason: "sandbox-required"`. A runtime that cannot enforce a `required` profile (no
mechanism, or one that cannot close the network) refuses the create `unsupported` with the same reason before
anything is started, and a `default` it cannot enforce is not applied. Each runtime row of `GET /v1/runtimes`
reports the rules that reach it (`sandboxPolicy`, §3.1). A create relayed to a peer is not judged here:
the machine that runs the session applies its own policy. The policy is read at start; changing it needs
a restart.

**A machine's operator may also give a confined create a package-cache seed by default** (muster #499):
a `packageCache` key `{seed, managers, allowFullCopy?}` on the same rules, with the same scope and the same
first-match-per-key reading, and **no `mode`: the default is always `private`**. After the sandbox policy
above, a create that has a sandbox, names no `sandbox.packageCache` and has not said none
(`sandbox.noPackageCache`, or a posture's `packageCache.none`) is given a private cache of the seed. It
never confines a create, never widens a `required` profile (the seed is the operator's, the session sees its
copy) and is never the reason for a refusal: a runtime that cannot start from a private copy serving those
managers does not get it applied. Each runtime row reports the rules that reach it (`packageCachePolicy`,
§3.1). The policy is read at start.

**`permissionMode` requests the permission posture the session starts in** (muster #329).
The create set is `default`, `acceptEdits`, `plan`, `auto`, `bypass` and `dontAsk` — the six modes
`state.permissionMode` reports back, so a created session reads as what it was created as. A
runtime accepts the subset it lists in `createPermissionModes` (`/v1/runtimes`; absent means the
runtime did not say, never "none") and refuses the rest `unsupported`; a value outside the set is a
`400` whatever the runtime, rather than being passed through. `default` named explicitly starts the
runtime in its ordinary mode even where its own configuration names another; omitting the field
asks for nothing. A create without `permissionMode` therefore starts in the runtime's own default,
which is not always `default`: current builds of the terminal runtime can start in `auto`, and
another build may choose differently (muster #867). A caller that needs a mode names it, and reads
`state.permissionMode` for what the session is in.

The **`send` grant** is required, on top of `create`, for the modes that let the agent do more
unattended than a plain create does: `acceptEdits`, `auto` and `bypass`. `default`, `plan` and `dontAsk` (#528: it denies whatever no
rule has already allowed)
narrow or keep the ordinary posture and need only `create`. The line is escalation, not
"anything but the default": a principal permitted only to start sessions could not otherwise
reach `acceptEdits` or `auto` (reaching them on a live session takes the `keys` grant, ADR 188),
and the grant must not be quietly wider at create than it is afterwards.

**A driver may honour `bypass` for any caller that holds `send`, sandbox or not** (muster #283,
#655). On the terminal runtime the `send` grant is the boundary: a caller that holds it may start a
prompt-free session with no `sandbox`, and the local opencode driver follows the same rule — it
pre-approves every tool for a create that already required `send`, with or without a `sandbox`. A
create that names a `sandbox` this host cannot enforce is still refused `unsupported`, with the
capability's own reason, before any session exists; so is a create in a mode that cannot confine
one session (the opencode driver's shared mode). An operator who wants a stricter rule says so with
the machine's `createPolicy` (`access`, `sandbox`), which the service applies to both runtimes
alike. The posture is applied through that session's own runtime configuration and never a file
another session would read, and `state.permissionMode` reads `bypass` for it, including after a
service restart. A session that nevertheless stops on an ask the configuration did not cover reads
`waiting_input` with a `tool-permission` prompt, never `working`; the prompt's options are the three
answers `respond` takes (allow once, allow always, reject) and its nonce is the ask's own id, so
`respond` answers it through the runtime's permission-reply endpoint and refuses an answer meant
for an ask that has since been resolved (muster #296). A session stopped on the runtime's own
question reads the same way, with no `kind`, and `respond` answers it (muster #812, *A question on a
runtime with no screen*, below); a list of asks or questions that could not be read leaves the status as it was and says so in
`evidence`, because an unasked question is not the answer "none".

**A driver may offer `auto` as that posture with a guard attached** (muster #656). The local
opencode driver does: `permissionMode: "auto"` pre-approves every tool exactly as `bypass` does,
and the session loads the operator's plugins its definition names (`agentSpec.plugins`,
session-abstraction.md §2.1), which see every tool call and may deny one with a reason. It is listed
in `createPermissionModes` only while the machine has a plugin configured and the runtime line can
load one, needs `send` as `bypass` does (a revive too), and is refused `unsupported`, with the
reason in words and no `reason` field, where no plugin is named or loads, in shared mode, and where
no named plugin has a hook that sees a call before it runs (`tool.execute.before` on the 1.x line,
`execute.before` on 2.x). It is never started as `bypass`, a relaunch and a revive are judged the
same way, and `state.permissionMode` reads `auto`. The driver checks that the hook is there, not
what it decides: which plugins may be named is the operator's choice. What follows for a `bypass`
session in the paragraph below follows for an `auto` one.

**On the 2.x line, what that hook is not asked about is off in an `auto` session** (muster #798):
the script tool (`execute`), the automation tools and stored automations, and the tool that creates
a worktree. A tool server's tools are offered to the model directly. The project's own configuration
is not read, as in a 2.x `bypass` session; its `AGENTS.md` is. The create is answered only once
the runtime shows that every agent it lists denies those tools and that automations are off, and is
refused `unsupported`, naming the first agent and tool, where one does not: an operator agent that
allows everything refuses every `auto` start on that machine.

**A read of an env file is not asked about** (muster #882). The runtime's own default asks before
it reads a file named `*.env` or `*.env.*`, one in the working directory included. A `bypass` or
`auto` session's own configuration allows both patterns, on both lines, so such a session does not
park on the read. A `deny` for such a file that the project or an agent writes still wins. Which
paths outside the working directory a session may read is unchanged (below). An ordinary session
still asks.

**A repeated call is not asked about** (muster #966). The 1.x runtime asks (`doom_loop`) when one
model answer holds the same tool call three times over. A `bypass` or `auto` session's own
configuration allows it, so such a session does not park on it. The runtime has no deny that the
model reads: one ends the turn as failed. The question covered one answer only; the same call
repeated answer after answer was never asked about. An ordinary session still asks.

**A path outside the working directory is decided by the boundary, not asked** (muster #298). A
`bypass` session inside an enforced sandbox is configured so that a tool naming a path the sandbox
does not open is denied with an error the model can read, and a path the sandbox does open is
allowed, so an unattended session never parks on an ask that protects nothing: the sandbox already
refuses the same access through a shell. The rules are the sandbox plan's own paths, so a create's
`readPaths` and `writePaths` are covered, and they are written again at relaunch. A `bypass`
session with no sandbox is configured to allow a path outside its working directory too, so it is
not asked either: with no sandbox the `send`-gated grant is the boundary, exactly as for the
terminal runtime (muster #655). Without `bypass` the driver writes no such rule and an
ask still reads as `waiting_input`.

**A driver whose runtime ships a hosted provider of its own may not let a session fall back to
it** (muster #293). Measured: a session on a machine with no provider credential ran its first
turn on the runtime's built-in hosted provider and reported an ordinary idle — prompts, file
contents and tool output went to a third party nobody chose. The local opencode driver therefore
fails closed, by operator configuration and never by a request field: that provider is disabled
in each session's own runtime configuration by default (at create and again at relaunch), and
`FLEET_OPENCODE_PROVIDERS` names the only providers a session may use instead (naming the
built-in one is how an operator asks for it). An entry may also name single models: `provider/<model>`
or `provider/<glob>` allows only the matching models of that provider, and `!provider/<glob>` denies
them whatever else allows them (a deny beats any allow). The form to prefer is an allowlist of exact
models, because a name pattern is not a reliable mark of a model's terms — a hosted provider's
zero-cost models do not share a suffix, so a suffix deny does not keep them out. A malformed entry
stops the start, naming it. A create the policy leaves with no usable provider —
the runtime lists none that is allowed, or lists nothing at all — is refused `unsupported` with the
reason, before any session exists; so is one whose `model` is outside the policy, the reason naming
the rule that refused it. A create that names **no** model is refused when the model the runtime would
pick for it is outside a policy that names models, or cannot be learned (the policy then fails closed
and the refusal says to pin a model); a policy of providers alone never makes this check. Model rules
are enforced at these checks and on the turn's own record; they are not in the session's own runtime
configuration, which enables whole providers only. A
runtime that does not answer the catalog read at all is still "could not tell", and the create
proceeds. A turn that nevertheless ran on a provider outside the set reads as `idle` with
`lastTurn: {"outcome":"failed","reason":"…"}` naming the provider and model, never as an
unremarkable idle.

**`mcpConfig` names tool-server configuration files, by PATH.** Each entry is
absolute, and the flag is emitted once per entry rather than joined — a joined
list reaches the runtime as a single filename containing a separator, which
surfaces as a session missing its tools rather than as an error anybody can
read.

Paths, never inline configuration, and for a sharper reason than `contextRef`'s:
these files commonly hold the credentials their servers authenticate with, so
inline content would put a secret in an argv every process table on the machine
can read. A caller holding one in memory writes it to a 0600 file and names the
file — the same move `env` already forces.

A path the driver cannot read is a **refusal, not a start**. The runtime would
come up, fail to load it, and present a session that lists, reads and accepts
input while being unable to do the work it was created for — the same failure
`env` is already refused for, in the same words. A 201 for a session that is
quietly not what was asked for is worse than an error at the call site. On a
relayed create the paths belong to the PEER's filesystem and travel verbatim;
the machine serving the create is the one that checks them.

Nothing here reads, merges, validates or interprets the contents. A service that
parsed these would have begun to hold opinions about what a session may talk to,
which is a supervisor's judgement and §6's non-goal.

It requires the **`send` grant in addition to `create`**, like `permissionMode`
and for the same shape of reason: these configurations name servers the session
will LAUNCH, and between "may start a session" and "may start a session that
also starts these", the second is plainly the larger authority. The refusal names
the field, so a caller fixes one line rather than re-reading its whole request.

**`settings` carries launch-time runtime settings for the agent CLI** (muster
#247): a JSON object serialized onto argv as the CLI's `--settings '<json>'`. It
exists for the settings the CLI reads only at boot and from no environment
variable, so `env` cannot carry them — without a field a client that needs one
starts the process itself and misses everything the service wires in at launch.

With `permissionMode: "bypass"` any key is carried. **Without it only the keys on
an allow-list are** (#254; today `crossSessionInbound`, advertised as §3.1's
`launchSettingsOutsideBypass`): any other key is refused `invalid`, naming it, so
a session that still asks before acting cannot be widened by accident — and a
default-mode session relaunched with `resume` can still carry the setting it
booted with. It must be a JSON object (invalid JSON, `[…]`, a scalar, or more
than 4096 bytes compacted is `invalid`; `null` means absent); outside the
allow-list, keys are not interpreted. It requires the **`send` grant in addition to
`create`**, like `permissionMode`. Because the value is an argv element, it is
for launch-time switches only — never a credential; those go in `env` or a file
named by `mcpConfig`. A runtime with no CLI to hand it to answers `unsupported`,
and so does a peer that predates the field (§3.1's `supportsLaunchSettings`) —
or, for a non-bypass create, one whose `launchSettingsOutsideBypass` does not
list every key sent — before anything is started there.

When the create resolves to `permissionMode: "bypass"`, the terminal runtime's
driver also merges `"skipDangerousModePermissionPrompt": true` into these launch
settings (#601), preserving every other key and overriding a caller's `false`.
This suppresses the runtime's one-time acceptance screen even when
`isolateConfiguration` keeps the user-level setting out; other modes are
unchanged. If the merged document exceeds 4096 bytes compacted, the create is
`invalid` rather than launched without `--settings`.

Caller-supplied values that land in the agent's argv (`agent`, `model`, `effort`,
`resume`, `mcpConfig`) may not begin with `-`: the CLI would read them as flags,
which would turn a create grant into "run the agent with arguments of my
choosing". That guard is what a caller with no field for its tool servers used to
hit while smuggling the flag through a pin. `conversationId` lands in the same
argv and is covered the same way, structurally rather than by the same
leading-dash check: its UUID-shape validation (refused `invalid` otherwise)
already rules out anything that could be read as a flag.

```
GET /v1/machines/{machine}/sessions/{id}/environment?runtime=
→ 200 { "known": true, "shell": "...", "login": true, "interactive": true,
        "names": ["..."], "path": ["...", "..."],
        "serviceNames": ["..."], "servicePath": ["..."],
        "capturedAt": "..." }
→ 200 { "known": false, "reason": "..." }   ← a real answer, not an error
→ 501 unsupported, if the runtime cannot report one
```

What environment a session's process actually received. **`names` carries
variable names and never values** — the environment in question is the one
holding credentials, and a read that returned them would be a worse defect than
any it diagnoses. `path` is the one value present, because a search path is not
a secret and is the drift this endpoint was added for.

A runtime that builds a session's environment and inherits none (`acp`, muster
#936) answers with what the newest start of the session's agent was given:
`names`, `path` and `capturedAt`, with `login` and `interactive` false, since no
shell read it, and no `serviceNames` or `servicePath`.

`serviceNames`/`servicePath` are the same enumeration for the **service's own**
process, so a reader can see what the session's startup contributed rather than
only what it ended up with. An empty difference is the interesting case: it
means the startup files added nothing, which means an agent needing credentials
will start normally and fail at its first tool call.

`known: false` is an ordinary 200 (§5.7). "The session had no environment" and
"we never found out" are opposite answers, and a driver must not collapse them.
A third is said the same way, with its own `reason`: the session's environment was
withdrawn before its login shell read it, so the agent does not start (muster
#836, under `env` on the create above). A fourth is a record that holds the
session's `PATH` and whose variable names could not be listed, which happens when
a startup file leaves a `PATH` without the tools that list them (muster #974):
`known: false`, its `reason`, and that `path`, which is the cause.

```
GET /v1/machines/{machine}/sessions/{id}/turns?since=&limit=&startedAt=&runtime=
→ 200 { "turns": [ { "at": "...", "text": "..." } ],     ← oldest first
        "next": "<opaque cursor>" }
→ 200 { "turns": [], "next": "..." }      ← nothing (new): a normal answer to a poll
→ 400 invalid        limit outside 1..100 (refused, not clamped); startedAt not RFC 3339
→ 401 unauthorized   a principal table is configured and the caller lacks `send`
→ 404 not_found      no such session; or the session exists but no readable record
                     of its conversation could be identified (retryable: true)
→ 409 conflict       startedAt disagrees with the live session; or `since` was issued
                     for another conversation / points past the end of the record;
                     or the session is parked (muster #421): no read starts it
→ 501 unsupported    the runtime, or the peer's build, cannot read turns
```

Implemented by the terminal runtime and by `opencode` (muster #369). The unit is
one assistant entry of the runtime's own record — a line holding the agent's text
for the terminal runtime, an assistant message for `opencode` — and `pending`
exists only where there is a screen to read it from. A page from either is the
same shape and the same boundary. Only `opencode` can answer `409` for a `since`
whose message the record no longer holds, and `404 retryable` is the terminal
runtime's alone.

```
GET /v1/machines/{machine}/sessions/{id}/composer?startedAt=&runtime=
→ 200 { "text": "...", "composerDigest": "..." }   ← the unsent text, and the digest `discard` accepts for it
→ 200 { "text": "", "composerDigest": "" }         ← the composer was read and holds nothing
→ 400 invalid        startedAt not RFC 3339
→ 401 unauthorized   a principal table is configured and the caller lacks `read`
→ 404 not_found      no such session
→ 409 conflict       the composer cannot be read as a whole (clipped by the window, covered
                     by a dialog or a feedback panel) — never answered as "empty"; or startedAt
                     disagrees with the live session
→ 501 unsupported    the runtime, or the peer's build, cannot read a composer
```

The text is what `discard` compares against, and `composerDigest` is the same value
`state.composerDigest` publishes, so a read followed by a `discard` agree by
construction and a composer that changed in between is refused by `discard`'s own
digest check (muster #276). The text is served **only** here: never on the listing,
a single-session read or the event stream. It requires `read` and nothing else
(ruled 2026-10-09); each read is audited (who, which session, how many characters
left, never the text) and the response is `Cache-Control: no-store`.

What the session's own agent wrote — **assistant turns only** (muster #258;
session-abstraction.md §5.8 as narrowed by
`docs/adr/258-assistant-turns-read.md`). A turn is the text of one entry the
runtime recorded as a top-level assistant message. **Never returned, whatever the
record holds:** tool calls and tool results, file contents, the messages a human
or another session sent in, system and hook output, reasoning, a sub-agent's
entries, and the runtime's own synthetic notices. An entry that cannot be
classified with certainty is left out. The wire type has no `status`, `kind` or
`result`: a turn is what the agent said, not the service vouching for it, and
whether the session finished is `state`.

Without `since` the most recent `limit` turns (default 20, at most 100) are
returned. `next` resumes after what was returned — also when `turns` is empty, so
a poller always has a place to resume. A page may be empty while `next` still
moves forward when a long stretch of the record held no agent text; call again
until `next` stops moving. A turn longer than 64 KiB is cut and carries
`"truncated": true` and, when the runtime can continue it, an opaque `"rest"`
cursor (muster #1019; `docs/adr/1019-continuing-a-cut-turn.md`, the continuation of
`docs/adr/258-assistant-turns-read.md`). Sending that cursor as `rest`, without
`since` or `limit`, returns one turn: the next UTF-8-rune-safe chunk (at most
64 KiB) with `offset` the byte offset where its `text` begins, `truncated` and
another `rest` while more follows. A continuation is not a page: `"next"` is
present and empty, and `pending` is absent. Concatenating chunks in order gives
the whole turn. A rewritten or replaced turn is `409`; a malformed cursor is
`400`; read the turns again for a fresh page. A relaying machine accepts a peer's
continuation only as exactly one turn with `offset > 0`, and refuses an older
peer's page as `501 unsupported`.

`startedAt` is corroborated against the live session before anything is read, as
on `DELETE`; omitted, the read has the weaker id-only guarantee. **Authority:**
with a principal table the `send` grant — the one `input` and `respond` require —
and not `relay` for a peer target; the owning machine applies its own table to the
relaying machine (§5). Each read is audited (caller, session, number of turns
**in that page**, outcome, whether the read carried a cursor — `from=tail|cursor|rest` — and, for a
cursor read that was answered, whether the cursor moved — `moved=0|1` — and `took`
in milliseconds), never the text and never the cursor. A read with `since` returns
only what is new, so `turns=0` on a cursor read means nothing new, not turns lost.
Unrelated to `SessionState.turns`, the liveness count.

```
GET /v1/machines/{machine}/sessions/{id}/record?since=&before=&limit=&startedAt=&runtime=
→ 200 { "messages": [ { "at": "...", "kind": "text" | "reasoning" | "tool" | "image" | "summary",
                        "role": "user" | "assistant", "text": "..."?, "tool": {...}?, "parent": "..."?,
                        "model": "..."?, "media": "..."?, "truncated": true?,
                        "sender": { "kind", "name"?, "machine"?, "session"?, "person"?, "claimsRelay"? }?,
                        "labelLine": "..."? } ],   ← oldest first
        "next": "<opaque cursor>", "format": 1,
        "hasOlder": true | false?, "prev": "<opaque cursor>"? }
→ 200 { "messages": [], "next": "...", "format": 1 }   ← nothing (new): a normal answer to a poll
→ 400 invalid        limit outside 1..100 (refused, not clamped); startedAt not RFC 3339;
                     `since` is not a record cursor (a `turns` cursor is not one);
                     `before` is not a record `prev` cursor; `since` and `before` together
→ 401 unauthorized   a principal table is configured and the caller lacks `record`
→ 404 not_found      no such session; or the session exists but no readable record
                     of its conversation could be identified (retryable: true)
→ 409 conflict       startedAt disagrees with the live session; or `since` or `before` was
                     issued for another conversation / points past the end of the record
→ 501 unsupported    the runtime, or the peer's build, cannot read a record; or `before`
                     against a peer whose build predates backward paging
→ 501 unsupported    reason "record-off" — this machine's operator refused the route
                     (`refuseRecordReads`); no grant would help
```

A session's record, oldest first (muster #441; session-abstraction.md §2.16 as
settled by `docs/adr/441-a-sessions-full-record-is-read-under-its-own-grant.md`).
It is a route of its own beside `turns`, with its own wire type, its own cursor
and its own grant, and `turns` is unchanged. A message is `{at, kind, role, text?,
tool?, parent?, model?, media?, truncated?, sender?, labelLine?}`; `format` is `1` and changes only when
a key is renamed or removed, so a client skips a `kind` it does not know.

A user `text` entry that this service delivered carries `sender`, and `labelLine` when a label
line was written into the text (muster #738; session-abstraction.md §2.16 has the rules). Both are
read from the input audit of the machine that owns the session, so they end with its retention,
and a relaying machine passes on what the owner answered. A peer built before them, as owner or as
relay, leaves both out. While a send on the terminal runtime has not yet checked which line its
message became, every page ends before that entry — forwards, backwards and the newest page — and
`next` stays before it; the hold lasts at most ten seconds from the first read that meets the
entry, and never past the send itself; a `session.record` says when it ends (§2.16).

**What a runtime emits is the allow-list of its own reader**, held where the record
is read and nowhere downstream. The terminal runtime emits (muster #442, ADR 442):
`text` in both directions (the assistant's prose by the same predicate as `turns`,
with `model`; what a person typed, a top-level user entry of human origin that is not
the runtime's own markup, with or without images); a slash command a person sent, as a
`text` of role `user` reading `/name args` (muster #881: the runtime's tags are removed
and never served; a command the runtime runs itself is served once, from its
`local_command` echo, never its output; a name without a slash is the model invoking a
skill and is left out); `reasoning` when the runtime wrote
it out; `tool` for any tool's call, paired by exact id with its result; `summary` for
a compaction; `image` carrying a `media` reference (the person's attachments and the
images a tool returned); and `parent`, the id of the call that started a delegated
sub-task, on every entry the sub-task wrote. Meta and hook output, attachments, queued
placeholders, a message another session sent in, a user message that mixes text with a
block that is neither text nor an image, and any entry the reader cannot classify with
certainty are left out. The `opencode` runtime reads a record too (muster #443): the same
kinds, one entry per part of a message rather than per message, no `parent` (its sub-tasks are
sessions of their own), the settled parts of a message still being written, and a running call
sent once and again, complete, under the same `tool.id`; it declares `readsRecord: true`. The
`codex` runtime reads one too (muster #931, ADR 901 § 7), from what its server said: `text` in both directions (a
plan is an assistant's `text`), the summary of a `reasoning`, `tool` for commands (`Bash`), file changes
(`apply_patch`), calls of tool servers (`mcp__<server>__<tool>`) and what was asked of a sub-agent, and a fixed sentence
as the `summary` of a compaction. A call the guard refused is a `tool` entry with `status: "error"`, the guard's
reason as its result and the name `unknown`, because Codex does not name it. It has no `image`, no `model` and no
`parent`: a sub-agent's own entries are left out. An entry comes when it is whole. A call that never ends is closed with
`status: "error"` when its turn ends, a command when its server ends. The
test stub declares `readsRecord: false` and answers `501`.

An Agent Client Protocol runtime reads one as well (muster #895, ADR 805 § 3), from the same kind of journal: what
the service sent as `text` of the user, the agent's messages as `text` and its thoughts as `reasoning`, a plan as
`text` with a line per step, `tool` entries, and a `system` entry for a turn that did not end as it should, whose
`error` is the protocol's stop reason or `error` and whose text is the service's own. There are no `image` or
`summary` entries. A message of the agent's is there once it is whole, which is when a tool call, a plan or the end
of the turn follows it. A call that is there already when the agent asks permission for it is given to a `since`
read again, still `running`, with the input the request added (muster #954). After the journal's bound dropped records the oldest page starts with a `system` entry
saying that earlier entries are gone, and a cursor behind them is `409`.

**A `tool` message is updated by id.** A call goes out where it was recorded with
`tool.status: "running"` and no result unless the same page reads the result too; a
later page that reads the result carries the same message again, complete — the same
`tool.id`, the call's own `at`, in the position of the result. **A `tool` message
whose `tool.id` the client holds replaces it**; `at` is therefore not monotonic within
a page. `status` is `running`, `completed` or `error`. A result is attached only to
the call with exactly its id (the first result only); one that cannot be tied to its
call is omitted. `input` is the raw JSON the runtime recorded; over 64 KiB it is a JSON
string of its leading part and the message is `truncated`.

**Whether a written file existed** (muster #530). A `tool` message may carry
`tool.fileExisted`: `true` when the call replaced a file, `false` when it created one.
The `opencode` runtime sets it on a completed `write` call it reports the fact for. It
is absent while the call runs, on a failed call, on every other tool and from a runtime
that does not set it — the terminal runtime does not; its `result` text already says
which it was. **Absent is not `false`:** a client says neither "created" nor "updated"
then. `result` is the runtime's own text either way.

The cursor is opaque, bound to the conversation it was issued against, and its own:
it is `400` on `turns`, and a `turns` cursor is `400` here. It holds a position in
the conversation's record and in each sub-task that still needs one, so it can be a
few hundred bytes (it names at most 64 sub-tasks); a page may end inside a line, and
`limit` bounds what a page carries. Without `since` the most recent `limit` entries
(default 20, at most 100) are returned across the conversation and its sub-tasks,
merged by time; `next` is returned even when `messages` is empty.

**A read that finds nothing new may skip the runtime** (muster #558). The cursor given as
`since` is the whole validator: no parameter is added and no new answer exists. A read with
`since` that the runtime has produced nothing after is `200 {"messages": [], "next": …}`, and a
driver MAY give that answer without reading the record when it holds evidence that the record has
not moved since it last answered from the same cursor. The evidence is the driver's own and is
never the caller's: for the `opencode` runtime, an attached event stream that has announced no
record change and no write of the driver's own since, and an answer under 30 s old. Without such
evidence the driver reads. The checks that need no read (an unknown, parked or exited session; a
`startedAt` of another incarnation) are made either way, so a short answer never hides one. A
relaying driver forwards `since` unchanged and so gets the short answer from the peer.

**Backward** (muster #529, `docs/adr/529-the-record-is-read-backward-with-a-before-cursor.md`).
A page read without `since`, and a page read with `before`, carries `hasOlder` — whether the
record holds entries before the page; **false is exact**, true means there may be, and the
page it leads to can be empty and then says false — and, exactly when `hasOlder` is true, `prev`,
an opaque cursor. `before=<prev>` returns the `limit` entries before the place it names, oldest
first, with the same grant, content audit and refusals as any record read. `before` is its own
cursor: a `next` is `400` as `before` and a `prev` is `400` as `since`. A page read with
`before` has `next: ""` (it does not move the forward cursor); a page read with `since` carries
neither `hasOlder` nor `prev`. A `tool` message is served once, complete, at its result's place,
and a call whose result lies at or after the cursor is not served again `running` behind it.
A peer built before this ignores `before`: a relay that gets a page answering `before` with no
`hasOlder` returns `501 unsupported` rather than handing on the newest page again. A text field over
64 KiB is cut on a rune boundary and carries `"truncated": true`. `startedAt` is
corroborated against the live session before anything is read, exactly as for `turns`.

```
GET /v1/machines/{machine}/sessions/{id}/record/media/{ref}?startedAt=&runtime=
→ 200 <the image's bytes>   Content-Type: image/png | image/jpeg | image/gif | image/webp
                            Cache-Control: no-store, X-Content-Type-Options: nosniff
→ 400 invalid        startedAt not RFC 3339
→ 401 unauthorized   a principal table is configured and the caller lacks `record`
→ 404 not_found      no such session; or its record cannot be identified yet (retryable: true);
                     or the reference is unknown, malformed, issued for another conversation,
                     expired, or names something that is not an image the reader admits
                     (retryable: false — one answer for all of those)
→ 409 conflict       startedAt disagrees with the live session
→ 501 unsupported    the runtime, or the peer's build, carries no images
→ 501 unsupported    reason "record-off" — this machine's operator refused the route
```

One image of a session's record (muster #442; session-abstraction.md §2.17), by the
`media` reference an `image` entry of the record carries. It is the record route's
sibling and shares everything with it: the **`record` grant** (nothing else stands in
for it, and a principal that holds only `record` is served), **the switch** (`refuseRecordReads`),
`startedAt` corroboration and the relay (the owning machine applies its own table to the
relaying machine, and a relay passes the bytes only after checking they are an image of
a type named above, at most 16 MiB). **Audit:** every read writes one `audit: content-read`
line with `route=GET …/record/media/{ref}` — the route pattern, never the reference —
`entries=1` when an image left, `0` otherwise, and `bytes=` the image's size when one
left. A media read has no read kind and no page limit, so it carries neither. A
reference is a place in the
runtime's record bound to the conversation it was read from, holds no content or path,
and is valid as long as the record holds the entry; it stops working when the
conversation is replaced. A reference handed to another session is `404`, as is every
other way it can fail.

**Authority.** With a principal table the `record` grant (§5) — not `read`, not
`send`, not `relay` — and nothing is implied by anything else. Without one a valid
token is the credential, as for `turns`. The owning machine applies its own table to
the relaying machine. **The switch:** `"refuseRecordReads": true` in the config file
(read at start) refuses the route wholesale on that machine — local, peer target and
relayed in alike, whatever the caller holds — with `501`, `reason: "record-off"`; the
grant is checked first. **Audit:** every read writes one `audit: content-read` line —
caller, session, number of entries, outcome, the read kind and page limit
(`from=newest|since|before limit=<n>`), the bytes served (`bytes=<n>`, a served read
only) and `took=` — never the content, a cursor or a model; a refused caller leaves a
`DENIED` line, and a read relayed to a peer is audited on each machine. The response
is `Cache-Control: no-store`.

**What a session sent** (muster #739;
`docs/adr/739-what-a-session-sent-is-read-under-the-record-grant.md`; shapes in
session-abstraction.md §2.18).

```
GET /v1/machines/{machine}/sessions/{id}/sent?limit=&startedAt=&runtime=
→ 200 { "messages": [SentMessage], "truncated"?: true }
→ 400 invalid        limit outside 1–200, or a startedAt that is not a time
→ 401 unauthorized   the caller lacks `record`, or is a session
→ 404 not_found      there is no such session
→ 409 conflict       the session under that id is not the one that started at `startedAt`
→ 501 unsupported    reason `record-off`: the operator's switch
→ 504 unreachable    retryable: which session is under that id could not be verified
```

Every send the session made with **its own credential**, replies included: a send
through a shared token cannot be tied to a session and is not listed. The newest
`limit` (default 50), oldest first. A machine keeps at most 200 per session and
2000 in all, for 30 days, at most 16 KiB of text per message and 1 MiB of text in
all; past that the oldest texts are dropped first (`textDropped`) and the entries
stay. A session started again under the same name, or resumed with a new
credential, starts with an empty list. One resume keeps it: the service's own
paced relaunch (§3.5) moves the list to the session that replaced the one it
closed (muster #978). Entries that moved can be older than the session's
`startedAt`, and the 200 count the moved and the new ones together. A send
answered with an existing hold on the same machine is the same send and is listed
once.

The entry is written before the driver is asked, so a send under way reads
`sending`, and one that was under way when the service stopped reads `unconfirmed`,
or `held` where a queue has it. A held message changes when its hold ends. An
answered request names the answering message; `stopped` is the receiving session
having stopped for good without replying (§3.4), and a late reply still reads
`answered`.

It is served by the machine that owns the **sending** session, from its own store.
A peer's session is relayed to the machine that owns it, which applies its own
table to the relaying machine, as for the record. **Authority, switch and audit are
the record route's:** the `record` grant and nothing else; `refuseRecordReads`
refuses it, and while it is on a machine keeps no text of new sends; every read
writes one `audit: content-read` line with `from=sent`, never the text. The
response is `Cache-Control: no-store`.

**A held message on a peer.** The machine of the sending session sends
`Fleet-Delivery-Id` (§5) on the relayed send or reply, carrying the id of its
entry. The machine that owns the target keeps it with the message, adds `message`
(§2.4 of session-abstraction.md) to the receipt, and, if it held the message, says
how it ended when it does:

```
POST /v1/machines/{machine}/sent/{message}/outcome
{ "state": "released"|"expired"|"cancelled"|"refused"|"ended", "outcome"?, "reason"?, "holdId"? }
→ 200 Ack
→ 400 invalid        a state or outcome outside the sets
→ 404 not_found      no such message was sent to the caller's machine
```

`machine` is the sending session's machine and `message` the id it gave. The route
takes the `send` grant and, with a principal table, only the peer the message went
to; a session never reaches it. A report names one entry and also any other entry
to that peer answered with the same hold. Reports are kept on disk and repeated
until answered, the message is unknown, the route is missing, or 30 days pass, so
neither a restart nor a lost connection loses one. Where no report can come (a peer
built before this, one that cannot send back, or one this machine does not let
send), the entry stays `held` and says why in `noUpdate`.

```
GET /v1/machines/{machine}/sessions/{id}?runtime=
→ 200 { "machine": "...", "id": "...", "name": "...", "runtime": "...",
        "cwd": "...", "agent": "...", "model": "...", "startedAt": "...",
        "attach": { "kind": "multiplexer", "target": "...",
                    "command": ["...", "..."], "readOnly": ["...", "..."],
                    "shared": true },
        "conversation": { "known": true, "id": "...",
                          "source": "derived", "evidence": "..." },
        "resumeOutcome": { "requested": "...", "honoured": false,
                           "evidence": "..." },
        "identityAssertion": { "asserted": "...", "drifted": false,
                               "evidence": "..." },
        "marker": "...",
        "state": { "status": "working", "confidence": "inferred",
                   "evidence": "...", "since": "..." } }
```

`attach` (§2.8) is how a **human's** terminal reaches the session. `command` is
argv to run *on that session's machine*; the client composes any remoteness
itself, because this service knows which machine it is and not how you reach
it. Prefer `readOnly` whenever the user asked to watch rather than to take
over — the two are different attachments, and offering the wrong one shares a
live keyboard with a running agent. Absent means the driver has no answer,
which is a real answer (§5.7).

`conversation` (§2.9) names the record the **runtime** keeps of this session's
conversation — the one source here that is not the process describing itself.
It has three states and they are not interchangeable: the field **absent** means
nobody looked, `known: false` means somebody looked and could not tell (an
ordinary 200, with the evidence saying why), and `known: true` carries the
identifier plus a `source` saying whether it was matched or dictated. A caller
that reads the absent field as "this session has no record" has turned a driver
without a record store into a finding about somebody's session.

`resumeOutcome` (§2.10) is present only when this session's `create` set
`resume`, and says whether that was actually honoured — never assume it from
a create that merely returned 201, because a resume can be silently ignored
under load and the create still succeeds on a fresh conversation (muster
#72). Absent means no resume was requested; `honoured` absent (with
`evidence`) means the session's own `conversation` has not resolved yet, not
a "no"; `honoured: true`/`false` is the verdict once it has.

`identityAssertion` (§2.14) says what identity **this machine** last asserted
for the session, and whether the runtime still carries it — machine-readable,
where before this fact only reached a caller as prose inside `state.evidence`
(muster #97, #102). Absent means this machine asserted no identity for
this session at all (adopted or foreign); `drifted` absent means an identity
was asserted but not yet corroborated against a live read; `drifted: false`
means the runtime carries it as of this read; `drifted: true` carries
`carried`, naming what it holds instead. The repair, when this machine
attempts one, lands on the *next* read, not this one — a single
`drifted: true` is not a permanent condition.

`marker` (session-abstraction.md §2.1, **deprecated**, muster #934: the icon is
at the end of `name`, read it there) is the marker the session's `create`
applied — sent as `marker` and ending the resolved name — so a caller groups
sessions by type without a suffix test on `name` (muster #165). It is
read-only: no route writes it, and `POST …/labels` cannot touch it, because it
is not a label. A rename keeps it. It travels through a peer relay like every
other field on the session. Absent means this machine holds no such record,
never that the session is untyped.

```
POST /v1/machines/{machine}/sessions/{id}/input
{ "text": "...", "submit": true, "resumeIfStranded": false, "replaceIfStranded": false,
  "expect": "<composerDigest>",
  "from": { "agent": "...", "session": "...", "relayOfHuman": false },
  "route": "auto" | "terminal" | "<module>" }
```

**The body's shape is checked before any driver is resolved (muster #320).**
`text` is required and must not be empty (a missing or `null` `text` reads as
empty): the refusal is `invalid` (400), its message says `text` is required,
and nothing is delivered. A field the request does not define is `invalid`
(400) too, with the field named and `text` named as the field a message goes
in — it is never ignored, so `{"prompt": "..."}` (the name `create` uses) cannot
be read as an empty send. The defined fields are exactly those in the shape
above. A `resumeIfStranded` retry repeats the same text and so needs no
exception.

The session id in the path is at most 512 bytes (muster #638). A longer one is
`400` `invalid` before anything is recorded, audited or relayed, on this route
and on every call served as it (§3.4).

**`submit` (muster #257) defaults to `true`.** An absent (or `null`) `submit`
means the text is submitted; only an explicit `false` stages it in the
composer without submitting. Before #257 an absent `submit` read as `false`.

**`route` (muster #184) is optional and chooses the delivery path.**
Absent, `""` and `"auto"` mean the same thing. A value outside the accepted set
is `invalid` (400) naming every accepted value, before any driver is resolved.
The accepted set is `"auto"` (or omitted), `"terminal"` and — since #185 — the
name of each optional external delivery module this machine has **enabled**
(`<module>` above). The former `"inbox"` route was removed (muster #600) and is
an ordinary unrecognised value: `400 invalid`, "route "inbox" is not
recognised", with the accepted values named and nothing sent.

**A live lane is the session's only input path (muster #257).** A session
holds a *live lane* when `delivery.clientConnected` reads `true` on a session
read. While it does, every `/input` is delivered by the lane's module or
refused with nothing written; it never reaches the terminal. The terminal path
remains for a session with no live lane. `/discard`, `/keys` and `/respond` are
unchanged: dialogs and recovery still go through this service.

| `route` | Who | Session with a **live lane** | Session with **no live lane** |
|---|---|---|---|
| `auto` (default) | a principal holding the **human-relay** grant, or a trusted relay's assertion of it | that module — the message arrives as the user's own turn, **unlabelled** | the terminal, **unlabelled** |
| `auto` | a principal whose honoured **acting person** is listed in its `humanRelayFor` (#524), or a trusted relay's assertion of it | that module — **unlabelled** | the terminal, **unlabelled** |
| `auto` | anyone else | that module, **with the sender label** | the terminal, **with the sender label** |
| `terminal` | any caller | **refused**, nothing written | the terminal (labelled unless the caller is a human relay) |
| `<module>` | any caller | that module — or a **refusal**, never a downgrade | **refused**, nothing written |

On a session with a live lane these shapes are `refused` with nothing written
and a `reason` that names the lane and says to send without them: an explicit
`route: "terminal"` (from any caller, a human relay included), `submit: false`,
`resumeIfStranded` and `replaceIfStranded`. The same refusal answers a send
whose text this service itself left stranded in the composer: it is not sent
through the lane as well (it would arrive twice) and not resumed. The reason
says to clear the composer with `discard` and send again. A send whose lane
stopped being usable between the check and the write is refused too ("send
again"); the next send, finding no live lane, takes the terminal. Each refusal
is counted under `route.refused.lane_live` (split by the shape asked for) and
`route.refused.lane_lost`, so a deployment can be watched for callers still
asking for the terminal.

An `auto` send that would be carried by the terminal is also `refused`, with
nothing written, while an earlier write to the same session's lane is still
unresolved (#586): a lane write the module could not confirm may have just
started a turn, and typing into that start-up is where a submit is lost. The
`reason` names the module and when the earlier write was made, and says to send
again. The hold ends when the module or the session's transcript settles the
earlier write, or two minutes after it was written, whichever is first; an
explicit `route: "terminal"` is the caller's own choice and is not held. It is
counted under `route.refused.lane_unresolved`.

- **`auto` takes the live lane or the terminal (#257).** The
  `route.auto_fallback` counter is retired.
- **The label is mandatory for everyone but a human relay, on every route.** A
  caller that does not name itself is labelled with the one fact the service
  holds — the authenticated principal (on a trusted relay, the principal the
  request was made on behalf of), then the machine where the request entered. A
  caller's own `agent` and `session` are never replaced while the label prints.
  **When they would leave no label line (muster #787)**, for example when one
  holds a code point the service's Unicode tables do not assign, they are
  changed as far as the line needs: a `session` that does not print is dropped,
  an `agent` that does not print reads `unidentified`, and a part that does
  print stays. The machine is dropped only if the line still does not print.
  The changed values are what is delivered and what crosses to a peer. This
  holds for an explicit `terminal` and for a module route as well (since #257 they are
  labelled, not refused): an agent's send is never recorded as human-typed
  input, which is what #180 M8 guaranteed.
- **The human-relay fact is never inferred from anything a caller sets** — not a
  header, not `from`, not `relayOfHuman`. It is the principal's own configured
  grant, or a trusted peer's assertion of it (session-abstraction.md §13, #180
  L3). ⚠️ With no principal table configured every caller presents the one
  shared token, nothing tells a relay from anyone else, and the relay assertions
  are honoured as they always were: on such a machine the rule above holds only
  as far as the token does.
- **A listed person is a human relay too (muster #524).** A principal may carry
  `humanRelayFor`, a list of `"<id>@<issuer>"`. An `input` through it is delivered
  as a human relay — unlabelled, a leading `/` allowed, `humanRelay: true` and
  `person` in the audit — only when its acting-person claim was **honoured**
  (§5, `acting-person`) **and** names a listed person. The principal's other
  sends stay labelled: a person who is not listed, a request with no person, a
  claim that was dropped. Nothing a caller sends decides it; the claim is matched
  against configuration. A listed entry on a principal without `acting-person`
  can never match (`doctor` row `principals.human-relay-for` says so), and on a
  principal that already holds `human-relay` it narrows nothing. A machine with
  no principal table drops every claim, so it never takes this path.
- **A machine may retire every vouched path (`humanRelay`, muster #566).** The
  config file's per-machine `humanRelay` is `"grant"` (the default, and what an
  absent key means) or `"proof-only"`; any other value is refused at start, as
  is `"proof-only"` with no `humanProof` block (nothing would verify). Under
  `"proof-only"` the `human-relay` grant, every `humanRelayFor` entry, a trusted
  relay's `Fleet-Human-Relay` assertion (both `1` and `person`) and the
  shared-token relay of a machine with no principal table are **retired**: none
  makes an input a human relay, and the two human-relay rows of the route table
  above no longer match (the input is labelled). Only a valid
  `Fleet-Human-Proof` (§3.3) makes an input the user's own turn. Verb grants are
  unchanged, and the `remote-control` grant still unlocks `/rc` and
  `/remote-control` through `input`. The mode is read at start; changing it
  needs a restart.
- **A decline before any byte is written never becomes a different path.** Once
  any byte has reached a module's lane the message may be in the receiver's
  hands, and it is **never sent down the other path**: see the receipt below.
- **`route` travels through a peer relay** as `""` for auto and as itself
  otherwise. **A human relay's `auto` crosses as `auto`** (#257), together with
  the human-relay assertion, and the machine that owns the session decides: its
  live lane, else its terminal. (Before #257 the entering machine rewrote it to
  `terminal`, so it could never reach a lane on another machine.) A listed person's input (#524) crosses as `Fleet-Human-Relay: person`: the
  entering machine's own `humanRelayFor` decided, and `1` stays the form for the
  grant. Under `humanRelay: "proof-only"` the owner ignores either assertion (an
  entering machine in that mode sends neither), and only a proof travels, which
  the owner verifies itself. The owning machine honours `person` only when the
  claim travelling with it is honoured there as well — the relaying machine must
  be a configured peer **and** hold `acting-person` on the owner. A peer without it has the claim
  dropped and the input is labelled; a peer built before #524 does not know the
  value, ignores it, and labels the input. A peer built
  before #257 receives the same `auto` plus the assertion; an entering machine
  built before #257 still sends `terminal`, which a new owner refuses on a live
  lane, so upgrade peers together. A peer built before #600 may still accept the
  removed `"inbox"` value; this machine does not, and a request naming it is
  refused here before it is forwarded. The caller gets that answer, never a
  downgrade.
- **A module route (muster #185)**: `submit: false`, `resumeIfStranded` or
  `replaceIfStranded` is `invalid` (400), because a module has no composer; and
  a forced module the session cannot use right now — not live for this session,
  unavailable, refused the runtime build — is a **refusal with nothing written**,
  never a fall back to the terminal. A module that reports it cannot verify its
  peer (`peerCheck: false`) is treated as not live: nothing is delivered without
  that check. `auto` on a session whose lane is *not* live (degraded, or the
  session never had one) is carried by the built-in path.

**`from` (muster #158) is optional and labels the message with its
sender.** Absent means the service labels the message itself for any caller that
is not a human relay (`route`, above, #184) and leaves it unlabelled for one that
is — before #184 absent meant unlabelled for everyone. The
label is `agent · session · machine`, with empty parts skipped, and it reaches
the receiving session as follows:

- **On the terminal path** the label goes on as one short first line,
  `[from: …]`, added after the runtime-syntax guard has judged the caller's own
  text. The name in it is normalised to a single printable line with no bracket
  other than round ones (muster #638); a name that normalises to nothing adds no
  line at all, which only a human relay's `from` can be (`route`, above). A
  message that records a request reads `[from #<number>: …]` (§3.4). A lane and the `opencode` runtime carry the same first line.
- **The name on that line is at most 64 code points (muster #760).** A longer
  `agent · session · machine` is not cut from the end. `agent` is cut first,
  then `session`, each to no less than 16 code points, and `machine` only when
  those two are not enough. A cut part ends in `…`; a label that fits is not
  changed.
- **A proven turn may name its person (muster #604).** When the input is a
  valid `Fleet-Human-Proof` (§3.3), it is delivered with no `[from: …]` line; on
  a machine whose host has said more than one person holds sessions there
  (`humanProof.people`, `count > 1`), the terminal path puts a first line
  `[person: <name>]` in the same normalised form as `[from: …]` (round brackets
  kept). The name is looked up in the host's file by the proof's person id; an
  unlisted id, or a name that normalises to nothing, reads `[person:
  unidentified]`. `[from: …]` wins — a labelled send is never also given a person
  line — and the line is added after the guard, so a slash command is never
  prefixed. The proof's id stays in the audit (`person`, `via: "proof"`); no
  caller field decides any of this.

The three caller fields are **unverified statements**, and the label must not
be read otherwise:

- `agent` and `session` are the caller's own claim. Under a single shared
  token nothing distinguishes one bearer from another (`Caller.Principal` is
  provenance, not identity), so a service carries them and cannot check them.
- `relayOfHuman: true` adds one line to the text saying the sender states it
  is relaying an instruction from the human operator. It is a **label, never
  authority**: it must not change what the receiver is allowed to do, and no
  grant, policy or routing decision in this service reads it. Making it
  verifiable would need a credential only a human holds — out of scope here.

**`from.agent` is at most 256 bytes and `from.session` at most 512 (muster
#760).** A longer one is `invalid` (400) on `…/input` and on a reply (§3.4),
checked before anything is stored: nothing is delivered, held or recorded.

**`machine` is stamped by the service; a caller-supplied value is ignored.**
It is the machine where the request entered the fleet. On a relayed hop the
entering machine forwards its own stamp as `from.machine`, and the owning peer
keeps it only because the request arrives as a relay (it carries the
on-behalf-of assertion) and only when it names one of that peer's configured
peers — the same trust bound as the on-behalf-of assertion itself. Otherwise
the machine is omitted, never guessed.

A `resumeIfStranded` retry repeats the same `from` as well as the same text:
on the terminal path the record of what was delivered includes the label line.

`resumeIfStranded` completes a delivery that returned `unknown` — the text
reached the composer and could not be confirmed. The service submits it only if
its own record says that text is what it delivered there; text it did not place
is never submitted. Send the same text: this finishes one delivery rather than
starting another.

**The service finishes it itself (muster #589).** A sender no longer has to
retry. While the session reads `waiting_input` with `waitingOn: unsent-input`
and `strandedDelivery: true` — the composer holds text the service's own record
proves it delivered, whether the live record, the longer-kept record of a lapsed
strand, or the provisional record of a `queued` delivery the runtime handed back
(#240) — the service submits it, once, as the same guarded action a
`resumeIfStranded` retry performs, and writes an input-audit record with
`direction: "finished"`. It finishes that one delivery and starts none: a
person's text of any length, text the record does not prove, a session that is
working, and a session that cannot be read are left untouched, and the session
keeps reading `unsent-input`. A finish that does not resolve is repeated a few
times and then left, with the record kept, so a sender's `resumeIfStranded`
still works. Sends held behind the text (#588) are released once the composer
clears. Only the machine that owns the session finishes it.

Before a terminal-path send answers `unknown` it acts on its own two doubts once
(muster #585), inside the same call and under the session's composer lock. If
the first look for the text in the composer runs out, it looks for one more
window; the submit key is pressed only if that look attributes the text to this
delivery, by the same evidence as the first. If the submit key was pressed and
did not register while the composer still positively shows this delivery, it is
pressed once more and confirmed the same way; a submit that registered late
leaves the composer empty and is never pressed again. A delivery still unsent
after that answers `unknown` — never a success — naming the composer's digest
when it could be read, and keeps its record for `resumeIfStranded`.

**`replaceIfStranded` (muster #112) is the door out when the caller wants
DIFFERENT text instead of finishing the old delivery.** `resumeIfStranded`
only ever completes the delivery already sitting in the composer — a caller
that wants to send something else has no use for it, and until #112 had no
other way in either: the busy-composer refusal below applied even though the
service's own record showed the "human typed" attribution was wrong. With
`replaceIfStranded` set, and when the service's own record shows the
composer holds a delivery **this service itself placed** there (never on the
strength of any other evidence — a human may have attached and typed since,
and the service cannot compare pasted bytes to rule that out), it clears that
text and delivers the new text in its place. Both flags set at once is a
contradiction — asking to finish the old delivery and replace it in the same
call — and is refused outright rather than picking one silently.

A refusal that reaches this path distinguishes three cases a caller could not
tell apart before #112, all previously collapsed into one message asserting a
human was typing:

- **the service's own record shows this composer holds a delivery it placed,
  and the new text is identical to it** — resend with `resumeIfStranded` to
  finish that same delivery, not `replaceIfStranded`.
- **the service's own record shows this composer holds a delivery it placed,
  and the new text is different** — this is the case that used to have no
  answer. `resumeIfStranded` would finish the OLD delivery; `replaceIfStranded`
  discards it and delivers the new text; `discard` (below) clears it without
  delivering anything.
- **no matching record exists at all** — with *neither* flag set, this is
  still the original, unchanged answer: the composer may hold a person's own
  unsent draft, and this service will not guess otherwise. With either flag
  set, the **draft rule** below decides.

**The draft rule (#180).** The service never clears or submits text sitting in
a composer unless (a) its own record proves the text is its own stranded
delivery, or (b) the call carries `expect`, the composer's current digest
(`composerDigest` on a session read), proving the caller saw what it asks to
have cleared. Otherwise it refuses and the text stays. Concretely:

- `resumeIfStranded` submits a stranded delivery only while the service's
  record matches the composer — by the digest it took at strand time, by the
  text itself read back row by row, or, for a paste the runtime collapsed to a
  `[Pasted text #N +L lines]` summary, by the marker it saw that paste land as.
- The service submits such a delivery on its own, with no `resumeIfStranded`
  (muster #589), under exactly these proofs and only while the session is idle
  with the text in its composer; it never needs, and never uses, `expect`.
- A record that lapsed (after `strandedRetention`, 30 minutes) or was
  replaced by a newer strand is kept longer as proof only: when the composer
  still holds exactly that text, either flag clears it and delivers this
  call's text — muster #135's case.
- For any other composer text, either flag needs `expect`; with a matching
  `expect` the service clears exactly that content and delivers this call's
  text. A non-matching `expect` refuses — the composer changed after it was
  read.
- `replaceIfStranded` on the service's own stranded delivery whose content
  has since changed (a person may have edited it) needs `expect` too.

Every refusal under the rule carries the composer's current digest and both
ways forward (`replaceIfStranded` with that `expect`, or `discard`). The
response still carries a refusal, never the foreign text delivered, if a
permitted clear does not fully succeed (a `#87`-proven-futile residue, or a
partial clear). `expect` has no effect without one of the two flags.

```
POST /v1/machines/{machine}/sessions/{id}/discard?expect=<composerDigest>&startedAt=&force=
→ 202 { "accepted": true }
→ 409 if the digest does not match what is there now, or none was supplied
→ 409 also if the clear could not be confirmed to have finished — the message
  says which of three things happened: the composer is unchanged and this is
  the first time (safe to retry with the same digest), the composer is
  unchanged and a PRIOR full clear pass already proved retrying does nothing
  (do not retry with the same call shape — see `force`, below), or the
  composer is now damaged (re-read before doing anything else; do not retry
  blind)
→ 409 also if the composer is taller than the driver's capture window, or its
  opening fence is above the visible pane — its content could not be read in
  full from rows the driver can trust, so neither "already clear" nor a
  corroborated clear is honest; retrying with any `expect` or `force` gets the
  same refusal (muster #149, #169)
```

Removes unsent composer text without submitting it. `expect` is
`state.composerDigest` from a read, sent as the **query parameter** shown above
— not a JSON body field, even though `composerDigest` is also the name of a
field in the read response that produced it. It is **required when there is
text**: this deletes somebody's typing, and a caller that has not seen the
current text has no business removing it. An already-empty composer returns
202, so a retry after a timeout is safe.

`force=true` (muster #136) authorises a stronger clear mechanism, but
**only** once a prior call has already been refused as proven-futile against
this exact residue (see below) — it has no effect on a first attempt, and a
driver may ignore it entirely before that point. It never relaxes `expect`:
the digest requirement above is unconditional whether `force` is set or not,
because a forced clear is *more* destructive than the ordinary pass, not
less.

A driver that cannot confirm its own clear keystroke finished reports that as
409 too, never 400: the request was well formed, and a keystroke failing to
land is not the caller's mistake to fix by resending the same bytes. Three
outcomes share that 409, and need three different next steps:

- **unchanged, first pass** — the composer reads exactly what the caller
  already corroborated. Nothing was destroyed, so retrying with the same
  digest is exactly as safe as the first attempt was.
- **unchanged, proven futile** — a *prior* call already spent a full pass
  against this exact residue and it did not move. This driver does not press
  again against text already proven not to respond; it refuses before
  touching the pane at all, and the message deliberately does not repeat
  "safe to retry" — repeating it was #87's failure mode, a caller that
  followed that advice to the letter, four times, and made zero progress
  each time. The message instead names `?force=true`: retried with that flag
  on the SAME call shape (same `?expect=`, still required — force does not
  relax corroboration, only what happens once it has already passed), the
  driver reaches for a stronger, character-budgeted clear mechanism past
  whatever structural key choice defeated the ordinary pass (muster
  #136). `DELETE /v1/machines/{machine}/sessions/{id}` still works — closing
  a session always clears its composer along with everything else — but it
  is no longer the *documented* remedy for a stuck composer alone: a session
  carries a conversation, a bridge, and in-flight work that respawning does
  not recover, and the fix belongs at the scale of the problem.
- **damaged** — the keystroke registered PARTIALLY: some of the text is
  gone, none of it cleanly, and the composer now holds neither what the
  caller saw nor nothing — worse than either extreme, and not safe to retry
  blind. The message carries the residue's current digest, so the caller's
  next legal call needs no extra re-read to learn it.

A composer taller than the driver's capture window (muster #134) is
refused before any key is pressed — and so is one whose opening fence sits
above the visible pane, because the rows above it are scrollback, not the live
screen (muster #169; ADR `169-a-composer-is-read-from-the-visible-pane`).
So is one whose closing rule is cut off by the pane's bottom edge — its opening
rule and prompt row are the last rows shown, as when a tall notice above the
composer leaves a short pane no room below it (muster #216; ADR
`216-a-composer-cut-off-by-the-pane-bottom-reads-clipped`). So is one whose box is
on screen but whose top row the driver cannot identify: a long session title is
printed in that row, and it is accepted as the top only by the marks of
muster #773 (Appendix A, F66). None of these refusals resolves by
retrying: no `expect`, no `force` and no wider read changes it, because nothing
the driver can read proves the rows it cannot see hold nothing worth keeping
(ADR `149-a-clipped-composer-has-no-in-driver-proof`). `input` and `keys` refuse
the same state with the same remedy, and the exit is a person reading or
clearing the composer at the pane itself. A driver counts each such refusal, per
verb, so how often real traffic reaches the state can be read afterwards.

A single call also stops pressing early once it has clear evidence a pass has
stalled — movement observed, then several presses in a row that changed
nothing — rather than spending the rest of its window on keystrokes already
proven to do nothing against text nobody has re-read.

```
POST /v1/machines/{machine}/sessions/{id}/rename?startedAt=&runtime=
{ "name": "new-name" }
→ 202 RenameAck (session-abstraction.md §2.5a)
→ 400 if the name is empty, or a substrate would silently mangle it as given
→ 404 if there is no such session
→ 409 if startedAt disagrees, or the new name is already in use here
→ 501 if the runtime serves no rename (`renames: false`)
```

**What a rename changes depends on the session's id** (session-abstraction.md §2.2).
**A fixed id stays** (muster #872): the subprocess and protocol runtimes address a
session by an id of their own, so only the `name` changes, the `202` carries that
`id`, and every later call may go on using it. **On the terminal runtime, as built
today, renaming changes the `name` and, with it, the `id`** — the
resolved name *is* the id, so a substrate where the
name is what an operator sees and every command targets moves the address too: a
caller that held the id must re-key from `session.renamed`'s `to`, and the old id
can be taken again by a later session. Send `?startedAt=` for the same reason
`DELETE` wants it: acting on the wrong session here succeeds *silently* and leaves
it wearing somebody else's name.

> **The id and the name (#870 / #872 / #873).** The contract separates the
> `id` from the `name`: the id is minted by the service at create and fixed for
> the session's life, so **renaming changes the `name`, not the `id`** — a caller
> that holds the id keeps holding it across any number of renames, and a caller
> that holds the name updates it from `session.renamed` (session-abstraction.md
> §2.2, muster #870). It holds for every runtime (muster #872): a substrate with a
> handle to move moves it, one with none changes the name the service holds. A
> runtime whose sessions already carry a fixed id of their own — the subprocess
> runtime — keeps that id, so its `session.renamed` takes the fixed form whatever
> the setting is, because the id does not move. The
> rules in the next four paragraphs (the first four of which muster #871 builds
> today) — an old name as an address, `previousNames`,
> the `Fleet-Name-Moved` header, the five verbs refused through an old name and
> their durability across a restart — and the two event forms below are the
> contract those issues build. #872 has landed. Until the minted-id rules land the
> resolved name *is* the id for a session whose id is not already fixed, and a
> rename moves it, as the paragraph above says.

**`{id}` in the path is a session address, not
only the service id.** The
service resolves it by the id first, then the session's **current name**, then a
name the open session used to hold, and runs every check on the session it finds
(grants, a session credential's authority, the between-sessions message limit).
An old name opens nothing its caller could not address by the present id,
and a refusal names the address the caller gave, never a name it may not read. A
conversation id is not an address and keeps its own refusal (muster #268, #845).
A string that is current for no session and an old name of **more than one** is
refused `409`, `reason: "ambiguous-name"`, with the live sessions it names in a
`candidates` field (newest first); a caller that may see none of them gets the
same `not_found` a string matching nothing does.

**A read addressed by an old name says so.** The
session comes back with its
current `name` and with `previousNames` — the names it held earlier, newest
first, the key absent when there are none (session-abstraction.md §2.2) — so a
caller that sees the string it used in `previousNames` knows it used an old
name. A call answered with a receipt rather than a session instead carries the
response header `Fleet-Name-Moved: <the current name>`, present exactly when the
address resolved through an old name and absent otherwise. The header value is the
current name **percent-encoded UTF-8** (`url.PathEscape`), always — most ASCII
names are unchanged, a space is `%20`, a `+` stays a literal plus. A caller
percent-decodes it (not form decoding), or uses it as it stands as the `{id}` path
segment. An owner sends no header whose encoded value exceeds 8192 bytes, and a
relay passes the value through as received, dropping one above that limit or
carrying a byte outside printable ASCII.

**An old name lives for the open session only,
and five verbs refuse it.** The
service keeps a session's name history **durably, for the life of the session**,
across a restart, and discards it when the session closes; after
that any former name answers `not_found`, exactly as a string matching no live
session does (the closed record is read by its id). The five verbs that may not
act through an old name — `close`, `discard`, `keys`, `rename` and `interrupt` —
are refused
`409`, `reason: "stale-name"`, the message naming the session's id (and its
current name), and nothing is destroyed or changed: the action rests on the
session the address resolved to, corroborated by `?startedAt=` (§5.4), never on
the text of the name (the rule the two open faults in closing by name, muster
#856 and #863, must satisfy). `interrupt` is here because it destroys work in
progress; the other verbs — a `respond`, setting or deleting `label`s, a switch of
`model` or `effort`, and toggling `remote-control` — act through an old name,
each carrying its own guard on what it acts on (a request nonce, the session a
label is bound to, a toggle that can be turned back off).

**Only a current name is taken when a create
numbers one.** A name that only an
open session *used to* hold is not taken, so a newer session may take it, and
the name then resolves to the newer session — a current name wins over an old
one. A message already held for the old name stays bound to the session it was
held for and never moves to the session that takes the name — a hold binds to the
session, not to its name (§3.2).

**`name` is refused, not silently cleaned, when a driver's own substrate would
hold a different string than the one asked for** (muster#223) — a tmux
driver refuses a name it would have to mangle (a `.` tmux itself turns into
`_`, a leading `-` an argv parser downstream would read as a flag, `:`, the
multiplexer's own target separator) rather than rename to the mangled form and
announce an id that is not the multiplexer's real one. This is deliberately
NOT `create`'s behavior (session-abstraction.md's "naming rules belong to the
driver" — a created name may still be silently cleaned and numbered): a
rename's `to` is client-facing top to bottom, `session.renamed` announces it
verbatim, and `RenameAck` carries no field a caller could read the actual
applied name back from if a driver quietly changed it. The 400's message names
the clean form the caller could retry with.

**On a fixed id the service holds the name** (muster #872), and refuses rather than
cleans it: `400` when it is not UTF-8, holds a control character or is longer than
512 bytes; `409` when it is the current name or the id of another live session on the
machine (a name a session only used to have, or that of an ended session, is free),
or one a create or rename still in progress has claimed (muster #926).
A rename numbers nothing. The same `409` answers a terminal rename onto a name held
this way or claimed. The held name is the one every read, event and closed record carries, across a
restart of the service, until that run of the session ends.

**A session created with the fixed-id setting on** (muster #873)
(off by default) gets the new form: subscribers receive `session.renamed` carrying
the **unchanging `id`** and both names — `name` (the new one) and `previousName`
(the old one, the key absent if the session had none). A client filtering by id
needs no re-key: the id did not change. A client filtering by name updates from
`previousName` to `name`. The event does **not** reuse `from`/`to` for such a
session: those named a changed id, and a subscriber built before this contract
re-keys on them, so a name in `to` would make it read the frame as a new session —
the one reading a rename must never produce. A subscriber tells the two forms
apart by which keys are present — a `to` means the id moved (old-shape session),
an unchanged `id` means the name moved (fixed-id session). The setting, off by
default, is what decides which form a session was made under — except on the
subprocess runtime, whose sessions already carry a fixed id of their own and so
are always fixed-shape, whatever the setting. The fixed form is served since
**#872** for ids that are already fixed (the subprocess and protocol runtimes) and
with **#873** for the terminal runtime while the setting is on; **every other session keeps
`from`/`to`**, and **#871 does not change the event**. A session whose id is not fixed keeps the old
shape: its id is the resolved name and a rename moves it, so `session.renamed` carries `from`/`to`
as it always did, and no `id`/`name`/`previousName`.

**This event fires more than once per rename** — §4's event-plane section covers
what the `corroboration` field on each one means, and why waiting for the second
is worth doing before treating a rename as durable.

**The `202` body's `title` field is a SEPARATE fact from `session.renamed`**
(muster#222): on a runtime that keeps its own idea of a title apart from
the name — the transcript a title-reconciling client would otherwise trust more
than this API — whether that title was brought to the new name too, in the
closed vocabulary `synced` / `pending` / `failed` / `not_applicable`
(session-abstraction.md §2.5a). `session.renamed` does **not** carry it: the
name-change announcement stays exactly as timely as it always was, and nothing
about the title half is allowed to delay it.

A `title.status` of `pending` or `failed` is retried by **`POST`ing the same
rename again with the identical `name`** — renaming a session to the name it
already has is not an error (§3), and the retry re-attempts only the title half;
the name has nothing left to move. A
busy or stranded composer needs no new rule here: the delivery this makes is
exactly one `/input`-shaped `/rename <name>` call, and is refused under §2.4's
existing protection like any other — `title.receipt` carries that refusal's
own `outcome`/`reason` verbatim, so a caller reading "the same rules as
`/input`" never has to take it on faith.

Where the runtime takes a title over its own API (the subprocess runtime), no
delivery is made and `title` carries no `receipt`: `synced` means the runtime read
the new title back, `pending` that it did not answer in time, `failed` that it refused,
kept another title, or the session is not running — a rename never starts one.

A `runtime` whose driver does not implement the optional title-syncing
capability at all (session-abstraction.md §4) reports `title.status:
"not_applicable"` — produced by the SERVICE, never by that driver claiming it
for its own runtime. `title` **absent** (the key missing) means nothing is
stated at all — a peer built before this field existed; never conflate the two
(§5.7).

```
POST /v1/machines/{machine}/sessions/{id}/labels?startedAt=&runtime=
{ "labels": { "issue": "153", "stale-key": null } }
→ 200 <the whole session, labels included>
→ 409 if startedAt disagrees with the live session, or is supplied and the
      live session's start time is unknown
→ 400 if the merged result exceeds the bounds, or a key is invalid
```

**Labels change by merge** (muster #153): a key with a string value is set,
a key with `null` is deleted, a key not named is left alone. The bounds apply to
the **merged result**, so a patch that deletes keys can bring a full map back
under them; a refused write changes nothing. Send `?startedAt=` for rename's
reason — labelling the wrong session succeeds silently and binds a stranger to
somebody's work. Without it the write gets the weaker guarantee of the id alone.

**`done` is the one label the service rewrites** (muster #609). It is set like any other —
`POST …/labels` with `{"done": "<signal>@<RFC3339 time>"}` — and the service otherwise treats it as
opaque. But when it **accepts new input** for the session it clears `done` and announces
`session.labels` with the resulting map, like any other label change. "Accepts" is the outcome set
`submitted`, `queued`, `delivered` and `deferred` (below): a refusal, a stall, an `unknown` or an
`ended` accepted nothing and leaves `done` in place — new input means new work. A held send is
accepted input twice over: when the service takes the text (`deferred`) and again when the hold is
released with an accepted outcome (`submitted`, `queued` or `delivered`) — releasing it clears `done`
exactly as the original input did (muster #683). A hold that ends `refused`, `expired`, `cancelled`,
`ended` or `unknown` delivered nothing and leaves the label where it was. The clear event carries the
session's `startedAt` when the record knows it, as every other `session.labels` does. A send relayed
to a peer is cleared by the machine that owns the session, never by the relay; a driver-internal send
(a title sync, finishing a stranded delivery, remote control) is not caller input and clears nothing.
The client-side half of the contract — when a sweep may act on `done` — is session-abstraction.md
§2.1.

`done`, `idle-close=<minutes>` and `keep` are also read by the service's **closer** (muster #694),
which closes a session that is `done` and quiet, or past its idle lease, unless it is kept or one of
the vetoes in session-abstraction.md §2.1 holds. `GET /v1/health` carries a `closer` block
(`mode`, `doneIdle`, `closed`, and in `dry-run` the sessions it `wouldClose`) while the closer is not
off; the operator sets it with `FLEET_AUTO_CLOSE` (`on` — the default — `off` or `dry-run`) and
`FLEET_DONE_IDLE`.

It needs the **`label` grant** (§5), not `rename`. Rename changes the handle
every other caller addresses a session by; a label changes nothing anyone
addresses anything by, and a session labelling *itself* once it knows its work
must not need the power to rename every session on its machine. Labels sent in
a **create** body need only `create`, like `name` and `marker`.

Subscribers receive `session.labels` with the complete map after every change,
and after a create that carried labels. A peer on a build without this route
answers with its router's `404` (§2); a relaying service **must** report that as
`unsupported`, never as `not_found` — the session may be alive, and the peer
simply cannot store labels.

```
POST /v1/machines/{machine}/sessions/{id}/remote-control?runtime=
{ "enabled": true }
→ 202 { "accepted": true }
→ 400 if "enabled" is missing
→ 409 (retryable) if the driver cannot act safely: the channel's state could
      not be read, the session is not idle, a prompt is open, or the composer
      holds unsent text
→ 501 unsupported if the runtime does not declare capabilities.remoteControl,
      or enabled is false and its `off` is false
```

**Turns a RUNNING session's remote control on or off** (muster #269). `202` is
intent only, like `interrupt`: the confirmation is `state.controlChannel`
changing (§2.3), which fires `session.state`. The wire carries one concept in
three places — the `remoteControl` flag at create, `state.controlChannel`, and
this verb — and they agree: a session created with `remoteControl: false` reads
`off`, and so does one this verb turned off.

`enabled: true` on a `failed` channel is the reconnect; there is no separate
verb. A request for the state a session is already in is a no-op that answers
`202`, so the verb is safe to retry. That is more than convenience: the runtime
measured turns remote control on with the same command that, when it is already
on, opens a disconnect dialog — so a driver reads the channel first and refuses
(`409`) when it cannot, rather than send blind. A dialog the call opened is
always dismissed before it returns.

It needs the **`remote-control` grant** (§5), its own and denied by default.
Turning remote control on makes the session drivable from off the machine, which
is an exposure change and not an input, so neither `send` nor `keys` implies it
and the refusal names it. A call to a peer additionally needs `relay`, and the
peer applies its own `remote-control` grant to this service's credential. A peer
on a build without the route answers with its router's `404` (§2); a relaying
service **must** report that as `unsupported`, never as `not_found`.

The runtime's own slash command (`/rc`, `/remote-control`) is the same act typed
instead of requested, so `input` closes that door too. The
`gateRemoteControlInput` setting (muster #272) governs it: with it on, `input`
delivers those two commands only to a caller holding `remote-control` or
`human-relay`, and the refusal names both grants. The setting is **on by
default** (muster #275): the key absent from the config file, or no config file
at all, means on, and only an explicit `false` is the opt-out. #272 shipped it off for one release so existing callers had time to
move to this verb; the default flipped after that notice. On a machine that has
opted out, the grant governs this verb and not the older door. The verb's own
command is not subject to the setting. A relayed `input` carries the fact that
the original caller held `remote-control` as an assertion the owning machine
honours only from a configured peer that itself holds `remote-control`; the
peer's own grant never stands in for the caller's.

```
POST /v1/machines/{machine}/sessions/{id}/sleep?runtime=
{ "sleepAfter": "never" | "30m" | "0s" }
→ 202 { "accepted": true }
→ 400 if "sleepAfter" is missing, over 32 bytes, negative, or unparsable
→ 400 invalid, reason "sleep-out-of-bounds": a well-formed value outside the
      machine's sleep bounds, the message naming both
→ 501 unsupported, reason "sleep-unsupported": the runtime (or the peer that
      owns the session) cannot stop and start its engine for idleness, for
      EVERY value, "never" included
```

**Sets how long a session's engine may stay idle before it stops** (muster
#1026; docs/adr/engine-sleep.md), and **the create's `sleepAfter` is the same
value set at start**. `202` is intent only, like `interrupt`: the confirmation is
`state.engine.status` changing (§2.3), which fires `session.state`. The wire
carries one concept in two places — `sleepAfter` at create and on every read, and
this verb — and they agree.

`sleepAfter` is a Go duration of zero or more (`"0s"` stops the engine as soon as
a turn ends), or `"never"` (the engine is never stopped for idleness; a stop for
memory can still stop such a session). It is **kept as the caller spelled it**.
Empty is "nobody said": at create the machine's configured default applies (or
the runtime's own default when none is configured), and on this route empty is
`400`.

The value a session is held to is reported as `sleepAfter` (`"never"` or the
duration; absent means the driver keeps none — nobody named one, an older build,
or a runtime that never stops an idle engine), and its engine as
`state.engine` (§2.3, `{ "status": "awake"|"waking"|"asleep", "since": "..." }`).
A read never wakes a sleeping session, and neither does a rename or an
interrupt; a message wakes it (`waking`, then `awake`) and is delivered then.
**Absent `sleepAfter` is not a promise the engine stays**: a runtime that stops
its engine by a setting of its own reports none while it does. A
create that names a sleep time on a runtime that cannot sleep is
`501 sleep-unsupported` before the driver is asked; `never` is accepted on such a
create, and a create that names no value is left to the runtime's own
default. A runtime that never stops an idle engine honours `never` without
storing it, so the session lists no `sleepAfter`. Example: a `tmux` session
created with `"sleepAfter": "never"` reads back without the field, and its engine
is not stopped for idleness.

Values are held to the operator's machine-wide bounds (`sleep` in the config
file; decision 8 of the ADR): `default` is what a create that names none is
given, and `shortest`/`longest` bound every value a caller names, on a create and
on this route alike. A value outside them is `400 sleep-out-of-bounds`. The
bounds are read once at start, so an edit needs a restart, and `muster doctor`
prints the `sleep.policy` row.

It needs the **`send` grant** (§5), the grant an input needs: setting a session's
sleep time does not change what it may be given or who may drive it. A call to a
peer additionally needs `relay`, and the peer judges the value against its OWN
bounds and applies its own `sleep` declaration.

A CARRIED value is the exception to every refusal above. A relaunch does not call
this route: it reads the sleep time the closed session was held to from the driver
and puts it in the create that replaces it, marked as carried (§3.5, "The paced
relaunch"). A value a caller NAMED is refused as above; a value the run CARRIED,
which the machine or runtime can no longer honour, is dropped to the default and
logged instead — 501 or 400 for a carried value would cost a session its restart,
and a sleep time must not do that.

```
POST /v1/machines/{machine}/sessions/{id}/model?runtime=
{ "model": "sonnet" }
POST /v1/machines/{machine}/sessions/{id}/effort?runtime=
{ "effort": "high" }
→ 200 DeliveryReceipt          (outcome: queued | submitted | unknown | refused, as for input)
→ 400 invalid, reason "switch-value-not-offered": the value is missing, is not a
      plain token, or is not in capabilities.switch.<model|effort>.values
→ 501 unsupported, reason "switch-unsupported": the runtime (or the peer that
      owns the session) declares no such switch
```

**Switch a RUNNING session's model or effort level** (muster #526). Each verb is
its own grant (`model`, `effort`, §5), denied by default, and **neither is
`human-relay`**: a holder of only `model` can type the model command and no
other, and `input` still refuses every other leading `/` as before. A client reads
`capabilities.switch` (§3.1) first and hides a picker whose field is absent.

**On the terminal runtime the switch also moves the default** (muster #847,
measured on CLI 2.1.358). The runtime's own command saves the value in the
user-level `settings.json` of the configuration folder the session runs on, as
the default for new sessions, those started outside this service included. An
account folder's `settings.json` is a link to the default folder's (unless it
already had its own), and the write goes through it, so a switch under one
account moves the default of every account that shares it. A session with `isolateConfiguration` writes the file too, though it
does not read it.

- `/model` saves the value. A session started afterwards that names no `model`,
  and reads user settings, starts on it. A session already running keeps its own.
- `/effort` saves `low`, `medium`, `high` and `xhigh`, clears the saved level on
  `auto`, and keeps `max` and `ultracode` to the session. In the measurement a
  session started afterwards still began at the runtime's own level, so rely on a
  saved level neither way.

The runtime takes no typed form that switches one session only (`--session` is
refused, as a model name and as an effort argument), and this service neither
drives the runtime's picker nor rewrites its settings. So **a holder of `model`
or `effort` can change what later sessions start with**: grant them on that
understanding. A caller whose sessions must not be moved names `model` on each
create.

The advertised `values` are a **closed allow-list**, unlike `models`, whose
declared list a create may go beyond: a value outside it is refused `400` before
anything is typed into the session. A value must also be a plain token (1 to 128
ASCII letters, digits and `. _ : [ ] -`, starting with a letter or digit), because
it is typed into the session as part of a slash command. **A runtime that hands the
value to its agent as data and types nothing is not held to that rule** (muster
#936, the `acp` driver): it takes what it lists, up to 128 bytes of printable
characters with no space, so a `provider/model` id is one. A relaying service
forwards such a value, and the machine that owns the session judges it. The set for `model` is
the runtime's declared models; the set for `effort` is whatever the operator
declared for that machine and is absent when none was. A call to a peer
additionally needs `relay`, and the peer applies its own grant and its own
allow-list; a peer on a build without the route answers with its router's
`404` (§2), which a relaying service **must** report as `unsupported`.

The reply is the receipt `input` answers: `outcome` is what the driver saw
(`queued`, or `submitted` where the runtime can say so, with the evidence in
`reason`), `unknown` when the runtime answered with a prompt (which is left for a
person, never answered here) or answered the command without setting the value, and `refused`
with a reason when the session was busy or a prompt was already open — nothing was typed.
Once the runtime's own record answers that it set the value, the session reports it as `model` /
`effort` (session-abstraction.md §2.12a). The service keeps it for the life of the session, across its
own restarts and renames, and on the closed record. The answer may come after the call has returned: a
switch made before the runtime had written any record, or one that opened the runtime's own prompt
which a person then accepted, is read on the next read of the session and reported from then on; no
event announces it, and a list can lag by up to 5 seconds. A command the runtime answered any other
way (a person said no), or has not answered, changes neither, and nor does a command typed into a
session that has since been replaced under the same id. Where the record holds no answer the command
is waited on for as long as that run lives, so the same command later typed by hand is recorded too.

**On an `acp` runtime** (muster #936, ADR 805 § 1) the row declares the switch once the models have
been read after a start of the service, and the routes answer `501` until then. A switch is one request of the protocol, and the
agent's answer confirms it: `submitted`. It is not made under a turn (`refused`, clears by itself), and
`refused` also where the agent refuses it, or where the session's model does not take the effort level
asked (the advertised levels are those of all its models together). `unknown` is an agent that did not
answer, or a record that could not be written; switch again. The value is set again at every start of the
session's agent. A model switch to a model without the level the session was switched to leaves the
session with no level, and `effort` is no longer reported; the receipt's `reason` says so.

```
POST /v1/machines/{machine}/sessions/{id}/revive?runtime=
{ "env": { "NAME": "value", … },
  "contextRef": "/absolute/path"? }
→ 200 Session                  (the same id, `state.status: idle`, `conversation.known: true`)
→ 400 invalid if "env" is missing or empty, names a variable other than the ones the
      session was created with, or names one the service owns or a delivery module
      reserves; or "contextRef" is not the file the session was created with; or a
      field this verb does not define is present
→ 401 unauthorized without the `create` grant, or without `send`
→ 404 not_found if the machine has no session with that id
→ 409 conflict, reason `not-revivable`, not retryable — the session is not one a revive
      can bring back (see below)
→ 409 conflict if `startedAt` is supplied and is not the live session's (§5.4)
→ 501 unsupported if the runtime does not declare `capabilities.revives`, the sandbox
      the session was created in can no longer be enforced, or the runtime's program is
      missing
→ 504 unreachable (retryable) if the runtime could not be started now, or time ran out
```

**Brings a session a restart left `unknown` back, given the environment its caller
created it with** (muster #427). A session created with caller-supplied environment is
never relaunched by a restart: the values were never kept (no secret is ever
persisted, muster #282), and a session relaunched with less than it was created
with would be a different session wearing the same id. It is listed `unknown`, "needs
re-creation", and until this verb the only thing a caller could do to it was close it,
although its conversation was intact in the runtime's own store. The caller still has
the values; this verb takes them again, relaunches the session's own server in its own
directory with them, confirms the runtime finds the session **by id**, and the session
resumes with its conversation. **Nothing is persisted**: the values reach one process's
environment and nowhere else — not the session's record, a log line, an event, an audit
line or an error message — so the next restart lists the session `unknown` again, and
the session can be revived again.

`env` is the same object a create takes and is **required**: a revive without it is
refused, because that is a relaunch with less than the session had. It must name
**exactly the variables the create named** — fewer is less environment, more is a
different session — and is refused, naming the names and never a value, when it does
not. The values cannot be checked and are the caller's word, as at create. Every rule a
create applies to `env` applies: a variable the service owns, or a delivery module
reserves, is `400`. `contextRef`, when sent, must be the file the create named; it is a
check, not a way to change the session's context, and is refused otherwise. The
recorded file is read again, and the revived session carries it.

**What is revivable.** A session listed `unknown` with the needs-re-creation reason
because its create carried caller-supplied environment, on a driver that declares
`capabilities.revives`. Anything else is `409` with reason `not-revivable`, nothing
started, and a `message` that says which: the session is running (there is nothing to
bring back — and a client whose response to a revive was lost reads the session, where
`idle` with `conversation.known` is the success it missed), it is `unknown` for a cause
the environment has nothing to do with (its relaunch failed for a reason a later start
may clear, its record cannot be read, its context file is gone), its directory is gone,
or the runtime started and no longer holds the session. A second revive of the same
session while the first runs, or after it, is the first of these — unless the first is
still moving the session's history, where the second joins it (below).

**Being moved.** When a session recorded on the 1.x line is first started on a 2.x
runtime its history is moved into the 2.x store, and that move is bounded by the size
of the history rather than an ordinary relaunch deadline (muster #770). A revive that
starts or joins such a move reads the session `unknown`, "its history is being moved to
the runtime's 2.x store", while it runs, and a send is refused with that same cause. If
the caller's own time runs out first the revive answers `504 unreachable`, retryable,
with that message: nothing was done and the move goes on, so a repeat joins the same
move and returns the session, or the same answer while it is still running. A repeat
that carries **different** caller-supplied values joins the move too, but the first
call's values are the ones the move uses — a caller that renewed a token in between
does not get the new one in use, even though it gets the session back (muster #770).
Once the move finishes and no caller is waiting, a further revive finds the session
running and is `not-revivable`, as a lost response is.

The session reads `idle`. One that was in the middle of a turn when the service stopped
reads `idle` with `lastTurn.outcome: "interrupted"`, as any relaunched session does.

**One session, one lifecycle.** A revive and a `close` of the same session do not
interleave: the close waits for a revive in progress and then closes the session it
started; a close that wins first removes the session, and the revive that was waiting
answers `404`. A close **ends** a move of the session's history in progress rather than
waiting for it (muster #770). A `send` to the session before the revive has finished is
refused as it is for any `unknown` session.

It needs the **`create` and `send` grants** (§5): it starts a process on this machine,
which is what the create grant means, and hands it the caller's environment, which takes
`send` exactly as `env` on a create does (muster #858). So a principal that may only
create can neither start what only a sender could have created, a bypass or `auto`
session included, nor hand a waiting session an environment of its own. A call to a peer
additionally needs `relay`, and the peer applies its own `create` and `send` to this
service's credential; the
environment is forwarded exactly as a create's is. A peer on a build without the route
answers with its router's `404` (§2); a relaying service **must** report that as
`unsupported`, never as `not_found`.

`runtime` is an **optional** query parameter on every single-session endpoint
(`GET`, `input`, `respond`, `discard`, `rename`, `labels`, `keys`, `interrupt`,
`revive`, `DELETE`) and on `POST …/sessions` (`create`, in the JSON body as
`"runtime"`). A session `id` is scoped to `(machine, runtime)` — not to
`machine` alone (session-abstraction.md §2.2) — so two runtimes on one
machine may legally reuse an id, which this URL cannot otherwise
disambiguate.

**When `runtime` is supplied, it is used outright** — the caller named its
own runtime and nothing here second-guesses it. Omitted, and the machine
runs exactly one local runtime, resolution is unambiguous and `runtime` is
never required; that was every machine's whole history until a second
runtime existed to register.

**Omitted with more than one local runtime registered** resolves
existence-first, THEN a configured default as tiebreak
(session-abstraction.md §7.1a, muster issue #60). A runtime the operator
enabled that is still being retried (§3.1, muster #297) counts as one of those
runtimes while it is: it cannot be asked and cannot be routed to yet, but
routing as if it did not exist would send a create to whichever runtime happens
to be up, and move a bare id's answer the moment the late runtime registers.
It cannot confirm absence, so an id no other runtime holds is `invalid` (400)
naming it; a create whose configured default is that runtime is
`runtime-unavailable` (§3.1).

- a nonempty `id` (every endpoint but `create`) is checked against every
  registered runtime's own record of what it has ever had. Exactly one
  affirms it → that runtime, full stop, even against a machine configured
  with a different default — a default must never steer an id that plainly
  belongs elsewhere into a false `not_found`. More than one affirms it, or
  the check cannot be completed for all of them → `invalid` (400) naming the
  runtimes involved; never `not_found`, which would assert something untrue
  about the fleet.
- a genuine miss — `create`'s own case, and what a nonempty `id` reaches once
  every runtime has affirmatively confirmed absence — resolves to the
  machine's configured **default runtime**, when one is configured.
  Unconfigured, this is the ambiguity's older shape: `invalid` (400) naming
  it, exactly as before a default runtime could be configured at all.

**Every 2xx and every error response from a call that reached this
resolution carries `Fleet-Runtime: <runtime-id>`**, naming the runtime that
actually served the request — the one piece of information a bare-id call
against more than one runtime previously had no way to surface. **It also
carries `Fleet-Runtime-Resolution: default` when, and only when, the
configured default runtime was the tiebreak.** Its absence is itself
informative: every other resolution — an explicit `runtime`, the sole
registered driver, or an existence match — is exactly as trustworthy as a
caller naming its own runtime, because each is either the caller's own word
or a fact this machine just confirmed by asking. Only the default is a
genuine guess wearing a configuration's authority, and a caller in a
position to care (retrying a destructive call, auditing a surprising
`not_found`) can tell the two apart without reading a log
(session-abstraction.md §5.7, §7.1a guardrail 2).

**A proxied call to a peer machine carries neither header.** Resolution
never reaches this machine's local runtimes at all for a peer-addressed
call — see session-abstraction.md §13.1 and §7.1a's federation note — so
there is no local runtime id to report and the configured default plays no
part in it.

**A `runtime` the caller supplied on a peer-addressed call is forwarded to the
peer, verbatim, as `runtime=` on the call it makes** (muster #461). This
machine does not interpret it — it holds no record of the peer's runtimes, and
the resolution stays the peer's (session-abstraction.md §13.1) — but the
caller's word is the one thing that settles an id the peer holds under two of
its runtimes, which the peer otherwise answers `invalid` (400) asking for
`?runtime=`. That answer, and a `not_found` for a runtime the peer does not
have, reach the caller as the peer's own. It is forwarded on every
session-addressed operation that accepts `runtime` here, and on none that does
not address a session (`create` carries its runtime in the body; a listing is
not addressed to one). A call that supplies no `runtime` reaches the peer
exactly as it did before: no query key is added.

On `GET …/sessions/{id}`, naming a `runtime` forwards it to the peer as
`runtime=`, and the answer is the peer's own: the peer resolves the id among its
own runtimes and returns the row that runtime holds (muster #461, #871). This
machine does not list the peer and choose a row itself. With no `runtime`, an id
the peer holds under more than one of its runtimes is the peer's `invalid` (400)
asking for `?runtime=` — the same ambiguity the peer would answer locally — and a
relayed `dead` answer names the peer's own `runtime` for the record.

> Origin: session-abstraction.md Appendix A, F1; the default-runtime
> tiebreak and its headers: muster issue #60.

```
POST /v1/machines/{machine}/sessions/{id}/input?runtime=
{ "text": "...",                       (submit defaults to true: §3.3)
  "expectsReply"?: false,              (a session's own send only: §3.4)
  "turn"?: "start" | "next" }          (may it start a turn: below, §3.3)

→ 200 { "outcome": "submitted" | "queued" | "refused" | "unknown" | "stalled" | "ended" | "deferred",
        "holdId"?: "<hold id>",                  (deferred only)
        "reason": "prompt holds unsent input",
        "delivery": { "route": "terminal" | "module",
                      "module"?: "<name>" },
        "sessionIds"?: ["<session id>", ...],    (refused: `{id}` was a conversation id, §2)
        "reply"?: { "request"?: "<id>", "number"?: 3, "reason"?: "..." } }   (§3.4)
```

**`stalled` (muster #391) says the session reads `working` and has drawn nothing
for the whole stall bound, and that nothing was written.** It is an ordinary
`200` like `refused` and for the same reason — an expected domain outcome, not
a fault — but it is not a `refused` and must not be handled as one: a refusal
clears by waiting or by the caller acting on the composer, while a stall clears
only when the session is recovered, and no rewording of the send changes the
answer. The session's own state says the same (`state.stalled`, below), and
`reason` names it. It is decided before any path is chosen, so `delivery` is
absent. **A client that does not know the value must treat it as "not
delivered", never as `queued`** — the whole point of the answer is that `queued`
would have promised what cannot happen. Recovery is the client guide's section
on a stalled session: `interrupt`, then `DELETE` the session and `create` again
with `resume` if it stays stalled.

**`ended` (muster #411) says the session's own process exited while the
delivery was being confirmed.** It is an ordinary `200`, on the terminal route
and on a module lane alike, and it is the honest answer to a `/quit` (sent with
`human-relay`) that does end the session: the confirmation that was waiting for a
turn or an emptied composer can never come, and `unknown` would have said the text
is sitting there unsent and invited a retry on a session that no longer exists.
`reason` names the exit status when the service knows it (the pane's own status;
a session already gone from the listing carries the status the service captured at
its exit, within ten minutes of it) and says plainly when none was recorded. It
does not say the text was read. **Do not retry on `ended`**, `resumeIfStranded`
included: nothing is kept for the session, and the next send to it is answered
`refused`. Read the session's closed record
(`/v1/sessions/closed`) for the structured exit. A client that does not know the
value must treat it as "not delivered", as for `stalled`.

**`deferred` (muster #588) says the service accepted the text and is holding it.**
A send a session cannot take *only because of a state that clears by itself* —
unsent text in the composer, a send to the session's delivery lane still
unresolved, a session whose lane is not up yet, or an earlier held send ahead of
it in the same session's queue — is answered `deferred` with a `holdId`, never
`refused`. It is an ordinary `200`. **Nothing was written, and the caller must not
send it again.** What time will not fix stays `refused`: a `400`, a missing grant, a draft-rule or `expect`
mismatch, a prompt answer whose screen changed — and so does a send whose meaning
is bound to the composer as it is now (`submit: false`, `resumeIfStranded`,
`replaceIfStranded`, `expect`).

**Accepted input clears the `done` label** (muster #609). An outcome of `submitted`, `queued`,
`delivered` or `deferred` means the service took the caller's text as new work, so it clears `done`
on that session and announces `session.labels` with the resulting map (the labels route above;
session-abstraction.md §2.1). `refused`, `stalled`, `unknown` and `ended` accepted nothing and leave
the label where it was. **The release of a held send is accepted input too** (muster #683): a hold
that ends as `submitted`, `queued` or `delivered` clears `done` the same way and announces
`session.labels`, while one that ends `refused`, `expired`, `cancelled`, `unknown` or `ended` leaves
it. A send relayed to a peer is cleared on the machine that owns the session, never by the relay.

Each session has **one FIFO queue**, and a send to a session with an open hold
goes behind it even when the session could take it now. The service releases the
head through the ordinary `auto` path, one at a time, each only when the session
can take it, and the next is tried only after the previous one resolved. A hold
ends as the receipt it would have got (`queued`, `submitted`, `delivered`, or
`unknown` — an `unknown` is never sent again), or as `ended` (the session closed),
`expired` (24 hours by default; `deferredExpiryHours`, per machine),
`refused` (the driver refused the held text for a cause that does not clear) or
`cancelled`. Holds are persisted: a restart keeps the queue, and a hold whose
delivery was in flight when the service stopped reads `unknown` and is not sent
again. **At most once**: a repeat while a hold is open — the same principal,
session and text (and, for a reply, the same request: §3.4), or the same
`Idempotency-Key` header — is answered with that hold's receipt and queues
nothing. A hold follows its session through a rename made through this API, and
is never ended because a rename is in progress. A hold that carries a reply
number is bound to the session it was sent to, not to its name (§3.4). Across a peer relay the machine that owns the
session holds the send and answers `deferred` to the relaying machine.

**`turn: "next"` (muster #749) is a message that never starts a turn.** The
default, `"start"`, delivers as described above: an idle session starts working
on it. With `"next"` the service writes nothing on its own account. It keeps the
message, answers `200` with `outcome: "deferred"`, a `holdId` and a `reason`
saying it waits for the next turn, and the session's runtime delivers it inside
a turn that something else starts. An idle session stays idle. A session that is
working reads it in the turn it is running. A session that is closed, or that has
no other turn before the message expires, never reads it.

- **It holds nothing back.** Waiting messages are a queue of their own: an
  ordinary send to the same session, from the same sender or any other, is
  delivered when it would have been without them.
- **Several arrive together, oldest first**, each labelled with its own sender's
  line, as far as the runtime's room for one delivery reaches; the rest follow
  in order.
- **The queue is bounded**: at most 50 messages or 256 KiB waiting for one
  session, of which one sender has at most 25 messages or 128 KiB, and 100
  messages or 512 KiB from one sender across sessions. A send past a bound is
  `refused`, the bound named, and nothing is kept.
- **It is kept for one run of the session.** A later session under the same name
  is not given it. A paced relaunch (§3.5) carries it to the run it starts. Its
  reply number stays where the relaunch moved the session's records, and is a new
  one where it did not; if the session does not come back it ends `ended`.
- **It does not keep a session open**: auto-close does not wait for it, and it
  ends `ended`.
- **The rules of a hold apply**: persisted across a restart, listed and
  cancellable through `…/holds`, following a rename, ended with the session,
  and `expired` after `deferredExpiryHours`. An expired message was never
  written. One already being delivered when it is cancelled answers `409`; one
  whose arrival cannot be confirmed ends `unknown` and is not sent again. It
  ends `queued` or `delivered` otherwise. A repeat while it waits is answered
  with its receipt.
- **A session that cannot take it is refused, with the reason**, and nothing is
  kept: the runtime has no such capability (`501 unsupported`,
  `deliversNextTurn` absent on `/v1/runtimes`), the session was started without
  what delivers it (`outcome: "refused"`), or the message is longer than the
  runtime takes in one delivery (`refused`, the limit named). It is never turned
  into an ordinary send.
- **`400` for a combination that names something it does not have**:
  `submit: false`, `resumeIfStranded`, `replaceIfStranded`, `expect`, or a
  `route` other than `auto`.
- **It is nobody's own turn.** A caller holding `human-relay`, or sending a
  human proof, is labelled with its sender like any other: the message is read
  beside whatever does start the turn, where unlabelled words would read as
  that turn's author.
- **Across a peer relay** the machine that owns the session keeps the message.
  The relaying machine sends the choice only to a peer whose `/v1/health` says
  `supportsNextTurn: true`, and answers `501 unsupported` otherwise: a peer that
  predates the field would deliver it as an ordinary send, or refuse the body.

On the terminal runtime (`claude-code`) the message is handed to the model by the
engine's own `Stop` hook, as a `user` message the engine marks as relayed by a
hook. So only a session this service started carries it; it is read at the **end**
of a turn, which then goes on for one more model step (a turn interrupted, or
ending on a refusal or an error, takes nothing); it is `delivered` once the model
has answered after it; a turn takes one batch; the
engine shows it on the session's screen as a `Stop` hook reporting a problem; it
is never typed input; and one delivery holds at most 10,000 characters, 9,300 for
one message with its sender's line. A batch opens by saying whose words follow,
and each message in it opens with a line `[nt_… message i of n]` that no body can
reproduce; the line directly under it is that message's first line (§3.4). On
`opencode` it is recorded as a user
message that starts no turn, and needs a state directory
(docs/adr/749-a-waiting-message-joins-the-next-turn.md).

```
GET    /v1/machines/{machine}/sessions/{id}/holds
→ 200 { "holds": [ { "holdId", "ref", "state", "reason"?, "position"?, "sha256",
                     "bytes", "createdAt", "expiresAt", "turn"?, "outcome"? } ] }   (head first; never the text)

DELETE /v1/machines/{machine}/sessions/{id}/holds/{holdId}
→ 200 { …the hold, "state": "cancelled" }        404 for a hold that is not the caller's
                                                  409 while it is being delivered
```

A deferred send is listed while its `state` is `open`. A waiting message
(`turn: "next"`) is listed while it is `open`, positioned among the caller's own
waiting messages, and
for 24 hours after it ended, with no `position` and its ending in `state`
(`released` with an `outcome`, `expired`, `cancelled`, `refused`, `ended`) — so
its sender can read that it expired.

Both need the `send` grant and show a principal only its own holds. A session's
own credential may use the `GET`, listing its own sends, and may not use the
`DELETE` (muster #749). Across a relay the owning machine keeps a hold under the
original caller only when it trusts the relaying machine; from one it does not,
a session's `GET` lists nothing. A relaying machine reads a peer's list for a
session only when that peer says `supportsNextTurn`, and answers `501
unsupported` otherwise: an older peer would answer with every caller's sends. For
a session, `position` counts its own sends only. Events on the
session's stream (§4): `delivery.deferred` when a hold is made, `delivery.released`
when its text reached the session (the payload's `outcome` is the receipt it got),
`delivery.ended` when it ended without being delivered (`ended`, `expired`,
`refused`, `cancelled`). A held send's input-audit record carries its `holdId`, and
the release writes a second record with the same `holdId` and `direction:
"released"`, so the audit reads `deferred` → `queued` for each.

**`delivery.route` (muster #184) names the path that made the receipt.** It
is `terminal` for everything the terminal module produced, `module` for a live
lane. It is **absent** when the receipt
names no path: a refusal made before any path was chosen (a busy composer lock,
the runtime-syntax guard, contradictory flags), a driver with a single path, or
a peer built before the field. Absent means "not stated", never either value,
and a value this build does not recognise is read as absent: the outcome is the
part that matters. It is a `DeliveryReceipt` field (session-abstraction.md §2.4)
and travels through a peer relay untouched.

**`delivery.route: "module"` (muster #185) says an optional external
delivery module carried the send, and `delivery.module` names which.** It is
present exactly when the route is `module`. A module that confirmed the runtime
accepted the message answers `queued` — the same bar as the terminal's
transcript confirmation: a user-origin turn the runtime took is not an
acknowledgement from the agent, so it is never `submitted`. A module that wrote
the message and cannot say whether it landed answers `unknown`, and **the message
is not sent again on any path**: for `strandedRetention` (30 minutes), or until
the module confirms it, every further send of the same text from the same sender
to the same session is answered with the same `unknown` (a reply is a repeat only
of a reply to the same request, §3.4). The hold also lets go (#491) when the
session's own transcript proves the write never arrived: the module could not
say, the write was whole, 15 seconds have passed since the module's wait ended,
the session reads idle, `waiting_input` (not on a prompt) or `quota_blocked` —
no turn is running — and the transcript from before the write holds the text in
no entry. A resend then goes out as a first send. Any doubt keeps the hold, and
a restart of the service forgets the text it would look for. A receipt naming
`module` with no module name reads as absent.

**Reserved outcome values (muster #119).** `delivered` | `held` | `denied` |
`expired` | `dropped` remain in session-abstraction.md §2.4 as values a receipt
may carry, from a peer or a stored record. No send on this build produces one:
the route that did, the peer-message ("inbox") route, was removed (muster #600).
A value outside the set this build knows is read as absent.

**`text` is capped by the same effective limit `prompt` carries on create**
(muster #114, #130). Over that, the call is rejected outright —
`invalid` (400) naming the limit and the caller's actual size — before any
driver is even resolved, rather than reaching the composer and stranding
there with no exit but `resumeIfStranded` or destroying the session. Chunk
longer content instead: several calls, each comfortably under the limit —
the mitigation #112 already verified end to end.

`submitted` is genuinely part of this type — it is what a driver reporting
`confirmsDelivery: true` on `/v1/runtimes` would return here — but no driver
in this fleet currently declares that capability, so `input` cannot actually
produce it today; a confirmed submission reports `queued` instead. api.md's
known-gaps section tracks this.

**A refusal is `200`, not an HTTP error.** Refusal is an expected domain
outcome carrying structured information, not a fault. Mapping it to 4xx would
train clients to treat it as an exception and retry — which is precisely the
behaviour the refusal exists to prevent. HTTP errors here mean the driver could
not be reached or the caller is not permitted; they never describe what the
driver decided.

A refusal here may also describe the **text**, not the session: a driver may
refuse caller text its own runtime would read as something other than a
message, before looking at session state at all — session-abstraction.md §3,
muster issue #53. That refusal happens whether or not the addressed
session exists, and it is never a candidate for `resumeIfStranded`: the text
never reached a composer to strand.

```
POST /v1/machines/{machine}/sessions/{id}/respond?runtime=
{ "choice": 1, "nonce": "<SessionPrompt.nonce>" }
                         // or {"nonce": "..."} to accept the highlighted option
                         // or {"cancel": true, "nonce": "..."} to dismiss
                         // or {"choices": [1, 3], "nonce": "..."} on a prompt
                         //    reporting multiSelect: tick exactly these, move on one step
                         // or {"text": "...", "nonce": "..."} on a prompt reporting
                         //    freeText: type the text into the free-text row and confirm it
                         //    (with "choices" too, on a multiSelect prompt)

→ 200 { "outcome": "submitted" | "refused" | "unknown", "reason": "..." }
→ 400 invalid   // choices empty, repeated, < 1, or combined with choice/cancel;
                // text empty or blank, over the input byte limit, or combined with choice/cancel
```

The set is the same three outcomes `keys` reports, and the meanings match:

- `submitted` — the answer was delivered and the driver saw it take effect: the
  prompt left the screen, or the runtime confirmed it processed the reply. This is
  evidence `input` never has (its own confirmation is the composer emptying), which
  is why `submitted` is reachable here and `queued` is not.
- `refused` — nothing was sent. The session is not at a prompt, the `nonce` no
  longer matches, the choice names no option, or the prompt's kind does not take
  that form of answer. `reason` says which. "At a prompt" is the same reading of
  the screen that `state.prompt` is published from, so a screen whose state
  carries a prompt is a screen `respond` can answer. The two are separate
  captures, though, and the pane can move between them: when a state read of the
  session reported a prompt within the last two minutes and `respond` finds none
  on the screen, it reads the screen a few more times (a capture can land on a
  repaint), and if every read agrees the refusal opens by saying that a prompt was
  reported and is gone, rather than that nothing is being asked (muster#467). A
  session no state read ever reported a prompt on is refused exactly as before.
- `unknown` — the answer was sent, once, and the driver could not confirm it: the
  prompt is still on screen afterwards, the key landed in the composer instead of
  the prompt, or the runtime reported it did not process the reply. It is **not**
  sent again. Read the session's state before answering again, because the prompt
  may already be answered; `reason` names what was seen.

`queued` is never an outcome of `respond`: it means a send was accepted and its
submission is unconfirmed (`input`'s receipt), and an answer to a prompt is either seen to
take effect or is not. A relay to a peer returns the peer's receipt unchanged, so a
client sees exactly the set above through either machine.

`state.waitingOn` discriminates `waiting_input`, which carries two situations
needing opposite handling: `prompt` (answer it) and `unsent-input` (do not send
to it). Only the first has a `prompt` to branch on, so without this field they
are separable only by reading `evidence` — prose explicitly not to be parsed.
Absent means unclassified (§5.7), not "no reason".

A session out of quota is **not** one of these: it reports `quota_blocked`
(§2.3) while its own record stands on the refusal, because a further send is not
what the account needs. It is not a `waiting_input` for a caller to work through:
the two `waitingOn` values above are about a prompt or held text, neither of which
is "the account is out". The one exception is genuine and deliberate (#622): a
session the runtime refused that is *also* holding unsent text reports
`waiting_input` with `quota.cutOffAt`, because the held text is the more specific
truth of that screen, and `waitingOn` then still discriminates it from a prompt.
Where the account block is in force but this session was not itself refused, the
session keeps its own status and carries the block as `state.quota` — so
`state.quota != null && !state.quota.lifted`, not `quota_blocked`, is how a
caller asks whether a session's credential is refusing work. A `lifted` block is
not in force: the account has recovered, and sending to the cut-off session is
how it resumes.

`state.lastTurn` — when present — says how the most recent turn **ended**:
`{"outcome":"failed","reason":"…","retryable":true}`, or — for a session a
service restart found again — `{"outcome":"interrupted",…}`: the turn began and
never finished because the service stopped, which is not the same as having
finished. It exists because a turn
that died and a turn that finished leave the same screen: an error, a settled
status line, an empty composer. Both are honestly `idle`, and a supervisor that
cannot tell them apart silently abandons the work.

A turn that finished normally but ran on a provider, or a model, the machine's
operator did not allow (muster #293, #401) is reported here too, as `failed`, with
the provider, the model and the rule that refused it in `reason` — it is the only
way an idle session says it went somewhere it should not have.

Absent means the screen said nothing about it — **not** that the turn
succeeded (§5.7). `retryable` is the runtime's own word for the failure, not
our judgement of its error code: when true, sending anything resumes the
session and no human is required.

On an `opencode` runtime, an answer cut at the model's output limit (the
assistant message's `finish: "length"`) is reported here too: `outcome` is
`failed`, `retryable` is false, and `reason` says the answer was cut at the
model's output limit. Sending resumes the session, but the same words can run
into the same limit again. The cut was measured on the 1.x line; on 2.x the
same `finish` field is carried through the message translation, but the cut
has not been measured against a live 2.x server.

`state.controlChannel` — when present — is what the RUNTIME says about its own
remote-control connection: `active`, `connecting`, `reconnecting`, `failed` or
`off`. `off` (muster #269) means the driver has positive evidence the session has
no remote control — it was launched without it, or the runtime's own durable
record shows a disconnect after the last enable — and is never inferred from the
mere absence of a label. `failed` may also be read from the runtime's own
durable record (muster #270): its disconnection notice, when that is the newest
channel entry and no enable entry followed within five minutes, the notice
being the `reason`. Inside those five minutes nothing is reported, and
`connecting` and `reconnecting` are reported only when the footer shows them,
since no record entry carries either. It is the runtime describing itself, not a claim about whatever is at the far
end, and this service still does not model bridges.

It exists because `failed` is otherwise invisible here. A session whose control
channel is dead raises no prompt, blocks nothing and changes no status — it sits
at an empty composer with a healthy status line and is, through every other
field, an ordinary live session. Measured: 37 of 67 sessions came back from a
fleet-wide recovery in that state, and the only way to find them was to read
pane text.

**Absent is not `active`** (§5.7). A runtime with no such channel reports
nothing, and so does a driver that cannot look; `observesControlChannel` in
`/v1/runtimes` is what separates those, and an unreached peer reports it
`assumed` rather than `false`. It never changes `status`: a session nothing
outside can reach is still running and still able to work.

A change here fires `session.state` on the event stream (§4) like any other
material change — which is the point, since nothing else about the session
moves when a channel drops.

`state.controlChannel.reason` — when present — is why a `failed` channel
failed, in the runtime's own words, sourced from its own durable record
rather than from a screen (muster #69): `{"state":"failed","reason":"Remote
Control disconnected — this session was ended or archived from another
device or app (code 4090)"}`. It carries a close code when the runtime put
one in the sentence, but classifies nothing — no field here says whether a
retry helps; that mapping was never measured (#65) and this endpoint does
not guess it. Absent whenever `state` is not `failed`, or is `failed` but no
record, no readable one, or no matching entry can explain why — the same
§5.7 discipline `controlChannel` itself already applies one field up.

`state.controlChannel.bridgeId` — always present on a channel, a string or an
explicit `null` (muster #276) — is the id the runtime's bridge published for the
session when it brought the channel up: the last segment of the link the runtime
itself printed, which is what a web viewer is opened with. It is read from the
runtime's own durable record, never from a screen, and is an opaque token — do not
branch on its shape. `null` is the whole of "none": the channel is off, failed or
not read, the runtime wrote no link, or the record is unavailable to the driver. A
later enable replaces it, and a change in it is a material state change (it fires
`session.state`), because a caller holding the old one holds a stale link. A peer
built before the field decodes to `null`. Readable by any principal holding `read`,
like the rest of the listing.

`state.permissionMode` — when present — is the permission mode the runtime shows
the session to be in (muster #194): one of `default`, `acceptEdits`, `plan`,
`auto`, `bypass`, `dontAsk`, or `unknown`. It is what makes `BTab` (§3.3, `keys`) usable for
a control that must land on a NAMED mode: press, read this, stop when it matches.
`bypass` is the word `permissionMode` takes at create time, so a session created
with it reads back as it.

**Absent is not `unknown`, and neither is a guess** (§5.7). *Absent* means nothing
was read — the driver does not look (`observesPermissionMode` in `/v1/runtimes`;
an unreached peer reports it `assumed`), a dialog owns the screen, or nothing is
painted under the composer yet — and the client reads again. `unknown` means the
indicator area was read and named no mode this build recognises (a reworded
label, a mode not in the list, a hint painted in its place, two modes at once),
and a client cycling toward a target **stops** on it: it cannot know which press
lands where. The value is a closed set with a strict decoder, like `status`; it
carries no conversation and no screen text. A change fires `session.state` on the
event stream (§4). It never changes `status`.

It is read from the runtime's own chrome — the row under the composer's closing
fence — never from the transcript, so a session whose scrollback mentions `plan
mode on` does not read as being in plan mode. The machine-local session index's
permission-mode class (#148) is deliberately not a source: it has two values
(`bypass` or `prompting`), is written once at launch, and so can neither tell the
prompting modes apart nor follow a press of `BTab`.

`state.warnings` — when present — lists footer notices the driver read below
the composer's closing fence (muster #230), the same region
`controlChannel` and `permissionMode` are read from: `[{"kind":
"transcript-unreliable","text":"Transcript writes are failing (disk full —
ENOSPC) · recent messages may …"}]`. It exists for the same reason those two
do — a notice there is otherwise invisible through every other field. #229
found that this exact notice can satisfy the shape test the runtime's real
turn-status line uses, and fixed the misread by bounding that scan at the
composer; this is the other half, surfacing what #229 only had to rule out.

**Absent means no notice-shaped line was found — not merely unobserved**
(§5.7). Only one driver reads footers today and it always looks, so there is
no `observes…` flag in `/v1/runtimes` for this field the way there is for
`controlChannel` and `permissionMode`; a second driver reading footers a
different way should add one rather than reuse this absence. `kind` absent on
one entry is a milder, different absence: the notice was found (`text`
carries it) and this driver does not yet recognise its wording — never a
reason to drop the finding. The vocabulary is expected to grow as new notices
are measured; it is not claimed exhaustive by having one member today. A
change fires `session.state` on the event stream (§4) like any other material
change. It never changes `status`.

`state.stalled` — when present — says the session reads `working` and its screen
has not changed for the whole stall bound (muster #391):
`{"since":"…","reason":"…"}`. `since` is when the screen was first seen in the
state it has held since — the start of the quiet stretch, and the verdict was
reached `since` plus the bound; `reason` is prose for humans and logs and is
never branched on. It never changes `status`, which stays `working`: the screen
says so, and the driver does not know more. A running turn cannot hold still —
its spinner animates and its elapsed counter ticks — so stillness for the whole
bound is a runtime that stopped drawing, not one thinking for a long time, and
nothing else (no guess at how long a turn should take, no read of the
transcript) is used.

**Absent is not "healthy"** (§5.7). It means not judged stalled: the status is
not `working`, the service has not yet watched the screen hold still for the
whole bound, or the driver does not look — `observesStall` in `/v1/runtimes`
says which driver does, and an unreached peer reports it `assumed`. The clock is
the service's own and is not carried across a restart of it, so a session that
was hung before one reads stalled only once the bound has elapsed since the
restart. The bound is configured on the service (`FLEET_STALL_AFTER`, default
30 minutes; `0` turns the judgement off), and the field clears the moment the
screen changes or the status leaves `working`. It fires `session.state` (§4)
when it appears, clears, or begins a new quiet stretch — compared by `since`,
not `reason`, so a stall that merely continues is silent. A peer built before
the field sends no key, and a relay passes it through untouched.

`state.usage` — when present — is what the session has spent, as its runtime
reports it (muster #285): `{"input":311,"output":42,"cacheRead":3013,"cacheWrite":60,
"cost":0.76,"source":"observed","asOf":"…","lastTurn":{"at":"…","input":311,…}}`.
The cumulative figures are the **sum over every request**, not the last; `lastTurn`
is the same figures for the most recent completed turn and is the turn-end figure
a subscriber receives — a turn ending is a `session.state` carrying it, there is no
separate event. `reasoning` (a runtime's separately reported tokens, additional to
`output`) and `cost` (what the runtime itself reported) are present only when the
runtime reports them; nothing is priced by this service. **Absent means not yet
known, never zero**: `reportsUsage` in `/v1/runtimes` says whether it can ever
arrive (an unreached peer reports it `assumed`). That holds for each of `input`,
`output`, `cacheRead` and `cacheWrite` too (#891): a runtime that knows only the
context size sends `context` with no sums, and an absent sum is not nothing spent. `credential` (muster #458) is which of
the provider's two accounts the figures were spent on, `"subscription"` (a sign-in whose
plan every session on it shares) or `"api-key"` (billed per token): the one the service
gave the session at its start, by the operator's rule or the documented default, so a
consumer summing cost keeps the two apart. It is named only while the session's newest
request ran on that provider; absent means the service chose none or the request was
elsewhere, never unknown. A peer built before the field
sends no key, and a relay passes the block through untouched. A change in any
figure fires `session.state` (§4); it never changes `status`. When the session ends,
its last figures are kept in its closed record (`GET /v1/sessions/closed`, §3.2) and
sent once more as `finalUsage` on `session.closed`.

`state.scratch` — when present — is how much the session's scratch directory
holds (muster #419, #431): `{"bytes":49200000000,"areas":{"tmp":11300000000,"home":21400000000,"xdg":16500000000},"asOf":"…","partial":true}`.
`bytes` is the sum of the sizes of the regular files under the session's **whole**
directory, a link not followed, and equals the sum of `areas`; `areas` says where
they sit (the `opencode` driver names `tmp`, `home` and `xdg`, and `other` only when
the directory holds something outside them). It counts apparent size, so it can
overstate the space in use: copy-on-write clones count at full size. `asOf` is when a
driver last walked the directory (at most every few minutes, off the request path),
not when the state was read; `partial` is present and true when the walk stopped at
its bound or could not read part of the tree, and `bytes` and the areas are then lower
bounds. A session that is `dead` still has a figure while its directory exists.
**Absent means no figure, never zero.** A peer built before the field sends no key
(and one built before `areas` sends none of those), and a relay passes the block
through untouched. It is **not** a material change (§4): it moves with every file
written, so a feed that fired on it would storm.

`state.memory` — when present — is the resident memory the session's runtime processes
hold (muster #535): `{"bytes":1717986918,"asOf":"…","limit":17179869184}`.
`bytes` is the sum of the resident set sizes of the processes that make up the runtime
— the 1.x line's process group, joined on the 2.x line by the runtime's descendants down
to, but not below, the terminal daemon, since each tool server there is in a group of its
own (#770) — the same figure `FLEET_OPENCODE_MEMORY_LIMIT` compares against (#534), so a
client can see a session grow before it is stopped; `asOf` is when the runtime was
measured, which a driver reuses for a few seconds rather than walk `/proc` on every
request. `limit`
(#541) is the effective per-session bound in bytes beside it, so a client can compare
the two; it is absent when no bound is in force. The bound is on by default at a
quarter of physical memory, never below 1 GiB, and `0` or `off` turns it off.
**Absent means there is no process of the session's own to measure** — a parked or
dead session, or a shared-mode driver that serves every session from one process —
**never zero**.
`reportsMemory` in `/v1/runtimes` says whether it can ever arrive (a non-Linux host
never reports it; an unreached peer reports it `assumed`). A peer built before the
field sends no key, and a relay passes it through untouched. It is **not** a material
change (§4): it moves with every allocation, so a feed that fired on it would storm.

**A parked session** (muster #421) is an `opencode` session whose runtime process the
service stopped on purpose, after the configured bound (`FLEET_OPENCODE_IDLE_STOP`)
with nothing to do, to free its memory. Its `state` is `idle`, `observed`, and its
`evidence` begins `parked:`. It is not `dead` and not `unknown`; the service emits no
`session.closed`, no process-gone event and no gap for it, and the session stays in
every listing. **No read starts it** — a single-session GET, a listing and a
subscription are answered from what was last read, so a client's polling cannot undo
the park. A `send`, an `interrupt` or a `respond` starts the runtime on the same
directory first, and then does what was asked; if it cannot start, the call fails
`unreachable` with `retryable: true`, nothing was sent, and the session remains
parked with the failure in `evidence`. `close` removes it without starting anything.
`GET …/turns` is `409` while it is parked. A service restart (muster #423) does not
start it: while the bound is still set and not lower than the one that parked it, the
session is listed parked after the restart, `evidence` adds that the service restarted
since, `usage` is absent and `conversation` is unconfirmed until the input that starts
it; with no bound, or a lower one, it is started like every other session. A peer built
before this sends none of this and reads as it always did.

`state.usage.context` — when present — is how large the context was at the
session's most recent request (muster #313):
`{"tokens":142000,"window":null,"model":"…","at":"…"}`. It is **not** a sum:
`tokens` is the input, cache-read and cache-write tokens of the newest single
request, where the cumulative figures and `lastTurn` add up every request of the
session or turn — a turn of twenty requests sums to roughly twenty times the
context. `window` is the model's context window **only when the runtime's own
record states it**, and an explicit `null` otherwise; this service keeps no table
of model windows, so a client that wants a fill ratio supplies its own. `at` is
the runtime's own timestamp on that request, not the time of the read. **Absent
means not yet known, never `tokens: 0`**: `reportsContext` in `/v1/runtimes` says
whether it can ever arrive, and is separate from `reportsUsage` (an unreached peer
reports it `assumed`). No threshold or "full" judgement is made here. A change in
`tokens`, `model` or `window` fires `session.state` (§4); `at` alone does not.

`state.openTasks` (muster #963) is the background work the session started and
has not heard back from: `[{id, kind, tool, since}]`, with `kind` one of `mcp`,
`shell`, `agent` and open on read. It is carried by
`GET /v1/machines/{machine}/sessions/{id}` alone — no listing and no event —
and relayed from a peer untouched. **`[]` means none; an absent field means not
known**, never none: `reportsOpenTasks` in `/v1/runtimes` says whether it can
ever arrive. It never changes `status`. No arguments, results or message text
are in it. See session-abstraction.md §2.3.

`state.prompt.kind` — when present — names what is being asked
(`resume-chooser`, `folder-trust`, `external-imports`, `settings-trust`,
`tool-permission`, `feedback-review`, `sign-in-required`, `account-changed`). `bypass-permissions` is deliberately absent from what CLASSIFICATION can produce:
its options are generic and its identifying words sit in the question, which this
service does not read. See the client guide.
It is **advisory and fails to absent**: an unrecognised prompt carries no kind.

`sign-in-required` is the screen a new session stops on when its credential is
refused (options `["Retry now", "Sign in again"]`). `POST .../respond` answers it
with `choice` 1 and the screen's `nonce`; it is not consentable. The credential
is listed in `quotas` with `cause: "credential-refused"` (no `resetHint`) and
`machine.quota` carries the same block; a change of cause on an already-blocked
credential is announced again. See session-abstraction.md §2.7.

`account-changed` is the dialog a resumed conversation stops on when the
signed-in account changed (options `["Exit Claude Code", "Change login",
"Copy to <new> and continue", "Continue, and don't ask again for <old> → <new>"]`,
with the account names as the runtime prints them). It is classified from option
text, not as a `tool-permission`, and it is never consentable: continuing shares
the conversation history with the new account, so which option to pick is a
person's decision answered through `POST .../respond`, unless the machine's
operator has set `accountChanged` to `continue`. The service then continues on
its own in the one case session-abstraction.md §2.7 describes, and a client may
see the session leave the dialog without having answered it.

`feedback-review` is the runtime's feedback-draft card, and it is the one kind
that is **never auto-answered by anything**: it is not consentable, and a
client puts it in front of a person. Its options are `["review", "send",
"dismiss"]` with nothing highlighted, and `POST .../respond` answers it with the
card's own keys — `choice` 3 is delivered as the key `0`. It refuses `cancel`, an
absent `choice`, `choices`, `text` and an absent `nonce` (required for this kind:
its options are the same on every draft), delivers one key exactly once, and
reports `unknown` when the card is still up afterwards or the key was typed into
the composer instead. Choosing `send` does not send: the runtime asks to confirm
first, on a screen the driver names and leaves to a person. The kind is reported
only while the card's key row hides the composer and the composer's `❯` row is
visible and empty — on a short pane; on a taller one the session is `idle` and
takes messages — see session-abstraction.md §2.7.

The card's other states are not prompts and have no answer through `respond`. Over
a composer the driver cannot read as a whole, the send confirmation, the sending
line, the send error and the runtime's `/feedback` panel (which `review` opens and
which replaces the composer) read `unknown` with the evidence naming the state,
and `send`, `keys`, `discard` and `respond` refuse by name. `keys` still accepts
`Escape` — the way out of the panel, the confirmation, the error and the question
about turning drafts off — and its receipt says what it did; every other key is
refused on the panel, and Enter and the arrows over an unreadable card. Escape on the
card dismisses only the card: the draft stays queued. A `send` of a lone `0`, `1` or
`2` is refused while any of these, or that question, is on screen. `interrupt` is
unchanged.

A client may auto-answer a kind it knows. It must **never** treat an absent
kind as safe: a real prompt in this fleet highlights `No, exit`, so answering
what you cannot read eventually kills the session you meant to rescue. The
service deliberately does not choose for you — deciding what to answer is a
supervisor's judgement, and a session service that made it would have become
one.

`state.prompt.multiSelect` — when true — says the prompt is a multi-select
question: its leading options are checkboxes, painted as `[ ] Label` /
`[✔] Label` in `options` on the one runtime measured, and answering it means
sending a SET (muster issue #176). A `choice` there would only flip one
box, so a driver refuses `choice` on a checkbox row, and refuses accepting the
highlighted row, rather than report a flipped box as an answer. The free-text
row carries a box too and is refused the same way; `text` fills it. The chat row
still takes `choice`. Absent means not recognised as multi-select (§5.7), never
"known single-select".

A multi-select question is recognised whatever its height (muster issue
#219): a question that wraps over many rows, or options with long descriptions,
can make the dialog taller than the window a driver reads, and it is then read from
the dialog's opening rule. `question` is the question's own words — the rule the
runtime draws down the left edge of a question too long for one row is not part of
it.

`state.prompt.question` joins its rows with spaces, so its value and `nonce` are
unchanged; `questionLines` carries the same rows with their line breaks (muster
#581) and is absent on a driver that predates it. A tool-permission dialog whose
opening rule is above the capture is still anchored by its footer: `question`
keeps the rows from the top of the capture down to the options, bounded by the
driver's question row limit from the options' side, with the runtime's hook
settings hint row omitted. `questionPartial: true` reports that the start of the
question is not known, so earlier rows may be missing — the top was above the
capture, or nothing on the screen marked where the question starts and the
driver kept only the last rows; absent means the driver did not report it as
partial. Neither field is in `nonce`.

Answer it with `{"choices": [...], "nonce": "..."}`: exactly the options that
must end up ticked, every other checkbox clear. The driver flips only the boxes
that differ from the screen, reading each flip back, and then moves the dialog
ONE step on — to the next question, or to the dialog's review screen — and
stops. **The answers are not handed over yet**: the review screen is its own
prompt, with its own nonce, answered with `{"choice": 1, "nonce": "..."}` like
any other. So a client answering a one-question multi-select dialog makes two
calls, and the receipt of the first says which screen it reached.

The runtime draws a question card in two designs, and a session can show either
(muster issue #822). The second opens `Ask · <header>`, or `Ask  <tabs>  Submit`,
has no chat row, and ends a multi-select question's boxes with its own
`Submit`/`Next` row; every field above reads the same on it. It differs in one
thing a caller sees: **a lone multi-select question there has no review screen**.
Its one step on is the `Submit` row, so the first call hands the answers in, the
card leaves the screen, and the receipt says so. A client that reads the state
again after `submitted`, and does not assume a review screen, handles both.

Send `choices` **only** to a prompt reporting `multiSelect: true`. That is not
style: a peer built before `choices` existed never reports `multiSelect`,
would ignore the field, and would read the remaining `{"nonce": ...}` as
"accept the highlighted option". Following the rule makes the field its own
capability check.

A resend of the same `choices` with the same nonce after success is refused:
the question has moved on. After an `unknown` receipt — a flip that did not
read back — the tick state has changed, so the old nonce is refused too; read
the state again and send the same set with the new nonce. The set names the
end state, so boxes already flipped are not flipped twice.

`state.prompt.freeText` — when true — says the question offers the runtime's
free-text row (`Type something`, or `Type something else`) and that a driver can answer through it
(muster issue #206). The row is still one of `options`, at its own index, so
the numbering a caller already relies on does not move; it is not one of the
agent's choices, and a client drawing the options as a list should draw it as an
input. Answer it with `{"text": "...", "nonce": "..."}`: the driver puts the
highlight on that row, types the text, **reads the row back**, and only then
confirms; the receipt is `submitted` only once the answered question has left the
screen (the next tab, the review screen, or nothing) and never carries the text
back. On a multi-select question `text` rides with `choices` — the boxes to leave
ticked and the free-text row's own content together name the end state — and the
dialog moves ONE step on and stops, exactly as `choices` alone does; `text`
without `choices` there leaves no box ticked. `text` cannot be combined with
`choice` or `cancel`.

Send `text` **only** to a prompt reporting `freeText: true`. That is the same
rule as `choices`, and for the same reason: a peer built before `text` existed
never reports the field, would ignore it, and would read the remaining
`{"nonce": ...}` as "accept the highlighted option". `Response.text` is a
pointer on the wire type so that `{"text": ""}` stays a field when a
peer-relaying driver marshals the body onward — a plain string with `omitempty`
would arrive as `{}` — and an empty or blank text is a `400`: confirming the
runtime's free-text field while it is EMPTY declines the whole dialog, every
question in it, so an empty answer must never reach a driver. `text` is held to
the byte limit `input` is (`maxInputBytes`, muster issue #114) at the same
boundary, for a local and a relayed request alike, and is put through the same
control-byte sanitiser; a leading `!` or `/` is not refused, because the answer
field — unlike the composer — was measured to take both as plain text.

`freeText` fails to absent (§5.7): it is set only on the shapes whose key
sequence was measured — a numbered menu without a preview pane, and on a
multi-select question the row directly after the boxes — and never on a review
screen. It is absent again once the row holds text, because the row is found by
its placeholder: a person's text, or an earlier attempt's, is not typed over. A
`text` sent to such a prompt is refused. On a single-select question `choice` or
`cancel` answers it: the row's own number hands in what it holds, as does `0` while the highlight is on
it, and a listed option's number chooses that option. On the second card design
the runtime passes what the row holds along with a listed choice, as notes.

**The free-text row is a text field, and `choice` allows for the highlight being
on it** (muster issue #829). A digit sent there is typed into the field, so a
driver first moves the highlight up to a listed option, reading each step back,
and only then sends the digit; the receipt says it did. The same holds from the
rows below the field (the chat row, `Submit`), where a digit does nothing. If the
highlight does not read back on a listed option, no digit is sent and the receipt
is `unknown`. Accepting the highlighted row (no `choice`) while it is the filled
field sends Enter alone, so nothing is added to the text; while it is the empty
field the call is `refused`, as is `choice` naming that empty row from there.

**Two dialogs have text rows of their own** (muster issue #837): a
tool-permission dialog after a person pressed `Tab` on `Yes` or `No`, and the
plan approval dialog's `Tell Claude what to change` row. Neither reports
`freeText`, so `text` is refused on both. While the highlight is on such a row:

- accepting the highlighted row (no `choice`) is `refused`, whether the row is
  empty or filled: somebody is typing there. No key is sent.
- `choice` moves the highlight off the row first, reading each step back, and
  then sends the digit; the receipt says it did. If it does not read back, no
  digit is sent and the receipt is `unknown`.
- `choice` naming the row itself answers with it. A permission row hands in the
  words it holds, or is a plain `Yes`/`No` while empty. The plan row rejects the
  plan with its words, and while empty the call is `refused`, wherever the
  highlight is.
- `cancel` dismisses the dialog and hands in no words.

The runtime's own behaviour, which the driver does not change: on the plan
dialog, the words in the row go along with an answer chosen elsewhere (an
approval included), and accepting a listed option takes them along too.

No receipt repeats what a row holds. A permission dialog's first and last rows
are named by their opening word alone (`Yes`, `No`), because a row a person
typed behind looks like any other once the highlight leaves it.

The receipt for a `choice`, or for accepting the highlighted row, is not
`submitted` while the screen still shows the
same question with only one row's words changed.

**A question on a runtime with no screen** (muster #812, the `opencode` runtime) uses the same
fields, built from the runtime's own record of the question. The prompt has no `kind` and no
`selected`. `options` are the question's choices, then `Type something` when words of the caller's
own are taken (`freeText: true`); on a multi-select question every row is painted `[ ] Label`.
Differences a caller sees:

- An ask of several questions is shown one question at a time, with `tabs` and `tab` for progress,
  and the nonce is per question. `submitted` on any but the last means the answer is kept by the
  service and **nothing has reached the runtime**; the last one hands every answer over in one
  reply. There is no review screen. The runtime would take a partial reply and tell its model the
  rest is unanswered, which is why nothing is sent early. Kept answers do not survive a service
  restart.
- The nonce is required when the ask holds more than one question.
- `cancel` dismisses the whole ask.
- A bare `choice` on a multi-select question, the free-text row named by number, or no answer at
  all is `refused`: nothing is highlighted, so there is no default.

`state.prompt.tabs` and `state.prompt.tab` report the tab bar of a tabbed dialog
(muster issue #242). `tabs` is one `{header, state}` per question tab in the
order the bar shows them — `state` is `answered` (painted ☒), `current` (the tab
on screen, even if it was answered earlier) or `pending` (☐) — and `tab` is the
0-based index of the current one. The bar's own `Submit` tab is not a question
and is not listed. They are read from the bar's row of the same capture the
question is, so they cannot disagree with it; they carry the tab *headers* and
nothing of another tab's question or options, which the runtime does not draw
until that tab is current. Both fail to absent (§5.7): on a dialog with fewer than
two questions, on a bar whose current tab cannot be read (the others' states
would then be a guess, since the current tab is painted ☐ like a pending one),
on a tab painted with a glyph that was never measured, and on a peer that
predates them. `tab` is `0` on the first tab — a value, never omitted for being
zero — and is absent while the highlight is on `Submit` (the review screen), where
`tabs` is present and none of them is current. Walking the tabs to read every
question is not offered: it would move the dialog's focus.

A tool-permission dialog reports what is being approved (muster issue #323). The
runtime draws the tool's title and the call — the command, and its description —
above a dashed divider, and the question about it below. `state.prompt.question`
carries all of those rows, from the dialog's opening rule down to the ask, so a
client rendering an "approve this?" card can show what it is approving; the
divider itself is not part of the text. Its `kind` is `tool-permission` whether
the runtime prints the option's apostrophe as ASCII or typographic. The text is
the screen's, as every other `question` is: it is for showing to a person, and
nothing here is a reason to match on it. `nonce` digests it, so two calls that
share a leading word no longer share a nonce. A dividerless dialog that opens
with a rule is anchored at that rule, so its question is read whole rather than
kept as only the rows nearest the options (muster issue #661); rows above the
rule are not part of it. A dialog with neither a divider nor a rule reads as
before. `GET …/turns` still carries no `pending` for this dialog; `question` is
the only place the call is reported.

`state.prompt.autoDenyAt` (muster issue #353) is when the runtime will deny the
request by itself, as an RFC 3339 time, for a tool-permission dialog that shows an
unattended-session countdown ("will automatically deny this request in m:ss", or
"will automatically block this request in m:ss" in later runtime versions).
The service computes it from the countdown when the screen is read. The countdown
row is read out of `question` and is not part of `nonce`: it changes every second
while the dialog does not, so a client's `respond` with a nonce read a few seconds
earlier still matches the same dialog. Recognition is anchored on the structure
"automatically <word> this request in <m:ss or h:mm:ss>" and nothing around it —
not on the verb, which has already been reworded once (muster issue #429), so
both wordings and one not yet seen are read. The field name `autoDenyAt` is part
of the API and does not follow the runtime's wording. The field is additive and
fails to absent (§5.7): omitted when no countdown is shown, and on a peer that
predates it — absent is not "never denied".

`state.prompt.optionDetails` carries what an option is drawn with besides its
label (muster issue #324): one `{label, description?, preview?}` per entry of
`options`, in the same order, so a client can show "Path A — Full rewrite, slower
but clean". `description` is the row or rows painted under the option (a wrapped
one is a single string, rows joined by a space); `preview` is the preview pane's
text, rows joined by a newline, and is reported on the **highlighted** option
only, because the runtime draws one pane for whichever option is highlighted.
`options` itself is unchanged. The field is additive and fails to absent (§5.7):
it is omitted when no option has a description or a preview, and on a peer that
predates it, so a client checks for it rather than assuming it. It is not part of
`nonce` — a preview follows the highlight, and an answer to a question that did
not change must not be refused. The question's own prose is not in `turns` until
it is answered, so while a question is open this is the only source of what its
options mean.

`state.prompt.contentSource` (muster issue #663) is `"hook"` when the words of
the prompt were taken from the runtime's own report of the call it was asking
about, and `contentAt` is when the runtime reported it. Absent means the prompt
was read from the screen alone, which is every peer and runtime that predates it.
Nothing that decides an answer moves: the screen still says that a dialog is
open, which row is highlighted and what its `nonce` is, so a `respond` needs no
change. Two reads of one dialog may differ in this: the report arrives beside the
dialog, not before it, so the first look can be the screen's. They may differ the
other way too: once a second request that fits the same dialog is reported, and
the two would not say the same words, the prompt is read from the screen again,
with `questionPartial` where it had it.

A question whose options carry a preview is drawn with the option list and a
box side by side, and `state.prompt` reads the LIST only (muster issue
#204): `options` are the labels — a label that wraps across rows is one string —
and never the box's rows beside them, and `question` is the question, not the
dialog's tab bar and not the prose printed above the dialog. `nonce` follows the
prompt and not the highlight: moving the highlight repaints the box but changes
neither the question nor the options, so it does not change the nonce, while
answering one tab of a tabbed dialog, or moving to another, does. A preview
taller than the capture window no longer hides the dialog: the runtime clamps a
pane to 24 lines, which with the dialog's chrome is more rows than the classifier
scans, and a session blocked on it used to read as `idle`.

`respond` answers such a question in two keys, because on this layout a digit only
MOVES the highlight (and the box) and Enter commits the highlighted row and
advances. The two are never sent together — the runtime keeps one key of several
sent at once, so "2, Enter" recorded the default and not 2 — and the highlight is
read back on the chosen row before Enter is pressed. A receipt says which question
of a tabbed dialog it answered ("on question 1 of 2"), and `submitted` means the
answered prompt is no longer on screen: moving on to the next tab counts. If the
highlight does not arrive the receipt is `unknown`, no confirm key was sent, and
the question is still up. When the highlight sits on no option — on the row below
the list — `respond` refuses, because a digit sent from there may be typed into a
field.

**Send `nonce`.** It is `SessionPrompt.nonce` from the state you read, and it
is the whole of the protection: a caller reads a prompt, shows it to a human,
and answers a minute later — by which time the session may be showing a
DIFFERENT question in the same place, and an answer submitted by index would be
applied to it silently. With the nonce that becomes a refusal.

It is optional only for a human answering something they are looking at right
now. An automated caller that omits it is choosing to answer whatever happens
to be on screen; a driver that answers unchecked must say so in the receipt.

Answers a prompt the session is blocked on. Refused as an ordinary 200 when the
session is not at a prompt — a keypress delivered to a session that is not
asking anything is consumed by whatever it is doing.

This is not a flag on `input`, because `input` must guarantee it never produces
a keystroke: a message containing `C-c` must not interrupt the session
receiving it (§3 of the abstraction).

```
POST /v1/machines/{machine}/sessions/{id}/keys?expect=<screenDigest>&startedAt=&runtime=
{ "key": "Down" }

→ 200 { "outcome": "submitted" | "refused" | "unknown", "reason": "..." }
→ 400 if `key` is outside the vocabulary below
→ 409 if `expect` does not match the screen now, or none was supplied
→ 501 if the driver cannot deliver a key event (§4.3 `deliversRawKeys: false`)
```

Delivers ONE raw key event to a session's screen. It exists for the full-screen
dialogs a driver does not recognise — navigated with arrow keys, confirmed with
a bare Enter — which `respond` cannot answer and `input` must never learn to.
It also carries one key that is not a dialog key at all: `BTab`, which cycles the
runtime's permission mode from an idle composer (below, and muster #188).

**It is not a flag on `respond`.** `respond` refuses whenever the driver sees no
prompt, and that refusal is the whole of its safety: a keypress delivered to a
session that is not asking anything is consumed invisibly by whatever it is
doing. The screens this route exists for are exactly the unrecognised ones, so
folding it in would mean relaxing that check for the case it was written to
exclude. This route pays for its own safety instead.

**`expect` is `state.screenDigest`, and it replaces the nonce.** There is no
`prompt` on an unrecognised screen and therefore no `SessionPrompt.nonce`, so
the caller quotes back a fingerprint of the screen it read — the same discipline
`discard` uses with `composerDigest` and `DELETE` with `startedAt`. A screen
that has moved on is `409`: well-formed request, stale belief. It is
**required**; a caller that has not read the screen has no business pressing
Enter on it.

`state.screenDigest` is new and is published by any driver that can produce one.
It is a fingerprint and never the text: the pane holds a conversation, and a
read that returned it would make every listing a transcript leak. It is not
comparable across drivers or across restarts — quote it back, never compute one.

**Vocabulary, closed:** `Up` `Down` `Left` `Right` `Enter` `Escape` — move,
accept, dismiss — and `BTab` (Shift+Tab, spelled as the multiplexer spells it),
admitted by ruling rather than by that argument; see the next section. Anything
else is `invalid`, rejected before any driver is consulted, plain `Tab` and
every other spelling of Shift+Tab included: names are matched exactly. Absent by
design: every character key, which is `input`'s job and whose guarantee is that
a message never becomes a keystroke; and every control key — `C-c` is
`interrupt`, `C-u` is `discard` — each of which has corroboration and
confirmation a blind keypress cannot offer. An endpoint accepting arbitrary key
names would quietly become a second, unreviewed way to do everything else here.

**`BTab` changes what the session may do (muster #188).** On an idle
composer the runtime cycles its permission mode on Shift+Tab (default, accept
edits, plan, auto…), and for most of those modes that is the only way to reach
them: a client with no terminal in front of it can move a live session between
modes through this route and no other. Some of those modes let the agent act
unattended with less asking, so a press can **escalate** a session — and which
mode a press lands in is the runtime's own cycle, which this service neither
reads nor chooses.

The decision, recorded so no reader has to infer it: `BTab` is under the
**existing `keys` grant**. There is no grant of its own for changing a mode and
none that separates escalating from de-escalating, so **any principal holding
`keys` can escalate any session it can reach** — granting `keys` is granting
that. A deployment that wants the arrow keys without the escalation cannot have
it from this version; that is a change to the grants table (§5) and is a new
ruling, not a configuration.

What `BTab` promises, and what it does not:

- It is **not a mode setter.** One request is one press. `submitted` means the
  screen changed under the key — not that the mode changed, and not which mode
  the session is now in, and this route never claims to know it. A client that
  wants a named mode reads `state.permissionMode` (above; muster #194) after
  each press and repeats, re-reading `state` for a fresh `screenDigest` between
  presses — and stops on `unknown` or on a mode it did not expect, since the
  runtime's cycle skips modes a build does not offer and a press cannot be counted.
- It is **exempt from one refusal the arrows have**: the arrow keys are refused
  on an idle, empty composer because there they drive the runtime's own
  interface (measured: `Left` opens its agent view); an idle, empty composer is
  the one place `BTab` is meant to be pressed.
- It is **subject to every other refusal**, unchanged — `expect` required and
  current, a composer holding unsent text, a composer taller than the capture
  window, a recognised prompt (answered through `respond`). It waits for the
  session's composer lock like every key but `Escape`.
- A service that predates it answers `400` naming the keys it does deliver;
  across a peer relay the machine that runs the session decides, so a caller
  sees that `400` from the far end.

**One key per request**, and no sequence field. After the first key the screen
is different, so every later key in a batch would be delivered against a digest
describing something that no longer exists — reintroducing exactly what `expect`
prevents. `Down Down Enter` is three requests with a read between each. That is
the honest price of three corroborated keypresses.

**Two refusals hold regardless of the digest**, as ordinary 200 outcomes:

- the composer holds unsent text — `Enter` would submit somebody's half-typed
  message, which is the harm `send` already refuses to cause;
- the session is at a prompt the driver DID recognise — answer it through
  `respond`, which verifies a nonce and can say which option it chose. Falling
  back to a blind arrow key is a downgrade dressed as a capability.
  "Recognised" means exactly what a state read of the same screen publishes:
  this refusal fires if and only if that read would hand the caller a `prompt`
  and its `nonce`, never on a screen the read still reports without one. Two
  endpoints classifying one screen differently leave a caller with no verified
  move — `respond` has no nonce to quote, `keys` refuses — so a driver must
  decide both from one classification (muster #159).

**`submitted` means the screen changed under the key.** A key a dialog swallows
leaves the session exactly as stuck as before, so an unchanged screen is
reported `unknown` with the reason saying so — never `submitted`. A legitimate
no-op (`Down` at the bottom of a list) reports the same way, because from
outside the dialog the two are the same observation and inventing a distinction
would mean claiming to know what the dialog is.

It requires its own **`keys` grant** (§6), not `send`. `respond` shares `send`
on a same-blast-radius argument that does not survive here: `respond` is gated
by a recognised prompt and this deliberately is not, so an operator may permit
one and withhold the other — and, since `BTab` (above), `keys` is also the grant
that can escalate a session. Absent means denied, so no existing principal gains
it by upgrading — which means a fresh deployment cannot press a key until an
operator explicitly grants it, on purpose, not as an oversight (muster
#68). `deliversRawKeys: true` on a runtime is a statement about the DRIVER;
whether any caller may reach it is a separate, orthogonal fact this grant
alone controls, and a capability that reads as present while every caller is
refused looks identical to the endpoint not existing.

**A federated keypress needs two grants, at two different machines, discovered
in the wrong order if you only read the refusal you hit first (#68).** The
machine that will actually run the key needs `keys`; the machine relaying the
request there needs `relay` — the ordinary grant §13 already requires for any
proxied mutation, nothing special to `keys`. A caller debugging the relayed
path who fixes the `keys` refusal first (because that is the grant named in
the first 401) will find the call still refused, now naming `relay` — not a
second bug, the other half of the same requirement.

```
POST   /v1/machines/{machine}/sessions/{id}/interrupt?runtime=   → 202
DELETE /v1/machines/{machine}/sessions/{id}?runtime=&reason=      → 202
```

`reason` (muster #993) is an optional label for why the session is closed, kept
on the closed record as `closedFor.reason` (§3.2) and on the audit line. It is
one line of at most 200 bytes of UTF-8 without control characters or line
separators; anything else, or the parameter given twice, is `400 invalid` and
**nothing is closed**. Empty is none. A relayed close forwards it, with what the
entering machine verified about its caller, and the machine that owns the
session records both; the relaying machine records nothing. A peer that predates
the parameter closes the session and keeps no reason.

Both are `202 Accepted`: they express intent, and confirmation arrives as a
state change on the event stream. A driver may not be able to promise
synchronous completion, and pretending otherwise would be emulation.

**A close whose runtime cannot be asked still goes ahead (muster #473).** A
session this service started in a process of its own is removed by stopping that
process and dropping the record, and the runtime's own read of the session is
only a confirmation of what the service already knows. When that read fails — the
runtime answers with an error of its own, or does not answer — the close is still
`202`, and the answer carries one more field, `note`, in prose for a person: the
runtime's own confirmation was not available, and why. The field is absent on every
ordinary close and a caller never parses it. Only a runtime that says the session
does not exist makes a close `404`. A runtime whose one server serves every session
keeps its refusal: a failed read of it says nothing about one session's fate. A
bare id (no `?runtime=`) is resolved to the runtime whose own record holds it, even
when that runtime cannot be read — "could not be confirmed against all of them"
remains the answer only when no runtime holds the id and one could not be asked.

### 3.4 Request numbers, replies and the MCP endpoint (muster #638)

A session that holds its own credential (§5) can be **answered**: the message it
sends carries a number, and the receiver answers by that number without knowing
any address.

**Which sends record a request.** `POST …/input` made with a session's own
credential, submitted, and not a person's own turn (`human-relay`), unless the
body says `"expectsReply": false`. A reply records none. A send by any other
principal records none.

**The number.** The sending machine records the request, on disk, before the
message goes anywhere, under a random id. The machine that owns the receiving
session gives it a number: one counter for the whole machine, kept across
restarts and never given twice, and the same for the same request however often
it is sent. A conversation that is resumed still shows its old numbers under a
new credential; answering one is `no-such-request`. **One exception:** when the
service's own paced relaunch (§3.5) closes a session and has shown that the new
one holds the same conversation, it moves the old session's records, sent and
received, to the new credential, and the numbers answer as before (muster #766).
No caller can ask for that move, and a close and resume by hand does not make it.
The message's first line reads `[from #<number>: <sender>]`. Only that
first line is the service's: a similar line further down is text the sender
wrote. The receipt's `reply` field carries `request` and `number`, or a `reason`
why there is none (the receiving session has no credential of its own; no reply
could be sent back to the peer, or accepted from it; the peer runs a build that
records no requests; the record could not be saved). **A message with no number
is delivered all the same.** A repeat of a send that no attempt confirmed
(submitted, queued or delivered) is the same request and keeps its number; once
confirmed, the same text is a new request.

A record holds the two sessions, the target and a hash of the text, never the
text. It is kept 30 days, at most 200 per session each way. When a session's
records are full, those from the same sender (for a relayed request, the same
peer) go first, answered ones before the rest.

**A held message that carries a number stays with its session.** The release
checks, listing only that session's runtime, that the session it was sent to is
still there: renamed, the hold moves with it; closed or replaced by another
under the same name, the hold ends `ended`; not verifiable right now, it waits.
The session's own row, with the start time on record, is verification enough even
when the rest of the listing could not be read; only a session that is not in the
listing needs a complete one. The same holds for the session a reply goes to.
After a restart, no listing is made for this check until the startup reconcile
has finished.
With session credentials switched off the check cannot be made, and the text is
delivered by name without a number.

**Across a relay** the relaying machine sends the request id in the
`Fleet-Reply-Request` header, `v=<base64url>`, and a peer that signs its requests
adds `; sig=<base64url>` (§5). A peer built before the header ignores it and
delivers the message without a number. The owning machine honours it only on a
relayed call from a principal holding `relay` whose stamped sender is one of its
configured peers — with a principal table, the very peer that made the call — and
only when that machine could send the reply back.

```
POST /v1/machines/{machine}/requests/{request}/input
{ "text": "...", "from"?: {…} }

→ 200 a DeliveryReceipt, as for …/input, with no "reply"
→ 404 not_found  reason "no-such-request"   nothing recorded under that id for this caller
→ 404 not_found  reason "sender-closed"     the session that sent it has closed
→ 409 conflict, retryable, reason "relaunching"   a paced relaunch is replacing it (§3.5)
→ 504 unreachable, retryable                whether it is still open could not be checked
```

`{machine}` is the machine the request came from. The reply goes to the session
that sent it, under the name it has **now**, and reaches no other: a session that
closed stays closed even if a new one takes its name. That holds up to the write
itself (muster #938): the write is bound to the start time of the session that was
checked, so a name taken between the check and the write is written nothing.
A session found closed then answers `sender-closed`; otherwise the reply is
`deferred` and released as any held reply. A held message that carries a reply
number is bound the same way to the session it was addressed to. A runtime that
reports no start time for a session is written by name. It is delivered as
`…/input` would deliver it — held, refused and audited the same way, always
submitted, always labelled with its sender — and needs the `send` grant (`relay`
for a peer, as §5 says). `route`, `submit`, the resume and replace flags,
`expect`, the human-relay assertion and a human proof are not read.

A session credential may call it only for a request that session received. A
peer may call it only for a request that was addressed to that peer. On a machine
with no principal table any other holder of the token who knows the id may
answer it, as it could address the sender directly.

A hold of a reply is a repeat only of a reply to the **same request**: the same
words answering two requests are two messages. A held reply ends `ended` when the
session it answers closes. An accepted reply marks the request answered; the
request stays answerable.

**A stop without a reply (muster #718, ADR 718).** The machine that owns the
receiving session watches every request it numbered, from the send until an
accepted reply, a final reason or the end of the record. The receipt's `reply`
says so with `notice: true`; `noticeReason`, at most 512 bytes, says that the
session's turns cannot be read, and then only `session closed` can be told. Both are absent when nothing is watched, and from a peer that
predates them. A message that was refused is not watched.

The reasons are a closed set. `finished`: the turn that took the message ended
with a model response, and no helper of the session runs. `failed`: that turn's
newest outcome is an error, or the conversation was replaced before an answer.
`session closed`: the receiving session's credential record ended, a paced relaunch
excepted. These three are final. `usage limit` and `waiting for an answer` (the
same prompt on two reads, after the message was taken) leave the request open. A
reading that is missing or unknown is never `finished`.

Each reason is written to disk before it is told, and told at most once for a
request: the receiving machine repeats it until the sending machine has it, and
the sending machine remembers what it was told. A machine that cannot be reached
is tried again, at most a minute apart, for as long as the record lives. The
sending machine writes the notice into the session that sent the request, under
the name it has now, as `…/input` would deliver a message from `muster` with no
number; it is held, ordered and audited like one, and not counted as a session's
message (muster #750):

```
request #<number>: session <id> on <machine> stopped: <reason>
```

`<id>` is the one the send named; no text of the receiver's or its machine's is in
it.

```
POST /v1/machines/{machine}/requests/{request}/stop
{ "reason": "finished" | "failed" | "session closed" | "usage limit" | "waiting for an answer" }

→ 200 { "accepted": true }                  delivered, held, told before, or no longer wanted
→ 400 invalid                               another reason, or another field
→ 404 not_found                             no such request for this caller, or its sender has closed: do not repeat
→ any other error                           nothing was written: repeat

GET /v1/machines/{machine}/requests/{request}/final-message

→ 200 { "status": "answer", "text": "...", "truncated"?: true }
→ 200 { "status": "not_finished" | "no_answer", "reason": "..." }
→ 404 not_found  reason "no-such-request"   nothing recorded under that id for this caller
```

`{machine}` is the machine the request came from. Both need the `send` grant. The
first is for the peer the request was sent to, and no session may call it. The
second is for the session that sent the request; that session's machine asks the
peer that has the text, which answers only the machine the request came from. On a
machine with no principal table, any holder of the token who knows the id may call
either.

The text is the last the receiving session wrote in the turn that took the
message, copied when that turn ended: at most 16 KiB, never a later message, and
only when it can be this sender's alone. `no_answer` with a reason covers the
rest: another sender's message was in the same turn, the message joined a turn
already running, another turn began first, the turn failed, the session replied,
or the text is no longer kept.

**`POST /v1/mcp`** serves four tools over the Model Context Protocol's
streamable HTTP transport, for a session to use from inside its own runtime.

- **Loopback only.** The request's remote address, the address it was accepted
  on, `Host`, and `Origin` if present, must all name loopback; otherwise `403`
  with kind `unauthorized`, reason `not-loopback`. Its status departs from its
  kind's, as the router's `405` does (§2). It adds no listener.
- **A live session credential only.** Any other valid credential is `401`,
  reason `session-only`. **One exception (muster #639):** a token minted for a
  session that has no id yet may `initialize`, `ping`, `tools/list` and notify,
  and every `tools/call` with it is a tool result of kind `unreachable`. A
  runtime connects its tool servers as it starts and does not try a failed one
  again, and some name their session only afterwards. It reaches no other route.
- **While the service is starting**, a machine that gives sessions this tool
  answers the handshake on its loopback listeners and drops every other request
  without an answer (muster #639).
- Each request is one JSON-RPC 2.0 message and each answer one
  `application/json` body; there is no stream and no `Mcp-Session-Id`, and `GET`
  and `DELETE` are `405`. Protocol revisions `2025-06-18` and `2025-11-25` are
  spoken; an unsupported `MCP-Protocol-Version` header is `400`. Methods:
  `initialize`, `ping`, `tools/list`, `tools/call`; a notification is `202`;
  batches are refused.
- `list_sessions()`, `send_message(session, text, machine?, expectsReply?, turn?)`,
  `reply(number, text)`, `read_answer(number, machine?)`. A number that two
  machines gave to the caller's requests is refused without `machine`, naming both.

A tool call is served as the request it stands for — `GET /v1/sessions`,
`POST …/sessions/{id}/input`, the reply route or the final-message route — with the caller's own
credential, so the grants, holds, labels and audit of that route apply. Only the
credential and `Fleet-Deadline-Ms` are carried over: no header of the MCP request
can assert a person or a relayed caller. A delivery receipt of any outcome is an
ordinary tool result; an error answer is a tool result with `isError`, carrying
`kind`, `reason`, `message` and `machine`.

**The message bound (muster #750).** The machine that owns the receiving session
accepts at most `sessionMessagesPerHour` submitted sends and replies an hour into
it from senders that are sessions, local or relayed. The default is 20; the
config file takes a whole number from 1 to 1000, or `"off"`, per machine, and it
is read at start. An accepted send takes one place. A send over the bound is
kept for the receiver's next turn: its receipt is `deferred` with
`limited: true`, a `holdId`, and a reason naming the bound. It is never delivered
as an ordinary send. A send that was not accepted — `refused`, `stalled`,
`ended`, or a driver error — gives its place back; `unknown` keeps it, because it
may have arrived. A held send (#588) is counted once when taken and gives its
place back if that hold ends undelivered. A repeat of an open hold is not
counted, `submit: false` is not counted, and `turn: "next"` is not counted
because it starts no turn.

The occurrence is one per reaching: it opens with the first message the bound
really keeps, and closes at a person's message, the session's close, the setting
being switched off, or an hour after the last message it stopped. While open it
is `state.messageLimit = { perHour, reachedAt, lastAt, kept }` on every read of
the session and is announced once as a `session.limited` event with the same
payload shape as `{ ref, messageLimit }`. `kept` is how many limited messages are
waiting now.

A person's message — a human-relay grant or list, or a valid proof — is not
counted, goes at once, and clears the count. A `turn: "next"` message from a
person never clears it. A message typed straight into a terminal does not pass
the service, so it neither counts nor clears. The count is kept in the state
directory (`session-turns`) and follows a rename and a paced relaunch; a restart
restores it, including an open occurrence, so it does not announce that
occurrence again. It does nothing while `sessionCredentials` is off, because then
no caller is a session.

### 3.5 The paced relaunch (muster #714)

Closes and resumes every session of one runtime **of the machine that answers**, a
few at a time, as one run the service owns. The routes name no machine and are
never relayed to a peer.

```
POST /v1/runtimes/{runtime}/relaunch            (Idempotency-Key required)
{ "sessions": ["id", …]?,          absent = every session of the runtime
  "exclude": ["id", …]?,
  "when": "now" | "at-idle"?,      default "now"
  "assumeOrdinaryLaunch": bool?,
  "ignoreOpenTasks": bool?,        default false
  "env": { "id": { "NAME": "value" } }?,
  "firstBatch": 4?, "batchStep": 4?, "maxBatch": 8?, "gapSeconds": 25?,
  "maxGapSeconds": 120?, "retryLimit": 3?, "retryGapSeconds": 20?,
  "stopAfter": 4?, "expiresInHours": 24? }
→ 202 RelaunchRun              (a repeat of the key answers the same run)
→ 400 invalid for an unknown field, an unknown "when", or more than 1000 ids
→ 401 unauthorized unless the caller holds close, create and send
→ 404 not_found for a runtime the machine does not have
→ 409 conflict, naming the run, while another run of the runtime is running
→ 501 unsupported unless the runtime declares `capabilities.relaunches`, or if
      the service keeps no state directory
→ 504 unreachable (retryable) if the runtime is not up, did not list all of
      its sessions, or the run could not be saved (no run is started)

GET    /v1/runtimes/{runtime}/relaunch/{id}    → 200 RelaunchRun   (`read`)
DELETE /v1/runtimes/{runtime}/relaunch/{id}    → 200 RelaunchRun   (`close`)
```

`DELETE` leaves alone every session not yet closed; one already closed is still
brought back. It answers `504` (retryable) when the cancel could not be saved:
the run is cancelled, but a restart of the service could take it up again. Both answer `404` for a run the machine does not hold. The last
five finished runs are kept.

A pacing value that is not a whole number in its range is **replaced by its
default and named in `warnings`**, not refused: `firstBatch` 1–64, `batchStep`
0–64, `maxBatch` 1–64 (raised to `firstBatch`), `gapSeconds` 0–3600,
`maxGapSeconds` 0–3600 (raised to `gapSeconds`), `retryLimit` 0–20,
`retryGapSeconds` 1–600, `stopAfter` 1–1000, `expiresInHours` 1–168.

```
RelaunchRun
{ "id", "runtime", "when", "createdAt", "expiresAt", "finishedAt"?,
  "status": "running" | "finished" | "finished-with-failures" | "stopped" |
            "cancelled" | "expired",
  "pace":   { "batch", "gapSeconds", "latched" },
  "knobs":  { …the values in force },
  "counts": { "total", "waiting", "inFlight", "resumed", "held", "failed",
              "skipped", "lost" },
  "sessions": [ { "session", "newSession"?, "state", "reason"?, "error"?,
                  "closed"?, "conversationId"?, "promptKind"? } ],
  "warnings"?: [ … ] }
```

A row's `state` is `waiting` → `closing` → `creating` → `settling`, ending
`resumed`, `held` (running again, at a prompt that needs a person), `failed` or
`skipped`. A `waiting` row has a `reason` only while its background tasks keep it
(below).

**No session is closed unless the row that can bring it back is on disk.** If a
write fails at that point the session is left, and the run ends `stopped` with a
warning; the stop is written as soon as the disk accepts it. Once a session is
closed it is created again whether or not later writes succeed.

**What makes a session safe to close.** All of these, checked again immediately
before the close, or the row keeps its session and says why:

- the launch can be repeated: its recorded recipe, or `assumeOrdinaryLaunch`
  where nothing was recorded (`launch-unrecorded`). A session that had a caller
  environment needs `env` for it, naming exactly the variables it was created
  with (`caller-environment`, `environment-mismatch`); one created from an agent
  definition is never relaunched (`agent-spec`). `assumeOrdinaryLaunch` stands in
  only for what is not recorded.
- a create would be accepted today: the runtime is up, the folder, the context
  file and every tool-server file are there (`folder-unusable`,
  `file-unreadable`), and the machine's current policies and the grants carried
  forward accept it (`create-refused`). Today's sandbox policy applies to the
  sandbox the session's create asked for.
- its conversation is known and its record holds at least one entry
  (`conversation-unknown`, `conversation-empty`), and no other listed session
  holds it (`conversation-live`).
- the new session would be no less confined. The permission mode asked for is
  the one the listing reads, `default` included, else an explicit `default` the
  session was created with; a session for which neither is known, or whose mode
  a create cannot name, is left (`permission-mode-unknown`). A session listed
  as sandboxed is left when a create of it today would have no sandbox
  (`sandbox-lost`), whatever `assumeOrdinaryLaunch` says. Policies are applied
  with the marker the session was created with, even after a rename took it off
  the name; where this machine's environment for the session depends on that
  marker, which a create would have to put back on the name, the session is left
  (`marker-environment`). `sandbox-lost` and `marker-environment` are checked
  once more before the create, and end a closed row `failed` there.
- no other changing call is in progress (`input-pending`), and two state reads at
  least 2 s apart both find it `idle` or `quota_blocked` with no prompt, no unsent
  text and no held send (`working`, `unsent-input`, `prompt`, `input-pending`,
  `state-unread`). The close quotes the listed `startedAt`.
- no background work it started is still open (muster #973; below).

**Open background tasks.** A session reads `idle` while work it left in the
background still runs, and a close loses that work. The run reads
`state.openTasks` (muster #963) with a single-session read of its own, twice, at
least 2 s apart, each time before the state read, which stays the last one.

| What the read says | `when: "now"` | `when: "at-idle"` |
|---|---|---|
| `[]` | goes on | goes on |
| one or more tasks | `skipped`, `open-tasks` | `waiting`, `open-tasks` |
| the list is absent (not known) | `waiting`, `open-tasks-unknown`, then `skipped` after 60 s | the same |
| the read failed | `skipped`, `state-unread` | `waiting`, `state-unread` |

The row's `error` names up to five tasks by kind, id and tool, or gives the
read's own error. A session kept by open tasks is read again every 30 s. A task
may never end (a shell running a development server does not): the run does not
guess from the kind, so such a row waits until the run expires or is cancelled,
and ends `skipped` with that reason (`expired`, `cancelled`) and the tasks still
in `error`. To close it all the same, cancel the run and start one with
`sessions` and `ignoreOpenTasks`.

**`ignoreOpenTasks: true`** reads no tasks: the run closes whether work is open,
not known or neither, and every other check still applies. A runtime that does
not declare `reportsOpenTasks` is relaunched without this check, and the run says
so in `warnings`.

**What these checks do not look at.** Work that `state.openTasks` does not list,
what an agent the session delegated to has itself left running among it, is
**lost with the close**. So is what a person is typing into an attached terminal
between the last read and the close: the mark holds back calls to this service,
not a keyboard. Leave such a session out with `exclude`.

Under `"at-idle"` a session the listing shows busy is not read on its own, and a
pass in which nothing changes writes nothing.

Under `when: "now"` a session that is busy is skipped; under `"at-idle"` it stays
`waiting` until it passes or the run expires (`expired`). A rename during the run
is followed (same start and conversation, in a complete listing); a different
session under the same id is `session-replaced`, and one that cannot be found is
`session-gone`.

While a row is `closing`, `creating` or `settling`, every call that would change
that session is refused `409` `relaunching`, held sends wait, and the closer
leaves it alone.

**The session that comes back** has its name, folder, conversation and labels, and
is launched the way it was first launched; a model or effort switched since then
wins (and, the conversation being the same, a record entry reads the same `sender`
and `labelLine` as before the run, muster #738; its `sender.session` stays the id at
delivery), and it is asked for the permission mode above (the rest of the resume carry,
§3.3, applies). One renamed without its marker comes back without the `marker`
field. A runtime that gives it another id ends the row `failed` `name-taken`,
naming the new one. If the conversation is already running as another session when
the create is due, none is made: the row ends `failed` `conversation-live`, with
that id in `newSession`.

**A sleep time comes back with it** (muster #1026). The value the closed session
was held to is recorded on the run's row and given to the create that replaces it,
marked as carried — the run does not call the session's sleep route. A value the
machine or runtime can no longer honour (the bounds tightened, or the runtime
stopped declaring `sleep`) is dropped to the default and logged, never refused: it
is the exception to the `501`/`400` refusals of §3.2, because a sleep time must not
cost a session its restart.

The new session has a **new credential**, and the run moves to it what the old
one's credential held: its request records (§3.4) and its list of sent messages
(§3.2, muster #978). A reply to a numbered message the old session sent reaches
the new one, the new one answers by number what the old one received, it reads
with `read_answer` what was asked by number, and `GET …/{id}/sent` lists what
was sent before the run ahead of what it sends itself. The numbers do not change.
Only the records on this machine name a credential, so nothing changes on a peer.

- **Proof first (muster #766).** Both move only once a listing shows the new
  session, started after the close, holding the conversation the old one held as
  it was closed. A session that reads ready before the listing names its
  conversation is waited for, up to 60 s from its launch, and its row stays
  `settling`. After that the row ends `resumed` with **nothing moved**, and its
  `error` says so. A row with neither request records nor sent messages to move
  does not wait.
- **Every other end of a row moves nothing:** `failed` and `skipped`, and `held`
  unless the conversation is already shown when the prompt is seen (a held row is
  not waited for: a person has to answer it).
- **One write for each.** The request records are one document, holding both
  sides of each request, and the sent list is another; the records are written
  first. A write that fails moves nothing of its document and is tried again
  while the row is waited for, and the row's `error` names what stayed behind.
- **A restart between the two writes** leaves the request records moved and the
  sent list not: until the run goes on, `GET …/{id}/sent` lists only what the new
  session sent itself. The row is still `settling`, so the next start asks for
  the proof again and moves the list, once. If the proof cannot be made again,
  or the new session has exited, the row ends with the list not moved; its
  entries are read by nobody and expire. A row that has ended is not tried again.
- **Until the move**, what would otherwise end `sender-closed` or
  `no-such-request` is refused `409` `relaunching`, to be tried again: a reply to
  the session, from this machine or a peer, and the new session's own `reply` and
  `read_answer`. A stop notice for it is tried again too.

While a row holds a session, a reply to it is refused `relaunching` like any
other send.

**The new session is watched** until it reads `idle`, `working` or
`quota_blocked` with no prompt (`resumed`); a resume the runtime did not honour
is `conversation-not-resumed`, and 60 s with no answer is `unconfirmed`. The
runtime's **startup menu** — a prompt of kind `sign-in-required`, or an unnamed
one with exactly one "Retry now" — is answered through `respond`, at most
`retryLimit` times, `retryGapSeconds` apart, then the row is `held`
(`startup-menu`). No other prompt is answered. A prompt that offers free text
(an option beginning "Type something" or "Chat about") is never the menu, an
unnamed prompt is the menu only when the option reads "Retry now" and nothing
more, and a session started before a restart of the service that had shown no
menu until then ends `held` on whatever it shows, unanswered.

**Pace.** A batch of `firstBatch`, then `batchStep` more after each clean batch up
to `maxBatch`; `gapSeconds` from one batch's last launch to the next, and never
before every row of the batch has ended. The first startup menu latches the run:
batches go back to `firstBatch` for good, and each batch that shows the menu
doubles the gap up to `maxGapSeconds`. After `stopAfter` launched rows in a row
end `held` or `failed`, nothing more is closed and the run ends `stopped`.

**A session that cannot be created again** is tried three times, each with a new
idempotency key and after looking whether an earlier try started it, then ends
`failed` `create-failed` with `closed: true`, the last error and the conversation
id, and counts as `lost`.

A stop of the service closes no further session, even in the middle of a batch.
`counts.lost` is the rows that were closed and are not running: `create-failed`,
`environment-lost`, `exited`, `sandbox-lost`, `marker-environment`.

**A restart** continues the run from what is on disk: a row caught mid-step is
looked for before anything is closed or created, the latch and the gap are kept,
and batches start again at `firstBatch`. Environment values are held in memory
only and never written: after a restart, a session still waiting for them is
skipped `environment-lost`, and one already closed without a way back is `failed`
`environment-lost`, with the variable names in `error`.


### 3.6 Resuming after a usage limit (muster #623)

A usage limit cuts sessions off (session-abstraction.md §2.3, `QuotaBlock`), and
they stay cut off after it resets, because nothing sends to them. This is the
service sending: **to one session first, and to the rest only after that one has
answered.**

```
POST /v1/runtimes/{runtime}/quota/resume
{ "credential": "…" }        ← optional; the body may be empty; an unknown field is 400

202 { "runs": [ QuotaResumeRun ] }     a run started, or one already going was joined
200 { "runs": [ QuotaResumeRun ] }     nothing could be sent to; `skipped` says why ([] = nothing was cut off)
```

It needs the **`send` grant**. A session credential is refused (§5). It covers
the sessions of the machine that answers and **is never relayed to a peer**.
`404` is an unknown runtime; `501 unsupported` is a runtime whose driver does not
remember which sessions were cut off, or a service with no state directory, which
could not keep a session from being sent to twice; `409 conflict` is a named
`credential` the runtime refused (`cause: "credential-refused"`), which no resume
can help.

```
QuotaResumeRun {
  id?        : string        // absent on a run that was not started
  runtime    : string
  credential : string
  trigger    : "auto" | "manual"
  phase      : "probing" | "resuming" | "done"
  reason?    : string        // why a done run is over
  startedAt  : Timestamp
  endedAt?   : Timestamp
  eligible   : number        // how many sessions could be sent to when it started
  skipped    : [ { id, reason } ]
  sessions   : [ { id, state, role: "probe" | "paced", outcome?, at } ]
  joined?    : boolean       // this call found a run already going and started none
}
```

`sessions[].state` is `sent` (written, nothing recorded since), `resumed` (its
record shows an answer), `refused` (its record shows the limit again) or
`account_changed_dialog` (it stands on the *account-changed* dialog; the resume
reports it and **never answers it**, whatever `accountChanged` is set to). `reason` is `completed`, `probe_refused`,
`refused`, `probe_timeout`, `still_blocked`, `nothing_sent`, `nothing_eligible`,
`credential_refused` or `setting_off`. Both sets, and the skip reasons (`prompt`, `working`,
`unsent_input`, `not_waiting`, `hold`, `done`, `relaunching`, `state_unread`,
`already_resumed`, `claim_failed`, `not_accepted`, `stalled`, `not_ready`,
`ended`, `state_not_saved`), are open on read.

**Two triggers.** A person's call, above, works with the setting off, and before
the reset time: the probe keeps the cost of being early to one refused message.
It takes every cut-off refused in the last 8 days that has not been resumed
already, whether or not its refusal named a time. A call that finds an automatic
run going **takes it over**: the run reads `trigger: "manual"`, sends under the
caller's name and covers everything a call covers. With `quota.resumeAfterReset:
"on"` the service also starts a run by itself, and only then:

- the cut-off's refusal named a reset time, and it is **2 minutes or more past**;
- that time, or the later reset of the same limit, is at most **24 hours** old
  (a refusal within a day of the last known reset belongs to the same limit);
- the credential has no block, or one that has read `reset_due` and is at least
  **15 minutes** old.

**Never resumed:** a session the runtime did not refuse; one with a question on
screen, unsent text, a send already held for it or the `done` label; one a paced
relaunch holds; one already resumed for this refusal. A resume never creates a
hold: a "continue" delivered hours later could land after the person had already
continued.

**The order.** Oldest refusal first. The probe is one send, and no other follows
until its record shows an answer. A send that wrote nothing (refused, stalled,
the session not ready) releases the session and the next oldest probes instead.
Once the probe is answered the rest follow, **at most 4 in any 25 seconds** per
runtime. A refusal from any of them ends the run, and nothing more is sent until
the new reset time. A probe with no answer in 10 minutes ends the run, and the
automatic trigger waits 15 minutes before the next, doubling to 4 hours. A send
whose outcome is unknown is never made again for that refusal. Runs, the claims
and the pace survive a restart.

**Stopping a run.** `quota` is read at start and no route cancels a run, so the
way to stop an automatic one is to set `resumeAfterReset` to `off` and restart:
the service ends every unfinished automatic run before it sends anything, with
`reason: "setting_off"`. A run a person asked for, or took over, goes on. A call
whose run cannot be saved is refused (`unreachable`, retryable) and changes
nothing. A call that takes a run over waits for the sends already being made;
if the caller has gone by then, it changes nothing either.

**One claim per conversation and refusal.** The claim is not tied to the process:
a session closed and resumed into the same conversation reads the same refusal
and is not sent to again.

**What is sent** is the machine's `quota.resumeText`, by default *"The usage
limit has reset. Continue where you stopped, or reply done if nothing is
left."*, as an ordinary input from `muster` (§2.16 label rules apply). It is
recorded in the input audit with `direction: "resumed"`, and announced by
`session.resumed` (§4).

**A login change is not a trigger.** When the runtime records that the login
changed or ended, the block reads `loginChanged: true`; no run starts, no block
clears and no time moves. A person who has signed in again calls the route.

## 4. Events

```
GET /v1/events?cursor=<last-seen>&epoch=<last-seen>&session=&cwdPrefix=&machine=
Accept: text/event-stream
```

`session` may be repeated to name several sessions. Selectors narrow and
compose with AND. Naming is not sugar over `cwdPrefix`: a substrate may charge
per watched session, in which case a caller that can only describe what it
wants pays for every match (§5.5).

`machine` keeps only the frames of that machine (muster #574): it names this
machine or a configured peer, and anything else is `404 not_found`, exactly as
for `GET /v1/sessions`. A frame with no machine of its own is this machine's. It
applies to every frame but `control.resync` — a `source.status`, `machine.quota`
or `machine.account` frame is about a machine, and is kept or dropped on it. It
is also what the service streams from: a peer that no fleet-scoped subscriber
names is not subscribed to (a subscriber naming this machine asks for no peer
at all), and one that a later subscriber needs is added without restarting the
rest. It composes with the other selectors by AND.

Both selectors above apply to every frame that is about one session —
`session.created`, `session.state`, `session.closed`, `session.labels`,
`session.record` — whether that session runs on this machine or the frame was
relayed from a peer. Only
`session.created` carries the session's working directory, so a service
remembers the directory it has seen for each session (from created frames and
from its own listings, and by asking the source when a frame names a session it
has never seen) and applies `cwdPrefix` to the frames that name the session
alone. A frame for a session whose directory the service cannot learn is
delivered, not dropped: an extra frame is recoverable, a silent hole is not
(§7.3). Frames that are not about one session — `source.status`,
`machine.quota`, `machine.account`, `control.resync`, and `session.renamed` —
are never narrowed by either selector.

Server-sent events. Every event carries `cursor`, `epoch`, and the `machine` it
originated from — including events proxied from peers (§13).

Each frame carries the kind twice, deliberately:

```
id: 41
event: session.state
data: {"cursor":41,"epoch":"...","machine":"...","kind":"session.state","payload":{...}}
```

An event relayed from a peer additionally carries `origin`:

```
data: {"cursor":41,"epoch":"<this service>","machine":"<peer>","kind":"session.state",
       "origin":{"cursor":7,"epoch":"<the peer>"},"payload":{...}}
```

`cursor` and `epoch` always belong to the service being talked to, so
resumption is never ambiguous; `origin` preserves the peer's own coordinates so
a caller that later talks to that peer directly can resume there. Proxied
subscriptions ask the peer for `scope=local` (§13.1).

`event:` lets a browser `EventSource` listen by kind; the `kind` property lets
every other client read the stream as framed JSON without parsing SSE; and
`id:` makes a reconnecting browser send `Last-Event-ID` on its own, so
resumption needs no client code. The server honours that header when no
`cursor` parameter is given.

| Event | Payload |
|---|---|
| `session.created` | full session |
| `session.state` | ref + `SessionState` — fired on any **material** change, not only a change of `status`. It is also fired when a session's `agent` is first observed or changes (muster #573) even though nothing in `state` moved: the runtime shows its `--agent` only once it is running, some moments after the session appears. That frame (and a state frame sent at the same moment) adds `agent` and `pins`, the same values as the session's own fields; they are **absent, never empty, on every other frame** — absent means "not stated here", not "none" |
| `session.closed` | ref + final state, plus `reason` (`done` or `idle-lease`) and `principal` (`muster`) when this service's own closer ended the session (muster #694; absent on any other close), plus `finalUsage` (muster #485) when the driver read a figure: the same object as a closed record's `usage`, so a consumer summing spend off the feed does not wait for a listing. It is a separate key from `state.usage` on purpose — that block is a live sample, this is the last word — and is absent, never zero, when nothing was read. Plus `lastState`, `foundAtStart` and `closedFor` (muster #993, the closed record's own, §3.2), from the machine that owns the session, each absent when not known; `closedFor.reason` is the caller's and not the `reason` above. They describe the session of this frame — a runtime can announce a close for one that turns out to live, or a close that then returns an error — and the closed record is the authority. A session found gone at start is announced too, by the service: no driver would |
| `session.renamed` | two forms, by how the session was made (session-abstraction.md §3's `rename`, muster #870). A **fixed-id** session (made while the setting was on): `{ "machine", "id", "name", "previousName"?, "startedAt"?, "corroboration" }` — its **name** changed; `id` is unchanged and `previousName` is the name it held before (absent if none); a subscriber filtering by id needs no re-key, one filtering by name updates from `previousName` to `name`. An **old-shape** session (created with the setting off): `{ "machine", "from", "to", "startedAt"?, "corroboration" }` — its **id** changed, as today; a subscriber filtering by id must re-key on `to`. A subscriber tells them apart by the keys present. The fixed-id form does **not** carry `from`/`to` — a subscriber built before this contract would read a name in `to` as a new id and mistake the frame for a birth. A session on the subprocess runtime — whose id is its runtime's own and already fixed — is always fixed-shape, whatever the setting. The fixed-id form is served since **#872** for a runtime whose id is already fixed; and since **#873** for the terminal runtime while the setting is on; a session whose id is not fixed keeps `from`/`to`. A machine that relays a rename of a fixed-id session announces nothing of its own: the owner's frame is the one |
| `session.labels` | `{ "ref", "startedAt"?, "labels" }` — a session's labels changed, or a create carried some; `labels` is the **whole** map after the change, never the patch (muster #153). A driver's own `session.created` can be observed before a create's labels are stored and carry `{}`; this event is the guarantee |
| `session.record` | `{ "ref", "startedAt"?, "cursor" }` — a session's **record** grew (muster #444). A reference and the cursor `GET …/record` would answer as `next` at that moment; **never content**, and these are the only keys |
| `delivery.deferred`, `delivery.released`, `delivery.ended` | `{ "ref", "holdId", "state", "outcome"?, "reason"?, "sha256"?, "turn"? }` — a deferred send or a waiting message was held, delivered, or ended without delivery (muster #588, #749, §3.3). **Never the text** |
| `session.resumed` | `{ "ref", "startedAt"?, "credential", "cutOffAt", "runId", "role": "probe"\|"paced", "trigger": "auto"\|"manual", "outcome" }` — a usage-limit resume sent to a session, or may have (muster #623, §3.6): one per send. `cutOffAt` is the refusal it answers. **Never the text** |
| `source.status` | a machine's reachability changed |
| `machine.quota` | `{ "machine", "credential", "blocked": bool, "quota"?, "quotas": [...] }` — one **credential** on this machine started or stopped refusing work (muster #490); `quota` is that credential's block while it is blocked, and `quotas` is every credential blocked once this change is applied (empty, never absent, when none is) |
| `machine.account` | `{ "machine", "generation" }` — the local **credential material** of this machine's own sign-in changed where read from a sign-in file (an account folder's sign-in raises nothing, muster #833; a state-file write raises nothing alone, muster #1017) |
| `control.resync` | `{ "reason": "epoch_changed" \| "cursor_expired" \| "feed_gap" }` |

**`session.record` says a record grew, with a cursor and never content** (muster #444;
`docs/adr/444-a-record-that-grew-is-said-with-a-cursor-and-never-content.md`). A client
that holds a cursor from the record route (§3.2) pulls from **its own last cursor** to
read what the event announced; the event's `cursor` is where the record had reached, so
passing it as `since` answers what is recorded *after* the event, which is empty until
the next append. It is opaque and not comparable with another cursor.

- **Coalesced.** At most one event per session per window, the window being the
  driver's own (one pass of the terminal runtime's stream; about 250 ms for `opencode`);
  a client must not rely on a number. A burst of appends is one event.
- **A hint.** The record can grow by something the reader leaves out or has not yet
  settled, and the pull is then an empty page, a normal answer (§2.16). The terminal
  runtime's page also ends before an entry whose send is still running (§3.2, muster #738),
  and a second event follows when that hold ends although the record did not grow.
  `opencode` sends no event whose cursor equals the last it sent for the session.
- **A replaced conversation is an event** with a cursor of the new one: a client's old
  cursor is a conflict against it (§2.16) and it starts again without `since`.
- **Authority.** The feed is read under `read`, so the event is; the content stays under
  `record`. While the operator's `refuseRecordReads` switch is on this machine publishes
  no `session.record` of its own, because the route answers `501 record-off` and pointing
  a client at it would mislead; a frame relayed from a peer is that peer's own statement
  and passes unchanged.
- **Where growth is noticed.** In each driver's own stream, not in the service: the
  terminal runtime on the pass its multiplexer notifications wake (no timer of its own,
  so a record that grows behind a screen that never repaints is reported on the next
  wake), `opencode` off the runtime's bus.

`source.status` exists so a client learns a peer went away as an **event**,
rather than inferring it from data that stopped arriving. Inferring absence
from silence is the failure mode this whole specification is organised against.

**`session.state` fires on any material change**, which is every structured
field a caller branches on: `status`, `confidence`, `waitingOn`, `ambiguity` (muster #582),
`composerDigest`, `strandedDelivery`, the prompt (its options, highlight, **nonce** and `contentSource`, muster #663), `quota`,
`lastTurn`, `stalled` (muster #391; by `since`, so a stall that continues is silent), `turns`, `usage` (muster #285; once per completed request, and its `asOf` alone is not a change), `credentialGeneration` (material only when read from a sign-in file; a state-file change alone is silent, though the field still travels on every event that fires, muster #1017). It began firing on `status` alone, and
everything else then moved underneath a silent feed — including the nonce,
whose entire job is to make an answer submitted against a replaced question
refusable. A feed that under-reports does not merely go stale; it manufactures
the failure `respond` was built to refuse.

Two things are deliberately **not** material, and a client should know it.
`evidence` is prose for humans that §2.3 forbids parsing, and the runtime
repaints it continuously — treating it as a change would emit an event per
keystroke while saying nothing anyone may act on. `since` on its own is a
driver re-stamping when it first observed a status, not the session doing
something different. So a mirror's `evidence` is as fresh as the last material
change; re-read the session when you want the current prose.

**`session.renamed` fires more than once for the same rename** (muster
#103). The first is always `"corroboration": "accepted"`, published the
instant `POST …/rename` returns `202` — the same fact this event always
carried, named honestly now as provisional rather than left to be read as a
durability claim it never was. A rename that reverts (§3.3's own measured
case: a `202`, a correct read for roughly half an hour, then a silent revert,
with nothing on the stream saying so for that whole window) used to leave a
subscriber holding a name that had stopped being true with no way to learn it.
It cannot anymore: exactly one further `session.renamed`, for the same session
(the same `id` and pair of names for a fixed-id session; the same `from`/`to` for
an old-shape one), always follows — never silently omitted — carrying one of:

- **`"corroborated"`** — a later, independent observation found the new name
  still resolving, with no sign of a revert.
- **`"contested"`** — the new name stopped resolving **and** the old name came
  back, matched by `startedAt` rather than by name alone (§5.4) — the exact
  shape #97 measured.
- **`"unconfirmed"`** — this service cannot say either way: the new name
  stopped resolving without the old name reappearing to corroborate
  a revert (as consistent with an ordinary `DELETE` of the freshly-renamed
  session as with an unattributable revert), or the stream watching for it had
  a gap of its own (a `source.status` degradation, a `control.resync`)
  somewhere in the window. Not a claim the rename held, and not a claim it
  reverted — said plainly rather than by omission.

A client that only ever acts on the first `session.renamed` it sees for a
given rename gets exactly today's behaviour. One that wants to know whether a
rename actually held waits for the second.

`machine.quota` is the only event whose subject is not a session, and the only
one a scheduler should act on by **not** doing something. It fires once at the
transition, carries the reset time when the runtime printed one, and is
announced to a subscriber that connects while a block is already in force —
joining late must not mean learning nothing.

Its subject is a **credential**, not the machine (muster #490). A machine can run
sessions on several credentials at once, and one of them reaching its usage
limit says nothing about the others, so each credential that starts or stops
refusing work is an event of its own and names itself in `credential` — an
opaque string, comparable for equality and never a secret. A machine with two
blocked credentials whose first recovers produces `{"credential": <first>,
"blocked": false}` and is still blocked on the second; `blocked: false` retracts
only the credential it names. A subscriber that joins mid-outage is told once
per credential already blocked. `quotas` on each event lists every credential
that is blocked once that event's change is applied, whichever credential the
event is about, so an event is correct without the ones before it. The same
blocks are listed as `sources[].quotas` on every listing. They are the blocks of **every local runtime**: until
muster #905 an event named only those of the runtime it came from. On the codex runtime `credential` is the
account's `id` from the accounts list. A session started with
a blocked credential carries that block as `state.quota`; since #622 it reads
`quota_blocked` only when its OWN record shows the runtime refused it — the
account block and the session refusal are different facts, and 97 sessions on one
blocked account once all read `quota_blocked` while 2 had been refused. A session
started with another credential carries no block at all.

The alternative, measured: an account hit its weekly limit and 48 autopilot
sessions each discovered it separately, by being dispatched work and stalling.
Every discovery cost a session that had already been sent. There is no earlier
signal available — the runtime prints no warning before it refuses, so the
first refusal is the notice.

`machine.account` is the sibling of `machine.quota` for a different
account-level fact (#12): the local credential material of the machine's own
sign-in changed, so every session on that sign-in started before that moment is
bound to an identity that is no longer the one in force. A session on an account
folder signs in from the folder: its `SessionState.CredentialGeneration` is that
folder's own (muster #833), a sign-in there raises no `machine.account`, and this
event's `generation` says nothing about it. It fires once at the transition. Unlike
`machine.quota` it is **not** re-announced to a subscriber that joins after
the fact — every machine has some generation the moment a credential store
exists, so there is no "already in force and worth repeating" case the way a
block has; a joining subscriber instead reads `credentialGeneration` directly off
each session (`SessionState.CredentialGeneration`).

Which file is read decides what a change proves (muster #853). Where the
runtime keeps its sign-in in a file (Linux), the machine's own `generation`, and
`credentialGeneration` for a session on that sign-in, is the modification time
of the sign-in file in the default configuration folder: an ordinary write of the
runtime's state file does not move it, and with no sign-in file there the field
is absent. A machine signed in only by a token in its environment therefore
reports none. Whether the runtime also rewrites the sign-in file when it renews
its own tokens was not measured, so a move may be a renewal.

Everywhere else the value is the time of the state file, which the runtime also
writes in ordinary use: it moves with no new sign-in, so
`startedAt < credentialGeneration` does not show that there was one. Because the
value was not read from a sign-in file, a change there alone raises neither
`machine.account` nor `session.state` (muster #1017); the new value still
travels on every event that does fire. That is so on a platform where the
sign-in may be kept in the system's own store, and on any platform where the
service knows no default configuration folder (the record root is off, or is not
a folder named `projects`). A credential file the operator names
(`FLEET_CREDENTIAL_PATH`) is read as it is: naming the default configuration
folder's sign-in file makes it a sign-in file on every platform (muster #1018),
so a change there raises `machine.account` and `session.state`; naming that
folder's state file where the runtime keeps its sign-in in a file (Linux) reads
the sign-in file as usual; any other named file is not treated as a sign-in
file for announcements. An account folder follows the same rule by which file
its value came from: its state file alone is silent, its sign-in file is
material.

`generation` is an identity marker, not a health claim: it says which
credential this machine now has, never that any particular session's binding
to it still answers. This layer **reports the transition only** — a rebind is
a supervisor's operation, layered on top, not something this event triggers or
performs.

On `control.resync` the client refetches state and resubscribes. The service
never resumes silently from an arbitrary point (§7.3) — an announced gap is
recoverable, a silent one is not.

`control.resync` carries one of three reasons, and they are three different
statements about whose view is stale:

| `reason` | what happened |
|---|---|
| `epoch_changed` | you hold another instance's cursors |
| `cursor_expired` | your cursor is older than what is retained — which after a restart is every cursor below the one the service restarted at, because the window is not kept — or newer than anything this service has stamped, which it equally cannot supply |
| `feed_gap` | **the sequence is intact and this service stopped watching.** Its subscription to a driver dropped and was re-established, or the service itself was stopped and started again, so changes in between were never stamped at all |

**A restart is a gap, and is announced** (muster #454). The epoch and the cursor
continue across a restart of a service that keeps state (that is what lets a
subscriber that was caught up be resumed, not resynced), but while the service
is down nothing watches any driver. The first driver subscription after the start
takes a fresh baseline that absorbs whatever changed in between: a session that
closed or changed state during the downtime is in no event, then or later. A
service that restored its sequence therefore announces, on its **first
subscription to each machine** in that run, `source.status: ok` for the machine
and a `control.resync` with reason `feed_gap`, stamped in the continuing
sequence; a subscriber that resumes later replays them from the window. It is
made **once per machine per run**, not on every subscription: a driver that drops
and is re-established afterwards is the case above, and a stream the hub itself
stops and starts again is not a restart. A service that started a new sequence
announces nothing extra, because no cursor of the old one survives (`epoch_changed`)
and a subscriber with no cursor holds nothing stale. The cost is one refetch
per subscriber per restart, which is the price of the sequence never being
resumed silently from a point the service was not watching (§7.3).

**A runtime that joins mid-run is announced** (muster #465). A runtime this
machine's operator enabled can be unavailable when the service starts and
register on a later retry (§3.1). The driver subscription the service holds
while somebody watches is opened per registered runtime when it starts, so a
runtime that registers afterwards is subscribed **at that moment**: only that
runtime, under the same filter as the running subscription, without restarting
the others (a restart gives every runtime a fresh baseline that absorbs a
change without stamping it). The sessions the runtime already has are in no
event, so a watcher holds none of them from before; on the first successful
subscription the service says what it says after an outage: `source.status: ok`
for the machine and a `control.resync` with reason `feed_gap`, in the continuing
sequence. If that subscription cannot be opened at once, the machine is
announced `degraded` and the same pair arrives when it is, like any other
subscription that failed. A runtime that registers while nobody watches is
subscribed by the next start with every other, and announces nothing. After the
resync a re-list contains the runtime, and from then on its changes arrive as
events. Registering a runtime a second time does not subscribe it a second time.

`feed_gap` is not a politer `cursor_expired`. One says the caller fell behind;
the other is this service admitting the hole is its own, and telling a caller
its cursor is too old when the cursor is perfectly current sends it hunting a
slowness problem it does not have. The action is the same for all three —
refetch and resubscribe — which is why a client that already handles
`control.resync` needs no new code, only a better log line.

**`source.status` also reports the feed itself.** A driver subscription that
fails or ends is announced `degraded` and retried; when it comes back, `ok`
arrives with a `feed_gap` resync beside it. Both edges, on the transition only.
The first subscription after a restart that kept the sequence says `ok` and
`feed_gap` the same way, without a `degraded` before it, because the outage was
the service's own.
The alternative was measured and is the worst shape available: the pump gave up
after a single failure, and every subscriber then held a stream that was open,
healthy-looking, and permanently empty. A machine that is momentarily empty
reaches that state on an ordinary path — the first driver's control mode has no
unattached form, so with no sessions there is nothing to attach to — which
means a client subscribing to an idle machine was never told about the first
session it started. A subscriber told it is deaf can re-list; one told nothing
cannot tell deaf from quiet.

### 4.1 The same feed as ordinary request/response

```
GET /v1/sessions/watch?since=<cursor>&epoch=<epoch>&wait=<ms>
                      &scope=fleet|local&session=&cwdPrefix=&machine=

→ 200 { "cursor": 12931, "epoch": "...", "events": [ {...}, {...} ] }
```

A long poll over the same hub, the same sequence, and the same envelope: each
entry of `events` is exactly what an SSE frame's `data:` line carries. This is a
**transport, not a second event model** — nothing is expressible in one and not
the other, because the moment they diverge there are two answers to one
question. Use it when you want a request you can retry, log and reason about,
and when your client must survive its own restart without a stream-reconnect
state machine.

- Returns as soon as at least one selected event exists, or at `wait` with
  `events: []`. Default `wait` is 25s, capped at 60s, and a shorter
  `Fleet-Deadline-Ms` wins — §3.3's rule that a caller may shorten and never
  extend.
- **`cursor` in the response is what to send as the next `since`**: the last
  event in the batch, or — for an empty batch — exactly what you sent. It is
  deliberately NOT the service's current cursor, which advances for every
  subscriber while your filter selects for you; handing it back would advance
  you past events you never saw.
- `since` omitted means **from now**. Never "from the beginning": the oldest
  entry in the retained window is an arbitrary point, and resuming from an
  arbitrary point is §7.3's silent gap.
- `epoch` omitted alongside a `since` means "the instance I was already talking
  to", the same reading the stream gives a browser's `Last-Event-ID`. If that
  assertion is wrong you get `epoch_changed` rather than a bad resume.
- **A stale cursor is a `200`, with `control.resync` in the batch** — the same
  rule as a refused `input` (§3.3). The request was well formed; what the
  service has to say is domain information to act on, not a fault to retry.
  After a resync the response's `cursor` is the one you sent, unchanged: a
  resync is not a position to resume from, so re-list and take the next cursor
  from the listing's `feed`.
- Requires the `read` grant (§6) and grants nothing further.

**Building a mirror**, in full:

```
1. GET /v1/sessions/watch?wait=0            → cursor C, epoch E   (arms the feed)
2. GET /v1/sessions                         → items, and a feed position ≥ C
3. loop: GET /v1/sessions/watch?since=C&epoch=E
         apply events in order; C := response cursor
4. on control.resync (any reason)           → back to 2
```

Step 1 before step 2 is not decoration. The service watches only while somebody
is subscribed, and the first watch is what makes the sequence live; a listing
taken before it carries no `feed` at all, which is the service telling you the
ordering is wrong rather than handing you a cursor that would skip.

A client that would otherwise poll `GET /v1/sessions` to learn what changed
should build a mirror instead. A conditional list (§3.2) saves the body, not
the question: every unchanged poll is still a request, and every changed one is
a full listing. The watch is the one delta transport this API has, deliberately
the only one, which is why the list has no `since=`.

## 5. Authorization

- Every request carries `Authorization: Bearer <token>`.
- **There is no unauthenticated mode.** (The router's `404` and `405`, §2, serve
  no request: no handler runs and they say nothing about the machine.) A service
  that can start processes and
  read paths is a remote-execution surface whatever its intent, so there is no
  configuration in which authentication is off — not for loopback, not for
  development.
- Permissions are **per verb, per machine**. `list` and `state` may be granted
  broadly; `create` (which also gates `revive`, muster #427; a create with `env`, and a revive, need `send` too, muster #858; a paced relaunch, §3.5, needs `close`, `create` and `send` together; a usage-limit resume, §3.6, needs `send`), `input`, `interrupt`, `close`, `rename`, `discard`, `keys`,
  `label`, `remote-control`, `model`, `effort`, `push-list`, `debug`, `record`, `credentials` and `acting-person` are granted per peer and default to denied. That default is deliberate
  and applies to a fresh deployment as much as an established one — no grant is
  implied by anything else, including a runtime advertising the capability the
  grant gates (§3, `keys`; muster #68).
- **`keys` is the grant that can escalate a session (muster #188).** The
  key vocabulary includes `BTab`, which cycles the runtime's permission mode
  (§3, `keys`), so any principal holding `keys` can move any session it can reach
  into a looser mode. It was ruled to stay under `keys` rather than take a grant
  of its own; a reader deciding whom to grant `keys` is deciding that.
- **`human-relay` is not a verb; it is a statement about the caller** (muster
  #180, #184). A principal holding it is a human-facing relay: what it sends is a
  person's own message, so `route: auto` carries it through the session's live
  lane or else the terminal, unlabelled, arriving as the user's own turn, and
  it may send a leading `/` — including `/rc` and `/remote-control`, which with
  `gateRemoteControlInput` on (§3.3 `remote-control`, muster #272; on unless the
  machine sets it to `false`, muster #275) are otherwise delivered only to a
  `remote-control` holder.
  Nothing else confers this — no header, no `from`, no `relayOfHuman` — and it
  crosses a peer relay only as an assertion the owning machine honours from one
  of its configured peers (or from anyone, on a machine with no principal table:
  §3.3, `route`). It defaults to denied
  like every other grant, and it is not something to hand to an agent: it is the
  grant that lets a message skip the label.
- **`push-list` hands this machine a new machine list** (muster #352,
  `PUT /v1/machine-list`, §3.1.1). It is the one grant whose holder can replace
  this machine's peer table and the machine principals in it, bounded: the list
  must verify against the signer an operator pinned here, its `seq` must be
  strictly higher than the highest accepted, and it cannot change the pins, the
  mode or the path. Serving the list is `read`. Denied by default like every
  grant, not implied by the legacy all-verbs flags, and a machine with no
  principal table refuses every push (nobody can hold it). A signed list cannot
  give it either: a list that names it is refused whole, because who may hand a
  machine its next list is a local decision, like the pinned signer.
- **`debug` reads this service's own process** (muster #450,
  `GET /v1/debug/pprof/…`, §3.1.2). It shows how the process is built and what it
  is busy with, and a timed profile occupies the profiler for up to two minutes
  per request; it changes nothing and returns no session content. Its own grant,
  not a rider on `read`: a supervisor that may watch sessions has not thereby been
  trusted to look inside the service that serves them. Denied by default like
  every grant, not implied by the legacy all-verbs flags (a machine with no
  principal table refuses every request), and a signed machine list cannot give
  it: a list that names it is refused whole, because whether this machine can be
  profiled, and by whom, is a local decision. A grant alone is not enough: the
  machine's operator must also switch the endpoint on, and it is off by default.
- **`credentials` changes which credentials this machine's runtime runs on** (muster #498,
  `…/runtimes/{runtime}/credentials/…`, §3.1.3). A holder can link an API key (which
  travels in a request body, so reach the service only over a channel you trust: loopback
  or a TLS-terminating front, as for every bearer token), start or read a subscription
  sign-in attempt, and remove either — remove an account from the machine
  (`DELETE …/runtimes/{runtime}/accounts/{id}`, muster #796), and name the default account
  (`PUT …/runtimes/{runtime}/accounts/default`, muster #792) — and so decides which provider
  account this machine's sessions bill. It changes no session and never returns a credential. Its own
  grant, not a rider on `create` or `keys`: who may change this machine's engine
  credentials is a local decision, the same shape as `push-list` and `debug`. Denied by
  default like every grant, not implied by anything — not `read`, `send` or `relay`, not
  the legacy all-verbs flags (a machine with no principal table refuses every request,
  nobody can hold it), and not the set `muster service install` enrols the local service
  principal with — and a signed machine list cannot give it: a list that names it is
  refused whole. It is not relayed to a peer. Linking a credential makes a provider
  usable; it never allows it (the provider policy still decides). Seeing which credentials
  exist stays `read`.
- **`record` reads a session's whole record** (muster #441,
  `GET …/{id}/record`, §3.2). It is the widest read this API has: a record carries
  whatever the session did and was told — file bodies and command output once tool
  results are carried, credentials an agent printed, the messages people and other
  sessions sent in. Its own grant, ruled by the owner (2026-11-11), and not a rider
  on `send`: `turns` stays on `send` (muster #258) and reads the agent's own prose
  only, so holding `send` does not reveal a record. Denied by default like every
  grant, and nothing implies it: not `read`, `send` or `relay`, not the legacy
  all-verbs flags, and not the set `muster service install` enrols the local
  service principal with — nobody holds it until an operator writes it down. A
  signed machine list cannot give it: a list that names it is refused whole
  (muster #455), because which machine may read this machine's session content is
  a local decision, like `push-list`, `debug` and `credentials`. One machine of a
  fleet is still allowed to read another's records when the operator adds `record`
  to that peer's principal on the machine that owns the sessions; when the list also
  names that machine, `prefer` and `only` replace its hand-written principal but the
  operator's local grants — `record` included — are carried across when the key is
  the same (muster #502). For a peer target it does not also require
  `relay` (muster #81); the machine that owns the
  session applies its own table to the relaying machine, so a relayed read needs
  `record` on the entry machine for the caller, and on the owner for the principal
  the entry machine authenticates as there. A grant is not the only lock: the
  machine's operator may
  refuse the route wholesale (`refuseRecordReads`, §3.2), which on a machine with no
  principal table — where a valid token is the credential — is the only one.
- **`acting-person` is attribution, not a verb** (muster #349). A mutating
  request may carry `Fleet-Acting-Person` (an opaque id) and
  `Fleet-Acting-Issuer` (the id of whatever minted it), both required together,
  at most 128 bytes each, valid UTF-8, no control characters. The claim is
  honoured only when the authenticated principal holds `acting-person`; across a
  relay, only when the relaying machine is a configured peer of the receiver
  **and** holds `acting-person` there (the entering machine having already
  judged its own caller). Otherwise it is **dropped and the drop is recorded**,
  never trusted silently and never refused: the call proceeds as if no person
  had been named. A machine with no principal table drops every claim. A
  honoured claim is recorded as `person` (`<id>@<issuer>`) in the input audit
  and leads the audit actor, `<person> · <principal> via <peer>`; a dropped one
  as `personDropped`. The field is **never an input to authorization** — the
  authenticated principal's verb grants decide what is allowed, whoever is
  named. Denied by default like every grant, and not implied by the legacy
  all-verbs flags.
  The one thing a person can change is delivery, and only where the operator
  opts in: a person listed in the principal's `humanRelayFor` (muster #524)
  makes an `input` arrive as the user's own turn (§3.3, `route`). That is
  configuration matched against a honoured claim, never something a request
  carries.
- **A principal authenticates by token or by signature** (muster #350). One
  configured with a public key (`ed25519:<base64url>`) and no token sends
  `Authorization: Muster-Sig v1 machine=<id>, ts=<unix>, nonce=<n>, sig=<s>` and
  `Fleet-Content-Digest: sha256=<hex>`. The signed text is
  `muster-sig-v1`, then one per line: method, request URI (path and query),
  lowercase hex sha256 of the body, the **receiving** machine's id, the sender's
  id, ts, nonce, and the values (empty when absent) of `Fleet-On-Behalf-Of`,
  `Fleet-Human-Relay`, `Fleet-Remote-Control`, `Fleet-Acting-Person`,
  `Fleet-Acting-Issuer`, and then, **only when the request carries one**, the value
  of `Fleet-Human-Proof` (#565, #743) as a further line. An absent proof adds no line, so
  a request without one is signed exactly as before the header existed. A verifier MUST refuse, with `401 unauthorized` and
  without performing the request: a ts more than 60 s from its own clock in
  either direction; a nonce already used by that sender within the window (a
  verifier that cannot remember another nonce MUST fail closed, not forget); a
  body that does not hash to the digest; a signature that does not verify against
  the sender's current key or a retired key within its grace period. An unknown
  sender and a bad signature are indistinguishable to the caller. A verified
  sender is the principal named by `machine`, with that principal's grants; a
  request is judged exactly as one authenticated by token. It does not encrypt
  and does not authenticate responses.
- **Who is opening a session crosses a relay** (muster #612). A relayed create
  carries the acting person as above, plus two headers that sign themselves
  (next bullet), each `v=<base64url of a JSON object>`:
  `Fleet-Acting-Session` (`{"machine", "id", "startedAt"?}`) and `Fleet-Sender`
  (`{"kind", "name"?, "machine"}`, what the entering machine verified its caller
  to be). A relayed send or reply carries `Fleet-Sender` too (muster #738), where `kind` may also be
  `session`, with `"session"` naming the sending session's id on the entering machine. A caller sends `Fleet-Acting-Session` to say which session it acts
  from; it is honoured from a principal holding `acting-person`, with a machine
  of at most 128 bytes and an id of at most 512, both without control
  characters, and across a relay only under the acting-person rule. Otherwise it
  is dropped and the drop is logged. `Fleet-Sender` is read only on a relayed
  call, from a principal named after a configured peer, when its `machine` is
  that peer and its `kind` is `service` or `channel` — or, on a send or a reply,
  `session` with an id of at most 512 bytes; from anyone else it is
  ignored. A sender leaves out a `name` over 128 bytes and omits the header
  rather than refuse a send over it. A call is relayed when it carries `Fleet-On-Behalf-Of` **or** its
  principal is named after a configured peer. A peer built before these headers
  ignores them and accepts the create.
- **A session proves it is the caller** (muster #914). A create MAY carry
  `Fleet-Session-Proof: <session credential>` beside its bearer. It MUST NOT
  widen what the bearer may do. A service that minted that credential for a live
  session records it as `parent` (and as `openedBy` of kind `session` where no
  person was honoured). It MUST drop, and log without the value, a proof that is
  unknown, ended, malformed, repeated or on a relayed call, and MUST record no
  `parent` when the proof and an honoured `Fleet-Acting-Session` name different
  sessions. The request is served either way. The credential MUST NOT be sent to
  a peer: the entering machine forwards the verified session as
  `Fleet-Acting-Session`, which the peer judges as above.
- **What a relayed create says about its prompt** (muster #751). Beside
  `Fleet-Human-Relay`, sent under the same rules as for a send, the entering
  machine sends `Fleet-Delivery-Id`, a header that signs itself: the id of its own
  input-audit record, at most 128 bytes without control characters. It is read
  only from a principal named after a configured peer, and the owner only keeps
  it to hand back to that peer. The owner answers a relayed create with
  `Fleet-Create-Delivery`: `own` (this call was handed to the runtime),
  `replayed` (the key had been honoured; nothing was delivered), or, on an error,
  `nothing` (the runtime was asked for nothing). With `replayed` it may add
  `Fleet-Create-Delivered-By`, the asking peer's own record id of the call whose
  prompt the session was handed, never another peer's. They are response headers
  and not body fields because they are facts about the call. A peer built before
  them ignores the request headers it does not know and sends none back.
- **A header that signs itself** (muster #638: `Fleet-Reply-Request`,
  `Fleet-Delivery-Id`, and the two on a create above; a relayed send or reply a
  session made carries `Fleet-Delivery-Id` too, muster #739, §3.2) is **not**
  in that signed text, so that a peer built before it still verifies the request
  and serves it. Its value reads `v=<base64url>; sig=<base64url>`,
  the signature being over `muster-ext-v1`, then one per line: the header's name,
  the encoded value, the receiving machine's id, the sender's id, and the
  request's ts and nonce. A receiver MUST drop — not refuse the request over — a
  header whose signature is missing or does not verify with the key that
  verified the request, or that is repeated or malformed. A hop that removes it
  is not detected; the cost is a message delivered without a number, or a session
  that reads no opener or parent. From a
  token peer the header is unsigned and trusted as far as the relay is.
- **A route that must judge the caller before it reads the body** (muster #352,
  `PUT /v1/machine-list` only) verifies a signed request from its headers: the
  signature is over the digest the sender **claims** in `Fleet-Content-Digest`,
  which sits inside the signed text, so the claim is authenticated. The verifier
  then reads the body, bounded, and MUST refuse with `401 unauthorized` a body
  that does not hash to the claimed digest before acting on any byte of it. The
  refusal the previous bullet requires still holds; on this route it happens
  after the grant check rather than before. The claim MUST be `sha256=` and
  exactly 64 lowercase hex characters.
- **Key rotation.** `POST /v1/peer-key {"publicKey": "ed25519:…"}`, signed with
  the sender's **current** key, replaces the key the sender is verified with. The
  replaced key is accepted for at most ten minutes and MUST NOT be able to rotate
  to a different key, so that a retired key is never a way to take a principal
  over. A bearer token MUST NOT be accepted for it. A service with no state
  directory MUST refuse it (`unsupported`): a rotation it would forget at restart
  locks the peer out.   A machine MAY have peers of both kinds at once.
- **A session can hold a credential of its own** (muster #637, ADR 637). On a
  machine with `sessionCredentials` on, a create mints each session a token,
  handed to the session's environment only as `MUSTER_SESSION_TOKEN_FILE`, whose
  value is an owner-only **file path** — the token itself is in no environment,
  argv or staged file. A request presenting it authenticates as
  `session:<machine>/<id>` and may reach exactly `GET /v1/sessions`,
  `POST /v1/machines/{machine}/sessions/{id}/input`, `GET /v1/whoami`,
  `GET /v1/openapi.json`, `POST /v1/mcp`,
  `GET /v1/machines/{machine}/sessions/{id}/holds` (its own sends only, never
  their text: muster #749, §3.3), and
  `POST /v1/machines/{machine}/requests/{request}/input` for
  a request it received (muster #638, §3.4), and
  `GET /v1/machines/{machine}/requests/{request}/final-message` for one it sent
  (muster #718, §3.4), and
  `GET /v1/machines/{machine}/sessions/{id}/speaker` for its own id only
  (muster #605, §3.2); every other route answers
  `401 unauthorized`, `reason: "session-credential"`. The
  credential holds no token for a peer: a send across a relay travels under the
  relaying machine's own identity, with the session asserted in
  `Fleet-On-Behalf-Of`, and no session token reaches the peer. On a machine with
  no principal table the existing flags bound it as they bound the shared token:
  `read` always, `send` only with `FLEET_ALLOW_MUTATIONS`, `relay` only with
  `FLEET_ALLOW_RELAY`. `MUSTER_SESSION_TOKEN_FILE` is reserved whether or not
  the feature is on: no create, revive or `sessionEnv` entry may name it.
- Each caller presents its own credential and holds per-verb grants (§6).
- **`GET /v1/whoami` is the one read exempt from needing the `read` grant
  itself** (§3.1, session-abstraction.md §7.7, muster #106). It reports
  only the presented credential's own grants, never another principal's, so
  the risk `read` gates elsewhere — reading someone else's data — does not
  apply; and gating it on `read` would make it unusable by the principal who
  needs it most, the one holding none.
- When proxying (§13), the relaying service authenticates as **itself** with the
  credential it holds on that peer, and asserts the original principal in
  `Fleet-On-Behalf-Of`. A caller's own credential is not meaningful on another
  machine once credentials are per peer, so authority travels as identity plus
  assertion; the peer trusts the assertion as far as it trusts the relay, and a
  relay never obtains more than it was granted. **The peer authorizes the relaying
  service, by the grants it gives that service**; it records the asserted
  principal and does not look it up in its grants. For a mutation the entry
  machine checks the caller's `relay` grant and no other, so `relay` is as strong
  as the most any peer grants the relaying machine (ADR 860).
- **A principal can be pinned to this machine (`"scope": "local"`, muster
  #395).** It is a field on the principal, not a grant: a grant adds a
  permission and defaults to denied, so one that removed reach would read
  backwards and would need every existing principal migrated; a field that only
  narrows leaves every principal already configured as it was. `"fleet"` or no
  `scope` is that unrestricted behaviour. For a pinned principal, whatever
  grants it holds:
  - a fleet-scoped read is **answered as `scope=local`** (§3.2) — clamped, not
    refused, because the default is what a client that never set `scope` sends;
  - a request naming a machine other than this one — a `{machine}` path segment
    or `GET /v1/whoami?machine=` — is refused for reads and mutations alike:
    `401 unauthorized`, `reason: "local-only"`. The answer is the same for a
    peer and for a machine id that exists nowhere. `GET`/`PUT /v1/machine-list`,
    which is the fleet's roster, is refused too;
  - `GET /v1/machines` lists the `self` item only and `GET /v1/runtimes` this
    machine's runtimes only; no peer is dialled for it;
  - `GET /v1/whoami` reports `scope: "local"`.
  A reload that pins a principal closes the fleet-scoped streams it had open
  (§4.1) so the client reconnects into the local view; a stream that already
  read locally is left alone. The pin applies to the principal as a caller of
  THIS service and says nothing of what this service does for others.
- **A read that reaches beyond this machine — `scope=fleet`, or a path naming a
  specific peer — needs only the `read` grant, never `relay`.** This is a
  deliberate asymmetry with the proxying rule above, not an oversight: a
  relayed mutation changes state on a machine the caller is not talking to,
  while a relayed read does not, so requiring one grant for both would treat
  reaching and changing as the same act. The symmetric rule was considered and
  not taken — at least one principal this fleet is observed through holds
  `read` without `relay` today, and folding `relay` into the read check would
  have refused that call silently the moment it landed, with no error a caller
  could act on. A third, narrower grant for cross-machine reach alone would be
  the most precise separation and was not rejected on its merits; it costs a
  new grant in the model plus a migration for every existing principal, which
  is not worth buying against a distinction nothing has yet been harmed by
  (muster #81).
- Every remote-originated mutation is logged: actor, verb, target, outcome. Every
  `input` is additionally recorded durably, with a hash of its text, and can be
  read back by a `read` principal (§3.2, *Input audit*; muster #330).
- **A logged mutation says how long it took** (muster #450). The line ends with
  `took=<ms>`: whole milliseconds from the moment the verb was admitted to the
  moment its handler returned. Where a step inside it was measured, one
  `phase.<name>=<ms>` follows per step, in the order they finished; a verb that
  measured none prints none, never a zero. A `create` names `resolve` (choosing
  the driver), `create` (the driver's whole create — for a relayed one, the round
  trip to the peer), `state` (the first state read) and, where the driver reports
  it, `terminal` (starting the session in the terminal multiplexer, which is
  **inside** `create`, so the two overlap and are not meant to be added). A create
  on the `opencode` runtime also names the steps of its own start, each
  **inside** `create` and noted whether or not it succeeded, so a slow one can be
  attributed: `oc.measure` (measuring whether the runtime starts under the
  requested sandbox, only for a create that asks for one), `oc.credential`
  (choosing, and where needed renewing, the sign-in), `oc.dirs` (the session's
  own directories), `oc.sandbox` (planning the sandbox and its launcher, only when
  one was asked for), `oc.config` (writing the session's configuration, sign-in
  and log), `oc.start` (a free port, the launcher, the exec), `oc.ready` (the wait
  for the runtime to answer) and `oc.catalog` (reading its model catalog,
  including the wait for a model that is not listed yet). `oc.start` and
  `oc.ready` come once per start attempt, so a start that took three attempts
  prints three of each, and an `input` that restarts a parked session carries them
  too. The fields
  are appended after `status=`, so a reader that stops there still reads the line;
  a refusal that ran nothing (`outcome=DENIED`) carries neither.
- **One request is one line of a bounded length** (muster #759). A value the request
  supplied — the machine and session id of `target=`, the actor, the relayed
  name — is never written as it arrived. `target=<machine>/<id>` stands bare when
  every character is printable and none is a space, a quote or a backslash, and is
  otherwise quoted as a whole, `target="<machine>/<id>"`, with a line break or an
  escape character written escaped. A session id longer than 512 bytes (the longest
  a send accepts), a machine name longer than 256, or an actor longer than 512 is
  cut, and a cut value holds `...`: at the end, except the actor's, which keeps both
  ends so the peer that vouched for the caller stays on the line. The caps count the
  value's own bytes; escaping can print up to four times as many. The exception is
  a `verb=credentials` line's runtime and provider names: they are cut to 40 bytes,
  and every character outside letters, digits, `-`, `_` and `.` is dropped, with no
  mark. The terminal
  driver's `send` line and the peer-call failure line write a session id and a
  relayed name the same way.
- **A request answered with an error says why** (muster #416). The line ends with
  ` kind=<kind> reason="<message>"`: the error kind, and the message the caller was
  shown, quoted and cut at 200 bytes (a cut one ends `...`). They come after
  `took=` and any `phase.*`, so a reader of those is unaffected; an error with no
  message prints no `reason`; a request that was not answered with an error
  carries no `kind=`, and a `reason=` only as the next item says. A `DENIED` line carries them too, naming the principal and the
  grant it lacks. The `turns`, `composer` and `record` read lines end the same way
  (a `record-off` refusal keeps its bare `reason=record-off`). Two lines keep what
  they had: a `DENIED` for a principal pinned to this machine says `reason=local-only`,
  and a `verb=credentials` line already carries a `kind=` of its own, the
  credential's. A client refused hundreds of times a day no longer has to rebuild
  its request to learn why.
- **So does a `200` that accepted nothing** (muster #416, #551). The `input`,
  `respond`, `keys`, `model` and `effort` routes answer such a request with a
  receipt, not an error. Its line carries the receipt's outcome (`refused`,
  `unknown`, `stalled`, `ended`, …) as `outcome=` rather than `performed`, and ends
  with ` reason="<receipt reason>"`, quoted and cut the same way, with no `kind=`.
  A receipt that was accepted (`submitted`, `queued`, `delivered`, `deferred`)
  adds neither. One exception: a `respond` that was not refused can name the option
  it pressed in the prompt's own words, so its line carries the outcome and no
  `reason`; a `respond` refusal that lists the options a request offers is printed
  as the caller got it, within the cut.

## 6. What this API deliberately lacks

No endpoint exposes version control, worktrees, issues, claims, or work
planning (§1 non-goals). If such an endpoint ever looks necessary, the
supervisor is asking the wrong service, or this service has begun to grow into
a second supervisor.

No endpoint returns a session's screen text, a raw transcript, or content a
session produced, **except two owner-ruled routes, each on its own grant**:
`GET …/{id}/turns` (§3.2, muster #258) returns what the session's own agent
wrote — its assistant turns — and nothing else: no tool output, no inbound
message, no system text; and `GET …/{id}/record` (§3.2, muster #441) returns a
session's record under the `record` grant, in the kinds the runtime's reader
admits (today, text in both directions). None stores a result on a session's
behalf (session-abstraction.md §5.8, muster #82, as narrowed by
`docs/adr/258-assistant-turns-read.md` and
`docs/adr/441-a-sessions-full-record-is-read-under-its-own-grant.md`). The data
class is still one this service declines to carry in general, not a domain it
doesn't understand; the exceptions are bounded by provenance and by grant, not by
sensitivity. A dispatched agent's
answer may still be delivered by the agent, to a reply address the caller
supplied at dispatch, over `input`; the two are complementary — one pushes, one
pulls.
