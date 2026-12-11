package tmux

import (
	"context"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/delivery/modclient/modtest"
	"github.com/futurelastic/muster/internal/driver"
)

// #551: the built-in path refused a session whose composer it could not read,
// but a live delivery lane skipped that read and reported the same send
// `queued`/`performed` while nothing arrived. The lane now reads the composer
// before it writes and refuses with the built-in path's own words.

// paneIDForSession finds the pane a rig's session is painted on.
func (f *fakeMux) paneIDForSession(session string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if s.name == session {
			return s.paneID
		}
	}
	return ""
}

// noComposerScreen is the measured #551 shape: a finished turn's status line
// and a full-screen interface with no composer of its own.
const noComposerScreen = "✻ Brewed for 1m 0s\nA full-screen interface with no composer of its own\n"

func TestModuleSend_NoComposerRefusesAndWritesNothing(t *testing.T) {
	r, id := liveRig(t, modtest.Behaviour{})
	r.mux.setCapture(r.mux.paneIDForSession(id), noComposerScreen)

	got := r.send(id, "hello there", driver.SendOptions{})

	if got.Outcome != fleet.OutcomeRefused {
		t.Fatalf("outcome = %q, want refused; receipt = %+v", got.Outcome, got)
	}
	if !strings.Contains(got.Reason, "no composer has been painted") {
		t.Errorf("reason = %q, want the built-in path's no-composer wording", got.Reason)
	}
	if r.sends() != 0 {
		t.Errorf("the module received %d send(s); want none", r.sends())
	}
	if r.pastes() != 0 {
		t.Errorf("the built-in path pasted %d time(s); want none", r.pastes())
	}
	// The refusal still names the path it would have taken, so an operator can
	// see the lane was live rather than that no lane existed.
	if got.RouteOf() != fleet.RouteModule || got.ModuleOf() != modName {
		t.Errorf("receipt = %+v, want the module route named", got)
	}
}

func TestModuleSend_ClippedComposerRefusesAndWritesNothing(t *testing.T) {
	r, id := liveRig(t, modtest.Behaviour{})
	r.mux.setCapture(r.mux.paneIDForSession(id), clippedComposerFixture())

	got := r.send(id, "hello there", driver.SendOptions{})

	if got.Outcome != fleet.OutcomeRefused {
		t.Fatalf("outcome = %q, want refused; receipt = %+v", got.Outcome, got)
	}
	if !strings.Contains(got.Reason, "clipped") && !strings.Contains(got.Reason, "taller than") {
		t.Errorf("reason = %q, want the clipped-composer wording", got.Reason)
	}
	if r.sends() != 0 || r.pastes() != 0 {
		t.Errorf("module sends = %d, pastes = %d; want 0 and 0", r.sends(), r.pastes())
	}
}

// The feedback-draft card hiding the composer is refused with the card named,
// not the generic no-composer sentence, as on the built-in path (#215).
func TestModuleSend_FeedbackCardOverComposerRefuses(t *testing.T) {
	r, id := liveRig(t, modtest.Behaviour{})
	r.mux.setCapture(r.mux.paneIDForSession(id), cardScreen(cardOpts{}))

	got := r.send(id, "hello there", driver.SendOptions{})

	if got.Outcome != fleet.OutcomeRefused {
		t.Fatalf("outcome = %q, want refused; receipt = %+v", got.Outcome, got)
	}
	if !strings.Contains(got.Reason, "feedback-draft card") {
		t.Errorf("reason = %q, want the feedback card named", got.Reason)
	}
	if r.sends() != 0 {
		t.Errorf("the module received %d send(s); want none", r.sends())
	}
}

// A composer the lane can read is still delivered, so the gate does not refuse
// the ordinary case it was added around.
func TestModuleSend_ReadableComposerStillUsesTheLane(t *testing.T) {
	r, id := liveRig(t, modtest.Behaviour{})

	got := r.send(id, "hello there", driver.SendOptions{})

	if got.Outcome != fleet.OutcomeQueued {
		t.Fatalf("outcome = %q, want queued; receipt = %+v", got.Outcome, got)
	}
	if r.sends() != 1 {
		t.Errorf("module sends = %d, want 1", r.sends())
	}
}

// Create's first send is the same Send (RouteAuto), so it takes the same
// composer gate: a prompt that could not reach a composer resolves refused,
// never queued, and the lane never sees a write.
func TestInitialPrompt_NoComposerResolvesRefusedAndWritesNothing(t *testing.T) {
	r, id := liveRig(t, modtest.Behaviour{})
	r.mux.setCapture(r.mux.paneIDForSession(id), noComposerScreen)
	r.d.noteCreateRecord(id, "/work/lane1", fleet.SessionSpec{Cwd: "/work/lane1", Prompt: "do the thing"})

	r.d.deliverInitialPrompt(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: id}, "do the thing")

	rec, ok := r.d.createRecordFor(id, "/work/lane1")
	if !ok {
		t.Fatal("create record vanished")
	}
	if rec.PromptOutcome != string(fleet.OutcomeRefused) {
		t.Fatalf("initial prompt outcome = %q, want %q (evidence %q)", rec.PromptOutcome, fleet.OutcomeRefused, rec.PromptEvidence)
	}
	if !strings.Contains(rec.PromptEvidence, "no composer has been painted") {
		t.Errorf("evidence = %q, want the no-composer reason", rec.PromptEvidence)
	}
	if r.sends() != 0 || r.pastes() != 0 {
		t.Errorf("module sends = %d, pastes = %d; want 0 and 0", r.sends(), r.pastes())
	}
}
