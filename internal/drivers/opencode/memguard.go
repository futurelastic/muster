package opencode

import (
	"context"
	"fmt"
	"github.com/futurelastic/muster/internal/telemetry"
	"syscall"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Bounding one session's memory, and not reviving a runtime that was killed for it
// (muster #534).
//
// An opencode server's resident memory is not bounded by anything in the runtime. A
// day's sessions reached ten, fifteen and twenty gigabytes each; the kernel's OOM killer
// then took a process, the service was stopped with it, and every recorded session was
// started again at once, growing again. This file is the driver's half of the answer:
//
//   - A memory limit (WithMemoryLimit, FLEET_OPENCODE_MEMORY_LIMIT). A sweep measures the
//     resident memory of each running server's process group and, over the limit, stops
//     it. That is a stop in the sense park.go already has: the session keeps its record
//     and its directory, a state read says why it is stopped, and the NEXT INPUT starts
//     it again on a fresh process. The service sets the limit on by default at a quarter
//     of physical memory (muster #541); this driver enforces whatever it is given, and
//     zero means none. Measured on Linux only; elsewhere nothing measures and the limit
//     is reported as not enforced.
//   - A runtime the kernel killed for memory is told from one that died for another
//     reason by two facts together: it ended on SIGKILL while nothing here was stopping
//     it, and the service's cgroup counted one more oom_kill than when the server started.
//     It is then treated as a stop for memory, not as a death: the same record, so a
//     service restart leaves it stopped instead of starting it with every other session.
//     A SIGKILL with no such evidence (an operator's `kill -9`) stays a death.
//
// A session that cannot be started from its record alone, because its create carried
// caller-supplied environment, cannot wait for "the next input": it is listed unknown,
// exactly as a wedged server is (wedge.go), and the caller that has the environment
// brings it back with a revive.

const (
	// causeMemoryLimit is a stop because the runtime held more than the limit.
	causeMemoryLimit = "memory-limit"
	// causeOOMKill is a runtime the kernel killed for memory.
	causeOOMKill = "oom-kill"
)

// defaultMemorySweepEvery is how often resident memory is measured. A runaway grows
// by gigabytes over minutes, so a pass every few seconds is as fine as it needs to be.
const defaultMemorySweepEvery = 15 * time.Second

// WithMemoryLimit sets the most resident memory, in bytes, one session's runtime (its
// whole process group) may hold before this driver stops it. Zero sets no limit; the
// service computes its default from physical memory (muster #541) and passes it here.
// It applies only with a state directory, because the stopped session is started
// again from its record, and only where the platform lets resident memory be measured
// (Linux).
func WithMemoryLimit(bytes int64) Option { return func(d *Driver) { d.memLimit = bytes } }

// withMemorySweep, withRSS and withOOMKills are test seams.
func withMemorySweep(every time.Duration) Option { return func(d *Driver) { d.memSweepEvery = every } }
func withRSS(f func(pgid int) (int64, bool)) Option {
	return func(d *Driver) { d.rssOf = f }
}
func withOOMKills(f func() (int64, bool)) Option { return func(d *Driver) { d.oomKills = f } }

func (d *Driver) measureRSS(pgid int) (int64, bool) {
	if d.rssOf != nil {
		return d.rssOf(pgid)
	}
	return groupRSS(pgid)
}

func (d *Driver) countOOMKills() (int64, bool) {
	if d.oomKills != nil {
		return d.oomKills()
	}
	return ownOOMKills()
}

// watchOOM notes the cgroup's OOM count at the server's start and, once the process is
// gone, asks whether the kernel killed it for memory. Only isolated sessions with a
// record are watched: a session with none could not be started again.
func (d *Driver) watchOOM(srv *server) {
	if d.shared != nil || d.store == nil || srv == nil || srv.proc == nil {
		return
	}
	srv.oomBase, srv.oomBaseOK = d.countOOMKills()
	if !srv.oomBaseOK {
		return // nothing to tell an OOM kill from another SIGKILL by
	}
	go func() {
		<-srv.proc.done
		if srv.stopping.Load() || srv.stoppedOnPurpose() || !srv.proc.killedBy(syscall.SIGKILL) {
			return
		}
		now, ok := d.countOOMKills()
		if !ok || now <= srv.oomBase {
			return
		}
		d.stopForMemory(srv, causeOOMKill,
			"the kernel killed the session's runtime process for memory ("+srv.proc.exitSummary()+")")
	}()
}

// startMemorySweep starts the goroutine that measures memory. It runs only with a
// limit and a state directory, and stops with Shutdown.
func (d *Driver) startMemorySweep() {
	if d.memLimit <= 0 || d.store == nil || d.shared != nil || d.memStopCh != nil {
		return
	}
	if _, ok := d.measureRSS(1); !ok && d.rssOf == nil {
		d.say("opencode: a memory limit is in force but this platform cannot measure a process group's resident memory, " +
			"so it is not enforced")
		return
	}
	every := d.memSweepEvery
	if every <= 0 {
		every = defaultMemorySweepEvery
	}
	d.memStopCh = make(chan struct{})
	d.memDone = make(chan struct{})
	stop, done := d.memStopCh, d.memDone
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			d.mu.RLock()
			closed := d.closed
			d.mu.RUnlock()
			if closed {
				return
			}
			d.checkMemory(stop)
		}
	}()
}

