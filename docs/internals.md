# Internals — measurements, decisions and gaps

Engineering material that used to live in the README. It is kept in full,
because most of it is a measurement somebody made once and would otherwise
have to make again.

Read this if you are working **on** the service. If you are working **with**
it, you want [`api.md`](api.md) for the endpoint reference or
[`client-guide.md`](client-guide.md) for a walkthrough.

The normative documents are elsewhere and this file never overrides them:
[`spec/session-abstraction.md`](spec/session-abstraction.md) is the domain
model, [`spec/api-http.md`](spec/api-http.md) is the wire protocol.

---

## Layout

```
.                          wire and domain types only — importable by clients
internal/driver            the Driver interface and capability declaration
internal/drivers/stub      a driver that answers unsupported everywhere
internal/drivers/tmux      the first working driver — multiplexer + agent CLI
internal/drivers/remote    the second — an HTTP client to a peer (federation)
internal/drivers/opencode  the second LOCAL driver — one spawned server per
                           session, started with a built environment; the
                           first able to declare observesState: true
internal/sessionenv        the machine-declared session environment (#94),
                           shared by the drivers that start a process
internal/keeper            the agent's pipe-holder and journal — one process per
                           agent server, so a turn survives a service restart
                           (#890); reads no driver
internal/filelock          whole-file advisory locks, shared by the keeper and the
                           state directory (#890, #507)
internal/service           registry, one-hop fan-out, HTTP routing
cmd/muster           the binary
```

The root package deliberately holds nothing but types, so a third party writing
a client never has to import a driver.

This is the short list. Every package, what calls what at run time, the start-up
order and what is kept on disk are in [`architecture.md`](architecture.md).


## Which agent-CLI versions this is tested against

**There is no hand-written span here.** The supported range is the set of runtime
builds that have a passing compatibility report — the output of
`muster compat` ([`compat.md`](compat.md)) — and the report's
`claude.version` and `claude.sha256` are the record of which build that was. A
version written into prose goes stale the day a release ships: this section used
to say `2.1.220` through `2.1.223` and was about sixty patch releases behind the
builds actually running when this paragraph replaced it.

The report answers one question — *does this candidate build still behave the way
this driver assumes?* — before a fleet takes it. It does not answer a second one,
*which builds are running right now?*, and that second question is the one below.

A single "tested against X" line would be true and misleading anyway, because
**a session keeps the binary it was started with**. Long-lived sessions therefore
outlive upgrades, and one machine drives several versions at once. Measured on
two machines whose *installed* CLI was identical, at the time this section was
first written (builds since superseded, so read it for its shape, not its
numbers):

| | versions running concurrently |
|---|---|
| one machine | one build ×48 · the release before it ×21 |
| the other | four consecutive builds at once: ×18 · ×10 · ×4 · ×2 |

Four patch releases live at once on one box, the oldest three releases behind
what is installed. So **the installed version tells you very little about what
this driver is talking to**, and upgrading the CLI does not migrate the
sessions already running. A passing report certifies a build; it does not say
that no other build is still in use.

### Why this matters more here than it usually would

The driver does not call an API. It reads a **terminal UI**: a composer marker,
menu footers, dim (SGR 2) placeholder styling, spinner glyphs, a
running-versus-finished suffix. Every one of those is a rendering detail a patch
release may change, and a changed glyph does not raise an error — it silently
reclassifies. Detection is therefore structural wherever it can be, and no
single footer string is relied on alone.

### The status footer is LIVE STATE, not configuration and not version

Worth stating explicitly, because the natural assumption is wrong in a way that
sends people to the wrong fix.

The standing footer's tail varies between machines and between sessions on the
same machine. It is **not** explained by CLI version — the differing forms
appear under the same version — and it is **not** a settings difference. It is
composed from counts of things running right now. Three shapes observed on one
machine, at one instant, under one set of versions:

```
auto mode on (shift+tab to cycle) · ⇥ 3 agents
auto mode on · 1 monitor · ⇥ 3 agents
auto mode on · 2 monitors · ⇥ 3 agents
```

