package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #617: the terminal runtime's subscription sign-in. These are the unit
// oracles: what a measured `auth status` answer classifies as, that the code a
// person types is validated before it is ever pasted, that a desktop service is
// refused, that the service's own scratch sessions never surface as a caller's,
// and — pinned shut — that this lane never spells the CLI's sign-out.

// --- U2: the status shapes the CLI was measured to print --------------------

// TestSignInStatusClassifiesEveryMeasuredShape pins the classification the
// whole flow rests on: only a `claude.ai` sign-in over `firstParty` is the
// subscription this lane manages and owes a proof; every other way of being
// logged in is shadowed, and a signed-out runtime is signed-out.
func TestSignInStatusClassifiesEveryMeasuredShape(t *testing.T) {
	cases := []struct {
		name    string
		body    string // exactly what `auth status --json` printed
		state   fleet.CredentialLoginState
		auth    string
		proof   bool
		account *fleet.RuntimeCredentialAccount
	}{
		{
			name: "a subscription sign-in needs the proof",
			body: `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty",
			        "email":"a@example.invalid","subscriptionType":"max"}`,
			state: fleet.LoginApproved, auth: "",
			proof:   true,
			account: &fleet.RuntimeCredentialAccount{Email: "a@example.invalid", Plan: strPtr("max")},
		},
		{
			// The signed-out answer EXITS 1 and still prints a parseable body;
			// readAuthStatus reads stdout whatever the exit code.
			name:  "signed out",
			body:  `{"loggedIn":false,"authMethod":"","apiProvider":""}`,
			state: fleet.LoginSignedOut,
		},
		{
			name:  "an operator token is shadowed, not the subscription",
			body:  `{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}`,
			state: fleet.LoginShadowed, auth: "oauth_token",
		},
		{
			name:  "an API key is shadowed",
			body:  `{"loggedIn":true,"authMethod":"api_key","apiProvider":"firstParty"}`,
			state: fleet.LoginShadowed, auth: "api_key",
		},
		{
			name:  "an API key from a helper is shadowed",
			body:  `{"loggedIn":true,"authMethod":"api_key_helper","apiProvider":"firstParty"}`,
			state: fleet.LoginShadowed, auth: "api_key_helper",
		},
		{
			name:  "a cloud provider is shadowed",
			body:  `{"loggedIn":true,"authMethod":"","apiProvider":"third_party"}`,
			state: fleet.LoginShadowed, auth: "third_party",
		},
		{
			// The measured subscription method with a provider this lane never
			// wrote: it is not the subscription it manages, so it is shadowed.
			name:  "claude.ai over a non-first-party provider is shadowed",
			body:  `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"third_party"}`,
			state: fleet.LoginShadowed, auth: "claude.ai",
		},
		{
			// A method the CLI adds later defaults to shadowed rather than
			// being mistaken for the subscription.
			name:  "an unknown method is shadowed",
			body:  `{"loggedIn":true,"authMethod":"something_new","apiProvider":"firstParty"}`,
			state: fleet.LoginShadowed, auth: "something_new",
		},
		{
			name:  "an unnamed method is named for a person",
			body:  `{"loggedIn":true}`,
			state: fleet.LoginShadowed, auth: "an unnamed method",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var status signInStatus
			if err := json.Unmarshal([]byte(c.body), &status); err != nil {
				t.Fatalf("the measured body did not parse: %v", err)
			}
			got, proof := classifyStatus(status)
			if got.State != c.state {
				t.Errorf("state = %q, want %q", got.State, c.state)
			}
			if proof != c.proof {
				t.Errorf("needsProof = %v, want %v", proof, c.proof)
			}
			if got.AuthMethod != c.auth {
				t.Errorf("AuthMethod = %q, want %q", got.AuthMethod, c.auth)
			}
			switch {
			case c.account == nil && got.Account != nil:
				t.Errorf("Account = %+v, want none", got.Account)
			case c.account != nil && got.Account == nil:
				t.Errorf("Account = none, want %+v", c.account)
			case c.account != nil:
				if got.Account.Email != c.account.Email {
					t.Errorf("Account.Email = %q, want %q", got.Account.Email, c.account.Email)
				}
				switch {
				case c.account.Plan == nil && got.Account.Plan != nil:
					t.Errorf("Account.Plan = %q, want none", *got.Account.Plan)
				case c.account.Plan != nil:
					if got.Account.Plan == nil || *got.Account.Plan != *c.account.Plan {
						t.Errorf("Account.Plan = %v, want %q", got.Account.Plan, *c.account.Plan)
					}
				}
			}
		})
	}
}

func strPtr(s string) *string { return &s }

