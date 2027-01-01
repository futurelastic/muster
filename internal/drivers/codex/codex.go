// Package codex drives Codex over its app-server (ADR 901): one server and one
// signed-in home, a seat, per session.
//
// This build signs seats in (muster #911) and creates and closes sessions on them
// (muster #902), on Linux and macOS (muster #906). A session starts only in this
// service's sandbox and only once its guard has proved itself (gate.go). It takes
// messages, is stopped, and goes on over a restart of the service (muster #903). One
// whose server has ended is started again with its conversation, in the same way as a new
// one (resume.go, muster #929). Its approval requests are questions a person answers
// (approval.go, muster #904). It says what a session spent (usage.go), and how much of its
// plan an account has used and whether it refuses work (limits.go, muster #905). A create
// can carry an agent definition (agentspec.go, muster #910), and the operator's own rules
// reach every session as developer instructions (operatorinstructions.go, muster #1037).
//
// # What the service knows of a sign-in
//
// Codex signs in and renews. The service never opens the sign-in file: it checks
// that the file is there, is this user's and is closed to others, and asks Codex
// for the rest. It keeps the account's address and plan in the register, because
// the account list shows them, and the provider's ids of the person and the account, so
// that a session's journal can leave them out. None is ever logged.
package codex

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/refresh"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/state"
	"github.com/futurelastic/muster/internal/toolserver"
)

// DefaultRuntime is the runtime id this driver registers under.
const DefaultRuntime fleet.RuntimeId = "codex"

// DefaultDeadlineMs is the bound this driver declares on a call.
const DefaultDeadlineMs = 30000

// provider is Codex's own id for the provider an account signs in to.
const provider = "openai"

// limits are the bounds of a sign-in and of a session's start. Tests shorten them.
type limits struct {
	// lifetime is how long a code is accepted: the server gives up after the same
	// time (15 minutes, release 0.180.0).
	lifetime time.Duration
	// grace is how much longer the service waits for the server to say so itself.
	grace time.Duration
	// start bounds a server's start up to the code.
	start time.Duration
	// name bounds asking the server which account signed in, retries included.
	name time.Duration
	// retry is the wait between two such questions.
	retry time.Duration
	// logout and stop bound the two steps of ending a server.
	logout, stop time.Duration
	// gate bounds a session's start once its server runs, the proof of the guard
	// included. It is inside the deadline this driver declares.
	gate time.Duration
	// relink is the wait between two tries to reach a session's keeper.
	relink time.Duration
	// rehost is how long "this host cannot confine a session" is believed.
	rehost time.Duration
	// models bounds asking a session's server for its models, and answer any other
	// question to it.
	models, answer time.Duration
	// list says how the list of models is kept less than a day old (models.go,
	// muster #1003): one that is Every old is read again, a read that failed is made
	// again after Retry, and every Check it is looked whether one is due. With no
	// Check nothing looks.
	list refresh.Schedule
	// confirm is how long a message's id, or the answer to one whose turn has ended, is
	// waited for.
	confirm time.Duration
	// commands bounds ending the commands of an interrupted turn.
	commands time.Duration
	// again are the waits between two tries to start a session again, the last one for
	// every later one. A server that ends before steady after it was started again counts
	// as a try that failed.
	again  []time.Duration
	steady time.Duration
	// askGap is the least time between two questions for one account's plan figures.
	askGap time.Duration
	// resetGrace is how long after its reset time a limit is said to be due, as on the
	// terminal runtime.
	resetGrace time.Duration
}

func defaultLimits() limits {
	return limits{lifetime: 15 * time.Minute, grace: 20 * time.Second, start: 45 * time.Second,
		name: time.Minute, retry: 2 * time.Second, logout: 5 * time.Second, stop: 5 * time.Second,
		gate: 25 * time.Second, relink: 2 * time.Second, rehost: 30 * time.Second,
		models: 5 * time.Second, answer: 10 * time.Second, confirm: 5 * time.Second, commands: 3 * time.Second,
		again: []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute}, steady: time.Minute,
		askGap: 2 * time.Minute, resetGrace: 2 * time.Minute, list: refresh.Daily()}
}

