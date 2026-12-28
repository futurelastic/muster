package tmux

import (
	"testing"

	"github.com/futurelastic/muster/internal/accountfolder"
)

// muster #981: a start runs the account answers pass again while a write of it
// is lost, and no more than a bounded number of times.
func TestAStartRunsTheAnswersPassAgainWhileAWriteIsLost(t *testing.T) {
	for _, c := range []struct {
		name            string
		losing          int // how many passes lose a write
		passes, stillIn int
	}{
		{"nothing lost", 0, 1, 0},
		{"lost once", 1, 2, 0},
		{"always lost", 99, startSyncAttempts, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			passes := 0
			got, err := carryAnswersForStart(func() (accountfolder.SyncResult, error) {
				passes++
				if passes <= c.losing {
					return accountfolder.SyncResult{LostRace: 1}, nil
				}
				return accountfolder.SyncResult{}, nil
			}, 0)
			if err != nil || passes != c.passes || got.LostRace != c.stillIn {
				t.Errorf("passes = %d, result = %+v, %v; want %d passes and %d lost", passes, got, err, c.passes, c.stillIn)
			}
		})
	}
}
