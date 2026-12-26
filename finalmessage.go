package fleet

// FinalMessageStatus says what is known of the final message kept for a request
// (muster #718).
type FinalMessageStatus string

const (
	// FinalMessageNotFinished: the receiving session has not stopped yet, or
	// stopped only for a while (a usage limit, a prompt).
	FinalMessageNotFinished FinalMessageStatus = "not_finished"
	// FinalMessageAnswer: Text is the receiving session's final message.
	FinalMessageAnswer FinalMessageStatus = "answer"
	// FinalMessageNone: the session stopped and no message can be given as the
	// answer to this request. Reason says why.
	FinalMessageNone FinalMessageStatus = "no_answer"
)

// FinalMessage is what GET …/requests/{request}/final-message answers: the last
// text the receiving session wrote in the turn that took the request, copied when
// that turn ended. It is never "the session's latest message", which could belong
// to somebody else's conversation with it.
type FinalMessage struct {
	Status FinalMessageStatus `json:"status"`
	Text   string             `json:"text,omitempty"`
	// Truncated says Text is only the beginning of the message.
	Truncated bool `json:"truncated,omitempty"`
	// Reason is why there is no text, for status no_answer and not_finished.
	Reason string `json:"reason,omitempty"`
}
