//go:build !windows

package codex

import (
	"io/fs"
	"os"
	"syscall"
)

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
