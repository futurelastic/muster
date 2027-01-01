package opencode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #816: a panic on a goroutine this driver starts is recovered, logged,
// costs no more than what that goroutine was working on, and leaves nothing
// waiting on it. Without its recover each of these ends the test process.

const injected = "injected panic"

// boom is a transport that panics once, on the first request that matches what
// it is armed with: a defect inside a read, without one in the reader to lean on.
type boom struct {
	next  http.RoundTripper
	match atomic.Pointer[func(*http.Request) bool]
	// after sends the request first, so that it was on the wire when the panic came.
	after atomic.Bool
}

func newBoom(next http.RoundTripper) *boom {
	if next == nil {
		next = http.DefaultTransport
	}
	return &boom{next: next}
}

func (b *boom) arm(match func(*http.Request) bool) { b.match.Store(&match) }

func (b *boom) armOn(method, path string) {
	b.arm(func(r *http.Request) bool { return r.Method == method && r.URL.Path == path })
}

func (b *boom) fired() bool { return b.match.Load() == nil }

func (b *boom) client() *http.Client { return &http.Client{Transport: b} }

func (b *boom) RoundTrip(r *http.Request) (*http.Response, error) {
	m := b.match.Load()
	if m == nil || !(*m)(r) || !b.match.CompareAndSwap(m, nil) {
		return b.next.RoundTrip(r)
	}
	if b.after.Load() {
		resp, err := b.next.RoundTrip(r)
		if err == nil {
			resp.Body.Close()
		}
	}
	panic(injected)
}

// panicAt returns a seam function that panics once, at site, when armed.
func panicAt(site string, armed *atomic.Bool) func(string) {
	return func(at string) {
		if at == site && armed.CompareAndSwap(true, false) {
			panic(injected)
		}
	}
}

// boomRig is a driver over the fake runtime whose requests go through a boom.
func boomRig(t *testing.T, extra ...Option) (*fakeServer, *Driver, *boom, *parkLog) {
	t.Helper()
	f := newFakeServer(t)
	b := newBoom(f.srv.Client().Transport)
	sink := &parkLog{}
	opts := append([]Option{WithHTTPClient(b.client()), WithLogf(sink.logf)}, extra...)
	d, err := newDriverWithOptions(t, f, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return f, d, b, sink
}

func waitForPanicLine(t *testing.T, sink *parkLog, what string) {
	t.Helper()
	waitFor(t, "the panic to be logged: "+what, func() bool { return sink.has(what + " panicked and was recovered") })
}

func wantNoPanicValue(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil || strings.Contains(err.Error(), injected) {
		t.Fatalf("%s: %v, want an error that does not carry the panic's value", what, err)
	}
}

// gapOf reads s until it ends and returns what ended it.
func gapOf(t *testing.T, s driver.EventStream) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		if _, err := s.Next(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatalf("the stream did not end: %v", err)
			}
			return err
		}
	}
}

func TestRecover_ASharedStatusReadThatPanickedIsAnErrorForItsWaiters(t *testing.T) {
	_, d, b, sink := boomRig(t)
	ref := createOne(t, d, "/work/x", "k1")
	known, _ := d.wasSeen(ref.ID)
	// A listing had already given this server up as slow.
	known.srv.status.noteMissedBudget()

	b.armOn("GET", "/session/status")
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_, err := d.statusOf(ctx, known.srv)
	wantNoPanicValue(t, "the waiter of a read that panicked", err)
	if ctx.Err() != nil {
		t.Fatal("the waiter was left to run out its own time")
	}
	waitForPanicLine(t, sink, "a shared read of a runtime")

	known.srv.status.mu.Lock()
	missed := known.srv.status.missedBudget
	known.srv.status.mu.Unlock()
	if missed {
		t.Error("a read that panicked left the server marked slow, so listings would go on serving the last state")
	}
	if _, err := d.statusOf(ctx, known.srv); err != nil {
		t.Fatalf("the next read: %v", err)
	}
}

