package fleet

// MachineInfo is one entry of GET /v1/machines (api-http.md §3.1).
type MachineInfo struct {
	Machine MachineId   `json:"machine"`
	Self    bool        `json:"self"`
	Status  SourceState `json:"status"`
	// ObservedAt dates Status, and nothing else in this entry: it is when this
	// read asked (or answered from the live down state). The values a probe
	// learned earlier carry their own times (muster #592): Build.ObservedAt,
	// MaxInputBytesObservedAt and Peer.ObservedAt.
	ObservedAt Timestamp `json:"observedAt"`
	// Build identifies the code this machine is running — muster #121.
	// For self it is always known (fleet.SelfBuild(), read once at startup).
	// For a peer it is whatever the last successful probe learned; absent a
	// probe yet, or a peer driver that cannot report one, this reads as the
	// zero value (Known: false) — never a plausible-looking default. See
	// fleet.Build's own doc comment for why an unknown build must never
	// compare equal to anything, including itself.
	Build Build `json:"build"`
	// MaxInputBytes is the effective limit this machine enforces on
	// `prompt` (create) and `text` (input) — muster #130, the same
	// ask-do-not-infer move #121 made for Build above: a caller sizing a
	// dispatch brief should be able to ask rather than discover the
	// boundary by exceeding it, and that matters more once the value is
	// machine-local and can differ across the fleet.
	//
	// For self this is always known and positive — every deployment has an
	// effective limit, configured or defaulted (cmd/muster/config.go,
	// internal/service.Service.MaxInputBytes). For a peer it is whatever
	// the last successful probe learned; absent a probe yet, or a peer
	// driver that cannot report one, this reads as the zero value.
	//
	// Unlike Build, no separate Known flag is needed to tell "unknown" from
	// "a real answer": a real effective limit is never zero (SetMaxInputBytes
	// refuses non-positive values), so zero is unambiguous on its own —
	// §5.7's "absence and failure are different answers" holds here by
	// construction rather than by an extra field.
	MaxInputBytes int `json:"maxInputBytes,omitempty"`
	// MaxInputBytesObservedAt is when this service learned MaxInputBytes, on
	// its own clock (muster #592): the probe's time for a peer, the read's for
	// this machine. Absent whenever MaxInputBytes is.
	MaxInputBytesObservedAt *Timestamp `json:"maxInputBytesObservedAt,omitempty"`
	// Address is the address this service is currently using to reach that
	// machine — the last one that answered — and is present only when the peer
	// is configured with more than one (muster #335), so a reader can tell
	// which connection a machine that is known by several is on. Absent for
	// self and for a peer with a single address. Until some address has
	// answered it is the first one configured.
	Address string `json:"address,omitempty"`
	// Peer is this service's own standing on that machine — whether it lists
	// this service back and what it grants the credential this service
	// presents there (muster #154). Federation is two hand-kept halves
	// of configuration, and before this the only way to learn they disagreed
	// was a 403 at the moment of need.
	//
	// Always present. See PeerStanding for how "not listed" and "nobody
	// could tell" stay different answers.
	Peer PeerStanding `json:"peer"`
}

// PeerStanding is this service's registration on one machine, as that
// machine itself reported it (muster #154).
//
// It is gathered on the peer probe that already learns build and
// maxInputBytes, by asking the peer's whoami about the credential this
// service presents there. Three answers must not collapse into each other:
//
//   - observed, listsMeBack false — the peer answered and does not list us.
//   - observed, grantsToMe [] — the peer answered and our credential holds
//     nothing there, or matches no principal at all. A real negative.
//   - assumed — nobody could tell: the peer was never reached, answered too
//     long ago (the same staleness bound as capabilities), runs a build that
//     predates this read, or this service presents no credential of its own
//     to it. listsMeBack is null and grantsToMe is [] — a floor, exactly as an
//     unreached peer's capabilities are, never a claim of absence.
type PeerStanding struct {
	// ListsMeBack is whether that machine's own peer roster names this
	// service. Null when it did not say — including a peer credential without
	// `read` there, since the roster is what `read` guards.
	ListsMeBack *bool `json:"listsMeBack"`
	// GrantsToMe is every grant that machine attaches to the credential this
	// service presents to it. Never another principal's.
	GrantsToMe []string `json:"grantsToMe"`
	// Source is CapabilitySource's provenance, reused for the same fact.
	Source CapabilitySource `json:"source"`
	// ObservedAt is when the answer arrived, on this machine's clock. Absent
	// under "assumed".
	ObservedAt *Timestamp `json:"observedAt,omitempty"`
	// Auth is how this service authenticates to that machine: PeerAuthKey (it
	// signs each request, no reusable secret crosses the wire) or PeerAuthToken
	// (a bearer credential). A fact of this machine's own configuration, so it
	// is present whatever Source says; absent only on the self item (muster
	// #350).
	Auth string `json:"auth,omitempty"`
}

