package tmux

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Event subscription over the multiplexer's control mode.
//
// # What the substrate actually offers, measured
//
// Control mode is a real push channel — no polling, notifications arrive
// sub-second. But its scoping is not what a naive reading assumes, and the
// difference decides the whole design. Probed directly:
//
//	%output for the ATTACHED session ........................ delivered
//	%output for a sibling session .......................... NOT delivered
//	%subscription-changed (refresh-client -B, %pane) ....... attached only
//	%subscription-changed targeting a sibling's pane by id . NOT delivered
//	%sessions-changed / %unlinked-window-add / -close ...... DELIVERED (global)
//
// So content events are per-attachment and lifecycle events are global.
// That asymmetry is the entire architecture:
//
//   - ONE always-on control client yields every session appearing and
//     disappearing, fleet-wide, regardless of which session it is attached
//     to.
//   - Content changes need a client attached to the session in question, so
//     those are opened on demand — when a req subscribes — and reaped on
//     unsubscribe. Cost is O(subscribers), typically one or two, rather than
//     O(sessions).
//
// The rejected alternative was a client per session at startup. It works and
// it is simpler, but it restores exactly the per-session process cost the
// batched enumeration exists to avoid, and it buys fidelity nobody asked
// for: %output is a raw byte firehose, and this driver does not want bytes.
//
// Verified separately, because it would have been disqualifying: attaching a
// control client does NOT renegotiate the session's size. A session created
// at 200x50 measured 200x50 before attach, during attach, and after detach.
// Subscribing to somebody's live session does not reflow their terminal.
//
// # Push-triggered pull
//
// Notifications are used only as CHANGE TRIGGERS. When one arrives, this
// code re-runs the ordinary batched enumeration and diffs the result. It
// never parses %output's payload to infer what happened.
//
// That is deliberate, and it is not the polling §5.5 forbids: reads are
// edge-triggered by the substrate, never timer-triggered. Nothing wakes up
// on an interval, and an idle fleet costs nothing. What it buys is that
// exactly one code path decides what a session's state is — the same
// classifier List and State use. A second, stream-only interpretation of
// pane bytes would be a second source of truth about status, free to drift
// from the first, and the two would disagree only under load, which is when
// anybody would care.
//
// # FINDING: Event carries fields a driver cannot fill
//
// fleet.Event has Cursor and Epoch, which §7.3 defines as assigned by "each
// service instance" — a driver has no access to either, and two drivers
// under one service must not be minting competing cursor sequences. This
// driver therefore leaves both zero and the service is expected to stamp
// them on the way out. Recorded because the type's shape implies drivers
// fill it in, and any driver that tried would be wrong in a way that only
// shows up as a subscriber silently missing a resync.

// lifecycleKey is the conns map key for the lifecycle client. It is not a
// valid session name, so it can never collide with one.
const lifecycleKey = "\x00lifecycle"

const (
	// coalesceWindow batches a burst of notifications into one enumeration.
	// An agent producing output emits many %output notifications per
	// second; the state it is in changes far more slowly. Without this,
	// a chatty session would drive one full enumeration per output chunk.
	coalesceWindow = 150 * time.Millisecond

	// streamRecordMaxAge is how stale a session's record-derived fields
	// (conversation, turns, usage) may be in a listing the stream takes, when
	// that session's screen has not changed since they were read (#339). The
	// stream lists the whole fleet after every burst, which without this
	// statted every session's transcript several times a second for one busy
	// session. A record that grows behind a static screen is noticed within
	// this bound; a session that is actually working changes its screen and is
	// read every time.
	streamRecordMaxAge = 5 * time.Second

	// relistDutyFactor and relistMaxGap pace the stream's full listings by what
	// each one costs (#415). A pass enumerates the multiplexer, reads the process
	// table, captures every pane and classifies every screen, so its cost grows
	// with the fleet while how often it runs grows with how many sessions are
	// printing. On a machine with ~80 sessions a pass took 0.5-0.8 s, so one
	// session that merely animated a spinner kept the loop running pass after
	// pass, for ~1 core around the clock — most of it kernel time (forks,
	// pipes, captures). The coalesce window above bounds a burst, not a
	// sustained stream of them.
	//
	// After a pass that took t, the next one waits until relistDutyFactor*t has
	// passed since it ended: the loop spends at most 1/(1+factor) of the wall
	// clock listing — a third at 2 — however many sessions are active, and the
	// gap shrinks as the fleet does. It is proportional on purpose, not a fixed
	// floor: a 20-session machine lists in tens of milliseconds, its gap is
	// shorter than the coalesce window, and its feed is exactly what it was.
	// Only a fleet whose listing is expensive is paced, and then by an amount
	// that scales with the expense. relistMaxGap keeps a pathologically slow
	// listing from stretching the gap with it.
	//
	// What it costs a subscriber, stated: under sustained activity on a large
	// fleet a state change is reported up to about relistDutyFactor passes later
	// (~1.5 s at the measured 0.7 s) instead of one. A quiet fleet is not
	// affected — the first pass after a lull has nothing to wait for. What it
	// does NOT do is lose an edge: every trigger that arrives while waiting is
	// drained into the pass that follows, which reads current state.
	//
	// The other way to spend less — re-reading only the panes that fired — is
	// not done: Driver.List is one pass over all of them (observation memory,
	// stall verdicts, identity reconciliation all read the whole set), so a
	// partial listing would be a second path through it, free to drift.
	relistDutyFactor = 2
	relistMaxGap     = 5 * time.Second
)

// relistGap is how long the stream waits after a full listing that took cost
// before taking the next (see relistDutyFactor).
func relistGap(cost time.Duration) time.Duration {
	gap := relistDutyFactor * cost
	if gap > relistMaxGap {
		gap = relistMaxGap
	}
	if gap < 0 {
		return 0
	}
	return gap
}

// defaultSettleDelays is the bounded follow-up schedule for a session whose
// state is not yet settled (#343): the reads taken after the one that first
// showed it, each delay measured from the previous read. Five reads over about
// half a minute covers a runtime's startup repaint and its bridge coming up
// (measured at 3-5 s) with room to spare, then stops.
//
// This is not polling in the sense the notes above rule out, and it is the
// reason it can exist beside them: it is armed by an EDGE (a session appearing,
// or being found unsettled), spends a fixed budget per session, and arms nothing
// at all while every session is settled — an idle fleet still costs nothing.
// What it covers is the one thing a push cannot: a session that has no content
// client because the subscription is already at maxContentClients repaints
// without any notification reaching this stream.
var defaultSettleDelays = []time.Duration{
	1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
}

// defaultBackstopInterval is how long the stream may go without a pass while at
// least one watched session has no content client of its own (#533).
//
// The settle schedule above covers a session that is not yet settled. It cannot
// cover the long tail: a session beyond maxContentClients that is idle has no
// edge at all when it starts working, and one that is working has none when it
// finishes — nothing reaches this stream, so its state moves in the service and
// not in the feed until an unrelated notification happens to wake a pass
// (measured: ~9 minutes of silence across real transitions on a large machine).
// Raising the cap trades the descriptor budget it was set against, and rotating
// clients leaves every uncovered session blind most of the time.
//
// So, narrowly: while any watched session is uncovered, a pass that has not run
// for this long is run. It is a backstop for exactly those sessions and not a
// poll of the fleet: it is not armed when every session is covered, every pass
// (notification-driven or not) resets it, so a fleet busy enough to notify
// constantly pays nothing extra, and it reads through the same listing every
// other trigger does — one classifier, no second source of truth. A pass is
// also paced by relistGap, so an expensive listing stretches the interval
// rather than the load.
const defaultBackstopInterval = 10 * time.Second

