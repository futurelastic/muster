package service

import (
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/state"
)

// What a session sent — muster #739. See
// docs/adr/739-what-a-session-sent-is-read-under-the-record-grant.md for the
// decisions; this file is the store and what a send, a hold and a reply write in
// it. The routes are in sentapi.go.
//
// # One entry per attempt
//
// The machine of the SENDING session keeps one entry for every send that session
// made with its own credential, replies included. It is written before the driver
// is asked and settled when the outcome is known, under the send's input-audit
// id. A held message changes again when its hold ends: here when this machine
// kept it, and by a report from the peer when the peer did.

// sentStateName is this store's document in the state directory.
const sentStateName = "sent"

const (
	// sentRetention matches the request record's, so a late answer finds its
	// message.
	sentRetention = requestRetention
	// sentPerSession and sentTotal bound the entries; the oldest go first.
	sentPerSession = 200
	sentTotal      = 2000
	// sentTextTotal bounds the text all entries hold together. The oldest texts
	// go first, and their entries stay. One message keeps at most
	// driver.StopAnswerCap bytes.
	sentTextTotal = 1 << 20
	// maxSentReason bounds a reason as it is kept: it can be a peer's text.
	maxSentReason = 512
)

// sentRecord is one entry as it is kept.
type sentRecord struct {
	ID string `json:"id"`
	// Handle names the sending session's credential record, so a later session
	// under the same name never reads these. Only a paced relaunch changes it
	// (muster #978).
	Handle string    `json:"handle"`
	At     time.Time `json:"at"`

	Machine fleet.MachineId `json:"machine"`
	Session string          `json:"session,omitempty"`
	Name    string          `json:"name,omitempty"`

	Text        string `json:"text,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
	TextDropped bool   `json:"textDropped,omitempty"`
	Bytes       int    `json:"bytes"`

	Outcome   fleet.SentOutcome `json:"outcome"`
	Receipt   fleet.Outcome     `json:"receipt,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	HoldID    string            `json:"holdId,omitempty"`
	SettledAt *time.Time        `json:"settledAt,omitempty"`
	NoUpdate  string            `json:"noUpdate,omitempty"`

	Request string            `json:"request,omitempty"`
	Answers *fleet.RequestRef `json:"answersRequest,omitempty"`

	ReplyState fleet.SentReplyState `json:"replyState,omitempty"`
	StopReason string               `json:"stopReason,omitempty"`
	Answer     *fleet.SentAnswer    `json:"answer,omitempty"`
}

// sentUpdate is what became of a send.
type sentUpdate struct {
	outcome  fleet.SentOutcome
	receipt  fleet.Outcome
	reason   string
	holdID   string
	noUpdate string
	// session and name replace the target's when the machine that owns it said.
	session, name string
	// noRequest says no reply number was given, so no answer is expected.
	noRequest bool
}

type sentDoc struct {
	Messages []*sentRecord `json:"messages"`
}

type sentStore struct {
	mu sync.Mutex
	st *state.Store
	// recs is in creation order, oldest first.
	recs []*sentRecord
	now  func() time.Time
}

func newSentStore() *sentStore {
	return &sentStore{now: time.Now}
}

func (ss *sentStore) load(st *state.Store) error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.st = st
	var doc sentDoc
	found, err := st.Load(sentStateName, &doc)
	if err != nil || !found {
		return err
	}
	for _, r := range doc.Messages {
		if r != nil && r.ID != "" && r.Handle != "" {
			ss.recs = append(ss.recs, r)
		}
	}
	ss.expireLocked()
	return nil
}

// writeLocked writes the document.
func (ss *sentStore) writeLocked() error {
	if ss.st == nil {
		return nil
	}
	return ss.st.Save(sentStateName, sentDoc{Messages: ss.recs})
}

// saveLocked writes the document. A failure is logged: it must not fail the send
// that made the entry.
func (ss *sentStore) saveLocked() {
	if err := ss.writeLocked(); err != nil {
		log.Printf("sent: could not persist: %v", err)
	}
}

func (ss *sentStore) expireLocked() {
	cutoff := ss.now().Add(-sentRetention)
	ss.recs = slices.DeleteFunc(ss.recs, func(r *sentRecord) bool { return r.At.Before(cutoff) })
}

