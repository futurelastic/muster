//go:build linux || darwin

package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// How often a session is given another seat, and what does not wait for a long copy or a
// long emptying.

// An answer that an account is not signed in can be wrong for every seat of it. One
// session does not take them all.
func TestSeat_OneMoveAfterALostSignIn(t *testing.T) {
	a := turnRig(t)
	first, server := a.seat(), a.server()
	a.addSeat("one@example.test")
	a.addSeat("one@example.test")
	third := func(when, second string) {
		t.Helper()
		time.Sleep(200 * time.Millisecond) // time for more tries
		doc, free := a.d.seats.view(), 0
		for _, s := range doc.Seats {
			if s.State == seatFree && s.ID != first && lookAtSignIn(a.d.seats.seatDir(s.ID)) == signInThere {
				free++
			}
		}
		if a.seat() != second || free != 1 {
			t.Errorf("%s it is on seat %s, was on %s, and %d are free: %+v", when, a.seat(), second, free, doc.Seats)
		}
	}
	a.file(accountFile, true, "none") // whatever seat it is asked on
	a.sent(`fail "unauthorized"`, fleet.OutcomeSubmitted)
	a.waits(fleet.StatusUnknown, noSeatLostAgain)
	second := a.seat()
	if second == first {
		t.Fatal("it did not move, so the case is not made")
	}
	third("after some tries", second)
	tried := a.started()
	eventually(t, "it is tried again where it is", func() bool { return a.started() > tried })
	a.down()
	a.up()
	a.waits(fleet.StatusUnknown, noSeatLostAgain)
	third("after a restart", second)

	// The answer was wrong, and it goes on where it is.
	a.file(accountFile, false)
	a.runs(server)
	third("with a good answer", second)
	a.guarded()

	// The sign-in goes again, for good.
	a.sent("two", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	server = a.server()
	a.loses()
	third("when it goes again", second)
	a.down()
	a.up()
	a.reads(fleet.StatusIdle)
	third("when it goes again, after a restart", second)
	if a.server() != server {
		t.Error("its server was not left alone")
	}

	// A person signs the account in once more.
	added := a.addSeat("one@example.test")
	a.runs(server)
	next := a.seat()
	if next == second || a.held().record().LostMove.From != second || !slices.Contains(a.held().record().LostMove.Seats, added) {
		t.Errorf("it is on seat %s, and its record says %+v", next, a.held().record().LostMove)
	}
	a.sent("three", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.loses()
	third("after its next move", next)
}

// What is asked on a start is not enough to take a seat at once, also when one is free.
func TestSeat_AGateThatFindsNoAccountWaits(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) { c.limits.again = []time.Duration{time.Second} })
	old, server := a.seat(), a.server()
	a.addSeat("one@example.test")
	a.signedOut()
	a.killServer()
	a.waits(fleet.StatusUnknown, "it is tried again later")
	time.Sleep(200 * time.Millisecond)
	if a.seat() != old || a.started() != 2 {
		t.Errorf("before the wait was over it was on seat %s, and %d servers were started", a.seat(), a.started())
	}
	a.runs(server)
	if a.seat() == old {
		t.Error("it did not go to the free seat after the wait")
	}
}

// A person who signs the account in does not have to wait for the next try.
func TestSeat_ASignInEndsTheWait(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) { c.limits.again = []time.Duration{time.Hour} })
	server := a.server()
	a.signedOut()
	a.killServer()
	a.waits(fleet.StatusUnknown, noSeatLost)
	next := a.addSeat("one@example.test")
	a.runs(server)
	if a.seat() != next {
		t.Errorf("it is on seat %s, want %s", a.seat(), next)
	}
}