// How a service authenticates to a peer (PeerStanding.Auth).
const (
	PeerAuthKey   = "key"
	PeerAuthToken = "token"
)

// AssumedPeerStanding is the conservative floor: nothing confirmed.
func AssumedPeerStanding() PeerStanding {
	return PeerStanding{GrantsToMe: []string{}, Source: CapabilitiesAssumed}
}

// RuntimeStatus is whether a runtime an operator enabled can take work right
// now (api-http.md §3.1, muster #297).
type RuntimeStatus string

const (
	// RuntimeAvailable: a driver is registered and answering.
	RuntimeAvailable RuntimeStatus = "available"
	// RuntimeUnavailable: the operator enabled the runtime but no working
	// driver exists for it at this moment. RuntimeInfo.Cause says why.
	RuntimeUnavailable RuntimeStatus = "unavailable"
)

// UnavailableCause is the machine-readable reason an enabled runtime has no
// working driver. A client branches on it instead of parsing Reason.
//
// The set is open on read: a decoder must accept a value it does not know and
// treat it as "unavailable, reason unstated" — a later build may name a cause
// this one never heard of.
type UnavailableCause string

const (
	// CauseNotInstalled: the runtime's binary was not found.
	CauseNotInstalled UnavailableCause = "not-installed"
	// CauseNotExecutable: something is there, and it cannot be run.
	CauseNotExecutable UnavailableCause = "not-executable"
	// CauseProbeTimeout: the version probe did not answer within its
	// deadline. The only cause the service retries on its own — a binary
	// that is slow under load is the same binary a minute later.
	CauseProbeTimeout UnavailableCause = "probe-timeout"
	// CauseProbeFailed: the probe ran and failed some other way.
	CauseProbeFailed UnavailableCause = "probe-failed"
	// CauseStartFailed: the runtime was refused for a reason that is not the
	// binary — its configuration, or this platform.
	CauseStartFailed UnavailableCause = "start-failed"
	// CauseUnsupportedVersion: the runtime's binary is a version this service
	// does not support (muster #667). Like every cause but probe-timeout it is
	// not retried: no amount of asking installs the right runtime.
	CauseUnsupportedVersion UnavailableCause = "unsupported-version"
)

// Retryable reports whether the service tries again on its own. Everything
// else needs somebody to change something first.
func (c UnavailableCause) Retryable() bool { return c == CauseProbeTimeout }

// RuntimeInfo is one entry of GET /v1/runtimes (api-http.md §3.1).
//
// Status, Cause and Reason were added by muster #297. A row from a build that
// predates them has none of the three, and that reads as available: such a
// build only ever listed runtimes with a working driver. Use Available, not a
// comparison against RuntimeAvailable, so the absent value is read the same
// way everywhere.
type RuntimeInfo struct {
	Machine      MachineId          `json:"machine"`
	Runtime      RuntimeId          `json:"runtime"`
	Capabilities DriverCapabilities `json:"capabilities"`
	// Engine names the agent program this runtime runs (muster #1025): a
	// runtime names a driver, and its engine is the agent program that driver
	// runs (ADR engine-sleep). Two runtimes may name the same engine, so a
	// client groups by it rather than reading the runtime's name. This build
	// sets it on every row of its own runtimes; a runtime whose driver cannot
	// say carries none, and a peer's row carries whatever that peer reported —
	// absent says nobody said, never "no engine".
	Engine EngineId `json:"engine,omitempty"`
	// Status is "available" or "unavailable". This build sets it on every row
	// it emits.
	Status RuntimeStatus `json:"status,omitempty"`
	// Cause is set only when the runtime is unavailable.
	Cause UnavailableCause `json:"cause,omitempty"`
	// Reason is a sentence for people, set only when the runtime is
	// unavailable. It never carries the resolved path of the runtime's binary.
	Reason string `json:"reason,omitempty"`
	// Posture is what this runtime can enforce of a create's `posture`
	// (muster #344), derived from its capabilities. Absent on an unavailable
	// runtime and on a peer whose capabilities have not been obtained: nobody
	// has said, which is "unknown", never "nothing enforceable".
	Posture *PostureSupport `json:"posture,omitempty"`
	// Models is which models a create on this runtime may name (muster #400).
	// This build sets it on every row it emits; a row from a build that predates
	// it, or from a peer that does, has none, and the service reads that as
	// NoModels() — "nobody said", never "no model works".
	Models *RuntimeModels `json:"models,omitempty"`
	// Grants is the state of each provider sign-in this machine holds for the
	// runtime (muster #451): present only on a runtime that keeps one and only on
	// this machine's own rows. Absent says nobody reported, never "signed out" —
	// a peer's row has none, and so does a runtime that holds no sign-in.
	Grants []RuntimeGrant `json:"grants,omitempty"`
	// Credentials is which provider credentials this machine holds for the runtime
	// (muster #497): their kind, where they come from and whether they work —
	// names and states, never a value. Present only on a runtime that can say and
	// only on this machine's own rows; absent says nobody reported, never "none
	// held". An empty list is not sent for the same reason.
	Credentials []RuntimeCredential `json:"credentials,omitempty"`
	// SandboxPolicy is the operator's sandbox policy as it reaches this runtime
	// (muster #438): every rule of the machine's `createPolicy` that sets a
	// `sandbox` and whose scope names this runtime or none, in the order they are
	// tried. Whether one applies to a given create is the create's agent and
	// marker, which is what each entry's AppliesTo says. Present only on a runtime
	// that has at least one such rule and only on this machine's own rows (a peer's
	// row carries what that peer reports); absent says no rule reaches it — or a
	// build that predates the field — and a create is then confined only when it
	// asks to be.
	SandboxPolicy []RuntimeSandboxPolicy `json:"sandboxPolicy,omitempty"`
	// PackageCachePolicy is the operator's default package-cache seed as it reaches
	// this runtime (muster #499): every rule of the machine's `createPolicy` that sets
	// a `packageCache` and whose scope names this runtime or none, in the order they
	// are tried. Present only on a runtime that has at least one such rule and only on
	// this machine's own rows; absent says no rule reaches it — or a build that
	// predates the field — and a create is given no cache it did not ask for.
	PackageCachePolicy []RuntimePackageCachePolicy `json:"packageCachePolicy,omitempty"`
}

