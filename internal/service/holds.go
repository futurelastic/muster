package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// Deferred sends — muster #588. See docs/adr/588-a-deferred-send-is-held-and-released-by-the-service.md
// for the decisions; this file is the store and the release loop.
//
// # What a hold is
//
// A send that a driver refuses ONLY because of a session state that clears by
// itself (unsent text in the composer, a lane send still unresolved, a session
// not ready yet) is not answered `refused`. The service keeps the text in the
// session's queue, answers `deferred` with a hold id, and writes the text to the
// session itself when the session can take it. The sender does not retry.
//
// # Why the service and not a driver
//
// The queue is the same for every runtime and across a restart, and only the
// service sees both the request (who sent it, as what) and the session. A driver
// only says whether THIS attempt was refused for a cause that clears
// (DeliveryReceipt.ClearsByItself). The release is the ordinary Send, so the
// driver's own guards (the draft rule, the unresolved-lane hold, the composer
// lock) judge every attempt exactly as they judge a caller's.
//
// # At most once
//
// A deferred text was never written. A release attempt is made durable BEFORE
// the driver is asked, so a restart in the middle of one reads the hold as
// `unknown` and never sends it again: the text may have reached the composer,
// and an unknown is never resent.

// holdStateName is this store's document in the state directory.
const holdStateName = "holds"

// DefaultHoldExpiry is how long a deferred send is kept when the operator
// configures nothing.
const DefaultHoldExpiry = 24 * time.Hour

// holdPollInterval is how often the release loop looks at the queues. A queue
// is only looked at while it is not empty, so an idle machine does nothing.
const holdPollInterval = 2 * time.Second

// holdRecord is one hold. Text is kept until the hold ends: it is the one thing
// the service owes the sender, and the state directory is owner-only.
type holdRecord struct {
	ID        string          `json:"id"`
	Seq       int64           `json:"seq"`
	Runtime   fleet.RuntimeId `json:"runtime,omitempty"`
	Session   string          `json:"session"`
	Principal string          `json:"principal,omitempty"`
	// Key is the sender's Idempotency-Key, when it sent one.
	Key    string `json:"key,omitempty"`
	Text   string `json:"text"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
	// The send's shape, as decided when it arrived. A release replays exactly
	// this and nothing the caller could vary later.
	From *fleet.MessageFrom `json:"from,omitempty"`
	// Person is the proven person's display line (#604), fixed when the send
	// arrived: the release does not judge a proof again, it replays the line the
	// arrival chose. Empty when the send gets no person line.
	Person string `json:"person,omitempty"`
	// RepeatPerson is the person id a repeat of this send is matched by
	// (muster #738): see proofDecision.repeatPerson.
	RepeatPerson string `json:"repeatPerson,omitempty"`
	// ReplyTo is the request a held reply answers (muster #638), empty for an
	// ordinary send, and SenderHandle the session that request was sent by: the
	// release follows it through a rename and ends the hold if it has closed.
	ReplyTo      string `json:"replyTo,omitempty"`
	SenderHandle string `json:"senderHandle,omitempty"`
	// TargetHandle is the credential handle a numbered message was addressed
	// to (muster #638): the hold stays with that session, not with its name.
	// Empty for a hold that carries no number.
	TargetHandle string `json:"targetHandle,omitempty"`
	// Reply is what the deferred call's receipt said about being answered, so
	// the release labels the message with the same number and a repeat of the
	// send is told it again.
	Reply            *fleet.ReplyReceipt `json:"reply,omitempty"`
	Route            fleet.Route         `json:"route,omitempty"`
	HumanRelay       bool                `json:"humanRelay,omitempty"`
	HumanRelayPerson bool                `json:"humanRelayPerson,omitempty"`
	RemoteControl    bool                `json:"remoteControl,omitempty"`
	// Audit is the input-audit record the deferred call wrote, kept so the
	// release writes its own with the same facts about who sent it.
	Audit  InputRecord `json:"audit"`
	Reason string      `json:"reason,omitempty"`
	// Turn is "next" for a message that waits for the session's next turn
	// (muster #749, waiting.go), empty for a deferred send.
	Turn string `json:"turn,omitempty"`
	// Limited marks a waiting message kept because the receiving session's
	// message bound was reached (muster #750). It is never a person's message.
	Limited bool `json:"limited,omitempty"`
	// ByPerson marks a hold that carries a person's own message (muster #750):
	// its release clears the receiving session's count and open occurrence.
	ByPerson bool `json:"byPerson,omitempty"`
	// Instance names the run of the session a waiting message was accepted for
	// (driver.NextTurnTarget); a later session of the same name is not it.
	Instance string `json:"instance,omitempty"`
	// Staged is set, durably, before a driver is first given a waiting message:
	// until then it was certainly never written.
	Staged bool `json:"staged,omitempty"`
	// Carrying marks a waiting message kept through a paced relaunch, for the
	// run that replaces the one it was accepted for.
	Carrying  bool      `json:"carrying,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	// Attempting is set, durably, before the driver is asked to deliver this
	// hold, and cleared only when the attempt is known to have written nothing.
	Attempting bool `json:"attempting,omitempty"`
}

type holdDoc struct {
	Seq   int64        `json:"seq"`
	Holds []holdRecord `json:"holds"`
	// Ended is the waiting queue's recently ended messages (muster #749).
	Ended []endedHold `json:"ended,omitempty"`
}