// stopMemorySweep ends the goroutine and waits for it. Safe to call any number of times.
func (d *Driver) stopMemorySweep() {
	if d.memStopCh == nil {
		return
	}
	d.memStopOnce.Do(func() { close(d.memStopCh) })
	<-d.memDone
}

// checkMemory is one pass: every running server whose process group holds more than the
// limit is stopped.
func (d *Driver) checkMemory(stop <-chan struct{}) {
	defer telemetry.Loop("opencode.memory-sweep")() // #555
	for _, k := range d.knownIDs() {
		select {
		case <-stop:
			return
		default:
		}
		srv := k.srv
		if d.phaseOf(srv) != phaseRunning || srv.proc == nil || srv.proc.cmd == nil || srv.proc.cmd.Process == nil {
			continue
		}
		rss, ok := d.measureRSS(srv.proc.cmd.Process.Pid)
		if !ok || rss <= d.memLimit {
			continue
		}
		d.stopForMemory(srv, causeMemoryLimit, fmt.Sprintf(
			"the session's runtime process held %s of resident memory, over the limit of %s",
			byteSize(rss), byteSize(d.memLimit)))
	}
}

// stopForMemory stops (or, for an already dead one, accounts for) a server on account
// of its memory, leaving the session in the shape that fits it:
//
//   - one that can be started from its record alone is stopped like a parked one, with
//     the cause on its note and in its record, so the next input starts it and a service
//     restart leaves it stopped;
//   - one whose create carried caller-supplied environment is listed unknown, and its
//     caller brings it back with a revive (revive.go).
func (d *Driver) stopForMemory(srv *server, cause, detail string) {
	id, ok := d.sessionOf(srv)
	if !ok {
		return
	}
	unlock := d.lockLifecycle(id)
	defer unlock()

	k, seen := d.wasSeen(id)
	d.mu.RLock()
	closed := d.closed
	d.mu.RUnlock()
	if closed || !seen || k.srv != srv || srv.stopping.Load() || srv.stoppedOnPurpose() {
		return
	}
	rec := d.store.load(id)
	if rec == nil {
		d.say("opencode: session %s: %s, and it has no record to be started again from; left as it is", id, detail)
		return
	}
	now := d.now()
	ref := fleet.SessionRef{Machine: d.machine, ID: id, Name: k.name}

	if rec.recreateReason() != "" {
		srv.wedge.Store(&wedgeNote{at: now, cause: detail})
		srv.pauseForShutdown()
		msg := detail + "; its runtime process was stopped and this driver cannot start it again without the " +
			"caller-supplied environment the session was created with; supply that environment again to " +
			"revive it, or close the session"
		d.listWedged(id, srv, ref, recreateWedgedCallerEnv, msg)
		d.say("opencode: stopped the runtime of session %s (%s); it needs its caller's environment to be started again", id, cause)
		return
	}

	note := &parkNote{at: now, cause: cause, detail: detail, lastTurn: &fleet.TurnEnd{
		Outcome:   "interrupted",
		Reason:    detail + "; a turn that was running did not finish",
		Retryable: true,
	}}
	if cause == causeMemoryLimit {
		// The process is still there to ask: a session that was idle ended its last turn
		// normally, and must not be reported as cut short.
		ctx, cancel := context.WithTimeout(context.Background(), parkReadTimeout)
		if idle, err := d.idleNow(ctx, srv, id); err == nil && idle {
			note.lastTurn = d.turnVerdict(ctx, srv, id).turn
		}
		cancel()
	}
	// The record says so before the process stops, as a park does (muster #423): a
	// restart that finds the process gone finds the reason beside it. Without it the
	// restart would start the session with all the others.
	rec.Parked = note.record(d.idleStop)
	if err := d.store.write(rec); err != nil {
		d.say("opencode: stopped session %s for its memory but could not record it, so a service restart will start it again: %v", id, err)
	}
	srv.park.Store(note)
	srv.pauseForShutdown()
	d.say("opencode: stopped session %s (%s); its next input starts it again", id, cause)
}

// byteSize words a size for a message: "21.4 GiB".
func byteSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
