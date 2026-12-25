package driver

import fleet "github.com/futurelastic/muster"

// A create's initial prompt is delivered after the create has answered, so what
// became of it is told to the service later (muster #751).

// PromptOutcomes is told what became of a create's initial prompt. The service's
// implementation completes the input-audit record the delivery id names.
type PromptOutcomes interface {
	// PromptSettled records outcome for the call whose Request.DeliveryID is
	// deliveryID. An empty or unknown id is ignored. It may run before the
	// create has answered, or long after. A driver calls it holding none of its
	// own locks.
	PromptSettled(deliveryID string, outcome fleet.Outcome)
}

// PromptOutcomeReporter is implemented by a driver that learns what became of a
// create's prompt after it has answered the create. The service hands it the
// store before the driver takes a call. A driver without it leaves the record
// with the outcome its answer carried.
type PromptOutcomeReporter interface {
	SetPromptOutcomes(PromptOutcomes)
}
