//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #704: a tool server that needs a few seconds to start, against the REAL
// runtimes. 1.19.6 holds its answer until the server has connected; 2.6.6 answers
// `pending` at once, so the check has to wait for it by time. Opt-in like the
// rest of the family:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//	FLEET_OPENCODE_V1_BIN=<path>     a 1.19.x binary, for the move between lines

const slowToolServerDelay = 5 * time.Second

// slowToolServers is the `__mcp` tool server behind a shell that sleeps first.
func slowToolServers(t *testing.T) OperatorToolServers {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`sleep %d; exec "$0" "$@"`, int(slowToolServerDelay.Seconds()))
	argv, err := json.Marshal([]string{"/bin/sh", "-c", script, exe, "__mcp", t.TempDir() + "/mcp-report"})
	if err != nil {
		t.Fatal(err)
	}
	defs, err := ParseOperatorToolServers(json.RawMessage(`{"slowsrv":{"type":"local","command":` + string(argv) + `}}`))
	if err != nil {
		t.Fatalf("parsing the operator tool server: %v", err)
	}
	return defs
}

// slowToolServerSession creates a session on createBin with the slow server, stops
// the service, starts it again on relaunchBin over the same state, and requires
// the session to have come back with the server.
func slowToolServerSession(t *testing.T, createBin, relaunchBin string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	state := t.TempDir()
	open := func(bin string) *Driver {
		return newStateDriver(t, state, WithBinary(bin), WithProviders([]string{builtinProvider}),
			WithAdoption(false), WithOperatorToolServers(slowToolServers(t)))
	}
	d := open(createBin)
	started := time.Now()
	sess, err := d.Create(ctx, testReq, "slow-tool-server", fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	if err != nil {
		_ = d.Shutdown()
		t.Fatalf("a create whose tool server needs %s was refused after %s: %v", slowToolServerDelay, time.Since(started), err)
	}
	t.Logf("create took %s", time.Since(started))
	if err := d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	started = time.Now()
	d2 := open(relaunchBin)
	defer func() { _ = d2.Shutdown() }()
	t.Logf("relaunch took %s", time.Since(started))
	known, ok := d2.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after the restart")
	}
	if got := d2.phaseOf(known.srv); got != phaseRunning {
		t.Fatalf("phase after the restart = %d, want running%s", got, whyNotRunning(known))
	}
	if len(known.srv.toolServers) == 0 {
		t.Fatal("the relaunched session carries no tool server, so its check passed vacuously")
	}
	if _, err := d2.Close(ctx, testReq, sess.SessionRef); err != nil {
		t.Fatalf("closing the relaunched session: %v", err)
	}
}

func TestV2Wire_ASlowToolServerIsWaitedForAtCreateAndRelaunch(t *testing.T) {
	bin := requireV2Probe(t)
	slowToolServerSession(t, bin, bin)
}

func TestV2Wire_ASessionWithASlowToolServerSurvivesTheMoveFrom1x(t *testing.T) {
	bin := requireV2Probe(t)
	slowToolServerSession(t, requireV1Probe(t), bin)
}

