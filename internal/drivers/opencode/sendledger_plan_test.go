package opencode

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// These are the wider #670 oracle cases from the approved plan (its T-series),
// beyond the Done-when trio in sendledger_test.go. A send is posted detached
// from the caller's context and remembered in an in-memory ledger; these tests
// exercise the joins, the windows, and the interactions with Close and Create
// that the plan names.

// sendResult is one Send's answer, gathered from a goroutine.
type sendResult struct {
	rec fleet.DeliveryReceipt
	err error
}

// sendAsync starts a Send in a goroutine and returns the channel it answers on.
// The caller chooses the context, so it decides whether this sender waits or
// gives up — which is exactly what several of these cases turn on.
func sendAsync(d *Driver, ctx context.Context, ref fleet.SessionRef, text string) <-chan sendResult {
	return sendReqAsync(d, ctx, fleet.RequestFrom(ledgerCaller), ref, text, driver.SendOptions{Submit: true})
}

func sendReqAsync(d *Driver, ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) <-chan sendResult {
	done := make(chan sendResult, 1)
	go func() {
		rec, err := d.Send(ctx, req, ref, text, opts)
		done <- sendResult{rec, err}
	}()
	return done
}

// newLockingLedgerDriver is the fake-server driver with the session's lifecycle
// lock live. New zeroes an idle bound when there is no state directory (a
// stopped session could not be started again), so a test that needs the lock
// sets it directly — nothing is parked, since the sweep only walks servers this
// driver started and there are none.
func newLockingLedgerDriver(t *testing.T, f *fakeServer) *Driver {
	t.Helper()
	d := newTestDriver(t, f)
	d.idleStop = time.Hour
	return d
}

// ledgerWaiters counts the callers waiting on entries for id.
func ledgerWaiters(d *Driver, id string) int {
	d.sends.mu.Lock()
	defer d.sends.mu.Unlock()
	n := 0
	for _, e := range d.sends.ents {
		if e.id == id {
			n += e.waiters
		}
	}
	return n
}

// ledgerEntryCount counts the ledger's entries for id.
func ledgerEntryCount(d *Driver, id string) int {
	d.sends.mu.Lock()
	defer d.sends.mu.Unlock()
	n := 0
	for _, e := range d.sends.ents {
		if e.id == id {
			n++
		}
	}
	return n
}

// ledgerStageOf reports the stage of id's single pending entry, if it has one.
func ledgerStageOf(d *Driver, id string) (sendStage, bool) {
	d.sends.mu.Lock()
	defer d.sends.mu.Unlock()
	for _, e := range d.sends.ents {
		if e.id == id {
			return e.stage, true
		}
	}
	return sendLockWait, false
}

// muster #670, plan T3: a repeat of the same words from the same sender joins
// the first send instead of posting a second time — and a DIFFERENT session's
// send is not held behind it, because the ledger keys per session.
func TestSendLedger_ARepeatJoinsAndAnotherSessionIsNotHeldUp(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second
	refA := createOne(t, d, "/work/a", "k-670-t3a")
	refB := createOne(t, d, "/work/b", "k-670-t3b")

	a := sendAsync(d, context.Background(), refA, "the same words")
	waitFor(t, "A's prompt to reach the runtime", func() bool { return len(f.promptsFor(refA.ID)) >= 1 })

	a2 := sendAsync(d, context.Background(), refA, "the same words")
	waitFor(t, "the repeat to join A", func() bool { return ledgerWaiters(d, refA.ID) >= 2 })

	// The other session has its own entry and posts now: it never waits on A.
	b := sendAsync(d, context.Background(), refB, "the same words")
	waitFor(t, "B's prompt to reach the runtime", func() bool { return len(f.promptsFor(refB.ID)) >= 1 })

	if got := len(f.promptsFor(refA.ID)); got != 1 {
		t.Fatalf("the runtime received %d prompts for the repeated session, want 1: a repeat must join, not post", got)
	}

	close(f.promptHold) // the runtime finally answers 204
	for i, r := range []<-chan sendResult{a, a2, b} {
		got := <-r
		if got.err != nil || got.rec.Outcome != fleet.OutcomeQueued {
			t.Fatalf("waiter %d after the runtime accepted: %+v / %v, want queued", i, got.rec, got.err)
		}
	}
	if len(f.promptsFor(refA.ID)) != 1 || len(f.promptsFor(refB.ID)) != 1 {
		t.Errorf("prompts after the accept: A=%d B=%d, want 1 each",
			len(f.promptsFor(refA.ID)), len(f.promptsFor(refB.ID)))
	}
}

