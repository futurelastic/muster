package opencode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/telemetry"
)

// One long-lived event bus per runtime (muster #563).
//
// # Why the connection is not the subscription's
//
// A runtime frees an event stream only when the client's drop reaches it, and a
// runtime release that never learns of the drop keeps encoding and queueing events
// for a stream nobody reads, with no bound. Every /event connection this driver
// opens and then drops therefore costs the runtime something for good, so HOW OFTEN
// the driver opens and drops them is a cause of load, not only a question of who is
// affected when one of them fails.
//
// Before this, a subscription owned its connections: when a consumer fell behind,
// when one runtime could not be attached, when the service restarted its stream
// for a new filter, every runtime's bus was dropped and opened again at once, and
// under load that fed itself (a slower machine, a consumer further behind, every
// bus dropped again).
//
// # What a busFeed is
//
// A busFeed is the one connection to one server's /event, owned by the driver and
// kept for as long as the server lives. A subscription follows a server by joining
// its feed (a busTap) and leaves it again without touching the connection. So:
//
//   - A consumer that falls behind loses its own subscription (the gap is announced
//     to it) and its own tap, never a runtime's connection.
//   - A subscription that cannot join one server's feed does not end: that server is
//     retried on its own, with a back-off, while the others go on (subscribe.go,
//     retryAttach).
//   - A subscription opened afterwards, for another filter or after a gap, joins the
//     connection that is already there.
//
// # When the connection itself is dropped
//
//   - Nobody has followed the server for busIdleKeep: the last tap left and nothing
//     came back, so there is no one to read for. The window is what lets a filter
//     change or a re-subscribe find the connection still open.
//   - The server stops: parked, replaced, closed, its process gone, or the driver
//     shut down.
//   - The runtime ends it. That is a gap for every tap on it (a change the stream did
//     not carry cannot be recovered from it), and the feed opens a new connection
//     under the re-open rate below.
//
// # Re-opening is rate limited, per runtime
//
// A connection that ends or fails is replaced after a wait that doubles from
// busReopenMin to busReopenMax and is forgiven only by a connection that lasted
// busStable. A first success does not reset it: a connection that keeps opening and
// dying inside seconds is the failure this bounds.
//
// Every open and every end is counted in the telemetry registry, per runtime (the
// session's id is the principal), as opencode.bus-open and opencode.bus-close, and
// each is a line in the driver's log.
const (
	// busTapBuffer is how many parsed events a tap holds for its subscription's
	// reader. Past it that subscription ends with a gap; the connection does not.
	busTapBuffer = 1024
	// defaultBusKeep is how long a feed with no follower keeps its connection.
	defaultBusKeep = 5 * time.Minute
	// busReopenMin and busReopenMax bound the wait before a feed opens its
	// connection again; busStable is how long a connection must have lasted for the
	// wait to start over from the minimum.
	busReopenMin = 500 * time.Millisecond
	busReopenMax = 30 * time.Second
	busStable    = 30 * time.Second
)

// busTap is one subscription's follow of one server's feed.
type busTap struct {
	feed *busFeed
	s    *subscription
	q    chan tapItem
	quit chan struct{}
	once sync.Once
}

// tapItem is what a tap's queue carries: an event, or the end of the connection
// behind it (gap), which comes after every event that preceded it so the gap is
// announced after what came before.
type tapItem struct {
	ev  busEvent
	gap error
}

func (t *busTap) stop() { t.once.Do(func() { close(t.quit) }) }

// run hands the tap's events to its subscription, one at a time, until the tap or
// the subscription ends. A subscription's reads (a permission event's state read,
// a turn's end) block here, never on the connection.
func (t *busTap) run() {
	// muster #816: a panic while handling an event ends this follower's stream as a
	// gap — an event it did not get is a hole it could not otherwise see — and
	// nobody else's.
	defer func() {
		if p := recover(); p != nil {
			d := t.s.d
			d.sayPanic("handling an event of session "+d.runtimeName(t.feed.srv), p)
			t.s.fail(d.gapAfterPanic("handling an event of the runtime's bus"))
		}
	}()
	for {
		select {
		case it := <-t.q:
			if it.gap != nil {
				t.s.fail(it.gap)
				return
			}
			t.s.handle(t.feed.srv, it.ev)
		case <-t.quit:
			return
		case <-t.s.ctx.Done():
			return
		}
	}
}

