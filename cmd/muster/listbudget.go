package main

import (
	"fmt"
	"strings"
	"time"
)

// parseListBudget reads FLEET_OPENCODE_LIST_BUDGET (#549): how long one listing
// waits for one opencode server's status before answering from the last state it
// read and marking the machine's source degraded.
//
// It returns the bound to configure, zero for the driver's default, and a note to
// log when there is something to say. Unset and empty take the default (5s). A
// positive Go duration sets the bound. Anything else — zero, a negative one, a bare
// number, a word — is reported in note and ignored, so a typo leaves the 5s bound
// in force rather than making every listing degrade at once.
func parseListBudget(raw string) (d time.Duration, note string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, ""
	}
	v, err := time.ParseDuration(raw)
	if err != nil || v <= 0 {
		return 0, fmt.Sprintf("ignoring FLEET_OPENCODE_LIST_BUDGET=%q (want a positive duration like 5s)", raw)
	}
	return v, fmt.Sprintf("opencode listing read budget %s (#549)", v)
}
