// Package opencode implements driver.Driver over opencode
// (github.com/sst/opencode), a third-party open-source coding agent this
// driver launches as a subprocess and talks to over HTTP.
//
// This is muster's second local driver, and its whole reason to exist
// is muster issue #55: the first driver against a runtime genuinely
// different from the incumbent multiplexer-driven one, chosen because it
// answers "is this session busy" from a structured API rather than a
// terminal screen. Where the tmux driver infers, this one observes — see
// Capabilities, and state.go's classify.
//
// # We launch it, so discovery is not a problem here
//
// opencode's `serve` subcommand takes --port and --hostname directly, and
// its `acp` subcommand (Agent Client Protocol — a structured stdio channel)
// starts the SAME HTTP server underneath with the same flags. One
// integration therefore covers both surfaces; this driver only needs the
// HTTP one. Because this driver is the one that execs the process, there is
// no port file, no environment variable and no mDNS advertisement to trust:
// the port is chosen by binding an ephemeral listener and closing it
// (process.go's freePort), and the credential is generated here and handed
// to the child only through its environment (process.go's New). --mdns is
// never passed — it defaults the bind to 0.0.0.0, which nothing here wants.
//
// # One server per session, with a built environment (muster #280)
//
// The driver used to run ONE `opencode serve` for every session, and that
// process inherited the service's whole environment and working directory. A
// shared process has no honest way to give one session a variable another does
// not see, so a create carrying `env` was refused, and a caller that wanted a
// session holding only a model-provider key had no way to get it.
//
// Now each create starts its own server (process.go): its own port, its own
// credential, its own process group, started in the session's own working
// directory with an environment that is BUILT rather than inherited (env.go) —
// a small documented base, this machine's sessionEnv, and the create's env.
// Close and Shutdown kill the whole process group and remove the session's
// scoped HOME/TMPDIR/XDG directory, so nothing outlives the session.
//
// Four limits are stated here so nobody reads more into it than it does. The
// model-provider key a session needs is in its environment, and opencode
// exposes that environment to its tool shell: isolation scopes every OTHER
// credential and cannot protect the model key itself, so give each lane its
// own spend-capped key. The filesystem is not confined unless the create asks
// for a sandbox (sandbox.go, #281): without one a session can read what the
// service user can. A project's AGENTS.md files reach the model, from the
// working directory up to the git root, and its CLAUDE.md does not, on 1.19.6
// and 2.6.6 alike: the switch env.go sets for the user's Claude Code files
// keeps the project's out too. 1.19.6 also reads AGENTS.md above the working
// directory outside git, and a CONTEXT.md where it finds no AGENTS.md; 2.6.6
// reads neither. Neither follows an @path import (the spec, "What a session
// reads of its project's instructions"). The
// session's own server credential lets its holder add a tool server at runtime
// through opencode's API (`POST /mcp`), which starts a child process: measured
// on 1.18.3, reaching that authenticated route still needs the tool shell (its
// fetch tool sends a fixed GET, with no method, body or auth header), so it
// grants no authority the shell did not already have, and the child runs in the
// same sandbox and process group and is reaped with the session. Recheck that
// on the supported runtime, which has moved past that measurement; an operator
// tool server that can make arbitrary HTTP requests is equivalent to granting a
// shell (install.md, "Tool servers the operator gives opencode sessions";
// muster #514).
//
// A consequence operators will meet: a session no longer sees the service
// user's own opencode login or configuration (HOME is the session's). The
// provider credential it needs arrives through the create's env or this
// machine's sessionEnv, or through a project-level opencode.json in the
// session's working directory.
//
// WithBaseURL keeps a "shared mode" for tests: one already-running server, no
// isolation, and Capabilities.IsolatesEnvironment says so.
//
// # This driver's session universe is what it has cached, not a runtime enumeration
//
// GET /session (list every session) is documented as returning the whole
// collection, unfiltered when no `directory` query parameter is given.
// Measured against a real server, it did not: a query with no filter,
// against a session this very driver had just created and could
// immediately read back with GET /session/{id}, returned zero results.
// The endpoint appears to be scoped to some notion of a "current project"
// this driver never set, which is not documented anywhere the OpenAPI
// description exposes — see List's doc comment for the measurement.
//
// So this driver never calls it. Every session it knows about is cached
// locally from the moment it was created or last confirmed by a direct
// by-id read (the seen map, written by Create and by State's existence
// check) — the same shape as tmux driver's own observed map, arrived at
// for an unrelated reason. List answers entirely from that cache plus one
// call to the status endpoint, never from a runtime-side enumeration.
//
// The cache is memory, so without more it would not survive a restart of the
// service — even though opencode's own SQLite store still has the sessions, and
// a by-id GET works regardless of which process created one. With a state
// directory (WithStateDir, muster #282) it does: see "Surviving a restart".
//
// # Surviving a restart (muster #282)
//
// With WithStateDir, Create writes one record per session (persist.go): the
// runtime's session id, the working directory, the sandbox request, the NAMES of
// the env the create carried, and where the session's scoped directory is. No env
// value and no server credential is ever written. The scoped directory — where
// opencode keeps its database — lives under the state directory instead of the
// temp directory, and stopping the service leaves it alone; only closing the
// session removes it.
//
// At start, New relaunches a process per record (resume.go), with the environment
// rebuilt from this machine's sessionEnv files, and confirms each with a by-id
// read. A session whose create carried caller-supplied env cannot be relaunched
// faithfully — the values were never kept — so it is listed `unknown`, with a
// reason saying it needs re-creation, rather than relaunched with less than it
// was given; its caller may bring it back by handing the environment over again
// (Revive, revive.go, muster #427) or close it. So is one that cannot be relaunched for any other reason (the
// sandbox is no longer enforceable, its directory is gone, the runtime lost it):
// a restart adopts and never silently drops. A turn the service's stop cut short
// is reported as `lastTurn.outcome: "interrupted"`, not as an ordinary idle.
// SupportsResume is true exactly when a state directory is configured. Without
// one nothing is written and the old behaviour holds.
//
// Two limits. The idempotency table stays in memory, so a create retried across a
// restart starts a new session. And a session's conversation now lives in the
// state directory, which should be as private as the service's own state.
//
// # Two traps from #55's measured findings, both handled in state.go
//
// The status endpoint (GET /session/status) omits idle sessions from its
// response map entirely — measured live, not read from source. A read that
// fails (network error, or the runtime rejecting this driver's own
// credential) renders as exactly the same empty-looking absence at the
// HTTP layer as "everyone is idle" would, and §5.7 forbids conflating them.
// See client.go's do, which turns a transport failure or a 401 into a Go
// error rather than an empty successful body, and state.go's classify,
// which is never even called unless the read that fed it demonstrably
// succeeded.
//
// The runtime's own status union also has no member for what a
// multi-session listing must do when it can enumerate *which* sessions
// exist but not *how busy* they are (session list succeeded, status read
// failed): see List's use of fleet.UnknownState per session in that case,
// which is the finer-grained sibling of the same rule.
//
// # What this driver deliberately does not attempt
//
// Discard, Rename and Keys all return driver.ErrUnsupported. Respond answers the
// two things the runtime stops a turn on: a tool-permission ask (below) and its
// structured question (question.go, muster #812). A question in a shape the
// driver cannot read is answered `unsupported`, never mapped onto a guessed
// choice (§5.6).
//
// # Permissions (muster #283, #296)
//
// A session the runtime has stopped on a tool-permission ask reads
// `waiting_input` with a `tool-permission` prompt instead of `working`, whose
// options are the three answers Respond takes (allow once, allow always,
// reject) and whose nonce is the ask's own id; Respond answers it through the
// runtime's permission-reply endpoint and refuses an answer meant for an ask that
// has since been resolved. `permissionMode: "bypass"` stops asks from arising by
// configuring the session's own runtime to approve its tools, and is honoured
// for any caller holding the `send` grant, with or without a sandbox (muster
// #655). See permission.go.
//
// # Events
//
// Subscribe is backed by the runtime's own event bus (GET /event), one
// connection per session process; subscribe.go has the mapping, what is
// dropped, and how a dropped connection is reported (muster #284).
//
// # What an idle session costs (muster #419)
//
// A server nobody talks to is cheap; what is not cheap is being asked. Every
// listing asks every live server for its status, and a server pays about 2 % of
// a core per request per second. So the status of a server, the asks it holds and
// the confirmation of an idle session are read once per window and shared, and
// dropped the moment the event stream or one of this driver's own writes says
// they changed. statuscache.go has the windows and what a reader can lose.
//
// # Parking an idle server (muster #421)
//
// What an idle server holds is memory, and reading it more cheaply gives none of
// it back. With WithIdleStop set (and a state directory), a session whose server
// has had nothing to do for the bound is PARKED: the process group is stopped as
// the service stopping stops it, and the session keeps its record and its
// directory. The next Send, Interrupt or Respond starts a server on that directory
// again (relaunch). A parked session reads idle, with evidence that says so —
// never dead, never closed — and no read starts it. A service restart leaves it
// parked while the bound that parked it still holds (muster #423): the record says
// so, and resume rebuilds the stopped server instead of starting one. park.go has
// the lifecycle, the one classifier (phaseOf) every "has the process exited" reader
// goes through, and the locking; docs/adr/421-… has the decisions and what they cost.
//
// KeySender is not implemented at all — this substrate has no screen for a
// raw key to land on, and DeliversRawKeys: false says so structurally
// rather than through a stub that always refuses.
package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/credrule"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/procgroup"
	"github.com/futurelastic/muster/internal/refresh"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/sessionslice"
)