// boundLocked applies the count and text limits, oldest first.
func (ss *sentStore) boundLocked(handle string) {
	held, text := 0, 0
	for _, r := range ss.recs {
		if r.Handle == handle {
			held++
		}
		text += len(r.Text)
	}
	if over := held - sentPerSession; over > 0 {
		ss.recs = slices.DeleteFunc(ss.recs, func(r *sentRecord) bool {
			if over <= 0 || r.Handle != handle {
				return false
			}
			over, text = over-1, text-len(r.Text)
			return true
		})
	}
	if over := len(ss.recs) - sentTotal; over > 0 {
		for _, r := range ss.recs[:over] {
			text -= len(r.Text)
		}
		ss.recs = slices.Delete(ss.recs, 0, over)
	}
	for _, r := range ss.recs {
		if text <= sentTextTotal {
			break
		}
		if r.Text != "" {
			text -= len(r.Text)
			r.Text, r.Truncated, r.TextDropped = "", false, true
		}
	}
}

// begin records a send that is about to be made. text is empty when this machine
// keeps none.
func (ss *sentStore) begin(r sentRecord, text string, keepText bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	r.At, r.Outcome, r.Bytes = ss.now().UTC(), fleet.SentSending, len(text)
	if kept := driver.NewStopAnswer(text); kept != nil && keepText {
		r.Text, r.Truncated = kept.Text, kept.Truncated
	} else {
		r.TextDropped = true
	}
	if r.Request != "" {
		r.ReplyState = fleet.SentWaiting
	}
	ss.expireLocked()
	ss.recs = append(ss.recs, &r)
	ss.boundLocked(r.Handle)
	ss.saveLocked()
}

func (ss *sentStore) byIDLocked(id string) *sentRecord {
	for i := len(ss.recs) - 1; i >= 0; i-- {
		if ss.recs[i].ID == id {
			return ss.recs[i]
		}
	}
	return nil
}

// drop removes the entry of a call that turned out to be a repeat of a message
// already held: the first entry stands.
func (ss *sentStore) drop(id string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	n := len(ss.recs)
	ss.recs = slices.DeleteFunc(ss.recs, func(r *sentRecord) bool { return r.ID == id })
	if len(ss.recs) != n {
		ss.saveLocked()
	}
}

// outcomeReplaces says whether next may replace have. The call that sent, the
// release of its hold and a peer's report can arrive in any order, and each must
// leave the same result: a message once delivered stays delivered, an ending
// is not undone by the call that made the hold, and "held" only ever follows
// "sending".
func outcomeReplaces(have, next fleet.SentOutcome) bool {
	switch next {
	case fleet.SentDelivered:
		return true
	case fleet.SentRefused, fleet.SentUndelivered:
		return have == fleet.SentSending || have == fleet.SentHeld || have == fleet.SentUnconfirmed
	case fleet.SentUnconfirmed:
		return have == fleet.SentSending || have == fleet.SentHeld
	case fleet.SentHeld:
		return have == fleet.SentSending
	}
	return false
}

func (ss *sentStore) applyLocked(r *sentRecord, u sentUpdate) {
	if u.session != "" {
		r.Session, r.Name = u.session, u.name
	}
	if u.noRequest && r.ReplyState == fleet.SentWaiting {
		r.Request, r.ReplyState = "", ""
	}
	if u.holdID != "" {
		r.HoldID = u.holdID
	}
	if !outcomeReplaces(r.Outcome, u.outcome) {
		return
	}
	now := ss.now().UTC()
	r.Outcome, r.Receipt, r.Reason, r.NoUpdate, r.SettledAt = u.outcome, u.receipt,
		logtext.Clip(u.reason, maxSentReason), u.noUpdate, &now
}

// settle records what became of the send id. An id with no entry is nothing to
// do: most sends are not a session's.
func (ss *sentStore) settle(id string, u sentUpdate) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if r := ss.byIDLocked(id); r != nil {
		ss.applyLocked(r, u)
		ss.saveLocked()
	}
}

// report records what a peer says became of a message it held: the entry it
// names, and any other to that peer that was answered with the same hold (a
// retry after a lost answer). from is empty where no principal table names the
// caller. It reports whether any entry took it.
func (ss *sentStore) report(message string, from fleet.MachineId, u sentUpdate) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	peer := from
	if peer == "" {
		if r := ss.byIDLocked(message); r != nil {
			peer = r.Machine
		}
	}
	found := false
	for _, r := range ss.recs {
		if r.Machine != peer || (r.ID != message && (u.holdID == "" || r.HoldID != u.holdID)) {
			continue
		}
		ss.applyLocked(r, u)
		found = true
	}
	if found {
		ss.saveLocked()
	}
	return found
}

