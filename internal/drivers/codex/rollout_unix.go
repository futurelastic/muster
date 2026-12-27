//go:build linux || darwin

package codex

import (
	"os"
	"syscall"
)

// openRollout opens the file rel below the seat's folder, following no link in any part
// of rel, and judges what it opened: a plain file of this user, with one name, and not
// too large. The seat's own folder lies where no session can write. It does not wait,
// whatever the name leads to.
func openRollout(seatDir, rel string) (*os.File, error) {
	f, err := openWithoutLinks(seatDir, rel)
	if err != nil {
		return nil, err
	}
	if err := judgeRollout(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func judgeRollout(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !ok || !fi.Mode().IsRegular() || int(st.Uid) != os.Getuid() || st.Nlink != 1:
		return rolloutNotIts
	case fi.Size() > rolloutMaxBytes:
		return rolloutTooBig
	}
	return nil
}
