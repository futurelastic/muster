package fleet

// Hold states (muster #588). A hold is open while the service keeps its text;
// every other state is final and names how the hold ended.
const (
	// HoldOpen: the text is held and has not been written to the session.
	HoldOpen = "open"
	// HoldReleased: the text was handed to the session; Outcome is the receipt
	// the delivery got.
	HoldReleased = "released"
	// HoldEnded: the session ended before the text could be delivered.
	HoldEnded = "ended"
	// HoldExpired: the hold stayed open for the machine's expiry and was dropped.
	HoldExpired = "expired"
	// HoldRefused: the driver refused the held text for a cause that does not
	// clear by itself; nothing was written. Outcome says which refusal.
	HoldRefused = "refused"
	// HoldCancelled: the sender cancelled it (DELETE …/holds/{holdId}).
	HoldCancelled = "cancelled"
)

// Hold is one send the service is keeping for a session that cannot take it yet
// (muster #588). It never carries the text.
type Hold struct {
	HoldID string     `json:"holdId"`
	Ref    SessionRef `json:"ref"`
	State  string     `json:"state"`
	// Reason is the cause the send was deferred for, in the words of the
	// refusal it would otherwise have got.
	Reason string `json:"reason,omitempty"`
	// Position is the hold's place in the session's queue, 1 for the next to be
	// released. Set on an open hold only.
	Position int `json:"position,omitempty"`
	// SHA256 and Bytes identify the held text without carrying it.
	SHA256    string    `json:"sha256"`
	Bytes     int       `json:"bytes"`
	CreatedAt Timestamp `json:"createdAt"`
	ExpiresAt Timestamp `json:"expiresAt"`
	// Outcome is the receipt outcome a released hold got. Empty otherwise.
	Outcome Outcome `json:"outcome,omitempty"`
	// Turn is "next" for a message waiting for the session's next turn (muster
	// #749), empty for a deferred send.
	Turn string `json:"turn,omitempty"`
	// Limited says this waiting message was kept because the receiving
	// session's message bound was reached (muster #750), not because its state
	// did not take it.
	Limited bool `json:"limited,omitempty"`
}

// DeliveryHoldPayload is the payload of delivery.deferred, delivery.released and
// delivery.ended (muster #588).
type DeliveryHoldPayload struct {
	Ref    SessionRef `json:"ref"`
	HoldID string     `json:"holdId"`
	// State is the hold's state after this event: open, released, ended,
	// expired or cancelled.
	State string `json:"state"`
	// Outcome is the receipt outcome of a released hold.
	Outcome Outcome `json:"outcome,omitempty"`
	Reason  string  `json:"reason,omitempty"`
	SHA256  string  `json:"sha256,omitempty"`
	// Turn is "next" for a message waiting for the session's next turn.
	Turn string `json:"turn,omitempty"`
	// Limited says the message was kept by the receiving session's message
	// bound (muster #750).
	Limited bool `json:"limited,omitempty"`
}

// HoldList is GET …/sessions/{id}/holds' answer.
type HoldList struct {
	Holds []Hold `json:"holds"`
}
