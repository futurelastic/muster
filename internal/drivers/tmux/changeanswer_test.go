//go:build !windows

package tmux

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #828: a command that changes something answers by its deadline, as
// done, refused or unanswered, by how its client ended.

// scriptDriver is a driver whose multiplexer is a shell script.
func scriptDriver(t *testing.T, body string, opts ...Option) (*Driver, string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "mux")
	// No fork while the script is open for writing: a child holding that
	// descriptor makes running it fail with "text file busy".
	syscall.ForkLock.RLock()
	err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	return New("testbox", append([]Option{WithBinary(bin)}, opts...)...), bin
}

// held is a process that keeps the client's output open after the client has
// gone, as a stopped server does with the descriptors it was handed.
const held = "sleep 20 &"

func TestAChangeIsJudgedByHowItsClientEnded(t *testing.T) {
	const limit = time.Second
	const grace = 3 * time.Second
	cases := []struct {
		name       string
		body       string
		unanswered bool
		refused    string
	}{
		{"worked", "exit 0", false, ""},
		{"worked, its output still held", held + " exit 0", false, ""},
		{"refused", `echo "can't find session: x" >&2; exit 1`, false, "can't find session"},
		{"refused, its output still held", held + ` echo "can't find session: x" >&2; exit 1`, false, "can't find session"},
		{"killed at the deadline, its output still held", held + " exec sleep 20", true, ""},
		{"killed by someone else", "kill -9 $$", true, ""},
		{"the server went away under it", `echo "server exited unexpectedly" >&2; exit 1`, true, ""},
		{"the server was lost", `echo "lost server" >&2; exit 1`, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, bin := scriptDriver(t, tc.body)
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			begun := time.Now()
			_, err := d.run(ctx, bin, "send-keys", "-t", "%1", "Enter")
			if took := time.Since(begun); took > limit+grace {
				t.Fatalf("took %s with a deadline of %s", took, limit)
			}
			switch {
			case tc.unanswered:
				var fe *fleet.Error
				if !isUnanswered(err) || !errors.As(err, &fe) {
					t.Fatalf("err = %v, want an unanswered change", err)
				}
				if fe.Kind != fleet.ErrorUnreachable || fe.Reason != fleet.ReasonOutcomeUnknown ||
					!fe.Retryable || fe.Machine != "testbox" {
					t.Errorf("answer = %+v", fe)
				}
			case tc.refused != "":
				var exitErr *exec.ExitError
				if isUnanswered(err) || !errors.As(err, &exitErr) || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("err = %v, want the multiplexer's refusal", err)
				}
			default:
				if err != nil {
					t.Fatalf("a command that worked: %v", err)
				}
			}
		})
	}
}

func TestAnUnansweredChangeSaysItsDeadlinePassed(t *testing.T) {
	d, bin := scriptDriver(t, held+" exec sleep 20")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := d.run(ctx, bin, "kill-session", "-t", "=a")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it to say the deadline passed", err)
	}
}

// A call whose context had already ended asks the multiplexer nothing, so it is
// not unknown: nothing happened.
func TestAChangeNeverStartedIsNotUnknown(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	d, bin := scriptDriver(t, "touch "+marker)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := d.run(ctx, bin, "kill-session", "-t", "=a")
	if err == nil || isUnanswered(err) {
		t.Errorf("err = %v, want the context's own error", err)
	}
	if _, serr := os.Stat(marker); serr == nil {
		t.Error("the command ran")
	}
}

func TestOnlyChangesAreMarked(t *testing.T) {
	for args, want := range map[string]bool{
		"-V":                        false,
		"list-panes -a":             false,
		"has-session -t =a":         false,
		"capture-pane -p -t %1":     false,
		"send-keys -t %1 Enter":     true,
		"kill-session -t =a":        true,
		"rename-session -t =a b":    true,
		"new-session -d":            true,
		"load-buffer -b x f":        true,
		"-L x send-keys -t %1 Down": true,
	} {
		if got := mayChange(strings.Fields(args)); got != want {
			t.Errorf("%q: %v, want %v", args, got, want)
		}
	}
}

