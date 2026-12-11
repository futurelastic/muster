package main

import (
	"strings"
	"testing"
	"time"
)

// muster #554: FLEET_OPENCODE_RESUME_GAP defaults on; 0/off disables it; a typo keeps
// the default rather than silently turning pacing off.
func TestParseResumeGap(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
		note string
	}{
		{"", defaultResumeGap, ""},
		{"  ", defaultResumeGap, ""},
		{"0", 0, "off"},
		{"OFF", 0, "off"},
		{"500ms", 500 * time.Millisecond, "500ms"},
		{"5s", 5 * time.Second, "5s"},
		{"-1s", defaultResumeGap, "ignoring"},
		{"2", defaultResumeGap, "ignoring"},
		{"soon", defaultResumeGap, "ignoring"},
	}
	for _, c := range cases {
		got, note := parseResumeGap(c.raw)
		if got != c.want {
			t.Errorf("parseResumeGap(%q) = %v, want %v", c.raw, got, c.want)
		}
		if (c.note == "") != (note == "") || !strings.Contains(note, c.note) {
			t.Errorf("parseResumeGap(%q) note = %q, want it to contain %q", c.raw, note, c.note)
		}
	}
}

func TestParseResumeParallel(t *testing.T) {
	cases := []struct {
		raw  string
		want int
		note string
	}{
		{"", 0, ""},
		{"8", 8, "8 runtimes"},
		{"0", 0, "ignoring"},
		{"-2", 0, "ignoring"},
		{"many", 0, "ignoring"},
	}
	for _, c := range cases {
		got, note := parseResumeParallel(c.raw)
		if got != c.want {
			t.Errorf("parseResumeParallel(%q) = %d, want %d", c.raw, got, c.want)
		}
		if (c.note == "") != (note == "") || !strings.Contains(note, c.note) {
			t.Errorf("parseResumeParallel(%q) note = %q, want it to contain %q", c.raw, note, c.note)
		}
	}
}