// Every case has a free seat of the same account.
func TestSeat_TheLimitsOfAMove(t *testing.T) {
	r := newRig(t)
	cfg := r.config(quick())
	d := open(t, cfg)
	for range 3 {
		addAccount(t, r, d, "one@example.test")
	}
	start := d.seats.view()
	on, left, free := start.Seats[0].ID, start.Seats[1].ID, start.Seats[2].ID
	all := []string{on, left, free}
	for name, tc := range map[string]struct {
		lost, kept bool // what is so of its seat now
		// the seat it has left, if it has one: whether that was shown clear, and its sign-in lost
		leftKept, leftLost bool
		move               *lostMove
		want               string // "" is that it moves
	}{
		"a lost sign-in":                     {lost: true},
		"not shown clear":                    {kept: true},
		"both":                               {lost: true, kept: true},
		"lost, and it had its move":          {lost: true, move: &lostMove{From: left, Seats: all}, want: noSeatLostAgain},
		"lost, and its move was cut":         {lost: true, move: &lostMove{From: on, Seats: all}},
		"lost, and one was signed in since":  {lost: true, move: &lostMove{From: left, Seats: []string{on, left}}},
		"kept, and it had its move for lost": {kept: true, move: &lostMove{From: left, Seats: all}},
		"both, and it had its move for lost": {lost: true, kept: true, move: &lostMove{From: left, Seats: all}, want: noSeatLostAgain},
		"kept, and it had its move for that": {kept: true, leftKept: true, want: noSeatAgain},
		"lost, and it had its move for kept": {lost: true, leftKept: true},
		"both, and it had its move for kept": {lost: true, kept: true, leftKept: true, want: noSeatAgain},
		"kept, and it had one for both":      {kept: true, leftKept: true, leftLost: true, move: &lostMove{From: left, Seats: all}, want: noSeatAgain},
		"lost, and it had one for both":      {lost: true, leftKept: true, leftLost: true, move: &lostMove{From: left, Seats: all}, want: noSeatLostAgain},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSession("s", record{ID: "thread", LostMove: tc.move})
			boot, err := keeper.BootID()
			must(t, err)
			must(t, d.seats.update(func(doc *registerDoc) error {
				doc.Seats = slices.Clone(start.Seats)
				now, old := doc.seat(on), doc.seat(left)
				now.State, now.Holder, now.Tree = seatHeld, "s", treeClear
				if tc.kept {
					now.State, now.Tree, now.Boot = seatNotSettled, treeKept, boot
				}
				old.State, old.Holder = seatHeld, "another"
				if tc.leftKept {
					old.State, old.Holder, old.Left, old.Tree, old.Boot = seatNotSettled, "", "s", treeKept, boot
				}
				if tc.leftLost {
					old.State = seatSignInRequired
				}
				return nil
			}))
			to, none, err := d.another(s, seatOf(d, on), tc.lost)
			must(t, err)
			if tc.want == "" && to != free || tc.want != "" && (to != "" || none.why != tc.want) {
				t.Errorf("it gets %q, %v; want %q", to, none, tc.want)
			}
		})
	}
	must(t, d.seats.update(func(doc *registerDoc) error { doc.Seats = start.Seats; return nil }))
}

// ---- what takes long ---------------------------------------------------------------

// drip is a file that is read a little at a time and does not end before the test.
func drip(t *testing.T) *os.File {
	r, w, err := os.Pipe()
	must(t, err)
	var over atomic.Bool
	t.Cleanup(func() { over.Store(true) })
	go func() {
		defer w.Close()
		for !over.Load() {
			if _, err := w.Write([]byte("x")); err != nil {
				return // nobody reads it any more
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return r
}

// within fails when f takes long.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not end", what)
	}
}

// A start of the service brings back two at once. Two whose conversations take long to
// copy hold back the rest until they are closed, and no longer; nor the end of the service.
func TestResume_ALongCopyStopsWithItsSession(t *testing.T) {
	var long atomic.Pointer[[]string] // the seats
	var copying atomic.Int32
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) {
		c.openRollout = func(seat, rel string) (*os.File, error) {
			if p := long.Load(); p != nil && slices.Contains(*p, filepath.Base(seat)) {
				copying.Add(1)
				return drip(t), nil
			}
			return openRollout(seat, rel)
		}
	})
	all := []fleet.Session{a.s}
	for range 2 {
		a.addSeat("one@example.test")
		all = append(all, mustCreate(t, a.d, in(t.TempDir())))
	}
	a.down()
	for _, s := range all {
		a.s = s
		a.killServer()
		a.ended()
	}
	var seats []string
	for _, s := range all {
		seats = append(seats, a.d.find(s.ID).record().Seat)
	}
	long.Store(&seats) // the first two that come are the long ones, whichever they are
	a.up()
	eventually(t, "two are being copied", func() bool { return copying.Load() == 2 })
	within(t, "the end of the service", a.down)

	copying.Store(0)
	a.up()
	eventually(t, "two are being copied again", func() bool { return copying.Load() == 2 })
	var rest []fleet.Session
	for _, s := range all {
		held := a.d.find(s.ID)
		held.mu.Lock()
		busy := held.cancel != nil
		held.mu.Unlock()
		if !busy {
			rest = append(rest, s)
		}
	}
	if len(rest) != 1 {
		t.Fatalf("%d sessions wait, so the case is not made", len(rest))
	}
	long.Store(nil)
	for _, s := range all {
		if s.ID != rest[0].ID {
			within(t, "the close of a session that is being copied", func() { mustClose(t, a.d, s) })
		}
	}
	a.s = rest[0]
	a.reads(fleet.StatusIdle)
}

