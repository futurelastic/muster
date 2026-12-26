package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"syscall"
	"time"
)

// How the end of a session is shown on macOS (muster #906, ADR 901 § 2a).
//
// A macOS profile is inherited by every child and cannot be taken off or replaced. So
// a profile that allows one random name no other profile allows is a label, and the
// kernel can be asked of any process whether it carries it. What a session started
// carries it for good, wherever it went and whatever it gave up. EndLabelled stops all
// of it and says whether nothing of it runs any more.
//
// This file is the rule, over the few things it needs from the system, so that every
// platform tests it. label_darwin.go is the system.
//
// # Why one clear pass is enough
//
// Labelled comes only from labelled: if none runs at one moment, none runs later. The
// list of processes is made in one step under the kernel's lock, and a child is in it
// before it can run. What is running when it is made is in it, with one exception that
// is a limit (below).
//
// "Not labelled" is also what the kernel says of a process that is ending, labelled or
// not. So the question comes first and the look at the process second: one that does
// not read as ending afterwards was not ending when it answered. One that does may have
// started another after the list was made, so it is passed over only if it was seen as
// a zombie before the list, or ending for exitingFor.
//
// The one process of a session without the label is the launcher before it applies the
// profile. That is the agent itself, whose end the caller has confirmed.
//
// # Limits
//
//   - exitingFor is a bound and no proof: a process that is exiting and not yet a
//     zombie can have a thread inside a spawn, which would have to take longer than that.
//   - The kernel sizes its list before it takes the lock, so a burst of new processes
//     can cut it short. Process 0 is the last of the live ones, so a list with it has
//     them all. Exiting processes come after it, and one could be missing unseen.
//   - The system has no handle on a process, so between the last question and the
//     signal its id could go to another one.

const (
	labelPrefix = "muster.session."
	// labelNobody is a name no profile of this service allows. A process that may look
	// it up is not confined by one, so its answer about a label means nothing.
	labelNobody = "muster.nobody"
)

var (
	errBadLabel = errors.New("sandbox: this is no label of a session")
	// errLabelEverywhere: the system answers "labelled" for a process that cannot be.
	errLabelEverywhere = errors.New("sandbox: the system says that processes outside every session carry a session's label, so nothing was stopped")
)

// NewLabel is a label no other session has.
func NewLabel() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return labelPrefix + hex.EncodeToString(b[:])
}

func isLabel(s string) bool {
	b, err := hex.DecodeString(strings.TrimPrefix(s, labelPrefix))
	return err == nil && len(b) == 16 && labelPrefix+hex.EncodeToString(b) == s
}

// answer is what the system says of a process and a label.
type answer int

const (
	cannotTell answer = iota
	labelled
	notLabelled
)

// look is one look at a process.
type look struct {
	started time.Time // to the microsecond
	exiting bool      // the exit has begun
	zombie  bool      // no thread is left, and its parent has not collected it
}

// processTable is what the rule needs from the system.
type processTable interface {
	self() int
	now() time.Time
	sleep(time.Duration)
	// list is the ids of all processes. whole is false when it may be cut short.
	list() (ids []int, whole bool, err error)
	ask(pid int, label string) answer
	// look is false when there is no such process, or it cannot be read.
	look(pid int) (look, bool)
	signal(pid int, sig syscall.Signal)
}

const (
	labelTerm = 2 * time.Second // after SIGTERM
	labelKill = 3 * time.Second // after SIGKILL
	// exitingFor is how long a process has to have been exiting before it is passed over.
	exitingFor = time.Second
	// labelPause is the wait after a pass that signalled nothing.
	labelPause = 2 * time.Millisecond
)

// instance is one process: its id alone can be given to another.
type instance struct {
	pid     int
	started int64 // microseconds
}

// seenEnding is when an instance was first seen ending, and whether as a zombie.
type seenEnding struct {
	since  time.Time
	zombie bool
}

// labelEnder is one EndLabelled.
type labelEnder struct {
	processTable
	label  string
	ending map[instance]seenEnding
	told   map[instance]bool // had its SIGTERM
}

// end stops what carries the label and reports whether nothing does any more. It
// returns an error, and has signalled nothing more, when the system's answers cannot
// be used.
func (e *labelEnder) end() (bool, error) {
	if !isLabel(e.label) {
		return false, errBadLabel
	}
	e.ending, e.told = map[instance]seenEnding{}, map[instance]bool{}
	for _, step := range []struct {
		sig  syscall.Signal
		wait time.Duration
	}{{syscall.SIGTERM, labelTerm}, {syscall.SIGKILL, labelKill}} {
		for begun := e.now(); e.now().Sub(begun) < step.wait; {
			clear, signalled, err := e.pass(step.sig)
			if err != nil || clear {
				return clear, err
			}
			if !signalled {
				e.sleep(labelPause)
			}
		}
	}
	return false, nil
}

// pass goes through all processes once and signals those with the label. It is clear
// when it saw none, and nothing it could not judge.
func (e *labelEnder) pass(sig syscall.Signal) (clear, signalled bool, err error) {
	clear = true
	// The brake. If one of these reads as labelled, everything might.
	for _, pid := range []int{e.self(), 1} {
		switch e.ask(pid, e.label) {
		case labelled:
			return false, false, errLabelEverywhere
		case cannotTell:
			clear = false
		}
	}
	at := e.now()
	ids, whole, err := e.list()
	if err != nil {
		return false, false, nil // it is asked again
	}
	clear = clear && whole
	stop := func(p instance) {
		clear = false
		if sig == syscall.SIGTERM && e.told[p] {
			return
		}
		if e.ask(p.pid, e.label) == labelled {
			e.signal(p.pid, sig)
			e.told[p], signalled = true, true
		}
	}
	seen := map[instance]seenEnding{}
	for _, pid := range ids {
		if pid == 0 || pid == e.self() {
			continue
		}
		says := e.ask(pid, e.label) // first the question, then the look
		is, there := e.look(pid)
		if !there {
			clear = false
			continue
		}
		p := instance{pid, is.started.UnixMicro()}
		switch {
		case p.started >= at.UnixMicro(): // not the process that was listed
			if says == labelled {
				stop(p)
			}
			clear = false
		case is.exiting || is.zombie:
			before, known := e.ending[p]
			if !known || (!before.zombie && at.Sub(before.since) < exitingFor) {
				clear = false
			}
			if !known {
				before.since = e.now()
			}
			before.zombie = before.zombie || is.zombie
			seen[p] = before // counts from the next pass
		case says == labelled:
			stop(p)
		case says != notLabelled:
			clear = false
		}
	}
	for p, s := range seen {
		e.ending[p] = s
	}
	return clear, signalled, nil
}
