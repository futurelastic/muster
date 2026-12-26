//go:build linux

package keeper

import (
	"errors"
	"os"
	"strconv"
	"syscall"
	"time"
)

// canReap says whether a keeper can be the reaper of its agent's tree here.
const canReap = true

// The reaper (ADR 890 § 5). A keeper that was asked to be one is the parent of last
// resort of everything its agent starts, however deep: when a process in that tree
// ends, the kernel gives its children to the keeper. So nothing leaves the tree by
// detaching, and the kernel's "no child is left" is the proof that all of it ended.
//
// /proc only says whom to signal. A process it does not show is not stopped, and is
// still counted, because the kernel still has it as a child.

// prSetChildSubreaper is PR_SET_CHILD_SUBREAPER of prctl(2).
const prSetChildSubreaper = 36

// becomeReaper makes this process the reaper of its descendants. It is called before
// the agent is started, and holds for the life of the process.
func becomeReaper() error {
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0, 0, 0, 0); e != 0 {
		return e
	}
	return nil
}

// reaper collects every child of the keeper.
type reaper struct {
	agent  int
	exited chan Exit     // the agent's own exit, once
	empty  chan struct{} // closed when the kernel says that no child is left
}

// reapAgent starts collecting. From here on nothing else in this process may wait for
// a child: wait4(-1) takes the status of any. The keeper starts one process, its
// agent; a second one would have to be collected here too.
func reapAgent(a *agentProc) *reaper {
	r := &reaper{agent: a.info.Pid, exited: make(chan Exit, 1), empty: make(chan struct{})}
	_ = a.cmd.Process.Release()
	go r.collect()
	return r
}

func (r *reaper) collect() {
	for {
		var ws syscall.WaitStatus
		// WALL: without it a child that was made with another exit signal is not
		// seen, and "no child" would be said while it runs.
		pid, err := syscall.Wait4(-1, &ws, syscall.WALL, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
		case errors.Is(err, syscall.ECHILD):
			close(r.empty)
			return
		case err != nil: // not an answer: it is asked again
			time.Sleep(retryEvery)
		case pid == r.agent:
			r.exited <- exitOfStatus(ws)
		}
	}
}

func exitOfStatus(ws syscall.WaitStatus) Exit {
	if ws.Signaled() {
		return Exit{Signal: ws.Signal().String()}
	}
	c := ws.ExitStatus()
	return Exit{Code: &c}
}

// clear stops what is left of the tree and reports whether the kernel said that
// nothing is. The agent itself has been collected.
func (r *reaper) clear() bool {
	for _, step := range []struct {
		sig  syscall.Signal
		wait time.Duration
	}{{syscall.SIGTERM, treeGrace}, {syscall.SIGKILL, killWait}} {
		told := map[member]bool{}
		for deadline := time.Now().Add(step.wait); time.Now().Before(deadline); {
			// Listed again each round: what is being stopped can still start more. A
			// list that cannot be read stops nothing, and proves nothing.
			left, _ := listTree()
			for _, m := range left {
				if !told[m] {
					told[m] = signalMember(m, step.sig)
				}
			}
			select {
			case <-r.empty:
				return true
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	return false
}

// signalMember signals the process only if it is still the one that was listed. The
// handle is taken before the start time is compared, so an id that is given away in
// between is not signalled. Its state is not looked at: a process whose main thread has
// ended reads as ended while others run, and one that did end takes a signal for nothing.
func signalMember(m member, sig syscall.Signal) bool {
	p, err := os.FindProcess(m.pid)
	if err != nil {
		return false
	}
	defer p.Release()
	if st, err := readStat(m.pid); err != nil || st.started != m.started {
		return false
	}
	return p.Signal(sig) == nil
}

// listTree is descendants; a test replaces it by one that sees nothing.
var listTree = descendants

// descendants lists the processes below this one, whatever their state (signalMember).
func descendants() ([]member, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	all := map[int]procStat{}
	for _, e := range ents {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			if st, err := readStat(pid); err == nil {
				all[pid] = st
			}
		}
	}
	self := os.Getpid()
	var found []member
	for pid, st := range all {
		seen := map[int]bool{pid: true}
		for at := st.ppid; at > 1 && !seen[at]; at = all[at].ppid {
			if at == self {
				found = append(found, member{pid: pid, started: st.started})
				break
			}
			seen[at] = true
		}
	}
	return found, nil
}
