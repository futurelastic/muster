// Package acp drives an agent that speaks the Agent Client Protocol (ADR 805):
// JSON-RPC, a message a line, on the agent's standard input and output. One
// Driver is one runtime row the operator configured: a profile, a binary and a
// guard. The driver knows the protocol; what it knows of an agent is in the
// agent's profile.
//
// A session starts only once its guard has proved that it loaded (muster #892). It
// takes messages one turn at a time, can be interrupted, and is taken up again
// when its agent ends or the service restarts (muster #893). The models a create
// may name are read from a scratch session after a start (models.go, muster #919),
// and a running session is switched to one of them (switch.go, muster #936).
// An agent's request for permission is the session's prompt, answered with
// Respond (approval.go, muster #894). Its record and its turns are read from its
// keeper's journal (record.go, muster #895). A create may ask for the service's
// sandbox around the agent (confine.go, muster #896).
package acp

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/guardfiles"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/refresh"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/state"
)

// DefaultDeadlineMs is the bound this driver declares on a call. A create starts
// a process, shakes hands and proves a guard inside it.
const DefaultDeadlineMs = 60000

// folderName is the driver's own folder in the state directory; each runtime row
// has a folder of its id under it.
const (
	folderName   = "acp"
	sessionsName = "sessions"
)

// logMax bounds an error in a log line.
const logMax = 200

// limits are the bounds of a session's start and end. Tests shorten them.
type limits struct {
	// version bounds asking the binary for its version.
	version time.Duration
	// start bounds a started agent up to the new session, the guard's proof
	// included. It is inside the deadline this driver declares.
	start time.Duration
	// receipt is how long the guard's receipt is waited for once the session has
	// answered. It is there by then (measured).
	receipt time.Duration
	// closeAsk bounds asking the agent to close its session.
	closeAsk time.Duration
	// relink is the wait between two tries to reach a session's keeper.
	relink time.Duration
	// confirm bounds hearing that a prompt was written, and settle that a
	// cancelled turn ended before its agent is replaced.
	confirm, settle time.Duration
	// retry are the waits before each start of an agent again, and so how many are
	// tried in a row. An agent that ends before steady and finished no turn counts
	// as one of them.
	retry  []time.Duration
	steady time.Duration
	// probe are the waits after a read of the models that failed, the last one
	// repeated; with none there is no read. probeAge is how old a read is before a
	// create or a resume has it made again.
	probe    []time.Duration
	probeAge time.Duration
	// list says how the list is kept less than a day old (muster #1003): one that
	// is Every old is read again, a read that fails after one that worked is made
	// again after Retry, and Check is how often the wall clock is looked at.
	list refresh.Schedule
	// journal sets the keeper's bounds. Its zero value is the keeper's own, which
	// is what a service runs; a test makes them small.
	journal keeper.Config
}

func defaultLimits() limits {
	return limits{version: 20 * time.Second, start: 50 * time.Second, receipt: 3 * time.Second,
		closeAsk: 3 * time.Second, relink: 2 * time.Second, confirm: 5 * time.Second, settle: 10 * time.Second,
		retry: []time.Duration{0, 5 * time.Second, 30 * time.Second}, steady: time.Minute,
		probe: []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}, probeAge: time.Hour,
		list: refresh.Daily()}
}

// Config is what New needs.
type Config struct {
	Machine fleet.MachineId
	// Runtime is the id the operator gave this row.
	Runtime fleet.RuntimeId
	// Profile names the measured agent this row runs.
	Profile string
	// Binary is the agent's program, an absolute path.
	Binary string
	// Path is the folders added in front of the system's in a session's PATH.
	Path []string
	// Guard is the operator's guard: Program is the plugin. Without one no
	// session starts.
	Guard guardfiles.Set
	// GuardService is the name of the service the guard's plugin provides in
	// DeepSeek Harness, which the server row's `inject` must name (muster #819).
	// Empty for a profile that has no such service.
	GuardService string
	// StateDir is the service's state directory.
	StateDir string
	// SessionEnv is what this machine gives its sessions (muster #94).
	SessionEnv []sessionenv.Entry
	// Credentials mints each session's own credential (muster #639); nil mints none.
	Credentials *sessioncred.Store
	// MessagingURL is where a session reaches the service's messaging tool, "" when
	// it has no loopback address.
	MessagingURL string
	// Slice places a session outside the service's own control group; nil does not.
	Slice *sessionslice.Launcher
	// ServiceFiles are the service's own: its configuration file and its binary. No
	// sandboxed session may be given a folder they are reached through.
	ServiceFiles []string
	// Logf receives the driver's notices; nil drops them.
	Logf func(format string, args ...any)

	goos   string
	now    func() time.Time
	limits *limits
	// host answers what sandbox this machine can enforce; nil asks it
	// (sandbox.HostSupport). toolchain is the macOS developer directory in force;
	// nil asks the machine.
	host      func() (*fleet.SandboxSupport, string)
	toolchain func() (selected, clt string)
}

