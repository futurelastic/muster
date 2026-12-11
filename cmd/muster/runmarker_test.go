package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestRunMarker_RoundTripAndDescriptions(t *testing.T) {
	dir := t.TempDir()
	if got := readRunMarker(dir); got != nil {
		t.Fatalf("a marker from an empty directory: %+v", got)
	}
	if got := describePreviousRun(nil, time.Now()); got != "" {
		t.Errorf("describing no previous run = %q, want empty", got)
	}

	start := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	m := &runMarker{Pid: 100, Ppid: 1, Parent: "systemd", StartedAt: start}
	if err := writeRunMarker(dir, m); err != nil {
		t.Fatal(err)
	}
	got := readRunMarker(dir)
	if got == nil || got.Pid != 100 || got.StoppedAt != nil {
		t.Fatalf("read back %+v", got)
	}
	// A start that never got its stop is an unclean end.
	if d := describePreviousRun(got, start.Add(time.Hour)); !strings.Contains(d, "did not stop cleanly") || !strings.Contains(d, "systemd") {
		t.Errorf("unclean description = %q", d)
	}

	// A clean stop says which signal and how long it ran.
	stop := start.Add(3 * time.Hour)
	m.StoppedAt, m.Signal = &stop, "terminated"
	if err := writeRunMarker(dir, m); err != nil {
		t.Fatal(err)
	}
	d := describePreviousRun(readRunMarker(dir), stop.Add(10*time.Second))
	for _, want := range []string{"stopped by terminated", "after 3h0m0s", "10s ago", "pid 100"} {
		if !strings.Contains(d, want) {
			t.Errorf("clean description %q lacks %q", d, want)
		}
	}
	// Writing leaves no temporary file behind.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("state dir holds %d entries after two writes, want only the marker", len(entries))
	}
}

func TestRunMarker_UnreadableMarkerIsNoMarker(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(runMarkerPath(dir), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readRunMarker(dir); got != nil {
		t.Errorf("garbage read as %+v, want none", got)
	}
}
