package service

import (
	"encoding/json"
	"log"
	"sort"
	"strconv"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// Stop notices — muster #718. See
// docs/adr/718-a-session-is-told-when-the-other-stops.md for the decisions;
// this file is the durable record of what was noticed and the words of the
// notice. The loop that reads the driver's turn facts and relays each notice is
// not in this change; the ADR records the design and the issue the remaining
// work.
//
// # What this keeps
//
// One watch per inbound request on the receiving session's machine. A watch is
// armed when the send that recorded the request was accepted or came back
// unknown, never when it was refused: a refused message was never written, so
// there is nothing to be told about. It is disarmed by an accepted reply (the
// sender got its answer), by a final reason (the sender was already told), and
// by the request record expiring.
//
// # At most once
//
// Each (request, reason) is written here, durably, before it is relayed, so a
// restart in the middle of a relay reads the notice as pending and sends it
// again rather than losing it, and a notice already confirmed is never repeated.
// A reason is added at most once per request: Reasons holds the confirmed ones
// and Pending the ones saved but not yet confirmed, and the union is what a
// relay must not repeat.

// stopStateName is this store's document in the state directory.
const stopStateName = "stops"

// The reasons a sender is told. They are the words on the notice line, and the
// two that keep the request open are the two that do not close it.
const (
	// stopReasonClosed: the receiving session's own credential record ended,
	// and not for a paced relaunch.
	stopReasonClosed = "session closed"
	// stopReasonFinished: the turn ended with a model response and no helper
	// running.
	stopReasonFinished = "finished"
	// stopReasonFailed: the newest outcome in the turn window is an error other
	// than a usage limit.
	stopReasonFailed = "failed"
	// stopReasonWaiting: the session reads as blocked on a prompt, the same on
	// two passes, after the message was taken. The request stays open.
	stopReasonWaiting = "waiting for an answer"
	// stopReasonUsageLimit: a usage-limit refusal in the window, or the driver's
	// own limited flag. The request stays open.
	stopReasonUsageLimit = "usage limit"
)

// stopNotice is one reason a sender is told, and whether it closes the request.
type stopNotice struct {
	reason string
	closed bool
}

// stopReasons maps a driver's reading of a message to the ordered reasons a
// sender is told. A usage-limit refusal is reported before the outcome that
// followed it (muster #718 revision 2): the limit is also a sticky flag, so one
// pass that sees both the limit and the finished, resumed turn still sends both,
// in that order. A running or unknown reading names no reason: nothing is said.
func stopReasons(r driver.StopResult) []stopNotice {
	var out []stopNotice
	// The limit is named first when the driver kept it, whatever the newest
	// outcome is (T4): a single pass can carry both.
	if r.Limited {
		out = append(out, stopNotice{stopReasonUsageLimit, false})
	}
	switch r.State {
	case driver.StopFinished:
		out = append(out, stopNotice{stopReasonFinished, true})
	case driver.StopFailed:
		out = append(out, stopNotice{stopReasonFailed, true})
	case driver.StopUsageLimit:
		// A driver may set the state without the sticky flag; then the limit is
		// still one reason. With the flag it was already added above.
		if !r.Limited {
			out = append(out, stopNotice{stopReasonUsageLimit, false})
		}
	case driver.StopWaiting:
		out = append(out, stopNotice{stopReasonWaiting, false})
	default:
		// StopRunning and StopUnknown say nothing at all: the turn is still
		// going, or the driver cannot tell.
	}
	return out
}

// stopNoticeText is the whole of a notice: composed on the sender's machine,
// with no peer-supplied text but the id the send named, cleaned as a label is
// (LabelName). It is one line.
func stopNoticeText(number int, id string, machine fleet.MachineId, reason string) string {
	name := driver.LabelName(id)
	if name == "" {
		name = "unidentified"
	}
	return "request #" + strconv.Itoa(number) + ": session " + name + " on " + string(machine) + " stopped: " + reason
}

// storedStopAnswer is the final text kept for a request when finished or failed
// was detected, copied out of the driver's reading so a later turn cannot
// change or remove it.
type storedStopAnswer struct {
	Text      string    `json:"text"`
	Truncated bool      `json:"truncated,omitempty"`
	At        time.Time `json:"at"`
}

// stopWatch is one request the receiving session's machine watches, keyed by
// (handle, origin, request).
type stopWatch struct {
	// Handle names the receiving session's credential record.
	Handle string `json:"handle"`
	// Origin is the machine that sent the request.
	Origin fleet.MachineId `json:"origin"`
	// Request is the id the origin machine gave it.
	Request string `json:"request"`
	// Number is the reply number the message was given here.
	Number int `json:"number"`
	// Delivery is the input-audit id of the send, when one was recorded.
	Delivery string `json:"delivery,omitempty"`
	// Session is the receiving session's id on this machine, the one the
	// watch is read against. A later session under the same name is another
	// one; the driver tells them apart by Instance.
	Session string `json:"session,omitempty"`
	// Runtime is the receiving session's runtime, and Instance the run the
	// watch follows. A later session under the same name is another one.
	Runtime  fleet.RuntimeId `json:"runtime,omitempty"`
	Instance string          `json:"instance,omitempty"`
	// Scan is the driver's own resumable state, opaque here. Cannot is the
	// reason no turn fact can be told at all, empty when a watch was armed.
	Scan   string `json:"scan,omitempty"`
	Cannot string `json:"cannot,omitempty"`
	// Armed is set once the send's outcome was accepted or unknown.
	Armed bool `json:"armed,omitempty"`
	// Reasons are the notices confirmed relayed, and Pending those saved but
	// not yet confirmed. A reason is never in both.
	Reasons []string `json:"reasons,omitempty"`
	Pending []string `json:"pending,omitempty"`
	// Answer is the final text kept when the turn ended.
	Answer    *storedStopAnswer `json:"answer,omitempty"`
	CreatedAt time.Time         `json:"createdAt"`
	CheckedAt time.Time         `json:"checkedAt,omitempty"`
}

// stops reports whether reason was already saved for this watch, in either half.
func (w stopWatch) has(reason string) bool {
	for _, r := range w.Reasons {
		if r == reason {
			return true
		}
	}
	for _, r := range w.Pending {
		if r == reason {
			return true
		}
	}
	return false
}

// stopReasonFinal reports whether a reason closes the request. `session closed`
// closes it (the receiving session's record ended, so no answer can ever come),
// as do finished and failed. The two that do not — waiting and usage limit —
// leave it open.
func stopReasonFinal(reason string) bool {
	return reason == stopReasonClosed || reason == stopReasonFinished || reason == stopReasonFailed
}

// final reports whether a final reason (one that closes the request) was sent.
func (w stopWatch) final() bool {
	for _, r := range w.Reasons {
		if stopReasonFinal(r) {
			return true
		}
	}
	for _, r := range w.Pending {
		if stopReasonFinal(r) {
			return true
		}
	}
	return false
}

type stopDoc struct {
	Watches []*stopWatch `json:"watches"`
}

// stopStore is the durable set of watches on this machine. It is keyed by
// (handle, origin, request): one inbound request, one watch.
type stopStore struct {
	mu      sync.Mutex
	st      *state.Store
	watches map[string]*stopWatch
	now     func() time.Time

	// The loop that reads turn facts. running, closed, wake and done mirror the
	// hold loop (holds.go); restored gates the persisted watches until
	// StartStops, the same way holds wait for StartHolds. due carries each
	// armed watch's next read time, in memory only: a restart re-reads at once,
	// which is the safe direction.
	running  bool
	closed   bool
	restored bool
	wake     chan struct{}
	done     chan struct{}
	poll     time.Duration
	due      map[string]*stopDue
}

// stopDue is one armed watch's next read time and current interval. The
// interval doubles while a watch reads the same thing and the turn is not
// running, and drops back to the minimum once the turn is running or a reason
// is found (muster #718 revision 2). It is not persisted.
type stopDue struct {
	at    time.Time
	every time.Duration
}

func newStopStore() *stopStore {
	return &stopStore{
		watches: map[string]*stopWatch{},
		due:     map[string]*stopDue{},
		wake:    make(chan struct{}, 1),
		now:     time.Now,
	}
}

// stopKey is the map key of a watch. The three parts are concatenated with a
// byte no id ever holds, so two different triples never collide.
func stopKey(handle string, origin fleet.MachineId, request string) string {
	return handle + "\x00" + string(origin) + "\x00" + request
}

func (ss *stopStore) load(st *state.Store) error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.st = st
	var doc stopDoc
	found, err := st.Load(stopStateName, &doc)
	if err != nil || !found {
		return err
	}
	for _, w := range doc.Watches {
		if w != nil && w.Handle != "" && w.Request != "" {
			ss.watches[stopKey(w.Handle, w.Origin, w.Request)] = w
		}
	}
	return nil
}

