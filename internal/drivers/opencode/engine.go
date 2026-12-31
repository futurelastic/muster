package opencode

import (
	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Engine is the agent program this runtime runs: opencode (muster #1025).
// WithBinary can point at another build or path of it, which is the same engine.
const Engine fleet.EngineId = "opencode"

// Engine implements driver.EngineReporter.
func (d *Driver) Engine() fleet.EngineId { return Engine }

var _ driver.EngineReporter = (*Driver)(nil)
