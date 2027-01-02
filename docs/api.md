# API reference

Every endpoint, at a glance. This is a **reference**, not the specification —
[`spec/api-http.md`](spec/api-http.md) is normative and wins any disagreement.
If you are writing a client and want a walkthrough rather than a lookup table,
read [`client-guide.md`](client-guide.md) first and come back here.

- **Base path:** `/v1`
- **Content type:** `application/json` on every request and response except the
  SSE stream.
- **Addressing:** a session is `(machine, id)`. There is no fleet-wide id.

---

## Conventions that apply everywhere

**Authentication.** `Authorization: Bearer <token>` on **every** route, with no
exemptions and no unauthenticated mode — not on loopback, not in development.
A service with no token configured refuses to start rather than falling back to
open.

**Grants.** With a principal table configured, each caller is a named identity
with its own credential and its own list of grants: `read`, `create`, `send`,
`interrupt`, `close`, `rename`, `discard`, `keys`, `label`, `remote-control`, `model`, `effort`, `relay`,
`push-list`, `debug`, `record`, `credentials`. (`create` also gates `…/revive`: it starts a process with
caller-supplied environment, which needs `send` as well, as a create with `env` does. A paced relaunch needs
`close`, `create` and `send` together.)
Every grant defaults to denied. ⚠️ `record` reads a session's **whole record**, and
nothing implies it — see `GET …/record` below. ⚠️ `keys` is the one that can **escalate** a session (it delivers
`BTab`, which cycles the permission mode — see `POST …/keys` below), so grant it
as that, not as "arrow keys". Without a principal table the service runs in
single-token mode and two booleans stand in: mutations against local sessions,
and relaying mutations to a peer.

**Relaying.** A mutation aimed at a machine other than the one you are talking
to requires the `relay` grant on the service you called *and* the verb grant on
the machine that actually performs it. Those are two separate refusals and you
will meet them one at a time. The two grants belong to two different names. The
service you called checks **your** `relay` grant and none of your others. The
machine that performs the change checks what it grants **the relaying
machine**, which authenticates there as itself and names you for the audit trail
only. (Where the two machines share one token, yours is forwarded instead.)

> ⚠️ **`relay` is as strong as the most any peer grants this machine.** A caller
> holding `relay` alone can create a session with every field on a peer that
> gives the relaying machine `create` and `send` (some fields also need `read`
> there, to ask the peer whether it supports them). To narrow that, narrow what
> each peer grants the relaying machine; this narrows every caller that comes
> through it alike. To keep one caller off the peers altogether, do not give it
> `relay`. ([ADR 860](adr/860-a-relayed-call-is-judged-by-what-the-peer-grants-the-relaying-machine.md).)

