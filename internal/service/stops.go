package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"sort"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// Stop notices — muster #718. See
// docs/adr/718-a-session-is-told-when-the-other-stops.md for the decisions. This
// file is the receiving machine's half: the durable watch on each request a
// session was given, and the loop that reads what became of it. What the sending
// machine does with a notice, and the read of the final message, are in
// stopnotice.go.
//
// # One watch per inbound request
//
// A watch is written before the message goes to the driver, and armed when the
// outcome says the message was taken in or may have been. A refused one drops
// it: there is nothing to be told about. A process that stops in between comes
// back to a watch that is not armed, and arms it: that send's outcome is unknown.
//
// A watch ends with an accepted reply, with a reason that closes the request, and
// with the request record itself. The ended watch stays as long as that record,
// because it holds the final message.
//
// # At most once
//
// A reason is saved, with the driver's reading behind it, before it is relayed.
// So a restart in the middle of a relay sends it again rather than losing it, and
// the sending machine, which remembers what it was told, delivers it once.

// stopStateName is this store's document in the state directory.
const stopStateName = "stops"

// The reasons a sender is told: the words on the notice line, and the closed set
// a peer may relay.
const (
	// stopReasonClosed: the receiving session's credential record ended, and not
	// for a paced relaunch.
	stopReasonClosed = "session closed"
	// stopReasonFinished: the turn that took the message ended and no helper of
	// the session still runs.
	stopReasonFinished = "finished"
	// stopReasonFailed: that turn ended in an error.
	stopReasonFailed = "failed"
	// stopReasonWaiting: the session is blocked on a prompt.
	stopReasonWaiting = "waiting for an answer"
	// stopReasonUsageLimit: the session's turn was refused for a usage limit.
	stopReasonUsageLimit = "usage limit"
)

func validStopReason(reason string) bool {
	return stopReasonFinal(reason) || reason == stopReasonWaiting || reason == stopReasonUsageLimit
}

// stopReasonFinal reports whether a reason closes the request: nothing further is
// said about it. The two that do not, waiting and usage limit, leave it open.
func stopReasonFinal(reason string) bool {
	return reason == stopReasonClosed || reason == stopReasonFinished || reason == stopReasonFailed
}

// stopReasons maps a driver's reading to the reasons a sender is told, in order.
// A usage limit comes first: it is a sticky flag, so one pass that sees both the
// limit and the resumed turn's end says both.
func stopReasons(r driver.StopResult) []string {
	var out []string
	if r.Limited || r.State == driver.StopUsageLimit {
		out = append(out, stopReasonUsageLimit)
	}
	switch r.State {
	case driver.StopFinished:
		out = append(out, stopReasonFinished)
	case driver.StopFailed:
		out = append(out, stopReasonFailed)
	}
	return out
}

// storedStopAnswer is the final message kept for a request.
type storedStopAnswer struct {
	Text      string    `json:"text"`
	Truncated bool      `json:"truncated,omitempty"`
	At        time.Time `json:"at"`
}

// The states of a watch.
const (
	// stopPrepared: written before the send, whose outcome is not known yet.
	stopPrepared = "prepared"
	// stopArmed: being watched.
	stopArmed = "armed"
	// stopEnded: nothing more will be read. A reason may still be pending.
	stopEnded = "ended"
)

