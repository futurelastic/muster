package accountfolder

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// muster #981: Sync writes each state file under the runtime's own lock of it.

func TestSyncIsNotWrittenBackOverByARuntimeSavingAtTheSameTime(t *testing.T) {
	e := newEnv(t)
	a := e.prepare("a")
	aState := filepath.Join(a, ".claude.json")
	e.write(aState, `{"hasSeenTasksHint":true}`)

	// A session of the default account is saving: it holds the lock and has
	// read the file as it is now.
	lock := e.state + ".lock"
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	read := e.read(e.state)

	done := make(chan SyncResult, 1)
	go func() {
		res, err := e.f.Sync()
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	time.Sleep(200 * time.Millisecond)
	e.write(e.state, read)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(e.state, later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	res := <-done
	if res.LostRace != 0 {
		t.Errorf("Sync = %+v, want no lost race", res)
	}
	if e.stateOf(e.state)["hasSeenTasksHint"] != true {
		t.Error("the answer was written back over")
	}
	for _, p := range []string{lock, aState + ".lock"} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s was left behind: %v", p, err)
		}
	}
}

func TestSyncLeavesAFileWhoseLockStaysHeld(t *testing.T) {
	e := newEnv(t)
	a := e.prepare("a")
	aState := filepath.Join(a, ".claude.json")
	e.write(aState, `{"hasSeenTasksHint":true}`)
	lock := e.state + ".lock"
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	before := e.read(e.state)

	res, err := e.f.Sync()
	if err != nil || res.LostRace != 1 {
		t.Fatalf("Sync = %+v, %v; want one lost race", res, err)
	}
	if e.read(e.state) != before {
		t.Errorf("written under another's lock: %s", e.read(e.state))
	}
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("another's lock was removed: %v", err)
	}
	// The account's file is not held, so it has the default's answers already.
	if e.stateOf(aState)["hasCompletedOnboarding"] != true {
		t.Error("the file nobody held was not written")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.Sync(); err != nil {
		t.Fatal(err)
	}
	if e.stateOf(e.state)["hasSeenTasksHint"] != true {
		t.Error("the next pass did not deliver the answer")
	}
}
