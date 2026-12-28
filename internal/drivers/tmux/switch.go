package tmux

import (
	"context"
	"fmt"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Switching a RUNNING session's model or effort level (driver.Switcher, muster
// #526).
//
// The runtime changes both through slash commands typed into the session
// (`/model <value>`, `/effort <value>`). `input` refuses any text starting with
// "/" unless the caller holds human-relay, and that stays true: these verbs do
// not relax it. They type exactly one command, composed here from a value that
// is (a) a plain token (fleet.ValidSwitchValue) and (b) a member of the set this
// driver advertises, and they hand the text to sendAllowing, whose exemption
// matches that exact string and nothing else.
//
// Nothing here answers a dialog or picker the runtime may open in response: if
// one appears the receipt says so and it is left for a person.
//
// What the runtime does with an unknown or ambiguous value is the runtime's
// business; the advertised set is the operator's (WithModels, WithEfforts) or,
// for models, the CLI's documented aliases.

// WithEfforts sets the effort levels this machine's operator lets a client
// switch a running session to. Empty (the default) advertises no effort switch.
// The composition root validates the values (cmd/muster) before they get here.
func WithEfforts(levels []string) Option {
	return func(d *Driver) { d.declaredEfforts = append([]string(nil), levels...) }
}

// switchSupport is what Capabilities().Switch declares: nil when this driver
// runs a program other than the CLI whose slash commands these are, otherwise
// the model set (the one Models reports) and, when the operator declared one,
// the effort set.
func (d *Driver) switchSupport() *fleet.SwitchSupport {
	if !d.buildsClaudeArgv {
		return nil
	}
	var out fleet.SwitchSupport
	if ms := d.Models(); ms.Source != fleet.ModelsNone {
		var ok []string
		for _, id := range ms.IDs {
			if fleet.ValidSwitchValue(id) {
				ok = append(ok, id)
			}
		}
		if len(ok) > 0 {
			out.Model = &fleet.SwitchValues{Values: ok}
		}
	}
	var efforts []string
	for _, e := range d.declaredEfforts {
		if fleet.ValidSwitchValue(e) {
			efforts = append(efforts, e)
		}
	}
	if len(efforts) > 0 {
		out.Effort = &fleet.SwitchValues{Values: efforts}
	}
	if out.Model == nil && out.Effort == nil {
		return nil
	}
	return &out
}

// startObserved is the start time of the session the last read of id saw, and
// whether one did. State records it, so a switch reads it right after.
func (d *Driver) startObserved(id string) (fleet.Timestamp, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	o, ok := d.observed[id]
	return o.created, ok && !o.created.IsZero()
}

// observedModel is the model the runtime's record names for a request made by
// THIS session (muster #611), or "". The record belongs to the conversation, so
// after a resume or a relaunch it still names the earlier session's model: only
// an entry dated after the second the session started in counts. The start time
// is a whole second, so an entry inside that second could be the earlier one's.
func observedModel(s fleet.Session) string {
	if s.StartedAt == nil || s.State.Usage == nil || s.State.Usage.Context == nil {
		return ""
	}
	c := s.State.Usage.Context
	if c.At.Before(s.StartedAt.Truncate(time.Second).Add(time.Second)) {
		return ""
	}
	return c.Model
}

// SwitchModel implements driver.Switcher.
func (d *Driver) SwitchModel(ctx context.Context, req fleet.Request, ref fleet.SessionRef, model string) (fleet.DeliveryReceipt, error) {
	return d.switchSetting(ctx, req, ref, "model", model)
}

// SwitchEffort implements driver.Switcher.
func (d *Driver) SwitchEffort(ctx context.Context, req fleet.Request, ref fleet.SessionRef, effort string) (fleet.DeliveryReceipt, error) {
	return d.switchSetting(ctx, req, ref, "effort", effort)
}

func (d *Driver) switchSetting(ctx context.Context, req fleet.Request, ref fleet.SessionRef, kind, value string) (fleet.DeliveryReceipt, error) {
	// Before anything else, and against this driver's own declaration rather than
	// the service's: the value becomes part of a command typed into a session.
	sup := d.switchSupport()
	var offered *fleet.SwitchValues
	if sup != nil {
		if kind == "model" {
			offered = sup.Model
		} else {
			offered = sup.Effort
		}
	}
	if offered == nil {
		return fleet.DeliveryReceipt{}, &fleet.Error{Kind: fleet.ErrorUnsupported, Reason: fleet.ReasonSwitchUnsupported,
			Message: "this runtime declares no way to switch a running session's " + kind}
	}
	if !fleet.ValidSwitchValue(value) || !offered.Offers(value) {
		return fleet.DeliveryReceipt{}, &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonSwitchValueNotOffered,
			Message: fmt.Sprintf("%q is not one of capabilities.switch.%s.values", value, kind)}
	}

	unlock := d.switchLocks.lock(ref.ID)
	defer unlock()
	ctx = driver.WithPassReason(ctx, driver.PassVerb) // #730

	refuse := func(format string, args ...any) (fleet.DeliveryReceipt, error) {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: fmt.Sprintf(format, args...)}, nil
	}
	st, err := d.State(ctx, req, ref)
	if err != nil {
		return fleet.DeliveryReceipt{}, err
	}
	// muster #611: the run the command is about to be typed into.
	started, known := d.startObserved(ref.ID)
	// The command is typed into the session, which only an idle one with no
	// prompt open can take.
	if st.Prompt != nil {
		return refuse("the session is waiting on a prompt; answer it first, nothing was typed")
	}
	// #622: quota_blocked is the account's fact, not evidence the composer
	// holds anything, so a session cut off by a usage limit is as ready for a
	// typed command as an idle one. The prompt guard above still wins.
	if st.Status != fleet.StatusIdle && st.Status != fleet.StatusQuotaBlocked {
		return refuse("the session is %s, not idle; the switch is a command typed into it, nothing was typed", st.Status)
	}

	text := "/" + kind + " " + value
	typed := d.aboutToType(ctx, ref, kind, value)
	receipt, err := d.sendAllowing(ctx, req, ref, text, driver.SendOptions{Submit: true, Route: fleet.RouteTerminal}, text)
	if receipt.Outcome == fleet.OutcomeRefused {
		return receipt, err
	}
	if isUnanswered(err) {
		// muster #828: nothing is read back from a multiplexer that does not
		// answer. The command may still land, so it is kept as typed.
		receipt = fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown, Reason: err.Error()}
		if known {
			typed.StartedAt = started
			receipt.TypedSwitch = &typed
		}
		return receipt, nil
	}

	// The runtime may answer with a picker rather than apply the value. It is not
	// answered here, and what it shows is not echoed.
	after, stateErr := d.State(ctx, req, ref)
	// muster #611: a session that was replaced under the same name while the
	// command ran confirms nothing.
	if now, ok := d.startObserved(ref.ID); !known || !ok || !now.Equal(started) {
		return receipt, err
	}
	// muster #775: the command may have landed, whatever the send reports. The
	// service keeps it until the runtime's record answers.
	typed.StartedAt = started
	receipt.TypedSwitch = &typed
	if err != nil {
		return receipt, err
	}
	if stateErr == nil && after.Prompt != nil {
		receipt.Outcome = fleet.OutcomeUnknown
		receipt.Reason = "the session is showing a prompt after the command was typed; the " + kind +
			" is not confirmed and the prompt was left for a person. It is recorded if the runtime's " +
			"own record later says it was applied"
		return receipt, nil
	}

	// Only the runtime's own answer in its record counts: the command entry is
	// written for a declined one too.
	switch verdict, _ := d.SettleSwitch(ctx, typed, "", ""); verdict {
	case driver.SwitchApplied:
		// The service records the value, against the run it was typed into.
		receipt.SwitchedRun = &started
	case driver.SwitchNotApplied:
		receipt.TypedSwitch = nil
		receipt.Outcome = fleet.OutcomeUnknown
		receipt.Reason = "the runtime took the command and did not answer that it set the " + kind +
			"; it is not recorded"
	}
	return receipt, nil
}

var _ driver.Switcher = (*Driver)(nil)
