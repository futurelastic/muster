//go:build darwin

package main

import (
	"os/exec"
	"strconv"
	"strings"
)

// osPhysicalMemoryBytes asks sysctl for hw.memsize, macOS's count of installed
// physical memory. The command is given by absolute path because launchd's PATH
// need not carry /usr/sbin.
func osPhysicalMemoryBytes() (int64, bool) {
	out, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