func TestRecover_AListingThatPanickedLosesOnlyWhatItWasReading(t *testing.T) {
	var armed atomic.Bool
	var site atomic.Value
	_, d, _, sink := boomRig(t)
	d.onReached = func(at string) {
		if at == site.Load() {
			panicAt(at, &armed)(at)
		}
	}
	ref := createOne(t, d, "/work/x", "k1")

	site.Store(reachedListing)
	armed.Store(true)
	got := listed(t, d)[ref.ID]
	if got.State.Status != fleet.StatusUnknown || strings.Contains(got.State.Evidence, injected) {
		t.Errorf("state = %s (%s), want unknown without the panic's value", got.State.Status, got.State.Evidence)
	}
	waitForPanicLine(t, sink, "the listing's read of session shared")

	// After the status has answered, a panic costs only the turn read that follows it.
	site.Store(reachedListingTurns)
	armed.Store(true)
	if got := listed(t, d)[ref.ID]; got.State.Status != fleet.StatusIdle {
		t.Errorf("state = %s (%s), want the status that was read", got.State.Status, got.State.Evidence)
	}
	if armed.Load() {
		t.Error("the listing never reached its turn read")
	}
}

func TestRecover_AFollowerThatPanickedGetsAGapAndTheOthersGoOn(t *testing.T) {
	f, d, b, sink := boomRig(t)
	ref := createOne(t, d, "/work/x", "k1")
	one := subscribe(t, d, driver.SubscribeFilter{})
	two := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })

	// The permission event makes each follower read the session on its own goroutine.
	b.armOn("GET", "/session/"+ref.ID)
	f.emit("permission.replied", map[string]any{"sessionID": ref.ID})
	waitFor(t, "a read to panic", b.fired)
	waitForPanicLine(t, sink, "handling an event of session shared")

	var ended, going int
	for _, s := range []driver.EventStream{one, two} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_, err := s.Next(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			ended++
			var fe *fleet.Error
			if !errors.As(err, &fe) || !fe.Retryable || strings.Contains(err.Error(), injected) {
				t.Errorf("the stream ended with %v, want a retryable gap without the panic's value", err)
			}
		default:
			going++
		}
		cancel()
	}
	if ended != 1 || going != 1 {
		t.Fatalf("%d streams ended and %d went on, want one of each", ended, going)
	}
	if f.busConns() != 1 {
		t.Errorf("bus connections = %d, want the one, kept", f.busConns())
	}
}

func TestRecover_ABusEventThatPanickedIsAGapOnTheSameConnection(t *testing.T) {
	var armed atomic.Bool
	f, d, _, sink := boomRig(t)
	d.onReached = panicAt(reachedDispatch, &armed)
	ref := createOne(t, d, "/work/x", "k1")
	s := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })

	armed.Store(true)
	f.emit("session.status", map[string]any{"sessionID": ref.ID, "status": map[string]any{"type": "busy"}})
	if err := gapOf(t, s); strings.Contains(err.Error(), injected) {
		t.Errorf("gap = %v, want one without the panic's value", err)
	}
	waitForPanicLine(t, sink, "an event of the bus of session shared")

	again := subscribe(t, d, driver.SubscribeFilter{})
	f.setBusy(ref.ID)
	f.emit("session.status", map[string]any{"sessionID": ref.ID, "status": map[string]any{"type": "busy"}})
	if ev := next(t, again); ev.Kind != fleet.EventSessionState {
		t.Errorf("the next event = %s, want a session.state", ev.Kind)
	}
	if n := f.busOpens(); n != 1 {
		t.Errorf("the bus was opened %d times, want once: the connection is kept", n)
	}
}

