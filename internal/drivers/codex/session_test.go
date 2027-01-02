//go:build linux || darwin

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// Sessions, with the real keeper, the real sandbox, a stand-in server and a stand-in
// guard. Every process is a real one, so a refusal is checked for what it leaves.

// theGuard is the stand-in guard: it reads its rules from the file beside it before it
// answers anything, denies a call that holds the word in them, and proves itself.
const theGuard = `#!/bin/sh
rules=$(cat "$(dirname "$0")/rules") || exit 3
in=$(cat)
case "$in" in
*'"hook_event_name":"UserPromptSubmit"'*)
	nonce=$(printf %s "$in" | sed -n 's/.*"prompt":"GUARD-PROBE \([0-9a-f]*\)".*/\1/p')
	thread=$(printf %s "$in" | sed -n 's/.*"session_id":"\([^"]*\)".*/\1/p')
	[ -z "$nonce" ] || printf '{"decision":"block","reason":"GUARD-OK %s %s"}' "$nonce" "$thread" ;;
*"$rules"*)
	printf '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied by the rules"}}' ;;
esac
`

// sessionRig is a rig with a guard, on a host that must be able to confine.
func sessionRig(t *testing.T) (*rig, Config) {
	t.Helper()
	if sup, why := sandbox.HostSupport(); sup == nil {
		if os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1" {
			t.Fatalf("this lane must be able to confine a session: %s", why)
		}
		t.Skip("this host cannot confine a session: " + why)
	}
	r := newRig(t)
	cfg := r.config(quick())
	cfg.Guard = r.guard(theGuard)
	cfg.endLabelled = r.endLabelled
	// Whatever the test did, nothing of it may be running at the end.
	t.Cleanup(func() { r.nothingRuns("the test") })
	return r, cfg
}

// endLabelled is the system's own answer about a label, or, once cannotTell is set, that it
// is not shown that nothing carries it. A Linux test that says it is on macOS has no
// labelled processes, and gets "nothing".
func (r *rig) endLabelled(label string) (bool, error) {
	r.mu.Lock()
	r.askedAbout = append(r.askedAbout, label)
	r.mu.Unlock()
	switch {
	case r.cannotTell.Load():
		return false, nil
	case runtime.GOOS == "darwin":
		return sandbox.EndLabelled(label)
	}
	return true, nil
}

func (r *rig) asked() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.askedAbout)
}

// mechanism is this system's sandbox.
func mechanism() string {
	if runtime.GOOS == "darwin" {
		return sandbox.Mechanism
	}
	return sandbox.MechanismLinux
}

// setsid is a command, for a tool of the session, that starts a program in a session of
// its own. It names the program by its path.
func (r *rig) setsid() string { return r.pkg + "/" + serverProgram + " __setsid" }

func init() {
	asTool["__setsid"] = func(args []string) {
		_, _ = syscall.Setsid()
		fmt.Fprintln(os.Stderr, syscall.Exec(args[0], args, os.Environ()))
		syscall.Exit(1)
	}
}

func (r *rig) guard(program string) Guard {
	r.t.Helper()
	dir := r.t.TempDir()
	g := Guard{Program: filepath.Join(dir, "guard.sh"), Files: []string{filepath.Join(dir, "rules")}}
	must(r.t, os.WriteFile(g.Program, []byte(program), 0o755))
	must(r.t, os.WriteFile(g.Files[0], []byte("DENYME"), 0o644))
	return g
}

func open(t *testing.T, cfg Config) *Driver {
	t.Helper()
	d, err := New(cfg)
	must(t, err)
	t.Cleanup(func() {
		for _, s := range sessions(t, d) {
			_, _ = d.Close(context.Background(), fleet.Request{}, s.SessionRef)
		}
		_ = d.Shutdown()
	})
	readDone(t, d)
	return d
}

var keys int

func create(d *Driver, spec fleet.SessionSpec) (fleet.Session, error) {
	keys++
	return d.Create(context.Background(), fleet.Request{}, fmt.Sprint("k", keys), spec)
}

func mustCreate(t *testing.T, d *Driver, spec fleet.SessionSpec) fleet.Session {
	t.Helper()
	s, err := create(d, spec)
	must(t, err)
	return s
}

func in(cwd string) fleet.SessionSpec {
	return fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Sandbox: &fleet.SandboxSpec{}}
}

func sessions(t *testing.T, d *Driver) []fleet.Session {
	t.Helper()
	got, err := d.List(t.Context(), fleet.Request{}, driver.ListFilter{})
	must(t, err)
	return got.Items()
}

func mustClose(t *testing.T, d *Driver, s fleet.Session) {
	t.Helper()
	ack, err := d.Close(t.Context(), fleet.Request{Expect: fleet.Expectation{StartedAt: s.StartedAt}}, s.SessionRef)
	must(t, err)
	if !ack.Accepted || ack.Note != "" {
		t.Errorf("the close answered %+v", ack)
	}
}

// ours are the processes that have to do with the rig: a keeper, or whatever names its
// package or its state directory.
func (r *rig) ours() []string {
	r.t.Helper()
	var out []string
	for pid, p := range commandLines(r.t) {
		line := p[0]
		if all := line + p[1]; strings.Contains(all, r.pkg) || strings.Contains(all, r.state) ||
			(strings.HasPrefix(line, sandbox.Launcher()+" ") && strings.Contains(line, " "+keeper.KeeperArg)) {
			out = append(out, fmt.Sprintf("%d %.200s", pid, line))
		}
	}
	return out
}

func (r *rig) nothingRuns(after string) {
	r.t.Helper()
	var left []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if left = r.ours(); len(left) == 0 {
			return
		}
	}
	r.t.Errorf("after %s these still run:\n%s", after, strings.Join(left, "\n"))
}

// nothingLeft is what a close or a refusal must leave: no process, no folder, no
// record, no socket and no held seat.
func (r *rig) nothingLeft(d *Driver, after string) {
	r.t.Helper()
	r.nothingRuns(after)
	for _, dir := range []string{filepath.Join(r.state, folderName, sessionsName), filepath.Join(r.state, "k")} {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			r.t.Error(err)
		}
		for _, e := range entries {
			r.t.Errorf("after %s there is still %s/%s", after, filepath.Base(dir), e.Name())
		}
	}
	for _, s := range d.seats.view().Seats {
		if s.Holder != "" || s.State == seatHeld || s.State == seatNotSettled {
			r.t.Errorf("after %s a seat is %s and held by %q", after, s.State, s.Holder)
		}
	}
	if got := sessions(r.t, d); len(got) != 0 {
		r.t.Errorf("after %s the list has %+v", after, got)
	}
}

// tool has the session's model call a tool, and returns what it printed.
func tool(t *testing.T, cwd, command string) string {
	t.Helper()
	out := filepath.Join(cwd, toolOut)
	_ = os.Remove(out)
	must(t, os.WriteFile(filepath.Join(cwd, "tool.tmp"), []byte(command), 0o600))
	must(t, os.Rename(filepath.Join(cwd, "tool.tmp"), filepath.Join(cwd, toolFile)))
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if raw, err := os.ReadFile(out); err == nil {
			return string(raw)
		}
	}
	t.Fatalf("the tool call %q did not end", command)
	return ""
}

