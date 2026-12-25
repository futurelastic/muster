package nextturn

// Every look into a spool goes through this file (muster #749).
//
// A sandboxed session may write its spool's box, so whatever is found there is
// its own to make up: a link to another session's directory, a pipe that never
// opens, a file of any size, a million entries. The service therefore reaches the
// box only through an os.Root on the spool's directory, which the session cannot
// write, so that nothing leads outside it; takes only real directories and
// regular files; opens nothing in a way that can wait; and reads and lists no
// more than a bound.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
)

const (
	// maxEntries bounds how much of one folder of a spool is listed. A folder
	// with more cannot be searched, which reads as "cannot tell".
	maxEntries = 4096
	// maxMessageBytes bounds a message's file: far above the most one send may
	// be, and far below what would hurt to read.
	maxMessageBytes = 4 << 20
	// maxResultBytes bounds a result's file.
	maxResultBytes = 16 << 10
)

var (
	errNotRegular = errors.New("not a regular file")
	errTooLarge   = errors.New("larger than this may be")
	errCrowded    = errors.New("more entries than can be searched")
)

// isDir reports whether name is a real directory, not a link to one.
func isDir(r *os.Root, name string) error {
	info, err := r.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", name)
	}
	return nil
}

// list names the regular .json files of the box's folder dir, sorted. An error
// means the folder could not be searched, which is not the same as empty.
func list(r *os.Root, dir string) ([]string, error) {
	for _, d := range []string{boxName, dir} {
		if err := isDir(r, d); err != nil {
			return nil, err
		}
	}
	f, err := r.OpenFile(dir, os.O_RDONLY|openNoWait|openDirOnly, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(maxEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	if len(entries) > maxEntries {
		return out, errCrowded
	}
	return out, nil
}

// readFile reads a regular file of at most max bytes.
func readFile(r *os.Root, name string, max int64) ([]byte, error) {
	info, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}
	// Opened without waiting and looked at again: the name may have become a
	// pipe since.
	f, err := r.OpenFile(name, os.O_RDONLY|openNoWait, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err = f.Stat(); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max {
		return nil, errTooLarge
	}
	return raw, nil
}

// createFile makes name, which must not exist, holding data.
func createFile(r *os.Root, name string, data []byte) error {
	f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|openNoWait, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// writeFile replaces name with data in one step.
func writeFile(r *os.Root, name string, data []byte) error {
	tmp := name + "." + NewID("") + ".tmp"
	if err := createFile(r, tmp, data); err != nil {
		return err
	}
	if err := r.Rename(tmp, name); err != nil {
		_ = r.Remove(tmp)
		return err
	}
	return nil
}

// mkdir makes the directory name, or finds a real one already there.
func mkdir(r *os.Root, name string) error {
	if err := r.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return isDir(r, name)
}
