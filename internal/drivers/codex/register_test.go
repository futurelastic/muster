//go:build !windows

package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// seatsHeld is the seat each holder has, by the register.
func seatsHeld(d *Driver) map[string]string {
	out := map[string]string{}
	for _, s := range d.seats.view().Seats {
		if s.Holder != "" {
			out[s.Holder] = s.ID
		}
	}
	return out
}

func seatOf(d *Driver, id string) seatRecord {
	doc := d.seats.view()
	return *doc.seat(id)
}

func TestTake_NeverHandsOneSeatToTwo(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	for range 3 {
		addAccount(t, r, d, "one@example.test")
	}
	other := addAccount(t, r, d, "two@example.test")

	var mu sync.Mutex
	got := map[string]string{}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			holder := fmt.Sprintf("session-%d", i)
			s, err := d.seats.take(holder, "")
			if err != nil {
				if kind, reason, retry := kindOf(err); kind != fleet.ErrorConflict || reason != fleet.ReasonNoFreeSeat || !retry || !strings.Contains(err.Error(), "3") {
					t.Errorf("refused with %v", err)
				}
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if first, taken := got[s.ID]; taken {
				t.Errorf("seat handed to %s and %s", first, holder)
			}
			if s.Account == other {
				t.Error("a seat of another account was taken")
			}
			got[s.ID] = holder
		}()
	}
	wg.Wait()
	if len(got) != 3 {
		t.Fatalf("%d seats handed out, want 3", len(got))
	}

	// Across a restart they are still out, and to the same holders.
	before := seatsHeld(d)
	must(t, d.Shutdown())
	d = r.driver(quick())
	if after := seatsHeld(d); len(after) != 3 || fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("held before the restart %v, after %v", before, after)
	}
	if _, err := d.seats.take("late", ""); err == nil {
		t.Error("a held seat was handed out after a restart")
	}
	// One given back is the next one taken; the wrong holder gives back nothing.
	for id, holder := range got {
		if err := d.seats.giveBack(id, "somebody-else"); err == nil {
			t.Error("a seat was given back by a session that does not hold it")
		}
		must(t, d.seats.giveBack(id, holder))
		s, err := d.seats.take("late", "")
		must(t, err)
		if s.ID != id {
			t.Errorf("took %s, freed %s", s.ID, id)
		}
		if _, err := d.seats.take("late", ""); err == nil {
			t.Error("one session took two seats")
		}
		break
	}
}

func TestTake_NoneSignedIn(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	need := func(why string) {
		t.Helper()
		_, err := d.seats.take("s", "")
		if kind, reason, retry := kindOf(err); kind != fleet.ErrorConflict || reason != fleet.ReasonSignInRequired || retry {
			t.Errorf("%s: %v", why, err)
		}
	}
	need("no account")

	one := addAccount(t, r, d, "one@example.test")
	two := addAccount(t, r, d, "two@example.test")
	id := d.seats.view().Seats[0].ID
	must(t, os.Remove(filepath.Join(d.seats.seatDir(id), codexName, signInName)))
	need("the default account's sign-in is gone, and the other account's is there")
	if s := seatOf(d, id); s.State != seatSignInRequired {
		t.Errorf("the seat is %s", s.State)
	}
	for _, a := range accounts(t, d) {
		if want := map[string]fleet.AccountState{one: fleet.AccountSignInRequired, two: fleet.AccountOK}[a.ID]; a.State != want {
			t.Errorf("account reads %s, want %s", a.State, want)
		}
	}
	// Signed in again, by one more seat.
	addAccount(t, r, d, "one@example.test")
	if _, err := d.seats.take("s", ""); err != nil {
		t.Error(err)
	}
}

func accounts(t *testing.T, d *Driver) []fleet.RuntimeAccount {
	t.Helper()
	out, err := d.Accounts(t.Context())
	must(t, err)
	return out
}

