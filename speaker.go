package fleet

// Speaker is who typed the input a session is now acting on (muster #605): the
// answer of GET /v1/machines/{machine}/sessions/{id}/speaker.
//
// Person is null when no name can be given: the last input carried no valid
// human proof, or this service cannot tell whose text the session is acting on.
// The other fields are then absent.
type Speaker struct {
	// Person is the id the human proof named, as the issuer signed it.
	Person *string `json:"person"`
	// Issuer is the fingerprint of the key that signed the proof.
	Issuer string `json:"issuer,omitempty"`
	// InputID is the input-audit record of the call that sent the text.
	InputID string `json:"inputId,omitempty"`
	// At is when this service handed the text over.
	At *Timestamp `json:"at,omitempty"`
}