// Driver is the codex runtime on one machine.
type Driver struct {
	machine fleet.MachineId
	pkg     string
	// candidate is nil in the service.
	candidate *candidate
	guard     Guard
	logf      func(string, ...any)
	now       func() time.Time
	limits    limits
	seats     *register
	// stateDir is the service's state directory, resolved; records are the sessions'.
	stateDir    string
	records     *state.Store
	sessionEnv  []sessionenv.Entry
	toolServers toolserver.Set
	// instructionFiles are the operator's instruction files (muster #1037): absolute
	// paths, fixed at start. What they hold is read on every create (operatorinstructions.go).
	instructionFiles []string
	service          []string
	slice            *sessionslice.Launcher
	host             func() (*fleet.SandboxSupport, string)
	// labels: a session's processes carry a label, and its end is shown by it. That is
	// macOS; elsewhere the keeper shows it (ADR 901 § 2a). endLabelled and problem are
	// sandbox.EndLabelled and SystemProblem; a test has its own.
	labels      bool
	endLabelled func(label string) (bool, error)
	problem     func() string
	creates     driver.CreateLog
	watchers    driver.Fanout
	// credentials mints each session a credential of its own, nil where the machine has
	// that off; messagingURL is where a session reaches the messaging tool.
	credentials  *sessioncred.Store
	messagingURL string
	prompts      driver.PromptOutcomes
	links        driver.DeliveryLinks
	// unasked is told of a write no Send asked for (muster #605).
	unasked func(sessionID string)
	// removeAll removes a session's folder. A test looks at what is on disk before it.
	removeAll func(string) error
	// openRollout opens a conversation's file in a seat (rollout_unix.go). A test looks at
	// what runs before it.
	openRollout func(seatDir, rel string) (*os.File, error)
	// fault is told of each step. In a test it stops the work there, as the end of the service
	// would, and `muster compat` learns from it that a server was started.
	fault func(step string) error
	// starting bounds how many sessions a start of the service brings back at once.
	starting chan struct{}
	// left is how many sessions the start of this driver found waiting for their caller's
	// environment.
	left int

	// plans are the accounts' plan figures and blocks (limits.go). quotaMu is held while a
	// machine.quota event is made and sent; quotaSaid is what the last one of each account
	// said, and quotaDue tells of a reset time that passes.
	plans     *plans
	quotaMu   sync.Mutex
	quotaSaid map[string]*fleet.QuotaBlock
	quotaDue  map[string]*time.Timer
	// askings are the questions for those figures, by account.
	askMu   sync.Mutex
	askings map[string]*asking

	// finals are the figures of closed sessions that nobody has fetched yet (usage.go).
	finalMu sync.Mutex
	finals  []driver.CapturedUsage

	// ctx ends when the service stops; wg counts what still runs for it: a sign-in, a
	// create, a close, and the watch of each session.
	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu      sync.Mutex
	closed  bool
	attempt *attempt
	// removing is true while an account is removed (muster #796): no sign-in starts.
	removing bool
	// sessions are those whose start gate has passed, by id.
	sessions map[string]*session
	// sandbox is what the host could enforce when it was last looked at, nil with why.
	sandbox    *fleet.SandboxSupport
	sandboxWhy string
	sandboxAt  time.Time
	// models is the newest list a server gave.
	models fleet.RuntimeModels
	// reading is the read of the list that has a seat, nil for none, and keeping how many
	// let none begin. listFailed is when a read last failed, zero when the list has been
	// read since (models.go).
	reading    *borrowed
	keeping    int
	listFailed time.Time
	// readEnded says that a read was ended for its seat and is to be run again.
	readEnded bool
}

// emptyingGrace is how long the end of the service waits for a seat that is given back to
// be emptied. The next start does what is left.
const emptyingGrace = 2 * time.Second