// busFeed is the one connection to one server's event bus, and who follows it.
type busFeed struct {
	d   *Driver
	srv *server

	mu   sync.Mutex
	taps map[*subscription]*busTap
	// running is whether the loop goroutine is alive; connected whether a connection
	// is open now. changed is closed and replaced whenever either moves, or lastErr
	// is set, so a joiner waits on it.
	running   bool
	connected bool
	changed   chan struct{}
	lastErr   error
	// exitErr is why the loop ended for good, or nil when it ended for want of a
	// follower and may be started again.
	exitErr error
	// retired is set once the loop has ended, whatever the reason: a feed is run once,
	// and the next follower of the server gets a new one.
	retired bool
	cancel  context.CancelFunc
	idle    *time.Timer
}

// errFeedRetired is join's answer on a feed whose loop has ended; the caller asks the
// driver for the server's current feed and joins that.
var errFeedRetired = errors.New("opencode: the event bus feed has ended")

// feedOf is the feed of srv, made on first use.
func (d *Driver) feedOf(srv *server) *busFeed {
	srv.feedMu.Lock()
	defer srv.feedMu.Unlock()
	if srv.feed == nil {
		srv.feed = &busFeed{d: d, srv: srv, taps: map[*subscription]*busTap{}, changed: make(chan struct{})}
		d.feedMu.Lock()
		if d.feeds == nil {
			d.feeds = map[*busFeed]struct{}{}
		}
		d.feeds[srv.feed] = struct{}{}
		d.feedMu.Unlock()
	}
	return srv.feed
}

// joinBus makes s follow srv's bus, through the server's current feed.
func (d *Driver) joinBus(ctx context.Context, srv *server, s *subscription) (*busTap, error) {
	for {
		tap, err := d.feedOf(srv).join(ctx, s)
		if !errors.Is(err, errFeedRetired) {
			return tap, err
		}
	}
}

// signalLocked wakes everything waiting for the feed to change.
func (f *busFeed) signalLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// join makes s a follower of the feed and returns once the connection is open, so
// whatever the server does afterwards is seen. It fails when the server cannot be
// reached within busConnectTimeout; the follow is then dropped again.
func (f *busFeed) join(ctx context.Context, s *subscription) (*busTap, error) {
	f.mu.Lock()
	if f.retired {
		f.mu.Unlock()
		return nil, errFeedRetired
	}
	tap := f.taps[s]
	if tap == nil {
		tap = &busTap{feed: f, s: s, q: make(chan tapItem, busTapBuffer), quit: make(chan struct{})}
		f.taps[s] = tap
		go tap.run()
	}
	if f.idle != nil {
		f.idle.Stop()
		f.idle = nil
	}
	f.startLocked()
	timer := time.NewTimer(f.d.busConnect)
	defer timer.Stop()
	for !f.connected {
		if !f.running {
			err := f.exitErr
			if err == nil {
				err = f.lastErr
			}
			if err == nil {
				err = &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: f.d.machine,
					Message: "the opencode server's event bus is not being followed any more"}
			}
			f.mu.Unlock()
			f.leave(s)
			return nil, err
		}
		ch := f.changed
		f.mu.Unlock()
		var failure error
		select {
		case <-ch:
		case <-timer.C:
			failure = f.lastError()
		case <-ctx.Done():
			failure = ctx.Err()
		}
		if failure != nil {
			f.leave(s)
			return nil, failure
		}
		f.mu.Lock()
	}
	f.mu.Unlock()
	return tap, nil
}

// lastError is the reason the last attempt to open the connection failed, or a
// plain "no answer" when none has failed yet.
func (f *busFeed) lastError() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastErr != nil {
		return f.lastErr
	}
	return &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: f.d.machine,
		Message: "no answer from the local opencode server's event bus"}
}

// leave removes s's follow. The connection stays for busIdleKeep after the last one.
func (f *busFeed) leave(s *subscription) {
	f.mu.Lock()
	tap := f.taps[s]
	delete(f.taps, s)
	if len(f.taps) == 0 && f.running && f.idle == nil {
		keep := f.d.busKeep
		if keep <= 0 {
			f.cancelLocked()
		} else {
			f.idle = time.AfterFunc(keep, f.idleExpired)
		}
	}
	f.mu.Unlock()
	if tap != nil {
		tap.stop()
	}
	s.mu.Lock()
	if s.attached[f.srv] == tap {
		delete(s.attached, f.srv)
	}
	s.mu.Unlock()
}

