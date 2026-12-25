package main

import (
	"slices"
	"testing"
)

// stopRecorder records the order stopLocalDriver calls a driver's stops in.
type stopRecorder struct{ calls *[]string }

func (s stopRecorder) StopDefaultReads()    { *s.calls = append(*s.calls, "reads") }
func (s stopRecorder) CloseCommandChannel() { *s.calls = append(*s.calls, "channel") }
func (s stopRecorder) StopDeliveryModules() { *s.calls = append(*s.calls, "modules") }

// onlyReadsStop implements one stop and no other.
type onlyReadsStop struct{ calls *[]string }

func (s onlyReadsStop) StopDefaultReads() { *s.calls = append(*s.calls, "reads") }

// muster #868: the stop path refuses further reads of the default server and
// kills its waiting clients before it detaches the command channel, and closes
// the delivery modules' stdin last.
func TestStopPathStopsDefaultReads(t *testing.T) {
	var calls []string
	stopLocalDriver(stopRecorder{calls: &calls})
	if want := []string{"reads", "channel", "modules"}; !slices.Equal(calls, want) {
		t.Fatalf("stop order = %v, want %v", calls, want)
	}
}

// A driver that implements only one stop is still stopped, and one that
// implements none is left alone.
func TestStopLocalDriverToleratesPartialDrivers(t *testing.T) {
	var calls []string
	stopLocalDriver(onlyReadsStop{calls: &calls})
	if want := []string{"reads"}; !slices.Equal(calls, want) {
		t.Fatalf("partial driver: %v, want %v", calls, want)
	}
	// No interface at all: must not panic.
	stopLocalDriver(struct{}{})
}
