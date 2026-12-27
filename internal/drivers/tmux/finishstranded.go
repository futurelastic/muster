package tmux

import (
	"context"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The service finishes its own stranded delivery (#589).
//
// A delivery this driver could not confirm, or one the runtime queued and then
// handed back, leaves text in the composer that the driver's own memory proves
// is its own (the draft rule's proof (a), draftrule.go). Until #589 finishing it
// waited for the sender to send the same text again with resumeIfStranded, and
// the senders that matter keep no loop that outlives the send.
//
// This is that retry, made by the service. It is the same action and the same
// guards — it calls Send with ResumeIfStranded — and nothing else:
//
//   - it acts only when the session READS as holding its own stranded delivery:
//     waiting_input / unsent-input with strandedDelivery, the state the session
//     already publishes. A working session, a menu, a person's text of any
//     length, text the memory cannot prove: nothing is written;
//   - the text it sends is the one the memory recorded, so a person's draft
//     is never its input, and Send's own checks (the digest corroboration, the
//     landed check, the last look before Enter) judge it again;
//   - it finishes one delivery. It does not deliver anything new.

var _ driver.StrandFinisher = (*Driver)(nil)

// StrandedSessions lists the sessions this driver holds a delivery memory for.
func (d *Driver) StrandedSessions() []string { return d.strandedSessionIDs() }

// FinishStranded submits this driver's own proven stranded delivery in the
// session, when the session is idle and holds it.
func (d *Driver) FinishStranded(ctx context.Context, req fleet.Request, ref fleet.SessionRef, onWrite func()) (fleet.DeliveryReceipt, bool, error) {
	if !d.holdsDeliveryMemory(ref.ID) {
		return fleet.DeliveryReceipt{}, false, nil
	}
	ctx = driver.WithPassReason(ctx, driver.PassSend) // #730: finishing a delivery
	st, err := d.State(ctx, req, ref)
	if err != nil {
		return fleet.DeliveryReceipt{}, false, nil // a session that cannot be read has nothing to finish
	}
	if st.Status != fleet.StatusWaitingInput || st.WaitingOn != fleet.WaitingUnsentInput || !st.StrandedDelivery {
		return fleet.DeliveryReceipt{}, false, nil
	}

	text, ok := d.provenStrandedText(ctx, ref)
	if !ok {
		return fleet.DeliveryReceipt{}, false, nil
	}
	d.counters.incr(counterStrandFinishAttempted)
	receipt, err := d.Send(ctx, req, ref, text, driver.SendOptions{
		Submit: true, ResumeIfStranded: true, Route: fleet.RouteTerminal, OnWrite: onWrite,
	})
	if err != nil {
		return fleet.DeliveryReceipt{}, true, err
	}
	if receipt.Outcome == fleet.OutcomeQueued || receipt.Outcome == fleet.OutcomeSubmitted {
		d.counters.incr(counterStrandFinished)
	}
	return receipt, true, nil
}

// holdsDeliveryMemory is the cheap gate: a session with no live record and no
// tombstone has nothing this driver could prove, so it is not even read.
func (d *Driver) holdsDeliveryMemory(id string) bool {
	for _, s := range d.strandedSessionIDs() {
		if s == id {
			return true
		}
	}
	return false
}

// provenStrandedText reads the session's composer now and returns the text this
// driver's memory proves it holds.
func (d *Driver) provenStrandedText(ctx context.Context, ref fleet.SessionRef) (string, bool) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	rows, err := d.enumerateRowsOf(ctx, driver.PassSend, ref.ID)
	if err != nil {
		return "", false
	}
	for i := range rows {
		if rows[i].session != ref.ID || rows[i].dead {
			continue
		}
		sc, ok := d.captureForClassify(ctx, rows[i].paneID)
		if !ok {
			return "", false
		}
		pending, scan := composerText(sc)
		if scan != composerFound || pending == "" {
			return "", false
		}
		return d.ownStrandedText(ref.ID, rows[i].cwd, pending, sc)
	}
	return "", false
}
