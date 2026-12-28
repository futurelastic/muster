package service

import (
	"log"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/humanproof"
)

// The create side of the input audit — muster #743.
//
// A create's initial prompt is audited exactly as an input is (#330): what this
// machine accepted, who authenticated, whether the call was a person's own turn,
// and a hash of the text. An input has a session id and no key; a create has no
// session id yet and an Idempotency-Key the caller must supply. That key is both
// what a create's human proof is bound to (its target) and what makes a create
// replayable.
//
// # The rule
//
// A record may say "proof" only if the proof was judged for the text its own
// call handed to the driver. Once a record has a session id, that id never
// changes. Text that was handed over has a record.
//
// # One path for every create
//
// The claim, before the driver is asked: judge this call's proof and write this
// call's own pending record, synced, so a crash in the driver still leaves the
// delivery accounted for. The first create for a key takes the key's id
// (createRecordID); any later one takes a fresh id.
//
// The settle, after the driver answers, touches this call's record and no other.
// A replay handed nothing over, so the record is dropped; anything else gets the
// outcome, and the session if one was made.
//
// So a create that failed or timed out after it may have delivered keeps a
// record with no session id, unless a later replay names that very call as the
// one whose prompt the session was handed (Session.DeliveredBy, muster #751). A
// replay alone says which session the key has, not which call's text reached it:
// completing an earlier record from that has recorded sessions as proven that a
// create without a proof delivered. A missing session id is the better error.
//
// # What became of the prompt
//
// A create answers before its prompt is delivered. The record takes the answer's
// outcome, and the driver reports the real one under the record's id when it
// settles (PromptSettled), before or after the answer.
//
// # A create relayed to a peer
//
// Both machines claim and settle their own record. The entry machine gives the
// owner its record's id and the owner's answer says whether the call was a
// replay and, if so, whose delivery the session has, in the entry machine's own
// ids.
//
// # What delivery goes by
//
// The same finding decides whether the driver may type the prompt as the
// person's own turn, which is what lets a prompt begin with "/" (muster #951).
// It has to be known before the driver is asked, so the claim answers it
// (createClaim.humanRelay): what this call's record holds, or, for the exact
// retry below, what it will hold if the retry delivers. Delivery and record can
// then never disagree.
//
// # A person's own retry
//
// A create that failed before delivering has spent its proof, so the verifier
// answers its exact retry "replayed". The retry takes the key's first decision
// in place of that answer, and only when all of this holds: it carries the same
// proof header and text, the key has not been seen to have a session since the
// first create (openCreate, in memory, so never across a restart), and the retry
// itself delivers with no earlier delivery seen. A replay stops later claims
// from being offered the decision, but does not take it from a retry already in
// the driver: that one may be the very call whose delivery was replayed. It
// cannot lend a proof: nobody without the exact header gets the decision, a call
// that hands nothing over keeps none of it, and an expired header is answered
// "expired", not "replayed". Until the driver answers, the record reads as the
// verifier judged it.

// createClaim is what claimCreate wrote for a create, before the driver was
// asked to do anything.
type createClaim struct {
	id    string // this call's own pending record
	keyID string // createRecordID(machine, key)
	// open is the key's openCreate entry as this claim found or made it (nil
	// when there was none). It outlives the map entry.
	open *openCreate
	// first is set for an exact repeat whose proof was answered "replayed": what
	// its record becomes if the call turns out to deliver.
	first *InputRecord
	// humanRelay is the finding this call's delivery goes by (muster #951):
	// the grant or proof that makes the prompt the person's own turn.
	humanRelay bool
}

// openCreate is what is remembered of a key's first create while its decision
// may still be taken by an exact repeat.
type openCreate struct {
	header string // hash of the proof header the first create carried
	// delivered is set once a claim holding this entry is seen to deliver.
	delivered bool
}

// createRecord assembles a create's record from the facts this machine knows,
// then folds in the proof decision. A valid proof makes the prompt the person's
// own turn whatever the client holds — the same override an input gets — so a
// create is not the one hole a relay grant or a proof falls through.
func createRecord(base InputRecord, p proofDecision) InputRecord {
	if p.Valid {
		base.HumanRelay = true
	}
	return base.withProof(p)
}