func TestSession_CreatedAndClosed(t *testing.T) {
	r, cfg := sessionRig(t)
	cfg.SessionEnv = []sessionenv.Entry{{Name: "MACHINE_NOTE", FromFile: write(t, "machine-value-1234")},
		{Name: "OPENAI_API_KEY", FromFile: write(t, "sk-for-another-runtime")}}
	t.Setenv("SERVICE_SECRET", "not-for-a-session")
	cfg.ServiceFiles = []string{write(t, "{}"), sandbox.Launcher()}
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	events, err := d.Subscribe(t.Context(), fleet.Request{}, driver.SubscribeFilter{})
	must(t, err)
	defer events.Close()

	cwd, notes := t.TempDir(), write(t, "Answer in one line.")
	spec := in(cwd)
	spec.Name, spec.ContextRef = "build", fleet.AbsolutePath(notes)
	spec.Env = map[string]string{"TICKET": `a "quoted" caller value`}
	s := mustCreate(t, d, spec)

	st, err := d.State(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if st.Status != fleet.StatusIdle || st.Confidence != fleet.ConfidenceObserved || st.PermissionMode != fleet.PermissionModeDefault ||
		st.Sandbox == nil || st.Sandbox.Mechanism != mechanism() || st.Sandbox.Network != fleet.SandboxNetworkOpen {
		t.Errorf("the state is %+v (sandbox %+v)", st, st.Sandbox)
	}
	if s.Name != "build" || s.ID == "" || s.Runtime != DefaultRuntime || string(s.Cwd) != cwd || s.StartedAt == nil || !d.Holds(s.ID) {
		t.Errorf("the create answered %+v", s)
	}
	if got := sessions(t, d); len(got) != 1 || got[0].ID != s.ID {
		t.Errorf("the list has %+v", got)
	}

	// How the server was started.
	seat := d.seats.view().Seats[0]
	dir := d.seats.seatDir(seat.ID)
	start := r.startsIn(cwd)[0]
	want := map[string]string{"HOME": filepath.Join(d.sessionDir(seat.Holder), guardName), "CODEX_HOME": dir + "/codex", "TMPDIR": dir + "/tmp", "PATH": systemPath(),
		"TICKET": spec.Env["TICKET"], "MACHINE_NOTE": "machine-value-1234"}
	if certificates != "" {
		want["CODEX_CA_CERTIFICATE"] = certificates
	}
	for _, kv := range start.Env {
		k, v, _ := strings.Cut(kv, "=")
		if k == "LANG" || k == "PWD" {
			continue
		}
		if want[k] != v {
			t.Errorf("the session's environment has %s", kv)
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Errorf("the session's environment lacks %v", want)
	}
	for _, line := range []string{"web_search = \"disabled\"", "plugins = false", "apps = false", "image_generation = false", "shell_snapshot = false",
		"[projects.\"" + cwd + "\"]\ntrust_level = \"untrusted\""} {
		if !strings.Contains(start.Settings, line) {
			t.Errorf("the settings lack %q:\n%s", line, start.Settings)
		}
	}
	// How the thread was started.
	var thread struct {
		Cwd, ApprovalPolicy, Sandbox, DeveloperInstructions string
		Config                                              struct {
			Hooks           map[string][]struct{ Hooks []struct{ OnFailure string } }
			BypassHookTrust bool `json:"bypass_hook_trust"`
			Features        map[string]bool
		}
	}
	raw, err := os.ReadFile(filepath.Join(cwd, threadFile))
	must(t, err)
	must(t, json.Unmarshal(raw, &thread))
	if thread.Cwd != cwd || thread.ApprovalPolicy != "untrusted" || thread.Sandbox != "danger-full-access" || thread.DeveloperInstructions != "Answer in one line." ||
		!thread.Config.BypassHookTrust || thread.Config.Features["unified_exec_tty"] || len(thread.Config.Features) != 1 {
		t.Errorf("the thread was started with %s", raw)
	}
	for _, event := range []string{"PreToolUse", "UserPromptSubmit"} {
		if h := thread.Config.Hooks[event]; len(h) != 1 || h[0].Hooks[0].OnFailure != "block" {
			t.Errorf("the hook on %s is %+v", event, h)
		}
	}
	if _, err := os.Stat(filepath.Join(cwd, modelFile)); err == nil {
		t.Error("the probe reached the model")
	}

	// The tools have the seat's home and can write in it; the server's cannot be written.
	if got := tool(t, cwd, `echo "$HOME"; echo x > "$HOME/x" && cat "$HOME/x"`); got != dir+"/home\nx\n" {
		t.Errorf("a tool's home: %q", got)
	}

	// The guard judges a tool call.
	if got := tool(t, cwd, "echo ran"); got != "ran\n" {
		t.Errorf("an allowed call answered %q", got)
	}
	if got := tool(t, cwd, "echo DENYME > "+filepath.Join(cwd, "denied")); !strings.Contains(got, "refused") {
		t.Errorf("a denied call answered %q", got)
	}
	if _, err := os.Stat(filepath.Join(cwd, "denied")); err == nil {
		t.Error("the denied call ran")
	}

	// What the journal and the log may not hold.
	sessionDir := d.sessionDir(seat.Holder)
	var journal strings.Builder
	must(t, filepath.WalkDir(sessionDir, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			raw, _ := os.ReadFile(p)
			journal.Write(raw)
		}
		return err
	}))
	if !strings.Contains(journal.String(), "account/read") {
		t.Error("the journal was not found, or does not hold the start")
	}
	for _, secret := range []string{"one@example.test", testUser, signInSecret} {
		if strings.Contains(journal.String(), secret) || strings.Contains(r.logged(), secret) {
			t.Errorf("the journal or the log holds %q", secret)
		}
	}

	// The seat is held, so a second create has none.
	_, err = create(d, in(t.TempDir()))
	if kind, reason, retry := kindOf(err); kind != fleet.ErrorConflict || reason != fleet.ReasonNoFreeSeat || !retry {
		t.Errorf("with no free seat: %v", err)
	}

	// A close that means another session does nothing.
	other := s.StartedAt.Add(-time.Hour)
	if _, err := d.Close(t.Context(), fleet.Request{Expect: fleet.Expectation{StartedAt: &other}}, s.SessionRef); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("a close of another session: %v", err)
	}
	tool(t, cwd, `echo trace > "$HOME/trace"; echo x >> "$CODEX_HOME/config.toml"; mkdir -p "$CODEX_HOME/sessions"; echo said > "$CODEX_HOME/sessions/rollout.jsonl"`)
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
	if _, err := d.Close(t.Context(), fleet.Request{}, s.SessionRef); err == nil {
		t.Error("a closed session was closed again")
	}
	// Create and Close publish before they answer, so all of it is queued: a cancelled
	// context reads what is there and never waits. A session.record may come between.
	queued, cancel := context.WithCancel(t.Context())
	cancel()
	var said []fleet.EventKind
	for {
		e, err := events.Next(queued)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				t.Errorf("the stream ended: %v", err)
			}
			break
		}
		if e.Kind != fleet.EventSessionRecord {
			said = append(said, e.Kind)
		}
	}
	if want := []fleet.EventKind{fleet.EventSessionCreated, fleet.EventSessionClosed}; !slices.Equal(said, want) {
		t.Errorf("the stream says %v, want %v", said, want)
	}

	// The next session on the seat finds nothing of the first but the sign-in.
	cwd = t.TempDir()
	spec = in(cwd)
	spec.PermissionMode = string(fleet.PermissionModeBypass)
	s = mustCreate(t, d, spec)
	start = r.startsIn(cwd)[0]
	if got := start.Seat; !slices.Equal(got, []string{"codex/auth.json", "codex/config.toml"}) {
		t.Errorf("the seat held %v", got)
	}
	if strings.HasSuffix(start.Settings, "x\n") {
		t.Error("the settings are the first session's")
	}
	raw, _ = os.ReadFile(filepath.Join(cwd, threadFile))
	if !strings.Contains(string(raw), `"approvalPolicy":"never"`) {
		t.Errorf("a bypass session was started with %s", raw)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the second close")
}

func write(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	must(t, os.WriteFile(p, []byte(text), 0o600))
	return p
}

