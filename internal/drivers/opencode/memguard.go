package opencode

import (
	"context"
	"fmt"
	"github.com/futurelastic/muster/internal/telemetry"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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
//     resident memory of the processes that make up each running server's session — the
//     runtime and its helpers, not the commands a turn runs (muster #770; rss_linux.go)
//     — and, over the limit, stops it. That is a stop in the sense park.go already has: the session keeps its record
//     and its directory, a state read says why it is stopped, and the NEXT INPUT starts
//     it again on a fresh process. The service sets the limit on by default at a quarter
//     of physical memory (muster #541); this driver enforces whatever it is given, and
//     zero means none. Measured on Linux only; elsewhere nothing measures and the limit
//     is reported as not enforced.
//   - A runtime the kernel killed for memory is told from one that died for another
//     reason by two facts together: it ended on SIGKILL while nothing here was stopping
//     it, and its control group counted one more oom_kill than when the server started:
//     the service's own group, or, for a runtime started in the session slice, the
//     slice (muster #706). The count is the group's, not the process's: an OOM kill of
//     anything else in it (another session, or a terminal pane where those share the
//     slice) between the start and a hand `kill -9` reads as this one's.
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
	// causeMemoryBudget is a stop because every session's runtime together held more
	// than the budget, and this one was chosen to give memory back (muster #554).
	causeMemoryBudget = "memory-budget"
)

// defaultMemorySweepEvery is how often resident memory is measured. A runaway grows
// by gigabytes over minutes, so a pass every few seconds is as fine as it needs to be.
const defaultMemorySweepEvery = 15 * time.Second

// WithMemoryBudget sets the most resident memory, in bytes, all the sessions' runtimes
// together may hold (muster #554). The per-session limit cannot stop forty sessions that
// each stay under it from loading a machine, so a sweep that finds the total over the
// budget stops ONE session per pass, measures again on the next, and stops another only
// if the total is still over. The victim is the largest runtime that is idle (its stop
// costs a cold start and no turn); only when none is idle, the largest busy one, whose
// running turn is then reported as cut short and retryable. A session that cannot be
// started from its record alone (its create carried caller-supplied environment) is never
// the victim: the budget is the machine's problem, not that session's. Zero sets no
// budget. The same conditions as the per-session limit apply: a state directory, and
// Linux for the measurement.
func WithMemoryBudget(bytes int64) Option { return func(d *Driver) { d.memBudget = bytes } }

// WithMemoryLimit sets the most resident memory, in bytes, one session's runtime (the
// processes that make it up — see rss_linux.go, muster #770) may hold before this driver
// stops it. Zero sets no limit; the service computes its default from physical memory
// (muster #541) and passes it here. It applies only with a state directory, because the
// stopped session is started again from its record, and only where the platform lets
// resident memory be measured (Linux).
func WithMemoryLimit(bytes int64) Option { return func(d *Driver) { d.memLimit = bytes } }

// withMemorySweep, withRSS and withOOMKills are test seams.
func withMemorySweep(every time.Duration) Option { return func(d *Driver) { d.memSweepEvery = every } }
func withRSS(f func(pid int) (int64, bool)) Option {
	return func(d *Driver) { d.rssOf = f }
}
func withOOMKills(f func() (int64, bool)) Option { return func(d *Driver) { d.oomKills = f } }

func (d *Driver) measureRSS(srv *server) (int64, bool) {
	if d.rssOf != nil {
		if srv == nil || srv.proc == nil {
			return 0, false
		}
		return d.rssOf(srv.proc.pid())
	}
	return groupRSS(srv)
}

func (d *Driver) countOOMKills(dir string) (int64, bool) {
	if d.oomKills != nil {
		return d.oomKills()
	}
	if dir == "" {
		return 0, false
	}
	return readOOMKills(dir)
}

// countingGroup is the control group, by its cgroup v2 path, where a memory kill
// of a runtime in group child is still counted after the kill, given the group the
// service itself is in (muster #706). A scope other than the service's own group
// is gone once it empties, so its parent is the one to read; any other group is
// read itself.
func countingGroup(own, child string) string {
	if child != own && strings.HasSuffix(child, ".scope") {
		return path.Dir(child)
	}
	return child
}