func fill(t *testing.T, dir string, n int) {
	t.Helper()
	must(t, os.MkdirAll(dir, 0o700))
	for i := range n {
		must(t, os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), nil, 0o600))
	}
}

func TestClose_StopsTheEmptyingOfAResume(t *testing.T) {
	var hook atomic.Pointer[func(string)]
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) {
		c.remove = func(path string) error {
			if f := hook.Load(); f != nil {
				(*f)(path)
			}
			return os.RemoveAll(path)
		}
	})
	dir := filepath.Join(a.seatDir(), homeName, "many")
	fill(t, dir, 50)
	s, d, closed := a.held(), a.d, make(chan error, 1)
	after := 0 // removed by the resume once the close had begun
	f := func(path string) {
		if filepath.Dir(path) != dir {
			return
		}
		s.mu.Lock()
		first, gone := s.closes == 0, s.gone
		s.mu.Unlock()
		if gone {
			return // the close's own
		}
		if after++; !first {
			return
		}
		go func() { _, err := d.Close(t.Context(), fleet.Request{}, a.s.SessionRef); closed <- err }()
		for waiting := false; !waiting; time.Sleep(time.Millisecond) {
			s.mu.Lock()
			waiting = s.closes > 0
			s.mu.Unlock()
		}
	}
	hook.Store(&f)
	a.killServer()
	must(t, <-closed)
	if after != 1 {
		t.Errorf("the resume removed %d things, and the close came at the first", after)
	}
	a.r.nothingLeft(d, "the close")
}

// A close that empties a seat with very much in it does not hold up the end of the service.
func TestClose_ALongEmptyingEndsWithTheService(t *testing.T) {
	var slow atomic.Bool
	removed := make(chan string, 1000)
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) {
		c.remove = func(path string) error {
			if slow.Load() && strings.Contains(path, "/many/") {
				removed <- path
				time.Sleep(50 * time.Millisecond)
			}
			return os.RemoveAll(path)
		}
	})
	seat := a.seat()
	fill(t, filepath.Join(a.seatDir(), homeName, "many"), 400) // 20 s
	slow.Store(true)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_, _ = a.d.Close(t.Context(), fleet.Request{}, a.s.SessionRef)
	}()
	<-removed
	within(t, "the end of the service", a.down)
	within(t, "the close", func() { <-closed })
	if got := seatOf(a.d, seat); got.State != seatNotSettled {
		t.Errorf("a seat that is emptied in part is %+v", got)
	}
	slow.Store(false)
	a.up()
	eventually(t, "the seat is free", func() bool { return seatOf(a.d, seat).State == seatFree })
	a.r.nothingLeft(a.d, "the next start")
}

// The start of the service does not wait until the seats that were left are empty, and its
// end does not either.
func TestRestart_ASeatThatWasLeftIsEmptiedInTheBackground(t *testing.T) {
	var slow, stopped atomic.Bool
	removed := make(chan string, 1000)
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) {
		c.remove = func(path string) error {
			if slow.Load() && strings.Contains(path, "/many/of/them/") {
				if stopped.Load() {
					t.Errorf("%s was removed after the service had stopped", filepath.Base(path))
				}
				removed <- path
				time.Sleep(50 * time.Millisecond)
			}
			return os.RemoveAll(path)
		}
	})
	// As a session leaves it that is gone, on a seat that was shown clear.
	seat, key := a.seat(), a.held().key
	mustClose(t, a.d, a.s)
	dir := filepath.Join(a.d.seats.seatDir(seat), homeName, "many", "of", "them")
	fill(t, dir, 400) // 20 s
	a.down()
	must(t, a.d.seats.update(func(doc *registerDoc) error {
		s := doc.seat(seat)
		s.State, s.Holder, s.Left, s.Tree, s.Boot, s.Label = seatNotSettled, "", key, treeClear, "another", ""
		return nil
	}))
	slow.Store(true)
	began := time.Now()
	a.up()
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the start took %s", took)
	}
	<-removed
	if got := seatOf(a.d, seat); got.State != seatNotSettled {
		t.Errorf("while it is emptied the seat is %+v", got)
	}
	within(t, "the end of the service", a.down)
	stopped.Store(true)
	if got := seatOf(a.d, seat); got.State != seatNotSettled || got.Left != key {
		t.Errorf("a seat that is emptied in part is %+v", got)
	}
	if strings.Contains(a.r.logged(), "could not be emptied") {
		t.Errorf("the log says that it failed:\n%s", a.r.logged())
	}
	stopped.Store(false)
	slow.Store(false)
	a.up()
	eventually(t, "the seat is free", func() bool { return seatOf(a.d, seat).State == seatFree })
	mustClose(t, a.d, mustCreate(t, a.d, in(t.TempDir())))
}

