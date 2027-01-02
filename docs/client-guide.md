# Client guide — using muster from your own program

For someone **writing a client**: a supervisor, a dashboard, a CLI, a script.

If you want to know *why* the API is shaped this way, read
[`spec/session-abstraction.md`](spec/session-abstraction.md). This document
only tells you what to call and what you must handle. Where the two disagree,
the spec wins and this file is the bug.

Every response below is copied from a running service, with names and paths
replaced.

---

## 1. The mental model, in one picture

```
your program ──HTTP──▶ muster on YOUR machine ──HTTP──▶ muster on another machine
                                                    ──HTTP──▶ ... and another
```

**You talk to one service: the one on your own machine.** You never address a
peer directly. Ask for `scope=fleet` and your local service fans out, applies
deadlines, carries your identity, and reports which machines answered.

This is the single most important thing to get right, because the wrong version
looks like it works:

> **Do not keep a list of machines and call each one.** You would be
> reimplementing federation, deadlines, partial-failure reporting and
> authorization — badly, and in a place where adding a machine means changing
> your code instead of one config file.

There is no client library and none is needed. Every call is JSON over HTTP,
and the event stream is Server-Sent Events. In Node, that is `fetch` with no
dependencies.

## 2. Connecting

| what | value |
|---|---|
| Address | operational config, not a constant — read it from your own config |
| Auth | `Authorization: Bearer <token>`, required on **every** request |
| Content type | `application/json` |

There is no unauthenticated mode. Not on loopback, not in development.
`muster guide api` prints the first call and how to read a receipt, offline.

**Get your own principal.** Do not reuse a token that happens to be on the
machine — the one lying around is rarely the one with the right grants, and
borrowing it is how a read-only client quietly acquires the ability to destroy
sessions. Ask the operator to run:

```sh
muster principal add my-supervisor --grants=read
# → token written to …/my-supervisor.token (0600)
```

It mints the credential, validates the grants before writing, and leaves the
running service untouched until it is reloaded. `muster principal list`
shows who holds what, without printing anyone's token.

When a later release adds a verb with its own grant, the operator adds it to
the existing principal instead of editing the file:

```sh
muster principal grant my-supervisor remote-control
muster principal revoke my-supervisor remote-control
```

Both validate the grant name against the build, keep a dated backup of the
config beside it, and print the resulting set as `{principal, grants}` (the
keys `GET /v1/whoami` uses). The running service keeps its old table until it
is restarted, so check `whoami` afterwards. `human-relay` is refused unless
`--allow-human-relay` is passed.

Grants are per verb, so you can be given exactly what you need:

| grant | lets you |
|---|---|
| `read` | list, read a session, subscribe to events |
| `create` | start sessions on this machine |
| `send` | deliver input, and answer prompts |
| `interrupt` | interrupt a running turn |
| `close` | destroy sessions |
| `record` | read a session's **whole record** (`GET …/record`, see [`api.md`](api.md)): what was said and done in it: both sides' text, reasoning, tool calls with their results (a call you hold is **replaced** by a later message with the same `tool.id`), sub-task entries (`parent`), summaries, and images, which arrive as a `media` reference read through `GET …/record/media/{ref}` under the same grant. Not implied by `read`, `send` or anything else, and nobody holds it by default. ⚠️ Grant it as the widest read there is |
| `relay` | have any of the above forwarded to a **peer** |

`relay` is separate on purpose: "may mutate sessions here" and "may ask another
machine to mutate its own" are different questions, and a hardened host can
still be a full-featured client.

Every response carries `Fleet-Clock` (RFC3339, the answering machine's clock).
Use it to compute skew rather than assuming clocks agree.

## 3. Finding out what is there

Three endpoints answer "what am I talking to", and a client that skips them
ends up hardcoding answers that differ per machine.

```
GET /v1/health     → epoch, cursor, startedAt, build, drivers
GET /v1/machines   → which machines this service can see, and which one is you
GET /v1/runtimes   → what each machine's driver can actually DO
```

`/v1/health`'s `drivers` is an array of the same `{machine, runtime,
capabilities}` rows `/v1/runtimes` returns, for this machine only. If you want
capabilities, ask `/v1/runtimes` — it covers peers too.

`/v1/machines` tells you who is out there, and **which one you are**:

```json
{ "items": [ { "machine": "aurora",   "self": true,  "status": "ok", "observedAt": "…" },
             { "machine": "borealis", "self": false, "status": "ok", "observedAt": "…" } ],
  "sources": [ … ], "complete": true }
```

**`self` is the field you need before you attach anything.** A session on the
`self` machine is reachable from the terminal you are already in; a session on
any other machine needs whatever remoting you use. Without checking it, a
client either SSHes to its own host for every local session, or tries to run a
remote machine's attach command locally. Both look like they work until they
do not.

**`/v1/health` is your liveness check** — it is the question "is the session
layer up", which is not the same question as "are there sessions". It also
carries `build`, a version-control stamp of the running code:

```json
"build": { "known": true, "revision": "0f0d390…", "modified": false, "go": "go1.26.5",
           "version": "v0.1.0-2-g0f0d390" }
```

In `/v1/machines`, `build.observedAt` is when that build was learned. A peer's
entry is built from an earlier probe, so to check a rollout compare `build` and
read `build.observedAt`, not the entry's `observedAt`, which dates only its
`status`. A restarted peer is read again within seconds while you poll; until
then you see the old build with its old time.

Show it somewhere. Two machines running different builds is a normal condition
during a rollout and an invisible one otherwise — it has already cost one
debugging session where the symptom made no sense against the source. When
comparing builds, treat `known: false` or `modified: true` as **unverifiable**,
never as equal.

**Need a minimum service version? Compare `build.version`, not `revision`.** It
is `git describe --tags` at the built commit: the tag is the release, and a
`-N-g<sha>` suffix means N commits after it. `null` (unstamped) or a missing
field (an older service) means **you cannot tell** — say that, rather than
reporting the service as too old. Full comparison rule: `docs/api.md`,
`GET /v1/health`.

**`/v1/runtimes` you MUST consult before relying on a capability**, and degrade
rather than assume when one is missing:

```json
"capabilities": { "observesState": true, "deliversRawKeys": true,
                  "confirmsDelivery": true, "supportsResume": true,
                  "supportsPin": { "model": true, "effort": true, "agent": true },
                  "validatesModel": false,
                  "source": "observed", "deadlineMs": 30000 },
"models": { "source": "declared",
            "ids": ["default", "best", "fable", "sonnet", "opus", "haiku",
                    "sonnet[1m]", "opus[1m]", "opusplan"],
            "labels": { "default": "Default", "best": "Best available", "fable": "Fable",
                        "sonnet": "Sonnet", "opus": "Opus", "haiku": "Haiku",
                        "sonnet[1m]": "Sonnet (1M context)",
                        "opus[1m]": "Opus (1M context)", "opusplan": "Opus Plan" },
            "makers": { "default": "anthropic", "best": "anthropic", "fable": "anthropic",
                        "sonnet": "anthropic", "opus": "anthropic", "haiku": "anthropic",
                        "sonnet[1m]": "anthropic", "opus[1m]": "anthropic",
                        "opusplan": "anthropic" },
            "default": null }
```

`models` is the list to offer in a picker. An id with an entry in `labels` is
shown by that name; an id without one is shown as the id (on Claude Code an
operator's declared ids carry a name only where they are one of the aliases,
because only the CLI knows what it calls the others). `makers` says who made each
model, to group a long list by; put an id with no entry in a group of its own.
The label is display only — the id, never the label, is what a create names. When `source` is
not `runtime` the list is advice: keep accepting a typed value outside it.

Read `source` too. `assumed` means **nobody has confirmed these** — they are a
conservative floor for a peer that has not answered yet, not that peer's real
answer. Treating `assumed` as fact is how a briefly unreachable machine becomes
a permanently incapable one in your UI.

**A client that keeps its own agent definitions reads one more: `supportsAgentSpec`** (#509). On a
declared `true` send the definition with the create (`agentSpec`, docs/api.md) and write no agent file
on the host; on a declared `false`, or on a `501` with `reason: "agent-spec-unsupported"`, fall back to
naming an agent the runtime already has with `agent`. **Never do that for a definition that names a
plugin**: the agent would run without it. A refusal of such a definition carries no
`agent-spec-unsupported` reason; show it to the person. Absent is *not declared*: do not conclude the
runtime cannot, and do not send a definition to a peer you have not read it from.

**Before sending a definition's `mcpServers`, `commands` or `plugins` (#631), read `agentSpecParts`**
and send only a part declared `true`. A build that predates the parts ignores those fields on a create
and starts the session without them, so here absent means *do not send it*. A plugin is usually a
guard: where it cannot be sent or a create naming it is refused, tell the person rather than start the
session without it. On the 1.x line the first start of a session with a plugin also fetches the
runtime's support package, so it takes longer than the rest; on the 2.x line the runtime supplies it,
and the start instead holds until the runtime lists every named plugin `active`.

**Before moving an agent to a machine or runtime, ask whether the tool servers its definition names are there:**
`POST /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check` (#1040) with the definition's
`agentSpec` (and optionally `permissionMode`, `posture`, `sandbox`). It needs `read`, starts nothing, and answers
one row per named server: `available` (would a create accept it here) and `reachable` (can it be reached now).
Each is `yes`, `no` or `not-known` — **show four separate displays, never two**:

| Your display | When | What to show |
|---|---|---|
| **Ready** | `available: yes` and `reachable: yes` | the server is ready; `evidence` says what the yes rests on: `program-found` (a local program exists; it was not started) or `answered` |
| **Not reachable** | `available: yes` and `reachable: no` | the server is configured and a create would accept it, but it cannot be reached now; show the obstacle (`cannot-connect`, `server-unavailable`, `program-missing`, `program-not-executable`, `credential-missing`, `network-closed`) |
| **Will be missing** | `available: no` | which named servers a create would refuse here, with the reason (`not-configured`, `outside-selector`, `runtime-takes-none`) |
| **Not known** | `available: not-known`, or `available: yes` and `reachable: not-known` | say it is **not known** — neither ready nor failing; never render it as a red cross or as `false` |

Keep the `not-known` reasons visible: `runtime-cannot-tell`, `runtime-unavailable`, `create-refused`, the `machine-*` reasons
(`machine-unreachable`, `machine-predates-check`, `machine-refused`, `machine-answer-unusable`), and the
reachability reasons (`timed-out`, `unclear-answer`, `check-not-made`, `credential-depends-on-folder`,
`not-available` — the last only restates that availability is `no`). A reachability `no` means a specific
obstacle (`cannot-connect`, `server-unavailable`, `program-missing`, `program-not-executable`,
`credential-missing`, `network-closed`), not a timeout. The create stays the authority: the check covers the
named servers only and cannot promise a create will succeed (a required sandbox policy and `knowledge.home`, a
built-in or operator agent name, a missing plugin, Codex's short credential or out-of-folder program, or reasons
unrelated to tool servers). **On Codex `reachable` is always `not-known`** — availability only. A Codex check
also needs a `sandbox`: without one the create refuses the session and every row reads `create-refused`; an
empty object is enough, unless the request's `access` or `posture`, or the machine's own policy, already
brings a sandbox. An answer with no top-level `checkedAt` came from a machine that did not answer, so nothing
on it was checked. Full reason table and limits: `docs/api.md`.

**A viewer that lets a person type into a session reads four more**, and they
behave differently from the booleans above: each is **absent when the runtime did
not declare it**, and absent is *not* `false`. `readsTurns` (does `…/turns`
work), `reportsConversation` (will `conversation` ever be set), `respond`
(`{kinds, unclassified}`: which prompts `…/respond` answers) and
`permissionModeChange` (`{live, via}`: can a running session's mode change, and
through which verb). Offer a control only on a declared yes; hide it on a declared
no; on absent, offer nothing and do not conclude the runtime cannot. This is
what lets you add a runtime without keeping a table of runtime names. Detail:
`docs/api.md`, `GET /v1/runtimes`.

**A fourth endpoint answers a question about yourself, not the fleet:**

```
GET /v1/whoami[?machine=<id>]
→ 200 { "principal": "...", "machine": "...", "grants": [...], "source": "observed" }
```

Call it before a mutating request rather than after its refusal — every
precondition a route enforces is otherwise discoverable only by trying and
reading whichever refusal comes back first. Omit `machine` (or name your own)
for a direct answer: `source: "observed"`, `grants` exactly what your
credential holds here, including an empty list if it holds nothing — that is
a real answer, not a fault. Name a peer and you get `source: "assumed"`,
`grants: []`, always — this route does not ask the peer, so it never guesses.
See "Getting an answer back from a dispatched session" below for why that
matters: a relayed operation needs a grant on each of two machines, and this
route can only ever confirm one of them for you.

## 4. Reading the fleet

```
GET /v1/sessions?scope=fleet
```

Optional filters: `machine`, `status`, `agent`, `cwdPrefix`. `machine` reads
only the machine you name (a peer you did not name is not asked). Add
`detail=summary` for the lean list — no `evidence` prose, no `attach` argv —
or `detail=list` to also leave out `state.usage.lastTurn`; a service that
predates `list` answers `400`, so fall back to `summary`.

```json
{
  "items": [
    {
      "machine": "aurora",
      "id": "alpha💬",
      "name": "alpha💬",
      "runtime": "claude-code-tmux",
      "cwd": "/work/alpha",
      "startedAt": "2026-08-01T23:14:01+07:00",
      "attach": {
        "kind": "multiplexer",
        "target": "alpha💬",
        "command": ["/opt/homebrew/bin/tmux", "-L", "muster-1a2b3c4d", "attach-session", "-t", "alpha💬"],
        "readOnly": ["/opt/homebrew/bin/tmux", "-L", "muster-1a2b3c4d", "attach-session", "-r", "-t", "alpha💬"],
        "shared": true
      },
      "conversation": {
        "known": true,
        "id": "0f5c2e18-…",
        "source": "derived",
        "evidence": "the only record in this session's working directory carrying the name this service gave the session"
      },
      "state": {
        "status": "idle",
        "confidence": "inferred",
        "evidence": "spinner line in finished form; composer empty",
        "since": "2026-08-05T10:12:28+07:00"
      }
    }
  ],
  "sources": [
    { "machine": "aurora",   "status": "ok", "count": 25, "observedAt": "…" },
    { "machine": "borealis", "status": "ok", "count": 68, "observedAt": "…" }
  ],
  "complete": true
}
```

**`conversation` has three states and you must not merge two of them.** The
field **absent** means nobody looked — the driver has no record store, or the
lookup is switched off. `"known": false` means somebody looked and could not
tell, and its `evidence` says why (several records could be this conversation;
every candidate predates the session; nothing has been recorded here yet).
`"known": true` names the record the runtime itself keeps, and `source` tells
you whether the identifier was *matched* (`derived`) or observed at creation
(`captured`). Corroborating against a matched value while believing it was read
is the one mistake this field was added to make impossible — so branch on
`source`, and treat an absent field as "I don't know", never as "there is none".

`evidence` is for people, but it does tell you which rule answered. A session that
*continued* a conversation begun before it (a resumed session), or that has no name to
match, is identified from the runtime's own record of the running process — the
evidence begins `per-process record, start time corroborated` — because the name-based
match cannot answer for either. Where that record is unavailable (inside a sandbox, for
example), a session started with the service's own hooks reports its conversation in
the session's own directory; the evidence names that report, and `source` still reads
`derived` for both rules. When the two name different conversations the answer is
`"known": false` and the evidence names both; neither is chosen, so do not treat that
as "no conversation".

The hook report is written by the runtime itself on start, end of turn and `/clear`,
so it also says when the session has left an earlier conversation. The limit: before the
first report exists (up to the first 30 minutes after a create that named a
`conversationId`), a session that named neither a title nor has a usable per-process
record can still show that create-named id as `"known": true`, including after a
`/clear`; once a report says the session left it, the old id is no longer returned. A
session whose hooks do not run at all stays unknown after that window, as before.

`conversation` describes the process running in the session **now**, not the one that
started it. A session whose runtime is relaunched in place (a recovery that mints a new
conversation, say) keeps its name and its pane and changes conversation; the next read
reports the new one. In between, `"known": false` means the new process has not written
its record yet — wait and read again; never keep acting on the id you read before the
relaunch. The same holds when the runtime starts a new conversation inside the running
process (a `/clear`): the next read names the new conversation, never the previous one.

**This costs one round trip and, on the multiplexer driver, a constant number
of subprocess spawns regardless of session count.** You are not being charged
per session, so do not build a per-session read loop to "avoid a big response".

### Polling the list: send `If-None-Match`

Prefer a mirror (§8): it is the one way to learn *what changed*. If a client
must poll the list anyway — a view that redraws on a timer, a script that checks
a count — it should not pay for the whole listing each time nothing has changed.

```
GET /v1/sessions?scope=local                         → 200   ETag: "k3P…"
GET /v1/sessions?scope=local   If-None-Match: "k3P…" → 304   (nothing changed; no body)
                                                     → 200   (something did; new ETag)