// sessionSettled is settled for a whole session: its state has finished its
// startup AND an agent it was created with has been observed (muster #573).
// The agent shows up some moments after the session does, when the login shell
// has become the runtime, and nothing the multiplexer notifies about marks it —
// so a session still waiting for it is re-read on the same bounded schedule a
// session still starting is, instead of waiting for an unrelated notification.
func sessionSettled(s fleet.Session) bool {
	if s.Agent == "" && s.Pins != nil && s.Pins.Agent != nil {
		return false
	}
	return settled(s.State)
}

// settled reports whether a state has finished its startup: a status the
// driver could actually read, and a control channel that is not mid-handshake
// (connecting, or up without the bridge id a viewer is opened with). A nil or
// off channel is settled — there is no handshake to wait for.
func settled(st fleet.SessionState) bool {
	if st.Status == fleet.StatusUnknown {
		return false
	}
	if cc := st.ControlChannel; cc != nil {
		switch cc.State {
		case fleet.ControlChannelConnecting:
			return false
		case fleet.ControlChannelActive:
			return cc.BridgeID != nil && *cc.BridgeID != ""
		}
	}
	return true
}

// ctlNote is one parsed control-mode notification: the leading %name and
// its whitespace-separated arguments. The payload after the arguments is
// deliberately discarded — see "push-triggered pull" above.
type ctlNote struct {
	Name string
	Args []string
}

// ctlConn is one live control-mode client.
type ctlConn interface {
	// Answered is closed when the server has answered this client, which is
	// then fully identified to it, or when the client is gone.
	Answered() <-chan struct{}
	Notes() <-chan ctlNote
	Close() error
}

// maxContentClients bounds how many per-session control clients ONE
// subscription may open.
//
// The number is chosen against the multiplexer server's descriptor budget,
// not against this process's: a server holding ~80 descriptors idle was
// pushed past its limit by 62 of these, and the failure surfaced as every
// new client being refused — including a human's terminal. 16 leaves an
// order of magnitude of headroom for several concurrent subscribers plus
// everything else on the machine.
const maxContentClients = 16

// maxFutileReattach bounds how many times ONE subscription re-dials a content
// client for the same session id without the client it opened ever delivering a
// notification.
//
// The re-attach this bounds is driven by a client's death (#172), and a client
// that attaches and dies at once produces one death per attempt — so "re-attach
// once per death" is not by itself a bound: a session that keeps enumerating but
// whose attachment never survives would be re-dialled every coalesce window,
// forever, with a full enumeration behind each one. That is the re-dial storm the
// rejected option was rejected for, arriving by a different route, so it is
// bounded here rather than argued away.
//
// The budget is renewable, and what renews it is the only evidence available
// without consulting a clock: a client that delivered at least one notification
// demonstrably worked, so its eventual death is an ordinary session exit and
// costs nothing. Only CONSECUTIVE silent attempts count against the budget.
// Exhausting it is said out loud and then stops — the session keeps its
// fleet-wide triggers and loses only its own push latency, which is exactly the
// behaviour it had before #172 was fixed, for that one session.
const maxFutileReattach = 3

// ctlDialer opens a control-mode client attached to one session. Injected
// so tests can drive subscription logic without spawning a multiplexer.
type ctlDialer func(ctx context.Context, bin, session string) (ctlConn, error)

// withCtlDialer injects a fake control-mode transport. Unexported: tests only.
func withCtlDialer(f ctlDialer) Option { return func(d *Driver) { d.dial = f } }

// withWatchBackend injects a fake file-change watch backend (#650). Unexported:
// tests only.
func withWatchBackend(f func() (watchBackend, error)) Option {
	return func(d *Driver) { d.newWatch = f }
}

// realCtlConn attaches a control-mode client as a subprocess.
type realCtlConn struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	notes chan ctlNote
	once  sync.Once
	// attached is set when the server answers this client for the first time
	// (the reply to its own attach). See Close.
	attached atomic.Bool
	// answered is closed at that first reply, or when the client's output ends.
	answered chan struct{}
}

// ctlAttachArgs is the argv of a content-mode client attached to session.
// -u is load-bearing (#540): without a locale the multiplexer treats the
// client as not UTF-8 aware and writes every non-ASCII character as "_", so
// a session named `build✨` is attached to as `build__` (or listed that way
// upstream). The client must be UTF-8 capable whatever the service's
// environment happens to be.
func ctlAttachArgs(session string) []string {
	// -C is control mode. Attaching is what scopes content notifications to
	// this session; there is no unattached form that sees them.
	return []string{"-u", "-C", "attach-session", "-t", session}
}

func dialReal(ctx context.Context, bin, session string) (ctlConn, error) {
	cmd := exec.Command(bin, serverArgv(dialServerOf(ctx), ctlAttachArgs(session))...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	// stdin must stay open for the lifetime of the client: closing it is
	// how the client is told to detach, so it doubles as the shutdown
	// signal in Close.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	c := &realCtlConn{cmd: cmd, stdin: stdin, notes: make(chan ctlNote, 64), answered: make(chan struct{})}
	go func() {
		defer close(c.notes)
		answer := sync.OnceFunc(func() { close(c.answered) })
		defer answer()
		sc := bufio.NewScanner(stdout)
		// Control-mode lines can be long: %output carries a pane's entire
		// output chunk octal-escaped on one line.
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			note, ok := parseNote(sc.Text())
			if !ok {
				continue
			}
			if note.Name == "begin" {
				c.attached.Store(true)
				answer()
			}
			select {
			case c.notes <- note:
			default:
				// A full buffer means the consumer is behind. Dropping is
				// correct here rather than blocking: these are triggers,
				// not data, and a dropped trigger is covered by the next
				// one — every notification causes the same full
				// re-enumeration. Blocking would stall the multiplexer's
				// client instead.
			}
		}
	}()
	return c, nil
}

func (c *realCtlConn) Notes() <-chan ctlNote { return c.notes }

func (c *realCtlConn) Answered() <-chan struct{} { return c.answered }

// ctlAnswerWait is how long an event stream waits for the client before this one
// to be answered before it goes without the next. An attach answers in
// milliseconds; a stopped server never does.
const ctlAnswerWait = 5 * time.Second

// counterStreamAttachHeld counts a stream client that was not started, because
// the one before it had still not been answered.
const counterStreamAttachHeld = "stream.attach_held"

var errCtlUnanswered = fmt.Errorf("an earlier control client has not been answered yet (%w)", driver.ErrNotReady)

// dialStream starts a control client for an event stream, once the one before it
// has been answered or is gone (muster #1001, ADR 982). One such client at a time
// is unanswered, across every stream of this driver, and while it is, no other is
// closed (closeStreamClient).
//
// Multiplexer 3.6a writes "%client-detached" to every control client, one it has
// not finished identifying included, and dies doing so, with every session. A
// server that was stopped takes the clients it was sent one by one, so while the
// first of several attaches, reads the end of its closed input and leaves, the
// last is still half identified. With one unanswered client, and none closed
// meanwhile, there is no such pair.
func (d *Driver) dialStream(ctx context.Context, session string) (ctlConn, error) {
	wait := time.NewTimer(min(d.deadline, ctlAnswerWait))
	defer wait.Stop()
	select {
	case d.ctlDialing <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-wait.C:
		d.counters.incr(counterStreamAttachHeld)
		return nil, errCtlUnanswered
	}
	d.ctlMu.Lock()
	d.ctlUnanswered = true
	d.ctlMu.Unlock()
	conn, err := d.dial(d.dialCtx(ctx, session), d.bin, session)
	if err != nil {
		d.releaseStreamDial()
		return nil, err
	}
	d.ctlMu.Lock()
	d.ctlPending = conn
	d.ctlMu.Unlock()
	select {
	case <-conn.Answered():
		d.releaseStreamDial()
	default:
		// Outlives the stream: a client left waiting by a closed stream still
		// holds the place until it is answered or gone.
		go func() {
			<-conn.Answered()
			d.releaseStreamDial()
		}()
	}
	return conn, nil
}