// Config is what New needs.
type Config struct {
	Machine fleet.MachineId
	// Package is the folder the operator unpacked the server package in.
	Package string
	// StateDir is the service's state directory. The seats are under it.
	StateDir string
	// Guard is the operator's guard. Without one no session starts.
	Guard Guard
	// SessionEnv is what this machine gives its sessions (muster #94).
	SessionEnv []sessionenv.Entry
	// Instructions are the operator's instruction files (muster #1037): absolute
	// paths every codex session on this machine receives as developer instructions,
	// in front of the definition and the contextRef. Fixed at start; the files are
	// read on every create and a file that cannot be used refuses that create.
	Instructions []string
	// ServiceFiles are the service's own: its configuration file and its binary. No
	// create may grant a folder they are reached through, or have one read as its context.
	ServiceFiles []string
	// Slice places a session outside the service's own control group; nil does not.
	Slice *sessionslice.Launcher
	// ToolServers are the tool servers the operator configured for this machine's
	// codex sessions (muster #1038); the zero Set starts none.
	ToolServers toolserver.Set
	// Credentials mints a credential for each session (muster #637); nil mints none.
	Credentials *sessioncred.Store
	// MessagingURL is the messaging tool's address on this machine's loopback, "" when the
	// service has none (muster #639).
	MessagingURL string
	// Logf receives the driver's notices; nil drops them.
	Logf func(format string, args ...any)

	// candidate is set by `muster compat` alone (compat.go).
	candidate   *candidate
	goos        string
	now         func() time.Time
	limits      *limits
	host        func() (*fleet.SandboxSupport, string)
	endLabelled func(label string) (bool, error)
	problem     func() string
	remove      func(path string) error
	openRollout func(seatDir, rel string) (*os.File, error)
}

// RunsOn reports whether the runtime is offered on this system.
func RunsOn(goos string) bool { return goos == "linux" || goos == "darwin" }

// OtherSystem is why it is not on any other.
const OtherSystem = "the codex runtime runs on Linux and macOS only"

// New builds the driver, or says why the runtime is unavailable
// (*driver.UnavailableError). It takes over the sessions an earlier run of the service
// left, finishes what that run did not, and removes seat folders the register does not
// know, so the caller must already own the state directory.
func New(cfg Config) (*Driver, error) {
	goos := cfg.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	if !RunsOn(goos) {
		return nil, unavailable(fleet.CauseStartFailed, OtherSystem)
	}
	if cfg.StateDir == "" {
		return nil, unavailable(fleet.CauseStartFailed, "the codex runtime keeps its signed-in homes in the state directory, and this service has none (FLEET_STATE_DIR)")
	}
	if f := cfg.candidate.checkPackage(cfg.Package); f != nil {
		return nil, unavailable(f.Cause, "the codex runtime is enabled, but "+f.Problem)
	}
	d := &Driver{machine: cfg.Machine, pkg: cfg.Package, candidate: cfg.candidate, guard: cfg.Guard, logf: cfg.Logf, now: time.Now, limits: defaultLimits(),
		sessionEnv: cfg.SessionEnv, instructionFiles: append([]string(nil), cfg.Instructions...), service: cfg.ServiceFiles, slice: cfg.Slice, host: cfg.host, sessions: map[string]*session{},
		toolServers: cfg.ToolServers, credentials: cfg.Credentials, messagingURL: cfg.MessagingURL,
		removeAll: privfs.RemoveAll, openRollout: openRollout, starting: make(chan struct{}, 2),
		quotaSaid: map[string]*fleet.QuotaBlock{}, quotaDue: map[string]*time.Timer{}, askings: map[string]*asking{},
		labels: goos == "darwin", endLabelled: cfg.endLabelled, problem: cfg.problem}
	if d.host == nil {
		d.host = sandbox.HostSupport
	}
	if d.endLabelled == nil {
		d.endLabelled = sandbox.EndLabelled
	}
	if cfg.openRollout != nil {
		d.openRollout = cfg.openRollout
	}
	if d.problem == nil {
		d.problem = SystemProblem
	}
	if cfg.limits != nil {
		d.limits = *cfg.limits
	}
	if cfg.now != nil {
		d.now = cfg.now
	}
	if d.logf == nil {
		d.logf = func(string, ...any) {}
	}
	d.ctx, d.stop = context.WithCancel(context.Background())
	stateDir, err := filepath.Abs(cfg.StateDir)
	if err == nil {
		// Resolved, because a process is matched to its seat by the path the kernel gives.
		d.stateDir = sandbox.ResolvePath(stateDir)
		repairAllModes(d.stateDir)
		// What a close or a refused create is emptying may be finished when the service
		// ends, if that is soon.
		emptying, end := context.WithCancel(context.WithoutCancel(d.ctx))
		context.AfterFunc(d.ctx, func() { time.AfterFunc(emptyingGrace, end) })
		d.seats, err = openRegister(emptying, d.stateDir, d.logf, d.endLabelled)
	}
	if err == nil && cfg.remove != nil {
		d.seats.remove = cfg.remove
	}
	if err == nil {
		d.seats.freed = func() { go d.kickAll() }
		d.records, err = openRecords(d.stateDir)
	}
	if err == nil {
		d.plans = openPlans(d.seats.store, d.logf, d.now, d.limits.resetGrace)
		d.loadModels()
		d.lookAtHost()
		err = d.takeOver()
	}
	if err != nil {
		d.stop()
		return nil, &driver.UnavailableError{Cause: fleet.CauseStartFailed, Err: err,
			Reason: "the codex runtime's record of its signed-in homes cannot be used; `muster doctor` and the service log say why"}
	}
	d.readListSoon()
	if d.limits.list.Check > 0 {
		d.wg.Add(1)
		go d.keepListFresh()
	}
	return d, nil
}

