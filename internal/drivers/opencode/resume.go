package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// Finding sessions again after a restart (muster #282).
//
// New calls resume once, after the driver is built and before it is handed to
// anyone. For every record on disk it does one of three things, and every one of
// them leaves the session LISTED — a restart adopts and never silently drops
// (§7.5):
//
//   - relaunch: a process of its own, in the session's own directory and working
//     directory, with the environment rebuilt from this machine's sessionEnv files
//     (read fresh, as at create) and the sandbox profile the create asked for. A
//     by-id read then confirms the runtime found the session in its store.
//   - unknown, "needs re-creation": the create carried caller-supplied environment
//     values, which this driver never kept, or named a context file (muster #371)
//     that can no longer be read. Relaunching it with less than it was created with
//     would be a different session wearing the same id. The first of these its
//     caller can bring back by supplying the environment again (revive.go, muster
//     #427); the session keeps its id, directory and conversation either way.
//   - unknown, with the reason it could not be relaunched: the sandbox can no longer
//     be enforced, a required sessionEnv file is gone, the directory is missing, the
//     runtime would not start, the runtime no longer has the session. The record and
//     the directory stay, so a later start tries again, and Close removes them. The
//     record also says the start failed (noteRelaunch, muster #446), which is the one
//     way `muster doctor`, a different process that cannot see this one's memory,
//     can count the session; the start that relaunches it takes that off.
//
// A session whose record says it was parked (muster #423) is not relaunched while
// the idle bound that parked it still holds: it is listed with the stopped server
// it had, and its first input starts it (parkedServerFor).
//
// Relaunches run concurrently, a few at a time: each waits for a server to answer.
// After a slot has started a process it also waits resumeGap before taking the next
// session (WithResumePacing, muster #554): on a machine with dozens of sessions the
// restart then spreads their process starts over time instead of starting all of them
// as fast as the machine allows, which is what loaded one machine to eight times its
// cores within minutes of a restart.

// defaultResumeParallel bounds how many servers are starting at once.
const defaultResumeParallel = 4

func (d *Driver) resumeSlots() int {
	if d.resumeParallel > 0 {
		return d.resumeParallel
	}
	return defaultResumeParallel
}

// pauseResume waits out the gap after a slot started a process; it ends early when
// the start is being cancelled.
func (d *Driver) pauseResume(ctx context.Context) {
	if d.resumeGap <= 0 {
		return
	}
	if d.resumeSleep != nil {
		d.resumeSleep(ctx, d.resumeGap)
		return
	}
	t := time.NewTimer(d.resumeGap)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

func (d *Driver) resume(ctx context.Context) {
	items := d.store.loadAll()
	if len(items) == 0 {
		return
	}
	sem := make(chan struct{}, d.resumeSlots())
	var wg sync.WaitGroup
	for _, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(it loaded) {
			defer wg.Done()
			defer func() { <-sem }()
			if d.resumeOne(ctx, it) {
				// The slot is held through the pause, so the next process start
				// is at least a gap after this one's.
				d.pauseResume(ctx)
			}
		}(it)
	}
	wg.Wait()
	// muster #427: what this start cost, in one line an operator reading the restart
	// log sees: the sessions it could not relaunch for want of their callers'
	// environment, which each caller can bring back (revive.go) or close. A count and
	// never an id, a name or a variable.
	// The same figure is kept for GET /v1/health (NeedingRecreation, muster #510): what
	// the log says once, a monitor can read for as long as the service runs.
	d.mu.Lock()
	left := 0
	for _, k := range d.seen {
		if k.recreate == recreateCallerEnv {
			left++
		}
	}
	d.restartLeft = left
	d.mu.Unlock()
	if left > 0 {
		d.say("opencode: %d session(s) were left needing re-creation by this start: their create carried caller-supplied "+
			"environment, which is never kept; each caller can bring its session back with POST …/revive, or close it", left)
	}
}