// RuntimePackageCachePolicy is one entry of RuntimeInfo.PackageCachePolicy (muster #499).
type RuntimePackageCachePolicy struct {
	// AppliesTo narrows the rule to creates naming one of these agents or markers.
	// Absent: it applies to every create on this runtime.
	AppliesTo *RuntimePolicyScope `json:"appliesTo,omitempty"`
	// Seed is the operator's seed directory. The session gets a private copy of it,
	// never the directory itself.
	Seed AbsolutePath `json:"seed"`
	// Managers are the package managers the seed serves.
	Managers []PackageManager `json:"managers"`
	// AllowFullCopy says a seed on another volume than the session's directory is
	// accepted as a full-size copy rather than refused.
	AllowFullCopy bool `json:"allowFullCopy"`
	// Enforceable says whether this runtime can start a session from a private copy
	// serving these managers now. A rule that is not enforceable is not applied: a
	// create in scope runs without the cache, as it did before the rule.
	Enforceable bool `json:"enforceable"`
}

// RuntimeSandboxPolicy is one entry of RuntimeInfo.SandboxPolicy (muster #438).
type RuntimeSandboxPolicy struct {
	// Mode is "default" (given to a create that names no sandbox, which may name
	// its own, wider or narrower) or "required" (every create runs under this or a
	// narrower profile, or is refused). The set is open on read: a client must
	// treat a mode it does not know as required.
	Mode string `json:"mode"`
	// AppliesTo narrows the rule to creates naming one of these agents or markers.
	// Absent: it applies to every create on this runtime.
	AppliesTo *RuntimePolicyScope `json:"appliesTo,omitempty"`
	// ReadPaths and WritePaths are the directories the profile grants in addition
	// to the working directory and the session's own directory; writable paths are
	// also readable. Always present, empty when none.
	ReadPaths  []AbsolutePath `json:"readPaths"`
	WritePaths []AbsolutePath `json:"writePaths"`
	// Network is the posture of the profile: "open" or "closed".
	Network SandboxNetwork `json:"network"`
	// Enforceable says whether this runtime can enforce the profile now. A
	// required rule that is not is a create refused `unsupported`
	// (reason "sandbox-required"); a default one is not applied, and a create in
	// scope that names no sandbox runs unconfined.
	Enforceable bool `json:"enforceable"`
}

// RuntimePolicyScope is the agent and marker axes of a policy rule's scope; the
// runtime axis is the row it sits on.
type RuntimePolicyScope struct {
	Agents  []string `json:"agents,omitempty"`
	Markers []string `json:"markers,omitempty"`
}

// CredentialSource says where a credential the service holds comes from. The set
// is open on read: a client must treat a source it does not know as one it cannot
// reason about, and still read the state.
type CredentialSource string

const (
	// SourceOperatorEnv: a sessionEnv entry the operator declared supplies it.
	SourceOperatorEnv CredentialSource = "operator-env"
	// SourceGrant: the subscription sign-in the service itself stores and renews.
	SourceGrant CredentialSource = "grant"
	// SourceLinked: an API key a client linked through the credentials routes
	// (muster #498). The service wrote the key file in its own state and wired the
	// session variable itself, so a client may also unlink it; an operator-env or
	// grant credential is not unlinked this way (operator-env is the operator's to
	// remove, grant is signed out).
	SourceLinked CredentialSource = "linked"
	// SourceEngineStore: the engine's own credential store, where sessions really
	// read it under this service's isolation. The terminal runtime reports it for the
	// accounts its sessions are signed in to, and the codex runtime for its accounts,
	// whose sign-ins Codex keeps and renews itself (muster #905). The opencode
	// runtime does not: each of its sessions has a store of its own.
	SourceEngineStore CredentialSource = "engine-store"
)