// muster #670, plan T4: two sends differ if any of the session, the sender's
// authority (principal, proven person), the label the sender put on the message
// (agent, session) or the text differs. Each is its own delivery, and two
// senders on one principal that label themselves differently really do both
// reach the runtime.
func TestSendLedger_DifferentSendersTextsAndSessionsDoNotJoin(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second
	refA := createOne(t, d, "/work/a", "k-670-t4a")
	refB := createOne(t, d, "/work/b", "k-670-t4b")

	from := func(agent, session string) *fleet.MessageFrom {
		return &fleet.MessageFrom{Agent: agent, Session: session}
	}
	type variant struct {
		name string
		req  fleet.Request
		ref  fleet.SessionRef
		text string
		opts driver.SendOptions
	}
	vs := []variant{
		{"the base send", fleet.RequestFrom(ledgerCaller), refA, "hello", driver.SendOptions{Submit: true}},
		{"a different text", fleet.RequestFrom(ledgerCaller), refA, "goodbye", driver.SendOptions{Submit: true}},
		{"a different session", fleet.RequestFrom(ledgerCaller), refB, "hello", driver.SendOptions{Submit: true}},
		{"a different principal", fleet.RequestFrom(fleet.Caller{Principal: "caller-2"}), refA, "hello", driver.SendOptions{Submit: true}},
		{"a different proven person", fleet.RequestFrom(fleet.Caller{Principal: "caller-1", Person: &fleet.Person{ID: "p1"}}), refA, "hello", driver.SendOptions{Submit: true}},
		{"one principal, a differently labelled sender agent", fleet.RequestFrom(ledgerCaller), refA, "hello", driver.SendOptions{Submit: true, From: from("agent-x", "")}},
		{"one principal, a differently labelled sender session", fleet.RequestFrom(ledgerCaller), refA, "hello", driver.SendOptions{Submit: true, From: from("", "session-y")}},
	}

	results := make([]<-chan sendResult, len(vs))
	for i, v := range vs {
		results[i] = sendReqAsync(d, context.Background(), v.req, v.ref, v.text, v.opts)
	}
	waitFor(t, "every distinct send to post", func() bool { return len(f.promptsSnapshot()) >= len(vs) })

	if got := len(f.promptsFor(refA.ID)); got != 6 {
		t.Errorf("session A received %d prompts, want 6 (all but the different-session send)", got)
	}
	if got := len(f.promptsFor(refB.ID)); got != 1 {
		t.Errorf("session B received %d prompts, want 1", got)
	}

	close(f.promptHold)
	for i, r := range results {
		got := <-r
		if got.err != nil || got.rec.Outcome != fleet.OutcomeQueued {
			t.Fatalf("%s: %+v / %v, want queued", vs[i].name, got.rec, got.err)
		}
	}
}

// muster #670, plan T5: the sender that started a send may give up while a
// second is still waiting. The message is not the starter's to abandon — the
// runtime accepts it, the waiting joiner is answered queued, and only then does
// the entry go, so the next identical send really is a new message.
func TestSendLedger_AStarterWhoLeavesLeavesTheTurnToTheJoiner(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-t5")

	ctxA, cancelA := context.WithCancel(context.Background())
	a := sendAsync(d, ctxA, ref, "hello")
	waitFor(t, "A's prompt to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) >= 1 })

	b := sendAsync(d, context.Background(), ref, "hello")
	waitFor(t, "B to join A", func() bool { return ledgerWaiters(d, ref.ID) >= 2 })

	cancelA() // A gives up; B is still waiting, so the send goes on
	if got := <-a; got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("the starter that left: %+v / %v, want unknown (another waiter remains)", got.rec, got.err)
	}

	close(f.promptHold) // the runtime answers 204
	if got := <-b; got.err != nil || got.rec.Outcome != fleet.OutcomeQueued {
		t.Fatalf("the joiner: %+v / %v, want queued", got.rec, got.err)
	}
	if got := len(f.promptsFor(ref.ID)); got != 1 {
		t.Fatalf("the runtime received %d prompts, want 1", got)
	}

	// The waiting joiner claimed the accepted entry, so an identical send is a
	// new message now and posts.
	c := sendAsync(d, context.Background(), ref, "hello")
	if got := <-c; got.err != nil || got.rec.Outcome != fleet.OutcomeQueued {
		t.Fatalf("the next identical send: %+v / %v, want queued", got.rec, got.err)
	}
	if got := len(f.promptsFor(ref.ID)); got != 2 {
		t.Fatalf("the runtime received %d prompts, want 2 (the accepted one is not a standing entry)", got)
	}
}