// A subscription status with no account fields names no account rather than an
// empty one, so a caller can tell "the CLI did not say" from "signed in as a
// blank person".
func TestAccountFromStatusIsNilWhenTheRuntimeNamesNoAccount(t *testing.T) {
	if got := accountFromStatus(signInStatus{AuthMethod: "claude.ai"}); got != nil {
		t.Errorf("Account = %+v, want nil", got)
	}
	if got := accountFromStatus(signInStatus{Email: "z@example.invalid"}); got == nil || got.Plan != nil {
		t.Errorf("Account = %+v, want an email and no plan", got)
	}
}

// readRC is what makes a signed-out exit 1 a valid answer instead of an error:
// it must read the code the capture script wrote, and only that.
func TestReadRCTakesTheExitCodeOrNothing(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		raw  string
		want int
		ok   bool
	}{
		{"zero", "0", 0, true},
		{"non-zero", "1", 1, true},
		{"multi-digit", "137", 137, true},
		{"not written yet", "", 0, false},
		{"not a number", "x", 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := filepath.Join(dir, "rc-"+c.name)
			if err := os.WriteFile(p, []byte(c.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			got, ok := readRC(p)
			if ok != c.ok || got != c.want {
				t.Errorf("readRC(%q) = (%d, %v), want (%d, %v)", c.raw, got, ok, c.want, c.ok)
			}
		})
	}
	if _, ok := readRC(filepath.Join(dir, "absent")); ok {
		t.Error("a missing rc file read as present")
	}
}

// --- U5: the code is validated whole before it is ever pasted ---------------

func TestValidateSignInCodeAcceptsOnlyAWholeCode(t *testing.T) {
	ok := []string{
		"a#b",
		"ABCD-1234#WXYZ-5678",
		"abc#def",
		"!$%^&*#()_+",
		strings.Repeat("x", 100) + "#" + strings.Repeat("y", 100),
	}
	for _, code := range ok {
		if err := validateSignInCode([]byte(code)); err != nil {
			t.Errorf("validateSignInCode(%q) refused a valid code: %v", code, err)
		}
	}

	long := strings.Repeat("x", maxSignInCode/2) + "#" + strings.Repeat("y", maxSignInCode/2) // 1025 bytes, one over
	bad := []struct{ name, code string }{
		{"empty", ""},
		{"no hash at all", "ABCD-1234-WXYZ-5678"},
		{"hash first", "#abcdef"},
		{"hash last", "abcdef#"},
		{"hash only", "#"},
		{"a space", "abc def#ghi"},
		{"a tab", "abc\tdef#ghi"},
		{"a newline", "abc\ndef#ghi"},
		{"non-ascii", "abc#é"},
		{"control byte", "abc#\x01"},
		{"too long", long},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			err := validateSignInCode([]byte(c.code))
			if err == nil {
				t.Fatalf("validateSignInCode(%q) accepted it", c.code)
			}
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != fleet.ErrorInvalid {
				t.Errorf("error = %#v, want a fleet.ErrorInvalid", err)
			}
		})
	}
}

// The code buffer is zeroed after use, so a long-lived handler copy cannot be
// read out of memory later.
func TestZeroBytesOverwrites(t *testing.T) {
	b := []byte("the-code#value")
	zeroBytes(b)
	for i, c := range b {
		if c != 0 {
			t.Fatalf("byte %d = %q, want 0", i, c)
		}
	}
}

// --- U1: a token in the sessions' own environment is a conflict -------------

// A token the sessions would receive shadows any subscription sign-in, so the
// POST must refuse it before a scratch session is ever started. This is the
// measured shape from §4a: what would be injected, not what is declared.
func TestStartLoginRefusesAShadowingSessionEnvToken(t *testing.T) {
	for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		t.Run(name, func(t *testing.T) {
			credFile := filepath.Join(t.TempDir(), "cred")
			if err := os.WriteFile(credFile, []byte("sk-shadowing-token\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			m := &ctxMux{fakeMux: twoSessions()}
			d := ctxDriver(m, "linux", "Background", WithSessionEnv([]SessionEnvEntry{
				{Name: name, FromFile: credFile, Required: true},
			}))
			_, err := d.StartLogin("anthropic")
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != fleet.ErrorConflict {
				t.Fatalf("StartLogin = %v, want a conflict naming %s", err, name)
			}
			if !strings.Contains(fe.Message, name) {
				t.Errorf("the refusal must name %s: %q", name, fe.Message)
			}
			if m.newSessions != 0 {
				t.Fatalf("new-session ran %d times; a shadowing token must be refused before any session starts", m.newSessions)
			}
		})
	}
}

// shadowingEnv is the small oracle underneath it.
func TestShadowingEnvNamesTheFirstOffender(t *testing.T) {
	if _, ok := shadowingEnv(map[string]string{"PATH": "/bin"}); ok {
		t.Error("a clean environment read as shadowing")
	}
	name, ok := shadowingEnv(map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "x", "ANTHROPIC_API_KEY": "y"})
	if !ok || name != "ANTHROPIC_API_KEY" {
		t.Errorf("shadowingEnv = (%q, %v), want ANTHROPIC_API_KEY", name, ok)
	}
}