// stopWatch is one request a session of this machine was given, keyed by the
// machine that sent it and the id it has there.
type stopWatch struct {
	Origin  fleet.MachineId `json:"origin"`
	Request string          `json:"request"`
	State   string          `json:"state"`
	// Handle names the receiving session's credential record: the exact session,
	// whatever it is called now.
	Handle  string          `json:"handle"`
	Runtime fleet.RuntimeId `json:"runtime,omitempty"`
	// Number is what the message is labelled with there, and Delivery the
	// input-audit id of its send.
	Number   int    `json:"number"`
	Delivery string `json:"delivery,omitempty"`
	// Checked says the driver has answered StopCheck for the run being watched:
	// Instance and Scan are its own, Cannot why no turn fact can be told.
	Checked  bool   `json:"checked,omitempty"`
	Instance string `json:"instance,omitempty"`
	Scan     string `json:"scan,omitempty"`
	Cannot   string `json:"cannot,omitempty"`
	// Taken is set once the driver has seen the session take the message.
	Taken bool `json:"taken,omitempty"`
	// Carrying is the id of a session a paced relaunch is closing and starting
	// again: the watch waits for the run that comes back under it.
	Carrying string `json:"carrying,omitempty"`
	// Reasons are the notices the sending machine has, and Pending those saved
	// and not yet handed over, in the order they were found.
	Reasons []string `json:"reasons,omitempty"`
	Pending []string `json:"pending,omitempty"`
	// Answer is the final message, or NoAnswer why there is none.
	Answer    *storedStopAnswer `json:"answer,omitempty"`
	NoAnswer  string            `json:"noAnswer,omitempty"`
	CreatedAt time.Time         `json:"createdAt"`

	// prompt is the prompt the session showed on the last pass. In memory only.
	prompt string
	// read and relay say when the loop next reads this watch and next hands its
	// pending reasons over. In memory only: a restart does both at once.
	read, relay stopDue
}

func (w *stopWatch) key() stopKey { return stopKey{w.Origin, w.Request} }

func (w *stopWatch) has(reason string) bool {
	return slices.Contains(w.Reasons, reason) || slices.Contains(w.Pending, reason)
}

// final reports whether a reason that closes the request was found.
func (w *stopWatch) final() bool {
	return slices.ContainsFunc(w.Reasons, stopReasonFinal) || slices.ContainsFunc(w.Pending, stopReasonFinal)
}

type stopKey struct {
	origin  fleet.MachineId
	request string
}

// The loop reads a watch every stopPollMin while something is happening, and
// twice as seldom on every pass that finds nothing new, up to stopPollMax. A
// request can stay open for as long as its record, and must not keep a listing
// running all that time.
const (
	stopPollMin = 2 * time.Second
	stopPollMax = 60 * time.Second
)

// stopDue is when something is next done, and how long after that again.
type stopDue struct {
	at    time.Time
	every time.Duration
}

// next sets the time of the next pass: at the shortest interval when fast, else
// at twice the last one.
func (d *stopDue) next(now time.Time, fast bool, least, most time.Duration) {
	if fast {
		d.every = least
	} else {
		d.every = min(max(2*d.every, least), most)
	}
	d.at = now.Add(d.every)
}

// stopDocCap bounds the document. What can grow in it is text: the oldest final
// messages are left out first, then the oldest reading states, which only means
// that a restart reads those records from the start. Watches are never dropped:
// they are what keeps a notice from being sent twice.
const stopDocCap = 1 << 20

// stopFlushEvery is how long a new reading state alone may wait to be written.
const stopFlushEvery = 15 * time.Second

// Reports of how a held message ended (muster #739, sentapi.go) wait here too:
// the same loop hands them over, with the same start gate and close.
const (
	// reportRetention matches the sent entry's: after it there is nothing left
	// to tell.
	reportRetention = sentRetention
	// reportsKept bounds the reports waiting; the oldest go first.
	reportsKept = 1000
)

// sentReport is one report waiting to reach the machine of a message's sender.
type sentReport struct {
	Origin  fleet.MachineId  `json:"origin"`
	Message string           `json:"message"`
	Report  fleet.SentReport `json:"report"`
	At      time.Time        `json:"at"`

	// relay says when it is next handed over. In memory only.
	relay stopDue
}

type stopDoc struct {
	Watches []*stopWatch  `json:"watches"`
	Reports []*sentReport `json:"reports,omitempty"`
}

type stopStore struct {
	mu      sync.Mutex
	st      *state.Store
	watches map[stopKey]*stopWatch
	reports []*sentReport
	now     func() time.Time
	least   time.Duration
	most    time.Duration

	// The loop. restored holds it back until StartStops, as the holds wait for
	// StartHolds; ctx ends what it is doing when the service closes.
	running, closed, restored bool
	wake                      chan struct{}
	done                      chan struct{}
	ctx                       context.Context
	cancel                    context.CancelFunc
	// unsaved is set while a reading state is only in memory, savedAt when the
	// document was last written.
	unsaved bool
	savedAt time.Time

	// delivering holds the requests whose notice this machine is writing into
	// their sender right now (stopnotice.go).
	delivering map[string]bool
}

