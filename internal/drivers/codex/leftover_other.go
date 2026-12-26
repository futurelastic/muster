//go:build !linux

package codex

import (
	"errors"

	"github.com/futurelastic/muster/internal/keeper"
)

// The runtime is offered on Linux only (macOS: muster #906), so nothing gets here.

type proc struct{}

func startedBy(*keeper.AgentInfo) ([]proc, error) { return nil, errors.ErrUnsupported }

func stopLeftovers(string, []proc) (int, error) { return 0, errors.ErrUnsupported }