type holdStore struct {
	mu sync.Mutex
	// name is this queue's document; ended is kept by the waiting queue only.
	name    string
	ended   []endedHold
	recs    map[string]*holdRecord
	seq     int64
	st      *state.Store
	expiry  time.Duration
	poll    time.Duration
	running bool
	closed  bool
	// restored is set while holds loaded from a previous run wait for
	// StartHolds: nothing may start the loop before then.
	restored bool
	wake     chan struct{}
	// done is closed when the current holdLoop goroutine returns. Close waits
	// on it so no state write is still in flight when the caller removes or
	// reopens the state directory.
	done chan struct{}
	now  func() time.Time
	// attempting is the hold whose release is in flight in this process, so a
	// cancel can say so instead of racing the write.
	attempting string
	// renaming counts the renames in progress by the id being renamed away
	// from, and renames records the finished ones: see beginRename.
	renaming map[string]int
	renames  []holdRename
	// onEnd is told of every record that leaves this queue, under the store's
	// lock (muster #739). It must not call into a hold store. Nil until the
	// service wires it.
	onEnd func(holdRecord, departure)
}

// holdRename is one finished rename, kept for renameMemory.
type holdRename struct {
	runtime  fleet.RuntimeId
	from, to string
	at       time.Time
}

// renameMemory is how far back a finished rename is remembered. It only has to
// outlast a send that was in progress across the rename.
const renameMemory = 10 * time.Minute

func newHoldStore() *holdStore {
	return &holdStore{
		name:     holdStateName,
		recs:     map[string]*holdRecord{},
		renaming: map[string]int{},
		expiry:   DefaultHoldExpiry,
		poll:     holdPollInterval,
		wake:     make(chan struct{}, 1),
		now:      time.Now,
	}
}

// load adopts the persisted holds. A hold whose release was in flight when the
// process stopped may have written its text: it ends `unknown` and is never
// sent again. The returned records are those holds; the caller ends them.
func (hs *holdStore) load(st *state.Store) ([]holdRecord, error) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.st = st
	var doc holdDoc
	found, err := st.Load(hs.name, &doc)
	if err != nil || !found {
		return nil, err
	}
	hs.seq = doc.Seq
	hs.ended = doc.Ended
	var unknown []holdRecord
	for i := range doc.Holds {
		r := doc.Holds[i]
		if r.ID == "" || r.Session == "" {
			continue
		}
		hs.recs[r.ID] = &r
		if r.Attempting {
			unknown = append(unknown, r)
		}
	}
	return unknown, nil
}

// saveLocked writes the whole document. A failed write is logged and does not
// fail the request that caused it: the holds are in force for this process
// either way, and the next write carries them.
func (hs *holdStore) saveLocked() {
	if hs.st == nil {
		return
	}
	doc := holdDoc{Seq: hs.seq, Holds: make([]holdRecord, 0, len(hs.recs)), Ended: hs.ended}
	for _, r := range hs.recs {
		doc.Holds = append(doc.Holds, *r)
	}
	sort.Slice(doc.Holds, func(i, j int) bool { return doc.Holds[i].Seq < doc.Holds[j].Seq })
	if err := hs.st.Save(hs.name, doc); err != nil {
		log.Printf("holds: could not persist the queue: %v", err)
	}
}

func newHoldID() string {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		// The clock is a poor id but a unique one is all this needs, and a
		// failing entropy source is not worth refusing a send for.
		return "hold_" + hex.EncodeToString([]byte(time.Now().Format("150405.000000000")))
	}
	return "hold_" + hex.EncodeToString(b[:])
}

// openFor reports whether the session has an open hold.
func (hs *holdStore) openFor(session string) bool {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for _, r := range hs.recs {
		if r.Session == session {
			return true
		}
	}
	return false
}

// repeatPerson is whom a repeat of this hold is matched by. A hold stored by an
// earlier build has only its audit record's proven person.
func (h holdRecord) repeatPerson() string {
	return cmp.Or(h.RepeatPerson, h.Audit.provenPerson())
}

// personLapsed reports that the hold's person is known only from a proof that
// lapsed: its release goes out as nobody's.
func (h holdRecord) personLapsed() bool {
	return h.repeatPerson() != h.Audit.provenPerson()
}

// duplicate returns the open hold a repeat of this send is the same as: the
// same idempotency key from the same principal, or the same text from the same
// principal to the same session.
//
// muster #604: on a machine with more than one person, the same text from two
// people is two sends, and holding the second as a duplicate of the first would
// silently drop a turn. The text-hash branch therefore also requires the same
// proven person — compared by the proof's person id (personID), never the
// display name, so two people who render the same name are still distinct. The
// idempotency-key branch is the caller's own contract and is left alone.
//
// muster #738: the id alone is compared, whether or not a person line prints, so
// two proven people are two sends on a machine with no people file too, and one
// person's retry is one send although its spent proof no longer prints a line.
// lapsed says this call's person is from such a spent or expired proof. A call
// without that mark joins only a hold whose own proof was valid: a lapsed one
// goes out as nobody's, and must not swallow the person's own later send.
//
// muster #638: the text match also requires the same request a reply answers.
// "done" sent to two requests is two replies, and holding the second as a repeat
// of the first would lose it while telling its sender it was accepted. It also
// requires the same session where the hold is bound to one: target is the handle
// of the session now under this name.
func (hs *holdStore) duplicate(session, principal, sha, key, personID string, lapsed bool, replyTo, target string, among ...func(holdRecord) bool) (holdRecord, bool) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	var best *holdRecord
	for _, r := range hs.recs {
		if r.Session != session || r.Principal != principal ||
			slices.ContainsFunc(among, func(f func(holdRecord) bool) bool { return !f(*r) }) {
			continue
		}
		keyMatch := key != "" && r.Key == key
		textMatch := r.SHA256 == sha && r.ReplyTo == replyTo &&
			(r.TargetHandle == "" || r.TargetHandle == target) &&
			r.repeatPerson() == personID && (lapsed || r.Audit.provenPerson() == personID)
		if keyMatch || textMatch {
			if best == nil || r.Seq < best.Seq {
				best = r
			}
		}
	}
	if best == nil {
		return holdRecord{}, false
	}
	return *best, true
}