// decisionFromRecord recovers the proof decision already stored on a record, so
// a retry of the same create reuses it instead of judging a single-use proof a
// second time. The second Verify would refuse the spent id and record a valid
// turn as refused.
func decisionFromRecord(r InputRecord) proofDecision {
	switch {
	case r.Via == inputViaProof:
		return proofDecision{Valid: true, Claims: humanproof.Claims{Person: r.Person, Iss: r.Issuer}}
	case r.ProofRefused != "":
		return proofDecision{Refused: r.ProofRefused}
	}
	return proofDecision{}
}

// claimCreate judges this call's proof and writes its pending record, before the
// driver is asked to do anything.
func (a *inputAuditStore) claimCreate(machine fleet.MachineId, key, hash, headerHash string, at time.Time, base InputRecord, judge func() proofDecision) createClaim {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if at.IsZero() {
		at = now
	}
	c := createClaim{keyID: createRecordID(machine, key)}
	c.id = c.keyID
	prev, known := a.byID[c.keyID]
	if known {
		c.id = a.nextIDLocked()
	}
	stamp := func(d proofDecision) InputRecord {
		rec := createRecord(base, d)
		rec.ID, rec.At, rec.Outcome = c.id, at.UTC(), inputOutcomePending
		return rec
	}

	d := judge()
	c.open = a.openCreate[c.keyID]
	if c.open != nil && c.open.header == headerHash && prev.SHA256 == hash && d.Refused == humanproof.CodeReplayed {
		first := stamp(decisionFromRecord(*prev))
		c.first = &first
	}
	if !known {
		c.open = &openCreate{header: headerHash}
		a.openCreate[c.keyID] = c.open
	}
	rec := stamp(d)
	a.adoptLocked(rec)
	a.appendLocked(rec, true, now)
	a.pruneLocked(now)
	c.humanRelay = rec.HumanRelay
	if c.first != nil && !c.open.delivered {
		c.humanRelay = c.first.HumanRelay
	}
	return c
}

// settleCreate finishes a claim once the driver has answered. replayed means the
// driver handed nothing over.
//
// The driver may already have reported the prompt's outcome (PromptSettled), or
// a replay may already have linked the record (linkDelivery): neither is
// overwritten. outcome is what the answer knew, so it is taken only while the
// record still reads pending, and an answer without a session never removes one.
func (a *inputAuditStore) settleCreate(c createClaim, session, outcome string, replayed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if replayed || session != "" {
		// The key has a session now: its first decision is offered no more.
		delete(a.openCreate, c.keyID)
	}
	if replayed {
		a.forgetLocked(c.id)
		return
	}
	r, ok := a.byID[c.id]
	if !ok {
		return // pruned or capped while in flight; nothing to complete
	}
	if session != "" && c.open != nil {
		if c.first != nil && !c.open.delivered {
			lent := *c.first
			lent.Session, lent.Outcome = r.Session, r.Outcome
			*r = lent
		}
		c.open.delivered = true
	}
	if r.Session == "" {
		r.Session = session
	}
	if r.Outcome == inputOutcomePending {
		r.Outcome = outcome
	}
	a.appendLocked(*r, false, a.now())
}

// PromptSettled implements driver.PromptOutcomes (muster #751): what became of a
// create's prompt replaces what the record read while nobody knew. It never
// touches the session.
func (a *inputAuditStore) PromptSettled(deliveryID string, outcome fleet.Outcome) {
	if deliveryID == "" || outcome == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.byID[deliveryID]
	if !ok || !outcomeOpen(r.Outcome) {
		return
	}
	r.Outcome = string(outcome)
	a.appendLocked(*r, false, a.now())
}

// outcomeOpen reports whether a create record's outcome still says that what
// became of the prompt is not known.
func outcomeOpen(outcome string) bool {
	switch outcome {
	case inputOutcomePending, inputOutcomeError, inputOutcomeUnknown:
		return true
	}
	return false
}

// linkDelivery gives the record of the call that delivered a create's prompt the
// session a later replay answered with (muster #751). by is the delivery id the
// driver named; own is the replaying call's claim, "" when it made none.
//
// The record holds the proof judged for its own call's text, and the driver says
// that call's text is what the session was given, so the rule at the head of
// this file holds. Nothing is matched by name or text, a session already there
// is never changed, and a prompt already known to be refused, by the record or
// by the replay, links nothing.
func (a *inputAuditStore) linkDelivery(by, own string, machine fleet.MachineId, session string, prompt *fleet.PromptDelivery) {
	if by == "" || by == own || session == "" {
		return
	}
	said := ""
	if prompt != nil && prompt.Outcome != nil {
		said = string(*prompt.Outcome)
	}
	if said == string(fleet.OutcomeRefused) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.byID[by]
	if !ok || r.Machine != machine || r.Session != "" || r.Outcome == string(fleet.OutcomeRefused) {
		return
	}
	r.Session = session
	if said != "" && outcomeOpen(r.Outcome) {
		r.Outcome = said
	}
	a.appendLocked(*r, false, a.now())
}

