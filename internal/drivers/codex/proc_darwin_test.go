package codex

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// How the shared tests look at processes on macOS, from outside every session.

func init() {
	asTool["__hidden"] = func([]string) { time.Sleep(time.Hour) }
	// Prints the arguments and the environment of a process, as the system gives them.
	asTool["__procargs"] = func(args []string) {
		pid, _ := strconv.Atoi(args[0])
		raw, err := procArgs(pid)
		if err != nil {
			fmt.Fprintln(os.Stderr, "sysctl:", err) // "operation not permitted"
			syscall.Exit(1)
		}
		fmt.Println(strings.ReplaceAll(string(raw), "\x00", "\n"))
		syscall.Exit(0)
	}
}

func procArgs(pid int) ([]byte, error) {
	const sysctl, ctlKern, kernProcargs2 = 202, 1, 49
	mib, raw := [3]int32{ctlKern, kernProcargs2, int32(pid)}, make([]byte, 1<<20)
	size := uintptr(len(raw))
	_, _, e := syscall.Syscall6(sysctl, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(unsafe.Pointer(&raw[0])), uintptr(unsafe.Pointer(&size)), 0, 0)
	if e != 0 {
		return nil, e
	}
	return raw[:size], nil
}

// readsOfAProcess are the ways to read another process. Outside, this one does.
func readsOfAProcess(t *testing.T, r *rig, pid, _ string) map[string]string {
	t.Helper()
	program := r.pkg + "/" + serverProgram
	if out, err := exec.Command(program, "__procargs", pid).Output(); err != nil || !strings.Contains(string(out), "CODEX_HOME=") {
		t.Fatalf("the environment cannot be read from outside either, so nothing is proved: %v", err)
	}
	return map[string]string{"read the other's environment": program + " __procargs " + pid}
}

type proc struct {
	pid   int
	start string
}

func isHidden(int) bool { return true } // nothing is looked for by what a process shows

// procOf is the process with this id, if one runs, with the start time a keeper gives it.
func procOf(pid int) (proc, bool) {
	cmd := exec.Command("/bin/ps", "-o", "stat=,lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = []string{"TZ=UTC", "LC_ALL=C"}
	out, _ := cmd.Output()
	f := strings.Fields(string(out))
	if len(f) != 6 || strings.HasPrefix(f[0], "Z") {
		return proc{}, false
	}
	at, err := time.Parse("Mon Jan 2 15:04:05 2006", strings.Join(f[1:], " "))
	return proc{pid, at.UTC().Format(time.RFC3339)}, err == nil
}

func (p proc) runs() bool {
	now, ok := procOf(p.pid)
	return ok && now == p
}

// usesSeat: the driver looks for nothing by the seat here.
func usesSeat(int, string) bool { return false }

func commandLines(t *testing.T) map[int][2]string {
	t.Helper()
	raw, err := exec.Command("/bin/ps", "-axww", "-U", strconv.Itoa(os.Getuid()), "-o", "pid=,stat=,command=").Output()
	must(t, err)
	out := map[int][2]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || strings.HasPrefix(f[1], "Z") {
			continue
		}
		pid, _ := strconv.Atoi(f[0])
		if pid <= 1 || pid == os.Getpid() {
			continue
		}
		env, _ := procArgs(pid)
		out[pid] = [2]string{strings.Join(f[2:], " "), string(env)}
	}
	return out
}
