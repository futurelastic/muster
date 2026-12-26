//go:build !windows

package codex

import "testing"

// muster #872: the service holds the name of a session on this runtime, and the
// driver says so: its ids are fixed and rename is offered.
func TestRename_IsServedByTheService(t *testing.T) {
	r := newRig(t)
	d := r.driver(limits{})
	if !d.FixedIDs() {
		t.Error("FixedIDs = false")
	}
	if caps := d.Capabilities(); caps.Renames == nil || !*caps.Renames {
		t.Errorf("Capabilities().Renames = %v, want declared true", caps.Renames)
	}
}