// CredentialState is whether a credential can be used. The set is open on read: a
// client must treat a state it does not know as not usable.
type CredentialState string

const (
	// CredentialUsable: a session created now gets a working credential.
	CredentialUsable CredentialState = "usable"
	// CredentialSignedOut: configured, but nothing is stored to use.
	CredentialSignedOut CredentialState = "signed-out"
	// CredentialRevoked: the provider refused it; a person must supply a new one.
	CredentialRevoked CredentialState = "revoked"
	// CredentialDegraded: declared, but the service cannot read a value from where
	// the declaration points, or the last renewal failed for a reason that is not
	// the credential's fault. It may still work for a while; Reason says why not.
	CredentialDegraded CredentialState = "degraded"
)

// RuntimeCredential is one entry of RuntimeInfo.Credentials. It carries a name and
// a state and never a credential, a key file's path or a token.
type RuntimeCredential struct {
	// Provider is the runtime's own id for the provider ("openai").
	Provider string `json:"provider"`
	// Kind is the way in: an API key or a plan sign-in.
	Kind CredentialKind `json:"kind"`
	// Source is where the service holds it from.
	Source CredentialSource `json:"source"`
	// State is whether it is usable now.
	State CredentialState `json:"state"`
	// Reason is one sentence for a person, present unless State is usable. It names
	// no path and none of the value.
	Reason string `json:"reason,omitempty"`
	// PlanLimits is how much of the plan this credential's subscription has used
	// (muster #532). Present on every row the service reports: a credential with no
	// plan windows says so (available false and a reason), so a client never reads
	// a missing figure as zero. Absent only on a row from a build before #532.
	PlanLimits *PlanLimits `json:"planLimits,omitempty"`
	// Account names the account a subscription credential is signed in to (muster
	// #632): the email and plan the engine's own account metadata reports. Present
	// on the terminal runtime's engine-store row; absent on a runtime that reports
	// no account, or on a row from a build before #632. It never carries a token or
	// a secret, and the email appears only in this authenticated view.
	Account *RuntimeCredentialAccount `json:"account,omitempty"`
}

// RuntimeCredentialAccount is the account a subscription credential is signed in
// to, as the engine's own account metadata reports it (muster #632). It lets a
// client tell which account a plan figure belongs to; it carries no token or
// secret.
type RuntimeCredentialAccount struct {
	// Email is the signed-in account's email, as the engine reports it. Always
	// present on a row that carries an account.
	Email string `json:"email"`
	// Plan is the plan the engine reports the account is on ("pro", "max",
	// "ultra", "max_5x", "max_20x", …), or null when the engine names none. The
	// set is open on read: render a name you do not know as it is. A bare "max"
	// means the engine named no rate-limit tier.
	Plan *string `json:"plan"`
}

// AccountState is where one account stands (muster #792). The set is open on
// read: a client treats a state it does not know as not usable.
type AccountState string

const (
	// AccountOK: the sign-in is stored and nothing says it is refused or at a limit.
	AccountOK AccountState = "ok"
	// AccountLimited: the account is at a usage limit; ResetsAt says when it
	// lifts, when the runtime said.
	AccountLimited AccountState = "limited"
	// AccountSignInRequired: a person has to sign in to the account again.
	AccountSignInRequired AccountState = "sign-in-required"
	// AccountUnknown: the service could not tell. Reason says why.
	AccountUnknown AccountState = "unknown"
)

// RuntimeAccount is one account a machine holds for a runtime (muster #792). It
// names nothing of one runtime, and carries no secret: the address appears only
// in this authenticated answer, never in a log or an event.
type RuntimeAccount struct {
	// ID names the account on this machine and is stable. It is opaque.
	ID string `json:"id"`
	// Provider is the runtime's own id for the provider the account signs in to.
	Provider string `json:"provider"`
	// Account is the address and plan as the runtime reports them; absent when
	// it names none.
	Account *RuntimeCredentialAccount `json:"account,omitempty"`
	// State is where the account stands now.
	State AccountState `json:"state"`
	// ResetsAt is when a limited account's limit lifts, when the runtime said.
	ResetsAt *Timestamp `json:"resetsAt,omitempty"`
	// Reason is one sentence for a person, present unless State is ok.
	Reason string `json:"reason,omitempty"`
	// Default is true on the runtime's default account for new sessions.
	Default bool `json:"default"`
	// Sessions is how many live sessions this service started on the account.
	// Absent when the runtime does not say, which is not zero.
	Sessions *int `json:"sessions,omitempty"`
	// Seats, SeatsFree and SeatsSignInRequired are for a runtime where each open
	// session needs a sign-in of its own, a seat (muster #911): how many the
	// account has, how many of them a session could take now, and how many a person
	// has to sign in again. Absent on every other runtime, which is not zero.
	Seats               *int `json:"seats,omitempty"`
	SeatsFree           *int `json:"seatsFree,omitempty"`
	SeatsSignInRequired *int `json:"seatsSignInRequired,omitempty"`
	// PlanLimits is how much of the account's subscription plan is used, and when
	// each window starts again (muster #793): the same value a credentials row
	// carries. A row with no figure says available false and a reason, so a
	// missing figure never reads as zero. Absent only on a row from a build that
	// predates it.
	PlanLimits *PlanLimits `json:"planLimits,omitempty"`
}

