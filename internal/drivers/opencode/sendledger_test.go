package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// ledgerCaller is a caller with a stable principal, so repeated sends in these
// tests really are "the same sender" as the ledger keys them.
var ledgerCaller = fleet.Caller{Principal: "caller-1"}

// countGets is how many GET /session/{id} reads the fake has seen — one per read
// that reached the runtime, held or not.
func countGets(f *fakeServer, id string) int {
	n := 0
	for _, r := range f.requestsSnapshot() {
		if r.method == "GET" && r.path == "/session/"+id {
			n++
		}
	}
	return n
}

// muster #670, Done-when (1): a runtime that reads a message and answers only
// after the caller gave up must not be sent the same words three times. The three
// callers each give up only AFTER the request was on the wire (a 504 that invites
// a retry is the defect); each is answered `unknown`, and the runtime receives
// exactly one prompt — one turn.
func TestSend_ThreeAttemptsTheRuntimeWasHandedMakeOneTurn(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{}) // the runtime reads the prompt and goes silent
	d := newTestDriver(t, f)
	d.sendBound = 2 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-1")

	for i := 1; i <= 3; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		type res struct {
			rec fleet.DeliveryReceipt
			err error
		}
		done := make(chan res, 1)
		go func() {
			rec, err := d.Send(ctx, fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID},
				"the same words", driver.SendOptions{Submit: true})
			done <- res{rec, err}
		}()
		// Give up only once the request is provably on the wire.
		waitFor(t, "the prompt to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) >= 1 })
		cancel()
		r := <-done
		if r.err != nil {
			t.Fatalf("attempt %d: err = %v, want an answer, not a retry-inviting failure", i, r.err)
		}
		if r.rec.Outcome != fleet.OutcomeUnknown {
			t.Errorf("attempt %d: Outcome = %q, want %q — the message was handed over and may still run",
				i, r.rec.Outcome, fleet.OutcomeUnknown)
		}
	}

	// The one post the runtime did receive now settles.
	close(f.promptHold)
	if got := len(f.promptsFor(ref.ID)); got != 1 {
		t.Fatalf("the runtime received %d prompts, want exactly 1: a repeat must join the first send, not add a turn", got)
	}
}

// muster #670, Done-when (2): a runtime that cannot be connected to at all is
// still the unchanged, retryable unreachable — nothing was sent, so the caller's
// remedy really is to try again. It is never `unknown` (nothing was handed over)
// and never `not_found`.
func TestSend_ARuntimeThatCannotBeConnectedToIsStillRetryableUnreachable(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-2")
	f.srv.Close() // nothing is listening: the request cannot be written

	_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "hello", driver.SendOptions{Submit: true})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable — nothing was written", fe)
	}
	if fe.Reason != fleet.ReasonRuntimeSilent {
		t.Errorf("Reason = %q, want %q — the machine is up and the runtime behind the session is not taking the request",
			fe.Reason, fleet.ReasonRuntimeSilent)
	}
	if errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("err = %v, want unreachable, not not_found", err)
	}
	if got := len(f.promptsFor(ref.ID)); got != 0 {
		t.Fatalf("the runtime received %d prompts, want 0: nothing was sent", got)
	}
}

// muster #673, Done-when (1): a record read of a session whose runtime accepts
// requests and never answers ends within its own deadline, with the RUNTIME named
// as the silent part — not the machine. The machine answered for other sessions,
// and the reason says so.
func TestRecord_ASilentRuntimeIsNamedAsTheSilentPart(t *testing.T) {
	f := newFakeServer(t)
	f.getHoldOnce = make(chan struct{}) // never closed: the runtime reads and never answers
	d, err := newDriverWithOptions(t, f, WithDeadline(200))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-1")

	_, rerr := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
	var fe *fleet.Error
	if !errors.As(rerr, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", rerr, rerr)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable", fe)
	}
	if fe.Reason != fleet.ReasonRuntimeSilent {
		t.Errorf("Reason = %q, want %q — the runtime behind the session is the silent part, not the machine",
			fe.Reason, fleet.ReasonRuntimeSilent)
	}
	if fe.Machine != "test-machine" {
		t.Errorf("Machine = %q, want the driver's machine", fe.Machine)
	}
	if !strings.Contains(fe.Message, "opencode server") {
		t.Errorf("Message = %q, want it to name the runtime that gave no answer", fe.Message)
	}
}