// --- U5 (cont.): a desktop service is refused, and only the subscription -----

// StartLogin starts a session, so it pays the same launchd-context guard a
// create does: from a desktop-launchd service it is refused, and nothing is
// started.
func TestStartLoginFromADesktopServiceIsRefusedAndStartsNothing(t *testing.T) {
	m := &ctxMux{fakeMux: twoSessions()}
	d := ctxDriver(m, "darwin", "Aqua")
	_, err := d.StartLogin("anthropic")
	wantUnsafeContext(t, err)
	if m.newSessions != 0 {
		t.Fatalf("new-session ran %d times; the refusal must start nothing", m.newSessions)
	}
}

// Only the provider this lane manages is accepted, on every entry point.
func TestEverySignInEntryPointRefusesAnotherProvider(t *testing.T) {
	d := newTestDriver(twoSessions())
	if _, err := d.StartLogin("openai"); !isKind(err, fleet.ErrorInvalid) {
		t.Errorf("StartLogin(openai) = %v, want invalid", err)
	}
	if _, err := d.LoginStatus("openai", "a1"); !isKind(err, fleet.ErrorInvalid) {
		t.Errorf("LoginStatus(openai) = %v, want invalid", err)
	}
	if _, err := d.SubmitLoginCode("openai", "a1", []byte("a#b")); !isKind(err, fleet.ErrorInvalid) {
		t.Errorf("SubmitLoginCode(openai) = %v, want invalid", err)
	}
	if _, err := d.CurrentLogin("openai"); !isKind(err, fleet.ErrorInvalid) {
		t.Errorf("CurrentLogin(openai) = %v, want invalid", err)
	}
	// An attempt that is not held is not-found, not invalid.
	if _, err := d.LoginStatus(signInProvider, "nope"); !isKind(err, fleet.ErrorNotFound) {
		t.Errorf("LoginStatus with no attempt = %v, want not-found", err)
	}
	// The code is validated before anything about the attempt is consulted,
	// so a malformed code is invalid even when no attempt is live.
	if _, err := d.SubmitLoginCode(signInProvider, "nope", []byte("no-hash")); !isKind(err, fleet.ErrorInvalid) {
		t.Errorf("SubmitLoginCode with a bad code = %v, want invalid", err)
	}
}

func isKind(err error, kind fleet.ErrorKind) bool {
	var fe *fleet.Error
	return errors.As(err, &fe) && fe.Kind == kind
}

// --- U3: the service's scratch sessions never surface -----------------------

// dropReservedRows and reservedSignInName keep the service's own sign-in
// sessions out of every listing, so no reader, cache or event sees one.
func TestReservedSignInSessionsAreDroppedFromListings(t *testing.T) {
	rows := []paneRow{
		{session: "alpha", paneID: "%1"},
		{session: reservedSignInPrefix + "abc123", paneID: "%9"},
		{session: "beta", paneID: "%2"},
	}
	kept := dropReservedRows(rows)
	if len(kept) != 2 || kept[0].session != "alpha" || kept[1].session != "beta" {
		t.Fatalf("dropReservedRows kept %+v", kept)
	}
	if !reservedSignInName("muster-signin-anything") {
		t.Error("the reserved prefix was not recognised")
	}
	// A caller's session named to LOOK like one is just a name; only the
	// prefix as sanitized by the driver is reserved. Here "Muster-Signin-x"
	// sanitizes to lower case and is caught by Create below.
	if reservedSignInName("muster-not-signin") {
		t.Error("a name that merely starts with \"muster\" was reserved")
	}
}

