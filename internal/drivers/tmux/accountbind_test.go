package tmux

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #795: a create binds a session to one account, and nothing else reaches
// it. The multiplexer is a fake; the folders, state files and state store are
// real, and the two-account test runs the real start command in a real shell.

const workAddress = "work@example.com"

// bindEnv is accountListEnv with "work" signed in too, so there are two account
// folders beside the machine's own sign-in.
func bindEnv(t *testing.T) (e *sandboxEnv, work, other string) {
	t.Helper()
	e, work, other = accountListEnv(t)
	signIn(t, filepath.Join(work, ".claude.json"), workAddress, "max")
	return e, work, other
}

func createSpec(e *sandboxEnv, name, account string) fleet.SessionSpec {
	return fleet.SessionSpec{Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: name, Account: account}
}

// bind creates a session and puts it in the fake listing with the options Create
// set on it. It answers the session and the multiplexer's new-session call.
func bind(t *testing.T, e *sandboxEnv, spec fleet.SessionSpec) (fleet.Session, []string) {
	t.Helper()
	before := len(e.f.calls)
	sess, err := e.d.Create(context.Background(), testCaller, "key-"+spec.Name, spec)
	if err != nil {
		t.Fatalf("create %s: %v", spec.Name, err)
	}
	listed := fakeSession{name: spec.Name, paneID: "%" + spec.Name, cwd: e.cwd, pid: 4000, created: 1785760000}
	var started []string
	for _, c := range e.f.calls[before:] {
		if i := slices.Index(c, "new-session"); i >= 0 {
			started = c[i:]
		}
		if len(c) != 5 || c[0] != "set-option" {
			continue
		}
		switch c[3] {
		case managedSessionOption:
			listed.managed = c[4] == "1"
		case credentialOption:
			listed.credential = c[4]
		case accountOption:
			listed.account = c[4]
		}
	}
	if started == nil {
		t.Fatalf("create %s started nothing: %v", spec.Name, e.f.calls[before:])
	}
	e.f.sessions = append(e.f.sessions, listed)
	return sess, started
}

func listedAccount(t *testing.T, e *sandboxEnv, name string) string {
	t.Helper()
	s, err := listedSession(e, name)
	if err != nil {
		t.Fatal(err)
	}
	return s.Account
}

func listedSession(e *sandboxEnv, name string) (fleet.Session, error) {
	col, err := e.d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		return fleet.Session{}, err
	}
	for _, s := range col.Items() {
		if s.ID == name {
			return s, nil
		}
	}
	return fleet.Session{}, errors.New("not listed: " + name)
}

func wantRefusal(t *testing.T, err error, kind fleet.ErrorKind, reason string) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != kind || fe.Reason != reason {
		t.Errorf("err = %v, want %s with reason %q", err, kind, reason)
	}
}

// standInAgent answers on the account a real agent CLI would: a token in its
// environment if there is one, else the address signed in to its configuration
// folder. It waits until the other session's stand-in is running too.
const standInAgent = `#!/bin/sh
: > "$STAND_IN_DIR/$STAND_IN_ME"
i=0
while [ ! -e "$STAND_IN_DIR/$STAND_IN_PEER" ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done
[ -e "$STAND_IN_DIR/$STAND_IN_PEER" ] || { echo alone; exit 1; }
if [ -n "$ANTHROPIC_API_KEY$ANTHROPIC_AUTH_TOKEN$CLAUDE_CODE_OAUTH_TOKEN" ]; then
  echo token
else
  sed -n 's/.*"emailAddress":"\([^"]*\)".*/\1/p' "${CLAUDE_CONFIG_DIR:-$HOME}/.claude.json"
fi
`

