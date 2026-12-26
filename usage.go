package fleet

// CredentialKind says which of a provider's two ways in a session runs on
// (muster #458).
type CredentialKind string

const (
	// CredentialSubscription is a sign-in to a plan (a ChatGPT subscription for
	// the openai provider). Every session on it shares the plan's usage windows.
	CredentialSubscription CredentialKind = "subscription"
	// CredentialAPIKey is an API key passed in a session's environment, billed
	// per token.
	CredentialAPIKey CredentialKind = "api-key"
)

// UsageFigures is the arithmetic form of what a runtime reports it spent: four
// token counts, and two figures only some runtimes report. It is what drivers
// add up; the wire forms (Usage and TurnUsage) carry the same six numbers flat.
//
// Every figure is optional. Nil is "not reported", never zero (muster #891): a
// runtime that knows only the size of the context has no sums to give, and a
// zero there would be a false count. The zero value of this type therefore
// reports nothing; Sums builds the figures of a runtime that counts tokens.
//
// Everything here is the RUNTIME's own account of itself (§5.8) — never a
// number this service computed from a price table. Cost in particular is
// whatever the runtime itself said it cost, in the unit it said it in (a
// runtime that reports a price reports US dollars; this type does not
// convert), and is absent for a runtime that reports none.
//
// The pointed-to numbers are never written through: Add and Sub return new ones.
type UsageFigures struct {
	// Input is tokens the model read that were not served from a cache.
	Input *int64
	// Output is tokens the model wrote, as the runtime counts them. Where a
	// runtime counts its reasoning tokens inside this figure (Reasoning is then
	// absent) they are in here; where it counts them apart, they are not.
	Output *int64
	// CacheRead is tokens served from the runtime's prompt cache.
	CacheRead *int64
	// CacheWrite is tokens written into the runtime's prompt cache.
	CacheWrite *int64
	// Reasoning is reasoning tokens the runtime reports SEPARATELY from Output,
	// ADDITIONAL to it. Nil when the runtime does not split them out — which is
	// not "zero reasoning": it may be counted inside Output.
	Reasoning *int64
	// Cost is what the runtime itself reports the requests cost. Nil when it
	// reports none, never zero for "unknown".
	Cost *float64
}

// Sums returns figures that report all four token counts, a zero among them
// included: the runtime counted, and counted nothing.
func Sums(input, output, cacheRead, cacheWrite int64) UsageFigures {
	return UsageFigures{Input: &input, Output: &output, CacheRead: &cacheRead, CacheWrite: &cacheWrite}
}

// Add returns the sum of u and o. A figure is present in the result when either
// side has one: a figure one side lacked contributes nothing rather than
// erasing the other's.
func (u UsageFigures) Add(o UsageFigures) UsageFigures {
	return UsageFigures{
		Input:      addFigure(u.Input, o.Input),
		Output:     addFigure(u.Output, o.Output),
		CacheRead:  addFigure(u.CacheRead, o.CacheRead),
		CacheWrite: addFigure(u.CacheWrite, o.CacheWrite),
		Reasoning:  addFigure(u.Reasoning, o.Reasoning),
		Cost:       addFigure(u.Cost, o.Cost),
	}
}

// Sub returns the figures in u that are not in o, for a driver that holds a
// running total and the total as of an earlier moment. A figure u lacks stays
// absent. Results are clamped at zero: a runtime that rewrote a record downward
// is not a negative spend.
func (u UsageFigures) Sub(o UsageFigures) UsageFigures {
	return UsageFigures{
		Input:      subFigure(u.Input, o.Input),
		Output:     subFigure(u.Output, o.Output),
		CacheRead:  subFigure(u.CacheRead, o.CacheRead),
		CacheWrite: subFigure(u.CacheWrite, o.CacheWrite),
		Reasoning:  subFigure(u.Reasoning, o.Reasoning),
		Cost:       subFigure(u.Cost, o.Cost),
	}
}

// IsZero reports whether no count is above zero and no optional figure is
// present. A turn with no usage at all is not worth a block.
func (u UsageFigures) IsZero() bool {
	zero := func(n *int64) bool { return n == nil || *n == 0 }
	return zero(u.Input) && zero(u.Output) && zero(u.CacheRead) && zero(u.CacheWrite) &&
		u.Reasoning == nil && u.Cost == nil
}

