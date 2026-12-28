package trustseed

import (
	"errors"
	"io/fs"
	"os"
	"time"
)

// The runtime's own lock on its state file (muster #981).
//
// Read off runtime 2.1.358: every save makes the directory "<state file>.lock",
// reads the file inside it, writes a temporary file, renames it over the state
// file and removes the directory. The directory lies beside the path the runtime
// was given — beside a link, not beside what it leads to — and one older than
// about ten seconds is taken over. A write made under the same lock therefore
// cannot fall between a save's read and its write.
//
// This is behaviour read from one build, not a documented contract, so the
// changed-since-read check of WriteFileIfUnchanged stays as the second guard.

// RuntimeLockWait is how long one write waits for the runtime's lock. A save
// holds it for milliseconds.
const RuntimeLockWait = time.Second

// runtimeLockStale is the age at which the runtime takes a lock over, and so the
// age at which this service does.
const runtimeLockStale = 10 * time.Second

// ErrLockHeld is LockRuntimeState's answer when the lock stayed held for the
// whole wait.
var ErrLockHeld = errors.New("trustseed: the state file's lock stayed held")

// LockRuntimeState takes the runtime's lock of the state file at path, spelled
// as the runtime is given it, and returns the function that releases it. It
// waits at most wait. Hold it only around one read and the write that follows: a
// save that cannot have the lock is delayed, and in the end fails.
func LockRuntimeState(path string, wait time.Duration) (release func(), err error) {
	dir := path + ".lock"
	deadline := time.Now().Add(wait)
	pause := 5 * time.Millisecond
	for {
		err := os.Mkdir(dir, 0o777)
		if err == nil {
			return releaser(dir), nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		// Only an empty directory, which is what a lock is, can be removed.
		if info, err := os.Lstat(dir); err == nil && info.IsDir() && time.Since(info.ModTime()) > runtimeLockStale {
			if os.Remove(dir) == nil {
				continue
			}
		}
		if !time.Now().Before(deadline) {
			return nil, ErrLockHeld
		}
		time.Sleep(pause)
		pause = min(2*pause, 50*time.Millisecond)
	}
}

// releaser removes the lock just made, unless it is no longer that one: a holder
// that stalled past the stale age may find another's in its place.
func releaser(dir string) func() {
	made, err := os.Lstat(dir)
	return func() {
		if err == nil {
			now, err := os.Lstat(dir)
			if err != nil || !os.SameFile(made, now) || !made.ModTime().Equal(now.ModTime()) {
				return
			}
		}
		_ = os.Remove(dir)
	}
}
