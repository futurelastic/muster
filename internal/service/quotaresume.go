package service

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"slices"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// Resuming the sessions a usage limit cut off — muster #623.
//
// The driver knows which sessions the runtime refused and keeps the claim that
// stops one being sent to twice (driver.QuotaResumer). Everything else is here,
// because holds, labels, the audit and events are the service's.
//
// # A run
//
// One run per (runtime, credential). It sends to ONE session first, the probe,
// and to nobody else until that session's record shows an answer: the reset time
// says when asking is reasonable, never that the account serves again. Once the
// probe is answered the rest follow, at most resumePaceMax in any
// resumePaceWindow per runtime. A refusal anywhere ends the run.
//
// # What it never does
//
// It never creates a hold: a "continue" delivered hours later could land after
// the person already continued. It sends only to a session that reads
// quota_blocked, with no prompt, no unsent text, no waiting send and no `done`
// label. It never answers a dialog; what a machine set to accountChanged:
// "continue" answers is accountchanged.go's (muster #735).
//
// # Who may start and stop a run
//
// The setting starts automatic runs, and turning it off ends one a previous
// process left unfinished: `quota` is read at start and there is no cancel call,
// so that is the only way to stop a run. A run a person asked for goes on. A
// call that finds an automatic run makes it the person's.
//
// # Durability
//
// What a run is about to do is written before it does it, and the claim is on
// disk before the send. A restart therefore costs at most the resume of a
// session that was claimed and not sent to, never a second send.

const (
	resumeStateName = "quota-resume"
	// resumeTick is how often an active run reads its verdicts.
	resumeTick = 5 * time.Second
	// resumeScanEvery is the automatic trigger's look at the cut-offs, and
	// resumeListEvery the listing it takes so that a machine with no client
	// watching still finds a block.
	resumeScanEvery = time.Minute
	resumeListEvery = 5 * time.Minute
	// resumeDueAfter is how long past its own reset time a cut-off waits, the
	// same grace after which a block reads reset_due.
	resumeDueAfter = 2 * time.Minute
	// resumeBlockAge is how old a reset_due block must be before the automatic
	// trigger sends into it: the floor that stops a send loop when the clock
	// disagrees with the text.
	resumeBlockAge = 15 * time.Minute
	// resumeAutoWindow is how long after the reference time a cut-off is still
	// resumed by itself; resumeManualWindow how far back a person's call
	// reaches.
	resumeAutoWindow   = 24 * time.Hour
	resumeManualWindow = 8 * 24 * time.Hour
	// resumeProbeWait is how long a send may go without a verdict.
	resumeProbeWait = 10 * time.Minute
	// The wait before the automatic trigger tries again after a probe that
	// gave no verdict.
	resumeBackoffFirst = 15 * time.Minute
	resumeBackoffMax   = 4 * time.Hour
	// The pace, per runtime.
	resumePaceMax    = 4
	resumePaceWindow = 25 * time.Second
	// The send states not yet settled.
	resumeSending = "sending"
)

// resumeDoc is the persisted form.
type resumeDoc struct {
	Entries []*resumeEntry `json:"entries"`
}

// resumeEntry is what is kept for one credential of one runtime.
type resumeEntry struct {
	Runtime    fleet.RuntimeId `json:"runtime"`
	Credential string          `json:"credential"`
	// Limit is the newest usage limit known on this credential. It is separate
	// from the run, so it survives the block clearing, the run ending and a
	// restart.
	Limit *resumeLimit `json:"limit,omitempty"`
	// Run is the active run, or the last finished one, kept to be read.
	Run *resumeRun `json:"run,omitempty"`
	// RetryAt and Backoff hold the automatic trigger off after a probe that
	// gave no verdict.
	RetryAt time.Time     `json:"retryAt,omitzero"`
	Backoff time.Duration `json:"backoff,omitempty"`
}

// resumeLimit is one usage limit as it has developed: every refusal within a
// day of the last known reset belongs to the same one.
type resumeLimit struct {
	Since    time.Time `json:"since"`
	ResetsAt time.Time `json:"resetsAt"`
}

type resumeRun struct {
	ID         string                   `json:"id"`
	Trigger    fleet.QuotaResumeTrigger `json:"trigger"`
	Principal  string                   `json:"principal,omitempty"`
	Phase      fleet.QuotaResumePhase   `json:"phase"`
	Reason     string                   `json:"reason,omitempty"`
	StartedAt  time.Time                `json:"startedAt"`
	EndedAt    time.Time                `json:"endedAt,omitzero"`
	Eligible   int                      `json:"eligible"`
	Probe      string                   `json:"probe,omitempty"`
	ProbeAt    time.Time                `json:"probeAt,omitzero"`
	AnsweredAt time.Time                `json:"answeredAt,omitzero"` // when the probe was answered
	Sends      []*resumeSend            `json:"sends,omitempty"`
	Skipped    map[string]string        `json:"skipped,omitempty"` // id → the latest reason

	// prev is the run this automatic one replaced, put back if it reaches
	// nobody: a reader keeps the last run that did something.
	prev *resumeRun
}

type resumeSend struct {
	ID      string        `json:"session"`
	Refusal time.Time     `json:"refusal"`
	At      time.Time     `json:"at"`
	Role    string        `json:"role"`
	State   string        `json:"state"`
	Outcome fleet.Outcome `json:"outcome,omitempty"`
}

func (r *resumeRun) active() bool { return r != nil && r.Phase != fleet.QuotaResumeDone }

