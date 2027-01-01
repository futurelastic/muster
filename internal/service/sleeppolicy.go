package service

import (
	"fmt"
	"log"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/driver"
)

// This file is the service's half of the sleep contract (muster #1026;
// docs/adr/engine-sleep.md): the operator's machine-wide bounds, and the ONE
// rule for a create this machine serves. The route lives with the other routes
// (http.go), and the driver interface is internal/driver.

// SetSleepPolicy installs the operator's machine-wide sleep bounds (muster
// #1026). Meant to be called at most once, at startup, the one-shot rule the
// other machine settings follow: a policy that is invalid is a message an
// operator reads once at boot, never a refusal every later create meets.
func (s *Service) SetSleepPolicy(p createpolicy.SleepPolicy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	s.sleepPolicy = p
	s.mu.Unlock()
	return nil
}

func (s *Service) sleepPolicySnapshot() createpolicy.SleepPolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sleepPolicy
}

// SleepPolicy reports the sleep bounds in force, for GET /v1/runtimes and for
// `muster doctor`. It is the machine's own answer and names no session.
func (s *Service) SleepPolicy() createpolicy.SleepPolicy { return s.sleepPolicySnapshot() }

// sleepUnsupported is the refusal a create naming a sleep time meets on a runtime
// that cannot sleep, and the refusal the route meets on every value. The driver
// is never asked.
func sleepUnsupported(machine fleet.MachineId, rt fleet.RuntimeId) *fleet.Error {
	msg := "this runtime cannot stop and start its engine for idleness"
	if rt != "" {
		msg = fmt.Sprintf("this runtime (%s) cannot stop and start its engine for idleness", rt)
	}
	return &fleet.Error{
		Kind:    fleet.ErrorUnsupported,
		Reason:  fleet.ReasonSleepUnsupported,
		Message: msg,
		Machine: machine,
	}
}

// sleepOutOfBounds words the operator's refusal, naming both bounds — an API
// caller learns them only from this message.
func sleepOutOfBounds(machine fleet.MachineId, cause error) *fleet.Error {
	return &fleet.Error{
		Kind:    fleet.ErrorInvalid,
		Reason:  fleet.ReasonSleepOutOfBounds,
		Message: cause.Error(),
		Machine: machine,
	}
}

// applySleepPolicy is the one rule for a create this machine serves (muster
// #1026). It runs from prepareLocalCreate, after the runtime is resolved and
// before the driver is asked, and rewrites body.SleepAfter in place.
//
//	cannot sleep              a sleep time     501 sleep-unsupported, driver never asked
//	cannot sleep              never            handed to the driver, which keeps it
//	cannot sleep              nothing          empty; the config default is ignored
//	cannot sleep, stops idle  never, longest  400 sleep-out-of-bounds
//	can sleep                 inside bounds    handed to the driver
//	can sleep                 outside bounds   400 sleep-out-of-bounds
//	can sleep                 nothing          the config default, or empty
//
// A value the caller NAMES is never dropped. A machine default is only what a
// caller who did not ask is given, so it is ignored on a runtime that cannot
// sleep, and never materialised as "never" when the configuration names none.
//
// A CARRIED value — a relaunch's, taken from the session being replaced, not
// asked by a caller — is different: it was honoured once, and a machine or
// runtime that can no longer honour it drops it to the default and logs, rather
// than refusing to bring the session back. A sleep time must not cost a session.
func (s *Service) applySleepPolicy(machine fleet.MachineId, rt fleet.RuntimeId, d driver.Driver, body *createSessionBody) *fleet.Error {
	pol := s.sleepPolicySnapshot()
	caps := d.Capabilities()
	canSleep := caps.Sleep != nil && *caps.Sleep
	stopsIdle := false
	if idle, ok := d.(driver.IdleStopper); ok {
		stopsIdle = idle.StopsIdleEngines()
	}

	if ferr := sleepNamedRefusal(machine, rt, canSleep, stopsIdle, pol, body.SleepAfter); ferr != nil {
		if !body.sleepCarried {
			return ferr
		}
		log.Printf("muster: relaunch: the carried sleepAfter %q can no longer be honoured (%s); the session starts on the default (#1026)",
			string(body.SleepAfter), ferr.Message)
		body.SleepAfter = ""
	}
	if body.SleepAfter == "" && canSleep {
		body.SleepAfter = pol.EffectiveDefault()
	}
	return nil
}

// sleepNamedRefusal is whether a value a caller NAMED (or a relaunch carried)
// can be honoured on this runtime: nil when it can, and the refusal the create
// would answer with when it cannot. Empty means nobody said, and is not judged.
func sleepNamedRefusal(machine fleet.MachineId, rt fleet.RuntimeId, canSleep, stopsIdle bool, pol createpolicy.SleepPolicy, asked fleet.SleepAfter) *fleet.Error {
	switch {
	case asked == "":
		return nil
	case canSleep:
		if err := pol.Judge(asked); err != nil {
			return sleepOutOfBounds(machine, err)
		}
		return nil
	case asked.IsSleepTime():
		return sleepUnsupported(machine, rt)
	case asked == fleet.SleepNever:
		// `never` is kept by a driver that never stops an idle engine by doing
		// nothing; a driver that DOES stop idle engines itself is bounded, so
		// `never` under a `longest` is out of bounds.
		if stopsIdle {
			if err := pol.Judge(asked); err != nil {
				return sleepOutOfBounds(machine, err)
			}
		}
		return nil
	default:
		// A malformed value is refused at the HTTP boundary; reaching here means
		// a value that is neither empty, "never" nor a sleep time.
		return sleepOutOfBounds(machine, fmt.Errorf("sleepAfter %q is not \"never\" or a duration", string(asked)))
	}
}

// judgeSleepValue is the route's bounds check: what a caller NAMED must be inside
// the operator's bounds. It is the same Judge the create path uses, so the two
// answer alike.
func (s *Service) judgeSleepValue(machine fleet.MachineId, after fleet.SleepAfter) *fleet.Error {
	if err := s.sleepPolicySnapshot().Judge(after); err != nil {
		return sleepOutOfBounds(machine, err)
	}
	return nil
}
