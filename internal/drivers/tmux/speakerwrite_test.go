package tmux

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/delivery/modclient/modtest"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #605: a Send says it is writing before the first byte that could reach
// the session, and marks a receipt answered from an earlier send, which wrote
// nothing.

func TestSpeakerWrite_AnnouncedBeforeThePaste(t *testing.T) {
	f := twoSessions()
	d := newTestDriver(f)
	var at []int
	receipt, err := d.Send(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, finishText,
		driver.SendOptions{Submit: true, OnWrite: func() { at = append(at, f.pasteLogLen()) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(at) != 1 || at[0] != 0 || f.pasteLogLen() != 1 {
		t.Fatalf("announced at %v pastes of %d, want once before the only paste (%s)", at, f.pasteLogLen(), receipt.Reason)
	}
	if receipt.NothingWritten {
		t.Errorf("a written send is marked as writing nothing: %+v", receipt)
	}
}

func TestSpeakerWrite_AnnouncedBeforeTheResumeEnter(t *testing.T) {
	f, d, ref := strandedUnconfirmed(t)
	before := submitsIn(f.callsSnapshot())
	var at []int
	receipt, handled, err := d.FinishStranded(context.Background(), testCaller, ref,
		func() { at = append(at, submitsIn(f.callsSnapshot())-before) })
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if len(at) != 1 || at[0] != 0 {
		t.Fatalf("announced after %v submit(s), want once and before the Enter (%s)", at, receipt.Reason)
	}
}

func TestSpeakerWrite_AnEmptiedComposerWritesNothing(t *testing.T) {
	f, d, ref := strandedUnconfirmed(t)
	f.setCapture("%1", idleFixtureFor(ref.ID))
	before := submitsIn(f.callsSnapshot())
	announced := 0
	receipt, err := d.Send(context.Background(), testCaller, ref, finishText,
		driver.SendOptions{Submit: true, ResumeIfStranded: true, OnWrite: func() { announced++ }})
	if err != nil {
		t.Fatal(err)
	}
	if announced != 0 || !receipt.NothingWritten || submitsIn(f.callsSnapshot()) != before {
		t.Fatalf("announced=%d receipt=%+v, want nothing written and marked so", announced, receipt)
	}
}

func TestSpeakerWrite_TheModuleLane(t *testing.T) {
	silent := modtest.JSON(map[string]any{"verdict": "silent", "enqueued": false, "elapsedMs": 5, "final": false})
	r, id := liveRig(t, modtest.Behaviour{})
	var mu sync.Mutex
	arrived := false
	r.fake.SetHandler(func(req modtest.Request) (any, *modtest.WireError, time.Duration) {
		if req.Op != "confirm" {
			return nil, nil, 0
		}
		mu.Lock()
		defer mu.Unlock()
		if arrived {
			return map[string]any{"verdict": "confirmed", "enqueued": true, "elapsedMs": 9, "final": true}, nil, 0
		}
		return json.RawMessage(silent), nil, 50 * time.Millisecond
	})

	ctx, cancel := short(t)
	defer cancel()
	var at []int
	announce := driver.SendOptions{OnWrite: func() { at = append(at, r.sends()) }}
	first := r.sendCtx(ctx, id, "written once", announce)
	if first.Outcome != fleet.OutcomeUnknown || len(at) != 1 || at[0] != 0 || first.NothingWritten {
		t.Fatalf("first: announced at %v, receipt = %+v", at, first)
	}
	held := r.send(id, "written once", announce)
	if !held.NothingWritten || len(at) != 1 {
		t.Errorf("held repeat: announced %d time(s), receipt = %+v", len(at), held)
	}
	mu.Lock()
	arrived = true
	mu.Unlock()
	late := r.send(id, "written once", announce)
	if late.Outcome != fleet.OutcomeQueued || !late.NothingWritten || len(at) != 1 {
		t.Errorf("late confirm: announced %d time(s), receipt = %+v", len(at), late)
	}
}