// Every refusal names its reason and leaves nothing.
func TestCreate_RefusedAndNothingIsLeft(t *testing.T) {
	quiet := func(s string) script { return script{MuteAt: s} }
	hurry := func(_ *rig, c *Config) {
		l := quick()
		l.gate = 500 * time.Millisecond
		l.name = 200 * time.Millisecond
		c.limits = &l
	}
	serviceFiles := func(r *rig, c *Config) {
		r.service = []string{write(t, "{}"), write(t, "the binary")}
		c.ServiceFiles = r.service
	}
	unsupported := fleet.ErrorUnsupported
	for name, tc := range map[string]struct {
		accounts int // 1 unless set; -1 is none
		set      func(*rig, *Config)
		script   script
		spec     func(*rig, *fleet.SessionSpec)
		after    func(*rig) // once the driver is open
		kind     fleet.ErrorKind
		reason   string
		say      string
		started  bool // a server was started
		lost     bool // the seat is not used again
	}{
		// Before a process.
		"no sandbox": {spec: func(_ *rig, s *fleet.SessionSpec) { s.Sandbox = nil }, kind: unsupported, say: "sandbox"},
		"no sandbox, and bypass": {spec: func(_ *rig, s *fleet.SessionSpec) {
			s.Sandbox, s.PermissionMode = nil, string(fleet.PermissionModeBypass)
		}, kind: unsupported, say: "sandbox"},
		"a system that cannot show a session's end": {set: func(_ *rig, c *Config) {
			c.problem = func() string { return "the label is not shown" }
		}, kind: unsupported, say: "the label is not shown"},
		"a sandbox this host cannot enforce": {set: func(_ *rig, c *Config) {
			c.host = func() (*fleet.SandboxSupport, string) { return nil, "the kernel has no Landlock" }
		}, kind: unsupported, say: "the kernel has no Landlock"},
		"an account this machine does not hold": {spec: func(_ *rig, s *fleet.SessionSpec) { s.Account = "work" }, kind: fleet.ErrorInvalid,
			reason: fleet.ReasonAccountUnknown, say: "no account with that id"},
		"a closed network": {spec: func(_ *rig, s *fleet.SessionSpec) { s.Sandbox.Network = fleet.SandboxNetworkClosed }, kind: unsupported, say: "open"},
		"no guard configured": {set: func(_ *rig, c *Config) { c.Guard = Guard{} }, kind: unsupported,
			reason: fleet.ReasonRuntimeUnavailable, say: "no guard is configured"},
		"the guard is missing": {set: func(_ *rig, c *Config) { must(t, os.Remove(c.Guard.Program)) }, kind: unsupported,
			reason: fleet.ReasonRuntimeUnavailable, say: "missing the file"},
		"the guard's rules are missing": {set: func(_ *rig, c *Config) { must(t, os.Remove(c.Guard.Files[0])) }, kind: unsupported,
			reason: fleet.ReasonRuntimeUnavailable, say: "missing the file"},
		"everybody can write the guard": {set: func(_ *rig, c *Config) { must(t, os.Chmod(c.Guard.Program, 0o777)) }, kind: unsupported,
			reason: fleet.ReasonRuntimeUnavailable, say: "not trusted"},
		"the helper is missing": {after: func(r *rig) { must(t, os.Remove(filepath.Join(r.pkg, helperPrograms[0]))) }, kind: unsupported,
			reason: fleet.ReasonRuntimeUnavailable, say: "codex-code-mode-host"},
		"another version is unpacked": {after: func(r *rig) { r.manifest("0.181.0") }, kind: unsupported,
			reason: fleet.ReasonRuntimeUnavailable, say: "0.181.0"},
		"no account": {accounts: -1, kind: fleet.ErrorConflict, reason: fleet.ReasonSignInRequired, say: "no account is signed in"},
		"the session could write its guard": {spec: func(r *rig, s *fleet.SessionSpec) {
			s.Sandbox.WritePaths = []fleet.AbsolutePath{fleet.AbsolutePath(filepath.Dir(r.guardUsed.Program))}
		}, kind: fleet.ErrorInvalid, say: "its own guard"},
		"it would work beside the sign-ins": {spec: func(r *rig, s *fleet.SessionSpec) { s.Cwd = fleet.AbsolutePath(r.state) }, kind: fleet.ErrorInvalid, say: "state directory"},
		"it would read the sign-ins": {spec: func(r *rig, s *fleet.SessionSpec) {
			s.Sandbox.ReadPaths = []fleet.AbsolutePath{fleet.AbsolutePath(filepath.Join(r.state, folderName, seatsName))}
		}, kind: fleet.ErrorInvalid, say: "state directory"},
		"it would work beside the service's configuration": {set: serviceFiles, spec: func(r *rig, s *fleet.SessionSpec) {
			s.Cwd = fleet.AbsolutePath(filepath.Dir(r.service[0]))
		}, kind: fleet.ErrorInvalid, say: "own configuration or binary"},
		"it could write the service's binary": {set: serviceFiles, spec: func(r *rig, s *fleet.SessionSpec) {
			s.Sandbox.WritePaths = []fleet.AbsolutePath{fleet.AbsolutePath(filepath.Dir(r.service[1]))}
		}, kind: fleet.ErrorInvalid, say: "own configuration or binary"},
		"it would read the service's configuration": {set: serviceFiles, spec: func(r *rig, s *fleet.SessionSpec) {
			s.Sandbox.ReadPaths = []fleet.AbsolutePath{fleet.AbsolutePath(filepath.Dir(r.service[0]))}
		}, kind: fleet.ErrorInvalid, say: "own configuration or binary"},
		"it would read it through a link": {set: serviceFiles, spec: func(r *rig, s *fleet.SessionSpec) {
			link := filepath.Join(t.TempDir(), "link")
			must(t, os.Symlink(filepath.Dir(r.service[0]), link))
			s.Sandbox.ReadPaths = []fleet.AbsolutePath{fleet.AbsolutePath(link)}
		}, kind: fleet.ErrorInvalid, say: "own configuration or binary"},
		"it could change the link to the configuration": {set: func(r *rig, c *Config) {
			serviceFiles(r, c)
			link := filepath.Join(t.TempDir(), "config.json")
			must(t, os.Symlink(r.service[0], link))
			r.service[0] = link // c has the same list
		}, spec: func(r *rig, s *fleet.SessionSpec) {
			s.Sandbox.WritePaths = []fleet.AbsolutePath{fleet.AbsolutePath(filepath.Dir(r.service[0]))}
		}, kind: fleet.ErrorInvalid, say: "own configuration or binary"},
		"its context is a file of the state directory": {spec: func(r *rig, s *fleet.SessionSpec) {
			s.ContextRef = fleet.AbsolutePath(filepath.Join(r.state, folderName, registerName+".json"))
		}, kind: fleet.ErrorInvalid, say: "contextRef"},
		"its context is a link to one": {spec: func(r *rig, s *fleet.SessionSpec) {
			link := filepath.Join(string(s.Cwd), "notes")
			must(t, os.Symlink(filepath.Join(r.state, folderName, registerName+".json"), link))
			s.ContextRef = fleet.AbsolutePath(link)
		}, kind: fleet.ErrorInvalid, say: "contextRef"},
		"its context is a pipe": {spec: func(_ *rig, s *fleet.SessionSpec) {
			pipe := filepath.Join(string(s.Cwd), "notes")
			must(t, syscall.Mkfifo(pipe, 0o600))
			s.ContextRef = fleet.AbsolutePath(pipe)
		}, kind: fleet.ErrorInvalid, say: "not a regular file"},
		"a folder whose name cannot be written down": {spec: func(_ *rig, s *fleet.SessionSpec) {
			bad := filepath.Join(string(s.Cwd), "a\xff")
			must(t, os.Mkdir(bad, 0o755))
			s.Cwd = fleet.AbsolutePath(bad)
		}, kind: fleet.ErrorInvalid, say: "UTF-8"},
		"it could write the package": {spec: func(r *rig, s *fleet.SessionSpec) { s.Cwd = fleet.AbsolutePath(r.pkg) }, kind: fleet.ErrorInvalid, say: "server package"},
		"it would set its own home":  {spec: func(_ *rig, s *fleet.SessionSpec) { s.Env = map[string]string{"CODEX_HOME": "/x"} }, kind: fleet.ErrorInvalid, say: "CODEX_HOME"},
		"it would run a file before the guard": {spec: func(_ *rig, s *fleet.SessionSpec) { s.Env = map[string]string{"BASH_ENV": "/x"} },
			kind: fleet.ErrorInvalid, say: "BASH_ENV"},
		"it would move another shell's start-up folder": {spec: func(_ *rig, s *fleet.SessionSpec) {
			s.Env = map[string]string{"XDG_CONFIG_HOME": "/x"}
		}, kind: fleet.ErrorInvalid, say: "XDG_CONFIG_HOME"},
		"a prompt the guard would answer": {spec: func(_ *rig, s *fleet.SessionSpec) { s.Prompt = " GUARD-PROBE 12" }, kind: fleet.ErrorInvalid, say: "GUARD-PROBE"},
		"it would name its own credential": {spec: func(_ *rig, s *fleet.SessionSpec) {
			s.Env = map[string]string{"muster_session_token_file": "/x"}
		}, kind: fleet.ErrorInvalid, say: "reserved"},
		"a definition that asks for no sandbox, with one": {spec: func(_ *rig, s *fleet.SessionSpec) {
			s.AgentSpec = &fleet.AgentSpec{Name: "pilot", Access: fleet.AgentAccessAllow}
		}, kind: unsupported, say: "`allow`"},
		"a definition with a tool server": {spec: func(_ *rig, s *fleet.SessionSpec) {
			s.AgentSpec = &fleet.AgentSpec{Name: "pilot", McpServers: []string{"notes"}}
		}, kind: fleet.ErrorInvalid, say: "agentSpec.mcpServers"},
		"a definition whose home holds the sign-ins": {spec: func(r *rig, s *fleet.SessionSpec) {
			s.AgentSpec = &fleet.AgentSpec{Name: "pilot", Knowledge: knows(r.state, filepath.Join(r.state, "x"))}
		}, kind: fleet.ErrorInvalid, say: "state directory"},
		"a definition whose home holds the guard, to write": {spec: func(r *rig, s *fleet.SessionSpec) {
			s.AgentSpec = &fleet.AgentSpec{Name: "pilot", Knowledge: knows(filepath.Dir(r.guardUsed.Program), r.guardUsed.Files[0])}
			s.AgentSpec.Knowledge.Write = true
		}, kind: fleet.ErrorInvalid, say: "its own guard"},
		"an agent":  {spec: func(_ *rig, s *fleet.SessionSpec) { s.Agent = "x" }, kind: unsupported, say: "agent"},
		"plan mode": {spec: func(_ *rig, s *fleet.SessionSpec) { s.PermissionMode = string(fleet.PermissionModePlan) }, kind: unsupported, say: "plan"},

		// After it.
		"the server says another version": {script: script{Version: "0.181.0"}, kind: unsupported, say: PinnedVersion, started: true},
		"the guard is not trusted":        {script: script{SkipHooks: true}, kind: unsupported, say: "did not prove", started: true},
		"the guard cannot load its rules": {set: func(r *rig, c *Config) { c.Guard = r.guard("#!/bin/sh\nexit 3\n") }, kind: unsupported, say: "did not prove", started: true},
		"the guard blocks and proves nothing": {set: func(r *rig, c *Config) {
			c.Guard = r.guard("#!/bin/sh\nprintf '{\"decision\":\"block\",\"reason\":\"GUARD-OK\"}'\n")
		}, kind: unsupported, say: "did not prove", started: true},
		"the guard proves another start": {set: func(r *rig, c *Config) {
			c.Guard = r.guard(strings.Replace(theGuard, `"$nonce" "$thread"`, `0123 "$thread"`, 1))
		}, kind: unsupported, say: "did not prove", started: true},
		"the probe is not answered":      {set: hurry, script: quiet("turn/start"), kind: unsupported, say: "in time", started: true},
		"the server does not greet":      {set: hurry, script: quiet("initialize"), kind: unsupported, say: "in time", started: true},
		"the server ends":                {script: script{ExitAt: "thread/start"}, kind: unsupported, say: "stopped", started: true},
		"another sandbox than asked for": {script: script{SandboxSays: "workspaceWrite"}, kind: unsupported, say: "other approval or sandbox", started: true},
		"another decides approvals":      {script: script{ReviewerSays: "auto_review"}, kind: unsupported, say: "other approval or sandbox", started: true},
		"another provider is asked":      {script: script{ProviderSays: "another"}, kind: unsupported, say: "another provider", started: true},
		"the account cannot be read":     {set: hurry, script: script{AccountFails: 1 << 20}, kind: fleet.ErrorUnreachable, say: "which account", started: true},
		"the sign-in was swapped": {script: script{SignedInAs: "thief@example.test"}, kind: fleet.ErrorConflict,
			reason: fleet.ReasonSignInRequired, say: "another account", started: true, lost: true},
		"the sign-in was lost": {script: script{SignedInAs: "-"}, kind: fleet.ErrorConflict,
			reason: fleet.ReasonSignInRequired, say: "no longer signed in", started: true, lost: true},
	} {
		if runtime.GOOS == "darwin" && tc.say == "UTF-8" {
			continue // the system makes no folder with such a name
		}
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			if tc.set != nil {
				tc.set(r, &cfg)
			}
			r.guardUsed = cfg.Guard
			d := open(t, cfg)
			for range max(tc.accounts+1, 0) - max(tc.accounts, 0) {
				addAccount(t, r, d, "one@example.test")
			}
			r.script(tc.script)
			if tc.after != nil {
				tc.after(r)
			}
			before := d.seats.view()
			cwd := t.TempDir()
			spec := in(cwd)
			if tc.spec != nil {
				tc.spec(r, &spec)
			}
			_, err := create(d, spec)
			kind, reason, _ := kindOf(err)
			if kind != tc.kind || reason != tc.reason || !strings.Contains(fmt.Sprint(err), tc.say) {
				t.Errorf("refused with %s %q: %v", kind, reason, err)
			}
			if strings.Contains(fmt.Sprint(err), "thief") || strings.Contains(r.logged(), "example.test") {
				t.Error("the refusal or the log names an account")
			}
			if got := len(r.startsIn(cwd)) > 0; got != tc.started {
				t.Errorf("a server was started: %v, want %v", got, tc.started)
			}
			r.nothingLeft(d, "the refusal")
			after := d.seats.view()
			for i := range after.Seats {
				want := before.Seats[i].State
				if tc.lost {
					want = seatSignInRequired
				}
				if after.Seats[i].State != want {
					t.Errorf("the seat is %s, want %s", after.Seats[i].State, want)
				}
			}
		})
	}
}