// The create's own answer is unchanged in kind, and now arrives on time: the key
// is kept, and a retry with it starts no second session.
func TestAnUnansweredCreateKeepsItsKeyAndStartsNothingTwice(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	d, _ := scriptDriver(t, `echo "$*" >> `+log+`
case "$1" in
new-session) `+held+` exec sleep 20 ;;
list-panes|list-sessions) echo "no server running on /nowhere" >&2; exit 1 ;;
esac`, WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", "exec cat"} }),
		WithDeadline(time.Minute), withRefusalProven())
	spec := fleet.SessionSpec{Name: "one", Cwd: fleet.AbsolutePath(t.TempDir())}
	for _, call := range []string{"the create", "its retry"} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		begun := time.Now()
		_, err := d.Create(ctx, testCaller, "k1", spec)
		cancel()
		if took := time.Since(begun); took > 8*time.Second {
			t.Fatalf("%s took %s with a deadline of 2s", call, took)
		}
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Reason != fleet.ReasonCreateOutcomeUnknown {
			t.Fatalf("%s: err = %v, want create-outcome-unknown", call, err)
		}
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(calls), "new-session"); n != 1 {
		t.Errorf("new-session asked %d times:\n%s", n, calls)
	}
}

// noAnswer is what the runner returns for a change nobody answered.
func noAnswer() error {
	return &unansweredError{
		cause: errors.New("signal: killed"),
		ended: context.DeadlineExceeded,
		answer: &fleet.Error{Kind: fleet.ErrorUnreachable, Reason: fleet.ReasonOutcomeUnknown,
			Message: unansweredMessage, Retryable: true},
	}
}

// goUnanswered makes every later command of d named in cmds go unanswered.
func goUnanswered(d *Driver, cmds ...string) {
	inner := d.run
	d.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && slices.Contains(cmds, args[0]) {
			return nil, noAnswer()
		}
		return inner(ctx, name, args...)
	}
}

func wantOutcomeUnknown(t *testing.T, err error) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Reason != fleet.ReasonOutcomeUnknown {
		t.Errorf("err = %v, want outcome-unknown", err)
	}
	if errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("an unanswered change reads as no such session: %v", err)
	}
}

func oneIdleMux() *fakeMux {
	return &fakeMux{
		sessions: []fakeSession{{name: "alpha💬", paneID: "%1", cwd: "/work/alpha", pid: 100,
			created: 1785600000, title: "2_1_220"}},
		captures: map[string]string{"%1": idleFixtureFor("alpha")},
	}
}

var alphaChat = fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}

func TestAcksAnswerOutcomeUnknown(t *testing.T) {
	ctx := context.Background()
	req := testCaller
	started := fleet.Timestamp(time.Unix(1785600000, 0))
	req.Expect.StartedAt = &started

	t.Run("close", func(t *testing.T) {
		d := newTestDriver(oneIdleMux())
		goUnanswered(d, "kill-session")
		_, err := d.Close(ctx, req, alphaChat)
		wantOutcomeUnknown(t, err)
	})
	t.Run("rename", func(t *testing.T) {
		d := newTestDriver(oneIdleMux())
		goUnanswered(d, "rename-session")
		_, err := d.Rename(ctx, req, alphaChat, "beta")
		wantOutcomeUnknown(t, err)
	})
	t.Run("interrupt", func(t *testing.T) {
		d := newTestDriver(oneIdleMux())
		goUnanswered(d, "send-keys")
		_, err := d.Interrupt(ctx, req, alphaChat)
		wantOutcomeUnknown(t, err)
	})
}

func TestKeysAnswersTheUnknownReceipt(t *testing.T) {
	d := newTestDriver(dialogMux())
	want := digestOf(t, d, "alpha💬")
	goUnanswered(d, "send-keys")
	got, err := d.Keys(context.Background(), testCaller, alphaChat, fleet.KeyDown, want)
	if err != nil || got.Outcome != fleet.OutcomeUnknown {
		t.Errorf("Keys = %+v, %v; want the unknown receipt", got, err)
	}
}

