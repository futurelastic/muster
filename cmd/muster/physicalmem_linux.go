//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
)

// osPhysicalMemoryBytes reads MemTotal from /proc/meminfo. On Linux that is the
// machine's physical memory; it is the same file the kernel itself reports from,
// and no exec is needed.
func osPhysicalMemoryBytes() (int64, bool) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || kb <= 0 {
			return 0, false
		}
		return kb * 1024, true
	}
	return 0, false
}