// stopDocCap bounds the serialized stop document. A watch is small; the one
// field that can grow is a kept answer (up to the driver's 16 KiB each). When
// the document passes this, the oldest answers are dropped first: an old, long
// answer must not crowd out a newer watch (muster #718, revision 2). Watches
// themselves are never dropped — they carry the at-most-once record.
const stopDocCap = 1 << 20

func (ss *stopStore) saveLocked() error {
	if ss.st == nil {
		return nil
	}
	return ss.st.Save(stopStateName, ss.docLocked())
}

// docLocked builds the document under the size bound. The watches are copied, so
// dropping an answer from the document leaves the live watch — and a read within
// this process — untouched.
func (ss *stopStore) docLocked() stopDoc {
	doc := stopDoc{Watches: make([]*stopWatch, 0, len(ss.watches))}
	for _, w := range ss.watches {
		cp := *w
		doc.Watches = append(doc.Watches, &cp)
	}
	sortWatchPointers(doc.Watches) // oldest first
	ss.trimAnswers(&doc)
	return doc
}

// trimAnswers drops the oldest kept answers until the document serializes under
// the bound. It measures the same encoding the store writes, so the bound is the
// stored size. doc.Watches is oldest-first.
func (ss *stopStore) trimAnswers(doc *stopDoc) {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil || len(raw) <= stopDocCap {
		return
	}
	for _, w := range doc.Watches {
		if w.Answer == nil {
			continue
		}
		w.Answer = nil
		if raw, err := json.MarshalIndent(doc, "", "  "); err == nil && len(raw) <= stopDocCap {
			return
		}
	}
}