func addFigure[T int64 | float64](a, b *T) *T {
	if a == nil && b == nil {
		return nil
	}
	var s T
	if a != nil {
		s = *a
	}
	if b != nil {
		s += *b
	}
	return &s
}

func subFigure[T int64 | float64](a, b *T) *T {
	if a == nil {
		return nil
	}
	v := *a
	if b != nil {
		v -= *b
	}
	v = max(v, 0)
	return &v
}

// sameFigure reports whether two optional figures say the same: both absent, or
// both present and equal. An absent figure and a reported zero differ.
func sameFigure[T int64 | float64](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Usage is what a session has spent, as its runtime reports it (muster #285).
//
// # Cumulative, and the SUM of every step
//
// The figures are the total over every request the runtime made for this
// session, not the last request's. A runtime reports usage per request (a turn
// is many requests: one per tool round), and reading only the last understates
// a run by an order of magnitude — measured 2–20×, in one run 63 thousand
// logged against 1.19 million true. A driver sums every step.
//
// # Absent is "not yet known", never zero
//
// A driver declaring DriverCapabilities.ReportsUsage that has not read a figure
// yet — no record found, nothing recorded — leaves the block off. Zero is a
// finding: the runtime reported, and nothing was spent. The six figures follow
// the same rule field by field: absent means the runtime does not report that
// figure, and a client must not read it as nothing spent. A runtime that knows
// only the size of the context gives a block with Context and no sums at all
// (muster #891).
//
// # Only what the runtime reports
//
// Nothing here is derived from a price table, and a driver that would have to
// guess a cost leaves Cost off. Tokens and cost are the runtime's account of
// itself (§5.8), not content the session produced.
type Usage struct {
	Input      *int64   `json:"input,omitempty"`
	Output     *int64   `json:"output,omitempty"`
	CacheRead  *int64   `json:"cacheRead,omitempty"`
	CacheWrite *int64   `json:"cacheWrite,omitempty"`
	Reasoning  *int64   `json:"reasoning,omitempty"`
	Cost       *float64 `json:"cost,omitempty"`

	// Credential is which account these figures were spent on (muster #458), for a
	// session whose provider can be reached two ways: the subscription sign-in the
	// service renews (a plan whose usage window every session on it shares), or an
	// API key billed per token. The two are separate accounts with separate
	// metering, so a consumer summing cost across sessions keeps them apart.
	//
	// It is the credential the SERVICE gave the session at its start, decided by
	// the operator's rule or the documented default, not something read back out
	// of the runtime. Absent means the session was given no credential this
	// service chooses between (the provider has one way in, or the session runs on
	// a provider this service does not hold a sign-in for) — never "unknown". The
	// set is open on read: a client treats a kind it does not know as a third
	// account.
	Credential CredentialKind `json:"credential,omitempty"`

	// Source says how the driver learned the figures: observed from a
	// structured API, inferred from a record the runtime writes to disk. The
	// same closed set as SessionState.Confidence, for the same reason.
	Source Confidence `json:"source"`

	// AsOf is the moment of the runtime's own newest entry counted in these
	// figures — not the time this service read them. A reader seeing figures
	// that stopped moving can tell a session that stopped spending from a reader
	// that stopped reading.
	AsOf Timestamp `json:"asOf"`

	// LastTurn is the same figures for the most recent COMPLETED turn, so a
	// consumer attributing spend to turns reads it off the state it already
	// receives — a turn ending moves the cumulative figures and this together,
	// in one session.state event. Absent until a turn has completed, and whenever
	// the driver cannot tell where a turn begins.
	LastTurn *TurnUsage `json:"lastTurn,omitempty"`

	// Context is how large the context the session is carrying was at its most
	// recent request (muster #313). The cumulative figures and LastTurn are
	// sums over many requests, so neither is that size and a client cannot
	// derive it from them. Absent means not yet known — no request has been
	// read, the runtime does not record per-request figures, or the read
	// failed — never a zero size; DriverCapabilities.ReportsContext says
	// whether it can ever arrive.
	Context *ContextSize `json:"context,omitempty"`
}

// ContextSize is the size of the context the newest single request carried, as
// the runtime recorded it (muster #313).
//
// # One request, not a sum
//
// Tokens is what that ONE request read: its uncached input plus what it read
// from the cache plus what it wrote to the cache. A turn of twenty requests
// sums to roughly twenty times this, which is why Usage.LastTurn cannot stand
// in for it. A runtime that writes one message as several record entries
// repeats the message's usage on each; a driver counts a message once.
//
// # Only what the runtime states
//
// Window is the model's context window only when the runtime's own record
// states it, and null otherwise. This service keeps no table of model windows:
// it would go stale, and it would not be the runtime's account of itself
// (§5.8). A client that wants a ratio brings its own window.
//
// No threshold and no "full" judgement lives here; that is a client's policy.
// Nothing here is content — a count, a model name and a timestamp.
type ContextSize struct {
	// Tokens is input + cache read + cache write of the newest distinct request.
	Tokens int64 `json:"tokens"`
	// Window is the model's context window in tokens when the runtime's record
	// states it, and an explicit null when it does not. Never a guess.
	Window *int64 `json:"window"`
	// Model is the model that request ran on, as the runtime recorded it.
	// Absent when the entry named none.
	Model string `json:"model,omitempty"`
	// At is that entry's own timestamp, not the time this service read it.
	At Timestamp `json:"at"`
}

// TurnUsage is the usage of one completed turn: every request between the
// previous turn's end and this one's (muster #285).
type TurnUsage struct {
	// At is when the runtime recorded the turn as finished.
	At         Timestamp `json:"at"`
	Input      *int64    `json:"input,omitempty"`
	Output     *int64    `json:"output,omitempty"`
	CacheRead  *int64    `json:"cacheRead,omitempty"`
	CacheWrite *int64    `json:"cacheWrite,omitempty"`
	Reasoning  *int64    `json:"reasoning,omitempty"`
	Cost       *float64  `json:"cost,omitempty"`
}

// Figures returns the arithmetic form of u's cumulative figures.
func (u Usage) Figures() UsageFigures {
	return UsageFigures{u.Input, u.Output, u.CacheRead, u.CacheWrite, u.Reasoning, u.Cost}
}

// Figures returns the arithmetic form of t's figures.
func (t TurnUsage) Figures() UsageFigures {
	return UsageFigures{t.Input, t.Output, t.CacheRead, t.CacheWrite, t.Reasoning, t.Cost}
}

// NewUsage builds the cumulative block from summed figures.
func NewUsage(f UsageFigures, source Confidence, asOf Timestamp, last *TurnUsage) *Usage {
	return &Usage{
		Input: f.Input, Output: f.Output, CacheRead: f.CacheRead, CacheWrite: f.CacheWrite,
		Reasoning: f.Reasoning, Cost: f.Cost, Source: source, AsOf: asOf, LastTurn: last,
	}
}

// NewTurnUsage builds one turn's figures.
func NewTurnUsage(f UsageFigures, at Timestamp) *TurnUsage {
	return &TurnUsage{
		At: at, Input: f.Input, Output: f.Output, CacheRead: f.CacheRead, CacheWrite: f.CacheWrite,
		Reasoning: f.Reasoning, Cost: f.Cost,
	}
}

// sameUsage compares two usage blocks for MateriallyDiffers. Figures only move
// when a request completes, so this fires at most once per request — not per
// repaint — and a consumer summing off the feed needs every one of them.
func sameUsage(a, b *Usage) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !sameFigures(a.Figures(), b.Figures()) {
		return false
	}
	if a.Source != b.Source || a.Credential != b.Credential {
		return false
	}
	if (a.LastTurn == nil) != (b.LastTurn == nil) {
		return false
	}
	if a.LastTurn != nil && (!a.LastTurn.At.Equal(b.LastTurn.At) ||
		!sameFigures(a.LastTurn.Figures(), b.LastTurn.Figures())) {
		return false
	}
	return sameContext(a.Context, b.Context)
}

// sameContext compares the context size on two usage blocks. At alone moving is
// not a change, for the reason AsOf alone is not: a request that left the size
// exactly where it was still moved the cumulative figures, which fire.
func sameContext(a, b *ContextSize) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Tokens != b.Tokens || a.Model != b.Model {
		return false
	}
	return (a.Window == nil) == (b.Window == nil) && (a.Window == nil || *a.Window == *b.Window)
}

func sameFigures(a, b UsageFigures) bool {
	return sameFigure(a.Input, b.Input) && sameFigure(a.Output, b.Output) &&
		sameFigure(a.CacheRead, b.CacheRead) && sameFigure(a.CacheWrite, b.CacheWrite) &&
		sameFigure(a.Reasoning, b.Reasoning) && sameFigure(a.Cost, b.Cost)
}
