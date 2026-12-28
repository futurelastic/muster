package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// muster #794: adding an account. The folders, state files and state store are
// real; the multiplexer and the agent CLI are played here.

const (
	addedAddress = "second@example.com"
	goodCode     = "ABCD-1234#WXYZ-5678"
)

// scratch is one throwaway session of the played multiplexer.
type scratch struct {
	folder string // the configuration folder the staged environment named
	dead   bool
	status int
}

// playedCLI is the agent CLI as the add sees it: it signs a folder in when the
// right code is pasted, and reads that folder back.
type playedCLI struct {
	mu sync.Mutex
	// mux answers for every session that is not one of the sign-in's.
	mux      *fakeMux
	sessions map[string]*scratch
	code     string

	address    string
	emptyFold  string // `auth status` of a folder nobody has signed in to
	noURL      bool
	onNoURL    func()
	storeNone  bool // the sign-in is kept somewhere other than the folder
	noIdentity bool // the state file names nobody afterwards
	proofFails bool
	proofHold  chan struct{}
	proving    chan struct{}
	signedInAs int

	method     string // the auth method of a signed-in folder, "" for claude.ai
	startFails bool   // the sign-in session is made and still answered an error
	// envLostTo, when set, is the login whose shell came too late for the staged
	// environment file: only its command says where it signs in, and without that
	// it is this folder, the machine's own.
	envLostTo string
	loginArgs []string // the command of the last sign-in session
}

func (c *playedCLI) live() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for name := range c.sessions {
		out = append(out, name)
	}
	return out
}

func envOf(args []string) map[string]string {
	out := map[string]string{}
	for i := 0; i+2 < len(args); i++ {
		if args[i] != "muster" {
			continue
		}
		raw, _ := os.ReadFile(args[i+2])
		for _, line := range strings.Split(string(raw), "\n") {
			if name, value, ok := strings.Cut(line, "="); ok {
				out[name] = value
			}
		}
		break
	}
	return out
}

func (c *playedCLI) statusOf(folder string) string {
	c.mu.Lock()
	empty := c.emptyFold
	c.mu.Unlock()
	address, err := os.ReadFile(filepath.Join(folder, ".played-address"))
	if err != nil {
		return empty
	}
	c.mu.Lock()
	method := c.method
	c.mu.Unlock()
	if method == "" {
		method = "claude.ai"
	}
	return `{"loggedIn":true,"authMethod":"` + method + `","apiProvider":"firstParty","email":"` + string(address) + `","subscriptionType":"max"}`
}

// signInFolder is what the CLI stores when the sign-in succeeds.
func (c *playedCLI) signInFolder(folder string) {
	c.signedInAs++
	write := func(name, body string) { _ = os.WriteFile(filepath.Join(folder, name), []byte(body), 0o600) }
	write(".played-address", c.address)
	if !c.storeNone {
		write(".credentials.json", fmt.Sprintf(`{"sign-in":%d}`, c.signedInAs))
	}
	if !c.noIdentity {
		write(".claude.json", `{"oauthAccount":{"emailAddress":"`+c.address+`","subscriptionType":"max"}}`)
	}
}