// leftRig is a driver with n seats, and a hook that is called once, when something in the
// seat it is set for is removed.
func leftRig(t *testing.T, n int) (d *Driver, ids []string, during func(id string, f func())) {
	t.Helper()
	r := newRig(t)
	cfg := r.config(quick())
	var hook atomic.Pointer[func(string)]
	cfg.remove = func(path string) error {
		if f := hook.Load(); f != nil {
			(*f)(path)
		}
		return os.RemoveAll(path)
	}
	d = open(t, cfg)
	for range n {
		addAccount(t, r, d, "one@example.test")
	}
	for _, s := range d.seats.view().Seats {
		ids = append(ids, s.ID)
	}
	return d, ids, func(id string, f func()) {
		t.Helper()
		fill(t, filepath.Join(d.seats.seatDir(id), homeName, "some"), 3)
		var once atomic.Bool
		g := func(path string) {
			if strings.HasPrefix(path, d.seats.seatDir(id)) && once.CompareAndSwap(false, true) {
				f()
			}
		}
		hook.Store(&g)
		t.Cleanup(func() {
			if !once.Load() {
				t.Error("nothing of the seat was removed, so the case is not made")
			}
		})
	}
}

// setSeat writes a seat's row: change gets the one there is.
func setSeat(t *testing.T, d *Driver, id string, change func(*seatRecord)) {
	t.Helper()
	must(t, d.seats.update(func(doc *registerDoc) error { change(doc.seat(id)); return nil }))
}

// The start of the service lists the seats that were left, and empties one after the other.
// What becomes of a later one meanwhile counts, and not what the list says.
func TestRestart_ASeatThatIsLeftAgainIsNotFreed(t *testing.T) {
	for name, tc := range map[string]struct {
		holder string // who uses the seat meanwhile, and leaves it
		tree   seatTree
	}{
		"by the same session, kept":  {"s", treeKept},
		"by the same session, clear": {"s", treeClear},
		"by a new session, kept":     {"new", treeKept},
		"by a new session, clear":    {"new", treeClear},
	} {
		t.Run(name, func(t *testing.T) {
			d, ids, during := leftRig(t, 3)
			first, second, spare := ids[0], ids[1], ids[2]
			for id, key := range map[string]string{first: "gone", second: "s"} {
				setSeat(t, d, id, func(s *seatRecord) {
					s.State, s.Left, s.Tree, s.Boot = seatNotSettled, key, treeKept, "another"
				})
			}
			settle, err := d.seats.settleAtStart(map[string]bool{"s": true})
			must(t, err)
			var left seatRecord
			during(first, func() {
				d.seats.settleLeft(t.Context(), "s")
				got, err := d.seats.take(tc.holder, "")
				if err != nil || got.ID != second {
					t.Errorf("it took %+v, %v; the case needs seat %s", got, err, second)
					return
				}
				for _, err := range []error{
					d.seats.markStarted(second, tc.holder, ""),
					d.seats.mark(second, tc.holder, tc.tree),
					d.seats.move(tc.holder, second, spare, false),
				} {
					if err != nil {
						t.Error(err)
					}
				}
				left = seatOf(d, second)
			})
			settle(t.Context())
			if got := seatOf(d, first); got.State != seatFree {
				t.Errorf("the seat that was emptied is %+v", got)
			}
			if got := seatOf(d, second); got != left || got.Left != tc.holder {
				t.Errorf("the seat that was left again is %+v, and was %+v", got, left)
			}
		})
	}
}