// DefaultRuntime is the runtime id this driver registers under.
const DefaultRuntime fleet.RuntimeId = "opencode"

const (
	defaultBin        = "opencode"
	defaultUsername   = "muster"
	defaultDeadlineMs = 30000
	readyPollInterval = 100 * time.Millisecond

	// defaultListBudget is how long one List waits for one server's status
	// before it answers from the last state it read (muster #549). It is much
	// shorter than defaultDeadlineMs: a listing fans out over every server, so
	// one busy server must not spend the whole request's deadline.
	defaultListBudget = 5 * time.Second

	// How long a create waits for the runtime's model list to settle before it
	// refuses a model the first answer did not list, and how often it asks again
	// meanwhile (muster #384; catalog.go says why). With readyTimeout this stays
	// inside defaultDeadlineMs, so waiting here does not by itself end a create;
	// what can is a slow start taking readiness, this wait and the sandbox
	// measurement (which has a budget of its own) together past the deadline, and
	// then the answer says which step it was in (muster #476). A start that took
	// readiness past readyTimeout (readyBudget, muster #478) has used the part of
	// the deadline this wait would have had, so a model the first answer did not
	// list can be cut short by the deadline here; readyReserve is sized for the
	// first answer, not for this settle.
	defaultCatalogSettle = 8 * time.Second
	defaultCatalogPoll   = 500 * time.Millisecond
)

// readyTimeout is how long one start attempt waits for the runtime to answer when
// the request has no more time than that to give. It is this driver's own floor,
// shorter than the default deadline: a request with a longer deadline lets the wait
// run past it, up to readyReserve short of the deadline (readyBudget), and the error
// says which of the two ended it (driver.StepTimeout, muster #476, #478). A variable
// so a test can shorten it.
var readyTimeout = 10 * time.Second

// readyReserve is the time a start leaves for what a create does after the runtime
// answers: reading the model catalog, checking the agent and creating the session
// (muster #478). The wait for readiness may use the request's deadline down to this.
//
// Sized from the measurement the issue waited for: across 149 driver-launched
// creates on one loaded host, oc.ready was p50 2.2 s, p90 5.6 s, p99 8.2 s and
// once 10.0 s, which is readyTimeout and ended that create with a 504; every
// phase before it totalled under 0.25 s, so there was nothing there to cut instead.
// oc.catalog's worst was 3.9 s, so 4 s of the reserve is the catalog read; the other
// 2 s is for the agent check and the session create, which are not noted as phases of
// their own, so that part is an allowance and not a measurement. A variable so a
// test can set it.
var readyReserve = 6 * time.Second

// DefaultDeadlineMs is the deadline a driver built without WithDeadline
// declares. It is exported so the service can describe a runtime that has no
// driver yet with the same number its driver will declare (muster #297).
const DefaultDeadlineMs = defaultDeadlineMs

