//go:build !windows

package codex

import (
	"io/fs"
	"os"
	"syscall"
)

// ownedAndClosed reports whether the file is this user's with mode 600.
func ownedAndClosed(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && fi.Mode().Perm() == 0o600
}

// trustedOwner reports whether only this user, the system's and their groups can
// change the file.
func trustedOwner(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && (int(st.Uid) == os.Getuid() || st.Uid == 0) && fi.Mode().Perm()&0o002 == 0
}