// keepStagedEnv moves a start command's staged environment to a file of its own:
// the shared fixture's nonce is fixed, so the next create would overwrite it.
func keepStagedEnv(t *testing.T, started []string) {
	t.Helper()
	i := slices.IndexFunc(started, func(a string) bool { return strings.HasPrefix(filepath.Base(a), stagedEnvPrefix) })
	if i < 0 {
		t.Fatalf("no staged environment in the start command: %q", started)
	}
	kept := filepath.Join(t.TempDir(), "env")
	writeFile(t, kept, readFile(t, started[i]))
	started[i] = kept
}

// runStarted runs a new-session call's command as the pane would, in a real
// login shell whose startup file and inherited environment both hand out a token
// of their own, with a stand-in in the agent's place. It answers what the
// stand-in printed.
func runStarted(t *testing.T, started []string, me, peer, meet string) (string, error) {
	t.Helper()
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".profile"), "export CLAUDE_CODE_OAUTH_TOKEN=from-the-startup-file\n")
	agent := filepath.Join(home, "agent")
	if err := os.WriteFile(agent, []byte(standInAgent), 0o700); err != nil {
		t.Fatal(err)
	}
	argv := slices.Clone(started[slices.Index(started, "--")+1:])
	i := slices.Index(argv, "claude")
	if i < 0 {
		t.Fatalf("no agent in the start command: %q", argv)
	}
	argv[0], argv[i] = shellForTest(t), agent
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "ANTHROPIC_API_KEY=from-the-service",
		"STAND_IN_DIR=" + meet, "STAND_IN_ME=" + me, "STAND_IN_PEER=" + peer}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func TestCreateOnTwoNamedAccountsEachAnswersOnItsOwn(t *testing.T) {
	e, _, _ := bindEnv(t)
	// A required token entry: it must not reach a bound session, nor refuse it.
	token := filepath.Join(t.TempDir(), "token")
	writeFile(t, token, "from-session-env\n")
	WithSessionEnv([]SessionEnvEntry{{Name: "CLAUDE_CODE_OAUTH_TOKEN", FromFile: token, Required: true}})(e.d)

	work, workStart := bind(t, e, createSpec(e, "on-work", "work"))
	keepStagedEnv(t, workStart)
	other, otherStart := bind(t, e, createSpec(e, "on-other", "other"))
	keepStagedEnv(t, otherStart)
	if work.Account != "work" || other.Account != "other" {
		t.Fatalf("accounts = %q, %q", work.Account, other.Account)
	}

	meet := t.TempDir()
	var wg sync.WaitGroup
	got := make([]string, 2)
	errs := make([]error, 2)
	wg.Add(2)
	for i, run := range []struct {
		started  []string
		me, peer string
	}{{workStart, "work", "other"}, {otherStart, "other", "work"}} {
		go func() {
			defer wg.Done()
			got[i], errs[i] = runStarted(t, run.started, run.me, run.peer, meet)
		}()
	}
	wg.Wait()
	for i, want := range []string{workAddress, "other@example.com"} {
		if errs[i] != nil || got[i] != want {
			t.Errorf("session %d answered on %q, %v; want %q", i, got[i], errs[i], want)
		}
	}
	if a, b := listedAccount(t, e, "on-work"), listedAccount(t, e, "on-other"); a != "work" || b != "other" {
		t.Errorf("listed accounts = %q, %q", a, b)
	}
}