// Driver implements driver.Driver over opencode servers this driver itself
// owns the lifecycle of: one server — one process, one process group, one
// credential, one scoped environment — PER SESSION (muster #280).
//
// WithBaseURL turns the driver into "shared mode": it talks to one
// already-running server it did not start, for tests. Shared mode cannot
// isolate anything and says so (Capabilities.IsolatesEnvironment is false).
type Driver struct {
	// links keeps which message each delivery became (muster #738); msgIDs
	// makes the ids.
	links  driver.DeliveryLinks
	msgIDs messageIDs

	// waitFollow holds the watcher of each session a message waits for the next
	// turn of (muster #749, nextturn.go), under waitMu; waitWG counts them.
	waitMu     sync.Mutex
	waitFollow map[string]context.CancelFunc
	waitClosed bool
	waitWG     sync.WaitGroup
	// stopFollows holds the sessions whose events are followed for a watched
	// message (muster #718, stops.go), under waitMu and counted by waitWG too.
	stopFollows map[string]*stopFollow

	machine  fleet.MachineId
	runtime  fleet.RuntimeId
	bin      string
	deadline time.Duration
	// listBudget bounds one List's wait for one server's status (muster #549);
	// it is shorter than deadline, and a test may shorten it further.
	listBudget time.Duration

	// resumeParallel and resumeGap pace the relaunches a start makes (muster #554):
	// how many servers start at once (zero: the default, 4) and how long a slot
	// waits after a process start before it takes the next session (zero: no wait).
	resumeParallel int
	resumeGap      time.Duration
	// adopt makes a clean stop leave persisted engines running and a start take them
	// over (muster #576; adopt.go). spared is the scoped directories of the engines the
	// start-up sweep left alone for that, so the sweeps after it leave them too.
	adopt  bool
	spared map[string]bool
	// engineReader reads a running server's identity and credential for adoption; a test
	// seam, readEngine by default.
	engineReader func(pid int, root, bin string) (serverProc, string, string, error)
	// resumeSleep is the wait between those starts; a test seam, time.After by default.
	resumeSleep func(ctx context.Context, d time.Duration)
	// probeTimeout bounds the startup `--version` probe (WithProbeTimeout).
	probeTimeout time.Duration
	now          func() time.Time
	// settlePause is the pause between two tool-server status reads
	// (checkToolServers); a test seam, time.After when nil.
	settlePause func(time.Duration) <-chan time.Time
	// toolChecks is the tool server check's short-lived remote result cache,
	// shared in-flight checks and outbound slots (muster #1040;
	// toolservercheck.go). The zero value is ready.
	toolChecks toolServerCheckState
	username   string
	client     *http.Client

	// busKeep is how long a server's event bus connection is kept with nobody
	// following it (bus.go, muster #563); zero closes it with the last follower.
	busKeep time.Duration
	// busConnect bounds opening one event bus connection (busConnectTimeout).
	busConnect time.Duration
	feedMu     sync.Mutex
	feeds      map[*busFeed]struct{}

	// kids says which session a sub-task's session belongs to, learned when a
	// record read verified the link (recordchild.go, muster #531).
	kids kidMap

	// wedgeTimeoutRun, wedgeTimeoutSpan and wedgeAnswerWait decide when a runtime that
	// accepts requests and never answers is replaced (wedge.go, muster #563): that many
	// requests in a row timed out, each after waiting at least wedgeAnswerWait, over at
	// least wedgeTimeoutSpan, with no answer of any kind in between. Fields, so a test
	// does not spend a minute on it.
	wedgeTimeoutRun  int
	wedgeTimeoutSpan time.Duration
	wedgeAnswerWait  time.Duration
	// wedgeBusySpan is how long such a runtime may stay silent when it is using CPU
	// (wedgebusy.go, muster #596), and cpuOf reads a process's CPU time: a seam.
	wedgeBusySpan time.Duration
	cpuOf         func(pid int) (time.Duration, bool)

	// catalogSettle and catalogPoll bound the re-read of the runtime's model list
	// before a model is refused as unlisted (muster #384). Fields, not constants,
	// so a test does not spend seconds on every refusal.
	catalogSettle time.Duration
	catalogPoll   time.Duration
	// catalogWindow ends settleModel's window; a test seam, time.After when nil.
	catalogWindow func(time.Duration) <-chan time.Time

	// lastCatalog is the latest usable answer a catalog read produced, kept so
	// GET /v1/runtimes can list models without a request of its own (muster
	// #400). Nil until something has read one: a create, the start-up read, or the
	// catalog an earlier run stored (muster #496). catMu guards it, and the file
	// beside it: creates run concurrently.
	catMu       sync.Mutex
	lastCatalog *catalogSnapshot
	// catalogFile is where every usable read is kept so a restart still has it;
	// empty without a state directory. catalogWriteFailed remembers that the last
	// write did not work, so the notice is made when that starts and stops, not on
	// every read (catalogstore.go; muster #496).
	catalogFile        string
	catalogWriteFailed bool
	// catalogSource is where the last fetched 1.x catalog files are kept, copied
	// into the directory of every 1.x server started (catalogrefresh.go; muster
	// #999). Empty without a state directory.
	catalogSource string
	// refreshCancel and refreshDone are the reads of the catalog the service makes
	// on its own, at start-up (muster #496) and then at least every half day (muster
	// #999): they end with Shutdown, which waits for them (catalogrefresh.go).
	// refreshedOnce is closed when the first has ended. noCatalogRefresh turns them
	// off; only a test sets it, because a read starts a server of its own.
	refreshCancel    context.CancelFunc
	refreshDone      chan struct{}
	refreshedOnce    chan struct{}
	noCatalogRefresh bool
	// catalogSchedule is when the next read is made, and catalogFetch how long the
	// runtime is given to fetch. Fields, so a test does not take half a day.
	// refreshFailing is the refresh goroutine's own: the failure is said once, not
	// every hour.
	catalogSchedule refresh.Schedule
	catalogFetch    time.Duration
	refreshFailing  bool

	// sessionEnv is this machine's declared identity for its sessions (#94);
	// sessionRoot is where session-scoped directories are made (the OS temp
	// directory by default); runtimePath is the operator's extra PATH
	// directories, none under the service user's home. See env.go.
	sessionEnv  []sessionenv.Entry
	sessionRoot string
	runtimePath []string
	// linked is the variables clients linked over the credentials routes (muster
	// #498), read next to sessionEnv at every create; logins runs a subscription
	// sign-in over them. Both nil when this machine has nowhere to keep them.
	// See credmanage.go.
	linked *sessionenv.Linked
	logins LoginManager

	// sessionCreds, when non-nil, mints each created session a credential of
	// its own (muster #637, WithSessionCredentials) and hands it the path of
	// its token file. Nil leaves the feature off, and this driver then behaves
	// exactly as it did before it existed. Skipped in shared mode, where one
	// server serves every session.
	sessionCreds *sessioncred.Store

	// providerIDs is the operator's allow-list (WithProviders), providers the
	// policy built from it in New (muster #293). Empty means the default: the
	// runtime's built-in hosted provider is off and everything else is usable.
	providerIDs []string
	providers   providerPolicy

	// grants is the machine's provider sign-in (WithGrant, muster #451): each
	// session whose policy permits the provider is given its current access token,
	// and every live session is updated when it changes. grantCancel ends the
	// subscription; nil when there is none.
	grants      GrantSource
	grantCancel func()
	// planUsage is the last reading of the plan's usage figures (WithPlanUsage,
	// muster #532); nil when none is read.
	planUsage PlanUsageSource
	// credRules is the operator's rule for which credential a session runs on
	// (WithCredentialRules, muster #458); empty leaves the documented default.
	credRules credrule.Rules
	// limit is the live view of subscription sessions the provider keeps refusing
	// (muster #458; quota.go).
	limit limitWatch

	// agentsFile is the operator's agent definition file (WithOperatorAgents,
	// muster #396): its path is fixed here, its content is read again on every
	// create and relaunch. Empty means the machine defines none.
	agentsFile string

	// instructionFiles are the operator's instruction files (WithOperatorInstructions,
	// muster #504): their paths are fixed here, their content is read again on every
	// create and relaunch. Empty means the machine names none.
	instructionFiles []string

	// toolServers are the operator's tool servers (WithOperatorToolServers, muster
	// #466): the definitions are fixed here, each is judged again against a session on
	// every create and relaunch. Empty means the machine defines none.
	toolServers OperatorToolServers
	// messaging is the service's own messaging tool, when the driver gives it
	// (WithMessagingTool, muster #639).
	messaging messagingOffer
	// The questions about that tool a 1.x runtime has not answered yet
	// (messagingtool.go): the context they are asked on, made on first use under
	// mu, and what Shutdown waits for. messagingWait is how long a start waits for
	// an answer, messagingToolWait when zero; a test seam.
	asking        context.Context
	stopAsking    context.CancelFunc
	asks          sync.WaitGroup
	messagingWait time.Duration
	// plugins are the operator's plugin files by name (muster #631), loaded only
	// by a session whose definition names one.
	plugins OperatorPlugins

	// sandbox is what this driver can enforce on this host (nil: nothing) and
	// sandboxWhy says why not, in words a refused create can quote (muster
	// #281). sandboxRead is the operator's extra readable directories — an
	// interpreter or package cache that lives under the service user's home —
	// carried here because the allow-lists never come from a create.
	sandbox     *fleet.SandboxSupport
	sandboxWhy  string
	sandboxRead []string
	// sandboxMeasured is the last answer to whether the runtime itself starts under
	// the policy, which the capability is declared on top of the host's answer
	// (muster #456; sandboxmeasure.go). sandboxGo and sandboxProbe are the test
	// seams: how a background refresh is run (nil: a goroutine), and a replacement
	// for the probe that starts the runtime (nil: the real one).
	sandboxMeasured sandboxMeasurement
	sandboxGo       func(func())
	sandboxProbe    func(context.Context) string

	// stateDir is where sessions are remembered across a restart (muster #282);
	// empty means they are not. store is derived from it in New.
	stateDir string
	store    *recordStore

	// onReached is a test seam (recover.go): called where a goroutine is about to
	// use what an engine sent. nil in the service.
	onReached func(site string)

	// logf receives the one-line notices this driver has (muster #398): a server it
	// stopped that no session held. Nil logs nothing; WithLogf sets it.
	logf func(format string, args ...any)
	// noStartSweep turns the start-up sweep off. Only a test sets it, so the reap of
	// a recorded server (reapStale) can be asserted without the sweep stopping the
	// same process first.
	noStartSweep bool
	// noStraySweep turns off the stop of processes a session started outside its
	// server's process group (muster #405) — at close, at shutdown and at start-up.
	// Each is one read of the machine's process table, so only a test sets it: the
	// many that start and close sessions for another reason do not each pay for it,
	// and the ones about the sweep turn it back on.
	noStraySweep bool
	// noPluginPolicy and noInlineListing are the red-arm seams of muster #781.
	// A guarded 2.x session is kept (ADR 575) by two things: a `plugin.use` policy
	// in the session's own configuration, and the same directories re-listed in
	// OPENCODE_CONFIG_CONTENT so a project's removal by id cannot take the guard
	// away. Only a test sets them, to show which arm of the gated suite each half
	// holds up: noPluginPolicy writes the directories under `plugins` but no
	// policy, and noInlineListing appends nothing to the inline object.
	noPluginPolicy  bool
	noInlineListing bool
	// noAutoProof is the red-arm seam of muster #798: an `auto` session on 2.x
	// is started without proveWire2AutoGuard. Only a gated test sets it.
	noAutoProof bool

	// baseURL and password are the shared-mode seam's inputs (WithBaseURL,
	// WithCredential); New folds them into shared.
	baseURL  string
	password string
	// shared is the one server of shared mode; nil in the production,
	// isolated mode, where every session carries its own *server.
	shared *server

	// usageMemos remembers each session's message-record usage between reads
	// (muster #285); usageMu guards the map, each memo its own contents.
	usageMu    sync.Mutex
	usageMemos map[string]*usageMemo

	// finals are the figures kept of sessions this driver removed, waiting for
	// the service to drain them into its closed-session record (muster #485);
	// finalMu guards the list. See usage.go.
	finalMu sync.Mutex
	finals  []driver.CapturedUsage

	// sweepStop ends the goroutine that repeats the sweep of directories no record
	// names, sweepDone is closed when it has (orphans.go; muster #419). dirSweepEvery
	// and dirScan are test seams: the interval, and the listing of running servers.
	sweepStop     chan struct{}
	sweepDone     chan struct{}
	sweepStopOnce sync.Once
	dirSweepEvery time.Duration
	dirScan       func(string) ([]serverProc, int, error)

	// idleStop is how long a session's server may have nothing to do before this
	// driver stops it and starts it again on the next input (muster #421; park.go).
	// Zero is off, and it stays off without a state directory. idleSweepEvery is how
	// often the sweep runs (a test seam); idleStopCh and idleDone are the sweep
	// goroutine's stop and its end, nil when there is none.
	idleStop       time.Duration
	idleSweepEvery time.Duration
	idleStopCh     chan struct{}
	idleDone       chan struct{}
	idleStopOnce   sync.Once
	// historyCap and historyBudget are the seams on the history copy taken at a
	// stop (history.go, muster #1033): zero takes the defaults. historyTurnsOnly
	// keeps only what a turns read needs (WithHistoryTurnsOnly), which pairs with
	// the service's refusal of the record routes.
	historyCap       int64
	historyBudget    time.Duration
	historyTurnsOnly bool
	// noOwnSleepTimer turns the sweep's own-time timer off (muster #1033), so a
	// test drives those passes by hand. idleKick wakes the sweep's own-time pass.
	noOwnSleepTimer bool
	idleKick        chan struct{}
	// stopCtx is cancelled first in Shutdown and bounds every history copy
	// (muster #1033, park.go).
	stopCtx    context.Context
	stopCancel context.CancelFunc
	// memLimit is the most resident memory one session's runtime (the processes that
	// make it up — rss_linux.go, muster #770) may hold before this driver stops it and
	// starts it again on the next input (muster #534; memguard.go). Zero is off, and it
	// stays off without a state directory. memSweepEvery is how often it is measured (a
	// test seam), memStopCh and memDone are the measuring goroutine's stop and end, and
	// rssOf and oomKills are the measurements themselves, seams for a test.
	memLimit int64
	// memBudget is the most resident memory all the sessions' runtimes may hold together
	// (muster #554): over it, one session is stopped per sweep pass. Zero is off.
	memBudget     int64
	memSweepEvery time.Duration
	memStopCh     chan struct{}
	memDone       chan struct{}
	memStopOnce   sync.Once
	rssOf         func(pid int) (int64, bool)
	oomKills      func() (int64, bool)
	// slice places every server this driver starts in the machine's session slice
	// (muster #706). Nil places nothing.
	slice *sessionslice.Launcher
	// wedgeWG counts the goroutines replacing a server that answers 5xx for ever
	// (muster #513; wedge.go): Shutdown waits for them, so none outlives the driver.
	wedgeWG sync.WaitGroup
	// trailWG holds the reads of a session's processes made off a turn's end
	// (muster #913; trail.go), for Shutdown to wait for.
	trailWG sync.WaitGroup
	// life holds one lifecycle lock per session (park.go); lifeMu guards the map and
	// is a leaf.
	lifeMu sync.Mutex
	life   map[string]*sync.Mutex

	// moves are the detached relaunches under way (muster #770; move.go): a 1.x
	// history being moved to the runtime's 2.x store, longer than any caller's
	// deadline. moves is guarded by mu; moveSem bounds how many run at once and is
	// made once by moveSemOnce. moveStart is a test seam for the start a move runs.
	moves       map[string]*move
	moveSem     chan struct{}
	moveSemOnce sync.Once
	moveStart   func(ctx context.Context, rec *sessionRecord, env map[string]string) (*server, *fleet.TurnEnd, error)

	// scratchLimits bound the measurement of a session's scratch directory
	// (scratch.go). The zero value means the production bounds.
	scratchLimits scratchLimits
	// scratchGate holds one token per walk running; its capacity is how many may
	// run at once across the driver (muster #431). Made by walkGate, once.
	scratchGate     chan struct{}
	scratchGateOnce sync.Once

	// statusTTL is how long a read of a server's status is kept (muster #419;
	// statuscache.go). Set to the production windows in New; a test sets it.
	statusTTL statusTTLs

	// subs are the open event streams (subscribe.go); subMu guards the set.
	subMu sync.Mutex
	subs  map[*subscription]struct{}

	mu     sync.RWMutex
	seen   map[string]knownSession // id -> what this driver has locally cached; see package doc's scope boundary
	live   map[*server]struct{}    // every server this driver started and has not torn down, session created or not
	closed bool
	// restartLeft is how many sessions the start that built this driver left listed
	// unknown for want of their callers' environment (muster #510): set once, by
	// resume, before the driver is handed to anyone, and never changed after. What
	// still waits is read from seen (NeedingRecreation).
	restartLeft int

	idemMu   sync.Mutex
	idem     map[string]idemEntry
	inflight map[string]chan struct{} // idempotency key -> closed when the create holding it finishes

	// promptOutcomes is told what became of each create's prompt (muster #751),
	// nil when nothing is listening.
	promptOutcomes driver.PromptOutcomes

	// sends is the in-memory ledger of detached sends (muster #670; sendledger.go).
	sends *sendLedger
	// sendBound, sendHoldFor and abandonRetain override the ledger's windows for a
	// test; zero means the production values.
	sendBound     time.Duration
	sendHoldFor   time.Duration
	abandonRetain time.Duration

	// runtimeGate holds the last verdict on whether the binary is a supported
	// version, keyed to the file it was made against so a binary swapped under
	// a running service is judged again (runtimeversion.go, muster #667).
	runtimeGate versionGate

	// sharedWire is the wire a WithBaseURL server speaks (protocol.go, muster
	// #696). It defaults to the 1.x line; withSharedWire2 is the test seam that
	// marks a caller-supplied server as 2.x so the exchange translation can be
	// exercised against one. It has no effect without WithBaseURL.
	sharedWire wireProtocol
}

