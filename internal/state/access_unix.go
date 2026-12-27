//go:build unix

package state

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// A state directory that has lost its owner bits (muster #920). Acquire cannot
// open the lock file in it, so the service does not start and no setting in it
// can help. So a start puts them back before the lock is taken.
//
// Only the owner bits are given: what group and others may do is left as it is.
// Only what this user owns is touched, and nothing is repaired through a link.

// euid is who this process is. A variable so a test can be somebody else.
var euid = os.Geteuid

// LostAccess reports what RepairAccess would change in dir, and changes nothing.
// The lock file cannot be inspected while the directory cannot be searched, so it
// is reported only where the directory can.
func LostAccess(dir string) []ModeRepair {
	dir, ok := repairable(dir)
	if !ok {
		return nil
	}
	var lost []ModeRepair
	if r, ok := lostBits(dir, fs.ModeDir, 0o700); ok {
		lost = append(lost, r)
	}
	if r, ok := lostBits(filepath.Join(dir, lockName), 0, 0o600); ok {
		lost = append(lost, r)
	}
	return lost
}

// RepairAccess gives this user back its access to the state directory and to the
// lock file in it, and returns what it changed. A directory with its bits in
// place, one of another user, and a path that is a link are all left alone:
// Acquire then answers for them as it always did.
func RepairAccess(dir string) ([]ModeRepair, error) {
	dir, ok := repairable(dir)
	if !ok {
		return nil, nil
	}
	var done []ModeRepair
	// The directory first: the lock file cannot be seen until it can be searched.
	for _, want := range []struct {
		path string
		kind fs.FileMode
		bits fs.FileMode
	}{{dir, fs.ModeDir, 0o700}, {filepath.Join(dir, lockName), 0, 0o600}} {
		r, ok := lostBits(want.path, want.kind, want.bits)
		if !ok {
			continue
		}
		if err := os.Chmod(r.Path, r.To); err != nil {
			return done, fmt.Errorf("state: giving back the owner bits of %s (mode %04o): %w", r.Path, r.From.Perm(), errors.Unwrap(err))
		}
		done = append(done, r)
	}
	return done, nil
}

// repairable answers dir without a trailing separator, and whether it is a real
// directory of this user. A trailing "/" or "/." makes a link read as what it
// points at, so both come off before the link is looked for.
func repairable(dir string) (string, bool) {
	for len(dir) > 1 {
		cut := strings.TrimSuffix(strings.TrimSuffix(dir, "/."), "/")
		if cut == dir || cut == "" {
			break
		}
		dir = cut
	}
	if dir == "" {
		return "", false
	}
	fi, err := os.Lstat(dir)
	return dir, err == nil && fi.IsDir() && ownedBy(fi, euid())
}

// lostBits reports the change that would give path the owner bits want, when it
// is a kind file of this user that lacks one of them. A link is neither kind.
func lostBits(path string, kind, want fs.FileMode) (ModeRepair, bool) {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode().Type() != kind || !ownedBy(fi, euid()) || fi.Mode().Perm()&want == want {
		return ModeRepair{}, false
	}
	keep := fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	return ModeRepair{Path: path, From: keep, To: keep | want}, true
}

func ownedBy(fi fs.FileInfo, uid int) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}
