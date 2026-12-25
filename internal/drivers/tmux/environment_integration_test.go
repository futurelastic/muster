//go:build !windows

package tmux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// deadPane reads "<dead> <status>" of a scratch session's pane. About one pane
// in a hundred that ends within milliseconds stays dead with no status until
// another child of the multiplexer's server ends, with or without the wrapper;
// `run-shell` gives it one.
func (r *serverRig) deadPane(session string) string {
	read := func() string {
		o, _ := r.mux("-L", r.name, "display-message", "-p", "-t", "="+session+":", "#{pane_dead} #{pane_dead_status}")
		return strings.TrimSpace(o)
	}
	got := read()
	if got == "1" {
		_, _ = r.mux("-L", r.name, "run-shell", "true")
		got = read()
	}
	return got
}

// muster #836, on a real multiplexer: a create whose login shell is slower than
// the capture window either gives the agent its variables or does not start it,
// and says which. The create itself has answered either way.
//
// Run with FLEET_TMUX_INTEGRATION=1 and a multiplexer on PATH.
func TestASlowLoginShellStartsWithItsEnvironmentOrNotAtAllLiveLinux(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window time.Duration
		starts bool
	}{
		{"inside the window", envCaptureWindow, true},
		{"past the window", 300 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newServerRig(t)
			dir := t.TempDir()
			shell := filepath.Join(dir, "slowshell")
			if err := os.WriteFile(shell, []byte("#!/bin/sh\nsleep 2\nexec /bin/sh \"$@\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			ran := filepath.Join(dir, "ran")
			d := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithLoginShell(shell),
				withEnvWindow(tc.window),
				WithCommandBuilder(func(fleet.SessionSpec, string) []string {
					return []string{"sh", "-c", `printf '%s' "$FLEET_TEST_VALUE" > ` + ran + "; exec sleep 600"}
				}))
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			s, err := d.Create(ctx, testCaller, "k1", fleet.SessionSpec{Name: "slow",
				Cwd: fleet.AbsolutePath(dir), Env: map[string]string{"FLEET_TEST_VALUE": "given"}})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			environment := func() fleet.SessionEnvironment {
				env, err := d.Environment(ctx, testCaller, s.SessionRef)
				if err != nil {
					t.Fatal(err)
				}
				return env
			}

			if tc.starts {
				if !cmdWaitFor(20*time.Second, func() bool { b, _ := os.ReadFile(ran); return string(b) == "given" }) {
					t.Fatal("the agent did not start with its environment")
				}
				if !cmdWaitFor(20*time.Second, func() bool { return environment().Known }) {
					t.Errorf("environment = %+v", environment())
				}
				return
			}

			pane := func() string { return r.deadPane("slow") }
			want := "1 " + strconv.Itoa(envRefusedStatus)
			if !cmdWaitFor(20*time.Second, func() bool { return pane() == want }) {
				t.Fatalf("pane = %q, want a dead pane with status %d", pane(), envRefusedStatus)
			}
			if _, err := os.Stat(ran); !os.IsNotExist(err) {
				t.Error("the agent ran without its environment")
			}
			screen, err := r.mux("-L", r.name, "capture-pane", "-p", "-J", "-t", "=slow:")
			if err != nil || !strings.Contains(screen, "muster: not starting") {
				t.Errorf("the pane does not say why: %q, %v", screen, err)
			}
			if env := environment(); env.Known || !strings.Contains(env.Reason, "withdrawn") {
				t.Errorf("environment = %+v, want the withdrawal", env)
			}
		})
	}
}

