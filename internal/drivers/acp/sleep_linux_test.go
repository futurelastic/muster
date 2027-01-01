package acp

import "testing"

// muster #1026: this runtime cannot stop an idle engine and start it again, so
// it declares `sleep` false. A session may still be given a sleep time — the
// driver just never acts on it (docs/adr/engine-sleep.md, §3).
func TestCapabilities_DoesNotDeclareSleep(t *testing.T) {
	d := open(t, newRig(t).config())
	if got := d.Capabilities().Sleep; got == nil || *got {
		t.Errorf("Sleep = %v, want declared false: ACP cannot sleep an engine", got)
	}
}
