package trustseed

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// muster #981: the runtime's lock on its state file, and what a create does when
// it cannot keep its seed.

// heldLock makes the lock directory a runtime would, last touched at.
func heldLock(t *testing.T, statePath string, at time.Time) string {
	t.Helper()
	lock := statePath + ".lock"
	if err := os.Mkdir(lock, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lock, at, at); err != nil {
		t.Fatal(err)
	}
	return lock
}

func wantOneGivenUpLine(t *testing.T, cl *capturedLog, folder string) {
	t.Helper()
	lines := cl.all()
	if len(lines) != 1 || !strings.Contains(lines[0], "could not keep the seed") || !strings.Contains(lines[0], folder) {
		t.Errorf("want one line saying the seed for %s was not kept, got %q", folder, lines)
	}
}

func TestSeedPathSaysSoWhenEveryWriteIsAbandoned(t *testing.T) {
	s, statePath, folder, cl := seedFixture(t)
	writes := 0
	s.afterRead = func() {
		writes++
		otherWrite(t, statePath, `{"projects":{}}`, time.Now().Add(time.Duration(writes)*time.Hour))
	}

	if err := s.SeedPath(folder); err != nil {
		t.Fatalf("a seed that could not be kept must not fail the create: %v", err)
	}
	if writes != seedAttempts {
		t.Errorf("writes = %d, want %d", writes, seedAttempts)
	}
	if got := s.Counters()[CounterLostRace]; got != seedAttempts {
		t.Errorf("lost_race = %d, want %d", got, seedAttempts)
	}
	wantOneGivenUpLine(t, cl, folder)
}

func TestSeedPathLeavesAHeldLockAloneAndSaysSo(t *testing.T) {
	s, statePath, folder, cl := seedFixture(t)
	s.lockWait = 20 * time.Millisecond
	lock := heldLock(t, statePath, time.Now())
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.SeedPath(folder); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(statePath); err != nil || string(after) != string(before) {
		t.Errorf("written under another's lock: %s, %v", after, err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("another's lock was removed: %v", err)
	}
	wantOneGivenUpLine(t, cl, folder)
}

func TestSeedPathTakesAStaleLockOver(t *testing.T) {
	s, statePath, folder, _ := seedFixture(t)
	lock := heldLock(t, statePath, time.Now().Add(-time.Minute))

	if err := s.SeedPath(folder); err != nil {
		t.Fatal(err)
	}
	wantAllThreeTrue(t, projectEntry(t, statePath, folder), "past a stale lock")
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Errorf("the lock was left behind: %v", err)
	}
}

// A folder seeded before has nothing to lose to a lock that stays held: the
// create must not say its seed was not kept.
func TestAHeldLockIsNoLossWhenThereIsNothingToAdd(t *testing.T) {
	s, statePath, folder, cl := seedFixture(t)
	if err := s.SeedPath(folder); err != nil {
		t.Fatal(err)
	}
	s.lockWait = 20 * time.Millisecond
	heldLock(t, statePath, time.Now())

	if err := s.SeedPath(folder); err != nil {
		t.Fatal(err)
	}
	if got := s.Counters()[CounterLostRace]; got != 0 {
		t.Errorf("lost_race = %d, want 0", got)
	}
	if lines := cl.all(); len(lines) != 1 {
		t.Errorf("want only the first seed's line, got %q", lines)
	}
}

func TestTheLockOfALinkedStateFileLiesBesideTheLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}
	dir := t.TempDir()
	target, link := filepath.Join(dir, "kept.json"), filepath.Join(dir, "state.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	release, err := LockRuntimeState(link, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(link + ".lock"); err != nil {
		t.Errorf("no lock beside the link: %v", err)
	}
	if _, err := LockRuntimeState(link, 20*time.Millisecond); !errors.Is(err, ErrLockHeld) {
		t.Errorf("a second taker got %v, want ErrLockHeld", err)
	}
	release()
	if _, err := os.Lstat(link + ".lock"); !os.IsNotExist(err) {
		t.Errorf("release left the lock: %v", err)
	}
}

func TestReleaseLeavesAnothersLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	release, err := LockRuntimeState(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// This holder stalled: another took the lock over and holds it now.
	if err := os.Remove(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	heldLock(t, path, time.Now().Add(-time.Second))
	release()
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Errorf("another's lock was removed: %v", err)
	}
}
