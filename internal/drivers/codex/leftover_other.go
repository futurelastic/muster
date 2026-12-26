//go:build !linux

package codex

import (
	"errors"

	"github.com/futurelastic/muster/internal/keeper"
)

// The runtime is offered on Linux only (macOS: muster #906), so nothing gets here.

func killServer(keeper.AgentInfo) {}

func stopLeftovers(string) (int, error) { return 0, errors.ErrUnsupported }