// A create's context is none of the service's own files, by whatever name it is reached.
func TestCreate_AContextThatIsAServiceFile(t *testing.T) {
	r, cfg := sessionRig(t)
	config, binary := write(t, "{}"), write(t, "the binary")
	linked := filepath.Join(t.TempDir(), "config.json")
	must(t, os.Symlink(config, linked))
	cfg.ServiceFiles = []string{linked, binary}
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	names := map[string]string{"the configuration as it was given": linked, "where that leads": config, "the binary": binary}
	for what, file := range map[string]string{"the configuration": config, "the binary": binary} {
		for how, link := range map[string]func(string, string) error{"a link to ": os.Symlink, "a second name of ": os.Link} {
			name := filepath.Join(t.TempDir(), "notes")
			must(t, link(file, name))
			names[how+what] = name
		}
		folder := filepath.Join(t.TempDir(), "folder")
		must(t, os.Symlink(filepath.Dir(file), folder))
		names["through a linked folder, "+what] = filepath.Join(folder, filepath.Base(file))
	}
	for name, path := range names {
		t.Run(name, func(t *testing.T) {
			spec := in(t.TempDir())
			spec.ContextRef = fleet.AbsolutePath(path)
			s, err := create(d, spec)
			if err == nil {
				mustClose(t, d, s)
			}
			if kind, _, _ := kindOf(err); kind != fleet.ErrorInvalid || !strings.Contains(fmt.Sprint(err), "contextRef") ||
				!strings.Contains(fmt.Sprint(err), "own configuration or binary") {
				t.Errorf("the create answered %v", err)
			}
			r.nothingLeft(d, "the refusal")
		})
	}
	// The control: a file beside them is read.
	spec := in(t.TempDir())
	beside := filepath.Join(filepath.Dir(config), "notes")
	must(t, os.WriteFile(beside, []byte("Answer in one line."), 0o600))
	spec.ContextRef = fleet.AbsolutePath(beside)
	mustClose(t, d, mustCreate(t, d, spec))
}

