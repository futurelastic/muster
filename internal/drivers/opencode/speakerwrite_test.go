package opencode

import (
	"context"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #605: the call that posts says it is writing before the prompt is on
// the wire; a call answered from another's post says it wrote nothing.
func TestSpeakerWrite(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newTestDriver(t, f)
	d.sendBound = 5 * time.Second
	ref := createOne(t, d, "/work/x", "k-605")

	type res struct {
		rec fleet.DeliveryReceipt
		err error
	}
	var at []int // prompts the runtime held at each announcement; -1 marks a joiner
	send := func(ctx context.Context, text string, prompts func() int) chan res {
		done := make(chan res, 1)
		go func() {
			rec, err := d.Send(ctx, fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID}, text,
				driver.SendOptions{Submit: true, OnWrite: func() { at = append(at, prompts()) }})
			done <- res{rec, err}
		}()
		return done
	}
	posted := func() int { return len(f.promptsFor(ref.ID)) }

	// The first caller gives up after the runtime has the prompt; a second joins
	// the same post.
	ctx, cancel := context.WithCancel(context.Background())
	first := send(ctx, "go on", posted)
	waitFor(t, "the prompt to reach the runtime", func() bool { return posted() == 1 })
	cancel()
	if r := <-first; r.err != nil || r.rec.Outcome != fleet.OutcomeUnknown || r.rec.NothingWritten {
		t.Fatalf("the call that posted: %+v %v", r.rec, r.err)
	}
	joined := send(context.Background(), "go on", func() int { return -1 })
	close(f.promptHold)
	if r := <-joined; r.err != nil || !r.rec.NothingWritten {
		t.Fatalf("the call that joined: %+v %v", r.rec, r.err)
	}

	other := <-send(context.Background(), "other text", posted)
	if other.err != nil || other.rec.Outcome != fleet.OutcomeQueued || other.rec.NothingWritten {
		t.Fatalf("other text: %+v %v", other.rec, other.err)
	}

	// An accepted entry nobody has read yet answers the next call.
	ctx, cancel = context.WithCancel(context.Background())
	f.promptHold = make(chan struct{})
	late := send(ctx, "again", posted)
	waitFor(t, "the third prompt to reach the runtime", func() bool { return posted() == 3 })
	cancel()
	<-late
	close(f.promptHold)
	waitFor(t, "the post to settle", func() bool {
		d.sends.mu.Lock()
		defer d.sends.mu.Unlock()
		for _, e := range d.sends.ents {
			if e.state == sendAccepted {
				return true
			}
		}
		return false
	})
	repeat := <-send(context.Background(), "again", func() int { return -1 })
	if repeat.err != nil || repeat.rec.Outcome != fleet.OutcomeQueued || !repeat.rec.NothingWritten {
		t.Fatalf("the repeat: %+v %v", repeat.rec, repeat.err)
	}

	if len(at) != 3 || at[0] != 0 || at[1] != 1 || at[2] != 2 {
		t.Errorf("announced at %v prompts, want once before each of the three posts", at)
	}
	if posted() != 3 {
		t.Errorf("the runtime received %d prompts, want 3", posted())
	}
}
