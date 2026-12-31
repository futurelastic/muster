package createpolicy

import (
	"fmt"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
)

// This file is the operator's machine-wide bounds on how long a session's engine
// may stay idle before it is stopped (muster #1026; docs/adr/engine-sleep.md,
// decision 8). It is one key, `sleep`, not a per-`createPolicy` rule: a default
// is what a caller who did not ask is given, the route's value is judged against
// the SAME bounds, and the two are judged for a RUNNING session the rules can no
// longer re-match (an agent definition's name is not known by then). The awake
// limit (#1031) is per machine by nature and belongs in the same object.
//
// The three keys are the ADR's own words:
//
//	sleep: { "default": "30m", "shortest": "5m", "longest": "2h" }
//
// `default` is what a create that names no `sleepAfter` is given. `shortest` and
// `longest` are durations only, and bound every value a caller names. A bound
// means the bound: with `longest` set, `"never"` is out of bounds; with
// `shortest` above zero, so is `"0s"`. So with `longest` set, `default` must name
// a duration, or the start fails saying why — the built-in `never` would be
// outside.

// SleepPolicy is the `sleep` key of the machine configuration. The zero value is
// the shipped behaviour: no default (a create that names none is left to its
// driver), `shortest` zero, and no `longest`.
type SleepPolicy struct {
	// Default is what a create that names no `sleepAfter` is given. Empty means
	// the machine names none: the driver applies its own default (which is
	// `never`, unless it has one such as opencode's idle stop).
	Default fleet.SleepAfter
	// Shortest is the shortest duration a caller may name. Empty or `"0s"` is
	// zero: `"0s"` is accepted.
	Shortest fleet.SleepAfter
	// Longest is the longest duration a caller may name. Empty means no limit.
	Longest fleet.SleepAfter
}

// ShortestDuration is Shortest as a duration. The boolean is false only for a
// malformed value, which Validate refuses.
func (p SleepPolicy) ShortestDuration() (time.Duration, bool) {
	if p.Shortest == "" {
		return 0, true
	}
	d, err := time.ParseDuration(string(p.Shortest))
	if err != nil || d < 0 {
		return 0, false
	}
	return d, true
}

// LongestDuration is Longest as a duration, and whether a limit is set. The
// boolean is false for empty (no limit) and for a malformed value, which Validate
// refuses.
func (p SleepPolicy) LongestDuration() (time.Duration, bool) {
	if p.Longest == "" {
		return 0, false
	}
	d, err := time.ParseDuration(string(p.Longest))
	if err != nil || d < 0 {
		return 0, false
	}
	return d, true
}

// EffectiveDefault is what a create that names no sleep time is given, or empty
// when the machine names none. The built-in default is `never`, and this does not
// materialise it: the service passes an empty value to the driver when no default
// is configured, so a driver's own default (opencode's idle stop) still applies.
func (p SleepPolicy) EffectiveDefault() fleet.SleepAfter {
	return p.Default
}

// Validate judges the policy once, at start. A default outside the bounds, a
// `shortest` above `longest`, or either bound that is not a duration, stops the
// start with a message an operator reads once rather than a refusal every later
// create meets.
func (p SleepPolicy) Validate() error {
	if p.Shortest != "" {
		if _, ok := p.ShortestDuration(); !ok {
			return fmt.Errorf("sleep.shortest %q must be a duration like \"5m\"", string(p.Shortest))
		}
	}
	if p.Longest != "" {
		if _, ok := p.LongestDuration(); !ok {
			return fmt.Errorf("sleep.longest %q must be a duration like \"2h\"", string(p.Longest))
		}
	}
	shortest, longest := p.shortestOrZero(), p.longestOrZero()
	if p.Longest != "" && shortest > longest {
		return fmt.Errorf("sleep.shortest %s is longer than sleep.longest %s", p.Shortest, p.Longest)
	}
	if p.Default != "" {
		if err := p.validateDefault(); err != nil {
			return err
		}
	} else if p.Longest != "" {
		// No default named, but a longest is: the built-in `never` is outside, so
		// a create that names none could not be given anything. Refused at start.
		return fmt.Errorf("sleep.longest is set, so sleep.default must name a duration: the built-in default \"never\" would be outside the bound")
	}
	return nil
}

