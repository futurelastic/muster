//go:build linux || darwin

package main

// muster #985, end to end: this test binary run as muster, against a state
// directory a real driver keeps, with small shell scripts as the command.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/state"
)

type runDefaultRig struct {
	t                *testing.T
	home, state, cfg string
	// folders are two prepared account folders, "a" and "b".
	folders map[string]string
	driver  *tmux.Driver
}

func newRunDefaultRig(t *testing.T) *runDefaultRig {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &runDefaultRig{t: t, home: filepath.Join(base, "home"), state: filepath.Join(base, "state"),
		folders: map[string]string{}}
	r.cfg = filepath.Join(r.home, ".claude")
	projects, sessions := filepath.Join(r.cfg, "projects"), filepath.Join(r.cfg, "sessions")
	root := filepath.Join(r.state, "accounts")
	for _, dir := range []string{projects, sessions, root} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st, err := state.Open(r.state)
	if err != nil {
		t.Fatal(err)
	}
	r.driver = tmux.New("testbox", tmux.WithState(st), tmux.WithRecordRoot(projects),
		tmux.WithProcessSessionsRoot(sessions), tmux.WithAccountFolders(tmux.AccountFolderOptions{}))
	folders := accountfolder.New(accountfolder.Options{Root: root, ConfigDir: r.cfg,
		StateFile: filepath.Join(r.home, ".claude.json"), ProjectsDir: projects, SessionsDir: sessions})
	for _, id := range []string{"a", "b"} {
		r.folders[id] = filepath.Join(root, id)
		if _, err := folders.Prepare(r.folders[id]); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (r *runDefaultRig) choose(id string) {
	r.t.Helper()
	if _, err := r.driver.SetDefaultAccount(context.Background(), id); err != nil {
		r.t.Fatal(err)
	}
}

// script writes an executable shell script and answers its path.
func (r *runDefaultRig) script(name, body string) string {
	r.t.Helper()
	path := filepath.Join(r.home, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		r.t.Fatal(err)
	}
	return path
}

// planted is a caller's environment that asks for another credential.
var planted = []string{
	"ANTHROPIC_API_KEY=planted-key",
	"ANTHROPIC_AUTH_TOKEN=planted-token",
	"CLAUDE_CODE_OAUTH_TOKEN=planted-oauth",
	"CLAUDE_CONFIG_DIR=/planted/folder",
	"CLAUDE_CONFIG_DIR=/planted/again",
}

// command is exe run with args in the rig's home and a caller's environment, in
// which the test binary behaves as muster.
func (r *runDefaultRig) command(exe string, args ...string) *exec.Cmd {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	r.t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = r.home
	cmd.Env = append([]string{asMainEnv + "=1", "HOME=" + r.home, "PATH=" + os.Getenv("PATH"),
		"GORACE=atexit_sleep_ms=0"}, planted...)
	return cmd
}

// run is `muster run-default --state-dir=… -- command…`.
func (r *runDefaultRig) run(stdin string, command ...string) (code int, stdout, stderr string) {
	r.t.Helper()
	cmd := r.command(testExe(r.t), append([]string{"run-default", "--state-dir=" + r.state, "--"}, command...)...)
	cmd.Stdin = strings.NewReader(stdin)
	return runIt(r.t, cmd)
}

func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func runIt(t *testing.T, cmd *exec.Cmd) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		t.Fatal(err)
	}
	return code, out.String(), errb.String()
}

// showCredentials prints what of the credential variables reached the command.
const showCredentials = `env | grep -E '^(ANTHROPIC_API_KEY|ANTHROPIC_AUTH_TOKEN|CLAUDE_CODE_OAUTH_TOKEN|CLAUDE_CONFIG_DIR)=' || true`