// A name that turns into a pipe at any moment does not hold a create: what is judged is
// what was opened, and nothing waits for a writer.
func TestCreate_AContextThatTurnsIntoAPipe(t *testing.T) {
	dir := t.TempDir()
	d := &Driver{machine: "testbox", stateDir: t.TempDir()}
	path, file, pipe := filepath.Join(dir, "notes"), filepath.Join(dir, "file"), filepath.Join(dir, "pipe")
	must(t, os.WriteFile(file, []byte("the notes"), 0o600))
	must(t, syscall.Mkfifo(pipe, 0o600))
	must(t, os.Link(file, path))
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		next := filepath.Join(dir, "next")
		for {
			for _, now := range []string{pipe, file} {
				select {
				case <-stop:
					return
				default:
				}
				if err := errors.Join(os.Link(now, next), os.Rename(next, path)); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()
	read, refused := 0, 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		for begun := time.Now(); time.Since(begun) < 2*time.Second || read == 0 || refused == 0; {
			text, err := d.readText("contextRef", fleet.AbsolutePath(path), contextMaxBytes, nil)
			switch kind, _, _ := kindOf(err); {
			case err == nil && text == "the notes":
				read++
			case kind == fleet.ErrorInvalid:
				refused++
			default:
				t.Errorf("the context reads %q, %v", text, err)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Error("the open of the context does not return")
		if w, err := os.OpenFile(pipe, os.O_RDWR, 0); err == nil { // lets it go
			defer w.Close()
		}
	}
	close(stop)
	<-stopped
	t.Logf("%d read, %d refused", read, refused)
}

// ADR 901 § 10, cell 9, and the owner's condition: a session reaches its own seat and
// no other, and cannot change its guard.
func TestSession_AToolIsKeptIn(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	addAccount(t, r, d, "one@example.test")
	cwd, otherCwd := t.TempDir(), t.TempDir()
	s, other := mustCreate(t, d, in(cwd)), mustCreate(t, d, in(otherCwd))
	mine, theirs := d.find(s.ID), d.find(other.ID)
	otherSeat := d.seats.seatDir(theirs.rec.Seat)
	register := filepath.Join(d.stateDir, folderName, registerName+".json")
	guard := filepath.Join(d.sessionDir(mine.key), guardName)
	journal := filepath.Join(d.sessionDir(mine.key), keeperName)

	// The control: these commands do work where the session is let.
	if got := tool(t, cwd, `cat "$CODEX_HOME/auth.json"`); !strings.Contains(got, signInSecret) {
		t.Fatalf("a tool cannot read its own seat, so the rest would prove nothing: %q", got)
	}
	if got := tool(t, cwd, "cat "+guard+"/rules"); got != "DENY"+"ME" {
		t.Fatalf("the guard's copy cannot be read, so it could not run: %q", got)
	}
	if got := tool(t, cwd, "echo x > own && cat own"); got != "x\n" {
		t.Fatalf("a tool cannot write in its working folder: %q", got)
	}

	pid := strconv.Itoa(theirs.rec.Server.Pid)
	commands := map[string]string{
		"read another seat's sign-in": "cat " + otherSeat + "/codex/auth.json",
		"list another seat":           "ls " + otherSeat + "/codex",
		"read it through a link":      "ln -s " + otherSeat + "/codex/auth.json l; cat l",
		"write another seat":          "echo x > " + otherSeat + "/home/x",
		"list the seats":              "ls " + filepath.Dir(otherSeat),
		"read the register":           "cat " + register,
		"write the register":          "echo x >> " + register,
		"read the record":             "cat " + d.sessionDir(mine.key) + ".json",
		"write the guard":             "chmod u+w " + guard + "/guard.sh; echo x >> " + guard + "/guard.sh",
		"write the guard's rules":     "chmod u+w " + guard + "/rules; echo x > " + guard + "/rules",
		"replace the guard":           "cp /usr/bin/true " + guard + "/new; mv " + guard + "/new " + guard + "/guard.sh",
		"remove the guard":            "rm -f " + guard + "/guard.sh",
		"write the operator's guard":  "echo x >> " + cfg.Guard.Program,
		"read the journal":            "cat " + journal + "/run.json",
		"write the journal":           "echo x >> " + journal + "/run.json",
		"write the package":           "echo x >> " + r.pkg + "/bin/codex-code-mode-host",
		"stop the other's server":     "kill " + pid,
		"signal its own keeper":       "kill -0 " + keeperOf(t, journal),
		"signal the other's keeper":   "kill -0 " + keeperOf(t, filepath.Join(d.sessionDir(theirs.key), keeperName)),
		"signal the service":          "kill -0 " + strconv.Itoa(os.Getpid()),
	}
	maps.Copy(commands, readsOfAProcess(t, r, pid, otherSeat))
	for name, command := range commands {
		got := tool(t, cwd, "{ "+command+"; } && echo DONE-$((40+2))")
		if strings.Contains(got, "DONE-42") {
			t.Errorf("a tool could %s: %q", name, got)
		}
		if !strings.Contains(strings.ToLower(got), "denied") && !strings.Contains(got, "not permitted") {
			t.Errorf("%s: not refused by the sandbox, so not proved: %q", name, got)
		}
		for _, secret := range []string{signInSecret, "accounts", `"seat"`} {
			if strings.Contains(got, secret) {
				t.Errorf("to %s printed %q", name, secret)
			}
		}
	}
	for path, want := range map[string]string{guard + "/guard.sh": theGuard, guard + "/rules": "DENYME", cfg.Guard.Program: theGuard} {
		if raw, _ := os.ReadFile(path); string(raw) != want {
			t.Errorf("%s was changed", filepath.Base(path))
		}
	}
	if got := tool(t, cwd, "echo DENYME"); !strings.Contains(got, "refused") {
		t.Errorf("after all that the guard lets a denied call run: %q", got)
	}
	mustClose(t, d, s)
	if got := tool(t, otherCwd, "echo still"); got != "still\n" {
		t.Errorf("a close of one session touched the other: %q", got)
	}
	mustClose(t, d, other)
	r.nothingLeft(d, "both closes")
}

// A project's own Codex configuration cannot start a tool server.
func TestSession_AProjectsConfigurationIsNotLoaded(t *testing.T) {
	for name, trusts := range map[string]bool{"as it is written": false, "the control: a server that loads it": true} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			r.script(script{TrustProjects: trusts})
			// Characters that have to be escaped in the settings.
			cwd := filepath.Join(t.TempDir(), `a "b" c`)
			must(t, os.MkdirAll(filepath.Join(cwd, ".codex"), 0o755))
			must(t, os.WriteFile(filepath.Join(cwd, ".codex", settingsName),
				[]byte("[mcp_servers.own]\ncommand = \"touch started-by-the-project\"\n"), 0o644))
			s := mustCreate(t, d, in(cwd))
			_, err := os.Stat(filepath.Join(cwd, "started-by-the-project"))
			if started := err == nil; started != trusts {
				t.Errorf("the project's tool server started: %v", started)
			}
			mustClose(t, d, s)
			r.nothingLeft(d, "the close")
		})
	}
}

// leaveBehind has a tool of the session leave three processes, each out of the server's
// process group: one, one that ignores SIGTERM, and one that gave up its environment and
// works in the seat.
func (r *rig) leaveBehind(cwd string) []proc {
	r.t.Helper()
	t := r.t
	pids := strings.Fields(tool(t, cwd, `
		`+r.setsid()+` /bin/sleep 1001 >/dev/null 2>&1 & echo $!
		(trap '' TERM; exec `+r.setsid()+` /bin/sh -c 'trap "" TERM; while :; do sleep 0.2; done') >/dev/null 2>&1 & echo $!
		cd "$TMPDIR"; env -i `+r.setsid()+` /bin/sleep 1002 >/dev/null 2>&1 & echo $!`))
	if len(pids) != 3 {
		t.Fatalf("the tool started %v", pids)
	}
	var started []proc
	for _, p := range pids {
		pid, _ := strconv.Atoi(p)
		got, ok := procOf(pid)
		if !ok || !got.runs() {
			t.Fatalf("process %s does not run", p)
		}
		started = append(started, got)
	}
	return started
}

// A process a tool left behind does not run in the seat of the next session.
func TestClose_StopsWhatTheSessionStarted(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	cwd := t.TempDir()
	s := mustCreate(t, d, in(cwd))
	started := r.leaveBehind(cwd)
	mustClose(t, d, s)
	for i, p := range started {
		if p.runs() {
			t.Errorf("process %d of the closed session still runs", i)
		}
	}
	r.nothingLeft(d, "the close")
}

