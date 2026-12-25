package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Replacing a server that answers 5xx for ever (muster #513).
//
// A runtime's database connection can break under a load spike and never mend: one
// storage I/O error, then every read of the session and every prompt answers 500 for
// hours, while the files under it are healthy and a fresh process on the same
// directory works at once. Until now the driver reported such a session red and left
// it, and the work stopped until a person killed and re-created it.
//
// The driver now notices, stops that server, starts another on the same directory and
// reattaches the session, a bounded number of times, and says so.
//
// # What counts as wedged
//
// Every answer a server gives this driver passes through do (client.go), so that is
// where it is counted (noteAnswer), per server — in the isolated mode one server is
// one session — and the same way whoever asked: a state read, a listing's poller, a
// send, a turns read.
//
//   - Only a path that reads or writes the session's STORE is evidence (storeBacked).
//     A 5xx on one adds to a run of failures; a healthy answer from one ends the run.
//     An answer from any other path — the status map, the permission and question
//     lists, the provider catalog, all kept in memory or in configuration — neither
//     adds to a run nor ends it. This is the point of the distinction, in both
//     directions: the measured failure answered every read of the session and every
//     prompt with 500 while the endpoints that never touch the store went on
//     answering, so a poller that reads the status map between two failed reads would
//     otherwise reset the run for ever and the server would never be seen to be
//     broken; and a runtime whose permission list alone fails has a working store, and
//     replacing it would trade a failure it can live with for a restart it cannot.
//   - A transport failure, a refusal (4xx) of a store path counted as healthy: the
//     store answered. A request that never reached the server, or whose context ended,
//     says nothing about it and is not seen here at all.
//   - The run decides when it is wedgeRun long AND has lasted wedgeSpan, on the
//     driver's clock: three reads that fail together under one load blip are not a
//     wedge, three that keep failing for twenty seconds are. If the runtime's own log
//     has named a storage I/O failure since the store last answered, the run needs only
//     wedgeFastRun and no span: the log is the evidence the span waits for. One failed
//     answer never decides anything.
//   - A server whose failures are the moved-directory cause (muster #474) is not
//     wedged: replacing it would not help and that cause is named already.
//
// # A runtime that accepts and never answers (muster #563)
//
// A runtime spinning at full CPU, or stuck behind its own memory, accepts a
// connection and never answers: there is no 5xx to count, only requests that wait
// until the caller's bound ends them. The memory guard does not see it either when
// its limit is a share of a large machine's memory.
//
// So a request that ran out of time without any answer is evidence too
// (noteTimeout), and the evidence is a run, like the one above:
//
//   - A timeout counts only when it waited at least wedgeAnswerWait: a request given
//     a sliver of a larger budget that ran out says nothing about the runtime.
//   - ANY answer ends the run, whatever its status and whichever path: a runtime that
//     answers is not stuck, however unwell. The event bus's own connection counts on
//     both sides: accepted and answered ends a run, accepted and never answered adds
//     to it.
//   - A runtime that is WRITING is not stuck (muster #583). Any event the runtime
//     sends on its event bus, a heartbeat or a tool call or a token of output, is
//     proof its thread is running and its socket works: it ends the run (live), and a
//     request whose wait overlapped an event is no evidence either, because the
//     runtime spoke while the request waited. A runtime busy for minutes on one turn
//     (one core at 100%, a large context) answers a read late and keeps streaming; it
//     was stopped as wedged by the rule above before this.
//   - The run decides when it is wedgeTimeoutRun long AND has lasted
//     wedgeTimeoutSpan on the driver's clock, and the process is alive.
//
// What follows is the restart below, with a cause that says it was replaced for not
// answering and carries the process group's resident memory and the runtime's CPU over
// the silence, which is what the next capture needs to tell a runaway from a slow turn.
//
// # A runtime that is busy (muster #596)
//
// Silence alone still stopped runtimes that were working: a long synchronous step
// holds the runtime's thread, so it answers nothing and writes no event, for minutes.
// The decision therefore also looks at what the process did while it was silent (its
// CPU over the run, sampled when the run began and at each later timeout; see
// wedgebusy.go). One that used a fifth of a core or more is busy and gets
// wedgeBusySpan instead of wedgeTimeoutSpan; one that used none is replaced at the
// old threshold. No runtime is waited on for ever.
//
// # A runtime that announced a message (muster #626, corrected by #680)
//
// #626 spared a silent runtime because the event bus showed an assistant message it
// had opened and not completed, on the reading that a model request was out. That
// reading was wrong. The runtime announces the message BEFORE it calls the model, so a
// hang between the announcement and the call looks exactly like a request that never
// ends; and waiting on a model does not stop this runtime from answering requests — it
// does both at once. A runtime that answers nothing and uses no CPU is stuck whatever
// message it has open, so it is replaced at the ordinary silence limit (wedgeTimeoutRun
// and wedgeTimeoutSpan) like any other. Only CPU (#596) moves that limit: a runtime can
// use a full core and answer nothing for the first minute or two of its life, and that
// period is busy, not stuck.
//
// The bus's word is kept only to report what was measured (upstreamTrack). The cause of
// a replacement says one of three things, in words a reader can search for: `waitingOn:
// an open assistant message for 2m0s` (the runtime announced a message and never
// finished it), `waitingOn: none` (the bus named the turn and nothing is open) or
// `waitingOn: unknown` (the bus said nothing, or only that the runtime is busy, which
// is working but not a message the driver can name). Never guessed into a claim about
// the model: an open message is not proof that a request is out.
//
// Each stop is also written on the record (wedgeRecord.StopsMs), whatever the way,
// and the doctor's row for sessions left unknown counts them over the last hour and
// day, so a regression shows without reading the log.
//
// # What a restart does
//
// It is its own goroutine under the session's lifecycle lock (lockLifecycle), never
// inside the request that tripped it: that request may be a write holding the same
// lock, and a read must not be the thing that starts a process. The server's wedge
// note is stored BEFORE the process is stopped — whoever sees the process gone also
// sees why, as with a park — and phaseOf reads it as phaseWedged, so no reader calls
// the session dead for a stop this driver made.
//
//   - Restart: the record names the restart first (the budget survives a service
//     restart), the process stops, relaunch starts another on the same directory and
//     confirms the runtime holds the session, and the new server takes the old one's
//     place and every open stream.
//   - A turn in flight: the request that met the 500 already returned a retryable
//     error and is never sent again — the runtime may have stored it, and a second
//     delivery would be a duplicate. A turn the runtime had not finished is reported
//     interrupted, as after a service restart. Nothing is held in a queue here: what
//     the runtime accepted is in its store, which the new process reads.
//   - A session created with caller-supplied environment cannot be started again by
//     this driver, which never kept the values (muster #282). Its server is stopped
//     and it is listed unknown with the cause; its caller revives it by handing the
//     values over again (revive.go, muster #427), the one thing a revive clears here.
//     It spends no budget: nothing was restarted.
//   - A budget of wedgeBudgetMax restarts within wedgeBudgetWindow. A session that
//     wedges again after that is stopped and listed unknown, with the cause and what
//     the budget was, rather than restarted for ever on a fault the new process shares.
//     A restart of the service tries it once more. A restart that fails leaves it
//     listed unknown with the failure, like a relaunch at a service start, and counts
//     in the same figure (noteRelaunch).
//
// # What it says
//
// One line in the driver's log per restart or give-up, carrying the session id, the
// cause and how much of the budget is used; a session.state event; the same text in
// the listing; and the record's wedge field. The cause names the failure and nothing
// the runtime wrote: the log is read only for whether such a line exists.
const (
	wedgeRun          = 3
	wedgeFastRun      = 2
	wedgeSpan         = 20 * time.Second
	wedgeBudgetMax    = 3
	wedgeBudgetWindow = time.Hour

	// muster #563: see "A runtime that accepts and never answers".
	wedgeTimeoutRun  = 3
	wedgeTimeoutSpan = 45 * time.Second
	wedgeAnswerWait  = 3 * time.Second
)

// wedgeNote is what a server remembers of why it is being replaced. It is never
// changed after it is stored.
type wedgeNote struct {
	at    time.Time
	cause string
}

// upstreamTrack is what a server's event bus last said about an assistant message the
// runtime announced and has not completed (muster #626; corrected by #680). It is
// folded from the bus on the feed's reader goroutine (bus.go, dispatch) and read only
// when a silent runtime is judged, to say in the cause what the bus measured. It is NOT
// evidence that a model request is out: the runtime announces the message before it
// calls the model, so an open message also covers a hang between the two.
//
// A message is open from the moment the runtime announces it — a message.updated with
// time.completed unset — until it closes it, by setting time.completed or by that
// message's step-finish. A step-start part opens it too, so a feed that attached in the
// middle of a turn still sees it. One runtime carries its own session and its sub-tasks'
// on the same bus, so each open message is kept by its session and message id, and one
// session's idle or error closes only its own. waiting reports the oldest still open.
//
// known says the bus named the turn at all (an assistant message, an idle). A busy
// status alone does not: the runtime is working and the driver has not seen on what,
// which is unknown, not a claim that nothing is open.
type upstreamTrack struct {
	mu    sync.Mutex
	known bool
	open  map[upstreamKey]time.Time
}

// upstreamKey names one announced message: the session the runtime opened it for and
// the assistant message itself. An event not tied to a message (a retry status) carries
// an empty message id.
type upstreamKey struct {
	session string
	message string
}

// observe folds one bus event into the track. Only the events that say something
// about an announced message are read; everything else leaves it as it was. props is
// the event's own properties, decoded no further than the field that matters.
func (u *upstreamTrack) observe(typ string, props json.RawMessage, now time.Time) {
	switch typ {
	case "message.updated":
		m := messageOf(props)
		if m.Role != "assistant" || m.ID == "" {
			return // a user, or an unreadable, message is not an announced message
		}
		k := upstreamKey{session: m.SessionID, message: m.ID}
		if m.Time.Completed == 0 {
			u.opened(k, now) // the runtime announced a message and has not finished it
		} else {
			u.closed(k)
		}
	case "message.part.updated":
		// Both spellings: the runtime has used step-finish and step_finish alike
		// (usage.go), so neither is trusted alone.
		p := partOf(props)
		k := upstreamKey{session: p.SessionID, message: p.messageID()}
		switch p.Type {
		case "step-start", "step_start":
			u.opened(k, now)
		case "step-finish", "step_finish":
			u.closed(k)
		}
	case "session.status":
		switch statusTypeOf(props) {
		case "retry":
			u.opened(upstreamKey{session: sessionIDOf(props)}, now) // the runtime is retrying a call: a message is open again
		case "idle":
			u.closedSession(sessionIDOf(props))
		}
		// busy: the runtime is working, but not on what the driver can name, so it
		// stays unknown rather than being called idle.
	case "session.idle", "session.error":
		u.closedSession(sessionIDOf(props))
	}
}

// waiting is what the cause says: which of the three the bus showed, and how long its
// oldest open message has been open (zero unless one is). An open message is a measured
// fact, not a claim that a model request is out (see "A runtime that announced a
// message").
func (u *upstreamTrack) waiting(now time.Time) (string, time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.open) == 0 {
		if u.known {
			return "none", 0
		}
		return "unknown", 0
	}
	var oldest time.Time
	for _, since := range u.open {
		if oldest.IsZero() || since.Before(oldest) {
			oldest = since
		}
	}
	return "open-message", now.Sub(oldest)
}