// startupShell writes a login shell whose startup files are rc: a wrapper that
// points the real shell at a home of its own, or "" when the machine has no such
// shell.
func startupShell(t *testing.T, shell, rc string) string {
	t.Helper()
	run := shell
	bin, err := exec.LookPath(shell)
	if shell == "ash" {
		bin, err = exec.LookPath("busybox")
		run = "ash"
	} else {
		run = ""
	}
	if err != nil {
		return ""
	}
	home := t.TempDir()
	for _, name := range []string{".zshrc", ".bash_profile", ".profile"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(rc+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Only the files above: a distribution's system-wide zsh files can stop at
	// a prompt of their own (an "insecure directories" question, on a shared
	// runner) before the wrapper is ever reached.
	if err := os.WriteFile(filepath.Join(home, ".zshenv"), []byte("unsetopt GLOBAL_RCS\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "startupshell")
	script := "#!/bin/sh\nHOME=" + home + " ZDOTDIR=" + home + " exec " + bin + " " + run + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

// Startup files that keep an interactive shell from ending when it is told to,
// or that would turn the refusal into another status.
var refusalStartups = []struct{ name, shell, rc string }{
	{"zsh with a running job", "zsh", "sleep 30 &"},
	{"zsh with an exit trap", "zsh", "trap 'exit 0' EXIT"},
	{"zsh with errexit", "zsh", "set -e"},
	{"zsh with a global alias on rm", "zsh", "alias -g rm='rm -i'"},
	{"bash with a running job", "bash", "shopt -s checkjobs; sleep 30 &"},
	{"bash with an exit trap", "bash", "trap 'exit 0' EXIT"},
	{"bash with errexit", "bash", "set -e"},
	{"dash with a stopped job", "dash", "set -m; sleep 30 & kill -STOP $!; sleep 1; jobs >/dev/null"},
	{"dash with an exit trap", "dash", "trap 'exit 0' EXIT"},
	{"ash with a stopped job", "ash", "set -m; sleep 30 & kill -STOP $!; sleep 1; jobs >/dev/null"},
}

// muster #836: a refusal is final. Run in real panes, because an interactive
// shell declines `exit` only when it has a terminal and jobs.
func TestARefusalIsFinalWhateverTheStartupFilesLeftLiveLinux(t *testing.T) {
	type refusal struct {
		name, shell, rc, staged, says string
	}
	var cases []refusal
	for _, s := range refusalStartups {
		// No staged file: it was withdrawn before the shell came for it.
		cases = append(cases, refusal{s.name, s.shell, s.rc, "", "muster: not starting: the environment"})
	}
	for _, shell := range []string{"zsh", "bash", "dash", "ash"} {
		// A name the startup files hold read-only: the value the create gave
		// cannot be set, and the machine's own would be used instead.
		cases = append(cases, refusal{shell + " with a read-only name", shell, "readonly FLEET_TEST_VALUE=/machine/own",
			"FLEET_TEST_OTHER=1\nFLEET_TEST_VALUE=given\n", "FLEET_TEST_VALUE"})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newServerRig(t)
			shell := startupShell(t, tc.shell, tc.rc)
			if shell == "" {
				t.Skip("no " + tc.shell + " on this machine")
			}
			d := New("testbox", WithBinary(r.wrapper), WithServer(r.name))
			dir := t.TempDir()
			staged := filepath.Join(dir, "spec-env-test")
			if tc.staged != "" {
				if err := os.WriteFile(staged, []byte(tc.staged), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ran := filepath.Join(dir, "ran")
			argv := loginWrap(shell, "", staged, dir, []string{"/bin/sh", "-c", ": > " + ran + "; exec sleep 600"})
			args := append([]string{"new-session", "-d", "-x", "200", "-s", "refused", "-c", dir, "--"}, argv...)
			args = append(args, ";", "set-option", "-t", "refused", "remain-on-exit", "on")
			if _, err := d.newSession(context.Background(), "refused", args); err != nil {
				t.Fatal(err)
			}
			pane := func() string { return r.deadPane("refused") }
			want := "1 " + strconv.Itoa(envRefusedStatus)
			if !cmdWaitFor(20*time.Second, func() bool { return pane() == want }) {
				screen, _ := r.mux("-L", r.name, "capture-pane", "-p", "-J", "-t", "=refused:")
				_, ranErr := os.Stat(ran)
				t.Fatalf("pane = %q, want %q (agent started: %v)\n%s", pane(), want, ranErr == nil, strings.TrimSpace(screen))
			}
			if _, err := os.Stat(ran); !os.IsNotExist(err) {
				t.Error("the agent ran")
			}
			screen, err := r.mux("-L", r.name, "capture-pane", "-p", "-J", "-S", "-", "-t", "=refused:")
			if err != nil || !strings.Contains(screen, tc.says) {
				t.Errorf("the pane does not say %q: %q, %v", tc.says, screen, err)
			}
			if strings.Contains(screen, staged) {
				t.Errorf("the pane names the staged file: %q", screen)
			}
		})
	}
}

// The same startup files refuse nothing when the variables are there and can be
// set: the agent starts with all of them and the file is gone.
func TestStartupFilesDoNotRefuseAGoodStartLiveLinux(t *testing.T) {
	for _, tc := range refusalStartups {
		t.Run(tc.name, func(t *testing.T) {
			r := newServerRig(t)
			shell := startupShell(t, tc.shell, tc.rc)
			if shell == "" {
				t.Skip("no " + tc.shell + " on this machine")
			}
			d := New("testbox", WithBinary(r.wrapper), WithServer(r.name))
			dir := t.TempDir()
			staged := filepath.Join(dir, "spec-env-test")
			if err := os.WriteFile(staged, []byte("FLEET_TEST_FIRST=one\nFLEET_TEST_LAST=two\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ran := filepath.Join(dir, "ran")
			argv := loginWrap(shell, "", staged, dir, []string{"/bin/sh", "-c",
				`printf '%s %s' "$FLEET_TEST_FIRST" "$FLEET_TEST_LAST" > ` + ran + "; exec sleep 600"})
			args := append([]string{"new-session", "-d", "-s", "good", "-c", dir, "--"}, argv...)
			args = append(args, ";", "set-option", "-t", "good", "remain-on-exit", "on")
			if _, err := d.newSession(context.Background(), "good", args); err != nil {
				t.Fatal(err)
			}
			var got []byte
			if !cmdWaitFor(20*time.Second, func() bool {
				got, _ = os.ReadFile(ran)
				return string(got) == "one two"
			}) {
				screen, _ := r.mux("-L", r.name, "capture-pane", "-p", "-J", "-t", "=good:")
				t.Fatalf("the agent saw %q, want %q\n%s", got, "one two", strings.TrimSpace(screen))
			}
			if _, err := os.Stat(staged); !os.IsNotExist(err) {
				t.Errorf("the staged file is still there: %v", err)
			}
		})
	}
}

// A refused sign-in is never a sign-in: its CLI did not run, so nothing it could
// report afterwards belongs to it (muster #836).
func TestCredentialLoginLiveARefusedSignInIsNeverApprovedLiveLinux(t *testing.T) {
	for _, s := range []struct{ name, shell, rc string }{
		{"zsh with a running job", "zsh", "sleep 30 &"},
		{"bash with a running job", "bash", "shopt -s checkjobs; sleep 30 &"},
		// Status 0 from a shell that never reached the wrapper at all.
		{"a startup file that ends the sign-in shell with 0", "bash", "[ -e \"$HOME/quit\" ] && { rm \"$HOME/quit\"; exit 0; }"},
	} {
		shell := startupShell(t, s.shell, s.rc)
		if shell == "" {
			// Left out, not skipped: CI reads a skipped sign-in probe as a
			// failure, and this machine has nothing to measure.
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			g := newSignInRig(t)
			// Already signed in, so that a status read after the attempt would
			// approve it.
			mkdirs(t, g.stateDir())
			if err := os.WriteFile(g.marker("signed-in"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			// The wrapper's staged file is $5; it goes before the shell reads it,
			// as the service's withdrawal does.
			late := filepath.Join(t.TempDir(), "lateshell")
			quit := ""
			if strings.HasPrefix(s.name, "a startup file") {
				quit = "  : > \"$(sed -n 's/^HOME=\\([^ ]*\\) .*/\\1/p' " + shell + ")/quit\"\n"
			}
			script := "#!/bin/sh\ncase \" $* \" in *\" auth login\"*)\n  rm -f \"$5\"\n" + quit +
				"  ;;\nesac\nexec " + shell + " \"$@\"\n"
			if err := os.WriteFile(late, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			g.driver.shell = late

			start, err := g.driver.StartLogin(signInProvider)
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			got := start
			if !cmdWaitFor(60*time.Second, func() bool {
				if got.State != fleet.LoginPending && got.State != fleet.LoginProving {
					return true
				}
				cur, err := g.driver.LoginStatus(signInProvider, start.ID)
				if err == nil {
					got = cur
				}
				return false
			}) {
				t.Fatalf("the attempt is still %q", got.State)
			}
			if got.State != fleet.LoginFailed {
				t.Errorf("outcome = %+v, want failed", got)
			}
		})
	}
}
