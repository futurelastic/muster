package service

import (
	"fmt"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #828: a close nobody answered may still take effect, so its row is not
// skipped as refused. It stays `closing`, and a later pass reads what became of
// the session: still there, it is checked and closed again.
func TestRelaunch_AnUnansweredCloseIsNotCalledRefused(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.closeFails = fmt.Errorf("close: %w", &fleet.Error{
		Kind: fleet.ErrorUnreachable, Reason: fleet.ReasonOutcomeUnknown, Message: "no answer", Retryable: true,
	})
	// The listing still holds the session: the close has not taken effect yet.
	asked := 0
	r.d.beforeClose = func(string) { asked++ }
	id := r.start(`{}`).ID
	for range 50 {
		if asked > 0 {
			break
		}
		r.steps(1)
	}
	if asked == 0 {
		t.Fatal("no close was asked")
	}
	if row := rowOf(t, r.get(id), "s01"); row.State == fleet.RelaunchRowSkipped {
		t.Fatalf("row = %+v, want it left to be read again", row)
	}
	r.d.closeFails = nil
	run := r.finish(id)
	if row := rowOf(t, run, "s01"); row.State == fleet.RelaunchRowSkipped || !row.Closed {
		t.Fatalf("row = %+v, want the session closed and brought back", row)
	}
}