func newStopStore() *stopStore {
	ctx, cancel := context.WithCancel(context.Background())
	return &stopStore{
		watches:    map[stopKey]*stopWatch{},
		now:        time.Now,
		least:      stopPollMin,
		most:       stopPollMax,
		wake:       make(chan struct{}, 1),
		ctx:        ctx,
		cancel:     cancel,
		delivering: map[string]bool{},
	}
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
		if w == nil || w.Request == "" || w.Handle == "" {
			continue
		}
		if w.State == stopPrepared {
			// The process stopped during the send: the message may have arrived.
			w.State = stopArmed
		}
		ss.watches[w.key()] = w
	}
	for _, r := range doc.Reports {
		if r != nil && r.Origin != "" && r.Message != "" {
			ss.reports = append(ss.reports, r)
		}
	}
	ss.expireReportsLocked()
	ss.restored = ss.workLocked()
	return nil
}

// orderedLocked is every watch, oldest first.
func (ss *stopStore) orderedLocked() []*stopWatch {
	out := make([]*stopWatch, 0, len(ss.watches))
	for _, w := range ss.watches {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Request < out[j].Request
	})
	return out
}

func jsonSize(v any) int {
	raw, _ := json.Marshal(v)
	return len(raw)
}

// docLocked is the document within its bound. What is left out of it stays with
// the watch in memory.
func (ss *stopStore) docLocked() stopDoc {
	doc := stopDoc{Watches: ss.orderedLocked(), Reports: ss.reports}
	raw, _ := json.MarshalIndent(doc, "", "  ")
	excess := len(raw) - stopDocCap
	for i := 0; excess > 0 && i < len(doc.Watches); i++ {
		if w := doc.Watches[i]; w.Answer != nil {
			cp := *w
			excess -= jsonSize(w.Answer.Text)
			cp.Answer = nil
			doc.Watches[i] = &cp
		}
	}
	for i := 0; excess > 0 && i < len(doc.Watches); i++ {
		if w := doc.Watches[i]; w.Scan != "" {
			cp := *w
			excess -= jsonSize(w.Scan)
			cp.Scan = ""
			doc.Watches[i] = &cp
		}
	}
	return doc
}

// saveLocked writes the document. A failure is logged: the watch is in force for
// this process either way, and must not fail the send that made it.
func (ss *stopStore) saveLocked() {
	ss.unsaved, ss.savedAt = false, ss.now()
	if ss.st == nil {
		return
	}
	if err := ss.st.Save(stopStateName, ss.docLocked()); err != nil {
		log.Printf("stops: could not persist: %v", err)
	}
}

// prepare writes the watch of a send that is about to be made. A request already
// watched, a repeat of the send, keeps its watch as it is.
func (ss *stopStore) prepare(w stopWatch) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if have := ss.watches[w.key()]; have != nil && have.State != stopEnded {
		return
	}
	w.State, w.CreatedAt = stopPrepared, ss.now()
	ss.watches[w.key()] = &w
	ss.saveLocked()
}

// settle arms the watch of a send the session may have, and drops the one of a
// send it does not. It reports whether the request is watched. A watch an earlier
// attempt armed stays: that attempt may have arrived.
func (ss *stopStore) settle(key stopKey, arrived bool) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	w := ss.watches[key]
	if w == nil {
		return false
	}
	if w.State == stopPrepared {
		if arrived {
			w.State = stopArmed
		} else {
			delete(ss.watches, key)
		}
		ss.saveLocked()
	}
	return w.State == stopArmed
}

