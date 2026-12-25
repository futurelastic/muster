//go:build !windows

package tmux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// muster #794 against a real multiplexer, with testdata/fakeclaude-signin.sh as
// the CLI: the add runs the sign-in of muster #617 against a folder of its own.
// The names match CredentialLoginLive so CI runs them with the sign-in's own.
//
// Run with FLEET_TMUX_INTEGRATION=1 and a multiplexer on PATH.

type accountAddRig struct {
	*signInRig
	d             *Driver
	state         string // the machine's own state file
	defaultSignIn string
}

func newAccountAddRig(t *testing.T) *accountAddRig {
	t.Helper()
	g := newSignInRig(t)
	home := t.TempDir()
	cfg := filepath.Join(home, ".claude")
	mkdirs(t, filepath.Join(cfg, agentProjectsDir), filepath.Join(home, "state"))
	r := &accountAddRig{signInRig: g, state: filepath.Join(home, ".claude.json"),
		defaultSignIn: filepath.Join(cfg, ".credentials.json")}
	signIn(t, r.state, "machine@example.invalid", "max")
	if err := os.WriteFile(r.defaultSignIn, []byte(`{"signIn":"the machine's own"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(filepath.Join(home, "state"))
	if err != nil {
		t.Fatal(err)
	}
	r.d = New("testbox", WithBinary(g.r.wrapper), WithServer(g.r.name), WithLoginShell("/bin/sh"),
		WithSessionEnv(g.env), WithState(st), WithRecordRoot(filepath.Join(cfg, agentProjectsDir)),
		WithCredentialPath(r.state), WithAccountFolders(AccountFolderOptions{}))
	r.d.agentProgram = g.fake
	return r
}

func (r *accountAddRig) wait(t *testing.T, id string) fleet.CredentialLogin {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		got, err := r.d.AccountLoginStatus(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != fleet.LoginPending && got.State != fleet.LoginProving {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("the attempt is still %q", got.State)
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func (r *accountAddRig) start(t *testing.T, added func(string)) fleet.CredentialLogin {
	t.Helper()
	got, err := r.d.StartAccountLogin(added)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if got.State != fleet.LoginPending || !strings.Contains(got.URL, "oauth/authorize") {
		t.Fatalf("start = %+v", got)
	}
	return got
}

func (r *accountAddRig) ids(t *testing.T) []string {
	t.Helper()
	list, err := r.d.Accounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range list {
		out = append(out, a.ID)
	}
	return out
}

func TestCredentialLoginLiveAccountAddListsOnlyOnceProved(t *testing.T) {
	r := newAccountAddRig(t)
	hold := filepath.Join(r.root, "hold-proof")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	digests := make(chan string, 4)
	added := func(d string) { digests <- d }

	start := r.start(t, added)
	if _, err := r.d.SubmitAccountLoginCode(start.ID, []byte("ABCD-1234#WXYZ-5678")); err != nil {
		t.Fatal(err)
	}
	if !r.waitMarker("proof-ran", 60*time.Second) {
		t.Fatal("the proof never ran")
	}
	if ids := r.ids(t); len(ids) != 1 {
		t.Errorf("listed before it was proved: %v", ids)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	got := r.wait(t, start.ID)
	if got.State != fleet.LoginApproved || got.AccountID == "" || got.Account == nil ||
		got.Account.Email != "second@example.invalid" {
		t.Fatalf("outcome = %+v", got)
	}
	if ids := r.ids(t); len(ids) != 2 || ids[1] != got.AccountID {
		t.Fatalf("list = %v", ids)
	}
	folder := filepath.Join(r.d.accounts.Root(), got.AccountID)
	first, err := os.ReadFile(filepath.Join(folder, ".credentials.json"))
	if err != nil {
		t.Fatal(err)
	}

	// The same address again: one account, a new sign-in.
	again := r.start(t, added)
	if _, err := r.d.SubmitAccountLoginCode(again.ID, []byte("ABCD-1234#WXYZ-5678")); err != nil {
		t.Fatal(err)
	}
	if out := r.wait(t, again.ID); out.State != fleet.LoginApproved || out.AccountID != got.AccountID {
		t.Fatalf("the second sign-in = %+v", out)
	}
	if ids := r.ids(t); len(ids) != 2 {
		t.Errorf("list = %v", ids)
	}
	second, err := os.ReadFile(filepath.Join(folder, ".credentials.json"))
	if err != nil || string(second) == string(first) {
		t.Errorf("the sign-in was not renewed: %q %v", second, err)
	}
	if len(digests) != 2 {
		t.Errorf("added was called %d times", len(digests))
	}
	if b, err := os.ReadFile(r.defaultSignIn); err != nil || string(b) != `{"signIn":"the machine's own"}` {
		t.Errorf("the machine's own sign-in = %q %v", b, err)
	}
	if staged, _ := r.d.accounts.Staged(); len(staged) != 0 {
		t.Errorf("staging left: %v", staged)
	}
	assertNothingLeft(t, r.signInRig)
}

// The login shell removes the staged environment file before the sign-in reads
// it, as the service does once a shell is slower than the file's life. The CLI
// is not started without it (muster #836), and the attempt says so.
func TestCredentialLoginLiveAccountAddWithoutItsStagedEnvironment(t *testing.T) {
	r := newAccountAddRig(t)
	shell := filepath.Join(t.TempDir(), "lateshell")
	script := "#!/bin/sh\n" +
		"# $5 is the staged environment file of the wrapped command\n" +
		"case \" $* \" in *\" auth login \"*) rm -f \"$5\" ;; esac\n" +
		"FIXTURE_ROOT='" + r.root + "'; FIXTURE_CONTEXT=service; export FIXTURE_ROOT FIXTURE_CONTEXT\n" +
		"exec /bin/sh \"$@\"\n"
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.d.shell = shell

	got, err := r.d.StartAccountLogin(func(string) { t.Error("added was called") })
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if got.State == fleet.LoginPending {
		got = r.wait(t, got.ID)
	}
	if got.State != fleet.LoginFailed || !strings.Contains(got.Reason, "did not start") {
		t.Errorf("outcome = %+v", got)
	}
	if r.exists(r.marker("signed-in")) {
		t.Error("the CLI ran the sign-in without its environment")
	}
	if b, err := os.ReadFile(r.defaultSignIn); err != nil || string(b) != `{"signIn":"the machine's own"}` {
		t.Errorf("the machine's own sign-in = %q %v", b, err)
	}
	if staged, _ := r.d.accounts.Staged(); len(staged) != 0 {
		t.Errorf("staging left: %v", staged)
	}
	assertNothingLeft(t, r.signInRig)
}

func TestCredentialLoginLiveAccountAddThatIsAbandonedLeavesNothing(t *testing.T) {
	r := newAccountAddRig(t)
	start := r.start(t, func(string) { t.Error("added was called") })
	if staged, _ := r.d.accounts.Staged(); len(staged) != 1 {
		t.Fatalf("staged = %v", staged)
	}

	// A restarted service knows nothing of the attempt: the sweep ends it.
	other := New("testbox", WithBinary(r.r.wrapper), WithServer(r.r.name), WithLoginShell("/bin/sh"),
		WithSessionEnv(r.env))
	other.agentProgram, other.accounts = r.fake, r.d.accounts
	// Stop this instance's watcher from settling it first.
	r.d.signIn().mu.Lock()
	r.d.signIn().adding.settled = true
	r.d.signIn().mu.Unlock()
	other.SweepAccountLogins()

	if staged, _ := r.d.accounts.Staged(); len(staged) != 0 {
		t.Errorf("staging left: %v", staged)
	}
	if ids := r.ids(t); len(ids) != 1 {
		t.Errorf("list = %v", ids)
	}
	if _, err := other.AccountLoginStatus(start.ID); !isKind(err, fleet.ErrorNotFound) {
		t.Errorf("the restarted service knows the attempt: %v", err)
	}
	assertNothingLeft(t, r.signInRig)
}

func TestCredentialLoginLiveAccountAddWithAWrongCodeLeavesNothing(t *testing.T) {
	r := newAccountAddRig(t)
	start := r.start(t, func(string) { t.Error("added was called") })
	if _, err := r.d.SubmitAccountLoginCode(start.ID, []byte("WRONG-0000#CODE-0000")); err != nil {
		t.Fatal(err)
	}
	if got := r.wait(t, start.ID); got.State != fleet.LoginFailed {
		t.Fatalf("outcome = %+v", got)
	}
	accounts, _ := r.d.accounts.Existing()
	staged, _ := r.d.accounts.Staged()
	if len(accounts) != 0 || len(staged) != 0 {
		t.Errorf("folders left: %v %v", accounts, staged)
	}
	assertNothingLeft(t, r.signInRig)
}
