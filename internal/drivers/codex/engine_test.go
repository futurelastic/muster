package codex

import "testing"

// muster #1025.
func TestEngineNamesCodex(t *testing.T) {
	if got := (&Driver{}).Engine(); got != "codex" {
		t.Errorf("Engine() = %q, want codex", got)
	}
}
