package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// An optional runtime is one the operator enabled but whose driver may not be
// buildable at the moment the service starts (muster #297). The case that
// motivated this: a runtime's version probe is killed by its own deadline while
// the machine is busy restarting, and the runtime used to vanish until the next
// restart — to a caller indistinguishable from one nobody enabled.
//
// The service therefore keeps what it knows about an enabled runtime that has
// no driver: why, and whether it is still trying. That state is what
// ListRuntimes lists, what a create naming the runtime is refused with, and
// what route resolution consults so a runtime that is merely late is not
// silently routed around.

const (
	defaultOptionalRetryMin   = 2 * time.Second
	defaultOptionalRetryMax   = 60 * time.Second
	defaultOptionalDeadlineMs = 30000
)

// unavailableRuntime is one enabled runtime with no working driver.
type unavailableRuntime struct {
	caps fleet.DriverCapabilities
	// engine is the agent program this runtime runs, as the operator's
	// registration stated it (OptionalRuntime.Engine): a runtime that is enabled
	// but not up still names its engine on its row (muster #1025).
	engine fleet.EngineId
	cause  fleet.UnavailableCause
	reason string
	// retrying is true while a background retry is running; only then does a
	// create answer "try again" instead of "this needs somebody's hands".
	retrying bool
}

// OptionalRuntime describes a runtime StartOptionalRuntime builds, and keeps
// trying to build while the reason it failed is one time can fix.
type OptionalRuntime struct {
	Runtime fleet.RuntimeId
	// DeadlineMs is the deadline the runtime's driver will declare. It goes on
	// the row listed while there is no driver; zero uses a default.
	DeadlineMs int64
	// Engine is the agent program this runtime runs (muster #1025). A runtime
	// the operator enabled but whose driver is not up yet still has to name its
	// engine, and no driver object exists to ask, so the registration states it
	// here. It appears on the unavailable row until a driver registers; after
	// that the driver's own Engine() is what the row reports. Empty leaves the
	// row without an engine, as a driver that cannot say does.
	Engine fleet.EngineId
	// Build constructs the driver. attempt is 0 for the synchronous first try
	// and counts up. An error that is (or wraps) *driver.UnavailableError says
	// why; any other error is a refusal no retry can fix. Build must honour
	// ctx: it is cancelled by the stop function StartOptionalRuntime returns.
	Build func(ctx context.Context, attempt int) (driver.Driver, error)
	// RetryMin and RetryMax bound the doubling wait between retries. Zero
	// means 2s and 60s.
	RetryMin, RetryMax time.Duration
	// Logf receives the service's log lines about this runtime; nil uses the
	// standard logger.
	Logf func(format string, args ...any)
}

