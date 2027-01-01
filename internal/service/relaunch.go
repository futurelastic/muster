package service

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/state"
)

// The paced relaunch (muster #714): closing and resuming every session of one
// runtime, a few at a time, as one run this service owns.
//
// A run is a list of rows, one per session, and a loop that walks them. Every
// state a row passes through is written to disk BEFORE the step it names, so a
// restart at any point finds a row that says what was about to happen and the
// loop finishes it: a row in `closing` or `creating` looks for its session before
// it closes or creates anything, and one in `settling` is only watched.
//
// The one rule every check below serves: a session is closed only when the run
// can bring it back, and only when closing it destroys nothing — no turn in
// progress, no text nobody submitted, no send waiting, no background task still
// open (unless the run was asked to ignore those, muster #973). A row that fails
// that says why and keeps its session.
//
// Caller environment values live in this process's memory only. The run's
// document carries their names, so a restart can tell that a session needs them
// and no longer has them, and then does not close it.

const (
	relaunchStateName = "relaunches"
	// relaunchKeepFinished is how many finished runs are kept to be read.
	relaunchKeepFinished = 5
	relaunchTick         = time.Second
	// relaunchReadGap is the least time between the two state reads that precede
	// a close.
	relaunchReadGap = 2 * time.Second
	// relaunchSettleWait is how long a new session may give no readable answer
	// before its row is reported unconfirmed.
	relaunchSettleWait     = 60 * time.Second
	relaunchCreateTries    = 3
	relaunchCreateRetryGap = 5 * time.Second
	// relaunchTaskLookGap is how often a session kept by its open tasks is read
	// again (muster #973): a task may never end, and the run may wait a day.
	relaunchTaskLookGap = 30 * time.Second
	// relaunchTasksUnknownWait is how long a list of tasks that is not known is
	// waited for. A long record is read in the background, and the first answer
	// for it is "not known".
	relaunchTasksUnknownWait = 60 * time.Second
	// relaunchTasksNamed and relaunchTaskFieldMax bound what a row quotes of the
	// tasks: their ids and tool names come from outside the service.
	relaunchTasksNamed   = 5
	relaunchTaskFieldMax = 64
)

// relaunchDoc is the persisted form.
type relaunchDoc struct {
	Runs []*relaunchRun `json:"runs"`
}

type relaunchRun struct {
	ID      string          `json:"id"`
	Runtime fleet.RuntimeId `json:"runtime"`
	Key     string          `json:"key"`
	// Principal is who started the run; its grants were checked then. Empty on a
	// machine with no principal table.
	Principal string `json:"principal,omitempty"`
	// StartedBy is that caller as a closed record names it (muster #993), for
	// the closedFor of every session the run closes. A run saved before the
	// field reads none, and its closes say `unknown`.
	StartedBy *fleet.Opener      `json:"startedBy,omitempty"`
	When      fleet.RelaunchWhen `json:"when"`
	Assume    bool               `json:"assume,omitempty"`
	// IgnoreOpenTasks is fleet.RelaunchRequest.IgnoreOpenTasks.
	IgnoreOpenTasks bool                 `json:"ignoreOpenTasks,omitempty"`
	CreatedAt       time.Time            `json:"createdAt"`
	ExpiresAt       time.Time            `json:"expiresAt"`
	FinishedAt      *time.Time           `json:"finishedAt,omitempty"`
	Status          fleet.RelaunchStatus `json:"status"`
	Knobs           fleet.RelaunchKnobs  `json:"knobs"`

	Batch   int  `json:"batch"`
	Gap     int  `json:"gap"`
	Latched bool `json:"latched,omitempty"`
	// Open is true from a batch's first launch until every row of it has ended;
	// Menu is true when one of them showed the startup menu.
	Open       bool      `json:"open,omitempty"`
	Menu       bool      `json:"menu,omitempty"`
	LastLaunch time.Time `json:"lastLaunch,omitzero"`
	// Streak counts launched rows in a row that ended held or failed.
	Streak  int  `json:"streak,omitempty"`
	Stop    bool `json:"stop,omitempty"`
	Cancel  bool `json:"cancel,omitempty"`
	Expired bool `json:"expired,omitempty"`

	Warnings []string       `json:"warnings,omitempty"`
	Rows     []*relaunchRow `json:"rows"`
}