// resumeOne reports whether it tried to start a process for the session: a record that
// is listed without one (unreadable, needing re-creation, left parked) is not a start
// and is not followed by the resume gap.
func (d *Driver) resumeOne(ctx context.Context, it loaded) bool {
	if it.rec == nil {
		// Unreadable: still a session somebody created. Its file name is its id.
		id := strings.TrimSuffix(filepath.Base(it.file), ".json")
		if safeID(id) {
			unknown := fmt.Sprintf("the stored record of this session could not be used (%v); it needs re-creation", it.err)
			d.markSeen(id, knownSession{unknown: unknown, recreate: recreateUnreadable, conversation: unconfirmed(unknown)})
		}
		return false
	}
	rec := it.rec
	base := knownSession{
		cwd: fleet.AbsolutePath(rec.Cwd), name: rec.Name, agent: rec.Agent, specAgent: rec.SpecAgent, specModel: rec.SpecModel,
		specEffort: rec.SpecEffort, specEffortChecked: rec.SpecEffortChecked,
		startedAt: time.UnixMilli(rec.StartedAtMs),
		// muster #1026: a create that asked for `never` keeps it across a restart,
		// so the idle stop does not park the session and reads report `never`.
		sleepNever: rec.SleepNever,
	}
	if d.ownsDir(rec.Dir) {
		base.dir = rec.Dir
	}
	// muster #576: a runtime the previous service left running for this session is taken
	// over when it can be, which also covers a session whose create carried caller-supplied
	// environment: the running engine still has it. Otherwise it is stopped below, and the
	// session is relaunched as before.
	if srv, interrupted, ok := d.adoptEngine(ctx, rec); ok {
		if rec.ContextRef != "" {
			base.contextRef = fleet.AbsolutePath(rec.ContextRef)
			if text, err := d.readContext(base.contextRef); err == nil {
				base.context = text
			}
		}
		base.srv, base.interrupted = srv, interrupted
		base.conversation = confirmedAfterRestart(rec.ID)
		d.markSeen(rec.ID, base)
		return true
	}
	// muster #398: the server the previous service left behind is stopped for
	// EVERY readable record, before any branch below decides whether the session
	// is relaunched. A record that is listed unknown (caller-supplied environment,
	// a context file that is gone, a runtime that would not start) has no new
	// server, but its old one is still running and still holds the session's
	// database; nothing else ever stops it, because closing the record later
	// finds no process attached.
	if stopped, sStopped, sLeft := reapStale(rec, !d.noStraySweep); stopped {
		d.say("opencode: stopped a server left running by an earlier service (session %s, pid %d, port %d)", rec.ID, rec.Pid, rec.Port)
		d.sayStrays("left running by an earlier service", sStopped, sLeft)
	}
	// muster #913: and what an engine that was already gone left running.
	d.endRecorded(rec)
	if why := rec.recreateReason(); why != "" {
		base.unknown = why
		base.recreate = recreateCallerEnv
		base.conversation = unconfirmed(why)
		d.markSeen(rec.ID, base)
		return false
	}
	// muster #371: the context is read again, from the path the record kept, before
	// anything is started. A session relaunched without the brief it was created
	// with would answer as a different session wearing the same id, so a file that
	// has gone or can no longer be used is a session listed unknown, not one
	// quietly relaunched with less.
	if rec.ContextRef != "" {
		base.contextRef = fleet.AbsolutePath(rec.ContextRef)
		text, err := d.readContext(base.contextRef)
		if err != nil {
			base.unknown = "the session could not be relaunched after the restart: its context file can no longer be used, " +
				"and a session is not relaunched without the context it was created with (" + describeCreateError(err) + "); it needs re-creation"
			base.recreate = recreateContextGone
			base.conversation = unconfirmed(base.unknown)
			d.noteRelaunch(rec, true)
			d.markSeen(rec.ID, base)
			return false
		}
		base.context = text
	}
	// muster #423: a session that was parked stays parked, with nothing started.
	if srv := d.parkedServerFor(rec); srv != nil {
		d.noteRelaunch(rec, false) // this start did not fail it
		base.srv = srv
		base.conversation = unconfirmed("the session was left parked, so its runtime has not been asked; " +
			"the input that starts it confirms the record")
		d.markSeen(rec.ID, base)
		d.say("opencode: session %s was parked before the restart and is left parked; its next input starts it", rec.ID)
		return false
	}
	// muster #770: a start that is a move gets a budget sized to the history, and
	// logs it; nothing waits on this one, so it is not detached.
	rctx, cancel := d.relaunchContext(ctx, rec)
	defer cancel()
	srv, interrupted, err := d.relaunch(rctx, rec)
	if err != nil {
		base.unknown = "the session could not be relaunched after the restart: " + err.Error()
		base.recreate = recreateRelaunchFailed
		base.conversation = unconfirmed(base.unknown)
		d.noteRelaunch(rec, true)
		d.markSeen(rec.ID, base)
		return true
	}
	base.srv, base.interrupted = srv, interrupted
	// relaunch read the session back by this id: the runtime still holds its record.
	base.conversation = confirmedAfterRestart(rec.ID)
	d.markSeen(rec.ID, base)
	return true
}