// muster #673, Done-when (2): a record read of a session that is CLOSED while the
// read waits on a silent runtime answers not_found — the session is gone, not the
// runtime's machine unreachable. Without the close-race handling this read would
// answer unreachable (and the service's resolution probe would 400 about
// `?runtime=`, both wrong).
func TestRecord_AReadOfASessionClosedWhileItWaitedAnswersNotFound(t *testing.T) {
	f := newFakeServer(t)
	f.getHoldOnce = make(chan struct{}) // the read stalls here until released
	d, err := newDriverWithOptions(t, f, WithDeadline(5000))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-2")

	type res struct {
		page fleet.RecordPage
		err  error
	}
	done := make(chan res, 1)
	go func() {
		p, rerr := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
		done <- res{p, rerr}
	}()
	waitFor(t, "the read to reach the runtime", func() bool { return countGets(f, ref.ID) >= 1 })

	if _, cerr := d.Close(context.Background(), fleet.RequestFrom(ledgerCaller), ref); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}
	// Let the stalled read finish: it now reads a session this driver no longer holds.
	close(f.getHoldOnce)

	r := <-done
	if !errors.Is(r.err, fleet.ErrNoSuchSession) {
		t.Fatalf("a read of a session closed while it waited: err = %v, want ErrNoSuchSession", r.err)
	}
}

// muster #673, Done-when (3): a runtime that really does not answer — nothing
// listening — is still the plain retryable unreachable the caller had before, not
// not_found and not a silent-runtime answer about a session that is fine.
func TestRecord_ARuntimeThatDoesNotAnswerIsStillRetryableUnreachable(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-673-3")
	f.srv.Close()

	_, err := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable", fe)
	}
	if errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("err = %v, want unreachable, not not_found", err)
	}
}

// muster #670 rework (2): a runtime that ANSWERED a refusal (here a 400) is the
// runtime's own answer, carrying its words — never the "nothing was sent, retry"
// row, which is for a post that never reached the wire. Before the reorder the
// mayHaveSent check ran first and swallowed the refusal.
func TestSend_ARefusalFromTheRuntimeIsNotReportedAsNothingSent(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-refuse")
	f.promptStatus = 400

	_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "hello", driver.SendOptions{Submit: true})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorInvalid {
		t.Fatalf("a 400 refusal: err = %+v, want the runtime's own refusal, not an unreachable", fe)
	}
	if strings.Contains(fe.Message, "nothing was sent") {
		t.Fatalf("a 400 refusal must not be reported as nothing-was-sent: %q", fe.Message)
	}
	if got := len(f.promptsFor(ref.ID)); got != 1 {
		t.Fatalf("the runtime received %d prompts, want 1: the request DID reach it", got)
	}
}

// muster #670 rework (2): a 404 the runtime answered is not_found, not a retry,
// however the POST looked. Judged before the nothing-sent row.
func TestSend_A404FromTheRuntimeAnswersNotFoundNotRetry(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-404")
	f.promptStatus = 404

	_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "hello", driver.SendOptions{Submit: true})
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("a 404 from the runtime: err = %v, want ErrNoSuchSession", err)
	}
}

// muster #670 rework (1): a settled entry (here an accepted send nobody waited
// for) must be dropped when the session is forgotten. Before the fix, forget
// skipped every settled entry, so a repeat of the same text about a session that
// is gone was still answered from the stale entry instead of not_found.
func TestSend_ASessionForgottenAfterASendIsNotAnsweredFromTheStaleEntry(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newTestDriver(t, f)
	d.sendBound = 2 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-forget")

	ctx, cancel := context.WithCancel(context.Background())
	type res struct {
		rec fleet.DeliveryReceipt
		err error
	}
	done := make(chan res, 1)
	go func() {
		rec, err := d.Send(ctx, fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID},
			"the same words", driver.SendOptions{Submit: true})
		done <- res{rec, err}
	}()
	waitFor(t, "the prompt to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) >= 1 })
	cancel()
	if r := <-done; r.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("the first send: Outcome = %q (%v), want unknown", r.rec.Outcome, r.err)
	}

	// The runtime now answers 204 with nobody waiting: the entry settles and is
	// KEPT, so a repeat would be answered from it — until the session is forgotten.
	close(f.promptHold)
	waitFor(t, "the accepted send to settle", func() bool {
		d.sends.mu.Lock()
		defer d.sends.mu.Unlock()
		for _, e := range d.sends.ents {
			if e.id == ref.ID && e.settled {
				return true
			}
		}
		return false
	})

	d.forgetSeen(ref.ID)

	rec, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "the same words", driver.SendOptions{Submit: true})
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("a repeat after the session was forgotten: err = %v, rec = %+v, want ErrNoSuchSession (the stale entry must be gone)", err, rec)
	}
	if got := len(f.promptsFor(ref.ID)); got != 1 {
		t.Fatalf("the runtime received %d prompts, want 1: a forgotten id must not post again", got)
	}
}

