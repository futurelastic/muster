package codex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// How the shared tests look at processes on Linux: proc and its runs are the driver's.

func init() {
	// A process whose /proc entries this user cannot read.
	asTool["__hidden"] = func([]string) {
		const prSetDumpable = 4
		if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); e != 0 {
			syscall.Exit(1)
		}
		time.Sleep(time.Hour)
	}
}

func isHidden(pid int) bool {
	_, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	return errors.Is(err, fs.ErrPermission)
}

// readsOfAProcess are the ways to read another process, or a seat through it.
func readsOfAProcess(_ *testing.T, _ *rig, pid, seat string) map[string]string {
	return map[string]string{
		"read it through the other's process": "cat /proc/" + pid + "/root" + seat + "/codex/auth.json",
		"read the other's environment":        "cat /proc/" + pid + "/environ",
	}
}

func procOf(pid int) (proc, bool) {
	st, ok := readStat(pid)
	return st.proc, ok
}

// commandLines is this user's processes, each with its command and its environment.
func commandLines(t *testing.T) map[int][2]string {
	t.Helper()
	all, err := processes()
	must(t, err)
	out := map[int][2]string{}
	for pid := range all {
		base := filepath.Join("/proc", strconv.Itoa(pid))
		cmd, _ := os.ReadFile(filepath.Join(base, "cmdline"))
		env, _ := os.ReadFile(filepath.Join(base, "environ"))
		out[pid] = [2]string{strings.ReplaceAll(string(cmd), "\x00", " "), string(env)}
	}
	return out
}
