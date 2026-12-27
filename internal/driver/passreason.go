package driver

import "context"

// Who asked for a pass over the multiplexer's panes (muster #730).
//
// A listing pass is the most frequent thing a pane-reading driver does, and it
// was recorded as one figure with no caller: the event stream, the hold loop, the
// lane pass and the closer could not be told apart. The reason travels on the
// context, like the request phases (phases.go), so no driver method changes shape
// for it and a driver with nothing to count ignores it.
//
// The set is closed, so the metric it keys has a bounded number of rows.
type PassReason string

const (
	PassList      PassReason = "list"      // a session listing
	PassState     PassReason = "state"     // one session's state read
	PassStream    PassReason = "stream"    // the event stream
	PassSweep     PassReason = "sweep"     // the service's own sweep for sessions that ended unobserved
	PassHold      PassReason = "hold"      // the loop that delivers held messages
	PassCloser    PassReason = "closer"    // the auto-closer
	PassProbe     PassReason = "probe"     // finding which driver or process is a session's
	PassRecord    PassReason = "record"    // reading a session's conversation record
	PassSend      PassReason = "send"      // delivering input, and every read made for it
	PassVerb      PassReason = "verb"      // another action on a session: respond, key, interrupt, rename, close …
	PassLane      PassReason = "lane"      // the delivery module lanes
	PassCreate    PassReason = "create"    // creating a session
	PassReconcile PassReason = "reconcile" // the start-up reconcile
	PassRelaunch  PassReason = "relaunch"  // a paced relaunch run (muster #714)
	PassResume    PassReason = "resume"    // a usage-limit resume run (muster #623)
	PassAccount   PassReason = "account"   // looking for the account-changed dialog (muster #735)
	PassOther     PassReason = "other"     // a reason this list does not have
)

var passReasons = map[PassReason]bool{
	PassList: true, PassState: true, PassStream: true, PassHold: true,
	PassCloser: true, PassProbe: true, PassRecord: true, PassSend: true,
	PassVerb: true, PassLane: true, PassCreate: true, PassReconcile: true,
	PassRelaunch: true, PassResume: true, PassSweep: true, PassOther: true,
	PassAccount: true,
}

type passReasonKey struct{}

// WithPassReason returns ctx naming r as the reason for the passes made under it.
// The first name wins: a context that already carries one is returned as it is,
// because the outermost caller is the one the question is about. A state read
// made by the hold loop is the hold loop's pass, not a state read's.
func WithPassReason(ctx context.Context, r PassReason) context.Context {
	if _, ok := ctx.Value(passReasonKey{}).(PassReason); ok {
		return ctx
	}
	return context.WithValue(ctx, passReasonKey{}, r)
}

// PassReasonOf is the reason a pass under ctx is recorded under: the one ctx
// carries, else def. A reason outside the closed set is PassOther.
func PassReasonOf(ctx context.Context, def PassReason) PassReason {
	r, ok := ctx.Value(passReasonKey{}).(PassReason)
	if !ok {
		r = def
	}
	if !passReasons[r] {
		return PassOther
	}
	return r
}