// closeInterrupted ends the sends that were under way when the last process
// stopped. Call it after the open holds have been settled as held.
func (ss *sentStore) closeInterrupted() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	changed := false
	for _, r := range ss.recs {
		if r.Outcome == fleet.SentSending {
			ss.applyLocked(r, sentUpdate{outcome: fleet.SentUnconfirmed,
				reason: "the service stopped while this message was being sent"})
			changed = true
		}
	}
	if changed {
		ss.saveLocked()
	}
}

// answered records the reply that reached the sender of request. The first one
// stays.
func (ss *sentStore) answered(request string, answer fleet.SentAnswer) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	answer.At = ss.now().UTC()
	changed := false
	for _, r := range ss.recs {
		if r.Request == request && r.ReplyState != fleet.SentAnswered {
			a := answer
			r.ReplyState, r.StopReason, r.Answer, changed = fleet.SentAnswered, "", &a, true
		}
	}
	if changed {
		ss.saveLocked()
	}
}

// stopped records that the receiver of request stopped for good.
func (ss *sentStore) stopped(request, reason string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	changed := false
	for _, r := range ss.recs {
		if r.Request == request && r.ReplyState == fleet.SentWaiting {
			r.ReplyState, r.StopReason, changed = fleet.SentStopped, reason, true
		}
	}
	if changed {
		ss.saveLocked()
	}
}

// names reports whether any entry is the session handle's.
func (ss *sentStore) names(handle string) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.expireLocked()
	return handle != "" && slices.ContainsFunc(ss.recs, func(r *sentRecord) bool { return r.Handle == handle })
}