func (r *resumeRun) send(id string) *resumeSend {
	for _, s := range r.Sends {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// quotaResumer holds the runs and the loop that walks them.
type quotaResumer struct {
	// stepMu keeps one pass of the loop at a time. A call that takes an
	// automatic run over takes it too, so a pass never sees a run change under
	// it. No other call waits for a pass.
	stepMu sync.Mutex

	// mu guards everything below. It is never held across a driver call.
	mu      sync.Mutex
	mode    fleet.QuotaResumeMode
	text    string
	st      *state.Store
	entries []*resumeEntry
	saved   []byte
	// lastList is when each runtime was last listed for this.
	lastList map[fleet.RuntimeId]time.Time
	// paced is each runtime's recent send times. It is separate from the runs,
	// so a run replaced within the window does not free its slots.
	paced map[fleet.RuntimeId][]time.Time

	now func() time.Time
	// manual stops the loop from starting; a test steps it by hand.
	manual  bool
	running bool
	closed  bool
	wake    chan struct{}
	done    chan struct{}
}

func newQuotaResumer() *quotaResumer {
	return &quotaResumer{
		mode:     fleet.QuotaResumeOff,
		text:     fleet.DefaultQuotaResumeText,
		lastList: map[fleet.RuntimeId]time.Time{},
		paced:    map[fleet.RuntimeId][]time.Time{},
		now:      time.Now,
		wake:     make(chan struct{}, 1),
	}
}

// SetQuotaResume is the machine's `quota` settings (muster #623). Call it at
// start, before ResumeQuota. An empty text keeps the default.
func (s *Service) SetQuotaResume(mode fleet.QuotaResumeMode, text string) {
	qr := s.quotaResume
	qr.mu.Lock()
	defer qr.mu.Unlock()
	if mode == fleet.QuotaResumeOn {
		qr.mode = mode
	} else {
		qr.mode = fleet.QuotaResumeOff
	}
	if text != "" {
		qr.text = text
	}
}

// load adopts the persisted runs and limits. An active run goes on from where
// its document says it was.
func (qr *quotaResumer) load(st *state.Store) error {
	qr.mu.Lock()
	defer qr.mu.Unlock()
	qr.st = st
	var doc resumeDoc
	found, err := st.Load(resumeStateName, &doc)
	if err != nil || !found {
		return err
	}
	for _, e := range doc.Entries {
		if e == nil || e.Runtime == "" {
			continue
		}
		qr.entries = append(qr.entries, e)
		if e.Run == nil {
			continue
		}
		for _, send := range e.Run.Sends {
			// A send the last process was making may have been written: it
			// is waited for like any other, and never made again.
			if send.State == resumeSending {
				send.State = fleet.QuotaSessionSent
			}
			qr.paced[e.Runtime] = append(qr.paced[e.Runtime], send.At)
		}
	}
	return nil
}

// saveLocked writes the document unless it is what was last written. A run that
// reached nobody is kept in memory, for a reader, and never written; nor is an
// automatic run before its first send, which a restart would start again.
func (qr *quotaResumer) saveLocked() error {
	if qr.st == nil {
		return nil
	}
	doc := resumeDoc{}
	for _, e := range qr.entries {
		c := *e
		if r := c.Run; r != nil && len(r.Sends) == 0 {
			switch {
			case r.Reason == fleet.QuotaResumeNothingSent:
				c.Run = nil
			case r.active() && r.Trigger == fleet.QuotaResumeAuto:
				c.Run = r.prev
			}
		}
		if c.Run == nil && c.Limit == nil && c.RetryAt.IsZero() {
			continue
		}
		doc.Entries = append(doc.Entries, &c)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if bytes.Equal(raw, qr.saved) {
		return nil
	}
	if err := qr.st.Save(resumeStateName, doc); err != nil {
		return err
	}
	qr.saved = raw
	return nil
}

// update applies f under the lock and writes the result.
func (qr *quotaResumer) update(f func()) error {
	qr.mu.Lock()
	defer qr.mu.Unlock()
	f()
	err := qr.saveLocked()
	if err != nil {
		log.Printf("muster: quota resume: could not persist the runs: %v (#623)", err)
	}
	return err
}

func (qr *quotaResumer) entryLocked(rt fleet.RuntimeId, credential string) *resumeEntry {
	for _, e := range qr.entries {
		if e.Runtime == rt && e.Credential == credential {
			return e
		}
	}
	e := &resumeEntry{Runtime: rt, Credential: credential}
	qr.entries = append(qr.entries, e)
	return e
}

func (qr *quotaResumer) anyActiveLocked() bool {
	for _, e := range qr.entries {
		if e.Run.active() {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// The loop
// ---------------------------------------------------------------------------

// ResumeQuota starts the loop: for the automatic trigger, and for any run a
// previous process left unfinished. Call it once the drivers are registered and
// reconciled.
func (s *Service) ResumeQuota() { s.kickQuotaResume() }

func (s *Service) kickQuotaResume() {
	qr := s.quotaResume
	qr.mu.Lock()
	defer qr.mu.Unlock()
	if qr.manual || qr.closed || (qr.mode != fleet.QuotaResumeOn && !qr.anyActiveLocked()) {
		return
	}
	select {
	case qr.wake <- struct{}{}:
	default:
	}
	if qr.running {
		return
	}
	qr.running = true
	qr.done = make(chan struct{})
	go s.quotaResumeLoop()
}

// StopQuotaResume ends the loop and waits for the pass in progress: from here
// nothing more is sent. A process stopping calls it before it takes anything
// down; Close calls it too.
func (s *Service) StopQuotaResume() {
	qr := s.quotaResume
	qr.mu.Lock()
	qr.closed = true
	done, running := qr.done, qr.running
	qr.mu.Unlock()
	select {
	case qr.wake <- struct{}{}:
	default:
	}
	if running && done != nil {
		<-done
	}
}

func (s *Service) quotaResumeLoop() {
	qr := s.quotaResume
	qr.mu.Lock()
	done := qr.done
	qr.mu.Unlock()
	defer close(done)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
		case <-qr.wake:
		}
		qr.mu.Lock()
		closed := qr.closed
		qr.mu.Unlock()
		if !closed {
			s.quotaResumeStep(context.Background())
		}
		qr.mu.Lock()
		active := qr.anyActiveLocked()
		if qr.closed || (qr.mode != fleet.QuotaResumeOn && !active) {
			qr.running = false
			qr.mu.Unlock()
			return
		}
		qr.mu.Unlock()
		wait := resumeScanEvery
		if active {
			wait = resumeTick
		}
		timer.Reset(wait)
	}
}

// resumable is every local runtime whose driver can be resumed, in name order.
func (s *Service) resumable() []resumeRuntime {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []resumeRuntime
	for _, rt := range slices.Sorted(maps.Keys(s.local)) {
		if q, ok := s.local[rt].(driver.QuotaResumer); ok {
			out = append(out, resumeRuntime{rt, s.local[rt], q})
		}
	}
	return out
}

type resumeRuntime struct {
	id fleet.RuntimeId
	d  driver.Driver
	q  driver.QuotaResumer
}

// stopping reports that the process is going down: nothing more is sent.
func (qr *quotaResumer) stopping() bool {
	qr.mu.Lock()
	defer qr.mu.Unlock()
	return qr.closed
}

// quotaResumeStep is one pass: the automatic trigger when its time has come,
// then every active run.
func (s *Service) quotaResumeStep(ctx context.Context) {
	qr := s.quotaResume
	qr.stepMu.Lock()
	defer qr.stepMu.Unlock()
	ctx = driver.WithPassReason(ctx, driver.PassResume)
	// Before anything is sent, and before anything that can return early.
	qr.endAutoRunsIfOff()
	if reconciling, _ := s.Reconciling(); reconciling {
		return
	}
	for _, rt := range s.resumable() {
		s.scanForResume(ctx, rt)
		qr.mu.Lock()
		var active []*resumeEntry
		for _, e := range qr.entries {
			if e.Runtime == rt.id && e.Run.active() {
				active = append(active, e)
			}
		}
		qr.mu.Unlock()
		for _, e := range active {
			s.stepResumeRun(ctx, rt, e)
		}
	}
}

// endAutoRunsIfOff ends every unfinished automatic run when the setting is not
// `on`. Only a run a previous process saved can be one: with the setting off
// none is started.
func (qr *quotaResumer) endAutoRunsIfOff() {
	_ = qr.update(func() {
		if qr.mode == fleet.QuotaResumeOn {
			return
		}
		for _, e := range qr.entries {
			if r := e.Run; r.active() && r.Trigger == fleet.QuotaResumeAuto {
				r.Phase, r.Reason, r.EndedAt, r.Probe = fleet.QuotaResumeDone, fleet.QuotaResumeSettingOff, qr.now(), ""
				r.prev = nil
			}
		}
	})
}

// relist takes a full listing, which is what moves the driver's facts: a new
// refusal into a cut-off and a block, an answered probe into a cleared block. It
// asks the driver, never the service's cached listing. Unfiltered, because a
// driver filters before it settles a credential's block.
func (s *Service) relist(ctx context.Context, rt resumeRuntime) {
	s.quotaResume.mu.Lock()
	s.quotaResume.lastList[rt.id] = s.quotaResume.now()
	s.quotaResume.mu.Unlock()
	s.runtimeSessions(ctx, rt.d, rt.id)
}

// ---------------------------------------------------------------------------
// The window
// ---------------------------------------------------------------------------

// feedLimits records, per credential, the usage limit its refusals describe,
// and drops it for a credential with nothing left to resume. The caller holds
// qr.mu.
func (qr *quotaResumer) feedLimitsLocked(rt fleet.RuntimeId, cuts []driver.CutOff, blocks []fleet.QuotaBlock) {
	type pair struct{ refusal, resetsAt time.Time }
	seen := map[string][]pair{}
	present := map[string]bool{}
	for _, c := range cuts {
		present[c.Credential] = true
		if c.ResetsAt != nil {
			seen[c.Credential] = append(seen[c.Credential], pair{c.Refusal, *c.ResetsAt})
		}
	}
	for _, b := range blocks {
		present[b.Credential] = true
		if b.ResetsAt != nil && b.Cause != fleet.QuotaCauseCredentialRefused {
			seen[b.Credential] = append(seen[b.Credential], pair{b.Since, *b.ResetsAt})
		}
	}
	for credential, pairs := range seen {
		slices.SortStableFunc(pairs, func(a, b pair) int { return a.refusal.Compare(b.refusal) })
		e := qr.entryLocked(rt, credential)
		for _, p := range pairs {
			switch {
			case e.Limit == nil || p.refusal.After(e.Limit.ResetsAt.Add(resumeAutoWindow)):
				e.Limit = &resumeLimit{Since: p.refusal, ResetsAt: p.resetsAt}
			case p.resetsAt.After(e.Limit.ResetsAt):
				e.Limit.ResetsAt = p.resetsAt
			}
		}
	}
	for _, e := range qr.entries {
		if e.Runtime == rt && !present[e.Credential] && !e.Run.active() {
			e.Limit, e.RetryAt, e.Backoff = nil, time.Time{}, 0
		}
	}
}

// autoEligible reports whether the automatic trigger may send to c now, by its
// own reset time and the limit known on its credential. A reset further out than
// its own, on the same limit, keeps a session waiting past a day: that is "until
// the next resetsAt".
func autoEligible(c driver.CutOff, limit *resumeLimit, now time.Time) bool {
	if c.Claimed || c.ResetsAt == nil || c.ResetsAt.After(now.Add(-resumeDueAfter)) {
		return false
	}
	ref := *c.ResetsAt
	// The condition keeps out a session left over from an earlier, finished
	// limit.
	if limit != nil && !ref.Add(resumeAutoWindow).Before(limit.Since) && limit.ResetsAt.After(ref) {
		ref = limit.ResetsAt
	}
	return now.Sub(ref) <= resumeAutoWindow
}

// autoBlockAllows reports whether the credential's block lets the automatic
// trigger send its probe: none, or one whose reset has passed and that is not
// brand new.
func autoBlockAllows(b *fleet.QuotaBlock, now time.Time) bool {
	if b == nil {
		return true
	}
	return b.Cause != fleet.QuotaCauseCredentialRefused && b.State == fleet.QuotaResetDue &&
		now.Sub(b.Since) >= resumeBlockAge
}

func blockOf(blocks []fleet.QuotaBlock, credential string) *fleet.QuotaBlock {
	for i := range blocks {
		if blocks[i].Credential == credential {
			return &blocks[i]
		}
	}
	return nil
}

// candidates is the credential's cut-offs a run may send to now, oldest refusal
// first, without those the run has already sent to.
func (s *Service) candidates(rt resumeRuntime, e *resumeEntry, run *resumeRun) []driver.CutOff {
	now := s.quotaResume.now()
	cuts := rt.q.CutOffs()
	var out []driver.CutOff
	s.quotaResume.mu.Lock()
	defer s.quotaResume.mu.Unlock()
	for _, c := range cuts {
		if c.Credential != e.Credential || c.Claimed || run.send(c.ID) != nil {
			continue
		}
		if run.Trigger == fleet.QuotaResumeAuto {
			if !autoEligible(c, e.Limit, now) {
				continue
			}
		} else if now.Sub(c.Refusal) > resumeManualWindow {
			continue
		}
		out = append(out, c)
	}
	return out
}

// ---------------------------------------------------------------------------
// The automatic trigger
// ---------------------------------------------------------------------------

func (s *Service) scanForResume(ctx context.Context, rt resumeRuntime) {
	qr := s.quotaResume
	qr.mu.Lock()
	on := qr.mode == fleet.QuotaResumeOn && qr.st != nil
	now := qr.now()
	listDue := now.Sub(qr.lastList[rt.id]) >= resumeListEvery
	qr.mu.Unlock()
	if !on {
		return
	}
	if listDue {
		s.relist(ctx, rt)
	}
	cuts, blocks := rt.q.CutOffs(), rt.q.QuotaBlocks()
	_ = qr.update(func() {
		qr.feedLimitsLocked(rt.id, cuts, blocks)
		byCredential := map[string]int{}
		for _, c := range cuts {
			e := qr.entryLocked(rt.id, c.Credential)
			if e.Run.active() || now.Before(e.RetryAt) || !autoBlockAllows(blockOf(blocks, c.Credential), now) ||
				!autoEligible(c, e.Limit, now) {
				continue
			}
			byCredential[c.Credential]++
		}
		for credential, n := range byCredential {
			e := qr.entryLocked(rt.id, credential)
			e.Run = &resumeRun{
				ID: "qr_" + randomHex(), Trigger: fleet.QuotaResumeAuto, Phase: fleet.QuotaResumeProbing,
				StartedAt: now, Eligible: n, prev: e.Run,
			}
		}
	})
}

// ---------------------------------------------------------------------------
// One run
// ---------------------------------------------------------------------------

// endRun finishes a run with its reason.
func (s *Service) endRun(e *resumeEntry, run *resumeRun, reason string) {
	qr := s.quotaResume
	_ = qr.update(func() {
		run.Phase, run.Reason, run.EndedAt, run.Probe = fleet.QuotaResumeDone, reason, qr.now(), ""
		if reason == fleet.QuotaResumeNothingSent && run.prev != nil {
			e.Run = run.prev
		}
		run.prev = nil
		if reason == fleet.QuotaResumeProbeTimeout {
			e.Backoff = min(max(e.Backoff*2, resumeBackoffFirst), resumeBackoffMax)
			e.RetryAt = qr.now().Add(e.Backoff)
		}
	})
}

// readVerdicts reads what the records say followed each send still open, and
// reports whether one of them met the limit again.
func (s *Service) readVerdicts(ctx context.Context, rt resumeRuntime, run *resumeRun) (refused string) {
	qr := s.quotaResume
	now := qr.now()
	for _, send := range run.Sends {
		if send.State != fleet.QuotaSessionSent && send.State != resumeSending {
			continue
		}
		if send.ID != run.Probe && now.Sub(send.At) >= resumeProbeWait {
			continue
		}
		verdict, err := rt.q.ResumeVerdict(ctx, send.ID, send.At)
		if err != nil {
			continue // unknown is not an answer
		}
		next := ""
		switch verdict {
		case driver.ResumeServed:
			next = fleet.QuotaSessionResumed
		case driver.ResumeRefused:
			next, refused = fleet.QuotaSessionRefused, send.ID
		default:
			if s.onAccountDialog(ctx, rt, send.ID) {
				next = fleet.QuotaSessionAccountDialog
			}
		}
		if next != "" {
			_ = qr.update(func() { send.State = next })
		}
	}
	return refused
}

func (s *Service) sessionState(ctx context.Context, rt resumeRuntime, id string) (fleet.SessionState, error) {
	cctx, cancel := s.driverCtx(ctx, rt.d)
	defer cancel()
	return rt.d.State(cctx, fleet.Request{RuntimeHint: rt.id}, fleet.SessionRef{Machine: s.self, ID: id})
}

// onAccountDialog reports that the session stands on the runtime's
// account-changed dialog. A resume reports it and never answers it.
func (s *Service) onAccountDialog(ctx context.Context, rt resumeRuntime, id string) bool {
	st, err := s.sessionState(ctx, rt, id)
	return err == nil && st.Prompt != nil && st.Prompt.Kind == fleet.PromptAccountChanged
}

func (s *Service) stepResumeRun(ctx context.Context, rt resumeRuntime, e *resumeEntry) {
	qr := s.quotaResume
	qr.mu.Lock()
	run := e.Run
	qr.mu.Unlock()
	if !run.active() {
		return
	}

	if refused := s.readVerdicts(ctx, rt, run); refused != "" {
		s.stopRefused(ctx, rt, e, run, refused)
		return
	}
	// A refusal written down just before a restart still ends the run.
	for _, send := range run.Sends {
		if send.State == fleet.QuotaSessionRefused {
			s.stopRefused(ctx, rt, e, run, send.ID)
			return
		}
	}

	if run.Probe != "" {
		send := run.send(run.Probe)
		switch {
		case send == nil:
			_ = qr.update(func() { run.Probe = "" })
		case send.State == fleet.QuotaSessionResumed:
			// The listing is what lets the driver clear the block: the answer
			// is in the record, and nothing else reads it.
			s.relist(ctx, rt)
			_ = qr.update(func() {
				run.Phase, run.Probe, run.AnsweredAt = fleet.QuotaResumeResuming, "", qr.now()
				e.Backoff, e.RetryAt = 0, time.Time{}
			})
		case send.State == fleet.QuotaSessionAccountDialog:
			_ = qr.update(func() { run.Probe = "" }) // the next candidate probes
		case qr.now().Sub(run.ProbeAt) >= resumeProbeWait:
			s.endRun(e, run, fleet.QuotaResumeProbeTimeout)
			return
		default:
			return // one send until it is answered
		}
	}

	blocks := rt.q.QuotaBlocks()
	block := blockOf(blocks, e.Credential)
	_ = qr.update(func() { qr.feedLimitsLocked(rt.id, rt.q.CutOffs(), blocks) })
	if block != nil && block.Cause == fleet.QuotaCauseCredentialRefused {
		s.endRun(e, run, fleet.QuotaResumeCredentialFailed)
		return
	}
	if run.Phase == fleet.QuotaResumeResuming && block != nil {
		// The account was serving, and there is a block again: a newer one
		// stops the run; the old one, not yet cleared, is waited for.
		if block.Since.After(run.ProbeAt) {
			s.endRun(e, run, fleet.QuotaResumeRefused)
		} else if qr.now().Sub(run.AnsweredAt) >= resumeProbeWait {
			s.endRun(e, run, fleet.QuotaResumeStillBlocked)
		} else {
			s.relist(ctx, rt)
		}
		return
	}
	if run.Phase == fleet.QuotaResumeProbing && run.Trigger == fleet.QuotaResumeAuto &&
		!autoBlockAllows(block, qr.now()) {
		s.endProbing(e, run)
		return
	}

	// Each candidate is tried at most once per pass, so a pass ends.
	for _, c := range s.candidates(rt, e, run) {
		if qr.stopping() || !s.paceAllows(rt.id) {
			return
		}
		// A session that may not be sent to costs one read of itself and no
		// verdict reads.
		if reason := s.resumeSkip(ctx, rt, c); reason != "" {
			s.skipResume(run, c.ID, reason)
			continue
		}
		// Before each send: one refusal among those already sent stops it all.
		if refused := s.readVerdicts(ctx, rt, run); refused != "" {
			s.stopRefused(ctx, rt, e, run, refused)
			return
		}
		role := "paced"
		if run.Phase == fleet.QuotaResumeProbing {
			role = "probe"
		}
		if s.resumeOne(ctx, rt, e, run, c, role) && role == "probe" {
			return // one probe at a time
		}
	}

	if run.Phase == fleet.QuotaResumeProbing {
		s.endProbing(e, run)
		return
	}
	for _, send := range run.Sends {
		if send.State == fleet.QuotaSessionSent && qr.now().Sub(send.At) < resumeProbeWait {
			return // still waiting to hear
		}
	}
	s.endRun(e, run, fleet.QuotaResumeCompleted)
}

// endProbing ends a run that found nobody to probe.
func (s *Service) endProbing(e *resumeEntry, run *resumeRun) {
	if len(run.Sends) > 0 {
		s.endRun(e, run, fleet.QuotaResumeCompleted)
		return
	}
	s.endRun(e, run, fleet.QuotaResumeNothingSent)
}

// stopRefused ends a run on a new refusal, after a listing so the driver learns
// it and its reset time.
func (s *Service) stopRefused(ctx context.Context, rt resumeRuntime, e *resumeEntry, run *resumeRun, id string) {
	reason := fleet.QuotaResumeRefused
	if id == run.Probe {
		reason = fleet.QuotaResumeProbeRefused
	}
	s.relist(ctx, rt)
	blocks, cuts := rt.q.QuotaBlocks(), rt.q.CutOffs()
	_ = s.quotaResume.update(func() { s.quotaResume.feedLimitsLocked(rt.id, cuts, blocks) })
	s.endRun(e, run, reason)
}

// paceAllows reports whether another send fits in the runtime's pace.
func (s *Service) paceAllows(rt fleet.RuntimeId) bool {
	qr := s.quotaResume
	qr.mu.Lock()
	defer qr.mu.Unlock()
	since := qr.now().Add(-resumePaceWindow)
	qr.paced[rt] = slices.DeleteFunc(qr.paced[rt], func(at time.Time) bool { return !at.After(since) })
	return len(qr.paced[rt]) < resumePaceMax
}

// resumeSkip is why a session may not be sent to now, or "" when it may, from a
// fresh read of it.
func (s *Service) resumeSkip(ctx context.Context, rt resumeRuntime, c driver.CutOff) string {
	st, err := s.sessionState(ctx, rt, c.ID)
	if err != nil {
		return fleet.QuotaSkipStateUnread
	}
	switch {
	case st.Prompt != nil:
		return fleet.QuotaSkipPrompt
	case st.Status == fleet.StatusWorking:
		return fleet.QuotaSkipWorking
	case st.WaitingOn == fleet.WaitingUnsentInput || st.ComposerDigest != "":
		return fleet.QuotaSkipUnsentInput
	case st.Status != fleet.StatusQuotaBlocked:
		return fleet.QuotaSkipNotWaiting
	case s.holds.openFor(c.ID):
		return fleet.QuotaSkipHold
	}
	started := c.StartedAt
	if _, done := s.labels.get(rt.id, c.ID, &started)[fleet.LabelDone]; done {
		return fleet.QuotaSkipDone
	}
	if s.relaunch.marked(rt.id, c.ID) {
		return fleet.QuotaSkipRelaunching
	}
	return ""
}

// skipResume records why a run did not send to a session.
func (s *Service) skipResume(run *resumeRun, id, reason string) {
	_ = s.quotaResume.update(func() {
		if run.Skipped == nil {
			run.Skipped = map[string]string{}
		}
		run.Skipped[id] = reason
	})
}

// resumeOne sends the resume text to one session. It reports whether the send
// counts: the text was written, or may have been.
func (s *Service) resumeOne(ctx context.Context, rt resumeRuntime, e *resumeEntry, run *resumeRun, c driver.CutOff, role string) bool {
	qr := s.quotaResume
	// Read again: the verdict reads since the first look take time.
	if reason := s.resumeSkip(ctx, rt, c); reason != "" {
		s.skipResume(run, c.ID, reason)
		return false
	}
	// A relaunch may not close this session while the text is being written.
	release, ok := s.relaunch.admit(c.ID, rt.id)
	if !ok {
		s.skipResume(run, c.ID, fleet.QuotaSkipRelaunching)
		return false
	}
	defer release()

	// Written before anything is sent, so a restart finds a send that may have
	// happened and waits for it instead of asking a second session.
	at := qr.now()
	send := &resumeSend{ID: c.ID, Refusal: c.Refusal, At: at, Role: role, State: resumeSending}
	var text string
	if err := qr.update(func() {
		text = qr.text
		run.Sends = append(run.Sends, send)
		delete(run.Skipped, c.ID)
		if role == "probe" {
			run.Probe, run.ProbeAt = c.ID, at
		}
	}); err != nil {
		s.unsend(run, send, fleet.QuotaSkipStateNotSaved)
		return false
	}
	if err := rt.q.ClaimResume(c.ID, c.StartedAt, c.Refusal); err != nil {
		log.Printf("muster: quota resume: session %q not claimed: %v (#623)", c.ID, err)
		s.unsend(run, send, fleet.QuotaSkipClaimFailed)
		return false
	}

	auditID := s.auditResume(run, c.ID, text)

	cctx, cancel := s.driverCtx(ctx, rt.d)
	defer cancel()
	req := fleet.Request{Caller: fleet.Caller{Principal: run.Principal}, RuntimeHint: rt.id}
	spoken := s.beginSpeaker(rt.id, c.ID, auditID, "", "") // muster #605: the service's own words
	receipt, err := rt.d.Send(cctx, req, fleet.SessionRef{Machine: s.self, ID: c.ID}, text, driver.SendOptions{
		OnWrite:      s.onWrite(spoken),
		Submit:       true,
		Route:        fleet.RouteAuto,
		From:         &fleet.MessageFrom{Agent: "muster", Machine: s.self},
		LiveLaneOnly: true,
		DeliveryID:   auditID,
	})
	s.finishSpeaker(spoken, receipt, err)
	outcome := receipt.Outcome
	var notWritten, gone string
	switch {
	case errors.Is(err, driver.ErrSessionNotReady):
		notWritten = fleet.QuotaSkipNotReady
	case errors.Is(err, fleet.ErrNoSuchSession):
		gone, outcome = fleet.QuotaSkipEnded, fleet.OutcomeEnded
	case err != nil:
		outcome = fleet.OutcomeUnknown
	case outcome == fleet.OutcomeRefused:
		notWritten = fleet.QuotaSkipNotAccepted
	case outcome == fleet.OutcomeStalled:
		notWritten = fleet.QuotaSkipStalled
	case outcome == fleet.OutcomeEnded:
		gone = fleet.QuotaSkipEnded
	}
	if notWritten != "" {
		s.inputAudit.finish(auditID, cmp.Or(string(receipt.Outcome), inputOutcomeError))
		rt.q.ReleaseResume(c.ID, c.StartedAt, c.Refusal)
		s.unsend(run, send, notWritten)
		return false
	}

	// Only a send that wrote, or may have, takes a slot in the pace.
	_ = qr.update(func() { qr.paced[rt.id] = append(qr.paced[rt.id], at) })
	s.inputAudit.finish(auditID, string(outcome))
	s.publishResumed(e, run, c, role, outcome)
	if gone != "" {
		// Maybe written, so the claim stays; no verdict can come from a session
		// that is gone.
		s.unsend(run, send, gone)
		return false
	}
	_ = qr.update(func() { send.State, send.Outcome = fleet.QuotaSessionSent, outcome })
	if outcome.Accepted() {
		s.clearDoneOnAcceptedInput(s.self, rt.id, c.ID, nil)
	}
	return true
}

// unsend takes back a send that will not be waited for, and records why.
func (s *Service) unsend(run *resumeRun, send *resumeSend, reason string) {
	_ = s.quotaResume.update(func() {
		run.Sends = slices.DeleteFunc(run.Sends, func(x *resumeSend) bool { return x == send })
		if run.Probe == send.ID {
			run.Probe = ""
		}
		if run.Skipped == nil {
			run.Skipped = map[string]string{}
		}
		run.Skipped[send.ID] = reason
	})
}

// auditResume records a text the service is about to write itself. It is written
// before the send, so the driver can link the record's entry to it; the caller
// gives it its outcome.
func (s *Service) auditResume(run *resumeRun, id, text string) string {
	principal := run.Principal
	if principal == "" {
		principal = "muster"
	}
	return s.inputAudit.begin(InputRecord{
		At: s.quotaResume.now(), Principal: principal, Machine: s.self, Session: id,
		SHA256: textSHA256(text), Bytes: len(text), Direction: "resumed",
		// muster #738: these are the service's own words, whoever started the run.
		Sender: &fleet.RecordSender{Kind: fleet.SenderService, Name: "muster", Machine: s.self},
	})
}

func (s *Service) publishResumed(e *resumeEntry, run *resumeRun, c driver.CutOff, role string, outcome fleet.Outcome) {
	started := c.StartedAt
	s.events.publish(fleet.Event{
		Machine: s.self,
		Kind:    fleet.EventSessionResumed,
		Payload: fleet.SessionResumedPayload{
			Ref: fleet.SessionRef{Machine: s.self, ID: c.ID}, StartedAt: &started,
			Credential: e.Credential, CutOffAt: c.Refusal, RunID: run.ID, Role: role,
			Trigger: run.Trigger, Outcome: outcome,
		},
	})
}

// ---------------------------------------------------------------------------
// The call and the health block
// ---------------------------------------------------------------------------

// startQuotaResume starts a run for each of the runtime's credentials that has
// something to resume, for a person's call. It sends nothing itself: it says who
// is eligible and who is skipped before sending, and the loop does the rest.
func (s *Service) startQuotaResume(ctx context.Context, rt fleet.RuntimeId, principal, credential string) (fleet.QuotaResumeStarted, bool, *fleet.Error) {
	ctx = driver.WithPassReason(ctx, driver.PassResume)
	machine := s.Self()
	out := fleet.QuotaResumeStarted{Runs: []fleet.QuotaResumeRun{}}
	d, ok := s.localRuntime(rt)
	if !ok {
		return out, false, &fleet.Error{Kind: fleet.ErrorNotFound, Machine: machine,
			Message: "no runtime " + string(rt) + " on this machine"}
	}
	q, ok := d.(driver.QuotaResumer)
	if !ok {
		return out, false, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: machine,
			Message: "the " + string(rt) + " runtime does not remember which sessions a usage limit cut off"}
	}
	qr := s.quotaResume
	qr.mu.Lock()
	durable := qr.st != nil
	qr.mu.Unlock()
	if !durable {
		return out, false, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: machine,
			Message: "a resume must not send to one session twice across a restart; this service has no state directory to remember it in"}
	}
	run := resumeRuntime{rt, d, q}
	// The facts are memory: a machine nobody has listed lately must be read
	// before "nothing to resume" can be said.
	s.relist(ctx, run)

	blocks := q.QuotaBlocks()
	if credential != "" {
		if b := blockOf(blocks, credential); b != nil && b.Cause == fleet.QuotaCauseCredentialRefused {
			return out, false, &fleet.Error{Kind: fleet.ErrorConflict, Machine: machine,
				Message: "credential " + credential + " was refused by the runtime; it must be signed in again before a resume"}
		}
	}
	cuts := q.CutOffs()
	_ = qr.update(func() { qr.feedLimitsLocked(rt, cuts, blocks) })

	now := qr.now()
	byCredential := map[string][]driver.CutOff{}
	for _, c := range cuts {
		if credential != "" && c.Credential != credential {
			continue
		}
		if b := blockOf(blocks, c.Credential); b != nil && b.Cause == fleet.QuotaCauseCredentialRefused {
			continue
		}
		if now.Sub(c.Refusal) > resumeManualWindow {
			continue
		}
		byCredential[c.Credential] = append(byCredential[c.Credential], c)
	}

	// What a new run on each credential would be, read before anything is
	// locked.
	credentials := slices.Sorted(maps.Keys(byCredential))
	planned := make(map[string]*resumeRun, len(credentials))
	for _, cred := range credentials {
		next := &resumeRun{
			ID: "qr_" + randomHex(), Trigger: fleet.QuotaResumeManual, Principal: principal,
			Phase: fleet.QuotaResumeProbing, StartedAt: now, Skipped: map[string]string{},
		}
		for _, c := range byCredential[cred] {
			switch {
			case c.Claimed:
				next.Skipped[c.ID] = fleet.QuotaSkipAlready
			default:
				if reason := s.resumeSkip(ctx, run, c); reason != "" {
					next.Skipped[c.ID] = reason
				} else {
					next.Eligible++
				}
			}
		}
		planned[cred] = next
	}

	started, err := s.applyQuotaResume(ctx, rt, credentials, planned, &out)
	if err != nil {
		why := "the run could not be saved"
		if ctx.Err() != nil {
			why = "the call ended before the run was put in place"
		}
		return fleet.QuotaResumeStarted{Runs: []fleet.QuotaResumeRun{}}, false,
			&fleet.Error{Kind: fleet.ErrorUnreachable, Machine: machine, Retryable: true,
				Message: why + ", so it was not started: " + err.Error()}
	}
	s.kickQuotaResume()
	return out, started, nil
}

// applyQuotaResume puts a person's runs in place, all of them or none: when
// they cannot be saved, every entry is put back, so no run the caller was told
// about as not started stays in memory to send later. It reports whether any
// run is going.
//
// Only taking an automatic run over waits for the pass in progress, which reads
// that run. A caller that has gone by the time it could be done changes nothing.
func (s *Service) applyQuotaResume(ctx context.Context, rt fleet.RuntimeId, credentials []string, planned map[string]*resumeRun, out *fleet.QuotaResumeStarted) (bool, error) {
	qr := s.quotaResume
	qr.mu.Lock()
	if qr.autoRunLocked(rt, credentials) {
		// stepMu comes before mu. What is there is looked at again below.
		qr.mu.Unlock()
		qr.stepMu.Lock()
		defer qr.stepMu.Unlock()
		qr.mu.Lock()
	}
	defer qr.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}

	var undo []func()
	started := false
	for _, cred := range credentials {
		next := planned[cred]
		e := qr.entryLocked(rt, cred)
		switch {
		case e.Run.active():
			r := e.Run
			if r.Trigger == fleet.QuotaResumeAuto {
				was := *r
				undo = append(undo, func() { *r = was })
				takeOverLocked(r, next)
			}
			view := resumeView(rt, cred, r)
			view.Joined = true
			out.Runs = append(out.Runs, view)
			started = true
		case next.Eligible == 0:
			next.Phase, next.Reason, next.ID, next.EndedAt = fleet.QuotaResumeDone, fleet.QuotaResumeNothingEligible, "", next.StartedAt
			out.Runs = append(out.Runs, resumeView(rt, cred, next))
		default:
			was := e.Run
			undo = append(undo, func() { e.Run = was })
			e.Run = next
			out.Runs = append(out.Runs, resumeView(rt, cred, next))
			started = true
		}
	}
	if err := qr.saveLocked(); err != nil {
		for _, f := range undo {
			f()
		}
		log.Printf("muster: quota resume: could not persist the runs: %v (#623)", err)
		return false, err
	}
	return started, nil
}

// autoRunLocked reports an unfinished automatic run on any of rt's credentials.
// Caller holds qr.mu.
func (qr *quotaResumer) autoRunLocked(rt fleet.RuntimeId, credentials []string) bool {
	return slices.ContainsFunc(qr.entries, func(e *resumeEntry) bool {
		return e.Runtime == rt && slices.Contains(credentials, e.Credential) &&
			e.Run.active() && e.Run.Trigger == fleet.QuotaResumeAuto
	})
}

// takeOverLocked makes the automatic run r a person's. asked is the new run
// their call would have started. r takes their reach (every cut-off a call covers,
// not only those the automatic trigger does), their name on the sends, and it
// survives the setting being turned off.
func takeOverLocked(r, asked *resumeRun) {
	r.Trigger, r.Principal, r.prev = asked.Trigger, asked.Principal, nil
	skipped := map[string]string{}
	maps.Copy(skipped, r.Skipped)
	for id, reason := range asked.Skipped {
		if r.send(id) == nil {
			skipped[id] = reason
		}
	}
	r.Skipped = skipped
	r.Eligible = len(r.Sends) + asked.Eligible
}

// resumeView is one run as the API reports it. The caller holds qr.mu, or owns
// a run nobody else can see.
func resumeView(rt fleet.RuntimeId, credential string, r *resumeRun) fleet.QuotaResumeRun {
	v := fleet.QuotaResumeRun{
		ID: r.ID, Runtime: rt, Credential: credential, Trigger: r.Trigger, Phase: r.Phase, Reason: r.Reason,
		StartedAt: r.StartedAt, Eligible: r.Eligible,
		Skipped: []fleet.QuotaResumeSkip{}, Sessions: []fleet.QuotaResumeSession{},
	}
	if !r.EndedAt.IsZero() {
		at := r.EndedAt
		v.EndedAt = &at
	}
	for _, id := range slices.Sorted(maps.Keys(r.Skipped)) {
		v.Skipped = append(v.Skipped, fleet.QuotaResumeSkip{ID: id, Reason: r.Skipped[id]})
	}
	for _, send := range r.Sends {
		if send.State == resumeSending {
			continue
		}
		v.Sessions = append(v.Sessions, fleet.QuotaResumeSession{
			ID: send.ID, State: send.State, Role: send.Role, Outcome: send.Outcome, At: send.At,
		})
	}
	return v
}

// quotaResumeHealth is the health block: the mode, and each credential's latest
// run.
func (s *Service) quotaResumeHealth() fleet.QuotaResumeHealth {
	qr := s.quotaResume
	qr.mu.Lock()
	defer qr.mu.Unlock()
	h := fleet.QuotaResumeHealth{Mode: qr.mode, Runs: []fleet.QuotaResumeRun{}}
	for _, e := range qr.entries {
		if e.Run != nil {
			h.Runs = append(h.Runs, resumeView(e.Runtime, e.Credential, e.Run))
		}
	}
	slices.SortFunc(h.Runs, func(a, b fleet.QuotaResumeRun) int {
		return cmp.Or(cmp.Compare(a.Runtime, b.Runtime), cmp.Compare(a.Credential, b.Credential))
	})
	return h
}