// releaseStreamDial closes the clients held while one was unanswered, then
// frees the place for the next.
func (d *Driver) releaseStreamDial() {
	d.ctlMu.Lock()
	held := d.ctlHeld
	d.ctlUnanswered, d.ctlPending, d.ctlHeld = false, nil, nil
	d.ctlMu.Unlock()
	for _, c := range held {
		_ = c.Close()
	}
	<-d.ctlDialing
}

// closeStreamClient closes an event stream's control client, unless another one
// is unanswered: then it is closed once that one has been answered or is gone.
// Closed sooner, it is the same defect (dialStream): on resume the server reads
// it as gone while the other is still half identified.
//
// The held ones cannot pile up: no stream client is started meanwhile.
func (d *Driver) closeStreamClient(conn ctlConn) {
	d.ctlMu.Lock()
	if d.ctlUnanswered && conn != d.ctlPending {
		d.ctlHeld = append(d.ctlHeld, conn)
		d.ctlMu.Unlock()
		return
	}
	d.ctlMu.Unlock()
	_ = conn.Close()
}

// Close detaches the client, and kills it if it has attached and not left two
// seconds later.
//
// A client that has not attached is never killed (muster #990, ADR 982): its
// server is not answering, and multiplexer 3.6a dies on resume, with every
// session, when clients that were waiting to attach were killed while it was
// stopped. With its input closed it leaves by itself once the server runs, and
// the wait below reaps it then.
func (c *realCtlConn) Close() error {
	c.once.Do(func() {
		// Closing stdin asks the client to detach cleanly; killing is the
		// fallback if it does not.
		_ = c.stdin.Close()
		done := make(chan struct{})
		go func() { _, _ = c.cmd.Process.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			if c.attached.Load() {
				_ = c.cmd.Process.Kill()
			}
		}
	})
	return nil
}

// parseNote splits a control-mode line into its notification name and
// arguments. Lines that are not notifications (command output, %begin/%end
// bodies) are rejected.
func parseNote(line string) (ctlNote, bool) {
	if !strings.HasPrefix(line, "%") {
		return ctlNote{}, false
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ctlNote{}, false
	}
	name := strings.TrimPrefix(fields[0], "%")
	if name == "" {
		return ctlNote{}, false
	}
	return ctlNote{Name: name, Args: fields[1:]}, true
}

// isLifecycleNote reports whether a notification means the set of sessions
// may have changed. These arrive on ANY attached client, fleet-wide.
func isLifecycleNote(name string) bool {
	switch name {
	case "sessions-changed", "unlinked-window-add", "unlinked-window-close",
		"window-add", "window-close", "session-closed", "exit":
		return true
	}
	return false
}

// isContentNote reports whether a notification means a session's screen may
// have changed. Scoped to the client's attached session.
func isContentNote(name string) bool {
	switch name {
	case "output", "subscription-changed", "layout-change", "window-renamed":
		return true
	}
	return false
}

// eventStream implements driver.EventStream over control-mode clients.
type eventStream struct {
	d       *Driver
	req     fleet.Request
	filter  driver.SubscribeFilter
	cancel  context.CancelFunc
	out     chan fleet.Event
	errc    chan error
	trigger chan struct{}

	// quota tracking, owned by run() alone — no lock. quotaBlocked is the set of
	// credentials this stream last saw blocked (muster #490), so a transition of
	// ONE credential is one event and the rest are not re-announced.
	quotaKnown   bool
	quotaBlocked map[string]quotaAnnounced
	// seededAt is when the stream read what it started from (#623): a reset that
	// had passed by then was reported by that read, one that passes later is
	// news even on a stream that has made no pass yet.
	seededAt time.Time

	// credential generation tracking (#12), owned by run() alone — no lock.
	// See run()'s own comment for why, unlike quota, the FIRST read never
	// emits: there is no unremarkable baseline generation to stay silent
	// about, so a first read only seeds the comparison.
	credentialKnown bool
	credentialGen   *fleet.Timestamp

	// recordMarks is what the last pass saw of each watched session's record, by
	// session id (#444, recordevent.go). Seeded by Subscribe, then owned by run()
	// alone — no lock.
	recordMarks map[string]recordMark

	// File-change watches (#650, recordwatch.go). watcher is created on first
	// use; watchPaths maps a session id to the record paths watched for it, and
	// pathSessions is the reverse so a changed path names the session(s) to
	// re-read. watchWarned records, per session and path, that the one-time
	// warning was printed, and watchFailed that no backend is available on this
	// platform. All of it is owned by run() alone, except seedWatches, which
	// Subscribe runs before starting run() — no lock.
	watcher      *recordWatcher
	watchPaths   map[string]map[string]bool
	pathSessions map[string]map[string]bool
	watchWarned  map[string]map[string]bool
	watchFailed  bool

	// senders counts the goroutines OTHER than run() that write to out — today
	// only the lifecycle supervisor. run() owns closing out, and must not do so
	// while one of them can still send: closing a channel under a concurrent
	// send is a data race, and outside the race detector the same interleaving
	// is a send on a closed channel, which panics the whole service rather
	// than ending one subscription (#162). Every such sender returns once the
	// stream context is cancelled, and run() itself only returns after that,
	// so the wait is bounded.
	senders sync.WaitGroup

	mu    sync.Mutex
	conns map[string]ctlConn // session id -> content client
	// reattach holds the re-attach bookkeeping for session ids whose content
	// client died on its own (#172). Written by the content pumps, read and
	// cleared by run(), under mu.
	reattach map[string]reattachState
	closed   bool
	closeCh  chan struct{}
}

// quotaAnnounced is what of one credential's block a subscriber acts on, as the
// stream last announced it: a change in any of it is a new event.
type quotaAnnounced struct {
	cause        fleet.QuotaCause
	state        fleet.QuotaBlockState // reset_due (#623)
	resetsAt     time.Time
	loginChanged bool
}

func announced(b fleet.QuotaBlock) quotaAnnounced {
	a := quotaAnnounced{cause: b.Cause, state: b.State, loginChanged: b.LoginChanged}
	if b.ResetsAt != nil {
		a.resetsAt = *b.ResetsAt
	}
	return a
}

const (
	// resetTimerCap bounds one wait for a reset time, so a clock change on the
	// machine cannot leave the timer asleep for days (#623).
	resetTimerCap = 10 * time.Minute
	// resetRetry is the wait before trying again when a block is due and the
	// pass that should have said so did not complete.
	resetRetry = 5 * time.Second
)

// nextResetDue is how long until the earliest block not yet announced as
// reset_due should be looked at again (#623). ok is false when no block is
// waiting for a time. overdue is true when one is already due and unannounced,
// which only happens when the pass that should have said so did not complete.
// Nothing on screen changes when a reset time passes, so this is the one change
// no notification reports.
func (s *eventStream) nextResetDue() (wait time.Duration, overdue, ok bool) {
	now := s.d.now()
	for _, b := range s.d.quotaBlocks() {
		if b.ResetsAt == nil {
			continue
		}
		w := b.ResetsAt.Add(quotaResetGrace).Sub(now)
		if w <= 0 {
			// Before the first pass the stream has announced nothing, and what
			// had passed when it seeded was reported by that read; after it, a
			// block that has been announced is finished with.
			if (!s.quotaKnown && !b.ResetsAt.Add(quotaResetGrace).After(s.seededAt)) ||
				s.quotaBlocked[b.Credential].state == fleet.QuotaResetDue {
				continue
			}
			overdue, w = true, resetRetry
		}
		if !ok || w < wait {
			wait, ok = w, true
		}
	}
	return wait, overdue, ok
}

// reattachState is one session id's re-attach bookkeeping (#172).
//
// It exists because the engine's diff cannot see the case it covers. A content
// client dies with its session; a session that exits and is re-created under the
// same id between two reads is never observed to close, so the id never leaves
// `known` and the diff never takes its !had branch — the only branch that opens a
// content client. The pump that died is the only thing that knows, so it leaves a
// mark here and the next read acts on it.
type reattachState struct {
	// pending is set by a pump whose client died while the stream still
	// believed that client was the live one for this id. Spent by the next
	// read, whether or not it re-attaches: one attempt per observed death,
	// never one per pass.
	pending bool
	// futile counts CONSECUTIVE re-dials for this id whose client delivered no
	// notification at all before dying. Reset by any client that delivered
	// one. See maxFutileReattach.
	futile int
}