// beginRename marks session as being renamed, from before the driver is asked
// until its holds have moved: in between, the driver no longer knows the old id
// and that must not end them. The returned func ends the mark; it may be called
// more than once.
func (hs *holdStore) beginRename(session string) func() {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.renaming[session]++
	return sync.OnceFunc(func() {
		hs.mu.Lock()
		defer hs.mu.Unlock()
		if hs.renaming[session]--; hs.renaming[session] <= 0 {
			delete(hs.renaming, session)
		}
	})
}

// rekey moves a renamed session's holds to its new id (muster #638): they are
// keyed by id, and would otherwise end as holds of a session that is gone.
func (hs *holdStore) rekey(runtime fleet.RuntimeId, from, to string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if from == to {
		return
	}
	now := time.Now()
	moved := false
	for i := range hs.ended {
		if hs.ended[i].Hold.Ref.ID == from {
			hs.ended[i].Hold.Ref.ID, moved = to, true
		}
	}
	hs.renames = append(slices.DeleteFunc(hs.renames, func(m holdRename) bool { return now.Sub(m.at) > renameMemory }),
		holdRename{runtime: runtime, from: from, to: to, at: now})
	for _, r := range hs.recs {
		if r.Session == from && (r.Runtime == runtime || r.Runtime == "") {
			r.Session, moved = to, true
		}
	}
	if moved {
		hs.saveLocked()
	}
}

// move puts one hold under the id its session is now called.
func (hs *holdStore) move(id, session string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if r, ok := hs.recs[id]; ok {
		r.Session = session
		hs.saveLocked()
	}
}

// movedOrRenaming reports whether the hold now sits under another id than
// attempted, or that id is being renamed away right now.
func (hs *holdStore) movedOrRenaming(id, attempted string) bool {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	r, ok := hs.recs[id]
	return ok && (r.Session != attempted || hs.renaming[attempted] > 0)
}

// removeGone removes a hold whose release found no session under its id, as d
// says, and reports whether it did. It does not when that says nothing about the
// session: the hold has moved to another id since the attempt read it, or the id
// is being renamed right now. The hold then stays for a later pass.
func (hs *holdStore) removeGone(id, attempted string, d departure) bool {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	r, ok := hs.recs[id]
	if !ok {
		return false
	}
	if hs.attempting == id {
		hs.attempting = ""
	}
	if r.Session != attempted || hs.renaming[attempted] > 0 {
		r.Attempting = false
		hs.saveLocked()
		return false
	}
	hs.dropLocked(*r, d)
	return true
}

// departure is how a record leaves its queue. All of it is done in the same hold
// of the store's lock that removes the record, so a reader finds the message
// either still in the queue or with all of it done (muster #923, #967). Only the
// caller that removes the record does any of it: one that finds the record gone
// already does nothing.
type departure struct {
	// machine, state, outcome and reason are what the ending of a waiting
	// message tells its sender.
	machine fleet.MachineId
	state   string
	outcome fleet.Outcome
	reason  string
	// unwatch ends the stop watch of a message that never reached its session;
	// nil leaves the watch alone. It runs under the store's lock, so it must not
	// call into a hold store. It takes the request and watch stores' locks, so
	// neither of those may be held while a hold store is entered.
	unwatch func(holdRecord)
}

// dropLocked takes r, a record of this queue, out of it as d says.
func (hs *holdStore) dropLocked(r holdRecord, d departure) {
	delete(hs.recs, r.ID)
	if hs.attempting == r.ID {
		hs.attempting = ""
	}
	// A waiting message keeps its ending for its sender to read.
	if r.Turn == turnNext {
		w := holdWire(d.machine, r, 0)
		w.State, w.Outcome, w.Reason = d.state, d.outcome, d.reason
		hs.noteEndedLocked(endedHold{Principal: r.Principal, EndedAt: hs.now(), Hold: w})
	}
	// Before the queue is written (muster #739): a process that stops in between
	// comes back to the record and ends it again, which changes nothing there.
	if hs.onEnd != nil {
		hs.onEnd(r, d)
	}
	hs.saveLocked()
	// After the queue is written. The two are separate documents, and a process
	// that stops between them must not come back to a message it still has to
	// deliver and whose watch is already ended.
	if d.unwatch != nil {
		d.unwatch(r)
	}
}

// unbind drops the number from a held message, and with it the tie to one
// session: nothing is left that could say which session that is.
func (hs *holdStore) unbind(h holdRecord, reason string) holdRecord {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	r, ok := hs.recs[h.ID]
	if !ok {
		return h
	}
	r.TargetHandle, r.Reply = "", &fleet.ReplyReceipt{Reason: reason}
	hs.saveLocked()
	return *r
}

// add queues a hold at the tail of its session's queue. began is when the send
// started: a rename that finished since then has not moved this hold yet, so it
// is added under the new id.
func (hs *holdStore) add(r holdRecord, began time.Time) holdRecord {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	return hs.addLocked(hs.followRenamesLocked(r, began))
}