// opened notes that k is a message the runtime announced and has not finished, from
// now. A message already open keeps the time it first opened, so a repeat of the same
// event does not move its age.
func (u *upstreamTrack) opened(k upstreamKey, now time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.known = true
	if u.open == nil {
		u.open = map[upstreamKey]time.Time{}
	}
	if _, ok := u.open[k]; !ok {
		u.open[k] = now
	}
}

// closed notes that k's message was finished or abandoned.
func (u *upstreamTrack) closed(k upstreamKey) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.known = true
	delete(u.open, k)
}

// closedSession notes that every open message of session was finished or abandoned,
// whoever named it: the runtime's own idle, or its own error.
func (u *upstreamTrack) closedSession(session string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.known = true
	for k := range u.open {
		if k.session == session {
			delete(u.open, k)
		}
	}
}

// upstreamMessage is the part of a message's "info" the track reads.
type upstreamMessage struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	SessionID string `json:"sessionID"`
	Time      struct {
		Completed int64 `json:"completed"`
	} `json:"time"`
}

// messageOf reads a message.updated properties' assistant message, or the zero value
// for none. The session is read from the message, or, if it carries none, from the
// properties (every bus event names its session there).
func messageOf(props json.RawMessage) upstreamMessage {
	if len(props) == 0 {
		return upstreamMessage{}
	}
	var p struct {
		SessionID string          `json:"sessionID"`
		Info      upstreamMessage `json:"info"`
	}
	if json.Unmarshal(props, &p) != nil {
		return upstreamMessage{}
	}
	if p.Info.SessionID == "" {
		p.Info.SessionID = p.SessionID
	}
	return p.Info
}

