package acp

import "testing"

// muster #1025: an ACP runtime's engine is the profile the operator chose, not
// the runtime id they named it.
func TestEngineIsTheConfiguredProfile(t *testing.T) {
	if got := (&Driver{profileName: "opencode"}).Engine(); got != "opencode" {
		t.Errorf("Engine() = %q, want the profile", got)
	}
}