func (f *busFeed) idleExpired() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.idle = nil
	if len(f.taps) == 0 {
		f.cancelLocked()
	}
}

// cancelLocked ends the connection and the loop, for want of a follower.
func (f *busFeed) cancelLocked() {
	if f.cancel != nil {
		f.cancel()
	}
}

// stopAll ends the feed whatever follows it (the driver shutting down).
func (f *busFeed) stopAll() {
	f.mu.Lock()
	if f.idle != nil {
		f.idle.Stop()
		f.idle = nil
	}
	f.cancelLocked()
	f.mu.Unlock()
}

// startLocked starts the loop if it is not running.
func (f *busFeed) startLocked() {
	if f.running {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	f.running = true
	f.exitErr = nil
	go f.loop(ctx, 0)
}

// loop keeps one connection to the server's bus open, and opens another, at a
// bounded rate, when it ends. first is the wait before the first connection: none,
// or what a loop that panicked left to the one that takes over from it.
func (f *busFeed) loop(ctx context.Context, first time.Duration) {
	d, srv := f.d, f.srv
	wait := first
	next := busReopenMin
	if first > 0 {
		next = doubled(first)
	}
	// What the connection in hand holds, for the recover below: its body, the hold it
	// has on the status cache, and whether followers have been reading from it with no
	// gap announced to them yet.
	var body io.ReadCloser
	var held, followed bool
	// muster #816: a panic here costs the connection, not the feed. Its followers are
	// told of the gap, and another loop connects again at the same bounded rate.
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		d.sayPanic("following the event bus of session "+d.runtimeName(srv), p)
		if body != nil {
			_ = body.Close()
		}
		if held {
			srv.status.detached()
		}
		gap := d.gapAfterPanic("following the runtime's event bus")
		f.mu.Lock()
		f.connected, f.lastErr = false, gap
		f.signalLocked()
		f.mu.Unlock()
		if followed {
			f.lose(gap)
		}
		go f.loop(ctx, max(next, busReopenMin))
	}()
	for {
		if wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				f.exit(nil)
				return
			case <-t.C:
			}
		}
		if ctx.Err() != nil {
			f.exit(nil)
			return
		}
		if d.phaseOf(srv) != phaseRunning {
			f.exit(nil) // parked, replaced or gone: nothing to listen to; its successor has its own feed
			return
		}

		opened := time.Now()
		var err error
		body, err = d.openBus(ctx, srv)
		d.noteBus("opencode.bus-open", srv, time.Since(opened), err != nil)
		if err != nil {
			if ctx.Err() != nil {
				f.exit(nil)
				return
			}
			if errors.Is(err, driver.ErrUnsupported) {
				f.exit(err) // a statement about the substrate: asking again changes nothing
				return
			}
			f.mu.Lock()
			f.lastErr = err
			f.signalLocked()
			f.mu.Unlock()
			wait, next = next, doubled(next)
			continue
		}

		// muster #419: the server's status may be kept for longer while a stream
		// announces its changes (statuscache.go).
		srv.status.attached()
		held = true
		d.say("opencode: opened the event bus of session %s", d.runtimeName(srv))
		f.mu.Lock()
		f.connected, f.lastErr = true, nil
		f.signalLocked()
		f.mu.Unlock()
		followed = true

		lived := time.Now()
		readErr := readSSE(body, busMaxEventBytes, func(data []byte) { f.dispatch(data) })
		_ = body.Close()
		body = nil
		age := time.Since(lived)
		// Before the wait the outcome makes: from here nothing announces this
		// server's changes any more.
		srv.status.detached()
		held = false
		f.mu.Lock()
		f.connected = false
		f.signalLocked()
		f.mu.Unlock()
		d.noteBus("opencode.bus-close", srv, age, false)
		d.say("opencode: the event bus of session %s ended after %s (%v)", d.runtimeName(srv), age.Round(time.Millisecond), readErr)

		if ctx.Err() != nil {
			f.exit(nil)
			return
		}
		if d.busSettled(ctx, srv) {
			f.exit(nil)
			return
		}
		// The runtime is alive and the connection ended: what it said in the meantime
		// was not seen. Every follower is told, and follows again from a fresh baseline.
		f.gap(readErr)
		followed = false
		if age >= busStable {
			next = busReopenMin
		}
		wait, next = next, doubled(next)
	}
}

