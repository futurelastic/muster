package compat

// RuntimeOpencode names the checks that exercise the HTTP driver. The empty
// Runtime means the claude (terminal) runtime, which is the one `muster compat`
// shipped with.
const RuntimeOpencode = "opencode"

// RuntimeCodex names the checks that exercise the codex app-server driver.
const RuntimeCodex = "codex"

// Spec describes one check: what it asserts and which driver code depends on
// it. It is the single source for three things that must not drift apart —
// the "relied on by" suffix in every report detail, the additive reliedOn
// array in the report, and the catalogue table in docs/compat.md. Tests hold
// the three together.
type Spec struct {
	// ID is stable once shipped. Renaming or removing one is a schema bump.
	ID   string
	Gate Gate
	// Runtime names the driver runtime this check exercises: empty for the
	// claude (terminal) runtime, RuntimeOpencode for the HTTP driver,
	// RuntimeCodex for the codex one. It decides which suite must implement the check and which candidate the
	// report describes.
	Runtime string
	// Asserts says, in one sentence, what the check asserts about the
	// candidate.
	Asserts string
	// ReliedOn lists the driver code that depends on the behaviour, as
	// "<repo-relative file>#<top-level identifier>". A test resolves each
	// entry against the source, so a rename fails the build.
	ReliedOn []string
}

