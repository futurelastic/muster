//go:build linux || darwin

package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"syscall"

	"github.com/futurelastic/muster/internal/drivers/tmux"
)

// execOnDefault replaces this process with command, run on the default account
// the state directory dir records. It returns only when the command was not
// started, with the exit status and the reason.
func execOnDefault(dir string, command []string) (code int, reason string) {
	env, err := tmux.DefaultAccountEnviron(dir, os.Environ())
	if err != nil {
		return runRefused, err.Error()
	}
	path, err := exec.LookPath(command[0])
	if err == nil {
		err = syscall.Exec(path, command, env)
	}
	// LookPath and Exec errors carry the path, which is not repeated here.
	switch {
	case errors.Is(err, exec.ErrNotFound), path == "" && errors.Is(err, fs.ErrNotExist):
		return runNotFound, "the command was not found"
	default:
		return runNotStarted, "the command could not be started"
	}
}