// A default the operator chose binds as a named account does, the machine's own
// sign-in included.
func TestAChosenDefaultIsBoundAsANamedAccountIs(t *testing.T) {
	for _, id := range []string{"other", primaryAccountID} {
		t.Run(id, func(t *testing.T) {
			e, _, _ := bindEnv(t)
			elsewhere := t.TempDir()
			file := filepath.Join(t.TempDir(), "v")
			writeFile(t, file, elsewhere+"\n")
			WithSessionEnv([]SessionEnvEntry{
				{Name: "ANTHROPIC_AUTH_TOKEN", FromFile: file, Required: true},
				{Name: configDirVar, FromFile: file, Required: true},
			})(e.d)
			if _, err := e.d.SetDefaultAccount(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			sess, started := bind(t, e, createSpec(e, "s", ""))
			if sess.Account != id || listedAccount(t, e, "s") != id {
				t.Errorf("account = %q, listed %q; want %q", sess.Account, listedAccount(t, e, "s"), id)
			}
			for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
				if i := slices.Index(started, name); i < 1 || started[i-1] != "-u" {
					t.Errorf("%s is not taken out on the command line: %q", name, started)
				}
			}
			// The machine's own folder here is not the conventional one, so it is
			// set; an account folder travels in the staged environment.
			assigned := configDirVar + "=" + e.d.accounts.ConfigDir()
			if got := slices.Contains(started, assigned); got != (id == primaryAccountID) {
				t.Errorf("command line sets the machine's folder = %v: %q", got, started)
			}
		})
	}
}

func TestCreateWithNoAccountAndNoDefaultIsUnchanged(t *testing.T) {
	e, _, _ := bindEnv(t)
	sess, started := bind(t, e, createSpec(e, "s", ""))
	if sess.Account != "" || listedAccount(t, e, "s") != "" {
		t.Errorf("account = %q", sess.Account)
	}
	if slices.Contains(started, "-u") || slices.Contains(started, "env") {
		t.Errorf("the start command changed: %q", started)
	}
	for _, c := range e.f.calls {
		if len(c) == 5 && c[3] == accountOption {
			t.Errorf("an account was recorded: %q", c)
		}
	}
}

func TestCreateRefusesAnUnknownAccountAndMakesNoFolder(t *testing.T) {
	e, work, _ := bindEnv(t)
	for _, id := range []string{"nobody", "../work", "WORK"} {
		before := len(e.f.calls)
		_, err := e.d.Create(context.Background(), testCaller, "k-"+id, createSpec(e, "s", id))
		wantRefusal(t, err, fleet.ErrorInvalid, fleet.ReasonAccountUnknown)
		for _, c := range e.f.calls[before:] {
			if slices.Contains(c, "new-session") {
				t.Errorf("%q started a session: %q", id, c)
			}
		}
	}
	entries, err := os.ReadDir(filepath.Dir(work))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("account folders = %v, want the two that were there", entries)
	}
}

func TestCreateRefusesWhenTheDefaultAccountIsGone(t *testing.T) {
	e, _, other := bindEnv(t)
	if _, err := e.d.SetDefaultAccount(context.Background(), "other"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	before := len(e.f.calls)
	_, err := e.d.Create(context.Background(), testCaller, "k", createSpec(e, "s", ""))
	wantRefusal(t, err, fleet.ErrorConflict, fleet.ReasonDefaultAccountGone)
	for _, c := range e.f.calls[before:] {
		if slices.Contains(c, "new-session") {
			t.Errorf("started a session: %q", c)
		}
	}
	// Naming one still works, and so does a restart of a session that ran on none.
	if sess, _ := bind(t, e, createSpec(e, "named", "work")); sess.Account != "work" {
		t.Errorf("account = %q", sess.Account)
	}
	unbound := createSpec(e, "unbound", "")
	unbound.KeepUnboundAccount = true
	if sess, _ := bind(t, e, unbound); sess.Account != "" {
		t.Errorf("account = %q", sess.Account)
	}
}

// What a create hands its session to run on is the caller's own choice: it keeps
// the default off, and it contradicts a named account.
func TestACallersOwnCredentialAgainstTheAccount(t *testing.T) {
	e, work, other := bindEnv(t)
	if _, err := e.d.SetDefaultAccount(context.Background(), "other"); err != nil {
		t.Fatal(err)
	}
	for name, spec := range map[string]fleet.SessionSpec{
		"a token":       {Env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "t"}},
		"a folder":      {Env: map[string]string{configDirVar: work}},
		"a key helper":  {PermissionMode: "bypass", Settings: []byte(`{"apiKeyHelper":"/bin/true"}`)},
		"settings' env": {PermissionMode: "bypass", Settings: []byte(`{"env":{"ANTHROPIC_API_KEY":"k"}}`)},
	} {
		unnamed := createSpec(e, "s", "")
		unnamed.Env, unnamed.Settings, unnamed.PermissionMode = spec.Env, spec.Settings, spec.PermissionMode
		if b, err := e.d.bindAccount(unnamed); err != nil || b.id != "" {
			t.Errorf("%s, no account named: bound %q, %v; want none", name, b.id, err)
		}
		named := unnamed
		named.Account = "other"
		if err := e.d.CheckAccount(named); err == nil {
			t.Errorf("%s with account %q was accepted", name, named.Account)
		}
	}
	// Naming the account's own folder as well asks for one account, not two.
	same := createSpec(e, "s", "other")
	same.Env = map[string]string{configDirVar: other + "/"}
	if err := e.d.CheckAccount(same); err != nil {
		t.Errorf("the account's own folder was refused: %v", err)
	}
}