// relayedDelivery is the delivery id peer gave the record id of this machine's
// log, "" unless that record names session and came from that peer. Two peers'
// records can share a local id (createRecordID), so the peer is checked.
func (a *inputAuditStore) relayedDelivery(id, peer, session string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.byID[id]
	if !ok || session == "" || r.Session != session {
		return ""
	}
	theirs, ok := strings.CutPrefix(r.RelayedID, peer+"/")
	if !ok {
		return ""
	}
	return theirs
}

// settleUnmarked finishes the claim of a create relayed to a peer that does not
// say whether it was a replay (built before muster #751). The record takes the
// session only when it is the key's first record here; a repeat of a key whose
// first record has a session adds nothing, as before; and any other repeat keeps
// its record without a session. It reads the log, not openCreate, so the answer
// is the same after a restart.
func (a *inputAuditStore) settleUnmarked(c createClaim, session, outcome string) {
	switch {
	case c.id == c.keyID:
		a.settleCreate(c, session, outcome, false)
	case a.recordHasSession(c.keyID):
		a.settleCreate(c, session, outcome, true)
	default:
		a.settleCreate(c, "", inputOutcomeUnknown, false)
	}
}

func (a *inputAuditStore) recordHasSession(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.byID[id]
	return ok && r.Session != ""
}

// dropClaim removes the record of a call that asked the runtime for nothing and
// so says nothing about the key: a repeat that could not settle an earlier call
// (muster #757). The key's first decision stays on offer, because the key may
// still have no session.
//
// A claim holding the key's first record also holds that decision: a first call
// that was overtaken and only waited. Its record stays, settled as an error.
func (a *inputAuditStore) dropClaim(c createClaim) {
	if c.id == c.keyID {
		a.settleCreate(c, "", inputOutcomeError, false)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.forgetLocked(c.id)
}

// refuseClaim removes the record of a call refused because its key was first
// used with another body (muster #758): nothing was handed over, so there is
// nothing to account for. Unlike a replay it says nothing about the key's
// session, so the first create's decision stays on offer to its exact retry;
// only an entry this very claim opened goes with it.
func (a *inputAuditStore) refuseClaim(c createClaim) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c.id == c.keyID && a.openCreate[c.keyID] == c.open {
		delete(a.openCreate, c.keyID)
	}
	a.forgetLocked(c.id)
}

// nextIDLocked mints a fresh record id, the same shape begin() uses for an
// input's records, so a later create for a key never collides with the key's own
// record.
func (a *inputAuditStore) nextIDLocked() string {
	a.seq++
	return a.epoch + "-" + strconv.FormatInt(a.seq, 10)
}

// forgetLocked removes a create's record when nothing was handed over under it.
// A log on disk gets a drop line, so a restart does not adopt the record again.
// The line is not synced, as no line that settles a call is: a machine that dies
// before the next synced append reads the record back as unknown, with no
// session, which is how a create that died in the driver reads.
func (a *inputAuditStore) forgetLocked(id string) {
	if !a.removeLocked(id) || a.dir == "" {
		return
	}
	err := a.writeLocked(inputAuditLine{Drop: id}, false)
	if err == nil {
		return
	}
	// The record should not come back: with no drop line, rewrite the file
	// without it. While the log stays closed that waits like a compaction
	// (#782), and after close there is no rewrite at all. The record is gone
	// from reads either way. Its pending line stays in the file until a later
	// rewrite leaves it out; if none happens before the process ends, the next
	// start reads it as unknown with no session.
	ran, rerr := a.rewriteUnlessHeldLocked(a.now())
	switch {
	case !ran:
		log.Printf("input audit: a replayed create record %s is still in the log: %v", id, err)
	case rerr != nil:
		log.Printf("input audit: could not drop a replayed create record %s: %v; %v", id, err, rerr)
	}
}