// end stops a watch without a notice, and drops the ones still pending.
func (ss *stopStore) end(key stopKey, noAnswer string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	w := ss.watches[key]
	if w == nil || (w.State == stopEnded && len(w.Pending) == 0) {
		return
	}
	w.State, w.Pending, w.Scan = stopEnded, nil, ""
	if w.Answer == nil && w.NoAnswer == "" {
		w.NoAnswer = noAnswer
	}
	ss.saveLocked()
}

func (ss *stopStore) forget(key stopKey) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.watches[key] != nil {
		delete(ss.watches, key)
		ss.saveLocked()
	}
}

// get returns the watch of one request.
func (ss *stopStore) get(key stopKey) (stopWatch, bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if w := ss.watches[key]; w != nil {
		return *w, true
	}
	return stopWatch{}, false
}

// change edits an armed watch and saves it.
func (ss *stopStore) change(key stopKey, edit func(*stopWatch)) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if w := ss.watches[key]; w != nil && w.State == stopArmed {
		edit(w)
		ss.saveLocked()
	}
}

// note records what a pass found: the driver's reading, and the reasons to tell
// the sender that were not told yet. A reason that closes the request ends the
// watch, and nothing is added after it.
func (ss *stopStore) note(key stopKey, reasons []string, read *driver.StopResult) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	w := ss.watches[key]
	if w == nil || w.State != stopArmed {
		return
	}
	must := false
	if read != nil {
		if read.Scan != w.Scan {
			w.Scan, ss.unsaved = read.Scan, true
		}
		if !w.Taken && read.State != driver.StopWaiting && read.State != driver.StopUnknown {
			w.Taken, must = true, true
		}
	}
	for _, reason := range reasons {
		if w.has(reason) {
			continue
		}
		w.Pending, must = append(w.Pending, reason), true
		w.relay = stopDue{}
		if !stopReasonFinal(reason) {
			continue
		}
		w.State, w.Scan, w.Carrying = stopEnded, "", ""
		if read != nil && read.Answer != nil {
			w.Answer = &storedStopAnswer{Text: read.Answer.Text, Truncated: read.Answer.Truncated, At: ss.now()}
		} else if read != nil {
			w.NoAnswer = read.NoAnswer
		}
		break
	}
	if must || (ss.unsaved && ss.now().Sub(ss.savedAt) >= stopFlushEvery) {
		ss.saveLocked()
	}
}

// sent records that the sending machine has a reason.
func (ss *stopStore) sent(key stopKey, reason string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	w := ss.watches[key]
	if w == nil || !slices.Contains(w.Pending, reason) {
		return
	}
	w.Pending = slices.DeleteFunc(slices.Clone(w.Pending), func(r string) bool { return r == reason })
	w.Reasons = append(w.Reasons, reason)
	ss.saveLocked()
}

func (ss *stopStore) expireReportsLocked() {
	cutoff := ss.now().Add(-reportRetention)
	ss.reports = slices.DeleteFunc(ss.reports, func(r *sentReport) bool { return r.At.Before(cutoff) })
	if over := len(ss.reports) - reportsKept; over > 0 {
		ss.reports = slices.Delete(ss.reports, 0, over)
	}
}

// queueReport records how a held message of a peer's session ended, in place of
// anything queued for it before.
func (ss *stopStore) queueReport(origin fleet.MachineId, message string, report fleet.SentReport) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.reports = slices.DeleteFunc(ss.reports, func(r *sentReport) bool {
		return r.Origin == origin && r.Message == message
	})
	ss.reports = append(ss.reports, &sentReport{Origin: origin, Message: message, Report: report, At: ss.now()})
	ss.expireReportsLocked()
	ss.saveLocked()
}

// dueReports is every report that is due, oldest first.
func (ss *stopStore) dueReports() []*sentReport {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.expireReportsLocked()
	now := ss.now()
	var due []*sentReport
	for _, r := range ss.reports {
		if !now.Before(r.relay.at) {
			due = append(due, r)
		}
	}
	return due
}

// dropReport removes r, unless a newer report of the same message took its place.
func (ss *stopStore) dropReport(r *sentReport) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	n := len(ss.reports)
	ss.reports = slices.DeleteFunc(ss.reports, func(x *sentReport) bool { return x == r })
	if len(ss.reports) != n {
		ss.saveLocked()
	}
}

