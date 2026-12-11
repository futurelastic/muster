package main

import (
	"strings"
	"testing"
)

func TestParseMemoryLimit(t *testing.T) {
	old := physicalMemoryBytes
	defer func() { physicalMemoryBytes = old }()

	cases := []struct {
		name   string
		in     string
		phys   int64 // physical memory the stub reports
		physOK bool
		want   int64
		note   bool
	}{
		// #541: unset and empty take a quarter of physical memory, never below 1G.
		{"unset takes the default", "", 32 << 30, true, 8 << 30, true},
		{"empty takes the default", "  ", 32 << 30, true, 8 << 30, true},
		{"default never below the floor", "", 2 << 30, true, 1 << 30, true},
		// An unreadable physical memory leaves the bound off rather than guessing.
		{"unreadable physical memory", "", 0, false, 0, true},
		{"off", "off", 32 << 30, true, 0, true},
		{"zero", "0", 32 << 30, true, 0, true},
		// An explicit size wins, whether or not physical memory can be read.
		{"8G explicit", "8G", 0, false, 8 << 30, true},
		{"8GiB explicit", "8GiB", 0, false, 8 << 30, true},
		{"8gb explicit", "8gb", 0, false, 8 << 30, true},
		{"8192M explicit", "8192M", 0, false, 8 << 30, true},
		{"2G explicit", " 2G ", 0, false, 2 << 30, true},
		{"plain bytes", "1073741824", 0, false, 1 << 30, true},
		{"512M is under the floor", "512M", 32 << 30, true, 0, true},
		{"a word does not fall back to the default", "lots", 32 << 30, true, 0, true},
		{"negative", "-1G", 0, false, 0, true},
		{"not an integer", "8.5G", 0, false, 0, true},
		{"no number", "G", 0, false, 0, true},
		{"overflows", "99999999T", 0, false, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			physicalMemoryBytes = func() (int64, bool) { return c.phys, c.physOK }
			got, note := parseMemoryLimit(c.in)
			if got != c.want || (note != "") != c.note {
				t.Errorf("parseMemoryLimit(%q) = %d, %q; want %d, note=%v", c.in, got, note, c.want, c.note)
			}
		})
	}
}

func TestParseMemoryBudget(t *testing.T) {
	old := physicalMemoryBytes
	defer func() { physicalMemoryBytes = old }()

	cases := []struct {
		name   string
		in     string
		limit  int64
		phys   int64
		physOK bool
		want   int64
		note   string // a fragment the note must hold; empty means no note
	}{
		{"unset takes half of physical memory", "", 8 << 30, 32 << 30, true, 16 << 30, "default of 50%"},
		{"empty takes the default", "  ", 0, 32 << 30, true, 16 << 30, "default of 50%"},
		{"default never below the floor", "", 0, 1 << 30, true, 1 << 30, "default floor"},
		{"unreadable physical memory", "", 0, 0, false, 0, "no budget is in force"},
		{"off", "off", 8 << 30, 32 << 30, true, 0, "off"},
		{"zero", "0", 8 << 30, 32 << 30, true, 0, "off"},
		{"an explicit size wins", "64G", 8 << 30, 0, false, 64 << 30, "FLEET_OPENCODE_MEMORY_BUDGET (#554)"},
		{"under the floor", "512M", 0, 32 << 30, true, 0, "ignoring"},
		{"a word does not fall back to the default", "lots", 0, 32 << 30, true, 0, "ignoring"},
		{"negative", "-1G", 0, 0, false, 0, "ignoring"},
		{"smaller than the per-session limit says so", "4G", 8 << 30, 0, false, 4 << 30, "below the per-session limit"},
		{"the default smaller than the limit says so", "", 30 << 30, 32 << 30, true, 16 << 30, "below the per-session limit"},
		{"larger than the limit does not", "16G", 8 << 30, 0, false, 16 << 30, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			physicalMemoryBytes = func() (int64, bool) { return c.phys, c.physOK }
			got, note := parseMemoryBudget(c.in, c.limit)
			if got != c.want {
				t.Errorf("parseMemoryBudget(%q) = %d, want %d", c.in, got, c.want)
			}
			if c.note == "" {
				if strings.Contains(note, "below the per-session limit") {
					t.Errorf("note = %q, want no mention of the limit", note)
				}
			} else if !strings.Contains(note, c.note) {
				t.Errorf("note = %q, want it to hold %q", note, c.note)
			}
		})
	}
}
