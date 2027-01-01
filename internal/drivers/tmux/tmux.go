// Package tmux implements driver.Driver over a terminal multiplexer
// running an interactive agent CLI. It is the first driver in this
// repository that actually does anything, and its purpose is stated in
// NOTES' sequencing: prove the interface can express everything the
// incumbent supervisor already does. Where it cannot, that is a finding
// about the interface, not a gap to paper over — see FINDINGS below.
//
// # Enumeration is one subprocess, not N
//
// driver.Driver.List's doc comment warns that a driver implementing List by
// looping per session "has reproduced the cost this interface exists to
// avoid". That cost is real and was measured here, on a host running 22
// concurrent sessions:
//
//	per-session capture loop (23 spawns) ... 119ms
//	single batched invocation (1 spawn) ...   18ms
//
// The multiplexer accepts a sequence of commands separated by a literal
// ";" argument in one invocation, so a full fleet view — metadata for every
// session plus a screen capture of each — costs exactly one process spawn
// regardless of session count. Cost then scales with output bytes rather
// than with process creation, which is the difference between ~5ms per
// session and ~0.15ms per session.
//
// # Pane text is untrusted input
//
// The batched captures arrive concatenated with no delimiter, so this
// driver interleaves a marker between them. The marker is a per-call nonce
// rather than a constant, because the text being delimited is written by an
// agent that can print anything at all — including a convincing forgery of
// whatever fixed delimiter a naive implementation would choose. The same
// nonce separates fields within a metadata row, since session names and
// working directories are user-controlled and may contain any printable
// character (the sessions this was developed against contain emoji).
//
// # FINDINGS: where the specification did not survive contact
//
//  1. §5.4 ("require consensus before destruction") is not implementable at
//     the signature §3 gives close(). The rule requires corroborating "at
//     least one independent attribute (working directory, start time,
//     name)" before destroying a session — but SessionRef carries only
//     machine, id and a human label, so a driver has nothing to corroborate
//     the live session *against*. It can read the session's current start
//     time; it cannot know which start time the req meant. See
//     Driver.Close, which implements the strongest form available at this
//     signature and documents the window it cannot close.
//
//  2. §4.3's SupportsResume and §10's idempotency retention are different
//     properties, and the spec treats them as one concern. Sessions here
//     genuinely survive a service restart — the multiplexer owns them, not
//     this process — so SupportsResume is true. The idempotency key store
//     does not survive, because it lives in this process's memory. A req
//     that retries a create across a service restart therefore gets a
//     second session, which is precisely the §10 disaster, on a driver that
//     honestly declares SupportsResume: true. See idempotency below.
//
//  3. The multiplexer's "current command" field reports the process's
//     self-declared title, not its executable. The agent CLI rewrites its
//     title to its own version string, so the field returns "2_1_220" for a
//     process the OS calls "claude". It is never empty and never errors —
//     it is a confidently wrong answer of the wrong kind entirely, which is
//     §5.2's failure mode in a single field. This driver reads it as a
//     runtime version hint and never as an identity check.
package tmux

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/futurelastic/muster/internal/telemetry"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/delivery"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/state"
	"github.com/futurelastic/muster/internal/trustseed"
)

const (
	// DefaultRuntime is the runtime id this driver reports. It names both
	// halves deliberately: the multiplexer supplies the session substrate,
	// the CLI supplies the agent, and neither alone identifies what a
	// req is talking to.
	DefaultRuntime = fleet.RuntimeId("claude-code-tmux")

	// defaultDeadlineMs bounds any single call (§4.4). Local subprocess
	// work measured in single-digit milliseconds; the original 5000 was
	// three orders of magnitude of headroom on that basis, chosen so that a
	// genuinely wedged multiplexer surfaces as unreachable in bounded time
	// rather than never.
	//
	// Raised to 30000 for muster#129: Discard's clear loop is now
	// content-derived (see clearPressMargin, maxClearPresses below) rather
	// than clock-bound, and a composer sized like #129's own field case
	// (~80 rows) legitimately needs on the order of maxClearPresses presses
	// at promptClearInterval apart — arithmetic that no longer fits under
	// the original bound at all, regardless of what "wedged" means. §4.4
	// ties the declared deadline to the whole driver, not to one verb, so
	// this is the one number every operation's "wedged" detection now
	// shares; a subprocess that is actually hung is still caught, just with
	// more slack than before, which is the correct trade once one verb's
	// legitimate worst case is this much larger than the rest.
	defaultDeadlineMs = 30000

	// defaultCaptureLines is how much scrollback the classifier receives
	// per session. The classifier reads only the tail, but the tail must
	// be tall enough to contain the composer fence plus the status line
	// above it.
	defaultCaptureLines = 24

	// captureChunkMaxArgs and captureChunkMaxBytes bound how many
	// sessions' worth of display-message/capture-pane pairs go into ONE
	// invocation of the batched enumeration (muster#141).
	//
	// The multiplexer's own client-to-server command channel refuses a
	// chained invocation outright once it gets big enough — not a timeout,
	// not this process's own ARG_MAX, but the multiplexer answering
	// "command too long" and producing no output at all. Measured against
	// a real (private, isolated) server, tmux 3.7, by bisection:
	//
	//	argc wall:  995 args OK, 1007 args fails  (~83 sessions OK, ~84 fails)
	//	byte wall:  ~16.3-16.4KB of joined argv fails, independent of argc
	//
	// The argc wall is the one that fires in practice — session identifiers
	// and this driver's marker are short, so the byte wall is rarely
	// reached before the argc wall is. captureChunkMaxArgs sits ~10% under
	// the measured 995-safe / 1007-fails boundary — deliberately not a huge
	// margin, both because a fleet's realistic single-machine size can
	// itself run into the 80s (muster#141's own follow-up: the SAME
	// affected machine went clean carrying 81 sessions, just below this
	// cliff, without needing to drop anywhere near a healthy peer's 22 — a
	// third data point that lands almost exactly where this bisection put
	// the wall) and because a much smaller cap would mean chunking, and its
	// extra spawns, on fleet sizes that do not need it at all.
	// captureChunkMaxBytes keeps its wider margin under the independent
	// ~16.3-16.4KB byte wall, since that one is not the cap expected to
	// bind for ordinary short identifiers — it exists as a second, cheaper
	// insurance policy for the day a pane id or cwd is unusually long. The
	// exact thresholds are this multiplexer BUILD's, not a documented
	// contract, so a peer machine, a different OS, or a future upgrade
	// could move either wall without warning; neither cap claims to be
	// exact, only safely inside what was actually measured.
	//
	// Below either cap, a fleet still costs exactly one spawn — the cost
	// model docs/internals.md measured (22 sessions, 18ms) is unchanged.
	// Above it, a pass issues additional invocations rather than
	// letting the whole batch come back empty and misclassifying every
	// session in it as a driver malfunction, which is what muster#141
	// reported: 85 sessions (1020 args) past the wall, 22 sessions
	// (264 args) nowhere near it.
	captureChunkMaxArgs  = 900
	captureChunkMaxBytes = 14 * 1024

	// promptClearWindow bounds the wait for an answered prompt to disappear.
	promptClearWindow   = 3 * time.Second
	promptClearInterval = 200 * time.Millisecond

	// respondRereads and respondRereadInterval size Respond's second look at a
	// screen that shows no prompt although a state read reported one
	// (muster#467): three more captures, 150ms apart, so a refusal costs under
	// half a second and only ever on a session that had just been reported
	// blocked.
	respondRereads        = 3
	respondRereadInterval = 150 * time.Millisecond

	// stallPresses bounds how many CONSECUTIVE identical captures Discard's
	// clear loop tolerates once it has already seen the composer move at
	// least once (#87). Before any movement, "unchanged" is not yet
	// evidence of anything — a pane that has simply not redrawn — so the
	// loop still spends its whole content-derived press budget there (see
	// clearPressMargin, maxClearPresses below; muster#129 replaced
	// what used to be a flat clock here). AFTER movement, an unchanged
	// capture is a press that did nothing, and repeating it for the rest of
	// the budget is not buying more evidence, it is more destructive
	// keystrokes aimed at text nobody has re-read. Three is enough to
	// distinguish "stopped" from "one slow repaint" without costing the
	// caller most of the budget finding out.
	stallPresses = 3

	// clearPressMargin is how many presses beyond composerVisualLines'
	// count a clear pass is given before the composer having never moved at
	// all counts as evidence rather than as "the pane has not repainted
	// yet" (muster#129). composerVisualLines is a count of what is
	// ON SCREEN right now, not a guarantee that C-u maps onto it one for
	// one — this margin is the acknowledgment that the mapping is measured,
	// not proven exact (see composerVisualLines' own doc comment), without
	// being large enough to matter for how long a genuinely stuck composer
	// takes to be reported as such.
	clearPressMargin = 5

	// maxClearPresses is the hard ceiling on how many C-u presses one clear
	// pass will ever spend, regardless of how large composerVisualLines
	// reports the composer to be. #129 is explicit that a human paste is
	// not bounded by what the API's own input cap would allow, so an
	// expectation derived from content has no natural ceiling of its own —
	// this is the bound this driver still needs regardless (§4.4: "a
	// driver that can block without a bound is a specification violation").
	// Sized comfortably above #129's own field case (~80 rows) so that case
	// is not the thing this limits; a composer that genuinely exceeds it
	// still gets an honest "made progress, ran out of budget" report
	// (discardIncomplete's damaged branch) rather than either a silent
	// truncation or an unbounded loop — the same outcome a composer that
	// stalls for any other reason already produces, so a caller does not
	// need to know which of the two happened to react correctly: re-read
	// and, if there is more to clear, ask again.
	maxClearPresses = 120

	// composerLineEndKey positions the cursor at the end of the current row
	// before clearComposer sends C-u (muster#138). C-u (unix-line-
	// discard) kills from the cursor back to the start of the line — it is
	// only guaranteed to remove the WHOLE row when the cursor is already
	// sitting after all of that row's content, an assumption
	// composerCursorRowBlank's row-blankness proxy does not actually
	// establish (see clearComposer's own doc comment). Named as its own
	// constant, not inlined as a literal "End", so a field measurement that
	// finds this TUI does not bind End can swap it for "C-e" in one place.
	composerLineEndKey = "End"

	// sweepMargin/maxSweepBackspaces/sweepBatchSize size clearComposerSweep
	// (muster#136), the Force escape hatch reachable only once the
	// ordinary row-budgeted pass has already been proven futile. The unit
	// here is CHARACTERS, not rows — this mechanism presses Backspace one
	// character at a time rather than clearing a structural row per press —
	// so #129's content-derived sizing argument is applied at the finer
	// grain this mechanism actually operates in.
	sweepMargin        = 8
	maxSweepBackspaces = 2000
	sweepBatchSize     = 40

	// startingWindow is how long a session with no visible interface is
	// given the benefit of the doubt. The runtime takes tens of seconds to
	// paint; beyond this, silence means something other than booting.
	startingWindow = 90 * time.Second

	// unsentAgeWorthMentioning is when a composer holding text stops looking
	// like someone typing. Below it the age is noise; above it, it is the
	// whole story.
	unsentAgeWorthMentioning = 10 * time.Minute

	// defaultStallAfter is how long a `working` session's screen may hold
	// perfectly still before the session reads as stalled (muster #391). A live
	// turn animates its spinner and ticks an elapsed counter, so even a minute of
	// stillness is far outside a healthy turn; the default is generous on
	// purpose, because the cost of a false verdict is a refused send to a
	// session that was fine, and the cost of a late one is a wait measured in
	// minutes against a stall measured in hours. See stall.go.
	defaultStallAfter = 30 * time.Minute

	// submitConfirmWindow bounds the wait for delivered text to render before
	// it is submitted. Generous on purpose: a slow render and a stuck pane
	// look identical over a short budget, and failing early strands the text.
	submitConfirmWindow   = 4 * time.Second
	submitConfirmInterval = 150 * time.Millisecond

	// sendReceptiveWindow bounds Send's wait for the runtime to be able to
	// receive input. Deliberately SHORT: §4.4 caps a call at the driver's
	// declared deadline, so this covers the race, not a startup. Beyond it
	// Send refuses and says what to wait for.
	sendReceptiveWindow   = 2 * time.Second
	sendReceptiveInterval = 200 * time.Millisecond

	// promptPollInterval is how often readiness is checked. This is not the
	// polling §5.5 forbids: that rule is about callers learning of state
	// changes, and this is one driver waiting for a process it just started.
	promptPollInterval = 1500 * time.Millisecond
	// sessionGoneConfirmations is how many CONSECUTIVE polls must find a
	// session absent from the enumeration before settleNewSession treats it
	// as gone rather than as a listing race. A single miss is not enough
	// evidence on its own — "a pane can vanish between listing and capture"
	// is already a documented, transient shape elsewhere in this file — so
	// this asks for two in a row (muster #125's own bound: the session's
	// own lifetime, not a guessed duration) before giving up on delivery.
	sessionGoneConfirmations = 2

	// defaultIdempotencyRetention is how long a create key is honoured
	// (§10: "retention must outlive the caller's retry window").
	defaultIdempotencyRetention = 30 * time.Minute

	// strandedRetention is how long a stranded-delivery record (#11) is
	// honoured after the delivery that produced it. Same value as
	// defaultIdempotencyRetention, named separately because it answers a
	// different question — how long a stuck delivery is still worth
	// finishing on a caller's behalf, not how long a retry window is
	// honoured — and reusing the number is a deliberate consistency with
	// §10's already-argued "must outlive a service restart," not a
	// placeholder. Without an expiry, a durable record eventually matches
	// text a human typed that happens to be identical — precisely what
	// strandedMatches's exact-match rule exists to exclude.
	strandedRetention = 30 * time.Minute

	// futileClearRetention is how long a "this exact residue would not
	// move" record (#87) is trusted. Same reasoning as strandedRetention:
	// kept forever it stops being evidence about a composer the caller can
	// still see, since anything could have happened to the pane by then.
	futileClearRetention = 30 * time.Minute

	// deliveryMarkRetention is how long a delivery mark (#111) is trusted as
	// the denominator for `turns`. Deliberately much longer than
	// strandedRetention: a stranded-delivery record stops being useful once
	// the delivery it describes could no longer plausibly still be pending,
	// but `turns` is useful for the ENTIRE life of a dispatched worker — a
	// caller may reasonably check back hours later. Swept the same way, on
	// the same "kept forever it stops being evidence about anything in
	// particular" reasoning, just on a longer clock.
	deliveryMarkRetention = 24 * time.Hour
)

// ErrAmbiguousTarget is returned by a destructive operation whose target
// could not be corroborated (§5.4). It is deliberately not
// driver.ErrUnsupported: the driver supports the operation, and is refusing
// this particular invocation because it cannot establish that the session
// it would destroy is the session the req meant.
// ErrAmbiguousTarget wraps the package-level sentinel so callers can match on
// either, and so the service can map it to a wire kind without importing this
// driver.
var ErrAmbiguousTarget = fmt.Errorf("tmux: refusing a destructive operation: %w", fleet.ErrAmbiguousTarget)

// execFunc runs the multiplexer binary and returns its stdout. Injected so
// tests can drive the driver without a live multiplexer.
type execFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// CommandBuilder produces the argv the multiplexer should run for a new
// session. contextFile is a path to the caller's context, already written
// to disk — it is passed by path and must never be inlined into the
// returned argv (§5.3). An empty contextFile means the req supplied
// none.
//
// This indirection keeps the multiplexer mechanics separate from the
// specifics of any one agent CLI: swapping the CLI is a new builder, not a
// new driver.
type CommandBuilder func(spec fleet.SessionSpec, contextFile string) []string

// Driver runs sessions as multiplexer sessions on the local machine.
//
// The zero value is not usable; use New.
type Driver struct {
	// muster #873: whether new sessions are given a fixed id, and the ids known
	// (sessionid.go).
	fixedOn bool
	ids     idStore
	// born is when this process's driver was made. A saved status from after it
	// is this process's own, so nothing about it says a restart happened
	// (savedBeforeStart, muster #771).
	born time.Time
	// links keeps which transcript line each delivery became (muster #738).
	links driver.DeliveryLinks
	// promptOutcomes is told what became of each create's prompt (muster #751),
	// nil when nothing is listening.
	promptOutcomes driver.PromptOutcomes
	// flights are the writes whose sends have not finished (muster #738).
	flights linkFlights

	machine fleet.MachineId
	runtime fleet.RuntimeId
	bin     string
	// server is the multiplexer server the sessions run on (`-L server`);
	// empty is the default server. rawRun is the runner with no server
	// argument, for the calls meant for the default server while sessions from
	// before the move are still on it; def is what is known of that server
	// (server.go, muster #545).
	server string
	rawRun execFunc
	def    defaultServerState
	// defaultReads owns every read of the default server, so a stopped one
	// cannot fill its accept queue and cannot be mistaken for empty (muster
	// #868, defaultreads.go). Zero value is ready to use. socketTableRun, when
	// non-nil, replaces the command that reads the kernel's unix-socket table
	// (defaultgone.go); tests only.
	defaultReads   readGate
	socketTableRun socketTableRunFunc
	// socketControl, when non-nil, replaces the control listener the socket
	// table must be able to name (defaultgone.go); tests only.
	socketControl socketControlFunc
	// ownReads does the same for the reads of the service's own server that run
	// as their own process (ownreads.go, muster #960).
	ownReads readGate
	// slice places the multiplexer server this driver starts in the machine's
	// session slice (sessionslice.go, muster #706). Nil places nothing.
	slice        *sessionslice.Launcher
	deadline     time.Duration
	captureLines int
	// stallAfter is how long a `working` session's screen must hold still
	// before it reads as stalled; zero turns the judgement off (stall.go).
	stallAfter time.Duration
	// reuse, when non-nil, lets List serve an idle pane's screen from its last
	// capture (WithCaptureReuse, capturereuse.go, muster #449). Nil reads every
	// pane every pass.
	reuse *captureReuse
	build CommandBuilder
	// agentProgram is the program the default command builder starts ("claude").
	// Empty when a caller replaced the builder: this driver then cannot say what
	// a session runs, and reports nothing about it (agentprogram.go).
	agentProgram string
	agentProbe   agentProbeCache
	// buildsClaudeArgv is true while the argv comes from claudeCodeCommand, the
	// one builder known to pass the flags that confine which configuration the
	// agent loads (muster #392). A caller's own builder cannot be promised to,
	// so a driver carrying one declines IsolatesConfiguration and refuses the
	// create that needs it. The compat harness wraps claudeCodeCommand and says
	// so through withClaudeArgv.
	buildsClaudeArgv bool

	// declaredModels is the operator's list of model ids for a create on this
	// runtime (WithModels, muster #400). Empty means the CLI's documented
	// aliases are reported instead.
	declaredModels []string

	// declaredEfforts is the operator's list of effort levels a running session
	// may be switched to (WithEfforts, muster #526). Empty means the runtime
	// advertises no effort switch: the CLI's own set is not something this driver
	// can read, so it is never guessed.
	declaredEfforts []string
	// switchLocks serialises model and effort switches per session (switch.go).
	switchLocks rcLocks

	// muster #345: the sandbox this driver can put an agent in. sandboxCfg is
	// nil unless the composition root enabled it (WithSandbox); whether it is
	// then OFFERED is the host's answer, measured and cached in sandboxMeasured.
	// sandboxHost is the host probe, a field so a test needs no real host.
	// sandboxReports is the report of each private directory, by its id, filled by
	// Create and, after a restart, from the report file.
	sandboxCfg      *SandboxOptions
	sandboxHost     func() (*fleet.SandboxSupport, string)
	sandboxGo       func(func()) // runs a background refresh; nil means a goroutine
	sandboxMeasured sandboxMeasurement
	sandboxMu       sync.Mutex
	sandboxReports  map[string]*sandboxRecord
	// sessionRuns is the directories each listed pane's session is started with,
	// dirsHeld the ids a running create, sweep or close has (holdDirLocked), and
	// dirsSwept the last sweep of the per-session directories: all muster #755
	// (#838), under sandboxMu.
	sessionRuns map[string]sessionRun
	dirsHeld    map[string]bool
	dirsSwept   time.Time
	// statusLine is the opt-in to relaying the engine's status line (muster #577).
	statusLine statusLineConfig
	// nextTurnExe is the service's own binary, which a session's hooks run so a
	// waiting message reaches it (muster #749, WithNextTurnHook). Empty
	// refuses such a message.
	nextTurnExe string
	// promptMatched is the hook events that matched a prompt, by run, so that
	// each is removed once its dialog is gone (muster #663, promptfacts.go).
	promptMu      sync.Mutex
	promptMatched map[string][]string
	// recIndex is the append-only offset index of each conversation's record
	// (muster #651); recIndexSwept is the last sweep of its directory, under
	// sandboxMu. Nil when there is no state directory to keep an index in.
	recIndex      *recIndexStore
	recIndexSwept time.Time
	shell         string
	bareExec      bool
	run           execFunc
	dial          ctlDialer
	// ctlDialing holds the place of the one event-stream control client the
	// server has not answered yet (dialStream).
	ctlDialing chan struct{}
	// ctlMu guards the three below: whether such a client is out, which one it
	// is, and the clients whose close waits for it (closeStreamClient).
	ctlMu         sync.Mutex
	ctlUnanswered bool
	ctlPending    ctlConn
	ctlHeld       []ctlConn
	// newWatch builds the file-change watch backend the event stream uses to
	// notice a record growing apart from the listing pass (#650). Nil means the
	// platform's own; tests inject one (withWatchBackend).
	newWatch func() (watchBackend, error)
	// watchHub is the one backend all of this driver's event streams share,
	// built on first use (watchHubFor).
	hubOnce  sync.Once
	watchHub *watchHub
	// settleDelays overrides defaultSettleDelays for the event stream; tests only.
	settleDelays []time.Duration
	// backstopInterval overrides defaultBackstopInterval (#533); negative
	// disables it. Tests only.
	backstopInterval time.Duration
	// relistGap overrides relistGap for the event stream; tests only.
	relistGap func(cost time.Duration) time.Duration

	// muster #336: the macOS security-session guard and its report.
	allowDesktopServer bool
	goos               string
	managerName        managerNameFunc
	sctxCache          serverContextCache
	// probeJobPrefix and probeTimeout shape the server-context probe; tests only.
	probeJobPrefix string
	probeTimeout   time.Duration

	now   func() time.Time
	nonce func() string

	// signin is the driver's in-memory memory of subscription sign-in
	// (credlogin.go, muster #617); signinOnce guards its allocation. A restart
	// forgets every attempt.
	signinOnce sync.Once
	signin     *signInManager

	// savedMu keeps two removals of saved credential files apart (muster #628).
	savedMu sync.Mutex

	store   *state.Store
	idemErr error

	// sessionCreds, when non-nil, mints a per-session credential at create and
	// tracks it for the session's life (muster #637, WithSessionCredentials).
	// Nil is a no-op: the driver behaves exactly as it did before the feature.
	sessionCreds *sessioncred.Store
	// messagingURL, when non-nil, answers where a session reaches the service's
	// messaging tool (muster #640, WithMessagingTool).
	messagingURL func() string

	// reconciling is true from BeginReconcile until the reconcile has saved its
	// result; reconcileBase is the record set BeginReconcile read (reconcile.go,
	// muster #508). While it is set a listing writes nothing to the record store:
	// the reconcile is that store's one writer for the whole window.
	reconciling   atomic.Bool
	reconcileMu   sync.Mutex
	reconcileBase map[string]sessionRecord

	// recordsMu serializes every read-modify-write of the sessions record store
	// (reconcile.go): a listing's noteSessionSet and noteStatuses, and the
	// Create/Rename/reassert writers. Without it two writers can each load the
	// store, change their own copy, and save in turn, so the later save drops
	// what the earlier one wrote — a listing in flight overwriting the record a
	// Create just saved (muster #855). It guards no in-memory field; the store it
	// protects is the file. Held for one load-change-save, never across a
	// multiplexer call.
	recordsMu sync.Mutex

	// gateRemoteControlInput is #272's setting: when true, `input` delivers
	// /rc and /remote-control only for a caller holding the remote-control or
	// human-relay grant. This zero value is off — the behaviour before #272 —
	// but the service's default is on since #275: the composition root
	// (cmd/muster) switches the gate on unless the operator opted out. See
	// WithRemoteControlInputGate.
	gateRemoteControlInput bool

	mu sync.Mutex
	// observed is this driver's most recent sighting of each session id,
	// keyed by id. It is what Close corroborates against (§5.4) and what
	// startup reconciliation adopts into (§12).
	observed map[string]observation
	// idem is the durable idempotency table (§10). Backed by a file when a
	// state store is configured; in-memory otherwise, which is honest for a
	// throwaway instance and was the defect (D5) for a real one.
	idem      *idemStore
	retention time.Duration

	// heldNames are the session names creates still running have claimed, and
	// nameReads the listings in progress (claimName, muster #717), under nameMu.
	nameMu    sync.Mutex
	heldNames map[string]bool
	nameReads map[*nameRead]bool

	// heldKeys are the idempotency keys creates still running have claimed
	// (holdKey, muster #717), under keyMu.
	keyMu    sync.Mutex
	heldKeys map[string]*keyHold
	// envWindow is how long a staged environment file is left for its session to
	// read (envCaptureWindow; a test shortens it).
	envWindow time.Duration

	// quotas is the account-level block of each CREDENTIAL (§2.3's QuotaBlock,
	// muster #490), remembered because it outlives the screen that announced it
	// and survives a restart — a weekly limit measured on this fleet had four
	// days to run, and the service is deployed by restarting it. Keyed by the
	// name credentialIdentity gives the credential a session started with: one
	// machine runs sessions on several, and one running out is not the others
	// running out. Guarded by mu, like every field here.
	quotas map[string]*quotaAccount
	// quotaProbe memoises that read per record (see recordProbe).
	quotaProbe recordProbe
	// cutOffs is, per SESSION, the runtime's refusal of that one session
	// (#622, quotacutoff.go). The credential block above says the account is
	// refusing work; this says which sessions it actually refused, so a whole
	// fleet on one blocked credential does not all read quota_blocked. Durable
	// for the same reason, and guarded by mu.
	cutOffs map[string]*quotaCutOff
	// resumeClaims is the refusals a resume has been spent on (#623,
	// quotaresume.go). Durable and guarded by mu; kept apart from cutOffs so it
	// outlives a session's process.
	resumeClaims []resumeClaim

	// accountClaims is the account-changed dialogs this service has answered by
	// itself (#735), kept in their own state document. accountSkips is the
	// reason last reported for each dialog left alone, so it is said once.
	// Both under mu.
	accountClaims       []accountDialog
	accountClaimsUnread bool
	accountSkips        map[accountDialog]driver.AccountChangeReason

	// stranded remembers, per session, text this driver delivered and could
	// not confirm — the record a resume is checked against.
	//
	// Durable when a state store is configured (#11): a composer holding
	// unsent text survives a multiplexer restart on its own, but until now
	// the driver's own memory of having put it there did not survive a
	// SERVICE restart — so resumeIfStranded, the one door out of §2.4's
	// busy-composer refusal, stopped working on exactly the deploys it
	// exists to survive. See noteStranded/strandedMatches for the
	// corroboration (§5.4: id + cwd, not id alone) and strandedRetention
	// for the lifetime a durable record needs that an in-memory one never
	// did.
	stranded map[string]strandedRecord
	// tombstones are what remains of stranded records that lapsed or were
	// replaced: the draft rule's proof that composer text is this driver's
	// own after the live record is gone (draftrule.go, #180 M2).
	tombstones map[string][]strandedTombstone

	// unconfirmed is the cross-path ledger (#184, route.go): per session, lane
	// writes that put bytes on a module's lane and could not be confirmed. It is the
	// reason a retry of a lane `unknown` cannot reach the terminal path with
	// the same text. Persisted beside stranded, for the same reason: a restart
	// must not turn "written, unconfirmed" back into "never sent".
	unconfirmed map[string][]unconfirmedEntry

	// delivered remembers, per session, the most recent delivery THIS DRIVER
	// made into that session's composer — the denominator muster #111's
	// `turns` is counted relative to. Written once, at the moment Send's own
	// paste-buffer call succeeds (before Submit is even checked), so every
	// downstream outcome of that delivery — queued, stranded, confirmed —
	// shares one mark. A resume (opts.ResumeIfStranded) does NOT write a new
	// one: it finishes the SAME delivery, so the denominator must not move.
	//
	// Durable when a state store is configured, same reasoning as stranded:
	// a dispatched worker is meant to be checked on across a service
	// restart, and `turns` going silently absent on every session the moment
	// this machine redeploys would defeat the field's own purpose. See
	// noteDelivery/deliveryMarkFor and deliveryMarkRetention.
	delivered map[string]deliveryMark

	// usage is the running token sum per runtime record (muster #285); see
	// usagerecord.go.
	usage usageReader

	// openTaskRecords is what each runtime record says of background tasks
	// (muster #963); see opentasks.go.
	openTaskRecords openTaskReader

	// records is what the last listing read from each session's runtime
	// record, kept so a caller that accepts bounded staleness can skip
	// rereading it (muster #339); see recordcache.go.
	records recordCache

	// resumeIntents remembers, per session, the conversation id a create
	// asked the runtime to resume — the durable note #72 needs to say
	// whether that was honoured, once the session's own conversation
	// resolves. Same shape as stranded, for the same reasons: durable when
	// a state store is configured, in memory otherwise, keyed on session
	// id with cwd carried for corroboration (§5.4). See resumeintent.go.
	resumeIntents map[string]resumeIntentRecord

	// conversationIntents is resumeIntents' mirror for the opposite request:
	// the conversation id a create asked the runtime to START (muster
	// #224), so a later List can tell whether the runtime's own record
	// agrees with it. Same shape, same reasons, same corroboration. See
	// conversationintent.go.
	conversationIntents map[string]conversationIntentRecord

	// statusLineOptIns remembers which conversations ran with the status line
	// relay, so a resume keeps the opt-in (muster #594). See statuslineoptin.go.
	statusLineOptIns map[string]statusLineOptInRecord

	// createRecords remembers, per session, what a create asked to pin, ask
	// for a runtime surface, and carry as a prompt — the durable notes #84,
	// #85 and #86 need to answer what was APPLIED rather than only what was
	// REQUESTED, once each of those can be told. Same shape as
	// resumeIntents, for the same reasons. See createrecord.go.
	createRecords map[string]createRecord

	// controlRecords caches the last read of each session's remote-control
	// record entries (controlchannelstate.go, muster #269).
	controlRecords controlRecordCache

	// rcLocks serialises remote-control toggles per session (remotecontrol.go).
	rcLocks rcLocks

	// environments remembers what each created session's process received
	// (see environment.go). In memory only, for the reason stated on
	// Environment.
	environments map[string]fleet.SessionEnvironment

	// envRuns names, per file of a run still waited on — the staged environment
	// still to be withdrawn, the record still to be read — the session it belongs
	// to. A rename moves the entry, and a later run of the name drops it, so what
	// is learned late about an earlier run is not said of it (muster #771, #836,
	// #849).
	envRuns map[string]string

	// futile remembers, per session, that Discard's clear loop already
	// spent a full pass against a specific composer residue and produced
	// no movement at all (#87). In memory only, like environments: this is
	// transient evidence about one clear attempt, not a fact the service
	// owes a restart — a restart re-earns it in the time one ordinary pass
	// takes, exactly as a genuinely first-time-frozen composer would. See
	// noteFutile/futileClearAttempts/forgetFutile below.
	futile map[string]futileClear

	// counters is this driver's self-observability registry — see
	// counters.go. Its own mutex, not d.mu: nothing about a count is
	// otherwise related to session state, and sharing a lock would only
	// make counting something contend with it for no reason.
	counters counterSet
	// metrics is where listing passes are counted and timed (#730): the
	// process-wide registry, unless a test gives the driver its own.
	metrics *telemetry.Registry

	// exitedMu guards exitedPending — muster #235: what reapExited
	// captured about a session's own process exit, waiting for DrainExits to
	// hand it to the service. Its own mutex, not d.mu, for the same reason
	// counters has its own: nothing else here needs the rest of the driver's
	// state, and a slow drain must never contend with an in-flight List.
	exitedMu      sync.Mutex
	exitedPending []driver.CapturedExit
	// recentExits remembers how sessions last exited, for a short while after
	// DrainExits has handed the exit to the service (#411) — see ended.go.
	// Guarded by exitedMu.
	recentExits map[string]recentExit

	// conversations locates the runtime's own record of each session — see
	// conversation.go. Nil until a record root is configured, and nil is
	// what makes a listing report nothing at all rather than reporting that
	// no record was found.
	conversations *conversationStore

	// credentialPath is the runtime's own local credential store, stat'ed to
	// answer #12 (SessionState.CredentialGeneration, EventMachineAccount).
	// Where the runtime also keeps a sign-in file, that file is stat'ed in its
	// place (machineSignInFile, muster #853).
	// Empty means unconfigured — the honest default for a constructor a
	// test, a sandbox or another program can call — and every session then
	// reports the field absent rather than a guessed value. See
	// WithCredentialPath.
	//
	// Unlike quota this needs no field alongside it to remember a value
	// across reads: a file's modification time does not evaporate the way a
	// scrolled-away screen notice does, so the filesystem already holds the
	// fact and a cached copy in this struct would only be a second,
	// potentially stale one.
	credentialPath string

	// trustSeed pre-answers the runtime's folder-trust question for every
	// directory under a configured root — see internal/trustseed and #47.
	// Nil means unconfigured, the same off-by-default contract as
	// credentialPath: a driver built for a test never touches a real state
	// file merely because it was constructed. See WithTrustSeed.
	trustSeed *trustseed.Seeder

	// accounts are the per-account configuration folders (muster #790). Nil
	// means none, and every method is then a no-op. See accounts.go.
	accountsCfg *AccountFolderOptions
	// accountUse keeps a create and a remove of an account apart (muster #796).
	accountUse accountUse
	accounts   *accountfolder.Folders
	// signInInFile says the runtime keeps a configuration folder's sign-in in a
	// file there, so the file's absence means signed out (muster #792).
	signInInFile bool

	// sessionEnv is this machine's declared identity for its sessions —
	// muster issue #94. Nil/empty means unconfigured, the same
	// off-by-default contract as credentialPath and trustSeed: a driver
	// built for a test never merges configuration into a caller's env
	// merely because it was constructed. See WithSessionEnv and
	// sessionenv.go's provisionSessionEnv.
	sessionEnv []SessionEnvEntry

	// psBin and psRun are muster #116's own exec seam, deliberately
	// separate from bin/run rather than reusing them. Those name and run the
	// multiplexer specifically (execFunc's own doc comment); psRun queries
	// the OS process table for a PID this driver already resolved from the
	// multiplexer, an unrelated external program with its own argv shape. A
	// shared field would make a test double built for one silently answer
	// for the other. See processidentity.go.
	psBin string
	psRun execFunc

	// The command channel (muster #525, cmdchannel.go): off unless
	// WithCommandChannel. exec is the plain process path run falls back to once
	// the channel has replaced it.
	cmdChannel bool
	cmdDial    cmdDialFunc
	cmdPool    *cmdPool
	exec       execFunc

	// agentFromProcess is muster #301: report Session.Agent from the
	// command line of the session's own runtime process (agentprocess.go).
	// Off by default, the same contract as processSessionsRoot and every
	// seam beside it: a driver built for a test never queries the real
	// process table merely because it was constructed. See WithProcessAgent.
	agentFromProcess bool
	// procTable is the machine's process-table snapshot, shared by every
	// listing (muster #404, processtable.go).
	procTable procTableCache

	// composerLocks is terminal-path-v2's per-session serialisation (D4) —
	// see terminalpath2_lock.go. Zero value is ready to use, same as every
	// sync.Mutex-based field above.
	composerLocks composerLockTable

	// module is the delivery module Send hands a request to once every
	// decision about the request itself is made (#180). Nil means the
	// built-in terminal path (delivery_module.go).
	module delivery.Module

	// modCfg and mods are the optional external delivery modules (#185). Nil
	// means none is enabled — the default, and every path then behaves exactly
	// as it did before the field existed. See modulelane.go.
	modCfg *ModulesConfig
	mods   *moduleHost

	// processSessionsRoot is terminal-path-v2's second identity source
	// (item c / D6): the directory the runtime writes one `<pid>.json` file
	// into per running process, carrying that process's own sessionId. It is
	// read for a session's conversation whenever one is looked up (#182 —
	// the ~18/75 "resumed sessions" gap round-1 measured: a session whose
	// conversation began before it did is not findable by name), and again
	// by the transcript path to confirm a delivery. Empty means unconfigured, the same off-by-default
	// contract as conversations/credentialPath/trustSeed above: a driver
	// built for a test never reads a real `~/.claude/sessions` directory
	// merely because it was constructed. See terminalpath2_transcript.go
	// and WithProcessSessionsRoot.
	processSessionsRoot string
}

type observation struct {
	created time.Time
	cwd     string
	at      time.Time

	// pane is the pane this run is remembered by (muster #871). A run is
	// (pane, created), and a name is only what the runtime happens to call it
	// right now: an outside rename leaves the pane and the start time alone.
	// With this the driver can carry a run's memory from a name it has left to
	// the name it now carries (moveMovedNames), instead of remembering the old
	// name and answering `dead` for it. Empty for a run only ever seen by a
	// probe, which read no screen and so knows no pane.
	pane string

	// status and statusSince implement §8's "`since` is the time the status
	// was first observed to hold, not the time it began".
	//
	// This is what separates a wedged pane from an operator mid-thought. A
	// sibling project measured a session holding the same unsent line for
	// fourteen hours while its supervisor's veto — "an operator has text
	// pending, do not evict" — stayed correct policy applied to a premise
	// that had stopped being true. The veto assumes a human will come back;
	// on a wedged pane none can, because typing does nothing.
	//
	// Nothing here probes the pane to find out. The discriminator that
	// project used was to type a character and see whether it appeared,
	// which is not something to do to a live session. Duration is the same
	// signal read passively: text unchanged for hours is not a sentence
	// somebody is still composing.
	status      fleet.Status
	statusSince time.Time
	// sinceRestored marks a statusSince that came from disk rather than from
	// an observation this instance made. It travels with the observation so
	// the provenance is not lost the moment the value is cached in memory.
	sinceRestored bool

	// gapSince is non-zero while the LATEST read of this pane was a driver
	// malfunction (a capture that returned nothing), and is when the first of
	// the consecutive failed reads happened (#278).
	//
	// Such a read observed nothing, so it must not overwrite the last real
	// observation: status, statusSince, digest and at above keep describing
	// the last time this driver actually looked. Before this field the failed
	// read stored `unknown`, and the next good read found `idle` against a
	// prior `unknown` and restarted `since` at now. One cancelled capture
	// therefore made every idle session in the chunk read as active a minute
	// ago.
	gapSince time.Time

	// digest fingerprints the screen this observation classified, so the
	// next one can tell "unchanged" from "changed" without keeping the pane
	// text. See classify.go's resolveAmbiguity: an unchanged screen is what
	// settles "idle or a turn that has not painted yet", which is otherwise
	// the largest source of unknown in a real fleet.
	digest string

	// digestSince is when this pane was first seen showing digest, carried
	// forward across every read that finds the same digest again (#159).
	//
	// `at` cannot stand in for it, and for a while it did: `at` is the time of
	// the LAST read, and every State or List call overwrites it. The
	// resolutions that ask "has this screen held for spinnerPaintGrace" were
	// therefore really asking "how long since anybody last looked" — so with a
	// poller reading every second or so, one unchanged screen answered
	// waiting_input to a read that happened to land 2s after the previous one
	// and unknown to one that landed sooner. Measured on a multi-question
	// dialog's review screen: roughly one read in three, same screenDigest
	// throughout. A screen's age is a property of the screen, not of the
	// reader's cadence.
	digestSince time.Time

	// prompt is the last prompt a read of this pane REPORTED, carried across the
	// reads that did not see one (muster#467). `status` above is overwritten by
	// every read, so a pane that showed a dialog and then showed none forgets
	// the dialog in one poll; this is what lets Respond, which finds the screen
	// without a prompt, say that a state read had reported one a moment ago
	// instead of claiming nothing was ever being asked. Zero until a prompt is
	// seen; never read after promptSightingTTL.
	prompt promptSighting

	// turnStart is when the turn currently in progress began, from the first
	// read that saw this pane WORKING after a settled, non-working status. A
	// turn already running the first time this driver looked has no known
	// start and is left zero — it may have begun before any refusal a block
	// carries, so it proves nothing (#621). See turnTracking.
	turnStart time.Time

	// cleanTurnStart is when the most recent turn this driver saw the pane
	// FINISH cleanly began — a turn that ran and then the pane read idle with
	// no failed last turn. It is the no-record half of #621's rule: with no
	// record store, a finished turn is the only proof the account serves after
	// a refusal, and it is the turn's own beginning that has to be later than
	// the refusal for the proof to count. Overwritten only by a newer clean
	// turn.
	cleanTurnStart time.Time

	// lastTurnFailed is whether this read's screen read the last turn as failed
	// (st.LastTurn != nil). A turn that ended on a failure is not an answer the
	// account served, so it must not be recorded as a clean turn.
	lastTurnFailed bool
}

// promptSighting is one reported prompt: what a state read published, and when.
type promptSighting struct {
	kind  fleet.PromptKind
	nonce string
	at    time.Time
}

// promptSightingOf is the sighting a read's state contributes, or the zero value
// when that read reported no prompt.
func promptSightingOf(st fleet.SessionState, now time.Time) promptSighting {
	if st.Status != fleet.StatusWaitingInput || st.WaitingOn != fleet.WaitingPrompt || st.Prompt == nil {
		return promptSighting{}
	}
	return promptSighting{kind: st.Prompt.Kind, nonce: st.Prompt.Nonce, at: now}
}

// promptSightingTTL bounds how long a reported prompt is remembered for the
// purpose of explaining a refusal. A client acts on the state it last read, and
// a person reading buttons and clicking one takes seconds to a minute or two;
// beyond that the prompt is history and a refusal needs no footnote about it.
const promptSightingTTL = 2 * time.Minute

// Option configures a Driver.
type Option func(*Driver)

// WithBinary sets the multiplexer executable. Default "tmux".
func WithBinary(path string) Option { return func(d *Driver) { d.bin = path } }

// WithDeadline overrides the declared per-call deadline (§4.4).
func WithDeadline(dur time.Duration) Option {
	return func(d *Driver) {
		if dur > 0 {
			d.deadline = dur
		}
	}
}

// WithCaptureLines sets how much scrollback per session is fed to the
// classifier.
func WithCaptureLines(n int) Option {
	return func(d *Driver) {
		if n > 0 {
			d.captureLines = n
		}
	}
}

// WithStallAfter sets how long a session that reads `working` may show the
// identical screen before it reads as stalled (muster #391; stall.go). Zero
// turns the judgement off — no session is ever flagged and a send is never
// answered `stalled` — and a negative value is ignored, like the other
// duration options here. Default defaultStallAfter.
func WithStallAfter(dur time.Duration) Option {
	return func(d *Driver) {
		if dur >= 0 {
			d.stallAfter = dur
		}
	}
}

// WithCommandBuilder replaces the default agent CLI invocation.
func WithCommandBuilder(b CommandBuilder) Option {
	return func(d *Driver) {
		if b != nil {
			d.build = b
			d.agentProgram = ""
			d.buildsClaudeArgv = false
		}
	}
}

// withClaudeArgv marks a replaced builder as one that wraps claudeCodeCommand and
// keeps its configuration flags, so the driver still honours IsolateConfiguration
// (muster #392). Only the compat harness, which checks the real argv, says so.
func withClaudeArgv() Option { return func(d *Driver) { d.buildsClaudeArgv = true } }

// WithLoginShell sets the interpreter a created session's argv is wrapped in.
// Default: $SHELL, or a platform default when the process manager does not
// export one — which is the common case, not the exception.
func WithLoginShell(path string) Option {
	return func(d *Driver) {
		if path != "" {
			d.shell = path
		}
	}
}

// WithBareExec runs the agent directly, with no shell in front of it.
//
// This is the OLD behaviour and it is not the default, because it is what made
// a created session second-class: with no shell there is no startup file, and
// with no startup file there are no credentials, so the agent starts perfectly
// and fails at its first tool call. Available because a substrate whose agent
// needs no such environment should not pay for an interactive shell it does not
// need — but a caller reaching for it is opting out of parity, and should know
// that is what it is.
func WithBareExec() Option { return func(d *Driver) { d.bareExec = true } }

// WithRecordRoot points this driver at the runtime's own conversation record
// store, enabling the lookup that fills Session.Conversation.
//
// # Why this is off by default
//
// A driver constructed without it reports NOTHING about conversations — the
// field stays absent, meaning nobody looked — and that is the honest default
// for a constructor a test, a sandbox or another program can call. A default
// that read a real user's record store merely because a Driver was constructed
// would make an unconfigured process go looking through somebody's
// conversations, and would make every test's answer depend on the machine it
// ran on.
//
// The composition root supplies it, the same way it supplies the state store.
// An empty path disables the lookup again, explicitly.
func WithRecordRoot(path string) Option {
	return func(d *Driver) {
		if path == "" {
			d.conversations = nil
			return
		}
		d.conversations = newConversationStore(path)
	}
}

// WithProcessSessionsRoot points this driver at the runtime's own per-process
// identity directory (one `<pid>.json` file per running process, each
// carrying that process's own `sessionId`, `procStart` and `cwd`) — the
// second identity source: it identifies a session's conversation when the
// name-based lookup of d.conversations (WithRecordRoot) cannot, or disagrees
// (#182, conversationprocess.go), and terminal-path-v2's transcript-based
// submit confirmation reads it too. See terminalpath2_transcript.go.
//
// Same off-by-default contract as WithRecordRoot and every seam beside it:
// a driver constructed without this reads nothing from a real
// `~/.claude/sessions` directory, and an empty path disables it again,
// explicitly.
func WithProcessSessionsRoot(path string) Option {
	return func(d *Driver) { d.processSessionsRoot = path }
}

// WithCredentialPath points this driver at the runtime's own local
// credential store, enabling #12: a session's CredentialGeneration and the
// machine.account event both come from stat'ing this path, or, when it is the
// state file and the runtime keeps its sign-in in a file of its own, that file
// (machineSignInFile, muster #853). The account's address is still read from
// this path.
//
// Off by default for the same reason as WithRecordRoot — a driver
// constructed for a test or a sandbox must not go stat'ing a real file
// merely because it was built. The composition root supplies a real path;
// an empty one disables the feature again, explicitly, and every session
// then reports CredentialGeneration absent rather than a guessed value
// (§5.7).
func WithCredentialPath(path string) Option {
	return func(d *Driver) { d.credentialPath = path }
}

// WithTrustSeed enables #47's directory-trust seeding: statePath is the
// runtime's own state file (in practice, the same path WithCredentialPath
// points at — two options rather than one reused field, so credential
// generation stays a bare stat with no read of the file's contents, exactly
// as its own doc comment promises, regardless of whether this feature is
// on), home is the operator's home directory, and roots are the configured
// roots seeding is scoped to — machine-local configuration, like
// FLEET_PEERS' addresses, never committed to this repository.
//
// Off by default for the same reason as WithRecordRoot and
// WithCredentialPath: an empty statePath or a nil/empty roots list leaves
// trustSeed nil, and every method on internal/trustseed.Seeder is a no-op on
// a nil receiver, so Create never has to branch on whether this was
// configured.
func WithTrustSeed(statePath, home string, roots []string) Option {
	return func(d *Driver) { d.trustSeed = trustseed.New(statePath, home, roots) }
}

// WithSessionEnv declares this machine's identity for its sessions —
// muster issue #94. entries is expected to have already passed
// ValidateSessionEnv; this option does no validation of its own; the same
// division main.go already keeps for TrustRoots (validated once at startup,
// wired here without re-checking).
//
// Off by default for the same reason as WithRecordRoot, WithCredentialPath
// and WithTrustSeed: a driver built for a test must not merge configuration
// into a caller's env merely because it was constructed. An empty or nil
// list leaves provisionSessionEnv a no-op (see sessionenv.go).
func WithSessionEnv(entries []SessionEnvEntry) Option {
	return func(d *Driver) { d.sessionEnv = entries }
}

// TrustSeedResult passes through internal/trustseed.Result so a caller
// outside this package (cmd/muster's startup-and-interval maintainer)
// never has to import internal/trustseed itself.
type TrustSeedResult = trustseed.Result

// SeedTrustRoots runs one pass of #47's trust seeding — see
// internal/trustseed.Seeder.SeedAll. Meant to be called once at startup and
// again on an interval; a Driver with WithTrustSeed unconfigured returns a
// zero Result and a nil error, doing nothing.
func (d *Driver) SeedTrustRoots() (TrustSeedResult, error) {
	return d.trustSeed.SeedAll()
}

// withExec injects a fake multiplexer. Unexported: tests only.
func withExec(f execFunc) Option { return func(d *Driver) { d.run = f } }

// withMetrics gives the driver its own registry to count passes into (#730).
// Unexported: tests only, so one test's passes are not another's.
func withMetrics(r *telemetry.Registry) Option { return func(d *Driver) { d.metrics = r } }

// WithPSBinary sets the process-table query executable muster #116's
// process-identity resolution shells out to. Default "/bin/ps" — an
// absolute path, not a bare name, for the reason session-identity.md's
// "Two traps this feature inherits" section documents for this driver's own
// shell-outs: a created session's login-shell wrap gives it a real PATH, but
// this call runs outside that wrap, on the same clean four-entry search path
// as everything else this daemon shells out on directly.
func WithPSBinary(path string) Option {
	return func(d *Driver) {
		if path != "" {
			d.psBin = path
		}
	}
}

// WithProcessAgent makes List report Session.Agent for every live session
// whose runtime was started with `--agent <name>`, read from that process's
// own command line (muster #301, agentprocess.go) — whoever created the
// session and however long ago, with no dependence on the 30-minute create
// record. The `agent` list filter works on the same value, and
// Capabilities().ReportsAgent turns true so an absent agent is answerable.
//
// Off by default, the same contract as WithProcessSessionsRoot: it costs one
// process-table query per listing, and a driver built for a test must not
// read the machine's real process table. The composition root supplies it.
func WithProcessAgent() Option {
	return func(d *Driver) { d.agentFromProcess = true }
}

// withPSExec injects a fake process-table query. Unexported: tests only —
// the same shape as withExec, and deliberately not the same field (see
// Driver.psRun's own doc comment).
func withPSExec(f execFunc) Option { return func(d *Driver) { d.psRun = f } }

// withClock and withNonce make tests deterministic.
func withClock(f func() time.Time) func(*Driver) { return func(d *Driver) { d.now = f } }
func withNonce(f func() string) func(*Driver)    { return func(d *Driver) { d.nonce = f } }
func withEnvWindow(w time.Duration) Option       { return func(d *Driver) { d.envWindow = w } }

// New builds a Driver for one machine.
func New(machine fleet.MachineId, opts ...Option) *Driver {
	d := &Driver{
		machine:          machine,
		metrics:          telemetry.Default(),
		runtime:          DefaultRuntime,
		bin:              "tmux",
		deadline:         defaultDeadlineMs * time.Millisecond,
		captureLines:     defaultCaptureLines,
		stallAfter:       defaultStallAfter,
		build:            claudeCodeCommand,
		agentProgram:     defaultAgentProgram,
		buildsClaudeArgv: true,
		run:              runReal,
		dial:             dialReal,
		ctlDialing:       make(chan struct{}, 1),
		newWatch:         newWatchBackend,
		psBin:            "/bin/ps",
		psRun:            runReal,
		now:              time.Now,
		nonce:            randomNonce,
		observed:         map[string]observation{},
		retention:        defaultIdempotencyRetention,
		envWindow:        envCaptureWindow,
	}
	for _, o := range opts {
		o(d)
	}
	d.attachReportedConversation()
	d.born = d.now() // after the options: the clock is one of them
	d.installServerBase()
	d.installCommandChannel()
	d.installServerRoute()
	d.installChangeMarker() // muster #828
	if d.reuse != nil {
		// muster #449: any input this driver sends to a pane drops that pane's
		// reusable screen. One place, because input goes out from more than twenty.
		inner := d.run
		d.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			d.reuse.noteInput(args)
			return inner(ctx, name, args...)
		}
	}
	// Constructed after options so a configured state store and retention
	// are both in effect. An unreadable table is fatal rather than silently
	// discarded: losing keys quietly is how §10's disaster arrives dressed
	// as a clean start.
	idem, err := newIdemStore(d.store, d.retention, d.now)
	if err != nil {
		d.idemErr = err
		idem, _ = newIdemStore(nil, d.retention, d.now)
	}
	d.idem = idem
	// muster #757: the staged environment of a freed or expired key goes with it.
	d.idem.forget = func(envPath string) { _ = os.Remove(envPath) }
	d.sweepStagedOnStart()
	d.loadQuota()
	d.loadAccountDialogs()
	d.loadStranded()
	d.loadIDs() // muster #873
	d.loadDelivery()
	d.loadResumeIntents()
	d.loadConversationIntents()
	d.loadStatusLineOptIns()
	d.loadCreateRecords()
	d.recIndex = newRecIndexStore(d.store)
	d.installAccountFolders()
	d.recordAccountLayout()
	d.initModules()
	return d
}

// WithState makes this driver remember idempotency keys across a restart
// (§10, defect D5).
func WithState(st *state.Store) Option { return func(d *Driver) { d.store = st } }

// WithSessionCredentials makes this driver mint each created session a
// credential of its own (muster #637) and hand the session the owner-only path
// of its token file through the staged environment. Nil leaves the feature off,
// and this driver then behaves exactly as it did before it existed.
func WithSessionCredentials(st *sessioncred.Store) Option {
	return func(d *Driver) { d.sessionCreds = st }
}

// StateError reports a failure to load durable state, if any. A caller that
// ignores it gets a working driver with an empty key table, which is the
// behaviour that made D5 a defect — so cmd surfaces it at startup.
func (d *Driver) StateError() error { return d.idemErr }

var _ driver.Driver = (*Driver)(nil)

// submitRetryPause is how long the submit keystroke waits before its one retry.
const submitRetryPause = 150 * time.Millisecond

// submitKeys presses the wake key and Enter in one call. A call the multiplexer
// itself refused (it ran and exited non-zero) is repeated once after a short
// pause, because the pane it was aimed at is demonstrably there a moment later
// on the sends this was seen to fail on — the first send into a session created
// a second before (muster #537) — and the keys are safe to press twice: a
// failed call pressed nothing, and the wake key is a harmless trailing space. A
// call that died on its own deadline or whose context ended is never repeated:
// it may have delivered. The second answer is the one returned, with the
// multiplexer's own words in it.
func (d *Driver) submitKeys(ctx context.Context, paneID string) ([]byte, error) {
	out, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, "Space", "C-m")
	var exitErr *exec.ExitError
	if err == nil || ctx.Err() != nil || !errors.As(err, &exitErr) || !exitErr.Exited() {
		return out, err
	}
	d.counters.incr(counterSubmitRetried)
	select {
	case <-ctx.Done():
		return out, err
	case <-time.After(submitRetryPause):
	}
	return d.run(ctx, d.bin, "send-keys", "-t", paneID, "Space", "C-m")
}

func runReal(ctx context.Context, name string, args ...string) ([]byte, error) {
	if isSendKeys(args) && !sendKeysLacksClientFlag(name) {
		out, err := runExec(ctx, name, withoutTargetClient(args)...)
		if err != nil && sendKeysUsageError(err) {
			// A multiplexer older than 3.4 does not know -c on send-keys. A
			// usage error means nothing was sent, so the plain form is safe to
			// repeat, and that multiplexer has no read-only check to dodge.
			markSendKeysLacksClientFlag(name)
			return runExec(ctx, name, args...)
		}
		return out, err
	}
	return runExec(ctx, name, args...)
}

func runExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	change := isChange(ctx)
	if change || outputMayBeAbandoned(ctx) {
		// muster #857: a server that is stopped keeps the pipe of the client it
		// was given, and Output would wait for it long after the client was
		// killed. A read whose client ends well with the pipe still held answers
		// exec.ErrWaitDelay: what it wrote may be cut short, so the read failed.
		// A change that ends so worked (muster #828, changeanswer.go).
		cmd.WaitDelay = abandonOutputAfter
	}
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && len(bytes.TrimSpace(exitErr.Stderr)) > 0 {
		err = &stderrExitError{ExitError: exitErr}
	}
	if change && err != nil {
		err = changeAnswer(ctx, cmd.ProcessState, err)
	}
	return out, err
}

// maxStderrInError bounds the multiplexer's own words kept in an error string.
const maxStderrInError = 200

// stderrExitError is an *exec.ExitError whose message also says what the
// multiplexer printed (muster #537). Output() fills ExitError.Stderr but the
// bare error reads "exit status 1", which is all a log line or a receipt had of
// a failed keystroke: the cause was in a buffer nothing printed. errors.As to
// *exec.ExitError still works through the embedded pointer, so every reader of
// Stderr (noServerRunning) is unchanged.
type stderrExitError struct{ *exec.ExitError }

func (e *stderrExitError) Error() string {
	s := strings.Join(strings.Fields(string(e.Stderr)), " ")
	if len(s) > maxStderrInError {
		s = s[:maxStderrInError] + "..."
	}
	return e.ExitError.Error() + ": " + s
}

func (e *stderrExitError) Unwrap() error { return e.ExitError }

// noSessionsListed reports whether a listing failed only because there is no
// session to list: there is no server (noServerRunning), or one runs and holds
// none (muster #857). Such a server, kept running with `exit-empty off` or left
// by a test run, answers a listing of its panes with "no current target"
// (measured on 3.3a and 3.6). It is read the same way: the multiplexer's own line, from
// a process that ran and exited.
func noSessionsListed(err error) bool {
	if noServerRunning(err) {
		return true
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	for _, line := range strings.Split(string(exitErr.Stderr), "\n") {
		if strings.TrimSpace(line) == "no current target" {
			return true
		}
	}
	return false
}

// noServerRunning reports whether err is the multiplexer itself saying there
// is no server to ask — as opposed to the invocation failing (muster#157).
//
// Only a process that ran and exited counts: the stderr text is read from the
// *exec.ExitError that Output() fills in, never from an error string, so a
// wrapper error that merely quotes these words does not qualify. Two
// signatures, both measured against tmux 3.7c:
//
//   - no socket file at all (every session closed and the server exited):
//     "error connecting to <path> (No such file or directory)"
//   - a socket file left behind with nobody listening on it:
//     "no server running on <path>" (the wording older versions print for
//     the first case too)
//
// The "error connecting to" prefix is deliberately NOT enough on its own:
// the same prefix carries "(Permission denied)" and "(File name too long)",
// both measured, and both are a socket this driver could not read — a
// machine whose sessions are unknown, not a machine that has none.
func noServerRunning(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	for _, line := range strings.Split(string(exitErr.Stderr), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "no server running on ") {
			return true
		}
		if strings.HasPrefix(line, "error connecting to ") &&
			strings.HasSuffix(line, "(No such file or directory)") {
			return true
		}
	}
	return false
}

// Capabilities declares what this driver can and cannot do (§4.3).
//
// ObservesState is false and must stay false: every status this driver
// reports is inferred from a terminal screen (see classify.go). Setting it
// true would be the §5.6 violation the field exists to make visible.
//
// DeliversRawKeys is true. This driver owns a real pane (keys.go implements
// driver.KeySender against it) and produces the SessionState.ScreenDigest
// that corroborates each key. This is the one capability whose truth this
// driver's whole substrate is built from — a terminal multiplexer session IS
// a screen — so unlike ObservesState there is no substrate-fidelity reason
// to report anything but true here.
//
// ConfirmsDelivery is false, and for TWO reasons rather than the one
// originally written here.
//
// The first is a limit on observing an OUTCOME: the driver can see afterwards
// that the composer is empty, but "the composer is empty" does not distinguish
// "the agent received it" from "something else cleared it".
//
// The second is a limit on verifying its own ACTION, and it is the one this
// note used to omit. Send issues a submit keystroke and then returns without
// looking: the confirmation it performs happens BEFORE the submit and proves
// only that the text rendered. So the driver cannot say the submit registered
// either — not merely that it cannot see what came of it. Those are different
// claims, and collapsing them made `queued` read as stronger than it is.
//
// Respond does not have this gap: it calls promptCleared afterwards and
// downgrades to unknown. Send has no equivalent, which is why its receipt now
// names the submit as unverified rather than scoping the doubt to the agent.
//
// SupportsResume is true, and it is the one capability this substrate has
// outright: sessions belong to the multiplexer, not to this process, so
// they survive it being restarted, upgraded or killed. Note FINDINGS 2 —
// this is not the same as the idempotency store surviving.
// A note on fleet.Caller, which every operation below now takes: this is a
// LOCAL driver, so it has no peer to present credentials to and ignores
// Caller.Credential entirely. It must still never invent a Principal it was
// not handed — the audit trail §6 requires is only worth having if nothing
// in the chain manufactures an actor.
func (d *Driver) Capabilities() fleet.DriverCapabilities {
	sandboxSup, sandboxWhy := d.sandboxSupportNow()
	return fleet.DriverCapabilities{
		ObservesState:   false,
		DeliversRawKeys: true,
		// This driver reads the runtime's own control-channel status label
		// off the pane footer (controlchannel.go). Declared rather than
		// assumed, so a nil ControlChannel is answerable: on this driver it
		// means the runtime rendered no label, not that nobody looked.
		ObservesControlChannel: true,
		// #194: this driver reads the runtime's permission-mode indicator off
		// the same footer region (permissionmode.go). Declared for the same
		// reason: an absent state.permissionMode on this driver means nothing
		// was readable at that moment (a dialog owns the screen), not that
		// nobody looked.
		ObservesPermissionMode: true,
		// muster #391: judged from the screen's own stillness (stall.go), and
		// declared only while the bound is on, so an absent state.stalled is
		// answerable per machine rather than assumed.
		ObservesStall: d.stallAfter > 0,
		// muster #329: every mode the CLI's --permission-mode takes, plus
		// bypass (launched as --dangerously-skip-permissions).
		CreatePermissionModes: fleet.CreatePermissionModes(),
		// muster #345: declared only where the agent CLI was measured to start
		// and authenticate under the profile on this host (sandbox.go); nil, with
		// the reason, anywhere else — and always nil on a driver nobody enabled it on.
		Sandbox:            sandboxSup,
		SandboxUnavailable: sandboxWhy,
		ReportsUsage:       true, // muster #285: from the runtime's own record
		ReportsContext:     true, // muster #313: the newest request's figures, same record
		// muster #963: background tasks, from the same record, for the process
		// the per-process record dates.
		ReportsOpenTasks: d.reportsOpenTasks(),
		// muster #301: true only once WithProcessAgent is wired, so an absent
		// Session.Agent is answerable per machine rather than assumed.
		ReportsAgent: d.agentFromProcess,
		// #85: this driver latches Session.RuntimeSurface off the same
		// footer label ObservesControlChannel already reads, once
		// corroborated — see surface.go's runtimeSurfaceFor.
		ReportsRuntimeSurface: true,
		// muster #392: claudeCodeCommand passes --setting-sources project and
		// --strict-mcp-config for IsolateConfiguration; a caller's own builder
		// is not promised to.
		IsolatesConfiguration: d.buildsClaudeArgv,
		// muster #749: the session's own hooks take what waits for a next turn.
		DeliversNextTurn: d.nextTurnRoot() != "",
		ConfirmsDelivery: false,
		SupportsResume:   true,
		// muster #1026: the terminal runtime does not sleep its engine (ADR
		// decision 7), and stops no engine for being idle either.
		Sleep: fleet.Declared(false),
		SupportsPin: fleet.PinSupport{
			Model:  true,
			Effort: true,
			Agent:  true,
		},
		// muster #269: a running session's remote control can be turned on and
		// off through the runtime's own slash command and its disconnect
		// dialog (remotecontrol.go). Both halves measured live.
		RemoteControl: &fleet.RemoteControlSupport{Toggle: true, Off: true},
		// muster #526: model and effort switches, each only with a declared set.
		Switch: d.switchSupport(),
		// muster #379, declared (never derived): see DriverCapabilities.
		//
		// turns and conversation both read the runtime's own record store, which
		// is wired only by WithRecordRoot: without it neither can resolve, so the
		// honest answer is "cannot", not "not declared" — this driver is
		// describing itself.
		ReadsTurns: fleet.Declared(d.conversations != nil),
		// muster #441: the record route reads the same file as turns, so it is
		// readable exactly when turns is. Declared, not derived.
		ReadsRecord: fleet.Declared(d.conversations != nil),
		// muster #714: a relaunch resumes a conversation this driver reads, so it
		// needs the same record source.
		Relaunches: fleet.Declared(d.conversations != nil),
		Renames:    fleet.Declared(true),
		// muster #444: the format the record route is served in, declared exactly
		// when it can be read at all — the page's own fleet.RecordFormat, so the
		// capability and the route cannot disagree.
		RecordFormat:        recordFormatIf(d.conversations != nil),
		ReportsConversation: fleet.Declared(d.conversations != nil),
		// muster #509: a portable agent definition is rendered as a plugin directory
		// the default agent CLI loads for the one session (agentspec.go).
		SupportsAgentSpec: fleet.Declared(d.supportsAgentSpec()),
		AgentSpecParts:    terminalAgentSpecParts(), // muster #631
		// respond answers every prompt this driver reports, with or without a
		// kind: it works from the screen's own option list, and refuses by the
		// answer's shape rather than by what the prompt is. A kind this driver
		// ever refuses must leave this list instead of riding PromptKinds().
		Respond: &fleet.RespondSupport{Kinds: fleet.PromptKinds(), Unclassified: true},
		// One BTab press advances the mode and the result is read back from
		// state.permissionMode (ADR 188, 194) — both needs are declared above.
		PermissionModeChange: &fleet.PermissionModeChangeSupport{Live: true, Via: fleet.PermissionModeChangeViaKeys},
		DeadlineMs:           d.deadline.Milliseconds(),
		// #185: the optional external delivery modules enabled here and how
		// each is wired; absent when none is.
		DeliveryModules: d.moduleStatuses(),
		// muster #336: the security-session context of this service and of the
		// multiplexer server; nil off macOS.
		ServerContext: d.reportServerContext(),
		// A local driver is describing itself, so this is observed by
		// definition — there is no network between the claim and its
		// subject.
		Source: fleet.CapabilitiesObserved,
	}
}

// Counters implements driver.CounterReporter. See counters.go's doc comment
// for this driver's own registry; #47's trust-seed counts (see
// internal/trustseed) are merged in under their own names when that feature
// is configured, rather than exposed through a second driver — one map, one
// reader, and the two registries' names do not collide because trustseed's
// are all prefixed "trust_seed.".
func (d *Driver) Counters() map[string]int64 {
	out := d.counters.Snapshot()
	for k, v := range d.trustSeed.Counters() {
		out[k] = v
	}
	for k, v := range d.accounts.Counters() {
		out[k] = v
	}
	return out
}

// WithRemoteControlInputGate turns #272's gate on or off: with it on, `input`
// refuses the runtime's /rc and /remote-control commands unless the caller
// holds the remote-control grant (or relays a human, the human-relay grant),
// so the grant means what it says. Off keeps the behaviour from before #272,
// where anyone holding send could turn remote control on by typing the command.
//
// #272 shipped it off for ONE release so a client still typing the command
// through `input` had time to move to POST …/remote-control; #275 flipped the
// service's default to on after that notice period, and an operator who must
// keep the old behaviour sets gateRemoteControlInput to false. The driver does
// not choose: a Driver built without this option has the gate off, and the
// composition root (cmd/muster) passes what the operator's setting resolves to.
func WithRemoteControlInputGate(on bool) Option {
	return func(d *Driver) { d.gateRemoteControlInput = on }
}

// bounded applies this driver's declared deadline, or the caller's if the
// caller's is shorter (§4.4: "a req may supply a shorter deadline; never
// a longer one").
func (d *Driver) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	own := d.now().Add(d.deadline)
	if dl, ok := ctx.Deadline(); ok && dl.Before(own) {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, own)
}

// managedSessionOption is the tmux user option Create sets on every session
// this driver starts (muster #236). reapDeadRows reads it back through
// enumerate's format string to tell a session this service created from one
// it merely happens to see on a shared multiplexer server — see Create's own
// comment on that sharing. A user option is scoped by name alone; any value
// this driver picks is safe as long as nothing else on the box sets the same
// name for an unrelated purpose, which a "colab-" prefix makes unlikely.
const managedSessionOption = "@colab-managed"

// paneRow is one session's metadata as returned by the batched enumeration.
type paneRow struct {
	// session is the session's ADDRESS: its fixed id (muster #873), or the
	// multiplexer's name for it when its id is its name. parseRows reads the
	// name; resolveIDs turns it into the address, before anyone else sees the
	// row. Everything kept by id is keyed by it.
	session string
	// name is the multiplexer's name for a session with a fixed id, and empty
	// for one whose id is its name. Read it through muxName.
	name string
	// optionID is the fixed id the session itself carries (sessionIDOption).
	optionID string
	// needsIDOption is set when the session is to be given that copy, and
	// idConflict says why its two copies are not believed.
	needsIDOption bool
	idConflict    string
	paneID        string
	cwd           string
	pid           int
	created       time.Time
	// sessionID is the multiplexer's own id for the session ("$3"), or "" when
	// the listing gave none. No other session has it while its server runs.
	sessionID string
	dead      bool
	// deadStatus is the pane's own process exit status (muster #235).
	// Meaningful only when dead is true — the runtime reports an empty/zero
	// value for a live pane, which parses indistinguishably from a real
	// status of 0, but nothing reads this field without checking dead first.
	deadStatus int
	// title is the process's self-declared title, NOT its executable name
	// — see FINDINGS 3. Carried as a version hint; never used to decide
	// what a session is.
	title string
	// managed is true only for a session this driver's own Create set
	// managedSessionOption on (muster #236). reapDeadRows reads this,
	// not dead alone, before acting — a pane can be dead AND belong to a
	// session this driver never started, one it shares its multiplexer
	// server with (Create's own comment on that sharing).
	managed bool
	// launchRC is what Create recorded about whether it put the remote-control
	// flag on the command line: "1", "0", or "" when unknown (launchRemoteControlOption).
	launchRC string
	// credential is the name of the credential Create started the session with
	// (credentialOption, muster #490), or "" when none was recorded: a session
	// this driver did not start, one started before the option existed, one
	// started with none of its own, or one whose option could not be set. Every
	// reader takes the empty value as credentialDefault (rowCredential).
	credential string
	// account is the id of the account folder Create started the session on
	// (accountOption, muster #792), or "" for none or when none was recorded.
	account string
	// activity and sig are the pane's last-output second and the fingerprint made
	// of it (capturereuse.go, #449). Zero and empty unless the listing asked for
	// them and the multiplexer answered: reuse never applies to a pane without.
	activity int64
	sig      string
}

// muxName is what the multiplexer calls the session: what a command targets, and
// what the agent in it was started as or renamed to.
func (r paneRow) muxName() string {
	if r.name != "" {
		return r.name
	}
	return r.session
}

// paneSelect says which of the listed panes a pass reads the screen of. A nil
// one reads them all. The listing itself is always the whole fleet: identity
// checks and dead-pane handling read every row, so selecting narrows the screen
// captures and nothing else (muster #727, #729).
type paneSelect func(paneRow) bool

func (s paneSelect) selects(r paneRow) bool { return s == nil || s(r) }

// noPane selects nothing: a listing that runs no capture.
func noPane(paneRow) bool { return false }

// onlySession selects the one session's pane.
func onlySession(id string) paneSelect { return func(r paneRow) bool { return r.session == id } }

// selectRows returns the rows want selects, in listing order.
func selectRows(rows []paneRow, want paneSelect) []paneRow {
	if want == nil {
		return rows
	}
	var out []paneRow
	for _, r := range rows {
		if want(r) {
			out = append(out, r)
		}
	}
	return out
}

// enumerateRows is the listing for a caller whose answer is the rows: one
// metadata listing and no screen capture at all (muster #727).
//
// The def argument of this and of the three below is the reason the pass is
// recorded under when the context carries none (driver.PassReason, #730).
func (d *Driver) enumerateRows(ctx context.Context, def driver.PassReason) ([]paneRow, error) {
	rows, _, err := d.enumerateWith(ctx, def, noPane, false)
	return rows, err
}

// enumerateRowsOf is enumerateRows for a caller that asked about one session, or
// acts on one: it is answered while the default server cannot be listed, as long
// as the service's own server listed that session (foundDespiteUnread).
func (d *Driver) enumerateRowsOf(ctx context.Context, def driver.PassReason, id string) ([]paneRow, error) {
	rows, err := d.enumerateRows(ctx, def)
	return rows, foundDespiteUnread(rows, id, err)
}

// enumerateScreens is a pass for a caller that classifies from the captures: the
// listing, then one batched screen capture per chunk, delimited by a per-call
// nonce. A chunk whose invocation was killed at its slice and left panes unread
// has those panes re-read in smaller chunks, down to one pane, under a bounded
// share of the call's budget (recoverUnreadPanes, muster#428), instead of reading
// every unread pane as a driver malfunction from that one answer.
//
// Every pane, so only a reader of the whole fleet wants it. A call that acts on
// one session takes enumerateScreenOf (muster #767).
func (d *Driver) enumerateScreens(ctx context.Context, def driver.PassReason) ([]paneRow, map[string]paneCapture, error) {
	return d.enumerateWith(ctx, def, nil, false)
}

// enumerateScreenOf is enumerateScreens for a caller that asked about one
// session, or acts on one: every row, and the screen of that session's pane only
// (muster #729, #767).
func (d *Driver) enumerateScreenOf(ctx context.Context, def driver.PassReason, id string) ([]paneRow, map[string]paneCapture, error) {
	rows, caps, err := d.enumerateWith(ctx, def, onlySession(id), false)
	return rows, caps, foundDespiteUnread(rows, id, err)
}

// enumerateScreensReusing is the pass for the periodic read (List): a selected
// pane whose activity fingerprint has not moved since its last capture is served
// from that capture instead of being read again (capturereuse.go, muster #449).
// With reuse off it reads every selected pane. A verb that acts on a screen must
// not call this one.
func (d *Driver) enumerateScreensReusing(ctx context.Context, def driver.PassReason, want paneSelect) ([]paneRow, map[string]paneCapture, error) {
	return d.enumerateWith(ctx, def, want, true)
}

// The two figures a pass is recorded under (muster #730): every pass under
// loopPass, and again under loopPassReason filed by who asked, so the second's
// rows add up to the first.
const (
	loopPass       = "tmux.enumerate" // #555
	loopPassReason = "tmux.pass"
)

// enumerateWith is the body of all four, and the one place a pass is counted.
// want selects the panes whose screens are read; reuseIdle lets a pane that has
// produced no output keep its last capture.
func (d *Driver) enumerateWith(ctx context.Context, def driver.PassReason, want paneSelect, reuseIdle bool) (rows []paneRow, caps map[string]paneCapture, err error) {
	start := time.Now()
	captured := 0
	defer func() {
		took := time.Since(start)
		d.metrics.ObservePanes(telemetry.KindLoop, loopPass, "", took, err != nil, captured)
		d.metrics.ObservePanes(telemetry.KindLoop, loopPassReason,
			string(driver.PassReasonOf(ctx, def)), took, err != nil, captured)
	}()
	// muster #871: every pane pass remembers what each name held before the
	// listing, and after it carries the memory of a run the listing now shows
	// under another name. An outside rename is the case: the pane and start
	// time are unchanged, only the name moved, and without this the old name
	// would keep the run in d.observed and answer `dead` for it.
	noted := d.noteNamesForMove()
	defer func() {
		if len(rows) > 0 {
			d.moveMovedNames(noted, rows)
		}
	}()
	// muster #873: names become addresses here, before anyone reads a row. The
	// captures are picked by address, so a fixed id's pane is asked for by the
	// name the multiplexer holds it under.
	seq := d.idSeq()
	want = d.selectByName(want)
	defer func() {
		if err == nil || isDefaultUnread(err) {
			d.resolveIDs(ctx, rows, idPass{adopt: true, complete: err == nil, seq: seq})
		}
	}()
	if d.server == "" {
		return d.enumerateServer(ctx, want, reuseIdle, &captured)
	}
	// muster #545: the named server first, then the default server while it
	// still holds sessions from before the move. A server with no session is a
	// complete answer (a machine with none is an empty machine), so the default
	// server is read until it answers that once, and never again.
	rows, caps, err = d.enumerateServer(withServerTag(ctx, tagNamed), want, reuseIdle, &captured)
	if err != nil {
		return nil, nil, err
	}
	if d.def.drained.Load() {
		return rows, caps, nil
	}
	if skipsDefaultRead(ctx) {
		return rows, caps, &defaultUnreadError{errDefaultNotReadAgain}
	}
	drows, dcaps, derr := d.enumerateServer(withServerTag(ctx, tagDefault), want, reuseIdle, &captured)
	if derr != nil {
		// muster #857: the service's own sessions were read, and are returned.
		// The default server's are unknown, so nothing about it is settled
		// here: not drained, and its names stay as last seen.
		return rows, caps, &defaultUnreadError{derr}
	}
	if len(drows) == 0 {
		d.def.drained.Store(true)
		d.def.setNames(nil)
		return rows, caps, nil
	}
	names := make(map[string]bool, len(drows))
	for _, r := range drows {
		names[r.muxName()] = true
	}
	d.def.setNames(names)
	if len(rows) == 0 {
		return drows, dcaps, nil
	}
	rows = append(rows[:len(rows):len(rows)], drows...)
	merged := make(map[string]paneCapture, len(caps)+len(dcaps))
	for k, v := range caps {
		merged[k] = v
	}
	for k, v := range dcaps {
		merged[k] = v
	}
	return rows, merged, nil
}

// notedRun is what moveMovedNames needs to recognise a remembered run after a
// listing: the pane and start time that identify it, and the `at` that tells
// whether the memory has moved on since the note was taken.
type notedRun struct {
	pane    string
	created time.Time
	at      time.Time
}

// noteNamesForMove takes the note enumerateWith moves memory against, under
// d.mu, before its listing. Only runs a screen read has seen are noted: a
// sighting alone has no pane (observation.pane's own comment), so it cannot be
// matched to a listed row.
func (d *Driver) noteNamesForMove() map[string]notedRun {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.observed) == 0 {
		return nil
	}
	noted := make(map[string]notedRun, len(d.observed))
	for name, o := range d.observed {
		if o.pane == "" {
			continue
		}
		noted[name] = notedRun{pane: o.pane, created: o.created, at: o.at}
	}
	return noted
}

// moveMovedNames carries a remembered run's memory to the name a listing now
// shows it under (muster #871). For each noted name the listing does NOT show,
// whose run (same pane and start time) IS shown under another name, the memory
// moves to that name and the old key is dropped — so a former name answers "no
// such session" rather than `dead`.
//
// It moves rather than deletes, exactly as reassertNames does for a name it puts
// back: deleting would reset the run's `since`. It acts only when the memory is
// unchanged since the note (same run and same `at`), so a listing that began
// before the driver's own rename cannot undo the rename's own move.
func (d *Driver) moveMovedNames(noted map[string]notedRun, rows []paneRow) {
	if len(noted) == 0 {
		return
	}
	listed := make(map[paneCreated]string, len(rows))
	shown := make(map[string]bool, len(rows))
	for _, r := range rows {
		shown[r.session] = true
		listed[paneCreatedOf(r.paneID, r.created)] = r.session
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for old, nr := range noted {
		if shown[old] {
			continue // the runtime still calls this run by the noted name
		}
		to, ok := listed[paneCreatedOf(nr.pane, nr.created)]
		if !ok || to == old {
			continue // the run is not in this listing
		}
		cur, ok := d.observed[old]
		if !ok || !cur.created.Equal(nr.created) || !cur.at.Equal(nr.at) {
			continue // the memory changed since the note; not this read's to move
		}
		if prior, ok := d.observed[to]; ok && prior.created.Equal(cur.created) {
			// The new name already holds this run; only the stale key is left.
			delete(d.observed, old)
			continue
		}
		d.observed[to] = cur
		delete(d.observed, old)
	}
}

// activePaneOnly restricts a listing to the active pane of the active window:
// one row per session. A session with several windows is still one session.
const activePaneOnly = "#{&&:#{pane_active},#{window_active}}"

// rowFormat is the format of one listed row, which parseRows reads: the fields
// joined by sep, the row closed by end.
func (d *Driver) rowFormat(sep, end string) string {
	fields := []string{
		"#{session_name}", "#{pane_id}", "#{pane_current_path}",
		"#{pane_pid}",
		// muster #856, #863: the multiplexer's own id for the session, written
		// straight after the start time in one field. It begins with "$", which
		// no number holds, so parseRows parts them there. A kill names it
		// (killTarget).
		"#{session_created}#{session_id}",
		"#{pane_dead}",
		// muster #235: carried alongside pane_dead, in the SAME
		// invocation, rather than a second listing once a dead pane is
		// found — driver.Driver.List's constant-spawn contract holds
		// whether or not anything is dead this round.
		"#{pane_dead_status}",
		"#{pane_current_command}",
		// muster #236: the marker Create sets on every session this
		// driver starts (managedSessionOption). A pane option would not see
		// it — the option is set at the session, not the pane — but a
		// format expression follows tmux's own option inheritance
		// (session → window → pane) unless something more specific
		// overrides it, and nothing here ever sets a pane- or window-level
		// override, so this reads the session's value for every pane in it.
		"#{" + managedSessionOption + "}",
		// muster #269: whether the launch carried the remote-control flag
		// (launchRemoteControlOption) — the weakest evidence behind `off`.
		"#{" + launchRemoteControlOption + "}",
		// muster #490: the credential the session was started with
		// (credentialOption), read where the session is rather than from a record
		// this service keeps, so it is as durable as the session, follows a
		// rename, and cannot be lost to a read that rewrites the record file.
		"#{" + credentialOption + "}",
		// muster #792: the account folder the session was started on
		// (accountOption), so the account list counts it without asking anything
		// else.
		"#{" + accountOption + "}",
		// muster #873: the session's fixed id, when it has one.
		"#{" + sessionIDOption + "}",
	}
	// muster #449: the activity fingerprint, asked for only by a driver that will
	// use it, so every other listing is the one it always was.
	if d.reuse != nil {
		fields = append(fields, captureReuseFormat...)
	}
	return strings.Join(fields, sep) + end
}

// enumerateServer is enumerateWith for one server: the one the context is
// tagged for, or the only one there is.
// The screens it reads from the multiplexer are added to captured.
func (d *Driver) enumerateServer(ctx context.Context, want paneSelect, reuseIdle bool, captured *int) ([]paneRow, map[string]paneCapture, error) {
	nonce := d.nonce()
	sep := nonce + "F"
	mark := nonce + "P"
	// muster #830: each row ends in a mark of its own, not in the line break the
	// multiplexer prints after it. A session option and a working directory are
	// printed as they are, line breaks and all.
	end := nonce + "R"

	args := []string{"list-panes", "-a", "-f", activePaneOnly, "-F", d.rowFormat(sep, end)}

	// The listing must happen before the captures can be named, so this is
	// two subprocesses on a cold call and one thereafter... except it need
	// not be: the capture targets can be expressed as the same filter, so
	// a first cheap listing tells us the pane ids and the second call does
	// everything. Measured, the listing alone is ~8ms and the combined
	// call ~18ms; two calls total ~26ms for 22 sessions, still O(1) in
	// session count and still 4x cheaper than the per-session loop.
	//
	// Timed (muster#156) because a capture failure line that cannot say
	// how much of the call's budget the LISTING already spent cannot tell "the
	// capture was slow" from "the capture inherited almost nothing".
	listStart := time.Now()
	// The driver's clock at the moment the listing was asked for: the time the
	// activity fingerprint below is as of (capturereuse.go, #449).
	listedAt := d.now()
	// muster #857: the default server's listing gets at most half of what is
	// left of the call, so one that does not answer leaves the rest for the
	// service's own sessions.
	listCtx, cancel := defaultReadContext(ctx)
	defer cancel()
	out, err := d.run(listCtx, d.bin, args...)
	listWall := time.Since(listStart)
	if err != nil {
		// muster#157: a machine whose multiplexer has no server is a
		// machine with zero sessions — the normal resting state once its last
		// session closes — and that is a complete answer, not a failed one.
		// Reporting it unreachable turned every fleet-scope read incomplete
		// for as long as the machine stayed idle. Only the multiplexer's own
		// no-server messages qualify (see noServerRunning); anything else —
		// a missing binary, a socket it may not open, a deadline kill (a
		// killed process printed no such message) — is still a read that
		// did not happen. Deliberately no ctx.Err() guard: whether the
		// deadline has passed says nothing about what the multiplexer
		// already answered, and coupling the verdict to the clock would make
		// it depend on when it was asked rather than on what was said.
		if noSessionsListed(err) {
			d.reuse.emptied(serverTagOf(ctx))
			return nil, map[string]paneCapture{}, nil
		}
		return nil, nil, fmt.Errorf("enumerate: listing sessions: %w", err)
	}
	d.noteSlowInvocation("listing", listWall, 0)
	rows, err := parseRows(string(out), sep, end)
	if err != nil {
		return nil, nil, err
	}
	// muster #617: the scratch sessions this driver starts for subscription
	// sign-in are not sessions. They are dropped here, right after the parse
	// and before any capture, cache or event, so no reader ever sees one.
	rows = dropReservedRows(rows)
	if len(rows) == 0 {
		d.reuse.emptied(serverTagOf(ctx))
		return nil, map[string]paneCapture{}, nil
	}
	if serverTagOf(ctx) == tagDefault {
		// A pane id belongs to one server: qualify this one's before anything
		// else keeps it (server.go).
		for i := range rows {
			rows[i].paneID = qualifyDefaultPane(rows[i].paneID)
		}
	}

	// One invocation per CHUNK, N captures per chunk, nonce-delimited.
	//
	// The marker carries each pane's INDEX, never its pane id, and that is
	// not a stylistic choice. display-message passes its argument through
	// strftime before printing it, so any "%" in the marker is consumed as
	// a (usually invalid) conversion specifier and silently vanishes —
	// and every pane identifier on this substrate begins with "%". A
	// marker built from a pane id therefore arrives corrupted, the
	// captures fail to associate with their sessions, and — the part that
	// makes this worth a comment rather than a fix — every session
	// classifies as "unknown" instead of erroring, because an absent
	// capture is indistinguishable from an empty one. It looks like a
	// working driver that cannot read screens.
	//
	// Chunking (muster#141) is why this is "per chunk" rather than "the
	// whole fleet, always" as an earlier version of this comment said: past
	// captureChunkMaxArgs/captureChunkMaxBytes worth of chained commands, the
	// multiplexer's OWN client-to-server channel refuses the invocation
	// outright ("command too long"), and that failure is total — nothing in
	// the batch comes back, so every session in it would misclassify as a
	// driver malfunction, not just the ones past the cap. See the constants'
	// doc comment for the measured thresholds. Each chunk is independent: a
	// wall crossed by chunk 2 does not take chunk 1's already-captured
	// screens down with it.
	//
	// Chunking bounds each invocation's SIZE; muster#156 is the other
	// wall, TIME. The whole call — listing, every chunk, and whatever the verb
	// does afterwards — shares one declared deadline (bounded), so a single
	// invocation that stalls used to spend all of it: the process was killed
	// at the call's own deadline, the chunk came back empty, and there was no
	// budget left to try again. Measured on three machines at 3 to 75 panes per
	// failure — including machines with only three or four panes, so pane count
	// is not the lever and a budget scaled by it would not have helped. So each
	// invocation now runs under a SLICE of what is left (captureSlice), never
	// more than half of it, and one empty chunk per enumeration whose slice
	// expired is retried with a fresh slice. Everything still derives from the
	// caller's context: no call runs longer than it did before.
	//
	// muster#428 refines "retried": the retry reads the UNREAD panes of that
	// chunk in smaller chunks, halving down to one pane, under half of the call's
	// remaining budget (recoverUnreadPanes). It also fires for a chunk that came
	// back SHORT, not only empty, because a killed invocation hands back what it
	// printed before the kill.
	//
	// muster #449: with reuse on, the rows whose activity fingerprint says nothing
	// happened since their last capture are not read at all. capRows is what is
	// read (every selected row when reuse is off), and every index below is an
	// index into it; reused hands the rest back from the cache.
	capRows := selectRows(rows, want)
	var decision reuseDecision
	reusing := reuseIdle && d.reuse.enabled()
	if reusing {
		decision = d.reuse.split(rows, want, listedAt, serverTagOf(ctx))
		d.noteReuseVerdicts(decision)
		capRows = decision.capture
	}
	byIndex := make(map[string]paneCapture, len(capRows))
	chunks := chunkPaneRows(capRows)
	retryUnused := true
	for chunkIdx, chunkRows := range chunks {
		// Invocations still to run, this one included: the chunks from here
		// on, plus the retry while nobody has spent it.
		pending := len(chunks) - chunkIdx
		if retryUnused {
			pending++
		}
		// A pane can vanish in the gap between the listing above and this
		// capture — a session that ends while unobserved is ordinary churn
		// (reconcile.go treats it as exactly that), not a machine failure. The
		// multiplexer exits nonzero when ANY chained capture-pane target in this
		// one invocation is gone, and an earlier version of this call treated
		// that as fatal for the whole batch — discarding the screens of every
		// OTHER session in the same call, on a machine with any churn at all
		// (see #29).
		//
		// The err here is deliberately not returned. Go's Cmd.Output still hands
		// back whatever the process wrote to stdout before the failing
		// sub-command, and the association loop below already tolerates one
		// pane's capture going missing — an absent entry in byIndex classifies
		// that session "unknown" rather than aborting (see the
		// marker-corruption comment above). So a nonzero exit here is folded
		// into the same tolerance: keep whatever this invocation produced, and
		// let the caller count what is missing rather than throwing all of it
		// away. That tolerance is now per-chunk rather than fleet-wide, which
		// is strictly better: a #141-style wall in one chunk no longer costs
		// every OTHER chunk's already-good captures.
		//
		// The error is still not RETURNED — that contract is unchanged — but
		// muster#141 was invisible in the log for its entire life: the
		// only reason it was ever noticed is that dozens of sessions' state
		// timestamps stopped moving, and the only reason it was ever
		// confirmed to have RECOVERED is the same timestamps starting to
		// move again. Nothing in this driver's own log said a machine-wide
		// capture outage started, worsened, or ended. So a chunk that comes
		// back with nothing parseable at all — for a nonzero request — is
		// logged once, here, at the point where the information still
		// exists to say WHY: an exit error is the multiplexer explaining
		// itself, and its absence with equally empty output points at the
		// marker-corruption failure mode instead. Best-effort only; a
		// logging call that itself panics or blocks must never be how a
		// caller learns this driver is unavailable.
		//
		// muster#156 widened that line: it now carries the invocation's
		// wall time against the slice it was given, how much of the call's
		// budget was left, and how long the listing took. Without those, "the
		// multiplexer was slow" and "the budget was too small" cannot be told
		// apart, and that was the one question the first round of failures
		// could not answer. The #141 prefix is kept word for word so an
		// existing search of the log still finds these lines.
		chunkCaptures, att := d.captureChunk(ctx, chunkRows, mark, pending)
		// muster#428: an invocation killed at its OWN slice leaves panes unread,
		// either all of the chunk or only part of it (a killed invocation hands
		// back what it printed first). Read the unread ones again in smaller
		// chunks. Once per enumeration: a stall across the whole server must not
		// spend the deadline chunk by chunk.
		if retryUnused && att.cause == captureSliceExpired {
			if unread := unreadRows(chunkRows, chunkCaptures); len(unread) > 0 {
				retryUnused = false
				d.recoverUnreadPanes(ctx, chunkCaptures, chunkRows, unread, att, mark,
					chunkIdx, len(chunks), listWall)
				for k, v := range chunkCaptures {
					byIndex[k] = v
				}
				continue
			}
		}
		if len(chunkCaptures) == 0 && len(chunkRows) > 0 {
			if att.cause == captureCallerCancelled {
				// muster#546: nobody is waiting for this answer and no pane was
				// unreadable — the caller's own context was cancelled (a client
				// disconnected, a subscription closed) mid-invocation. Reporting
				// it in the failure's words ("returned nothing parseable … will
				// classify as a driver malfunction") read as a fault of the
				// machine and was investigated as one; it is counted apart from
				// chunk_failed and retry_failed for the same reason. What is
				// left is a line that says what actually happened, and a count a
				// rate can read. The panes are not cached (capturereuse.remember
				// drops a read pane it got no capture for), so the next listing
				// reads them fresh.
				d.counters.incr(counterCaptureAbandoned)
				log.Printf("tmux: batched capture abandoned for %d pane(s) "+
					"(chunk %d/%d of this enumeration) — the caller went away before it "+
					"could be read, so those sessions are left unread, not counted as a "+
					"capture failure; wall %v of %v slice (cause: %s)",
					len(chunkRows), chunkIdx+1, len(chunks),
					roundMs(att.wall), roundMs(att.slice), att.cause)
			} else {
				detail := fmt.Sprintf("wall %v of %v slice (call budget left %v, listing took %v); "+
					"cause: %s; exit error: %v",
					roundMs(att.wall), roundMs(att.slice), roundMs(att.remaining), roundMs(listWall),
					att.cause, att.err)
				// A slice expiry reaches here only once the one recovery pass
				// above has been spent. Anything else is not worth asking again:
				// if the caller has gone away or the call's budget is used up,
				// nobody is waiting for the answer, and a multiplexer exit is its
				// own answer.
				retryNote := "not attempted (" + att.cause + " is not a slice expiry)"
				if att.cause == captureSliceExpired {
					retryNote = "not attempted (this enumeration's one retry is already spent)"
				}
				d.counters.incr(counterCaptureChunkFailed)
				log.Printf("tmux: batched capture returned nothing parseable for %d pane(s) "+
					"(chunk %d/%d of this enumeration) — every session in this chunk will "+
					"classify as a driver malfunction, not as an observation; %s; retry: %s",
					len(chunkRows), chunkIdx+1, len(chunks), detail, retryNote)
			}
		} else if att.err == nil {
			d.noteSlowInvocation(fmt.Sprintf("capture chunk %d/%d", chunkIdx+1, len(chunks)),
				att.wall, len(chunkRows))
		}
		for k, v := range chunkCaptures {
			byIndex[k] = v
		}
	}
	captures := make(map[string]paneCapture, len(rows))
	for i, r := range capRows {
		if c, ok := byIndex[strconv.Itoa(i)]; ok {
			captures[r.paneID] = c
			*captured++
		}
	}
	if reusing {
		// The reused screens are part of this answer whatever the self-check finds:
		// a pane left out would classify as a driver malfunction.
		for id, c := range decision.reused {
			captures[id] = c
		}
		d.counters.add(counterCaptureReused, int64(len(decision.reused)))
		d.suspectReuseMisses(decision.verify, captures)
		d.reuse.remember(rows, capRows, captures, listedAt, serverTagOf(ctx))
	}
	return rows, captures, nil
}

// captureRecoveryMaxInvocations caps the invocations one recovery pass may
// start. Isolating a single stuck pane among 64 costs about 12 (two per level,
// six levels), so 16 finishes that and still stops a pass whose every piece
// stalls, which the pass's time share would also end, a little later
// (muster#428). Each invocation is one process against a multiplexer that is
// already slow, so this is the number to lower if the spawn count matters more
// than the panes it saves.
const captureRecoveryMaxInvocations = 16

// unreadRows returns the rows of chunk that have no capture, in chunk order.
func unreadRows(chunk []indexedPaneRow, got map[string]paneCapture) []indexedPaneRow {
	var out []indexedPaneRow
	for _, r := range chunk {
		if _, ok := got[strconv.Itoa(r.index)]; !ok {
			out = append(out, r)
		}
	}
	return out
}

// halveRows splits rows into two halves, or returns it whole when there is
// nothing left to split. A lone pane is asked for again as it is: that is the
// same-size retry the single-pane machines of muster#156 depend on.
func halveRows(rows []indexedPaneRow) [][]indexedPaneRow {
	if len(rows) <= 1 {
		return [][]indexedPaneRow{rows}
	}
	mid := len(rows) / 2
	return [][]indexedPaneRow{rows[:mid], rows[mid:]}
}

// recoveryPass is what recoverUnreadPanes reports about itself.
type recoveryPass struct {
	recovered   int           // panes read by the pass
	invocations int           // multiplexer invocations the pass started
	wall        time.Duration // the pass's wall time, measured on the real clock
	last        captureAttempt
	// stopped says why the pass ended with panes still unread: empty when the
	// pieces left over simply failed for a reason asking again does not change.
	stopped string
	// callerGone is set when the caller's own context was cancelled while the
	// pass ran, leaving panes unread for that reason and not for a failure of
	// the multiplexer (muster#546). Only then is what the pass left unread an
	// abandonment rather than a capture failure.
	callerGone bool
}

// recoverUnreadPanes re-reads the unread panes of one chunk in smaller chunks,
// halving down to one pane, and adds what it reads to into (muster#428).
// first is the attempt that left them unread.
//
// The budget is the part that needs care, because the invocation that failed
// is already a slice gone and the verb still has its own work to do:
//
//   - The whole pass runs under ONE child context holding at most half of what
//     the call has left when the pass starts. The other half stays with the
//     verb and with the chunks still to come.
//   - Each piece gets captureSlice of what is left in the pass, as every
//     invocation does, so it never holds more than half of that either. A
//     smaller piece therefore gets a smaller slice, which is fair: a healthy
//     capture takes tens of milliseconds.
//   - A piece is queued first-in first-out, so the halves that read cleanly are
//     read before a stuck one is split further.
//   - A piece ends the splitting of its own panes unless it expired its slice:
//     a multiplexer exit (a pane that vanished) is an answer, and asking again
//     returns the same one.
//   - captureRecoveryMaxInvocations is the backstop on spawns.
//
// Nothing here can outlast the call's deadline: every context derives from ctx.
func (d *Driver) recoverUnreadPanes(ctx context.Context, into map[string]paneCapture,
	chunk, unread []indexedPaneRow, first captureAttempt, mark string,
	chunkIdx, chunkCount int, listWall time.Duration) {

	pass := d.runRecovery(ctx, into, unread, mark)

	whole := len(unread) == len(chunk)
	stillUnread := len(unread) - pass.recovered

	if stillUnread > 0 && pass.callerGone {
		// muster#546: the caller's context was cancelled while this recovery
		// pass ran (a client disconnected, a subscription closed). Whatever the
		// pass managed to read is already in `into` and is kept; the panes it
		// did not reach are left unread for the next read. None of this is a
		// capture failure — the same rule the abandoned-chunk branch in
		// enumerateWith applies. Counting it as chunk_failed / retry_failed
		// would put a machine that is merely answering a caller who left on
		// record as one that cannot capture.
		d.counters.incr(counterCaptureAbandoned)
		log.Printf("tmux: batched capture abandoned mid-recovery for %d of %d pane(s) "+
			"(chunk %d/%d of this enumeration) — the caller went away before they could be "+
			"read, so those sessions are left unread, not counted as a capture failure",
			stillUnread, len(chunk), chunkIdx+1, chunkCount)
		return
	}

	if whole {
		d.counters.incr(counterCaptureChunkFailed)
	} else {
		d.counters.incr(counterCaptureChunkPartial)
	}
	if pass.recovered > 0 {
		d.counters.incr(counterCaptureRetryRecovered)
	} else {
		d.counters.incr(counterCaptureRetryFailed)
	}

	detail := fmt.Sprintf("wall %v of %v slice (call budget left %v, listing took %v); "+
		"cause: %s; exit error: %v",
		roundMs(first.wall), roundMs(first.slice), roundMs(first.remaining), roundMs(listWall),
		first.cause, first.err)
	switch {
	case stillUnread == 0:
		what := fmt.Sprintf("empty for %d pane(s)", len(chunk))
		if !whole {
			what = fmt.Sprintf("short, %d of %d pane(s) unread", len(unread), len(chunk))
		}
		log.Printf("tmux: batched capture came back %s "+
			"(chunk %d/%d of this enumeration), %s; retry recovered %d/%d pane(s) in %v "+
			"over %d invocation(s)",
			what, chunkIdx+1, chunkCount, detail,
			pass.recovered, len(unread), roundMs(pass.wall), pass.invocations)
	case whole && pass.recovered == 0:
		log.Printf("tmux: batched capture returned nothing parseable for %d pane(s) "+
			"(chunk %d/%d of this enumeration) — every session in this chunk will "+
			"classify as a driver malfunction, not as an observation; %s; retry: %s",
			len(chunk), chunkIdx+1, chunkCount, detail, pass.failureNote())
	default:
		log.Printf("tmux: batched capture left %d of %d pane(s) unread "+
			"(chunk %d/%d of this enumeration) — those sessions will classify as a driver "+
			"malfunction, not as an observation; %s; retry recovered %d/%d pane(s): %s",
			stillUnread, len(chunk), chunkIdx+1, chunkCount, detail,
			pass.recovered, len(unread), pass.failureNote())
	}
}

// failureNote says how a recovery pass ended without reading everything.
func (p recoveryPass) failureNote() string {
	note := fmt.Sprintf("failed after %v (split into %d invocation(s); last cause: %s; exit error: %v)",
		roundMs(p.wall), p.invocations, p.last.cause, p.last.err)
	if p.stopped != "" {
		note += "; stopped: " + p.stopped
	}
	return note
}

// runRecovery is the queue behind recoverUnreadPanes.
func (d *Driver) runRecovery(ctx context.Context, into map[string]paneCapture,
	unread []indexedPaneRow, mark string) recoveryPass {

	var pass recoveryPass
	start := time.Now()
	defer func() { pass.wall = time.Since(start) }()

	remaining := d.deadline
	if dl, ok := ctx.Deadline(); ok {
		remaining = dl.Sub(d.now())
	}
	passCtx := ctx
	if remaining > 0 {
		c, cancel := context.WithDeadline(ctx, d.now().Add(remaining/2))
		defer cancel()
		passCtx = c
	}

	queue := halveRows(unread)
	for len(queue) > 0 {
		switch {
		case ctx.Err() != nil:
			pass.stopped = "the call's budget is used up or its caller is gone"
			pass.callerGone = callerWentAway(ctx)
			return pass
		case passCtx.Err() != nil:
			pass.stopped = "the recovery pass's half of the budget is used up"
			return pass
		case pass.invocations >= captureRecoveryMaxInvocations:
			pass.stopped = fmt.Sprintf("the %d-invocation cap", captureRecoveryMaxInvocations)
			return pass
		}
		piece := queue[0]
		queue = queue[1:]
		got, att := d.captureChunk(passCtx, piece, mark, len(queue)+1)
		pass.invocations++
		pass.last = att
		if att.cause == captureCallerCancelled {
			// This piece was cut short by the caller, not by the clock or the
			// multiplexer: whatever it left unread is an abandonment (#546).
			pass.callerGone = true
		}
		d.counters.incr(counterCaptureSplitInvocation)
		for k, v := range got {
			into[k] = v
			pass.recovered++
		}
		// Split again only what this piece left unread, and only when it was
		// its own slice that ran out.
		if att.cause == captureSliceExpired && len(piece) > 1 {
			if left := unreadRows(piece, got); len(left) > 0 {
				queue = append(queue, halveRows(left)...)
			}
		}
	}
	return pass
}

// Why a capture invocation came back with nothing, as far as this driver can
// tell. These are log vocabulary. Only captureSliceExpired changes behaviour:
// it is the one cause where running the invocation again can produce
// a different answer inside the same call.
const (
	// captureSliceExpired: the invocation hit its own slice while the call
	// still had budget. It was the multiplexer that was slow, not the
	// caller that gave up.
	captureSliceExpired = "slice-expired"
	// captureCallerCancelled: the caller's context was cancelled (a client
	// disconnected, a subscription closed). Nobody is waiting for the answer.
	captureCallerCancelled = "caller-cancelled"
	// captureBudgetExhausted: the call's whole declared deadline has run out.
	// Before muster#156 every stall ended in this cause, because
	// the capture ran under the call's full budget.
	captureBudgetExhausted = "call-budget-exhausted"
	// captureDefaultUnanswered: the default server gave this read no answer
	// while both contexts were still live. Either the read gate refused it and
	// started no client (muster #868), or a client was refused and nothing bears
	// the refusal out (defaultgone.go). Neither is the multiplexer's own
	// answer (muster #884).
	captureDefaultUnanswered = "default-unanswered"
	// captureMultiplexerExit: the process exited on its own with an error —
	// the multiplexer answering, not the clock.
	captureMultiplexerExit = "multiplexer-exit"
	// captureNoOutput: exited cleanly and still produced nothing
	// parseable. This is the marker-corruption shape described in enumerateServer.
	captureNoOutput = "no-output"
)

// callerWentAway reports whether ctx ended because its caller cancelled it
// (a client disconnected, a subscription closed) rather than because the call's
// own deadline ran out. The two are told apart the same way captureChunk's cause
// tells them apart: a child context is done whenever its parent is, so only a
// parent that was Cancelled — not one that DeadlineExceeded — is the caller
// leaving. muster#546: work abandoned this way is not a driver malfunction and
// is never counted or logged as one.
func callerWentAway(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.Canceled)
}

// captureAttempt is what one batched capture invocation reports about
// itself, beyond its output.
type captureAttempt struct {
	wall      time.Duration // measured on the real clock, whatever d.now says
	slice     time.Duration // the budget this invocation was given
	remaining time.Duration // the call's budget left when it started
	err       error
	cause     string // one of the capture* causes; meaningful only when output was empty
}

// captureChunk runs ONE batched display-message/capture-pane invocation for
// chunkRows under a slice of the caller's remaining budget (captureSlice),
// and reports how it went. pending is the number of invocations still to run
// in this enumeration, this one included.
//
// The slice is a child of ctx, never a replacement for it: a caller's own
// deadline or cancellation still ends the invocation at once, and nothing
// here can make a call run longer than its declared deadline (§4.4).
func (d *Driver) captureChunk(ctx context.Context, chunkRows []indexedPaneRow, mark string, pending int) (map[string]paneCapture, captureAttempt) {
	defer telemetry.Loop("tmux.capture-chunk")() // #555
	capArgs := make([]string, 0, len(chunkRows)*14)
	for j, r := range chunkRows {
		if j > 0 {
			capArgs = append(capArgs, ";")
		}
		// The shape comes from classifyCaptureArgs, which is where the -e
		// rationale lives: the composer's placeholder is distinguishable from
		// typed input only by being rendered dim, and stripping colour here
		// would discard the one signal separating "nobody typed anything"
		// from "do not overwrite me".
		// The marker names the pane explicitly (-t) because it now expands a
		// format: without a target, display-message reads the CURRENT pane,
		// not the one about to be captured (muster#169).
		capArgs = append(capArgs, "display-message", "-t", r.paneID, "-p",
			mark+strconv.Itoa(r.index)+" "+paneHeightFormat, ";")
		capArgs = append(capArgs, classifyCaptureArgs(r.paneID, d.captureLines)...)
	}

	// Measured on d.now, the same clock bounded() set the deadline with.
	remaining := d.deadline
	if dl, ok := ctx.Deadline(); ok {
		remaining = dl.Sub(d.now())
	}
	att := captureAttempt{slice: captureSlice(remaining, pending), remaining: remaining}

	runCtx := ctx
	if att.slice > 0 {
		c, cancel := context.WithDeadline(ctx, d.now().Add(att.slice))
		defer cancel()
		runCtx = c
	}
	start := time.Now()
	out, err := d.run(runCtx, d.bin, capArgs...)
	att.wall = time.Since(start)
	att.err = err

	// The order matters. A child context is done whenever its parent is, so
	// the parent is checked first: only a child that expired under a parent
	// still live counts as this invocation's own slice running out.
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		att.cause = captureCallerCancelled
	case ctx.Err() != nil:
		att.cause = captureBudgetExhausted
	case runCtx.Err() != nil:
		att.cause = captureSliceExpired
	case isDefaultUnanswered(err) || isDefaultUnread(err):
		att.cause = captureDefaultUnanswered
	case err != nil:
		att.cause = captureMultiplexerExit
	default:
		att.cause = captureNoOutput
	}
	got := splitCaptures(string(out), mark)
	if err != nil {
		markLastCut(got, string(out), mark)
	}
	return got, att
}

// markLastCut marks the capture printed last in out. An invocation that was
// killed or exited with an error stops wherever it was, and every capture before
// the last one is followed by the next one's marker, so it is whole.
func markLastCut(got map[string]paneCapture, out, mark string) {
	i := strings.LastIndex(out, mark)
	if i < 0 {
		return
	}
	header, _, ok := strings.Cut(out[i+len(mark):], "\n")
	fields := strings.Fields(header)
	if !ok || len(fields) == 0 {
		return
	}
	if c, ok := got[fields[0]]; ok {
		c.cut = true
		got[fields[0]] = c
	}
}

// captureSlice is the budget ONE capture invocation may spend, given the
// call's remaining budget and the invocations still to run (this one
// included). One extra share is always held back, for the verb's own work
// after the enumeration (Send's paste and submit, Discard's clear loop). So
// no invocation ever gets more than half of what is left, and one stalled
// invocation can no longer take the whole call's deadline with it
// (muster#156).
//
// At the default 30 s with one chunk and the retry unspent, the first
// attempt gets 10 s. A healthy batched capture takes tens of milliseconds, so
// 10 s is still hundreds of times its normal cost. Any invocation that
// succeeds but runs slow enough to matter shows up in the log first (see
// noteSlowInvocation). This function is where to tune the slice if the log
// ever shows healthy captures getting killed.
func captureSlice(remaining time.Duration, pending int) time.Duration {
	if remaining <= 0 {
		return 0
	}
	if pending < 1 {
		pending = 1
	}
	return remaining / time.Duration(pending+1)
}

// slowInvocationDivisor puts the "slow" line at 1/15 of the declared
// deadline: 2 s at the default 30 s. That is about a hundred times what a
// healthy invocation costs, and still far below any slice, so a slow success
// is logged well before it could turn into a kill.
const slowInvocationDivisor = 15

// noteSlowInvocation logs and counts one multiplexer invocation that
// succeeded but took longer than the slow line. Without this, the only wall
// times ever recorded come from failures, and failures alone cannot say how
// close healthy invocations run to the slice (muster#156).
// panes is 0 for an invocation that does not capture panes, such as the listing.
func (d *Driver) noteSlowInvocation(what string, wall time.Duration, panes int) {
	line := d.deadline / slowInvocationDivisor
	if wall <= line {
		return
	}
	d.counters.incr(counterEnumerateSlowInvocation)
	log.Printf("tmux: slow multiplexer invocation — %s took %v for %d pane(s) (slow line %v); "+
		"it succeeded, and is logged only so wall times are on record before the next failure",
		what, roundMs(wall), panes, roundMs(line))
}

func roundMs(x time.Duration) time.Duration { return x.Round(time.Millisecond) }

// indexedPaneRow pairs a paneRow with its position in the ORIGINAL rows
// slice, so a marker built while iterating one chunk still carries the
// index the caller's association loop expects — chunking must not
// renumber panes relative to the unchunked shape.
type indexedPaneRow struct {
	paneRow
	index int
}

// chunkPaneRows splits rows into groups small enough that the batched
// display-message/capture-pane invocation each group becomes never crosses
// the multiplexer's own command-length limits (muster#141; see
// captureChunkMaxArgs/captureChunkMaxBytes). A fleet under either cap comes
// back as a single chunk, preserving the one-spawn cost this file's package
// doc measured.
//
// The byte estimate here mirrors the shape captureChunk actually builds
// (display-message + its marker + capture-pane's fixed flags + the pane id)
// closely enough to budget correctly; it does not need to be exact, only
// conservative, and captureChunkMaxBytes already carries a ~2x safety
// margin over the measured wall for exactly this reason.
func chunkPaneRows(rows []paneRow) [][]indexedPaneRow {
	var chunks [][]indexedPaneRow
	var cur []indexedPaneRow
	curArgs, curBytes := 0, 0

	// Per-row argument count and a byte estimate, matching the shape built
	// in captureChunk(): [";"] "display-message" "-t" <paneID> "-p"
	// <marker+index+" #{pane_height}"> ";" "capture-pane" "-p" "-e" "-t"
	// <paneID> "-S" <lines> — 13 args for the first row in a chunk (no
	// leading ";"), 14 for every row after it. The pane id appears twice
	// since muster#169 targets the marker too.
	const fixedArgs = 13  // without the leading separator
	const fixedBytes = 80 // "display-message" "-t" "-p" " #{pane_height}" ";" "capture-pane" "-p" "-e" "-t" "-S" "-24" + separators, rounded up
	for i, r := range rows {
		rowArgs := fixedArgs
		rowBytes := fixedBytes + 2*len(r.paneID) + 12 /* room for the marker+index */
		if len(cur) > 0 {
			rowArgs++ // the leading ";"
			rowBytes += 2
		}
		if len(cur) > 0 && (curArgs+rowArgs > captureChunkMaxArgs || curBytes+rowBytes > captureChunkMaxBytes) {
			chunks = append(chunks, cur)
			cur = nil
			curArgs, curBytes = 0, 0
			rowArgs = fixedArgs // this row now starts a fresh chunk, no leading ";"
			rowBytes = fixedBytes + 2*len(r.paneID) + 12
		}
		cur = append(cur, indexedPaneRow{paneRow: r, index: i})
		curArgs += rowArgs
		curBytes += rowBytes
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

// parseRows reads the listing enumerateServer asked for: rows that each end in
// end, their fields parted by sep. A value may hold line breaks, so they part
// nothing (#830).
func parseRows(out, sep, end string) ([]paneRow, error) {
	var rows []paneRow
	lines := strings.Split(out, end)
	// Every row ends in the mark, so anything after the last one is a row cut
	// short: the answer is not all of it, and a session may be missing.
	if strings.TrimSpace(lines[len(lines)-1]) != "" {
		return nil, errors.New("parseRows: the listing was cut short")
	}
	for _, line := range lines[:len(lines)-1] {
		// The line break the multiplexer printed after the row before this one.
		line = strings.TrimLeft(line, "\r\n")
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, sep)
		// 9 fields before muster #269 added the launch option, 10 before #490
		// added the credential, 11 before #792 added the account, 12 before #873
		// added the id; accepted so a listing from a multiplexer wrapper that
		// predates any of them still parses. A driver that reuses captures
		// (#449) asks for six more after them.
		base := len(f)
		if base > 13 {
			base -= captureReuseFields
		}
		if base < 9 || base > 13 {
			return nil, fmt.Errorf("parseRows: expected 13 fields, got %d in %q", len(f), line)
		}
		launchRC, credential, account := "", "", ""
		if base >= 10 {
			launchRC = strings.TrimSpace(f[9])
		}
		if base >= 11 {
			credential = strings.TrimSpace(f[10])
		}
		if base >= 12 {
			account = strings.TrimSpace(f[11])
		}
		optionID := ""
		if base >= 13 {
			// Only a value of the form an id has is one.
			if v := strings.TrimSpace(f[12]); driver.ValidSessionID(v) {
				optionID = v
			}
		}
		var activity int64
		var sig string
		if len(f) > base {
			activity, sig = reuseFingerprint(f[base:])
		}
		pid, _ := strconv.Atoi(f[3])
		createdText, idDigits, _ := strings.Cut(f[4], "$")
		createdUnix, _ := strconv.ParseInt(createdText, 10, 64)
		sessionID := ""
		if idDigits != "" && allDigits(idDigits) {
			sessionID = "$" + idDigits
		}
		deadStatus, _ := strconv.Atoi(strings.TrimSpace(f[6]))
		rows = append(rows, paneRow{
			session:    f[0],
			paneID:     f[1],
			cwd:        f[2],
			pid:        pid,
			created:    time.Unix(createdUnix, 0),
			sessionID:  sessionID,
			dead:       f[5] == "1",
			deadStatus: deadStatus,
			title:      f[7],
			// muster #236: an option that was never set reads back as
			// the empty string, same as any other unset tmux format
			// variable — never "1" — so an unmanaged session's pane always
			// parses to false here.
			managed:    f[8] == "1",
			launchRC:   launchRC,
			credential: credential,
			account:    account,
			optionID:   optionID,
			activity:   activity,
			sig:        sig,
		})
	}
	return rows, nil
}

// splitCaptures divides one concatenated capture stream into per-pane text
// using the nonce marker emitted before each capture.
func splitCaptures(out, mark string) map[string]paneCapture {
	res := map[string]paneCapture{}
	parts := strings.Split(out, mark)
	for _, p := range parts[1:] { // parts[0] is anything before the first marker
		nl := strings.Index(p, "\n")
		if nl < 0 {
			continue
		}
		// The marker line is "<index> <pane height>" (muster#169). A
		// height that does not parse leaves 0, which reads every row as it
		// always was rather than guessing a boundary.
		header := strings.Fields(p[:nl])
		if len(header) == 0 {
			continue
		}
		c := paneCapture{text: p[nl+1:]}
		if len(header) > 1 {
			if h, err := strconv.Atoi(header[1]); err == nil && h > 0 {
				c.height = h
			}
		}
		res[header[0]] = c
	}
	return res
}

// paneCapture is one pane's classify capture and the pane's height when it was
// taken. The height is what tells the visible pane apart from the `-S -N`
// history margin above it (muster#169); 0 means unknown.
type paneCapture struct {
	text   string
	height int
	// cut marks the last capture of an invocation that failed: it may hold only
	// part of the screen. The pass that read it uses it as it always did, and it
	// is never kept for a later one (capturereuse.go, muster #877).
	cut bool
}

// screen parses the capture with its visible-pane boundary.
func (c paneCapture) screen() screen { return newScreenVisible(c.text, c.height) }

// paneHeightFormat is appended to the marker a capture is introduced by, so
// the height arrives in the same invocation as the rows it describes.
const paneHeightFormat = "#{pane_height}"

// List returns every session in one call (§3, and driver.Driver.List's
// contract). The returned Collection always carries exactly one
// SourceStatus — this machine's own — because even a single machine
// answering for itself must say who answered (§9, api-http.md §3.2).
func (d *Driver) List(ctx context.Context, req fleet.Request, filter driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	col, _, err := d.list(ctx, req, filter)
	return col, err
}

// listGap says what a listing that answered did not answer for.
type listGap struct {
	// defaultUnread: the default server could not be listed, so a session absent
	// from the answer may be on it (muster #857).
	defaultUnread bool
	// other: something else was missed too (a screen, the process table).
	other bool
}

func (g listGap) onlyDefaultUnread() bool { return g.defaultUnread && !g.other }

// list is List, saying also where its answer is incomplete: the event stream and
// the startup reconcile judge sessions gone by absence, and must not where the
// absence is a server nobody read.
func (d *Driver) list(ctx context.Context, req fleet.Request, filter driver.ListFilter) (fleet.Collection[fleet.Session], listGap, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	// muster #729: a caller that names one session pays for that session's screen
	// only. Every row is still listed; the ones not asked about are left exactly as
	// this driver last saw them (no observation, no miss, no reap).
	var want paneSelect
	if filter.ID != "" {
		want = onlySession(filter.ID)
	}
	col, gap, _, err := d.finishListing(ctx, filter, want, d.beginListing(ctx, driver.PassList, want))
	return col, gap, err
}

// listingSeed is the first half of a listing: what the records said before this
// read, and the enumeration it made. list runs both halves; ReadSession (#876)
// runs this half alone to decide whether the second is needed at all.
type listingSeed struct {
	started  time.Time
	holding  bool
	before   map[string]sessionRecord
	rows     []paneRow
	captures map[string]paneCapture
	// unread is the default server's own "could not be listed" (#857), pulled
	// out of err so a caller may still use the rows it did get.
	unread error
	// err is a failure of the listing itself: no server answered at all.
	err error
}

// beginListing loads the records as they stood before this read and enumerates
// the runtime. It reaps, sweeps and saves nothing: those are the second half's,
// and a read that can answer from what is here skips them (#876).
func (d *Driver) beginListing(ctx context.Context, def driver.PassReason, want paneSelect) listingSeed {
	s := listingSeed{started: time.Now()}
	// muster #508: read ONCE, before the records are loaded. While the startup
	// reconcile is pending this listing persists nothing (see BeginReconcile). The
	// flag only ever goes true to false, once, after the reconcile's final save, so
	// a listing that saw it false loads records written after that save, and one
	// that saw it true never writes.
	s.holding = d.reconciling.Load()

	// muster #855: the records that existed when this read BEGAN, taken
	// BEFORE the enumeration below. This is the listing's "before", and
	// noteSessionSet uses it alone to tell a record this read could have
	// seen from one a Create wrote while the read was in flight — the latter
	// must not be saved over. Nil when unconfigured; every reader downstream
	// treats a nil/empty map as "nothing asserted", the same honest default
	// every other durable record in this driver uses.
	//
	// Deliberately NOT the snapshot the rest of this listing judges against:
	// a rename that completes between this load and the enumeration's own
	// read would still be the OLD name here, which identityDrift would read
	// as drift and reassertNames would put back. priorRecords is loaded
	// again after the enumeration for exactly that reason (muster #96/#97).
	if d.store != nil {
		s.before = d.loadRecords()
	}

	s.rows, s.captures, s.err = d.enumerateScreensReusing(ctx, def, want)
	if isDefaultUnread(s.err) {
		s.unread, s.err = s.err, nil // the service's own sessions are answered below
	}
	return s
}

// finishListing is the second half of a listing: reap, records, classify,
// repair, and the answer, plus the names reassertNames put back (#871/#876).
func (d *Driver) finishListing(ctx context.Context, filter driver.ListFilter, want paneSelect, seed listingSeed) (fleet.Collection[fleet.Session], listGap, []string, error) {
	rows, captures, unread, before, holding := seed.rows, seed.captures, seed.unread, seed.before, seed.holding
	gap := listGap{defaultUnread: unread != nil}
	if seed.err != nil {
		// §5.7: a failed read is never an empty result. Report the source
		// as unreachable and let the envelope carry the failure.
		//
		// This is now genuinely "no response": a pass only returns an
		// error when the LISTING call itself failed (see enumerateServer's own
		// comment — a capture-side failure is folded into the per-session
		// "unknown" path below instead). Unreachable is the right word
		// exactly because nothing about this machine answered at all.
		// A multiplexer that answered "there is no server" did answer, and
		// the pass returns that as zero rows rather than as an error
		// (#157), so it never reaches this branch.
		src := fleet.SourceStatus{
			Machine:    d.machine,
			Status:     fleet.SourceUnreachable,
			Error:      seed.err.Error(),
			ObservedAt: d.now(),
			// The multiplexer not answering says nothing about whether the
			// ACCOUNT is refusing work — that memory is this driver's own
			// (quotaBlocks, below) and does not depend on reaching tmux at
			// all (#10). Reachability and willingness are different
			// questions; answer both, independently, even when one of them
			// just failed.
			Quotas: d.quotaBlocks(),
		}
		col, err := fleet.NewCollection([]fleet.Session{}, []fleet.SourceStatus{src})
		return col, gap, nil, err
	}

	// muster #235: reap what this SAME enumeration already found dead,
	// using the screen it already captured — never a second listing or a
	// second capture-pane call, which would cost every ordinary List an
	// extra invocation (driver.Driver.List's constant-spawn contract) to
	// cover an outcome that is rare by construction. A session whose own
	// process already exited — remain-on-exit is what leaves its pane
	// standing at all, see Create's own comment on the option — must never
	// appear in what this call returns; DrainExits (called by the service
	// right after this List) is how its captured exit reaches the history
	// record instead.
	phase := seed.started
	driver.NotePhase(ctx, "list.enumerate", phase)
	phase = time.Now()
	rows = d.reapDeadRows(ctx, rows, captures, want)
	// muster #873: a session missing its own copy of its id is given it. Once
	// per session, so an ordinary listing spawns nothing for it.
	for _, r := range rows {
		if r.needsIDOption {
			d.writeIDOption(ctx, r)
		}
	}
	// muster #857: what is swept for being absent from the listing is left while
	// the listing does not cover every server.
	if unread == nil {
		d.sweepSessionDirs(ctx, rows) // muster #345, #509, #577, #755: private directories nobody is started with
		d.sweepRecordIndexes(rows)    // muster #651: and record offset indexes
	}
	d.idem.sweep() // muster #757: and expired create keys, with their staged files
	driver.NotePhase(ctx, "list.reap", phase)
	phase = time.Now()

	// A pane can have vanished between the listing and the capture (see
	// enumerateServer's own comment and #29): that row survives — it is still a
	// real session this machine reported — but its screen was not read, and
	// captures simply has no entry for it. Count that here, once, rather
	// than at each of the sites below that read captures: this is the one
	// place that gets to decide what a miss says about the SOURCE, as
	// opposed to what it says about the one session that missed.
	missed, asked := 0, 0
	for _, r := range rows {
		if !want.selects(r) {
			continue
		}
		asked++
		if _, ok := captures[r.paneID]; !ok {
			missed++
		}
	}

	// muster #855: the records as of the END of this read, judged against
	// below. Loaded AFTER the enumeration so a rename that completed while
	// this listing was in flight is seen at its new name — judging against
	// the `before` snapshot above made that rename look like drift and had
	// reassertNames rename it back. `before` remains noteSessionSet's input
	// (it alone can tell a Create's mid-read write from a record this read
	// could have seen); this later load is
	// identityDrift/identityAssertionFor/markerFor's.
	priorRecords := before
	if d.store != nil {
		priorRecords = d.loadRecords()
	}

	drift := identityDrift(rows, priorRecords)
	driftBySession := make(map[string]nameDrift, len(drift))
	for _, nd := range drift {
		driftBySession[nd.live.session] = nd
	}
	// muster #102: a second, independent index over the same prior
	// records, for identityAssertionFor below. Not threaded through
	// identityDrift itself — that function's output also drives
	// reassertNames, and TestIdentityReassertStopsOnceContested /
	// TestReassertRefusesWhenTheNameIsTaken cover that path unchanged; this
	// keeps it that way rather than reshaping it to serve a second reader.
	assertedByRun := indexByPaneCreated(priorRecords)

	if !holding {
		d.noteSessionSet(rows, before, unread != nil)
	}
	driver.NotePhase(ctx, "list.records", phase)

	sessions := make([]fleet.Session, 0, len(rows))

	// Which sessions still need their conversation record located. Collected
	// here and resolved below, after the lock is dropped: that lookup reads a
	// filesystem, and holding the lock that guards every session's observed
	// state across a directory read would make one slow disk stall the whole
	// listing.
	type pendingConversation struct {
		index   int
		key     conversationKey
		cwd     string
		name    string
		started time.Time
		pid     int
	}
	var pending []pendingConversation
	// Sessions whose record-derived fields were served from d.records rather
	// than read (#339).
	reused := map[string]bool{}

	now := d.now()
	// Read once, outside the loop: every session in this response is answered
	// as of this one instant, and a sign-in file read once per session risks
	// two different generations of one account in one snapshot if it changes
	// mid-loop (#12, #833).
	gens := d.sessionGenerations(rows)
	// muster #301: the agent each live runtime was started with, read once
	// for the whole listing from the process table and outside the lock (it
	// is an OS query). Nil when the option is off; agentsOK false when the
	// read itself failed, which the source status below reports.
	phase = time.Now()
	agents, agentsOK := d.processAgents(ctx, rows)
	driver.NotePhase(ctx, "list.agents", phase)
	phase = time.Now()
	// muster #345, #838: nil for a row unless that session is confined. Outside
	// the lock: a run not seen before reads the multiplexer.
	confined := d.sandboxStatesFor(ctx, rows, want)
	tools := d.messagingToolsOf(rows) // muster #640; outside the lock too
	d.mu.Lock()
	for _, r := range rows {
		// #729: a pane nobody asked about was not read, which is not the same as
		// failing to read it. Nothing about it is classified or recorded.
		if !want.selects(r) {
			continue
		}
		c, captured := captures[r.paneID]
		young := now.Sub(r.created) < startingWindow
		d.noteRunLocked(r.session, r.created, r.cwd) // muster #771
		raw, digest := classifyCaptureRemembering(c, captured, !r.dead, young, d.memoryLocked(r.session), now)
		st, carried := d.stampSinceLocked(r.session, r.created, raw, now, captured)
		gen := gens[r.paneID]
		st.CredentialGeneration = gen.at
		st.CredentialGenerationSignIn = gen.signIn
		st.Sandbox = confined[r.paneID]
		st.MessagingTool = tools[r.paneID]
		// Published so a caller can quote it back on a raw key (keys.go). It
		// is already computed for the classifier's own use; empty when the
		// capture failed, which correctly leaves that session unkeyable rather
		// than keyable against a screen nobody read.
		st.ScreenDigest = digest
		// muster #97: this read agreed with a rename that did not
		// hold. Say so in the read itself, not only in the repair
		// attempted below (after the lock) — a caller reading THIS
		// response must not see it agree silently the way #97's own
		// measurement found it doing.
		if nd, ok := driftBySession[r.session]; ok {
			st.Evidence += "; " + driftSentence(nd.want, r.muxName())
		}
		digestSince := d.digestSinceLocked(r.session, digest, now)
		d.noteComposerAbsentLocked(r.session, st, c, captured, digest)
		d.recordObservationLocked(r.session, observation{
			created: r.created, cwd: r.cwd, at: now, pane: r.paneID,
			status: st.Status, statusSince: *st.Since, digest: digest,
			digestSince:   digestSince,
			sinceRestored: carried,
			prompt:        promptSightingOf(st, now),
			// #621: the screen's own read of the last turn, before the record
			// upgrade below may clear it — a turn that ended on a failure is
			// not a clean turn a block may be cleared with.
			lastTurnFailed: st.LastTurn != nil,
		}, captured, *st.Since)
		st.Stalled = d.stallVerdict(st, digest, digestSince, now) // muster #391
		if r.idConflict != "" {
			st = withIDConflict(st, r.idConflict) // muster #873
		}
		started := r.created
		s := fleet.Session{
			SessionRef: fleet.SessionRef{Machine: d.machine, ID: r.session, Name: r.muxName()},
			StartedAt:  &started,
			Runtime:    d.runtime,
			Cwd:        fleet.AbsolutePath(r.cwd),
			Attach:     d.attachHint(r.muxName()),
			State:      st,
		}
		// muster #102: the same fact the evidence sentence above
		// carries, machine-readable. Populated HERE — at response-build
		// time, from what THIS read observed — not from reassertNames'
		// repair below, which runs after this response is built and lands
		// on the caller's NEXT poll, not this one.
		s.IdentityAssertion = identityAssertionFor(r, priorRecords, assertedByRun)
		// muster #165: the marker this run's create applied, from the
		// same prior records and matched the same way — so a rename, ours or
		// a second actor's, leaves it on the session it describes.
		s.Marker = markerFor(r, priorRecords, assertedByRun)
		// #185: which delivery lane this session's input takes, when an
		// external module is enabled here. Nil for a session with no lane
		// record — absent is "not stated", never "terminal".
		s.Delivery = d.mods.laneView(r.session)
		// muster #301: the APPLIED agent, observed from the runtime's own
		// command line. Never the create record's request — that stays in
		// Pins, labelled as a request.
		observedAgent := agents[r.session]
		s.Agent = fleet.AgentId(observedAgent)
		s.Account, _ = d.runningAccount(r.account, rowCredential(r)) // muster #795
		// #84/#85/#86: this session's own create record, if one is still on
		// file — see createrecord.go. Absent means either nothing was
		// requested that this record would carry, or the record already
		// expired; pinOutcomeFor/promptDeliveryFor/runtimeSurfaceFor tell
		// those apart from their own carried/requested flags, never the
		// presence of the record itself.
		if cr, ok := d.createRecordForLocked(r.session, r.cwd); ok {
			s.Pins = pinOutcomeObserving(cr, observedAgent)
			s.PromptDelivery = promptDeliveryFor(cr)
			// #85: the runtime's own footer, already classified into st a
			// few lines up, is the corroboration a dictated identifier
			// needs before RuntimeSurface may claim Known: true (§5.7 —
			// publishing an uncorroborated identifier as a fact is #84's
			// defect in a second field). Latched, never unset: identity,
			// not liveness — a channel that later reads Failed keeps its
			// address and reports the failure through state.controlChannel,
			// which is the field for it.
			if st.ControlChannel != nil && st.ControlChannel.State == fleet.ControlChannelActive && !cr.SurfaceSeen {
				d.noteSurfaceSeenLocked(r.session)
				cr.SurfaceSeen = true
			}
			s.RuntimeSurface = runtimeSurfaceFor(cr, r.session)
		}
		if !matchesFilter(s, filter) {
			continue
		}
		if reuse, ok := d.records.get(r.session, r.created, digest, now, filter.RecordMaxAge); ok {
			// #339: this screen is the one the last real read saw, and that
			// read is younger than the bound the caller accepted. The record
			// is not opened, statted or looked up again.
			s.Conversation = reuse.conversation
			s.ResumeOutcome = reuse.resume
			s.State.Turns = reuse.turns
			s.State.Usage = reuse.usage
			reused[r.session] = true
		} else if d.conversations != nil {
			// Keyed on the pane rather than the session name, because a
			// rename changes the name and the title already written into the
			// record does not — see conversationKey.
			pending = append(pending, pendingConversation{
				index:   len(sessions),
				key:     conversationKey{pane: r.paneID, created: r.created},
				cwd:     r.cwd,
				name:    r.muxName(),
				started: r.created,
				pid:     r.pid,
			})
		}
		sessions = append(sessions, s)
	}
	obs := make(map[string]observation, len(d.observed))
	for k, v := range d.observed {
		obs[k] = v
	}
	d.mu.Unlock()
	driver.NotePhase(ctx, "list.classify", phase)
	phase = time.Now()
	if !holding {
		d.noteStatuses(obs)
	}

	// muster #97: put back every name this driver asserted and the
	// runtime no longer carries — whether the rename never reached the
	// runtime, or reached it and a second actor on the machine later undid
	// it; either way the record, not the last read, is what this driver
	// trusts. After the lock, like the conversation lookups below: each
	// repair is a real multiplexer call, and nothing here may run under the
	// lock that guards every session's observed state.
	// A name drift seen in the window is still said in the read's evidence above;
	// the repair waits for the first read after the reconcile, as it writes the
	// record store too.
	// Nor while a server is unread: the wanted name cannot be shown free there
	// (muster #857).
	var reasserted []string
	if !holding && unread == nil {
		reasserted = d.reassertNames(ctx, rows, drift)
	}
	driver.NotePhase(ctx, "list.statuses", phase)
	phase = time.Now()

	// Locate each session's record in the runtime's own store. This is the
	// only source on this path that is not the runtime describing itself
	// (conversation.go says why that matters), and it is also the only one
	// that can answer "I looked and could not tell" — which is a different
	// answer from the absent field a driver with no store leaves behind.
	// One start-time read serves every cold lookup in this listing (#593): the
	// first lookup that has to corroborate a record asks the OS about all the
	// pending sessions at once, instead of each starting its own `ps`. It is this
	// listing's alone and is dropped with it.
	pids := make([]int, 0, len(pending))
	for _, p := range pending {
		if p.pid > 0 {
			pids = append(pids, p.pid)
		}
	}
	starts := d.newListingStartTimes(pids)
	for _, p := range pending {
		conv := d.conversations.lookup(p.key, p.cwd, p.name, p.started, processGeneration{pid: p.pid},
			d.liveConversationSourceWith(ctx, p.pid, p.cwd, starts.startedAt))
		sessions[p.index].Conversation = conv
		// muster #594: a resume of this conversation keeps the relay.
		d.noteStatusLineOptIn(d.relayedDirs(p.key.pane, p.started, p.pid), conv)
		// #1020: a report saying the session has left an intent's requested
		// conversation overrides the 30-minute overlay below. Read once for
		// either intent that is still live.
		resumeRequested, hasResume := d.resumeIntentFor(p.name, p.cwd)
		convRequested, hasConv := d.conversationIntentFor(p.name, p.cwd)
		var report conversationReport
		var reported bool
		if hasResume || hasConv {
			report, reported = d.reportedConversationFor(p.key, p.cwd, p.name, p.pid)
		}
		// #72: a session whose CREATE asked to resume a conversation gets
		// that intent compared against what actually resolved, so a resume
		// silently downgraded to a fresh conversation is reported rather
		// than looking like an ordinary healthy start.
		if hasResume {
			sessions[p.index].ResumeOutcome = resumeOutcomeAfterReport(resumeRequested, conv, report, reported)
		}
		// #224: the mirror check for a create that asked to START a
		// conversation under a caller-chosen id rather than continue one.
		// Unlike ResumeOutcome this REPLACES Conversation rather than adding
		// a sibling field — conversationIntentOutcome's own doc says why: the
		// 201 already told the caller its captured id, and a plain "nobody
		// looked yet" here would be a caller-visible regression from what
		// create already reported, not a new, more honest answer.
		if hasConv {
			sessions[p.index].Conversation = conversationIntentAfterReport(convRequested, conv, report, reported)
		}
	}

	// #111: publish `turns` for every session carrying a live delivery
	// mark — independent of the quota/lastTurn gate just below, because
	// "did the agent run at all" is exactly the answer a QUIET session
	// needs most, unlike LastTurn/Quota which only ever upgrade something
	// the screen already flagged. Gated on a delivery mark existing, not on
	// anything the screen flagged: only a session this driver has actually
	// delivered into ever opens its record for this, so a fleet with
	// nothing dispatched through Send pays nothing extra here.
	starts.note(ctx)
	driver.NotePhase(ctx, "list.conversations", phase)
	phase = time.Now()
	for i := range sessions {
		if reused[sessions[i].ID] {
			continue
		}
		sessions[i].State.Turns = d.turnsFor(sessions[i].ID, string(sessions[i].Cwd), sessions[i].Conversation)
		// muster #285: unlike `turns`, not gated on a delivery mark — a session
		// nothing was dispatched into still spends.
		sessions[i].State.Usage = d.usageFor(string(sessions[i].Cwd), sessions[i].Conversation)
	}
	// muster #611: after the usage is in place, whether it was read now or
	// reused.
	for i := range sessions {
		sessions[i].ModelObserved = observedModel(sessions[i])
	}
	driver.NotePhase(ctx, "list.turns_usage", phase)
	phase = time.Now()
	d.rememberRecords(rows, sessions, reused, now)

	// muster #269: where the screen reader found no label, the runtime's own
	// record and the launch decide between active, off and "not read". Done here
	// because it needs the resolved conversation, which the row loop above does
	// not have; the footer's answer, when there is one, passes through untouched.
	rowByName := make(map[string]paneRow, len(rows))
	for _, r := range rows {
		rowByName[r.session] = r
	}
	for i := range sessions {
		if r, ok := rowByName[sessions[i].ID]; ok && !r.dead {
			sessions[i].State.ControlChannel = d.resolveControlChannel(sessions[i].State.ControlChannel, sessions[i].Conversation, r)
			d.latchSurfaceFromChannel(&sessions[i], r)
			d.foldPromptFacts(ctx, rows, r, &sessions[i].State) // muster #663
		}
	}

	// Ask the runtime's own record about whatever the screen already
	// flagged this cycle (#56) — a usage-limit notice, or a last turn the
	// screen read as failed. Only sessions the screen already flagged pay
	// for this: a quiet session's record is never opened, so a healthy
	// fleet costs nothing extra here. recordUnavailable (the zero value of
	// quotaVerdict when nothing resolves) means every downstream consumer
	// keeps its existing screen-derived fallback unchanged.
	for i := range sessions {
		switch {
		case sessions[i].State.Status == fleet.StatusQuotaBlocked:
			// What the record says about the account is settled once for the
			// whole listing, by quotaEvidence below — not by whichever
			// flagged session this loop meets first (#489).
		case sessions[i].State.LastTurn != nil:
			switch fact, verdict := d.recordFactFor(sessions[i]); verdict {
			case recordAPIError:
				sessions[i].State.LastTurn = &fleet.TurnEnd{
					Outcome:   "failed",
					Reason:    fact.reasonSentence(),
					Retryable: fact.retryable(),
				}
			case recordCleanTurn:
				// The durable record says the last turn actually
				// succeeded — the screen's "api error" match was history
				// a window scan cannot tell from the present. #56's
				// argument for Quota, arriving at LastTurn instead.
				sessions[i].State.LastTurn = nil
			}
			// recordUnavailable: keep classify.go's screen-derived
			// TurnEnd exactly as built — still the legitimate fallback
			// when no record store is configured or this session's
			// record cannot be matched.
		}
		// The control channel is orthogonal to what the session is DOING
		// (controlchannel.go's own comment says so, and this is that rule
		// again): a session can be StatusWorking with LastTurn nil and
		// still have a failed channel, so this is its own check rather
		// than another case of the switch above, which a session matching
		// both would only ever enter once.
		if ch := sessions[i].State.ControlChannel; ch != nil && ch.State == fleet.ControlChannelFailed && ch.Reason == "" {
			// Only a session already flagged Failed pays for this, and one
			// resolved from the record (#270) already carries its Reason (#69, the same "quiet session's record is never
			// opened" discipline the switch above already holds). Reason
			// stays empty — never a guess — whenever the record cannot
			// explain why: no store, no matched conversation, or no
			// matching entry.
			if fact, ok := d.controlReasonFor(sessions[i]); ok {
				channel := *ch
				channel.Reason = fact.reasonText()
				sessions[i].State.ControlChannel = &channel
			}
		}
	}

	// A usage limit belongs to a CREDENTIAL, not to the machine and not to
	// whichever pane happened to print the notice (muster #490). Which credential
	// each session runs on is a fact its create recorded; settle each
	// credential's block from the sessions on it alone.
	creds := make([]string, len(sessions))
	for i := range sessions {
		creds[i] = rowCredential(rowByName[sessions[i].ID])
	}
	// #622: forget cut-offs whose session is gone or whose id now holds a
	// different process, off the UNFILTERED rows — a caller's list filter must
	// not be able to forget a session's refusal.
	if unread == nil {
		d.pruneCutOffs(rows)
	}
	d.settleQuota(sessions, creds, now)
	driver.NotePhase(ctx, "list.recordfacts", phase)

	count := len(sessions)
	src := fleet.SourceStatus{
		Machine:    d.machine,
		Status:     fleet.SourceOK,
		Count:      &count,
		ObservedAt: now,
		// A scheduler asking "where can work run right now" reads this
		// field, not Items() — the account fact must be visible here even
		// against a filter that empties the item list entirely (#10). One
		// block per credential since #490: a machine does not have one account.
		Quotas: d.quotaBlocks(),
	}
	if missed > 0 {
		// This machine answered — every session in count is real, including
		// the ones that missed a capture — so unreachable would be a lie.
		// But it did not answer IN FULL, and §5.7's rule that absence and
		// failure are different answers applies to the source's own status
		// exactly as it does to a session's: reporting SourceOK here would
		// have this read call itself complete while N of its sessions are
		// carrying "unknown" for a reason the caller cannot see without
		// this Error string. NewCollection reads this Status and turns
		// Complete() false on its own — nothing below has to remember to.
		src.Status = fleet.SourceDegraded
		src.Error = fmt.Sprintf(
			"%d of %d sessions' screens were not captured this read "+
				"(a pane vanished between listing and capture, or the capture "+
				"invocation otherwise failed for it); each reports its own "+
				"state as unknown rather than a guess",
			missed, asked)
	}
	if !agentsOK {
		// muster #301: the process table could not be read, so no session in
		// this answer could state its agent. Absent agent is then NOT "none",
		// and a caller filtering by agent must see an incomplete read rather
		// than an empty one (§5.7).
		msg := "the process table could not be read this call, so no session " +
			"reports the agent its runtime was started with (absent here means unknown, not none)"
		if src.Error != "" {
			src.Error += "; " + msg
		} else {
			src.Error = msg
		}
		src.Status = fleet.SourceDegraded
	}
	gap.other = src.Status != fleet.SourceOK
	if unread != nil {
		// muster #857: every session here is the service's own and was read;
		// what is missing is the default server's, which may hold some.
		msg := unread.Error()
		if src.Error != "" {
			msg = src.Error + "; " + msg
		}
		src.Error, src.Status = msg, fleet.SourceDegraded
	}
	col, err := fleet.NewCollection(sessions, []fleet.SourceStatus{src})
	return col, gap, reasserted, err
}

// maxNameReasserts bounds how many times reassertNames will put an asserted
// name back after finding the runtime disagreeing with it (muster
// #97). A repair already proven not to hold twice is not attempted a third
// time — discardProvenFutile's rule (this file, the composer-clear case)
// applied to identity: an unbounded loop against a second actor on the
// machine that keeps reverting a name is a rename war, not a fix.
const maxNameReasserts = 2

// Counter names for identity repair (muster #96/#97) — see counterSet's
// own doc comment on why these are a registry entry rather than a new field.
const (
	// counterIdentityReasserted counts every time List successfully put an
	// asserted name back after finding the runtime disagreeing with it.
	counterIdentityReasserted = "identity.reasserted"
	// counterIdentityReassertFailed counts a reassert attempt whose own
	// rename-session call failed.
	counterIdentityReassertFailed = "identity.reassert_failed"
	// counterIdentityContested counts a drift entry List declined to
	// repair: the wanted name is itself live under a different session, or
	// maxNameReasserts is already spent.
	counterIdentityContested = "identity.contested"
)

// reassertNames puts back every name in drift — muster #97: a rename
// this driver recorded and the runtime no longer carries, whether because
// it never reached the runtime or reached it and was later undone by a
// second actor on the machine. Called from List, after its own
// d.mu.Unlock(): each repair is a real multiplexer call, and none of them
// may run under the lock that guards every session's observed state.
func (d *Driver) reassertNames(ctx context.Context, rows []paneRow, drift []nameDrift) []string {
	if len(drift) == 0 {
		return nil
	}
	var reasserted []string
	liveNames := make(map[string]bool, len(rows))
	for _, r := range rows {
		liveNames[r.muxName()] = true
	}
	for _, nd := range drift {
		if liveNames[nd.want] {
			// Another live session already carries the name this driver
			// wants to restore. Refuse rather than let the multiplexer
			// decide — the same rule Rename itself applies at request
			// time (§ above) — and stop trying: a name genuinely taken by
			// someone else does not become free by retrying.
			d.recordContested(nd.live.session, nd.rec)
			d.counters.incr(counterIdentityContested)
			continue
		}
		if nd.rec.Reasserts >= maxNameReasserts {
			d.counters.incr(counterIdentityContested)
			continue
		}
		if _, err := d.run(ctx, d.bin, "rename-session", "-t", "="+nd.live.muxName(), nd.want); err != nil {
			d.recordReassertAttempt(nd.live.session, nd.rec, false)
			d.counters.incr(counterIdentityReassertFailed)
			continue
		}
		d.def.renamed(nd.live.muxName(), nd.want)
		// muster #873: a fixed id does not move with the name, so nothing kept
		// by it does either.
		if nd.live.name != "" {
			d.renameID(nd.live.session, nd.want)
			d.recordReassertAttempt(nd.live.session, nd.rec, true)
			d.counters.incr(counterIdentityReasserted)
			continue
		}
		d.mu.Lock()
		if o, ok := d.observed[nd.live.session]; ok {
			d.observed[nd.want] = o
			delete(d.observed, nd.live.session)
		}
		// #622: this identity-reassert rename does not go through
		// rekeySessionState, so the cut-off has to be carried here too or a
		// renamed session would be read as one that was never refused.
		d.moveCutOffLocked(nd.live.session, nd.want)
		d.mu.Unlock()
		d.recordReassertAttempt(nd.live.session, nd.rec, true)
		d.counters.incr(counterIdentityReasserted)
		reasserted = append(reasserted, nd.want)
	}
	return reasserted
}

func matchesFilter(s fleet.Session, f driver.ListFilter) bool {
	if f.ID != "" && s.ID != f.ID {
		return false
	}
	if f.Status != "" && s.State.Status != f.Status {
		return false
	}
	if f.Agent != "" && s.Agent != f.Agent {
		return false
	}
	if f.CwdPrefix != "" && !strings.HasPrefix(string(s.Cwd), f.CwdPrefix) {
		return false
	}
	return true
}

// State reads one session. It is implemented over the same batched
// enumeration rather than a targeted query, because at these costs a whole
// fleet read is cheaper than the two subprocess spawns a targeted read
// would need, and it keeps exactly one code path deciding what a status
// means.
func (d *Driver) State(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	rows, captures, err := d.enumerateScreenOf(ctx, driver.PassState, ref.ID)
	if err != nil {
		return fleet.SessionState{}, err
	}
	for _, r := range rows {
		if r.session != ref.ID {
			continue
		}
		now := d.now()
		c, captured := captures[r.paneID]
		gen := d.sessionGenerations([]paneRow{r})[r.paneID] // before the lock: it stats files
		d.mu.Lock()
		d.noteRunLocked(r.session, r.created, r.cwd) // muster #771
		raw, digest := classifyCaptureRemembering(c, captured, !r.dead,
			now.Sub(r.created) < startingWindow, d.memoryLocked(r.session), now)
		st, carried := d.stampSinceLocked(r.session, r.created, raw, now, captured)
		st.CredentialGeneration = gen.at              // #12, #833, same as List's per-session stamp
		st.CredentialGenerationSignIn = gen.signIn    // #1017: where that stamp came from
		st.ScreenDigest = digest                      // see List's stamp of the same field
		if st.WaitingOn == fleet.WaitingUnsentInput { // #240, same as List
			st.StrandedDelivery = d.ownDeliveryLocked(r.session, r.cwd, c, captured)
		}
		digestSince := d.digestSinceLocked(r.session, digest, now)
		d.noteComposerAbsentLocked(r.session, st, c, captured, digest)
		d.recordObservationLocked(r.session, observation{
			created: r.created, cwd: r.cwd, at: now, pane: r.paneID,
			status: st.Status, statusSince: *st.Since, digest: digest,
			digestSince:    digestSince,
			sinceRestored:  carried,
			prompt:         promptSightingOf(st, now),
			lastTurnFailed: st.LastTurn != nil,
		}, captured, *st.Since)
		st.Stalled = d.stallVerdict(st, digest, digestSince, now) // muster #391
		d.mu.Unlock()
		// Same record upgrade List applies to LastTurn (#56) — State has no
		// pre-resolved Conversation to reuse (it returns a bare
		// SessionState, not a Session), so this does its own lookup; that
		// lookup memoises successes in conversationStore, so a session List
		// already resolved this cycle costs a map read here, not a rescan.
		st = d.upgradeLastTurnFromRecord(ctx, st, r.cwd, r.muxName(), r.created, r.paneID, r.pid)
		// Same record upgrade List applies to ControlChannel.Reason (#69),
		// same reason State does its own lookup rather than reusing a
		// resolved Conversation.
		st = d.upgradeControlChannelFromRecord(ctx, st, r.cwd, r.muxName(), r.created, r.paneID, r.pid)
		// muster #269: where the screen found no label, the record and the launch
		// decide — see resolveControlChannel. State does its own conversation
		// lookup for the same reason it does the two upgrades around this line.
		if !r.dead && d.conversations != nil {
			conv := d.conversations.lookup(conversationKey{pane: r.paneID, created: r.created}, r.cwd, r.muxName(), r.created,
				processGeneration{pid: r.pid}, d.liveConversationSource(ctx, r.pid, r.cwd))
			st.ControlChannel = d.resolveControlChannel(st.ControlChannel, conv, r)
		}
		// #111: same split as the two upgrades just above — List resolves
		// `turns` from its own pre-resolved Conversation, State does its own
		// lookup.
		st = d.upgradeTurnsFromRecord(ctx, st, r)
		st = d.upgradeUsageFromRecord(ctx, st, r.cwd, r.muxName(), r.created, r.paneID, r.pid) // muster #285
		st.Sandbox = d.sandboxStatesFor(ctx, rows, onlySession(r.session))[r.paneID]           // muster #345, #838
		st.MessagingTool = d.messagingToolOf(r.session, r.created)                             // muster #640
		d.foldPromptFacts(ctx, rows, r, &st)                                                   // muster #663
		if r.idConflict != "" {
			st = withIDConflict(st, r.idConflict) // muster #873
		}
		// Same rewrite List applies, generalised to a one-session read (#10)
		// — see quotaBlockedState's own comment for why a session's own
		// state must not be reported as an unqualified "starting"/"idle"/
		// "unknown" while the credential it runs on is known to be refusing
		// work. This is the read Create's own HTTP handler makes to build
		// the state it hands back in a 201 — without this, a create
		// reported nothing and the fact was swallowed until a later poll.
		return d.quotaStateFor(ctx, st, r), nil
	}
	// §5.7 applied to a singular read, and then applied a second time to its
	// own answer.
	//
	// "I looked and it is not there" is a real answer, not a failure to look
	// — that much was always right. What was wrong is that it was the ONLY
	// answer: every unfound id returned `dead`, including ids this machine
	// has never had.
	//
	// `dead` is a claim about history — it existed, and it ended. For a
	// mistyped id there is no such history, so the claim is manufactured, and
	// a caller gets told its session died when the truth is that no such
	// session was ever here. Those deserve opposite reactions.
	//
	// The driver's own memory settles it, and that memory already exists for
	// §8's `since` and §12's reconciliation.
	return d.absentAnswer(ctx, rows, ref.ID)
}

// absentAnswer is what a session-keyed read answers for an id no row carries:
// `dead` when this process remembers having seen the run (it existed and is
// gone), else `noSuchSession` — which is a plain not-found for a mistyped id,
// and keeps the conversation-id refusal for one that matches a live session's
// conversation (muster #268). State's ending and ReadSession (#876) share it,
// so the two can never disagree about what absence means.
func (d *Driver) absentAnswer(ctx context.Context, rows []paneRow, id string) (fleet.SessionState, error) {
	d.mu.Lock()
	prior, seen := d.observed[id]
	d.mu.Unlock()
	if !seen {
		return fleet.SessionState{}, d.noSuchSession(ctx, rows, id)
	}
	evidence := "session was present in the multiplexer and is no longer"
	if prior.cwd != "" {
		// Name what is gone. A caller reconciling its own records needs to
		// know WHICH session ended, and an id alone is recyclable (§5.4).
		evidence += "; last seen in " + prior.cwd
	}
	return fleet.InferredState(fleet.StatusDead, evidence, nil), nil
}

// Send delivers input to a session (§3), and refuses when delivery would
// corrupt it (§2.4).
//
// The refusal case is the reason this operation is not a boolean. If a
// human has typed into the composer and not submitted, pasting more text
// concatenates the two into one message that neither party wrote. §2.4
// names this scenario exactly ("injecting text into a prompt that already
// holds unsent input the human typed") and puts the protection in the
// contract rather than in each caller's memory of a past incident. This is
// that protection, implemented.
//
// Text is delivered via the multiplexer's paste buffer rather than as
// simulated keystrokes. Keystroke simulation would require escaping the
// caller's text against the multiplexer's key-name vocabulary, where a
// message containing something like "C-c" is a live hazard; the paste
// buffer takes bytes and interprets none of them.
func (d *Driver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	// muster #828: a change the multiplexer did not answer is `unknown`.
	return unansweredAsReceipt(d.sendAllowing(ctx, req, ref, text, opts, ""))
}

// sendAllowing is Send with one exemption from the slash-command refusal: text
// that is EXACTLY allowCmd is delivered even without the human-relay grant.
// Only this package's own verbs set it (the model and effort switches, muster
// #526, which have already checked the value against the runtime's declared
// set); the public Send passes "", so no request that arrives through `input`
// can reach it.
func (d *Driver) sendAllowing(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions, allowCmd string) (fleet.DeliveryReceipt, error) {
	// #622: the moment this send STARTS is what ends a cut-off, not the moment
	// a record later appears. A caller who deliberately sent ordinary text has
	// made an attempt at the account, so the entry that said the session is
	// still stopped is over from here — read before send, applied after, so a
	// send whose own record is not written yet still ends the entry.
	started := d.now()
	var note routeNote
	ctx = driver.WithPassReason(ctx, driver.PassSend) // #730: its state reads are the send's
	receipt, err := d.send(ctx, req, ref, text, opts, &note, allowCmd)
	// #184: every Send is counted under route.* exactly once, whichever return
	// below produced it.
	d.observeRoute(opts.Route, receipt, err)
	// #368: and logged once, naming its session, so a fallback to the built-in
	// path can be traced to the session whose send it was.
	d.logSend(ref, opts.Route, receipt, err, &note)
	// #622: only a send that counts ends the cut-off — the caller submitted
	// ordinary text and the runtime accepted it. A session command, runtime
	// syntax, or a refused/queued-and-dropped send leaves the entry standing.
	if sendEndsCutOff(text, opts.Submit, receipt.Outcome) {
		d.endCutOff(ref.ID, started)
	}
	return receipt, err
}

// send is Send's body; Send only adds the route counters and the per-send log
// line around it. note collects why the send took the path it took (#368).
func (d *Driver) send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions, note *routeNote, allowCmd string) (fleet.DeliveryReceipt, error) {
	// Terminal path v2 / D4: every composer-touching operation on this
	// session id is serialised through one lock, acquired before anything
	// else runs and released on every return from here on
	// (terminalpath2_lock.go). This runs even ahead of #53's own guard
	// below, which is deliberately about the BYTES alone and untouched —
	// the lock is about WHICH CALL gets to look at and change this
	// session's composer next, a different axis, and there is no cost to
	// acquiring it before a call that is about to refuse anyway.
	unlockComposer, lockOK := d.lockComposerOpsCtx(ctx, ref.ID)
	if !lockOK {
		return d.observeEarly(delivery.RefusedBusy, fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  composerBusyReason(""),
		}.Clearing()), nil
	}
	defer unlockComposer()

	// Review fix: sanitise ONCE, here, before anything downstream forms an
	// opinion about these bytes — including the #53 guard immediately below.
	// Every comparison and every delivery from this point on uses THIS same
	// sanitised string: the guard, paneLabelled's label, the
	// paste, confirmLandedV2/confirmSubmittedV2's comparisons, and the
	// stranded record. Sanitising a second time later (pasteBracketed still
	// does, defensively) is a no-op once this has already run.
	//
	// # Why this closes the #53 bypass
	//
	// The guard used to run on the CALLER'S text while pasteBracketed
	// sanitised a COPY of it moments later — two different strings, one
	// decision made against the wrong one. `"\v!id"` is not read as
	// runtime syntax by the guard's own trim (it does not include \v), so it
	// passed; the sanitiser then dropped the \v anyway and pasted `"!id"`,
	// which IS runtime syntax — refused nowhere. Sanitising first means the
	// guard sees exactly what will be pasted, so a control byte can no
	// longer manufacture a leading "!" that only appears after the check
	// that was supposed to catch it.
	//
	// # Why this closes the "sanitised vs unsanitised compare" gap
	//
	// composerRegionMatch, the legacy needle and transcriptTurnMatches used
	// to compare the PASTED (sanitised) text against the CALLER'S (raw)
	// text, so any payload containing a control byte could never confirm —
	// the composer and the transcript both hold the sanitised form, and
	// normalizeForMatch strips only whitespace, not control bytes. Using one
	// sanitised string everywhere removes the mismatch structurally instead
	// of teaching each comparison to sanitise its own side.
	text = sanitizeForBracketedPaste(text)

	// #53: fail closed on text this runtime reads as its own syntax rather
	// than a message, BEFORE anything else. This is a decision about the
	// BYTES, not about the moment — it must not depend on which session
	// exists, what its screen shows, or whether the substrate is reachable
	// at all, so it runs ahead of every one of those and the substrate is
	// never touched for text that was always going to be refused. See
	// inputguard.go for the pattern list and why it belongs to this driver.
	if reason, refused := refuseAsRuntimeSyntax(text, opts.HumanRelay || (allowCmd != "" && text == allowCmd)); refused {
		return d.observeEarly(delivery.Refused, fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}), nil
	}
	// #272: the remote-control commands are an exposure change, so with the
	// gate on they need the remote-control (or human-relay) grant on top of
	// send. Same bytes, same place, same reason as the guard above.
	if reason, refused := refuseRemoteControlCommand(text, d.gateRemoteControlInput, opts.HumanRelay, opts.RemoteControl); refused {
		return d.observeEarly(delivery.Refused, fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}), nil
	}

	// muster #112: ResumeIfStranded asks to finish the delivery already
	// sitting in the composer; ReplaceIfStranded asks to throw it away and
	// deliver this call's text instead. Both at once is a contradiction, not
	// an ambiguity to resolve by picking one silently — refused before
	// anything else runs, the same way #53's guard above decides on the
	// bytes alone before looking at session state.
	if opts.ResumeIfStranded && opts.ReplaceIfStranded {
		return d.observeEarly(delivery.Refused, fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "resumeIfStranded and replaceIfStranded were both set — the first asks " +
				"to finish the delivery already in the composer, the second asks to " +
				"discard it and deliver this text instead; set at most one",
		}), nil
	}

	// #184: which path. The service has already decided everything that depends
	// on WHO is sending (a human relay's auto arrives here as terminal); what is
	// decided here depends on the SESSION — whether its lane is live, and
	// what to do when it is not.
	route := opts.Route
	if route == "" {
		route = fleet.RouteAuto
	}
	if !route.Valid() && !d.deliveryModuleEnabled(string(route)) {
		return d.observeEarly(delivery.Refused, fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  fmt.Sprintf("route %q is not one this driver accepts (auto or terminal)", string(route)),
		}), nil
	}
	if d.deliveryModuleEnabled(string(route)) && (!opts.Submit || opts.ResumeIfStranded || opts.ReplaceIfStranded) {
		// #185: the same shape rule the service applies, stated again because a
		// driver can be called without it. A module has no composer, so a
		// forced module route is never quietly turned into a composer
		// operation.
		return d.observeEarly(delivery.Refused, fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: fmt.Sprintf("route %q delivers a message as a turn: it cannot be combined with "+
				"submit:false, resumeIfStranded or replaceIfStranded, which name a composer a delivery "+
				"module does not have. Nothing was written", string(route)),
		}.WithModule(string(route))), nil
	}
	// #257: a live delivery lane is the session's only input path. For a
	// caller's /input (LiveLaneOnly) on a session whose lane is usable right
	// now, a shape that would reach the terminal instead is refused with
	// nothing written. A forced module was
	// judged above. pinned remembers the live module so the module step below
	// refuses, instead of falling back to the terminal, if the lane is lost
	// between here and the write.
	pinned := ""
	if opts.LiveLaneOnly && (route == fleet.RouteAuto || route == fleet.RouteTerminal) {
		if module, _, _, why := d.mods.liveLane(ref.ID, ""); why == "" {
			var asked []string
			if route == fleet.RouteTerminal {
				asked = append(asked, "terminal")
			}
			if !opts.Submit {
				asked = append(asked, "submit_false")
			}
			if opts.ResumeIfStranded {
				asked = append(asked, "resume")
			}
			if opts.ReplaceIfStranded {
				asked = append(asked, "replace")
			}
			if len(asked) > 0 {
				d.counters.incr(counterRouteRefusedLaneLive)
				for _, f := range asked {
					d.counters.incr(counterRouteRefusedLaneLivePrefix + f)
				}
				return d.observeEarly(delivery.Refused, fleet.DeliveryReceipt{
					Outcome: fleet.OutcomeRefused,
					Reason: fmt.Sprintf("this session's delivery lane (module %q) is live, and while it is the lane is the "+
						"session's only input path: route \"terminal\", submit:false, resumeIfStranded and "+
						"replaceIfStranded are not honoured on a live lane. Send again without them and the text "+
						"goes through the lane; to clear text left in the composer use discard with expect. "+
						"Nothing was written", module),
				}), nil
			}
			pinned = module
		}
	}

	// #391: a session that reads `working` and has drawn nothing new for the
	// whole stall bound reads no input on any path, so none is tried and the
	// caller is told so rather than handed a `queued` that cannot come true.
	// Ahead of the ledger and every route below for the same reason: it is a fact
	// about the session, and each of them would only find it out the slow way.
	if receipt, stalled := d.stalledOnSend(ctx, ref); stalled {
		return receipt, nil
	}

	// #604: the proven person's display name, reduced once here. Placed after
	// both guards above, because it becomes a first line of the delivered text:
	// a leading slash command must be judged and reach the runtime exactly as
	// typed, so it gets no person line. A printable `from` label also wins — a
	// labelled send is never also given a person line — and an empty
	// opts.Person (no proof, one person, no file, an unknown name) adds nothing.
	person := ""
	if driver.PrintedSender(opts.From) == "" && leadingCommand(text) == "" {
		person = driver.PersonName(opts.Person)
	}

	// #184: the cross-path ledger, before any path is chosen. An earlier lane
	// write of this same text that could not be confirmed may already be in the
	// receiver's hands: nothing is written on EITHER path, whatever the flags —
	// a resumeIfStranded retry is a terminal operation and would paste it again.
	key := deliveryKey(text, opts.From, person, opts.ReplyTo, opts.PersonID)
	if receipt, held := d.answerFromLedger(ctx, req, ref, key); held {
		return receipt, nil
	}
	if opts.PersonLapsed {
		// The retry of a send may repeat one whose proof was still good, or one
		// whose proof had already lapsed.
		if receipt, held := d.answerFromLedger(ctx, req, ref, lapsedKey(key)); held {
			return receipt, nil
		}
	}

	// muster #158: on the terminal path the text carries the sender label
	// as its first line. Everything below — the stranded-delivery record
	// included — sees the labelled text, so a resume must repeat the same `from`
	// as well as the same text. Computed here, after the #53 guard has judged
	// the caller's own text: prefixing first would move a leading slash command
	// off the first line and past the guard. A proven person's `[person: …]`
	// line (#604) is added in the same place, for the same reason.
	labelled := paneLabelled(text, opts.From, person, opts.ReplyNumber)

	// #185: an optional external delivery module, when this session holds a
	// lane and the send is eligible for it (modulelane_send.go). Nothing has
	// been written when it hands the send back, so the built-in module below
	// carries it — for `auto` only; a forced module route is refused instead.
	if forced, ok := d.moduleRouteChoice(route, opts); ok {
		// #537: a session created a moment ago has a lane that is still coming up.
		// Hold for it (bounded) rather than take a terminal path that races the
		// agent's start-up, and refuse as retryable if it is still not there. An
		// earlier unconfirmed terminal copy of this text keeps its own rules below.
		if forced == "" && !d.terminalUnconfirmed(ref.ID, labelled) {
			if why := d.mods.awaitLaneUp(ctx, ref.ID); why != "" {
				note.path("the session's lane was still coming up")
				return fleet.DeliveryReceipt{}, fmt.Errorf("%s; nothing was written, send again in a moment: %w", why, driver.ErrSessionNotReady)
			}
		}
		if receipt, handled, err := d.sendViaModule(ctx, req, ref, text, labelled, person, opts, forced, pinned, note); handled {
			return receipt, err
		}
	} else {
		note.path(d.moduleSkipReason(route, opts))
	}

	// #586: the built-in path types into the session. While an earlier write to
	// the session's lane is unresolved it may be starting a turn, and typing into
	// that start-up is where a submit is lost: an `auto` send waits for the
	// caller to retry rather than race it (modulelane_hold.go).
	if route == fleet.RouteAuto {
		if receipt, held := d.unresolvedLaneSend(ctx, req, ref, note); held {
			return receipt, nil
		}
	}

	// #180: everything above decides about the REQUEST; how the text reaches
	// the session is the delivery module's (internal/delivery). Callers see
	// the module's receipt verbatim, plus the path it took.
	mod := d.deliveryModule()
	res, err := mod.Deliver(ctx, delivery.Delivery{Req: req, Ref: ref, Text: labelled, Opts: opts})
	if err != nil {
		d.counters.incr(delivery.CounterPrefix + mod.Name() + ".error")
		return fleet.DeliveryReceipt{}, err
	}
	delivery.Observe(d.counters.incr, mod.Name(), res)
	return res.Receipt.WithRoute(fleet.RouteTerminal), nil
}

// noComposerReason is the refusal every path that would write into a session
// gives when its screen paints no composer this driver can read (#64, #551).
//
// young only changes the wording. A session created moments ago is plausibly
// still starting; an older one is more likely to be showing a full-screen
// interface with no composer of its own. Both are the same observation — "no
// composer" — and both refuse, because delivering into a runtime that is not
// listening renders the text and loses the submit.
//
// It lives here rather than inline in deliverViaPane because #551 is precisely
// two paths making different decisions about one screen: the terminal path
// refused, and the module lane, which skipped this read, accepted. One function
// keeps the sentence — and the decision — in one place.
func noComposerReason(young bool) string {
	if young {
		return "session is not able to receive input yet: no composer has been " +
			"painted, and the session is young enough to still be starting. " +
			"Delivering now would render the text and lose the submit. Wait for " +
			"the session to report idle, then send again"
	}
	return "session is not able to receive input yet: no composer has been " +
		"painted, and the session is old enough that this is unlikely to be " +
		"ordinary startup. This driver cannot tell why no composer is visible: " +
		"the runtime may be slow to start, or it may be showing a full-screen " +
		"interface with no composer of its own (a dialog, a picker, an editor), " +
		"or a screen this driver does not recognise. Delivering now would render " +
		"the text and lose the submit. If the session does not settle to idle on " +
		"its own, keys() can still reach the screen directly (deliversRawKeys: " +
		"true), or close the session and create it again with resume set to its " +
		"conversation id, which brings the same conversation back with a fresh " +
		"screen (muster#569)"
}

// clippedComposerReason is the refusal every path gives a composer this
// driver's own capture cut off (#134, #216, #551). It cannot confirm the
// composer is empty, so it fails closed rather than risk concatenating onto
// text it never saw.
func clippedComposerReason(s screen) string {
	return "session's composer " + composerClippedCause(s) + ", " +
		"so it cannot confirm the composer is empty before delivering; " +
		"sending now risks concatenating onto text it cannot see (§2.4). " +
		clippedComposerRemedy
}

// noBaselineReceipt is the refusal of a send whose read of the composer just
// before the paste saw no box (muster#806).
func noBaselineReceipt(why string) fleet.DeliveryReceipt {
	return fleet.DeliveryReceipt{
		Outcome: fleet.OutcomeRefused,
		Reason: "the composer could not be read just before the paste (" + why + "), so text " +
			"already in it could not be told from this delivery's own. Nothing was pasted; " +
			"send again",
	}
}

// deliverViaPane is the built-in tmux delivery module's mechanism (#180):
// terminal path v2 — a bracketed, sanitised paste into the session's
// composer, a composer-region landed check, the wake-key submit, and
// transcript-first confirmation. Send has already taken the session's
// composer lock and settled everything that is a decision about the request
// alone; tr collects what this delivery amounted to, for the module's
// counters.
//
// want is the run the send is bound to (muster #938), nil for none. It is
// judged on the row that also names the pane, and every write below is to that
// pane, so no session that takes the name afterwards is written to.
func (d *Driver) deliverViaPane(ctx context.Context, ref fleet.SessionRef, text string, opts driver.SendOptions, want *fleet.Timestamp, tr *sendTrace) (fleet.DeliveryReceipt, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	rows, captures, err := d.enumerateScreenOf(ctx, driver.PassSend, ref.ID)
	if err != nil {
		return fleet.DeliveryReceipt{}, err
	}
	var target *paneRow
	for i := range rows {
		if rows[i].session == ref.ID {
			target = &rows[i]
			break
		}
	}
	if want != nil && (target == nil || !target.created.Equal(*want)) {
		return fleet.DeliveryReceipt{}, driver.ErrAnotherSession
	}
	if target == nil {
		return d.noSuchSessionReceipt(ctx, rows, ref.ID), nil
	}
	if target.dead {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  "session process has exited",
		}, nil
	}

	// THE RUNTIME MUST BE ABLE TO RECEIVE BEFORE ANYTHING IS DELIVERED.
	//
	// Measured: delivering to a session that has not finished starting renders
	// the text in the composer and drops the submit, two runs in three, while
	// the receipt still said "queued". Nothing here looked, because Create
	// returns as soon as the process is spawned and Send trusted that.
	//
	// The check is the composer's presence, not a delay — see receptive for
	// why that is evidence about the input path rather than about elapsed
	// time, and for what it does not prove.
	//
	// It refuses rather than waiting out a startup, and that is a deliberate
	// reading of §4.4: a runtime takes far longer to paint than this driver's
	// declared deadline allows, so a Send that blocked until a new session was
	// ready would overrun its own declaration. A refusal is also the honest
	// outcome — §2.4 exists for input that would corrupt a session, and text
	// delivered into a runtime that is not listening strands exactly that way.
	if ready, blocked := d.awaitReceptive(ctx, target.paneID); !ready {
		// muster#215: the runtime's feedback-draft card over a composer this
		// driver cannot read as a whole is the one screen here that is neither a
		// startup nor a dialog, and both wordings below were wrong about it — one
		// blamed startup, the other named a menu. Named first, from a fresh read.
		if reason, isCard := d.feedbackCardRefusalFor(ctx, target.paneID); isCard {
			d.counters.incr(counterFeedbackCardRefusedSend)
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, nil
		}
		if blocked {
			return fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeRefused,
				Reason: "session is showing a selection menu; delivered text would " +
					"drive the menu rather than be received as input (§2.4)",
			}, nil
		}
		// muster #64: no composer painted is one fact with (at least) two
		// causes, and the old wording asserted one of them as if it were
		// established — "still starting or is not listening" — when the
		// actual observation is only "no composer". A runtime showing a
		// full-screen interface with no composer of its own (a dialog, for
		// one) paints exactly this way too, and reads as "possibly broken"
		// through a message that guessed wrong.
		//
		// `young` is the same discriminator classify.go already uses for the
		// identical ambiguity (starting vs. unknown) — reused here rather
		// than invented, so the two places that hit this shape stay
		// consistent rather than developing their own private judgment calls.
		young := d.now().Sub(target.created) < startingWindow
		receipt := fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  noComposerReason(young),
		}
		if young {
			// A session still starting paints a composer by itself (#588); an old
			// one with no composer may be showing a screen nobody will clear.
			receipt = receipt.Clearing()
		}
		return receipt, nil
	}

	// muster #738: the write's link is made before the write, and before the
	// screen read the gate below acts on. Finding its conversation costs a pane
	// listing and a process lookup and storing it a synced write; between the
	// read that says the composer is empty and the paste, that would be time for
	// a person to start typing into. A resume that only submits what the
	// composer holds writes nothing, and discards it.
	var link linkWrite
	pasted := false
	defer func() {
		if !pasted {
			d.dropLink(link.link.ID) // nothing was written
		}
		d.settleLink(link.link.ID)
	}()
	delivery := opts.DeliveryID
	if opts.ResumeIfStranded && delivery == "" {
		// A finish with no caller of its own that pastes a lost write again
		// keeps the sender who wrote it.
		if lost, ok := d.strandedRecordFor(ref.ID, target.cwd); ok && lost.NeverRendered && lost.Text == text {
			if old, ok := d.linkByID(lost.LinkID, target); ok {
				delivery = old.Delivery
			}
		}
	}

	// Re-read the screen AFTER the readiness gate. The enumeration above was
	// taken before the wait, and acting on it here would decide "is somebody
	// typing" from a screen that is now stale by as long as the wait took.
	//
	// Through captureForClassify, which owns the escape-carrying shape this
	// decision depends on. The first version of this re-read dropped the
	// escapes and so read the composer's dim placeholder as text a human had
	// typed — refusing delivery to any idle session showing a hint, and
	// blaming an operator who did not exist.
	screenNow := captures[target.paneID].screen()
	reread := func() {
		if sc, ok := d.captureForClassify(ctx, target.paneID); ok {
			screenNow = sc
		}
	}
	reread()
	// A screen the gate will refuse anyway gets no link (muster #738): a held
	// send is tried again every few seconds, and each link is a synced write.
	if composerMayTake(screenNow, opts) {
		link = d.newLink(ctx, ref, target, text, delivery, paneLabelAdded(text, opts))
		reread() // the read the gate acts on
	}

	// A blocking menu is its own refusal, named honestly. Pasting text into a
	// selection prompt does not deliver a message — it drives the menu, which
	// is a different and worse kind of corruption than concatenation.
	if awaitingSelection(screenNow) {
		if reason, isCard := feedbackNoticeRefusal(screenNow); isCard {
			d.counters.incr(counterFeedbackCardRefusedSend)
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, nil
		}
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "session is showing a selection menu; delivered text would " +
				"drive the menu rather than be received as input (§2.4)",
		}, nil
	}

	// repasted is the link of a write that never rendered and is about to be
	// pasted again (muster #738).
	repasted := ""
	pending, composerScanResult := composerText(screenNow)
	if composerScanResult == composerClipped {
		// muster#216: a composer cut off by the bottom of the pane reads
		// clipped, where it read absent before and was refused by the readiness
		// gate above with the card named. The card is still the better answer
		// when it is what cut the composer off.
		if reason, isCard := feedbackNoticeRefusal(screenNow); isCard {
			d.counters.incr(counterFeedbackCardRefusedSend)
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, nil
		}
		// muster#134: this driver's own capture ended above the
		// composer's opening fence, so it cannot confirm the composer is
		// empty before delivering. Fail closed, the same direction §2.4
		// already takes for a composer it CAN read and finds busy — the
		// alternative is concatenating onto text this driver never saw.
		d.counters.incr(counterComposerClippedRefusedSend)
		d.countClippedCause(screenNow)
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  clippedComposerReason(screenNow),
		}, nil
	}
	// muster#215, #217: with the runtime's feedback-draft card on screen — in
	// any of its states — or its question about turning drafts off, a composer
	// holding a single digit is read as the notice's own shortcut: the text would
	// open the review, ask to send (or, on the confirmation, send) the draft, or
	// dismiss it or turn drafts off, instead of being delivered. The paste is not
	// the hazard for any other text; only a message that is nothing but that digit
	// is.
	if composerScanResult == composerFound && pending == "" && loneDigit(text) && feedbackNoticeOnScreen(screenNow) {
		d.counters.incr(counterFeedbackCardRefusedDigit)
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "the session is showing one of the runtime's feedback notices (the draft card, " +
				"or its question about turning drafts off), which read a composer holding a single " +
				"digit as their own shortcut (1 opens the review, 2 asks to send the draft and, on " +
				"the confirmation, sends it, 0 dismisses it or turns drafts off): this text would " +
				"drive the notice rather than be received as a message. Say it in more than one " +
				"character. Nothing was written",
		}, nil
	}
	// Review fix (#180 review): resumeIfStranded against a composer
	// that reads EMPTY must not silently fall through to the ordinary
	// fresh-paste path below when this driver holds a matching stranded
	// record — that fresh paste has no memory of the record at all, and
	// delivers a byte-for-byte duplicate of text the runtime may already
	// have accepted (composerText emptying is exactly what a genuine accept
	// looks like). Checked BEFORE the composerFound-and-busy branch below,
	// which only ever runs while the composer still holds something; this is
	// its empty-composer sibling.
	if opts.ResumeIfStranded && composerScanResult == composerFound && pending == "" {
		if record, hasRecord := d.strandedRecordFor(ref.ID, target.cwd); hasRecord && record.Text == text {
			if record.TranscriptPath != "" {
				if result, _ := transcriptTailScan(record.TranscriptPath, record.TranscriptOffset, text); result == transcriptScanMatched {
					d.forgetStranded(ref.ID)
					d.counters.incr(counterResumeConfirmedByTranscriptOnEmptyComposer)
					tr.resumed = true
					return fleet.DeliveryReceipt{
						Outcome: fleet.OutcomeQueued,
						Reason: "resumeIfStranded found the composer already empty, and this " +
							"driver's own transcript record (resolved when the delivery first " +
							"stranded) shows the runtime already accepted this exact text as a " +
							"turn; not re-pasting a duplicate",
						NothingWritten: true,
					}, nil
				}
			}
			// #180 M1: a delivery whose paste never rendered and for which
			// no Enter was ever pressed cannot have become a turn unless the
			// transcript just checked says so, and it did not. Paste it
			// again, through the ordinary path below — every check a fresh
			// delivery makes (the foreground, the landed check, the last look
			// before Enter) still applies.
			if record.NeverRendered {
				d.counters.incr(counterResumeRepastedNeverRendered)
				tr.resumed = true
				repasted = record.LinkID
			} else {
				// Either no transcript could be resolved at strand time, or it
				// did not show this text accepted within its own window. Refuse
				// rather than silently falling through to a fresh paste of the
				// same text below — that fresh paste IS the duplicate-delivery
				// hazard this check exists to prevent. The record is kept.
				d.counters.incr(counterResumeRefusedEmptyComposerUnconfirmed)
				return fleet.DeliveryReceipt{
					Outcome:        fleet.OutcomeUnknown,
					NothingWritten: true,
					Reason: d.withRestartNoteReason(ref.ID, target.created, "resumeIfStranded was set for a delivery "+
						"this driver stranded earlier, and the composer no longer holds it, but this "+
						"driver could not confirm from its own transcript record that the runtime "+
						"accepted it either — pasting it again here risks delivering a duplicate. "+
						"The record is kept; drop resumeIfStranded to send fresh text instead if the "+
						"intent really is a new delivery, or read the session first"),
				}, nil
			}
		}
	}

	if composerScanResult == composerFound && pending != "" {
		// The one case where a busy composer is not somebody else's business:
		// this driver put the text there itself, could not confirm it, and
		// said so. Completing that delivery is finishing the caller's original
		// request, not starting a new one.
		//
		// Established from OUR OWN RECORD, never by reading the screen back —
		// a multi-line paste renders as a collapsed summary, so the bytes are
		// not there to compare (F49), and the messages most likely to strand
		// are exactly the long ones.
		resumeRecord, hasResumeRecord := d.strandedRecordFor(ref.ID, target.cwd)
		resumeSameText := opts.ResumeIfStranded && hasResumeRecord && resumeRecord.Text == text
		if resumeSameText {
			// Terminal path v2 / item e: when this driver DID manage to read
			// a definite composer digest at the moment it stranded this
			// delivery (record.ComposerDigest != ""), resumeIfStranded may
			// only resubmit while the composer's CURRENT content still
			// digests to that SAME value — the same corroboration #112's
			// ReplaceIfStranded path already requires (tryReplaceStranded,
			// below). Guards against a human attaching and typing something
			// new into the composer in the gap between the strand and this
			// call, which the wake key a few lines down would otherwise
			// silently submit as if it were this driver's own text.
			//
			// An EMPTY record.ComposerDigest is deliberately NOT treated the
			// same as a mismatch. It means this driver could not read a
			// definite composer state at strand time — most commonly because
			// the very reason the delivery stranded was that the paste had
			// not rendered yet (the noEcho/slow-render shape confirmLanded's
			// own timeout exists for), which is resumeIfStranded's PRIMARY,
			// intended use: the text keeps landing after this driver gave up
			// watching, and a later resume finishes it once it has. Refusing
			// unconditionally on an empty digest would break exactly that
			// case — there is nothing to corroborate against, so this falls
			// back to the protection resume already had before this change:
			// strandedMatches (id+cwd+text) above, plus confirmLandedV2's own
			// fresh, live re-verification against the composer a few lines
			// down. Empty-digest here is a fact about what this driver could
			// observe, not permission to skip corroboration — it is the same
			// distinction composerAbsent vs. composerClipped already draws
			// elsewhere in this package (muster#134): "found nothing"
			// and "could not tell" are different findings, and only the
			// first licenses treating the gap as harmless.
			curDigest := composerTextDigest(pending)
			if resumeRecord.ComposerDigest != "" && !composerDigestMatches(resumeRecord.ComposerDigest, pending) &&
				!composerMatchesText(screenNow, text, false) {
				tr.draftKept = true
				return fleet.DeliveryReceipt{
					Outcome: fleet.OutcomeRefused,
					Reason: "resumeIfStranded requires the composer's current content to digest " +
						"to the one this driver recorded when it stranded this delivery, and it " +
						"does not; something may have changed the composer since. Use " +
						"replaceIfStranded to discard whatever is there now and deliver this text " +
						"instead, or read the session and discard the composer directly first " +
						"(discard?expect=" + curDigest + ")",
				}, nil
			}

			// #101: this branch only ever runs when the composer is already
			// holding OUR OWN pending delivery (strandedMatches, just above).
			// opts.Submit is not re-checked here: resume is a completion of a
			// submit already requested by the call that stranded this text,
			// not a fresh request that could reasonably ask to land-without-
			// submitting.
			//
			// #109 corrects the rest of this paragraph as it used to read: it
			// claimed "there is nothing left to land, only to submit", treating
			// strandedMatches as proof the paste had already FINISHED landing.
			// It has not — strandedMatches corroborates WHOSE delivery this is,
			// never whether it settled. See the `landed` check a few lines down
			// for what replaced that claim.
			//
			// Wake key before the newline, the same shape as the other two
			// submit sites (#21). This pane is idle BY DEFINITION — the branch
			// only runs when a composer has been sitting on an unsubmitted
			// line — so if a lone newline is ever dropped there, it is dropped
			// here.
			//
			// The measurement behind the original change is not settled: it
			// was made by reading a pane, and a composer holding only its own
			// faint placeholder produces exactly the reading "nothing
			// happened, the text is still there". What justifies this edit is
			// consistency, not that number — three submit sites, one shape,
			// and no reason for this one to differ. The cost either way is a
			// trailing space.
			//
			// #101: attribute whatever collapsed-paste marker is currently
			// sitting in the composer to OUR text, using an empty `before` so
			// any marker already present counts as "gained" — there is no
			// fresh paste here to distinguish it from, the paste already
			// happened on the attempt that stranded it. This is the same
			// attribution confirmLanded already performs for a fresh paste;
			// reused here for a paste that landed earlier.
			//
			// #109: `landed` IS now checked, and this reverses #101's own
			// reasoning for ignoring it. composerText (above) proves the
			// composer holds SOMETHING, not that it holds a SETTLED, complete
			// copy of our text — a very large multi-line paste can still be
			// mid-collapse, or the composer can hold two ambiguous markers
			// (an unrelated stranding alongside ours), and #101's comment
			// waved both off as "a failed re-match here only degrades atCount
			// to 0, which confirmSubmitted already treats as fall back to the
			// composer-empty check alone" — true of the OUTCOME confirmSubmitted
			// reports, but that reasoning only covers whether the SUBMIT is
			// confirmed, not whether what gets submitted is complete. Pressing
			// the wake key regardless of `landed` submits whatever is
			// currently sitting in the composer even when this driver has NO
			// attributable evidence it is our full delivery — measured live as
			// a truncated, tail-only fragment reaching the agent (#109): the
			// resume path was completing an unconfirmed, possibly-partial
			// landing instead of redoing it. `landed=false` now refuses to
			// press submit at all, the same discipline the first-attempt path
			// (below) already applies to identical evidence — the record is
			// kept either way, so a later resume gets another chance once the
			// paste has actually settled.
			// digestVerified (#180 review fix): resumeRecord.ComposerDigest
			// is either empty (this driver never corroborated the composer's
			// content at strand time) or, by construction of the mismatch
			// check just above, equal to curDigest — a mismatch already
			// returned. So a non-empty recorded digest here IS a verified
			// match, and confirmLandedV2's own suffix rule may safely be
			// reintroduced for THIS resume alone (#180 review's own
			// fix for the real, tall-composer tail-only render #143/M2
			// reproduces) — every other fallback strict=true disables stays
			// disabled regardless.
			digestVerified := resumeRecord.ComposerDigest != ""
			resumeCheck := landCheck{
				strict: true, digestVerified: digestVerified, sessionID: ref.ID,
				ownMarker: resumeRecord.pasteKey(), ownMarkerOK: resumeRecord.PasteLanded,
			}
			land := d.landV2(ctx, target.paneID, text, resumeCheck)
			key, atCount, landed := land.key, land.atCount, land.ok
			if !landed {
				return fleet.DeliveryReceipt{
					Outcome: fleet.OutcomeUnknown,
					Reason: d.withRestartNoteReason(ref.ID, target.created, "resumed a delivery this driver had "+
						"stranded earlier, but the composer could not be confirmed to hold a "+
						"complete, attributable copy of it this time either — pressing submit now "+
						"risks completing a partial paste instead of the full one; the record is "+
						"kept — retry the same send with resumeIfStranded again"),
				}, nil
			}
			// Review fix (transcript offset taken after Enter): resolve the
			// transcript source, and with it the byte offset a match must
			// come AFTER, BEFORE the submit keystroke below — not after, as
			// confirmSubmittedV2 used to do internally. The runtime is
			// measured to write its own transcript entry 0.1-0.6s after the
			// keystroke; resolving the source afterwards (which itself costs
			// a pane re-list plus a `ps` call on the pid-fallback path) could
			// lose that race on a loaded host, missing a fast write and
			// reporting unknown for a delivery that actually landed —
			// exactly the false negative that then triggers a duplicate
			// resume. See resolveTranscriptSource / confirmSubmittedFromSource.
			src, srcOK := d.resolveTranscriptSource(ctx, ref, target)
			// Review fix (#180 review): resolveTranscriptSource itself
			// widens the window between the landed check above and the
			// submit keystroke below (list-panes plus a batched capture,
			// then `ps`, then file reads — measured 26.8-52.9ms on a private
			// 25-pane tmux server); nothing re-checked whether a selection
			// menu appeared in that gap before pressing Enter, so a modal
			// painted there was approved instead of receiving this
			// delivery's own submit. One more cheap capture, immediately
			// before send-keys, closes it: refuse (keep the record) rather
			// than press Enter into a screen this driver has not looked at
			// since resolving the transcript source.
			if v := d.preSubmitCheck(ctx, target, text, resumeCheck); v != preSubmitOK {
				return fleet.DeliveryReceipt{
					Outcome: fleet.OutcomeUnknown,
					Reason:  d.withRestartNoteReason(ref.ID, target.created, preSubmitReason(v, true)),
				}, nil
			}
			// muster #738: the write's own link, marked before the key if this
			// caller is not the one who made it. The one made above was for a
			// paste this branch does not do.
			d.dropLink(link.link.ID)
			d.settleLink(link.link.ID)
			link := d.resumeLink(ctx, ref, target, resumeRecord.LinkID, opts.DeliveryID)
			defer d.settleLink(link.link.ID)
			opts.Writing() // muster #605
			if _, err := d.run(ctx, d.bin, "send-keys", "-t", target.paneID, "Space", "C-m"); err != nil {
				return fleet.DeliveryReceipt{}, fmt.Errorf("send: submitting stranded text: %w", err)
			}
			// #101: this used to report `submitted` — the strongest outcome in
			// the enum — and call forgetStranded immediately afterwards,
			// discarding this driver's own record of the text on the strength
			// of a keystroke nobody checked. Getting `unknown` on a resume
			// left the caller exactly where it started, unable to tell a
			// transient artefact from the strand this driver already counts.
			//
			// CORROBORATING WHICH TEXT IS OURS still goes through this
			// driver's own record (strandedMatches, above) rather than
			// re-reading the screen — #49 still holds, a collapsed multi-line
			// paste cannot be compared byte for byte. WHETHER THE SUBMIT
			// REGISTERED is a different question, and it is answered the same
			// evidence-based way the first-attempt path already answers it
			// below: the composer emptying, or this delivery's own attributed
			// marker clearing. Delivering a receipt this driver did not earn
			// is the exact conflation delivery.go's OutcomeSubmitted doc
			// forbids.
			confirmed, evidence, signal, turnProven := d.confirmSubmittedFromSourceTurn(ctx, target, text, key, atCount, src, srcOK)
			tr.confirmedBy = signal
			if !confirmed {
				// The record is KEPT, deliberately unlike the old behaviour: a
				// swallowed keystroke here must leave something for a third
				// attempt to resume, not discard the only trace of the text on
				// a keystroke nobody checked.
				return fleet.DeliveryReceipt{
					Outcome: fleet.OutcomeUnknown,
					Reason: d.withRestartNoteReason(ref.ID, target.created, "resumed a delivery this driver had "+
						"stranded earlier, but the submit could not be confirmed this time "+
						"either ("+evidence+"); the record is kept — retry the same send with "+
						"resumeIfStranded again"),
				}, nil
			}
			d.forgetStranded(ref.ID)
			if !turnProven {
				d.noteProvisional(ref.ID, target.cwd, text, src, srcOK) // #240
				d.keepLink(ref.ID, target.cwd, text, link.link.ID)
			}
			d.proveLink(ctx, ref, link, text) // muster #738
			tr.resumed = true
			return fleet.DeliveryReceipt{
				// Queued, not submitted — matching the first-attempt path's
				// own outcome for the identical evidence (§4.3's
				// ConfirmsDelivery stays false for the same reason on both
				// paths): a confirmed submit says the bytes left this
				// driver's hands, not that the agent consumed them.
				Outcome: fleet.OutcomeQueued,
				Reason: "resumed a delivery this driver had stranded earlier, and the submit " +
					"registered this time; agent receipt is not observable on this substrate",
			}, nil
		}

		// muster #112: the resume branch just above only ever fires for
		// an EXACT match (strandedMatches) with ResumeIfStranded set. Every
		// other shape used to fall straight through to one refusal claiming
		// "text a human typed" — even when this driver's OWN record said
		// otherwise. Consult that record now, for the three cases that
		// refusal was collapsing into one.
		if record, hasRecord := d.strandedRecordFor(ref.ID, target.cwd); hasRecord {
			if opts.ReplaceIfStranded {
				// The draft rule (#180): the record must still prove the
				// composer holds exactly its text, or the caller's expect
				// digest must match the composer as it is now.
				if !recordProves(record, pending, screenNow) && !expectProves(opts.ExpectComposerDigest, pending) {
					tr.draftKept = true
					return fleet.DeliveryReceipt{
						Outcome: fleet.OutcomeRefused,
						Reason: "composer holds a delivery this driver made into this session, but its " +
							"content has changed since that delivery was recorded and this driver " +
							"cannot confirm it is still only its own text — it may now include a " +
							"person's edits, and it was kept. Pass expect=" + composerTextDigest(pending) +
							" with replaceIfStranded to clear exactly what is there now, or discard the " +
							"composer directly (discard?expect=" + composerTextDigest(pending) + ")",
					}, nil
				}
				expectedLines, _ := composerVisualLines(screenNow)
				receipt, cleared, err := d.tryReplaceStranded(ctx, ref, target, record, pending, expectedLines, screenNow)
				if err != nil {
					return fleet.DeliveryReceipt{}, err
				}
				if !cleared {
					return receipt, nil
				}
				// Cleared: the stranded record is already forgotten inside
				// tryReplaceStranded. Fall through — deliberately NOT a
				// return — to the ordinary delivery path below, which pastes
				// and confirms THIS call's text exactly as it would for a
				// composer that was never busy, and writes a fresh delivery
				// mark for #111 in the process.
			} else if record.Text == text {
				return fleet.DeliveryReceipt{
					Outcome: fleet.OutcomeRefused,
					Reason: "composer holds a delivery this driver made into this session and " +
						"could not confirm submitted; it is this service's own text, not a " +
						"person's draft. Resend the same text with resumeIfStranded to finish it",
				}, nil
			} else {
				return fleet.DeliveryReceipt{
					Outcome: fleet.OutcomeRefused,
					Reason: "composer holds a delivery this driver made into this session and " +
						"could not confirm submitted — this driver's own record says the text " +
						"there is its own, not a person's draft — but the text being sent now " +
						"is different. resumeIfStranded finishes the ORIGINAL delivery; " +
						"replaceIfStranded discards it and delivers this text instead; or " +
						"discard the composer directly first (discard?expect=" +
						composerTextDigest(pending) + ")",
				}.Clearing(), nil
			}
		} else if opts.ReplaceIfStranded || opts.ResumeIfStranded {
			// No live record for this composer. The draft rule (#180): clear
			// it and deliver this call's text (muster #135's door) only
			// on proof the text there is this driver's own — a tombstone of
			// a lapsed record — or the caller's expect digest matching it
			// now. Before #180, replaceIfStranded alone was taken as proof
			// and a person's draft was cleared with nothing but the send
			// grant (M9); resumeIfStranded alone had been refused outright,
			// which also refused #135's own case, a retry that outlived its
			// record (M2).
			flag := "replaceIfStranded"
			if opts.ResumeIfStranded {
				flag = "resumeIfStranded"
			}
			proof, mismatch := d.mayClearUnrecorded(ref.ID, target.cwd, pending, screenNow, opts.ExpectComposerDigest)
			if proof == proofTombstone {
				// #240: was it a provisional entry — a delivery reported queued, now back?
				if _, provisional := d.tombstoneProvesKind(ref.ID, target.cwd, pending, screenNow); provisional {
					d.counters.incr(counterStrandedProvisionalHandedBack)
				}
			}
			if proof == proofNone {
				d.noteUnexplainedLabelled(ref.ID, target.cwd, pending)
				tr.draftKept = true
				if opts.ResumeIfStranded {
					d.counters.incr(counterSendRefusedResumeNoRecord)
				}
				digest := composerTextDigest(pending)
				reason := "the composer holds text this driver has no record of placing, so it may " +
					"be a person's draft; " + flag + " alone does not prove otherwise, and the text " +
					"was kept. Read the session, and if the text there is yours to replace, send " +
					"again with replaceIfStranded and expect=" + digest + " — the composer's current " +
					"digest — or discard it directly (discard?expect=" + digest + ")"
				if mismatch {
					reason = "the expect digest on this call does not match the composer as it is " +
						"now (" + digest + "): it changed after it was read, possibly because a " +
						"person typed into it, and it was kept. Read the session again before " +
						"deciding to replace it"
				}
				return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, nil
			}
			expectedLines, _ := composerVisualLines(screenNow)
			receipt, cleared, clearErr := d.tryClearUnrecordedComposer(ctx, ref, target, pending, expectedLines, screenNow, opts)
			if clearErr != nil {
				return fleet.DeliveryReceipt{}, clearErr
			}
			if !cleared {
				return receipt, nil
			}
			// Cleared on proof: fall through — deliberately NOT a return — to
			// the ordinary delivery path below.
		} else {
			tr.draftKept = true
			// #240: no live record, but a delivery this driver reported queued
			// may have been handed back. Say whose it is, so the sender need not
			// read the screen to find out.
			if proved, provisional := d.tombstoneProvesKind(ref.ID, target.cwd, pending, screenNow); proved {
				if provisional {
					d.counters.incr(counterStrandedProvisionalHandedBack)
				}
				return fleet.DeliveryReceipt{
					Outcome: fleet.OutcomeRefused,
					Reason: "composer holds a message this driver delivered into this session and " +
						"reported queued; the runtime has handed it back unsent, so it is this " +
						"service's own text, not a person's draft (strandedDelivery on the session's " +
						"state). Send the same text again with resumeIfStranded to finish it, or " +
						"replaceIfStranded to discard it and deliver this text instead; nothing was written",
				}.Clearing(), nil
			}
			d.noteUnexplainedLabelled(ref.ID, target.cwd, pending)
			return fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeRefused,
				Reason: "composer holds unsent input; delivering would concatenate " +
					"with text a human typed and has not submitted (§2.4). If it is text this " +
					"driver left there, resumeIfStranded finishes it; if it is yours to replace, " +
					"send again with replaceIfStranded and expect=" + composerTextDigest(pending) +
					" — the composer's current digest — or discard it directly first " +
					"(discard?expect=" + composerTextDigest(pending) + ")",
			}.Clearing(), nil
		}
	}

	// #180 H2: the pane's foreground process must be the runtime before
	// anything is pasted — a shell under a composer frame the runtime left
	// behind reads as an empty composer, and would receive the text.
	if ok, why := d.foregroundIsRuntime(ctx, target); !ok {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  why + "; nothing was pasted",
		}, nil
	}

	// The composer's marker state, read immediately before this delivery's
	// own paste — not reused from screenNow above, which was captured before
	// the pending-composer gate and can be stale by however long that check
	// took. Everything confirmLandedV2 and confirmSubmittedV2 attribute to
	// THIS delivery is a CHANGE relative to this snapshot; see markerCounts
	// for why the presence of a marker was never enough on its own.
	//
	// muster#806: a read that failed, or cannot say which rows are the box, is
	// not a snapshot of nothing. Taken as one, a block a person pasted since
	// the gate above would count as this delivery's own and Enter would submit
	// it. A box taller than the pane still has rows, and is read as far as it
	// shows.
	sc, captured := d.captureForClassify(ctx, target.paneID)
	if !captured {
		return noBaselineReceipt("the session's screen could not be captured"), nil
	}
	if rows, scan := composerRegion(sc); len(rows) == 0 {
		why := "no composer could be identified on the session's screen"
		if scan == composerClipped {
			why = "session's composer " + composerClippedCause(sc)
		}
		return noBaselineReceipt(why), nil
	}
	before := composerMarkers(sc)

	// Terminal path v2 / D2+D3: bracketed, literal-newline delivery
	// (pasteBracketed, terminalpath2.go) replaces the plain, CR-converting
	// `paste-buffer -d` call this line used to make directly — see
	// pasteBracketed's own doc comment for the defect this closes and why a
	// refusal, not a silent fallback to the old call, is what happens when
	// bracketed paste cannot be confirmed available.
	pasted = true
	opts.Writing() // muster #605
	if err := d.pasteBracketed(ctx, target.paneID, text); err != nil {
		if errors.Is(err, errBracketPasteUnavailable) {
			d.dropLink(link.link.ID)
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: err.Error()}, nil
		}
		if isUnanswered(err) && opts.Submit {
			// muster #828: the paste may still land once the server runs
			// again, with no Enter after it. It is remembered, so a resume of
			// the same text submits what is there rather than pasting beside
			// it. Not NeverRendered, which would license a second paste.
			d.noteStranded(ref.ID, target.cwd, text, "")
			d.keepLink(ref.ID, target.cwd, text, link.link.ID)
			return fleet.DeliveryReceipt{}, fmt.Errorf("send: the text may still reach the composer, unsubmitted; "+
				"the same send with resumeIfStranded submits it if it is there: %w", err)
		}
		return fleet.DeliveryReceipt{}, err
	}
	// Nothing of a lost first paste ever reached the runtime, so its link ends
	// once its text has been written again — not before: a refusal above leaves
	// the record, and its link, for the next retry.
	d.dropLink(repasted)

	// muster #111: this is the single write site for a delivery mark —
	// the moment "a delivery was made into this composer" becomes true.
	// Every outcome below (queued unsubmitted, stranded-unknown, confirmed)
	// shares this one mark, and a resume completing an EARLIER delivery
	// never reaches this line at all, so `turns` never resets under it.
	//
	// muster #222: EXCEPT a session-management command (/rename, /rc,
	// /remote-control). Those produce no agent turn at all, so marking
	// `turns` for one would read as "a delivery was made and nothing has
	// completed since" — the false work-lost signal #111 exists to
	// prevent — which stopped being a rare /input edge case the moment
	// #222 made a `/rename` delivery a guaranteed side effect of every API
	// rename.
	if !isSessionCommand(text) {
		d.noteDelivery(ref.ID, target.cwd)
	}

	if !opts.Submit {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeQueued,
			Reason:  "placed in the composer, not submitted",
		}, nil
	}

	// CONFIRM THE TEXT LANDED BEFORE SUBMITTING, and submit with C-m.
	//
	// Both halves come from a sibling project that measured this family of
	// failures over months, and both are the difference between "the message
	// arrived" and "the message was received".
	//
	// The race: pasting and submitting back-to-back lets the submit win, so
	// the prompt is submitted EMPTY and the text lands a moment later — where
	// it then sits unsent forever. That signature was counted at eight
	// stranded operator instructions in a single day, and separately at 37 of
	// 39 panes fleet-wide.
	//
	// The keystroke: `Enter` was observed being silently dropped on a pane
	// where `C-m` submitted immediately, same text, seconds apart. They are
	// the same character in principle; they are not the same in practice, and
	// only one of them has been seen to work when the other did not.
	freshCheck := landCheck{before: before, sessionID: ref.ID}
	land := d.landV2(ctx, target.paneID, text, freshCheck)
	if !land.ok && !land.preempted && !land.dialog {
		// #585: a window that ran out is not yet "never rendered" — a runtime
		// starting a turn paints its composer late (measured: the strand that
		// opened this issue). Look once more, for one more window, before
		// giving up. Nothing about the rule changes: submit is pressed only if
		// THIS look attributes the text to this delivery, by the same evidence
		// as the first. A preempt or a dialog is not a timeout and is not
		// looked at again.
		d.counters.incr(counterLandRechecked)
		land = d.landV2(ctx, target.paneID, text, freshCheck)
		if land.ok {
			d.counters.incr(counterLandRecheckLanded)
		}
	}
	key, atCount, landed := land.key, land.atCount, land.ok
	if !landed {
		// The text is in the composer and was not submitted. Say so plainly:
		// the caller must decide whether to retry or clear it, and silence
		// here is how a session ends up holding an instruction nobody knows
		// about.
		//
		// Two established facts, kept apart on purpose: no literal prefix
		// rendered, AND no single new paste marker could be pinned on this
		// delivery alone — either nothing has landed yet, or something
		// landed at the same moment as an unrelated change and this driver
		// will not guess which is ours. Either way the honest instruction is
		// the same as before.
		// Record what we left behind, so the caller has a way to finish this
		// rather than being told where the text is and left there. Also
		// resolves and records a transcript source (#180 review fix)
		// so a LATER resumeIfStranded finding this composer empty can check
		// whether the runtime accepted it in the meantime instead of
		// re-pasting blind.
		strandSrc, strandSrcOK := d.resolveTranscriptSource(ctx, ref, target)
		// #180 M1: nothing rendered and no Enter was pressed — the one class
		// a later resume may paste again when it finds the composer empty.
		strandDigest := d.currentComposerDigest(ctx, target.paneID)
		d.noteStrandedLanding(ref.ID, target.cwd, text, strandDigest, strandSrc, strandSrcOK, land, strandDigest == "")
		d.keepLink(ref.ID, target.cwd, text, link.link.ID)
		if land.preempted {
			return fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeUnknown,
				Reason: d.withRestartNoteReason(ref.ID, target.created, "text was pasted, but a respond to this "+
					"session arrived before it could be confirmed in the composer and was given "+
					"priority; submit was not pressed. The text may be sitting in the composer "+
					"unsent — once the respond is done, retry the same send with resumeIfStranded "+
					"to submit it"),
			}, nil
		}
		if land.dialog {
			return fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeUnknown,
				Reason: d.withRestartNoteReason(ref.ID, target.created, "text was pasted, but a selection menu "+
					"appeared on this pane before it could be confirmed in the composer; submit "+
					"was not pressed, so nothing answered that menu. The text may be sitting in "+
					"the composer unsent — once the menu is answered, retry the same send with "+
					"resumeIfStranded to submit it"),
			}, nil
		}
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeUnknown,
			Reason: d.withRestartNoteReason(ref.ID, target.created, "text was delivered to the composer but "+
				"did not render in time to be confirmed landed, and no single new paste "+
				"marker could be attributed to this delivery alone; it may be sitting there "+
				"unsent — retry the same send with resumeIfStranded to submit it"),
		}, nil
	}
	// The wake key: `Space` before the newline, in ONE send-keys call.
	//
	// The FIRST keystroke into an idle pane is swallowed when that keystroke is
	// Enter — measured 6 times out of 6 on real sessions. A printable key in
	// the same position is not swallowed, and once it has landed the pane is no
	// longer idle, so the newline that follows it submits.
	//
	// A paste is not a keystroke. So after paste-buffer the submit is ALWAYS
	// the first keystroke, which means a lone newline here hits the failing
	// case on every delivery into a pane that has gone idle — most of them.
	// The confirmation above proves the text RENDERED; it does not make the
	// submit land, and the two failures look identical from outside: a receipt
	// that says submitted and a composer still holding the line.
	//
	// Both keys go in one invocation because they are both key names — no `-l`
	// — and because a second call would reintroduce a race between them.
	//
	// The trailing space is accepted as harmless: a submitted line one space
	// longer changes nothing downstream. Do NOT tidy it with a `BSpace` before
	// the newline — that puts a non-printable key back in the first-keystroke
	// slot, which is precisely the untested case.
	//
	// Review fix (transcript offset taken after Enter — see the resume site's
	// identical fix above for the full reasoning): resolve the transcript
	// source, and the byte offset that goes with it, BEFORE this keystroke,
	// not after.
	src, srcOK := d.resolveTranscriptSource(ctx, ref, target)
	// Review fix (#180 review): the same dialog-race close as the resume
	// site above — one cheap, fresh capture immediately before send-keys,
	// refusing (and recording the stranded text with its own transcript
	// source, exactly as the timeout path just above does) rather than
	// pressing Enter into a screen this driver has not looked at since
	// resolveTranscriptSource's own list-panes/`ps`/file-read window opened.
	if v := d.preSubmitCheck(ctx, target, text, freshCheck); v != preSubmitOK {
		d.noteStrandedLanding(ref.ID, target.cwd, text, d.currentComposerDigest(ctx, target.paneID), src, srcOK, land, false)
		d.keepLink(ref.ID, target.cwd, text, link.link.ID)
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeUnknown,
			Reason:  d.withRestartNoteReason(ref.ID, target.created, preSubmitReason(v, false)),
		}, nil
	}
	if _, err := d.submitKeys(ctx, target.paneID); err != nil {
		// #192: the paste was CONFIRMED in the composer just above, so a
		// keystroke that fails outright leaves this delivery's text sitting
		// there, unsent as far as this driver can tell (a call that died on its
		// own deadline may still have delivered the keys) — the same state as
		// every other way the submit goes wrong below and above this line, and
		// it must leave the same record.
		// Returning the error alone left the composer holding text nothing
		// remembered: a follow-up auto send saw no unconfirmed terminal
		// delivery (terminalUnconfirmed) and took a lane, delivering the
		// text once with a copy still waiting to be submitted, and a resumeIfStranded retry was refused for want of a
		// record. The record is what both of those, and #184's route guard,
		// read. Noted before returning, with the transcript source resolved
		// before the keystroke so a later resume can still ask the runtime
		// whether it took the text in the meantime.
		//
		// The composer digest is read AFTER the failure and is empty when that
		// read fails too (the usual case when tmux itself is gone); an empty
		// digest is the documented honest degrade — resume then falls back to
		// the id+cwd+text match and its own live re-verification.
		// #411: a keystroke that failed because the pane's process had just
		// exited is an ended session, not a stranded text.
		if r, ended := d.endedReceipt(ctx, ref); ended {
			d.forgetStranded(ref.ID)
			return r, nil
		}
		d.noteStrandedLanding(ref.ID, target.cwd, text, d.currentComposerDigest(ctx, target.paneID), src, srcOK, land, false)
		d.keepLink(ref.ID, target.cwd, text, link.link.ID)
		return fleet.DeliveryReceipt{}, fmt.Errorf("send: submitting (the text may be sitting in the composer "+
			"unsent, and a stranded record was kept for it — retry the same send with resumeIfStranded to submit it): %w", err)
	}

	// Queued, not submitted: see Capabilities. The bytes were handed to
	// the substrate; whether the agent consumed them is not observable
	// here, and claiming otherwise is the emulation §5.6 forbids.
	// CONFIRM THE SUBMIT REGISTERED, by watching the composer empty OR by
	// watching this delivery's own attributed marker clear — see
	// confirmSubmitted for why the second path had to be added.
	//
	// Everything before this point is inference about whether a keystroke
	// would be received; this is evidence about whether it was. Without it a
	// dropped submit is indistinguishable from a delivered one — same receipt,
	// same silence — and the caller learns about it, if ever, from a session
	// that mysteriously never answers.
	//
	// Recorded as stranded so the resumeIfStranded path can finish it. That
	// path previously could not reach this class of failure at all: the record
	// was only written when the text failed to RENDER, so a submit that went
	// nowhere left nothing behind, the resume was refused for lack of a
	// record, and every later send was refused for a busy composer.
	submitConfirmed, submitEvidence, submitSignal, submitTurnProven := d.confirmSubmittedFromSourceTurn(ctx, target, text, key, atCount, src, srcOK)
	tr.confirmedBy = submitSignal
	if !submitConfirmed {
		// #585: a submit that did not register while the composer still
		// positively holds this delivery is pressed ONCE more, then confirmed
		// the same way. The last look is the same one that guards the first
		// press (a dialog, a respond, a foreground that is not the runtime, a
		// composer that no longer shows this text all refuse it), so a submit
		// that registered late — composer already empty — is never doubled.
		// A second miss is not retried again: the receipt says unknown and
		// carries the composer's digest.
		if d.preSubmitCheck(ctx, target, text, freshCheck) == preSubmitOK {
			d.counters.incr(counterSubmitUnconfirmedRetried)
			if _, err := d.submitKeys(ctx, target.paneID); err == nil {
				first := submitEvidence
				submitConfirmed, submitEvidence, submitSignal, submitTurnProven = d.confirmSubmittedFromSourceTurn(ctx, target, text, key, atCount, src, srcOK)
				tr.confirmedBy = submitSignal
				if submitConfirmed {
					d.counters.incr(counterSubmitUnconfirmedRetryConfirmed)
					submitEvidence += "; the first submit did not register while the composer still held this text, so it was pressed once more"
				} else {
					submitEvidence = first + "; a second submit was pressed and did not register either (" + submitEvidence + ")"
				}
			} else if isUnanswered(err) {
				submitEvidence += "; a second submit got no answer, so whether it was pressed is not known"
			}
		}
	}
	if !submitConfirmed {
		// #411: a confirmation that failed because the session's own process
		// exited (a /quit, say) is not "the submit did not register". Asked
		// BEFORE the stranded record is written, so none is kept for a session
		// that no longer exists, and so the receipt does not advise a retry that
		// has nowhere to land.
		if r, ended := d.endedReceipt(ctx, ref); ended {
			d.forgetStranded(ref.ID)
			return r, nil
		}
		unsentDigest := d.currentComposerDigest(ctx, target.paneID)
		d.noteStrandedLanding(ref.ID, target.cwd, text, unsentDigest, src, srcOK, land, false)
		d.keepLink(ref.ID, target.cwd, text, link.link.ID)
		if strings.HasPrefix(submitEvidence, differentTurnComposerEmptied) {
			return fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeUnknown,
				Reason: d.withRestartNoteReason(ref.ID, target.created, "the text landed and a submit was issued; "+
					submitEvidence+". Read the session before sending it again"),
			}, nil
		}
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeUnknown,
			Reason: d.withRestartNoteReason(ref.ID, target.created, "the text landed and was attributed to "+
				"this delivery, and a submit was issued, but this delivery's own block did "+
				"not clear and the composer did not empty — the submit did not register for "+
				"it ("+submitEvidence+"). It is sitting there unsent"+composerDigestNote(unsentDigest)+
				"; retry the same send with resumeIfStranded to submit it"),
		}, nil
	}

	// Terminal path v2 / item e: a confirmed send clears any stranded record
	// this driver was still holding for this session — whatever it recorded
	// no longer describes the composer's current, just-confirmed state (see
	// Discard's own two Accepted:true returns for the matching fix there).
	d.forgetStranded(ref.ID)

	// #240: a confirmation that does not show a turn started leaves the text
	// possibly still in the runtime's queue, and a queue can be handed back to
	// the composer — unsent, with this driver's memory of the delivery just
	// dropped above. Keep a provisional record so that, if the text comes
	// back, it is known to be this driver's own and its sender can resume it.
	reason := "text rendered in the composer and the submit registered; " + submitEvidence
	d.proveLink(ctx, ref, link, text) // muster #738
	if !submitTurnProven {
		d.noteProvisional(ref.ID, target.cwd, text, src, srcOK)
		d.keepLink(ref.ID, target.cwd, text, link.link.ID)
		reason += ". This shows the runtime took the text off the composer, not that it " +
			"started a turn on it: if it is handed back to the composer unsent (a queued " +
			"message returned after the running turn was interrupted or failed), the session " +
			"will report waiting_input with strandedDelivery true, and sending the same text " +
			"again with resumeIfStranded finishes it"
	}

	return fleet.DeliveryReceipt{
		Outcome: fleet.OutcomeQueued,
		// Still queued, not submitted: an emptied composer says the SUBMIT
		// took, not that the agent consumed the input — and §4.3's
		// ConfirmsDelivery stays false for exactly that distinction. What the
		// confirmation buys is that this receipt no longer covers the case
		// where nothing was submitted at all.
		Reason: reason,
	}, nil
}

// composerDigestNote words the digest of the composer a send left holding its
// text, for a receipt that says unknown: the caller can quote it to discard
// (discard?expect=) or compare it with the session's composerDigest. Empty when
// no definite composer could be read.
func composerDigestNote(digest string) string {
	if digest == "" {
		return ""
	}
	return " (composer digest " + digest + ")"
}

// Interrupt asks a session to stop what it is doing (§3). It expresses
// intent only — the Ack says the request was accepted, never that the agent
// stopped; that arrives later as a state change (§2.5).
func (d *Driver) Interrupt(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	rows, err := d.enumerateRowsOf(ctx, driver.PassVerb, ref.ID)
	if err != nil {
		return fleet.Ack{}, err
	}
	for _, r := range rows {
		if r.session == ref.ID {
			if _, err := d.run(ctx, d.bin, "send-keys", "-t", r.paneID, "Escape"); err != nil {
				return fleet.Ack{}, fmt.Errorf("interrupt: %w", err)
			}
			return fleet.Ack{Accepted: true}, nil
		}
	}
	return fleet.Ack{}, d.noSuchSession(ctx, rows, ref.ID)
}

// Close destroys a session (§3) — and is the operation where §5.4 does not
// survive the interface it is specified against.
//
// §5.4 requires corroborating "at least one independent attribute (working
// directory, start time, name)" before acting destructively, because ids
// are recyclable. But close() receives only a SessionRef, which carries
// machine, id and a human label. There is no field in which a req can
// say *which* session it means beyond the id — so a driver has nothing to
// compare the live session against except its own earlier sighting.
//
// That is what this implements, and it is worth being precise about what it
// does and does not buy:
//
//   - CLOSED: the window between this driver observing a session and being
//     asked to destroy it. If the id was recycled in that interval, the
//     start time will differ and this refuses.
//   - OPEN, and not closable here: the window between the *caller*
//     observing a session and calling close. The caller's evidence never
//     reaches the driver. A req that listed sessions, went away, came
//     back after a recycle and called close gets no protection from this
//     check, because the driver's own sighting may have been refreshed in
//     the meantime.
//
// Closing the second window needs SessionRef to carry a corroborating
// attribute — a start time the req observed — so that close can compare
// against the caller's belief rather than the driver's. That is a change to
// the specification, not to this file; it is recorded in the package doc's
// FINDINGS and in the spec's §5.4 (open defect D2, §14).
//
// A ref this driver has never seen is refused outright rather than
// destroyed on an id match, which is the literal thing §5.4 forbids.
func (d *Driver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	rows, err := d.enumerateRowsOf(ctx, driver.PassVerb, ref.ID)
	if err != nil {
		return fleet.Ack{}, err
	}
	var live *paneRow
	for i := range rows {
		if rows[i].session == ref.ID {
			live = &rows[i]
			break
		}
	}
	if live == nil {
		return fleet.Ack{}, d.noSuchSession(ctx, rows, ref.ID)
	}

	// The strong guarantee: compare against what the CALLER observed.
	//
	// This is the window that matters. A driver comparing against its own
	// last sighting only proves nothing changed since the driver looked,
	// which says nothing about the interval the caller has been away — and
	// across a network that interval contains a round trip at minimum.
	if want := req.Expect.StartedAt; want != nil {
		if !live.created.Equal(*want) {
			return fleet.Ack{}, fmt.Errorf(
				"%w: id %q now holds a session started at %s; the caller meant the one started at %s",
				ErrAmbiguousTarget, ref.ID, live.created.Format(time.RFC3339), want.Format(time.RFC3339))
		}
		return d.killCorroborated(ctx, *live)
	}

	// The weak guarantee, applied only when the caller supplied nothing to
	// corroborate against — and named as weak in any refusal, so nobody
	// mistakes it for the rule above. It closes the window between this
	// driver's own sighting and now, which is better than an id match and
	// less than §5.4 asks for.
	d.mu.Lock()
	prior, seen := d.observed[ref.ID]
	d.mu.Unlock()
	if !seen {
		return fleet.Ack{}, fmt.Errorf(
			"%w: caller supplied no expected start time, and this driver has no prior "+
				"observation of id %q either; nothing corroborates the target",
			ErrAmbiguousTarget, ref.ID)
	}
	if !live.created.Equal(prior.created) {
		return fleet.Ack{}, fmt.Errorf(
			"%w: id %q was recycled since this driver last observed it (weak check: "+
				"the caller supplied no expected start time)",
			ErrAmbiguousTarget, ref.ID)
	}
	if live.cwd != prior.cwd {
		return fleet.Ack{}, fmt.Errorf(
			"%w: id %q now has working directory %q, not %q (weak check)",
			ErrAmbiguousTarget, ref.ID, live.cwd, prior.cwd)
	}
	return d.killCorroborated(ctx, *live)
}

// Discard clears unsent composer text without submitting it (§3).
//
// # Why this verb had to exist
//
// `send` refuses to append to a composer that already holds something (§2.4),
// which is right — appending corrupts somebody's line. But that refusal left a
// caller with nowhere to go: the only operations that touch a busy composer
// were "submit it" and "destroy the session holding it", and neither is safe
// for text the caller did not write.
//
// It arrived from real use twice over. A fleet was found holding operator text
// unsent for hours, and separately a supervisor's own keepalive stranded lines
// it never meant to send. Both needed removal, and removal did not exist.
//
// # It destroys typing, so it corroborates like a destroy
//
// expectDigest is what the caller last saw in ComposerDigest. A mismatch means
// the composer changed since — most likely a human typing this second — and
// deleting then would destroy something nobody has looked at. Refused, with
// the same sentinel `close` uses for the same reason.
//
// Discarding blind (no digest) is refused outright rather than treated as
// permission. "I do not know what is there, remove it" is exactly the request
// this operation must not honour.
//
// # An empty composer is a success
//
// A caller that timed out and retried must not be told it failed for having
// worked the first time. Nothing is destroyed by clearing nothing.
//
// # Force is the exit from the cycle discardProvenFutile used to dead-end at
//
// muster#136: before this, a residue the ordinary pass had already
// proven futile left exactly one documented remedy — DELETE the session.
// Disproportionate: a session carries a conversation, a bridge, in-flight
// work, and (for a caller that binds them) a claim and a worktree, none of
// which respawning recovers. opts.Force, set only once futileClearAttempts
// has already fired for this residue, reaches for clearComposerSweep
// instead — a character-budgeted Backspace sweep past the ordinary pass's
// structural key choice. It never relaxes expectDigest: the corroboration
// above runs identically whether Force is set or not, because a forced
// clear is MORE destructive, not less.
func (d *Driver) Discard(ctx context.Context, req fleet.Request, ref fleet.SessionRef, expectDigest string, opts driver.DiscardOptions) (fleet.Ack, error) {
	// Terminal path v2 / D4 — see Send's identical acquisition for why this
	// is the very first thing every composer-touching entry point does, and
	// lockComposerOpsCtx's own doc comment for why the caller's ctx (not a
	// bare, uninterruptible Lock()) governs the wait.
	unlockComposer, lockOK := d.lockComposerOpsCtx(ctx, ref.ID)
	if !lockOK {
		return fleet.Ack{}, fmt.Errorf("discard: %s", composerBusyReason(""))
	}
	defer unlockComposer()

	ctx, cancel := d.bounded(ctx)
	defer cancel()

	rows, captures, err := d.enumerateScreenOf(ctx, driver.PassVerb, ref.ID)
	if err != nil {
		return fleet.Ack{}, err
	}
	var live *paneRow
	for i := range rows {
		if rows[i].session == ref.ID {
			live = &rows[i]
			break
		}
	}
	if live == nil {
		return fleet.Ack{}, d.noSuchSession(ctx, rows, ref.ID)
	}
	if want := req.Expect.StartedAt; want != nil && !live.created.Equal(*want) {
		return fleet.Ack{}, fmt.Errorf(
			"%w: id %q now holds a session started at %s; the caller meant the one started at %s",
			ErrAmbiguousTarget, ref.ID, live.created.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	sc := captures[live.paneID].screen()
	pending, scan := composerText(sc)
	// muster#215, moved ahead of the clipped refusal by #216: the feedback-
	// draft card over a composer this driver could not read as a whole. A
	// composer cut off by the bottom of the pane now reads clipped where it read
	// absent, so the card would otherwise be met by the generic refusal, whose
	// words (a taller-than-the-window composer) are wrong for it. It is refused
	// whatever the row holds: "already clear" is the answer this verb gives for
	// any composer it did not find, and for a row it could not read it is false.
	if scan != composerFound {
		if c, ok := liveFeedbackCard(sc); ok && !c.composerFound {
			d.counters.incr(counterFeedbackCardRefusedDiscard)
			reason, _ := feedbackCardRefusal(sc)
			return fleet.Ack{}, fmt.Errorf("%w: discard: %s", ErrAmbiguousTarget, reason)
		}
		// muster#217: the feedback panel replaces the composer outright, so
		// "already clear" would be a claim about a composer that is not on screen.
		// Asked here, ahead of the clipped refusal, whatever scan says: a panel
		// reads absent today, and a screen that read it clipped would otherwise be
		// met by a refusal whose words (a composer taller than the window) are
		// wrong for it.
		if reason, ok := feedbackPanelRefusal(sc); ok {
			d.counters.incr(counterFeedbackCardRefusedDiscard)
			return fleet.Ack{}, fmt.Errorf("%w: discard: %s", ErrAmbiguousTarget, reason)
		}
	}
	if scan == composerClipped {
		// muster#134: this driver's capture ended above the composer's
		// opening fence. Claiming "already clear" here is #134's own false
		// negative one function over — this driver has not seen enough of
		// the composer to say that honestly, so it must not.
		//
		// muster#149: and nothing below this point may be tried in its
		// place — no wider capture, no flag, no caller say-so. None of them is
		// evidence about the rows this driver cannot see; see
		// docs/adr/149-a-clipped-composer-has-no-in-driver-proof.md. The
		// refusal is counted so its rate is readable, which is the evidence
		// that ADR's reopen condition asks for.
		d.counters.incr(counterComposerClippedRefusedDiscard)
		d.countClippedCause(sc)
		return fleet.Ack{}, discardComposerClipped(sc)
	}
	if pending == "" {
		// Already clear — including the case where what looked like text was
		// the dim placeholder, which is not text at all and never was.
		//
		// Terminal path v2 / item e, review-narrowed: forget any stranded
		// record this driver holds for this session, but ONLY when scan
		// actually confirmed a composer and found it empty (composerFound) —
		// never on composerAbsent. A screen with NO fenced composer at all
		// is not proof the composer emptied: it is exactly the shape a
		// full-screen dialog paints (composerSpan's own doc comment), and a
		// dialog covering this driver's own still-stranded text is not the
		// same fact as that text having gone away. Forgetting the record
		// there would lose the only trace of an undelivered message the
		// moment the dialog closes and the composer reappears holding it.
		// composerText's own contract already tells the two findings apart
		// (composerAbsent is POSITIVE — "structurally no composer" — but
		// that is a fact about the SCREEN, not a corroborated fact about
		// what this driver's own stranded record describes); this is the
		// first caller that had to act on the distinction rather than just
		// pass composerClipped through unchanged.
		if scan == composerFound {
			d.forgetStranded(ref.ID)
		}
		return fleet.Ack{Accepted: true}, nil
	}
	if expectDigest == "" {
		return fleet.Ack{}, fmt.Errorf(
			"%w: refusing to discard %d characters the caller has not seen; "+
				"supply the composerDigest from a read as ?expect=<composerDigest> "+
				"(a query parameter, the same place startedAt goes — not a body field, "+
				"even though composerDigest is the name of a field IN the read response)",
			ErrAmbiguousTarget, len(pending))
	}
	if got := composerTextDigest(pending); !composerDigestMatches(expectDigest, pending) {
		return fleet.Ack{}, fmt.Errorf(
			"%w: the composer holds different text than the caller saw "+
				"(expected digest %s, found %s) — somebody may be typing right now",
			ErrAmbiguousTarget, expectDigest, got)
	}

	// muster #738: whose link this text is, asked while it is still on screen.
	linkID := d.linkShownBy(ref.ID, live.cwd, pending, sc)

	// #87: this EXACT residue may already be proven to resist a clear pass —
	// a prior call spent a full, content-sized budget (clearComposer's own
	// expectedLines+clearPressMargin, capped at maxClearPresses) pressing
	// C-u against it and it never moved. If so, do not press again: a
	// second identical pass against text nobody has re-read is not
	// gathering more evidence, it is destructive keystrokes spent to learn
	// what the first pass already learned.
	//
	// #129 asked whether this still holds now that a real human's
	// persistence was observed clearing a composer this exact refusal had
	// given up on, and the answer is: refusing here is unchanged, but the
	// PASS this now guards is not the one that field case indicted. That
	// pass used to be bounded by a flat 3-second clock regardless of what
	// the composer held — a paste sized like #129's own field case could
	// not have finished inside it at any machine speed, which is a
	// different failure than "pressing again would not help." Now that a
	// pass is sized to the composer's own row count instead, a residue that
	// still has not moved after that many presses is evidence a human's
	// persistence never actually contradicted: nothing here claims a human
	// pressing MORE than a content-sized pass already did would fail too,
	// only that this driver pressing the SAME text again, having already
	// spent that pass, would not learn anything new. Refuse outright,
	// before touching the pane.
	if attempts := d.futileClearAttempts(ref.ID, live.cwd, expectDigest); attempts > 0 {
		if !opts.Force {
			return fleet.Ack{}, d.withRestartNote(ref.ID, live.created, discardProvenFutile(attempts))
		}
		// muster#136: Force is the escape hatch discardProvenFutile's
		// own refusal now names, reached only because attempts>0 — the
		// ordinary pass HAS already been tried and found futile against
		// this exact residue. expectDigest was already corroborated above,
		// unconditionally; Force does not relax that, it only authorises a
		// stronger mechanism once corroboration has already passed.
		left, cleared, sweepErr := d.clearComposerSweep(ctx, live.paneID, ref.ID, pending)
		if sweepErr != nil {
			return fleet.Ack{}, fmt.Errorf("discard: %w", sweepErr)
		}
		if cleared {
			// Terminal path v2 / item e.
			d.forgetStranded(ref.ID)
			d.dropLink(linkID)
			d.counters.incr(delivery.CounterPrefix + d.deliveryModule().Name() + "." + string(delivery.Discarded))
			return fleet.Ack{Accepted: true}, nil
		}
		return fleet.Ack{}, d.withRestartNote(ref.ID, live.created, discardIncomplete(pending, left))
	}

	expectedLines, _ := composerVisualLines(sc)
	left, _, cleared, err := d.clearComposer(ctx, live.paneID, ref.ID, live.cwd, pending, expectedLines, sc)
	if err != nil {
		return fleet.Ack{}, fmt.Errorf("discard: %w", err)
	}
	if cleared {
		// Terminal path v2 / item e.
		d.forgetStranded(ref.ID)
		d.dropLink(linkID)
		d.counters.incr(delivery.CounterPrefix + d.deliveryModule().Name() + "." + string(delivery.Discarded))
		return fleet.Ack{Accepted: true}, nil
	}
	return fleet.Ack{}, d.withRestartNote(ref.ID, live.created, discardIncomplete(pending, left))
}

// Composer reports what text is sitting unsent in a session's composer, with the
// digest Discard accepts for exactly that text (muster #276).
//
// It reads the same screen Discard reads, through the same composerText, and
// digests it with the same composerTextDigest State publishes as
// ComposerDigest — so a read followed by a discard agree by construction, and a
// composer that changes between the two is refused by Discard's own digest check
// rather than silently destroyed.
//
// It takes no composer lock: it presses nothing, so it cannot race a
// delivery into corrupting anything, and a read that lands mid-delivery returns
// the composer as it stood, which is all a snapshot ever promised.
//
// A composer this driver cannot read as a whole is a refusal and never an empty
// answer. "Nothing is there" would be a claim about text the driver has not seen
// (§5.7), and for a supervisor reporting stranded text a false empty is worse
// than an error.
func (d *Driver) Composer(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.ComposerRead, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	rows, captures, err := d.enumerateScreenOf(ctx, driver.PassVerb, ref.ID)
	if err != nil {
		return fleet.ComposerRead{}, err
	}
	var live *paneRow
	for i := range rows {
		if rows[i].session == ref.ID {
			live = &rows[i]
			break
		}
	}
	if live == nil {
		return fleet.ComposerRead{}, d.noSuchSession(ctx, rows, ref.ID)
	}
	if want := req.Expect.StartedAt; want != nil && !live.created.Equal(*want) {
		return fleet.ComposerRead{}, fmt.Errorf(
			"%w: id %q now holds a session started at %s; the caller meant the one started at %s",
			ErrAmbiguousTarget, ref.ID, live.created.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	sc := captures[live.paneID].screen()
	pending, scan := composerText(sc)
	if scan != composerFound {
		if reason, ok := feedbackCardRefusal(sc); ok {
			return fleet.ComposerRead{}, fmt.Errorf("%w: composer: %s", ErrAmbiguousTarget, reason)
		}
		if reason, ok := feedbackPanelRefusal(sc); ok {
			return fleet.ComposerRead{}, fmt.Errorf("%w: composer: %s", ErrAmbiguousTarget, reason)
		}
		return fleet.ComposerRead{}, fmt.Errorf(
			"%w: composer: this session's composer cannot be read as a whole right now (it is clipped by the "+
				"window or covered by something else), so whether text is sitting in it is not known",
			ErrAmbiguousTarget)
	}
	if pending == "" {
		return fleet.ComposerRead{}, nil
	}
	return fleet.ComposerRead{Text: pending, ComposerDigest: composerTextDigest(pending)}, nil
}

var _ driver.ComposerReader = (*Driver)(nil)

// clearComposer walks a composer's unsent text backward with repeated C-u
// presses until it empties or the pass proves futile — the mechanism both
// Discard and muster #112's replace-stranded path need, extracted here
// so the two callers cannot drift apart on #87's stall/futility semantics.
// Discard is the ORIGINAL of this code.
//
// pending is the composer text the CALLER has already corroborated —
// Discard's digest check, or #112's ComposerDigest match — BEFORE calling
// this. It presses keys unconditionally and trusts that corroboration
// already happened; it does not repeat it.
//
// expectedLines is composerVisualLines' count for that SAME corroborated
// screen, computed by the caller because it already has the screen this
// pending came from — see composerVisualLines for why an on-screen row
// count, not a duration, is what a press budget should be sized to. sc IS
// that same screen, passed through so the very first press can already be
// chosen correctly — see the #132 section below for why the choice matters
// from the first iteration, not just later ones.
//
// # Why a press count now, not muster#129's retired promptClearWindow
//
// C-u clears the line the cursor sits on: readline's unix-line-discard,
// killing from the cursor back to the start of the CURRENT line, not the
// whole buffer. A composer holding one short line empties in one press,
// measured directly (C-a C-k and Escape were tried too; C-u alone was
// enough for a single line). A composer spanning several rows does not —
// one press clears the row the cursor is on and leaves every row above it
// standing, so a single un-repeated press against a multi-row paste can
// only ever get partway there (issue #32's field case: 209 characters,
// four on-screen rows, corrupted by the un-repeated fix of the day). So
// this presses the same key again on every iteration the composer is still
// non-empty, walking it backward one row at a time — the same thing an
// operator clearing a stuck multi-line prompt by hand would do.
//
// The bound on how many times to do that used to be a flat 3-second clock
// (promptClearWindow), sized against #87's stuck-composer case and never
// checked against the opposite one: #129 measured a real paste (~6.6 KB,
// on the order of eighty on-screen rows) whose OWN required press count —
// roughly one per row — could not fit inside that budget regardless of
// machine speed. A duration is the wrong unit for work that scales with
// row count; expectedLines+clearPressMargin is presses, the unit the work
// is actually measured in, capped at maxClearPresses so the pass still
// terminates for content with no natural size limit (see that constant).
//
// # C-u alone cannot cross a real newline — muster#132
//
// unix-line-discard kills back to the start of the CURRENT line and stops
// there; it was never defined to reach past a line boundary. A payload
// ending in one or more real trailing (or interior) newlines leaves exactly
// that shape behind: a blank row, with nothing on it for C-u to kill. Every
// further C-u press against that row is a guaranteed no-op — the capture
// comes back byte-for-byte identical, which used to read as either "stopped
// moving" (#87's stall path, if some earlier row had already cleared) or
// "never moved at all" (noteFutile), permanently wedging the composer: the
// residue is recorded as proven-unclearable and every later Discard/replace
// call is refused before it ever presses a key again, even though nothing
// about the surrounding TEXT resisted clearing — only the mechanism did.
// This is the exact field shape #132 reports (a partial clear stranding
// 306 characters with no API path back).
//
// composerCursorRowBlank answers, before each press, whether the row the
// cursor is assumed to sit on (the composer's current bottom row) is
// exactly this shape. When it is, this presses Backspace instead of C-u:
// Backspace deletes the ONE character behind the cursor, which on an empty
// row is the newline itself, merging that row into the end of the row
// above it — crossing the boundary C-u cannot. The very next iteration then
// finds a non-blank (or shorter) composer and C-u resumes making progress
// against real content, exactly as before. Escape and C-a C-k were already
// measured not to help here (see discardProvenFutile's doc comment); this
// is not a third alternative to C-u, it is what runs INSTEAD of C-u for the
// one row shape C-u structurally cannot touch, alternating back to C-u the
// moment that shape is gone.
//
// A row disappearing this way is real progress even when composerText's
// own joined string does not change: composerText already drops every
// blank continuation row from what it concatenates (see its own doc
// comment), so a merge that only removes a blank row is invisible to a
// TEXT-only comparison. Comparing composerVisualLines' row count as well —
// not text alone — is what keeps that progress from being misread as "made
// no difference" by the stall (#87) and futility (#87/#129) logic below,
// which both key off whether ANY press changed anything observable.
//
// #87's early exit is UNCHANGED by any of this: once movement has actually
// been observed (by either signal), stallPresses further presses that
// change nothing are no longer "still walking it backward" — they are
// evidence the pass has stopped working, and pressing MORE just makes a
// bigger dent for no further gain. That check still fires before the press
// budget is necessarily exhausted, exactly as before; only what counts as
// movement, and which key gets pressed, have changed.
//
// # Row blankness is a PROXY for "anything behind the cursor" — muster#138
//
// composerCursorRowBlank's own doc comment names its assumption directly:
// the cursor is assumed to sit at the END of the composer's bottom row. C-u
// kills back to the start of whatever line the cursor is ACTUALLY on, so
// the proxy is only valid when that assumption holds. It stops holding the
// moment residue sits on the composer's own ❯-marked row: that row can
// never read as blank (its doc comment again — the marker glyph is always
// visible content), so curBlank is structurally false and, before #138,
// this loop pressed plain C-u against it forever. Measured directly: 305
// characters of residue, a full content-sized press budget spent, zero
// movement — the signature of a key that could never have worked on that
// shape, not merely "ran out of presses".
//
// The fix is two mechanisms, one for the ordinary non-blank case and one as
// a convergence guarantee if the first does not hold on some substrate:
//
//  1. Position before killing. When the current row is not blank, this
//     sends composerLineEndKey (End) THEN C-u, as one press-budget slot —
//     not C-u alone. End moves the cursor to wherever this row's content
//     actually ends, which is non-destructive (unlike sending Backspace
//     "just in case", rejected as an alternative to #132 already, for
//     exactly the reason it would eat a real character on a non-blank
//     row). Once the cursor is provably after the row's content, C-u is
//     well-defined regardless of where it started — the proxy stops
//     mattering because the precondition it was standing in for is now
//     actually true.
//  2. The no-movement latch. If an iteration — whichever shape it used —
//     produces NO movement (neither signal: text unchanged AND
//     composerVisualLines unchanged), the NEXT iteration uses the OTHER
//     shape (End+C-u <-> BSpace) rather than repeating the one that just
//     proved itself a no-op. A press that changes nothing is itself the
//     evidence the row-blankness guess was wrong for this row; alternating
//     costs one budget slot and converges without ever needing to observe
//     the cursor's column directly (the escalation this driver does not
//     have — see the ADR's Alternatives for why cursor-column reads via
//     `display-message` were rejected). A press that DOES move resets the
//     latch, so the ordinary blank-based choice governs again once
//     progress resumes.
//
// A composerClipped current row (muster#134: this driver could not
// read the row at all) is treated the same as non-blank — default to
// End+C-u and let the latch correct course if that guess is wrong, because
// "assume nothing is there to kill" is the direction that reproduces #134's
// own false negative one level down, inside the clear loop itself.
//
// composerLineEndKey is a named constant, not an inlined "End": if a
// substrate is ever measured NOT to bind End, the field fix is swapping
// this one constant to "C-e", not re-deriving the mechanism. Sending an
// unbound End is not free — an unrecognising TUI could echo its escape
// sequence as literal bytes, ADDING to the composer instead of leaving it
// alone — which is exactly what the no-movement latch bounds: one such
// press produces a capture that changed (worse, even) rather than one that
// stalled, and either way the loop does not repeat the same shape blindly.
//
// Verification stays in the loop: a keypress that did not register looks
// exactly like one that did, the same reason Send confirms before
// submitting.
//
// left is what remains (empty on success). moved reports whether the pass
// observed ANY movement at all — the caller's own signal for
// noteFutile/its own message, exactly as Discard used it before extraction.
// cleared is true only once the composer read back genuinely empty. err is
// non-nil only for a failed keystroke or capture call — "ran out of budget
// without emptying" is a normal outcome (cleared=false, err=nil), reported
// differently by each of the two callers.
func (d *Driver) clearComposer(ctx context.Context, paneID, id, cwd, pending string, expectedLines int, sc screen) (left string, moved, cleared bool, err error) {
	presses := expectedLines + clearPressMargin
	if presses < 1 {
		presses = 1
	}
	if presses > maxClearPresses {
		presses = maxClearPresses
	}
	left = pending
	curRows, _ := composerVisualLines(sc)
	curBlank, curBlankScan := composerCursorRowBlank(sc)
	stall := 0
	// altShape (muster#138): flips to true the moment a press produces
	// no movement, forcing the OPPOSITE key shape on the next iteration
	// instead of repeating the one that just proved itself a no-op — see
	// this function's own doc comment, "The no-movement latch". Reset to
	// false the moment a press DOES move something, so the ordinary
	// blank-based choice governs again once progress resumes.
	altShape := false
	for pressN := 0; pressN < presses; pressN++ {
		// #132/#138: a blank current row is a row C-u cannot make progress
		// against at all (#132) — cross it with Backspace instead. Anything
		// else — real content, OR a composerClipped row this driver could
		// not read (#134: assuming "nothing there" is the direction that
		// reproduces #134's own false negative one level down) — gets
		// positioned with composerLineEndKey before C-u, so C-u is
		// well-defined regardless of where the cursor actually started
		// (#138). altShape inverts whichever of the two this iteration
		// would otherwise have chosen, once a prior press has already
		// proven that choice a no-op.
		backspace := curBlank && curBlankScan == composerFound
		if altShape {
			backspace = !backspace
		}
		var keys []string
		if backspace {
			keys = []string{"BSpace"}
		} else {
			keys = []string{composerLineEndKey, "C-u"}
		}
		args := append([]string{"send-keys", "-t", paneID}, keys...)
		if _, runErr := d.run(ctx, d.bin, args...); runErr != nil {
			return left, moved, false, runErr
		}
		if next, ok := d.captureForClassify(ctx, paneID); ok {
			// composerFound is required alongside got=="" (muster#134):
			// a mid-pass capture that comes back composerClipped or
			// composerAbsent must not be read as "cleared" just because the
			// TEXT this driver could extract happens to be empty — both
			// composerText(next) return "" the same way a genuinely empty
			// composer does, and only composerFound actually LOOKED at the
			// whole composer to confirm that.
			got, gotScan := composerText(next)
			if got == "" && gotScan == composerFound {
				d.forgetFutile(id)
				return "", moved, true, nil
			}
			nextRows, _ := composerVisualLines(next)
			// A press counts as progress if it changed the joined TEXT (an
			// ordinary C-u killing real content) OR the composer's own row
			// count (a #132 Backspace merge collapsing a blank row away,
			// invisible to a text-only comparison — see this function's
			// doc comment for why).
			pressMoved := got != left || nextRows != curRows
			if pressMoved {
				moved = true
				stall = 0
				altShape = false
			} else {
				if moved {
					stall++
				}
				altShape = !altShape
			}
			left = got
			curRows = nextRows
			curBlank, curBlankScan = composerCursorRowBlank(next)
		}
		if moved && stall >= stallPresses {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if pressN == presses-1 {
			break
		}
		select {
		case <-ctx.Done():
			return left, moved, false, ctx.Err()
		case <-time.After(promptClearInterval):
		}
	}

	if !moved {
		// First time this exact residue has been seen not to move — record
		// it so a caller that retries against the SAME residue is refused
		// (futileClearAttempts) before spending another full pass on it.
		d.noteFutile(id, cwd, composerTextDigest(pending))
	}
	return left, moved, false, nil
}

// clearComposerSweep is muster#136's escape hatch: a character-
// budgeted Backspace sweep, reachable only through Discard's opts.Force
// once the ordinary row-budgeted pass (clearComposer, above) has already
// been proven futile against this EXACT residue (discardProvenFutile's own
// refusal is what names this as the next step).
//
// # Why Backspace alone, unconditionally, is the mechanism that reaches
// what the structural pass could not
//
// clearComposer chooses between C-u and Backspace based on the composer's
// STRUCTURE — which row the cursor is assumed to sit on, whether that row
// reads as blank (#132), whether positioning first makes C-u well-defined
// (#138). Every one of those readings can be wrong for the same reason
// #138 exists at all: an assumption about where the cursor actually is,
// not a direct observation of it. Backspace sidesteps the whole question —
// it deletes the ONE character behind the cursor unconditionally, crosses
// a newline exactly the way it crosses any other character (merging the
// row above into whatever position the cursor lands on next), and cannot
// escape the composer widget itself: a Backspace at the very start of a
// text input is a no-op, not a way to type into something else. Pressed
// enough times, it reaches whatever is there regardless of shape — the
// property clearComposer's structural choice was already trying to
// approximate at the row level, spent here in a coarser, blunter, and more
// exhaustive way that does not depend on getting the row/cursor reading
// right.
//
// pending is the CALLER-corroborated text — Discard's own digest check,
// unconditional whether Force is set or not (see Discard's own doc
// comment). This presses keys unconditionally and trusts that
// corroboration already happened; it does not repeat it.
//
// # Sizing — characters, not rows (muster#129's argument, one level finer)
//
// The budget is len([]rune(pending)) + sweepMargin backspaces, capped at
// maxSweepBackspaces: this mechanism spends one press per CHARACTER, not
// one per structural row the way clearComposer's C-u does, so the unit the
// budget is sized in has to match. Sent in batches of sweepBatchSize
// backspaces per send-keys call rather than one call per character — this
// driver already commits to one argv shape per verb
// (classifyCaptureArgs' own single-source-of-truth discipline for capture;
// applied here to keep this mechanism from growing a second, driftable
// shape) — and deliberately not `send-keys -N` (a repeat-count flag that is
// version-dependent behaviour this driver does not otherwise rely on).
//
// Verified the same way clearComposer verifies: a keypress that did not
// register looks exactly like one that did, so this re-captures and
// re-reads composerText after every batch rather than assuming the presses
// landed.
//
// left is what remains (empty on success). cleared is true only once the
// composer reads back genuinely empty — composerFound required alongside
// got=="", same #134 discipline clearComposer's own success branch already
// applies, for the identical reason: a mid-sweep capture that comes back
// composerClipped must never be misread as "cleared". err is non-nil only
// for a failed keystroke or capture call.
func (d *Driver) clearComposerSweep(ctx context.Context, paneID, id, pending string) (left string, cleared bool, err error) {
	left = pending
	remaining := len([]rune(pending)) + sweepMargin
	if remaining > maxSweepBackspaces {
		remaining = maxSweepBackspaces
	}
	if remaining < 1 {
		remaining = 1
	}
	if _, runErr := d.run(ctx, d.bin, "send-keys", "-t", paneID, composerLineEndKey); runErr != nil {
		return left, false, runErr
	}
	for remaining > 0 {
		if ctx.Err() != nil {
			return left, false, ctx.Err()
		}
		batch := remaining
		if batch > sweepBatchSize {
			batch = sweepBatchSize
		}
		args := []string{"send-keys", "-t", paneID}
		for i := 0; i < batch; i++ {
			args = append(args, "BSpace")
		}
		if _, runErr := d.run(ctx, d.bin, args...); runErr != nil {
			return left, false, runErr
		}
		remaining -= batch
		if next, ok := d.captureForClassify(ctx, paneID); ok {
			got, gotScan := composerText(next)
			if got == "" && gotScan == composerFound {
				d.forgetFutile(id)
				return "", true, nil
			}
			left = got
		}
		if remaining > 0 {
			select {
			case <-ctx.Done():
				return left, false, ctx.Err()
			case <-time.After(promptClearInterval):
			}
		}
	}
	return left, false, nil
}

// discardComposerClipped reports that this driver cannot corroborate — or
// safely claim as clear — a composer taller than its own capture window
// (muster#134): composerText returned composerClipped, not
// composerFound or composerAbsent, so Discard has no text to diff against
// expectDigest and no honest way to report "already clear". Claiming
// success here would be #134's own false negative arriving through Discard
// specifically: a caller retrying after a timeout, told "accepted", walking
// away from a composer that may still hold exactly the text it started
// with.
//
// Wrapped in ErrAmbiguousTarget for the same reason discardIncomplete and
// discardProvenFutile are (409, not 400): the request was well formed, and
// what failed is that this driver could not read enough of the screen to
// carry it out — not a caller mistake to fix by resending the same digest.
//
// This is deliberately a DIFFERENT message from both of those: it is not
// "the keystroke did not register" (nothing was pressed at all) and not
// "a full pass already proved this futile" (no pass has been attempted —
// clearComposer is never reached for this scan result). A caller that
// pattern-matches on either of those substrings to decide what to do next
// must see neither one here.
//
// It used to end "wait for the composer to shrink into the capture window …
// and retry". On an unattended session with a retrying caller that condition
// never arrives, so the advice sent callers into a loop that could not end
// (muster#149). The message now says what is actually true: retrying
// changes nothing, and the exit is outside this driver.
func discardComposerClipped(s screen) error {
	return fmt.Errorf(
		"%w: discard: this composer "+composerClippedCause(s)+", so "+
			"its content could not be read in full — neither \"already clear\" nor a "+
			"digest-corroborated clear is honest here. %s",
		ErrAmbiguousTarget, clippedComposerRemedy)
}

// clippedComposerRemedy is the one next-step sentence every clipped-composer
// refusal carries — discard, send and keys alike — so the three cannot drift
// into promising different ways out (muster#149).
//
// It deliberately names no API call as the fix. There is no request shape
// that proves the unseen rows hold nothing worth keeping (ADR 149 walks the
// candidates: a wider capture, a caller digest, provenance, a force flag),
// and closing the session is the disproportionate remedy #136 already
// retired for a stuck composer.
const clippedComposerRemedy = "Retrying does not change this: the same call, " +
	"with any expect or force, gets this same refusal while the composer stays " +
	"taller than the capture window, reaches above the visible pane (rows above " +
	"it are scrollback, muster#169) or is cut off by the pane's bottom edge " +
	"(muster#216), and nothing this driver can read proves " +
	"the unseen rows hold nothing worth keeping (muster#149). The way out " +
	"is a person reading or clearing the composer at the pane itself, or, for a " +
	"composer cut off at the bottom, a pane tall enough to draw it"

// discardIncomplete reports a clear that ran out of time without ever
// emptying the composer, and says which of two situations that is — because
// "still not empty" covers two outcomes a caller must treat oppositely, and
// nothing distinguished them before this existed.
//
// # The two outcomes, and why they cannot share a message
//
// Unchanged means the keystroke never registered at all: the composer reads
// exactly what the caller already corroborated (before, the digest-verified
// pending text). Nothing was destroyed, so retrying Discard with the same
// digest is exactly as safe as the first attempt was.
//
// Changed-but-nonempty means it registered PARTIALLY: some of the text is
// gone, none of it cleanly, and the composer now holds neither what the
// caller saw nor nothing — the worst of the three possible outcomes,
// because a caller told only "not cleared" cannot tell it apart from either
// of the other two. Retrying blind is actively dangerous here: the digest
// this failure leaves behind no longer matches what the caller read, so a
// retry against the old digest will be refused as stale (§5.4) anyway, and
// a caller that worked around that by re-reading and retrying without
// looking at what it now read could clear further into a corrupted message
// instead of stopping to ask a human.
//
// # Why both still map to conflict, not invalid
//
// Both are wrapped in ErrAmbiguousTarget, which the service maps to 409
// (conflict), not 400 (invalid) — see writeDriverError. The request was
// well formed; what failed is that the driver could not carry it out, which
// is not a caller mistake to fix by resending the same bytes. §5.4's kind
// already exists for "well-formed request, state the driver cannot
// corroborate" for the PRE-condition (the digest disagreeing before
// acting); this is the identical shape of problem at the POST-condition
// (the result disagreeing after acting), so it reuses the same kind rather
// than inventing a new one the wire's closed error-kind set does not have
// a slot for.
//
// # Why this is a message, not a field
//
// WaitingReason exists as a structured field because waiting_input started
// meaning two things that demand OPPOSITE automated handling — a prompt
// wants an answer, unsent input must not be sent to. This does not: in
// both cases here the correct caller action is identical — do not retry
// blind, re-read the composer before deciding anything — so a discriminator
// nothing would ever branch on would be dead weight. It is also not this
// file's convention: every other ErrAmbiguousTarget case in this driver
// (Close, Rename, and the two above) differentiates by message text alone,
// and a caller of this API already gets the general instruction for
// conflict — re-read and decide — from api-http.md §2.
//
// # #87: "unchanged" stopped meaning "safe AND worth retrying"
//
// This function only ever sees the FIRST time a given residue is observed
// not to move — Discard's futileClearAttempts check above refuses a repeat
// before this is even reached, so "safe to retry" here is no longer the
// lie it used to become on the second, third, fourth identical call. See
// discardProvenFutile for what a caller gets once retrying stops being
// useful, and this call's own doc comment for why the two must not share a
// message.
func discardIncomplete(before, after string) error {
	if after == before {
		return fmt.Errorf(
			"%w: discard: the clear keystroke did not register; the composer is "+
				"unchanged from what was read, so retrying once more with the same "+
				"digest is safe — if it is still unchanged after that retry, stop and "+
				"re-read rather than retrying again",
			ErrAmbiguousTarget)
	}
	return fmt.Errorf(
		"%w: discard: the clear keystroke ran but did not finish; the composer now "+
			"holds neither the original text nor nothing (found digest %s) — it is "+
			"damaged, not merely unclear, so re-read it before doing anything else "+
			"rather than retrying blind",
		ErrAmbiguousTarget, screenDigest(after))
}

// discardProvenFutile reports the state discardIncomplete's "unchanged"
// branch cannot: this is not the first pass against this residue, it is at
// least the second, and the prior pass already spent a full, content-sized
// press budget (clearComposer's expectedLines+clearPressMargin, capped at
// maxClearPresses — muster#129) pressing its clear keys (C-u, and
// Backspace wherever #132 finds a blank row) against it without moving it
// at all (#87).
//
// The Issue this closes described exactly the failure this guards against:
// a caller that followed "retrying with the same digest is safe" to the
// letter, four times, and made zero progress each time — the advice was
// true in the narrow sense (nothing was destroyed) and false in the sense
// that mattered (retrying was never going to help). This message stops
// making that promise once the evidence for it is gone, and — unlike the
// "safe to retry" wording — deliberately contains neither "safe" nor
// "unchanged", so a caller pattern-matching on either of those substrings
// to decide whether to retry sees a different answer here, not a repeat of
// the first one.
//
// # muster#136: this used to dead-end at destroying the session
//
// `keys` refuses outright while the composer holds text (see keys.go), and
// this file's own history already measured Escape as not helping here
// (Discard's C-u comment: "C-a C-k and Escape were tried too") — rejected
// again, explicitly, as #136's own remedy: opening `keys` to Escape here
// would hand a caller a door this driver has already measured not to open.
// What this message used to say was left, and what it said, was the
// session-level operation guaranteed to work regardless of what state the
// composer is stuck in: close it. That was disproportionate — a session
// carries a conversation, a bridge, in-flight work, and for a caller that
// binds them, a claim and a worktree, none of which respawning recovers —
// and enshrining it as the documented next step made an admission of a gap
// read as the ordinary remedy.
//
// It now names `?force=true` instead: Discard's own opts.Force reaches for
// clearComposerSweep, a character-budgeted Backspace sweep past whatever
// shape defeated the structural pass this message is reporting on. Still
// corroborated — expectDigest is unconditional whether Force is set or
// not — so this is not a relaxation of §5.4, only a stronger mechanism
// available once the ordinary one has already been proven not to work
// against this exact residue.
func discardProvenFutile(attempts int) error {
	return fmt.Errorf(
		"%w: discard: a full clear pass already left this exact composer text "+
			"unmoved %d time(s); pressing again is not expected to do anything "+
			"different, so this call made no attempt — re-read the composer before "+
			"deciding anything. A stronger clear is available: retry with "+
			"?expect=<the same digest>&force=true to sweep the composer character by "+
			"character rather than by structural keystroke; closing the session "+
			"(DELETE /v1/machines/{machine}/sessions/{id}) should not be needed for a "+
			"stuck composer alone",
		ErrAmbiguousTarget, attempts)
}

// Rename changes a session's id (§3).
//
// # The id IS the name on this substrate
//
// A multiplexer session's name is its handle: it is what an operator sees in
// their status bar, what a picker lists, and what every command targets. So a
// rename here is not cosmetic relabelling — it changes the very thing callers
// address the session by, which is why the service emits an event and why this
// corroborates before acting.
//
// # Corroborated exactly like Close, and for a sharper reason
//
// Close destroys the wrong session if the id was recycled. Rename does
// something subtler and arguably worse: it succeeds, silently, on a session
// the caller never meant — and leaves BOTH sessions misnamed, the target
// wearing a name that belongs to another piece of work. §5.4's rule is the
// same and the failure is quieter, so the check is the same.
//
// # Returns RenameAck, not Ack — and never sets its own Title
//
// This method reports only the id half (muster #222): whether the
// multiplexer-level rename happened. RenameAck.Title is always left nil
// here; the service calls SyncTitle (titlesync.go) separately, AFTER this
// returns and after it has announced session.renamed, and fills Title in
// itself (internal/service/rename_title.go). Splitting it this way keeps
// the id-change announcement exactly as timely as it was before this
// existed — nothing here waits on a composer delivery or a transcript poll.
func (d *Driver) Rename(ctx context.Context, req fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	to = strings.TrimSpace(to)
	if to == "" {
		return fleet.RenameAck{}, errors.New("rename: new name is empty")
	}
	// muster #873: a fixed id may be given as a name, and is one the session
	// does not have yet.
	if _, fixed := d.HandleName(ref.ID); to == ref.ID && !fixed {
		// Not an error: the caller asked for a state that already holds.
		return fleet.RenameAck{Accepted: true}, nil
	}

	// muster #223: refuse a name the multiplexer would silently mangle
	// (naming.go's sanitizeName — e.g. '.' -> '-', a leading '-' dropped),
	// rather than rename to it and announce an id that is not the
	// multiplexer's real one. This is the same principle as the collision
	// check just below — refuse rather than let the multiplexer decide —
	// applied to shape instead of uniqueness.
	//
	// Deliberately a REFUSAL, not Create's silent clean-and-proceed
	// (resolveName): a create's requested name was never authoritative
	// anyway (it may still be renumbered on collision), but a rename's `to`
	// is client-facing top to bottom — session.renamed announces it
	// verbatim, and RenameAck carries no "resolved name" field a caller
	// could read instead. Silently renaming to a DIFFERENT string than what
	// was asked for would just move today's mismatch from "this driver vs.
	// the multiplexer" to "this driver vs. its own caller". Surfacing the
	// clean form in the error lets the caller retry with a name this
	// substrate can hold exactly.
	if clean := sanitizeName(to); clean != to {
		if clean == "" {
			return fleet.RenameAck{}, fmt.Errorf("rename: %q sanitizes to nothing this multiplexer can hold as a session name", to)
		}
		return fleet.RenameAck{}, fmt.Errorf("rename: %q is not a name this multiplexer can hold as given; retry with %q", to, clean)
	}
	// muster #617: the reserved sign-in prefix is the service's own, never a
	// caller's.
	if reservedSignInName(to) {
		return fleet.RenameAck{}, fmt.Errorf("rename: %q is reserved for the service's own sign-in sessions", to)
	}

	rows, err := d.enumerateRows(ctx, driver.PassVerb)
	if err != nil {
		return fleet.RenameAck{}, err
	}
	var live *paneRow
	for i := range rows {
		if rows[i].session == ref.ID {
			live = &rows[i]
		}
		// Refuse a collision rather than letting the multiplexer decide. Two
		// sessions cannot share a name, and the failure mode of finding out
		// afterwards is an operator who believes a rename happened. Another
		// session's fixed id is in use too (muster #873).
		if rows[i].muxName() == to && rows[i].session != ref.ID || rows[i].session == to && to != ref.ID {
			// muster #927: typed, because an untyped refusal is answered
			// `400 invalid` and the request is well formed.
			return fleet.RenameAck{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
				Message: fmt.Sprintf("rename: %q is already in use on this machine", to)}
		}
	}
	if live == nil {
		return fleet.RenameAck{}, d.noSuchSession(ctx, rows, ref.ID)
	}
	// muster #873: a fixed id stays; the multiplexer's name is what moves.
	fixed, from := live.name != "", live.muxName()

	if want := req.Expect.StartedAt; want != nil {
		if !live.created.Equal(*want) {
			return fleet.RenameAck{}, fmt.Errorf(
				"%w: id %q now holds a session started at %s; the caller meant the one started at %s",
				ErrAmbiguousTarget, ref.ID, live.created.Format(time.RFC3339), want.Format(time.RFC3339))
		}
	} else {
		// The weak guarantee, named as weak — same shape as Close.
		d.mu.Lock()
		prior, seen := d.observed[ref.ID]
		d.mu.Unlock()
		if !seen {
			return fleet.RenameAck{}, fmt.Errorf(
				"%w: caller supplied no expected start time, and this driver has no prior "+
					"observation of id %q either; nothing corroborates the target",
				ErrAmbiguousTarget, ref.ID)
		}
		if !live.created.Equal(prior.created) || live.cwd != prior.cwd {
			return fleet.RenameAck{}, fmt.Errorf(
				"%w: id %q was recycled since this driver last observed it (weak check)",
				ErrAmbiguousTarget, ref.ID)
		}
	}

	// muster #222: alias the composer-serialisation lock BEFORE the
	// multiplexer rename runs, so a title-sync delivery this service is
	// about to make against the NEW id (SyncTitle, moments from now) shares
	// the identical mutex with anything already in flight against the OLD
	// id — both address the same underlying pane, and a rename in between
	// must not let them hold two different locks over it (terminalpath2_lock.go's
	// own D5 hazard, reopened by rename). Rename itself never waits on this
	// lock: a busy composer must not turn a rename into a failure.
	// A fixed id keeps its one lock, being what it is keyed by.
	if !fixed {
		d.aliasComposerLock(ref.ID, to)
	}

	// muster #222: prime the conversation memo under the OLD name,
	// before it stops matching anything. Name-and-date derivation
	// (conversation.go) matches the transcript whose FIRST custom-title is
	// still ref.ID at this exact moment; the memo it populates is keyed on
	// (pane, created), which survives the rename below untouched. Without
	// this, a title-sync lookup moments from now — asking with the NEW
	// name, which the transcript does not carry as a title anywhere yet —
	// would have nothing to derive from until the runtime writes a fresh
	// record under the new name, if it ever does.
	if d.conversations != nil {
		d.conversations.lookup(conversationKey{pane: live.paneID, created: live.created}, live.cwd, from,
			live.created, processGeneration{pid: live.pid}, d.liveConversationSource(ctx, live.pid, live.cwd))
	}

	// "=" pins an exact name. Without it the multiplexer resolves prefixes and
	// patterns, and would happily rename a DIFFERENT session whose name merely
	// starts with this one — which on a fleet full of `<repo>-<issue>` names is
	// not a hypothetical.
	if to != from {
		if _, err := d.run(ctx, d.bin, "rename-session", "-t", "="+from, to); err != nil {
			return fleet.RenameAck{}, fmt.Errorf("rename: %w", err)
		}
		d.def.renamed(from, to)
	}
	if fixed {
		// muster #873: nothing kept by the id moves.
		d.renameID(ref.ID, to)
		d.noteRenamedAs(ref.ID, ref.ID, to, live.cwd, live.paneID, live.created)
		return fleet.RenameAck{Accepted: true, ID: ref.ID}, nil
	}

	// Carry the driver's own memory across, or the renamed session looks
	// brand new: its `since` would reset and §12 would call it adopted.
	d.mu.Lock()
	if prior, ok := d.observed[ref.ID]; ok {
		d.observed[to] = prior
		delete(d.observed, ref.ID)
	}
	d.mu.Unlock()

	// muster #97: write the durable half. The multiplexer call above
	// just demonstrated the rename reaches the runtime — that has never
	// been in question — but nothing until now recorded that this driver
	// EXPECTS the session to be named `to`, so nothing has ever put it back
	// if a second actor on the machine undoes it later. This is what
	// List's identityDrift/reassertNames read.
	d.noteRenamed(ref.ID, to, live.cwd, live.paneID, live.created)
	// #185: a delivery lane belongs to the process, not the name.
	d.mods.rekey(ref.ID, to)
	// #223: the four per-id records #185/#97/d.observed's own move above did
	// not already cover — see rekeySessionState's own doc comment for why
	// each of the four needs a rename move at all.
	d.rekeySessionState(ref.ID, to)

	return fleet.RenameAck{Accepted: true}, nil
}

// exactSession is the target that names a session by its whole name. A bare
// name is resolved as a prefix too once no session has it exactly, so a kill
// naming a session that is gone would end one whose name merely starts with it
// (muster #863).
func exactSession(name string) string { return "=" + name }

// killTarget is how a kill names the session of row: by the multiplexer's own
// id, which a session that takes the name afterwards does not have (muster
// #856). A row listed without one is named by its exact name.
func killTarget(row paneRow) string {
	if row.sessionID != "" {
		return row.sessionID
	}
	return exactSession(row.muxName())
}

// killCorroborated ends the session row was listed as: that one, or nothing.
//
// The listing checked one session, and a name can mean another by the time the
// kill runs, so the kill names the session by its id (killTarget) and goes to
// the row's own server only. The fallback that asks the default server for a
// name the service's own lacks (installServerRoute) would otherwise run a
// kill of an id, or of a name, on a server the row was never on.
//
// An id is not used again while its server runs. A server that exits and is
// started again counts from the start, which the read in closingDirs sees as
// another name or start time. Where there is no such read (no session has a
// directory, or it failed) the kill rests on the id alone.
func (d *Driver) killCorroborated(ctx context.Context, row paneRow) (fleet.Ack, error) {
	ref := fleet.SessionRef{Machine: d.machine, ID: row.session, Name: row.muxName()}
	// muster #755: which directories are this session's is read before it goes.
	dirs, err := d.closingDirs(ctx, row)
	if err != nil {
		return fleet.Ack{}, err
	}
	defer d.releaseDirs(dirs) // held until they are removed, or the kill fails
	killCtx := ctx
	if tag := d.rowServer(row); tag != 0 {
		killCtx = pinnedToServer(ctx, tag)
	}
	if _, err := d.run(killCtx, d.bin, "kill-session", "-t", killTarget(row)); err != nil {
		// It ended on its own, or another close got there first.
		if namesNoSuchSession(err) || noSessionsListed(err) {
			return fleet.Ack{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, row.session)
		}
		return fleet.Ack{}, fmt.Errorf("close: %w", err)
	}
	d.mu.Lock()
	delete(d.observed, ref.ID)
	// #622: a destroyed session's own cut-off has no process left to apply to.
	d.clearCutOffLocked(ref.ID)
	d.mu.Unlock()
	// #11: a destroyed session's composer is gone with it, so any stranded
	// record for this id has nothing left to resume into. Forgetting it here
	// is the proactive half — strandedMatches's cwd check and
	// strandedRetention are the backstop for every path that isn't an
	// explicit Close, but there is no reason to leave this one waiting out
	// its window when Close already knows it is dead.
	d.forgetStranded(ref.ID)
	// #111: a destroyed session's `turns` denominator describes a delivery
	// into a composer that no longer exists — forget it the same way and
	// for the same reason as the stranded record just above.
	d.forgetDelivery(ref.ID)
	// #185: tell the session's delivery module its lane is finished. The kill
	// above is the authority; a failure here never blocks it and is retried
	// when the module is next ready.
	d.mods.closeLane(ref.ID)
	// muster #345, #509, #577: a destroyed session's directories have no reader left.
	d.removeSessionDirs(dirs)
	d.dropRecordIndex(ref.ID) // muster #651: and its record's offset index
	return fleet.Ack{Accepted: true}, nil
}

// reapDeadRows finds, among an ALREADY-fetched enumeration, every pane whose
// own process has already exited AND whose session this driver's own Create
// marked as its own (managedSessionOption) — remain-on-exit (see Create's own
// comment on the option) is the only reason such a row can exist in rows at
// all, and nothing about a pane going dead reaches control mode's lifecycle
// notifications the way a session or window actually closing does
// (subscribe.go's isLifecycleNote), so this is where "something looks".
//
// The marker check is load-bearing, not defensive: Create's own comment on
// remain-on-exit says this driver's multiplexer server may host sessions
// other tools started, and muster #236 found this func acting on every
// dead pane it saw regardless of origin — an operator (or another tool) that
// sets remain-on-exit on its own session, for its own reasons, had this
// driver kill it, capture its screen, and report an exit it never owned, the
// moment that session's process happened to exit. A dead pane with no marker
// is left exactly as it was before muster #235 ever shipped: not killed,
// not captured, not reported — this func has no opinion about it at all.
//
// The screen this SAME enumeration already captured for it (classifyCaptureArgs'
// shape — the escapes are harmless in a plain evidence file, and reusing it
// is what keeps this from being a second, hand-rolled capture-pane call; see
// TestClassifierCapturesAreBuiltInOnePlace) is what gets saved as its last
// screen. Then the session is killed through the same path an ordinary Close
// uses, so nothing about its bookkeeping is special-cased, and it is dropped
// from what List returns — a session this driver just confirmed dead must
// never be reported live.
//
// Ordinary case (nothing dead-and-managed) costs nothing extra at all: no new
// invocation, matching driver.Driver.List's constant-spawn contract. Killing
// a genuinely dead session is the one case that is NOT constant-cost, and it
// is meant to be — it is rare by construction and the alternative is a
// session lingering forever under remain-on-exit.
//
// Best-effort: a kill that fails leaves the row exactly where it was for the
// next List to find and retry — nothing is reported until the kill lands, so
// a retry can never double-report the same exit.
func (d *Driver) reapDeadRows(ctx context.Context, rows []paneRow, captures map[string]paneCapture, want paneSelect) []paneRow {
	hasReapable := false
	for _, r := range rows {
		if r.dead && r.managed && want.selects(r) {
			hasReapable = true
			break
		}
	}
	if !hasReapable {
		return rows
	}
	kept := make([]paneRow, 0, len(rows))
	for _, r := range rows {
		// #729: a dead session nobody asked about has no capture here; reaping it
		// now would lose its exit screen, so it waits for the next full listing.
		if !r.dead || !r.managed || !want.selects(r) {
			kept = append(kept, r)
			continue
		}
		at := d.now()
		screenPath := ""
		if c, ok := captures[r.paneID]; ok {
			screenPath = d.saveExitScreen(r.session, c)
		}
		if _, err := d.killCorroborated(ctx, r); err != nil {
			// Still there for the next List to find and try again.
			kept = append(kept, r)
			continue
		}
		started := r.created
		d.notePendingExit(r.session, &started, fleet.SessionExit{Status: r.deadStatus, At: at, ScreenPath: screenPath})
	}
	return kept
}

// saveExitScreen writes a dying pane's last captured screen to a capped,
// private file in this driver's own state directory (muster #235).
// Never served over HTTP — pane text can hold anything the runtime printed,
// and putting it on the API is a new data-exposure surface the issue's
// ruling deliberately did not open; only the returned path goes on the
// history record.
//
// Best-effort: an unconfigured store, or any failure here, returns "" rather
// than failing the reap that depends on it — an exit with no screen is still
// worth recording with its status alone.
func (d *Driver) saveExitScreen(session string, c paneCapture) string {
	if d.store == nil {
		return ""
	}
	dir := filepath.Join(d.store.Dir(), "exit-screens")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	path := filepath.Join(dir, session+"-"+d.nonce()+".txt")
	if err := os.WriteFile(path, []byte(c.text), 0o600); err != nil {
		return ""
	}
	return path
}

// notePendingExit queues a captured exit for the next DrainExits (muster
// #235). Its own mutex, not d.mu — see exitedMu's doc comment on the Driver
// struct.
func (d *Driver) notePendingExit(id string, started *fleet.Timestamp, e fleet.SessionExit) {
	d.exitedMu.Lock()
	d.exitedPending = append(d.exitedPending, driver.CapturedExit{ID: id, Exit: e, StartedAt: started})
	d.rememberExitLocked(id, e)
	d.exitedMu.Unlock()
}

// DrainExits implements driver.ExitReporter (muster #235): every exit
// captured since the last drain, forgotten the moment it is returned so
// nothing is ever reported twice.
func (d *Driver) DrainExits() []driver.CapturedExit {
	d.exitedMu.Lock()
	defer d.exitedMu.Unlock()
	if len(d.exitedPending) == 0 {
		return nil
	}
	out := d.exitedPending
	d.exitedPending = nil
	return out
}

// Create starts a session (§3), honouring the caller's idempotency key
// (§10).
//
// The caller's prompt never reaches a command line. §5.3 requires context
// to travel as a path, and the same reasoning applies to the prompt itself:
// process command lines are a shared namespace, and anything that matches
// processes by name can match — and terminate — a session whose argv merely
// contains the string it was hunting for. The prompt is written to a file
// and delivered through the paste buffer once the session is up.
//
// # This never refuses because the account is refusing work (#10)
//
// Deliberately absent: a check against quotaBlock before starting the
// multiplexer session. A create must not be silently refused because the
// account behind the machine is refusing work — the caller is told and
// decides, joining `discard`-without-digest or `respond`-without-prompt
// would report as a well-formed create that "cannot succeed", when in fact
// the session it names is perfectly real and will exist to try again the
// moment the account does not refuse.
//
// The report itself does not happen here, and does not need to: the caller
// learns it from the state this call's own SessionRef reads back as, which
// is quotaBlockedState applied to whatever State (or a subsequent List)
// returns for it. That is deliberate, not an oversight — a session created
// while blocked starts out `starting`, which quotaBlockedState treats as
// silence about the account rather than evidence against it, the same as
// `idle` and `unknown` already were. See quotaBlockedState for the shared
// rule and Driver.State for where it is applied to the read Create's own
// HTTP handler makes to build a 201 response.
func (d *Driver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	ctx = driver.WithPassReason(ctx, driver.PassCreate) // #730

	if key == "" {
		return fleet.Session{}, errors.New("create: idempotency key is required (§10)")
	}
	// muster #280: this driver starts a session inside a login shell that
	// inherits the service's environment, so it has no honest way to deliver a
	// BUILT one. A create that requires isolation is refused as unsupported —
	// before any side effect — rather than started with the service's whole
	// environment (§2.1: refuse rather than drop a hint silently).
	if spec.IsolateEnvironment {
		return fleet.Session{}, &fleet.Error{
			Kind: fleet.ErrorUnsupported,
			Message: "create: this driver cannot isolate a session's environment (it starts sessions in a shell " +
				"that inherits the service's own); refusing rather than start a session that leaks it",
			Machine: d.machine,
		}
	}
	// muster #392: a session whose configuration is only what the create names
	// needs flags on the agent's command line, which only the default builder is
	// known to pass. Refused before any side effect, like the requirement above.
	if spec.IsolateConfiguration && !d.buildsClaudeArgv {
		return fleet.Session{}, &fleet.Error{
			Kind: fleet.ErrorUnsupported,
			Message: "create: this driver cannot confine a session to the configuration the create names (its " +
				"command line is built by a replacement builder that is not known to pass the flags that do it); " +
				"refusing rather than start a session that also loads the account's own settings and tool servers",
			Machine: d.machine,
		}
	}
	// muster #509: a portable agent definition is checked before any side effect, and
	// its name is then the agent this session is pinned to; the CLI is given the same
	// name in the plugin's own namespace (prepareAgentSpec).
	if err := d.checkAgentSpec(spec); err != nil {
		return fleet.Session{}, err
	}
	if spec.AgentSpec != nil {
		spec.Agent = fleet.AgentId(spec.AgentSpec.Name)
	}
	// muster #577: an opt-in to the engine's status line that this driver cannot
	// honour, or that collides with the create's own settings, is refused here.
	if err := d.checkStatusLine(spec); err != nil {
		return fleet.Session{}, err
	}
	// muster #281, #345: this driver starts sessions through the user's
	// multiplexer, whose server socket is the very thing a sandbox must keep a
	// session away from. The server stays outside; what can be confined is the
	// agent program inside the pane, and only on a host where that was measured
	// to work (sandbox.go). Refused before any side effect whenever it cannot.
	sandboxProg, sandboxMech := "", ""
	if spec.Sandbox != nil {
		prog, mech, err := d.sandboxGate(ctx, spec)
		if err != nil {
			return fleet.Session{}, err
		}
		sandboxProg, sandboxMech = prog, mech
	}
	// muster #717: one create per key at a time. A repeat that arrives while the
	// first still runs would find its record pending and its session not yet
	// listed, and start a second one (§10).
	releaseKey, err := d.holdKey(ctx, key)
	if err != nil {
		return fleet.Session{}, err
	}
	defer releaseKey()
	// A completed key returns what it produced; a pending one means this
	// driver was interrupted mid-create and must find out what happened
	// before doing anything (§10, see idempotency.go).
	// prior is the pending record this call starts again under: an earlier call's
	// outcome was never learned and its session is not there (muster #757).
	var prior *idemRecord
	if ref, rec, found := d.idem.lookup(key); found {
		// muster #758: asked before anything else is looked at, so another
		// body is refused whatever became of the first one's session.
		if fleet.BodyChanged(rec.BodyDigest, req.BodyDigest) {
			return fleet.Session{}, fleet.KeyReusedError(key, d.machine)
		}
		if rec.Phase == idemComplete {
			// muster #234: a completed key's session can have ended since
			// it was recorded — the process exited, someone killed it from a
			// terminal — and returning it here unconditionally answered with
			// the same 201-shaped session a live create gets, with nothing to
			// tell the two apart. Corroborate against what is actually running
			// before replaying the record, the same existence check
			// settlePending makes for a PENDING record's own recovery.
			live, err := d.sessionLive(ctx, ref.ID)
			if err != nil {
				// §5.7: a failed read is never presented as an observation —
				// this driver does not know whether the session survives, so
				// it must not answer as if it had checked. The idempotency
				// record is left exactly as it was; the caller's retry (of
				// this same call) gets another chance once the multiplexer
				// answers again.
				return fleet.Session{}, fmt.Errorf(
					"create: verifying that idempotency key %q's recorded session %q is still live: %w",
					key, ref.ID, err)
			}
			if !live {
				closedAt := d.now()
				return fleet.Session{}, &fleet.Error{
					Kind:     fleet.ErrorConflict,
					Reason:   fleet.ReasonReplayOfEndedSession,
					Message:  fmt.Sprintf("create: idempotency key %q already produced session %q, which is no longer present; mint a fresh key to start a new one (§10)", key, ref.ID),
					Machine:  d.machine,
					Session:  &fleet.SessionRef{Machine: ref.Machine, ID: ref.ID, Name: ref.Name},
					ClosedAt: &closedAt,
				}
			}
			// muster #873: a repeat answers with the name the session has now.
			if now, ok := d.HandleName(ref.ID); ok {
				ref.Name = now
			}
			return d.replayOf(ref, rec, spec, spec.ConversationId), nil
		}
		answer, again, settled, err := d.settlePending(ctx, req, key, rec, spec)
		if settled {
			return answer, err
		}
		prior = again
	}

	// The name is resolved BEFORE the argv is built, and this ordering is the
	// seam the whole creation contract hangs on.
	//
	// The resolved string is what the multiplexer session is called, what the
	// remote-control binding is keyed on, and what the agent calls itself. A
	// builder handed the REQUESTED name would bind remote control to a name
	// the session does not have — which fails exactly the way this whole area
	// fails: silently, later, and somewhere else.
	requested, marker := spec.Name, spec.Marker
	if requested == "" {
		requested = "fleet-" + d.nonce()
	}
	if prior != nil {
		// muster #757: the first attempt's name, exactly: the multiplexer then
		// refuses this call if that attempt's session arrives first. It is
		// already resolved, so no marker is applied to it again.
		requested, marker = prior.Attempts[0].Name, ""
	}
	// muster #617: the reserved sign-in prefix is the service's own, never a
	// caller's. Refused before resolveName so the refusal is specific rather
	// than "sanitizes to nothing".
	if reservedSignInName(sanitizeName(requested)) {
		return fleet.Session{}, fmt.Errorf("create: %q is reserved for the service's own sign-in sessions", requested)
	}
	claim, releaseName, ok := d.claimName(ctx, requested, marker)
	if !ok {
		return fleet.Session{}, fmt.Errorf(
			"create: could not derive a free session name from %q; either it sanitizes "+
				"to nothing, or too many sessions already carry it", requested)
	}
	// Deferred first, so it runs last: every cleanup below removes by this name
	// and must run while it is still this create's (muster #717).
	defer releaseName()
	name, markerApplied := claim.name, claim.markerApplied
	// muster #873: the session's address. sessionID is the fixed id it is to
	// have, empty when its id is its name: a retry keeps the first attempt's
	// answer, whatever the setting is now.
	id, sessionID := name, ""
	switch {
	case prior != nil:
		sessionID = prior.Attempts[0].SessionID
		id = cmp.Or(sessionID, name)
	case d.mintsIDs():
		// Reserved before anything is asked for, so that a listing which already
		// shows the session knows it by this id.
		made, err := d.reserveID(ctx, "", name)
		if err != nil {
			return fleet.Session{}, fmt.Errorf("create: recording the session's id: %w", err)
		}
		id, sessionID = made, made
	}
	// Every way out before a session may exist lets the reservation go.
	keepID := false
	defer func() {
		if !keepID && sessionID != "" {
			d.releaseID(sessionID)
		}
	}()
	if prior != nil {
		markerApplied = name == requested && prior.Attempts[0].MarkerApplied
		// The recorded name is taken: it may be the late session.
		if name != requested {
			hit, err := d.lookForStarted(ctx, *prior)
			if err != nil {
				return fleet.Session{}, d.createOutcomeUnknown(
					"the recorded session name is taken and the sessions could not be read", 0, true)
			}
			if hit != nil {
				return d.adoptStarted(ctx, req, key, *prior, hit, spec)
			}
		}
	}
	if spec.Cwd == "" {
		return fleet.Session{}, errors.New("create: cwd is required")
	}

	contextFile := string(spec.ContextRef)
	if contextFile != "" && !filepath.IsAbs(contextFile) {
		return fleet.Session{}, fmt.Errorf("create: contextRef must be absolute, got %q", contextFile)
	}
	// muster issue #94: fold this machine's declared identity into the
	// caller's env BEFORE any of the validation below, so a configured value
	// is checked by the same bound as a caller's own (see sessionenv.go's
	// readSessionEnvFile) and a bareExec driver refuses a configured value
	// exactly as it already refuses a caller-supplied one. Must run here,
	// inside the local driver's own Create — never in the HTTP handler — so
	// a create this machine only relays onward never reads this machine's
	// files (see sessionenv.go's package doc for why).
	// #180: a caller may not set a name the delivery module reserves — the
	// service is the sole setter of those. Checked against the CALLER's env,
	// before this machine's own sessionEnv is merged in (ValidateSessionEnv
	// already refused a configuration naming one at startup).
	if err := delivery.CheckReservedEnv(spec.Env, d.ReservedEnv()); err != nil {
		return fleet.Session{}, fmt.Errorf("create: %w", err)
	}
	// #185: and by prefix — a module declares those in its own handshake, and
	// the guard holds whether or not it is installed or running right now.
	if err := delivery.CheckReservedEnvPrefixes(spec.Env, d.ReservedEnvPrefixes()); err != nil {
		return fleet.Session{}, fmt.Errorf("create: %w", err)
	}
	// muster #637: the session-credential variable is reserved too, whether or
	// not the feature is on — a caller may never name it and have the session
	// read a file the caller chose.
	if err := sessioncred.CheckCallerEnv(spec.Env); err != nil {
		return fleet.Session{}, fmt.Errorf("create: %w", err)
	}
	// muster #795: which account the session is bound to, decided before any
	// side effect so a create that cannot have it starts nothing. The account is
	// reserved until this call returns, so a remove cannot take it from under
	// the start (muster #796).
	bound, releaseAccount, err := d.bindAndReserve(spec)
	if err != nil {
		return fleet.Session{}, err
	}
	defer releaseAccount()
	mergedEnv, err := d.provisionSessionEnv(spec, name, bound.id != "")
	if err != nil {
		return fleet.Session{}, err
	}
	spec.Env = mergedEnv
	if bound.folder != "" {
		// A copy: spec.Env may be the caller's own map.
		env := maps.Clone(spec.Env)
		if env == nil {
			env = map[string]string{}
		}
		env[configDirVar] = bound.folder
		spec.Env = env
	}
	if err := validateEnv(spec.Env); err != nil {
		return fleet.Session{}, fmt.Errorf("create: %w", err)
	}
	// Refuse rather than start a session missing what the caller asked for. The
	// bare-exec shape has no shell to apply an environment file in, so a create
	// carrying variables cannot be honoured there — and a session that comes up
	// without the identity its supervisor gave it looks perfectly healthy and
	// fails later, somewhere else, which is the failure mode this whole area
	// keeps producing. This also catches a value sessionEnv contributed above:
	// bareExec has no out-of-band channel for it either.
	if len(spec.Env) > 0 && d.bareExec {
		return fleet.Session{}, errors.New(
			"create: this driver is configured without the login-shell wrap, so it has " +
				"no out-of-band channel for env; refusing rather than starting a session without it")
	}
	// muster #790: whether this session runs on an account folder, decided before
	// any side effect so an unusable one refuses the create outright.
	account, err := d.accountFolder(spec.Env)
	if err != nil {
		return fleet.Session{}, err
	}
	// One account has one path: the runtime, and the identity its usage limits
	// are kept under, get the same spelling however the create wrote it. A copy,
	// since spec.Env may be the caller's own map.
	if account != "" {
		env := maps.Clone(spec.Env)
		env[configDirVar] = account
		spec.Env = env
	}
	if bound.id == "" {
		release, err := d.reserveUnbound(account, spec.Env)
		if err != nil {
			return fleet.Session{}, err
		}
		defer release()
	}
	// muster #329: every mode the runtime's CLI understands is accepted; the
	// set is the one Capabilities advertises, so a caller that read it never
	// meets a refusal here.
	if spec.PermissionMode != "" && !fleet.ValidCreatePermissionMode(spec.PermissionMode) {
		return fleet.Session{}, &fleet.Error{
			Kind: fleet.ErrorInvalid,
			Message: fmt.Sprintf("create: unknown permissionMode %q (this runtime accepts %s)",
				spec.PermissionMode, strings.Join(fleet.CreatePermissionModes(), ", ")),
			Machine: d.machine,
		}
	}
	if err := validateMcpConfig(spec.McpConfig); err != nil {
		return fleet.Session{}, fmt.Errorf("create: %w", err)
	}
	// muster #247/#254: launch-time settings must be a JSON object, and outside
	// bypass may carry only the allow-listed keys. Checked here as well as in the HTTP handler — Create is a public
	// method and must not trust that another layer already validated.
	settings, err := fleet.ValidateLaunchSettings(spec.PermissionMode, spec.Settings)
	if err != nil {
		return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + err.Error(), Machine: d.machine}
	}
	// muster #601: every bypass launch gets skipDangerousModePermissionPrompt:
	// true in its own launch settings so the runtime's one-time acceptance
	// screen cannot stop an unattended session before its first prompt. Done
	// here, before prepareStatusLine reads spec.Settings, so the relay's settings
	// file carries the key too and remains the session's only --settings.
	if spec.PermissionMode == fleet.PermissionModeBypass {
		suppressed, err := withBypassConsentSuppressed(settings)
		if err != nil {
			return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + err.Error(), Machine: d.machine}
		}
		spec.Settings = suppressed
	}
	if spec.Resume != "" && !safeArgvValue(spec.Resume) {
		return fleet.Session{}, fmt.Errorf(
			"create: resume %q would be read as a flag by the agent, not as a conversation id",
			spec.Resume)
	}
	// muster #224: conversationId asks for a NEW conversation, resume
	// asks to continue one — sending both answers the same question two
	// incompatible ways. Checked again here even though handleCreateSession
	// already refuses this combination before any driver is reached (§10 of
	// this repo's own docs/api.md): this method is a public Driver method a
	// test or another embedder may call directly, and it must not trust that
	// some other layer already validated its own argument.
	if spec.ConversationId != "" {
		if spec.Resume != "" {
			return fleet.Session{}, &fleet.Error{
				Kind: fleet.ErrorInvalid,
				Message: "create: conversationId and resume are mutually exclusive — one starts a " +
					"new conversation, the other continues one",
				Machine: d.machine,
			}
		}
		if err := fleet.ValidateConversationId(spec.ConversationId); err != nil {
			return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + err.Error(), Machine: d.machine}
		}
		// "Already known as a live conversation" (the Ask in #224): a record
		// already on file for this id, in this working directory's own store,
		// is not proof a session is running against it RIGHT NOW, but it is
		// proof that starting a fresh conversation under the same id would
		// make two conversations share one transcript file — which #224 asks
		// to refuse regardless of whether the earlier session is still alive.
		// Scoped to spec.Cwd deliberately: the runtime's own store partitions
		// records by working directory (recordDirFor), so an id colliding
		// under a DIFFERENT cwd is not a collision the runtime could ever
		// produce here. This is a stat, not a lock — a second create for the
		// same id racing this one between the check and the launch below is
		// not closed by it, the same TOCTOU every other pre-launch check in
		// this function already lives with.
		if d.conversations != nil {
			if path, ok := d.conversations.recordPathWithin(string(spec.Cwd), spec.ConversationId); ok {
				if _, statErr := os.Stat(path); statErr == nil {
					return fleet.Session{}, &fleet.Error{
						Kind: fleet.ErrorInvalid,
						Message: fmt.Sprintf("create: conversationId %q already names a conversation "+
							"recorded for this working directory; two sessions must never share one transcript",
							spec.ConversationId),
						Machine: d.machine,
					}
				}
			}
		}
	}
	// muster #84: Agent/Model/Effort get the same guard Resume already has,
	// four lines above. Before this, a value beginning with "-" silently failed
	// safeArgvValue inside claudeCodeCommand, the flag was never appended, and
	// the create response still echoed the REQUESTED value back — telling a
	// caller a pin was applied when the session was running whatever the
	// runtime defaults to. Refusing here, before any argv is built, is §2.1's
	// own rule: "a driver that cannot honour [a hint] must say so at creation
	// ... rather than silently substituting a default."
	for _, pin := range []struct{ name, value string }{
		{"agent", string(spec.Agent)},
		{"model", spec.Model},
		{"effort", spec.Effort},
	} {
		if pin.value != "" && !safeArgvValue(pin.value) {
			return fleet.Session{}, &fleet.Error{
				Kind: fleet.ErrorInvalid,
				Message: fmt.Sprintf(
					"create: %s %q would be read as a flag by the agent, not as a value; "+
						"refusing rather than starting a session with the pin silently dropped (§2.1)",
					pin.name, pin.value),
				Machine: d.machine,
			}
		}
	}
	for _, k := range spec.Consents {
		if _, ok := consentableKinds[k]; !ok {
			return fleet.Session{}, fmt.Errorf(
				"create: %q is not a consentable question — see the driver's note on "+
					"why some boot questions have no safe affirmative option", k)
		}
	}

	// muster #336: the create below may START the multiplexer server, which
	// would carry this service's security-session context into every session
	// it ever runs. Refused before any side effect, so no reservation exists
	// to release.
	if err := d.guardServerStart(ctx); err != nil {
		return fleet.Session{}, err
	}
	// muster #717: a create that keeps files must not start where a live session
	// may hold the name.
	keepsFiles := spec.Sandbox != nil || spec.AgentSpec != nil || d.statusLineWanted(spec)
	if err := d.checkNameFree(ctx, name, claim.listed, keepsFiles); err != nil {
		if prior == nil {
			return fleet.Session{}, err
		}
		// muster #757: what holds the name may be an earlier attempt's own
		// session, so it is looked for rather than answered as a conflict.
		hit, lookErr := d.lookForStarted(ctx, *prior)
		if lookErr == nil && hit != nil {
			return d.adoptStarted(ctx, req, key, *prior, hit, spec)
		}
		return fleet.Session{}, d.createOutcomeUnknown(
			fmt.Sprintf("the recorded session name %q is taken, or cannot be read", name), 0, true)
	}

	// muster #637: mint the session's own credential, now that the name is
	// fixed. Its pending record is bound to the name here and dropped by the
	// defer unless the session demonstrably starts (Keep below); a create that
	// fails leaves no token behind. A bare-exec session has no environment
	// channel to deliver the path, so it is not minted here at all.
	var credential *sessioncred.Pending
	if d.sessionCreds != nil && !d.bareExec {
		p, err := d.sessionCreds.Mint(d.runtime)
		if err != nil {
			// muster #637: the credential could not be made, so this create
			// cannot be trusted to have one. That is the service's to retry,
			// not a refusal — unreachable, not invalid.
			return fleet.Session{}, &fleet.Error{
				Kind:      fleet.ErrorUnreachable,
				Message:   "create: minting a session credential: " + err.Error(),
				Machine:   d.machine,
				Retryable: true,
			}
		}
		if err := p.Bind(id); err != nil {
			// Bind removed its own record on a failed write; Drop clears the
			// token file it was still holding.
			p.Drop()
			return fleet.Session{}, &fleet.Error{
				Kind:      fleet.ErrorUnreachable,
				Message:   "create: binding a session credential: " + err.Error(),
				Machine:   d.machine,
				Retryable: true,
			}
		}
		credential = p
		defer p.Drop()
	}

	// muster #790: the folder is made ready before anything reads it — the
	// sandbox below grants its links, and the runtime starts in it.
	if account != "" {
		if err := d.prepareAccountFolder(account); err != nil {
			return fleet.Session{}, err
		}
	}

	// The builder sees the RESOLVED name, not the requested one — see above.
	built := spec
	built.Name = name
	// muster #755: this create's own directories, one id for all of them. What an
	// earlier session or attempt left is never touched.
	dirID := ""
	// muster #749: the hooks' directory is one of them.
	if keepsFiles || d.nextTurnRoot() != "" {
		id, release, err := d.claimDirID(name)
		if err != nil {
			return fleet.Session{}, fmt.Errorf("create: naming the session's private directories: %w", err)
		}
		dirID = id
		defer release() // registered first, so it runs after the drops below
	}
	// muster #509: the definition is rendered into this session's own plugin
	// directory and the CLI is told to load it; the directory goes again if the
	// session never starts (agentSpecKept is set once it has, or may have).
	var agentPlugin *agentSpecPrep
	agentSpecKept := false
	if spec.AgentSpec != nil {
		prep, err := d.prepareAgentSpec(spec, dirID, &built)
		if err != nil {
			return fleet.Session{}, err
		}
		agentPlugin = prep
		defer func() {
			if !agentSpecKept {
				prep.drop()
			}
		}()
	}
	// muster #577: with the opt-in on, the create's launch settings and the relay
	// are one settings file, and that file is the session's only --settings.
	var statusRelay *statusLinePrep
	statusRelayKept := false
	{
		prep, err := d.prepareStatusLine(spec, dirID, &built)
		if err != nil {
			return fleet.Session{}, err
		}
		if prep != nil {
			statusRelay = prep
			defer func() {
				if !statusRelayKept {
					prep.drop()
				}
			}()
		}
	}
	// muster #749: the hooks that deliver a waiting message, in the same one
	// settings file.
	nextTurnKept := false
	waiting := d.prepareNextTurn(name, dirID, &built, statusRelay)
	if waiting != nil {
		defer func() {
			if !nextTurnKept {
				waiting.drop()
			}
		}()
	}
	argv := d.build(built, contextFile)
	// muster #640: the service's messaging tool. Added after the create's own
	// configuration, and recorded on the credential before anything starts, so
	// the session's first connect finds its record.
	toolArgs, toolMark, err := d.messagingFor(spec, sandboxMech, credential)
	if err != nil {
		return fleet.Session{}, fmt.Errorf("create: naming the messaging tool: %w", err)
	}
	if credential != nil && d.messagingURL != nil {
		credential.NoteTool(toolMark)
	}
	argv = append(argv, toolArgs...)
	if waiting != nil {
		argv = insertAfterProgram(argv, waiting.args)
	}
	if agentPlugin != nil {
		argv = insertAfterProgram(argv, agentPlugin.args)
	}
	if statusRelay != nil {
		argv = insertAfterProgram(argv, statusRelay.args)
	}
	// muster #345: confine the agent. Wrapped BEFORE the login shell, so the
	// shell (which only reads the startup files, enters the directory and execs)
	// stays outside and everything the agent starts is inside.
	sandboxOK := false
	if spec.Sandbox != nil {
		sandboxed := spec
		if statusRelay != nil {
			sandboxed.Sandbox = withStatusLineGrant(sandboxed.Sandbox, d.statusLine.exe, statusRelay.dir)
		}
		if waiting != nil {
			// muster #749: the hook runs the binary and writes its box.
			sandboxed.Sandbox = withNextTurnGrant(sandboxed.Sandbox, d.nextTurnExe, waiting.dir)
		}
		if agentPlugin != nil {
			// The plugin directory, and the knowledge home, are readable inside it.
			sandboxed.Sandbox = withKnowledgeGrant(sandboxed.Sandbox, *spec.AgentSpec, agentPlugin.dir)
		}
		if credential != nil {
			// muster #637: the confined agent must be able to read its own
			// token file, so the file is added to a copy of the read paths.
			sandboxed.Sandbox = withCredentialGrant(sandboxed.Sandbox, credential.Path())
		}
		wrapped, drop, err := d.prepareSandbox(sandboxed, name, dirID, sandboxProg, sandboxMech, argv)
		if err != nil {
			return fleet.Session{}, err
		}
		argv = wrapped
		defer func() {
			if !sandboxOK {
				drop()
			}
		}()
	}

	// muster #795: a bound session's agent is started through env, which takes
	// out what the shell's startup files or this service's own environment would
	// otherwise hand it to run on. Outside the sandbox, inside the login shell.
	if bound.id != "" {
		argv = append(d.accountCommand(bound), argv...)
	}
	// muster #640: the tool's address is on this machine, and no proxy is to see
	// it or its credential.
	if len(toolArgs) > 0 {
		argv = exemptLoopback(argv)
	}

	// Wrap the agent in a login+interactive shell so it inherits the same
	// environment a launcher-created session does, and stage a record of what
	// it actually ended up with. See environment.go for why interactive is not
	// optional and why the record carries no values.
	//
	// #151: the wrapper also enters spec.Cwd itself. `-c` below is kept — it is
	// still what the multiplexer reports as the pane's path — but it is not
	// trusted to be what the agent starts in. A bare-exec session has no shell
	// to do the `cd`, so it stays exposed to a server with a dead directory;
	// that is part of what opting out of the wrapper costs.
	//
	// #185: an enabled delivery module may add environment of its own here —
	// the ONLY way a name it reserves gets set. It can only add a lane, never
	// stop a create: on any refusal the session simply launches without one.
	launchEnv, _ := d.mods.offerLane(ctx, id, string(spec.Cwd), spec.Env, !d.bareExec, deliveryLaneBlockedBySandbox(spec, sandboxMech))
	if credential != nil {
		// muster #637: hand the session the PATH of its token file through the
		// staged environment. A clone, so spec.Env — and credentialIdentity over
		// it — is untouched: this variable names a file, never a credential, and
		// must not make the session look like it runs on a different one.
		clone := make(map[string]string, len(launchEnv)+1)
		for k, v := range launchEnv {
			clone[k] = v
		}
		clone[sessioncred.EnvName] = credential.Path()
		launchEnv = clone
	}
	envPath, err := d.stageEnv(launchEnv)
	if err != nil {
		d.mods.abandon(id)
		return fleet.Session{}, fmt.Errorf("create: staging env: %w", err)
	}
	// muster #757: the mark is what later proves a session is this call's own.
	// It is part of the start command from the moment the session exists, so no
	// second call has to succeed.
	recordPath, mark := "", ""
	if !d.bareExec {
		recordPath = d.envRecordPath()
		mark = filepath.Base(recordPath)
		argv = loginWrap(d.loginShell(), recordPath, envPath, string(spec.Cwd), argv)
	} else {
		// muster #545: no shell to unset the multiplexer's address, so the agent
		// is started through env, which does (environment.go).
		mark = createMarkVar + "=" + d.nonce()
		argv = append([]string{"env", "-u", "TMUX", "-u", "TMUX_PANE", "--", mark}, argv...)
	}

	// #47, point 5: seed this session's own working directory before the
	// process that would ask about it is even started, closing the same
	// race a periodic-only pass leaves open for a worktree younger than the
	// interval. Best-effort by design — a refusal, a seed that could not be
	// kept, or the feature being unconfigured must never fail a create it is
	// only trying to help; d.trustSeed is nil-safe (see WithTrustSeed). A lost
	// write is retried and then logged inside it (muster #981). This session
	// simply meets its Consents path below, exactly as it would have without
	// this.
	if err := d.trustSeed.SeedPath(string(spec.Cwd)); err != nil {
		// The error names the cwd as the caller sent it (muster #759).
		log.Printf("tmux: trust-seed: %s", logtext.Text(err.Error(), logErrorMax))
	}
	// muster #790: then the answers, the one just seeded included, reach the
	// folder this session starts on. Best effort, like the seed.
	carried, err := carryAnswersForStart(d.SyncAccountAnswers, startSyncPause)
	if err != nil {
		log.Printf("tmux: account answers: %s", logtext.Text(err.Error(), logErrorMax))
	}
	if carried.LostRace > 0 {
		log.Printf("tmux: account answers: %d state file(s) not written before a session starts in %s; on one of those accounts it may stop on the folder-trust dialog",
			carried.LostRace, logtext.Text(string(spec.Cwd), logErrorMax))
	}

	args := append([]string{
		"new-session", "-d", "-s", name, "-c", string(spec.Cwd), "--",
	}, argv...)
	// muster #269: whether the remote-control flag really goes on the command
	// line (finishStarted).
	launchRC := "0"
	for _, a := range argv {
		if a == "--remote-control" {
			launchRC = "1"
			break
		}
	}
	attempt := idemAttempt{
		Mark: mark, Name: name, SessionID: sessionID, At: d.now(), EnvPath: envPath, RecordPath: recordPath,
		Agent: string(spec.Agent), Model: spec.Model, Effort: spec.Effort,
		SurfaceRequested: spec.RemoteControl == nil || *spec.RemoteControl,
		Delivery:         req.DeliveryID,
		PromptCarried:    spec.Prompt != "",
		Resume:           spec.Resume, ConversationId: spec.ConversationId,
		Marker: sanitizeName(spec.Marker), MarkerApplied: markerApplied,
		PermissionMode: spec.PermissionMode, TrustCwd: spec.TrustCwd, Consents: spec.Consents,
		LaunchRemoteControl: launchRC, Credential: credentialIdentity(spec.Env),
		Confined: spec.Sandbox != nil,
	}
	if waiting != nil {
		attempt.NextTurnDir = waiting.id
	}
	if account != "" {
		attempt.Account = filepath.Base(account)
	} else if bound.id == primaryAccountID {
		attempt.Account = primaryAccountID
	}
	// Intent first, immediately before the call: a pending record means
	// new-session may have been asked. A crash from here on leaves one, which
	// the next call resolves by looking rather than guessing. When it cannot be
	// written, nothing is asked.
	if err := d.idem.attempt(key, string(spec.Cwd), req.BodyDigest, spec.Labels, attempt); err != nil {
		d.mods.abandon(id)
		if envPath != "" {
			_ = os.Remove(envPath)
		}
		return fleet.Session{}, fmt.Errorf("create: recording intent: %w", err)
	}
	// muster #450: the one step of a create that has been seen to take most of
	// its time. Noted whether or not it succeeds — a create that failed after 27 s
	// in the terminal is exactly the line someone will read. A no-op unless the
	// request asked for its phases (driver.NotePhase).
	terminalStart := time.Now()
	// muster #717: a context that has already ended asks the multiplexer
	// nothing, so a failure after it cannot have started a session.
	asked := ctx.Err() == nil
	_, newSessionErr := d.newSession(ctx, name, args)
	driver.NotePhase(ctx, "terminal", terminalStart)
	if newSessionErr != nil {
		switch classifyStart(ctx, asked, newSessionErr) {
		case startUnknown:
			// muster #757: the session may have started. The key stays, and so
			// does everything that session would need: a retry settles it.
			d.idem.unknown(key, mark)
			keepID = true // muster #873: the session may still appear
			// muster #637: settle the credential record without removing it, so
			// a later listing decides, rather than delete a token a live
			// session may be holding.
			if credential != nil {
				credential.Leave()
			}
			// muster #717: the same doubt covers this create's directories. They
			// stay, and the sweep removes them once no session is started with them.
			sandboxOK, agentSpecKept, statusRelayKept = true, true, true
			// muster #749: and the hooks' directory, which it points at.
			nextTurnKept = true
			// The staged environment is the session's variables, read by its
			// shell: it stays until the key is settled. Outside the state
			// directory nothing would ever find it again, so it goes as usual.
			if envPath != "" && !d.keepsStagedEnv(envPath) {
				// No capture here: the adopting create starts one.
				d.beginEnvironment(id, envPath, "")
				go d.withdrawStagedEnv(envPath)
			}
			return fleet.Session{}, d.createOutcomeUnknown(
				"the multiplexer gave no answer, so whether the session started is not known", 0, false)

		case startDuplicate:
			// muster #757: the name may be held by an earlier attempt's own
			// session, which arrived late. This call started nothing.
			d.mods.abandon(id)
			if envPath != "" {
				_ = os.Remove(envPath)
			}
			if prior != nil {
				keepID = true // muster #873: an earlier attempt's session holds it
				look, cancelLook := context.WithTimeout(context.WithoutCancel(ctx), createFinishTimeout)
				defer cancelLook()
				hit, err := d.lookForStarted(look, *prior)
				if err != nil {
					d.idem.drop(key, mark)
					return fleet.Session{}, d.createOutcomeUnknown(
						"the recorded session name is taken and the sessions could not be read", 0, false)
				}
				if hit != nil {
					d.idem.drop(key, mark)
					return d.adoptStarted(look, req, key, *prior, hit, spec)
				}
			}
			// Nothing was started, so this attempt's directories go (the defers).
			if d.idem.drop(key, mark) > 0 {
				return fleet.Session{}, d.createOutcomeUnknown(
					"the recorded session name is taken by a session this key did not start", 0, false)
			}
			return fleet.Session{}, fmt.Errorf("create: %w", newSessionErr)

		default:
			// Nothing was started. The key is freed, unless an earlier attempt's
			// outcome is still unsettled.
			d.mods.abandon(id)
			keepID = d.idem.drop(key, mark) > 0
			// The staged file is certain to have no reader, and may hold a
			// credential, so it goes now.
			if envPath != "" {
				_ = os.Remove(envPath)
			}
			return fleet.Session{}, fmt.Errorf("create: %w", newSessionErr)
		}
	}
	// The session started: settle its credential, and end any earlier holder of
	// the same name (muster #637).
	if credential != nil {
		credential.Keep()
	}
	keepID = true
	sandboxOK = true
	agentSpecKept = true
	statusRelayKept = true
	nextTurnKept = true // muster #749
	// The server may be new; do not let a health read keep reporting "no
	// server" for the rest of the cache window (muster #336).
	d.forgetServerContext()
	d.beginEnvironment(id, envPath, recordPath)
	// Started here, not at the end: it is what ends the entry just made for the
	// record, and a return in between would leave that behind.
	if recordPath != "" {
		go d.captureEnvironment(recordPath)
	}
	if envPath != "" {
		// The wrapper unlinks it the moment it has read it. This is the case
		// where it never does — the shell died or is still starting — and a
		// file of values must not wait for it without end. A shell that arrives
		// later does not start the agent (muster #836).
		go d.withdrawStagedEnv(envPath)
	}
	if prior != nil {
		for _, a := range prior.Attempts {
			// A file under the same path is this call's own.
			if a.EnvPath != envPath {
				d.removeAttemptFiles(a)
			}
		}
	}
	d.finishStarted(ctx, name, attempt)
	// #185: the process exists now, so the module can be asked to attach —
	// asynchronously; this create's response never waits on it.
	d.mods.launched(id)

	ref := fleet.SessionRef{Machine: d.machine, ID: id, Name: name}
	// Written before the key is marked complete (muster #757), so a repeat that
	// finds the key complete finds these.
	d.noteStartFacts(id, name, string(spec.Cwd), attempt, attempt.PromptCarried, "", false, createRun{})
	// muster #751: the call whose prompt this session is handed, which is what a
	// later repeat may name as having delivered.
	deliveredBy := ""
	if attempt.PromptCarried {
		deliveredBy = req.DeliveryID
	}
	accountID, accountDigest := d.runningAccount(attempt.Account, attempt.Credential)
	if err := d.idem.complete(key, ref, deliveredBy, accountID, accountDigest); err != nil {
		if attempt.PromptCarried {
			// Nothing will type it now: the delivery below is never started.
			d.notePromptDelivered(id, req.DeliveryID, fleet.OutcomeRefused, adoptedPromptEvidence)
		}
		return fleet.Session{}, fmt.Errorf("create: recording result: %w", err)
	}

	// The step that answers a boot question runs whenever there is something for
	// it to do: work to deliver once the session is ready, or a consent to spend
	// on a question standing in front of it. A create carrying ONLY a consent —
	// no prompt, no trustCwd — used to skip it, so its 201 came back and the
	// question stayed on screen (muster #211). It returns as soon as the
	// composer is ready, so a consent with no question to meet costs one poll.
	if spec.Prompt != "" || spec.TrustCwd || len(spec.Consents) > 0 {
		go d.settleNewSession(req, ref, built)
	}
	rec, found := d.createRecordFor(id, string(spec.Cwd))
	pins, surface, prompt := sessionFactsFor(rec, found, name)
	// muster #102: the identity this call just asserted, read back from
	// the same durable record noteAssertedName just wrote above — honestly
	// unresolved, since nothing has read this session back yet and this
	// cannot claim the runtime carries it (that claim is List's to make, on
	// a later read). Same "one fact, not two that can drift" property
	// noteCreateRecord's own comment states for pins/surface/prompt above,
	// and shared with the idempotent-replay answers through replayOf.
	return fleet.Session{
		SessionRef: ref, Cwd: spec.Cwd,
		Account: accountID, AccountDigest: accountDigest,
		Pins: pins, RuntimeSurface: surface, PromptDelivery: prompt,
		Conversation:      conversationCapturedRef(spec.ConversationId),
		IdentityAssertion: d.identityAssertionForCreate(id),
		Marker:            d.markerForCreate(id),
	}, nil
}

// claudeCodeCommand is the default CommandBuilder.
//
// Note what is absent: the prompt. It is delivered after the session is up
// (see Create) precisely so it stays out of this argv.
//
// # Why the remote-control flags are here by default
//
// They were missing, and their absence was invisible at creation: the session
// started, listed, read and drove perfectly, and was simply unreachable from
// any remote client. That is most of the value of creating one remotely in the
// first place — a session you must be sitting at the machine to use is a
// session you could have created by sitting at the machine.
//
// The binding is keyed on spec.Name, which Create has already resolved to the
// canonical string. The session name, the remote-control binding and the
// agent's own name are therefore the SAME string from birth, which is what
// makes a session findable by the one identifier every surface shows.
func claudeCodeCommand(spec fleet.SessionSpec, contextFile string) []string {
	argv := []string{"claude"}
	// A pin is data from a caller and lands in this argv beside real flags. A
	// value beginning with "-" is therefore not a value at all — the agent CLI
	// reads it as another flag, and a create grant becomes "run the agent with
	// arguments of my choosing". Nothing rejected these before; safeArgvValue
	// is applied to every caller-supplied element from here down.
	if spec.Resume != "" && safeArgvValue(string(spec.Resume)) {
		argv = append(argv, "--resume", spec.Resume)
	}
	// #224: the mirror of --resume above — a caller-chosen id to START a
	// conversation under, rather than one to continue. Create refuses the
	// combination of the two before argv is ever built (see the mutual-
	// exclusion check there), so at most one of these two ever appends.
	if spec.ConversationId != "" && safeArgvValue(spec.ConversationId) {
		argv = append(argv, "--session-id", spec.ConversationId)
	}
	// # Resuming pins the bridge the transcript remembers (#48)
	//
	// `--resume` and `--remote-control` interact in a way that only shows up
	// after something invalidates control channels fleet-wide. The transcript
	// records the channel id the session was bound to; resuming it makes the
	// runtime retry THAT id rather than mint a new one. If the id was orphaned
	// — a multiplexer death, a machine restart, anything that ends the old
	// worker — the retry can fail, and a session that resumed its conversation
	// perfectly comes back unreachable from outside.
	//
	// Measured: 63 sessions lost at once, 67 rebuilt with resume plus a
	// remote-control binding, 37 with no live channel. Retrying by hand
	// recovered 25 of them; 12 were refused permanently, the server having
	// archived the session — and for those the only way to mint a new channel
	// is to start WITHOUT `--resume`, which costs the conversation.
	//
	// Nothing here can prevent that; the trade is the caller's. What this
	// driver now does is stop hiding it: the runtime's own view of the channel
	// is reported as SessionState.ControlChannel (controlchannel.go), so a
	// supervisor can find the affected sessions by reading state instead of
	// grepping panes.
	//
	// Nil means "whatever a first-class session gets", which on this
	// substrate is enabled — an unaware caller must not silently receive the
	// second-class shape. Only an explicit false opts out.
	if spec.RemoteControl == nil || *spec.RemoteControl {
		if spec.Name != "" {
			argv = append(argv, "--remote-control", spec.Name, "-n", spec.Name)
		}
	}
	if spec.Agent != "" && safeArgvValue(string(spec.Agent)) {
		argv = append(argv, "--agent", string(spec.Agent))
	}
	if spec.Model != "" && safeArgvValue(spec.Model) {
		argv = append(argv, "--model", spec.Model)
	}
	if spec.Effort != "" && safeArgvValue(spec.Effort) {
		argv = append(argv, "--effort", spec.Effort)
	}
	if spec.PermissionMode == fleet.PermissionModeBypass {
		argv = append(argv, "--dangerously-skip-permissions")
	} else if fleet.ValidCreatePermissionMode(spec.PermissionMode) {
		// muster #329: the other four are the CLI's own --permission-mode
		// values, spelled the same way the runtime's indicator is read back
		// (permissionmode.go). The value is one of four fixed literals, so it
		// needs no safeArgvValue check.
		argv = append(argv, "--permission-mode", spec.PermissionMode)
	}
	// muster #247/#254: launch-time settings, for any mode. The pairing of mode
	// and keys ValidateLaunchSettings enforces at Create is repeated here, so
	// this builder can never emit keys outside the boundary even if called with
	// an unvalidated spec — an invalid pairing emits nothing. Compact JSON is
	// one argv element beginning with "{", so it cannot be read as a flag.
	if settings, err := fleet.ValidateLaunchSettings(spec.PermissionMode, spec.Settings); err == nil && settings != "" {
		argv = append(argv, "--settings", settings)
	}
	// muster #392: a session whose configuration is only what the create names.
	// `project` is the narrowest source set the CLI takes that still reads the
	// working directory's own settings: it drops the user layer (hooks, plugins,
	// permission rules, enabled tools) and the per-machine local layer. The
	// create's own --settings, --mcp-config and --append-system-prompt-file are
	// not settings sources and keep working. --strict-mcp-config then drops every
	// tool server not listed in an --mcp-config below, the user's own included.
	// An --agent defined only at user level is not found under this set (the CLI
	// says so and exits, which is visible rather than a degraded session).
	if spec.IsolateConfiguration {
		argv = append(argv, "--setting-sources", "project", "--strict-mcp-config")
	}
	for _, path := range spec.McpConfig {
		// Repeated rather than joined: the flag takes one path per occurrence,
		// and a joined list would be handed to the runtime as a single
		// filename containing a separator — a failure that surfaces as a
		// session missing its tools rather than as an error anyone can read.
		if safeArgvValue(string(path)) {
			argv = append(argv, "--mcp-config", string(path))
		}
	}
	if contextFile != "" {
		argv = append(argv, "--append-system-prompt-file", contextFile)
	}
	return argv
}

// validateMcpConfig refuses a create rather than starting a session that will
// come up without the tools it was asked for.
//
// # Why an unreadable path is a refusal and not a warning
//
// The runtime starts, fails to load the file, and presents a session that looks
// perfectly healthy: it lists, it reads, it accepts input. What it cannot do is
// the work it was created for, and nothing about it says so — the same shape as
// a session started without the environment holding its credentials, which is
// already refused here in the same words. A 201 for a session that is quietly
// not what was asked for is worse than an error at the call site.
//
// Contents are deliberately not read. A driver that parsed these would be
// deciding what a session may talk to, which is a supervisor's judgement (§1).
func validateMcpConfig(paths []fleet.AbsolutePath) error {
	for _, p := range paths {
		path := string(p)
		if path == "" {
			return errors.New("mcpConfig contains an empty path")
		}
		if !safeArgvValue(path) {
			return fmt.Errorf("mcpConfig %q would be read as a flag by the agent, not as a path", path)
		}
		if !filepath.IsAbs(path) {
			return fmt.Errorf("mcpConfig %q must be absolute; this service does not "+
				"resolve a path against a working directory it does not share", path)
		}
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("mcpConfig %q cannot be read here (%v); refusing rather than "+
				"starting a session that will come up without the tools it was created for", path, err)
		}
		_ = f.Close()
	}
	return nil
}

// safeArgvValue reports whether a caller-supplied value may be passed as an
// argv element.
//
// It answers one question: can this be mistaken for a flag? A leading "-" is
// the whole hazard — the agent CLI would read it as an option rather than as
// the value of the option before it, so a `model` of "--dangerously-skip-
// permissions" starts a session nobody asked for. The rest of the character set
// is left alone on purpose: these values never traverse a shell (the argv is
// exec'd directly, and the login wrap binds it as positional parameters), so
// quoting hazards do not arise and a stricter filter would only reject
// legitimate names this driver has no business vetting.
//
// Empty is not safe either: an empty element would silently pair the flag with
// whatever follows it.
func safeArgvValue(v string) bool {
	return v != "" && !strings.HasPrefix(v, "-")
}

// Respond answers a prompt the session is blocked on (§3).
//
// # It refuses when nothing is being asked
//
// A keypress delivered to a session that is not at a prompt lands in whatever
// that session was doing. Unlike a message — which at worst appears in a
// composer where a human can see and delete it — a stray keypress is consumed
// invisibly, and "Enter" against a composer holding a half-typed thought
// submits it.
//
// So this checks for a prompt first and refuses otherwise, which is §2.4's
// reasoning applied to control rather than to text.
//
// # Why this operation had to exist
//
// Three real prompts in one session made the case: a folder-trust question on
// every newly created session, a resume-from-summary question on a session
// being reattached, and a menu inside a running conversation. None could be
// answered through send(), because send() is built to guarantee it never
// produces a keystroke. A supervisor could start an agent and then not get
// past its first question — which is how a fleet loses a session to a dialog
// nobody can reach.
func (d *Driver) Respond(ctx context.Context, req fleet.Request, ref fleet.SessionRef, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	// muster #828: a change the multiplexer did not answer is `unknown`.
	return unansweredAsReceipt(d.answerDialog(ctx, req, ref, resp, nil))
}

// dialogGuard is a condition of the service's own on an answer it gives by
// itself. It is asked about the row and the prompt of the capture the key will
// be sent on, after the nonce matched and before any key. A reason other than ""
// refuses the answer with it.
type dialogGuard func(row paneRow, prompt *fleet.SessionPrompt, shape menuShape) string

// answerDialog is Respond's body. guard is nil for a caller's own answer.
func (d *Driver) answerDialog(ctx context.Context, req fleet.Request, ref fleet.SessionRef, resp fleet.Response, guard dialogGuard) (fleet.DeliveryReceipt, error) {
	// Terminal path v2 / D4 — see Send's identical acquisition, and
	// lockComposerOpsCtx's own doc comment for why the caller's ctx governs
	// the wait rather than a bare, uninterruptible Lock(). Answering a
	// dialog is exactly the call this matters most for: it must not queue
	// for seconds behind an unrelated, unconfirmable send on the same
	// session.
	// #180 M4: a respond takes priority — a send holding the lock gives it
	// up at its next safe point, because the dialog this respond answers is
	// exactly what that send cannot get past.
	unlockComposer, lockOK := d.lockComposerPreempting(ctx, ref.ID)
	if !lockOK {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  composerBusyReason(""),
		}, nil
	}
	defer unlockComposer()

	ctx, cancel := d.bounded(ctx)
	defer cancel()

	rows, captures, err := d.enumerateScreenOf(ctx, driver.PassVerb, ref.ID)
	if err != nil {
		return fleet.DeliveryReceipt{}, err
	}
	var target *paneRow
	for i := range rows {
		if rows[i].session == ref.ID {
			target = &rows[i]
			break
		}
	}
	if target == nil {
		return d.noSuchSessionReceipt(ctx, rows, ref.ID), nil
	}
	if target.dead {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "session process has exited"}, nil
	}

	screenNow := captures[target.paneID].screen()
	// The same reading the state published its prompt from (muster#467).
	before, shape := readPrompt(screenNow)
	// A state read had reported a prompt on this session, and this capture shows
	// none. Two captures of one screen cannot disagree, so the screen moved
	// between them: the dialog was answered or dropped, or a capture caught the
	// runtime partway through repainting it. A repaint is over in well under a
	// second and a dialog that is really gone stays gone, so reading again a few
	// times separates the two without sending a key; only when every read agrees
	// is it refused, and then with the disagreement named (below).
	seen, wasReported := d.reportedPrompt(ref.ID)
	rereads := 0
	if before == nil && wasReported {
		for rereads < respondRereads && before == nil {
			select {
			case <-ctx.Done():
				return fleet.DeliveryReceipt{}, ctx.Err()
			case <-time.After(respondRereadInterval):
			}
			rereads++
			if sc, ok := d.captureForClassify(ctx, target.paneID); ok {
				screenNow = sc
				before, shape = readPrompt(sc)
			}
		}
	}
	unnumbered := shape.unnumbered
	if before == nil {
		// muster#215: the feedback-draft card over a composer row that holds
		// text is not a prompt (a digit would be appended to that text), and the
		// two refusals below would call it "not waiting on a prompt" or claim
		// there is no composer. Name it.
		if reason, isCard := feedbackNoticeRefusal(screenNow); isCard {
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, nil
		}
		// muster#467: a state read had reported a prompt within the last couple of
		// minutes and this read, repeated, finds none. That is not "nothing is
		// being asked" — something was, a moment ago — and a client that drew
		// buttons from that state needs to be told the buttons are stale rather
		// than that its session was never waiting. The refusal itself stays: with
		// nothing on screen to answer, a key would land in whatever is there now.
		disagreement := ""
		if wasReported {
			what := "a prompt"
			if seen.kind != "" {
				what += " (" + string(seen.kind) + ")"
			}
			disagreement = "the state read of this session reported " + what + " " +
				d.now().Sub(seen.at).Round(time.Second).String() + " ago, but this read of the screen, " +
				"taken now and repeated " + strconv.Itoa(rereads) + " more time(s), finds none: the " +
				"prompt has gone since that read, or the screen could not be read as that prompt. " +
				"No key was sent; read the state again and answer the prompt it reports, if any. "
		}
		// muster #64: this refusal fires whenever the screen has no
		// structured prompt this driver recognises — which is right and
		// common (nothing is being asked) but was worded as though that
		// were the only possibility. A full-screen interface with no
		// composer either paints exactly the same way, and there "a
		// keypress would be consumed by whatever it is doing instead" is
		// false: what it is doing is waiting for that keypress.
		//
		// A composer being present settles it: the runtime is doing
		// something ordinary (idle, or a human mid-message), definitely
		// not blocked on an unrecognised full-screen prompt, since that
		// shape has no composer of its own to paint. A composerClipped
		// screen counts as present too (muster#134) — this driver's
		// capture not reaching the top of the composer is still positive
		// evidence a composer is painted there at all, which is the only
		// thing this check needs.
		if _, scan := composerText(screenNow); scan != composerAbsent {
			return fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeRefused,
				Reason: disagreement + "session is not waiting on a prompt; a keypress would be " +
					"consumed by whatever it is doing instead",
			}, nil
		}
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: disagreement + "no recognised prompt is on screen, and no composer either. If " +
				"the runtime is not asking anything, this refusal is the correct " +
				"one. If it is — a full-screen interface this driver did not " +
				"recognise as a structured prompt — respond() cannot answer it: " +
				"there is no option list or nonce here to answer against. keys() " +
				"can still reach the screen directly (deliversRawKeys: true)",
		}, nil
	}

	// A stale nonce means the caller is answering a question that is no
	// longer on screen. Submitting by index anyway would answer a DIFFERENT
	// question — and the two boot prompts on this substrate put the safe
	// option at different indices, so that is not a theoretical harm.
	if resp.Nonce != "" && resp.Nonce != before.Nonce {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "the prompt changed since it was read; answering by index now " +
				"would answer a different question",
		}, nil
	}
	if resp.Choice > len(before.Options) {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  "no such option on this prompt",
		}, nil
	}
	if guard != nil {
		if reason := guard(*target, before, shape); reason != "" {
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, nil
		}
	}

	// muster#176: a multi-select question is answered with a set, and
	// only a multi-select question is. Everything here is decided from the
	// screen already read, before any key is sent.
	if err := resp.Validate(); err != nil {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: err.Error()}, nil
	}
	// muster#215: the runtime's feedback-draft card is answered by its own
	// keys, not by an option's number, and refuses most of what a menu accepts.
	// Everything about it is decided in one place.
	if shape.shortcuts != nil {
		return d.answerFeedbackCard(ctx, target.paneID, before, shape, resp)
	}
	boxes := 0
	if before.MultiSelect && !unnumbered {
		boxes = multiSelectBoxes(before, shape.closed)
	}
	// muster#829: the question card's text field, found by its position.
	field := textFieldRow(before, shape)
	switch {
	case len(resp.Choices) > 0 && boxes == 0:
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "choices answers a multi-select question, and this prompt is not " +
				"recognised as one (prompt.multiSelect is not set); answer it with choice",
		}, nil
	case len(resp.Choices) > 0 || (resp.Text != nil && boxes > 0):
		// muster#206: on a multi-select question the free-text row is one
		// of the rows the boxes' own walk passes, so text rides the same path
		// — with or without boxes to tick alongside it.
		return d.answerMultiSelect(ctx, target, before, boxes, shape.closed, resp)
	case boxes > 0 && !resp.Cancel && (resp.Choice <= boxes || resp.Choice == field):
		// Measured: on a checkbox row a digit flips that one box and C-m
		// flips the highlighted one, and neither moves the dialog on. So a
		// single choice — or "accept the highlighted option" — answers
		// nothing, and before this refusal it was reported as submitted,
		// because the flipped tick changed the nonce.
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "this is a multi-select question (prompt.multiSelect): a single " +
				"choice, or accepting the highlighted row, would only flip one checkbox " +
				"and answer nothing. Send choices with every option that should end up " +
				"ticked, and text for the free-text row",
		}, nil
	}

	// muster#206: an answer in the caller's own words, through the
	// free-text row. A multi-select question took it above; what reaches here
	// is a single-select one.
	if resp.Text != nil {
		return d.answerFreeText(ctx, target, before, resp)
	}

	// muster#204: a question drawn beside a preview pane takes its
	// answer in two keys, not one — a digit only moves the highlight there —
	// and the two must not be sent together. See answerPreview. Cancel is one
	// key on every layout and stays on the path below.
	if shape.preview && !resp.Cancel {
		return d.answerPreview(ctx, target.paneID, before, shape, resp)
	}

	// # A question card's text field takes the keys (muster#829)
	//
	// With the highlight on it a digit is typed into the field, so the
	// highlight is first walked up to a listed option; Space is typed too, so
	// accepting a filled row is Enter alone, and an empty one is refused —
	// Enter there declines the whole dialog (#206).
	onTextRow := field > 0 && before.Selected == field
	offList := field > 0 && (before.Selected < 1 || before.Selected >= field)
	movedOff := false
	// Taken before the walk moves the highlight: what "accepted" refers to.
	highlighted := before.Selected
	// muster#837: the permission and plan dialogs have rows that take text and
	// are not question cards. typing is read off the screen (the row draws a
	// cursor); notes is the plan dialog's row, known wherever the highlight is.
	typing, notes := field == 0 && shape.typing, 0
	if field == 0 {
		notes = planNotesRow(before)
	}
	switch {
	case resp.Cancel:
	case typing && resp.Choice == 0:
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "the highlight is on a row that is taking typed text (option " +
				strconv.Itoa(before.Selected) + "), so accepting it would hand in whatever it holds; " +
				"no key was sent. Answer with choice",
		}, nil
	case notes > 0 && resp.Choice == notes && isPlanNotesPlaceholder(before.Options[notes-1]):
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "the text row (option " + strconv.Itoa(notes) + ") is empty, so there is nothing " +
				"there to hand in; no key was sent. Choose another option",
		}, nil
	case typing && resp.Choice > 0:
		now, rcpt, err := d.leaveTextRow(ctx, target.paneID, before)
		if err != nil {
			return fleet.DeliveryReceipt{}, err
		}
		if rcpt != nil {
			return *rcpt, nil
		}
		before, movedOff = now, true
	case field == 0:
	case emptyTextRow(before, field) && ((resp.Choice == 0 && onTextRow) || (resp.Choice == field && offList)):
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "the free-text row (option " + strconv.Itoa(field) + ") is empty, so there is " +
				"nothing there to hand in; send text to fill it, or choose a listed option",
		}, nil
	case resp.Choice > 0 && offList:
		now, rcpt, err := d.leaveTextField(ctx, target.paneID, before, field)
		if err != nil {
			return fleet.DeliveryReceipt{}, err
		}
		if rcpt != nil {
			return *rcpt, nil
		}
		before, movedOff = now, true
	}

	// C-m rather than Enter — see confirmLanded for the measurement behind
	// this. A prompt that swallows the keypress leaves the session blocked,
	// which is the failure this operation exists to end.
	//
	// And `Space` before it, for the same reason as the submit in send(): the
	// first keystroke into an idle pane is swallowed when it is Enter, measured
	// 6 of 6. "Accept the highlighted option" is the one branch here that would
	// otherwise send a lone newline into exactly that slot — the `Choice > 0`
	// branch below already leads with a printable digit and never showed the
	// fault, which is itself corroboration. Escape is left alone: what was
	// measured is the Enter case, and guessing past the measurement is how the
	// wrong key ends up shipped.
	//
	// # A choice is the digit ALONE — the confirm is a fallback, not a pair
	//
	// muster#168. This branch used to send the digit and C-m together,
	// on the belief that the C-m either confirmed the digit or landed
	// harmlessly. Measured live on the runtime, a digit alone already commits
	// the answer on every numbered menu tried: a tabbed question of a
	// multi-question dialog (it also ADVANCES to the next tab), that dialog's
	// review confirm widget, and a single-question menu. So the C-m never
	// confirmed anything, and on a tabbed dialog it did harm: sent as one
	// burst on the second of three questions, the pair recorded that question
	// as its highlighted DEFAULT rather than the digit, left the third
	// unanswered, and landed on the review screen — while the nonce changed,
	// so this function reported success for an answer that was not given.
	//
	// So the digit goes alone, once, and nothing follows it. A same-prompt-
	// still-up result is reported as unknown, never retried here: re-sending
	// the digit spends the caller's answer twice, and the second lands in
	// whatever replaced the question the moment the first repaints (see
	// TestTrustConsentIsSpentOnce); a lone C-m confirms the HIGHLIGHTED
	// option, which on a menu where the digit changed nothing is not the one
	// chosen. Both would be a guess past the measurement. The caller holds
	// the unknown receipt and the screen, and can decide.
	//
	// # A menu with no numbers is walked to, then confirmed
	//
	// muster#171, measured on the runtime's unnumbered folder-trust
	// menu: a digit changed nothing (the screen stayed byte-identical), Down
	// moved the highlight, Space changed nothing, and C-m confirmed the
	// highlighted row. So there the choice is delivered as arrow presses,
	// then a READ proving the highlight sits on the chosen row, and only
	// then C-m. If the highlight did not arrive, nothing is confirmed: C-m
	// would accept whichever row it did stop on, which is not the one chosen.
	// A choice that is already highlighted needs no walk and takes the
	// accept-highlighted keys, since Space is measured inert there.
	keys := []string{"Space", "C-m"}
	switch {
	case resp.Cancel:
		keys = []string{"Escape"}
	case resp.Choice > 0 && unnumbered:
		if resp.Choice != before.Selected {
			arrived, reason, err := d.walkHighlight(ctx, target.paneID, before, resp.Choice)
			if err != nil {
				return fleet.DeliveryReceipt{}, fmt.Errorf("respond: %w", err)
			}
			if !arrived {
				return fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown, Reason: reason}, nil
			}
			keys = []string{"C-m"}
		}
	case resp.Choice > 0:
		keys = []string{strconv.Itoa(resp.Choice)}
	case onTextRow:
		keys = []string{"C-m"}
	}
	args := []string{"send-keys", "-t", target.paneID}
	args = append(args, keys...)
	if _, err := d.run(ctx, d.bin, args...); err != nil {
		return fleet.DeliveryReceipt{}, fmt.Errorf("respond: %w", err)
	}

	// Confirm the prompt actually went away. A keypress a prompt swallows
	// leaves the session exactly as stuck as before, and reporting success
	// there is how a supervisor concludes it has cleared something it has
	// not.
	// The one row whose words a stray key can change: see answeredPromptCleared.
	typable := field
	if typable == 0 {
		typable = before.Selected
	}
	cleared := d.answeredPromptCleared(ctx, target.paneID, before, typable)

	answered := "accepted the highlighted option"
	switch {
	case resp.Cancel:
		answered = "cancelled the prompt"
	case resp.Choice > 0:
		answered = "chose option " + strconv.Itoa(resp.Choice)
	}
	named := highlighted
	if resp.Choice > 0 {
		named = resp.Choice
	}
	switch {
	case field > 0 && named == field && !emptyTextRow(before, field):
		// A person's own words: a receipt is not a place to copy them to.
		if !resp.Cancel {
			answered += " (the text already in the free-text row)"
		}
	case named > 0 && named == notes:
		if !isPlanNotesPlaceholder(before.Options[named-1]) && !resp.Cancel {
			answered += " (the text already in the text row)"
		}
	case named > 0 && named <= len(before.Options):
		if words := receiptLabel(before, named, typing && named == highlighted); words != "" {
			answered += " (" + words + ")"
		}
	}
	if movedOff {
		answered += "; moved the highlight off the text field first"
	}
	if resp.Nonce == "" {
		answered += "; answered without a nonce, so nothing verified the prompt " +
			"had not changed since it was read"
	}

	if cleared {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted, Reason: answered}, nil
	}
	return fleet.DeliveryReceipt{
		Outcome: fleet.OutcomeUnknown,
		Reason:  answered + "; the prompt is still on screen, so the keypress may not have registered",
	}, nil
}

// settleNewSession carries a freshly created session from "the process is
// spawned" to "it is doing the work it was created for": it waits for the
// runtime to be ready and then sends §2.1's initial prompt, and — only when the
// caller asked for it — answers the folder-trust question the runtime puts in
// front of that.
//
// # Why this cannot happen inside Create
//
// §2.1 says a spec may carry an initial prompt, and §4.4 says every call is
// bounded by the driver's declared deadline. On this substrate those two do
// not fit: the runtime takes far longer to paint its interface than any sane
// per-call deadline, so a Create that waited would violate its own
// declaration, and a Create that did not wait delivered into a terminal that
// was not listening.
//
// The second is what happened, and it is worse than it sounds. The paste
// landed but the submit keystroke was swallowed during startup, leaving the
// prompt sitting UNSENT in the composer — indistinguishable from a human's
// half-typed message, so every later send to that session was refused in order
// to protect text the session had put there itself. Create manufactured
// exactly the stuck session this driver exists to avoid.
//
// So delivery happens after Create returns, and only once the interface is
// ready to receive. Failure is not silent: the prompt is simply absent, and
// the session's state says what it is doing instead.
//
// # A blocking question is waited THROUGH, not given up on
//
// This loop used to return the moment it saw any prompt, on the reasoning that
// answering one is a decision it does not hold. That reasoning is still right,
// and returning was still wrong: the two are separate acts. A human who answers
// the trust question ten seconds later gets a session that is ready, willing,
// and holding no work — because the instruction it was created with was
// discarded while the modal was up, and nothing anywhere records that it
// existed. Measured on a live fleet: a session parked on that question for two
// days, and the work it was spawned for nowhere.
//
// So a prompt this routine may not answer is now a reason to keep waiting, not
// a reason to stop.
//
// # muster #125: bounded by the session's own lifetime, not a guessed duration
//
// This used to give up after a fixed 90s window, on the theory that a session
// still not ready by then had probably lost its chance. #125 measured the cost
// of that theory being wrong: a session parked on a dialog is answerable in
// ninety seconds or in ten minutes, entirely depending on when a human notices
// it — a duration this service cannot predict and has no business guessing at.
// Racing an arbitrary timer against an unknown human response time discards the
// caller's entire instruction on exactly the sessions most likely to still be
// alive and worth delivering to.
//
// So there is no timer here at all. This loop tries as hard as possible: it
// keeps polling for as long as the session itself exists, and stops only on
// one of three real events — delivered, refused, or the session itself is
// gone (promptReadiness's own `present` signal, confirmed over
// sessionGoneConfirmations consecutive polls so a single listing race is not
// mistaken for a closed session). "The session's own lifetime" is the bound;
// nothing here waits longer than the thing it is waiting on.
//
// # muster #125: an answer to WHY, available DURING the wait
//
// A design that merely retries harder while staying silent trades one
// invisible failure for another — a session that quietly did nothing becomes a
// service that quietly waits, and a human staring at either gets the same
// nothing. So every poll that finds the session still not ready records ITS
// OWN reason on the create record (notePromptPending, below the switch) —
// "still starting", "parked on a folder-trust dialog awaiting a keypress",
// "the composer already holds other text" — not only a static "pending" flag.
// A caller reading the session mid-wait sees a diagnosis, not a mystery; #86's
// terminal-outcome guarantee (never `null`, always a real value once delivery
// is abandoned) is unchanged and sits alongside it, not instead of it.
//
// # muster #126: that reason is now a class too, not only prose
//
// The prose above is exactly what a human reads; it is not something a caller
// can branch on. promptReadiness's readinessCheck.waitingOn carries the SAME
// classification the prose is built from — a dialog is fleet.WaitingPrompt, a
// composer holding other text is fleet.WaitingUnsentInput, no composer
// painted at all is fleet.WaitingStarting — and rides along on the identical
// call to notePromptPending, so PromptDelivery.WaitingOn and Evidence can
// never disagree about the same wait.
func (d *Driver) settleNewSession(req fleet.Request, ref fleet.SessionRef, spec fleet.SessionSpec) {
	ctx := context.Background()

	// One consent, spent once — per kind, because a session can meet more than
	// one boot question on the way up. A question re-read on the next poll,
	// because the keypress has not repainted yet, must not be answered twice:
	// the second digit lands in whatever screen replaced it.
	answered := map[fleet.PromptKind]bool{}
	consecutiveGone := 0
	lastEvidence := ""
	for {
		check := d.promptReadiness(ctx, ref.ID)

		if check.checked && !check.present {
			consecutiveGone++
		} else {
			consecutiveGone = 0
		}
		if consecutiveGone >= sessionGoneConfirmations {
			// #125: the session this delivery targeted is gone, so nothing
			// will ever become ready to receive it — that is a real, terminal
			// answer, not a reason to keep polling a session that no longer
			// exists. #86's own rule still applies: resolved as unknown, never
			// left unresolved, because nothing DECLINED this delivery, the
			// target simply stopped existing first.
			if spec.Prompt != "" {
				d.counters.incr(counterInitialPromptSessionGone)
				d.notePromptDelivered(ref.ID, req.DeliveryID, fleet.OutcomeUnknown,
					"the session no longer exists; it ended before this driver "+
						"could deliver the prompt it was created with")
			}
			return
		}

		blocking := check.blocking
		// An unclassified screen may still be one this driver can identify —
		// not from what it says, but from what this driver did to produce it.
		// See acceptanceScreen.
		if blocking != nil && blocking.Kind == "" && acceptanceScreen(spec, blocking) {
			blocking.Kind = fleet.PromptBypassAcceptance
		}
		switch {
		case blocking != nil && spec.ConsentsTo(blocking.Kind) && !answered[blocking.Kind]:
			// The caller described this session in the create request — its
			// working directory, its permission mode — and consented, in the
			// same request, to the runtime's boot question about what it
			// described. The decision is the caller's; this is only its
			// execution, which is the line prompt.go draws when it says a
			// service that decided what to answer would have become a
			// supervisor.
			if choice, ok := affirmativeOption(blocking); ok {
				answered[blocking.Kind] = true
				_, _ = d.Respond(ctx, req, ref, fleet.Response{
					Choice: choice, Nonce: blocking.Nonce,
				})
			}
		case check.ready:
			if spec.Prompt != "" {
				if resolved, wait := d.deliverInitialPrompt(ctx, req, ref, spec.Prompt); !resolved {
					// #711: the screen changed under the delivery — Send
					// refused before writing anything, and the cause is one
					// this loop already waits out (a dialog drawn after this
					// very readiness read, a composer that has not painted,
					// other text in it). deliverInitialPrompt has already
					// recorded the reason as pending; carry it as
					// lastEvidence so the next poll does not write it again,
					// and fall through to the sleep and poll again. `break`
					// leaves the switch, not the loop.
					lastEvidence = wait.reason
					break
				}
			}
			return
		default:
			// Still waiting. #125's live half: record WHY, not only THAT —
			// only on change, so a long wait costs one write per state
			// transition, not one every promptPollInterval.
			if spec.Prompt != "" && check.reason != "" && check.reason != lastEvidence {
				d.notePromptPending(ref.ID, check.waitingOn, check.reason)
				lastEvidence = check.reason
			}
		}
		time.Sleep(promptPollInterval)
	}
}

// deliverInitialPrompt sends §2.1's initial prompt and, unlike the single
// discarded call this replaced, does something with what Send tells it.
//
// # What this receipt could never do before
//
// Create already returned 201 by the time this runs, so nobody is waiting on
// this specific call the way an ordinary caller waits on Send's HTTP
// response. That is what made the old `_, _ = d.Send(...)` different from
// every other place this driver ignores nothing: it was not indifference to
// a receipt, it was the one receipt with no possible reader. #44 measured
// what that cost — 3 of 5 multi-line initial prompts stranded in a single
// run, all recovered by a human who happened to read the session's own
// state and call the resume path, none of the six ever told without being
// asked.
//
// # One retry, inside the window, through the path already proven correct
//
// #44's own measurement is why this is a retry and not a redesign: every
// strand in that run cleared on the very next attempt, seconds later, with
// nothing different but time — consistent with a busy machine's repaint
// racing the submit keystroke, worse as load grows, not a defect in the
// delivery logic. And a retry already has somewhere honest to go: Send's
// first attempt calls noteStranded on any unconfirmed outcome, exactly as it
// does for a caller-initiated send, so a second Send with ResumeIfStranded
// walks the same recovery path a human used by hand — the identical
// mechanism, not a parallel one built for this call site.
//
// A retry that silently succeeds would hide the one number #44 says matters:
// how often this needs to happen at all. counterInitialPromptRetried is
// incremented on every retry regardless of its outcome, so a machine
// clearing every strand on retry still shows up in the count — that rate is
// the load signal, not something to launder away by only counting failures.
//
// # Which path carries the first attempt (#368)
//
// The first attempt is `auto`: while the session's delivery lane is live at the
// moment of sending, the lane carries the launch prompt, and the terminal
// carries it only when the lane is not up. Until #368 both attempts were pinned
// to the terminal (#184), on the strength of two reasons, and neither survives
// #257. The prompt is a user turn on the lane exactly as it is in the composer,
// so authority is not a reason; and `auto` no longer tries a peer-message path, whose authority and
// unconfirmable write the pin kept the creator's instruction away from. Measured with the pin still in place: the
// lane read live about a second after create, the prompt was typed into the
// composer anyway, stranded there, and a person had to discard it and send it
// again three minutes later.
//
// What the pin also bought was a retry that cannot deliver the text twice, and
// that is kept in two places instead of one. The retry is still pinned to the
// terminal and still a resume, so it can only finish what the terminal's own
// stranded record holds. And an attempt the lane carried is never retried at
// all: if the lane wrote it and could not confirm it, the module ledger already
// holds that text and would answer a retry "not sent again" without writing
// anything, so retrying could only restate the first answer. The prompt is
// resolved unknown with the lane's own reason instead, for a person to read
// the session's transcript.
//
// # What still reaches #11 unchanged, and what does not
//
// noteStranded's record lives in d.stranded, which #11 already tracks as
// in-memory and restart-fragile. This function adds no new writer to that
// map — both the first attempt and the retry go through the same Send this
// driver's other callers already use, so this call site is not a third
// writer of anything. What it DOES do is call Send up to twice where the
// discarded version called it once, so a machine under exactly the load
// pattern #44 measured now writes that entry twice as often on the losing
// side of the race before either clearing it (resumeIfStranded's own
// forgetStranded) or giving up. That is a real cost of retrying and is
// recorded here rather than left for #11 to discover on its own.
//
// # Why the second failure is a log line and a counter, not a new event kind
//
// events.go's EventKind is `api-http.md §4`'s closed, normative set, and this
// driver has no channel into the hub outside the subscription engine's own
// poll-diff loop (internal/service/events.go). Inventing a delivery-specific
// event here would mean a spec change and a new cross-package wire this
// function has no business owning. It is also not the only way a
// subscriber learns: the composer is, physically, still holding the text,
// so the very next classify of this pane reports `waiting_input` with
// `WaitingOn: unsent-input` — the same read #44 measured working 6 times out
// of 6 for detection — and the subscription engine already emits
// `session.state` the moment that status differs from what a live
// subscriber last saw, with no code added here. What was missing was never
// the detection path; it was that Create's caller has no reason to be
// looking. counterInitialPromptStranded and the log line exist for the
// caller who is not subscribed and never will be — an operator asking
// afterwards "did this happen, how often" — which is exactly the shape #9
// describes wanting and not having.
func (d *Driver) deliverInitialPrompt(ctx context.Context, req fleet.Request, ref fleet.SessionRef, prompt string) (resolved bool, wait readinessCheck) {
	// #368: `auto`, so a lane that is live right now carries the launch prompt
	// and the terminal does only when it is not (see "Which path carries the
	// first attempt" above). LiveLaneOnly stays false on purpose (#257): a lane
	// that declines before it wrote anything hands the prompt to the terminal
	// rather than refusing a creator's launch instruction.
	// muster #938: a create names no earlier run, so whatever its request says
	// about one does not bind the prompt's write.
	req.Expect = fleet.Expectation{}
	// muster #951: what the service found about the create's caller travels with
	// the prompt, however long it waited, so a prompt that begins with "/" is
	// delivered for a person's own turn and refused for anyone else (#180).
	own := driver.SendOptions{Submit: true, HumanRelay: req.HumanRelay, HumanRelayPerson: req.HumanRelayPerson}
	first := own
	first.Route = fleet.RouteAuto
	receipt, err := d.Send(ctx, req, ref, prompt, first)
	if errors.Is(err, driver.ErrSessionNotReady) {
		// muster #979: the session's delivery lane is still coming up and Send
		// wrote nothing on any path, so this is a wait, not an answer. Leave the
		// prompt PENDING with the lane's own words and let settleNewSession try
		// again: the lane carries it once it is live, and the terminal does once
		// the attach poll gives up (awaitLaneUp then lets the send through). A
		// lane that never comes up can therefore delay the prompt by the whole
		// attach window. The next attempt is built here from the same request,
		// so a person's proof still goes with the prompt (#951).
		w := readinessCheck{checked: true, present: true, waitingOn: fleet.WaitingStarting, reason: err.Error()}
		d.notePromptPending(ref.ID, w.waitingOn, w.reason)
		return false, w
	}
	if err != nil {
		// A transport-level error Send itself already wraps and named. #86:
		// resolved as unknown, not refused — nothing declined this delivery,
		// the attempt itself failed.
		d.notePromptDelivered(ref.ID, req.DeliveryID, fleet.OutcomeUnknown, err.Error())
		return true, readinessCheck{}
	}
	if receipt.Outcome == fleet.OutcomeRefused {
		// #711: Send refuses the prompt before writing anything when the
		// screen is not ready to receive it — a startup dialog, no composer
		// painted yet, other text already in the composer. That refusal is
		// not a decision about the prompt: it is the very not-ready state
		// promptReadiness already reports, observed a few milliseconds later,
		// because the screen can change between settleNewSession's own
		// readiness read and Send's. Re-read readiness and, when the cause is
		// one this loop already waits out, leave the prompt PENDING with that
		// reason and let the poll loop deliver it once the session is ready,
		// rather than recording a refusal that was really "not yet".
		//
		// The refusal's prose is never matched: readiness is the
		// machine-readable source, and re-reading it covers a refusal from
		// either delivery path (the terminal and the live lane both go
		// through Send). A refusal for any OTHER cause — the session gone,
		// the target never there, a transport fault — is not waitable, falls
		// through below, and is recorded final exactly as before.
		if w := d.promptReadiness(ctx, ref.ID); w.checked && w.present && !w.ready && waitablePromptRefusal(w.waitingOn) {
			d.notePromptPending(ref.ID, w.waitingOn, w.reason)
			return false, w
		}
	}
	if receipt.Outcome != fleet.OutcomeUnknown {
		// Delivered and confirmed, or refused outright — not this call's
		// problem to retry into. #86: resolved with the receipt's own
		// outcome and reason, the same pair send() itself would have
		// answered with had anyone been waiting on this specific call.
		evidence := receipt.Reason
		if evidence == "" {
			evidence = "the driver confirmed the agent received the create-time prompt"
		}
		d.notePromptDelivered(ref.ID, req.DeliveryID, receipt.Outcome, evidence)
		return true, readinessCheck{}
	}

	if module := receipt.ModuleOf(); module != "" {
		// #368: the lane wrote the prompt and could not confirm it. Nothing is
		// in the composer to resume, and the module ledger holds this text, so a
		// second Send would write nothing and answer what this one already did.
		// Resolve it with the lane's own words and stop — never a retry that
		// could be read as a second delivery.
		d.counters.incr(counterInitialPromptLaneUnconfirmed)
		log.Printf("tmux: initial prompt written to delivery module %q's lane and not confirmed session=%s machine=%s",
			module, logSessionID(ref.ID), d.machine)
		d.notePromptDelivered(ref.ID, req.DeliveryID, fleet.OutcomeUnknown, receipt.Reason)
		return true, readinessCheck{}
	}

	d.counters.incr(counterInitialPromptRetried)
	// The retry is pinned to the terminal, and is a resume: composer-shaped, so
	// no lane is ever offered it, and it can only finish what the terminal's own
	// stranded record holds (#184's reason for the pin, kept here).
	resume := own
	resume.ResumeIfStranded, resume.Route = true, fleet.RouteTerminal
	retry, err := d.Send(ctx, req, ref, prompt, resume)
	// #101: the resume path used to report `submitted` unconditionally, which
	// is why this compared against it. It now confirms the submit the same
	// way the first attempt does and reports `queued` on the same evidence
	// (§4.3 — this substrate cannot observe agent receipt on either path).
	// Comparing against `queued` here keeps this call site in step with that
	// contract instead of silently degrading to "always retry failed" the
	// moment resume stopped over-claiming.
	if err == nil && retry.Outcome == fleet.OutcomeQueued {
		// #86: delivered on the retry — a different fact from an ordinary
		// first-attempt submission, worth saying so in the evidence rather
		// than reporting it identically.
		d.notePromptDelivered(ref.ID, req.DeliveryID, fleet.OutcomeQueued,
			"delivered on the second attempt; the first could not be confirmed in time")
		return true, readinessCheck{}
	}

	// Still sitting there after the one retry the measured pattern earns it.
	// The text and the record of it are exactly where an ordinary stranded
	// send leaves them (composer, d.stranded) — nothing here is lost, only
	// unannounced, which this closes.
	d.counters.incr(counterInitialPromptStranded)
	log.Printf("tmux: initial prompt still unsent after one retry session=%s machine=%s",
		logSessionID(ref.ID), d.machine)
	// #86: resolved as unknown — the text reached the composer and could
	// not be confirmed submitted after one retry; it is sitting there
	// unsent, exactly as the log line above and d.stranded already record,
	// now also readable from the create response without a log to grep.
	// #180 M1: say what the retry actually found, not a guess. A retry can
	// end unknown for more than one reason — the text sitting unsent is one,
	// a transcript that could not confirm is another — and the old fixed
	// sentence asserted the first whatever happened.
	why := "the retry failed"
	switch {
	case err != nil:
		why = "the retry failed: " + err.Error()
	case retry.Reason != "":
		why = "the retry answered " + string(retry.Outcome) + ": " + retry.Reason
	}
	d.notePromptDelivered(ref.ID, req.DeliveryID, fleet.OutcomeUnknown,
		"the create-time prompt could not be confirmed delivered after one retry. The first "+
			"attempt answered unknown: "+receipt.Reason+" — and "+why)
	return true, readinessCheck{}
}

// waitablePromptRefusal reports whether a pre-write refusal of the create-time
// prompt is one settleNewSession's poll loop can wait out, rather than a final
// answer to record and stop on (muster #711).
//
// Send refuses the prompt before writing anything when the screen is not ready
// to receive it. Three of promptReadiness's not-ready classes are states this
// loop already waits through — a dialog on screen (fleet.WaitingPrompt), no
// composer painted yet (fleet.WaitingStarting), other text already in the
// composer (fleet.WaitingUnsentInput) — so a refusal carrying one of them is
// not a decision, it is the wait observed a few milliseconds later. Anything
// else (a dead session, a target that is not there, a transport fault) is
// terminal: no further waiting turns it into a delivery, and recording it
// pending would leave the create record waiting on a state that never arrives.
func waitablePromptRefusal(w fleet.WaitingReason) bool {
	switch w {
	case fleet.WaitingPrompt, fleet.WaitingStarting, fleet.WaitingUnsentInput:
		return true
	default:
		return false
	}
}

// consentableKinds maps each boot question a caller may consent to onto the
// words that identify its affirmative option.
//
// # Why the resume chooser is absent, and must stay absent
//
// It is the obvious fourth entry and it has no safe answer. The other two ask a
// yes/no about something the caller DESCRIBED in its own create request — this
// directory, this permission mode — so "the option that agrees" is a fact about
// the screen. The resume chooser asks WHICH conversation to continue, and its
// options are summaries of somebody's prior sessions. Nothing in the option text
// identifies the one the caller named; a consent here would be a coin flip
// dressed as an agreement, and losing it resumes a stranger's work.
//
// A caller that wants it answered reads `state.prompt` and answers by index
// through `respond`, which is exactly the split prompt.go describes: this
// service says what is being asked, a supervisor decides what to answer.
//
// # PromptSettingsTrust is absent too, for a third reason
//
// Its affirmative agrees to an ADMINISTRATOR's managed-policy payload, not to
// anything the caller described in its own request — see prompt.go's doc
// comment on the kind. A consent here would let a session-creating caller
// accept a policy change on behalf of an operator who never saw it, which
// this layer is not in a position to speak for. Absence from this map is
// enough: the loop in Create refuses any Consents entry with no map key, the
// same mechanism that refuses PromptResumeChooser above.
var consentableKinds = map[fleet.PromptKind][]string{
	// "Yes, I trust this folder"
	fleet.PromptFolderTrust: {"trust", "folder"},
	// "Yes, allow external imports". The decline reads "No, disable external
	// imports" and shares two of the three words, so it is "allow" that
	// isolates the affirmative — and a rewording that puts "allow" in both rows
	// is the ambiguity affirmativeOption already refuses to guess through.
	// Answered by index: this question's highlight defaults to the decline
	// (muster #211).
	fleet.PromptExternalImports: {"allow", "external", "imports"},
	// PromptBypassAcceptance is consentable but has NO entry here, because its
	// affirmative option is the generic "Yes, I accept" and this table is
	// applied to whatever screen happens to be on the pane. A needle that loose
	// would accept some future dialog nobody has seen. It is resolved by
	// provenance instead — see acceptanceScreen.
	fleet.PromptBypassAcceptance: nil,
}

// affirmativeOption picks the option that AGREES, by index.
//
// It reads the option text and nothing else, for the reason classifyPromptKind
// states at length: options are strings the runtime emits, while the question
// is written by the agent and is therefore injectable. And it does not fall
// back to the highlighted option — prompt.go's own example is two boot prompts
// with the same shape whose safe answer sits at different indices:
//
//	❯ 1. Yes, I trust this folder        ❯ 1. No, exit
//	  2. No, continue without these        2. Yes, I accept
//
// Exactly one option may match. Zero means this is not the screen we were told
// about; two means the wording has changed under us (a "No, I don't trust this
// folder" matches the same needles), and in both cases the honest move is to
// answer nothing and leave a question on screen for a human — the same direction
// §5.6 sends every other unreadable case.
// acceptanceScreen reports whether an unclassified boot screen is the
// permission-mode acceptance one, using evidence the screen cannot supply.
//
// # Identify it by what we did, not by what it says
//
// The classifier cannot name this screen: its identifying words are in the
// question, its options are the generic "Yes, I accept" / "No, exit", and
// reading questions is the thing option-matching exists to avoid. Loosening the
// classifier to match "accept" would put this kind on screens nobody has seen,
// in a package whose kinds are used by clients to decide what to auto-answer.
//
// But this driver is not a bystander here. It PASSED the flag that raises this
// screen, moments ago, to this session. That is provenance, it is unavailable
// to the classifier, and it is far stronger evidence than any wording: an agent
// can print any sentence it likes into its own prompt, and cannot cause the
// driver to have started it in a mode it was never asked for.
//
// Three conditions, all required:
//
//   - the caller asked for the mode whose acceptance screen this is;
//   - the caller consented to this kind in the same request;
//   - the screen is a two-option accept/decline pair, matched on OPTION text
//     only, which is the material the invariant does allow.
//
// The last one is what keeps a coincidence from being read as agreement. It
// deliberately does not identify the screen on its own — only in the presence
// of the first two, which no agent-authored prompt can manufacture.
func acceptanceScreen(spec fleet.SessionSpec, p *fleet.SessionPrompt) bool {
	if spec.PermissionMode != fleet.PermissionModeBypass {
		return false
	}
	if !spec.ConsentsTo(fleet.PromptBypassAcceptance) {
		return false
	}
	if p == nil || len(p.Options) != 2 {
		return false
	}
	accepts, declines := 0, 0
	for _, o := range p.Options {
		lower := strings.ToLower(o)
		if strings.Contains(lower, "accept") {
			accepts++
		}
		if strings.Contains(lower, "exit") || strings.Contains(lower, "no,") {
			declines++
		}
	}
	return accepts == 1 && declines == 1
}

func affirmativeOption(p *fleet.SessionPrompt) (int, bool) {
	if p == nil {
		return 0, false
	}
	needles, ok := consentableKinds[p.Kind]
	if !ok {
		return 0, false
	}
	// A consentable kind with no needles is one identified by provenance rather
	// than by wording (see acceptanceScreen). Its affirmative is the option that
	// accepts — the same options-only material, applied to a screen we already
	// have independent grounds to believe we are looking at.
	if needles == nil {
		needles = []string{"accept"}
	}
	found := 0
	for i, o := range p.Options {
		lower := strings.ToLower(o)
		// No "does it start with no" refinement. That is guessing at wording
		// in order to keep answering a screen we have just been told we can no
		// longer read — the ambiguity below is the answer, not an obstacle.
		all := true
		for _, n := range needles {
			if !strings.Contains(lower, n) {
				all = false
				break
			}
		}
		if all {
			if found != 0 {
				return 0, false
			}
			found = i + 1
		}
	}
	return found, found != 0
}

// readinessCheck is promptReadiness's full answer. #125 asks for two things a
// bare (ready, blocking) pair cannot carry: whether the session is even still
// there to wait on, and a live, human-readable reason for whatever state was
// found — settleNewSession's own diagnosis of "still starting" vs "parked on
// a dialog" vs "the composer holds something else" comes from here, not from
// re-deriving it against the raw screen a second time.
type readinessCheck struct {
	// ready means the composer exists and is empty: the interface has
	// painted, and nothing is already sitting in it.
	ready bool
	// blocking is the question the session is parked on, when one is on
	// screen — nil otherwise. Returned as a value rather than folded into
	// `reason` because settleNewSession's own consent logic needs the
	// structured Kind/Options/Nonce, not prose.
	blocking *fleet.SessionPrompt
	// present reports whether this session was found at all in the
	// enumeration this check ran, INCLUDING a pane whose process has already
	// exited (tmux's own dead flag) — both mean nothing will ever become
	// ready here. Only meaningful when checked is true.
	present bool
	// checked reports whether the enumeration itself succeeded. False means
	// this check learned nothing — a transient listing failure, not evidence
	// the session is gone (see the "pane can vanish between listing and
	// capture" caution elsewhere in this file) — and present must not be
	// read in that case.
	checked bool
	// reason is prose for a human, populated whenever checked is true. Never
	// parsed (§2.3) — the same discipline every other Evidence field in this
	// package holds itself to.
	reason string
	// waitingOn (muster #126) is the machine-readable class for reason,
	// computed by the SAME branch that produces the prose so the two can
	// never disagree — settleNewSession passes it straight through to
	// notePromptPending. Empty on `ready` (nothing to wait on any more) and
	// on a check this driver could not classify further than "checked but
	// unhelpful" (the session was not visible, or its process had already
	// exited) — unclassified there, never a guess.
	waitingOn fleet.WaitingReason
}

func (d *Driver) promptReadiness(ctx context.Context, id string) readinessCheck {
	callCtx, cancel := d.bounded(ctx)
	defer cancel()
	rows, captures, err := d.enumerateScreenOf(callCtx, driver.PassCreate, id)
	if err != nil {
		return readinessCheck{}
	}
	for _, r := range rows {
		if r.session != id {
			continue
		}
		if r.dead {
			return readinessCheck{checked: true,
				reason: "the session's process has already exited"}
		}
		sc := captures[r.paneID].screen()
		if p, _ := readPrompt(sc); p != nil {
			reason := "parked on a prompt this driver does not recognise; " +
				"a human may need to look at the session directly"
			if p.Kind != "" {
				reason = fmt.Sprintf("parked on a %q dialog awaiting a keypress", string(p.Kind))
			}
			if p.Question != "" {
				reason += fmt.Sprintf(" (%q)", p.Question)
			}
			return readinessCheck{checked: true, present: true, blocking: p, reason: reason,
				waitingOn: fleet.WaitingPrompt}
		}
		text, scan := composerText(sc)
		if scan == composerClipped {
			// muster#134: a composer is painted, but taller than this
			// driver's capture window — this driver cannot confirm it is
			// empty, so it must not report ready. Fail closed the same
			// direction WaitingUnsentInput already means: something may be
			// sitting there this call cannot see.
			return readinessCheck{checked: true, present: true,
				reason: "the composer " + composerClippedCause(sc) + "; " +
					"cannot confirm it is empty before placing this prompt",
				waitingOn: fleet.WaitingUnsentInput}
		}
		if scan != composerFound {
			return readinessCheck{checked: true, present: true,
				reason:    "still starting: the interface has not painted a composer yet",
				waitingOn: fleet.WaitingStarting}
		}
		if text != "" {
			return readinessCheck{checked: true, present: true,
				reason: "the composer already holds other text; waiting for it to " +
					"clear before this prompt can be placed",
				waitingOn: fleet.WaitingUnsentInput}
		}
		return readinessCheck{checked: true, present: true, ready: true,
			reason: "the composer is empty and ready"}
	}
	return readinessCheck{checked: true,
		reason: "the session is not visible to this driver right now"}
}

// pasteKey identifies one collapsed-paste summary well enough to tell it from
// the one before it.
//
// Index is the runtime's own counter ("#10"), which is monotonic within a
// session and is therefore the strong identifier. It is optional: a runtime
// that prints only a line count still gets attribution, because a SECOND block
// of the same size is a second entry under the same key and the counting below
// notices the difference. What is not optional is the line count — it is the
// only thing the summary exists to say.
type pasteKey struct{ index, lines int }

// markerCounts is the composer's paste state: how many collapsed blocks it
// shows, of which shapes.
//
// # Why a count of shapes rather than "is a marker present"
//
// A marker says "this composer holds a pasted block". It does NOT say the block
// is the one just delivered, and both confirmations used to read it as if it
// did. Any earlier stranded paste satisfies the same test, so a send into a
// composer with residue confirmed against somebody else's leftovers, and the
// submit check — which watched for the composer to EMPTY — could then never
// pass, because the residue never leaves.
//
// The compounding is what made it urgent. The receipt's own advice on failure
// is "retry with resumeIfStranded", the retry pastes again, the composer is
// less empty than before, and the next receipt is wrong for the same reason:
// the state degrades because the caller did what the receipt told it to.
// Measured on a live session, one ~30-line instruction produced two consecutive
// false negatives while the agent had received exactly one clean copy and was
// acting on it, with the composer holding two placeholders.
//
// So the unit of evidence is the CHANGE in this map across a delivery, never
// the presence of a marker.
func markerCounts(painted string) map[pasteKey]int {
	out := map[pasteKey]int{}
	for _, line := range strings.Split(painted, "\n") {
		if !strings.Contains(line, composerRuneMarker) {
			continue
		}
		rest := line[strings.Index(line, composerRuneMarker):]
		for {
			open := strings.Index(rest, "[")
			if open < 0 {
				break
			}
			shut := strings.Index(rest[open:], "]")
			if shut < 0 {
				break
			}
			inside := rest[open+1 : open+shut]
			rest = rest[open+shut:]
			lower := strings.ToLower(inside)
			// Review fix (single-line pastes over ~800 bytes never confirm
			// landed): a COLLAPSED SINGLE-LINE paste renders as bare
			// "Pasted text #N" — no "+K lines" suffix at all, because there
			// is only the one line to summarise. The original check required
			// both "line" AND a digit, so this exact shape — round-1's own
			// 900/1500/1900-byte single-line probes — was silently skipped
			// here, confirmLandedV2 never saw a marker gain, and the
			// delivery could never be confirmed landed at any length past
			// the collapse threshold. "Pasted text #<digits>" alone is
			// accepted now, with lines defaulting to 0 (numberAfter's own
			// convention for a missing count, matching how a multi-line
			// marker with no printed count was already treated) — the two
			// shapes are told apart by whether "#" is followed by digits at
			// all, not by requiring the word "line" to be present.
			hasIndex := strings.Contains(inside, "#") && strings.ContainsAny(lower, "0123456789")
			hasLineCount := strings.Contains(lower, "line")
			if !hasIndex && !hasLineCount {
				continue
			}
			out[pasteKey{index: numberAfter(inside, '#'), lines: numberAfter(inside, '+')}]++
		}
	}
	return out
}

// numberAfter reads the run of digits following a marker rune, or 0 when the
// rune is absent. A runtime that stops printing "#" loses the strong
// identifier and keeps the weak one; it does not lose attribution entirely.
func numberAfter(s string, marker byte) int {
	i := strings.IndexByte(s, marker)
	if i < 0 {
		return 0
	}
	n, digits := 0, 0
	for j := i + 1; j < len(s) && s[j] >= '0' && s[j] <= '9'; j++ {
		n = n*10 + int(s[j]-'0')
		digits++
		if digits > 6 {
			return 0 // not a count; this pane is attacker-influenced text
		}
	}
	if digits == 0 {
		return 0
	}
	return n
}

// gained reports the key whose count went UP between two readings — the block
// this delivery is responsible for.
//
// Ambiguity fails to "no attribution" rather than to a guess: if two keys grew,
// something other than this delivery also wrote to the composer, and claiming
// either would be the same unfounded confidence this whole change removes.
func gained(before, after map[pasteKey]int) (pasteKey, bool) {
	var found pasteKey
	hits := 0
	for k, n := range after {
		if n > before[k] {
			found = k
			hits++
		}
	}
	return found, hits == 1
}

// composerHoldsCollapsedPaste reports whether the composer line shows the
// runtime's summary of a pasted block rather than the pasted text itself.
//
// Kept for the readers that legitimately want "is there any pasted block here"
// — the §2.4 refusal cares about that, because residue is still text a send
// would concatenate with. Confirmation of a DELIVERY must not use it; that is
// what markerCounts and gained are for.
func composerHoldsCollapsedPaste(painted string) bool {
	return len(markerCounts(painted)) > 0
}

// settleQuota settles every credential's block from one listing and applies it
// to the sessions on that credential (#489, #490). creds[i] is the credential
// sessions[i] was started with.
//
// A usage limit is not a property of a session. It is a property of the
// CREDENTIAL every session started with it shares, it lasts days, and it appears
// on screen for only as long as nothing else prints. Measured on a live fleet
// hours after one began: 51 sessions, the notice still visible in 2 panes, and
// every other session showing an ordinary idle screen it would happily accept
// work into. So it is a remembered fact, not a screen read: any session on the
// credential showing the notice sets the block, a turn the credential served —
// recorded by any session on it after the refusal, or, with no record store, a
// turn this driver saw begin after the refusal and finish clean — ends it, and
// what a block says is applied to the sessions that cannot say otherwise (#621).
//
// It is also not a property of the machine. One machine runs sessions on
// several credentials, and one of them running out says nothing about the rest:
// a block set from one credential's notice never reaches a session started with
// another, and nothing a session on another credential does clears it. Each
// credential is settled by exactly the code a machine was before, over the
// sessions that run on it.
//
// A credential holding a block that no session in this listing runs on is
// settled too, over no sessions: what an earlier listing proved still counts
// (#489's memory of the newest turn served), and a block does not outlive it.
//
// The cost is paid only by a listing with something to settle: no block and no
// notice on any screen reads nothing at all.
func (d *Driver) settleQuota(sessions []fleet.Session, creds []string, now time.Time) {
	groups := map[string][]int{}
	for i := range sessions {
		groups[creds[i]] = append(groups[creds[i]], i)
	}
	d.mu.Lock()
	for credential, a := range d.quotas {
		if _, ok := groups[credential]; !ok && a.block != nil {
			groups[credential] = nil
		}
	}
	d.mu.Unlock()
	order := make([]string, 0, len(groups))
	for credential := range groups {
		order = append(order, credential)
	}
	sort.Strings(order)

	evidenceRead := false
	for _, credential := range order {
		idx := groups[credential]
		if d.settleCredential(credential, sessions, idx, now) {
			evidenceRead = true
		}
	}
	if evidenceRead {
		// The memo of what each record said is kept for the records of the fleet
		// as it is now, not as it was.
		live := make(map[string]bool, len(sessions))
		for i := range sessions {
			if path, ok := d.quotaRecordPath(sessions[i]); ok {
				live[path] = true
			}
		}
		d.quotaProbe.keep(live)
	}
}

// settleCredential is settleQuota for one credential, over the sessions idx
// names. It reports whether it read any session's record.
func (d *Driver) settleCredential(credential string, sessions []fleet.Session, idx []int, now time.Time) bool {
	var screenLimit, screenWorking bool
	var hint string
	// refused: the sessions sitting on the sign-in-required screen; working:
	// the ones seen working (muster #614).
	var refused, working []string
	for _, i := range idx {
		st := sessions[i].State
		if noticeOnScreen(st) {
			screenLimit = true
			if q := st.Quota; q != nil && q.ResetHint != "" {
				hint = q.ResetHint
			}
		}
		switch st.Status {
		case fleet.StatusWorking:
			screenWorking = true
			working = append(working, sessions[i].ID)
		case fleet.StatusWaitingInput:
			if p := st.Prompt; p != nil && p.Kind == fleet.PromptSignInRequired {
				refused = append(refused, sessions[i].ID)
			}
		}
	}
	// What the runtime's own records say about the credential, settled once for
	// the sessions on it (#489, #621): see quotaEvidence. Read only when there is
	// something to settle. The gate is the RAW screen sighting, not the
	// evidence's own sawLimit: a notice on screen whose record shows the account
	// has since served must still read the record, so a clean answer can end a
	// block (#621).
	var ev quotaEvidenceResult
	read := false
	if q, _ := d.quotaBlockFor(credential); q != nil || screenLimit || len(refused) > 0 {
		members := make([]fleet.Session, len(idx))
		for k, i := range idx {
			members[k] = sessions[i]
		}
		ev = d.quotaEvidence(credential, members)
		read = true
	}
	// A session seen working is no longer proof on its own that the account is
	// serving (#621): a turn that just started can be a retry a still-refusing
	// account will fail, so it is no longer remembered as a served turn here.
	// The refusal's own memory and the block are kept by noteRefusal and
	// noteQuotaBlock; only a RECORDED answer (or, with no record store, a turn
	// seen to finish) ends a usage block, and noteQuotaBlock applies that.
	d.noteRefusal(credential, refused, working, screenWorking || ev.verdict == recordCleanTurn)
	d.noteQuotaBlock(credential, ev, hint, screenWorking)

	// A stale notice no longer needs a rewrite loop here (#622). Whether THIS
	// session keeps reading quota_blocked is settled per session, from its own
	// record and its own cut-off, by settleCutOffs and applyQuotaFacts below:
	// a session the account has served since reads idle, and — the change
	// #622 makes — another session working no longer ends this one's cut-off
	// (comment 9: another session's answer ends nothing).

	// Settle each session's OWN cut-off (#622), from its own record: the block
	// below says the account refuses work, and this says which sessions it
	// actually refused. A record read here counts toward keeping the probe's
	// memo keyed to the records of the fleet as it is now.
	if d.settleCutOffs(credential, sessions, idx, now) {
		read = true
	}

	// q is read once and reused below, so the block a session is told is the one
	// the source reports, from a single lock acquisition rather than two.
	q, sinceObserved := d.quotaBlockFor(credential)
	for _, i := range idx {
		cut := d.cutOffFor(sessions[i].ID)
		if !cut.live() {
			cut = nil
		}
		sessions[i].State = applyQuotaFacts(sessions[i].State, credential, q, sinceObserved, cut)
	}
	return read
}

// quotaStateFor applies the account's block and the session's own cut-off to a
// one-session read, for the credential r runs on (#10, #490, #622). It is the
// read-only twin of settleCredential: same rule, same single applyQuotaFacts,
// and it changes no memory because only List and Send do.
func (d *Driver) quotaStateFor(ctx context.Context, st fleet.SessionState, r paneRow) fleet.SessionState {
	credential := rowCredential(r)
	q, sinceObserved := d.quotaBlockFor(credential)
	cut := d.cutOffVerdict(ctx, st, r, q != nil)
	return applyQuotaFacts(st, credential, q, sinceObserved, cut)
}

// quotaAccount is what this driver remembers about one credential's usage limit.
type quotaAccount struct {
	// block is the credential's block; nil while it is not blocked. The block's
	// Credential field is always the key this account is held under.
	block *fleet.QuotaBlock
	// sinceObserved is true when block.Since came from the runtime's own record
	// of the refusal (#56) rather than from this driver's first sighting of the
	// notice on screen. Not part of fleet.QuotaBlock's wire shape — §2.3
	// documents Since as a timestamp for humans and callers to read, not a
	// provenance channel, and the honest label belongs in SessionState.Evidence
	// (quotaBlockedState) the same way every other "how do we know this" note in
	// this driver already lives in prose rather than in a new structured field.
	sinceObserved bool
	// raisedBy is the session whose notice gave an undated block.Since (#715):
	// the only one whose record may move it back (mayBackdate). Nobody when the
	// block is record-dated, when more than one session's notices gave it that
	// time, and for a block an older build saved without it.
	raisedBy quotaRaiser
	// served is the newest time any session on this credential had a runtime
	// record showing it serving a real turn, as this driver has read it (#489).
	// A block or a refusal dated before it is history. Memory only: a restarted
	// driver reads it back from the records on its first full listing.
	served time.Time
	// refused is the newest refusal any record dated on this credential (#621),
	// the counterpart to served for the other kind of evidence. It is a
	// high-water mark so a later listing that omits the session whose record
	// carried the refusal cannot read the account as unblocked; memory only, and
	// a restarted driver reads it back from the records on its first listing.
	refused time.Time
	// refusedText is the record's own text for the refusal at refused, kept so
	// a later listing without that session still reports its reset words.
	refusedText string
	// loginChanged is the newest time any session on this credential had the
	// runtime record that the login changed (#623). A block dated before it
	// reports LoginChanged. Memory only: the line stays in the record.
	loginChanged time.Time
	// generation is refusalGeneration's answer when a refused block began
	// (muster #614, #792), zero when the files could not be read then or none
	// are configured. A refused block needs a changed store AND a served turn to
	// end by that route, so this is what "changed" is measured against.
	generation time.Time
	// onScreen is the sessions seen on the sign-in-required screen at the last
	// read, and ignored the ones that stood on it when the block last ended: a
	// screen a session has not left is stale, not a new refusal, and re-raising
	// the block for it would flap the credential. A session leaves ignored when
	// it is seen off the screen. Memory only: after a restart the screens still
	// there raise the block again, which is the same fact.
	onScreen map[string]bool
	ignored  map[string]bool
}

// accountLocked is the account held for credential, made when there is none.
// Caller holds d.mu.
func (d *Driver) accountLocked(credential string) *quotaAccount {
	if d.quotas == nil {
		d.quotas = map[string]*quotaAccount{}
	}
	a := d.quotas[credential]
	if a == nil {
		a = &quotaAccount{}
		d.quotas[credential] = a
	}
	return a
}

// noteQuotaBlock remembers that one credential on this machine is refusing
// work, and forgets it the moment something proves otherwise.
//
// Called with what the current read saw of the sessions on that credential
// ALONE (muster #490): whether any session's SCREEN showed a limit notice
// (hint, and the sawLimit the evidence carries) and whether any session was
// observed working (screenWorking). Evidence from a session on another
// credential proves nothing about this one and is never passed in.
//
// ev is #56/#621's structured source: what the runtime's own records say about
// the credential, settled once per read by quotaEvidence (#489, #621) from the
// sessions the screen flagged and, while a block is in force, from every
// session on the credential. Three things follow from it —
//
//   - ev.refusal is the newest refusal there is evidence of and ev.refusalObserved
//     says whether a record dates it. A record-dated one dates the block at the
//     refusal's own timestamp, and its ResetHint at the record's own words,
//     rather than trusting the screen's window-scraped copy of the same
//     sentence. An undated notice newer than every record-dated refusal gives
//     the block the notice's own time and leaves it undated, so an answer that
//     predates the notice cannot end it (#621 ship-grade finding 1).
//   - recordCleanTurn is durable, positive proof the credential is not
//     refusing work: a turn the account served after the newest refusal there
//     is evidence of. #621 makes this the ONLY thing that ends a usage block;
//     a session merely seen working no longer does, because a turn that just
//     started can be a retry a still-refusing account will fail.
//   - recordUnavailable changes nothing here; the caller falls back to
//     first-sighting semantics and says so in SessionState.Evidence
//     (quotaBlockedState), never presenting one as the other.
func (d *Driver) noteQuotaBlock(credential string, ev quotaEvidenceResult, hint string, screenWorking bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.accountLocked(credential)
	if a.block != nil && a.block.Cause == fleet.QuotaCauseCredentialRefused {
		// A refused credential is not a usage limit: no notice promotes it, no
		// reset hint belongs to it, and a session working or a clean turn does
		// not by itself end it. noteRefusal owns it, and its conditions.
		return
	}
	recordRefusal := ev.verdict == recordAPIError && ev.fact.category == "rate_limit"
	switch {
	case ev.verdict == recordCleanTurn:
		// A turn the account served after the newest refusal there is evidence
		// of. This is the only thing that ends a usage block (#621).
		if a.block != nil {
			a.block = nil
			a.sinceObserved = false
			a.raisedBy = quotaRaiser{}
			d.saveQuotaLocked()
		}
	case ev.refusalObserved && (a.block == nil || !a.sinceObserved || ev.refusal.After(a.block.Since)):
		// A refusal the record dates, and the newest refusal known. It creates
		// the block, corrects an undated one to the refusal's own time, or moves
		// a dated one forward to a newer refusal — always at the refusal's own
		// timestamp, with the record's own words for the reset hint when it
		// carries one. A dated refusal does this however a session on the
		// credential reads: a working screen does not outrank a recorded refusal
		// (plan step 5).
		resetHint := hint
		if h := ev.fact.resetHintText(); h != "" {
			resetHint = h
		}
		a.block = &fleet.QuotaBlock{Credential: credential, Since: ev.refusal, ResetHint: resetHint}
		if ev.fact.at.Equal(ev.refusal) {
			// The reset time comes from the same words as the hint, and is
			// absent when they carry none (#623): a time left over from an older
			// refusal would read as due at once.
			a.block.ResetsAt = resetsAtOf(ev.fact.text, ev.fact.at)
		}
		a.sinceObserved = true
		a.raisedBy = quotaRaiser{}
		d.saveQuotaLocked()
	case recordRefusal && !ev.refusalObserved && a.block == nil && ev.sawLimit && !screenWorking:
		// A notice no record could date, and no session on the credential is
		// working: the screen is the only evidence, so it blocks — with since
		// honestly the newest moment the notice can have appeared, never the
		// time of an older refusal a record dates. A working session stops this:
		// a turn is running, and though it may still fail, nothing has yet said
		// this account is blocking work.
		a.block = &fleet.QuotaBlock{Credential: credential, Since: ev.refusal, ResetHint: hint}
		a.sinceObserved = false
		a.raisedBy = ev.raiser
		d.saveQuotaLocked()
	case recordRefusal && !ev.refusalObserved && a.block != nil && ev.refusal.After(a.block.Since):
		// A newer undated notice takes the block to the notice's own time and
		// leaves it undated, so an answer that predates the notice cannot end it
		// (#621 ship-grade finding 1). The raiser stays only when it is the same
		// session's notice again: moved by another's, the block rests on two,
		// and neither alone may move it back (#715).
		if !a.raisedBy.is(ev.raiser) {
			a.raisedBy = quotaRaiser{}
		}
		a.block.Since = ev.refusal
		a.block.ResetsAt = nil // it belonged to the refusal this one replaces (#623)
		a.sinceObserved = false
		d.saveQuotaLocked()
	case recordRefusal && ev.refusalObserved && a.block != nil && a.sinceObserved &&
		a.block.ResetsAt == nil && ev.fact.at.Equal(a.block.Since) &&
		resetsAtOf(ev.fact.text, ev.fact.at) != nil:
		// The same refusal read again, on a block that carries no time: one an
		// older build saved, which did not read it (#623).
		a.block.ResetsAt = resetsAtOf(ev.fact.text, ev.fact.at)
		d.saveQuotaLocked()
	case a.block != nil && ev.sawLimit && hint != "" && a.block.ResetHint == "":
		// A later notice may carry a reset time the first one did not.
		a.block.ResetHint = hint
		d.saveQuotaLocked()
	}
}

// noteRefusal keeps the block of a credential the runtime refused (muster #614).
//
// refused names the sessions on the credential that stand on the sign-in-required
// screen now, working the ones seen working, and served says some session on it
// showed a turn served (seen working, or a clean turn in the runtime's record).
//
// The block begins when a session stands on the screen that has not been
// ignored, and ends on exactly two conditions:
//
//   - a session that stood on the screen is now working: its retry left the
//     screen into a turn; or
//   - the generation of the files the credential signs in from
//     (refusalGeneration) changed since the block began AND a session on the
//     credential was served.
//
// Neither "a session is working" nor "a clean turn" ends it alone, as they end
// a usage limit: a session that was mid-turn when the credential was revoked is
// seen working for a moment, and says nothing about the next session's first
// turn.
func (d *Driver) noteRefusal(credential string, refused, working []string, served bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.quotas[credential]
	if a == nil && len(refused) == 0 {
		return
	}
	a = d.accountLocked(credential)
	nowOn := make(map[string]bool, len(refused))
	for _, id := range refused {
		nowOn[id] = true
	}
	// A session off the screen is no longer stale on it.
	for id := range a.ignored {
		if !nowOn[id] {
			delete(a.ignored, id)
		}
	}
	prev := a.onScreen
	a.onScreen = nowOn

	if a.block != nil && a.block.Cause == fleet.QuotaCauseCredentialRefused {
		retried := false
		for _, id := range working {
			if prev[id] {
				retried = true
			}
		}
		gen := d.refusalGeneration(credential)
		changed := gen != nil && !a.generation.IsZero() && !gen.Equal(a.generation) && !gen.Equal(signedOut)
		// An account folder read from its state file is measured on the newer of
		// two files (muster #794), and removing one must not read as a new
		// sign-in: there the time has to be later, not only different.
		if !d.signInInFile && credential != credentialDefault {
			changed = changed && gen.After(a.generation)
		}
		if retried || (changed && served) {
			a.block = nil
			a.sinceObserved = false
			a.raisedBy = quotaRaiser{}
			a.generation = time.Time{}
			a.ignored = make(map[string]bool, len(nowOn))
			for id := range nowOn {
				a.ignored[id] = true
			}
			d.saveQuotaLocked()
		}
		return
	}
	fresh := false
	for _, id := range refused {
		if !a.ignored[id] {
			fresh = true
		}
	}
	if !fresh {
		return
	}
	since := d.now()
	if a.block != nil {
		// A usage limit that turns out to be a refused credential keeps its
		// start: the credential has been refusing work since then.
		since = a.block.Since
	}
	a.block = &fleet.QuotaBlock{Credential: credential, Since: since, Cause: fleet.QuotaCauseCredentialRefused}
	a.sinceObserved = false
	a.raisedBy = quotaRaiser{}
	a.generation = time.Time{}
	if g := d.refusalGeneration(credential); g != nil {
		a.generation = *g
	}
	d.saveQuotaLocked()
}

// quotaBlockFor reports credential's remembered block, if any, and whether its
// Since is the runtime's own record of the refusal rather than this
// driver's first sighting of the notice (#56) — see quotaBlockedState for
// where that distinction becomes something a caller can read.
func (d *Driver) quotaBlockFor(credential string) (*fleet.QuotaBlock, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.quotas[credential]
	if a == nil || a.block == nil {
		return nil, false
	}
	q := a.wireBlock(d.now())
	return &q, a.sinceObserved
}

// quotaResetGrace is how long past the reported reset time a block waits before
// it reads reset_due (#623). The runtime prints whole minutes, and its clock and
// the account's need not agree to the second.
const quotaResetGrace = 2 * time.Minute

// wireBlock is the account's block as it is reported now: the stored facts, plus
// the two that are worked out on each read and never stored (#623). The caller
// holds d.mu and has checked there is a block.
func (a *quotaAccount) wireBlock(now time.Time) fleet.QuotaBlock {
	q := *a.block
	if q.ResetsAt != nil {
		at := *q.ResetsAt
		q.ResetsAt = &at
		if !now.Before(at.Add(quotaResetGrace)) {
			q.State = fleet.QuotaResetDue
		}
	}
	q.LoginChanged = a.loginChanged.After(q.Since)
	return q
}

// resetsAtOf is the reset time a refusal's words carry, nil when they carry none
// this service can place. ref is when the record says the refusal was written.
func resetsAtOf(text string, ref time.Time) *time.Time {
	at, ok := resetTimeIn(text, ref, time.Local)
	if !ok {
		return nil
	}
	return &at
}

// blockInForce reports whether credential currently has a remembered block of
// any cause. It is the gate #621's rewrite uses: while any block is in force a
// session's stale notice keeps reading quota_blocked, because the block is the
// reason it does.
func (d *Driver) blockInForce(credential string) bool {
	q, _ := d.quotaBlockFor(credential)
	return q != nil
}

// noticeOnScreen reports whether st's screen still shows a usage-limit notice
// that counts as a sighting of the credential's block (#621).
//
// It is a NOTICE, not the driver's own refused-credential fact: a session
// rewritten to quota_blocked because its credential was REFUSED is the driver's
// fact read back, not something the account's usage limit said, so it never
// counts. A session holding unsent text over a notice reports waiting_input, not
// quota_blocked (#625), but the notice still rides on Quota and still counts —
// without it the block would be hidden whenever the only pane showing the notice
// also held a human's draft.
func noticeOnScreen(st fleet.SessionState) bool {
	if st.Quota == nil || st.Quota.Cause == fleet.QuotaCauseCredentialRefused {
		return false
	}
	return st.Status == fleet.StatusQuotaBlocked || st.Status == fleet.StatusWaitingInput
}

// quotaBlocks lists every credential's remembered block, ordered by credential
// name so two reads of one state are equal (SourceStatus.Quotas, and the
// transitions subscribe diffs).
func (d *Driver) quotaBlocks() []fleet.QuotaBlock {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	var out []fleet.QuotaBlock
	for _, a := range d.quotas {
		if a.block != nil {
			out = append(out, a.wireBlock(now))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Credential < out[j].Credential })
	return out
}

// machineSignInFile is the file the machine's own generation is read from, and
// whether it is a sign-in file; "" when unconfigured.
//
// The credential path names the runtime's state file, which the runtime
// rewrites in ordinary use (muster #853). Where the runtime keeps its sign-in
// in a file, that file of the default configuration folder is read instead. A
// credential path that names that folder's sign-in file directly is a sign-in
// file on every platform (muster #1018). Any other credential path was named
// by the operator, and is read as it is.
func (d *Driver) machineSignInFile() (file string, signInFile bool) {
	if d.credentialPath == "" {
		return "", false
	}
	if dir := d.accounts.ConfigDir(); dir != "" {
		if d.signInInFile && filepath.Clean(d.credentialPath) == stateFileFor(dir) {
			return accountfolder.SignInFileIn(dir), true
		}
		if filepath.Clean(d.credentialPath) == accountfolder.SignInFileIn(dir) {
			return d.credentialPath, true
		}
	}
	return d.credentialPath, false
}

// machineCredentialGeneration reads the modification time of the machine's own
// sign-in (machineSignInFile) — the "generation" identifier #12 needs — or nil
// when unconfigured or the stat fails, a missing sign-in file included. The
// second result says whether the value was read from a sign-in file (muster
// #1017): a state file's mtime moves in ordinary use, so a change there is not
// announced on its own.
//
// One stat call, every read. No lock and no field on Driver remembers a
// value across calls, unlike quotaBlock: a file's mtime does not evaporate
// the way a scrolled-away screen notice does, so this driver's own memory
// would only be a second, potentially stale copy of what one syscall
// already answers fresh. The finding this exists to surface was itself made
// this way, from outside the process entirely — this is that same cheap
// signal, already within reach, not a new detector.
//
// It answers "which generation is in force right now", never "is a session
// still bound to it" — see SessionState.CredentialGeneration for the
// distinction this return value must not blur.
func (d *Driver) machineCredentialGeneration() (*fleet.Timestamp, bool) {
	file, signInFile := d.machineSignInFile()
	if file == "" {
		return nil, false
	}
	info, err := os.Stat(file)
	if err != nil {
		return nil, signInFile
	}
	t := info.ModTime()
	return &t, signInFile
}

// credentialGeneration is machineCredentialGeneration without its provenance,
// for callers that only need the value.
func (d *Driver) credentialGeneration() *fleet.Timestamp {
	t, _ := d.machineCredentialGeneration()
	return t
}

// quotaPersisted is what this driver writes to the "quota" key of the state
// store: one entry per credential holding a block (muster #490).
//
// # Reading what an older build wrote
//
// Before #490 the key held ONE block for the machine: `since` and `resetHint`
// at the top of the object, plus the `sinceObserved` bit #56 added, and an empty
// object (a zero since) when there was none. encoding/json has no notion of a
// schema migration, and a decoder that only knew the new shape would read that
// file as "no block", silently dropping an in-force one on the first restart
// after the upgrade — the failure #56's own review caught for the previous
// change to this file. So the old fields stay declared here, and loadQuota
// attributes such a block to credentialDefault: the machine-wide block it was
// is the one no session can be shown to be outside of, and the sessions that
// were handed a credential of their own are the ones that can prove it wrong.
// It does not outlast the first turn the default credential serves after it
// began (#489), and a refusal the credential really is under is dated again by
// the first record or notice that shows it.
//
// A file in the new shape read by a build that predates it decodes to a zero
// top-level since, which that build reads as no block: it fails open, and the
// notice, still on the screen of a refused session, puts the block back.
type quotaPersisted struct {
	// Credentials is the new shape.
	Credentials map[string]quotaPersistedBlock `json:"credentials,omitempty"`

	// CutOffs is, per session id, the session's own cut-off (#622). It is a
	// separate map from Credentials because a block belongs to a credential
	// and a cut-off to a session. Only record-dated (observed) entries are
	// written; a screen-only one has no refusal to survive a restart with.
	// Absent in a file an older build wrote, which is simply "no session was
	// cut off yet".
	CutOffs map[string]quotaPersistedCutOff `json:"cutOffs,omitempty"`

	// ResumeClaims is the refusals a resume has been spent on (#623). It must
	// survive a restart: it is what stops a second send for one refusal.
	ResumeClaims []resumeClaim `json:"resumeClaims,omitempty"`

	// The old, single-block shape. Read, never written.
	Since         time.Time `json:"since,omitzero"`
	ResetHint     string    `json:"resetHint,omitempty"`
	SinceObserved bool      `json:"sinceObserved,omitempty"`
}

// quotaPersistedBlock is one credential's block as it is stored: the wire
// QuotaBlock without its Credential (the map key says it) plus the one bit
// #56 needs that has no home on that wire type (see quotaBlockedState's comment
// on why it stays out of the wire shape).
type quotaPersistedBlock struct {
	Since         time.Time `json:"since"`
	ResetHint     string    `json:"resetHint,omitempty"`
	SinceObserved bool      `json:"sinceObserved,omitempty"`
	// ResetsAt is the reset time the refusal's words carried (#623). A file
	// without it gets it back when the same refusal is read again.
	ResetsAt time.Time `json:"resetsAt,omitzero"`
	// Cause and Generation are a refused credential's (muster #614). A file
	// without them is a usage limit, as every block before them was.
	Cause      fleet.QuotaCause `json:"cause,omitempty"`
	Generation time.Time        `json:"generation,omitzero"`
	// RaisedBy and RaisedByCreated name the session whose notice gave an
	// undated Since (#715). A file without them names nobody, so no record moves
	// that block back; an answer dated after it ends it.
	RaisedBy        string    `json:"raisedBy,omitempty"`
	RaisedByCreated time.Time `json:"raisedByCreated,omitzero"`
}

// saveQuotaLocked writes the quota facts. The error matters only to a caller
// that must not act until they are on disk (ClaimResume); every other caller
// keeps what it has in memory and writes again at the next change.
func (d *Driver) saveQuotaLocked() error {
	if d.store == nil {
		return nil
	}
	var p quotaPersisted
	for credential, a := range d.quotas {
		if a.block == nil {
			continue
		}
		if p.Credentials == nil {
			p.Credentials = map[string]quotaPersistedBlock{}
		}
		var resetsAt time.Time
		if a.block.ResetsAt != nil {
			resetsAt = *a.block.ResetsAt
		}
		p.Credentials[credential] = quotaPersistedBlock{
			ResetsAt: resetsAt,
			Since:    a.block.Since, ResetHint: a.block.ResetHint, SinceObserved: a.sinceObserved,
			Cause: a.block.Cause, Generation: a.generation,
			RaisedBy: a.raisedBy.id, RaisedByCreated: a.raisedBy.created,
		}
	}
	for id, c := range d.cutOffs {
		if !c.observed {
			continue
		}
		if p.CutOffs == nil {
			p.CutOffs = map[string]quotaPersistedCutOff{}
		}
		p.CutOffs[id] = quotaPersistedCutOff{
			Credential: c.credential, Created: c.created,
			Refusal: c.refusal, EndedAt: c.endedAt, ResetHint: c.hint,
			ResetsAt: c.resetsAt, Conversation: c.conversation,
		}
	}
	p.ResumeClaims = d.resumeClaims
	return d.store.Save("quota", p)
}

func (d *Driver) loadQuota() {
	if d.store == nil {
		return
	}
	var p quotaPersisted
	if found, err := d.store.Load("quota", &p); err != nil || !found {
		return
	}
	if len(p.Credentials) == 0 && !p.Since.IsZero() {
		p.Credentials = map[string]quotaPersistedBlock{credentialDefault: {
			Since: p.Since, ResetHint: p.ResetHint, SinceObserved: p.SinceObserved,
		}}
	}
	for credential, b := range p.Credentials {
		if b.Since.IsZero() {
			continue
		}
		a := d.accountLocked(credential)
		a.block = &fleet.QuotaBlock{Credential: credential, Since: b.Since, ResetHint: b.ResetHint, Cause: b.Cause}
		if !b.ResetsAt.IsZero() {
			at := b.ResetsAt
			a.block.ResetsAt = &at
		}
		a.sinceObserved = b.SinceObserved
		a.generation = b.Generation
		a.raisedBy = quotaRaiser{id: b.RaisedBy, created: b.RaisedByCreated}
	}
	d.mu.Lock()
	d.resumeClaims = p.ResumeClaims
	d.mu.Unlock()
	if len(p.CutOffs) > 0 {
		d.mu.Lock()
		if d.cutOffs == nil {
			d.cutOffs = map[string]*quotaCutOff{}
		}
		for id, c := range p.CutOffs {
			d.cutOffs[id] = &quotaCutOff{
				credential: c.Credential, created: c.Created,
				refusal: c.Refusal, hint: c.ResetHint, observed: true,
				endedAt: c.EndedAt, resetsAt: c.ResetsAt, conversation: c.Conversation,
			}
		}
		d.mu.Unlock()
	}
}

// strandedRecord is what noteStranded persists: the text this driver
// delivered and could not confirm, and enough beside it (§5.4) to tell a
// live session from one that merely recycled the same id.
type strandedRecord struct {
	Text string    `json:"text"`
	Cwd  string    `json:"cwd"`
	At   time.Time `json:"at"`

	// ComposerDigest (muster #112) fingerprints the composer's own
	// content at the moment this record was made — screenDigest of the SAME
	// text composerText() would read back, not of Text itself, because a
	// multi-line paste renders as a collapsed marker rather than the literal
	// bytes (F49) and Text/the rendered composer can legitimately differ.
	//
	// This is what makes the #112 replace path safe: a later attempt to
	// clear this composer and deliver something else may proceed ONLY when
	// the composer's CURRENT digest still matches this one, which proves
	// nothing has been typed there since this driver made this record. A
	// mismatch — or an empty digest, from a record made before this field
	// existed — degrades to the honest refusal naming `discard`, never a
	// guess. Empty on a record from before muster #112.
	ComposerDigest string `json:"composerDigest,omitempty"`

	// TranscriptPath/TranscriptOffset (#180 review fix): the
	// transcript this driver resolved for this session AT STRAND TIME, and
	// the byte offset a match must come after — the identical pair
	// resolveTranscriptSource produces for an ordinary send, captured here so
	// a LATER resumeIfStranded call that finds the composer already EMPTY
	// (Send's own empty-composer check) can check whether the runtime
	// accepted this text sometime between the strand and the resume, instead
	// of blindly pasting it again — see noteStrandedWithTranscript's own doc
	// comment. Empty when no transcript could be resolved at strand time
	// (the ordinary case on a fresh session/`/clear`, when
	// WithProcessSessionsRoot/WithRecordRoot are not configured, or for a
	// record noted through the plain noteStranded — every existing caller of
	// that keeps working exactly as before, just without this corroboration).
	TranscriptPath   string `json:"transcriptPath,omitempty"`
	TranscriptOffset int64  `json:"transcriptOffset,omitempty"`

	// PasteIndex/PasteLines/PasteLanded (#180 H1): the collapsed-paste
	// marker this delivery was attributed by, when it landed as one. A long
	// or many-line paste renders as "[Pasted text #N +L lines]", which no
	// text comparison can read back; the marker this driver itself saw
	// appear is what lets a resume recognise its own strand.
	PasteIndex  int  `json:"pasteIndex,omitempty"`
	PasteLines  int  `json:"pasteLines,omitempty"`
	PasteLanded bool `json:"pasteLanded,omitempty"`

	// NeverRendered (#180 M1): the delivery stranded because nothing it
	// pasted ever showed in the composer, and no Enter was pressed for it.
	// Only this class may be pasted again by a resume that finds the
	// composer empty: with no Enter, the runtime cannot have taken it as a
	// turn unless its own transcript says so, and a resume checks that
	// first.
	NeverRendered bool `json:"neverRendered,omitempty"`

	// LinkID is the delivery link of the text's write (muster #738).
	LinkID string `json:"linkId,omitempty"`
}

func (r strandedRecord) pasteKey() pasteKey {
	return pasteKey{index: r.PasteIndex, lines: r.PasteLines}
}

// strandedFile is the durable document, one entry per session with a
// delivery still unfinished. Its own file (state.go: one JSON document per
// concern), never folded into idempotency.json — a create key and a
// delivery-in-progress are different concerns with different shapes.
type strandedFile struct {
	Records    map[string]strandedRecord      `json:"records"`
	Tombstones map[string][]strandedTombstone `json:"tombstones,omitempty"`
	// Unconfirmed is #184's cross-path ledger. A file written before it existed
	// decodes with it empty, and an older build ignores the key.
	Unconfirmed map[string][]unconfirmedEntry `json:"unconfirmed,omitempty"`
}

const strandedFileName = "stranded"

// noteStranded records text this driver delivered and could not confirm.
//
// The record is what a resume corroborates against. It is deliberately OUR
// account of what we did, not a reading of the screen: the screen cannot show
// a long message back (F49), and composer contents are not evidence anyone
// meant to send them.
//
// cwd travels with it (#11): once this record survives a restart, an id
// match alone is the exact thing §5.4 forbids trusting for a
// resuming-or-destructive operation, and this is both.
//
// composerDigest is screenDigest of the composer's CURRENT rendered content
// at the moment of this call — see strandedRecord.ComposerDigest for why
// this is not simply screenDigest(text).
func (d *Driver) noteStranded(id, cwd, text, composerDigest string) {
	d.noteStrandedWithTranscript(id, cwd, text, composerDigest, transcriptSource{}, false)
}

// noteStrandedWithTranscript is noteStranded plus the #180 review
// fix: it also records WHERE this driver would look, and from what offset,
// to find out later whether the runtime accepted this exact text — src/srcOK
// is resolveTranscriptSource's own return, resolved by the caller at the
// moment this delivery stranded. A LATER resumeIfStranded call that finds
// the composer already empty (see Send's own empty-composer check, above the
// composerFound-and-busy branch) uses exactly this pair to tell "the runtime
// already accepted it" apart from "nothing confirms it either way", instead
// of falling through to a fresh paste that could duplicate an already-
// accepted delivery. srcOK=false (no transcript configured, or none could be
// resolved at strand time) leaves TranscriptPath empty — the same honest
// degrade every other caller of resolveTranscriptSource already makes.
func (d *Driver) noteStrandedWithTranscript(id, cwd, text, composerDigest string, src transcriptSource, srcOK bool) {
	d.noteStrandedLanding(id, cwd, text, composerDigest, src, srcOK, landing{}, false)
}

// noteStrandedLanding is noteStrandedWithTranscript plus how the text was
// confirmed landed, when it was: a delivery attributed by its collapsed-paste
// marker keeps that marker, so a resume can finish it (#180 H1).
func (d *Driver) noteStrandedLanding(id, cwd, text, composerDigest string, src transcriptSource, srcOK bool, l landing, neverRendered bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stranded == nil {
		d.stranded = map[string]strandedRecord{}
	}
	if prior, ok := d.stranded[id]; ok && (prior.Text != text || prior.Cwd != cwd) {
		d.buryLocked(id, prior)
	}
	rec := strandedRecord{Text: text, Cwd: cwd, At: d.now(), ComposerDigest: composerDigest}
	if l.ok && l.by == landedByMarker {
		rec.PasteIndex, rec.PasteLines, rec.PasteLanded = l.key.index, l.key.lines, true
	}
	rec.NeverRendered = neverRendered
	if prior, ok := d.stranded[id]; ok && prior.Text == text && prior.Cwd == cwd {
		rec.LinkID = prior.LinkID // the same write, muster #738
	}
	if srcOK {
		rec.TranscriptPath = src.path
		rec.TranscriptOffset = src.offset
	}
	d.stranded[id] = rec
	d.saveStrandedLocked()
}

// noteUnexplainedLabelled counts an unsent composer that opens with the sender
// label this driver writes on the terminal path and that nothing the driver
// remembers explains (#240). Diagnostic only — a person can type the same
// opening — and never a reason to touch the composer. A nonzero rate after
// #240 means a hop other than the queue hand-back leaves a labelled delivery
// unrecorded; the log line says whether a record exists under a different
// working directory, the one other way a record is hidden from this lookup.
//
// muster #604: a proven person's `[person: …]` line is a label this driver also
// writes, so it opens the counter too; without that a stranded person turn would
// not be counted.
func (d *Driver) noteUnexplainedLabelled(id, cwd, pending string) {
	trimmed := strings.TrimSpace(pending)
	if !strings.HasPrefix(trimmed, panePrefix) && !strings.HasPrefix(trimmed, numberedPanePrefix) &&
		!strings.HasPrefix(trimmed, personPrefix) {
		return
	}
	d.counters.incr(counterStrandedUnexplainedLabelledInput)
	d.mu.Lock()
	rec, hasRec := d.stranded[id]
	tombs := len(d.tombstones[id])
	d.mu.Unlock()
	log.Printf("tmux: session %q holds unsent text opening with a sender label that no record explains "+
		"(live record for the id: %v, under a different working directory: %v; tombstones for the id: %d)",
		id, hasRec, hasRec && rec.Cwd != cwd, tombs)
}

// strandedRecordFor reports the stranded record for this session, if a live
// one exists — the same corroboration and retention discipline
// strandedMatches applies (§5.4: id + cwd, not id alone; strandedRetention),
// without requiring the text to match. strandedMatches itself is kept
// exactly as it was for the resume path (muster #112's plan: reuse the
// existing exact-match call there rather than re-deriving its equality from
// this accessor); this is for the three cases the resume path does not
// cover — same text without ResumeIfStranded, different text, and (from the
// replace path) whatever text is there now.
func (d *Driver) strandedRecordFor(id, cwd string) (strandedRecord, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sweepStrandedLocked()
	prior, ok := d.stranded[id]
	if !ok || prior.Cwd != cwd {
		return strandedRecord{}, false
	}
	return prior, true
}

// currentComposerDigest re-captures one pane and fingerprints whatever its
// composer currently holds — screenDigest of the same text composerText()
// would read back, the digest strandedRecord.ComposerDigest and #112's
// replace path both compare against. Empty when the capture fails or the
// composer reads empty; a caller treats that the same way an absent
// ComposerDigest is already treated elsewhere — degrade to the honest
// answer, never guess.
func (d *Driver) currentComposerDigest(ctx context.Context, paneID string) string {
	sc, ok := d.captureForClassify(ctx, paneID)
	if !ok {
		return ""
	}
	// composerClipped degrades to "" here exactly like composerAbsent
	// already did: this is documented as an honest degrade a caller already
	// treats the same as an absent ComposerDigest elsewhere (see this
	// function's own doc comment) — muster#134 does not change that,
	// because a caller with no digest to quote already falls back to the
	// screen-scope corroboration keys.go uses instead.
	pending, scan := composerText(sc)
	if scan != composerFound || pending == "" {
		return ""
	}
	return composerTextDigest(pending)
}

// tryReplaceStranded is muster #112's opt-in door out of the busy-
// composer refusal: clear a composer this driver's own record says IT
// stranded, then let the caller's ORIGINAL Send fall through to deliver
// different text in its place.
//
// Safety rests entirely on record.ComposerDigest matching the composer's
// CURRENT content (pending, already read by the caller before this is
// called) — proof that nothing has been typed there since this driver made
// the record. A record with no digest (predates muster #112) or a
// digest that no longer matches is degraded to an honest refusal naming
// `discard`, never guessed past; see driver.SendOptions.ReplaceIfStranded
// for why this can never be inferred from anything less.
//
// cleared=true means the composer is now empty and the stranded record has
// already been forgotten — the caller falls through to the ordinary
// delivery path with the NEW text. cleared=false means the returned receipt
// IS Send's answer, unchanged. err is non-nil only for a failed multiplexer
// call, never for an honest "did not clear" (that is receipt, not err).
//
// expectedLines is composerVisualLines' count for the same screen pending
// was read from — the caller already has that screen, see clearComposer's
// own doc comment for why this is what a press budget is sized to now
// (muster#129). sc is that SAME screen, passed through so clearComposer
// can tell whether the row it is about to press against is blank
// (muster#132) — see clearComposer's own doc comment for why.
func (d *Driver) tryReplaceStranded(ctx context.Context, ref fleet.SessionRef, target *paneRow, record strandedRecord, pending string, expectedLines int, sc screen) (receipt fleet.DeliveryReceipt, cleared bool, err error) {
	digest := composerTextDigest(pending)

	// #87: refuse outright, before pressing anything, if a full,
	// content-sized pass against this EXACT residue already proved it will
	// not move — the same discipline Discard itself applies before ever
	// touching the pane, and Discard's own doc comment is where the #129
	// reasoning for why this still holds is recorded.
	if attempts := d.futileClearAttempts(ref.ID, target.cwd, digest); attempts > 0 {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "a previous attempt to clear this exact composer residue made no " +
				"progress at all (#87); refusing to press the same keys into a composer " +
				"already proven not to move. discard the session directly instead " +
				"(discard?expect=" + digest + "), or wait for the residue to change",
		}, false, nil
	}

	// The draft rule's proof — the record or the caller's expect digest —
	// was established by the caller (Send) against this same read.

	// muster #738: the text's link ends with it, when the composer still shows
	// it. One cleared on the caller's expect digest alone stays unproven.
	linkID := d.linkShownBy(ref.ID, target.cwd, pending, sc)
	left, moved, didClear, err := d.clearComposer(ctx, target.paneID, ref.ID, target.cwd, pending, expectedLines, sc)
	if err != nil {
		return fleet.DeliveryReceipt{}, false, err
	}
	if !didClear {
		reason := "attempted to clear this driver's own stranded delivery to make room " +
			"for the replacement text, but the composer did not fully empty"
		if !moved {
			reason += " and made no progress at all — a further replaceIfStranded attempt " +
				"is refused (#87) until the residue changes; discard the session directly " +
				"instead"
		} else {
			reason += fmt.Sprintf("; %d character(s) remain. The stranded record is kept, "+
				"but its digest no longer matches this composer, so a retry will be told to "+
				"discard first rather than clear again — read the session and discard the "+
				"composer directly", len(left))
		}
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, false, nil
	}

	d.forgetStranded(ref.ID)
	d.dropLink(linkID) // muster #738
	return fleet.DeliveryReceipt{}, true, nil
}

// tryClearUnrecordedComposer is muster #135's door out of the §2.4
// refusal for the shape tryReplaceStranded does not cover: a composer
// holding text this driver has NO stranded record of at all — the ordinary
// reason resumeIfStranded/replaceIfStranded land here in the first place
// (Send's own else-branch just above). Neither flag has anything to
// literally "resume" without a record of what was sent, so both take the
// same door out: clear whatever the composer holds right now and let the
// caller's Send fall through to deliver THIS call's text — exactly what a
// caller was previously forced to do by hand across three round trips
// (read → discard?expect=<digest> → resend), and exactly the gap #135's
// field report described.
//
// # Safety is relocated, not loosened
//
// Corroboration is the digest of `pending` — the SAME composer read Send
// already performed moments before calling this, not a fresh capture — so
// this offers no less protection against a human typing in between "look"
// and "clear" than /discard's own `?expect=` does; it supplies the "look"
// step from data already in hand instead of demanding a separate round trip
// the caller's opt-in flag already declared redundant. What replaces
// /discard's requirement that a CALLER have separately read the composer
// before destroying it is the opt-in flag on this very Send call: setting
// resumeIfStranded or replaceIfStranded IS the caller's considered decision
// to clear whatever is there, the same way setting either flag against a
// recognised stranded record already is (tryReplaceStranded, above). A bare
// /input with neither flag set never reaches this function.
//
// # No new stranded record on failure
//
// This driver never delivered anything of its own into this composer, so a
// failed or partial clear leaves nothing of "ours" to keep a record of —
// unlike tryReplaceStranded, which keeps the PRE-EXISTING record when its
// clear does not finish. The failure is reported honestly instead, using
// discardIncomplete's own two-shape distinction (unchanged vs
// changed-but-nonempty) inline rather than the pre-formed error, because
// this returns a DeliveryReceipt, not an error.
//
// cleared=true means the composer is now empty; the caller falls through to
// the ordinary delivery path with the NEW text, the same contract
// tryReplaceStranded's own cleared=true carries. cleared=false means the
// returned receipt IS Send's answer. err is non-nil only for a failed
// multiplexer call, never for an honest "did not clear".
func (d *Driver) tryClearUnrecordedComposer(ctx context.Context, ref fleet.SessionRef, target *paneRow, pending string, expectedLines int, sc screen, opts driver.SendOptions) (receipt fleet.DeliveryReceipt, cleared bool, err error) {
	digest := composerTextDigest(pending)
	flag := "replaceIfStranded"
	if opts.ResumeIfStranded {
		flag = "resumeIfStranded"
	}

	// #87: identical discipline to tryReplaceStranded and Discard itself —
	// refuse outright, before pressing anything, if a full, content-sized
	// pass against this EXACT residue already proved it will not move.
	if attempts := d.futileClearAttempts(ref.ID, target.cwd, digest); attempts > 0 {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason: "a previous attempt to clear this exact composer residue made no " +
				"progress at all (#87); refusing to press the same keys into a composer " +
				"already proven not to move. discard the session directly instead " +
				"(discard?expect=" + digest + "), or wait for the residue to change",
		}, false, nil
	}

	linkID := d.linkShownBy(ref.ID, target.cwd, pending, sc)
	left, moved, didClear, err := d.clearComposer(ctx, target.paneID, ref.ID, target.cwd, pending, expectedLines, sc)
	if err != nil {
		return fleet.DeliveryReceipt{}, false, err
	}
	if !didClear {
		reason := "this driver holds no record of having put anything in this composer, but " +
			flag + " asked to clear it and deliver this text anyway; the clear did not " +
			"fully empty the composer"
		if !moved {
			reason += " and made no progress at all — the keystroke never registered, so the " +
				"composer is unchanged from what this call read; a further " + flag +
				" attempt is refused (#87) until the residue changes — discard the session " +
				"directly instead (discard?expect=" + digest + ")"
		} else {
			reason += fmt.Sprintf("; %d character(s) remain (found digest %s) — the composer "+
				"now holds neither the original text nor nothing, so it is damaged, not "+
				"merely unclear. Read the session before doing anything else rather than "+
				"retrying blind", len(left), screenDigest(left))
		}
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, false, nil
	}

	d.dropLink(linkID) // muster #738
	return fleet.DeliveryReceipt{}, true, nil
}

// strandedMatches reports whether text is exactly what this driver left in
// that session's composer, in the session the record was made for.
//
// Exact text, not prefix: "resume the delivery I made" is a different
// request from "submit something that starts the same way", and only the
// first is the one the caller is owed. cwd is required too (§5.4) — a
// durable record can outlive the session it describes, and an id is
// recyclable; matching on id and text alone would resume into whatever
// unrelated session later reused that name. A record older than
// strandedRetention is treated as absent, the same reasoning
// idemStore.sweepLocked applies to an expired idempotency key: kept
// forever, it stops being evidence about anything in particular.
func (d *Driver) strandedMatches(id, cwd, text string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sweepStrandedLocked()
	prior, ok := d.stranded[id]
	return ok && prior.Text == text && prior.Cwd == cwd
}

func (d *Driver) forgetStranded(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.stranded, id)
	d.saveStrandedLocked()
}

// rekeySessionState moves this driver's per-id memory of a session from an
// OLD id to a NEW one after Rename's multiplexer-level rename has already
// succeeded — muster #223, the same principle d.observed (Rename, above)
// and d.mods.rekey (#185) already apply, extended to the four records #223
// found were left behind: a stranded delivery, its tombstones, the #184
// cross-path ledger, and the delivery mark #111's `turns` is counted from.
// Left keyed to the OLD id, each of these is orphaned by a rename — a resume
// against the NEW id would not find a stranded record still sitting under
// the id that no longer exists, and the same blindness applies to every
// other reader of these four maps.
//
// The two singular records (stranded, delivery mark) are moved the same way
// d.mods.rekey moves a lane: unconditionally overwriting whatever the new id
// already holds. That mirrors d.observed's own move a few lines above in
// Rename, and a live entry under the NEW id is not expected — Rename's
// caller has just been refused a moment ago if `to` named a currently-live
// session, so anything found here is, at most, a stale leftover of a past
// session that once carried this exact id.
//
// The two list-shaped records (tombstones, unconfirmed ledger) are MERGED
// instead of overwritten, because unlike the singular records they are
// evidence about several distinct past deliveries, each self-corroborated by
// its own Cwd field (§5.4) rather than by the id alone — dropping the new
// id's own list to make room for the old one's would silently reopen the
// double-delivery and draft-misattribution gaps those two ledgers exist to
// close, for whichever session last held the new id.
func (d *Driver) rekeySessionState(from, to string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if rec, ok := d.stranded[from]; ok {
		delete(d.stranded, from)
		d.stranded[to] = rec
	}
	if list, ok := d.tombstones[from]; ok {
		delete(d.tombstones, from)
		merged := append(append([]strandedTombstone(nil), d.tombstones[to]...), list...)
		if len(merged) > tombstonesPerSession {
			merged = merged[len(merged)-tombstonesPerSession:]
		}
		d.tombstones[to] = merged
	}
	if list, ok := d.unconfirmed[from]; ok {
		delete(d.unconfirmed, from)
		merged := append(append([]unconfirmedEntry(nil), d.unconfirmed[to]...), list...)
		if len(merged) > unconfirmedPerSession {
			merged = merged[len(merged)-unconfirmedPerSession:]
		}
		d.unconfirmed[to] = merged
	}
	d.saveStrandedLocked()

	if rec, ok := d.delivered[from]; ok {
		delete(d.delivered, from)
		d.delivered[to] = rec
	}
	d.saveDeliveryLocked()

	// #622: a cut-off belongs to the process, not the name, like the lane
	// records above.
	d.moveCutOffLocked(from, to)
	// muster #836: so does what its environment was.
	d.moveEnvironmentLocked(from, to)
}

// sweepStrandedLocked drops records older than strandedRetention. Caller
// holds d.mu. Cheap and unconditional: the map is at most one entry per
// session with a delivery genuinely in flight, never a growing log.
func (d *Driver) sweepStrandedLocked() {
	if len(d.stranded) == 0 {
		return
	}
	now := d.now()
	for id, rec := range d.stranded {
		if now.Sub(rec.At) > strandedRetention {
			// #180 M2: the record lapses, the proof that this text is the
			// driver's own does not — see draftrule.go.
			d.buryLocked(id, rec)
			delete(d.stranded, id)
		}
	}
}

// futileClear is what noteFutile records: a composer residue Discard's
// clear loop already spent one full pass on and could not move (#87).
//
// Cwd travels with it for the same reason it does on strandedRecord (§5.4):
// an id is recyclable, and matching on id alone would let a record made for
// one session's composer be misread as describing an unrelated session
// that later reused the same id. ResidueDigest is what makes the match
// exact rather than merely "this id had trouble once" — a caller's own
// progress (a NEW residue, a new digest) must never be blocked by a record
// that describes a DIFFERENT, earlier piece of text.
type futileClear struct {
	Cwd           string
	ResidueDigest string
	Attempts      int
	At            time.Time
}

// noteFutile records that a clear pass against this exact residue produced
// no movement at all. Called only from Discard's own "unchanged" branch.
//
// Attempts counts consecutive passes against the SAME (cwd, residue) pair;
// a new residue (the composer changed, however slightly) or a different cwd
// (the id was recycled) starts back at 1 rather than accumulating, because
// neither describes the state this attempt just observed.
func (d *Driver) noteFutile(id, cwd, residueDigest string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.futile == nil {
		d.futile = map[string]futileClear{}
	}
	attempts := 1
	if prior, ok := d.futile[id]; ok && prior.Cwd == cwd && prior.ResidueDigest == residueDigest {
		attempts = prior.Attempts + 1
	}
	d.futile[id] = futileClear{Cwd: cwd, ResidueDigest: residueDigest, Attempts: attempts, At: d.now()}
}

// futileClearAttempts reports how many consecutive times a pass against
// this EXACT residue has already produced zero movement — 0 means no
// matching record, i.e. Discard has not yet spent a pass on this text.
//
// Corroborated on cwd, not id alone (§5.4, same rule strandedMatches
// applies): a record for a recycled id describes a different session's
// composer and must not gate this one. A record older than
// futileClearRetention is treated as absent, the same reasoning
// sweepStrandedLocked already applies to stranded records.
func (d *Driver) futileClearAttempts(id, cwd, residueDigest string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sweepFutileLocked()
	prior, ok := d.futile[id]
	if !ok || prior.Cwd != cwd || prior.ResidueDigest != residueDigest {
		return 0
	}
	return prior.Attempts
}

// forgetFutile drops any futile-clear record for id. Called once Discard
// actually empties the composer — evidence that whatever was stopping a
// prior pass no longer applies, so a future stall against a NEW residue
// deserves a fresh full pass, not a record left over from a different one.
func (d *Driver) forgetFutile(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.futile, id)
}

// sweepFutileLocked drops records older than futileClearRetention. Caller
// holds d.mu. Cheap and unconditional, same shape as sweepStrandedLocked:
// at most one entry per session with a clear pass genuinely still stuck.
func (d *Driver) sweepFutileLocked() {
	if len(d.futile) == 0 {
		return
	}
	now := d.now()
	for id, rec := range d.futile {
		if now.Sub(rec.At) > futileClearRetention {
			delete(d.futile, id)
		}
	}
}

func (d *Driver) saveStrandedLocked() {
	if d.store == nil {
		return
	}
	_ = d.store.Save(strandedFileName, strandedFile{Records: d.stranded, Tombstones: d.tombstones, Unconfirmed: d.unconfirmed})
}

// loadStranded restores stranded-delivery records at startup, sweeping
// anything already past strandedRetention — the same "sweep on load" shape
// idemStore uses, so a record that expired while the service was down does
// not get a fresh window just for having survived to be read.
func (d *Driver) loadStranded() {
	if d.store == nil {
		return
	}
	var f strandedFile
	found, err := d.store.Load(strandedFileName, &f)
	if err != nil || !found || (len(f.Records) == 0 && len(f.Tombstones) == 0 && len(f.Unconfirmed) == 0) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stranded = f.Records
	d.tombstones = f.Tombstones
	d.unconfirmed = f.Unconfirmed
	d.sweepTombstonesLocked()
	d.sweepStrandedLocked()
	d.sweepUnconfirmedLocked()
	d.saveStrandedLocked()
}

// deliveryMark is what noteDelivery persists: the moment of this driver's
// most recent delivery into one session's composer, and a memo of the last
// turn count successfully computed from it (muster #111).
type deliveryMark struct {
	// Cwd corroborates the same way every other durable record here does
	// (§5.4) — an id alone is recyclable.
	Cwd string `json:"cwd"`
	// At is the delivery this mark's count is "since". Never moved by a
	// resume finishing the SAME delivery — only a fresh paste starts a new
	// mark.
	At time.Time `json:"at"`

	// Count and Size are a memo-and-latch pair, not raw state: Count is the
	// last successfully computed turn count, Size is the runtime record's
	// file size at the moment that count was computed. A later read whose
	// record size is UNCHANGED reuses Count instead of re-parsing up to
	// 256KiB; a later read that cannot resolve the record at all (a
	// transient stat/open failure) reports this Count rather than flapping
	// `turns` to absent for a reason that has nothing to do with whether the
	// session is alive. Zero Size means no count has ever been computed for
	// this mark yet — the honest starting state, not "zero turns".
	Count int   `json:"count"`
	Size  int64 `json:"size"`
}

// deliveryFile is the durable document — one entry per session with a
// remembered delivery. Its own file, same reasoning strandedFile already
// gives: a create key, a stranded delivery and a delivery mark are three
// different concerns with three different shapes and three different
// lifetimes.
type deliveryFile struct {
	Records map[string]deliveryMark `json:"records"`
}

const deliveryFileName = "delivery-mark"

// noteDelivery records that this driver just pasted text into a session's
// composer — see the field's own doc comment on Driver.delivered for why
// this is the single write site every downstream outcome shares, and why a
// resume must never call this.
func (d *Driver) noteDelivery(id, cwd string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.delivered == nil {
		d.delivered = map[string]deliveryMark{}
	}
	d.delivered[id] = deliveryMark{Cwd: cwd, At: d.now()}
	d.saveDeliveryLocked()
}

// deliveryMarkFor reports the live delivery mark for a session, if any —
// the same id+cwd corroboration and retention discipline as
// strandedRecordFor, on deliveryMarkRetention's longer clock.
func (d *Driver) deliveryMarkFor(id, cwd string) (deliveryMark, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sweepDeliveryLocked()
	prior, ok := d.delivered[id]
	if !ok || prior.Cwd != cwd {
		return deliveryMark{}, false
	}
	return prior, true
}

// updateDeliveryMarkCount refreshes a mark's memoised count after a
// successful turnsSince read — see deliveryMark.Count/Size. A no-op if the
// mark has since been forgotten or replaced by a new delivery (its Cwd or At
// would then no longer match what the caller resolved the count against);
// silently doing nothing in that case is correct, not a bug swallowed — the
// caller's OWN read already has its answer, this only refreshes the cache
// for the NEXT one.
func (d *Driver) updateDeliveryMarkCount(id, cwd string, at time.Time, count int, size int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	prior, ok := d.delivered[id]
	if !ok || prior.Cwd != cwd || !prior.At.Equal(at) {
		return
	}
	prior.Count = count
	prior.Size = size
	d.delivered[id] = prior
	d.saveDeliveryLocked()
}

// forgetDelivery drops a session's delivery mark. Called from Close (#111,
// mirroring forgetStranded): a destroyed session's `turns` denominator is
// gone with it, the same way its composer is.
func (d *Driver) forgetDelivery(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.delivered, id)
	d.saveDeliveryLocked()
}

// sweepDeliveryLocked drops marks older than deliveryMarkRetention. Caller
// holds d.mu. Same shape as sweepStrandedLocked, longer clock.
func (d *Driver) sweepDeliveryLocked() {
	if len(d.delivered) == 0 {
		return
	}
	now := d.now()
	for id, rec := range d.delivered {
		if now.Sub(rec.At) > deliveryMarkRetention {
			delete(d.delivered, id)
		}
	}
}

func (d *Driver) saveDeliveryLocked() {
	if d.store == nil {
		return
	}
	_ = d.store.Save(deliveryFileName, deliveryFile{Records: d.delivered})
}

// loadDelivery restores delivery marks at startup, sweeping anything already
// past deliveryMarkRetention — same "sweep on load" shape as loadStranded.
func (d *Driver) loadDelivery() {
	if d.store == nil {
		return
	}
	var f deliveryFile
	found, err := d.store.Load(deliveryFileName, &f)
	if err != nil || !found || len(f.Records) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.delivered = f.Records
	d.sweepDeliveryLocked()
	d.saveDeliveryLocked()
}

// stampSinceLocked fills §2.3's Since: when this status was FIRST observed to
// hold, not when it began. Caller holds d.mu.
//
// For a session holding unsent input the evidence also gains the age, because
// that is the number a human needs and the one that distinguishes "somebody is
// typing" from "nobody is ever coming back". A caller reading `since` can
// compute it; a caller reading a log line cannot.
// attachHint describes how a person gets a terminal onto this session (§2.8).
//
// The binary path is this machine's, resolved the same way every other
// invocation resolves it — which matters, because the reason FLEET_TMUX_BIN
// exists is that a non-interactive shell on these machines does not have the
// multiplexer on PATH. A hint containing a bare "tmux" would work when tested
// interactively and fail exactly where a supervisor would run it.
//
// No remote form is produced. This driver knows the machine it runs on; it
// does not know how a caller reaches that machine, and inventing an ssh line
// would be this service asserting a network topology it cannot see (§7.2).
func (d *Driver) attachHint(session string) *fleet.AttachHint {
	bin := d.attachBin()
	// muster #545: the server the session is on. A session that is still on the
	// default server (started before the move) has no -L; every other one does,
	// and a bare `attach-session` would not find it.
	srv := d.serverFor(session)
	return &fleet.AttachHint{
		Kind:   "multiplexer",
		Target: session,
		// -t takes the name verbatim; ids here routinely contain emoji and
		// spaces, which is why this is argv and not a command string.
		Command: append(append([]string{bin}, serverArgv(srv, nil)...), "attach-session", "-t", session),
		// -r attaches read-only: the viewer sees the session and cannot type
		// into it. This is the one a supervisor should offer for "watch",
		// because the read-write attachment shares a real keyboard with
		// whatever the agent is doing.
		ReadOnly: append(append([]string{bin}, serverArgv(srv, nil)...), "attach-session", "-r", "-t", session),
		// The multiplexer permits many concurrent clients on one session, so
		// attaching never evicts anyone.
		Shared: true,
	}
}

// attachBin resolves the multiplexer to an absolute path for the hint.
//
// The driver itself can run a bare "tmux" because whatever PATH it inherited
// resolved it. A hint is executed somewhere else entirely — possibly by a
// supervisor's non-interactive shell, which on these machines gets a bare PATH
// that does not include the package manager's prefix. Handing out a name that
// works here and not there would produce a hint that fails only in production,
// which is the same trap FLEET_TMUX_BIN exists for.
//
// Falls back to the configured value when resolution fails: a name is a worse
// answer than a path, and still better than nothing.
func (d *Driver) attachBin() string {
	if filepath.IsAbs(d.bin) {
		return d.bin
	}
	if resolved, err := exec.LookPath(d.bin); err == nil {
		return resolved
	}
	return d.bin
}

// memoryLocked returns what the driver remembers of a pane's last screen.
// Caller holds d.mu.
// noteComposerAbsentLocked logs, once per distinct screen, the row shape of a
// session that reads unknown because no composer was found on it (muster#569).
// The shape is structure only (screenShape): no row's text reaches the log, and
// nothing is exposed to a client. A screen that stays unchanged is not logged
// again, so a session parked on one for hours costs one line. Caller holds d.mu
// and calls this before recording the observation, which is what makes
// "unchanged" mean unchanged since the last read.
func (d *Driver) noteComposerAbsentLocked(id string, st fleet.SessionState, c paneCapture, captured bool, digest string) {
	if !captured || st.Status != fleet.StatusUnknown || digest == "" {
		return
	}
	if prior, ok := d.observed[id]; ok && prior.digest == digest {
		return
	}
	shape, ok := composerAbsentShape(c)
	if !ok {
		return
	}
	log.Printf("tmux: session %q reads unknown with no composer on screen: shape=%s digest=%s",
		id, shape, digest)
}

func (d *Driver) memoryLocked(id string) paneMemory {
	prior, ok := d.observed[id]
	if !ok || prior.digest == "" {
		return paneMemory{}
	}
	at := prior.digestSince
	if at.IsZero() {
		at = prior.at
	}
	return paneMemory{known: true, digest: prior.digest, at: at}
}

// digestSinceLocked returns when id's pane was first seen showing digest:
// the remembered time if the previous observation already showed it, or now
// if this read is the first to see it (#159 — see observation.digestSince).
// Call it BEFORE overwriting d.observed[id]. Caller holds d.mu.
func (d *Driver) digestSinceLocked(id, digest string, now time.Time) time.Time {
	if prior, ok := d.observed[id]; ok && digest != "" && prior.digest == digest {
		if !prior.digestSince.IsZero() {
			return prior.digestSince
		}
		return prior.at
	}
	return now
}

// restoredWaitingInputSince reports whether the CURRENT waiting_input status
// of the run of id that started at created is known — either from this
// instance's own in-memory observation, or from a record persisted to disk
// before this instance started — to predate this service's current process, and
// since when.
//
// This is the exact "restored" fact stampSinceLocked already computes for a
// State/List read's Evidence line (see that function, immediately below):
// muster #124's own field report quoted that evidence verbatim —
// "unchanged for 49m0s (age carried from before this service restarted)".
// What #124 found missing is that Discard's OWN failure messages
// (discardIncomplete, discardProvenFutile) never carried this same fact, so
// an operator seeing a 409 had to separately call State(), notice the
// phrase, and do the correlation by hand — which is exactly what #124's
// report spent two follow-up comments doing. This is factored out as its
// own method (rather than inlined at Discard's call sites) so it reads the
// SAME two sources stampSinceLocked reads, under the same rules, and can never
// silently drift into a second, slightly different definition of
// "restored".
//
// Locks d.mu itself — unlike stampSinceLocked, which assumes the caller
// already holds it (it runs inside State/List's own locked section).
// Discard does not hold d.mu at its call site, so this manages its own.
func (d *Driver) restoredWaitingInputSince(id string, created time.Time) (time.Time, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if prior, ok := d.observed[id]; ok && prior.created.Equal(created) && prior.digest != "" {
		// This instance has seen the screen: what it saw is the answer.
		return prior.statusSince, prior.status == fleet.StatusWaitingInput && prior.sinceRestored
	}
	if rec, ok := d.persistedRecord(id, created); ok &&
		rec.Status == string(fleet.StatusWaitingInput) && !rec.StatusSince.IsZero() {
		return rec.StatusSince, d.savedBeforeStart(rec)
	}
	return time.Time{}, false
}

// restartNote reports restoredWaitingInputSince's fact as a ready-to-append
// clause, and ok=false when it does not apply to id.
//
// The phrase deliberately reuses stampSinceLocked's own wording ("carried
// from before this service restarted") verbatim rather than inventing new
// prose, so an operator who has already seen that phrase on a State() read
// recognizes it immediately here.
//
// Factored out of what used to be withRestartNote's own body so muster
// #131 can reuse the fact on Send's OutcomeUnknown receipts (see
// withRestartNoteReason) without also carrying Discard's remedy clause below
// — that clause is specific to a stuck composer C-u cannot move; Send's own
// Reason strings already say how to retry, and appending Discard's advice
// there would be wrong for what the caller is looking at.
func (d *Driver) restartNote(id string, created time.Time) (string, bool) {
	since, restored := d.restoredWaitingInputSince(id, created)
	if !restored {
		return "", false
	}
	return fmt.Sprintf("this composer's unsent-input status was already "+
		"holding before this service's current process started (age carried "+
		"from before this service restarted, since %s)",
		since.Format(time.RFC3339)), true
}

// withRestartNote appends restartNote's fact, plus Discard's own remedy
// clause, to err's message when it applies to id, and returns err unchanged
// otherwise (including when err is nil). Wrapped with %w so
// errors.Is(_, ErrAmbiguousTarget) still holds on the result — every caller
// of Discard's error checks that kind, and appending a note by plain string
// concatenation instead would silently break that check for exactly the
// sessions this note is meant to help.
func (d *Driver) withRestartNote(id string, created time.Time, err error) error {
	if err == nil {
		return err
	}
	note, ok := d.restartNote(id, created)
	if !ok {
		return err
	}
	return fmt.Errorf("%w; %s — closing the session is the one remedy known "+
		"to work against a residue in that condition", err, note)
}

// withRestartNoteReason appends restartNote's fact to reason when it applies
// to id, and returns reason unchanged otherwise. muster #131: the same
// correlation Discard's 409s carry via withRestartNote, reused on Send's own
// OutcomeUnknown receipts — a caller retrying a swallowed submit or an
// unconfirmed paste should not have to cross-reference a separate State()
// read to learn the session's waiting_input status predates this service's
// current process. Unlike withRestartNote this never wraps an error — every
// Send call site below already returns (fleet.DeliveryReceipt, nil) on this
// path, so there is no error kind to preserve.
func (d *Driver) withRestartNoteReason(id string, created time.Time, reason string) string {
	note, ok := d.restartNote(id, created)
	if !ok {
		return reason
	}
	return reason + "; " + note
}

// Returns the state and whether its `since` was carried from a previous
// instance — the caller must store that on the observation, or the provenance
// is lost the moment the value is cached and every later read presents a
// second-hand age as one this instance measured.
//
// captured is false when the read observed nothing (a driver malfunction, not
// a status). Such a read is stamped from the start of the gap, and never
// touches the last real observation — see recordObservationLocked (#278).
//
// created is the start time of the session being read. The caller has already
// dropped what was remembered of any other run of the name (noteRunLocked); the
// saved record is compared here.
//
// The saved record is consulted only while this instance has not read this
// run's screen (digest is empty: nothing yet, a probe, or failed captures).
// Once it has, a status that differs from the remembered one is a change it saw
// itself, and the saved one — a state read saves nothing — is out of date: no
// restart stands between it and now (muster #771).
func (d *Driver) stampSinceLocked(id string, created time.Time, st fleet.SessionState, now time.Time, captured bool) (fleet.SessionState, bool) {
	since := now
	restored := false
	if prior, ok := d.observed[id]; !captured && ok && !prior.statusSince.IsZero() {
		// The unknown status began when the reads started failing, not now:
		// a gap that lasts ten polls is one stretch of unknown.
		if !prior.gapSince.IsZero() {
			since = prior.gapSince
		}
		st.Since = &since
		return st, false
	}
	if prior, ok := d.observed[id]; ok && prior.status == st.Status && !prior.statusSince.IsZero() {
		since = prior.statusSince
		restored = prior.sinceRestored
	} else if rec, saved := d.persistedRecord(id, created); saved && prior.digest == "" &&
		rec.Status == string(st.Status) && !rec.StatusSince.IsZero() {
		// No in-memory sighting, but the same status was recorded for this run:
		// by the instance before this one, or by this one under the name the
		// run had before something outside renamed it. Carrying it is the
		// difference between reporting a 14-hour stall and reporting the
		// service's own uptime.
		since = rec.StatusSince
		restored = d.savedBeforeStart(rec)
	}
	st.Since = &since

	if st.Status == fleet.StatusWaitingInput && strings.Contains(st.Evidence, "unsent input") {
		if age := now.Sub(since); age > unsentAgeWorthMentioning {
			st.Evidence += "; unchanged for " + age.Round(time.Minute).String()
		}
	}
	// Say where the number came from. §5.2 forbids presenting inference as
	// observation, and an age this instance did not measure is exactly that —
	// the value is worth keeping, the provenance is not optional.
	if restored {
		st.Evidence += " (age carried from before this service restarted)"
	}
	return st, restored
}

// recordObservationLocked stores what a read saw of a pane. Caller holds d.mu.
//
// A read that captured nothing (captured == false) is a driver malfunction, and
// its own classification says so: not an observation about the session. If an
// earlier real observation exists it is KEPT as it is, with only gapSince
// marked, so that when the next good read finds the same status the `since`
// carries across the gap instead of restarting at now (#278).
//
// This covers every cause alike: a chunk-wide failure and a partial one (some
// captures in an invocation missing) both arrive here as captured == false for
// the panes that came back empty, and the sessions that did capture in the same
// invocation are untouched by it.
//
// With no earlier observation there is nothing to protect, and the unknown read
// is stored as a first sighting, as it always was.
func (d *Driver) recordObservationLocked(id string, o observation, captured bool, since time.Time) {
	if !captured {
		if prior, ok := d.observed[id]; ok && !prior.statusSince.IsZero() {
			prior.gapSince = since
			d.observed[id] = prior
			return
		}
	}
	prior, had := d.observed[id]
	// A read that saw no prompt keeps the last one that did (muster#467); a
	// read that saw one replaces it. See observation.prompt.
	if o.prompt.at.IsZero() && had {
		o.prompt = prior.prompt
	}
	// #621: a turn's start is what lets a session with no record prove the
	// account served after a refusal — by FINISHING a turn, never by merely
	// being seen working. Derived here, from the previous observation and this
	// read, so both callers get the same answer. See turnTracking.
	o.turnStart, o.cleanTurnStart = turnTracking(prior, had, o)
	d.observed[id] = o
}

// turnTracking derives, from the previous observation of a pane and this read,
// the start of the turn currently in progress and the start of the most recent
// turn this driver saw the pane FINISH cleanly (#621).
//
// The point is the no-record case: with no record store, a session's proof that
// the account serves after a refusal is a turn this driver saw running and then
// saw end. Two rules follow.
//
// A turn already running the first time this driver looks at a session has no
// known start — it may have begun before the refusal a block carries — so it
// proves nothing and is given none. A start is recorded only at a transition
// INTO working from a settled, non-working status, which is the first read that
// can honestly date it. It is then kept through every read that still finds the
// pane working, and through a read that observed nothing (unknown).
//
// A clean turn's start is that turn's own beginning, replaced only when a newer
// turn ends cleanly. A turn that ends on a notice (quota_blocked) or with a
// failed last turn is not an answer the account served, so neither is recorded;
// a non-idle end, clean or not, still ends the turn in progress.
func turnTracking(prior observation, had bool, o observation) (turnStart, cleanTurnStart time.Time) {
	// A sighting that read no screen (noteSighting) is not a settled state a
	// turn could have started from.
	if !had || prior.status == "" {
		return time.Time{}, time.Time{}
	}
	turnStart = prior.turnStart
	cleanTurnStart = prior.cleanTurnStart
	switch o.status {
	case fleet.StatusWorking:
		if prior.status != fleet.StatusWorking && prior.status != fleet.StatusUnknown {
			// A transition into working from a settled, non-working status.
			turnStart = o.at
		}
		return turnStart, cleanTurnStart
	case fleet.StatusUnknown:
		// A read that observed nothing says nothing about the turn.
		return turnStart, cleanTurnStart
	}
	// Settled and not working: the turn, if one was running, ended here.
	if !turnStart.IsZero() && o.status == fleet.StatusIdle && !o.lastTurnFailed {
		cleanTurnStart = turnStart
	}
	return time.Time{}, cleanTurnStart
}

// cleanTurnSince is the start of the most recent turn this driver saw session id
// FINISH cleanly (observation.cleanTurnStart), or the zero time for a session
// never observed or never seen to finish one. It is the no-record half of
// #621's proof: a record-free session proves the account serves by ending a
// turn whose beginning is later than the refusal.
func (d *Driver) cleanTurnSince(id string) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.observed[id].cleanTurnStart
}

// reportedPrompt is the prompt a state read of this session published within
// promptSightingTTL, if any. It is the other half of a respond that finds none:
// whether the state a client acted on had said one was there.
func (d *Driver) reportedPrompt(id string) (promptSighting, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	seen := d.observed[id].prompt
	if seen.at.IsZero() || d.now().Sub(seen.at) > promptSightingTTL {
		return promptSighting{}, false
	}
	return seen, true
}

// persistedRecord reads the durable record of the run of id that started at
// created. A record with another start time belongs to another session that
// held the name, and one with none has never been matched to a run: neither is
// returned (muster #771). Caller holds d.mu.
func (d *Driver) persistedRecord(id string, created time.Time) (sessionRecord, bool) {
	if d.store == nil {
		return sessionRecord{}, false
	}
	rec, ok := d.loadRecords()[id]
	if !ok || !rec.Created.Equal(created) {
		return sessionRecord{}, false
	}
	return rec, true
}

// savedBeforeStart reports whether rec's status was held before this driver was
// made, which is what "carried from before this service restarted" claims.
func (d *Driver) savedBeforeStart(rec sessionRecord) bool {
	return !rec.StatusSince.After(d.born)
}

// walkHighlight moves an unnumbered menu's highlight from its current row to
// choice with arrow keys, and reports whether a fresh read shows it there
// (muster#171). It never confirms anything itself.
//
// Arrival is read, not assumed from the key count: a press the menu swallows
// leaves the highlight short of the chosen row, and confirming then would
// answer with a row nobody chose. The prompt's nonce is checked on every
// read too — it covers the question and options but not the highlight, so
// it holds still while the highlight moves and changes only if the question
// itself was replaced mid-walk.
//
// The arrows go in ONE send-keys call, and that was measured, not assumed
// (muster#205): the runtime's unnumbered trust menu and a numbered
// picker of eight rows applied every press of a burst of up to seven. A burst
// does lose presses elsewhere — beside a preview pane (#204), and on a list
// whose first press moves focus to another control — so this is not a rule
// for other layouts: measure the layout, or send one key per call as
// answerPreview does. Should a menu ever keep only some of the arrows, the
// read-back below turns it into `unknown` with nothing confirmed.
func (d *Driver) walkHighlight(ctx context.Context, paneID string, before *fleet.SessionPrompt, choice int) (bool, string, error) {
	key, n := "Down", choice-before.Selected
	if n < 0 {
		key, n = "Up", -n
	}
	args := []string{"send-keys", "-t", paneID}
	for i := 0; i < n; i++ {
		args = append(args, key)
	}
	if _, err := d.run(ctx, d.bin, args...); err != nil {
		return false, "", err
	}
	target := "option " + strconv.Itoa(choice) + " (" + before.Options[choice-1] + ")"
	verdict, _ := d.awaitPrompt(ctx, paneID, func(now *fleet.SessionPrompt) promptVerdict {
		switch {
		case now == nil || now.Nonce != before.Nonce:
			return promptDiverged
		case now.Selected == choice:
			return promptArrived
		}
		return promptPending
	})
	switch verdict {
	case promptArrived:
		return true, "", nil
	case promptDiverged:
		return false, "pressed " + key + " to move the highlight toward " + target +
			" on a menu without numbers, and the prompt changed before anything " +
			"was confirmed; no confirm key was sent", nil
	}
	return false, "pressed " + key + " " + strconv.Itoa(n) + " time(s) to reach " + target +
		" on a menu without numbers, but the highlight did not arrive there; no " +
		"confirm key was sent, so the prompt is still up and unanswered, with the " +
		"highlight possibly moved", nil
}

// promptVerdict is what one read of the pane says about a key just sent.
type promptVerdict int

const (
	// promptPending: not there yet — read again until the window closes.
	promptPending promptVerdict = iota
	// promptArrived: the screen shows what the key was sent to produce.
	promptArrived
	// promptDiverged: the screen shows something else entirely; waiting
	// longer cannot turn it into the expected result.
	promptDiverged
)

// awaitPrompt re-reads the pane until judge says the key it follows has
// either landed or gone somewhere else, or promptClearWindow runs out
// (reported as promptPending, with the last prompt read). It is the one
// read-after-keypress loop the respond paths share, so every key they send is
// corroborated the same way rather than each path growing its own timing.
func (d *Driver) awaitPrompt(ctx context.Context, paneID string, judge func(*fleet.SessionPrompt) promptVerdict) (promptVerdict, *fleet.SessionPrompt) {
	return d.awaitPromptShape(ctx, paneID, func(p *fleet.SessionPrompt, _ menuShape) promptVerdict { return judge(p) })
}

// awaitPromptShape is awaitPrompt for a caller that also needs the menu's shape.
func (d *Driver) awaitPromptShape(ctx context.Context, paneID string, judge func(*fleet.SessionPrompt, menuShape) promptVerdict) (promptVerdict, *fleet.SessionPrompt) {
	deadline := d.now().Add(promptClearWindow)
	var last *fleet.SessionPrompt
	for {
		if sc, ok := d.captureForClassify(ctx, paneID); ok {
			var shape menuShape
			last, shape = parsePromptShape(sc)
			if v := judge(last, shape); v != promptPending {
				return v, last
			}
		}
		if d.now().After(deadline) || ctx.Err() != nil {
			return promptPending, last
		}
		select {
		case <-ctx.Done():
		case <-time.After(promptClearInterval):
		}
	}
}

// sameMultiSelectQuestion reports whether b is still the multi-select question
// a was: the same option labels with the checkboxes set aside, and the same
// question text. Tick state is what the caller is changing, so it is exactly
// what this comparison ignores.
//
// The dialog's tab bar used to ride inside the question text, so ticking the
// first box flipped this question's own tab from ☐ to ☒ and the comparison had
// to set that aside. Question no longer carries the header (muster#204),
// so there is nothing to set aside: the header is part of the nonce instead.
func sameMultiSelectQuestion(a, b *fleet.SessionPrompt) bool {
	return sameMultiSelectQuestionAround(a, b, 0)
}

// sameMultiSelectQuestionAround is sameMultiSelectQuestion with option skip
// (1-based; 0 sets none aside) left out of the comparison. It exists for the
// one row whose label the caller changes on purpose: the free-text row, whose
// label becomes the text typed into it (muster#206).
func sameMultiSelectQuestionAround(a, b *fleet.SessionPrompt, skip int) bool {
	if a == nil || b == nil || !b.MultiSelect || len(a.Options) != len(b.Options) {
		return false
	}
	for i := range a.Options {
		if i == skip-1 {
			continue
		}
		la, _, _ := checkboxLabel(a.Options[i])
		lb, _, _ := checkboxLabel(b.Options[i])
		if la != lb {
			return false
		}
	}
	return a.Question == b.Question
}

// answerMultiSelect answers a multi-select question with a set
// (muster#176): it flips exactly the boxes whose tick differs from the
// set, then moves the dialog on ONE step — to the next question, or to the
// review screen #159 recognises — and stops there. It never confirms the
// review screen; that is the caller's own choice on its own nonce.
//
// # What was measured, and what each step reuses
//
// Live, on one runtime build, on a single-question and a two-question
// dialog:
//
//   - a digit flips that box and nothing else — the highlight does not move
//     and the dialog does not advance — so it is #168's digit-alone keypress,
//     sent once per box, never as a burst (#168 measured a burst losing a
//     digit), and each flip is read back before the next is sent;
//   - Right moves to the next tab, ticks kept — and after the last question
//     that tab is the review screen, "Ready to submit your answers?" over
//     Submit answers / Cancel, the exact chrome reviewScreenPrompt matches;
//   - off the checkboxes — on the free-text row, the unnumbered Submit row
//     below it, or the chat row — the free-text field has focus: Right moves
//     its cursor and the dialog stays put, and a digit is TYPED into it
//     rather than flipping a box (found by the live end-to-end run, after
//     the unit model had missed it). Up from any of them walks back one row
//     at a time to the last checkbox. So before any other key the highlight
//     is moved onto a checkbox row, one Up at a time, each read back.
//
// Every key is followed by a read (awaitPrompt). A key that did not land
// stops the sequence there: nothing further is sent, and the receipt says
// which boxes were already flipped. Resending the same set with the fresh
// nonce is then safe, because the set names the end state, not the moves.
func (d *Driver) answerMultiSelect(ctx context.Context, target *paneRow, before *fleet.SessionPrompt, boxes int, closed bool, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	paneID := target.paneID
	for _, c := range resp.Choices {
		if c > boxes {
			return fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeRefused,
				Reason: "option " + strconv.Itoa(c) + " is not a checkbox on this " +
					"question; its checkboxes are options 1-" + strconv.Itoa(boxes),
			}, nil
		}
	}
	if boxes > 9 {
		// A digit is one keypress for 1-9 only; this shape has not been
		// seen with more boxes, and guessing its keys is not answering.
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  "this question has more checkboxes than one digit can reach",
		}, nil
	}
	// muster#206: the caller's own words, typed into the free-text row
	// that sits directly under the boxes. Decided from the screen already
	// read, before any key is sent, like every other refusal here.
	var text string
	freeIdx := 0
	if resp.Text != nil {
		var refusal string
		if text, refusal = freeTextPayload(resp); refusal != "" {
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: refusal}, nil
		}
		if !before.FreeText {
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: notFreeTextReason(before)}, nil
		}
		freeIdx = freeTextRow(before)
	}
	want := make([]bool, boxes)
	for _, c := range resp.Choices {
		want[c-1] = true
	}
	have := promptTicks(before, boxes)
	// textRow is the free-text row when it is counted among the boxes: it holds
	// text already, on the design with no chat row (muster#822). The highlight
	// never rests there, and a receipt never repeats what it holds.
	textRow := 0
	if closed && boxes == len(before.Options) {
		textRow = boxes
	}
	// rest is the last row the highlight may sit on while keys are sent.
	rest := boxes
	if textRow > 0 {
		rest--
	}

	label := func(i int) string {
		if i == textRow {
			return strconv.Itoa(i) + " (the free-text row)"
		}
		l, _, _ := checkboxLabel(before.Options[i-1])
		return strconv.Itoa(i) + " (" + l + ")"
	}
	var done []string
	progress := func() string {
		if len(done) == 0 {
			return "no box was flipped"
		}
		return "flipped " + strings.Join(done, ", ")
	}
	resend := "; nothing further was sent. Read the state again and resend the same " +
		"choices with the new nonce: the set names the end state, so the boxes " +
		"already flipped are not flipped twice"
	if resp.Text != nil {
		resend = "; nothing further was sent. Read the state again before answering: the " +
			"boxes already flipped are not flipped twice, but text that reached the free-text " +
			"row stays there, and a row that holds text is no longer recognised as free-text " +
			"(prompt.freeText), so answer that one with choices alone or cancel it"
	}
	unknown := func(what string) (fleet.DeliveryReceipt, error) {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeUnknown,
			Reason:  progress() + "; " + what + resend,
		}, nil
	}

	cur := before
	// same is this question with its ticks — and, once text is going in, its
	// free-text row — set aside; skip is that row, 0 while nothing is typed.
	skip := 0
	same := func(a, b *fleet.SessionPrompt) bool { return sameMultiSelectQuestionAround(a, b, skip) }

	// moveOntoBox puts the highlight on a checkbox row. Off the checkboxes the
	// free-text field has focus (measured): a digit is typed into it instead of
	// flipping a box, and Right moves its cursor instead of the dialog. Each Up
	// is read back; the bound is the rows below the boxes, plus the unnumbered
	// Submit row. ok is false when the receipt is final.
	moveOntoBox := func() (rcpt fleet.DeliveryReceipt, ok bool, err error) {
		for press := 0; cur.Selected < 1 || cur.Selected > rest; press++ {
			if press > len(cur.Options)-rest+1 {
				r, e := unknown("the highlight could not be moved onto a checkbox row, " +
					"where the key that moves the dialog on is not swallowed")
				return r, false, e
			}
			if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, "Up"); err != nil {
				return fleet.DeliveryReceipt{}, false, fmt.Errorf("respond: %w", err)
			}
			prev := cur
			verdict, now := d.awaitPrompt(ctx, paneID, func(now *fleet.SessionPrompt) promptVerdict {
				switch {
				case !same(prev, now):
					return promptDiverged
				case now.Selected != prev.Selected:
					return promptArrived
				}
				return promptPending
			})
			if verdict != promptArrived {
				r, e := unknown("the highlight did not move off a row where the key " +
					"that moves the dialog on is swallowed")
				return r, false, e
			}
			cur = now
		}
		return fleet.DeliveryReceipt{}, true, nil
	}
	// The highlight goes onto a checkbox FIRST, before any digit.
	if rcpt, ok, err := moveOntoBox(); !ok {
		return rcpt, err
	}

	for i := 1; i <= boxes; i++ {
		if want[i-1] == have[i-1] {
			continue
		}
		if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, strconv.Itoa(i)); err != nil {
			return fleet.DeliveryReceipt{}, fmt.Errorf("respond: %w", err)
		}
		prev := cur
		verdict, now := d.awaitPrompt(ctx, paneID, func(now *fleet.SessionPrompt) promptVerdict {
			if !same(prev, now) {
				return promptDiverged
			}
			got := promptTicks(now, boxes)
			old := promptTicks(prev, boxes)
			for j := range got {
				if (j == i-1) == (got[j] == old[j]) {
					return promptPending
				}
			}
			return promptArrived
		})
		switch verdict {
		case promptDiverged:
			return unknown("the question changed after option " + label(i) +
				" was pressed, so it was not confirmed flipped")
		case promptPending:
			return unknown("option " + label(i) + " did not read back as flipped")
		}
		cur = now
		done = append(done, label(i))
	}

	if resp.Text != nil {
		// Down onto the free-text row, one key per call and each read back: a
		// digit there would only TOGGLE its tick (measured), and the field
		// takes focus only when the highlight is on it. The row's own tick
		// follows the text — typing ticks it (measured) — so the boxes are
		// already at their end state before any of this.
		for press := 0; cur.Selected != freeIdx; press++ {
			if press > freeIdx {
				return unknown("the highlight could not be moved onto the free-text row")
			}
			if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, "Down"); err != nil {
				return fleet.DeliveryReceipt{}, fmt.Errorf("respond: %w", err)
			}
			prev := cur
			verdict, now := d.awaitPrompt(ctx, paneID, func(now *fleet.SessionPrompt) promptVerdict {
				switch {
				case !same(prev, now):
					return promptDiverged
				case now.Selected != prev.Selected:
					return promptArrived
				}
				return promptPending
			})
			if verdict != promptArrived {
				return unknown("the highlight did not move down toward the free-text row")
			}
			cur = now
		}
		skip = freeIdx
		rcpt, typed, refused, err := d.typeIntoFreeTextRow(ctx, target, cur, freeIdx, text, func(now *fleet.SessionPrompt) bool {
			return same(cur, now)
		})
		if err != nil || refused {
			return rcpt, err
		}
		// Typing ticks the row (measured), and an answer whose box is clear is
		// not one the runtime hands over — so the tick is read, not assumed.
		if _, ticked, _ := checkboxLabel(typed.Options[freeIdx-1]); !ticked {
			return unknown("the text reached the free-text row but its box did not read back as ticked, " +
				"so it would not be handed over")
		}
		cur = typed
		// Back onto a checkbox: Right is swallowed by the field.
		if rcpt, ok, err := moveOntoBox(); !ok {
			return rcpt, err
		}
	}

	if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, "Right"); err != nil {
		return fleet.DeliveryReceipt{}, fmt.Errorf("respond: %w", err)
	}
	prev := cur
	verdict, next := d.awaitPrompt(ctx, paneID, func(now *fleet.SessionPrompt) promptVerdict {
		switch {
		case now == nil:
			return promptPending // a repaint mid-frame, or the dialog closed: read on
		case closed && same(prev, now) && now.Selected == 0:
			return promptArrived // on the Submit row: see below
		case same(prev, now):
			return promptPending
		}
		return promptArrived
	})
	// muster#822, measured: a lone question on the design with no chat row has
	// no next tab, so Right only puts the highlight on its Submit row, and Enter
	// there hands it in. The row is read before the key, not assumed.
	handedIn, onSubmit := false, closed && verdict == promptArrived && next != nil && same(prev, next)
	if onSubmit {
		sc, ok := d.captureForClassify(ctx, paneID)
		var now *fleet.SessionPrompt
		var shape menuShape
		if ok {
			now, shape = parsePromptShape(sc)
		}
		if !shape.onClosing || !same(prev, now) {
			return unknown("the highlight left the checkboxes, but the Submit row did not read back " +
				"as highlighted, so Enter was not pressed")
		}
		if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, "C-m"); err != nil {
			return fleet.DeliveryReceipt{}, fmt.Errorf("respond: %w", err)
		}
		verdict, next = d.awaitPrompt(ctx, paneID, func(now2 *fleet.SessionPrompt) promptVerdict {
			if now2 != nil && same(prev, now2) {
				return promptPending
			}
			return promptArrived
		})
		handedIn = verdict == promptArrived
	}

	var ticked []string
	for i := 1; i <= boxes; i++ {
		if want[i-1] {
			ticked = append(ticked, label(i))
		}
	}
	answered := "ticked no box"
	if len(ticked) > 0 {
		answered = "ticked " + strings.Join(ticked, ", ")
	}
	if len(done) > 0 {
		answered += " (" + progress() + ")"
	} else if len(ticked) > 0 {
		answered += " (already ticked exactly so; no box was flipped)"
	}
	if resp.Text != nil {
		answered += ", and " + freeTextTyped(text, freeIdx)
	}
	if resp.Nonce == "" {
		answered += "; answered without a nonce, so nothing verified the prompt " +
			"had not changed since it was read"
	}
	switch {
	case handedIn:
		// Whatever is on screen now is not this dialog's: it had one question.
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeSubmitted,
			Reason: answered + ", and handed the question in: it has no review screen, and it " +
				"left the screen",
		}, nil
	case verdict == promptArrived && reviewScreenPrompt(next):
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeSubmitted,
			Reason: answered + ", and moved on to the dialog's review screen. The " +
				"answers are NOT handed over yet: answer that screen with choice 1 " +
				"(Submit answers) and its own nonce",
		}, nil
	case verdict == promptArrived:
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeSubmitted,
			Reason:  answered + ", and moved on to the next question of the dialog",
		}, nil
	case next == nil:
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeSubmitted,
			Reason:  answered + ", and the question left the screen with no prompt in its place",
		}, nil
	}
	return fleet.DeliveryReceipt{
		Outcome: fleet.OutcomeUnknown,
		Reason: answered + ", but the dialog did not move on: the question is still " +
			"on screen with those ticks. Read the state again before answering further",
	}, nil
}

// promptCleared waits briefly for the answered prompt to leave the screen.
//
// "Still the same prompt" is the only outcome that means the keypress did not
// register; a different prompt counts as cleared, because the session moved on
// and the caller's answer had its effect.
func (d *Driver) promptCleared(ctx context.Context, paneID, was string) bool {
	deadline := d.now().Add(promptClearWindow)
	for {
		if sc, ok := d.captureForClassify(ctx, paneID); ok {
			if now := parsePrompt(sc); now == nil || now.Nonce != was {
				return true
			}
		}
		if d.now().After(deadline) || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(promptClearInterval):
		}
	}
}

// feedbackCardRefusalFor reads a pane afresh and names the runtime's
// feedback-draft card as the reason a delivery cannot proceed, when that is what
// the pane shows (muster#215). Fail-open on an unreadable pane: the caller
// keeps whatever wording it already had.
func (d *Driver) feedbackCardRefusalFor(ctx context.Context, paneID string) (string, bool) {
	sc, ok := d.captureForClassify(ctx, paneID)
	if !ok {
		return "", false
	}
	return feedbackNoticeRefusal(sc)
}

// receptive reports whether a pane's runtime is in a state where a keystroke
// will be received, by looking for the COMPOSER.
//
// # Why the composer is the signal, and not a timer
//
// The composer is the runtime's input widget. It is painted by the same
// component that reads keys, and it cannot appear on screen before that
// component is running — so its presence is evidence about the input path
// itself rather than about elapsed time. A clock proves nothing: the same
// wall-clock delay is comfortable on an idle machine and far too short on a
// loaded one, after a cold boot, or when the startup files a created session
// now reads are slow. That is the same class of assumption the login-shell
// work already had to stop making.
//
// # What it does NOT prove, said plainly
//
// A painted composer is strong evidence, not proof, that a keystroke will be
// consumed: the widget could in principle be drawn a moment before the input
// loop attaches. This is why it is only half the mechanism. The other half is
// confirmSubmitted, which checks AFTERWARDS whether the submit actually took —
// positive evidence rather than inference. The gate removes the common case;
// the confirmation makes the remaining case honest instead of silent.
//
// blocked reports a selection menu, which is receptive to keys but not to
// TEXT: pasting into one drives the menu instead of delivering a message.
func (d *Driver) receptive(ctx context.Context, paneID string) (ready, blocked bool) {
	sc, ok := d.captureForClassify(ctx, paneID)
	if !ok {
		// Fail closed: an unreadable pane is not a receptive one. Returning
		// "ready" here on the theory that the capture is probably fine is how
		// this defect is reintroduced.
		return false, false
	}
	if _, b := selectionPrompt(sc); b {
		return false, true
	}
	// composerClipped counts as receptive too (muster#134): a painted
	// composer this driver could not read in full is still a painted
	// composer — the runtime is up and taking input, which is all this
	// gate decides. What it does NOT decide is whether that composer is
	// safe to write into; that is Send's own composerText check, further
	// down the call path, which fails closed for exactly this scan result.
	_, scan := composerText(sc)
	return scan != composerAbsent, false
}

// awaitReceptive waits, within the call's own budget, for the runtime to be
// able to receive input.
//
// It does NOT wait for startup. §4.4 bounds every call by the driver's
// declared deadline, and a runtime takes far longer to paint than that
// deadline allows — so a Send that blocked until a freshly created session was
// ready would be a driver overrunning its own declaration. What this covers is
// the short race, and beyond that it reports not-ready so the caller is told
// rather than silently stranded.
//
// settleNewSession keeps its own, much longer readiness loop for the one
// case where waiting out a full startup is the point.
func (d *Driver) awaitReceptive(ctx context.Context, paneID string) (ready, blocked bool) {
	deadline := d.now().Add(sendReceptiveWindow)
	for {
		ready, blocked = d.receptive(ctx, paneID)
		if ready || blocked {
			return ready, blocked
		}
		if d.now().After(deadline) || ctx.Err() != nil {
			return false, false
		}
		select {
		case <-ctx.Done():
			return false, false
		case <-time.After(sendReceptiveInterval):
		}
	}
}

func (d *Driver) confirmSubmitted(ctx context.Context, paneID string, key pasteKey, atCount int) bool {
	start := d.now()
	deadline := start.Add(submitConfirmWindow)
	for {
		if sc, ok := d.captureForClassify(ctx, paneID); ok {
			// composerClipped must NOT confirm here (muster#134):
			// unlike composerFound with text=="", a clipped screen carries
			// no assurance the composer is actually empty — it is simply
			// unreadable in full. Only an explicit composerFound-and-empty
			// reading counts as confirmation; everything else keeps
			// polling exactly as it already did for "no composer this
			// capture" (scan == composerAbsent).
			if text, scan := composerText(sc); scan == composerFound && text == "" {
				d.recordConfirmed(counterSubmitConfirmedByComposerEmpty, d.now().Sub(start))
				return true
			}
			// #180 L2: the marker is counted inside the composer only, from
			// the same capture, in the shape the landed check counted it.
			// A clipped screen with no rows to count in (muster#773) says
			// nothing about the marker; it has not left.
			rows, scan := composerRegion(sc)
			unread := scan == composerClipped && rows == nil
			if atCount > 0 && !unread && composerMarkers(sc)[key] < atCount {
				d.recordConfirmed(counterSubmitConfirmedByMarkerCleared, d.now().Sub(start))
				return true
			}
		}
		if d.now().After(deadline) || ctx.Err() != nil {
			d.counters.incr(counterSubmitConfirmTimeout)
			return false
		}
		select {
		case <-ctx.Done():
			d.counters.incr(counterSubmitConfirmTimeout)
			return false
		case <-time.After(submitConfirmInterval):
		}
	}
}

// recordConfirmed increments the counter naming which signal decided a
// confirmSubmitted call, plus the latency bucket it took to decide it.
// Factored out only because confirmSubmitted now has two call-site returns
// that both need it; it carries no logic of its own beyond confirmLatencyBucket.
func (d *Driver) recordConfirmed(bySignal string, elapsed time.Duration) {
	d.counters.incr(bySignal)
	d.counters.incr(confirmLatencyBucket(elapsed))
}

// captureForClassify reads a pane in THE shape the classifier requires.
//
// # Why this exists as a function rather than as a convention
//
// Every screen the classifier parses must carry escape sequences. `newScreen`
// keeps a `raw` copy of each line for one reason, stated on the type: the
// composer's placeholder is distinguished from text a human typed by DIMNESS
// ALONE. There is no wording difference to fall back on — the hint is ordinary
// prose — so a capture without `-e` cannot express the difference at all, and
// `composerText` reports the placeholder as unsent input.
//
// That is not a cosmetic error. A composer believed to hold unsent input makes
// `Send` refuse, so an idle session showing a hint becomes UNREACHABLE through
// the API, and the refusal blames an operator who does not exist. Three
// separate sites shipped with the flag missing, each added in good faith,
// because the flag is easy to omit and nothing objected.
//
// So the shape is owned here instead of being repeated. Callers ask for "a
// screen for classification" and cannot express a wrong one.
//
// # The shape, and why these flags
//
//	-p  write to stdout rather than a buffer.
//	-e  KEEP escape sequences. The whole point; see above.
//	-S  start N lines back, so the classifier sees the tail it reasons about.
//
// `-J` is deliberately ABSENT. It joins wrapped lines, and the classifier
// already handles continuation lines itself — a long message wrapping below
// the prompt is expected and parsed. More to the point, this is the shape the
// batched enumeration has always used, which is the path every status in this
// fleet has been read through; adopting a different one here would change what
// the classifier sees everywhere, on no evidence.
// classifyCaptureArgs is THE argv shape, and the only place it is written.
//
// Separate from captureForClassify because the batched enumeration cannot call
// that helper: it packs many captures into ONE subprocess invocation, which is
// the constant-spawn property its own doc comment calls load-bearing. Sharing
// the argv rather than the function is what keeps the two paths from drifting,
// which is the drift this whole issue is about.
func classifyCaptureArgs(paneID string, lines int) []string {
	return []string{"capture-pane", "-p", "-e", "-t", paneID, "-S", "-" + strconv.Itoa(lines)}
}

func (d *Driver) captureForClassify(ctx context.Context, paneID string) (screen, bool) {
	// The pane height rides in the same invocation, AFTER the capture, as a
	// marker-prefixed last line (muster#169). After, so the capture
	// argv still begins with capture-pane; marker-prefixed, so a pane whose
	// own last row happens to be a bare number is never read as a height.
	mark := d.nonce() + "H"
	args := append(classifyCaptureArgs(paneID, d.captureLines),
		";", "display-message", "-t", paneID, "-p", mark+paneHeightFormat)
	out, err := d.run(ctx, d.bin, args...)
	if err != nil {
		// Fail closed, and let the caller decide what that means. An
		// unreadable pane is not an empty one.
		return screen{}, false
	}
	return splitHeightTrailer(string(out), mark).screen(), true
}

// splitHeightTrailer separates captureForClassify's output into the capture
// and the pane height printed after it. Only the output's LAST line is ever
// considered: the capture comes first, so a row inside it that looks like the
// trailer is pane content. No trailer, or one that does not parse, leaves the
// whole output as the capture with height 0 (unknown).
func splitHeightTrailer(out, mark string) paneCapture {
	body := strings.TrimSuffix(out, "\n")
	nl := strings.LastIndex(body, "\n")
	last := body[nl+1:]
	if !strings.HasPrefix(last, mark) {
		return paneCapture{text: out}
	}
	c := paneCapture{text: body[:nl+1]}
	if h, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(last, mark))); err == nil && h > 0 {
		c.height = h
	}
	return c
}

// recordFormatIf is DriverCapabilities.RecordFormat for a driver that reads a
// record when reads is true and declares none otherwise (muster #444).
func recordFormatIf(reads bool) *int {
	if !reads {
		return nil
	}
	return fleet.DeclaredInt(fleet.RecordFormat)
}
