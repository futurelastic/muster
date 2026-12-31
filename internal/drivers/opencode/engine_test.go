package opencode

import "testing"

// muster #1025.
func TestEngineNamesOpencode(t *testing.T) {
	if got := (&Driver{}).Engine(); got != "opencode" {
		t.Errorf("Engine() = %q, want opencode", got)
	}
}