// upstreamPart is the part of a message.part.updated properties' part the track reads.
type upstreamPart struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	SessionID string `json:"sessionID"`
	MessageID string `json:"messageID"`
}

// messageID is the message the part belongs to. A part that carries none falls back to
// its own id, so a step-start still pairs with its step-finish for a feed that saw only
// the parts.
func (p upstreamPart) messageID() string {
	if p.MessageID != "" {
		return p.MessageID
	}
	return p.ID
}

// partOf reads a message.part.updated properties' part, or the zero value for none.
func partOf(props json.RawMessage) upstreamPart {
	if len(props) == 0 {
		return upstreamPart{}
	}
	var p struct {
		SessionID string        `json:"sessionID"`
		Part      *upstreamPart `json:"part"`
	}
	if json.Unmarshal(props, &p) != nil || p.Part == nil {
		return upstreamPart{}
	}
	part := *p.Part
	if part.SessionID == "" {
		part.SessionID = p.SessionID
	}
	return part
}

// statusTypeOf reads a session.status properties' status type, or "" for no status.
func statusTypeOf(props json.RawMessage) string {
	if len(props) == 0 {
		return ""
	}
	var p struct {
		Status *wireStatus `json:"status"`
	}
	if json.Unmarshal(props, &p) != nil || p.Status == nil {
		return ""
	}
	return p.Status.Type
}