// muster #670 rework (3): once the ledger is shut down a send is refused
// outright — nothing was sent, plain retryable, no new post. This is the guard
// that keeps a send arriving mid-shutdown from outliving the sweep.
func TestSend_AfterShutdownASendIsRefusedWithoutPosting(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-shut")
	d.sends.shutdown()

	_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "hello", driver.SendOptions{Submit: true})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("after shutdown: err = %+v, want a plain retryable unreachable", fe)
	}
	if fe.Reason != "" {
		t.Errorf("Reason = %q, want empty: the service is stopping, not the runtime silent", fe.Reason)
	}
	if got := len(f.promptsFor(ref.ID)); got != 0 {
		t.Fatalf("the runtime received %d prompts, want 0: a send after shutdown must not post", got)
	}
}

// muster #673 rework (4): a read that meets a driver that has been shut down is
// a plain retryable unreachable — the session is still there after a restart —
// even when the emptied record made the read answer ErrNoSuchSession. Before the
// reorder, goneSince returned ErrNoSuchSession first, so a read after shutdown
// wrongly claimed the session was gone.
func TestRecord_AShutDownDriverAnswersRetryableUnreachableNotNotFound(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	if err := d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	err := d.goneSince("ses_gone", fleet.ErrNoSuchSession)
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("after shutdown: err = %+v, want a plain retryable unreachable", fe)
	}
	if errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("err = %v, want unreachable, not not_found: the session is still there after a restart", err)
	}

	// The same ErrNoSuchSession for an id this driver never saw, with no shutdown,
	// is still not_found: the ordinary gone case (#673 Done-when (2)).
	d2 := newTestDriver(t, f)
	if err := d2.goneSince("ses_never", fleet.ErrNoSuchSession); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("an id this driver never saw: err = %v, want ErrNoSuchSession", err)
	}
}

// muster #670 rework (5): the "nothing was sent" answer names the RUNTIME as the
// silent part (retryable, but about the runtime, not the machine), and drops the
// reason only when the caller hung up — because that says nothing about the
// runtime. The underlying cause is kept in the message.
func TestNothingSentError_NamesTheRuntimeSilentUnlessTheCallerHungUp(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)

	waited, cancelWaited := context.WithTimeout(context.Background(), time.Hour)
	defer cancelWaited()
	fe := d.nothingSentError(waited, "ses_x", errors.New("connection refused"))
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable", fe)
	}
	if fe.Reason != fleet.ReasonRuntimeSilent {
		t.Errorf("Reason = %q, want %q — the runtime behind the session did not take the request",
			fe.Reason, fleet.ReasonRuntimeSilent)
	}
	if !strings.Contains(fe.Message, "connection refused") {
		t.Errorf("Message = %q, want the underlying cause kept", fe.Message)
	}

	hung, cancelHung := context.WithCancel(context.Background())
	cancelHung()
	if fe2 := d.nothingSentError(hung, "ses_x", nil); fe2.Reason != "" {
		t.Errorf("Reason = %q, want empty — the caller hung up, which says nothing about the runtime", fe2.Reason)
	}
}

// muster #738: two proven people who send the same words are two messages, even
// while the first post is unanswered and no person line is printed.
func TestSend_TwoPeopleUnansweredPostTwice(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newTestDriver(t, f)
	d.sendBound = 2 * time.Second
	ref := createOne(t, d, "/work/x", "k-738-1")

	var wg sync.WaitGroup
	for i, person := range []string{"boss", "other"} {
		ctx, cancel := context.WithCancel(context.Background())
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = d.Send(ctx, fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID},
				"the same words", driver.SendOptions{Submit: true, PersonID: person})
		}()
		if i == 0 {
			waitFor(t, "the first prompt", func() bool { return len(f.promptsFor(ref.ID)) == 1 })
			cancel()
			continue
		}
		defer cancel()
	}
	close(f.promptHold)
	wg.Wait()
	if got := len(f.promptsFor(ref.ID)); got != 2 {
		t.Fatalf("the runtime received %d prompts, want both people's", got)
	}
}

