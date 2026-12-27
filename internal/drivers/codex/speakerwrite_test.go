//go:build linux || darwin

package codex

import (
	"slices"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #605: a Send says it is writing before it writes, and a message the
// driver writes once more on its own is reported as a write nobody's Send made.
func TestSpeakerWrite(t *testing.T) {
	a := turnRig(t)
	var mu sync.Mutex
	var unasked []string
	a.d.SetUnaskedWrites(func(id string) {
		mu.Lock()
		defer mu.Unlock()
		unasked = append(unasked, id)
	})
	a.sent("hold on", fleet.OutcomeSubmitted)
	a.file(deafFile, true)

	var at []int
	got, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "lost one",
		driver.SendOptions{Submit: true, OnWrite: func() { at = append(at, len(a.calls("lost one"))) }})
	must(t, err)
	if got.Outcome != fleet.OutcomeQueued || !slices.Equal(at, []int{0}) {
		t.Fatalf("answered %+v, announced after %v write(s), want once and before", got, at)
	}

	a.interrupt() // it was not read, so the driver writes it again
	eventually(t, "it is read", func() bool { return len(a.asked("lost one")) == 1 })
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(unasked, []string{a.s.ID}) {
		t.Errorf("unasked writes = %v, want one for %s", unasked, a.s.ID)
	}
}