// A session handed a token beside its folder is not known to run on the account.
func TestAFolderWithATokenReportsNoAccount(t *testing.T) {
	e, work, _ := bindEnv(t)
	spec := createSpec(e, "s", "")
	spec.Env = map[string]string{configDirVar: work, "CLAUDE_CODE_OAUTH_TOKEN": "t"}
	if sess, _ := bind(t, e, spec); sess.Account != "" || listedAccount(t, e, "s") != "" {
		t.Errorf("account = %q, listed %q", sess.Account, listedAccount(t, e, "s"))
	}
	// A folder the create named alone is reported as a named account is.
	spec = createSpec(e, "f", "")
	spec.Env = map[string]string{configDirVar: work}
	if sess, _ := bind(t, e, spec); sess.Account != "work" || listedAccount(t, e, "f") != "work" {
		t.Errorf("account = %q, listed %q", sess.Account, listedAccount(t, e, "f"))
	}
}

// An account at its limit is used and not skipped: the session starts there and
// its state says until when.
func TestCreateOnALimitedAccountStartsThereAndSaysSo(t *testing.T) {
	e, work, _ := bindEnv(t)
	reset := fleet.Timestamp(e.now.Add(time.Hour))
	digest := credentialIdentity(map[string]string{configDirVar: work})
	e.d.mu.Lock()
	e.d.accountLocked(digest).block = &fleet.QuotaBlock{Since: e.now, ResetsAt: &reset}
	e.d.mu.Unlock()

	sess, _ := bind(t, e, createSpec(e, "s", "work"))
	if sess.Account != "work" {
		t.Fatalf("account = %q", sess.Account)
	}
	// The create's answer takes its state from this read (#774).
	st, err := e.d.State(context.Background(), testCaller, sess.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	if q := st.Quota; q == nil || q.ResetsAt == nil || !q.ResetsAt.Equal(reset) {
		t.Errorf("the create's own answer = quota %+v", q)
	}
	listed, err := listedSession(e, "s")
	if err != nil {
		t.Fatal(err)
	}
	q := listed.State.Quota
	if listed.Account != "work" || q == nil || q.ResetsAt == nil || !q.ResetsAt.Equal(reset) {
		t.Errorf("listed = account %q, quota %+v", listed.Account, q)
	}
}

func TestAReplayKeepsTheAccountAfterItIsGone(t *testing.T) {
	e, work, _ := bindEnv(t)
	spec := createSpec(e, "s", "work")
	first, _ := bind(t, e, spec)
	if err := os.RemoveAll(work); err != nil {
		t.Fatal(err)
	}
	again, err := e.d.Create(context.Background(), testCaller, "key-s", spec)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replayed || again.Account != "work" || again.AccountDigest != first.AccountDigest {
		t.Errorf("replay = %+v", again)
	}
}
