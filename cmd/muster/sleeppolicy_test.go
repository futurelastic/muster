package main

import (
	"strings"
	"testing"
)

// The `sleep` key (muster #1026): a valid object loads and is judged, a bad one
// stops the start, and a configured machine gets a doctor row.
func TestSleep_AValidObjectIsJudgedAndABadOneStopsTheStart(t *testing.T) {
	env := envOf(map[string]string{"FLEET_RUNTIME": "none"})
	cfg := loadStartupDoc(t, startupDoc(map[string]any{
		"sleep": map[string]any{"default": "30m", "shortest": "5m", "longest": "2h"},
	}))
	if err := validateConfigExtras(cfg, env); err != nil {
		t.Fatalf("a valid sleep object was refused: %v", err)
	}
	pol := cfg.sleepPolicy()
	if pol.Default != "30m" || pol.Shortest != "5m" || pol.Longest != "2h" {
		t.Fatalf("sleepPolicy = %+v, want the configured values", pol)
	}
	row, ok := checkSleepPolicy(cfg)
	if !ok || row.ID != "sleep.policy" || row.Status != statusPass || !strings.Contains(row.Summary, "30m") {
		t.Fatalf("checkSleepPolicy = %+v, %v; want a pass row naming the default", row, ok)
	}

	// A longest with no default is invalid: the built-in `never` would be outside
	// the bound, so no create that names none could be given anything.
	bad := loadStartupDoc(t, startupDoc(map[string]any{
		"sleep": map[string]any{"longest": "2h"},
	}))
	if err := validateConfigExtras(bad, env); err == nil || !strings.Contains(err.Error(), "sleep.default") {
		t.Fatalf("validateConfigExtras = %v, want it stopped naming sleep.default", err)
	}

	// No `sleep` key: no row, and the machine keeps the shipped behaviour.
	none := loadStartupDoc(t, startupDoc(nil))
	if _, ok := checkSleepPolicy(none); ok {
		t.Error("checkSleepPolicy = a row, want none when the machine names no sleep key")
	}
	if err := validateConfigExtras(none, env); err != nil {
		t.Fatalf("no sleep key was refused: %v", err)
	}
}

// A `sleep` edit is restart-only, like the other one-shot settings (muster
// #1026).
func TestSleep_AnEditNeedsARestart(t *testing.T) {
	running := loadStartupDoc(t, startupDoc(map[string]any{"sleep": map[string]any{"default": "30m"}}))
	next := loadStartupDoc(t, startupDoc(map[string]any{"sleep": map[string]any{"default": "1h"}}))
	found := false
	for _, name := range restartOnly(running, next) {
		if name == "sleep" {
			found = true
		}
	}
	if !found {
		t.Fatal("restartOnly does not name sleep: the bounds are handed to the service once, at start")
	}
}