// sessionIDOf reads a bus event properties' session id, or "" for none.
func sessionIDOf(props json.RawMessage) string {
	if len(props) == 0 {
		return ""
	}
	var p struct {
		SessionID string `json:"sessionID"`
	}
	if json.Unmarshal(props, &p) != nil {
		return ""
	}
	return p.SessionID
}

// wedgeRecord is the part of this that outlives the service: when the driver
// restarted the session's server (so the budget is not forgotten by a restart), and
// when it last gave up, with the cause. Times only, in milliseconds.
type wedgeRecord struct {
	RestartsMs []int64 `json:"restartsMs,omitempty"`
	// StopsMs is when the driver decided to stop this session's runtime as wedged, for
	// any of the ways below (replaced, left unknown for its caller's environment, given
	// up on), the last wedgeStopsKept of them (muster #596). The doctor counts them.
	StopsMs    []int64 `json:"stopsMs,omitempty"`
	Cause      string  `json:"cause,omitempty"`
	GaveUpAtMs int64   `json:"gaveUpAtMs,omitempty"`
}

// wedgeHealth is the run of failures one server is judged by.
type wedgeHealth struct {
	mu    sync.Mutex
	run   int
	first time.Time
	// ioerrBase is how many I/O failure lines the log had when the store last answered.
	ioerrBase int64

	// tRun and tFirst are the run of requests that ran out of time with no answer
	// between them (muster #563).
	tRun   int
	tFirst time.Time
	// lastLive is when the runtime last wrote an event on its bus (muster #583).
	lastLive time.Time
	// cpu are the runtime's CPU samples over the run of timeouts, and busyNoted says the
	// log has already named a busy runtime this run (muster #596, wedgebusy.go).
	cpu       []cpuSample
	busyNoted bool
}

// live notes that the runtime wrote something on its event bus at now: it is running,
// so the run of timeouts ends, and a request that began before now and is still
// waiting has heard from it (see timedOut).
func (h *wedgeHealth) live(now time.Time) {
	h.mu.Lock()
	h.tRun, h.tFirst, h.lastLive = 0, time.Time{}, now
	h.resetBusy()
	h.mu.Unlock()
}

// answered ends the run of timeouts: the runtime said something.
func (h *wedgeHealth) answered() {
	h.mu.Lock()
	h.tRun, h.tFirst = 0, time.Time{}
	h.resetBusy()
	h.mu.Unlock()
}

// timedOut adds one request that ran out of time at now, having been sent at sent,
// and reports the run and how long it has lasted. A request the runtime wrote an
// event during is not counted: it did not stay silent while it waited.
func (h *wedgeHealth) timedOut(now, sent time.Time) (run int, span time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastLive.After(sent) {
		h.tRun, h.tFirst = 0, time.Time{}
		h.resetBusy()
		return 0, 0
	}
	if h.tRun == 0 {
		h.tFirst = now
	}
	h.tRun++
	return h.tRun, now.Sub(h.tFirst)
}

// healthy ends the run: the store answered.
func (h *wedgeHealth) healthy(ioerr int64) {
	h.mu.Lock()
	h.run, h.first, h.ioerrBase = 0, time.Time{}, ioerr
	h.mu.Unlock()
}

// failed adds one 5xx at now and reports the run, how long it has lasted, and whether
// the log named a storage I/O failure since the store last answered.
func (h *wedgeHealth) failed(now time.Time, ioerr int64) (run int, span time.Duration, io bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.run == 0 {
		h.first = now
	}
	h.run++
	return h.run, now.Sub(h.first), ioerr > h.ioerrBase
}

// storeBacked reports whether a request to path reads or writes the session's store,
// which is what a broken connection to it fails. The status map is kept in memory.
func storeBacked(path string) bool {
	p := pathOnly(path)
	return strings.HasPrefix(p, "/session") && p != "/session/status"
}

