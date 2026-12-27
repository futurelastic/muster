//go:build !linux && !darwin

package codex

import (
	"errors"
	"os"
)

// The runtime is not offered here (RunsOn), so nothing gets here.

func openRollout(string, string) (*os.File, error) { return nil, errors.ErrUnsupported }
