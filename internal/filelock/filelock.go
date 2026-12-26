// Package filelock takes a whole-file lock that the operating system owns and
// drops when the process ends, however it ends (muster #890).
//
// Two callers need exactly this: the state directory (muster #507), which may
// have one service owner, and the keeper directory, which may have one keeper.
// They used to carry a private copy each; one implementation means one answer
// per platform.
//
// The lock is the operating system's, not the file's: a stale file proves
// nothing, and nothing a crash leaves behind needs cleaning up. It is taken on
// an open file description, so a process the holder starts does not keep the
// lock behind it — Go opens files close-on-exec.
//
// Standard library only: the Windows calls go through kernel32.dll, loaded
// lazily.
package filelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrHeld is what Lock answers when another holder has the lock. Callers
// compare with errors.Is.
var ErrHeld = errors.New("filelock: held by another process")

// Lock takes the whole file for this open file description, without waiting. A
// second holder of the same path is told so at once.
func Lock(f *os.File) error { return lockFile(f) }

// Unlock gives the lock up at once. Closing the file alone is not enough on
// Windows, where the system releases it when it gets to it; callers that want a
// deterministic hand-over call this first.
func Unlock(f *os.File) error { return unlockFile(f) }

// Guard is a lock held on a named file. Keep it reachable for as long as the
// lock is wanted: the lock lives as long as the open file under it, and the
// garbage collector closes a file nothing refers to any more.
type Guard struct {
	f   *os.File
	dir string
}

// Acquire opens path (creating it owner-only) and takes its lock, failing with
// ErrHeld when another process holds it. The parent directory must exist.
func Acquire(path string) (*Guard, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("filelock: opening %s: %w", path, err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrHeld) {
			return nil, fmt.Errorf("filelock: %s is held: %w", path, ErrHeld)
		}
		return nil, fmt.Errorf("filelock: locking %s: %w", path, err)
	}
	return &Guard{f: f, dir: filepath.Dir(path)}, nil
}

// Path is the directory the guard's file is in.
func (g *Guard) Path() string {
	if g == nil {
		return ""
	}
	return g.dir
}

// InPlace reports whether the lock's path still names the file that is locked. A
// holder that shares the folder with somebody who may remove it asks this once it has
// the lock: the file can have gone between its opening and its locking, and a lock on
// a file without a name keeps nobody out.
func (g *Guard) InPlace() (bool, error) {
	locked, err := g.f.Stat()
	if err != nil {
		return false, err
	}
	named, err := os.Stat(g.f.Name())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(locked, named), nil
}

// Release gives the lock up. Safe on a nil or released Guard, and safe to call
// more than once.
func (g *Guard) Release() error {
	if g == nil || g.f == nil {
		return nil
	}
	f := g.f
	g.f = nil
	// The file stays: removing it would let a second holder create a new one and
	// lock that while the first still holds the old, which is two holders.
	uerr := unlockFile(f)
	cerr := f.Close()
	if uerr != nil {
		return uerr
	}
	return cerr
}