func unavailable(cause fleet.UnavailableCause, reason string) error {
	return &driver.UnavailableError{Cause: cause, Reason: reason}
}

// Shutdown ends a sign-in in progress, with its server and its seat, and a create that
// has not finished. The sessions go on: their keepers hold them until the next start.
func (d *Driver) Shutdown() error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.stop()
	d.wg.Wait()
	d.quotaMu.Lock()
	for _, t := range d.quotaDue {
		t.Stop()
	}
	d.quotaMu.Unlock()
	d.plans.save()
	return nil
}

// RuntimeRefusal implements driver.RuntimeRefusalReporter. The package is judged
// again each time, so one removed or replaced under the service is seen.
func (d *Driver) RuntimeRefusal(context.Context) (fleet.UnavailableCause, string, bool) {
	if f := d.candidate.checkPackage(d.pkg); f != nil {
		return f.Cause, "the codex runtime is registered, but " + f.Problem, true
	}
	if why := CheckGuard(d.guard); why != "" {
		return fleet.CauseStartFailed, "the codex runtime is registered and starts no session: " + why, true
	}
	d.mu.Lock()
	sup, why, at := d.sandbox, d.sandboxWhy, d.sandboxAt
	d.mu.Unlock()
	if sup == nil && d.now().Sub(at) > d.limits.rehost {
		// The service asks here before it hands on a create, so a refusal is not kept.
		sup, why = d.lookAtHost()
	}
	if sup == nil {
		return fleet.CauseStartFailed, "the codex runtime is registered and starts no session, because this machine cannot enforce the sandbox each needs: " + why, true
	}
	return "", "", false
}

// Capabilities declares what this build does. ADR 901 § 3 lists what the finished
// driver declares.
func (d *Driver) Capabilities() fleet.DriverCapabilities {
	d.mu.Lock()
	sup, why := d.sandbox, d.sandboxWhy
	d.mu.Unlock()
	return fleet.DriverCapabilities{
		SupportsResume:         true,
		Sleep:                  fleet.Declared(false), // muster #1026: no idle sleep, no idle stop
		Switch:                 switches(d.Models()),
		ObservesState:          true,
		ConfirmsDelivery:       true,
		SupportsPin:            fleet.PinSupport{Model: true, Effort: true},
		ValidatesModel:         true,
		ObservesPermissionMode: true,
		CreatePermissionModes: []string{string(fleet.PermissionModeDefault), string(fleet.PermissionModeAuto),
			string(fleet.PermissionModeBypass)},
		IsolatesEnvironment:  true,
		Sandbox:              sup,
		SandboxUnavailable:   why,
		Relaunches:           fleet.Declared(false),
		Renames:              fleet.Declared(true), // the service holds the name (#872)
		Revives:              fleet.Declared(true),
		ReadsTurns:           fleet.Declared(true),
		ReadsRecord:          fleet.Declared(true),
		RecordFormat:         fleet.DeclaredInt(fleet.RecordFormat),
		ReportsConversation:  fleet.Declared(true),
		ReportsUsage:         true,
		ReportsContext:       true,
		SupportsAgentSpec:    fleet.Declared(true),
		AgentSpecParts:       definitionParts(),
		ReportsAgent:         true, // a session without a definition runs as no agent
		Respond:              &fleet.RespondSupport{Kinds: []fleet.PromptKind{fleet.PromptToolPermission}},
		PermissionModeChange: &fleet.PermissionModeChangeSupport{},
		DeadlineMs:           DefaultDeadlineMs,
		Source:               fleet.CapabilitiesObserved,
	}
}