// List must not report a scratch session, Create and Rename must refuse to
// make one a caller's, and no session-keyed verb may address one.
func TestScratchSignInSessionsAreInvisibleAndUncreatable(t *testing.T) {
	f := twoSessions()
	f.sessions = append(f.sessions, fakeSession{
		name: reservedSignInPrefix + "deadbeef", paneID: "%9", cwd: "/w", pid: 300, created: 1785600002, managed: true,
	})
	f.captures["%9"] = idleFixtureFor("scratch")
	d := newTestDriver(f)

	got, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, s := range got.Items() {
		if reservedSignInName(s.Name) {
			t.Errorf("List reported the service's scratch session %q", s.Name)
		}
	}
	if n := len(got.Items()); n != 2 {
		t.Errorf("List reported %d sessions, want the 2 caller ones: %+v", n, got.Items())
	}

	if _, err := d.Create(context.Background(), testCaller, "k1", fleet.SessionSpec{
		Name: reservedSignInPrefix + "abc", Cwd: fleet.AbsolutePath("/work/x"),
	}); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("Create with a reserved name = %v, want a refusal naming the reservation", err)
	}
	if _, err := d.Rename(context.Background(), testCaller, fleet.SessionRef{Name: "alpha"}, reservedSignInPrefix+"abc"); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("Rename to a reserved name = %v, want a refusal naming the reservation", err)
	}

	// And no session-keyed verb may reach it either: State, the composer read,
	// Send, Close and Rename each address a session by id, and the scratch
	// session's id is simply not one of this driver's sessions — "no such
	// session", the same answer any id this machine never had gets, never a
	// refusal that would confirm the name exists.
	ctx := context.Background()
	scratch := fleet.SessionRef{Machine: "testbox", ID: reservedSignInPrefix + "deadbeef"}
	if _, err := d.State(ctx, testCaller, scratch); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("State on a scratch session = %v, want no-such-session", err)
	}
	if _, err := d.Composer(ctx, testCaller, scratch); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("Composer on a scratch session = %v, want no-such-session", err)
	}
	if got, err := d.Send(ctx, testCaller, scratch, "hello", driver.SendOptions{}); err != nil {
		if !errors.Is(err, fleet.ErrNoSuchSession) {
			t.Errorf("Send to a scratch session = %v, want no-such-session", err)
		}
	} else if got.Outcome != fleet.OutcomeRefused {
		t.Errorf("Send to a scratch session = %+v, want a refusal", got)
	}
	if _, err := d.Close(ctx, testCaller, scratch); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("Close on a scratch session = %v, want no-such-session", err)
	}
	if _, err := d.Rename(ctx, testCaller, scratch, "adopted"); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("Rename of a scratch session = %v, want no-such-session", err)
	}
}

// --- U4: this lane never spells the CLI's sign-out --------------------------

// The argv this lane builds is pinned, and none of it is a sign-out. Signing
// out is a separate route and a separate change (#628); no argv here, and no
// string literal in either file of this lane, spells that subcommand.
func TestSignInArgvNeverSignsOut(t *testing.T) {
	d := newTestDriver(twoSessions())
	wantSignIn := []string{d.agentProgram, "auth", "login", "--claudeai"}
	if got := d.signInArgv(); !equalStrings(got, wantSignIn) {
		t.Errorf("signInArgv = %q, want %q", got, wantSignIn)
	}
	wantStatus := []string{d.agentProgram, "auth", "status", "--json"}
	if got := d.statusArgv(); !equalStrings(got, wantStatus) {
		t.Errorf("statusArgv = %q, want %q", got, wantStatus)
	}
	wantProof := []string{d.agentProgram, "-p", "Reply with the single word: ok",
		"--model", "haiku", "--no-session-persistence", "--strict-mcp-config", "--tools", ""}
	if got := d.proofArgv(); !equalStrings(got, wantProof) {
		t.Errorf("proofArgv = %q, want %q", got, wantProof)
	}
	for _, argv := range [][]string{d.signInArgv(), d.statusArgv(), d.proofArgv()} {
		for _, a := range argv {
			if a == "logout" {
				t.Fatalf("an argv carries %q: %q", a, argv)
			}
		}
	}
}

// The source scan: the sign-out subcommand is a string literal in one file of
// this package and no other. It revokes a login, so nothing but the confirmed
// route (credsignout.go, muster #628) may build it. The doc comments are
// allowed to mention it, so this parses the files rather than grepping them.
func TestOnlyTheSignOutFileSpellsSignOut(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("listing the package: %v", err)
	}
	spelled := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		src, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		ast.Inspect(src, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if ok && lit.Kind == token.STRING && strings.Trim(lit.Value, "`\"") == "logout" {
				spelled[file] = true
			}
			return true
		})
	}
	if len(spelled) != 1 || !spelled["credsignout.go"] {
		t.Errorf("the sign-out subcommand is spelled in %v, want credsignout.go alone", spelled)
	}
}

// --- U4b: the three refused write verbs -------------------------------------

// credmanage.go answers the key verbs and the unconfirmable sign-out with a
// refusal of its own kind and nothing else: a provider key is not how these
// sessions sign in, and SignOut has no way to confirm a revocation (#628's
// RevokeLogin does). Each is refused before anything is started, so the multiplexer is never asked to run the CLI (and
// in particular never its sign-out). The key is zeroed on the way out, because
// a refusal is still a path that held it.
func TestEveryRefusedCredentialWriteRunsNothingAndKeepsItsKind(t *testing.T) {
	f := &fakeMux{}
	d := newTestDriver(f)

	key := []byte("sk-not-a-subscription-key")
	if _, err := d.LinkKey("anthropic", key); !isKind(err, fleet.ErrorUnsupported) {
		t.Fatalf("LinkKey: %v", err)
	}
	for i, b := range key {
		if b != 0 {
			t.Fatalf("LinkKey left byte %d of the key in memory", i)
		}
	}
	if _, err := d.UnlinkKey("anthropic"); !isKind(err, fleet.ErrorUnsupported) {
		t.Fatalf("UnlinkKey: %v", err)
	}
	_, err := d.SignOut("anthropic")
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorInvalid || fe.Reason != fleet.ReasonConfirmRevokeRequired {
		t.Fatalf("SignOut: %v, want the unconfirmed refusal", err)
	}

	f.mu.Lock()
	calls := len(f.calls)
	f.mu.Unlock()
	if calls != 0 {
		t.Fatalf("a refused write reached the multiplexer: %d call(s)", calls)
	}
}

