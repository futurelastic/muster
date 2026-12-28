package tmux

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// The record must never contain a VALUE.
//
// The whole reason a created session goes through a login shell is that the
// shell exports credentials. A record of that environment which carried values
// would put those credentials into an API response, into whatever logs it, and
// into any client that caches one — which is a worse defect than the one being
// fixed.
//
// So this runs the real record script through a real shell, with a real
// secret-shaped variable exported, and asserts the value does not appear.
func TestEnvironmentRecordNeverContainsAValue(t *testing.T) {
	sh := shellForTest(t)
	dir := t.TempDir()
	record := filepath.Join(dir, "rec")

	const secret = "s3cr3t-value-that-must-not-appear"
	cmd := exec.Command(sh, "-c", envRecordScript, "muster", record, "", "", "/bin/echo", "ran")
	cmd.Env = append(os.Environ(), "FLEET_TEST_TOKEN="+secret)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wrapper failed: %v (%s)", err, out)
	}

	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("no record written: %v", err)
	}
	body := string(raw)
	if strings.Contains(body, secret) {
		t.Fatal("the record contains a variable's VALUE; this would publish credentials " +
			"through an ordinary read")
	}
	if !strings.Contains(body, "FLEET_TEST_TOKEN") {
		t.Error("the record does not list the variable's NAME, which is the thing it is for: " +
			"a reader has to be able to see that a credential is present")
	}
	// Nothing after the PATH line may carry an '=' at all — that is the
	// structural guarantee, stronger than "this one secret is absent".
	for i, line := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		if i == 0 {
			continue // PATH, which is deliberately a value
		}
		if strings.Contains(line, "=") {
			t.Errorf("line %d %q carries an '='; only names belong here", i, line)
		}
	}
}

// A value containing a newline must not fabricate a variable name.
//
// The naive form of this extraction — `env | sed 's/=.*//'` — reads each line
// of a multi-line value as another variable, so a value containing the text
// "FAKE=injected" produces a variable named FAKE that does not exist. Verified
// by measurement before choosing the NUL-separated form; this pins the
// difference, because the naive form looks correct and is cheaper.
func TestEnvironmentRecordDoesNotInventNamesFromMultilineValues(t *testing.T) {
	sh := shellForTest(t)
	dir := t.TempDir()
	record := filepath.Join(dir, "rec")

	cmd := exec.Command(sh, "-c", envRecordScript, "muster", record, "", "", "/bin/echo", "ran")
	cmd.Env = append(os.Environ(), "FLEET_TEST_MULTI=first\nPHANTOM=injected\nlast")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wrapper failed: %v (%s)", err, out)
	}

	_, names := parseEnvRecord(readFile(t, record))
	for _, n := range names {
		if n == "PHANTOM" {
			t.Fatal("a variable name was invented out of another variable's value; the record " +
				"is reporting an environment the session does not have")
		}
	}
	if !contains(names, "FLEET_TEST_MULTI") {
		t.Error("the real variable is missing from the record")
	}
}