// knownSession is what this driver remembers locally about a session it has
// created or directly read — the cache List reads from instead of the
// runtime's own (unreliable, see List's doc comment) bulk listing endpoint,
// and the memory State's existence check writes back to.
type knownSession struct {
	// srv is the server this session lives on: the routing table for every
	// call about it. Its own process in isolated mode, d.shared in shared mode.
	srv  *server
	cwd  fleet.AbsolutePath
	name string
	// agent is the agent name the runtime's session record carries. It is the
	// runtime's own report, and for a name the create gave it is only an echo —
	// see specAgent for what the session's messages are sent as.
	agent string
	// specAgent is the agent the create asked for: the one every message Send
	// delivers is sent as (muster #362), kept across a restart in the session's
	// record. Empty is a session that asked for none.
	specAgent string
	// specModel is the model the create asked for, "provider/model": what a read
	// reports as the pin's request (muster #437). The runtime never echoes it, so
	// without it kept here — and in the session's record, across a restart — a read
	// could not say what was asked for. Empty is a session that asked for none.
	specModel string
	// specEffort is the reasoning effort the create asked for (muster #657),
	// carried as the model's variant. What a read reports as the effort pin's
	// request; kept here — and in the session's record, across a restart — so a
	// read can say what was asked for. Empty is a session that asked for none.
	specEffort string
	// specEffortChecked is whether that effort was checked against the model's own
	// listed values (muster #657). Kept because the runtime's record of a turn
	// names a variant it cannot run, so only a checked effort lets the pin resolve
	// from that record; a session whose catalog could not be read keeps it false.
	specEffortChecked bool
	startedAt         time.Time

	// dir is the session's scoped directory, kept for a session with no server
	// so closing it can remove what it left (muster #282).
	dir string
	// unknown is why this session has no running server: it was found on disk
	// after a restart and could not be relaunched. srv is nil exactly then.
	unknown string
	// recreate is the cause behind unknown, as a value and not a sentence: the one
	// thing a revive (revive.go, muster #427) keys on, so it never has to read the
	// reason's text. recreateNone for a session that has a server, or that was
	// never classified.
	recreate recreateCause
	// interrupted is set on a relaunched session whose last turn did not finish
	// before the service stopped. A new turn (Send) clears it.
	interrupted *fleet.TurnEnd
	// sleepNever is true when the create asked for `sleepAfter: "never"` (muster
	// #1026), kept across a restart in the session's record: FLEET_OPENCODE_IDLE_STOP
	// leaves such a session running, and every fleet.Session this driver reports for
	// it carries sleepAfter "never".
	sleepNever bool
	// turn is what this driver has learned of how the session's newest turn ended
	// (muster #426; lastturn.go), kept so a listing can say so without asking.
	turn turnRecord
	// since is what state.since is measured from (muster #733; since.go).
	since sinceMemo
	// kept is the answers given to an ask of several questions that has not been
	// sent to the runtime yet (muster #812; question.go). Written only through
	// refreshSeen.
	kept keptAnswers

	// contextRef is the file the create named as the session's context, and
	// context the text it held when this driver read it (muster #371). The path is
	// what a restart finds again; the text is what every prompt carries as the
	// runtime's system field. Both empty for a session created without one.
	contextRef fleet.AbsolutePath
	context    string

	// conversation is what this driver reports as the session's conversation
	// (muster #378, spec §2.9): captured at create, confirmed after a restart,
	// or unknown with the reason. Always set for a session this driver created
	// or relaunched; see conversation.go.
	conversation *fleet.ConversationRef
}

type idemEntry struct {
	ref     fleet.SessionRef
	created time.Time
	// bodyDigest is the create's Request.BodyDigest; a repeat carrying another
	// one is refused (muster #758).
	bodyDigest string
	// opening is the first create's opening prompt, nil when it carried none
	// (muster #751).
	opening *openingReport
}

// idempotencyRetention mirrors the tmux driver's window: long enough to
// cover a caller's realistic retry, short enough not to grow without
// bound. In-memory only: sessions survive a restart (muster #282) but this table
// does not, so a create retried across one starts a new session — a limit the
// package doc states rather than hides.
const idempotencyRetention = 10 * time.Minute

// Option configures a Driver.
type Option func(*Driver)

// WithBinary overrides the executable resolved by Probe / New. Empty (the
// default) resolves "opencode" on PATH.
func WithBinary(bin string) Option { return func(d *Driver) { d.bin = bin } }

// WithSessionSlice starts every server this driver starts in l's slice, so that
// it and everything it runs share the CPU as that slice and not as this service
// (muster #706). Nil, and a launcher that cannot place a start, leave a start as
// it was.
func WithSessionSlice(l *sessionslice.Launcher) Option { return func(d *Driver) { d.slice = l } }

// WithSessionEnv declares this machine's identity for its sessions (muster
// #94): the same entries the multiplexer driver applies, with the same
// precedence table, so a variable the operator configures reaches a session on
// either runtime. A name this driver sets itself (HOME, TMPDIR, XDG_*,
// OPENCODE_SERVER_*) is refused at New.
func WithSessionEnv(entries []sessionenv.Entry) Option {
	return func(d *Driver) { d.sessionEnv = entries }
}

// WithLinkedEnv gives the driver the store of variables clients linked over the
// credentials routes (muster #498). Its entries reach a session exactly as a
// declared sessionEnv entry does, except that a variable the operator declares for
// this runtime always wins over a linked one. Nil, the default, leaves the driver
// with declared entries alone and the credentials routes unsupported.
func WithLinkedEnv(l *sessionenv.Linked) Option { return func(d *Driver) { d.linked = l } }

// WithLogins gives the driver the means to run a subscription sign-in as a
// start-and-poll pair (muster #498). Nil leaves the sign-in routes unsupported.
func WithLogins(m LoginManager) Option { return func(d *Driver) { d.logins = m } }

// WithSessionCredentials makes this driver mint each created session a
// credential of its own (muster #637) and hand the session the owner-only path
// of its token file through its environment. Nil leaves the feature off, and
// this driver then behaves exactly as it did before it existed.
func WithSessionCredentials(st *sessioncred.Store) Option {
	return func(d *Driver) { d.sessionCreds = st }
}

