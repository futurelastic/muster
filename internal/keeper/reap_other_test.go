//go:build !linux

package keeper

import (
	"errors"
	"testing"
)

func seeNothing() {}

// A keeper that cannot be the reaper is not started as if it were.
func TestReapIsRefusedWhereThereIsNone(t *testing.T) {
	if _, err := Start(StartOptions{Dir: t.TempDir(), Reap: true}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Start = %v, want ErrUnsupported", err)
	}
}