// relaunch starts a server for rec's session and confirms the runtime has it.
// On any failure the server is stopped and the session's directory is left alone.
//
// Two callers: resumeOne, at the service's start, and revive (park.go, muster
// #421), when an input reaches a session whose server was stopped for being idle.
// The second holds the session's lifecycle lock and ignores the interrupted turn
// this returns, because a server is only parked while it has no turn.
func (d *Driver) relaunch(ctx context.Context, rec *sessionRecord) (*server, *fleet.TurnEnd, error) {
	return d.relaunchWith(ctx, rec, nil)
}

// relaunchWith is relaunch with the environment a CALLER supplies this once
// (muster #427): Revive hands it the values the create carried, which no record
// keeps (#282), and they reach the server's environment through the same start a
// create uses, with every refusal that start makes. nil is a relaunch from the
// record alone, as at a service start and for a parked session. The values live
// in this call's spec and the process's environment and nowhere else — the record
// written below changes only what names the process.
func (d *Driver) relaunchWith(ctx context.Context, rec *sessionRecord, env map[string]string) (relaunched *server, cut *fleet.TurnEnd, rerr error) {
	// muster #816: a panic is a start that failed. A relaunch runs on the resume
	// slot's, the replacement's and the move's goroutines, and in a revive that holds
	// the session's lock; each already handles a failed start.
	var started *server
	defer func() {
		if p := recover(); p != nil {
			d.sayPanic("starting the runtime of session "+rec.ID, p)
			if started != nil {
				started.pauseForShutdown()
			}
			relaunched, cut, rerr = nil, nil, errPanicked("starting this session's runtime")
		}
	}()
	if err := d.checkRelaunchable(rec); err != nil {
		return nil, nil, err
	}
	// muster #696: a session is relaunched onto the line of the runtime it ran
	// on, and a session that ran on the 2.x line is NOT relaunched on a 1.19.x
	// runtime: the two lines do not share a session store, and a start on the
	// wrong one would hand the runtime an id its own store does not name. The
	// refusal is one-directional (see relaunchLineRefusal): a session that ran on
	// 1.19.x MOVES to 2.x at its first relaunch there, which is the upgrade the
	// feature exists for. A record from before the field existed is the 1.x line,
	// so every session created before #696 relaunches exactly as it always did.
	if err := relaunchLineRefusal(rec, d.runtimeWireFor(ctx)); err != nil {
		return nil, nil, err
	}
	// A server the previous service left running holds this database too; it was
	// stopped by resumeOne before this was called (muster #398).

	spec := rec.spec()
	spec.Env = env
	// muster #637: a relaunched session keeps the credential it was created
	// with; hand it the file the store still holds for it. A clone, so the
	// caller's own map is left as it was. A session with no record on file
	// (the feature off, or an id whose credential ended) gets no variable.
	if d.sessionCreds != nil {
		if path := d.sessionCreds.PathFor(d.runtime, rec.ID); path != "" {
			clone := make(map[string]string, len(env)+1)
			for k, v := range env {
				clone[k] = v
			}
			clone[sessioncred.EnvName] = path
			spec.Env = clone
		}
	}
	srv, err := d.startServerIn(ctx, spec, rec.Dir, rec.CacheCopy)
	if err != nil {
		return nil, nil, err
	}
	started = srv
	// muster #770: only the start and the readiness wait get the (possibly long)
	// move budget ctx carries; the checks and reads that follow are quick and get
	// the driver's own deadline, so a move does not hold the session's lock for
	// minutes once the runtime is answering. On an ordinary relaunch this is the
	// same deadline ctx already had.
	rctx, rcancel := context.WithTimeout(ctx, d.deadline)
	defer rcancel()
	// muster #466: a relaunch applies the operator's tool servers as they are now, and
	// is not accepted unless the runtime connected every one it was configured with.
	// muster #704 finding 4: the record keeps the path as the caller gave it, and the
	// 2.x question asks with that same path — exchangeWire2 resolves it to the real
	// directory behind any link at the one seam every 2.x request passes; the 1.x
	// line asks with the path as given, exactly as its create did.
	if err := d.checkToolServers(rctx, srv, spec.Cwd); err != nil {
		srv.pauseForShutdown()
		return nil, nil, err
	}
	// muster #639: asked about again on every relaunch and wake, and never a reason
	// to fail one.
	d.checkMessagingTool(rctx, srv, spec.Cwd)
	var sess wireSession
	if err := d.do(rctx, srv, "GET", "/session/"+url.PathEscape(rec.ID), nil, &sess); err != nil {
		srv.pauseForShutdown()
		if isNotFound(err) {
			return nil, nil, errRuntimeLostSession
		}
		return nil, nil, fmt.Errorf("the runtime restarted but the session could not be read back: %w", err)
	}
	// muster #696: the seam a 2.x runtime's rules are re-applied through on a
	// relaunch, after the session is read back and before the record that names
	// this process is stamped, exactly like checkToolServers above: a failure
	// stops the relaunch (the server is stopped and the caller does not get it).
	// Declared in launch.go, filled by the part that owns the rules (#697). Only a
	// 2.x server has rules to re-apply — a 1.x relaunch must never call it — so it
	// is gated on the wire, exactly like the start hook in afterStart.
	if wire2RelaunchHook != nil && srv.wire == wire2 {
		if err := wire2RelaunchHook(rctx, d, srv, rec); err != nil {
			srv.pauseForShutdown()
			return nil, nil, err
		}
	}
	d.stampProcess(rec, srv)
	// muster #992: the newest message is read before the write that drops what was
	// recorded of the earlier runtime, and judged by it. A failed read keeps what was
	// recorded, for the next start to judge.
	newest, err := d.newestMessage(rctx, srv, rec.ID)
	if err != nil {
		d.say("opencode: session %s: how its last turn ended could not be read at this start: %v", rec.ID, err)
	} else {
		judgeRestart(rec, newest)
	}
	srv.cutReply = rec.CutReply
	// muster #423: a process serves the session now, so the record no longer says
	// parked, in the same write that names the process.
	rec.Parked = nil
	// muster #446: and a start that worked no longer has a failed one to report.
	rec.RelaunchFailedAtMs = 0
	if err := d.store.write(rec); err != nil {
		srv.pauseForShutdown()
		return nil, nil, err
	}
	d.startTrail(rec.ID, srv) // muster #913
	return srv, turnCut(newest, rec.CutReply), nil
}

