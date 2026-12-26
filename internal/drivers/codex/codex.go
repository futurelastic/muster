// Package codex drives Codex over its app-server (ADR 901): one server and one
// signed-in home, a seat, per session.
//
// This build signs seats in (muster #911) and creates and closes sessions on them
// (muster #902), on Linux and macOS (muster #906). A session starts only in this
// service's sandbox and only once its guard has proved itself (gate.go). It takes no
// message yet: turns are muster #903.
//
// # What the service knows of a sign-in
//
// Codex signs in and renews. The service never opens the sign-in file: it checks
// that the file is there, is this user's and is closed to others, and asks Codex
// for the rest. It keeps the account's address and plan in the register, because
// the account list shows them; neither is ever logged.
package codex

import (
	"context"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/state"
)

// DefaultRuntime is the runtime id this driver registers under.
const DefaultRuntime fleet.RuntimeId = "codex"

// DefaultDeadlineMs is the bound this driver declares on a call.
const DefaultDeadlineMs = 30000

// provider is Codex's own id for the provider an account signs in to.
const provider = "openai"

// noTurnsYet is why a session of this build takes no message.
const noTurnsYet = "this build creates and closes sessions on the codex runtime and sends them nothing yet (muster #903)"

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
}

func defaultLimits() limits {
	return limits{lifetime: 15 * time.Minute, grace: 20 * time.Second, start: 45 * time.Second,
		name: time.Minute, retry: 2 * time.Second, logout: 5 * time.Second, stop: 5 * time.Second,
		gate: 25 * time.Second, relink: 2 * time.Second, rehost: 30 * time.Second}
}

// Driver is the codex runtime on one machine.
type Driver struct {
	machine fleet.MachineId
	pkg     string
	guard   Guard
	logf    func(string, ...any)
	now     func() time.Time
	limits  limits
	seats   *register
	// stateDir is the service's state directory, resolved; records are the sessions'.
	stateDir   string
	records    *state.Store
	sessionEnv []sessionenv.Entry
	service    []string
	slice      *sessionslice.Launcher
	host       func() (*fleet.SandboxSupport, string)
	// labels: a session's processes carry a label, and its end is shown by it. That is
	// macOS; elsewhere the keeper shows it (ADR 901 § 2a). endLabelled and problem are
	// sandbox.EndLabelled and SystemProblem; a test has its own.
	labels      bool
	endLabelled func(label string) (bool, error)
	problem     func() string
	creates     driver.CreateLog
	watchers    driver.Fanout
	// removeAll removes a session's folder. A test looks at what is on disk before it.
	removeAll func(string) error

	// ctx ends when the service stops; wg counts what still runs for it: a sign-in, a
	// create, a close, and the watch of each session.
	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu      sync.Mutex
	closed  bool
	attempt *attempt
	// sessions are those whose start gate has passed, by id.
	sessions map[string]*session
	// sandbox is what the host could enforce when it was last looked at, nil with why.
	sandbox    *fleet.SandboxSupport
	sandboxWhy string
	sandboxAt  time.Time
}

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
	// ServiceFiles are the service's own: its configuration file and its binary. No
	// create may grant a folder they are reached through, or have one read as its context.
	ServiceFiles []string
	// Slice places a session outside the service's own control group; nil does not.
	Slice *sessionslice.Launcher
	// Logf receives the driver's notices; nil drops them.
	Logf func(format string, args ...any)

	goos        string
	limits      *limits
	host        func() (*fleet.SandboxSupport, string)
	endLabelled func(label string) (bool, error)
	problem     func() string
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
	if f := CheckPackage(cfg.Package); f != nil {
		return nil, unavailable(f.Cause, "the codex runtime is enabled, but "+f.Problem)
	}
	d := &Driver{machine: cfg.Machine, pkg: cfg.Package, guard: cfg.Guard, logf: cfg.Logf, now: time.Now, limits: defaultLimits(),
		sessionEnv: cfg.SessionEnv, service: cfg.ServiceFiles, slice: cfg.Slice, host: cfg.host, sessions: map[string]*session{},
		removeAll: privfs.RemoveAll, labels: goos == "darwin", endLabelled: cfg.endLabelled, problem: cfg.problem}
	if d.host == nil {
		d.host = sandbox.HostSupport
	}
	if d.endLabelled == nil {
		d.endLabelled = sandbox.EndLabelled
	}
	if d.problem == nil {
		d.problem = SystemProblem
	}
	if cfg.limits != nil {
		d.limits = *cfg.limits
	}
	if d.logf == nil {
		d.logf = func(string, ...any) {}
	}
	stateDir, err := filepath.Abs(cfg.StateDir)
	if err == nil {
		// Resolved, because a process is matched to its seat by the path the kernel gives.
		d.stateDir = sandbox.ResolvePath(stateDir)
		repairAllModes(d.stateDir)
		d.seats, err = openRegister(d.stateDir, d.logf)
	}
	if err == nil {
		d.records, err = openRecords(d.stateDir)
	}
	d.ctx, d.stop = context.WithCancel(context.Background())
	if err == nil {
		d.lookAtHost()
		err = d.takeOver()
	}
	if err != nil {
		d.stop()
		return nil, &driver.UnavailableError{Cause: fleet.CauseStartFailed, Err: err,
			Reason: "the codex runtime's record of its signed-in homes cannot be used; `muster doctor` and the service log say why"}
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
	return nil
}

