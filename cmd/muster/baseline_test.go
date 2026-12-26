package main

import (
	"context"
	"slices"
	"testing"

	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/drivers/tmux"
)

// muster #638: stored holds are released only after the startup baseline, since
// releasing one lists the runtime. The watches of muster #718 start with them.

type baselineLog []string

func (l *baselineLog) SetReconciling(on bool) {
	if on {
		*l = append(*l, "window")
	}
}

func (l *baselineLog) StartHolds() { *l = append(*l, "holds") }
func (l *baselineLog) StartStops() { *l = append(*l, "stops") }

type reconcilingDriver struct {
	stub.Driver
	log *baselineLog
}

func (d *reconcilingDriver) BeginReconcile() { *d.log = append(*d.log, "baseline") }

func (d *reconcilingDriver) Reconcile(context.Context) (tmux.Reconciliation, error) {
	return tmux.Reconciliation{}, nil
}

func TestTakeBaseline_HoldsStartLast(t *testing.T) {
	var got baselineLog
	if !takeBaseline(&got, &reconcilingDriver{log: &got}) || !slices.Equal(got, baselineLog{"baseline", "window", "holds", "stops"}) {
		t.Fatalf("order = %v", got)
	}
	// A driver that does not reconcile, and no driver at all, still start them.
	got = nil
	if takeBaseline(&got, &stub.Driver{}) || !slices.Equal(got, baselineLog{"holds", "stops"}) {
		t.Fatalf("without a reconcile = %v", got)
	}
	got = nil
	if takeBaseline(&got, nil) || !slices.Equal(got, baselineLog{"holds", "stops"}) {
		t.Fatalf("without a driver = %v", got)
	}
}