// wedgeCause is the cause as it is worded in a log line, an event and a listing: the
// runtime's storage failing, when its log said so, and otherwise the plain fact.
func wedgeCause(io bool, run int, span time.Duration) string {
	if io {
		return "runtime 500: sqlite disk I/O error"
	}
	return fmt.Sprintf("runtime 5xx: %d requests in a row failed over %s", run, span.Round(time.Second))
}

// noteAnswer is called with every answer a server gives. It is cheap for every one
// that is not the tipping 5xx of a store path, and starts at most one restart per
// server.
func (d *Driver) noteAnswer(srv *server, path string, status int) {
	if srv == nil || d.shared != nil || d.store == nil {
		return // nothing to restart it from: the session's record is what a start needs
	}
	srv.health.answered() // muster #563: it answered, so it is not one that never does
	if !storeBacked(path) {
		return // evidence about the store only: see "What counts as wedged"
	}
	if status < 500 {
		srv.health.healthy(srv.logs.ioerrCount())
		return
	}
	if !srv.persisted.Load() || srv.stopping.Load() || srv.wedge.Load() != nil || srv.park.Load() != nil || srv.restarting.Load() {
		return // not yet a session, or already being stopped, or already being replaced
	}
	run, span, io := srv.health.failed(d.now(), srv.logs.ioerrCount())
	if !(run >= wedgeRun && span >= wedgeSpan) && !(io && run >= wedgeFastRun) {
		return
	}
	if d.cwdMoved(srv) != "" {
		return // muster #474 names that cause, and a new process would fail the same way
	}
	d.startReplace(srv, func() string { return wedgeCause(io, run, span) })
}

// noteAnswered is called by a reader of the server that is not noteAnswer's own
// (the event bus's connection): the runtime answered.
func (d *Driver) noteAnswered(srv *server) {
	if srv != nil {
		srv.health.answered()
	}
}

// noteLive is called for every event the runtime writes on its event bus (muster
// #583): it is running, whatever its HTTP side says.
func (d *Driver) noteLive(srv *server) {
	if srv != nil {
		srv.health.live(d.now())
	}
}

// noteTimeout is called with every request to the server that ran out of time with
// no answer, after waiting elapsed. See "A runtime that accepts and never answers".
func (d *Driver) noteTimeout(srv *server, elapsed time.Duration) {
	if srv == nil || d.shared != nil || d.store == nil || elapsed < d.wedgeAnswerWait {
		return
	}
	if !srv.persisted.Load() || srv.stopping.Load() || srv.wedge.Load() != nil || srv.park.Load() != nil || srv.restarting.Load() {
		return
	}
	if srv.proc == nil || srv.proc.exited() {
		return // a dead process is the exit path's to report, and cannot be replaced for being stuck
	}
	now := d.now()
	run, span := srv.health.timedOut(now, now.Add(-elapsed))
	if run == 1 {
		d.sampleCPU(srv, now) // where the silence began: what the runtime used since is what it did while silent
	}
	if run < d.wedgeTimeoutRun || span < d.wedgeTimeoutSpan {
		return
	}
	// A silent runtime that is using CPU is busy, not stuck (muster #596): it is given
	// wedgeBusySpan, not wedgeTimeoutSpan, to say anything at all.
	busy, cpuNote := d.busyNow(srv, now)
	if busy && span < d.wedgeBusySpan {
		d.noteBusy(srv, cpuNote, span)
		return
	}
	// Past the busy span a silent runtime is stuck, whatever the bus last said (#680):
	// an announced message is not proof a request is out, and this runtime answers
	// requests while it waits on its model, so it is replaced at the ordinary limit. The
	// bus's word is only reported, below.
	waitKind, waitAge := srv.upstream.waiting(now)
	if d.cwdMoved(srv) != "" {
		return // muster #474 names that cause, and a new process would fail the same way
	}
	waitingOn := waitingNote(waitKind, waitAge)
	d.startReplace(srv, func() string {
		return fmt.Sprintf("runtime did not answer: %d requests in a row timed out over %s%s",
			run, span.Round(time.Second), d.resourceNote(srv, cpuNote, waitingOn))
	})
}

// noteBusy says once per run, in the driver's log, that a runtime answering nothing is
// being left alone because it is using CPU, so a reader of the log sees why no stop
// followed a run of timeouts.
func (d *Driver) noteBusy(srv *server, cpuNote string, span time.Duration) {
	srv.health.mu.Lock()
	first := !srv.health.busyNoted
	srv.health.busyNoted = true
	srv.health.mu.Unlock()
	if !first {
		return
	}
	id, _ := d.sessionOf(srv)
	d.say("opencode: the runtime of session %s answers nothing for %s but is busy (%s); not replacing it unless it stays silent for %s",
		id, span.Round(time.Second), cpuNote, d.wedgeBusySpan)
}

