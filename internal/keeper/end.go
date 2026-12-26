package keeper

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/futurelastic/muster/internal/filelock"
)

// End stops the keeper in dir and its agent, and returns nil only once nothing of
// them runs, so that the caller may remove what they used.
//
// Stop alone is not enough: a keeper that is found gone proves nothing of its
// agent, and only the next start of a keeper in that directory settles it (ADR 890
// § 5). So where no exit was recorded, one is started there, on a program that ends
// at once. socket is SocketPath for dir; exe is the service binary, "" for the
// running one. A dir that does not exist held nothing.
func End(dir, socket, exe string) error {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := Stop(dir); err != nil {
		return err
	}
	st, _, err := Inspect(dir)
	if err == nil && st == Ended {
		return nil
	}
	// No keeper got as far as starting an agent, it was in another boot, or the keeper
	// showed that all of it ended. One started now would write over that answer.
	if clear, err := Cleared(dir); err == nil && clear {
		return nil
	}
	if _, err := Start(StartOptions{Dir: dir, Socket: socket, Argv: []string{"/bin/sh", "-c", ":"}, Exe: exe, settles: true}); err != nil {
		return err
	}
	return Stop(dir)
}

// Held is a directory whose keeper has ended and in which none can start, because its
// lock is held here.
//
// A free lock does not say that no keeper is on its way: one that was started has not
// taken it yet. Where the folder is the caller's to make (StartOptions.Reap and
// CallersDir) it makes none, so with the lock held from the moment the directory is
// judged until its name is gone, it finds the lock taken or no folder.
type Held struct {
	dir  string
	lock *filelock.Guard // nil: there was no directory
}

// retiredSuffix is what Retire adds to the directory's name.
const retiredSuffix = ".ended"

// Hold is End, and holds the directory from then on. The caller judges it (Cleared),
// then calls Retire, or Release to leave it as it is.
func Hold(dir, socket, exe string) (*Held, error) {
	for deadline := time.Now().Add(stopWait); ; {
		if err := End(dir, socket, exe); err != nil {
			return nil, err
		}
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return &Held{dir: dir}, nil
		}
		lock, err := filelock.Acquire(filepath.Join(dir, LockName))
		if err == nil {
			return &Held{dir: dir, lock: lock}, nil
		}
		// A keeper that started late came first, and is ended too; or somebody looked at
		// the lock (lockFree).
		if !errors.Is(err, filelock.ErrHeld) || time.Now().After(deadline) {
			return nil, err
		}
	}
}

// Retire takes the directory's name away and gives the lock up. It is one step, so no
// keeper sees half of a removal and makes a lock file of its own in the rest. What was
// in it lies beside it, under a name with ".ended", for the caller to remove.
func (h *Held) Retire() error {
	if h.lock == nil {
		return nil
	}
	if err := os.Rename(h.dir, h.dir+retiredSuffix); err != nil {
		return err
	}
	return h.Release()
}

// Release gives the lock up. It may be called again.
func (h *Held) Release() error { return h.lock.Release() }
