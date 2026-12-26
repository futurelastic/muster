//go:build !windows

package codex

import (
	"io/fs"
	"os"
	"syscall"
)

// openNoWait keeps an open from waiting on what a name turns out to be, a pipe with
// nobody at its other end, and from taking a terminal as the service's own.
const openNoWait = syscall.O_NONBLOCK | syscall.O_NOCTTY

// ownedByUs reports whether the file is this user's.
func ownedByUs(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// ownedAndClosed reports whether the file is this user's with mode 600, and has no
// other name: a session can give its sign-in a second one in its working folder, and
// what is written through either is in both.
func ownedAndClosed(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && fi.Mode().Perm() == 0o600 && st.Nlink == 1
}
