package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// muster #628: the revoking sign-out. The oracles here are what each answer of
// the runtime is taken to mean; the live ones, against a real multiplexer, are
// in credsignout_integration_test.go.

const (
	statusSubscription = `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","email":"a@example.invalid","subscriptionType":"max"}`
	statusSignedOut    = `{"loggedIn":false,"authMethod":"none","apiProvider":"firstParty"}`
	statusByToken      = `{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}`
)

// signOutMux answers each run in context from a script, and keeps what was run.
type signOutMux struct {
	fakeMux
	before, after string // what `auth status` prints before and after the sign-out
	said          string // what the sign-out prints
	proofRC       string
	proofSays     string
	// cannot names a run whose session is not started: "status-after" or "proof".
	cannot string

	runMu sync.Mutex
	ran   []string
	argvs []string
}

func newSignOutMux() *signOutMux {
	return &signOutMux{before: statusSubscription, after: statusSignedOut, said: signOutDone + "\n",
		proofRC: "1", proofSays: "Not logged in\n"}
}

func (s *signOutMux) exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	if len(args) == 0 || args[0] != "new-session" {
		if len(args) > 0 && args[0] == "kill-session" {
			return nil, nil
		}
		return s.fakeMux.exec(ctx, name, args...)
	}
	joined := strings.Join(args, " ")
	out, rc := signInRunPaths(args)
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.argvs = append(s.argvs, joined)
	var body, code, run string
	switch {
	case strings.Contains(joined, "auth status"):
		run, body, code = "status", s.before, "0"
		if slices.Contains(s.ran, "logout") {
			run, body = "status-after", s.after
		}
	case strings.Contains(joined, "auth logout"):
		run, body, code = "logout", s.said, "0"
	default:
		run, body, code = "proof", s.proofSays, s.proofRC
	}
	s.ran = append(s.ran, run)
	if s.cannot == run {
		return nil, errors.New("exit status 1")
	}
	if err := os.WriteFile(out, []byte(body), 0o600); err != nil {
		return nil, err
	}
	return nil, os.WriteFile(rc, []byte(code), 0o600)
}

func signOutDriver(m *signOutMux, extra ...Option) *Driver {
	return steppedDriver(m.exec, time.Millisecond, append([]Option{withGOOS("linux")}, extra...)...)
}

func revoke(d *Driver, account string) (fleet.CredentialRemoval, string, error) {
	return d.RevokeLogin(context.Background(), signInProvider, driver.RevokeRequest{Account: account, Confirmed: true})
}

func TestSignOutWithoutConfirmationRunsNothing(t *testing.T) {
	m := newSignOutMux()
	d := signOutDriver(m)
	_, _, err := d.RevokeLogin(context.Background(), signInProvider, driver.RevokeRequest{Account: primaryAccountID})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorInvalid || fe.Reason != fleet.ReasonConfirmRevokeRequired {
		t.Fatalf("RevokeLogin = %v, want invalid confirm-revoke-required", err)
	}
	if len(m.ran) != 0 || len(m.calls) != 0 {
		t.Fatalf("an unconfirmed sign-out ran %v and reached the multiplexer %d time(s)", m.ran, len(m.calls))
	}
}

func TestSignOutFollowedByTheProofReportsSignedOut(t *testing.T) {
	m := newSignOutMux()
	out, digest, err := revoke(signOutDriver(m), "")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Removed || out.State != fleet.LoginSignedOut || out.Revocation != fleet.RevocationConfirmed ||
		out.LoginKind != fleet.LoginKindInteractive || out.AccountID != primaryAccountID || out.Reason != "" {
		t.Fatalf("answer = %+v", out)
	}
	if out.Account == nil || out.Account.Email != "a@example.invalid" || out.Sessions == nil || *out.Sessions != 0 {
		t.Fatalf("account %+v, sessions %v", out.Account, out.Sessions)
	}
	if digest != credentialDefault {
		t.Errorf("digest = %q", digest)
	}
	if want := []string{"status", "logout", "status-after", "proof"}; !slices.Equal(m.ran, want) {
		t.Errorf("ran %v, want %v", m.ran, want)
	}
}

