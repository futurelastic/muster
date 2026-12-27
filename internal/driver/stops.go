package driver

import (
	"context"
	"unicode/utf8"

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
	// StopWaiting: the session has not taken the message yet: it is not in the
	// record, or nothing answered it so far. Whether the session is blocked on a
	// prompt is not said here; that is the session's own state.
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
	// Own holds every reply number the same sender has on the same receiving
	// session, this one included: another message of its own does not make an
	// answer somebody else's. A peer's sender is not known, so there it is this
	// number alone.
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
// A relaying driver does not implement it: the turn facts are the machine's that
// owns the session. What crosses to a peer is the notice (StopRelayer).
type StopPoller interface {
	// StopCheck settles the starting state for a watch on this session, before
	// the message is sent. cannot is why no turn fact can be told for it at all
	// (not started by this service with hooks, hooks off, no record); empty when
	// it can. The error is a failure to answer, and the service asks again.
	StopCheck(ctx context.Context, ref fleet.SessionRef) (check StopCheck, cannot string, err error)

	// StopPoll reads the turn facts of every watch given, for the run named by
	// instance. It returns one StopResult per watch, in any order. It starts
	// nothing: a session whose process is parked is answered from what is known.
	// Watches with an empty Scan are read from the start of the record, which is
	// safe because a reply number is never used twice. What cannot be told right
	// now is StopUnknown, never an error; an error is a failure to read at all.
	StopPoll(ctx context.Context, ref fleet.SessionRef, instance string, watches []StopWatch) ([]StopResult, error)
}

// StopRelayer is an OPTIONAL capability of a relaying driver (muster #718): it
// carries a stop notice to the machine that owns a request, and fetches the
// final message kept for one of this machine's own requests.
type StopRelayer interface {
	// RelayStop tells the peer that a session here stopped without answering the
	// peer's request. Nil means the peer has it, and it is not told again.
	RelayStop(ctx context.Context, req fleet.Request, request, reason string) error
	// FinalMessage reads what the peer kept as the answer to a request origin,
	// this machine, sent there.
	FinalMessage(ctx context.Context, req fleet.Request, origin fleet.MachineId, request string) (fleet.FinalMessage, error)
}

// OutcomeRelayer is an OPTIONAL capability of a relaying driver (muster #739):
// it tells a peer how a message one of its sessions sent ended, after this
// machine held it.
type OutcomeRelayer interface {
	// RelayOutcome reports how the message the peer knows as message ended. Nil
	// means the peer has it.
	RelayOutcome(ctx context.Context, req fleet.Request, message string, report fleet.SentReport) error
}

// SentReader is an OPTIONAL capability of a relaying driver (muster #739): it
// reads what a session of the peer sent, from the peer, which applies its own
// authorization to the relayed call.
type SentReader interface {
	Sent(ctx context.Context, req fleet.Request, ref fleet.SessionRef, limit int) (fleet.SentPage, error)
}

// StopAnswerCap is the most bytes of a final message a driver keeps.
const StopAnswerCap = 16 << 10

// NewStopAnswer is text as an answer is kept: cut at StopAnswerCap, on a
// character boundary. Empty text is no answer.
func NewStopAnswer(text string) *StopAnswer {
	if text == "" {
		return nil
	}
	if len(text) <= StopAnswerCap {
		return &StopAnswer{Text: text}
	}
	cut := StopAnswerCap
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return &StopAnswer{Text: text[:cut], Truncated: true}
}