// A server that never answers its handshake is refused, within the request's own
// deadline, and retryable: the service cannot tell it from a slow one (muster
// #764). It reads its input and ends with it, so that the test leaves no
// process behind: 2.6.6 does not end a tool server that ignores its input.
func TestV2Wire_AToolServerThatNeverAnswersIsRefused(t *testing.T) {
	bin := requireV2Probe(t)
	defs, err := ParseOperatorToolServers(json.RawMessage(
		`{"hungsrv":{"type":"local","command":["/bin/sh","-c","while read -r line; do :; done"]}}`))
	if err != nil {
		t.Fatalf("parsing the operator tool server: %v", err)
	}
	d := newStateDriver(t, t.TempDir(), WithBinary(bin), WithProviders([]string{builtinProvider}),
		WithAdoption(false), WithOperatorToolServers(defs))
	defer func() { _ = d.Shutdown() }()
	started := time.Now()
	_, err = d.Create(context.Background(), testReq, "hung-tool-server", fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	took := time.Since(started)
	t.Logf("refused after %s: %v", took, err)
	if !isToolServerTimeout(err) || !strings.Contains(err.Error(), "hungsrv") ||
		!strings.Contains(err.Error(), "still reports it pending after waiting") {
		t.Fatalf("Create = %v, want the time-out refusal naming hungsrv as pending", err)
	}
	if took >= defaultDeadlineMs*time.Millisecond {
		t.Errorf("the refusal took %s, past the request's deadline", took)
	}
}

// muster #763: a tool server that ignores its closed input leaves no process
// behind once its session is gone — whether the session was refused at create or
// stopped later. It is not enough for the sweep to match by environment or by a
// scoped directory on the command line: a real 2.6.6 tool server hides both, so
// what ends it is the parent link to its engine, read before the engine is
// stopped (the fix under test).
//
// Two shapes of the tool server, because the fix must reach both: one started
// through the system shell, which carries the session's scoped environment, and
// one started with no environment at all (`env -i`), which nothing but the
// parent link names. And two ways a session ends: a create refused because the
// server never answers, and an ordinary stop of a running session.
//
// Opt-in like the rest of the family (see the file header). It needs the real
// runtime because only the real runtime starts the tool server the way the
// finding recorded; a Linux work machine without the binary skips it.
func TestV2Wire_AToolServerThatIgnoresItsInputDoesNotOutliveItsSession(t *testing.T) {
	bin := requireV2Probe(t)
	for _, variant := range []struct {
		name  string
		noEnv bool
	}{
		{"system_shell", false},
		{"no_environment", true},
	} {
		variant := variant
		t.Run("refused_create/"+variant.name, func(t *testing.T) {
			refusedToolServerLeavesNothing(t, bin, variant.name, variant.noEnv)
		})
		t.Run("normal_stop/"+variant.name, func(t *testing.T) {
			stoppedToolServerLeavesNothing(t, bin, variant.name, variant.noEnv)
		})
	}
}

const toolServerMarkerPrefix = "muster763-"

// refusedToolServerLeavesNothing starts a session whose tool server never
// answers, finds the server and its own long-lived child while the create is
// still waiting, and requires both gone once the create is refused.
func refusedToolServerLeavesNothing(t *testing.T, bin, name string, noEnv bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	d, marker, root := sweepToolServerDriver(t, bin, name, noEnv, true)
	defer func() { _ = d.Shutdown() }()

	created := make(chan error, 1)
	go func() {
		_, err := d.Create(ctx, testReq, "refused-"+name, fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
		created <- err
	}()

	shell, grand := findToolServer(t, marker)
	watch := recordToolServer(t, root, shell, grand, "refused_create/"+name, noEnv)

	if err := <-created; !isToolServerTimeout(err) {
		t.Fatalf("Create = %v, want the tool-server time-out refusal", err)
	}
	watch.assertGone(t)
}

// stoppedToolServerLeavesNothing starts a session whose tool server answers, then
// ignores its closed input and keeps a long-lived child, and requires both gone
// once the session is stopped.
func stoppedToolServerLeavesNothing(t *testing.T, bin, name string, noEnv bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	d, marker, root := sweepToolServerDriver(t, bin, name, noEnv, false)
	defer func() { _ = d.Shutdown() }()

	sess, err := d.Create(ctx, testReq, "running-"+name, fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	shell, grand := findToolServer(t, marker)
	watch := recordToolServer(t, root, shell, grand, "normal_stop/"+name, noEnv)

	if _, err := d.Close(ctx, testReq, sess.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
	watch.assertGone(t)
}

// sweepToolServerDriver builds a driver with the sweep ON and a `local` tool server
// that runs hangToolServerScript. refused controls whether it answers: a
// refused server is never told to answer, so a create that needs it is refused.
func sweepToolServerDriver(t *testing.T, bin, name string, noEnv, refused bool) (*Driver, string, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "mcp-report")
	marker := fmt.Sprintf("%s%d-%s", toolServerMarkerPrefix, os.Getpid(), name)
	// The environment fact is what a tool server can hide (env -i empties it), so
	// the script must not itself carry ` PATH=` or ` HOME=`: envHidden reads either
	// as "the environment is shown".
	script := hangToolServerScript(marker, !refused)
	base := []string{"/bin/sh", "-c", script, exe, report}
	command := base
	if noEnv {
		command = append([]string{"/usr/bin/env", "-i"}, base...)
	}
	argv, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	defs, err := ParseOperatorToolServers(json.RawMessage(`{"srv763":{"type":"local","command":` + string(argv) + `}}`))
	if err != nil {
		t.Fatalf("parsing the operator tool server: %v", err)
	}
	state := t.TempDir()
	_, root := stateLayout(state)
	d := newStateDriver(t, state, WithBinary(bin), WithProviders([]string{builtinProvider}),
		WithAdoption(false), withStraySweep(), WithOperatorToolServers(defs))
	return d, marker, root
}

// hangToolServerScript is the tool server: a shell that ignores SIGTERM, names
// itself with a comment (marker), starts the probe MCP server in the background
// when it must answer its handshake, starts one numbered sleep it will outlive
// the session with, and then loops. The numbered sleep's number is derived from
// the shell's own pid, so the shell's command line never holds the number the
// test searches the sleep by — only the parent link joins the two.
//
// The probe is started with the shell's own input on fd 3, not with a bare `&`:
// a non-interactive shell gives a background command /dev/null as its input, so
// the probe would see EOF before the engine's handshake ever arrives and the
// session would never come up (`Create` refused after the deadline, muster #763
// rework 1). `exec 3<&0` dups the shell's stdin — the session's pipe — and the
// redirect hands that to the probe; the shell does not read stdin itself.
func hangToolServerScript(marker string, answers bool) string {
	var b strings.Builder
	b.WriteString("trap '' TERM\n")
	b.WriteString("# " + marker + "\n")
	if answers {
		b.WriteString("exec 3<&0\n")
		b.WriteString("\"$0\" \"__mcp\" \"$1\" <&3 &\n")
		b.WriteString("exec 3<&-\n")
	}
	b.WriteString("/bin/sleep $((200000 + $$)) &\n")
	b.WriteString("while :; do /bin/sleep 1; done\n")
	return b.String()
}

// findToolServer waits for the tool server's shell (named by marker) and its
// numbered sleep, and registers a kill of each with the test as soon as either is
// found, so a failing case still leaves nothing behind.
func findToolServer(t *testing.T, marker string) (shell, grand int) {
	t.Helper()
	shell = awaitToolServerShell(t, marker)
	cleanupPids(t, shell)
	grand = awaitToolServerGrand(t, shell)
	cleanupPids(t, grand)
	return shell, grand
}

// awaitToolServerShell waits for exactly one process whose command line holds
// marker. The marker is the shell's own comment, so the match is the tool server.
func awaitToolServerShell(t *testing.T, marker string) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if pids := pgrepPids(marker); len(pids) == 1 {
			return pids[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("a tool server named %q never appeared", marker)
	return 0
}

// awaitToolServerGrand waits for the numbered sleep the tool server started, the
// number taken from the shell's pid as hangToolServerScript computes it.
func awaitToolServerGrand(t *testing.T, shell int) int {
	t.Helper()
	want := fmt.Sprintf("sleep %d", 200000+shell)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if pids := pgrepPids(want); len(pids) > 0 {
			return pids[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the tool server %d started no numbered sleep (%q)", shell, want)
	return 0
}

// pgrepPids returns the pids whose full command line matches pattern, empty when
// none (pgrep exits non-zero then).
func pgrepPids(pattern string) []int {
	out, err := exec.Command("pgrep", "-f", pattern).Output()
	if err != nil {
		return nil
	}
	var pids []int
	for _, field := range strings.Fields(string(out)) {
		if pid, err := strconv.Atoi(field); err == nil && pid > 1 {
			pids = append(pids, pid)
		}
	}
	return pids
}

// observedProc is a process recorded by pid and start time, so a later check is
// not fooled by the pid being reused.
type observedProc struct {
	pid   int
	start string
}

// toolServerWatch is the pair a case recorded and must find gone.
type toolServerWatch struct {
	shell observedProc
	grand observedProc
}

// recordToolServer reads the tool server's environment once (for the log, and so
// no_environment is required to read hidden), then records the shell and its
// child by pid and start time.
func recordToolServer(t *testing.T, root string, shell, grand int, label string, wantHidden bool) toolServerWatch {
	t.Helper()
	reading := readToolEnv(root, shell)
	t.Logf("%s: tool-server-environment=%s", label, reading)
	if wantHidden && reading != "hidden" {
		t.Errorf("%s: the tool server's environment reads %q; the env -i case must show none", label, reading)
	}
	return toolServerWatch{
		shell: observeProc(t, label, "the tool server", shell),
		grand: observeProc(t, label, "the tool server's child", grand),
	}
}

func observeProc(t *testing.T, label, what string, pid int) observedProc {
	t.Helper()
	e, ok := entryOf(pid)
	if !ok {
		t.Fatalf("%s: %s %d is not running", label, what, pid)
	}
	return observedProc{pid: pid, start: e.start}
}

// assertGone requires both recorded processes to be gone, or to have had their
// pid reused by another process, within a bound.
func (w toolServerWatch) assertGone(t *testing.T) {
	t.Helper()
	remaining := []observedProc{w.shell, w.grand}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var left []observedProc
		for _, p := range remaining {
			if e, ok := entryOf(p.pid); ok && e.start == p.start {
				left = append(left, p)
			}
		}
		remaining = left
		if len(remaining) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, p := range remaining {
		t.Errorf("process %d (start %s) outlived its session", p.pid, p.start)
	}
}

// readToolEnv is one reading of a process's environment: "visible" when a scoped
// directory can be matched from what the process holds, "hidden" when it holds no
// PATH or HOME, else "unmarked".
func readToolEnv(root string, pid int) string {
	if _, ok := inspectStray(pid, root, ""); ok {
		return "visible"
	}
	if envReadsHidden(pid) {
		return "hidden"
	}
	return "unmarked"
}

// envReadsHidden reports whether the platform can read the process and finds no
// PATH or HOME in it. A process the platform cannot read is not called hidden.
func envReadsHidden(pid int) bool {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("ps", "-ww", "-E", "-p", strconv.Itoa(pid), "-o", "command=").Output()
		if err != nil {
			return false
		}
		return envHidden(string(out))
	case "linux":
		env, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
		if err != nil {
			return false
		}
		return len(env) == 0
	}
	return false
}

// cleanupPids registers a kill of each pid with the test, so a case that fails
// before its gone-check still removes what it named. pid 0 or 1 is never killed:
// killProc(0) signals this process's own group.
func cleanupPids(t *testing.T, pids ...int) {
	t.Cleanup(func() {
		for _, pid := range pids {
			if pid > 1 {
				_ = killProc(pid)
			}
		}
	})
}