func TestRecover_ABusLoopThatPanickedConnectsAgain(t *testing.T) {
	t.Run("while opening", func(t *testing.T) {
		f, d, b, sink := boomRig(t)
		ref := createOne(t, d, "/work/x", "k1")
		b.armOn("GET", "/event")
		s := subscribe(t, d, driver.SubscribeFilter{})
		waitForPanicLine(t, sink, "following the event bus of session shared")
		waitFor(t, "another connection", func() bool { return f.busConns() == 1 })
		f.setBusy(ref.ID)
		f.emit("session.status", map[string]any{"sessionID": ref.ID, "status": map[string]any{"type": "busy"}})
		if ev := next(t, s); ev.Kind != fleet.EventSessionState {
			t.Errorf("the next event = %s, want a session.state", ev.Kind)
		}
	})
	t.Run("with followers on the connection", func(t *testing.T) {
		var armed atomic.Bool
		f, d, _, sink := boomRig(t)
		d.logf = func(format string, args ...any) {
			if strings.Contains(format, "ended after") && armed.CompareAndSwap(true, false) {
				panic(injected)
			}
			sink.logf(format, args...)
		}
		ref := createOne(t, d, "/work/x", "k1")
		s := subscribe(t, d, driver.SubscribeFilter{})
		waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })

		armed.Store(true)
		f.cutBus()
		if err := gapOf(t, s); strings.Contains(err.Error(), injected) {
			t.Errorf("gap = %v, want one without the panic's value", err)
		}
		waitForPanicLine(t, sink, "following the event bus of session shared")
		again := subscribe(t, d, driver.SubscribeFilter{})
		waitFor(t, "another connection", func() bool { return f.busConns() == 1 })
		f.setBusy(ref.ID)
		f.emit("session.status", map[string]any{"sessionID": ref.ID, "status": map[string]any{"type": "busy"}})
		if ev := next(t, again); ev.Kind != fleet.EventSessionState {
			t.Errorf("the next event = %s, want a session.state", ev.Kind)
		}
	})
}

func TestRecover_ALateAttachThatPanickedEndsTheStreamAsAGap(t *testing.T) {
	f, d, b, sink := boomRig(t)
	ref := createOne(t, d, "/work/x", "k1")
	s := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })
	known, _ := d.wasSeen(ref.ID)
	sub := s.(*subscription)

	// What a late attach ends in: it reads where the server's sessions stand.
	b.armOn("GET", "/session/"+ref.ID)
	sub.retryAttach(known.srv)
	waitForPanicLine(t, sink, "attaching late to the event bus of session shared")
	if err := gapOf(t, s); strings.Contains(err.Error(), injected) {
		t.Errorf("gap = %v, want one without the panic's value", err)
	}
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if len(sub.retrying) != 0 {
		t.Error("the server is still marked as being retried")
	}
}

// A send that panics is answered like any post that failed, and leaves the
// session unlocked: the next send goes through.
func TestRecover_ASendThatPanicked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		onWire  bool
		outcome fleet.Outcome
	}{
		{name: "before the prompt is on the wire"},
		{name: "with the prompt on the wire", onWire: true, outcome: fleet.OutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBoom(nil)
			// An isolated driver with an idle bound: the send holds a real lock.
			d, _, sink, _ := newParkDriver(t, WithHTTPClient(b.client()))
			sess := mustCreate(t, d, "k1", fleet.SessionSpec{})

			b.after.Store(tc.onWire)
			b.armOn("POST", "/session/"+sess.ID+"/prompt_async")
			rcpt, err := sendText(t, d, sess.SessionRef, "hello")
			if tc.onWire {
				if err != nil || rcpt.Outcome != tc.outcome {
					t.Fatalf("Send = %+v, %v; want %s", rcpt, err, tc.outcome)
				}
				again, err := sendText(t, d, sess.SessionRef, "hello")
				if err != nil || again.Outcome != fleet.OutcomeUnknown || !again.NothingWritten {
					t.Errorf("the repeat = %+v, %v; want unknown from what is kept, with nothing posted", again, err)
				}
			} else {
				var fe *fleet.Error
				if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable ||
					!strings.Contains(fe.Message, "nothing was sent") || strings.Contains(fe.Message, injected) {
					t.Fatalf("Send = %+v, %v; want a retryable unreachable that says nothing was sent", rcpt, err)
				}
			}
			waitForPanicLine(t, sink, "sending to session "+sess.ID)
			if rcpt, err := sendText(t, d, sess.SessionRef, "carry on"); err != nil || rcpt.Outcome != fleet.OutcomeQueued {
				t.Errorf("the next send = %+v, %v; want it queued", rcpt, err)
			}
		})
	}
}