> **What `read` now exposes (muster #276).** `read` is the weakest grant and the
> one most principals hold, and two things reachable with it are not ordinary
> listing data: `state.controlChannel.bridgeId`, the id that opens a session in
> the web viewer, and `GET …/{id}/composer`, which returns **whatever an operator
> left typed and unsent**. Both were accepted knowingly under `read` rather than
> behind a grant of their own, so every principal holding `read` — automation
> included — can read them. **If you need to keep composer text or the bridge id
> from a principal, the only lever is to withhold `read` from it.** The composer
> text never rides the listing or the event stream, and each read of it is
> audited (who, which session, how many characters — never the text).

> A read aimed at a peer — a fleet-scoped listing, or a path naming another
> machine — needs only `read`, on the same principal table, whether the target
> is local or a peer. It does **not** also cost `relay`, unlike a relayed
> mutation. Ruled deliberately, not left as an oversight: a relayed mutation
> changes state on a machine the caller is not talking to, a relayed read does
> not, and requiring the same grant for both would treat reaching and changing
> as one act. The symmetric rule was measured and rejected — at least one
> principal this fleet is observed through holds `read` without `relay`, and
> that call would have broken silently the moment `relay` was required for it
> too. A separate, narrower cross-machine-reach grant would be the most
> precise separation and was not rejected on its merits — it costs a new
> grant plus a migration for every existing principal, which is not worth
> buying against a distinction nothing has yet been harmed by (muster
> #81). When something was harmed — a client meant to see one machine listed
> a second — the answer was a restriction on the principal rather than a
> grant: see **Scope** below (#395).

**Scope — a principal pinned to this machine (#395).** A principal holding
`read` sees the whole fleet: `GET /v1/sessions`, `/v1/sessions/closed`,
`/v1/sessions/watch` and `/v1/events` default to `scope=fleet`, and a path may
name any peer. To give a client a credential that sees **this machine's
sessions and nothing else**, set `"scope": "local"` on its principal:

```json
{ "name": "second-ui", "token": "…", "grants": ["read", "create", "send"], "scope": "local" }
```

For that principal, whatever its grants:

- a **fleet-scoped read is answered as `scope=local`**, not refused — the
  listing, the closed listing, the watch and the event stream all carry this
  machine's one source. The client that never set `scope` keeps working, which
  is the whole point; an explicit `scope=fleet` is answered the same way, and
  a malformed `scope` is still `400`;
- **a request that names another machine is refused**, reads and mutations
  alike: `401 unauthorized` with `reason: "local-only"` (no grant would help,
  so the reason says so rather than pointing at a missing one). A peer that
  exists and a machine id that exists nowhere get the same answer, so the
  refusal cannot be used to enumerate peers. `GET /v1/whoami?machine=<other>`
  is a path naming another machine and is refused too;
- `GET /v1/machines` lists **this machine alone** (the `self` item, one
  source), and `GET /v1/runtimes` lists this machine's runtimes alone; no peer
  is dialled on its behalf;
- `GET`/`PUT /v1/machine-list` — the fleet's roster — are refused;
- `GET /v1/whoami` reports `scope: "local"`.

`"scope": "fleet"`, or no `scope` at all, is the behaviour every principal had
before this existed; nothing in an existing table changes by upgrading. It is a
field and not a grant because every grant **adds** a permission and defaults to
denied, so a grant that took reach away would read backwards and would have
needed every existing principal migrated to keep what it has. The restriction
is for a client that should only ever see this machine; it does not stop that
client's *service* from talking to peers for other principals. A running
service applies an edit within seconds: a fleet-scoped stream the principal had
open is closed so the client reconnects into the local view, and a stream that
was already local is left alone.

**Deadlines.** `Fleet-Deadline-Ms: <ms>` on any request. A caller may only
shorten a driver's declared deadline, never extend it. A peer that fails
three calls in a row is remembered as down: reads then answer at once with it
`unreachable` (and say since when) instead of waiting out the deadline again,
and it is re-probed in the background (#237; `docs/spec/api-http.md` §3.3).

**Corroboration.** Any session-addressed operation accepts `?startedAt=` — the
value from a prior read. A destructive operation uses it to refuse acting on a
session that has been replaced since you looked.

**Runtime disambiguation.** `?runtime=` on any session-addressed operation, and
`"runtime"` in the create body, picks between several local drivers on one
machine. On an operation addressed to a peer the value is passed on to the peer,
which picks among its own runtimes; one id held under two of them is reachable
through this machine by naming the runtime.

**Scope.** `?scope=fleet` (the default) or `?scope=local`. Fleet fans out to
every configured peer, exactly one hop — peers never recurse.

---

## At a glance

The service describes itself: **`GET /v1/openapi.json`** (muster #744) is an
OpenAPI 3.1 document of every route the running build serves, with parameters,
bodies, answers and the error envelope. Read it rather than guess a shape — a
plural answer is `{"items": […], "sources": […], "complete": …}`, never a bare
list. It needs a token and no grant, a session's own credential included, and is
the same on every machine running one build.

| Method | Path | Does | Grant | Relays |
|---|---|---|---|---|
| `GET` | `/v1/health` | Build stamp, uptime, drivers, current event cursor | — ⚠️ | no |
| `GET` | `/v1/openapi.json` | The description of every route of the running build | none — authentication only | no |
| `GET` | `/v1/machines` | Known machines and whether they answered | — ⚠️ | always |
| `GET` | `/v1/whoami` | What the presented credential may do | none — authentication only | no |
| `GET` | `/v1/runtimes` | Drivers present (and enabled runtimes that are not usable, with why) and the capabilities they declare | — ⚠️ | always |
| `POST` | `/v1/machines/{machine}/runtimes/{runtime}/tool-servers/check` | Which named tool servers are available and reachable on a machine and runtime, without starting a session (#1040) | `read` | yes |
| `GET` | `/v1/sessions` | List sessions, filtered | — ⚠️ | `scope` |
| `GET` | `/v1/sessions/closed` | Sessions that ended within the retention window | — ⚠️ | `scope` |
| `GET` | `/v1/sessions/watch` | Long-poll the event feed | — ⚠️ | `scope` |
| `GET` | `/v1/events` | Same feed as SSE | — ⚠️ | `scope` |
| `POST` | `/v1/machines/{machine}/sessions` | Start a session | `create` (and `send` for `env` and the other fields its section lists) | yes |
| `GET` | `/v1/machines/{machine}/sessions/{id}` | Read one session | — ⚠️ | yes |
| `GET` | `…/{id}/environment` | What environment the process actually got | — ⚠️ | yes |
| `GET` | `…/{id}/turns` | What the session's agent wrote — assistant turns only | `send` | yes |
| `GET` | `…/{id}/record` | One session's record: what the person and the agent wrote and did (text, reasoning, tool calls with results, sub-task entries, summaries, images by reference) | `record` ⚠️ | yes |
| `GET` | `…/{id}/record/media/{ref}` | One image of that record, by the reference an `image` entry carries (the bytes, not JSON) | `record` ⚠️ | yes |
| `GET` | `…/{id}/sent` | What one session sent to other sessions: target, text, how each send ended and which message answered it | `record` ⚠️ | yes |
| `GET` | `…/{id}/composer` | The unsent text in the composer, with the digest `discard` accepts | `read` ⚠️ | yes |
| `POST` | `…/{id}/input` | Deliver text to the composer | `send` | yes |
| `POST` | `/v1/machines/{machine}/requests/{request}/input` | Answer a request a session sent, by its id | `send` (a session: only one it received) | yes |
| `GET` | `/v1/machines/{machine}/requests/{request}/final-message` | What the receiver of a request last wrote, once it stopped without replying | `send` (a session: only one it sent) | yes |
| `POST` | `/v1/machines/{machine}/requests/{request}/stop` | Tell the machine that sent a request that its receiver stopped (a peer's call) | `send` | — |
| `POST` | `/v1/mcp` | The list, send, reply and read-answer tools for a session, over MCP (loopback only) | a session's own credential | this machine only |
| `GET` | `/v1/machines/{machine}/input-audit` | Which principal sent which text (by hash) to which session, and when | `read` | this machine only |
| `GET` | `/v1/machines/{machine}/sessions/{id}/speaker` | Who typed the input the session is now acting on | `read` (a session: only its own) | this machine only |
| `POST` | `…/{id}/respond` | Answer a prompt the session is blocked on | `send` | yes |
| `POST` | `…/{id}/keys` | Deliver one raw key to the screen (incl. `BTab`: cycles the permission mode) | `keys` ⚠️ | yes |
| `POST` | `…/{id}/interrupt` | The equivalent of Ctrl-C | `interrupt` | yes |
| `POST` | `…/{id}/discard` | Clear unsent composer text without sending it | `discard` | yes |
| `POST` | `…/{id}/rename` | Change the session's name, and the runtime's own title if it keeps one (on the terminal runtime the id moves with it — see the section) | `rename` | yes |
| `POST` | `…/{id}/labels` | Set or delete caller-supplied labels | `label` | yes |
| `POST` | `…/{id}/remote-control` | Turn a running session's remote control on or off | `remote-control` ⚠️ | yes |
| `POST` | `…/{id}/sleep` | Set how long a running session's engine may stay idle before it stops, or `"never"` | `send` | yes |
| `POST` | `…/{id}/model` | Switch a running session's model, to a value the runtime advertises | `model` | yes |
| `POST` | `…/{id}/effort` | Switch a running session's effort level, to a value the runtime advertises | `effort` | yes |
| `POST` | `…/{id}/revive` | Bring a session a restart left `unknown` back, handing over the environment it was created with | `create` and `send` ⚠️ | yes |
| `DELETE` | `/v1/machines/{machine}/sessions/{id}` | Destroy the session | `close` | yes |
| `POST` · `GET` · `DELETE` | `/v1/runtimes/{runtime}/relaunch` · `…/relaunch/{id}` | Close and resume every session of a runtime, a few at a time · read the run · cancel what is not closed yet | `close` + `create` + `send` · `read` · `close` | this machine only |
| `GET` | `/v1/machine-list` | The owner-signed machine list this machine has in force, byte for byte | `read` | this machine only |
| `PUT` | `/v1/machine-list` | Hand this machine a newer signed machine list; it is written and put in force live | `push-list` | this machine only |
| `PUT` · `DELETE` | `/v1/runtimes/{runtime}/credentials/{provider}/api-key` | Link (store, or rotate) · unlink a provider API key for a runtime; the value is passed once and never readable back | `credentials` | this machine only |
| `POST` · `GET` · `PUT` · `DELETE` | `/v1/runtimes/{runtime}/credentials/{provider}/subscription/login` · `…/login/{id}` · `…/subscription` | Start the subscription sign-in (the address, and the code for a device flow, to show a person) · the machine's state or one attempt · answer an attempt with the code the person was given · sign out (on the terminal runtime this revokes the login, with `?confirmRevoke=true`) | `credentials` | this machine only |
| `GET` · `DELETE` | `/v1/runtimes/{runtime}/saved-credentials` · `…/{digest}` | List the token files saved on the machine that belong to no account, by digest · remove one (revokes nothing; `?force=true` for one `sessionEnv` still points at) | `credentials` | this machine only |
| `GET` | `/v1/runtimes/{runtime}/accounts` | The accounts this machine holds for a runtime: state, plan figures, sessions on each, which is the default | `read` | this machine only |
| `PUT` | `/v1/runtimes/{runtime}/accounts/default` | Name the default account; no running session is touched | `credentials` | this machine only |
| `POST` · `GET` · `PUT` | `/v1/runtimes/{runtime}/accounts/login` · `…/login/{id}` | Add an account through the runtime's own sign-in: start (the address to show a person) · where it stands · hand over the code. Listed only once proved; on the Codex runtime the person types a code instead, and the same address again adds a sign-in | `credentials` | this machine only |
| `DELETE` | `/v1/runtimes/{runtime}/accounts/{id}` | Remove an account from this machine: its stored sign-in and folder are deleted, nothing is revoked at the provider. Refused while a session is bound to it | `credentials` | this machine only |
| `GET` | `/v1/debug/pprof/` · `…/{name}` | Profile this service's own process (CPU, trace, heap, goroutines); off unless the machine's config switches it on | `debug` | this machine only |
| `GET` | `/v1/metrics` | Per-route and per-loop latency, per caller, over the last hour and the last day — JSON, or Prometheus text with `?format=prometheus` | `read` | this machine only |

⚠️ = the specification requires `read`; the implementation does not check it yet.

---

## Reads

### `GET /v1/health`

Liveness and identity. Returns `{epoch, cursor, startedAt, build,
maxInputBytes, labels, drivers, counters}`. `labels` is the bounds this machine
enforces on session labels, `{maxKeys, maxKeyBytes, maxValueBytes}`; a service
that omits it predates labels. The `build` is a version-control stamp: an unknown or
locally-modified build never compares equal to anything, so "we disagree" stays
distinguishable from "we are different vintages".

`build` fields: `known`, `revision` (a commit sha), `modified`, `time`, `go`,
and `version`.

**`quotaResume` says whether this service resumes cut-off sessions itself** (#623):
`{mode, runs}`, with `mode` `off` or `on` and `runs` the latest run per credential.
Another scheduler on the machine reads it to stand aside. See
[`POST …/quota/resume`](#post-v1runtimesruntimequotaresume-623).

**`needsRecreation` is what the last start left waiting for its callers** (#510). A
restart cannot relaunch a session whose create carried caller-supplied `env`, because the
values are never kept: the session is listed `unknown` — "needs re-creation" — until its
caller revives it (`POST …/{id}/revive`) or closes it. The key is a map from runtime id to
`{leftAtStart, stillWaiting}`:

```json
"needsRecreation": { "opencode": { "leftAtStart": 3, "stillWaiting": 2 } }
```

`leftAtStart` is how many sessions the start left that way, fixed until the next start;
`stillWaiting` is how many of those still are. A revive or a close takes one out of it, so it
falls towards `0`, and an entry at `stillWaiting: 0` stays (a monitor sees the cost was met,
rather than the key vanishing). It is a **count only** — no ids, names or variable names; the
listing (`status=unknown`) says which. A session that is `unknown` for another cause (its
relaunch failed, its context file is gone) is not counted: supplying the environment would not
bring it back. **The key is absent when the last start left nothing**, and for a runtime that
keeps no sessions across a restart. A build that predates #510 has no key either, so absence
means "none left" only once `build` says the service carries it.

**`stateBehind` is a state document that could not be saved** (#776). The service writes
session labels and the session history to its state directory, and reads them back at a
start. When a save fails, the request that caused it still succeeds, so this is where the
failure shows. The key is a map from document name (`labels`, `session-history`,
`session-states` — the last state of each live session, #993) to when
its saves began to fail:

```json
"stateBehind": { "session-history": { "since": "2026-05-04T11:20:07.5+09:00" } }
```

**Do not restart the service while the key is there** if you want what it holds: a restart
reads the last document that was written. Fix what the service log names (it says why, once,
when the failures start). The entry goes with the next save that succeeds, which happens
when what the document holds changes (the history also at a listing, five minutes after the
last try). The key is absent while nothing is behind.

**`build.version` is the release the running code descends from** — the output
of `git describe --tags` at the built commit, stamped at link time by
`scripts/deploy.sh` (#161). It is what a client checks to enforce a minimum
supported service version; `revision` cannot do that, because a sha is not
ordered.

| Value | Means |
|---|---|
| `"v0.1.0"` | built exactly at release `v0.1.0` |
| `"v0.1.0-2-g3ce7e27"` | two commits **after** `v0.1.0`, at commit `3ce7e27` |
| `"v0.1.0-2-g3ce7e27-dirty"` | as above, plus uncommitted changes (`modified: true`) |
| `null` | not stamped — a plain `go build`, or no release tag reachable |
| absent | the service predates this field |

Comparing against a floor `vX.Y.Z`: strip a trailing `-dirty`, then a
trailing `-<digits>-g<hex>` group; what remains is the release tag, compared as
semver. A stripped `-N-g<sha>` means "after that release", so it satisfies a
floor equal to its tag. Strip from the end rather than splitting on the first
`-`, so a pre-release tag (`v0.2.0-rc.1-3-gabc1234`) keeps its own hyphen. **`null` and absent are
"cannot verify", never "too old" and never "new enough"** — refuse with a message
saying the service did not report a version, which is a different problem to
solve than a version that is too low. A version never participates in build
equality: two builds at one clean revision are the same code whatever their
stamps say.

### `GET /v1/machines`

`{items: [{machine, self, status, observedAt, build, maxInputBytes,
maxInputBytesObservedAt, peer}], sources, complete}`. Always probes peers; there
is no `scope` here. A principal pinned to this machine (`"scope": "local"`, see
*Scope* under *Grants*) is answered with the `self` item alone and no peer is
probed.

An item's `observedAt` dates its `status` only. A peer's `build` and
`maxInputBytes` were learned by an earlier probe and say when:
`build.observedAt` and `maxInputBytesObservedAt` (this machine's clock; the time
of the read for `self`; absent when nothing was learned). **To check a rollout,
compare `build` and read `build.observedAt`**: an old build with a time from
before the restart has not been read again yet. A restarted peer is read again
when a run of failed calls ends, when the event stream reconnects, or on a call
more than 5 s after its health was last read, so polling this route shows the
new build within seconds. `?verify=1` alone is not the check: a probe that fails
leaves the old values, with their old times.

`peer` is this service's own standing on each machine:
`{listsMeBack, grantsToMe, source, observedAt?, auth}` — `auth` is `"key"` when
this service signs its requests to that machine and `"token"` when it presents a
bearer credential (#350; absent on the `self` item). Unlike the rest of the
standing it is a fact of this machine's own configuration, so it is present
even when `source` is `"assumed"`. `listsMeBack` is whether that machine lists
this one back, and what it grants the credential this machine presents there.
Read it before relying on a cross-machine write, instead of learning from a
`403`. `source: "assumed"` with `listsMeBack: null` means nobody could tell
(unreached, stale, an older build, or no per-peer credential) — not "not
listed". `observed` with `grantsToMe: []` is a real negative. The `self` item
reports `listsMeBack: true` and what this machine's own table grants the
credential it presents to peers. `?verify=1` re-probes every peer first.

### Signed requests and `POST /v1/peer-key` (#350)

A principal configured with a **public key** instead of a token authenticates by
signing each request:

```
Authorization: Muster-Sig v1 machine=<sender id>, ts=<unix seconds>, nonce=<random>, sig=<base64url ed25519>
Fleet-Content-Digest: sha256=<hex of the body>
```

The signature covers the method, the path and query, the body digest, the
receiving machine's id, the sender, the time, the nonce, and the relay-assertion
headers (`Fleet-On-Behalf-Of`, `-Human-Relay`, `-Remote-Control`,
`-Acting-Person`, `-Acting-Issuer`). A request is refused with `401
unauthorized` when the time is more than 60 seconds from the receiver's clock (the
message names both clocks), when the nonce has been used, when the body does not
match its digest, or when the signature does not verify — which also covers a
sender no principal lists and a request addressed to a different machine; those
read alike on purpose. Authorization is unchanged: the verified sender is a
principal with grants, like any other. A client does not normally build these;
peers do (`muster key`).

`POST /v1/peer-key` `{publicKey: "ed25519:…"}` replaces the key the *calling peer*
is verified with. It must itself be signed with that peer's **current** key. The
previous key stays acceptable for ten minutes and cannot rotate anything. It
needs a state directory (`unsupported` without one) and is refused for a bearer
token. `muster key rotate` is the client.

### `GET` and `PUT /v1/machine-list` (#352)

The owner-signed machine list ([`machine-list.md`](machine-list.md)) can be handed
from one machine to another. `GET` returns the list this machine has **in force**
(not the file on disk, which may be a candidate it refused) exactly as it was
signed, under the ordinary `read` grant: the list is signed, so serving it reveals
nothing a stronger grant would protect. `404` (`machine-list-none`) when a mode is
on and nothing is in force; `501` (`machine-list-off`) when this machine uses no list.

`PUT` takes the signed envelope as the body, byte for byte, at most 1 MiB, and
needs **`push-list`**, a grant of its own that nothing implies and that a signed
list cannot give. The caller's credential and grant are checked, and the size
bounded, **before the body is read**, signed callers included: a request signed
with a key is verified from its headers (the signature covers the digest the
sender claims) and the body is then checked against that digest before anything
acts on it. The list is taken only if it verifies against the signer pinned on
*this* machine and its `seq` is strictly higher than the highest this machine has
accepted; it is then written atomically and put in force through the same reload a
changed file gets, no restart. `200` returns `{fleet, seq, previousSeq, mode,
machines}` and means written **and** in force; every refusal changes nothing and
carries a `reason` (the list is in `machine-list.md`). Neither route is relayed:
there is no `{machine}` segment, they always mean the machine addressed. `muster
machine-list push` and `fetch` are the clients.


### `GET /v1/debug/pprof/` and `…/{name}` (#450)

Profile this service's own process — CPU (`profile`), execution `trace`, `heap`,
`allocs`, `goroutine`, `threadcreate` — without rebuilding it. The release build
needs no symbol file: a profile the service writes already names its functions.
Needs the **`debug`** grant, a grant of its own that nothing implies (not `read`,
not the legacy all-verbs flags — a machine with no principal table refuses every
request — and not a signed machine list), **and** the machine's config must set
`profilingEndpoint: true`; it is off by default and read at start. The grant is
checked first, so a caller without it learns nothing about the machine's
configuration; a holder on a machine that has not switched it on gets `501`
naming the switch.

```sh
curl -H "Authorization: Bearer $TOKEN" -o cpu.pb.gz "$BASE/v1/debug/pprof/profile?seconds=30"
go tool pprof -top cpu.pb.gz
```

`go tool pprof <url>` cannot send an `Authorization` header, so fetch the file
first. `seconds` is 1 to 120 (default 30 for `profile`, 1 for `trace`); a second
`profile` or `trace` while one runs is `409` (retryable). `GET /v1/debug/pprof/`
lists the names. Every request is audited as `verb=debug`, and a served one ends
with `took=` — for a timed profile, the length of the sample. The route has no
`{machine}` segment and is never relayed. Full contract:
[`spec/api-http.md`](spec/api-http.md) §3.1.2.

### `GET /v1/metrics` (#555)

Per-route and per-loop latency, per caller, over the last hour and the last
day. Needs the **`read`** grant. JSON by default; `?format=prometheus` (or
`Accept: text/plain`) gives Prometheus text. The route has no `{machine}`
segment and is never relayed: it reports the process that answered, and every
figure resets on a restart. The fields — rows, process stats, the engines'
memory, and how `p50`/`p95` are read — are defined in
[`metrics.md`](metrics.md), not repeated here. The pane passes of a runtime that
reads screens are also filed by who asked for them, each row carrying how many
screens were read (`panes`, #730).

### `GET /v1/whoami`

`{principal, machine, grants, source, scope, listsYou, session}` — what the credential you
presented may do. It needs authentication but **no grant**, not even `read`:
a credential holding nothing can still learn that it holds nothing, instead of
finding out one `403` at a time. It reports only your own credential, never
another principal.

`session` (`{machine, id}`) is present only when the credential is a session's
own (#637, [ADR 637](adr/637-a-session-holds-its-own-credential.md)): the
principal is `session:<machine>/<id>`, the credential may list, send and read
how its own held sends ended,
and `session` names the session it belongs to, with no `name`.

`?machine=` defaults to this machine, answered `source: "observed"` from its own
table. Naming a peer does **not** relay: it answers `source: "assumed"` with
`grants: []`, because this service cannot know what a peer grants. Ask that
machine directly. A relayed write needs a grant on both machines, and this
route can confirm only the first.

`scope` is how far the credential reaches (#395): `"local"` for a principal
pinned to this machine (see *Scope* under *Grants*), `"fleet"` for every other
principal and for a machine in single-token mode. It is present when the report
is about this machine and absent when it names a peer. A pinned principal that
names a peer is refused (`401`, `reason: "local-only"`) rather than given the
assumed answer.

`?peer=<id>` fills `listsYou`: `true` or `false` for whether `<id>` is in this
machine's peer roster. It is a question only a service asks. A service probing a
peer names itself there, and the answer becomes that peer's `listsMeBack` on
`GET /v1/machines`. `listsYou` is `null` when no `peer` was asked, when the
report is about another machine, or when the credential lacks `read`, because
`read` guards the roster. The key is always present on a build that has it; an
absent key means an older build, never "not listed".

### `GET /v1/runtimes`

`{items: [{machine, runtime, status, capabilities, models}], sources, complete}`. Consult
this before relying on a capability — a driver that cannot do something says so
here rather than failing at the call. A machine that runs several runtimes has one row
per runtime, a peer's included, in runtime-id order (#459).

**`models` lists the models a create on that runtime may name** (#400), so a
form can offer a picker instead of a free-text box. Every row has one:

```json
"models": { "source": "runtime", "readAt": "2026-11-04T09:00:00Z",
            "ids": ["deepseek/deepseek-flash", "deepseek/deepseek-v4-pro"],
            "efforts": { "deepseek/deepseek-flash": [],
                         "deepseek/deepseek-v4-pro": ["low", "high"] },
            "input": { "deepseek/deepseek-flash": ["text"],
                       "deepseek/deepseek-v4-pro": ["text", "image"] },
            "context": { "deepseek/deepseek-flash": 128000,
                         "deepseek/deepseek-v4-pro": 200000 },
            "labels": { "deepseek/deepseek-flash": "DeepSeek Flash",
                        "deepseek/deepseek-v4-pro": "DeepSeek V4 Pro" },
            "makers": { "deepseek/deepseek-flash": "deepseek",
                        "deepseek/deepseek-v4-pro": "deepseek" },
            "default": null }
```

- `source: "runtime"` — the runtime itself listed these when it was last asked.
  This is what the opencode runtime reports, and `ids` is exactly what a create
  on that machine would accept: the same read, and the same filter by the
  operator's provider policy, as the check a create runs — so it leaves out a
  model the machine does not permit even when the runtime offers it. The service
  reads the catalogue when it starts, at least every half day after that, and on every
  create, and keeps the last read in its state directory, so a restart or an update
  does not empty the list: a machine reports `source: "none"` only when nothing has
  ever been read there. The daily read makes the runtime fetch its model catalogue
  first, so the list is at most a day old while that works; `muster doctor` warns when
  it is more than two days old. The list can lag a change of credentials until the
  next read. `readAt` says when it was read. It is a hint for a picker: **the create is
  the authority**.
  An Agent Client Protocol runtime (#919) reports it too: the `model` option of a
  scratch session, opened after a start of the service, again until that works, anew
  when the list is half a day old (#1003), and anew after a create or a resume once
  the read is over an hour old. It is what a
  create that brings no `env` of its own, in a folder with no configuration of the
  agent's, is offered; either can change that, so a value outside the list may work.
  It has no `default`. Its `efforts` (#936) are read by choosing each model once on that
  scratch session, since the agent lists a model's levels only while it is chosen; the field
  is absent where no model has one. The kept list is dropped when the runtime's
  profile or binary changes, and emptied by a read that offers no model. A create
  may name an `effort` (#956), and it needs a `model` beside it (`invalid` without
  one). It is judged by this `efforts` entry before anything starts, so a level
  that only a working folder's own configuration adds is refused; where the model
  has no entry, the new session's own answer judges it. The level is set again at
  every start of the session's agent, and `capabilities.supportsPin.effort` is
  `true` once the read found a level on any model.
  The Codex runtime (#998) reports what its server's `model/list` gives, hidden
  models left out, with `default` and `efforts`. It reads the list on every create,
  once after a start of the service, again when the list is half a day old (#1003)
  and, on a machine where nothing was signed in at the start, on the server of the
  first sign-in. A read with no session takes a free
  signed-in home for a moment, sends no prompt, and gives way to a create, so it
  never makes one refused for want of a home. One that fails keeps the list there
  was and is logged once.
  Both lists are at most a day old (#1003). A read that fails keeps the list and is
  made again after an hour, so a list is older than a day only when the reads keep
  failing, or when a Codex runtime has had no free signed-in home to read on: it
  reads when one is free. An `acp` runtime that has read nothing since the service
  started goes on serving a stored list and tries at least every 10 minutes.
  `readAt` is always the list's true age.
- `"stored": true` — on a `source: "runtime"` list, the read is one an earlier run of
  the service made and this run has not replaced yet (#496); `readAt` is that read's
  time, not the restart's. Offer `ids` exactly as you would a fresh list. Absent
  means this run read it. The list is still filtered by the policy in force now.
- `source: "declared"` — the runtime has no catalogue to ask, so the operator's
  configuration (`models` in the config file, keyed by runtime id), or the
  aliases the runtime documents, name these. For Claude Code that is every alias
  its CLI documents (`default`, `best`, `fable`, `sonnet`, `opus`, `haiku`,
  `sonnet[1m]`, `opus[1m]` and `opusplan`), each with a display name in `labels`,
  unless an operator list replaced it. A value outside the list may still work.
  **A client must still accept a value outside the list whenever `source` is not
  `runtime`.**
- `source: "none"` — the runtime cannot say, or has not yet. `ids` is `[]`; keep
  free text. The set of sources is open: treat one you do not know as `none`.
- `default` is the model the runtime uses when a create names none, when that is
  known with certainty (one provider, and the runtime named its default); `null`
  otherwise.
- `efforts` names, per model, the reasoning-effort values that model takes
  (#657) — the values a create on that model may name in `effort`. A model
  listed with an **empty list** takes no effort, and a create naming one is
  refused `unsupported`; a model **absent** from `efforts`, or the whole field
  absent (a source other than `runtime`, or a read that carried none, such as
  the opencode 2.x catalogue), means the values are **not known**, and a create
  naming an effort on it proceeds unchecked.
- `input` names, per model, the input modalities that model takes (#665) — the
  kinds of attachment a task on it can carry, in the runtime's own spelling
  (`text`, `image`, …), in a fixed order the driver imposes (the wire reports
  them as an unordered object of booleans). A model **present** with a list takes
  those; a modality missing from it is a modality the model does not take. A
  model **absent** from `input`, or the whole field absent (a source other than
  `runtime`, or a read that carried none, such as the opencode 2.x catalogue),
  means the modalities are **not known** — never "takes no image". Whether an
  absent entry means "not named here" or "this driver never reads the fact at all
  is `reportsModelFacts` in `/v1/runtimes`.
- `context` names, per model, the largest input that model takes, in tokens
  (#665) — the model's own input budget (`limit.input`) where the runtime reports
  one, else its whole window (`limit.context`). A model **present** with a
  positive number takes an input at most that long. A model **absent** from
  `context`, or the whole field absent (a source other than `runtime`, or a read
  that carried none, such as the opencode 2.x catalogue), means the size is **not
  known** — never "unbounded". As with `input`, `reportsModelFacts` in
  `/v1/runtimes` says whether the driver reads it at all.
- `labels` (#536, #997) is an optional display name keyed by id, so a picker shows a
  readable name (`opus[1m]` as "Opus (1M context)") instead of the raw id. An
  id with no entry is its own name, and a client that does not know the key reads
  the same `ids`. The id, never the label, is what a create names. Every runtime
  fills it with the names it has itself.
- `makers` (#997) says who made each model, keyed by id, so a picker can group a
  long list. For opencode it is the provider, or the middle part of a
  `provider/maker/model` id (without a leading `~`); `openai` for Codex;
  `anthropic` for Claude Code; over the Agent Client Protocol it is present only
  where the id says. No entry means not known.
- A peer's row carries the list the peer reported when its capabilities were last
  read, with the peer's own `readAt`. It is `none` while those are unreached or
  stale, and for a peer on an older build. No request is made to build any of it.

**`grants` says where a provider sign-in this machine holds stands** (#451): a list of
`{provider, state, accessExpiresAt?, refreshedAt?, reason?}`, `state` being `ok`,
`signed-out`, `degraded` (a renewal is failing for a reason that is not the sign-in's
fault, and is being retried) or `revoked` (the provider refused the stored refresh token;
a person signs in again with `muster grant login`). The key is absent on a runtime with
no sign-in and on every peer's row, and absent never means "signed out". It carries no
credential. See `docs/install.md`, *A ChatGPT subscription for every opencode session*.

A grant also carries **`quota`** (#458) while the provider keeps refusing requests made with
it: `{state: "limited", since, observedAt, sessions?, message?}`. Every session on a
subscription shares one plan and its usage windows, so an exhausted window is one state of
the account, not a failed turn per session: the runtime keeps retrying a usage-limit
answer with a growing delay and records no failure, and each affected session just waits (`status: "working"`,
`lastTurn.retryable`). `quota` appears when a session on the subscription has been
refused repeatedly and is gone the moment none is. The cause is not parsed; `message`
is the provider's own wording. It does not change the grant's `state` (a limited plan is a
good sign-in), and sessions on an API key are not counted. `muster doctor` shows the same
thing as a warning on `runtime.opencode.grant`.

**`credentials` says which provider credentials this machine can give a session of
the runtime** (#497): a list of `{provider, kind, source, state, reason?, account?}`. `kind` is
`api-key` or `subscription`, `source` is `operator-env` (a `sessionEnv` entry supplies the
key) or `grant` (the stored sign-in; an `acp` runtime has `operator-env` rows only, #936), and `state` is `usable`, `signed-out`, `revoked` or
`degraded`, with a `reason` sentence for anything but `usable`. It is **names and states
only**: no key, token or file path, and the reason never names a path. (An engine-store row
also carries `account`, below: the email and plan of the machine's own sign-in, which is what
a client needs to tell two accounts apart.) The service is the
party that starts the runtime and holds its keys, so a client asks here instead of running
the runtime's own `auth list` from its own `PATH`, and checks a choice (a model, a
provider) against it when it creates a session. It is answered with no request to the
runtime, so it is the same with the runtime's program on no `PATH`. The provider policy
applies as it does to `grants`: a provider the machine does not allow has no row, and a
sign-in does not allow it. The key is absent where nobody reported (an `unavailable` row,
a peer's row on a build that predates it, a terminal runtime driven by a replacement command builder) and **absent never means none held**; `state` and
`source` are open sets, so treat a state you do not know as not usable. `grants` stays as
it is. See `docs/spec/api-http.md`.

**`planLimits` on each `credentials` row says how much of the subscription plan is used**
(#532): `{available: true, windows: [{window, usedPercent, resetsAt}], fetchedAt}`, or
`{available: false, reason}`. `window` is `"5h"`, `"weekly"` or `"<model>-<window>"` and is
an open set (render one you do not know); `usedPercent` is 0–100; `resetsAt` is ISO-8601 UTC.
It is per credential, not per session, and every row has it, so a missing figure never reads
as zero: an API key says it has no plan, a sign-in that is out says so, and a provider that
cannot be read says so. **Your GET never triggers a read**: the service refreshes the figures
every five minutes on its own and the listing returns the last one, so check `fetchedAt` for
age. The figures of the `grant` row come from the ChatGPT sign-in the service already holds;
nothing secret leaves the service. **The terminal runtime has one row per account the machine
has been signed in to — `provider: "anthropic"`, `kind: "subscription"`, `source: "engine-store"`,
each naming its `account: {email, plan}` — and its figures are opt-in (#577):** the engine
reports the plan's windows only to its status line command, so they exist only for a session that
was started with `statusLinePlanLimits` (below). A login switch keeps both accounts: each session
holds its figures under the account they were recorded under, so the account that is gone keeps
its own row rather than merging into the new one (#632). An account folder's sign-in is a row
too, once a session on it has reported (#793), and the account list carries the same
`planLimits` on each account. `plan` is the engine's own name for the
plan (`"pro"`, `"max"`, `"ultra"`, `"max_5x"`, `"max_20x"`, …) and is always present, null when it
names none; a bare `max` means the engine named no rate-limit tier. The row of the sign-in that is
current is always present,
saying `{available: false, reason}` when it has no figures of its own. With nobody opted in the
row says `{available: false, reason}` and the reason names the opt-in. The rows are the machine's own
sign-in and its account folders: sessions that were handed a token do not speak for either. **A status line
redraw is not a reading** (#772): the engine redraws it with the figures of the session's last
answer, so a session's figures are taken only when a new answer is seen, and each window comes from
the session that read it last, not the one that redrew last. A session adds no figure until its
first answer after a start, a cleared conversation or a login switch (up to the second answer after
a switch). A window whose reset time has passed is left out until the engine reports it again, and
`fetchedAt` is the newest read time used, so compare it against now to tell which rows are current.
**The Codex runtime has one row per account too** (#905; `provider: "openai"`): its sessions are told the
figures as they work, so they need no opt-in and move only while one works.
See `docs/spec/api-http.md`.

**`packageCachePolicy` says which default package-cache seeds reach the runtime** (#499): a list of
`{seed, managers, allowFullCopy, appliesTo?, enforceable}`, one per rule of the machine's `createPolicy`
that sets a `packageCache` and whose scope names this runtime or none, **in the order they are tried**.
A create that is confined and names no package cache starts from a private copy of the first matching
rule's `seed`; `enforceable` says whether **this runtime can start a session from it now**, and a rule
that is not is not applied (the create runs without the cache, never refused for it). The key is absent
where no rule reaches the runtime, which means a create gets a cache only when it names one. The
operator's declaration, so restart-only. See `docs/install.md`, *What a create may be given*.

**`sandboxPolicy` says which of the operator's sandbox rules reach the runtime** (#438): a list of
`{mode, appliesTo?, readPaths, writePaths, network, enforceable}`, one per rule of the machine's
`createPolicy` that sets a `sandbox` and whose scope names this runtime or none, **in the order they
are tried** (the first that matches a create decides). `mode` is `default` (given to a create that names
no `sandbox`, which may keep its own) or `required` (every create runs under this profile or a narrower one);
treat a mode you do not know as `required`. `appliesTo` is `{agents?}` and is absent for a rule
that applies to every create on the runtime; whether one applies to a given create is that create's agent
(by `agent`, or an `agentSpec`'s name). `readPaths` and `writePaths` are the grants in
addition to the working directory and the session's own directory, `network` is `open` or `closed`, and
`enforceable` says whether **this runtime can enforce the profile now**: a `required` rule that is not is
a create refused `501` `unsupported` (`reason: "sandbox-required"`), and a `default` that is not is not
applied. The key is absent where no rule reaches the runtime (and on a build that predates it), which
means a create is confined only when it asks to be; a peer's row carries what that peer reports, and an
`unavailable` row has none. It is the operator's declaration, so it is restart-only: the list does not
change while the service runs. See `docs/install.md`, *What a create may be given*.

**Link and unlink a runtime's credentials** (#498) over `/v1/runtimes/{runtime}/credentials/{provider}/…`,
behind the **`credentials`** grant, which nothing implies (not `read`, not the legacy
all-verbs flags, not what `muster service install` enrols, and a signed machine list that
names it is refused whole). `PUT …/api-key` with `{"value": "…"}` stores an API key owner-only
in the service's state and supplies it to the next sessions; the response is the
`credentials` row it now shows (`source: "linked"`), and **the value is never logged,
echoed or readable back**. `DELETE …/api-key` unlinks it. `POST …/subscription/login`
starts the subscription sign-in and answers the address to show a person — with the code
too for a device flow, and with `needsCode: true` and no code for the terminal runtime
(#617), whose own sign-in runs in the **sessions' own context** so what it stores is what
its sessions use; `PUT …/subscription/login/{id}` then carries the code the person was
given back. `GET …/subscription/login/{id}` polls one attempt (`pending`, `proving`,
`approved`, `expired`, `failed`), and `GET …/subscription/login` (no id) reads the
machine's state (`signed-out`, `shadowed`, `proving`, `approved`, `failed`) without
waiting for the throwaway proof run an approval needs. A code is never logged, echoed or
readable back. `DELETE …/subscription` signs out. A variable the operator declared in
`sessionEnv` is refused with 409 (the config decides), a provider the machine's policy
does not permit with 400 (a credential makes a provider usable, never allowed), and a
runtime whose keys the service cannot write with 501. Local to the machine:
never relayed. See `docs/spec/api-http.md` §3.1.3.

**Signing the terminal runtime out revokes the login** (#628), on every machine it was issued
to. `DELETE …/anthropic/subscription` therefore takes `?confirmRevoke=true`, and
`&account=<id>` where the machine holds several accounts. It answers which account and kind of
login it signed out, and `state: "signed-out"` only after a new session in that context was
refused. No running session is moved or closed. **Saved token files** that belong to no
account are listed with `GET …/saved-credentials` and removed with
`DELETE …/saved-credentials/{digest}`, by digest and never by value; removing one revokes
nothing.

A runtime the operator enabled is listed **even when it has no working driver**
(#297). Its row has `status: "unavailable"`, a `cause` (`not-installed`,
`not-executable`, `probe-timeout`, `probe-failed`, `start-failed` or
`unsupported-version` — an open set, so treat one you do not know as
"unavailable, reason unstated") and a `reason` sentence; its `capabilities` are
the unconfirmed floor
(`source: "assumed"`) and describe nothing the runtime can do. A row with **no**
`status` comes from a build that predates the field and is available.
`probe-timeout` is retried in the background until the runtime answers, and the
row then becomes `available` with no restart; every other cause waits for
somebody to change something. A create naming such a runtime answers
`reason: "runtime-unavailable"` — 504 and `retryable: true` while it is being
retried, 501 otherwise — and not the 404 an id nobody enabled gets.

A **registered** runtime whose binary is a version outside the range its driver
supports (#667) is listed the same way, with `cause: "unsupported-version"` and
a reason naming the version found and the versions supported. The verdict is
keyed to the binary file, so a binary replaced under a running service is judged
again and the next create is refused the same way; a version that could not be
read is not refused, and that create still reaches the driver's own typed start
failure. The range is one variable in the driver, and `muster doctor`'s
`runtime.opencode.version` row reports the same answer.

**`available` means a session can start, not only that a driver answers**
(#342). The terminal runtime needs its multiplexer to register, and the agent
program each session runs is a separate thing on the machine. When that program
is not found — resolved the way a session starts it, through the login shell the
service wraps sessions in, not the service's own `PATH` — the runtime's row is
`unavailable` with `cause: "not-installed"` and a `reason` naming the program
(never a path), listed after the rows that work, and a create on it answers
`501` `unsupported` with `reason: "runtime-unavailable"` and `retryable: false`
instead of a `201` for a session that is gone at once. Nothing is remembered:
install the program and the row is `available` again within seconds, with no
restart. A check that could not be made (the shell would not start, the probe
timed out) leaves the row `available`; `muster doctor` reports it as row
`runtime.agent-program`.

The same runtime is not hidden elsewhere (#300). `GET /v1/health`'s `drivers`
lists it with the same `status`, `cause` and `reason`. While it is being
retried, `GET /v1/sessions` adds a `degraded` source for this machine whose
`error` names the runtime — its sessions are not in `items` yet — and
`complete` is `false` until it registers. A runtime that is not retried (not
installed, say) adds no such source.

A machine lists only the drivers registered **there**. On Windows that is the
`opencode` runtime and nothing else: there is no interactive-terminal driver
(ADR 303), so no terminal-runtime row exists — **absent**, not `unavailable`, since
nothing enabled it and nothing could. A Windows machine with no runtime enabled
lists none, and a peer's rows appear under the peer's own machine id. The
`opencode` row there carries no `sandbox` entry: the sandbox is not enforceable
on Windows, so a create asking for one is refused `unsupported`.

`capabilities.deliveryModules` (#185) lists the optional external delivery
modules this machine enabled — `name`, `status` (`starting`, `available`,
`unavailable` or `disabled`), a `reason` when it is not available, the module's
`protocol`, `version`, `platform` and `peerCheck`, and per-lane state counts.
It is **absent** when none is enabled, which is the ordinary state, not a fault.

`capabilities.serverContext` (#336) is present on a macOS host's terminal runtime
only: `service` is this service's launchd session (`Background` is the only safe
one), `server` the running session server's (`pid`, `context`), and `warning` is
set when either is not `Background`. A server already in the desktop (`Aqua`)
context warns even when the service is fine, since the service cannot change an
existing server's context. A create that would have to *start* the server from
any context but `Background` is refused `501`, `retryable: false`, `reason:
"unsafe_server_context"`; `FLEET_TMUX_ALLOW_DESKTOP_SERVER=1` is the explicit
override.

`capabilities.switch` (#526) — `{ "model": { "values": [...] }, "effort": { "values": [...] } }` —
lists, per runtime, the values `POST …/model` and `POST …/effort` accept on a
running session; see those verbs.

`capabilities.remoteControl` (#269) — `{ "toggle": true, "off": true }` — is
declared only by a runtime that can turn a **running** session's remote control
on through `POST …/remote-control`; today that is the Claude Code runtime, and the
key is absent for every other. `off: false` would mean it can turn it on but has
no way to turn it off, and `enabled:false` is then refused `unsupported`. Read
this before offering the control. Like every capability it comes with `source`:
an unreached peer reports it `assumed` and absent, which says nobody has
answered, not that the peer cannot.

**What a client that shows a session and lets a person type into it needs
(#379, #441, #444).** Six capabilities (and `revives`, below, which a supervisor reads rather than a person), each per runtime, each **absent when not declared**:

| `capabilities.…` | declared yes | declared no |
|---|---|---|
| `readsTurns` | `true`: `GET …/turns` reads this runtime's turns (a given session can still be `404` retryable or `409`) | `false`: every call is `501` |
| `readsRecord` | `true`: `GET …/record` reads this runtime's record (a given session can still be `404` retryable or `409`). It does not say this machine serves the route: an operator's switch answers `501` with the reason `record-off` whatever a runtime can do | `false`: every call is `501` |
| `recordFormat` | a number (muster #444): the `format` of the pages this runtime's record is read in, today `1`. Present exactly when `readsRecord` is `true`, so a client that holds the formats it can render knows before it reads | absent for a runtime that cannot read a record: there is no format to name |
| `reportsConversation` | `true`: the driver looks, so `conversation` is an answer when it arrives | `false`: `conversation` will never be set |
| `respond` | `{"kinds": ["tool-permission"], "unclassified": false}`: `…/respond` answers a prompt whose `kind` is listed, or one with no `kind` when `unclassified` is `true` | `{"kinds": [], "unclassified": false}` |
| `revives` | `true` (muster #427): `POST …/revive` can bring back a session a restart left `unknown` for want of its caller's environment (a given session can still be `409` `not-revivable`) | `false`: every call is `501` |
| `relaunches` | `true` (muster #714): `POST …/relaunch` can close this runtime's sessions and resume their conversations | `false`, or absent: every start is `501` |
| `permissionModeChange` | `{"live": true, "via": "keys"}`: a running session's mode changes through `POST …/keys` `BTab`, read back in `state.permissionMode` | `{"live": false}`: the mode is fixed at create; choose it from `createPermissionModes` |

**`supportsAgentSpec`** (#509) is declared the same way: `true` means the runtime translates a
portable agent definition (`agentSpec`, create above), `false` means every create carrying one is `501`
with `reason: "agent-spec-unsupported"` — except one whose definition names a plugin, which carries no
reason (below) — and absent means not declared (an older peer, or one not reached). The terminal
runtime, `opencode` and `codex` declare `true` where they can (the terminal runtime needs a state directory
and its default command builder; opencode not in shared mode); `acp` declares `false`.

**`agentSpecParts`** (#631) says which of a definition's optional parts that runtime translates:
`{"commands": bool, "mcpServers": bool, "plugins": bool}`. A create that uses a part declared `false`
is `501` `unsupported`, naming the part, before anything is started. It carries
`reason: "agent-spec-unsupported"` only when the definition names no plugin: **no refusal of a
definition that names a plugin carries that reason**, whichever part or runtime refused it, and none
advises leaving something out, because the session would then start without its plugin.
**Absent means a build that predates the parts**, and such a build does not refuse a part: it ignores
the field and starts the session without it. So send a part only where it is declared `true`.
`opencode` (not in shared mode) declares `commands`, `mcpServers` and `plugins` on both runtime lines
(their shape differs by line, docs/install.md); `codex` declares `commands` and `mcpServers` (#910,
#1038); the terminal runtime declares all three `false`.

The terminal runtime, with its record root configured, declares all four yes
(`respond` lists every kind and `unclassified: true`; `permissionModeChange` is
`keys`). `opencode` declares `readsTurns`, `readsRecord` and `reportsConversation` yes, `respond`
`["tool-permission"]` with `unclassified: true` (its own structured question, muster #812),
`permissionModeChange: {"live": false}`, and `revives` yes when it has a state directory. An `acp` runtime
declares `readsTurns`, `readsRecord` and `reportsConversation` yes (muster #895), `respond`
`["tool-permission"]` with `unclassified: false`, `permissionModeChange: {"live": false}` and
`revives` yes. `codex` declares `readsTurns`,
`readsRecord` and `reportsConversation` yes (muster #931). Every runtime that
reads a record declares `recordFormat: 1`; the test runtime declares `readsRecord: false` and no
format.

These are per **runtime**, not per session: nothing differs between the sessions of one runtime
on one machine, so the session object carries no `readsRecord` of its own (muster #444). A
session that cannot be read right now says so where it always did (`404` retryable while its
record is not identified, `409` for a parked or replaced one). The day a session's process is
not the one its runtime describes, a per-session value arrives on the session with the same
rule: absent means "as its runtime says".

**Absent is not `false`.** A peer on a build from before these fields sends none
of them, and a missing key means *nobody said* — offer nothing on it, and do not
read it as "cannot". A `false` is the runtime saying it cannot. `kinds` and `via`
are open sets: compare strings, and ignore a value you do not know.

**Outside the API, `muster run-default -- <command>`** (muster #985) starts a command of the caller's
own on the terminal runtime's default account, on the machine it runs on. It is a subcommand, not a
route: it reads the state directory and calls nothing. See
[client-guide.md](client-guide.md#running-a-command-on-the-default-account-without-a-session).

### `POST /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check`

Ask which of the tool servers an agent definition names are available on a
machine and runtime, and whether they can be reached, **without starting a
session** (muster #1040). It needs only the **`read`** grant, like
`POST /v1/posture/dry-run`: it starts nothing, changes nothing, and the caller
picks no address. On a peer, the peer judges the relaying machine by the
`read` grant it gives it; a `401` from the peer reads `machine-refused`.

Body:

```json
{ "agentSpec": { "name": "reviewer", "access": "ask",
                 "mcpServers": ["docs", "search", "wiki", "cards"] },
  "permissionMode": "…", "posture": {}, "sandbox": {} }
```

Only `agentSpec.name` and a non-empty `agentSpec.mcpServers` are required. A
client may send its whole definition; after the same request checks a create
runs, the service keeps `name`, `access`, `mcpServers` and `plugins` and drops
the rest before judging or relaying, so no prompt, instructions, knowledge or
model crosses to a peer. A misspelt `permissionMode`, a bad `sandbox` or
`posture`, the mutually exclusive combinations a create refuses, and a bad
definition are each a `400` with the **create's own message**. On Codex a
`sandbox` is required: without one the create refuses the session, so every row
reads `create-refused`. An empty object is enough, unless the request's `access`
or `posture`, or the machine's own policy, already brings a sandbox. An unknown
field — `marker`, `sleepAfter`, `handler` included — is a `400`, and the body
is limited to 1 MiB (`413`).

Answer:

```json
{ "machine": "m", "runtime": "opencode", "checkedAt": "2026-12-31T10:00:00Z",
  "servers": [
    { "name": "docs",   "available": {"state": "yes"},
      "reachable": {"state": "yes", "evidence": "answered", "checkedAt": "…"} },
    { "name": "search", "available": {"state": "yes"},
      "reachable": {"state": "no", "reason": "cannot-connect", "checkedAt": "…"} },
    { "name": "wiki",   "available": {"state": "no", "reason": "not-configured"},
      "reachable": {"state": "not-known", "reason": "not-available"} },
    { "name": "cards",  "available": {"state": "no", "reason": "outside-selector"},
      "reachable": {"state": "not-known", "reason": "not-available"} } ] }
```

- One row per requested name, in request order, and every requested name gets a
  row.
- `state` is `yes`, `no` or `not-known`. It is a string, so **not known can
  never be read as `false`**: the runtime could not tell, the machine did not
  answer, or the check ran out of time.
- `reason` is present unless the state is `yes`. It is a fixed code; no
  credential, URL, command, header or error text appears in an answer.
- `evidence` is present only on `reachable: yes`: `answered` (a remote server
  answered a request) or `program-found` (a local server's program exists as a
  regular executable file; it was not started).
- The top-level `checkedAt` is how old the answer is, and is **absent when the
  owning machine did not answer** (any `machine-*` reason). A `reachable`
  judgement may carry its own `checkedAt`: a remote result may be served from a
  30-second cache.
- `not-available` is the reachability of a server whose `available` is `no`:
  there is nothing to reach. A row whose `available` is `not-known` never
  carries a `reachable` answer that knows more; `reachable` then repeats the
  same not-known reason.

| Field | State | Reasons |
|---|---|---|
| `available` | `no` | `not-configured`, `outside-selector`, `runtime-takes-none` |
| `available` | `not-known` | `runtime-unavailable`, `runtime-cannot-tell`, `create-refused`, the four `machine-*` codes |
| `reachable` | `no` | `cannot-connect`, `server-unavailable`, `program-missing`, `program-not-executable`, `credential-missing`, `network-closed` |
| `reachable` | `not-known` | `not-available`, `timed-out`, `unclear-answer`, `check-not-made`, `credential-depends-on-folder`, any `available` not-known reason |
| either | any | `other`: a peer sent a reason this build does not know |

The `machine-*` codes are `machine-unreachable`, `machine-predates-check`,
`machine-refused` and `machine-answer-unusable`.

**Matching a create.** The create stays the authority. The service builds the
session a create would build for this request — the operator's `createPolicy`
access rule, `posture` lowering, and sandbox policy — and runs the runtime's
own decision:

- `not-configured`: the machine's operator has defined no such server.
- `outside-selector`: the server exists, but its `appliesTo` selector does not
  include this session.
- `runtime-takes-none`: the runtime does not translate `agentSpec.mcpServers`
  (or another part the definition uses) — the create is certain to refuse.
- `runtime-cannot-tell`: the runtime declares that it translates definitions,
  but this build cannot check tool servers for it.
- `runtime-unavailable`: the runtime is enabled but down, starting or retrying.
- `create-refused`: the request would be refused at create (its posture,
  sandbox policy, a missing plugin, a name the runtime will not accept, and so
  on). The check starts nothing, so it reports `not-known` rather than copying
  the refusal's text.

For a runtime that takes the definition, **availability is judged on every
request**, with `not-configured`, `outside-selector` and policy refusals as
above. **Reachability**:

- A **local** server is looked at, never started: `yes` with `evidence:
  "program-found"` says only that its program exists as a regular executable
  file (`program-missing` or `program-not-executable` say it does not).
- A **remote** server gets one `GET` to its configured URL, **without
  credentials**. `server-unavailable` covers 502/503/504; `cannot-connect`
  covers a refused connection, no route, an unknown name or the network being
  down; `timed-out` covers a timeout (never a negative answer — late is never
  `no`); `unclear-answer` covers a redirect (not followed), a 404/407/408/410 or
  other 5xx, and TLS/HTTP failures. A `401` means the server is up and reads
  `yes` with `evidence: "answered"`. Redirects are not followed and TLS
  verification stays on.
- `credential-missing` means a referenced `{env:…}` value is not supplied to
  this session; no request is made. `credential-depends-on-folder` means only a
  `sessionEnv` entry scoped by a folder could supply it, and `cwd` is not part
  of this check (accepting one would let a `read` caller learn which folders
  exist).
- `network-closed` means the session's sandbox would close the network (from
  the request or the operator's policy), so a remote server cannot be reached.
- `check-not-made` means the check could not be made now: a proxy variable in
  the session's `sessionEnv` (the check has no proxy, as sessions do not inherit
  one), no free slot, or a cached result that is too old to serve.
- `not-available` is the reachability of a server whose availability is `no`
  (for example `not-configured`): there is nothing to reach.
- `other` is any reason this build does not know, which only a newer peer can
  send; its state is still trustworthy.

Remote results are cached per server name for 30 seconds. One check is in
flight per server and at most four run at once; a check may run for 10 seconds
on its own context, and the request waits for the shorter of 5 seconds and 90%
of its deadline. A result that arrives after the request stopped waiting serves
the next ask. `Shutdown` cancels checks in flight. **A check sends no
credential, logs no URL or value, and names no server the caller did not
name.**

**Peers.** When the runtime resolves to a peer, the relay forwards only the
trimmed request. The peer's answer is read with a 64 KiB limit and rebuilt:
machine, runtime and names come from the request; states and evidence must be
in the closed sets and times must parse; an unknown reason with a valid state
becomes `other`; a missing, repeated or contradictory row, an oversized or
malformed body, or any other error is `machine-answer-unusable`. A peer that
does not answer at all (connection failure, deadline, marked down) is
`machine-unreachable`; a peer whose build predates this route is
`machine-predates-check`; a peer that refuses the relaying machine's credential
is `machine-refused`; and a peer's `404` that is not a missing route is this
service's own `404` (`not_found`, `"unknown runtime"`). A relayed call's default
deadline is 3 seconds.

**What the check does not promise.** It covers the named servers only. A
create can still fail for another reason: a server the operator's selector
gives the session that it cannot be given; a named server on Codex with a
short credential or a program outside the session's folders; a definition
named like a built-in or operator agent (`plan`, `build`); a plugin that is not
configured; **under a required sandbox policy, `knowledge.home` outside the
allowed folders** (the check drops `knowledge`); or any refusal unrelated to
tool servers. A local program that exists but exits at once, or cannot run
inside the session's sandbox, reads `program-found` (and `yes`): only the
create sees that. A host that silently drops packets always reads `timed-out`,
never `no`. A kept host answer can be old: a host that stopped confining since
it was last looked at reads as before until a create looks again, and
`GET /v1/runtimes` has the same property. **On Codex, reachability is not
measured at all**: `reachable` reads `not-known` with `runtime-cannot-tell`
(or `not-available` when `available` is `no`), because Codex makes no
start-less probe of its servers.

### `GET /v1/sessions`

Filters: `status`, `agent`, `cwdPrefix`, `label`, `machine`, and `scope`.

`machine=<name>` keeps one machine's sessions **and does not read the others**:
a peer you did not name is not asked, so it is not in `sources` either. Naming
this machine asks no peer at all. A machine this read cannot reach is `404`
(including a peer under `scope=local`).

`detail=summary` is the lean list: no `evidence` sentences and no `attach`
argv, every other field as in the full row (`detail=full`, the default). Measured
on a live list, that is about 40% off the body.

`detail=list` leaves out everything `summary` does and `state.usage.lastTurn`
(the last completed turn's spend). The usage totals, `credential`, `source`,
`asOf` and `context` stay, and so does `state.lastTurn` (how the last turn
ended). A service that predates the value answers it `400`; fall back to
`summary`.

In both lean shapes the usage totals, `state.sandbox` and the conversation,
identity and delivery records are the weight that remains, and
`GET …/sessions/{id}` keeps the whole record. The three shapes (`full`,
`summary`, `list`) have their own `ETag`.

`label=key:value` keeps sessions carrying that exact pair; repeat it and every
pair must match. It is the answer to "is any machine already working on X" —
put X in a label at create and ask for it here, instead of encoding it in the
name. A peer too old to apply the filter shows up in `sources` as `degraded`
with no items, so the list is `complete: false` rather than silently wrong.

Returns `{items, sources, complete, feed?}`.

> **You must read `sources` and `complete`.** A fleet list where one machine did
> not answer is still a `200`. `complete: false` means the list is partial, and
> `sources` says which machine failed you. Treating a partial list as the whole
> fleet is how a session gets declared gone when its machine was merely
> unreachable.

`feed: {cursor, epoch}` appears **only** once something is subscribed to the
feed. Its absence is the service telling you that you are doing the sequence
backwards — see *Events* below.

### `GET /v1/sessions/closed`

Parameters: `since` (RFC 3339; keeps records that closed at or after it),
`before` and `limit` (below) and `scope`. Returns `{items, sources, complete}` of
closed-session records, newest first (#179).

**Read the latest records first, then page back (#482).** Without `limit`, a
read returns every record in the retention window — on a busy fleet that is
thousands of rows and seconds. `limit=200` returns the newest 200. To get the
next page, send `before=<closedAt of the last row>` (the value exactly as the
response printed it, fractional seconds included) with the same `limit`:
`before` keeps records that closed **strictly before** it, so no record is
read twice. A page with fewer than `limit` rows is the last one. A page never
splits records that closed at the same instant, so it can hold more than
`limit` rows — send the same `before` regardless. A call without either
parameter is answered as it always was; a fleet read behaves the same across
peers, including a peer too old to apply them (slower, not different).

The answer to "which sessions ran here in the last N days, and when did each
end" — without keeping your own copy of session state. Each machine keeps one
record per ended session for `closedRetentionDays` (config file, default 14),
across restarts. A record carries the live record's metadata as last seen —
`machine`, `id`, `name`, `runtime`, `cwd`, `startedAt`, `conversation` when it
was known — plus:

- `closedBy: "close"` — closed through this service; `closedAt` is exact.
- `closedBy: "absent"` — the session ended on its own and was found missing by
  the next complete read (a live event stream, a listing, or the service's own
  start-up read). The end lies after `lastSeenAt` and no later than `closedAt`;
  read the two together, never `closedAt` alone as the moment it died.
- `closedBy: "exit"` — a driver capable of it captured the session's own
  process exit before removing the session, in the same pass (#235);
  `closedAt` is exact, like `"close"`. The record carries `exit: {status, at,
  screenPath}`: `status` is the process's own exit status, `at` is when it was
  captured, and `screenPath` names a file on THAT machine holding the pane's
  last lines — never the text itself, which is never served over this API.
  `exit` is absent for every other `closedBy`.
- `usage` (#485) — what the session had spent when it ended, as its runtime
  reported it: `input`, `output`, `cacheRead`, `cacheWrite`, `reasoning` and `cost`
  when the runtime reports them, `credential`, the `provider` and `model` of the
  newest request, `source` and `asOf`. An absent sum is not reported, never zero
  (#891). The same sum over every request that
  `usage` on a live session carries, read once more at the end and kept, because
  the runtime's own record goes with the session's directory. Its start and end
  are the record's `startedAt` and `closedAt`. Absent means no figure was read,
  never zero — and it is also on `session.closed` as `finalUsage`.

**What it was doing, and how it came to end (#993).** Three more fields, for a
client that offers to bring ended sessions back. The service judges nothing:
which sessions are worth resuming is yours to decide.

- `lastState: {status, at}` — the status the service last read, and when. A
  session cut off in a turn reads `working`, one at a question
  `waiting_input`, an idle one `idle`. `waiting_input` also covers text typed
  and not sent. The state is read at least about once a minute on each local
  runtime, so `at` can be that much older than the end, and older still on a
  runtime that could not be read. `unknown` and `dead` never replace a status
  that was read.
- `foundAtStart` — `true` when the end was learned from the service's own
  start-up read, as after a reboot: a session it held from before it started
  and never saw alive since. `false` otherwise.
- `closedFor: {kind, id?, issuer?, machine?, reason?}` — only for
  `closedBy: "close"`: who asked, with the fields and kinds of `openedBy`
  ([below](#who-opened-a-session-openedby-parent)), and the `reason` the close
  was given. The service's own closer reads `{kind: "service", id: "muster",
  reason: "done" | "idle-lease"}`; a paced relaunch reads whoever started the
  run, with `reason: "relaunch"`.

**Each is absent when it is not known**, on a record written before the field,
and from a peer that predates it. Absent never means idle, `false` or "a
person". All three are also on `session.closed`, from the machine that owns the
session.

**Giving a reason.** `DELETE …/sessions/{id}?reason=finished` takes a label for
why: one line, at most 200 bytes, no control characters. A longer or malformed
one, or two of them, is `400` and nothing is closed. It is a label and not
content: it is kept with the record and written to the audit line as
`closeReason`. A peer that predates it closes the session and keeps no reason.

A rename is not an end. A peer on a build that predates the route shows up in
`sources` as `degraded`, so a fleet read is `complete: false` rather than
claiming that machine closed nothing. Content is never included.

### `GET /v1/machines/{machine}/sessions/{id}`

One session, in full. See *The session object*.

### `GET /v1/machines/{machine}/sessions/{id}/environment`

What environment variables and `PATH` the session's process actually received —
names only, never values. `{known: false}` is an ordinary `200`, not an error. An
`acp` session (#936) answers from what the newest start of its agent was given; one
started by an earlier build reads `known: false` until its agent is started again.
This exists because a session that inherits the wrong `PATH` fails in a way
nothing else in the API can explain.

### Acting person (`Fleet-Acting-Person`, `Fleet-Acting-Issuer`)

A client that signs people in authenticates as one principal, so the audit can
say which client sent a request and never which person asked. Any mutating
request may therefore carry two headers:

| Header | Meaning |
|---|---|
| `Fleet-Acting-Person` | an opaque id, meaningful only to its issuer |
| `Fleet-Acting-Issuer` | the id of whatever minted it (an identity provider, a deployment) |

Both are required together, at most 128 bytes each, valid UTF-8 with no control
characters; anything else is dropped. Reads ignore them.

**Trust.** The claim is honoured only when the principal that authenticated
holds the **`acting-person`** grant (its own grant, denied by default, not part
of the legacy all-verbs flags). Across a relay the entering machine checks its
caller and forwards the claim; the owning machine honours it only if the
relaying machine is one of its configured peers **and** holds `acting-person`
there. A claim that fails either check is dropped, the call still proceeds, and
the drop is recorded (`personDropped` in the input audit, an `audit:` line in the
log). A machine with no principal table drops every claim: a shared token names
no one.

**It is attribution, never authorization.** The call is allowed or refused by
the authenticated principal's verb grants alone. Naming a person widens nothing
and narrows nothing; a client keeps its own permissions for its own people.

**One opt-in: a listed person's input is the user's own turn (#524).** A client
that serves a signed-in person and scripts through one credential cannot hold
`human-relay`: every script holding its secret would then pass as the person.
Name the persons instead:

```json
{ "name": "second-ui", "token": "…", "grants": ["read", "send", "acting-person"],
  "humanRelayFor": ["<person>@<issuer>"] }
```

An `input` from that principal whose acting-person claim was honoured and names a
listed person arrives with no `[from: …]` line, as the user's own turn, and its
audit row reads `humanRelay: true` with `person`. Everything else from the same
principal stays labelled: another person, no person, a dropped claim. Across a
relay the entering machine's list decides and the owning machine honours it only
from a configured peer that holds `acting-person` there. The principal must hold
`acting-person` or no entry can match; `muster doctor` (row
`principals.human-relay-for`) warns when it does not. The key is read on a config
reload, no restart.

### Who opened a session (`openedBy`, `parent`)

Every session and closed record says who opened it and from which session, from
what the service verified about the create (muster #612). No field of the body
sets them.

```json
"openedBy": { "kind": "person", "id": "u-1", "issuer": "idp" },
"parent":   { "machine": "machine-a", "id": "lead", "startedAt": "..." }
```

| `openedBy.kind` | when | also carries |
|---|---|---|
| `person` | an honoured acting person (above) | `id`, `issuer` |
| `session` | an honoured acting session, with no person | `id`, `machine` |
| `service`, `channel` | the calling principal is configured with that `kind` | `id` (its name), `machine` |
| `unknown` | none of the above | nothing |

To say which session it acts from, a host holding `acting-person` sends
`Fleet-Acting-Session: v=<base64url>` of
`{"machine":"…","id":"…","startedAt":"…"}` (`startedAt` optional). Set a
principal's kind in the config, `"kind": "service"` or `"channel"`; see
`docs/install.md`. A session's own credential reads only the `kind` of a person, or of a kind it
does not know.

**A session that opens another one can prove it** (muster #914). With
`sessionCredentials` on, a create may carry `Fleet-Session-Proof: <token>`, the
calling session's own credential (the content of the file
`MUSTER_SESSION_TOKEN_FILE` names), **beside** the normal bearer. The new session
then records `parent` (this machine, that session's id, and its `startedAt` once
the service knows it) and, unless a person was honoured, `openedBy.kind:
"session"`. No grant is needed and none is given: the bearer alone decides whether
the create is allowed.

A proof is dropped, with an `audit:` line saying why, when it is unknown here, its
session has ended, it is malformed or repeated, or the call was relayed. A proof
and an `acting-session` claim that name different sessions record neither. The
create goes on either way, and **an answer with no `parent` means none was
recorded**. For a create on a peer (`…/machines/{peer}/sessions`), send the proof
to your own machine's service: it checks it and forwards only the session. The
peer records that session when it grants your machine `acting-person`; a peer that
does not, or that is older than `parent`, creates the session without one. Never
send the token to another machine. With `sessionCredentials` off the header is not
read. `docs/install.md` shows how to send it without putting the value on a
command line.

`model` and `effort` on the same records are what was asked through this service
(the create, then each confirmed switch); `modelObserved` is what the runtime
was last seen to run.

### Retiring the vouched paths (`humanRelay`)

A grant, a `humanRelayFor` list and a peer's `Fleet-Human-Relay` assertion are all
a client saying that a person is there. A deploy that ships signed proofs can
decide that none of them is enough. A per-machine mode in the config file does
that:

```json
{ "humanRelay": "proof-only",
  "humanProof": { "trust": ["/etc/muster/human-proof-keys.json"] } }
```

The two values are `"grant"` (the default, and what an absent key means: today's
behaviour) and `"proof-only"`; anything else is refused at start. `"proof-only"`
retires the `human-relay` grant, every `humanRelayFor` entry, a trusted peer's
`Fleet-Human-Relay` assertion (both `1` and `person`) and the shared-token relay
of a machine with no principal table. Only a valid `Fleet-Human-Proof` then makes
an input the user's own turn. An input without one is delivered labelled, never
dropped, and its audit row reads `humanRelay: false` with no `via`.

It narrows the human-relay fact only. Verb grants are unchanged, and the
`remote-control` grant still unlocks `/rc` and `/remote-control` through `input`.
`"proof-only"` with no `humanProof` block is refused at start: nothing would
verify, so every input would be labelled and only the session-management slash
commands (`/rename`, `/rc`, `/remote-control`, the last two also needing
`remote-control`) would still be delivered. The mode is read at start, so
changing it needs a restart. The doctor's `humanRelay` row says which mode is on
and names the principals whose grant or list is still live (`"grant"`) or now
inert (`"proof-only"`).

The migration it supports is: ship clients that forward a proof, check the input
audit shows `via: "proof"` for the calls that should be unlabelled, set
`"proof-only"`, then drop the grants and the lists.

### Signed human proof (`Fleet-Human-Proof`)

A grant or a list says which *client* may pass an input off as a person's own;
it cannot say that a person is there. A **signed human proof** can: an identity
service on the machine mints a short-lived proof for a person with a live
sign-in, and this machine checks it itself, offline, against the key list its
operator trusts. The proof, not the client, decides (#565).

`input` (and so `/rc` and `/remote-control` through it, and every slash command),
and a create's initial `prompt` (muster #743), may carry one header:

```
Fleet-Human-Proof: <base64url(claims JSON)>.<base64url(Ed25519 signature over the first part as sent)>
```

The claims are the issuer's contract: `v` = 1, `typ` = `"human-proof"`, `iss` (the
fingerprint of the signing key, `SHA256:` and the base64 of the SHA-256 of its raw
32 bytes), `person`, `app`, `sid`, `aud`, `target`, `verb`, `bodyHash`, `iat`,
`exp` (milliseconds, `0 < exp - iat <= 60000`) and `id`. Unknown claims are
ignored. The checks run in this order and the first failure wins: shape; type;
issuer in the trust list; signature under that key alone; `aud` equals **this
machine's id**; `target` equals the session in the path — for a create, which has
no session id yet, `target` is the request's `Idempotency-Key`;
`verb` is `input`, or `create` for a create; `bodyHash` is `sha256:` and the hex
SHA-256 of the exact text bytes (for a create, the exact `prompt` bytes); lifetime; the
window, with 5000 ms of skew; and the `id` has not been used. The codes are
`human-proof-malformed`, `-type-wrong`, `-issuer-unknown`, `-signature-invalid`,
`-audience-mismatch`, `-target-mismatch`, `-verb-mismatch`, `-body-mismatch`,
`-lifetime-invalid`, `-not-yet-valid`, `-expired` and `-replayed`; a seen-id
cache with no room left refuses with `human-proof-replay-cache-full` rather than
forget an id. The codes are recorded and never echoed to the caller.

**Trust.** `humanProof.trust` in the config file is a list of absolute paths of key
lists, `{"v": 1, "keys": [{"alg": "ed25519", "publicKey": "<base64url SPKI>"}]}`.
Each file is re-read whenever it changes, so rotating a key is an edit of the file;
a file that is missing, unreadable or empty trusts nothing from it, and with no
`humanProof` block no proof verifies. Which files are listed is read at start (a
reload that changes it says a restart is needed). `muster doctor` has one row per
file (`humanProof.<n>`): `fail` when it cannot be read, `warn` when it holds no
usable key.

`muster human-proof trust <absolute path>` adds a file to the list, `untrust
<path>` removes one, and `list` prints each file with the number of keys it
holds (muster #742; see `docs/install.md`, *Trusting the key list of a sign-in
service*). It is a local command; no HTTP route changes what is trusted.

**A valid proof** makes the call the user's own turn: an `input` is delivered
with no `[from: …]` line and slash commands allowed, and its audit row reads
`humanRelay: true`, `person` (the proof's person), `issuer` (the key's fingerprint)
and `via: "proof"`. A create is the same judgement for its initial `prompt`
(muster #743): the prompt is recorded under the new session's id as the user's own
turn (`via: "proof"`, with `person` and `issuer`), though its delivered text is
unchanged — a create's prompt carries no `[from: …]` line in any case. The proof
is good for that one call, once.

**A missing or invalid proof** changes nothing but the label: the input is
delivered **labelled**, as one from a client without a grant, never dropped, and
its audit row carries `proofRefused: <code>`. A create with a missing or invalid
proof is never failed for it — the prompt is delivered exactly as it is without a
proof (muster #743), and the audit row carries `proofRefused: <code>`. A proof never widens or narrows a
principal's verb grants, and a principal that holds `human-relay` (or a listed
person, #524) is still a human relay when its proof is wrong — unless the machine
is in `"proof-only"` mode (above), where those paths are retired and only a valid
proof makes the input human.

**Across a relay** the entering machine forwards the header unchanged and does not
judge it (its audience is the owner's id); the owning machine runs every check
itself against its own trust list and its own id. This holds for a create's proof
as for an input's (muster #743): the machine that will own the session judges it.
The header is covered by the peer
signature (see the spec, §6). Until the owning machine is built with this header it
ignores it and the input arrives labelled, the safe direction. A peer old enough to
verify signed relays but not to know `Fleet-Human-Proof` refuses the whole relayed
create (its signed relays reject the unknown header, `401`); a peer that knows the
header but predates the create rule verifies it and ignores it on a create. The
owning machine is the caller's to know, so this is the one place "a proof never
fails a create" can be broken by a machine the caller does not control.

### Naming the person in the delivered text (`[person: …]`, #604)

A valid proof makes the input the user's own turn, and a turn from a machine two
people share then reads exactly like a turn from one person's. Where more than one
person holds sessions on a machine, the host can say who each proven turn is from,
and the delivered text carries it as a first line in the same normalised one-line
form as `[from: …]`:

```
[person: Ada Lovelace]
deploy the release
```

The line is built from a host-supplied people file, not from the proof: the proof
names a person id, and the file says what that id is called. `humanProof.people` in
the config file is the absolute path of

```json
{ "v": 1, "count": 2,
  "people": [ { "id": "<proof person id>", "name": "Display Name" } ] }
```

`count` is how many people hold sessions on this machine. **The line is added only
when `count` is greater than one**; with one person, or no file, or a `count` of
one, the delivered text is exactly as before. A proven person whose id is not
listed, or whose name renders to nothing, reads `[person: unidentified]` — the
turn is still the user's own, it is only unnamed. `[from: …]` wins: a labelled
send is never also given a person line, and the person line is added after the
runtime-syntax guard, so a slash command reaches the runtime as typed and is never
prefixed. The guard treats any text that opens with a `/` as a command — including
a message that opens with a path such as `/etc/hosts` — so such a message also
arrives with no line.

The file is re-read whenever it changes; a file that is missing or malformed
leaves the last good content in force, so turns are still named from it. `count`
is one only until the first good read of the service's life, when nothing is
named. The display name is normalised as the name on the
`[from: …]` line is (see `Fleet-From`, above): every opening or closing bracket
except the round ones is dropped, and so are `<` and `>`. The proof's
person id never appears in the delivered text; it stays in the audit row
(`person`). `muster doctor` has one row (`humanProof.people`): `warn` when the file
cannot be read, says more than one person yet names none, names people while
`count` is one, or holds names that would not tell two turns apart.

**What this does and does not cover.** The line names a proven `input` on the
terminal runtime. Text that reaches the agent without a service-written label by
any other route is unchanged, and this feature does not close it: a create's
`prompt` (`deliverInitialPrompt` sends it itself, in every mode), free text through
`respond`, the second runtime's driver (no composer: it writes `[from: …]`,
numbered `[from #<number>: …]` when the message records a request, and still no
`[person: …]` line), and anything typed straight into the terminal. A **proven**
create (muster #743, above) is recorded as the user's own turn and carries `via:
"proof"`, `person` and `issuer` in the audit, but its delivered `prompt` still
gets no `[person: …]` line — the line names a proven `input` only. A `[person:
…]` line is only as strong as the paths it arrives by; `humanRelay:
"proof-only"` retires the client-vouched routes to a labelled `input`, not the
routes above.

### `GET /v1/machines/{machine}/input-audit`

Parameters: at least one of `session`, `sha256` (64 lowercase hex: the sha256 of
the message text) or `since` (RFC 3339); optionally `until`, `principal` and
`limit` (default 200, at most 1000). Machine-local: `{machine}` must be the
machine you are talking to. Needs `read` (#330).

The answer to "was this prompt typed by a person, or sent by another agent
through `input`?" — a question the session's own transcript cannot answer, since
it marks every user turn the same way. Every `input` that reaches a driver
leaves one record — and so does a create that carries a `prompt` (muster #743),
under the id of the session it made: `id`, `at`, `principal` (who authenticated; a relayed call
reads `<asserted principal> via <peer>`), `machine`, `session`, `sha256` and
`bytes` of the text exactly as sent (never the text), `humanRelay`, `route`,
`direction` and `outcome`, and — when the caller named the person it acted
for — `person` or `personDropped` (below). For a create, `outcome` is the
initial prompt's own delivery: what the driver reported when the session was
created, replaced by what became of the prompt if that was settled later (muster
#751). On the terminal runtime it reads `pending` until the prompt is delivered —
it can wait at a dialog — then the delivery's outcome, and `unknown` if the
service restarts first. On `opencode` it is `queued` once the runtime accepts the
prompt, `refused` when the runtime refused it or was handed nothing, and
`unknown` when it did not answer, or when the session was ended while the runtime
still had the prompt; a failure the runtime answered after reading the text stays
`error`. And — because a create has no
session id yet — a proof it carries names `verb: "create"` and targets the
request's `Idempotency-Key`, not a session. A create's record is written before
its prompt is handed to the driver and completed with the new session's id once
the driver answers, so a create that fails after the handover still leaves an
`error` record — the same two-phase rule an `input` follows. An
`Idempotency-Key` replay hands nothing over: it leaves no record of its own, on
either machine of a relay.

A create that failed or timed out after it may have delivered keeps its record —
the text's hash, its own judged proof, outcome `error` or `unknown`, and no
session id. A later replay links it to the session only when the driver names
that very call as the one whose prompt the session was handed: a replay alone
says which session the key has, not which call's text reached it, and a missing
session id is better than a session wrongly recorded as proven. So a record is
never linked when its call delivered nothing, when its prompt is already known to
be `refused`, or
when the session was adopted (below, *Idempotency*): an adopted create types no
prompt, and on the terminal runtime the record of the call that started it then
reads `refused`. A query by `session` does not find an unlinked record; query by
the text's `sha256`. A retry made while the prompt is still in flight can link
its record; if the runtime then refuses the prompt, that record reads `refused`
with the session. A repeat that asked the runtime for nothing (it answered
`create-outcome-unknown` before any new start, or gave up waiting for the first
call) leaves no record either, and does not use up the first create's decision.
One case keeps a record: a call that asked for nothing but holds the key's first
record (a first call that was overtaken and only waited). That record stays,
with outcome `error`.

A proof is judged before the driver answers, so a valid one is spent even when
the call turns out to be a replay. The exception to "a spent proof is refused" is
a person's own retry: a create with the same text and the same proof header as
the key's first, which itself delivers, takes the first create's decision. Not
after the key has been seen to have a session, not after a restart of the
service, and not once the header has expired.

- **`person`** (#349) is the human the caller said it acted for, `<id>@<issuer>`,
  recorded only when the claim was honoured (see *Acting person*). Read it with
  `principal`: a person is as trustworthy as the principal that vouched for
  them, and the pair reads `<person> · <principal> via <peer>` in the service's
  audit log. It is attribution only; it never changes what the call was allowed
  to do.
- **`personDropped`** is set when a claim was made and not honoured, and says
  why, with the claim as made. `person` is then empty. A dropped claim is
  recorded rather than ignored, so a client that thinks it attributed a call can
  find out it did not.
- **`via`**, **`issuer`**, **`proofRefused`** (#565, #566, #743): `via` names the path
  that made the call a human relay — `"proof"` (a signed human proof verified on
  this machine), `"grant"` (the caller holds `human-relay`), `"list"` (its honoured
  person is in its `humanRelayFor`) or `"peer"` (a trusted peer asserted it). It is
  empty when the call was labelled. With `"proof"`, `person` is the proof's person
  (the bare id it signed) and `issuer` the fingerprint of the key that signed it.
  `proofRefused` is the first check a proof that was sent failed (see *Signed human
  proof*); the call was delivered labelled. A create's prompt record carries the
  same fields (muster #743). A create's prompt is never labelled, so a refused
  proof there labels nothing; it can only leave a prompt that begins with `/`
  refused, as with no proof at all (muster #951).
- **`humanRelay`** is the fact the service itself computed: the caller holds the
  `human-relay` grant, its honoured person is in its `humanRelayFor`, a configured
  peer asserted it, or a signed human proof verified here. `via` says which.
  `true` means the message was delivered with no `[from: …]` label, as a person's
  own words — on a machine whose host has said more than one person holds its
  sessions, a proven turn also carries a first line `[person: …]` (*Naming the
  person*, above), so read the audit's `person` for the id and do not take an
  absent label as an absent person; `false` means it was labelled as an agent's —
  except on a create, whose initial prompt is never labelled however it was sent,
  so `false` there says only that no human path was found, not that the text is
  an agent's. Nothing the caller sends can set
  it, and under `"proof-only"` only the proof path is left.
- **`direction`**: `local` (this machine owns the session), `relayed-out` (this
  machine forwarded the call to a peer), `relayed-in` (a configured peer
  forwarded it here), `released` (#588: the service delivered a deferred send
  it had held; the record repeats the original call's facts) or `finished`
  (#589: the service submitted its own stranded delivery with no request behind
  it, so the record has no principal and no text hash). A relayed call is recorded on both machines; ask the
  machine it entered for the original principal. A relayed **create** is recorded
  as a relayed `input` is (muster #751): the entry machine writes its record
  before forwarding the call and completes it with the answer, and the owner
  tells it when the call was a replay — nothing is recorded then — and which of
  its own records delivered the session's prompt. As for an `input`, the entry
  machine records what the answer said: a terminal-runtime prompt still `pending`
  in the answer is settled only on the owner, so ask the owner what became of it.
  An owner built before this says none of that: the entry machine records the
  session against a create only when it had no record for the key, adds nothing
  when the key's first record there has a session, and otherwise keeps a repeat's
  record with outcome `unknown` and no session. An entry machine built before
  it records as it did then.
- **`holdId`** (#588) is on the record of a call answered `deferred`, and on the
  record the service writes when it releases that hold (`direction: "released"`,
  with the outcome the delivery got), so a held send reads `deferred` → `queued`.
  Both carry the same facts about who sent the text.
- **`outcome`** is the receipt's (`submitted`, `queued`, `pending`, `refused`,
  `unknown`, `stalled`, `deferred`, …), `error` when the driver failed after the
  call was attempted (the text may
  have arrived), or `unknown` when the driver gave no outcome the service could
  read — a call the process died in the middle of, or a create's opening prompt
  the driver has not settled (see the create case above).
  A request refused for its own shape (empty text, unknown field) never reached
  a driver and leaves no record.

Read `coveredFrom` before trusting an empty answer: it is the earliest instant
for which this machine's record is complete (when recording began, the
retention cut, or a lost write). A window that starts before it cannot prove
that nobody sent a text. `truncated` means more records matched than `limit`;
the newest are returned. `durable: false` means the machine has no state
directory and the records go with the process.

Records are kept for `inputAuditRetentionDays` (config file, default 14), up to
100000 of them, in `input-audit.jsonl` in the state directory. A read never
returns one older than that; its line stays in the file until the file is next
rewritten, usually within an hour of use (muster #752). The log is
written before the driver is asked to deliver and completed after, so a crash
mid-delivery leaves an `unknown` record rather than none. A create that carried a
`prompt` is written the same way — before its prompt is handed to the driver
(the key's first create under an id derived from its `Idempotency-Key`), and completed with the new
session's id and the prompt's own delivery, at the answer or when it settles
(muster #743, #751) — so a create that fails after the handover still leaves an
`error` record; a replay of a spent key adds no record. The session is
recorded under the id the caller used; a query uses the same id.

The `sha256` is of the text as the caller sent it. On the `opencode` runtime a
labelled message's turn begins with its `[from: …]` line (muster #638), so a
hash of that turn's text no longer matches the record's.

### `GET /v1/machines/{machine}/sessions/{id}/speaker`

Who typed the input the session is now acting on (muster #605). A tool that does
something for "the person at the session" asks here, instead of trusting a name
written in the text.

```json
{"person": "u-42", "issuer": "<key fingerprint>", "inputId": "<input-audit id>", "at": "2026-01-01T10:00:00Z"}
```

```json
{"person": null}
```

A name is given only for an input that carried a valid human proof (§3.3 of the
spec). `person: null` means no name can be given: the last input carried no
proof, or the service cannot tell whose text the session is acting on. It is
never a way to say "could not look": no such session is `404`, and a session that
could not be read is an error.

- **Who may ask:** the session's own credential, for its own session only
  (another session's id is `401`, reason `session-credential`), and a principal
  with `read`. Ask the machine that owns the session: another machine's name in
  the path is `400 invalid`.
- **It changes as the text goes in.** While a send is being written it already
  answers that send's person, or `null` when the writers disagree. A send that
  is refused, or held and not yet released, changes nothing. A held send that is
  released counts as its own sender's.
- **`null` after:** a send with no proof; an answer to another session's request;
  text staged with `submit: false`; a send whose fate is `unknown` when it was
  another person's; two writes that overlapped from different senders; a text the
  service or the driver wrote on its own (a stranded delivery it finishes, a
  message `codex` writes once more, a resume after a usage limit), even when that
  text was the named person's.

**What it cannot see.** Read these before acting on a name:

- Text typed at the session's terminal does not pass through the service, so the
  last name stays.
- `keys` with Enter submits whatever is in the composer and changes no name.
- A send made while a turn is running takes over at once, although the session
  may still be working on the earlier text.
- A send with `turn: "next"` changes no name: it starts no turn, and is read
  inside one that something else starts.
- A send answered `unknown` can still reach the session after a later sender's.

The name follows a rename and survives a restart of the service. It ends with
its session: a new session under the same id answers `null`.

### `GET /v1/machines/{machine}/sessions/{id}/turns`

What the session's own agent wrote — **assistant turns only**, oldest first:
`{"turns": [{"at", "text"}], "next": "<cursor>"}`. This is the narrow place the API
returns content a session produced — the wider `…/record` route has its own grant —
and it is narrow on purpose: tool calls and
results, file contents, the messages a human or another session sent in, system
and hook output and reasoning are never in it, and a turn that cannot be
classified with certainty is left out. It carries no `status` or `result` — a turn
is what the agent said, not the service vouching for it; whether the session
finished is `state`. Not to be confused with `state.turns`, the liveness count.

| Query | |
|---|---|
| `since` | A `next` from an earlier page. Omit it for the most recent `limit` turns. |
| `rest` | A `rest` from a cut turn (#1019): read the next chunk of that same turn. Not with `since` or `limit`. |
| `limit` | 1–100, default 20. Over 100 is refused, not clamped. |
| `startedAt` | The `startedAt` you saw. A session replaced since you looked is `409` instead of someone else's words. |

`next` is returned even when `turns` is empty, so a poller always has a place to
resume; call again until it stops moving. A poller that keeps `next` and sends it as
`since` sees each turn once and `turns: []` in between — that is the right answer,
not a loss; the same session read without `since` returns its turns again. A cursor from another conversation (a
`/clear`, a relaunch) is `409` — read without `since` to start again. So is a read of a
**parked** `opencode` session (#421): its message says it is parked, and reading
without `since` does not help — send it input to start it again, then read. A session
whose `opencode` process has exited (it reads `dead`, and its `evidence` says how it
ended and for how long it was up) is `409` with that fact, never an empty page. A session
whose conversation record cannot be identified yet is `404` with `retryable`,
which is not the same as an agent that has said nothing (`200`, `turns: []`).
A turn over 64 KiB is cut and marked `"truncated": true`; the same turn also carries an
opaque `"rest"` cursor when the runtime can continue it (#1019). Send that cursor back as
`rest` (without `since` or `limit`) to read the next chunk: the answer holds only that turn,
with `"offset"` set to the UTF-8 byte offset where its `text` begins and another `rest`
while more follows. Concatenating the chunks' `text` in order gives the whole turn.
One limit stays, on the terminal runtime: a turn whose record line — the runtime's whole
entry, JSON included — is over 1 MiB is not served at all, not even cut. It is missing
from the page, so there is no `truncated` and no `rest` to follow.
A continuation is not a page: `"next"` is present and empty (`""`) and there is no
`pending`. A rewritten or replaced turn, a cursor of another conversation and an unknown
cursor are refused (`409` for a changed place, `400` for a malformed cursor; read the
turns again for a fresh page). An older peer that does not know `rest` ignores it and
answers its newest page; the relaying machine checks for exactly one continuation turn
with a positive `offset` and refuses any other answer as `501 unsupported`, so an old
path never passes off a fresh page as the rest of the turn.

**Which runtimes answer, and what a turn is on each (muster #369).** The terminal
runtime, `opencode`, `codex` and `acp` do; any other is `501`. A turn is one assistant entry of
the runtime's own record: a line holding the agent's text on the terminal runtime,
one assistant *message* on `opencode`, one finished agent message on `codex` (muster #931;
its plan is in the record and is no turn). On `opencode` a prompt that uses a tool is
answered by two messages (one per model round), so it yields two turns — the same
two the terminal runtime returns — and the last one is the final report. A message
the runtime is still writing is not in the page: it appears, whole, on a later
read, and `next` does not move past it meanwhile. A session whose last turn was cut
off shows nothing past it until its next turn; `state.lastTurn` says it was cut
off. `pending` is terminal-runtime only (there is no screen to read it from), and
`since` on `opencode` is `409` when the message it names has been deleted or
reverted, as well as when it was issued for another session. Read
`capabilities.readsTurns` in `/v1/runtimes` to know whether a runtime answers
before offering the control (#379).

**`pending` — the text above an open prompt (muster #266).** A message that holds
prose and then an open question is written to the record only once the question
is answered, so while the dialog is up `turns` holds neither. When a prompt is
open and its question dialog is on screen, the page also carries
`"pending": {"observedAt", "text", "source": "screen", "nonce", "truncated"?}`:
the agent's own prose drawn directly above the dialog, read off the screen.

- **Same boundary as `turns`, read from a different place.** Only the contiguous
  block of the agent's own text immediately above the dialog's opening rule. A
  block holding a tool call, tool output, an inbound message, a status line or
  anything else not tied to the agent's own writing is left out whole — `pending`
  fails to absent, never to a guess. A screen the classifier cannot read, a
  prompt with no tabbed header (a tool-permission dialog) and an unnumbered or
  preview-pane menu carry none, and that is not an error.
- **`nonce` is the prompt's own** (`state.prompt.nonce`): tie the text to the
  card it explains, and drop it when the nonce changes. It is absent from the
  page — the field is omitted, not `null` — the moment the prompt resolves, and
  the real turn then arrives through `turns`. Replace it with that turn; never
  merge the two.
- **It is the screen's text, not the record's.** One line per screen row, the
  runtime's indentation removed, so a paragraph the pane wrapped is several lines
  and the recorded turn can differ in its line breaks. `observedAt` is when this
  service read the screen — the runtime wrote no timestamp for text it has not
  recorded, which is why it is not called `at`.
- **`truncated: true`** says the block is not the whole of it: its head ran above
  the captured window (what is visible is returned) or it was cut at 64 KiB.
- A peer built before this field simply omits it.

Needs the `send` grant under a principal table (the one `input` and `respond`
use; there is no separate grant) and not `relay` for a peer target. Each read is
audited — who, which session, how many turns *that page* held (`turns=`), whether
a `pending` entry left (`pending=0|1`), whether the read carried a cursor
(`from=tail|cursor|rest`), for one that did and was answered whether the cursor moved
(`moved=0|1`), and how long it took (`took=<ms>`) — never the text and never the
cursor. `turns=` is the size of the page, not of the conversation: a poller that
sends `since` is told only what is new, so a run of `turns=0 from=cursor moved=0`
lines is a session that has said nothing since, not turns that were lost. A read
without `since` (`from=tail`) returns the most recent turns the record holds again,
however often it is made. **The text is
whatever the agent chose to write**: an agent that echoes a secret into its own
prose has put it where this route can return it. Reason it is allowed, and what
it costs: `docs/adr/258-assistant-turns-read.md`.

### `GET /v1/machines/{machine}/sessions/{id}/record`

One session's **record**, oldest first: what was said in the conversation, by both
sides, in the kinds the runtime's reader admits. `{"messages": [...], "next": "<cursor>", "format": 1}`
(muster #441; `docs/adr/441-a-sessions-full-record-is-read-under-its-own-grant.md`).
It sits beside `turns` and is a different thing from it: `turns` is the agent's own
prose as bare `{at, text}`, on `send`; this is the whole conversation, on its own
grant, **`record`**, which nothing implies and nobody holds by default.

**The record shows what the runtime recorded, in its order** (muster #811). This holds for
the runtimes whose record is the runtime's own, the terminal runtime and `opencode`. The
service does not add or move a message it sent: if the runtime never writes it, the record
has no `user` entry for it, and if the runtime writes it after its reply, it reads after the
reply. So a missing entry does not mean the message was not sent. Go by the send's receipt for
that.

| Query | |
|---|---|
| `since` | A `next` from an earlier page of **this route**. Omit it for the most recent `limit` entries. A `turns` cursor is not accepted here (`400`), and this one is not accepted there. |
| `before` | A `prev` from an earlier page: read the `limit` entries **before** it (muster #529). Not combinable with `since` (`400`); a `next` is not accepted here and a `prev` is not accepted as `since`. |
| `limit` | 1–100, default 20. Over 100 is refused, not clamped. |
| `startedAt` | The `startedAt` you saw. A session replaced since you looked is `409` instead of someone else's record. |

**Reading back.** Open on the newest page (no `since`), then follow `prev` while `hasOlder` is
true: `GET …/record?before=<prev>`. A page read this way carries its own `hasOlder` and `prev`, so
the walk ends on a page that says `hasOlder: false` — that page reaches the first entry the
machine still holds, which is how you show that earlier entries are gone. `hasOlder: true` can
lead to an empty page, which then says false. A backward page has `next: ""`; keep the `next` of
the page you follow the record forward from. A page read with `since` has neither key. A
newest page that has no `hasOlder` key is from a machine that cannot page backward; do not offer
the control. A tool message is served once, complete, so a page behind it never carries the same
`tool.id` again.

**A poll that finds nothing new is cheap** (muster #558). There is no separate "unchanged"
parameter or answer: the cursor is the validator. A read with `since` from a session that
produced nothing new is answered `{"messages": [], "next": …}` as it always was, and a driver
that knows the record cannot have moved may give that answer without reading the record. The
`opencode` runtime does so while an event stream is attached to its server and nothing has
announced a change, a write has not been made, and the last read of the same cursor is under
30 s old; with no stream attached it reads every time. A peer's read forwards `since`, so it
gets the same answer from the machine that owns the record. The answer is the same page either
way, so a client can tell no difference except in time (`record.driver-read` on `GET /v1/metrics`).

One message is `{"at", "kind", "role", "text"?, "tool"?, "parent"?, "model"?, "media"?, "error"?, "truncated"?, "sender"?, "labelLine"?}`:

| Key | |
|---|---|
| `at` | The runtime's own time on the entry. |
| `kind` | `text` · `reasoning` · `tool` · `image` · `summary` · `system`. **Skip a kind you do not know**: later work adds kinds under the same `format`. |
| `role` | `user` or `assistant`. |
| `text` | For `text`, `reasoning`, `summary` and `system`. |
| `tool` | `{id, name, input, result, status, fileExisted}`: a call and its result, paired by exact id. `status` is `running`, `completed` or `error`. `fileExisted` is on a completed file write only: `true` it replaced a file, `false` it created one, absent not reported (say neither; the `opencode` runtime sets it, muster #530). **A `tool` message whose `tool.id` you already hold replaces it** — see below. |
| `parent` | The id of the tool call that started the delegated sub-task this entry was made inside; absent for a top-level entry. |
| `model` | The model that wrote an assistant entry, when the record says. |
| `media` | A reference for an `image`, read through `GET …/record/media/{ref}`; image bytes are never inline. Opaque. |
| `error` | For a `system` entry that is the runtime's own refusal: its category, e.g. `rate_limit` or `authentication_failed`, with the runtime's text in `text`. Absent on every other entry. |
| `resetsAt` | On a `rate_limit` refusal: when its words say the limit lifts (muster #623). Absent when they name no time the service can read. |
| `truncated` | `true` when a field was cut at 64 KiB (for a tool call: its `input`, which then reads as a JSON string holding the leading part, or its `result`). |
| `sender` | On a user `text` entry this service delivered: who sent it (muster #738). See *Who sent an entry*, below. |
| `labelLine` | The label line this service wrote into `text`, as the line itself. To show the message without it, remove its first occurrence. Present only with `sender`, and only when a label was written. |

**Who sent an entry** (muster #738;
`docs/adr/738-a-delivered-entry-names-its-sender.md`). `sender` is
`{"kind", "name"?, "machine"?, "session"?, "person"?, "claimsRelay"?}`:

| `kind` | The call that delivered the message |
|---|---|
| `session` | A session, acting with its own credential. `session` is its id at delivery, `name` its recorded name. |
| `channel` / `service` | A principal the operator configured with that `kind` (`install.md`, *Say what a principal is*). `name` is the principal's. The text this service writes itself after a usage limit resets (#623) is `service` with `name` `muster`, whoever started the run. |
| `person` | A caller with a valid human proof, verified on the machine that owns the session. `name` is from that machine's people file. A session or a channel that carries a proof keeps its own `kind` and adds `person`. |
| `unknown` | Delivered by this service, or possibly so, and it cannot say by whom. |

`machine` is where the call entered the fleet. `claimsRelay` is the caller's own
`from.relayOfHuman`, a statement and not a finding. Nothing here comes from the
message's text or from `from`'s names: a typed `[from: …]` line changes nothing.

- **No `sender` does not mean a person typed it.** It is also what an opening prompt,
  an entry older than the input audit, and an entry that could not be tied to a
  delivery read as.
- **The machine prefers no answer to a wrong one.** Identical texts delivered by two
  senders at nearly the same time, a stuck text that someone else submitted, or a
  message that no longer holds exactly what was delivered read `unknown` or nothing.
- **A new entry can be a few seconds late on the terminal runtime.** The runtime can
  record a message before the send that wrote it has checked which line it became. Until
  that send finishes, a page of the record ends before the entry, for at most ten seconds
  from the first read that meets it, and a `session.record` follows when it does. It holds
  for every reader, so a cursor never passes an entry that would read differently a moment
  later. Past the ten seconds the entry is served as the record then stands.
- **It expires.** `sender` and `labelLine` live in the input audit
  (`inputAuditRetentionDays`, default 14); after that an entry has neither.
- **Sending your own credential is what gets a session named.** A session that sends
  with its operator's or a shared token reads as that principal.
- `turns`, live events and sub-task entries carry neither field. A runtime's own
  record can be written by whatever runs in the session, so this is a fact about what
  the service delivered and not a signature on the record.

`format` is `1`. It changes only when a key is renamed or removed; new kinds do
not change it. `next` is returned even when `messages` is empty, so a poller
always has a place to resume. A cursor from another conversation (a `/clear`, a
relaunch) is `409`; so is one past the end of a record that shrank. A session
whose record cannot be identified yet is `404` with `retryable`, which is not the
same as a conversation with nothing admitted (`200`, `messages: []`).

**What each runtime emits today** (muster #442; `docs/adr/442-the-record-carries-tool-calls-sub-tasks-summaries-and-images-by-reference.md`).
The terminal runtime emits: `text` in both directions (the assistant's prose by the
same predicate `turns` uses, with `model`; what a person typed — a human-origin
message that is not the runtime's own markup, a command's output, a bash-mode line,
a reminder or hook output, an interruption note — with or without images, and a
slash command a person sent, see *A slash command* below); `reasoning` when the runtime wrote it out; `tool` for any tool's call, paired
with its result; `summary` for a compaction; `image` for the images a person attached
and those a tool returned; `system` for the runtime's own refusal — a usage limit or
API error — carrying the runtime's text and the `error` category (muster #624); and
`parent` on every entry a delegated sub-task wrote.

**A slash command** (muster #881). A command a person sent is part of the record: a
`text` entry, role `user`, reading `/name args` as it was typed. The runtime's tags
around it never reach the client. A command the runtime runs itself (`/rename`,
`/context`) is served once; its output is not. A command this service types itself
— `/rename` when a session is renamed, `/remote-control` — is in the record the same
way, with the `sender` of whoever asked. A skill the model invokes is not a person's
command and is left out, as is command markup with anything else around it. A command
the runtime writes no entry for (seen for a `/rename` typed while a turn runs) is
not in the record.

Left out: meta and hook output, attachments, queued placeholders, a message another
session sent in, a message that mixes text with a block that is neither text nor an
image, a synthetic entry that is not an error ("no response requested"), and any entry
the reader cannot classify with certainty. They are absent, not
empty. Read `capabilities.readsRecord` before offering the control.

**`opencode`** (muster #443; `docs/adr/443-the-opencode-record-is-read-by-part-and-a-running-call-is-sent-once-and-updated-by-id.md`)
answers the same route and the media route, declares `readsRecord: true`, and emits
the same kinds with one entry **per part** in the order the runtime wrote them (not
one per message, as `turns` joins them): `text` for what a person typed and what the
agent wrote (a part the runtime flags `synthetic` or `ignored` is out, as in `turns`),
`reasoning`, `tool` for any tool's call with its input and the state the runtime holds
for it (`running`, `completed`, or `error` with the runtime's error text as the
`result`), `summary` for a compaction summary, and `image` for an inline image a person
attached and one a completed tool returned. A model round is a message, so a prompt
that uses a tool reads as two assistant `text` entries with the `tool` between them.
Left out: an errored message, a message from no model, step, snapshot, patch, agent,
retry, compaction and subtask parts, a tool's metadata and title (but for whether a
completed `write` replaced a file, `tool.fileExisted`, muster #530), a file that is not an
inline image of the four types (a link, a path, an SVG), and any part the reader cannot
classify. A delegated sub-task is a session of its own in this runtime; its entries
are read from that session and arrive **nested under the `task` call that started it**,
each with `parent` set to that call's id (muster #531, see **Sub-tasks** below).

**`codex`** (muster #931; ADR 901 § 7) answers the route, declares `readsRecord: true`, and reads the session's own
journal: `text` in both directions, where a plan is an assistant's `text` too; `reasoning`, its summary only; `tool` for a
command (`Bash`), a file change (`apply_patch`), a call of a tool server (`mcp__<server>__<tool>`) and what was asked
of a sub-agent; and `summary` for a compaction, with a fixed sentence and not the summary itself. **A call the guard refused** is a `tool` entry
with `status: "error"`, the guard's reason as the `result` and the name `unknown`: Codex does not say which
tool it was. A call that never ended reads `error` once its turn is over, a command once its server has ended. Left out:
images, raw reasoning, everything a sub-agent did itself, and any item that is not named here. An entry comes
when it is whole, not while it is written. The journal keeps its newest 128 MiB: older entries are gone, and a cursor
that lies before what was dropped is `409`. The media route is `501`.

It is read **while a message is still being written**: the settled parts of the message
in flight are returned as they settle, and nothing past an unsettled part (a text still
streaming, a call whose input is still arriving). A running call goes out once with
`status: "running"`, and when a later page finds it finished the page carries it again,
complete, in front of what is new (the rule above: replace by `tool.id`). A message the
runtime never finished, with a later assistant message after it, is a remnant of a
cut-off turn: its calls with no outcome go out `error` with no `result`. A parked
session is a `409` that says so, never an empty page.

**A tool call is updated by id.** A call is sent where it was recorded. With the
result in the same page it goes out once, `status: "completed"` (or `"error"`), with
the result. Without it, it goes out `status: "running"` and no `result`, and a **later
page** that reads the result carries the same message again, complete: the same
`tool.id`, the call's own `at`, in the position where the result was read. Apply one
rule: *a `tool` message whose `tool.id` you hold replaces it*. `at` is therefore not
monotonic within a page, and a client that does not apply the rule shows the call twice
and loses nothing. A result that cannot be tied to a call with exactly its id is
omitted, never attached to another. `input` is the raw JSON the runtime recorded, and a
`result` is the tool's text, each cut at 64 KiB.

**Sub-tasks.** The entries a delegated sub-task wrote carry `parent`, the id of the
tool call that started it (its first message, the prompt it was given, is a `text`
entry with role `user` and the same `parent`). They arrive in the same pages, merged
by time with the conversation's. The cursor therefore holds a position per sub-task
still being read and can be a few hundred bytes; pass it back unchanged.

For `opencode` the same holds, with a different order: a sub-task's entries follow the
`tool` entry of the call that started it, in the sub-task's own order, never merged by
time with the parent's and never flattened into them. The runtime records the sub-task's
session on the call, and the reader believes it only when that session names the session
being read as its own parent; a call whose session is missing, gone or someone else's has
no entries under it. While the call runs it goes out `running`, the sub-task's entries
follow as the sub-task writes them (a viewer sees them live, and the event feed says the
record grew), and when the call finishes the same call goes out again, complete, after
what is left of the sub-task: the rule is still *replace by `tool.id`*. A sub-task that
starts its own is read in turn, each level's `parent` being its own call, to three levels
below the session you hold; a call deeper than that has no entries. An image inside a
sub-task is left out (it has no media reference). The sub-task is read under the same
`record` grant as its parent.

**Authority.** The `record` grant under a principal table — `read` and `send` do
not stand in for it, and it is in no default set (`muster service install` does not
enrol the local service principal with it, and a signed machine list cannot give it).
An operator adds it to a peer's principal on the machine that owns the sessions; a
machine the list also names still keeps that grant in `prefer` and `only` when the
key is the same (muster #502; `docs/machine-list.md`). Without a principal table a
valid token is the credential, exactly as for `turns`. For a peer target it does
**not** also require `relay`; the machine that owns the session applies its own
table to the relaying machine, so a read relayed through machine A needs `record`
for the caller on A **and**, on the owner, for the principal A authenticates as.

**The switch.** `"refuseRecordReads": true` in the config file refuses the route
wholesale on that machine, read at start: every call — local, peer target or
relayed in, whatever grants the caller holds — answers `501 unsupported` with
`reason: "record-off"`, so a client can show why. The grant is checked first, so a
caller without it learns nothing about how the machine is configured. On a machine
with no principal table it is the only lever.

**Audit.** Every read writes one line, `audit: content-read actor=… route=… target=<machine>/<id> entries=<n> outcome=… status=… took=<ms>[ from=newest|since|before limit=<n>][ bytes=<n>][ reason=record-off]` — or, for any other refusal, `kind=<kind> reason="<message>"` after `took=` (#416)
— who, which session, how many entries, which kind of read and the page limit it ran
under, and how many bytes it served, never the content, a cursor or a model. `from=`
is the read kind (`newest`, `since` or `before`; muster #653), not `kind=`, which a
refused line already uses for the error kind, and `bytes=` is the response's own and
appears on a served read only.
It is a different event from the state reads' lines and from `turns`' `read-turns`,
so `grep 'audit: content-read'` selects exactly the record reads. A relayed read
writes a line on each machine. A refused caller leaves a `DENIED` line. The response
carries `Cache-Control: no-store`.

In every `audit:` line, `target=` is bare for an ordinary name. It is quoted as a
whole, `target="<machine>/<id>"`, when the machine name or the session id holds a
space, a quote, a backslash or a character that is not printable, and an over-long
value is cut with `...`, so one request is always one line (muster #759; the spec
has the caps).

⚠️ **What a record holds is whatever the session did and was told**: file bodies
and command output in tool results, credentials an agent printed, messages people
sent in, images. Grant `record` the way you grant `keys`: to a principal meant to see
everything a session did.

**Following a record live: `session.record`** (muster #444;
`docs/adr/444-a-record-that-grew-is-said-with-a-cursor-and-never-content.md`). The
event feed has one event for a session whose record grew, so a client that holds a
cursor from this route pulls instead of polling. The payload is `{ref, startedAt?,
cursor}` and **nothing else**: no entry, no text, no count.

- **Pull from your own last cursor.** The event says "look". To read what it announced,
  call this route with the `next` of **your** last read. The event's `cursor` is where
  the record had reached: pass it as `since` and the route answers what is recorded
  *after* the event, which is empty until the next append. Cursors are opaque and are
  not comparable with each other, so do not test one against another to decide whether
  you are up to date.
- **Bursts are coalesced.** At most one event per session per window. The window is
  the runtime's own (one pass of the terminal runtime's stream; about 250 ms for
  `opencode` and `codex`), so two events for one session are never closer than that, and you
  must not rely on a number.
- **It is a hint.** The record can grow by something the reader leaves out, or by
  something not yet settled (`opencode` holds an unsettled part), and the pull is then
  an empty page: a normal answer. The terminal runtime's page also ends before an
  entry whose send is still running (*Who sent an entry*), and a second event follows
  when that send finishes. `opencode` sends no event whose cursor equals the last one
  it sent for that session.
- **A new conversation is an event too.** When a session's conversation is replaced (a
  `/clear`), your cursor is `409` against it; the event tells you to start again
  without `since`.
- **Authority.** The event rides `read`, like every event; the content stays under
  `record`. It is not offered while the operator's `refuseRecordReads` switch is on
  (the route answers `501` then, so pointing a client at it would mislead): that
  machine publishes none of its own. A frame relayed from a peer is the peer's.
- **Limit of the terminal runtime.** Its stream is woken by the multiplexer's
  notifications and never by a timer, so a record that grows while the screen does not
  change is reported on the next wake. Re-read when you need to be sure.

Read `capabilities.readsRecord` and `capabilities.recordFormat` before offering any of
this.

### `GET /v1/machines/{machine}/sessions/{id}/record/media/{ref}`

One **image** of a session's record, by the `media` reference an `image` entry of
`…/record` carries (muster #442). The answer is the image's bytes — not JSON — with
`Content-Type` one of `image/png`, `image/jpeg`, `image/gif`, `image/webp` (at most
16 MiB), `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`. Query:
`startedAt` as for the record.

It is the record route's sibling and shares everything with it: the **`record` grant**
(nothing else stands in for it; a principal holding only `record` is served), the
**`refuseRecordReads` switch** (`501`, `reason: "record-off"`), `startedAt`
corroboration, the relay, and the **`audit: content-read` line** — its `route` is the
route pattern and so never carries the reference, and `entries` is `1` when an image
left.

A reference is a *place* in the runtime's record, bound to the conversation it was read
from. It holds no content and no path, and the service keeps nothing about it, so it is
valid for as long as the record holds the entry: it stops working when the session's
conversation is replaced (a `/clear`, a relaunch) or the record goes, and it has no
time limit of its own. **Every way a reference can fail is one answer, `404 not_found`
with `retryable: false`:** malformed, never issued, issued for another conversation,
expired, or no longer an image the reader admits. A reference handed to a different
session is one of these, so it never returns another session's image. A record that
cannot be identified yet is the retryable `404` the record route has; an operator's
switch is `501`; a runtime that carries no images is `501`.

### `GET /v1/machines/{machine}/sessions/{id}/sent`

What one session **sent** to other sessions, with how each send ended (muster #739;
`docs/adr/739-what-a-session-sent-is-read-under-the-record-grant.md`;
[spec](spec/api-http.md) §3.2 is the normative text). The runtime's own record holds
only a tool call for a send, and the input audit keeps only a hash; this keeps the
text and the ending, on the machine of the sending session. The list is the
sending credential's: a session closed and resumed by hand starts an empty one,
and a paced relaunch keeps it.

Query: `limit` (1–200, default 50), `startedAt`, `runtime`.

```json
{ "messages": [
  { "id": "1a2b-7", "at": "2026-11-20T10:00:00Z",
    "target": { "machine": "peer", "id": "reviewer", "name": "reviewer" },
    "text": "is the branch ready?", "bytes": 20,
    "outcome": "delivered", "receipt": "queued", "settledAt": "2026-11-20T10:00:01Z",
    "request": "6f0c…",
    "reply": { "state": "answered",
               "answer": { "machine": "peer", "id": "9c4d-3", "session": "reviewer", "at": "2026-11-20T10:04:00Z" } } } ] }
```

| `outcome` | Meaning |
|---|---|
| `sending` | the send is under way |
| `delivered` | the session has the text, or has it queued |
| `held` | kept by the machine that owns the session; it changes when the hold ends |
| `refused` | nothing was written, and the call or the release said no |
| `undelivered` | a held message that expired, was cancelled or whose session ended |
| `unconfirmed` | nothing says whether it was written, for example a peer that did not answer |

`reply.state` is `waiting`, `answered` or `stopped` (the receiver stopped for good
without replying; a late reply turns it into `answered`). A send that expects no
answer has no `reply`. `reply.answer.id` is the answer's own `id` in the answering
session's list on its machine. A reply lists as a send of its own, with
`answersRequest`.

The same link is on the record: a delivered entry carries `opensRequest` or
`answersRequest` (`{machine, request}`), and `opensRequest.request` is the sender's
`request`.

**It takes the `record` grant**, not `read` or `send`, and the operator's
`refuseRecordReads` switch refuses it (`501`, `record-off`); while it is on, no text
is kept. Each read writes an `audit: content-read` line. Only sends made with the
session's own credential appear. Kept: 200 per session, 2000 per machine, 30 days,
16 KiB of text per message and 1 MiB of text in all (older texts go first:
`textDropped`). `noUpdate` says why a message held on a peer will not change here.

### `GET /v1/machines/{machine}/sessions/{id}/composer`

The text sitting **unsent** in the session's composer, and the digest to pass to
`discard` for it: `{"text": "…", "composerDigest": "…"}`. `state.composerDigest`
says *whether* text is there; this says *what*, for a supervisor that must report
stranded operator text verbatim so a person can decide whether to resubmit it.

- **Its own route, never the listing or the event stream.** The text can hold
  anything an operator typed; those surfaces reach every `read` principal without
  being asked.
- **The digest is `discard`'s.** It is the same value `state.composerDigest`
  publishes, computed from the same text `discard` compares, so
  `discard?expect=<composerDigest>` accepts it, and a composer that changed in
  between is refused there.
- **Empty is an answer:** `200` with `text: ""` and `composerDigest: ""`.
- **Unreadable is a refusal, not an empty answer** — `409`, when the composer is
  clipped by the window or covered by a dialog or a feedback panel. "Nothing is
  there" would be a claim about text the driver never saw.
- `startedAt` (RFC 3339) corroborates the session as everywhere else (`409` on a
  mismatch, `400` when malformed); `runtime` selects the driver. `501` when the
  runtime — or the peer's build — cannot read a composer.

Needs `read` and nothing else — no new grant. **Every principal that holds `read`,
automation included, can read whatever an operator left typed and unsent**; to
hide it, withhold `read` (see the note under *Grants*). Each read is audited — who,
which session, how many characters (`chars=N`), never the text — and the response
carries `Cache-Control: no-store`.

---

## Writes

### `POST /v1/machines/{machine}/sessions` — create

`Idempotency-Key` header is **required**. Body:

```json
{
  "runtime": "", "cwd": "/abs/path", "agent": "", "agentSpec": null, "model": "", "effort": "",
  "name": "", "prompt": "", "contextRef": "/abs/path",
  "remoteControl": true, "trustCwd": false, "env": {}, "isolateEnvironment": false, "isolateConfiguration": false, "sandbox": null,
  "resume": "", "conversationId": "", "permissionMode": "", "consents": [], "account": "",
  "mcpConfig": [], "settings": {}, "labels": {}, "sleepAfter": "30m"
}
```

`sleepAfter` sets how long the new session's engine may stay idle before it is
stopped — a duration like `"30m"`, `"0s"`, or `"never"` (muster #1026; see
*Sleep and engine state*, below). Omitted, the machine's configured default
applies, or the runtime's own. A create needs only the `create` grant for it;
changing the value on a running session needs `send`.

**`marker` was removed** (muster #935, [ADR 934](adr/934-the-icon-is-part-of-the-name.md)): put the
session's icon at the end of `name`. A create body that carries `marker` — any value, `""` and `null`
included — is refused `400 invalid`, telling you to put the icon at the end of `name`; the refusal
comes before the driver or any peer is reached. A session no longer reports a `marker` field.

`account` is the id of one of the runtime's accounts (muster #795). Omitted, the session starts
on the default account once one has been chosen. The session keeps it through a resume and a
relaunch, and it is on the session and its closed record. Refusals: `account-unknown` (400),
`default-account-gone` and `account-bound` (409), and `501` on a runtime that cannot bind one. The
rules are in [spec/api-http.md](spec/api-http.md) §3.3.

`permissionMode` takes `default`, `acceptEdits`, `plan`, `auto`, `bypass` or
`dontAsk` (#329, #528); which of them a runtime accepts is its `createPermissionModes` in
`/v1/runtimes`, so a client can grey out what a runtime cannot do. An
unrecognised value is a `400`; one the runtime does not list is refused
`unsupported`. Only `acceptEdits`, `auto` and `bypass` need `send` — `default`,
`plan` and `dontAsk` (which denies whatever no rule has already allowed) need
`create` alone. On the `opencode` runtime `auto` (#656) asks nothing and is given
only to a create whose `agentSpec.plugins` names a plugin the machine's operator
configured, at least one of them with a `tool.execute.before` hook; a create
without one is refused `unsupported`. On the 2.x line the hook is
`execute.before`, and the session is started without what that hook is not asked
about (#798): no script tool (`execute`), no automations, no tool that creates a
worktree, and none of the project's own configuration but its `AGENTS.md`. There
a create is also refused where one of the machine's agents allows one of those
tools again. A `read` of a `*.env` file still asks (#882).

`201` with the session. Six fields — `env`, `trustCwd`, `consents`, `permissionMode`,
`mcpConfig`, `settings` — additionally require the `send` grant on top of `create`, because
each one hands the new session authority its creator would otherwise have to
grant interactively. An `unattended` `posture` and an `agentSpec.access` that lets the
session act without asking need it too. The refusal names the field.

**`env`** (#858) needs `send` whenever it names at least one variable, whatever the
variable: the environment the agent is started with can do as much as any field
above. An absent, `null` or empty `env` needs nothing more than `create`. On a
relayed create the machine that will own the session judges it, by the grants it
gives the relaying machine, as it does `settings`.

**A create's `prompt` may carry a signed human proof** (muster #743). The
`Fleet-Human-Proof` header (*Signed human proof*, above) is judged for the
initial prompt exactly as for an `input`, with two values of the create's own:
`verb` is `"create"` and `target` is the request's `Idempotency-Key` (the session
has no id yet), and the `bodyHash` covers the exact `prompt` bytes. A valid proof
makes the prompt the user's own turn, recorded in the input-audit
(`GET …/input-audit`, above) under the new session's id with `via: "proof"`,
`person` and `issuer`. A valid proof also decides delivery (muster #951): the
prompt is delivered as that person's own turn, so on the terminal runtime one
that begins with `/` is typed exactly as sent. A missing or invalid proof
**never fails the create**: the prompt is delivered exactly as it is without one,
and the record says why (`proofRefused: <code>`). So a prompt that begins with
`/` is then refused, and the session starts without it, unless a grant or a list
already makes the turn the person's (below). The record is written before the
prompt is handed to the driver and completed with the new session's id once it answers, so a create that
fails after the handover still leaves an `error` record. A proof for `input` is
refused on a create and the
reverse — the two verbs never stand in for each other. Across a relay the header
is forwarded unchanged and the machine that will own the session judges it. An
`Idempotency-Key` replay leaves no record of its own on either machine, and
links an earlier record to the session only as the input audit says (below,
`GET …/input-audit`). A proof is judged
before the driver is asked, so a replay does not undo that: an exact retry with
the same header spends nothing new, while a different valid proof sent with a
replay is spent. A relayed create carries the `Fleet-Human-Relay` assertion as a
send does (muster #751), so a caller whose turn is human by its `human-relay`
grant, or as a listed acting person, is recorded so on the owning machine.

**Which prompt may begin with `/`** (muster #951). The machine that runs the
session decides, by the same rules as for `input`: the `human-relay` grant, a
listed acting person, a trusted relay's assertion of either, or a valid proof
(under `humanRelay: "proof-only"`, the proof alone). Nothing in the body sets
it. The finding stays with the prompt while it waits for the session to be
ready, and covers the retry. On the terminal runtime a `/` prompt without it is
refused (`promptDelivery.outcome: "refused"`), except the session commands
`/rename`, `/rc` and `/remote-control` under their own rules; a leading `!` is
refused for everyone. An `Idempotency-Key` replay delivers nothing a second
time. The agent-protocol runtimes follow the same rule for a prompt that
begins with `/` (muster #983): with the finding it is delivered as typed,
without it the create is refused `invalid` and no session is made.

**`settings`** (#247) is a JSON object passed to the agent CLI at launch as
`--settings '<json>'`, for settings the CLI reads only at boot and from no
environment variable — so `env` cannot carry them. The motivating case is a
bypass-mode session that must accept inbound cross-session messages:
`{"permissionMode": "bypass", "settings": {"crossSessionInbound": "accept"}}`.
Rules:

- **Any key in bypass; an allow-list outside it** (#254). With
  `permissionMode: "bypass"` every key is carried, and so are they with a
  `posture` that resolves to it (`attendance: "unattended"`, #597): the rule is
  applied to the mode the create RESOLVES to, not to the literal field, which
  a posture leaves empty. Without bypass only
  `crossSessionInbound` is; any other key is `400`, naming the first offender,
  so a session that still asks before acting cannot be widened by accident. The
  list is allow, not deny, because this service holds no opinion about which of
  the CLI's settings widen a session — a new key is refused until someone adds
  it on purpose. It exists so that a client relaunching a default-mode session
  with `create` + `resume` can reproduce the argv the session booted with:
  `{"resume": "<conversation id>", "settings": {"crossSessionInbound": "accept"}}`.
  A non-bypass session with `settings` is still not a bypass session — no
  `--dangerously-skip-permissions` is added.
- **Every bypass launch suppresses the acceptance screen** (#601). When the
  mode the create resolves to is `bypass`, the driver merges
  `"skipDangerousModePermissionPrompt": true` into the launch settings passed
  to the CLI, preserving every other key and overriding a `false` sent by the
  caller. This includes an isolated configuration, whose launch does not load
  the user-level setting that previously suppressed the screen; other modes
  are unchanged. A merged document over the size limit is `400`, not a launch
  without `--settings`.
- **A JSON object, at most 4096 bytes once compacted.** Invalid JSON, an array,
  a scalar, or an oversize value is `400` naming which. `null` is the same as
  absent. Keys are not interpreted: the CLI owns what its settings may switch on.
- **Not for secrets.** The compacted JSON is one argv element, readable from any
  process table on the machine. Launch-time switches only; credentials go in
  `env` or a file named by `mcpConfig`.
- **Needs `send`** on top of `create`, like `permissionMode` — in every mode:
  the grant is by field, not by key.
- A session without `settings` is created exactly as before. A runtime with no CLI to hand it to
  (the opencode driver) answers `unsupported`.
- Relayed to a peer that predates the field, the create is refused
  `unsupported` before anything is started there (`GET /v1/health` on the peer
  reports `supportsLaunchSettings: true` when it carries it). The two
  behaviours are told apart on the same endpoint: `launchSettingsOutsideBypass`
  lists the keys the peer accepts on a non-bypass session (`["crossSessionInbound"]`).
  A peer that carries only #247 lacks the list, and a non-bypass create is
  refused `unsupported` before it is sent there rather than relayed into a `400`.

**Resume carries the launch posture** (#256). A create with `resume: <conversation id>`
that names no `permissionMode` launches with the mode the conversation's previous
session last reported (`state.permissionMode`), and one that names no `settings`
launches with the settings that session was created with. The service holds that
record itself, so a restart tool does not have to remember to resend it, and it
outlives the session: it is kept for the closed-session retention period.

- **Every non-ordinary mode the runtime accepts is carried** (#329): `bypass`,
  `acceptEdits`, `plan`, `auto` and `dontAsk`, launched as that mode. A conversation whose last
  session read back in the ordinary mode carries nothing: the new session starts the
  way an absent `permissionMode` always starts, and so does one whose last mode this
  runtime does not list in `createPermissionModes`. A mode the driver could not read
  (`unknown`, or absent) is silence, not a report — the launch's own mode stands.
- **Settings outside bypass keep only the allow-listed keys.** A bypass launch's
  other keys stop travelling with the mode.
- **An explicit value wins.** `permissionMode: "bypass"` over a conversation that
  ran in the ordinary mode launches in bypass; **`permissionMode: "default"`** asks
  for the ordinary mode over one that ran in bypass. `default` is only that
  request — it needs no `send`, and the driver is handed it as itself (#329). Explicit
  `settings` replace the carried ones.
- **The response says what was carried:** `"carried": {"permissionMode": "bypass",
  "settings": {…}}`, each key present only when it was carried and not named by the
  request. The field is absent when nothing was.
- **`send` still gates the widening.** Carrying `bypass`, `acceptEdits`, `auto` or
  settings forward is allowed when the caller holds `send`, or when the original
  launch was made through this service by a principal that did. `plan` and
  `dontAsk` need none.
  Without it `acceptEdits` and `auto` are simply not carried (a resume that
  worked before keeps working); `bypass` is refused as below. A bypass session this service did
  not launch has no such record, so a caller without `send` resuming it is `401`
  naming the grant and `permissionMode: "default"` as the way to proceed — never a
  silently ordinary session.
- **The account is carried** (muster #795): a resume runs on the account the conversation's
  session ran on, reported as `carried.account`, and needs no grant. Naming another one is
  `409 account-bound`.
- **Consents are not carried.** A bypass launch now carries
  `skipDangerousModePermissionPrompt: true` in its own launch settings (#601),
  so the terminal runtime's acceptance screen is suppressed without a
  `consents` entry. `consents: ["bypass-permissions"]` remains accepted for a
  runtime build that shows the screen anyway, on every create that asks for
  it.
- **Relayed creates** are carried by the machine that holds the conversation: the
  peer applies the same rule and its response comes back unchanged. `"default"`
  reaches a peer that predates this as an unknown mode, refused before anything is
  started there.
- An `Idempotency-Key` replay returns the session the first call made; its
  `carried` is whatever that first call reported, not a fresh decision.

A create whose start got no answer (terminal runtime, muster #757) is `504`
`unreachable`, `reason: "create-outcome-unknown"`, `retryable: true`, and keeps
its key. Repeat the same call: it adopts the session the first one started
(never typing its `prompt`, so `promptDelivery` is `refused`), answers the same
`504` with `Retry-After` while it is too early to say, or starts again once a
look has found nothing. While an unconfined call is unanswered, a listing does
not report a later confined call's `sandbox` under the same name (#834), so that
confined session can read as unconfined until a repeat adopts it. See
[`spec/api-http.md`](spec/api-http.md) §3.3.

A repeat of an `Idempotency-Key` with a **different** body is `409` (`reason:
"idempotency-key-reused"`), with nothing started or delivered — muster #758. An
exact repeat is still a replay. See [`spec/api-http.md`](spec/api-http.md) §3.3.

Replaying a spent `Idempotency-Key` against a session that has since ended is
`409` (`reason: "replay-of-ended-session"`), not `201` — muster #234. The
key stays spent regardless; mint a new one rather than retrying this call.

`labels` is a map of up to 16 caller facts about the session — keys 1–128 bytes
without `:`, values up to 128 bytes. Opaque to the service: it stores them and
filters on them, and never interprets them. Over the bounds is a `400` naming
the limit. Sending them needs only `create`. Relayed to a peer that predates
labels, the create is refused `unsupported` before anything is started there.

**`agentSpec`** (#509) sends an agent's whole definition with the create, where `agent` names one
the runtime must already know. Each runtime translates it into its own form **for that session
only**; nothing is written into any account's or project's configuration, so there is no copy to
keep in step. A client that keeps one definition per persona sends it as it is, whichever runtime
and model the person picks:

```json
"agentSpec": {
  "name": "researcher",
  "description": "finds things out",
  "prompt": "You are a researcher. …",
  "instructions": ["…shared team rules, in order…"],
  "knowledge": { "index": "/abs/memory/MEMORY.md", "home": "/abs/memory", "write": false },
  "model": "provider/model-id",
  "access": "ask"
}
```

- **`name`** is what the session reports as its `agent`; it need not exist anywhere beforehand.
  Lower-case letters, digits and hyphens, at most 64. The runtime's own agent names (opencode's
  `build`, `plan`, …) and a name this machine's operator agents already define are refused, rather than
  merged over.
- **`prompt` and `instructions`** reach the runtime as the agent's system prompt and instruction
  layers, in that order. Never on a command line, and for opencode never inside its configuration
  either (its configuration expands `{file:…}` and `{env:…}` in a string; the text is written to
  owner-only files the configuration points at, and is not expanded). On `codex` the whole definition is
  developer instructions, in front of the `contextRef`'s text (#910). At most 64 KiB each, 32
  instructions, 256 KiB in all.
- **`knowledge`** is the agent's memory home, as absolute paths **you** choose; the service assumes no
  layout. `index` must be a file inside `home`. The index is **read live from the file at every
  create** (and every opencode relaunch), up to 256 KiB, never a copy kept across sessions; the agent is
  told the home path and given the index as it stood then, and a running session keeps what it started
  with; a `codex` session also when it is started again. A file that cannot be used refuses the create, with the
  reason and never the content; on `codex` so does a link to a file outside what the session may read.
  The home is granted to the session under any sandbox or posture: readable, and writable when `write`
  is `true`. Naming a home is the same trust as `sandbox.readPaths`, `sandbox.writePaths` and
  `contextRef`.
- **`model`** is a hint like `model`, checked where the runtime checks models; send one of the two.
- **`mcpServers`** (#631) **names** tool servers this machine's operator has configured
  (`opencode.mcp`, `codex.mcp`, docs/install.md); it cannot define one. A name is a requirement:
  the session starts only if it is one of the servers the operator's `appliesTo` selector gives
  it, else `400` saying whether the name is not configured or the selector does not include this
  session. It grants nothing the selector does not, and a server the selector gives a session is
  there whether or not it is named.
  At most 32 names (letters, digits, `-` and `_`, 1 to 64; on `codex` 1 to 32, #1038), none twice.
- **`commands`** (#631) are `{"name": …, "prompt": …}`: text the agent follows when a message starts
  with `/<name>`; the rest of the message is its argument. The name is 1 to 64 lower-case letters,
  digits and hyphens, not starting or ending with a hyphen — not the shape of a server's or a plugin's.
  The prompts become one instruction file, never the runtime's own command configuration, so nothing in
  them is expanded or run. **`/<name>` is ordinary input on the `opencode` and `codex` runtimes**: the leading-slash
  refusal described elsewhere on this page is the terminal runtime's. At most 32 commands, 64 KiB each;
  the prompts count toward the definition's 256 KiB.
- **`plugins`** (#631) **names** plugin files this machine's operator has configured
  (`opencode.plugins`, docs/install.md); at most 8, none twice. A plugin has a say over every tool
  call, so a session that names one is started with it loaded or not at all: `400` for a name that is
  not configured, and `501` `unsupported`, saying which and why, for `access` `allow` or `sandboxed`
  (or a `bypass` `permissionMode`), a sandbox with a closed network (the 1.x line only: a 2.x plugin
  installs nothing), a file that cannot be read or that the session could replace, a 1.x plugin that
  did not report it loaded, and on 2.x a plugin the runtime does not list `active` by its directory
  within the readiness budget or lists `failed` (a 1.x-shaped module included), or an inline
  `OPENCODE_CONFIG_CONTENT` that is not a plain JSON object. On 2.x the session lists each plugin's
  directory under `plugins`, allows only those with a `plugin.use` policy and names them again in the
  inline configuration applied after the project's; such a session loads no other plugin. These
  refusals carry **no** `agent-spec-unsupported` reason: do not answer them by dropping the
  definition. A relay to a peer declaring `plugins: false` is refused before anything is sent; for a
  definition that names a plugin the peer is asked for its capabilities on every create, not judged
  from a cached answer. Naming a plugin needs no `send` grant: the operator chooses which plugins exist.
- **`access`** is how much the session may do unattended: `ask` (the runtime's ordinary posture),
  `allow` (acts without asking, **unconfined**) or `sandboxed` (acts without asking, inside the
  operating-system sandbox). `allow` and `sandboxed` need `send` on top of `create`. They are lowered
  onto fields this API already has (`permissionMode` and an unattended `posture`), so a host that cannot
  enforce one **refuses** it (`sandboxed` on a runtime that cannot confine is `501`
  `posture-unenforceable`) and never weakens it. `allow` becomes the `send`-gated bypass on the terminal
  and `opencode` runtimes, unconfined where the create names no sandbox; ask for `sandboxed` to keep a runtime
  that can confine inside its sandbox. **`codex` starts no session without a sandbox** (#910): `allow` is `501`
  `unsupported` there, also when the operator's policy sets it, and so is `ask` unless the policy gives the
  agent a sandbox. Send `sandboxed`, or no `access` and your own `sandbox`.
- **A per-machine operator policy may set or raise `access`** for an agent by name
  (`createPolicy`, docs/install.md), for instance `allow` on a host with no enforceable sandbox. The
  operator's value wins over yours, `GET …/sessions/{id}` shows what was applied
  (`state.permissionMode`, `sandbox`), and a value neither of you can honour refuses the create with the
  reason. A rule is keyed on a name the client chose, so the session it grants still needs `send`.

`agent` and `agentSpec` together are `400`; so are `agentSpec.model` with `model`, and
`agentSpec.access` with `permissionMode`, `posture` or `sandbox` (one question, two answers; send the
definition's `access` or the fields, not both). `isolateEnvironment` and `isolateConfiguration` go
alongside. **A runtime that does not translate a definition answers `501` with
`reason: "agent-spec-unsupported"`** — `capabilities.supportsAgentSpec` in `/v1/runtimes` says so before
you ask: **fall back to `agent` by name** on a declared `false`, or on that reason. **Not for a
definition that names a plugin**: an agent started by name is started without it, so the refusal then
carries no reason; tell the person instead. Absent is *not declared*, never "cannot". Across a peer, the definition travels untouched and the machine that runs
the session applies its own policy; a peer that predates the field is never sent one. A `resume` does
not carry the definition forward: send it again.

**`isolateEnvironment`** (#280) requires that the session carry only a built
environment — a small documented base, this machine's `sessionEnv`, and your `env` — and
nothing inherited from the service. A runtime that cannot do that
(`isolatesEnvironment: false` in `GET /v1/runtimes`) answers `unsupported` before anything
is started. Needs only `create`. It cannot hide the model-provider key the session needs
from the session's own tool shell: give each lane its own spend-capped key. See
session-abstraction.md §4.3 for the exact base environment and what isolation does not cover.

**`isolateConfiguration`** (#392) requires that the session load only the configuration your create
names — your `settings`, your `mcpConfig`, your `contextRef` — plus the working directory's own project
settings (`.claude/settings.json`; the per-machine `.claude/settings.local.json` is not loaded), and
nothing from the account the service runs as: no user-level hooks, plugins, permission
rules or enabled tools, and no tool server you did not list, except the service's own messaging tool
(below, #640). That is the request for a client that runs
sessions on behalf of other people: denying the owner's servers one by one leaves open any server the
owner adds later, while this leaves it unreachable. A runtime that cannot do that
(`isolatesConfiguration: false` in `GET /v1/runtimes`) answers `unsupported` before anything is started.
Needs only `create`. Plan for three consequences. An `agent` you name must be defined in the working
directory's `.claude/agents`: one defined only at user level is not loaded, and the agent CLI refuses to
start rather than substitute another. `unattended` is `bypass`, and isolation stops loading the user-level
`skipDangerousModePermissionPrompt` setting — the driver writes that key into the session's own launch
settings (#601), so the acceptance screen is suppressed without a consent (`consents:
["bypass-permissions"]` is still accepted if a runtime build shows the screen anyway). And a `resume`
that names no `posture.configuration` carries `given` forward from the conversation's last session
(the response's `carried.isolateConfiguration` says so) — a resumed session must not come back loading
the owner's servers; `posture.configuration: "inherit"` is the explicit way back, and a runtime that
cannot give it refuses the resume. It narrows what the session *loads*, not what the loaded session can
reach: that is `sandbox`.

**`statusLinePlanLimits`** (#577) opts the session in or out of the plan figures on the terminal
runtime's `planLimits` (`GET /v1/runtimes`). The agent CLI reports its usage windows only to its
**status line command**, and a status line is one slot, so a session that is to carry them is started
with the service's own command in it. **That replaces the person's own status line unless the service
passes it through, which it does:** the command hands the CLI's document to the status line command the
CLI would otherwise have run (found across the managed, local, project and user settings the session
reads) and prints what that prints, so the person's line keeps working. Only a percentage, a window
name and a reset time are kept, in a file in the service's state directory; no secret is read.
**It is off unless someone says so.** Set it `true` on a create to opt that session in, or `false` to
opt it out; leave it out to follow the machine, which is off unless `"statusLinePlanLimits": true` is in
the service's config file (read at start, so an edit needs a restart). With it off the service changes
nothing about the engine's status line. Needs only `create`. Two refusals: `settings` that already name
`statusLine` are `invalid` when the opt-in is on (the one slot has two claimants), and a driver that
cannot relay (a replacement command builder, no state directory) answers `unsupported` to an explicit
`true` and simply does not relay for a machine default. The CLI takes one `--settings`, so the service
merges your `settings` and the relay into a single file. **A resume keeps it (#594):** a create that
resumes a conversation whose session ran with the relay, and says nothing about `statusLinePlanLimits`,
starts with the relay again. An explicit `true` or `false` on the resuming create wins; a remembered
opt-in is "when you can", like a machine default, so it never refuses a create, and it is not applied when
the resume's own `settings` name `statusLine`. Only an opt-in is remembered, for 90 days after a session on
the conversation was last seen (a conversation that ran without it follows the machine's setting at the time
of the resume), and a session that ended before any listing resolved its conversation is not remembered.
**Across a federation hop:** `GET /v1/health` reports `supportsStatusLinePlanLimits: true` on a build that
carries the field, and a create with `statusLinePlanLimits: true` relayed to a peer that does not report it
is refused `unsupported` on this side, with a message that names the field, before the peer sees it. An
older peer would otherwise drop the field and start a session with no figures. A `false` or an absent
field is forwarded as before.

**`sandbox`** (#281) wraps the session's process, and so every tool it starts, in an
operating-system sandbox: reads and writes denied outside the working directory and the
session's own private directory, unix-socket connects denied (a path rule does not stop a
connect, and the multiplexer and ssh-agent sockets are both reachable that way), and system
services such as the clipboard and `open` denied. Add `readPaths`, `writePaths`, a
`network` of `open` (default) or `closed` (loopback only; on macOS this machine's own network
addresses count as loopback; stricter on Linux, below), or a `packageCache`
(`private` copy per session, or `shared`; the session finds it in `MUSTER_PACKAGE_CACHE`, and
for each package manager you list in `managers` in the variable that manager reads — below).
A runtime that cannot enforce all of it has no `sandbox` entry in `GET /v1/runtimes` and answers
`unsupported`; it never starts the session with less. `state.sandbox` reports the profile
actually in force. Needs only `create`. Two things are yours: seed the repository's trunk
reference before the session starts, and treat the working directory as untrusted afterwards — run
git on it only inside the same profile. See session-abstraction.md §2.1.

**A machine may make `sandbox` the default, or require it** (muster #438). A client that omits
`sandbox` is not necessarily unconfined: the operator's `createPolicy` (docs/install.md) may give a
create in scope a profile of its own, or hold every create in scope to one. Under a **required** policy
a `sandbox` of your own may narrow the machine's profile (a network that is closed where it is open, a
path inside a granted one, fewer paths; a `network` you leave out is the machine's) and never widen it: a wider one is `400` with
`reason: "sandbox-required"`, naming the grant and what would be accepted. A runtime that cannot enforce a
required profile answers `501` `unsupported` with the same reason, and never starts the session weaker.
Read what applies before you create: the `sandboxPolicy` list on each row of `GET /v1/runtimes`
(below) says, per runtime, which rules reach it, in the order they are tried, and whether the runtime can
enforce each now. `state.sandbox` still reports the profile actually in force, whoever chose it.

**A machine may start a confined session from a package-cache seed by default** (muster #499). If the
operator's `createPolicy` names a default `packageCache`, a create that is confined (its own `sandbox`, a
confining `posture`, or a profile the machine gave it) and names no package cache is started from a
**private** copy of that seed, as if it had named it with `mode: "private"`; `state.sandbox.packageCache`
reports it like any other. A create that names its own cache keeps it. To start with **no** cache where a
default would apply, say so: `sandbox.noPackageCache: true`, or `posture.packageCache: { "none": true }`
(with no `seed`, `mode`, `managers` or `allowFullCopy`; it grants nothing and confines nothing, and it is
`400` beside a cache of your own). The default never confines a create that was not already confined, and
the machine's `packageCachePolicy` on `GET /v1/runtimes` says whether it reaches a runtime.

*The mechanism is named in the capability* (`sandbox.mechanism`): `macos-sandbox-exec` on macOS,
and `linux-landlock-seccomp` on Linux (muster #439, [ADR 439](adr/439-the-linux-sandbox-is-landlock-and-seccomp-launched-by-the-service-binary.md)).
The Linux one is Landlock for files and a seccomp filter for the rest, applied by the service's own
binary to itself before it becomes the agent. It needs **Linux 6.12 or newer** (Landlock ABI 6) with
`landlock` among the active security modules (`cat /sys/kernel/security/lsm`); on any other kernel the
runtime has no `sandbox` entry and `sandboxUnavailable` says which ABI the kernel has and which it
needs, and the host is offered the mechanism only after a child confined that way was seen unable to do
each refused thing. Where it differs from macOS: `network: "closed"` allows **no outbound connection at
all**, loopback included, and no name resolution — only the runtime's own server, on the one port the
service named, is reachable (by the service); a session cannot create a unix socket (a pre-connected
stream pair still works), has no shared memory directory, and cannot reach other processes' memory,
queues or keyrings or signal them. A `readPaths`/`writePaths` entry must exist when the session starts
(a Linux grant is made by opening the path), and a missing one is refused `invalid`.

**`posture`** (#344) is the one field to send when you drive more than one runtime. It says what
the work needs, not how a runtime spells it — `attendance` (`attended` default, or `unattended`:
no permission prompts), `files` (present: confine file access to the working directory and the
session's private directory, plus `writePaths` / `readPaths` you name — a linked worktree's git
common directory goes in `writePaths`), `network` (`open` or `closed`), `isolatedEnvironment`,
`configuration` (`inherit` default, or `given`: the session loads only the configuration the create
names, `isolateConfiguration` above) and `packageCache` (a seed the session starts from, below) — and the service maps it onto each runtime's own permission mode,
pre-approval, sandbox and configuration switch. A runtime
that cannot enforce all of it answers `unsupported` with `reason: "posture-unenforceable"` before
anything starts; `GET /v1/runtimes` reports each runtime's `posture` (what it can enforce), and
`POST /v1/posture/dry-run` with `{"posture": {...}}` shows the mapping per runtime without creating
anything. `unattended` always means confined: it is `bypass` inside the sandbox, so a runtime with no
sandbox refuses it rather than start a prompt-free session that reads the whole account. The
interactive-terminal runtime (#345) has one **on a host where its agent CLI was measured to start
and authenticate inside the profile** — the multiplexer's server stays outside and only the agent
program in the pane is wrapped — and none elsewhere, where its row in `GET /v1/runtimes` says why
(`sandboxUnavailable`) and a posture that confines is refused. Inside it the agent reads its own
install and configuration and writes only its working directory, its private space and its own
transcript directory; anything else the session needs (an agent or skill definition that is a
symlink out of the configuration directory, a hook script, a linked worktree's git directory) is
yours to name in `readPaths` / `writePaths`. It still cannot isolate the environment
(`isolatedEnvironment` is refused there). `FLEET_TMUX_SANDBOX=off` stops it offering one. A posture
cannot be combined with `sandbox`, `permissionMode`, `isolateEnvironment` or `isolateConfiguration`;
the first three keep working for one release and are **deprecated** in its favour, and
`isolateConfiguration` is the spelling a relay forwards.
`unattended` needs `send` as well as `create`; the rest needs only `create`.

**A toolchain under the home** (#501): a `readPaths` grant makes a directory readable, not found. On the
opencode runtime a directory the posture grants reaches the session's `PATH` through the create's own
`env.PATH`, which **replaces** the built `PATH` (keep the system directories the session still needs),
and a tool that looks for its data under `HOME` needs that told too: a rustup-managed `cargo` ran
inside a sandboxed session with `readPaths` of `<home>/.cargo/bin` and `<home>/.rustup`, and an `env`
of `PATH` and `RUSTUP_HOME=<home>/.rustup`. Without `RUSTUP_HOME` it looks in the session's own home.

**A package-cache seed** (#432) is how many sessions share one warm cache without sharing a writable
one. Every isolated session has its own `HOME`, so each downloads and unpacks its own language caches;
on one machine 45 sessions held 23.35 GiB in their `home/` and `xdg/` directories, mostly Go modules,
Go build cache, Cargo registry, npm cache and toolchains, and single sessions held up to 3.2 GiB.
Name a seed in the posture and the session starts from a copy of it:

```json
"posture": { "attendance": "unattended",
             "packageCache": { "seed": "/abs/seed", "managers": ["cargo", "go", "npm"] } }
```

`seed` is a directory on the machine the session runs on. It holds one directory per package manager:
`cargo/` (read through `CARGO_HOME`), `go/` (the module cache itself, read through `GOMODCACHE`) and
`npm/` (read through `npm_config_cache`). `managers` is required and names the managers the session
uses, which is what decides the variables it is given: each points at that manager's directory **in the
session's own copy** (`state.sandbox.packageCache` reports the copy's path, how it was made, and the
managers). A manager whose directory the seed lacks, or has as a link, refuses the create, and so does a
`env` entry (or a machine's `sessionEnv` entry) naming a variable the cache sets: those three names are
yours to set only when no cache serves that manager. `mode` is `private` (the default) or `shared`.
`allowFullCopy` (default `false`) is what a seed on another volume needs, below.
Naming a seed implies a confined session, as `unattended` does, because the protection of the seed is
the sandbox's: a runtime that cannot confine, or does not offer the mode or a manager, answers
`unsupported` with `reason: "posture-unenforceable"` before anything starts (`GET /v1/runtimes` lists
`posture.packageCache` and `posture.packageManagers`). The same request spelled for the sandbox is
`sandbox.packageCache` with `managers`; without `managers` the cache is announced in
`MUSTER_PACKAGE_CACHE` only, as before.

| Option | Disk | What it does to isolation |
|---|---|---|
| Per-session caches (no seed) | Worst: every session downloads its own | One session's writes never reach another |
| **Seed cloned per session** (`private`, the default) | The seed once, plus what each session changes | One session's writes still never reach another or the seed. New trust: every session starts from the seed, so whatever refreshes it must not be a session, and the sandbox keeps sessions from writing to it |
| `shared` writable cache | Best | Removes the wall between sessions: a session can plant content that a later session compiles or runs, and unpacked sources are not re-verified on each use. Offered, not recommended for an unattended session |

Four things to plan for. **The seed is the operator's:** refreshing it is not something a session or this
service does, and a session started from it afterwards sees the new content while a running one keeps the
copy it started with. **Build output is not served:** a shared build directory holds artifacts that later
sessions execute, so `GOCACHE` and a Cargo `target/` stay in each session's own space. **The copy adds
to every create, and its cost is per file, not per byte** — unless it can be one operation. On APFS this
service clones the whole seed directory with a single `clonefileat(2)`; if the host refuses, it falls
back to `cp -cR` (one clone per file), then to a plain copy. On a seed of 6.6 GiB in about 140,000
files (a Go module cache, a Cargo registry and an npm cache), `cp -cR` took 88 to 105 s, a plain copy
180 s, and one clone of the directory about 9 s; the service now takes the last. Keep a seed small, and
read `state.sandbox.packageCache.copy`: `clone` means copy-on-write (either of the two clone paths),
`copy` means the filesystem could not clone and the session holds the seed's full size.
**A seed on another volume than the session directory is refused unless the request opts in** (#448).
A clone cannot cross volumes, so such a create would wait for the whole copy and every session would
then hold the seed's full size, times the sessions running. On a host that can clone, the service
compares the two volumes before anything is copied and answers `invalid`, naming the seed and both
volumes, so a refusal costs nothing. `allowFullCopy: true` (`posture.packageCache.allowFullCopy`, or
`sandbox.packageCache.allowFullCopy`; default `false`) accepts the full copy, and the report then
reads `copy`. It changes nothing for a seed on the session directory's volume, and nothing for
`shared`, which copies nothing. Two limits: a host with no clone call at all copies every seed in full
whatever volume it is on, so the check does not apply there; and a seed on the same volume as the
session directory whose filesystem cannot clone is still copied in full and reported `copy`, because
the volume, not the filesystem's capability, is what is known before the copy. A session being
relaunched keeps the copy it has and is not asked again. The copy stops with the create's context: the
per-file copies are killed at once, and one directory clone, which cannot be interrupted, is waited
for (one clone's time, not the whole copy's); either way the session's directory is removed and nothing is left to adopt. **A clone counts at full size in
`state.scratch`,** so that figure stops being a measure of the disk the session really uses.

**Providers, and models, an opencode session may use** (#293, #401) are the operator's decision,
not a field: `FLEET_OPENCODE_PROVIDERS` (comma-separated entries) is the whole allowed set, and
when it is unset the runtime's built-in hosted provider is off — with no credential configured
it is what would otherwise answer, silently. An entry is a provider id (every model on it), or
`provider/<model>` (only that model). To use one paid model on a provider that also serves
models whose terms you do not accept, **name the models you want, exactly**:

```
FLEET_OPENCODE_PROVIDERS=deepseek,opencode/deepseek-v4.1-flash,opencode/deepseek-v4-pro
```

This allows every `deepseek` model and exactly two on `opencode`; every other `opencode` model
is refused. `provider/<glob>` (`*` is the only wildcard) allows the matching models, and
`!provider/<glob>` denies them whatever else allows them — a deny beats any allow. **A name
pattern is not a free-tier or data-retention filter:** the built-in provider's zero-cost models
do not share a suffix (`big-pickle` and `grok-code` carry no `-free`), so `!opencode/*-free`
lets them through. Use a deny for models you know by a stable name, and an exact allowlist to
decide what may be used.

A malformed entry stops the service from starting, naming it, and `muster doctor` shows the
effective policy in the `runtime.opencode.providers` row. The same policy answers at four
points: a create that pins a `model` outside it is `unsupported`, naming the rule that refused
(`denied by !opencode/*-free`, or that the provider is allowed for other models only); a create
that pins **no** model is refused when the model the runtime would pick — the one its
configuration names, else its default for each provider it lists — is outside the policy, or
cannot be learned, and says to pin a model (a policy of providers alone never asks); a create
naming an `agent` that itself pins a model outside the policy is `unsupported` too, naming the
agent, its model and the rule (#402) — the runtime lists an agent's model with the agent, a turn
run as that agent uses it, and the check reads the whole policy, so under a policy of providers
alone it refuses an agent whose model sits on a provider that policy does not allow; and a
turn that still ran on a model outside it reads `state.lastTurn.outcome: "failed"` naming the
provider, the model and the rule. A create with no allowed provider usable on the runtime is
`unsupported` with the reason. Model rules are not written into a session's own
configuration, which can enable whole providers only: they are enforced by these checks,
and a session relaunched after a stricter rule is caught by the last.

**The runtime's helper model** (#402). Besides the session's model the runtime makes helper
calls of its own — measured on the real runtime: the first message of a session makes a
separate call, as its `title` agent, on a small model the runtime picks from the session's
provider (not the session's model, and not one any configuration names), and its `summary`
agent is the same kind of call. No record of a session names it, so no check afterwards can
see it. A policy that judges single models therefore pins it: the session's own configuration
gets `small_model` (the key both helper agents read) set to **the first model the policy names
exactly** — a `provider/<model>` entry with no wildcard that no deny matches — so put the
cheaper of your exact models first. A policy of providers alone writes nothing, because every
model on an allowed provider is already allowed; and a policy that names models only by glob
or by whole provider (`opencode`, `!opencode/*-free`) cannot name one model without a catalog,
so it writes nothing and the runtime keeps picking its own helper model — that case is a gap
this service cannot close from the file, and an operator who needs the helper call judged
writes one exact entry. A helper model the runtime does not list is not an error to it: it
falls back to the session's own model, which the turn-time check judges. Shared mode has no
session configuration, so there the helper model is the runtime's own.

**Which runtime a machine-declared variable reaches** (#294) is the operator's decision, in the
configuration file's `sessionEnv`, not a field of the create. An entry's `appliesTo.runtimes` lists
runtime ids (the `runtime` values of `GET /v1/runtimes`); the entry is provisioned only for sessions
created on one of them. It combines with the other selector as `runtimes` AND `agents`, and an
empty selector means "any". A configuration that still names `markers` is refused when it loads; a
session opened before muster #935 is matched at its next start by its runtime and agent only.
`appliesTo.exceptUnder` (#885) lists absolute folders:
a session whose `cwd` is one of them or below it is outside the entry's reach whatever the other
selectors say, on create, resume and relaunch. **An entry with no `appliesTo.runtimes` reaches
every runtime the machine registers, including one registered later** — scope a credential that
belongs to one runtime. An id the service does not know is a startup error. The same variable name
may be declared more than once only when every entry names `appliesTo.runtimes` and no two lists
share a runtime (#365), so each runtime's sessions get that runtime's own value under the name its
tools read; any other duplicate is a startup error. Reference:
[`session-identity.md`](session-identity.md).

**`conversationId`** (#224) is a caller-chosen UUID that asks the runtime to
start a NEW conversation under it, instead of the driver deriving one after
the fact — so the `201` already carries `conversation` (`known: true`,
`source: "captured"`) rather than making the caller poll `GET .../sessions/{id}`
until the runtime's own record shows up. Mutually exclusive with `resume`
(one starts, the other continues) — sending both is `400`. Must be
UUID-shaped, and `400` if it already names a conversation this machine has on
record for the same `cwd`, so two sessions never end up sharing one
transcript. A runtime with no way to launch under a caller-chosen id, or a
peer that predates the field, answers `unsupported` before anything is
started — the same rule `labels` follows one paragraph up. If a later read's
own resolution disagrees with the id that was requested, `conversation` flips
to a named mismatch (`known: false`) rather than silently keeping either
answer.

**On `opencode`, `conversation` is the runtime's own session id** (#378): every
`201` carries `known: true`, `source: "captured"` and `id` equal to the session's
`id`, because the runtime filed its record under the id its create response
named. The same value is on every listing, on `session.created`, and on a
replayed create. After a service restart it is kept only for a session the
relaunched runtime answers a read for by that id; one that could not be
relaunched reports `known: false` with the reason in `evidence`, never the
remembered id. `capabilities.reportsConversation` says whether a runtime looks.

### `POST …/{id}/input` — send text

```json
{ "text": "…", "submit": true, "resumeIfStranded": false,
  "replaceIfStranded": false, "expect": "<composerDigest>",
  "from": { "agent": "…", "session": "…", "relayOfHuman": false },
  "route": "auto",    // or "terminal", or an enabled module's name
  "turn": "start" }   // or "next": never start a turn (#749)
```

Returns `200` with a **delivery receipt** — always `200`, even on refusal.

```json
{ "outcome": "queued", "reason": "…", "delivery": { "route": "terminal" } }
```

**Answering by number (#638).** A send a session makes with its own credential
records a request: the message's first line reads `[from #<number>: …]`, and the
receipt carries `"reply": {"request": "…", "number": 3}`, or `{"reason": "…"}`
when no reply can come back (the message is delivered all the same). Send
`"expectsReply": false` for a message that wants no answer. Numbers are counted
per machine and never given twice. A held message that carries one stays with
the session it was sent to: it follows a rename, and ends `ended` if that
session closes, even when a new one takes its name.

**Being told that the receiver stopped (#718).** When `reply` also says
`"notice": true`, the sending session need not wait or ask: if the receiver stops
without replying, one line arrives in it as input, labelled `from muster`:

```
request #3: session <id> on <machine> stopped: finished
```

| Last word | The receiving session | The request |
|---|---|---|
| `finished` | ended the turn that took the message, and no helper of it still runs | over |
| `failed` | ended that turn in an error | over |
| `session closed` | has closed | over |
| `usage limit` | was refused for a usage limit; `finished` may still follow | open |
| `waiting for an answer` | is blocked on a prompt a person must answer | open |

- Each is told at most once for a request, also after a restart and across a peer
  that was away. An accepted reply ends the notices.
- `noticeReason` says why only `session closed` can be told for this session: its
  turns cannot be read, on the terminal runtime because this service did not start
  it with its hooks. `notice` absent: nothing
  will be told (`expectsReply: false`, a refused message, a peer that predates it).
- A notice carries none of the receiver's words. They are read with
  [`GET …/final-message`](#get-v1machinesmachinerequestsrequestfinal-message--what-the-receiver-last-wrote-718).

The session id in the path is at most 512 bytes; a longer one is `400` and
nothing is recorded.

**`turn`** (optional, #749) says whether the message may start a turn. `"start"`,
the default, delivers it now, and an idle session starts working on it. `"next"`
never starts one: the service keeps the message and answers `deferred` with a
`holdId`, and the session reads it inside the next turn something else starts (a
working session, in the turn it is running). Use it for news that is not worth
waking a session for.

- An ordinary send made after it is not held back by it. Several waiting
  messages arrive together, oldest first, each with its own sender's line.
- At most 50 messages or 256 KiB wait for one session, one sender having at most
  half of that, and 100 messages or 512 KiB from one sender in all; past that the
  send is `refused`.
- It persists, follows a rename, can be cancelled and expires like any hold
  (`deferredExpiryHours`). `GET …/holds` shows the open ones and, for 24 hours,
  how each ended: an `expired` one was never written.
- A session that cannot take it answers `refused`, or `501 unsupported` where the
  runtime does not declare `deliversNextTurn`. It is never sent as an ordinary
  message instead. A peer that predates the field is answered `501`.
- On the terminal runtime only a session this service started can take one. It is
  read as a turn ends, as a `user` message from the engine's `Stop` hook, and the
  turn goes on for one more step. A message is at most 9300 characters with the
  sender's line.
- `400` with `submit: false`, `resumeIfStranded`, `replaceIfStranded`,
  `expect` or a `route` other than `auto`.
- It is always labelled with its sender, a `human-relay` caller's too.

**`route`** (optional, #184) chooses the delivery path: `"auto"` (the default —
omitted and `""` mean the same), `"terminal"`, or — when the machine has enabled
an optional external delivery module (#185) — that module's name. Anything else
is a `400` naming every accepted value, before any driver is resolved. The
former `"inbox"` route was removed (#600) and is an ordinary unrecognised value:
`400 invalid`, with nothing sent.

- **A live lane is the session's only input path (#257).** A session whose
  `delivery.clientConnected` reads `true` has a live lane: every `/input` is
  delivered by its module or refused with nothing written, and never reaches the
  terminal. `auto` goes to that module for every sender (labelled, except a human
  relay's). `route: "terminal"`, `submit: false`, `resumeIfStranded` and
  `replaceIfStranded` are **`refused`** on such a session, with a `reason` that
  names the lane; send again without them. If the composer holds text that was
  left there, clear it with `discard` (with `expect`) and send again.
  `/discard`, `/keys` and `/respond` are unchanged. On a session with no live
  lane, `auto` goes to the terminal: with the sender label, except from a human
  relay (the message arrives as the user's own turn).
- **`submit` defaults to `true` (#257).** Leave it out and the text is
  submitted; send `"submit": false` only to stage text in the composer, which a
  session with a live lane refuses.
- **`auto` takes the live lane or the terminal (#257).**
- **The label is mandatory for everyone but a human relay, on every route.** If
  you send no `from`, the service labels the message with the one fact it holds —
  the principal you authenticated as, and the machine your request entered — so
  an agent's text is never indistinguishable from a person's. A `from` you send
  is kept as you wrote it. This holds for `route: "terminal"` and a module route
  too: they are labelled, not refused.
- **The human-relay fact is never inferred from anything you set.** No header, no
  `from`, no `relayOfHuman` moves your send onto the human-relay path; it is the
  principal's own configured grant. Across a peer relay it is an assertion the
  owning machine honours only from one of its configured peers — or from anyone,
  on a machine with no principal table, where nothing distinguishes a relay from
  any other bearer. A human relay's `auto` crosses the peer as `auto` and the
  machine that owns the session decides.
- **`route: "terminal"`** forces the composer. It is refused on a session with a
  live lane (above). A caller holding the `human-relay` grant is not labelled; any
  other caller is labelled with its principal when it sends no `from` that prints.
- **`route: "<module>"`** (#185) forces one enabled external delivery module.
  `submit: false`, `resumeIfStranded` or `replaceIfStranded` is a `400`, and when
  the session's module lane is not live right now the receipt is **`refused`**,
  says why and that **nothing was written** — never a quiet fall back to the
  terminal.

**`delivery.route`** names the path that produced the receipt: `terminal`, or
`module` (#185) — in which case `delivery.module` names which. A
module that confirmed the runtime took the message answers **`queued`**, never
`submitted`, and one that wrote it and cannot say whether it landed answers
**`unknown` and is never followed by a second send of the same text on any
path**, for 30 minutes. A lane that keeps enqueuing on an idle
session without a turn ever starting (two sends in a row, #264) is treated as not live:
the session's `delivery` field then reads `terminal` with the reason, and the next send is
carried by the built-in path; messages the module already enqueued may still arrive. It is **absent** when the receipt names no path — a refusal made
before any path was chosen (a busy composer, the runtime-syntax guard,
contradictory flags, a live lane refusing a composer shape), or a peer built
before the field. Treat absent as "not stated"; it is never either value.

**Nothing is sent down a second path.** A module lane that has written *any*
byte and cannot confirm the message ends `unknown` and is **never followed by a
terminal send of the same text.** See the `unknown` row below.

`from` (optional) labels the message with who it comes from, so the receiving
session sees `agent · session · machine` instead of an anonymous message. Leave it
out and — unless you hold the `human-relay` grant, whose messages are never
labelled — the service labels the message for you with the principal you
authenticated as and the machine your request entered (#184): the label is
mandatory for everyone but a human relay, and only its *filling in* is the
service's.

- **`agent` and `session` are your own statement.** The service carries them
  but cannot verify them — under a shared token nothing tells one caller from
  another. Do not treat a label as proof of who sent something.
- **A long sender is cut part by part, not from the end (#760).** The name on
  the line holds 64 code points. When `agent · session · machine` is longer, the
  agent is cut first, then the session, each to no less than 16, and the machine
  only if that is still too long. A cut part ends in `…`.
- **`from.agent` is at most 256 bytes and `from.session` at most 512.** A longer
  one is `400`, and nothing is delivered or stored.
- **`machine` is not yours to set.** The service stamps the machine where your
  request entered the fleet and ignores any value you send. If it cannot
  establish one across a relay, it leaves the machine out.
- **`relayOfHuman: true` adds one line of text and nothing else.** The line says
  the sender *states* it is relaying an instruction from the human operator. It
  is unverified, it grants nothing, and no permission, policy or routing
  decision reads it.
- On the terminal path the label goes on as the first line of the text, as
  `[from: …]`.
- A `resumeIfStranded` retry must repeat the same `from` as well as the same
  text: on the terminal path the stranded text includes the label line.

| `outcome` | Meaning | What to do |
|---|---|---|
| `submitted` | The agent received it — reachable only when the driver's `confirmsDelivery` capability is `true` (see below) | Done |
| `queued` | Accepted, submission unconfirmed | Done |
| `refused` | The driver actively declined; `reason` says why | Read the reason — this is information, not a fault |
| `stalled` | The session reads `working` and has drawn nothing for the whole stall bound (`state.stalled`, #391). **Nothing was written.** Not a `refused`: it does not clear by waiting | Do not send again — recover the session (client guide, *A session that stops drawing*) |
| `ended` | The session's own process exited while the delivery was being confirmed (#411) — typically a `/quit` that worked. `reason` carries the exit status when known; it does not say the text was read. Nothing is kept for the session | **Do not retry** — there is no session to retry on. The structured exit is in `/v1/sessions/closed` |
| `deferred` | The service **accepted** the text and holds it (#588): the session cannot take it now for a cause that clears by itself, so it is queued under `holdId` and written when the session can. **Nothing was written yet** | **Do not resend.** A repeat while the hold is open gets the same hold (a reply is a repeat only of a reply to the same request). Watch `delivery.released` / `delivery.ended` on the session's events, `GET …/holds` lists yours, `DELETE …/holds/{holdId}` cancels one |
| `unknown` | Sent, outcome unverifiable. On `delivery.route: "terminal"` **the text may be sitting unsent** | On the terminal: the service finishes it itself once the session is idle (#589); a retry with `resumeIfStranded: true` is still accepted. On a **module** receipt: do not — the message may have arrived; see below |
| `delivered` | Reserved: the receiving runtime confirmed the message. No send on this build produces it (the peer-message route was removed, #600); an older peer's receipt may still carry it | Done |

**`unknown` on a module lane (#184, #185) means the message may have arrived,
and it will not be sent again.** A write that reached the lane proves only that
bytes were handed over. When the module and the session's transcript cannot
confirm the message, the outcome is `unknown` and the receiver may be holding it,
may not have written it yet, or may have dropped it. For 30 minutes, or until
the message is recorded, every further send of the **same text from the same
sender to the same session** — a `resumeIfStranded` retry, a forced terminal
send — is answered with the same `unknown` and writes nothing on either path,
because sending it again could deliver it twice. **`resumeIfStranded` is a
terminal operation; it is not the way to retry a lane `unknown`.** Read the
session's transcript and wait. Different text, or the same text from another
sender, is a different message and is not held. A reply is a repeat only of a
reply to the same request: the same words answering another request are another
message.

**An `opencode` send the runtime was handed but did not answer for in time is
`unknown`, never `unreachable` (#670).** The runtime starts a turn the moment it
accepts the request — before it answers — so once the prompt POST is on the wire,
a caller whose deadline runs out cannot be told nothing happened. Answering
`unreachable` there is an invitation to retry, and each retry the runtime
accepted starts its own turn: three attempts become three turns for one intended
message. So the service holds the send itself, outlives your deadline, and
answers the receipt `unknown` (`delivery.route: "module"`) rather than a 504. A
repeat of the same text, from the same sender to the same session, joins the
first send instead of reaching the runtime again — the same rule as any module
`unknown` above, and here too a reply is a repeat only of a reply to the same
request. A runtime the service **could not reach at all**, where
nothing was written, is still `unreachable` (504, `retryable: true`) here,
carrying `reason: "runtime-silent"`; that caller's remedy really is to send
again.

**Two refusals worth recognising by their `reason` (#180):**

- A `reason` beginning **`composer busy, retryable: `** means another
  delivery, respond or discard held the session's composer until your own
  deadline ran out. Nothing was done; the condition is transient — retry.
  A `respond` takes priority over a send waiting on the same composer.
- Text beginning with **`/`** is a command to the runtime, not a message, and
  is refused — except `/rename`, which any caller may send, `/rc` and
  `/remote-control`, which need the `remote-control` or `human-relay` grant
  unless the machine opted out (next item), and any command from a caller holding
  the `human-relay` grant.
  Like the `!` refusal, it is judged after leading invisible characters are
  skipped.
- **`/rc` and `/remote-control` need a grant of their own (#272, on by default
  since #275).** `input` delivers those two only to a caller holding
  `remote-control` (the grant of `POST …/remote-control`) or `human-relay`; a
  caller holding only `send` is refused, and the `reason` names both grants. The
  gate is the `gateRemoteControlInput` setting in the config file: **absent
  means on**, including on a machine with no config file. Only an explicit
  `"gateRemoteControlInput": false` turns it off, which restores the earlier
  behaviour where `send` alone is enough; that setting is read at start, so a
  change needs a restart. #272 shipped it off for one release so a client still
  typing the command through `input` had time to move to the verb; #275 flipped
  the default after that notice. A client shared by people and automation should
  call the verb with a `remote-control` principal rather than be given
  `human-relay`. A machine with no principal table has one shared token, which
  counts as holding the grant, so the gate only bites where principals are
  configured.

**`submitted` is not one of the outcomes `input` can return today.** Every driver
in this fleet reports `confirmsDelivery: false` on `/v1/runtimes` — none can
distinguish "the agent received it" from "the runtime accepted it" — so a
confirmed delivery through `input`, including a confirmed `resumeIfStranded`
retry, reports `queued` instead. `submitted` stays real: it is what `respond`
and `keys()` report for a keystroke that visibly changed the screen, which is
evidence `input`'s own confirmation (the composer emptying) does not have. A
client that keys on `submitted` from `input`, or loops until it sees one,
waits forever — check `confirmsDelivery` before writing that client rule, not
this table alone.

`resumeIfStranded` completes a delivery the service itself attempted and lost
confirmation of. It only ever resubmits text the service's own record says it
placed there — never text a human typed.

**The draft rule (#180).** The service never clears or submits text sitting in
a session's composer unless **(a)** its own record proves the text is its own
stranded delivery, or **(b)** the call carries `expect` — the composer's
current digest, as a session read reports it in `composerDigest` — proving the
caller saw exactly what it is asking to have cleared. Otherwise the call is
`refused` and the text stays: it may be a person's draft. The flags alone are
a wish, never proof.

- `resumeIfStranded` finishes the service's own stranded delivery when its
  record still matches the composer. When the live record has lapsed (it is
  kept 30 minutes) the service keeps a longer-lived record of the text it
  placed, and if the composer still holds exactly that text, the call clears
  it and delivers this call's text — muster #135's case, still covered.
- `replaceIfStranded` clears the service's own stranded delivery and
  delivers this call's text instead. For any composer the service cannot
  prove is its own, it needs `expect`.
- An `expect` that does not match the composer as it is now refuses — it
  changed after it was read, possibly because a person typed into it.

A refusal under this rule names the composer's current digest and both ways
forward: send again with `replaceIfStranded` and that `expect`, or `discard`
it. `expect` has no effect without one of the two flags, and it never
permits anything by itself — it is compared with the composer at the moment
of acting.

> A `POST` to `/input` is not the same thing as an instruction delivered. If you
> write one client rule from this document, make it: read the outcome.

### `POST /v1/machines/{machine}/requests/{request}/input` — reply (#638)

`{"text": "…"}`, with the same delivery receipt as a send. `{machine}` is the
machine the request came from, `{request}` its id. The text reaches the session
that sent the request, even if it has been renamed; `404` `sender-closed` if it
has closed, `404` `no-such-request` if this caller has no such request, and `409`
`relaunching` (retryable) while a paced relaunch is replacing that session. A session
credential may only answer a request it received.

### `GET /v1/machines/{machine}/requests/{request}/final-message` — what the receiver last wrote (#718)

For the session that sent the request (`{machine}` is its own machine, `{request}`
the id in the receipt's `reply`), once the receiver stopped without replying:

```json
{ "status": "answer", "text": "…", "truncated": true }
{ "status": "not_finished", "reason": "…" }
{ "status": "no_answer", "reason": "…" }
```

The text is the last thing the receiver wrote **in the turn that took the
message**, copied when that turn ended: at most 16 KiB, `truncated` when it was
longer, and kept no longer than the request (30 days; the oldest go first when a
machine keeps many). `no_answer` is a real answer: that turn's words were for
somebody else's message too, the message only joined a turn that was already
running, the turn failed, or the receiver did reply. Any other caller is told
`404` `no-such-request`.

`POST …/requests/{request}/stop`, body `{"reason": "finished"}`, is what the
receiver's machine calls on the sender's. A client has no use for it.

### `POST /v1/mcp` — tools for a session (#638)

The Model Context Protocol over streamable HTTP, on loopback only, authenticated
by a session's own credential. Tools: `list_sessions()`,
`send_message(session, text, machine?, expectsReply?, turn?)`, `reply(number, text)`,
`read_answer(number, machine?)`.
An agent answers by number with `reply`; it needs no address. Only a message's
first line carries the service's number. The full contract, and what each tool
call is served as, is in [the specification](spec/api-http.md), §3.4.

To connect a client, give it the URL `http://127.0.0.1:<port>/v1/mcp` with the
header `Authorization: Bearer <token>`, the token read from the file named by
`MUSTER_SESSION_TOKEN_FILE`. It needs `sessionCredentials` on (see
[install.md](install.md)).

A session of the terminal runtime (muster #640) or an `opencode` one in isolated
mode (muster #639) needs none of that: it is given this endpoint when it is
started, and its state says so in `messagingTool` (`{"available", "reason"?}`;
absent = the driver does not say). So are the `acp` and `codex` runtimes'.

A token that has just been minted, for a session that does not have an id yet,
may connect and list the tools; a tool call with it answers a tool result of kind
`unreachable` saying the session is still starting.

**A bound on messages between sessions (muster #750).** The machine that owns a
session accepts at most `sessionMessagesPerHour` messages (default 20) into it
from other sessions in a rolling hour. One more is kept for the session's next
turn with a receipt of outcome `deferred`, `limited: true` and a `holdId`; the
reason names the bound. The receiving session's `state.messageLimit` says when
the bound was reached and how many messages are kept, and one `session.limited`
event announces the occurrence. A person's message is not counted, goes at once,
and clears the count. The bound counts only sends made with a session's own
credential, so it does nothing while `sessionCredentials` is off. Set the bound
per machine in the config file as a whole number `1`–`1000` or `"off"`; it is
read at start.

### `POST …/{id}/respond` — answer a blocked session

```json
{ "choice": 2, "cancel": false, "nonce": "…" }
```

`choice` is **1-based**, matching the order of `prompt.options`; `0` accepts
whatever is currently highlighted. Returns the same delivery receipt as `input`.

The `nonce` comes from `state.prompt.nonce` on the session you just read, and
changes whenever the prompt changes. Send it always. If it no longer matches,
the driver refuses rather than applying your answer by index to a question that
has changed underneath you — which is the entire reason it exists. A `codex`
approval refuses a `choice` without one, because every such prompt has the same
options. There `choice` 1 is always `Refuse` and 2 is `Allow`. On a call that
cannot be shown in full `Refuse` is the only one, and a `choice` of 2 is refused
with nothing sent. Other runtimes have an order of their own: read the options.
An `acp` request refuses a `choice` without a nonce too.

On a numbered menu the choice is delivered as its digit. On a menu whose options
carry no numbers (the runtime paints the folder-trust question that way), a digit
is inert, so the highlight is moved with arrow keys, re-read, and confirmed only
once it sits on the chosen row. If the highlight does not arrive, the receipt is
`unknown`, nothing is confirmed, and the prompt stays up (the highlight may have
moved).

A question drawn beside a preview pane is answered in two keys, because a digit
there only moves the highlight: the driver presses the digit, reads that the
highlight sits on the chosen row, and only then presses Enter, each key in its own
call (the runtime keeps one key of several sent together). `options` are the list's
labels alone — the pane is cut off and a wrapped label is one string — and the
receipt names which question of a tabbed dialog it answered. If the highlight does
not arrive the receipt is `unknown` and nothing is confirmed.

**Tabbed dialogs** (two or more questions) report their tab bar, so a client can
draw "question 2 of 4" and what the others are called:

```json
"tabs": [ {"header": "Layout",  "state": "answered"},
          {"header": "Theme",   "state": "current"},
          {"header": "Density", "state": "pending"} ],
"tab": 1
```

`tabs` lists the question tabs in bar order (the runtime's own `Submit` tab is not
a question and is left out); `state` is `answered`, `current` or `pending`; `tab`
is the 0-based index of the current one — `0` is a value, not an absence. This is
only the bar: another tab's question and options are not drawn until it is
current, so they are not here. Both fields fail to absent — on a single-question
dialog, on a bar whose highlighted tab cannot be read, and on a peer built before
they existed — so check for `tabs` before drawing progress. On the review screen
(the highlight on `Submit`) `tabs` is present and `tab` is not. Answering is
unchanged: `respond` answers the current tab, with the nonce the same read gave.

**What a prompt shows beyond its option labels.** Two fields, both additive:

- **A tool-permission dialog reports the call** (#323). `question` holds the tool's
  title and the command being approved, then the ask — for example `Bash command
  touch … && echo done This command requires approval Do you want to proceed?` —
  and `kind` is `tool-permission`. Show it; do not parse it. Two calls that share a
  leading word have different nonces.
  When the dialog is taller than the screen and its opening rule is above the
  capture, its footer still anchors the question from the top of the capture
  (#581): the hook's reason is kept while it fits in the 32-row bound, and the
  runtime's `[settings] Edit settings.json to update hooks` row is chrome, not
  part of the question. `questionLines` carries the same rows with their line
  breaks (fall back to `question` when absent), and `questionPartial: true` says
  the start of the question is not known, so earlier rows may be missing — its
  top was above the capture, or a dialog with nothing marking where it began
  kept only its last rows — show that the question is partial and offer the raw
  screen. Neither field is part of `nonce`.
- **A permission dialog's auto-deny countdown is a field, not text** (#353). Recent
  runtime versions add an unattended-session row to a tool-permission dialog
  ("will automatically deny this request in 1:13", and in later versions
  "will automatically block this request in 1:08" — it is recognised by its
  shape, `automatically <word> this request in <clock>`, so a reworded verb is
  still read, and `autoDenyAt` keeps its name). It is left out of `question`
  and out of `nonce` — it changes every second while the dialog does not, so a
  nonce that carried it could never be answered — and reported as
  `prompt.autoDenyAt` (RFC 3339, the deadline computed when the screen was read).
  Show "auto-denied in 1:13" from it, and use it to tell a denial by the clock
  from an answer someone gave. A `respond` carrying a nonce read a few seconds
  earlier still matches the same dialog. Absent when the dialog shows no
  countdown, and on a peer that predates it.
- **`optionDetails`** (#324) is one `{label, description?, preview?}` per entry of
  `options`, same order: the description the agent wrote under each option, and
  the preview pane's text on the highlighted option only.

```json
"options": ["Path A", "Path B"],
"optionDetails": [ {"label": "Path A", "description": "Full rewrite, slower but clean"},
                   {"label": "Path B", "description": "Small patch, ships today"} ]
```

It fails to absent — check for it, and fall back to `options`. It is not part of
`nonce`, and while the question is open it is the only place the descriptions
exist: the transcript does not carry the question until it is answered.

- **`contentSource: "hook"`** and **`contentAt`** (#663) say the prompt's words
  were taken from the runtime's own report of the call, not from the screen
  alone. A runtime started by this service tells it, through a hook, what it is
  about to ask; while the dialog on screen shows that very thing, the words come
  from the report. The screen still decides that a dialog is open, its highlight
  and its `nonce`. What it covers: an `AskUserQuestion` call (`question`,
  `questionLines`, `options`, their descriptions), a `Bash` permission (the
  command as written, whole even where the dialog cuts it off), and a new file
  whose dialog is cut off (the whole file). Every other dialog is read from the
  screen. So is a sandboxed session's, a session this service did not start, any
  dialog the report does not match, and a dialog that two waiting requests fit
  with different words. Absent means the screen.

**Multi-select questions** report `prompt.multiSelect: true`; their leading
options are checkboxes, painted `[ ] Label` / `[✔] Label`. Answer them with a set
instead of `choice`:

```json
{ "choices": [1, 3], "nonce": "…" }
```

The runtime draws a question card in two designs, and a session can show either:
one opens with `←  ☐ <header>  ✔ Submit  →` (or one `☐` chip) and ends its boxes
with a `Chat about this` row, the other opens with `Ask · <header>` (or
`Ask  <tabs>  Submit`) and ends them with its own `Submit`/`Next` row. The fields
read the same on both.

The driver ticks exactly those boxes and clears the rest, flipping only the
ones that differ and reading each flip back, then moves the dialog one step on
— to the next question, or to its review screen — and stops there. The answers
are handed over only when you answer that review screen (its options are
`Submit answers` and `Cancel`) with `{"choice": 1, "nonce": "…"}` and its own
nonce. **One card has no review screen:** a lone multi-select question of the
second design. Its one step on is its own `Submit` row, so that call hands the
answers in, the card leaves the screen, and the receipt says so. `choice` on a
checkbox row, and accepting the highlighted row, are refused on a multi-select
question: each would flip one box and answer nothing. `choices` is a `400` when
empty, repeated, below 1, or combined with `choice` or `cancel`. Send it only to
a prompt reporting `multiSelect` — an older peer never reports the field, and
would read the rest of the body as "accept the highlighted option".

**Answering in your own words.** Every question an agent asks also offers a
free-text row, the runtime's `Type something` (`Type something else` on the
second design). A question that offers it
reports `prompt.freeText: true`, and `respond` takes the text to type into it:

```json
{ "text": "a flat white, oat milk", "nonce": "…" }
```

The driver puts the highlight on that row, types `text` into it, reads the row
back to prove the text arrived, and only then confirms. `submitted` means the
answered question has left the screen — the next question of a tabbed dialog, its
review screen, or nothing. The receipt reports how many bytes were typed and
never the text itself. It works on all three shapes:

- **A single-select question** (alone, or one tab of a multi-question dialog):
  the text is the whole answer, and confirming it moves the dialog on exactly as
  a `choice` does — after the last question that is the review screen, which is
  answered with `{"choice": 1, "nonce": "…"}` like any other.
- **A multi-select question**: send `text` together with `choices` to tick those
  boxes *and* fill the free-text row (`{"choices": [1, 3], "text": "durian",
  "nonce": "…"}`), or `text` alone for an answer with no box ticked — the set
  names the end state, so a box that was ticked is cleared. The dialog moves one
  step on and stops there, as `choices` does. Typing ticks the free-text row's
  own box; that is what hands the text over.
- **`text` cannot be combined with `choice` or `cancel`**; that, an empty or
  blank `text`, and a `text` over the same byte limit `input` is held to
  (`maxInputBytes`, 32768 by default) are each a `400`, before any driver sees
  the body.

Rules that follow from how the row behaves on the one runtime measured:

- **Send `text` only to a prompt reporting `freeText: true`.** A peer built
  before `text` existed never reports the field, would ignore `text`, and would
  read the rest of the body as "accept the highlighted option". Following the
  rule makes the field its own capability check. It is reported only for the
  shapes measured: not on an unnumbered menu, beside a preview pane, on a review
  screen, or on a list of checkboxes the driver does not recognise as
  multi-select.
- **An empty answer is never sent.** Confirming the free-text field while it is
  empty does not answer with nothing: the runtime treats it as declining the
  *whole* dialog, every question in it. That is why an empty or blank `text` is a
  `400`, why text that is empty once control characters and surrounding
  whitespace are removed is refused, and why Enter is only ever pressed after the
  row has been read back showing the text. A paste that did not land — or landed
  altered — is `unknown`, with nothing confirmed.
- **A filled row on the second design reads as one more checkbox** of a
  multi-select question, as it does on the first: `multiSelect` stays, `freeText`
  goes, and `choices` may name it to keep it ticked or leave it out to clear it.
- **Once a row holds text it is no longer offered.** The row can only be found by
  its placeholder, so after text is typed — by a person, or by an earlier attempt
  that ended `unknown` — `freeText` is absent and `text` is refused rather than
  typed over. Answer that prompt with `choice` (`0` accepts the highlighted row,
  which submits the text that is there) or `cancel`.
- **Escaping.** The text goes through the same sanitiser `input` uses — control
  bytes and paste-bracket escapes are dropped — and surrounding whitespace is
  trimmed; newlines inside the text are kept, and continue on rows of the field.
  Unlike `input`, a leading `!` or `/` is *not* refused: the composer reads those
  as its own syntax, and the answer field was measured not to (both arrive as
  plain text — `/var/log/app` is an ordinary answer).
- **Long text.** The field grows with the text and the dialog is read from the
  bottom of the screen, so an answer that wraps over many rows can push the
  question out of what the driver reads. The read-back then fails, nothing is
  confirmed, and the field may still hold the text; `keys` can reach a dialog
  `respond` cannot classify. Keep answers short.

`respond` refuses when it sees no prompt it recognises. That refusal is its
safety property, and it is why raw keys are a separate endpoint rather than a
flag here.

**An env file, under `bypass`** (#882). The runtime asks before it reads a file
named `*.env` or `*.env.*`, one in the working directory included. A `bypass` or
`auto` session's own configuration allows both, so the read goes through and the
session does not stop at `waiting_input`. A `deny` for such a file that the
project or an agent writes still wins. Without `bypass` or `auto` the runtime
still asks. The same holds for an `acp` session that runs this runtime (#976).

**A repeated call, under `bypass`** (#966). The 1.x line asks (`doom_loop`) when
one model answer holds the same tool call three times over. A `bypass` or `auto`
session's own configuration allows it, so the calls run and the session does not
stop at `waiting_input`. The question only ever counted the calls of one answer
(measured on 1.19.6): a model repeating a call answer after answer was never
asked about it. Without `bypass` or `auto` the runtime still asks. The same holds
for an `acp` session that runs this runtime (#976).

**A path outside the working directory, under `bypass`** (#298). The runtime asks
separately before a tool names a path outside the working directory directly, and
an unattended session would stop there. Inside a sandbox that ask protects
nothing — the same path reached through a shell is refused by the sandbox and the
turn goes on — so a `bypass` session's own configuration answers it in advance:
every path the sandbox opens (the working directory, the session's own directory,
`readPaths`, `writePaths`, the package cache and the read-only system roots) is
allowed, and every other path is denied. A deny is an error the model reads and
the turn continues; the session never reads `waiting_input` for it. A `bypass`
session with no sandbox is configured to allow every outside path as well, so it
is not asked either: with no sandbox the `send`-gated grant is the boundary, as for
the terminal runtime (muster #655). Without `bypass` nothing changes, and an ask
there still reads as blocked, below.

Which prompts a runtime answers is `capabilities.respond` in `/v1/runtimes`
(#379): a prompt is answerable when its `kind` is in `kinds`, or when it has no
`kind` and `unclassified` is `true`.

**A tool-permission ask on an opencode session** (#296). A session parked on one
reads `waiting_input` with `prompt.kind: "tool-permission"`, and answering it is
the same call, sent to the runtime's own permission-reply endpoint:

```json
"prompt": { "question": "the runtime is asking permission to use bash: make test",
            "options": ["Allow once", "Allow always", "Reject"],
            "kind": "tool-permission", "nonce": "per_…" }
```

```json
{ "choice": 1, "nonce": "per_…" }
```

- **`choice` names the answer**: `1` allow once, `2` allow always (the runtime's
  own meaning: the patterns the ask offers are approved for the rest of that
  session), `3` reject. `submitted` means the runtime processed the reply and the
  turn moves on; a reject ends the turn the way the runtime ends it.
- **Nothing is answered by default.** `choice: 0` is refused — nothing is
  highlighted, and the one default available is to run a tool nobody read — as
  are `cancel` (to dismiss is to reject, which you say with `choice: 3`),
  `choices` and `text`. A refusal sends nothing.
- **The nonce is the ask's own id**, which the runtime does not reuse. An answer
  carrying the nonce of an ask that has since been resolved is refused, never
  applied to the next ask; so is one that crossed a resolution in flight. Send it
  always: without it the answer lands on the ask pending at that moment, and the
  receipt says nothing verified it.
- **Only this session's ask is ever answered**, and a session with nothing
  pending is refused rather than queued.
- **A list of asks or questions that could not be read is an error**, not a
  refusal: an unasked question is not the answer "none".

**A question on an `opencode` session** (muster #812). The agent's own question
reads `waiting_input` with a prompt that has no `kind`, on both runtime lines,
and `respond` answers it with the fields any question takes: `choice`, `choices`
on a `multiSelect` prompt, `text` on a `freeText` one, and `cancel`.

```json
{ "prompt": { "question": "Which targets?", "options": ["[ ] linux", "[ ] darwin", "[ ] Type something"],
              "multiSelect": true, "freeText": true, "nonce": "que_…#1",
              "tabs": [ { "header": "Scope", "state": "answered" }, { "header": "Targets", "state": "current" } ],
              "tab": 1 } }
```

```json
{ "choices": [1, 2], "nonce": "que_…#1" }
```

- **One question at a time.** An ask can hold several. Each is its own prompt
  with its own nonce, and `submitted` on an earlier one means the answer is
  **kept by this service; the runtime has been told nothing yet**. All of them
  are handed over together with the last, and there is no review step. A service
  restart before that loses what was kept, and the prompt reads question 1 again.
- **The nonce is required when an ask holds several questions**: without it a
  resent answer would land on the next one. A lone question takes an answer
  without it, and the receipt says nothing verified it.
- **Nothing is picked that was not named.** A bare `choice` on a multi-select
  question, the free-text row named by number, `text` where the question takes
  none, or no answer at all is `refused` and nothing is sent.
- **`cancel` dismisses the whole ask**, at any of its questions, and the runtime
  ends the question tool as dismissed.
- **If the runtime refuses the final reply**, nothing was applied, the kept
  answers are dropped and the ask reads from question 1. If it cannot be reached
  or fails, the answers stay and the same call can be made again.
- **A question in a form this driver cannot read** is not half-shown: the session
  reads `working`, `evidence` says so, `respond` answers `unsupported` and
  `interrupt` is how to leave it.
- A permission ask is shown before a question.

**A permission request on an `acp` session** (muster #894). Where the agent asks
before a call (its own configuration decides, in permission mode `default`), the
session reads `waiting_input` with `prompt.kind: "tool-permission"`:

```json
"prompt": { "question": "The agent asks for permission for a call (kind execute): …",
            "questionLines": ["The agent asks for permission for a call (kind execute):",
                              "    make test", "Its input:", "    {",
                              "      \"command\": \"make test\"", "    }"],
            "options": ["Allow once", "Always allow", "Reject"],
            "kind": "tool-permission", "nonce": "…" }
```

- **The options are the agent's own, in its order**: read them, a `choice` of `1`
  is not the same on every runtime. What "always" widens is the agent's own
  meaning; the guard judges every call all the same.
- **`choice` needs the `nonce`**, and `cancel` (refuse, choosing none of the
  options) does not. A nonce that does not match is `refused`: the text of an
  open request can change, and then the nonce does. Nothing is highlighted, so
  `choice: 0` is refused, as are `text` and `choices`. A refusal writes nothing.
- **The receipt is `queued`** once the answer was written to the agent's input.
  The protocol has no acknowledgement; read the session's state for what followed.
- **A call too long to show** has its middle left out, and the question says how
  much. It can still be allowed.
- Several requests are shown one at a time, the oldest first. One that is pending
  over a restart of the service keeps its nonce. An interrupt answers every
  pending request `cancelled`.

### `POST …/{id}/keys` — one raw key

```json
{ "key": "Down" }
```

One of `Up`, `Down`, `Left`, `Right`, `Enter`, `Escape`, `BTab` — anything else
is a `400` that names the valid set. Requires `?expect=<digest>` from a prior read; a
stale digest is a `409`. Which digest depends on what the composer holds **right
now**, decided before the check runs: `?expect=<composerDigest>` when the
composer holds unsent text (the same value a read publishes as
`state.composerDigest`, and the same one `discard` corroborates against) or
`?expect=<screenDigest>` when it is empty (`state.screenDigest`). Sending the
wrong one back is indistinguishable from a genuine race — both fail the same
`409` — so read `state` immediately beforehand and use whichever digest it
reports for the composer's current state, not whichever one you last happened to
have. For full-screen dialogs `respond` cannot classify. Its own grant,
deliberately not folded into `send`.

**`BTab` — Shift+Tab — changes what the session may do, and any principal
holding `keys` can send it.** On an idle composer the runtime uses it to cycle
its permission mode (default, accept edits, plan, auto…), which is the only way
to reach most of them without a person at the terminal (muster #188). Some
of those modes let the agent act **unattended** with less asking, so pressing
`BTab` can *escalate* a session, and which mode a press lands in is the
runtime's own cycle — this service neither reads nor chooses it. There is
deliberately **no separate grant** for it, and none that tells escalating from
de-escalating: `keys` is the whole permission. Grant `keys` only to a principal
you would trust to loosen any session it can reach — over a peer relay that is
the principal holding `keys` on the machine that runs the session.

Whether a running session's mode can be changed at all, and by what, is
`capabilities.permissionModeChange` in `/v1/runtimes` (#379): `{"live": true,
"via": "keys"}` here, `{"live": false}` on a runtime that fixes the mode at create.

What to expect from a `BTab`, since it is not a dialog key:

- **It is not a mode setter.** One request is one press. `submitted` means the
  screen changed under the key — not that the mode changed, and not which mode
  the session is in now. `unknown` (the receipt outcome) means the screen did not
  change (the press was swallowed, or there was nothing to cycle). To reach a
  named mode, read `state.permissionMode` after each press and repeat, re-reading
  `state` for a fresh digest between presses; stop on a `permissionMode` of
  `unknown`, and never count presses — the runtime's cycle skips modes a build
  does not offer (#194).
- **It is not refused on an idle, empty composer** — unlike the four arrow keys,
  which are, because there they drive the runtime's own interface. An idle
  composer is exactly where `BTab` is for.
- **Every other refusal applies to it**, unchanged: a composer holding unsent
  text (the refusal is by screen state, not by which key could do harm there),
  a prompt `respond` can answer, a composer taller than the capture window, a
  missing or stale `expect`. A prompt is answered through `respond`, so a mode
  is never reached by pressing `BTab` at a prompt this service recognises.
- **An older service answers `400`** for `BTab` and names the keys it does
  deliver — across a peer relay, the machine that runs the session decides.

### `POST …/{id}/discard`

Clears unsent composer text without submitting it. Requires
`?expect=<composerDigest>` when the composer is non-empty. `202`.

If a prior call already came back `409` naming this exact residue
proven-futile, retry with `&force=true` on the SAME `?expect=` — this reaches
for a stronger clear mechanism than the ordinary pass. `force` never relaxes
`expect`; it has no effect before a prior call has actually proven this
residue futile. `DELETE …/{id}` still works but should not be needed for a
stuck composer alone (muster#136).

A `409` saying the composer is **taller than the capture window or reaches
above the visible pane** is different: retrying with any `expect` or `force`
gets the same refusal, and `input`/`keys` refuse the same state. Stop retrying
and have a person read or clear the composer at the pane (muster#149,
#169).

### `POST …/{id}/rename`

```json
{ "name": "new-name" }
```

Changes the session's **name**. Every runtime that runs sessions serves it
(`renames: true` in the runtime's capabilities). What happens to the id depends on
the runtime:

- **A runtime with ids of its own** (`opencode`, `codex`, `acp`): **the id stays**
  and only the name changes. The `202` carries it as `id`; the session keeps its
  labels, held messages and credential. `session.renamed` carries `id`, `name` and
  `previousName`, and no `from`/`to`.
- **The terminal runtime**: the resolved name *is* the id today, so **a rename moves
  the id too** — the `202` carries no `id`, a subscriber filtering by id must re-key
  on `session.renamed`'s `to`, and the old id can be taken again by a later session,
  so a client that keeps addressing the id it held loses the session.

Carry `?startedAt=` exactly as you would for a delete.

A name already in use on the machine is refused `409`. Where the id stays, a name
that is not UTF-8, holds a control character or is longer than 512 bytes is refused
`400`; names are never cleaned or numbered. A name a session only used to have is
free to take.

> **The id and the name.** A contract that makes the id service-minted, opaque,
> fixed for the session's life, and separate from the name — so a rename changes
> only the name and a subscriber that filters by id never re-keys — is recorded
> in [ADR 870](adr/870-a-session-has-a-fixed-id-made-by-the-service-and-a-separate-name.md)
> and built in stages by #871–#873. **#871**: a call addressed through
> a name the session used to hold is resolved to the session — an old name is an
> address — and the five verbs `close`, `discard`, `keys`, `rename` and
> `interrupt` are refused `409 stale-name` through one (the other verbs act); a
> read carries `previousNames` and a receipt carries the `Fleet-Name-Moved` header.
> **#872**: the service holds the name of a session whose id is fixed. **#873**:
> with `FLEET_TMUX_FIXED_IDS=on` a new terminal session has a service-minted fixed
> id; with it off, its id is its name, as before.

`202`, with the name half and the title half reported separately:

```json
{
  "accepted": true,
  "id": "ses_…",
  "title": { "status": "synced", "evidence": "…", "receipt": { "outcome": "queued" } }
}
```

The name half (`accepted`) is unconditional and synchronous. `title` is a
SEPARATE fact (muster#222): on a runtime that keeps its own idea of a
title apart from the name — the transcript a title-reconciling client would
otherwise trust more than this API — whether that title was brought to the
new name too, confirmed from the runtime's own record, never the screen.
Four states, and a caller must treat them differently:

- `"synced"` — done; nothing further to do.
- `"pending"` — sent, not yet confirmed either way within this call's own
  time budget. Retry by **renaming to the same name again** — that
  re-attempts only the title half, since the name has nothing left to change.
- `"failed"` — did not happen and will not without acting again: most often
  a busy or stranded composer refused the delivery under the same rules
  `/input` already applies (nothing a person typed is ever overwritten —
  see `receipt.reason`). Retry the same way as `pending`.
- `"not_applicable"` — this session's runtime keeps no title of its own
  apart from its name; there is nothing for this half to do.

`title` **absent** (the key missing entirely) means nothing is stated about
the runtime's title at all — a peer built before this field existed. Never
read absence as `"not_applicable"`; a consumer must tell the two apart
(§5.7).

`receipt` is the title-sync delivery's own `outcome`/`reason`, in the exact
vocabulary an ordinary `/input` call already returns — present whenever a
delivery was actually attempted, absent when nothing was ever sent (an
unusable name, or no session found to address). `opencode` takes its title over its
own API, so it has no `receipt`; a session that is not running reports `failed`
rather than being started. `codex` and `acp` keep no title: `not_applicable`.

### `POST …/{id}/labels`

```json
{ "labels": { "issue": "153", "old": null } }
```

Merges: a string sets a key, `null` deletes it, anything not named stays. The
bounds apply to the result. Send `?startedAt=` so a session replaced since you
looked is refused `409` instead of silently labelled. Needs the `label` grant —
not `rename`.
`200` with the whole session. Announced as `session.labels` with the complete
map. Labels follow a rename and are forgotten when the session closes.

### `POST …/{id}/remote-control`

```json
{ "enabled": true }
```

Turns a **running** session's remote control on or off. `enabled` is required — a
missing one is `400`, because a default here would be a default for publishing a
session off the machine. `202`, `{"accepted": true}`: intent only. The
confirmation is the session's `state.controlChannel` changing, delivered as a
`session.state` event.

- **`enabled: true` on a `failed` channel is the reconnect** — there is no
  separate verb. ⚠️ That path (disconnect, then enable again) joins two steps that
  were each measured live, but a `failed` channel could not be induced to measure
  the whole of it.
- **Already in the requested state is a no-op that answers `202`.** This is not
  politeness: on the runtime measured, the command that turns remote control on
  *opens a disconnect dialog* when it is already on, so the driver reads the
  channel first and never sends it blind.
- **`409` (retryable) when it cannot act safely:** the channel's state could not
  be read, the session is not idle, a prompt is open, or the composer holds
  unsent text. Nothing was changed; read the session and try again. A dialog the
  call opened is always dismissed before it returns. The dialog is found by its
  own footer, never by lines of the session's transcript above it. A prompt that
  appears after the command but offers no *Disconnect this session* option is
  not answered: the call keeps looking for the dialog for its whole window (six
  seconds), then dismisses what still stands and answers `409` naming the option
  labels it saw. A prompt that is gone again by then is left alone.
- **`501` `unsupported`** from a runtime that does not declare
  `capabilities.remoteControl`, and for `enabled:false` where `off` is `false`.
  A peer built before the route answers the same way, never `404`.
- **Grant: `remote-control`, its own, denied by default.** Turning it on makes
  the session drivable from off the machine — an exposure change, not an input —
  so neither `send` nor `keys` implies it, and the refusal names it. A call to a
  peer additionally needs `relay` here, and the `remote-control` grant on the
  peer.
- **`/input` carried the older workaround, and a setting closes it (#272, on by
  default since #275).** The runtime's own slash command (`/rc`,
  `/remote-control`) is delivered through `input` only to a caller holding
  `remote-control` or `human-relay` (see `POST …/input`), unless the machine sets
  `gateRemoteControlInput: false` in its config file. ⚠️ A machine that has set
  it to `false` has made the grant advisory again: any caller holding `send` can
  turn remote control on there by typing the command. The verb's own command is
  unaffected by the setting — it is the grant-checked path.
  Across a peer the fact travels as an assertion from a configured peer that
  itself holds `remote-control`, so a caller who may only `send` through a peer
  cannot ride the peer's grant.

### `POST …/{id}/model` and `POST …/{id}/effort`

```json
{ "model": "sonnet" }
{ "effort": "high" }
```

Switch a **running** session's model, or its effort level (#526). The runtime
changes both through slash commands; `input` refuses a leading `/` unless the
caller holds `human-relay`, which is far wider than a picker needs. These verbs
are the narrow alternative: each is its own grant (`model`, `effort`), neither is
`human-relay`, and a holder of them can type that one command and no other
(`input` still refuses every other slash command).

- **On the Claude Code runtime the switch also moves the default** (#847,
  measured on CLI 2.1.358). The runtime saves the value in the user-level
  `settings.json` as the default for new sessions, those started outside this
  service included, and an account folder's file is a link to the default one, so
  the default moves for every account that shares it. `/model` saves the value, and a later
  session that names no `model` starts on it (one with `isolateConfiguration`
  writes it but does not read it). `/effort` saves `low` to `xhigh`, clears the
  saved level on `auto` and keeps `max` and `ultracode` to the session; in the
  measurement a later session did not start at the saved level, so rely on it
  neither way. Running sessions keep their own. The runtime has no typed switch
  for one session only. Grant `model` and `effort` on that understanding, and
  name `model` on a create that must not be moved.

- **Read `capabilities.switch` first.** `{ "model": { "values": [...] }, "effort":
  { "values": [...] } }`. A field is absent for a setting the runtime cannot
  switch, so hide that picker; the whole key is absent for a runtime that can
  switch neither. The lists are **closed**, unlike `models`, which a create may go
  beyond. For the Claude Code runtime the model values are its declared models
  (the `models` config key, else every alias its CLI documents), and the effort values
  are the `efforts` config key — **absent unless the operator declared it**, since
  the service cannot read the CLI's own set. Only values that are plain tokens
  (letters, digits and `. _ : [ ] -`, starting with a letter or digit, up to 128
  characters) are offered, because the value is typed into the session.
- **An `acp` runtime** (#936) declares the switch once its models have been read after a
  start of the service (`501` until then). It sends the value to its agent as data, so it takes what it
  lists, a `provider/model` id too (up to 128 bytes, no space). The agent's answer
  confirms the switch (`submitted`), it is refused while a turn runs, and it is set
  again whenever the session's agent is started again. A model that does not take the
  effort level the session was switched to leaves it with none.
- **`400` `invalid`, `reason: "switch-value-not-offered"`** for a missing value, a
  value that is not a plain token (but for `acp`), or one outside the advertised set. Nothing was
  typed into the session.
- **`501` `unsupported`, `reason: "switch-unsupported"`** from a runtime that
  declares no such switch, or a peer built before the route (never `404`).
- **`200` with a delivery receipt**, as `input` answers: `outcome` is what the
  driver saw (`queued`, or `submitted` where the runtime can say so), with the
  evidence in `reason`; `unknown` when the runtime answered with a prompt — the
  prompt is left for a person and nothing answers it; `refused` (with a `reason`)
  when the session was busy or a prompt was already open, in which case nothing
  was typed.
- **The session reports it once confirmed:** `model` and `effort` on the session
  read the value of a switch the runtime's own record answered that it set, and
  keep it across a restart of the service, a rename and the end of the session.
  The answer can come after the call: a switch made before the first turn
  (`queued`), or one a person accepts at the runtime's prompt (`unknown`), shows
  on a later read of the session. A declined one never shows. Read the session
  again rather than decide from the receipt alone. What the runtime was seen to
  run is `modelObserved`.
- **Grants:** `model` and `effort`, denied by default and not in the set `muster
  service install` enrols, because they change what a session spends. A call to a
  peer additionally needs `relay`, and the peer applies its own grant.
- **Config:** `"efforts": { "claude-code-tmux": ["low", "medium", "high"] }` declares
  the effort values for this machine; read at start (a reload that changes it asks
  for a restart).

### `POST …/{id}/revive`

```json
{ "env": { "MODEL_KEY": "…" }, "contextRef": "/absolute/path/to/the/context/file" }
```

Brings a session a restart left `unknown` — **"needs re-creation"** — back, given the
environment its create carried (`opencode`, and an `acp` runtime, whose agent takes the session up
again under the same id). That is what a restart does to every opencode session created
with caller-supplied `env`: the values were never kept (no secret is ever persisted), and a
session relaunched with less would be a different session wearing the same id. Its conversation
is intact in the runtime's own store; until this verb a caller could only close it. The caller
still has the values, so it hands them back, and the service relaunches **the session's own
server in its own directory**, confirms the runtime finds the session **by id**, and answers `200`
with the session: **the same `id` and `startedAt`, `state.status: "idle"`, and
`conversation.known: true`**, its turns readable (`GET …/turns`). A session that was in the middle
of a turn when the service stopped reads `idle` with `lastTurn.outcome: "interrupted"`, as any
relaunched session does.

**Nothing is persisted.** The values reach one process's environment and nowhere else — not the
session's record, a log line, an event, an audit line or an error message. So the next restart
lists the session `unknown` again, and the same call revives it again. A supervisor that creates
sessions with per-session credentials upgrades the service, lists `status=unknown`, and revives
each one with the values it already holds.

- **`env` is required and must name exactly the variables the create named.** Missing or empty is
  `400`: that is a relaunch with less than the session had. Fewer names is less environment, more
  is a different session, and both are `400` naming the names — never a value. The values cannot be
  checked and are your word, as at create. A variable the service owns (`HOME`, `XDG_*`, …) or a
  delivery module reserves is `400`, as it is on a create.
- **`contextRef`, when sent, must be the file the create named** (`400` otherwise). It is a check,
  not a way to change the session's context; the recorded file is read again.
- **Only a session listed `unknown` because its create carried `env` is revivable.** Anything
  else is `409` with `reason: "not-revivable"`, `retryable: false`, and **nothing started**; the
  `message` says which: the session is running, it is `unknown` for a cause the environment has
  nothing to do with (its relaunch failed for a reason a later start may clear, its record cannot
  be read, its context file is gone), its directory is gone, or the runtime started and no longer
  holds the session. A second revive of the same session is the first of these.
- **What a restart left, and how much of it is still waiting, is on `GET /v1/health`** as
  `needsRecreation` (#510): `leftAtStart` is how many sessions the start left `unknown` for want of
  their callers' environment, and `stillWaiting` falls by one with each revive (or close). A
  supervisor can poll it to know when it has brought them all back, without listing sessions.
- **A lost response is read, not repeated.** If the connection dropped after you sent the revive,
  `GET` the session: `idle` with `conversation.known: true` is the success you missed, and a repeat
  would be `409 not-revivable`.
- **It does not interleave with a `close`.** A close waits for a revive in progress and then
  closes the session it started; a close that wins first removes the session, and the revive that
  was waiting answers `404`.
- **`501` `unsupported`** from a runtime that does not declare `capabilities.revives`, when the
  sandbox the session was created in can no longer be enforced on this host, or when the runtime's
  program is missing. A peer built before the route answers the same way, never `404`.
- **`504` `unreachable`, retryable** when the runtime could not be started now or time ran out.
  Nothing changed; the session is as the restart left it, and asking again is right.
- **Grants: `create` and `send`** — it starts a process on this machine, which is what the create
  grant means, and hands it your environment, which takes `send` as a create's `env` does (#858).
  A revive always carries `env`, so it always needs both. A call to a peer additionally needs
  `relay`, and the peer applies its own `create` and `send`.

### `POST /v1/runtimes/{runtime}/relaunch` (and `GET` / `DELETE …/relaunch/{id}`) (#714)

**Restarts every session of a runtime without stampeding it.** The service closes
a few sessions, resumes their conversations in new ones, watches them come up, and
only then takes the next few; it backs off when the runtime shows its startup
menu, and stops when sessions stop coming back.

```bash
curl -X POST "$BASE/v1/runtimes/$RUNTIME/relaunch" \
  -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: $(uuidgen)" \
  -d '{"when":"at-idle","exclude":["keep-me"]}'
# 202 {"id":"rl_…","status":"running",…}
curl -H "Authorization: Bearer $TOKEN" "$BASE/v1/runtimes/$RUNTIME/relaunch/rl_…"
```

Needs `close`, `create` and `send`. A session is closed only when it can be
brought back and closing it loses nothing: idle or blocked on quota, no prompt, no
unsent text, no held send, a conversation with something in it that no other
session holds, a launch this service can repeat, and a new session that would be
no less confined (same permission mode and sandbox; a session opened before muster #935 is never
relaunched into a wider sandbox than it was listed under).
No session is closed unless the run that can bring it back is saved to disk. Every other row says why it was left alone. **A session with
background work still open (`state.openTasks`) is left too** (#973): the row is
`skipped` with `open-tasks`, or under `"when":"at-idle"` waits for the work to
end. A shell that runs a server never ends; `"ignoreOpenTasks": true` closes
whatever is open, and that work is lost. A list that is not known is not read as
none (`open-tasks-unknown`). Work a delegated agent left running is not listed,
so it is not seen. A session created
with its own environment needs `env` for it in the request; the values are held in
memory only. The request fields, the run, the row states and reasons, the pacing
and the restart rules are in [`docs/spec/api-http.md`](spec/api-http.md),
*The paced relaunch*.

A session the run resumes has a new credential. The run moves its open request
numbers to it, so questions between sessions can still be answered by number, and
its list of sent messages, so that `GET …/{id}/sent` still lists what it sent
before; a row's `error` says which of the two were not moved, where one was not.

### `POST /v1/runtimes/{runtime}/quota/resume` (#623)

**Resumes the sessions a usage limit cut off: one first, the rest only after it
has answered.** Call it once the limit has reset, or earlier if you have signed in
again: being early costs one refused message.

```bash
curl -X POST "$BASE/v1/runtimes/$RUNTIME/quota/resume" -H "Authorization: Bearer $TOKEN"
# 202 {"runs":[{"id":"qr_…","credential":"default","trigger":"manual","phase":"probing","eligible":12,"skipped":[…],"sessions":[],…}]}
```

Needs `send`. The body may be empty, or `{"credential":"…"}` to resume one
credential's sessions. It covers this machine only and is never relayed. `200`
means nothing could be sent to, and `skipped` says why; a second call while a run
is going returns it with `joined: true`, and an automatic run joined this way
becomes yours (`trigger: "manual"`). The service never sends to a session with
a question on screen, unsent text, a held send or the `done` label, never twice
for one refusal (a session resumed into the same conversation included), and never
answers a dialog. (A machine set to `accountChanged: "continue"` answers the
*account-changed* dialog on its own, resume or no resume:
[`docs/install.md`](install.md).) Read each session's result in
`GET /v1/health` (`quotaResume.runs[].sessions[].state`: `sent`, `resumed`,
`refused`, `account_changed_dialog`), or follow `session.resumed` events.

The machine can also do this by itself after the reset time
(`quota.resumeAfterReset: "on"`, off by default; [`docs/install.md`](install.md)).
The fields, reasons, pacing and restart rules are in
[`docs/spec/api-http.md`](spec/api-http.md), *Resuming after a usage limit*.

### `POST …/{id}/interrupt` and `DELETE …/{id}`

Both express intent and return `202`. Confirmation arrives on the event stream,
not in the response.

A `DELETE` of a session whose own runtime cannot be asked (its server answers with an
error, or not at all) still succeeds where this service holds the session's record:
the process is stopped and the record dropped, and the `202` body says so in an extra
`note` — `{"accepted": true, "note": "the runtime's own confirmation was not available (…)"}`.
`note` is absent on an ordinary close; read it, never parse it. A session the runtime
says does not exist is `404`. Without `?runtime=` the id is resolved to the runtime
whose own record holds it, even when that runtime cannot be read.

### Sleep and engine state

A session can stop its own engine when it is idle, and start it again on the next
message (muster #1026; [ADR engine-sleep](adr/engine-sleep.md)). Set the time with
the create's `sleepAfter` (above) or change it on a running session:

```json
POST /v1/machines/{machine}/sessions/{id}/sleep?runtime=
{ "sleepAfter": "never" | "30m" | "0s" }
# 202 {"accepted": true}
```

`sleepAfter` is a Go duration of zero or more — `"0s"` stops the engine as soon as a
turn ends — or the word `"never"` to never stop it for idleness. It is **kept as the
caller spelled it**. `202` is intent only, like `interrupt`: the confirmation is
`state.engine.status` changing on the events stream.

A session reports the value it is held to as `sleepAfter` (`"never"` or the duration;
absent means the driver keeps none — nobody named one, an older build, or a runtime
that never stops an idle engine), and its engine as `state.engine` —
`{ "status": "awake" | "waking" | "asleep", "since": "…" }`. A read never wakes a
sleeping session, and neither does a rename or an interrupt; only a message does
(`waking`, then `awake`), and it is delivered then. A sleeping session still reads
`state.status: "idle"` and stays addressable. **Absent is not a promise the engine
stays**: a runtime that stops its engine by a setting of its own reports no
`sleepAfter` while it does.

A runtime that cannot stop and start its engine **refuses every value on this route**
`501 sleep-unsupported`, and refuses a create that names a sleep time (a duration)
before the driver is asked. `"never"` is not a sleep time: it is accepted on such a
create, as a create that names no value is left to the runtime's own default. A
runtime that never stops an idle engine honours `never` without storing it, so the
session lists no `sleepAfter`. Example: a `tmux` session created with
`"sleepAfter": "never"` reads back without the field, and its engine is not stopped
for idleness.

The verb needs the `send` grant, the grant an input needs (setting a sleep time does
not change what the session may be given or who may drive it). A value outside the
operator's machine-wide bounds (`sleep` in the config file) is refused
`400 sleep-out-of-bounds`, the message naming both.

A sleep time the caller did not name is never a reason a session dies. A value a
**relaunch carries** from the session it replaces, which the machine can no longer
honour, is dropped to the default rather than refused, so the session still comes back.

---

## The session object

```json
{
  "machine": "machine-b", "id": "s42", "name": "…",
  "runtime": "tmux", "cwd": "/abs/path", "agent": "…", "model": "…",
  "startedAt": "…", "attach": {…}, "conversation": {…}, "resumeOutcome": {…},
  "labels": { "issue": "153" },
  "sleepAfter": "30m",
  "delivery": { "lane": "terminal", "clientConnected": false, "evidence": "…", "since": "…" },
  "state": {
    "status": "waiting_input",
    "confidence": "observed",
    "evidence": "prose — display it, never parse it",
    "since": "…",
    "engine": { "status": "awake", "since": "…" },
    "prompt": { "question": "…", "options": ["…"], "selected": 1, "kind": "tool-permission", "nonce": "…" },
    "waitingOn": "prompt",
    "ambiguity": "no-spinner-composer-empty",
    "composerDigest": "…", "screenDigest": "…",
    "quota": { "credential": "…", "since": "…", "resetHint": "…", "resetsAt": "…", "state": "reset_due" },
    "lastTurn": { "outcome": "failed", "reason": "…", "retryable": true },
    "openTasks": [ { "id": "b3q50khhw", "kind": "shell", "tool": "Bash", "since": "…" } ],
    "stalled": { "since": "…", "reason": "…" },
    "controlChannel": { "state": "active", "bridgeId": "…" },
    "permissionMode": "acceptEdits",
    "usage": {
      "input": 311, "output": 42, "cacheRead": 3013, "cacheWrite": 60,
      "credential": "subscription",
      "source": "inferred", "asOf": "…",
      "lastTurn": { "at": "…", "input": 311, "output": 42, "cacheRead": 3013, "cacheWrite": 60 },
      "context": { "tokens": 142000, "window": null, "model": "…", "at": "…" }
    },
    "scratch": { "bytes": 3100000000, "areas": { "tmp": 2900000000, "home": 150000000, "xdg": 50000000 }, "asOf": "…" },
    "memory": { "bytes": 1717986918, "asOf": "…" }
  }
}
```

**`marker` is gone from the session** (muster #935, [ADR 934](adr/934-the-icon-is-part-of-the-name.md)):
the icon is at the end of `name`, so read it there. A peer built before the removal may still send a
`marker`; the relay drops it. A label keyed `marker` is an ordinary label.

**`sleepAfter`** and **`state.engine`** (muster #1026) are how long the session's
engine may stay idle before it stops, and where the engine is now — `awake`,
`waking` or `asleep`; see *Sleep and engine state*, above. A session whose engine is
`asleep` still reads `state.status: "idle"`: it is addressable, and the next message
starts the engine. `state.engine` is absent on a runtime that has no engine to stop
(or an older peer); `sleepAfter` is absent when the driver keeps none — nobody named
one, an older build, or a runtime that never stops an idle engine — which is **not**
a promise the engine stays: a runtime with its own idle stop reports no `sleepAfter`
while it stops the engine. A runtime that never stops an idle engine honours `never`
without storing it, so the session lists no `sleepAfter`. Example: a `tmux` session
created with `"sleepAfter": "never"` reads back without the field, and its engine is
not stopped for idleness.

**`openTasks`** (#963) — the background work the session started and has not
heard back from. **A session can be `idle` and still be waiting**: the runtime
moves a slow tool call to the background, the agent says it is waiting and ends
its turn, and the answer comes later. `status` stays `idle`; this list is how to
tell the two apart.

Each entry is `{id, kind, tool, since}` and nothing more: no arguments, results
or message text. `kind` is `mcp` (an MCP call moved to the background), `shell`
(a command left running, a monitor included) or `agent` (a delegated agent or
another run of the runtime's own); keep a kind you do not know. `tool` is the
runtime's name for what started it. Decide which kinds you wait for: a
development server left in a shell never ends.

- **`[]` means none. Absent means not known**, never none: a runtime that cannot
  tell (`reportsOpenTasks` in `/v1/runtimes` is `false`), a session whose
  conversation or process record cannot be read, or a large record not yet read
  to its end — read again.
- It is on **this route only**: not in a listing and not in an event, so poll it
  when a session goes `idle`. **Read twice before calling a session finished**:
  a completion notice is recorded a moment before the runtime starts the turn
  that reads it.
- It is read from the runtime's conversation record, so it survives a service
  restart, and work started before the session's current process is not listed.
  Work started before a `/clear` still is: it runs on.
- **What it can get wrong.** A shell stopped from the runtime's own task screen
  may leave no trace and stay listed until the process exits. Work that a
  delegated agent left running is recorded with that agent, not the session, and
  is not listed. It reads what the runtime writes: a later runtime that words it
  differently can leave work unlisted, which is what `muster compat`
  looks for.

**`controlChannel`** — what the runtime says about its own remote-control
channel: `active`, `connecting`, `reconnecting`, `failed`, or `off` (#269). `off`
means the driver has **positive evidence** there is no remote control — the
session was launched without it, or the runtime's own record shows a disconnect
after the last enable — and is never inferred from a missing label. **Absent
still means "not read"**, never connected and never off: it is what a session
this service did not start, or one whose record could not be matched, reports.
A session created with `remoteControl: false` reads `off`. One caveat the claim
carries: a user's own runtime settings can start remote control without the
launch flag, in which case the session reads `off` only until the runtime writes
its enable entry. On a runtime that draws the label of a healthy channel somewhere the footer
reader does not look, `failed` is also read from the runtime's own record
(#270): the runtime's disconnection notice, when it is the newest channel entry
and no recovery has followed within five minutes, with the notice as `reason`.
Inside those five minutes nothing is reported. `connecting` and `reconnecting`
have no record entry and are reported only when the footer shows them. A change fires `session.state`.
**`controlChannel.bridgeId`** (#276) is the id the runtime's bridge published when
the channel came up — the last segment of the link the runtime printed, which a web
viewer is opened with — or an explicit `null` when the channel is off, failed or not
read, or the runtime wrote none. It is an opaque token read from the runtime's own
record; do not branch on its shape. A re-enable replaces it and fires
`session.state`. Anyone holding `read` can see it (see the note under *Grants*).

**`status`** — `starting`, `working`, `waiting_input`, `idle`, `quota_blocked`,
`dead`, `unknown`. A closed set with a strict decoder: an unrecognised value is
a decode error, never a silent default.

**`quota_blocked` is a session's OWN cut-off, not merely "on a blocked
credential"** (muster #622). A usage limit belongs to the account, so the service
remembers the block once for the credential and lists it in `sources[].quotas`
(and fires `machine.quota`); that is what a scheduler stops dispatching to. But
the runtime refuses session by session, so a session reports `quota_blocked` only
while its own record shows the newest entry is the refusal. Every other session
on the same blocked credential keeps the status its own screen shows — `idle`,
`working`, `waiting_input` — and carries the account block as `state.quota`
instead, with `state.quota.lifted` false. **A client that used to read a
session's `quota_blocked` to mean "the account is blocked" must now read
`state.quota`** (equivalently the credential in `sources[].quotas`) **and check
`state.quota.lifted`**; the per-session status answers a narrower question — *was
this session refused?* — and the two disagree the moment one account covers many
sessions. `state.quota` is present on a cut-off session too (with
`state.quota.cutOffAt` set), so the single test for "there is a block in force on
this session's credential, so do not send" is `state.quota != null &&
!state.quota.lifted && state.quota.state != "reset_due"`. A `lifted` block means
the account has recovered, and sending to the session is how its cut-off resumes.
**`resetsAt`** (#623) is when the runtime's refusal says the limit lifts; two
minutes after it the block reads **`state: "reset_due"`**: send to **one** session,
and to more only once that one has answered. The reset time never clears a block.
`resetsAt` is absent when the record names no time the service can read.
`loginChanged: true` says the runtime recorded a login change after the refusal; it
clears nothing by itself.
A cut-off ends on evidence, never on a clock: a turn the
account served after the refusal, recorded in this session, or a send the caller
submits to it — a session merely seen working does not end it, because a spinner
is a turn that only just started and a retry a still-refusing account will fail
looks the same. When the account block ends first, a cut-off session reads
`quota_blocked` with `state.quota.lifted` true until its own refusal is answered.

**`confidence`** — `observed` (read from a structured API) or `inferred`
(deduced from a screen). It survives a relay rather than being flattened, so a
proxied answer never looks more certain than the original.

**`stalled`** (#391) — present when the session reads `working` and its screen has
not changed for the whole stall bound. `status` stays `working`; this is the
footnote that says the runtime stopped drawing. A running turn cannot hold still
(its spinner animates and its elapsed counter ticks), so stillness for the bound
is a hang, not a long turn — and a long turn, however long, never trips it.
`since` is when the screen was first seen in the state it has held since;
`reason` is prose for people and logs, never branched on. **Absent is not
"healthy"**: the status is not `working`, the service has not yet watched the
screen hold still for the whole bound, or the driver does not look
(`observesStall` in `/v1/runtimes`). The service's clock for it starts at the
first read that finds the screen and is not carried across a restart of the
service, so a session that was already hung reads stalled only once the bound has
elapsed since the restart. Configure the bound with `FLEET_STALL_AFTER` (default
`30m`; `0` turns the judgement off). A send to a stalled session is answered
`stalled` and writes nothing. It clears the moment the screen changes. A change
fires `session.state`.

**`permissionMode`** (#194) — the permission mode the runtime shows the session
to be in: `default`, `acceptEdits`, `plan`, `auto`, `bypass`, `dontAsk` (the same
words `create` takes) or `unknown`. `dontAsk` is a mode a session starts in (the
`create` value, or `permissions.defaultMode` in a project's settings): the runtime
denies any tool no rule has already allowed and never prompts. `BTab` leaves it for
`default` and never returns to it, so a client reads it and stops pressing only when
it is the target, and cannot reach it by pressing. A closed set with a strict decoder. **Absent means
nothing was read** — this driver does not look (`observesPermissionMode` in
`/v1/runtimes`) or a dialog owns the screen — so read again; **`unknown` means the
mode indicator was read and named no mode this build recognises** — stop, do not
guess. It is what lets a client press `BTab` until it sees the mode it wants
(see `POST …/keys` below). It carries no screen text.

**`usage`** (#285, #313) — what the session has spent, as its runtime reports it.
The figures at its top level are the **sum over every request**, and `lastTurn` is
the same figures for the most recent completed turn. `input`, `output`,
`cacheRead` and `cacheWrite` are each **absent when the runtime does not report
it, never zero** (#891), here, in `lastTurn`, in a closed session's `usage` and in
`finalUsage`: a runtime that knows only the context size sends `context` with no
sums, so do not read an absent sum as nothing spent. **`usage.context`** is the
one figure that is not a sum: the size of the context the *newest single request*
carried — its input, cache-read and cache-write tokens. A turn of twenty requests
sums to roughly twenty times that, so a client drawing "how full is this session"
reads it here and cannot derive it from the rest. `window` is the model's context
window **only when the runtime's own record states it**, and `null` otherwise —
this service keeps no table of windows, so bring your own to turn `tokens` into a
ratio. `model` is the model that request ran on and `at` is the runtime's own
timestamp on it. **Absent means not yet known, never zero** (no request read yet,
a runtime that does not record per-request figures, a read that failed):
`reportsUsage` and `reportsContext` in `/v1/runtimes` say whether each can ever
arrive. Whether the context is "full" is the client's policy; nothing here judges
it. Only counts, a model name and a timestamp leave the runtime's record — no
content. A change fires `session.state`.

**`usage.credential`** (#458) — which of the provider's two accounts the figures were
spent on: `"subscription"` (a sign-in whose plan every session on it shares) or
`"api-key"` (billed per token). A machine can hold both for `openai`, and they are
separate accounts with separate metering, so a client summing cost keeps them apart.
It is the credential the service gave the session at its start, decided by the
operator's `providerCredentials` rule or the documented default
(`docs/install.md`, *Which credential an openai session runs on*), not something read
back out of the runtime, and it is named only while the session's newest request ran on
`openai`: a request on another provider spent nothing on either account. Absent means
the service chose none for the session, or the newest request was not on the provider,
and is never "unknown". The set is open on read: treat a kind you do not know as a third
account.

**`scratch`** (#419, #431) — how much the session's scratch directory holds, so a
session waiting for review on gigabytes of test fixtures can be seen before the
disk is full. `bytes` is the sum of the sizes of the regular files under the
session's **whole** directory (not the space they occupy; a link is not followed) —
the same directory closing the session removes — and `areas` splits it: `tmp` is what
the session's tools wrote as temporary files, `home` and `xdg` are the runtime's
configuration and data and the caches and toolchains its tools downloaded, and `other`
appears only if the directory holds something outside those three. `bytes` is always
the sum of `areas`, so a client can tell disposable build output from caches without
knowing the layout. **The figure can overstate the space in use**: it counts apparent
size, so copy-on-write clones count at full size each time they appear. It is
measured in the background, bounded, at most every few minutes — never on the request
path — so `asOf` says when, and `partial: true` means the walk stopped at its bound
or could not read part of the tree and `bytes` and the areas are lower bounds. The
bound is well above what a session's directory has held, so a large tree is measured
in full. **A walk costs the machine what it costs, so it is done less often when it is
long** (#436): one that took a minute is not repeated for twenty, and `asOf` can be
that old. **A dead session still has a figure** while its directory exists: the
directory stays until the session is closed, and nothing writes to it, so a complete
walk taken after the process exited is the figure for good. **Absent means no figure**
(no such directory, the directory is gone, or not measured yet), never zero. Nothing is
removed while the session lives; closing it removes the directory — out of the way
when the close returns, its contents deleted in the background afterwards (#436), so
the space follows a little later. Not a material change: it moves with every file
written, so it does not fire `session.state`.

**`memory`** (#535) — the resident memory the session's runtime processes hold,
so a session growing toward the operator's bound (`FLEET_OPENCODE_MEMORY_LIMIT`,
`docs/install.md`) can be seen before its runtime is stopped. `bytes` is the sum of
the resident set sizes of the processes that make up the runtime — the 1.x line's
process group, joined on the 2.x line by the runtime's descendants down to, but not
below, the terminal daemon, since each tool server there is in a group of its own
(#770) — the same figure the
limit compares against, and `asOf` is when the runtime was measured, which a driver
reuses for a few seconds rather than walk `/proc` on every request. `limit` (#541) is
the effective per-session bound in bytes beside it, so a client can compare the two;
it is absent when no bound is in force. **The bound is on by default at a quarter of
physical memory, never below 1 GiB, and `0` or `off` turns it off.** It is measured on
Linux only. **Absent means there is no process of the session's own to measure** — a
parked or dead session, or a shared-mode driver that serves every session from one
process — **never zero**; `reportsMemory` in `/v1/runtimes` says whether it can ever
arrive. Not a material change: it moves with every allocation, so it does not fire
`session.state`.

**`lastTurn` in a listing** (#426) — on an `opencode` runtime a session whose newest
turn ended on a provider error or was cut at the model's output limit (`finish:
"length"`) reads `idle` with `state.lastTurn: {"outcome": "failed", "reason": …}`
(with `"retryable": false` for an output-limit cut), in `GET /v1/sessions` and the
machine listing as in a read of the one session. The service has learned of the failure
when a turn ends on the event stream, when a read of the session finds it, or when a
listing finds the session idle after it was seen
working or sent input; it does not read each idle session on every listing, so a listing
costs no more than before. It is gone from the row once the session is working again, and a
turn that then ends well leaves none. **After a service restart a listing may omit it**
until the session next runs a turn or is read by id: the read by id
(`GET …/sessions/{id}`) is the authority, and a listing that shows no `lastTurn` for an
`idle` session has not shown that the last turn succeeded. A supervisor that polls a
listing can therefore see one provider outage as the same failed `lastTurn.reason` on
every row it hit.

**A parked session** (#421) — on an `opencode` runtime whose service sets
`FLEET_OPENCODE_IDLE_STOP`, a session that has had nothing to do for that long has its
runtime process stopped to free memory. It reads `status: idle`, `confidence:
observed`, with `evidence` that begins `parked:`; read the prefix only to tell it
from an ordinary idle, never to branch on the prose after it. It is **not** `dead`
or `unknown`, no `session.closed` and no gap is emitted when it parks, and it is
still listed. **A read never starts it** — a state read, a listing, a subscription —
so polling a parked session does not undo the park. The next `input`, `interrupt` or
`respond` starts the runtime again first, so that one call takes seconds longer. If
the start fails the call is `unreachable` with `retryable: true` and nothing was
sent, and the session stays parked with the failure in `evidence`. `DELETE` removes
it as it removes any session. `GET …/turns` on a parked session is `409`
(`conflict`), because the history is read from the runtime's process; send it input
first. **A service restart does not start it** (#423): a session parked before the
restart is listed parked after it, while the bound is still set and not lower than the
one that parked it, and its `evidence` then also says the service restarted since. Until
the input that starts it, `usage` is absent and `conversation` reads unconfirmed; with
no bound, or a lower one, the restart starts the session as it starts every other.

**`waitingOn`** — `prompt` (a dialog is attached) or `unsent-input` (the
composer holds text nobody submitted; do not send to it).

**`ambiguity`** (#582) — why `status` is `unknown`, as a closed value a client
branches on instead of matching the `evidence` sentence. Present only with
`status: "unknown"`:

| value | the screen shows |
|---|---|
| `no-spinner-composer-empty` | no spinner and an empty composer: usually idle, but also what a turn that has just begun looks like before its spinner paints. The same screen seen unchanged a few seconds later reads `idle` |
| `no-spinner-composer-pending` | no spinner and unsent text in the composer. The same screen seen unchanged later reads `waiting_input` / `unsent-input` |
| `composer-clipped` | a composer the capture does not show in full (a tall one, or one cut by the pane's bottom edge); whether it is empty cannot be said |
| `no-composer` | no composer found: a full-screen interface of the runtime, a pane not running it, or a finished turn with the composer gone |
| `feedback-card` | the runtime's feedback card or panel covers the composer |
| `unrecognised-prompt` | a selection prompt of a kind the driver does not know, held until the same screen is seen unchanged |
| `empty-capture` | the pane captured empty |
| `capture-failed` | the driver could not capture the screen (a driver malfunction, not a fact about the session) |

`status` semantics are unchanged; the field is additive. **Absent means
"unclassified", never "no reason":** a session on a runtime whose `unknown`
comes from the runtime's own answer rather than a screen (the opencode driver),
a peer built before the field existed, and every status but `unknown` have no
`ambiguity` key. The vocabulary may grow: a client meeting a value it does not know treats it as
absent and reads `evidence`. A change of reason while `status` stays `unknown` is a
`session.state` event.

**`delivery`** (#185) — which delivery lane the session's input takes when an
optional external module is enabled on the machine that owns it: `lane` is the
module's name while its lane is live and `"terminal"` otherwise, with
`clientConnected` and prose `evidence`. **Absent means "not configured or not
probed", never "terminal"** — a machine with no module enabled, a session this
service did not launch itself, or a peer on an older build has no `delivery` key.

**`labels`** — always present, `{}` when there are none. A session read
through a peer on an older build has no `labels` key at all.

**Absence is not failure.** A `null` is the service saying nobody looked, which
is a different fact from a negative answer. `conversation: null` means nothing
resolved it, not that there is no conversation. This distinction is the
invariant the rest of the design serves.

---

## Events

Two transports, one feed.

- **`GET /v1/events`** — SSE. Frames are `id: <cursor>`, `event: <kind>`,
  `data: <envelope>`. Resume with `?cursor=&epoch=`, or the `Last-Event-ID`
  header on a browser reconnect.
- **`GET /v1/sessions/watch`** — long poll, for clients that would rather retry
  a request than hold a stream. `?since=&epoch=&wait=` (default 25s, max 60s).
  Returns a batch, not one event per poll.

Filters on both: `session` (repeatable — name the ones you care about),
`cwdPrefix`, `machine`, `scope`. `machine=<name>` keeps that machine's frames
and subscribes to no peer that nobody named.

**Kinds:** `session.created`, `session.state`, `session.closed`,
`session.renamed`, `session.labels`, `session.record`, `session.limited`, `source.status`, `machine.quota`,
`machine.account`, `session.resumed` (#623: a usage-limit resume sent to a session,
never carrying the text), `control.resync`.

**Cursor and epoch.** The epoch identifies a service's event *sequence*. A
service that keeps state keeps its epoch across a restart and continues the
cursor, so a subscriber that was caught up when it stopped is resumed instead of
resynced; only a service with no state to restore starts a new one. The cursor is
monotonic within an epoch. A relayed event keeps the
originating machine's own cursor and epoch in `origin`, and takes the relaying
service's cursor for local ordering — so resumption is never ambiguous about
whose sequence you are holding.

**Resync** arrives in-band as a `control.resync` event, never as an error, with
one of three reasons: `epoch_changed` (you hold another instance's cursors),
`cursor_expired` (older than retained), `feed_gap` (the sequence is intact but
*this* service's own subscription dropped and reconnected, **or the service was
stopped and started again** — a different party is at fault). All three
prescribe the same recovery.

**A restart is announced.** A resumed cursor says nothing about the time the
service was down, when nothing watched the drivers and a session may have closed
or changed state without an event. So the first subscription to each machine
after a start that kept the epoch is announced as `source.status: ok` with a
`control.resync` reason `feed_gap` beside it, **once per restart**; a subscriber
whose cursor survived the restart therefore refetches once. A reconnect after
that is the in-run case above, unchanged.

**Build a mirror in this order.** Getting it wrong is the most common client
bug:

1. `GET /v1/sessions/watch?wait=0` — **arm the feed first.** The service only
   advances its sequence while something is subscribed.
2. `GET /v1/sessions` — take the snapshot *and* the `feed{cursor, epoch}`.
3. Loop `watch?since=&epoch=` (or hold the SSE stream).
4. On any resync, go back to step 2.

Listing before ever watching returns no `feed` at all. That absence is the
answer, not a degraded response.

---

## Errors

```json
{ "error": { "kind": "not_found", "message": "…", "machine": "machine-b", "retryable": false } }
```

| `kind` | HTTP | Meaning |
|---|---|---|
| `invalid` | 400 | Malformed request |
| `unauthorized` | 401 | Caller not permitted |
| `not_found` | 404 | The machine answered; there is no such session |
| `conflict` | 409 | Well-formed, but your belief is stale |
| `unsupported` | 501 | The driver cannot do this |
| `unreachable` | 504 | The machine did not answer at all |

`not_found` and `unreachable` must never be conflated. One is an answer; the
other is the absence of one.

**An unknown path or a wrong method answers in this envelope too** (muster #744):
`404 not_found` with `reason: "no-such-route"`, or `405 invalid` with
`reason: "method-not-allowed"` and an `Allow` header. Neither says anything about
a session, and neither needs a token. A client that tells an older build from a
missing session by a `404` with **no** envelope must accept either reason as well.

A `conflict` may carry `reason` for finer classification than `kind` alone
gives — e.g. `create`'s own `"replay-of-ended-session"`, or `revive`'s
`"not-revivable"` (the session is not one a revive can bring back, and asking
again will not change that), or `"relaunching"` (#714: a paced relaunch is
closing and resuming that session; retryable) — plus whatever fields that reason
needs; check it before parsing `message`.

An `unreachable` may likewise carry a `reason`. `"runtime-silent"` (#673) means
the machine answered — it is up and serving its other sessions — but the
**session's own runtime** behind it did not: it took the connection and went
silent past the deadline, or it is not reachable at all. Without the reason a
caller can only show "the machine is unreachable", which reads as the whole host
being down while only one session's runtime is stuck. Show the session's runtime
as silent, not the machine. The reason is absent when you hung up (that says
nothing about the runtime). An answer relayed from a peer carries the peer's
reason, and it speaks of the peer's runtime; a peer that does not answer at all
has no reason.

`"outcome-unknown"` (#828, terminal runtime) means a change was asked of the
session server and got no answer by the deadline. It may have happened, and may
still happen once the server answers again: read the session before repeating
the call. A send, `respond` or `keys` answers the `unknown` receipt instead.

---

## What this API deliberately lacks

No endpoint exposes version control, worktrees, issues, work claims, or
planning. If you need one of those here, either the caller is asking the wrong
service, or this service has begun growing into a second supervisor.

> **muster knows a session has a working directory.
> It does not know what a worktree is.**

Nor does any endpoint return a session's screen text, a raw transcript, or
content a session produced — with **two** exceptions, each on its own grant:
`GET …/{id}/turns` returns what the session's own agent wrote and nothing else
(muster #258, narrowing #82), and `GET …/{id}/record` returns a session's record
under the `record` grant (muster #441). There is still no "give me the result"
route, and nothing stores a result on a session's behalf. A dispatched agent's
answer can still travel the way its input did — the caller names a reply address
at dispatch time and the worker delivers its answer there itself — and a
coordinator can also read it back with `turns`. One pushes, one pulls.

---

## Known gaps between this document and the code

Recorded rather than smoothed over, because a reference that quietly disagrees
with the implementation is worse than one that admits where it does.

- **`GET /v1/sessions?machine=`** appears in the specification. The filter has no
  such field; the parameter is silently ignored. Use `scope` and filter
  client-side.
- **`input`'s outcome vocabulary** is documented in the specification as
  including `submitted`, and the type genuinely allows it — but no driver in
  this fleet currently reports `confirmsDelivery: true`, so `input` cannot
  actually return it today. A confirmed submission, including a confirmed
  `resumeIfStranded` retry, reports `queued` instead. `submitted` remains
  reachable through `respond` and `keys()`.
- **`input`'s receiving-runtime outcomes are reserved.** The vocabulary has five
  values beyond the terminal's (`delivered`, `held`, `denied`, `expired`,
  `dropped`), kept for an older peer's receipts and stored records. No send on
  this build produces any of them: the route that did, the peer-message
  ("inbox") route, was removed (#600).
- **`/v1/machines` and `/v1/runtimes` take no `scope`.** Every other plural
  endpoint does.