func (c *playedCLI) run(ctx context.Context, args []string) ([]byte, error, bool) {
	target := func() string {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-t" || args[i] == "-s" {
				// A kill names its session exactly, "=name".
				return strings.TrimPrefix(strings.TrimPrefix(args[i+1], "%"), "=")
			}
		}
		return ""
	}
	switch args[0] {
	case "new-session":
		name := target()
		if !strings.HasPrefix(name, reservedSignInPrefix) {
			return nil, nil, false
		}
		s := &scratch{folder: envOf(args)[configDirVar]}
		out, rc := signInRunPaths(args)
		c.mu.Lock()
		login := out == ""
		if login {
			c.loginArgs = args
		}
		if login && c.envLostTo != "" {
			s.folder = c.envLostTo
		}
		for _, arg := range args {
			if folder, ok := strings.CutPrefix(arg, configDirVar+"="); ok {
				s.folder = folder
			}
		}
		c.sessions[name] = s
		fails := login && c.startFails
		c.mu.Unlock()
		if login && !fails {
			wrapperStarted(args)
		}
		if fails {
			return nil, errors.New("exit status 1"), true
		}
		if !login {
			body, code := c.runProgram(args, s.folder)
			_ = os.WriteFile(out, []byte(body), 0o600)
			_ = os.WriteFile(rc, []byte(code), 0o600)
		}
		return []byte("$9\n"), nil, true
	case "list-sessions":
		out, err := c.mux.exec(ctx, "mux", args...)
		if args[len(args)-1] == "#{session_name}" {
			for _, name := range c.live() {
				out = append(out, []byte(name+"\n")...)
			}
			err = nil
		}
		return out, err, true
	}
	name := target()
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[name]
	switch {
	case args[0] == "list-panes" && s != nil:
		return []byte("%" + name + "\n"), nil, true
	case args[0] == "display-message" && args[len(args)-1] == paneDeadFormat:
		if s == nil {
			return []byte("\t\n"), nil, true
		}
		if !s.dead {
			return []byte("0\t\n"), nil, true
		}
		return []byte(fmt.Sprintf("1\t%d\n", s.status)), nil, true
	case args[0] == "capture-pane" && strings.HasPrefix(name, reservedSignInPrefix):
		if c.noURL {
			if c.onNoURL != nil {
				c.onNoURL()
			}
			return []byte("starting\n"), nil, true
		}
		return []byte("https://claude.ai/oauth/authorize?code=true&n=" + name + "\n"), nil, true
	case args[0] == "load-buffer" && len(args) > 3:
		raw, _ := os.ReadFile(args[3])
		c.code = string(raw)
		return nil, nil, true
	case args[0] == "send-keys" && s != nil:
		s.dead = true
		if c.code == goodCode {
			c.signInFolder(s.folder)
		} else {
			s.status = 1
		}
		return nil, nil, true
	case args[0] == "kill-session" && strings.HasPrefix(name, reservedSignInPrefix):
		delete(c.sessions, name)
		return nil, nil, true
	}
	return nil, nil, false
}

func (c *playedCLI) runProgram(args []string, folder string) (string, string) {
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "auth status"):
		return c.statusOf(folder), "0"
	case strings.Contains(joined, " -p "):
		c.mu.Lock()
		hold, proving, fails := c.proofHold, c.proving, c.proofFails
		c.mu.Unlock()
		if hold != nil {
			close(proving)
			<-hold
		}
		if fails {
			return "no", "1"
		}
		return "ok", "0"
	}
	return "", "2"
}

// addEnv is a driver with the machine's own sign-in, the played CLI and no
// account folder yet.
type addEnv struct {
	*sandboxEnv
	cli     *playedCLI
	state   string // the default state file
	signIns string // the default sign-in file

	mu     sync.Mutex
	listed []string // the digests `added` was told
}

func newAddEnv(t *testing.T) *addEnv {
	t.Helper()
	e, _ := newAccountEnv(t)
	cli := &playedCLI{mux: e.f, sessions: map[string]*scratch{}, address: addedAddress,
		emptyFold: `{"loggedIn":false,"authMethod":"none","apiProvider":"firstParty"}`}
	e.f.sessions = nil
	e.mux = cli.run
	e.d.goos = "linux"
	e.d.signInInFile = true
	a := &addEnv{sandboxEnv: e, cli: cli, state: filepath.Join(e.home, ".claude.json"),
		signIns: filepath.Join(e.cfg, ".credentials.json")}
	e.d.credentialPath = a.state
	signIn(t, a.state, primaryAddress, "max")
	return a
}

func (a *addEnv) added(digest string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.listed = append(a.listed, digest)
}

func (a *addEnv) digests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.listed...)
}

func (a *addEnv) start(t *testing.T) fleet.CredentialLogin {
	t.Helper()
	got, err := a.d.StartAccountLogin(a.added)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return got
}

// add runs one attempt with code to its end.
func (a *addEnv) add(t *testing.T, code string) fleet.CredentialLogin {
	t.Helper()
	got := a.start(t)
	if got.State != fleet.LoginPending || got.URL == "" || !got.NeedsCode {
		t.Fatalf("start = %+v, want pending with an address", got)
	}
	if _, err := a.d.SubmitAccountLoginCode(got.ID, []byte(code)); err != nil {
		t.Fatalf("code: %v", err)
	}
	return a.wait(t, got.ID)
}

