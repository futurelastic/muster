package opencode

import (
	"sync"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// What became of a create's opening prompt (muster #751). The post is detached
// (sendledger.go), so it can end after the create has answered: the service is
// told when it does, and a replay of the key reads the same answer.

const (
	openingAccepted = "the runtime accepted the opening prompt"
	openingRefused  = "the runtime was not given the opening prompt, or refused it"
	openingFailed   = "the runtime answered the opening prompt with a failure; it may have kept the text"
	openingNoAnswer = "the opening prompt was handed to the runtime, which did not answer: it may still arrive"
	openingInFlight = "the opening prompt was handed to the runtime, which has not answered yet"
)

// openingReport is one create's opening prompt: the call that carried it, and
// how its post ended.
//
// Once a post has begun, only the post says how it ended: the create can be
// answered first, by somebody closing the session under it, while the runtime
// already holds the text.
type openingReport struct {
	// deliveryID is the create call's Request.DeliveryID, empty when the service
	// keeps no record of it.
	deliveryID string

	mu       sync.Mutex
	posting  bool          // the prompt is about to be, or has been, sent
	outcome  fleet.Outcome // empty while nothing has said how it ended
	evidence string
}

func (r *openingReport) markPosting() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.posting = true
}

func (r *openingReport) set(outcome fleet.Outcome, evidence string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outcome, r.evidence = outcome, evidence
}

// answer is what a create, or a replay of it, says about the prompt. nil is a
// create that carried none.
func (r *openingReport) answer() *fleet.PromptDelivery {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outcome == "" {
		return fleet.PromptPending("", openingInFlight)
	}
	return fleet.PromptDelivered(r.outcome, r.evidence)
}

// deliveredBy names the call whose prompt the session may have been handed, ""
// when none was.
func (r *openingReport) deliveredBy() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outcome == fleet.OutcomeRefused {
		return ""
	}
	return r.deliveryID
}

var _ driver.PromptOutcomeReporter = (*Driver)(nil)

// SetPromptOutcomes implements driver.PromptOutcomeReporter. Set before the
// driver takes a call.
func (d *Driver) SetPromptOutcomes(p driver.PromptOutcomes) { d.promptOutcomes = p }

// openingSettled keeps how an opening prompt ended and tells the service. The
// caller holds none of the driver's locks.
func (d *Driver) openingSettled(r *openingReport, outcome fleet.Outcome, evidence string) {
	r.set(outcome, evidence)
	if d.promptOutcomes != nil && r.deliveryID != "" {
		d.promptOutcomes.PromptSettled(r.deliveryID, outcome)
	}
}

// openingFailedToStart notes that opening failed. When no post had begun, the
// runtime was handed nothing and nobody else will say so. When one had, this says
// nothing: openingPosted reports how it ended.
func (d *Driver) openingFailedToStart(r *openingReport) {
	r.mu.Lock()
	posting := r.posting
	r.mu.Unlock()
	if !posting {
		d.openingSettled(r, fleet.OutcomeRefused, openingRefused)
	}
}

// openingPosted reads how the post of an opening prompt ended, by the same
// answers that decide its delivery link.
func (d *Driver) openingPosted(r *openingReport, err error, mayHaveSent bool) {
	switch {
	case err == nil:
		d.openingSettled(r, fleet.OutcomeQueued, openingAccepted)
	case isNotFound(err), isRuntimeRefusal(err), !mayHaveSent:
		d.openingSettled(r, fleet.OutcomeRefused, openingRefused)
	case isRuntimeFailure(err):
		// A 5xx after the text was written: the record keeps reading "error".
		r.set(fleet.OutcomeUnknown, openingFailed)
	default:
		d.openingSettled(r, fleet.OutcomeUnknown, openingNoAnswer)
	}
}