func doubled(d time.Duration) time.Duration {
	d *= 2
	if d > busReopenMax {
		return busReopenMax
	}
	return d
}

// exit ends the loop: every follower is detached, and a later join may start it
// again unless err says it never can.
func (f *busFeed) exit(err error) {
	f.mu.Lock()
	taps := f.takeTapsLocked()
	f.running, f.connected, f.exitErr, f.retired = false, false, err, true
	if f.cancel != nil {
		f.cancel()
		f.cancel = nil
	}
	if f.idle != nil {
		f.idle.Stop()
		f.idle = nil
	}
	f.signalLocked()
	f.mu.Unlock()
	f.d.feedMu.Lock()
	delete(f.d.feeds, f)
	f.d.feedMu.Unlock()
	f.srv.feedMu.Lock()
	if f.srv.feed == f {
		f.srv.feed = nil
	}
	f.srv.feedMu.Unlock()
	for _, t := range taps {
		t.stop()
		t.s.mu.Lock()
		if t.s.attached[f.srv] == t {
			delete(t.s.attached, f.srv)
		}
		t.s.mu.Unlock()
	}
}

func (f *busFeed) takeTapsLocked() []*busTap {
	taps := make([]*busTap, 0, len(f.taps))
	for s, t := range f.taps {
		taps = append(taps, t)
		delete(f.taps, s)
	}
	return taps
}

// gap ends every follow of this feed with a gap, as a subscription that read a
// bus ending used to. The connection is not what ends: the feed opens another.
func (f *busFeed) gap(cause error) {
	if cause == nil || errors.Is(cause, io.EOF) {
		cause = errors.New("the server closed the stream")
	}
	f.lose(&fleet.Error{
		Kind:      fleet.ErrorUnreachable,
		Message:   fmt.Sprintf("the runtime's event bus connection ended (%v); changes after this point were not seen", cause),
		Machine:   f.d.machine,
		Retryable: true,
	})
}

// lose ends every follow of this feed with err, each after the events it was
// already handed.
func (f *busFeed) lose(err *fleet.Error) {
	f.mu.Lock()
	taps := f.takeTapsLocked()
	if len(taps) == 0 {
		// Nobody left: the connection is kept for the idle window like any other.
		if f.d.busKeep <= 0 {
			f.cancelLocked()
		} else if f.idle == nil {
			f.idle = time.AfterFunc(f.d.busKeep, f.idleExpired)
		}
	}
	f.mu.Unlock()
	for _, t := range taps {
		t.s.mu.Lock()
		if t.s.attached[f.srv] == t {
			delete(t.s.attached, f.srv)
		}
		t.s.mu.Unlock()
		select {
		case t.q <- tapItem{gap: err}: // its reader ends the stream once it has read what came before
		default:
			t.stop()
			t.s.fail(err)
		}
	}
}

// dispatch decodes one event of the connection, translates it into the 1.x
// events the rest of the driver reads when the server speaks 2.x (wire2_event.go,
// muster #700) and hands each to every follower. What it does for the SERVER is
// done once, here: what the driver has read of the server is the server's, not any
// subscription's.
func (f *busFeed) dispatch(data []byte) {
	// muster #816: a panic costs this event. What it said is unknown, so what was
	// read of the server is dropped and every follower is told of the gap; the
	// connection stays.
	defer func() {
		if p := recover(); p != nil {
			f.d.sayPanic("an event of the bus of session "+f.d.runtimeName(f.srv), p)
			f.srv.status.recordMoved()
			f.srv.status.invalidate()
			f.lose(f.d.gapAfterPanic("an event of the runtime's bus"))
		}
	}()
	evs, ok := busEvents(f.srv.wire, data)
	if !ok {
		return
	}
	srv, d := f.srv, f.d
	d.reached(reachedDispatch)
	d.noteLive(srv) // muster #583: a runtime that writes events is not one that answers nothing
	now := d.now()
	moved, dropped := false, false
	for _, ev := range evs {
		// muster #626, corrected by #680: what the bus said about an assistant message the
		// runtime announced, kept with the server so a replacement can name what was
		// measured. An open message is not proof a model request is out, so it no longer
		// tells a long model request from a hang.
		srv.upstream.observe(ev.Type, ev.Properties, now)
		// muster #419: first, so reads a follower makes at once see the change.
		moved = moved || busEventMovesRecord(ev.Type)
		// muster #421: the same events mean the session is doing something. Heartbeats
		// and the connection notice are not among them: a stream the service keeps
		// open would otherwise keep every server awake for ever.
		dropped = dropped || busEventDrops(ev.Type)
	}
	if moved {
		srv.status.recordMoved() // muster #558
	}
	if dropped {
		srv.status.invalidate()
		srv.touch(now)
	}

	f.hand(evs)
}