func TestRunDefaultFollowsTheDefaultWhateverTheCallerInherits(t *testing.T) {
	r := newRunDefaultRig(t)
	show := r.script("show", showCredentials+"\n")
	for _, step := range []struct{ choose, want string }{
		{"", ""}, // nothing chosen yet: the machine's own sign-in
		{"a", "CLAUDE_CONFIG_DIR=" + r.folders["a"] + "\n"},
		{"b", "CLAUDE_CONFIG_DIR=" + r.folders["b"] + "\n"},
		{"_primary", ""},
	} {
		if step.choose != "" {
			r.choose(step.choose)
		}
		if code, out, errs := r.run("", show); code != 0 || errs != "" || out != step.want {
			t.Errorf("default %q: exit %d, stdout %q, stderr %q; want %q", step.choose, code, out, errs, step.want)
		}
	}
}

func TestRunDefaultStartsNothingWhenTheDefaultIsGone(t *testing.T) {
	r := newRunDefaultRig(t)
	r.choose("a")
	if err := os.RemoveAll(r.folders["a"]); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(r.home, "started")
	code, out, errs := r.run("", r.script("touch", ": > "+mark+"\n"))
	if code != runRefused || out != "" || strings.Count(errs, "\n") != 1 || !strings.Contains(errs, "no longer held") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	for _, secret := range []string{"planted", r.home, r.state} {
		if strings.Contains(errs, secret) {
			t.Errorf("the refusal %q holds %q", errs, secret)
		}
	}
	if _, err := os.Lstat(mark); !os.IsNotExist(err) {
		t.Errorf("the command ran: %v", err)
	}
}

func TestRunDefaultPassesArgumentsStreamsAndStatusThrough(t *testing.T) {
	r := newRunDefaultRig(t)
	echo := r.script("echo", `for a in "$@"; do printf '[%s]' "$a"; done; printf 'in=%s' "$(cat)"; echo err >&2`+"\n")
	args := []string{"two words", "", "line\nbreak", "--help", "--", "--state-dir=x", "-h"}
	code, out, errs := r.run("typed\nby the caller", append([]string{echo}, args...)...)
	want := ""
	for _, a := range args {
		want += "[" + a + "]"
	}
	want += "in=typed\nby the caller"
	if code != 0 || out != want || errs != "err\n" {
		t.Errorf("exit %d, stdout %q, stderr %q; want %q", code, out, errs, want)
	}
	for _, status := range []int{0, 1, 2, 42, 125, 126, 127} {
		if code, _, errs := r.run("", "sh", "-c", "exit "+strconv.Itoa(status)); code != status || errs != "" {
			t.Errorf("exit %d, stderr %q; want %d", code, errs, status)
		}
	}
}

// The command takes muster's place: a signal sent to the process that was started
// reaches it, and what ends it ends that process.
func TestRunDefaultPassesSignalsThrough(t *testing.T) {
	r := newRunDefaultRig(t)
	trap := r.script("trap", `n=0
for s in TERM INT HUP; do trap "echo $s; n=\$((n+1))" $s; done
echo $$
while [ $n -lt 3 ]; do sleep 0.02; done
exit 7
`)
	cmd := r.command(testExe(t), "run-default", "--state-dir="+r.state, "--", trap)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(pipe)
	line := func() string {
		s, err := lines.ReadString('\n')
		if err != nil {
			t.Fatalf("reading the command: %v", err)
		}
		return strings.TrimSpace(s)
	}
	if got, want := line(), strconv.Itoa(cmd.Process.Pid); got != want {
		t.Errorf("the command's process is %s, the one started is %s", got, want)
	}
	for _, s := range []struct {
		name string
		send syscall.Signal
	}{{"TERM", syscall.SIGTERM}, {"INT", syscall.SIGINT}, {"HUP", syscall.SIGHUP}} {
		if err := cmd.Process.Signal(s.send); err != nil {
			t.Fatal(err)
		}
		if got := line(); got != s.name {
			t.Errorf("after %s the command said %q", s.name, got)
		}
	}
	_, _ = io.Copy(io.Discard, lines)
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Errorf("ended with %v, want status 7", err)
	}

	err = r.command(testExe(t), "run-default", "--state-dir="+r.state, "--", "sh", "-c", "kill -TERM $$").Run()
	if !errors.As(err, &exit) {
		t.Fatalf("ended with %v, want a signal", err)
	}
	if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Errorf("ended with %v, want killed by TERM", err)
	}
}