// errRuntimeLostSession is relaunch's answer when the runtime it started does not
// hold the session: the store under the session's directory has no record of it.
// A sentinel so a revive (muster #427) can say "not revivable" and not "try again";
// the text is what the restart's listing has always said.
var errRuntimeLostSession = errors.New("the runtime restarted but no longer has this session in its store")

// sandboxGoneError is checkRelaunchable's refusal when the session was created in a
// sandbox this driver can no longer enforce: a fact about this machine and not about
// the session, which a revive answers as unsupported and not as a conflict.
type sandboxGoneError struct{ why string }

func (e *sandboxGoneError) Error() string {
	return fmt.Sprintf("it was created in a sandbox and this driver can no longer enforce one (%s); "+
		"it is not relaunched unconfined", e.why)
}

// noteRelaunch keeps rec's record saying what the last start did with the session
// (muster #446): failed marks it, and anything else takes the mark off. It writes only
// when that changes the record, so a session that fails every start is written once,
// not once per start, and a healthy session's record is never touched.
//
// A failed write is logged and nothing more. The listing already carries the session
// as unknown with its reason, which is what a start owes; the record is only what lets
// the doctor count it from disk later, and a record this driver cannot write is a
// state directory with larger problems than one uncounted session.
func (d *Driver) noteRelaunch(rec *sessionRecord, failed bool) {
	switch {
	case failed && rec.RelaunchFailedAtMs == 0:
		rec.RelaunchFailedAtMs = d.now().UnixMilli()
	case !failed && rec.RelaunchFailedAtMs != 0:
		rec.RelaunchFailedAtMs = 0
	default:
		return
	}
	if err := d.store.write(rec); err != nil {
		d.say("opencode: could not update the record of session %s after the start: %v", rec.ID, err)
	}
}