// RuntimeAccounts is the answer of GET /v1/runtimes/{runtime}/accounts.
type RuntimeAccounts struct {
	Machine  MachineId        `json:"machine"`
	Runtime  RuntimeId        `json:"runtime"`
	Accounts []RuntimeAccount `json:"accounts"`
}

// AccountDefault names the default account: the body of
// PUT /v1/runtimes/{runtime}/accounts/default, and its answer (muster #792).
type AccountDefault struct {
	ID string `json:"id"`
}

// AccountRemoval is the answer of DELETE /v1/runtimes/{runtime}/accounts/{id}
// (muster #796): the account's stored sign-in is gone from this machine.
// Nothing was revoked at the provider.
type AccountRemoval struct {
	ID      string `json:"id"`
	Removed bool   `json:"removed"`
	// Default is the default account after the remove, absent when the machine
	// has none.
	Default string `json:"default,omitempty"`
	// StillSignedInBy names the variables of the machine's declared environment
	// that still sign in a session naming no account, after the machine's own
	// sign-in was removed. No remove touches them.
	StillSignedInBy []string `json:"stillSignedInBy,omitempty"`
	// Reason says what the remove could not take away.
	Reason string `json:"reason,omitempty"`
}

// PlanWindow is one usage window of a subscription plan.
type PlanWindow struct {
	// Window names the window: "5h", "weekly", or "<model>-<window>" for a window
	// the plan keeps for one model. The set is open on read: a client renders a
	// name it does not recognise as it is, and never drops the entry.
	Window string `json:"window"`
	// UsedPercent is how much of the window is used, 0 to 100 (it may exceed 100
	// while a plan is over its limit).
	UsedPercent float64 `json:"usedPercent"`
	// ResetsAt is when the window starts again, in UTC.
	ResetsAt Timestamp `json:"resetsAt"`
}

// PlanLimits is the subscription plan's usage figures for one credential (muster
// #532). The service reads them on its own bounded interval and never when a client
// asks, so FetchedAt says how old they are. It carries no token, path or raw
// provider answer.
type PlanLimits struct {
	// Available is true when Windows holds figures the service read.
	Available bool `json:"available"`
	// Reason is one sentence for a person when Available is false: an API key has
	// no plan, the sign-in is out, the provider's answer could not be read.
	Reason string `json:"reason,omitempty"`
	// Windows is one entry per usage window; present only when Available.
	Windows []PlanWindow `json:"windows,omitempty"`
	// FetchedAt is when the figures were read from the provider, present when
	// Available. A reading older than a few intervals is stale and says so.
	FetchedAt *Timestamp `json:"fetchedAt,omitempty"`
}

// GrantState is where a provider sign-in stands (muster #451). The set is open on
// read: a client must treat a state it does not know as not usable.
type GrantState string

const (
	// GrantOK: signed in and renewing; sessions created now get a working token.
	GrantOK GrantState = "ok"
	// GrantSignedOut: no sign-in is stored.
	GrantSignedOut GrantState = "signed-out"
	// GrantDegraded: the last renewal failed for a reason that is not the
	// sign-in's fault (the provider unreachable or failing) and is being retried.
	// The token in sessions may still be good; accessExpiresAt says until when.
	GrantDegraded GrantState = "degraded"
	// GrantRevoked: the provider refused the stored refresh token. Nothing renews
	// it; a person signs in again. Sessions on the provider fail until then.
	GrantRevoked GrantState = "revoked"
)

// RuntimeGrant is one entry of RuntimeInfo.Grants. It never carries a credential.
type RuntimeGrant struct {
	// Provider is the runtime's own id for the provider ("openai").
	Provider string     `json:"provider"`
	State    GrantState `json:"state"`
	// AccessExpiresAt is when the stored access token stops working; absent when
	// signed out.
	AccessExpiresAt *Timestamp `json:"accessExpiresAt,omitempty"`
	// RefreshedAt is when the sign-in was last renewed, else when it was made.
	RefreshedAt *Timestamp `json:"refreshedAt,omitempty"`
	// Reason is one sentence for a person, present unless State is ok.
	Reason string `json:"reason,omitempty"`
	// Quota is present while the provider is refusing requests on this sign-in
	// (muster #458): the plan's usage window is the case it exists for. It is a
	// state of the GRANT, not of any one session: every session on the
	// subscription is affected at once and they recover together. Absent says
	// nobody reports a limit, never that none exists.
	Quota *GrantQuota `json:"quota,omitempty"`
}