// catalogue is in report order. Add rows together with the check that
// evaluates them and the matching row in docs/compat.md.
var catalogue = []Spec{
	{
		ID:       "F-LIMIT",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the usage-limit notice wording the screen classifier recognises. Static text only: the screen cannot be produced on demand.",
		ReliedOn: []string{"internal/drivers/tmux/classify.go#usageLimit"},
	},
	{
		ID:       "F-APIERR",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the API-error wording the classifier reads to tell a failed turn from a finished one. Static text only: the screen cannot be produced on demand.",
		ReliedOn: []string{"internal/drivers/tmux/classify.go#lastTurnFailed"},
	},
	{
		ID:       "H-RC",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the four remote-control footer labels the control-channel reader maps. Static text only: a check never attaches a bridge, and the wording being present does not prove where the runtime draws it.",
		ReliedOn: []string{"internal/drivers/tmux/controlchannel.go#controlStates"},
	},
	{
		ID:       "H-RCREC",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the wording of the entries the control-channel reader takes from the runtime's own record: the one written when the channel comes up, the one written when it is disconnected, and the record's subtype for the first. Static text only: a check never attaches a bridge, and the wording being present does not prove where the runtime draws a label.",
		ReliedOn: []string{"internal/drivers/tmux/controlchannelrecord.go#classifyControlRecordLine"},
	},
	{
		ID:       "F-FEEDBACK",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the wording of the feedback-draft card's states the driver recognises: the send confirmation, the send error, the question about turning drafts off, the queued count and the /feedback panel's title. Static text only: no probe can make an agent draft feedback.",
		ReliedOn: []string{"internal/drivers/tmux/feedbackcard.go#parseFeedbackStatus"},
	},
	{
		ID:       "F-USAGE",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the names of the per-request usage fields the driver reads from the runtime's record — the input, output, cache-read and cache-write token counts — and the marking that sets a delegated agent's own requests apart from the session's. Static text only: the record is written by a live turn and a check never has one, and the names being present does not prove where the runtime writes them.",
		ReliedOn: []string{"internal/drivers/tmux/usagerecord.go#usageEntry"},
	},
	{
		ID:       "F-OPENTASKS",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the wording the driver reads background tasks from in the runtime's record: the result fields of a command or agent sent to the background, the sentence of an MCP call moved there, the completion notice's tag, the mark of an agent's interim notice and the row a cleared conversation leaves. A reworded one makes a session read as waiting for nothing. Static text only: the record is written by live turns and a check never has one, and the words being present does not prove where the runtime writes them.",
		ReliedOn: []string{"internal/drivers/tmux/opentasks.go#openTaskRow"},
	},
	{
		ID:       "F-DIALOG",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the reason the runtime prints on the overflow row of a write-permission dialog a hook flagged, which the classifier needs to read past that row to the dialog's footer. Static text only: no probe can make a hook flag a write, and the footer's own words are composed at run time and cannot be searched.",
		ReliedOn: []string{"internal/drivers/tmux/classify.go#isDialogOverflowNotice"},
	},
	{
		ID:       "F-SIGNIN",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the wording of the two options of the screen a new session stops on when its credential is refused (\"Retry now\" and \"Sign in again\"), which the classifier names as a sign-in-required prompt. Static text only: no check can make a credential be refused, and the words being present does not prove they sit on one screen.",
		ReliedOn: []string{"internal/drivers/tmux/classify.go#classifyPromptKind"},
	},
	{
		ID:       "F-ACCOUNT",
		Gate:     GateWarn,
		Asserts:  "The candidate still contains the wording of the account-changed dialog's options (\"Change login\" and \"Continue, and don't ask again for\"), which the classifier names as an account-changed prompt rather than a tool permission. Static text only: no check can cause an account change, and the words being present does not prove they sit on one screen.",
		ReliedOn: []string{"internal/drivers/tmux/classify.go#classifyPromptKind"},
	},
	{
		ID:       "F-HOOKROLE",
		Gate:     GateMust,
		Asserts:  "What a Stop hook writes and exits 2 with reaches the model in the `user` role and no other: how a message that waits for a session's next turn is handed over (#749). The candidate is run once in print mode against a stand-in model endpoint on loopback, with a home directory of its own, so no account is used.",
		ReliedOn: []string{"internal/nextturn/hook.go#isStopFeedback", "internal/drivers/tmux/nextturn.go#nextTurnCommand"},
	},
	{
		ID:       "F-STOPTASKS",
		Gate:     GateMust,
		Asserts:  "A Stop hook is told, in `background_tasks`, of a background command and of a sub-agent that still run when a turn ends, and of none once both have ended: how a session that waits for an answer is told that the other one is finished, and not before (#718). A runtime that leaves a running helper out would have it told too early. The candidate is run once in print mode against a stand-in model endpoint on loopback, with a home directory of its own, so no account is used.",
		ReliedOn: []string{"internal/nextturn/hook.go#HookInput", "internal/drivers/tmux/stops.go#stopReading"},
	},
	{
		ID:       "F-PERM",
		Gate:     GateMust,
		Asserts:  "After Tab on the highlighted \"Yes\" of a tool-permission dialog, that row — and no other — draws the one-cell reverse-video cursor by which respond tells a text row from a chosen one (#846). The candidate is run against a stand-in model endpoint on loopback that answers a marked prompt with one Bash tool call, so the runtime asks permission for it; the session gets a home directory of its own, so no account is used and nothing is spent.",
		ReliedOn: []string{"internal/drivers/tmux/respond_freetext.go#textCursorOnHighlight", "internal/drivers/tmux/respond_freetext.go#drawsCursor"},
	},
	{
		ID:       "F-PROMPTHOOK",
		Gate:     GateWarn,
		Asserts:  "A `PermissionRequest` hook is handed a question, a new file and a sub-agent's command under the field names this driver reads, each matching the dialog the candidate draws for it, and `PostToolUse` and `UserPromptSubmit` run as read: how a prompt's words are taken from the runtime while the screen wraps or cuts them off (#663). A renamed or dropped field leaves the prompt read from the screen alone, which is why this warns and does not gate. The candidate is run against a stand-in model endpoint on loopback, with a home directory of its own, so no account is used and nothing is spent.",
		ReliedOn: []string{"internal/promptevent/spool.go#HookInput", "internal/promptevent/match.go#Apply", "internal/drivers/tmux/promptfacts.go#promptHooks"},
	},
	{
		ID:       "F-MODE",
		Gate:     GateWarn,
		Asserts:  "The driver reads the permission mode a live session shows: a session created with the permission mode `default` reads as default and one started in bypass-permissions mode reads as bypass, and the candidate still contains the wording of the accept-edits, plan and auto indicator rows. What a session created without a mode comes up in is reported as an observation and never judged: it is the runtime's own default. The other three modes cannot be entered without pressing keys in a session other checks share, so their wording is checked statically.",
		ReliedOn: []string{"internal/drivers/tmux/permissionmode.go#permissionModeOf"},
	},
	{
		ID:       "C1",
		Gate:     GateMust,
		Asserts:  "A working directory the driver seeds as trusted starts without the folder-trust dialog, and without the external-imports dialog although its instruction file imports a file from outside it, so a session created there reaches its composer on its own.",
		ReliedOn: []string{"internal/trustseed/trustseed.go#Seeder", "internal/trustseed/trustseed.go#seededKeys"},
	},
	{
		ID:       "F-STATELOCK",
		Gate:     GateMust,
		Asserts:  "A save of the runtime's state file waits while the lock the service writes under (`<state file>.lock`, beside the path the runtime is given) is held, then lands in that same file and keeps what was written under the lock: how the folder-trust answer of a create survives the saves of the sessions already running (#981, #1002). The candidate saves with `mcp add` in home directories of its own, once into a default state file that is a link and once into an account folder's, so no account is used and nothing is spent.",
		ReliedOn: []string{"internal/trustseed/lock.go#LockRuntimeState", "internal/accountfolder/accountfolder.go#Folders"},
	},
	{
		ID:       "F-TRUST",
		Gate:     GateMust,
		Asserts:  "A directory outside the trust root shows the folder-trust dialog, which the driver classifies as such, reads as an unnumbered menu, and can find exactly one affirmative option in. Observed only: the dialog is never answered.",
		ReliedOn: []string{"internal/drivers/tmux/classify.go#classifyPromptKind", "internal/drivers/tmux/tmux.go#affirmativeOption"},
	},
	{
		ID:       "F-IMPORTS",
		Gate:     GateMust,
		Asserts:  "A directory that is trusted but was never approved to import from outside itself, and whose instruction file does, shows the external-imports dialog, which the driver classifies as such, reads as an unnumbered menu with the decline highlighted, and can find exactly one affirmative option in. Observed only: the dialog is never answered.",
		ReliedOn: []string{"internal/drivers/tmux/classify.go#classifyPromptKind", "internal/drivers/tmux/tmux.go#consentableKinds", "internal/drivers/tmux/tmux.go#affirmativeOption"},
	},
	{
		ID:       "B5",
		Gate:     GateMust,
		Asserts:  "A session started in bypass-permissions mode reaches its composer with no acceptance screen in the way; the driver's own launch settings carry the setting that suppresses it (#601).",
		ReliedOn: []string{"internal/drivers/tmux/tmux.go#claudeCodeCommand", "internal/drivers/tmux/launchsettings.go#withBypassConsentSuppressed"},
	},
	{
		ID:       "F-BYPASS",
		Gate:     GateWarn,
		Asserts:  "The bypass-acceptance screen, when it can be produced, is classified as such; otherwise the wording of its two options is still present in the candidate. Observed only: it is never answered.",
		ReliedOn: []string{"internal/drivers/tmux/tmux.go#acceptanceScreen"},
	},
	{
		ID:       "B-CONFIG",
		Gate:     GateMust,
		Asserts:  "A session started with only the configuration its create names (--setting-sources project and --strict-mcp-config) runs the working directory's project-settings hook and starts the tool server named with --mcp-config, and runs neither a local-settings hook nor a tool server from the project's own .mcp.json; the same session without those two switches runs all four. The user settings layer is excluded by the same switch but cannot be planted here, because the run shares the real account's settings, so the local layer stands for it.",
		ReliedOn: []string{"internal/drivers/tmux/tmux.go#claudeCodeCommand"},
	},
	{
		ID:       "D1",
		Gate:     GateMust,
		Asserts:  "The runtime's per-process session record appears within fifteen seconds of launch carrying the fields this service reads, with the expected types and values.",
		ReliedOn: []string{"internal/drivers/tmux/terminalpath2_transcript.go#processSessionRecord"},
	},
	{
		ID:       "D3",
		Gate:     GateMust,
		Asserts:  "The record's process start time (UTC text, or on Linux clock ticks since boot) corroborates the running process, so the record can be trusted to belong to that process and not to a recycled pid.",
		ReliedOn: []string{"internal/drivers/tmux/terminalpath2_transcript.go#parseProcessSessionRecordStartTime"},
	},
	{
		ID:       "D4",
		Gate:     GateMust,
		Asserts:  "With remote control off, the record carries no bridge id and the screen shows no control-channel label. The negative half only: the positive half needs a bridge, which a check never creates.",
		ReliedOn: []string{"internal/drivers/tmux/controlchannel.go#controlChannelOf"},
	},
	{
		ID:       "F-COMPOSER",
		Gate:     GateMust,
		Asserts:  "The composer is the prompt glyph between two rules, an empty composer reads as empty even when a dim placeholder is painted in it, and a typed draft reads back exactly.",
		ReliedOn: []string{"internal/drivers/tmux/classify.go#composerText"},
	},
	{
		ID:       "F-MLDRAFT",
		Gate:     GateMust,
		Asserts:  "A multi-line draft pasted into the composer reads back as the text that was pasted.",
		ReliedOn: []string{"internal/drivers/tmux/composertext.go#composerMatchesText"},
	},
	{
		ID:       "F-PASTEMARK",
		Gate:     GateMust,
		Asserts:  "A long multi-line paste collapses to a [Pasted text #N +M lines] marker and one long line to a bare [Pasted text #N] marker, and both are counted the way delivery confirmation counts them.",
		ReliedOn: []string{"internal/drivers/tmux/tmux.go#markerCounts", "internal/drivers/tmux/tmux.go#composerHoldsCollapsedPaste"},
	},
	{
		ID:       "F-WRAP",
		Gate:     GateMust,
		Asserts:  "A draft longer than a row wraps onto rows of one width, and the wrapped rows read back as the text that was pasted.",
		ReliedOn: []string{"internal/drivers/tmux/composertext.go#composerRegion"},
	},
	{
		ID:       "G6",
		Gate:     GateMust,
		Asserts:  "The prompt-mode characters behave as the input guard and the classifier assume: a leading ! in an empty composer enters shell mode, which the driver reads as a composer holding input that opens with \"!\" (unsent input), while the same text after a space, and a slash after a space, stay plain prompt text.",
		ReliedOn: []string{"internal/drivers/tmux/inputguard.go#refuseAsRuntimeSyntax", "internal/drivers/tmux/classify.go#isShellModeRow"},
	},
	{
		ID:       "G1",
		Gate:     GateMust,
		Asserts:  "A send lands in an idle session and is confirmed as its own user turn by the runtime's transcript, exactly once, for short, long, multi-line and control-byte text, and the session comes back to an empty composer.",
		ReliedOn: []string{"internal/drivers/tmux/terminalpath2_transcript.go#transcriptTailScan"},
	},
	{
		ID:       "G2",
		Gate:     GateMust,
		Asserts:  "Bracketed paste is on at the composer, and a long single line, a long multi-line paste and text with control bytes each arrive whole and exactly once, with the control bytes removed as the sanitiser assumes. The flag is read through the multiplexer, so on tmux 3.7 or newer it must read `1`. On an older tmux it reads empty and cannot be asked (#333); the check then asks for the evidence only a bracketed paste leaves — a 40-line paste and a 900-byte single line each collapse into the runtime's one paste marker — on top of the same exactly-once sends (#334). That is how a send on an older tmux is proven: run `muster compat` with `FLEET_TMUX_BIN` pointing at it. An unbracketed arrival was measured to look different (a long paste lands as raw rows with no marker, and nothing submits it by itself), which is what lets this check tell the two apart; a short paste lands the same either way, and a send's own pre-Enter read-back is not claimed to catch the long one.",
		ReliedOn: []string{"internal/drivers/tmux/terminalpath2.go#sanitizeForBracketedPaste"},
	},
	{
		ID:      "E-USER",
		Gate:    GateMust,
		Asserts: "The user turn the runtime records for a send carries the fields delivery confirmation reads: message content, a human origin, a typed or queued prompt source, and no meta, sidechain or summary marking; and the `uuid` and `timestamp` that tie a delivery to its entry.",
		ReliedOn: []string{
			"internal/drivers/tmux/terminalpath2_transcript.go#extractTranscriptCandidate",
			"internal/drivers/tmux/deliverylink.go#linkCandidates",
		},
	},
	{
		ID:       "E-PASTE",
		Gate:     GateMust,
		Asserts:  "A long or collapsed paste is recorded as the real text, wrapped or not, and unwraps to exactly the text that was sent; a marker alone is not enough.",
		ReliedOn: []string{"internal/drivers/tmux/terminalpath2_transcript.go#normalizeTranscriptText"},
	},
	{
		ID:       "E-NAME",
		Gate:     GateMust,
		Asserts:  "The transcript is a file named for the session id whose custom-title is the session's name, within the lines the driver reads.",
		ReliedOn: []string{"internal/drivers/tmux/conversation.go#readRecordEntry"},
	},
	{
		ID:       "E-SLUG",
		Gate:     GateMust,
		Asserts:  "A working directory containing a dot, an underscore, a space and a non-ASCII letter is recorded in the directory the driver derives by replacing every non-alphanumeric character.",
		ReliedOn: []string{"internal/drivers/tmux/conversation.go#recordDirFor"},
	},
	{
		ID:       "B2",
		Gate:     GateMust,
		Asserts:  "The -n value names the per-process record and the transcript's title, and the driver joins the session to its conversation by that name, with remote control off.",
		ReliedOn: []string{"internal/drivers/tmux/conversation.go#conversationStore"},
	},
	{
		ID:       "B7a",
		Gate:     GateMust,
		Asserts:  "A system-prompt file passed with --append-system-prompt-file is honoured: an instruction in it shows in the reply.",
		ReliedOn: []string{"internal/drivers/tmux/tmux.go#claudeCodeCommand"},
	},
	{
		ID:       "D2",
		Gate:     GateWarn,
		Asserts:  "The record's status moves off idle while a turn runs and back, with statusUpdatedAt advancing at each change. Nothing in this driver reads it yet, so this is warn-only: it is the record's own liveness signal.",
		ReliedOn: []string{"internal/drivers/tmux/terminalpath2_transcript.go#processSessionRecord"},
	},
	{
		ID:       "H-RENAME",
		Gate:     GateWarn,
		Asserts:  "Whether, and after how long, a programmatic rename — the driver's own Rename followed by its own SyncTitle, delivered via the composer exactly as the service delivers it — is followed by a custom-title transcript entry naming the session's new id. SyncTitle already degrades honestly to pending when this has not happened within its own four-second window; this is warn-only because that degradation, not this finding, is what the driver relies on. It reads for far longer than that window so a runtime that is merely slow to write the entry is not reported the same as one that never does.",
		ReliedOn: []string{"internal/drivers/tmux/titlesync.go#transcriptTitleScan"},
	},
	{
		ID:       "M-SEND-RO",
		Gate:     GateMust,
		Asserts:  "A send into a session delivers while a read-only client is attached to the multiplexer, as the service's own control clients are and as a person's read-only watch is. On tmux 3.7c a send that names no client of its own is refused with \"client is read-only\" whenever one is attached, which is every send to every session (#543). This judges the multiplexer, not the candidate, so run it against each multiplexer the service is deployed on, with `FLEET_TMUX_BIN` pointing at it.",
		ReliedOn: []string{"internal/drivers/tmux/cmdchannel.go#withoutTargetClient"},
	},
	// The opencode runtime is reached over HTTP, not a terminal, so its checks
	// pin the shapes the driver's wire types decode. Runtime selects the suite
	// that must implement each of them (internal/drivers/opencode/compat.go).
	{
		ID:       "O-SESSION",
		Runtime:  RuntimeOpencode,
		Gate:     GateMust,
		Asserts:  "The candidate's session record still carries the fields this driver reads — id, directory (`location.directory` on 2.x), title, agent, parentID and the created and updated times — on the create response and on a read-back, so a session can be created and joined to its directory.",
		ReliedOn: []string{"internal/drivers/opencode/client.go#wireSession", "internal/drivers/opencode/client.go#wireTime", "internal/drivers/opencode/wire2_session.go#wire2SessionToWire1"},
	},
	{
		ID:       "O-STATUS",
		Runtime:  RuntimeOpencode,
		Gate:     GateMust,
		Asserts:  "The candidate still says which sessions are running in the shape this driver reads — on 1.x an object keyed by session id with a type string and the retry fields beside it, on 2.x the map of running sessions, observed with a session parked on an ask in it — so a supervisor can tell a running turn from an idle one.",
		ReliedOn: []string{"internal/drivers/opencode/client.go#wireStatus", "internal/drivers/opencode/client.go#statusMap", "internal/drivers/opencode/wire2_session.go#wire2ActiveToStatus"},
	},
	{
		ID:       "O-MESSAGE",
		Runtime:  RuntimeOpencode,
		Gate:     GateMust,
		Asserts:  "The candidate's message list still answers in the shape this driver reads — on 1.x the {info, parts} envelope, on 2.x a list of entries told apart by type, which the driver turns into that envelope, checked on one real turn's user message and completed shell call — so delivery confirmation and usage can be read from the runtime's own record.",
		ReliedOn: []string{"internal/drivers/opencode/client.go#wireMessage", "internal/drivers/opencode/client.go#wireMessageInfo", "internal/drivers/opencode/client.go#wirePart", "internal/drivers/opencode/wire2_message.go#wire2MessageToWire1"},
	},
	{
		ID:       "O-PERMISSION",
		Runtime:  RuntimeOpencode,
		Gate:     GateMust,
		Asserts:  "The candidate's permission list still answers with the ask shape this driver reads — id, sessionID, and permission and patterns (`action` and `resources` on 2.x, observed on a real ask that is then answered) — so a session parked on a tool ask can be told apart from one that is merely busy.",
		ReliedOn: []string{"internal/drivers/opencode/permission.go#wirePermissionAsk", "internal/drivers/opencode/wire2_ask.go#wire2PermissionListRoute", "internal/drivers/opencode/wire2_ask.go#wire2PermissionReplyRequest"},
	},
	{
		ID:       "O-AGENT",
		Runtime:  RuntimeOpencode,
		Gate:     GateMust,
		Asserts:  "The candidate's agent list still answers with the entry shape this driver reads — a name, a model pin of provider and model id when the agent carries one, and on 2.x the configuration's own rules on every agent — so an agent pin can be judged before a session is created.",
		ReliedOn: []string{"internal/drivers/opencode/agents.go#wireAgent", "internal/drivers/opencode/wire2_create.go#wire2AgentListRoute", "internal/drivers/opencode/wire2_create.go#wire2CarriesMarker"},
	},
	{
		ID:       "O-CONFIG",
		Runtime:  RuntimeOpencode,
		Gate:     GateMust,
		Asserts:  "The candidate's provider catalog and merged configuration still answer with the shapes this driver reads — on 1.x a providers list with a per-provider default and a configuration object that may name a model, on 2.x the configuration's documents, the provider list and the model list — so a create can be checked against what the runtime would accept.",
		ReliedOn: []string{"internal/drivers/opencode/catalog.go#wireProviders", "internal/drivers/opencode/catalog.go#wireConfig", "internal/drivers/opencode/wire2_config.go#wire2ConfigRoute", "internal/drivers/opencode/wire2_config.go#wire2ProviderSet", "internal/drivers/opencode/wire2_config.go#wire2ModelList"},
	},
	{
		ID:       "O-EVENT",
		Runtime:  RuntimeOpencode,
		Gate:     GateWarn,
		Asserts:  "The candidate's event stream still frames each event as this driver reads it — a type and a properties object on 1.x; a type and a data object on 2.x, where the events of one turn must arrive. Warn-only: on 1.x an event arrives only when something happens, and none may arrive within a check's window.",
		ReliedOn: []string{"internal/drivers/opencode/subscribe.go#busEvent", "internal/drivers/opencode/wire2_event.go#wire2BusEvents"},
	},
	{
		ID:       "O-SESSIONCONFIG",
		Runtime:  RuntimeOpencode,
		Gate:     GateMust,
		Asserts:  "The configuration this driver writes for a session still carries what it must: opencode.json under the session's own config directory has the schema, the permission block with the outside-directory rules, the agent definitions, the instructions and the tool servers; a bypass session's serve command carries no --mdns and, on 1.x, --pure, while on 2.x it takes neither --pure nor --print-logs and the environment disables the project's configuration; and a session that names a plugin lists it, on 2.x as a directory under plugins that a plugin.use policy allows and that the inline configuration names again.",
		ReliedOn: []string{"internal/drivers/opencode/permission.go#writeSessionConfig", "internal/drivers/opencode/permission.go#bypassArgs", "internal/drivers/opencode/permission.go#bypassSessionEnv", "internal/drivers/opencode/operatorplugins.go#writePlugins"},
	},
	// The codex app-server runtime (muster #907): the driver itself is run on the
	// candidate, against a scripted model (internal/drivers/codex/compat.go).
	{
		ID:       "CX-PROOF",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "The hook the service gives a thread runs in it: at the start the guard answers the probe with this start's nonce and this thread's id, and no model is asked. Without it a session would run with no guard and say nothing.",
		ReliedOn: []string{"internal/drivers/codex/gate.go#isProof", "internal/drivers/codex/guard.go#threadConfig"},
	},
	{
		ID:       "CX-DENY",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A call the guard denies does not run: a command, a patch, a call of a tool server, and a command of a sub-agent. Starting a sub-agent and waiting for one reach the guard too.",
		ReliedOn: []string{"internal/drivers/codex/guard.go#threadConfig"},
	},
	{
		ID:       "CX-CRASH",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A call on which the guard crashes does not run.",
		ReliedOn: []string{"internal/drivers/codex/guard.go#threadConfig"},
	},
	{
		ID:       "CX-TYPED",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "Text typed into a terminal does not run, in the thread and in a sub-agent, because no terminal can be opened. The guard is not asked about such text.",
		ReliedOn: []string{"internal/drivers/codex/guard.go#threadConfig"},
	},
	{
		ID:       "CX-HOOKENV",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "Nothing of the session reaches the shell the guard is started with: not the start-up files a tool leaves in its home, and not the environment the thread's settings give the tools.",
		ReliedOn: []string{"internal/drivers/codex/env.go#sessionEnviron", "internal/drivers/codex/guard.go#guardCommand"},
	},
	{
		ID:       "CX-HOSTED",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "No tool that runs on the provider's side is offered to the model, and the server asks for no provider tool server, no plugins and no other host.",
		ReliedOn: []string{"internal/drivers/codex/seat.go#seatSettings"},
	},
	{
		ID:       "CX-RESUME",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "After its server was killed a session comes back with its conversation, its guard and its tool server, from the conversation's file alone, and that file is where and named as the driver expects. The same holds for a session that had only the probe. The developer instructions a session was given are there after a resume and after a compaction.",
		ReliedOn: []string{"internal/drivers/codex/rollout.go#rolloutPath", "internal/drivers/codex/gate.go#threadParams"},
	},
	{
		ID:       "CX-RESUMEFILE",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A resume takes nothing the driver names from the conversation's file, which the session's tools can write: not who approves, not the sandbox, not the provider. A resume that names nothing shows that the change in the file was read.",
		ReliedOn: []string{"internal/drivers/codex/gate.go#threadParams", "internal/drivers/codex/gate.go#madeThread"},
	},
	{
		ID:       "CX-UNKNOWN",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A resume of a conversation the server has no file of is refused with the words the driver reads as final.",
		ReliedOn: []string{"internal/drivers/codex/gate.go#threadUnknown"},
	},
	{
		ID:       "CX-DELIVERY",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A message comes back with the id it was written with, before its turn's end: one that starts a turn, one that joins it, and every one the server takes around a turn's end. A message that joined a turn which was then stopped reaches the model exactly once.",
		ReliedOn: []string{"internal/drivers/codex/send.go#newMessageID", "internal/drivers/codex/view.go#view"},
	},
	{
		ID:       "CX-WORDS",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "The refusals of a message and of an interrupt come in the words the driver reads: no turn, another turn, a thread nobody has, and a turn that takes no message, as during a compaction. A message sent during a compaction is refused as one that clears by itself, so the service holds it.",
		ReliedOn: []string{"internal/drivers/codex/send.go#whyNotTaken", "internal/drivers/codex/interrupt.go#turnIsOver", "internal/drivers/codex/interrupt.go#threadIsGone"},
	},
	{
		ID:       "CX-COMMANDS",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A command of a running turn is listed under its item and can be ended by an interrupt, and a command an earlier turn left running goes on. An interrupt also stops a sub-agent that works, which the server names as working, and ends its command.",
		ReliedOn: []string{"internal/drivers/codex/interrupt.go#commandsToEnd", "internal/drivers/codex/interrupt.go#interrupted", "internal/drivers/codex/session.go#workingSubs"},
	},
	{
		ID:       "CX-ASK",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "The three approval requests come as the driver reads them, a tool call without arguments, a tool the server marks `readOnlyHint` and a sub-agent's request among them, and the item of a change of a file before its request. Allowing is for one call; a refusal and a cancel do what the driver says they do; an interrupt takes the request back, a sub-agent's too, and the next message is read. A form marked as a call of another tool of its own server is declined without being shown and no person is asked about it.",
		ReliedOn: []string{"internal/drivers/codex/approval.go#newAsk", "internal/drivers/codex/approval.go#askChange"},
	},
	{
		ID:       "CX-MESSAGING",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "The session's tool server is called with the session's credential in its header, the notice of it names the thread and the server, nobody is asked about its tools where everything else is asked about, and the credential is written in no file of the session.",
		ReliedOn: []string{"internal/drivers/codex/messaging.go#messagingRecord"},
	},
	{
		ID:       "CX-SERVERS",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A local stdin/stdout operator tool server and a remote one run in the mode that asks nobody, each with its own credential; the guard sees each call; a call the guard denies reaches neither server; both are called again after the server is killed and restarted; and neither credential is in a file of the seat or the session.",
		ReliedOn: []string{"internal/drivers/codex/toolservers.go#toolServersStart", "internal/drivers/codex/toolservers.go#renderToolServer", "internal/drivers/codex/gate.go#waitToolServers"},
	},
	{
		ID:       "CX-MODEL",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "The list of models can be read, and the model and effort a turn names, also after a resume, reach the model and the thread's settings.",
		ReliedOn: []string{"internal/drivers/codex/models.go#model", "internal/drivers/codex/switch.go#switches"},
	},
	{
		ID:       "CX-GAP",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A thread with a running turn reads active, and the newest turn listed is that one. The driver asks this when records of its journal are gone.",
		ReliedOn: []string{"internal/drivers/codex/session.go#runningTurn"},
	},
	{
		ID:       "CX-USAGE",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A session's figures are what the model reported for each request of its thread and its sub-agents, once; a turn's count comes before its end; a request a usage limit refuses costs nothing and leaves the session blocked until the limit's reset; a close keeps the figure; and the provider's id of the account is written in no file of the session's folder.",
		ReliedOn: []string{"internal/drivers/codex/usage.go#ledger", "internal/drivers/codex/usage.go#limitRefusal", "internal/drivers/codex/env.go#providerMasks"},
	},
	{
		ID:       "CX-SIGNIN",
		Runtime:  RuntimeCodex,
		Gate:     GateMust,
		Asserts:  "A renewal of the sign-in that is refused ends the turn as unauthorized, the server then names no account, and the session goes on, with its conversation, in another signed-in home of the account.",
		ReliedOn: []string{"internal/drivers/codex/session.go#whyLeft", "internal/drivers/codex/resume.go#noSeatLost"},
	},
	{
		ID:       "CX-ITEMS",
		Runtime:  RuntimeCodex,
		Gate:     GateWarn,
		Asserts:  "The messages the record of a session reads come as they are read: a hook's run id ends with the call's, also for a refused call; a command an interrupt ends completes; and a sub-agent comes as its own kind of item.",
		ReliedOn: []string{"internal/drivers/codex/record.go#entryOf", "internal/drivers/codex/record.go#blockedCall"},
	},
	{
		ID:       "CX-TOOLS",
		Runtime:  RuntimeCodex,
		Gate:     GateWarn,
		Asserts:  "The other tools of the program that run on this machine reach the guard, and a turn goes on after a question to the user.",
		ReliedOn: []string{"internal/drivers/codex/guard.go#threadConfig"},
	},
}

// Catalogue returns a copy of the catalogue, in report order.
func Catalogue() []Spec {
	out := make([]Spec, len(catalogue))
	for i, s := range catalogue {
		s.ReliedOn = append([]string(nil), s.ReliedOn...)
		out[i] = s
	}
	return out
}

// CatalogueFor returns the catalogue entries for one runtime, in report order.
// The empty runtime is the claude (terminal) runtime, so a suite can assert it
// implements exactly the entries that name it and no others.
func CatalogueFor(runtime string) []Spec {
	var out []Spec
	for _, s := range catalogue {
		if s.Runtime != runtime {
			continue
		}
		s.ReliedOn = append([]string(nil), s.ReliedOn...)
		out = append(out, s)
	}
	return out
}

// Lookup returns the catalogue entry for id.
func Lookup(id string) (Spec, bool) {
	for _, s := range catalogue {
		if s.ID == id {
			s.ReliedOn = append([]string(nil), s.ReliedOn...)
			return s, true
		}
	}
	return Spec{}, false
}