func (ss *stopStore) persistLocked() {
	if err := ss.saveLocked(); err != nil {
		// The watch is in force for this process either way; the next write
		// carries it. A failed write must not fail the send that armed it.
		log.Printf("stops: could not persist: %v", err)
	}
}

// arm records a watch, or refines an existing one for the same (handle, origin,
// request). The first arm stores the send's shape; a later arm with the same
// request moves only the scan, instance, number and cannot reason.
func (ss *stopStore) arm(w stopWatch) stopWatch {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	key := stopKey(w.Handle, w.Origin, w.Request)
	if have, ok := ss.watches[key]; ok {
		have.Number = w.Number
		have.Delivery = w.Delivery
		have.Runtime = w.Runtime
		have.Instance = w.Instance
		have.Scan = w.Scan
		have.Cannot = w.Cannot
		have.Armed = true
		ss.persistLocked()
		return *have
	}
	w.CreatedAt = ss.now()
	w.Armed = true
	cp := w
	ss.watches[key] = &cp
	// A new watch is read at once.
	ss.due[key] = &stopDue{at: ss.now()}
	ss.persistLocked()
	return cp
}

// disarm drops a watch, reporting whether there was one. It is called when the
// sender is answered, when a final reason was sent, and when the request record
// expires.
func (ss *stopStore) disarm(handle string, origin fleet.MachineId, request string) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	key := stopKey(handle, origin, request)
	if _, ok := ss.watches[key]; !ok {
		return false
	}
	delete(ss.watches, key)
	delete(ss.due, key)
	ss.persistLocked()
	return true
}

// get returns the watch for one request.
func (ss *stopStore) get(handle string, origin fleet.MachineId, request string) (stopWatch, bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if w, ok := ss.watches[stopKey(handle, origin, request)]; ok {
		return *w, true
	}
	return stopWatch{}, false
}

// note saves a reason for a watch before it is relayed, and the new scan and
// answer that came with it. It reports whether the reason was newly added: a
// reason already saved (pending or confirmed) is not added again, which is the
// at-most-once rule. A watch that is not armed records nothing.
//
// A pass that reads nothing new (same scan, no answer, no reason) is not
// written: the loop calls this on every pass and a quiet watch must not rewrite
// the document each time. CheckedAt stays in memory for such a pass.
func (ss *stopStore) note(handle string, origin fleet.MachineId, request, reason, scan string, answer *storedStopAnswer) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	w, ok := ss.watches[stopKey(handle, origin, request)]
	if !ok || !w.Armed {
		return false
	}
	w.CheckedAt = ss.now()
	changed := false
	if scan != w.Scan {
		w.Scan = scan
		changed = true
	}
	if answer != nil && w.Answer == nil {
		w.Answer = answer
		changed = true
	}
	if reason == "" {
		if changed {
			ss.persistLocked()
		}
		return false
	}
	if w.has(reason) {
		if changed {
			ss.persistLocked()
		}
		return false
	}
	w.Pending = append(w.Pending, reason)
	ss.persistLocked()
	return true
}

// sent marks a reason confirmed relayed, moving it out of Pending. It is a
// no-op when the reason was already confirmed.
func (ss *stopStore) sent(handle string, origin fleet.MachineId, request, reason string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	w, ok := ss.watches[stopKey(handle, origin, request)]
	if !ok {
		return
	}
	moved := false
	pending := w.Pending[:0]
	for _, r := range w.Pending {
		if r == reason {
			moved = true
			continue
		}
		pending = append(pending, r)
	}
	w.Pending = pending
	if moved {
		w.Reasons = append(w.Reasons, reason)
		ss.persistLocked()
	}
}

