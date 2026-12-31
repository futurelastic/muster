package acp

import (
	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Engine implements driver.EngineReporter: an Agent Client Protocol runtime's
// engine is the profile it was configured with (muster #1025) — the runtime id
// is the operator's own name for it, and the profile is the agent program it
// actually runs. A runtime the operator named "work" whose profile is "opencode"
// names engine "opencode".
func (d *Driver) Engine() fleet.EngineId { return fleet.EngineId(d.profileName) }

var _ driver.EngineReporter = (*Driver)(nil)
