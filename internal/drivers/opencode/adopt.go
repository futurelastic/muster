package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// An engine that survives a service restart (muster #576).
//
// A clean stop of the service used to stop every engine, and a start relaunched each
// one from its record: a fresh process, a cold home and cache, the project's start-up
// work done again. With adoption on, a clean stop leaves each persisted engine running
// and the next start takes it over — same process, same session id — instead of
// relaunching it. The relaunch stays the answer for everything that cannot be adopted.
//
// What an adopted engine does not carry over, and what stands in for it:
//
//   - its credential: read back from the engine's own environment (adopt_unix.go) by the
//     same user, held in memory like a credential this driver generated, never logged
//     and never written anywhere. The record still keeps no credential (muster #55).
//   - its exit status: the new service is not its parent and cannot Wait for it. A poll
//     of the process id says when it is gone (process.adopted); the exit summary says
//     the status is not observable instead of inventing one, and a death by the
//     kernel's memory kill cannot be told from any other (memguard.go).
//   - its stderr pipe: closed with the old service. The runtime keeps answering with
//     the read end gone (measured on 1.19.6 at WARN and at DEBUG), so nothing new is
//     put in its way; the error name its log would have given (logcapture.go) is
//     absent for an adopted engine until it is next started.
//   - its event stream: a new bus connection is made on first use, as for any server
//     (bus.go). Events from the gap are not replayed, but nothing in them is lost to
//     a reader of the session's record, which the runtime keeps.
//
// The configuration the engine started with stays until it is next started (a park
// and revive, a replacement): operator tool servers or an agents file changed while
// the service was down apply then.

// adoptProbe bounds the one authenticated read that proves an engine is the session's.
const adoptProbe = 10 * time.Second

// adoptPoll is how often an adopted process is looked at to see whether it is gone. A
// variable so a test does not wait for it.
var adoptPoll = time.Second

// WithAdoption turns on adoption (muster #576): a clean stop of the service leaves the
// engines of persisted sessions running, and a start adopts the ones it can. Off by
// default. It has no effect without a state directory (there is then nothing to find a
// session again by) or where a server cannot outlive the service.
func WithAdoption(on bool) Option { return func(d *Driver) { d.adopt = on } }

// Errors readEngine answers with. The text of each is fixed: it is what the log says,
// and no environment text is ever put into one.
var (
	errNotAServer       = errors.New("not a server of this driver")
	errOtherUser        = errors.New("the process belongs to another user")
	errEnvUnreadable    = errors.New("its environment cannot be read")
	errNoCredential     = errors.New("its environment holds no server credential")
	errAdoptUnsupported = errors.New("this platform cannot read a process's environment")
)

// adoption is what makes a process an adopted one.
type adoption struct {
	pid, port int
	// dir is the scoped directory's name and root the session root it is under: what the
	// process is looked at again by before it is signalled.
	dir, root string
	once      sync.Once
}

// newAdoptedProcess is the process handle of a running engine this service did not
// start. A goroutine closes done once the process is gone.
func newAdoptedProcess(eng serverProc, root string) *process {
	p := &process{done: make(chan struct{}), adopted: &adoption{pid: eng.pid, port: eng.port, dir: eng.dir, root: root}}
	go p.adopted.watch(p, adoptPoll)
	return p
}

// watch looks at the process until it is gone, or until the handle is stopped.
func (a *adoption) watch(p *process, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-t.C:
			if !pidAlive(a.pid) {
				a.gone(p)
				return
			}
		}
	}
}

// gone records that the process has ended, once.
func (a *adoption) gone(p *process) {
	a.once.Do(func() {
		p.exitedAt = time.Now()
		close(p.done)
	})
}

func (a *adoption) exitSummary(p *process) string {
	if !p.exited() {
		return ""
	}
	return "exit status not observable: the runtime was adopted after a service restart"
}

// stop ends the engine and what its session started in its process group, the way a
// process this service started is ended. The process is looked at again first, so an id
// that was reused since is not signalled.
func (a *adoption) stop(p *process) {
	if again, ok := inspectServer(a.pid, a.root); ok && again.dir == a.dir && again.port == a.port {
		stopGroups([]int{a.pid})
	}
	a.gone(p)
}

