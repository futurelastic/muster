package sandbox

import (
	"errors"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The rule of label.go over processes a test makes up, so that every platform tests
// it. What the system answers is label_darwin_test.go's.

// madeUp is a process table a test wrote. What happens to it between two questions is
// the test's too: on is called before each answer.
type madeUp struct {
	clock time.Time
	procs map[int]*madeUpProc
	// on is called before an answer, with "list", "ask" or "look" and the process.
	on func(what string, pid int)
	// noZero leaves process 0 out of the list; full fills the buffer.
	noZero, full bool
	broken       error
	signals      []string
	lists        int
	everybody    bool // the system answers "labelled" for every process
}

type madeUpProc struct {
	look
	labelled bool
	// stays: no signal ends it.
	stays bool
}

const madeUpSelf = 50

func newMadeUp() *madeUp {
	m := &madeUp{clock: time.Unix(1_800_000_000, 0), procs: map[int]*madeUpProc{}, on: func(string, int) {}}
	m.add(1, false)
	m.add(madeUpSelf, false)
	m.add(60, false)
	return m
}

func (m *madeUp) add(pid int, labelled bool) *madeUpProc {
	p := &madeUpProc{look: look{started: m.clock}, labelled: labelled}
	m.procs[pid] = p
	m.clock = m.clock.Add(time.Millisecond)
	return p
}

func (m *madeUp) self() int             { return madeUpSelf }
func (m *madeUp) now() time.Time        { return m.clock }
func (m *madeUp) sleep(d time.Duration) { m.clock = m.clock.Add(d) }

func (m *madeUp) list() ([]int, bool, error) {
	m.on("list", 0)
	m.lists++
	m.clock = m.clock.Add(5 * time.Millisecond)
	if m.broken != nil {
		return nil, false, m.broken
	}
	var ids []int
	for pid := range m.procs {
		ids = append(ids, pid)
	}
	slices.Sort(ids)
	return append(ids, 0), !m.noZero && !m.full, nil
}

// ask answers as the kernel does: a process that is ending does not show its label.
func (m *madeUp) ask(pid int, _ string) answer {
	m.on("ask", pid)
	p := m.procs[pid]
	if m.everybody || (p != nil && p.labelled && !p.exiting && !p.zombie) {
		return labelled
	}
	return notLabelled
}

func (m *madeUp) look(pid int) (look, bool) {
	m.on("look", pid)
	if p := m.procs[pid]; p != nil {
		return p.look, true
	}
	return look{}, false
}

func (m *madeUp) signal(pid int, sig syscall.Signal) {
	m.signals = append(m.signals, sig.String())
	if p := m.procs[pid]; p != nil && !p.stays {
		delete(m.procs, pid)
	}
}

func (m *madeUp) ender() *labelEnder { return &labelEnder{processTable: m, label: NewLabel()} }

func (m *madeUp) end(t *testing.T) bool {
	t.Helper()
	clear, err := m.ender().end()
	if err != nil {
		t.Fatal(err)
	}
	return clear
}

// running is the labelled processes that run.
func (m *madeUp) running() (n int) {
	for _, p := range m.procs {
		if p.labelled && !p.zombie {
			n++
		}
	}
	return n
}

func TestEndLabelled_StopsAndSaysClear(t *testing.T) {
	m := newMadeUp()
	m.add(70, true)
	m.add(71, true)
	if !m.end(t) || m.running() != 0 || len(m.signals) != 2 || m.procs[60] == nil {
		t.Errorf("signals %v, still there %v", m.signals, m.procs)
	}
	m = newMadeUp()
	m.add(70, true).stays = true
	if begun := m.clock; m.end(t) {
		t.Error("clear, and a process that cannot be stopped runs")
	} else if took := m.clock.Sub(begun); took < labelTerm+labelKill || took > labelTerm+labelKill+time.Second {
		t.Errorf("it gave up after %s", took)
	}
	if terms := strings.Count(strings.Join(m.signals, " "), syscall.SIGTERM.String()); terms != 1 {
		t.Errorf("it had %d SIGTERMs", terms)
	}
}

// R1: X is in the list and runs, starts C, and is a zombie when it is asked. C is not in
// the list, so this list cannot say that all is clear.
func TestEndLabelled_AZombieNotSeenBeforeIsNotClear(t *testing.T) {
	m := newMadeUp()
	x := m.add(70, true)
	m.on = func(what string, pid int) {
		if what == "ask" && pid == 70 && !x.zombie {
			m.add(71, true).stays = true
			x.zombie, x.exiting = true, true
		}
	}
	e := m.ender()
	e.ending, e.told = map[instance]seenEnding{}, map[instance]bool{}
	if clear, _, err := e.pass(syscall.SIGTERM); clear || err != nil || m.running() != 1 {
		t.Errorf("the pass says clear %v (%v) while %d run", clear, err, m.running())
	}
	if m.end(t) {
		t.Error("clear while the child runs")
	}
	m.procs[71].stays = false
	if !m.end(t) || m.running() != 0 {
		t.Error("the zombie, seen before, keeps the answer back")
	}
}

// R3: the kernel stops showing the label before the process is a zombie.
func TestEndLabelled_AnExitingProcess(t *testing.T) {
	took := func(m *madeUp) time.Duration {
		begun := m.clock
		if !m.end(t) {
			t.Fatal("not shown clear")
		}
		return m.clock.Sub(begun)
	}
	m := newMadeUp()
	m.add(70, false).exiting = true
	if d := took(m); d < exitingFor || d > exitingFor+100*time.Millisecond {
		t.Errorf("a process stuck in its exit is passed over after %s", d)
	}
	m = newMadeUp()
	x := m.add(70, false)
	x.exiting = true
	m.on = func(what string, _ int) {
		if what == "list" && m.lists == 3 {
			x.zombie = true
		}
	}
	if d := took(m); m.lists != 5 || d > exitingFor/2 {
		// Lists 1 to 3 see it exiting, 4 sees the zombie, 5 passes it over.
		t.Errorf("one that became a zombie is passed over in list %d, after %s", m.lists, d)
	}
	// The same id is not the same process.
	m = newMadeUp()
	m.add(70, false).zombie = true
	m.on = func(what string, _ int) {
		if what == "list" && m.lists > 0 && m.lists < 10 {
			m.add(70, false).zombie = true
		}
	}
	if took(m); m.lists != 12 {
		// The last new one comes as list 10 is made, 11 knows it and 12 passes it over.
		t.Errorf("a zombie was passed over for another one with its id, in list %d", m.lists)
	}
}

// R4: a process that ends between the question and the look is not believed.
func TestEndLabelled_TheQuestionComesFirst(t *testing.T) {
	m := newMadeUp()
	x := m.add(70, true)
	x.stays = true
	// It ends right before the kernel answers, and a look before that showed it running.
	m.on = func(what string, pid int) {
		if what == "ask" && pid == 70 && !x.exiting {
			x.exiting = true
			m.add(71, true).stays = true
		}
	}
	e := m.ender()
	e.ending, e.told = map[instance]seenEnding{}, map[instance]bool{}
	if clear, _, _ := e.pass(syscall.SIGTERM); clear {
		t.Error("clear while the child runs")
	}
}

// R5: a list that may be cut short does not show that nothing runs.
func TestEndLabelled_ACutListIsNotClear(t *testing.T) {
	for name, set := range map[string]func(*madeUp, bool){
		"cut short": func(m *madeUp, on bool) { m.noZero = on },
		"full":      func(m *madeUp, on bool) { m.full = on },
		"none": func(m *madeUp, on bool) {
			if m.broken = nil; on {
				m.broken = errors.New("no list")
			}
		},
	} {
		m := newMadeUp()
		set(m, true)
		if m.end(t) {
			t.Errorf("clear on a list that is %s", name)
		}
		set(m, false)
		if !m.end(t) {
			t.Errorf("not clear once the list is whole (%s)", name)
		}
	}
	m := newMadeUp()
	m.noZero = true
	m.add(70, true)
	if m.end(t); m.running() != 0 {
		t.Error("what a cut list shows is not stopped")
	}
}

// An id that is not the listed process any more says nothing about that one.
func TestEndLabelled_AnIdThatIsGoneOrNewIsNotClear(t *testing.T) {
	for name, become := range map[string]func(*madeUp){
		"gone":       func(m *madeUp) { delete(m.procs, 70) },
		"given away": func(m *madeUp) { m.add(70, false) },
	} {
		m := newMadeUp()
		m.add(70, true)
		m.on = func(what string, pid int) {
			if what == "ask" && pid == 70 && m.running() == 1 && m.procs[71] == nil {
				m.add(71, true)
				become(m)
			}
		}
		e := m.ender()
		e.ending, e.told = map[instance]seenEnding{}, map[instance]bool{}
		if clear, _, _ := e.pass(syscall.SIGTERM); clear || m.running() != 1 {
			t.Errorf("%s: clear while the child runs", name)
		}
	}
	// A new process with the label is stopped all the same.
	m := newMadeUp()
	m.on = func(what string, _ int) {
		if what == "list" && m.lists == 0 {
			m.clock = m.clock.Add(time.Millisecond)
			m.add(70, true)
		}
	}
	if !m.end(t) || len(m.signals) != 1 {
		t.Errorf("signals %v", m.signals)
	}
}

// The brake: answers that cannot be true stop nothing.
func TestEndLabelled_TheBrake(t *testing.T) {
	m := newMadeUp()
	m.add(70, true)
	m.everybody = true
	if clear, err := m.ender().end(); clear || !errors.Is(err, errLabelEverywhere) || len(m.signals) != 0 {
		t.Errorf("clear %v, %v, signals %v", clear, err, m.signals)
	}
	for _, bad := range []string{"", "muster.session.", labelNobody, "muster.session." + strings.Repeat("A", 32), strings.Repeat("0", 32)} {
		e := &labelEnder{processTable: newMadeUp(), label: bad}
		if clear, err := e.end(); clear || err == nil {
			t.Errorf("the label %q is taken", bad)
		}
	}
}

func TestNewLabel(t *testing.T) {
	a, b := NewLabel(), NewLabel()
	if a == b || !isLabel(a) || !isLabel(b) {
		t.Errorf("labels %q and %q", a, b)
	}
}
