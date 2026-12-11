package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// defaultResumeGap is how long a restart waits after starting one session's runtime
// before the same slot starts the next (muster #554). One machine that restarted its
// service five times in an afternoon relaunched 49 sessions as fast as it could and
// went from a load of 11 to 32; two seconds a slot turns that into a trickle for a
// start's worth of a minute or so, and costs a machine with a handful of sessions
// almost nothing.
const defaultResumeGap = 2 * time.Second

// parseResumeGap reads FLEET_OPENCODE_RESUME_GAP: the wait after each runtime a restart
// starts. Unset and empty take defaultResumeGap; `0` and `off` start every session as
// fast as the parallel bound allows; a positive Go duration sets the wait. Anything
// else is reported in note and ignored, so a typo leaves the default pacing in force
// and does not turn it off.
func parseResumeGap(raw string) (d time.Duration, note string) {
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "":
		return defaultResumeGap, ""
	case "off", "0":
		return 0, "opencode restart pacing off (FLEET_OPENCODE_RESUME_GAP)"
	}
	v, err := time.ParseDuration(raw)
	if err != nil || v <= 0 {
		return defaultResumeGap, fmt.Sprintf("ignoring FLEET_OPENCODE_RESUME_GAP=%q (want a duration like 2s, or 0/off)", raw)
	}
	return v, fmt.Sprintf("opencode restart pacing: %s after each runtime started (#554)", v)
}

// parseResumeParallel reads FLEET_OPENCODE_RESUME_PARALLEL: how many runtimes a restart
// may be starting at once. Unset and empty return zero, the driver's default; a
// positive whole number sets it; anything else is reported in note and ignored.
func parseResumeParallel(raw string) (n int, note string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, ""
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, fmt.Sprintf("ignoring FLEET_OPENCODE_RESUME_PARALLEL=%q (want a whole number of at least 1)", raw)
	}
	return v, fmt.Sprintf("opencode restart starts up to %d runtimes at once (#554)", v)
}