func (ss *stopStore) delayReport(r *sentReport) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	r.relay.next(ss.now(), false, ss.least, ss.most)
}

// workLocked reports whether the loop has anything to do.
func (ss *stopStore) workLocked() bool {
	if len(ss.reports) > 0 {
		return true
	}
	for _, w := range ss.watches {
		if w.State == stopArmed || len(w.Pending) > 0 {
			return true
		}
	}
	return false
}

// armed is every watch being read, oldest first, and dueRuntimes the runtimes at
// least one of them is due on.
func (ss *stopStore) armed() (all []stopWatch, dueRuntimes map[fleet.RuntimeId]bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	now := ss.now()
	dueRuntimes = map[fleet.RuntimeId]bool{}
	for _, w := range ss.orderedLocked() {
		if w.State != stopArmed {
			continue
		}
		all = append(all, *w)
		if !now.Before(w.read.at) {
			dueRuntimes[w.Runtime] = true
		}
	}
	return all, dueRuntimes
}

// passed sets when a watch is read next.
func (ss *stopStore) passed(key stopKey, fast bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if w := ss.watches[key]; w != nil {
		w.read.next(ss.now(), fast, ss.least, ss.most)
	}
}

// waitLocked is how long nothing is due.
func (ss *stopStore) waitLocked() time.Duration {
	now, wait := ss.now(), ss.most
	for _, r := range ss.reports {
		wait = min(wait, r.relay.at.Sub(now))
	}
	for _, w := range ss.watches {
		if w.State == stopArmed {
			wait = min(wait, w.read.at.Sub(now))
		}
		if len(w.Pending) > 0 {
			wait = min(wait, w.relay.at.Sub(now))
		}
	}
	return max(wait, 0)
}

// ---------------------------------------------------------------------------
// Arming
// ---------------------------------------------------------------------------

// noStopFacts is why a runtime that keeps no turn facts can only say when the
// session closes.
const noStopFacts = "this session's runtime cannot say when a turn ends: only the session's close is told"

// maxNoticeReason bounds a noticeReason a peer sends.
const maxNoticeReason = 512

// prepareStop writes the watch of a numbered message before it is sent, and says
// on its receipt that a notice will come.
func (s *Service) prepareStop(ctx context.Context, d driver.Driver, runtime fleet.RuntimeId, id, delivery string, sr sendRequest) {
	if sr.watched == (stopKey{}) {
		return
	}
	w := stopWatch{Origin: sr.watched.origin, Request: sr.watched.request, Handle: sr.target,
		Runtime: runtime, Number: sr.number, Delivery: delivery}
	s.checkStop(ctx, d, id, &w)
	sr.reply.Notice, sr.reply.NoticeReason = true, w.Cannot
	s.stops.prepare(w)
}

// checkStop asks the driver what a watch on the session starts from. An answer
// that did not come leaves the watch to ask again.
func (s *Service) checkStop(ctx context.Context, d driver.Driver, id string, w *stopWatch) {
	sp, ok := d.(driver.StopPoller)
	if !ok {
		w.Checked, w.Cannot = true, noStopFacts
		return
	}
	check, cannot, err := sp.StopCheck(ctx, fleet.SessionRef{Machine: s.self, ID: id})
	if err != nil {
		return
	}
	w.Checked, w.Cannot, w.Instance = true, cannot, check.Instance
	if w.Scan == "" {
		w.Scan = check.Scan
	}
}

// settleStop arms or drops the watch once the send's outcome is known, and says
// on the receipt which.
func (s *Service) settleStop(sr sendRequest, arrived bool) {
	if sr.watched == (stopKey{}) {
		return
	}
	if !s.stops.settle(sr.watched, arrived) {
		sr.reply.Notice, sr.reply.NoticeReason = false, ""
		return
	}
	s.kickStops()
}