```

- **Keep the last `ETag` with the body it came with, per question.** The scope
  and the filters are part of the validator, so one you stored for
  `status=working` is no use for the plain list. Send it back as
  `If-None-Match`; on `304` the body you already hold is current, so use it; on
  `200` replace both.
- **A response with no `ETag` is an ordinary listing.** It means the service
  cannot vouch that an answer is unchanged — nothing is watching it, you asked
  for `scope=fleet` on a machine that has peers, or a driver did not answer —
  not that anything is wrong. Ask again as you would have.
- **`304` is "the service knows of no change", not "the fleet is identical".**
  A few fields no event reports (a conversation, a model) can be up to five
  seconds behind in a kept answer (api-http.md §3.2). The validator makes the
  poll cheaper; it does not make it a feed — you still ask on a timer, and a
  changed list is still the whole body. A client that reacts to changes should
  build a mirror.
- Nothing about `sources` and `complete` changes: a `304` stands for the body
  you hold, with the `complete` it had.

### You MUST read `sources` and `complete`

`items` is not the whole answer. A machine that did not respond contributes a
`SourceStatus` — it never silently drops out of `items`.

**This applies to every plural response, not just this one.** `/v1/sessions`,
`/v1/machines` and `/v1/runtimes` all return the same envelope, and all three
can be partial for the same reason.

```json
{ "machine": "borealis", "status": "unreachable", "error": "no answer within 3s" }
```

`complete: false` means at least one machine failed to answer, and **you are
looking at a partial fleet**. A UI that renders `items` and ignores this will
tell someone their sessions are gone when the truth is that a machine is
unreachable. If you implement one rule from this document, implement that one.

`status` values: `ok`, `degraded`, `unreachable`.

**To find a session when you only know its id, list and scan.** There is no
id filter, and you do not need one: a fleet-wide listing is a single round trip
that already contains every session, so scanning `items` is the intended route
rather than a workaround. The single-session endpoint (§5) needs a machine,
which is exactly what you do not have yet.

**Ids are opaque and hostile to naive formatting.** They routinely contain
spaces and emoji. Never build a space- or tab-delimited line out of them, never
`cut`/`awk` such a line back apart, and always percent-encode an id when you put
it in a URL path — on *every* endpoint, not just the ones whose examples happen
to show it.

**"Does session X exist?" has three answers, not two.** If you did not find it
and `complete` is true, it does not exist. If you did not find it and
`complete` is false, **you do not know** — it may be sitting on the machine
that failed to answer. Any function of yours that returns a plain yes/no is
throwing that third case away, so make it return the third case, or make it
loud. Collapsing "I could not see it" into "it is gone" is how a supervisor
starts recreating work that is already running.

### Session state

| field | meaning |
|---|---|
| `status` | `starting`, `idle`, `working`, `waiting_input`, `quota_blocked`, `dead`, `unknown` |
| `confidence` | `observed` (measured) or `inferred` (deduced from a screen) |
| `evidence` | human-readable reason — show it, do not parse it |
| `since` | when this status was **first observed to hold** |
| `prompt` | present when the session is blocked on a question (§6) |
| `stalled` | present when the session reads `working` and its screen has not changed for the whole stall bound — a hang, not a long turn (§7, *A session that stops drawing*) |

Two rules that will save you an incident:

- **A block is the CREDENTIAL's fact; `quota_blocked` is the SESSION's.** When an
  account runs out, the service remembers it once per credential and keeps it
  across restarts, and it reaches you two ways that are deliberately not the
  same. The **account block** rides on every session started with that
  credential as `state.quota`, and is listed machine-wide as `sources[].quotas`
  (and on `machine.quota`). The **`quota_blocked` status** is narrower: it means
  *this* session's own record shows the runtime refused it. So **read
  `state.quota`, not `quota_blocked`, to ask whether this session's credential is
  refusing work — a block is in force only while `state.quota` is present and not
  `lifted`** — the two disagreed by 95 sessions on the
  machine that prompted this, where 97 sessions carried a blocked account and 2
  had actually been refused. A session on a blocked credential that was not
  itself refused keeps its own status (`idle`, `working`, `waiting_input`) and
  carries the block beside it; `state.quota.cutOffAt` tells you which case a read
  is: present means this session was refused, and `state.quota.lifted` means the
  account recovered while this session's own refusal still stands. **Do not send
  while a block is in force; send to a `lifted` session — that is how its cut-off
  resumes.** One more case lets you ask: `state.quota.state == "reset_due"` means
  the limit's own reset time has passed. Send to **one** refused session then, and
  to the rest only once that one has answered. So "do not send" is
  `state.quota != null && !state.quota.lifted && state.quota.state != "reset_due"`.
  Or let the service do it: `POST /v1/runtimes/{runtime}/quota/resume`, or the
  machine's `quota.resumeAfterReset` setting (`GET /v1/health` → `quotaResume`
  says whether it is on, so your scheduler does not do the same work).

  A machine can run sessions on several credentials at once (the sign-in the
  service runs under, plus any token a create or the machine's declared
  environment hands a session), and one of them running out of quota says nothing
  about the others, so `state.quota.credential` names which one a session is on
  and a session on another credential carries no block at all. The block clears
  only on evidence: a turn the account served after the refusal, recorded in any
  session on that credential — a session merely *seen working* does not clear it,
  because a spinner only means a turn started and can be a retry the account is
  about to fail. Once cleared it stays cleared: a limit notice still on an idle
  screen that has not changed since the credential was last seen serving is the
  old refusal, not a new one, and does not bring the block back. `credential` is
  an opaque name — compare it for equality, do not parse it, and do not confuse
  it with `usage.credential`, which says whether a spend was a subscription or an
  API key. It is never the credential itself: a session started with none of its
  own shares the name `"default"`. `state.quota.resetHint` carries the runtime's
  own words about when it lifts — **show it to a person, do not parse it**; it can
  be scraped prose, and another consumer of the same line ended up with the next
  widget glued onto the end. A program reads `state.quota.resetsAt`, which the
  service works out from the runtime's record of the refusal; it is absent when
  that record names no readable time, and **it never clears a block**.
- **`quota_blocked` means the provider refused THIS session** — alive, but out
  of quota. Do not dispatch work to it and do not treat it as stuck: the account
  clears with time or a different sign-in, not with anything you send. A send to
  it does count as an attempt and stops the *status* reporting `quota_blocked`
  (the entry no longer stands once a fresh turn is tried), but the account is
  still out, so read `state.quota` before sending more — do not send while it is
  present and not `lifted`, and send to a `lifted` session, because that is how
  its own cut-off resumes.
- **`waiting_input` has two causes — branch on `waitingOn`, never on the
  evidence text.** `prompt` (a question is on screen, answer it) and
  `unsent-input` (the composer holds text nobody submitted — do NOT send more;
  `since` is its age). Empty means the service could not tell, which is "go
  look", not any particular cause.
- **`idle` does not mean the session is done.** It may be waiting for work it
  started: check `state.openTasks` on the single-session read, and wait for the
  kinds you care about. An absent field is "not known", not "none".
- **`idle` does not mean the last turn succeeded.** Check `state.lastTurn`: a
  session whose turn died on a transient error looks exactly like one that
  finished — same empty composer, same settled status line. If `lastTurn.outcome`
  is `failed` and `retryable` is true, sending anything resumes it; no human is
  needed. An `opencode` answer cut at the model's output limit (its message has
  `finish: "length"`) also reads as `failed`, but with `retryable` false: sending
  resumes the session, yet the same words can run into the same limit again.
  Ignore this and abandoned work sits looking available. A listing carries
  it too (since #426), so a provider outage shows as the same failed `reason` on every
  session it hit; a listing taken just after a service restart can still omit it, so
  read the one session before deciding it succeeded.
- **`unknown` is not `dead`.** It means the service could not determine the
  state. Never clean up, kill or restart on `unknown`.
- **`since` is your stall detector for `waiting_input`, and it needs no probe.**
  `waiting_input` held for 12 seconds is a human typing; held for 14 hours it is
  a session nobody is coming back to. Do not type into a pane to find out — that
  is exactly the invasive test this field exists to replace.
- **`working` for a long time is not, by itself, a stall — read `stalled`, not
  `since`.** A turn can run for hours. `state.stalled` is present only when the
  screen has not changed at all for the whole bound (default 30 minutes), which a
  running turn cannot do: its spinner animates. Absent is not "healthy" — on a
  driver that does not look (`observesStall: false` in `/v1/runtimes`) fall back
  to `since` and a bound of your own.

## 5. Reading one session

```
GET /v1/machines/{machine}/sessions/{id}
```

Returns the same `Session` shape (not wrapped in an envelope). Use it when you
already know the id; use the listing when you want many, since a listing costs
about the same as a single read.

**404 and 504 mean opposite things and must never be conflated.**

| you get | it means | do |
|---|---|---|
| `404 not_found` | the machine answered; there is no such session | treat as gone |
| `200` with `state.status: "dead"` | the machine had this session and it has ended | treat as finished |
| `504 unreachable` | **the machine did not answer. Nothing is known.** | retry; never report the work as gone |
| `504 unreachable`, `reason: "runtime-silent"` | the machine answered — it is up and serving its other sessions — but **this session's own runtime** did not (#673) | show the *session's runtime* as silent, not the machine; retry |

A client that treats 504 as 404 will confidently report live work as lost.

**A `504` can name the runtime, not the machine, as the silent part.** Without
`reason: "runtime-silent"` a viewer can only show the whole host as unreachable,
and an operator chases a machine that is fine while one session's runtime is
stuck. When the reason is present the machine is up — say *the session's runtime*
is not answering, not the machine. It is absent when you hung up (that says
nothing about the runtime). An answer relayed from a peer carries the peer's
reason, and it speaks of the peer's runtime; a peer that does not answer at all
has no reason. The remedy is unchanged: still `retryable: true`.

Two things to do so that you get this answer, and keep getting a useful one:

- **Send `Fleet-Deadline-Ms` below your own client timeout.** If your timeout
  fires first you have hung up, and the answer that names the runtime never
  reaches you.
- **Repeat a read with `?runtime=`**, set from the session's `runtime` field (a
  direct answer also names it in the `Fleet-Runtime` header; a relayed one does
  not). On a machine with several runtimes and no default, a bare-id read sent
  after the session was closed gets `400 invalid` asking for `?runtime=`, not
  `404 not_found`.

**A session closed while your read of it was waiting is `not_found`, not
`unreachable` (#673).** If you ask for a session and it is closed — or its
runtime is torn down and the session is forgotten — before the read can answer,
the machine has answered and the session is gone: `404 not_found`. Do not report
that as an unreachable machine. `runtime-silent` is only ever about a session
that still exists with a runtime that did not answer.

## 6. Answering a question the agent is blocked on

When a session is `waiting_input` because a menu is on screen, `state.prompt`
is populated:

```json
"prompt": {
  "kind": "folder-trust",
  "question": "Do you trust the files in this folder?",
  "options": ["1. Yes, I trust this folder", "2. No, continue without these"],
  "selected": 1,
  "nonce": "b6f0…"
}
```

Answer it:

```
POST /v1/machines/{machine}/sessions/{id}/respond
{ "choice": 1, "nonce": "b6f0…" }
```

- `nonce` covers the question and its options — and, on a tabbed dialog, the
  header row and which tab is current, so two tabs that ask the same thing still
  differ. If the screen changed since you read it, your answer is refused rather
  than applied to a different question.
  **Always send it** — it is optional only for a human answering something they
  are looking at this second, and required for a `choice` on a `codex` approval.
  There `choice` 1 is always `Refuse`, and 2 is `Allow` where the call can be
  allowed; do not carry that order over to another runtime.
- `question` is what the screen asks, joined onto one line. Show it to a person;
  do not parse it. On a tabbed dialog the tmux driver reports the whole question,
  however many rows it wraps over, up to 32 — and the rows nearest the options
  when it is longer. On a menu with no tab bar it reports only the last three
  rows above the options, because rows further up may be the transcript the menu
  was drawn under.
- `choice` is 1-based. Omit it to accept the highlighted default, and `cancel:
  true` dismisses instead of answering.
- `kind` names the question when the service recognises it — `resume-chooser`,
  `folder-trust`, `external-imports`, `settings-trust`, `tool-permission`,
  `feedback-review` (never auto-answer that one: see below).
  Filter on it if you
  automate answers, so you only ever answer questions you know. **An absent
  kind is not permission**: it means the service did not recognise the prompt,
  and answering it blind is how an automation kills a session.
- An unrecognised prompt with nothing else corroborating it (no `kind`, and no
  runtime footer on screen) is not reported the instant it appears. The tmux
  driver holds it at `unknown` until the same screen has been seen unchanged
  for a short grace window, because a single such read is exactly the shape
  that misclassified ordinary transcript text as a menu and refused input to a
  healthy session. A `waiting_input` with no `kind` may therefore lag its first
  appearance by a couple of seconds — poll again rather than treating the
  interim `unknown` as a dead end. The window runs from when that screen
  first appeared, not from your previous read, so polling faster never delays
  it, and once reported an unchanged screen stays reported. While it is held,
  `keys` accepts that screen too; it refuses only once a read has given you
  the prompt and its nonce.
- The review screen that ends every multi-question dialog ("Ready to submit
  your answers?" over `Submit answers` / `Cancel`) is recognised by that fixed
  chrome and reported at once — still with no `kind`, because submitting answers
  somebody else chose is not a question to automate.
- A **multi-select** question reports `multiSelect: true`, and its checkbox
  options carry their tick in the text (`[ ] Apple`, `[✔] Cherry`). Answer it
  with a set, never with `choice`:
  ```
  { "choices": [1, 3], "nonce": "…" }   → submitted, "…moved on to the dialog's review screen…"
  { "choice": 1, "nonce": "<the review screen's nonce>" }   → submitted: now it is answered
  ```
  The first call leaves exactly those boxes ticked and moves the dialog one step
  on; the answers reach the agent only on the second. Re-read state between the
  two — the review screen is a new prompt with a new nonce. On `unknown`, read
  again and resend the SAME set with the new nonce: it names the end state, so
  nothing gets flipped twice. Send `choices` only when `multiSelect` is true.
- A question an agent asked also offers a **free-text row**, and reports
  `freeText: true` when the driver can answer through it. That is how a person
  says something the agent did not list:
  ```
  { "text": "a flat white, oat milk", "nonce": "…" }   → submitted, "…typed 22 byte(s) into the free-text row…"
  { "choices": [1, 3], "text": "durian", "nonce": "…" }   → on a multi-select question: those boxes AND the text
  ```
  Draw `freeText` as an input rather than as another option — the row is still
  in `options`, at its own index, so nothing you already number by moves — and
  send `text` only when it is true (an older peer would ignore it and accept the
  highlighted option). Never send an empty answer: the runtime reads an empty
  free-text field as declining the whole dialog, so the service refuses it with a
  `400`. If a receipt is `unknown`, read the state again: a row that already holds
  text is no longer offered, and is answered with `choice` (`0` accepts what is
  there) or `cancel`. Keep answers short — a long one can push the dialog out of
  what the driver reads.
- A **tabbed** dialog reports `prompt.tabs` (each question's `header` and
  `state`: `answered`, `current`, `pending`) and `prompt.tab` (0-based index of
  the current one), so a card can show progress before the dialog has been
  answered tab by tab. Only the current tab's question and options are on the
  screen, so only they are in the prompt. Both are absent on a single-question
  dialog and on a peer that predates them — draw the single-question card then —
  and `tab` is absent on the review screen, where none of the tabs is current.
  `tab: 0` is the first tab, not a missing value.
- **Never blindly accept the default.** A real prompt in the wild highlights
  `No, exit` — a client that reflexively confirms would kill the session it was
  trying to start. That is why `options` and `selected` are both on the wire.

The receipt tells you what happened: `submitted` means the prompt cleared;
`refused` means the session was not at a prompt (a keypress sent to a busy
session is swallowed by whatever it is doing); `unknown` means the answer went
in but the prompt did not clear — re-read rather than retry blindly.

### When the dialog is one nobody recognised

Some full-screen dialogs are navigated with arrow keys and have no `prompt` for
you to answer — `respond` will refuse them, correctly, because it has nothing to
answer by index. For those:

**Check `deliversRawKeys` in `/v1/runtimes` first.** A driver over a runtime
with no screen to capture declares it `false` and this endpoint answers `501
unsupported` rather than approximate a keypress — degrade the same way you
would for any other missing capability, not by retrying.

```
POST /v1/machines/{machine}/sessions/{id}/keys?expect=<screenDigest>
{ "key": "Down" }
```

- **`expect` is required**, and it is `state.screenDigest` from the read you
  just did. It does the nonce's job: if the screen moved since you looked, you
  get a `409` rather than a key applied to a screen you never saw.
- **Seven keys**: `Up` `Down` `Left` `Right` `Enter` `Escape` `BTab`. Nothing
  else — no characters (that is `input`), no control keys (`C-c` is `interrupt`,
  `C-u` is `discard`), no plain `Tab`. `BTab` is Shift+Tab, and it is not a dialog
  key: see *Changing a session's permission mode* below.
- **One key per request.** `Down Down Enter` is three calls with a read between
  each, because after the first key your digest describes a screen that no
  longer exists.
- **`submitted` means the screen changed under the key.** `unknown` means it did
  not — either the dialog swallowed it, or it had nothing to do. Do not read
  `unknown` as failure and hammer it; re-read and decide.
- It needs the **`keys` grant**, which is separate from `send` and denied by
  default. If you are cutting over to this API for everything, ask for it in the
  same breath as the rest — otherwise your first modal is where you find out.

Prefer `respond` whenever a `prompt` is present. It verifies a nonce, picks by
index, and tells you which option it took; arrow keys can do none of that, and
the endpoint refuses rather than let you trade it away by accident.

### Changing a session's permission mode

On an idle composer the runtime cycles its permission mode on Shift+Tab, and
`BTab` is how you press it (muster #188). Read this before you build a mode
dropdown on it:

- **It is one press, not "go to mode X".** `POST …/keys` with `{"key":"BTab"}`
  presses once, and the receipt never says which mode the session is in
  afterwards. `submitted` means the screen changed under the key; `unknown` means
  it did not (the press was swallowed, or there was nothing to cycle). The mode is
  in `state.permissionMode` (muster #194): one of `default`, `acceptEdits`,
  `plan`, `auto`, `bypass`, `dontAsk`, or `unknown`. A control that must land on a named mode
  presses, reads that field, and repeats — re-reading `state` for a fresh
  `screenDigest` before **each** press, the same one-key-per-request rule as
  every other key. The loop, precisely:
  1. Read `state`. If `permissionMode` is the target, stop.
  2. If it is **absent**, nothing was read (a dialog owns the screen, or this
     driver does not look — check `observesPermissionMode`): read again, do not
     press. If it is **`unknown`**, stop and tell the user: the mode indicator
     was there and named no mode you know, so you cannot say what the next press
     does.
  3. Otherwise press once with `?expect=<the digest from that read>`, then go to 1.
  4. **Bound it.** The runtime's cycle is a ring of at most six stops and skips
     the ones a build or model does not offer (`auto` is not on every model), so
     never count presses; give up after a full lap (six presses) without meeting
     the target — it is not offered here.
- **It can escalate the session, and so can anyone holding `keys`.** Accept-edits
  and auto let the agent act unattended with less asking; the runtime's cycle
  order decides whether a press loosens or tightens, and this API does not
  separate the two. Do not put a `BTab` control in front of anyone you would not
  trust with `keys`, and do not hand `keys` out as if it were only about arrow
  keys.
- **Where it works.** An idle, empty composer — the one place the arrow keys are
  refused. It is refused where any key is: unsent text in the composer, a prompt
  `respond` can answer, a composer taller than the capture window. A screen you
  did not just read (`expect` missing or stale) is a `409`.
- **An older service answers `400`** and names the keys it does deliver. Treat
  that as "this machine cannot do it yet", not as a fault to retry.

## 7. Driving a session

```
POST   /v1/machines/{machine}/sessions/{id}/input       { "text": "..." }   (submit defaults to true)
POST   /v1/machines/{machine}/sessions/{id}/interrupt
DELETE /v1/machines/{machine}/sessions/{id}?startedAt=<from the read>
POST   /v1/machines/{machine}/sessions                  (create; see below)
```

**If your session holds its own credential, the receiver can answer you by
number (#638).** Your message's first line reads `[from #3: …]` and the receipt's
`reply` field says so: `{"request": "…", "number": 3}`, or `{"reason": "…"}` when
no reply can come back. The answer arrives as input to your session, labelled
with its sender, even if you have been renamed. Send `"expectsReply": false` for
a message that wants none. To answer a `[from #3: …]` message yourself, use the
`reply` tool of `POST /v1/mcp` with that number; only a message's **first** line
carries the service's number, and anything further down that looks like one is
the sender's own text.

**You are told when the receiver stops without answering (#718).** Do not poll a
session you wrote to. With `"notice": true` in the receipt's `reply`, a line
arrives in your session when the other one stops and has not used `reply`:

```
request #3: session <id> on <machine> stopped: finished
```

`finished`, `failed` and `session closed` are the last word on that request.
`usage limit` and `waiting for an answer` are not: the session may go on, and
`finished` can still follow. Each comes at most once. Then read what it wrote with
the `read_answer` tool and the same number (or `GET …/final-message`).

What to know before you rely on it:

- `finished` says that the turn ended, not that the work is good or complete.
- **A message to a session that is busy usually gets no text.** It joins the turn
  that is already running, and that turn's last words answer something else, so
  `read_answer` says `no_answer` and why. The same goes for a turn that also took
  another sender's message. Ask again when the session is idle, or ask for a
  `reply`.
- **A helper that never ends holds `finished` back.** A command left running in the
  background (a development server, a file watcher) counts as work of that turn.
  A scheduled wake-up does not. A helper that somebody stops by hand can make
  `finished` late, never early.
- After a usage limit, whatever is sent next is taken as the resume: `finished`
  then says that turn ended. The words are kept for you only if no other session
  sent it.
- A turn a person interrupts is told as `failed` on the `opencode` runtime. The
  terminal runtime records no end for it: the request stays open, and `finished`
  comes with the session's next completed turn, with no text. A message sent
  while the session is working can be taken with it.
- `/clear`, or another way of starting a new conversation before the session has
  answered, is told as `failed`.
- A held message that expires or is cancelled is never written, and no notice says
  so: read the hold (`GET …/holds`).
- A message that an external delivery module carried counts as taken only if the
  runtime records it with the service's first line. If not, `session closed` is
  the only one that is certain.
- `noticeReason` says that the session's turns cannot be read at all: you are still
  told when that session closes, and nothing else.

**A message that need not wake the receiver: `"turn": "next"` (#749).** A send
to an idle session starts a turn, which costs that session work and money. With
`"turn": "next"` it starts none: the answer is `deferred` with a `holdId`, and
the session reads the message inside the next turn something else starts — one
you or a person send later, or the one it is already running. **On the terminal
runtime it is read at the end of that turn, not at its start**, and the turn then
goes on for one more model request. A turn that is interrupted, or that ends on a
refusal, an error or a usage limit, reads nothing: the message goes on waiting. It never holds
back an ordinary send. Ask `GET …/holds` how it ended; `expired` means the
session had no other turn in time and nothing was written. Do not use it for
anything the receiver must act on now, or at all: a session nobody prompts again
never reads it. A runtime that cannot do this (`deliversNextTurn` absent), a
session started without it, and an old peer all refuse rather than deliver it as
an ordinary message. A send past the queue's bounds (25 messages or 128 KiB from
you for one session, half of what the session takes; 100 or 512 KiB from you in
all) is `refused` too.

**Whether a session can message others is in its state:** `messagingTool`
(terminal sessions, muster #640; `opencode` ones, #639; `codex` ones, #903), with
the reason when it cannot. A terminal session reads `available: false` for the
moment between its create and its first connect. On the opencode 1.x line and on `codex` the reason can be that the
runtime has not answered yet, and a later `session.state` event replaces it. And a session
takes at most 20 messages an hour from other sessions by default: a send over
that bound is `deferred` with `limited: true` and a `holdId`, and waits for the
receiver's next turn. The reason names the bound. `state.messageLimit` and a
`session.limited` event carry the occurrence; a person's message goes at once
and clears it. The setting is `sessionMessagesPerHour` (a number, or `"off"`).

**The message goes in `text`, and only `text` — a body that gets this wrong is
a `400` and nothing is delivered.** `input` does not take `prompt`, the field
`create` uses. A body with no `text`, an empty or `null` `text`, or any field
the endpoint does not define (`prompt`, a misspelt `submit`) is refused with
`400 invalid`, and the message names the offending field and the expected
`text`. Before muster #320 such a body was accepted: the session received an
empty turn and the receipt said `queued`. Read the status code, not only the
receipt — a `400` here is a bug in the caller, never a transient condition.

**`input` can legitimately refuse.** If a human has typed something into the
composer and not sent it, delivering more text would corrupt their line, so the
service refuses and tells you. That refusal is a feature; do not retry through
it. Check the receipt rather than assuming success.

**Delivery is confirmed before submit** — and that is narrower than it sounds.
The service checks the text RENDERED before it submits, so text that never
arrives gets an `unknown` naming it rather than a cheerful success. What the
check does not cover is the submit itself.

**So read `queued` as exactly this: the service pasted your text, watched it
appear, and issued a submit it cannot verify.** It is not a promise the line
went in. A `queued` receipt does not entitle you to assume the composer is now
empty — if that matters to you, re-read the session's state.

The gap is not theoretical. A session that has been created but has not finished
starting will accept the paste, render it, and drop the submit, leaving the text
sitting in the composer — measured at two runs in three — and the receipt is
`queued` throughout. **Wait for a session to report `idle` before sending to it**,
rather than sending as soon as `create` returns.

**Exception: a session you just created with a `prompt`.** That advice is for a
session you did not create — for one you did, `idle` is not the signal to wait
for, and reading it as one is exactly the mistake muster #86 measured: a
session created with a `prompt`, polled ~12s later, read `idle` with
`"interface painted, composer empty, no turn yet"` — the correct classification
for "nothing was ever sent", and indistinguishable from "the create-time prompt
has not been delivered yet" without a further field. The caller concluded the
prompt was lost and re-sent it through `input` four times. Read `promptDelivery`
instead ("Creating a session", below): absent means the create carried no prompt at all; present
with `outcome: null` means it is still in flight and `idle` says nothing about
it; present with an `outcome` means delivery has resolved, the same vocabulary
`send`'s own receipt uses. Never re-send a create-time prompt through `input`
while `promptDelivery.outcome` is still `null`.

One consequence worth planning for: this class of stranding leaves no record, so
a plain retry with `resumeIfStranded`/`replaceIfStranded` used to not apply to it
at all, and every later `send` to that session was refused for holding unsent
input with no automated way back in — re-reading state and calling `discard`
yourself was the only move. Colab-fleet #135 closed that gap, and #180 bounded
it with the draft rule, described below.

**A live lane is the session's only input path (#257).** Read the session
first if you can: `delivery.clientConnected: true` means its lane is live, and
then every `input` is delivered through that lane or refused with nothing
written. It never falls back to the terminal. So on such a session **send the
text and nothing else**: `{"text": "…"}` is delivered (and `submit` defaults to
`true`, so it is submitted). Do **not** add `route: "terminal"`, `submit: false`,
`resumeIfStranded` or `replaceIfStranded`: each is `refused`, and the `reason`
names the lane. If text from an earlier terminal delivery is still in the
composer, clear it with `discard` (with `expect`) and send again; `discard`,
`keys` and `respond` are unchanged and are how you handle dialogs. A refusal
here is information, never a cue to drive the terminal yourself: a caller that
types into the multiplexer when this service refuses defeats the rule and can
double-deliver.

**Choosing a route (#184, #257).** `input` takes an optional `route`:
`auto` (the default — send nothing and you get it), `terminal`, or an enabled
delivery module's name. Under `auto` the service labels a sender that is not a
human relay (`[from: …]`, with the principal you authenticated as if you send
no `from`), and the session's own state decides the path: its live lane when it
has one, else the terminal. A principal holding the `human-relay` grant arrives
unlabelled, as the user's own turn, and its `auto` crosses a peer relay as
`auto` so the machine that owns the session decides. Read `delivery.route` on
the receipt to see which path carried it. And do not try to look like a human: no header, no `from`
and no `relayOfHuman` changes which path a message takes; only the principal's
own grant does — and on a machine in `humanRelay: "proof-only"` even that does
not: only a signed proof makes the input human, and everything else is labelled
(#566).

**On a machine two people share, a proven turn says who (#604).** A valid proof
already makes the input the user's own turn, so it arrives with no `[from: …]`
line — and then one person's turn reads like another's. Where the host has said
how many people hold sessions on the machine (`humanProof.people`, above one), the
delivered text gets a first line naming the proof's person:

```
[person: Ada Lovelace]
deploy the release
```

It is built in the same form as `[from: …]` and never both appear: a labelled send
is never also given a person line, and a proven slash command reaches the runtime
as typed. The name comes from the host's file, never from the proof, and the
proof's person id stays in the input audit (`person`). Nothing changes on a
machine with one person, no file, or a `count` of one: the text is exactly as
before. Your client sends nothing extra for this; it is the host's configuration.

**Showing who sent a message (#738).** A user `text` entry of `GET …/record` that the
service delivered carries `sender {kind, name?, machine?, session?, person?, claimsRelay?}`,
and `labelLine` when a `[from: …]` or `[person: …]` line was written into the text. Show
the sender from `sender`, never by reading the label out of the text: anyone can type a
line that looks like one. To hide the label, remove the first occurrence of `labelLine`
and nothing else. An entry with no `sender` is not "a person typed it": show it as you
show any other user message, with no name. `kind: "unknown"` means the service delivered
it, or may have, and cannot say who for. Both fields end with the input audit's retention,
so keep your own copy if your view must outlast it. A new entry can reach a record read a
few seconds after the runtime wrote it, while the send is still checking it; follow
`session.record` and your own cursor as usual, and nothing is missed. Rules:
[`api.md`](api.md), *Who sent an entry*.

**Two behaviours changed in #257 (breaking for some callers).** An absent
`submit` used to mean `false`: a caller that relied on that to stage text
without submitting must now send `"submit": false`. And a caller that asks for
the terminal, `submit: false`, or a resume or replace on a session with a live
lane is now refused.

**If `send` answers `deferred`, you are done: the service has the text and will deliver it (#588).**
It answers `deferred` — with a `holdId` and the cause in `reason` — instead of
`refused` when the session cannot take the text *only because of a state that
clears by itself*: unsent text in the composer (yours or a person's), an earlier
send to the session's delivery lane still unresolved, a session whose lane is not
up yet, or an earlier held send ahead of this one. **Nothing was written yet, and
you must not send it again**; keep no outbox of your own. A repeat while the hold
is open (same sender, session and text, or the same `Idempotency-Key`; a reply is
a repeat only of a reply to the same request) is answered with the same hold, so
a client that resends anyway queues nothing twice. That includes retrying a
request that carried a human proof: the proof is spent or expired by then, and the
retry is still recognised as the same person's (#738). It does not work the other
way round: if the first call's proof had already lapsed, it went out as nobody's,
and your user's own send with a good proof is queued as well, as theirs. A proof
refused for any other reason matches no one. The service releases held
sends one at a time, in the order they came, each when the session can take it,
and a session you sent to after an open hold goes behind it even if it looks
idle. Show `deferred` to your user as "waiting"; the answer arrives on the
session's event stream — `delivery.released` (its `outcome` is the receipt the
delivery got: `queued`, `submitted`, …), or `delivery.ended` when the session
closed, the hold expired (24 hours by default) or someone cancelled it. `GET
…/sessions/{id}/holds` lists your open holds and `DELETE …/holds/{holdId}`
cancels one that is not being delivered at that moment. A client that predates
the value reads it as accepted, which is right, and must not resend. It is not
`held` (a receiving runtime keeping a message for a human's approval):
`deferred` is the service's own queue and it is a promise. A send whose meaning
is bound to the composer as it is now (`submit: false`, `resumeIfStranded`,
`replaceIfStranded`, `expect`) is never deferred; it still answers `refused`.

**If `send` answers `ended`, stop: the session is gone and there is nothing to
retry (#411).** Its process exited while the delivery was being confirmed — most
often a `/quit` that did exactly what it was sent to do. The `reason` gives the
exit status when the service knows it, and does not say whether the text was read;
`/v1/sessions/closed` carries the structured exit. Do not tell the person the
command failed, and do not retry with `resumeIfStranded`: that advice below is for
`unknown` on a session that still exists. A client that predates the value should
read it as "not delivered", never as `queued`.

**If `send` answers `unknown` on `delivery.route: "terminal"` (or with no
route), you need do nothing: the service finishes the delivery itself** (#589) once the
session is idle and the composer still holds exactly the text it delivered, with no retry and
no second delivery. It never submits a person's draft. A retry with `resumeIfStranded: true`
still works (on a session with no live lane; a live lane refuses it, above), for a sender that
wants the answer in its own call. That
outcome means the text reached the composer but could not be confirmed in time,
so it is sitting there unsent — and a plain retry is refused, correctly, by the
rule that stops anything appending to a busy composer. When the service can
establish from its own record that the composer holds the text it delivered, the
resume submits it — send the *same* text: this finishes one delivery, it does
not start another.

**A `queued` answer is not a promise that a turn started.** When the receiving
session was busy, the runtime may only have queued the text, and can hand it back
to the composer unsent (a queued message returned after the running turn was
interrupted or failed). The receipt's `reason` says when this applies. The session
then reads `waiting_input` with `waitingOn: "unsent-input"` and
`strandedDelivery: true` — the service's own record says that text is a message it
delivered, not a person's draft. The service finishes it the same way as an `unknown`, as soon as the session is
idle (#589); a sender may also send the same text, with the same `from`, and
`resumeIfStranded: true`. A sender that wants to be sure of an important message
watches for that state after a `queued`.

**If a module lane answers `unknown`, do not retry — wait and read the
transcript.** Nothing is sitting in a composer: the message was written to the
session's delivery lane and neither the module nor the receiver's transcript has
recorded it yet, so it may have arrived, may be held, or may have been dropped.
The service will not send it again: for 30 minutes, or until it is recorded,
the same text from the same sender to the same session is answered with the same
`unknown` on every path, `resumeIfStranded` included, because sending it again
could deliver it twice. Different text is a different message and goes through.
A reply is a repeat only of a reply to the same request, so the same words
answering another request go through too.

**On the `opencode` runtime, a send the runtime was handed but did not answer for
in time comes back `unknown`, never `unreachable` (#670).** The runtime starts a
turn when it accepts the request, before it answers, so once the prompt was
written a caller that ran out of time cannot be told nothing happened. A `504`
there would invite a retry, and a retry the runtime accepts starts another turn —
your three attempts, its three turns, one message. So the service holds the send
past your deadline and answers the receipt `unknown`; **do not resend it**, for
the same reason as the module `unknown` above: the same text, from the same
sender, to the same session, joins the first send and reaches the runtime only
once (a reply is a repeat only of a reply to the same request). A runtime the
service **could not reach at all** — nothing was written — is still a `504
unreachable`, carrying `reason: "runtime-silent"` (the machine is up; that
session's runtime is not taking the request), and that one you may send again.

**The draft rule (#180): the service never clears or submits composer text it
cannot prove is its own, unless you prove you saw it.** When no live record
backs the composer — the create-time-prompt case above, a record that outlived
`strandedRetention` (30 minutes), or a session this service never touched —
the flags alone are not enough, because the text there may be a person's
draft:

- If the service placed that text itself and its record merely lapsed, it
  still recognises the text (it keeps a longer-lived record for exactly this),
  and `resumeIfStranded` clears it and delivers your text.
- Otherwise, read the session, and if the composer's content is yours to
  replace, send again with `replaceIfStranded` and `expect: <composerDigest>`
  from that read. The service clears exactly what you saw and delivers your
  text; if the composer changed since you read it, the call is refused and
  the text kept.

Send whatever text you actually want delivered. The composer's own foreign
content is discarded, never resubmitted. A bare `send` with **neither** flag
set still refuses untouched, exactly as it always has.

**To clear text without sending anything, use `discard`.** `POST …/discard?expect=<composerDigest>`
— the digest comes from the same read that told you `waitingOn: unsent-input`.
It is refused if the composer changed since (somebody may be typing), and
refused if you omit it. Reach for this when you want the composer emptied and
have nothing to deliver in its place; reach for `resumeIfStranded`/
`replaceIfStranded` on `send` instead when you do — closing the session to be
rid of a line is not a trade anyone should make either way.

**If `discard` comes back `409` naming this exact residue proven futile —
not the ordinary "unchanged, first pass" 409, a distinct message saying a
prior full clear pass already left it unmoved — retry the SAME call with
`&force=true` added** (`POST …/discard?expect=<the same composerDigest>&force=true`),
muster#136. This reaches for a stronger, character-budgeted clear
mechanism past whatever defeated the ordinary pass. It is not a looser
corroboration path — `expect` is still required and still checked exactly as
before, `force` only changes what happens once that check has already passed
— so do not add `force` pre-emptively on a first call; it does nothing there
and the ordinary pass deserves the chance to work first. **Do not reach for
`DELETE` here** — closing the session to clear one stuck composer destroys
the conversation, the bridge, and any in-flight work along with it, and
`force` exists specifically so that trade is no longer necessary.

**`rename` changes the session's name; whether the id moves depends on the
runtime.** `POST …/sessions/{id}/rename` with `{"name":"…"}`, and carry
`?startedAt=` exactly as you would for a delete — renaming the wrong session does
not fail loudly, it succeeds and leaves that session named after somebody else's
work. Offer it where the runtime's capabilities say `renames: true`.

- **The `202` carries an `id`** (`opencode`, `codex`, `acp`): the id is fixed. Keep
  using it; only the name changed. `session.renamed` carries `id`, `name` and
  `previousName`.
- **No `id`** (the terminal runtime today): the resolved name *is* the id, so **the
  id you held is gone after a rename**: a subscriber filtering by id must re-key on
  `session.renamed`'s `to`, and the old id can be taken again by a later session. If
  you track the name, take the new one from `from`/`to` rather than concluding the
  old name died.

Read the event by the keys it has: a `to` means the id moved; `id` with `name` means
only the name did. Never read `to` as present.

> **The id and the name.** A contract that separates the id from the name — the
> service mints the id, fixed for the session's life, so a rename changes only
> the name — is recorded in
> [ADR 870](adr/870-a-session-has-a-fixed-id-made-by-the-service-and-a-separate-name.md)
> and built in stages by #871–#873. **#871**: a call addressed by a
> name the session used to hold still reaches it, so `close`, `discard`, `keys`,
> `rename` and `interrupt` through such an old name are refused `409 stale-name`
> (the rest act, each carrying its own check), a read returns the session with its
> `previousNames`, and a call answered with a receipt rather than a session carries
> the response header **`Fleet-Name-Moved: <the current name>`**. That header value
> is percent-encoded UTF-8 (`url.PathEscape`) — a space is `%20`, a `+` is a literal
> plus — so percent-decode it (not form decoding), or use it as it stands as the
> `{id}` path segment; it is present exactly when the address resolved through an
> old name. **#872**: the fixed-id half above. **#873**: on a machine started with
> `FLEET_TMUX_FIXED_IDS=on`, a new session on the terminal runtime has an id the
> service made, so read the `id` a create returns and never expect it to equal the
> name. A session made with the setting off keeps its name as its id.

Read the `202` body's `title` field (muster#222) if you ever reconcile a
session's name against anything the runtime itself reports — its own title is
brought along automatically, but honestly: `"pending"`/`"failed"` mean it has
not (yet), and re-`POST`ing the identical `name` retries just that half. Do
not build your own reconciler that trusts the runtime's title over this API's
name without reading this field first — that is exactly the loop muster#222
closed.

**`DELETE` should carry `?startedAt=`** from the session you read. Ids are
recyclable today — the resolved name *is* the id, so a later session can take an
id you hold — and without corroboration you may destroy a *different* session
than you meant. A mismatch answers `409 conflict`, which means your belief is
stale — re-read and decide, do not retry.

Send the timestamp exactly as the read returned it, URL-encoded (it contains
`:` and `+`):

```
DELETE /v1/machines/aurora/sessions/alpha?startedAt=2026-08-01T23%3A14%3A01%2B07%3A00
```

Omitting it is allowed and gives you a weaker guarantee — the driver
corroborates against its own sightings instead of against what *you* saw — and
the refusal tells you which one you got.

**A `404 not_found` on a close means the session is gone** (muster #845), so a
second close of the same session is not a failure: treat it as done. `interrupt`
answers the same way. It speaks of the address you sent, so check two things
before you rely on it. A machine or `?runtime=` that does not exist is also a
`404`. And `reason: "conversation-id"` means you used a live session's
*conversation* id: nothing was closed, so retry with one of `sessionIds`. A
machine that runs more than one runtime with no default configured answers
`400 invalid` for an id none of them holds, to a close as to a read.

### A session whose runtime was stopped to save memory

On an `opencode` machine whose operator set `FLEET_OPENCODE_IDLE_STOP` (muster #421),
a session that has had nothing to do for that long has its process stopped. You see
`status: idle` with `evidence` starting `parked:` — the same idle you would see
otherwise, so a supervisor that waits for `idle` needs no change. What differs:

- **The next `input` is slower.** It starts the runtime again before delivering, so
  allow seconds more than usual. If it cannot start, you get `unreachable` with
  `retryable: true` and **nothing was sent**; send again.
- **Reading never wakes it.** Poll `state` as often as you like; it stays parked.
- **`GET …/turns` is `409` while parked.** That is not the stale-cursor `409` and
  retrying without `since` does not clear it: send the session input first, then read.
- **A restart of the service does not wake it** (muster #423) while the operator's bound
  still holds: you see the same `parked:` idle after a deploy, with `evidence` saying the
  service restarted since, and no `usage` or confirmed `conversation` until your next
  `input` has started it.
- **No event announces the park or the start.** The session never closed; the events
  you receive after an input come from the restarted runtime as usual.
- Whatever the session had started on the machine (a dev server, a watcher) was
  stopped with it.

### A session that stops drawing

A hung runtime paints exactly like a busy one: `status: working`, a spinner on
screen. Before muster #391 a send to one was answered `queued` — the answer that
says it will be handled — and went on being answered `queued` for as long as
anyone sent, one session for about 43 hours. Now the service says so:

- **`GET` the session: `state.stalled` is present** — `{"since","reason"}`.
  `status` is still `working`. `since` is when the screen was first seen holding
  still; the verdict was reached a stall bound (`FLEET_STALL_AFTER`, default 30
  minutes) later. It is the service's own clock and does not survive a restart of
  the service, so right after one a hung session reads stalled late, never early.
- **`input` to it answers `outcome: "stalled"` and writes nothing.** Not a
  `refused`: a refusal clears by waiting or by you acting on the composer, and this
  does not. **Do not send again** — you get the same answer until the session is
  recovered. A client built before the value existed must read an outcome it does
  not know as "not delivered", never as `queued`.

**Recover it, in this order, stopping at the first step that works:**

1. **Read it once more.** `stalled` clears the moment the screen changes; a
   session that has woken is no longer stalled, and your send can go through.
2. **`POST …/interrupt`.** This only expresses intent (`202`); confirmation is the
   session repainting, so watch `session.state` (§8) for `stalled` clearing and
   `status` leaving `working`. A runtime that was merely blocked comes back here.
   Give it a bound of your own — a minute is plenty — and do not repeat it.
3. **Close it and resume the conversation.** If `stalled` is still present, the
   runtime is not reading keys either. Read `conversation` from the session
   (`known: true` and its `id`) **before** closing, then `DELETE …?startedAt=<from
   the read>` and `POST …/sessions` with `resume: "<that id>"` and the same `cwd`
   (*Creating a session*, below). The conversation's record is on disk and
   continues; what is lost is anything the hung process held only in memory,
   including text it had queued but not yet taken — send that again afterwards.

Two things this is not. It is not a reason to close on `unknown`, which means the
service could not tell. And it is not a verdict about the *work*: a long tool call
or a long thinking turn keeps the spinner moving and never reads stalled.

### Creating a session

```
POST /v1/machines/{machine}/sessions
Idempotency-Key: 4f1c9e2a-…          ← REQUIRED

{ "cwd":  "/work/alpha",             ← required, absolute
  "name": "alpha",                   ← what you want it called; a REQUEST, not a guarantee
  "runtime": "claude-code-tmux",     ← optional; omitted means the machine's only runtime
  "agent": "…", "model": "…", "effort": "…",   ← optional hints (see below)
  "remoteControl": true,             ← optional; OMITTED IS NOT false (see below)
  "prompt": "first instruction",     ← optional, delivered once the agent is ready
  "trustCwd": true,                  ← optional consent to the folder-trust question (see below)
  "consents": ["folder-trust"],      ← optional, the general form of the line above; also "external-imports"
  "env": {"MY_SESSION_ID": "…"},     ← optional, delivered out of band — never argv
  "isolateEnvironment": true,        ← optional REQUIREMENT: only a built environment, nothing from the service; `unsupported` where the runtime cannot (api.md)
  "isolateConfiguration": true,      ← optional REQUIREMENT: load only the settings, tool servers and context this create names (and the service's own messaging tool), nothing from the service user's account; an `agent` must then be project-level; `unsupported` where the runtime cannot (api.md)
  "sandbox": {"network": "open"},    ← optional REQUIREMENT: an OS sandbox (files, unix sockets, system services denied outside the grants); `unsupported` where the runtime cannot (api.md)
  "account": "<account id>",         ← optional: which of the machine's accounts it runs on; omitted means the default (see below)
  "resume": "<conversation id>",     ← optional, continue a prior conversation
  "conversationId": "<caller uuid>", ← optional, START a new one under this id; mutually exclusive with resume
  "permissionMode": "plan",          ← optional: default|acceptEdits|plan|auto|bypass|dontAsk (see createPermissionModes); acceptEdits/auto/bypass need the send grant; omitted means the runtime's own default
  "contextRef": "/abs/path" }        ← optional, a PATH — never inline content
```

```json
→ 201 { "machine": "aurora", "id": "alpha", "name": "alpha",
        "runtime": "claude-code-tmux", "cwd": "/work/alpha",
        "pins": { "model": { "requested": "opus", "honoured": null, "evidence": "…" } }, ← only for a requested pin
        "runtimeSurface": { "known": null, "evidence": "…" },  ← usually still resolving at create time
        "promptDelivery": { "outcome": null, "evidence": "…" },  ← only when you sent a prompt
        "state": { "status": "starting", "confidence": "inferred", … } }
```

**Read `id` out of the response and key everything afterwards on it.** Do not
assume it equals the `name` you asked for. On the multiplexer driver they
happen to coincide today; that is a property of one driver, not of the API, and
a client that hardcodes the equality breaks on the first driver that sanitises
or de-duplicates names.

**`account` chooses whose sign-in the session runs on** (muster #795). Take an `id` from
`GET /v1/runtimes/{runtime}/accounts`, or leave it out to start on the machine's default account.
The session keeps that account through a resume and a relaunch, and `account` on the session says
which one it is. A create is never moved to another account: an unknown id is `account-unknown`, a
default that is no longer held is `default-account-gone`, and an account at its usage limit starts
the session on it and says so in `state.quota`. Before you name one on a peer, note that a peer on
an older build is refused `unsupported`.

Fields the body does **not** have: `machine` (it is in the path) and `id` (it
is the server's answer, not your input — sending one is ignored, not honoured).
Nor `openedBy` and `parent` (muster #612): the service records who opened a
session from what it can verify about the request. A host that acts for a person
sends `Fleet-Acting-Person` and `Fleet-Acting-Issuer`; one that acts from a
session sends `Fleet-Acting-Session` (api.md, *Who opened a session*).

`agent`, `model` and `effort` are **hints**. A driver that cannot pin one says
so rather than silently substituting a default — check `supportsPin` in
`/v1/runtimes` before relying on any of them. A model id is runtime-specific
(one model has different spellings on different runtimes), so also read
`validatesModel`: `true` means an unknown `model` is refused `invalid` at
creation, naming the id and the closest valid ones; `false` means it is
accepted and fails only at the first turn. To let a person **choose** a model
instead of typing one, read the row's `models` (#400): with `source: "runtime"`
offer `ids` as the choices (the create is still the authority, and the list is
as old as `readAt`; `stored: true` only says an earlier run of the service made that
read, and changes nothing about how to offer it); with `declared` or `none`, offer the list if there is one
but **keep accepting a typed value**, because the runtime has no catalogue to
check it against. Treat a `source` you do not know as `none`. **To tell whether
a model takes images, or how long a context it takes, read `input` and
`context` on the same list** (#665): each names a fact the runtime reported, so a
model **absent** from one — or the field absent entirely — is **not known**,
never "takes no image" or "unbounded". Whether the driver reads the two at all,
as against the runtime naming none, is `reportsModelFacts` in `/v1/runtimes`.
**A value that WOULD be
mistaken for a flag is refused outright at creation** (`invalid`, naming the
field) rather than silently dropped; a value that reaches the runtime intact
can still be defaulted or ignored there, which is what the response's `agent`
and `modelObserved` top-level fields, plus `pins`, are for (muster #84). Read
`agent` and `modelObserved` as what the driver actually observed, empty when it
does not know. **`model` and `effort` are what was asked** through this service
— the create's values, then each confirmed switch — and are no proof of what
runs (muster #611). Whether a request was honoured is `pins.<field>.honoured` (`null` until the driver can tell, which
on most drivers today is never — a driver that passes a pin on a command line
has no channel back from the runtime to confirm it, so `honoured: null` is
the honest, standing answer, not a sign of anything wrong).

**On the `opencode` runtime the `agent` pin is applied per message, and it is
checked** (muster #362). That runtime chooses the agent for each message, not
for the session, and its create response echoes whatever name it was given —
listed or not — so neither the echo nor a `201` says which agent runs. The
driver therefore names the session's agent on every message it sends (the opening
prompt and each `input`), and refuses an `agent` the runtime does not list
(`invalid`, naming the closest listed ones) the way it refuses a `model` outside
the catalog. The list is read for the session's own working directory, so a
project agent defined under it counts. `pins.agent.honoured` is `null` on the
create response, with the reason. It becomes `true` or `false`
(`source: "observed"`, `applied` naming the agent the turn ran as) once a turn has
run, on a read of the session by id (muster #437, below) and on a repeat of the
same create (same `Idempotency-Key`), read from the runtime's own record of its
newest assistant message: `false` is a turn that ran as another agent — the
default one — and is never reported as honoured.

**Where an `opencode` agent comes from** (muster #396). Besides the runtime's
built-in agents and the project agents under the session's working directory, an
isolated session lists the agents the machine's operator defined for every
session on it (`opencode.agents` in the machine's configuration file,
[`install.md`](install.md#agents-every-opencode-session-on-this-machine-receives)).
You name one the same way — `agent` on the create — and need no agent file in the
repo. If a project defines an agent of the same name, the project wins field by
field and the operator's definition stays in force where the project sets nothing.
An operator file that is missing or invalid refuses the create (`unsupported`, with
the reason, and for the operator to repair); it never falls back to the default
agent. `pins.agent.honoured` resolves as above, from the first turn's own record.

**Rules every `opencode` session follows** (muster #504). An isolated session reads no
instruction file the machine's user keeps, so the operator of a machine can name
instruction files that every `opencode` session on it receives as its own
`instructions`, next to the project's `AGENTS.md`
(`opencode.instructions` in the machine's configuration file,
[`install.md`](install.md#instruction-files-every-opencode-session-on-this-machine-receives)).
You pass nothing on the create. A session follows the text the files held when it
started: an edit reaches the sessions created after it, not the ones running. A file
that is missing, unreadable, empty or not text refuses the create (`unsupported`,
with the reason, and for the operator to repair); a session never starts without
its rules.

**Tool servers on an `opencode` session** (muster #466). `mcpConfig` is refused on
this runtime: a client cannot add a tool server. The operator of a machine can define
some (`opencode.mcp` in the machine's configuration file,
[`install.md`](install.md#tool-servers-the-operator-gives-opencode-sessions)) and say
which sessions get each by agent, runtime or permission mode; a `bypass` or `auto` session
gets one only where the operator named `bypass` for it. You pass nothing on the create. The
runtime lists such a server's tools like any other, under the posture and the provider
policy the session already has. A server the machine meant for your session that cannot
be given to it, or that the runtime does not connect, refuses the create
(`unsupported`, with the server's name and the reason, and for the operator to repair).
A server that was still starting when the wait for it ran out is different: the create
is `unreachable` with `retryable: true`, so send it again. A create can wait up to about
25 seconds for a tool server, so give it a longer time-out than that.

**The `model` pin on `opencode` resolves the same way** (muster #373). The model
is carried in the create body and applies to every turn, but the create response
never names the model in use, so `pins.model.honoured` is `null` on the create
response, with the reason. After a turn has run, a repeat of the same create reads
the same newest assistant message: `honoured` is `true` when that turn ran on the
model you asked for and `false` when it ran on another one (a fallback to the
runtime's default is never reported as honoured), `applied` names it as
`provider/model` — the spelling a create asks for — and `source` is `"observed"`.
A record that names only one half of a model, or no model at all, leaves the pin
`null`. The `agent` and `model` pins resolve independently of each other.

**Both pins resolve on `GET /v1/machines/{machine}/sessions/{id}` too** (muster
#437), which is where most callers read a session; before this the read carried
neither, so `model` and `pins` stayed empty however many turns had run. A read of
one session by id makes one bounded request for the runtime's newest messages,
and only for a session that pinned an `agent` or a `model`: the pins come back as
above, and `modelObserved` names the `provider/model` that turn ran on (`agent`
is unchanged; `model` stays what was asked). A session that pinned neither
reports no `pins` and no `modelObserved` from this read, and costs the runtime
nothing extra. Three reads do not look, and say so
in `pins.<field>.evidence`, with `honoured: null` and the request still in
`requested`: a **listing** of sessions (it asks the runtime about no session's
history, so its cost stays constant — read the session by id to resolve), a
session whose runtime is **stopped while idle** or not answering (a read never
starts a process to find out), and a read of the history that **failed**. After a
service restart a session keeps its request, so it resolves again on the next
read by id; one created before this was recorded has no model request to report
and shows no `model` pin. The `session.created` event carries the same pins as the
create response — requested, not yet resolved.

**The `Idempotency-Key` header is required**, and a create without one is
rejected with `invalid` before any driver is consulted. A federated create that
times out and gets retried without one produces two agents in the same working
directory, and nothing afterwards can detect it. Same key + same body returns
the original session; same key + different body is a `409` with `reason:
"idempotency-key-reused"` (muster #758): nothing was started and your prompt was
not delivered. Send the first body again, or mint a fresh key for the new
request. "Same body" means the same request: key order and white space do not
matter.

**A `504` with `reason: "create-outcome-unknown"` means: repeat the same call**
(muster #757, terminal runtime). The start got no answer and the session may
exist. Keep the key and the body, wait for `Retry-After` when the answer carries
one, and send it again. You get either the session the first call started, or,
once the service has looked and not found it, a new one. **Do not mint a fresh
key** for this: that is how one request becomes two sessions. When the session
you get was adopted, `promptDelivery` is `refused`: send the prompt with `input`
if the session still needs it. Check `model` and `effort` on an adopted session
if they matter to you; they are not restored. A session that arrived late
usually has no service credential of its own. And "not found" is all the service
knows: a session that was deleted, or that ended, between your two calls is
started again.

**Same key + same body, but that session has since ended, is also a `409`**
(muster #234) — not the plain `201` it used to be. Before this fix, a
replay of a key whose session had already died came back with the identical
shape a live create returns, so a client that only checked the status code had
no way to learn its session was gone. Now the body carries `reason:
"replay-of-ended-session"`, the ended session's own `session` ref, and
`closedAt` (when this machine noticed, not necessarily the true end — see
`GET .../sessions/closed` for that distinction). **The fix here is different
from the general `409` advice below: mint a FRESH `Idempotency-Key` and create
again.** The old key is not cleared by this — it stays pointed at the same
dead session for its normal retention, so retrying it gets the same 409 again,
not a new session.

On the ordinary `409` (a different body, or a destructive call whose belief is
stale), the guide's advice is "re-read and decide", and the decision is
genuinely yours — but it is a narrow one. The conflict means the session at
that id is not the session you looked at. Re-read it: if the working directory
and start time describe something you did not mean to touch, **stop** and
surface it, because the alternative is destroying a stranger's work. Do not
loop retrying with a fresh `startedAt` each time; that turns a safety
mechanism into a slower way of doing the dangerous thing.

Deleting a session already reported `dead` is harmless — the driver is
reconciling something it has already lost, and you get the same answer. Skip it
if you like; do not build logic that depends on the distinction.

`state.status` on a fresh session is usually `starting` — the agent is not
ready yet. If you passed a `prompt`, the service delivers it once the runtime
is up; you do not need to wait and send it yourself. A question the runtime
puts up on the way there **delays** that delivery, it does not cancel it: the
service keeps waiting, and the prompt goes in once the session is receptive.

**Which path carries the `prompt` (#368).** If the session's delivery lane is
live at the moment the service sends it, the lane carries the prompt, as it does
any `input`; only when the lane is not up (none was offered, it is degraded, or
the module declined before writing) is it typed into the composer. Nothing in the
request changes, and `promptDelivery` reads the same either way. Two differences
are worth knowing. A prompt the lane wrote and could not confirm resolves
`unknown` after **one** attempt, with the lane's reason in `evidence`, and is not
retried: nothing is waiting in the composer to finish, and writing it again is the
double delivery the lane's ledger refuses. And a prompt typed into the composer
that strands is still retried once, as before.

**Prefer `contextRef` to a long `prompt` — the composer is the fragile
surface, not a load-bearing one.** `prompt` is capped by this machine's
`maxInputBytes` (32768 bytes by default, 1024 before muster #412; over it the
create is refused outright rather than accepted and left to strand — see
api-http.md §3.1 and §3.2), and even under that cap it still travels through
the same composer keystrokes `input` does. Measured on live fleet operation: a roughly
1800-byte brief stranded in a composer and the prompt was simply lost
(muster #128). None of that fragility is a property this API needs you
to accept — `contextRef` (below) hands the runtime a PATH instead, and a
caller with more than a short instruction to give should write it to a file
and pass only a one-line pointer here: "read `.claude/briefs/issue-N.md` and
follow it end to end" is a `prompt`; the brief itself belongs in the file
`contextRef` points at, never in the composer. This is not a new mechanism,
only a choice of which existing field carries the payload — see §5.3 of
session-abstraction.md for why a path travels better than inline content in
general.

**If you passed a `prompt`, read `promptDelivery` — never `input` — to check
on it.** It carries the same outcome vocabulary `send`'s own receipt does
(`submitted`/`queued`/`refused`/`unknown` — though no driver in this fleet can
currently return `submitted` on either path; api.md's known-gaps section
tracks it), but resolves after the 201:
`outcome: null` means delivery has not resolved yet, and — this is the part
muster #86 exists to say plainly — **that is not the same fact as "no
prompt was sent."** A session polled moments after this create may well read
`idle` with "composer empty, no turn yet"; that is the correct classification
for a session with nothing sent, and it looks identical to one whose prompt
is still on its way in. Wait for `promptDelivery.outcome` to stop being
`null` before concluding anything was lost, and never re-send through `input`
while it still is — a re-send racing an in-flight delivery is refused by the
same busy-composer rule §7 already describes, but by the time you notice,
you have already sent the same instruction twice as far as anyone watching
the transcript can tell.

**While `outcome` is `null`, `promptDelivery.waitingOn` (muster #126)
tells you WHY without parsing `evidence`.** `prompt` means a dialog is up —
`state.prompt` on the same session names the question; `unsent-input` means
something is already sitting in the composer; `starting` means the runtime
has not painted an interface at all yet. Absent means this driver has not
classified this particular wait — not that nothing is wrong, just that
nothing here has an answer for it yet.

**Answer boot questions here, at creation, rather than after the session has
already parked on one.** `trustCwd` and `consents` below are the same idea as
`contextRef` above, applied to boot dialogs instead of instructions: give the
driver what it needs in the request that creates the session, before the
fragile part — the composer, and a prompt parked behind an unanswered dialog
— is ever reached. A caller that only ever answers through `respond` (§6)
after the fact is choosing the slower, more fragile path by default rather
than by decision.

**`trustCwd` is your consent to one question, about the directory you just
named.** Some runtimes ask, on the first session in a directory, whether you
trust it — and they ask before the agent can do anything at all. On a fleet
nobody is sitting at that terminal, so the session boots, parks, and does no
work; measured on a live fleet, one sat on that question for two days while
reading as an ordinary `waiting_input`.

Send `trustCwd: true` and the driver answers it for you, by finding the option
that grants trust and choosing it by index — never by accepting the highlight,
which on a neighbouring boot screen means `No, exit`. If the wording has moved
far enough that the granting option cannot be identified unambiguously, nothing
is answered and the question stays on screen for a human.

Two things it is not:

- **Not a standing permission.** It is scoped to the `folder-trust` question on
  the one session being created. Nothing else is auto-answered — a
  tool-permission dialog or the bypass-acceptance screen asks something else,
  and neither is reachable this way.
- **Not free.** It requires the `send` grant on top of `create`, because it
  produces a keypress. A principal that may start sessions but not drive them
  gets `unauthorized`, and that is the point: otherwise `create` becomes a
  second way to answer dialogs that nobody reviewing grants would notice.

If you do not send it, nothing changes: the driver answers nothing, and
`state.prompt` reports the question in full for you to answer through
`respond` (§6) whenever you decide to.

**`consents` is the general form**, and `trustCwd` is now shorthand for
`["folder-trust"]` — both work, and sending both is agreement rather than
conflict. A consent names a question, so it answers that question and no other:
`["folder-trust"]` leaves an imports question standing, and the reverse. Send
only `consents` — no `prompt` and no `trustCwd` — and it is still answered.

**`external-imports` is the runtime's second question about a directory.** When
the instruction files its working directory loads import a file from outside it,
the runtime asks "allow external imports" before the agent can do anything, and
holds the session on it exactly as it does the trust question — with no bridge
and no conversation id, so a host cannot even link to the session. Its
highlight defaults to the decline; the driver picks the affirmative row by
index. It is a wider agreement than folder trust: you vouch for the directory,
not for a list of files you never saw, and the question's own warning is never
to allow it for a repository you do not own. Consent to it only for a directory
that is yours.

On a machine whose operator configured `trustRoots`, you often need not, but
what is covered depends on what the directory is:

- **A repository or worktree under a root** has both questions answered ahead of
  time by the service's periodic sweep, whoever started the session and whether
  or not it went through this service. The sweep looks at most five directory
  levels below a root, or below the nearest repository above, and does not
  descend into dependency and build directories such as `node_modules`. A
  repository nested deeper is treated like a plain folder, below.
- **A plain folder under a root** — one with no `.git` at or above it — is not
  covered by the sweep. It is answered only when a session is created in it
  through this service, and then only that folder: not its siblings, not its
  parent. Until the service has created a session there, one started any other
  way (a terminal, another launcher) meets both questions, even under a root.
- **A directory outside every root** is never answered ahead of time.

A root is the folder that holds the working folders (a projects directory under
the operator's home, for example). It can never be the home directory or `/`: the
service refuses to start on one, because seeding home would vouch for everything
under it. The operator's checks are in the install guide: the start logs
`trust-seed active for N root(s)`, and `muster doctor` lists the roots (row
`trust.roots`); see [Install](install.md#trust-roots-which-folders-a-sessions-first-questions-are-answered-under).

A session that meets one of the questions reports it as `state.prompt.kind`
`folder-trust` or `external-imports`.

**`feedback-review` is a person's decision, and a client only carries it.** When
an agent drafts product feedback the runtime paints a card above the composer:
`1 to review · 2 to send · 0 to dismiss`. On a short pane — the 24 rows a created
session gets — the card pushes the composer off the bottom, and until someone
answers it nothing can be delivered: `send` is refused, naming the card, and the
state is `waiting_input` with a prompt of this kind. Show it to a person; do not
answer it for them, because *send* puts a draft of the session's own words in front
of a third party. `respond` takes `choice` 1, 2 or 3 (review, send, dismiss — 3 is
delivered as the key `0`) and **requires the nonce**, since the options never
change from one draft to the next. It refuses `cancel`. Choosing `send` does not
send: the runtime asks to confirm — a second guard that a person gives, not you —
and the receipt says what the session shows now. On a taller pane the card blocks
nothing: the session reads `idle`, and you can send to it. (A message that is only
`1`, `2` or `0` would be read by the card as its shortcut, so `send` refuses one
while the card, or the runtime's question about turning drafts off, is up.)

What comes after the card is a person's too, and none of it is a prompt you can
answer. The confirmation, the `Sending…` line and the send error read `unknown`
when they hide the composer, with the state named in `evidence`, and `send`,
`keys`, `discard` and `respond` refuse by name; the draft stays queued after an
error. `review` opens the runtime's own feedback panel, which replaces the
composer: `unknown`, every delivery refused, because Enter there opens or sends a
draft. **`keys` with `Escape` is the one key accepted** — it closes the panel, steps
back from the confirmation, and dismisses the card or the error, and the receipt
says which. Escape on the card removes only the card; the draft is not discarded.

The other consentable question is `bypass-permissions`, the
acceptance screen a bypass `permissionMode` can raise — and it comes with a
condition worth understanding, because it explains something you will otherwise
find puzzling in `state.prompt`. Muster's terminal driver now avoids that screen
for its own sessions: every bypass launch carries
`skipDangerousModePermissionPrompt: true` in the session's launch settings
(#601), including one with `isolateConfiguration`, so the consent is normally
unneeded and remains accepted only for a runtime build that shows the screen
anyway.

**That screen never carries a `kind`, and the consent still works.** Read out of
the runtime's own binary, its options are `Yes, I accept` and `No, exit`; the
words that identify it — "Bypass Permissions mode" — appear only in its
question. This service classifies prompts from their OPTIONS and never from
their question, because the question is written by the agent and is therefore
something an agent can forge: a ship decision was once labelled with this very
kind because an agent had typed "No auth bypass" into its own prompt.

So the driver identifies that screen a different way — by the fact that it
passed the flag which raises it, to this session, moments earlier. Consent to
`bypass-permissions` therefore only takes effect **when the same request also
set `permissionMode`**. Sent on its own it does nothing, deliberately: without
that provenance the only evidence available is generic wording, and generic
wording is how an automation accepts a dialog nobody has seen.

The consequence for you: an unclassified boot screen may well be this one, so
**do not read an absent `kind` here as "some prompt I have never heard of"** the
way you safely can elsewhere. It is the one screen whose absence of a kind is
expected rather than informative.

`resume-chooser` is deliberately **not** consentable and a create asking for it
is refused. The others ask yes/no about something you described in your own
request; the chooser asks *which* conversation, and its options are summaries of
prior sessions with nothing in the text identifying yours. Read `state.prompt`
and answer that one by index.

### Running a command on the default account, without a session

A create runs on the default account. A program that starts the runtime itself (a scheduled job, a
terminal, a chat bridge) does not go through a create, so it stays on the machine's original sign-in
when a person names another default. `muster run-default` puts such a run on the default account too
(muster #985):

```sh
muster run-default [--state-dir=DIR] -- <command> [<argument>...]
```

**A session stays the first choice.** A session is listed, can be read, answered and closed, and is
kept on its account. A command started this way is none of that: the service does not know it exists.
Use this only where the program has to start the runtime itself.

What it does:

- **It runs on the terminal runtime's (Claude Code) default account**, on macOS and Linux. Other
  runtimes' accounts are not covered.
- **The default is read at each start**, never kept, so a new choice reaches the next run with no
  restart of anything. Do not write an account folder into the caller instead: that is a second copy
  of the choice, and it goes stale.
- **The command is not changed.** It takes the place of the `muster` process: the same process id,
  arguments, standard streams, signals and exit status.
- **The caller's environment cannot choose another account.** `ANTHROPIC_API_KEY`,
  `ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN` and `CLAUDE_CONFIG_DIR` are removed, the ones a
  bound session is denied; `CLAUDE_CONFIG_DIR` is then set where the account needs it. This also
  holds when no default was chosen: the run is then on the machine's original sign-in. Everything
  else passes unchanged.
- **It works while the service is stopped.** It reads the service's state directory and writes
  nothing. The state directory is `--state-dir`, else `FLEET_STATE_DIR`, else the one the service
  installer uses. The service has to have started once on that directory, with a version that has
  this command.
- **An account at its usage limit is used**, not skipped, as for a create.
- **It prints no credential and no address.** It prints nothing of its own once the command starts.

Before the command starts, the exit status is one of these, with one line on standard error. After
it starts, the status is the command's own.

| Status | Meaning |
|---|---|
| `2` | bad usage |
| `125` | refused, nothing started: the default account is gone, a person chose to have none, its folder was never used by a session, the state could not be read, no service has used the state directory, or the platform has no terminal runtime |
| `126` | the command was found but could not be started |
| `127` | the command was not found |

**Where a program setting takes one path and no arguments**, write a script and name it there:

```sh
#!/bin/sh
exec /path/to/muster run-default --state-dir=/path/to/state -- /path/to/claude "$@"
```

Make it executable, and write all three paths in full: a script that is itself named `claude` and
calls plain `claude` would start itself for ever. It holds no account, so it does not go stale when
the default changes.

Limits:

- Removing an account is not refused while a command started this way runs on it.
- The machine's `sessionEnv` entries are not applied, and what the shared `settings.json` sets (a
  token or `apiKeyHelper`) still applies to every account, as for a session.
- A variable that moves the runtime to another provider is not removed, as for a session.
- On macOS an account added through the service keeps its sign-in where the service's session server
  can read it. Whether a program in another context (a login terminal, a scheduled job) can use it
  has not been measured: try one run from that program before relying on it.

### Giving the session what it needs to be itself

These fields exist because a session created through this API used to be a
lesser session than one a supervisor started directly — and the difference did
not show up at creation, only later, somewhere else.

**`env`** is how the agent inside identifies itself to your tooling: which
session it is, where its context is staged, which bridge it is re-attaching to.
A create that carries it needs the **`send` grant as well as `create`**, and so
does `revive` (muster #858).
Values are staged in a 0600 file the session reads and unlinks, and a session
that cannot read it in time, or cannot set one of them, does not start its agent
(api-http.md, `env`) —
**never in a
command line**, because the payload most likely to be a credential must not be
the one exception to that rule. Two bounds, both refusals rather than
truncations: names must look like variable names and may not begin `fleet_env_`,
and a value may not contain a newline or NUL (the format is line-oriented, and a
newline would arrive as a second variable invented out of your value). **Do not
copy a whole environment into `env`**: a shell holds some names read-only itself
(`UID`, `EUID` and `PPID` among them), and a create that passes one ends with exit
status 78.

**`resume`** continues a prior conversation. Do not confuse it with
`supportsResume` in `/v1/runtimes`, which reports whether sessions survive a
service restart — same word, different question.

**`conversationId`** (muster #224) starts a NEW conversation under a UUID
*you* choose, instead of one the driver derives afterward — so the `201`
already carries `conversation` (`known: true, source: "captured"`) and you
never have to poll `GET .../sessions/{id}` waiting for the runtime's own
record to show up. Mutually exclusive with `resume` — send one or the other,
never both (`invalid` if you do). Must be a UUID, and refused `invalid` if it
already names a conversation this machine has on record for the same `cwd` —
two conversations must never share one transcript. A runtime with no way to
launch under your id, or a peer on a build old enough to not know the field,
answers `unsupported` rather than silently starting a conversation under an id
of its own. If a later read ever disagrees with the id you asked for, that
shows up as a fresh, named mismatch on `conversation` — never a quiet
overwrite.

**A create without `permissionMode` starts in the runtime's own default**, which on current
builds can be `auto`, not `default` (#867). Send `default` when you need the ordinary mode, and
read `state.permissionMode` for what the session is in.

**`permissionMode`** takes `default`, `acceptEdits`, `plan`, `auto`, `bypass` or `dontAsk`;
read `createPermissionModes` from `/v1/runtimes` to see which a runtime accepts
and grey out the rest. On the `opencode` runtime `auto` (#656) asks nothing, as `bypass` does,
and a guard plugin checks every tool call: send it with an `agentSpec` whose `plugins` names one
the machine's operator configured, and no `access`. It is refused without one, and where none of
the named plugins checks tool calls. On the 2.x line the session also runs without the script
tool, automations, the worktree-creating tool and the project's own configuration (its `AGENTS.md`
is still read), so that the guard sees everything that runs (#798). In `bypass` and `auto` alike, a
file named `*.env` or `*.env.*` is read without a question (#882), although the runtime asks about it
by default; a `deny` for it that the project or an agent writes still wins.
Nor do they stop when the model repeats a tool call: the 1.x line asks (`doom_loop`) when one answer
holds the same call three times over, and both modes allow it (#966), so those calls run. Do not count
on the runtime to stop a model that loops; watch the session and interrupt it.
Show a refusal to
the person; do not retry it as `bypass`, which would run the session without the guard. `acceptEdits`, `auto` and `bypass` need the `send` grant
like a consent does: a session in those modes acts with less asking than a plain
create, which is a larger authority than starting one; `default`, `plan` and `dontAsk` need
`create` alone. An unrecognised value is refused, not passed through to the
runtime. When you `resume` a conversation and send neither, the service launches
the new session in the mode the old one last ran in — `bypass`, `acceptEdits`,
`plan`, `auto` or `dontAsk`, whichever the runtime accepts — and says so in the response's
`carried`; send `default` to opt out. See `docs/api.md`, *Resume
carries the launch posture* (#256).

**`mcpConfig`** is a list of absolute PATHS to tool-server configuration files,
one flag per entry. Paths and not content, for the same reason `env` stages
values out of band: these files usually hold the credentials their servers
authenticate with, and content on a command line is readable from every process
table on the machine. Write it to a 0600 file and name the file.

A path the daemon cannot read is a refused create, not a started session — the
runtime would come up looking perfectly healthy and unable to do the work you
created it for. On a create aimed at a peer, the paths are the PEER's; they
travel verbatim and the peer checks them. Nothing here reads or validates the
contents.

It needs the `send` grant on top of `create`, like `permissionMode`: these
configurations name servers the session will launch, and starting a session that
also starts those is a larger authority than starting a session.

**`settings`** is a JSON object handed to the agent CLI at launch as
`--settings '<json>'`, for a switch the CLI reads only at boot and from no
environment variable — so `env` cannot carry it. The case it exists for: a
bypass session that must accept inbound cross-session messages,
`"permissionMode": "bypass", "settings": {"crossSessionInbound": "accept"}`.
Any key is accepted with `permissionMode: "bypass"`; without it only
`crossSessionInbound` is (any other key is a `400` naming it), which is what lets
a relaunch through `resume` keep the setting a default-mode session booted with.
It must be a JSON object of at most 4096 bytes, and needs
the `send` grant like `permissionMode`. It lands on a command line, so it is for
launch-time switches, never a credential.

One rule shared by everything that reaches the agent's own argv — `agent`,
`model`, `effort`, `resume`, `mcpConfig`: **a value may not begin with `-`**, or
the CLI reads it as a flag rather than as your value. `conversationId` lands in
the same argv too; its UUID-shape check (refused `invalid` otherwise) already
guarantees that.

Pass context by path (`contextRef`), never inline. Prompts and context never
reach a command line.

**A created session is meant to be the same kind of session the machine's own
launcher makes** — reachable from a remote client, carrying the environment its
agent needs to call a tool, named by the machine's conventions. You do not have
to ask for any of that; it is what you get by not opting out.

**`remoteControl` omitted is not `remoteControl: false`.** Omitted means "give
me a first-class session". Send `false` only when you deliberately want one that
cannot be reached remotely. This asymmetry is deliberate: a plain boolean would
make every client that has never heard of the field silently create sessions
nobody can reach from a phone.

**Whether that request actually succeeded is `runtimeSurface`, read later.**
The runtime registers the surface asynchronously, after the process starts, so
the create response usually shows it still resolving (`known: null`) — poll a
read and check again rather than treating the create response as the final
word. `remoteControl: false` is the one case that resolves immediately, to a
settled `known: false`, because there was never anything to wait for.

**A session's icon goes at the end of `name`** — on some substrates the name is
the only channel there is, since it is what listings, remote clients and humans
all see. A taken name is numbered in front of the icon (`alpha-2💬`), so it stays
last. What an icon *means* is yours; the service has no vocabulary of its own.
Read it from the end of `name`, and put a fact that must survive a rename in
`labels`.

**`marker` was removed** (muster #935, [ADR 934](adr/934-the-icon-is-part-of-the-name.md)):
a create body that carries `marker` — any value, `""` and `null` included — is
refused `400 invalid`, telling you to put the icon at the end of `name`, and a
session no longer reports the field. A configuration rule that scoped by
`markers` is refused by the machine's operator when it loads; a rule is scoped
by `agents` or `runtimes` instead.

**`name` may be rewritten, and this is when it matters.** The driver sanitises
it, and numbers it if a session of that name is already live — so asking twice
for `alpha` gives you `alpha` and then something else. That is the reason the
advice above ("read `id`, do not assume it equals `name`") is not theoretical.

### Did this session get what a launcher-created one gets?

```
GET /v1/machines/{machine}/sessions/{id}/environment
```

```json
→ 200 { "known": true, "shell": "…", "login": true, "interactive": true,
        "names": ["HOME", "PATH", "…"], "path": ["/usr/local/bin", "…"],
        "serviceNames": ["…"], "servicePath": ["…"] }
```

`names` are variable **names only** — never values, because the environment
being described is the one holding credentials. `path` is the exception, and a
deliberate one: a search path is not a secret, and PATH is what drifts.

The useful reading is the **difference** between `names` and `serviceNames`: the
latter is the service's own process, so what is in the first and not the second
is what the session's startup files contributed. If that difference is empty,
the startup files added nothing — which means an agent that needs credentials
will start normally, list normally, read normally, and fail at its first tool
call.

`known: false` comes back as an ordinary `200` with a `reason`. It means nobody
found out, which is not the same as "the session had no environment" — do not
treat the two alike.

### Getting an answer back from a dispatched session

Everything above this line is a complete control plane for putting an agent
to work on another machine: create it there, drive it, answer whatever it
gets stuck on, follow up, tear it down. None of it gets you back what the
agent *produced*. **There is no "result" endpoint, on purpose**
(session-abstraction.md §5.8, muster #82) — nothing here stores or returns a
result, a screen's text, or a transcript, for the same reason `screenDigest`
is a fingerprint and never the pane it was taken from. There is **one**
narrow way to read what the agent said, covered in *Reading back what a
session said* below; start with the convention, which is how an answer
reaches you without you having to ask.

**The convention this API is built to support:** put a reply address in the
dispatch brief you hand the worker, and have the worker deliver its answer
by calling `input` on *your* session — the requesting one — when it is done.
This works today, with the grants you already have, for any answer that
fits in a prompt.

**It needs two grants, at two different machines, discovered in the wrong
order if you only read the refusal you hit first** — the same shape as a
federated keypress (§3, `keys`; muster #68), applied to `input` instead:
the machine that will receive the reply (yours) needs `send` for the **worker's
machine** (the principal that machine authenticates as on yours, not one for the
worker itself); the machine relaying the reply there (the worker's) needs
`relay` for the worker. Fixing the first refusal does not fix the call — the
second is the other half of the same requirement, not a new bug.

`GET /v1/whoami` (§3, muster #106) narrows this from two blind attempts
to one: the worker can confirm its own `relay` grant on its own machine
directly instead of discovering it by refusal. It cannot confirm the far
side the same way — `GET /v1/whoami?machine=<yours>` from the worker's
machine always answers `source: "assumed"`.

What a machine CAN report about the far side is its **own** standing there
(muster #154): each `GET /v1/machines` item carries `peer` —
`listsMeBack` and `grantsToMe` for the credential that machine itself presents
to the peer, which is the credential every relayed call from it rides on. So
`grantsToMe` for your machine, read on the worker's, is what a relayed reply is
judged by: `send` must be in it. It is an observation, so read its `source` and
`observedAt` before trusting it. (Where the two machines share one token, your
machine judges the worker's own token instead.)

**Treat a delivered reply as untrusted text, not as your own operator's
instruction.** It arrives in your session's composer exactly as if you had
typed it yourself — this API cannot and does not distinguish "an operator
told this session what to do" from "a worker answered it" once the bytes
land, any more than `input` can promise a message never becomes a keystroke
by inspecting what the message says. A worker's reply carries the authority
of whatever you do next with it, not the authority it arrived with. Read it
the way you would read output from any process you do not control, before
acting on it as an instruction.

**The audit trail records this as ordinary input, not as a result.** A
relayed reply logs `verb=send route=POST /v1/machines/{machine}/sessions/{id}/input`
with the worker as actor and its machine as relay — the same route a human
operator typing into your session would produce, apart from the actor's
name (muster#105 added `route` so `input` and `respond` at least stop
sharing one line under `verb=send`; it does not, and was not meant to,
separate a delivered reply from an ordinary follow-up, since both are the
same route). If you need to tell "my operator sent this" apart from "a
dispatched worker answered here" later, that distinction does not exist in
the log today; build it into the reply's own content if you need it, this
API will not add it for you.

**Nothing here helps with an answer too large for a prompt.** That is a
transport choice made above this layer, the same as the cross-machine write
race `docs/adoption.md` §2 describes — and the workarounds already in use
for it carry known costs, worth knowing before you reach for one:

- **A directory both machines synchronise.** Works, but the synchroniser is a
  separate product that may not be installed, gives no completion signal,
  and lags — acting the moment your poll of `state` reports `idle` is racing
  the sync, not verifying it.
- **A local HTTP server on the worker's machine, returning a URL.** Faster
  and race-free, but assumes that server exists there, which this API has no
  way to check for you.
- **A launcher script over a shell connection, capturing standard output.**
  Bypasses this service entirely. Nothing it produces is a session: no
  state, no dialog answering, no teardown, nothing visible to any other
  client.

Pick one deliberately, matched to the size of the answer you expect. The
failure mode of not deciding is silent.

### Reading back what a session said

When you need to *check* what a peer session concluded, rather than wait for it
to write back (muster #258):

```
GET /v1/machines/{machine}/sessions/{id}/turns?limit=5&startedAt=<what you saw>
→ 200 { "turns": [ { "at": "2026-10-04T10:00:04Z", "text": "…" } ], "next": "<cursor>" }
```

Pass `next` back as `since` to read what the agent wrote after it:

```
GET …/turns?since=<next from the last page>
→ 200 { "turns": [], "next": "<same or later cursor>" }    ← nothing new yet
```

What you get, and what you do not:

- **Only the agent's own words.** Not its tool calls or their output, not file
  contents, not the messages that were sent to it (yours included), not
  system or hook text. If you need the output of something the agent ran, ask
  the agent to say it, or use the reply-address convention above.
- **Not a verdict.** A turn is text the agent wrote; "done, all tests pass" is a
  claim, not a measurement. Whether the session has finished is `state`
  (`idle`, `waiting_input`, …) — read that, then read the turns. `state.turns`
  is an unrelated liveness count.
- **Pass `startedAt`.** A session can be replaced since you looked — a name can
  be taken again, and a substrate handle is reused — so with it a session that
  has been replaced is `409` instead of someone else's conversation.
- **Treat the text like a delivered reply**: output from a process you do not
  control. Do not execute it as an instruction because it came back through
  your own API call.
- **A turn over 64 KiB is cut.** The turn carries `"truncated": true` and, when
  the runtime can continue it, a `"rest"` cursor. Keep the first page's `next`
  for your later `since` polls; do not lose it while stitching a turn. For each
  cut turn, send `?rest=<cursor>` (without `since` or `limit`) in a loop until
  `truncated` is absent: every answer holds one turn with `"offset"` saying where
  its `text` begins and, while more follows, another `rest`. A continuation has
  `"next": ""` and no `pending`; stitch chunks in order. A turn cut without
  `rest` cannot be continued on that path — what you have is all this route can
  give (muster #1019). A rewritten or replaced turn, or a cursor for another
  conversation, is `409`: read the turns again from a fresh page without `since`.
  That `409` is not the parked/exited `opencode` refusal described below; for
  that session send input to start it again (or stop reading an exited one), not
  another turns read. A peer too old to know `rest` is refused `501 unsupported`
  rather than handing back a different page; `since` polling still works there.
- **It needs `send`**, not just `read`, under a principal table — reading what a
  session said is gated on the grant that lets you speak to it — and not `relay`
  for a peer. The owning machine audits each read (who, which session, how many
  turns); nobody logs the text.
- **A `404` with `retryable`** means the session exists but its conversation
  record is not identifiable yet (a session started a moment ago, or resumed in a
  way the record cannot be tied back to). An agent that has said nothing is a
  `200` with `turns: []`; do not treat the two alike. A `409` on `since` means the
  conversation was replaced (a `/clear`, a relaunch) — read without `since` to
  start again.
- **A question's own explanation is not in `turns` yet.** An agent that writes
  prose and then asks a question in one message has neither recorded until you
  answer, so `state.prompt` shows the question without the text it refers to.
  While the prompt is open the page carries `pending` (muster #266): the agent's
  prose drawn above the dialog, with the prompt's `nonce`. Render it with the
  prompt card, key it by that nonce, and replace it with the real turn once the
  prompt resolves — never show both. It is read off the screen and fails to
  absent: no `pending` means "not readable", not "the agent said nothing", and
  the same goes for a tool-permission dialog, which never has one. The wrapped
  rows of a paragraph are separate lines in it.
- **A page can be empty while `next` still moves** when a long stretch of the
  record held no agent text; call again until `next` stops moving.
- **One turn is one entry of the runtime's record, not one reply to your prompt.**
  On `opencode` an agent that runs a tool answers in two messages, so one prompt
  can produce two turns; read the last one for its conclusion, or take every turn
  after the `next` you held when you sent the prompt. A reply still being written
  is not in the page yet — poll `state` for `idle`, then read.

### Reading back what a session sent

For a view of the messages between sessions (muster #739):

```
GET /v1/machines/{machine}/sessions/{id}/sent?limit=50
→ 200 { "messages": [ { "id": "1a2b-7", "target": { "machine": "peer", "id": "reviewer" },
                         "text": "is the branch ready?", "outcome": "delivered",
                         "request": "6f0c…", "reply": { "state": "waiting" } } ] }
```

- **Read `outcome`, then `reply`.** `delivered`, `held`, `refused`, `undelivered`,
  `unconfirmed` or `sending`. Treat `unconfirmed`, and any value you do not know,
  as "may have arrived": do not show it as failed and do not resend on it alone.
- **A `held` entry changes** when the hold ends, on a peer too. Read the list
  again; if the entry has `noUpdate`, it will not change and that is why.
- **Link the two sides by request.** A record entry's `opensRequest.request` is the
  sender's `request`; `answersRequest` on a reply's entry names the same one, and
  `reply.answer.id` is the answer's entry in the answering session's own list.
- **It needs `record`**, the grant that reads a session's whole record, and follows
  the record switch. It is not offered to a session's own credential.
- **It is not an archive.** At most 200 per session for 30 days, and old texts are
  dropped first. A session resumed or started again under the same name starts
  with an empty list, except after the service's own paced relaunch, which keeps
  it: an entry can then be older than the session's `startedAt`.

## 8. Events — subscribe, do not poll

```
GET /v1/events
Accept: text/event-stream
```

Filters: `session` (repeatable), `cwdPrefix`, `machine`, plus `cursor` and `epoch` to
resume. `cwdPrefix` narrows every frame about a session — its state changes and
its close as well as its creation — including frames relayed from peers. A frame
for a session whose directory the service cannot learn is delivered rather than
dropped, so ignore ids you do not recognise.

```
id: 41
event: session.state
data: {"cursor":41,"epoch":"…","machine":"aurora","kind":"session.state","payload":{…}}
```

The kind appears twice on purpose: `event:` lets a browser `EventSource`
listen by type, while `kind` inside `data` lets every other client treat the
stream as framed JSON.

**Resuming.** Send back the last `cursor` and `epoch` you saw. If your cursor
is too old, or the `epoch` differs (a service that keeps state keeps its epoch
across a restart; one that does not gets a new one), you receive
`control.resync` — which means *your view is stale, refetch the list*. It never
resumes you silently from an arbitrary point, because a subscriber that
believes it has complete history and does not is unrecoverable. A restart that
kept the epoch is announced too, as a `feed_gap` (see *When the feed itself
goes deaf*): your cursor still resumes, and the one `control.resync` that
follows is the service saying it was not watching while it was down.

A browser gets this free: `id:` makes `EventSource` send `Last-Event-ID` on
reconnect, and the server honours it.

### What produces an event, and what does not

This is the part to get right before you build a UI on it.

| happens | event? |
|---|---|
| a session appears | `session.created` |
| a session ends | `session.closed`, with `lastState`, `foundAtStart` and `closedFor` where known (#993), the same as on its record in [`GET /v1/sessions/closed`](api.md#get-v1sessionsclosed) |
| a session's **status** changes (idle → working, → waiting_input) | `session.state` |
| a session's prompt, nonce, `waitingOn`, composer digest, quota or `lastTurn` changes | `session.state` |
| a session's **record** grows (a line is written to what `GET …/record` reads) | `session.record`: a reference and a cursor, never content, at most one per window; pull from the cursor of your own last read ([`api.md`](api.md)) |
| the agent prints output, the spinner ticks, the screen scrolls | **no** |
| the `evidence` prose is reworded | **no** |
| this service's own view of a machine goes deaf, and comes back | `source.status`, then `control.resync` with `feed_gap` |
| this service is **restarted** and starts watching a machine again | `source.status: ok`, then `control.resync` with `feed_gap`, once per restart |
| a runtime on this machine **registers after you started watching** (it was unavailable at startup and came up on a retry) | `source.status: ok`, then `control.resync` with `feed_gap`, once for that runtime; its sessions are in the re-list |
| a machine becomes unreachable | `source.status` |
| one **credential** on this machine starts or stops refusing work | `machine.quota` (one event per credential) |
| this machine's local **credential material** changes | `machine.account` |

Events fire on **transitions**, not on content. A session that stays `working`
for twenty minutes produces one event at the start, not a stream — which is
what you want, and also means **a quiet stream is normal**. Do not treat
silence as a broken connection; on a fleet of ~100 sessions, minutes can pass
with nothing to say.

"Transition" means any field you branch on, not `status` alone. The prompt on
screen, its **nonce**, whether the composer holds unsent text, whether the last
turn failed — all of them fire `session.state`. What does not fire is
`evidence`: it is prose for humans, the runtime repaints it constantly, and
§2.3 tells you not to parse it anyway. So the `evidence` in your mirror is as
fresh as the last real change; read the session directly if you want the
current words.

**A new session's first reading is followed up.** A session is often announced
as `session.created` while its screen has not painted yet (`status` `unknown`,
no `controlChannel.bridgeId`). The service re-reads such a session a few more
times over roughly half a minute after it appears — at most five reads, and none
at all once the status is known and the control channel is not mid-handshake —
so the `session.state` that takes it out of `unknown`, and the one that carries
its bridge id, arrive without your having to re-list. This is bounded and
started by the session appearing, not a timer on the fleet: a quiet fleet of
settled sessions still produces no reads.

**A burst of `session.state` after a `machine.account` event is expected.**
Where the machine's generation is read from a sign-in file (Linux, or the
default configuration folder's sign-in file named directly as
`FLEET_CREDENTIAL_PATH` on any platform),
`credentialGeneration` is part of every session's state and is re-stamped from
the sign-in the session runs on at each read, so when that sign-in changes, the
state of every session on it differs at once and each one is announced. A
sign-in in an account folder does the same for that folder's sessions, with no
`machine.account` before it.

**A state file written in ordinary use announces nothing by itself.** On a
platform where the generation is read from the runtime's state file (macOS, and
any machine whose configuration folder the service does not know), that file's
time moves in ordinary use. When that is the only change, neither
`machine.account` nor any `session.state` fires; the new `credentialGeneration`
still travels on the next event that does fire. An account folder follows the
same rule by which file its value came from: a newer folder state file is quiet,
while a newer sign-in file (or any sign-in-file move on Linux) is announced for
that folder's sessions.

### Long-polling instead, if a stream is the wrong shape

```
GET /v1/sessions/watch?since=<cursor>&epoch=<epoch>&wait=25000
→ 200 { "cursor": 12931, "epoch": "…", "events": [ … ] }
```

Same hub, same cursors, same envelope — each entry of `events` is exactly what
an SSE `data:` line carries. Reach for it when you want a request you can retry
and log, or when your process must survive its own restart without a
reconnect state machine.

Two rules to get right:

- **Send back the response's `cursor`, not the service's.** An empty batch hands
  your own cursor straight back, because the sequence advances for everybody
  while your filter selects for you.
- **A stale cursor is a `200`**, carrying `control.resync` in the batch. Do not
  look for a 4xx; do not retry the same `since`. Re-list, and take the next
  cursor from the listing.

### Building a mirror instead of polling

If you keep a materialized copy of session state, this is the shape — and the
order matters:

```
1. GET /v1/sessions/watch?wait=0     → cursor C, epoch E    (this arms the feed)
2. GET /v1/sessions                  → items + "feed": {cursor, epoch}
3. loop: GET /v1/sessions/watch?since=C&epoch=E
         apply in order; C := response cursor
4. on control.resync (any reason)    → back to 2
```

Watch **before** you list. The service observes the fleet only while somebody
is subscribed, so the first watch is what makes the sequence live. A listing
taken before that carries no `feed` field at all — which is the service telling
you your ordering is wrong, rather than handing you a number that looks
resumable and would silently skip everything up to your first subscription.

The listing's cursor is read before its enumeration, so replaying from it
re-applies a few changes the snapshot already has. That is deliberate: applied
twice, an event changes nothing; missed once, your mirror is wrong forever and
cannot tell.

A client that wants deltas should do this rather than poll the list, even with
`If-None-Match` (§4): a conditional list saves the body when nothing changed, but
it is still a request on a timer and a whole listing when something did, and the
watch is the only delta transport there is — the list deliberately has no
`since=`.

### When the feed itself goes deaf

`source.status: degraded` on a machine means this service is no longer watching
it — the driver subscription failed or ended. It retries; when it succeeds you
get `source.status: ok` and a `control.resync` with reason `feed_gap`, because
whatever happened during the outage was never stamped into the sequence and
cannot be replayed. Re-list on it.

**A restart of the service is the same outage, and is announced the same way.**
The epoch and the cursor continue across it, so a subscriber that was caught up
is resumed rather than resynced — but while the service was down nothing watched
the machines, and the first subscription after the start takes a baseline that
absorbs whatever changed. A session that closed during the downtime is in no
event, so a mirror that resumed silently would keep showing it. You therefore get
`source.status: ok` and one `control.resync` with `feed_gap` for each machine
the first time the restarted service watches it, even though your cursor is
valid: re-list on it as on any other. It arrives once per restart, not on every
reconnect afterwards. A service with no state to restore starts a new epoch
instead, and you get `epoch_changed`.

**A runtime that comes up late is announced the same way.** A runtime that was
unavailable when the service started can register on a later retry, while you
are already watching. The service subscribes to it from that moment and, on its
first subscription, sends `source.status: ok` and a `control.resync` with
`feed_gap`: the sessions it already had are in no event, and what you hold does
not list them. Re-list on it. Until then a client that only watched would have
heard nothing about that runtime at all, which is what this closes.

`feed_gap` is worth distinguishing in your logs from the other two resync
reasons. `epoch_changed` and `cursor_expired` are about your view; `feed_gap`
is the service saying the hole is its own.

### Act on `machine.quota` before you dispatch

If you schedule work, this is the one event that should change what you do
next. `blocked: true` means every session on that machine **started with the
credential the event names** will refuse — so stop dispatching to those, and let
in-flight turns finish rather than starting new ones. It is not a statement about
the machine: it can run sessions on other credentials (a token you handed a
create, a machine-declared one) that still have quota, and an event for one
credential never tells you anything about the others, except through `quotas`:
every event carries the credentials blocked once that event's change is applied, of all runtimes of the machine,
so you never have to accumulate events to know the current set. A session says
which credential it runs on through `state.quota.credential` once it is blocked,
and `sources[].quotas` lists every credential currently blocked on a machine.
`blocked: false` is an explicit all-clear for **that credential only** — a
machine with two blocked credentials stays blocked on the second — and is not
something to infer from silence.

The failure it prevents was measured: when an account hit its weekly limit, a
supervisor learned it 48 times, once per session it had already dispatched and
which then stalled. It recorded 48 stall reasons and never formed the one
conclusion that explained all of them.

Two honest limits. There is **no advance warning** — searched for across live
panes, the runtime's on-disk state, and three weeks of transcripts before it was
assumed. The runtime does not warn, it refuses, so the first refusal is the
earliest signal that exists; if you want a margin, keep it in your own dispatch
budget, not in this event.  And
`quota.resetHint` is prose the runtime printed (`"aug 10 at 12am (asia/tokyo)"`),
so show it to a human; a timer uses `quota.resetsAt`, the same time read by the
service. **The reset time never clears a block. It only says when asking again is
reasonable**: two minutes after it the block reads `state: "reset_due"`, the event
fires again, and the block stands until an answer is recorded. What clears a block is any session's runtime
record on that credential showing an answer the credential served after the
block began — not a session merely observed *working*, which is only a turn that
has started. So a credential whose sessions all sit idle still reports
`blocked: false` once it serves again. Evidence from a session on another
credential clears nothing.

### `machine.account` tells you which identity, never whether it still works

When the local credential material of the machine's own sign-in changes, every
session on that sign-in that started before that moment is bound to the old one. `machine.account` fires once at the
transition and carries `generation` — the credential store's new
modification time, an identity marker only. It says which generation is now
in force; it never says a session's binding to it still answers, and you
must not read it that way. The same measurement that justifies
`machine.quota`'s existence found three independent local sources agreeing a
fleet was healthy through exactly this kind of transition, and all three were
wrong, because all three ultimately quote the process's own announcement
about itself.

**What a change proves depends on the platform** (muster #853). Where the
runtime keeps its sign-in in a file (Linux), the value is that file's time: a
sign-in moves it and ordinary use does not. With no sign-in file (a machine
signed in only by a token in its environment) the field is absent and no event
fires. Whether renewing tokens also rewrites the file was not measured.
Elsewhere the value is the time of the runtime's state file, which also changes
in ordinary use, so a session's `startedAt` can be older than `generation` with
no new sign-in. Because that value was not read from a sign-in file, a move
there alone raises neither `machine.account` nor `session.state` (muster #1017);
the new value still travels on any event that does fire. Do not restart sessions
on `startedAt < generation` alone there. A service run without its record root
reads the state file on Linux too. A credential file the operator names
(`FLEET_CREDENTIAL_PATH`) is read as it is: naming the default configuration
folder's sign-in file makes it a sign-in file on every platform (muster #1018),
so a change there raises `machine.account` and `session.state`; naming that
folder's state file where the runtime keeps its sign-in in a file (Linux) reads
the sign-in file as usual; any other named file is not treated as a sign-in
file for announcements.

It describes the credential the service itself runs under, the one every
session started with none of its own shares (`"default"` in `machine.quota`); a
token a create handed a session is not in that store, and rotating it raises
nothing here.

**A session on an account folder has its own** (muster #833). It signs in from
that folder, so its `credentialGeneration` is the folder's, a sign-in there
raises no `machine.account`, and a new sign-in to the machine's own account does
not move it. The field is absent when the folder has no sign-in to read. Where
the runtime keeps the sign-in in a file (Linux) the folder's value is that
file's time; elsewhere it is the newer of the folder's state file and sign-in
file, and the state file also changes without a sign-in. A move that came from
the folder's state file announces nothing alone; a move from its sign-in file
announces that folder's sessions, with no `machine.account` (muster #1017). On
any other event the field still travels.

Join a session's `startedAt` (on `Session`) against its own
`credentialGeneration` (on `SessionState`) to answer "did this session start
under the credential now in force" — the only predicate this event exists to
make askable. **This layer reports the transition and stops
there.** It does not rebind anything, and it does not change a session's
`status`: the session genuinely remains locally dispatchable, and the fact is
account-level, not a property of any one session's screen. Repair is a
supervisor's job, layered on top of this report — not something to expect
from the report itself.

Unlike `machine.quota`, a subscriber that joins **after** a transition is not
retroactively told about it: every machine has some generation the moment a
credential store exists at all, so there is no quiet baseline to depart from
the way "not blocked" is for quota. Read `credentialGeneration` directly off
whatever you already listed instead.

### What subscribing costs

Measured on a machine with 25 live sessions, subscribing with no filter:

| | |
|---|---|
| helper processes | up to 17 (capped at 16, plus one for lifecycle) |
| their total memory | ~17 MB (~1 MB each) |
| their CPU when idle | 0% |
| released when you disconnect | yes, immediately |

**The service caps this at 16 helpers per subscription**, and says so in its
log. The cap costs you nothing: notifications are triggers, not data, so any
one of them makes the service re-read *every* session — watching a subset still
detects changes fleet-wide. What degrades slightly is how quickly a change is
noticed on a session nobody is watching.

The cap exists because this cost is not paid by you. Each helper holds a
connection to a multiplexer server that other tools on that machine share, and
an uncapped subscription once exhausted one: every new connection refused,
including a human's terminal, while all 69 sessions were alive. Name the
sessions you care about when you can — but you can no longer bring a machine
down by not doing so.

**Stop your subscription when you are done.** A stream that outlives the
process that opened it keeps its helpers open on every machine in the fleet.
That is what caused the incident above.

One documented limitation: on a machine with **no sessions at all**, a
subscription cannot be opened, because this substrate has no unattached form to
listen on. The first session's creation is therefore missed. Re-subscribe after
a create, or list once when your stream opens.

## 9. Attaching a human's terminal

The service will not attach anything for you — attaching gives a terminal to a
*person*, and no person is on the other end of an HTTP request. Instead every
session carries a hint:

```json
"command":  ["/opt/homebrew/bin/tmux", "-L", "muster-1a2b3c4d", "attach-session", "-t", "alpha💬"],
"readOnly": ["/opt/homebrew/bin/tmux", "-L", "muster-1a2b3c4d", "attach-session", "-r", "-t", "alpha💬"],
"shared": true
```

The `-L` names the multiplexer server the service runs its sessions on (muster
#545). It is not the default one, so a bare `attach` or `ls` by hand does not
find them: run the argv as given. A session started before the service moved to
its own server has no `-L`, because it is still on the default one.

- It is **argv**, not a shell string. Session ids contain emoji and spaces.
- It runs **on that session's machine**. Compare `session.machine` against the
  `self` entry from `/v1/machines`: if they match, run the argv directly; if
  they do not, wrap it in your own remoting. The service knows which machine it
  is, not how you reach it.
- **`attach` may be absent entirely.** That means the driver has no interactive
  attachment to offer — not that you should invent one. Show the session as
  unattachable rather than guessing a command.
- The binary path is that machine's own. Do not hardcode one: in a live
  two-machine fleet the paths differ, because the hosts are different
  architectures.
- **Offer `readOnly` for "watch".** The read-write attachment shares a real
  keyboard with a running agent.

**"How do I reach this session" has three different answers, not one** —
they answer different questions and none of them substitutes for another:

| question | field | answers |
|---|---|---|
| a human's terminal, on that session's own machine | `attach` (above) | local argv, or absent if the driver has none |
| a surface the RUNTIME operates, reachable from elsewhere | `runtimeSurface` | an opaque address on a named `kind`, or `known: false`/`null` (muster #85) |
| is that runtime surface healthy right now | `state.controlChannel` | `failed`/`reconnecting`/`active`/`connecting`/`off`/absent |

**Turning a session's remote control on or off after it started** (muster #269)
is one verb, not a slash command typed through `input`:

1. Read `capabilities.remoteControl` on `GET /v1/runtimes` for that machine and
   runtime. Absent means there is nothing to offer; `off: false` means it can be
   turned on but not off.
2. `POST …/{id}/remote-control` with `{"enabled": true}` (or `false`). `202`
   means taken, not done. Retry freely: asking for the state a session is
   already in is a no-op.
3. Wait for `state.controlChannel` to change — on the event stream, not by
   polling the composer. `active` after on, `off` after off. Reconnecting a
   `failed` channel is the same call with `enabled: true`.
4. A `409` is retryable and changed nothing: the session was busy, had unsent
   text or an open prompt, or its channel could not be read. Read it again and
   retry when it is idle.

`off` means the driver holds positive evidence of no remote control; an **absent**
`controlChannel` still means "not read" and must not be drawn as off. The verb
needs its own `remote-control` grant — ask for it deliberately: it publishes the
session off the machine.

`runtimeSurface` is an **identity**, not a health check: once `known: true`,
it stays true even if `controlChannel` later reads `failed` — the address
does not change just because the connection dropped. Its `target` is opaque
on purpose, the same reason `attach.command` is argv rather than a URL: this
service does not know how you reach that surface, only that the session is
addressed on it. A client that understands `kind` (`"control-channel"` is the
one value today) knows how to resolve `target` into something a human can
open; one that does not must not be handed a guess.

## 10. Errors

```json
{ "error": { "kind": "unauthorized", "message": "principal ops does not hold the create grant (§6)",
             "machine": "aurora", "retryable": false } }
```

| kind | HTTP | meaning |
|---|---|---|
| `invalid` | 400 | malformed request |
| `unauthorized` | 401/403 | you lack the grant for this verb on this machine |
| `not_found` | 404 | the machine answered; no such session |
| `conflict` | 409 | idempotency key reused differently (`reason: "idempotency-key-reused"`, §7); reused against a since-ended session (`reason: "replay-of-ended-session"`, §7); or `startedAt` disagrees |
| `unsupported` | 501 | the driver cannot do this |
| `unreachable` | 504 | **the machine did not answer** |

`reason` names a `conflict` more specifically than `kind` alone can, for the
cases that have one — check it before parsing `message`. On a create, a `504`
with `reason: "create-outcome-unknown"` is answered by repeating the same call
with the same key (above). A `504` with `reason: "outcome-unknown"` (muster #828)
is a `close`, `rename`, `interrupt` or other change the terminal did not answer:
it may have happened, or may still happen, so **read the session before you
repeat it**. A send answers it as the `unknown` receipt.

`message` names the grant you were missing, which makes a permissions problem a
one-line fix rather than a guess.

## 11. Deadlines

Send `Fleet-Deadline-Ms: 3000` to shorten a call. You can shorten a driver's
declared deadline, never extend it.

A peer that misses its deadline **degrades the envelope** — that machine is
marked `unreachable` in `sources` — rather than failing your whole query. One
slow machine never takes down a fleet-wide read.

A machine that keeps missing is remembered: after three consecutive failures
the service stops dialling it, and reads report it `unreachable` immediately —
with the time it began failing in `sources[].error` — until a background probe
hears it answer. A `scope=local` read never waits on a peer at all.

A short `Fleet-Deadline-Ms` (or a short client timeout) does not keep a dark
machine from being remembered: when your call misses a deadline you chose, the
service checks the machine itself, within its own budget, and counts that
check. A machine that does answer is never marked down because of your
timeout.

When your service relays the call to a peer, it announces a slightly shorter
deadline than yours, so a peer that is up but slow can still get its own
report back to you. The peer's source then carries the peer's own status and
error text, often `degraded`, instead of the relay's "no answer from …".

## 12. When the service itself is down

Your program must distinguish "no sessions" from "I cannot see any sessions".

If the connection fails, show *"session layer unreachable"* and keep whatever
you last knew, marked stale. **Never render an empty list.** An empty list is a
claim that there are no sessions, and a supervisor that makes that claim about
a machine full of live agents will act on it.

This is the same rule the service applies to itself (`sources`, `unknown`,
504), pointed back at you — and it is the one clients get wrong.

## 13. A minimal client

Node 18+, no dependencies:

```js
const BASE = process.env.FLEET_URL;                 // your machine's service
const TOKEN = await readFile(process.env.FLEET_TOKEN_FILE, "utf8");

const call = async (path, init = {}) => {
  const res = await fetch(BASE + path, {
    ...init,
    headers: { Authorization: `Bearer ${TOKEN.trim()}`,
               "Content-Type": "application/json", ...init.headers },
  });
  if (!res.ok) throw Object.assign(new Error(res.statusText), { body: await res.json() });
  return res.json();
};

// Reads — and note that `complete` is checked, not just `items`.
const { items, sources, complete } = await call("/v1/sessions?scope=fleet");
if (!complete) {
  const down = sources.filter(s => s.status !== "ok").map(s => s.machine);
  console.warn("partial view; unreachable:", down.join(", "));
}

// Answering a prompt, with the nonce that makes it safe.
const s = items.find(x => x.state.prompt);
if (s) {
  await call(`/v1/machines/${s.machine}/sessions/${encodeURIComponent(s.id)}/respond`,
    { method: "POST",
      body: JSON.stringify({ choice: 1, nonce: s.state.prompt.nonce }) });
}

// Events — a stream, not a poll.
const res = await fetch(`${BASE}/v1/events`, {
  headers: { Authorization: `Bearer ${TOKEN.trim()}`, Accept: "text/event-stream" },
});
for await (const chunk of res.body.pipeThrough(new TextDecoderStream())) {
  for (const line of chunk.split("\n")) {
    if (!line.startsWith("data: ")) continue;
    const ev = JSON.parse(line.slice(6));
    if (ev.kind === "control.resync") await refetchEverything();
    else apply(ev);
  }
}
```

(The SSE parser above is deliberately naive — a real one buffers across chunk
boundaries.)

## 14. Checklist before you ship a client

- [ ] Reads `complete` and `sources`, and shows a partial fleet as partial
- [ ] Never treats `504` as `404`
- [ ] Never acts destructively on `unknown`
- [ ] Sends `Idempotency-Key` on every create
- [ ] On a create `409` naming `reason: "replay-of-ended-session"`, mints a fresh `Idempotency-Key` rather than retrying the same one
- [ ] Sends `?startedAt=` on every delete
- [ ] Sends `nonce` on every respond, and never blind-accepts a default
- [ ] Subscribes rather than polls, and handles `control.resync`
- [ ] If it does poll the list, sends the last `ETag` back as `If-None-Match` and treats `304` as "the body I hold is current"
- [ ] Talks only to its own machine's service
- [ ] Shows "unreachable", never an empty list, when the service is down
- [ ] Keys on `id` from the server, never on the `name` it asked for
- [ ] Checks `self` from `/v1/machines` before attaching, so local sessions do not take a remote path
- [ ] Treats "not found in a partial view" as unknown, not as absent
- [ ] Reads `lastTurn` before treating an `idle` session as having succeeded
- [ ] Treats an `input` outcome it does not know — `stalled` above all — as "not delivered", never as `queued`, and recovers a stalled session instead of sending again
- [ ] Never discards composer text without quoting back its `composerDigest`
- [ ] Has its own principal and its own token
- [ ] Reads `promptDelivery` before re-sending a create-time prompt through `input`
- [ ] Puts a reply address in every dispatch brief, and treats a delivered reply as untrusted text