// Driver is one runtime row of the Agent Client Protocol on one machine.
type Driver struct {
	machine     fleet.MachineId
	runtime     fleet.RuntimeId
	profile     profile
	profileName string
	binary      string
	path        []string
	guard       guardfiles.Set
	// guardService is the name the guard's plugin provides where the profile
	// requires one (muster #819).
	guardService string
	logf         func(string, ...any)
	now          func() time.Time
	limits       limits
	// stateDir is the service's state directory, resolved; records are the
	// sessions' and their folders are beside them.
	stateDir   string
	records    *state.Store
	sessionEnv []sessionenv.Entry
	// envProblem is why this machine's sessionEnv cannot be given to a session of
	// this runtime, "" when it can.
	envProblem string
	slice      *sessionslice.Launcher

	credentials  *sessioncred.Store
	messagingURL string
	// prompts hears what became of a create's prompt (ADR 588).
	prompts driver.PromptOutcomes
	// links ties a delivery to its entry of the record (muster #738).
	links driver.DeliveryLinks
	// modelStore keeps the list of models, probed hears of a start that worked
	// (models.go).
	modelStore *state.Store
	probed     chan struct{}
	// left counts the sessions the start found waiting for their callers'
	// environment.
	left int

	goos         string
	serviceFiles []string
	toolchain    func() (selected, clt string)
	// support is what the host can enforce around this runtime, or supportWhy why
	// nothing; confined keeps whether the agent starts under it (confine.go).
	support    *fleet.SandboxSupport
	supportWhy string
	confined   versionGate
	measuring  bool // under mu

	versions versionGate
	creates  driver.CreateLog
	watchers driver.Fanout

	// ctx ends when the service stops; wg counts what still runs for it: a create,
	// a close, and the watch of each session.
	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu     sync.Mutex
	closed bool
	// sessions are those whose create has finished, by id.
	sessions map[string]*session
	// models is the newest list a probe read, the zero value before one.
	models fleet.RuntimeModels
}

// New builds the driver, or says why the runtime is unavailable
// (*driver.UnavailableError). It takes over the sessions an earlier run of the
// service left and finishes what that run did not, so the caller must already own
// the state directory.
//
// A binary or a guard that cannot be used does not fail it: they are reported by
// RuntimeRefusal, so the sessions that are already there can still be listed and
// closed.
func New(cfg Config) (*Driver, error) {
	goos := cfg.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	if goos != "linux" && goos != "darwin" {
		return nil, unavailable(fleet.CauseStartFailed, "the Agent Client Protocol runtime runs on Linux and macOS only")
	}
	if cfg.StateDir == "" {
		return nil, unavailable(fleet.CauseStartFailed, "the "+string(cfg.Runtime)+
			" runtime keeps its sessions in the state directory, and this service has none (FLEET_STATE_DIR)")
	}
	p, ok := profiles[cfg.Profile]
	if !ok {
		return nil, unavailable(fleet.CauseStartFailed, "the "+string(cfg.Runtime)+" runtime names a profile this build does not have")
	}
	d := &Driver{machine: cfg.Machine, runtime: cfg.Runtime, profile: p, profileName: cfg.Profile, binary: cfg.Binary, path: cfg.Path,
		guard: cfg.Guard, guardService: cfg.GuardService, logf: cfg.Logf, now: time.Now, limits: defaultLimits(),
		sessionEnv: cfg.SessionEnv, slice: cfg.Slice, sessions: map[string]*session{}, probed: make(chan struct{}, 1),
		credentials: cfg.Credentials, messagingURL: cfg.MessagingURL,
		goos: goos, serviceFiles: cfg.ServiceFiles, toolchain: cfg.toolchain}
	if d.toolchain == nil {
		d.toolchain = sandbox.HostDeveloperToolchain
	}
	host := cfg.host
	if host == nil {
		host = sandbox.HostSupport
	}
	d.support, d.supportWhy = hostSandbox(host, p)
	if cfg.limits != nil {
		d.limits = *cfg.limits
	}
	if cfg.now != nil {
		d.now = cfg.now
	}
	if d.logf == nil {
		d.logf = func(string, ...any) {}
	}
	if err := sessionenv.CheckSessionSource(cfg.SessionEnv, cfg.Runtime); err != nil {
		d.envProblem = err.Error()
	}
	stateDir, err := filepath.Abs(cfg.StateDir)
	if err == nil {
		d.stateDir = sandbox.ResolvePath(stateDir)
		d.records, err = state.Open(filepath.Join(d.stateDir, folderName, string(d.runtime), sessionsName))
	}
	if err == nil {
		d.modelStore, err = state.Open(filepath.Join(d.stateDir, folderName, string(d.runtime)))
	}
	d.ctx, d.stop = context.WithCancel(context.Background())
	if err == nil {
		err = d.takeOver()
	}
	if err != nil {
		d.stop()
		return nil, &driver.UnavailableError{Cause: fleet.CauseStartFailed, Err: err,
			Reason: "the " + string(d.runtime) + " runtime's record of its sessions cannot be used; `muster doctor` and the service log say why"}
	}
	d.loadModels()
	if len(d.limits.probe) > 0 {
		d.wg.Add(1)
		go d.probeModels()
	}
	return d, nil
}