func (hs *holdStore) followRenamesLocked(r holdRecord, began time.Time) holdRecord {
	for _, m := range hs.renames {
		if m.at.After(began) && r.Session == m.from && (r.Runtime == m.runtime || r.Runtime == "") {
			r.Session = m.to
		}
	}
	return r
}

func (hs *holdStore) addLocked(r holdRecord) holdRecord {
	hs.seq++
	r.Seq = hs.seq
	r.ID = newHoldID()
	r.CreatedAt = hs.now()
	r.ExpiresAt = r.CreatedAt.Add(hs.expiry)
	hs.recs[r.ID] = &r
	hs.saveLocked()
	return r
}

// queueOf returns a session's open holds, head first.
func (hs *holdStore) queueOf(session string) []holdRecord {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	return hs.queueLocked(session)
}

// limitedOf counts the messages the bound is holding for a session (muster
// #750). Only the waiting queue ever marks a record Limited.
func (hs *holdStore) limitedOf(session string) int {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	n := 0
	for _, r := range hs.recs {
		if r.Session == session && r.Limited {
			n++
		}
	}
	return n
}

func (hs *holdStore) queueLocked(session string) []holdRecord {
	var q []holdRecord
	for _, r := range hs.recs {
		if r.Session == session {
			q = append(q, *r)
		}
	}
	sort.Slice(q, func(i, j int) bool { return q[i].Seq < q[j].Seq })
	return q
}

// sessions lists the sessions that have an open hold.
func (hs *holdStore) sessions() []string {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, r := range hs.recs {
		if !seen[r.Session] {
			seen[r.Session] = true
			out = append(out, r.Session)
		}
	}
	sort.Strings(out)
	return out
}

// remove drops a hold as d says, and reports whether it was open.
func (hs *holdStore) remove(id string, d departure) (holdRecord, bool) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	r, ok := hs.recs[id]
	if !ok {
		return holdRecord{}, false
	}
	hs.dropLocked(*r, d)
	return *r, true
}

// beginAttempt makes the attempt durable before the driver is asked.
func (hs *holdStore) beginAttempt(id string) bool {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	r, ok := hs.recs[id]
	if !ok {
		return false
	}
	r.Attempting = true
	hs.attempting = id
	hs.saveLocked()
	return true
}

// endAttempt records that an attempt wrote nothing and the hold stays open.
func (hs *holdStore) endAttempt(id, reason string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.attempting = ""
	r, ok := hs.recs[id]
	if !ok {
		return
	}
	r.Attempting = false
	if reason != "" {
		r.Reason = reason
	}
	hs.saveLocked()
}

// cancel removes an open hold that is not being released right now, as d says.
func (hs *holdStore) cancel(id string, d departure) (rec holdRecord, found, busy bool) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	r, ok := hs.recs[id]
	if !ok {
		return holdRecord{}, false, false
	}
	if hs.attempting == id {
		return *r, true, true
	}
	hs.dropLocked(*r, d)
	return *r, true, false
}

// kick makes sure the release loop is running and awake.
func (s *Service) kickHolds() {
	hs := s.holds
	hs.mu.Lock()
	if hs.closed || hs.restored {
		hs.mu.Unlock()
		return
	}
	select {
	case hs.wake <- struct{}{}:
	default:
	}
	if hs.running {
		hs.mu.Unlock()
		return
	}
	hs.running = true
	hs.done = make(chan struct{})
	hs.mu.Unlock()
	go s.holdLoop()
}

// StartHolds starts releasing the holds a previous run stored. Until it is
// called nothing releases them, whatever else wakes the loop: a release lists
// the runtime, and a listing made before the startup reconcile has its baseline
// records the live set over what the reconcile has to compare against (muster
// #547). So the caller says when, once that baseline is held and the window is
// open (SetReconciling).
func (s *Service) StartHolds() {
	s.holds.mu.Lock()
	s.holds.restored = false
	stored := len(s.holds.recs)
	s.holds.mu.Unlock()
	if stored > 0 || s.openWaiting() {
		s.kickHolds()
	}
}

// stopHolds ends the release loop and waits for it to return, so Close is a
// real end: an in-flight release has finished writing the state document.
func (s *Service) stopHolds() {
	hs := s.holds
	hs.mu.Lock()
	hs.closed = true
	done := hs.done
	hs.mu.Unlock()
	select {
	case hs.wake <- struct{}{}:
	default:
	}
	if done != nil {
		<-done
	}
}

