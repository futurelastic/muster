# Release notes

Deprecations and behaviour changes adopters need to know about, newest version
first. A new entry is a file of its own in [`release-notes.d/`](release-notes.d/),
not a line here. What is there, and what is under "Next version (unreleased)",
is not released yet. Whoever tags a final files them right after, in a commit on
trunk: `scripts/release-notes-guard.sh --file` moves the entries the final
carries under a `## vX.Y.Z` heading, and "Next version (unreleased)" stays above
it for what came later. Until that is done the release workflow cuts no further
candidate (`scripts/release-notes-guard.sh`). An entry sits under the first
final that carried it; a final that carried no entry has no heading.

## Next version (unreleased)

## v0.42.1

- **Ordinary state-file writes on macOS no longer re-announce every session**
  (muster #1017, #1018, claude-code). A credential generation read from the
  runtime's state file moved whenever the runtime wrote that file, so each write
  fired `machine.account` and re-announced every session as `session.state`; a
  change of `credentialGeneration` alone now announces neither where the value
  came from a state file, and the field still travels on every event that does
  fire. Account folders follow the same rule by which file their value came
  from, and Linux sign-in-file behavior is unchanged. A credential file the
  operator names (`FLEET_CREDENTIAL_PATH`) is read as it is: the default
  configuration folder's sign-in file is a sign-in file on every platform
  (muster #1018), so a change there still announces, while any other named file
  is not treated as a sign-in file for announcements. **What to do:** nothing; a
  client reading `credentialGeneration` off an event still sees the latest
  value.

- **An opencode answer cut at the model's output limit now reads as a failed turn**
  (muster #1015, opencode). A turn whose newest assistant message ended with
  `finish: "length"` and no stored error left the session `idle` with no
  `state.lastTurn`, so a client took the cut answer for finished work; it now reads
  `{"outcome": "failed", "reason": "the answer was cut at the model's output limit",
  "retryable": false}` in the single-session read, in listings and in the session
  state event. `finish: "stop"` and `"tool-calls"` read as before, and an unknown
  `finish` is not treated as a failure. **What to do:** nothing; a client that checks
  `state.lastTurn` now sees the cut turn. The cut was measured on the 1.x line; on
  2.x the field is carried through the translation, but the cut has not been
  measured against a live 2.x server.

- **A running Claude Code session no longer flickers to `unknown` or `idle`**
  (muster #1011, claude-code). While a tool ran, one frame of the spinner was
  passed over because its verb flashes another colour, and while the reply
  streamed the runtime draws no status line at all. Both now read `working`; for
  the second the evidence is `the mode indicator offers to interrupt the turn`.
  **What to do:** nothing.

- **A send that a close stopped before it was written is always answered the
  same way** (muster #1012, opencode). Depending on timing it was answered
  `unreachable` (nothing sent) or "no such session". It is now always the
  retryable `unreachable`, with no `reason`. **What to do:** nothing.

- **On Windows, a renewed sign-in is no longer lost or misread while another handle has the file**
  (muster #1009, opencode 1.x and `muster grant`). While a session's server was reading its sign-in
  file, the replacement could be refused, and the session kept the old token until the next renewal.
  A read of the stored grant made while it was being replaced could report it as unreadable. Reads and
  replacements of both files are now tried again for up to half a second. **What to do:** nothing.

## v0.42.0

- **On Windows, reading or storing the model list no longer fails while another handle has the file**
  (muster #1008, opencode). A read made while the list was being replaced failed, so `muster doctor`
  could report the list as unreadable and a service starting then came up without it; a write made
  while something was reading the list was refused and logged. Both are now tried again for up to half
  a second. **What to do:** nothing.

- **A stopped tmux 3.6a server is no longer lost after an event stream is closed beside it** (muster #1001,
  terminal runtime). A stream started its control clients together; when the server had stopped before they
  attached, closing the stream could still make the server crash as it was resumed, taking every session with it.
  A stream now starts one only after the one before it has attached, so a subscription attaches its sessions one
  after another, and a stream closed while one has not attached ends the others only once it has; the new counter
  `stream.attach_held` counts a client that was not started. **What to do:** nothing.

- **`muster compat` checks that a candidate build still waits for the lock on its state file**
  (muster #1002, the terminal runtime). The service keeps the folder-trust answer of a new session
  by writing it under the runtime's own lock of that file (muster #981), and no check covered it.
  The new `must` check `F-STATELOCK` fails a build that saves while the lock is held, saves another
  file, or drops what was written under the lock. It spends no model turn and adds a few seconds to
  a run. **What to do:** nothing; a build that fails it can leave new sessions on the folder-trust
  dialog.

- **The Codex and Agent Client Protocol model lists are at most a day old** (muster #1003, codex and acp).
  On a service that ran for weeks they could be weeks old: nothing read them again unless a session was
  created or resumed. Each is now read again when it is half a day old, in the background, with no prompt,
  no spend and no session disturbed. A read that fails keeps the list, is logged once and is made again
  after an hour, so a list is older than a day only when the reads keep failing. An Agent Client Protocol
  runtime starts its agent for a moment each time it reads.
  **What to do:** nothing.

- **A model that takes no reasoning effort is an empty list again, not `null`** (muster #1000, opencode).
  `GET /v1/runtimes` sent `null` in `models.efforts` for such a model, where the API promises an empty list,
  so a client reading a list of strings failed on it. It is `[]` after a fresh read, after a restart and
  from a peer, including for a list an earlier build stored. **What to do:** nothing.

- **The opencode model list is at most a day old** (muster #999, opencode). It was read once at start-up and
  at each create, often from the list compiled into the runtime or a catalog days old, so new models were
  missing and a create naming one could be refused. The service now refreshes it at start-up and every
  12 hours, from a short-lived server of its own, without restarting or prompting any session; a refresh
  that fails keeps the list. `muster doctor` warns, on row `runtime.opencode.models`, when the list is more
  than two days old. **What to do:** nothing. A 1.x session already running keeps the models it started with.

- **The Codex runtime lists its models before a first session** (muster #998, codex). Its row said
  `source: "none"` until a session had been created, so a picker had nothing to offer for that very
  create. The list is now read once after a start of the service, and on the server of the first
  sign-in, with no prompt and no spend; a create that arrives meanwhile is not held up for want of a
  signed-in home. **What to do:** nothing.

- **Every runtime's model list carries a readable name and a maker** (muster #997, every runtime). Only the Claude Code terminal runtime gave names (`models.labels`), so a client showed a raw catalogue id for the others; opencode, Codex and Agent Client Protocol rows now carry names too, and every row can carry `models.makers`, who made each model. A peer's rows carry both. A list kept from before is served without names until it is read again. **What to do:** nothing; to use them, show `labels[id]` where there is one and group by `makers[id]`.

- **Sessions started back to back under a trust root no longer stop on the folder-trust dialog** (muster #981, the terminal runtime). The service's answer in the runtime's state file could be lost while other sessions were saving that file: the write was abandoned, or written back over. The service now writes under the runtime's own lock of the file, a create tries again, and one that still cannot keep the answer logs `could not keep the seed for <folder>`. The answers carried between account folders are written the same way. **What to do:** nothing.

- **An Agent Client Protocol session can run inside the service's sandbox** (muster #896, `acp`
  runtimes, Linux and macOS). A create with `sandbox` was refused `unsupported`; it now starts the agent
  inside it, at every start of the agent, and `state.sandbox` says so. On Linux `network` can only be
  `open`: the agent calls its own server over loopback, so `closed` is refused `unsupported` with the
  reason. A build without this leaves a sandboxed session's record alone, so going back a version never
  starts its agent unconfined. **What to do:** a `createPolicy` rule that gives a sandbox now applies to
  these runtimes where it was refused before; on Linux it must not require a closed network for them.

- **Closing the event stream while the multiplexer server is stopped no longer loses its sessions on multiplexer
  3.6a** (muster #990, terminal runtime). A control client that had not yet attached was killed after two
  seconds, and a 3.6a server built from the release tarball could die when it resumed. Such a client is now
  left to leave by itself once the server runs, so it can outlive the service until then. **What to do:**
  nothing.

- **The Claude Code terminal runtime lists every model alias its CLI documents** (muster #995, `claude-code-tmux`). With no `models` setting, `GET /v1/runtimes` offered `opus`, `sonnet` and `haiku` only; it now offers `default`, `best`, `fable`, `sonnet`, `opus`, `haiku`, `sonnet[1m]`, `opus[1m]` and `opusplan`, each with a display name in the new, optional `models.labels`. A model switch on a running session takes the same values. A declared `models` list still replaces the whole list. **What to do:** nothing; to keep the short list, declare it under `models`.

- **The audit line of a `200` that accepted nothing now says why** (muster #416, every runtime). A refused send logged `outcome=refused status=200` and no reason, and one that ended `unknown`, `stalled` or `ended` logged `outcome=performed`. The line now carries the receipt's outcome and, for `input`, `respond` refusals, `keys`, `model` and `effort`, ends with `reason="<receipt reason>"`, cut at 200 bytes. **What to do:** nothing; a log reader that counted `outcome=performed` as delivered sends now counts fewer.

- **A session's screen is read again only when it changed, from two seconds after its last output** (muster #877).
  A listing, the event stream's included, served a screen from its last capture only after the session had printed
  nothing for two minutes; it now does after two seconds, so a machine reads far fewer screens between turns.
  `FLEET_CAPTURE_IDLE_AFTER` still sets the bound. **What to do:** nothing. Set it to `2m` for the earlier behaviour.

- **A lost sub-agent's request that an interrupt has settled is not reported again after a restart** (muster #994, Codex). After a part of a session's journal was gone, the state could say again, after the next restart of the service, that a sub-agent's request may have been lost, although an interrupt had been answered and the sentence had gone. It now stays gone. **What to do:** nothing.

- **A closed record says what the session was doing and who closed it** (muster
  #993). `GET /v1/sessions/closed` and `session.closed` carry `lastState`
  (`status`, `at`), `foundAtStart` (the end was found by the service's start-up
  read) and `closedFor` (who asked for a close, with the `reason` the close
  gave: `DELETE …/sessions/{id}?reason=`). Each is absent when not known. To
  keep the state fresh, the service now lists each local runtime about once a
  minute when nothing else has, and keeps the states in a new `session-states`
  document. **What to do:** nothing.

- **On macOS the installed service now logs to `~/Library/Logs/muster.log`** (muster #964). It logged to `muster.log` in the state directory, and launchd starts no job whose log it cannot open, so a state directory that had lost its owner access kept the service down, although a start repairs exactly that. **What to do:** run `muster service install` again, the usual step after an update; it rewrites the unit and the login item and restarts the service. A log search, or a tool that tails the old file, needs the new path. The old file stays where it was.

- **A screen capture the default multiplexer server gave no answer to is logged with its own cause** (muster #884, terminal runtime). The log line said `cause: multiplexer-exit`, which reads as the multiplexer answering with an error, although nothing answered. It now says `cause: default-unanswered`. **What to do:** nothing, unless a log search matches `multiplexer-exit` to find a stopped default server.

- **A paced relaunch keeps each session's list of sent messages** (muster #978,
  every runtime a run can act on). The resumed session's `GET …/sessions/{id}/sent`
  started empty, though it was the same conversation; the run now moves the list
  with the request numbers, after the same proof. A close and resume by hand still
  starts an empty list. A row's `error` can now name the sent messages, alone or
  with the request numbers. **What to do:** nothing; a client that assumed every
  listed message was sent after the session's `startedAt` should not.

- **A turn cut when the service crashes or is killed while the runtime is still connecting its tool servers reads `interrupted`** (muster #992, opencode 1.x). A runtime that outlives the service marks the turn aborted, and it read `failed` with `MessageAbortedError`, not retryable. The session's record now says whether the caller aborted it: if not, it reads `interrupted` and retryable, also after later restarts. A turn the caller aborted or the runtime failed reads as before. So does one whose record was written by an earlier version, and, until that runtime is replaced, one that follows an abort sent with no reply running. **What to do:** nothing.

- **A hook-flagged write dialog on a narrow pane is read as a prompt** (muster
  #825, the terminal driver). Below 38 columns the runtime cuts the dialog's
  overflow row (`↑ 48 more lines · flagged …`). The driver did not know the cut
  form, so the session reported no prompt and could not be answered through the
  API. Panes of 18 columns and wider now read. **What to do:** nothing.

- **A turn cut by a restart while the runtime was still connecting its tool servers reads `interrupted`** (muster #840, opencode 1.x). With adoption on, the default, such a turn read `failed` with `MessageAbortedError`, not retryable. A clean stop now ends that runtime itself, so the turn reads `interrupted` and retryable. **What to do:** nothing.

- **A panic in the opencode driver's background work no longer ends the service** (muster #816, opencode). A defect in reading what a runtime sent, on the event bus, in a status read, a send, a sweep or a runtime start, ended the whole service and every session it held. It is now recovered and logged with its stack, and costs only that read, event or session: a send is answered as a failed one (nothing sent, or `unknown` once the prompt may have arrived), an event stream ends with a gap and can be opened again, and a session whose runtime could not be started is listed `unknown` or stays parked. **What to do:** nothing.

- **`marker` is deprecated: a session's icon belongs at the end of its `name`** (muster #934, every runtime).
  `marker` on a create, `marker` on a session and `markers` in a rule's `appliesTo` still work as before and leave
  in a later version; the OpenAPI document marks them, and `muster doctor` warns (`config.markers`) about each
  rule that names a marker. **What to do:** first scope those rules by `agents` or `runtimes`, because a rule that
  names a marker does not match an icon that is only in `name`; then put the icon at the end of `name`, stop
  sending `marker`, and read the icon from the name.

- **A paced relaunch no longer closes a session that has background tasks open** (muster #973, terminal runtime). It closed any `idle` session, and the work left running in the background was lost with it. Now such a row is `skipped` with `open-tasks` (under `at-idle` it waits for the tasks to end), and one whose open tasks stay unknown for 60 s is `skipped` with `open-tasks-unknown`. **What to do:** to close them anyway, as before, send `"ignoreOpenTasks": true`; a session running a background server stays open without it.

- **A `codex` create can name the account, and the session says which one it runs on** (muster #921). A create
  with `account` takes a signed-in home of that account and of no other: an unknown id is `account-unknown`, none
  free is `no-free-seat`, and no working sign-in is `sign-in-required`. It was refused `501` before. Every `codex`
  session and its closed record now carry `account`, the default one included, and each create writes the
  `bind-account` audit line. **What to do:** to choose, send an id from the runtime's account list; a create that
  names none behaves as before.

## v0.41.0

- **A person's own create now delivers a first prompt that is a command on `acp` sessions too** (muster #983). The
  create was refused `invalid` for every caller, although `input` took the same text from a person. It is now
  delivered as typed where the service finds the create to be a person's own turn, by the same rules as `input`.
  Without that it is refused as before. **What to do:** note that a client holding `human-relay` has its create's
  `/` prompt run as a command.

- **The machine's `credentialGeneration` now moves on a sign-in, not on ordinary use, where the sign-in is kept in a
  file** (muster #853, terminal runtime). On Linux it was the time of the runtime's state file, which is rewritten all
  the time, so `machine.account` fired and sessions read older than the sign-in in force with no new sign-in. It is now
  the sign-in file's time, and absent where there is no such file (a machine signed in by an environment token). A
  refused block on the machine's own sign-in likewise no longer ends on a state write. Elsewhere nothing changes.
  **What to do:** treat an absent value as "cannot tell"; off Linux, do not read a move as proof of a sign-in.

- **A session that opens another session can prove it, and the new one records its `parent`** (muster #914).
  A create may carry `Fleet-Session-Proof`, the calling session's own credential, beside its normal bearer. It
  needs `sessionCredentials`, grants nothing, and changes no call that does not send it. **What to do:** a tool
  that creates sessions from inside a session sends the header to its own machine's service
  (`docs/install.md`). For a create on a peer to record the parent, that peer must grant the relaying machine
  `acting-person`.

- **A stopped tmux 3.6a server no longer dies when it is resumed** (muster #982, terminal runtime). The command
  channel closed control clients that a stopped server had not answered, and 3.6a could then crash on resume,
  losing every session. A client is now started only after the server has answered a read, is left waiting until
  it attaches, and is ended only when the service stops; the new counter `cmdchannel.attach_late` counts one
  that is slow. **What to do:** nothing. `FLEET_TMUX_COMMAND_CHANNEL=off` is no longer needed for this.

- **The record says whether an `opencode` file write created or replaced the file** (muster #530). A completed
  `write` call carries `tool.fileExisted`: `true` it replaced a file, `false` it created one, absent not
  reported. Until now both read alike. **What to do:** to label such a row, read the field and say neither
  word when it is absent. The terminal runtime does not set it; its result text already says which.

- **`muster run-default -- <command>` starts a command on the machine's default account** (muster #985,
  terminal runtime, macOS and Linux), for a program that starts the runtime itself rather than through a
  create. **What to do:** after upgrading, let the service start once, which records where the accounts
  are; until then the command refuses. Then start such programs through it
  ([client-guide.md](client-guide.md#running-a-command-on-the-default-account-without-a-session)).

- **A sandboxed create no longer loses its first prompt on a machine with a delivery module** (muster #979,
  terminal runtime). Where the session's lane never came up, the create answered `201`, `promptDelivery.outcome`
  read `unknown` and nothing was ever written. The prompt now stays pending (`waitingOn: "starting"`, the
  `evidence` naming the lane) and is delivered once: by the lane if it comes up, otherwise typed into the session
  after the service stops waiting for the lane, two minutes by default. **What to do:** allow for that delay
  before you treat a pending prompt as lost.

- **A `bypass` or `auto` `acp` session no longer stops on an env file or a repeated tool call** (muster #976). The
  `opencode` profile asked before a read of a `*.env` or `*.env.*` file and when one model answer held the same
  call three times over, so the session waited at `waiting_input`. Both are now allowed, as on an `opencode`
  session (#882, #966). A `default` session still asks. **What to do:** nothing.

- **A person's slash command is now in the session record** (muster #881, terminal runtime). `GET …/record` left
  out `/some-skill args`, so a client showed the agent answering a message nobody saw. It is now a `text` entry,
  role `user`, reading the command as typed, and it carries `sender` like any delivered message. Commands this
  service types itself (`/rename`, `/remote-control`) show too, and a session holding only commands no longer
  counts as an empty conversation for a relaunch. **What to do:** a client that assumes every user entry is prose
  should show one that starts with `/` as a command.

- **A person's own create now delivers a first prompt that is a slash command** (muster #951). `create` with
  `prompt: "/…"` answered `201` and the session then never received it, even with a valid human proof, on the
  terminal runtime. It is now delivered as typed where the machine that runs the session finds the create to be
  a person's own turn, by the same rules as `input`: the `human-relay` grant, a listed acting person, a relay's
  assertion of either, or a proof. Without one it is refused as before. **What to do:** note that a client
  holding `human-relay` now has its create's `/` prompt run as a command, as its `input` already does.

- **An account can be removed from a machine** (muster #796, terminal and Codex runtimes).
  `DELETE /v1/runtimes/{runtime}/accounts/{id}`, behind the `credentials` grant, deletes the stored sign-in and
  the account's folder. Nothing is revoked at the provider. It is refused while a session is bound to the
  account (`409 account-in-use`, the sessions listed). Removing the default account takes `newDefault=<id>` or
  `noDefault=true`; with no default, a create that names no account is refused `default-account-gone`. On the
  terminal runtime the machine's own sign-in is removable on Linux only. **What to do:** do not assume that the
  account list has a default or lists `_primary`.

- **Request numbers stay answerable across a paced relaunch** (muster #766). After a relaunch, a reply to a
  numbered message the old session had sent was refused `sender-closed`, and the resumed session got
  `no-such-request` for numbers it still showed. The run now moves those records to the session that replaces
  the old one, once it is shown to hold the same conversation. In between, a reply answers `409`
  `relaunching`, to be sent again. A close and resume by hand is unchanged. **What to do:** send again on
  `relaunching`, as for any send. A row that ends `resumed` with an `error` kept its numbers unmoved.

- **An `opencode` session stopped on the agent's question now reads `waiting_input`, and `respond` answers it**
  (muster #812, both runtime lines). It read `working` with no prompt, and `respond` answered `501`. The runtime's
  `respond` capability now declares `unclassified: true`. An ask of several questions is answered one at a time
  and reaches the runtime only with the last answer. **What to do:** a client that lists or auto-handles
  `waiting_input` sessions will now see these; send the prompt's `nonce` with every answer.

- **A waiting message is no longer lost track of when the service stops while taking it back** (muster #864).
  A message sent with `turn: next` could be left marked as queued and held nowhere: it stayed `open`, a cancel
  answered `409`, and it ended `unknown` at its expiry although it was never delivered. It is now withdrawn, or
  queued again. **What to do:** nothing.

- **The API now says that a model or effort switch also moves the default** (muster #847, terminal runtime). No
  behaviour changed. `POST …/model` and `…/effort` type the runtime's own command, and the runtime saves the value
  in the user's settings as the default for new sessions, for every account that shares that settings file. A later session that names no
  `model` starts on a switched model. **What to do:** hold the `model` and `effort` grants on that understanding,
  and name `model` on a create that must not be moved.

- **A `bypass` or `auto` `opencode` session no longer stops on a repeated tool call** (muster #966). On the 1.x
  line the runtime asks (`doom_loop`) when one model answer holds the same call three times over, and such a
  session stayed at `waiting_input` with nobody to answer. Its configuration now allows it. A deny was not
  chosen: it ends the turn as failed, and the model never reads it. **What to do:** nothing; a session started
  by an earlier build keeps the old rule until it is started again.

- **An environment whose variable names could not be listed is not reported as complete** (muster #974,
  terminal runtime). A startup file that left a `PATH` without `env`, `tr`, `sed` or `sort` gave
  `known: true` with the `PATH` and no names, which read as a session with no variables. It now answers
  `known: false` with a `reason`, and still carries that `path`. **What to do:** nothing.

- **A waiting message is no longer staged into a session a paced relaunch has just taken** (muster #922).
  A pass over the messages sent with `turn: next` that was already under way when the relaunch marked the
  session could still stage one into the run about to be closed. The mark now waits for that pass to end.
  **What to do:** nothing.

- **A terminal session can have an id of its own, apart from its name** (muster #873). With
  `FLEET_TMUX_FIXED_IDS=on` each new session gets a 10-character id the service makes, and a rename changes
  the name only: the id, labels, holds and history stay, and `session.renamed` carries `id`, `name` and
  `previousName` instead of `from` and `to`. A session someone else started gets an id when first listed.
  Off by default, and with it off nothing on the wire changes. **What to do:** nothing to keep today's
  behaviour. Before turning it on, make sure no client assumes a session's `id` equals its name.

- **A machine can continue past the account-changed dialog by itself** (muster #735, terminal runtime). The new
  setting `accountChanged` is `ask` (the default) or `continue`. With `continue`, a resumed conversation whose
  folder was signed in to another account goes on with no client action, which shares it with that account.
  **What to do:** nothing to keep asking. To continue, read [docs/install.md](install.md) first.

- **A session's environment record is read only when it is finished** (muster #965, terminal runtime). A read
  that landed while the record was being written answered `known: true` with the session's `PATH` and no names,
  and stayed so. The record is now written beside its path and renamed into place. **What to do:** nothing.

- **A rename onto a name in use answers `409 conflict`** (muster #927, terminal runtime). It answered
  `400 invalid`, on its own machine and through a relay, while the API reference says `409` and a fixed-id
  session already answered it. **What to do:** a client that matched `invalid` for this refusal matches
  `conflict`.

- **A refused turn under a prompt is seen, and a prompt with an empty line is not one** (muster #883, terminal
  runtime). The echo of a prompt is left out of the failed-turn check. It took in an error notice drawn directly
  under the prompt, so that turn had no `lastTurn`, and it stopped at an empty line in the prompt, so the words
  `API Error` below that line gave `failed` with no turn answered. **What to do:** nothing.

- **A client can read what a session sent, with each send's outcome and answer** (muster #739).
  `GET /v1/machines/{machine}/sessions/{id}/sent`, under the `record` grant, lists the sends a session made with its
  own credential: the target, the text, `delivered`/`held`/`refused`/`undelivered`/`unconfirmed`, and whether and by
  which message it was answered. A record entry now says which request it opened or answers. The service therefore
  keeps the text of messages between sessions on disk (16 KiB each, 1 MiB in all, 30 days); the input audit still
  keeps none. **What to do:** grant `record` to a client that should read it. Set `"refuseRecordReads": true` to keep
  no text. A held message on a peer reports its ending only when both machines run this version.

- **A session read lists the background work it is still waiting for** (muster #963, terminal runtime).
  `GET /v1/machines/{machine}/sessions/{id}` carries `state.openTasks`: `[{id, kind, tool, since}]`, with `kind`
  `mcp`, `shell` or `agent`. An `idle` session with open tasks stays `idle`. `[]` means none and an absent field
  means not known; `/v1/runtimes` says `reportsOpenTasks`. It is not in listings or events.
  **What to do:** a client that takes `idle` for "finished" should also check this list.

- **`muster guide` sets up, repairs and calls the service from the binary alone** (muster #745). `muster guide`
  lists the topics (`setup`, `repair`, `api`) and prints one as Markdown, offline. A failing `muster doctor` row
  names its `repair` entry (`repair` in `--json`). `--help` works after every command and covers that command;
  every command that reads takes `--json`. A bad command line is now **one line** with the next command and, for a
  near miss, "did you mean", instead of the whole usage. **What to do:** a script that read the usage text from an
  error must not. These are now refused (exit 2) where they were ignored before: an unknown `machine-list` flag,
  a stray word or flag after `principal add|list`, a stray word after `version` or
  `machine-list keygen|create|sign`, and a flag on a `key` or `grant` command that does not take it.
  `muster principal add --help` prints help; it enrolled a principal of that name before.

- **A reply cannot reach a new session that took its sender's name** (muster #938). A session that ended
  outside this service, with another started under its name while a reply to it was being written, could
  receive that reply. The write is now bound to the session that was checked, for a reply, a held reply, a
  stop notice and a held numbered message. Such a reply answers `sender-closed`, and a held one ends
  `ended`. **What to do:** nothing.

- **Every terminal-runtime session starts with the messaging tool** (muster #640, ADR 640). With
  `sessionCredentials` on, a create, a resume and a relaunch give the agent the service's tool server
  `muster-sessions`, beside any `mcpConfig` the create names, and its calls are not asked about, so a
  session in any permission mode but plan can list sessions and write to them without a person.
  `isolateConfiguration` sessions have it too. Where a session has a proxy, the loopback addresses are
  added to its `NO_PROXY`. Its state now carries `messagingTool`, with the reason when it is without
  the tool; on Linux a sandbox with a closed network is one. **What to do:** to keep a session from
  using it, write a deny rule `mcp__muster-sessions` in the settings it loads. Rename a tool server of
  your own called `muster-sessions`. Sessions that send with a client token from their shell keep
  working. A session already running gets the tool when it is next started.

- **The terminal runtime can be signed out, and saved token files removed, through the API** (muster #628).
  `DELETE …/anthropic/subscription` answered `501`; it now runs the runtime's own sign-out, which **revokes the
  login** at the provider, and takes `confirmRevoke=true` (and `account=<id>` where several accounts are held).
  `GET` and `DELETE /v1/runtimes/{runtime}/saved-credentials` list and remove token files that belong to no
  account. All are behind the `credentials` grant. **What to do:** nothing; before you give a client the
  `credentials` grant, know that it can now revoke a login.

- **A held or waiting message leaves its queue in one step** (muster #923, #967). A held message that was then
  refused, expired or cancelled could, for a moment, read as gone while its stop notice was still being watched,
  so a sender could be told the other session "stopped: finished" for a message it never got. A waiting message
  could likewise be listed as neither waiting nor ended, or as both. **What to do:** nothing.

- **A session renamed right after its create keeps its environment record** (muster #849, terminal runtime). A
  record read after the rename was stored under the old name, so the renamed session had none and a new session of
  the old name could be shown it. It now follows the session, and is dropped when a later session took the name.
  **What to do:** nothing.

- **A `bypass` or `auto` `opencode` session reads an env file without asking** (muster #882). The runtime asks
  before it reads a file named `*.env` or `*.env.*`, and such a session stopped at that question with nobody to
  answer it. Its configuration now allows both. A `deny` the project or an agent writes still wins. **What to do:**
  if a session must not read such a file, write that `deny`, or keep the file outside what its sandbox opens. A
  session started by an earlier build keeps the old rules until it is started again.

- **A create on an `acp` runtime takes an `effort`** (muster #956, ADR 805 § 1). It was refused `unsupported`.
  It needs a `model` beside it (`invalid` without one); a level the model does not take is `unsupported` before
  anything starts. The session starts at that level, reports it, and is set to it again whenever its agent is
  started again. `capabilities.supportsPin.effort` is `true` once the runtime has read a level on any model.
  **What to do:** nothing; a caller that set the level with a second call may name it on the create.

- **A service whose state directory lost its owner permissions now starts** (muster #920). It failed with
  `permission denied` before it could take the lock. A start now gives the owner back read, write and search on the
  directory, and read and write on `muster.lock`, when this user owns them and neither is a link, and logs one line
  with both modes. Group and other bits are left as they are. So a directory made read-only for its owner on purpose
  is made writable again. `muster doctor` reports such a directory as a warning, not a failure.
  **What to do:** nothing.

- **A read of a stopped session server answers by its deadline** (muster #960, terminal runtime). A call to a
  server that was already stopped or wedged could still wait on the read it makes first. It now returns at its
  deadline, this machine's source reads `unreachable`, and the server is never read as empty. At most eight such
  reads of one server wait at once. A change a server refuses with `no server running` is now believed only when
  the server is shown to be gone; otherwise it is `outcome-unknown`, not "no such session".
  **What to do:** nothing; treat `unreachable` as retryable, as before.

- **A change asked of a stopped session server answers by its deadline** (muster #828, terminal runtime). A
  send, close, rename, key or create sent to a server that was stopped or wedged held its caller until the
  server ran again, past the deadline, and then could read as refused. It now returns about half a second
  after the deadline as not known: the `unknown` receipt for a send, `respond` and `keys`, `504`
  `outcome-unknown` for the others, `create-outcome-unknown` for a create as before. The change may still
  take effect when the server runs again. Reads of the service's own server are the entry above (muster #960).
  **What to do:** read the session before repeating a call answered `outcome-unknown`.

- **A prompt's words can come from the runtime's own report** (muster #663, ADR 663). A terminal session started
  by this build runs hooks that say what the agent is about to ask. While the dialog on screen shows that, an
  `AskUserQuestion`, a `Bash` permission and a cut-off new file are reported whole and as written, and the prompt
  carries `contentSource: "hook"` and `contentAt`. The screen still decides that a dialog is open, and its `nonce`
  is what it was. Sandboxed sessions, and sessions started before the upgrade, read from the screen as before.
  So does a dialog that two waiting requests fit with different words.
  **What to do:** nothing to keep working. A client that shows `question` as one line may now be given more of it.
  Run `muster compat` on a new runtime build as usual: F-PROMPTHOOK warns when the report's field names change.

- **A new session no longer lists its own id in `previousNames`** (muster #928). On a runtime whose session ids never
  change, the first name of a new session was recorded as a rename from its id. A session created by an earlier build
  keeps that extra entry until its run ends. **What to do:** nothing.

- **A message to a `codex` session that compacts is held** (muster #907, ADR 901 § 5). One that met a compaction as
  a new turn read `unknown`, although nothing was taken. It is now refused as one that clears by itself, so the
  service holds it and sends it later. **What to do:** nothing.

- **A create no longer takes a name another session answers to** (muster #926). The terminal runtime
  numbered a new session's name against its own sessions only, and runtimes with ids of their own numbered nothing,
  so a create could share a name with another session, one whose name the service holds included. A call by that name then answered `409 ambiguous-name`, or on the
  terminal runtime reached the new session. The create is now numbered (`web-2`), and two runtimes with ids of
  their own no longer give two sessions one name. A rename onto a name that is still being created answers
  `409`. **What to do:** read the returned `name`, as the contract already says.

- **A record page reads its sub-task files through an index** (muster #898, ADR 898). A newest or `before=` page
  of a session with many delegated sub-tasks no longer rescans each of their files. On a record whose times go back,
  or that holds a row twice, such a page could differ from a full read; it now matches it. The record indexes on
  disk are rebuilt once. **What to do:** nothing.

- **A `close` on the terminal runtime can no longer end another session** (muster #856, #863). The kill named the
  session by its name, so a session that ended just before it could take a sibling with it (`probe` gone, `probe-2`
  killed), or a new session that had taken the same name. It now names the session it checked. A close that loses that
  race answers `404 not_found`, or `409 conflict` where another session already has the name. A sandboxed session
  whose create saw the clock set back is listed with its `sandbox` again, for sessions started from this build on.
  **What to do:** nothing.

- **A running session of an `acp` runtime can be switched to another model** (muster #936, ADR 805 § 1).
  `POST …/model` and `…/effort` answered `501`; the runtime's row now declares `capabilities.switch`, the models
  it lists and, where a model has any, their effort levels, which its `models` block now carries too. A
  `provider/model` id is accepted on these runtimes; the other runtimes take the same values as before. The switch
  is kept over a restart of the service and of the session's agent. The same runtimes now answer
  `GET …/environment` (names only) and list `credentials`. **What to do:** grant `model` or `effort` to a client
  that should switch, as on any runtime. To read a model's levels, the service's scratch session now chooses each
  model once after a start.

- **A session on an added account no longer stops at the browser-tools question** (muster #887). The answer was
  not among those kept in step between account folders, so every new session on an added account asked it again.
  It is now added to a state file that lacks it, taking the machine's own answer, yes or no; a folder that has an
  answer keeps it. **What to do:** nothing. A session already waiting at the question stays there until answered.

- **The record and the turns of an `acp` session can be read** (muster #895, ADR 805 § 3). `GET …/record` and
  `GET …/turns` answered `501` on these runtimes; their rows now declare `readsTurns`, `readsRecord`, `recordFormat`
  and `reportsConversation`, a session carries `conversation`, and `session.record` says that a record grew. It reads
  the same after a restart of the service and after a resume. A message of the agent's appears once it is whole.
  **What to do:** nothing. The record needs the `record` grant, and a session that is open over this update has its
  record from its beginning, as far as its journal goes back.

- **An interrupt of a `codex` session stops its sub-agents too** (muster #945, ADR 901 § 5). It ended only the
  session's own turn: a sub-agent and its commands ran on, and the session read `idle` while one worked. Now every
  turn of the session is stopped with its commands, and while only a sub-agent works the session reads `working`.
  `interrupt` can now fail `unreachable` (retryable) when a sub-agent could not be confirmed stopped, and no longer
  answers with a note that a sub-agent waits for an approval: its request ends with its turn. **What to do:** ask
  again on that error. A client that answered a sub-agent's request after an interrupt has nothing left to answer.

- **A permission request of an `acp` session can be answered** (muster #894, ADR 805 § 4). Where the agent asks
  before a call in permission mode `default`, the session reads `waiting_input` with a prompt of kind
  `tool-permission`: the call's title, kind and input, and the agent's own options in its order. The row now
  declares `respond` for `tool-permission`, where it declared none, and `POST …/respond` answers `queued` where it
  answered `501`. A choice must carry the prompt's `nonce`. **What to do:** nothing to configure. A client that
  answers by position must read the options: the order is the agent's, and `1` allows with `opencode`, where on a
  `codex` session it refuses.

- **An Agent Client Protocol runtime lists its models** (muster #919, ADR 805 § 1). Its row of `GET /v1/runtimes`
  answered `models.source` `none`; it is now `runtime`, with the ids the agent offers, shortly after the service
  starts. To read them the service starts one agent per such runtime for a moment, with its guard and no prompt, and
  removes it again. The list has no default and no efforts. **What to do:** nothing.

- **`muster compat --codex` checks a Codex build before you take it** (muster #907): it runs this service's driver
  on an unpacked package with a scripted model, and needs no account and no network. Its `must` checks say whether
  the guard is still asked of every call and obeyed, whether a session still comes back as it was, and whether
  messages, interrupts, approvals, models, usage and a lost sign-in still work as the driver reads them; two more
  checks only warn. The report has an additive `codex` object, and the schema stays 1. The service still runs its one supported release only.
  **What to do:** nothing; see [compat.md](compat.md#isolation--the-codex-runtime---codex).

- **The record and the turns of a `codex` session can be read** (muster #931, ADR 901 § 7). `GET …/record` and
  `GET …/turns` answered `501` on this runtime; the row now declares `readsTurns`, `readsRecord`, `recordFormat` and
  `reportsConversation`, and `session.record` says that a record grew. It holds both sides' text, reasoning summaries,
  tool calls, a call the guard refused with its reason, and a mark for a compaction. It has no images and nothing of what
  a sub-agent did itself. It reads the same after a restart of the service. **What to do:** nothing. The record
  needs the `record` grant, as on the other runtimes, and a session that is open over this update has its record from
  its beginning, as far as its journal goes back.

- **A `codex` session can be started from an agent definition** (muster #910, ADR 901 § 3). A create takes
  `agentSpec`: the model gets its prompt, instructions, commands and knowledge index, also after the session is
  started again, and the session reports its name. Capabilities read `supportsAgentSpec` and `reportsAgent` true,
  and `agentSpecParts` has `commands` only. The guard and the sandbox are those of any other create: `access`
  `allow` is refused, and so is `ask` unless `createPolicy` gives the agent a sandbox. `agent` stays refused.
  **What to do:** nothing; to use it, send `agentSpec` with `sandbox`, or with `access` `sandboxed`.

- **A `codex` session reports its usage, its plan's limits and a refusal by one** (muster #905, ADR 901 § 9).
  `usage`, with `lastTurn` and `context`, follows each turn, sub-agents included, and is kept when the session
  closes. Each account of the runtime has `planLimits`, with the windows and their reset times, on the accounts list
  and in the runtime's `credentials`. A session whose last request a usage limit refused reads `quota_blocked`, with
  `quota.resetsAt` where Codex names a time; it read `idle` with a failed turn before. The account then reads `limited`,
  and `machine.quota` tells of it. **`quotas` on `machine.quota` now has the blocked credentials of every local
  runtime**, where it had only those of the runtime the event came from. **What to do:** a scheduler that reads `idle`
  as "may be sent work" already has to look at `quota`; it now has to on this runtime too. A session that is open over
  this update counts from the total Codex names next.

- **A session can read who typed its current turn** (muster #605, ADR 605):
  `GET /v1/machines/{machine}/sessions/{id}/speaker` answers the person a valid
  human proof named for the last input, or `{"person": null}`. A session's own
  credential reads it for its own session only. **What to do:** nothing; to use
  it, turn on human proofs and `sessionCredentials`, and read the limits in
  [api.md](api.md#get-v1machinesmachinesessionsidspeaker).

- **Sessions on an `acp` runtime take messages** (muster #893, ADR 805): state, one turn at a time
  with later messages held, `interrupt`, the messaging tool, the context's size, and resume after a
  restart of the service or the end of an agent. The runtime's capabilities now read `supportsResume`,
  `revives` and `reportsContext` true. A session whose agent ends is started again where it used to
  read `dead`. **What to do:** nothing to configure. A session the build before this one created is
  taken over while its agent runs, and reads `dead` once that ends: close it.

- **A `codex` session asks before it acts** (muster #904, ADR 901 § 6). In permission mode `default`,
  which is also what a create without one gets, a command, a file change and the call of a tool server
  you added become the session's prompt, `waiting_input` with the kind `tool-permission`, and
  `respond` allows or refuses the one call shown. Choice 1 is always `Refuse` and 2 is `Allow` (#937). A choice must carry the prompt's `nonce`. A call that is
  too long to show in full, or that Codex does not describe in full, can only be refused. A message sent
  meanwhile is `deferred`, and a prompt stays open over a restart of the service. A request that would allow more than one call is refused, and
  so is a question from the agent to its user. **What to do:** answer the prompts, or create with `auto` or
  `bypass` where nobody watches. An open session in `default` starts to ask with this update.

- **The `codex` runtime runs on macOS** (muster #906, ADR 901 § 2a and § 8): signing accounts in, and
  everything a session does on Linux. A close ends everything the session started, and the sign-in is used
  again only when macOS shows that nothing of it runs; where it does not, the next start of the service
  asks again. A session cannot read or change another application's preferences, signal another
  session, or read its environment. A machine that already names `codex.package` gets the runtime with
  this update, where its row was `unavailable`. `muster doctor` reports the four `runtime.codex` rows on
  macOS as well. The other runtimes' sandbox is unchanged. **What to do:** nothing; to use it, follow
  [install.md](install.md#codex-signing-accounts-in).

- **A program in the Linux sandbox sets resource limits, nice value and I/O priority
  for itself only** (muster #924): `ulimit`, `nice`, `ionice` and reading another
  process's limits work as before; setting them by process id, the program's own id
  included, answers `EPERM`. **What to do:** nothing; a script that runs
  `renice -p $$` in a session starts the command with `nice` instead.

- **Rename works on `opencode`, `codex` and `acp` sessions** (muster #872). Only the name
  changes: the id stays, the `202` carries it as `id`, and `session.renamed` carries `id`,
  `name` and `previousName` in place of `from`/`to`. Capabilities gain `renames`. A terminal
  rename onto a name held this way is refused `409`. **What to do:** a subscriber that reads
  `from`/`to` must take both forms. Where one machine relays to another, **update the
  relaying machine first**: an older one announces a `from`/`to` that never happened.

- **A `codex` sign-in is used again only when nothing of its last session can still
  run** (muster #917, ADR 901 § 2a), on Linux. A close now ends everything the session
  started, also a process that hid from the search used before, or that ended its main
  thread and works on in another (muster #925). Where that cannot be shown, because the
  session's keeper was killed, the sign-in is kept back until the machine starts again; `muster doctor` says so. A file that a session writes in its
  home can no longer turn the guard off. A session that takes away the service's right
  to its own folders is repaired and can be closed. A create that would reach this
  service's configuration file or binary, or a `contextRef` that is one of these or lies in
  the state directory, is refused `invalid`; so is `XDG_CONFIG_HOME` in a session's
  environment. **What to do:**
  **close every `codex` session before this update.** One that is open over it ends up
  with its sign-in kept back until a reboot, and a sign-in that the older build had
  already kept back stays so until then as well.

- **A create names the account a session runs on, and the session keeps it** (muster #795):
  `account` on a create, on the session and on its closed record. A create that names none starts on
  the default account once one has been chosen, and is refused `default-account-gone` when that
  account is no longer held. Such a session gets no token and no configuration folder from
  `sessionEnv` or from the login shell. A resume and a relaunch start on the same account.
  Terminal runtime only; the others refuse the field. **What to do:** a default chosen with an
  earlier build takes effect with this one, so check it in the account list
  (`GET /v1/runtimes/{runtime}/accounts`). Update both machines before naming an account on a peer.

- **The Linux sandbox opens granted paths without following links** (muster #918):
  links are resolved when the policy is built, and a path that is a link when the
  launcher opens it refuses the start, naming the path. **What to do:** nothing.

- **The four usage sums can be absent** (muster #891, ADR 805 § 8): `input`,
  `output`, `cacheRead` and `cacheWrite` were always written; a runtime that knows
  only the size of the context now leaves them out of `state.usage`, `lastTurn`,
  a closed session's `usage` and `finalUsage`. No runtime in this release does,
  and those that count tokens answer as before. **What to do:** read an absent sum
  as "not reported", never as zero. A peer on an older build that relays such a
  block writes the four back as zeros, so update every machine before using such
  a runtime. Go importers: the four fields are now `*int64`.

- **`permissionMode: "auto"` is offered on the opencode 2.x line too** (muster #798,
  opencode runtime): a session that asks nothing, with a guard plugin the operator
  configured checking its tool calls. A 2.x guard is not asked about a script of
  the `execute` tool, a stored automation or the worktree tool, so an `auto`
  session has none of them, reads none of the project's `opencode.json`, agents
  or plugins (its `AGENTS.md` is read), and is refused unless every agent the
  runtime lists denies them. **What to do:** write the guard for 2.x (a default
  export with an `id` and a `setup` that calls
  `ctx.tool.hook("execute.before", …)`), and check the machine's own agents: one
  with `"permission": {"*": "allow"}` refuses every `auto` start there. A `read`
  of a `*.env` file still asks (#882).

- **A session's environment can no longer turn a project's configuration back on
  in a pre-approved 2.x session** (muster #886, opencode 2.x): the runtime reads
  `OPENCODE_CONFIG_PROJECT_DISABLE` ahead of the name the driver set, so a
  `bypass` create (or a `sessionEnv` entry) that carried it, empty or `0`, loaded
  the project's plugins, agents and tool servers with every tool already
  approved. The driver now sets both names over the session's environment.
  **What to do:** nothing.

- **Accounts can be signed in to a new runtime, `codex`** (muster #911, ADR 901),
  on Linux. The accounts routes sign one in with a device code. Each open session
  needs a sign-in of its own, so signing in the same address again adds one
  instead of renewing it, and the account list gains `seats`, `seatsFree` and `seatsSignInRequired` on this
  runtime. `muster doctor` has two rows for it. Off unless the config file has a
  `codex` object. **What to do:** nothing; to use it, follow
  [install.md](install.md#codex-signing-accounts-in), and set `defaultRuntime`.

- **A `codex` session can be created and closed** (muster #902, ADR 901), on Linux. It needs a guard, `codex.guard` in the config file: a
  program that judges every tool call and proves itself at every start. It runs only
  in this service's sandbox: a create that has none, or on a machine that cannot
  enforce one, is refused `unsupported` before a sign-in is taken. A refused create
  leaves nothing behind, a session goes on over a restart of the service, and a close
  deletes its conversation. `muster doctor` gains `runtime.codex.guard` and
  `runtime.codex.sandbox`. **What to do:** nothing; to use it, follow
  [install.md](install.md#codex-the-guard-and-the-first-session).

- **A `codex` session takes messages** (muster #903, ADR 901), on Linux. A send starts a
  turn, or joins the running one, and is `submitted` only when the session has read it. A
  message whose turn ended before it was read is written once more, and never a third
  time. An interrupt also ends the commands of its own turn, and no other's. A turn that
  runs while the service restarts goes on and is reported. A create may name a `prompt`, a
  `model` and an `effort`, which are checked against what Codex has. Sessions get the
  messaging tool, which needs no approval.
  **What to do:** close the open `codex` sessions before the update.
  One left open takes messages, but it has no messaging tool, and once its server has ended
  it cannot be started again.

- **A `codex` session whose server ended comes back by itself** (muster #929, ADR 901), on
  Linux and macOS, with its conversation and never without its guard: after a crash, a restart of the
  service or a restart of the machine. The turn that was cut reads `interrupted` and is not
  sent again. While it cannot be started the session reads `unknown` with the reason, and it
  is tried again. A session created with `env` waits for a revive after a restart of the
  service, as on `opencode`. A session whose sign-in is lost, or whose keeper was killed,
  goes on in another free sign-in of the **same** account. After a lost sign-in it does so once, and
  again only after a person has signed the account in once more; a killed keeper costs at most one
  more per session until the machine starts again (Linux; on macOS as a rule none). `model` and `effort` can be switched and go
  with the next turn. **What to do:** nothing. Sign the account in once more than you open
  sessions, so that there is a free one to go to
  ([install.md](install.md#codex-signing-accounts-in)).

- **Nothing a session's own server started outlives the session** (muster #763,
  opencode): an engine's process group is stopped first, as before, and now every
  descendant of the engine is ended too — each **by its own pid, never by a
  group**, and only while its pid, start time and owning user still match — even
  when the stray sweep cannot read the process's environment or find a session
  path on its command line. This closes the case of a tool server that ignores its
  closed input, which is common on the 2.6.6 line. A tool server whose engine has
  **already died** is still only the sweep's to find, and nothing changes on
  Windows, where the engine's Job Object already holds every descendant.
  **What to do:** nothing; stopping a session now ends what it started.

- **A message or a read addressed by a session's old name now reaches it**
  (muster #871): a session-addressed call resolves the `{id}` in its path by the
  id, then the session's **current name**, then a name the open session **used to
  hold**, so a caller that missed a rename no longer gets `not_found`. A read
  returns the session with `previousNames` (newest first, the key absent when there
  are none); a call answered with a receipt rather than a session carries the
  response header `Fleet-Name-Moved: <the current name>` (percent-encoded UTF-8),
  present exactly when the address resolved through an old name. An old name that
  fits more than one live session is refused `409 ambiguous-name`, with the live
  sessions it names in `candidates`. The five verbs that must not act through an
  old name — `close`, `interrupt`, `discard`, `keys` and `rename` — are refused
  `409 stale-name`, naming the session's present id, and change nothing; the other
  verbs act through an old name, each with its own guard. A **current** name wins
  over an old one: if a newer session has taken the name, the newer session
  answers. The history lasts for the life of the open session, across a service
  restart, and is gone once it closes. **What to do:** nothing; a caller that would
  rather fail on an old name can still compare the returned `name`, or the
  `Fleet-Name-Moved` header, against the string it addressed. A call addressed to
  a peer forwards a named `runtime` and returns the peer's own answer: an id the
  peer holds under more than one of its runtimes is now refused `400 invalid`
  asking for `?runtime=` (the calling machine no longer listed the peer and picked
  a row, which answered 200), and a relayed `dead` read names the peer's own
  `runtime` for the record.

## v0.40.0

- **A question cut above its last rows now says it may be missing a start**
  (muster #662, terminal runtime): when a numbered menu had no header, divider
  or opening rule to say where its question began, the driver kept only the last
  three rows above the options and reported them as the whole question, so a
  client showed a fragment as if it were the ask. Such a prompt now carries
  `questionPartial: true`, so a client can show the partial marker and offer the
  raw screen. The flag already meant "its top was above the capture" (#581) and
  "an unnumbered menu's own row bound cut it" (#661); it now reads as "the start
  of the question is not known". The kept rows and the `nonce` are unchanged.
  **What to do:** nothing; a client that already falls back to the partial marker
  shows it now.

- **A session that asked is told when the other one stops without replying**
  (muster #718, both runtimes, needs `sessionCredentials`): a message that
  expects an answer is now watched. When the receiving session finishes, fails,
  meets a usage limit, stops on a prompt or closes without using `reply`, one line
  such as `request #3: session <id> on <machine> stopped: finished` arrives in the
  session that asked, once for each reason, across peers and restarts. What the
  receiver last wrote is read with the new tool `read_answer(number, machine?)`
  or `GET /v1/machines/{machine}/requests/{request}/final-message`. The receipt's
  `reply` gains `notice` and `noticeReason`. No setting turns it on; send
  `"expectsReply": false` for a message that wants neither an answer nor a notice.
  `muster compat --claude` has a new `must` check, `F-STOPTASKS`.
  **What to do:** upgrade both machines of a pair, since a peer that predates this
  tells nothing and is told nothing; stop polling sessions you wrote to; and read
  the limits in the [client guide](client-guide.md), first of all that a
  background command left running holds `finished` back. A client that checks the
  exact list of tools at `POST /v1/mcp` finds a fourth.

- **A plugin an agent definition names now works on the opencode 2.x line**
  (muster #781, opencode runtime): a definition's `agentSpec.plugins` was refused
  on 2.x, where the plugin interface differs. The service now writes each plugin
  as a directory with a 2.x-shaped copy, waits until the runtime lists every named
  plugin `active` by that directory, and refuses the start when one is `failed`,
  never finishes loading, or the caller gives up. The session keeps the project's
  configuration on, but a `plugin.use` policy denies every other plugin and the
  named ones are listed again inline, so a project can neither remove nor replace
  a guard. A session that names a plugin therefore loads no project or user
  plugin; an ordinary 1.x session still loads them. A `bypass` session on 2.x
  is still refused a plugin.
  **What to do:** a plugin written for the 1.x line does not load on 2.x — rewrite
  it as a default export with an `id` and a `setup` function — **before** moving a
  machine to 2.x, because a relaunch of a session that names the old shape is
  refused and the session is kept.

## v0.39.0

- **A transcript row written twice under one uuid reads once** (muster #851,
  terminal runtime): `/record` and `/turns` could serve the same message twice
  when the runtime wrote one row twice under the same `uuid`. One `uuid` is now
  one message, in the place of its first copy, with the content of the last
  copy; a `since` read that starts between the copies does not serve it again.
  The conversation's record index remembers each `uuid`'s first line, so an
  ordinary poll does not read back before its cursor; the index is rebuilt once,
  on the first read of each conversation after the upgrade. A sub-task file, or
  a read with no index, checks only the last 64 KiB, and a copy further apart
  than that is served again. Rows without a `uuid`, and different rows that
  share only their text, stay separate. **What to do:** nothing; upgrade the
  machines.

- **The first move of a large 1.x history now gets time to finish, and a request
  made while it runs answers "being moved"** (muster #770, opencode runtime): a
  history written by the 1.x runtime is moved to the 2.x store the first time a
  2.6.6 runtime is started for that session. That move is now bounded by the size
  of the history (1 s per 4 MB, capped at 10 minutes) instead of the ordinary
  relaunch deadline, so a session too large for the old ~24 s bound finishes
  rather than failing every time. While it runs the session reads `unknown` with
  the reason "its history is being moved to the runtime's 2.x store"; a send is
  refused with that cause, and a revive, interrupt or restart answers retryable —
  ask again. A move that needs more than 10 minutes still never finishes.
  **What to do:** nothing beyond upgrading; a service start on a machine with very
  large sessions can now take minutes, once, while their histories move.

- **`state.memory.bytes` now counts a 2.x runtime's tool servers** (muster #770,
  opencode runtime): on the 1.x runtime a tool server stays in the runtime's own
  process group and was already counted; on 2.6.6 each tool server is in a group
  of its own, so it was missed and the figure read low. The figure is now the
  runtime's group plus, on 2.x, its descendants down to the terminal daemon, so
  the per-session limit (`FLEET_OPENCODE_MEMORY_LIMIT`) and the total budget
  (`FLEET_OPENCODE_MEMORY_BUDGET`) can stop a session earlier than before.
  **What to do:** nothing; if a 2.x session now stops at the memory limit that it
  did not before, the figure is the corrected one.

- **A dead pane with no exit status is no longer read as a successful sign-in**
  (muster #850, terminal runtime): a multiplexer can leave a dead pane's exit
  status empty until it has collected the pane's child. That empty field was read
  as `0`, so a sign-in whose CLI failed could read as one that succeeded and, on
  a machine already signed in, answer `approved`. The status is now read again
  after the server is given a child to collect; if it still does not appear the
  attempt is left **pending** — never read as a success — until a later read or
  the deadline settles it. **What to do:** nothing beyond upgrading.

- **A session whose sign-in is refused on its first turn reads with a failed
  `lastTurn`** (muster #821, terminal runtime): a turn refused at once leaves no
  finished-spinner line, so its refusal notice was never read and the session
  read as idle with no turn at all — indistinguishable from one that was never
  given work. It now reads `lastTurn.outcome: "failed"`, with a reason naming the
  refusal and `retryable: false`; a session that has had no turn still reads with
  no `lastTurn`. **What to do:** nothing beyond upgrading.

- **A sandboxed session in a home with no transcript folder reads a waiting
  message once** (muster #878, terminal runtime): the runtime writes no
  transcript where `~/.claude/projects` is missing, and that absence was read as
  "the message did not arrive", so the message was offered again and its hold
  ended `unknown`. The session's transcript directory is now made before a
  sandboxed start on every mechanism, and a missing transcript is read as
  "cannot tell" rather than as proof the message was lost. **What to do:**
  nothing beyond upgrading.

- **`muster compat --claude` gains a `must` check that a permission row keeps
  taking text after `Tab`** (muster #846): `F-PERM` starts a trusted directory
  whose home directory is its own, with `--permission-mode default` against a
  loopback model, and opens a real tool-permission dialog by asking for a run
  the model can request but not perform — no account is used and nothing is
  spent. It presses `Tab` on the highlighted `Yes` and fails when the row the
  driver now types into (the row that draws the one-cell reverse-video cursor
  that tells a row taking text from a chosen one) draws no cursor, the reading
  session input relies on (#837). **What to do:** nothing; a build where the
  check fails would type an answer into the wrong row.

- **Messages from sessions are bounded per receiving session, and the excess
  waits** (muster #750): a machine accepts at most 20 messages an hour into one
  of its sessions from other sessions. One more is kept for that session's next
  turn, with a `deferred` receipt carrying `limited: true` and a `holdId`, not
  refused. A person's message goes at once and clears the count. The count is
  in the state directory, so it survives a restart and follows a rename. The
  receiving session's `state.messageLimit` carries the occurrence and one
  `session.limited` event announces it. Set the bound per machine with
  `sessionMessagesPerHour` (a whole number from 1 to 1000, or `"off"`); it is
  read at start. **What to do:** nothing. A sender that used to see `refused`
  at the old interim bound now sees `deferred` with `limited: true`; do not
  resend it.

## v0.38.0

- **A message can wait for the receiver's next turn instead of starting one**
  (muster #749): `POST …/input` and the `send_message` tool take
  `turn: "next"`. The answer is `deferred`; the session reads the message inside
  a turn something else starts, and an ordinary send is never held back by it.
  `deliversNextTurn` on `/v1/runtimes` says which runtimes can, `GET …/holds`
  now also lists waiting messages and, for 24 hours, how they ended, and a
  session's own credential may read its own holds. On the terminal runtime the
  message is read at the **end** of a turn, not at its start, and costs that turn
  one more model request; an interrupted turn, or one that ends on an error,
  reads nothing and the message waits. The sessions this service starts now carry
  two of the engine's hooks (`SessionStart`, `Stop`), and `muster compat
  --claude` has a new `must` check, `F-HOOKROLE`.
  **What to do:** nothing; sessions started before the upgrade refuse
  `turn: "next"` until they are started again.

- **A close or an interrupt of a session that does not exist answers `404
  not_found`, not `400 invalid`** (muster #845, terminal runtime): the second
  close of a session read as a mistake in the caller's request, so a close that
  had worked was reported as a failure. A read of the same id already answered
  `404`, and so did the `opencode` runtime. Addressed by a live session's
  conversation id, both verbs now also carry `reason: "conversation-id"` and
  `sessionIds`. **What to do:** upgrade the machine that owns the sessions; a
  relay passes its answer on unchanged. A client that reads `400` with the
  message `tmux: no such session` as "already gone" should read the `404`
  instead, and keep the old test while some machine is not upgraded.

- **An empty multiplexer server on the default socket no longer hides every
  session after a restart** (muster #857, terminal runtime): a server left
  running there with no session answers a listing with `no current target`,
  which was read as a failed listing of the whole machine. After a restart or an
  update the machine read `unreachable` and no session could be listed, read or
  sent to. It is now read as holding no session. A listing of the default server
  that fails for any other reason no longer hides the service's own sessions
  either: they are listed, the source reads `degraded` and `complete` is false,
  and the default server's sessions are left out as unknown, with their saved
  records kept. That holds too for a server that is running but does not answer:
  reading it is now given up, where it used to block the listing and a restart,
  and that holds however long it stays stopped. A default server is given up only
  once it is really gone: a missing socket file, an empty listing, or a refused
  connection. Linux and every other system except macOS believe a refusal
  outright; macOS believes it only when the kernel's socket table agrees the path
  has gone. A server that stays stopped is never read as empty, and its sessions
  stay unknown, not given up, until it answers again (muster #868). At most eight
  reads of it wait at once, and a service that stops normally kills the clients
  still waiting, so it leaves no orphaned client; after a crash or a `SIGKILL` of
  the service, up to eight can stay until the server answers. While a server is
  unknown a rename is refused, and a new session is not given a name last seen
  there. **What to do:** upgrade. A machine that reads `unreachable` for this
  reason recovers on the update; the empty server can be left running.

- **A line break in a session option or a working directory no longer hides
  every session** (muster #830, terminal runtime): the listing was split on line
  breaks, so one such value in one session made the whole server's listing
  unreadable and the machine read `unreachable`. The session is listed with the
  value as it is. **What to do:** nothing beyond upgrading.

- **A create that carries `env` needs the `send` grant as well as `create`**
  (muster #858): the environment a new session starts with can do as much as the
  fields that already took `send`, and a caller holding `create` alone could pass
  it. Such a create is now refused `401`, naming `env`; an absent or empty `env`
  needs nothing more than before. **`POST …/revive` needs `send` too**, since it
  always carries `env`. A relayed call is judged by the machine that owns the
  session, by the grants it gives the relaying machine. A machine with no
  principal table is unaffected. **What to do:** grant `send` to a client that
  passes `env` or revives sessions (`muster principal grant`), or have it stop
  passing `env`. For a client that reaches another machine through a peer, check
  the grants that machine gives the relaying one.

- **A create that reuses a name keeps its marker and asserted name** (muster
  #843): when a session had ended and no listing had run since, a create taking
  its name merged into the old record, and the first listing then dropped the new
  session's marker and identity assertion, on this and every later read. **What
  to do:** nothing beyond upgrading. A session that already lost them does not
  get them back.

- **A working session no longer flickers out of `working` on one frame of the
  spinner** (muster #839): on Linux one frame of the runtime's spinner is an
  ASCII `*`, which was not read. About one read in eight of a running turn then
  said `idle` (under an earlier finished turn) or `unknown`, so a watcher saw the
  status change back and forth all turn long, and a caller could be told to send
  work to a busy session. **What to do:** upgrade the machines. A client that
  debounces these changes can stop doing so.

- **A session on an account folder reports its own folder's credential
  generation** (muster #833): `credentialGeneration` was the modification time
  of the machine's own sign-in store for every session, so a new sign-in to the
  default account made a folder session look out of date, and a new sign-in in
  its folder was not seen. It is now the folder's sign-in, and is absent when
  the folder has none to read. `machine.account` still speaks of the machine's
  own sign-in only. **What to do:** compare a session's `startedAt` with its own
  `credentialGeneration`, not with `machine.account`'s `generation`, and treat an
  absent value as unknown. Outside Linux a folder's value is the newer of its
  state file and sign-in file, so it can move without a sign-in.

- **A failed screen read just after a restart no longer resets a session's
  `state.since`** (muster #842): when the first read a restarted service made of
  a session was a listing whose screen capture failed, the listing saved
  `unknown` over the status kept on disk, so a session idle for hours read as
  idle for no time at all. A read that captured no screen now saves nothing.
  **What to do:** nothing.

- **A renamed session keeps its private directories** (muster #755, terminal
  runtime): after a `rename`, the session's sandbox, agent-definition and
  status-line directories were removed about ten minutes later while it still
  ran, it was listed without its `sandbox`, and a new session under its old name
  took them over. A directory now belongs to the session started with it,
  whatever it is called. **What to do:** upgrade the machines. Sessions already
  running keep their directories where they are; one whose directories were
  already removed does not get them back. A create left unanswered by the older
  build and adopted after the upgrade can read as unconfined for up to 30
  minutes after that call. **On a rollback,** an older build removes, after its
  grace period, the directories of a session renamed since it started, and of one
  started under a name that still had a directory.

## v0.37.0

- **A session whose login shell is too slow no longer starts without its
  environment** (muster #836): the staged variables are withdrawn 20 s after the
  session is made, and a shell slower than that started the agent with none of
  them, including the account folder, so it ran on the machine's own account and
  nothing said so. It now ends with exit status 78 before the agent starts, the
  pane says why, and the session's environment read reports it. The same holds
  for one variable the shell will not set: the pane names it. A shell holds some
  names read-only itself (bash: `UID`, `EUID`, `PPID`, `SHELLOPTS`, `BASHOPTS`,
  `BASH_VERSINFO`; bash 3.2 also `GROUPS` and `FUNCNAME`), and a startup file can
  make any name so. A create that passes one used to start without it in bash and
  is now refused, so a client must not copy a whole environment into `env`. A
  sign-in behaves the same way and answers `failed`, and a sign-in whose program
  never started is no longer read as `approved`. Variable names beginning
  `fleet_env_` are now refused. **What to do:** upgrade the machines, and pass
  only the variables a session needs. If sessions on a machine start ending with
  status 78, read the pane: either its shell startup takes more than 20 s, or a
  name is read-only there.

- **The machine list says when a peer's values were learned, and a restarted
  peer is read again at once** (muster #592): for up to five minutes after a
  peer restarted onto a new build, `GET /v1/machines` could show the old build
  beside a fresh `observedAt`. `build.observedAt` and
  `maxInputBytesObservedAt` are new, and the entry's `observedAt` dates only its
  `status`. A peer is now read again within seconds of answering, while there is
  traffic or an event subscriber. **What to do:** upgrade the machine that
  answers the list; nothing is needed on the peer. A rollout check should read
  `build.observedAt`.

- **A create's audit record shows what became of its prompt** (muster #751): it
  read `pending` on the terminal runtime and `unknown` on `opencode` whatever
  happened to the prompt, and a relayed create left less on the machine it
  entered. The record now takes the settled outcome, a relayed create is recorded
  on both machines, a caller who is human by the `human-relay` grant is recorded
  so on the owning machine, and a retry links a failed create's record to the
  session when the driver knows that call delivered. An `opencode` create's `201`
  now carries `promptDelivery`, as the terminal runtime's does. **What to do:**
  upgrade the machines; until both ends of a relay run it, the entry machine
  records as before. A client that took a missing `promptDelivery` on an
  `opencode` create to mean no prompt was sent already had it wrong.

- **A model or effort switch the runtime applies later is now recorded** (muster
  #775, terminal runtime): one made before the first turn, or accepted by a
  person at the runtime's own prompt, left `model` / `effort` on the old value.
  A switch declined within the call is no longer recorded as applied. **What to
  do:** nothing; upgrade the machines. Read the session again after a `queued`
  or `unknown` switch.

- **A session made by hand is no longer listed as confined** (muster #838,
  terminal runtime): after a confined session ended by itself, a session opened
  by hand under its name was listed with its `sandbox`. The listing now says so
  only for the session the sandbox was made for. Sessions already running are
  recognised as before. **What to do:** nothing; upgrade the machines.

- **The service is no longer listed at nice 19 on Linux** (muster #761): a
  background task (deleting a closed session's directory, measuring scratch
  space) could lower the process's main thread, which then stayed lowered for the
  life of the service, so a process listing showed the whole service at nice 19
  while every working thread ran at 0. **What to do:** nothing; upgrade the
  machines. A service already showing it keeps it until it restarts.

- **`respond` no longer types into the text row of a permission or plan dialog**
  (muster #837): with the highlight on `Yes`/`No` after `Tab to amend`, or on
  `Tell Claude what to change`, `choice` typed its digit into the row, and
  accepting the row handed in half-typed words and copied them into the receipt.
  `choice` now moves the highlight off the row first; accepting such a row, or
  choosing the empty plan row, is `refused`. **What to do:** upgrade the
  machines. A client that accepted the highlighted row on these two dialogs
  while the highlight was on a text row must send `choice`.

- **The service describes its API, and an unknown route answers in the error
  envelope** (muster #744): `GET /v1/openapi.json` lists every route with its
  parameters, bodies and answers. An unknown path is now
  `404 {"error":{"kind":"not_found","reason":"no-such-route",…}}` and a wrong
  method `405 {"error":{"kind":"invalid","reason":"method-not-allowed",…}}` with
  `Allow`, where both were plain text. **What to do:** a client that read a plain
  `404` as "this build has no such endpoint" must accept the two reasons too.
  Machines that relay need nothing: a build that calls a route added after this
  one already reads both forms.

- **A relayed receipt keeps `sessionIds`** (muster #756): a send addressed by a
  conversation id to a session on a peer was refused without the field, so the
  caller had only the prose in `reason` to find the ids to use. A send to a
  local session was never affected. **What to do:** nothing; upgrade the
  machines that relay.

- **A session is no longer listed as confined on a leftover report** (muster
  #834, terminal runtime): after creates that got no answer under one name, an
  unconfined session could be listed with another attempt's `sandbox`. The report
  is now withheld until it is known whose it is, so a confined session among such
  attempts can be listed without `sandbox` until a repeat of the create adopts
  it. **What to do:** nothing beyond repeating the call, as for any
  `create-outcome-unknown`.

- **A turn waiting on the API is read as working** (muster #835): while the
  runtime retries a request it draws a countdown in place of its spinner line
  (`529 Overloaded · retrying in 3s · attempt 4/10`, `Waiting for API response ·
  will retry in 4m 11s · check your network`), which the driver did not read, so
  the session showed `idle` or `unknown` and could be sent more work (measured on
  2.1.358 on Linux). **What to do:** nothing; upgrade the machines. Their
  `status` for those screens changes to `working`.

- **`choice` no longer types into a question card's text field** (muster #829):
  with the highlight on the free-text row, the option's digit was typed into it
  and the receipt read `submitted` while the question stayed up. The driver now
  moves the highlight off the field first. Also: accepting a filled row no longer
  adds a space to its text; accepting, or naming, the empty row from there is
  `refused`; and `choice` naming the empty free-text row of a multi-select
  question is `refused` instead of only ticking it. **What to do:** nothing;
  upgrade the machines.

- **An opencode session reports `state.since`** (muster #733): every state of
  that runtime came without one, so a client could not tell how long a session
  had been idle and had to treat it as not measured. It is the time the status
  was first observed: it moves when the status changes, a failed status read
  leaves it, and after a service restart it starts at the first read (a session
  left parked keeps the time it was stopped, and its evidence says so). Where a
  turn ran between two reads, it may be taken from the runtime's record of when
  that turn ended, which the evidence also says. On the 2.x line a listing now
  reports a parent as `working` while its sub-task runs, as a single read
  already did. **What to do:** nothing; upgrade the machines.

- **An account can be added through the service** (muster #794):
  `POST /v1/runtimes/{runtime}/accounts/login`, then the code with
  `PUT …/accounts/login/{id}` (`credentials` grant for all three, the read
  included). The sign-in runs for a new account folder in the sessions' context,
  and the account is listed only once a throwaway session has answered on it.
  The same address again renews that account; the machine's own address is
  refused. **What to do:** nothing. On macOS, adding needs the service and its
  session server in the Background context.

- **A reused `Idempotency-Key` with a different body is now refused** (muster
  #758): such a create answered with the first session, as if it were a repeat,
  so the caller believed its own request had run. It now answers `409`
  `conflict`, `reason: "idempotency-key-reused"`, and starts and delivers
  nothing. This holds on both runtimes. An exact repeat is still answered with
  the first session; key order and white space do not count. The machine that
  owns the session compares, so the change takes effect when that machine is
  upgraded, and a key recorded before the upgrade is answered as before.
  **What to do:** a client whose retry rebuilds the body (a new time stamp or a
  changed `prompt`, for example) must send the same body again, or mint a fresh
  key.

- **A command trusts a key list for signed human proofs** (muster #742):
  `muster human-proof trust|untrust|list` edits `humanProof.trust` in the config
  file, with a check that the file holds a key and a dated backup. **What to do:**
  an installer can call `trust` in place of editing the config, then restart the
  service.

- **A session with reduced motion is read as working** (muster #832): with that
  setting on, the runtime draws its running status line as `● Nucleating…`, which
  the driver did not read, so a turn in progress showed `unknown` and then
  `idle`, and could be sent more work (measured on 2.1.358 on Linux). **What to
  do:** nothing; upgrade the machines. Their `status` for those screens changes
  to `working`.

- **`muster compat --opencode` judges a 2.x build** (muster #797): it spoke only
  the 1.x routes, so 2.6.6 could not be certified. A 2.x candidate is now checked
  over its own wire, with one turn against a model the check serves on loopback:
  no account, no spend. **What to do:** run it before a machine takes a build of
  either line.

- **On 2.x an agent's pinned model is judged at create** (muster #797): the 2.x
  agent list spells the pin differently and it read as "none", so a create naming
  an agent whose model the provider policy does not allow was accepted. **What to
  do:** nothing, unless a definition pins such a model; its create is now refused.

- **A state document that cannot be saved now says so** (muster #776): a failed
  save of the session labels or the session history was discarded, and the next
  restart lost what had not been written. The service now logs it, once when the
  saves start failing and once when they succeed again, and `GET /v1/health`
  names each document that is behind, and since when, under `stateBehind`. The
  request that caused the save still succeeds. **What to do:** have a monitor
  that polls health treat `stateBehind` as a fault.

- **A terminal session on Linux is read with the bullet it draws** (muster #827):
  the runtime there draws `●` where the driver knew only `⏺` (measured on
  2.1.358). Such a session could read `quota_blocked` from an old notice it had
  already worked past, or from an answer that only mentioned a usage limit, and
  `Turns` returned no text above an open question. **What to do:** nothing;
  upgrade the machines that run sessions on Linux. Their `status` for those
  screens changes to `idle`.

- **Plan figures are filed under the account a session runs on** (muster #793):
  the status line of a session on an account folder was told to read the
  machine's own account file, so its figures carried the wrong address and were
  then shown nowhere. Each account in `GET /v1/runtimes/{runtime}/accounts` now
  has `planLimits` (figures and reset times), and the terminal runtime's
  `credentials` rows include the account folders' accounts, so a machine may now
  list more than one of them at once. A session already running on an account
  folder keeps its old status line command and is shown with no figures until it
  ends. **What to do:** restart such sessions.

- **Retrying a create that timed out no longer starts a second session** (muster
  #757, terminal runtime): when the call that starts a session gets no answer,
  the create now answers `504` `unreachable` with `reason:
  "create-outcome-unknown"` and **keeps its `Idempotency-Key`**. Repeating the
  call adopts the session the first one started, or starts again only after the
  service has looked and not found it (with `Retry-After` for the first 30
  seconds). An adopted create does not type its `prompt` and says so
  (`promptDelivery: refused`). A repeat of a create that carried a prompt no
  longer answers with `promptDelivery` absent: it is `refused` or `unknown`.
  **What to do:** on that `reason`, repeat with the same key and body, never a
  fresh key; on a `refused` prompt, send it with `input`. A key recorded by an
  older build is settled the old way (matched by name and directory). Running an
  older build again after this one reads an unsettled key without its attempts.

- **A send is no longer delivered unlabelled when `from.session` does not
  print** (muster #787): a session holding a code point this build's Unicode
  tables do not assign left a sender that is not a human relay with no
  `[from: …]` line. The session is now dropped from the label, and `agent` is
  kept when it prints, else reads `unidentified`. This includes a session acting
  with its own credential whose id holds such a code point. **What to do:**
  nothing.

- **A replayed create no longer rewrites an input audit log it cannot open on
  every call** (muster #782): that rewrite now happens at most once a minute, as
  a compaction does, and nothing rewrites the log after the service has closed
  it, so a create that settles late cannot replace a file the next process is
  writing to. A dropped record that no rewrite reached before the process ended
  is read back as `unknown` with no session. **What to do:** nothing.

- **The accounts of a machine can be listed** (muster #792):
  `GET /v1/runtimes/{runtime}/accounts` (`read`) gives each account's address
  and plan, its state (`ok`, `limited`, `sign-in-required`, `unknown`), how many
  sessions run on it and which is the default;
  `PUT …/accounts/default` (`credentials`) names another. **A create does not
  use the default yet** (muster #795). The `credentials` rows of
  `GET /v1/runtimes` are unchanged. A refused sign-in of an account folder now
  clears on a new sign-in in that folder, not on a change to the machine's own
  state file. **What to do:** nothing.

- **A session change made with the single shared token is now in the service
  log** (muster #784): with no principal table, a create, send, close,
  interrupt, rename, respond or any other change wrote no `audit:` line, allowed
  or refused. It now writes the line a principal's call writes, with
  `actor="shared-token"` (never the token's value), and a call refused because
  `FLEET_ALLOW_MUTATIONS` or `FLEET_ALLOW_RELAY` is off writes `outcome=DENIED`.
  **What to do:** nothing; such an install writes more log lines than before.

- **The runtime's second question card is read** (muster #822): a card opening
  `Ask · <header>`, with a `Type something else` row and no chat row (measured on
  runtime 2.1.352 to 2.1.358). Before this a single question offered no
  `freeText`, and a multi-select one was held as `unknown` or read as a menu
  whose boxes nobody could tick. Both now report `multiSelect` and `freeText`
  and can be answered. The header is no longer part of `question`, so that card's
  `question` and `nonce` change. Cards of the other design read as before.
  **What to do:** nothing to configure. A client should not assume `choices` is
  always followed by a review screen: a lone multi-select question on this design
  has none, so that call **hands the answers in**, and its receipt says so. A
  fleet needs both machines upgraded for both to read the card.

- **A create that ran out of time waiting for a tool server is now retryable**
  (muster #764): on the opencode runtimes, a create, a relaunch or a `revive`
  whose operator tool server was still `pending`, or not listed, when the wait
  ended answers `unreachable` (504, `retryable: true`) instead of `unsupported`
  (501). A server that is `failed`, `disabled` or `needs_auth`, and one that
  cannot be given to the session, stay `unsupported`. The wait itself is
  unchanged, and can be about 25 seconds. **What to do:** a client that follows
  the kind will now send such a create again; bound its own retries.

- **A send is refused when the composer cannot be read just before the paste**
  (muster #806): on the terminal runtime, when the screen cannot be captured,
  shows no composer, or cuts the composer off so that none of its rows can be
  told, the receipt is `refused`, nothing is pasted and no submit key is
  pressed. Before, the send went on, and a block a person pasted in that gap
  could be submitted as the service's own. A composer taller than the pane is
  still read as far as it shows. **What to do:** send again; the reason names
  what could not be read.

- **A refused session no longer reads `idle` when its earlier output is still on
  screen** (muster #826): on the terminal runtime, a usage-limit refusal with an
  earlier answer or a tool call a few rows above it now reads `quota_blocked`,
  carries `state.quota` and is counted as cut off, so the resume after the reset
  reaches it. **What to do:** nothing.

- **A record entry names who sent it** (muster #738): a user `text` entry of
  `GET …/record` that this service delivered now carries `sender`, and
  `labelLine` when a label line was written into the text. Both fields are
  additive and `format` stays `1`. They come from what the service verified at
  the call, never from the text, and end with the input audit's retention.
  **What to do:** to have a principal's messages named, give it a `kind` in the
  config (`service` or `channel`); without one they read `unknown`. Upgrade both
  machines of a fleet: a peer on an older build serves and relays entries without
  the two fields, and its relayed sends read `unknown`. On the terminal runtime
  a page of the record can end just before a new entry while the send that wrote
  it is still checking which line it became, for at most ten seconds from the
  first read that meets the entry; a `session.record` follows, so a client that
  reads by cursor gets the entry with its sender.

- **Two people's identical text is two messages** (muster #738): sends carrying
  different human proofs are no longer folded into one held, unconfirmed or
  still-posting message on a machine that prints no person line. A repeat by the
  same person is answered as before, including a retry of the same request: a
  proof refused only because it was already used or has expired still says whose
  retry it is, and nothing else (the send is not that person's and names no
  one). The person's own later send with a good proof is a message of its own:
  it is never answered from the lapsed one. A proof refused for any other reason
  matches no one, so on a machine that prints no person line a retry with such a
  proof is a second message. **What to do:** nothing.

- **A session can run on a second account** (muster #790): on the terminal
  runtime, a create whose `CLAUDE_CONFIG_DIR` names a directory under
  `<state dir>/accounts/` now gets that folder prepared before it starts (shared
  entries linked, state file copied without the account's identity), answers such
  as folder trust carried between the folders, and a sandbox that keeps it to
  that folder. A path under `accounts/` that is not such a folder is refused
  `invalid`. Signing in to the folder is still a manual step
  ([install.md](install.md#account-folders-a-second-account-for-the-terminal-runtime)).
  Also new on the terminal runtime, for every account: a `sandbox` grant or
  working directory that takes in `<state dir>/accounts`, or lies in another
  account's folder there, is refused `invalid`, and so is a write grant or
  working directory inside any account folder, so a sandboxed session cannot
  renew its sign-in there. Where the agent is installed above the state
  directory, a sandboxed session on any account is no longer granted the state
  directory, or the loose files beside the way to it. **What to do:** nothing,
  unless you already pointed `CLAUDE_CONFIG_DIR` inside that directory, or grant
  sandboxed sessions the whole state directory or a folder above it.

- **A create no longer answers `201` with an empty body** (muster #774): when
  the new session's state could not be read inside the create (the read failed or
  ran out of time, or the session's process ended at once), the answer could not
  be encoded and reached the caller as a success with no body, so the session's
  id was lost. It now names the session, with `state.status` `unknown` and the
  cause in `state.evidence`. Separately, any answer the service cannot encode is
  now logged and answered as `unreachable` (504, `retryable: false`) instead of
  a success with no body. **What to do:** nothing; a caller that reads
  `state.status` should treat `unknown` as "read it again", not as dead.

- **A failed turn no longer leaves the session refusing input** (muster #788):
  after a turn that failed, the runtime shows `Send a message to try again` in
  its empty input box with its cursor drawn over the first letter. That one
  letter is not dim or grey, so the hint read as text a person had typed: the
  session reported unsent input and `…/input` was refused. It now reads as an
  empty box. A draft with the cursor on its first letter still reads as unsent,
  a one-letter draft included. **What to do:** nothing; sessions stuck this way
  read correctly on the next look.

- **A session title under a question or permission dialog is no longer read as
  part of the dialog** (muster #799): the runtime draws the title row under a
  dialog too. A long title could be taken for an option or hide the whole prompt
  (the session then did not read as waiting on anything), and a title's words
  could name a footer or a countdown. The dialog now reads as it does for an
  untitled session: the same prompt, options, kind and nonce, a narrow pane that
  wraps the dialog's key hint included. **What to do:** nothing.

- **Plan usage: a refused request's figure is now saved, and a status line relay that finishes late
  no longer makes an old figure look new** (muster #777): the engine's API time counter does not grow
  on a refused request, so a window that reached its limit that way could stay at its earlier
  percentage until it reset. It is now read from the refusal, and `fetchedAt` moves with it. This
  completes a change already out since v0.35.0 (muster #772): `fetchedAt` no longer moves on an idle
  session, and a session reports its figures from its first proven answer, which after an upgrade
  from an older build can be its second. **What to do:** nothing; an old `fetchedAt` on an idle
  session is expected.

- **A pre-approved opencode 2.x session now reads the project's `AGENTS.md`**
  (muster #778): such a session is started with the project's configuration
  disabled, which also kept its `AGENTS.md` from the model. The service now copies
  the files an ordinary session reads (the working directory's and those up to the
  git root) into the session. The project's plugins, agents and `opencode.json`
  stay out. A link leading out of the project is not followed, and a confined
  session gets only what its sandbox opens. **What to do:** nothing; a running
  session gets the files at its next relaunch.

- **A panic while a session's messages are read no longer ends the service**
  (muster #808): on the opencode runtime, the event feed's `session.record` read
  and the shared read of a session's message list run where nothing recovered
  them. Each is now recovered and logged with its stack. The feed skips that one
  event and goes on; a request waiting on the shared read gets an error. No such
  panic is known today. **What to do:** nothing.

- **`…/turns` returns a repeated message id once** (muster #807): on the
  opencode runtime, when the engine's message list held one assistant message id
  twice, `…/turns` returned it as two turns. It now follows the record read's
  rule: the place of the first copy, the content of the last finished one.
  Whether an engine ever repeats an id is not verified. **What to do:** nothing.

- **A usage-limit block knows when it resets, and the service can resume what it
  cut off** (muster #623): `state.quota` gains `resetsAt`, `state`
  (`reset_due`, two minutes after `resetsAt`) and `loginChanged`; a record's
  `rate_limit` entry gains `resetsAt`. **The rule changed:** the reset time used
  to be for display only. It still never clears a block, but `reset_due` now says
  one session may be asked again, so the test for "do not send" is
  `state.quota != null && !state.quota.lifted && state.quota.state != "reset_due"`.
  New: `POST /v1/runtimes/{runtime}/quota/resume` (grant `send`), the
  `session.resumed` event, `quotaResume` on `GET /v1/health`, and the
  `quota.resumeAfterReset` setting, **off by default**. A stream also sends
  `machine.quota` and `session.state` again when a reset time passes or becomes
  known. **What to do:** a client that decides whether to send may add the
  `reset_due` test; one that counts `machine.quota` events should expect more
  than one per block. With the default settings nothing is sent.

- **A record that repeats a message id no longer ends the service** (muster
  #800): on the opencode runtime, when the engine's message list held one id
  twice in a row, a `…/record` read got a cut connection, and with an event
  feed open the whole service ended. A repeat further on was returned twice.
  Each id is now one message: in the place of its first copy, with the content
  of its last finished copy, or of its last copy when none is finished.
  `…/turns` follows the same rule since #807. **What to do:** nothing.

- **An opencode session with a large agent definition relaunches again**
  (muster #762): a definition within the size limit could be stored over the
  limit it is read back under, because JSON writes characters such as `<`, `>`,
  `&`, quotes and line breaks longer than they are. Its session was then listed
  `unknown` after a restart or a park. The read limit now covers the longest
  encoding, so a session already stored that way comes back too.
  **What to do:** nothing.

- **Every opencode session starts with the messaging tool** (muster #639): with
  `sessionCredentials` on, a session the `opencode` runtime starts in isolated
  mode is given the tool that lists sessions, sends to one and answers one, and
  its state says so in `messagingTool`, or says why not. With the setting off,
  the default, those states carry `messagingTool.available: false`. **What to
  do:** nothing to switch on beyond `sessionCredentials`; give `FLEET_ADDR` a
  fixed port; a session that was already running gets the tool when its runtime
  next starts.

## v0.36.0

- **A long sender keeps its session and machine on the label, and `from` has a
  size limit** (muster #760): on `…/input` and on a reply, a `from.agent` over 256
  bytes or a `from.session` over 512 is now `400`, and nothing is delivered or
  stored. The name on a `[from: …]` line still holds 64 code points, but a longer
  `agent · session · machine` is now cut part by part instead of from the end:
  the agent first, then the session, then the machine, each cut ending in `…`, so
  such a label reads differently. A label that fits is unchanged. The machine
  that owns the session writes the line, so a peer on an older build still cuts
  from the end. **What to do:** ordinary senders need to do nothing; a caller
  that sends a longer `agent` or `session` must shorten it.

- **`permissionMode: "auto"` on the opencode runtime** (muster #656): a session
  that asks nothing, as `bypass` does, and whose tool calls a guard plugin checks
  and may deny. Send it with an `agentSpec` whose `plugins` names one of this
  machine's `opencode.plugins`; it needs the `send` grant. It is listed in
  `createPermissionModes` only where a plugin is configured and the runtime is on
  the 1.x line. At least one plugin the definition names must register a
  `tool.execute.before` hook, or the create is refused. **What to do:** nothing,
  unless you want it.

- **The input audit no longer rewrites its log for each record** (muster #752):
  recording or dropping one record now appends a line, and the file is rewritten
  in batches, so an input costs the same however large the log is. An expired
  record leaves reads at once, as before, but stays in `input-audit.jsonl` a
  little longer, usually up to an hour of use. A log written by an earlier build
  loads unchanged. **What to do:** nothing to upgrade. **Before rolling back**,
  note that an older build ignores the new removal lines and reads the records
  they dropped (a replayed create's) back.

- **A very long session title no longer hides the input box** (muster #773):
  the runtime prints the title inside the rule above the box, so a title wider
  than the pane left that rule unrecognised. The session read `unknown`
  (`no-composer`), every input was refused, a draft in the box went unseen, and a
  rename never reached the runtime's own title. A box holding more rows than it
  shows was misread the same way under any session name. A screen where the box
  is there but its top row cannot be identified now reads as clipped
  ("cannot tell") rather than absent, and nothing on it can confirm a delivery;
  the same now holds for a box whose closing rule the pane cut off, whose rows
  above are no longer counted as the box's own. Above an input box, the words of
  such a title are no longer read as a usage limit, a failed turn or a working
  spinner (for the row under a dialog, see muster #799 above). **What to do:**
  nothing; sessions stuck this way read correctly on the next look.

- **The service log writes request text escaped and cut** (muster #759): a session
  id or machine name holding a line break used to put the rest of its text on a line
  of its own, which read like a separate record. In `audit:` lines, `target=` is now
  quoted as a whole, `target="<machine>/<id>"`, when it holds a space, a quote, a
  backslash or an unprintable character, and long ids, machine names and actor names
  are cut with `...`. An ordinary name is written as before, emoji included. **What
  to do:** nothing, unless a script of yours matches `target=` for a session whose
  name holds a space; match the quoted form for those. The `tmux: send session=`
  line and the peer-call failure line's `on_behalf_of=` follow the same rule.

## v0.35.0

- **`model` and `effort` on a session now mean what was asked** (muster #611):
  the create's values, then each confirmed switch, kept across a restart, a
  rename and on the closed record. What the runtime was seen to run is the new
  `modelObserved`; on the opencode runtime a pinned session's read by id gave
  that in `model` before. **What to do:** a client that reads `model` as proof of
  what ran must read `modelObserved`. A peer on an older build still sends
  `model` with the old meaning.

- **A session says who opened it** (muster #612): `openedBy` and `parent`, on the
  session and on the closed record, from what the service verified, never from
  the create body. A host names the person with the acting-person headers, or the
  session with the new `Fleet-Acting-Session`, under the `acting-person` grant.
  **What to do:** set `"kind": "service"` or `"channel"` on the principals that
  are one, or their sessions read `unknown`. See `docs/api.md`. A relayed create
  now also carries the acting person, which it did not before. **Before rolling
  back**, take `kind` out of the config: an older build refuses to start on it
  (`unknown field "kind"`).

- **`GET /v1/sessions?detail=list`, a leaner session list** (muster #608): what
  `detail=summary` leaves out (`evidence` sentences, the `attach` argv) and also
  `state.usage.lastTurn`; the usage totals and `context` stay. `full` (the
  default) and `summary` answer as before, and the session read keeps every
  field. **What to do:** nothing, unless you want the smaller list. A service
  that predates the value answers `400`, so fall back to `summary` against it.

- **opencode 2.6.6 is now a supported runtime** (muster #704). The driver admits
  exactly one build of the 2.x line, **2.6.6**, on the strength of the full gated
  integration suite run on both lines; every other 2.x build is refused by name,
  and the 1.x floor is unchanged at 1.19.4. A machine holding 2.6.6 starts its
  sessions on the 2.x wire, and a session recorded on 1.x is relaunched onto 2.x
  the first time. **Moving a session to 2.x is one way**: a 2.x session is refused
  on a 1.x runtime and does not move back. See `docs/install.md` and ADR 575.

- **A paced relaunch of a runtime's sessions** (muster #714): `POST
  /v1/runtimes/{runtime}/relaunch` closes and resumes them a few at a time, as a run that
  survives a restart of the service; `GET` and `DELETE …/relaunch/{id}` read and cancel it.
  It needs the `close`, `create` and `send` grants together. New in the capabilities:
  `relaunches`, declared by the terminal runtime when it can read conversations, and declared
  false by the opencode runtime. New refusal: a call that would change a session while a run
  holds it is `409` with reason `relaunching`, retryable. See `docs/api.md`.

- **On Linux, session runtimes start in a low-weight systemd slice** (muster #706):
  `muster_sessions.slice`, CPU and IO weight 20, so work inside a session cannot take
  the CPU the service needs to answer. It applies to runtimes started after the
  upgrade; running ones are left where they are. **What to do:** run
  `muster service install` once, which writes the slice's unit file. A `MemoryHigh=`,
  `MemoryMax=` or `CPUQuota=` on the service's unit no longer covers the sessions:
  move it to `FLEET_SESSION_MEMORY_HIGH` or `FLEET_SESSION_CPU_QUOTA`, both unset by
  default. `FLEET_SESSION_SLICE=` (empty) turns the slice off. Where `systemd-run`
  cannot be used, sessions start as before. A new `doctor` row, `runtime.slice`, says
  which of these holds. See `docs/install.md`.

- **A session is answered by request number, and can list, send and reply over MCP**
  (muster #638): `POST /v1/mcp` and `POST …/requests/{request}/input` are new, and a
  session's own credential may reach them (the second only for a request it
  received). A message that expects an answer opens `[from #<number>: …]`, so
  anything that parses `[from: ` must accept that too. A sender's name in that line
  loses every bracket except round ones. On the `opencode` runtime a labelled message
  now opens with the same first line; it had none. A held send follows its session
  through a rename made through this API. A send whose session id is longer than
  512 bytes is now refused with `400`. See `docs/api.md` and
  `docs/adr/638-a-session-is-answered-by-request-number.md`.

- **A create that fails or times out no longer touches another session's files** (muster #717,
  terminal runtime). The service now holds a session's name for the whole create, so two creates
  that ask for one name at the same time both succeed, the second as `<name>-2`; before, the second
  was refused as a duplicate and removed the first one's sandbox directory. A create whose context
  ended while the multiplexer was starting the session keeps the directories kept under its name,
  and they are removed once no session of that name is listed. A repeat of an idempotency key that
  arrives while the first create is still running now waits for it and answers with its session; it
  answers `unreachable` (retryable) if its own deadline passes first. New refusals, only where the
  session names cannot be read and the create would keep files under the name, or files are already
  there: `conflict` when a session of that name is running, `unreachable` (retryable) when that
  cannot be told either.

- **An agent definition can name tool servers, carry commands and name plugins** (muster #631,
  `opencode` runtime). `agentSpec.mcpServers` requires servers the operator has configured;
  `agentSpec.commands` carries text the agent follows when a message starts with `/<name>`;
  `agentSpec.plugins` loads files the operator lists in the new `opencode.plugins` setting, or refuses
  the session (1.x runtime line only). No refusal of a definition that names a plugin carries the
  `agent-spec-unsupported` reason: do not answer one by starting the agent by name, which would run it
  without the plugin. Read `capabilities.agentSpecParts` first: a build without it
  ignores all three fields. A session created with any of them is stored so that an older build
  refuses to relaunch it rather than start it without them. See `docs/api.md` and `docs/install.md`.

## v0.34.0

- **`muster service install` drops a retired `FLEET_*` key from the unit, and prints one line per kept
  variable** (muster #676). An install, an update included, now leaves a retired `FLEET_*` key out of the unit
  it rewrites and names it in a `dropped` line; before, every `FLEET_*` name was kept. The single
  comma-separated list of carried names is now one `kept` line per variable, with the class of a `FLEET_*` one
  (`ordinary`, `escape-hatch` or `unknown`); `LANG` and `LC_*` print as a bare name. The `carried N
  variable(s)` line stays, without the names. No value is printed, as before. **What to do:** a script that
  read the names from that one line must read the `kept` lines instead. See `docs/install.md`.

## v0.33.0

- **An opencode prompt-free (`permissionMode: "bypass"`) session no longer needs a `sandbox`**
  (muster #655): a caller whose keys hold `send` may start one unconfined, with no `createPolicy`
  rule required — the grant is the boundary, exactly as on the terminal runtime. Its tools are
  pre-approved and a path outside its working directory is not asked about. To keep it stricter,
  name a `sandbox` on the create or add a `createPolicy` (`access`, `sandbox`) rule for the machine;
  a `sandbox` the host cannot enforce is still refused, with that capability's own reason. See
  `docs/spec/api-http.md` and `docs/install.md`.

- **A proven turn can name the person in the delivered text** (muster #604). Where
  the host says more than one person holds sessions on a machine — a new optional
  `humanProof.people` file with `count` and a list of `{id, name}` — an `input`
  carrying a valid `Fleet-Human-Proof` arrives with a first line `[person: <name>]`
  in the same form as `[from: …]`. With one person, no file, or `count` of one,
  the delivered text is byte-for-byte as before; the feature is opt-in per machine
  and re-read on the file's change, so no restart is needed to change a name or the
  count. The name comes from the host's file, never the proof, and the proof's
  person id stays in the input audit (`person`). `[from: …]` wins — a labelled send
  is never also given a person line — and a proven slash command is delivered
  exactly as typed, with no line above it. An unlisted id, or a name that
  normalises to nothing, reads `[person: unidentified]`. A send held by the service
  fixes the name when it arrives and replays it on release. See `docs/api.md` and
  ADR 604.

## v0.31.0

- **A session's `quota_blocked` status now means the runtime refused THAT session,
  and the account block is reported separately** (muster #622; a compatibility
  change, so a minor bump). A usage limit belongs to a credential, so the service
  states it once — `sources[].quotas`, `machine.quota` — and every session on that
  credential carries it as `state.quota`. The `status: "quota_blocked"` value
  narrows to the session whose own record shows the newest entry is the refusal;
  a session on a blocked credential that was not itself refused keeps the status
  its own screen shows (`idle`, `working`, `waiting_input`) and carries the block
  beside it. Measured on the machine that prompted this, 97 sessions read
  `quota_blocked` while 2 had been refused. **A client that read a session's
  `quota_blocked` to mean "the account is blocked" must read `state.quota` and
  check `state.quota.lifted`** (equivalently the credential in
  `sources[].quotas`); `state.quota.cutOffAt` is present on a session that was
  itself refused, and `state.quota.lifted` says the account recovered while that
  session's own refusal stands. A block is in force only while `state.quota` is
  present and not `lifted`: **do not send while one is in force, and send to a
  `lifted` session — that is how its cut-off resumes.** A cut-off session's
  status still clears only on a recorded answer dated after the refusal, or on a
  send the caller submits to it — never on a session merely seen working. See
  `docs/client-guide.md`, `docs/spec/session-abstraction.md` (F65) and ADR 622.

- **A quota block now clears only on a recorded answer, not on a session merely seen working** (muster #621). A session observed `working` used to end a credential's usage block, but a spinner is a turn that only just started — a retry a still-refusing account will fail looks the same — so it could clear the block for a session that then failed. The block now ends when a turn the credential served, dated after the newest refusal, appears in any session's own record on that credential (#489), or, where no record store exists, when a turn this driver saw begin after the refusal and then finish clean. A record that opens but holds no answer is not proof the account serves, and the newest refusal is remembered across reads, so a listing that omits the session whose record dated it does not read the account as unblocked. See `docs/client-guide.md` and `docs/spec/session-abstraction.md`.

- **`muster doctor` gains an `env.overrides` row** (muster #675). It judges the `FLEET_*` variables the environment sets against the binary's own key table (`cmd/muster/envkeys.go`), warning on a temporary **escape hatch** (naming its value, the issue it works around and, once that issue is fixed, the release that fixed it, so the row reads as a reason to remove the setting rather than to keep it — today only `FLEET_TMUX_COMMAND_CHANNEL`: #543, fixed in v0.23.2), a **retired** variable the binary no longer reads (only its name and the release that dropped it), and any `FLEET_*` name the binary does not know at all. It is a warning, never a failure, and it prints a value only for an escape hatch (`FLEET_TOKEN` and `FLEET_PEERS` may hold credentials). See `docs/install.md`.

- **The start-up trust-seed pass runs after the port opens** (muster #679): the fixed start-up steps no longer include the pass over the configured trust roots, so a pass that a contended disk makes slow cannot keep `/v1/health` from answering (#508's bound). A worktree created before the pass ends is still seeded per-create. See `docs/deploy.md` and ADR 508.

- **Muster closes a session that is `done` or past its idle lease** (muster #694). A session carrying `done` that has been quiet for `FLEET_DONE_IDLE` (default 5m), or `idle-close=<minutes>` and quiet that long, is closed by the service, and `session.closed` says why (`reason: done|idle-lease`, `principal: muster`). Never closed: a `keep` label, input the service holds, a pending prompt, unsent text, a turn in progress, or (for `done`) a turn that ended 15 minutes after the label. It is **on by default and acts only on those two labels**; `FLEET_AUTO_CLOSE=off` turns it off and `dry-run` reports what it would close on `GET /v1/health` and closes nothing. A client that swept for `done` itself may stop; its sweep stays safe alongside this. See `docs/spec/session-abstraction.md` §2.1.

- **A retired `FLEET_*` key that is still set warns at start-up** (muster #677). #600 stopped reading `FLEET_INBOX_INDEX` and stopped warning about it, so a unit that still set it went silent. A retired key now warns for at least one release, driven from the binary's own key table (`cmd/muster/envkeys.go`) so every future retirement gets the same warning for free: `muster: FLEET_X is set but ignored since vY (#N) — remove it from the unit`. The line names the key, the release that dropped it and the issue that retired it, and never its value. See `docs/deploy.md`.

## v0.29.0

- **The `opencode` runtime's file watcher is off by default** (muster #682): the driver starts every runtime with `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER=1`, because on runtime 1.19.6 the watcher hung about half of first turns. A `sessionEnv` entry or a create's `env` that sets the variable to `0` turns it back on. See `docs/install.md`.

## v0.28.1

- **Removed: the `inbox` input route** (muster #600; deprecated by #599 in the release before this one). `route: "inbox"` is now an ordinary unrecognised value — `400 invalid`, `route "inbox" is not recognised`, with the accepted values named — instead of the deprecation message. Also removed: the `deliversToInbox` capability field, the `FLEET_INBOX_INDEX` variable (no longer read, and no longer warned about), the `inbox.*` and `inbox_index.*` health counters, and the `muster doctor` rows `inbox.index`, `inbox.mode-class` and `principals.human-relay` (a `--skip` naming one is now a usage error). `inbox` is no longer a reserved delivery-module name. A receipt from an older peer that names `delivery.route: "inbox"` reads as a receipt that names no path. See `docs/deploy.md`.

## v0.28.0

- **A slow `opencode` runtime is asked less, not more** (muster #562): reads of a session's message list that are identical share one request while it is in flight (a caller that gives up no longer adds a second read for the runtime to serialise); the record window keeps at most one read per session in flight and backs off to at most five seconds while the runtime is slow; the usage memory no longer holds its lock across a request and does not repeat a failed whole-history read for a minute (it reads the tail); a `since` cursor minted on an empty record starts from the tail window; and at most sixteen requests are in flight to one runtime (the event stream is outside the cap).
- **The `inbox` input route is deprecated and refused** (muster #599): `route: "inbox"` now returns `400 invalid`; use omitted/`auto` (the live lane delivers, and a send the session cannot take now is `deferred` with a `holdId`). `deliversToInbox` is always `false`, and `FLEET_INBOX_INDEX` is deprecated and ignored with a startup warning. The inbox route and capability field are removed in the release after this one.