// watchOf finds the request a held message carries.
func (s *Service) watchOf(h holdRecord) (stopKey, bool) {
	if h.TargetHandle == "" || h.replyNumber() == 0 {
		return stopKey{}, false
	}
	// By number alone: a paced relaunch may have moved the record to the new
	// session before the message has followed it (muster #766).
	rec, ok := s.requests.numbered(h.replyNumber())
	return stopKey{rec.Origin, rec.Request}, ok
}

// stopUndelivered ends the watch of a held message that expired, was refused or
// was cancelled: it never reached the session, whose stops are then none of the
// sender's.
func (s *Service) stopUndelivered(h holdRecord) {
	if key, ok := s.watchOf(h); ok {
		s.stops.end(key, "the message was never delivered")
	}
}

// ---------------------------------------------------------------------------
// The loop
// ---------------------------------------------------------------------------

// kickStops makes sure the loop is running and awake.
func (s *Service) kickStops() {
	ss := s.stops
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.closed || ss.restored {
		return
	}
	select {
	case ss.wake <- struct{}{}:
	default:
	}
	if ss.running || !ss.workLocked() {
		return
	}
	ss.running, ss.done = true, make(chan struct{})
	go s.stopLoop()
}

// StartStops starts reading the watches a previous run stored (muster #718). Call
// it after StartHolds, for the same reason: a pass lists the runtimes, and a
// listing made before the startup reconcile holds its baseline says nothing about
// which sessions have closed.
func (s *Service) StartStops() {
	s.stops.mu.Lock()
	s.stops.restored = false
	s.stops.mu.Unlock()
	s.kickStops()
}

// stopStops ends the loop and waits for it, so no state write is in flight after
// Close.
func (s *Service) stopStops() {
	ss := s.stops
	ss.mu.Lock()
	ss.closed = true
	done := ss.done
	ss.mu.Unlock()
	ss.cancel()
	if done != nil {
		<-done
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.unsaved {
		ss.saveLocked()
	}
}

// stopLoop reads and relays until no watch is armed and no notice is pending; the
// next send starts it again.
func (s *Service) stopLoop() {
	ss := s.stops
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		s.readStops(ss.ctx)
		s.relayStops(ss.ctx)
		s.relayReports(ss.ctx)
		ss.mu.Lock()
		// Deciding to stop and recording it are one critical section, so a kick
		// after an arm is either seen here or starts the next loop.
		if ss.closed || !ss.workLocked() {
			ss.running = false
			close(ss.done)
			ss.mu.Unlock()
			return
		}
		wait := ss.waitLocked()
		ss.mu.Unlock()
		timer.Reset(wait)
		select {
		case <-timer.C:
		case <-ss.wake:
			timer.Stop()
		case <-ss.ctx.Done():
		}
	}
}

// readStops makes one pass over the watches. Every runtime with a due watch is
// listed once, and every watch of that runtime is looked at, so a session that
// closed is noticed whatever its own watch was waiting for.
func (s *Service) readStops(ctx context.Context) {
	ss := s.stops
	creds := s.sessionCredentialStore()
	watches, due := ss.armed()
	byRuntime := map[fleet.RuntimeId][]stopWatch{}
	for _, w := range watches {
		if !due[w.Runtime] {
			continue
		}
		answered, known := s.requests.inboundState(w.key().origin, w.Request)
		switch {
		case !known:
			// The request record expired or was dropped, and the watch with it.
			ss.forget(w.key())
		case answered:
			ss.end(w.key(), stopReplied)
		case creds == nil:
			// Without credentials no session can be told from another.
			ss.passed(w.key(), false)
		default:
			byRuntime[w.Runtime] = append(byRuntime[w.Runtime], w)
		}
	}
	for runtime, watches := range byRuntime {
		if ctx.Err() != nil {
			return
		}
		s.readRuntimeStops(ctx, runtime, watches)
	}
}

// stopReplied is why a request that was answered has no final message.
const stopReplied = "the session replied to this request: its reply is the answer"

