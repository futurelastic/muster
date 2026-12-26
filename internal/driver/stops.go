package driver

import (
	"context"

	fleet "github.com/futurelastic/muster"
)

// Turn facts for a watched message — muster #718. See
// docs/adr/718-a-session-is-told-when-the-other-stops.md for the decisions.
//
// A session that sent a message expecting an answer must be told, once per
// reason, when the receiving session stops without replying. Deciding that needs
// facts about the receiving session's own turn — did it answer, fail, hit a
// usage limit, or end with a helper still running — and only the runtime's
// driver can read those. The service never reads a screen for this: the whole of
// a `finished` judgement lives behind StopPoller.
//
// StopPoller is OPTIONAL, the same trade TurnReader and ComposerReader make: a
// driver whose runtime keeps no record the service can read does not implement
// it, and the service reports the absence honestly rather than forcing every
// driver to write a stub. A driver that cannot tell says so per call (the
// `cannot` reason) instead of guessing — an older engine with no
// `background_tasks` field is `unknown`, never "nothing running".

// StopState is what a driver's turn facts say about one watched message: the
// newest outcome inside its turn window, or a transient reading of the session.
type StopState string

const (
	// StopWaiting: the session reads as blocked on a prompt, after the message
	// was taken. The request stays open (it may still be answered).
	StopWaiting StopState = "waiting"
	// StopRunning: the message was taken and its turn has not ended yet — a
	// model response has not closed it, or a helper still runs.
	StopRunning StopState = "running"
	// StopFinished: the turn ended with a model response and no helper running.
	StopFinished StopState = "finished"
	// StopFailed: the newest outcome in the window is an error other than a
	// usage limit.
	StopFailed StopState = "failed"
	// StopUsageLimit: the newest outcome in the window is a usage-limit refusal.
	StopUsageLimit StopState = "usage_limit"
	// StopUnknown: the driver cannot tell right now (a parked server, a
	// conversation it cannot resolve). Unknown is not "none running".
	StopUnknown StopState = "unknown"
)

// StopWatch is one message the service is watching on a receiving session. The
// service keeps the (number, delivery, own, scan) of each; the driver keeps the
// logic and returns a new scan.
type StopWatch struct {
	// Number is the reply number the message was given on the receiver's
	// machine.
	Number int
	// Delivery is the input-audit id of the send that wrote the message, when
	// one was recorded. It links the message to the row the runtime wrote.
	Delivery string
	// Own holds the reply numbers of the same sender on the same receiving
	// session: a message absorbed mid-turn of one's own is still the sender's.
	Own []int
	// Scan is the driver's own resumable state for this watch, opaque to the
	// service and handed back unchanged on the next call.
	Scan string
}

// StopAnswer is the final text kept for a message whose turn ended, bounded by
// the driver.
type StopAnswer struct {
	Text      string
	Truncated bool
}

// StopResult is what a driver read for one watched message.
type StopResult struct {
	// Number is the watch's Number, echoing it back so the service can match
	// without trusting order.
	Number int
	// State is the newest outcome in the message's turn window.
	State StopState
	// Limited is set once any usage-limit refusal was seen in the window. It
	// stays set, so a pass that sees both the limit and a finished, resumed
	// turn reports both.
	Limited bool
	// Answer is the final text inside the window, kept only when it can be
	// attributed to this sender alone. Nil when no answer can be attributed.
	Answer *StopAnswer
	// NoAnswer is why Answer is nil, in words a client can show. Empty when
	// Answer is set or the turn has not ended.
	NoAnswer string
	// Scan is the driver's new resumable state for this watch.
	Scan string
}

// StopCheck is what a driver settled about a receiving session just before a
// send, so the service can arm a watch.
type StopCheck struct {
	// Instance names the run of the session the watch would follow. A later
	// session under the same name is another one. Empty when the runtime never
	// reuses an id.
	Instance string
	// Scan is the driver's starting state for a watch on this session.
	Scan string
}

// StopPoller is an OPTIONAL capability (muster #718): a driver that can read the
// turn facts behind a watched message and say whether the receiving session
// stopped without replying.
//
// A relaying driver does not implement it: the turn facts are the machine that
// owns the session's. A peer's watch is relayed as a notice, not read.
type StopPoller interface {
	// StopCheck settles the starting state for a watch on this session, before
	// the message is sent. cannot is a reason no turn fact can be told for it
	// at all (not started by this service with hooks, hooks off, no record);
	// empty when a watch can be armed. The error is a failure to answer, never
	// a reason no fact can be told.
	StopCheck(ctx context.Context, ref fleet.SessionRef) (check StopCheck, cannot string, err error)

	// StopPoll reads the turn facts of every watch given, for the one run named
	// by instance. It returns one StopResult per watch, any order. A driver that
	// can no longer resolve the run returns a state of StopUnknown rather than
	// an error, so a transient reading never ends a watch; an error is a failure
	// to read at all.
	StopPoll(ctx context.Context, ref fleet.SessionRef, instance string, watches []StopWatch) ([]StopResult, error)
}
