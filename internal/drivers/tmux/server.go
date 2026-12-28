package tmux

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// muster #545: which multiplexer server the sessions live on.
//
// A multiplexer client given no -L/-S follows $TMUX (the server's socket path,
// which the server puts in every pane's environment) and otherwise falls back
// to the DEFAULT server. A driver that runs its sessions on the default server
// therefore hands every agent in a pane a one-word way to end every session:
// a bare `tmux kill-server`. One such command did, on a machine running about
// fifty sessions.
//
// Two halves close it, and neither does alone:
//
//   - the server: every invocation this driver makes names a server of its own
//     (WithServer, `-L <name>`), and so does the attach command it hands out,
//     so the default server is no longer where the sessions live;
//   - the address: the process started in a pane does not inherit TMUX or
//     TMUX_PANE (environment.go), so a bare command inside a pane has no
//     socket path to follow.
//
// Sessions that were started before the update are still on the default
// server, and a pane id (%N) belongs to one server — the same id names a
// different pane on each. So while the default server still holds sessions the
// driver reads both, and tells them apart in one place:
//
//   - the panes of the default server carry a qualified id, "%dN" for its
//     "%N" (qualifyDefaultPane). The named server's ids stay plain, so once
//     the default server is empty nothing about an id differs from before.
//   - the router (installServerRoute) looks at the target of each command,
//     strips the qualification, and sends the command to the server it names.
//     A session NAME is routed through the set of names last seen on the
//     default server; a name it does not know is a named-server session.
//
// A driver built without WithServer keeps the old behaviour exactly: no -L, no
// router, ids as the multiplexer prints them.

// defaultPanePrefix qualifies a pane id of the default server: "%5" is "%d5".
// It keeps the leading "%" that pane-id checks look for, and a stray
// unqualified use of it is refused by the multiplexer ("can't find pane")
// rather than reaching the other server's pane of the same number.
const defaultPanePrefix = "%d"

// WithServer names the multiplexer server this driver runs its sessions on
// (`-L name`). The empty name keeps the multiplexer's default server.
func WithServer(name string) Option {
	return func(d *Driver) { d.server = strings.TrimSpace(name) }
}

// Server is the name of the server this driver's sessions run on, or "" for
// the multiplexer's default server.
func (d *Driver) Server() string { return d.server }

type serverTag int

const (
	tagNamed serverTag = iota + 1
	tagDefault
)

type serverTagKey struct{}

// withServerTag marks every command made under ctx that names no target as
// meant for one server. A command with a target is routed by the target.
func withServerTag(ctx context.Context, t serverTag) context.Context {
	return context.WithValue(ctx, serverTagKey{}, t)
}

func serverTagOf(ctx context.Context) serverTag {
	t, _ := ctx.Value(serverTagKey{}).(serverTag)
	return t
}

// qualifyDefaultPane turns a default-server pane id into the driver's own.
func qualifyDefaultPane(id string) string {
	if strings.HasPrefix(id, "%") && !strings.HasPrefix(id, defaultPanePrefix) {
		return defaultPanePrefix + id[1:]
	}
	return id
}

// unqualifyPane is the inverse: the id the default server knows.
func unqualifyPane(s string) (string, bool) {
	if len(s) > len(defaultPanePrefix) && strings.HasPrefix(s, defaultPanePrefix) &&
		allDigits(s[len(defaultPanePrefix):]) {
		return "%" + s[len(defaultPanePrefix):], true
	}
	return s, false
}

// ownsPane reports whether a listing made under t speaks for this pane: a listing
// of one server says nothing about the other's. The zero tag is a driver with one
// server, which speaks for every pane.
func (t serverTag) ownsPane(id string) bool {
	if t == 0 {
		return true
	}
	_, onDefault := unqualifyPane(id)
	return onDefault == (t == tagDefault)
}

