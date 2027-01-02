package tmux

import (
	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Engine is the agent program the terminal runtime runs: the Claude Code CLI.
// ADR engine-sleep names it "claude-code", and ADR claude-code-pipe gives the
// pipe runtime the same engine beside this one (muster #1025).
const Engine fleet.EngineId = "claude-code"

// Engine implements driver.EngineReporter. It names the engine only while the
// default command builder is in force: a caller that replaced the invocation
// (WithCommandBuilder) may have put a different agent program there, and this
// driver cannot say which, so it says nothing rather than guess — the same rule
// Models and AgentProgramMissing follow.
func (d *Driver) Engine() fleet.EngineId {
	if !d.buildsClaudeArgv {
		return ""
	}
	return Engine
}

var _ driver.EngineReporter = (*Driver)(nil)