// Subscribe opens a live event stream (§3, §5.5).
//
// Sessions matching the filter at subscribe time get a content client each;
// sessions that appear later and match are picked up as the lifecycle client
// reports them. Both kinds of notification are triggers for the same
// enumerate-and-diff.
func (d *Driver) Subscribe(ctx context.Context, req fleet.Request, filter driver.SubscribeFilter) (driver.EventStream, error) {
	// #730: every pass this stream makes, the seed listing and the engine's
	// (their context is derived from this one), is the stream's.
	ctx = driver.WithPassReason(ctx, driver.PassStream)

	// The lifecycle client must attach to *some* session, because there is
	// no unattached control-mode form that receives notifications. With no
	// sessions on the machine there is nothing to attach to — and also
	// nothing to report, so this is not as circular as it looks: the first
	// session's creation is missed, and every subsequent change is seen.
	// Documented rather than papered over; closing it would need a
	// keep-alive session this driver has no business creating.
	seededAt := d.now()
	listCtx, cancelList := d.bounded(ctx)
	rows, err := d.enumerateRows(listCtx, driver.PassStream)
	cancelList()
	// muster #857: an unread default server does not stop a subscription to the
	// sessions that were listed.
	if err != nil && !(isDefaultUnread(err) && len(rows) > 0) {
		return nil, fmt.Errorf("subscribe: enumerating: %w", err)
	}
	if len(rows) == 0 {
		// ErrNotReady, not ErrUnsupported. This substrate streams perfectly
		// well; it has nothing to attach to at this instant, and the two
		// answers ask opposite things of the caller. Reported as the latter,
		// the service's pump gave up permanently and every subscriber held an
		// open, empty stream while the machine went on to start sessions
		// nobody was told about — see driver.ErrNotReady.
		return nil, fmt.Errorf("subscribe: no sessions to attach a control client to; "+
			"control mode has no unattached form (%w)", driver.ErrNotReady)
	}

	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s := &eventStream{
		d:        d,
		req:      req,
		filter:   filter,
		cancel:   cancel,
		seededAt: seededAt,
		out:      make(chan fleet.Event, 64),
		errc:     make(chan error, 1),
		conns:    map[string]ctlConn{},
		reattach: map[string]reattachState{},
		closeCh:  make(chan struct{}),
		trigger:  make(chan struct{}, 1),

		recordMarks: map[string]recordMark{},

		watchPaths:   map[string]map[string]bool{},
		pathSessions: map[string]map[string]bool{},
		watchWarned:  map[string]map[string]bool{},
	}

	trigger := s.trigger

	// The lifecycle client: attached to an arbitrary session, listened to
	// for fleet-wide session appearance and disappearance.
	life, err := d.dialStream(ctx, rows[0].muxName())
	if err != nil {
		cancel()
		return nil, fmt.Errorf("subscribe: opening lifecycle client: %w", err)
	}
	s.senders.Add(1)
	go func() {
		defer s.senders.Done()
		s.superviseLifecycle(streamCtx, trigger, life)
	}()

	// Content clients for the sessions this subscription cares about — and
	// only those. This is where filter granularity turns into cost: one
	// connection per watched session, so a caller that named two sessions
	// opens two, not one per session on the machine.
	//
	// Bounded, because the cost is not paid in this process. Each client is a
	// connection to a multiplexer server that other tools — launchers,
	// supervisors, a human's terminal — also depend on, and that server has a
	// file-descriptor budget shared by all of them. An unbounded subscription
	// therefore does not degrade itself, it degrades the MACHINE: measured
	// during an incident where one forgotten subscriber held 62 clients on a
	// 69-session host, exhausted the server's descriptors, and left every new
	// attach failing with "server exited unexpectedly" — while every session
	// was in fact alive and healthy.
	//
	// Capping is safe because of how this driver uses notifications. They are
	// triggers, never data: ANY notification causes a full enumerate-and-diff
	// across every session (see "push-triggered pull"). So watching a subset
	// still detects changes everywhere; what degrades is latency on sessions
	// that are quiet while the watched ones are also quiet — and lifecycle
	// events, which are global, are unaffected either way.
	//
	// A caller that names sessions gets exactly those, up to the cap, because
	// naming is a statement about what matters.
	//
	// One after the other (dialStream). A client that is not answered ends the
	// opening: the sessions left are marked, and a later pass attaches them.
	opened, held := 0, false
	for _, r := range rows {
		if !filter.Matches(r.session, r.cwd) {
			continue
		}
		if opened >= maxContentClients {
			// Said out loud rather than silently truncated: a subscriber
			// that believes it has per-session triggers for everything and
			// does not is exactly the "confident report on evidence the
			// reporter manufactured" this project keeps meeting.
			log.Printf("tmux: subscription watching %d sessions, capped at %d content clients; "+
				"changes are still detected fleet-wide (notifications are triggers, not data), "+
				"a session without one is followed up by a bounded set of reads while its state settles, "+
				"otherwise latency may rise for unwatched sessions",
				len(rows), maxContentClients)
			break
		}
		var conn ctlConn
		if !held {
			conn, err = d.dialStream(ctx, r.muxName())
			held = errors.Is(err, errCtlUnanswered) || (err != nil && ctx.Err() != nil)
		}
		if held {
			s.markUnattached(r.session)
			opened++
			continue
		}
		if err != nil {
			continue // a session that vanished between enumerate and dial
		}
		s.mu.Lock()
		s.conns[r.session] = conn
		s.mu.Unlock()
		opened++
		go s.pumpContent(streamCtx, r.session, conn)
	}
	s.mu.Lock()
	s.conns[lifecycleKey] = life
	s.mu.Unlock()

	// Seed the baseline BEFORE returning, not inside the engine goroutine.
	//
	// If the engine took its own first reading, everything that happened
	// between Subscribe returning and that reading would be absorbed into
	// the baseline and never reported — a subscriber would hold a stream it
	// believes is complete, with a silent hole at the front of it. §7.3
	// draws exactly this line: "announced gaps are recoverable; silent gaps
	// are not." A gap here cannot even be announced, because nothing knows
	// it happened.
	//
	// Seeding synchronously makes the guarantee stateable: every change
	// after Subscribe returns is either delivered or is a bug.
	seed := map[string]fleet.Session{}
	if base, err := d.List(ctx, req, driver.ListFilter{CwdPrefix: filter.CwdPrefix}); err == nil {
		for _, sess := range base.Items() {
			if !filter.Matches(sess.ID, string(sess.Cwd)) {
				continue
			}
			seed[sess.ID] = sess
		}
	}

	s.seedRecordMarks(seed)

	// And the watches, for the same reason: a watch added after Subscribe
	// returned would miss an append made in the gap (#650). The engine goroutine
	// starts below, so the maps it owns are safe to touch here.
	s.seedWatches(seed)

	go s.run(streamCtx, trigger, seed)
	return s, nil
}