// WithSessionRoot sets the directory session-scoped directories are made in.
// Empty (the default) uses the OS temp directory.
func WithSessionRoot(dir string) Option { return func(d *Driver) { d.sessionRoot = dir } }

// WithRuntimePath adds directories to the PATH a session gets, ahead of the
// system directories. Each must be absolute and not under the service user's
// home (checked at New).
func WithRuntimePath(dirs []string) Option { return func(d *Driver) { d.runtimePath = dirs } }

// sandboxUnavailable is the reason Sandbox is absent, or empty when it is present.
func (d *Driver) sandboxUnavailable() string {
	_, why := d.sandboxSupportNow()
	return why
}

// WithSandboxReadPaths adds directories every sandboxed session may read, ahead
// of what a create asks for: the interpreter or shared package cache a runtime
// needs that lives somewhere the default profile does not reach (muster #281).
// This is the only place such a grant can come from — a create can add paths of
// its own but can never widen the allow-lists the profile is built on.
func WithSandboxReadPaths(dirs []string) Option { return func(d *Driver) { d.sandboxRead = dirs } }

// WithProviders names the providers, and optionally single models, a session
// may use, and no others (muster #293, #401). The providers are written into
// each session's own configuration as opencode's enabled_providers, a create
// whose model is outside the policy is refused, and a create the runtime has no
// usable model for is refused too.
//
// An entry is a provider id (every model on it); provider/<model> or
// provider/<glob> (only the matching models); or !provider/<glob>, a deny that
// beats any allow. Prefer an allowlist of exact models to a deny pattern: a name
// pattern such as a suffix is not a reliable mark of a model's terms. A malformed
// entry makes New fail, naming it. Model rules are checked at create and on each
// turn's record; they are not in the session's own configuration.
//
// Empty (the default) is not "anything goes": the runtime's built-in hosted
// provider is disabled and every other provider the session has a credential
// for is usable. Name that provider here (it is "opencode") to ask for it, on
// purpose, for sessions that have no credential of their own. Each provider id
// is as the runtime spells it.
func WithProviders(ids []string) Option { return func(d *Driver) { d.providerIDs = ids } }

// WithOperatorAgents names a JSON file of opencode agents every isolated
// session on this machine receives (muster #396), so an agent the operator
// defines once can be named on any create without a change to any repo. The path
// is absolute and fixed here; the file is read again on every create and every
// relaunch, so editing an agent needs no restart, and a file that cannot be used
// refuses the create with the reason. Empty (the default) defines none. Ignored in
// shared mode, which has no configuration of its own to write them into.
// operatoragents.go has the file's shape and how it meets a project's agents.
func WithOperatorAgents(path string) Option { return func(d *Driver) { d.agentsFile = path } }

// WithOperatorInstructions names instruction files (absolute paths) every isolated
// session on this machine receives as the runtime's own `instructions` (muster
// #504), so the machine's rules reach an opencode session as they reach a Claude
// one. The paths are fixed here; each file is read again on every create and every
// relaunch and copied into the session's own directory, so editing a file needs no
// restart and a running session keeps what it started with. A file that is missing
// or cannot be used refuses the create with the reason. Empty (the default) names
// none. Ignored in shared mode, which has no configuration of its own to write them
// into. operatorinstructions.go has the rest.
func WithOperatorInstructions(paths []string) Option {
	return func(d *Driver) { d.instructionFiles = append([]string(nil), paths...) }
}

// WithOperatorToolServers gives every isolated session on this machine the tool
// servers the operator defined whose `appliesTo` selector matches it (muster #466):
// a server the session's own opencode.json lists under the runtime's `mcp` key. Only
// the operator adds one, a create still cannot, and a bypass session gets one only
// where the selector names bypass. The definitions are parsed and checked by
// ParseOperatorToolServers; they are fixed here (a change needs a restart) and each
// is judged again, against the session, on every create and relaunch. One that
// cannot be given to a session refuses its create with the reason; one the runtime
// does not connect is refused too, after the runtime is up. None (the default) adds
// none. Refused in shared mode, which cannot give one session a server another does
// not get. operatortoolservers.go has the rest.
func WithOperatorToolServers(servers OperatorToolServers) Option {
	return func(d *Driver) { d.toolServers = servers }
}

// WithLogf gives the driver somewhere to write its notices: that it stopped a
// server no session held (muster #398: one line per process), what else it did to
// a session's runtime on its own, what it could not do, and a panic it recovered
// with its stack (muster #808). No line carries an environment value or a
// credential.
func WithLogf(f func(format string, args ...any)) Option { return func(d *Driver) { d.logf = f } }

// withoutStartSweep turns off the sweep New runs before it resumes. Unexported:
// only a test needs the reap of a recorded server to be the one that acts.
func withoutStartSweep() Option { return func(d *Driver) { d.noStartSweep = true } }

// withoutStraySweep and withStraySweep set noStraySweep. Unexported: a test seam.
func withoutStraySweep() Option { return func(d *Driver) { d.noStraySweep = true } }
func withStraySweep() Option    { return func(d *Driver) { d.noStraySweep = false } }

// withoutCatalogRefresh and withCatalogRefresh set noCatalogRefresh. Unexported: a
// test seam. Most tests are about something else and would each start a server of
// their own for a read they do not look at.
func withoutCatalogRefresh() Option { return func(d *Driver) { d.noCatalogRefresh = true } }
func withCatalogRefresh() Option    { return func(d *Driver) { d.noCatalogRefresh = false } }

// withCatalogSchedule shortens the catalog refresh's times for a test: the gap
// after one that worked and after one that failed, how often the clock is looked
// at, and how long the runtime is given to fetch.
func withCatalogSchedule(every, retry, due, fetch time.Duration) Option {
	return func(d *Driver) {
		d.catalogSchedule = refresh.Schedule{Every: every, Retry: retry, Check: due}
		d.catalogFetch = fetch
	}
}

// withoutPluginPolicy and withoutInlineListing are the red-arm seams of muster
// #781. Unexported: only a gated integration test hands a 2.x session a guard
// one half at a time, to show the guarded arms fail when that half is gone.
// withoutPluginPolicy writes the session's plugin directories but drops the
// `plugin.use` policy that outranks a project's (ADR 575). withoutInlineListing
// writes the session's configuration but appends nothing to the inline
// OPENCODE_CONFIG_CONTENT object, so a project that removes the guard by id is
// not overruled.
func withoutPluginPolicy() Option  { return func(d *Driver) { d.noPluginPolicy = true } }
func withoutInlineListing() Option { return func(d *Driver) { d.noInlineListing = true } }

// withoutAutoProof is the red-arm seam of muster #798: unexported, so only a
// gated test starts an `auto` session on 2.x that nothing has been asked about,
// to show what the proof is holding out.
func withoutAutoProof() Option { return func(d *Driver) { d.noAutoProof = true } }

// withCatalogTiming sets how long a catalog read settles and how often it asks again
// meanwhile (muster #384, #496). An option, not a field set after New, because the
// start-up read is already running by the time New returns.
func withCatalogTiming(settle, poll time.Duration) Option {
	return func(d *Driver) { d.catalogSettle, d.catalogPoll = settle, poll }
}

// WithStateDir makes sessions survive a service restart (muster #282): one
// record per session, and the sessions' scoped directories, live under dir. With
// it SupportsResume is true; without it nothing is written and a restart forgets
// every session, as before. Ignored in shared mode, where the server is not this
// driver's to restart.
//
// The directory holds each session's runtime database and conversation, so it
// should be as private as the service's own state: records and directories are
// created readable by the service user alone.
func WithStateDir(dir string) Option { return func(d *Driver) { d.stateDir = dir } }

// WithDeadline sets DriverCapabilities.DeadlineMs (§4.4). Non-positive
// values are ignored, so a zero-value Option never produces an
// undeadlined driver.
func WithDeadline(ms int64) Option {
	return func(d *Driver) {
		if ms > 0 {
			d.deadline = time.Duration(ms) * time.Millisecond
		}
	}
}

// WithListBudget bounds how long one List waits for one server's status before
// it answers from the last state it read and marks that server's source
// degraded (muster #549). It is deliberately shorter than WithDeadline: a
// listing fans out over every server, and one busy server must not consume the
// whole request's deadline. Non-positive values are ignored, so the default
// (5s) stands.
func WithListBudget(d time.Duration) Option {
	return func(x *Driver) {
		if d > 0 {
			x.listBudget = d
		}
	}
}

// WithResumePacing paces the relaunch of every recorded session at the service's start
// (muster #554). parallel is how many servers may be starting at once (non-positive
// keeps the default of 4); gap is how long each slot waits after it started a process
// before it takes the next session, so a machine with many sessions sees a trickle of
// process starts and not a wall of them (zero: no wait). Only an actual process start
// is followed by the wait; a session listed parked or unknown starts nothing and costs
// none.
func WithResumePacing(parallel int, gap time.Duration) Option {
	return func(x *Driver) {
		if parallel > 0 {
			x.resumeParallel = parallel
		}
		if gap > 0 {
			x.resumeGap = gap
		}
	}
}