// startReplace starts the one restart of srv, if none is under way. cause is called
// on the restart's own goroutine, so a measurement it takes is never on a request.
func (d *Driver) startReplace(srv *server, cause func() string) {
	if !srv.restarting.CompareAndSwap(false, true) {
		return
	}
	d.mu.RLock()
	closed := d.closed
	if !closed {
		d.wedgeWG.Add(1) // before Shutdown can set closed, so its Wait never races this Add
	}
	d.mu.RUnlock()
	if closed {
		return
	}
	go func() {
		defer d.wedgeWG.Done()
		d.restartWedged(srv, cause())
	}()
}

// isTimeout reports whether err is a request that ran out of time.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// resourceNote is what the process behind srv holds, for the cause of a replacement:
// the resident memory of the session's runtime (rss_linux.go, muster #770), its CPU
// over the silence just judged (cpuNote, from busyNow) — or, where that could not be
// measured, the average `ps` reports for the leader, which on Linux is over the
// process's whole life and says so — and waitingOn, what the bus measured about an
// announced message (muster #626). Best effort, and empty when none can be read.
func (d *Driver) resourceNote(srv *server, cpuNote, waitingOn string) string {
	pid := srv.proc.pid()
	if pid == 0 {
		if waitingOn == "" {
			return ""
		}
		return " (" + waitingOn + ")"
	}
	var parts []string
	if rss, ok := d.measureRSS(srv); ok {
		parts = append(parts, fmt.Sprintf("resident memory %.1f GB", float64(rss)/(1<<30)))
	}
	if cpuNote != "" {
		parts = append(parts, cpuNote)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "ps", "-o", "pcpu=", "-p", strconv.Itoa(pid)).Output(); err == nil {
			if cpu := strings.TrimSpace(string(out)); cpu != "" {
				parts = append(parts, "cpu "+cpu+"% averaged over its whole life")
			}
		}
	}
	if waitingOn != "" {
		parts = append(parts, waitingOn)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// waitingNote is how the runtime's open message is named in a cause: `waitingOn: an open
// assistant message for 2m0s` while one is open (muster #626; reworded by #680, since an
// open message is measured, not a claim a request is out), and `waitingOn: none` or
// `waitingOn: unknown` otherwise.
func waitingNote(kind string, age time.Duration) string {
	if kind == "open-message" {
		return fmt.Sprintf("waitingOn: an open assistant message for %s", age.Round(time.Second))
	}
	return "waitingOn: " + kind
}

// sessionOf is the session srv serves: in the isolated mode one server is one session.
func (d *Driver) sessionOf(srv *server) (string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for id, k := range d.seen {
		if k.srv == srv {
			return id, true
		}
	}
	return "", false
}

// recentRestarts is the restarts that still count against the budget at now.
func recentRestarts(ms []int64, now time.Time) []int64 {
	cut := now.Add(-wedgeBudgetWindow).UnixMilli()
	var out []int64
	for _, m := range ms {
		if m > cut {
			out = append(out, m)
		}
	}
	return out
}

// wedgeStopsKept is how long a stop stays on the record to be counted. A session's
// record goes with the session, so the count is of the sessions still held.
const wedgeStopsKept = 24 * time.Hour

// recentStops is the stops that are still kept at now.
func recentStops(ms []int64, now time.Time) []int64 {
	cut := now.Add(-wedgeStopsKept).UnixMilli()
	var out []int64
	for _, m := range ms {
		if m > cut {
			out = append(out, m)
		}
	}
	return out
}

// restartWedged replaces srv, as described above. It is the only writer of a wedge
// note and ends every path with the session either on a new server or listed unknown.
func (d *Driver) restartWedged(srv *server, cause string) {
	id, ok := d.sessionOf(srv)
	if !ok {
		return
	}
	unlock := d.lockLifecycle(id)
	defer unlock()

	d.mu.RLock()
	closed := d.closed
	d.mu.RUnlock()
	k, seen := d.wasSeen(id)
	// A close that held the lock first forgot the session; a park or a revive replaced
	// the server. Nothing here is then this call's to do.
	if closed || !seen || k.srv != srv || srv.stopping.Load() || srv.park.Load() != nil {
		return
	}
	rec := d.store.load(id)
	if rec == nil {
		return // no record to start it from: the reads keep failing as they did, and say so
	}
	now := d.now()
	ref := fleet.SessionRef{Machine: d.machine, ID: id, Name: k.name}
	wr := rec.Wedge
	if wr == nil {
		wr = &wedgeRecord{}
	}
	wr.RestartsMs = recentRestarts(wr.RestartsMs, now)
	wr.StopsMs = append(recentStops(wr.StopsMs, now), now.UnixMilli())
	wr.Cause = cause
	rec.Wedge = wr

	// Before the stop: whoever then sees the process gone also sees why.
	srv.wedge.Store(&wedgeNote{at: now, cause: cause})

	switch {
	case rec.recreateReason() != "":
		// Not restarted, so nothing is spent from the budget.
		srv.pauseForShutdown()
		d.writeWedgeRecord(rec)
		msg := cause + "; its runtime process was stopped and this driver cannot start it again without the " +
			"caller-supplied environment the session was created with; supply that environment again to " +
			"revive it, or close the session"
		d.listWedged(id, srv, ref, recreateWedgedCallerEnv, msg)
		d.say("opencode: stopped the runtime of session %s (%s); it needs its caller's environment to be started again", id, cause)
		return
	case len(wr.RestartsMs) >= wedgeBudgetMax:
		srv.pauseForShutdown()
		wr.GaveUpAtMs = now.UnixMilli()
		d.writeWedgeRecord(rec)
		d.noteRelaunch(rec, true)
		msg := fmt.Sprintf("%s; its runtime process was replaced %d times within %s and is not replaced again; "+
			"close the session and create it again (a service restart tries once more)",
			cause, len(wr.RestartsMs), wedgeBudgetWindow)
		d.listWedged(id, srv, ref, recreateRelaunchFailed, msg)
		d.say("opencode: gave up replacing the runtime of session %s (%s): %d restarts within %s",
			id, cause, len(wr.RestartsMs), wedgeBudgetWindow)
		return
	}

	// The restart is on the record before it happens, so a crash in the middle still
	// counts against the budget. relaunch writes the record again with the new process.
	wr.RestartsMs = append(wr.RestartsMs, now.UnixMilli())
	wr.GaveUpAtMs = 0
	srv.pauseForShutdown()

	// muster #770: when the session's history is still on the 1.x store and the
	// runtime is 2.x, this start is a move — too long for the bounded relaunch. It
	// runs detached, and this function releases the session's lock on return.
	if bound, size, moving := d.moveBudget(context.Background(), rec); moving {
		d.writeWedgeRecord(rec)
		d.startWedgedMove(id, srv, rec, ref, cause, wr, bound, size)
		return
	}

	rctx, cancel := d.bounded(context.Background())
	nsrv, interrupted, err := d.relaunch(rctx, rec)
	cancel()
	if err != nil {
		d.writeWedgeRecord(rec)
		d.noteRelaunch(rec, true)
		d.listWedged(id, srv, ref, recreateRelaunchFailed, cause+"; replacing its runtime process failed: "+err.Error())
		d.say("opencode: could not replace the runtime of session %s (%s): %v", id, cause, err)
		return
	}
	d.wedgedPlace(id, srv, nsrv, interrupted, cause, wr, ref)
}

// startWedgedMove replaces a wedged server through a detached move (muster #770):
// the session's history is still being moved to the runtime's 2.x store, so the
// start is too long for restartWedged's own bound. The session's lock is held on
// entry; the move releases it, and finishWedgedMove takes it again.
func (d *Driver) startWedgedMove(id string, old *server, rec *sessionRecord, ref fleet.SessionRef, cause string, wr *wedgeRecord, bound time.Duration, size int64) {
	m := d.startMove(rec, nil, bound, size, func(srv *server, interrupted *fleet.TurnEnd, err error) {
		d.finishWedgedMove(id, old, rec, ref, cause, wr, srv, interrupted, err)
	})
	if m == nil {
		// Shut down before the move started: nothing runs, and the session is left as
		// a failed relaunch, exactly as the inline path would leave it.
		d.noteRelaunch(rec, true)
		d.listWedged(id, old, ref, recreateRelaunchFailed, cause+"; this driver has been shut down")
	}
}

// finishWedgedMove is what a wedged server's move runs, under the session's
// lifecycle lock, when it settles.
func (d *Driver) finishWedgedMove(id string, old *server, rec *sessionRecord, ref fleet.SessionRef, cause string, wr *wedgeRecord, srv *server, interrupted *fleet.TurnEnd, err error) {
	if err != nil {
		if srv != nil {
			srv.pauseForShutdown()
		}
		if moveCancelled(err) {
			return
		}
		d.writeWedgeRecord(rec)
		d.noteRelaunch(rec, true)
		d.listWedged(id, old, ref, recreateRelaunchFailed, cause+"; replacing its runtime process failed: "+err.Error())
		d.say("opencode: could not replace the runtime of session %s (%s): %v", id, cause, err)
		return
	}
	d.wedgedPlace(id, old, srv, interrupted, cause, wr, ref)
}

// wedgedPlace puts a newly started server in the place of a wedged one, when the
// session still holds the old one; otherwise the new server is stopped. It is
// shared by the inline restart and the detached move (muster #770).
func (d *Driver) wedgedPlace(id string, old *server, nsrv *server, interrupted *fleet.TurnEnd, cause string, wr *wedgeRecord, ref fleet.SessionRef) {
	if interrupted != nil {
		cut := *interrupted
		why := "it failed every request"
		if strings.HasPrefix(cause, "runtime did not answer") {
			why = "it stopped answering"
		}
		cut.Reason = "the runtime was restarted after " + why + " (" + cause + "); that turn did not finish"
		interrupted = &cut
	}
	d.mu.Lock()
	cur, still := d.seen[id]
	closed := d.closed
	if still && !closed && cur.srv == old {
		cur.srv = nsrv
		cur.interrupted = interrupted
		d.seen[id] = cur
	}
	d.mu.Unlock()
	switch {
	case closed:
		nsrv.pauseForShutdown()
		return
	case !still:
		nsrv.pauseForShutdown()
		return
	case cur.srv != nsrv:
		nsrv.pauseForShutdown()
		return
	}
	nsrv.touch(d.now())
	d.announceRevived(nsrv, cur, ref)
	st := d.stampSince(ref.ID, classify(false, wireStatus{})) // muster #733
	st.LastTurn = interrupted
	st.Sandbox, st.PermissionMode = nsrv.sandbox, nsrv.permission
	st.MessagingTool = nsrv.messagingTool()
	d.publish(cur, ref, fleet.Event{
		Machine: d.machine,
		Kind:    fleet.EventSessionState,
		Payload: fleet.SessionStatePayload{Ref: ref, State: st},
	})
	d.say("opencode: replaced the runtime of session %s (%s); restart %d of %d within %s",
		id, cause, len(wr.RestartsMs), wedgeBudgetMax, wedgeBudgetWindow)
}

// writeWedgeRecord keeps the record with what this decided. A failed write is logged
// and nothing more: the listing and the log already say it, and a record this driver
// cannot write is a state directory with larger problems.
func (d *Driver) writeWedgeRecord(rec *sessionRecord) {
	if err := d.store.write(rec); err != nil {
		d.say("opencode: could not record what happened to the runtime of session %s: %v", rec.ID, err)
	}
}

// listWedged puts a session whose server this driver stopped in the place of a session
// with no server: listed unknown with msg, which is the shape close, list, state and a
// revive already handle, and announced to every stream that follows it.
func (d *Driver) listWedged(id string, srv *server, ref fleet.SessionRef, cause recreateCause, msg string) {
	d.mu.Lock()
	cur, still := d.seen[id]
	if still && !d.closed && cur.srv == srv {
		cur.srv = nil
		cur.unknown = msg
		cur.recreate = cause
		cur.interrupted = nil
		if srv.dir != "" {
			cur.dir = srv.dir
		}
		d.seen[id] = cur
	} else {
		still = false
	}
	d.mu.Unlock()
	if !still {
		return
	}
	d.publish(cur, ref, fleet.Event{
		Machine: d.machine,
		Kind:    fleet.EventSessionState,
		Payload: fleet.SessionStatePayload{Ref: ref, State: d.stampSince(id, fleet.UnknownState(fleet.ConfidenceObserved, msg))},
	})
}

// stoppedOnPurpose reports whether this driver stopped (or is stopping) the server
// for the session's sake, so that the process being gone is neither a death nor a
// closed session: a park, or a replacement of a wedged server.
func (s *server) stoppedOnPurpose() bool {
	return s.park.Load() != nil || s.wedge.Load() != nil
}

// wedgedState is what a read of a session being replaced answers: unknown, with why.
// Never idle: nothing was asked of the runtime (§5.7).
func (d *Driver) wedgedState(srv *server) fleet.SessionState {
	why := "the runtime failed every request"
	if n := srv.wedge.Load(); n != nil {
		why = n.cause
	}
	return fleet.UnknownState(fleet.ConfidenceObserved,
		"restarting: "+why+"; this driver is replacing its runtime process, and the session and its conversation are kept")
}

// wedgedError is the refusal for a write or a read that reaches a session while its
// runtime is being replaced: retryable, and nothing was sent.
func (d *Driver) wedgedError(what string) error {
	return &fleet.Error{
		Kind:      fleet.ErrorUnreachable,
		Retryable: true,
		Message:   what + ": its runtime failed every request and is being replaced; nothing was done, and the request can be repeated",
		// muster #673: the runtime is being replaced because it went silent, so a
		// viewer should say the same thing during the replacement as before it.
		Reason:  fleet.ReasonRuntimeSilent,
		Machine: d.machine,
	}
}
