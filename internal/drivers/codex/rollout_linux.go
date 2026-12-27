package codex

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	// sysOpenat2 has the same number on every architecture; its argument is struct
	// open_how, three 64-bit words: the flags, the mode and the resolve flags.
	sysOpenat2 = 437
	// resolveNoSymlinks: no part of the path may be a link. resolveBeneath: it may not
	// lead out of the folder it starts at.
	resolveNoSymlinks = 0x04
	resolveBeneath    = 0x08
	oPath             = 0o10000000
)

// openWithoutLinks opens rel below the seat's folder. A link in any part of rel is
// rolloutNotIts.
func openWithoutLinks(seatDir, rel string) (*os.File, error) {
	seat, err := syscall.Open(seatDir, oPath|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: seatDir, Err: err}
	}
	defer syscall.Close(seat)
	name, err := syscall.BytePtrFromString(rel)
	if err != nil {
		return nil, rolloutNotIts
	}
	how := [3]uint64{syscall.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOCTTY | syscall.O_CLOEXEC, 0, resolveBeneath | resolveNoSymlinks}
	var fd uintptr
	for {
		var e syscall.Errno
		fd, _, e = syscall.Syscall6(sysOpenat2, uintptr(seat), uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how), 0, 0)
		runtime.KeepAlive(name)
		if e == 0 {
			break
		}
		switch e {
		case syscall.EINTR:
			continue
		case syscall.ENOENT:
			return nil, rolloutGone
		case syscall.ELOOP, syscall.EXDEV, syscall.ENOTDIR, syscall.ENXIO:
			return nil, rolloutNotIts
		}
		return nil, &os.PathError{Op: "openat2", Path: filepath.Base(rel), Err: e}
	}
	return os.NewFile(fd, filepath.Base(rel)), nil
}
