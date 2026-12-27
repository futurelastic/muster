package codex

import (
	"os"
	"path/filepath"
	"syscall"
)

// openNoFollowAny is O_NOFOLLOW_ANY: no part of the path may be a link. A path with one is
// refused with ELOOP (measured, rollout_test.go).
const openNoFollowAny = 0x20000000

// openWithoutLinks opens rel below the seat's folder. A link in any part of rel is
// rolloutNotIts. macOS has no openat2, and its flag judges the whole path, so what is
// above the seat, which no session can change, has its links resolved first.
func openWithoutLinks(seatDir, rel string) (*os.File, error) {
	above, err := filepath.EvalSymlinks(filepath.Dir(seatDir))
	if err != nil {
		return nil, err
	}
	path := filepath.Join(above, filepath.Base(seatDir), rel)
	for {
		fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY|syscall.O_CLOEXEC|openNoFollowAny, 0)
		switch err {
		case nil:
			return os.NewFile(uintptr(fd), filepath.Base(rel)), nil
		case syscall.EINTR:
			continue
		case syscall.ENOENT:
			return nil, rolloutGone
		case syscall.ELOOP, syscall.ENOTDIR, syscall.ENXIO, syscall.EOPNOTSUPP:
			return nil, rolloutNotIts
		}
		return nil, &os.PathError{Op: "open", Path: filepath.Base(rel), Err: err}
	}
}
