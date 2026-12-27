package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #735: the service continuing past the account-changed dialog by itself.
// The multiplexer and the dialog are fakes, written to the wording of
// account_changed_test.go; the account folders, state files and state store are
// real.

// continueOption is the option the service may press, from was to now.
func continueOption(was, now string) string {
	return "Continue, and don't ask again for " + was + " → " + now
}

// replacedSignIn is the dialog of the one case the service answers: the
// machine's own sign-in was replaced, and no held account is the old one.
func replacedSignIn() []string {
	return []string{"Exit Claude Code", "Change login", "Copy to " + primaryAddress + " and continue",
		continueOption("old@example.test", primaryAddress)}
}

// drawnDialog is a dialog drawn from fixed text. It leaves the screen on a digit
// unless it is stubborn.
type drawnDialog struct {
	body     string
	stubborn bool
	answered bool
}

func (g *drawnDialog) press(key string) {
	if _, err := strconv.Atoi(key); err == nil && !g.stubborn {
		g.answered = true
	}
}

func (g *drawnDialog) screen() string {
	if g.answered {
		return idleFixtureFor("answered")
	}
	return g.body
}

// accountDialogText draws options as the dialog does, highlighting one (1-based).
func accountDialogText(highlighted int, options []string) string {
	var b strings.Builder
	b.WriteString("\n  This session belongs to another account\n\n")
	for i, o := range options {
		mark := "  "
		if i+1 == highlighted {
			mark = "❯ "
		}
		fmt.Fprintf(&b, "  %s%d. %s\n", mark, i+1, o)
	}
	b.WriteString("\n  Enter to select · ↑/↓ to navigate · Esc to cancel\n")
	return b.String()
}

func dialogOf(options []string) *drawnDialog {
	return &drawnDialog{body: accountDialogText(1, options)}
}

// continueEnv is a driver with three accounts (the machine's own sign-in,
// "other" signed in, "work" signed out) and one session this service did not
// start, idle.
func continueEnv(t *testing.T) (e *sandboxEnv, other string) {
	t.Helper()
	e, _, other = accountListEnv(t)
	e.f.sessions = []fakeSession{{name: "alpha", paneID: "%1", cwd: e.cwd, pid: 100, created: 1785600000}}
	e.f.captures["%1"] = idleFixtureFor("alpha")
	return e, other
}

