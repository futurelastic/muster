package tmux

import "testing"

// muster #1025: the terminal runtime names its engine while its argv is the
// Claude Code CLI's, and says nothing when a caller replaced the invocation
// with one it cannot vouch for.
func TestEngineNamesClaudeCodeOnlyForTheClaudeArgv(t *testing.T) {
	if got := (&Driver{buildsClaudeArgv: true}).Engine(); got != "claude-code" {
		t.Errorf("Engine() = %q, want claude-code", got)
	}
	if got := (&Driver{}).Engine(); got != "" {
		t.Errorf("Engine() with a replaced builder = %q, want none", got)
	}
}
