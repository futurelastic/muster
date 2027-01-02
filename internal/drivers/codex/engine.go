package codex

import (
	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Engine is the agent program this runtime runs: Codex (muster #1025).
const Engine fleet.EngineId = "codex"

// Engine implements driver.EngineReporter.
func (d *Driver) Engine() fleet.EngineId { return Engine }

var _ driver.EngineReporter = (*Driver)(nil)
