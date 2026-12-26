package driver

import "context"

// Fleet-Name-Moved relay (muster #871).
//
// When a service answers a call that addressed a session by an earlier name, the
// name it used is not the session's present one. A caller that keeps a link or a
// bookmark wants to learn the new name, and a reply body is not always there to
// carry it — a `202` from a verb, a stream of turns, a refused stale-name. The
// header does, on every answer, and a PEER that relayed the call must pass the
// owner's value through rather than invent one of its own.
//
// The value travels on the context exactly the way a driver phase does
// (phases.go), for the same reason: the service that owns the session notes it
// from the driver that knows, without the driver importing the layer above it,
// and a context with no callback makes NoteNameMoved a no-op so it can never
// change what a driver does.

// MaxNameMovedBytes bounds the Fleet-Name-Moved value (muster #871). It is the
// size of the ENCODED form (the service writes the name percent-encoded as UTF-8,
// so a name with a non-ASCII marker grows): the owner sends no header above it,
// and a relaying peer ignores one above it. It sits far above the 512-byte
// address limit a send already refuses, whose encoding stays under this bound.
const MaxNameMovedBytes = 8192

type nameMovedFunc func(string)

type nameMovedKey struct{}

// WithNameMoved returns ctx carrying fn, so NoteNameMoved under it reports a
// name the owner moved away from. A nil fn leaves ctx unchanged.
func WithNameMoved(ctx context.Context, fn func(string)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, nameMovedKey{}, nameMovedFunc(fn))
}

// NoteNameMoved reports name, the session's present name, to whatever callback
// ctx carries. It does nothing when ctx carries none, and it ignores an empty or
// oversized value here as well as at the header, so no caller has to remember
// the bound.
func NoteNameMoved(ctx context.Context, name string) {
	if name == "" || len(name) > MaxNameMovedBytes {
		return
	}
	fn, ok := ctx.Value(nameMovedKey{}).(nameMovedFunc)
	if !ok || fn == nil {
		return
	}
	fn(name)
}