// muster #670, plan T6: when the post's own bound lapses after the request was
// written, the sender is answered unknown and a repeat joins the held entry (no
// new post) — until the entry's window passes, after which the same words are a
// new send that posts again.
func TestSendLedger_AnUnresolvedSendHoldsRepeatsUntilItsWindowLapses(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{}) // the runtime reads the prompt and never answers
	clk := newParkClock()
	d, err := newDriverWithOptions(t, f, withClock(clk.now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.idleStop = time.Hour
	d.sendBound = 50 * time.Millisecond
	d.sendHoldFor = time.Second
	ref := createOne(t, d, "/work/x", "k-670-t6")

	first := sendAsync(d, context.Background(), ref, "hello")
	if got := <-first; got.err != nil || got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("the post bound lapsed after the write: %+v / %v, want unknown", got.rec, got.err)
	}
	if n := len(f.promptsFor(ref.ID)); n != 1 {
		t.Fatalf("the runtime received %d prompts, want 1", n)
	}

	// Inside the hold window: answered from the entry, no new post.
	rep := sendAsync(d, context.Background(), ref, "hello")
	if got := <-rep; got.err != nil || got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("a repeat inside the hold window: %+v / %v, want unknown with no new post", got.rec, got.err)
	}
	if n := len(f.promptsFor(ref.ID)); n != 1 {
		t.Fatalf("a repeat inside the hold window posted: %d prompts, want 1", n)
	}

	// Past the window: the entry is dropped, so the same text posts afresh.
	clk.advance(2 * time.Second)
	again := sendAsync(d, context.Background(), ref, "hello")
	if got := <-again; got.err != nil || got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("after the hold window: %+v / %v, want a fresh post (unknown)", got.rec, got.err)
	}
	if n := len(f.promptsFor(ref.ID)); n != 2 {
		t.Fatalf("after the hold window the runtime received %d prompts, want 2", n)
	}
}

// muster #670, plan T7: a session closed while its post is already on the wire
// answers the waiting sender not_found, at once — the entry is gone and the post
// is left to finish on its own.
func TestSendLedger_CloseWhileAPostIsOnTheWireAnswersTheWaiterNotFound(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-t7")

	a := sendAsync(d, context.Background(), ref, "hello")
	waitFor(t, "A's prompt to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) >= 1 })

	if _, cerr := d.Close(context.Background(), fleet.RequestFrom(ledgerCaller), ref); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}
	if got := <-a; !errors.Is(got.err, fleet.ErrNoSuchSession) {
		t.Fatalf("a send whose session was closed: %+v / %v, want ErrNoSuchSession", got.rec, got.err)
	}
	if got := ledgerEntryCount(d, ref.ID); got != 0 {
		t.Fatalf("the ledger kept %d entries for a closed session, want 0", got)
	}
	close(f.promptHold)
}

