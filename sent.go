package fleet

import "time"

// What one session sent to others (muster #739), as
// GET /v1/machines/{machine}/sessions/{id}/sent reads it back. See
// docs/adr/739-what-a-session-sent-is-read-under-the-record-grant.md.

// SentOutcome says how a send ended, or that it has not yet. It is its own set
// and not Outcome: a receipt answers one call, and this also says what became of
// a held message afterwards.
type SentOutcome string

const (
	// SentSending: the send is under way.
	SentSending SentOutcome = "sending"
	// SentDelivered: the session has the text, or has it queued.
	SentDelivered SentOutcome = "delivered"
	// SentHeld: the text is kept by the machine that owns the session and has
	// not been written yet.
	SentHeld SentOutcome = "held"
	// SentRefused: nothing was written, and the call or the release said no.
	SentRefused SentOutcome = "refused"
	// SentUndelivered: a held message ended without being written: it expired,
	// was cancelled, or its session ended.
	SentUndelivered SentOutcome = "undelivered"
	// SentUnconfirmed: nothing says whether the text was written. It is neither
	// refused nor held, and it may be in the session's hands.
	SentUnconfirmed SentOutcome = "unconfirmed"
)

// SentReplyState says what became of a send that expects an answer.
type SentReplyState string

const (
	// SentWaiting: no answer yet.
	SentWaiting SentReplyState = "waiting"
	// SentAnswered: a reply reached the sending session.
	SentAnswered SentReplyState = "answered"
	// SentStopped: the receiving session stopped for good without replying. A
	// late reply still turns it into "answered".
	SentStopped SentReplyState = "stopped"
)

// SentTarget is where a message went.
type SentTarget struct {
	Machine MachineId `json:"machine"`
	// ID is the session's id there. Absent for a reply to another machine whose
	// answer did not say which session got it.
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// RequestRef names a request (muster #638): the machine of the session that sent
// it and the id it has there.
type RequestRef struct {
	Machine MachineId `json:"machine"`
	Request string    `json:"request"`
}

// SentAnswer is the message that answered a request.
type SentAnswer struct {
	// Machine is the answering session's machine.
	Machine MachineId `json:"machine,omitempty"`
	// ID is the answer's own entry in the answering session's list of sent
	// messages, on that machine. Absent when that machine did not say.
	ID      string    `json:"id,omitempty"`
	Session string    `json:"session,omitempty"`
	Name    string    `json:"name,omitempty"`
	At      time.Time `json:"at"`
}

// SentReply is the state of a send that expects an answer.
type SentReply struct {
	State SentReplyState `json:"state"`
	// StopReason is the word of the stop notice, for "stopped".
	StopReason string      `json:"stopReason,omitempty"`
	Answer     *SentAnswer `json:"answer,omitempty"`
}

// SentMessage is one send a session made with its own credential.
type SentMessage struct {
	// ID names the send on the sending machine.
	ID     string     `json:"id"`
	At     time.Time  `json:"at"`
	Target SentTarget `json:"target"`
	// Text is what the session wrote, up to a bound, without the lines the
	// service puts around it.
	Text string `json:"text,omitempty"`
	// Truncated says Text is only the beginning.
	Truncated bool `json:"truncated,omitempty"`
	// TextDropped says the text is not kept.
	TextDropped bool `json:"textDropped,omitempty"`
	// Bytes is the size of the whole text.
	Bytes   int         `json:"bytes"`
	Outcome SentOutcome `json:"outcome"`
	// Receipt is the delivery outcome behind Outcome, when there was one.
	Receipt Outcome `json:"receipt,omitempty"`
	Reason  string  `json:"reason,omitempty"`
	// HoldID names the hold of a message that was held.
	HoldID    string     `json:"holdId,omitempty"`
	SettledAt *time.Time `json:"settledAt,omitempty"`
	// NoUpdate is why a held message will not change here when it ends.
	NoUpdate string `json:"noUpdate,omitempty"`
	// Request is the request this send opened on this machine.
	Request string `json:"request,omitempty"`
	// AnswersRequest is the request this send is a reply to.
	AnswersRequest *RequestRef `json:"answersRequest,omitempty"`
	// Reply is present for a send that expects an answer.
	Reply *SentReply `json:"reply,omitempty"`
}

// SentPage answers the read: the newest messages, oldest first.
type SentPage struct {
	Messages []SentMessage `json:"messages"`
	// Truncated says older messages were left out by the limit.
	Truncated bool `json:"truncated,omitempty"`
}

// MessageReceipt is what the machine that owns the target adds to the receipt of
// a message a peer's session sent (muster #739). It crosses between the two
// machines only: the sending one reads it and takes it off.
type MessageReceipt struct {
	// Session and Name say which session the address turned out to be.
	Session string `json:"session,omitempty"`
	Name    string `json:"name,omitempty"`
	// OutcomeFollows says this machine reports how the message ends if it is
	// held.
	OutcomeFollows bool `json:"outcomeFollows,omitempty"`
}

// SentReport is how a held message ended, told by the machine that kept it to
// the machine of the session that sent it.
type SentReport struct {
	// State is the hold's end: released, expired, cancelled, refused or ended.
	State   string  `json:"state"`
	Outcome Outcome `json:"outcome,omitempty"`
	Reason  string  `json:"reason,omitempty"`
	HoldID  string  `json:"holdId,omitempty"`
}
