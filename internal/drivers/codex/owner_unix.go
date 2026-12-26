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
