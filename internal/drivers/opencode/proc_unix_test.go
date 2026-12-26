//go:build unix

package opencode

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// alive reports whether a process with this pid exists.
func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// killProc kills one process outright.
func killProc(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }

// killGroupOf kills a process group led by pid, ignoring one already gone.
func killGroupOf(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }

// shellCommand is the shell a tool the session ran would use.
func shellCommand(cmd string) *exec.Cmd { return exec.Command("/bin/sh", "-c", cmd) }

// longSleeper is a long-lived process found through the PATH the driver built.
func longSleeper() *exec.Cmd { return exec.Command("sleep", "600") }

// detachedStray is a long-lived process in a session of its own, so no process
// group stop of whatever started it reaches it (muster #405). It is the test
// binary acting as the program (TestMain, "__stray").
func detachedStray() *exec.Cmd {
	exe, _ := os.Executable()
	cmd := exec.Command(exe, "__stray")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// descendantStray is the command for a process that will start a grandchild of
// its own and linger, both with NO environment and in a session of their own
// (muster #763). It is the test binary re-exec'd as "__descendant"; pidfile is
// where that process writes the grandchild's pid. It stands in for a tool server
// the engine started that ignores its closed input and hides its environment, so
// nothing but the parent link names it at a stop.
func descendantStray(pidfile string) *exec.Cmd {
	exe, _ := os.Executable()
	cmd := exec.Command(exe, "__descendant", pidfile)
	// An empty, non-nil environment: the child inherits nothing, so the
	// environment fact cannot match it.
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// runDescendantStray is what the re-exec'd test binary runs for "__descendant"
// (muster #763): it starts a grandchild ("__stray") with no environment and in a
// session of its own, writes the grandchild's pid to pidfile, and then lingers
// until it is killed. Neither process is reachable by a process-group stop or by
// the environment sweep; the stop finds them by the parent link alone.
func runDescendantStray(pidfile string) {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "descendant:", err)
		os.Exit(1)
	}
	grand := exec.Command(exe, "__stray")
	grand.Env = []string{}
	grand.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := grand.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "descendant:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(grand.Process.Pid)), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "descendant:", err)
	}
	go func() { _ = grand.Wait() }()
	time.Sleep(10 * time.Minute)
	os.Exit(0)
}

// detachedCommand is a tool command string that starts a program in a session of
// its own, as a browser a tool launched would be. Linux has setsid(1) for this,
// macOS does not, so the platform's own call — the test binary re-execs itself as
// "__detached", which sets Setsid on the child — is what keeps the detached case
// of the tool-process tests portable (muster #704 finding 5). The words are
// quoted for /bin/sh, since the command runs through the runtime's shell.
func detachedCommand(program string, args ...string) string {
	exe, _ := os.Executable()
	words := []string{shQuote(exe), "__detached", shQuote(program)}
	for _, a := range args {
		words = append(words, shQuote(a))
	}
	return strings.Join(words, " ")
}

// platformDetach is what the re-exec'd test binary runs for "__detached": it
// starts the program in a session of its own and returns at once, leaving the
// program reparented rather than a child of the runtime's shell.
func platformDetach(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "__detached: no program")
		os.Exit(2)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "detach:", err)
		os.Exit(1)
	}
	fmt.Println("detached")
	os.Exit(0)
}

// shQuote wraps a word in single quotes for /bin/sh, so a path with spaces or an
// apostrophe survives the shell the runtime's tool runs.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// platformSessionEnv are the variables a session also receives on this
// platform, beyond the ones every platform scopes. TMPPREFIX is zsh's (#484).
var platformSessionEnv = []string{"TMPPREFIX"}

// absToolsDir is an absolute directory outside any home, for a runtime path.
func absToolsDir() string { return "/opt/tools/bin" }

// simulateCrash makes the driver's servers survive it as they would a crash of
// the service: on Unix a process group outlives its parent, so nothing to do.
func simulateCrash(d *Driver) {}