// RuntimeRefusal implements driver.RuntimeRefusalReporter. The package is judged
// again each time, so one removed or replaced under the service is seen.
func (d *Driver) RuntimeRefusal(context.Context) (fleet.UnavailableCause, string, bool) {
	if f := CheckPackage(d.pkg); f != nil {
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
		ObservesState:          true,
		ObservesPermissionMode: true,
		CreatePermissionModes: []string{string(fleet.PermissionModeDefault), string(fleet.PermissionModeAuto),
			string(fleet.PermissionModeBypass)},
		IsolatesEnvironment:  true,
		Sandbox:              sup,
		SandboxUnavailable:   why,
		Relaunches:           fleet.Declared(false),
		Renames:              fleet.Declared(true), // the service holds the name (#872)
		Revives:              fleet.Declared(false),
		ReadsTurns:           fleet.Declared(false),
		ReadsRecord:          fleet.Declared(false),
		ReportsConversation:  fleet.Declared(false),
		SupportsAgentSpec:    fleet.Declared(false),
		AgentSpecParts:       &fleet.AgentSpecParts{},
		Respond:              &fleet.RespondSupport{},
		PermissionModeChange: &fleet.PermissionModeChangeSupport{},
		DeadlineMs:           DefaultDeadlineMs,
		Source:               fleet.CapabilitiesObserved,
	}
}

// noSession answers a call about a session this driver does not hold. It is "not
// found" and not "unsupported", so an id another runtime holds still resolves.
func (d *Driver) noSession(ref fleet.SessionRef) error {
	return &fleet.Error{Kind: fleet.ErrorNotFound, Machine: d.machine, Session: &ref,
		Message: "the codex runtime has no session with this id"}
}

// notYet answers a call this build cannot serve on a session it holds.
func (d *Driver) notYet(ref fleet.SessionRef) error {
	if d.find(ref.ID) == nil {
		return d.noSession(ref)
	}
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine, Session: &ref, Message: noTurnsYet}
}

func (d *Driver) Send(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ string, _ driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{}, d.notYet(ref)
}

func (d *Driver) Respond(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ fleet.Response) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{}, d.notYet(ref)
}

func (d *Driver) Interrupt(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	return fleet.Ack{}, d.notYet(ref)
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
	_ driver.FixedIDHolder          = (*Driver)(nil)
	_ driver.RecordHolder           = (*Driver)(nil)
	_ driver.RuntimeRefusalReporter = (*Driver)(nil)
)
