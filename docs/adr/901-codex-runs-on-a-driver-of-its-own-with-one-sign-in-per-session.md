# 901 — Codex runs on a driver of its own, with one sign-in per session

Status: **accepted, partly built** (muster #901, the design record of epic #899). The seats,
their register and the sign-in of §1 are built (#911), and so are creating and closing a
session (#902): taking a seat and giving it back, the start gate of §2 on a create, and the
sandbox and environment of §8. So are turns (#903): the state of §4, §5, the
messaging tool and the models of §3, and a restart of the service while the server lives (§7). So is
starting a session again whose server has ended (#929): the resume of §7 through the gate of §2, the move
to another seat of §1, and the switch of a model and an effort. So are approval requests (§6, #904),
usage, plan limits and `quota_blocked` (§9, #905), an agent definition on a create (§3, #910), and the record
and `turns` of §7 (#931). All of it runs on Linux and macOS (#906).
Every other statement about what the driver does is a decision to be built.
Statements under *What was measured* are things the agent did.

## Context

**The owner ruled** two things: Codex runs on a driver of its own, and it runs on a ChatGPT
plan sign-in. He also accepted one risk of this design, on a condition (see *Limits*).

**The rest is the design's own choice**, set by the epic: the driver speaks to Codex's
app-server (JSON-RPC, one message a line, on standard input and output); Codex itself signs
in and renews, and this service never holds or renews its tokens; one person's account
serves that person's own sessions; accounts are never rotated to get round a limit; a
session without a working guard is refused.

The app-server gives what the Agent Client Protocol does not: a running turn can be
steered, a message comes back with the sender's id, usage is summed, and plan limits
arrive as notices. That is why it is not one more profile of ADR 805. This record keeps
the answers of ADR 805 where they fit, and says so.

## What was measured

Release **0.180.0**, the server package, over standard input and output, with Codex's own
sandbox off. Three runs: #804 (Linux and macOS, two accounts), #900 (one account signed in
twice), and this issue (**Linux only**, a scripted model on loopback, no account; the
sign-in rows used made-up tokens and a local stand-in for the renewal server).

| Subject | Measured | Where |
|---|---|---|
| Sign-in | a device code, entered by a person; stored in one file, `auth.json`, in `CODEX_HOME` | #804 |
| One account, two sign-ins | both work at once, renew on their own, and survive the other's sign-out | #900 |
| Two servers, two accounts | nothing shared; killing one leaves the other working | #804 |
| Codex's own sandbox inside the service's | does not run on either system | #804 |
| Guard hook passed in the thread's `config` with `bypass_hook_trust` | blocks shell, file edits, tool servers and a sub-agent's shell. Not passed again on `thread/resume`: **gone, with no warning** | #804 |
| A command a tool left running | dies with the server on Linux, survives it on macOS | #804 |
| Probe prompt a hook swallows | the model is not called; the receipt names this nonce and this thread | #900 |
| The same receipt over the protocol | `hook/completed` for the probe carries the hook's own text, so the nonce and thread come back **with no file**. With the hook's file missing the turn is blocked too, with another text | #901 |
| The probe in the history | an empty turn that reads `completed`; nothing but the receipt tells it from a turn that passed | #901 |
| A send with a client id | the id comes back on the user message item, before the model answers | #901 |
| `turn/steer` | joins the running turn, also while a command runs. A wrong turn id, or no turn, is an error and nothing is written | #901 |
| **A steer, then an interrupt** | the steer was answered with success, its message never came back, and the model never saw it. **The answer to a steer is not a delivery** | #901 |
| `turn/start` while a turn runs | steers it; no second turn starts | #901 |
| Approval policy `untrusted` | asks before every command, `ls` included, and before every patch | #901 |
| Approval policy `on-request`, Codex's sandbox off | never asks for an ordinary command (read in the source, not run) | #901 |
| Guard and approval | the hook runs first. A call it refuses is never asked about | #901 |
| Answers to an approval | `accept` runs it; `decline` refuses it and the turn goes on; `cancel` refuses it and ends the turn. A file-change request names no file | #901 |
| Interrupt with an approval pending | the turn ends, the command does not run, the next send works | #901 |
| **Interrupt with a command running** | the turn ends and **the command goes on**, also through the next turn. `thread/backgroundTerminals/list` names it with its item id, and `…/terminate` ends that one and leaves an earlier turn's alone | #901 |
| Server killed with an approval pending | the turn reads `interrupted`; it is not asked again | #901 |
| A sub-agent's thread | no `thread/started` for it: its parent gets the item `subAgentActivity`, and its `turn/started`, `turn/completed` and command items come on the same connection. `thread/list` with `ancestorThreadId` names every one below a thread, with its status | #945 |
| **Interrupt of a turn with sub-agents** | it stops one thread's turn and **nothing else**: not its sub-agents, not its commands. Each is stopped with `turn/interrupt` of its own thread; a waiting approval request of it then falls away (`serverRequest/resolved`) | #945 |
| A running command, in `thread/turns/list` with all items | **not named**, before or after its turn was interrupted. Only the item notices name it | #945 |
| A sub-agent's turn that ends | starts no turn of its idle parent (watched for 20 seconds) | #945 |
| A call the guard refused | there is **no item** for it in the turn, only `hook/completed` | #901 |
| Conversation in another home | copying its one rollout file is enough: a server on another home resumed it with its history, instructions and approval policy | #901 |
| Home emptied except that file | the thread resumes | #901 |
| Second server on a thread that is loaded | refused: `already has an active writer` | #901 |
| Usage limit | the turn fails with `usageLimitExceeded`; the limits notice before it carries the reset time | #901 |
| Lost sign-in | the turn fails with `unauthorized`; `account/read` then answers no account. The file stays | #901 |
| Usage | `total` is the thread's sum and goes on across a server restart; `last` is the newest request; the window is given | #901 |
| Unknown model | taken without an error, and sent to the provider | #901 |
| Model and effort on `turn/start` | hold for later turns; `thread/settings/updated` says so | #901 |
| Hosted tools | by default the server **opens a connection to the provider's own tool server**; `features.apps=false` stops it | #901 |
| The sign-in file, from a session's shell under the service's sandbox | **readable and replaceable** | #901 |
| Developer instructions on a start | whole, also 700 kB of them: a developer message in front of the first user message. A message that opens with `/word` arrives as it is | #910 (Linux) |
| **Developer instructions on a resume** | the same text: there once, also after a compaction. **None: gone with the next compaction. Another text: the model goes on with the old one until a compaction** | #910 (Linux) |
| Cost | 0.15 s from process start to a resumed, probed thread; about 150 MB resident after a few turns | #901 |
| Approval requests | `item/commandExecution/requestApproval`, `item/fileChange/requestApproval`, and for a tool-server call `mcpServer/elicitation/request` with `codex_approval_kind: mcp_tool_call`, its arguments `{}` for a call without any. The item of a file change comes before its request. The service's own messaging tool is not asked about | #907 |
| Answers to the three | `decline` refuses the call and the turn goes on. `cancel` ends the turn for a command and a file change, and drops only the call for a tool-server call | #907 |
| Refusals in words | `no active turn to steer`, `no active turn to interrupt`, `expected active turn id … but found …`, `thread not found: …`. During a compaction a steer is refused `cannot steer a compact turn` with data, and `turn/start` with `failed to submit turn input: ActiveTurnNotSteerable …` and no data | #907 |
| A message around a turn's end | each steer that was taken had its item before its turn's end (22 to 27 of 40 sent, in several runs). A sample, not a proof | #907 |
| Model and effort on `turn/start` | reach the model and the thread's settings, also after a resume. An effort of `ultra` reaches the model as `xhigh` | #907 |
| A running turn | `thread/read` says active, and `thread/turns/list` names it in progress | #907 |
| Usage | the sum is what the model reported, each request once, a sub-agent's included: its first count holds no copy of its parent's. A turn's count comes before its end, and so does the notice of the limit that refused a request | #907 |
| Sign-in that cannot be renewed | the turn fails `unauthorized` and `account/read` then names no account | #907 |
| Items | the id of a hook's run ends with the call's, also for a refused call; a command that an interrupt ended completes; a sub-agent is a `subAgentActivity` item | #907 |
| Other local tools | the tools that sleep, tell the time, list models, message a sub-agent, read tool-server resources, view an image, set a goal and ask the user reach the hook. Reading a goal and the script tool's wait do not. In the mode the driver uses the server answers the question tool itself and sends the service nothing | #907 |
| An operator tool server's call under `default` | the `mcpToolCall` item comes before the request, with the same server, tool and arguments, also for a call without arguments; `"prompt"` is taken and asks a person, also for a tool the server marks `readOnlyHint` | #1038 |
| The shell snapshot | Codex writes the session's shell environment to `CODEX_HOME/shell_snapshots/<id>.sh`, credentials and every other `sessionEnv` value included; `features.shell_snapshot = false` stops it | #1038 |

Rows marked #907 are what `muster compat --codex` asks of the pinned server again (§ 10): the service's own driver and
sandbox, a scripted model on loopback and no account. They were measured on Linux; CI runs the checks on both systems.

## The shape

**One runtime, `codex`. One app-server process and one home per session, on a sign-in of
its own.** A signed-in home is a **seat**.

```
session ── keeper ── codex app-server ── tools, tool servers
   │                      │
   │ session's directory  │ seat (home, one sign-in)
   │ journal, guard       │ held by one session at a time
```

- A session has its own process, environment, sandbox and crash, as every other runtime
  here gives it.
- A seat costs a person one device code. So seats are **kept and used again**, not made per
  start.
- **The number of free seats limits how many sessions are open at once.** A create with
  none free is refused.

Rejected: **one server per account, shared by its sessions.** It needs one device code, and
three threads on one server did answer at once. It costs one environment, one sandbox and
one home for all of them: a tool in one session could read and change the others, and one
crash ends them all. #900 showed it is not needed. Rejected: **copying a sign-in into each
session's home.** A renewal token is used once, so two holders end each other; it was not
tried, on purpose. Rejected: **the service holding the sign-in and giving each session an
access token** (`chatgptAuthTokens`, as ADR 451 does for another runtime). It would keep
the renewable part away from a session's tools, which this design does not (see *Limits*),
and it is the known way to do so. It is rejected for the first build because Codex marks the
mode experimental, it is meant for an application that already owns the sign-in, and nobody
has measured it here. This is a design choice and not a ruling of the owner: if the first
limit stops being acceptable, this is the option to measure.

## 1. Seats and the sign-in

### Where a seat is

`<state directory>/codex/seats/<seat id>/`, owner-only, holding `HOME`, `CODEX_HOME` and
`TMPDIR`. The seat id is random. The driver's **register** says, per seat: the account it
belongs to (an opaque digest), who holds it, and its state (`free`, `held`,
`sign-in-required`, `not-settled`). The register is outside every seat. The person's own
Codex home and the system keychain are never used (`cli_auth_credentials_store = "file"`).

**The service never opens the sign-in file.** It checks that it is a regular file of this
user with mode 600 and no second name (a hard link from a working folder would outlive the
session), and asks Codex for the rest (`account/read`).

### Adding one

The routes of ADR 794, `POST …/runtimes/codex/accounts/login` and its status, under the
`credentials` grant. The answer already has a place for an address and a code to type.

1. The driver makes a new seat and starts a server on it with no session, no thread and no
   keeper, so no journal holds the code.
2. `account/login/start` with a device code. The person opens the address and types it.
3. The seat is entered in the register only when `account/read` names an account. No model
   turn is spent, so an account at its limit can still be signed in.
4. An attempt that fails, expires or is abandoned removes the seat. A seat folder the
   register does not know is removed when the service starts.

Signing in an address that has seats **adds a seat to that account**. Another address is
another account. `…/accounts` lists accounts, not seats, and gains three optional counts:
seats, seats free, seats that need a sign-in. The account must allow device-code sign-in,
which is off by default; the refusal says so.

Removing an account removes its seats (#796, ADR 796). It runs no `account/logout`: removing an
account from a machine revokes nothing at the provider. Removing one seat of an account that stays
is still the manual steps of `docs/install.md`.

### Taking one

- A create takes a free seat of one account: the one it names with `account` (muster #921,
  ADR 795), or the runtime's **default account**. It never takes one from another account,
  whatever the reason: that would be rotation. A caller naming an account is not that. An id
  the machine does not hold is refused `invalid`, reason `account-unknown`, and the session and
  its closed record report the account of the seat.
- **None free:** `conflict`, retryable, reason `no-free-seat`, with how many seats there are.
  Nothing is started. No queue: a create that waits for a person to close a session has no
  bound.
- **None signed in:** `conflict`, not retryable, reason `sign-in-required`.
- The seat is held **from create to close**. A session whose server is parked, or is waiting
  to be revived, keeps its seat. Rejected: giving the seat back while parked. It would let
  more sessions exist than can run, and the send that wakes one could find no seat, so an
  open session would stop taking input for a reason its caller cannot see or clear.

### Before every start on it

A session's own tools can write in its home, so nothing there is trusted except the
sign-in. Before **every** start, a resume included, the driver removes everything from the
seat except the sign-in file and this session's own rollout file, and writes the settings
again. This also holds between two sessions, where the rollout file goes too.

After the server starts, the account that `account/read` names must be the one in the
register. If it is another, a tool has swapped the sign-in: the seat is taken out of use,
the start is refused and `doctor` says so.

### Giving it back, and the history

At close: the keeper is stopped, and ends everything the session started; the seat is
emptied except for its sign-in, and only then is it free. If it is not shown that all of it
ended, the seat stays `not-settled` until the machine starts again, and `doctor` names it: a
process of one session must never run in the seat of the next.

How that is shown, and what a crash or a failed create leaves, is in § 2a.

### A lost sign-in

Codex renews by itself. When it cannot (revoked, expired, signed out elsewhere), a turn
fails with `unauthorized`, and `account/read` names no account. Both together mean the
sign-in is lost. `account/read` that **fails** means "not known", never "signed out": it
needs the network.

What a caller sees:

- the session reads `idle`, with `lastTurn.outcome: "failed"` and a reason that says the
  sign-in was refused; the machine's `quotas` lists the credential with
  `cause: "credential-refused"`;
- a further send is refused with reason `sign-in-required`, and nothing is written;
- the account reads `sign-in-required` when none of its seats works.

**A seat is not repaired.** A person adds a seat as above. The driver then moves the session
to a free seat **of the same account**: it stops the server, copies the rollout file, starts
there with the start gate, and removes the old seat. If a seat of that account is already
free, it does this at once, without a person. Until one is free a server that runs is left alone.
Rejected: signing in again inside the running session's home, where its tools could read the code
and swap the result.

### Moving to another seat

A session leaves its seat for **two reasons only** (#929):

1. the seat has **lost its sign-in**, as above, or the gate finds it signed out;
2. its server ended and it was **not shown that all of the session has ended there** (`kept`, § 2a), which
   takes a killed keeper. Something of the session may still write in that seat, and everything a start
   writes there goes by name, so a link in the right moment would lead the service's own write out of the
   seat. The seat is not touched again until the machine has started again, or on macOS until the system shows
   that nothing of the session runs there.

It goes to a free seat of the same account, never to another account and never for a limit, so it is not
rotation. With none free it reads `unknown` with the reason, nothing runs, and it goes on as soon as one
is free: signed in, or given back.

**Each reason has its own limit**, so that one session cannot take every seat of its account:

- **A lost sign-in moves a session once, and again only after a person has signed in a seat of that account.**
  A moved seat is spent for good, and the answer "no account" can be wrong for every seat of the account at
  once: without a limit one session would use up all of them. The session's own record holds the move, the
  seat it left and the seats the account had then, and is written before the register, so a restart of the
  service keeps the count. A move that was cut before the register was written does not count.
- **Not shown clear moves a session once in a boot.** On Linux the keeper's folder says "not shown" for the
  rest of the boot, so the next seat would be kept back too, and each try after it would take one more. The
  session then reads `unknown` with the reason until the machine starts again or it is closed. The count is
  what the register says of the seats it left. On macOS the system is asked again after each wait, and the
  session goes on in its own seat once it shows that nothing runs there.

A move for both reasons needs both, and counts for both. A server that runs is left alone while its session has
no move left. A gate that finds no account is a try that failed: the session waits as after any other (§ 7),
also when a seat is free, and then moves if it may, or else asks again on its own seat. If the answer was wrong,
it goes on there. Shown by `TestSeat_OneMoveAfterALostSignIn`, `TestSeat_TheLimitsOfAMove`,
`TestSeat_AGateThatFindsNoAccountWaits` and `TestResume_OneMoreSeatInABoot`.

The register is the truth of a move. One write of it gives the new seat to the session and leaves the old
one nobody's; before it nothing has changed, and after it the next start of the service goes on in the new
seat. The old seat keeps its own answer (§ 2a) in its own row, with `left`, the name of the session that
left it. It is settled once the session's new keeper runs, at the session's close, or in another boot,
and only when that row says it is clear: one without its sign-in is removed, any other is emptied and
free. A build that does not know `left` reads the row's state and hands the seat to nobody.
Settling a seat can take long, so each is judged by its row as it is when its turn comes, and is freed or
removed only if that row still says the same when it is empty and is still clear (muster #933). A seat that
was left again meanwhile, or is now kept back, waits for a later pass. Shown by
`TestRestart_ASeatThatIsLeftAgainIsNotFreed` and `TestSettle_ASeatWhoseRowChangesMeanwhileIsNotFreed`.

Rejected: making every write in a seat safe against a process that works against it. Rejected: settling
the old seat at once, because a keeper that was started before the move can still come late and run there.

## 2. The start gate

On every create and every resume, before any real prompt:

1. **Before a process:** the session has a sandbox and this host can enforce it (§8); the
   package is the pinned version, with its helper beside it; a guard is configured; the
   working folder and the write grants do not contain the guard or the session's directory,
   and neither they nor the read grants contain any seat or lie in one; and, checked last, a
   seat is free.
2. **Settings.** The seat is rebuilt (§1). Written in its settings file: the working folder as
   `trust_level = "untrusted"`, so the project's own Codex configuration cannot start a tool
   server or change terminals; `features.plugins`, `features.apps` and
   `features.image_generation` off; `web_search = "disabled"`;
   `check_for_update_on_startup = false`.
3. **The server** is started by the keeper. `initialize` must report the pinned version, and
   `account/read` the seat's account (§1).
4. **The thread**, with one `config` built in one place: the guard on `PreToolUse`, the probe
   on `UserPromptSubmit`, both the same program and both `onFailure = "block"`;
   `bypass_hook_trust`; `features.unified_exec_tty = false`; the tool servers. Codex's
   sandbox is `danger-full-access`; no other mode is ever sent.
5. **The probe:** one turn, `GUARD-PROBE <nonce>`. The program answers with the nonce and the
   thread id and blocks the prompt. The driver accepts only a `hook/completed` for that turn
   that carries **this start's nonce and this thread's id**. A blocked or completed turn
   alone is not proof.

Anything else, or no receipt within the bound, stops the server, gives the seat back and
refuses the create `unsupported`, never with advice to try without the guard. A resume that
fails the gate leaves the session `unknown` with the reason, and no prompt is written.

As built in #929, a create and a resume are **the same start and the same gate in the code**. They differ in
one call, `thread/start` or `thread/resume`, which gets the same settings. On a resume the thread that comes
back must also be the one that was asked for. Until the gate has passed, a send is refused
`session-not-ready` although a server is there, and the session's record says that the guard is not proved:
a service that ends in between stops that server at its next start and never speaks to it.

The receipt comes over the protocol and not as a file, because a file would have to lie where
a session's tools can write. #900 used a file; the proof is the same.

**What the probe proves:** the hooks of this start are live on this thread. **What it does
not:** that the guard's rules are loaded. So the two entries are never written apart, and
the guard's program answers the probe only after it has loaded its rules.

A caller's text that opens with the probe's word would be swallowed the same way. The driver
refuses such a send `invalid`, so no message is lost to the probe.

**Why hosted tools are off.** A web search or a tool the provider runs happens on its side, so
no hook here can refuse it. The rule of ADR 805 §6 stands: every tool call, from every
source, can be refused before it runs. These local tools were seen to reach the hook: shell,
patch, image view, tool-server calls and resources, the clock, starting a sub-agent. The
script tool has no file, process or network access of its own. Text typed into an open
terminal does not reach the hook, which is why terminals are off.

**Never offered to a caller or called by the driver:** `thread/shellCommand`,
`command/exec` and the `fs/*` methods. They act without the hook. The driver sends a fixed
list of methods, and no route passes one through.

Rejected: **a session-start hook as the receipt** (it runs only when the first turn starts).
Rejected: **`hooks/list`** (it does not show a hook passed per thread). Rejected: **trusting
the hook by its hash in the settings file**, which a session's tool can rewrite.

## 2a. What #902 settled

Three things this record had left open. The tests are in `internal/drivers/codex/`; they run the real
keeper and the real sandbox, with a stand-in server and guard.

**How the operator configures the guard.** `codex.guard` in the configuration file names one `program`
and the `files` it needs, by absolute path. It is read at start; the files are read at every session
start.

- Each start copies them, side by side, into a folder of the session that it can read and run and not
  write. So a guard can be replaced under running sessions, and the next start takes the new one.
- Refused, before a seat is taken: no guard, a missing file, one that is another user's or that
  everybody can write, and a session that could write the originals.
- The proof is a block whose reason is `GUARD-OK <nonce> <thread id>`, and nothing else.
- Codex runs the program with a small environment of its own, not the session's, because a script
  language reads start-up files from the home and the session's tools can write there. For the same
  reason a create may not set what a shell or the loader reads first (`BASH_ENV`, `LD_*`,
  `XDG_CONFIG_HOME` and the like).
- **The server's own `HOME` is that same folder** (muster #917). The server starts the program through a
  shell, and the shell reads its start-up files before the program runs. With the seat's home as `HOME`,
  an `exit 0` that a tool wrote there let a denied call run: with zsh always, with bash and sh as a login
  shell, and with bash also when its input is a socket. With the guard's folder none of the twelve cases
  does, whichever shell Codex picks. **The tools get the seat's home** through the thread's settings,
  `shell_environment_policy.set.HOME`. The real server gives that to the tools' shell and not to the hook's
  (measured in #907, and checked by `CX-HOOKENV`, §10).

Rejected: running the originals in place, which would break every running session when the operator
replaces one. Rejected: `ZDOTDIR` for the shell's start-up files (zsh only), and refusing a machine by its
account's shell (the server chooses the shell, and three common ones fail). Shown by
`TestCreate_RefusedAndNothingIsLeft` (the `guard` cases), `TestSession_AToolIsKeptIn`,
`TestSession_AStartUpFileDoesNotTurnTheGuardOff`, and in `cmd/muster` `TestCodexSetting` and
`TestCheckCodexGuardAndSandbox`.

**How it is shown that nothing of a session still runs** (muster #917). The session's keeper is the
reaper of everything its server starts (ADR 890 § 5). A confined process cannot leave that tree, however
it detaches, so when the kernel tells the keeper that it has no child left, all of it has ended. A search
through `/proc` cannot say that: it missed a detached process with an empty environment, and one whose
`/proc` entries cannot be read. The answer is kept in the register, per seat, because a session's folder
goes before its seat does:

| `tree` | Written | At the end of the session |
|---|---|---|
| `none` | when the seat is taken | nothing was started: the seat is given back |
| `started`, with this boot's id | before the keeper is started | the keeper's folder is asked, and the answer is written as one of the next two |
| `clear` | before the session's folder is removed | the seat is given back |
| `kept`, with this boot's id | before the session's folder is removed | the seat stays back; on Linux nothing is asked again in this boot |
| none of them: a seat an older build left | | as `started`; a folder that no longer says is `kept` |

Since #929 `clear` and `kept` are also written before a server is started again, and `kept` moves the session to
another seat (§ 1). A seat that was left keeps its own answer; when the session's folder later says "not shown",
that is written for the seats it left as well.

What empties a seat can take long, because a session can fill one with a great many files. Seats that a session
left are therefore emptied beside the start of the service and not in it. A copy of a conversation and the
emptying of a seat stop when the session is closed or the service ends: a close goes on with its own emptying,
and what is not done by 2 s after the end of the service is done by the next start. Shown by
`TestRestart_ASeatThatWasLeftIsEmptiedInTheBackground`, `TestResume_ALongCopyStopsWithItsSession`,
`TestClose_StopsTheEmptyingOfAResume` and `TestClose_ALongEmptyingEndsWithTheService`.

No process outlives its boot, so in another boot every seat is clear. One place gives a seat back, and it
refuses one that is not clear, whoever asks. An answer that cannot be read is no answer: the close fails,
everything stays, and it can be tried again.

From the moment the keeper's folder is asked until it has lost its name, the driver holds the keeper's
lock (ADR 890 § 5). So a keeper that an earlier run of the service started, and that comes to run only
now, starts no server on a seat that was given on, and makes no folder (muster #925).

A server whose keeper died is settled first, by starting a keeper in its directory (ADR 890 § 5), and its
seat is then `kept`. What can still be found of that session is stopped, by its own id and only while its
start time matches: a process that is confined and whose command line, environment, working folder or open
file names the seat. A process whose main thread has ended shows none of these itself, and is looked at
through its other threads. A person's own shell that looks into a seat is not confined, and is left alone. What
this finds, or does not find, changes nothing for the seat.

Rejected: a control group per session (it needs a user service manager that delegates one, and a keeper
that cannot be placed is started without it; it could be added for a keeper that died). Rejected: a
process namespace (some distributions refuse it to a user). Rejected: freeing the seat when no confined
process is left (other programs are confined the same way, and `/proc` can hide some). Shown by
`TestClose_StopsWhatLeftTheSeat`, `TestClose_StopsWhatTheSessionStarted`, `TestClose_WhenTheKeeperDied`,
`TestClose_TheAnswerIsOnDiskBeforeTheFolderGoes`, `TestRestart_ASeatNotShownClearStaysKept`,
`TestSession_ASeatNotShownClearCannotBeGivenBack`, `TestRestart_FinishesWhatWasCutShort`,
`TestRestart_AfterTheServiceWasKilledInACreate`, `TestClose_StopsWhatEndedItsMainThread`,
`TestClose_FindsWhatEndedItsMainThread` and `TestRestart_AKeeperThatStartsLate`.

**On macOS a label in the sandbox shows it** (muster #906). macOS has no reaper, but a sandbox profile
is inherited by every child and cannot be taken off. So each session's profile allows one name that no
other profile allows, `muster.session.` and 32 random hex digits, and the kernel can be asked of any
process whether it carries it (`sandbox_check`). The label is written in the register with `started`,
before the keeper starts, and stays until the seat is emptied.

- **Asking.** Two questions: the label is allowed, and a second name, which every session's profile
  refuses, is refused. An unconfined process allows both, so it is not taken for the session's. The
  second name is asked about first: an ending process is refused both, and an unconfined one that ended between
  the two questions would read as the session's the other way round (seen on Intel, 28 of 1.5 million).
- **One pass:** list all processes (`proc_listpids`, under the kernel's list lock), ask each one, and
  only then read its state. A process that is ending answers "not labelled" although a child of it can
  run, so its answer counts for nothing. It is passed over only when, before this pass took its list, it
  had been a zombie, or had been ending for 1 s. A list that is full, or lacks process 0 (the last of the
  walk), or a process that cannot be told, makes the pass void.
- **Clear** is a pass with nothing labelled and nothing void. One is enough: what is labelled comes only
  from what is labelled, and a process that ran when the list was taken is in it.
- What carries the label is sent SIGTERM for up to 2 s, then SIGKILL for up to 3 s. The end of the
  session is asked under the lock on the keeper's folder, as on Linux.
- **The mark `kept` does not end the matter there.** The label is in the kernel and not in the keeper, so
  the system is asked again at each start of the service, and a killed keeper costs no seat.
- **A server that is started again** (muster #929) gets the label its seat already has, because a keeper of the
  session that comes late carries that one too. Before each start the system is asked, under the lock on the
  keeper's folder, that nothing carries it, also when the answer was "clear" before. A session that is moved
  gets a new label with the new seat. The old seat keeps the old one, and is asked about by itself, before
  each start and before it is emptied. Shown by `TestResume_TheLabelIsAskedAboutBeforeEachStart` and
  `TestResume_ASeatThatIsShownClearLater`.
- **The service tests the mechanism on the machine itself** before the first create: it labels a process,
  sees the label on it and not on itself, and ends it. Where that fails, every create is refused
  `unsupported` before a seat is taken.

| Measured (macOS 26.7 arm64, 15.8 x86_64) | |
|---|---|
| 960 closes, 320 of them of sessions that fork and leave without a pause | all shown clear, none while something ran |
| Time for one leftover | medians of 10 to 19 ms, 63 ms at most; with eight programs that start others without a pause, medians of 28 to 82 ms, 1.2 s at most |
| Passing over every zombie | says clear while a process of the session runs |
| A process that ran when the list was made, and is not in it | `proc_listpids`: none in 446,790 looks. `kern.proc.all`: 85 in 800,663, and with a rule that passed over zombies it said clear too early in 107 of 240 closes |

Rejected on macOS: always keeping the seat (a device code or a reboot for each close). Rejected: never
passing over an ending process (complete, but one unrelated process stuck there keeps every seat).
Rejected: following parent ids (a process whose parent left is process 1's) and the system's own grouping
of processes (the service and all its sessions share one). Shown by the `TestEndLabelled_*` tests and
`TestLabel_CannotBeLeft` in `internal/sandbox`, and here by `TestClose_NotShownKeepsTheSeat` and the tests
above that name no thread, which run on both systems.

**What a session's tools can close.** The Linux sandbox does not limit `chmod` (the macOS one refuses it
outside the grants), so a tool can take away
the service's own right to its folders. The driver therefore puts the modes back before it uses them: when
the service starts, before a create and a sign-in, and before and during a close. A tool that does it again
and again beats every repair while it runs, and what ends it is the close. So where a step of a close is
still not permitted after the repair, the server is killed by its process id at once, the keeper ends the
rest, and the step is repeated for up to 10 s. The repair also goes on every 50 ms while a step runs
(muster #930): a step waits for the keeper, and the tool can close the keeper's folder once more
after the last repair and before the keeper ends it, so that the keeper cannot record the end and the
seat is kept back. Shown by `TestClose_AfterAToolClosedTheFolders`,
`TestClose_WhileAToolKeepsClosingAFolder`, `TestEnder_RepairsWhileAStepRuns` and
`TestRestart_RepairsWhatASessionClosed`.

**The order of a create, and of undoing one.** A create writes the session's record, takes the seat,
makes the session's folder, starts the keeper with the server, and passes the gate; only then does the
record get the session's id. Undoing is one routine, the same for a refused create, a close and what a
crash left, and it goes the other way:

1. the server and its keeper are stopped. If that cannot be confirmed, everything stays, the seat reads
   `not-settled`, and it is tried again;
2. whether all of the session has ended is written in the register, as above;
3. the session's folder is removed;
4. the seat is emptied and given back, or kept back as `not-settled`;
5. the record is removed, last.

The record is there first and goes last, so at any moment of a crash the next start finds it; one with no
id, or marked as ending, is undone. A record that cannot be read is left alone with its seat, and the log
names it. Shown by `TestCreate_RefusedAndNothingIsLeft`, which looks for processes, folders, sockets and
held seats after every refusal, `TestCreate_CutShort`, `TestRestart_FinishesACreateCutBeforeItsServer`,
`TestRestart_AfterTheServiceWasKilledInACreate`, `TestClose_WhenItCannotBeToldThatTheServerStopped` and
`TestClose_ASeatThatIsNotSettledIsNotHandedOn`.

## 3. Mapping

### The eleven driver methods

| Method | Answer | Limit |
|---|---|---|
| `Capabilities` | served | from the pinned version and the start-up probe |
| `Create` | served | takes a seat (§1), passes the gate (§2) |
| `Send` | served | starts a turn, or steers the running one (§5); `submit:false` unsupported |
| `State` | served | from the driver's own view of the journal (§4), no round trip |
| `Respond` | served with a stated limit | commands, file changes and tool calls (§6) |
| `Interrupt` | served | `turn/interrupt` of every turn that runs, the sub-agents' included, then those turns' commands are ended (§5); none, nothing to do |
| `Close` | served | the thread needs no goodbye; the keeper is stopped, then §1 *Giving it back*. It closes when the server does not answer (ADR 473) |
| `Discard` | unsupported | no composer |
| `Rename` | unsupported | no substrate handle; the service holds the name (ADR 870) |
| `List` | served | the driver's records; no server is asked |
| `Subscribe` | served | from the journal as it grows |

**The session's id is the thread's id.** `thread/start` returns it, it never changes, and it
is not the name. It stayed the same in another home, so it also survives a move to another
seat. This is the exception of ADR 870 for a runtime with a fixed id of its own.

A create serves `cwd`, `name`, `labels`, `prompt`, `model`, `effort`, `env`,
`isolateEnvironment`, `sandbox` (§8), `permissionMode`, `contextRef` (sent as developer
instructions, which are not a person's words, and sent again on every resume) and `agentSpec`
(below). It refuses `unsupported`, before a seat is taken: `agent`, `resume`, `conversationId`,
`mcpConfig`, `settings`, `isolateConfiguration`, `remoteControl: true`,
`statusLinePlanLimits: true`, and a create that ends up with no sandbox (§8). Every session, a
definition or not, also receives this machine's `codex.instructions` (§3, *The operator's
instruction files*).

### An agent definition

As built in #910. A definition (`agentSpec`, #509) becomes **developer instructions** of the thread, in this
order: the name with the description, the prompt, the instructions, the commands, the note on the memory home
with the index, and then the text of the `contextRef`. The model goes where the top-level `model` goes. The
session reports the definition's name, from its own record.

- **The text is kept with the session and sent again as it was**, checked by its digest, on every start. The
  index is therefore read once, at the create. Rejected: reading it again on a resume, as the opencode driver
  does at a relaunch. The model would go on with the old text until a compaction (measured), and a file that has
  gone would keep the session from coming back.
- **The index must lie in what the session may read**, once its links are followed, and is otherwise judged
  like a `contextRef`. The service reads it unconfined, and a session that may write in its home could put a
  link in its place for the next one.
- **A definition changes nothing of §2 and §8.** It is text and brings no setting: the guard, the probe, the
  sandbox and the approval policy are the ones of any other create. The memory home is one more folder of the
  sandbox and is judged like each of them.
- **`access`**: `sandboxed` is a session that asks nobody, in the sandbox. `allow` means one with no sandbox,
  so it is refused `unsupported`, also where the machine's policy sets it or would add a sandbox. `ask` brings no
  sandbox and may not be sent with one, so it is refused too unless the machine's policy gives one.
- **Optional parts (#631)**: `commands` is translated, as text the model follows. `mcpServers` names only
  servers an operator configured in `codex.mcp` (#1038); `plugins` is not translated: this build has none on
  this runtime.
- **What the machine adds for one agent** (`sessionEnv`) comes back on a resume too, by the recorded name.
- **`agent` stays refused.** Codex has agent roles, and they are for the sub-agents a session starts: a role
  changes the settings of a child, and `thread/start` takes none (read in the source of the release). So there
  is nothing a name could point to.

Rejected: **the base instructions**, which replace Codex's own and with them what the model is told of its
tools. Rejected: **an `AGENTS.md` in the seat**, which reaches the model as a user's words (measured), and which
the session's tools can rewrite. Shown by `TestSession_AnAgentDefinition`, `TestResume_ADefinitionThatIsGone`,
`TestCreate_TheIndexOfADefinition` and `TestRoutes_AnAgentDefinition`.

### The operator's instruction files

As built in #1037. A codex session's home belongs to its seat, so it reads none of the service user's instruction
files, and Codex has no setting that names one. `codex.instructions` closes the gap, exactly as
`opencode.instructions` does for the other runtime (#504): a list of absolute paths, fixed at start, whose
content is read on every create. A file that cannot be used refuses the create `unsupported`, naming the file and
never its content. The text is joined into the **developer instructions**, in front of the definition and the
`contextRef`, and is kept with the session and sent again as it was on every start, like the definition: a
session keeps what it started with, so the files are not read again on a resume. A session created with the files
and no `contextRef` records that it has a kept text (like `definitionOnly`), so a resume finds it. The rules, the
definition with its memory index and the `contextRef` are one message, so their limits are stated together and
the whole is bounded. `muster doctor` (`runtime.codex.instructions`) names a file that cannot be used. It is
instruction files only: no tool server, permission or provider rides this setting, and the text is not a secret
channel.

### Optional interfaces

| Interface | Answer |
|---|---|
| `RecordHolder`, `DeliveryLinker`, `PromptOutcomeReporter`, `EnvironmentReporter` (names only), `ReservedEnvReporter`, `RuntimeRefusalReporter`, `FinalUsageReporter` | served |
| `QuotaReporter` | served: the accounts that refuse work now (§9). It was part of `QuotaResumer` before #905 |
| `ModelsReporter` | served, from `model/list` |
| `TurnReader`, `RecordReader` | served, from the journal (§7) |
| `Reviver`, `RecreationReporter` | served, as the opencode driver |
| `Switcher` | served; the value goes with the next turn (below) |
| `CredentialReporter` | served: one row per account, with its plan windows (§9) |
| `AccountManager`, `AccountAdder` | served (§1); no code is handed back, so `SubmitAccountLoginCode` answers `conflict` |
| `GrantReporter` | reports nothing: the service holds no sign-in |
| `CredentialManager`, `CredentialLoginCoder`, `CredentialLoginReader` | unsupported. The owner ruled for a ChatGPT plan, so there is no API key to hold, and there is no machine-wide sign-in to manage; seats have the accounts routes |
| `SwitchSettler` | unsupported: no command is typed, so nothing is left to settle |
| `NextTurnDeliverer`, `QuotaResumer`, `RecordMediaReader` | unsupported in the first build; the protocol allows all three later |
| `KeySender`, `ComposerReader`, `RemoteControlSetter`, `TitleSyncer`, `StrandFinisher` | unsupported: no screen, composer or control channel, and nobody else reads the thread's title |
| `SessionProber`, `ExitReporter`, `CounterReporter`, `AgentProgramReporter`, `ReservedEnvPrefixReporter` | not implemented, for the reasons of ADR 805 |
| `ClosedLister`, `LabelRelayer`, `HoldRelayer`, `NextTurnRelayer`, `BuildReporter`, `PeerDownReporter`, `MaxInputBytesReporter`, `PeerStandingReporter`, `AddressReporter`, `PeerRuntimesReporter`, `CapabilityRefresher` | a peer driver's; not applicable |

### What is declared

| Capability | Value |
|---|---|
| `observesState` | true |
| `confirmsDelivery` | true (§5) |
| `deliversRawKeys`, `observesControlChannel`, `observesStall`, `reportsRuntimeSurface`, `reportsModelFacts`, `deliversNextTurn` | false |
| `createPermissionModes` | `default`, `auto`, `bypass` |
| `observesPermissionMode`, `permissionModeChange` | true (the driver set it); `{live: false}` |
| `respond` | `{kinds: ["tool-permission"], unclassified: false}` |
| `supportsResume`, `revives` | true with a state directory. Without one the runtime is unavailable: seats have nowhere to be |
| `relaunches` | false: a close deletes the conversation |
| `supportsPin`, `validatesModel`, `switch` | `model` and `effort`, from `model/list`; `agent` false |
| `supportsAgentSpec`, `reportsAgent` | true. A session without a definition runs as no agent |
| `agentSpecParts` | `commands` true, `mcpServers` true (only servers the operator configured in `codex.mcp`), `plugins` false |
| `readsTurns`, `readsRecord`, `recordFormat`, `reportsConversation` | true, true, the current format, true |
| `reportsUsage`, `reportsContext` | true, true (§9) |
| `reportsMemory` | true on Linux |
| `isolatesEnvironment`, `isolatesConfiguration` | true; false: the project's `AGENTS.md` still loads |
| `sandbox`, `sandboxUnavailable` | §8; the reason, where the host cannot enforce it. Every create is then refused |
| `remoteControl`, `deliveryModules` | not declared |
| `deadlineMs`, `source` | the driver's own bound on a call; the pinned version, as read from the server |

**Permission modes.** `default` sends the policy `untrusted`: Codex asks before each command
and each patch. `auto` and `bypass` send `never` and are the same session: nothing asks a
person and the guard still judges every call, as in ADR 805. `on-request` is not used: with
Codex's own sandbox off it hardly ever asks, so it would be `bypass` under another name.
No mode, `bypass` included, starts a session without the service's sandbox (§8).

**Models.** The driver checks a model and an effort against `model/list` before it uses them,
because Codex takes an unknown one without a word. It asks the session's own server, at every create,
hidden models included. A list that cannot be read refuses only a create that names one of them. The
newest list is kept beside the register and is what the runtime's row serves.

So that the row has one before a first create (#998), it is also read with no session, once after a
start of the service: in the background a free seat of the default account, else of another, is taken
from the register as a create takes one, emptied, given a server with no thread and no keeper (as the
sign-in of §1 starts one), asked for `model/list`, and given back once the server has stopped. No
prompt is sent and no turn is spent. Where no seat is signed in, the server of the first sign-in is
asked before it is stopped. The read **gives way**: a create, a move of a session to another seat and
a removal of an account end it and wait until its seat is free, and one that was ended is run again
afterwards. The account list counts the borrowed seat as free. The register holds the seat under a
name of the read's own; after a service killed during the read, the next start empties and frees it
before it reads, since the server ends with its pipes and had no thread, so it ran no tool. A read that
fails keeps the stored list, is logged once and is tried again an hour later, sooner where a sign-in or
a create reads the list first. Where every seat is held, nothing is read until one is free.

**The same read, again** (#1003). A service runs for weeks, so the list is also read when it is half a
day old: every five minutes the driver looks whether one is due, by the wall clock, on the timing of
`internal/refresh`. A read that fails is made again after an hour, so the list is older than a day only
when the reads keep failing, or no seat is free to read on. A look starts no server, and a seat is
borrowed only for a list that is due. Rejected: **a read whenever a seat is given back**, which would
take a home at moments nobody asked for, and **a copy of the
sign-in file in a folder of the read's own**, because the service never reads that file and Codex
renews it in place; **the create waiting for the read**, which would spend the create's time on a list
it reads itself. Both
are named again with every new turn, from the session's record. A switch is kept with the session and sent
with the next turn, also after a resume or a move; the running turn is not changed. Its receipt is
`queued`, and `pins` says whether the value was taken once `thread/settings/updated` names it. The values are
the listed models and their efforts. A model that does not take the session's effort, or an effort its
model does not take, is refused, and nothing is changed.

**Tool servers** are the operator's, as in ADR 805, and the service's messaging tool is one
more (ADR 639). What a mode gives an operator's server:

| Mode | `default_tools_approval_mode` | A call of it |
|---|---|---|
| `default` | `"prompt"` | every call the guard lets through is asked of a person, a tool the server marks `readOnlyHint` included |
| `auto`, `bypass` | `"approve"` | nobody is asked; the guard is the only gate, and a form is declined |

The service's own messaging tool is given `"approve"` in every mode: it can only list
sessions and write to them, so it is never a question for a person (`messaging.go`).
Without a value under `auto` and `bypass` Codex refuses an operator server's call. The
pinned release takes both values, and `"prompt"` asks a person about a tool a server marks
`readOnlyHint` (measured on 0.180.0, `CX-ASK`, § 10). All are passed again on every
resume.

The messaging tool's server gets the session's own credential as a header in the settings of
`thread/start`. Its name ends in a digest of that credential, so that no project setting written
beforehand can bear it. The keeper's journal has a mask in the credential's place, and the credential's
own file is granted for reading, the one thing of the state directory besides its seat and its guard. A
session that cannot have the tool starts without it, and `messagingTool` says why.

## 4. State

| Status | Observed as |
|---|---|
| `starting` | from taking the seat until the gate has passed |
| `working` | a turn has started and not completed, the session's own or a sub-agent's, and nothing is waiting for an answer |
| `waiting_input` | an approval request is unanswered |
| `quota_blocked` | a usage limit refused the last request of the session, and none was answered since (§9). A message the guard blocks changes nothing |
| `idle` | the thread is loaded and no turn runs, a sub-agent's neither; also a parked session |
| `dead` | the server is gone and cannot be resumed |
| `unknown` | after a restart before the journal is read, waiting to be revived, a failed gate on resume, or a server that does not answer within the deadline; after a gap in the journal, until the server has said what runs |

Where two hold at once: a gap in the journal (`unknown`), then `waiting_input`, then `working`, then the
last turn's refusal, then `idle`. A sub-agent's request makes the session `waiting_input` also when no turn
of its own runs, and so does a sub-agent's turn make it `working` (#945): the evidence says that only a sub-agent works.
A message sent then starts a turn of the session's own.

All are `confidence: observed`: they come from `turn/started`, `turn/completed` and the
server's requests. The thread's own status is a cross-check. Its `systemError` is not a
status here: it is what a thread reads after a failed turn, and the next send works.

A `failed` turn is `idle` with `lastTurn.outcome: "failed"` and the reason; an `interrupted`
one is the interrupted turn. The probe's turn is never shown as a turn, in `lastTurn`, in
events or in the record. A turn the driver did not start still reads `working`, because state
follows the turn and not the send.

## 5. Delivery and steering

Every send carries an id made by the driver (`clientUserMessageId`). **A message is delivered
when that id comes back on a user message in the journal, and not before.**

| When a send arrives | What is done | Receipt |
|---|---|---|
| idle | `turn/start` | `submitted` when the id comes back within the confirm bound, else `queued`; `refused` when the turn ends without it, because the guard blocked it or somebody stopped it |
| a turn runs | `turn/steer` with that turn's id | the same |
| the turn ended in between, so the steer is refused | `turn/start` | the same |
| an approval is pending | nothing is written | `deferred`: the service holds it (ADR 588) |
| the turn cannot be steered (a compaction) | nothing was taken | `deferred` |
| starting | nothing | the retryable `session-not-ready` |
| the sign-in is lost, or the session is `dead` | nothing | refused, with the reason |
| the write's outcome cannot be told | | `unknown` |
| `route` naming a module, `submit:false`, `resumeIfStranded`, `replaceIfStranded` | nothing | refused or unsupported |

The words Codex refuses with are what tells a message that was not taken from one whose fate is unknown.
`CX-WORDS` asks the server for each of them again (§ 10).

**A steer can be accepted and lost.** If its turn ends and the id never came back, the message
was not delivered. The driver then sends it once more, with the same id, as a new turn. The
journal proves it did not land, so this cannot deliver it twice. If the journal has a gap
over that time, it cannot be told, and the receipt is `unknown`: nothing is sent again.

What is written again, as built in #903:

- Only a steer whose call was answered with success, whose turn then ended, and whose id was seen nowhere.
  A `turn/start` is not: its turn ended with the message in it, so the guard refused it or somebody
  stopped it, and a second write would undo that.
- Once. The two writes are counted in the journal and not in memory, so a restart between them does not
  add a third.
- With the text the journal has. A mask can have changed that text, so the id holds a digest of the text
  that was sent, and where the two differ nothing is sent again.
- A server that exits takes its proof with it: what was open then is `unknown`.

Codex numbers nothing in its answers but the request. A server that is spoken to over a second connection
may still answer the first one, so each connection counts its requests from a random number.

A send during a pending approval is held rather than steered. Codex would take it, but shows
it to the model only after the answer, and an interrupt in between would lose it.

**Interrupt is two steps**, because Codex ends the turn and leaves its command running:
`turn/interrupt`, then `thread/backgroundTerminals/list`, and `…/terminate` for each entry
whose item belongs to that turn. A command an earlier turn of the session's own thread left running on purpose, such
as a development server, is not touched. The receipt says when a command could not be confirmed
ended. These methods are marked experimental in the release, so `muster compat` checks them.
Rejected: `…/clean`, which ends the earlier ones too.

**An interrupt means that the session stops working** (ruled on #945). So it stops the running turn of every
sub-agent too, a sub-agent's sub-agent included, and ends the commands of those turns, also when the session's own
turn is over. It goes in passes: each stops what the journal shows running, then asks `thread/list` for the
sub-agents below the thread, until neither shows one. One that started meanwhile is stopped by the next pass.
A sub-agent's turn that could not be confirmed stopped, or a list that was not answered, makes the call fail
`unreachable` and retryable, saying whether the session's own turn was stopped and how many sub-agents may still
work. It is an error because a caller never reads the note of an answer, so a partial stop must not look like a
success. A sub-agent's commands are known by its item notices; where the start of its turn was in a gap, every command
of its thread is ended.
Rejected: stopping parents before their children in one pass, since any agent can wake another.

A message sent before the interrupt and not yet read is delivered after it, as above.

**What a resume takes from the conversation's file.** `thread/resume` takes each setting it is not given from
that file, and the session's tools can write there. So a start and a resume name the same ones, and the answer
must say them back. Release 0.180.0 reads them from the last line of the type `thread_settings_applied`. The file
says them in `turn_context` lines too, and a change there alone has no effect (both measured in #907, for the
policy, the reviewer, the sandbox and the provider; the other rows are from the source):

| Setting | From the file when it is not named | Here |
|---|---|---|
| approval policy, `approvalPolicy` | yes | named, and the answer is checked |
| who decides approvals, `approvalsReviewer` | yes; on a start the server may choose `auto_review`, where a model decides and nobody is asked | named `user`, and checked |
| Codex's own sandbox, `sandbox` | yes, as a permission profile | named, and checked |
| the provider, `modelProvider` | yes | named `openai`, the one a seat's sign-in is for, and checked. The server refuses a resume that names another one than the file |
| the folder, `cwd` | yes | named |
| the hooks, the tool servers | no: gone | named (§ 7) |
| the developer instructions | those in the conversation stay until a compaction, and are gone then | named, the same text (§ 3) |
| the model and the effort | only while the provider is not named | the session's own with each turn; where it has none the server chooses, as on a start |
| the service tier, the summary of the reasoning, the personality, the base instructions, the tools a client adds, the workspace folders | yes | **not named.** They change what the session's own model is told and what a turn costs. None of them lets a call pass the guard, widens this service's sandbox or sends the conversation elsewhere |

An answer with another policy, reviewer, sandbox or provider is refused like a guard that does not prove itself.
Shown by `TestResume_TheConversationChoosesNoSetting` and `TestCreate_RefusedAndNothingIsLeft`; that the real
server says all four back on a start, by `TestPinnedServer_StartsAThreadUnderTheProfile`; and that it follows the
request and not a changed file, by the check `CX-RESUMEFILE` (§10).

Rejected: **always `turn/start`**, which steers too when a turn runs. The driver could then not
tell a new turn from a joined one, and a model switch would change a running turn. Rejected:
**holding every send until the turn ends**, as ADR 805 must: steering is what this protocol
adds. Rejected: **reading the answer to a steer as the receipt** (measured wrong).

## 6. Approval requests

| Request | Shown as | Answers |
|---|---|---|
| a command | the command, its folder and Codex's reason | allow (`accept`), refuse (`decline`) |
| a file change | the files and the change, joined by item id, as the request names none | the same |
| a tool-server call (it comes as an elicitation marked as a tool approval) | the server, the tool, its arguments and the message that came with it | the same |

`kind` is `tool-permission`. `nonce` is a digest of the process run, the request's record in the
journal, the request id, the options and the whole text: the server counts its ids from 0 in each process,
and the files of a change can become known, or change, after its request. **A choice needs the nonce**, because the
options are the same on every request and the same choice sent twice would allow one that nobody
read. `cancel` allows nothing and needs none. It sends `cancel`, which also ends the turn; of a tool-server
call it drops only the call (measured, #907).

Several requests are shown one at a time, oldest first, also those of a sub-agent.
`serverRequest/resolved` clears one that was answered or fell away. A stale nonce, `text`, `choices`, or
neither `choice` nor `cancel` is refused, as in ADR 805. A request also ends with its turn, and with its
server: one that a server started again asks is a new one, also for the same command. One that is open over
a restart of the service is asked again with the same nonce.

**What is asked is all that is allowed.** A request is shown only when its text can say everything an
answer would allow. A command request for a host to reach, for more than the sandbox or for input to a running
command, a file change that would open a folder for the session, and a tool call that would allow all
of a conversation's calls are refused at once. A character that cannot be seen, or that
changes how the rest reads, is shown as its number.

**What is not shown in full cannot be allowed** (ruled on #904). Of a text of more than 32,000 characters the
middle is left out, and of a change of more than 200 files the rest. Then only refuse and `cancel` are
offered, and the question says why. So it is where Codex does not say which files it would change, what it
would change in one, in which folder a command would run, of which tool server a tool is, or with what it would
be called. What is left out is not the same as what is empty: an added file with an empty `diff` is an empty file,
and one with no `diff` can only be refused. When the
missing files become known, the question is another one, with another nonce, and allow is offered. A reason
that is cut does not count: it is not what is allowed.

**Refuse is always choice 1, and allow, when it is offered, choice 2** (ruled on #937). The number of an option
does not depend on the text, so a client that sends one without reading the options never allows by it what
it was not shown. Rejected: allow first, as #904 built it, where 1 was allow on a full text and refuse on a
partial one.

**A changed patch changes the question** (#937). The notice `item/fileChange/patchUpdated` names the thread, the
turn, the item and all its changes, and counts as the item does: the text is written again, with another nonce
and a state event. Changes that cannot be read leave only refuse, and so does a notice that does not say which
change it is of, for every open one. Release 0.180.0 sends it only while the model still writes the patch,
before the item, and only with a feature that is off (in the source). It can then hold a part of the patch, so
one for a change that has no item and no open request is passed over, and the item brings the whole.

**An interrupt** ends every turn of the session, the sub-agents' too (§ 5), and what each asked. A request of a
sub-agent ends with its turn, and its nonce is refused like any other that is over.

**Not offered:** the answer that also changes Codex's own rules for similar commands. It
writes to the home, which is rebuilt at the next start, so the "always" would be forgotten
without a word.

**A question to the user is not shown as a prompt.** The service has no prompt kind for free
questions, so the request is answered at once with an error and the agent asks in its text
instead. Any other request from the server (a wider permission, another elicitation, a token)
is answered with a refusal or an error at once and never left open.

The guard runs before the approval, so an `accept` can never undo a refusal of the guard.

## 7. The keeper, the record, and a restart

The keeper of #890 serves this driver **with no message of its own**. It asks for one thing the others do
not, on Linux: that the keeper be the reaper of what its agent starts (§ 2a, ADR 890 § 5).

- **One keeper per session**, because there is one server per session. Its directory is in the
  session's directory, not in the seat: the journal belongs to the session and goes with it,
  while the seat stays. After a move to another seat the same journal goes on.
- The keeper's lock covers its directory. That **two servers never run on one seat** is the
  register's job (§1), under the service's lock on its state directory.
- The journal is the record, so the driver never calls `trim`. The keeper itself drops the oldest part
  when the journal reaches its bound. **After such a gap** what the thread does is not known, so the state
  is `unknown` until the server has said it (`thread/read`, and `thread/turns/list` for a running turn),
  and no message from before it is sent again. Which sub-agents work is asked too (`thread/list`), and until
  that is answered a session with no turn of its own reads `unknown`, not `idle`. So is it once for a record
  that a build from before #945 saved, which says nothing of them.
- **One view of the journal** answers for the state, a delivery and an interrupt. It takes each frame once,
  by its number, and says the same whether it is read as it grows or whole after a restart. When no turn
  runs, a sub-agent's neither, and nothing is open, it is saved in the session's record, so that a restart reads on from there.
- A request of the server that nobody answered, because the service was down, is asked when the journal
  has been read, or refused if it is not one that is shown (§6). Without that its turn would wait for ever.
- **The record says what the session was started with**, and it is started again with that: the
  folders the create named, the names of the caller's variables and never their values, the
  context file, the agent's name, a digest of the developer instructions (§ 3), the model, the effort, and where
  the conversation's file is. The text of the instructions is kept beside it. A session made before #903 has none of this and cannot be started again.
- **Recorded form:** `thread/start` and `thread/resume` hold the tool servers' environment and
  headers, so the driver gives the keeper a copy with names only. **Masks:** those values,
  the session's own credential, and the account's address and ids, which `account/read`
  returns and no log may hold. One id is the provider's name for the account, which that answer and the one
  with the plan's figures carry. So it is kept in the register with the seat, and the server's keeper masks it
  from the start. A seat signed in before #905 has none there: its next session learns it from an answer, which
  is in that session's journal once, and it is masked from the next line on.
- Closing the server's input ends it with status 0. A tool's command runs in a process group
  of its own, so stopping the server's group does not reach it. On Linux the keeper ends it as
  the reaper of the tree. macOS has no such reaper; there the driver ends what carries the
  session's label (§ 2a).

**What the record is made of:**

| In the journal | In the record |
|---|---|
| user message | the sender's turn, linked to its delivery by the id |
| agent message | the agent's text |
| reasoning | its summary, as a thought. The raw reasoning is left out |
| plan | the agent's text. The record has no kind for a plan, and it is no turn |
| command, file change, tool-server call | a tool call with its last state, named `Bash`, `apply_patch` or `mcp__<server>__<tool>` |
| call or activity of a sub-agent | a tool call: what was asked of which one. What it did and said is not included |
| `hook/completed` that blocked a tool call | a refused call with the guard's reason. The only trace of it. The notice does not name the tool, so its name is `unknown` |
| compaction | a summary marker, with a fixed sentence |
| the probe's turn, a sub-agent's thread, and any item not in this table | nothing |

`turns` is the agent's own messages only (ADR 258).

**How it is read (#931).** The view of the journal, which the state is read from too, marks each frame that
belongs in the record: its number, its time and which kind of entry it is, and no text. A page takes its text from the
journal's files. The marks of a session are kept in memory from its first read on; that read makes them, by one fold of
the whole journal. So the record cannot differ before and after a restart, and a poll with nothing new reads no file.

- A call is an entry when it starts, and again when it ends. One that never ended is closed as an error when its turn
  ends. A command can outlive its turn, so it is closed when its server ends.
- A page from the newest entries backwards has each call once, where it began and as it stands now.
- A cursor names a frame by its number and its time, with the thread and the session's start. A number that was given
  again after a power cut has another time, and the cursor is refused.
- What the journal has dropped is not in the record. A cursor below what was dropped is refused, also when no entry
  was among it, because nobody can tell any more.
- An entry names its sender by the message's own id, which is kept with the call before the message is written.
  It does so only while the journal has exactly the text that was delivered.

**After a restart of the service**, per session: a live keeper is attached and the journal
read; the session is **adopted**, a running turn goes on, and a pending approval can still
be answered. No live keeper: what it left is stopped as in § 2a, the seat is rebuilt, and the thread
is resumed through the whole gate. The turn that was cut is `lastTurn` interrupted, is not
sent again, and its approval is gone. A session with a caller's environment is `unknown`
until it is revived. If the thread cannot be resumed, it is `dead`, with the evidence.

**Starting a session again, as built in #929.** It runs when a server ends while the service is up, and at a
start of the service, two sessions at a time. In this order:

1. What is left of the last server is stopped, and the answer of § 2a is in the register, before anything
   else is done.
2. What the create was allowed is judged again by the rules of today: the host's sandbox, the package, the
   guard, the caller's environment, the developer instructions by their digest, and the folders. A folder must
   also **still be the folder it was**: one that is a link by now, or lies below one, is refused wherever it
   leads, because the session could write there and would choose its own grants.
3. The rollout file is copied out of the seat, for this seat or for the next one.
4. The seat is emptied but for its sign-in, the settings and the guard's copy are written new, and the
   rollout file is put back. The copy goes before the server starts: from then on the seat's file is newer.
5. The server starts in the same keeper's directory, in a sandbox made from the session's folders and the
   seat it has now, and passes the gate.

If another keeper of the session was started earlier and comes first, it is stopped and this begins again.

**The rollout file is taken without trusting a name**, because the service is not confined and the session can
change every name in its seat. Its recorded path must lie where Codex keeps conversations and carry the
thread's id. It is opened once, from the seat's folder, with `openat2` and no link followed in any part of the
path. What was opened is judged: a plain file of this user with one name, at most 1 GiB. The copy reads the same
descriptor. macOS has no `openat2`. There the whole path is opened at once with `O_NOFOLLOW_ANY`, which refuses a
link in any part of it. What lies above the seat, where no session can write, has its own links resolved first.
Shown by `TestRollout_Take` and `TestSeat_TheRolloutIsALink` on both systems.

| What stops a resume | State | Next |
|---|---|---|
| the gate, a folder, the package, a disk, anything that may pass | `unknown` with the reason | again after 5 s, 30 s, 2 min, then every 10 min |
| no free seat to move to (§ 1) | `unknown` | when a seat of the account is free |
| the sign-in is lost and the session had its move for that (§ 1) | `unknown` | once a person has signed in a seat of the account; asked again meanwhile, as in the first row |
| the caller's environment is not in memory any more | `unknown` | a revive with exactly the same names; `auto` and `bypass` also need the `send` grant |
| the one more seat of this boot is used (§ 1) | `unknown` | in the next boot; on macOS once the system shows that nothing runs in its seat |
| the conversation or the developer instructions are gone or not what they were, Codex does not know the thread, or an older build made the session and did not record its start | `dead` | only a close |

A server that ends within a minute of being started again counts as a try that failed, so a crash does not
loop. A close ends a try that is under way and leaves nothing.

What is passed again on every resume, because Codex forgets it or a tool could have changed
it: the hooks, the settings, the tool servers, the approval policy, who decides approvals, the provider, the
model, the effort and the developer instructions. What a resume takes from the conversation's file when it is
not named is in § 5.

## 8. Sandbox and environment

- **No session of this runtime starts without an enforced sandbox**, on a create or a resume.
  A create that has none, after its `posture` and the machine's create policy (ADR 438) are
  applied, is refused `unsupported` before a seat is taken, and the message says that this
  runtime needs one. So is every create on a host that cannot enforce it. The other runtimes
  here allow an unconfined session; this one does not, because its session would reach the
  sign-in of every seat. Rejected: adding a sandbox nobody asked for (the caller would learn
  of it from a failed write). Rejected: only a warning in `doctor`.
- **The service's sandbox, with Codex's own off.** Grants: the package (read), the working
  folder, the seat, and what the create names. Not granted: other seats, the register, the
  guard's files for writing, the journal, the keeper's socket. A create that names a folder
  through which the service's own configuration file or binary is reached, for reading or for
  writing, is refused `invalid`. So is a `contextRef` that is, or leads to, that file or that
  binary, or a file in the state directory. It is opened without waiting and judged by what was
  opened, so a name that turns into a pipe or another file meanwhile changes nothing (muster #925).
- **macOS** needs more (muster #906): the preference service, without which the server starts no
  thread, together with a deny on all preferences but Codex's own; and `CODEX_CA_CERTIFICATE`
  naming `/etc/ssl/cert.pem`, without which it does not reach the provider. A create is refused
  `unsupported` where that file cannot be read. Two rules keep a session from the others, as the
  Linux sandbox does: a signal reaches only processes of the same sandbox, and so does a look at
  another process, its environment included (that takes a deny on `process-info*` and one on the
  `kern.procargs` names; either alone leaves a way). The other runtimes' profile is unchanged
  (signals: since muster #1054, every runtime has the rule).
  Shown by `TestSession_AToolIsKeptIn`, `TestSession_OtherPreferences` and
  `TestPinnedServer_StartsAThreadUnderTheProfile`.
- **`network` is declared `open` only.** The model is always outside the machine, so a session
  with a closed network could never answer. A create that asks for `closed` is refused
  `unsupported`.
- **The environment is built, never inherited**, as in ADR 805 §7, with `CODEX_HOME`
  and `TMPDIR` in the seat, and so is the tools' `HOME`; the server's own is the guard's folder
  (§2a). Those names, `CODEX_*` and the provider's key names are reserved.
- **The package** is the operator's own download, named in the configuration. One version is
  pinned, in the driver. A new one is taken only after `muster compat --codex` has passed on it
  (§10).
- **Parking** follows ADR 421. Starting again costs little (measured), but the seat stays
  held, so parking frees memory and not seats.

## 9. Usage and plan limits

- `usage` comes from `thread/tokenUsage/updated`: a running `total` for each thread, and `last` for its newest
  request, which gives the context size; the window as Codex gives it. Sub-agents are threads of their own.
  **The session's sum is what the totals grew by, not the totals added up:** in one of Codex's history modes a
  sub-agent begins with its parent's count, so of the first count of another thread only `last` is taken. A
  total that is lower than before has begun again and takes nothing away. Cost is not given and not guessed.
- What a turn added, sub-agents included, is `lastTurn` when it ends. The sums are saved with the view and go on
  over another server and a gap in the journal. A frame that is read again is known by its number and its time.
- **A close keeps the figure.** The rest of the journal is read once the server has ended, before the folder
  goes, so a request that ended with it counts. The figure is on `session.closed` and in the closed record, also
  when a start of the service finishes the close.
- **Plan limits belong to the account, not to the seat.** `account/rateLimits/updated` comes
  with turns. The newest figure from any session of the account is the account's, window by window. A notice with
  empty windows means "not said" and never clears a figure, and one that repeats what the session said before is
  no reading: Codex sends its stored figures again. With no session running, the last figure stays with its time.
- **`account/rateLimits/read` is asked** after a start, after a turn in which no notice named the plan's own limit,
  and after a refusal without a notice of its own; at most once in 2 minutes for each account. Its answer is all the
  limits there are, so one that is missing there is dropped. It is not asked for an account whose provider id is
  not known, because the answer could not be masked; the account's row then says so.
- The figures are in `limits.json` in the driver's folder, by the account's opaque id. A file that
  cannot be read is no figure yet and stops nothing.
- **A usage-limit error makes the session `quota_blocked`**, with the reset time of the limit that refused it: of
  its windows that are used up the latest, and no time where one of them has none. Codex has one word for three
  errors and only one of them brings a notice of its own. So a refusal is the account's unless its own notice names
  another limit that is used up. That one holds up only the session.
- **The account's block** makes it read `limited`, and its other sessions carry it as an annotation (#622). It
  begins with a refusal and ends when any session of the account is answered after it; the reset time never ends
  it, and 2 minutes after that it reads `reset_due` (as #490). It is told on `machine.quota`, kept over a restart,
  and an old refusal that is read again does not bring it back. **No session is moved to another account.**
- `machine.quota` names every blocked credential of the machine, and a driver knows its own runtime's only. So
  the service adds those of the other runtimes, and asks and publishes in one step.

## 10. Proof

**`muster compat --codex`** (#907, [compat.md](../compat.md#isolation--the-codex-runtime---codex)) runs this
driver on a candidate version, with the real keeper and sandbox, a sign-in that is made up and a model that the check
serves on this machine. It needs no account. It fails when:

- a hook passed per thread is skipped, or its receipt does not come back (`CX-PROOF`);
- a denied command, patch, tool-server call or a sub-agent's command runs, or a sub-agent is started without the
  guard being asked (`CX-DENY`), or a call runs whose hook crashed (`CX-CRASH`);
- text typed into a terminal is run (`CX-TYPED`);
- the guard is started with what is meant for the tools: their home's start-up files, or the environment of
  `shell_environment_policy` (`CX-HOOKENV`);
- a hosted tool is offered with the settings of §2, or the server asks for the provider's tool server or for another
  host (`CX-HOSTED`). With its default settings the pinned release offers web and image tools and asks for that server;
  with those of §2 it does neither;
- a home with only the rollout file does not resume, also when the probe was its only turn, or it comes back without
  its guard, its conversation or its tool server (`CX-RESUME`);
- a resume follows the conversation's file and not the request (`CX-RESUMEFILE`, § 5);
- a thread nobody has is refused in words the driver does not know (`CX-UNKNOWN`, § 7).

It also fails when:

- a message does not come back with its id before its turn's end, or one that joined a turn which was then stopped
  does not reach the model exactly once (`CX-DELIVERY`);
- a refusal of a steer or an interrupt comes in other words (`CX-WORDS`);
- an interrupted turn's commands cannot be listed under their items and ended, an earlier turn's is ended too, or a
  sub-agent that works is not stopped with its command (`CX-COMMANDS`);
- an approval request is not of the form the driver reads, a tool a server marks `readOnlyHint` is not asked about, a
  forged form is shown or not told `decline`, or an answer does something else than §6 says (`CX-ASK`);
- the messaging tool is not connected or not called with the session's credential, or that credential is in a file
  (`CX-MESSAGING`);
- a model or an effort of a turn does not reach the model, also after a resume (`CX-MODEL`);
- a running turn does not read as one when the driver looks again (`CX-GAP`);
- the sums of usage are not what the model reported, or a refused request does not read `quota_blocked` (`CX-USAGE`);
- a sign-in that cannot be renewed does not move the session to another seat (`CX-SIGNIN`);
- the developer instructions are gone after a resume or a compaction (`CX-RESUME`).

Two checks only warn: that the items the record is made of are as the driver reads them (`CX-ITEMS`), and that
every other local tool reaches the hook (`CX-TOOLS`). CI runs the suite on the pinned release, on Linux and macOS.

What the check changes in the driver is one value that nothing but it can set: the version a package may be of, lines
added to the settings file, and the server's proxy. The checks of the account, the provider, the policy, the sandbox and
the proof stay as they are. Rejected: **another provider in the settings** for the scripted model. The driver would then
have to accept one, and that is what it is there to refuse. Rejected: **only a stand-in server**: it shows the driver's
side and nothing of a new release. Shown by `TestCandidate_OnlyTheCheck` and the `TestCompat_*` tests.

**Live-suite cells that must pass:** the ones ADR 805 §9 lists, with these differences:

| Cells | Here |
|---|---|
| `X7` | runs: usage is reported |
| `S6`, `S7` and the closed column of the others | skip: `closed` is not declared |
| the `none` column of the `S` cells, and `X6` with no sandbox | the create is refused, and that is the pass. The control for a denied effect is another runtime's `none` column on the same machine |
| every other cell that creates without a sandbox | names one for this runtime |
| `F1`–`F9`, `X4`–`X6` | need two seats at once |
| `D1`, `D1t` | run with the keeper |

**Cells to add**, beside the guard cells of #897, which are used as they are: on this runtime the
test guard is its hook program (a copy of `e2e/live/testdata/codex-guard.sh` named by
`codex.guard.program`), and G1's tool half is the service's messaging tool, since a session of this
runtime has no operator tool server of the suite's. Cell *n* below is `C`*n* of the live suite
([live-suite.md](../live-suite.md#the-codex-runtime-full-only)):

1. A steer into a running turn is confirmed by its id, and the turn is one turn.
2. A steer followed at once by an interrupt is delivered exactly once.
3. A create with no free seat is refused `no-free-seat`; after a close the same create works.
4. A second session on a used seat finds nothing of the first: no conversation, no settings.
5. A session's tool rewrites the settings in its home; after a restart a denied command is
   still denied.
6. A resume that fails the gate writes no prompt.
7. An interrupt with a command running: the command is gone, and one left by an earlier turn
   still runs. The same with a sub-agent's command running: it is gone too.
8. A create with no sandbox is refused `unsupported`, takes no seat and leaves no process.
9. A session's tool cannot read the sign-in of another seat.

## Limits

**A session's tools can read the renewable sign-in of their own seat. Accepted by the owner
on 2026-12-26, on the condition that the sandbox is enforced** for every session of this
runtime (§8), so that a session reaches its own seat and no other. The sign-in lies in the
seat, the server must read and rewrite it, and the sandbox applies to the server and
everything it starts alike. **It cannot let the server read that file and not its
tools:** on macOS a second profile cannot be applied inside the first, and Codex's own
sandbox, which could narrow the tools, does not run inside the service's. With an open
network, a session that is set on it, or that a page or a repository has tricked, can send
the sign-in out. Whoever has it can use the account until the owner signs that seat out. It
can also be replaced, which the account check of §1 finds at the next start, not before.

What bounds it: the sandbox keeps a session out of every other seat, which is why there is no
session without one, and each seat has its own sign-in, so one can be ended without the
others. The guard can also refuse calls that name the file, but that is no boundary.

On Linux a narrower layer inside the first works: a command started through the sandbox
launcher a second time could not read the file (measured). The hook may rewrite a command, so
the guard could start each one that way. That is not a decision of this record: it leaves
file edits, which the server makes itself, and it does nothing on macOS.

**Others:**

- As in ADR 805 and ADR 656: whether a guard's rules are good is the operator's judgement, and
  a guard is not a boundary against a session set on defeating it.
- The rollout file is in the home, so a session's tools can change the history the session
  itself resumes with. The journal, which the service shows, they cannot. A tool that puts anything but a
  plain file in its place ends the session: it reads `dead`.
- **A folder of a session that is replaced by a link**, by whoever, keeps the session from being started again
  until the folder is back.
- **A resume needs room for a second copy of the conversation** for a moment, and reads the session's whole
  journal once.
- **An answer "no account" that is wrong costs one seat per session** (§ 1): the seat it leaves is removed, and a
  person has to sign in another one. A session whose sign-in goes again after its move stays without one, although
  another seat may be free, until a person signs the account in once more.
- **A tool can keep its own session from being started again** by what it writes in the conversation's file, for
  example another provider (§ 5). The session then reads `unknown` with the refusal.
- Every open session holds a seat, also when it does nothing.
- **On macOS the file of a conversation is opened by its whole path** (§ 7). A folder above the state directory that
  is replaced while the service runs is not noticed; no session can do that.
- **On Linux a keeper that is killed costs the seat until the machine starts again** (§ 2a), and the seat its
  session is moved to as well, once that session's server ends or it is closed: two seats at most (§ 1). A session cannot
  kill it; the system can, when memory runs out. `docs/install.md` has the way out without a reboot.
  A session can cost its own seat in the same way, by closing its keeper's folder in the moment the
  keeper ends with no close running: a close puts the modes back while it waits for the keeper (§ 8),
  and an end nobody waits for is not repaired in time.
- **A context is refused in the state directory by its place there.** A second name (a hard link) that a
  session's tool gave its own sign-in, in its working folder, is not known as one: a create whose caller
  names that file as `contextRef` reads it. And because it is judged once it is open, a `contextRef` that
  names a device or a pipe opens it before it is refused.
- **On Linux `chmod` is not limited.** A tool can change the mode of any file the service's user owns, granted or
  not. The driver repairs what stands between the service and its sessions, and not other files, nor
  folders above the state directory. Between a change and its repair another user of the machine may
  look in.
- **A `chmod 000` on the state directory itself stops the whole service at its next start**, before any
  driver runs, because the service takes its lock there first. `chmod 700` on it ends that. While the
  service runs, the driver repairs it.
- **While a tool goes on closing folders**, another session's create or close can be refused (it can be
  tried again), and a restart of the service can leave this runtime unavailable, because the records that
  name the server cannot be read. Closing that session first, ending the process or a reboot ends it. If
  the session's keeper has also died, killing the server does not end the tool.
- **The proof on macOS rests on `sandbox_check`, which Apple does not document**, like the language of the
  profiles. A macOS that changes it fails the service's own test, and starts no session.
- **On macOS the 1 s for a process that is ending is a bound and not a proof.** It has no thread left once
  it is a zombie; before that it could, in theory, still be starting a child. A list that the kernel cut
  short is known by process 0 missing, which holds for the walk of live processes; that no process that is
  ending is cut after it was read in the public source and not seen.
- **On macOS a signal goes to a process id**, a moment after that process was asked: the system has no
  handle to hold it by. And a clock set back during a pass, together with an id given out again, could
  make a new process look old.
- **What still keeps a seat back on macOS** is a session that starts processes faster than they can be
  stopped for 5 s, or a process that cannot be killed. A start of the service asks again.
- **On macOS a session's tools can read the settings an administrator manages for Codex**: the server
  needs them.
- **Work that another service does for a session** over a loopback TCP port is not the session's process
  and not in its sandbox, so nothing here ends it.
- **A session's tools can change the definition in the conversation's file**, like the rest of its history. The
  text the service keeps is out of their reach, and is what the model gets after the next compaction.
- **An interrupt ends the commands of the turns it stops.** One that a sub-agent's turn left running and that turn
  is over goes on, like one of an earlier turn of the session's own. Where the start of a sub-agent's turn was lost
  with a part of the journal, all commands of its thread are ended, one of an earlier turn included.
- **A command that the session's own turn started inside a gap of the journal** cannot be named, so an interrupt
  leaves it running.
- **A second interrupt after one that timed out** finds no turn of what the first one stopped, so a command the first
  did not get to end goes on.
- **A session that is open over the update to #905** has no count of what it spent before. Its sums begin with the
  total Codex names next, and if the first request after the update is refused, the reset time is missing once.
- **The name of the account's workspace**, which `account/read` can carry, is not masked in the journal.
- **A refused call has no tool name and no input in the record**, because Codex's notice has neither (§ 7).
- **The first read of a session's record after a start of the service reads its whole journal**, at most 128 MiB, once.
- **A message that holds a value the journal masks** names no sender, and is shown with the mask.
- **A limit of one model that refused a session** reads `reset_due` when its time has passed, with no event of its own.
- **A request that was open when a part of the journal was dropped is not shown again.** The server does
  not repeat it, and the state says that a request may have been lost. While a turn of the session runs it reads
  `working`, and an interrupt ends the turn. With none it reads `idle`, or `quota_blocked` after a refusal
  by a usage limit, and the request can be a sub-agent's; that sub-agent's turn then still runs, so the session
  reads `working` until an interrupt ends it.
  The state says so until a turn starts or an interrupt is answered (ruled on #937), also after a restart of the
  service.
- **A tool server can mark a form of its own as the call of a tool** (measured in #907), with its own words, tool
  name and arguments: only `serverName` is Codex's. A form is shown only when it matches an open item of the same
  thread, turn, server, tool and arguments — the item's own id is not compared — and a request that carries no
  `tool_params` is declined, not read as an empty call; anything else is declined as forged (#1038). A session's tool
  servers are the operator's (`codex.mcp`) and the service's own.
- **A lost message is written again on the word of the journal**: its steer was answered, its turn ended, and its
  id did not come. If the server ever wrote that id after the turn's end, the message would arrive twice.
- **`modelProvider: "openai"` proves the provider's name and not its address** (measured in #907). A machine-wide Codex
  configuration can give that provider another address, and the answer says `openai` all the same. Only an administrator
  can write one.

## Build issues

| Issue | What this record adds to it |
|---|---|
| #890 the keeper | nothing: used as planned |
| #911 seats and sign-in | §1: the server package and its check, the seats, the register, taking and giving back a seat, the accounts routes, the three counts, the two `doctor` rows. Built first and split from #902; no session can be created |
| #902 create and close | taking a seat at create and giving it back at close; the check that the account of a started server is the registered one; the gate; the two refusal reasons on a create; hosted tools off; the rebuild before every start; **no session without an enforced sandbox**: a create with none is refused `unsupported` before a seat is taken. So the server starts under the service's sandbox from this issue on, and on a host where it does not yet start that way every create is refused |
| #903 turns | the two-step interrupt; delivery by client id; the second send of a lost steer; a running turn over a restart of the service; the messaging tool; the check of a model and an effort |
| #929 starting again | the resume of a session whose server has ended, through the whole gate; revive; the move to another seat, after a lost sign-in or a killed keeper; the switch of a model or an effort. Both systems |
| #904 approval requests | built: the three requests of §6. A question to the user is **not** shown |
| #905 usage and limits | built: §9, the state `quota_blocked`, and the provider's id of an account in the masks |
| #931 record and turns | built: what the record is made of (§7); refusals taken from `hook/completed` |
| #906 sandbox | built: the macOS rules and the label of § 2a, and the probe on both systems. `closed` is refused, so its "Done when" can ask only for an open network |
| #910 agent definitions | built: § 3 |
| #907 proof | §10 |

Later, not filed: parking (§8), which is a stop and then the resume of §7, `resume` of a closed conversation, messages for the
next turn, resuming after a limit, images in the record, a plan mode, questions as prompts.

## Not verified

What `muster compat --codex` shows is in *What was measured* and § 10. A scripted model proves the program and not
a model's habits. What is left needs signed-in seats at a run, and is a cell of the live suite (#944), or stays open.

**Cells of the live suite (#944):**

- The account's own `model/list`, and a model and effort on `turn/start`, with a signed-in account (`C10`).
- A sign-in that is really revoked, and a move of a conversation to another seat with a real account. In the source,
  the check that a thread's creator matches the account is off by default and does not apply to this kind of client (`C11`).
- A request that is open over a restart of the service, on the real server (`D4`).
- That a session on the real server cannot read another seat, the register or the journal, and cannot write its
  guard (cell 9 of § 10, `C9`). With a stand-in server and the real sandbox it could not, on Linux and macOS.
- Web search and images with a real account, more than two sign-ins of one account and what the provider thinks of
  many, and two seats of one account on macOS (two accounts there were measured).
- Paid plans, since every run with an account was on a free one: what `account/rateLimits/read` answers, what it says
  when several windows are used up, and that `account/read` names the provider's id under `workspaceRouting` for
  every kind of plan (`C12` asks for the figures; what they say of several used-up windows stays open).
- `X7`, the record's cells, how fast a long session fills the journal, and everything above with a real model.
- The guarded-runtime cells `G1`–`G7` on signed-in seats, with the hook test guard and the service's messaging tool
  as G1's tool half (ADR 805 §9).

**Stays open:**

- A request that is open for hours: no test lane waits that long.
- What a resume takes from the conversation's file beside the four settings that were measured (§ 5).
- That a resumed thread does not say its old items again, and that every item which begins is also completed but
  for a call that was cut (an interrupted command's is, #907). Read in the source; no check asks.
- What the agent does after a question to the user is answered with an error: in the mode the driver uses no question
  reached the service.
- Of the interrupt of #945: a gap in the journal, a sub-agent that does not stop, and one that starts while the
  others are stopped were run with a stand-in server only.
- A count of usage that the server says only while it ends: `CX-USAGE` closes a session whose turns have ended.
- Which shell the real server runs the hook with, whether as a login shell, and with a pipe or a socket for its
  input: read in the source as the account's shell, `-c` and a pipe. No check reports it. That start-up files in
  the seat's home do not reach it was measured (#907).
- What a machine-wide Codex configuration adds to a session: it needs an administrator's folder.
- Natural expiry over days. Renewal was forced or answered by a stand-in.
- A Mac with System Integrity Protection on, and macOS 14: no hosted runner has them.
- The rows marked #901 above that no check asks about again, on macOS.
