package createpolicy

import (
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// Validate refuses a policy an operator reads once at start: a malformed bound,
// a shortest above longest, a default outside its own bounds, and a longest with
// no default (because the built-in `never` would be outside it).
func TestSleepPolicy_Validate(t *testing.T) {
	good := []SleepPolicy{
		{},
		{Default: "30m"},
		{Default: fleet.SleepNever},
		{Default: "30m", Shortest: "5m", Longest: "2h"},
		{Default: "0s", Shortest: "0s", Longest: "1h"},
		{Shortest: "5m"},
	}
	for _, p := range good {
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: Validate = %v, want nil", p, err)
		}
	}
	bad := []SleepPolicy{
		{Shortest: "5 minutes"},
		{Longest: "2 hours"},
		{Shortest: "2h", Longest: "1h"},
		{Default: "1m", Shortest: "5m"},
		{Default: "3h", Longest: "2h"},
		{Default: "sometimes"},
		{Longest: "2h"},
		{Default: fleet.SleepNever, Longest: "2h"},
	}
	for _, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("%+v: Validate = nil, want an error", p)
		}
	}
}

// Judge bounds a value a caller NAMED, and never judges empty (nobody said).
func TestSleepPolicy_Judge(t *testing.T) {
	bounded := SleepPolicy{Default: "30m", Shortest: "5m", Longest: "2h"}
	if err := bounded.Judge(""); err != nil {
		t.Errorf("empty: Judge = %v, want nil", err)
	}
	if err := bounded.Judge("30m"); err != nil {
		t.Errorf("inside: Judge = %v, want nil", err)
	}
	if err := bounded.Judge(fleet.SleepNever); err == nil {
		t.Error("never with a longest: Judge = nil, want out of bounds")
	}
	if err := bounded.Judge("1m"); err == nil {
		t.Error("shorter than shortest: Judge = nil, want out of bounds")
	}
	err := bounded.Judge("3h")
	if err == nil {
		t.Fatal("longer than longest: Judge = nil, want out of bounds")
	}
	if !strings.Contains(err.Error(), "2h") || !strings.Contains(err.Error(), "5m") {
		t.Errorf("out-of-bounds message %q, want it to name both bounds", err)
	}
	// A malformed value is out of bounds, not accepted.
	if err := bounded.Judge("banana"); err == nil {
		t.Error("malformed: Judge = nil, want out of bounds")
	}

	free := SleepPolicy{}
	if err := free.Judge(fleet.SleepNever); err != nil {
		t.Errorf("never with no bounds: Judge = %v, want nil", err)
	}
	if err := free.Judge("0s"); err != nil {
		t.Errorf("0s with no bounds: Judge = %v, want nil", err)
	}
}

// Bounds reads back in words, naming what the operator set and nothing more.
func TestSleepPolicy_Bounds(t *testing.T) {
	cases := map[SleepPolicy]string{
		{Shortest: "5m", Longest: "2h"}: "5m to 2h",
		{Shortest: "5m"}:                "at least 5m",
		{Longest: "2h"}:                 "at most 2h",
		{}:                              "any duration or never",
	}
	for p, want := range cases {
		if got := p.Bounds(); got != want {
			t.Errorf("%+v.Bounds() = %q, want %q", p, got, want)
		}
	}
}