func continuePass(t *testing.T, d *Driver) []driver.AccountChangeResult {
	t.Helper()
	out, err := d.ContinueAccountChanges(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func keysSent(f *fakeMux) string {
	var out [][]string
	for _, c := range f.callsSnapshot() {
		if c[0] == "send-keys" {
			out = append(out, sentKeys(c))
		}
	}
	return fmt.Sprint(out)
}

func wantAnswered(t *testing.T, got []driver.AccountChangeResult, id string) {
	t.Helper()
	want := driver.AccountChangeResult{ID: id, Outcome: fleet.OutcomeSubmitted}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("results = %+v, want %+v", got, want)
	}
}

func wantLeft(t *testing.T, e *sandboxEnv, got []driver.AccountChangeResult, why driver.AccountChangeReason) {
	t.Helper()
	want := driver.AccountChangeResult{ID: "alpha", Reason: why}
	if len(got) != 1 || got[0] != want {
		t.Errorf("results = %+v, want %+v", got, want)
	}
	if sent := keysSent(e.f); sent != "[]" {
		t.Errorf("keys sent = %s, want none", sent)
	}
}

func TestContinueAnswersAWaitingAccountDialog(t *testing.T) {
	e, _ := continueEnv(t)
	armDialog(e.f, "%1", dialogOf(replacedSignIn()))

	wantAnswered(t, continuePass(t, e.d), "alpha")
	if sent := keysSent(e.f); sent != "[[4]]" {
		t.Fatalf("keys sent = %s, want the continue digit alone", sent)
	}
	st, err := e.d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Status == fleet.StatusWaitingInput {
		t.Fatal("the session is still waiting on the dialog")
	}
}

func TestContinueAnswersADialogThatAppearsLater(t *testing.T) {
	e, _ := continueEnv(t)
	if got := continuePass(t, e.d); len(got) != 0 {
		t.Fatalf("results on an idle session = %+v", got)
	}
	armDialog(e.f, "%1", dialogOf(replacedSignIn()))
	wantAnswered(t, continuePass(t, e.d), "alpha")
}

func TestContinueAnswersAWrappedOption(t *testing.T) {
	e, _ := continueEnv(t)
	wrapped := strings.Replace(accountDialogText(1, replacedSignIn()), " → "+primaryAddress,
		" →\n       "+primaryAddress, 1)
	armDialog(e.f, "%1", &drawnDialog{body: wrapped})
	wantAnswered(t, continuePass(t, e.d), "alpha")
}

func TestContinueLeavesADialogItDoesNotRecogniseWhole(t *testing.T) {
	cont := continueOption("old@example.test", primaryAddress)
	noKey := map[string]string{
		"reworded continue": accountDialogText(1, []string{"Exit Claude Code", "Change login", "Continue to " + primaryAddress}),
		"no don't ask again": accountDialogText(1, []string{"Exit Claude Code", "Change login",
			"Copy to " + primaryAddress + " and continue"}),
		"unnumbered": "\n  This session belongs to another account\n\n  ❯ Exit Claude Code\n    Change login\n    " +
			cont + "\n\n  Enter to select · Esc to cancel\n",
	}
	for name, body := range noKey {
		t.Run(name, func(t *testing.T) {
			e, _ := continueEnv(t)
			armDialog(e.f, "%1", &drawnDialog{body: body})
			continuePass(t, e.d)
			if sent := keysSent(e.f); sent != "[]" {
				t.Errorf("keys sent = %s, want none", sent)
			}
		})
	}
	// Still the account-changed dialog, but with no one option to press.
	noOption := map[string]string{
		"two matches": accountDialogText(1, []string{"Exit Claude Code", "Change login", cont, cont}),
		"copy that also stops asking": accountDialogText(1, []string{"Exit Claude Code", "Change login",
			"Copy to " + primaryAddress + " and continue, and don't ask again", cont}),
		"highlighted": accountDialogText(4, replacedSignIn()),
	}
	for name, body := range noOption {
		t.Run(name, func(t *testing.T) {
			e, _ := continueEnv(t)
			armDialog(e.f, "%1", &drawnDialog{body: body})
			wantLeft(t, e, continuePass(t, e.d), driver.AccountChangeNoOption)
			if again := continuePass(t, e.d); len(again) != 0 {
				t.Errorf("reported again: %+v", again)
			}
		})
	}
}

// managedOn makes the listed session one this service started on account, with
// the credential that goes with it.
func managedOn(e *sandboxEnv, account, credential string) {
	e.f.sessions[0].managed = true
	e.f.sessions[0].account = account
	e.f.sessions[0].credential = credential
}

func TestContinueNeverCarriesAConversationBetweenHeldAccounts(t *testing.T) {
	for name, tc := range map[string]struct {
		was, now string
		account  string
	}{
		// The conversation is another held account's, opened on this one.
		"old account is held": {was: "other@example.com", now: primaryAddress, account: primaryAccountID},
		// The dialog's new account is not the one the session is bound to.
		"session is on another": {was: "old@example.test", now: "other@example.com", account: primaryAccountID},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := continueEnv(t)
			managedOn(e, tc.account, "")
			armDialog(e.f, "%1", dialogOf([]string{"Exit Claude Code", "Change login", continueOption(tc.was, tc.now)}))
			wantLeft(t, e, continuePass(t, e.d), driver.AccountChangeOtherAccount)
		})
	}
}

func TestContinueAnswersASessionBoundToAFolderWhoseSignInWasReplaced(t *testing.T) {
	e, other := continueEnv(t)
	managedOn(e, "other", credentialIdentity(map[string]string{configDirVar: other}))
	armDialog(e.f, "%1", dialogOf([]string{"Exit Claude Code", "Change login",
		continueOption("old@example.test", "other@example.com")}))
	wantAnswered(t, continuePass(t, e.d), "alpha")
}

func TestContinueLeavesAnUnknownAccount(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T, e *sandboxEnv, other string){
		"session handed a token": func(_ *testing.T, e *sandboxEnv, _ string) {
			managedOn(e, "", "c-0123456789ab")
		},
		"a held sign-in cannot be read": func(t *testing.T, _ *sandboxEnv, other string) {
			if err := os.WriteFile(filepath.Join(other, ".claude.json"), []byte("not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"the option names no address": func(_ *testing.T, e *sandboxEnv, _ string) {
			armDialog(e.f, "%1", dialogOf([]string{"Exit Claude Code", "Change login",
				continueOption("Old Organisation", "New Organisation")}))
		},
		"two accounts share the address": func(t *testing.T, _ *sandboxEnv, other string) {
			signIn(t, filepath.Join(other, ".claude.json"), primaryAddress, "pro")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, other := continueEnv(t)
			armDialog(e.f, "%1", dialogOf(replacedSignIn()))
			arrange(t, e, other)
			wantLeft(t, e, continuePass(t, e.d), driver.AccountChangeUnknownAccount)
		})
	}
}