func TestGiveBack_EmptiesAndFollowsNoLink(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")
	s, err := d.seats.take("s", "")
	must(t, err)
	dir := d.seats.seatDir(s.ID)

	outside := t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o600))
	for _, link := range []string{"home/out", "codex/out", "tmp/out", "out"} {
		must(t, os.Symlink(outside, filepath.Join(dir, link)))
	}
	must(t, os.MkdirAll(filepath.Join(dir, "home/a/b"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "codex/state.sqlite"), []byte("x"), 0o600))
	must(t, os.Remove(filepath.Join(dir, "tmp/out")))
	must(t, os.Remove(filepath.Join(dir, tmpName)))
	must(t, os.Symlink(outside, filepath.Join(dir, tmpName))) // a folder replaced by a link

	must(t, d.seats.giveBack(s.ID, "s"))
	for folder, want := range map[string][]string{".": {codexName, homeName, tmpName}, homeName: nil, tmpName: nil, codexName: {signInName}} {
		entries, err := os.ReadDir(filepath.Join(dir, folder))
		must(t, err)
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s holds %v, want %v", folder, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Error("a file outside the seat was removed")
	}
	if got := seatOf(d, s.ID); got.State != seatFree || got.Holder != "" {
		t.Errorf("the seat is %+v", got)
	}
}

func TestGiveBack_OneThatCannotBeEmptiedIsNotUsedAgain(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")
	s, err := d.seats.take("s", "")
	must(t, err)
	dir := d.seats.seatDir(s.ID)
	must(t, os.Rename(dir, dir+".away")) // no folder to empty

	if err := d.seats.giveBack(s.ID, "s"); err == nil {
		t.Fatal("a seat that was not emptied was given back")
	}
	if strings.Contains(r.logged(), r.state) || !strings.Contains(r.logged(), s.ID) {
		t.Errorf("logged: %s", r.logged())
	}
	if _, err := d.seats.take("next", ""); err == nil {
		t.Fatal("it was handed to the next session")
	}
	rep, err := InspectSeats(r.state)
	must(t, err)
	if !slices.Equal(rep.NotSettled, []string{s.ID}) {
		t.Errorf("the doctor names %v", rep.NotSettled)
	}
	must(t, os.Rename(dir+".away", dir))
	must(t, d.seats.giveBack(s.ID, "s"))
	if _, err := d.seats.take("next", ""); err != nil {
		t.Error(err)
	}
}

func TestGiveBack_ASessionThatRemovedItsSignIn(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")
	s, err := d.seats.take("s", "")
	must(t, err)
	file := filepath.Join(d.seats.seatDir(s.ID), codexName, signInName)
	must(t, os.Remove(file))
	must(t, os.Symlink("/etc/hostname", file))
	must(t, d.seats.giveBack(s.ID, "s"))
	if got := seatOf(d, s.ID); got.State != seatSignInRequired {
		t.Errorf("the seat is %s", got.State)
	}
}

func TestStart_RemovesOnlyFoldersNobodyKnows(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")
	known := d.seats.view().Seats[0].ID
	must(t, d.Shutdown())

	// What a service killed during a sign-in leaves, and two things it never made.
	seats := filepath.Join(r.state, folderName, seatsName)
	abandoned := filepath.Join(seats, newSeatID())
	must(t, makeSeat(abandoned))
	must(t, os.WriteFile(filepath.Join(abandoned, codexName, signInName), []byte("x"), 0o600))
	must(t, os.Mkdir(filepath.Join(seats, "notes"), 0o700))
	if rep, err := InspectSeats(r.state); err != nil || rep.Unknown != 1 || rep.Free != 1 {
		t.Errorf("the doctor says %+v, %v", rep, err)
	}

	d = r.driver(quick())
	got := r.folders()
	slices.Sort(got)
	want := []string{known, "notes"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("folders are %v, want %v", got, want)
	}
	if a := accounts(t, d); len(a) != 1 || *a[0].SeatsFree != 1 {
		t.Errorf("accounts: %+v", a)
	}

	// A folder a person removed takes its seat, and an account with none, with it.
	must(t, d.Shutdown())
	must(t, os.RemoveAll(filepath.Join(seats, known)))
	d = r.driver(quick())
	if doc := d.seats.view(); len(doc.Seats)+len(doc.Accounts) != 0 {
		t.Errorf("still registered: %+v", doc)
	}
}

