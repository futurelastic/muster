//go:build !linux

package codex

import (
	"errors"
	"os"
)

// The runtime is offered on Linux only (macOS: muster #906), so nothing gets here.

func openRollout(string, string) (*os.File, error) { return nil, errors.ErrUnsupported }
