package opencode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #563: one long-lived event bus per runtime, owned by the driver and not by
// a subscription; one unreachable runtime does not end the feed of the others; a
// consumer that falls behind loses only its own stream; a runtime that accepts and
// never answers is replaced.

// addRuntime puts a session that lives on ANOTHER fake runtime into d, as a driver
// with several servers has: the sessions of d2 (a driver of its own over f2) are
// routed to f2 through a server of their own.
func addRuntime(t *testing.T, d *Driver, f2 *fakeServer, cwd, key string) fleet.SessionRef {
	t.Helper()
	d2 := newTestDriver(t, f2)
	createOne(t, d2, "/burned", "burned") // the fakes number sessions alike: this one takes the second number
	ref := createOne(t, d2, cwd, key)
	srv := &server{baseURL: f2.baseURL(), username: f2.username, password: f2.password}
	d.mu.Lock()
	d.seen[ref.ID] = knownSession{srv: srv, cwd: fleet.AbsolutePath(cwd), name: ref.Name}
	d.mu.Unlock()
	return ref
}

// nextFor reads events until one is about session id, or fails the test.
func nextFor(t *testing.T, s driver.EventStream, id string) fleet.Event {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ev, err := s.Next(ctx)
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			t.Fatalf("Next while waiting for %s: %v", id, err)
		}
		if p, ok := ev.Payload.(fleet.SessionStatePayload); ok && p.Ref.ID == id {
			return ev
		}
	}
	t.Fatalf("no event for %s", id)
	return fleet.Event{}
}

func TestBus_AnUnreachableRuntimeDoesNotEndTheFeedOfTheOthers_AndIsAttachedOnItsOwn(t *testing.T) {
	f1, f2 := newFakeServer(t), newFakeServer(t)
	d, err := newDriverWithOptions(t, f1, withBusConnect(300*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	a := createOne(t, d, "/work/a", "ka")
	b := addRuntime(t, d, f2, "/work/b", "kb")

	// The runtime of b accepts /event and never answers it.
	f2.mu.Lock()
	f2.busHang = true
	f2.mu.Unlock()

	s := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "a's bus", func() bool { return f1.busConns() == 1 })

	// a's feed is up and unbroken: b's runtime did not end the subscription.
	f1.emit("session.status", status(a.ID, "busy"))
	if got := statePayload(t, next(t, s)).Ref.ID; got != a.ID {
		t.Fatalf("first event is about %s, want %s", got, a.ID)
	}

	// b is retried on its own; once its runtime answers, the subscription reports
	// where b stands, because what it did meanwhile was not seen.
	f2.mu.Lock()
	f2.busHang = false
	f2.mu.Unlock()
	ev := nextFor(t, s, b.ID)
	if got := statePayload(t, ev).State.Status; got != fleet.StatusIdle {
		t.Errorf("the late attach reported b as %s, want idle", got)
	}
	waitFor(t, "b's bus", func() bool { return f2.busConns() == 1 })
	f2.emit("session.status", status(b.ID, "busy"))
	if got := statePayload(t, nextFor(t, s, b.ID)).State.Status; got != fleet.StatusWorking {
		t.Errorf("b's own events after the attach: %s, want working", got)
	}
}

func TestBus_TheConnectionOutlivesItsSubscriptions(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k1")

	s1, err := d.Subscribe(context.Background(), testReq, driver.SubscribeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })
	_ = s1.Close()

	// Another filter, another stream: the same connection.
	s2 := subscribe(t, d, driver.SubscribeFilter{Sessions: []string{ref.ID}})
	f.emit("session.status", status(ref.ID, "busy"))
	if got := statePayload(t, next(t, s2)).State.Status; got != fleet.StatusWorking {
		t.Fatalf("event on the second subscription = %s", got)
	}
	if n := f.busOpens(); n != 1 {
		t.Errorf("the runtime's bus was opened %d times for two subscriptions, want once", n)
	}
	if n := f.busConns(); n != 1 {
		t.Errorf("%d bus connections open, want 1", n)
	}
}

func TestBus_WithNobodyFollowingTheConnectionEndsAfterTheKeepWindow(t *testing.T) {
	f := newFakeServer(t)
	d, err := newDriverWithOptions(t, f, withBusKeep(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	createOne(t, d, "/work/x", "k1")
	s, err := d.Subscribe(context.Background(), testReq, driver.SubscribeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })
	_ = s.Close()
	waitFor(t, "the connection to end once nobody follows it", func() bool { return f.busConns() == 0 })
}

func TestBus_ASlowConsumerLosesItsOwnStreamAndNotTheConnection(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k1")

	slow := subscribe(t, d, driver.SubscribeFilter{})
	fast := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })

	// fast is read as the events arrive; slow is not read at all.
	got := make(chan int, 1)
	go func() {
		n := 0
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err := fast.Next(ctx)
			cancel()
			if err != nil {
				got <- n
				return
			}
			n++
		}
	}()
	// A state event per attempt: each is news, none needs a read.
	for i := 1; i <= 400; i++ {
		f.emit("session.status", map[string]any{"sessionID": ref.ID, "status": map[string]any{"type": "retry", "attempt": i}})
	}
	n := <-got // fast's reader ends when the events stop coming (its Next times out)
	if n < 400 {
		t.Errorf("the consumer that kept up saw %d of 400 events", n)
	}

	// slow reads what it buffered and then the gap: its stream ended, with an error.
	var endErr error
	for i := 0; i < 1000 && endErr == nil; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, endErr = slow.Next(ctx)
		cancel()
	}
	var fe *fleet.Error
	if !errors.As(endErr, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("the slow consumer's stream ended with %v, want a retryable unreachable error (a gap)", endErr)
	}
	// The connection was not touched.
	if opens := f.busOpens(); opens != 1 {
		t.Errorf("the runtime's bus was opened %d times, want once", opens)
	}
	if conns := f.busConns(); conns != 1 {
		t.Errorf("%d bus connections open, want 1", conns)
	}
}

