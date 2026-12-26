// Package codex drives Codex over its app-server (ADR 901): one server and one
// signed-in home, a seat, per session.
//
// This build has the first part only (muster #911): the seats, the register that
// says who holds each, and the routes that sign one in. It starts no session.
// Create refuses, and the runtime is listed unavailable with that reason, until
// the start gate and the sandbox land (muster #902).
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
)

// DefaultRuntime is the runtime id this driver registers under.
const DefaultRuntime fleet.RuntimeId = "codex"

// DefaultDeadlineMs is the bound this driver declares on a call.
const DefaultDeadlineMs = 30000

// provider is Codex's own id for the provider an account signs in to.
const provider = "openai"

// noSessionsYet is why this build starts no session on the runtime.
const noSessionsYet = "this build signs accounts in for the codex runtime and cannot start a session on it yet (muster #902)"

// limits are the bounds of a sign-in. Tests shorten them.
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
}

func defaultLimits() limits {
	return limits{lifetime: 15 * time.Minute, grace: 20 * time.Second, start: 45 * time.Second,
		name: time.Minute, retry: 2 * time.Second, logout: 5 * time.Second, stop: 5 * time.Second}
}

// Driver is the codex runtime on one machine.
type Driver struct {
	machine fleet.MachineId
	pkg     string
	logf    func(string, ...any)
	now     func() time.Time
	limits  limits
	seats   *register

	// ctx ends when the service stops; wg counts the attempts still running.
	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu      sync.Mutex
	closed  bool
	attempt *attempt
}

// Config is what New needs.
type Config struct {
	Machine fleet.MachineId
	// Package is the folder the operator unpacked the server package in.
	Package string
	// StateDir is the service's state directory. The seats are under it.
	StateDir string
	// Logf receives the driver's notices; nil drops them.
	Logf func(format string, args ...any)

	goos   string
	limits *limits
}

// New builds the driver, or says why the runtime is unavailable
// (*driver.UnavailableError). It starts no process. Seat folders the register
// does not know are removed here, so the caller must already own the state
// directory.
func New(cfg Config) (*Driver, error) {
	goos := cfg.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	if goos != "linux" {
		return nil, unavailable(fleet.CauseStartFailed, "the codex runtime runs on Linux only in this build (macOS: muster #906)")
	}
	if cfg.StateDir == "" {
		return nil, unavailable(fleet.CauseStartFailed, "the codex runtime keeps its signed-in homes in the state directory, and this service has none (FLEET_STATE_DIR)")
	}
	if f := CheckPackage(cfg.Package); f != nil {
		return nil, unavailable(f.Cause, "the codex runtime is enabled, but "+f.Problem)
	}
	d := &Driver{machine: cfg.Machine, pkg: cfg.Package, logf: cfg.Logf, now: time.Now, limits: defaultLimits()}
	if cfg.limits != nil {
		d.limits = *cfg.limits
	}
	if d.logf == nil {
		d.logf = func(string, ...any) {}
	}
	stateDir, err := filepath.Abs(cfg.StateDir)
	if err == nil {
		d.seats, err = openRegister(stateDir, d.logf)
	}
	if err != nil {
		return nil, &driver.UnavailableError{Cause: fleet.CauseStartFailed, Err: err,
			Reason: "the codex runtime's record of its signed-in homes cannot be used; `muster doctor` and the service log say why"}
	}
	d.ctx, d.stop = context.WithCancel(context.Background())
	return d, nil
}

func unavailable(cause fleet.UnavailableCause, reason string) error {
	return &driver.UnavailableError{Cause: cause, Reason: reason}
}

// Shutdown ends a sign-in in progress, with its server and its seat, and takes no
// new one.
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
	return fleet.CauseStartFailed, noSessionsYet, true
}

// Capabilities declares nothing beyond the deadline: no session exists to have
// any. ADR 901 § 3 lists what the finished driver declares.
func (d *Driver) Capabilities() fleet.DriverCapabilities {
	return fleet.DriverCapabilities{
		Relaunches:           fleet.Declared(false),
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

// Create refuses, starts no process and takes no seat.
func (d *Driver) Create(context.Context, fleet.Request, string, fleet.SessionSpec) (fleet.Session, error) {
	return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
		Reason: fleet.ReasonRuntimeUnavailable, Message: noSessionsYet}
}

// noSession answers every call about a session: this runtime has none. It is
// "not found" and not "unsupported", so an id another runtime holds still resolves.
func (d *Driver) noSession(ref fleet.SessionRef) error {
	return &fleet.Error{Kind: fleet.ErrorNotFound, Machine: d.machine, Session: &ref,
		Message: "the codex runtime has no session with this id"}
}

func (d *Driver) Send(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ string, _ driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{}, d.noSession(ref)
}

func (d *Driver) State(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	return fleet.SessionState{}, d.noSession(ref)
}

func (d *Driver) Respond(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ fleet.Response) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{}, d.noSession(ref)
}

func (d *Driver) Interrupt(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	return fleet.Ack{}, d.noSession(ref)
}

func (d *Driver) Close(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	return fleet.Ack{}, d.noSession(ref)
}

func (d *Driver) Discard(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ string, _ driver.DiscardOptions) (fleet.Ack, error) {
	return fleet.Ack{}, d.noSession(ref)
}

func (d *Driver) Rename(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ string) (fleet.RenameAck, error) {
	return fleet.RenameAck{}, d.noSession(ref)
}

// List answers that there are no sessions, which is known and complete.
func (d *Driver) List(context.Context, fleet.Request, driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	none := 0
	return fleet.NewCollection([]fleet.Session{}, []fleet.SourceStatus{{Machine: d.machine,
		Status: fleet.SourceOK, Count: &none, ObservedAt: d.now().UTC()}})
}

// Subscribe opens a stream that stays open and carries nothing. An error here
// would tell every watcher that this machine's events have a gap.
func (d *Driver) Subscribe(context.Context, fleet.Request, driver.SubscribeFilter) (driver.EventStream, error) {
	return &silence{closed: make(chan struct{})}, nil
}

type silence struct {
	once   sync.Once
	closed chan struct{}
}

func (s *silence) Next(ctx context.Context) (fleet.Event, error) {
	select {
	case <-ctx.Done():
		return fleet.Event{}, ctx.Err()
	case <-s.closed:
		return fleet.Event{}, context.Canceled
	}
}

func (s *silence) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

var (
	_ driver.Driver                 = (*Driver)(nil)
	_ driver.RuntimeRefusalReporter = (*Driver)(nil)
)
