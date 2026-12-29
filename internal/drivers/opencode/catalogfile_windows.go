//go:build windows

package opencode

import (
	"errors"
	"os"
	"slices"
	"syscall"
	"time"
)

// muster #1008: os.Open shares a file for reading and writing but not for
// delete. So a stored list that is being replaced cannot be opened ("used by
// another process"), and one that is being read cannot be replaced ("access is
// denied"). Either lasts only while the other handle is open, so both the read
// and the replacement are tried again.

// errorSharingViolation is ERROR_SHARING_VIOLATION, which syscall does not name.
const errorSharingViolation = syscall.Errno(32)

// catalogInUseWait bounds the tries. It is short because a write holds the
// catalog lock while it waits, and a refusal that is not about another handle
// (a file the service may not replace) waits this long too.
const catalogInUseWait = 500 * time.Millisecond

func openCatalogFile(path string) (*os.File, error) {
	var f *os.File
	err := retryInUse(func() (err error) {
		f, err = os.Open(path)
		return err
	}, errorSharingViolation)
	return f, err
}

func replaceCatalogFile(from, to string) error {
	return retryInUse(func() error { return os.Rename(from, to) },
		errorSharingViolation, syscall.ERROR_ACCESS_DENIED)
}

// retryInUse calls do until it succeeds, fails with something not in busy, or
// catalogInUseWait has passed.
func retryInUse(do func() error, busy ...syscall.Errno) error {
	deadline := time.Now().Add(catalogInUseWait)
	for pause := time.Millisecond; ; pause = min(2*pause, 20*time.Millisecond) {
		err := do()
		var errno syscall.Errno
		if !errors.As(err, &errno) || !slices.Contains(busy, errno) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(pause)
	}
}