// detach lets go of the server without stopping it: the service is ending and the engine
// is to outlive it, or an adoption did not work out and the caller decides what happens
// to the process. The session's directory stays either way. stopping is set first so
// that nothing reads the server's silence as a death.
func (s *server) detach() {
	if s == nil {
		return
	}
	s.stopping.Store(true)
	s.once.Do(func() {
		if s.onTeardown != nil {
			s.onTeardown(s)
		}
	})
}

// detachable reports whether a clean stop of the service leaves this server running:
// its session has a record to be found again by, and a process of its own is up.
//
// Not a 1.x runtime that is still being asked about its tool servers (muster #840):
// Shutdown ends that question, and a runtime alive to see it cut writes
// MessageAbortedError on the turn it is in, which then reads as the turn's own
// failure. Stopped first, it writes nothing and the turn reads `interrupted`. No
// start would have taken it over anyway (adoptEngine).
func (d *Driver) detachable(s *server) bool {
	if m := s.messagingTool(); m != nil && m.Reason == messagingPending {
		return false
	}
	return d.adopt && adoptSupported && d.store != nil && d.shared == nil &&
		s.persisted.Load() && s.proc != nil && !s.proc.exited() && s.proc.pid() > 1
}

// adoptWhy is the fixed words for a refusal, for the log. The one thing it never holds
// is anything read from the engine.
func adoptWhy(err error) string {
	switch {
	case errors.Is(err, errOtherUser), errors.Is(err, errEnvUnreadable), errors.Is(err, errNoCredential),
		errors.Is(err, errAdoptUnsupported):
		return err.Error()
	}
	return "the runtime could not be read"
}

// engineSpared is the record that names a running server as its session's, or nil:
// the record's process, port and scoped directory are the server's, and the session was
// not parked. Whether the server is then adopted is resumeOne's to decide; this only
// keeps the start-up sweeps from stopping it first.
func engineSpared(recs map[string]*sessionRecord, p serverProc) *sessionRecord {
	rec := recs[p.dir]
	if rec != nil && rec.Pid == p.pid && rec.Port == p.port && rec.Parked == nil {
		return rec
	}
	return nil
}

// recordsByDir indexes the readable records by the scoped directory's name.
func (d *Driver) recordsByDir() map[string]*sessionRecord {
	out := map[string]*sessionRecord{}
	for _, it := range d.store.loadAll() {
		if it.rec != nil && d.ownsDir(it.rec.Dir) {
			out[filepath.Base(it.rec.Dir)] = it.rec
		}
	}
	return out
}