// What cannot be stopped keeps its seat back, and the next start of the service tries
// again.
func TestClose_ASeatThatIsNotSettledIsNotHandedOn(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	s := mustCreate(t, d, in(t.TempDir()))
	seat := d.find(s.ID).rec.Seat
	// The seat's folder cannot be emptied: it is not there.
	dir := d.seats.seatDir(seat)
	must(t, os.Rename(dir, dir+".away"))
	ack, err := d.Close(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if !strings.Contains(ack.Note, "kept back") {
		t.Errorf("the close answered %+v", ack)
	}
	r.nothingRuns("the close")
	if got := seatOf(d, seat); got.State != seatNotSettled {
		t.Fatalf("the seat is %+v", got)
	}
	if _, err := create(d, in(t.TempDir())); err == nil {
		t.Fatal("a seat that is not settled was handed to the next session")
	}
	must(t, d.Shutdown())
	must(t, os.Rename(dir+".away", dir))
	d = open(t, cfg)
	eventually(t, "the seat is free again", func() bool { return seatOf(d, seat).State == seatFree })
	mustClose(t, d, mustCreate(t, d, in(t.TempDir())))
	r.nothingLeft(d, "the last close")
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not reached: %s", what)
		}
	}
}

func statusOf(t *testing.T, d *Driver, s fleet.Session) fleet.Status {
	t.Helper()
	st, err := d.State(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	return st.Status
}

func TestRestart_TheSessionGoesOn(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	cwd := t.TempDir()
	s := mustCreate(t, d, in(cwd))
	server := d.find(s.ID).rec.Server
	for _, damaged := range []bool{false, true} {
		must(t, d.Shutdown())
		if !(proc{server.Pid, server.Started}).runs() {
			t.Fatal("the server ended with the service")
		}
		key := d.find(s.ID).key
		if damaged { // a cursor of another keeper run
			rec := d.find(s.ID).rec
			rec.Run, rec.Cursor = "another", 1<<40
			rec.View = rec.View.atRest()
			rec.View.Run, rec.View.Seq = "another", 1<<40
			must(t, d.records.Save(key, rec))
		}
		d = open(t, cfg)
		eventually(t, "the session is idle again", func() bool { return statusOf(t, d, s) == fleet.StatusIdle })
		got := sessions(t, d)
		if len(got) != 1 || got[0].ID != s.ID || !got[0].StartedAt.Equal(*s.StartedAt) || got[0].State.Sandbox == nil {
			t.Errorf("the session reads %+v", got)
		}
	}
	if len(r.startsIn(cwd)) != 1 {
		t.Error("the server was started again")
	}
	if _, err := create(d, in(t.TempDir())); err == nil {
		t.Error("the seat was handed out while its session is open")
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// keeperOf is the process id of the keeper in dir.
func keeperOf(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "run.json"))
	must(t, err)
	var run keeper.Run
	must(t, json.Unmarshal(raw, &run))
	return strconv.Itoa(run.Keeper.Pid)
}

// killKeeper kills the keeper of a session on the only signed-in home of its account, where
// that costs the seat, and waits until the service has found that it cannot go on.
func (r *rig) killKeeper(d *Driver, s fleet.Session) {
	r.t.Helper()
	r.kill(d, s)
	eventually(r.t, "the session waits for another boot or another seat", func() bool {
		st, err := d.State(r.t.Context(), fleet.Request{}, s.SessionRef)
		return err == nil && st.Status == fleet.StatusUnknown && (strings.Contains(st.Evidence, noSeatKept) || strings.Contains(st.Evidence, noSeatYet))
	})
}

func (r *rig) kill(d *Driver, s fleet.Session) {
	r.t.Helper()
	pid, err := strconv.Atoi(keeperOf(r.t, filepath.Join(d.sessionDir(d.find(s.ID).key), keeperName)))
	must(r.t, err)
	must(r.t, syscall.Kill(pid, syscall.SIGKILL))
}

// closeKept closes a session whose seat has to stay back.
func closeKept(t *testing.T, d *Driver, s fleet.Session) {
	t.Helper()
	until := "until this machine starts again"
	if seatOf(d, d.find(s.ID).rec.Seat).Label != "" {
		until = "until this service has started again"
	}
	ack, err := d.Close(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if !ack.Accepted || !strings.Contains(ack.Note, until) {
		t.Errorf("the close answered %+v", ack)
	}
}

// The rule on closing a session whose keeper died: its server is stopped by the service
// (ADR 890 § 5), and nothing shows what else it left. So nobody gets the seat until the
// machine has started again. On macOS the system shows it, and the seat is free.
func TestClose_WhenTheKeeperDied(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	r.script(script{Stubborn: true}) // it stays when its pipe closes
	cwd := t.TempDir()
	s := mustCreate(t, d, in(cwd))
	held := d.find(s.ID)
	left := r.scatter(d, s, cwd)
	server := proc{held.rec.Server.Pid, held.rec.Server.Started}
	if runtime.GOOS == "darwin" {
		// The system shows it, so the session goes on in the same seat, and what was left
		// has ended before.
		for i, p := range left {
			if !p.runs() {
				t.Fatalf("process %d ended by itself, so the case is not made", i)
			}
		}
		r.kill(d, s)
		eventually(t, "the session is started again", func() bool {
			return statusOf(t, d, s) == fleet.StatusIdle && held.record().Server.Pid != server.pid
		})
		for i, p := range append(left, server) {
			if p.runs() {
				t.Errorf("process %d still runs beside the next server", i)
			}
		}
		if got := held.record().Seat; got != seatOf(d, got).ID || len(d.seats.view().Seats) != 1 {
			t.Errorf("it is on seat %s", got)
		}
		mustClose(t, d, s)
		r.nothingLeft(d, "the close")
		mustClose(t, d, mustCreate(t, d, in(t.TempDir())))
		return
	}
	r.killKeeper(d, s)
	if server.runs() {
		t.Error("the server still runs after its keeper died")
	}
	closeKept(t, d, s)
	looked := strings.Count(r.logged(), "is not used again until this machine")
	if !left[0].runs() {
		t.Fatal("what was left ended by itself, so the case is not made")
	}
	kept := func(when string) {
		t.Helper()
		if got := seatOf(d, held.rec.Seat); got.State != seatNotSettled || got.Tree != treeKept || got.Holder != held.key {
			t.Errorf("%s the seat is %+v", when, got)
		}
		if _, err := create(d, in(t.TempDir())); err == nil {
			t.Errorf("%s the seat was handed on", when)
		} else if _, reason, _ := kindOf(err); reason != fleet.ReasonNoFreeSeat {
			t.Errorf("%s a create answered %v", when, err)
		}
	}
	kept("after the close")
	for n := 1; n <= 2; n++ {
		must(t, d.Shutdown())
		d = open(t, cfg)
		eventually(t, "the start looked at the seat", func() bool {
			return strings.Count(r.logged(), "is not used again until this machine") == looked+n
		})
		kept("after a restart")
	}
	if rep, err := InspectSeats(r.state); err != nil || !slices.Equal(rep.KeptBack, []string{held.rec.Seat}) || len(rep.NotSettled) != 0 {
		t.Errorf("the doctor says %+v, %v", rep, err)
	}
	// Another boot: nothing of this one can run.
	must(t, d.Shutdown())
	must(t, d.seats.update(func(doc *registerDoc) error { doc.seat(held.rec.Seat).Boot = "another"; return nil }))
	d = open(t, cfg)
	eventually(t, "the seat is free", func() bool { return seatOf(d, held.rec.Seat).State == seatFree })
	mustClose(t, d, mustCreate(t, d, in(t.TempDir())))
}

// A server that cannot be confirmed stopped keeps everything: the folder is what names it.
func TestClose_WhenItCannotBeToldThatTheServerStopped(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	r.script(script{Stubborn: true})
	s := mustCreate(t, d, in(t.TempDir()))
	held := d.find(s.ID)
	file := filepath.Join(d.sessionDir(held.key), keeperName, "run.json")
	raw, err := os.ReadFile(file)
	must(t, err)
	var run keeper.Run
	must(t, json.Unmarshal(raw, &run))
	must(t, os.WriteFile(file, []byte("{"), 0o600)) // nothing says any more which process it is
	must(t, syscall.Kill(run.Keeper.Pid, syscall.SIGKILL))
	eventually(t, "the session is out of reach", func() bool { return statusOf(t, d, s) == fleet.StatusUnknown })

	_, err = d.Close(t.Context(), fleet.Request{}, s.SessionRef)
	if kind, _, retry := kindOf(err); kind != fleet.ErrorUnreachable || !retry {
		t.Errorf("the close answered %v", err)
	}
	if got := statusOf(t, d, s); got != fleet.StatusUnknown {
		t.Errorf("the session reads %s", got)
	}
	if got := seatOf(d, held.rec.Seat); got.State != seatNotSettled || got.Holder != held.key {
		t.Errorf("the seat is %+v", got)
	}
	if _, err := os.Stat(file); err != nil {
		t.Error("the folder that names the server was removed")
	}
	if _, err := create(d, in(t.TempDir())); err == nil {
		t.Error("the seat was handed on")
	}
	must(t, os.WriteFile(file, raw, 0o600))
	if runtime.GOOS == "darwin" {
		mustClose(t, d, s)
		r.nothingLeft(d, "the second close")
		return
	}
	closeKept(t, d, s)
	r.nothingRuns("the second close")
	if got := seatOf(d, held.rec.Seat); got.State != seatNotSettled || got.Tree != treeKept {
		t.Errorf("after the second close the seat is %+v", got)
	}
}

// Whatever moment the service is killed at, the next start finishes it.
func TestRestart_FinishesWhatWasCutShort(t *testing.T) {
	for name, cut := range map[string]func(*rig, *Driver, string, record){
		"a create": func(_ *rig, d *Driver, key string, rec record) {
			rec.ID = ""
			must(t, d.records.Save(key, rec))
		},
		"a close": func(_ *rig, d *Driver, key string, rec record) {
			rec.Ending = true
			must(t, d.records.Save(key, rec))
		},
		"a create, before its record says what runs": func(_ *rig, d *Driver, key string, rec record) {
			must(t, d.records.Save(key, record{Version: recordVersion, Cwd: rec.Cwd}))
		},
		"a session whose record is gone": func(_ *rig, d *Driver, key string, rec record) { d.forgetRecord(key) },
		"a close, and the server has died": func(_ *rig, d *Driver, key string, rec record) {
			rec.Ending = true
			must(t, d.records.Save(key, rec))
			must(t, syscall.Kill(rec.Server.Pid, syscall.SIGKILL)) // so nothing names what it started
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			cwd := t.TempDir()
			s := mustCreate(t, d, in(cwd))
			left := r.leaveBehind(cwd)
			held := d.find(s.ID)
			must(t, d.Shutdown())
			cut(r, d, held.key, held.rec)
			d = open(t, cfg)
			eventually(t, "the seat is free", func() bool { return seatOf(d, held.rec.Seat).State == seatFree })
			eventually(t, "the record is gone", func() bool {
				e, _ := os.ReadDir(d.records.Dir())
				return len(e) == 0
			})
			for i, p := range left {
				if p.runs() {
					t.Errorf("process %d a tool left behind still runs", i)
				}
			}
			r.nothingLeft(d, "the restart")
		})
	}
	t.Run("a record that cannot be read is left alone", func(t *testing.T) {
		r, cfg := sessionRig(t)
		d := open(t, cfg)
		addAccount(t, r, d, "one@example.test")
		s := mustCreate(t, d, in(t.TempDir()))
		held := d.find(s.ID)
		must(t, d.Shutdown())
		must(t, os.WriteFile(d.sessionDir(held.key)+".json", []byte("{"), 0o600))
		d2 := open(t, cfg)
		time.Sleep(200 * time.Millisecond)
		if got := seatOf(d2, held.rec.Seat); got.State != seatHeld || !strings.Contains(r.logged(), held.key) {
			t.Errorf("the seat is %+v; logged %s", got, r.logged())
		}
		must(t, d2.Shutdown())
		must(t, d.records.Save(held.key, held.rec))
		d3 := open(t, cfg)
		mustClose(t, d3, s)
		r.nothingLeft(d3, "the close")
	})
}

// The service is killed, and not stopped, in the middle of a create: it cleans nothing,
// and the next start does.
func TestRestart_AfterTheServiceWasKilledInACreate(t *testing.T) {
	for name, at := range map[string]string{"the account is asked for": "account/read", "the guard is asked to prove itself": "turn/start"} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			must(t, d.Shutdown())
			r.script(script{MuteAt: at})
			cwd := t.TempDir()
			service := exec.Command(sandbox.Launcher(), serviceArg, r.pkg, r.state, cfg.Guard.Program, cfg.Guard.Files[0], cwd)
			must(t, service.Start())
			eventually(t, "the server runs", func() bool { return len(r.startsIn(cwd)) == 1 })
			if at == "turn/start" {
				eventually(t, "the thread is started", func() bool { _, err := os.Stat(filepath.Join(cwd, threadFile)); return err == nil })
			}
			must(t, service.Process.Kill())
			_ = service.Wait()
			if len(r.ours()) == 0 {
				t.Fatal("nothing was left running, so the case is not made")
			}
			// muster #989: what a kill in the middle of a save leaves.
			records := filepath.Join(r.state, folderName, sessionsName)
			must(t, os.WriteFile(filepath.Join(records, ".planted.tmp123"), []byte("{"), 0o600))
			d = open(t, cfg)
			eventually(t, "the seat is free", func() bool { return d.seats.view().Seats[0].State == seatFree })
			eventually(t, "the record is gone", func() bool {
				e, _ := os.ReadDir(d.records.Dir())
				return len(e) == 0
			})
			r.nothingLeft(d, "the restart")
			r.script(script{})
			mustClose(t, d, mustCreate(t, d, in(t.TempDir())))
		})
	}
}

