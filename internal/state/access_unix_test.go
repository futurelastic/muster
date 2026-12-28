//go:build unix

package state

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// closedState is a state directory a service once held, its owner bits then taken
// away: the directory at dirMode, the lock file in it at lockMode.
func closedState(t *testing.T, dirMode, lockMode fs.FileMode) (dir, lock string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "state")
	l, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	lock = filepath.Join(dir, lockName)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700); _ = os.Chmod(lock, 0o600) })
	chmod(t, lock, lockMode)
	chmod(t, dir, dirMode)
	return dir, lock
}

func chmod(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// modeOf is the permission and special bits, read through a directory that is
// opened up for the look and closed again.
func modeOf(t *testing.T, path string) fs.FileMode {
	t.Helper()
	if fi, err := os.Lstat(filepath.Dir(path)); err == nil && fi.Mode().Perm()&0o100 == 0 {
		chmod(t, filepath.Dir(path), 0o700)
		defer chmod(t, filepath.Dir(path), fi.Mode().Perm())
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode() & (fs.ModePerm | fs.ModeSetgid | fs.ModeSticky)
}

func TestRepairAccessLetsAClosedDirectoryBeTakenAgain(t *testing.T) {
	dir, lock := closedState(t, 0, 0)
	if os.Geteuid() != 0 {
		if l, err := Acquire(dir); err == nil {
			_ = l.Release()
			t.Fatal("test setup: a closed directory was taken without a repair")
		}
	}

	done, err := RepairAccess(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []ModeRepair{{Path: dir, From: 0, To: 0o700}, {Path: lock, From: 0, To: 0o600}}
	if len(done) != 2 || done[0] != want[0] || done[1] != want[1] {
		t.Fatalf("RepairAccess = %+v, want %+v", done, want)
	}
	l, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire after the repair: %v", err)
	}
	_ = l.Release()

	if again, err := RepairAccess(dir); err != nil || len(again) != 0 {
		t.Errorf("a second repair = %+v, %v; want nothing left to do", again, err)
	}
}

func TestRepairAccessLockFileAlone(t *testing.T) {
	dir, lock := closedState(t, 0o700, 0o400)
	done, err := RepairAccess(dir)
	if err != nil || len(done) != 1 || done[0] != (ModeRepair{Path: lock, From: 0o400, To: 0o600}) {
		t.Fatalf("RepairAccess = %+v, %v; want the lock file alone", done, err)
	}
	if got := modeOf(t, dir); got != 0o700 {
		t.Errorf("the directory is now %#o, want it untouched", got)
	}
}

// Group and other bits, and the special bits, are not this service's to say.
func TestRepairAccessKeepsTheOtherBits(t *testing.T) {
	dir, _ := closedState(t, 0o055|fs.ModeSetgid, 0o044)
	if _, err := RepairAccess(dir); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, dir); got != 0o755|fs.ModeSetgid {
		t.Errorf("directory mode = %v, want setgid and 0755", got)
	}
	if got := modeOf(t, filepath.Join(dir, lockName)); got != 0o644 {
		t.Errorf("lock file mode = %#o, want 0644", got)
	}
}

func TestRepairAccessLeavesAWholeDirectoryAlone(t *testing.T) {
	// Looser than owner-only is doctor's to report, and not this repair's to change.
	dir, lock := closedState(t, 0o755, 0o600)
	if lost := LostAccess(dir); len(lost) != 0 {
		t.Errorf("LostAccess = %+v", lost)
	}
	if done, err := RepairAccess(dir); err != nil || len(done) != 0 {
		t.Fatalf("RepairAccess = %+v, %v", done, err)
	}
	if d, l := modeOf(t, dir), modeOf(t, lock); d != 0o755 || l != 0o600 {
		t.Errorf("modes are %#o and %#o, want them as they were", d, l)
	}
	for _, dir := range []string{"", filepath.Join(t.TempDir(), "not-there")} {
		if done, err := RepairAccess(dir); err != nil || len(done) != 0 {
			t.Errorf("RepairAccess(%q) = %+v, %v", dir, done, err)
		}
	}
}

func TestLostAccessChangesNothing(t *testing.T) {
	dir, _ := closedState(t, 0o500, 0o200)
	lost := LostAccess(dir)
	if len(lost) != 2 || lost[0].From != 0o500 || lost[0].To != 0o700 || lost[1].From != 0o200 || lost[1].To != 0o600 {
		t.Fatalf("LostAccess = %+v", lost)
	}
	if d, l := modeOf(t, dir), modeOf(t, filepath.Join(dir, lockName)); d != 0o500 || l != 0o200 {
		t.Errorf("modes are %#o and %#o: asking changed them", d, l)
	}
}

// A link is never repaired through, however it is written.
func TestRepairAccessNeverGoesThroughALink(t *testing.T) {
	target, _ := closedState(t, 0, 0)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, link + "/", link + "/.", link + "//./"} {
		if done, err := RepairAccess(path); err != nil || len(done) != 0 {
			t.Errorf("RepairAccess(%q) = %+v, %v; want nothing", path, done, err)
		}
	}
	if got := modeOf(t, target); got != 0 {
		t.Errorf("what the link points at is now %#o", got)
	}

	// And a lock file that is a link: what it points at keeps its mode.
	dir, lock := closedState(t, 0o700, 0o600)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(elsewhere, nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, lock); err != nil {
		t.Fatal(err)
	}
	if done, err := RepairAccess(dir); err != nil || len(done) != 0 {
		t.Errorf("RepairAccess with a linked lock file = %+v, %v", done, err)
	}
	if got := modeOf(t, elsewhere); got != 0o400 {
		t.Errorf("what the lock link points at is now %#o", got)
	}
}

func TestRepairAccessLeavesAnotherUsersDirectory(t *testing.T) {
	dir, _ := closedState(t, 0, 0)
	was := euid
	euid = func() int { return was() + 1 }
	t.Cleanup(func() { euid = was })
	if done, err := RepairAccess(dir); err != nil || len(done) != 0 {
		t.Fatalf("RepairAccess = %+v, %v; want nothing for another user's directory", done, err)
	}
	if got := modeOf(t, dir); got != 0 {
		t.Errorf("another user's directory is now %#o", got)
	}
}