// muster #836: a login shell slower than the capture window finds its staged
// file withdrawn. The agent must not run without the variables, and the pane
// must say why.
func TestWrapperDoesNotRunTheAgentWhenItsStagedEnvironmentIsGone(t *testing.T) {
	sh := shellForTest(t)
	dir := t.TempDir()
	record := filepath.Join(dir, "rec")
	staged := filepath.Join(dir, "staged")
	if err := os.WriteFile(staged, []byte("CLAUDE_CONFIG_DIR=/an/account\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Removed after it was named on the command and before the shell reads it.
	cmd := exec.Command(sh, "-c", envRecordScript, "muster", record, staged, "", "/bin/echo", "AGENT-RAN")
	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()

	wantRefused(t, out, err, staged)
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("a record was written for a session that did not start: %v", err)
	}
}

// The file is removed before its lines are applied, so a staged PATH cannot take
// `rm` away from the wrapper and turn a good start into a refusal.
func TestWrapperAppliesTheStagedEnvironmentAndRemovesTheFile(t *testing.T) {
	sh := shellForTest(t)
	staged := filepath.Join(t.TempDir(), "staged")
	body := "FLEET_TEST_VALUE=a b $(echo no) ; \"q\"\nPATH=/nonexistent\n"
	if err := os.WriteFile(staged, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(sh, "-c", envRecordScript, "muster", "", staged, "",
		"/bin/sh", "-c", `printf '%s|%s' "$FLEET_TEST_VALUE" "$PATH"`).Output()
	if err != nil {
		t.Fatalf("wrapper failed: %v (%s)", err, out)
	}
	if want := `a b $(echo no) ; "q"|/nonexistent`; string(out) != want {
		t.Errorf("the agent saw %q, want %q", out, want)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Errorf("the staged file is still there: %v", err)
	}
}

// Removing the file is what decides between the wrapper and the service: a
// wrapper whose `rm` does not take it must not go on. Here the file goes between
// the open and the claim, as a withdrawal at that instant would take it.
func TestWrapperDoesNotRunTheAgentWhenTheServiceTakesTheFileFirst(t *testing.T) {
	sh := shellForTest(t)
	staged := filepath.Join(t.TempDir(), "staged")
	if err := os.WriteFile(staged, []byte("FLEET_TEST_VALUE=given\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	claim := strings.Index(envRecordScript, `-- "$2"`)
	if claim < 0 {
		t.Fatal("the wrapper no longer removes the staged file by name")
	}
	line := strings.LastIndex(envRecordScript[:claim], "\n") + 1
	script := envRecordScript[:line] + `/bin/rm -- "$2"` + "\n" + envRecordScript[line:]

	out, err := exec.Command(sh, "-c", script, "muster", "", staged, "", "/bin/echo", "AGENT-RAN").CombinedOutput()
	wantRefused(t, out, err, staged)
}

// An `rm` of the caller's own PATH is not the one used: one that answers success
// and removes nothing would leave the service to withdraw a file already applied.
func TestWrapperRemovesTheStagedFileWithTheSystemsOwnRm(t *testing.T) {
	sh := shellForTest(t)
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "rm"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(t.TempDir(), "staged")
	if err := os.WriteFile(staged, []byte("FLEET_TEST_VALUE=given\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, "-c", envRecordScript, "muster", "", staged, "", "/bin/echo", "ran")
	cmd.Env = append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wrapper failed: %v (%s)", err, out)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Errorf("the staged file is still there: %v", err)
	}
}

// A variable the shell will not set is a refusal: the agent would run on the
// machine's own value. The preamble stands for what a startup file left.
func TestWrapperDoesNotRunTheAgentWhenAVariableCannotBeSet(t *testing.T) {
	for _, name := range []string{"sh", "bash", "dash", "zsh"} {
		t.Run(name, func(t *testing.T) {
			sh, err := exec.LookPath(name)
			if err != nil {
				t.Skip("no " + name)
			}
			staged := filepath.Join(t.TempDir(), "staged")
			// The probe is a subshell, so what the startup files hang on a
			// shell's exit, or on a failed command, has to leave it alone.
			for _, also := range []string{"", "trap 'exit 0' EXIT\n", "set -e\n"} {
				if err := os.WriteFile(staged, []byte("FLEET_TEST_OTHER=1\nFLEET_TEST_VALUE=given\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				script := also + "readonly FLEET_TEST_VALUE=/machine/own\n" + envRecordScript
				out, err := exec.Command(sh, "-c", script, "muster", "", staged, "", "/bin/echo", "AGENT-RAN").CombinedOutput()
				wantRefused(t, out, err, staged)
				if !strings.Contains(string(out), "could not set FLEET_TEST_VALUE,") {
					t.Errorf("after %q the refusal does not name the variable: %q", also, out)
				}
				if strings.Contains(string(out), "given") {
					t.Errorf("after %q the refusal prints a value: %q", also, out)
				}
			}
		})
	}
}

// Under `set -e` the refusal still says why and ends with its own status.
func TestWrapperRefusesInFullUnderErrexit(t *testing.T) {
	sh := shellForTest(t)
	missing := filepath.Join(t.TempDir(), "gone")
	out, err := exec.Command(sh, "-e", "-c", envRecordScript, "muster", "", missing, "", "/bin/echo", "AGENT-RAN").CombinedOutput()
	wantRefused(t, out, err, missing)
}

// A working directory that cannot be entered ends the session as final as a
// refusal does: what the startup files hung on exit must not turn it into 0.
func TestWrapperKeepsItsStatusWhenTheDirectoryCannotBeEntered(t *testing.T) {
	sh := shellForTest(t)
	gone := filepath.Join(t.TempDir(), "gone")
	out, err := exec.Command(sh, "-c", "trap 'exit 0' EXIT\n"+envRecordScript,
		"muster", "", "", gone, "/bin/echo", "AGENT-RAN").CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("err = %v, want exit status 1 (%s)", err, out)
	}
	if strings.Contains(string(out), "AGENT-RAN") {
		t.Fatal("the agent ran")
	}
}

// The wrapper reads its own variables as its state, and prints one of them, so
// a caller may not use their names; and it may use no name outside the reserved
// prefix.
func TestTheWrappersOwnVariableNamesAreRefused(t *testing.T) {
	own := regexp.MustCompile(`(?m)(?:^\s*|read -r )([a-z][a-z0-9_]*)(?:=|;)`)
	found := own.FindAllStringSubmatch(envRecordScript, -1)
	if len(found) < 3 {
		t.Fatalf("setup: found only %v in the wrapper", found)
	}
	for _, m := range found {
		if !strings.HasPrefix(m[1], sessionenv.WrapperPrefix) {
			t.Errorf("the wrapper's variable %q is outside the reserved prefix", m[1])
		}
		if err := validateEnv(map[string]string{m[1]: "value"}); err == nil {
			t.Errorf("a caller may set %q", m[1])
		} else if strings.Contains(err.Error(), "value") {
			t.Errorf("the refusal of %q prints the value: %v", m[1], err)
		}
	}
	if err := validateEnv(map[string]string{"FLEET_ENV_BAD": "value"}); err != nil {
		t.Errorf("a name the shell keeps apart is refused: %v", err)
	}
}

func wantRefused(t *testing.T, out []byte, err error, staged string) {
	t.Helper()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != envRefusedStatus {
		t.Fatalf("err = %v, want exit status %d (%s)", err, envRefusedStatus, out)
	}
	if strings.Contains(string(out), "AGENT-RAN") {
		t.Fatal("the agent ran")
	}
	if !strings.Contains(string(out), "muster: not starting") {
		t.Errorf("the pane does not say why: %q", out)
	}
	if strings.Contains(string(out), staged) {
		t.Errorf("the pane names the staged file: %q", out)
	}
}

// What the wrapper does not start, the service says: the create has answered by
// then, so the environment read is where a caller finds out which happened.
func TestAWithdrawnEnvironmentIsReportedOnTheSession(t *testing.T) {
	r := newRetryEnv(t, withEnvWindow(shortWindow))
	s, err := r.create("k", envSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	read := func() fleet.SessionEnvironment {
		env, err := r.d.Environment(context.Background(), testCaller, s.SessionRef)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	// Nothing reads the staged file on a fake multiplexer: the shell that never
	// came in time.
	if !cmdWaitFor(5*time.Second, func() bool { return strings.Contains(read().Reason, "withdrawn") }) {
		t.Fatalf("environment = %+v, want the withdrawal", read())
	}
	if read().Known {
		t.Error("an environment the session never had is reported as known")
	}
	// The record's own wait ends later and knows less: run it to its end.
	never := filepath.Join(t.TempDir(), "never-written")
	r.d.mu.Lock()
	if r.d.envRuns == nil {
		r.d.envRuns = map[string]string{}
	}
	r.d.envRuns[never] = s.ID
	r.d.mu.Unlock()
	r.d.captureEnvironment(never)
	if got := read().Reason; !strings.Contains(got, "withdrawn") {
		t.Errorf("reason = %q, want the withdrawal kept", got)
	}
}

// Neither the answer nor the log says where the staged file was: it is a path
// into the service's state directory, and it says nothing a caller can use.
func TestAWithdrawalDoesNotNameTheStagedFile(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	d := New("testbox", withEnvWindow(shortWindow))
	staged := filepath.Join(t.TempDir(), "spec-env-private")
	if err := os.WriteFile(staged, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.beginEnvironment("s", staged, "")
	d.withdrawStagedEnv(staged)
	env, err := d.Environment(context.Background(), testCaller, fleet.SessionRef{ID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(env.Reason, "withdrawn") || !strings.Contains(logged.String(), `session "s"`) {
		t.Fatalf("setup: reason %q, log %q", env.Reason, logged.String())
	}
	for _, said := range []string{env.Reason, logged.String()} {
		if strings.Contains(said, "spec-env-private") {
			t.Errorf("the staged file is named: %q", said)
		}
	}
}

// A repeat that adopts an earlier attempt's session reports its withdrawal as
// the create itself would have.
func TestAnAdoptedSessionReportsItsWithdrawnEnvironment(t *testing.T) {
	r := newRetryEnv(t, withEnvWindow(shortWindow))
	r.plans = []startPlan{startNever}
	_, err := r.create("k", envSpec(r, "gamma"))
	unknownOutcome(t, err)
	r.addStarted(r.startArgs(0))
	s, err := r.create("k", envSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	var env fleet.SessionEnvironment
	if !cmdWaitFor(5*time.Second, func() bool {
		env, err = r.d.Environment(context.Background(), testCaller, s.SessionRef)
		return err == nil && strings.Contains(env.Reason, "withdrawn")
	}) {
		t.Fatalf("environment = %+v, %v; want the withdrawal", env, err)
	}
}

func TestOnlyAnUnreadEnvironmentOfTheCurrentRunIsReportedWithdrawn(t *testing.T) {
	d := New("testbox", withEnvWindow(shortWindow))
	staged := func() string {
		path := filepath.Join(t.TempDir(), "staged")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	reason := func(id string) string {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.environments[id].Reason
	}

	// The session read it: there is nothing to withdraw and nothing to say.
	read := staged()
	d.beginEnvironment("read", read, "")
	if err := os.Remove(read); err != nil {
		t.Fatal(err)
	}
	d.withdrawStagedEnv(read)
	if got := reason("read"); got != "" {
		t.Errorf("a session that read its environment is reported %q", got)
	}

	// An earlier run's late withdrawal says nothing of the run that took its name.
	first, second := staged(), staged()
	d.beginEnvironment("name", first, "")
	d.beginEnvironment("name", second, "")
	d.withdrawStagedEnv(first)
	if got := reason("name"); got != "" {
		t.Errorf("the later session is reported %q", got)
	}
	d.withdrawStagedEnv(second)
	if got := reason("name"); !strings.Contains(got, "withdrawn") {
		t.Errorf("reason = %q, want the withdrawal", got)
	}
	// And a new run of the name starts with nothing remembered of it.
	d.beginEnvironment("name", "", "")
	if got := reason("name"); got != "" {
		t.Errorf("a new session of the name is reported %q", got)
	}

	// A session renamed inside the window is reported under the name it has.
	third := staged()
	d.beginEnvironment("old", third, "")
	d.rekeySessionState("old", "old")
	d.rekeySessionState("old", "new")
	d.withdrawStagedEnv(third)
	if got := reason("new"); !strings.Contains(got, "withdrawn") {
		t.Errorf("the renamed session reads %q, want the withdrawal", got)
	}
	if got := reason("old"); got != "" {
		t.Errorf("the old name still reads %q", got)
	}
	if n := len(d.envRuns); n != 0 {
		t.Errorf("%d staged files still remembered after every withdrawal", n)
	}
}

// The wrapper must run the agent even when recording is impossible. A
// diagnostic that can cost a session is not worth having.
func TestSessionStartsEvenWhenTheRecordCannotBeWritten(t *testing.T) {
	sh := shellForTest(t)
	unwritable := filepath.Join(t.TempDir(), "no-such-dir", "rec")

	cmd := exec.Command(sh, "-c", envRecordScript, "muster", unwritable, "", "", "/bin/echo", "AGENT-RAN")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the agent did not run when the record was unwritable: %v (%s)", err, out)
	}
	if !strings.Contains(string(out), "AGENT-RAN") {
		t.Errorf("agent output = %q, want it to have run regardless", out)
	}
}

// muster #965: the wrapper writes the PATH line and then the names, and the
// capture took the first non-empty read for the whole record: the session's
// PATH and no names, reported as known. The real script runs here with its
// `env` held at a gate, so the record stays half written while the capture
// polls.
func TestAHalfWrittenEnvironmentRecordIsNotAccepted(t *testing.T) {
	sh := shellForTest(t)
	dir := t.TempDir()
	record := filepath.Join(dir, "rec")
	gate := filepath.Join(dir, "gate")
	held := `env() { while [ ! -e "` + gate + `" ]; do sleep 0.01; done; command env "$@"; }` + "\n" + envRecordScript
	cmd := exec.Command(sh, "-c", held, "muster", record, "", "", "/bin/echo", "ran")
	cmd.Env = append(os.Environ(), "FLEET_TEST_HELD=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	open := func() { _ = os.WriteFile(gate, nil, 0o600) }
	t.Cleanup(func() { open(); _ = cmd.Wait() })
	written := func() bool {
		found, _ := filepath.Glob(record + "*")
		for _, p := range found {
			if info, err := os.Stat(p); err == nil && info.Size() > 0 {
				return true
			}
		}
		return false
	}
	if !cmdWaitFor(10*time.Second, written) {
		t.Fatal("setup: the wrapper wrote nothing")
	}

	d := New("testbox", withEnvWindow(30*time.Second))
	d.beginEnvironment("s", "", record)
	done := make(chan struct{})
	go func() { d.captureEnvironment(record); close(done) }()
	read := func() fleet.SessionEnvironment {
		env, err := d.Environment(context.Background(), testCaller, fleet.SessionRef{ID: "s"})
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	select {
	case <-done:
		t.Fatalf("a half-written record was accepted: %+v", read())
	case <-time.After(3 * envCaptureInterval):
	}

	open()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the finished record was never read")
	}
	if env := read(); !env.Known || !contains(env.Names, "FLEET_TEST_HELD") {
		t.Errorf("environment = %+v, want the whole record", env)
	}
	if left, _ := filepath.Glob(record + "*"); len(left) != 0 {
		t.Errorf("files left behind: %v", left)
	}
}

// A wrapper that never reached its rename leaves the unfinished file, and every
// place that discards a record discards that one with it (muster #965).
func TestAnUnfinishedEnvironmentRecordIsRemovedWithTheRecord(t *testing.T) {
	half := func(t *testing.T) string {
		t.Helper()
		record := filepath.Join(t.TempDir(), "rec")
		if err := os.WriteFile(record+envRecordPartSuffix, []byte("/usr/bin\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return record
	}
	gone := func(t *testing.T, record string) {
		t.Helper()
		if left, _ := filepath.Glob(record + "*"); len(left) != 0 {
			t.Errorf("files left behind: %v", left)
		}
	}

	t.Run("the capture window ends", func(t *testing.T) {
		record := half(t)
		d := New("testbox", withEnvWindow(shortWindow))
		d.beginEnvironment("s", "", record)
		d.captureEnvironment(record)
		env, err := d.Environment(context.Background(), testCaller, fleet.SessionRef{ID: "s"})
		if err != nil {
			t.Fatal(err)
		}
		if env.Known {
			t.Errorf("an unfinished record was accepted: %+v", env)
		}
		gone(t, record)
	})

	t.Run("the attempt is replaced", func(t *testing.T) {
		record := half(t)
		New("testbox").removeAttemptFiles(idemAttempt{RecordPath: record})
		gone(t, record)
	})
}

// A sign-in runs the wrapper with no record to write in one of its steps, and an
// empty path must not become a file in the working directory.
func TestWrapperWritesNothingWhenItIsGivenNoRecordPath(t *testing.T) {
	sh := shellForTest(t)
	dir := t.TempDir()
	cmd := exec.Command(sh, "-c", envRecordScript, "muster", "", "", "", "/bin/echo", "ran")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wrapper failed: %v (%s)", err, out)
	}
	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("the wrapper wrote %v into its working directory", left)
	}
}

// The record still appears when the pipeline that lists the names cannot run: a
// sign-in reads its presence as "the CLI was started" (muster #965).
func TestEnvironmentRecordAppearsWhenItsNamesCannotBeListed(t *testing.T) {
	sh := shellForTest(t)
	record := filepath.Join(t.TempDir(), "rec")
	cmd := exec.Command(sh, "-c", envRecordScript, "muster", record, "", "", "/bin/echo", "ran")
	cmd.Env = append(os.Environ(), "PATH="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wrapper failed: %v (%s)", err, out)
	}
	if _, err := os.Stat(record); err != nil {
		t.Errorf("no record: %v", err)
	}
}

// muster #974: a record whose names could not be listed holds the PATH line
// alone. It is finished, so the capture takes it, and it must not read as a
// session that had no variables.
func TestARecordWhoseNamesCouldNotBeListedIsNotReportedAsKnown(t *testing.T) {
	sh := shellForTest(t)
	record := filepath.Join(t.TempDir(), "rec")
	path := t.TempDir()
	cmd := exec.Command(sh, "-c", envRecordScript, "muster", record, "", "", "/bin/echo", "ran")
	cmd.Env = append(os.Environ(), "PATH="+path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wrapper failed: %v (%s)", err, out)
	}

	d := New("testbox")
	d.beginEnvironment("s", "", record)
	d.captureEnvironment(record)
	env, err := d.Environment(context.Background(), testCaller, fleet.SessionRef{ID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if env.Known || len(env.Names) != 0 {
		t.Errorf("environment = %+v, want the names reported as unknown", env)
	}
	if !strings.Contains(env.Reason, "could not be listed") {
		t.Errorf("reason = %q, want it to say the names could not be listed", env.Reason)
	}
	// What the record did hold is what explains it.
	if len(env.Path) != 1 || env.Path[0] != path {
		t.Errorf("path = %q, want the PATH the record held", env.Path)
	}
}

// #151: the pane must end up in the requested directory even when the process
// that starts it has a working directory that no longer exists.
//
// That is the exact state a long-running multiplexer server hands every new pane
// once its own directory is deleted — and `-c` did not rescue it. This rebuilds
// the state for real: an outer shell enters a directory, deletes it, and only
// then execs the wrapper, so the wrapper inherits a dead cwd exactly as a pane
// does. The control run without a cwd argument proves the state is reproduced
// rather than assumed; without it this test would pass on a machine where the
// reproduction silently failed.
func TestWrapperEntersTheRequestedDirectoryFromADeadInheritedOne(t *testing.T) {
	sh := shellForTest(t)
	base := t.TempDir()
	dead := filepath.Join(base, "dead")
	target := filepath.Join(base, "target dir with spaces")
	for _, d := range []string{dead, target} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	want, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}

	run := func(cwdArg string) (string, error) {
		// A fresh dead directory per run; the outer shell leaves before rmdir
		// could matter to anything but its own child.
		if err := os.MkdirAll(dead, 0o700); err != nil {
			t.Fatal(err)
		}
		outer := `cd -- "$1" && rmdir -- "$1" && shift && exec "$@"`
		cmd := exec.Command(sh, "-c", outer, "outer", dead,
			sh, "-c", envRecordScript, "muster", "", "", cwdArg,
			"/bin/pwd", "-P")
		// stdout only: a shell starting in a dead directory complains about it
		// on stderr (getcwd failures) — which is the reproduction showing
		// itself, not the agent's answer.
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return strings.TrimSpace(string(out) + stderr.String()), err
		}
		return strings.TrimSpace(string(out)), nil
	}

	if out, err := run(""); err == nil && out == want {
		t.Fatalf("control run landed in the target without being asked to (%q); the dead-cwd "+
			"state was not reproduced, so the real assertion below would prove nothing", out)
	}

	out, err := run(target)
	if err != nil {
		t.Fatalf("the wrapper did not run the agent from a dead inherited cwd: %v (%s)", err, out)
	}
	if out != want {
		t.Errorf("agent started in %q, want %q — the explicit cd did not take", out, want)
	}
}

// A directory that cannot be entered ends the pane rather than starting the
// agent somewhere the caller did not name.
func TestWrapperRefusesToRunTheAgentOutsideTheRequestedDirectory(t *testing.T) {
	sh := shellForTest(t)
	missing := filepath.Join(t.TempDir(), "no-such-dir")

	out, err := exec.Command(sh, "-c", envRecordScript, "muster", "", "", missing,
		"/bin/echo", "AGENT-RAN").CombinedOutput()
	if err == nil {
		t.Fatalf("the wrapper exited 0 for a directory that does not exist (%s)", out)
	}
	if strings.Contains(string(out), "AGENT-RAN") {
		t.Fatal("the agent ran even though its working directory could not be entered; it " +
			"would be working on something the caller never named")
	}
	if !strings.Contains(string(out), missing) {
		t.Errorf("the failure does not name the directory: %q", out)
	}
}

// parseEnvRecord's contract: first line is PATH, the rest are names.
func TestParseEnvRecordSplitsPathFromNames(t *testing.T) {
	path, names := parseEnvRecord("/usr/bin:/bin\nHOME\nPATH\nSHELL\n")
	if len(path) != 2 || path[0] != "/usr/bin" || path[1] != "/bin" {
		t.Errorf("path = %v", path)
	}
	if len(names) != 3 {
		t.Errorf("names = %v, want three", names)
	}
}

// AddedByShell is the field a reader actually acts on: empty means the login
// shell contributed nothing, which means the credentials are not there, which
// means the session will start fine and fail at its first tool call.
func TestAddedByShellNamesWhatTheShellContributed(t *testing.T) {
	env := fleetEnv(
		[]string{"HOME", "PATH", "AGENT_TOKEN"},
		[]string{"HOME", "PATH"},
	)
	added := env.AddedByShell()
	if len(added) != 1 || added[0] != "AGENT_TOKEN" {
		t.Errorf("added = %v, want exactly the variable the service did not have", added)
	}
}

// An unknown record must not report an empty difference as though it were a
// measured one — §5.7 applied to this type: "we did not look" and "the shell
// added nothing" are opposite answers.
func TestUnknownEnvironmentReportsNothingRatherThanAnEmptyDiff(t *testing.T) {
	var env = fleetEnv([]string{"A"}, []string{})
	env.Known = false
	if got := env.AddedByShell(); got != nil {
		t.Errorf("an unknown record answered %v; it must answer nothing at all", got)
	}
}

func shellForTest(t *testing.T) string {
	t.Helper()
	// /bin/sh, not the login shell: this exercises the SCRIPT, and doing so
	// through the tester's own configured shell would drag their startup files
	// into a unit test.
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh on this platform")
	}
	return "/bin/sh"
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no record written: %v", err)
	}
	return string(raw)
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

func fleetEnv(session, service []string) fleet.SessionEnvironment {
	return fleet.SessionEnvironment{Known: true, Names: session, ServiceNames: service}
}

// recordPathOf is where the session started by args was told to write its record.
func recordPathOf(t *testing.T, args []string) string {
	t.Helper()
	for i := 1; i+1 < len(args); i++ {
		if args[i] == "muster" && args[i-1] == envRecordScript {
			return args[i+1]
		}
	}
	t.Fatalf("no record path in the start command %q", args)
	return ""
}

// writeEnvRecord is the session's shell, arriving: PATH, then the names.
func writeEnvRecord(t *testing.T, path, name string) {
	t.Helper()
	// Whole or not at all, as the capture may read at any moment.
	if err := os.WriteFile(path+".part", []byte("/usr/bin\n"+name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".part", path); err != nil {
		t.Fatal(err)
	}
}

// awaitNames waits until the capture of the record at path has ended, and
// answers the names the session called id then reads.
func awaitNames(t *testing.T, d *Driver, path, id string) []string {
	t.Helper()
	// The capture removes its record as its last act.
	waitFor(t, "the capture to end", func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	})
	env, err := d.Environment(context.Background(), testCaller, fleet.SessionRef{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if !env.Known {
		return nil
	}
	return env.Names
}

// renameObserved renames a session through the driver, which has to have seen it
// first.
func renameObserved(t *testing.T, r *retryEnv, ref fleet.SessionRef, to string) {
	t.Helper()
	if _, err := r.d.List(context.Background(), testCaller, listAll()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Rename(context.Background(), testCaller, ref, to); err != nil {
		t.Fatal(err)
	}
}

// muster #849: a record read after a rename belongs to the session under the
// name it has now, not to the name it was started with.
func TestALateEnvironmentRecordFollowsARename(t *testing.T) {
	r := newRetryEnv(t)
	first, err := r.create("k1", plainSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	renameObserved(t, r, first.SessionRef, "delta")
	// A new session takes the old name while the first has not been read yet.
	if _, err := r.create("k2", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	oldRecord, newRecord := recordPathOf(t, r.startArgs(0)), recordPathOf(t, r.startArgs(1))

	writeEnvRecord(t, oldRecord, "FIRST_SESSION")
	if got := awaitNames(t, r.d, oldRecord, "delta"); !slices.Equal(got, []string{"FIRST_SESSION"}) {
		t.Errorf("the renamed session reads %q, want its own record", got)
	}
	if got := awaitNames(t, r.d, oldRecord, "gamma"); got != nil {
		t.Errorf("the new session of the old name reads %q, the first session's", got)
	}
	writeEnvRecord(t, newRecord, "SECOND_SESSION")
	if got := awaitNames(t, r.d, newRecord, "gamma"); !slices.Equal(got, []string{"SECOND_SESSION"}) {
		t.Errorf("the new session reads %q, want its own record", got)
	}
}

// muster #849: the capture an adopting create starts follows a rename too.
func TestAnAdoptedSessionsLateRecordFollowsARename(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostKilled}
	_, err := r.create("k", plainSpec(r, "gamma"))
	unknownOutcome(t, err)
	s, err := r.create("k", plainSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	renameObserved(t, r, s.SessionRef, "delta")
	record := recordPathOf(t, r.startArgs(0))
	writeEnvRecord(t, record, "ADOPTED_SESSION")
	if got := awaitNames(t, r.d, record, "delta"); !slices.Equal(got, []string{"ADOPTED_SESSION"}) {
		t.Errorf("the renamed session reads %q, want its own record", got)
	}
	if got := awaitNames(t, r.d, record, "gamma"); got != nil {
		t.Errorf("the old name reads %q", got)
	}
}

// muster #849: when a later session took the name without a rename, the earlier
// one's late record is dropped, not said of the later one.
func TestALateRecordOfAnEndedSessionIsDropped(t *testing.T) {
	r := newRetryEnv(t)
	if _, err := r.create("k1", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	r.remove("gamma")
	if _, err := r.create("k2", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	record := recordPathOf(t, r.startArgs(0))
	writeEnvRecord(t, record, "ENDED_SESSION")
	if got := awaitNames(t, r.d, record, "gamma"); got != nil {
		t.Errorf("the later session reads %q, the ended one's", got)
	}
}