func TestRecover_WaitingMessagesOfASendThatPanickedStillWait(t *testing.T) {
	f, d, b, _ := boomRig(t, WithStateDir(t.TempDir()))
	t.Cleanup(d.stopNextTurn)
	ref := createOne(t, d, "/work/x", "k-816")
	stageWaiting(t, d, ref, "a", 1, "first")
	stageWaiting(t, d, ref, "b", 2, "second")

	b.arm(func(r *http.Request) bool {
		return r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/session/"+ref.ID+"/")
	})
	send := func(text string) (fleet.DeliveryReceipt, error) {
		return d.Send(context.Background(), fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID},
			text, driver.SendOptions{Submit: true})
	}
	_, err := send("go on")
	wantNoPanicValue(t, "the send whose first post panicked", err)
	if got := polled(t, d, ref); len(got) != 0 {
		t.Fatalf("waiting messages ended as %v, want them still waiting", got)
	}

	if rcpt, err := send("go on"); err != nil || rcpt.Outcome != fleet.OutcomeQueued {
		t.Fatalf("the next send = %+v, %v; want it queued", rcpt, err)
	}
	var texts []string
	for _, p := range f.promptsFor(ref.ID) {
		texts = append(texts, p.text)
	}
	if len(texts) != 3 {
		t.Fatalf("prompts = %q, want the two that waited and then the send", texts)
	}
}

// The follower that posts a waiting message as a turn starts has been recovered
// since muster #808; what it had taken to post goes back to wait.
func TestRecover_ANextTurnFollowerThatPanickedLeavesTheMessageWaiting(t *testing.T) {
	f, d, b, sink := boomRig(t, WithStateDir(t.TempDir()))
	t.Cleanup(d.stopNextTurn)
	ref := createOne(t, d, "/work/x", "k-816-follow")

	b.arm(func(r *http.Request) bool {
		return r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/session/"+ref.ID+"/")
	})
	setBusy(f, ref.ID, true)
	stageWaiting(t, d, ref, "a", 1, "first")
	waitForPanicLine(t, sink, "following a session for its next turn")
	waitFor(t, "the follow to end", func() bool {
		d.waitMu.Lock()
		defer d.waitMu.Unlock()
		return len(d.waitFollow) == 0
	})
	if got := polled(t, d, ref); len(got) != 0 {
		t.Fatalf("waiting messages ended as %v, want it still waiting", got)
	}
	// The next one staged is followed again, and both are written.
	stageWaiting(t, d, ref, "b", 2, "second")
	waitFor(t, "both messages to be written", func() bool { return len(f.promptsFor(ref.ID)) == 2 })
}

func TestRecover_AStartUpCatalogReadThatPanickedKeepsTheStoredList(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a"}}, nil)
	d1 := catalogDriver(t, state)
	waitFor(t, "the read to list the models", func() bool { return d1.Models().Source == fleet.ModelsFromRuntime })
	refreshed(t, d1)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	b := newBoom(nil)
	b.arm(func(r *http.Request) bool { return r.URL.Path == "/config/providers" })
	sink := &parkLog{}
	d2 := catalogDriver(t, state, WithHTTPClient(b.client()), WithLogf(sink.logf))
	refreshed(t, d2)
	if !b.fired() {
		t.Fatal("the start-up read never asked")
	}
	waitForPanicLine(t, sink, "the refresh of the model catalog")
	wantIDs(t, "after a read that panicked", d2.Models(), "openai/gpt-a")
	if n := liveCount(d2); n != 0 {
		t.Errorf("%d servers tracked, want none: the one started to ask is stopped", n)
	}
}

func TestRecover_AMessagingQuestionThatPanickedIsUnconfirmed(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	b := newBoom(nil)
	sink := &parkLog{}
	d, _ := messagingDriver(t, WithHTTPClient(b.client()), WithLogf(sink.logf))
	b.arm(func(r *http.Request) bool { return r.Method == "GET" && r.URL.Path == "/mcp" })
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	waitForPanicLine(t, sink, "asking a runtime about the messaging tool")
	want := fleet.MessagingTool{Reason: messagingUnconfirmed}
	waitFor(t, "the session to say the tool is unconfirmed", func() bool {
		got := toolStateOf(t, d, sess.ID)
		return got != nil && *got == want
	})
}

