//go:build !linux && !darwin

package keeper

import (
	"errors"
	"os/exec"
)

// This build is for platforms the keeper does not run on (Windows and the BSDs
// other than the two above). The package compiles so that a service binary
// builds everywhere; Start answers unsupported and nothing here is reached.

// errUnsupported is what every platform call answers off Linux and macOS.
var errUnsupported = errors.New("keeper: unsupported on this platform")

func bootID() (string, error)              { return "", errUnsupported }
func processStart(pid int) (string, error) { return "", errUnsupported }
func processAlive(pid int) bool            { return false }
func groupAlive(pgrp int) bool             { return false }

func killGroupTerm(pgrp int) error { return errUnsupported }
func killGroupKill(pgrp int) error { return errUnsupported }

func prepareChild(cmd *exec.Cmd) {}
func setsidDetach(cmd *exec.Cmd) {}

func execReplace(argv, env []string) error { return errUnsupported }

func signalName(ee *exec.ExitError) string { return "" }

// socketPathMax is the longest unix-socket path this platform accepts.
func socketPathMax() int { return 0 }

// killPid asks one process to stop. Unsupported off Linux and macOS.
func killPid(pid int) error { return errUnsupported }