// readRuntimeStops reads the watches of one runtime against one listing of it.
func (s *Service) readRuntimeStops(ctx context.Context, runtime fleet.RuntimeId, watches []stopWatch) {
	ss, creds := s.stops, s.sessionCredentialStore()
	rows, _ := s.reconcileRuntime(driver.WithPassReason(ctx, driver.PassHold), fleet.Request{}, runtime, 0)
	now := ss.now()
	bySession := map[string][]stopWatch{}
	for _, w := range watches {
		id, open := creds.Resolve(w.Handle)
		if w.Carrying != "" {
			if s.relaunch.markedID(w.Carrying) {
				ss.passed(w.key(), true)
				continue
			}
			if !open {
				if handle, ok := creds.HandleOf(runtime, w.Carrying); ok {
					// The session is back, with another credential.
					ss.change(w.key(), func(w *stopWatch) {
						w.Handle, w.Carrying, w.Checked = handle, "", false
					})
					w.Handle, w.Carrying, w.Checked = handle, "", false
					id, open = creds.Resolve(handle)
				}
			} else {
				ss.change(w.key(), func(w *stopWatch) { w.Carrying = "" })
			}
		}
		if !open {
			ss.note(w.key(), []string{stopReasonClosed}, nil)
			continue
		}
		if now.Before(w.read.at) {
			continue
		}
		bySession[id.ID] = append(bySession[id.ID], w)
	}
	for id, watches := range bySession {
		var row *fleet.Session
		if i := slices.IndexFunc(rows, func(r fleet.Session) bool { return r.ID == id }); i >= 0 {
			row = &rows[i]
		}
		s.readSessionStops(ctx, runtime, id, row, watches)
	}
}

// readSessionStops asks the driver about one session's watches and notes what it
// says. row is the session's listing, nil when there is none to go by.
func (s *Service) readSessionStops(ctx context.Context, runtime fleet.RuntimeId, id string, row *fleet.Session, watches []stopWatch) {
	ss := s.stops
	d, _, _, resErr := s.resolveSessionDriver(ctx, fleet.Request{}, s.self, id, runtime, 0)
	if resErr != nil {
		for _, w := range watches {
			ss.passed(w.key(), false)
		}
		return
	}
	ctx, cancel := context.WithTimeout(ctx, effectiveDeadline(d.Capabilities().DeadlineMs, 0))
	defer cancel()
	results := s.pollStops(ctx, d, id, watches)
	for _, w := range watches {
		read, ok := results[w.key()]
		if !ok {
			ss.passed(w.key(), false)
			continue
		}
		reasons := stopReasons(read)
		taken := w.Taken || (read.State != driver.StopWaiting && read.State != driver.StopUnknown)
		prompt := ""
		if row != nil && taken {
			switch st := row.State; {
			case st.Status == fleet.StatusQuotaBlocked:
				reasons = append([]string{stopReasonUsageLimit}, reasons...)
			case st.Status == fleet.StatusWaitingInput && st.WaitingOn == fleet.WaitingPrompt:
				prompt = promptKey(st.Prompt)
				// The same prompt on two passes: one may be answered at once.
				if prompt == w.prompt {
					reasons = append([]string{stopReasonWaiting}, reasons...)
				}
			}
		}
		ss.note(w.key(), reasons, &read)
		// A running turn whose session is at rest, with a helper that may run for
		// days or cut short by a person, is looked at less and less often.
		fast := read.State == driver.StopRunning && row == nil
		if row != nil {
			fast = row.State.Status == fleet.StatusWorking || row.State.Status == fleet.StatusStarting ||
				(prompt != "" && prompt != w.prompt)
		}
		ss.mu.Lock()
		if live := ss.watches[w.key()]; live != nil {
			live.prompt = prompt
		}
		ss.mu.Unlock()
		ss.passed(w.key(), fast)
	}
}

// promptKey tells one prompt from another.
func promptKey(p *fleet.SessionPrompt) string {
	raw, _ := json.Marshal(p)
	return "prompt " + string(raw)
}