// announceQuestion tells srv's followers to look at session id again: moving on to
// the next question of an ask is this driver's doing, so the runtime raises
// nothing (muster #812). It goes through the taps' queues, so it is read in order
// with what the runtime said.
func (d *Driver) announceQuestion(srv *server, id string) {
	srv.feedMu.Lock()
	f := srv.feed
	srv.feedMu.Unlock()
	if f != nil {
		f.hand([]busEvent{wire2SessionEvent("question.asked", id)})
	}
}

// hand queues evs for every follower of the feed.
func (f *busFeed) hand(evs []busEvent) {
	d := f.d
	f.mu.Lock()
	var slow []*busTap
	// One 1.x event is one item; a 2.x event that translates into none is dropped
	// whole, and one that translates into several is the several it named.
tap:
	for _, t := range f.taps {
		for _, ev := range evs {
			select {
			case t.q <- tapItem{ev: ev}:
			default:
				slow = append(slow, t)
				continue tap
			}
		}
	}
	f.mu.Unlock()
	// A follower that cannot keep up loses its own stream, with the gap announced to
	// it. The connection, and every other follower, go on.
	for _, t := range slow {
		f.leave(t.s)
		t.s.fail(&fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   "the driver's event stream fell behind its consumer; events after this point were not delivered",
			Machine:   d.machine,
			Retryable: true,
		})
	}
}

// busSettled decides, once a connection ended, whether the server is still one to
// listen to. It waits briefly for the process behind the connection so a close or
// a crash is not mistaken for a gap.
func (d *Driver) busSettled(ctx context.Context, srv *server) bool {
	if d.shared == nil && srv.proc != nil {
		select {
		case <-srv.proc.done:
		case <-time.After(busExitWait):
		case <-ctx.Done():
			return true
		}
		// muster #627: once the process is gone, wait for the one place that decides
		// whether its end was the kernel's OOM kill, so an OOM stop is parked before
		// this announces a close. A connection that ended while the runtime is still
		// alive is a gap: nothing here waits on a decision that has not come, and
		// exited() is false then. A server no decision is made about (an adopted
		// runtime) has no channel and does not wait.
		if srv.proc.exited() && srv.oomSettled != nil {
			select {
			case <-srv.oomSettled:
			case <-ctx.Done():
				return true
			}
		}
		if srv.stoppedOnPurpose() {
			// muster #421: stopped on purpose, to be started again by the next input; or
			// (muster #513) replaced because it answered nothing useful. Not a gap and
			// not a closed session: the stream was told the session was idle and it
			// still is. It is attached to the new server when there is one.
			return true
		}
		d.mu.RLock()
		shut := d.closed
		d.mu.RUnlock()
		switch {
		case srv.gone.Load() || shut:
			return true // closed on purpose, announced by whoever closed it
		case srv.proc.exited():
			d.announceProcessGone(srv)
			return true
		}
	}
	return false
}

// noteBus counts one open or end of a runtime's bus, per runtime.
func (d *Driver) noteBus(name string, srv *server, took time.Duration, failed bool) {
	telemetry.Default().Observe(telemetry.KindLoop, name, d.runtimeName(srv), took, failed)
}

// runtimeName is how a runtime is named in the log and the metrics: the session it
// serves, "shared" for the test seam's one server for all.
func (d *Driver) runtimeName(srv *server) string {
	if d.shared != nil && srv == d.shared {
		return "shared"
	}
	if id, ok := d.sessionOf(srv); ok {
		return id
	}
	return "unattached"
}

// stopFeeds ends every feed; Shutdown calls it.
func (d *Driver) stopFeeds() {
	d.feedMu.Lock()
	feeds := make([]*busFeed, 0, len(d.feeds))
	for f := range d.feeds {
		feeds = append(feeds, f)
	}
	d.feedMu.Unlock()
	for _, f := range feeds {
		f.stopAll()
	}
}
