//go:build !windows

package nextturn

import "syscall"

const (
	// openNoWait keeps an open from waiting on what a name turns out to be: a
	// pipe with nothing on its other end holds an ordinary open for ever.
	openNoWait = syscall.O_NONBLOCK
	// openDirOnly refuses to open anything but a directory.
	openDirOnly = syscall.O_DIRECTORY
)
