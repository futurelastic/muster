package tmux

import (
	"context"
	"fmt"

	"github.com/futurelastic/muster/internal/sessionslice"
)

// muster #706: which control group the multiplexer server lives in.
//
// The server holds every session's processes, and it is started by whichever
// client first needs it: its control group is that client's. Left alone it is
// this service's own, so the sessions compete with the service for the CPU. So
// the one `new-session` that would start a server is run through the session
// slice.
//
// A create into a server that is already running starts no server, and is made
// exactly as before. A server that was running before the slice existed stays
// where it is until a server is next started; `muster doctor` says so.

// WithSessionSlice starts the multiplexer server, when this driver is the one to
// start it, in l's slice. Nil places nothing.
func WithSessionSlice(l *sessionslice.Launcher) Option {
	return func(d *Driver) { d.slice = l }
}

// newSession runs a new-session for the session called name, through the slice
// when it is the call that starts the server.
//
// A slice that turns the start down costs nothing: where the placed call failed
// and there is no such session, the plain call is made once in its place. Where
// there is one, or that cannot be told, the placed call's own error stands,
// marked errStartUnsure so the create keeps its key (muster #757), and a context
// that has ended asks the multiplexer nothing more.
func (d *Driver) newSession(ctx context.Context, name string, args []string) ([]byte, error) {
	if d.slice == nil {
		return d.run(ctx, d.bin, args...)
	}
	if running, err := d.serverRunning(ctx); err != nil || running || !d.slice.Ready(ctx) {
		return d.run(ctx, d.bin, args...)
	}
	prefix := d.slice.Prefix("muster session server")
	if len(prefix) == 0 {
		return d.run(ctx, d.bin, args...)
	}
	// The server is named here: the runner adds it only to a call of the
	// multiplexer binary itself (installServerBase), and this is not one.
	placed := append(append([]string(nil), prefix[1:]...), d.bin)
	placed = append(placed, serverArgv(d.server, args)...)
	// muster #828: marked here, since the marker knows the multiplexer binary only.
	out, err := d.run(asChange(ctx), prefix[0], placed...)
	if err == nil || ctx.Err() != nil || isUnanswered(err) {
		return out, err
	}
	_, has := d.run(ctx, d.bin, "has-session", "-t", "="+name)
	// After a refusal there is usually no server at all, which the multiplexer
	// says in other words than "no such session".
	if ctx.Err() == nil && has != nil && (noSessionsListed(has) || namesNoSuchSession(has)) {
		return d.run(ctx, d.bin, args...)
	}
	return out, fmt.Errorf("%w: %w", errStartUnsure, err)
}
