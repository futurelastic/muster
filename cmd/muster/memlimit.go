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

// parseMemoryLimit reads FLEET_OPENCODE_MEMORY_LIMIT (muster #534): the most resident
// memory one opencode session's runtime may hold before it is stopped, and started
// again by the next input. A number of bytes with an optional K, M, G or T suffix
// (powers of 1024, an optional trailing "B" or "iB": `8G`, `8192M`, `8GiB`).
//
// It returns the limit in bytes, zero for none, and a note to log when there is
// something to say. Absent, empty, `0` and `off` set none. Anything else that is not a
// size of at least one gibibyte is reported and ignored, so a typo leaves the sessions
// running rather than stopping them on a bound nobody wrote.
func parseMemoryLimit(raw string) (n int64, note string) {
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "":
		return 0, ""
	case "off", "0":
		return 0, "opencode memory limit off (FLEET_OPENCODE_MEMORY_LIMIT)"
	}
	s := strings.ToUpper(raw)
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
		return 0, fmt.Sprintf("ignoring FLEET_OPENCODE_MEMORY_LIMIT=%q (want a size like 8G or 8192M, or 0/off)", raw)
	}
	n = v * mult
	if n < minMemoryLimit {
		return 0, fmt.Sprintf("ignoring FLEET_OPENCODE_MEMORY_LIMIT=%q (the limit is at least 1G: a smaller one would stop "+
			"sessions that are only working)", raw)
	}
	return n, fmt.Sprintf("opencode memory limit %d MiB per session (#534)", n>>20)
}
