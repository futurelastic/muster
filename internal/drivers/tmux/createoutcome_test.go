package tmux

import (
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #751. The terminal driver tells the service what became of a create's
// prompt, which it learns after the create has answered, and names on a replay
// the call whose prompt the session was handed.

var _ driver.PromptOutcomeReporter = (*Driver)(nil)

type outcomeLog struct {
	mu  sync.Mutex
	got map[string][]fleet.Outcome
}

func (l *outcomeLog) PromptSettled(id string, o fleet.Outcome) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.got == nil {
		l.got = map[string][]fleet.Outcome{}
	}
	l.got[id] = append(l.got[id], o)
}

func (l *outcomeLog) of(id string) []fleet.Outcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]fleet.Outcome(nil), l.got[id]...)
}

func (r *retryEnv) createAs(deliveryID, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	req := testCaller
	req.DeliveryID = deliveryID
	return r.d.Create(r.t.Context(), req, key, spec)
}

func promptSpec(r *retryEnv, name string) fleet.SessionSpec {
	spec := plainSpec(r, name)
	spec.Prompt = "do the work"
	return spec
}

func TestCreateOutcome_TerminalPromptSettlesAfterThe201(t *testing.T) {
	r := newRetryEnv(t)
	log := &outcomeLog{}
	r.d.SetPromptOutcomes(log)

	sess, err := r.createAs("d1", "k", promptSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	if sess.PromptDelivery == nil || sess.PromptDelivery.Outcome != nil {
		t.Fatalf("promptDelivery = %+v, want pending in the answer", sess.PromptDelivery)
	}
	waitFor(t, "the prompt's outcome to be reported", func() bool { return len(log.of("d1")) == 1 })
	rec, ok := r.d.createRecordFor("gamma", r.cwd)
	if !ok || rec.PromptOutcome != string(log.of("d1")[0]) {
		t.Errorf("reported %v, create record %+v: want one answer", log.of("d1"), rec)
	}

	again, err := r.createAs("d2", "k", promptSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replayed || again.DeliveredBy != "d1" {
		t.Errorf("replay = %+v, want delivered by d1", again)
	}
	r.restart()
	later, err := r.createAs("d3", "k", promptSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	if later.DeliveredBy != "d1" {
		t.Errorf("after a restart delivered by %q, want d1", later.DeliveredBy)
	}
}

// A prompt can wait at a dialog for longer than its create record is kept.
func TestCreateOutcome_ASettleAfterTheCreateRecordExpiredIsStillReported(t *testing.T) {
	d := newTestDriver(twoSessions())
	log := &outcomeLog{}
	d.SetPromptOutcomes(log)
	d.notePromptDelivered("no-record-any-more", "d1", fleet.OutcomeQueued, "e")
	if got := log.of("d1"); len(got) != 1 || got[0] != fleet.OutcomeQueued {
		t.Errorf("reported = %v, want queued", got)
	}
}

// An adopted create types no prompt, so no call delivered one, and the call
// that started the session is told its own never will be.
func TestAnAdoptedCreateNamesNoDeliverer(t *testing.T) {
	r := newRetryEnv(t)
	log := &outcomeLog{}
	r.d.SetPromptOutcomes(log)
	r.plans = []startPlan{startLostServer}
	_, err := r.createAs("d1", "k", promptSpec(r, "gamma"))
	unknownOutcome(t, err)

	got, err := r.createAs("d2", "k", promptSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Adopted == nil || got.DeliveredBy != "" {
		t.Errorf("adopted = %+v, want no deliverer", got)
	}
	if said := log.of("d1"); len(said) != 1 || said[0] != fleet.OutcomeRefused {
		t.Errorf("first call told %v, want refused", said)
	}
	again, err := r.createAs("d3", "k", promptSpec(r, "gamma"))
	if err != nil || again.DeliveredBy != "" {
		t.Errorf("second repeat = %+v, %v; want no deliverer", again, err)
	}
}

// A session can end before its prompt could be typed. That ends the wait too,
// and the call is told.
func TestCreateOutcome_ASessionGoneBeforeItsPromptIsReported(t *testing.T) {
	d := newTestDriver(twoSessions())
	log := &outcomeLog{}
	d.SetPromptOutcomes(log)
	req := testCaller
	req.DeliveryID = "d1"

	d.settleNewSession(req, fleet.SessionRef{ID: "never-there"}, fleet.SessionSpec{Prompt: "do the work"})
	if got := log.of("d1"); len(got) != 1 || got[0] != fleet.OutcomeUnknown {
		t.Errorf("reported = %v, want unknown", got)
	}
}

// A create that carried no prompt delivered none, whatever id it came with.
func TestAPromptlessCreateNamesNoDeliverer(t *testing.T) {
	r := newRetryEnv(t)
	if _, err := r.createAs("d1", "k", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	again, err := r.createAs("d2", "k", plainSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replayed || again.DeliveredBy != "" {
		t.Errorf("replay = %+v, want no deliverer", again)
	}
}