// adoptEngine takes over the engine an earlier service left running for rec's session,
// when there is one and every part of its identity holds: nil, false otherwise, with the
// reason in the log where there was an engine and it was refused. Nothing is stopped
// here; a refusal leaves the process to resumeOne's reap, and then to the relaunch.
func (d *Driver) adoptEngine(ctx context.Context, rec *sessionRecord) (adopted *server, cut *fleet.TurnEnd, ok bool) {
	if !d.adopt || !adoptSupported || d.shared != nil || d.store == nil || rec.Pid <= 1 || rec.Port == 0 || rec.Parked != nil {
		return nil, nil, false
	}
	// muster #639: a 1.x runtime that was still being asked about its tool servers
	// when the earlier service ended cannot be relied on to run a turn again: where
	// it outlived that question, the question was cut off. A new one is started. A
	// clean stop ends such a runtime itself (detachable, muster #840), so this one
	// is met running after a service that ended without one.
	if rec.MessagingTool != nil && rec.MessagingTool.Reason == messagingPending {
		d.say("opencode: session %s: the runtime of an earlier service (pid %d) is not adopted: "+
			"it was still connecting its tool servers when that service ended; a new one is started", rec.ID, rec.Pid)
		return nil, nil, false
	}
	// A posture this driver would not start the session in is not one it takes over.
	if d.checkRelaunchable(rec) != nil {
		return nil, nil, false
	}
	read := readEngine
	if d.engineReader != nil {
		read = d.engineReader
	}
	eng, user, password, err := read(rec.Pid, d.sessionRoot, rec.Bin)
	if err != nil {
		// No such server any more is the ordinary case after a crash.
		if !errors.Is(err, errNotAServer) {
			d.say("opencode: session %s: the runtime an earlier service left running (pid %d) is not adopted: %s; a new one is started",
				rec.ID, rec.Pid, adoptWhy(err))
		}
		return nil, nil, false
	}
	if eng.port != rec.Port || eng.dir != filepath.Base(rec.Dir) {
		return nil, nil, false
	}
	srv := d.serverShellFor(rec)
	if srv == nil {
		d.say("opencode: session %s: the runtime an earlier service left running (pid %d) is not adopted: "+
			"its sandbox or environment cannot be rebuilt as it was; a new one is started", rec.ID, rec.Pid)
		return nil, nil, false
	}
	if user == "" || srv.wire == wire2 {
		// muster #696: a 2.x server answers to `opencode` whatever user it was
		// started with (docs/adr/575 §2: any other name gets a 401), and the 1.x
		// line uses the driver's own name — read here when the engine's own
		// environment did not carry one. The record's wire (set by serverShellFor)
		// says which line this server is on.
		user = usernameForWire(srv.wire, d.username)
	}
	srv.baseURL = fmt.Sprintf("http://127.0.0.1:%d", rec.Port)
	srv.username, srv.password = user, password
	srv.proc = newAdoptedProcess(eng, d.sessionRoot)
	srv.logs = newLogCapture()
	srv.touch(d.now())
	refuse := func(why string) (*server, *fleet.TurnEnd, bool) {
		srv.detach()
		srv.proc.adopted.gone(srv.proc) // the handle is dropped; the process is left to the caller
		d.say("opencode: session %s: the runtime an earlier service left running (pid %d) is not adopted: %s; a new one is started",
			rec.ID, rec.Pid, why)
		return nil, nil, false
	}
	if !d.trackServer(srv) {
		srv.proc.adopted.gone(srv.proc)
		return nil, nil, false
	}
	// muster #816: this runs on a resume slot's goroutine. A panic while reading the
	// engine is an adoption that did not work out: a new runtime is started.
	defer func() {
		if p := recover(); p != nil {
			d.sayPanic("adopting the runtime of session "+rec.ID, p)
			adopted, cut, ok = refuse("reading it panicked")
		}
	}()
	pctx, cancel := context.WithTimeout(ctx, adoptProbe)
	defer cancel()
	var sess wireSession
	if err := d.do(pctx, srv, "GET", "/session/"+url.PathEscape(rec.ID), nil, &sess); err != nil {
		switch {
		case isNotFound(err):
			return refuse("the runtime does not hold the session")
		case isUnauthorized(err):
			return refuse("the runtime refused the credential read from its environment")
		}
		return refuse("the runtime did not answer")
	}
	// A turn the engine is still in is not an interrupted one: the engine did not stop.
	var interrupted *fleet.TurnEnd
	var statuses statusMap
	if err := d.do(pctx, srv, "GET", "/session/status", nil, &statuses); err == nil {
		if ws, busy := statuses[rec.ID]; !busy || ws.Type == "idle" {
			interrupted = d.interruptedTurn(pctx, srv, rec.ID)
		}
	}
	d.noteRelaunch(rec, false)
	d.startTrail(rec.ID, srv) // muster #913: the list from before the restart carries on
	d.say("opencode: adopted the runtime of session %s left running by the earlier service (pid %d, port %d)", rec.ID, rec.Pid, rec.Port)
	return srv, interrupted, true
}

// isUnauthorized reports whether err is the ErrorUnauthorized this driver's own do
// produces for a 401.
func isUnauthorized(err error) bool {
	fe, ok := err.(*fleet.Error)
	return ok && fe.Kind == fleet.ErrorUnauthorized
}
