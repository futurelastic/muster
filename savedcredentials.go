package fleet

// Saved credential files (muster #628): tokens kept in files on a machine that
// belong to none of its accounts. They are listed and removed by digest. No
// type here carries a value or a path.

// SavedCredentialKind is what kind of token a saved file holds. The set is
// open.
type SavedCredentialKind string

const (
	// SavedAPIKey is a provider API key.
	SavedAPIKey SavedCredentialKind = "api-key"
	// SavedLongLivedToken is a long-lived sign-in token.
	SavedLongLivedToken SavedCredentialKind = "long-lived-token"
	// SavedAuthToken is a bearer token declared for the runtime, of a shape the
	// service does not recognise.
	SavedAuthToken SavedCredentialKind = "auth-token"
)

// CredentialReference is one sessionEnv entry that still points at a saved
// credential file.
type CredentialReference struct {
	// Variable is the variable the entry sets.
	Variable string `json:"variable"`
	// Required is true when a create is refused without the file.
	Required bool `json:"required"`
}

// SavedCredential is one token saved on the machine.
type SavedCredential struct {
	// Digest names it. It is the name a session handed this token in that
	// variable has its usage limits kept under.
	Digest string              `json:"digest"`
	Kind   SavedCredentialKind `json:"kind"`
	// Copies is how many files hold it.
	Copies int `json:"copies"`
	// ModifiedAt is when the newest of them was last written.
	ModifiedAt *Timestamp `json:"modifiedAt,omitempty"`
	// ReferencedBy are the sessionEnv entries pointing at any of them.
	ReferencedBy []CredentialReference `json:"referencedBy,omitempty"`
}

// SavedCredentials is the answer of
// GET /v1/runtimes/{runtime}/saved-credentials.
type SavedCredentials struct {
	Machine     MachineId         `json:"machine"`
	Runtime     RuntimeId         `json:"runtime"`
	Credentials []SavedCredential `json:"credentials"`
	// Complete is false when a place the service looks in could not be read
	// whole, so the list may be short. Reason says why.
	Complete bool   `json:"complete"`
	Reason   string `json:"reason,omitempty"`
}

// SavedCredentialRemoval is the answer of
// DELETE /v1/runtimes/{runtime}/saved-credentials/{digest}.
type SavedCredentialRemoval struct {
	Digest string              `json:"digest"`
	Kind   SavedCredentialKind `json:"kind"`
	// Removed is true when no file known to hold it is left.
	Removed       bool `json:"removed"`
	CopiesRemoved int  `json:"copiesRemoved"`
	CopiesLeft    int  `json:"copiesLeft"`
	// Revoked is always false: removing a file revokes nothing.
	Revoked bool `json:"revoked"`
	// ReferencedBy are the sessionEnv entries that pointed at it. A removal of a
	// required one makes creates fail until the file is replaced.
	ReferencedBy []CredentialReference `json:"referencedBy,omitempty"`
	Reason       string                `json:"reason,omitempty"`
}