// holdLoop releases holds until none are open, then exits; the next hold starts
// it again, so a machine with nothing deferred runs nothing.
func (s *Service) holdLoop() {
	hs := s.holds
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		s.releaseHolds()
		s.passWaiting()
		hs.mu.Lock()
		// The decision to stop and the record of it are one critical section, so
		// a kick that follows an add is either seen here or starts the next loop.
		// Lock order: this queue, then the waiting one (muster #749).
		if hs.closed || (len(hs.recs) == 0 && !s.openWaiting()) {
			hs.running = false
			if hs.done != nil {
				close(hs.done)
			}
			hs.mu.Unlock()
			return
		}
		poll := hs.poll
		hs.mu.Unlock()
		timer.Reset(poll)
		select {
		case <-timer.C:
		case <-hs.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
}

// releaseHolds makes one pass over every session's queue: expired holds end,
// and the head of each queue is tried once. A head that was delivered lets the
// next one be tried at once, because it is only released after the previous one
// resolved.
func (s *Service) releaseHolds() {
	hs := s.holds
	for _, session := range hs.sessions() {
		for {
			hs.mu.Lock()
			closed := hs.closed
			hs.mu.Unlock()
			if closed {
				return
			}
			q := hs.queueOf(session)
			if len(q) == 0 {
				break
			}
			now := hs.now()
			head := q[0]
			if !now.Before(head.ExpiresAt) {
				s.endHold(head, fleet.HoldExpired, "", "the hold expired before the session could take it")
				continue
			}
			// A paced relaunch is closing and resuming the session: the text waits
			// for the new one (muster #714).
			if s.relaunch.markedID(session) {
				break
			}
			if !s.attemptRelease(head) {
				break
			}
		}
	}
}

// attemptRelease tries to deliver one hold. It reports whether the hold
// resolved, so the next one in the queue may be tried.
func (s *Service) attemptRelease(h holdRecord) bool {
	hs := s.holds
	machine := s.self
	// #730: every pane pass made for a release is counted as the hold loop's.
	ctx := driver.WithPassReason(context.Background(), driver.PassHold)
	req := fleet.Request{Caller: fleet.Caller{Principal: h.Principal}}
	// A runtime can register late, when it is retried in the background. Until it
	// has, its sessions cannot be read.
	if !s.hasLocalDriver(h.Runtime) {
		return false
	}
	// pin is when the session this hold is for started (muster #938). The checks
	// below find it by name, and the write is made later: it lands on that run or
	// on nothing.
	var pin *fleet.Timestamp
	// muster #638: a held reply goes to one exact session. Find it again before
	// anything is read by id, so a rename made outside this service is followed
	// and a session that closed never hands its name, and this text, to another.
	if h.SenderHandle != "" {
		sender, ferr := s.resolveSender(ctx, req, h.SenderHandle, 0)
		switch {
		case ferr != nil && ferr.Reason == fleet.ReasonSenderClosed:
			reason := "the session being answered has closed"
			if s.sessionCredentialStore() == nil {
				reason = "session credentials are switched off, so the session being answered cannot be verified"
			}
			s.endHold(h, fleet.HoldEnded, "", reason)
			return true
		case ferr != nil:
			return false // cannot verify it right now
		case sender.ID != h.Session:
			hs.move(h.ID, sender.ID)
			return true
		}
		pin = sender.StartedAt
	}
	// The same for a message that carries a number: it was addressed to one
	// session, and its reply number is that session's.
	if h.TargetHandle != "" {
		creds := s.sessionCredentialStore()
		if creds == nil {
			h = hs.unbind(h, "session credentials are switched off, so this message carries no reply number")
		} else {
			target, ferr := s.resolveSender(ctx, req, h.TargetHandle, 0)
			switch {
			case ferr != nil && ferr.Reason == fleet.ReasonSenderClosed:
				s.endHold(h, fleet.HoldEnded, "", "the session this was sent to has closed")
				return true
			case ferr != nil:
				return false // cannot verify it right now
			case target.ID != h.Session:
				hs.move(h.ID, target.ID)
				return true
			}
			pin = target.StartedAt
			// The name must still lead back to the same session. Mid-rename it
			// may not yet; a later pass will see where it went.
			if now, ok := creds.HandleOf(target.Runtime, target.ID); !ok || now != h.TargetHandle {
				return false
			}
		}
	}
	d, runtime, _, resErr := s.resolveSessionDriver(ctx, req, machine, h.Session, h.Runtime, 0)
	if resErr != nil {
		// Drivers register after the state is loaded, and a runtime may be
		// down for a while: neither says the session is gone.
		return false
	}
	deadline := effectiveDeadline(d.Capabilities().DeadlineMs, 0)
	callCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	ref := fleet.SessionRef{Machine: machine, ID: h.Session}

	if _, err := d.State(callCtx, req, ref); errors.Is(err, fleet.ErrNoSuchSession) {
		return s.endGoneHold(h)
	}

	if !hs.beginAttempt(h.ID) {
		return true // cancelled while this pass was reading the queue
	}
	// muster #605: the text is the held call's, and so is its proof. A reply
	// names nobody.
	person := ""
	if h.ReplyTo == "" {
		person = h.Audit.provenPerson()
	}
	spoken := s.beginSpeaker(runtime, h.Session, h.Audit.ID, person, h.Audit.Issuer)
	bound := req
	bound.Expect.StartedAt = pin
	receipt, err := d.Send(callCtx, bound, ref, h.Text, driver.SendOptions{
		OnWrite:          s.onWrite(spoken),
		Submit:           true,
		From:             h.From,
		Person:           h.Person,
		Route:            h.Route,
		HumanRelay:       h.HumanRelay,
		HumanRelayPerson: h.HumanRelayPerson,
		RemoteControl:    h.RemoteControl,
		LiveLaneOnly:     true,
		ReplyNumber:      h.replyNumber(),
		ReplyTo:          h.ReplyTo,
		// #738: the entry this release writes belongs to the call that was
		// answered `deferred`. A hold saved by a build before that has no id,
		// and its entry names no sender.
		DeliveryID:   h.Audit.ID,
		PersonID:     h.repeatPerson(),
		PersonLapsed: h.personLapsed(),
	})
	s.finishSpeaker(spoken, receipt, err)
	switch {
	// Another run holds the name, and nothing was written (muster #938). The next
	// pass looks the session up by its handle and says whether it closed or was
	// renamed.
	case errors.Is(err, driver.ErrSessionNotReady), errors.Is(err, driver.ErrAnotherSession):
		hs.endAttempt(h.ID, "")
		return false
	case errors.Is(err, fleet.ErrNoSuchSession):
		return s.endGoneHold(h)
	case err != nil:
		// A driver-level failure: the text may or may not have reached the
		// session, and an unknown is never resent.
		s.finishHold(h, fleet.HoldReleased, fleet.OutcomeUnknown, "delivery failed after the attempt began: "+err.Error())
		return true
	}
	switch {
	case receipt.Outcome == fleet.OutcomeRefused && receipt.ClearsByItself:
		hs.endAttempt(h.ID, receipt.Reason)
		return false
	case receipt.Outcome == fleet.OutcomeRefused || receipt.Outcome == fleet.OutcomeStalled:
		hs.endAttempt(h.ID, "")
		s.endHold(h, fleet.HoldRefused, receipt.Outcome, receipt.Reason)
		return true
	case receipt.Outcome == fleet.OutcomeEnded:
		s.finishHold(h, fleet.HoldEnded, receipt.Outcome, receipt.Reason)
		return true
	}
	s.finishHold(h, fleet.HoldReleased, receipt.Outcome, receipt.Reason)
	return true
}

// finishHold ends a hold whose text reached the session (or may have), writes
// the release's audit record and announces it.
//
// muster #683: a release that ENDED accepted (submitted, queued, delivered) is
// accepted input like any other, so it clears the caller's `done` label on the
// session it was delivered to — this is the path #609 left out. The decision is
// on the receipt's outcome, never on the hold state `released`: a release can
// also end `unknown` (the text may have reached the composer and is never sent
// again), and an unknown accepted nothing, so `done` must stay.
func (s *Service) finishHold(h holdRecord, state string, outcome fleet.Outcome, reason string) {
	if _, ok := s.storeOf(h).remove(h.ID, s.leaving(state, outcome, reason)); !ok {
		return
	}
	rec := h.Audit
	rec.ID, rec.At, rec.HoldID = "", s.holds.now(), h.ID
	rec.Direction = "released"
	id := s.inputAudit.begin(rec)
	s.inputAudit.finish(id, string(outcome))
	s.publishHold(h, fleet.EventDeliveryReleased, state, outcome, reason)
	// muster #718: the turn that takes it starts about now.
	if _, watched := s.watchOf(h); watched {
		s.readStopsNow(h.Runtime)
	}
	// muster #750: a person's held message clears the sessions' count when it
	// reaches them. It was never counted itself (serveSend). An `unknown`
	// release clears too, because the text may have reached the session; only a
	// release that delivered nothing (ended, stalled, refused) leaves the count.
	if h.ByPerson && h.Turn != turnNext &&
		((outcome.Accepted() && outcome != fleet.OutcomeDeferred) || outcome == fleet.OutcomeUnknown) {
		s.clearMessageLimit(h.Runtime, h.Session)
	}
	// A state-based hold was counted when it arrived, so an ending that
	// delivered nothing (ended, stalled, refused) gives that place back. An
	// accepted or unknown release keeps it: the turn may have started.
	if !outcome.Accepted() && outcome != fleet.OutcomeUnknown {
		s.releaseTurnLimit(h)
	}
	if outcome.Accepted() {
		s.clearDoneOnAcceptedInput(s.self, h.Runtime, h.Session, nil)
		// muster #638: a held reply has now reached the sending session.
		if h.ReplyTo != "" {
			// muster #739: the sender's list names the reply.
			s.sent.answered(h.ReplyTo, s.answerOf(h.Audit))
			s.requests.answeredOutbound(h.ReplyTo)
		}
	}
}

// replyNumber is the number the held message is labelled with, 0 for none.
func (r holdRecord) replyNumber() int {
	if r.Reply == nil {
		return 0
	}
	return r.Reply.Number
}

// endGoneHold ends a hold whose session the driver no longer knows, unless a
// rename explains that. It reports whether the hold ended.
func (s *Service) endGoneHold(h holdRecord) bool {
	const reason = "the session ended before the text could be delivered"
	// No unwatch: a session that ended is told as that (muster #718).
	if !s.storeOf(h).removeGone(h.ID, h.Session, s.leaving(fleet.HoldEnded, "", reason)) {
		return false
	}
	s.releaseTurnLimit(h)
	s.publishHold(h, fleet.EventDeliveryEnded, fleet.HoldEnded, "", reason)
	return true
}

// leaving is the departure of a record that ends like this.
func (s *Service) leaving(state string, outcome fleet.Outcome, reason string) departure {
	return departure{machine: s.self, state: state, outcome: outcome, reason: reason}
}

// cancelledBySender is the departure of a message its sender took back.
func (s *Service) cancelledBySender() departure {
	d := s.leaving(fleet.HoldCancelled, "", cancelledReason)
	d.unwatch = s.stopUndelivered
	return d
}

const cancelledReason = "cancelled by the sender"

// endHold ends a hold without delivering it.
func (s *Service) endHold(h holdRecord, state string, outcome fleet.Outcome, reason string) {
	d := s.leaving(state, outcome, reason)
	// A session that ended is told as that (muster #718), a message it never got
	// is not.
	if state != fleet.HoldEnded {
		d.unwatch = s.stopUndelivered
	}
	if _, ok := s.storeOf(h).remove(h.ID, d); !ok {
		return
	}
	s.releaseTurnLimit(h)
	s.publishHold(h, fleet.EventDeliveryEnded, state, outcome, reason)
}

func (s *Service) publishHold(h holdRecord, kind fleet.EventKind, state string, outcome fleet.Outcome, reason string) {
	s.events.publish(fleet.Event{
		Machine: s.self,
		Kind:    kind,
		Payload: fleet.DeliveryHoldPayload{
			Ref:     fleet.SessionRef{Machine: s.self, ID: h.Session},
			HoldID:  h.ID,
			State:   state,
			Outcome: outcome,
			Reason:  reason,
			SHA256:  h.SHA256,
			Turn:    h.Turn,
			Limited: h.Limited,
		},
	})
}

// endSessionHolds ends every open hold of a session that was closed through
// this service.
func (s *Service) endSessionHolds(session string) {
	for _, h := range s.holds.queueOf(session) {
		s.endHold(h, fleet.HoldEnded, "", "the session was closed")
	}
}

// holdWire renders a record for the wire, without the text.
func holdWire(machine fleet.MachineId, r holdRecord, position int) fleet.Hold {
	return fleet.Hold{
		HoldID:    r.ID,
		Ref:       fleet.SessionRef{Machine: machine, ID: r.Session},
		State:     fleet.HoldOpen,
		Reason:    r.Reason,
		Position:  position,
		SHA256:    r.SHA256,
		Bytes:     r.Bytes,
		CreatedAt: r.CreatedAt,
		ExpiresAt: r.ExpiresAt,
		Turn:      r.Turn,
		Limited:   r.Limited,
	}
}

// setHoldPoll changes how often the release loop looks at the queues; tests only.
func (s *Service) setHoldPoll(d time.Duration) {
	s.holds.mu.Lock()
	s.holds.poll = d
	s.holds.mu.Unlock()
}

// SetHoldExpiry configures how long a deferred send is kept (muster #588).
func (s *Service) SetHoldExpiry(d time.Duration) {
	for _, hs := range []*holdStore{s.holds, s.waiting} {
		hs.mu.Lock()
		hs.expiry = d
		hs.mu.Unlock()
	}
}

// SetSessionMessagesPerHour configures how many messages from other sessions
// may start one session's turns in an hour (muster #750). Zero switches the
// bound off. It is meant to be called once at startup, like SetHoldExpiry.
func (s *Service) SetSessionMessagesPerHour(n int) {
	s.turnLimit.setPerHour(n)
}

// callerIsSession reports whether the call is a session's own, by its
// credential.
func callerIsSession(r *http.Request) bool {
	p, ok := principalOf(r)
	return ok && strings.HasPrefix(p.Name, sessionPrincipalPrefix)
}

// isHoldPath reports whether path is a held send's own route
// (/v1/machines/{m}/sessions/{id}/holds/{holdId}).
func isHoldPath(path string) bool {
	return strings.Contains(path, "/sessions/") && strings.Contains(path, "/holds/")
}

// holdsGrant refuses a principal that may not send: the holds are the sends it
// made, so listing and cancelling them is the send grant's, not the read grant's.
func holdsGrant(w http.ResponseWriter, r *http.Request, machine fleet.MachineId) bool {
	p, ok := principalOf(r)
	if !ok || p.Allows(GrantSend) {
		return true
	}
	denied := &fleet.Error{
		Kind: fleet.ErrorUnauthorized,
		Message: "principal " + p.Name + " does not hold the send grant (§6): the holds are the sends " +
			"it made. Every grant defaults to denied, on a fresh deployment as much as an established one.",
		Machine: machine,
	}
	logDenied(p, GrantSend, machine, r, denied)
	writeError(w, denied)
	return false
}

// holdRelayDriver resolves the driver a peer hold route relays through
// (muster #871). A relay resolves nothing itself, so the address is mapped to a
// session's present id only when this machine's history knows the address as a
// name; otherwise the string is relayed as it stands and the owning machine
// resolves it. It reports false after writing the error, and returns the
// addressed (when it used one) so the caller can release it when done.
func (svc *Service) holdRelayDriver(w http.ResponseWriter, r *http.Request, machine fleet.MachineId, id *string) (driver.Driver, *addressed, bool) {
	if len(svc.history.named(*id, "")) > 0 {
		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return nil, nil, false
		}
		*id = a.Target.Ref.ID
		return a.Target.Driver, a, true
	}
	d, _, _, resErr := svc.resolveSessionDriver(r.Context(), requestFrom(r), machine, *id, "", parseDeadline(r))
	if resErr != nil {
		writeError(w, resErr)
		return nil, nil, false
	}
	return d, nil, true
}

