package fleet

// Caller is the authority an operation is performed on behalf of (§6, §13).
//
// # Why this is a parameter and not a context value
//
// A service proxying a request to a peer has to carry the caller across: to
// name them there and, in a fleet sharing one token, to forward their
// credential. What a relayed call presents is recorded in
// docs/adr/860-a-relayed-call-is-judged-by-what-the-peer-grants-the-relaying-machine.md:
// a relaying machine with a credential of its own on the peer authenticates as
// itself, the peer judges the call by what it grants that machine, and the
// caller travels as an assertion; with one shared token the caller's
// credential is forwarded and the peer judges that.
//
// An earlier revision carried this out of band, in a context value, because no
// operation in §3 had anywhere to put it. That failed in the specific way
// security defects fail: with one shared token, the natural fallback for a
// remote driver with no caller credentials is to use the one credential it
// certainly has — its own. The request then succeeds, the tests pass, and the
// authorization is silently widened. Nothing reports it, because the symptom
// of the bug is that everything works.
//
// Making it a parameter is the entire fix. A driver cannot compile without
// deciding what to do with it, and a service cannot forget to supply it. The
// out-of-band version could be omitted by accident; this one cannot be
// omitted at all.
//
// # The two fields answer two different questions
//
// Principal answers "who is asking", and exists for §6 requirement 4: every
// remote-originated mutation is logged with actor, verb, target and outcome.
// It is the audit trail that replaces "it could only ever have been me."
//
// Credential answers "with what authority", for a remote driver in shared-token
// mode: it forwards this to the peer, which judges the call by it. A driver
// holding a credential of this machine's own for that peer presents that one
// instead (ADR 860).
//
// A local driver typically uses the first and ignores the second. A remote
// driver needs the first, and in shared-token mode the second. Neither may be
// invented by a driver that was not given one.
type Caller struct {
	// Principal names who is asking, for the audit trail. Safe to log.
	//
	// While a fleet authenticates with a single shared token (§7.2's
	// statically-configured peers), this cannot be a true identity —
	// nothing distinguishes one bearer of that token from another. A
	// service should populate it with the most specific honest value it
	// has, typically the request's origin, and callers should read it as
	// provenance rather than identity. Per-peer identity is §6's future
	// work, and this field is where it will land when it exists.
	Principal string

	// Credential is the caller's own credential, which a driver with none of its
	// own for the peer presents onward when proxying (§13, ADR 860).
	//
	// NEVER log this, and never substitute a different one for it in that case.
	// Such a driver that finds it empty must refuse the operation rather than
	// reach for some other credential — that fallback is the confused-deputy bug,
	// and it fails by succeeding.
	Credential string

	// Person is the human the caller says it acts for (muster #349), or nil.
	// It is attribution only — never an input to authorization. A service sets
	// it only after deciding the claim may be trusted (the calling principal
	// holds the acting-person grant), and a remote driver forwards it to the
	// peer, which decides again for itself.
	Person *Person
}

// Person names a human on whose behalf a request is made. The ID is opaque to
// this service: it means something only to the Issuer that minted it, which is
// why the two travel and are recorded together.
type Person struct {
	ID     string
	Issuer string
}

// String is the form recorded in an audit line: "<id>@<issuer>".
func (p Person) String() string { return p.ID + "@" + p.Issuer }

// SystemCaller is the authority for work a service performs on its own
// behalf rather than for a request — startup reconciliation (§12), for
// example, which no client asked for.
//
// It carries no credential deliberately. A remote driver with no credential of
// its own for its peer therefore refuses it (shared-token mode); one that has
// such a credential presents it, and the call reaches the peer as this machine
// (ADR 860). §12's rule 4 ("never destroy anything during reconciliation")
// binds whatever uses it.
func SystemCaller() Caller {
	return Caller{Principal: "system:self"}
}

// HasCredential reports whether this caller carries a credential that can be
// forwarded to a peer. A remote driver with no credential of its own for the
// peer refuses the operation when it is false; see the Credential field.
func (c Caller) HasCredential() bool { return c.Credential != "" }