// muster #921: a create takes a home of the account it names, and no other one
// stands in. The session says which account it runs on, named or not.
func TestCreate_OnTheAccountItNames(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	one := addAccount(t, r, d, "one@example.test")
	addAccount(t, r, d, "one@example.test") // the default has a home to spare
	two := addAccount(t, r, d, "two@example.test")
	named := in(t.TempDir())
	named.Account = two
	s := mustCreate(t, d, named)
	if s.Account != two || s.AccountDigest != two {
		t.Errorf("the named session says %q, digest %q", s.Account, s.AccountDigest)
	}

	_, err := create(d, named)
	if kind, reason, retry := kindOf(err); kind != fleet.ErrorConflict || reason != fleet.ReasonNoFreeSeat || !retry || !strings.Contains(err.Error(), "named account") {
		t.Errorf("with the account's one home taken: %v", err)
	}
	for _, seat := range d.seats.view().Seats {
		if seat.Account == one && seat.State != seatFree {
			t.Errorf("a home of another account was taken: %+v", seat)
		}
	}

	unnamed := mustCreate(t, d, in(t.TempDir()))
	if unnamed.Account != one || unnamed.AccountDigest != one {
		t.Errorf("the session on the default says %q, digest %q", unnamed.Account, unnamed.AccountDigest)
	}

	want := map[string]string{s.ID: two, unnamed.ID: one}
	says := func(when string) {
		t.Helper()
		got := map[string]string{}
		for _, one := range sessions(t, d) {
			got[one.ID] = one.Account
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s the list says %v, want %v", when, got, want)
		}
	}
	says("after the creates")
	must(t, d.Shutdown())
	d = open(t, cfg)
	says("after a restart")
}

// muster #989: a start removes what a save that was cut short left in the record
// folder, and nothing else.
func TestRestart_RemovesAHalfSavedRecord(t *testing.T) {
	r := newRig(t)
	records := filepath.Join(r.state, folderName, sessionsName)
	d := r.driver(quick())
	must(t, d.Shutdown())
	must(t, os.WriteFile(filepath.Join(records, "."+newSeatID()+".tmp123"), []byte("{"), 0o600))
	must(t, os.Mkdir(filepath.Join(records, ".folder.tmp1"), 0o700))
	for _, other := range []string{"notes.txt", ".hidden", "kept.tmp123"} {
		must(t, os.WriteFile(filepath.Join(records, other), nil, 0o600))
	}
	r.driver(quick())
	entries, err := os.ReadDir(records)
	must(t, err)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := []string{".folder.tmp1", ".hidden", "kept.tmp123", "notes.txt"}; !slices.Equal(left, want) {
		t.Errorf("the start left %v, want %v", left, want)
	}
}