// --- U7: rework round 1 — the four points the reviewer measured --------------

// steppedDriver is a driver whose clock moves one step per read, so a poll loop
// a bug leaves running reaches its deadline instead of hanging the test — the
// failure is a wrong answer, not a stuck run.
func steppedDriver(run execFunc, step time.Duration, extra ...Option) *Driver {
	sc := &stepClock{t: time.Unix(1785760000, 0)}
	opts := []Option{
		withExec(run),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sc.tickNow(step) }),
	}
	return New("testbox", append(opts, extra...)...)
}

// Item 2, the core: a target the multiplexer cannot resolve answers with EMPTY
// fields and exit 0, not an error, so emptiness — not the "1" — is what says
// the session is gone. Reading only the "1" called a vanished session alive for
// as long as any other session existed on the server.
func TestPaneDeadReadsAnEmptyAnswerAsASessionThatIsGone(t *testing.T) {
	f := twoSessions()
	f.sessions[1].dead = true
	f.sessions[1].deadStatus = 3
	d := newTestDriver(f)
	ctx := context.Background()

	if dead, _, _, ok := d.paneDead(ctx, "%1", ""); !ok || dead {
		t.Errorf("a live pane = (dead=%v ok=%v), want live", dead, ok)
	}
	if dead, status, read, ok := d.paneDead(ctx, "%2", ""); !ok || !dead || !read || status != 3 {
		t.Errorf("a dead pane = (dead=%v status=%d read=%v ok=%v), want dead with status 3", dead, status, read, ok)
	}
	// The lane asks by session name, so a name has to resolve the same way.
	if dead, status, read, ok := d.paneDead(ctx, "", "beta"); !ok || !dead || !read || status != 3 {
		t.Errorf("a dead session by name = (dead=%v status=%d read=%v ok=%v), want dead with status 3", dead, status, read, ok)
	}
	if dead, _, _, ok := d.paneDead(ctx, "", "no-such-session"); ok || dead {
		t.Errorf("a session that is not there = (dead=%v ok=%v), want ok=false", dead, ok)
	}
}

// muster #850: a pane the multiplexer has marked dead can carry an EMPTY
// `pane_dead_status` until it collects the pane's child. Reading that empty
// field as 0 called a failed sign-in CLI a success — on a machine already
// signed in, the checks that follow could answer `approved` from the older
// sign-in. It must be read again after the server is given a child to collect,
// and if the status is still not there be reported unread, never as 0.
func TestADeadPaneWithNoExitStatusIsNotReadAsSuccess(t *testing.T) {
	old := paneStatusPokeGap
	paneStatusPokeGap = time.Millisecond
	t.Cleanup(func() { paneStatusPokeGap = old })

	f := twoSessions()
	f.sessions[1].dead = true
	poked := 0
	wrapped := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "run-shell" {
			poked++
			return nil, nil
		}
		if len(args) == 5 && args[0] == "display-message" && args[4] == paneDeadFormat {
			// Dead forever, and the exit status never lands.
			return []byte("1\t\n"), nil
		}
		return f.exec(ctx, name, args...)
	}
	d := New("testbox",
		withExec(wrapped),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
	)

	dead, status, read, ok := d.paneDead(context.Background(), "%2", "")
	if !ok || !dead {
		t.Fatalf("paneDead = (dead=%v ok=%v); want a dead, resolvable pane", dead, ok)
	}
	if read || status != 0 {
		t.Errorf("an empty exit status = (status=%d read=%v); want it reported unread, never 0", status, read)
	}
	if poked == 0 {
		t.Errorf("the server was given no child to collect (no run-shell); the status cannot be filled")
	}
}