// GrantQuotaState is where a sign-in's usage stands. The set is open on read: a
// client must treat a state it does not know as limited.
type GrantQuotaState string

const (
	// QuotaLimited: sessions on the sign-in are sitting in the runtime's retry loop
	// because the provider keeps refusing their requests. The runtime retries without
	// end, so a session does not fail: it waits, and recovers on its own when the
	// provider lets requests through.
	QuotaLimited GrantQuotaState = "limited"
)

// GrantQuota is the quota state of one sign-in (muster #458).
//
// The signal is what the runtime states, not a cause this service parsed: an
// exhausted plan window and any other persistent refusal look the same to the
// runtime, and Message is the provider's own words for which it was.
type GrantQuota struct {
	State GrantQuotaState `json:"state"`
	// Since is when the first session on the sign-in was seen refused, in this
	// episode; ObservedAt is when the service last saw it still so.
	Since      Timestamp `json:"since"`
	ObservedAt Timestamp `json:"observedAt"`
	// Sessions is how many sessions on the sign-in are refused right now, on the
	// answering machine. Absent when this answer is read from a stored mark
	// rather than from live sessions.
	Sessions *int `json:"sessions,omitempty"`
	// Message is the provider's own message as the runtime reported it, cut to a
	// short length. It is not parsed.
	Message string `json:"message,omitempty"`
}

// ModelsSource says where a RuntimeModels list came from, and so how far a
// client may trust it (api-http.md §3.1, muster #400).
//
// The set is open on read: a client must treat a source it does not know as
// ModelsNone, because a later build may name one this build never heard of.
type ModelsSource string

const (
	// ModelsFromRuntime: the runtime itself listed these, the last time it was
	// asked. A client may offer them as the choices; the create stays the
	// authority.
	ModelsFromRuntime ModelsSource = "runtime"
	// ModelsDeclared: the operator's configuration, or the aliases the runtime
	// documents, named these. The runtime has no list to ask, so a value outside
	// them may still work and a client must keep accepting one.
	ModelsDeclared ModelsSource = "declared"
	// ModelsNone: this runtime cannot say, or has not yet. A client keeps free
	// text.
	ModelsNone ModelsSource = "none"
)

// RuntimeModels is the models block of a RuntimeInfo row (muster #400).
type RuntimeModels struct {
	Source ModelsSource `json:"source"`
	// ReadAt is when the runtime last answered with this list, on the clock of
	// the machine that read it — a peer's value is passed through, not
	// re-stamped. Present only for ModelsFromRuntime: a declared or empty list
	// was not read from anything.
	ReadAt *Timestamp `json:"readAt,omitempty"`
	// Stored is true when this is the read an earlier run of the service made and
	// kept, served until a fresh read replaces it (muster #496). It is an additive
	// marker on a ModelsFromRuntime list — never a source of its own, because a
	// client that does not know a source reads it as ModelsNone — and absent
	// otherwise, so a client that has never heard of it reads the same list it
	// always did. ReadAt is the original read's time, not the restart's.
	Stored bool `json:"stored,omitempty"`
	// IDs are the model ids a create may name, in the runtime's own spelling.
	// Never null; empty when Source is ModelsNone.
	IDs []string `json:"ids"`
	// Labels are display names for ids, keyed by id, so a client can show a
	// readable name instead of the raw id (muster #536).
	// Optional and additive: an id with no entry is shown as its own name, and
	// absent means the same list a client that predates the key always read.
	Labels map[string]string `json:"labels,omitempty"`
	// Makers says who made each model, keyed by id (muster #997), so a client
	// can group a long list. It is the runtime's or its driver's own word, in
	// that spelling. Optional and additive: an id with no entry has a maker
	// this machine does not know.
	Makers map[string]string `json:"makers,omitempty"`
	// Default is the id the runtime uses when a create names none, when this
	// machine can say so with certainty; null otherwise.
	Default *string `json:"default"`
	// Efforts maps each model id to the reasoning-effort values that model
	// accepts, in the runtime's own spelling (muster #657), so a client can
	// offer a level per model instead of a free-text box — the create stays the
	// authority, as it does for IDs. A key present with an empty list means the
	// runtime listed the model and named no effort for it, so it takes none; a
	// key absent means the read did not carry effort names for that model,
	// which a client must treat as "not known", never "takes none". Nil, and
	// absent from the wire, when Source is not ModelsFromRuntime or the read
	// carried no effort names at all (a 2.x read; see catalog.go).
	Efforts map[string][]string `json:"efforts,omitempty"`
	// Input maps each model id to the input modalities the runtime named for it
	// — "text", "image", … (muster #665) — in the runtime's own spelling, in a
	// fixed order the driver imposes (the runtime reports them as an unordered
	// object of booleans), so a client can tell a model that takes images from
	// one that does not before binding a task to it. A key present means the
	// runtime named this model's modalities, so a modality missing from the list
	// is "this model does not take it"; a key absent means the read carried no
	// modality names for that model, which a client must treat as "not known",
	// never as "takes no image". Nil, and absent from the wire, when Source is
	// not ModelsFromRuntime or the read carried no modality names at all (a 2.x
	// read; see catalog.go).
	Input map[string][]string `json:"input,omitempty"`
	// Context maps each model id to the largest input it takes, in tokens, where
	// the runtime reports one (muster #665) — its own input budget where the
	// runtime names one, else its whole window — so a client can tell a model
	// that takes a long context from one that does not before binding a task to
	// it. A key present means the runtime named a positive size for this model;
	// a key absent means the read carried none, which a client must treat as
	// "not known", never as "unbounded" or "zero". Nil, and absent from the
	// wire, when Source is not ModelsFromRuntime or the read carried no sizes at
	// all (a 2.x read; see catalog.go).
	Context map[string]int `json:"context,omitempty"`
}

