//go:build windows

package privfs

import (
	"errors"
	"os"
	"slices"
	"syscall"
	"time"
)

// muster #1008: os.Open shares a file for reading and writing but not for
// delete. So a file that is being replaced cannot be opened ("used by another
// process"), and one that is being read cannot be replaced ("access is
// denied"). Either lasts only while the other handle is open, so both the read
// and the replacement are tried again.

// errorSharingViolation is ERROR_SHARING_VIOLATION, which syscall does not name.
const errorSharingViolation = syscall.Errno(32)

// inUseWait bounds the tries. It is short because a writer holds its lock while
// it waits, and a refusal that is not about another handle (a file the service
// may not replace) waits this long too.
const inUseWait = 500 * time.Millisecond

// Open is os.Open, tried again while the file is being replaced.
func Open(path string) (*os.File, error) {
	var f *os.File
	err := retryInUse(func() (err error) {
		f, err = os.Open(path)
		return err
	}, errorSharingViolation)
	return f, err
}

// Replace is os.Rename over an existing file, tried again while somebody has
// that file open.
func Replace(from, to string) error {
	return retryInUse(func() error { return os.Rename(from, to) },
		errorSharingViolation, syscall.ERROR_ACCESS_DENIED)
}

// retryInUse calls do until it succeeds, fails with something not in busy, or
// inUseWait has passed.
func retryInUse(do func() error, busy ...syscall.Errno) error {
	deadline := time.Now().Add(inUseWait)
	for pause := time.Millisecond; ; pause = min(2*pause, 20*time.Millisecond) {
		err := do()
		var errno syscall.Errno
		if !errors.As(err, &errno) || !slices.Contains(busy, errno) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(pause)
	}
}
