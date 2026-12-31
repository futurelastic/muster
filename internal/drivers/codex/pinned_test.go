//go:build linux || darwin

package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
)

// pinnedPackage names the unpacked package of the pinned release. Without it the tests
// of the real server are skipped; the macOS workflow has it.
const pinnedPackage = "MUSTER_CODEX_PACKAGE"

// pinnedServer starts the real server as a session's is started: the driver's own seat,
// settings, environment, sandbox and keeper. Nobody is signed in, so it starts a thread
// and runs commands, and no turn. run has it run a command, confined as a tool is.
func pinnedServer(t *testing.T, cwd string) (run func(command string) string) {
	t.Helper()
	pkg := os.Getenv(pinnedPackage)
	if pkg == "" {
		t.Skip(pinnedPackage + " names no package")
	}
	_, cfg := sessionRig(t)
	cfg.Package = sandbox.ResolvePath(pkg)
	d := open(t, cfg)
	sup, why := d.lookAtHost()
	if sup == nil {
		t.Fatal(why)
	}
	spec := in(cwd)
	g, err := d.checkGrants(spec, sup)
	must(t, err)
	key := newSeatID()
	seatDir, dir := d.seats.seatDir(newSeatID()), d.sessionDir(key)
	keeperDir := filepath.Join(dir, keeperName)
	must(t, os.MkdirAll(seatDir, 0o700))
	must(t, emptySeat(t.Context(), seatDir, d.seats.remove))
	must(t, writeSettings(seatDir, g.cwd, nil))
	must(t, os.MkdirAll(keeperDir, 0o700))
	program, err := d.guard.CopyTo(filepath.Join(dir, guardName), 0o500)
	must(t, err)
	label := ""
	if d.labels {
		label = sandbox.NewLabel()
	}
	argv, err := g.plan(sup.Mechanism, seatDir, filepath.Dir(program), "", label).WrapInline(
		[]string{filepath.Join(d.pkg, filepath.FromSlash(serverProgram)), "--listen", "stdio://"})
	must(t, err)
	opt := d.keeperOptions(keeperDir)
	opt.Argv, opt.Env, opt.WorkDir = argv, envList(sessionEnviron(seatDir, filepath.Dir(program))), g.cwd
	_, err = keeper.Start(opt)
	must(t, err)
	t.Cleanup(func() {
		held, err := keeper.Hold(keeperDir, opt.Socket, opt.Exe)
		if err != nil {
			t.Errorf("the server could not be ended: %v", err)
			return
		}
		defer held.Release()
		if d.labels {
			if clear, err := d.endLabelled(label); err != nil || !clear {
				t.Errorf("what the server started is not shown to have ended: %v", err)
			}
		}
	})
	cl, err := attach(keeperDir, "", 0)
	must(t, err)
	l := newLink(cl, func(*link, keeper.Frame, []byte) {}, func(message) {}, func(message) bool { return false })
	t.Cleanup(l.close)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	must(t, l.handshake(ctx, map[string]any{"experimentalApi": true}))
	var made madeThread
	policy := policies[string(fleet.PermissionModeDefault)]
	if err := l.call(ctx, "thread/start", threadParams(gateRequest{cwd: g.cwd, policy: policy, program: program,
		home: filepath.Join(seatDir, homeName)}, false), &made); err != nil {
		t.Fatalf("the server started no thread: %#v", err)
	}
	if !made.asGiven(policy) {
		t.Errorf("the thread is not as it was given: %+v", made)
	}
	if !isThreadID(made.Thread.ID) {
		t.Fatalf("the thread is %q", made.Thread.ID)
	}
	return func(command string) string {
		t.Helper()
		var ran struct{ Stdout, Stderr string }
		if err := l.call(ctx, "command/exec", map[string]any{"command": []string{"/bin/bash", "-c", command}, "timeoutMs": 20000,
			"sandboxPolicy": map[string]string{"type": "dangerFullAccess"}}, &ran); err != nil {
			t.Fatalf("the server ran no command: %#v", err)
		}
		return ran.Stdout + ran.Stderr
	}
}

// The pinned release starts a thread in the sandbox a session gets, and what it runs is
// kept in.
func TestPinnedServer_StartsAThreadUnderTheProfile(t *testing.T) {
	cwd, outside := t.TempDir(), t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "there"), []byte("theirs"), 0o600))
	run := pinnedServer(t, cwd)
	if got := run("echo mine > own && cat own"); got != "mine\n" {
		t.Errorf("a command in the folder answered %q", got)
	}
	if got := run("cat " + outside + "/there"); strings.Contains(got, "theirs") || !strings.Contains(got, "ermitted") && !strings.Contains(got, "denied") {
		t.Errorf("a command that reads outside answered %q", got)
	}
}