// move gives the entries of the session from to the session to (muster #978), by
// the rule of requestStore.move: only a paced relaunch calls it, for a session it
// closed itself and the one it has shown to hold the same conversation. Each
// entry keeps its place, so the merged list stays in creation order, and the
// per-session limit then drops its oldest. Nothing changes when the write fails.
// With nothing under from it writes nothing, so a repeat is safe.
func (ss *sentStore) move(from, to string) error {
	if from == "" || to == "" || from == to {
		return nil
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.expireLocked()
	before := slices.Clone(ss.recs)
	moved := false
	for i, r := range ss.recs {
		if r.Handle != from {
			continue
		}
		next := *r
		next.Handle = to
		ss.recs[i], moved = &next, true
	}
	if !moved {
		return nil
	}
	ss.boundLocked(to)
	if err := ss.writeLocked(); err != nil {
		ss.recs = before
		return err
	}
	return nil
}

// page is the newest limit messages of one session, oldest first.
func (ss *sentStore) page(handle string, limit int) fleet.SentPage {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.expireLocked()
	page := fleet.SentPage{Messages: []fleet.SentMessage{}}
	for i := len(ss.recs) - 1; i >= 0 && handle != ""; i-- {
		r := ss.recs[i]
		if r.Handle != handle {
			continue
		}
		if len(page.Messages) == limit {
			page.Truncated = true
			break
		}
		page.Messages = append(page.Messages, r.wire())
	}
	slices.Reverse(page.Messages)
	return page
}

func (r *sentRecord) wire() fleet.SentMessage {
	m := fleet.SentMessage{
		ID: r.ID, At: r.At,
		Target: fleet.SentTarget{Machine: r.Machine, ID: r.Session, Name: r.Name},
		Text:   r.Text, Truncated: r.Truncated, TextDropped: r.TextDropped, Bytes: r.Bytes,
		Outcome: r.Outcome, Receipt: r.Receipt, Reason: r.Reason, HoldID: r.HoldID,
		NoUpdate: r.NoUpdate, Request: r.Request,
	}
	if r.SettledAt != nil {
		at := *r.SettledAt
		m.SettledAt = &at
	}
	if r.Answers != nil {
		ref := *r.Answers
		m.AnswersRequest = &ref
	}
	// A message that never arrived expects no answer, unless one came anyway.
	lost := r.Outcome == fleet.SentRefused || r.Outcome == fleet.SentUndelivered
	if r.ReplyState != "" && !(lost && r.ReplyState == fleet.SentWaiting) {
		m.Reply = &fleet.SentReply{State: r.ReplyState, StopReason: r.StopReason}
		if r.Answer != nil {
			a := *r.Answer
			m.Reply.Answer = &a
		}
	}
	return m
}

// sentOutcomeOf reads a delivery receipt's outcome.
func sentOutcomeOf(o fleet.Outcome) fleet.SentOutcome {
	switch {
	case o == fleet.OutcomeDeferred:
		return fleet.SentHeld
	case o.Accepted():
		return fleet.SentDelivered
	case o == fleet.OutcomeRefused || o == fleet.OutcomeStalled:
		return fleet.SentRefused
	case o == fleet.OutcomeEnded:
		return fleet.SentUndelivered
	}
	return fleet.SentUnconfirmed
}

// sentOutcomeOfEnding reads how a hold ended.
func sentOutcomeOfEnding(holdState string, o fleet.Outcome) fleet.SentOutcome {
	switch holdState {
	case fleet.HoldReleased:
		return sentOutcomeOf(o)
	case fleet.HoldRefused:
		return fleet.SentRefused
	}
	return fleet.SentUndelivered
}

// sentOutcomeOfError reads a send that failed with no receipt. asked says the
// driver was asked to deliver. Only an error that proves nothing was written is
// a refusal: a peer that did not answer, or answered something a gateway could
// have said, leaves the message unconfirmed.
func sentOutcomeOfError(err error, asked bool) fleet.SentOutcome {
	if !asked || errors.Is(err, fleet.ErrNoSuchSession) || errors.Is(err, driver.ErrSessionNotReady) ||
		errors.Is(err, driver.ErrAnotherSession) || errors.Is(err, fleet.ErrAmbiguousTarget) || isUnsupported(err) {
		return fleet.SentRefused
	}
	var ferr *fleet.Error
	if errors.As(err, &ferr) {
		switch ferr.Kind {
		case fleet.ErrorNotFound, fleet.ErrorUnauthorized, fleet.ErrorConflict, fleet.ErrorUnsupported:
			return fleet.SentRefused
		}
	}
	return fleet.SentUnconfirmed
}

// answerOf names the reply an input record describes. A reply relayed from a
// peer is named by that peer's own id for it, when it sent one; a local id means
// nothing in the peer's list.
func (s *Service) answerOf(rec InputRecord) fleet.SentAnswer {
	var a fleet.SentAnswer
	if from := rec.Sender; from != nil {
		a.Machine, a.Session, a.Name = from.Machine, from.Session, from.Name
		if from.Kind == fleet.SenderSession && from.Machine == s.self {
			a.ID = rec.ID
		}
	}
	if peer, id, ok := strings.Cut(rec.RelayedID, "/"); ok {
		a.Machine, a.ID = fleet.MachineId(peer), id
	}
	return a
}

// adoptSentHolds settles the sends the last process did not: those a queue holds
// are held, and the rest are unconfirmed. Call it once, after both queues are
// loaded and before anything else runs.
func (s *Service) adoptSentHolds() {
	for _, hs := range []*holdStore{s.holds, s.waiting} {
		hs.mu.Lock()
		var open []holdRecord
		for _, r := range hs.recs {
			if r.Audit.RelayedID == "" {
				open = append(open, *r)
			}
		}
		hs.mu.Unlock()
		for _, r := range open {
			s.sent.settle(r.Audit.ID, sentUpdate{outcome: fleet.SentHeld, receipt: fleet.OutcomeDeferred,
				reason: r.Reason, holdID: r.ID})
		}
	}
	s.sent.closeInterrupted()
}

// holdEnded is told of every record that leaves a queue, under that queue's
// lock. It takes the sent and watch stores' locks and never a hold store.
func (s *Service) holdEnded(h holdRecord, d departure) {
	if peer, message, ok := strings.Cut(h.Audit.RelayedID, "/"); ok {
		// A peer's session sent this: that machine keeps its entry.
		s.stops.queueReport(fleet.MachineId(peer), message, fleet.SentReport{
			State: d.state, Outcome: d.outcome, Reason: logtext.Clip(d.reason, maxSentReason), HoldID: h.ID,
		})
		s.kickStops()
		return
	}
	s.sent.settle(h.Audit.ID, sentUpdate{outcome: sentOutcomeOfEnding(d.state, d.outcome),
		receipt: d.outcome, reason: d.reason, holdID: h.ID})
}