// Label is the display name for id, or id itself when none was given. A client
// shows it on an option; the id is always what a create or a switch names.
func (m RuntimeModels) Label(id string) string {
	if name := m.Labels[id]; name != "" {
		return name
	}
	return id
}

// NoModels is the answer for a runtime that cannot say which models it takes.
func NoModels() RuntimeModels {
	return RuntimeModels{Source: ModelsNone, IDs: []string{}}
}

// modelTextMax bounds, in bytes, a display name or a maker: both are text a
// runtime or a peer writes. A longer one is left out, never cut short.
const modelTextMax = 200

// Normalized fixes the ways a value can be loosely formed: ids that are nil
// become the empty list (the wire never carries null there), a missing or
// "none" source drops everything else, because a list with no stated origin is
// not one a client may offer, and labels and makers are kept only for an id the
// list names and a value that is neither empty nor over modelTextMax. The maps
// are rebuilt, so a caller's copy can never reach the value it came from.
func (m RuntimeModels) Normalized() RuntimeModels {
	if m.Source == "" || m.Source == ModelsNone {
		return NoModels()
	}
	if m.IDs == nil {
		m.IDs = []string{}
	}
	if len(m.Labels) == 0 && len(m.Makers) == 0 {
		m.Labels, m.Makers = nil, nil
		return m
	}
	known := make(map[string]bool, len(m.IDs))
	for _, id := range m.IDs {
		known[id] = true
	}
	m.Labels, m.Makers = modelText(m.Labels, known), modelText(m.Makers, known)
	return m
}

