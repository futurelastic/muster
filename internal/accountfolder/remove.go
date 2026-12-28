package accountfolder

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Removing an account folder (muster #796). The folder is renamed to a name that
// begins with a dot before it is emptied, so the account leaves the list in one
// step and a half-removed folder is never listed, synced or given to a session.
// It stays inside the root, so the sandbox keeps sessions out of it.

// removingPrefix begins the name of a folder that is being removed.
const removingPrefix = ".removing-"

// ErrLeftBehind says the account is gone, its sign-in included, and part of its
// folder could not be deleted. SweepRemoved tries again.
var ErrLeftBehind = errors.New("part of the removed account's folder could not be deleted")

// Remove deletes the account folder at path: its sign-in file first, then the
// folder. A link in it is removed and never followed, so nothing shared with
// the default folder is touched.
func (f *Folders) Remove(path string) error {
	if !f.isAccount(path) {
		return errors.New("not an account folder")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if info, err := os.Lstat(path); err != nil {
		return err
	} else if !info.IsDir() {
		return errors.New("the account folder is a link or a file")
	}
	if err := os.Remove(SignInFileIn(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	gone := filepath.Join(f.o.Root, removingPrefix+filepath.Base(path)+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := os.Rename(path, gone); err != nil {
		return err
	}
	if err := os.RemoveAll(gone); err != nil {
		return errors.Join(ErrLeftBehind, err)
	}
	return nil
}

// SweepRemoved deletes what a remove could not, and what one cut short left.
func (f *Folders) SweepRemoved() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	entries, err := os.ReadDir(f.o.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failed error
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), removingPrefix) {
			failed = errors.Join(failed, os.RemoveAll(filepath.Join(f.o.Root, e.Name())))
		}
	}
	return failed
}
