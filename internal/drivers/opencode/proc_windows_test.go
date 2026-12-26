//go:build windows

package opencode

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/futurelastic/muster/internal/procgroup"
)

// alive reports whether a process with this pid exists and has not exited.
func alive(pid int) bool { return procgroup.Alive(pid) }

// killProc kills one process outright.
func killProc(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// killGroupOf has no process group to address here; it kills the process.
func killGroupOf(pid int) { _ = killProc(pid) }

// shellCommand is the shell a tool the session ran would use.
func shellCommand(cmd string) *exec.Cmd { return exec.Command("cmd.exe", "/c", cmd) }

// longSleeper is a long-lived process found through the PATH the driver built:
// ping.exe lives in the system directory, which is on that PATH.
func longSleeper() *exec.Cmd { return exec.Command("ping", "-n", "600", "127.0.0.1") }

// detachedStray is the test binary acting as a long-lived program; Windows has no
// process that leaves a job to model (muster #405).
func detachedStray() *exec.Cmd {
	exe, _ := os.Executable()
	return exec.Command(exe, "__stray")
}

// descendantStray is the command for a process that starts a grandchild and
// lingers, both with NO environment (muster #763). Windows has no session to
// leave, so it is the test binary re-exec'd as "__descendant" with an empty
// environment; pidfile is where it writes the grandchild's pid.
func descendantStray(pidfile string) *exec.Cmd {
	exe, _ := os.Executable()
	cmd := exec.Command(exe, "__descendant", pidfile)
	cmd.Env = []string{}
	return cmd
}

// runDescendantStray is what the re-exec'd test binary runs for "__descendant"
// (muster #763): it starts a grandchild ("__stray") with no environment, writes
// the grandchild's pid to pidfile, and then waits until it is killed. Windows has
// no setsid, so neither process leaves a group to model; the parent link is what
// the stop uses.
func runDescendantStray(pidfile string) {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "descendant:", err)
		os.Exit(1)
	}
	grand := exec.Command(exe, "__stray")
	grand.Env = []string{}
	if err := grand.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "descendant:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(grand.Process.Pid)), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "descendant:", err)
	}
	_ = grand.Wait()
	os.Exit(0)
}

// detachedCommand starts the program in the tool's own group: Windows has no
// setsid(1), and no process that leaves a job to model (muster #405), so the
// detached case is not distinct here (muster #704 finding 5). It still returns a
// command so the Unix-only tests compile this file the same way.
func detachedCommand(program string, args ...string) string {
	words := append([]string{program}, args...)
	return strings.Join(words, " ")
}

// platformDetach runs the program for the "__detached" re-exec. Windows has no
// session to leave, so it just runs it and waits.
func platformDetach(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "__detached: no program")
		os.Exit(2)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	_ = cmd.Run()
	os.Exit(0)
}

// platformSessionEnv are the variables a session also receives on this
// platform, beyond the ones every platform scopes.
var platformSessionEnv = []string{
	"USERPROFILE", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP",
	"SYSTEMROOT", "WINDIR", "SYSTEMDRIVE", "COMSPEC", "PATHEXT",
}

// absToolsDir is an absolute directory outside any profile, for a runtime path.
func absToolsDir() string { return `C:\opt\tools\bin` }

// simulateCrash makes the driver's servers go away as they do when the service
// dies. Each server is in a kill-on-close Job Object whose handle belongs to
// the service, so a crash closes it; closing it here, without Kill, is exactly
// that. It is also why reaping a stale server is a no-op on Windows.
func simulateCrash(d *Driver) {
	d.mu.Lock()
	servers := make([]*server, 0, len(d.live))
	for s := range d.live {
		servers = append(servers, s)
	}
	d.mu.Unlock()
	for _, s := range servers {
		if s.proc != nil {
			_ = s.proc.group.Close()
		}
	}
}
