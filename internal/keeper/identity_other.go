//go:build !linux && !darwin

package keeper

import (
	"errors"
	"os/exec"
	"time"
)

// This build is for platforms the keeper does not run on (Windows and the BSDs
// other than macOS). The package compiles so that a service binary builds
// everywhere; Start answers ErrUnsupported and the rest finds nothing running.

// supported says whether a keeper can run on this platform.
const supported = false

// socketPathMax is the longest unix-socket path this platform accepts.
const socketPathMax = 0

const (
	killWait  = time.Second
	treeGrace = time.Second
)

var errNoProcess = errors.New("keeper: no such process")

func bootID() (string, error)                     { return "", ErrUnsupported }
func processStart(pid int) (string, error)        { return "", ErrUnsupported }
func sameProcess(pid int, s string) (bool, error) { return false, ErrUnsupported }

func leftBehind(a AgentInfo) (bool, error)          { return false, ErrUnsupported }
func endGroup(pgrp int, grace time.Duration) bool   { return false }
func waitGroupEmpty(pgrp int, d time.Duration) bool { return false }
func askToStop(pid int) error                       { return ErrUnsupported }

func ownGroup(cmd *exec.Cmd)   {}
func ownSession(cmd *exec.Cmd) {}

func execReplace(argv, env []string) error { return ErrUnsupported }

func signalName(ee *exec.ExitError) string { return "" }