func TestRecover_ALateMessagingReportThatPanicked(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	_, creds := credentialStoreForTest(t)
	b := newBoom(nil)
	sink := &parkLog{}
	d := newStateDriver(t, t.TempDir(), WithSessionCredentials(creds), WithMessagingTool(messagingTestURL),
		shortMessagingWait(), WithHTTPClient(b.client()), WithLogf(sink.logf))
	t.Cleanup(func() { _ = d.Shutdown() })
	cwd := t.TempDir()
	release := holdTheTool(t, cwd)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})

	b.armOn("GET", "/session/"+sess.ID)
	release()
	waitForPanicLine(t, sink, "reporting a late answer about the messaging tool")
	if got := toolStateOf(t, d, sess.ID); got == nil || !got.Available {
		t.Errorf("the tool = %+v, want the answer that arrived", got)
	}
}

func TestRecover_AMemoryPassThatPanickedOnOneSessionChecksTheOthers(t *testing.T) {
	var panicPid atomic.Int64
	sink := &parkLog{}
	var rss atomic.Int64
	d := newStateDriver(t, t.TempDir(), WithLogf(sink.logf), WithMemoryLimit(testLimit),
		withRSS(func(pid int) (int64, bool) {
			if int64(pid) == panicPid.Load() {
				panic(injected)
			}
			return rss.Load(), true
		}))
	t.Cleanup(func() { _ = d.Shutdown() })
	d.stopMemorySweep() // the passes are this test's own
	first := mustCreate(t, d, "k1", fleet.SessionSpec{})
	second := mustCreate(t, d, "k2", fleet.SessionSpec{})
	one, _ := d.wasSeen(first.ID)
	two, _ := d.wasSeen(second.ID)

	panicPid.Store(int64(pidOf(one.srv)))
	rss.Store(testLimit + 1)
	d.checkMemory(nil)
	waitForPanicLine(t, sink, "the memory check of session "+first.ID)
	if d.phaseOf(one.srv) != phaseRunning {
		t.Errorf("the session whose measure panicked: phase %d, want running", d.phaseOf(one.srv))
	}
	if d.phaseOf(two.srv) != phaseParked {
		t.Errorf("the other session: phase %d, want stopped for its memory", d.phaseOf(two.srv))
	}
}

// A panic while reading how the last turn ended does not leave a session over its
// limit running.
func TestRecover_AStopForMemoryWhoseReadPanickedStillStops(t *testing.T) {
	b := newBoom(nil)
	sink := &parkLog{}
	var rss atomic.Int64
	d := newStateDriver(t, t.TempDir(), WithLogf(sink.logf), WithMemoryLimit(testLimit), WithHTTPClient(b.client()),
		withRSS(func(int) (int64, bool) { return rss.Load(), true }))
	t.Cleanup(func() { _ = d.Shutdown() })
	d.stopMemorySweep()
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)

	b.armOn("GET", "/session/status")
	rss.Store(testLimit + 1)
	d.checkMemory(nil)
	waitForPanicLine(t, sink, "reading how the last turn of session "+sess.ID+" ended")
	if d.phaseOf(known.srv) != phaseParked {
		t.Fatalf("phase = %d, want stopped for its memory", d.phaseOf(known.srv))
	}
}

func TestRecover_ABudgetPassWhoseIdleReadPanickedStillGivesMemoryBack(t *testing.T) {
	b := newBoom(nil)
	sink := &parkLog{}
	var rss atomic.Int64
	d := newStateDriver(t, t.TempDir(), WithLogf(sink.logf), WithMemoryBudget(testBudget), WithHTTPClient(b.client()),
		withRSS(func(int) (int64, bool) { return rss.Load(), true }))
	t.Cleanup(func() { _ = d.Shutdown() })
	d.stopMemorySweep()
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)

	b.armOn("GET", "/session/status")
	rss.Store(testBudget + 1)
	d.checkMemory(nil)
	waitForPanicLine(t, sink, "the idle check of session "+sess.ID)
	if d.phaseOf(known.srv) != phaseParked {
		t.Fatalf("phase = %d, want stopped for the budget", d.phaseOf(known.srv))
	}
}

