//go:build linux || darwin

package codex

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The read of the models with no session (muster #998).

var standInModels = []string{"gpt-6-luna", "gpt-6-sol"}

// signedInWithNoList leaves a state directory with one signed-in home, no session ever and
// no list: the sign-in's own read is refused.
func signedInWithNoList(t *testing.T, r *rig) {
	t.Helper()
	r.script(script{NoModels: true})
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")
	if got := d.Models(); got.Source != fleet.ModelsNone {
		t.Fatalf("a refused read left %+v", got)
	}
	must(t, d.Shutdown())
	r.script(script{})
}

// seatIsFree is one home, nobody's, holding its sign-in and no more.
func seatIsFree(t *testing.T, d *Driver) {
	t.Helper()
	doc := d.seats.view()
	if len(doc.Seats) != 1 || doc.Seats[0].State != seatFree || doc.Seats[0].Holder != "" || doc.Seats[0].Tree != "" {
		t.Errorf("the homes are %+v", doc.Seats)
		return
	}
	codex, err := os.ReadDir(filepath.Join(d.seats.seatDir(doc.Seats[0].ID), codexName))
	must(t, err)
	if len(codex) != 1 || codex[0].Name() != signInName {
		t.Errorf("the home was not emptied: %v", codex)
	}
}

func readByThisRun(d *Driver) bool {
	got := d.Models()
	return got.Source == fleet.ModelsFromRuntime && !got.Stored && slices.Equal(got.IDs, standInModels)
}

func TestModels_ReadAfterAStartWithNoSessionEver(t *testing.T) {
	r := newRig(t)
	signedInWithNoList(t, r)
	before := len(r.starts())
	d := r.driver(quick())
	eventually(t, "the list was read", func() bool { return readByThisRun(d) && idle(d) })
	if got := len(r.starts()) - before; got != 1 {
		t.Errorf("%d servers were started for it", got)
	}
	seatIsFree(t, d)
	noServersLeft(t, r)
	// No thread and no turn: the stand-in writes each such line down.
	if _, err := os.Stat(filepath.Join(r.pkg, linesFile)); !os.IsNotExist(err) {
		t.Errorf("the read started a thread or a turn: %v", err)
	}
}

func TestModels_ReadOnTheServerOfTheFirstSignIn(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	if got := d.Models(); got.Source != fleet.ModelsNone {
		t.Fatalf("with no account the models are %+v", got)
	}
	addAccount(t, r, d, "one@example.test")
	if !readByThisRun(d) {
		t.Errorf("after the sign-in the models are %+v", d.Models())
	}
	if got := len(r.starts()); got != 1 {
		t.Errorf("%d servers were started", got)
	}
	seatIsFree(t, d)
	noServersLeft(t, r)
}

func TestModels_AFailedReadKeepsTheStoredListAndIsSaidOnce(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")
	must(t, d.Shutdown())
	r.script(script{NoModels: true})

	d = r.driver(quick())
	said := func() int { return strings.Count(r.logged(), "the list of models could not be read") }
	eventually(t, "the failed read was said", func() bool { return said() > 0 && idle(d) })
	before := len(r.starts())
	// What would start an owed read does not start a failed one again.
	d.keepSeats()()
	eventually(t, "nothing reads", func() bool { return idle(d) })
	if got := d.Models(); got.Source != fleet.ModelsFromRuntime || !got.Stored || !slices.Equal(got.IDs, standInModels) {
		t.Errorf("the models are %+v", got)
	}
	if said() != 1 || len(r.starts()) != before {
		t.Errorf("said %d times, %d servers more:\n%s", said(), len(r.starts())-before, r.logged())
	}
	if strings.Contains(r.logged(), "models.example.test") {
		t.Errorf("the log repeats what the server said:\n%s", r.logged())
	}
	seatIsFree(t, d)
	noServersLeft(t, r)
}

func TestModels_WithEveryHomeTakenTheReadWaitsForOne(t *testing.T) {
	r := newRig(t)
	signedInWithNoList(t, r)
	d := r.driver(quick())
	eventually(t, "the start's read ended", func() bool { return readByThisRun(d) && idle(d) })
	seat, err := d.seats.take("a-holder", "") // not a name of this driver's: the next start leaves it
	must(t, err)
	must(t, d.Shutdown())
	must(t, os.Remove(filepath.Join(r.state, folderName, modelsName+".json")))

	before := len(r.starts())
	d = r.driver(quick())
	if got := d.Models(); got.Source != fleet.ModelsNone || len(r.starts()) != before {
		t.Fatalf("with the one home taken the models are %+v, %d servers more", got, len(r.starts())-before)
	}
	if strings.Contains(r.logged(), "could not be read: codex: no signed-in home") {
		t.Errorf("no free home was said as a failed read:\n%s", r.logged())
	}
	must(t, d.seats.giveBack(seat.ID, "a-holder"))
	eventually(t, "the list was read", func() bool { return readByThisRun(d) && idle(d) })
	seatIsFree(t, d)
}

// readingNow starts a driver whose read of the models hangs, holding the one home. What is
// started afterwards answers again.
func readingNow(t *testing.T, r *rig, cfg Config) *Driver {
	t.Helper()
	before := len(r.starts())
	r.script(script{MuteAt: "model/list"})
	l := quick()
	l.models = time.Hour // only being ended ends it
	cfg.limits = &l
	d, err := New(cfg) // not open or r.driver, which wait for the read to end
	must(t, err)
	t.Cleanup(func() { _ = d.Shutdown() })
	eventually(t, "the read's server runs", func() bool { return len(r.starts()) > before })
	r.script(script{})
	return d
}

func TestModels_TheReadGivesWayToACreate(t *testing.T) {
	r, cfg := sessionRig(t)
	signedInWithNoList(t, r)
	d := readingNow(t, r, cfg)

	s := mustCreate(t, d, in(t.TempDir())) // the one home: refused no-free-seat if the read kept it
	if !readByThisRun(d) {
		t.Errorf("after the create the models are %+v", d.Models()) // the create read them
	}
	mustClose(t, d, s)
}

func TestModels_TheReadIsNoSessionOfTheAccount(t *testing.T) {
	r := newRig(t)
	signedInWithNoList(t, r)
	d := readingNow(t, r, r.config(quick()))

	got, err := d.Accounts(t.Context())
	must(t, err)
	if len(got) != 1 || *got[0].Sessions != 0 || *got[0].SeatsFree != 1 {
		t.Errorf("during the read the account is %+v", got)
	}
	removed, _, err := d.RemoveAccount(t.Context(), got[0].ID, driver.AccountRemoveRequest{NoDefault: true})
	must(t, err)
	if !removed.Removed || len(d.seats.view().Seats) != 0 {
		t.Errorf("the remove answered %+v", removed)
	}
	noServersLeft(t, r)
}

func TestModels_AServiceKilledDuringTheReadLeavesItsHomeUsable(t *testing.T) {
	r := newRig(t)
	signedInWithNoList(t, r)
	before := len(r.starts())
	r.script(script{MuteAt: "model/list"})

	self, err := os.Executable()
	must(t, err)
	service := exec.Command(self, serviceArg, r.pkg, r.state)
	service.Stderr = os.Stderr
	must(t, service.Start())
	t.Cleanup(func() { _ = service.Process.Kill(); _, _ = service.Process.Wait() })
	eventually(t, "the service's read runs", func() bool { return len(r.starts()) > before })
	must(t, service.Process.Kill())
	_, _ = service.Process.Wait()
	r.script(script{})

	d := r.driver(quick())
	eventually(t, "the list was read on the same home", func() bool { return readByThisRun(d) && idle(d) })
	seatIsFree(t, d)
}