// readOOMKills is the oom_kill figure of the control group mounted at dir: how
// many processes in it, or in any group under it, the kernel has killed for
// memory.
func readOOMKills(dir string) (int64, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// watchOOM notes the cgroup's OOM count at the server's start and, once the process is
// gone, asks whether the kernel killed it for memory. Only isolated sessions with a
// record are watched: a session with none could not be started again.
//
// It is the ONE place that decides whether a process that ended on SIGKILL was killed
// for memory (muster #627). It arms srv.oomSettled before the server is tracked, and
// its goroutine closes it once the decision is made, so watchExit and busSettled can
// wait for that decision instead of racing it and announcing a death that was a stop.
// A server this function does not watch is left with a nil channel, and the announcers
// then do not wait.
func (d *Driver) watchOOM(srv *server) {
	if d.shared != nil || d.store == nil || srv == nil || srv.proc == nil {
		return
	}
	// The runtime is up, so where it was placed is final (muster #706): read it
	// now, from the process itself, so a start that fell back to a plain one is
	// counted where it really is.
	dir, _ := oomCountDir(srv.proc.pid())
	srv.oomBase, srv.oomBaseOK = d.countOOMKills(dir)
	if !srv.oomBaseOK {
		return // nothing to tell an OOM kill from another SIGKILL by
	}
	srv.oomSettled = make(chan struct{})
	go func() {
		defer close(srv.oomSettled)
		<-srv.proc.done
		if srv.stopping.Load() || srv.stoppedOnPurpose() || !srv.proc.killedBy(syscall.SIGKILL) {
			return
		}
		now, ok := d.countOOMKills(dir)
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
	if (d.memLimit <= 0 && d.memBudget <= 0) || d.store == nil || d.shared != nil || d.memStopCh != nil {
		return
	}
	if !rssAvailable && d.rssOf == nil {
		d.say("opencode: a memory limit or budget is in force but this platform cannot measure a session's " +
			"resident memory, so it is not enforced")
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

// memSample is one running server and the resident memory its process group held when
// a pass measured it.
type memSample struct {
	id  string
	srv *server
	rss int64
}

// checkMemory is one pass: every running server whose session holds more than the
// per-session limit is stopped; then, when the servers left together hold more than the
// budget, one of them is stopped to give memory back.
func (d *Driver) checkMemory(stop <-chan struct{}) {
	defer telemetry.Loop("opencode.memory-sweep")() // #555
	var left []memSample
	var total int64
	for id, k := range d.knownIDs() {
		select {
		case <-stop:
			return
		default:
		}
		srv := k.srv
		if d.phaseOf(srv) != phaseRunning || srv.proc.pid() == 0 {
			continue
		}
		// muster #816: a panic costs the pass this one session.
		d.contained("the memory check of session "+id, func() {
			rss, ok := d.measureRSS(srv)
			if !ok {
				return
			}
			if d.memLimit > 0 && rss > d.memLimit {
				d.stopForMemory(srv, causeMemoryLimit, fmt.Sprintf(
					"the session's runtime process held %s of resident memory, over the limit of %s",
					byteSize(rss), byteSize(d.memLimit)))
				return
			}
			left = append(left, memSample{id: id, srv: srv, rss: rss})
			total += rss
		})
	}
	if d.memBudget > 0 && total > d.memBudget {
		d.stopOneForBudget(stop, left, total)
	}
}

// stopOneForBudget stops one of the sampled servers: the largest idle one, else the
// largest busy one, never one that could not be started again from its record alone.
func (d *Driver) stopOneForBudget(stop <-chan struct{}, samples []memSample, total int64) {
	sort.Slice(samples, func(i, j int) bool {
		if samples[i].rss != samples[j].rss {
			return samples[i].rss > samples[j].rss
		}
		return samples[i].id < samples[j].id
	})
	var busy *memSample
	for i := range samples {
		select {
		case <-stop:
			return
		default:
		}
		c := &samples[i]
		rec := d.store.load(c.id)
		if rec == nil || rec.recreateReason() != "" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), parkReadTimeout)
		var idle bool
		var err error
		// muster #816: a panic leaves this one not known to be idle.
		d.contained("the idle check of session "+c.id, func() { idle, err = d.idleNow(ctx, c.srv, c.id) })
		cancel()
		if err == nil && idle {
			d.stopForBudget(c, total)
			return
		}
		if busy == nil {
			busy = c
		}
	}
	if busy == nil {
		d.say("opencode: the sessions together hold %s of resident memory, over the budget of %s, and none of them can be "+
			"stopped and started again from its record", byteSize(total), byteSize(d.memBudget))
		return
	}
	d.stopForBudget(busy, total)
}

func (d *Driver) stopForBudget(c *memSample, total int64) {
	d.stopForMemory(c.srv, causeMemoryBudget, fmt.Sprintf(
		"the sessions' runtimes together held %s of resident memory, over the budget of %s, and this one held %s",
		byteSize(total), byteSize(d.memBudget), byteSize(c.rss)))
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
	if cause == causeMemoryLimit || cause == causeMemoryBudget {
		// The process is still there to ask: a session that was idle ended its last turn
		// normally, and must not be reported as cut short.
		ctx, cancel := context.WithTimeout(context.Background(), parkReadTimeout)
		// muster #816: a panic in either read leaves the turn reported cut short, and
		// the session is stopped for its memory all the same.
		d.contained("reading how the last turn of session "+id+" ended", func() {
			if idle, err := d.idleNow(ctx, srv, id); err == nil && idle {
				note.lastTurn = d.turnVerdict(ctx, srv, id).turn
			}
		})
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
