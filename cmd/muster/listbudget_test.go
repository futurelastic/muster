package main

import (
	"strings"
	"testing"
	"time"
)

// muster #549: FLEET_OPENCODE_LIST_BUDGET takes a positive duration; unset keeps
// the driver's default, and anything unparsable is reported and ignored.
func TestParseListBudget(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Duration
		note string
	}{
		{"unset", "", 0, ""},
		{"blank", "   ", 0, ""},
		{"seconds", "5s", 5 * time.Second, "5s"},
		{"milliseconds", "1500ms", 1500 * time.Millisecond, "1.5s"},
		{"zero", "0", 0, "ignoring"},
		{"negative", "-1s", 0, "ignoring"},
		{"bare number", "5", 0, "ignoring"},
		{"word", "soon", 0, "ignoring"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, note := parseListBudget(c.raw)
			if got != c.want {
				t.Fatalf("parseListBudget(%q) = %v, want %v", c.raw, got, c.want)
			}
			if c.note == "" && note != "" {
				t.Fatalf("note = %q, want empty", note)
			}
			if c.note != "" && !strings.Contains(note, c.note) {
				t.Fatalf("note = %q, want it to contain %q", note, c.note)
			}
		})
	}
}