// WithProbeTimeout bounds the `--version` probe New runs (muster #297). A
// non-positive value is ignored, like WithDeadline: the default (5s) stands.
// The service retries a probe that timed out with a longer bound — a binary
// that is slow under load is the same binary later.
func WithProbeTimeout(d time.Duration) Option {
	return func(x *Driver) {
		if d > 0 {
			x.probeTimeout = d
		}
	}
}

// WithBaseURL points this driver at an already-running server instead of
// spawning one, and skips Probe entirely. This is the test seam: paired
// with WithHTTPClient it lets state_test.go and client_test.go exercise
// every mapping decision against an httptest.Server, satisfying the
// provider ruling on #55 that the bulk of this driver's tests must not
// require a real opencode install or a paid credential.
func WithBaseURL(url string) Option { return func(d *Driver) { d.baseURL = url } }

// withSharedWire2 marks the server WithBaseURL points at as speaking the 2.x
// line (protocol.go, muster #696), so the exchange translation can be exercised
// against a stand-in 2.x server without a real binary. It is a test seam and has
// no effect on its own.
func withSharedWire2() Option { return func(d *Driver) { d.sharedWire = wire2 } }

// WithHTTPClient replaces the HTTP client. See WithBaseURL.
func WithHTTPClient(c *http.Client) Option {
	return func(d *Driver) {
		if c != nil {
			d.client = c
		}
	}
}

// withBusConnect bounds opening one event bus connection (muster #563).
func withBusConnect(limit time.Duration) Option { return func(d *Driver) { d.busConnect = limit } }

// withBusKeep sets how long a server's event bus connection is kept with nobody
// following it (muster #563); zero closes it with the last follower.
func withBusKeep(keep time.Duration) Option { return func(d *Driver) { d.busKeep = keep } }

// WithCredential sets the Basic auth identity this driver presents to its
// own server. See WithBaseURL — production callers never need this,
// because New generates a fresh credential and starts the server with it
// in the same call.
func WithCredential(username, password string) Option {
	return func(d *Driver) {
		if username != "" {
			d.username = username
		}
		d.password = password
	}
}

func withClock(f func() time.Time) Option { return func(d *Driver) { d.now = f } }

// WithHistoryTurnsOnly keeps only what a turns read can return in the history
// copy a parked session answers from (muster #1033, history.go). A service
// that refuses the record routes sets it, so the copy never holds message
// content the refusal means to keep out of the state directory.
func WithHistoryTurnsOnly() Option { return func(d *Driver) { d.historyTurnsOnly = true } }

// withNoOwnSleepTimer turns the idle sweep's own-time timer off (muster #1033):
// a test drives those passes by hand through idleKick.
func withNoOwnSleepTimer() Option { return func(d *Driver) { d.noOwnSleepTimer = true } }

// withHistoryLimits sets the cap on one history copy and the time one may take
// (muster #1033). Unexported: a test seam.
func withHistoryLimits(cap int64, budget time.Duration) Option {
	return func(d *Driver) { d.historyCap, d.historyBudget = cap, budget }
}

// withDirSweep sets the interval of the repeated directory sweep and the listing of
// running servers it uses. Unexported: a test seam.
func withDirSweep(every time.Duration, scan func(string) ([]serverProc, int, error)) Option {
	return func(d *Driver) { d.dirSweepEvery, d.dirScan = every, scan }
}

// New builds a Driver. Unless WithBaseURL was supplied it probes for the
// opencode binary (never a startup crash when it is absent — see Probe) and
// starts NOTHING: a server is started for each session, at Create.
//
// A non-nil error here is itself the "absent install is a first-class
// answer" contract discharged: it is returned to the caller (ordinarily
// cmd/muster/main.go) to decide what to do — log and continue
// without this runtime, in that caller's case — rather than this package
// ever calling log.Fatal or panicking on a machine that simply does not
// have opencode installed.
//
// When the refusal is about the binary — not found, not runnable, or its
// version check did not answer in time — the error is a
// *driver.UnavailableError carrying which, so a caller can retry the one cause
// that time fixes (muster #297). Any other error is a refusal of the
// configuration, and no retry changes it.
func New(ctx context.Context, machine fleet.MachineId, opts ...Option) (*Driver, error) {
	d := &Driver{
		machine:      machine,
		runtime:      DefaultRuntime,
		bin:          defaultBin,
		deadline:     defaultDeadlineMs * time.Millisecond,
		listBudget:   defaultListBudget,
		probeTimeout: defaultProbeTimeout,
		now:          time.Now,
		username:     defaultUsername,
		client:       &http.Client{},
		seen:         make(map[string]knownSession),
		subs:         make(map[*subscription]struct{}),
		live:         make(map[*server]struct{}),
		idem:         make(map[string]idemEntry),
		inflight:     make(map[string]chan struct{}),
	}
	d.sends = &sendLedger{d: d, ents: make(map[string]*sendEntry)}
	d.catalogSettle, d.catalogPoll = defaultCatalogSettle, defaultCatalogPoll
	d.catalogSchedule, d.catalogFetch = refresh.Daily(), catalogFetchWait
	d.busKeep, d.busConnect = defaultBusKeep, busConnectTimeout
	d.wedgeTimeoutRun, d.wedgeTimeoutSpan, d.wedgeAnswerWait = wedgeTimeoutRun, wedgeTimeoutSpan, wedgeAnswerWait
	d.wedgeBusySpan = wedgeBusySpan
	d.statusTTL = statusTTLs{bus: statusTTLBus, bare: statusTTLBare}
	for _, o := range opts {
		o(d)
	}
	pol, err := newProviderPolicy(d.providerIDs)
	if err != nil {
		return nil, err
	}
	d.providers = pol
	d.stopCtx, d.stopCancel = context.WithCancel(context.Background())

	if d.baseURL != "" {
		// Test/advanced seam: the caller already has a server (real or
		// fake) and told us where it is. Nothing to spawn or probe, and
		// nothing to isolate: one server serves every session.
		d.shared = &server{baseURL: d.baseURL, username: d.username, password: d.password, wire: d.sharedWire}
		d.sandbox, d.sandboxWhy = sandboxSupport(true)
		return d, nil
	}

	if !procgroup.Supported() {
		return nil, errors.New("opencode: this platform cannot signal a process group, so a session's tools " +
			"could outlive its close; the driver refuses to start")
	}
	// Everything that is pure configuration is checked BEFORE the probe, for
	// two reasons (muster #297): a misconfigured runtime is not retried — the
	// service reads the plain error as "start-failed", which no amount of
	// waiting fixes — and a retry never repeats work that cannot change.
	if err := checkRuntimePath(d.runtimePath); err != nil {
		return nil, err
	}
	if err := checkSessionEnvEntries(d.sessionEnv, d.runtime); err != nil {
		return nil, err
	}
	if err := credrule.Validate(d.credRules, nil); err != nil {
		return nil, fmt.Errorf("opencode: %w", err)
	}
	// Folded once, on a copy, so a create's names (folded the same way) meet a
	// configured entry exactly. A no-op where names are case-sensitive.
	d.sessionEnv = foldEntryNames(d.sessionEnv)
	if d.stateDir != "" && !filepath.IsAbs(d.stateDir) {
		return nil, fmt.Errorf("opencode: the state directory %q must be an absolute path", d.stateDir)
	}
	// muster #667: resolve the binary first, so the version verdict taken here
	// can be paired with the file it was read from — the fingerprint is taken
	// BEFORE the probe, so a swap between the two is caught by the next check
	// rather than believed.
	bin, cause, err := Locate(d.bin)
	if err != nil {
		return nil, &driver.UnavailableError{
			Cause: cause,
			Err:   fmt.Errorf("opencode: not available on this machine: %w", err),
		}
	}
	fingerprint := fingerprintOf(bin)
	avail := probe(ctx, bin, d.probeTimeout)
	if !avail.Installed {
		// Typed, so the caller can tell a binary that was slow from one that
		// is not there: only the first is worth trying again.
		return nil, &driver.UnavailableError{
			Cause: avail.Cause,
			Err:   fmt.Errorf("opencode: not available on this machine: %w", avail.Err),
		}
	}
	d.bin = avail.Path
	// A version outside the supported range does NOT refuse the driver here:
	// the row must say so with a cause and a reason, and a create must be
	// refused there (muster #667). The gate is seeded so every later ask costs
	// only an os.Stat while the file is unchanged, and adoption (d.resume
	// below) runs as it always did.
	read := parseRuntimeVersion(avail.Version)
	d.runtimeGate.seed(fingerprint, read)
	if !supportedRuntime.supports(read) {
		d.say("opencode: the runtime on this machine is version %s, outside the %s this service supports; "+
			"creates and revives are refused, and already-running engines are still adopted", read, supportedRuntime)
	}
	if d.stateDir != "" {
		storeDir, stateRoot := stateLayout(d.stateDir)
		d.store = &recordStore{dir: storeDir}
		d.catalogFile = catalogFileIn(d.stateDir)
		d.catalogSource = catalogSourceIn(d.stateDir)
		if d.sessionRoot == "" {
			// A session's database must outlive the service, so its directory
			// cannot live under the temp directory (muster #282).
			d.sessionRoot = stateRoot
		}
		for _, dir := range []string{d.store.dir, d.sessionRoot} {
			if err := privfs.MkdirAll(dir); err != nil {
				return nil, fmt.Errorf("opencode: creating the state directory: %w", err)
			}
		}
	}
	if d.sessionRoot == "" {
		d.sessionRoot = os.TempDir()
	}
	d.sandbox, d.sandboxWhy = sandboxSupport(false)
	if d.store != nil {
		// muster #496: the catalog an earlier run stored is the list served until a
		// read of this run replaces it, so it is in place before anything else is.
		d.loadStoredCatalog()
		// muster #398: a server an earlier service left running is stopped BEFORE
		// anything is resumed, whether or not a record still names it; at this point
		// this driver holds no server, so every one found is not ours.
		d.sweepOrphans()
		// muster #405: and the processes its sessions started that left the server's
		// process group, which no group stop reaches.
		d.sweepOrphanStrays()
		// muster #399: and the scoped directories no record names, after the
		// servers that held them are gone and before a record can be resumed.
		d.sweepOrphanDirs()
		d.resume(ctx)
		// muster #419: and again from time to time, for the directories that lose
		// their owner while the service runs.
		d.startDirSweep()
		// muster #421: and the sessions that have nothing to do are parked, once
		// every one that could be started again has been (above).
		d.startIdleSweep()
		// muster #534: and a runtime that outgrows its bound is stopped, once the
		// sessions that could be started again have been.
		d.startMemorySweep()
		// muster #496: and the model list a restart would otherwise leave at "none"
		// is read again, from a server of its own, then at least every half day
		// (muster #999).
		d.startCatalogRefresh()
	} else if d.idleStop > 0 {
		d.say("opencode: an idle stop was configured but there is no state directory, so a stopped session could not be " +
			"started again; no session will be stopped")
		d.idleStop = 0
	}
	if d.store == nil && (d.memLimit > 0 || d.memBudget > 0) {
		d.say("opencode: a memory limit or budget is in force but there is no state directory, so a stopped session could not be " +
			"started again; no session will be stopped for its memory")
		d.memLimit, d.memBudget = 0, 0
	}
	// muster #451: last, so a start that failed above leaves no subscription behind.
	// Every live session's sign-in is rewritten whenever the access token changes.
	if d.grants != nil {
		d.grantCancel = d.grants.Subscribe(d.pushAccess)
		d.clearStaleLimit() // muster #458: a usage mark an earlier process left is not known to be true now
	}
	return d, nil
}