func TestRecover_AnIdlePassThatPanickedOnOneSessionChecksTheOthers(t *testing.T) {
	b := newBoom(nil)
	d, clock, sink, _ := newParkDriver(t, WithHTTPClient(b.client()))
	d.stopIdleSweep()
	d.idleStopCh = nil // the passes are this test's own
	first := mustCreate(t, d, "k1", fleet.SessionSpec{})
	second := mustCreate(t, d, "k2", fleet.SessionSpec{})
	one, _ := d.wasSeen(first.ID)
	two, _ := d.wasSeen(second.ID)

	clock.advance(parkBound + time.Second)
	b.arm(func(r *http.Request) bool { return r.URL.Path == "/permission" })
	d.parkIdle()
	waitFor(t, "the panic to be logged", func() bool { return sink.has("the idle check of session ") && sink.has("panicked and was recovered") })
	parked := func(srv *server) bool { return d.phaseOf(srv) == phaseParked }
	if parked(one.srv) == parked(two.srv) {
		t.Fatalf("parked = %v and %v, want the one whose read panicked left running and the other parked",
			parked(one.srv), parked(two.srv))
	}
	clock.advance(parkBound + time.Second)
	d.parkIdle()
	if !parked(one.srv) || !parked(two.srv) {
		t.Errorf("after the next pass parked = %v and %v, want both: no lock is left held", parked(one.srv), parked(two.srv))
	}
}

func TestRecover_AStartThatPanickedAtAServiceStartListsTheSessionUnknown(t *testing.T) {
	state := t.TempDir()
	d1 := newStateDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "survivor"})
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	b := newBoom(nil)
	b.armOn("GET", "/session/"+sess.ID)
	sink := &parkLog{}
	d2 := newStateDriver(t, state, WithHTTPClient(b.client()), WithLogf(sink.logf))
	t.Cleanup(func() { _ = d2.Shutdown() })
	waitForPanicLine(t, sink, "starting the runtime of session "+sess.ID)
	got, ok := listed(t, d2)[sess.ID]
	if !ok || got.State.Status != fleet.StatusUnknown || !strings.Contains(got.State.Evidence, "could not be relaunched") ||
		strings.Contains(got.State.Evidence, injected) {
		t.Fatalf("listed %v as %s (%s), want unknown: could not be relaunched", ok, got.State.Status, got.State.Evidence)
	}
	if n := liveCount(d2); n != 0 {
		t.Errorf("%d servers tracked, want none: the one that was started is stopped", n)
	}
}

func TestRecover_AReviveThatPanickedLeavesTheSessionParkedAndUnlocked(t *testing.T) {
	b := newBoom(nil)
	d, clock, sink, _ := newParkDriver(t, WithHTTPClient(b.client()))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	parkSession(t, d, clock, sess.ID)

	b.armOn("GET", "/session/"+sess.ID)
	_, err := sendText(t, d, sess.SessionRef, "wake")
	wantNoPanicValue(t, "the send that started it", err)
	waitForPanicLine(t, sink, "starting the runtime of session "+sess.ID)
	if rcpt, err := sendText(t, d, sess.SessionRef, "wake again"); err != nil || rcpt.Outcome != fleet.OutcomeQueued {
		t.Errorf("the next send = %+v, %v; want it queued", rcpt, err)
	}
}

