package acp

import (
	"context"
	"errors"
	"fmt"
	"slices"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/logtext"
)

// Switching a running session's model and effort level (ADR 805 § 1, muster
// #936). Both are settings of the protocol's own, set with
// session/set_config_option, and the agent's answer is the confirmation. An agent
// that is started again comes back on its own default (measured), so what was
// switched to is kept in the session's record and set again at every start
// (resume.go). A switch is not made under a running turn.
//
// It holds the session's turn at writing, so no prompt goes beside it, and the
// session's ending lock, so no start of the agent reads the record while the
// switch is between the agent's answer and the record's write.

// offeredSettings is what a switch needs of the settings a session offers: the ids of the
// two settings, and the effort levels its model takes. Effort is "" where the
// model takes none.
type offeredSettings struct {
	Model  string   `json:"model,omitempty"`
	Effort string   `json:"effort,omitempty"`
	Levels []string `json:"levels,omitempty"`
}

// modelID is the id of the model setting of a record of an earlier build, which
// kept none: the one the measured agent has.
const modelID = "model"

// effortSetting is the setting of a session that chooses how hard its model
// thinks.
func effortSetting(options []configOption) (configOption, bool) {
	i := slices.IndexFunc(options, func(o configOption) bool { return o.Category == "thought_level" })
	if i < 0 {
		return configOption{}, false
	}
	return options[i], true
}

func offeredBy(options []configOption) *offeredSettings {
	out := &offeredSettings{}
	if o, found := modelSetting(options); found {
		out.Model = o.ID
	}
	if o, found := effortSetting(options); found {
		out.Effort = o.ID
		out.Levels, _ = listed(o.Options, nil, 0)
	}
	return out
}

// switches is what a session of the runtime can be switched to, from the newest
// list of models, nil while there is none. A level is offered where any model
// takes it; the session's own model is judged at the switch.
func switches(m fleet.RuntimeModels) *fleet.SwitchSupport {
	var ids, levels []string
	for _, id := range m.IDs {
		if fleet.ValidListedSwitchValue(id) {
			ids = append(ids, id)
		}
		for _, level := range m.Efforts[id] {
			if fleet.ValidListedSwitchValue(level) && !slices.Contains(levels, level) {
				levels = append(levels, level)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	out := &fleet.SwitchSupport{Model: &fleet.SwitchValues{Values: ids}}
	if len(levels) > 0 {
		out.Effort = &fleet.SwitchValues{Values: levels}
	}
	return out
}

// SwitchesByData implements driver.DataSwitcher: a value is a field of a request
// to the agent, and nothing types it.
func (d *Driver) SwitchesByData() {}

// SwitchModel implements driver.Switcher.
func (d *Driver) SwitchModel(ctx context.Context, req fleet.Request, ref fleet.SessionRef, model string) (fleet.DeliveryReceipt, error) {
	sw := d.Capabilities().Switch
	if sw == nil || !sw.Model.Offers(model) {
		return fleet.DeliveryReceipt{}, d.notOffered("model", model)
	}
	return d.switching(ctx, req, ref, func(ctx context.Context, s *session, l *link, rec record) (fleet.DeliveryReceipt, error) {
		setting := modelID
		if rec.Offers != nil && rec.Offers.Model != "" {
			setting = rec.Offers.Model
		}
		options, err := setOption(ctx, l, rec.ID, nil, setting, model)
		if err != nil {
			return d.notSwitched("model", err), nil
		}
		if o, found := modelSetting(options); found && o.current() != "" && o.current() != model {
			return unknown("the agent answered and says it runs another model; switch again"), nil
		}
		// The level the session was switched to stays where the new model takes
		// it, and is set again: an agent may give a model its own. An answer
		// with no options says nothing of the levels, and the level stays.
		level, dropped := rec.Start.Effort, false
		if level != "" && len(options) > 0 {
			if set, err := chooseEffort(ctx, l, rec.ID, options, level, nil); err == nil {
				options = set
			} else {
				level, dropped = "", true
			}
		}
		receipt := fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted, Reason: "the agent answered that the model is set", EffortDropped: dropped}
		if dropped {
			receipt.Reason += "; the effort level the session had could not be set on it, and is no longer set"
		}
		return d.switched(s, rec, receipt, func(r *record) {
			start := *r.Start
			start.Model, start.Effort = model, level
			r.Start = &start
			if len(options) > 0 {
				r.Offers = offeredBy(options)
			}
		})
	})
}

// SwitchEffort implements driver.Switcher.
func (d *Driver) SwitchEffort(ctx context.Context, req fleet.Request, ref fleet.SessionRef, effort string) (fleet.DeliveryReceipt, error) {
	sw := d.Capabilities().Switch
	if sw == nil || !sw.Effort.Offers(effort) {
		return fleet.DeliveryReceipt{}, d.notOffered("effort", effort)
	}
	return d.switching(ctx, req, ref, func(ctx context.Context, s *session, l *link, rec record) (fleet.DeliveryReceipt, error) {
		switch {
		case rec.Offers == nil:
			return refused("an earlier build made the session and did not record its effort levels; switch its model once, then the effort. Nothing was changed"), nil
		case rec.Offers.Effort == "":
			return refused("the session's model takes no effort level. Nothing was changed"), nil
		case !slices.Contains(rec.Offers.Levels, effort):
			return refused("the session's model does not take the effort level %q; it takes %s. Nothing was changed",
				plain(effort, 120), plain(fmt.Sprint(rec.Offers.Levels), 200)), nil
		}
		options, err := setOption(ctx, l, rec.ID, nil, rec.Offers.Effort, effort)
		if err != nil {
			return d.notSwitched("effort level", err), nil
		}
		if o, found := effortSetting(options); found && o.current() != "" && o.current() != effort {
			return unknown("the agent answered and says it has another effort level; switch again"), nil
		}
		receipt := fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted, Reason: "the agent answered that the effort level is set"}
		return d.switched(s, rec, receipt, func(r *record) {
			start := *r.Start
			start.Effort = effort
			r.Start = &start
			if len(options) > 0 {
				r.Offers = offeredBy(options)
			}
		})
	})
}

func (d *Driver) notOffered(kind, value string) error {
	return &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonSwitchValueNotOffered, Machine: d.machine,
		Message: fmt.Sprintf("%q is not one of capabilities.switch.%s.values", plain(value, 120), kind)}
}