func TestContinueAnswersOncePerDialogAndRun(t *testing.T) {
	e, _ := continueEnv(t)
	g := dialogOf(replacedSignIn())
	g.stubborn = true
	armDialog(e.f, "%1", g)

	got := continuePass(t, e.d)
	if len(got) != 1 || got[0].Outcome != fleet.OutcomeUnknown {
		t.Fatalf("results = %+v, want one unknown answer", got)
	}
	for range 3 {
		if again := continuePass(t, e.d); len(again) != 0 {
			t.Fatalf("a second answer: %+v", again)
		}
	}
	// A service started again over the same state gives no second answer.
	restarted := New("testbox", WithState(e.d.store))
	if !restarted.accountDialogAnswered(e.d.accountClaims[0]) {
		t.Fatal("the mark did not survive a restart")
	}
	if sent := keysSent(e.f); sent != "[[4]]" {
		t.Fatalf("keys sent = %s, want one", sent)
	}

	// The same words in a new run of the session are a new dialog.
	e.f.sessions[0].created++
	if got := continuePass(t, e.d); len(got) != 1 {
		t.Fatalf("results for a new run = %+v", got)
	}
	// And the mark of the run that is gone is forgotten.
	if n := len(e.d.accountClaims); n != 1 {
		t.Errorf("%d marks kept, want 1", n)
	}
}

func TestContinueAnswersEverySessionShowingTheSameWords(t *testing.T) {
	e, _ := continueEnv(t)
	e.f.sessions = append(e.f.sessions, fakeSession{name: "beta", paneID: "%2", cwd: e.cwd, pid: 200, created: 1785600001})
	armDialog(e.f, "%1", dialogOf(replacedSignIn()))
	armDialog(e.f, "%2", dialogOf(replacedSignIn()))
	if got := continuePass(t, e.d); len(got) != 2 {
		t.Fatalf("results = %+v, want both answered", got)
	}
	if sent := keysSent(e.f); sent != "[[4] [4]]" {
		t.Fatalf("keys sent = %s", sent)
	}
}

// onListing runs change before the n-th listing of the panes is answered.
func onListing(e *sandboxEnv, n int, change func()) {
	seen := 0
	e.mux = func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] == "list-panes" {
			if seen++; seen == n {
				e.f.mu.Lock()
				change()
				e.f.mu.Unlock()
			}
		}
		return nil, nil, false
	}
}

func TestContinueSendsNothingToADialogThatChangedAndTriesAgain(t *testing.T) {
	e, _ := continueEnv(t)
	armDialog(e.f, "%1", dialogOf(replacedSignIn()))
	// The pass lists once, and the answer lists again before it types.
	onListing(e, 2, func() {
		armDialog(e.f, "%1", dialogOf([]string{"Exit Claude Code", "Change login",
			continueOption("another@example.test", primaryAddress)}))
	})
	wantLeft(t, e, continuePass(t, e.d), driver.AccountChangeRefused)
	wantAnswered(t, continuePass(t, e.d), "alpha")
}

func TestContinueKeepsTheMarkWhenTheKeyMayHaveGone(t *testing.T) {
	e, _ := continueEnv(t)
	armDialog(e.f, "%1", dialogOf(replacedSignIn()))
	sends := 0
	e.mux = func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "send-keys" {
			return nil, nil, false
		}
		sends++
		return nil, errors.New("the multiplexer went away"), true
	}
	got := continuePass(t, e.d)
	if len(got) != 1 || got[0].Outcome != fleet.OutcomeUnknown {
		t.Fatalf("results = %+v, want one unknown answer", got)
	}
	continuePass(t, e.d)
	if sends != 1 {
		t.Fatalf("%d key sends, want 1", sends)
	}
}

func TestContinueSendsNothingItCannotRecord(t *testing.T) {
	e, _ := continueEnv(t)
	// A directory where the record goes: the save's rename over it fails.
	if err := os.MkdirAll(filepath.Join(e.d.store.Dir(), accountDialogsDocument+".json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	armDialog(e.f, "%1", dialogOf(replacedSignIn()))
	wantLeft(t, e, continuePass(t, e.d), driver.AccountChangeNotRecorded)
}

func TestContinueAnswersNothingWhenTheRecordCannotBeRead(t *testing.T) {
	e, _ := continueEnv(t)
	if err := os.WriteFile(filepath.Join(e.d.store.Dir(), accountDialogsDocument+".json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.d.loadAccountDialogs()
	armDialog(e.f, "%1", dialogOf(replacedSignIn()))
	wantLeft(t, e, continuePass(t, e.d), driver.AccountChangeNotRecorded)
}