func (a *addEnv) wait(t *testing.T, id string) fleet.CredentialLogin {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		got, err := a.d.AccountLoginStatus(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != fleet.LoginPending && got.State != fleet.LoginProving {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("the attempt is still %q", got.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (a *addEnv) folders(t *testing.T) (accounts, staged []string) {
	t.Helper()
	accounts, err := a.d.accounts.Existing()
	if err != nil {
		t.Fatal(err)
	}
	staged, err = a.d.accounts.Staged()
	if err != nil {
		t.Fatal(err)
	}
	return accounts, staged
}

// wantNothingLeft: no account, no staging folder, no scratch session, nothing
// reported as added.
func (a *addEnv) wantNothingLeft(t *testing.T) {
	t.Helper()
	accounts, staged := a.folders(t)
	if len(accounts) != 0 || len(staged) != 0 {
		t.Errorf("folders left: accounts %v, staged %v", accounts, staged)
	}
	if live := a.cli.live(); len(live) != 0 {
		t.Errorf("sessions left: %v", live)
	}
	if got := a.digests(); len(got) != 0 {
		t.Errorf("reported added: %v", got)
	}
	if list := listAccounts(t, a.sandboxEnv); len(list) != 1 {
		t.Errorf("listed: %+v", list)
	}
}

func readBytes(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAccountAddListsTheNewAccountOnlyOnceProved(t *testing.T) {
	a := newAddEnv(t)
	a.cli.proofHold, a.cli.proving = make(chan struct{}), make(chan struct{})
	before, beforeState := readBytes(t, a.signIns), readBytes(t, a.state)

	start := a.start(t)
	if _, err := a.d.SubmitAccountLoginCode(start.ID, []byte(goodCode)); err != nil {
		t.Fatal(err)
	}
	<-a.cli.proving
	if got, err := a.d.AccountLoginStatus(start.ID); err != nil || got.State != fleet.LoginProving || got.URL != "" {
		t.Errorf("while proving: %+v %v", got, err)
	}
	if list := listAccounts(t, a.sandboxEnv); len(list) != 1 {
		t.Errorf("listed before it was proved: %+v", list)
	}
	// A second start while one is being proved joins it, also past its deadline.
	a.advance(signInLifetime + time.Minute)
	if again := a.start(t); again.ID != start.ID {
		t.Errorf("a second attempt %q began beside %q", again.ID, start.ID)
	}
	close(a.cli.proofHold)

	got := a.wait(t, start.ID)
	if got.State != fleet.LoginApproved || got.Proof == nil || got.Proof.State != fleet.ProofPassed ||
		got.Account == nil || got.Account.Email != addedAddress || got.AccountID == "" {
		t.Fatalf("outcome = %+v", got)
	}
	list := listAccounts(t, a.sandboxEnv)
	row, ok := list[got.AccountID]
	if len(list) != 2 || !ok || row.State != fleet.AccountOK || row.Account == nil || row.Account.Email != addedAddress ||
		!strings.HasPrefix(row.ID, newAccountIDPrefix) || strings.Contains(row.ID, "second") {
		t.Fatalf("list = %+v", list)
	}
	folder := filepath.Join(a.d.accounts.Root(), got.AccountID)
	if want := credentialIdentity(map[string]string{configDirVar: folder}); len(a.digests()) != 1 || a.digests()[0] != want {
		t.Errorf("added = %v, want one %s", a.digests(), want)
	}
	if _, staged := a.folders(t); len(staged) != 0 {
		t.Errorf("staging left: %v", staged)
	}
	if readBytes(t, a.signIns) != before || readBytes(t, a.state) != beforeState {
		t.Error("the default account's files changed")
	}
	if _, err := os.Readlink(filepath.Join(folder, "projects")); err != nil {
		t.Errorf("the published folder lost its links: %v", err)
	}
	// The add has a slot of its own.
	if _, err := a.d.LoginStatus(signInProvider, start.ID); !isKind(err, fleet.ErrorNotFound) {
		t.Errorf("the credentials sign-in answers for an add: %v", err)
	}
	m := a.d.signIn()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.attempt != nil || m.hasCurrent || m.attemptGen != 0 {
		t.Errorf("an add moved the machine's own sign-in: %+v gen=%d", m.attempt, m.attemptGen)
	}
}

func TestAccountAddLeavesNothing(t *testing.T) {
	failed := func(want string) func(*testing.T, *addEnv) {
		return func(t *testing.T, a *addEnv) {
			t.Helper()
			got := a.add(t, goodCode)
			if got.State != fleet.LoginFailed || !strings.Contains(got.Reason, want) ||
				got.Account != nil || got.AccountID != "" {
				t.Errorf("outcome = %+v, want failed: %s", got, want)
			}
			if strings.Contains(got.Reason, "@") || strings.Contains(got.Reason, a.home) {
				t.Errorf("the reason names an address or a path: %q", got.Reason)
			}
		}
	}
	cases := []struct {
		name string
		set  func(*addEnv)
		run  func(*testing.T, *addEnv)
	}{
		{name: "a wrong code", run: func(t *testing.T, a *addEnv) {
			if got := a.add(t, "WRONG-0000#CODE-0000"); got.State != fleet.LoginFailed {
				t.Errorf("outcome = %+v", got)
			}
		}},
		{name: "nobody finishes it", run: func(t *testing.T, a *addEnv) {
			start := a.start(t)
			a.advance(signInLifetime + time.Second)
			if got := a.wait(t, start.ID); got.State != fleet.LoginExpired {
				t.Errorf("outcome = %+v", got)
			}
		}},
		{name: "no address", set: func(a *addEnv) {
			a.cli.noURL = true
			a.cli.onNoURL = func() { a.advance(signInURLTimeout + time.Second) }
		}, run: func(t *testing.T, a *addEnv) {
			if got := a.start(t); got.State != fleet.LoginFailed || !strings.Contains(got.Reason, "address") {
				t.Errorf("outcome = %+v", got)
			}
		}},
		{name: "the session vanishes", run: func(t *testing.T, a *addEnv) {
			start := a.start(t)
			a.cli.mu.Lock()
			a.cli.sessions = map[string]*scratch{}
			a.cli.mu.Unlock()
			if got := a.wait(t, start.ID); got.State != fleet.LoginFailed || !strings.Contains(got.Reason, "ended") {
				t.Errorf("outcome = %+v", got)
			}
		}},
		{name: "the proof does not answer", set: func(a *addEnv) { a.cli.proofFails = true },
			run: func(t *testing.T, a *addEnv) {
				failed("proof session did not answer")(t, a)
				m := a.d.signIn()
				m.mu.Lock()
				r := m.adding.login.Reason
				m.mu.Unlock()
				if strings.Contains(r, "stored") || !strings.Contains(r, "usage limit") {
					t.Errorf("reason = %q", r)
				}
			}},
		{name: "the sign-in is not a subscription", set: func(a *addEnv) { a.cli.method = "console" },
			run: failed("other than a Claude subscription")},
		{name: "the session is made and the start fails", set: func(a *addEnv) { a.cli.startFails = true },
			run: func(t *testing.T, a *addEnv) {
				if _, err := a.d.StartAccountLogin(a.added); !isKind(err, fleet.ErrorUnreachable) {
					t.Errorf("start: %v", err)
				}
			}},
		{name: "the sign-in is kept elsewhere", set: func(a *addEnv) { a.cli.storeNone = true },
			run: failed("not stored in the account's folder")},
		{name: "the folder names nobody", set: func(a *addEnv) { a.cli.noIdentity = true },
			run: failed("does not name the address")},
		{name: "the runtime names no address", set: func(a *addEnv) { a.cli.address = "" },
			run: failed("named no address")},
		{name: "the machine's own address cannot be read", set: func(a *addEnv) { a.d.credentialPath = a.cwd },
			run: func(t *testing.T, a *addEnv) {
				failed("could not be read")(t, a)
				// Put it back so the list can be read below.
				a.d.credentialPath = a.state
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newAddEnv(t)
			if c.set != nil {
				c.set(a)
			}
			c.run(t, a)
			a.wantNothingLeft(t)
		})
	}
}

// A refusal before the sign-in starts leaves nothing, and a retry is not told an
// attempt is still waiting.
func TestAccountAddRefusalsBeforeTheSignIn(t *testing.T) {
	a := newAddEnv(t)
	a.cli.emptyFold = `{"loggedIn":true,"authMethod":"api_key_helper","apiProvider":"firstParty"}`
	for range 2 {
		if _, err := a.d.StartAccountLogin(a.added); !isKind(err, fleet.ErrorConflict) {
			t.Fatalf("a key helper: %v", err)
		}
	}
	a.wantNothingLeft(t)

	a.cli.emptyFold = "not JSON"
	_, err := a.d.StartAccountLogin(a.added)
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("an unreadable status: %v", err)
	}
	a.wantNothingLeft(t)

	a.d.accounts = nil
	if _, err := a.d.StartAccountLogin(a.added); !isKind(err, fleet.ErrorUnsupported) {
		t.Errorf("no account folders: %v", err)
	}
	a.d.SweepAccountLogins()
}

func TestAccountAddRefusesTheMachinesOwnAddress(t *testing.T) {
	a := newAddEnv(t)
	a.cli.address = strings.ToUpper(primaryAddress)
	before, beforeState := readBytes(t, a.signIns), readBytes(t, a.state)
	got := a.add(t, goodCode)
	if got.State != fleet.LoginFailed || !strings.Contains(got.Reason, "already signed in to") ||
		strings.Contains(strings.ToLower(got.Reason), primaryAddress) {
		t.Fatalf("outcome = %+v", got)
	}
	a.wantNothingLeft(t)
	if readBytes(t, a.signIns) != before || readBytes(t, a.state) != beforeState {
		t.Error("the default account's files changed")
	}
}

// The folder is on the command as well as in the staged environment, so a CLI
// that ran without that environment would still not touch the machine's own
// sign-in. The wrapper no longer starts it at all (muster #836); this is the
// second guard.
func TestAccountAddSignsInToTheStagedFolderWithoutTheStagedEnvironment(t *testing.T) {
	a := newAddEnv(t)
	a.cli.envLostTo = a.cfg
	if err := os.WriteFile(a.signIns, []byte("the machine's own"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := a.add(t, goodCode)
	if readBytes(t, a.signIns) != "the machine's own" {
		t.Error("the machine's own sign-in was replaced")
	}
	if got.State != fleet.LoginApproved {
		t.Errorf("outcome = %+v", got)
	}
	// Nor does the CLI open a browser on the machine the service runs on.
	a.cli.mu.Lock()
	defer a.cli.mu.Unlock()
	if !slices.Contains(a.cli.loginArgs, "BROWSER=true") {
		t.Errorf("sign-in command = %q", a.cli.loginArgs)
	}
	// muster #836: the record that says the CLI was started is gone by the time
	// the attempt reads settled, so no later attempt can lose its own to it.
	record := a.cli.loginArgs[slices.Index(a.cli.loginArgs, "muster")+1]
	if _, err := os.Stat(record); record == "" || !os.IsNotExist(err) {
		t.Errorf("the sign-in's record %q is left behind: %v", record, err)
	}
}

// The proof takes long enough for a sign-in by hand: where the new one belongs is
// read again after it.
func TestAccountAddReadsWhereItBelongsAgainAfterTheProof(t *testing.T) {
	// held starts an add, runs change while its proof waits, and answers the end.
	held := func(t *testing.T, a *addEnv, change func()) fleet.CredentialLogin {
		t.Helper()
		a.cli.proofHold, a.cli.proving = make(chan struct{}), make(chan struct{})
		start := a.start(t)
		if _, err := a.d.SubmitAccountLoginCode(start.ID, []byte(goodCode)); err != nil {
			t.Fatal(err)
		}
		<-a.cli.proving
		change()
		close(a.cli.proofHold)
		return a.wait(t, start.ID)
	}
	byHand := func(t *testing.T, a *addEnv, name, address, stored string) string {
		t.Helper()
		folder := filepath.Join(a.d.accounts.Root(), name)
		mkdirs(t, folder)
		signIn(t, filepath.Join(folder, ".claude.json"), address, "max")
		if err := os.WriteFile(filepath.Join(folder, ".credentials.json"), []byte(stored), 0o600); err != nil {
			t.Fatal(err)
		}
		return folder
	}

	t.Run("the matched folder is now somebody else's", func(t *testing.T) {
		a := newAddEnv(t)
		byHand(t, a, "work", addedAddress, "second, old")
		var folder string
		got := held(t, a, func() { folder = byHand(t, a, "work", "third@example.com", "third") })
		if body := readBytes(t, filepath.Join(folder, ".credentials.json")); body != "third" {
			t.Errorf("another account's sign-in was replaced: %q", body)
		}
		if got.State != fleet.LoginApproved || got.AccountID == "work" {
			t.Errorf("outcome = %+v", got)
		}
	})
	t.Run("a folder now holds the address", func(t *testing.T) {
		a := newAddEnv(t)
		got := held(t, a, func() { byHand(t, a, "work", addedAddress, "by hand") })
		if got.State != fleet.LoginApproved || got.AccountID != "work" {
			t.Errorf("outcome = %+v", got)
		}
		if list := listAccounts(t, a.sandboxEnv); len(list) != 2 {
			t.Errorf("one address is now %d accounts", len(list))
		}
	})
	t.Run("the machine is now signed in to the address", func(t *testing.T) {
		a := newAddEnv(t)
		got := held(t, a, func() { signIn(t, a.state, addedAddress, "max") })
		if got.State != fleet.LoginFailed || !strings.Contains(got.Reason, "already signed in to") {
			t.Errorf("outcome = %+v", got)
		}
		a.wantNothingLeft(t)
	})
}

// What the service's session environment says never moves an add off its own
// folder, and a token or key in it is refused before anything is started.
func TestAccountAddAndTheSessionEnvironment(t *testing.T) {
	declare := func(t *testing.T, a *addEnv, name, value string) {
		t.Helper()
		file := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(file, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		WithSessionEnv([]SessionEnvEntry{{Name: name, FromFile: file}})(a.d)
	}
	t.Run("a configuration folder of its own", func(t *testing.T) {
		a := newAddEnv(t)
		other := t.TempDir()
		declare(t, a, configDirVar, other)
		if got := a.add(t, goodCode); got.State != fleet.LoginApproved {
			t.Errorf("outcome = %+v", got)
		}
		if left, _ := os.ReadDir(other); len(left) != 0 {
			t.Errorf("signed in to the declared folder: %v", left)
		}
	})
	for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		t.Run(name, func(t *testing.T) {
			a := newAddEnv(t)
			declare(t, a, name, "not-a-real-value")
			if _, err := a.d.StartAccountLogin(a.added); !isKind(err, fleet.ErrorConflict) {
				t.Fatalf("start: %v", err)
			}
			a.wantNothingLeft(t)
		})
	}
}

// A folder that cannot be read may hold this very address.
func TestAccountAddFailsBesideAnAccountItCannotRead(t *testing.T) {
	a := newAddEnv(t)
	broken := filepath.Join(a.d.accounts.Root(), "broken")
	mkdirs(t, filepath.Join(broken, ".claude.json"))
	got := a.add(t, goodCode)
	if got.State != fleet.LoginFailed || !strings.Contains(got.Reason, "account folder could not be read") {
		t.Errorf("outcome = %+v", got)
	}
	if accounts, staged := a.folders(t); len(accounts) != 1 || len(staged) != 0 {
		t.Errorf("folders = %v, staged %v", accounts, staged)
	}
}

// A filesystem error names paths; the log keeps only its cause.
func TestAccountAddLogsNoPath(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("a folder cannot be made unwritable here")
	}
	a := newAddEnv(t)
	root := a.d.accounts.Root()
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(previous)
	defer func() { _ = os.Chmod(root, 0o700) }()
	a.cli.proofHold, a.cli.proving = make(chan struct{}), make(chan struct{})
	start := a.start(t)
	if _, err := a.d.SubmitAccountLoginCode(start.ID, []byte(goodCode)); err != nil {
		t.Fatal(err)
	}
	<-a.cli.proving
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	close(a.cli.proofHold)
	got := a.wait(t, start.ID)
	log.SetOutput(previous)
	if got.State != fleet.LoginFailed || !strings.Contains(got.Reason, "could not be put in place") {
		t.Fatalf("outcome = %+v", got)
	}
	if line := logged.String(); !strings.Contains(line, "could not be put in place: permission denied") ||
		strings.Contains(line, root) {
		t.Errorf("log = %q", line)
	}
}

// The same address again renews the account in place: one account, the same id,
// default mark and sessions, and only its sign-in file is new.
func TestAccountAddSameAddressRenewsInPlace(t *testing.T) {
	a := newAddEnv(t)
	work := filepath.Join(a.d.accounts.Root(), "work")
	mkdirs(t, work)
	signIn(t, filepath.Join(work, ".claude.json"), addedAddress, "max")
	if err := os.WriteFile(filepath.Join(work, ".credentials.json"), []byte(`{"sign-in":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.d.SetDefaultAccount(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	startOn(t, a.sandboxEnv, "bound", map[string]string{configDirVar: work})
	state := readBytes(t, filepath.Join(work, ".claude.json"))

	a.cli.address = "Second@Example.com"
	got := a.add(t, goodCode)
	if got.State != fleet.LoginApproved || got.AccountID != "work" {
		t.Fatalf("outcome = %+v", got)
	}
	list, err := a.d.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[1].ID != "work" || !list[1].Default || *list[1].Sessions != 1 {
		t.Fatalf("list = %+v", list)
	}
	if body := readBytes(t, filepath.Join(work, ".credentials.json")); body == `{"sign-in":"old"}` {
		t.Error("the sign-in was not replaced")
	}
	if readBytes(t, filepath.Join(work, ".claude.json")) != state {
		t.Error("the account's state file was touched")
	}
	if _, staged := a.folders(t); len(staged) != 0 {
		t.Errorf("staging left: %v", staged)
	}
	if want := credentialIdentity(map[string]string{configDirVar: work}); len(a.digests()) != 1 || a.digests()[0] != want {
		t.Errorf("added = %v, want one %s", a.digests(), want)
	}
}

// A restart forgets the attempt; the sweep removes its session and folder, and
// leaves a live attempt alone.
func TestAccountAddLeftoversAreSweptAfterARestart(t *testing.T) {
	a := newAddEnv(t)
	left := a.d.accounts.Staging("0123456789abcdef")
	if err := a.d.accounts.Stage(left); err != nil {
		t.Fatal(err)
	}
	signIn(t, filepath.Join(left, ".claude.json"), addedAddress, "max")
	a.cli.sessions[reservedSignInPrefix+"gone"] = &scratch{folder: left}
	// Never listed, and not a folder a session may be started on.
	if list := listAccounts(t, a.sandboxEnv); len(list) != 1 {
		t.Fatalf("a staging folder is listed: %+v", list)
	}
	if _, err := createOn(a.sandboxEnv, "k-left", "left", left, nil); !isKind(err, fleet.ErrorInvalid) {
		t.Errorf("a create on a staging folder: %v", err)
	}

	a.d.SweepAccountLogins()
	if _, staged := a.folders(t); len(staged) != 0 {
		t.Errorf("staging left: %v", staged)
	}
	if live := a.cli.live(); len(live) != 0 {
		t.Errorf("sessions left: %v", live)
	}

	start := a.start(t)
	a.d.SweepAccountLogins()
	if _, staged := a.folders(t); len(staged) != 1 {
		t.Errorf("the sweep took a live attempt's folder: %v", staged)
	}
	if _, err := a.d.SubmitAccountLoginCode(start.ID, []byte(goodCode)); err != nil {
		t.Fatal(err)
	}
	if got := a.wait(t, start.ID); got.State != fleet.LoginApproved {
		t.Errorf("outcome = %+v", got)
	}
}

// On macOS the sign-in is kept out of the system's keychain by where it runs:
// only a server in the Background context, whatever the override says.
func TestAccountAddRefusesAServerOutsideBackground(t *testing.T) {
	cases := []struct {
		name      string
		up        bool
		server    string
		service   string
		override  bool
		kind      fleet.ErrorKind
		retryable bool
	}{
		{name: "a desktop server", up: true, server: "Aqua", service: "Background", kind: fleet.ErrorUnsupported},
		{name: "a desktop server, override on", up: true, server: "Aqua", service: "Aqua", override: true, kind: fleet.ErrorUnsupported},
		{name: "no server, desktop service, override on", service: "Aqua", override: true, kind: fleet.ErrorUnsupported},
		{name: "a context that cannot be read", up: false, service: "", override: true, kind: fleet.ErrorUnreachable, retryable: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := &ctxMux{fakeMux: twoSessions(), serverUp: c.up, serverCtx: c.server, serverPID: "41"}
			base := t.TempDir()
			st, err := state.Open(base)
			if err != nil {
				t.Fatal(err)
			}
			// The clock steps, so a guard that let this through would fail on an
			// address that never comes instead of waiting for one.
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
				WithAccountFolders(AccountFolderOptions{}), WithAllowDesktopServer(c.override))
			_, err = d.StartAccountLogin(func(string) {})
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != c.kind || fe.Retryable != c.retryable {
				t.Fatalf("start = %v, want %s", err, c.kind)
			}
			if c.kind == fleet.ErrorUnsupported && fe.Reason != fleet.ReasonUnsafeServerContext {
				t.Errorf("reason = %q", fe.Reason)
			}
			if m.newSessions != 0 {
				t.Errorf("a refused add started %d session(s)", m.newSessions)
			}
			if staged, _ := d.accounts.Staged(); len(staged) != 0 {
				t.Errorf("a refused add made %v", staged)
			}
		})
	}
}