// armedNow returns every armed watch, oldest first.
func (ss *stopStore) armedNow() []stopWatch {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	var out []stopWatch
	for _, w := range ss.watches {
		if w.Armed {
			out = append(out, *w)
		}
	}
	sortWatches(out)
	return out
}

// pendingRelays returns every (handle, origin, request, reason) with a saved but
// unconfirmed reason, oldest watch first. Ordering is by the watch's CreatedAt,
// so a restart relays notices in the order they were made, not in map order.
func (ss *stopStore) pendingRelays() []stopRelay {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	watches := make([]stopWatch, 0, len(ss.watches))
	for _, w := range ss.watches {
		watches = append(watches, *w)
	}
	sortWatches(watches)
	var out []stopRelay
	for _, w := range watches {
		for _, r := range w.Pending {
			out = append(out, stopRelay{Handle: w.Handle, Origin: w.Origin, Request: w.Request, Reason: r})
		}
	}
	return out
}

// stopRelay is one saved-but-unconfirmed notice the relay must (re)send.
type stopRelay struct {
	Handle  string
	Origin  fleet.MachineId
	Request string
	Reason  string
}

// sortWatches orders watches oldest first, then by key so the order is stable.
func sortWatches(ws []stopWatch) {
	sort.SliceStable(ws, func(i, j int) bool {
		a, b := ws[i], ws[j]
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return stopKey(a.Handle, a.Origin, a.Request) < stopKey(b.Handle, b.Origin, b.Request)
	})
}

// sortWatchPointers is sortWatches for the document's pointers.
func sortWatchPointers(ws []*stopWatch) {
	sort.SliceStable(ws, func(i, j int) bool {
		a, b := ws[i], ws[j]
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return stopKey(a.Handle, a.Origin, a.Request) < stopKey(b.Handle, b.Origin, b.Request)
	})
}

// stopPollMin and stopPollMax bound the loop's per-watch read interval. A
// running turn is read at the minimum; a quiet one doubles towards the maximum,
// so a watch that never changes costs almost nothing (muster #718 revision 2).
const (
	stopPollMin = 2 * time.Second
	stopPollMax = 60 * time.Second
)

// armedCountLocked is the number of armed watches. Caller holds mu.
func (ss *stopStore) armedCountLocked() int {
	n := 0
	for _, w := range ss.watches {
		if w.Armed {
			n++
		}
	}
	return n
}

// pendingCountLocked is the number of saved-but-unconfirmed notices.
func (ss *stopStore) pendingCountLocked() int {
	n := 0
	for _, w := range ss.watches {
		n += len(w.Pending)
	}
	return n
}

// seedDue gives every armed watch a due time, so a watch restored from disk is
// read at once rather than after a restart's first backoff.
func (ss *stopStore) seedDue() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	now := ss.now()
	for key, w := range ss.watches {
		if w.Armed {
			if _, ok := ss.due[key]; !ok {
				ss.due[key] = &stopDue{at: now}
			}
		}
	}
}

// advanceDueLocked sets a watch's next read time. fast resets the interval to
// the minimum — the turn is running or a reason was just found — and otherwise
// the interval doubles up to the maximum. Caller holds mu.
func (ss *stopStore) advanceDueLocked(key string, fast bool) {
	d := ss.due[key]
	if d == nil {
		d = &stopDue{}
		ss.due[key] = d
	}
	switch {
	case fast:
		d.every = stopPollMin
	case d.every < stopPollMin:
		d.every = stopPollMin
	default:
		d.every *= 2
		if d.every > stopPollMax {
			d.every = stopPollMax
		}
	}
	d.at = ss.now().Add(d.every)
}

// nextWaitLocked is how long the loop may sleep before the earliest due watch.
// A test poll, when set, caps it so tests run at their own cadence. Caller holds
// mu.
func (ss *stopStore) nextWaitLocked(now time.Time) time.Duration {
	wait := stopPollMax
	for _, d := range ss.due {
		u := d.at.Sub(now)
		if u < 0 {
			u = 0
		}
		if u < wait {
			wait = u
		}
	}
	if ss.poll > 0 && ss.poll < wait {
		wait = ss.poll
	}
	return wait
}

// settled reports whether a watch may be dropped: a final reason is confirmed
// relayed (so the sender was told the request is over) and nothing is left
// pending. A final reason that is pending, or a non-final reason still pending,
// keeps the watch so the relay can finish. A missing watch is settled.
func (ss *stopStore) settled(handle string, origin fleet.MachineId, request string) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	w, ok := ss.watches[stopKey(handle, origin, request)]
	if !ok {
		return true
	}
	if len(w.Pending) > 0 {
		return false
	}
	for _, r := range w.Reasons {
		if stopReasonFinal(r) {
			return true
		}
	}
	return false
}
