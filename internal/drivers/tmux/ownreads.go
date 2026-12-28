package tmux

import (
	"context"
	"slices"

	fleet "github.com/futurelastic/muster"
)

// muster #960: a command on the service's own server, run as its own process.
//
// This server carries every session, so what a read of it answers when it does
// not answer matters more than for the default server: a listing must come back
// by its caller's deadline, and must never read as empty.
//
//   - A read goes through ownReads, the same gate the default server has
//     (defaultreads.go): the caller leaves at its deadline, the client is not
//     killed, and no more than the cap wait on a stopped server however many
//     reads are made. Unlike there, nothing is refused early because a read has
//     been abandoned: one slow client would take the whole machine with it, so a
//     read waits for a place until its own deadline.
//   - A screen capture takes no place: it hands back what it had printed when it
//     is killed, which the listing uses, and a gated read cannot. It gives up on
//     the pipe after its deadline, like any read.
//   - A refusal (`no server running on <path>`) is believed only with the proof
//     the default server's needs. The captures and the changes that are killed
//     still take places in a stopped server's accept queue, and a full one says
//     the same words.

// ownUnreadMessage is what a caller is told.
const ownUnreadMessage = "the terminal multiplexer did not answer, so what it holds is not known"

// ownUnreadError is a read of the service's own server that did not happen. It
// carries no *exec.ExitError and names no session, so no reader takes it for
// "empty" or "no such session". errors.As finds the *fleet.Error to answer with,
// and errors.Is finds how the context ended, when it did.
type ownUnreadError struct {
	ended  error
	answer *fleet.Error
}

func (e *ownUnreadError) Error() string {
	if e.ended != nil {
		return e.answer.Message + " (" + e.ended.Error() + ")"
	}
	return e.answer.Message
}

func (e *ownUnreadError) Unwrap() []error {
	if e.ended != nil {
		return []error{e.answer, e.ended}
	}
	return []error{e.answer}
}

func (d *Driver) ownUnread(ctx context.Context) error {
	return &ownUnreadError{ended: ctx.Err(), answer: &fleet.Error{
		Kind:      fleet.ErrorUnreachable,
		Machine:   d.machine,
		Message:   ownUnreadMessage,
		Retryable: true,
	}}
}

// runOwn runs one invocation of the multiplexer binary on the service's own
// server; args already names it.
func (d *Driver) runOwn(ctx context.Context, name string, args []string) ([]byte, error) {
	if !onlyReads(args) {
		out, err := d.rawRun(ctx, name, args...)
		return out, d.judgeRefusedChange(ctx, err)
	}
	// A context already over starts no client: the runner says how it ended.
	if ctx.Err() != nil {
		return d.rawRun(ctx, name, args...)
	}
	if slices.Contains(args, readCaptureCommand) {
		return d.rawRun(forDefaultServer(ctx, args), name, args...)
	}
	// The gate hands the client no deadline of its own, so a caller with none is
	// given the driver's.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d.deadline)
		defer cancel()
	}
	a, answered := d.ownReads.read(ctx, false, d.now, args,
		func(runCtx context.Context) ([]byte, error) { return d.rawRun(runCtx, name, args...) })
	if !answered {
		return nil, d.ownUnread(ctx)
	}
	if path, refused := noServerRunningPath(a.err); refused {
		rctx, cancel := context.WithTimeout(ctx, defaultRefusalEvidenceTimeout)
		defer cancel()
		if !d.serverGone(rctx, path) {
			return nil, d.ownUnread(ctx)
		}
	}
	return a.out, a.err
}