func TestRunDefaultRefusalsBeforeTheStart(t *testing.T) {
	r := newRunDefaultRig(t)
	plain := filepath.Join(r.home, "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		args []string
		code int
		say  string
	}{
		"no separator":      {[]string{"true"}, 2, "put -- before the command"},
		"nothing after it":  {[]string{"--"}, 2, "name a command"},
		"a word before it":  {[]string{"claude", "--", "x"}, 2, "unexpected argument"},
		"not found by name": {[]string{"--", "no-such-program-985"}, runNotFound, "not found"},
		"not found by path": {[]string{"--", filepath.Join(r.home, "absent")}, runNotFound, "not found"},
		"not executable":    {[]string{"--", plain}, runNotStarted, "could not be started"},
		"a directory":       {[]string{"--", r.home}, runNotStarted, "could not be started"},
		"no service here":   {[]string{"--state-dir=" + filepath.Join(r.home, "elsewhere"), "--", "true"}, runRefused, "no muster service"},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"run-default", "--state-dir=" + r.state}, c.args...)
			code, out, errs := runIt(t, r.command(testExe(t), args...))
			if code != c.code || out != "" || strings.Count(errs, "\n") != 1 || !strings.Contains(errs, c.say) {
				t.Errorf("exit %d, stdout %q, stderr %q; want %d saying %q", code, out, errs, c.code, c.say)
			}
		})
	}
}

// The service holds its state directory while it runs; a run beside it reads it
// all the same. With no service at all is every other test here.
func TestRunDefaultWorksBesideARunningService(t *testing.T) {
	r := newRunDefaultRig(t)
	lock, err := state.Acquire(r.state)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	r.choose("b")
	code, out, errs := r.run("", r.script("show", showCredentials+"\n"))
	if code != 0 || out != "CLAUDE_CONFIG_DIR="+r.folders["b"]+"\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
}

// The script the client guide gives for a setting that takes one path, as it is
// written there, with the three paths filled in and an empty PATH.
func TestRunDefaultOnePathScriptInTheClientGuide(t *testing.T) {
	guide, err := os.ReadFile(filepath.Join("..", "..", "docs", "client-guide.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(strings.ReplaceAll(string(guide), "\r\n", "\n"), "```sh\n#!/bin/sh\n")
	body, _, closed := strings.Cut(rest, "```")
	if !found || !closed || !strings.Contains(body, "run-default") {
		t.Fatalf("the client guide gives no script: %q", body)
	}
	r := newRunDefaultRig(t)
	r.choose("a")
	stub := r.script("stub", `echo "$CLAUDE_CONFIG_DIR"; printf '[%s]' "$@"; exit 3`+"\n")
	for placeholder, path := range map[string]string{
		"/path/to/muster": testExe(t), "/path/to/state": r.state, "/path/to/claude": stub,
	} {
		if !strings.Contains(body, placeholder) {
			t.Fatalf("the script does not name %s: %q", placeholder, body)
		}
		body = strings.ReplaceAll(body, placeholder, "'"+path+"'")
	}
	cmd := r.command(r.script("one-path", body), "one", "two words")
	cmd.Env = append(cmd.Env, "PATH=")
	code, out, errs := runIt(t, cmd)
	if want := r.folders["a"] + "\n[one][two words]"; code != 3 || out != want || errs != "" {
		t.Errorf("exit %d, stdout %q, stderr %q; want %q", code, out, errs, want)
	}
}