// muster #670, plan T7b: a Close REFUSED because the caller's own start time no
// longer matches leaves the pending send and its waiter exactly as they were —
// the entry stands, a repeat still joins, and when the runtime answers the
// waiter is queued.
func TestSendLedger_ARefusedCloseLeavesThePendingSendAndItsWaiterAlone(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-t7b")

	a := sendAsync(d, context.Background(), ref, "hello")
	waitFor(t, "A's prompt to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) >= 1 })

	known, _ := d.wasSeen(ref.ID)
	wrong := known.startedAt.Add(-time.Second)
	req := fleet.RequestFrom(ledgerCaller)
	req.Expect.StartedAt = &wrong
	if _, cerr := d.Close(context.Background(), req, ref); !errors.Is(cerr, fleet.ErrAmbiguousTarget) {
		t.Fatalf("a close with the wrong start time: %v, want ErrAmbiguousTarget", cerr)
	}
	if got := ledgerEntryCount(d, ref.ID); got != 1 {
		t.Fatalf("a refused close left %d entries, want 1", got)
	}

	ctxRep, cancelRep := context.WithCancel(context.Background())
	rep := sendAsync(d, ctxRep, ref, "hello")
	waitFor(t, "the repeat to join", func() bool { return ledgerWaiters(d, ref.ID) >= 2 })
	cancelRep()
	if got := <-rep; got.err != nil || got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("the repeat after a refused close: %+v / %v, want unknown", got.rec, got.err)
	}
	if n := len(f.promptsFor(ref.ID)); n != 1 {
		t.Fatalf("the runtime received %d prompts, want 1: the repeat must join, not post", n)
	}

	close(f.promptHold)
	if got := <-a; got.err != nil || got.rec.Outcome != fleet.OutcomeQueued {
		t.Fatalf("the held waiter after the refused close: %+v / %v, want queued", got.rec, got.err)
	}
}

// muster #670, plan T8: a create whose opening prompt was handed over but not
// answered is reported as a failed create (the session exists); a later send of
// the same words on the creating principal joins the opening entry instead of
// starting a second turn, while another principal really is another sender.
func TestSendLedger_ASendOfACreatesOpeningTextJoinsTheOpeningPost(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second

	spec := fleet.SessionSpec{Cwd: "/work/x", Prompt: "hello"}
	const key = "k-670-t8"
	ctxC, cancelC := context.WithCancel(context.Background())
	type createRes struct {
		sess fleet.Session
		err  error
	}
	created := make(chan createRes, 1)
	go func() {
		sess, err := d.Create(ctxC, fleet.RequestFrom(ledgerCaller), key, spec)
		created <- createRes{sess, err}
	}()
	waitFor(t, "the opening prompt to reach the runtime", func() bool { return len(f.promptsSnapshot()) >= 1 })
	cancelC()
	cr := <-created
	if cr.err == nil {
		t.Fatal("a create whose opening prompt was handed over but not answered must not report success")
	}

	// Replaying the same key returns the session without resending.
	replayed, err := d.Create(context.Background(), fleet.RequestFrom(ledgerCaller), key, spec)
	if err != nil {
		t.Fatalf("the create replay: %v", err)
	}
	ref := replayed.SessionRef
	if ref.ID == "" {
		t.Fatal("the create replay did not return the session")
	}

	// The same words on the creating principal join the opening entry: no post.
	joiner := sendAsync(d, context.Background(), ref, "hello")
	if got := <-joiner; got.err != nil || got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("a send of the opening text: %+v / %v, want unknown, no new post", got.rec, got.err)
	}
	if n := len(f.promptsSnapshot()); n != 1 {
		t.Fatalf("the runtime received %d prompts, want 1: the send joined the opening post", n)
	}

	// A different principal is a different sender: a new post.
	other := sendReqAsync(d, context.Background(), fleet.RequestFrom(fleet.Caller{Principal: "caller-2"}), ref, "hello", driver.SendOptions{Submit: true})
	close(f.promptHold)
	if got := <-other; got.err != nil || got.rec.Outcome != fleet.OutcomeQueued {
		t.Fatalf("another principal's send of the opening text: %+v / %v, want queued", got.rec, got.err)
	}
	if n := len(f.promptsSnapshot()); n != 2 {
		t.Fatalf("the runtime received %d prompts, want 2", n)
	}
}

