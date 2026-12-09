package main

import "testing"

func TestParseMemoryLimit(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		note bool
	}{
		{"", 0, false},
		{"off", 0, true},
		{"0", 0, true},
		{"8G", 8 << 30, true},
		{"8GiB", 8 << 30, true},
		{"8gb", 8 << 30, true},
		{"8192M", 8 << 30, true},
		{" 2G ", 2 << 30, true},
		{"1073741824", 1 << 30, true},
		{"512M", 0, true},      // under the floor
		{"-1G", 0, true},       // negative
		{"lots", 0, true},      // a word
		{"8.5G", 0, true},      // not an integer
		{"G", 0, true},         // no number
		{"99999999T", 0, true}, // overflows
	}
	for _, c := range cases {
		got, note := parseMemoryLimit(c.in)
		if got != c.want || (note != "") != c.note {
			t.Errorf("parseMemoryLimit(%q) = %d, %q; want %d, note=%v", c.in, got, note, c.want, c.note)
		}
	}
}
