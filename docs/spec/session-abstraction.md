# Session abstraction — specification

**Status: two drivers satisfy this interface** — one local, over a terminal
multiplexer running an interactive agent CLI; one remote, an HTTP client to a
peer service. That was the threshold this document set for itself, and it is
met: no claim here is now unexercised prose.

§4.2's central claim survived. A remote peer really is just another driver,
proven end to end with no special case in either service — a caller asked a
service holding no local drivers, which proxied through the remote driver, over
HTTP, into a second service, into the multiplexer driver, and back with 22 real
sessions. `confidence: inferred` survived the round trip rather than being
flattened to `observed`.

Things that did **not** survive contact are collected in **§14, Open defects**.
Read that section before relying on any guarantee in this document.

The one security-shaped defect among them — caller authority having nowhere to
travel, whose symptom was that everything appeared to work — **is now fixed**
(§2.6, §6). Fixing it also proved the cross-machine write path end to end.
Four remain open, and deployment added a fifth.

### How to read this

- **§1–§13 are normative.** They state the design as it is now, in the present
  tense. Where a rule is known to be unenforceable, the section carries a short
  blockquote naming the defect — the rule is left in place because it is still
  what a driver should do.
- **§14 is the list of things this document requires but cannot enforce.** Each
  entry states the rule, why it fails, what that costs, and a proposed fix.
  A proposed fix is not a decision.
- **Appendix A is how any of this was learned.** Measurements, the bugs that
  taught the rules, and the reasoning behind decisions that look arbitrary from
  the outside. Sections above point into it by finding number (F1, F2, …).

The separation is deliberate. Earlier revisions kept each discovery inline as
an amendment, which preserved the reasoning but grew until a third of the
document was archaeology and a first-time reader could not tell current truth
from a record of having been wrong. Nothing was deleted in the consolidation —
the narratives moved to Appendix A, and the rules they produced moved into the
body.

---

## 1. Scope

`muster` owns **sessions**. It creates them, delivers input to them,
reports their state, and destroys them. It does this identically whether the
session runs on the local machine or a peer.

### Non-goals

Explicitly outside this layer, permanently:

- version-control state, branches, worktrees
- issue trackers, work claims, assignment
- planning, scheduling, or deciding what should be worked on
- any judgement about whether work is complete or correct

A supervisor built on top of this layer owns all of the above. If a field in
this API would only make sense to something that understood those concepts, the
field is wrong.

---

## 2. Core model

### 2.1 SessionSpec

What a caller must supply to start a session.

```
SessionSpec {
  machine    : MachineId          // which host should run this
  runtime    : RuntimeId          // which driver
  cwd        : AbsolutePath       // working directory
  agent?     : AgentId            // named persona/config
  agentSpec? : AgentSpec          // a portable agent definition this session runs as, translated by the driver for this session only; mutually exclusive with `agent` (§2.1, muster #509)
  model?     : string
  effort?    : string
  account?   : string             // the account the session runs on, an id from the runtime's account list; absent means the machine's default; a driver that cannot put a session on a named account refuses `unsupported` (muster #795)
  name?      : string             // human-facing label
  labels?    : map<string,string> // caller facts about the session, opaque; bounded (see below)
  remoteControl?: boolean         // reachable by remote clients; absent ≠ false
  sleepAfter? : SleepAfter        // how long this session's engine may stay idle before it is stopped, keeping the session (muster #1026): "never", empty, or a duration of zero or more; absent takes the machine's default (which is "never"), a driver's own default where it has one; a value outside the operator's bounds is refused `sleep-out-of-bounds`, and a sleep time on a runtime that declares no `sleep` is refused `sleep-unsupported`
  prompt?    : string             // initial input
  contextRef?: AbsolutePath       // see §5.3 — never inline, never argv
  env?       : map<string,string> // out of band only, never argv (§5.3)
  isolateEnvironment?: boolean    // the session's process carries ONLY a built environment, never the service's own; a driver that cannot refuses `unsupported` (§4.3)
  isolateConfiguration?: boolean  // the session loads ONLY the configuration this create names — no user-level settings, no tool server the create did not list but the service's own messaging tool (#640); a driver that cannot refuses `unsupported` (§4.3, muster #392)
  statusLinePlanLimits?: boolean  // opt this session in or out of the service's relay of the agent CLI's status line, where the plan's usage windows are reported (api-http.md §3.2 `planLimits`, muster #577); absent follows the machine's setting, which is off; with it off the service changes nothing about the status line; a driver that cannot relay refuses an explicit `true` `unsupported`; a resume that says nothing keeps the opt-in its conversation ran with (#594)
  sandbox?   : SandboxSpec        // an OS sandbox around the session's process: files, unix sockets and system services denied outside what is granted; a driver that cannot enforce it refuses `unsupported` (§4.3)
  resume?    : string             // a prior conversation this session continues
  conversationId?: string         // a caller-chosen UUID this session starts a NEW conversation under; mutually exclusive with resume
  permissionMode?: string         // the permission posture the session starts in: "default" | "acceptEdits" | "plan" | "auto" | "bypass" | "dontAsk"; a runtime accepts the subset in its capabilities' createPermissionModes (§4.3) and refuses the rest
  mcpConfig? : AbsolutePath[]     // tool-server configuration, by path, never inline (§5.3)
  settings?  : JSON object        // launch-time runtime settings for the agent CLI; bypass-only, never secrets (api-http.md §3.3)
  consents?  : PromptKind[]       // boot questions the caller pre-answers (§2.7)
  trustCwd?  : boolean            // superseded by consents; means exactly ["folder-trust"]
}
```

Six of these were undocumented here until muster issue #57's audit — found alongside §2.3's
drift, and by the same mechanism: each is already fully specified in this repository, just not in
this block. `env`, `resume`, `permissionMode`, `mcpConfig` and `settings` are **hints**, the same family as
`agent`/`model`/`effort` above: a driver that cannot honour one must say so at creation rather than
silently substitute a default (§4.3). `consents` and `trustCwd` are not hints — they are a caller's
standing answer to a boot question the driver would otherwise leave the session parked in front of;
see §2.7's `Consents`/`TrustCwd` paragraph for why that is still the caller's decision and not this
service's. Full field-level rationale — including why each value is staged out of band rather than
placed on a command line, and the exact validation each one gets — lives in `session.go`'s
`SessionSpec` doc comment, which this block summarizes rather than duplicates.

`agent`, `model` and `effort` are **hints**, not guarantees. A driver that
cannot honour one must say so at creation rather than silently substituting a
default; see §4.3. `remoteControl` is a hint in the same family.

**An `effort` on a runtime that takes a reasoning effort as the model's own
property is a request that needs a `model` to apply to** (muster #657). Such a
driver carries the effort alongside the model, and — where its catalogue names
the effort values a model accepts, as the models block reports (api-http.md
§3.1) — refuses `unsupported` an effort the model does not take and `invalid` an
effort with no model at all, before anything starts. Where the catalogue could
not be read the effort is carried unchecked, like any other model hint. On such a
runtime the effort is chosen per message, so the driver carries it on every prompt
and the pin resolves from the turn's own record of the variant it ran with; see
§2.12 for the one case where it stays unresolved.

**`conversationId` asks a create to START a new conversation under a
caller-chosen id, `resume` asks it to CONTINUE one — the same question
answered two incompatible ways** (muster #224). Sending both is refused
`invalid`. It exists so a client that opens a viewer keyed by conversation id
does not have to poll `GET .../sessions/{id}` until the runtime's own
per-process record shows up (measured at ~2s on a fresh session): a driver
that honours it reports the id back as `conversation` on the `201` itself,
`known: true` with `source: captured` (§2.9) — a fact this service
established by *telling* the runtime which id to use, not by matching a
title. It is a hint like `resume`: a driver with no way to launch its runtime
under a caller-chosen id refuses the create `unsupported` rather than start
one under an id of its own choosing that merely looks right, and a relay to a
peer that predates the field is refused the same way, before the peer ever
sees it (api-http.md §3.3). The id must be UUID-shaped, and refused as
`invalid` if it already names a conversation this machine has on record for
the same `cwd` — starting a second conversation under it would make two
conversations share one transcript. A later read whose own resolution
disagrees with the requested id is a loud, named mismatch, never a silent
overwrite of one with the other — the same invariant §2.9 already states for
a replaced process's stale identifier.

**`agentSpec` is a definition the create carries, where `agent` is a name the runtime must already
know** (muster #509). A client that wants "this persona, on whichever runtime and model the person
picks" would otherwise render each runtime's native agent format itself and keep the copies in step,
and a hand-made copy drifts. `agentSpec` sends the definition instead, and each driver translates it
into its runtime's own form **for that one session only** — nothing is written into any account's or
project's configuration.

```
AgentSpec {
  name          : string             // what the session reports as its agent; need not exist beforehand; lower-case letters, digits, hyphens, at most 64
  description?  : string             // one line
  prompt?       : string             // the system prompt; at most 64 KiB
  instructions? : string[]           // shared rules layered after the prompt, in order; at most 32, each at most 64 KiB, the whole (with every command prompt) at most 256 KiB
  knowledge?    : AgentKnowledge     // the agent's memory home
  model?        : string             // a hint like the top-level `model`, validated where the driver validates models
  access?       : "ask" | "allow" | "sandboxed"   // how much the session may do unattended; absent = the runtime's ordinary posture
  mcpServers?   : string[]           // NAMES of tool servers the machine's operator configured, that the session must have (muster #631); at most 32
  commands?     : AgentCommand[]     // reusable instructions, run by sending `/<name>` as ordinary input (muster #631); at most 32
  plugins?      : string[]           // NAMES of plugins the machine's operator allowed, that the session loads (muster #631); at most 8
}
AgentCommand {
  name   : string                    // lower-case letters, digits, hyphens, at most 64; used once
  prompt : string                    // the instruction; not blank, at most 64 KiB, no control characters but line breaks and tabs
}
AgentSpecParts {
  commands   : boolean               // this runtime translates `commands`
  mcpServers : boolean               // … and `mcpServers`
  plugins    : boolean               // … and `plugins`
}
AgentKnowledge {
  index : AbsolutePath               // read live from the file at create, never a copy kept across sessions; at most 256 KiB; must be inside `home`
  home  : AbsolutePath               // told to the agent; readable under any sandbox or posture
  write?: boolean                    // also grant write under `home`; absent asks for read only
}
```

The service assumes no folder layout: `knowledge` is given as absolute paths by the client, whose
location is its own configuration. `prompt` and `instructions` reach the runtime as the agent's
system prompt and instruction layers and never as command-line text (§5.3). A driver that cannot
translate every part of a definition refuses the create `unsupported` with reason
`agent-spec-unsupported` — `supportsAgentSpec` (§4.3) says so in advance, so a client falls back to
`agent` by name on a driver without it — and never starts a session that follows less of the
definition than was sent (§5.6). A definition that names a plugin is the exception to the reason and
the fall-back (below). The same refusal comes from a relay to a peer that predates the
field.

**A definition names tool servers and plugins; it never defines one** (muster #631). Only the
machine's operator configures a tool server or allows a plugin. A definition picks from them by name,
so sending one never gives a caller the power to start a process of its own. Server and plugin names
are 1-64 letters, digits, `-` and `_`; a repeat in any of the three lists is refused. Naming a tool
server adds a requirement and no server: which servers a session gets is still the operator's
selector, and a name whose server does not apply to the session (or that the operator has not
configured) refuses the start `invalid`, saying which. Commands are text the definition carries. A
runtime says which of the three parts it translates in `agentSpecParts` (§4.3), and a create using a
part that is not declared `true` is refused `unsupported`, naming the part, with reason
`agent-spec-unsupported` when the definition names no plugin. Names are judged against the operator's current settings at the create **and at every
relaunch**: a server or plugin removed since then stops the relaunch, which keeps the session.

**A named plugin is there or the session is not** (muster #631). A plugin has a say over every tool
call, so a definition names one to be bound by it, and each of these refuses the start `unsupported`:
a bypass session (`access` `allow` or `sandboxed`, an unattended posture, `permissionMode: "bypass"`;
the pre-approved mode that keeps a plugin is `permissionMode: "auto"`, muster #656, sent without
`access`); an `auto` session none of whose named plugins has a hook that runs before a tool call
(`tool.execute.before` on 1.x, `execute.before` on 2.x); a
runtime line that loads none; a sandbox that allows loopback only (the 1.x line only: a 2.x plugin
installs nothing); a file that cannot be read; a file the session itself could replace; a plugin that
did not report it loaded on 1.x; and on 2.x, one the runtime does not list `active` by its directory
within the readiness budget, one it lists `failed` (including a 1.x-shaped module), and an inline
`OPENCODE_CONFIG_CONTENT` that is not a plain JSON object. On 2.x the session lists each plugin's
directory under `plugins`, allows only those with a `plugin.use` policy, and names them again in the
inline configuration applied after the project's, so a project cannot remove or replace one; the
cost is that such a session loads no other plugin. **No refusal of a definition that names
a plugin carries the reason `agent-spec-unsupported`** — these, a part a runtime does not translate,
a runtime or a peer that translates no definition at all — and none advises leaving something out, so
a client does not answer one by starting the session without its plugin. A relay of such a definition
asks the peer what it translates on every create rather than trusting a cached answer.

`agentSpec` and `agent` together are refused `invalid`, as are `agentSpec.model` together with the
top-level `model`, and `agentSpec.access` together with `permissionMode`, `posture`, `sandbox`,
`isolateEnvironment` or `isolateConfiguration`: each pair answers one question in two ways. `access`
is lowered onto the fields every driver already honours — `allow` to permission mode `bypass`,
`sandboxed` to an unattended posture — so a value this machine cannot enforce is refused (a
sandboxed agent on a runtime that cannot confine is `posture-unenforceable`) and never weakened. A
**per-machine operator policy** (`createPolicy`, docs/install.md) may set or raise `access` for an
agent by name; the operator's value wins over the create's, and a value neither can honour refuses
the create with the reason.

**A machine may make a sandbox the default, or require one** (muster #438). The operator's `createPolicy`
(docs/install.md) may carry a `sandbox` rule for a runtime or agent: a profile given to a create that
names none (`default`), or one every create is held to (`required`). The same rule as everywhere in this
section holds: a `required` profile a runtime cannot enforce refuses the create `unsupported` and is never
started weaker, and a create's own profile is accepted under it only when it grants nothing the required one
does not — it may narrow, never widen, which is a profile comparison and so is defined by the grants
(§2.1's `readPaths`, `writePaths`, `network`) and not by the mechanism. A `default` that cannot be
enforced is not applied, because a create that asked for nothing is not refused for lacking it. The policy
is a statement about THIS machine's sessions: a create relayed to a peer is judged by the peer's.

**A machine may start a confined session from a package-cache seed by default** (muster #499). The same
`createPolicy` may carry a `packageCache` key: a seed and the managers it serves, `private` by construction
(a default can never be `shared`, so no configuration removes the wall between sessions for a caller who did
not ask). It is given to a create that is already confined and names no package cache, and a create may say
none (`SandboxSpec.noPackageCache`, a posture's `packageCache.none`). It confines nothing by itself and, like
a `default` sandbox, is not applied where the runtime cannot enforce it rather than refused.

**`isolateEnvironment` is a requirement, not a hint** (muster #280). It asks that the
session's process carry ONLY a built environment — a small documented base, this machine's
`sessionEnv` entries that apply (#94), and the create's own `env` — and nothing inherited from the
service. A driver that cannot deliver that (`isolatesEnvironment: false`, §4.3) refuses the create
`unsupported`, before any side effect, rather than start a session that leaks the service's
environment into a caller that asked for less (§5.6); a relay to a peer that predates the field is
refused the same way (api-http.md §3.3). It is a plain boolean: there is no honest request for the
opposite, and a driver that always isolates simply honours it. What it does and does not promise is
in §4.3.

**`isolateConfiguration` is a requirement, and it narrows what the session LOADS** (muster #392).
A session the service creates also loads the configuration of the account the service runs as: the
user-level settings (hooks, plugins, permission rules, enabled tools) and the user-level tool
servers. `isolateConfiguration: true` asks that the session's configuration be exactly what the
create named — its `settings`, its `mcpConfig`, its `contextRef` — plus the working directory's own
project settings, and nothing from that account. The one tool server it loads that the create did not
list is the service's own messaging tool (muster #640, ADR 640), which is not configuration of that
account. It is the right request for a client that runs
sessions on behalf of other people: a rule that denies the owner's servers one by one leaves open
any server the owner adds later, while this leaves it unreachable by construction. A driver that
cannot deliver it (`isolatesConfiguration: false`, §4.3) refuses the create `unsupported`, before
any side effect, never a session with less isolation than asked (§5.6); a relay to a peer that
predates the field is refused the same way (api-http.md §3.3). It is a plain boolean, and it does
not confine what the loaded session can then touch — that is `sandbox` and `posture`. One
consequence a caller must plan for: an `agent` named alongside it must be defined at the working
directory's project level, because an agent defined only at user level is not loaded and the
runtime refuses to start rather than substitute another. Engine-neutral callers spell it
`posture.configuration: "given"` (api-http.md §3.3).

**The terminal runtime gives every session the messaging tool** (muster #640, ADR 640). With
`sessionCredentials` on, a create, a resume and a relaunch name the service's tool server
`muster-sessions` to the agent after the create's own `mcpConfig`, approve its calls in advance, and
keep the loopback address out of any proxy the session has. The credential is read from its file as
the agent connects, so it is on no command line. A start never fails for want of the tool:
`messagingTool` says why a session is without it, among the reasons a sandbox whose closed network
closes loopback too (Linux).

**An account folder is a configuration folder for a second account** (muster #790). On the terminal
runtime a create whose `env` (or the machine's `sessionEnv`) sets `CLAUDE_CONFIG_DIR` to a direct
child of the service's account root (`<state dir>/accounts/<name>`; a name starts with a letter or
digit and holds only letters, digits, `.`, `_` and `-`) starts a session on that folder's account.
The session is given the folder's one path, however the create spelled it. Before the session starts
the service prepares the folder: the runtime's transcripts and per-process records, and the user's
configuration (settings, instructions and what they import, agents, commands, skills, rules,
plugins, hooks), are linked to the default folder; the state file is copied once, without the
default account's identity or caches; the sign-in is never linked or copied. A configuration entry
the folder already has, a link included, is kept and logged.

Answers a person gave once (folder trust, imports, one-time questions, tool-server and API-key
approvals) are then carried between the folders, adding only: an answer is never turned into its
opposite, and where two folders answered one question differently neither answer is carried. One
exception: for the runtime's browser-tools question the default account's answer is the one carried,
to the folders that have none, and a folder with its own keeps it (muster #887). Tool servers are
copied from the default account only.

A folder that cannot be prepared, or a path under the account root that is not such a folder, is
refused `invalid` and no session is started; a refused preparation may already have made some of the
folder's links. A sign-in or state file that is a link, or not a plain file, refuses the folder. Any
other `CLAUDE_CONFIG_DIR` is passed on as before and nothing is written to it.

Under `sandbox` the session may read its own folder and the shared entries, and never another
account's: a grant that covers the account root, or lies in another account's folder, is refused
`invalid`, on the default account too, and a link leading out of the folder is not followed into a
grant. No session is granted an account folder to write, its own included: a write grant or working
directory inside one is refused. Where a default grant of the service's own would take the state
directory in (the directory the agent is installed in, say), it is narrowed to leave the whole state
directory out: only the directories beside the way down to it are granted, and what the session needs
inside it is granted by name.

**A session is bound to one account** (muster #795). A create names it with `account`, or starts on
the machine's default account; the session, its resume, its relaunch and its closed record keep it,
and nothing moves a running session. A bound session is handed no token and no configuration folder
by the machine's own configuration or environment, so the account it reports is the one it runs on.
Where the account cannot be used the create is refused; no other one stands in for it. An account
folder named with `CLAUDE_CONFIG_DIR` is reported and kept the same way (api-http.md §3.3).

**`sandbox` is a requirement, and it is refused rather than degraded** (muster #281). Environment
isolation decides what a session is *handed*; it does not decide what the session can *reach*. A
process started with a clean environment still reads the service user's home directory (git and
forge CLI configuration, SSH keys, other projects), connects to that user's multiplexer and agent
sockets, and talks to the desktop's system services. `sandbox` asks the driver to wrap the session's
process — and so every tool the session starts — in the host's own sandbox facility. Its absence is
no sandbox; its presence, even as `{}`, is the default profile.

```
SandboxSpec {
  readPaths?    : AbsolutePath[]   // readable in addition to the defaults
  writePaths?   : AbsolutePath[]   // readable and writable in addition to the defaults; never a shared temporary directory
  network?      : "open" | "closed"  // default open; closed = loopback only (stricter on Linux, below)
  packageCache? : { path: AbsolutePath, mode?: "shared" | "private",   // default private
                    allowFullCopy?: boolean }                         // default false
  noPackageCache?: boolean         // no cache even where the machine gives one by default (#499); excludes packageCache
}
```

The defaults are deliberately narrow. Readable: the session's working directory and its own private
directory, the runtime's own install, and the system's program directories. Writable: the working
directory and the session's private directory (which holds its `TMPDIR`), and a few device files.
Everything else is denied, and the caller can only *add* paths — the allow-lists that keep the
runtime working are carried in the driver and no create can widen them. A path must be absolute and
clean; a grant that is, or contains, the service user's home directory is refused `invalid`
(it would put back exactly what the profile removes) however the path is spelled — through a
symlink, or in another letter case on a volume that ignores case — as is a writable grant on a
shared temporary directory. The shape of a malformed request is a `400` on any machine.

**What "denied" means is three classes, together** — because each is a way out of the other two,
and a platform that cannot deny all three does not offer the capability (§4.3) rather than a weaker
profile under the same name:

- *Files.* Reads and writes are denied outside the granted paths. Metadata (does it exist, how big)
  stays readable so a program can walk to a directory it was granted.
- *Unix-domain sockets.* A path-based file deny does not cover a **connect**. Measured: inside a
  profile that denied the home directory, the multiplexer's server socket was still connectable —
  and a command started through it runs *outside* the profile, with the user's full home — and so
  was the SSH agent's socket. Connects are denied outright, with one exception: the system name
  resolver, while the network is open. A file grant on a directory does not make a socket inside it
  connectable.
- *System services.* With the first two closed, the clipboard was still readable, `open` still
  launched applications outside the profile, and scripting events still drove other applications.
  Service lookups are denied except a short allow-list a process needs to resolve users and names
  and write a log line.

**A confined session cannot signal a process outside it, on either platform** (muster #1054). On
macOS the profile denies `signal` and allows it only to processes in the same sandbox
(`(allow signal (target same-sandbox))`); on Linux Landlock ABI 6 scopes signals to the sandbox.
A process the session starts can still be signalled, so its runtime can stop a command it started;
the session can no longer end another session, the service, or any other process of the service user.

**The temporary directory is the session's own.** Each session has a private `TMPDIR` inside its own
directory (§4.3, `isolatesEnvironment`); writes to the shared system temporary directories are
denied, because concurrent sessions would otherwise share a writable directory — a cross-session
side channel.

**On macOS the toolchain behind `git` is reachable** (muster #484). `git` there is a shim that loads
its toolchain from the developer directory the host selected, and a versioned Xcode app is outside
the system directories the profile reads. The driver therefore either points the session at the
Command Line Tools (`DEVELOPER_DIR`, §4.3) or adds the selected directory to the reads; a create
cannot name that variable.

**On macOS the per-user temporary directory stays denied, and the toolchain shim's cache is moved out of
it** (muster #505). The system names a per-user temporary directory of its own (`confstr`'s
`_CS_DARWIN_USER_TEMP_DIR`); other processes keep hand-off files there, so the profile never grants it,
by prefix or otherwise: a grant on a name inside it (`tmp.` for `mktemp`'s fallback) would match every
directory another process made with `mktemp -d`, and a profile cannot tell a session's own from those.
Two things in a session reach for that directory regardless of `TMPDIR`. The toolchain shim behind `git`,
`cc` and `python3` keeps a lookup cache there, which the driver redirects into the session's own `tmp`
(`xcrun_db`, §4.3), so the refused write no longer prints an error into every tool output. And
`mktemp -d`, or `mktemp -t`, with no template: on macOS it prefers that directory and consults `TMPDIR`
only when the system gives none, so it is refused in a confined session whatever the environment says. A
program that needs a scratch directory there names it — `mktemp -d "$TMPDIR/x.XXXXXXXX"`.

**The profile replaces a harness's own sandbox; it never nests inside it.** A macOS profile cannot be
applied from inside another (`Operation not permitted`), so a harness that ships its own sandbox
fails closed under this one and refuses every shell command. A driver whose runtime has one must
tell it to stand down. (The opencode driver's runtime has none.)

**Network posture is open or closed, nothing finer.** The platform sandbox cannot filter by
hostname, and the model API a session talks to needs the network. `closed` leaves loopback only (the
runtime's own server lives there), so a closed session works only against a model that is reachable
over loopback. The capability lists the postures a driver can enforce and implies no host filtering.
Measured on macOS: the platform's loopback includes the host's own network addresses, so a service
listening on one of them is reached by a closed session (muster #952).

**On Linux a closed network is stricter than "loopback only", never weaker** (muster #439). The
kernel's network rules cannot tell loopback from any other address, so the Linux mechanism
(`linux-landlock-seccomp`) allows no outbound connection at all while the network is closed, loopback
included, and no UDP, so no name resolution. What still works is being connected to: the runtime's own
server, on the one port the service named, is reached by the service, which is not confined. The
posture's name is unchanged; the capability's `mechanism` says which meaning a caller is getting, and a
caller that needs a closed session to reach a model over loopback uses an open network there. The same
mechanism also denies creating a unix socket at all, where the macOS profile denies connecting to one,
and needs a kernel with Landlock ABI 6 (Linux 6.12); it is absent, with the reason, on any other.

**A package cache is part of the profile's shape**, because a dependency install is impractical
without one and the home directory is closed. `private` (default) gives the session its own copy of
the named directory, made when the session starts — copy-on-write where the filesystem has it, a
plain copy otherwise — so no write path is shared between concurrent sessions and what the session
installs never reaches the original. A copy-on-write copy cannot cross volumes, so where the host can
clone at all, a `private` cache on another volume than the session's directory is refused `invalid`
before anything is copied, naming the two volumes, unless the request sets `allowFullCopy`: the full
copy is then made and reported as `copy` (muster #448). `shared` grants the named directory itself,
writable.
Either way the session finds the directory it should use in `MUSTER_PACKAGE_CACHE`, and
`state.sandbox.packageCache` says which mode and which kind of copy was used.

**What a `201` does not mean, and what the caller must do.**

- *The working directory is untrusted once a sandboxed session has run in it.* The session controls
  any repository configuration inside it (filter drivers, external diff programs, file-system
  monitors, hooks). A git command run **outside** the profile on that directory afterwards — by this
  service or by its caller — executes code the session chose: a sandbox escape. This service never
  runs git on a session's working directory. A caller extracting the result (a diff, artifacts) must
  do it inside the same profile, or with every exec-capable setting overridden.
- *The working directory is resolved when the session's process starts, not again.* Where the
  host matches a profile against paths, moving the directory afterwards — renaming a parent folder
  and leaving a link at the old name — puts the name the process still uses outside what the
  profile grants, and the session's runtime then refuses every request. Such a session is listed
  `unknown`, and a read of it fails, with evidence that names the path the profile was planned for
  and the path the directory resolves to now; one whose directory no longer resolves says so. Every
  start plans the profile again from where the directory is now, so the service starting again over
  its records repairs a session that has one, and closing it and creating it again repairs any (muster #474).
- *Setting up the working directory is the caller's job, and it comes first.* A test loop that diffs
  against the repository's trunk needs the trunk reference to exist before the session starts (a
  clone fetched at one commit has none, and diff-based gates refuse to run); it cannot be fetched
  from inside the profile once the credentials are out of reach. Seed the reference, pointing at the
  start commit, before creating the session.
- *Tests that start their own multiplexer fixtures* fail inside the profile unless pointed at a
  private socket under the session's own directory — their connect to the default socket is
  exactly what the profile denies.
- *The model-provider key is still in the session's environment*, and the profile does not hide it
  from the session's own tools (§4.3, `isolatesEnvironment`).

**`labels` are caller facts, not hints and not configuration** (muster #153). A caller
attaches what IT knows about a session — the unit of work it serves, the working tree it uses, what
kind of session it is — and the service stores them, returns them on every read of that session,
filters on them, and assigns them no meaning, exactly as it assigns none to a session's icon. They exist so
"is any machine already working on X" is answered by reading a fact rather than by pattern-matching
names, which are mutable, collide across machines (#19) and cannot carry a session's type once the
icon is part of the name. Labels are **not** a lock, a claim or a lease: two sessions may carry the same
pair and the service says nothing about it. Bounded to 16 pairs, keys of 1–128 bytes that do not
contain `:`, values of at most 128 bytes; a map outside those bounds is refused `invalid` naming the
limit, never truncated. Labels may also be changed after creation (api-http.md §3.3, `labels`).

**`done` is the one label key the service gives a meaning to** (muster #609). Its value is the
caller's own signal, `<signal>@<RFC3339 time>` — the signals `wrap`, `shipped`, `verdict`, `intent`
and `hub` — and it means **"this session's work is finished; nothing in it needs saving"**. It is set
like any other label and is otherwise opaque, with one exception to the no-meaning rule above:
**the service clears `done` when it accepts new input for the session** (api-http.md §3.3), because
new input means new work. The clear is an ordinary label change, announced as `session.labels` with
the resulting map. The service does this and no client can, because input from other callers and a
send the service is holding (`deferred`) never pass through the client.

The client side of the contract is symmetric: a sweep that closes idle sessions may close a session
carrying `done` only once it has been quiet for the sweep's own **done window**, and it must ignore
`done` when the session's last turn ended more than **15 minutes** after the label's time — that
covers text typed straight into the terminal, which the service never sees as input. Every veto the
sweep already applies still applies; `done` is one more reason to close, never an override.

**The service closes by these labels itself** (muster #694), so a client need not sweep for them. The
**closer** closes a session carrying `done` once it has been quiet for the server's `doneIdle`
(default 5 minutes), reason `done`; and a session carrying `idle-close=<minutes>` (a positive whole
number, given at create or later through `POST …/labels`) once it has been quiet that long, reason
`idle-lease`. Without either label nothing changes. **Quiet** starts where one rule says, and a time the service does not know is never read as quiet: (1) *last
activity* is the later of the last input the service accepted and the last time it saw the session `working`
or `starting` (an event, or its own reading); (2) a known turn end (`state.usage.lastTurn.at`) that is not
earlier than the last activity starts the clock, so a session that reports its turns is read exactly so, also
after a restart; (3) otherwise the clock starts at the first moment after the last activity that the service
saw the session not working — the current reading counts — and until it has seen that, nothing is closed;
(4) with no turn end, no input and no work ever seen, it starts at the later of the label's last change and
the moment the service first followed the session, and not before the session was seen not working;
(5) `unknown` is neither working nor quiet and never starts the clock. A restart, or a runtime that cannot
read its turn figures yet, therefore costs at most one more quiet period. Because a session whose turn end
the service cannot read has no other way to be seen working — the event lane runs only while a client
listens — the closer reads such a session on **every** pass, not only when it is due, so a turn typed
straight into the terminal that is running at any reading is seen; a session that reports its turn end
keeps the due-gated reading, and a reading that stops carrying a turn end an earlier one carried starts
the clock there, because the stretch before it was unobserved. At close time — a single-session read, never a listing — the closer
does **not** close a session that has a `keep` label (any value); input the service holds (`deferred`);
a pending prompt or permission dialog, or unsent text in the composer; a turn in progress or a status
it cannot read; or, for `done`, a last turn that ended — or work the service saw — more than 15 minutes after the label's time
(someone typing into the session directly; that veto belongs to `done` alone: a session that also carries
`idle-close` is then judged by its lease). New
input clears `done` and restarts the clock. The close is announced as `session.closed` with `reason`
(`done` or `idle-lease`) and `principal: "muster"` (api-http.md §4). It is on by default and cheap
while there is nothing to close: it runs only while some session carries one of these labels.

**`marker` and `markers` are gone** (muster #935, [ADR 934](../adr/934-the-icon-is-part-of-the-name.md), step two
of the same ruling). A session's icon MUST be carried at the end of `name`, and a driver that numbers
a taken name MUST number in front of the icon. A create body that carries `marker` (any value) is
refused `invalid`; a rule scope that carries `markers` refuses the configuration when it loads;
`Session` has no `marker` field; and a rule is scoped by `agents` or `runtimes`. A reader that meets
an `appliesTo` with no key it knows MUST treat the rule as scoped, never as one for everyone: the
service emits `appliesTo` only for a scoped rule. A session opened before the upgrade keeps its name;
at its next start it is matched by its runtime and agent only, so a rule that named a marker must be
rewritten, not deleted, to keep covering the sessions already open.

**A created session must be the same KIND of session the substrate's own
launcher produces.** This is normative, and it is the rule the three fields
above exist to make satisfiable. A service that creates a second-class session
— one that cannot be reached remotely, or lacks the environment an agent needs
to call a tool, or does not carry the naming its ecosystem keys on — has forked
the model, and a fork in the model is what this specification exists to remove.
The failure is worth stating precisely because of its shape: such a session
**starts, lists, reads and drives perfectly**, and the divergence appears later,
elsewhere, looking like an agent fault rather than a creation fault.

**`remoteControl` absent is not `remoteControl: false`.** Absent means "whatever
a first-class session on this substrate gets", which is what a caller who has
never heard of the field wants. Only an explicit `false` opts out. A boolean
whose zero value silently meant "off" would make every unaware caller produce
the second-class shape — which is precisely the defect.

**Naming rules belong to the driver, not to a client.** A driver that applies
conventions — sanitizing, numbering a collision, stamping a type — must apply
them to every creation path, not leave them to whichever client happens to know
about them. Rules enforced by one client are not rules; they are a convention
that holds until a second client exists. Where a driver derives a name, the
resolved string is what the session carries **everywhere its identity appears**
— the id, any remote-control binding, the agent's own name — from birth.
Resolving the name after building the invocation, so that one of those is bound
to a name the session does not have, is the same invisible-until-later failure
as above.

> Origin: Appendix A, F51.

### 2.2 SessionRef

```
SessionRef {
  machine       : MachineId
  id            : string        // opaque, made by the service, scoped to (machine, runtime); fixed for the session's life
  name?         : string        // the session's current, human-facing handle; separate from the id
  previousNames?: [string]      // names this open session held earlier, newest first; absent when there are none
}
```

A session also carries **`previousNames`** — the names this open session held
earlier, newest first, absent when there are none — so a caller that addressed it
by a name it used to hold can see the string it used in the answer (api-http.md
§3). The list is kept durably for the life of the session, across a restart of the
service (muster #871). It is in the block above because the block is held to the
shape the code has today (`spec_fields_test.go`); it is built by muster #871 and
the wider contract is
`docs/adr/870-a-session-has-a-fixed-id-made-by-the-service-and-a-separate-name.md`.

**With the fixed-id setting on (#873).** **The id is made by the service and does not
change; the `name` is a separate,
mutable handle.** At create the service mints an opaque id — 10 characters,
lower-case letters and digits, URL-safe (muster #869) — and the `name` follows the
rules it always did, the driver owning sanitizing and numbering (api-http.md
§3.1). A `rename` (§3) changes the name and nothing else, so the id is **fixed
for the session's life**: it is the same before and after a rename, and a caller
that holds it never has to re-key. Where a runtime has its own substrate handle —
the multiplexer session's name, the runtime's own title — the driver moves it to
match; where it has none (an agent runtime that speaks a protocol, ADR 805) the
name is the service's alone. Where a runtime already addresses its sessions by a
fixed id of its own — the subprocess runtime, whose session id does not move on a
rename — the service **adopts that id** rather than mint one over it, and such a
session's `session.renamed` takes the fixed form whatever the setting (§3). The
runtime's own session id is never the name. On such a runtime a rename changes
the name and leaves the id (muster #872). On the terminal runtime with the setting
off, the resolved name *is* the id and a rename moves it.

**A service-made id is never given to another
session.** It is machine-scoped, so
a caller must never treat it as a globally unique identity, but it does not
recur: once a session closes, its id is not handed to a new one. Only ids minted
before this contract — which *were* the resolved name — can recur, because a name
can be taken again. §5.4's rule against destroying on an id match alone rests on
an id not being an identity a caller can corroborate by itself, not on reuse.

A session is addressed by its id first, then its current name, then an old name;
a live session's conversation id is not an address and keeps its own refusal
(api-http.md §2). Authority does not depend on which of these was used: the
service resolves the address to a session and runs every check on **that
session**. The decision is muster #870
(`docs/adr/870-a-session-has-a-fixed-id-made-by-the-service-and-a-separate-name.md`).

**Fixed ids come behind a setting, off by
default**: with it off
nothing on the wire changes, and a session created with it off has the old shape —
its id is the resolved name, a rename moves it, and `session.renamed` carries
`from`/`to` (api-http.md §4). Tracking earlier names (muster #871) and serving
`rename` on every runtime (muster #872) hold whether or not the setting is on. A
session created while the setting was on has a fixed id separate from a name, and
one already fixed stays fixed even if the setting is later turned off.

### 2.3 SessionState

```
SessionState {
  status     : Status
  confidence : "observed" | "inferred"
  evidence   : string             // human-readable provenance
  since?     : Timestamp | null
  prompt?         : SessionPrompt // the question this session is blocked on (§2.7)
  waitingOn?      : WaitingReason // WHY status is waiting_input
  ambiguity?      : Ambiguity     // WHY status is unknown, when the driver can say (#582); a closed enum so a client never parses `evidence`; absent for every other status, a driver that does not classify its unknowns, and a peer built before it existed
  composerDigest? : string        // fingerprint of unsent composer text
  strandedDelivery? : boolean     // true only with waitingOn unsent-input: the unsent text is a message THIS driver delivered and reported queued, handed back by the runtime (#240)
  screenDigest?   : string        // fingerprint of the screen read — corroborates `keys` (§3); only from a driver declaring deliversRawKeys (§4.3)
  quota?          : QuotaBlock    // the block of the credential THIS session runs on (muster #490): set on any session whose credential is blocked — including one that is not itself refused, which is why status and this field can disagree (#622) — and also with waiting_input when a usage-limit notice shares the screen with unsent composer text (#625) — the unsent text wins the status, the notice rides here
  lastTurn?       : TurnEnd       // how the most recent turn ended, if the driver knows
  stalled?        : Stall         // status is `working` and nothing has been drawn for the whole stall bound (#391); only from a driver declaring observesStall (§4.3); absent = not judged stalled, never "healthy"
  turns?          : integer       // agent turns completed since the most recent prompt delivery (#111); 0 is a finding, absent means the driver could not count
  credentialGeneration?: Timestamp // when the local sign-in THIS session runs on was last written, read at read time (#12): its account folder's own for a session on one (#833), else the machine's (its sign-in file where the runtime keeps one, else a state file that also moves without a sign-in, #853); a change alone is material only when read from a sign-in file, and a state-file change still travels on other events (#1017); absent = could not tell
  controlChannel?: ControlChannel  // what the RUNTIME says about its own remote-control channel (#48)
  permissionMode?: PermissionMode  // the permission mode the runtime shows the session to be in, when the driver can read it (#194); absent = nothing was read
  sandbox?       : SandboxState    // the profile the session runs under (#281): mechanism, denied classes, network, granted paths (defaults included), package cache; absent = not sandboxed
  warnings?      : Warning[]       // footer notices the driver read below the composer (#230); absent = none found, not merely unobserved
  usage?         : Usage           // what the session has spent, as its RUNTIME reports it (#285): summed over every request; absent = not yet known, never zero
  scratch?       : ScratchUsage    // how much the session's scratch directory holds (#419, #431); absent = no such directory, or not measured yet — never zero
  memory?        : ResidentMemory  // the resident memory the session's runtime processes hold (#535); Linux only; absent = no process of the session's own to measure, or not measured yet — never zero
  openTasks?     : OpenTask[]      // background work the session started and has not heard back from (#963); on the single-session read only; `[]` = none, absent = not known; never changes `status`
  messagingTool? : MessagingTool   // whether the session was started with the service's messaging tool (#639); absent = the driver does not say, never "it has none"
  messageLimit?  : MessageLimitState // the open occurrence of the per-session message bound (#750); absent = no occurrence is open, never "nothing has arrived"
  engine?        : EngineState    // where this session's engine is — waking | awake | asleep (#1026); additive: a sleeping session still reads status `idle`; absent = the driver does not report engine state, never "awake"
}

EngineState {
  status : "waking" | "awake" | "asleep"  // waking: being started to take a message; awake: running; asleep: stopped, session stays
  since? : Timestamp                       // when the engine last entered this status, when the driver knows
}

OpenTask {
  id    : string                     // the runtime's own id for the task
  kind  : "mcp" | "shell" | "agent"  // open on read: a client must keep a kind it does not know
  tool  : string                     // the tool that started it, as the runtime names it
  since : Timestamp                  // when the runtime recorded it as started in, or moved to, the background
}

MessageLimitState {
  perHour   : integer      // the bound in force when this state was read
  reachedAt? : Timestamp   // when this occurrence opened; stays put while it is open
  lastAt?    : Timestamp   // when the bound last stopped a message; the occurrence closes an hour after this
  kept      : integer      // limited messages now waiting for this session's next turn
}

MessagingTool {
  available : boolean      // the tool connected: the session's runtime reported it, or (terminal runtime, #640) the service answered the session's handshake
  reason?   : string       // why the tool is not available, in words for a person; absent when it is
}

ScratchUsage {
  bytes    : integer       // the sum of the sizes of the regular files under the session's WHOLE directory, as the file system reports them (not the space they occupy: copy-on-write clones count at full size); a link is not followed (#431)
  areas?   : map<string,integer> // `bytes` split by where the files sit, keyed by a name the driver chooses; the figures add up to `bytes` (#431). absent = the driver does not split the directory
  asOf     : Timestamp     // when the directory was measured, not when this state was read — a driver measures at most every few minutes, off the request path
  partial? : boolean       // true when the walk stopped at its bound (a very large tree) or could not read part of it; `bytes` and every area are then lower bounds
}

ResidentMemory {
  bytes    : integer       // the resident memory of the runtime's processes, in bytes — the same figure FLEET_OPENCODE_MEMORY_LIMIT compares against (#534); a parked or dead session has no process of its own, so the block is absent, never zero
  asOf     : Timestamp     // when the runtime was measured, not when this state was read — a driver reuses a figure a few seconds old rather than walk /proc on every request
  limit?   : integer       // the effective per-session bound in bytes (#541), the figure `bytes` is compared against; absent = no bound is in force
}

Usage {
  input?     : integer      // tokens read that were not served from a cache
  output?    : integer      // tokens written, as the runtime counts them
  cacheRead? : integer      // tokens served from the runtime's prompt cache
  cacheWrite?: integer      // tokens written into the runtime's prompt cache; absent, for any of the four sums = not reported, never zero (#891)
  reasoning? : integer      // reasoning tokens the runtime reports APART from `output`, additional to it; absent = it does not split them out
  cost?      : number       // what the runtime itself reports the requests cost; absent = it reports none — never priced here
  credential?: "subscription" | "api-key"  // which of the openai provider's two accounts the session was put on (#458), named while its newest request ran on that provider; absent = the service chose none or the request was elsewhere. The set is open on read
  source     : "observed" | "inferred"   // from a structured API / inferred from a record the runtime writes
  asOf       : Timestamp    // the runtime's own newest entry counted in these figures, not the time of the read
  lastTurn?  : TurnUsage    // the same figures for the most recent COMPLETED turn
  context?   : ContextSize  // the size of the context the NEWEST request carried (#313) — one request, not a sum; absent = not yet known, never zero
}

ContextSize {
  tokens : integer      // that request's input + cacheRead + cacheWrite
  window : integer|null // the model's context window, only when the runtime's own record states it; otherwise an explicit null — this service keeps no table of windows
  model? : string       // the model that request ran on, as recorded; absent when the entry named none
  at     : Timestamp    // that entry's own timestamp, not the time of the read
}

TurnUsage {
  at         : Timestamp    // when the runtime recorded the turn as finished
  input?     : integer
  output?    : integer
  cacheRead? : integer
  cacheWrite?: integer
  reasoning? : integer
  cost?      : number
}

Warning {
  kind?: string  // closed-so-far vocabulary naming what the notice is about (today: "transcript-unreliable"); absent = notice-shaped line found, not yet named
  text : string  // the runtime's own words, trimmed; for humans and logs, never branched on
}

ControlChannel {
  state   : "active" | "connecting" | "reconnecting" | "failed" | "off"
  reason? : string  // the runtime's own words for why `failed` (muster #69); for humans, never branched on
  bridgeId : string | null  // the id the runtime's bridge published when the channel came up (muster #276); an opaque token, null when off, failed, not read or the runtime wrote none
}

PermissionMode =
  | "default"         // the runtime's ordinary mode (its own indicator calls it "manual")
  | "acceptEdits"     // file edits accepted without asking
  | "plan"            // read and plan, do not act
  | "auto"            // never asks, and something other than the person decides: the terminal runtime's own judgement (not offered on every model), or on opencode a guard plugin that may deny a tool call (muster #656)
  | "bypass"          // stops asking before it acts — the same word `SessionSpec.permissionMode` takes at create time
  | "dontAsk"         // denies any tool no rule has already allowed and never asks; entered at launch, left by the runtime's own cycle key and not re-entered by it
  | "unknown"         // an indicator area was read and named no mode — a real answer, never a guess

Status =
  | "starting"        // spawned, not yet accepting input
  | "working"         // actively producing
  | "waiting_input"   // blocked on a human or caller
  | "idle"            // alive, finished, awaiting more work
  | "quota_blocked"   // alive but refused by its provider — THIS session, per its own record (#622); a session merely on a blocked credential keeps its own status and carries `quota`
  | "dead"            // process gone
  | "unknown"         // driver cannot determine — a real answer, not an error

WaitingReason =
  | "prompt"          // a question is on screen; `prompt` carries it
  | "unsent-input"    // the composer holds text nobody submitted
  | "starting"        // muster #126: no composer painted at all yet — PromptDelivery.waitingOn only

QuotaBlock {
  credential?: string     // muster #490: the credential this block belongs to — opaque, comparable for equality, never a secret; sessions started with none of their own share "default"
  since     : Timestamp   // when the refusal happened, per a driver able to say so; otherwise when this driver first saw the notice — evidence states which (#56)
  resetHint?: string      // the runtime's own words on when it lifts; for people — a program reads `resetsAt`
  resetsAt? : Timestamp   // muster #623: when those words say the limit lifts, read by this service from the runtime's own record of the refusal. Absent when the record names no time this service can read, or when no record dated the refusal. It never ends the block
  state?    : "reset_due"  // muster #623: `resetsAt` is two minutes or more past, so asking again is reasonable. The block still stands. Absent = not yet, or no `resetsAt`
  loginChanged? : boolean // muster #623: the runtime recorded, after this refusal, that the login changed or ended. It clears nothing and moves no time
  cause?    : "credential-refused"  // muster #614: absent = a usage limit. "credential-refused" = the runtime refused the credential itself (revoked or signed out), seen as a session on it standing on the "sign-in-required" prompt; no resetHint exists, and no wait lifts it
  cutOffAt? : Timestamp   // muster #622: present only when THIS session was itself refused — the moment of its own refusal, which is what `status: quota_blocked` now turns on. Absent when the session merely runs on a blocked credential; absent too on a session refused but now working (#622 keeps the observed status)
  lifted?   : boolean     // muster #622: true when this session is still cut off but the credential's account block has ended, so the annotation now says the account is serving again and only this session's refusal stands. Absent (false) while a block is in force, and always absent when there is no cut-off
}

TurnEnd {
  outcome   : string      // "failed", or "interrupted" for a turn cut short, or "refused" for an Agent Client Protocol turn the guard refused so the agent ended it without a reply (muster #819); no TurnEnd at all is the ordinary case
  reason?   : string      // the runtime's own words; for humans, never branched on
  retryable?: boolean     // the runtime's own claim that sending anything resumes the session
}

Stall {
  since  : Timestamp      // when the screen was first seen in the state it has held since: the start of the quiet stretch, not of the verdict
  reason : string         // this driver's words for why the session reads stalled; for humans and logs, never branched on
}
```

> **`stalled` is a footnote on `working`, not a status (muster issue #391).**
> A hung runtime paints exactly like a busy one: the spinner is on screen, the
> status is `working`, and `working` is the status that means "it will get to
> your input". Measured: a session sat in `working` for about 43 hours after
> its last turn, and five sends to it were each accepted and answered `queued`
> without a turn ever starting. Nothing in the API told that session from one in
> the middle of a long turn.
>
> The status stays `working` because that is what the screen says; `stalled`
> changes what the reader should DO about it. The same shape as `lastTurn` and
> `controlChannel`, for the same reason: folding it into `status` would rewrite
> an observation with an inference.
>
> **What counts as a sign of life is only this: the screen changed.** A running
> turn cannot hold still — the spinner animates and its elapsed counter ticks —
> and a turn that completes repaints the screen. A session that reads `working`
> throughout, on a screen that is the same for the whole bound, has a runtime
> that stopped drawing. There is no guess at how long a turn should take (a
> healthy turn can run for hours and never trips this) and no reading of the
> runtime's transcript (a long tool call writes nothing for minutes and the
> session is fine).
>
> **The bound is configurable and the judgement can be switched off.** A driver
> that does not look declares `observesStall: false` (§4.3). An absent `stalled`
> is then answerable: on a driver declaring it, "not judged stalled" — which is
> not a finding that the session is healthy (§5.7); on one that does not, "this
> driver never looks", and a caller falls back to `since` and a bound of its
> own. It is also absent for any status but `working`, and for as long as the
> service has not yet watched the screen hold still for the whole bound.
>
> **The clock is the service's own.** The quiet stretch is measured from what
> this service has seen, and is not carried across a restart of it: a session
> that was already hung reads stalled once the bound has elapsed since the
> restart — late, never early. It also needs a reader to start: a session nobody
> has read since the service started has no quiet stretch yet. `since` is
> therefore "unchanged since at least this long ago", never "when the runtime
> stopped".
>
> **It clears the moment the screen changes or the status leaves `working`**,
> and a screen that goes quiet again starts a new stretch with a new `since`. A
> send to a stalled session is answered `stalled` and writes nothing (§2.4,
> api-http.md §3.3). `stalled` is a material change for `session.state` events
> (api-http.md §4), compared by `since` and not by `reason`: it fires when the
> verdict appears, clears, or begins a new stretch, never on a stall that merely
> continues.

> **`screenDigest` is present only from a driver that declares
> `deliversRawKeys` (§4.3).** It fingerprints the whole screen this state was
> read from and is the corroboration token `keys` (§3) quotes back — the same
> discipline `close` uses with `startedAt` and `discard` with
> `composerDigest`. A driver over a runtime with no screen to capture — no
> terminal, nothing to fingerprint — leaves it absent and declares
> `deliversRawKeys: false`; that absence is a real, honest answer (§5.7), the
> same shape `AttachHint` already uses for a substrate with no interactive
> attachment (§2.8). Decided by muster issue #59: the field was left out
> of this block on purpose, pending exactly this choice between a
> capability-gated first-class field and a permanently wire-only one; see
> §3's `keys` entry for what the decision costs and why it does not close the
> question it looks like it closes.

> **`controlChannel` is what the RUNTIME says about its own remote-control
> connection — never what the far end thinks (muster issue #48).** This
> layer does not model bridges and should not; whether a far end is listening,
> who owns it, whether it was archived elsewhere are all outside it. A runtime
> describing its own connection is not: it is the same kind of self-report as
> every other field here, and it is read the same way.
>
> It exists because that state is otherwise INVISIBLE. A dead control channel
> raises no prompt, blocks nothing, and changes no status — the session sits at
> an empty composer with a healthy status line and is, through every other
> field, an ordinary live session. Measured: 37 of 67 sessions came back from a
> fleet-wide recovery in exactly that state, and the supervisor that had to find
> them read pane text instead, because nothing here carried it.
>
> **`off` is the one state that is not read off the runtime's status label**
> (muster issue #269). A session without remote control renders no label, so a
> label can never say "off"; a driver reports `off` only on positive evidence it
> holds — the session was launched without remote control, or the runtime's own
> durable record shows the last enable was followed by a disconnect — and never
> from the mere absence of a label. A driver with neither leaves the field
> absent, and absent still means "not read".
>
> **Absent never means connected** (§5.7). A runtime with no such channel
> reports nothing, and so does a driver that cannot look; `observesControlChannel`
> (§4.3) is the field that tells those two apart, and an unreached peer reports
> it `assumed` rather than a bare false. It never rewrites `status`, unlike
> `quota`: a session nothing outside can reach is still running and still able
> to work, and folding one fact into the other is a precedence mistake this
> specification has already made once.
>
> A driver reading this off a screen must read it from the runtime's own chrome
> and not from the transcript. The transcript is whatever the agent chose to
> print, and the measured consequence is specific: a supervisor grepping panes
> for the disconnection notice classified ITSELF as disconnected, because its
> own tool output contained the strings it was searching for.

> **`permissionMode` is the permission mode the runtime SHOWS the session to be in
> (muster issue #194) — the read side of `keys`' `BTab`.** `BTab` cycles the
> mode and the receipt for a press says only that the screen changed under it
> (ADR 188); which mode a press lands in is the runtime's own cycle order, and a
> client that wants a named mode has to press, read, and repeat. Until this field
> existed the "read" had no answer anywhere in this API, and a client had to keep a
> handle on the terminal multiplexer to get one.
>
> **Two different absences and one explicit answer — none of them a guess
> (§5.7).** The field is *absent* when nothing was read: the driver does not look
> (`observesPermissionMode`, §4.3, is what says so, and an unreached peer reports
> it `assumed`), or no composer was on screen to anchor the indicator area to (a
> dialog owns it), or nothing was painted under the composer yet. It is `unknown`
> when the indicator area WAS read and named no mode this build recognises — a
> reworded label, a mode this list does not have, a hint painted in its place, or
> two modes at once. A client cycling toward a target stops on `unknown` rather
> than pressing on, and reads again on absence.
>
> The set is closed and a value outside it is a decode error, like `status`. Its
> members are the modes measured on a real runtime build, not the ones a settings
> file lists — including `bypass`, the mode most of an unattended fleet runs in.
> It carries no conversation and no screen text: it is one of six fixed words, so
> publishing it does not reopen the rule that `state` publishes fingerprints of the
> screen and never the screen.
>
> A driver reading it off a screen must read it from the runtime's own chrome —
> the row under the composer's closing fence — and never from the transcript, for
> the reason given for `controlChannel` above: a session whose transcript mentions
> `plan mode on` must not read as being in plan mode, or a client that stops
> cycling at `plan` stops on a lie. A change fires `session.state` (§4) like any
> other material change. It never changes `status`.

> **`usage` is what the session has spent, as its runtime reports it (muster issue
> #285).** A consumer that wants activity and cost for every session, whatever its
> engine, should not have to read each runtime's private records itself. The
> figures are the runtime's own account of itself (§5.8) — counts and a cost it
> chose to report — and never content the session produced.
>
> **It is the SUM over every request, never the last one.** A runtime reports
> usage per request and a turn is many requests (one per tool round); the last
> understates a run by an order of magnitude (measured 2–20×; one run logged 63
> thousand against 1.19 million true). `cost` is per request as well and is summed
> the same way. A runtime that writes one message as several record entries
> repeats the usage on each, and a driver counts a message once.
>
> **Absent means not yet known, never zero** (§5.7), field by field. A driver
> declaring `reportsUsage` (§4.3) that has read nothing yet leaves the block off —
> a record not found, no entry yet carrying usage, a large record still being
> read in the background. Zero is a finding: the runtime reported, and nothing was
> spent. **A sum may be absent (#891):** a runtime that knows only the size of
> the context sends `context` with none of `input`, `output`, `cacheRead` and
> `cacheWrite`, and a consumer never reads an absent sum as nothing spent. The
> same holds in `lastTurn` and in a closed session's figures. `reasoning` and `cost` are absent when the runtime does not report that
> figure and present — zero included — when it does. **`cost` is never computed
> from a price table**: a driver that would have to guess leaves it off, and a
> runtime that reports tokens only (the tmux driver's record carries no cost)
> yields tokens only. `reasoning` is a runtime's separately reported count and is
> *additional* to `output`; a runtime that counts reasoning inside its output
> figure leaves `reasoning` absent rather than double-counting.
>
> **`source` and `asOf`.** `observed` is read from a structured API, `inferred`
> from a record the runtime writes to disk — the same distinction `confidence`
> makes. `asOf` is the runtime's own timestamp on the newest entry counted, so a
> consumer seeing figures that stopped moving can tell a session that stopped
> spending from a reader that stopped reading.
>
> **`context` is the one figure here that is NOT a sum (#313).** The cumulative
> figures and `lastTurn` add up every request; the context a session is carrying
> is what the *most recent single request* read — its uncached input plus its
> cache read plus its cache write — and a turn of twenty requests sums to roughly
> twenty times that, so no consumer can derive it from the sums. A message the
> runtime wrote as several entries counts once, as for the sums. It is the newest
> distinct request on the session's own thread: a delegated agent's requests
> (the runtime marks them) are spend, counted above, but are not the size of this
> session's context. It follows the newest request and is not a running maximum,
> so it falls when the runtime compacts. **`window` is the model's context window
> only when the runtime's own record states it, and `null` otherwise** — this
> service keeps no table of model windows (it would go stale, and it is not the
> runtime's account of itself, §5.8), so a client wanting a ratio brings its own.
> Absent follows the rule above and is never `tokens: 0`: no request read yet, a
> runtime that does not record per-request figures, a read that failed, or a
> request that read nothing. `reportsContext` (§4.3) says whether it can ever
> arrive, separately from `reportsUsage`, because a runtime can report what a
> session spent without recording each request's own figures. Only these numbers
> leave the record — no content. No threshold and no "full" judgement is made
> here; that is a client's policy. It moves on the same `session.state` events as
> the rest of `usage`.
>
> **Per-turn figures ride on the state, not on a separate event.** No turn-end
> event exists; a turn ending is a `session.state` carrying `usage.lastTurn`
> beside the cumulative figures. A consumer summing off the feed needs no poll and
> no new event kind, and a poller reads the same field. A turn is the span between
> two of the runtime's own turn-boundary markers (the tmux driver) or the
> assistant messages after one user message (the opencode driver); a turn in
> progress is in the cumulative figures and is not yet `lastTurn`. A change in any
> figure fires `session.state` (§4 of api-http.md): once per completed request,
> never per repaint. It never changes `status`.

> **`scratch` is how much the session's scratch directory holds (muster issues
> #419, #431).** A session that waits for a person for a day can sit on gigabytes of
> test fixtures, build output and tool caches in its own directory, and nothing said
> so until the disk was full. `bytes` is the sum of the sizes of the regular files
> under the session's **whole** directory, as the file system reports them — not the
> space they occupy, and a link is not followed. It is the whole directory because
> closing the session removes all of it: a figure for the temporary files alone read
> 8.5 GiB for 45 sessions whose directories held 49.2 GiB, the rest being the caches
> and toolchains their tools had fetched and the temporary files of sessions that had
> died. **It can overstate the space in use**, because it counts apparent size:
> copy-on-write clones, and files hard-linked in several places, count at full size
> each time they appear.
>
> `areas` says where the bytes sit, so a client can tell disposable build output from
> caches and the runtime's own state. The keys are the driver's own; the `opencode`
> driver reports `tmp` (what the session's tools write as temporary files), `home`
> and `xdg` (the runtime's configuration and data, and the caches and toolchains its
> tools downloaded), and `other` — present only when the directory holds something
> outside those three. `bytes` is always the sum of the areas.
>
> **A dead session has a figure for as long as its directory exists.** The directory
> outlives the process until the session is closed, so a session that is `dead`
> still reports what it holds; the figure goes when the directory does.
>
> It is **measured, not live**: a driver walks the directory in the background,
> bounded, at most every few minutes, and never on the request path, so `asOf` says
> when and a reader seeing a size that stopped moving can tell a quiet directory from
> a reader that stopped reading. A walk is bounded so that it cannot cost the machine
> more than it is worth — by the number of entries, by time, by how many walks run
> at once, and by how soon a long one is repeated — and the bounds are well above what
> a session's directory has held, so a large tree is measured in full. A session whose
> process has exited cannot grow its directory, so a complete walk taken after the exit
> is its figure for good. `partial` is true when the walk stopped at its
> bound or could not read part of the tree, so `bytes` and every area are then lower
> bounds. **Absent means no figure** — the driver keeps no such directory for the
> session, the directory is gone, or it has not measured it yet — **never zero**
> (§5.7). Nothing is removed while the session lives, because a tool may be using the
> files; closing the session removes the directory (the opencode driver): the path is
> gone when the close returns, and what was in it is deleted afterwards. It is not a
> material change: it moves with every file written, so a feed that fired on it would
> storm. A poller reads it off the state.

> **`openTasks` is the background work a session has started and not heard back
> from (muster issue #963).** A session reads `idle` while its runtime still owes
> it a result: the turn that started the work has ended. A task enters the list
> when the runtime records it as started in, or moved to, the background, and
> leaves when its completion notice is recorded or it is stopped. It is read from
> the conversation record, so it survives a service restart, and it names the work
> without carrying it: no arguments, results or message text. `[]` says none;
> absent says not known, and a driver answers absent rather than a list it cannot
> stand behind. `status` keeps its meaning. `kind` and `tool` are there because
> not all work ends: a client decides which kinds it waits for. It is carried by
> the single-session read alone — not by a listing and not by an event, so it is
> not a material change.

> **`memory` is the resident memory the session's runtime processes hold (muster
> issue #535).** The driver already measures it to enforce
> `FLEET_OPENCODE_MEMORY_LIMIT` (#534): a runtime whose processes hold more than the
> limit is stopped, and over hours a runaway grows by gigabytes. Reporting the same
> figure on the state lets a client see a session grow *before* it is stopped, instead
> of only watching the stop happen and finding the session cut off. `bytes` is the sum
> of the resident set sizes of the processes that make up the runtime, as the kernel
> reports them. On the 1.x line that is the runtime's process group — the runtime and
> the tools it started that stayed in its group. On the 2.x line that group is joined
> by the runtime's descendants down to, but not below, the terminal daemon, because
> each tool server there is in a group of its own (#770). On Linux it is `/proc`, the
> same measurement the limit compares against, so a reader sees
> growth toward exactly the number the stop is decided on. It is measured on Linux
> only; elsewhere the block is absent. `limit` (#541) is the effective per-session
> bound in bytes, beside the figure so a reader can see how close a session is to
> the stop; it is absent when no bound is in force. The bound is on by default at a
> quarter of physical memory, never below 1 GiB, and `0` or `off` turns it off.
> `FLEET_OPENCODE_MEMORY_BUDGET` (#554) applies the same measurement to the sum over
> every session: over it, the driver stops one session per sweep pass — the largest idle
> one, else the largest busy one, never one that cannot be started again from its record —
> as a stop of the same kind, so its next input starts it again. It is on by default at
> half of physical memory and is not reported per session.
>
> It is **measured, not live**: a driver reuses a figure a few seconds old rather than
> walk `/proc` on every request, so `asOf` says when the figure was taken, and a reader
> that sees it stop moving can tell a session that stopped growing from a reader that
> stopped reading. **Absent means there is no process of the session's own to
> measure** — a parked or dead session, or a shared-mode driver that serves every
> session from one process — **never zero** (§5.7). `reportsMemory` (§4.3) says whether
> the figure can ever arrive on a driver: true means it looks, so an absent one is "no
> process to measure"; false means it never will (a non-Linux host, or a driver that
> does not measure at all). It is **not** a material change: it moves with every
> allocation, so a feed that fired on it would storm. A poller reads it off the state.

> **`warnings` lists footer notices the driver read below the composer's closing
> rule (muster issue #230), the same region `controlChannel` and
> `permissionMode` are read from and for the same reason: independent of
> `status`, and otherwise invisible through every other field here.** #229 found
> that a footer notice — "⚠ Transcript writes are failing (disk full — ENOSPC) ·
> recent messages may …" — can satisfy the shape test the TUI's real turn-status
> line uses, and fixed the misread by bounding the spinner scan at the
> composer's closing rule. This field is the other half: a session whose
> transcript is not being recorded is worth a caller knowing about on its own
> terms, not only worth not being misread as `working`.
>
> **Absent means no notice-shaped line was found — a positive finding, not
> merely unobserved (§5.7).** Only one driver reads footers today and it
> always looks, so there is no separate `observes…` capability the way
> `controlChannel` and `permissionMode` each have one; a second driver reading
> footers by a different method should add one rather than silently reuse this
> absence.
>
> **`kind` absent on an individual `Warning` is a different, milder absence than
> `status` or `permissionMode`'s `unknown`.** The entry already existing in the
> list is the driver's claim "a notice-shaped line is here" (the same shape
> test #229 built); `kind` empty says only that this driver does not yet
> recognise the wording, and `text` still carries the runtime's own words
> rather than the line being dropped for lack of a name. The vocabulary is
> expected to grow as new notices are measured, the same way `waitingOn`'s set
> is not claimed to be exhaustive by having only three members.

> **`failed` may be established from the record as well as the footer (muster
> issue #270).** A runtime may draw the label of a healthy channel in a place a
> driver cannot read safely, and the label of a failed one is then invisible.
> The runtime's own disconnection notice is a durable, structured entry an agent
> cannot write, so a driver may read it, but not as `failed` at once: measured
> over a large set of records, a notice about a recoverable cause was followed
> by a fresh enable entry within two minutes every time, while a terminal one
> was not followed by one for hours. A driver reports `failed` only once the
> notice has stood unanswered for a settle window, and nothing before that. The
> record carries no entry for `connecting` or `reconnecting`, so those are
> reported only when the screen shows them.

> **`ControlChannel.reason` is sourced from the runtime's own durable record,
> never from a screen (muster issue #69).** `state` alone cannot say
> WHY a channel is `failed` — some failures are the runtime retrying on its
> own after a drop it will recover from, some are terminal and only a fresh
> session can follow — and that difference decided the response during the
> incident behind #48. Promoting it out of the transcript was deferred for
> exactly the reason the paragraph above states: the transcript is
> forgeable, and an agent's own tool output can contain the same words a
> supervisor is searching for.
>
> The record turned out to carry the same notice, structured rather than
> rendered — a `system`/`informational` entry the runtime itself appends —
> and reading THAT is sound in a way reading the transcript is not, on the
> same reasoning §5's `QuotaBlock`/`TurnEnd` upgrade already relies on: a
> `user`-role entry can hold captured command output containing the identical
> phrase, a region an agent's own actions populate, so a driver must check
> the entry's own `type`/`subtype` before ever comparing its content against
> the phrase — never a substring search across every entry in the record.
> That ordering is the entire safety property; a phrase match across entry
> types reintroduces exactly the forgeability the footer-only rule exists to
> end, one layer lower and harder to see.
>
> `reason` carries the runtime's own sentence whole, close code included when
> the runtime put one in it, and stops there: which close codes are
> transient versus terminal has never been measured, and this specification
> does not classify them (muster #65 declined that inference once
> already). A caller sees the runtime's own words and decides for itself.
> Absent whenever `state` is not `failed`, or is `failed` but no record, no
> readable record, or no matching entry can explain why (§5.7) — the same
> "we don't know" that an absent `controlChannel` itself already means, one
> field down.

> **`QuotaBlock.since` and `TurnEnd.retryable`/`reason` are, where a driver
> can manage it, sourced from the runtime's own durable record rather than
> from the screen (muster issue #56).** The tmux driver's screen path
> stays legitimate and stays **upgrade-only**: a limit notice or a failure
> banner on screen may promote a session INTO `quota_blocked` or attach a
> `TurnEnd`, but never takes one back OUT — the record wins in that
> direction, because the screen's evidence for "no longer true" is the
> absence of evidence for "still true", which §5.6's degrade-not-emulate
> rule and this section's own unrecognised-evidence rule both forbid as a
> route to a positive answer. The record's evidence is not tied to the
> session whose screen announced the notice: an account-level block is
> taken out of `quota_blocked` by a turn the account served after the
> refusal in ANY session's record on the machine (#489), because the
> account is what the block is about and a turn is positive proof of it.
> A session merely observed working does not take it out (#621): a spinner
> is a turn that only just started, and a retry a still-refusing account
> will fail looks the same — only where no record store exists does a turn
> this driver saw begin after the refusal and then finish clean stand in
> for the record. "The account" is a CREDENTIAL (muster #490):
> evidence from a session started with another credential proves nothing about
> this one and clears nothing. A notice on a screen that has not changed
> since the account was last shown serving is that old refusal, so it does
> not promote a new block; a screen that changed after it is a new one. When no such record can be resolved, `since`
> falls back to the time this driver first observed the notice — a real
> fact, just not the one the field name promises — and `evidence` says so
> explicitly rather than presenting one as the other. Such a `since` moves back
> to a recorded time only on the record of the session whose notice gave it
> (#715): another session's old notice, repainted, dates a different refusal.
> That session is saved with the block, so this holds across a restart. Where
> two sessions' notices gave the time, or a block was saved naming none, no
> record moves it back, and an answer dated after it is what ends it.

> **The reset time never clears a block. It only says when asking again is
> reasonable (muster #623).** A block still ends only on a recorded answer
> (#621). The runtime's refusal names when the limit lifts, and this service
> now reads that into `resetsAt`, from the record only — never from a screen,
> where the next widget can be glued onto the line. Two minutes after it the
> block reads `state: "reset_due"`, which changes no status and lifts nothing:
> it says a single send to one refused session would now be a fair question.
> A client testing "is a block in force on this session's credential, so that
> I should not send" reads `quota != null && !quota.lifted && quota.state !=
> "reset_due"`, and in `reset_due` sends to **one** session and waits for its
> record to show an answer before sending to more. A time worked out wrong
> therefore costs one refused message. The service can do exactly that itself
> (api-http.md, *Resuming after a usage limit*).

> **A credential being blocked and a session being refused are two facts, and
> `status: quota_blocked` is the second (muster #622).** #621 settled the
> account block; what it did not say is which of the sessions on that account
> the runtime actually refused. Measured on the machine that prompted this:
> 97 sessions read `quota_blocked` while 2 had a refusal in their record. So a
> block is a CREDENTIAL's fact — listed in `sources[].quotas`, announced once on
> `machine.quota`, and carried on every session on the credential as `quota` —
> while `status: quota_blocked` is now a SESSION's own cut-off, true only while
> that session's own record shows the newest entry is the refusal (or, where no
> record store can be read, while its own screen still shows the notice). Every
> other session on the blocked credential keeps the status its own screen shows
> and carries the block as an annotation, so `quota` is no longer
> implied by, and does not imply, `status: quota_blocked`. A client that read
> per-session `quota_blocked` as "the account is blocked" reads `quota`
> (`sources[].quotas`) instead — and must test `quota.lifted`, because a block is
> in force only while `quota` is present and not lifted. **Do not send while a
> block is in force; send to a `lifted` session, because that is how its cut-off
> resumes.** While a block is in force, a session's `quota.since` and
> `quota.resetHint` are the account block's (a cut-off session's own reset words
> stand in only where a usage-limit block has none); once lifted, both are the
> session's own. A cut-off ends on the same evidence the account
> block does (#621) applied to this session's own record, plus one thing a
> session has that the account does not: a **send** the caller submits to it,
> whose start is a deliberate attempt at the account — the entry stops counting
> at that moment, even though the send may yet fail. A session command
> (`/rename`, `/remote-control`, `/clear`) or runtime syntax (`!cmd`, any other
> slash command) is not that attempt and never ends an entry. When the account
> block ends before the session's own refusal is answered, the session reads
> `quota_blocked` still, with `quota.lifted` true — the account is serving
> again, this session's entry is not yet cleared.

> **`turns` is the liveness fact muster #111 asked for, and it answers
> a question no other field here can.** A caller that dispatched a worker
> session and later reads `status: idle`, no `screenDigest`/`composerDigest`,
> no pending prompt, cannot tell "the agent ran and decided nothing was
> warranted" from "the agent never took a turn at all" — both produce that
> exact reading. `turns: 0` alongside `idle` is the first case reachable only
> by the second: a delivery was made into this session and zero turns have
> completed since. This is also what resolves §2.11's `PromptDelivery`, whose
> `outcome` can otherwise rest permanently at `queued`/`unknown` on a
> substrate where receipt is not directly observable — a turn taken after
> delivery **is** observable receipt.
>
> The denominator is **the most recent delivery this driver made into this
> session's composer**, not the session's lifetime. It resets when a new
> delivery lands and does **not** move when `resumeIfStranded` (§3.3's
> `input`) finishes an earlier, already-counted delivery — that is the same
> delivery, not a new one. Absent means this driver holds no delivery mark
> for the session, or could not read far enough back into the runtime's own
> record to answer honestly; `0` is a positive finding and must never stand
> in for "could not tell" (§5.7).
>
> **Why this does not reopen muster #82 or #107's ruling on it.** §5.8,
> immediately below, states the provenance test this field is held to; the
> short version is that `turns` is counted from the same unprompted,
> runtime-written record §2.9's `ConversationRef` already treats as safe to
> name, and it carries strictly less information than `screenDigest`, a
> field already in this block. See
> `docs/adr/111-turns-is-a-liveness-fact-not-a-result-channel.md` for the
> full argument — this note is deliberately short because that ADR is where
> a future reopening must engage, not here.

Six fields above (`prompt` through `credentialGeneration`) were undocumented
in this block until muster issue #57, which found the drift: the Go
`SessionState` (`state.go`) carried ten fields — eleven once
`credentialGeneration` is counted — against the four this block used to
show. Each of the six is exercised elsewhere in this specification already —
`waitingOn` discriminates `waiting_input` at api-http.md §3.3's `respond`;
`quota` and `lastTurn` are both named, with worked JSON examples, at the same
section; all six are on the `session.state` materiality list at api-http.md
§4 — so the type block, not the design, was what was behind. `waitingOn`'s
own design story (why `waiting_input` needed a reason once a second cause of
blocking existed) is Appendix A's own account of reaching it; `lastTurn`'s is
F51.

Three rules govern this type, and they are the point of the whole
specification:

**`unknown` is a valid answer.** Some runtimes genuinely cannot report their
own state. A driver must return `unknown` rather than guessing, and callers
must handle it as an ordinary case rather than a fault.

**`confidence` separates knowing from guessing.** A driver that reads a
structured status from an API reports `observed`. A driver that infers state
from terminal output, process tables, or file mtimes reports `inferred`. Both
are legitimate. Collapsing the distinction is how a precise runtime gets
flattened to an imprecise one's accuracy — the interface would then destroy the
exact advantage it exists to expose.

**`evidence` is for humans.** It carries whatever the driver actually saw. It
is never parsed by callers, and its format is not stable.

Two further rules follow from the first, and they are normative rather than
advisory — a driver that violates either produces confident wrong answers:

**Reach `unknown` from unrecognised evidence, not only from absent evidence.**
When a driver sees a signal it does not recognise, the answer is `unknown`.
"No positive evidence of working" must never decay to `idle`: a wrong `idle`
for a session that is working is silent, and an `unknown` is not.

**Fail toward `unknown`, never toward the plausible answer.** §5.6 states this
for capabilities; it holds field by field.

> Why `inferred` is load-bearing rather than decorative on a real substrate,
> and how these two rules were earned: Appendix A, F6.

### 2.4 DeliveryReceipt

```
DeliveryReceipt {
  outcome : "submitted" | "queued" | "refused" | "unknown" | "stalled" | "ended"
          | "delivered" | "held" | "denied" | "expired" | "dropped"
          | "deferred"
  reason? : string
  holdId? : string           // deferred only: the hold the service keeps the text under (api-http.md §3.3)
  delivery? : DeliveryPath
  sessionIds? : string[]     // refused only: the address was a conversation id, and these are the live sessions holding it (api-http.md §2)
  limited? : boolean         // deferred only: the receiver's hourly bound kept it, not a busy session or a `turn: "next"` wait (muster #750)
  reply?  : ReplyReceipt     // only on a session's own send that expects an answer (muster #638)
  message? : MessageReceipt  // between two machines only (muster #739): what the owner of the session tells the machine a session's message came from, which takes it off before answering its caller
}

MessageReceipt {
  session? : string          // the session the address turned out to be
  name?    : string          // what it is called there
  outcomeFollows? : boolean  // this machine reports how the message ends if it holds it (api-http.md §3.3)
}

ReplyReceipt {               // either request and number, or reason
  request? : string          // the id of the request the sending machine recorded
  number?  : integer         // what the receiving session answers it by
  reason?  : string          // why the message carries no number; it is delivered all the same
  notice?  : boolean         // the receiving machine armed a watch: the sender is told, once per reason, if the session stops without replying (muster #718)
  noticeReason? : string     // why no turn fact can be read; the watch is armed either way, so notice may be set too. Empty when turn facts are readable (muster #718)
}

DeliveryPath {
  route   : "terminal" | "module"
  module? : string          // the delivery module that carried it; present exactly when route is "module"
}
```

Input delivery is **not** fire-and-forget, and not a boolean.

- `submitted` — the driver confirmed the agent received it
- `queued` — accepted by the driver, submission unconfirmed
- `refused` — the driver declined; `reason` explains why
- `unknown` — sent, outcome unverifiable
- `stalled` — the driver declined to send because the session reads `working`
  and has drawn nothing for the whole stall bound (`state.stalled`, §2.3;
  muster #391). **Nothing was written.** The runtime is not reading, so a
  `queued` would have promised what cannot happen; `reason` names the stall.
  Unlike `refused` it does not clear by waiting and no rewording of the send
  changes it: the caller recovers the session (interrupt it, or close it and
  resume its conversation) instead of sending again. A client that predates the
  value must treat an outcome it does not know as "not delivered", never as
  `queued`.
- `ended` — the session's own process exited while the delivery was being
  confirmed (muster #411), so there is nothing left to confirm it against.
  `reason` says the session ended and, when the driver knows it, the exit
  status; it does **not** say whether the text was read before the exit — a
  `/quit` that ends the session and a runtime that crashed under the paste both
  read `ended`, and the session's closed record (api-http.md, closed sessions)
  and transcript say which. Distinct from `unknown`, whose remedy is to read the
  session and perhaps send again: there is no session to read, so **a client
  must not retry on `ended`** — a retry, `resumeIfStranded` included, has
  nowhere to land — and the driver keeps no stranded or held record for it. The
  exit status is in `reason` only; the structured status is the closed-session
  record's. A client that predates the value treats it as "not delivered", as
  for `stalled`.

- `deferred` — the service **accepted** the text and is holding it (muster #588):
  the session cannot take it right now for a cause that clears by itself (unsent
  text in the composer, a send to the session's delivery lane still unresolved,
  a session not ready yet, or an earlier held send ahead of it), so the text
  waits in the session's queue and the service writes it when the session can
  take it. **Nothing has been written yet, and the caller must not send it
  again**: a repeat while the hold is open (the same principal, session and text,
  or the same `Idempotency-Key`; a reply is a repeat only of a reply to the same
  request) is answered with the same hold. `holdId` names
  it; `reason` is the cause. The hold ends as the receipt it would have got
  (`queued`, `submitted`, `delivered`, …) or as `ended`, `expired` or
  `cancelled`, each announced on the session's event stream (api-http.md §3.3,
  §4). It is not `held`: that is a receiving runtime keeping a message for a
  human-approval step (ADR 119); `deferred` is this service's own store-and-release
  step and it is a promise. A client that predates the value reads an outcome it
  does not know as accepted and must not resend.

`delivery` names the path that made the receipt (#184): `terminal` (the
session's composer — the text arrives as the user's own turn) or `module` (a
delivery module's lane). It is
**absent** when the receipt names no path — a refusal made before any path was
chosen, a driver with a single path, or a peer that predates the field — and a
consumer must read absent as "not stated", never as either value. A value this
build does not recognise is read as absent, not as an error: the outcome is the
part that matters.

`refused` is the important one. A driver is expected to protect a session from
input that would corrupt it — for example, injecting text into a prompt that
already holds unsent input the human typed. That protection belongs in the
contract, not in each caller's memory of a past incident.

The five values on the second line are muster #119's own: a driver that
delivers over a surface other than the terminal reports that surface's own
richer vocabulary rather than collapsing it onto the four above — `refused` is
reused there (same word, same shape), but `held`/`denied`/`expired`/`dropped`
have no honest match among the terminal-surface four and must never be
flattened into one. No send on this build produces any of the five (the route
that did was removed, muster #600); they stay in the vocabulary so a receipt
from an older peer, or a stored record, still reads:

- `delivered` — the receiving runtime confirmed the message reached the
  session as a genuine turn
- `held` — the receiving runtime is holding the message for a
  human-approval step before it reaches the session — that surface's own
  last human checkpoint in the path; never reported as a success
- `denied` — the receiving runtime rejected the message outright, a
  decision made by the remote side after the driver already attempted
  delivery (unlike `refused`, decided locally before anything was sent)
- `expired` — the receiving runtime accepted the message and it aged out
  unconsumed
- `dropped` — the receiving runtime discarded the message for a reason
  attributed to neither denial nor expiry

### 2.5 Ack

```
Ack {
  accepted : boolean
  note?    : string     // prose, never parsed (§2.3); absent on an ordinary answer
}
```

`interrupt` and `close` express intent only (§3; api-http.md §3.3's 202
Accepted). Confirmation of what actually happened arrives later as a state
change on the event stream (§4), never as this call's return value. An `Ack`
carrying a status of its own would be a driver promising synchronous
completion it may not be able to deliver, which §5.6 forbids.

`note` is the one thing besides `accepted` an `Ack` may say, and it is not a
status. A `close` of a session whose runtime could not be asked — it answered
with an error of its own, or not at all — still goes ahead where the driver holds
the session's record, because the session is the driver's own process and the
runtime's read is only a confirmation of what the driver already knows; `note`
then says, in prose, that the runtime's own confirmation was not available and
why. It is a statement about what the driver could not do, never a claim about
the session, and a caller never branches on it (muster #473).

> Origin: Appendix A, F2.

### 2.5a RenameAck

```
RenameAck {
  accepted : boolean
  id?      : string           // present when the session's id is fixed: the id, unchanged; absent = the id moved with the name
  title?   : TitleSync
}

TitleSync {
  status   : "synced" | "pending" | "failed" | "not_applicable"
  evidence : string           // prose, never parsed (§2.3)
  receipt? : DeliveryReceipt  // the title-sync delivery's own receipt, when the title was set by a delivery to the session
}
```

`rename` (§3) does not return the bare `Ack` above, for a reason that is not
symmetry-breaking for its own sake: `rename`'s name half is not intent-only.
By the time a driver's `rename` returns, the name change at the multiplexer has
already happened or it has not (the service's id does not move, §2.2) — unlike
`interrupt`/`close`, whose real completion is confirmed later, only, on the
event stream (§4). Squeezing a second, genuinely-synchronous fact into `Ack`
would violate §2.5's own doctrine; giving `rename` its own response type, with
a field that can honestly say "pending", does not.

`title` is that second fact (muster #222): on a substrate whose runtime
keeps its own idea of a title apart from the name — the transcript a
title-reconciling client would otherwise trust more than this API — this is
whether that title was brought to the new name too. Four states, and they
are not interchangeable:

- `synced` — the runtime's own record, never the screen, now carries the
  new name as its title.
- `pending` — a title-sync delivery was attempted and neither confirmed nor
  refused within the time this call had. A caller may retry by renaming to
  the SAME name again, which re-attempts only the title half.
- `failed` — the title half did not happen and will not without the caller
  acting again: a busy or stranded composer refused the delivery under the
  same rules `send` already applies (nothing a person typed is ever
  overwritten), the runtime recorded a DIFFERENT title than the one asked
  for, or the name itself was unusable and never sent. This is never the
  multiplexer rename itself failing — that is reported through `accepted`
  being false, or the call erroring outright, before a title sync is ever
  attempted.
- `not_applicable` — this session's runtime keeps no title of its own apart
  from its name, so there is nothing for this half to do. Produced only by
  the service, for a driver that does not implement the optional
  title-syncing capability — never by a driver claiming it for its own
  runtime, which always resolves to one of the three states above.

`title` absent (not merely one of the four states) means nothing is stated
about the runtime's own title at all — a peer built before this field
existed. A consumer reads absent as "not stated" (§5.7), never as a claim
that the title half does not apply.

`receipt` is the title-sync delivery's own `DeliveryReceipt` (§2.4), carried
verbatim rather than re-encoded into `status` — a caller reading "the same
rules as `/input` govern this" needs the same `outcome`/`reason` an ordinary
send already returns, not a paraphrase of them. Absent exactly when nothing
was ever sent: `not_applicable` always, and `failed` when the name itself
was refused before any delivery was attempted.

> Origin: muster issue #222.

### 2.6 Request

```
Request {
  caller : Caller
  expect : Expectation
  runtimeHint? : RuntimeId  // the runtime the caller named for a session-addressed call (muster #461)
  humanProof? : string      // a signed human proof the caller carried, to be judged by the machine that owns the target (muster #743)
  actingSession? : ParentSession  // the session a create or a close was made from, verified where the call entered (muster #612, #993)
  sender?        : Opener         // what the entering machine verified its caller to be; id is the principal's name
  closeReason?   : string         // a close's label, already validated, for the machine that owns the session (muster #993)
  bodyDigest?    : string         // identifies a create's body as the caller sent it, stored with its idempotency key (muster #758, §10)
  deliveryID?    : string         // the input-audit record of a create's initial prompt (muster #751)
  humanRelay?    : boolean        // a create's prompt is a person's own message, as the service found (muster #751, #951)
  humanRelayPerson? : boolean     // ... on the strength of a listed acting person, not of a grant
}

Caller {
  principal  : string       // who is asking — audit trail (§6)
  credential : string       // what the caller presented; forwarded to a peer only under one shared token (§6)
  person?    : Person       // the human the caller acts for — attribution only, never authorization (muster #349)
}

Person {
  id     : string           // opaque; meaningful only to its issuer
  issuer : string           // what minted the id
}

Expectation {
  startedAt? : Timestamp    // the session start time the CALLER observed (§5.4)
}
```

The caller-side context of an operation: everything about *who is asking and
what they believe*, as opposed to what they are asking about. It is a
parameter of every operation in §3.

**Why one type rather than separate parameters.** Two defects in this document
turned out to be the same defect. §13 needed operations to carry the caller's
authority; §5.4 needed them to carry the caller's observation. Neither was
expressible, for the same reason — the operations took domain arguments only.
Both were then moved out of band, where one produced a silent security defect
and the other produced a rule nobody could enforce.

So caller-side context is one parameter with room to grow. The next thing a
caller must tell an operation is a field here, not another break of every
signature in §3.

`credential` is what a remote driver presents to a peer **under one shared
token**. **A driver that finds it empty there refuses**, and never substitutes
its own. A driver that holds a credential of its own on the peer authenticates
with that instead, and sends `principal` beside it as an assertion: the peer
records it and does not authorize by it (§6, *How a proxied request presents
authority, revised*).

`expect` is optional, and its absence is meaningful. A caller that supplies
`startedAt` gets §5.4's real guarantee: *destroy the session I looked at.* A
caller that omits it gets whatever weaker check a driver can offer from its own
sightings — and must be **told which it got** when the operation refuses, so a
weak check is never mistaken for a strong one.

`runtimeHint` is the runtime the caller named on a session-addressed call
(`?runtime=`, api-http.md §3.3), absent when it named none. It is something the
caller *said* about how to resolve the target, not a fact about the target, so
it is a field here and not part of a session reference, which is an address. A
local resolution consumes it where the call is handled. It is carried because a
peer resolves its own runtimes (§13.1): a remote driver forwards it, verbatim,
on the peer-addressed call it makes, and a call without it goes out exactly as
it would have before the field existed. Operations that address no session
(`create`, which carries its runtime in its body, and listings) ignore it.

`humanProof` is a signed human proof the caller carried for this operation
(ADR 565, muster #743), the wire value of the `Fleet-Human-Proof` header. It is
caller-side context — it vouches for *the caller*, and names nothing about the
target — which is why it is a field here and not on `SessionSpec`, which models
the session being created. An operation that judges it (a `create` whose
initial prompt, or an input's text, is the user's own turn) consumes it where
the call is handled, against its own key list and its own audience; a remote
driver forwards it, verbatim, so that the machine that owns the target — not
the one that first received the call — performs that judgement (§13.1). Absent
means the call carries no proof, which is every call made before the field
existed; and a proof is never required, so its absence changes no operation's
outcome.

`actingSession` and `sender` are set only on a `create` or a `close` relayed to a peer. Both
are what the entering machine verified, never what the caller said, and the
owning machine judges them again (§2.12a).

`bodyDigest` is set only on a `create`, by the machine that received the body,
before its own policies rewrite anything. A driver stores it with the
idempotency key and refuses a repeat whose digest differs (§10). It is not
forwarded to a peer: the owning machine takes its own from the body it receives.

`deliveryID` is set only on a `create` that carries a prompt. It names the
record the service wrote for that call, and nothing else: it selects nothing and
grants nothing. A driver that learns what became of the prompt after it has
answered reports it under this id, and on a replay names the id of the call whose
prompt the session was handed, or none when it cannot say. A driver keeps it with
the key; a remote driver sends it to the peer, which only hands it back.

`humanRelay` and `humanRelayPerson` are set only on a `create`. On the machine
that serves it they are the service's own finding, from the rules a send is
judged by ([`api-http.md`](api-http.md) §3.3), a valid human proof included. A
driver delivers the initial prompt by it: a runtime that refuses a message
beginning with `/` from anyone else delivers it for such a turn and refuses it
otherwise (muster #951). On a create forwarded to a peer they are the entering
machine's finding, asserted as a send's are and judged again by the owning
machine, which records it and delivers by it. Nothing a caller writes in the
body sets either.

**What does not belong here:** deadlines, which the context already carries and
§4.4 already governs — a second field would be a second source of truth about
the same fact. And anything about the *target*, which stays an argument.

### 2.7 SessionPrompt

```
SessionPrompt {
  question?: string
  questionLines?   : string[]  // question split into the rows the screen drew it on, line breaks kept; fails to absent; not in nonce
  questionPartial? : boolean   // the start of the question is not known — earlier rows may be missing (above the capture, or a dialog with nothing marking where it began); fails to absent
  options  : string[]      // in order, 1-based when referenced
  selected?: number        // the highlighted option
  nonce    : string        // changes when the prompt changes
  kind?    : PromptKind    // what the driver thinks is being asked; advisory, fails to absent
  multiSelect? : boolean   // the leading options are checkboxes; answer with Response.choices
  freeText?    : boolean   // one option is the free-text row; answer in your own words with Response.text
  tabs?        : PromptTab[]  // a tabbed dialog's question tabs in bar order, Submit excluded; fails to absent
  tab?         : number    // 0-based index of the current tab; absent on the review screen
  autoDenyAt?  : timestamp // when the runtime denies this request by itself (an unattended-session countdown); fails to absent; not in nonce
  optionDetails? : PromptOptionDetail[]  // parallel to options; description under each option and the
                                         // highlighted option's preview; fails to absent; not in nonce
  contentSource? : "hook"  // the words were taken from the runtime's own report of what it was
                           // asking, not from the screen alone; absent means the screen; not in nonce
  contentAt?     : timestamp // when the runtime reported it; present with contentSource
}

PromptOptionDetail {
  label        : string    // the option's text
  description? : string    // the row(s) painted under the option, wrapped rows joined by a space
  preview?     : string    // the preview pane's text, highlighted option only
}

PromptTab {
  header : string          // the tab's label as painted, without its glyph
  state  : "answered" | "current" | "pending"
}

PromptKind =
  | "resume-chooser"      // how to resume a prior session
  | "folder-trust"        // "do you trust the files in this folder"
  | "external-imports"    // "allow external CLAUDE.md file imports" — a directory's instruction
                          // files import a file from outside it; the highlight defaults to the decline
  | "settings-trust"      // an administrator's managed-policy payload asking to be approved
  | "tool-permission"     // a tool asking to run something
  | "bypass-permissions"  // the permission-mode acceptance screen; never produced by option
                          // matching alone — see prompt.go's PromptBypassAcceptance
  | "feedback-review"     // the runtime's feedback-draft card ("1 to review · 2 to send · 0 to
                          // dismiss"); reported only while it hides the composer, never consentable
  | "sign-in-required"    // muster #614: the start-failure screen of a refused credential ("1. Retry now" /
                          // "2. Sign in again"); answered by choice 1 with the screen's nonce, never consentable
  | "account-changed"     // muster #629: the dialog a resumed conversation stops on when the signed-in account
                          // changed ("Exit Claude Code" / "Change login" / "Copy to <new> and continue" /
                          // "Continue, and don't ask again for <old> → <new>"); classified from option text, never consentable
```

**The screen decides that a dialog is open; a runtime may say what it says**
(muster #663, [ADR 663](../adr/663-prompt-facts-come-from-the-runtimes-hooks.md)).
Where a driver has the runtime's own report of the call being asked about, and
that report is what the dialog on screen shows, `question`, `questionLines`,
`options` and `optionDetails[].description` may be filled from it: whole where
the screen cut them off, and with the line breaks the agent wrote. It never
raises a prompt, and never changes `kind`, `selected`, `nonce`, or the number and
order of `options`, so a `Response` means the same with it and without it. A
report that the screen does not show MUST NOT be used, and one whose dialog has
been answered or dismissed MUST NOT be used again. Where the dialog on screen
fits more than one open report and they would not fill the prompt in the same
way, a driver MUST NOT use any of them.

`sign-in-required` is the screen a new session stops on, before its first turn,
when the credential it was started with is refused. It is not a question for a
person: while any session on a credential stands on it, that credential is listed
in the machine's quotas with `cause: "credential-refused"` and `machine.quota`
is sent. The block ends on exactly two conditions: a session that stood on the
screen is now working (its retry left the screen into a turn), or the generation
of the store that credential signs in from changed since the block began **and**
a session on the credential was served. For a credential that names an account
folder that store is the folder's own (muster #792): its sign-in file where the
runtime keeps one, else its state file or, when newer, the sign-in file an add
replaced (muster #794); there the time has to be later, not only different. Neither a session seen working nor a clean turn ends it
alone — unlike a usage limit, which a clean turn ends and a session merely seen
working no longer does (#621). A screen a session has not left does not raise
the block again once it has ended.

The question a session is blocked on, carried **on `SessionState`** so every
path that reports state reports the question too — a single read, a listing,
and an event. A subscriber learns that a session blocked and what it is asking
in one message rather than having to turn around and ask.

**`account-changed` is classified from its options and is never consentable**
(muster issue #629). After the runtime's signed-in account changes, resuming a
conversation stops on a dialog saying the session belongs to another account.
Its options are numbered, one is highlighted, and its fourth can wrap onto a
second row: the wrapped tail is joined onto that option, not reported as an
option description or as a fifth option. The kind is read from option text
ahead of the `don't ask again` rule that used to claim the dialog as a
`tool-permission`. Which option to pick is a person's decision — continuing
shares the conversation history, including files the agent read, with the new
account — so the kind is absent from `consentableKinds` and no create consents
to it.

**A machine may be set to continue by itself** (muster issue #735,
`accountChanged: "continue"`, default `ask`). The service then looks at its
terminal sessions every 15 seconds, with or without a client, and answers the
dialog only when all of these hold:

- Exactly one numbered option contains both "continue" and "don't ask again",
  it opens with "Continue, and don't ask again for", and it is not the
  highlighted one. A reworded dialog is left unanswered.
- That option names both accounts as addresses, the session's own account is
  known and signed in under the new address, and no other account the machine
  holds has the old or is unreadable. This is the replaced sign-in of one
  folder; a conversation is never carried between two accounts the machine
  holds, and no session changes the account it is bound to.

The answer is the same `respond` any caller gives, with the dialog's nonce, and
is given at most once per session run and nonce. The record of it survives a
restart. A dialog the service leaves is reported as `waiting_input` as before.

**Options are enumerated, not described.** Evidence prose naming the
highlighted option explains a state; it does not let a caller act on one. Two
boot prompts observed on one fleet:

```
❯ 1. Yes, I trust this folder        ❯ 1. No, exit
  2. No, continue without these        2. Yes, I accept
```

Same shape, same footer, and the safe answer is at a different index. A caller
accepting the highlighted default proceeds in one case and kills the session in
the other. Enumerating is what makes an answer a choice rather than a guess.

**Options are recognised by their numbering, not their wording**, so a prompt
from a future release is enumerated without a new matcher — otherwise every new
screen needs new code, which is how this class of stall stays permanently one
release behind.

**`nonce` exists because an option index is not an option.** A caller reads a
prompt, shows it to a human, and answers seconds or minutes later; in between,
the session may be showing a different question in the same place. Answering by
index would answer that one instead. Supplying the nonce turns a stale answer
into a refusal — §5.4's "a proxy for identity is not identity", in a third
operation.

**Parsing is bounded.** The screen is written by an agent that can print
anything, so an index parsed from it is untrusted input. See Appendix A, F35.

**`kind` names what is being asked, when the driver can recognise it, and is
advisory only.** Nothing in the service behaves differently because of it —
`options` and `selected` remain the answer a caller acts on; `kind` exists so
every caller does not independently re-derive the same classification by
matching option text, which is the fragility Appendix A records paying for
twice already. It fails to empty rather than to a guess (§5.7 again): an
unrecognised prompt carries no `kind`, and empty must never be read as safe to
auto-answer — the default option on a real prompt in this fleet is `No, exit`.
Deciding what to answer stays a caller's judgement; see `prompt.go`'s
`PromptKind` doc comment for the full reasoning and why `bypass-permissions`
is deliberately unreachable by option matching. (Was undocumented in this
block until muster issue #57; see api-http.md §3.3 for its wire history.)

**`multiSelect` says a question is answered with a set, not an index**
(muster issue #176). On a multi-select question the leading options are
checkboxes, their tick state painted into the option text itself, and a single
index flips one box rather than answering anything. So a driver that can
corroborate the shape sets `multiSelect`, and the caller answers with
`Response.choices` (§2.7a). Like `kind` it fails to absent: `false` means "not
recognised as multi-select", and a caller must never send `choices` to a prompt
that does not carry it. That rule also makes the field the capability signal —
a driver that predates `choices` never reports `multiSelect` either, so a caller
following it cannot send a set to a driver that would ignore the set and read
the rest of the body as "accept the highlighted option". Because the tick state
is part of the option text, it is part of what `nonce` digests: an answer to a
tick state that has since changed is refused like any other stale answer.

The shape is recognised whatever the dialog's height (muster issue #219). A
question that wraps over many rows, or options with long descriptions, make a
dialog taller than the fixed window a driver reads, and the tab bar that
corroborates the shape sits above it; the window is then widened to the dialog's
opening rule, and no further, so that a tall question reports `multiSelect` and
`freeText` exactly as a short one does. `question` is the question's own words: the
rule the runtime draws down the left edge of a question too long for one row is not
part of it.

**`freeText` says a question can be answered in the caller's own words**
(muster issue #206). The runtime appends a free-text row (`Type something`, or
`Type something else` on its second card design, muster issue #822)
to every question an agent asks; the row stays in `options` at its own index, so
no numbering moves, but it is not one of the agent's choices, and a caller
drawing the options as a list should draw it as an input. Like `multiSelect` it
fails to absent: `false` means "not recognised as answerable this way", and a
caller must never send `Response.text` to a prompt that does not carry it. That
rule also makes the field the capability signal — a driver that predates `text`
never reports `freeText` either, so a caller following it cannot send text to a
driver that would ignore it and read the rest of the body as "accept the
highlighted option". It is set only on a shape whose key sequence has been
measured, and it is absent again once the row holds text: the row is found by its
placeholder, and after an answer has been typed there is nothing left to find it
by. The nonce digests the options, so typing into the row changes it.

**`tabs` and `tab` say where a tabbed dialog stands** (muster issue #242). A
dialog of two or more questions draws a bar of one tab per question, and the
driver reports it as it is drawn: each tab's header with its state (`answered`,
`current` or `pending`) and the 0-based index of the current one. The bar's
own `Submit` tab is not a question and is not listed; another tab's question and
options are not drawn until it is current, so they are not reported. Like the
fields above they fail to absent — on a dialog with fewer than two questions, on
a bar whose current tab cannot be read, and on a driver that predates them — and
`tab` is absent while the highlight is on `Submit`, where no listed tab is current.
Nothing about answering changes.

**`feedback-review` is a notice, and it is reported only while it is in the way**
(muster issue #215). When an agent drafts product feedback the runtime
paints a bordered card directly above the composer offering three keys — `1` to
review the draft, `2` to send it, `0` to dismiss it. It is not a dialog: it owns
no focus, its keys act only while the composer is empty, and a message pasted
into the composer is delivered as ever. What it does is take rows. A session this
service creates is a 24-row pane (the multiplexer's detached default) and the card
is about seven of them, so the composer's closing rule and mode row fall off the
bottom, the composer can no longer be read, and nothing can be delivered or
confirmed until a person acts on the card. That is the one case in which the
driver reports it — `waiting_input`, a `prompt` of kind `feedback-review`, a nonce
— because only there is "waiting on a person" true from a caller's side. On a
pane tall enough to show the composer whole the session is idle and no prompt is
reported. Text on the composer's row under the card is neither: the state is
`unknown`, the evidence names the card, and `send`, `keys`, `discard` and
`respond` refuse by name, because a digit would be appended to that text.

The options are the runtime's own verbs, `["review", "send", "dismiss"]`, and no
option is highlighted, so there is no default to accept. The keys that answer
them are the card's, not the options' positions: `choice` 3 is delivered as the
key `0`. `respond` refuses `cancel` (Escape on an empty composer dismisses the card
and is sometimes followed by a question about turning drafts off), a missing
`choice`, `choices` and `text`, and — as for a choice on a Codex approval (§4.6) — a missing `nonce`,
because the options are identical on every draft and only the nonce ties an
answer to this one. The key goes once, alone, and the receipt reads what came of
it. Choosing `send` does not send: the runtime asks to confirm first, in a state
the driver names and does not offer to answer (below). The kind is deliberately not
one a create can consent to; whether to review, send or dismiss feedback is a
person's decision about what leaves their machine, and a client puts the prompt in
front of a person and does nothing else with it.

**The card's other states are recognised and are a person's to answer**
(muster issue #217; ADR 217). The card is one box whose *status text* changes
as it is answered, and each state was measured on a real 80-by-24 pane. Read from the
bottom of the box as a whole text (a status that wraps is one text), the four are the
key row above; the send confirmation, `Send without reviewing (full draft + env, no
transcript)? 2 to send · Esc to back`; `Sending…`; and the send error, `✘ Couldn't
send feedback (<reason>). The draft is still queued. Try again later.` with `1 to
review & retry · Esc to dismiss` as the tail of the same text. The confirmation and
the error are a row taller than the key row, so on a short pane even the composer's
`❯` row is off the bottom. Over a composer that cannot be read as a whole, all
three read `unknown` — never `idle` — with the evidence naming the state, and
`send`, `keys`, `discard` and `respond` refuse by name. Over a composer that reads
whole they are idle, like the key row. None is a prompt: the confirmation is the
runtime's own second guard on sending, `Sending…` settles by itself, and the error
asks whether to retry or dismiss; each is answered at the terminal. The key row
itself is a prompt only when its `❯` row is visible, empty and last; with that row
off the bottom the hidden composer's contents cannot be read, and it reads
`unknown` too.

`1` opens the runtime's `/feedback` panel, which replaces the composer (a heavy
rule, the title `Feedback drafts`, the queued drafts, or one draft's editor whose
highlighted `Send feedback` row sends it, conversation attached). It reads
`unknown`, naming the panel, and every delivery is refused: Enter opens a draft or
sends it, `d` discards one. **Escape alone is accepted through `keys`**, since it
decides nothing and is the way out. The question `Turn off Claude-drafted
feedback? 0 to turn off · Esc to keep` is a plain row that hides nothing, so the
session stays idle; it is recognised so that `send` can refuse a message that is
only `0`, which would answer it. A lone `1`, `2` or `0` is refused while the card in
any state, or the question, is on screen.

**`keys(Escape)` is not refused by the card, and `interrupt` is not guarded.**
Measured: with the composer empty Escape dismisses the card and only the card — the
draft stays queued, its file and the footer's count unchanged, and `/feedback` still
lists it — and is sometimes followed by the question about turning drafts off; with
text in the composer it does nothing to the card. It is reversible, the caller has
quoted the screen it read, and Escape is the way out of the confirmation, the error
and the question. Over a card the driver cannot read past, `keys` accepts Escape in the
key row, confirmation and error, refuses it while sending (not measured), and refuses
Enter and the arrows; the receipt of an accepted Escape says what it did. `respond`
receipts name the screen an answer led to. The sent line was not captured and is not
recognised.

**A directory-trust question can also be pre-answered, standing outside a
create request entirely.** (There are two such questions about a directory:
"do you trust this folder" and, when its instruction files import a file
from outside it, "allow external imports". Both are answered the same ways
below, and the one list of roots covers both.) `Consents`/`TrustCwd` scope a caller's answer to
the one session it is creating — the caller named that directory in the same
request, so agreeing to the runtime's question about it is still the
caller's decision, this layer only carries it out. Most sessions on a real
fleet are not created through this service at all, so no request exists for
that consent to travel on. The tmux driver's trust-seed maintainer
(`internal/trustseed`, muster issue #47) closes that gap by writing the
runtime's own record of the answer — per-directory keys in its own state
file — ahead of time, under a fixed, operator-configured set of roots. What is
covered under a root depends on what the directory is, and on when. A
repository or worktree is answered by the maintainer's periodic sweep, so the
question is not raised for any session there, whoever started it and whether or
not it went through this service; the sweep looks at most five directory levels
below a root (or below the nearest repository above it) and does not descend
into dependency and build directories. A directory in no repository, and a
repository nested deeper than that bound, are not reached by the sweep: each is
answered only from the moment this service has created a session in it, and
then only that directory, so a session started there any other way before then
still meets the question. A directory outside every root is never answered. A
root can never be the home directory or `/`, spelled any way or reached through
a symlink, because answering for home would vouch for everything under it; the
service refuses to start on such a root. The maintainer seeds the two
questions' keys independently and counts them apart (`trust_seed.granted`,
`trust_seed.imports_granted`), so a reader can tell which is being written. It
covers exactly the directories the runtime keys its answer under — a repository
or worktree root, and a directory in no repository — and never widens that;
the sweep reaches the first of these within its bound, and only a create
reaches the second.

This is still the SAME decision the consent table already commits to on
create, only standing rather than per-request: an operator, not this
service, says once which directories are trusted, and the maintainer only
carries that out — it never decides, at runtime, that some other directory
should count as trusted because of anything it observed. See prompt.go's
`PromptFolderTrust` doc comment for where exactly that line is drawn, and
`internal/trustseed`'s package doc for the add-only, race-tolerant mechanism
that lets it write into a file the runtime itself rewrites wholesale while
sessions hold it open. Each write is made under the runtime's own lock of that
file, and a create whose write is abandoned tries again before the session
starts; when it cannot keep the answer it says so in the log and the create goes
on (muster #981).

### 2.7a Response

```
Response {
  choice?  : number     // 1-based option; absent means the highlighted default
  choices? : number[]   // multi-select only: exactly the options to leave ticked
  text?    : string     // an answer in the caller's own words, typed into the free-text row
  cancel?  : boolean    // dismiss rather than answer
  nonce?   : string     // the SessionPrompt.nonce being answered
}
```

What `respond` (§3) delivers. Absent `choice` means "accept whatever is
highlighted", which is what a human pressing Enter gets and what a caller
usually means. `cancel` exists because a caller that likes none of the options
needs a way to say so other than picking one anyway.

**`nonce` is §2.7's corroboration, arriving at the call that answers it.** A
caller reads a prompt, shows it to a human, and answers seconds or minutes
later; by then the session may be showing a *different* question in the same
place, and an answer submitted by index alone would be applied to it
silently. Quoting the nonce back turns that into a refusal. Where the options are
the same on every prompt it is required (§2.7, §4.6). Elsewhere it is optional
only for a human answering something they are looking at right now; an
automated caller that omits it is choosing to answer whatever happens to be
on screen, and a driver that answers unchecked must say so in the receipt.
(Undocumented in this block until muster issue #57 — it was already on
the wire, api-http.md §3.3's `respond`, and on `response.go`'s `Response`
since before this block was last touched.)

**`choices` answers a multi-select question with a set** (muster issue
#176), and only a prompt carrying `multiSelect` (§2.7). It names the END state
— these boxes ticked, every other box clear — so the driver flips only the
boxes that differ from the screen, and sending the same set twice asks for the
same result twice; a sequence of toggles would not have that property, since a
resent toggle undoes itself. With a nonce, a resend after the first call
succeeded is refused outright: the question has moved on. After a partial
failure the tick state has changed, so a resend is refused too, and the caller
reads the state again and sends the same set with the new nonce.

`choices` then moves the dialog ONE step on — to the next question, or to the
dialog's review screen — and stops. It never confirms that review screen:
handing the answers over is its own prompt with its own nonce, answered with
`choice`, so the step that commits is never taken on the strength of an
earlier read. The exception is a card with no review screen to stop at (muster
issue #822): a lone question on the runtime's second card design, whose one step
on is its own `Submit` row. There `choices` hands the question in, and the
receipt says so. `choices` cannot be combined with `choice` or `cancel`, and
cannot be empty — an empty set, marshalled onward with `omitempty`, would
reach the next hop as an empty body, which means "accept the highlighted
option". Those are faults in the request, rejected before any driver sees it.

**`text` answers through the free-text row** (muster issue #206), and only
a prompt carrying `freeText` (§2.7). The driver puts the highlight on that row,
types the text, reads the row back, and only then confirms; the receipt is
`submitted` only once the answered question has left the screen, and it reports
the size of what was typed, never the text. On a single-select question — alone,
or one tab of a multi-question dialog — the text is the whole answer and
confirming it moves the dialog on as `choice` does. On a multi-select question it
is sent with `choices`: the boxes to leave ticked and the free-text row's own
content together name the end state, so `text` alone means no box is ticked, and
the dialog moves ONE step on and stops, never confirming its review screen.
`text` cannot be combined with `choice` or `cancel`.

It is the one field of `Response` a wire type carries as a pointer, on purpose.
Every field is `omitempty`, and a plain string would drop `"text": ""` when a
driver that relays to a peer marshals the body onward: the peer would receive a
body with no answer in it, and no answer means "accept the highlighted option" —
the trap an empty `choices` is refused for, closed the same way. Measured on the
one runtime a driver exists for: confirming the free-text field while it is EMPTY
declines the WHOLE dialog, every question in it, not one. So an empty or blank
`text` is a fault in the request, rejected before any driver sees it; a driver
also refuses text that is empty once control characters and surrounding
whitespace are removed, never confirms the field before reading the text back on
its row, and reports `unknown` — confirming nothing — when the text did not land
or landed altered. `text` is held to the same byte limit and the same control-byte
sanitising as `input`; the composer's own syntax refusals (a leading `!` or `/`)
do not apply, because the answer field was measured not to read them.

### 2.8 AttachHint

```
AttachHint {
  kind      : string      // "multiplexer"; unknown kinds are unsupported, not guessed
  target?   : string      // the substrate's own handle for this session
  command?  : string[]    // argv, run ON THIS SESSION'S MACHINE, to take over
  readOnly? : string[]    // the same attachment, without a keyboard
  shared?   : boolean     // attaching does not evict another viewer
}
```

Optional on `Session`. Absent means the driver has no answer, which is a real
answer (§5.7) and the correct one for a substrate with no interactive
attachment.

**Why this is in the model at all.** Every other thing a supervisor does to a
session — read it, drive it, answer it, end it — is expressible without knowing
what the substrate is. One was not: giving a *human* a terminal. A supervisor
that still shells out to a multiplexer for that has not been freed of the
substrate, it has been freed of it everywhere except where its users touch.
This is the difference between a driver boundary and a leak.

**Why a hint and not an operation.** There is deliberately no `attach` in §3.
Attaching gives a terminal to a person, and no person is on the far end of this
API — an HTTP request is. A service that "attached" could only attach something
of its own, which is either useless or an impersonation.

**Why local argv and no remote form.** The service knows the machine it runs
on; it does not know how a caller reaches that machine. Synthesising a remote
invocation would assert a network topology it cannot see — the same reason §7.2
requires a peer's address to be one the operator confirmed rather than the
peer's own idea of its name. The client composes remoteness, because the client
is the one that knows it.

Argv rather than a command string, because session ids are operator-chosen and
routinely contain emoji and spaces; a string invites interpolation into a shell
and the quoting bug that follows.

**`readOnly` is not a nicety.** A supervisor offering "watch" and "take over"
as the same button will corrupt somebody's session by leaning on a keyboard.
A client that cannot tell the two apart offers the dangerous one.

**This is the local answer to "how do I reach this session"; it is not the
only one.** A session can also be reachable on a surface the RUNTIME
operates — see §2.13 `RuntimeSurfaceRef` — which is a different question
(identity on a remote surface, not a local terminal invocation) with a
different answer shape. §2.3's `controlChannel` is a third, narrower
question again: not where the surface is, but whether it is healthy right
now.

### 2.9 ConversationRef

```
ConversationRef {
  known    : boolean     // a lookup happened and produced an answer
  id?      : string      // the RUNTIME's identifier for the conversation
  source?  : string      // "derived" | "captured"; required when known
  evidence : string      // prose for humans, present either way; never parse it
}
```

Optional on `Session`. Three states, and the difference between the first two
is the whole point:

| shape | means |
|---|---|
| field absent | **nobody looked** — no such record on this substrate, or the lookup is not configured |
| `known: false` + `evidence` | we looked and could not tell, and the evidence says why |
| `known: true` + `id` + `source` | we can name the record, and `source` says how that was learned |

**Why the model carries this at all.** Everything else a driver reports about a
session ultimately comes from the process describing itself — the screen it
chose to paint, read once for status and again for a receipt. When the runtime
is the thing that is wrong, all of those readings agree and all of them are
wrong: 51 of 52 sessions on one machine read healthy while the account beneath
every one of them was refusing work. A record the runtime writes for its own
purposes, unasked, is an **independent witness**, and it is the first source in
this model that is not an echo. Knowing *which* record belongs to a session is
worth having before anything ever opens one: two sessions claiming one record,
or a live session with none, are facts about identity no screen read produces.

**Why `source` is mandatory when known.** A caller that cannot tell a value
*read* from a value *matched* will corroborate against a guess and believe it
is evidence — which is this field's own motivating failure, one level up. §2.3
already separates a structured read from a screen guess, and §4.3 separates a
peer's declaration from an unconfirmed floor; this is the third instance of the
same problem and deliberately takes the same shape rather than inventing a
fourth. `derived` means the service matched the record to the session;
`captured` means a driver observed the identifier as the session was created.

**Why `evidence` is present on success too**, unlike the `known`-plus-`reason`
pairs elsewhere: a reason only exists for a "no", but two derivations are not
equally strong. "The only record carrying this session's name" and "the only
one left after two were ruled out" are different answers, and a caller deciding
whether to act on the identifier is entitled to know which it got.

**A driver must refuse rather than choose.** Where several records could be the
session's, `known` is false and the evidence says how many were not chosen
between. Picking the most recently written one is the failure this section
exists to prevent: a guess shaped like a reading, right often enough that
nobody checks it.

**A second witness, when the runtime keeps one.** Matching a record to a session by
name and date is right for a session that began its conversation and wrong for one
that continued a conversation begun before it (a resumed session), or that was never
given a name. Where the runtime also keeps a record of each running process naming
the conversation that process is in, a driver may identify the conversation from it —
provided the record is corroborated as belonging to the process running now (its start
time equals the live process's), names the session's own working directory, and carries
an identifier that can only be one file's name inside the record root. A record that
cannot be corroborated is not used, and the answer is the name-based one with the
reason it was not. Where the two sources name different conversations the driver
refuses, exactly as above: `known` is false and the evidence names both. `source` is
unchanged — the identifier was matched to the session by this service, not dictated —
and the evidence says which rule answered (muster #182).

**A third witness: the runtime's own hook report** (muster #1020). A session started
with the service's hooks may write, in its own directory, the conversation identifier the
runtime reported on `SessionStart` or `Stop` (and the identifiers it has left, with the
time of the latest report). A driver may use that report when the name-based match and the
per-process record both give no answer, or to set aside a name-derived answer the report
says the session has left. Every identifier in the report is accepted only if it is
UUID-shaped and names one file inside the session's own working-directory record folder;
the report's directory must come from the session's own start command or its own spool,
never from the caller. `source` stays `derived` — the identifier was still matched to the
session by this service — and the evidence names the hook report instead of the
per-process record. A report that says the session has left a conversation retires it for
the same process and for a replacement process: after a `/clear` the old conversation is no
longer reported as the present one, and a resume outcome for a conversation the session
has since left is `honoured: true` with evidence saying the session started another
conversation. A replacement process's report naming a retired conversation is believed
when its report time is not before the start of the process now in the pane, so a report
written after that start but before the replacement was noticed is believed; when that
start time cannot be measured, the report is believed only when it is newer than the
moment the replacement was noticed. After a move within the same process (a `/clear`), the
report is believed only when it is newer than the event that retired the conversation.
Where this service holds no memory of the retirement — for example after its own restart —
a leftover report is believed until the new process reports, the same limit as below. The
box holding the report is writable by the confined session, so the report can
name any UUID under its own working directory's records; that affects only the address
lookup listing it as holding another conversation from the same directory, which that
session can already read and write. The limit: with no report, the create-named identifier
may still be reported as `known: true` during the first 30 minutes, including after a
`/clear`; a session whose hooks do not run stays unknown after that window.

**An answer belongs to one run of a process, not to the life of a session** (muster
#202). The process in a session's pane can be replaced while the session — its name, its
pane, its creation time — stays as it was: a recovery tool that relaunches the runtime in
place starts a new process, and that process may be in a different conversation.
`conversation` describes the process running now. A driver that remembers an answer must
remember which process it was established against, and must not serve it for another: it
answers afresh whenever the process has provably changed (a different pid, or the same pid
with a different start time where one was measured), and an absent or unreadable pid is
never taken as a change. The name-based match is no evidence about the new process — it
names the record the session's *first* process titled, which is still there, still carries
the name and still looks like the only candidate — so once a process has been replaced, a
name-derived answer that names a conversation an earlier process held is set aside. What is
left is the new process's own record; until the runtime has written it, `known` is false
with evidence saying so, never the predecessor's identifier. A relaunch that continues the
same conversation reports it exactly when its own record says so. The limit: a replacement
the driver did not observe — the service restarted after the relaunch — cannot be retired,
and the session is answered as one that was never replaced would be.

**...nor to one conversation inside that process** (muster #203). The runtime can
start a new conversation in the *same* process — the pid and its start time do not move —
and the only thing that changes is the conversation the runtime's own record of the process
names. A driver that remembers an answer must therefore check the remembered conversation
against that record on every read it answers from memory, and answer afresh when the
process's own record names another one, treating the earlier identifier exactly as a
replaced process's is treated: retired, and no longer evidence for the session. The check
is a file read — it must not spawn a subprocess, so a listing stays a constant number of
spawns however many sessions it names — and it acts only on a record it can tie to the
process the answer was established against, by the start time the answer was corroborated
with. A record that cannot be read, that names a different working directory, or that
carries a different start time is absence of evidence and never a change. The limit: an
answer established with no start time (from the name alone, while the record was unusable)
was never tied to a process instant, and is left as it is.

**Per driver: the opencode runtime captures, it does not match** (muster #378). Its
sessions do not live in a pane that something else can replace; the runtime's own session
IS the session, and the identifier the create call returns is the identifier the runtime
files its record under. The driver therefore reports `known: true`, `id` the runtime's
session id, `source: captured` from the create response onward, on every read — the
create's answer and its idempotent replay, a listing, and the `session.created` event —
with nothing to match and no title to compare. It declares `reportsConversation: true`
(§4.3).

That value is kept across a service restart only as far as it can be **confirmed**. The
driver remembers every session it created and relaunches it at start (§12, muster #282); a
session the relaunched runtime reads back by that same id keeps `known: true` /
`captured`, the evidence saying it was confirmed after the restart. A session that cannot
be relaunched, or whose id the runtime does not answer for, reports `known: false` with
the reason in `evidence` — the remembered identifier is not served on its own, because
"this driver wrote it down once" is not "this runtime still holds that record", and a
guess shaped like a reading is the failure this section exists to prevent. Unlike the
terminal runtime, a relaunch here continues the same runtime session, so the identifier
does not change across it.

### 2.10 ResumeOutcome

```
ResumeOutcome {
  requested : string      // the conversation id `create` asked the runtime to resume
  honoured? : boolean     // nil until the session's own ConversationRef resolves
  evidence  : string      // prose for humans, present either way; never parse it
}
```

Optional on `Session`, and present only when the session's `create` set
`resume`. Three states, the same shape §2.9 already takes and for the same
reason:

| shape | means |
|---|---|
| field absent | no resume was requested at creation — never a claim that one was requested and honoured |
| `honoured` absent + `evidence` | a resume WAS requested, but this session's own `ConversationRef` has not resolved yet — too early to say either way |
| `honoured: true`/`false` + `evidence` | the conversation resolved, and this states whether it is the one that was asked for |

**Why this exists (muster #72).** A `create`'s `resume` is a single
request field with no receipt of its own — the runtime is free to ignore it
and start a fresh conversation instead, and measured under a concurrent
burst it does: silently, no refusal and no degraded status, the created
session reading as an ordinary healthy start on a conversation nobody asked
for. Every other write in this API carries the opposite discipline —
`DeliveryReceipt` reports `unknown` rather than claiming a delivery it
cannot confirm, `keys` refuses an uncorroborated screen, a capability read
distinguishes `observed` from `assumed`. `create`'s `resume` was the one
write that did not, and the recovery this model exists to make survivable
is exactly a concurrent burst by construction.

**Why it is not folded into `ConversationRef`.** "Which record identifies
this session" and "did the create that made this session get what it
asked for" are different questions — a session that never requested a
resume still answers the first one every time it is listed, and carries no
`ResumeOutcome` at all.

### 2.11 PromptDelivery

```
PromptDelivery {
  outcome?   : string        // "submitted" | "queued" | "refused" | "unknown"; nil until resolved
  evidence   : string        // prose for humans, present either way; never parse it
  waitingOn? : WaitingReason // muster #126: machine-readable class for `evidence`, while pending
}
```

Optional on `Session`, and present only when the session's `create` carried a
`prompt`. Three states, the same shape §2.9 and §2.10 already take:

| shape | means |
|---|---|
| field absent | this create carried no prompt — never a claim that one was carried and delivered |
| `outcome` absent + `evidence` | a prompt WAS accepted at creation and delivery has not resolved yet — `idle` is not evidence of loss while this holds, and a caller must not re-send |
| `outcome` + `evidence` | resolved, in the same closed set `send`'s `DeliveryReceipt` answers with |

**Why this exists (muster #86).** `create`'s `prompt` is delivered AFTER
the process starts and after the runtime has painted a composer to receive
it, so the 201 response is written before delivery can be known — unlike
`send`, which answers only once delivery has finished. Measured: a session
created with a prompt, polled ~12s later, read `status: idle, evidence:
"interface painted, composer empty, no turn yet"` — the correct
classification for "up and waiting with nothing sent", and indistinguishable
from "up and waiting, and an accepted prompt has not been delivered yet".
The caller concluded the prompt was lost and re-sent it four times. The
natural client loop — create, then poll until `idle` or `waiting_input` —
returns on exactly this window by construction.

**The pending `evidence` is LIVE, not a static placeholder (muster
#125).** While `outcome` is still absent, a driver trying as hard as possible
to deliver — holding the prompt and retrying rather than racing a fixed
timer and dropping it — must keep `evidence` current: it names WHY the
prompt has not landed yet ("still starting", "parked on a folder-trust
dialog awaiting a keypress"), updated as that reason changes, not only a
generic "accepted at creation" sentence that never moves. A caller polling
mid-wait sees a diagnosis, not a mystery. This does not add a fourth state —
`outcome` absent + `evidence` is still the one pending state — it says what
a driver owes the `evidence` string while it holds.

**`waitingOn` is that same diagnosis, machine-readable (muster #126).**
#125 fixed the case where nothing at all told a caller why a prompt was
pending; #126 is the finding that "why" as prose only helps a human. Seven
distinct causes measured on one fleet in one day all read identically through
this API as "the session did not start" — a dialog on screen, a composer
already occupied, a runtime not yet ready — and a control surface could not
branch on any of them without parsing English a driver is free to reword.
`waitingOn` carries `WaitingReason`'s same closed vocabulary — `prompt` for a
dialog (`prompt` itself, §2.7, still names the specific question, exactly as
it already does for an ordinary `waiting_input` session), `unsent-input` for
an occupied composer, or `starting` for no composer painted at all yet, or for
a delivery lane still waiting for the agent process to come up (muster #979; the
`evidence` says which) — set
from the SAME observation that produced `evidence` in the same write, so the
two can never disagree about one wait. Absent means unclassified (§5.7): a
driver that has not resolved the initial "which of these" question, or a
cause outside the three above, leaves it out rather than guessing. Always
absent once `outcome` resolves — it answers a question that only exists while
pending.

**Why this needed its own field rather than reusing `SessionState.waitingOn`.**
`waitingOn` on `SessionState` is documented as populated only when the
session is `waiting_input`; the measured harm above is a session correctly
reading `idle`. Writing that field here would mean either lying about the
present status or breaking its own stated contract — the same reasoning
already applied to `SessionState.LastTurn` in the Go doc comment: a fact that
no status member carries without lying about the present gets its own field.
`PromptDelivery.waitingOn` is that field: same vocabulary, deliberately not
the same slot on the session.

**A caller reading this after a create that carried a prompt should wait for
`outcome` to resolve, not treat `idle` as the signal** — see the client
guide's polling section, which used to advise the opposite.

### 2.12 PinOutcome

```
PinOutcome {
  agent?  : PinResult
  model?  : PinResult
  effort? : PinResult
}
PinResult {
  requested : string      // the value `create` asked to pin
  honoured? : boolean     // nil until this driver can compare requested against applied
  applied?  : string      // what the runtime is actually using, when it can be named
  source?   : string      // "observed" | "declared"; required when honoured is known
  evidence  : string      // prose for humans, present either way; never parse it
}
```

Optional on `Session`, one field per pin `create` asked for. Three states per
pin, the same shape §2.9-§2.11 already take:

| shape | means |
|---|---|
| the field absent | this pin was not requested at creation — never a claim that one was requested and honoured |
| `honoured` absent + `evidence` | requested, and this driver cannot say what the runtime applied — not yet, or not ever |
| `honoured: true`/`false` + `evidence` | resolved: `source` says how, `applied` names what the runtime is actually using when it can be named |

**Why this exists (muster #84).** `agent`, `model` and `effort` are
already documented as hints a driver must refuse rather than silently drop
(§2.1). Measured: a value beginning with `-` failed an argv-injection guard
before that rule existed, the flag was never appended, and the create
response echoed the REQUESTED value back on `Session.agent`/`.model` — the
one caller in a position to notice was told the pin had been applied. An echo
is not a weak answer; it is a fabricated one.

Two changes follow from this, not one: a value that would be misread as a
flag is now refused outright at creation (`invalid`, naming the field) rather
than silently dropped — closing the *detectable* case. But a value that
reaches the runtime intact can still be defaulted or ignored there with
nothing to refuse, which is what `pins` exists to make answerable: a driver
that passes a pin on a command line and has no channel back from the runtime
reports `honoured` unresolved rather than asserting success it never
confirmed.

**An effort pin resolves from the turn's own record of the variant it ran with,
on a runtime that takes the effort as the model's `variant`** (muster #657).
Measured on such a runtime: the create stores and echoes the variant it was
given, but does not apply it to a prompt — the effort is chosen per message, like
the agent (§2.1, #362) — so the driver carries it on every prompt as the
`variant`, and the assistant message then records the variant the turn ran with.
The pin resolves from that record, as the model pin does. One limit: the runtime
also records a variant it cannot run (measured: a bogus variant reached the
assistant message), so the record is evidence only when the effort was checked
against the model's own listed values (the `efforts` the models block reports,
api-http.md §3.1); where the create could not check it, the pin stays unresolved
with a reason of its own rather than take a name the runtime cannot vouch for.

**`Session.agent` is the APPLIED value**, reported only when the driver
observed it — the same real-answer rule `startedAt` already follows — never an
echo of what was requested. **`Session.model` and `.effort` are not** (muster
#611): they are what was asked through this service, and what a runtime was
seen to run is `modelObserved` (§2.12a). A driver never fills `model` or
`effort` from a create. What a create requested, and whether it was honoured,
is also in `pins.*`.

**Where the local driver reads `agent` from (muster #301).** Not from the
create request — that memory lasts thirty minutes and exists only for a session
this service created. The runtime is started with `--agent <name>` on its own
command line, and a process's command line does not change, so the driver reads
it from the process table: for every live session, whoever created it, however
old, across a service restart. It looks at the processes in the session's
terminal foreground group that are not an interactive shell, shallowest first;
two different values at the same depth are a disagreement and are reported as
absence rather than a pick. `agent` is absent — omitted, never empty — when the
runtime was started without one. When the process table cannot be read for a
listing, the field is absent for every session in it and that listing's source
is `degraded`: absent then means *unknown*, not *none*. Where a create's
request is still on file and the process shows a value, `pins.agent` resolves:
`applied` is what the process shows, `honoured` says whether it equals the
request, `source` is `observed`. A driver that cannot read it declares
`reportsAgent: false` (§4.3), and an `agent` list filter then matches nothing
there. The `codex` driver reads it from its own record of the session: the name of
the definition it gave the thread.

### 2.12a What a session was asked, and who asked

Five fields on `Session` and on the closed record are the service's own, kept on
disk for as long as the record is: through a restart, a rename and the end of
the session (muster #611, #612; ADR 611). A driver does not fill them, except
`modelObserved`.

```
Opener {
  kind     : "person" | "session" | "service" | "channel" | "unknown"
  id?      : string     // the person, the session, or the principal
  issuer?  : string     // a person only: what minted the id
  machine? : MachineId  // where that session is, or where the call entered; absent for a person
}

ParentSession {
  machine    : MachineId
  id         : string
  startedAt? : Timestamp  // that run's start, when known: an id can be reused
}
```

| field | says |
|---|---|
| `model`, `effort` | the last value **set through this service**: a confirmed switch (api-http.md §3.3; confirmed during the call or read later), else what the create asked; a level that a later model switch did not keep is no longer reported. Never filled from an observation: a caller could not then tell a request from a report |
| `modelObserved` | the model the runtime last named for a request of **this run**. Its spelling can differ from `model` (an alias against a full id). Never filled from a request |
| `openedBy` | who opened the session: `Opener` |
| `parent` | the session it was opened from: `ParentSession` |

**`openedBy` is decided by the create's own request, once.** The first that
applies wins: an honoured acting person (`person`); an honoured acting session
(`session`); the calling principal's configured kind (`service`, `channel`);
else `unknown`. `parent` is the honoured acting session, so a person acting from
a session gives both. Nothing in a create body sets either, and no later call
changes them. The claims are trusted under the `acting-person` rule
(api-http.md §5). A relayed create is judged by what the peer says it verified,
honoured only from a configured peer speaking for itself, and only as a service
or a channel: the peer's own principal never says what its caller is.

**A session's own credential reads only the kind of a person**, not the id or
the issuer, and the same of any kind it does not know. Text a session reads can
drive it, and it has no need of the name.

**A missing value is better than a wrong one.** A record belongs to one run of
an id, told apart by its start time (before a listing has brought one: a session
that started after the record was written is another), so a session never takes
over what an earlier one under the same name was asked or who opened it. A create
repeated
under its idempotency key whose first answer was not recorded stores none of the
four requested facts. A relaunched session keeps the opener and parent of the
one it replaces. A record written before these fields, and a row from a peer
built before them, lacks them; such a peer's `model` also has its older meaning,
the observed value.

### 2.13 RuntimeSurfaceRef

```
RuntimeSurfaceRef {
  known?   : boolean     // nil = requested, unresolved; false = settled none; true = the address below is real
  kind?    : string      // the mechanism, in the abstract; required when known — "control-channel" today
  target?  : string      // opaque identifier on that surface; required when known
  source?  : string      // "observed" | "derived"; required when known
  evidence : string      // prose for humans, present in every state; never parse it
}
```

Optional on `Session`. **Four** states — one more than §2.9-§2.12 — because
here "not yet" and "never" are opposite facts rather than the same
operational one:

| shape | means |
|---|---|
| the field absent | nobody looked: this driver does not report a runtime surface, or its runtime operates none — see `reportsRuntimeSurface` (§4.3) |
| `known` absent + `evidence` | a surface WAS requested at creation and has not resolved yet. The runtime registers asynchronously, after the process starts. Never read as "no" |
| `known: false` + `evidence` | settled: this session has no such surface — the create opted out, or the runtime declined. A caller polling for one may stop |
| `known: true` + `kind` + `target` + `source` | the address, and `source` says how it was learned |

**Why this exists, and why not folded into `attach` or `conversation`
(muster #85).** A session created with the default remote-control
setting really does register with the runtime's own hosted surface, moments
after the process starts — measured on a live fleet. Nothing in any response
said so, and nothing said how to reach it. `attach` (§2.8) answers a
different question: a human's terminal, already on this session's own
machine. `conversation` (§2.9) names the transcript record, a different
identifier with a different lifetime — conflating the two is a recorded
source of false negatives elsewhere in this model. What remained was an
identity question with nowhere to live, so this takes `conversation`'s own
three-state shape, extended to four for the reason above.

**No vendor or product name appears in this section, in `kind`'s values, or
in any evidence string produced for it** — deliberately. The field is
addressed at "a surface the runtime operates", vendor-neutral, so a driver
whose runtime hosts nothing can still speak the vocabulary honestly (`false`
+ `reportsRuntimeSurface: false`, or `known: false` naming the opt-out) and
a future driver over a different runtime is not left lying or leaving the
field permanently empty for a mechanism it does have, under a different name.

**`known: true` requires corroboration, not just a dictated identifier.** The
identifier a create supplies is a value THIS SERVICE chose; publishing it as
`target` before the runtime has confirmed the surface came up under it would
be muster #84's defect arriving in a second field — a request reported
as a fact. A driver must observe the runtime's own report of the surface
before setting `known: true`.

**Identity, latched, not liveness, polled.** Once corroborated, `known` stays
true for the life of the record even if the surface later goes quiet — that
is `state.controlChannel`'s question (§2.3), which already distinguishes
`failed`/`reconnecting`/`active`. Unresolving `runtimeSurface` on every
dropped connection would make an identity field flicker with a health signal.

### 2.14 IdentityAssertion

```
IdentityAssertion {
  asserted    : string      // the identity this machine last asserted for this session
  drifted?    : boolean     // nil = asserted, not yet corroborated against a live read;
                            // false = the runtime carries `asserted`; true = it carries `carried` instead
  carried?    : string      // what the runtime carries right now; present only when drifted is true
  assertedAt? : Timestamp   // when `asserted` was last SET; optional in every state
  evidence    : string      // prose for humans, present in every state; never parse it
}
```

Optional on `Session`. **Four** states, one more than §2.9-§2.12, for a
specific reason rather than symmetry with §2.13:

| shape | means |
|---|---|
| the field absent | this machine has asserted no identity for this session at all — an adopted, foreign or cold-store session it never named, or a driver with no state store. Never a claim the identity agrees |
| `drifted` absent + `evidence` | an identity WAS asserted, and no read has yet matched the durable record to a live run to corroborate it. Clears on the next read. Never read as "no drift" |
| `drifted: false` + `evidence` | settled, as of THIS read: the runtime carries exactly what this machine asserted |
| `drifted: true` + `carried` + `evidence` | this read found them disagreeing — muster #97's defect, machine-readable |

**Why this exists (muster #102, on the back of #96/#97).** #97 measured a
rename that returned `202 accepted`, read back correct for roughly half an
hour, then silently reverted — id, name and attach target all restored, with
nothing in any response saying so for that whole window. #97's own fix made
the disagreement detectable and self-repairing: a driver's `List` now compares
what it just enumerated against a durable record of what it last asserted, and
puts a name back when the two disagree. But the only place that fact surfaced
was a prose sentence appended to `state.evidence` — a field §2.3 tells every
caller never to parse. A fact that exists, is durable, and is reachable only
by pattern-matching prose is not on the wire; this field is.

**Why the third state is real, not invented for symmetry.** An asserted
identity is recorded the instant a create or a rename resolves it — before
any read has had a chance to corroborate it against a live run, matched by
`(pane, created)` so a later rename does not orphan the match. A record still
missing that pairing cannot yet be told apart from a drifted one, so this
state reports it as unresolved rather than guessing either way. It clears on
the very next read, the same "clears in seconds, never read as no" property
§2.13 already establishes for `runtimeSurface`.

**Not latched, unlike `runtimeSurface`.** §2.13's `known: true` stays true for
the life of the record once corroborated, because it names an address, not a
health check. `drifted: false` here is the opposite: a claim about THIS read
alone. The runtime's name for a session can change again the moment after a
read reports agreement, and it is the *next* read that says so — never a
cached verdict from an earlier one.

**The repair, if there is one, lands on the next read, not this one.** The
read that first discovers a drift reports `drifted: true`; the driver's own
repair of it is attempted afterward, once this response already exists. A
caller polling twice in the ordinary case sees `drifted: true` then
`drifted: false`. A single `drifted: true` is not a permanent condition, and a
`drifted: false` is not proof no drift ever happened.

**Why there is no `source` field.** `pins` and `runtimeSurface` each fork a
real question — observed against declared, observed against derived. Here
there is exactly one source in every state: `asserted` comes from this
machine's own durable record, `carried` from the live enumeration in the same
read. A field with one possible value would teach a caller nothing.

**Why "contested" is not a state here.** A driver that gives up repairing a
drift — the wanted name is live under another session, or a bounded number of
attempts is already spent — is reporting a fact about its own repair policy,
not about what this read observed; folding a decision about a future action
into a field describing the present is the same category of error `agent`/
`model` are documented to avoid (muster #84). It is also not a stable
fact: a name taken by another session becomes free the moment that session
closes. The operational need is met elsewhere, outside this wire contract. A
field added to a published contract later is additive; retracting one is not
— so the narrower shape is the one that ships.

### 2.15 DeliveryLane

Which delivery lane a session's input takes, when an optional external delivery
module is configured on the machine that owns the session (muster #185).
Optional on `Session` as `delivery`.

```
DeliveryLane {
  lane            : string    // the module's name while its lane is live, else "terminal"
  clientConnected : boolean   // a module holds a live channel to this session's agent process
  evidence        : string    // prose for humans: what the answer rests on — do not parse
  since           : Timestamp // when `lane` last changed value
}

DeliveryModuleStatus {
  name      : string          // the module's name; also the value a caller writes in `route` to force it
  status    : "starting" | "available" | "unavailable" | "disabled"
  reason?   : string          // why status is not "available"
  protocol? : number          // what the module reported in its handshake
  version?  : string
  platform? : string
  peerCheck?: boolean         // the module can verify who is on the other end of its channel
  lanes?    : { [state: string]: number }   // sessions by lane state
}
```

**Absent is not `terminal`.** The `delivery` field is absent when nothing is
configured or nothing has been probed for this session: a machine with no module
enabled, a session this machine did not launch itself, or a peer built before the
field existed. A consumer reads absent as "not stated". This is the rule
`DeliveryReceipt.delivery` and `Session.attach` already follow (§5.7).

**A module that cannot check its peer is not live.** A module that reports
`peerCheck: false` is treated as not live for every session, and sends fall back
to the built-in path. Nothing is delivered over a channel whose far end the
module cannot verify.

### 2.16 RecordPage

One read of a session's record (muster #441, `GET …/{id}/record`, api-http.md §3.2;
`docs/adr/441-a-sessions-full-record-is-read-under-its-own-grant.md`, and for what the
terminal runtime emits `docs/adr/442-the-record-carries-tool-calls-sub-tasks-summaries-and-images-by-reference.md`). It is the
wider sibling of the assistant-turns read (§5.8): a different route, a different
wire type, a different cursor and a different grant (`record`), and `turns` is
unchanged by it. Not a field of `Session` or `SessionState`: a record is read on
purpose, never carried on a listing.

```
RecordPage {
  messages : RecordMessage[]   // oldest first; [] (never null) when there is nothing new
  next     : string            // opaque cursor, returned even when `messages` is empty; a `turns` cursor is not one
  format   : number            // 1; changes only when a key is renamed or removed — new kinds do not change it
  hasOlder? : boolean          // muster #529: the record holds entries before this page. On a read without `since` and on a read with `before`; absent on a read with `since`, and on a page from a build that predates it. false is exact
  prev?    : string            // opaque cursor, present exactly when `hasOlder` is true: pass it as `before` to read the entries before this page; not a `next`, and neither is accepted by the other's parameter
}

RecordMessage {
  at         : Timestamp       // the runtime's own time on the entry
  kind       : "text" | "reasoning" | "tool" | "image" | "summary" | "system"   // a client skips a kind it does not know
  role       : "user" | "assistant"
  text?      : string          // for text, reasoning, summary, system; bounded at 64 KiB
  tool?      : RecordTool      // for tool: a call and its result, paired by the reader (below)
  parent?    : string          // the tool call an entry was made inside, when it belongs to a delegated sub-task
  model?     : string          // the model that wrote an assistant entry, when the record says
  media?     : string          // a reference for an image, read through the media route (§2.17); never inline; opaque
  error?     : string          // for system: the runtime's own refusal category (muster #624), with the refusal's text in `text`
  resetsAt?  : Timestamp       // on a `rate_limit` refusal (muster #623): when its words say the limit lifts; absent when they name no time this service can read
  truncated? : boolean         // a field was cut at 64 KiB (for a tool: its input or its result)
  sender?    : RecordSender    // who sent the message behind a user entry this service delivered (muster #738)
  labelLine? : string          // the label line this service put into `text`, as the line itself; comes and goes with `sender`
  opensRequest?   : RequestRef // the request this delivered entry opened: the one its receiver answers by number (muster #739, §2.18)
  answersRequest? : RequestRef // the request this delivered entry is the reply to
}

RecordSender {
  kind         : "session" | "channel" | "person" | "service" | "unknown"
  name?        : string        // the session's recorded name, the principal's name, or a proven person's display name
  machine?     : string        // where the call entered the fleet; absent when not established
  session?     : string        // for "session": the sending session's id at delivery
  person?      : string        // the id a human proof established, whatever `kind` is
  claimsRelay? : boolean       // the caller's own `from.relayOfHuman`: a statement, not a finding
}

RecordTool {
  id      : string             // the runtime's id for the call; a message's `parent` names one
  name    : string
  input?  : any                // as the runtime recorded it; over 64 KiB a JSON string of its leading part, with `truncated`
  result? : string             // absent while the call has not returned; at most 64 KiB
  status? : "running" | "completed" | "error"   // running: the record holds no result for the call yet; error: the runtime marked the result an error
  fileExisted? : boolean       // a completed write (muster #530): true, it replaced a file; false, it created one; absent, the runtime did not report it — absent is not false
}
```

**A delivered entry names its sender** (muster #738;
`docs/adr/738-a-delivered-entry-names-its-sender.md`). A `text` entry of role `user`
that this service delivered by a send or a reply carries `sender`.

- **It comes from what the service verified at the call, never from the text.** A
  label a caller typed, or a `from` naming someone else, changes nothing. A session
  acting with its own credential is `session`; a principal the operator configured
  as `service` or `channel` is that; a caller with a valid human proof, verified on
  the machine that owns the session, is `person`, except that a session or a channel
  keeps its kind and carries `person` beside it. Anything else is `unknown`. A
  relayed call is judged by what the peer signed about its caller; without that it
  is `unknown`.
- **No sender is better than a wrong one.** An entry is tied to a delivery only by
  evidence that no other write could have produced: the runtime's own identity for
  the entry, or a message id this service chose. Where two deliveries from different
  senders could both be the entry, where a text was submitted in a way that does not
  show who submitted it, or where a message no longer holds exactly what was
  delivered, it reads `unknown` or has no `sender`.
- **Absent `sender` never means "a person typed it".** It means: not delivered by
  this service, a session's opening prompt, a slash command, older than the input
  audit keeps, or not linkable.
- `sender` and `labelLine` are kept with the input audit and end with its retention.
  A later read of the same entry then has neither. A client removes `labelLine` where
  it first occurs in `text`; nothing else in `text` is the service's.
- `turns`, live events and sub-task entries carry neither field.
- This says who **this service** delivered for. A process that can write the
  runtime's own record can write any entry there, including one that reads like a
  delivered one.

**A `tool` message is updated by id** (muster #442). A call is sent where it was
recorded, with its own `at`. If the page also reads its result it goes out once,
complete. If not, it goes out `running`, and a later page that reads the result
carries the same message again, complete: the same `tool.id`, the call's own `at`,
positioned where the result was read. **A message of kind `tool` whose `tool.id` the
reader already holds replaces the held one.** A result is attached only to a call
with exactly its id, in the same file, recorded before it, and only the first result
for the call; a result that cannot be tied to its call is omitted, never attached to
another. So within a page `at` is not monotonic, and a client that does not apply the
rule shows the call twice and loses nothing. A message with `parent` was made inside
a delegated sub-task; a client that does not nest them shows them as they come.

**Backward paging** (muster #529; `docs/adr/529-the-record-is-read-backward-with-a-before-cursor.md`,
which supersedes the line of ADR 441 that ruled it out). `before=<prev>` returns the `limit`
entries before the place `prev` names, oldest first, under the same grant, audit and refusals as
a forward read; `before` and `since` are mutually exclusive, and a page read with `before` has
`next: ""` because a backward read does not move the forward cursor. `hasOlder: false` says the
page reaches the start of what the machine still holds; `true` says there may be more, and the
page it leads to can be empty. A tool call and its result are one message served once, at the
result's place, so no page behind it repeats the call `running`. A driver that cannot page
backward refuses `before`; it never answers the newest page, and a relaying driver that gets a
page without `hasOlder` for a `before` read (a peer built before this) reports `unsupported`.
`hasOlder` on a newest page is how a client learns that a machine pages backward at all: there is
no capability flag, and none is needed.

**A read that finds nothing new may skip the runtime** (muster #558). A driver MAY answer a `since`
read with `{messages: [], next}` without reading the record, when it holds evidence of its own that
the record has not moved since it last answered from the same cursor, and MUST read otherwise. The
cursor is the validator; there is no parameter for it. The checks that need no read (§5.4, a parked
or exited session) still run. A driver that has no such evidence, the terminal runtime today, reads
every time.

**Which kinds a driver emits is the allow-list of its own reader**, held where the
record is read and nowhere downstream. The terminal runtime emits `text` in both
directions (the assistant's prose by the same predicate as turns, and what a person
typed, with or without images), `reasoning` when it is written out, `tool` for any
tool's call with its result, `summary` for a compaction, and `image` by reference,
with `parent` on everything a delegated sub-task wrote (muster #442). The opencode
runtime emits the same kinds, one entry per part of a message and not per message, without
`parent` (its sub-tasks are sessions of their own): while a message is being written it
returns the settled parts, sends a running call once and again, complete, under the same
`tool.id`, and closes a call that a cut-off turn left without an outcome as `error`
(muster #443). The Codex runtime emits `text`, `reasoning`, `tool` and `summary`, from the journal of what its server
said (muster #931, §4.6). A kind a driver does not emit is absent from every page, not empty. The runtime's own record is the
source and its entry shape can change in a release, so a reader fails closed: an entry
it cannot classify with certainty is omitted, never guessed at. A driver declares
whether it reads a record at all through `DriverCapabilities.readsRecord` (§4.3); one
that does not answers `unsupported` (§5.6).

**What does not change from turns:** the cursor is opaque and bound to the
conversation it was issued against (`conflict` against another conversation or past
the end of a shrunken record); `limit` over 100 is refused, never clamped; `startedAt`
is corroborated before anything is read; a record that cannot be identified yet is
`not_found` with `retryable`, which is not a conversation with nothing admitted
(`200`, `messages: []`, §5.7); a relay carries the owning machine's page unchanged.

**Following a record live** (muster #444). The event feed says a record grew
(`session.record`, api-http.md §4): a reference and the cursor this route would answer as
`next`, never content. The driver mints that cursor by the same read this route makes, so
it resumes after the last entry by construction; a client reads from the cursor of its own
last read, and the event's cursor is opaque and not comparable with one it holds. Growth is
noticed in the driver's own stream (§5.5: edge-triggered, no timer of the service's own) and
coalesced there: at most one event per session per window, the window being the driver's.

A delivered entry also says which request it opened or answers (`opensRequest`,
`answersRequest`, muster #739), so a client can link it to the sender's list
(§2.18). Both come from the input audit and end with its retention.

### 2.17 RecordMedia

One image of a session's record (muster #442,
`GET …/{id}/record/media/{ref}`, api-http.md §3.2), read by the `media` reference an
`image` entry of a RecordPage carries. It is not part of a RecordPage and is not JSON:
the answer is the image's bytes, with a `Content-Type` that is one of `image/png`,
`image/jpeg`, `image/gif` or `image/webp`, at most 16 MiB.

```
RecordMedia {
  contentType : "image/png" | "image/jpeg" | "image/gif" | "image/webp"
  data        : bytes          // checked to be that type; at most 16 MiB
}
```

**A reference is a place, not a token.** It names where in the runtime's own record the
image sits, bound to the conversation it was read from; it holds no content and no
path, and the service keeps nothing about it. It is valid exactly as long as the record
holds the entry: it stops working when the session's conversation is replaced (a
`/clear`, a relaunch) or the record goes. There is no time limit of its own.

**Every way a reference can fail is one answer: `not_found`, not `retryable`.** It is
malformed, was never issued, was issued against another conversation, names something
that is not an image the reader admits, or no longer does. A caller is not told which,
because that would tell it which references exist. A reference handed to a different
session than the one that issued it is one of these: it names a conversation that
session does not hold. The read applies the same corroboration as a record read
(`startedAt` before anything is read; `not_found` retryable for a record that cannot be
identified yet) and reads the reference through the same allow-list that issued it. A
driver whose record carries images implements it; one that does not answers
`unsupported` (§5.6). There is no capability flag of its own: a runtime that reads a
record (`readsRecord`) and carries no images emits no `image` entry.

**What may be referenced** is an inline image of one of those four types, starting with
that type's signature, within the size cap. A relay passes the owning machine's answer
only after checking it is such an image.

---

### 2.18 SentPage

What one session sent with its own credential, or with the one a paced relaunch
moved from (muster #739, #978, `GET …/{id}/sent`, api-http.md §3.2;
`docs/adr/739-what-a-session-sent-is-read-under-the-record-grant.md`). It is kept
by the machine of the **sending** session and answered from there without asking a
peer about any message. It carries message text, so it is read under the `record`
grant and the record switch, never `read`.

```
SentPage {
  messages   : SentMessage[]   // the newest `limit`, oldest first; [] when it lists nothing
  truncated? : boolean         // older messages were left out by the limit
}

SentMessage {
  id          : string          // names the send on the sending machine
  at          : Timestamp
  target      : SentTarget
  text?       : string          // what the session wrote, at most 16 KiB
  truncated?  : boolean         // `text` is only the beginning
  textDropped?: boolean         // the text is not kept
  bytes       : integer         // the size of the whole text
  outcome     : "sending" | "delivered" | "held" | "refused" | "undelivered" | "unconfirmed"
  receipt?    : string          // the DeliveryReceipt outcome behind `outcome`, when there was one
  reason?     : string
  holdId?     : string          // the hold of a message that was held
  settledAt?  : Timestamp       // when `outcome` was last set
  noUpdate?   : string          // why a held message will not change here when it ends
  request?    : string          // the request this send opened; its machine is this one
  answersRequest? : RequestRef  // the request this send is the reply to
  reply?      : SentReply       // only on a send that expects an answer
}

SentTarget {
  machine : MachineId
  id?     : string              // absent only for a reply to a peer whose answer did not say which session got it
  name?   : string
}

SentReply {
  state       : "waiting" | "answered" | "stopped"
  stopReason? : string          // the word of the stop notice, for "stopped"
  answer?     : SentAnswer      // for "answered"
}

SentAnswer {
  machine? : MachineId          // the answering session's machine
  id?      : string             // the answer's own `id` in that session's SentPage there; absent when that machine did not say
  session? : string
  name?    : string
  at       : Timestamp          // when it reached the sending session, by this machine's clock
}

RequestRef {
  machine : MachineId           // the machine of the session that sent the request
  request : string              // its id there
}

SentReport {                    // one machine to another: how a held message ended
  state    : "released" | "expired" | "cancelled" | "refused" | "ended"
  outcome? : string             // the delivery outcome, for "released", "refused" and "ended"
  reason?  : string
  holdId?  : string
}
```

`outcome` is its own set, not DeliveryReceipt's: a receipt answers one call, and
this also says what became of a held message afterwards. `delivered` is text the
session has or has queued. `refused` means nothing was written and the call or the
release said no. `undelivered` is a held message that expired, was cancelled or
whose session ended. `unconfirmed` means nothing says whether the text was
written: a peer that did not answer is this, never `refused` and never `held`. A
client treats an outcome it does not know as unconfirmed.

## 3. Operations

```
create(req, spec)              -> Session
send(req, ref, text, opts?)    -> DeliveryReceipt
respond(req, ref, response)    -> DeliveryReceipt
state(req, ref)                -> SessionState
interrupt(req, ref)            -> Ack
close(req, ref)                -> Ack
rename(req, ref, to)           -> RenameAck
discard(req, ref, digest, force?) -> Ack
keys(req, ref, key, expect)    -> DeliveryReceipt
revive(req, ref, env, contextRef?) -> Session   (optional; DriverCapabilities.revives)
list(req, filter?)             -> Collection<Session>
subscribe(req, filter?)        -> EventStream
```

**Labels are not an operation, and not a driver's concern** (muster #153). No substrate has a
place to keep them and no driver observes them, so the service stores them itself, keyed by the
session's `(runtime, id)` and corroborated by its `startedAt` (§5.4): a new session that takes an
address the old one held never inherits the old one's labels. They follow a rename, and they are forgotten when the
session is closed through the service or no longer appears in a complete, unfiltered listing — never
on a filtered or failed one (§5.7). A `Session` read from a service that stores labels always
carries `labels`, `{}` when there are none; one read from a service that predates them carries no
such key, and that absence is how a relaying service tells the two apart.

**`revive` is the caller giving a session's environment back** (muster #427; api-http.md §3.3,
`POST …/revive`). A session created with caller-supplied `env` is never relaunched by a restart:
the values were never kept, and one relaunched with less would be a different session wearing the
same id (§7.5, §12). It is listed `unknown`, "needs re-creation", with its conversation intact in
the runtime's own store. `revive` takes the same `env` (and optionally the `contextRef`) a create
takes, relaunches the session's own server in its own directory with it, confirms the runtime finds
the session **by id**, and returns the session: the same id, the same `startedAt`, `idle` (with
`lastTurn.outcome: "interrupted"` if a turn was cut short), `conversation.known: true`. It is the one
transition out of `unknown` that a caller causes rather than a reconciliation, and it is only
the caller's to cause, because only the caller holds the values.

- **Nothing is persisted.** The values reach one process's environment and nowhere else: not the
  record, a log, an event, an audit line or an error message. The next restart lists the session
  `unknown` again, and it can be revived again.
- **What is revivable is a closed question.** A session listed `unknown` for the needs-re-creation
  reason of a create that carried `env` — or because the driver stopped its runtime for answering every
  read of the session's store with a 5xx and could not start it again without that `env` (muster #513;
  ADR 513) — and no other: not a running session, and not one that is `unknown` because its relaunch
  failed, its record cannot be read or its context file is gone — supplying the environment changes
  none of those. A driver refuses the rest as a conflict
  (`not-revivable`, api-http.md §2) and starts nothing.
- **The environment must be the one the session had.** It must name exactly the variables the create
  named: fewer is a session relaunched with less, more is a different one. The values cannot be
  checked and are the caller's word, as at create.
- **It does not interleave with a close.** Both take the session's lifecycle lock, so a revive and a
  close of one session are ordered, and a second revive finds the first's session running — unless
  the first is still moving the session's history (below), where the second joins it. A close **ends**
  a move in progress rather than waiting for it (muster #770).
- **A move of the session's history can outlast the call** (muster #770). The first start of a session
  recorded on the 1.x line on a 2.x runtime moves its history into the 2.x store, bounded by the size
  of the history. A revive that starts or joins such a move reads the session `unknown`, "its history
  is being moved to the runtime's 2.x store"; if the caller's time runs out first the revive answers
  retryable (`unreachable`, api-http.md §2), nothing done, and the move goes on, so a repeat joins it —
  but the first call's values are the ones the move uses, even when a repeat carries different ones.
- **A driver without the means refuses** (§5.6) — `unsupported`, `capabilities.revives` not
  declared — rather than approximate one: a driver that keeps no record of its sessions has none to
  relaunch.

**`keys` delivers one raw key event** — `Up`/`Down`/`Left`/`Right`/`Enter`/
`Escape`, and `BTab` (Shift+Tab, which cycles the runtime's permission mode and
is not a dialog key; ADR 188 — its effect is readable in
`SessionState.permissionMode`, ADR 194) (api-http.md §3.3, `POST …/keys`) — to the
full-screen dialogs `respond` cannot answer, corroborated by `SessionState.screenDigest` (§2.3)
the same way `discard` corroborates against `composerDigest`. A driver
declares whether it can do this at all through
`DriverCapabilities.deliversRawKeys` (§4.3); one that lacks a screen to
capture answers `unsupported` (§5.6) rather than approximate one, the same
shape `AttachHint` already uses for a substrate with no interactive
attachment (§2.8) — except here the model has a place for the absence to be
absent *from*, which is what muster issue #59 decided was missing. It
joins this table as that ruling: wire-only and undecided on purpose, until
#59 decided it.

> **This does not resolve §5.1, and the table above should not be read as if
> it did.** §5.1 asks every operation to express a question, never a
> mechanism — `state()`, not `readScreen()`; `send()`, not `typeKeys()`.
> `keys` delivers literal `Up`/`Down`/`Enter`: it IS the mechanism, and no
> amount of capability-gating changes what it hands a caller. What the gate
> buys is not compliance with §5.1 but honesty about the violation. An escape
> hatch every driver is silently assumed to support is a fork in the model
> nobody decided; one that must be declared, and that a driver may honestly
> refuse, is a documented asymmetry instead — declared and bounded, not
> resolved, in the same sense §14's open defects are named rather than hidden.
> `keys` exists because `respond` — the question-shaped answer to a prompt —
> cannot reach a full-screen dialog the classifier never recognised as a
> prompt at all; the long-term aim stays what it always was, for `respond` to
> grow until it covers those dialogs too (muster issue #49, the same
> surface). Ruling #59 is a decision to stop pretending the hatch is not part
> of the model while it exists — it is not a decision to stop trying to make
> it unnecessary.

`respond` answers a prompt a session is blocked on, and is a separate
operation rather than a flag on `send` for a reason that is not stylistic:
`send` must guarantee it never produces a keystroke, so that a message
containing something like `C-c` cannot interrupt the session receiving it. That
guarantee is what makes a prompt unanswerable by `send`. A driver must refuse
`respond` when nothing is being asked — a keypress delivered to a session that
is not at a prompt is consumed by whatever it was doing.

`Response` names a **choice**, not a key (§2.7). §5.1 says the interface
expresses questions rather than mechanisms, and "press Enter" would bind every
future driver to this substrate's idea of confirmation.

**`send`'s no-keystroke guarantee covers the substrate a driver uses to
deliver text; it says nothing about what the runtime on the far end does with
the bytes once they arrive intact.** Some runtimes read certain caller text as
their own local syntax rather than as a message — a command to run directly,
for instance — and a driver whose runtime does this must refuse that text
outright: never escaped, never mangled, never delivered and hoped about. A
driver declares the patterns its own runtime treats this way; a pattern
enforced by the service rather than by the driver that knows the runtime is
not a pattern, it is a convention that holds until a second driver forgets it
— §2.1 makes the identical argument for naming. This refusal describes the
TEXT, not a session's state, so it precedes every session-state check a
driver makes, whether or not the addressed session exists, and
`resumeIfStranded` cannot complete it: refused text never reaches a composer
to strand. See muster issue #53, and the driver that adds a second
runtime brings its own patterns rather than inheriting this one's.

Every operation carries a `Request` (§2.6), reads included. A driver cannot
compile without deciding what to do with it, which is the point: the rule it
serves — §13's "a relaying service authenticates to the peer as itself, the
peer authorizes that, and the original caller travels as an assertion for the
audit trail" — is unenforceable if the operations have nowhere to carry a
principal.

`send` may carry **resumeIfStranded**, which completes a delivery this service
already made and could not confirm. §2.4's refusal is what makes it necessary:
after an unconfirmed delivery the text is in the composer, a second send is
refused by the very rule protecting it, and nothing else submits.

A driver may honour it by establishing, from its own record of what it
delivered, that the text is its own: the composer digest it took when the
delivery stranded, the recorded text read back against the composer's rows,
or — for a long message the runtime collapsed to a summary (F49) — the
summary marker it saw that paste land as. Text the driver did not place is
never submitted: composer contents are not evidence that anybody meant to
send them.

**The draft rule (#180)** governs every clear and every submit of composer
text, for `resumeIfStranded` and its sibling **replaceIfStranded** (muster
#112) alike: a driver never clears or submits text in a composer unless (a)
its own record proves the text is its own stranded delivery — a live record,
or one kept after the live record lapsed or was replaced, used only as this
proof — or (b) the caller supplies the composer's current digest (`send`'s
expect, the same `ComposerDigest` `discard` quotes back below), proving it saw
what it asks to have cleared. Otherwise the driver refuses and keeps the text:
it may be a person's draft, and a flag on the request is a wish, not proof.
When either proof holds and no live record backs the composer, both flags
converge on one door (muster #135): clear the composer, then deliver THIS
call's text. The foreign text itself is never submitted, and a caller that sets
neither flag still gets the original, unqualified refusal.

**A `queued` receipt is not proof a turn started (#240).** A submit confirmed
by the runtime queueing the text, or by the composer reading empty, shows the
text left the composer; a runtime that queued it can hand it back, unsent. For
such a confirmation the driver keeps a provisional record of the delivery — the
same kind the draft rule keeps for a lapsed strand, and proof only while the
runtime's own transcript does not show a turn started on the text. If the text
returns, the session reports `waiting_input` with `waitingOn: unsent-input` and
`strandedDelivery: true`, and the service finishes it itself, as soon as the
session is idle, with no retry (#589); the sender's own `resumeIfStranded` (same
text, same `from`) finishes it too. See `docs/adr/240-a-queued-delivery-is-not-gone.md`.

This record belongs to the terminal path. A delivery module answers `unknown`
for a bare enqueue and `queued` only for a turn the runtime accepted, so no
provisional record is kept on that lane; and on a live lane a resume is refused
(#257), the recovery being `discard` with `expect`, then a fresh send.

`discard` removes unsent composer text **without submitting it** — the verb
between "run it" and "destroy the session holding it", which was missing. `send`
refuses to append to a busy composer (§2.4), which is right and left a caller
with nowhere to go: text it did not write, must not submit, and could only
escape by killing the session.

It destroys typing, so it corroborates like a destroy. The caller quotes back
`ComposerDigest` from a read; a mismatch means the composer changed since — most
likely somebody typing this second — and is refused. **Discarding blind is
refused outright rather than treated as permission**: "I do not know what is
there, remove it" is precisely the request this must not honour.

Clearing an already-empty composer succeeds. A caller that timed out and retried
must not be told it failed for having worked, and nothing is destroyed by
clearing nothing.

Colab-fleet #136: a residue a driver has already proven, by evidence, that its
ordinary clear pass cannot move used to dead-end at one documented remedy —
destroy the session holding it. Disproportionate: a session carries a
conversation, a bridge, in-flight work, and for a caller that binds them, a
claim and a worktree, none of which respawning recovers. `force` is the door
past that dead end — set only once a prior call has already been refused as
proven-futile against this exact residue, it authorises a driver to reach for
a stronger clear mechanism than its ordinary pass. It is not a second, looser
corroboration path: `ComposerDigest` is required exactly as it always was,
because a forced clear is *more* destructive than the ordinary one, not less
— the caller must still prove it saw what it is asking to force-clear. A
driver may ignore `force` (treat it as unset) before a prior call has proven
this residue futile; forcing is a remedy for proven futility, not a shortcut
around attempting the ordinary pass first.

**(#870 / #871 / #872 / #873).** `rename` changes a session's
**name**, not its id, where the id is fixed: on a runtime whose session ids already
are (#872), and on the terminal runtime for a session made with the fixed-id setting
on (#873). On a substrate where the
name is what an operator sees and every command targets, the name is the
substrate handle — but the id the service minted at create is a separate,
opaque string (§2.2), and it does not move. A caller that holds the id keeps
holding it across any number of renames; a caller that holds the name updates
it from the event below. **With the setting off, the terminal runtime's resolved name
*is* the id**, so a rename moves it there.

That is the whole of the change: the id is no longer **mutable**, and a
service-made id is never given to another session (§2.2) — §5.4 still forbids
acting on an id alone, so `startedAt` remains the corroborating identity. What
used to be a rename's address change is now a rename of a handle beside a fixed
address.

Four consequences are normative:

- **`rename` is corroborated exactly as `close` is.** Its failure is quieter
  than a wrong close and no less bad: it succeeds silently on a session the
  caller never meant, and leaves that session wearing a name belonging to
  somebody else's work.
- **Built for a runtime's own fixed id (#872) and for a minted one (#873).**
  **The service emits `session.renamed`
  carrying the unchanging id and both names** (`id`, `name`, `previousName`;
  api-http.md §4). It must not reuse
  `from`/`to`: those named the id that changed, and a subscriber built before
  this contract re-keys on them, so a name in `to` would make it read the frame
  as a new session. With the id carried and unchanged, a subscriber filtering
  by id needs no re-key at all, and one filtering by name updates from
  `previousName` to `name`. The fixed form is served since **#872** for a session
  whose id is already fixed (the subprocess and protocol runtimes) and arrives with
  **#873** for the terminal runtime while the setting is on; **every other session keeps
  `from`/`to`**. **#871 does not change the event.**
- **An old name is an address, not an identity.**
  The service resolves a
  session-addressed call by id first, then the current name, then an old name,
  and runs every check on the session it found — an old name opens nothing its
  caller could not address by the present id. Five verbs — `close`, `discard`,
  `keys`, `rename` and `interrupt` — addressed through an old name are refused `conflict`,
  `reason: "stale-name"` (the message naming the session's id), and an old name
  that fits several live sessions is refused `conflict`, `reason:
  "ambiguous-name"` with the candidates: the action rests on the session the
  address resolved to, corroborated by §5.4, never on the text of the name. An
  old name lives for the open session only; after the close it resolves to
  nothing (api-http.md §3). `interrupt` is in this set because it destroys work
  in progress; the other verbs act through an old name — a `respond`, setting or
  deleting `label`s, a switch of `model` or `effort`, and toggling
  `remote-control` — each carrying its own guard on what it acts on (a request
  nonce, the session a label is bound to, a toggle that can be turned back off).
- **A driver whose runtime keeps its own title follows the name with it**
  (muster #222; RenameAck.Title above). The two names a session carries on a
  substrate that keeps its own title — its multiplexer name and the runtime's
  own idea of its title — are one string by construction
  (`internal/drivers/tmux/naming.go`'s own invariant). A rename that moves
  only the multiplexer's half of that leaves the two drifted apart,
  and a client that trusts the runtime's own record over the multiplexer's —
  a title-reconciling client is exactly this — "corrects" the disagreement
  by reverting the rename it never saw confirmed. `rename` bringing the
  title along too is what keeps that invariant true across a rename and not
  merely at birth.

**`rename` is served on every runtime** (muster #872). Where the substrate has a
handle to move, the driver moves it; where its sessions have an id of their own — an
agent runtime that speaks a protocol, or one whose substrate offers no renaming — the
service changes the name it holds, the id stays, and the driver's own `Rename` returns
`unsupported` (§5.6), which is "nothing to move", not a failure of the `rename` verb.
The runtime's own title is set where it has one. A driver that serves no sessions at
all declares `renames: false` (§4.4).

The name the service holds is listed in every read, event and closed record of the
session, survives a restart of the service, and belongs to that run alone: a later
session under the same id takes nothing of it. A name it is asked to hold is refused,
never cleaned: `invalid` when it is not UTF-8, holds a control character or is longer
than 512 bytes; `conflict` when it is the current name or the id of another live
session on the machine. An earlier name (above) and the name of a session that has
ended are free. The same refusal answers a rename that moves an id onto a name the
service holds. Renaming to the name the session already has changes nothing and
announces nothing; it re-attempts the title.

`subscribe` is not optional garnish. Federated callers must be able to learn
about state changes without polling — see §5.5.

> The table above once read `list(filter?) -> SessionRef[]`. Why a bare array
> cannot satisfy §9's envelope rule or §13.2's adopt-don't-resynthesize rule:
> Appendix A, F3.

---

## 4. Drivers

A driver implements the operations above for one runtime on one machine.

A **runtime** is one driver on one machine, and its `RuntimeId` names that driver
(§2.1). The **engine** is the agent program that runtime runs (ADR engine-sleep):
a runtime therefore says which engine it runs, and two runtimes may name the same
engine — the terminal and the pipe Claude Code runtimes both run `claude-code`
(ADR claude-code-pipe). A client groups runtimes by engine rather than by
comparing runtime names, and `GET /v1/runtimes` reports it as `engine` on every
row (api-http.md §3.1, muster #1025). A runtime whose driver cannot name its
engine, and a peer's row that carried none, leave it absent — "nobody said", never
"no engine".

### 4.1 Local drivers

Wrap whatever actually runs an agent: a terminal multiplexer session, a managed
subprocess, a runtime with its own HTTP server.

### 4.2 The remote driver

A driver whose implementation is an HTTP client to a peer `muster`.

This is the entire federation design. Cross-machine operation is not a feature
layered on top of the abstraction — it is one implementation of it. If the
interface cannot express "a session on another machine," the interface is
wrong, and that is the cheapest available test of it.

### 4.3 Capability declaration

Drivers differ in what they can do. A driver declares its capabilities, and
callers must degrade rather than assume:

```
DriverCapabilities {
  observesState   : boolean   // can report status without inference
  deliversRawKeys : boolean   // can deliver a raw key event to a screen (§3 `keys`) and populate `screenDigest` (§2.3)
  observesControlChannel: boolean // can report `controlChannel` (§2.3); absent state is answerable only against this
  createPermissionModes?: string[] // the `permissionMode` values a create accepts on this driver (§2.1), a subset of default|acceptEdits|plan|auto|bypass|dontAsk; absent = the driver did not say (an older peer, or one not reached), which is unknown, never "none"
  observesPermissionMode: boolean // can report `permissionMode` (§2.3); absent state is answerable only against this. A driver may report it from a posture it configured itself (the local opencode driver reports `bypass`, muster #283, or `auto`, muster #656) and leave it absent for a session it set nothing on; and a driver may honour `permissionMode: "bypass"` for a caller holding `send`, with or without a `sandbox` (§2.1, muster #655), refusing `unsupported` only where it cannot enforce a named sandbox or a mode that cannot confine one session
  observesStall   : boolean   // judges a `working` session stalled (`stalled`, §2.3, muster #391) and answers a send to one `stalled` (§2.4); absent stalled is answerable only against this: true = "not judged stalled" (not "healthy"), false = this driver never looks
  reportsUsage    : boolean   // can read `usage` (§2.3, muster #285) from its runtime; absent usage is answerable only against this: true = "not yet known", false = the sums never arrive (a `usage` block may still carry `context`, #891)
  reportsContext  : boolean   // can read `usage.context` (§2.3, muster #313), the size of the context the newest request carried, from its runtime; separate from `reportsUsage` because a runtime can report summed spend without per-request figures; absent context is answerable only against this: true = "not yet known", false = never
  reportsOpenTasks: boolean   // can tell `openTasks` (§2.3, muster #963), the background work a session has not heard back from; absent openTasks is answerable only against this: true = "not known at this read", false = never
  reportsMemory   : boolean   // can read `memory` (§2.3, muster #535), the resident memory of the session's runtime processes, where the platform lets it be measured (Linux); absent memory is answerable only against this: true = no process of the session's own to measure (parked, dead, shared mode) or not measured yet, false = never (a non-Linux host, or a driver that does not measure)
  reportsAgent    : boolean   // can read `agent` (§2.1/§2.12, muster #301) for any live session it lists, not only one it created; absent agent is answerable only against this: true = the runtime was started without one, false = never reported (and an `agent` list filter matches nothing)
  reportsModelFacts: boolean  // reads, for each model in the runtime's own list, the input modalities it takes (`RuntimeModels.input`, muster #665) and the largest input it takes in tokens (`RuntimeModels.context`); absent input/context is answerable only against this: true = the runtime named none for that model (never "takes no image"/"unbounded"), false = the driver never reads the two facts, so their absence says nothing
  reportsRuntimeSurface: boolean // can say anything about `runtimeSurface` (§2.13); absent state is answerable only against this
  isolatesEnvironment: boolean // starts a session's process with a BUILT environment, nothing inherited from the service (§2.1 `isolateEnvironment`, muster #280)
  isolatesConfiguration: boolean // can start a session that loads ONLY the configuration its create names, nothing from the account the service runs as (§2.1 `isolateConfiguration`, muster #392)
  sandbox?        : SandboxSupport  // can wrap a session in an OS sandbox (§2.1 `sandbox`, muster #281): { mechanism, denies[], network[], packageCache[] }; absent = cannot, and a create asking for one is refused `unsupported`
  sandboxUnavailable? : string      // why `sandbox` is absent on a driver that could offer one (muster #345): no mechanism on the host, the service already inside a profile, or the runtime's CLI did not start and authenticate under the profile when measured here; informational, the refusal is decided by `sandbox` alone
  confirmsDelivery: boolean   // can distinguish submitted from queued
  deliversNextTurn?: boolean  // can give a session a message inside a turn something else starts, never starting one (api-http.md §3.3 `turn: "next"`, muster #749); absent = cannot, and such a send is refused `unsupported`, never delivered as an ordinary one
  supportsResume  : boolean   // sessions survive a service restart
  sleep?          : boolean   // can stop this runtime's engine when the session is idle and start it again on the next message (#1026); a tri-state like `readsTurns`: absent = NOT DECLARED, never "cannot"; false = this driver does not sleep, so a create naming a sleep time is refused `sleep-unsupported`; true = it does
  supportsPin     : { model: boolean, effort: boolean, agent: boolean }
  validatesModel  : boolean   // checks `model` against the runtime's own list at create and refuses an unknown id `invalid` (§4.3, muster #287)
  remoteControl?  : { toggle: boolean, off: boolean }   // can turn a RUNNING session's remote control on (and off); absent = cannot (muster #269)
  switch?         : { model?: { values: string[] }, effort?: { values: string[] } }   // can switch a RUNNING session's model / effort to one of these values (closed set); a field absent = cannot; whole block absent = neither (muster #526)
  supportsAgentSpec?: boolean // translates a portable agent definition (§2.1 `agentSpec`, muster #509) into its runtime's form for one session; absent = NOT DECLARED (an older peer, or one not reached), never "cannot"; a create carrying one to a runtime that has not declared true is refused `unsupported`, reason `agent-spec-unsupported` (none where the definition names a plugin, §2.1)
  agentSpecParts? : AgentSpecParts   // which optional parts of a definition are translated (§2.1, muster #631); absent = NOT DECLARED; a create using a part not declared true is refused `unsupported`, reason `agent-spec-unsupported` (none where the definition names a plugin)
  readsTurns?     : boolean   // GET …/turns reads this runtime's assistant turns (§5.8, muster #258, #369); absent = NOT DECLARED (an older peer, or one not reached), never "cannot"; false = every call is `unsupported` (muster #379)
  readsRecord?    : boolean   // GET …/record reads this runtime's record (§2.16, muster #441); absent = NOT DECLARED, never "cannot"; false = every call is `unsupported`; true does not say this machine serves the route — an operator's switch answers `unsupported` with reason `record-off`
  recordFormat?   : number    // the RecordPage `format` this runtime's record is read in (§2.16, muster #444); present exactly when `readsRecord` is true; absent = NOT DECLARED (an older peer, one not reached, or a runtime that cannot read a record), never a format of 0
  reportsConversation?: boolean // looks for the runtime's record of a session's conversation (`conversation`, §2.9); absent = not declared; false = an absent `conversation` will never arrive; true = the driver looks, so an absent one is "not yet" (muster #379)
  revives?        : boolean   // POST …/revive can bring back a session a restart left `unknown` for want of its caller's environment (§3, muster #427); absent = not declared; false = every call is `unsupported`; true does not promise any one session can be revived — only one listed `unknown` for that reason, which the call says when it is not (`not-revivable`)
  renames?        : boolean   // `rename` (§3) is served for this runtime's sessions (muster #872); absent = NOT DECLARED (an older peer, or one not reached), never "cannot"; false = every call is `unsupported`
  relaunches?     : boolean   // a paced relaunch (POST …/relaunch, muster #714) can close this runtime's sessions and resume their conversations; absent = NOT DECLARED and, like false, no run is started
  respond?        : { kinds: PromptKind[], unclassified: boolean } // which prompts `respond` (§3) answers: one whose `kind` is listed, or one carrying NO kind when `unclassified` is true; absent = not declared; {kinds:[],unclassified:false} = answers none (muster #379)
  permissionModeChange?: { live: boolean, via?: string } // whether a RUNNING session's permission mode can be changed: live false = fixed at create (choose it from `createPermissionModes`), live true names the mechanism in `via` (`keys` today: one BTab press advances the mode, read back from `permissionMode`); absent = not declared (muster #379)
  deliveryModules? : DeliveryModuleStatus[]   // optional external delivery modules enabled here (§2.15); absent = none
  serverContext?  : { service: string, server?: { pid?: number, context: string }, warning?: string }   // macOS terminal runtime only (muster #336): the security-session context this service and its session server run in; absent = not measured
  deadlineMs      : number    // declared upper bound on any single call
  source          : "observed" | "assumed"
  observedAt?     : Timestamp | null
}
```

**`observesState` had never been exercised by a local driver until muster
issue #55.** Every local driver before it inferred status from a screen; the
argument in §2.3 for keeping `observed` and `inferred` distinct was, until
then, carried entirely by the remote driver relaying a peer's own report. #55
added a second local driver — `internal/drivers/opencode` — over a runtime
whose status is a structured API response rather than terminal output, so it
declares `observesState: true` honestly rather than by relay. The distinction
this field exists to make is no longer only a federation concern.

**`deliversRawKeys` gates `keys` and `screenDigest`** — muster issue
#59's capability-gated resolution, shaped after `observesState` but not the
same kind of thing: `observesState` distinguishes two ways of answering a
question the model already asks; `deliversRawKeys` gates whether a driver
supports an operation §5.1 asks every operation not to need. The tmux driver
declares `true` — its whole substrate is the screen this describes. A driver
over a runtime with no screen to capture — nothing to fingerprint, nowhere
for an arrow key to land — declares `false` and answers `unsupported` (§5.6)
for `keys`, never emulating a screen that is not there.

Like every field in this block, `deliversRawKeys` is covered by `source`
below rather than exempt from it: a peer that has never answered reports
`deliversRawKeys: false` under `source: assumed`, which is a statement that
nobody has said anything, never a claim that the peer cannot do this. A
capability that silently read `false` on an unreachable peer, with nothing
to mark the value as unconfirmed, is precisely the defect `source` exists to
prevent (see below), and adding a flag is not a license to re-introduce it
by accident.

**`sandbox` answers "can a session here be confined by an operating-system profile"** (muster #281).
Present means the driver enforces **every** class in `denies` — `files`, `unixSockets`,
`systemServices` — with the mechanism it names, and honours the `network` postures and
`packageCache` modes it lists. Absent means it cannot, and a create carrying `sandbox` is refused
`unsupported`, naming what is missing, before anything is started (§5.6). It is absent, not
half-offered, where the platform cannot deny all three classes. For the opencode driver it is
present on macOS, enforced with the system's `sandbox-exec` and a profile the driver generates, and on
Linux 6.12 or newer, enforced with Landlock and a seccomp filter applied by the service's own binary
(`linux-landlock-seccomp`, muster #439, with the same three classes and the stricter closed network
§2.1 describes). Under either mechanism a confined session cannot signal a process outside its
sandbox, and can still signal one it started (muster #1054); on any other platform or kernel, in the test-only shared mode (one server cannot confine one of its sessions),
or when the service itself already runs inside a sandbox (a profile cannot be nested), it is absent
and the reason is in the refusal. On a host that can confine, the opencode driver also declares it
**only where the runtime was measured to start under the policy** (muster #456): the runtime's own
version report, started through the same launcher and under the strictest plan the capability offers
(a closed network, so a runtime that answers under it answers under the open one too), must answer.
A runtime that cannot — an interpreter outside the granted directories, a file it needs that the
policy does not open — leaves `sandbox` absent with the reason in `sandboxUnavailable`, in the
launcher's own words where the launcher declined, and a create that needs confinement is refused
`unsupported` with it, where it used to fail with a generic start error. The answer is kept for the
lifetimes the tmux driver keeps its own: five minutes when the runtime answered, thirty seconds when it
did not, doubling in the background to five minutes while it keeps failing, and a create is never made to
sit out that backoff. A recorded sandboxed session whose runtime no longer starts under the policy is
not relaunched unconfined. And when the launcher declines a real start (the policy is malformed, a
granted path is gone, the kernel is below the floor, or the exec of the runtime itself failed) the start
is **not** retried as if it had lost a port race: the create fails once, with the launcher's reason.
The tmux driver declares it **only where it was measured to work**
(muster #345). Its sessions live in the user's own multiplexer, whose server socket is exactly what a
sandbox must keep a session from, so the server stays outside the profile and only the agent program
inside the pane is wrapped, with a unix-socket connect denied outright. "The host can apply a
profile" is not enough for that: the capability is declared only when the agent CLI, started the way
a create starts it and confined by the profile a create would write, reports a logged-in account. A
host where it does not — most likely because the credentials live in the login keychain, whose
services the profile does not open — has `sandbox` absent and the reason in `sandboxUnavailable`, and
a create or posture that needs confinement is refused with it. It offers no `packageCache` mode. A session
created with `sandbox` reports the profile in force in `state.sandbox` on every read and in every
listing — the paths and posture actually granted, defaults included — so a reader confirms the
profile rather than assumes it from the request. Like every flag here it inherits `source: assumed`
from an unreached peer.

**`validatesModel` answers "is a wrong `model` caught at create, or only at the first turn"**
(muster #287). `supportsPin.model` says the hint is passed to the runtime; the same model carries
different ids on different runtimes, so a wrong spelling is otherwise accepted and the session
reads as healthy until it is given work. `true` means the driver reads the runtime's own list of
usable models on every create, never a list compiled into this service (catalogs change with
runtime releases and with the credentials a session was given), and refuses an id that is not on it
as `invalid`, naming the id and, when something on the list is a near spelling, the closest ids. A
freshly started runtime may answer with the list built into its binary until it has fetched a newer
one, and the two can disagree, so an id the first answer does not list is looked for again for a
bounded time (eight seconds by default) and accepted if any answer lists it; only an id no answer
listed is refused, after that wait and not at once (muster #384). The
refusal comes before any session exists: nothing is left behind and the process started for it is
stopped. `false` means a wrong id is accepted and fails later, as before. Two limits: a runtime
that returns no usable list (an older release without the endpoint, an error, or an empty list)
leaves that one create unchecked, because "could not tell" is not "wrong"; and a listed id is
accepted by the check, not guaranteed to succeed at the first turn. Like every flag here it
inherits `source: assumed` from an unreached peer.

**`isolatesConfiguration` answers "can a session here be started with ONLY the configuration its
create named"** (muster #392). `true` means the driver starts the agent so that it loads no
user-level settings and connects to no tool server the create did not list. The terminal runtime
declares it while its agent command is built by the driver's own builder, which passes the agent
CLI's `--setting-sources project` and `--strict-mcp-config`: the settings layers the CLI reads are
narrowed to the working directory's project settings, and the tool servers to those in the create's
`mcpConfig`. The create's own `settings` (a launch-time flag layer, not a settings source) and
`contextRef` are unaffected. A driver that starts its agent with a caller-supplied command builder
declares `false`, as does a runtime whose server loads the account's configuration before any
session exists (opencode). A create that carries `isolateConfiguration: true` against a `false`
driver is refused `unsupported`. Like every flag here it inherits `source: assumed` from an
unreached peer.

**`isolatesEnvironment` answers "can a session here be started with ONLY the environment its
create asked for"** (muster #280). `true` means the driver starts each session in a process of its
own with a *built* environment; `false` means sessions share a process or a shell that inherits the
service's. A create that carries `isolateEnvironment: true` against a `false` driver is refused
`unsupported`. For the opencode driver the built environment is exactly:

- `PATH`: system directories only (`/usr/local/bin`, `/usr/bin`, `/bin`, `/usr/sbin`, `/sbin`, plus
  `/opt/homebrew/bin` on darwin), after any directories the operator allow-listed (never one under the
  service user's home);
- `LANG`, copied from the service only when it is set;
- `HOME`, `TMPDIR`, `TMPPREFIX`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_STATE_HOME` and
  `XDG_CACHE_HOME`, all inside a directory owned by that one session and removed with it, so opencode
  reads no shared user configuration and keeps no database shared across sessions. `TMPPREFIX` (every
  platform but Windows) is where zsh writes a here-document's temporary file; its default is a shared
  system directory the sandbox does not let a session write, so without it `cmd <<EOF` fails there
  (muster #484);
- `DEVELOPER_DIR`, on macOS only, and only for a session started under a sandbox profile whose host
  selected a developer directory the profile does not read: the Command Line Tools directory, when
  it is installed with a `git` in it. The `git` on macOS is a shim that loads its toolchain from the
  selected developer directory, so under the profile it fails (`xcrun: error: unable to load
  libxcrun`) whenever that is a versioned Xcode app. Where the tools are not installed, the selected
  directory is added to the session's read-only grants instead, and the sandbox state reports it
  like any other grant. A session that needs the full Xcode toolchain is not served by either: it is
  given the smaller one. On macOS the name is owned whether or not the driver sets it for a given
  session, so what a session finds does not depend on which Xcode the host happens to have selected;
- `xcrun_db`, on macOS only, and only for a session started under a sandbox profile: the path of the
  toolchain shim's lookup cache, `<session directory>/tmp/xcrun_db`. The shim's default is the
  per-user temporary directory, which the profile refuses (§2.1, *the per-user temporary directory stays
  denied*), so without it every `git`, `cc` or `python3` prints `couldn't create cache file …
  (errno=Operation not permitted)` into the output a model reads. The name is lower case (the library
  reads it so) and the value must be absolute (a relative one is ignored). Like `DEVELOPER_DIR` it is
  owned on macOS whether or not the driver sets it; an unconfined session is given none of it
  (muster #505);
- `OPENCODE_DISABLE_CLAUDE_CODE=1`, because by default opencode loads the user's Claude Code
  instructions and skills. The same switch keeps a project's `CLAUDE.md` from the model (*What a
  session reads of its project's instructions*, below);
- `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER=1` on a 1.x runtime, `OPENCODE_DISABLE_FILEWATCHER=1` on a
  2.x one, because the runtime's own file watcher hangs about half of a session's first turns (the
  runtime accepts the message, opens an empty assistant message and stops answering), and the driver
  handles no `file.watcher.*` event. Neither is an owned name: a `sessionEnv` entry or the create's `env`
  replaces it (muster #682);
- this machine's `sessionEnv` entries that apply, then the create's `env` (a variable name may be
  declared by more than one entry only when each names `appliesTo.runtimes` and no two lists share a
  runtime id, so at most one entry per name can apply to a session — #365; any other duplicate is
  refused at startup);
- the session's own server credential, which reaches only that session's process.

On Windows the same environment is built with these differences, and the contract does not change:

- variable names are case-insensitive there, so every name is folded to upper case before it is
  compared or merged. Two spellings of one name in a create's `env` are refused `invalid` (`os/exec`
  would otherwise keep only the last of them, and a differently-cased copy could shadow an owned
  name), and a name this driver owns is refused whatever its case;
- `PATH`: the system directories under the Windows directory (`System32`, the Windows directory
  itself, `System32\Wbem`, `System32\WindowsPowerShell\v1.0`), after any allow-listed directories;
- the session's own directory also scopes `USERPROFILE`, `APPDATA`, `LOCALAPPDATA`, `TEMP` and
  `TMP`, which are owned names there as `HOME` and `TMPDIR` are elsewhere;
- `SYSTEMROOT`, `WINDIR`, `SYSTEMDRIVE`, `COMSPEC` and `PATHEXT` are copied from the service: they
  name system locations, never a user's, and a Windows process cannot start usefully without them.

Close and shutdown kill the session's whole process group, not just the server, so nothing the
session's tools started outlives it. A descendant that detaches into a new session of its own
escapes a group kill; confining the filesystem and process tree is the sandbox's job, not this
flag's. On Windows the server is created suspended, put in a Job Object created with kill-on-close
and no breakaway, and only then resumed, so nothing it starts can leave the job; there is no
graceful stop to try first (no console is shared), so close goes straight to terminating the job and
waiting for it to be empty. The job belongs to the service process: a service that dies for any
reason takes its servers with it, which is why nothing is left running for the next start to
reclaim there.

Elsewhere a server survives the service that started it, so a server can outlive the session it
served, and three things stop it. A session record names the process it last started (pid, port
and binary), and the start-up reap stops it only while the process there is that binary serving
that port — for **every** readable record, including one that is listed `unknown` and not
relaunched, and again when such a session is closed, whatever its state. A server whose record is
already gone has nothing to be matched against, so the **start-up sweep** recognises it by its own
environment instead: every server is started with `TMPDIR` (and `HOME`, and the `XDG_*` variables)
inside its scoped directory under the session root, which a create cannot override. Before anything
is resumed, a process that runs `serve --port N --hostname 127.0.0.1` as the leader of its own
process group and carries a `TMPDIR` of `<session root>/muster-opencode-<digits>/tmp` is stopped,
with one log line per process (pid, port and the scoped directory's name — never environment
content, which includes the server's credential). The sweep runs only with a state directory, looks
only at processes owned by that directory's own user, and leaves a process alone whenever any
part of that identity could not be seen. It needs a platform that can read another process's
environment (macOS, Linux); elsewhere it does nothing. `muster doctor` reports the same processes, as
the count in the `runtime.opencode.servers` row.

A process the session's tools started can also **leave the server's process group**: a browser or
a watcher started in a session of its own (`setsid`) is reached by no group kill, is reparented to
init when its launcher exits, and is named by nothing (#405). What names it is where it lives: it is
tied to its scoped directory by any one of three facts — its **command line begins with a path inside
the directory** (an executable a tool installed under the session's own temp area), it carries
**`--user-data-dir=` with a path inside the directory** (a browser profile), or its **`TMPDIR` is the
directory's `tmp`** (inherited from the server, as every process the server's tools start inherits it).
Each fact is matched on the whole path — the session root, the scoped name's pattern and a separator —
so a sibling directory, another root, a differently numbered session, or a process that merely has such
a path among its arguments does not match. A process is stopped only at a moment its session is already
over, never while it is live: when a server is torn down (a close, a session the runtime reports
deleted, and the service stopping, where a persisted session keeps its directory but not what the old
server started), when a session listed `unknown` is closed, and at the start-up sweep, **after** the
servers are stopped and before anything is resumed, for every scoped directory under the root. It
asks the processes to end, gives them two seconds, then kills those still matching, each by its own
pid and never by its group, and reads the process table again rather than trust signal 0 (a zombie
still answers it). It never signals the service's own process or its ancestors, nor another user's
process; a process that will not stop is logged, with a count and the directory's name and nothing
from its command line or environment. The environment is read only to match it. The start-up part runs
only with a state directory; the sweep needs a platform that can list processes with their
environments (macOS, Linux) and does nothing elsewhere, including Windows, where the server's Job Object
already holds every descendant.

A **tool server the session's own server started** is a third thing that can outlive the session, and
the environment fact above is not enough to name it (#763). A server that ignores its closed input is
not ended when its session stops, and it can hide what the sweep reads: started through the system shell
it carries a `TMPDIR` inside the scoped directory (which matches), started with no environment at all
(`env -i`) it matches nothing, and either way its command line names no session path. So, with the sweep
on, a server's teardown **reads the process table once before the server's own group is stopped** and
keeps every descendant of the server, joined by parent pid, each as its pid, its start time and the
scoped directory's name. The server is verified before the read and again after it — its own child that
has not exited, or a recorded server the adoption identity check accepts — because an engine already
gone leaves no parent link to trust; a list built from a server that has gone is discarded. The listed
processes are then ended after the group stop — TERM, a grace, KILL, a grace — each **by its own pid,
never by a group**, and only after that one process is read again and its pid **and start time and
owning user** still match, so a reused pid, a zombie, another user's process, and the service's own
process and ancestors are never signalled. A process that merely shares a process group with a listed
one is never on the list: group membership is not evidence. The walk is recursive, adding the children
of a listed process that is still running before each signal step, so one it forks during the grace period
is reached. Only a listed process is ever a root of the walk, and never the engine's own pid: that pid's
group has already been stopped, so it may by now name another process of the same user, whose children must
not be listed.

A server that has **already died**, by itself or killed by the kernel, leaves its tool servers with no
parent link to read (#913). So the list is also read **while the server lives**, and kept: once a start
has checked the session's tool servers (a create, a relaunch, an adoption), and each time the driver
learns that a turn ended (the event bus reports the session idle, or a read or a listing finds the turn
over). It is not read continuously (#763). Each read lists the server's descendants and keeps the earlier
entries that are still running, with their own descendants, so a process whose parent has exited since it
was listed stays on it. The kept list holds each process's **pid and start time**, the identity of the
server process they descend from and the **identity of the boot** it was read in — a pid and a start time
alone do not survive a reboot, since Linux counts the start time from boot. It holds no command line and
no environment. With a state directory it is copied beside the session's record, in a file of its own, so
that a service that starts later still has it. It is used at these moments: when the server process ends
and the service did not stop it; at any stop of the server, together with the list read then; and at the
start-up and at the close of a session listed `unknown`, once the recorded server is gone. When the server
did not stop by the driver's own hand, the list is acted on only after the process table was read and the
server is not in it (or is a zombie, or its pid is now another process's): a table that cannot be read
ends nothing. A list read in another boot is discarded and nothing is signalled. The listed processes are
ended exactly as at a stop, by pid and never by group, each only after its pid, start time and owning user
still match.

What this cannot reach, in either list, is a tool server with an unreadable environment that **no read
ever saw**: one started during the turn the server died in; one started in a turn whose end the driver
never learned of, because nothing was subscribed to the session and nothing read it; one whose parent had
already exited before the next read; and, at a stop, one the server itself starts after that stop's read
and before the group stop, an interval measured at about three seconds in review. A platform that cannot
identify its boot keeps no list, and without a state directory a list does not outlive the service. The
rule runs only with the sweep on, on the platforms whose table the sweep can read, doing nothing
elsewhere.

A scoped directory that no record names is a second thing nothing used to remove (#399). What was
measured on a machine that had them is not a tree whose record went missing: every one was the
leftover of a removal that did not finish — only the runtime's cache and lock files, or only
scratch — and none held the conversation database. So the start-up sweep, **after** it has stopped
the servers and before anything is resumed — and then the same sweep once an hour while the service
runs, because a directory can lose its record or its server long after start-up — removes a
record-less directory only when all of these hold: it is a real directory directly under the session root named as a session directory is; no
readable record names it (compared by the last path element); no running server holds it; **nothing in
it has been written for an hour** (the newest modification time anywhere in the tree, because a
directory's own time does not move when a file deeper in it is written); and **it holds nothing that
is a session's own** — every file in it lies under `tmp/`, `xdg/cache/`, `xdg/state/` or
`xdg/config/`. A file under `home/` or `xdg/data/` (where the database is), or anywhere this list
does not know, means the directory is kept. It removes nothing at all while a record file cannot be
read or a process of the state directory's own user that looks like a server cannot be inspected,
because either could be the holder; a process of another user is neither — it cannot hold a directory
under the state root — so it is not counted and does not hold a removal back (#678). It removes
nothing where the platform cannot list processes. Each removal is one log line (the directory's name
and size, never a path). A directory that fails only the last check is **never removed
automatically**; `muster doctor` counts it, in the `runtime.opencode.dirs` row, apart from the
leftovers the service removes by itself, and removing it is a person's decision.

A directory that *does* have a record can still be held for good (#445). A session whose create
carried caller-supplied environment cannot be relaunched by a restart, because the values were never
kept; it is adopted and listed `unknown` (§7.5), with its record and its directory, until the caller that
created it closes it or revives it by supplying the environment again (§3, `revive`, muster #427) — or
`dead`, if its server exited since — and a caller that never comes back leaves
the whole runtime store and package cache behind. `muster doctor` lists such sessions that run no server in
the `runtime.opencode.sessions` row, oldest first,
each with its id, its age and the size of its directory, and only as a warning: it removes nothing, and
reaping stays with the caller, because a session listed `unknown` is still one somebody created. A
session whose directory a running server holds is not listed (the service is up and has not restarted
since the create).

The same row counts a second kind (#446): a session whose relaunch **failed at the last start** for a
reason that may pass — the runtime would not start, a sandbox that cannot be enforced now, a context
file that is gone. A restart tries such a session again every time, and the service is the only process
that knows a start has failed it, so it writes one fact onto the session's record when it lists the
session `unknown`: the time of that start (`relaunchFailedAtMs`, optional, no reason and nothing else; the
record's version is unchanged, and a build that does not know the field ignores it). The first start
that relaunches the session takes the fact off. The doctor reads the record, offline, and counts a
session that carries it, marked `relaunch failed` in the row; a session of a stopped service whose
record carries nothing is not counted, because a restart relaunches it — which is what keeps the row
quiet when the doctor is run before the service starts. The fact is as current as the last start, so
a cause fixed since clears the row after the next start and not before, and the row says so.

**What isolation does not do, stated plainly.** (1) The model-provider key a session needs is *in
its environment*, and the runtime exposes that environment to its tool shell (`env` lists it).
Isolation scopes every *other* credential; it cannot protect the model key itself, so give each lane
its own spend-capped key. (2) It does not confine the filesystem: a session can still read what the
service user can. (3) A repository's own instruction files reach the model: its `AGENTS.md`, and
**not** its `CLAUDE.md`. The rest differs by line (the table below this paragraph). (4) The
interpreters a session's tools use must be on a system or allow-listed directory — an interpreter
under the user's home stops being readable once a sandbox confines the home. (5) It does not remove a session's power over its own server credential: a
holder of that credential can add a tool server at runtime through the runtime's own API
(`POST /mcp`), which starts a child process. On the runtime measured (1.18.3) every route to
that authenticated request is a shell — the fetch tool sends a fixed GET, with no method, body or
auth header — so it is no authority a shell did not already have, and the child runs in the same
sandbox, user, environment and process group and is reaped with the session. Recheck this on the
supported runtime, which has moved past that measurement, because a fetch tool able to send a
method or body would make the route reachable without a shell; and an operator tool server that
can make arbitrary HTTP requests is equivalent to granting a shell (`install.md`, "Tool servers
the operator gives opencode sessions"; muster #514).

**What a session reads of its project's instructions** (muster #824). Measured on 1.19.6 and 2.6.6,
Linux x64, through the driver, by what the model provider was sent
(`TestIntegration_WhichProjectInstructionFilesASessionReads`, gated). "Read" means read by a session
that asks about its tools and by a pre-approved (`bypass`) one, unless the cell says otherwise.

| What the project holds | 1.19.6 | 2.6.6 |
|---|---|---|
| `AGENTS.md` in the working directory and in each folder above it, up to the root of the git worktree | read | read |
| `AGENTS.md` above that root | not read | not read |
| outside git: `AGENTS.md` above the working directory | read | not read |
| `AGENTS.md` in a folder below the working directory | read once the session reads a file there | the same |
| `CONTEXT.md`, and no `AGENTS.md` on that walk | read | not read |
| `CONTEXT.md`, and an `AGENTS.md` on that walk | not read | not read |
| `CLAUDE.md`, alone or beside the others | **not read** | **not read** |
| a file named as `@path` inside an `AGENTS.md` | not read | not read |
| an `AGENTS.md` that links to a file outside the project | read | read; not given to a pre-approved session |

So a project that keeps its rules in `CLAUDE.md` alone gives a session on either line no rules. The
cause is the switch the driver sets (above). Its name is not one the driver owns: in a session that
asks about its tools, on both lines, a create whose `env` set `OPENCODE_DISABLE_CLAUDE_CODE=0` was
given that project's `CLAUDE.md` files.

No 64 KB limit was seen: an `AGENTS.md` of 90 KB reached the model whole on both lines. A
pre-approved 2.6.6 session is the one exception to the runtime doing the reading: the service copies
the `AGENTS.md` files into the session itself (muster #778; `install.md`, "What a pre-approved
session reads of its project"), which is where the refusal of a link out of the project comes from,
and it takes no file over 1 MiB.

**`readsTurns`, `readsRecord`, `recordFormat`, `reportsConversation`, `respond` and `permissionModeChange` are what a person-facing
client — one that shows a session and lets a person type into it — needs before it draws a control**
(muster #379). Without them a client keeps a table of runtime names, which is wrong the day a
runtime is added, or offers a control and shows a refusal. They follow a rule the plain booleans
above cannot carry, and it is the reason they are written `?` in the block:

| value | meaning |
|---|---|
| absent | **not declared** — a peer built before these fields, an unreached peer's floor, a driver that did not say. A client offers nothing on this and does not read it as "cannot". |
| declared no | the driver said it cannot (`false`; `{"live":false}`; `{"kinds":[],"unclassified":false}`). Degrade, never emulate (§5.6): the client does not offer the control and need not try. |
| declared yes | the driver can. |

A plain boolean decodes to `false` from a peer that never sent the key, under `source: observed`,
so "never asked" would become "cannot" — §5.7 one level down from the place `source` solved it. The
fields that predate this rule keep their meaning: `remoteControl` and `sandbox` are
absent-means-cannot. For the two object-valued fields "cannot" is the object's own negative form,
not a bare `false`, so one type decodes both.

All six are per **runtime**, not per session: nothing differs between the sessions of one runtime
on one machine, and where one session cannot take part its own `state` and `conversation` already
say so. A per-session declaration arrives the day something genuinely differs between sessions.
**`readsRecord` and `recordFormat` have none today** (muster #444): every driver that reads a
record reads it for every session it holds, and a session whose record is not identified yet
(`not_found`, retryable), is parked or has been replaced already says so on the route. Shipping a
per-session value nothing produces would put a closed set in the contract that no driver fills
(F52: a closed set nothing produces is in the contract all the same). It arrives with the first session whose runtime process is
not the one its runtime row describes, as an optional `readsRecord?` on the session under the
table above, **absent meaning "as its runtime says"**.

- **`readsTurns`** is declared by the driver, not derived from whether it implements the optional
  turns interface: a remote driver always implements that as a relay, and a terminal driver
  implements it even where no record root is configured and every call would fail. `true` does not
  promise any one session can be read (`404` retryable, `409`).
- **`readsRecord`** (muster #441) is declared the same way and for the same reasons as
  `readsTurns`: not derived from whether the driver implements the optional record interface.
  It reports what the **runtime** can do. Whether the **machine** serves the route is the
  operator's policy (`refuseRecordReads`), reported by the refusal's `reason: "record-off"`
  and not by masking the flag, so a client that offers the control must be ready for it.
- **`recordFormat`** (muster #444) is the `RecordPage.format` the runtime's record is read in, a
  number and not a flag, so the pointer-and-omit rule is what keeps "never asked" from reading as
  a format nothing speaks. It is present exactly when `readsRecord` is true and is the page's own
  `fleet.RecordFormat`, so the capability and the route cannot disagree. A client that holds a table
  of the formats it can render reads it before it reads a record; a number a newer peer declares
  passes through the relay unchanged.
- **`respond`** is a test, not a list of labels: a prompt is answerable when its `kind` (§2.7) is in
  `kinds`, or when it has no kind and `unclassified` is true. An agent's own question with options
  is reported with no kind, so `unclassified` is the declaration that covers it. `kinds` is an open
  set — a kind a newer peer lists decodes unchanged.
- **`permissionModeChange`** declares the mechanism that exists. On the terminal runtime a client
  changes the mode through `keys` (`BTab`, one press per call) and confirms it in
  `state.permissionMode`, which needs `deliversRawKeys` and `observesPermissionMode`; on the
  opencode runtime `deliversRawKeys` is false and the mode is chosen at create from
  `createPermissionModes`. `via` is an open set; a later verb adds a member without a wire break.
- **`reportsConversation`**: see §2.9 for what a declared-yes driver reports.
- **`revives`** (muster #427) follows the same three-valued rule as the fields above, and is per
  runtime. It is declared, not derived from whether the driver implements the optional interface:
  a remote driver always implements it as a relay, and a driver with no state directory implements
  it where nothing is ever left to revive. It reports what the **runtime's driver** can do for a
  session it holds a record of; a peer's value passes through the relay unchanged.
- **`renames`** (muster #872) follows the same three-valued rule. A client offers rename where it is
  true, and may try where it is absent. It does not say which kind of rename it is: the `202`'s `id`
  does (§2.5a), present where only the name changed.
- **`relaunches`** (muster #714) follows the same three-valued rule, with one difference in what
  a caller may do with silence: a run closes sessions, so only a declared **true** starts one. A
  runtime that cannot resume a conversation declares false, because closing its session would
  delete what the run meant to keep. It reports what the **runtime's driver** can do; whether one
  given session can be relaunched is each run row's own answer.
- **`supportsAgentSpec`**: see §2.1 `agentSpec`. Declared yes: the driver translates a portable agent
  definition into its runtime's own form for one session, and a create carrying one is not refused for
  want of it. Declared no: every such create is refused `unsupported`, reason `agent-spec-unsupported`,
  and the client falls back to `agent` by name; a definition that names a plugin is refused with no
  reason and is not fallen back from (§2.1). Absent is not declared, which is not "cannot" (muster #509).
- **`agentSpecParts`** (muster #631): see §2.1. It is per part because a runtime may carry commands and
  tool server names and load no plugin. Unlike the other declarations, **absent refuses**: a create
  that uses a part is served or relayed only where that part is declared `true`, because a build that
  predates the parts ignores the field and would start a session without it.

**The tool server check (muster #1040) is an optional driver interface, not a capability field.**
The service gates it on the declarations above: a runtime that has not declared `supportsAgentSpec`
true, or lacks a part the definition uses, answers `available: no`, `runtime-takes-none` (a create is
certain to refuse); one that declares true without implementing `driver.ToolServerChecker` answers
`not-known`, `runtime-cannot-tell`. The checker answers typed rows or that the create would refuse
the session, **never an error or a free string**: the service asks it once, for the one session a
create would build for the request, and `CheckToolServers(ctx, sessions)` starts no process and takes
no measurement a create has not already asked of a read. A peer is reached through the optional
`ToolServerCheckRelayer`; a remote driver without it answers `machine-predates-check`, and a peer's
answer is rebuilt and validated against the request before any of it reaches the caller — closed
states and evidence, parsed times, unknown reasons mapped to `other`, missing or repeated rows
rejected. The create stays the authority: availability is judged by the create's own rules before a
session exists, reachability only as far as each runtime can tell without starting anything (opencode
judges both fields; Codex judges availability only and reads reachability `not-known`,
`runtime-cannot-tell` when availability is `yes`, `not-available` when it is `no`, and the same not-known
reason when availability is `not-known`), and no credential, address, command, header or error text can reach an answer.
Rules and limits are in api-http.md §3.1.5.

**`deliversToInbox` was removed (muster #600).** The field was always `false`
since the peer-message route was retired (muster #599). A reader that still
sends or stores it is unaffected: an unknown capability field is ignored, and a
missing one reads as `false`.

**A declaration carries its own provenance.** `observed` means the driver these
describe reported them — a local driver is always this, since it is describing
itself. `assumed` means nobody has reported them and the values are a
conservative floor.

The distinction is not decoration. Every flag false means "this driver supports
nothing"; a peer that has never answered produces exactly that value, meaning
"nobody has told me anything". Without `source` those are one value, and a
permanently misconfigured peer is indistinguishable from a deliberately minimal
one — §5.7 in its fourth location.

`observedAt` is when the declaration was obtained. Freshness is left for the
caller to judge rather than collapsed into a boolean, for the same reason §11
reports clocks instead of deciding about skew: the component that has the
information is rarely the one that knows what counts as too old.

A caller acting on a capability **must** consult `source`. Reading `assumed`
values as an answer is how a temporarily unreachable peer gets treated as a
permanently incapable one.

**A cached `observed` still has a shelf life, enforced by the driver itself
rather than left entirely to the caller (muster #67).** The remote
driver's cache was found surviving a peer restart for as long as the
observing process happened to run — under a keep-alive supervisor, that is
weeks — still reporting `observed`, still wrong. Past a bounded window with
no fresh evidence, the remote driver degrades its own cache to `assumed`
rather than let `observedAt`'s age be the only thing standing between a
caller and a stale claim nobody re-checked. This does not contradict the
paragraph above: `observedAt` still travels on the wire for a caller with its
own, possibly stricter, notion of "too old"; the driver's bound is a
backstop for callers who only look at `source`, which is most of them,
including this repo's own capability-gated resolution.

**That degrade is paired with a re-probe triggered by ordinary traffic, not
a schedule.** Every session operation the remote driver relays already
reaches the peer and gets a domain answer back — a create, a keypress, even
a guarded refusal. That answer is proof the peer is up and speaking the
protocol right now, and is used to opportunistically refresh the cached
capabilities when they are unseen or past the bound above, rather than
waiting for something to probe on a timer nobody is driving. A peer that
never receives an operation still degrades to `assumed` on the schedule
above; a peer under real traffic reconverges for free, off the round trips
that were happening anyway.

**A peer that restarted is read again, whatever the age of the cache (muster
#592).** The cache describes one process, and the peer says which process it is:
`startedAt` in its `GET /v1/health`, compared only for equality, never with a
clock of the reading machine. The driver asks when something suggests the
process may have changed: a run of failures ended; its event stream to the peer
reconnected, which is not a session operation and is the only sign there is
where there is a subscriber and no other traffic; or ordinary traffic reached
the peer more than five seconds after health was last read. None of these is
proof, because a network blip looks the same. A changed `startedAt` re-reads
the capabilities; an unchanged one costs that single health read. A check the
peer does not answer yet is retried three times, after 0.5, 1 and 2 seconds,
and then left to later traffic. There is still no periodic refresh: a peer with
no traffic and no subscriber is not asked. So each value learned this way is
reported with the time it was learned (`api-http.md` §3.1), and one not yet
read again is visibly old.

A driver must never silently emulate a capability it lacks.

> **Partly resolved (D3).** `source` now separates "nobody has told me" from
> "supports nothing". What remains is that the declaration is still synchronous
> and infallible, so a remote driver cannot *fetch* it in the course of
> answering — it can only report what it happens to have cached. See §14 D3.

### 4.4 Every driver declares a deadline

**`deadlineMs` is mandatory. A driver that can block without a bound is a
specification violation, not a slow driver.**

This was found empirically rather than reasoned about, and it is the sharpest
lesson the first two drivers taught: the interface is symmetric, but **the
hazard profile underneath it is not.**

A local driver talks to a subprocess. If that hangs it is rare, local, and
diagnosable. A remote driver talks to a machine that may be powered off,
firewalled, or — worst of all — *stopped mid-syscall*, which is neither alive
nor dead. Measured directly: a caller with no deadline, querying a peer that had
been SIGSTOPped, was **still blocked with no result after seven seconds** and
would have waited indefinitely.

Note carefully what did *not* save us there: no mainstream language's HTTP
client defaults to a finite timeout. The protection cannot come from the
runtime, and therefore has to come from the contract.

Earlier drafts described `unreachable` as an **outcome** while saying nothing
about how a caller ever *reaches* that outcome. An outcome nobody is obliged to
produce is not a guarantee — it is a hope. Hence:

- Every driver declares `deadlineMs` and honours it.
- Exceeding it produces `unreachable` with the elapsed time as evidence.
- A caller may supply a shorter deadline; never a longer one.

A tool server check (§4.3, api-http.md §3.1.5) composes deadlines the same way: the request's deadline —
the driver's own default when the caller names none, 3 seconds for a relayed check — bounds the whole
request; an opencode outbound probe runs on the driver's own 10-second context so its answer is cached
for the next ask, while the request waits no longer than 5 seconds and 90% of what its deadline leaves,
answering `timed-out` (not-known) for a server still pending. A timeout is never a `no`.

### 4.5 The Agent Client Protocol runtime (turns, permission requests, record and sandbox built)

**A session can be created, written to, interrupted and closed** (muster #892, #893, the `opencode`
profile). A create that names a `contextRef` is refused `unsupported`. **A create may name an
`effort`** (muster #956) as §2.1 has it for a level that is a model's own: with no `model` it is
`invalid`; a level that the read of the models says the model does not take is `unsupported`, both
before anything starts; and where that read has no entry for the model the level is carried, and a new
session that does not offer it refuses the create, leaving nothing. The driver declares what this build
does, from the profile's measured facts (`source: observed`, also before its start-up probe has
answered): a model is checked against the list the new session gives, before the create is answered.
The decision is ADR 805 (muster #805); this section says what the runtime is and what it may declare,
so that nothing built toward it promises more.

**Models** (muster #919). The protocol lists models only in what a new session gives, so after a start
of the service the driver opens one scratch session, keeps the list of its `model` option for
`GET /v1/runtimes`, and removes the session: its process, its folder and its record. It is started and
guarded as any session is, with a folder of its own, no tool and no prompt, and it is never listed or
announced. No agent is started for it where the guard or the binary cannot be used. A probe that fails
is tried again, at last every 10 minutes; a create or a resume that works tries it at once, and also
reads a list that is more than an hour old anew. The list is also read anew when it is half a day old;
after a read that worked, one that fails keeps the list and is made again after an hour, so the list is
older than a day only when the reads keep failing (muster #1003). The list is kept across a restart and served as
`stored` until a probe replaces it, for the same profile and binary only. It names no default, since
a working folder's configuration can choose another model, and its models are a hint: the create
is checked against its own session's list. Its `efforts` are each model's levels, read by choosing
each model once on the scratch session (muster #936).

**Permission requests** (muster #894). A request of the agent's is the session's prompt, of kind
`tool-permission`, and is answered with `respond`.

- `question` is the call's title, kind and raw input, the input's fields joined from the request and
  from what the agent told of the call, before or after it. Where the agent described nothing, it
  says so and names the call. Of a part longer than its bound (2,000 characters of a title, 32,000
  of an input) the middle is left out, and the question says so; the options stay.
- `options` are the agent's own names in its order, at most 20; nothing is `selected`.
- The `nonce` covers the agent's run, the request, the call, the options and the whole question, so
  it changes when the question does. A restart of the service does not change it, and a request that
  is pending over one can be answered.
- `choice` selects that option and needs the nonce; `cancel` answers `cancelled` and needs none. A
  nonce that does not match, a `choice` with no nonce or out of range, neither `choice` nor
  `cancel`, `text` and `choices` are `refused` with nothing written. The receipt of an answer that
  was written to the agent's input is `queued`: the protocol says nothing more of it.
- Several requests are shown one at a time, the oldest first. The service answers none on its own,
  except `cancelled` for an interrupt or a close.

**The sandbox** (muster #896, ADR 805 § 7). A create may carry `sandbox` (§2.1); without one the session
is not confined. The profile is around the process that holds the agent's pipes, so the agent and all it
starts are inside it, at every start of the agent. Besides the create's own paths, a session writes its
working folder, its home and the folder of the guard's receipt, and reads the system's program folders,
the agent's install, the folders this machine puts on its `PATH`, its copy of the guard and its own
credential. The guard, the journal and the keeper's socket are outside every grant that can change them.
A create is refused `invalid`, before anything of the session exists, when a folder it names is or holds
a home, holds or lies in the service's state directory (which holds every session's guard, journal and
home), reaches the service's own configuration or binary, or could be written and holds the operator's
guard or the agent's install. Before the agent is started again, every folder must still resolve to
itself, else the session reads `dead` with the reason: a link a tool put in a folder's place does not
choose the next grants. A path inside a folder the session may write is not granted by itself: the
folder grants it, and `state.sandbox` lists the folder. So no grant sits at a path the session can move
between that check and the start.

**On Linux the `opencode` profile's network can only be `open`**, and `closed` is refused
`unsupported`: its protocol mode starts a server on loopback and calls it itself, and the Linux closed
posture (§2.1) refuses every connection, loopback included. The `deepseek` profile opens no listener of
its own, so a `deepseek`-only runtime keeps `closed` on Linux. On macOS both postures are declared.

**Turns.**

- A session holds one prompt. A send while a turn runs, or while the agent asks for permission, is
  `refused` as one that clears by itself, so the service holds it (`deferred`, §2.4) and writes it
  after the turn. A send that was wholly written to the agent is `queued`: the protocol confirms
  nothing before the turn's answer (`confirmsDelivery` false). While the agent is being started or
  reached the send is not ready and is held too; to a session that reads `dead` it is `refused`.
- A message the session's journal does not show within 5 seconds, or one written while the connection
  to the agent's keeper broke, is `unknown`. The connection is given up and made again before any
  other message is taken, so the line is then in the journal or never will be (ADR 890 § 7).
- A message that opens as one of the agent's commands (for `opencode`, `/`) is `refused` unless the
  caller holds `human-relay`, and a create's `prompt` that does so is `invalid` unless the service
  found the create to be a person's own turn, by the rules it uses for `input` (muster #983).
- `state` is read from the protocol: `working` while a prompt is unanswered, `waiting_input` while a
  permission request is, else `idle`.
- `lastTurn` is `failed` for a turn that reached a limit, was refused by the model or ended in an
  error, `interrupted` for one that was cancelled or whose agent stopped, and `refused` for a turn
  that ended with `end_turn` and no reply from the agent (muster #819), which is how a prompt the
  guard refuses comes back. The agent's own error text is never repeated.
- `interrupt` cancels the turn, answers its open permission requests `cancelled`, and waits for the
  turn to end. One that has not ended within 10 seconds gets its agent stopped and started again, and
  the answer's `note` says so. A connection that breaks meanwhile is made again and the turn is
  cancelled again on it; where that has not happened within the time, the `note` says that it is not
  known whether the turn ended. An interrupt while the agent is not reached writes nothing and is a
  retryable `unreachable`.
- `usage` carries `context`, the size of the newest request, and no sums.
- The service's messaging tool (muster #639) is given at every start of an agent that takes a tool
  server over HTTP, and approved in every permission mode. The protocol never says that it connected,
  so `messagingTool` is `{"available": false}` with a reason saying so until the agent has called one
  of its tools.

**The record and the turns are read from the session's own journal** (muster #895, ADR 805 § 3),
what this service and the agent said to each other. So they read the same before and after a restart
of the service, and after a resume in which the agent sends the whole conversation again, which is
not served a second time. The record holds what the service sent (an agent's echo of it is ignored),
the agent's messages and thoughts, its plans as text, its tool calls with their last state, and a
`system` entry for a turn that reached a limit, was refused, failed or was cut. `turns` is the
agent's messages only. It has no images, summaries or sub-tasks. **A message of the agent's appears
once it is whole**: the protocol does not say when one ends, so it is there when a tool call, a plan
or the end of the turn follows. The journal is bounded: what it has dropped is gone, the record then
starts with a `system` entry that says so, and a cursor with dropped records after it is refused
`conflict`. `conversation` is the agent's own session id.

**After a restart, or when an agent ends.** A live agent is taken over, and a turn it was running
finishes and is reported. An agent that has ended, or cannot be spoken to as it is, is replaced: a new
one takes the session up (`session/resume`, else `session/load`) and proves its guard again, under the
same id. No prompt is ever sent a second time; the turn that was open is `interrupted`. After three
starts in a row that did not serve, or where the agent can do neither, the session reads `dead` and
says why. A session created with caller-supplied `env` reads `unknown` once the service has lost the
values, until its caller revives it (`POST …/revive`) or closes it. A session made by the build that
could not send (#892) is taken over while its agent runs, and cannot be started again.

One driver, `acp`, drives an agent that speaks the Agent Client Protocol over its standard input and
output. Further agents come in through it rather than through a driver each, except where an agent's
own interface is much richer. **Each agent the operator configures is one runtime row** with its own
declaration, and each needs a **profile** in the driver, written from measurement: how its guard is
attached and verified, what its environment and home need, which version range was measured. A
create names a runtime, never a command, and an agent with no profile cannot be configured.

This build has two profiles: `opencode` (the opencode runtime's own ACP mode, versions 1.19.6 up to
1.20.0) and `deepseek` (DeepSeek Harness `0.3.0-rc.5`, muster #819). The `deepseek` profile gives each
session its own `DSH_HOME` and `DSH_AGENTS_HOME`; writes its `acp` profile fresh before every start,
disabling the two upload plugins (`session-log-deepseek`, `plugin-package-inventory-deepseek`),
`tool-workflow` and `permission`, so no captured model request carries `dsh_session_log`,
`dsh_plugin_packages` or `tool_workflow`; pins `sandbox/mode` and `approval/policy` from the create's
permission mode; writes the service's persona and messaging guidance as `AGENTS.md`; needs the guard's
package named by the runtime entry's `guard.service` and required by the profile's `acp` row `inject`;
and keeps the guard package and the agent's home outside the session's writable folders. `sandbox`
stays around the agent, whose own sandbox limits writes only. `DSH_PERMISSION_MODE` is reserved and
refused in a session's environment. Before a resume, the newest log in the session's home is read and
a recorded `sandbox/mode` or `approval/policy` that differs from the launch settings refuses the
restart `unsupported`, because those events outrank the launch settings; a log that cannot be read is
refused the same way. A prompt the guard refuses ends with no reply and reads `lastTurn.outcome:
"refused"`. The profile has been exercised in the hermetic suite with a scripted model only.

**An agent qualifies only if every tool call can be refused before it runs, and a guard that does
not answer means refusal.** The protocol has no hook of its own and its permission request is not
one. The driver proves at every start, before the first prompt, that the guard loaded; a start that
cannot prove it is refused `unsupported`, never retried without it, and no session on this driver
runs unguarded.

**What such a runtime may declare.** A profile states the most its agent may declare, and the
agent's own `initialize` answer can only lower that:

- `observesState` true: every status is read from the protocol or the process's exit, never inferred.
  `quota_blocked` and `stalled` are not produced (`observesStall` false).
- `deliversRawKeys`, `observesControlChannel`, `reportsRuntimeSurface`, `isolatesConfiguration`,
  `confirmsDelivery`, `relaunches`, `supportsAgentSpec` false. `composerDigest`, `discard`, `keys`
  and `rename` do not exist on it.
- `isolatesEnvironment` true: one process and one home per session, with a built environment.
- `createPermissionModes` `default`, `auto`, `bypass`, of which the last two start the same session:
  nothing asks a person and the guard still judges. `observesPermissionMode` true,
  `permissionModeChange` `{live: false}`.
- `respond` `{kinds: ["tool-permission"], unclassified: false}`.
- `supportsResume` and `revives` only where the agent can resume or load a session.
- `validatesModel`, `supportsPin` and `switch` only for what the agent lists as config options.
- `readsTurns`, `readsRecord`, `reportsConversation` true, from the driver's own record of what
  passed over the protocol, since an agent need not replay.
- `reportsContext` true where the agent reports context size; `reportsUsage` false unless the
  profile names a source that counts every request, because the figures are sums (§2.3). With
  `reportsUsage` false, `usage` carries `context` and omits the sums, which are optional on
  the wire (#891).
- `sandbox` as for any runtime: only where the agent was measured to start under the policy. The
  measurement is its version report through the same launcher, under the narrowest network declared. An
  agent that did not answer it has `sandbox` absent with the reason in `sandboxUnavailable`, and a create
  that needs confinement is refused with it. `network` is `open` only on Linux; no `packageCache` mode.

**A running session is switched** (muster #936, on Linux and macOS) to a model the runtime lists, and
to an effort level where the agent lists an option of category `thought_level`: a setting of the
protocol, confirmed by the agent's answer, not made under a turn, and set again at every start of the
session's agent, which comes back on its own default (measured). Such a value is data and is never
typed, so the plain-token rule of a typed switch does not apply and a `provider/model` id is a value.
The driver also reports a session's environment by name, and the runtime's row the provider keys its
sessions are given.

### 4.6 The Codex runtime (create, agent definitions, turns, approvals, usage, record, resume and close built)

**A session can be created, written to, interrupted and closed** (muster #902, #903, on Linux and macOS). After a
restart of the service a session whose server still runs goes on, and so does its turn. **One whose
server has ended is started again with its conversation** (muster #929), whether the service was up or
not: the turn that was cut reads `interrupted` and is not sent again. While it has no server, or its guard is
not proved yet, it reads `unknown` with the reason and a send is refused `session-not-ready`; it is tried
again by itself, later each time. It reads `dead` only when it can never go on: its conversation or its
context is gone. A session created with `env` waits for a revive after a restart of the service
(§2.1).

**In permission mode `default`, also what a create without a mode gets, a person is asked** (muster #904)
before a command, a file change and the call of a tool server; only the service's own messaging tool needs
no answer. The session reads `waiting_input` with a prompt of kind `tool-permission`, and
the options are `Refuse` and `Allow`, in that order (muster #937). Nothing is highlighted, so `respond` needs a `choice` or `cancel`.
**A `choice` needs the `nonce`**, which covers the whole text: the options are the same on every request. An answer to
another request or another text than the one shown now is refused and nothing is sent. **What is not shown in full
cannot be allowed**: the only option is then `Refuse`, and the question says why. So choice 1 always refuses, and
choice 2 allows, or is refused as an answer where nothing can be allowed. The text can change while the request is
open, and then the nonce does too. `cancel` needs no nonce; it refuses, and ends the turn if a command or a file
change was asked about. Several requests are shown one at a
time, the oldest first, also a sub-agent's, and one stays open over a restart of the service. It ends with
its server: a session that comes back asks nothing until its agent does. One that was lost with a part of the
session's journal is not shown again; the state's `evidence` then says that this may have happened, on `working`,
on `idle` and on `quota_blocked`, until a turn starts or an interrupt is answered. A send
while a request waits is `deferred`, and an interrupt withdraws what was asked, a sub-agent's too. Whatever would allow more than the
one call shown is refused at once by the driver, and so is a question of the agent to its user.

**Usage and the plan's limits are reported** (muster #905). `usage` grows with each request, sub-agents included,
`lastTurn` is what the last turn added, and the figure is kept when the session closes. `context` is the size of the
newest request. Each account's row has the plan's windows with their reset times, the newest any session of the
account was told. **`quota_blocked` means that a usage limit refused the session's last request** and none was answered
since. `quota` has the reset time where Codex names one. The block is the account's: its other sessions carry it as
`quota`, keep their own status, and it ends when any of them is answered. A limit of one model holds up only the
session it refused. No session moves to another account.

**The record and the turns are read from the session's own journal** (muster #931), what this service and
the server said to each other. So they read the same before and after a restart of the service, and a cursor holds over
one. The journal is bounded: what it has dropped is gone from the record, `hasOlder` is then false at the oldest entry kept,
and a cursor with dropped records after it is refused `conflict`. A message this service delivered names its sender
only while the journal has exactly the text that was sent: a message with a value that is masked there reads
`unknown`. `session.record` comes at most every 250 ms for one session. `conversation` is the thread's id,
`captured` from the start. What a page holds is in api-http.md §3.2.

The driver declares what this build does. Where the package, the guard or the sandbox
is missing the runtime's row reads `unavailable` with that reason, and so it does on a macOS that cannot
show the end of a session (#906).
The decision is ADR 901 (muster #901); this section says what the runtime is and what it may
declare, so that nothing built toward it promises more.

One driver, `codex`, drives Codex over its app-server on standard input and output. **Each session has
its own server and its own signed-in home, a seat**, held from create to close. A person signs a seat in with a
device code and Codex renews it; the service never reads the sign-in. A create takes a seat of the account it
names with `account`, or of the runtime's default account (muster #921), and the session and its closed record
report that account. With no free seat of it the create is refused `conflict` with reason `no-free-seat`; with
no working sign-in of it, `sign-in-required`; no other account's seat is taken. An id the machine does not hold
is refused `invalid`, `account-unknown`. A send is refused `sign-in-required` too, and nothing is written, when
the last turn failed for the sign-in and Codex then names no account, or another one. A session never moves to
another account. It moves to another free seat **of its own account** for two reasons only: its seat has lost
its sign-in, or it was not shown that all it started there has ended, which on Linux takes a killed
keeper. For the first it moves once, and again only after a person has signed in a seat of the account. For the
second it moves at most once until the machine starts again (ADR 901 §1).

**No session starts without an enforced `sandbox`** (§2.1), because an unconfined one would reach the
sign-in of every seat. A create that has none, after its `posture` and the machine's create policy are
applied, is refused `unsupported` before a seat is taken, and so is every create on a host that cannot
enforce one. A session's tools can read the sign-in of their own seat, which no profile here prevents:
accepted by the owner on 2026-12-26, on the condition that the sandbox is enforced. `closed` is refused
`unsupported`, and a grant that reaches the service's state directory, or would let the session write
its guard or the server package, is refused `invalid`.

**No prompt is written before the guard is proved on that thread**, at every create and every resume.
A create that cannot prove it is refused `unsupported`, never retried without it; a resume that cannot
leaves the session `unknown`.

**A create may carry an agent definition** (`agentSpec`, §2.1, muster #910). It is given to the model as
developer instructions, in front of the text of a `contextRef`, and the session reports its name. The text is
kept with the session and sent again unchanged on every start, so the knowledge index is read at the create and
not on a resume. The index must be, once its links are followed, a file the session itself may read. A definition
changes neither the guard nor the sandbox: `access` `allow` is refused `unsupported`, also when the machine's policy
sets it, and so is `ask` unless the machine's policy gives the session a sandbox. `agent` is refused
`unsupported`: the runtime has no agents a name could point to.

**The operator's own rules reach every session** (`codex.instructions`, muster #1037). The absolute paths are
fixed at start; the files are read on every create and their text is joined into the one developer text, in front
of the definition and the `contextRef`, kept with the session and sent again as it was on every start. A file
that cannot be used refuses the create `unsupported`, naming the file and never its content. The rules, the
definition with its memory index and the `contextRef` are one message, so their limits are stated together and
the whole is bounded. `muster doctor` (`runtime.codex.instructions`) names a file that cannot be used. This is
the codex form of `opencode.instructions` (muster #504); the other runtimes are unchanged.

**The tool server check answers availability only** (muster #1040). A create this build would refuse
before a process starts (the definition's access rule, the sandbox request, an unknown permission mode)
refuses the check too; otherwise each named server is judged `not-configured`, `outside-selector`, or
available, with reachability always `not-known` and `runtime-cannot-tell` when availability is `yes`,
`not-available` when it is `no`, and the same reason when availability is `not-known`. Codex makes no
start-less probe of its servers, and its per-server rules — a
credential of eight bytes or more, a program inside a folder the session may use — need the session's
folders, which the check does not carry. The check starts nothing and measures no host: it never calls
`checkSandbox`, `mustConfine` or `lookAtHost`.

**What the runtime may declare:**

- `observesState` true, `quota_blocked` included; `observesStall` false.
- `confirmsDelivery` true: a send is `submitted` when its own id comes back on a user message, and not
  when Codex answers the call, which it also does for a message it then loses. A send while a turn runs
  steers that turn. One the turn has not read within the bound is `queued`; if the turn ends without
  reading it, the driver writes it once more, with the same id. It is never written a third time, and
  not a second time either when the journal does not prove that the first was lost: that is `unknown`.
  One that starts a turn the guard ends is `refused`. One while an approval is pending is `deferred`
  (§2.4).
- `interrupt` means that the session stops working (muster #945). It ends the turn that runs and the turn of every
  sub-agent, at any depth, also when only sub-agents work, and then the commands those turns started. It says of any
  command it could not confirm ended. A command an earlier turn of the session's own thread left running is not
  touched. **A sub-agent that could not be confirmed stopped is not a success:** the call fails `unreachable`,
  retryable, and says whether the session's own turn was stopped.
- While only a sub-agent works, the session reads `working`, and a send starts a turn of its own.
- `deliversRawKeys`, `observesControlChannel`, `reportsRuntimeSurface`, `isolatesConfiguration`,
  `deliversNextTurn`, `relaunches` false. `composerDigest`, `discard`, `keys` and
  `rename` do not exist on it.
- `supportsAgentSpec` and `reportsAgent` true; `agentSpecParts` `commands` and `mcpServers` true, `plugins` false.
- `isolatesEnvironment` true. `HOME`, `CODEX_*`, `TMPDIR`, `OPENAI_*` and the variables a shell or the
  loader reads before a program runs are reserved: a create that sets one is refused `invalid`.
- `createPermissionModes` `default`, `auto`, `bypass`, of which the last two start the same session.
  `observesPermissionMode` true, `permissionModeChange` `{live: false}`.
- `respond` `{kinds: ["tool-permission"], unclassified: false}`.
- `supportsResume` and `revives` true with a state directory; without one the runtime is unavailable.
- `validatesModel`, `supportsPin` and `switch` for model and effort. A switch is `queued`: it goes with the next
  turn and never changes the running one. A model and an effort that do not go together are refused.
- `readsTurns`, `readsRecord`, `reportsConversation`, `reportsUsage`, `reportsContext` true.
- `sandbox` with `network` `open` only; absent, with `sandboxUnavailable`, where the host cannot enforce
  it, and then no session starts.

---

## 5. Design rules

These are stated as rules because each one was learned by violating it.

### 5.1 Express questions, not mechanisms

The interface says `state()`, never `readScreen()`; `send()`, never
`typeKeys()`. Mechanism-shaped interfaces bind every future driver to the first
driver's substrate.

### 5.2 Uncertainty travels

If a driver cannot determine something, that must survive all the way to the
caller. An interface that forces a boolean where the truth is a guess produces
confident wrong answers, which are worse than admitted ignorance.

### 5.3 Context by reference, never by argv

Session context is passed as a path (`contextRef`), never inlined into a
command line.

Rationale, generally applicable: process command lines are a shared namespace.
Anything that matches processes by name — a cleanup command, a monitoring
script, an agent tidying up after itself — can match a session whose argv
merely *contains* the string it was hunting for, and terminate it. Passing
context by file removes the session from that namespace entirely.

**What honouring it means.** The file's text becomes *system context* for the
whole session — standing instructions the agent has from its first turn, not a
turn a person typed. A driver that cannot give a file that meaning refuses
`unsupported` rather than drop it (§2.1). Each driver does it with what its
substrate offers:

- The terminal driver hands the path to the agent's own command line as an
  appended system prompt file; the agent reads it.
- The opencode driver (muster #371) reads the file itself, at create, and sends
  its text as the runtime's `system` field on **every** prompt it sends the
  session — the create's opening prompt and each later `send`. It has to be every
  one: the runtime applies `system` to the single prompt that carries it, so a
  follow-up sent without it would run without the context. The user part carries
  only the prompt's own text. The path must be absolute and name a regular,
  readable UTF-8 file of at most 1 MiB; anything else is refused `invalid` before
  a process is started. The session record keeps the **path**, never the text, so
  a restart reads the file again; if the file has gone by then the session is
  listed `unknown` with that reason instead of being relaunched without its
  context.

### 5.4 Require consensus before destruction

Before any destructive operation, a driver must confirm that the session at an
address is the session the caller meant — by corroborating at least one
independent attribute (working directory, start time, name). Matching an address
alone is not identification.

**The rule does not rest on a service-made id being reused.** A service-made id
is never given to another session (§2.2, **accepted, not built: #870**), so it is
not reuse the
rule guards against: it guards against a **stale belief**. The caller's sighting
of the session is separated from the destroy by time and, when the session is on
another machine, by a round trip; the session it saw may have ended in between,
and the handle the driver would act on — the substrate name, which *is* reused —
may since belong to a different session. `startedAt` is what ties the destroy to
the session the caller actually observed, reused id or not.

**The operand this rule needs is `Request.Expect.StartedAt` (§2.6).** A caller
quotes the start time it observed; the driver compares the live session against
that, and refuses on mismatch. This closes the window between the *caller's*
observation and the destroy — the long one, the one a human is standing inside
of, and the one that contains a round trip when the session is on another
machine.

A caller may omit it, and then a driver falls back to comparing against its own
last sighting. That is strictly weaker: it proves only that nothing changed
since the *driver* looked. A driver applying the weak check must say so when it
refuses.

**The destroy itself names what was checked.** An address that can come to mean
another session between the check and the act does not satisfy this section: the
terminal runtime kills by the multiplexer's own id for the session it checked,
on that session's server (muster #856, #863).

A proxy forwards the expectation and corroborates nothing itself. Checking on
the relaying machine would compare against something a third party believes,
which puts one more layer between the caller's observation and the destroy —
the opposite of what this section asks for. This was open defect D2; see
Appendix A, F16.

### 5.5 State and events, never polling

Federated callers may be many network round-trips away. An API that requires
polling to stay current becomes unusable at exactly the distance federation is
for. State is readable on demand; changes are pushed.

**A subscription filter can name sessions, not only describe them.** On a
substrate that charges one connection per watched session, granularity is a
cost parameter rather than a convenience: a caller that can only say
"everything under this directory" makes a driver attach to every match, while a
caller that can name what it means attaches to one.

Selectors narrow and compose with AND, matching the rule plural reads already
follow, so a caller does not carry two conventions.

**A substrate that cannot push for every session may read, narrowly.** A driver
whose push channel costs one connection per watched session bounds how many it
opens, and a session past that bound has no notification of its own: a change in
it reaches the feed only when some unrelated notification happens to wake a read
(muster #533 — a running session's transitions absent from the feed for about
nine minutes while a direct read showed each). The rule is that every change to a
published state is emitted when it is detected, so such a driver follows up on
the sessions it cannot hear. Two follow-ups exist and neither is a poll of the
fleet: a bounded set of reads armed by a session that is not yet settled, and a
backstop pass that runs only while some watched session has no push channel and
only after an interval in which no pass ran at all. Neither is armed when every
session is covered, a pass of any origin resets the backstop, and both read
through the same listing every other trigger does, so there is one classifier.
The cost of the backstop is a state change in an uncovered session being
published up to one interval late, instead of unboundedly late.

Naming a session by a **name** inherits the reuse a name has — a subscription to
a name that dies and is recreated will carry events for the new session. (A
service-made **id** is never given to another session, §2.2 — **accepted, not
built: #870** — so a subscription that names an id does not change subject.) The
name case is safe only because the
discontinuity is **announced**: the subscriber sees `session.closed` then
`session.created` and can tell. A stream that silently swapped subjects would be
§7.3's silent gap in another costume. This was open defect D4; see Appendix A, F22.

### 5.6 Degrade, never emulate

A driver that cannot observe state reports `inferred` or `unknown`. It does not
manufacture a plausible `observed`. Emulation makes capability differences
invisible at precisely the layer built to expose them.

### 5.7 Absence and failure are different answers

**A failed read must never render as an empty result.**

"There are no sessions on that machine" and "I could not reach that machine to
ask" are different facts with opposite implications, and they are trivially
easy to collapse into the same empty list — at which point every caller
downstream draws a confident conclusion from a failure.

This is the general form of the `unknown` status in §2.3, and it governs every
plural response in this API. It is why §9 forbids returning a bare array from
any operation that spans machines: there is nowhere in a bare array to say
*"and one source didn't answer."*

**This rule applies inside a driver, not only across machines.** The wording
above is about sources and envelopes, but the same collapse is available
between a driver and a single session, and it manufactures the same confident
wrong answer. A driver must distinguish **"I read this and could not tell"**
from **"I failed to read this."** Both may surface as `unknown`, but they must
not carry the same `evidence` — that field is the only place the difference can
survive (§2.3).

The general form, worth stating once: *a component that cannot report its own
failure to observe will report its ignorance as the world's.*

> How this was found — a driver that could read nothing returned a complete,
> error-free view of 22 sessions and passed its entire test suite:
> Appendix A, F5.

> Found a second time on a structurally different substrate — muster
> issue #55: the second local driver's status endpoint omits an idle session
> from its response map entirely, and a network failure or a rejected
> credential renders as the exact same empty-looking absence at the HTTP
> layer. `internal/drivers/opencode`'s reads therefore only ever call the
> classifier that turns "present in the map" into busy/retry when the read is
> known to have succeeded; a failed read returns a Go error and is never
> handed to it. See `internal/drivers/opencode/state.go` and `ops.go`'s
> `State`/`List`.

### 5.8 Report facts about content, never content the session produced

> **Narrowed once, by one ruling (muster #258, 2026-10-04).** The owner ruled
> that a caller holding the credential `input`/`respond` already require may
> read **what the session's own agent wrote — its assistant turns — and
> nothing else**, through `GET …/{id}/turns` (api-http.md §3.3). Everything
> below still holds for every other class of session content: tool calls and
> results, file contents, the messages sent in by a human or another session,
> system and hook output, reasoning, and the screen. The exception is bounded
> by provenance and by an allow-list at the point the record is read, not by
> sensitivity, and it adds no result field, slot or status: a turn is what the
> agent said, and whether the session finished is still what the runtime
> reports about itself. The premises below were not outweighed; the thing they
> were applied to was narrowed. Full argument and what it costs:
> `docs/adr/258-assistant-turns-read.md`. The route is implemented per driver
> (`driver.TurnReader`): the terminal runtime, `opencode` (muster #369), `codex` (#931) and `acp` do, each
> enforcing the allow-list at the point it reads its own record, and a driver that
> does not answers `unsupported` (§5.6). A cut turn's `rest` continuation (#1019,
> `docs/adr/1019-continuing-a-cut-turn.md`) is the same read and the same allow-list,
> just the next bounded chunk of one already-returned turn; it adds no new content
> class or grant.
>
> **Narrowed again, on its own route (muster #441, 2026-11-11).** The owner ruled
> that a session's **full record** may be read through `GET …/{id}/record`
> (api-http.md §3.2, §2.16 above) — both sides of the conversation and, as the
> kinds are added, tool calls and results, reasoning, sub-task entries and images —
> under a **`record` grant** that nothing implies and nobody holds by default (the
> terminal runtime carries every kind since muster #442, with images by reference). The
> boundary above still binds `turns` unchanged and stays on `send`; the record route
> has its own boundary, drawn by each runtime's reader, its own `content-read` audit
> event, and an operator switch that refuses it wholesale. Same reasoning as the note
> above: the premises were not outweighed, the thing they were applied to was
> narrowed again, behind a stronger lock. Full argument and what it costs:
> `docs/adr/441-a-sessions-full-record-is-read-under-its-own-grant.md`.

**The boundary this API draws around content is provenance, not
sensitivity.** A field may carry the runtime's own words about itself —
`ControlChannel.reason`, `TurnEnd.reason`, `QuotaBlock.resetHint` all do this
today, and none of them is a violation of this rule. What this API never
does, and what muster #82 asked it to reconsider, is report content the
**session** produced — the text an agent read, decided, or wrote for a
reader, as opposed to the runtime's own structured account of its own
condition.

This is not a new decision; it is three independent ones, restated as one
rule so a fourth proposal is answered by derivation rather than
re-litigated from nothing:

- **`screenDigest` (§2.3) is a fingerprint, never the text it was taken
  from.** A read that returned pane content would make every listing a
  transcript leak (`docs/spec/api-http.md` §4, the `keys` route).
- **`environment.names` carries variable names and never values**
  (`docs/spec/api-http.md`, the `environment` route) — the same instinct
  applied to a different kind of content.
- **§2.9's `ConversationRef` names a transcript record without ever opening
  it.** The record it names is one the *runtime* wrote unasked, which is
  exactly why §2.9 calls it "an independent witness... the first source in
  this model that is not an echo." That provenance is what makes naming it
  safe, and it is also what a session's own *result* does not have: a result
  is written by the agent, on purpose, for whoever reads it back — the
  forgeable class §2.3's `ControlChannel.reason` note (muster #69)
  already warned about, twice measured: a supervisor grepping panes for a
  disconnection notice classified *itself* as disconnected because its own
  tool output contained the string it was searching for, and a prompt
  classifier was once fooled into reading "No auth bypass" — typed by the
  agent into its own prompt — as the runtime's own account of the decision.

A "result" a caller wants back from a dispatched session is definitionally
session-authored. It does not become the runtime's own account of itself by
being written to a field or a slot instead of a screen, so this API does not
carry one — and the assistant-turns route above is not one: it returns turns,
not a result, and a reader decides what a turn means. See `docs/adr/82-session-result-belongs-above-this-layer.md` for
the alternatives this ruled out and why.

**`SessionState.turns` (§2.3, muster #111) was measured against this
rule before being added, not after.** It is a count of runtime-written
turn-boundary markers in the same unprompted record §2.9's `ConversationRef`
already names — provenance identical to a field this rule already permits —
and it carries strictly less information than `screenDigest`, which is
already in this block. It answers *whether* the session ran, never *what* it
produced, so it does not reopen muster #107's ruling (kept: this section
stays a derived §5 rule, and a reopening must name which of this section's
three underlying premises it is challenging) — this addition challenges none
of them. Full argument:
`docs/adr/111-turns-is-a-liveness-fact-not-a-result-channel.md`.

---

## 6. Authorization

Where a session runs is no longer a physical constraint, so it must become an
explicit one.

A single-machine fleet has an accidental safety property: a supervisor can only
destroy sessions on its own host, because it has no way to reach any other.
Federation removes that property. It has to be rebuilt deliberately rather than
mourned.

**Requirements:**

1. **Bind narrowly.** Default to loopback. Exposure beyond it is explicit
   configuration, never a side effect of enabling federation.
2. **Authenticate peers.** No unauthenticated network surface, ever. A service
   that can start processes and read files is a remote-execution surface
   regardless of intent.
3. **Separate read from destroy.** Peer authorization is per-verb. `list` and
   `state` from a peer may be permitted by default; `close`, `interrupt` and
   `create` are opt-in per peer.
4. **Log every remote-originated mutation** — actor, verb, target, outcome.
   This is the audit trail that replaces "it could only ever have been me."

**Caller authority is a parameter of every operation (§2.6, §3).** Requirement
3 above and §13's "proxying does not launder authorization" are enforceable
because the authority cannot be omitted: a driver does not compile without it,
and under one shared token a proxy that holds no credential of its own has
nothing to substitute. This was open defect D1; how it failed before, and what
proving the fix required, is Appendix A, F14.

**Authorization is per principal, per verb.** Each caller — peer or client —
presents its own credential and holds a set of grants: `read`, and one per
mutating verb, plus `relay` for having a mutation forwarded to a peer on its
behalf. Grants default to none, because requirement 3's default is denied.

That granularity is what requirement 3 asked for and a shared secret could not
express: "may watch my sessions" and "may kill my sessions" are exactly the
distinction an operator wants when opening a machine to a peer at all, and one
mutate bit forces them together. `relay` keeps §14 D6's host/client split, now
per caller rather than per service.

**Requirement 4 becomes implementable at the same moment.** An audit trail
wants an actor, and the best a shared token can name is an address — which
answers *where from* and never *who*. With principals the actor is a name, and
a relayed request names both the original asker and the machine that relayed
it, because a line reading "the peer did it" cannot answer who asked the peer.

**How a proxied request presents authority, revised.** §13 first required the
original caller's authority to reach the peer. Under one shared secret that was
literal — forward the caller's credential, and the peer accepts it because it
is the peer's credential too. Per-peer credentials remove that coincidence: a
caller's token means nothing on another machine.

So a proxied request carries authority in two parts. The relaying machine
authenticates as **itself**, with the credential it holds on that peer, and
that is what the peer authorizes. The original principal travels **as an
assertion**, which the peer records. The peer trusts that assertion exactly as
far as it trusts the relay, which is the honest bound: a relay can never obtain
more than it was granted, whatever principal it names, and what the assertion
buys is the audit trail requirement 4 asks for. See Appendix A, F27.

---

## 7. Resolved decisions

### 7.1 Addressing is `(machine, id)`

No fleet-wide identifier. A session is addressed by the machine that runs it
plus an id scoped to that machine. `name` is a human label — unique per machine
by convention, never an identifier, never used for routing.

*Rationale:* a fleet-wide id would need an allocator, and an allocator is a
single point of failure for the one operation that must keep working when a
peer is unreachable. `(machine, id)` needs no coordination at all.

### 7.1a A configured default runtime resolves a bare id, existence first

`(machine, id)` is complete only while a machine runs one runtime. The moment
it runs two, a bare id is ambiguous between them and needs a third
coordinate — `runtime` (api-http.md §3.3) — that no caller anywhere sends,
because until a second local driver exists nothing has ever required it
(muster issue #60).

**⚖ Ruling:** a machine may configure a **default runtime**, an
operator-edited, machine-local setting (`cmd/muster/config.go`'s
`defaultRuntime`, beside `peers` and `trustRoots`) that keeps bare-id
addressing working for every caller that has never had to name one. Absent
means the older behaviour: bare-id addressing among more than one local
runtime is refused rather than guessed.

A default is a quiet way to reach the wrong runtime, not merely a way to
fail, so three guardrails govern it:

1. **A default naming an unregistered runtime fails at startup**, never on
   the first request that needs it. Otherwise a typo becomes a fleet-wide
   `not_found` indistinguishable from every session having vanished. A
   runtime the operator enabled whose driver is merely late — its version
   check did not answer in time and is being retried — is accepted as a
   default: refusing it would make a slow check at startup fatal to the whole
   service. One that needs somebody's hands (not installed, not executable) is
   refused like a typo.
2. **Resolving via the default is visible in the response**, not only in a
   log. A caller that named its own runtime and a caller that received the
   default are in different epistemic positions, and §5.7 already forbids
   rendering those alike.
3. **Existence first, default as tiebreak.** A bare id is resolved by asking
   every registered local driver whether it has ever had that id — before
   the default is ever consulted:
   - exactly one driver affirms it → that driver, regardless of what the
     default names. A default must never steer an id that plainly belongs
     to another runtime into a false `not_found` — the sharpest form of the
     absence/failure confusion §5.7 forbids, applied to routing instead of a
     single read.
   - more than one driver affirms it → refused, naming every runtime that
     claims the id. §5.4 already requires consensus before acting on an
     address; two runtimes claiming the same one is exactly that case,
     and it is surfaced rather than silently resolved by the default.
   - the check cannot be completed for every driver (one errors for a
     reason other than "never had this id") and nothing else affirms the id
     → refused rather than guessed, for the same reason as the case above:
     an unreachable driver might be the one that actually holds it. An
     enabled runtime that has no driver yet but is being retried (muster
     #297) is in this set by construction — it cannot be asked.
   - every driver affirmatively confirms absence → a genuine miss, the same
     shape `create`'s own ambiguous case has (there is equally nothing to
     route TO) — only here does the configured default apply.

   `create` has no existing id to check and reaches the genuine-miss
   handling directly: an ambiguous `create` with no `runtime` hint resolves
   to the configured default, or is refused absent one.

**Federation is unaffected.** A proxied request to a peer machine never
reaches this resolution at all — the peer resolves its own runtimes locally
and this service does not recurse into asking it to disambiguate (§13.1).
The default is machine-local in the sharpest sense: applying THIS machine's
default to an id addressed at a peer would make one bare id mean different
sessions depending on which machine answered it, exactly the fork this
section's `(machine, id)` addressing exists to prevent. What the caller
*named* is a different matter: a `runtime` it supplied is the caller's own word,
not this machine's guess, and travels to the peer as `Request.runtimeHint`
(§2.6), where the peer's resolution may use it (muster #461).

### 7.2 Peers are statically configured

No announcement, no discovery protocol, no broadcast.

*Rationale:* automatic discovery means a machine can join the fleet without
anyone deciding it should — an anti-feature for something that starts
processes. For a fleet of a handful of machines, the configuration cost is
negligible and the audit trail is worth more than the convenience.

**Peer addresses are operator-verified, never inherited from a machine's own
idea of its name.** A hostname can resolve to different addresses depending on
who is asking — split-horizon DNS, overlay networks, and multi-homed hosts all
produce this, and it was observed on the first two machines this ran on. A peer
entry that stores a bare hostname and trusts the peer's self-resolution will
misconfigure silently, and present as an unreachable peer that pings fine.
Configuration stores an address the *operator* has confirmed reachable **from
the machine that will be doing the reaching**.

### 7.3 Events carry a cursor and an epoch

Each service instance assigns events a monotonic cursor and stamps them with an
**epoch** identifying the instance. A subscriber reconnects with its last
cursor. If the cursor is older than the retained buffer, or the epoch has
changed (the service restarted), the service returns `resync_required` and the
subscriber refetches state.

*Rationale:* the alternative — silently resuming from the oldest available
event — produces a subscriber that believes it has a complete history and does
not. Announced gaps are recoverable; silent gaps are not.

Two rules follow, both normative:

**Cursor and epoch are assigned by the service, never by a driver.** A driver
has access to neither, and two drivers under one service must not mint
competing sequences. A driver leaves them unset; the service stamps them on the
way out.

**The baseline snapshot is taken before `subscribe` returns.** If a
subscription takes its first reading asynchronously, everything occurring
between the call returning and that reading is folded into the baseline and
never reported — a gap that cannot even be announced, because no cursor covers
it and no epoch changed. Taking it synchronously makes the guarantee stateable:
every change after `subscribe` returns is either delivered or is a bug.

> Both were found the hard way: Appendix A, F8.

### 7.4 Plural responses are envelopes, never bare arrays

Any operation that spans machines returns per-source status alongside the data,
plus an explicit completeness flag. See §9.

### 7.5 Restart adopts; it never silently drops

On restart the service re-discovers sessions its drivers can still see and
adopts them. Anything it finds but cannot confidently identify is surfaced as
`unknown`, never dropped from listings and never destroyed. See §12.

### 7.6 A session's result is delivered by the session, not by this service

> **Amended by muster #258.** The decision below stands as written for a result
> *slot* and for any result-carrying field. What changed is the separate question
> of whether a caller may *read back* what a session's agent said: it may, for
> assistant turns only (§5.8's note; `docs/adr/258-assistant-turns-read.md`).
> The reply-address convention remains the way to push an answer; the turns
> route is the way to pull one. **Amended again by muster #441:** a caller holding
> the `record` grant may read a session's full record through its own route
> (§5.8's second note; `docs/adr/441-a-sessions-full-record-is-read-under-its-own-grant.md`).
> Still no result slot and no result-carrying field.

Dispatching a named agent to a peer through this API is a complete round
trip for everything except the answer: create, drive, answer a dialog,
follow up, and destroy all work end to end, but nothing here returns what
the dispatched agent produced (muster #82). Three out-of-band
workarounds grew to close that gap — a directory both machines
synchronise, a local HTTP server on the worker's machine, a shell
connection capturing stdout — each substituting a dependency this API does
not have, and none of them a session this service can see, answer, or tear
down.

**Decided: no result endpoint, no result-carrying field, no service-held
result slot.** The reply address belongs in the dispatch brief, and the
worker delivers its answer by calling `input` on the requesting session —
the endorsed shape of what was already happening, written down rather than
left to be rediscovered by the next caller. §5.8 states why a result field
specifically is out of bounds; `docs/adr/82-session-result-belongs-above-this-layer.md`
records the alternatives this considered and rejected, including why a
`ConversationRef`-shaped reference does not transfer to this case. A large
answer that does not fit in a prompt remains a transport choice made above
this layer, the same shape `docs/adoption.md` §2 already uses for the
cross-machine write race: neither is a defect in this service, and neither
is fixed here.

**This is not silent on authority.** A reply delivered this way lands in
the requesting session's composer exactly as if its own operator had typed
it — see `docs/client-guide.md`, "Getting an answer back from a dispatched
session," for what that costs and the grants it requires on each machine.

### 7.7 A caller can read its own grants; a peer's are never observed

§6 makes every precondition for a mutating call a per-verb grant, and a
relayed one needs two: one on the machine receiving the call, a different one
on the machine performing it (§7.6's reply convention, and muster #68's
federated-keypress precedent, are the same shape twice). Nothing before this
let a caller read either ahead of time — every precondition was discovered by
attempting the call and reading whichever refusal came back first, and fixing
the first refusal only ever revealed the second (muster #106).

**Decided: `GET /v1/whoami` (api-http.md §3.1) reports the presented
credential's own grants, and nothing about any other principal.** It sits
behind authentication (§6 requirement 2 — no unauthenticated mode, no
exception) but deliberately not behind the `read` grant every other read
route requires. A principal holding no grants at all is exactly the caller
most in need of this route, and gating it on `read` would make it unusable by
that caller. Reporting a credential's own authority back to itself is not the
risk the `read` gate exists to hold off — that gate protects OTHER
principals' data (every session, every peer, the full event stream) from a
credential nobody granted it to; this route names only the credential that
authenticated the request, and never enumerates the principal table.

**A peer machine's answer is always the conservative floor, never an
observation.** This service probes and caches what a peer's DRIVER can do
(§4.3, `RefreshCapabilities`) because that is a runtime fact worth asking
about; it has no equivalent for what a peer has GRANTED a given credential,
because that is per-machine configuration nobody here has a channel to ask
for, and building one to answer a read route would be new federation surface
for a fact that rarely changes. So `GET /v1/whoami?machine=<peer>` reuses
`CapabilitySource`'s existing "assumed" meaning — nothing confirmed, a floor,
never that machine's real table — rather than inventing a second vocabulary
for the identical "nobody has told me anything" fact §4.3 already named. The
second grant a relay needs still has to be learned by asking that machine
directly: run its own `whoami` there, or read its principal table locally
(`muster principal list` on that machine) — neither of which this
service can do on a caller's behalf.

**Narrowed by muster #154: this service's OWN standing on a peer is
observed.** The paragraph above stays true of a *caller's* credential, which the
peer does not know. But a service holds exactly one credential every peer does
know — its own, the one each relayed read and write rides on — and asking about
it is `whoami` asked by the service about itself, not about anyone else. So the
peer probe (§4.3, `RefreshCapabilities`) now also calls the peer's
`whoami?peer=<self>` and caches what comes back: whether that peer's roster lists
this service, and what it grants the presented credential. `GET /v1/machines`
reports it per machine as `peer` (api-http.md §3.1), with the same
observed/assumed provenance, and a peer that cannot answer — unreached, stale, or
on an older build — is `assumed`, never a negative. This is a report of drift,
not a fix for it: the roster stays hand-configured (§7.2).

## 7a. Still open

- **Input ordering under concurrency.** If two callers `send()` to one session
  simultaneously, is ordering defined, or is that the caller's problem?
- ~~**Backpressure.**~~ Answered by implementing it, and the rest of the design
  left only one option: a subscriber that cannot keep up is **marked and
  resynced**, never silently skipped. Dropping quietly would hand a subscriber
  a hole it has no way to detect, which is §7.3's silent gap; blocking would
  let one slow reader stall the machine's whole event plane. Retention is a
  bounded window, and falling off it is announced like any other gap.
- **Whether `create` should be able to target "any machine"** under a policy,
  rather than requiring the caller to name one. Deferred: it needs a scheduler,
  and a scheduler is a supervisor concern (§1 non-goals).

---

## 8. Lifecycle

Legal transitions. Anything not listed is a driver bug.

```
        ┌──────────┐
        │ starting │
        └────┬─────┘
             ▼
  ┌──────► working ◄────────┐
  │          │  ▲           │
  │          ▼  │           │
  │    waiting_input        │
  │          │              │
  │          ▼              │
  └──────── idle ───────────┘
             │
             ▼
           dead
```

- `starting` → `working` | `idle` | `dead`
- `working` → `waiting_input` | `idle` | `quota_blocked` | `dead`
- `waiting_input` → `working` | `idle` | `dead`
- `idle` → `working` | `dead`
- `quota_blocked` → `working` | `idle` | `dead`
- `dead` → terminal. A `dead` session never becomes live again; a resumed
  session is a **new** session with a new id.

`unknown` is **outside** this machine. It may be entered from any state and
exited to any state, because it does not describe the session — it describes
the driver's knowledge of it. A caller must not infer that a transition
occurred merely because the state changed to or from `unknown`.

**`since` is the time the status was first observed to hold**, not the time it
began. For `inferred` states those differ, sometimes by a lot. A caller
computing "how long has this been stuck" is computing a lower bound, and should
present it as one.

**It must not restart on every read.** A driver that stamps the current time
each time it looks makes `since` useless — it would always read "just now", and
the field's only purpose is duration. A driver therefore carries the timestamp
forward while the status is unchanged and resets it when the status changes.

**A read that observed nothing is not a status change.** `unknown` is outside
the state machine (above), so a driver whose read failed — a capture that came
back empty — has learned nothing about the session and must not let that read
end the status it last observed. When the next good read finds the same status
as before the failed one, `since` is carried across the gap. While the gap
lasts, the `unknown` it reports has its own `since`, the first failed read, and
that does not move on each further failed read. Otherwise one failed capture
would make every idle session read as active a moment ago (#278).

**A time the driver did not observe itself is named in `evidence`** (#733). A
driver may take `since` from a durable record — one it wrote before a restart,
or the runtime's own, such as when the newest turn ended, which also dates an
idle stretch a turn interrupted between two reads. It never claims an earlier
time than the record or its own observation supports: without either, `since`
starts again at the first read.

**Duration is the passive discriminator for a class of stall that otherwise
requires touching the session.** A pane holding unsent input looks identical
whether a human is mid-sentence or the pane has stopped accepting input
entirely — and the correct policy for the first ("do not evict, an operator has
text pending") becomes permanent for the second, because no human can come
back to a pane that ignores typing. A sibling project measured exactly that:
fourteen hours of the same unsent line behind a veto that never expired.

Its discriminator was to type a character and see whether it appeared, which is
not something to do to a live session. `since` gives the same answer without
touching anything: text unchanged for hours is not a sentence somebody is still
composing. See Appendix A, F34.

---

## 9. Plural responses

Every operation that spans more than one machine returns:

```
Collection<T> {
  items    : T[]
  sources  : SourceStatus[]
  complete : boolean       // false if any source failed to answer
}

SourceStatus {
  machine   : MachineId
  status    : "ok" | "unreachable" | "unauthorized" | "degraded"
  count?    : number
  error?    : string
  observedAt: Timestamp
  quotas?   : QuotaBlock[] // the credentials on this machine that are refusing work, one block each, ordered by credential (§2.3, #10, #490)
}
```

`complete` is redundant with `sources` and exists anyway, deliberately: the
common bug is a caller that never looks at `sources`. A single boolean at the
top level is hard to not notice, and a caller that ignores it has made a choice
rather than an oversight.

**Never** return `items: []` for a source that failed. An unreachable machine
contributes a `SourceStatus`, not an absence.

**`quotas` is a per-machine sibling of `SessionState.quota`, not the same
field relocated.** A machine can be reachable and answering — `status: "ok"` —
while every session on one of its credentials is refused: reachable-and-answering
and willing-to-work are different facts, and folding this into `status` would
force a caller to enumerate every session on a machine just to learn whether
dispatching to it is pointless. This is the field a scheduler reads to answer
"where can work run right now" without listing a single session.

It is a list because a machine does not have one account (muster #490). It can
run sessions on several credentials at once — the sign-in the service runs
under, and any token a create or the machine's declared environment hands a
session — and one of them reaching its limit says nothing about the others. The
field this replaces, `quota`, was one block for the whole machine, so it could
only mean "stop everything", and a supervisor that obeyed it stopped sessions
whose credential still had quota. Each entry names its `credential`; a
credential that is not listed is not known to be blocked, which is not the same
as known to have quota. Absent or empty means nothing is blocked.

**`complete` is derived, never supplied.** It is true iff every
`SourceStatus.status` is `ok`. A caller-supplied boolean is exactly the kind of
value that drifts from what `sources` actually says — the same class of bug
this field exists to catch, one level up. `degraded` flips `complete` to false
on the same footing as `unreachable` and `unauthorized`: a degraded source's
data is present but not to be trusted at face value (§13.2), and treating it as
"answered cleanly" would reintroduce the confidence-flattening §5.6 forbids.

> Origin: Appendix A, F4.

---

## 10. Idempotency

`create` accepts a caller-supplied **idempotency key**. A driver that receives
a repeat key within the retention window returns the *existing* `SessionRef`
instead of creating a second session.

This is not a nicety. The failure it prevents is specific and expensive:

> A federated `create` times out in transit. The caller cannot distinguish "the
> session was never created" from "the session was created and the reply was
> lost", so it retries. Two agent sessions are now running in the same working
> directory, both writing to the same files, neither aware of the other.

Retention must outlive the caller's retry window. Keys are scoped per machine.

**A key belongs to the body it was first used with** (muster #758). A repeat with
another body is not a retry: answering it with the existing session tells the
caller that a request ran when none of it did. A driver stores
`Request.bodyDigest` (§2.6) with the key and refuses a repeat whose digest
differs with `conflict`, `reason: "idempotency-key-reused"`, whatever became of
the first session, also while the first create is still running or its outcome
is unsettled. Nothing is started and nothing is delivered. A key stored without
a digest is answered as a repeat. Wire behaviour, including what counts as the
same body: [`api-http.md`](api-http.md) §3.3.

**A create that does not know its outcome keeps the key** (muster #757). Releasing
it lets the retry this section exists for start the second session. A driver that
asked its runtime for a session and got no answer records that, answers
`unreachable` with `reason: "create-outcome-unknown"`, and settles the key on a
later call: it adopts the session if it can show that this create started it,
and starts again only after a successful look that did not find it. It never
delivers the prompt of an adopted create. Wire behaviour:
[`api-http.md`](api-http.md) §3.3.

**Retention that does not outlive the *service* does not satisfy this rule**,
because a service restart falls inside the caller's retry window — and is one
very good reason a reply went missing in the first place. Either persist keys,
or declare that they are not persisted.

§4.3's `supportsResume` does **not** answer this question. It asks whether
*sessions* survive a restart, which is a different fact: a driver whose
sessions are owned by an external process can honestly declare
`supportsResume: true` while its idempotency keys live in memory and do not
survive at all.

> Known non-compliance in the current implementation, and how the two were
> conflated: §14 D5, Appendix A, F7.

---

## 11. Time

Every machine stamps timestamps in **its own clock**, and every response
carries that machine's current clock reading.

Callers compute skew rather than assuming synchronisation. No attempt is made
to establish a fleet-wide ordering of events across machines — there is no
requirement for one, and providing a fake one would be worse than providing
none.

Durations reported by a machine (`since`, silence timers) are computed
locally and are therefore internally consistent even when clocks disagree.
Comparing durations across machines is safe; comparing timestamps is not.

---

## 12. Adoption and restart

Sessions may outlive the service that manages them — a session inside a
terminal multiplexer survives the supervisor being restarted, upgraded, or
killed. The service must therefore treat startup as **reconciliation**, not
initialisation.

At startup, per driver:

1. Enumerate what actually exists on the machine.
2. Match against persisted records.
3. Classify each into one of:
   - **adopted** — matched with confidence; resumes normal management
   - **orphaned** — exists but no record; surfaced with `confidence: inferred`
     and whatever identifying evidence the driver has
   - **vanished** — record exists but nothing found; marked `dead` with
     evidence noting it disappeared while unobserved
4. Never destroy anything during reconciliation. A session the service cannot
   explain is a session for a human to look at, not one to clean up.

Rule 4 is absolute. Automated destruction during a phase whose entire premise
is *incomplete knowledge* is how a fleet eats its own work.

**An address that now holds a different session is two facts, not one.** A
remembered address that now holds a session started at a different time means the
recorded session vanished AND a new one is present under the name it took.
Reporting only "adopted" attributes one session's history to another — §5.4's
lesson, arriving in a third operation.

**An unread start time is not a different start time.** Identity is judged only
on a start time that was actually read. If the listing cannot be read at all,
reconciliation classifies nothing and reports the failure. If the listing was
read but a session's start time was not, that session is not judged: a
remembered record stands (it resumes as adopted, the judgement left to the next
pass that can read the time) and an unremembered one is an orphan as usual. A
single bad read must never be able to move every remembered session to vanished
at once — that would close every delivery lane on the machine on one failure —
so the failure is reported alongside the counts rather than swallowed.

**Records are written when the set changes, not on every read.** A read happens
on every event trigger; persisting each would turn a cheap enumeration into a
write amplifier for no benefit, since what reconciliation needs — which sessions
exist and when they were first seen — only changes when one appears or leaves.

**A session listed `unknown` for want of its caller's environment is brought back by its caller,
never by the service** (muster #427). Reconciliation holds no secret to relaunch it with and keeps
none; the session stays listed, with its record and directory, until its caller revives it (§3) or
closes it. Rule 4 is untouched: nothing is destroyed, and a revive that fails leaves the session
exactly as the restart left it.

See Appendix A, F30 for the ordering bug that made an earlier version report
everything as adopted, always.

**Serving while reconciling.** A machine carrying many sessions takes a long
time to reconcile (measured: over a minute at about a hundred), and a service
that opens its listeners only afterwards refuses every connection for all of it.
The service therefore listens first and reconciles in the background, which
makes F30's rule — capture "before" prior to anything that can write it — a
matter of ordering that has to be kept on purpose:

- The records the reconcile will classify against are read **before the first
  request can be accepted**, and kept; the reconcile compares against that
  baseline, not against whatever the store holds when it gets there.
- Until the reconcile has saved its result, **nothing but the reconcile writes
  the record store.** A listing served in that window answers from what it reads
  and persists nothing (not the live set, not statuses, and it repairs no name
  drift; the first read after the reconcile does those).
- A call that would **change** one of this machine's own sessions is refused with
  `unreachable`, `retryable: true`, `reason: "reconciling"` and a `Retry-After`
  header (api-http.md §2) until the reconcile's result is applied. A change made
  in that window would write the record the reconcile is still classifying
  against. Reads are answered throughout, though a first listing on a cold start
  is as slow as the reconcile's own: it is not held behind the reconcile, it
  runs its own listing, and that listing does the same cold lookups. What makes that cold lookup dear is the OS start time each
  session's record is corroborated against. A listing reads all of them with one
  program run (`ps -o pid=,lstart= -p <pids>`), taken when the first cold lookup
  needs one and dropped with the listing — never held across listings, so a
  recycled pid is still caught — and falls back to one read per session only if
  that read cannot be made. A listing in which every session is already
  remembered runs no program for this at all. A call relayed to a peer is not
  held.
- The reconcile is **not abandoned at a deadline.** A result thrown away at a
  bound would skip the delivery-lane pass and the save, so it runs to completion;
  each of its reads has the driver's own bound, and the startup line says how long
  the whole took and which step used the time (`took=` and one `phase.<step>=` per
  step, in milliseconds). Inside the listing, `phase.list.conversations.starttimes=`
  is the part of `phase.list.conversations=` spent on the batched start-time
  read; the rest is the record reads and name derivation.

---

## 13. Federation topology

A client talks to **one** service — normally the one on its own machine — and
that service **proxies** to peers on the client's behalf.

The rejected alternative is redirection, where the service tells the client
which peer to ask and the client asks directly. Redirection is leaner, but it
pushes topology, authentication and reachability into every client, which
defeats the purpose: a supervisor should be able to ask about the fleet without
knowing its shape.

**Costs, accepted explicitly:**

- The local service becomes a dependency for remote operations. It is already a
  dependency for local ones.
- Latency is additive. Acceptable for control-plane calls; this is another
  reason §5.5 forbids polling.
- Events from peers are multiplexed through the local service's stream, and
  carry their originating machine.

**The local half of this exists; the federated half does not.** A service now
streams its own drivers' events with §7.3's cursor, epoch, retention and
resync. A peer's events do not yet arrive, because a remote driver cannot
subscribe — see §14 D8. Until it can, the event plane delivers push exactly
where §5.5 says it matters least.

**Proxying does not launder authorization.** A service forwarding a request to
a peer authenticates as **itself**, with the credential it holds on that peer,
and that is what the peer authorizes. The original caller travels as an
assertion, for the audit trail: naming a caller grants nothing, and a relay
never obtains more than the peer granted it, whatever principal it names. For a
change to a session, the entry machine (the one the caller asked) checks the
caller's `relay` grant and no other, so a caller may do through a peer what it
may not do on that machine: `relay` is as strong as the most any peer grants the
relaying machine (§6; ADR 860). Where the relaying service holds no credential of its own on the
peer (one shared token), it forwards the caller's.

### 13.1 A proxied request asks for the peer's LOCAL view only

**Fan-out is one hop deep, always. Peers do not recurse.**

The service a client asks is responsible for querying every peer it knows. Each
peer answers for **itself alone** and never forwards further.

Without this rule, two mutually-configured peers each answer by asking the
other, and the result is an infinite loop or — more insidiously — a fleet that
merely double-counts and looks fine. The first spike avoided this only by being
a star, and by the implementer noticing they were avoiding it. A topology whose
correctness depends on nobody adding a second edge is not a design.

**Consequence, stated because it is a real limit rather than an oversight:**
with a partially-connected peer graph, different entry points yield different
views of the fleet. A fleet that wants every node to see everything must be
fully meshed in configuration. This is acceptable at the scale this system
targets, and it is preferable to recursion — recursion buys transitive
visibility at the cost of cycle detection, hop limits, and a distributed
join that no operator can reason about at three in the morning.

### 13.2 Adopt a peer's SourceStatus; never re-synthesize it

A peer answering locally returns an envelope containing exactly one
`SourceStatus` — its own. The proxying service **adopts that record** into its
own envelope.

It must not discard the peer's status and manufacture a fresh `"ok"` from the
mere fact that the call succeeded. A peer can answer promptly *and* report
itself `degraded`; flattening that into "ok, count N" produces a confident
envelope built on a self-declared unreliable source — §5.7's failure, one layer
in.

The reachability of a peer and the health of a peer are different facts. The
proxy observes the first and must **relay**, not overwrite, the second.

---

## 14. Open defects in this specification

Places where this document requires something it cannot enforce, or describes
something the interface has no room for. Every one was found by an
implementation, and none is fixed. They are listed here rather than left as
marginal notes because a reader who takes the sections above at face value will
believe guarantees that do not hold.

Each entry states the rule, why it cannot be satisfied, what that costs, and
the proposed fix. **A proposed fix is not a decision.** Each changes a shape
that two implementations and an HTTP surface already depend on, which is
exactly why they are written down instead of applied in passing.

### D1 — Caller authority has nowhere to travel · §6, §13 — **RESOLVED**

Kept in place, rather than deleted, so the numbering the code cites stays
stable and so the entry that once said "this cannot be enforced" now says how
it was.

`Caller` (§2.6) is a parameter of every operation in §3. A driver cannot
compile without deciding what to do with it, and the first remote driver holds
no credential of its own — so the confused-deputy fallback is not merely
forbidden, it is unrepresentable. Reads are included, because "which sessions
exist, in which directories, on which machine" is exactly the reconnaissance an
unauthorized caller wants.

Per-peer credentials later changed the mechanism and kept the rule: a driver
that holds one authenticates as this machine and sends the caller as an
assertion (§6; Appendix A, F27).

Full account, including what the fix cost and what proving it required:
Appendix A, F14.

### D2 — `close` cannot corroborate · §5.4 — **RESOLVED**

Kept in place so the numbering the code cites stays stable.

`Request.Expect.StartedAt` (§2.6) is the missing operand: the caller quotes
the start time it observed, and a driver refuses when the live session
disagrees. Omitting it is permitted and yields an explicitly weaker check
against the driver's own last sighting, named as such in any refusal.

D1 and D2 were the same defect wearing different clothes — an operation
needing caller-side context with nowhere to carry it — and the envelope in
§2.6 is the fix for the class rather than for either instance. See
Appendix A, F16.

### D3 — Capability declaration is synchronous and infallible · §4.3 — **NARROWED**

The half that is fixed: `DriverCapabilities.source` (§4.3) distinguishes
`observed` from `assumed`, so an unreached peer is no longer indistinguishable
from a peer that genuinely supports nothing. That was the part with real cost,
because it made a misconfiguration look permanent and unremarkable. See
Appendix A, F21.

The half that remains: `capabilities()` still cannot fail and cannot take a
context, so a remote driver can only ever report a cache. Something out of band
must populate it, and until something does, every answer is `assumed` — which
is now honest, but still not the peer's answer.

The consequence is concrete and visible in D7: a proxy derives its deadline
from the peer's declared one, so until the peer's capabilities are known the
proxy uses a floor it has no reason to believe.

- **Proposed fix:** capability discovery becomes an operation like any other
  cross-machine question — fallible, context-taking, and refreshable — rather
  than a property read.

**Narrowed further (muster #67).** "Something out of band must populate
it" turned out to mean, in practice, "exactly once, at peer registration,
never again" — a gap the type could not express and nothing was closing. Two
measured bad states followed from that: a cache correctly labelled `observed`
at startup stayed labelled `observed` after the peer it describes restarted
onto different code; and, separately, a cache that missed at startup stayed
`assumed` through an entire successful session's worth of relayed traffic,
never once re-asked. Both are now bounded rather than open-ended: `source`
degrades on its own past a fixed staleness window (closing the first), and
every ordinary operation that reaches the peer opportunistically re-probes
capabilities that are unseen or past that window (closing the second, and in
the common case pre-empting the first). See Appendix A, F58.

A third case came later (muster #592): a peer whose process identity changed is
read again whatever the age of the cache, and a reconnecting event stream, which
is not an operation, also prompts that check. See §4.3.

The proposed fix above is not this — capability discovery is still a cached
property read, not a fallible, context-taking operation a caller can invoke
directly. What changed is what *drives* the cache: ordinary traffic now
does, where before only a single startup call did.

### D4 — `subscribe`'s filter cannot name a session · §5.5 — **RESOLVED**

Kept for numbering stability.

A filter may now name session ids as well as describe a working-directory
prefix, and the two compose with AND. Measured on the first driver: naming two
sessions out of forty that share a directory opens three connections
(lifecycle plus one each) rather than forty-one.

The residual limitation is not this defect. A subscription still cannot span
machines, because no service implements the event stream and the remote driver
answers `unsupported` — so a filter naming sessions narrows what one machine
watches, not what a fleet does. That is the event plane's missing federation
design, not the filter's shape.

### D5 — Idempotency retention does not outlive the service · §10 — **RESOLVED**

Keys are durable when a state directory is configured, so a caller retrying a
`create` across a restart receives the session it already has rather than a
second one.

**Intent is recorded before the side effect**, which is the part worth stating.
Persisting a key after starting the session closes the restart window and
leaves a narrower one: crash in between, and a retry starts a second agent in
the same working directory — the same disaster through a smaller door. So a key
is reserved first, and completed with the resulting reference afterwards.

A reservation found at startup means exactly one thing, and the response is to
look rather than assume. If a session matching the recorded name **and working
directory** exists, it is adopted and the record completed; if nothing matches,
the create did not take effect and proceeding is safe because there is nothing
to duplicate. Both branches are safe, which is the property worth having.
Matching on the name alone would adopt a recycled name — §5.4's lesson, in a
new operation.

In-memory remains a legitimate configuration for a throwaway instance. What is
no longer possible is a service that looks durable and is not: an unreadable
key table is fatal at startup rather than absorbed into an empty one, because
starting fresh silently discards precisely what §10 exists to keep.

### D6 — Mutation permission cannot distinguish host from client · §6 — **RESOLVED**

Two independent grants, decided by whether the request targets this machine or
a peer:

- **host** — may mutate sessions on this machine (what this host exposes);
- **relay** — may forward a mutation to a peer (what this instance may do as a
  client, which exposes nothing here — the peer takes the risk, and the peer
  has its own gate).

Both default closed. The configuration that was previously unreachable, and is
the one a fleet actually wants, is now expressible: a hardened host that is
still a full-featured client.

Found by deploying, not by reasoning — the first cross-machine mutation was
refused by the wrong machine. See Appendix A, F18.

### D7 — Deadline composition across a hop is unspecified · §4.4

§4.4 makes a deadline mandatory and governs a *caller* shortening a driver's
declared bound: "a caller may supply a shorter deadline; never a longer one."
It says nothing about what happens when the caller is itself a proxy.

The gap has a sharp edge. If a proxy waits less time than a peer has declared
it may take, the proxy abandons calls the peer would have completed — and
reports each one as `unreachable`. A machine that answered is described as one
that did not, which is §5.7's confusion produced by a timer rather than by a
missing field.

Measured, not reasoned: a peer declaring 5s, behind a proxy waiting 3s, on a
host loaded enough that a single subprocess spawn cost over a second. The peer
was healthy and answering throughout.

- **Mitigation, implemented:** a remote driver treats its configured deadline
  as a *floor*, and once the peer's capabilities are known waits at least the
  peer's declared deadline plus a transit margin. Before they are known it can
  only use the floor — which is one more consequence of D3, capability
  declaration being unable to say "not yet known".
- **A second edge, found while fixing the first:** the bootstrap is circular.
  The deadline a proxy should enforce is derived from the peer's declared one,
  but learning it requires a call — and bounding that call by the too-short
  floor is exactly what the derivation exists to correct. Resolved by treating
  capability discovery as out-of-band metadata that honours only the caller's
  context: §4.4 governs *session operations*, whose point is that they must
  not block unboundedly, and a probe whose purpose is to discover bounds is
  not one of them.
- **Mitigation, implemented (#175): announce less than you enforce.** The
  same confusion has a second source on the announcing side. A proxy that
  tells the peer the exact bound it enforces makes both timers expire
  together, so a peer that is up but slow answers honestly and is still
  recorded as `unreachable`, because its answer is in transit when the proxy
  gives up. A remote driver now announces its remaining budget minus a
  transit reserve (capped at 250 ms and at one fifth of what remains, never
  below 1 ms). The waiting side's margin and the announcing side's reserve
  are separate allowances and are not merged.
- **Still open:** the general rule. A fleet more than two machines deep, or
  one where a peer raises its deadline at runtime, needs deadline composition
  stated in this document rather than implemented in one driver. The transit
  reserve does make each hop's announced budget *shrink*, which is the
  direction a chain of proxies needs, but only as an implementation choice in
  one driver, not as a rule this document states. How the reserve should
  compound across more than one hop is unanswered, and §13.1's one-hop rule is
  currently what keeps the question from arising.

### D8 — Events do not cross machines · §5.5, §13 — **RESOLVED**

A relayed event keeps the originating machine and the origin's own
`(cursor, epoch)` as provenance, and receives the relaying service's cursor for
local ordering. So "resume from cursor N" is never ambiguous about whose N,
while a caller that later talks to that peer directly can still resume there
rather than refetch. This is the same "adopt what the peer said, add only what
you are uniquely positioned to know" split §13.2 uses for source status and F20
for error kinds.

A proxied subscription asks the peer for `scope=local`, and a service serving a
`scope=local` subscription neither streams from its own peers nor delivers peer
events. §13.1 applies to subscriptions, and violating it here is worse than in
a unary call: two mutually-configured machines would each hold an open stream
to the other indefinitely, and a long-lived loop does not announce itself the
way a failed request does.

An interrupted peer stream is announced with a `source.status` before any
reconnection, then resumed from the last cursor seen. Reconnecting quietly
would leave a caller unable to distinguish "this peer has nothing to say" from
"we stopped listening". See Appendix A, F25.

### D9 — A shared stream cannot present per-caller authority · §6, §13 — **RESOLVED**

The observation stands and is now bounded rather than unbounded.

A multiplexed subscription still has many callers at once and outlives any of
them, so it cannot present any one caller's authority; the service subscribes
to peers as itself. What has changed is what "itself" means. It is now a
distinct principal with its own credential and its own grants, so a peer can
grant this service read access to its events without granting it anything else,
and without that being the same authority every caller holds.

Under one shared token the widening was total and invisible: "as the service"
and "as any caller" were the same string. It is now explicit, bounded by the
grants that principal was given, and visible in the peer's audit log.

Residual, and inherent rather than fixable: a subscriber reads a peer under the
service's authority rather than its own. Multiplexing means the stream cannot
be per-caller without becoming per-caller streams, which reintroduces duplicate
events with competing cursors (see the event plane's design). An operator who
needs per-caller peer reads must give that caller its own service, which is a
real answer even if it is not a cheap one.

---

## Appendix A. Findings log

How the rules above were learned. This appendix exists because the reasoning is
worth more than the conclusions: a reader who knows only the rule will restate
it, while a reader who knows how it was violated will recognise the next
instance.

Kept deliberately, per this repository's standing preference — *knowing a
design was wrong once, and how it was found out, is worth more than a clean
document.*

### Phase 1 — transcribing the spec into types

Nothing ran yet. These are places the prose admitted more than one reading, or
where the document's own pseudocode did not survive being made to compile.

**F1 · A session id is scoped to `(machine, runtime)`, and the URL had no room
for the runtime.** Two runtimes on one machine may legally reuse an id;
`/machines/{machine}/sessions/{id}` cannot disambiguate. api-http.md gained an
optional `?runtime=` parameter, on that document's own rule that where the two
disagree, the abstraction wins and the wire document is the bug.

**F2 · `Ack` was named but never shaped.** §3's table returned it from
`interrupt` and `close`; unlike `DeliveryReceipt`, it was never defined. Shaped
to carry acceptance only — anything more would be a driver promising
synchronous completion it may not be able to deliver.

**F3 · `list` could not return a bare array.** §3 wrote `-> SessionRef[]`. Two
independent rules forbid it: §9 requires every plural response to be an
envelope with `sources`, and §13.2 requires a proxy to adopt a peer's own
`SourceStatus` — for which a slice has nowhere to put it. The item type became
`Session` rather than `SessionRef` for a third reason, confirmed later by
measurement (F10): a batch operation whose natural shape is cheap must not
force per-item follow-up calls.

**F4 · Nobody owned `complete`.** §9 said it was "false if any source failed to
answer" without saying who computes it, or whether `degraded` counts. Settled
as derived-never-supplied, with `degraded` flipping it false.

### Phase 2 — the first working driver

A local driver over a terminal multiplexer, developed against a machine running
22 concurrent live sessions.

**F5 · A driver that could read nothing reported a healthy fleet.** The batched
screen-capture markers were built from pane identifiers, and the command
emitting them passes its argument through `strftime` — which consumes `%`, the
character every pane identifier begins with. Every capture was misfiled, so
every session was classified from an empty string.

The driver then returned a complete, well-formed, **error-free** view of 22
sessions, all `unknown`, and passed its entire unit suite. Nothing anywhere
said *"the driver failed to read."* It said *"the sessions are unknowable"* — a
claim about the fleet rather than about itself, and false.

This is §5.7 operating one level below where §5.7 states it, and it is why that
section now governs the inside of a driver too.

**F6 · The `working`/`idle` distinction rests on the tense of a randomly chosen
verb.** The runtime's interface signals a turn in progress with a spinner whose
verb is drawn at random per turn, distinguishing running from finished by that
verb's grammatical tense and suffix shape:

```
✻ Zigzagging… (5m 57s · ↓ 21.3k tokens)   <- running
✻ Worked for 2m 7s                         <- finished
```

A driver keying on that is keying on the tense of a random English word in an
interface with no compatibility contract. It works today; it is one release
note away from being wrong, and wrong *silently*, because a missing spinner
reads exactly like a finished turn.

`confidence: inferred` is therefore not modesty on this substrate — it is the
literal truth, and §2.3's `unknown` earns its place as a first-class answer.

**F7 · `supportsResume: true` was honest while idempotency keys evaporated.**
Sessions here are owned by the multiplexer, so they genuinely survive a service
restart. Keys lived in memory. The capability flag was being read as covering
both. See D5.

**F8 · Two silent gaps in the event stream.** First: `Event` carries `cursor`
and `epoch`, which §7.3 assigns per service instance — a driver has neither,
and one that helpfully invented a cursor would produce a stream that looks
correct until a subscriber reconnects and the resync comparison misses the gap
it exists to catch. Second: taking the baseline snapshot inside the engine
goroutine let everything between `subscribe` returning and that snapshot be
absorbed into the baseline, unreported and *unannounceable*. Found by writing
the race and then watching a test absorb the very change it was asserting on.

**F9 · Push exists, but is scoped per attachment.** Measured on the substrate
rather than assumed:

| notification | delivered to a client attached elsewhere? |
|---|---|
| content (`%output`) for the attached session | yes |
| content for a sibling session | **no** |
| format subscription, per-pane | attached only |
| format subscription targeting a sibling's pane by id | **no** |
| session appearing / disappearing | **yes — fleet-wide** |

Content is per-attachment; lifecycle is global. One always-on client therefore
covers every session appearing and disappearing, while watching a session's
content costs a connection. That asymmetry is what makes filter granularity a
cost parameter (D4), and it is why notifications are used as change *triggers*
feeding the ordinary batched read rather than as a second interpretation of
screen bytes — two sources of truth about status would disagree only under
load.

**F10 · Enumeration cost is structural, not incremental.** On 22 live sessions:

| approach | subprocess spawns | wall clock |
|---|---|---|
| per-session capture loop | N+1 (23) | 119 ms |
| one batched invocation | 1 | 18 ms |

Constant in session count rather than linear — about 5 ms per session becomes
about 0.15 ms. This is why `list` returns everything in one call, and why a
driver that implements `list` by looping `state` has reproduced the cost the
interface exists to avoid.

### Phase 3 — the second driver

An HTTP client to a peer service, satisfying the same interface. It found a
different *class* of problem: where the first driver exposed places the model
was imprecise, this one exposed places the interface has **no room for a
concept it requires**.

**F11 · The confused-deputy fallback.** See D1. Worth restating once here
because of how it presents: the bug's symptom is that everything works.

**F12 · A remote driver cannot answer a synchronous question about a peer.**
See D3.

**F13 · What did survive, and it is the point of the exercise.** §4.2's claim —
that a remote peer is just another driver — held end to end, with no special
case in either service: a caller asked a service holding no local drivers,
which proxied through the remote driver, over HTTP, into a second service, into
the multiplexer driver, and back with 22 real sessions. `confidence: inferred`
survived the round trip rather than being flattened to `observed`, which is the
single easiest thing for a federation layer to destroy and the one §5.6 exists
to protect.

### Phase 4 — fixing the security defect, and deploying

**F14 · Caller authority became a parameter, and the fix is the type rather
than the policy.** D1's failure had a specific shape: authority travelled in an
out-of-band context value, a service could forget to attach it, and a remote
driver missing it reached for the one credential it certainly had — its own.
The request succeeded. The tests passed. Authorization silently widened.

Two changes, and the second matters more than the first. Authority is now an
argument of every §3 operation, so it cannot be omitted. And the remote driver
was stripped of any credential of its own, so there is nothing left to
substitute — a policy a driver could get wrong became a property of the type.

The compiler is the enforcement: changing the interface broke every driver, the
service, and every test in one pass, and each break was a place that had to
decide what authority it was acting under. That is exactly what an out-of-band
value cannot do.

Proven on two machines afterwards, because a fix to an authorization path that
has never carried a real request is a hypothesis. Input sent from one machine
landed in a pane on the other; a session was destroyed across the network; and
§5.4's corroboration refused an id the far side had never observed, which is
the protection working at the exact distance it is hardest to get right.

**F15 · The reverse direction needed a bind change, not a config change.** One
machine bound loopback, so it was unreachable regardless of how the other was
configured — a reminder that "can A call B" and "can B call A" are independent
facts, and only one of them had been tested.

Making both machines peers of each other also produced the first real test of
§13.1. With a genuine 2-cycle in the configuration, a `scope=local` query
returns one source and does not forward; a fleet query from either side returns
identical counts. The document admits the first spike "avoided this only by
being a star" — this one did not avoid it.

**F16 · Two defects, one shape, one fix.** D1 (authority) and D2
(corroboration) were logged separately and read as unrelated: one a security
problem, one a correctness problem. Fixing D1 by adding a parameter made the
similarity obvious — both were *an operation needing caller-side context with
nowhere to carry it*, and both had been "solved" by moving the value out of
band, where D1 could be silently forgotten and D2 could not be enforced at all.

So the second fix generalised the first rather than repeating it: one envelope
(§2.6) carrying authority now and expectation next, with room for whatever the
third instance turns out to need. The test that matters is the one that was
previously unwritable — a driver whose *own* sighting is current and would pass
its weak check must still refuse when the *caller* is quoting a session that no
longer exists at that id.

Two smaller things fell out. Reads had to start returning `startedAt`, because
a caller cannot quote a value it was never given — a guarantee is only as
reachable as the data needed to invoke it. And a proxy had to be made to
forward the expectation rather than evaluate it, since corroborating on the
relaying machine would insert a third party's belief between the caller's
observation and the destroy.

**F17 · Deadlines were deliberately left out of the envelope.** They were in
the first sketch and removed on the same principle the design applies
elsewhere: the context already carries them, §4.4 already governs them, and a
second field would be a second source of truth free to disagree with the first
— the failure §9's `complete` and §13.2's source status both exist to prevent.
Recorded because "we considered it and did not" is worth more than silence when
the next reader wonders why the obvious field is missing.

**F18 · The first cross-machine mutation was refused by the wrong machine.**
Sending input from one host to a session on another returned "this instance is
configured read-only" — from the *relaying* machine, which was not being asked
to mutate anything of its own.

One flag had been governing two questions: what this host exposes, and what
this instance may do as a client. The only way to relay was to open this
machine's own sessions to mutation, which is precisely backwards — the machine
taking no risk had to accept all of it.

Worth recording as a category, not an incident: a permission that reads
naturally as one sentence ("may this service mutate?") can still be two
questions, and deployment is what separates them. No amount of reading the
specification produced this; one `curl` did.

**F19 · Subprocess spawn cost is not constant; it degrades with load.** The
enumeration measurements in F10 were taken on an idle machine. On a peer
carrying 79 agent sessions at load average 63, the raw multiplexer work still
took 0.24s — but the same read through the service took 1.87s. The difference
is fork/exec latency under load, not the driver.

Two consequences. It strengthens the case for minimising spawns rather than
weakening it: the machines that most need fleet visibility are exactly the busy
ones, and that is where per-session spawning would be most catastrophic. And it
is what exposed D7 — deadlines tuned against an idle machine are not deadlines
at all.

**F20 · A proxy was quietly downgrading its peer's error classification.** The
peer correctly answered `conflict` for a destroy whose expectation was stale
(§5.4). The relaying service re-derived a kind from the Go error it held and
produced `invalid` — telling the caller to fix its syntax when what it should
do is re-read and decide.

This is §13.2 — "adopt a peer's SourceStatus; never re-synthesize it" — applied
to errors, and nobody had noticed the rule generalised. The peer had already
classified the failure; a second opinion downstream can only lose information.
A proxying service now relays a classified error verbatim.

Three instances of the same rule now exist (source status, error kind, and the
peer's `count`), which is enough to state it generally: **a proxy relays what a
peer said about itself and derives nothing.** The reachability of a peer is the
proxy's observation to make; everything the peer reported about its own answer
is the peer's.

**F21 · §5.7, found for the fourth time, and fixed by copying §2.3 rather than
inventing.** Capability declaration had the same collapse the design had
already solved twice: an all-false value meaning both "supports nothing" and
"nobody has said". The fix borrows the shape §2.3 uses for session state —
a value plus its provenance plus when it was obtained — instead of designing a
third mechanism for the same problem.

That is worth stating as a working rule. When this design meets absence again,
the answer is not a new type; it is `(value, provenance, observed-at)`, because
that trio is what the two previous instances converged on independently.

The immediate payoff was in D7's fix, which derives a proxy's deadline from its
peer's. Before provenance, "the peer declares 0ms" and "we have never asked"
were the same reading, and the derivation could not tell whether it was
applying a floor because the peer was minimal or because nobody had checked.

**F22 · Naming a thing costs less than describing it, when watching is
metered.** The filter originally carried only a working-directory prefix, which
reads like a reasonable minimum until you notice what a driver must do with it:
attach to every session that matches, because it cannot know which one the
caller actually meant. Forty sessions sharing a directory cost forty
connections to serve a caller interested in one.

The general form is worth keeping. **Where an interface offers only a
descriptive selector, the implementation must satisfy the description — and
pays for the gap between what the caller said and what the caller wanted.** An
identifying selector closes that gap. This is §5.4's lesson ("a proxy for
identity is not identity") arriving in a second operation, where it costs
connections rather than correctness.

One consequence had to be reasoned about rather than measured: naming a session
by a **name** inherits the reuse a name has, so a subscription can silently change
subject when a name is taken again. (A service-made id is never given to another
session, §2.2 — **accepted, not built: #870** — so an id-named subscription does
not.) It is acceptable here only
because the stream announces the change — closed, then created — which is the same
property §7.3 demands of reconnection. Had the stream not already been obliged to
announce, this fix would have introduced a silent gap while closing a cost
problem.

**F23 · Two harness faults found while proving F22, both of the same kind.**
Neither was in the driver, and both would have quietly devalued the tests that
guard it.

A data race in the fake multiplexer: the test goroutine mutated it while a live
subscription's engine goroutine read it. Latent for as long as subscriptions
have been tested, and surfaced only when a new test shifted the timing. Every
subscription test was therefore trustworthy by luck rather than by
construction.

And an equality assertion across two reads of a live machine — federated count
versus direct count — on a host where sessions are created and destroyed while
the test runs. It failed once, passed on retry, and that is the worst outcome
available: a test that fails at random teaches people to ignore failures, which
costs more than the test was ever worth.

Recorded because the pattern generalises past this repository: **when a test
asserts on a moving system, decide what must hold and assert that, not what
happened to be true when it was written.** What matters here is that federation
carries sessions faithfully; that the fleet stands still is not a property
anyone claimed.

**F24 · Implementing the stream answered two questions the document had left
open, and both answers were forced rather than chosen.**

The SSE framing question — does `kind` travel as the `event:` line, a JSON
property, or both — turned out to have no defensible single answer. `event:`
is what makes a browser `EventSource` able to listen by kind; the JSON property
is what spares every other client from parsing SSE framing to learn what it
received. Picking one makes the stream awkward for half its consumers, so it
carries both, plus the cursor as `id:` so a reconnecting browser sends
Last-Event-ID without any client code. Redundancy chosen deliberately, at the
cost of a short string per event.

Backpressure (§7a) had exactly one answer consistent with the rest of the
design. Dropping silently hands a subscriber a hole it cannot detect, which is
the failure this specification is organised against; blocking lets one slow
reader stall the machine's event plane. So a subscriber that overflows is
marked and resynced — the same announcement §7.3 already required for a cursor
that falls off the retained window.

Neither answer required a judgement call. Both were determined by rules already
written down, which is the clearest sign so far that the design has become
self-consistent enough to decide things on its own.

**F25 · D1's rule met a case it did not anticipate, and the failure was
silent.** The hub's peer pump called `subscribe` with a system request carrying
no credential; the remote driver correctly refused, the pump returned, and the
event plane was local-only with nothing logged and every test passing. The
first symptom was a live cross-machine subscription that simply produced
nothing.

The lesson is not "add a credential". It is that **a rule phrased in terms of
"the original caller" quietly assumes one caller per request**, and a
multiplexed stream violates that assumption without violating the words. See
D9.

**F26 · A field was added to the event type and forgotten in its wire form.**
`Origin` existed in memory, survived every unit test, and vanished at the
encoder — the live cross-machine test showed events arriving correctly
attributed with `origin: null`.

The separate wire envelope exists precisely so the stream's shape is stated in
one place, and it still drifted, because "stated in one place" only helps if
something checks the two against each other. There is now a test that reads a
frame off the wire and looks for the field. Worth generalising: **a type that
mirrors another needs a test that crosses the boundary between them, or it
mirrors it only until someone edits one side.**

**F27 · D1 was right about where authority must travel, and its mechanism only
worked by coincidence.** Forwarding the caller's literal credential to a peer
was correct under one shared secret — and that shared secret was exactly what
§6 requirement 3 needed removed. Introducing per-peer credentials therefore
broke the fix for D1, which had been verified working across machines a few
hours earlier.

The rule survived; the implementation did not. Authority now travels as
transport identity plus an asserted principal, which is what "present the
original caller's authority" has to mean once the caller's credential is not
meaningful on the far machine.

Worth generalising, because it is easy to mistake one for the other: **a fix
verified end to end proves the mechanism worked under the conditions that
existed, not that the mechanism is what the rule requires.** The conditions
here were a deployment convenience nobody had chosen deliberately, and removing
it invalidated a working, tested, deployed path.

**F28 · The refusal that protects a session can also strand it, and the same
function failed both ways.** §2.4's refusal exists so input is never
concatenated into a message a human was still typing. Its detector reads a
terminal, and a detector that reads terminals is wrong in two directions with
very different consequences:

- **False positive** — text that is not pending input is read as pending, so
  every send to that session is refused, permanently, for text nobody typed.
  The session simply stops responding to its supervisor, with no error anywhere
  and a reason that names input that does not exist.
- **False negative** — real pending input is missed, and the next delivery
  concatenates into a half-typed message. Invisible when it happens.

Both were live. A selection menu marks its highlighted option with the same
glyph as the composer prompt, so a session sitting on a menu read as holding
input — found by running the detector across every session on a real machine
rather than by reasoning about it. And the fix for that (requiring the composer
to be fenced by rules on both sides) then depended on recognising a fence whose
label can be longer than its dashes, where two successive thresholds failed on
real screens.

The rule that survived is deliberately generous about what counts as a fence,
because the two errors are not symmetric: **a refused send is visible and
recoverable; a corrupted message is neither.** Where a detector must be wrong,
it should be wrong in the direction somebody notices.

Recorded at length because the failure mode generalises past this driver: any
component that infers intent from a rendered interface will eventually read
that interface's own furniture as content, and the first symptom is a
correctly-functioning system that has quietly stopped doing anything.

**F29 · Persisting the epoch is only honest if the cursor persists with it.**
§7.3's epoch tells a subscriber whether its cursors still mean anything. The
obvious way to stop every restart resyncing every subscriber is to keep the
epoch — and doing only that would be a lie, because a service reusing numbers
it had already issued is worse than one announcing a new instance.

So the cursor high-water mark is persisted alongside — as a **reserved
ceiling**, not the last cursor handed out (muster #415): the file is rewritten
once per block of 1024 events, before the first event past the previous ceiling
is delivered, because a durable write per event was a full drive flush per event
(~49 000 a day on a busy machine, a third of the service's busy CPU). A restart
therefore continues from the ceiling and skips up to one block of numbers;
cursors are ordered, never contiguous. The retained event
*window* deliberately is not: a subscriber resuming from an old cursor still
gets `resync_required`, but now with the truthful reason — the sequence
continued, this service simply cannot replay that far back. That holds from the
first moment after a restart, before any event has been published: the restored
cursor is the oldest one a subscriber can resume from, so a subscriber holding
anything below it is told, not resumed with an empty backlog (muster #418). A
graceful stop writes the exact cursor, so a subscriber that was caught up then is
resumed; after a crash (a kill, a Windows service stop) the file holds the
ceiling, a caught-up subscriber cannot be told apart from one that was behind,
and every subscriber below it is told — announced and recoverable, which a
silent resume is not. Persisting the
window would buy transparent restarts at the cost of durably storing every
event, a much larger mechanism than the problem justifies.

Verified across a real restart: same epoch, and the next events issued cursors
3 and 4 rather than starting again at 1.

The general shape is worth keeping. **Durability decisions come in sets.** A
field that identifies a sequence and a field that positions you within it are
one decision wearing two names, and persisting either alone produces a service
that describes itself incorrectly.

**F30 · Reconciliation read the records its own first read had just written.**
An ordinary read records the live set when it changes. Reconciliation enumerated
first and loaded records afterwards, so it compared the world against a snapshot
it had itself produced moments earlier: every session adopted, nothing ever
orphaned or vanished.

The classification still ran. It still produced an answer. The answer was that
everything was fine, always — which is the shape of failure this project keeps
meeting: not an error, but a confident report built on evidence the reporter
manufactured.

Fixed by reading what was remembered before looking at what exists. Worth
stating as a rule, because the same trap is available anywhere state is both
read and written on a common path: **a process that compares "before" against
"after" must capture "before" prior to anything that can write it — including
its own instrumentation.**

The same rule had to be kept again when the service began to listen before the
reconcile finished: a client's read could then be the "instrumentation", arriving
first. §12, *Serving while reconciling*, is how.

### Phase 5 — answering, and driving a live agent on another machine

The read path was federated and the write path worked locally. What remained
was the case the whole layer exists for: an operator on one machine starting an
agent on another, and getting it past every question it asks before it will do
any work. Every finding below came from attempting exactly that.

**F31 · A session can be lost to a dialog nobody can reach, and there were
three of them.** In one working session a supervisor met a folder-trust
question on every newly created session, a resume-from-summary question on a
session being reattached, and a menu inside a running conversation. None could
be answered, because `send` is built to guarantee it never produces a
keystroke — the property that makes it safe for messages is exactly what makes
it useless for control.

The consequence was not a degraded session but an unreachable one: an agent
could be started and then never got past its first question. §3 gained
`respond` for this.

Two detection failures compounded it. The menu detector knew one footer
(`Enter to select`) and both real prompts used another (`Enter to confirm`), so
they classified as `unknown` — which reads as "cannot determine" rather than
"blocked on a human", and a supervisor waits forever on something that will
never move by itself. And a fresh session renders a **placeholder hint** in its
composer, which the composer detector read as typed input, refusing every send
to a session nobody had ever spoken to.

The placeholder is separable only by how it is painted: the hint is rendered
dim (SGR 2) and typed input is not. Matching the hint's words would have
repeated the spinner-verb mistake — prose in an interface with no compatibility
contract. **Where an interface distinguishes two things visually, the
distinction is in the rendering, and reading the text instead is guessing.**

**F32 · Create manufactured the stuck session it exists to avoid.** §2.1 lets a
spec carry an initial prompt; §4.4 bounds every call by the driver's declared
deadline. On a runtime that takes far longer to paint its interface than any
sane deadline, those two requirements do not fit — so Create delivered
immediately, the paste landed, and the submit keystroke was swallowed during
startup.

The prompt then sat unsent in the composer, indistinguishable from a human's
half-typed message, and every later send was refused to protect text the
session had put there itself. Delivery now happens after Create returns,
bounded, and only once the interface is ready — and stops if a prompt is
waiting, because clicking through a trust question is a consent decision a
driver must not make on a caller's behalf.

**F33 · A sibling project had already measured this family, and two of its
findings were bugs here.** A supervisor built on the same substrate has been
tracking "text arrived but was never submitted" for months. Reading its issue
tracker was worth more than any amount of further testing, because it had
counted things a single session cannot: eight stranded operator instructions in
one day, and 37 of 39 panes fleet-wide holding the same unsent line.

Two of its results applied directly:

- **Submitting immediately after delivering loses a race.** The submit can win,
  the prompt is submitted empty, and the text lands afterwards — where it sits
  unsent forever. Delivery is now confirmed on screen before submitting, and a
  failure to confirm is reported as `unknown` naming the stranded text rather
  than silently dropped.
- **`Enter` is not reliably the same as `C-m`.** The same pane, seconds apart,
  ignored `Enter` and submitted on `C-m`. Both are "the same character" in
  principle; only one has been observed to work when the other did not.

Also worth recording: that project found a prompt whose highlighted default is
`No, exit`. A caller that reflexively accepts the default would kill the
session it was trying to start — which is why §2.7's `choice` is explicit, and
why §2.3's evidence now names the highlighted option rather than merely
reporting that something is blocked.

**The general lesson is about where to look.** A design can be argued about
indefinitely; a system that has been run in anger has counted its failures. When
one exists next door, its bug tracker is evidence, and evidence outranks
reasoning.

**F34 · The field that had been filled with nil the whole time was the answer.**
`since` existed in §2.3 from the first draft and every driver passed nil, because
nothing had needed it. It turns out to resolve a stall that a sibling project
could only diagnose by typing into the pane to see whether characters appeared.

Duration distinguishes "an operator is mid-sentence" from "this pane stopped
accepting input", and those demand opposite responses while presenting
identically in a single reading. One reading cannot tell them apart; two
readings and a clock can.

Two things worth carrying forward. **A spec field that every implementation
fills with nil is not necessarily unnecessary — it may be unused because
nothing has yet needed the question it answers.** And the cheapest new signal
is usually not a new probe but a second look: this needed no extra call, no
extra permission, and nothing done to the session at all.

**F35 · A parser over screen content allocated without a bound, and hung the
service.** `parsePrompt` padded its option list up to whatever index it read,
so a transcript line reading `1000000. something` allocated a million entries.
The live service stopped answering — including its own health endpoint — and it
looked like a network fault until loopback proved otherwise.

The pane is written by an agent that can print anything. Anything parsed out of
it is attacker-influenced input in the general case and arbitrary input in every
case, and the code treated a number on screen as a size. Both the index and the
digit count are now bounded.

Worth stating because the same shape recurs wherever a system reads a rendered
interface: **a value parsed from a display is input, and sizing an allocation
from input is the oldest bug there is.** It is easy to forget when the "input"
looks like a menu.

**F36 · Binding only to a tunnel interface makes a service unreachable from its
own machine.** When the VPN dropped, the service was still listening on its
tunnel address and answering nothing — not even to a client on the same host,
because the route to that address went with the tunnel. It presented exactly
like a hung process: `launchctl` showed it alive, `lsof` showed it listening,
and every request timed out.

§6.1 says exposure beyond loopback is explicit configuration, and that remains
right. What is missing is that a service which can only be reached over a
tunnel has no local fallback when the tunnel is what failed — so diagnosing it
requires knowing to try a different address, which is precisely what nobody
thinks to do while it looks like the process is wedged.

*Fixed:* loopback is now bound automatically, on the configured port, whenever
the configured addresses do not already cover it. The general form is worth
stating, because it is not about tunnels: **a service must remain reachable
over a path that cannot be taken down by the failure being diagnosed.**
Configuring an interface is a statement about who ELSE may reach the service,
never about whether its own machine may.

**F37 · Footer matching was always going to lose, and four variants proved it.**
The prompt detector recognised menus by their footer text. One runtime produced
`Enter to select · Tab/Arrow keys to navigate`, then `Enter to confirm · Esc to
cancel` on two different boot screens, then `Esc to cancel · Tab to amend` on a
tool-permission dialog. Each new screen needed a new matcher, which is how this
class of stall stays permanently one release behind the thing it watches.

What every variant shares is the question itself: a run of numbered options
near the bottom with one marked as highlighted. Detection is now structural
first, with the footer kept as a second signal for the case structure misses —
a long menu whose highlighted marker has scrolled above the captured window.

Neither signal alone is sufficient, and that is the point: **when an interface
has no compatibility contract, match what the interface is FOR rather than how
it happens to be decorated** — and keep the decoration as a fallback, because
the thing it is for can also fall off the edge of the screen.

**F38 · The endpoint a caller reads before destroying did not return what
destroying requires.** A single-session read returned only an id and a state,
because the driver operation behind it returns a state. But §5.4's strong
corroboration needs the caller to quote back the session's start time — and
that field was absent from exactly the response a caller would read first.

F16 already said a guarantee is only as reachable as the data needed to invoke
it. It said so about listings, and the same omission reappeared one endpoint
over. **A rule learned about one surface is not learned until it is checked on
every surface that could break it.**

### Phase 6 — the preconditions for being adopted

Planning a supervisor's migration onto this service produced a short list of
things that had to be true first. None was a missing feature; each was a way
the service could be wrong without being able to say so.

**F39 · A participant that cannot state which code it is running turns every
disagreement into a mystery.** Two machines in one fleet silently ran different
builds. The older one still had a bug the newer had fixed, and the symptom — a
session stranded at a question the newer code answers — made no sense against
the source anyone was reading. The entire diagnosis was spent looking for a
defect that had already been fixed.

Every surface reported health, and each was right by its own standard: the
service was running, answering, and correct for the code it happened to be.
What no surface could express is the distinction that mattered. **"We disagree"
and "we are different vintages" need opposite responses — the first is a bug,
the second is a deploy** — and nothing in the API could tell them apart.

`GET /v1/health` now carries a build identity, and a peer's is learned on the
same probe that learns its deadline. Two details are load-bearing:

- The stamp comes from version control, not a hand-maintained constant. A
  constant records what somebody remembered to bump.
- **An unknown or locally-modified build never compares equal to anything,
  including an identical-looking counterpart.** This is §5.7 again, and the
  asymmetry is deliberate: this comparison exists to raise a warning, and a
  false "same" suppresses precisely the warning worth having. A false
  "different" costs a log line.

The comparison also names *why* it failed, because "different revisions" sends
an operator looking for a lagging deploy, and saying that about a comparison
that could not be made wastes the same diagnosis this finding is about.

**F40 · An unverified deploy is a deploy that can silently not have happened.**
F39's skew was produced by cross-compiling and copying a binary by hand. The
copy never failed loudly; what happened is that a service kept serving the old
binary afterwards, and nothing checked.

The deploy path now asks the running service what it is, *after* restarting it,
and fails if the answer is not what was just installed. It also refuses to
build from a modified tree by default — a binary with no identity cannot
participate in F39's check at all, so shipping one quietly disables the
mechanism that catches the problem.

Worth stating generally: **a deployment step that does not read back the
deployed state is a copy, not a deploy.** The failure mode is never the loud
one.

**F41 · The largest single source of `unknown` was settled by looking twice.**
A fleet-wide read across two machines returned 91 sessions, of which 10 were
`unknown` — and every one carried the same evidence: *no spinner line; composer
present and empty.*

That branch was written deliberately. From one capture, a session sitting at a
fresh prompt and a turn that began too recently to have painted its spinner are
byte-for-byte identical, and §5.6 says degrade rather than emulate. The
classifier was right to refuse.

But the refusal was permanent, and 11% of a fleet reading `unknown` is not a
safe default — it is the state a supervisor's rescue ladder triggers on, so
honest uncertainty at rest becomes intervention against sessions that are
merely idle.

What settles it is not a better screen-reading rule but a **second look**. A
turn that had just begun paints within a second; a screen unchanged thirty
seconds later was not mid-anything. The driver already remembers each pane
between observations — that is where §8's `since` comes from — so the
resolution costs no extra capture and never touches the session. F34's lesson
repeated: the answer was in a field that already existed.

Three details are load-bearing:

- **It resolves only toward less activity.** A screen that CHANGED between
  observations is left `unknown`, not called `working`. Content moves for
  reasons other than a turn, and the wrong direction here interrupts a session
  that was doing nothing.
- **A first sighting still answers `unknown`.** The floor is unchanged; only a
  comparison can lower it.
- **A failed capture yields no fingerprint.** Otherwise two consecutive
  failures compare equal and get read as a stable screen — F5's driver
  malfunction laundered into an observation about the session.

The general form: **when a single sample is genuinely ambiguous, the fix is
usually another sample rather than a cleverer reading of the first** — and the
sample you need is often one you already took.

**F42 · The glyph was an animation frame, and matching it was matching one
frame of five.** F41's fix left a residue of `unknown` on one machine, so the
next step was to open a pane and look. It was 21 minutes into a turn, with a
running status line on screen, and the classifier could not see it: the line
began with `✽` and the detector matched `✻`.

A sweep of every session on that machine found **five glyphs in use at the same
instant** — `✻ ✽ ✢ ✶ ✳` — because the leading character is animated. So a
session's status line was legible or invisible depending on which frame the
capture happened to catch, at random, refreshing several times a second. 16% of
one machine's sessions were `unknown` for this reason alone, and the number
would have moved on its own between any two readings.

This is F37 again, one level down, and the repetition is the point: **the
footer was decoration, and so was the glyph.** What the line is FOR is
announcing a turn, and the parts that carry that meaning — the ellipsis for
running, `for <duration>` for finished — were already being matched. The glyph
only ever needed to be recognised as *a symbol rather than text*.

Widening it immediately produced a second bug worth recording, because it is
the cost of every loosened matcher: the composer's own `❯` is a symbol too, and
sits below the status line. The old scan stopped at the first symbol-led line
it met and reported "found nothing usable", so **every screen went from
one-frame-in-five detection to none at all.** The tests caught it; the fix was
to scan for the status line's *shape* rather than stopping at the first
candidate. Chrome is full of symbols — `❯`, `⏵⏵`, `▸`, `⎿` — and a matcher
loose enough to survive an animation must not treat the first symbol it meets
as decisive.

Worth stating as a rule for anything that reads an interface with no
compatibility contract:

> **Every constant you match against is a bet about what will not change.
> Prefer the ones that carry meaning — a structure, a role — over the ones that
> carry style, because style is exactly what a UI is free to animate.**

**F43 · The attach hint immediately justified itself: the two machines do not
agree on where the binary is.** The first fleet-wide read carrying §2.8 hints
showed one machine answering `/opt/homebrew/bin/tmux` and the other
`/usr/local/bin/tmux` — different package-manager prefixes, because the two
hosts are different architectures.

A client composing its own attach command would have had to know that, per
machine, and would have been silently wrong on one of them the moment the fleet
stopped being homogeneous. The service knows because it is *on* that machine
and already had to resolve the binary to run at all.

Which is the general argument for putting this in the model rather than leaving
it to callers: **the facts a client would have to hardcode are exactly the
facts the machine already knows about itself.** Every one it hardcodes is a
place the fleet is not allowed to be heterogeneous.

**F44 · There are two absences, and one answer was being given for both.**
Writing the consumer-facing guide meant probing every endpoint as a client
would, and a single-session read for an id that does not exist answered
`200 dead`.

`dead` is a claim about history — it existed, and it ended. For an id the
machine has never had, there is no history, so the claim is manufactured. A
caller that mistypes an id would be told its session had **died**, which is
both false and alarming in a way that invites the wrong follow-up.

The driver could always tell the difference and was not asked to: it remembers
what it has seen, which is the same memory §8's `since` and §12's
reconciliation are built on. Seen and now absent is `dead`; never seen is
`not_found`.

Note where this was found. Not by a test, not by the implementation, but by
**writing the documentation for someone else** — and the same exercise is what
surfaced F38 one endpoint over. Explaining an interface to a stranger exercises
it differently from building it, because the builder knows which ids exist.

The original test had encoded the old behaviour under the name "absence is an
answer, not an error". That principle was never wrong; it was applied to a
question with two answers as if it had one — which is §5.7 turned inward, on a
rule §5.7 itself produced.

**F45 · Writing the client guide found three defects, and none of them were
findable from inside.** F44 was one. The other two were the same shape:

- **The nonce was undocumented on the wire.** `respond` accepts a nonce that
  makes an answer refuse rather than land on a question that changed underneath
  it — the entire protection §2.7's design exists for — and the HTTP document
  showed `{ "choice": 1 }` and never mentioned it. Every client written from
  that document would have been unprotected, and nothing would have failed
  until the day it mattered. `Response` also carried no JSON tags: decoding
  worked because Go matches field names case-insensitively, so the omission was
  invisible from the server while making it the one type in the package that
  would MARSHAL as `Choice`.
- **A peer's runtime id was reported as the empty string.** The peer names it
  in the very row the driver reads its capabilities from; the value was
  discarded and a placeholder `""` shipped. A client cannot use `?runtime=` to
  disambiguate a session on a peer if a peer's runtime is never reported.

Each was invisible from the inside for the same reason. **The implementer knows
which ids exist, which fields are load-bearing, and what the server will accept
— so the implementer never sends the request that exposes the gap.** Writing
the guide meant calling the API as a stranger: every endpoint, with wrong
inputs, reading only what came back.

The generalisation, which is now three findings deep (F38, F44, this):

> **Documentation for a consumer is a test suite that runs against the parts of
> a design tests do not reach — the affordances.** A test asserts that what you
> called does what you meant. A guide has to state what a stranger should call
> and what they will get, and the sentences that cannot be written truthfully
> are the defects.

**F46 · The client guide was tested by having someone build from it, twice.**
F45 argued that documentation is a test suite for the affordances. That claim
was itself testable, so it was tested: an agent was given the guide, forbidden
from reading any other file in the repository or calling the service, and asked
to implement a session-management client. It reported per-function confidence
and, more usefully, every question the guide had failed to answer.

The first run failed in one specific place. `create` — the operation the client
existed for — scored *low confidence*, because the guide said "see below" and
had no below. The implementer reconstructed a request body from the *read*
shape and guessed field names. Two of the guesses were wrong in the worst
available way: the server ignores unknown fields, so the create would have
half-worked, producing sessions named by the driver instead of by the caller,
with nothing failing.

The same run also found that a client had no documented way to learn **which
machine it is**. `/v1/machines` carries a `self` flag; the guide never showed
the response. The implementer therefore routed *every* attach — including local
sessions — through SSH to the machine it was already running on.

The guide was corrected and a second, independent implementer given the same
task. `create` moved from low confidence to "no gaps"; the attach path used
`self`; the code ran against the live service and listed 99 sessions, handled
emoji ids, distinguished alive from gone, and surfaced a permission error
verbatim.

Three things this technique is good at, which review is not:

1. **It finds absences.** A reviewer reads what is present. An implementer
   stops at what is missing, and has to say so.
2. **It grades by confidence, not correctness.** "I did this and I am not sure"
   locates a weak passage precisely; a correct-looking implementation hides it.
3. **It is honest about the reader's ignorance**, which the author cannot
   simulate. The author knows which ids exist.

What it does not test is judgement about the *host* language. The generated
client declared `local path=` in zsh, where `path` is tied to `PATH`, and
destroyed its own environment inside every request — a bug the guide could not
have prevented and should not try to.

**F47 · A subscription exhausted the machine it was watching, and the
incumbent supervisor read the result as "everything is gone".** A forgotten
client — one `curl` that outlived the shell that started it — held a
fleet-wide subscription for two hours. Unfiltered, so the driver opened one
control client per session: 62 of them on a 69-session host.

The cost was not paid where it was incurred. Each client is a connection to a
multiplexer server that launchers, supervisors and a human's terminal also use,
and that server has one descriptor budget shared by everything. It reached 262
descriptors and began refusing new clients. Every subsequent connection —
including a plain `list-sessions` — failed with *"server exited unexpectedly"*,
while all 69 sessions and their agents were alive and healthy.

**The incumbent supervisor then logged: `MASS-VANISH BURST — 67 sessions gone
in one tick with no paired kill`.** It had asked, been refused, and recorded
the refusal as an observation about the world. Its own guard — a threshold on
implausible disappearance — is the only reason it paused instead of reaping 67
live sessions.

Three lessons, and the middle one is uncomfortable.

**1. This is §5.7 with real consequences, and it is the strongest evidence in
this document.** Asked the same question in the same conditions, this service
answered `unreachable` carrying the peer's own error text, and its client
printed *"sessions there are NOT shown and are NOT known to be gone"*. The
distinction this specification is built around is not academic: one system
concluded the machine was empty, the other concluded it could not see. Only a
threshold heuristic stopped the first from acting on it.

**2. The design that caused it was already documented, and documenting a cost
is not bounding it.** §5.5's "a vague subscriber pays" was written, measured
(26 clients, 26 MB, released on disconnect) and published in the client guide.
Every word was true and it still took the machine down, because *"the
subscriber pays"* was false: **the subscriber pays in a resource the machine
shares with everything else on it.** A cost borne by a shared substrate is not
a cost, it is a hazard, and hazards need bounds rather than documentation.

**3. Bound the accumulation, not the snapshot.** The obvious cap is on the
initial pass. The path that matters over hours is the one that attaches to
sessions appearing *later*: it bounds the fleet's accumulated history rather
than its size at any instant, and capping only the first pass would have made
the leak slower instead of impossible.

The cap is 16 per subscription, and it costs correctness nothing, because
notifications here are triggers rather than data: any one of them causes a full
enumerate-and-diff across every session. Verified while capped — a session
created afterwards, outside the watched set, still produced `created`, `state`
and `closed`. What degrades is latency on quiet sessions, and the cap is
logged rather than silently applied.

> **A limit that only appears in documentation is a limit the system does not
> have.** If exceeding it damages something outside the component, the
> component must refuse, not describe.

**F48 · A convenience field became injectable twenty minutes after it
shipped.** §2.7 gained `kind` so a client could auto-answer questions it
recognises without matching prose itself — the matching quarantined in one
place, failing to empty. Sound reasoning, and the first live read mislabelled a
**ship decision** as `bypass-permissions`.

The trigger was in the question text, written by the agent:

> "…No auth **bypass**, all 9 security fixes verified real, 29/29 green…"

The classifier had joined question and options and matched a substring. A
client filtering on `bypass-permissions` to auto-answer would have answered
somebody's merge decision.

**The distinction that was missing is who wrote the words.** A runtime dialog's
options are fixed strings the runtime emits. A question is written by the
agent, and the agent writes whatever it likes — so matching it is not merely
fragile, it is **injectable**: an agent that writes "resume from summary" in
its own question could have its decision auto-answered by any client that
trusts the kind. Classification now reads the runtime's option text only.

Two further rules fell out of the same fix:

- **All needles must land in ONE option.** Spread across the set — "Resume the
  deployment" plus "Show me the summary" — they are a coincidence, not a
  question.
- **An agent's own question is disqualified structurally.** When an agent asks,
  the runtime appends affordances no runtime dialog has (an option to type
  freely, one to chat instead). Their presence ends classification rather than
  being weighed — which is a structural tell, not more prose.

Worth stating because the failure direction inverted: every other finding here
is about degrading to `unknown` too readily. This one degraded to a **confident
wrong label**, and confident-wrong is the direction that gets acted on.

> **When a field exists so that automation can act on it, ask who authored the
> bytes it is derived from.** Data an agent controls can be shaped to trigger
> whatever the automation does next.

**F49 · The runtime does not echo a long message, so confirming delivery by
reading it back fails on exactly the messages worth sending.** F33's rule —
confirm on screen before submitting — has held since it was adopted. The first
time a genuinely long message was sent to a live session it produced:

    outcome: unknown
    reason:  text was delivered to the composer but did not render in time to
             be submitted safely; it is sitting there unsent

The text was there. The composer read `[Pasted text #1 +8 lines]`: a
**multi-line paste is collapsed into a summary**, so the bytes just delivered
appear nowhere on screen, and a confirmer looking for them waits out its window
every time.

The failure was safe and honest — it said precisely where the text was, which
is why it took one capture to diagnose — but it would have stranded **every**
multi-line message, and long messages are the ones with something to say.

The collapsed marker is itself positive evidence: it says the composer accepted
a paste. So it is accepted, and matched **structurally** — a bracketed marker
on the composer line naming a count of lines — rather than by its wording. The
runtime is free to reword "Pasted text"; it is not free to stop saying how many
lines it swallowed, because that is the only thing the summary is for.

Worth noting what this is an instance of. Every previous finding about reading
a screen was about the screen being ambiguous. This one is about the screen
being **incomplete on purpose**: the interface deliberately does not show what
it holds. A verifier built on "read back what you wrote" has no answer for an
interface that summarises, and the fix is to recognise the summary rather than
to demand the text.

> **When you verify by reading back, ask what the interface does with inputs
> too large to show. Every UI has a threshold beyond which it stops echoing and
> starts describing.**

**F50 · A session with no quota left reads as the most available thing on the
machine.** A usage-limited session paints exactly like a healthy one waiting for
work — the notice, then an empty composer, no spinner. The classifier had no
rule for it, so the second-look resolution landed on `idle` with evidence that
was true and entirely misleading: *no spinner, and the screen is unchanged*.

`idle` is not merely an under-description here. It is the one status that means
**available, send it work** — so a supervisor picking the least-loaded session
preferentially chooses the ones that cannot do anything, because they are the
stillest things on the machine. Nothing self-corrects either: the block clears
only when a human waits it out or switches accounts.

Reported as `waiting_input` with the limit named and the reset time when the
screen states one — **which was wrong, and corrected within hours by F52**:
§2.3 has had `quota_blocked` since the first commit, and no driver had ever
produced it. The reasoning below about not adding a status member was sound
and rested on a false premise, because nobody checked the enum.

**The detection rule is the interesting part.** After a resume the runtime
re-renders the transcript, so an old limit notice scrolls past again with the
session's later work beneath it. A tail window of two or three lines reads that
as blocked. The only formulation that survives replay is the one an operational
runbook had already written down for humans: **judge by the LAST live line** —
anything printed after the notice means the session carried on, and the notice
is history.

Worth noting where the rule came from. It was not derived; it was **already
written**, in a runbook telling an operator how not to be fooled. A service
absorbing screen-reading from humans should read what those humans wrote down
about being fooled, because they have been fooled longer.

**F51 · A turn that died looks exactly like a turn that finished.** A live
session was reported stuck. Its pane:

    ⏺ API Error: 529 Overloaded. This is a server-side issue, usually
      temporary — try again in a moment.
    ✻ Sautéed for 3m 24s
    ❯

The service said `idle` — *"spinner line in finished form; composer empty"* —
which was true and useless. The turn had **died**, its work was abandoned, and
`idle` is the status that means *available, send it work*.

**Neither classifier caught it, and the supervisor next door has a detector for
exactly this class.** Its stall rule looks for a session that stopped while
BUSY; this one settled its status line into the tidy finished form first, so it
read as a clean end. In 86,723 shadow comparisons there was not one `errored`
classification from either side.

This is the third member of a family, and the family is worth naming more than
any of its members:

| the session | how it paints | the truth |
|---|---|---|
| out of quota (F50) | idle, empty composer | cannot proceed at all |
| turn died on a server error | idle, finished spinner | its work is abandoned |
| message stranded (F49) | idle-ish | what it was told never arrived |

> **A session that failed and a session that succeeded end the same way: quietly,
> with an empty composer.** Every "the agent is stuck" report so far has been an
> instance of that, and the screen alone cannot separate them.

**The fix deliberately did not touch the status.** `idle` is honest here — the
session is up and will accept input, and unlike the quota case any caller can
resume it by sending anything. Reporting `waiting_input` would have been wrong
twice: nothing is being asked, and no human is required.

What was missing is not the current state but a fact about the **last turn**,
so §2.3 gained an optional `lastTurn` — outcome, the runtime's own words, and
whether the runtime itself called the failure temporary. `retryable` is read
from what the screen SAYS rather than inferred from a status code, because
deciding which of somebody else's error codes deserve a retry is exactly the
policy this service refuses to own.

The general rule, which is the third time a variant of it has been recorded
here: **when a status cannot express something without lying about the present,
the missing thing is usually history, and history belongs in a field.**

**F52 · The status I decided not to add had been in the type since the first
commit.** F50 reported a quota-blocked session as `waiting_input`, and the
reasoning was explicit: *"adding a status member would have been a breaking
change for every client to express something an existing member already
covers."*

`quota_blocked` was already there. §2.3 has listed it since the spec was
written — *"alive but refused by its provider"* — §8 gives its transitions
(`working → quota_blocked`, `quota_blocked → working | idle | dead`), the Go
type declares and validates it, and **no driver had ever produced it.**

So the trade-off was argued carefully and against a false premise. Nobody
checked the enum. And `waiting_input` was never quite true here: that status
means blocked on a HUMAN, and a quota block is waiting on a clock or an
account — no answer from a caller unblocks it.

The cost compounded, which is the part worth recording. Reporting quota as
`waiting_input` gave that status a third meaning, which created a real
ambiguity, which needed a new `waitingOn` field to resolve — a field, its
constants, its tests and its documentation, all to disambiguate a status that
should never have carried the meaning. Correcting the status left `waitingOn`
doing the one job that genuinely needs it: separating a question to answer
from text nobody submitted.

> **Before deciding what a design cannot afford to add, check whether it is
> already there.** A closed set that nothing produces is invisible in every
> way except the one that matters — it is in the contract, and clients are
> entitled to it.

The general shape has a name here already: this is the same failure as F34,
where the answer was a field that had been filled with nil the whole time.
Twice now, the fix was to use something the design had and the implementation
had forgotten.

**F53 · Loosening the glyph test cost a second false positive, and this one
only a live session could find.** F42 widened spinner detection from one
character to "a non-ASCII symbol, a space, a capitalised word, and a tense
marker", because the glyph turned out to be animated. The composer's own `❯`
immediately met that description — caught by tests, fixed, recorded.

The runtime's **welcome panel** meets it too:

    │         Opus 5 · Claude Max ·          │ Fixed worktree-isolate… │

Box-drawing `│`, a space, a capitalised word, an ellipsis. So a session sitting
at its own splash screen classified as `working`, and stayed that way — the
panel does not change, so nothing ever re-classified it.

Box drawing and block elements are now excluded: they are chrome, never a
status glyph. But the lesson is about how it was found, not what it was.

**No fixture contained a splash screen**, because every fixture was captured
from a session that had been running for a while. The test suite could not have
caught this, and did not; it took creating a session and watching it boot. The
same is true of the earlier one in this family — the `❯` case was caught by
tests only because the composer is in every fixture.

> **A test suite built from captures of steady state cannot see the states a
> system passes through on the way there.** Startup screens, first paints and
> transitional panels are exactly where a screen-reader is least tested and
> most wrong.

**F54 · The condition lasted four days; our detection lasted one screen.** An
account hit its weekly limit and every autopilot session on that machine
stopped. Hours later, measured live:

| | |
|---|---|
| sessions on the machine | 51 |
| panes still showing the limit notice | 2 |
| sessions we reported `quota_blocked` | **0** |
| sessions we reported `idle` | **48** |

F50 taught that a quota-blocked session must not read as `idle`, and F52 moved
it to the status the spec had defined. Both were about the instant the notice is
on screen. **Neither noticed that the notice is transient and the condition is
not** — the runtime prints it once, anything else printing scrolls it away, and
the account stays refusing for days.

So the fix worked exactly as designed and protected almost nothing. A
supervisor reading the fleet would dispatch to 48 sessions that could not run,
which is the failure F50 was written to prevent, arriving by a different route.

**A usage limit is a property of the ACCOUNT, not of a pane.** It is now
remembered per machine, persisted (a weekly limit outlives any restart, and
restarting is how this service is deployed), and applied to sessions that would
otherwise read `idle`. Only `idle` is rewritten: a session mid-turn, at a
prompt, or holding unsent text has a more specific truth observed just now, and
a remembered fact must not overwrite it.

**It clears on evidence, not on a clock.** An ANSWER proves the account works —
a turn the account served, recorded after the refusal, in any session's record
on the credential (#621). A session merely observed WORKING is not that answer:
a spinner is a turn that only just started, and a retry a still-refusing account
will fail looks the same; where no record store exists, a turn this driver saw
begin after the refusal and then finish clean stands in for the record. The
scraped reset time is deliberately not used to expire it (#623 later read the
record's own words into `resetsAt`, which still expires nothing)
— a supervisor next door parsed the same line into `"Aug 10 at 12am
(Asia/Tokyo)      /usage-"`, with the next widget glued on. That hint is worth
showing a human and is not worth acting on, so it travels as a field a caller
may display and must not parse.

> **Ask how long the condition lasts, then ask how long its evidence stays on
> screen.** Where those differ, reading the screen answers a question nobody
> asked — and a detector that is right only while the announcement is visible
> is a detector that is wrong for as long as it matters.

**F55 · F54's fix was correct and still reported 48 sessions idle.** Deployed,
verified on the machine that inspired it — and the peer, the one actually
blocked, did not move. The reason was a line of code written before a lesson
this same file had already recorded an hour earlier: the notice was matched only
as the LAST live line. On the real screen it never is.

```
  ⎿  You've hit your weekly limit · resets Aug 10 at 12am (Asia/Tokyo)
     /usage-credits to finish what you're working on.
  ✻ Churned for 15s
```

The runtime prints the notice, finishes its own sentence, then settles its
status line — precisely the shape `lastTurnFailed` was written for. **A finding
recorded in prose does not propagate to the code that needed it.** F54 widened
where the fact lives (pane → account) and left untouched where the fact is
*seen*, and one unexamined line kept the whole mechanism at zero.

What separates a live block from a replayed one is what comes AFTER: a session
that carried on has agent output below the notice, and agent output carries the
response bullet. Chrome does not. So the window is eight lines and the divider
is the bullet. Two bugs fell out of looking: scanning upward met the
continuation line first, matched it, and returned — finding the block and
discarding the reset time, the one detail an operator wants.

**A third came later: output from BEFORE the refusal** (muster#826). The scan
met the earlier answer's bullet after it had found the notice, and threw the
notice away, so a session that answered once and was then refused read `idle`.
The bullet ends the scan and keeps what was found below it — but only a refusal
the runtime drew itself: a row under its result gutter `⎿`, opening "You've hit
your" or "You've reached your", with no spinner running. Past a bullet the other
rows can be the agent's wrapped prose or a tool's output, and either can talk
about a usage limit.

**The bullet is two glyphs, one per platform** (muster#827). The recordings this
driver was built on, from macOS, have `⏺`; runtime 2.1.358 on Linux draws `●`
for the same rows. A driver that knows one reads every old notice on the other
platform as a live block, returns no text above an open question, and reads an
answer that merely mentions a usage limit as a refusal. Both are read, with one
difference: `●` counts only in the first column, where the transcript draws it.
The runtime also uses that glyph in chrome — the effort indicator
`● high · /effort` is right-aligned just above the composer, the first row the
upward scan meets on a refused screen. An earlier character was already chrome
here (F42); matching this one at any indent would report a refused session as
idle.

**With reduced motion the status line opens with that glyph too** (muster#832).
The running line is then `● Nucleating…` in the first column instead of an
animation frame; the finished line keeps its own glyph. Unread, a turn in
progress is `unknown` and then `idle`. Admitting `●` as one more status glyph is
not enough, because an answer can be worded exactly like a status,
`● Done, now checking…`. Paint tells them apart: the status line's words are
drawn in the glyph's own colour, and a row the agent wrote is not. Where the
bullet has no colour, only one word and its ellipsis, or a phrase with the
elapsed time after it, is read.

**One animation frame of the spinner is an ASCII `*`** (muster#839), about one
capture in eight of a running turn on the Linux runtime measured. ASCII
punctuation is not admitted as a status glyph, because prose rows open with it,
so on that frame the upward scan passed the running line and a session with a
finished turn above it read `idle`. The row is read on its own terms: it opens in
the first column, where nothing the agent wrote is drawn, and its verb is painted
in the glyph's own colour. A shimmer repaints a few letters at a time, so one
letter in that colour is enough. While a tool runs the whole verb flashes another
colour than its glyph (muster#1011); such a row is read when every letter is
painted and the elapsed time is in the brackets after the ellipsis, after a note
if the runtime puts one there. With no colour on the glyph, that time alone
decides. The few frames a turn draws before it counts any time are then missed,
with no colour or in a flash.

**While the reply streams there is no status line at all** (muster#1011), for
seconds at a time: the screen read `unknown`, or `idle` under an earlier finished
line. The mode indicator under the composer offers `esc to interrupt` while a
turn runs and drops it when the turn ends, with a background shell or agent still
running too, so it is a second witness that the turn is running. Only the
indicator row is read, the one that opens with a mode's glyph and name: the
transcript, a user's statusline and the background agents' list hold words that
are not the runtime's.

**While a request is retried, a countdown stands where the status line was**
(muster#835): `✻ 529 Overloaded · retrying in 3s · attempt 4/10`, or `✻ Waiting
for API response · will retry in 4m 11s · check your network`. The turn is still
running. Neither is a status line by shape: the first opens with a digit, and the
second carries " for ", which read it as a finished turn and the session as
`idle`. The countdown is what is read, not the words before it, which say what
failed. The row wraps on a narrow pane, 80 columns being the size a session is
created at, so it is read together with the indented rows under it, and before
any of them: the runtime's note under the row opens with a symbol and a capital
too.

**And the same corroboration must run in reverse.** A notice sits on screen long
after the limit lifts, because nobody types into a session that refused them, so
nothing overwrites it. Measured on a working machine: two sessions reporting
`quota_blocked` from expired notices while two others on that account worked. A
session working NOW outranks a screen that has not changed since it was refused
— when no account-level block is in force to be that notice's reason; with one,
only a turn the account served ends it (#621) — the same divider as above, with
the evidence in another pane instead of a lower line.

> **A rule about freshness needs a clock on both ends.** F54 asked how long the
> condition outlives its evidence. It did not ask how long the evidence outlives
> the condition, and both errors put a session in the wrong state.

**F56 · The supervisor learned one fact 48 times, and never concluded it.** The
same outage, from the consumer's side: autopilot recorded 48 stall reasons and
never formed the single statement that explained all of them. It could not.
Nothing told it — it learned by dispatching work and watching it fail, so every
discovery cost a session already sent.

Reporting state correctly is necessary and does not fix this. A scheduler that
must POLL to discover it is refused has already paid before it can act. So the
account's state is now an **event** — `machine.quota`, the only event here whose
subject is not a session, and the only one whose right response is to stop doing
something. It fires at the transition, announces a block already in force to a
subscriber that joins mid-outage, and retracts explicitly rather than by
silence.

The honest limit, searched for before it was assumed: **there is no advance
warning to escalate on.** Three corpora, chosen because they fail differently —
400 lines of scrollback across 51 panes on two machines (what is on screen now),
the runtime's own on-disk state (which records the rate tier and never
consumption against it), and 475 session transcripts from the preceding three
weeks (what was ever on screen). No approaching-limit notice in any of them.
The runtime does not warn, it refuses, so the first refusal is the earliest
signal that exists.

This is worth stating as a negative result rather than a gap, because the
tempting response to "escalate before the limit" is a detector for warning text,
and the text is not there. A margin has to live in the scheduler's own dispatch
budget. What this service can honestly offer is the transition, delivered the
moment it happens, to something that has not yet spent a session finding out.

**F57 · `unknown` was excluded from the account block for being a truth. It is
the opposite.** F54 rewrote only `idle`, reasoning that any other status "has a
more specific truth to tell". That is right for `working`, `waiting_input` and
unsent text, and exactly wrong for `unknown` — which is this driver stating it
could not determine a truth at all (§5.7).

The cost was visible within a minute of watching the blocked machine: four
sessions flapping `unknown` → `quota_blocked` → `unknown` across consecutive
reads. Their panes redraw a footer counter, so the screen digest changed, so
the ambiguity that resolves to `idle` never settled — and a session that never
reaches `idle` never reached the rewrite. Eight spurious state events per cycle
on a fleet where nothing was happening.

> **A rule that lists which states outrank a remembered fact must say where
> `unknown` sits, explicitly.** It reads like a status and behaves like one in
> a switch, and it is the one value in the set that asserts nothing — so every
> precedence rule written without naming it will place it wrongly, in whichever
> direction the code happened to fall.

> **When a consumer must ask to find out, the answer arrives after the cost.**
> A fact worth acting on is worth pushing — and reporting it accurately N times
> is not the same as telling someone once.

**F58 · A capability answer correctly labelled `observed` at the moment it was
cached stayed labelled `observed` forever, because nothing ever asked again.**
D3 (§4.3) fixed the label separating "nobody has told me" from "supports
nothing" — but `source: observed` only asserts that the driver these
capabilities describe reported them *at some point*, and the remote driver's
one and only probe ran at peer registration. Under a keep-alive supervisor
that process lives for weeks, so the assertion's actual shelf life was "until
someone happens to restart the machine reading it" — unbounded in practice,
and the wrong machine to look at besides: the workaround is a restart of the
*observer*, which is right about itself and wrong about its peer, not of the
peer everyone would think to check first.

Two bad states came out of the same root cause, reproduced on purpose rather
than found by accident:

- A capability-adding release, deployed peer-second per the documented order,
  leaves the peer that upgraded *first* describing the second one exactly as
  it was before the release — `observed`, and inverted on both flags that
  gate behaviour.
- Restarting the observer *after* the peer had already upgraded produces the
  opposite failure: capabilities never populate at all, labelled `assumed`
  honestly, and — this is the part that would not have been guessed — that
  never converges. A create (`201`), a keypress (`200`), two guarded refusals
  (`409`) and a close (`202`) all reached the peer's driver and came back
  with a domain answer in between, and not one of them touched the cache.

The instinct the first bad state suggests — schedule a re-probe — turned out
to be the wrong fix to reach for. What resolves both bad states is not a
timer nobody would tune correctly anyway, but the fact already sitting in
every one of those five successful calls: **an ordinary verb that returns a
domain answer is proof of exactly what a capability probe is trying to
establish**, obtained for the cost of a request that was going to be made
regardless. The fix piggybacks on it — refresh when the cache is unseen or
past a bounded age, off the back of whatever operation a caller happened to
send — and adds a synchronous degrade to `assumed` past that same bound, so
the first bad state cannot recur even in the gap before a refresh completes.

> **An `observed` label answers "did anyone ever tell me," not "is this still
> true."** The two questions coincide at the moment of observation and
> silently diverge afterward, for exactly as long as the cache lives — which,
> for a value nothing ever re-checks, is the life of the process. A label
> that means the first thing will eventually be read as meaning the second.

**F59 · A runtime taking the whole screen reads exactly like a pane running
the wrong thing, and both refusals a caller could try next assert a cause
neither one had actually established.** #48 asked whether a control-channel
command raises a *prompt*; it does something the model handles worse. The
runtime takes the whole screen — the composer disappears along with
everything else the classifier reads by — and the driver loses its anchor
entirely rather than seeing a dialog it merely fails to recognise.

Measured live, not reproduced from a description: a session sent its own
control-channel command, settled through `starting` while young, and then —
still with no composer — crossed into `unknown` with an evidence sentence
that named one cause of the missing composer as though it were the only one:
*"pane may not be running the expected runtime."* The runtime was running
exactly the expected thing. It was showing a screen the classifier has no
furniture to read.

Both refusals a caller would reach for next made the same mistake in the
opposite direction — not silent about the cause, confidently wrong about it:

- `input` said the runtime "is still starting or is not listening." It was
  listening, to a dialog.
- `respond` said a keypress "would be consumed by whatever it is doing
  instead." What it was doing was waiting for exactly that keypress.

Each message is correct for the failure it was written for and false for
this one, and a session in this state was unreachable by both text verbs at
once — `keys` (#49/#50) is the only surface that reaches it, and nothing in
any of the three responses said so.

The fix does not add a new status or a `PromptKind` — there is no
options-prompt here to classify, and #48 already warned that inventing one
is how a name gets added that nothing emits. What it adds is honesty about
what was actually established versus guessed, using a discriminator this
codebase already had rather than a new detector: `young`, the same signal
`starting` vs. `unknown` uses for the identical shape one branch up. A young
pane with no composer reads as starting, unhedged — that guess is earned. An
old one now names both real explanations instead of picking the one that
makes the pane sound broken, and both text-verb refusals point at `keys()`
once age stops making "still starting" the likely story.

> **A refusal that names a cause it only inferred teaches a caller the wrong
> lesson as confidently as one that names no cause at all.** `unknown`
> saying nothing would have been honest; `unknown` naming the wrong thing
> sent whoever read it looking at the pane instead of at the screen it was
> actually showing.

**F60 · A menu without numbers was a menu nobody could answer.** Every prompt
the detector had recognised since F37 was found by its numbered options. The
folder-trust question, on a session created in a directory outside every
trust root, now paints with none (`❯ No, exit` / `Yes, I trust this folder`
under `Enter to confirm`), and in the reverse order from the numbered form
this driver's fixtures held.

Measured through the service, not a bare multiplexer (#171): the state read
said `unknown` (the dialog's top rule, with no marker row above it, read as a
clipped composer), `respond` refused because nothing was being asked, and
`keys` refused on the clipped composer. All three verbs were closed at once,
so a caller that had consented to trust sat on the screen until a person
cleared it at the pane. Pressing keys into a scratch session answered the
second half of the question: a digit changed nothing (the screen digest was
identical), `Down` moved the highlight, `Space` changed nothing, and `C-m`
confirmed the highlighted row.

So an unnumbered menu is now recognised by layout (a runtime footer, one
block of two or more rows directly above it, exactly one highlighted, the
rest indented to its text column), and every piece is required, because each
alone is paintable by transcript. `respond` delivers the same 1-based choice
differently there: arrow presses, then a read proving the highlight arrived,
then `C-m`. If the highlight does not arrive, nothing is confirmed.

> **An answer's index is part of the contract; the keys that deliver it are
> not.** #168 had just measured that a digit commits on a numbered menu. The
> same digit on this menu is inert, so a delivery rule measured on one shape
> of menu is evidence about that shape only.

**F61 · A multi-select question could be ticked but never answered.** On a
question asking for several options, `respond` with a `choice` flipped one
checkbox and reported `submitted` — the flipped tick changed the option text,
so the nonce changed, and "the prompt changed" read as "the prompt cleared".
The control that finishes the question is not an option at all: a `Submit`
tab in the dialog's tab bar, reached by arrow key. The question stayed open
until a person pressed keys into the pane (#176).

Measured live, on a single-question and a two-question dialog: the boxes
paint as `[ ] Label` / `[✔] Label`, and the free-text row carries a box too; a
digit flips that box without moving the highlight or advancing; `C-m` flips
the highlighted box; `Right` moves to the next tab with the ticks kept, and
after the last question that tab is the same review screen #159
recognised, whose `1` hands the answers over. And one trap: `Right` is
swallowed while the highlight sits on the free-text row, the unnumbered
`Submit` row below it, or the chat row — the text field keeps focus — and so
is a digit, which is TYPED into that field instead of flipping a box. The
unit model missed the second half; the live end-to-end run caught it, and
the per-key read-back turned it into an `unknown` with nothing further sent.
So the driver first walks the highlight up onto a checkbox, one press at a
time, before any other key.

So a multi-select question is now reported (`multiSelect`), answered with a
set (`choices`) that names the end state rather than the moves, and advanced
one step — never confirmed. A single `choice` on a checkbox, and accepting
the highlighted row, are refused instead of reported as answers.

> **A changed nonce proves the screen changed, not that the question was
> answered.** `respond` read "different prompt" as "cleared", which is right
> when a digit commits and wrong when it toggles. The receipt was built on the
> first kind of menu and trusted on the second.

**F62 · A question drawn beside a preview pane was read as its labels plus the
box, and the usual keys recorded the wrong answer.** When a question's options
carry a preview, the runtime draws the list and a box side by side. Read whole,
every option row was its label, padding, and that row of the box — 64 to 73
characters each, on a measured run — the question was the tail of the agent's
own prose plus the tab bar plus the question, and the nonce changed each time the
highlight moved, because the box repaints with it. `respond` sent a digit and
got `unknown`: the answer did not land (#204).

Measured live on one runtime build, in a disposable session: a digit only MOVES
the highlight on this layout, and Enter commits the highlighted row. The old key
shape — the digit and Enter in one call — recorded the second question's DEFAULT,
not the digit, and reported `submitted`: the runtime kept one of the two keys.
Three `Down` in one call moved one row. One key per call worked every time. A
single-question dialog has a lone `☐ Header` chip where a multi-question one has
the tab bar, a long label wraps inside the list column, the box can be shorter
than the list (option 4 hangs below its bottom border), and a preview taller than
24 lines is clamped with a divider row — 27 rows of pane, which pushed the option
list out of the classifier's window and made a blocked session read as `idle`. A
question has at most four options.

So the classifier reads the list column alone (the pane is found by its closed
box beside an option, and cut at the gap in front of it, never at a column: a wide
character takes two screen columns and a capture emits it once), widens its window
to the pane's top, keeps the header out of the question and puts it, with the
current tab, into the nonce. `respond` moves the highlight, reads it back, and
only then confirms, one key per call.

> **A key's meaning belongs to the layout, and several keys in one call are not
> several keys.** #168 measured that a digit commits; the same digit here only
> moves. And "the prompt changed" read as "my answer landed" for the third time
> (#176, #168 before it): the receipt was correct only while every layout
> behaved like the one it had been built on.

**F63 · A card that pushes the composer off a short pane read as "idle" and
refused every send as a startup problem.** The runtime's feedback-draft card is a
notice of about seven rows above the composer. On the 24-row pane a created session
gets, the composer's closing rule and mode row fell below the pane, so the screen
ended on the composer's opening rule and its prompt row. `composerSpan` takes the
last rule on screen as the closing fence, walked up from the labelled opening rule,
met the card's bottom border before any prompt row, and ruled the composer
*absent*. Two readings then disagreed about the same screen. The state read went
through the finished-spinner branch, which never looks at the composer, and said
`idle` with the composer empty. The send path asked whether a composer was painted,
said no, and refused with a message about a runtime still starting or showing a
full-screen interface — which also pointed the caller at `keys`, where Escape on
an empty composer dismisses the draft. A supervisor's pings were refused eight
times, identically, and it backed off; the session sat with the card up for hours
and nothing on the API said why or who could clear it (#215).

Read out of the runtime's own binary: the card is non-modal. Its keys are read
through the composer's input value and act only while that value is empty, so on a
taller pane a message is delivered normally and the session really is idle. That
is why the card is a prompt only while it hides the composer, and why the refusals
under it now name it. Two hazards the same reading turned up are guarded: a message
that is only `1`, `2` or `0` would be read by the card as its shortcut (send
refuses it), and the card's body — the agent's own draft — sits exactly where the
usage-limit and failed-turn scans read the runtime's notices from, so those scans
now end above the card.

> **When one screen has two readers, they must not be able to disagree about
> whether a composer is there.** The state read and the send gate each had a
> private answer; a screen the classifier had not seen was the first place they
> differed. What is left of the disagreement — a composer whose closing rule is
> merely cut off the bottom of the pane still reads as absent for `keys` and
> `discard` — is recorded on #215 as a follow-up, not fixed here.

**F64 · The feedback card's other states were the same false idle, and one of them
sent a key that could send.** #215 recognised the card by its key row alone, and the
card is one box whose status text changes as it is answered. Captured on real 80-by-24
panes — with the send held or refused at a local proxy so nothing was submitted —
the send confirmation, the sending line and the send error, and the `/feedback`
panel `1` opens, were each answered wrongly — `idle` with the composer empty until
#216, `unknown` with evidence calling them a full-screen interface since — and
every send was refused as if the runtime were starting. The confirmation and the error wrap and are a
row taller than the key row, which pushes even the composer's `❯` row off the bottom;
the panel replaces the composer outright. The panel was the sharper case: with no
composer to find, `keys(Enter)` passed every guard, and on the panel's editor
Enter sends the draft with the conversation attached (#217).

Two premises did not survive contact with a screen. Escape on the card does not
dismiss the *draft* — only the card; the draft stays queued — so guarding it was
weaker than it looked. And the redactor that prepares captures for a public corpus
kept a tool call whole when its arguments said "for", because `statusLine` is a
shape and the tool call is drawn behind the same bullet (ADR 217; the redactor now
takes the bullet first).

> **A state you have only read the words of is a state you have not seen.** The
> binary holds a notice's wording, not its wrapping, the row a key hint lands on, or
> how many rows it takes. Get every state onto a screen before recognising any of
> them, and when reaching one has an external effect, find the seam that stops the
> effect and leaves the screen — and test the seam before pressing the key.

**F65 · The account was blocked; 97 sessions said *I* was.** #621 got the block
right and applied it to every session on the credential — which is what an
account-level fact should do — and then let each of those sessions report
`quota_blocked`, the status that reads *this session cannot work*. Measured on
the machine that prompted this:

| | |
|---|---|
| sessions reading `quota_blocked` | **97** |
| sessions with a refusal in their own record | **2** |
| sessions the runtime had actually refused | **2** |

The block was true 97 times. The refusal was true twice. A supervisor that read
per-session `quota_blocked` as "this session is stuck" was wrong 95 times, and
one that read it as "the account is blocked" was right — but got its answer 97
times, from a field that says nothing about the account. **A fact about a whole
credential does not become 97 facts about sessions by being copied onto each of
them.** It becomes one fact with 97 readers.

So the block stays the credential's — `sources[].quotas`, `machine.quota`, and a
`quota` annotation on each session on it — and `status: quota_blocked` narrows to
the session whose own record was refused. The annotation carries the two things a
reader now needs to tell the cases apart: `quota.cutOffAt` present means *this
session* was refused, and `quota.lifted` means the account recovered while this
session's own entry stands. A client written for the old shape, which read
`quota_blocked` for the account, reads `quota` and keeps working; the session
status simply stops over-claiming.

> **A fact that applies to many things is not many facts.** Copying an account's
> state onto each session on it multiplies the report without adding information,
> and turns one wrong read into as many wrong reads as there are sessions — 2
> findings into 97. Keep the fact at the level it is true of, and let the thing
> that is not itself in that state say so.

**F66 · A long session title made the input box disappear.** The runtime prints
a session's title inside the rule above its input box. A conversation copied to
another account is named after its first prompt, so the title can be wider than
the pane; the runtime cuts it short and the row keeps one rule rune. The rule
test wants three, so the row above the prompt row was "not a rule" and the
composer read *absent*: a healthy, empty session refused every input, unsent
text in the box went unseen, and a rename could not be delivered to shorten the
title that caused it. Measured on a live runtime (2.1.352 and 2.1.358, 80×24):

- the title row is `" a long title… ─"`, painted in the colour of the box's
  closing rule, or over that colour for a session given its own;
- the box's prompt row is its marker followed by a **no-break space**; a menu's
  highlighted option uses the same marker and an ordinary space;
- a box scrolled past its first rows puts the title beside the scroll label,
  `"─── ↑ 14 more  a long title… ─"`, or after a run of rule for a short one.

The rule test is unchanged, because it also bounds dialogs and notices. The row
directly above a prompt row, and only that row, is additionally accepted when it
carries those marks. Without them the verdict is *clipped* when the rest of the
box is there, and *absent* only for a shape that is not an input box. The same
row is skipped by the readers of the transcript above the composer, because a
title is a person's words.

"Clipped" does not say which rows are the box. When the top row is the unproven
one, or the pane's bottom edge cut the closing rule off, the transcript above is
on screen and none of the rows may be taken for the box: a delivery is not
confirmed on them, before Enter or after it. Without that rule an earlier
paste's row in the transcript read as this delivery's own, and Enter was pressed
on a screen nobody had identified.

**F67 · The cursor made an empty box's hint read as a draft.** F31's rule was
that a hint is told from typed input by paint alone: every visible letter of it
is muted. After a failed turn the runtime draws its cursor over the hint's first
letter in reverse video (SGR 7), at normal intensity, so one letter was not
muted and the box "held unsent input": every input was refused on a session that
had typed nothing. Measured on 2.1.358 in five themes; the rest of the hint is
dim in the dark ones and grey in the light ones. The one letter is excused only
when it is first, in reverse video, followed by muted text, and on the session's
own input row, whose marker is followed by a no-break space: the runtime's agent
view paints its box the same way behind an ordinary space, and Enter there starts
another session. A draft with the cursor on its first letter is painted normally
after it, and a one-letter draft has nothing after it. A typed letter with a
muted suggestion after it would read as empty; the runtime could not be made to
draw one.

**F68 · A dialog read the session's title as its own.** The title row of F66 is
drawn under question and permission dialogs too, as the pane's last row, where it
tops nothing. A title opening `❯ 1.` or `4.` hid a permission prompt altogether,
and its words could have been taken for a footer or a countdown. An untitled
session draws no row there, so the row is dropped where a screen is built and no
reader of a dialog sees it. It is recognised by position: the last row, ending in
a space and one rule rune, under the dialog's key hint with at most blank rows
between (measured: the review screen keeps two), or under the review screen's two
options on a build that draws no hint there. The multi-select hint and the plan
approval's carry none of the menu footers, so the hint is also known by the way
it ends, "· esc to cancel". A narrow pane wraps a hint over two or three rows, so
the last two are also read as one; measured down to 28 columns. Redaction keeps
those closing words and drops the rest of such a hint, which can name a file.

### The pattern worth naming

§5.7 — *absence and failure are different answers* — has now been discovered
independently at five different altitudes:

1. **A status field.** A driver that cannot determine state must say `unknown`,
   not guess (§2.3).
2. **A plural response.** A machine that did not answer contributes a
   `SourceStatus`, not an absence from `items` (§9).
3. **Inside a driver.** A pane that could not be read is not a pane that was
   read and found empty (F5).
4. **A capability declaration.** A peer that has not answered is not a peer
   that supports nothing (D3).
5. **A build identity.** A peer whose build is unstamped is not a peer whose
   build matches — and here the rule had to be enforced in a *predicate*
   rather than a field, because the tempting default was to let an unknown
   compare equal and stay quiet (F39).

Five instances, found separately, each initially looking like a local detail.
The generalisation is worth stating as a design rule for anything added later:

> **Every field in this API that can be absent needs to distinguish
> absent-because-no from absent-because-unknown — and if it cannot, it will
> eventually report someone's ignorance as a fact about the world.**