// runtimeDir is the directory the session's runtime runs in: the directory the
// runtime itself reported when the record kept it (the 2.x line, muster #704
// finding 4), and the caller's path otherwise. A relaunch starts the process in
// this directory and grants the sandbox it, so a symbolic link repointed between
// the create and the relaunch cannot move the session or widen what it may write.
// A 1.x record has no separate field — its Cwd already holds the runtime's own
// directory — and an old record without the field reads as the caller's path,
// exactly as before.
func (r *sessionRecord) runtimeDir() fleet.AbsolutePath {
	if r.RuntimeDir != "" {
		return fleet.AbsolutePath(r.RuntimeDir)
	}
	return fleet.AbsolutePath(r.Cwd)
}

// spec is the create's request as the record kept it: what a start needs to build
// the session's environment, sandbox and permission posture again.
func (r *sessionRecord) spec() fleet.SessionSpec {
	s := fleet.SessionSpec{
		Cwd: r.runtimeDir(), Agent: fleet.AgentId(r.SpecAgent), Marker: r.SpecMarker,
		Model:   r.SpecModel,  // muster #458: a relaunch judges "is this session bound for the provider" as the create did
		Effort:  r.SpecEffort, // muster #657: and carries the effort the create asked for
		Sandbox: r.Sandbox, PermissionMode: r.PermissionMode,
	}
	// muster #1026: a `never` the create asked for is rebuilt onto the relaunch,
	// so the idle stop still does not park the session after a restart.
	if r.SleepNever {
		s.SleepAfter = fleet.SleepNever
	}
	if r.AgentSpec != nil {
		// muster #509: the name and the access, which an operator rule is scoped and
		// judged by; the rest of the definition is read from the session's directory.
		s.AgentSpec = &fleet.AgentSpec{Name: r.AgentSpec.Name, Access: r.AgentSpec.Access}
	}
	return s
}

// relaunchLineRefusal is the refusal (or nil) when rec's session is relaunched
// by a runtime that speaks `now` (muster #696). The refusal is ONE-DIRECTIONAL:
// a session that ran on 2.x is refused by a 1.19.x runtime — the 2.x store is
// not the one that runtime reads, so it would not find the session — but a
// session that ran on 1.19.x is allowed to move to 2.x, which is the upgrade
// this feature exists for. A record from before the field existed reads as the
// 1.x line, so every older session moves the same way. Kept a pure function of
// the two lines so the one direction that must refuse is unit-tested without
// starting anything.
func relaunchLineRefusal(rec *sessionRecord, now wireProtocol) error {
	from := wireFromRecordName(rec.Wire)
	if from == wire2 && now != wire2 {
		return fmt.Errorf("its record says this session ran on the %s line of the runtime, and this machine's runtime speaks the %s line; "+
			"a session is not relaunched on the other line", from, now)
	}
	return nil
}

