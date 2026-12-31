package stub

import (
	"context"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The engine of a session with a sleep time stops when its answer finishes, and
// a read reports that without waking it (muster #1026).
func TestSleepingDriver_AnIdleEngineStopsAndAReadDoesNotWakeIt(t *testing.T) {
	ctx := context.Background()
	d := &SleepingDriver{}
	sess, err := d.Create(ctx, fleet.Request{}, "k", fleet.SessionSpec{Cwd: "/tmp", Name: "s", SleepAfter: "0s"})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Engine(sess.ID); got != fleet.EngineAwake {
		t.Fatalf("engine after create = %q, want %q", got, fleet.EngineAwake)
	}

	d.FinishAnswer(sess.ID)
	if got := d.Engine(sess.ID); got != fleet.EngineAsleep {
		t.Fatalf("engine after a 0s idle = %q, want %q", got, fleet.EngineAsleep)
	}

	// Reading never wakes it.
	st, err := d.State(ctx, fleet.Request{}, fleet.SessionRef{ID: sess.ID})
	if err != nil {
		t.Fatal(err)
	}
	if st.Engine == nil || st.Engine.Status != fleet.EngineAsleep {
		t.Fatalf("state.engine = %+v, want asleep", st.Engine)
	}
	if _, err := d.List(ctx, fleet.Request{}, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Rename(ctx, fleet.Request{}, fleet.SessionRef{ID: sess.ID}, "renamed"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Interrupt(ctx, fleet.Request{}, fleet.SessionRef{ID: sess.ID}); err != nil {
		t.Fatal(err)
	}
	if w := d.Wakes(sess.ID); w != 0 {
		t.Fatalf("a read interrupted by a rename/interrupt woke the engine %d times, want 0", w)
	}
}

// A message starts a sleeping engine: it goes waking, and awake when the wake
// finishes. The sleep time cannot be honoured while it is awake.
func TestSleepingDriver_AMessageWakesASleepingEngine(t *testing.T) {
	ctx := context.Background()
	d := &SleepingDriver{}
	sess, err := d.Create(ctx, fleet.Request{}, "k", fleet.SessionSpec{Cwd: "/tmp", SleepAfter: "0s"})
	if err != nil {
		t.Fatal(err)
	}
	d.FinishAnswer(sess.ID)

	rcpt, err := d.Send(ctx, fleet.Request{}, fleet.SessionRef{ID: sess.ID}, "hello", driver.SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rcpt.Outcome != fleet.OutcomeQueued {
		t.Fatalf("send to a sleeping engine = %q, want queued", rcpt.Outcome)
	}
	if got := d.Engine(sess.ID); got != fleet.EngineWaking {
		t.Fatalf("engine after a send = %q, want %q", got, fleet.EngineWaking)
	}
	if !d.FinishWake(sess.ID) {
		t.Fatal("FinishWake on a waking engine = false")
	}
	if got := d.Engine(sess.ID); got != fleet.EngineAwake {
		t.Fatalf("engine after the wake finished = %q, want %q", got, fleet.EngineAwake)
	}
	if w := d.Wakes(sess.ID); w != 1 {
		t.Fatalf("wakes = %d, want 1", w)
	}
	// Respond is refused while asleep and never wakes.
	if _, err := d.Respond(ctx, fleet.Request{}, fleet.SessionRef{ID: sess.ID}, fleet.Response{}); err != nil {
		t.Fatal(err)
	}
}

// A sleep time in the future stops the engine only when the clock reaches it,
// and `never` never stops it.
func TestSleepingDriver_ATimeStopsWhenItIsReachedAndNeverNeverDoes(t *testing.T) {
	ctx := context.Background()
	d := &SleepingDriver{}
	long, err := d.Create(ctx, fleet.Request{}, "k", fleet.SessionSpec{Cwd: "/tmp", SleepAfter: "30m"})
	if err != nil {
		t.Fatal(err)
	}
	d.FinishAnswer(long.ID)
	d.Advance(29 * time.Minute)
	if got := d.Engine(long.ID); got != fleet.EngineAwake {
		t.Fatalf("engine 29m into a 30m idle = %q, want awake", got)
	}
	d.Advance(2 * time.Minute)
	if got := d.Engine(long.ID); got != fleet.EngineAsleep {
		t.Fatalf("engine 31m into a 30m idle = %q, want asleep", got)
	}

	forever, err := d.Create(ctx, fleet.Request{}, "k2", fleet.SessionSpec{Cwd: "/tmp", SleepAfter: fleet.SleepNever})
	if err != nil {
		t.Fatal(err)
	}
	d.FinishAnswer(forever.ID)
	d.Advance(100 * time.Hour)
	if got := d.Engine(forever.ID); got != fleet.EngineAwake {
		t.Fatalf("engine with sleepAfter never after 100h = %q, want awake", got)
	}
	if got := d.SleepAfterOf(forever.ID); got != fleet.SleepNever {
		t.Fatalf("sleepAfter = %q, want never", got)
	}
}

// The engine change reaches the event stream, so a caller learns the engine
// stopped from the session's own feed and not a poll (muster #1026).
func TestSleepingDriver_AnEngineChangeIsAnnouncedOnTheFeed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := &SleepingDriver{}
	sess, err := d.Create(ctx, fleet.Request{}, "k", fleet.SessionSpec{Cwd: "/tmp", SleepAfter: "0s"})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := d.Subscribe(ctx, fleet.Request{}, driver.SubscribeFilter{Sessions: []string{sess.ID}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	d.FinishAnswer(sess.ID)
	ev, err := stream.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != fleet.EventSessionState {
		t.Fatalf("event kind = %q, want %q", ev.Kind, fleet.EventSessionState)
	}
	payload, ok := ev.Payload.(fleet.SessionStatePayload)
	if !ok {
		t.Fatalf("payload = %T, want SessionStatePayload", ev.Payload)
	}
	if payload.State.Engine == nil || payload.State.Engine.Status != fleet.EngineAsleep {
		t.Fatalf("announced engine = %+v, want asleep", payload.State.Engine)
	}
}