// muster #740: the two places a send can wait with nothing of the prompt on the
// wire. Each rig leaves the driver stuck there; reached reports that it got there,
// and prompts counts the prompts the runtime received.
var beforeTheWire = []struct {
	name string
	rig  func(t *testing.T) (d *Driver, ref fleet.SessionRef, reached func() bool, prompts func() int)
}{
	{"a 2.x agent write nobody answers", func(t *testing.T) (*Driver, fleet.SessionRef, func() bool, func() int) {
		release := make(chan struct{})
		rec := &ocRecorder{reply: func(w http.ResponseWriter, c ocCall) {
			if c.path == "/api/session/ses_p/agent" {
				<-release
			}
			w.Write([]byte(`{}`))
		}}
		d, srv := newWire2RecDriver(t, rec)
		t.Cleanup(func() { close(release) }) // before the server's own Close
		d.markSeen("ses_p", knownSession{srv: srv, cwd: "/w", name: "p", specAgent: "build"})
		count := func(suffix string) (n int) {
			for _, c := range rec.recorded() {
				if strings.HasSuffix(c.path, suffix) {
					n++
				}
			}
			return n
		}
		return d, fleet.SessionRef{ID: "ses_p"},
			func() bool { return count("/agent") == 1 },
			func() int { return count("/prompt") }
	}},
	{"no free request slot for the prompt", func(t *testing.T) (*Driver, fleet.SessionRef, func() bool, func() int) {
		f := newFakeServer(t)
		d := newTestDriver(t, f)
		ref := createOne(t, d, "/work/x", "k-740-slot")
		known, _ := d.wasSeen(ref.ID)
		for range engineMaxInflight {
			known.srv.slots() <- struct{}{}
		}
		return d, ref,
			func() bool { stage, ok := ledgerStageOf(d, ref.ID); return ok && stage == sendPosting },
			func() int { return len(f.promptsFor(ref.ID)) }
	}},
}

// muster #740, Done-when (1): nothing of the prompt was written, so the answer is
// the retryable unreachable either way — and whether it names the silent runtime
// turns on why the CALLER left. The post's own context is cancelled by the leave
// in both cases, so it cannot be what decides.
func TestSend_ACallerWhoLeavesBeforeThePromptIsOnTheWire(t *testing.T) {
	for _, c := range beforeTheWire {
		for _, leaving := range []struct {
			name   string
			reason string
		}{
			{"deadline", fleet.ReasonRuntimeSilent},
			{"cancel", ""},
		} {
			t.Run(c.name+"/"+leaving.name, func(t *testing.T) {
				d, ref, reached, prompts := c.rig(t)
				ctx, cancel := context.WithCancel(context.Background())
				if leaving.name == "deadline" {
					ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
				}
				defer cancel()
				answer := sendAsync(d, ctx, ref, "hello")
				waitFor(t, "the send to be stuck before the prompt", reached)
				if leaving.name == "cancel" {
					cancel()
				}

				got := <-answer
				var fe *fleet.Error
				if !errors.As(got.err, &fe) {
					t.Fatalf("answer = %+v / %v, want a *fleet.Error", got.rec, got.err)
				}
				if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable || !strings.Contains(fe.Message, "nothing was sent") {
					t.Fatalf("err = %+v, want the retryable nothing-was-sent unreachable", fe)
				}
				if fe.Reason != leaving.reason {
					t.Errorf("Reason = %q, want %q", fe.Reason, leaving.reason)
				}
				if n := prompts(); n != 0 {
					t.Errorf("the runtime received %d prompts, want 0", n)
				}
				if n := ledgerEntryCount(d, ref.ID); n != 0 {
					t.Errorf("the ledger kept %d entries for a send that wrote nothing", n)
				}
			})
		}
	}
}