// Anything short of both a signed-out status and a refused run is not
// "signed out".
func TestSignOutIsNeverSignedOutWithoutTheProof(t *testing.T) {
	cases := []struct {
		name    string
		set     func(*signOutMux)
		state   fleet.CredentialLoginState // "" for an unknown outcome
		removed bool
	}{
		{"the status after cannot be run", func(m *signOutMux) { m.cannot = "status-after" }, "", false},
		{"the status after is not JSON", func(m *signOutMux) { m.after = "boom" }, "", false},
		{"the proof cannot be started", func(m *signOutMux) { m.cannot = "proof" }, "", false},
		{"the proof program cannot be run", func(m *signOutMux) { m.proofRC = "127" }, "", false},
		{"the proof says nothing", func(m *signOutMux) { m.proofRC, m.proofSays = "0", "" }, "", false},
		{"a new session still answers", func(m *signOutMux) { m.proofRC, m.proofSays = "0", "ok\n" },
			fleet.LoginFailed, false},
		{"the runtime still reads signed in", func(m *signOutMux) { m.after = statusSubscription },
			fleet.LoginFailed, false},
		{"something else signs it in", func(m *signOutMux) { m.after = statusByToken }, fleet.LoginShadowed, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := newSignOutMux()
			c.set(m)
			out, digest, err := revoke(signOutDriver(m), "")
			if digest != credentialDefault || out.LoginKind != fleet.LoginKindInteractive {
				t.Errorf("the audit's facts are lost: digest %q, kind %q", digest, out.LoginKind)
			}
			if c.state == "" {
				var fe *fleet.Error
				if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || fe.Reason != fleet.ReasonOutcomeUnknown {
					t.Fatalf("err = %v (answer %+v), want an unknown outcome", err, out)
				}
				return
			}
			if out.State == fleet.LoginFailed && out.Revocation != fleet.RevocationUnconfirmed {
				t.Errorf("a sign-in that is still there reads revocation %q", out.Revocation)
			}
			if err != nil || out.State != c.state || out.Removed != c.removed {
				t.Fatalf("answer = %+v, %v; want state %q removed %v", out, err, c.state, c.removed)
			}
		})
	}
}

func TestSignOutRevocationIsConfirmedOnlyByTheKnownAnswerAlone(t *testing.T) {
	for _, said := range []string{
		"",
		"Signed out.\n",
		"Logged out on this computer, but the revocation was not confirmed.\n",
		"a warning\n" + signOutDone + "\n",
	} {
		m := newSignOutMux()
		m.said = said
		out, _, err := revoke(signOutDriver(m), "")
		if err != nil || out.Revocation != fleet.RevocationUnconfirmed || out.State != fleet.LoginSignedOut {
			t.Errorf("said %q: %+v, %v", said, out, err)
		}
		if !strings.Contains(out.Reason, "may still work") {
			t.Errorf("said %q: the reason does not warn: %q", said, out.Reason)
		}
		if said != "" && strings.Contains(out.Reason, strings.TrimSpace(said)) {
			t.Errorf("the runtime's own words were returned: %q", out.Reason)
		}
	}
}