// validateDefault judges a named default against the bounds.
func (p SleepPolicy) validateDefault() error {
	shortest, longest := p.shortestOrZero(), p.longestOrZero()
	if p.Default == fleet.SleepNever {
		if p.Longest != "" {
			return fmt.Errorf("sleep.default %q is outside the bounds: with sleep.longest %s set, \"never\" is not allowed", string(p.Default), p.Longest)
		}
		return nil
	}
	d, err := time.ParseDuration(string(p.Default))
	if err != nil || d < 0 {
		return fmt.Errorf("sleep.default %q must be \"never\" or a duration like \"30m\"", string(p.Default))
	}
	if p.Shortest != "" && d < shortest {
		return fmt.Errorf("sleep.default %s is shorter than sleep.shortest %s", p.Default, p.Shortest)
	}
	if p.Longest != "" && d > longest {
		return fmt.Errorf("sleep.default %s is longer than sleep.longest %s", p.Default, p.Longest)
	}
	return nil
}

func (p SleepPolicy) shortestOrZero() time.Duration {
	d, _ := p.ShortestDuration()
	return d
}

func (p SleepPolicy) longestOrZero() time.Duration {
	d, _ := p.LongestDuration()
	return d
}

// Judge says whether a value a caller NAMED is inside the bounds. It returns nil
// when it is, and an error naming both bounds when it is not — the message a
// `sleep-out-of-bounds` refusal carries, because an API caller learns the bounds
// only from the refusal. Empty is not judged here: it means nobody said, and is
// the default's business.
func (p SleepPolicy) Judge(after fleet.SleepAfter) error {
	if after == "" {
		return nil
	}
	shortest, longest := p.shortestOrZero(), p.longestOrZero()
	if after == fleet.SleepNever {
		if p.Longest != "" {
			return fmt.Errorf(`sleepAfter "never" is out of bounds: with sleep.longest %s set, a duration between %s and %s is required`,
				p.Longest, p.shortestName(), p.Longest)
		}
		return nil
	}
	d, err := time.ParseDuration(string(after))
	if err != nil || d < 0 {
		// Shape is checked at the HTTP boundary; a value that arrives here malformed
		// is out of bounds rather than accepted.
		return fmt.Errorf("sleepAfter %q is not \"never\" or a duration", string(after))
	}
	if p.Shortest != "" && d < shortest {
		return fmt.Errorf("sleepAfter %s is shorter than the operator's sleep.shortest %s (a duration between %s and %s is required)",
			after, p.Shortest, p.Shortest, p.longestName())
	}
	if p.Longest != "" && d > longest {
		return fmt.Errorf("sleepAfter %s is longer than the operator's sleep.longest %s (a duration between %s and %s is required)",
			after, p.Longest, p.shortestName(), p.Longest)
	}
	return nil
}

// Bounds is the operator's bounds in words, for a `doctor` row or a log line.
func (p SleepPolicy) Bounds() string {
	shortest, longest := p.shortestName(), p.longestName()
	switch {
	case p.Shortest != "" && p.Longest != "":
		return shortest + " to " + longest
	case p.Shortest != "":
		return "at least " + shortest
	case p.Longest != "":
		return "at most " + longest
	default:
		return "any duration or never"
	}
}

// Describe is the whole policy in words, for a log line. It never names a secret
// and is cheap to call.
func (p SleepPolicy) Describe() string {
	parts := []string{"default " + p.defaultName(), "bounds " + p.Bounds()}
	return strings.Join(parts, ", ")
}

func (p SleepPolicy) defaultName() string {
	if p.Default == "" {
		return "the runtime's own (never)"
	}
	return string(p.Default)
}

func (p SleepPolicy) shortestName() string {
	if p.Shortest == "" {
		return "0s"
	}
	return string(p.Shortest)
}

func (p SleepPolicy) longestName() string {
	if p.Longest == "" {
		return "no limit"
	}
	return string(p.Longest)
}
