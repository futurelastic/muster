package acp

import (
	"slices"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #605: a Send says it is writing before the prompt goes to the agent,
// and one refused without writing says nothing.
func TestSpeakerWrite(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))

	var at []int
	send := func(text string) fleet.DeliveryReceipt {
		t.Helper()
		receipt, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, text,
			driver.SendOptions{Submit: true, OnWrite: func() { at = append(at, len(r.prompts())) }})
		must(t, err)
		return receipt
	}
	if got := send("WAIT one"); got.Outcome != fleet.OutcomeQueued || !slices.Equal(at, []int{0}) {
		t.Fatalf("answered %+v, announced after %v prompt(s), want once and before", got, at)
	}
	r.waitPrompts(1)
	if got := send("two"); got.Outcome != fleet.OutcomeRefused || len(at) != 1 {
		t.Errorf("a refused message answered %+v and announced %d time(s)", got, len(at))
	}
	r.release("one")
	waitStatus(t, d, s, fleet.StatusIdle)
}