// What is not a subscription sign-in is not signed out, and an unreadable state
// is not acted on.
func TestSignOutRunsNoSignOutUnlessTheSubscriptionIsReadSignedIn(t *testing.T) {
	t.Run("nobody signed in", func(t *testing.T) {
		m := newSignOutMux()
		m.before = statusSignedOut
		out, _, err := revoke(signOutDriver(m), "")
		if err != nil || out.Removed || out.State != fleet.LoginSignedOut || out.Revocation != "" {
			t.Fatalf("answer = %+v, %v", out, err)
		}
		if !slices.Equal(m.ran, []string{"status"}) {
			t.Errorf("ran %v", m.ran)
		}
	})
	t.Run("signed in by a token", func(t *testing.T) {
		m := newSignOutMux()
		m.before = statusByToken
		_, _, err := revoke(signOutDriver(m), "")
		if !isKind(err, fleet.ErrorConflict) || !slices.Equal(m.ran, []string{"status"}) {
			t.Fatalf("err = %v, ran %v", err, m.ran)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		m := newSignOutMux()
		m.cannot = "status"
		_, _, err := revoke(signOutDriver(m), "")
		var fe *fleet.Error
		if !errors.As(err, &fe) || !fe.Retryable || !slices.Equal(m.ran, []string{"status"}) {
			t.Fatalf("err = %v, ran %v", err, m.ran)
		}
	})
}

// A declared token never reaches the sign-out, and is named as what still signs
// sessions in.
func TestSignOutNamesATokenThatStillSignsSessionsIn(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	const token = "sk-ant-oat01-declared-token-value"
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newSignOutMux()
	d := signOutDriver(m, WithSessionEnv([]SessionEnvEntry{{Name: "CLAUDE_CODE_OAUTH_TOKEN", FromFile: file}}))
	out, _, err := revoke(d, "")
	if err != nil || !slices.Equal(out.StillSignedInBy, []string{"CLAUDE_CODE_OAUTH_TOKEN"}) {
		t.Fatalf("answer = %+v, %v", out, err)
	}
	// With no stored sign-in the token is still what signs sessions in.
	nothing := newSignOutMux()
	nothing.before = statusSignedOut
	again, _, err := revoke(signOutDriver(nothing, WithSessionEnv(d.sessionEnv)), "")
	if err != nil || !slices.Equal(again.StillSignedInBy, []string{"CLAUDE_CODE_OAUTH_TOKEN"}) {
		t.Fatalf("answer with nothing stored = %+v, %v", again, err)
	}
	for _, argv := range m.argvs {
		if !strings.Contains(argv, "-u CLAUDE_CODE_OAUTH_TOKEN") {
			t.Errorf("a run could inherit a token: %s", argv)
		}
		if strings.Contains(argv, token) {
			t.Error("a token is on a command line")
		}
	}
}

func TestSignOutNeedsAnAccountWhenSeveralAreHeld(t *testing.T) {
	e, _, _ := accountListEnv(t)
	for id, want := range map[string]string{"": fleet.ReasonAccountRequired, "nobody": fleet.ReasonAccountUnknown} {
		_, digest, err := revoke(e.d, id)
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Reason != want || digest != "" {
			t.Errorf("account %q: err = %v, digest %q; want reason %q", id, err, digest, want)
		}
	}
}

// The account's folder goes on the command itself, and no declared token or
// folder reaches it.
func TestSignOutCommandNamesItsFolderWithoutTheStagedEnvironment(t *testing.T) {
	e, work, _ := accountListEnv(t)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("sk-ant-oat01-declared-token-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.d.sessionEnv = []SessionEnvEntry{{Name: "CLAUDE_CODE_OAUTH_TOKEN", FromFile: file, Required: true}}
	held, err := e.d.heldAccounts()
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.d.pickAccount(held, "work")
	if err != nil {
		t.Fatal(err)
	}
	env, command, err := e.d.signOutContext(a)
	if err != nil {
		t.Fatal(err)
	}
	if env[configDirVar] != work || env["CLAUDE_CODE_OAUTH_TOKEN"] != "" {
		t.Errorf("env = %v", env)
	}
	got := strings.Join(command(e.d.signOutArgv()), " ")
	for _, want := range []string{configDirVar + "=" + work, "-u ANTHROPIC_API_KEY", "-u ANTHROPIC_AUTH_TOKEN",
		"-u CLAUDE_CODE_OAUTH_TOKEN", "auth logout"} {
		if !strings.Contains(got, want) {
			t.Errorf("command %q lacks %q", got, want)
		}
	}
}

func TestSignOutReadsALongLivedTokenFromTheStoredSignIn(t *testing.T) {
	e, work, _ := accountListEnv(t)
	a := heldAccount{id: "work", folder: work}
	file := filepath.Join(work, ".credentials.json")
	for body, want := range map[string]fleet.LoginKind{
		`{"claudeAiOauth":{"accessToken":"x","refreshToken":"y"}}`: fleet.LoginKindInteractive,
		`{"claudeAiOauth":{"accessToken":"x"}}`:                    fleet.LoginKindLongLivedToken,
		`not json`:                                                 fleet.LoginKindInteractive,
	} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := e.d.storedLoginKind(a); got != want {
			t.Errorf("%s: kind = %q, want %q", body, got, want)
		}
	}
}

// Outside the Background context on macOS a sign-out could act on a stored
// sign-in that is not the account folder's, so it is refused with nothing run.
// The operator's override for starting sessions does not lift it.
func TestSignOutOfAnAccountFolderIsRefusedOutsideBackground(t *testing.T) {
	for _, c := range []struct {
		name, server, service string
		up                    bool
		kind                  fleet.ErrorKind
	}{
		{"a desktop server", "Aqua", "Background", true, fleet.ErrorUnsupported},
		{"a desktop service", "", "Aqua", false, fleet.ErrorUnsupported},
		{"a context that cannot be read", "", "", false, fleet.ErrorUnreachable},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &ctxMux{fakeMux: twoSessions(), serverUp: c.up, serverCtx: c.server, serverPID: "41"}
			base := t.TempDir()
			st, err := state.Open(base)
			if err != nil {
				t.Fatal(err)
			}
			// The clock steps, so a guard that let this through would fail
			// instead of waiting for a run that never answers.
			var mu sync.Mutex
			now := time.Unix(1785760000, 0)
			clock := withClock(func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				now = now.Add(time.Second)
				return now
			})
			d := ctxDriver(m, "darwin", c.service, clock, WithState(st),
				WithRecordRoot(filepath.Join(base, ".claude", agentProjectsDir)),
				WithAccountFolders(AccountFolderOptions{}), WithAllowDesktopServer(true))
			mkdirs(t, filepath.Join(st.Dir(), accountsDirName, "work"))

			_, _, err = revoke(d, "work")
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != c.kind {
				t.Fatalf("sign-out = %v, want %s", err, c.kind)
			}
			if c.kind == fleet.ErrorUnsupported && fe.Reason != fleet.ReasonUnsafeServerContext {
				t.Errorf("reason = %q", fe.Reason)
			}
			if m.newSessions != 0 {
				t.Errorf("a refused sign-out started %d session(s)", m.newSessions)
			}
		})
	}
}