// muster #670, plan T9: a runtime that reads the request and then drops the
// connection leaves the sender unknown — the message may have landed — and a
// repeat joins that held entry rather than posting again.
func TestSendLedger_APostDroppedAfterTheRequestWasReadIsUnresolved(t *testing.T) {
	f := newFakeServer(t)
	f.promptDrop = true
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-t9")

	first := sendAsync(d, context.Background(), ref, "hello")
	if got := <-first; got.err != nil || got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("a dropped connection after the write: %+v / %v, want unknown", got.rec, got.err)
	}
	if n := len(f.promptsFor(ref.ID)); n != 1 {
		t.Fatalf("the runtime received %d prompts, want 1", n)
	}

	rep := sendAsync(d, context.Background(), ref, "hello")
	if got := <-rep; got.err != nil || got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("a repeat after a dropped post: %+v / %v, want unknown with no new post", got.rec, got.err)
	}
	if n := len(f.promptsFor(ref.ID)); n != 1 {
		t.Fatalf("a repeat after a dropped post posted again: %d prompts, want 1", n)
	}
}

// muster #670, plan T10: a 5xx the runtime ANSWERED is still the unchanged
// retryable unreachable — no entry stands in the way, so the next identical send
// really does post again.
func TestSendLedger_A500FromTheRuntimeIsStillRetryableUnreachable(t *testing.T) {
	f := newFakeServer(t)
	d := newLockingLedgerDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-t10")
	f.promptStatus = 500

	_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller), ref, "hello", driver.SendOptions{Submit: true})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("a 500: err = %v, want retryable unreachable", err)
	}
	if got := ledgerEntryCount(d, ref.ID); got != 0 {
		t.Fatalf("a 500 kept %d ledger entries, want 0: the runtime answered", got)
	}

	if _, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller), ref, "hello", driver.SendOptions{Submit: true}); err == nil {
		t.Fatal("want the 500 again on the repeat")
	}
	if n := len(f.promptsFor(ref.ID)); n != 2 {
		t.Fatalf("the runtime received %d prompts, want 2: a 5xx must not hold a repeat back", n)
	}
}

// muster #670, plan T11: a send that waits for the session's lifecycle lock and
// whose ONLY waiting caller gives up before the lock is granted posts nothing —
// the entry is cancelled and answered nothing-was-sent, retryable.
func TestSendLedger_AnAbandonedLockWaitPostsNothing(t *testing.T) {
	f := newFakeServer(t)
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-t11a")

	unlock := d.lockSession(ref.ID) // the test holds the session's lifecycle lock
	ctxA, cancelA := context.WithCancel(context.Background())
	a := sendAsync(d, ctxA, ref, "hello")
	waitFor(t, "the send to wait for the session lock", func() bool {
		st, ok := ledgerStageOf(d, ref.ID)
		return ok && st == sendLockWait
	})
	cancelA()

	got := <-a
	var fe *fleet.Error
	if !errors.As(got.err, &fe) || fe.Kind != fleet.ErrorUnreachable {
		t.Fatalf("a send that never got the lock: %+v / %v, want a retryable unreachable (nothing was sent)", got.rec, got.err)
	}
	if got.rec.Outcome != "" {
		t.Errorf("Outcome = %q, want empty: nothing was handed over", got.rec.Outcome)
	}

	unlock()
	if n := len(f.promptsFor(ref.ID)); n != 0 {
		t.Fatalf("the runtime received %d prompts, want 0: the only sender left before going live", n)
	}
	if got := ledgerEntryCount(d, ref.ID); got != 0 {
		t.Fatalf("an abandoned lock-wait kept %d entries, want 0", got)
	}
}

// muster #670, plan T11 (two callers): when two callers wait on a lock held
// elsewhere and the FIRST gives up, it is answered unknown (its words are still
// for the second to send); once the lock is released the send goes ahead and the
// second is answered queued.
func TestSendLedger_TheFirstOfTwoLockWaitersToLeaveDoesNotCancelTheSend(t *testing.T) {
	f := newFakeServer(t)
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-t11b")

	unlock := d.lockSession(ref.ID)
	ctxA, cancelA := context.WithCancel(context.Background())
	a := sendAsync(d, ctxA, ref, "hello")
	b := sendAsync(d, context.Background(), ref, "hello")
	waitFor(t, "both callers to wait for the session lock", func() bool {
		st, ok := ledgerStageOf(d, ref.ID)
		return ok && st == sendLockWait && ledgerWaiters(d, ref.ID) >= 2
	})
	cancelA()
	if got := <-a; got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("the first lock-waiter to leave: %+v / %v, want unknown (the send goes on)", got.rec, got.err)
	}

	unlock()
	if got := <-b; got.err != nil || got.rec.Outcome != fleet.OutcomeQueued {
		t.Fatalf("the remaining lock-waiter: %+v / %v, want queued", got.rec, got.err)
	}
	if n := len(f.promptsFor(ref.ID)); n != 1 {
		t.Fatalf("the runtime received %d prompts, want 1", n)
	}
}