// The re-read after the poke is what reads #850's status: the first read sees
// the empty field, the poke gives the server a child, and the next read sees
// the real exit status.
func TestPaneDeadReadsTheStatusThatLandsAfterTheChildIsCollected(t *testing.T) {
	old := paneStatusPokeGap
	paneStatusPokeGap = time.Millisecond
	t.Cleanup(func() { paneStatusPokeGap = old })

	f := twoSessions()
	f.sessions[1].dead = true
	reads := 0
	poked := false
	wrapped := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "run-shell" {
			poked = true
			return nil, nil
		}
		if len(args) == 5 && args[0] == "display-message" && args[4] == paneDeadFormat {
			reads++
			if !poked {
				return []byte("1\t\n"), nil // empty until the poke
			}
			return []byte("1\t3\n"), nil
		}
		return f.exec(ctx, name, args...)
	}
	d := New("testbox",
		withExec(wrapped),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
	)

	dead, status, read, ok := d.paneDead(context.Background(), "%2", "")
	if !ok || !dead || !read || status != 3 {
		t.Fatalf("paneDead = (dead=%v status=%d read=%v ok=%v); want dead with status 3 read after the poke", dead, status, read, ok)
	}
	if reads < 2 {
		t.Errorf("the status was read %d time(s); it must be read again after the poke", reads)
	}
}

// The done-when at the watcher: a dead pane with no readable status must not
// resolve the attempt as approved, and once the server has a child and the real
// status lands, the watcher settles the attempt on that status.
func TestADeadPaneWithNoExitStatusIsNotApprovedAndSettlesOnTheRealStatus(t *testing.T) {
	old := paneStatusPokeGap
	paneStatusPokeGap = time.Millisecond
	t.Cleanup(func() { paneStatusPokeGap = old })

	f := &fakeMux{}
	reads := 0
	wrapped := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "new-session" {
			// The runtime is already signed in with a subscription, so the
			// status read StartLogin makes first answers cleanly and the sign-in
			// is not shadowed. No wrapper record is written, so a status of 0
			// would read "the CLI never started" — status 3 must not.
			if out, rc := signInRunPaths(args); out != "" {
				_ = os.WriteFile(out, []byte(`{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","subscriptionType":"max"}`), 0o600)
				_ = os.WriteFile(rc, []byte("0"), 0o600)
			}
		}
		// Only the sign-in session's own reads carry the empty status: the
		// status reads of StartLogin's own context session must keep answering
		// "live", or they would be read as a session that ended.
		if len(args) == 5 && args[0] == "display-message" && args[4] == paneDeadFormat &&
			strings.HasPrefix(args[3], reservedSignInPrefix) {
			reads++
			if reads <= 1+paneStatusPokeTries {
				// Poll 1: dead, and no exit status yet — the unread case. The
				// watcher must not spend it as a success.
				return []byte("1\t\n"), nil
			}
			// Poll 2: the CLI refused; the exit status has landed.
			return []byte("1\t3\n"), nil
		}
		return f.exec(ctx, name, args...)
	}
	d := steppedDriver(wrapped, time.Second)

	out, err := d.StartLogin("anthropic")
	if err != nil {
		t.Fatalf("StartLogin = %v", err)
	}
	if out.State == fleet.LoginApproved {
		t.Fatalf("a dead pane with no exit status was read as a success: %+v", out)
	}
	if out.State != fleet.LoginFailed || !strings.Contains(out.Reason, "did not accept the sign-in") {
		t.Fatalf("StartLogin = %+v; want the status that landed after the poke (3) to fail it", out)
	}
}

// Item 1: the program writes its exit code and THEN exits, and the pane is only
// marked dead after that — so the driver can read the exit-code file, find it
// not there yet, and see the pane dead on the very next query, reporting a run
// that plainly succeeded as "ended without a result" (measured at 8/200). The
// exit code is read once more when the pane is dead.
func TestRunInContextReadsTheExitCodeThatLandsJustBeforeThePaneGoes(t *testing.T) {
	f := &fakeMux{}
	var outPath, rcPath string
	wrapped := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "new-session" {
			outPath, rcPath = signInRunPaths(args)
		}
		// The finish lands exactly here: after the driver's first read of the
		// exit code and before it asks whether the pane is dead.
		if len(args) == 5 && args[0] == "display-message" && args[4] == paneDeadFormat && rcPath != "" {
			if err := os.WriteFile(outPath, []byte("ok\n"), 0o600); err != nil {
				return nil, err
			}
			if err := os.WriteFile(rcPath, []byte("0"), 0o600); err != nil {
				return nil, err
			}
			return []byte("1\t0\n"), nil
		}
		return f.exec(ctx, name, args...)
	}
	d := New("testbox", withExec(wrapped),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }))

	out, rc, err := d.runInContext(context.Background(), []string{"true"}, nil, time.Minute)
	if err != nil {
		t.Fatalf("runInContext = %v; an exit code written just before the pane went dead must be read", err)
	}
	if rc != 0 || string(out) != "ok\n" {
		t.Errorf("runInContext = (%q, %d), want (\"ok\\n\", 0)", out, rc)
	}
}