// noSession answers a call about a session this driver does not hold. It is "not
// found" and not "unsupported", so an id another runtime holds still resolves.
// It also wraps fleet.ErrNoSuchSession: the service's existence probe counts a
// runtime as not holding an id only when its error matches that sentinel, and
// the typed *fleet.Error stays in the chain so the wire answer keeps its kind,
// message and session (muster #1055).
func (d *Driver) noSession(ref fleet.SessionRef) error {
	return fmt.Errorf("%w: %w", fleet.ErrNoSuchSession, &fleet.Error{
		Kind: fleet.ErrorNotFound, Machine: d.machine, Session: &ref,
		Message: "the codex runtime has no session with this id"})
}

// SetPromptOutcomes implements driver.PromptOutcomeReporter. It is called before the
// driver takes a call.
func (d *Driver) SetPromptOutcomes(p driver.PromptOutcomes) { d.prompts = p }

// SetUnaskedWrites implements driver.UnaskedWriter (muster #605). It is called
// before the driver takes a call.
func (d *Driver) SetUnaskedWrites(f func(sessionID string)) { d.unasked = f }

// enter counts one more thing that Shutdown waits for, unless the service is stopping.
func (d *Driver) enter() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.closed {
		d.wg.Add(1)
	}
	return !d.closed
}

// Discard: there is no composer.
func (d *Driver) Discard(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ string, _ driver.DiscardOptions) (fleet.Ack, error) {
	if d.find(ref.ID) == nil {
		return fleet.Ack{}, d.noSession(ref)
	}
	return fleet.Ack{}, driver.ErrUnsupported
}

// FixedIDs: a session keeps the id its runtime gave it (driver.FixedIDHolder).
func (d *Driver) FixedIDs() bool { return true }

// Rename: the runtime has no handle to move. The service holds the name and does
// not call this (FixedIDs, muster #872).
func (d *Driver) Rename(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ string) (fleet.RenameAck, error) {
	if d.find(ref.ID) == nil {
		return fleet.RenameAck{}, d.noSession(ref)
	}
	return fleet.RenameAck{}, driver.ErrUnsupported
}

var (
	_ driver.Driver                 = (*Driver)(nil)
	_ driver.CredentialReporter     = (*Driver)(nil)
	_ driver.DeliveryLinker         = (*Driver)(nil)
	_ driver.FinalUsageReporter     = (*Driver)(nil)
	_ driver.FixedIDHolder          = (*Driver)(nil)
	_ driver.ModelsReporter         = (*Driver)(nil)
	_ driver.PromptOutcomeReporter  = (*Driver)(nil)
	_ driver.QuotaReporter          = (*Driver)(nil)
	_ driver.UnaskedWriter          = (*Driver)(nil)
	_ driver.RecordHolder           = (*Driver)(nil)
	_ driver.RecordReader           = (*Driver)(nil)
	_ driver.RecreationReporter     = (*Driver)(nil)
	_ driver.Reviver                = (*Driver)(nil)
	_ driver.RuntimeRefusalReporter = (*Driver)(nil)
	_ driver.Switcher               = (*Driver)(nil)
	_ driver.TurnReader             = (*Driver)(nil)
)