// notSwitched is the receipt of a setting the agent did not confirm. Its own
// words are not repeated.
func (d *Driver) notSwitched(what string, err error) fleet.DeliveryReceipt {
	var answered *rpcError
	if errors.As(err, &answered) {
		return refused("the agent refused the %s (error %d). Nothing was changed", what, answered.Code)
	}
	return unknown("the agent did not answer, so it is not known whether it took the " + what + "; the session's record is unchanged. Switch again")
}

// switching runs one switch on a session whose agent is up and idle, holding what
// keeps it so.
func (d *Driver) switching(ctx context.Context, req fleet.Request, ref fleet.SessionRef,
	do func(context.Context, *session, *link, record) (fleet.DeliveryReceipt, error)) (fleet.DeliveryReceipt, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.DeliveryReceipt{}, d.noSession(ref)
	}
	if want := req.Expect.StartedAt; want != nil && !s.record().StartedAt.Equal(*want) {
		return fleet.DeliveryReceipt{}, fmt.Errorf("%w: id %q holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, s.record().StartedAt.Format(timeInWords), want.Format(timeInWords))
	}
	// Looked at first, so that a switch that cannot be made now does not wait.
	if receipt, err := d.idle(s); receipt != nil || err != nil {
		return deref(receipt), err
	}
	wait, cancel := context.WithTimeout(ctx, d.limits.confirm)
	defer cancel()
	release, err := s.hold(wait)
	if err != nil {
		return fleet.DeliveryReceipt{}, notReady("an earlier message or interrupt of this session is still being written")
	}
	defer release()
	// Never waited for: an interrupt that holds the turn at writing may be waiting
	// for the start that holds this.
	if !s.ending.TryLock() {
		return fleet.DeliveryReceipt{}, notReady("the session's agent is being started or closed")
	}
	defer s.ending.Unlock()
	if receipt, err := d.idle(s); receipt != nil || err != nil {
		return deref(receipt), err
	}
	s.mu.Lock()
	l, rec := s.link, s.rec
	s.mu.Unlock()
	// The watcher drops a link that broke without asking for either of the two.
	if l == nil {
		return fleet.DeliveryReceipt{}, notReady("the session's agent is being reached")
	}
	if rec.Start == nil {
		return refused("an earlier build made the session and did not record what it was started with. Nothing was changed"), nil
	}
	if !d.enter() {
		return fleet.DeliveryReceipt{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	defer d.wg.Done()
	// A caller that leaves does not stop it: the agent may have taken the value,
	// and the record has to say so.
	call, done := context.WithTimeout(d.ctx, d.limits.settle)
	defer done()
	return do(call, s, l, rec)
}

// idle says why a session cannot be switched now: it cannot be written to, or a
// turn of it runs. Both are nil when it can.
func (d *Driver) idle(s *session) (*fleet.DeliveryReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, err := d.reached(s); r != nil || err != nil {
		return r, err
	}
	if s.view.Prompt != 0 || len(s.view.permissions()) > 0 {
		r := refused("a turn is running, and a switch is not made under it; nothing was changed. Switch after the turn, or interrupt it").Clearing()
		return &r, nil
	}
	return nil, nil
}

// switched writes down what the agent took, and confirms the switch for the run.
func (d *Driver) switched(s *session, rec record, receipt fleet.DeliveryReceipt, set func(*record)) (fleet.DeliveryReceipt, error) {
	err := d.change(s, false, set)
	if errors.Is(err, errClosed) {
		return fleet.DeliveryReceipt{}, d.noSession(d.refTo(rec))
	}
	if err != nil {
		d.logf("%s: a switch could not be written down: %s", d.runtime, logtext.Text(bareCause(err), logMax))
		return unknown("the agent took the value, but the session's record could not be written, so a start of the agent again would not set it. Switch again"), nil
	}
	started := rec.StartedAt
	receipt.SwitchedRun = &started
	return receipt, nil
}