The trailing count is the machine-wide number of running **background agents**
(confirmed against the CLI's own `agents` listing: 3 background agents renders
`3 agents`), and a **monitors** segment appears alongside it — displacing the
generic hint when present.

Two consequences, and the second is the one people get wrong:

- It changes whenever a background agent or monitor starts or finishes, so it
  **can never be a sole anchor** for classification. Anything keyed on the
  footer tail is keyed on a number that moves under it.
- It **cannot be normalised away by aligning configuration**. There is no
  setting to match, because it is not a setting. Two machines with byte-identical
  configuration and the same CLI version will still render different tails
  whenever they are doing different amounts of work — which is most of the time.

### Running the checks against a live fleet

The scripts under `scripts/` drive a real service and, indirectly, the agent
CLI. One environmental fact will bite anything scripted:

**`claude` is not resolvable from a non-interactive shell.** It is installed
under a user-local `bin` that is added to `PATH` by the *interactive* startup
file, so a non-interactive login shell — which is what `ssh host '…'`, a cron
job, or a process manager gives you — does not see it. Measured on both machines
here; a plain `ssh` session gets `PATH=/usr/bin:/bin:/usr/sbin:/sbin` and the
command is simply not found.

The symptom is unhelpful: a session that starts and dies, leaving a dead pane
and no error anywhere a caller can read.

So anything scripted must either use an absolute path to the CLI or invoke it
through a **login and interactive** shell (`-lic`, not `-lc`). This is the same
distinction the driver itself has to make when it wraps a created session — see
`internal/drivers/tmux/environment.go`, which documents the measurement.

## Secret scanning, and fixtures that look like secrets

This repository is public, so a value is exposed the moment a branch is pushed.
Two things scan for secrets, and neither can take a push back:

| Guard | When it runs | What it reads |
|---|---|---|
| `.githooks/pre-commit` (`gitleaks protect --staged`) | before the commit exists | what is staged. Per **clone**: it is off until `.githooks/install.sh` has run in that clone |
| CI `Secret scan (gitleaks)` | a push to trunk, and pull requests | a trunk push reads trunk's own history; a pull request reads only the commits it adds over trunk |

The hook is the only guard that runs before a value is published, **where it is
on**. CI detects.

Nothing turns it on for you, and it cannot report that it is off. What switches
it on is `core.hooksPath`, which lives in one clone's own `.git/config`; a clone
that never ran the installer commits with no scan and no output (#201, measured:
a commit quoting a key-shaped value went through in silence in such a clone,
where the scanner run by hand refused it). So this is the guard a clone is most
likely to be missing without knowing. `muster doctor`, run from inside a
clone, has a row for it, `hooks.pre-commit`: `warn` when git would run no
pre-commit hook here, or a different one, or one it cannot run (no executable
bit, or no `gitleaks` on `PATH`, where the hook prints a notice and lets the
commit through); `skip` anywhere that is not a clone of this repository. It
answers when asked. It cannot warn at the moment of a commit, because the only
thing git runs at that moment is the hook that is missing. Why a row and not an
installer run on the operator's behalf: [ADR 201](adr/201-precommit-guard-visibility.md).