// unqualifiedPaneID is a pane id as the multiplexer printed it, whichever
// server it came from (used where two records of one pane are compared).
func unqualifiedPaneID(s string) string {
	if p, ok := unqualifyPane(s); ok {
		return p
	}
	return s
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// globalFlagLen is how many leading arguments are the multiplexer's global
// "-L name" server selection, which sits before the sub-command.
func globalFlagLen(args []string) int {
	n := 0
	for n+1 < len(args) && args[n] == "-L" {
		n += 2
	}
	return n
}

// defaultServerState is what the driver knows of the default server.
type defaultServerState struct {
	// drained latches once the default server has been seen empty or absent: it
	// is then never read again by this process, so a machine that has none (every
	// fresh install) pays nothing, and a machine that had some pays until the
	// last of them ends.
	drained atomic.Bool
	// names is the set of session names last seen on the default server.
	names atomic.Pointer[map[string]bool]
}

func (s *defaultServerState) hasName(name string) bool {
	m := s.names.Load()
	if m == nil {
		return false
	}
	return (*m)[name]
}

// renamed follows a rename of a default-server session, so a send to the new
// name before the next listing still reaches it.
func (s *defaultServerState) renamed(from, to string) {
	m := s.names.Load()
	if m == nil || !(*m)[from] {
		return
	}
	next := make(map[string]bool, len(*m))
	for k := range *m {
		if k != from {
			next[k] = true
		}
	}
	next[to] = true
	s.names.Store(&next)
}

// setNames replaces the set of default-server session names.
func (s *defaultServerState) setNames(names map[string]bool) { s.names.Store(&names) }

// defaultUnreadError says the service's own server was listed and the default
// one was not (muster #857), so the rows that come with it are all of the
// first's sessions and none of the second's. A caller that does not look for it
// fails as on any listing error. One that does may use the rows, and may judge
// nothing gone by what is not in them: an unread server's sessions are unknown.
type defaultUnreadError struct{ err error }

func (e *defaultUnreadError) Error() string {
	return "the default multiplexer server could not be listed, so its sessions are unknown: " + e.err.Error()
}

func (e *defaultUnreadError) Unwrap() error { return e.err }

func isDefaultUnread(err error) bool {
	var unread *defaultUnreadError
	return errors.As(err, &unread)
}

// foundDespiteUnread drops that error for a caller that asked about one session
// and was given its row. A session not in the rows keeps the error: it may be on
// the server that was not read, so it is not "no such session".
func foundDespiteUnread(rows []paneRow, id string, err error) error {
	if isDefaultUnread(err) {
		for _, r := range rows {
			if r.session == id {
				return nil
			}
		}
	}
	return err
}

// routeArgs decides which server one invocation is for and, for the default
// server, returns its arguments with the pane qualification removed. A chain of
// commands (separated by ";") goes to one server: a chain that names targets on
// both is refused, because no single invocation can run it.
func (d *Driver) routeArgs(ctx context.Context, args []string) (toDefault bool, stripped []string, err error) {
	stripped = make([]string, len(args))
	copy(stripped, args)

	seen := tagDefault + 1 // none seen yet
	note := func(t serverTag) error {
		if seen == tagDefault+1 {
			seen = t
			return nil
		}
		if seen != t {
			return fmt.Errorf("tmux: one invocation names targets on both multiplexer servers")
		}
		return nil
	}
	for i := globalFlagLen(args); i < len(args); i++ {
		switch args[i] {
		case "-l", "--":
			// What follows is literal text for the pane, which may itself be "-t".
			// A chain continues after the next ";" only.
			for i < len(args) && args[i] != ";" {
				i++
			}
			continue
		case "-t":
			if i+1 >= len(args) {
				continue
			}
			i++
			val := args[i]
			if p, ok := unqualifyPane(val); ok {
				stripped[i] = p
				if e := note(tagDefault); e != nil {
					return false, nil, e
				}
				continue
			}
			// "=name" pins an exact name; "=name:" the same, as a window target.
			name := strings.TrimSuffix(strings.TrimPrefix(val, "="), ":")
			if d.def.hasName(name) {
				if e := note(tagDefault); e != nil {
					return false, nil, e
				}
				continue
			}
			if strings.HasPrefix(val, "%") {
				// A plain pane id is the named server's.
				if e := note(tagNamed); e != nil {
					return false, nil, e
				}
				continue
			}
			if e := note(tagNamed); e != nil {
				return false, nil, e
			}
		}
	}
	switch {
	case seen == tagDefault:
		return true, stripped, nil
	case seen == tagNamed:
		return false, args, nil
	}
	// No target: the call's own tag says, and a call with none is the named server's.
	return serverTagOf(ctx) == tagDefault, stripped, nil
}

// installServerBase makes every invocation of the multiplexer binary name the
// driver's server and runs it through runOwn (ownreads.go, muster #960). Called
// before the command channel is installed, so the channel's own fallback exec
// carries both; the channel's clients attach with the name as well
// (dialCmdReal).
func (d *Driver) installServerBase() {
	base := d.run
	d.rawRun = base
	server := d.server
	d.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name != d.bin {
			return base(ctx, name, args...)
		}
		if server != "" {
			args = append([]string{"-L", server}, args...)
		}
		return d.runOwn(ctx, name, args)
	}
}

type pinnedServerKey struct{}

// pinnedToServer tags ctx with a server and has the route send the call there
// and nowhere else (muster #688). The route otherwise reads the server off the
// target, and asks the default one again when the service's own has no session
// by the name, so an answer would not say which server it came from: the caller
// that needs that, to qualify a pane id, asks each in turn itself.
func pinnedToServer(ctx context.Context, t serverTag) context.Context {
	return context.WithValue(withServerTag(ctx, t), pinnedServerKey{}, true)
}

func isPinned(ctx context.Context) bool {
	v, _ := ctx.Value(pinnedServerKey{}).(bool)
	return v
}