// gatedTransport holds a request whose path contains holdPath BEFORE it reaches
// the connection, so no httptrace.GotConn hook can have fired and the runtime has
// read nothing. Every other request, and the held one once released, goes to the
// inner transport. A held request also returns as soon as its own context is done,
// exactly as a real dial would, so cancelling the post aborts it.
type gatedTransport struct {
	inner    http.RoundTripper
	holdPath string
	gate     chan struct{}
	mu       sync.Mutex
	held     int
}

func (h *gatedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if h.gate != nil && strings.Contains(r.URL.Path, h.holdPath) {
		h.mu.Lock()
		h.held++
		h.mu.Unlock()
		select {
		case <-h.gate:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	inner := h.inner
	if inner == nil {
		inner = http.DefaultTransport
	}
	return inner.RoundTrip(r)
}

func (h *gatedTransport) heldCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

// muster #670, plan T7c: a Close while the post is held BEFORE the wire — no
// connection obtained, so the runtime read nothing — returns at once instead of
// waiting out the post's bound, and the waiter is answered unreachable (nothing
// was sent). A Close refused for a wrong start time is the same for the send, and
// the session stays.
func TestSendLedger_CloseWhileAPostIsHeldBeforeTheWireAnswersNothingSent(t *testing.T) {
	t.Run("the close confirms", func(t *testing.T) {
		f := newFakeServer(t)
		d := newLockingLedgerDriver(t, f)
		d.sendBound = 5 * time.Second
		ref := createOne(t, d, "/work/x", "k-670-t7c")
		hold := &gatedTransport{inner: d.client.Transport, holdPath: "prompt_async", gate: make(chan struct{})}
		d.client.Transport = hold
		t.Cleanup(func() { close(hold.gate) })

		a := sendAsync(d, context.Background(), ref, "hello")
		waitFor(t, "the post to be held before the wire", func() bool { return hold.heldCount() >= 1 })

		// The prompt never reached the runtime: it is behind the gate.
		if n := len(f.promptsFor(ref.ID)); n != 0 {
			t.Fatalf("the runtime received %d prompts before the connection, want 0", n)
		}

		closed := make(chan error, 1)
		go func() {
			_, cerr := d.Close(context.Background(), fleet.RequestFrom(ledgerCaller), ref)
			closed <- cerr
		}()
		// Close cancels a post that is not yet on the wire; it must not sit out
		// sendPostBound.
		select {
		case cerr := <-closed:
			if cerr != nil {
				t.Fatalf("Close: %v", cerr)
			}
		case <-time.After(d.sendBound / 2):
			t.Fatal("Close waited for the post's own bound instead of cancelling a send that was not on the wire")
		}

		var fe *fleet.Error
		if got := <-a; !errors.As(got.err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
			t.Fatalf("the waiter after a Close before the wire: %+v / %v, want a retryable unreachable", got.rec, got.err)
		} else if fe.Reason != "" {
			t.Errorf("Reason = %q, want empty: the caller's close is not the runtime going silent", fe.Reason)
		}
		if n := len(f.promptsFor(ref.ID)); n != 0 {
			t.Fatalf("the runtime received %d prompts, want 0: nothing was on the wire", n)
		}
	})

	t.Run("the close is refused for a wrong start time", func(t *testing.T) {
		f := newFakeServer(t)
		d := newLockingLedgerDriver(t, f)
		d.sendBound = 5 * time.Second
		ref := createOne(t, d, "/work/x", "k-670-t7c2")
		hold := &gatedTransport{inner: d.client.Transport, holdPath: "prompt_async", gate: make(chan struct{})}
		d.client.Transport = hold
		t.Cleanup(func() { close(hold.gate) })

		a := sendAsync(d, context.Background(), ref, "hello")
		waitFor(t, "the post to be held before the wire", func() bool { return hold.heldCount() >= 1 })

		known, _ := d.wasSeen(ref.ID)
		wrong := known.startedAt.Add(-time.Second)
		req := fleet.RequestFrom(ledgerCaller)
		req.Expect.StartedAt = &wrong
		if _, cerr := d.Close(context.Background(), req, ref); !errors.Is(cerr, fleet.ErrAmbiguousTarget) {
			t.Fatalf("a close with the wrong start time: %v, want ErrAmbiguousTarget", cerr)
		}

		var fe *fleet.Error
		if got := <-a; !errors.As(got.err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
			t.Fatalf("the waiter after a refused close: %+v / %v, want a retryable unreachable", got.rec, got.err)
		}
		if _, ok := d.wasSeen(ref.ID); !ok {
			t.Fatal("a refused close removed the session, want it kept")
		}
		if n := len(f.promptsFor(ref.ID)); n != 0 {
			t.Fatalf("the runtime received %d prompts, want 0: nothing was on the wire", n)
		}
	})
}

// lateCancelTransport holds the prompt before the wire like gatedTransport, but
// keeps a cancelled request from returning until release is closed, so the post
// cannot settle before the test says so.
type lateCancelTransport struct {
	inner   http.RoundTripper
	held    chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *lateCancelTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, "prompt_async") {
		h.once.Do(func() { close(h.held) })
		<-r.Context().Done()
		<-h.release
		return nil, r.Context().Err()
	}
	inner := h.inner
	if inner == nil {
		inner = http.DefaultTransport
	}
	return inner.RoundTrip(r)
}

// muster #1012: a Close cancels a post that is not yet on the wire but does not
// wait for it to settle, so the session can be forgotten first. The send is
// answered as when the post settles first: unreachable, nothing sent.
func TestSendLedger_AClosedSendForgottenBeforeItsPostSettlesAnswersNothingSent(t *testing.T) {
	check := func(t *testing.T, got sendResult) {
		t.Helper()
		var fe *fleet.Error
		if errors.Is(got.err, fleet.ErrNoSuchSession) || !errors.As(got.err, &fe) ||
			fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
			t.Fatalf("a send the close stopped before the wire: %+v / %v, want a retryable unreachable", got.rec, got.err)
		}
		if fe.Reason != "" {
			t.Errorf("Reason = %q, want empty: the caller's close is not the runtime going silent", fe.Reason)
		}
	}

	t.Run("the post is under way", func(t *testing.T) {
		f := newFakeServer(t)
		d := newLockingLedgerDriver(t, f)
		ref := createOne(t, d, "/work/x", "k-1012-a")
		hold := &lateCancelTransport{inner: d.client.Transport, held: make(chan struct{}), release: make(chan struct{})}
		d.client.Transport = hold
		release := sync.OnceFunc(func() { close(hold.release) })
		t.Cleanup(release)

		a := sendAsync(d, context.Background(), ref, "hello")
		<-hold.held
		d.sends.interrupt(ref.ID)
		d.sends.forget(ref.ID)
		check(t, <-a)
		release()
		if n := len(f.promptsFor(ref.ID)); n != 0 {
			t.Fatalf("the runtime received %d prompts, want 0: nothing was on the wire", n)
		}
	})

	t.Run("the post waits for the session's lock", func(t *testing.T) {
		f := newFakeServer(t)
		d := newLockingLedgerDriver(t, f)
		ref := createOne(t, d, "/work/x", "k-1012-b")
		unlock := sync.OnceFunc(d.lockSession(ref.ID))
		t.Cleanup(unlock)

		a := sendAsync(d, context.Background(), ref, "hello")
		waitFor(t, "the send to be waiting", func() bool { return ledgerWaiters(d, ref.ID) == 1 })
		d.sends.interrupt(ref.ID)
		d.sends.forget(ref.ID)
		check(t, <-a)
		unlock()
		d.sends.wg.Wait()
		if n := len(f.promptsFor(ref.ID)); n != 0 {
			t.Fatalf("the runtime received %d prompts, want 0: the close stopped the send", n)
		}
	})
}