// What is found out about a seat while it is emptied counts. The row stays then, and a later
// pass judges it again.
func TestSettle_ASeatWhoseRowChangesMeanwhileIsNotFreed(t *testing.T) {
	boot, err := keeper.BootID()
	must(t, err)
	for name, change := range map[string]func(*testing.T, *Driver, string){
		"kept": func(t *testing.T, d *Driver, _ string) {
			if err := d.seats.keepLeft("s"); err != nil {
				t.Error(err)
			}
		},
		"left by another": func(t *testing.T, d *Driver, id string) {
			setSeat(t, d, id, func(s *seatRecord) { s.Left = "another" })
		},
		"another state": func(t *testing.T, d *Driver, id string) {
			setSeat(t, d, id, func(s *seatRecord) { s.State = seatHeld })
		},
		"another boot": func(t *testing.T, d *Driver, id string) {
			setSeat(t, d, id, func(s *seatRecord) { s.Boot = "another" })
		},
		"another label": func(t *testing.T, d *Driver, id string) {
			setSeat(t, d, id, func(s *seatRecord) { s.Label = "label" })
		},
	} {
		for _, state := range []seatState{seatNotSettled, seatSignInRequired} {
			t.Run(name+", "+string(state), func(t *testing.T) {
				d, ids, during := leftRig(t, 1)
				id := ids[0]
				was := func(s *seatRecord) {
					s.State, s.Left, s.Tree, s.Boot, s.Label = state, "s", treeClear, boot, ""
				}
				setSeat(t, d, id, was)
				var changed seatRecord
				during(id, func() {
					change(t, d, id)
					changed = seatOf(d, id)
				})
				d.seats.settleLeft(t.Context(), "s")
				doc := d.seats.view()
				if got := doc.seat(id); got == nil || *got != changed {
					t.Fatalf("the seat is %+v, and was %+v", got, changed)
				}

				// The seat is not stuck: it is judged again.
				setSeat(t, d, id, was)
				d.seats.settleLeft(t.Context(), "s")
				settled(t, d, id, state)
			})
		}
	}
}

// settled fails unless a seat that was left in state is done with.
func settled(t *testing.T, d *Driver, id string, state seatState) {
	t.Helper()
	doc := d.seats.view()
	got := doc.seat(id)
	if state == seatSignInRequired {
		if _, err := os.Lstat(d.seats.seatDir(id)); got != nil || !os.IsNotExist(err) {
			t.Errorf("a seat without its sign-in is %+v, and its folder: %v", got, err)
		}
		return
	}
	if got == nil || got.State != seatFree || got.Left != "" || got.Tree != "" || got.Boot != "" {
		t.Errorf("the seat is %+v", got)
		return
	}
	if _, err := os.Lstat(filepath.Join(d.seats.seatDir(id), homeName, "some")); !os.IsNotExist(err) {
		t.Errorf("the free seat is not empty: %v", err)
	}
}

func TestSettle_ASeatThatWasLeft(t *testing.T) {
	boot, err := keeper.BootID()
	must(t, err)
	for name, tc := range map[string]struct {
		tree seatTree
		boot string
	}{
		"clear":                   {treeClear, boot},
		"kept in an earlier boot": {treeKept, "another"},
	} {
		for _, state := range []seatState{seatNotSettled, seatSignInRequired} {
			t.Run(name+", "+string(state), func(t *testing.T) {
				d, ids, during := leftRig(t, 1)
				setSeat(t, d, ids[0], func(s *seatRecord) {
					s.State, s.Left, s.Tree, s.Boot = state, "s", tc.tree, tc.boot
				})
				// What is found out about this boot says nothing of an earlier one.
				during(ids[0], func() {
					if tc.boot != boot {
						if err := d.seats.keepLeft("s"); err != nil {
							t.Error(err)
						}
					}
				})
				d.seats.settleLeft(t.Context(), "s")
				settled(t, d, ids[0], state)
			})
		}
	}
}

// ---- labels --------------------------------------------------------------------------

