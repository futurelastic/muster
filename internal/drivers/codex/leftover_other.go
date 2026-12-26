//go:build !linux && !darwin

package codex

import (
	"errors"

	"github.com/futurelastic/muster/internal/keeper"
)

// The runtime is not offered here (RunsOn), so nothing gets here.

const certificates = ""

func SystemProblem() string { return OtherSystem }

func killServer(keeper.AgentInfo, string) {}

func stopLeftovers(string) (int, error) { return 0, errors.ErrUnsupported }
