//go:build !darwin

package sandbox

import "errors"

// CheckLabel says why the end of a session cannot be shown by its label here.
func CheckLabel() error { return errors.ErrUnsupported }

// EndLabelled is macOS's alone: see label.go.
func EndLabelled(string) (bool, error) { return false, errors.ErrUnsupported }

// KillLabelled is macOS's alone.
func KillLabelled(int, string) {}
