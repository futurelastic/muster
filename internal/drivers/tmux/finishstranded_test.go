package tmux

import (
	"context"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #589: the driver finishes its own proven stranded delivery when the
// session is idle, and nothing else.

const finishText = "status report please, one line each"

// strandedUnconfirmed leaves finishText in the composer of an idle session with
// a live stranded record: the submit never registered.
func strandedUnconfirmed(t *testing.T) (*fakeMux, *Driver, fleet.SessionRef) {
	t.Helper()
	f := twoSessions()
	f.swallowSubmit = true
	d := newTestDriver(f)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	first, err := d.Send(context.Background(), testCaller, ref, finishText, driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatal(err)
	}
	if first.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("setup: outcome = %s (%s), want unknown", first.Outcome, first.Reason)
	}
	f.mu.Lock()
	f.swallowSubmit = false
	f.mu.Unlock()
	return f, d, ref
}

func TestFinishStrandedSubmitsOwnLiveStrandOnceWithNoRetry(t *testing.T) {
	f, d, ref := strandedUnconfirmed(t)
	before := submitsIn(f.callsSnapshot())

	if got := d.StrandedSessions(); len(got) != 1 || got[0] != ref.ID {
		t.Fatalf("StrandedSessions = %v, want [%s]", got, ref.ID)
	}
	receipt, handled, err := d.FinishStranded(context.Background(), testCaller, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !handled || receipt.Outcome != fleet.OutcomeQueued {
		t.Fatalf("handled=%v outcome=%s (%s), want handled and queued", handled, receipt.Outcome, receipt.Reason)
	}
	if n := submitsIn(f.callsSnapshot()) - before; n != 1 {
		t.Fatalf("%d submit keystroke(s), want exactly 1", n)
	}
	if got := d.counters.Snapshot()[counterStrandFinished]; got != 1 {
		t.Fatalf("strand_finish.finished = %d, want 1", got)
	}
	// Finished: nothing is left to finish, so a second pass writes nothing.
	if _, handled, _ := d.FinishStranded(context.Background(), testCaller, ref, nil); handled {
		t.Fatal("a delivery that was already finished was handled again")
	}
	if n := submitsIn(f.callsSnapshot()) - before; n != 1 {
		t.Fatalf("%d submit keystroke(s) after the second pass, want still 1", n)
	}
}

func TestFinishStrandedSubmitsAHandedBackQueuedDelivery(t *testing.T) {
	f := twoSessions()
	d := newTestDriver(f)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	if _, err := d.Send(context.Background(), testCaller, ref, handbackText,
		driver.SendOptions{Submit: true, From: handbackFrom}); err != nil {
		t.Fatal(err)
	}
	handBack(f, handbackText, handbackFrom)
	before := submitsIn(f.callsSnapshot())

	receipt, handled, err := d.FinishStranded(context.Background(), testCaller, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !handled || receipt.Outcome != fleet.OutcomeQueued {
		t.Fatalf("handled=%v outcome=%s (%s), want handled and queued", handled, receipt.Outcome, receipt.Reason)
	}
	if n := submitsIn(f.callsSnapshot()) - before; n < 1 {
		t.Fatalf("no submit keystroke for a handed-back delivery")
	}
}

func TestFinishStrandedSubmitsAfterTheLiveRecordLapsed(t *testing.T) {
	f, d, ref := strandThenAge(t, finishText)
	before := submitsIn(f.callsSnapshot())
	receipt, handled, err := d.FinishStranded(context.Background(), testCaller, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !handled || receipt.Outcome != fleet.OutcomeQueued {
		t.Fatalf("handled=%v outcome=%s (%s), want handled and queued", handled, receipt.Outcome, receipt.Reason)
	}
	if n := submitsIn(f.callsSnapshot()) - before; n < 1 {
		t.Fatal("a delivery proven by a tombstone was not submitted")
	}
}

// The draft rule: text of the same length that is not the driver's own is never
// submitted, and the session reads unsent-input.
func TestFinishStrandedNeverSubmitsAPersonsDraft(t *testing.T) {
	f, d, ref := strandedUnconfirmed(t)
	draft := "x" + finishText[1:] // same length, not the driver's text
	if len(draft) != len(finishText) || draft == finishText {
		t.Fatal("setup: the draft must differ in content and match in length")
	}
	f.setCapture("%1", composerHolding(draft))
	before := len(f.callsSnapshot())

	_, handled, err := d.FinishStranded(context.Background(), testCaller, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	if handled {
		t.Fatal("a person's draft was handled")
	}
	if n := submitsIn(f.callsSnapshot()[before:]); n != 0 {
		t.Fatalf("%d submit keystroke(s) against a person's draft", n)
	}
	st := stateOf(t, d, ref)
	if st.Status != fleet.StatusWaitingInput || st.WaitingOn != fleet.WaitingUnsentInput || st.StrandedDelivery {
		t.Fatalf("state = %s / %s / strandedDelivery=%v, want waiting_input / unsent-input / false", st.Status, st.WaitingOn, st.StrandedDelivery)
	}
}

func TestFinishStrandedLeavesAComposerItHasNoMemoryOfAlone(t *testing.T) {
	f := twoSessions()
	d := newTestDriver(f)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	f.setCapture("%1", composerHolding(finishText))
	before := len(f.callsSnapshot())
	if got := d.StrandedSessions(); len(got) != 0 {
		t.Fatalf("StrandedSessions = %v, want none", got)
	}
	if _, handled, _ := d.FinishStranded(context.Background(), testCaller, ref, nil); handled {
		t.Fatal("a composer with no delivery memory was handled")
	}
	if got := len(f.callsSnapshot()); got != before {
		t.Fatalf("%d tmux call(s) made for a session with no memory, want none", got-before)
	}
}

func TestFinishStrandedWaitsForAnIdleSession(t *testing.T) {
	f, d, ref := strandedUnconfirmed(t)
	// The runtime is mid-turn: the composer still holds the text but the session
	// is working, so it is not unsent input waiting for anyone.
	f.setCapture("%1", "  transcript line\n✻ Brewing… (12s · esc to interrupt)\n"+rule+"\n❯ "+finishText+"\n"+rule+"\n  ⏵⏵ auto mode on")
	before := len(f.callsSnapshot())
	if st := stateOf(t, d, ref); st.Status != fleet.StatusWorking {
		t.Fatalf("setup: status = %s, want working", st.Status)
	}
	_, handled, err := d.FinishStranded(context.Background(), testCaller, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	if handled {
		t.Fatal("a working session was handled")
	}
	if n := submitsIn(f.callsSnapshot()[before:]); n != 0 {
		t.Fatalf("%d submit keystroke(s) into a working session", n)
	}
}
