package slicetest

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// RealGate is the variable that lets a test use this host's own user manager.
// Such a test makes real scopes, so no default run has it.
const RealGate = "FLEET_SLICE_INTEGRATION"

// Real skips unless the gate is set on a Linux host, and returns a slice name no
// other run and no installed service uses. The slice is stopped when the test
// ends, which ends anything the test left running in it; a stop that fails fails
// the test rather than leaving the slice behind unnoticed.
func Real(t testing.TB) string {
	t.Helper()
	if os.Getenv(RealGate) != "1" {
		t.Skip("set " + RealGate + "=1 to run against this host's user systemd manager")
	}
	if runtime.GOOS != "linux" {
		t.Skip("slices exist on Linux only")
	}
	// The launcher's own busEnv rule (internal/sessionslice), repeated here
	// because importing it would be a test import cycle: a user manager needs a
	// bus address, and with neither variable set `systemctl --user` cannot find
	// one. It is set for the whole test, not only the stop, so the tests that call
	// systemctl themselves (limitScope, the unit-file test) get it too. Cleanups
	// run in reverse, so the variable is still set when the stop below runs.
	if os.Getenv("XDG_RUNTIME_DIR") == "" && os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Setenv("XDG_RUNTIME_DIR", "/run/user/"+strconv.Itoa(os.Getuid()))
	}
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	name := "musterit" + hex.EncodeToString(buf[:]) + ".slice"
	t.Cleanup(func() {
		out, err := exec.Command("systemctl", "--user", "stop", name).CombinedOutput()
		if err != nil {
			t.Errorf("stopping slice %s: %v: %s", name, err, strings.TrimSpace(string(out)))
		}
	})
	return name
}

// GroupOf is the cgroup v2 path of the process pid.
func GroupOf(t testing.TB, pid string) string {
	t.Helper()
	raw, err := os.ReadFile("/proc/" + pid + "/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	return Group(string(raw))
}

// Group reads the cgroup v2 path out of a /proc/<pid>/cgroup text.
func Group(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			return rest
		}
	}
	return ""
}