// handleListHolds answers GET /v1/machines/{machine}/sessions/{id}/holds
// (muster #588): the open holds the caller made on this session, head first. A
// session of a peer is answered by the peer, which owns its queue.
func handleListHolds(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		id := r.PathValue("id")
		if !holdsGrant(w, r, machine) {
			return
		}
		if machine != svc.Self() && machine != "" {
			req := requestFrom(r)
			// muster #871: a relay resolves nothing on its own, so an address
			// that is an earlier name is mapped to the session's present id
			// here only when this machine's history knows the name; otherwise
			// the string is relayed as it stands and the owner resolves it.
			d, a, ok := svc.holdRelayDriver(w, r, machine, &id)
			if !ok {
				return
			}
			if a != nil {
				defer a.Release()
			}
			hr, ok := d.(driver.HoldRelayer)
			if !ok {
				writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: machine,
					Message: "this peer's driver cannot list held sends"})
				return
			}
			deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
			ctx, cancel := context.WithTimeout(r.Context(), deadline)
			defer cancel()
			// muster #749: a session reads this list through a relay only from a
			// peer that keeps it to that session's own sends.
			if callerIsSession(r) {
				nr, ok := d.(driver.NextTurnRelayer)
				if !ok {
					writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: machine,
						Message: "this peer cannot say it keeps a session's held sends to that session, so none are read"})
					return
				}
				if err := nr.RequireNextTurn(ctx, req); err != nil {
					writeDriverError(w, machine, deadline, err)
					return
				}
			}
			out, err := hr.Holds(ctx, req, fleet.SessionRef{Machine: machine, ID: id})
			if err != nil {
				writeDriverError(w, machine, deadline, err)
				return
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
		principal := svc.auditPrincipal(r)
		out := fleet.HoldList{Holds: []fleet.Hold{}}
		// muster #871: an address that is an earlier name is resolved to the
		// session's present id, so its holds are found under the name the caller
		// used. A plain id takes the exact path, as before.
		if len(svc.history.named(id, "")) > 0 {
			a, ok := svc.address(w, r, actsOnOldName)
			if !ok {
				return
			}
			defer a.Release()
			id = a.Target.Ref.ID
		}
		// muster #749: a relay this machine does not trust has its holds kept
		// under the relaying machine's name, all of them together. A session
		// behind it cannot be told from any other there, so it is shown none.
		if strings.HasPrefix(r.Header.Get(onBehalfOfHeader), sessionPrincipalPrefix) && !svc.relayTrusted(r) {
			writeJSON(w, http.StatusOK, out)
			return
		}
		// muster #749: a session is told only where a send stands among its own:
		// the place among everybody's would say how much others have sent.
		own := 0
		for i, h := range svc.holds.queueOf(id) {
			if h.Principal != principal {
				continue
			}
			own++
			position := i + 1
			if callerIsSession(r) || strings.HasPrefix(r.Header.Get(onBehalfOfHeader), sessionPrincipalPrefix) {
				position = own
			}
			out.Holds = append(out.Holds, holdWire(svc.Self(), h, position))
		}
		// muster #749: the waiting messages, numbered among the caller's own, and
		// the ones that ended lately, so a sender can read how.
		// Both in one reading: a message that ends meanwhile is in one of them,
		// not in neither and not in both (muster #967).
		open, ended := svc.waiting.openAndEnded(id, principal)
		for i, h := range open {
			out.Holds = append(out.Holds, holdWire(svc.Self(), h, i+1))
		}
		out.Holds = append(out.Holds, ended...)
		writeJSON(w, http.StatusOK, out)
	}
}