// modelText is a new map of the entries Normalized keeps, or nil for none.
func modelText(in map[string]string, known map[string]bool) map[string]string {
	out := make(map[string]string, len(in))
	for id, text := range in {
		if text != "" && len(text) <= modelTextMax && known[id] {
			out[id] = text
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Available reports whether the row describes a runtime with a working
// driver. An absent Status is available.
func (r RuntimeInfo) Available() bool { return r.Status != RuntimeUnavailable }

// CredentialLoginState is where a subscription sign-in started over HTTP stands
// (muster #498). The set is open on read: a client must treat a state it does not
// know as not finished.
type CredentialLoginState string

const (
	// LoginPending: the code was issued and nobody has approved it yet.
	LoginPending CredentialLoginState = "pending"
	// LoginApproved: the person approved; the sign-in is stored and the runtime's
	// credentials row now reads it.
	LoginApproved CredentialLoginState = "approved"
	// LoginExpired: nobody approved the code in time. Start again.
	LoginExpired CredentialLoginState = "expired"
	// LoginFailed: the provider refused the sign-in or could not be reached. Reason
	// says which, in a sentence with no token in it.
	LoginFailed CredentialLoginState = "failed"
	// LoginProving: a person approved, the credential is stored, and the service is
	// proving it works by running the engine in the session's own context (muster
	// #617). Approved follows only once that proof passes; a proof that fails lands
	// in failed with Reason saying so. A client reads this as "not finished yet".
	LoginProving CredentialLoginState = "proving"
	// LoginSignedOut: the runtime reported no stored credential at all while
	// answering a sign-in status read. Distinct from failed: nothing broke, there
	// is simply nothing signed in (muster #617).
	LoginSignedOut CredentialLoginState = "signed-out"
	// LoginShadowed: a stored credential exists but it is not the plan sign-in —
	// an API key, or a provider the sign-in route does not manage. Reason names the
	// method the engine reported (muster #617).
	LoginShadowed CredentialLoginState = "shadowed"
)

// CredentialProofState is whether the engine, run in the session's own context,
// accepted the just-stored subscription credential (muster #617). The set is open
// on read: a client must treat a state it does not know as inconclusive.
type CredentialProofState string

const (
	// ProofPassed: the engine answered, so the credential in the session's context
	// works.
	ProofPassed CredentialProofState = "passed"
	// ProofFailed: the engine did not answer, or answered with the credential
	// refused. Reason says which.
	ProofFailed CredentialProofState = "failed"
)

// CredentialProof is the outcome of running the engine once, in a session's own
// context, to prove a subscription sign-in works (muster #617). It carries no
// token: Reason is one sentence, and the engine's own words where it gave any.
type CredentialProof struct {
	// State is whether the engine answered.
	State CredentialProofState `json:"state"`
	// Reason is one sentence for a person, present when State is failed.
	Reason string `json:"reason,omitempty"`
	// At is when the engine was run.
	At *Timestamp `json:"at,omitempty"`
}

// CredentialLogin is the answer of the sign-in routes: what to show a person, and
// where it stands. It never carries a token. URL and Code are present only while
// the login is pending.
type CredentialLogin struct {
	// ID names this attempt; poll it. Absent when a status read names no attempt.
	ID    string               `json:"id,omitempty"`
	State CredentialLoginState `json:"state"`
	// URL is the address to open on any device, and Code what to type there.
	URL  string `json:"url,omitempty"`
	Code string `json:"code,omitempty"`
	// ExpiresAt is when a pending code stops being accepted.
	ExpiresAt *Timestamp `json:"expiresAt,omitempty"`
	// Reason is one sentence for a person, present when State is failed or expired.
	Reason string `json:"reason,omitempty"`
	// NeedsCode is true when the sign-in cannot finish without a code the caller
	// must submit to the attempt (muster #617). The Claude Code subscription
	// sign-in returns an address whose page shows a code to paste back.
	NeedsCode bool `json:"needsCode,omitempty"`
	// AuthMethod is the sign-in method the engine reports it is using (muster
	// #617) — "claude.ai" for a plan sign-in, "apiKey" for a key. Present on a
	// status read; absent when the engine names none.
	AuthMethod string `json:"authMethod,omitempty"`
	// Proof is the last proof run for this attempt, if any (muster #617).
	Proof *CredentialProof `json:"proof,omitempty"`
	// Account names the account a plan sign-in is signed in to, as the engine's
	// own metadata reports it, once known (muster #617). It carries no token.
	Account *RuntimeCredentialAccount `json:"account,omitempty"`
	// AccountID is the id, in the account list, of the account an approved add
	// listed or renewed (muster #794). Absent on every other answer.
	AccountID string `json:"accountId,omitempty"`
}

// CredentialRemoval is the answer of the unlink and sign-out routes (muster #498).
type CredentialRemoval struct {
	Provider string         `json:"provider"`
	Kind     CredentialKind `json:"kind"`
	// Removed is false when there was nothing of that kind to remove: the call is
	// idempotent, so the caller learns which it was here rather than from an error.
	// On a revoking sign-out it is also false when the sign-in is still there.
	Removed bool `json:"removed"`

	// The fields below are set only by a sign-out that revokes the login at the
	// provider (muster #628). A runtime whose sign-out only forgets a stored
	// sign-in sets none of them.

	// AccountID is the id, in the account list, of the account signed out.
	AccountID string `json:"accountId,omitempty"`
	// Account is the address and plan the runtime reported for it before the
	// sign-out. Absent when nobody was signed in.
	Account *RuntimeCredentialAccount `json:"account,omitempty"`
	// LoginKind is what kind of login was revoked.
	LoginKind LoginKind `json:"loginKind,omitempty"`
	// State is where the sign-in stands after the call: signed-out when a new
	// session proved it, shadowed when something else still signs the runtime
	// in, failed when the sign-in is still there.
	State CredentialLoginState `json:"state,omitempty"`
	// Revocation is whether the runtime said the provider confirmed it. Signed
	// out on this machine and revoked at the provider are two facts.
	Revocation RevocationState `json:"revocation,omitempty"`
	// Sessions is how many live sessions were on the account just before. None
	// is moved or closed. Absent when they could not be counted, which is not
	// zero.
	Sessions *int `json:"sessions,omitempty"`
	// StillSignedInBy names the variables the machine's declared session
	// environment hands a session that names no account, so such a session is
	// still signed in by one of them.
	StillSignedInBy []string `json:"stillSignedInBy,omitempty"`
	// Reason says in a sentence anything the fields above do not. It holds no
	// address, path or value.
	Reason string `json:"reason,omitempty"`
}

// LoginKind is what kind of login a revoking sign-out revoked. The set is open.
type LoginKind string

const (
	// LoginKindInteractive is a sign-in a person approved, which renews itself.
	LoginKindInteractive LoginKind = "interactive"
	// LoginKindLongLivedToken is a long-lived token kept as the stored sign-in.
	LoginKindLongLivedToken LoginKind = "long-lived-token"
)

// RevocationState is what is known of a revocation at the provider.
type RevocationState string

const (
	// RevocationConfirmed: the runtime reported the sign-out done.
	RevocationConfirmed RevocationState = "confirmed"
	// RevocationUnconfirmed: it did not say so, and the login may still work
	// until it is revoked at the provider.
	RevocationUnconfirmed RevocationState = "unconfirmed"
)