func TestStart_ARegisterItCannotReadStopsItAndRemovesNothing(t *testing.T) {
	for name, break_ := range map[string]func(string) error{
		"lost":    os.Remove,
		"damaged": func(p string) error { return os.WriteFile(p, []byte(`{"version":1,`), 0o600) },
		"newer":   func(p string) error { return os.WriteFile(p, []byte(`{"version":2,"salt":"x"}`), 0o600) },
		"seat of no account": func(p string) error {
			return os.WriteFile(p, []byte(`{"version":1,"salt":"x","seats":[{"id":"`+newSeatID()+`","account":"a","state":"free"}]}`), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			d := r.driver(quick())
			addAccount(t, r, d, "one@example.test")
			must(t, d.Shutdown())
			must(t, break_(filepath.Join(r.state, folderName, registerName+".json")))
			_, err := New(r.config(quick()))
			if err == nil {
				t.Fatal("the driver started")
			}
			if len(r.folders()) != 1 {
				t.Error("a signed-in home was removed")
			}
			if rep, err := InspectSeats(r.state); err == nil && !rep.RegisterLost {
				t.Error("the doctor says nothing")
			}
		})
	}
}

// muster #921: a named account with no home that works is refused as that account's,
// with a working default beside it.
func TestTake_ANamedAccountWithNoWorkingHome(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")
	two := addAccount(t, r, d, "two@example.test")
	must(t, d.seats.update(func(doc *registerDoc) error {
		for i := range doc.Seats {
			if doc.Seats[i].Account == two {
				doc.Seats[i].State = seatSignInRequired
			}
		}
		return nil
	}))
	_, err := d.seats.take("s", two)
	if kind, reason, retry := kindOf(err); kind != fleet.ErrorConflict || reason != fleet.ReasonSignInRequired || retry || !strings.Contains(err.Error(), "named account") {
		t.Errorf("the take answered %v", err)
	}
	for _, seat := range d.seats.view().Seats {
		if seat.Holder != "" {
			t.Errorf("a home was taken: %+v", seat)
		}
	}
}

func TestDefaultAccount_IsThePersonsChoice(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	one := addAccount(t, r, d, "one@example.test")
	two := addAccount(t, r, d, "two@example.test")
	def := func() string {
		for _, a := range accounts(t, d) {
			if a.Default {
				return a.ID
			}
		}
		return ""
	}
	if def() != one {
		t.Error("the first account signed in is not the default")
	}
	if _, err := d.SetDefaultAccount(t.Context(), "another"); err == nil {
		t.Error("an unknown account became the default")
	}
	digest, err := d.SetDefaultAccount(t.Context(), two)
	must(t, err)
	if digest != two || def() != two {
		t.Error("the default did not move")
	}
	must(t, d.Shutdown())
	d = r.driver(quick())
	if def() != two {
		t.Error("the default was lost at a restart")
	}
	if s, err := d.seats.take("s", ""); err != nil || s.Account != two {
		t.Errorf("took %+v, %v", s, err)
	}
	// The default gone and two left: nobody's guess.
	addAccount(t, r, d, "three@example.test")
	must(t, d.seats.update(func(doc *registerDoc) error {
		doc.Accounts = slices.DeleteFunc(doc.Accounts, func(a accountRecord) bool { return a.ID == two })
		doc.Seats = slices.DeleteFunc(doc.Seats, func(s seatRecord) bool { return s.Account == two })
		return nil
	}))
	if def() != "" {
		t.Error("a default was chosen among two")
	}
	if _, reason, _ := kindOf(func() error { _, err := d.seats.take("t", ""); return err }()); reason != fleet.ReasonSignInRequired {
		t.Errorf("a create without a default account is answered %q", reason)
	}
}
