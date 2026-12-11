package main

import (
	"fmt"
	"strconv"
	"strings"
)

// minMemoryLimit is the smallest bound FLEET_OPENCODE_MEMORY_LIMIT accepts. A runtime
// holds a few hundred megabytes when idle; a bound under a gigabyte would stop
// sessions that are only working.
const minMemoryLimit = int64(1) << 30

// physicalMemoryBytes reads the machine's physical memory in bytes and whether it
// could be read. It is a variable so a test can stub the read; the platform
// implementations live in physicalmem_*.go.
var physicalMemoryBytes = osPhysicalMemoryBytes

// defaultMemoryLimit is the bound applied when FLEET_OPENCODE_MEMORY_LIMIT is unset
// or empty (muster #541): a quarter of the machine's physical memory, never below the
// existing floor. The floored result says the quarter alone fell under the floor.
// Measured working runtimes hold a few GB and runaways 10–30 GB, so a quarter stops a
// runaway long before the service's own cgroup limit while leaving a working session
// alone.
func defaultMemoryLimit() (n int64, floored, ok bool) {
	total, read := physicalMemoryBytes()
	if !read || total <= 0 {
		return 0, false, false
	}
	n = total / 4
	if n < minMemoryLimit {
		n, floored = minMemoryLimit, true
	}
	return n, floored, true
}

// parseMemoryLimit reads FLEET_OPENCODE_MEMORY_LIMIT (muster #534, #541): the most
// resident memory one opencode session's runtime may hold before it is stopped, and
// started again by the next input. A number of bytes with an optional K, M, G or T
// suffix (powers of 1024, an optional trailing "B" or "iB": `8G`, `8192M`, `8GiB`).
//
// It returns the limit in bytes, zero for none, and a note to log when there is
// something to say. Unset and empty take the default: a quarter of physical memory,
// never below one gibibyte (muster #541); when physical memory cannot be read, no
// bound is set rather than a guessed one, and the note says so. `0` and `off` set none.
// An explicit size wins. Anything else that is not a size of at least one gibibyte is
// reported and ignored, so a typo leaves the sessions running rather than stopping
// them on a bound nobody wrote.
func parseMemoryLimit(raw string) (n int64, note string) {
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "":
		def, floored, ok := defaultMemoryLimit()
		if !ok {
			return 0, "opencode memory limit not set (FLEET_OPENCODE_MEMORY_LIMIT) and this machine's physical memory " +
				"could not be read, so no limit is in force"
		}
		if floored {
			return def, fmt.Sprintf("opencode memory limit %d MiB per session, the default floor (25%% of physical "+
				"memory is below 1 GiB) (FLEET_OPENCODE_MEMORY_LIMIT unset) (#541)", def>>20)
		}
		return def, fmt.Sprintf("opencode memory limit %d MiB per session, the default of 25%% of physical memory "+
			"(FLEET_OPENCODE_MEMORY_LIMIT unset) (#541)", def>>20)
	case "off", "0":
		return 0, "opencode memory limit off (FLEET_OPENCODE_MEMORY_LIMIT)"
	}
	n, ok := parseSize(raw)
	if !ok {
		return 0, fmt.Sprintf("ignoring FLEET_OPENCODE_MEMORY_LIMIT=%q (want a size like 8G or 8192M, or 0/off)", raw)
	}
	if n < minMemoryLimit {
		return 0, fmt.Sprintf("ignoring FLEET_OPENCODE_MEMORY_LIMIT=%q (the limit is at least 1G: a smaller one would stop "+
			"sessions that are only working)", raw)
	}
	return n, fmt.Sprintf("opencode memory limit %d MiB per session, from FLEET_OPENCODE_MEMORY_LIMIT (#534)", n>>20)
}

// parseSize reads a size: a number of bytes with an optional K, M, G or T suffix (powers
// of 1024, an optional trailing "B" or "iB"). It reports false for anything else,
// including zero, a negative number and one that overflows.
func parseSize(raw string) (int64, bool) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.TrimSuffix(strings.TrimSuffix(s, "IB"), "B")
	mult := int64(1)
	if s != "" {
		switch s[len(s)-1] {
		case 'K':
			mult = 1 << 10
		case 'M':
			mult = 1 << 20
		case 'G':
			mult = 1 << 30
		case 'T':
			mult = 1 << 40
		}
		if mult != 1 {
			s = s[:len(s)-1]
		}
	}
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || v <= 0 || v > (1<<62)/mult {
		return 0, false
	}
	return v * mult, true
}

// defaultMemoryBudget is the budget applied when FLEET_OPENCODE_MEMORY_BUDGET is unset
// or empty (muster #554): half of the machine's physical memory, never below the floor.
// Half leaves the rest to the kernel, the service and whatever else the machine runs.
func defaultMemoryBudget() (n int64, floored, ok bool) {
	total, read := physicalMemoryBytes()
	if !read || total <= 0 {
		return 0, false, false
	}
	n = total / 2
	if n < minMemoryLimit {
		n, floored = minMemoryLimit, true
	}
	return n, floored, true
}

// parseMemoryBudget reads FLEET_OPENCODE_MEMORY_BUDGET (muster #554): the most resident
// memory all the opencode sessions' runtimes may hold together. Over it, one session is
// stopped per sweep pass (the largest idle one first) and started again by its next
// input. It reads like FLEET_OPENCODE_MEMORY_LIMIT: unset and empty take half of
// physical memory (never below one gibibyte; none when physical memory cannot be read,
// and the note says so), `0` and `off` set none, a size of at least one gibibyte wins,
// and anything else is reported and ignored. limit is the per-session limit in force,
// only to say so when the budget is smaller than it: such a budget stops a session
// before the limit could.
func parseMemoryBudget(raw string, limit int64) (n int64, note string) {
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "":
		def, floored, ok := defaultMemoryBudget()
		if !ok {
			return 0, "opencode memory budget not set (FLEET_OPENCODE_MEMORY_BUDGET) and this machine's physical memory " +
				"could not be read, so no budget is in force"
		}
		why := "the default of 50% of physical memory"
		if floored {
			why = "the default floor (50% of physical memory is below 1 GiB)"
		}
		return def, fmt.Sprintf("opencode memory budget %d MiB across all sessions, %s (FLEET_OPENCODE_MEMORY_BUDGET unset) (#554)%s",
			def>>20, why, budgetBelowLimit(def, limit))
	case "off", "0":
		return 0, "opencode memory budget off (FLEET_OPENCODE_MEMORY_BUDGET)"
	}
	n, ok := parseSize(raw)
	if !ok {
		return 0, fmt.Sprintf("ignoring FLEET_OPENCODE_MEMORY_BUDGET=%q (want a size like 64G or 65536M, or 0/off)", raw)
	}
	if n < minMemoryLimit {
		return 0, fmt.Sprintf("ignoring FLEET_OPENCODE_MEMORY_BUDGET=%q (the budget is at least 1G: a smaller one would stop "+
			"sessions that are only working)", raw)
	}
	return n, fmt.Sprintf("opencode memory budget %d MiB across all sessions, from FLEET_OPENCODE_MEMORY_BUDGET (#554)%s",
		n>>20, budgetBelowLimit(n, limit))
}

func budgetBelowLimit(budget, limit int64) string {
	if limit > 0 && budget < limit {
		return fmt.Sprintf("; it is below the per-session limit of %d MiB, so one session can reach it alone", limit>>20)
	}
	return ""
}
