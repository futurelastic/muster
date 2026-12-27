package codex

import (
	"context"
	"errors"
	"slices"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/logtext"
)

// Switching a session's model or effort (ADR 901 § 3). Both are named with every new turn
// from the session's record, so a switch changes the record, and the next turn carries
// it: also one after a restart, or on another server. The running turn is left as it is.

// switches is what a session can be switched to, from the newest list of models, nil while
// there is none.
func switches(m fleet.RuntimeModels) *fleet.SwitchSupport {
	if len(m.IDs) == 0 {
		return nil
	}
	efforts := []string{}
	for _, id := range m.IDs {
		for _, e := range m.Efforts[id] {
			if !slices.Contains(efforts, e) {
				efforts = append(efforts, e)
			}
		}
	}
	out := &fleet.SwitchSupport{Model: &fleet.SwitchValues{Values: slices.Clone(m.IDs)}}
	if len(efforts) > 0 {
		out.Effort = &fleet.SwitchValues{Values: efforts}
	}
	return out
}

// SwitchModel implements driver.Switcher.
func (d *Driver) SwitchModel(_ context.Context, _ fleet.Request, ref fleet.SessionRef, model string) (fleet.DeliveryReceipt, error) {
	return d.switchTo(ref, func(r *startRecord) { r.Model = model })
}

// SwitchEffort implements driver.Switcher.
func (d *Driver) SwitchEffort(_ context.Context, _ fleet.Request, ref fleet.SessionRef, effort string) (fleet.DeliveryReceipt, error) {
	return d.switchTo(ref, func(r *startRecord) { r.Effort = effort })
}

func (d *Driver) switchTo(ref fleet.SessionRef, set func(*startRecord)) (fleet.DeliveryReceipt, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.DeliveryReceipt{}, d.noSession(ref)
	}
	// Two at once are judged one after the other, and against each other's value.
	s.switching.Lock()
	defer s.switching.Unlock()
	s.mu.Lock()
	dead := s.down && s.state.Status == fleet.StatusDead
	s.mu.Unlock()
	rec := s.record()
	switch {
	case dead:
		return refusal("the session's Codex server has ended and cannot be started again"), nil
	case rec.Start == nil:
		return refusal("an earlier build made the session and did not record what it was started with"), nil
	}
	next := *rec.Start
	set(&next)
	if why := fits(d.Models(), next.Model, next.Effort); why != "" {
		return refusal("%s. Nothing was changed", why), nil
	}
	err := d.change(s, false, func(r *record) {
		start := *r.Start // what else of it has changed meanwhile is kept
		set(&start)
		start.SwitchedAt = s.view.newest()
		r.Start = &start
	})
	if errors.Is(err, errClosed) {
		return fleet.DeliveryReceipt{}, d.noSession(ref)
	}
	if err != nil {
		d.logf("codex: a switch could not be written down: %s", logtext.Text(bareCause(err), logMax))
		return fleet.DeliveryReceipt{}, d.fail(fleet.ErrorUnreachable, true, "the session's record could not be written, and nothing was changed")
	}
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued, Reason: "it goes with the session's next turn; a turn that runs now ends as it began"}, nil
}

// fits says why a model and an effort do not go together, "" if they do. "" for a model is
// the server's own choice.
func fits(m fleet.RuntimeModels, model, effort string) string {
	if model != "" && !slices.Contains(m.IDs, model) {
		return "the codex runtime does not list the model " + quoted(model)
	}
	if effort == "" {
		return ""
	}
	of := model
	if of == "" {
		if m.Default == nil {
			return "Codex names no default model, so an effort needs a model beside it: switch the model first"
		}
		of = *m.Default
	}
	if known := m.Efforts[of]; !slices.Contains(known, effort) {
		return "the model " + quoted(of) + " does not take the effort " + quoted(effort) + "; it takes " + strings.Join(known, ", ")
	}
	return ""
}

// newest names the newest turn there was, and is never "".
func (v *view) newest() string {
	if v.Turn != "" {
		return "after " + v.Turn
	}
	return v.lastID()
}