// Whatever panics while a send has the session locked, the next send gets the lock:
// the send recovers and the service goes on, so nothing else would ever free it.
func TestRecover_APanicWithTheSessionLockedDoesNotLeaveItLocked(t *testing.T) {
	d, clock, sink, _ := newParkDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	parkSession(t, d, clock, sess.ID)

	// A follower with no context panics as the started session is announced to it,
	// which is after the start and before the send is handed the lock.
	broken := &subscription{d: d, attached: map[*server]*busTap{}}
	d.subMu.Lock()
	if d.subs == nil {
		d.subs = map[*subscription]struct{}{}
	}
	d.subs[broken] = struct{}{}
	d.subMu.Unlock()
	_, err := sendText(t, d, sess.SessionRef, "wake")
	d.subMu.Lock()
	delete(d.subs, broken)
	d.subMu.Unlock()
	if err == nil {
		t.Fatal("the send that panicked reported no error")
	}
	waitForPanicLine(t, sink, "sending to session "+sess.ID)

	if rcpt, err := sendText(t, d, sess.SessionRef, "wake again"); err != nil || rcpt.Outcome != fleet.OutcomeQueued {
		t.Errorf("the next send = %+v, %v; want it queued", rcpt, err)
	}
}

func TestRecover_AMoveThatPanicked(t *testing.T) {
	t.Run("in its start", func(t *testing.T) {
		d := moveDriver(t)
		d.markSeen("ses_a", knownSession{name: "a", startedAt: time.Now()})
		d.moveStart = func(context.Context, *sessionRecord, map[string]string) (*server, *fleet.TurnEnd, error) {
			panic(injected)
		}
		finished := make(chan error, 1)
		m := d.startMove(&sessionRecord{ID: "ses_a"}, nil, time.Minute, 1, func(_ *server, _ *fleet.TurnEnd, err error) {
			finished <- err
		})
		out := waitMove(context.Background(), m)
		wantNoPanicValue(t, "the move", out.err)
		wantNoPanicValue(t, "what finish was told", <-finished)
		if d.moveFor("ses_a") != nil {
			t.Error("the move was not forgotten")
		}
	})
	t.Run("in its finish", func(t *testing.T) {
		d := moveDriver(t)
		d.markSeen("ses_b", knownSession{name: "b", startedAt: time.Now()})
		d.moveStart = func(context.Context, *sessionRecord, map[string]string) (*server, *fleet.TurnEnd, error) {
			return &server{}, nil, nil
		}
		m := d.startMove(&sessionRecord{ID: "ses_b"}, nil, time.Minute, 1, func(*server, *fleet.TurnEnd, error) {
			panic(injected)
		})
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		if out := waitMove(ctx, m); out.timedOut {
			t.Fatal("the waiter of a move whose finish panicked was left waiting")
		}
		if d.moveFor("ses_b") != nil {
			t.Error("the move was not forgotten")
		}
		if !d.lifeLock("ses_b").TryLock() {
			t.Error("the session's lock is still held")
		}
	})
}

func TestRecover_AReplacementThatPanickedIsNotLeftRestarting(t *testing.T) {
	b := newBoom(nil)
	d, clock, sink, _ := newWedgeDriver(t, WithHTTPClient(b.client()))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old := known.srv
	oldHost := strings.TrimPrefix(old.baseURL, "http://")
	wedgeServer(t, known.cwd, old, "")

	// The read of the session on the new server, and no read of the wedged one.
	b.arm(func(r *http.Request) bool { return r.URL.Host != oldHost && r.URL.Path == "/session/"+sess.ID })
	failRead(t, d, sess.SessionRef)
	clock.advance(10 * time.Second)
	failRead(t, d, sess.SessionRef)
	clock.advance(11 * time.Second)
	failRead(t, d, sess.SessionRef)

	waitForPanicLine(t, sink, "starting the runtime of session "+sess.ID)
	waitForLine(t, sink, "could not replace the runtime of session "+sess.ID)
	got := listed(t, d)[sess.ID]
	if got.State.Status != fleet.StatusUnknown || !strings.Contains(got.State.Evidence, "replacing its runtime process failed") ||
		strings.Contains(got.State.Evidence, injected) {
		t.Fatalf("listed as %s (%s), want unknown: the replacement failed", got.State.Status, got.State.Evidence)
	}
	waitFor(t, "no server to be left", func() bool { return liveCount(d) == 0 })
}

