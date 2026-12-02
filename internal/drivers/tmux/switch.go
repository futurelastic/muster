package tmux

import (
	"context"
	"fmt"
	"strings"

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

// switchedSettings is what a session was last confirmed switched to.
type switchedSettings struct {
	model, effort string
}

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

// switchedFor reports the model and effort a switch of this driver last
// confirmed for a session; empty means none did.
func (d *Driver) switchedFor(id string) (model, effort string) {
	d.switchMu.Lock()
	defer d.switchMu.Unlock()
	s := d.switched[id]
	return s.model, s.effort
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

	refuse := func(format string, args ...any) (fleet.DeliveryReceipt, error) {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: fmt.Sprintf(format, args...)}, nil
	}
	st, err := d.State(ctx, req, ref)
	if err != nil {
		return fleet.DeliveryReceipt{}, err
	}
	// The command is typed into the session, which only an idle one with no
	// prompt open can take.
	if st.Prompt != nil {
		return refuse("the session is waiting on a prompt; answer it first, nothing was typed")
	}
	if st.Status != fleet.StatusIdle {
		return refuse("the session is %s, not idle; the switch is a command typed into it, nothing was typed", st.Status)
	}

	text := "/" + kind + " " + value
	receipt, err := d.sendAllowing(ctx, req, ref, text, driver.SendOptions{Submit: true, Route: fleet.RouteTerminal}, text)
	if err != nil {
		return receipt, err
	}
	// Only a command the runtime's own transcript recorded counts as applied. A
	// handed-over but unrecorded one is reported as the driver saw it and not
	// remembered. (This driver reports a confirmed slash command as queued, so the
	// evidence, not the outcome name, is what says it was confirmed.)
	if (receipt.Outcome != fleet.OutcomeQueued && receipt.Outcome != fleet.OutcomeSubmitted) ||
		!strings.Contains(receipt.Reason, transcriptRecordedText) {
		return receipt, nil
	}

	// The runtime may answer with a picker rather than apply the value. It is not
	// answered here, and what it shows is not echoed.
	after, err := d.State(ctx, req, ref)
	if err == nil && after.Prompt != nil {
		receipt.Outcome = fleet.OutcomeUnknown
		receipt.Reason = "the runtime took the command but is showing a prompt; the " + kind +
			" is not confirmed and the prompt was left for a person"
		return receipt, nil
	}

	d.switchMu.Lock()
	if d.switched == nil {
		d.switched = map[string]switchedSettings{}
	}
	cur := d.switched[ref.ID]
	if kind == "model" {
		cur.model = value
	} else {
		cur.effort = value
	}
	d.switched[ref.ID] = cur
	d.switchMu.Unlock()
	return receipt, nil
}

var _ driver.Switcher = (*Driver)(nil)
