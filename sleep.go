package fleet

import (
	"fmt"
	"time"
)

// SleepAfter is how long a session's engine may stay idle before it is stopped,
// set on a create or changed with the sleep route (muster #1026; the contract in
// docs/adr/engine-sleep.md).
//
// It is one of three shapes, kept as the caller spelled it:
//
//   - empty — nobody said. A create that names none takes the machine's default,
//     which is `never`; a driver whose own default differs (opencode's idle stop)
//     is free to apply it.
//   - SleepNever — the engine is not stopped for being idle. A driver that cannot
//     promise that refuses the create `unsupported`; one that never stops an idle
//     engine keeps it by doing nothing.
//   - a Go duration of zero or more — "0s" means sleep as soon as the answer is
//     finished, "5m" is five minutes. A negative or unparsable value is refused
//     `invalid`, as is one over SleepAfterMaxBytes.
//
// It is a string rather than a time.Duration so that "never" and "not said" are
// distinct on the wire, and so the caller's own spelling ("90s", "1m30s") is what
// is reported back.
type SleepAfter string

const (
	// SleepNever asks that the engine not be stopped for being idle.
	SleepNever SleepAfter = "never"
	// SleepAfterMaxBytes bounds the value at the boundary. A longer one is
	// refused before it reaches any driver.
	SleepAfterMaxBytes = 32
)

// IsSleepTime reports whether this names a finite sleep time: set and not
// SleepNever. Empty and SleepNever are both "not a sleep time"; the driver still
// receives the value, so it can tell "nobody said" from "never".
func (s SleepAfter) IsSleepTime() bool {
	return s != "" && s != SleepNever
}

// Validate reports whether s is a well-formed SleepAfter: empty, SleepNever, or a
// Go duration of zero or more. A negative, unparsable or over-long value is
// refused. The returned error is worded for a person and names no machine.
func (s SleepAfter) Validate() error {
	if s == "" || s == SleepNever {
		return nil
	}
	if len(s) > SleepAfterMaxBytes {
		return fmt.Errorf("sleepAfter is %d bytes, over the %d-byte limit; "+
			"want \"never\" or a duration like \"5m\"", len(s), SleepAfterMaxBytes)
	}
	d, err := time.ParseDuration(string(s))
	if err != nil {
		return fmt.Errorf("sleepAfter %q is not \"never\" or a duration like \"5m\"", string(s))
	}
	if d < 0 {
		return fmt.Errorf("sleepAfter %q is negative; a sleep time is zero or more", string(s))
	}
	return nil
}

// Duration parses s as a sleep time. The boolean is false for empty and for
// SleepNever; the error is non-nil only for a value Validate would also refuse.
func (s SleepAfter) Duration() (time.Duration, bool) {
	if !s.IsSleepTime() {
		return 0, false
	}
	d, err := time.ParseDuration(string(s))
	if err != nil {
		return 0, false
	}
	return d, true
}

// Engine statuses (muster #1026): what SessionState.Engine reports. The engine is
// the agent program the driver runs; it is separate from the session, which stays
// addressable while its engine is stopped.
const (
	// EngineWaking: the engine is being started to take a message.
	EngineWaking = "waking"
	// EngineAwake: the engine is running.
	EngineAwake = "awake"
	// EngineAsleep: the engine is stopped and the session stays. A session whose
	// engine is asleep reads `idle` and never `dead` or `unknown`.
	EngineAsleep = "asleep"
)

// EngineState says where a session's engine is (muster #1026). It is additive on
// SessionState, so a client that reads only `status` sees a sleeping session as
// `idle`, which is what it is: addressable and ready for a message.
//
// Nil means the driver does not report engine state — an older peer, or a driver
// that has no engine to stop.
type EngineState struct {
	// Status is one of EngineWaking, EngineAwake or EngineAsleep.
	Status string `json:"status"`
	// Since is when the engine last entered Status, when the driver knows.
	Since *Timestamp `json:"since,omitempty"`
}

// Sleep reasons (muster #1026): the values an Error.Reason carries when a sleep
// time is refused. Both are addable to the closed vocabulary in api-http.md; a
// client treats an unknown reason as it always does.
const (
	// ReasonSleepUnsupported (501): the target runtime cannot sleep — it declares
	// no `sleep` capability and does not stop idle engines itself. A create that
	// names a sleep time is refused with this, the driver never asked; the sleep
	// route is refused with it for every value, `never` included.
	ReasonSleepUnsupported = "sleep-unsupported"
	// ReasonSleepOutOfBounds (400): the value is outside the operator's shortest
	// and longest time. The message names both.
	ReasonSleepOutOfBounds = "sleep-out-of-bounds"
)