func TestRecover_ASandboxMeasurementThatPanickedIsTakenAgain(t *testing.T) {
	var probes atomic.Int32
	sink := &parkLog{}
	d := &Driver{
		sandbox: &fleet.SandboxSupport{Mechanism: "test-mechanism"},
		now:     time.Now,
		logf:    sink.logf,
		sandboxProbe: func(context.Context) string {
			if probes.Add(1) == 1 {
				panic(injected)
			}
			return ""
		},
	}
	idle := func() bool {
		d.sandboxMeasured.mu.Lock()
		defer d.sandboxMeasured.mu.Unlock()
		return !d.sandboxMeasured.refreshing
	}
	d.refreshSandboxAsync()
	waitForPanicLine(t, sink, "measuring the sandbox")
	waitFor(t, "the refresh to end", idle)
	d.refreshSandboxAsync()
	waitFor(t, "the next measurement", func() bool { return probes.Load() == 2 && idle() })
}

func TestRecover_ARemoteToolCheckThatPanickedAnswersItsWaitersNotKnown(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	clock := &checkClock{now: time.Unix(1_800_000_000, 0)}
	sink := &parkLog{}
	var armed atomic.Bool
	armed.Store(true)
	d := newCheckDriver(t, clock, checkServers(t, map[string]any{
		"issues": remoteServerDef(srv.URL+"/mcp", nil, nil),
	}), func(d *Driver) {
		d.logf = sink.logf
		d.onReached = panicAt(reachedToolCheckProbe, &armed)
	})
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	got := d.CheckToolServers(ctx, []fleet.SessionSpec{reviewerSpec("issues"), reviewerSpec("issues")})
	if ctx.Err() != nil {
		t.Fatal("the waiters were left to run out their own time")
	}
	if armed.Load() {
		t.Fatal("the check never reached its probe")
	}
	if hits.Load() != 0 {
		t.Errorf("a probe that panicked still sent %d request(s)", hits.Load())
	}
	if len(got) != 2 {
		t.Fatalf("results = %+v, want two answered sessions", got)
	}
	for i, res := range got {
		if res.Refused || len(res.Rows) != 1 {
			t.Fatalf("result %d = %+v, want one answered row", i, res)
		}
		reach := res.Rows[0].Reachable
		if reach.State != fleet.ToolServerStateNotKnown || reach.Reason != fleet.ReasonToolServerUnclearAnswer {
			t.Errorf("waiter %d reachable = %+v, want not-known/unclear-answer", i, reach)
		}
		if reach.CheckedAt == nil || !reach.CheckedAt.Equal(clock.Now()) {
			t.Errorf("waiter %d checkedAt = %v, want %v", i, reach.CheckedAt, clock.Now())
		}
		if strings.Contains(string(reach.Reason), injected) || strings.Contains(string(reach.Evidence), injected) {
			t.Errorf("waiter %d carried the panic's value: %+v", i, reach)
		}
	}
	waitForPanicLine(t, sink, reachedToolCheckProbe)
	if sink.has(injected) {
		t.Error("the log line carried the panic's value")
	}

	st := &d.toolChecks
	st.mu.Lock()
	_, inFlight := st.inflight["issues"]
	_, cached := st.results["issues"]
	slots := len(st.slots)
	st.mu.Unlock()
	if inFlight {
		t.Error("the in-flight entry outlived the goroutine that panicked")
	}
	if cached {
		t.Error("a probe that panicked left a cached answer")
	}
	if slots != 0 {
		t.Errorf("slots held = %d, want 0", slots)
	}

	// The next ask starts a fresh probe and gets its answer.
	d.onReached = nil
	next := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("issues")})
	if len(next) != 1 || next[0].Refused || len(next[0].Rows) != 1 {
		t.Fatalf("next ask = %+v", next)
	}
	reach := next[0].Rows[0].Reachable
	if reach.State != fleet.ToolServerStateYes || reach.Evidence != fleet.ToolServerEvidenceAnswered {
		t.Errorf("next ask reachable = %+v, want yes/answered", reach)
	}
	if hits.Load() != 1 {
		t.Errorf("next ask sent %d request(s), want 1", hits.Load())
	}
}