// relaunchRow is one session of a run. It carries everything needed to create it
// again, because the close deletes the service's seen record of the session.
type relaunchRow struct {
	ID    string                 `json:"session"`
	NewID string                 `json:"newSession,omitempty"`
	State fleet.RelaunchRowState `json:"state"`

	Reason     string           `json:"reason,omitempty"`
	Error      string           `json:"error,omitempty"`
	Closed     bool             `json:"closed,omitempty"`
	PromptKind fleet.PromptKind `json:"promptKind,omitempty"`

	Name  string             `json:"name,omitempty"`
	Cwd   fleet.AbsolutePath `json:"cwd,omitempty"`
	Agent fleet.AgentId      `json:"agent,omitempty"`
	// Account is the account the session runs on, for the one that replaces it
	// (muster #795). Empty when it is bound to none.
	Account      string           `json:"account,omitempty"`
	StartedAt    *fleet.Timestamp `json:"startedAt,omitempty"`
	Conversation string           `json:"conversation,omitempty"`
	// Model and Effort are the session's last confirmed switch, which wins over
	// what the create asked.
	Model  string            `json:"model,omitempty"`
	Effort string            `json:"effort,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	// SleepAfter is the sleep time the session was held to when the run closed it
	// (muster #1026): the driver's report, saved so the session that replaces it
	// is given the same. Empty when none was reported. A carried value the machine
	// can no longer honour is dropped to the default, not refused.
	SleepAfter fleet.SleepAfter `json:"sleepAfter,omitempty"`
	// OpenedBy and Parent are the closed session's, for the one that replaces it
	// (muster #612). Saved with the run: the close deletes the seen record.
	OpenedBy *fleet.Opener        `json:"openedBy,omitempty"`
	Parent   *fleet.ParentSession `json:"parent,omitempty"`
	// Handle names the credential record of the session the run closed, whose
	// request records (muster #766) and sent messages (muster #978) move to the one
	// that replaces it. Saved before the close; empty moves nothing. Not on the
	// wire.
	Handle string `json:"handle,omitempty"`
	// Recipe is how the session was launched; nil when nothing was recorded.
	Recipe *launchRecipe `json:"recipe,omitempty"`
	// EnvNames are the names of the caller environment given to the run.
	EnvNames []string `json:"envNames,omitempty"`

	ClosedAt  time.Time `json:"closedAt,omitzero"`
	CreateKey string    `json:"createKey,omitempty"`
	Tries     int       `json:"tries,omitempty"`
	RetryAt   time.Time `json:"retryAt,omitzero"`
	// Progress is the time of the launch or of the last answer to the startup
	// menu: what relaunchSettleWait counts from.
	Progress   time.Time `json:"progress,omitzero"`
	Answers    int       `json:"answers,omitempty"`
	AnsweredAt time.Time `json:"answeredAt,omitzero"`
	// NoAnswer marks a session started before the last restart of this service:
	// a prompt it shows ends the row held, unanswered.
	NoAnswer bool `json:"noAnswer,omitempty"`

	// Ran is the profile the listed session reported running under when this row
	// was recorded (muster #935), saved before the close. A relaunch of a session
	// opened by a build that had marker rules is never wider than it (confinementLost).
	Ran *fleet.SandboxState `json:"ran,omitempty"`

	// Sandboxed is that the closed session ran in a sandbox: it is never
	// created without one. Mode is the permission mode the new session is
	// asked for.
	Sandboxed bool   `json:"sandboxed,omitempty"`
	Mode      string `json:"mode,omitempty"`
}

func (r *relaunchRow) terminal() bool {
	switch r.State {
	case fleet.RelaunchRowResumed, fleet.RelaunchRowHeld, fleet.RelaunchRowFailed, fleet.RelaunchRowSkipped:
		return true
	}
	return false
}

// lost is a session this run closed and that is not running again.
func (r *relaunchRow) lost() bool {
	if !r.Closed || r.State != fleet.RelaunchRowFailed {
		return false
	}
	switch r.Reason {
	case fleet.RelaunchCreateFailed, fleet.RelaunchEnvironmentLost, fleet.RelaunchExited,
		fleet.RelaunchSandboxLost, fleet.RelaunchMarkerEnvironment:
		return true
	}
	return false
}

func (r *relaunchRow) inFlight() bool {
	switch r.State {
	case fleet.RelaunchRowClosing, fleet.RelaunchRowCreating, fleet.RelaunchRowSettling:
		return true
	}
	return false
}

func (r *relaunchRun) active() bool { return r.Status == fleet.RelaunchRunning }

// between lists the sessions of rt that a run is closing, or has closed and has
// yet to start again, on account id (muster #796). A row still `closing` between
// passes has a close nobody answered, so its session may be gone already. A row
// bound to no account is taken to run on the machine's own sign-in. The caller
// holds stepMu.
func (rr *relaunchRunner) between(machine fleet.MachineId, rt fleet.RuntimeId, id string) []fleet.SessionRef {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	var out []fleet.SessionRef
	for _, run := range rr.runs {
		if !run.active() || run.Runtime != rt {
			continue
		}
		for _, row := range run.Rows {
			on := row.Account
			if on == "" {
				on = "_primary"
			}
			gap := row.State == fleet.RelaunchRowClosing || row.State == fleet.RelaunchRowCreating && row.Closed
			if on == id && gap {
				out = append(out, fleet.SessionRef{Machine: machine, ID: row.ID, Name: row.Name})
			}
		}
	}
	return out
}

// relaunchRowRef names one row of one run.
type relaunchRowRef struct {
	run string
	row int
}

// relaunchRunner holds the runs, the loop that walks them and the marks that keep
// everybody else off a session while the run closes and resumes it.
type relaunchRunner struct {
	// stepMu keeps one pass of the loop at a time.
	stepMu sync.Mutex

	// mu guards everything below. It is never held across a driver call.
	mu   sync.Mutex
	st   *state.Store
	runs []*relaunchRun // oldest first
	// env holds caller environment values, in memory only.
	env map[relaunchRowRef]map[string]string
	// armed is when a row's first state read passed, for the second read.
	armed map[relaunchRowRef]time.Time
	// tasks is what is remembered of a waiting row its background tasks keep
	// (muster #973). In memory only: a restart looks again at once.
	tasks map[relaunchRowRef]taskWait
	marks map[labelKey]bool
	// inflight counts the changing calls in progress per session id.
	inflight map[string]int
	// saved is the document as it was last written, so an unchanged one is not
	// written again; dirty is set while the runs in memory are not on disk.
	saved []byte
	dirty bool

	now func() time.Time
	// manual stops the loop from starting; a test steps it by hand.
	manual  bool
	running bool
	closed  bool
	wake    chan struct{}
	done    chan struct{}
}

func newRelaunchRunner() *relaunchRunner {
	return &relaunchRunner{
		env:      map[relaunchRowRef]map[string]string{},
		armed:    map[relaunchRowRef]time.Time{},
		tasks:    map[relaunchRowRef]taskWait{},
		marks:    map[labelKey]bool{},
		inflight: map[string]int{},
		now:      time.Now,
		wake:     make(chan struct{}, 1),
	}
}

// load adopts the persisted runs. Marks are rebuilt here, so the closer's first
// pass and the first request already see them. An active run goes back to its
// first batch size (the latch and the gap are kept), and a waiting session whose
// caller environment lived only in the last process is left alone.
func (rr *relaunchRunner) load(st *state.Store) error {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	rr.st = st
	var doc relaunchDoc
	found, err := st.Load(relaunchStateName, &doc)
	if err != nil || !found {
		return err
	}
	now := rr.now()
	for _, run := range doc.Runs {
		if run == nil || run.ID == "" {
			continue
		}
		rr.runs = append(rr.runs, run)
		if !run.active() {
			continue
		}
		run.Batch = run.Knobs.FirstBatch
		for _, row := range run.Rows {
			// A session already started when the last process ended, at no menu
			// this run saw: whatever it asks now is not answered.
			if (row.State == fleet.RelaunchRowSettling || row.State == fleet.RelaunchRowCreating && row.Tries > 0) && row.Answers == 0 {
				row.NoAnswer = true
			}
			switch {
			case row.inFlight():
				rr.marks[labelKey{run.Runtime, row.ID}] = true
				if row.State == fleet.RelaunchRowSettling {
					row.Progress = now
				}
			case row.State == fleet.RelaunchRowWaiting && len(row.EnvNames) > 0:
				row.State = fleet.RelaunchRowSkipped
				row.Reason = fleet.RelaunchEnvironmentLost
				row.Error = "the service restarted and the environment given to the run is held in memory only"
			}
		}
	}
	rr.saveLocked()
	return nil
}

// saveLocked writes the whole document, unless it is what was last written. A
// failed write leaves dirty set, so the loop keeps trying; a caller about to do
// something that must be on disk first reads the error.
func (rr *relaunchRunner) saveLocked() error {
	if rr.st == nil {
		return nil
	}
	doc := relaunchDoc{Runs: rr.runs}
	raw, err := json.Marshal(doc)
	if err == nil && !rr.dirty && bytes.Equal(raw, rr.saved) {
		return nil
	}
	if err == nil {
		err = rr.st.Save(relaunchStateName, doc)
	}
	if err != nil {
		if !rr.dirty {
			log.Printf("muster: relaunch: could not persist the runs: %v (#714)", err)
		}
		rr.dirty = true
		return err
	}
	rr.saved, rr.dirty = raw, false
	return nil
}

// update applies f under the lock and writes the result. f is in force in memory
// whether or not the write succeeds.
func (rr *relaunchRunner) update(f func()) error {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	f()
	return rr.saveLocked()
}

// ---------------------------------------------------------------------------
// Marks
// ---------------------------------------------------------------------------

// admit counts a changing call on session id in, unless a run holds the session.
// release must be called when the call ends.
func (rr *relaunchRunner) admit(id string, hint fleet.RuntimeId) (release func(), ok bool) {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	for k := range rr.marks {
		if k.id == id && (hint == "" || k.runtime == hint) {
			return nil, false
		}
	}
	rr.inflight[id]++
	return func() {
		rr.mu.Lock()
		defer rr.mu.Unlock()
		if rr.inflight[id]--; rr.inflight[id] <= 0 {
			delete(rr.inflight, id)
		}
	}, true
}

// mark takes the session for a run, unless a changing call is already in
// progress on it. A run goes through Service.markRelaunch.
func (rr *relaunchRunner) mark(rt fleet.RuntimeId, id string) bool {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	if rr.inflight[id] > 0 {
		return false
	}
	rr.marks[labelKey{rt, id}] = true
	return true
}

// markRelaunch marks a session for a paced relaunch, under waitMu. A pass over
// the waiting messages holds that lock from its look at the mark to its staging,
// so the mark lands before the pass or after it, never between (muster #922).
// waitMu is taken before rr.mu, as in the pass.
func (s *Service) markRelaunch(rt fleet.RuntimeId, id string) bool {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	return s.relaunch.mark(rt, id)
}

func (rr *relaunchRunner) unmark(rt fleet.RuntimeId, id string) {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	delete(rr.marks, labelKey{rt, id})
}

func (rr *relaunchRunner) marked(rt fleet.RuntimeId, id string) bool {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	return rr.marks[labelKey{rt, id}]
}

// markedID reports whether any runtime's session id is held by a run.
func (rr *relaunchRunner) markedID(id string) bool {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	for k := range rr.marks {
		if k.id == id {
			return true
		}
	}
	return false
}

// relaunchingRefusal is what a call that would change a marked session gets.
func relaunchingRefusal(machine fleet.MachineId, id string) *fleet.Error {
	return &fleet.Error{
		Kind:   fleet.ErrorConflict,
		Reason: fleet.ReasonRelaunching,
		Message: "session " + id + " is being closed and resumed by a paced relaunch (#714); " +
			"ask again when its row has ended",
		Machine:   machine,
		Retryable: true,
	}
}

// ---------------------------------------------------------------------------
// The loop
// ---------------------------------------------------------------------------

func (rr *relaunchRunner) anyActiveLocked() bool {
	for _, run := range rr.runs {
		if run.active() {
			return true
		}
	}
	return false
}

// ResumeRelaunches starts the loop for any run a previous process left
// unfinished. Call it once the drivers are registered and reconciled.
func (s *Service) ResumeRelaunches() { s.kickRelaunch() }

func (s *Service) kickRelaunch() {
	rr := s.relaunch
	rr.mu.Lock()
	defer rr.mu.Unlock()
	if rr.manual || rr.closed || (!rr.anyActiveLocked() && !rr.dirty) {
		return
	}
	select {
	case rr.wake <- struct{}{}:
	default:
	}
	if rr.running {
		return
	}
	rr.running = true
	rr.done = make(chan struct{})
	go s.relaunchLoop()
}

// StopRelaunches ends the loop of the paced runs and waits for the pass in
// progress: from here no further session is closed. A process stopping calls it
// before it takes anything down; Close calls it too.
func (s *Service) StopRelaunches() {
	rr := s.relaunch
	rr.mu.Lock()
	rr.closed = true
	done, running := rr.done, rr.running
	rr.mu.Unlock()
	select {
	case rr.wake <- struct{}{}:
	default:
	}
	if running && done != nil {
		<-done
	}
}

func (s *Service) relaunchLoop() {
	rr := s.relaunch
	rr.mu.Lock()
	done := rr.done
	rr.mu.Unlock()
	defer close(done)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
		case <-rr.wake:
		}
		s.relaunchStep(context.Background())
		rr.mu.Lock()
		if rr.closed || (!rr.anyActiveLocked() && !rr.dirty) {
			rr.running = false
			rr.mu.Unlock()
			return
		}
		rr.mu.Unlock()
		timer.Reset(relaunchTick)
	}
}

// relaunchStep moves every active run forward once.
func (s *Service) relaunchStep(ctx context.Context) {
	rr := s.relaunch
	rr.stepMu.Lock()
	defer rr.stepMu.Unlock()
	ctx = driver.WithPassReason(ctx, driver.PassRelaunch) // #730
	if reconciling, _ := s.Reconciling(); reconciling {
		return
	}
	rr.mu.Lock()
	if rr.dirty {
		// A stop or a cancel that did not reach the disk is written as soon as
		// the disk takes it.
		_ = rr.saveLocked()
	}
	var active []*relaunchRun
	for _, run := range rr.runs {
		if run.active() {
			active = append(active, run)
		}
	}
	rr.mu.Unlock()
	for _, run := range active {
		s.stepRun(ctx, run)
	}
}

// stepRun is one pass over one run. Only the loop (under stepMu) writes rows.
func (s *Service) stepRun(ctx context.Context, run *relaunchRun) {
	rr := s.relaunch
	// Before the runtime is asked for: cancel and expiry hold while it is down.
	s.endWaiting(run)
	d, ok := s.localRuntime(run.Runtime)
	if !ok {
		// Not registered yet, or not up: neither says anything about the sessions.
		s.finishRun(run)
		return
	}

	for i, row := range run.Rows {
		switch row.State {
		case fleet.RelaunchRowClosing:
			s.recoverClosing(ctx, run, d, i, nil)
		case fleet.RelaunchRowCreating:
			if !rr.now().Before(row.RetryAt) {
				s.createRow(ctx, run, d, i)
			}
		case fleet.RelaunchRowSettling:
			s.settleRow(ctx, run, d, i)
		}
	}

	inFlight := slices.ContainsFunc(run.Rows, (*relaunchRow).inFlight)
	if !inFlight && run.Open {
		rr.update(func() {
			// A clean batch grows the next one; a batch that showed the startup
			// menu already shrank it, for good.
			if !run.Menu && !run.Latched {
				run.Batch = min(run.Batch+run.Knobs.BatchStep, run.Knobs.MaxBatch)
			}
			run.Open, run.Menu = false, false
		})
	}
	if !inFlight {
		s.nextBatch(ctx, run, d)
	}
	s.finishRun(run)
}

// endWaiting ends the rows that will never be closed: the run expired, was
// cancelled or stopped.
func (s *Service) endWaiting(run *relaunchRun) {
	rr := s.relaunch
	rr.mu.Lock()
	expired := !rr.now().Before(run.ExpiresAt)
	cancel, stop := run.Cancel, run.Stop
	rr.mu.Unlock()
	var reason string
	switch {
	case stop:
		reason = fleet.RelaunchRunStopped
	case cancel:
		reason = fleet.RelaunchCancelledRow
	case expired:
		reason = fleet.RelaunchExpiredRow
	default:
		return
	}
	for i, row := range run.Rows {
		if row.State != fleet.RelaunchRowWaiting {
			continue
		}
		// A row that was waiting on something it could name keeps the words.
		s.skipRow(run, i, reason, row.Error)
		if reason == fleet.RelaunchExpiredRow {
			rr.update(func() { run.Expired = true })
		}
	}
}

// skipRow ends a row whose session this run never closed.
func (s *Service) skipRow(run *relaunchRun, i int, reason, errText string) {
	rr := s.relaunch
	row := run.Rows[i]
	rr.unmark(run.Runtime, row.ID)
	rr.update(func() {
		row.State, row.Reason, row.Error = fleet.RelaunchRowSkipped, reason, errText
		delete(rr.armed, relaunchRowRef{run.ID, i})
		delete(rr.tasks, relaunchRowRef{run.ID, i})
		delete(rr.env, relaunchRowRef{run.ID, i})
	})
}

// endRow ends a launched row, and counts it towards the stop rule. The mark is
// lifted first, so a person can answer a held session as soon as it says held.
func (s *Service) endRow(run *relaunchRun, i int, st fleet.RelaunchRowState, reason, errText string) {
	rr := s.relaunch
	row := run.Rows[i]
	// muster #749: a session that did not come back takes what waited for it
	// along. Before the mark is lifted, so nothing is given to whoever else holds
	// the name.
	if st != fleet.RelaunchRowResumed && st != fleet.RelaunchRowHeld {
		s.dropCarried(row.ID)
		s.landStops(run.Runtime, row.ID, "")
		// muster #750: a session that did not come back takes its count along;
		// one that came back under another id keeps it there.
		if s.turnLimit != nil && s.turnLimit.forgetID(run.Runtime, row.ID) {
			s.lists.invalidate()
		}
	} else if st == fleet.RelaunchRowResumed && row.NewID != "" && row.NewID != row.ID {
		if s.turnLimit != nil && s.turnLimit.rekey(run.Runtime, row.ID, row.NewID) {
			s.lists.invalidate()
		}
	}
	rr.unmark(run.Runtime, row.ID)
	// muster #718: the watches kept through the relaunch follow the session.
	s.landStops(run.Runtime, row.ID, cmp.Or(row.NewID, row.ID))
	rr.update(func() {
		row.State, row.Reason, row.Error = st, reason, errText
		delete(rr.env, relaunchRowRef{run.ID, i})
		if st == fleet.RelaunchRowResumed {
			run.Streak = 0
			return
		}
		run.Streak++
		if run.Streak >= run.Knobs.StopAfter {
			run.Stop = true
		}
	})
	log.Printf("muster: relaunch %s: session %q ended %s %s %s (#714)",
		run.ID, row.ID, st, reason, logtext.Text(errText, auditErrorMax))
}

// finishRun closes a run whose rows have all ended.
func (s *Service) finishRun(run *relaunchRun) {
	rr := s.relaunch
	if slices.ContainsFunc(run.Rows, func(r *relaunchRow) bool { return !r.terminal() }) {
		return
	}
	rr.update(func() {
		status := fleet.RelaunchFinished
		switch {
		case run.Stop:
			status = fleet.RelaunchStopped
		case run.Cancel:
			status = fleet.RelaunchCancelled
		case run.Expired:
			status = fleet.RelaunchExpired
		case slices.ContainsFunc(run.Rows, func(r *relaunchRow) bool { return r.State == fleet.RelaunchRowFailed }):
			status = fleet.RelaunchFinishedWithFailures
		}
		now := rr.now()
		run.Status, run.FinishedAt = status, &now
		for k := range rr.env {
			if k.run == run.ID {
				delete(rr.env, k)
			}
		}
		rr.pruneLocked()
	})
	log.Printf("muster: relaunch %s of runtime %s ended %s (#714)", run.ID, run.Runtime, run.Status)
}

// pruneLocked keeps every active run and the last few finished ones.
func (rr *relaunchRunner) pruneLocked() {
	finished := 0
	for i := len(rr.runs) - 1; i >= 0; i-- {
		if rr.runs[i].active() {
			continue
		}
		if finished++; finished > relaunchKeepFinished {
			rr.runs = slices.Delete(rr.runs, i, i+1)
		}
	}
}

// ---------------------------------------------------------------------------
// Closing a batch
// ---------------------------------------------------------------------------

// nextBatch arms rows for the next batch, or closes and resumes the armed ones
// once the second state read is due.
func (s *Service) nextBatch(ctx context.Context, run *relaunchRun, d driver.Driver) {
	rr := s.relaunch
	var armed []int
	rr.mu.Lock()
	for i := range run.Rows {
		if _, ok := rr.armed[relaunchRowRef{run.ID, i}]; ok {
			armed = append(armed, i)
		}
	}
	due := run.LastLaunch.IsZero() || !rr.now().Before(run.LastLaunch.Add(time.Duration(run.Gap)*time.Second))
	rr.mu.Unlock()

	if len(armed) == 0 && !due {
		return
	}
	items, complete := s.runtimeSessions(ctx, d, run.Runtime)
	if !complete {
		return // an incomplete listing proves nothing about which sessions are there
	}

	if len(armed) == 0 {
		count := 0
		for i, row := range run.Rows {
			if count >= run.Batch {
				break
			}
			if row.State == fleet.RelaunchRowWaiting && s.armRow(ctx, run, d, i, items) {
				count++
			}
		}
		return
	}

	for _, i := range armed {
		rr.mu.Lock()
		at := rr.armed[relaunchRowRef{run.ID, i}]
		rr.mu.Unlock()
		if rr.now().Sub(at) < relaunchReadGap {
			return // every row of a batch was armed in one pass
		}
	}
	for _, i := range armed {
		s.launchRow(ctx, run, d, i, items)
	}
}

// notReady is why a session may not be closed now, or "" when it may.
func (s *Service) notReady(st fleet.SessionState, id string) string {
	switch {
	case st.Prompt != nil:
		return fleet.RelaunchPrompt
	case st.WaitingOn == fleet.WaitingUnsentInput || st.ComposerDigest != "":
		return fleet.RelaunchUnsentInput
	case s.holds.openFor(id):
		return fleet.RelaunchInputPending
	}
	switch st.Status {
	case fleet.StatusIdle, fleet.StatusQuotaBlocked:
		return ""
	case fleet.StatusWaitingInput:
		return fleet.RelaunchPrompt
	case fleet.StatusUnknown, "":
		return fleet.RelaunchStateUnread
	}
	return fleet.RelaunchWorking
}

// readReady reads the session's state and judges it.
func (s *Service) readReady(ctx context.Context, d driver.Driver, run *relaunchRun, row *relaunchRow) (reason, errText string) {
	cctx, cancel := s.driverCtx(ctx, d)
	defer cancel()
	req := s.relaunchCaller(run)
	req.Expect.StartedAt = row.StartedAt
	st, err := d.State(cctx, req, fleet.SessionRef{Machine: s.self, ID: row.ID})
	if err != nil {
		return fleet.RelaunchStateUnread, err.Error()
	}
	return s.notReady(st, row.ID), ""
}

// locateRow finds the row's session in a complete listing, following a rename and
// refusing a different run under the same id. It reports the reason to skip the
// row when the session is not there.
func (s *Service) locateRow(run *relaunchRun, i int, items []fleet.Session) (fleet.Session, string) {
	row := run.Rows[i]
	for _, it := range items {
		if it.ID == row.ID {
			if row.StartedAt != nil && it.StartedAt != nil && !row.StartedAt.Equal(*it.StartedAt) {
				return fleet.Session{}, fleet.RelaunchSessionReplaced
			}
			return it, ""
		}
	}
	// Renamed: the same start and the same conversation (or, before either has
	// one, the same folder) under another id. More than one such session is not
	// an answer.
	var found []fleet.Session
	for _, it := range items {
		if row.StartedAt == nil || it.StartedAt == nil || !row.StartedAt.Equal(*it.StartedAt) {
			continue
		}
		if conv := conversationID(it); row.Conversation != "" && conv != "" {
			if conv == row.Conversation {
				found = append(found, it)
			}
		} else if it.Cwd == row.Cwd {
			found = append(found, it)
		}
	}
	if len(found) != 1 {
		return fleet.Session{}, fleet.RelaunchSessionGone
	}
	s.relaunch.update(func() { row.ID = found[0].ID })
	return found[0], ""
}

func conversationID(s fleet.Session) string {
	if s.Conversation == nil || !s.Conversation.Known {
		return ""
	}
	return s.Conversation.ID
}

// recordRow copies into row what a listing and the service's records say about
// the session now, so the row can start it again after the close deletes them.
func (s *Service) recordRow(rt fleet.RuntimeId, row *relaunchRow, sess fleet.Session) {
	row.Name, row.Cwd, row.Agent = sess.Name, sess.Cwd, sess.Agent
	if row.Name == "" {
		row.Name = sess.ID
	}
	row.StartedAt = sess.StartedAt
	row.Account = sess.Account
	// muster #1026: the sleep time in effect, so a session a route put to sleep
	// differently is brought back the same way.
	row.SleepAfter = sess.SleepAfter
	// muster #935: what the session ran under, before the close deletes the
	// listing; a later read that says nothing keeps what was recorded.
	if sess.State.Sandbox != nil {
		row.Ran = cloneSandboxState(sess.State.Sandbox)
	}
	row.Sandboxed = row.Sandboxed || sess.State.Sandbox != nil
	row.Labels = fleet.CopyLabels(s.labels.get(rt, sess.ID, sess.StartedAt))
	if c := conversationID(sess); c != "" {
		row.Conversation = c
	}
	// muster #611: a confirmed switch is on the service's record of this run,
	// not on the runtime's listing.
	if rec, ok := s.history.seenRecipe(rt, sess.ID); ok && sameRun(&rec, sess.StartedAt, time.Time{}) {
		row.Model, row.Effort = rec.SetModel, rec.SetEffort
		// muster #612: the relaunched session was opened by whoever opened this
		// one, not by the run.
		row.OpenedBy, row.Parent = rec.OpenedBy, rec.Parent
		if rec.Launch != nil && rec.Launch.Recipe != nil {
			row.Recipe = rec.Launch.Recipe
		}
		// muster #795: a listing that could not name the account does not
		// unbind it.
		if row.Account == "" && rec.Launch != nil {
			row.Account = rec.Launch.Account
		}
	}
}

// refreshRow is recordRow on a row the run already holds.
func (s *Service) refreshRow(run *relaunchRun, i int, sess fleet.Session) {
	next := *run.Rows[i]
	s.recordRow(run.Runtime, &next, sess)
	if !reflect.DeepEqual(next, *run.Rows[i]) {
		s.relaunch.update(func() { *run.Rows[i] = next })
	}
}

// recipeSkip is why the recorded launch cannot be repeated, or "". A session with
// no record needs the run's assumeOrdinaryLaunch; that stands in only for what
// was not recorded.
func (s *Service) recipeSkip(run *relaunchRun, i int) (reason, errText string) {
	row := run.Rows[i]
	rr := s.relaunch
	rr.mu.Lock()
	env := rr.env[relaunchRowRef{run.ID, i}]
	rr.mu.Unlock()
	if len(row.EnvNames) > 0 && env == nil {
		return fleet.RelaunchEnvironmentLost, "the environment given to the run is no longer held"
	}
	rec := row.Recipe
	if rec == nil {
		if !run.Assume {
			return fleet.RelaunchLaunchUnrecorded, ""
		}
		return "", ""
	}
	switch {
	case len(rec.EnvNames) > 0 && env == nil:
		return fleet.RelaunchCallerEnvironment, "send env for this session: " + strings.Join(rec.EnvNames, ", ")
	case rec.AgentSpecSet:
		return fleet.RelaunchAgentSpec, ""
	case rec.SandboxUnknown && !run.Assume:
		return fleet.RelaunchLaunchUnrecorded, "what sandbox the create asked for is not recorded"
	case env != nil && !slices.Equal(envNames(env), rec.EnvNames):
		return fleet.RelaunchEnvironmentMismatch,
			"env must name exactly what the session was created with: " + strings.Join(rec.EnvNames, ", ")
	}
	return "", ""
}

// armRow runs every check that must pass before a close and takes the first state
// read. It reports whether the row is now armed. A row that can never pass is
// skipped; one that is only busy is skipped under `now` and left waiting under
// `at-idle`.
func (s *Service) armRow(ctx context.Context, run *relaunchRun, d driver.Driver, i int, items []fleet.Session) bool {
	rr := s.relaunch
	row := run.Rows[i]
	sess, reason := s.locateRow(run, i, items)
	if reason != "" {
		s.skipRow(run, i, reason, "")
		return false
	}
	s.refreshRow(run, i, sess)
	if reason, errText := s.recipeSkip(run, i); reason != "" {
		s.skipRow(run, i, reason, errText)
		return false
	}
	// Under at-idle a session the listing already shows busy is left for a later
	// pass without being read, marked or checked any further. One the listing
	// says nothing about is read.
	if run.When == fleet.RelaunchAtIdle {
		if reason := s.notReady(sess.State, row.ID); reason != "" && reason != fleet.RelaunchStateUnread {
			s.busy(run, i, reason, "")
			return false
		}
	}
	// A session kept by its background tasks is not read again on every pass.
	rr.mu.Lock()
	early := rr.now().Before(rr.tasks[relaunchRowRef{run.ID, i}].lookAt)
	rr.mu.Unlock()
	if early {
		return false
	}
	// A cheap read before the mark.
	if reason, errText := s.readReady(ctx, d, run, row); reason != "" {
		s.busy(run, i, reason, errText)
		return false
	}
	if reason, errText := s.preflight(ctx, run, d, i, sess, items); reason != "" {
		s.skipRow(run, i, reason, errText)
		return false
	}
	if reason, errText := s.conversationSkip(ctx, run, d, row); reason != "" {
		s.skipRow(run, i, reason, errText)
		return false
	}
	// Before the mark and the second state read, which stays the last one.
	if !s.clearOfTasks(ctx, run, d, i) {
		return false
	}
	if !s.markRelaunch(run.Runtime, row.ID) {
		s.busy(run, i, fleet.RelaunchInputPending, "a call that changes the session is in progress")
		return false
	}
	if reason, errText := s.readReady(ctx, d, run, row); reason != "" {
		rr.unmark(run.Runtime, row.ID)
		s.busy(run, i, reason, errText)
		return false
	}
	rr.mu.Lock()
	rr.armed[relaunchRowRef{run.ID, i}] = rr.now()
	rr.mu.Unlock()
	return true
}

// busy is a session that could be relaunched later but not now.
func (s *Service) busy(run *relaunchRun, i int, reason, errText string) {
	rr := s.relaunch
	if run.When == fleet.RelaunchNow {
		s.skipRow(run, i, reason, errText)
		return
	}
	rr.unmark(run.Runtime, run.Rows[i].ID)
	rr.mu.Lock()
	delete(rr.armed, relaunchRowRef{run.ID, i})
	rr.mu.Unlock()
	s.forgetTasks(run, i)
}

// taskWait is what a run remembers of a row its background tasks keep.
type taskWait struct {
	// lookAt is when the session is read again.
	lookAt time.Time
	// unknownSince is when the list was first not known, zero once it was.
	unknownSince time.Time
}

// forgetTasks drops what was remembered of a waiting row's tasks, and takes their
// reason off the row. An unchanged row is not written.
func (s *Service) forgetTasks(run *relaunchRun, i int) {
	rr := s.relaunch
	row := run.Rows[i]
	rr.mu.Lock()
	delete(rr.tasks, relaunchRowRef{run.ID, i})
	rr.mu.Unlock()
	if row.Reason != "" || row.Error != "" {
		rr.update(func() { row.Reason, row.Error = "", "" })
	}
}

// clearOfTasks reports whether no background task keeps the row's session from
// being closed (muster #973). When one does, or that cannot be told, it ends the
// row or leaves it waiting with the reason on it.
func (s *Service) clearOfTasks(ctx context.Context, run *relaunchRun, d driver.Driver, i int) bool {
	rr := s.relaunch
	row := run.Rows[i]
	reason, errText := s.openTasksReason(ctx, d, run, row)
	switch {
	case reason == "":
		s.forgetTasks(run, i)
		return true
	case reason == fleet.RelaunchSessionReplaced,
		// A list not known yet is waited for under `now` too.
		run.When == fleet.RelaunchNow && reason != fleet.RelaunchOpenTasksUnknown:
		s.skipRow(run, i, reason, errText)
		return false
	}
	ref := relaunchRowRef{run.ID, i}
	now := rr.now()
	rr.mu.Lock()
	wait := rr.tasks[ref]
	gap := relaunchReadGap
	switch reason {
	case fleet.RelaunchOpenTasks:
		gap, wait.unknownSince = relaunchTaskLookGap, time.Time{}
	case fleet.RelaunchOpenTasksUnknown:
		if wait.unknownSince.IsZero() {
			wait.unknownSince = now
		}
	}
	wait.lookAt = now.Add(gap)
	rr.tasks[ref] = wait
	rr.mu.Unlock()
	if reason == fleet.RelaunchOpenTasksUnknown && now.Sub(wait.unknownSince) >= relaunchTasksUnknownWait {
		s.skipRow(run, i, reason, errText)
		return false
	}
	rr.unmark(run.Runtime, row.ID)
	if row.Reason != reason || row.Error != errText {
		rr.update(func() { row.Reason, row.Error = reason, errText })
	}
	return false
}

// openTasksReason is why background work keeps the row's session from being
// closed, or "". It is a read of its own, next to readReady and never instead of
// it: the single-session read may answer from an earlier capture of the screen.
func (s *Service) openTasksReason(ctx context.Context, d driver.Driver, run *relaunchRun, row *relaunchRow) (reason, errText string) {
	if run.IgnoreOpenTasks || !d.Capabilities().ReportsOpenTasks {
		return "", ""
	}
	reader, ok := d.(driver.SessionReader)
	if !ok {
		return fleet.RelaunchOpenTasksUnknown, "this runtime has no single-session read"
	}
	cctx, cancel := s.driverCtx(ctx, d)
	defer cancel()
	req := s.relaunchCaller(run)
	req.Expect.StartedAt = row.StartedAt
	read, err := reader.ReadSession(cctx, req, fleet.SessionRef{Machine: s.self, ID: row.ID}, nil)
	switch {
	case err != nil:
		return fleet.RelaunchStateUnread, err.Error()
	case read.Session == nil:
		return fleet.RelaunchStateUnread, "the session was not there to be read"
	case row.StartedAt != nil && read.Session.StartedAt != nil && !row.StartedAt.Equal(*read.Session.StartedAt):
		return fleet.RelaunchSessionReplaced, ""
	}
	tasks := read.Session.State.OpenTasks
	switch {
	case tasks == nil:
		return fleet.RelaunchOpenTasksUnknown, "which background tasks are open is not known"
	case len(tasks) == 0:
		return "", ""
	}
	return fleet.RelaunchOpenTasks, openTasksText(tasks)
}

// openTasksText names the tasks a row is kept by. It carries no ages, so a row
// whose tasks have not changed is not written again.
func openTasksText(tasks []fleet.OpenTask) string {
	named := make([]string, 0, relaunchTasksNamed)
	for _, t := range tasks[:min(len(tasks), relaunchTasksNamed)] {
		named = append(named, fmt.Sprintf("%s %s (%s)",
			logtext.Text(string(t.Kind), relaunchTaskFieldMax),
			logtext.Text(t.ID, relaunchTaskFieldMax),
			logtext.Text(t.Tool, relaunchTaskFieldMax)))
	}
	out := "open tasks: " + strings.Join(named, ", ")
	if more := len(tasks) - len(named); more > 0 {
		out += fmt.Sprintf(", and %d more", more)
	}
	return out
}

// preflight asks, before anything is closed, whether a create of this session
// would be accepted today and would be no less confined: no other session holds
// its conversation, the runtime is up, the folder and every file the launch names
// are there, the permission mode to ask for is known, this machine's policies and
// the authority carried forward accept the request, and the new session is no
// less confined than the one that ran (confinementLost). It sets row.Mode.
func (s *Service) preflight(ctx context.Context, run *relaunchRun, d driver.Driver, i int, sess fleet.Session, items []fleet.Session) (reason, errText string) {
	row := run.Rows[i]
	cctx, cancel := s.driverCtx(ctx, d)
	defer cancel()
	if u, down := s.registeredRuntimeDown(cctx, run.Runtime, d); down {
		return fleet.RelaunchRuntimeUnavailable, u.reason
	}
	if info, err := os.Stat(string(row.Cwd)); err != nil {
		return fleet.RelaunchFolderUnusable, err.Error()
	} else if !info.IsDir() {
		return fleet.RelaunchFolderUnusable, "not a directory"
	}
	if other, ok := holderOf(items, row.Conversation, sess.ID); ok {
		return fleet.RelaunchConversationLive, "the conversation is also running as session " + other
	}
	mode, ok := relaunchMode(row, sess, d.Capabilities().CreatePermissionModes)
	if !ok {
		if mode == "" {
			return fleet.RelaunchModeUnknown, "the session's permission mode was not read and none is recorded"
		}
		return fleet.RelaunchModeUnknown, "the session runs in mode " + mode + ", which a create cannot ask for"
	}
	if mode != row.Mode {
		s.relaunch.update(func() { row.Mode = mode })
	}
	body := s.relaunchBody(run, i)
	var files []fleet.AbsolutePath
	files = append(files, body.McpConfig...)
	if body.ContextRef != "" {
		files = append(files, body.ContextRef)
	}
	for _, path := range files {
		f, err := os.Open(string(path))
		if err != nil {
			return fleet.RelaunchFileUnreadable, err.Error()
		}
		_ = f.Close()
	}
	if _, _, ferr := s.prepareRelaunch(cctx, run, d, i, body); ferr != nil {
		return fleet.RelaunchCreateRefused, ferr.Message
	}
	// muster #795: an account that can no longer be used is found before the
	// close, not after the session is gone.
	if ac, ok := d.(driver.AccountChecker); ok {
		if err := ac.CheckAccount(localSpec(s.self, body)); err != nil {
			return fleet.RelaunchCreateRefused, err.Error()
		}
	}
	return s.confinementLost(d, row, body)
}

// confinementLost is what a create of body would no longer give the session that
// the one it replaces had: its sandbox.
//
// A session opened by a build that had marker rules (the recipe carries one), or
// with no recipe at all, is also held to the profile it actually ran under when
// the row was recorded (muster #935): the create may narrow it or keep it, never
// widen it.
func (s *Service) confinementLost(d driver.Driver, row *relaunchRow, body *createSessionBody) (reason, errText string) {
	if row.Sandboxed && body.Sandbox == nil {
		return fleet.RelaunchSandboxLost, "the session runs in a sandbox and a create of it today would have none"
	}
	if row.Recipe == nil || row.Recipe.LegacyMarker != "" {
		if row.Sandboxed && row.Ran == nil {
			return fleet.RelaunchSandboxLost, "the session ran in a sandbox opened by a build that did not record its profile, so a create of it today cannot be shown to stay within what ran"
		}
		if row.Ran != nil && body.Sandbox != nil {
			if err := resolvedSandbox(*body.Sandbox).Within(ranSandbox(row.Ran)); err != nil {
				return fleet.RelaunchSandboxLost, "the session ran in a sandbox and a create of it today would grant more than it ran with: " + err.Error()
			}
		}
	}
	return "", ""
}

// cloneSandboxState copies a reported sandbox profile, so the row never aliases
// what a driver returned.
func cloneSandboxState(st *fleet.SandboxState) *fleet.SandboxState {
	if st == nil {
		return nil
	}
	c := *st
	c.Denies = slices.Clone(st.Denies)
	c.ReadPaths = slices.Clone(st.ReadPaths)
	c.WritePaths = slices.Clone(st.WritePaths)
	if st.PackageCache != nil {
		pc := *st.PackageCache
		pc.Managers = slices.Clone(pc.Managers)
		c.PackageCache = &pc
	}
	return &c
}

// resolvedSandbox resolves the links in a create's requested paths, so they
// compare with a running sandbox's report, whose paths are resolved.
func resolvedSandbox(sb fleet.SandboxSpec) fleet.SandboxSpec {
	sb = cloneSandbox(sb)
	for i, p := range sb.ReadPaths {
		sb.ReadPaths[i] = fleet.AbsolutePath(sandbox.ResolvePath(string(p)))
	}
	for i, p := range sb.WritePaths {
		sb.WritePaths[i] = fleet.AbsolutePath(sandbox.ResolvePath(string(p)))
	}
	if sb.PackageCache != nil {
		sb.PackageCache.Path = fleet.AbsolutePath(sandbox.ResolvePath(string(sb.PackageCache.Path)))
	}
	return sb
}

// ranSandbox is the limit a running session's report stands for: the network and
// granted paths it ran with, and a shared package cache (a private cache is the
// session's own copy; its seed is not in the report).
func ranSandbox(st *fleet.SandboxState) fleet.SandboxSpec {
	sb := fleet.SandboxSpec{
		Network:    st.Network,
		ReadPaths:  slices.Clone(st.ReadPaths),
		WritePaths: slices.Clone(st.WritePaths),
	}
	if pc := st.PackageCache; pc != nil && pc.Mode == fleet.PackageCacheShared {
		sb.PackageCache = &fleet.SandboxPackageCache{Path: pc.Path, Mode: pc.Mode}
		sb.WritePaths = append(sb.WritePaths, pc.Path)
	}
	return sb
}

// relaunchMode is the permission mode to ask for, so that the new session does
// not come back in a wider one than the closed one: the mode the listing reads
// now, else an ordinary mode its create asked for by name. Nothing older is
// trusted: a session can have changed mode since it was last read. ok is false
// when neither is known, or the mode read cannot be asked for. A runtime that
// takes no mode at create needs none.
func relaunchMode(row *relaunchRow, sess fleet.Session, createModes []string) (mode string, ok bool) {
	if len(createModes) == 0 {
		return "", true
	}
	mode = observedMode(sess)
	if mode == "" && row.Recipe != nil {
		mode = row.Recipe.PermissionMode
	}
	return mode, slices.Contains(createModes, mode)
}

// holderOf is a listed session other than self that holds conversation.
func holderOf(items []fleet.Session, conversation, self string) (string, bool) {
	if conversation == "" {
		return "", false
	}
	for _, it := range items {
		if it.ID != self && conversationID(it) == conversation {
			return it.ID, true
		}
	}
	return "", false
}

// conversationSkip: the conversation must be known and its record must hold
// something, or there is nothing a resume would bring back.
func (s *Service) conversationSkip(ctx context.Context, run *relaunchRun, d driver.Driver, row *relaunchRow) (reason, errText string) {
	if row.Conversation == "" {
		return fleet.RelaunchConversationUnknown, ""
	}
	reader, ok := d.(driver.RecordReader)
	if !ok {
		return fleet.RelaunchConversationUnknown, "this runtime's record cannot be read"
	}
	cctx, cancel := s.driverCtx(ctx, d)
	defer cancel()
	req := s.relaunchCaller(run)
	req.Expect.StartedAt = row.StartedAt
	page, err := reader.Record(cctx, req, fleet.SessionRef{Machine: s.self, ID: row.ID}, fleet.RecordQuery{Limit: 1})
	if err != nil {
		return fleet.RelaunchConversationUnknown, err.Error()
	}
	if len(page.Messages) == 0 {
		return fleet.RelaunchConversationEmpty, ""
	}
	return "", ""
}

// launchRow closes an armed row's session and creates it again. Everything is
// read again immediately before the close.
func (s *Service) launchRow(ctx context.Context, run *relaunchRun, d driver.Driver, i int, items []fleet.Session) {
	rr := s.relaunch
	row := run.Rows[i]
	id := row.ID
	rr.mu.Lock()
	delete(rr.armed, relaunchRowRef{run.ID, i})
	rr.mu.Unlock()

	sess, reason := s.locateRow(run, i, items)
	if reason != "" || sess.ID != id {
		rr.unmark(run.Runtime, id)
		if reason != "" {
			s.skipRow(run, i, reason, "")
		}
		return // a rename moved it: the next pass arms it under its new id
	}
	s.refreshRow(run, i, sess)
	// A task may have started since the row was armed. The state is read after it.
	if !s.clearOfTasks(ctx, run, d, i) {
		return
	}
	if reason, errText := s.readReady(ctx, d, run, row); reason != "" {
		s.busy(run, i, reason, errText)
		return
	}
	if reason, errText := s.preflight(ctx, run, d, i, sess, items); reason != "" {
		s.skipRow(run, i, reason, errText)
		return
	}
	// muster #766: read while the old session is there, and only when this listing
	// shows the conversation that is about to be resumed. Always assigned, so a row
	// that went back to waiting keeps none from before.
	var handle string
	if conversationID(sess) == row.Conversation {
		handle, _ = s.sessionHandle(run.Runtime, row.ID, sess.StartedAt)
	}
	stopped := false
	saveErr := rr.update(func() {
		// closed: the service is stopping, so no further session is closed.
		if run.Cancel || run.Stop || rr.closed {
			stopped = true
			return
		}
		row.State, row.Reason, row.Error = fleet.RelaunchRowClosing, "", ""
		row.ClosedAt, row.Handle = rr.now(), handle
	})
	if !stopped && saveErr != nil {
		// Without the row on disk a restart could not bring the session back.
		rr.update(func() {
			row.State, row.ClosedAt = fleet.RelaunchRowWaiting, time.Time{}
			run.Stop = true
			run.Warnings = append(run.Warnings, "stopped: the run could not be saved, so no further session is closed")
		})
		stopped = true
	}
	if stopped {
		rr.unmark(run.Runtime, row.ID)
		return
	}

	req := s.relaunchCaller(run)
	req.Expect.StartedAt = row.StartedAt
	err := s.closeForRelaunch(ctx, req, row.ID, run.Runtime, closedForOf(run.StartedBy, "relaunch"))
	s.lists.invalidate()
	s.auditRelaunch(run, GrantClose, row.ID, err)
	rr.update(func() { run.Open, run.LastLaunch = true, rr.now() })
	if err != nil {
		s.recoverClosing(ctx, run, d, i, err)
		return
	}
	rr.update(func() { row.State, row.Closed = fleet.RelaunchRowCreating, true })
	s.createRow(ctx, run, d, i)
}

// recoverClosing settles a row left in `closing`, by a restart (closeErr nil) or
// by a close that reported closeErr: if the same run is still there nothing
// happened, and if it is gone it is brought back.
func (s *Service) recoverClosing(ctx context.Context, run *relaunchRun, d driver.Driver, i int, closeErr error) {
	// muster #828: a close nobody answered may still take effect, so it is not
	// "refused". The row stays `closing`, and a later pass reads what became of it.
	var unanswered *fleet.Error
	if errors.As(closeErr, &unanswered) && unanswered.Reason == fleet.ReasonOutcomeUnknown {
		return
	}
	rr := s.relaunch
	row := run.Rows[i]
	items, complete := s.runtimeSessions(ctx, d, run.Runtime)
	if !complete {
		return
	}
	marked := row.ID
	sess, reason := s.locateRow(run, i, items)
	switch reason {
	case "":
		// Both ids: a rename found here moved the row off the one that is marked.
		rr.unmark(run.Runtime, marked)
		rr.unmark(run.Runtime, sess.ID)
		rr.mu.Lock()
		env := rr.env[relaunchRowRef{run.ID, i}]
		rr.mu.Unlock()
		switch {
		case len(row.EnvNames) > 0 && env == nil:
			s.skipRow(run, i, fleet.RelaunchEnvironmentLost, "")
		case closeErr != nil:
			s.skipRow(run, i, fleet.RelaunchCloseRefused, closeErr.Error())
		default:
			// The restart came before the close: check it again from the start.
			rr.update(func() { row.State = fleet.RelaunchRowWaiting })
		}
	default:
		// Gone, or the id holds another run now: ours was closed.
		rr.update(func() { row.State, row.Closed = fleet.RelaunchRowCreating, true })
	}
}

// ---------------------------------------------------------------------------
// Creating again
// ---------------------------------------------------------------------------

// relaunchBody is the create request that starts a row's session the way it was
// started.
func (s *Service) relaunchBody(run *relaunchRun, i int) *createSessionBody {
	rr := s.relaunch
	row := run.Rows[i]
	rr.mu.Lock()
	env := maps.Clone(rr.env[relaunchRowRef{run.ID, i}])
	rr.mu.Unlock()
	rec := row.Recipe
	if rec == nil {
		rec = &launchRecipe{Agent: row.Agent}
	}
	body := &createSessionBody{
		Runtime: run.Runtime,
		Cwd:     row.Cwd,
		// muster #795: the same account, and none where it had none.
		Account:            row.Account,
		keepUnboundAccount: row.Account == "",
		Agent:              rec.Agent,
		Model:              firstNonEmpty(row.Model, rec.Model),
		Effort:             firstNonEmpty(row.Effort, rec.Effort),
		// The name is asked for exactly as it is listed.
		Name:                 row.Name,
		RemoteControl:        rec.RemoteControl,
		ContextRef:           rec.ContextRef,
		McpConfig:            slices.Clone(rec.McpConfig),
		Sandbox:              copySandbox(rec.Sandbox),
		noPackageCache:       rec.NoPackageCache,
		IsolateEnvironment:   rec.IsolateEnvironment,
		IsolateConfiguration: rec.IsolateConfiguration,
		TrustCwd:             rec.TrustCwd,
		StatusLinePlanLimits: rec.StatusLinePlanLimits,
		Consents:             slices.Clone(rec.Consents),
		Env:                  env,
		Resume:               row.Conversation,
		Labels:               fleet.CopyLabels(row.Labels),
		PermissionMode:       row.Mode,
		// muster #1026: the sleep time the closed session was held to, carried so
		// the replacement is not parked against the caller's wish. Marked carried
		// so a value this machine can no longer honour is dropped to the default
		// (applySleepPolicy), never refused: a sleep time must not cost a session.
		SleepAfter:   row.SleepAfter,
		sleepCarried: row.SleepAfter != "",
	}
	return body
}

// relaunchRequest is the request context a run's own calls are made in: the
// principal that started it, with the authority it was checked for.
func (s *Service) relaunchRequest(ctx context.Context, run *relaunchRun) *http.Request {
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/", nil) // a constant method and URL cannot fail
	if run.Principal != "" {
		p := Principal{Name: run.Principal, Grants: []Grant{GrantCreate, GrantClose, GrantSend}}
		r = r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
	}
	return r
}

func (s *Service) relaunchCaller(run *relaunchRun) fleet.Request {
	return fleet.Request{Caller: fleet.Caller{Principal: run.Principal}, RuntimeHint: run.Runtime}
}

// prepareRelaunch puts a row's create through what the create route puts one
// through. body is rewritten in place.
func (s *Service) prepareRelaunch(ctx context.Context, run *relaunchRun, d driver.Driver, i int, body *createSessionBody) (*http.Request, resumeLaunch, *fleet.Error) {
	r := s.relaunchRequest(ctx, run)
	// The recipe's sandbox is what the first create asked for, so it is what
	// this one records as its own.
	var own *fleet.SandboxSpec
	if rec := run.Rows[i].Recipe; rec != nil {
		own = rec.Sandbox
	}
	r = captureOwnSandbox(r, own)
	launch, ferr := s.prepareLocalCreate(r, s.self, run.Runtime, d, body)
	return r, launch, ferr
}

// createRow brings back a row whose session is closed: it adopts the session if a
// create already started it, and creates it otherwise.
func (s *Service) createRow(ctx context.Context, run *relaunchRun, d driver.Driver, i int) {
	rr := s.relaunch
	row := run.Rows[i]
	// Also lets the driver drop what it remembered of the closed session, so the
	// name is asked for as a new one.
	items, complete := s.runtimeSessions(ctx, d, run.Runtime)
	if !complete {
		return
	}
	// muster #749: a close this process did not finish (the service restarted in
	// the middle of it) has taken nothing back yet.
	s.closeWaiting(ctx, d, row.ID).carried()
	for _, it := range items {
		if it.ID != row.ID {
			continue
		}
		if row.StartedAt != nil && it.StartedAt != nil && row.StartedAt.Equal(*it.StartedAt) {
			return // the closed session is still listed
		}
		// Only after a create was attempted: before one, a session of that name
		// is somebody else's.
		if row.Tries > 0 && s.ownCreate(row, it) {
			s.adoptRow(ctx, run, d, i, it)
			return
		}
	}
	// Two sessions on one conversation would write over each other.
	if other, ok := holderOf(items, row.Conversation, ""); ok {
		rr.update(func() { row.NewID = other })
		s.endRow(run, i, fleet.RelaunchRowFailed, fleet.RelaunchConversationLive,
			"the conversation is already running as session "+other+"; no second one was started")
		return
	}

	rr.mu.Lock()
	env := rr.env[relaunchRowRef{run.ID, i}]
	rr.mu.Unlock()
	if len(row.EnvNames) > 0 && env == nil {
		s.lostRow(run, i, fleet.RelaunchEnvironmentLost,
			"the environment given to the run is no longer held; it named "+strings.Join(row.EnvNames, ", "))
		return
	}
	if row.Tries >= relaunchCreateTries {
		s.lostRow(run, i, fleet.RelaunchCreateFailed, row.Error)
		return
	}

	// The session is closed: it is created even if this cannot be saved, and the
	// conversation check above keeps a restart from starting a second one.
	rr.update(func() {
		row.Tries++
		row.CreateKey = "relaunch-" + run.ID + "-" + randomHex()
		row.NoAnswer = false
	})
	cctx, cancel := s.driverCtx(ctx, d)
	defer cancel()
	body := s.relaunchBody(run, i)
	r, launch, ferr := s.prepareRelaunch(cctx, run, d, i, body)
	var sess fleet.Session
	var err error
	var made createOrigin
	if ferr == nil {
		// The machine's configuration may have changed since the close.
		if reason, errText := s.confinementLost(d, row, body); reason != "" {
			s.lostRow(run, i, reason, errText)
			return
		}
	}
	spec := localSpec(s.self, body)
	endName := func(error) {}
	defer func() { endName(nil) }()
	if ferr != nil {
		err = ferr
	} else {
		made = createOrigin{at: s.history.now(), openedBy: row.OpenedBy, parent: row.Parent, route: "relaunch/" + run.ID}
		// muster #926: numbered around a held name. The row, not CreateKey,
		// names the create: each try has a new key.
		var createCtx context.Context
		createCtx, endName = s.beginCreateName(cctx, s.relaunchCaller(run), d, run.Runtime,
			"relaunch/"+run.ID+"/"+strconv.Itoa(i), spec)
		sess, err = d.Create(createCtx, s.relaunchCaller(run), row.CreateKey, spec)
		s.lists.invalidate()
		s.auditRelaunch(run, GrantCreate, row.ID, err)
		// The gap to the next batch is measured from the last launch.
		rr.update(func() { run.LastLaunch = rr.now() })
	}
	if err != nil {
		endName(err)
		rr.update(func() { row.Error, row.RetryAt = err.Error(), rr.now().Add(relaunchCreateRetryGap) })
		if row.Tries >= relaunchCreateTries {
			// The last attempt may still have started it; the next pass looks
			// before it gives up.
			log.Printf("muster: relaunch %s: session %q could not be created: %s (#714)",
				run.ID, row.ID, logtext.Text(err.Error(), auditErrorMax))
		}
		return
	}
	s.completeCreate(cctx, r, d, &sess, spec, run.Runtime, true, launch, made)
	endName(nil)
	rr.update(func() { row.NewID, row.Progress, row.Error = sess.ID, rr.now(), "" })
	if sess.ID != row.ID {
		s.endRow(run, i, fleet.RelaunchRowFailed, fleet.RelaunchNameTaken,
			"the name is taken; the session was started as "+sess.ID)
		return
	}
	rr.update(func() { row.State = fleet.RelaunchRowSettling })
}

// ownCreate reports whether a listed session is the one this run's own create
// started: the saved name and folder, started after the close, holding the
// conversation when the listing shows one.
func (s *Service) ownCreate(row *relaunchRow, it fleet.Session) bool {
	if it.Cwd != row.Cwd || (it.Name != "" && it.Name != row.Name) {
		return false
	}
	// A runtime may report its start time to the second.
	if it.StartedAt == nil || it.StartedAt.Before(row.ClosedAt.Truncate(time.Second)) {
		return false
	}
	conv := conversationID(it)
	return conv == "" || conv == row.Conversation
}

// adoptRow records a session this run already started, as its create would have.
func (s *Service) adoptRow(ctx context.Context, run *relaunchRun, d driver.Driver, i int, sess fleet.Session) {
	rr := s.relaunch
	cctx, cancel := s.driverCtx(ctx, d)
	defer cancel()
	body := s.relaunchBody(run, i)
	r, launch, ferr := s.prepareRelaunch(cctx, run, d, i, body)
	if ferr != nil {
		log.Printf("muster: relaunch %s: adopted session %q keeps no launch record: %s (#714)",
			run.ID, sess.ID, logtext.Text(ferr.Message, auditErrorMax))
	}
	// The run started this session after it closed the old one (muster #611).
	made := createOrigin{at: run.Rows[i].ClosedAt, openedBy: run.Rows[i].OpenedBy, parent: run.Rows[i].Parent, route: "relaunch/" + run.ID}
	// muster #795: a listing that could not name the account does not unbind it.
	if sess.Account == "" {
		sess.Account = run.Rows[i].Account
	}
	s.completeCreate(cctx, r, d, &sess, localSpec(s.self, body), run.Runtime, true, launch, made)
	rr.update(func() {
		row := run.Rows[i]
		row.State, row.NewID, row.Progress, row.Error = fleet.RelaunchRowSettling, sess.ID, rr.now(), ""
	})
}

// lostRow ends a row whose session was closed and is not coming back.
func (s *Service) lostRow(run *relaunchRun, i int, reason, errText string) {
	s.endRow(run, i, fleet.RelaunchRowFailed, reason, errText)
}

func randomHex() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// localSpec is the driver's view of a create this machine serves.
func localSpec(machine fleet.MachineId, body *createSessionBody) fleet.SessionSpec {
	return fleet.SessionSpec{
		// Machine is filled from the URL path, not the request body (session.go's
		// SessionSpec doc comment) — the wire body deliberately does not repeat a
		// value the path already carries.
		Machine: machine, Runtime: body.Runtime, Cwd: body.Cwd,
		Agent: body.Agent, AgentSpec: body.AgentSpec, Model: body.Model, Effort: body.Effort,
		Name: body.Name, Prompt: body.Prompt, ContextRef: body.ContextRef,
		RemoteControl: body.RemoteControl,
		Account:       body.Account, KeepUnboundAccount: body.keepUnboundAccount,
		TrustCwd: body.TrustCwd, Env: body.Env, Resume: body.Resume,
		ConversationId: body.ConversationId, IsolateEnvironment: body.IsolateEnvironment,
		IsolateConfiguration: body.IsolateConfiguration,
		StatusLinePlanLimits: body.StatusLinePlanLimits,
		Sandbox:              body.Sandbox,
		PermissionMode:       body.PermissionMode, Consents: body.Consents,
		McpConfig: body.McpConfig, Labels: body.Labels,
		Settings: body.Settings,
		// muster #1026: the sleep time in effect, resolved by applySleepPolicy.
		SleepAfter: body.SleepAfter,
	}
}

// ---------------------------------------------------------------------------
// Watching the new session
// ---------------------------------------------------------------------------

// retryOption is the option of the runtime's startup menu that tries again,
// 1-based, or 0 when p is not that menu. A prompt that offers free text is a
// question from the agent, never the menu. One with no kind is the menu only
// with exactly one option that reads "Retry now" and nothing more.
func retryOption(p *fleet.SessionPrompt) int {
	choice, count := 0, 0
	for n, o := range p.Options {
		text := strings.ToLower(strings.TrimSpace(o))
		if strings.HasPrefix(text, "type something") || strings.HasPrefix(text, "chat about") {
			return 0
		}
		if text == "retry now" || p.Kind != "" && strings.HasPrefix(text, "retry now") {
			count++
			if choice == 0 {
				choice = n + 1
			}
		}
	}
	switch {
	case p.Kind == fleet.PromptSignInRequired:
		return choice
	case p.Kind == "" && count == 1:
		return choice
	}
	return 0
}

// latch records that a launched session showed the startup menu: the batch goes
// back to its first size for good, and the gap doubles once for each batch that
// shows it.
func (rr *relaunchRunner) latch(run *relaunchRun) {
	rr.update(func() {
		if run.Menu {
			return
		}
		run.Menu, run.Latched = true, true
		run.Batch = run.Knobs.FirstBatch
		run.Gap = min(run.Gap*2, run.Knobs.MaxGapSeconds)
	})
}

// settleRow watches a new session until it reads as resumed, needs a person, or
// gives no answer.
func (s *Service) settleRow(ctx context.Context, run *relaunchRun, d driver.Driver, i int) {
	rr := s.relaunch
	row := run.Rows[i]
	cctx, cancel := s.driverCtx(ctx, d)
	defer cancel()
	ref := fleet.SessionRef{Machine: s.self, ID: row.NewID}
	st, err := d.State(cctx, s.relaunchCaller(run), ref)
	now := rr.now()
	unanswered := func(errText string) {
		if now.Sub(row.Progress) >= relaunchSettleWait {
			s.endRow(run, i, fleet.RelaunchRowFailed, fleet.RelaunchUnconfirmed, errText)
		}
	}
	switch {
	case errors.Is(err, fleet.ErrNoSuchSession):
		s.endRow(run, i, fleet.RelaunchRowFailed, fleet.RelaunchExited, err.Error())
		return
	case err != nil:
		unanswered(err.Error())
		return
	}

	if p := st.Prompt; p != nil {
		choice := retryOption(p)
		if row.NoAnswer {
			reason := fleet.RelaunchPrompt
			if choice != 0 {
				reason = fleet.RelaunchStartupMenu
				rr.latch(run)
			}
			rr.update(func() { row.PromptKind = p.Kind })
			s.holdRow(ctx, run, d, i, reason, "seen first after a restart of this service, so not answered")
			return
		}
		if choice == 0 {
			rr.update(func() { row.PromptKind = p.Kind })
			s.holdRow(ctx, run, d, i, fleet.RelaunchPrompt, "")
			return
		}
		rr.latch(run)
		due := row.AnsweredAt.IsZero() || now.Sub(row.AnsweredAt) >= time.Duration(run.Knobs.RetryGapSeconds)*time.Second
		switch {
		case !due:
		case row.Answers >= run.Knobs.RetryLimit:
			rr.update(func() { row.PromptKind = p.Kind })
			s.holdRow(ctx, run, d, i, fleet.RelaunchStartupMenu, "")
		default:
			// Counted before it is sent: a restart must not answer more often.
			rr.update(func() { row.Answers, row.AnsweredAt, row.Progress = row.Answers+1, now, now })
			receipt, err := d.Respond(cctx, s.relaunchCaller(run), ref, fleet.Response{Choice: choice, Nonce: p.Nonce})
			if err != nil {
				log.Printf("muster: relaunch %s: answering the startup menu of %q: %s (#714)",
					run.ID, row.NewID, logtext.Text(err.Error(), auditErrorMax))
			} else {
				log.Printf("muster: relaunch %s: answered the startup menu of %q: %s (#714)", run.ID, row.NewID, receipt.Outcome)
			}
		}
		return
	}

	switch st.Status {
	case fleet.StatusIdle, fleet.StatusWorking, fleet.StatusQuotaBlocked:
		items, _ := s.runtimeSessions(ctx, d, run.Runtime)
		for _, it := range items {
			if it.ID == row.NewID && it.ResumeOutcome != nil && it.ResumeOutcome.Honoured != nil && !*it.ResumeOutcome.Honoured {
				s.endRow(run, i, fleet.RelaunchRowFailed, fleet.RelaunchNotResumed, it.ResumeOutcome.Evidence)
				return
			}
		}
		// muster #766: a session can read idle before the listing names its
		// conversation, so a move that is owed is waited for.
		moved, why := s.moveRecords(run, i, items)
		if !moved && now.Sub(row.Progress) < relaunchSettleWait {
			return
		}
		s.endRow(run, i, fleet.RelaunchRowResumed, "", why)
	case fleet.StatusDead:
		s.endRow(run, i, fleet.RelaunchRowFailed, fleet.RelaunchExited, "")
	default:
		unanswered("")
	}
}

// ---------------------------------------------------------------------------
// What follows the conversation (muster #766, #978)
// ---------------------------------------------------------------------------

// holdRow ends a row held at a prompt. The request numbers and the sent messages
// move if the new session is already shown to hold the conversation. A person must
// be able to answer the prompt, so the row does not wait for that.
func (s *Service) holdRow(ctx context.Context, run *relaunchRun, d driver.Driver, i int, reason, errText string) {
	items, _ := s.runtimeSessions(ctx, d, run.Runtime)
	if _, why := s.moveRecords(run, i, items); why != "" {
		errText = strings.TrimPrefix(errText+"; "+why, "; ")
	}
	s.endRow(run, i, fleet.RelaunchRowHeld, reason, errText)
}

// moveRecords moves what is kept under the credential of the session a row closed
// to the one that replaced it, once items shows that the new one holds the same
// conversation: its request records (muster #766) and then what it sent (muster
// #978). The two are separate documents, each written whole, and the row is on
// disk as unfinished until it ends, so a restart between the two writes moves what
// is left. done is false while the conversation is not shown or a write failed,
// and either may still come right; why names what stayed behind. The caller still
// holds the row's mark.
func (s *Service) moveRecords(run *relaunchRun, i int, items []fleet.Session) (done bool, why string) {
	row := run.Rows[i]
	if row.Handle == "" {
		return true, ""
	}
	requests, sent := s.requests.names(row.Handle), s.sent.names(row.Handle)
	if !requests && !sent {
		return true, ""
	}
	n := slices.IndexFunc(items, func(it fleet.Session) bool { return it.ID == row.NewID })
	if n < 0 || !s.ownCreate(row, items[n]) || row.Conversation == "" || conversationID(items[n]) != row.Conversation {
		return false, notMoved(requests, sent, "it was not shown to hold the same conversation")
	}
	handle, ok := s.sessionHandle(run.Runtime, row.NewID, items[n].StartedAt)
	if !ok || handle == row.Handle {
		return true, notMoved(requests, sent, "it has no credential of its own")
	}
	failed := func(what string, err error) bool {
		if err == nil {
			return false
		}
		log.Printf("muster: relaunch %s: %s of %q could not be moved: %s (#766, #978)",
			run.ID, what, row.ID, logtext.Text(err.Error(), auditErrorMax))
		return true
	}
	// Each is tried whether or not the other could be saved.
	requests = requests && failed("request records", s.requests.move(row.Handle, handle))
	sent = sent && failed("sent messages", s.sent.move(row.Handle, handle))
	if requests || sent {
		return false, notMoved(requests, sent, "they could not be saved")
	}
	return true, ""
}

// notMoved says which of a closed session's records stayed behind, and why.
func notMoved(requests, sent bool, reason string) string {
	what := "the sent messages"
	switch {
	case requests && sent:
		what = "the request numbers and the sent messages"
	case requests:
		what = "the request numbers"
	}
	return what + " were not moved to the new session: " + reason
}

// sessionHandle is the credential handle of the session at (rt, id) that started
// at startedAt.
func (s *Service) sessionHandle(rt fleet.RuntimeId, id string, startedAt *fleet.Timestamp) (string, bool) {
	creds := s.sessionCredentialStore()
	handle, ok := creds.HandleOf(rt, id)
	if !ok {
		return "", false
	}
	rec, ok := creds.Resolve(handle)
	if !ok || (rec.StartedAt != nil && startedAt != nil && !rec.StartedAt.Equal(*startedAt)) {
		return "", false
	}
	return handle, true
}

// replacing reports whether a row in flight is closing and resuming the session
// whose credential record is handle, and names that session. A row is on disk
// before its handle can end, and its records move before it ends, so "no" after a
// look that failed means any move is there to be read.
func (rr *relaunchRunner) replacing(handle string) (id string, ok bool) {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	for _, run := range rr.runs {
		for _, row := range run.Rows {
			if handle != "" && row.Handle == handle && row.inFlight() {
				return row.ID, true
			}
		}
	}
	return "", false
}

// replacingSession reports whether a row in flight is bringing up the session at
// (rt, id), whose credential is handle, in place of one whose records have yet to
// move.
func (rr *relaunchRunner) replacingSession(rt fleet.RuntimeId, id, handle string) bool {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	for _, run := range rr.runs {
		for _, row := range run.Rows {
			if run.Runtime == rt && row.inFlight() && row.Handle != "" && row.Handle != handle &&
				(row.ID == id || row.NewID == id) {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

func (s *Service) localRuntime(rt fleet.RuntimeId) (driver.Driver, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.local[rt]
	return d, ok
}

func (s *Service) driverCtx(ctx context.Context, d driver.Driver) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, effectiveDeadline(d.Capabilities().DeadlineMs, 0))
}

// runtimeSessions lists one local runtime. complete is false unless the driver
// answered for all of it: only then does absence say anything (§5.7).
func (s *Service) runtimeSessions(ctx context.Context, d driver.Driver, rt fleet.RuntimeId) (items []fleet.Session, complete bool) {
	items, srcs := s.callList(ctx, fleet.Request{RuntimeHint: rt}, s.self, d, driver.ListFilter{}, 0)
	return items, allSourcesOK(srcs)
}

// auditRelaunch writes the audit line of a close or create the run made itself,
// which no request of its own would otherwise log.
func (s *Service) auditRelaunch(run *relaunchRun, g Grant, id string, err error) {
	outcome := "performed"
	if err != nil {
		outcome = "failed"
	}
	actor := run.Principal
	if actor == "" {
		actor = "local"
	}
	log.Printf("audit: actor=%q verb=%s route=relaunch/%s target=%s outcome=%s",
		auditActor(actor), g, run.ID, auditTarget(s.self, id), outcome)
}