// Item 2, the other half: a session the multiplexer cannot resolve at all is
// gone, so the run stops there instead of waiting out its timeout for a result
// nothing can write any more. The clock is stepped so a regression that waits
// fails on the timeout's own wording instead of hanging.
func TestRunInContextStopsAtOnceWhenTheSessionIsGone(t *testing.T) {
	f := &fakeMux{}
	d := steppedDriver(f.exec, time.Minute)

	_, _, err := d.runInContext(context.Background(), []string{"true"}, nil, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "ended without a result") {
		t.Fatalf("runInContext = %v, want the gone-session answer, not the timeout's", err)
	}
	if n := f.countCall("display-message"); n != 1 {
		t.Errorf("the liveness query ran %d times; a gone session is answered on the first", n)
	}
}

// Item 1b: an unreadable status cannot be treated as "signed out" — the caller
// would be told to sign in for a sign-in it cannot get. The POST answers a
// retryable error instead of starting one.
func TestStartLoginAnswersARetryableErrorWhenTheStatusReadCannotBeMade(t *testing.T) {
	// An empty server: every run in context finds its session gone, so the
	// status read fails.
	d := steppedDriver((&fakeMux{}).exec, time.Minute, withGOOS("linux"))

	_, err := d.StartLogin("anthropic")
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("StartLogin = %v, want a retryable unreachable", err)
	}
	if !strings.Contains(fe.Message, "status read") {
		t.Errorf("the refusal must say what could not be read: %q", fe.Message)
	}
}

// Item 3: the watcher can settle an attempt while StartLogin is still waiting
// for an address — a CLI that exits before printing one resolves itself — and
// StartLogin must report that outcome rather than writing its own timeout over
// it.
func TestStartLoginDoesNotWriteATimeoutOverAnAttemptTheWatcherSettled(t *testing.T) {
	f := &fakeMux{}
	wrapped := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "new-session" {
			wrapperStarted(args)
			if joined := strings.Join(args, " "); strings.Contains(joined, "auth status") {
				// The status read answers, and answers "signed out": the
				// watcher's own pass then settles the attempt as failed. The
				// run in context returns as soon as the exit code is there, so
				// writing it with the session is enough.
				out, rc := signInRunPaths(args)
				if out != "" {
					_ = os.WriteFile(out, []byte(`{"loggedIn":false}`), 0o600)
					_ = os.WriteFile(rc, []byte("0"), 0o600)
				}
			}
		}
		// The sign-in CLI exits at once, before printing an address: its pane
		// is dead with status 0, which is what the watcher polls for.
		if len(args) == 5 && args[0] == "display-message" && args[4] == paneDeadFormat {
			return []byte("1\t0\n"), nil
		}
		return f.exec(ctx, name, args...)
	}
	d := steppedDriver(wrapped, time.Second)

	out, err := d.StartLogin("anthropic")
	if err != nil {
		t.Fatalf("StartLogin = %v", err)
	}
	if strings.Contains(out.Reason, "did not print a sign-in address") {
		t.Fatalf("StartLogin wrote its own timeout over the watcher's outcome: %+v", out)
	}
	if out.State != fleet.LoginFailed || !strings.Contains(out.Reason, "did not store a credential") {
		t.Fatalf("StartLogin = %+v; want the watcher's own failure", out)
	}
}

// muster #836: status 0 alone is not a sign-in. A login shell that ends 0
// without reaching the CLI leaves no record, and the machine's sign-in from
// before must not be read as this attempt's.
func TestASignInWhoseCLINeverStartedIsNotApproved(t *testing.T) {
	f := &fakeMux{}
	wrapped := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "new-session" {
			if out, rc := signInRunPaths(args); out != "" {
				_ = os.WriteFile(out, []byte(`{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","subscriptionType":"max"}`), 0o600)
				_ = os.WriteFile(rc, []byte("0"), 0o600)
			}
		}
		if len(args) == 5 && args[0] == "display-message" && args[4] == paneDeadFormat {
			return []byte("1\t0\n"), nil
		}
		return f.exec(ctx, name, args...)
	}
	d := steppedDriver(wrapped, time.Second)

	out, err := d.StartLogin("anthropic")
	if err != nil {
		t.Fatalf("StartLogin = %v", err)
	}
	if out.State != fleet.LoginFailed || !strings.Contains(out.Reason, "without starting the CLI") {
		t.Fatalf("StartLogin = %+v; want a failure that says the CLI never started", out)
	}
}

// scratchServer is a multiplexer that can make a scratch session and still
// answer the call with an error, as a failed second command of the chain or a
// client cut off does (muster #844). It holds the sessions it has made until
// each is killed. A status read it does not fail answers "signed out".
type scratchServer struct {
	fakeMux
	// failMade says which new-session calls fail after the session is made.
	failMade func(args []string) bool
	// onFail runs just before such a call answers.
	onFail func()

	liveMu sync.Mutex
	live   map[string]bool
}