// installServerRoute sends the calls meant for the default server straight to
// the runner with no -L, past the command channel (whose clients are attached
// to the named server). Called after the command channel is installed.
func (d *Driver) installServerRoute() {
	if d.server == "" {
		return
	}
	inner := d.run
	d.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name != d.bin {
			return inner(ctx, name, args...)
		}
		if isPinned(ctx) {
			if serverTagOf(ctx) == tagDefault {
				return d.runDefault(forDefaultServer(ctx, args), name, args)
			}
			return inner(ctx, name, args...)
		}
		toDefault, stripped, err := d.routeArgs(ctx, args)
		if err != nil {
			return nil, err
		}
		if !toDefault {
			out, err := inner(ctx, name, args...)
			if err != nil && !d.def.drained.Load() && namesNoSuchSession(err) {
				// A target by name that the named server does not have, while the
				// default server may still: the name set is only as fresh as the last
				// listing (a restart, a session started by someone else). The failed
				// call did nothing, so asking the other server is safe.
				o2, e2 := d.runDefault(forDefaultServer(ctx, stripped), name, stripped)
				if e2 == nil {
					return o2, nil
				}
				if isUnanswered(e2) {
					// muster #828: the default server was asked to change something
					// and did not answer. "can't find session" would say it did nothing.
					return o2, e2
				}
				if isDefaultUnanswered(e2) {
					// muster #868: a default server that did not answer is unread,
					// not empty. The named server's "can't find session" says nothing
					// about it, so the session is unknown, never gone.
					return nil, &defaultUnreadError{e2}
				}
			}
			return out, err
		}
		return d.runDefault(forDefaultServer(ctx, stripped), name, stripped)
	}
}

// abandonOutputAfter is how long after a read has been killed, or has ended, its
// output pipes are waited for.
const abandonOutputAfter = 500 * time.Millisecond

type abandonOutputKey struct{}

// forDefaultServer marks a command that only reads, so that the runner gives up
// on its output rather than wait on the server; it began with the default server
// and covers both (muster #960). A command that changes something is left alone:
// the same limit also runs after a normal end, and one that had worked could
// then read as failed (#828).
func forDefaultServer(ctx context.Context, args []string) context.Context {
	if !onlyReads(args) {
		return ctx
	}
	return context.WithValue(ctx, abandonOutputKey{}, true)
}

func outputMayBeAbandoned(ctx context.Context) bool {
	v, _ := ctx.Value(abandonOutputKey{}).(bool)
	return v
}

// onlyReads reports whether every command of one invocation only reads. A
// command not known here counts as one that changes something.
func onlyReads(args []string) bool {
	rest := args[globalFlagLen(args):]
	for len(rest) > 0 {
		end := slices.Index(rest, ";")
		if end < 0 {
			end = len(rest)
		}
		cmd := rest[:end]
		rest = rest[min(end+1, len(rest)):]
		if len(cmd) == 0 {
			continue
		}
		switch cmd[0] {
		case "list-sessions", "list-panes", "list-clients", "has-session":
		case readCaptureCommand, "display-message":
			// Without -p these write a buffer or a client's screen.
			if !slices.Contains(cmd, "-p") {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// defaultReadContext gives a read of the default server at most half of what is
// left of the call (muster #857), so one that does not answer leaves the rest
// for the service's own sessions.
func defaultReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && serverTagOf(ctx) == tagDefault {
		return context.WithTimeout(ctx, time.Until(deadline)/2)
	}
	return ctx, func() {}
}

type skipDefaultKey struct{}

var errDefaultNotReadAgain = errors.New("not read again, as the listing just before could not read it")

// withoutDefaultRead makes the listings under ctx report the default server as
// unread without asking it: for a second read within one pass, where asking
// again only spends the call's time (muster #857).
func withoutDefaultRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipDefaultKey{}, true)
}

func skipsDefaultRead(ctx context.Context) bool {
	v, _ := ctx.Value(skipDefaultKey{}).(bool)
	return v
}

// serverFor names the server a session lives on, for the commands handed to a
// person: "" is the default server.
func (d *Driver) serverFor(session string) string {
	if d.server == "" || d.def.hasName(session) {
		return ""
	}
	return d.server
}

type dialServerKey struct{}

// dialCtx says, for a control client about to attach to session, which server
// that session is on (read by dialReal).
func (d *Driver) dialCtx(ctx context.Context, session string) context.Context {
	if d.server == "" {
		return ctx
	}
	return context.WithValue(ctx, dialServerKey{}, d.serverFor(session))
}

// dialServerOf is the server dialCtx named. A context that names none (a test's
// fake dialer ignores it; a driver without WithServer sets none) is the
// default server.
func dialServerOf(ctx context.Context) string {
	s, _ := ctx.Value(dialServerKey{}).(string)
	return s
}

// serverArgv puts the server selection before the sub-command.
func serverArgv(server string, args []string) []string {
	if server == "" {
		return args
	}
	return append([]string{"-L", server}, args...)
}

// namesNoSuchSession reports the multiplexer saying a session target does not
// exist (as opposed to a pane, a server, or anything else).
func namesNoSuchSession(err error) bool {
	return strings.Contains(err.Error(), "can't find session")
}