// Shutdown stops every server this Driver started, kills each one's process
// group and removes each one's session directory. Idempotent, and a no-op for
// a Driver built with WithBaseURL, which started none. After it, Create
// refuses.
func (d *Driver) Shutdown() error {
	d.mu.Lock()
	d.closed = true
	servers := make([]*server, 0, len(d.live))
	for s := range d.live {
		servers = append(servers, s)
	}
	d.seen = make(map[string]knownSession)
	d.mu.Unlock()
	// muster #1033: cancel every history copy FIRST, so a copy a stop is taking
	// ends at once instead of holding Shutdown for its budget.
	if d.stopCancel != nil {
		d.stopCancel()
	}
	// muster #670: cancel the detached sends FIRST. A send holds a request slot on
	// a server about to be paused and its post goroutine can hold the session's
	// lifecycle lock; a sweep or a replacement step that waits on either would
	// otherwise block Shutdown for up to the full sendPostBound (muster #670
	// rework). Cancelling here also makes a send that arrives mid-shutdown refuse.
	if d.sends != nil {
		d.sends.shutdown()
	}
	// muster #770: a move under way is cancelled and waited for here, right after
	// the sends, so its start does not outlive the driver and its finish (which takes
	// the session's lock and may place a server) runs while d.closed is already true.
	d.cancelMoves()
	d.stopNextTurn() // muster #749: after the sends, so no watcher is left waiting on one
	// Before the servers are paused: no sweep may be listing or removing
	// directories while they are being stopped (muster #419).
	d.stopDirSweep()
	d.stopIdleSweep()      // muster #421: a park in progress finishes first
	d.stopMemorySweep()    // muster #534: and so does a stop for memory
	d.wedgeWG.Wait()       // muster #513: and so does a replacement in progress
	d.stopCatalogRefresh() // muster #496, #999: and so do the service's own reads, with the server one may have started
	d.endSubscriptions()
	if d.grantCancel != nil {
		d.grantCancel() // muster #451: no token renewal reaches a driver that is stopping
	}

	var wg sync.WaitGroup
	for _, s := range servers {
		wg.Add(1)
		go func(s *server) {
			defer wg.Done()
			// The service stopping is not the session closing (muster #282), and with
			// adoption the engine of a persisted session is not even stopped (muster #576).
			if d.detachable(s) {
				s.detach()
				return
			}
			s.pauseForShutdown()
		}(s)
	}
	wg.Wait()
	d.trailWG.Wait()         // muster #913: no list is still being written
	d.stopMessagingAsks()    // muster #639: their servers are gone or let go
	d.stopToolServerChecks() // muster #1040: no outbound check outlives the driver
	return nil
}

// trackServer registers a started server so Shutdown can find it even before
// its session exists. It reports false when the driver has been shut down.
func (d *Driver) trackServer(s *server) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false
	}
	s.straySweep = !d.noStraySweep
	s.deferRemoval = d.store != nil // muster #436: see removeDir
	s.onTeardown = func(s *server) {
		d.mu.Lock()
		delete(d.live, s)
		d.mu.Unlock()
		d.sayStrays("still running when their session ended", s.strayStopped, s.strayLeft)
	}
	d.live[s] = struct{}{}
	if s.proc != nil && s.proc.done != nil {
		go d.watchExit(s)
	}
	return true
}

// watchExit records, once, that a server's process ended and this driver did not
// stop it (muster #506, #626). It leaves one line naming the session, the exit code
// or signal and the durations — never what the process wrote — and announces the
// session closed so a client (and a test with no event feed of its own) sees the
// death even when nothing is following the bus. announceProcessGone is idempotent, so
// the path through busSettled never doubles the event. A close, a park, a wedge and
// the service stopping all set server.stopping, or the park/wedge note, before they
// signal the process, so none of them reads as a death.
//
// muster #627: it waits for watchOOM's decision before it reads any of that. An OOM
// kill parks the session, and the park has to be in place before this announces a
// close; without the wait the two goroutines race and the close is sent first.
func (d *Driver) watchExit(s *server) {
	<-s.proc.done
	if s.oomSettled != nil {
		<-s.oomSettled
	}
	if s.stopping.Load() || s.stoppedOnPurpose() {
		return
	}
	detail := d.exitDetail(s)
	for id, info := range d.knownIDs() {
		if info.srv == s {
			d.say("opencode: the runtime process behind session %s exited and this driver had not stopped it (%s)", id, detail)
		}
	}
	d.announceProcessGone(s)
	// muster #913: its tool servers have no parent link left; end the ones listed
	// while it lived.
	d.endTrail(s)
}

var (
	_ driver.Driver        = (*Driver)(nil)
	_ driver.FixedIDHolder = (*Driver)(nil)
	_ driver.TitleSyncer   = (*Driver)(nil)
)