// handleCancelHold answers DELETE …/holds/{holdId} (muster #588). Only the
// principal that made the send may cancel it; a hold that is being delivered at
// this moment cannot be taken back.
func handleCancelHold(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		id := r.PathValue("id")
		holdID := r.PathValue("holdId")
		if machine != svc.Self() && machine != "" {
			req := requestFrom(r)
			d, a, ok := svc.holdRelayDriver(w, r, machine, &id)
			if !ok {
				return
			}
			if a != nil {
				defer a.Release()
			}
			hr, ok := d.(driver.HoldRelayer)
			if !ok {
				writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: machine,
					Message: "this peer's driver cannot cancel held sends"})
				return
			}
			deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
			ctx, cancel := context.WithTimeout(r.Context(), deadline)
			defer cancel()
			out, err := hr.CancelHold(ctx, req, fleet.SessionRef{Machine: machine, ID: id}, holdID)
			if err != nil {
				writeDriverError(w, machine, deadline, err)
				return
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
		principal := svc.auditPrincipal(r)
		// muster #871: an address that is an earlier name is resolved to the
		// session's present id, so its holds are found under the name the caller
		// used. A plain id takes the exact path, as before.
		if len(svc.history.named(id, "")) > 0 {
			a, ok := svc.address(w, r, actsOnOldName)
			if !ok {
				return
			}
			defer a.Release()
			id = a.Target.Ref.ID
		}
		var owned holdRecord
		for _, h := range svc.holds.queueOf(id) {
			if h.ID == holdID {
				owned = h
			}
		}
		isWaiting := false
		for _, h := range svc.waiting.queueOf(id) {
			if h.ID == holdID {
				owned, isWaiting = h, true
			}
		}
		// A hold that is not the caller's reads as absent: its existence is the
		// other sender's, not this one's.
		if owned.ID == "" || owned.Principal != principal {
			writeError(w, &fleet.Error{Kind: fleet.ErrorNotFound, Machine: machine,
				Message: "no open hold with that id for this session and caller"})
			return
		}
		var (
			rec         holdRecord
			found, busy bool
		)
		if isWaiting {
			rec, found, busy = svc.cancelWaiting(r.Context(), holdID)
		} else {
			rec, found, busy = svc.holds.cancel(holdID, svc.cancelledBySender())
		}
		switch {
		case !found:
			writeError(w, &fleet.Error{Kind: fleet.ErrorNotFound, Machine: machine,
				Message: "no open hold with that id for this session and caller"})
			return
		case busy:
			writeError(w, &fleet.Error{Kind: fleet.ErrorConflict, Machine: machine,
				Message: "this hold is being delivered right now and cannot be cancelled; read the session's events for how it ended"})
			return
		}
		// A cancel delivered nothing, so a counted hold gives its place back.
		svc.releaseTurnLimit(rec)
		svc.publishHold(rec, fleet.EventDeliveryEnded, fleet.HoldCancelled, "", cancelledReason)
		h := holdWire(svc.Self(), rec, 0)
		h.State = fleet.HoldCancelled
		writeJSON(w, http.StatusOK, h)
	}
}