// A send whose paste or whose Enter goes unanswered is unknown, and what it may
// have left in the composer is remembered. A record never says the text may be
// pasted again.
func TestASendNobodyAnsweredIsUnknownAndRemembered(t *testing.T) {
	for _, cmd := range []string{"load-buffer", "send-keys"} {
		t.Run(cmd, func(t *testing.T) {
			d := newTestDriver(oneIdleMux())
			goUnanswered(d, cmd)
			got, err := d.Send(context.Background(), testCaller, alphaChat, "please continue",
				driver.SendOptions{Submit: true, Route: fleet.RouteTerminal})
			if err != nil || got.Outcome != fleet.OutcomeUnknown {
				t.Fatalf("Send = %+v, %v; want the unknown receipt", got, err)
			}
			rec, ok := d.strandedRecordFor("alpha💬", "/work/alpha")
			if !ok || rec.Text != "please continue" {
				t.Fatalf("no record of the text: %+v %v", rec, ok)
			}
			if rec.NeverRendered {
				t.Error("the record licenses a second paste")
			}
		})
	}
}

// The toggle types through the driver and must not read an unanswered command as
// sent.
func TestTheToggleSeesAnUnansweredSendAsAnError(t *testing.T) {
	d := newTestDriver(oneIdleMux())
	goUnanswered(d, "load-buffer")
	_, err := rcDriver{d}.Send(context.Background(), testCaller, alphaChat, "/remote-control",
		driver.SendOptions{Submit: true, Route: fleet.RouteTerminal, RemoteControl: true})
	wantOutcomeUnknown(t, err)
}

func TestAnUnansweredSwitchIsUnknownAndKeptAsTyped(t *testing.T) {
	d, _, ref, _ := transcriptSession(t)
	d.buildsClaudeArgv = true
	goUnanswered(d, "load-buffer")
	got, err := d.SwitchModel(switchCtx(t), testCaller, ref, "sonnet")
	if err != nil || got.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("SwitchModel = %+v, %v; want the unknown receipt", got, err)
	}
	if got.TypedSwitch == nil || got.SwitchedRun != nil {
		t.Errorf("TypedSwitch = %+v, SwitchedRun = %v", got.TypedSwitch, got.SwitchedRun)
	}
}

// A change that fell through to the default server and went unanswered there is
// not the named server's "can't find session".
func TestAnUnansweredFallbackIsNotNoSuchSession(t *testing.T) {
	m := newTwoServerMux(t)
	d := m.driver(withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if slices.Contains(args, "kill-session") {
			if args[0] == "-L" {
				return nil, errors.New("exit status 1: can't find session: legacy")
			}
			return nil, noAnswer()
		}
		return m.exec(ctx, name, args...)
	}))
	t.Cleanup(d.StopDefaultReads)
	_, err := d.run(context.Background(), d.bin, "kill-session", "-t", "=legacy")
	wantOutcomeUnknown(t, err)
}

func TestRespondAnswersTheUnknownReceipt(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = fixtureTrustPrompt
	d := newTestDriver(f)
	goUnanswered(d, "send-keys")
	got, err := d.Respond(context.Background(), testCaller, alphaChat, fleet.Response{})
	if err != nil || got.Outcome != fleet.OutcomeUnknown {
		t.Errorf("Respond = %+v, %v; want the unknown receipt", got, err)
	}
}

// A sign-in code nobody answered for is not "could not be delivered", and the
// buffer that holds it is still dropped, on a time of its own.
func TestAnUnansweredSignInCodeIsUnknownAndItsBufferDropped(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	d, _ := scriptDriver(t, `echo "$1" >> `+log+`
[ "$1" = load-buffer ] && { `+held+` exec sleep 20; }
exit 0`, WithDeadline(time.Second))
	m := d.signIn()
	m.attempt = &signInAttempt{id: "a1", pane: "%1",
		login: fleet.CredentialLogin{ID: "a1", State: fleet.LoginPending, NeedsCode: true}}
	begun := time.Now()
	_, err := d.submitCode("a1", []byte("abc#def"), func(m *signInManager) *signInAttempt { return m.attempt })
	if took := time.Since(begun); took > 8*time.Second {
		t.Fatalf("took %s with a deadline of 1s", took)
	}
	wantOutcomeUnknown(t, err)
	calls, rerr := os.ReadFile(log)
	if rerr != nil || !strings.Contains(string(calls), "delete-buffer") {
		t.Errorf("the buffer was not dropped: %q %v", calls, rerr)
	}
}
