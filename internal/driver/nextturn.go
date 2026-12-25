package driver

import (
	"context"

	fleet "github.com/futurelastic/muster"
)

// NextTurnMessage is one message the service keeps for a session's next turn
// (muster #749), ready to be written: Text opens with its sender's line.
type NextTurnMessage struct {
	ID        string
	Seq       int64
	Text      string
	ExpiresAt fleet.Timestamp
	// Delivery is the input-audit id of the send, for the driver's record of
	// what it wrote.
	Delivery string
	// Instance is NextTurnTarget.Instance as it was when the send was accepted.
	Instance string
}

// NextTurnTarget is what a waiting message would be kept for.
type NextTurnTarget struct {
	// MaxChars is the most characters one message may be, 0 for no limit.
	MaxChars int
	// Instance names the run of the session that would take the message. A
	// later session under the same name is another one, and is given nothing
	// kept for this one. Empty when the runtime never uses a session id twice.
	Instance string
}

// NextTurnResult is how a staged message ended: delivered, queued (written and
// not confirmed) or unknown.
type NextTurnResult struct {
	ID      string
	Outcome fleet.Outcome
	Reason  string
}

// NextTurnDeliverer is an OPTIONAL capability (muster #749): a driver that can
// hand a session a message inside a turn something else starts, without ever
// starting one. A driver that cannot does not implement it, and the service
// refuses such a send rather than delivering it as an ordinary one.
//
// A relaying driver does not implement it: the machine that owns the session
// keeps the message. It forwards the choice instead (SendOptions.NextTurn).
type NextTurnDeliverer interface {
	// NextTurnCheck says whether this session can take a waiting message now.
	// refusal is why it cannot, empty when it can. The target's Instance is set
	// whenever the run could take one at all, also while it is not ready yet.
	// The error is a failure to answer, a missing session among them.
	NextTurnCheck(ctx context.Context, ref fleet.SessionRef) (target NextTurnTarget, refusal string, err error)
	// StageNextTurn gives the driver a message to deliver. It never writes into
	// an idle session and never starts a turn. It is repeated on every pass, so
	// staging a message the driver already has does nothing, and it is not the
	// place a session is looked for: NextTurnPoll, called once a pass, is. The
	// error wraps fleet.ErrNoSuchSession when the run it was kept for is gone.
	StageNextTurn(ctx context.Context, ref fleet.SessionRef, msg NextTurnMessage) error
	// WithdrawNextTurn takes a staged message back. True means it was never
	// written and now never will be. A driver that can no longer tell answers
	// false, so it is asked only about a message that was staged.
	WithdrawNextTurn(ref fleet.SessionRef, instance, id string) bool
	// NextTurnPoll lists the staged messages of a run that have ended, and says
	// whether it is still there: the error wraps fleet.ErrNoSuchSession when it
	// is not. What had already ended is returned with either answer.
	NextTurnPoll(ctx context.Context, ref fleet.SessionRef, instance string) ([]NextTurnResult, error)
	// ForgetNextTurn drops what the driver keeps of a message the service has
	// finished with.
	ForgetNextTurn(ref fleet.SessionRef, instance, id string)
}

// LabelledBlock is a message as a session is given it outside its composer
// (muster #749): the sender's line, or the proven person's, and the text. It is
// the block a send into an idle session opens with.
func LabelledBlock(text string, from *fleet.MessageFrom, person string, number int) string {
	text = WithDeclaration(from, text)
	if line := FromLine(from, number); line != "" {
		return line + "\n" + text
	}
	if name := PersonName(person); name != "" {
		return "[person: " + name + "]\n" + text
	}
	return text
}