// Capabilities declares what this driver can do (§4.3, #55).
//
// ObservesState is true — the first local driver in this repository able
// to say so honestly, and the entire point of #55: GET /session/status
// returns a structured three-variant union, not a screen a classifier
// pattern-matches. DeliversRawKeys is false because this substrate has no
// screen for a raw key to land on — degrade, not emulate (§5.6). SupportsPin
// reflects Create's own handling: Model and Agent are genuinely honoured
// (opencode's create body carries both) and Effort is too (muster #657: it is
// carried as the model's variant on every prompt, checked against the model's
// own catalog, and the pin resolves from the turn's own record of the variant it
// ran with). ValidatesModel is true: Create checks a requested model
// against the runtime's own catalog (catalog.go) — though where a runtime offers
// no usable catalog the create proceeds unchecked, as before.
func (d *Driver) Capabilities() fleet.DriverCapabilities {
	// Read once: the support and its reason are one answer, and a second read could
	// land on either side of a refresh.
	sandboxSup, sandboxWhy := d.sandboxSupportNow()
	return fleet.DriverCapabilities{
		ObservesState:    true,
		DeliversRawKeys:  false,
		ConfirmsDelivery: false,
		// muster #749: needs the state directory the spool lives in.
		DeliversNextTurn: d.nextTurnRoot() != "",
		// True only with a state directory (muster #282): every session is then
		// remembered, relaunched at start and confirmed by id, and one that cannot
		// be relaunched faithfully is listed unknown with the reason.
		SupportsResume: d.store != nil,
		// muster #1026: this driver does not declare `sleep` — it stops idle
		// engines by FLEET_OPENCODE_IDLE_STOP instead, and keeps a `never` it is
		// handed (park.go). IdleStopper, below, is how the service knows it stops
		// idle engines at all.
		Sleep: fleet.Declared(false),
		// muster #714: not a relaunch: closing one of these sessions drops the
		// conversation with it, so there is nothing a resume could continue.
		Relaunches: fleet.Declared(false),
		// muster #872: the service holds the name; SyncTitle sets the title.
		Renames: fleet.Declared(true),
		SupportsPin: fleet.PinSupport{
			Model:  true,
			Effort: true,
			Agent:  true,
		},
		ValidatesModel: true,
		// IsolatesEnvironment: each session has its own process, started
		// with a built environment (env.go). Shared mode — the test seam —
		// has one server for everyone and cannot.
		IsolatesEnvironment: d.shared == nil,
		// Sandbox: nil where this host cannot deny files, unix sockets and
		// system services together (sandbox.go) — a capability absent, never a
		// weaker profile under the same name.
		Sandbox: sandboxSup,
		// And the reason, so a posture refusal can say why (muster #345).
		SandboxUnavailable: sandboxWhy,
		// muster #283: in isolated mode this driver wrote the session's
		// configuration itself and reports it back; shared mode has no posture
		// of its own to report.
		ObservesPermissionMode: d.shared == nil,
		// muster #329: this runtime has no per-session permission-mode flag; it
		// is given a posture (bypass, held only by a caller with the `send`
		// grant, sandbox or not — muster #655) or none. muster #656: auto, the
		// same posture with a guard plugin, only where one can be attached.
		CreatePermissionModes: d.createPermissionModes(),
		// muster #285: tokens and cost are read from the runtime's own message
		// record, summed over every step.
		ReportsUsage: true,
		// muster #535: the resident memory of a session's processes, on the
		// state a poller reads. True where a per-session process exists to
		// measure and the platform can read it; shared mode has no per-session
		// process, and elsewhere there is no /proc. The test seam can measure
		// anywhere, so its presence also makes the capability true.
		ReportsMemory: d.shared == nil && (rssAvailable || d.rssOf != nil),
		// muster #665: the 1.x catalog names each listed model's input
		// modalities and its token budget in GET /config/providers, and the
		// driver reads both into the models block. A 2.x catalog carries no
		// per-model metadata (ADR 575), so the driver does not claim it there —
		// an absent input/context on a wire the driver cannot describe would be
		// indistinguishable from one it never reads.
		//
		// Which wire this driver is on is a fact about the runtime it will run
		// (muster #704): a driver whose binary is the admitted 2.x build itself
		// must report false, not the 1.x default. wireForCapabilities reads that
		// from the gate's last verdict without running the binary.
		ReportsModelFacts: d.wireForCapabilities() != wire2,
		// muster #379, declared (never derived): see DriverCapabilities.
		//
		// turns: GET …/turns reads the runtime's own message record (#369).
		ReadsTurns: fleet.Declared(true),
		// record: GET …/record reads the runtime's own message record, text in
		// both directions, reasoning, tool calls with their state, summaries and
		// images by reference (#443, record.go).
		ReadsRecord: fleet.Declared(true),
		// muster #444: the format that route is served in — the page's own
		// fleet.RecordFormat, so the capability and the route cannot disagree.
		RecordFormat: fleet.DeclaredInt(fleet.RecordFormat),
		// conversation: every session carries the runtime's own id, captured at
		// create (#378, conversation.go).
		ReportsConversation: fleet.Declared(true),
		// revive: a session a restart left `unknown` for want of its caller's
		// environment can be brought back by that caller (muster #427, revive.go).
		// It needs a record to relaunch from, and an isolated server to relaunch.
		Revives: fleet.Declared(d.store != nil && d.shared == nil),
		// muster #509: a portable agent definition is translated into the session's
		// own opencode.json (agentspec.go). Not in shared mode: one runtime serves
		// every session there, so a definition could not belong to one of them.
		SupportsAgentSpec: fleet.Declared(d.shared == nil),
		// muster #631: and which optional parts of one.
		AgentSpecParts: d.agentSpecParts(),
		// respond: a tool-permission ask, and the runtime's own structured
		// question (muster #812, question.go), which carries no kind.
		Respond: &fleet.RespondSupport{Kinds: []fleet.PromptKind{fleet.PromptToolPermission}, Unclassified: true},
		// A running session's mode cannot change: the posture is written into the
		// session's configuration at create and there are no raw keys to change it
		// with. CreatePermissionModes above is the only way to choose one.
		PermissionModeChange: &fleet.PermissionModeChangeSupport{Live: false},
		DeadlineMs:           d.deadline.Milliseconds(),
		// A local driver is describing itself — no network between the
		// claim and its subject (same reasoning as the tmux driver's
		// Capabilities).
		Source: fleet.CapabilitiesObserved,
	}
}

// StopsIdleEngines reports whether this driver stops an idle engine by a setting
// of its own, rather than by the `sleep` capability (muster #1026).
// Implements driver.IdleStopper. It is the idle stop with a state directory, in
// isolated mode — shared mode has one server for every session and cannot stop
// one of them.
func (d *Driver) StopsIdleEngines() bool {
	return d.idleStop > 0 && d.store != nil && d.shared == nil
}

// bounded applies this driver's declared deadline, or the caller's if
// shorter (§4.4).
func (d *Driver) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	own := d.now().Add(d.deadline)
	if dl, ok := ctx.Deadline(); ok && dl.Before(own) {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, own)
}

// listWait is the budget a listing gives one server's status read (muster
// #549). A zero-value Driver (a test literal) gets the default rather than no
// bound at all.
func (d *Driver) listWait() time.Duration {
	if d.listBudget > 0 {
		return d.listBudget
	}
	return defaultListBudget
}

// matchesFilter is the same predicate the tmux driver applies — kept
// identical rather than shared, since the two packages otherwise have no
// dependency on each other and one three-field predicate is not worth an
// import for.
func matchesFilter(s fleet.Session, f driver.ListFilter) bool {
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

// idemLookup returns a previously-created session for key, if the record
// has not expired.
func (d *Driver) idemLookup(key string) (idemEntry, bool) {
	d.idemMu.Lock()
	defer d.idemMu.Unlock()
	e, ok := d.idem[key]
	if !ok || d.now().Sub(e.created) > idempotencyRetention {
		return idemEntry{}, false
	}
	return e, true
}

func (d *Driver) idemStore(key string, ref fleet.SessionRef, bodyDigest string, opening *openingReport) {
	d.idemMu.Lock()
	defer d.idemMu.Unlock()
	d.idem[key] = idemEntry{ref: ref, created: d.now(), bodyDigest: bodyDigest, opening: opening}
}

// markSeen records what this driver knows about id — see the package doc's
// scope-boundary note and knownSession's own doc comment.
func (d *Driver) markSeen(id string, info knownSession) {
	d.mu.Lock()
	d.seen[id] = info
	d.mu.Unlock()
}

// refreshSeen changes what is known of id in place, under the lock, and only if id
// is still known: unlike markSeen it neither writes back an older copy of the entry
// (whose server may have been replaced since, muster #421) nor brings back a
// session that was forgotten meanwhile.
func (d *Driver) refreshSeen(id string, change func(*knownSession)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if k, ok := d.seen[id]; ok {
		change(&k)
		d.seen[id] = k
	}
}

func (d *Driver) wasSeen(id string) (knownSession, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	info, ok := d.seen[id]
	return info, ok
}

// shutDown reports whether Shutdown has run (muster #673). Shutdown empties the
// record (seen), so "no longer held" says nothing about a session after a stop:
// it is still there after a restart. A read that meets a stop is retryable, not
// gone.
func (d *Driver) shutDown() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.closed
}

// forgetSeen removes id from this driver's cache — the counterpart
// markSeen never had (muster #78). List answers entirely from this
// cache (see knownIDs' own comment on why: the runtime's own bulk listing
// is measured unreliable, not a design this driver chose for its own
// sake), so an id nothing ever prunes from it is an id List reports
// forever, however confidently the runtime itself says otherwise.
//
// Called only once this driver has the runtime's own confirmation the
// session is gone — a successful DELETE, or a 404 on a read that expected
// to find it — never speculatively: forgetting an id this driver might
// still need to corroborate a later call against (§5.4) would trade one
// bug for a worse one.
func (d *Driver) forgetSeen(id string) {
	// muster #670: every place that really forgets a session drops its send ledger
	// entry here too, answering any waiter ErrNoSuchSession.
	if d.sends != nil {
		d.sends.forget(id)
	}
	d.mu.Lock()
	gone := d.seen[id]
	delete(d.seen, id)
	d.mu.Unlock()
	d.forgetIdle(gone.srv, id) // muster #419
	d.dropNextTurn(id)         // muster #749
	var cred fleet.CredentialKind
	if gone.srv != nil {
		// The seen entry is already deleted, so credentialOf(id) would say "": the
		// figure kept below names the account its session ran on (muster #485).
		cred = gone.srv.credential
	}
	d.forgetUsage(id, cred)
	d.dropLifeLock(id) // muster #421
	if d.store != nil {
		// Only ever called once the runtime confirmed the session is gone, which is
		// also when it stops being worth finding again (muster #282).
		_ = d.store.remove(id)
	}
}

// knownIDs returns a snapshot of every session this driver has cached,
// keyed by id — used by List, which builds its answer from this cache
// rather than the runtime's own unreliable bulk listing (see List's doc
// comment).
func (d *Driver) knownIDs() map[string]knownSession {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make(map[string]knownSession, len(d.seen))
	for id, info := range d.seen {
		out[id] = info
	}
	return out
}