**A branch push runs the whole CI workflow** (#299, superseding #199 ruling 1).
#199 first ruled that a push to any branch other than trunk is not a trigger:
a scan after the push finds nothing sooner than the hook and trunk's own run do,
and it cannot un-publish anything, and running the whole workflow would make
every ship wait on the `-race` suite, where a flake can block it. The owner then
ruled (2026-10-11) that tests run on runners and never on a developer machine,
which needs a run on the branch itself, so the trigger now covers the
session-branch globs (`feat/**`, `fix/**`, `docs/**`, `chore/**`, `refactor/**`,
`test/**`, `perf/**`, `design/**`, plus `ship-batch/**` for the combined run of
`colab ship --batch`) as well as trunk and pull requests. Each
concern from #199 is answered:

- **Exposure.** A branch push has already published the branch, so the trigger
  adds none. The scan step scopes a branch push as `origin/<trunk>..HEAD`.
- **A misleading class.** The scan-only run that read `green` with no test behind
  it cannot occur: the whole workflow runs, so the `go` jobs (`scripts/gate.sh`,
  one job for each of its parts, `-race`) run on the same head and `green` means
  the suite passed.
- **Flakes.** A flake now blocks that branch's ship. That is the accepted cost of
  `gate.authoritative: ci`; the quick local check is `scripts/smoke.sh`.

A branch with an open pull request fires both the `push` and the `pull_request`
trigger, so it gets two runs. That is a cost in minutes, not a correctness
problem.

### Test fixtures that look like credentials

**Make the value not key-shaped.** Measured on the pinned gitleaks 8.30.1: a
16-character hex string assigned to a key-looking name such as `laneKey` is a
`generic-api-key` finding; readable placeholders under such names
(`"laneKey": "lane-one"`, `"token": "not-a-real-token"`) are not. A fixture is
made up, so make it look made up. The scanner reads prose as well as code, so
describe a key-shaped value here rather than quoting one — the first draft of
this very section failed the scan on its own example.

**An ignore entry repairs history; it is never the answer for a new fixture.**
`.gitleaksignore` takes one line per fingerprint, `<commit>:<file>:<rule>:<line>`,
and `gitleaks detect -v` prints the fingerprint of each finding. Add an entry
only for a fingerprint already in published history — a commit that is already
pushed and that a scan's scope still reaches. As in #185 (`e935936`): change the
value in the tree, list the earlier commit's fingerprints and nothing else, and
say why in the comment above them. Three measured properties make an entry
narrower than it looks:

- It names a commit, so it can only be written after that commit exists. It
  cannot prevent a finding. For a value that reaches trunk it is a follow-up
  commit, and trunk's scan stays red until that follow-up lands.
- Ship squashes, so a branch's intermediate commits never reach trunk: fixing the
  value on the branch is enough for trunk's scan. An entry earns its place only
  in a scope that still reaches the old commit — a pull request's range, or a
  local scan of every ref.
- Keep the commit in the line. An entry without it (`<file>:<rule>:<line>`) is
  accepted, but it exempts that line in every commit: a later, different
  key-shaped value on the same line stayed hidden, where the commit-bound entry
  did not hide it.

**Do not use an inline `gitleaks:allow` marker.** It works, and that is the
problem: a line carrying it is not reported, the marker travels with the code and
covers whatever the line later becomes, and it normalises bypassing the scanner
in source. An ignore entry is one reviewed line per fingerprint.

The hook's own block message offers `git commit --no-verify` for a certain false
positive. A key-shaped fixture is not one: the commit would land, and trunk's
scan reads it.

## Decided — pointers, not copies

Settled questions, with the reasoning where it lives. Reopen them on new
evidence, not on taste.

| Decision | Reasoning |
|---|---|
| Addressing is `(machine, id)`; no fleet-wide id | spec §7.1 |
| Peers are statically configured; no discovery | spec §7.2 |
| Fan-out is one hop deep; peers never recurse | spec §13.1 |
| A proxy relays a peer's source status, never re-synthesizes it | spec §13.2 |
| Every driver declares a mandatory deadline | spec §4.4 |
| Plural responses are envelopes, never bare arrays | spec §9 |
| Restart reconciles and adopts; it never destroys | spec §12 |
| Proxy topology, not redirect | spec §13 |
| A remote peer is just another driver | proven — spec §4.2 |
| Go, and zero dependencies | below |
| A running service applies principal and peer edits live; a config with any restart-only change is refused whole | [install.md](install.md#changing-principals-and-peers-while-it-runs); `cmd/muster/reload.go` |
| Delivery goes through a module seam; the draft rule; terminal path v2 | [ADR 180](adr/180-delivery-module-and-terminal-path-v2.md) |
| `BTab` (Shift+Tab) is a `keys` key under the `keys` grant, so `keys` can escalate a session | [ADR 188](adr/188-btab-rides-the-keys-grant.md) |
| A session's permission mode is published in `state`, read off the runtime's own indicator row; absent means nothing read, `unknown` means read and unnamed, never a guess | [ADR 194](adr/194-permission-mode-in-state.md) |
| The pre-commit guard being off is reported by a `doctor` row, from the clone; nothing installs it on the operator's behalf | [ADR 201](adr/201-precommit-guard-visibility.md) |
| An optional external delivery module is a child process speaking JSON lines; off by default; a lane is chosen at create; a send is never delivered twice | [ADR 185](adr/185-optional-external-delivery-modules.md) |
| A listing reads a pane's screen only when the multiplexer reports the pane moved, and serves an idle pane from its last capture; verbs that act still read fresh; a change no listing explains makes that pane read every pass, three such panes switch it off | [ADR 449](adr/449-an-idle-pane-is-served-from-its-last-capture.md), [ADR 472](adr/472-a-suspected-capture-miss-is-judged-by-the-next-listing.md) |
| A session whose own server fails is still closed — the process is stopped and the record dropped, the ack says the runtime did not confirm; a bare id resolves to the driver whose record holds it; a listing is unchanged (`unknown` for that session, source `degraded`) | [ADR 473](adr/473-a-session-whose-server-fails-is-still-closed.md) |
| A ChatGPT sign-in is held by one refresher (the service) in an owner-only store; a session gets only an access token, rewritten in place on each renewal because the runtime reads its auth file before every request; a revoked sign-in is a machine state, not a run of failed turns | [ADR 451](adr/451-one-refresher-and-an-access-token-per-session.md) |
| Create, turns, permission requests, close, the record and the sandbox built (#892, #893, #894, #895, #896): agents that speak the Agent Client Protocol run through one `acp` driver, one runtime row and one measured profile per agent; no session without a guard proved loaded, at every start of its agent; a keeper process owns the pipes and its journal is what state is read from; never a second prompt into an unanswered one, and never one prompt twice | [ADR 805](adr/805-one-runtime-for-agents-that-speak-the-agent-client-protocol.md) |
| A keeper process holds each agent server's pipes and journals both directions, so a turn survives a service restart; its wire protocol, lock, socket path, `run.json` and journal format are frozen; the driver supplies the secret-recorded form and the masks and the keeper only compares bytes; one lock per agent home | [ADR 890](adr/890-a-keeper-holds-an-agents-pipes-and-journal.md) |
| Decided; the sign-in (#911), creating and closing a session (#902), its turns (#903), its approval requests (#904), its usage and plan limits (#905), its record and turns, read from the keeper's journal (#931), and starting it again when its server has ended (#929) are built, on Linux and macOS (#906): Codex runs on a `codex` driver over its app-server, one server and one signed-in home (a seat) per session, so free seats limit open sessions; a session goes to another seat of the same account only when its sign-in is lost or its keeper was killed, each at most once: for the first until a person signs the account in again, for the second until the next boot; no prompt before a probe proves the guard on that thread; a send is delivered when its own id comes back; no session without an enforced sandbox, which keeps it out of every other seat; its tools can still read its own seat's sign-in, accepted by the owner on 2026-12-26 on the condition that the sandbox is enforced | [ADR 901](adr/901-codex-runs-on-a-driver-of-its-own-with-one-sign-in-per-session.md) |
| The Linux sandbox is Landlock plus seccomp, applied by the service's own binary; it needs Landlock ABI 6 (Linux 6.12); a closed network is stricter than "loopback only"; the full tests run in the `sandbox-linux` job, on the hosted image unless the repository variable `MUSTER_LINUX_SANDBOX_RUNNER` names another runner, and a skip there is a failure | [ADR 439](adr/439-the-linux-sandbox-is-landlock-and-seccomp-launched-by-the-service-binary.md) |
| CI runs the whole workflow on a session-branch push (supersedes #199 ruling 1, #299); a key-shaped fixture is fixed by changing its value, and an ignore entry only repairs history already published | [Secret scanning](#secret-scanning-and-fixtures-that-look-like-secrets) (#199, #299) |

**Go, zero dependencies.** Chosen at zero lines of code, on the reasoning that
language cost is lowest at the start and compounds afterwards. A static binary
removes an entire failure class — nothing to install on the target, no runtime
PATH to get right, no version skew at run time. The standard library covers
routing, HTTP, JSON and concurrency, so the dependency count should stay at
zero; adding one is a decision to argue for, not a convenience.

## Known gaps

Stated plainly so nobody rediscovers them the expensive way.

- **Adoption has a precondition this repository cannot discharge.** The service
  can dispatch an agent to another machine long before the surrounding system
  can safely let it edit anything there: repository state is a non-goal (§1),
  so nothing here prevents two machines editing one working tree, or two
  supervisors claiming one piece of work. Measured, not theorised. See
  [`docs/adoption.md`](adoption.md) §2 — it is the one thing that must be
  answered before a supervisor's *write* path is cut over.
- **Spawn cost is not measured.** `GET /v1/metrics` reports per route, stream
  and loop ([`metrics.md`](metrics.md)), but subprocess spawn cost — known to
  degrade with host load, 8× idle on a machine at load average 63 (F19) — is
  not among them.
- **Deadline composition across a hop is unspecified.** Bounded in practice by
  §13.1's one-hop rule, so it is a correctness gap rather than a live hazard.
  See spec §14 D7.
- **Capability declaration cannot say "I don't know yet."** `Capabilities()` is
  synchronous and infallible — fine for a driver describing itself, impossible
  for one describing a peer across a network. An unreached peer is
  indistinguishable from a peer that genuinely supports nothing. Both degrade
  safely, so the cost is diagnostic rather than correctness: a misconfigured
  peer looks like a minimal one forever. This is §5.7 a third time; see spec
  §14 D3.
- **A subscription to a peer is in the service's name, not a subscriber's.** A
  multiplexed stream serves many callers at once and outlives any of them, so
  there is no single caller it can name. The service subscribes to peers as
  itself, over a read path only. The peer judges the stream by what it grants
  this machine, as it does any relayed call, but unlike a one-off call its log
  cannot say which subscriber was reading. See spec §14 D9.
- **Auth has no rotation or expiry.** Credentials are per principal with
  per-verb grants and an audited outcome, and enrolment is now a command
  (`muster principal add`) that mints a token and validates grants before
  writing. What is still missing is the rest of a lifecycle: nothing expires, a
  compromised token is revoked by editing a file. Changing grants is a command
  (`muster principal grant|revoke`, #274). A running service picks up an edit to
  the principal or peer tables without a restart (#347); see the
  decisions table above.
- **`SourceState` has no member for "reachable but unsupported"** — currently
  squeezed into `degraded`.
- **Enumeration cost is the real scaling risk, not the network** — and the fix
  is structural rather than incremental. Re-measured on a host running 22 live
  sessions:

  | approach | spawns | wall clock |
  |---|---|---|
  | per-session capture loop (what the incumbent does) | N+1 (23) | 119 ms |
  | one batched invocation | 1 | 18 ms |

  The multiplexer accepts a command sequence in a single invocation, so a full
  fleet view costs a constant number of spawns regardless of session count —
  ~5 ms per session becomes ~0.15 ms per session, and the curve stops being a
  curve. `List` returns everything in one call for this reason.

  **That "regardless of session count" needed a correction (muster#141).**
  The multiplexer's own client-to-server command channel refuses a chained
  invocation outright once it gets big enough — measured by bisection against
  a real server, ~995 args survives and ~1007 fails — and that refusal is
  total: the whole invocation comes back with no output at all, so every
  session in it misclassifies as a driver malfunction, not just the ones past
  the wall. A machine carrying 85 sessions (~1020 args) hit this; the number
  above (22 sessions) does not, which is why the constant-spawns property
  measured cleanly at that size and stayed wrong for any fleet crossing the
  wall. The capture step now chunks (`captureChunkMaxArgs`/
  `captureChunkMaxBytes` in `internal/drivers/tmux/tmux.go`), so a fleet under
  either cap still costs the one spawn this table describes, and a fleet
  above it costs one spawn per chunk rather than losing the whole batch.

