package tmux

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/delivery/modclient"
	"github.com/futurelastic/muster/internal/delivery/modclient/modtest"
)

// muster #951: a create's prompt that begins with "/" is delivered when the
// service found the create to be a person's own turn (Request.HumanRelay), and
// refused, as #180 has it, when it did not.

const slashPrompt = "/some-skill with an argument"

func personCaller() fleet.Request {
	req := testCaller
	req.HumanRelay = true
	return req
}

// pasted is every payload that reached a pane, in order.
func (f *fakeMux) pastedPayloads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.pasteLog...)
}

func deliverSlash(t *testing.T, f *fakeMux, d *Driver, req fleet.Request, prompt string) createRecord {
	t.Helper()
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	d.noteCreateRecord(ref.ID, "/work/alpha", fleet.SessionSpec{Cwd: "/work/alpha", Prompt: prompt})
	d.deliverInitialPrompt(context.Background(), req, ref, prompt)
	rec, ok := d.createRecordFor(ref.ID, "/work/alpha")
	if !ok {
		t.Fatal("create record vanished")
	}
	return rec
}

func TestInitialPrompt_ASlashCommandNeedsAPersonsOwnTurn(t *testing.T) {
	t.Run("a person's turn is typed as it stands", func(t *testing.T) {
		f := twoSessions()
		rec := deliverSlash(t, f, newTestDriver(f), personCaller(), slashPrompt)
		if got := f.pastedPayloads(); len(got) != 1 || got[0] != slashPrompt {
			t.Errorf("pasted %q, want the prompt once, as typed", got)
		}
		if rec.PromptOutcome != string(fleet.OutcomeQueued) {
			t.Errorf("outcome = %q (%s), want queued", rec.PromptOutcome, rec.PromptEvidence)
		}
	})

	t.Run("without the finding it is refused and nothing is typed", func(t *testing.T) {
		f := twoSessions()
		rec := deliverSlash(t, f, newTestDriver(f), testCaller, slashPrompt)
		if got := f.pastedPayloads(); len(got) != 0 {
			t.Errorf("pasted %q, want nothing", got)
		}
		if rec.PromptOutcome != string(fleet.OutcomeRefused) || !strings.Contains(rec.PromptEvidence, "#180") {
			t.Errorf("record = %+v, want the #180 refusal", rec)
		}
	})

	t.Run("a shell line is refused for a person too", func(t *testing.T) {
		f := twoSessions()
		rec := deliverSlash(t, f, newTestDriver(f), personCaller(), "!id")
		if got := f.pastedPayloads(); len(got) != 0 {
			t.Errorf("pasted %q, want nothing", got)
		}
		if rec.PromptOutcome != string(fleet.OutcomeRefused) {
			t.Errorf("record = %+v, want refused (#53)", rec)
		}
	})

	t.Run("the retry after a swallowed submit keeps the finding", func(t *testing.T) {
		f := twoSessions()
		d := New("testbox", withExec(swallowFirstSubmits(f, 2)), withNonce(func() string { return testNonce }),
			withClock(func() time.Time { return time.Unix(1785760000, 0) }))
		rec := deliverSlash(t, f, d, personCaller(), slashPrompt)
		if got := d.counters.Snapshot()[counterInitialPromptRetried]; got != 1 {
			t.Fatalf("retried %d time(s), want 1", got)
		}
		if rec.PromptOutcome != string(fleet.OutcomeQueued) || !strings.Contains(rec.PromptEvidence, "second attempt") {
			t.Errorf("record = %+v, want delivered on the second attempt", rec)
		}
		if got := f.pastedPayloads(); len(got) != 1 {
			t.Errorf("pasted %q, want the prompt typed once", got)
		}
	})
}

func TestInitialPrompt_ASlashCommandKeepsTheFindingWhileItWaits(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = fixtureMenu // a startup dialog is up
	d := newTestDriver(f)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	spec := fleet.SessionSpec{Cwd: "/work/alpha", Prompt: slashPrompt}
	d.noteCreateRecord(ref.ID, "/work/alpha", spec)

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.settleNewSession(personCaller(), ref, spec)
	}()
	waitFor(t, "the prompt to be recorded pending on the dialog", func() bool {
		rec, ok := d.createRecordFor(ref.ID, "/work/alpha")
		return ok && rec.PromptOutcome == "" && rec.PromptWaitingOn == string(fleet.WaitingPrompt)
	})
	f.setCapture("%1", idleFixtureFor("alpha"))
	select {
	case <-done:
	case <-time.After(waitForTimeout):
		t.Fatal("settleNewSession never returned after the dialog was answered")
	}

	if got := f.pastedPayloads(); len(got) != 1 || got[0] != slashPrompt {
		t.Errorf("pasted %q, want the prompt once, as typed", got)
	}
	if rec, _ := d.createRecordFor(ref.ID, "/work/alpha"); rec.PromptOutcome != string(fleet.OutcomeQueued) {
		t.Errorf("record = %+v, want queued", rec)
	}
}

// The whole create: the finding on the Request reaches the pane, and a repeat of
// the key types nothing a second time.
func TestCreate_ASlashPromptIsTypedOnceAcrossAReplay(t *testing.T) {
	f := twoSessions()
	f.createAdds = true
	d := newTestDriver(f)
	spec := fleet.SessionSpec{Name: "gamma", Cwd: "/work/new", Prompt: slashPrompt}

	first, err := d.Create(context.Background(), personCaller(), "slash-key", spec)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the prompt to be typed and resolved", func() bool {
		rec, ok := d.createRecordFor(first.ID, "/work/new")
		return ok && rec.PromptOutcome != ""
	})
	again, err := d.Create(context.Background(), personCaller(), "slash-key", spec)
	if err != nil || !again.Replayed {
		t.Fatalf("repeat = replayed %v, %v; want a replay", again.Replayed, err)
	}
	if got := f.pastedPayloads(); len(got) != 1 || got[0] != slashPrompt {
		t.Errorf("pasted %q, want the prompt once", got)
	}
}

// A live delivery lane carries the launch prompt (#368), and is told it may
// carry a leading "/".
func TestInitialPrompt_LiveLaneCarriesAPersonsSlashCommand(t *testing.T) {
	r, id := liveRig(t, modtest.Behaviour{})
	r.seedPromptRecord(id, "/work/lane1", slashPrompt)

	r.d.deliverInitialPrompt(context.Background(), personCaller(), fleet.SessionRef{Machine: "testbox", ID: id}, slashPrompt)

	if r.sends() != 1 || r.pastes() != 0 {
		t.Fatalf("module sends = %d, pastes = %d; want the lane to carry it (1 and 0)", r.sends(), r.pastes())
	}
	for _, rec := range r.fake.Requests() {
		if rec.Op != "send" {
			continue
		}
		var a modclient.SendArgs
		if err := json.Unmarshal(rec.Args, &a); err != nil {
			t.Fatal(err)
		}
		if a.Text != slashPrompt || !a.AllowLeadingSlash {
			t.Errorf("lane was given %+v, want the prompt with the leading slash allowed", a)
		}
	}
}