// A sign-out and a sign-in exclude each other, both ways.
func TestSignOutAndSignInExcludeEachOther(t *testing.T) {
	m := newSignOutMux()
	d := signOutDriver(m)
	release, err := d.claimSignOut()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.claimSignOut(); !isKind(err, fleet.ErrorConflict) {
		t.Errorf("a second sign-out = %v, want a conflict", err)
	}
	m.before = statusSignedOut
	if _, err := d.StartLogin(signInProvider); !isKind(err, fleet.ErrorConflict) {
		t.Errorf("a sign-in beside a sign-out = %v, want a conflict", err)
	}
	ran := len(m.ran)
	if got, err := d.CurrentLogin(signInProvider); err != nil || got.State != fleet.LoginProving {
		t.Errorf("the current sign-in beside a sign-out = %+v, %v", got, err)
	}
	if len(m.ran) != ran {
		t.Errorf("a proof was started beside a sign-out: %v", m.ran)
	}
	release()

	sm := d.signIn()
	sm.mu.Lock()
	sm.attempt = &signInAttempt{deadline: d.now().Add(time.Hour),
		login: fleet.CredentialLogin{State: fleet.LoginPending}}
	sm.mu.Unlock()
	if _, _, err := revoke(d, ""); !isKind(err, fleet.ErrorConflict) {
		t.Errorf("a sign-out beside a sign-in = %v, want a conflict", err)
	}
	if slices.Contains(m.ran, "logout") {
		t.Error("the sign-out ran beside a pending sign-in")
	}
}