// superviseLifecycle keeps a lifecycle client alive across the death of
// whichever session it happens to be attached to.
//
// This exists because of an asymmetry that is easy to miss: the lifecycle
// client is attached to a session the driver does not own and did not
// create. Control mode has no unattached form, so *some* arbitrary session
// has to host the connection — and when that session exits, the client exits
// with it.
//
// Without supervision the failure is silent and total. The client's
// notification channel closes, the pump returns, and the stream keeps
// running while receiving nothing. Every subscriber then sees a healthy,
// open, permanently empty stream. That is the worst failure shape available
// to this design, because a stream delivering nothing is indistinguishable
// from a fleet in which nothing is happening — the observer cannot tell
// "quiet" from "deaf", which is §5.7's confusion wearing a different hat.
//
// So: when the host session dies, re-attach to another one, and say so.
// If nothing can be attached to, report the source degraded rather than
// going quiet. A subscriber that is told it is degraded can refetch; a
// subscriber that is told nothing cannot.
func (s *eventStream) superviseLifecycle(ctx context.Context, trigger chan<- struct{}, first ctlConn) {
	conn := first
	for {
		// Drain this client until it dies or the stream is closed.
		pump(conn.Notes(), trigger, isLifecycleNote, ctx)
		if ctx.Err() != nil {
			return
		}

		// The host session went away. Everything about the fleet is now
		// unobserved until a new client is attached, so say so before
		// trying.
		s.emit(ctx, fleet.Event{
			Machine: s.d.machine,
			Kind:    fleet.EventSourceStatus,
			Payload: fleet.SourceStatus{
				Machine:    s.d.machine,
				Status:     fleet.SourceDegraded,
				Error:      "lifecycle control client lost its host session; re-attaching",
				ObservedAt: s.d.now(),
			},
		})
		// A trigger too: the set of sessions demonstrably just changed.
		select {
		case trigger <- struct{}{}:
		default:
		}

		// Reap the client that died before replacing it. Its notifications
		// ending does not mean its process was waited on: for the real
		// transport Close is the only place that happens, and this client is
		// about to be overwritten in s.conns, so the stream's own Close will
		// never see it. Skipping this leaves one unreaped process per
		// host-session death, per live subscription, for the life of the
		// service. Close is idempotent, so a stream Close racing this one is
		// harmless. It comes after the announcement because Close may wait
		// briefly for a client that has not fully exited, and a subscriber
		// should not learn it is degraded late because of that.
		s.d.closeStreamClient(conn)

		next, err := s.reattachLifecycle(ctx)
		if err != nil {
			return
		}
		conn = next
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			s.d.closeStreamClient(conn)
			return
		}
		s.conns[lifecycleKey] = conn
		s.mu.Unlock()
	}
}