func (s *scratchServer) exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	switch {
	case len(args) > 0 && args[0] == "new-session":
		session := ""
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-s" {
				session = args[i+1]
				break
			}
		}
		s.liveMu.Lock()
		if s.live == nil {
			s.live = map[string]bool{}
		}
		s.live[session] = true
		s.liveMu.Unlock()
		if s.failMade != nil && s.failMade(args) {
			if s.onFail != nil {
				s.onFail()
			}
			return nil, errors.New("exit status 1")
		}
		if out, rc := signInRunPaths(args); out != "" {
			_ = os.WriteFile(out, []byte(`{"loggedIn":false}`), 0o600)
			_ = os.WriteFile(rc, []byte("0"), 0o600)
		}
		return nil, nil
	case len(args) == 3 && args[0] == "kill-session":
		// A real client given a context that has ended never runs.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.liveMu.Lock()
		delete(s.live, strings.TrimPrefix(args[2], "="))
		s.liveMu.Unlock()
		return nil, nil
	}
	return s.fakeMux.exec(ctx, name, args...)
}

func (s *scratchServer) left() []string {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	var names []string
	for n := range s.live {
		names = append(names, n)
	}
	return names
}

// muster #844: a sign-in start that answers an error leaves no scratch session
// behind, though the multiplexer had made it.
func TestAFailedSignInStartLeavesNoScratchSession(t *testing.T) {
	cases := []struct {
		name string
		fail func(args []string) bool
	}{
		{"the sign-in session", func(args []string) bool {
			return strings.Contains(strings.Join(args, " "), "auth login")
		}},
		{"the status read before it", func(args []string) bool {
			return strings.Contains(strings.Join(args, " "), "auth status")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &scratchServer{failMade: c.fail}
			d := steppedDriver(f.exec, time.Second, withGOOS("linux"))

			_, err := d.StartLogin("anthropic")
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
				t.Fatalf("StartLogin = %v, want a retryable unreachable", err)
			}
			if left := f.left(); len(left) != 0 {
				t.Errorf("sessions left running: %q", left)
			}
		})
	}
}

// muster #844: the call can fail because the caller's context ended, and the
// session is ended all the same.
func TestARunInContextCutOffAtItsStartLeavesNoScratchSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &scratchServer{failMade: func([]string) bool { return true }, onFail: cancel}
	d := steppedDriver(f.exec, time.Second, withGOOS("linux"))

	if _, _, err := d.runInContext(ctx, []string{"true"}, nil, time.Minute); err == nil {
		t.Fatal("runInContext answered no error for a start that failed")
	}
	if left := f.left(); len(left) != 0 {
		t.Errorf("sessions left running: %q", left)
	}
}

// wrapperStarted writes the record a real wrapper writes just before it starts
// the program of a new-session, when the command names one.
func wrapperStarted(args []string) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "muster" && args[i+1] != "" {
			_ = os.WriteFile(args[i+1], []byte("/usr/bin\n"), 0o600)
		}
	}
}

// Item 4: a refresh that began before the attempt moved is older than the
// attempt's own answer, so it is dropped rather than cached for five minutes
// over the newer one. The refresh flag is cleared either way.
func TestRefreshCurrentDropsAnAnswerThatPredatesTheLatestAttempt(t *testing.T) {
	t.Run("the attempt moved while it ran", func(t *testing.T) {
		d := steppedDriver((&fakeMux{}).exec, time.Minute)
		m := d.signIn()
		m.mu.Lock()
		m.refreshing = true
		gen := m.attemptGen
		m.attemptGen++
		m.mu.Unlock()

		d.refreshCurrent(gen)

		m.mu.Lock()
		defer m.mu.Unlock()
		if m.hasCurrent {
			t.Error("a refresh older than the attempt was cached over it")
		}
		if m.refreshing {
			t.Error("the refresh flag must be cleared even when the answer is dropped")
		}
	})
	t.Run("nothing moved", func(t *testing.T) {
		d := steppedDriver((&fakeMux{}).exec, time.Minute)
		m := d.signIn()
		m.mu.Lock()
		m.refreshing = true
		gen := m.attemptGen
		m.mu.Unlock()

		d.refreshCurrent(gen)

		m.mu.Lock()
		defer m.mu.Unlock()
		if !m.hasCurrent {
			t.Error("a refresh against an unmoved attempt must be cached")
		}
		if m.refreshing {
			t.Error("the refresh flag must be cleared")
		}
	})
}

// signInRunPaths pulls the output and exit-code paths out of a runInContext
// new-session argv: the capture script's own name is followed by them.
func signInRunPaths(args []string) (out, rc string) {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "muster-signin" {
			return args[i+1], args[i+2]
		}
	}
	return "", ""
}

// countCall counts the multiplexer calls whose verb is verb.
func (f *fakeMux) countCall(verb string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if len(c) > 0 && c[0] == verb {
			n++
		}
	}
	return n
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