// muster #740, Done-when (2): on the 2.x wire the agent is written before the
// prompt, unprobed, so a refusal of that write reaches the ledger with "nothing on
// the wire" also true. The refusal must win: the caller gets the runtime's answer
// back, not "nothing was sent, retry".
func TestSend_ARefused2xAgentWriteGivesThatAnswerBack(t *testing.T) {
	kind := func(want fleet.ErrorKind) func(error) bool {
		return func(err error) bool {
			var fe *fleet.Error
			return errors.As(err, &fe) && fe.Kind == want
		}
	}
	for _, c := range []struct {
		status int
		want   func(error) bool
	}{
		{http.StatusBadRequest, kind(fleet.ErrorInvalid)},
		{http.StatusUnauthorized, kind(fleet.ErrorUnauthorized)},
		{http.StatusNotFound, func(err error) bool { return errors.Is(err, fleet.ErrNoSuchSession) }},
		{http.StatusInternalServerError, isRuntimeFailure},
	} {
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			rec := &ocRecorder{reply: func(w http.ResponseWriter, call ocCall) {
				if call.path == "/api/session/ses_p/agent" {
					w.WriteHeader(c.status)
					return
				}
				w.Write([]byte(`{}`))
			}}
			d, srv := newWire2RecDriver(t, rec)
			d.markSeen("ses_p", knownSession{srv: srv, cwd: "/w", name: "p", specAgent: "build"})

			_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
				fleet.SessionRef{ID: "ses_p"}, "hello", driver.SendOptions{Submit: true})
			if err == nil || !c.want(err) || strings.Contains(err.Error(), "nothing was sent") {
				t.Fatalf("err = %v (%T), want the runtime's own %d", err, err, c.status)
			}
			for _, call := range rec.recorded() {
				if strings.HasSuffix(call.path, "/prompt") {
					t.Errorf("the prompt was posted after a refused agent write")
				}
			}
		})
	}
}

// muster #740, Done-when (3): the send that is held before its connection owns the
// session's lifecycle lock, and a replacement of the runtime waits for that lock.
// Shutdown waits for the replacement, so it has to cancel the send first or it
// sits out the whole post bound.
func TestSend_ShutdownDoesNotWaitOutASendThatAReplacementIsQueuedBehind(t *testing.T) {
	hold := &gatedTransport{holdPath: "prompt_async", gate: make(chan struct{})}
	d, _, _, _ := newWedgeDriver(t, WithHTTPClient(&http.Client{Transport: hold}))
	t.Cleanup(func() { close(hold.gate) })
	d.sendBound = time.Minute
	sess := mustCreate(t, d, "k-740-shutdown", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)

	answer := sendAsync(d, context.Background(), sess.SessionRef, "hello")
	waitFor(t, "the post to be held before the wire", func() bool { return hold.heldCount() == 1 })
	d.startReplace(known.srv, func() string { return "test: replace it" })
	time.Sleep(100 * time.Millisecond) // the replacement is a goroutine: give it time to queue
	if !known.srv.restarting.Load() || known.srv.wedge.Load() != nil {
		t.Fatal("the replacement is not waiting for the session's lock")
	}

	started := time.Now()
	if err := d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if took := time.Since(started); took > d.sendBound/3 {
		t.Fatalf("Shutdown took %s with a post bound of %s: it waited the send out", took, d.sendBound)
	}
	var fe *fleet.Error
	if got := <-answer; !errors.As(got.err, &fe) || fe.Kind != fleet.ErrorUnreachable || fe.Reason != "" {
		t.Errorf("the waiter = %+v / %v, want unreachable with no reason: the service is stopping", got.rec, got.err)
	}
}

// gotConnGate blocks the prompt POST at the instant its connection is obtained,
// before the send's own probe has been told: a trace hook added later runs first.
type gotConnGate struct{ reached, release chan struct{} }

func (g gotConnGate) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/prompt_async") {
		r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) {
				close(g.reached)
				<-g.release
			},
		}))
	}
	return http.DefaultTransport.RoundTrip(r)
}