// checkRelaunchable is what a start of rec's session needs to be true before any
// process exists: a sandbox this driver can still enforce, and a directory it made
// that still holds the session's database. Shared by relaunch, which refuses on it,
// and by parkedServerFor, which will not leave parked a session that could not be
// started. A pre-approved session with no sandbox is relaunchable: the `send` grant
// was required when it was created (muster #655), and a revive asks for it again.
func (d *Driver) checkRelaunchable(rec *sessionRecord) error {
	if rec.Sandbox != nil {
		if sup, why := d.sandboxSupportNow(); sup == nil {
			return &sandboxGoneError{why: why}
		}
	}
	if !d.ownsDir(rec.Dir) {
		return fmt.Errorf("its recorded directory %q is not one this driver made", rec.Dir)
	}
	if info, err := os.Stat(rec.Dir); err != nil || !info.IsDir() {
		return fmt.Errorf("its scoped directory %q is gone, and with it the session's database", rec.Dir)
	}
	return nil
}

// parkedServerFor is the stopped server a session is listed with after a restart
// when its record says it was parked (muster #423), or nil when the session is to
// be started the ordinary way. It starts nothing and reads nothing from a runtime:
// it is the server the park left, rebuilt from what the record kept — the scoped
// directory, the sandbox and permission posture a state read reports, and the note
// that says why it is stopped — so phaseOf reads it parked and the first input
// revives it exactly as it would have before the restart.
//
// nil, and so a start, in every case where leaving the session parked would trust
// something the service cannot stand behind:
//   - the record does not say parked, or this driver is in shared mode;
//   - no idle bound is set now. Nothing would park the session again, and a parked
//     session is only ever made with the bound set (its lock is taken only then);
//   - the bound is lower than the one the park was decided under: the fact belongs
//     to a policy that has since been replaced, so the session is started and the
//     new bound decides afresh, one bound of memory later at most. A bound that is
//     the same or higher keeps it parked: it would have been parked by the new one;
//   - a start of it would fail before any process exists (checkRelaunchable, the
//     environment files, the operator's agents file, the sandbox plan). Those are
//     refused at a restart as they always were — the session is listed unknown, with
//     the reason — rather than left parked behind a first input that cannot start it.
//
// The one thing left unchecked is that the runtime still holds the session in its
// store, which only a process can say. relaunch reads it back when the first input
// starts the session, and a failure there is the retryable one a parked session
// already has.
func (d *Driver) parkedServerFor(rec *sessionRecord) *server {
	p := rec.Parked
	if p == nil || d.shared != nil {
		return nil
	}
	// A stop for memory (muster #534) stays a stop across a restart whatever the idle
	// bound is now; an idle park only while its bound still holds.
	if p.Cause == "" && (d.idleStop <= 0 || d.idleStop < time.Duration(p.BoundMs)*time.Millisecond) {
		return nil
	}
	if d.checkRelaunchable(rec) != nil {
		return nil
	}
	srv := d.serverShellFor(rec)
	if srv == nil {
		return nil
	}
	srv.touch(d.now())
	srv.park.Store(noteFromRecord(p))
	return srv
}

