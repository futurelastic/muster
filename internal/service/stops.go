package service

import (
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

// stopReasonState maps a driver's reading of a message to the reason a sender
// is told, and whether that reason is final (the request is closed with it). A
// running or unknown reading names no reason: nothing is said.
func stopReasonState(s driver.StopState) (reason string, closed, ok bool) {
	switch s {
	case driver.StopFinished:
		return stopReasonFinished, true, true
	case driver.StopFailed:
		return stopReasonFailed, true, true
	case driver.StopUsageLimit:
		return stopReasonUsageLimit, false, true
	case driver.StopWaiting:
		return stopReasonWaiting, false, true
	default:
		// StopRunning and StopUnknown say nothing at all: the turn is still
		// going, or the driver cannot tell.
		return "", false, false
	}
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

// stopReasonFinal reports whether a reason closes the request. The two that do
// not — waiting and usage limit — leave it open.
func stopReasonFinal(reason string) bool {
	return reason == stopReasonFinished || reason == stopReasonFailed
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
}

func newStopStore() *stopStore {
	return &stopStore{watches: map[string]*stopWatch{}, now: time.Now}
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

func (ss *stopStore) saveLocked() error {
	if ss.st == nil {
		return nil
	}
	doc := stopDoc{Watches: make([]*stopWatch, 0, len(ss.watches))}
	for _, w := range ss.watches {
		doc.Watches = append(doc.Watches, w)
	}
	return ss.st.Save(stopStateName, doc)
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
// unconfirmed reason, oldest watch first.
func (ss *stopStore) pendingRelays() []stopRelay {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	var out []stopRelay
	for _, w := range ss.watches {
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
