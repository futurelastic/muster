//go:build !windows

package codex

import "testing"

// muster #1026: this runtime cannot stop an idle engine and start it again, so
// it declares `sleep` false. A session may still be given a sleep time — the
// driver just never acts on it (docs/adr/engine-sleep.md, §3).
func TestCapabilities_DoesNotDeclareSleep(t *testing.T) {
	d := newRig(t).driver(quick())
	if got := d.Capabilities().Sleep; got == nil || *got {
		t.Errorf("Sleep = %v, want declared false: codex cannot sleep an engine", got)
	}
}