// Before a new server starts, the system is asked that nothing carries the label of the
// last one, also when that was shown before: a keeper that comes late carries it too. So
// a session keeps its label while it is on a seat, and gets a new one with a new seat.
func TestResume_TheLabelIsAskedAboutBeforeEachStart(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) { c.goos = "darwin" })
	old := a.seat()
	label := seatOf(a.d, old).Label
	if !strings.HasPrefix(label, "muster.session.") {
		t.Fatalf("the label is %q", label)
	}
	tries := func() int {
		s := a.held()
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tries
	}
	a.d.mu.Lock()
	a.d.fault = func(step string) error {
		if step == "folder given up" && a.seat() == old {
			if got := a.r.onDisk().seat(old); got.Label != label || got.Tree != treeStarted {
				t.Errorf("before a server starts the seat is %+v", got)
			}
		}
		return nil
	}
	a.d.mu.Unlock()
	// Several tries end after the answer is written down, and before a start.
	guard := a.cfg.Guard.Program
	must(t, os.Rename(guard, guard+".away"))
	server := a.server()
	a.killServer()
	eventually(t, "it was tried", func() bool { return tries() >= 3 })
	if got := seatOf(a.d, old); got.Tree != treeClear || got.Label != label || a.started() != 1 {
		t.Errorf("before the first start the seat is %+v, and %d servers were started", got, a.started())
	}
	must(t, os.Rename(guard+".away", guard))
	a.runs(server)
	if asked := a.r.asked(); len(asked) < tries() || slices.ContainsFunc(asked, func(l string) bool { return l != label }) {
		t.Errorf("in %d tries it was asked about %v", tries(), asked)
	}

	next := a.addSeat("one@example.test")
	server = a.server()
	a.keeperDies()
	a.runs(server)
	if got := seatOf(a.d, next); a.seat() != next || got.Label == label || !strings.HasPrefix(got.Label, "muster.session.") {
		t.Errorf("it is on seat %s, and the new one is %+v", a.seat(), got)
	}
	if got := seatOf(a.d, old); got.Label != label || got.Tree != treeKept || got.Left == "" {
		t.Errorf("the old seat is %+v", got)
	}
	a.guarded()
	// Asked again at the next start, the system shows it.
	a.r.cannotTell.Store(false)
	a.down()
	a.up()
	eventually(t, "the old seat is free", func() bool { return seatOf(a.d, old).State == seatFree })
	if got := seatOf(a.d, old); got.Label != "" || got.Left != "" {
		t.Errorf("the free seat is %+v", got)
	}
	a.reads(fleet.StatusIdle)
}

// Where the system shows that nothing of a session runs, a killed keeper costs no seat,
// and what was not shown is looked at again by itself.
func TestResume_ASeatThatIsShownClearLater(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) { c.goos = "darwin" })
	seat, server := a.seat(), a.server()
	a.keeperDies()
	a.waits(fleet.StatusUnknown, noSeatYet)
	if got := seatOf(a.d, seat); got.State != seatNotSettled || got.Tree != treeKept || a.started() != 1 {
		t.Errorf("the seat is %+v, and %d servers were started", got, a.started())
	}
	a.r.cannotTell.Store(false)
	a.runs(server)
	if got := seatOf(a.d, seat); a.seat() != seat || got.State != seatHeld {
		t.Errorf("it is on seat %s, which is %+v", a.seat(), got)
	}
	mustClose(t, a.d, a.s)
	a.r.nothingLeft(a.d, "the close")
}

// ---- what a conversation's file says ----------------------------------------------------

// Codex goes on with what the file says wherever a resume does not name a setting, and a
// tool of the session can write there.
func TestResume_TheConversationChoosesNoSetting(t *testing.T) {
	a := turnRig(t)
	a.sent("one", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	rollout := filepath.Join(a.seatDir(), a.held().record().Start.Rollout)
	server := a.server()
	said, err := os.ReadFile(rollout)
	must(t, err)
	was := lastSettings(said)
	if was == nil {
		t.Fatal("the conversation's file says no settings")
	}
	// change is a line of settings as a tool can write one.
	change := func(change func(*standInSettings)) {
		t.Helper()
		to := *was
		change(&to)
		tool(t, a.cwd, "cat >> "+rollout+" <<'end'\n"+settingsLine(string(a.s.ID), to)+"\nend")
	}
	change(func(s *standInSettings) { s.Reviewer = "auto_review" })
	a.killServer()
	a.runs(server)
	resumed, err := os.ReadFile(filepath.Join(a.cwd, threadFile))
	must(t, err)
	for _, want := range []string{`"threadId"`, `"approvalsReviewer":"user"`, `"modelProvider":"openai"`} {
		if !strings.Contains(string(resumed), want) {
			t.Errorf("the resume does not name %s: %s", want, resumed)
		}
	}
	a.guarded()
	// A server that does as the file says all the same is refused.
	server = a.server()
	a.r.script(script{ReviewerSays: "auto_review"})
	a.killServer()
	a.waits(fleet.StatusUnknown, "other approval or sandbox settings")
	a.r.script(script{})
	a.runs(server)
	// A conversation of another provider is not taken up.
	change(func(s *standInSettings) { s.Provider = "another" })
	a.killServer()
	a.waits(fleet.StatusUnknown, "refused while its conversation was taken up again")
}