// serverShellFor is the server a session's record describes, without a process: the
// scoped directory, the sandbox and permission posture a state read reports, and the
// credential kind, rebuilt from what the record kept and from the machine as it is
// now. It starts nothing. nil when any of that cannot be rebuilt without a side
// effect or without the machine agreeing with it still (an environment file gone, the
// operator's agents file unreadable, a sandbox plan that would have to copy a cache
// again). The caller has already run checkRelaunchable.
//
// Two callers: parkedServerFor, which stops there, and adoptEngine (muster #576),
// which gives the shell the address, credential and process of a runtime that is
// still running.
func (d *Driver) serverShellFor(rec *sessionRecord) *server {
	spec := rec.spec()
	env, err := d.sessionEnvFor(spec)
	if err != nil {
		return nil
	}
	if _, err := d.operatorAgentsFor(); err != nil {
		return nil
	}
	srv := &server{dir: rec.Dir, credential: d.credentialOfRecord(spec, env)}
	// muster #696: a session read back from disk speaks the wire its record kept,
	// so a state read, an adoption probe or a revive translates against the right
	// line. A record from before the field existed reads as the 1.x line.
	srv.wire = wireFromRecordName(rec.Wire)
	if preApproved(spec.PermissionMode) {
		srv.permission = fleet.PermissionModeState(spec.PermissionMode)
	}
	if spec.Sandbox != nil {
		if pc := spec.Sandbox.PackageCache; pc != nil && pc.Mode != fleet.PackageCacheShared && rec.CacheCopy == "" {
			// Planning would make the session's private cache again, here and then
			// once more by the start this falls back to: not a side effect to take twice.
			return nil
		}
		// No context: the guard above returns before any copy could be made here.
		plan, err := d.planSandboxFor(context.Background(), spec, rec.Dir, rec.CacheCopy)
		if err != nil {
			return nil
		}
		srv.sandbox = plan.state()
	}
	d.restoreMessaging(srv, rec)
	srv.cutReply = rec.CutReply // muster #992
	srv.persisted.Store(true)
	return srv
}

// interruptedTurn reports a turn the previous process was in the middle of
// (turnCut). Nothing is running for it in a freshly started server, so it is a turn
// that stopped with the service rather than one still going. Nil when the history
// shows none, or cannot be read — absence of evidence, not a claim of a clean end.
func (d *Driver) interruptedTurn(ctx context.Context, srv *server, id string) *fleet.TurnEnd {
	newest, err := d.newestMessage(ctx, srv, id)
	if err != nil {
		return nil
	}
	return turnCut(newest, srv.cutReply)
}

// stampProcess records which process serves rec's session now: its binary, its
// pid, its port, and (muster #696) the line of the runtime it is running on. It
// is called by both the create path and the relaunch path, so the record comes
// to say 2.x exactly when a 2.x server is serving the session — including a
// 1.19.x session moved to 2.x at its first relaunch there (#696), which is why
// the line is set here and not only at create.
func (d *Driver) stampProcess(rec *sessionRecord, srv *server) {
	rec.Bin = d.bin
	rec.MessagingTool = d.messagingRecord(srv)
	rec.Pid = srv.proc.pid()
	if _, port, ok := strings.Cut(strings.TrimPrefix(srv.baseURL, "http://"), ":"); ok {
		rec.Port, _ = strconv.Atoi(port)
	}
	if srv.wire == wire2 {
		// The record comes to say 2.x exactly when a 2.x server serves the
		// session — including a 1.19.x session moved to 2.x at its first relaunch
		// there (#696), which is why the line is set here and not only at create.
		rec.Wire = wire2RecordName
	} else {
		// A 1.x server keeps the 1.x name, so the record is explicit about the
		// line it ran on rather than leaving the field absent for the reader to
		// infer (the absent field still reads as 1.x for records from before #696).
		rec.Wire = wire1RecordName
	}
}

// describeCreateError is a create-time refusal's own words without its "create: "
// prefix, for a sentence that is about a restart rather than a create.
func describeCreateError(err error) string {
	msg := err.Error()
	if fe, ok := err.(*fleet.Error); ok {
		msg = fe.Message
	}
	return strings.TrimPrefix(msg, "create: ")
}