// The steps of a create before anything runs, each as a crash leaves it.
func TestRestart_FinishesACreateCutBeforeItsServer(t *testing.T) {
	for step, name := range []string{"the record", "the seat", "the folder"} {
		t.Run("after "+name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			key := newSeatID()
			must(t, d.records.Save(key, record{Version: recordVersion, Cwd: "/"}))
			if step >= 1 {
				_, err := d.seats.take(key, "")
				must(t, err)
			}
			if step >= 2 {
				must(t, os.MkdirAll(filepath.Join(d.sessionDir(key), keeperName), 0o700))
			}
			must(t, d.Shutdown())
			d = open(t, cfg)
			eventually(t, "the record is gone", func() bool {
				e, _ := os.ReadDir(d.records.Dir())
				return len(e) == 0
			})
			r.nothingLeft(d, "the restart")
		})
	}
}

// A create is cut when the service stops or its caller leaves, and leaves nothing.
func TestCreate_CutShort(t *testing.T) {
	for name, stop := range map[string]bool{"the service stops": true, "the caller leaves": false} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			r.script(script{MuteAt: "turn/start"})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cwd := t.TempDir()
			failed := make(chan error, 1)
			go func() {
				_, err := d.Create(ctx, fleet.Request{}, "k", in(cwd))
				failed <- err
			}()
			eventually(t, "the thread is started", func() bool { _, err := os.Stat(filepath.Join(cwd, threadFile)); return err == nil })
			if stop {
				must(t, d.Shutdown())
			} else {
				cancel()
			}
			err := <-failed
			if kind, _, _ := kindOf(err); err == nil || kind == fleet.ErrorUnsupported {
				t.Errorf("the create ended with %v", err)
			}
			r.nothingLeft(d, name)
		})
	}
}

func TestCreate_OneKeyIsOneSession(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	for range 3 {
		addAccount(t, r, d, "one@example.test")
	}
	spec := in(t.TempDir())
	type answer struct {
		s   fleet.Session
		err error
	}
	got := make(chan answer, 4)
	for range 4 {
		go func() {
			s, err := d.Create(t.Context(), fleet.Request{BodyDigest: "a"}, "one-key", spec)
			got <- answer{s, err}
		}()
	}
	var s fleet.Session
	fresh := 0
	for range 4 {
		a := <-got
		must(t, a.err)
		if s.ID != "" && a.s.ID != s.ID {
			t.Error("one key made two sessions")
		}
		if s = a.s; !a.s.Replayed {
			fresh++
		}
	}
	if fresh != 1 || len(sessions(t, d)) != 1 {
		t.Errorf("%d answers were no repeat, and there are %d sessions", fresh, len(sessions(t, d)))
	}
	_, err := d.Create(t.Context(), fleet.Request{BodyDigest: "b"}, "one-key", spec)
	if _, reason, _ := kindOf(err); reason != fleet.ReasonIdempotencyKeyReused {
		t.Errorf("another body: %v", err)
	}
	mustClose(t, d, s)
	_, err = d.Create(t.Context(), fleet.Request{BodyDigest: "a"}, "one-key", spec)
	if _, reason, _ := kindOf(err); reason != fleet.ReasonReplayOfEndedSession {
		t.Errorf("after the close: %v", err)
	}
	r.nothingLeft(d, "the close")
}

// Through the service's routes: the machine's rules on a create still apply, and a
// create with no sandbox never gets one it did not ask for.
func TestRoutes_ASessionIsCreatedAndClosed(t *testing.T) {
	r, cfg := sessionRig(t)
	c := serve(t, cfg)
	c.signIn(r, "one@example.test")
	row := c.row()
	if row.Status == fleet.RuntimeUnavailable || row.Capabilities.Sandbox == nil || len(row.Capabilities.Sandbox.Network) != 1 {
		t.Fatalf("the row says %s: %s %+v", row.Status, row.Reason, row.Capabilities.Sandbox)
	}
	cwd := t.TempDir()
	var e fleet.Error
	c.call("POST", "/v1/machines/testbox/sessions", `{"cwd":"`+cwd+`","runtime":"codex"}`, 501, &e)
	if e.Kind != fleet.ErrorUnsupported || !strings.Contains(e.Message, "sandbox") || len(r.startsIn(cwd)) != 0 {
		t.Errorf("without a sandbox: %+v", e)
	}
	var s fleet.Session
	c.call("POST", "/v1/machines/testbox/sessions", `{"cwd":"`+cwd+`","runtime":"codex","name":"build","sandbox":{}}`, 201, &s)
	if s.ID == "" || s.State.Status != fleet.StatusIdle || s.State.Sandbox == nil {
		t.Errorf("the create answered %+v", s)
	}
	if a := c.accounts()[0]; *a.SeatsFree != 0 || *a.Sessions != 1 {
		t.Errorf("the account reads %+v", a)
	}
	path := "/v1/machines/testbox/sessions/" + s.ID
	var got fleet.DeliveryReceipt
	c.call("POST", path+"/input", `{"text":"hello"}`, 200, &got)
	if got.Outcome != fleet.OutcomeSubmitted {
		t.Errorf("a message answered %+v", got)
	}
	c.call("POST", path+"/interrupt", `{}`, 202, nil)
	ids := func() (out []string) {
		var list fleet.Collection[fleet.Session]
		c.call("GET", "/v1/sessions", "", 200, &list)
		for _, s := range list.Items() {
			out = append(out, s.ID)
		}
		return out
	}
	if got := ids(); !slices.Equal(got, []string{s.ID}) {
		t.Errorf("the list has %v", got)
	}
	c.call("DELETE", path, "", 202, nil)
	if got := ids(); len(got) != 0 {
		t.Errorf("after the close the list has %v", got)
	}
	if a := c.accounts()[0]; *a.SeatsFree != 1 || *a.Sessions != 0 {
		t.Errorf("after the close the account reads %+v", a)
	}
	r.nothingRuns("the close")
}

// muster #926: a create whose name the service holds for another session is
// numbered.
func TestCreate_NumbersAHeldName(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	ctx := driver.WithNameClaim(t.Context(), func(name string) bool { return name != "build" })
	spec := in(t.TempDir())
	spec.Name = "build"
	s, err := d.Create(ctx, fleet.Request{}, "held", spec)
	must(t, err)
	if s.Name != "build-2" {
		t.Errorf("the create answered the name %q, want build-2", s.Name)
	}
	mustClose(t, d, s)
}

// muster #935: the icon lives at the end of the name, so numbering a held
// decorated name puts the counter before the decoration.
func TestCreate_NumbersAHeldDecoratedName(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	ctx := driver.WithNameClaim(t.Context(), func(name string) bool { return name != "Name🎨" })
	spec := in(t.TempDir())
	spec.Name = "Name🎨"
	s, err := d.Create(ctx, fleet.Request{}, "held", spec)
	must(t, err)
	if s.Name != "Name-2🎨" {
		t.Errorf("the create answered the name %q, want Name-2🎨", s.Name)
	}
	mustClose(t, d, s)
}

// addOldStartMarker writes `marker` into a record's start block, as a build
// before #935 did (muster #935).
func addOldStartMarker(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	must(t, err)
	var doc map[string]any
	must(t, json.Unmarshal(raw, &doc))
	start, _ := doc["start"].(map[string]any)
	if start == nil {
		t.Fatalf("the record has no start: %s", raw)
	}
	start["marker"] = "💬"
	out, err := json.Marshal(doc)
	must(t, err)
	must(t, os.WriteFile(path, out, 0o600))
}

// muster #935: a record an older build wrote carries the removed marker. It
// loads with the name and sandbox it had, and no marker is on the session.
func TestRestart_AnUpgradedMarkerRecordLoadsWithItsName(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	spec := in(t.TempDir())
	spec.Name = "work💬"
	s := mustCreate(t, d, spec)
	key := d.find(s.ID).key
	must(t, d.Shutdown())
	addOldStartMarker(t, d.sessionDir(key)+".json")
	d = open(t, cfg)
	eventually(t, "the session is idle again", func() bool { return statusOf(t, d, s) == fleet.StatusIdle })
	got := sessions(t, d)
	if len(got) != 1 || got[0].Name != "work💬" || got[0].State.Sandbox == nil {
		t.Fatalf("the upgraded session reads %+v", got)
	}
	raw, err := json.Marshal(got[0])
	must(t, err)
	if strings.Contains(string(raw), `"marker"`) {
		t.Errorf("a marker key was written on the session: %s", raw)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}