// reattachLifecycle finds any surviving session and attaches to it, backing
// off while none exists. It gives up only when the stream is closed.
func (s *eventStream) reattachLifecycle(ctx context.Context) (ctlConn, error) {
	backoff := 200 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		listCtx, cancel := s.d.bounded(ctx)
		rows, err := s.d.enumerateRows(listCtx, driver.PassStream)
		cancel()
		if err == nil || isDefaultUnread(err) {
			for _, r := range rows {
				conn, derr := s.d.dialStream(ctx, r.muxName())
				if derr == nil {
					return conn, nil
				}
				if errors.Is(derr, errCtlUnanswered) || ctx.Err() != nil {
					break
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

// pump forwards interesting notifications to the trigger channel, coalescing
// by virtue of the channel holding at most one pending trigger.
//
// It reports whether it consumed ANY notification — interesting or not — which
// is the only clock-free evidence that the client on the other end ever worked.
// Deliberately not "forwarded a trigger": a client's own filter decides what is
// interesting, and a client that spoke and was ignored is still a client that
// attached successfully. Callers with nothing to decide from it ignore it; see
// maxFutileReattach for the one that does not.
func pump(notes <-chan ctlNote, trigger chan<- struct{}, want func(string) bool, ctx context.Context) bool {
	spoke := false
	for {
		select {
		case <-ctx.Done():
			return spoke
		case n, ok := <-notes:
			if !ok {
				return spoke
			}
			spoke = true
			if !want(n.Name) {
				continue
			}
			select {
			case trigger <- struct{}{}:
			default: // one pending trigger is as good as ten
			}
		}
	}
}

// run is the stream's engine: wait for a trigger, let a burst settle,
// enumerate once, diff, emit.
func (s *eventStream) run(ctx context.Context, trigger <-chan struct{}, known map[string]fleet.Session) {
	// The last writer out closes the channel — see senders.
	defer func() {
		s.senders.Wait()
		// Stop the record watch's goroutine before out closes: nothing else
		// reads it, so a watcher left running would block on its own channel
		// forever (recordwatch.go).
		if s.watcher != nil {
			_ = s.watcher.close()
		}
		close(s.out)
	}()

	// Sessions whose first state has not settled yet (#343), mapped to how many
	// follow-up reads they have already had. Owned by this goroutine alone.
	//
	// Why this exists: a session is only re-read when SOMETHING notifies, and a
	// session the subscription holds no content client for (the cap is full) never
	// notifies about its own startup repaint. Announced as session.created with
	// status unknown, it would then stay unknown in the feed until an unrelated
	// notification happened to wake a read — measured as 20 s to never.
	delays := s.d.settleDelays
	if delays == nil {
		delays = defaultSettleDelays
	}
	settling := map[string]int{}
	settleC := make(chan struct{}, 1)

	// The backstop for sessions with no content client (#533, defaultBackstopInterval).
	// Re-armed after every pass, so it only fires after a quiet interval, and
	// stopped while every watched session has its own client.
	backstopC := make(chan struct{}, 1)
	var backstopTimer *time.Timer
	defer func() {
		if backstopTimer != nil {
			backstopTimer.Stop()
		}
	}()
	rearmBackstop := func() {
		if s.uncovered(known) == 0 {
			if backstopTimer != nil {
				backstopTimer.Stop()
			}
			return
		}
		every := s.backstopEvery()
		if every <= 0 {
			return
		}
		if backstopTimer == nil {
			backstopTimer = time.AfterFunc(every, func() {
				select {
				case backstopC <- struct{}{}:
				default:
				}
			})
			return
		}
		backstopTimer.Reset(every)
	}
	var settleTimer *time.Timer
	armed := false
	defer func() {
		if settleTimer != nil {
			settleTimer.Stop()
		}
	}()
	// The one change nothing notifies: a block's reset time passing (#623).
	resetC := make(chan struct{}, 1)
	var resetTimer *time.Timer
	defer func() {
		if resetTimer != nil {
			resetTimer.Stop()
		}
	}()
	armReset := func() {
		wait, _, ok := s.nextResetDue()
		if !ok {
			if resetTimer != nil {
				resetTimer.Stop()
			}
			return
		}
		wait = min(wait, resetTimerCap)
		if resetTimer == nil {
			resetTimer = time.AfterFunc(wait, func() {
				select {
				case resetC <- struct{}{}:
				default:
				}
			})
			return
		}
		resetTimer.Reset(wait)
	}
	rearm := func() {
		armReset()
		rearmBackstop()
		if armed || len(settling) == 0 {
			return
		}
		next := len(delays)
		for _, n := range settling {
			if n < next {
				next = n
			}
		}
		armed = true
		settleTimer = time.AfterFunc(delays[next], func() {
			select {
			case settleC <- struct{}{}:
			default:
			}
		})
	}
	for id, sess := range known {
		if !sessionSettled(sess) {
			settling[id] = 0
		}
	}
	rearm()

	// When the next full listing may start (#415, relistDutyFactor). Zero until
	// the first pass has said what a listing costs here, so the first change
	// after a lull waits only for the burst to settle.
	var nextPass time.Time

	// The record watch's coalescing (#650). watchPending is the set of session
	// ids a changed path named whose re-read has not run yet; watchArmed is
	// whether the coalescing timer is running. Both owned here.
	watchPending := map[string]bool{}
	watchArmed := false
	watchTick := make(chan struct{}, 1)
	var watchTimer *time.Timer
	defer func() {
		if watchTimer != nil {
			watchTimer.Stop()
		}
	}()
	armWatch := func() {
		if watchArmed || len(watchPending) == 0 {
			return
		}
		watchArmed = true
		watchTimer = time.AfterFunc(recordWatchWindow, func() {
			select {
			case watchTick <- struct{}{}:
			default:
			}
		})
	}

	// watchChannel is the watcher's ready signal, or nil when no watcher exists
	// yet: a receive on a nil channel blocks forever, so the engine simply never
	// selects it until the first watch is added.
	watchChannel := func() <-chan struct{} {
		if s.watcher != nil {
			return s.watcher.ready()
		}
		return nil
	}
	// takeWatchPath names the session(s) a changed path belongs to and starts
	// the coalescing window. flushWatch re-reads them once it closes, through
	// the same noteRecord the pass uses, so the cursor and the "did it grow"
	// question have one answer either way. Both run on this goroutine, so they
	// own watchPending and watchArmed like the rest of run().
	takeWatchPaths := func() {
		for _, path := range s.watcher.take() {
			for id := range s.pathSessions[path] {
				watchPending[id] = true
			}
		}
		armWatch()
	}
	flushWatch := func() {
		watchArmed = false
		for id := range watchPending {
			if sess, ok := known[id]; ok {
				// Re-sync the watch before emitting: a record replaced at the
				// same path loses its kernel watch, and a client that acts on
				// this event must not race the re-watch (#650, rework).
				s.syncWatches(sess)
				s.noteRecord(ctx, sess, false)
			}
		}
		watchPending = map[string]bool{}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
		case <-backstopC:
		case <-resetC:
			// Not due yet (the wait was capped, or the clock moved): wait again
			// without paying for a listing.
			if wait, overdue, ok := s.nextResetDue(); !ok || (!overdue && wait > 0) {
				armReset()
				continue
			}
		case <-settleC:
			armed = false
			// One follow-up read is being spent on every unsettled session.
			for id, n := range settling {
				settling[id] = n + 1
				if n+1 >= len(delays) {
					// Said once and then stops: this is the budget, not a retry loop.
					log.Printf("tmux: session %s still not settled after %d follow-up reads; "+
						"its next change is picked up when any notification wakes a read", id, len(delays))
					delete(settling, id)
				}
			}
		case <-watchChannel():
			// A watched record changed. Name the session(s) and coalesce a
			// burst, apart from the listing pass — this is the whole point of
			// the watch: no pass in between (#650).
			takeWatchPaths()
			continue
		case <-watchTick:
			flushWatch()
			continue
		}

		// Let a burst settle. An agent mid-turn emits many notifications
		// per second; its state changes far more slowly. And let a listing that
		// was expensive be paid for: the next pass may not START before the gap
		// the last one earned (relistDutyFactor) when that is longer than the
		// burst needs.
		//
		// The record watch is served the whole time — during the wait AND while
		// the listing is in flight — so a record that changes then still reaches
		// a subscriber inside the issue's 250 ms instead of waiting for the pass
		// to return (#650, rework). One select covers the wait, the listing's
		// result and the watch together; the listing runs on its own goroutine
		// and hands its result back here, so the engine goroutine keeps owning
		// recordMarks, known and the watch maps.
		wait := coalesceWindow
		if gap := time.Until(nextPass); gap > wait {
			wait = gap
		}
		passTimer := time.NewTimer(wait)
		timerC := passTimer.C
		var resC <-chan listing
		var cur fleet.Collection[fleet.Session]
		var err error
		var gap listGap
		var listCost time.Duration
	waiting:
		for {
			select {
			case <-ctx.Done():
				passTimer.Stop()
				return
			case <-timerC:
				passTimer.Stop()
				timerC = nil
				// Everything that fired while we waited is served by the pass
				// about to run.
				drain(trigger)
				resC = s.startListing(ctx)
			case r := <-resC:
				cur, gap, err, listCost = r.cur, r.gap, r.err, r.cost
				break waiting
			case <-watchChannel():
				takeWatchPaths()
			case <-watchTick:
				flushWatch()
			}
		}
		// Set before the error check: a listing that failed slowly cost as much
		// as one that succeeded, and retrying it back to back is the same storm.
		nextPass = time.Now().Add(s.d.relistGapFor(listCost))
		if err != nil {
			rearm()
			continue
		}
		if !cur.Complete() {
			// §5.7 on the event stream: a read that did not fully succeed
			// must not be diffed as though it had, or every unreadable
			// session emits a spurious "closed".
			for _, src := range cur.Sources() {
				if src.Status != fleet.SourceOK {
					s.emit(ctx, fleet.Event{
						Machine: s.d.machine,
						Kind:    fleet.EventSourceStatus,
						Payload: src,
					})
				}
			}
			// muster #857: a gap that is only the unread default server is
			// still diffed, so the service's own sessions keep reporting; the
			// default server's are held below.
			if !gap.onlyDefaultUnread() {
				rearm()
				continue
			}
		}

		// The account's own state, before the per-session diff. A supervisor
		// that acts on this stops dispatching; a supervisor that waits for
		// the session diff learns the same thing one stalled session at a
		// time, which is how the fact was learned 48 times before.
		//
		// One credential's, not the machine's (muster #490): a machine can run
		// sessions on several credentials and one running out is not the others
		// running out, so each credential that starts or stops refusing work is
		// an event of its own and names itself.
		//
		// The first pass announces every block already in force — a
		// subscriber connecting mid-outage must not have to wait for a
		// transition that already happened — but says nothing when there is
		// none, because "not blocked" is the unremarkable case and an event
		// for it on every new subscription is noise.
		s.quotaEvents(ctx)

		// The credential store's own generation (#12), compared against what
		// this stream last saw — the second machine-level fact on this loop
		// and, unlike quota, one with no unremarkable baseline to stay quiet
		// about: every machine has SOME generation the instant a store
		// exists, so re-announcing "the current one" on the seed read would
		// make a machine.account event fire on every new subscription rather
		// than only at an actual transition. The first read therefore only
		// seeds the comparison and never emits; only an observed CHANGE
		// after that is a transition worth telling a subscriber about.
		//
		// This is a report, not a repair (#12.c, ruled report-only,
		// consistent with #10.c's identical question): nothing here touches
		// session status or attempts to rebind anything.
		//
		// Where the value was read from a state file (not a sign-in file), a
		// move is an ordinary write of that file and is not announced on its
		// own (muster #1017); the new value is still remembered so a later
		// sign-in-file change compares against what was last seen.
		if g, signIn := s.d.machineCredentialGeneration(); s.credentialKnown {
			if g != nil && signIn && (s.credentialGen == nil || !g.Equal(*s.credentialGen)) {
				s.emit(ctx, fleet.Event{
					Machine: s.d.machine,
					Kind:    fleet.EventMachineAccount,
					Payload: fleet.MachineAccountPayload{
						Machine:    s.d.machine,
						Generation: *g,
					},
				})
			}
			s.credentialGen = g
		} else {
			s.credentialGen = g
			s.credentialKnown = true
		}

		seen := map[string]bool{}
		for _, sess := range cur.Items() {
			// Attachments are filtered, but lifecycle notifications are
			// fleet-wide, so the diff sees everything. Narrow here too or a
			// subscription that named one session would still be told about
			// every session appearing anywhere.
			if !s.filter.Matches(sess.ID, string(sess.Cwd)) {
				continue
			}
			seen[sess.ID] = true
			prev, had := known[sess.ID]
			switch {
			case !had:
				s.emit(ctx, fleet.Event{
					Machine: s.d.machine,
					Kind:    fleet.EventSessionCreated,
					Payload: sess,
				})
				s.attachContent(ctx, sess)
				if !sessionSettled(sess) {
					settling[sess.ID] = 0
				}
			case sess.State.MateriallyDiffers(prev.State):
				// Any material change, not only a change of Status. A
				// subscriber maintaining a mirror off this feed renders the
				// prompt, its nonce, the composer digest and how the last turn
				// ended — every one of which moves without Status moving. See
				// fleet.SessionState.MateriallyDiffers for what counts and,
				// more importantly, for what deliberately does not: the
				// evidence prose repaints constantly and may not be parsed, so
				// including it would emit an event per keystroke.
				s.emit(ctx, fleet.Event{
					Machine: s.d.machine,
					Kind:    fleet.EventSessionState,
					Payload: fleet.SessionStatePayload{Ref: sess.SessionRef, State: sess.State,
						Agent: agentIfChanged(sess, prev), Pins: pinsIfAgentChanged(sess, prev)},
				})
			case sess.Agent != "" && sess.Agent != prev.Agent:
				// muster #573: the agent was observed (or changed) while nothing in
				// the state moved. Said on its own frame, or a client that listed
				// before the runtime started would hold "no agent" until the next
				// state change.
				s.emit(ctx, fleet.Event{
					Machine: s.d.machine,
					Kind:    fleet.EventSessionState,
					Payload: fleet.SessionStatePayload{Ref: sess.SessionRef, State: sess.State,
						Agent: sess.Agent, Pins: sess.Pins},
				})
			}
			// A content client that died on its own leaves a mark (#172), and
			// neither branch of the switch above can act on it: !had is false,
			// because a session re-created under the same id between two reads
			// is never observed to close and so never left `known`. Without
			// this the id keeps its place in the diff and silently loses its
			// push triggers for the life of the subscription.
			//
			// One attempt per observed death, bounded — see maxFutileReattach.
			// The mark is spent here whether or not an attempt follows, which is
			// also what keeps a session that lists but cannot be attached from
			// being re-dialled on every pass.
			if s.takeReattach(sess.ID) {
				s.attachContent(ctx, sess)
			}
			// After the state diff, so a client sees a session's state change
			// before the record growth that came with it.
			s.noteRecord(ctx, sess, !had)
			// Keep this session's watches in step with its record: a
			// conversation replaced by a /clear, or a sub-task directory the
			// runtime just created, changes what should be watched (#650).
			s.syncWatches(sess)
			known[sess.ID] = sess
			if sessionSettled(sess) {
				delete(settling, sess.ID)
			}
		}
		for id, prev := range known {
			if seen[id] {
				continue
			}
			// muster #857: a session of a server that was not read is unknown,
			// not gone.
			if gap.defaultUnread && s.d.def.hasName(id) {
				continue
			}
			s.emit(ctx, fleet.Event{
				Machine: s.d.machine,
				Kind:    fleet.EventSessionClosed,
				Payload: fleet.SessionStatePayload{
					Ref: prev.SessionRef,
					State: fleet.InferredState(fleet.StatusDead,
						"session no longer present in the multiplexer", nil),
				},
			})
			delete(known, id)
			delete(settling, id)
			delete(s.recordMarks, id)
			s.dropWatches(id)
			s.detachContent(id)
			// The session is gone, so any re-attach mark for it is stale, and
			// its futile count must not be carried into a future incarnation.
			//
			// Order matters: this comes AFTER detachContent, not before. A pump
			// only marks an id while the stream still holds its client, so once
			// detachContent has removed that entry no new mark can appear —
			// while clearing first would lose a mark a pump sets in the gap.
			s.clearReattach(id)
		}
		rearm()
	}
}

// listing is one full listing's result, carried back to the engine goroutine
// from the goroutine that ran the read, so the engine can keep serving the
// record watch while the read is in flight (#650, rework). cost is the read's
// own wall time — what the pacing (relistDutyFactor) is computed from — and is
// measured on the reading goroutine so a watch the engine handled meanwhile
// does not inflate it.
type listing struct {
	cur  fleet.Collection[fleet.Session]
	gap  listGap
	err  error
	cost time.Duration
}

// startListing runs the stream's full listing on its own goroutine and returns
// the channel its result arrives on. The channel is buffered, so a listing that
// finishes after the stream has stopped (ctx cancelled) is never left blocked
// on its own send.
func (s *eventStream) startListing(ctx context.Context) <-chan listing {
	resC := make(chan listing, 1)
	go func() {
		start := time.Now()
		cur, gap, err := s.d.list(ctx, s.req, driver.ListFilter{CwdPrefix: s.filter.CwdPrefix, RecordMaxAge: streamRecordMaxAge})
		resC <- listing{cur: cur, gap: gap, err: err, cost: time.Since(start)}
	}()
	return resC
}

// agentIfChanged is the agent a state frame should carry: the new one when it
// was observed or changed since the previous read, otherwise nothing (absent is
// "not stated", see fleet.SessionStatePayload).
func agentIfChanged(cur, prev fleet.Session) fleet.AgentId {
	if cur.Agent != "" && cur.Agent != prev.Agent {
		return cur.Agent
	}
	return ""
}

// pinsIfAgentChanged is the pin outcomes to send with an agent that changed.
func pinsIfAgentChanged(cur, prev fleet.Session) *fleet.PinOutcome {
	if agentIfChanged(cur, prev) == "" {
		return nil
	}
	return cur.Pins
}

// backstopEvery is the quiet interval after which the stream runs a pass on its
// own while some watched session has no content client (#533). Negative
// disables it; tests only.
func (s *eventStream) backstopEvery() time.Duration {
	if s.d.backstopInterval != 0 {
		return s.d.backstopInterval
	}
	return defaultBackstopInterval
}

// uncovered counts the watched sessions this stream holds no content client for:
// the ones whose changes no notification can announce (the cap is full, or the
// client died and its re-attach budget is spent).
func (s *eventStream) uncovered(known map[string]fleet.Session) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id := range known {
		if _, ok := s.conns[id]; !ok {
			n++
		}
	}
	return n
}

func drain(c <-chan struct{}) {
	for {
		select {
		case <-c:
		default:
			return
		}
	}
}

// takeReattach reports whether a content client should be re-dialled for id
// now, spending the mark either way (#172).
//
// Spending it unconditionally is the whole bound on the cheap axis: the mark is
// set once per observed death, so an attempt costs one dial per death rather
// than one per enumeration pass. The futile budget bounds the other axis, where
// the deaths themselves are what repeats.
func (s *eventStream) takeReattach(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.reattach[id]
	if !ok || !st.pending {
		return false
	}
	st.pending = false
	if st.futile == 0 {
		// The ordinary case — a session that restarted and whose previous
		// client had been working — leaves no residue in the map at all.
		delete(s.reattach, id)
	} else {
		s.reattach[id] = st
	}
	if st.futile > maxFutileReattach {
		// Said out loud rather than retried forever or dropped in silence.
		// This stops on its own: with no client dialled there is no further
		// death, so no further mark, so this line is printed once per id.
		log.Printf("tmux: giving up re-attaching a content client session=%s after %d "+
			"consecutive attempts that delivered nothing; its state changes are still "+
			"detected fleet-wide (notifications are triggers, not data), only its own "+
			"push latency is lost", id, maxFutileReattach)
		return false
	}
	return true
}

// clearReattach forgets a session id's re-attach bookkeeping. Called when the
// session is observed gone, so a later incarnation of the same id starts with a
// full budget.
func (s *eventStream) clearReattach(id string) {
	s.mu.Lock()
	delete(s.reattach, id)
	s.mu.Unlock()
}

// attachContent opens a content client for a session that appeared after
// the subscription started. Best effort: without it, the session's
// lifecycle is still tracked, only its state changes are not pushed.
func (s *eventStream) attachContent(ctx context.Context, sess fleet.Session) {
	if !s.wantsContent(sess) {
		return
	}
	// muster #873: the client attaches by the multiplexer's name. Dialled with
	// the lock not held: it can wait for the client before it (dialStream).
	mux := cmp.Or(sess.Name, sess.ID)
	conn, err := s.d.dialStream(ctx, mux)
	if errors.Is(err, errCtlUnanswered) {
		s.markUnattached(sess.ID)
		return
	}
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.d.closeStreamClient(conn)
		return
	}
	s.conns[sess.ID] = conn
	s.mu.Unlock()
	// Content notifications share the same trigger path; this stream's
	// engine is already draining it.
	go s.pumpContent(ctx, sess.ID, conn)
}

// wantsContent reports whether this stream should open a content client for sess.
// Only the engine goroutine opens them once the stream runs, so the answer holds
// across the dial, a Close apart.
func (s *eventStream) wantsContent(sess fleet.Session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if _, ok := s.conns[sess.ID]; ok {
		return false
	}
	if !s.filter.Matches(sess.ID, string(sess.Cwd)) {
		return false
	}
	// The same bound as Subscribe's initial pass, and this is the path that
	// actually matters over time: a subscription held for hours meets every
	// session the machine ever creates. Capping only the initial pass would
	// bound the wrong thing — the fleet at t=0 rather than the fleet's
	// accumulated history — and the leak would simply arrive more slowly.
	//
	// conns includes the lifecycle client, hence the +1.
	//
	// Since #172 a slot freed by a client's death can be refilled, by the
	// session that vacated it, on the next read. That is a deliberate change to
	// what the cap means over the life of a subscription — it bounds live
	// clients rather than total dials — and it is the reading the descriptor
	// budget behind the number actually cares about. It does not open the cap to
	// new competition: only a marked id re-attaches, never every matching
	// session on every pass.
	return len(s.conns) < maxContentClients+1
}

// markUnattached leaves a content client for the next pass to open
// (takeReattach), without spending any of the session's re-attach budget.
func (s *eventStream) markUnattached(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.reattach[id]
	st.pending = true
	s.reattach[id] = st
}

// pumpContent drains one content client and, when it dies on its own, reaps
// it.
//
// A content client exits with the session it is attached to. Its
// notifications ending does not mean its process was waited on: for the real
// transport Close is the only place that happens. That is the lifecycle
// supervisor's defect over again, on the content side — dying is not being
// reaped.
//
// The engine's diff covers the plain case: a read that finds the session
// gone calls detachContent, which closes the client. It covers nothing a read
// does not SEE. A session that exits and is re-created under the same id
// between two reads is never observed to close, so its dead client stayed in
// s.conns — a zombie process until the subscription itself closed (measured
// on a real multiplexer: the kill-only case was already reaped, the
// kill-and-recreate case was not). Only this goroutine knows the client died,
// so the reap belongs here rather than in the diff.
//
// Reaping alone left the second half of that case open (#172): the id stays in
// the engine's `known` map, so the diff's !had branch — the only thing that opens
// a content client — never fires for the new incarnation, and the session keeps
// its place in the feed while silently losing its own push triggers. Before the
// reap this was invisible, because the dead client sat in s.conns and the gap
// looked like a live attachment. So this goroutine also leaves the re-attach mark
// the next read acts on; see reattachState.
//
// Bounded where the lifecycle one was not (at most maxContentClients per
// subscription), but not harmless: a dead entry also holds one of those
// slots.
//
// Cancellation is not a death: the stream's own Close cancels first and then
// reaps every client it holds, so returning here avoids a second Close on the
// same shutdown path. Every other return — the session exited, or
// detachContent already closed the client — removes the entry only if it
// still points at THIS client, since the session may have been re-attached
// under the same id in between, and closes it. Close is idempotent on both
// transports, so detachContent having got there first is harmless.
func (s *eventStream) pumpContent(ctx context.Context, session string, conn ctlConn) {
	spoke := pump(conn.Notes(), s.trigger, isContentNote, ctx)
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	if cur, ok := s.conns[session]; ok && cur == conn {
		delete(s.conns, session)
		// This client died while the stream still believed it was the live one
		// for this id, so the session may well still be there — re-created
		// under the same id (#172). Mark it for one re-attach on the next read.
		//
		// Marking only inside this branch is load-bearing twice over. The entry
		// having already moved on means either detachContent closed this client
		// because the engine saw the session gone, or a re-attach replaced it
		// under the same id; in both cases somebody else already decided, and in
		// the first the engine is about to clear this id's bookkeeping — so a
		// mark set outside this branch could be one nothing ever clears.
		st := s.reattach[session]
		st.pending = true
		if spoke {
			st.futile = 0
		} else {
			st.futile++
		}
		s.reattach[session] = st
	}
	s.mu.Unlock()
	s.d.closeStreamClient(conn)

	// A trigger too: the session this client was attached to has demonstrably
	// changed. The lifecycle client normally reports the same exit, but it may
	// itself have been hosted by this session and be mid re-attach.
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

func (s *eventStream) detachContent(id string) {
	s.mu.Lock()
	conn, ok := s.conns[id]
	delete(s.conns, id)
	s.mu.Unlock()
	if ok {
		s.d.closeStreamClient(conn)
	}
}

func (s *eventStream) emit(ctx context.Context, ev fleet.Event) {
	// Cursor and Epoch are deliberately left zero — §7.3 assigns them per
	// service instance, and a driver has neither. See this file's FINDING.
	select {
	case s.out <- ev:
	case <-ctx.Done():
	}
}

// Next blocks until an event is available, ctx is cancelled, or the stream
// ends (§3, §5.5: a req is never expected to poll).
func (s *eventStream) Next(ctx context.Context) (fleet.Event, error) {
	select {
	case <-ctx.Done():
		return fleet.Event{}, ctx.Err()
	case ev, ok := <-s.out:
		if !ok {
			return fleet.Event{}, io.EOF
		}
		return ev, nil
	}
}

// Close reaps every control client this subscription opened, at once or, while
// one is unanswered, as soon as it is (closeStreamClient). A subscription that
// leaked clients would accumulate one attached process per subscribe call,
// which is the failure mode the demand-driven design exists to avoid.
func (s *eventStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conns := make([]ctlConn, 0, len(s.conns))
	for _, c := range s.conns {
		conns = append(conns, c)
	}
	s.conns = map[string]ctlConn{}
	s.reattach = map[string]reattachState{}
	s.mu.Unlock()

	s.cancel()
	for _, c := range conns {
		s.d.closeStreamClient(c)
	}
	return nil
}

// relistGapFor is the pacing function the stream uses: the production one
// unless a test replaced it.
func (d *Driver) relistGapFor(cost time.Duration) time.Duration {
	if d.relistGap != nil {
		return d.relistGap(cost)
	}
	return relistGap(cost)
}

// quotaEvents emits machine.quota for every credential whose block began or
// ended since this stream last looked (muster #490), in credential order so two
// subscribers to one machine see the same sequence. The first pass emits the
// blocks already in force and nothing for credentials that are not.
func (s *eventStream) quotaEvents(ctx context.Context) {
	blocks := s.d.quotaBlocks()
	// Every event carries the whole set, so it stands alone (MachineQuotaPayload).
	all := blocks
	if all == nil {
		all = []fleet.QuotaBlock{}
	}
	now := make(map[string]quotaAnnounced, len(blocks))
	for i := range blocks {
		now[blocks[i].Credential] = announced(blocks[i])
		// A credential already announced as it stands is not announced again. A
		// change of cause (a usage limit that became a refused credential), of
		// the reset time, of the reset_due state or a login change is a new
		// fact, so it is (#623).
		if was, ok := s.quotaBlocked[blocks[i].Credential]; ok && was == now[blocks[i].Credential] {
			continue
		}
		q := blocks[i]
		s.emit(ctx, fleet.Event{
			Machine: s.d.machine,
			Kind:    fleet.EventMachineQuota,
			Payload: fleet.MachineQuotaPayload{
				Machine:    s.d.machine,
				Credential: q.Credential,
				Blocked:    true,
				Quota:      &q,
				Quotas:     all,
			},
		})
	}
	var cleared []string
	for credential := range s.quotaBlocked {
		if _, ok := now[credential]; !ok {
			cleared = append(cleared, credential)
		}
	}
	sort.Strings(cleared)
	for _, credential := range cleared {
		s.emit(ctx, fleet.Event{
			Machine: s.d.machine,
			Kind:    fleet.EventMachineQuota,
			Payload: fleet.MachineQuotaPayload{
				Machine:    s.d.machine,
				Credential: credential,
				Blocked:    false,
				Quotas:     all,
			},
		})
	}
	s.quotaKnown = true
	s.quotaBlocked = now
}
