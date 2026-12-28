package tmux

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	fleet "github.com/futurelastic/muster"
)

// muster #828: what a command that changes something answers when the
// multiplexer does not.
//
// A client hands its output to the server, so a stopped server keeps the pipe
// open after the client has been killed at its deadline, and reading the output
// waited for the server. Such a command is now given up on the same way a read
// of the default server is (WaitDelay), and its answer is decided in one place,
// from how the client ended:
//
//   - it never started: nothing was asked, and the error stands as it was;
//   - it exited 0: it worked, whatever else went wrong around its output, so it
//     is never reported as failed or unknown;
//   - it exited non-zero with the multiplexer's own words: refused;
//   - anything else (killed by a signal, ended with its context and saying
//     nothing, or the server going away under it): unanswered. It may have
//     taken effect, and may still do so: a stopped server runs what a killed
//     client had already sent once it runs again.
//
// One refusal is not taken at its word: `no server running on <path>` is also
// what a stopped server with a full accept queue says, so it is believed only
// with the evidence a read needs (judgeRefusedChange, muster #960).
//
// Reads are not decided here: a read of the default server has its own rule
// (defaultreads.go, muster #868), and so has one of the service's own
// (ownreads.go, muster #960).

// unansweredMessage is what a caller is told. It travels alone on the wire
// (writeDriverError sends the typed error, not what wraps it), so it says
// everything a caller needs.
const unansweredMessage = "the terminal multiplexer gave no answer, so whether this took effect is " +
	"not known; it may still take effect once the multiplexer answers again. Read the session before " +
	"repeating it"

type changeKey struct{}

// asChange marks ctx as running a command that changes something.
func asChange(ctx context.Context) context.Context {
	return context.WithValue(ctx, changeKey{}, true)
}

func isChange(ctx context.Context) bool {
	v, _ := ctx.Value(changeKey{}).(bool)
	return v
}

// mayChange reports whether one invocation of the multiplexer binary can change
// anything. "-V" asks no server.
func mayChange(args []string) bool {
	rest := args[globalFlagLen(args):]
	if len(rest) > 0 && rest[0] == "-V" {
		return false
	}
	return !onlyReads(args)
}

// unansweredError is a change the multiplexer did not answer. errors.As finds
// the client's own *exec.ExitError and the *fleet.Error to answer with, and
// errors.Is finds how the context ended, when it did.
type unansweredError struct {
	cause  error
	ended  error
	answer *fleet.Error
}

func (e *unansweredError) Error() string { return e.answer.Message + " (" + e.cause.Error() + ")" }

func (e *unansweredError) Unwrap() []error {
	errs := []error{e.cause, e.answer}
	if e.ended != nil {
		errs = append(errs, e.ended)
	}
	return errs
}

func isUnanswered(err error) bool {
	var unanswered *unansweredError
	return errors.As(err, &unanswered)
}

// unansweredAsReceipt turns an unanswered change into the receipt a delivery
// verb already has for it: `unknown`, never an error a caller reads as "nothing
// happened".
func unansweredAsReceipt(receipt fleet.DeliveryReceipt, err error) (fleet.DeliveryReceipt, error) {
	if !isUnanswered(err) {
		return receipt, err
	}
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown, Reason: err.Error()}, nil
}

// changeAnswer decides what a change that ended in err answers, from the state
// of its client: nil state when it never started.
func changeAnswer(ctx context.Context, state *os.ProcessState, err error) error {
	switch {
	case state == nil:
		return err
	case state.Success():
		return nil
	case state.Exited() && !unansweredWords(ctx, err):
		return err
	}
	return unanswered(ctx, err)
}

// unanswered is the answer to a change that may or may not have taken effect.
func unanswered(ctx context.Context, cause error) error {
	return &unansweredError{
		cause: cause,
		ended: ctx.Err(),
		answer: &fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Reason:    fleet.ReasonOutcomeUnknown,
			Message:   unansweredMessage,
			Retryable: true,
		},
	}
}

// errRefusalUnproven is the cause of a refusal that nothing bears out. It says
// nothing a reader takes for "empty" or "no such session": it carries no
// *exec.ExitError, so noSessionsListed is false for it.
var errRefusalUnproven = errors.New("the multiplexer refused the connection, and its socket is not shown to be gone")

// judgeRefusedChange decides what a change that failed with err answers. A `no
// server running on <path>` refusal stands only if the server is shown to be
// gone (defaultgone.go); otherwise the change is unanswered, so a close of a
// session on a stopped server never reads as "no such session" (muster #960).
// Every other error stands as it was.
func (d *Driver) judgeRefusedChange(ctx context.Context, err error) error {
	path, refused := noServerRunningPath(err)
	if !refused || isUnanswered(err) {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, defaultRefusalEvidenceTimeout)
	defer cancel()
	if d.serverGone(rctx, path) {
		return err
	}
	return unanswered(ctx, errRefusalUnproven)
}

// unansweredWords reports whether a client that exited non-zero nevertheless
// gave no answer: the server went away under it, or (where a kill is an exit
// status, as on Windows) its context ended and it said nothing.
func unansweredWords(ctx context.Context, err error) bool {
	var said string
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		said = strings.ToLower(strings.TrimSpace(string(exitErr.Stderr)))
	}
	if said == "" {
		return ctx.Err() != nil
	}
	return strings.Contains(said, "server exited") || strings.Contains(said, "lost server")
}

// installChangeMarker marks every invocation of the multiplexer binary that may
// change something, so that runExec bounds it and judges its answer, and names
// this machine in an unanswered one. It is installed over the whole chain, so
// the mark reaches the runner by every path.
func (d *Driver) installChangeMarker() {
	inner := d.run
	d.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name != d.bin || !mayChange(args) {
			return inner(ctx, name, args...)
		}
		out, err := inner(asChange(ctx), name, args...)
		var unanswered *unansweredError
		if errors.As(err, &unanswered) {
			unanswered.answer.Machine = d.machine
		}
		return out, err
	}
}