// muster #670, plan T12: the caller leaves exactly as the connection is obtained.
// The leave reads "nothing sent" and cancels the post; the answer must follow what
// the probe says AFTER the post ended.
func TestSendLedger_ALeaveAsTheConnectionIsObtainedIsAnsweredUnknown(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	t.Cleanup(func() { close(f.promptHold) })
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-t12")
	gate := gotConnGate{reached: make(chan struct{}), release: make(chan struct{})}
	d.client.Transport = gate

	ctx, cancel := context.WithCancel(context.Background())
	answer := sendAsync(d, ctx, ref, "hello")
	<-gate.reached
	cancel()
	// waiters and the cancel change under one lock: no waiter means the post is cancelled.
	waitFor(t, "the only caller to leave", func() bool { return ledgerWaiters(d, ref.ID) == 0 })
	close(gate.release)

	if got := <-answer; got.err != nil || got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("answer = %+v / %v, want unknown: the connection was obtained", got.rec, got.err)
	}
	if n := ledgerEntryCount(d, ref.ID); n != 1 {
		t.Errorf("entries = %d, want the unresolved one kept so a repeat does not post", n)
	}
}

// muster #670, plan T13: the runtime is replaced while a post is on the wire. The
// message may have been stored, so the answer is unknown and a repeat is answered
// from the same entry instead of reaching the new process.
func TestSendLedger_AReplacementWhileAPostIsOnTheWireLeavesItUnresolved(t *testing.T) {
	posts := &gatedTransport{holdPath: "prompt_async", gate: make(chan struct{})}
	close(posts.gate) // holds nothing; it counts the prompt posts
	d, _, _, _ := newWedgeDriver(t, WithHTTPClient(&http.Client{Transport: posts}))
	sess := mustCreate(t, d, "k-670-t13", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old := known.srv
	// The process accepts every request from now on and answers none.
	hang := filepath.Join(string(known.cwd), fmt.Sprintf(".fake-hang-%d", pidOf(old)))
	if err := os.WriteFile(hang, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	answer := sendAsync(d, context.Background(), sess.SessionRef, "hello")
	waitFor(t, "the prompt to be on the wire", func() bool {
		d.sends.mu.Lock()
		defer d.sends.mu.Unlock()
		for _, e := range d.sends.ents {
			return e.probe.mayHaveSent()
		}
		return false
	})
	d.startReplace(old, func() string { return "test: replace it" })

	if got := <-answer; got.err != nil || got.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("answer = %+v / %v, want unknown", got.rec, got.err)
	}
	replacedBy(t, d, sess.ID, old)
	again := <-sendAsync(d, context.Background(), sess.SessionRef, "hello")
	if again.err != nil || again.rec.Outcome != fleet.OutcomeUnknown {
		t.Errorf("repeat = %+v / %v, want unknown", again.rec, again.err)
	}
	if n := posts.heldCount(); n != 1 {
		t.Errorf("prompt posts = %d, want the first one only", n)
	}
}

// muster #987: a send a close interrupts while it waits for the session's lock is
// answered with no reason: the close stopped it, not a silent runtime. That holds
// whether the lock comes to it, or its caller's deadline ends first.
func TestSendLedger_ACloseInLockWaitDoesNotNameASilentRuntime(t *testing.T) {
	for name, deadlineFirst := range map[string]bool{"the lock is granted": false, "the deadline ends first": true} {
		t.Run(name, func(t *testing.T) {
			f := newFakeServer(t)
			d := newLockingLedgerDriver(t, f)
			d.sendBound = 5 * time.Second
			ref := createOne(t, d, "/work/x", "k-987")

			unlock := sync.OnceFunc(d.lockSession(ref.ID))
			defer unlock()
			ctx, end := context.WithCancelCause(context.Background())
			defer end(nil)
			sent := sendAsync(d, ctx, ref, "hello")
			waitFor(t, "the send to wait for the session lock", func() bool {
				st, ok := ledgerStageOf(d, ref.ID)
				return ok && st == sendLockWait
			})
			d.sends.interrupt(ref.ID)
			if deadlineFirst {
				end(context.DeadlineExceeded)
			} else {
				unlock()
			}

			got := <-sent
			var fe *fleet.Error
			if !errors.As(got.err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
				t.Fatalf("the send answered %+v / %v, want a retryable unreachable", got.rec, got.err)
			}
			if fe.Reason != "" {
				t.Errorf("Reason = %q, want empty: the close stopped the send", fe.Reason)
			}
			unlock()
			d.sends.wg.Wait()
			if n := len(f.promptsFor(ref.ID)); n != 0 {
				t.Errorf("the runtime received %d prompts, want 0", n)
			}
		})
	}
}