func TestBus_AReopenAfterADropIsRateLimitedAndTheWaitDoesNotResetOnASuccess(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	createOne(t, d, "/work/x", "k1")
	subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })

	f.cutBus()
	waitFor(t, "the first reopen", func() bool { return f.busOpens() == 2 && f.busConns() == 1 })
	cut := time.Now()
	f.cutBus() // it lived for a moment: not a connection that earns the wait back
	waitFor(t, "the second reopen", func() bool { return f.busOpens() == 3 })
	if took := time.Since(cut); took < busReopenMin*2-100*time.Millisecond {
		t.Errorf("a connection that died at once was replaced after %s: the wait must have doubled (%s)", took, busReopenMin*2)
	}
}

func TestBus_TheWaitDoublesAndIsCapped(t *testing.T) {
	d := busReopenMin
	for i := 0; i < 20; i++ {
		d = doubled(d)
	}
	if d != busReopenMax {
		t.Fatalf("after many failures the wait is %s, want the cap %s", d, busReopenMax)
	}
}

func writeMarker(t *testing.T, cwd fleet.AbsolutePath, srv *server, prefix string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(string(cwd), fmt.Sprintf("%s%d", prefix, pidOf(srv))), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func removeMarker(t *testing.T, cwd fleet.AbsolutePath, srv *server, prefix string) {
	t.Helper()
	if err := os.Remove(filepath.Join(string(cwd), fmt.Sprintf("%s%d", prefix, pidOf(srv)))); err != nil {
		t.Fatal(err)
	}
}

// hangServer makes srv's process accept every request from now on and answer none.
func hangServer(t *testing.T, cwd fleet.AbsolutePath, srv *server) {
	t.Helper()
	writeMarker(t, cwd, srv, ".fake-hang-")
}

func unhangServer(t *testing.T, cwd fleet.AbsolutePath, srv *server) {
	t.Helper()
	removeMarker(t, cwd, srv, ".fake-hang-")
}

// shortWedge makes a driver decide on two timeouts of 50 ms over ten seconds of its clock.
func shortWedge(d *Driver) {
	d.wedgeTimeoutRun, d.wedgeTimeoutSpan, d.wedgeAnswerWait = 2, 10*time.Second, 50*time.Millisecond
}

// timedOutRead is one read of a runtime that does not answer: it ends when its caller's
// bound does, which is what a request to a stuck runtime comes to. It goes to the
// server directly, so no layer above (a shared read that outlives its caller) decides
// when it ends.
func timedOutRead(t *testing.T, d *Driver, ref fleet.SessionRef) {
	t.Helper()
	known, _ := d.wasSeen(ref.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := d.do(ctx, known.srv, "GET", "/session/status", nil, &statusMap{}); err == nil {
		t.Fatal("a read of a runtime that answers nothing succeeded")
	}
}

func TestWedge_ARuntimeThatAcceptsAndNeverAnswersIsReplacedAndSaysSo(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t)
	shortWedge(d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old, oldPID := known.srv, pidOf(known.srv)

	hangServer(t, known.cwd, old)
	timedOutRead(t, d, sess.SessionRef)
	neverReplaced(t, d, sess.ID, old) // one is not a wedge, nor are two within the span
	clock.advance(11 * time.Second)
	timedOutRead(t, d, sess.SessionRef)

	nsrv := replacedBy(t, d, sess.ID, old)
	if pidOf(nsrv) == oldPID {
		t.Fatal("the session is on the same process")
	}
	waitGone(t, "the stuck server", oldPID)
	// The line says it was replaced for not answering, and what the process held.
	waitForLine(t, sink, "replaced the runtime of session "+sess.ID)
	if !sink.has("runtime did not answer") {
		t.Errorf("the log never said the runtime did not answer: %q", sink.lines)
	}
	if got := parkState(t, d, sess.SessionRef); got.Status != fleet.StatusIdle {
		t.Errorf("state on the replacement = %s, want idle", got.Status)
	}
}

func TestWedge_AnAnswerEndsARunOfTimeouts(t *testing.T) {
	d, clock, _, _ := newWedgeDriver(t)
	shortWedge(d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)

	hangServer(t, known.cwd, known.srv)
	timedOutRead(t, d, sess.SessionRef)
	unhangServer(t, known.cwd, known.srv)
	if got := parkState(t, d, sess.SessionRef); got.Status != fleet.StatusIdle {
		t.Fatalf("state after the runtime answered = %s, want idle", got.Status)
	}
	// The answer ended the run: a timeout long after is the first of a new one.
	clock.advance(11 * time.Second)
	hangServer(t, known.cwd, known.srv)
	timedOutRead(t, d, sess.SessionRef)
	neverReplaced(t, d, sess.ID, known.srv)
}

func TestWedge_ARequestThatWaitedLessThanTheBoundIsNoEvidence(t *testing.T) {
	d, clock, _, _ := newWedgeDriver(t)
	d.wedgeTimeoutRun, d.wedgeTimeoutSpan, d.wedgeAnswerWait = 2, 10*time.Second, time.Minute
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)

	hangServer(t, known.cwd, known.srv)
	for i := 0; i < 4; i++ {
		timedOutRead(t, d, sess.SessionRef)
		clock.advance(11 * time.Second)
	}
	neverReplaced(t, d, sess.ID, known.srv)
}