func unavailable(cause fleet.UnavailableCause, reason string) error {
	return &driver.UnavailableError{Cause: cause, Reason: reason}
}

// Shutdown ends a create that has not finished, and a probe. The sessions go on:
// their keepers hold them until the next start.
func (d *Driver) Shutdown() error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.stop()
	d.wg.Wait()
	return nil
}

// RuntimeRefusal implements driver.RuntimeRefusalReporter. The binary and the
// guard are judged again each time, so one replaced under the service is seen.
func (d *Driver) RuntimeRefusal(ctx context.Context) (fleet.UnavailableCause, string, bool) {
	refused := func(cause fleet.UnavailableCause, why string) (fleet.UnavailableCause, string, bool) {
		return cause, "the " + string(d.runtime) + " runtime is registered and starts no session: " + why, true
	}
	if d.envProblem != "" {
		return refused(fleet.CauseStartFailed, d.envProblem)
	}
	if why := CheckGuardFor(d.runtime, d.guard, d.profileName, d.guardService); why != "" {
		return refused(fleet.CauseStartFailed, why)
	}
	if f := d.versions.check(ctx, d.profile, d.binary, d.path, d.stateDir, d.limits.version, d.now(), nil); f != nil {
		return refused(f.Cause, f.Problem)
	}
	return "", "", false
}

// Capabilities declares what this build does. ADR 805 § 1 lists what the finished
// driver declares. They are the profile's measured facts, so they are observed,
// also before a probe has answered. `sandbox` is declared once the agent was seen
// to start under it on this host (confine.go). A model is checked against the list
// its own new session gives, before the create is answered.
func (d *Driver) Capabilities() fleet.DriverCapabilities {
	sup, why := d.sandboxSupport(d.ctx, false)
	sw := switches(d.Models())
	return fleet.DriverCapabilities{
		ObservesState:          true,
		ObservesPermissionMode: true,
		CreatePermissionModes: []string{string(fleet.PermissionModeDefault), string(fleet.PermissionModeAuto),
			string(fleet.PermissionModeBypass)},
		SupportsResume:      true,
		Sleep:               fleet.Declared(false), // muster #1026: no idle sleep, no idle stop
		ReportsContext:      true,                  // the size of the newest request, and no sums
		IsolatesEnvironment: true,
		Sandbox:             sup,
		SandboxUnavailable:  why,
		// A level is pinned once the read of the models found one (muster #956).
		SupportsPin:          fleet.PinSupport{Model: true, Effort: sw != nil && sw.Effort != nil},
		Switch:               sw,
		ValidatesModel:       true,
		Relaunches:           fleet.Declared(false),
		Renames:              fleet.Declared(true), // the service holds the name (#872)
		Revives:              fleet.Declared(true),
		ReadsTurns:           fleet.Declared(true),
		ReadsRecord:          fleet.Declared(true),
		RecordFormat:         fleet.DeclaredInt(fleet.RecordFormat),
		ReportsConversation:  fleet.Declared(true),
		SupportsAgentSpec:    fleet.Declared(false),
		AgentSpecParts:       &fleet.AgentSpecParts{},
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
		Message: "the " + string(d.runtime) + " runtime has no session with this id"})
}

// SetPromptOutcomes implements driver.PromptOutcomeReporter. It is called before
// the driver serves a request.
func (d *Driver) SetPromptOutcomes(p driver.PromptOutcomes) { d.prompts = p }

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

// Subscribe implements driver.Driver: a session's creation, its change of state
// and its close.
func (d *Driver) Subscribe(_ context.Context, _ fleet.Request, f driver.SubscribeFilter) (driver.EventStream, error) {
	return d.watchers.Subscribe(f), nil
}

var (
	_ driver.Driver                 = (*Driver)(nil)
	_ driver.FixedIDHolder          = (*Driver)(nil)
	_ driver.RecordHolder           = (*Driver)(nil)
	_ driver.RuntimeRefusalReporter = (*Driver)(nil)
	_ driver.ReservedEnvReporter    = (*Driver)(nil)
	_ driver.PromptOutcomeReporter  = (*Driver)(nil)
	_ driver.Reviver                = (*Driver)(nil)
	_ driver.RecreationReporter     = (*Driver)(nil)
	_ driver.ModelsReporter         = (*Driver)(nil)
	_ driver.TurnReader             = (*Driver)(nil)
	_ driver.RecordReader           = (*Driver)(nil)
	_ driver.DeliveryLinker         = (*Driver)(nil)
	_ driver.Switcher               = (*Driver)(nil)
	_ driver.DataSwitcher           = (*Driver)(nil)
	_ driver.EnvironmentReporter    = (*Driver)(nil)
	_ driver.CredentialReporter     = (*Driver)(nil)
)