// requireLive refuses an operation on a session that is listed but not running.
func (d *Driver) requireLive(k knownSession) error {
	if k.srv != nil {
		return nil
	}
	return &fleet.Error{
		Kind:    fleet.ErrorConflict,
		Message: "this session is listed but not running: " + k.unknown,
		Machine: d.machine,
	}
}

// closeUnlaunched closes a session that was found on disk but is not running:
// this service started no process for it and there is no runtime to ask, so
// closing it is removing what it left — the record and the directory — and
// stopping a server the previous service left running, if the record still names
// one that matches (muster #398). The caller's expected start time is still
// checked when both sides have one.
func (d *Driver) closeUnlaunched(req fleet.Request, ref fleet.SessionRef, prior knownSession) (fleet.Ack, error) {
	if want := req.Expect.StartedAt; want != nil && !prior.startedAt.IsZero() && !prior.startedAt.Equal(*want) {
		return fleet.Ack{}, fmt.Errorf(
			"%w: id %q holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, prior.startedAt.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	// muster #398: "there is no process to stop" was only ever true of the new
	// service. The previous one may have left a server behind, and the record
	// being removed below is the last thing that names it; stop it first, on the
	// same identity checks the start-up reap uses (the recorded binary serving the
	// recorded port). Whatever state the session is in, closing it leaves no
	// server for it.
	if rec := d.store.load(ref.ID); rec != nil {
		if stopped, sStopped, sLeft := reapStale(rec, !d.noStraySweep); stopped {
			d.say("opencode: stopped a server left running by an earlier service (session %s, pid %d, port %d)", rec.ID, rec.Pid, rec.Port)
			d.sayStrays("still running when their session was closed", sStopped, sLeft)
		}
		d.endRecorded(rec) // muster #913
	}
	if prior.dir != "" {
		// muster #405: and what the session started outside the server's process
		// group, found by the directory that is about to be removed.
		if !d.noStraySweep {
			stopped, left := stopStraysIn(prior.dir)
			d.sayStrays("still running when their session was closed", stopped, left)
		}
		if err := d.removeDir(prior.dir); err != nil {
			return fleet.Ack{}, fmt.Errorf("close: removing the session's directory: %w", err)
		}
	}
	d.forgetSeen(ref.ID) // removes the record
	d.publish(prior, fleet.SessionRef{Machine: d.machine, ID: ref.ID, Name: prior.name}, fleet.Event{
		Machine: d.machine,
		Kind:    fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{
			Ref:        fleet.SessionRef{Machine: d.machine, ID: ref.ID, Name: prior.name},
			State:      d.stampSince(ref.ID, fleet.InferredState(fleet.StatusDead, "the session was closed", nil)),
			FinalUsage: d.finalFor(ref.ID),
		},
	})
	return fleet.Ack{Accepted: true}, nil
}

// removeDir takes a session's directory away. With a state directory it is set aside
// at once and deleted in the background at a pace the machine can bear (muster #436,
// privfs.Discard): a package cache is hundreds of thousands of entries, and deleting
// one in the caller's thread, at full speed, was most of what a close cost. What a
// caller sees is the same — the path is gone when this returns, and an error comes
// back where the directory could not be set aside or removed in full — except that
// a deletion that fails later is reported by the next sweep instead of by the close
// (see sweepOrphanDirsWith). Without a state directory nothing would finish a
// half-deleted directory after a restart, so it is deleted before this returns.
func (d *Driver) removeDir(dir string) error {
	if d.store == nil {
		return privfs.RemoveAll(dir)
	}
	return privfs.Discard(dir)
}

// ownsDir reports whether dir is a session directory this driver made: directly
// under the session root, named as sessionDirs names them. A record is a file on
// disk and could say anything; nothing is removed or started on its word alone.
func (d *Driver) ownsDir(dir string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}
	rel, err := filepath.Rel(d.sessionRoot, filepath.Clean(dir))
	return err == nil && !strings.Contains(rel, string(filepath.Separator)) &&
		strings.HasPrefix(rel, "muster-opencode-")
}