// StartOptionalRuntime builds and registers an optional runtime.
//
// The first attempt is synchronous, so on a healthy machine the runtime is
// registered before this returns — before SetDefaultRuntime, before any
// listener — exactly as it was when registration was a plain call. When that
// attempt fails:
//
//   - for a cause no waiting fixes (not installed, not executable, a refused
//     configuration) the runtime is recorded as unavailable once and left;
//   - for a probe that did not answer in time it is recorded as unavailable and
//     retried in the background with a doubling wait, with no attempt limit,
//     until it answers, a non-retryable cause appears, or ctx ends.
//
// The returned stop function cancels the retry and waits for it to finish. It
// is safe to call more than once, and after it returns the service registers
// nothing more for this runtime — so the caller's shutdown can stop it first
// and then shut down whatever driver was built.
func (s *Service) StartOptionalRuntime(ctx context.Context, o OptionalRuntime) (stop func()) {
	if o.RetryMin <= 0 {
		o.RetryMin = defaultOptionalRetryMin
	}
	if o.RetryMax <= 0 {
		o.RetryMax = defaultOptionalRetryMax
	}
	if o.RetryMax < o.RetryMin {
		o.RetryMax = o.RetryMin
	}
	if o.DeadlineMs <= 0 {
		o.DeadlineMs = defaultOptionalDeadlineMs
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}

	if s.attemptOptional(ctx, o, 0) {
		return func() {}
	}

	rctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		delay := o.RetryMin
		for attempt := 1; ; attempt++ {
			t := time.NewTimer(delay)
			select {
			case <-rctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			if s.attemptOptional(rctx, o, attempt) {
				return
			}
			if delay *= 2; delay > o.RetryMax {
				delay = o.RetryMax
			}
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

// attemptOptional runs one attempt and records its outcome. It reports whether
// nothing more should be tried: registered, a cause waiting cannot fix, or the
// context ended.
func (s *Service) attemptOptional(ctx context.Context, o OptionalRuntime, attempt int) (done bool) {
	d, err := o.Build(ctx, attempt)
	if err == nil {
		if rerr := s.RegisterLocalDriver(o.Runtime, d); rerr != nil {
			if sd, ok := d.(interface{ Shutdown() error }); ok {
				_ = sd.Shutdown()
			}
			o.Logf("muster: registering %s runtime: %v", o.Runtime, rerr)
			s.recordUnavailable(o, fleet.CauseStartFailed, "", attempt, false)
			return true
		}
		if attempt == 0 {
			o.Logf("muster: %s runtime registered", o.Runtime)
		} else {
			o.Logf("muster: %s runtime registered after %d retries", o.Runtime, attempt)
		}
		return true
	}
	if ctx.Err() != nil {
		// Stopping: the failure is the cancellation, not a fact about the
		// runtime, so it must not overwrite what the row last said.
		return true
	}
	cause, reason := fleet.CauseStartFailed, ""
	var ue *driver.UnavailableError
	if errors.As(err, &ue) {
		cause, reason = ue.Cause, ue.Reason
	}
	retry := cause.Retryable()
	if attempt == 0 {
		if retry {
			o.Logf("muster: %s runtime unavailable (%s), retrying in the background: %v", o.Runtime, cause, err)
		} else {
			o.Logf("muster: %s runtime not started, continuing without it (%s): %v", o.Runtime, cause, err)
		}
	}
	s.recordUnavailable(o, cause, reason, attempt, retry)
	return !retry
}

// recordUnavailable sets the row an enabled runtime without a driver lists as.
// The reason is a sentence about the runtime, never the underlying error: that
// error carries the resolved path of a binary, which belongs in the service's
// own log and not on a wire any caller can read. stated is the driver's own such
// sentence (UnavailableError.Reason), "" for the general one of the cause.
func (s *Service) recordUnavailable(o OptionalRuntime, cause fleet.UnavailableCause, stated string, attempt int, retrying bool) {
	reason := stated
	switch {
	case stated != "":
	case cause == fleet.CauseNotInstalled:
		reason = fmt.Sprintf("the %s runtime is enabled, but its binary was not found on this machine", o.Runtime)
	case cause == fleet.CauseNotExecutable:
		reason = fmt.Sprintf("the %s runtime is enabled, but its binary cannot be run", o.Runtime)
	case cause == fleet.CauseProbeTimeout:
		reason = fmt.Sprintf("the %s runtime is enabled, but its version check did not answer in time; retrying in the background (attempt %d failed)", o.Runtime, attempt+1)
	case cause == fleet.CauseProbeFailed:
		reason = fmt.Sprintf("the %s runtime is enabled, but its version check failed", o.Runtime)
	default:
		reason = fmt.Sprintf("the %s runtime is enabled, but it could not be started; see the service log", o.Runtime)
	}
	u := unavailableRuntime{
		caps:     fleet.DriverCapabilities{DeadlineMs: o.DeadlineMs}.Assumed(),
		engine:   o.Engine,
		cause:    cause,
		reason:   reason,
		retrying: retrying,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, registered := s.local[o.Runtime]; registered {
		return // a driver arrived by another route; the row would be a lie
	}
	if s.unavailable == nil {
		s.unavailable = make(map[fleet.RuntimeId]unavailableRuntime)
	}
	s.unavailable[o.Runtime] = u
	// The row (and the source) this runtime lists as just changed, and nothing
	// stamps an event for it: no driver exists to publish one (muster #464).
	s.lists.invalidate()
}

// unavailableError is what a create naming an enabled-but-unusable runtime
// answers. A runtime still being retried is "unreachable, retryable" — nothing
// is known yet, ask again; one that needs somebody's hands is "unsupported".
// Neither is the not_found an id nobody enabled gets: the runtime was
// configured, and the answer must say so.
func unavailableError(machine fleet.MachineId, rt fleet.RuntimeId, u unavailableRuntime) *fleet.Error {
	e := &fleet.Error{
		Kind:    fleet.ErrorUnsupported,
		Message: fmt.Sprintf("runtime %q is unavailable: %s", rt, u.reason),
		Machine: machine,
		Reason:  fleet.ReasonRuntimeUnavailable,
	}
	if u.retrying {
		e.Kind = fleet.ErrorUnreachable
		e.Retryable = true
	}
	return e
}

// unavailableRows returns the rows of enabled runtimes with no driver, in
// runtime-id order, for ListRuntimes. Callers hold s.mu.
func (s *Service) unavailableRowsLocked() []fleet.RuntimeInfo {
	if len(s.unavailable) == 0 {
		return nil
	}
	ids := make([]string, 0, len(s.unavailable))
	for rt := range s.unavailable {
		ids = append(ids, string(rt))
	}
	sort.Strings(ids)
	out := make([]fleet.RuntimeInfo, 0, len(ids))
	for _, id := range ids {
		u := s.unavailable[fleet.RuntimeId(id)]
		out = append(out, fleet.RuntimeInfo{
			Machine:      s.self,
			Runtime:      fleet.RuntimeId(id),
			Engine:       u.engine,
			Capabilities: u.caps,
			Status:       fleet.RuntimeUnavailable,
			Cause:        u.cause,
			Reason:       u.reason,
			Models:       noModels(),
		})
	}
	return out
}

// retryingRuntimesLocked returns the enabled runtimes that have no driver yet
// but are still being tried. Callers hold s.mu.
func (s *Service) retryingRuntimesLocked() map[fleet.RuntimeId]unavailableRuntime {
	var out map[fleet.RuntimeId]unavailableRuntime
	for rt, u := range s.unavailable {
		if !u.retrying {
			continue
		}
		if out == nil {
			out = make(map[fleet.RuntimeId]unavailableRuntime)
		}
		out[rt] = u
	}
	return out
}

// pendingRuntimeSources reports one degraded source per enabled runtime that is
// still being retried, in runtime-id order, for ListSessions (muster #300).
//
// The runtime has no driver, so no driver reported on it; its sessions, which a
// runtime that persists them keeps on disk the whole time, are simply not in the
// list. Degraded is the nearest honest member of the closed source set (§9):
// the machine answered, and the answer is not the whole of what it holds. The
// source names the runtime and gives the cause — the same sentence
// GET /v1/runtimes carries — so a reader knows which sessions are missing and
// where to look.
//
// Only a runtime still being retried is reported. One that needs somebody's
// hands (not installed, not executable) has nothing waiting to arrive, and a
// permanently degraded source would make `complete` carry no information on a
// machine that merely has a runtime enabled it does not have.
func pendingRuntimeSources(machine fleet.MachineId, pending map[fleet.RuntimeId]unavailableRuntime, now time.Time) []fleet.SourceStatus {
	if len(pending) == 0 {
		return nil
	}
	ids := make([]string, 0, len(pending))
	for rt := range pending {
		ids = append(ids, string(rt))
	}
	sort.Strings(ids)
	out := make([]fleet.SourceStatus, 0, len(ids))
	for _, id := range ids {
		u := pending[fleet.RuntimeId(id)]
		out = append(out, fleet.SourceStatus{
			Machine: machine,
			Status:  fleet.SourceDegraded,
			Error: fmt.Sprintf("runtime %q is enabled but not available yet (%s); its sessions are not listed until it registers: %s",
				id, u.cause, u.reason),
			ObservedAt: now,
		})
	}
	return out
}

// registeredRuntimeDown reports whether a REGISTERED local driver is, right
// now, unable to start a session: the program each session runs is not on this
// machine (muster #342), or the runtime binary is a version this service does
// not support (muster #667).
//
// A registered driver is not an available runtime. The terminal runtime
// registers with nothing but its multiplexer, so a machine without the agent
// CLI listed it as available and then answered a create 201 for a session that
// was gone before it could be read. The driver, which knows how it starts a
// session, is asked (driver.AgentProgramReporter); a driver that cannot say, or
// could not tell, reads as fine.
//
// The version check is the second reason and is asked the same way
// (driver.RuntimeRefusalReporter): a runtime whose binary is outside the range
// the driver supports is listed unavailable and a create is refused, where it
// used to register as available and fail the start. A read that could not be
// made reads as fine, for the same reason as the program check.
//
// Unlike a runtime that failed to build, nothing here is remembered: the driver
// re-derives the answer on every ask, so installing the program, or swapping in
// a supported runtime, makes the row available again without a restart. The row
// is therefore never "retrying" — that word is for the service's own background
// attempts — and a create is refused as unsupported, not as try-again-shortly:
// it needs somebody's hands.
//
// The reason names the program or the versions, never a path.
func (s *Service) registeredRuntimeDown(ctx context.Context, rt fleet.RuntimeId, d driver.Driver) (unavailableRuntime, bool) {
	if r, ok := d.(driver.AgentProgramReporter); ok {
		program, missing := r.AgentProgramMissing(ctx)
		if missing {
			return unavailableRuntime{
				// The floor, as for every unavailable row: what the driver would declare
				// describes a runtime that can serve, and this one cannot.
				caps:  fleet.DriverCapabilities{DeadlineMs: d.Capabilities().DeadlineMs}.Assumed(),
				cause: fleet.CauseNotInstalled,
				reason: fmt.Sprintf("the %s runtime is registered, but the program its sessions run (%q) was not found "+
					"where a session starts it; install it, or fix that PATH, and the runtime becomes available without a restart", rt, program),
			}, true
		}
	}
	if r, ok := d.(driver.RuntimeRefusalReporter); ok {
		cause, reason, refused := r.RuntimeRefusal(ctx)
		if refused {
			if cause == "" {
				cause = fleet.CauseUnsupportedVersion
			}
			return unavailableRuntime{
				caps:   fleet.DriverCapabilities{DeadlineMs: d.Capabilities().DeadlineMs}.Assumed(),
				cause:  cause,
				reason: reason,
			}, true
		}
	}
	return unavailableRuntime{}, false
}

// localRuntimeRows lists this machine's runtimes as rows: the registered
// drivers that can start a session first, then registered drivers that cannot
// because their agent program is missing or their runtime version is
// unsupported, then enabled runtimes with no driver (muster #297, #667). The
// order is part of the contract (an older reader takes the first row for a
// machine and must never take an unavailable one), and each group is in
// runtime-id order.
//
// The registered drivers and the no-driver rows are read under ONE lock. A
// runtime registering late moves from the second set to the first, and reading
// them separately could list it twice, or not at all.
//
// The lock is released before any driver is asked: the program check may start
// a shell.
func (s *Service) localRuntimeRows(ctx context.Context) []fleet.RuntimeInfo {
	s.mu.RLock()
	local := make(map[fleet.RuntimeId]driver.Driver, len(s.local))
	for rt, d := range s.local {
		local[rt] = d
	}
	noDriver := s.unavailableRowsLocked()
	s.mu.RUnlock()

	ids := make([]string, 0, len(local))
	for rt := range local {
		ids = append(ids, string(rt))
	}
	sort.Strings(ids)
	var up, down []fleet.RuntimeInfo
	for _, id := range ids {
		rt := fleet.RuntimeId(id)
		d := local[rt]
		if u, bad := s.registeredRuntimeDown(ctx, rt, d); bad {
			down = append(down, fleet.RuntimeInfo{
				Machine: s.self, Runtime: rt, Engine: engineOf(d), Capabilities: u.caps,
				Status: fleet.RuntimeUnavailable, Cause: u.cause, Reason: u.reason,
				Models: noModels(),
			})
			continue
		}
		// muster #344: only a runtime that works advertises what it can enforce
		// of a posture; a row that is unavailable or has no driver carries none.
		caps := d.Capabilities()
		ps := fleet.PostureSupportFrom(caps)
		up = append(up, fleet.RuntimeInfo{Machine: s.self, Runtime: rt, Engine: engineOf(d), Capabilities: caps, Status: fleet.RuntimeAvailable, Posture: &ps,
			Models: modelsOf(d), Grants: grantsOf(d), Credentials: credentialsOf(d),
			SandboxPolicy: s.sandboxPolicyOf(rt, caps), PackageCachePolicy: s.packageCachePolicyOf(rt, caps)})
	}
	return append(append(up, down...), noDriver...)
}

// engineOf is a driver's own account of the engine (agent program) it runs
// (muster #1025), from what it already holds and without a network call. A
// driver that cannot say leaves the row without one — "nobody said" (§5.7),
// never a made-up name.
func engineOf(d driver.Driver) fleet.EngineId {
	r, ok := d.(driver.EngineReporter)
	if !ok {
		return ""
	}
	return r.Engine()
}

// noModels is a pointer to the empty answer, for the row of a runtime that
// cannot say which models it takes (muster #400).
func noModels() *fleet.RuntimeModels {
	m := fleet.NoModels()
	return &m
}

// grantsOf is a driver's account of the provider sign-ins it holds (muster
// #451), or nil when it holds none or cannot say. Answered from what the driver
// already has; it makes no call to a provider.
func grantsOf(d driver.Driver) []fleet.RuntimeGrant {
	r, ok := d.(driver.GrantReporter)
	if !ok {
		return nil
	}
	return r.Grants()
}

// credentialsOf is a driver's account of the provider credentials its sessions can
// be given (muster #497), or nil when it holds none or cannot say. Answered from
// what the driver already has; it makes no call to the runtime or a provider.
func credentialsOf(d driver.Driver) []fleet.RuntimeCredential {
	r, ok := d.(driver.CredentialReporter)
	if !ok {
		return nil
	}
	return r.Credentials()
}

// modelsOf is a driver's own account of the models a create may name, or
// "none" when it has no way to say. It makes no network call: the optional
// interface is answered from what the driver already holds.
func modelsOf(d driver.Driver) *fleet.RuntimeModels {
	r, ok := d.(driver.ModelsReporter)
	if !ok {
		return noModels()
	}
	m := r.Models().Normalized()
	return &m
}