// pollStops reads the turn facts of one session's watches. A watch missing from
// the answer could not be read, or has no turn facts at all.
func (s *Service) pollStops(ctx context.Context, d driver.Driver, id string, watches []stopWatch) map[stopKey]driver.StopResult {
	out := map[stopKey]driver.StopResult{}
	byInstance := map[string][]stopWatch{}
	for _, w := range watches {
		if !w.Checked {
			s.checkStop(ctx, d, id, &w)
			if !w.Checked {
				continue
			}
			s.stops.change(w.key(), func(have *stopWatch) {
				have.Checked, have.Cannot, have.Instance, have.Scan = true, w.Cannot, w.Instance, w.Scan
			})
		}
		if w.Cannot == "" {
			byInstance[w.Instance] = append(byInstance[w.Instance], w)
		}
	}
	sp, ok := d.(driver.StopPoller)
	if !ok {
		return out
	}
	for instance, watches := range byInstance {
		ask := make([]driver.StopWatch, len(watches))
		for i, w := range watches {
			ask[i] = driver.StopWatch{Number: w.Number, Delivery: w.Delivery, Scan: w.Scan,
				Own: s.requests.ownNumbers(w.Origin, w.Request, w.Number)}
		}
		results, err := sp.StopPoll(ctx, fleet.SessionRef{Machine: s.self, ID: id}, instance, ask)
		if err != nil {
			if !errors.Is(err, fleet.ErrNoSuchSession) && ctx.Err() == nil {
				log.Printf("stops: could not read the turns of session %q: %v", id, err)
			}
			continue
		}
		for _, r := range results {
			if i := slices.IndexFunc(watches, func(w stopWatch) bool { return w.Number == r.Number }); i >= 0 {
				out[watches[i].key()] = r
			}
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Closing and relaunching
// ---------------------------------------------------------------------------

// watchesOf is every armed watch of the session now at (runtime, id).
func (s *Service) watchesOf(runtime fleet.RuntimeId, id string) []stopWatch {
	handle, ok := s.sessionCredentialStore().HandleOf(runtime, id)
	if !ok {
		return nil
	}
	all, _ := s.stops.armed()
	return slices.DeleteFunc(all, func(w stopWatch) bool { return w.Handle != handle })
}

// readBeforeClose reads a session's turn facts while it is still there, so a turn
// that had already ended is told as that and not as a close.
func (s *Service) readBeforeClose(ctx context.Context, d driver.Driver, runtime fleet.RuntimeId, id string) {
	watches := s.watchesOf(runtime, id)
	if len(watches) == 0 {
		return
	}
	for key, read := range s.pollStops(ctx, d, id, watches) {
		s.stops.note(key, stopReasons(read), &read)
	}
}

// readStopsNow makes the loop look at a runtime's watches at once.
func (s *Service) readStopsNow(runtime fleet.RuntimeId) {
	ss := s.stops
	ss.mu.Lock()
	for _, w := range ss.watches {
		if w.Runtime == runtime {
			w.read = stopDue{}
		}
	}
	ss.mu.Unlock()
	s.kickStops()
}

// carryStops keeps a session's watches for the run a paced relaunch starts in its
// place.
func (s *Service) carryStops(runtime fleet.RuntimeId, id string) {
	for _, w := range s.watchesOf(runtime, id) {
		s.stops.change(w.key(), func(w *stopWatch) { w.Carrying = id })
	}
}

// landStops ends a carry: now is the id the session came back under, empty when it
// did not come back. The loop does the rest.
func (s *Service) landStops(runtime fleet.RuntimeId, id, now string) {
	all, _ := s.stops.armed()
	for _, w := range all {
		if w.Runtime == runtime && w.Carrying == id {
			s.stops.change(w.key(), func(w *stopWatch) { w.Carrying = now })
		}
	}
	s.readStopsNow(runtime)
}

// renumberStop follows a message that waited through a relaunch: the new run has
// another credential, and the message may have another number.
func (s *Service) renumberStop(origin fleet.MachineId, request, handle string, number int) {
	s.stops.change(stopKey{origin, request}, func(w *stopWatch) {
		w.Handle, w.Number, w.Carrying, w.Checked = handle, number, "", false
	})
}
