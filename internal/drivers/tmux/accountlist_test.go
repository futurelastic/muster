package tmux

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #792: the account list and the default. The multiplexer is a fake; the
// folders, state files and state store are real.

const primaryAddress = "primary@example.com"

// accountListEnv is a driver with the machine's own sign-in and the two account
// folders "other" (signed in) and "work" (made, nobody signed in).
func accountListEnv(t *testing.T) (e *sandboxEnv, work, other string) {
	t.Helper()
	e, work = newAccountEnv(t)
	other = filepath.Join(filepath.Dir(work), "other")
	mkdirs(t, work, other)
	state := filepath.Join(e.home, ".claude.json")
	e.d.credentialPath = state
	e.d.signInInFile = false
	signIn(t, state, primaryAddress, "max")
	signIn(t, filepath.Join(other, ".claude.json"), "other@example.com", "pro")
	e.f.sessions = nil
	return e, work, other
}

func signIn(t *testing.T, stateFile, address, plan string) {
	t.Helper()
	body := `{"oauthAccount":{"emailAddress":"` + address + `","subscriptionType":"` + plan + `"}}`
	if err := os.WriteFile(stateFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func listAccounts(t *testing.T, e *sandboxEnv) map[string]fleet.RuntimeAccount {
	t.Helper()
	list, err := e.d.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]fleet.RuntimeAccount{}
	defaults := 0
	for _, a := range list {
		out[a.ID] = a
		if a.Default {
			defaults++
		}
	}
	if defaults != 1 || len(out) != len(list) || list[0].ID != primaryAccountID {
		t.Fatalf("want one default, unique ids and the machine's own sign-in first: %+v", list)
	}
	return out
}

// startOn creates a session through the driver and puts it in the fake listing
// with the session options Create set on it.
func startOn(t *testing.T, e *sandboxEnv, name string, env map[string]string) {
	t.Helper()
	before := len(e.f.calls)
	if _, err := e.d.Create(context.Background(), testCaller, "key-"+name, fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: name, Env: env,
	}); err != nil {
		t.Fatal(err)
	}
	s := fakeSession{name: name, paneID: "%" + name, cwd: e.cwd, pid: 4000, created: 1785760000}
	for _, c := range e.f.calls[before:] {
		if len(c) != 5 || c[0] != "set-option" {
			continue
		}
		switch c[3] {
		case managedSessionOption:
			s.managed = c[4] == "1"
		case credentialOption:
			s.credential = c[4]
		case accountOption:
			s.account = c[4]
		}
	}
	e.f.sessions = append(e.f.sessions, s)
}

func wantCounts(t *testing.T, got map[string]fleet.RuntimeAccount, want map[string]int) {
	t.Helper()
	for id, n := range want {
		if a := got[id]; a.Sessions == nil || *a.Sessions != n {
			t.Errorf("%s: sessions = %v, want %d", id, a.Sessions, n)
		}
	}
}

func TestAccountsListsEveryAccountWithItsStateAndSessions(t *testing.T) {
	e, work, other := accountListEnv(t)
	startOn(t, e, "on-primary", nil)
	startOn(t, e, "on-work-1", map[string]string{configDirVar: work})
	startOn(t, e, "on-work-2", map[string]string{configDirVar: work + "/"})
	startOn(t, e, "on-other", map[string]string{configDirVar: other})
	// A token and a folder: the session runs in the folder, so it counts there.
	startOn(t, e, "token-on-other", map[string]string{configDirVar: other, "CLAUDE_CODE_OAUTH_TOKEN": "t"})
	// A token alone is bound to the token.
	startOn(t, e, "token-only", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "t"})
	e.f.sessions = append(e.f.sessions,
		// Started before the account option existed: found by its credential.
		fakeSession{name: "older", paneID: "%older", managed: true,
			credential: credentialIdentity(map[string]string{configDirVar: other})},
		// Not this service's, and a pane whose process has exited.
		fakeSession{name: "foreign", paneID: "%foreign"},
		fakeSession{name: "gone", paneID: "%gone", managed: true, dead: true, account: "work"})

	got := listAccounts(t, e)
	if len(got) != 3 {
		t.Fatalf("accounts = %+v, want the machine's own and two folders", got)
	}
	wantCounts(t, got, map[string]int{primaryAccountID: 1, "work": 2, "other": 3})
	p, o, w := got[primaryAccountID], got["other"], got["work"]
	if !p.Default || p.State != fleet.AccountOK || p.Account == nil || p.Account.Email != primaryAddress {
		t.Errorf("primary = %+v", p)
	}
	if o.State != fleet.AccountOK || o.Account == nil || o.Account.Email != "other@example.com" ||
		o.Account.Plan == nil || *o.Account.Plan != "pro" || o.Provider != statusLineProvider || o.Reason != "" {
		t.Errorf("other = %+v", o)
	}
	if w.State != fleet.AccountSignInRequired || w.Account != nil || w.Reason == "" {
		t.Errorf("a folder nobody signed in to = %+v", w)
	}
}

func TestSetDefaultAccountChangesTheListAndTouchesNoSession(t *testing.T) {
	e, work, other := accountListEnv(t)
	startOn(t, e, "on-work", map[string]string{configDirVar: work})
	var logged bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(old) })

	before := len(e.f.calls)
	digest, err := e.d.SetDefaultAccount(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	if digest != credentialIdentity(map[string]string{configDirVar: other}) {
		t.Errorf("digest = %q", digest)
	}
	if n := len(e.f.calls); n != before {
		t.Errorf("setting the default called the multiplexer: %v", e.f.calls[before:])
	}
	got := listAccounts(t, e)
	if !got["other"].Default || got[primaryAccountID].Default {
		t.Errorf("default = %+v", got)
	}
	wantCounts(t, got, map[string]int{"work": 1, "other": 0})
	if strings.Contains(logged.String(), "@example.com") {
		t.Errorf("an address reached the log: %s", logged.String())
	}

	// The record outlives the driver, and an account that has gone is no default.
	restarted := New("testbox", WithState(e.d.store))
	held := []heldAccount{{id: primaryAccountID}, {id: "other"}}
	if id, err := restarted.defaultAccount(held); err != nil || id != "other" {
		t.Errorf("after a restart the default is %q, %v", id, err)
	}
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	// muster #795: nothing stands in for a default that has gone.
	list, err := e.d.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.Default {
			t.Errorf("with the default folder gone, %q is marked as the default", a.ID)
		}
	}

	for _, id := range []string{"nobody", "", "../work", "other"} {
		var fe *fleet.Error
		if _, err := e.d.SetDefaultAccount(context.Background(), id); !errors.As(err, &fe) || fe.Kind != fleet.ErrorNotFound {
			t.Errorf("SetDefaultAccount(%q) = %v, want not_found", id, err)
		}
	}
}

func TestAccountStateFollowsTheSignInAndTheQuotaBlock(t *testing.T) {
	e, work, other := accountListEnv(t)
	signIn(t, filepath.Join(work, ".claude.json"), "work@example.com", "pro")
	reset := fleet.Timestamp(e.now.Add(3 * 3600e9))
	block := func(folder string, q fleet.QuotaBlock) {
		cred := credentialIdentity(map[string]string{configDirVar: folder})
		e.d.mu.Lock()
		defer e.d.mu.Unlock()
		e.d.accountLocked(cred).block = &q
	}
	block(other, fleet.QuotaBlock{Since: e.now, ResetsAt: &reset})
	block(work, fleet.QuotaBlock{Since: e.now, Cause: fleet.QuotaCauseCredentialRefused})

	got := listAccounts(t, e)
	if a := got["other"]; a.State != fleet.AccountLimited || a.ResetsAt == nil || !a.ResetsAt.Equal(reset) {
		t.Errorf("limited account = %+v", a)
	}
	if a := got["work"]; a.State != fleet.AccountSignInRequired || a.ResetsAt != nil {
		t.Errorf("refused account = %+v", a)
	}
	if a := got[primaryAccountID]; a.State != fleet.AccountOK {
		t.Errorf("another account's block marked the machine's own: %+v", a)
	}

	// Where the sign-in is a file, its absence is a sign-out.
	e.d.signInInFile = true
	e.d.mu.Lock()
	e.d.quotas = nil
	e.d.mu.Unlock()
	got = listAccounts(t, e)
	if a := got["other"]; a.State != fleet.AccountSignInRequired || a.Account == nil {
		t.Errorf("no sign-in file = %+v, want sign-in-required with the address", a)
	}
	if err := os.WriteFile(filepath.Join(other, ".credentials.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := listAccounts(t, e)["other"]; a.State != fleet.AccountOK {
		t.Errorf("with its sign-in file = %+v", a)
	}

	// A state file that cannot be read says so, rather than signed out; a linked
	// one is not followed.
	if err := os.WriteFile(filepath.Join(other, ".claude.json"), []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := listAccounts(t, e)["other"]; a.State != fleet.AccountUnknown || a.Reason == "" {
		t.Errorf("damaged state file = %+v", a)
	}
	linked := filepath.Join(work, ".claude.json")
	if err := os.Remove(linked); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.home, ".claude.json"), linked); err != nil {
		t.Fatal(err)
	}
	if a := listAccounts(t, e)["work"]; a.State != fleet.AccountUnknown || a.Account != nil {
		t.Errorf("linked state file = %+v", a)
	}
}

func TestAccountsIsNotAnEmptyListWhenTheSessionsCannotBeListed(t *testing.T) {
	e, _, _ := accountListEnv(t)
	// The fake's failure message is not the multiplexer's "no server" one, which
	// would be a complete answer: no sessions.
	e.f.failList = true
	list, err := e.d.Accounts(context.Background())
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || list != nil {
		t.Fatalf("Accounts = %v, %v; want unreachable", list, err)
	}
}

// refusedFolder is the account folder "other" with one session standing on the
// sign-in-required screen and one beside it.
type refusedFolder struct {
	e                 *sandboxEnv
	inFile            bool
	machine, own, far string // the machine's state file, the folder's sign-in, the folder's state file
}

var folderSignInLayouts = map[string]bool{"sign-in file": true, "state file": false}

var folderSignedInAt = time.Unix(1785000000, 0)

func newRefusedFolder(t *testing.T, inFile bool) *refusedFolder {
	t.Helper()
	e, _, other := accountListEnv(t)
	e.d.signInInFile = inFile
	r := &refusedFolder{e: e, inFile: inFile, machine: filepath.Join(e.home, ".claude.json"),
		far: filepath.Join(other, ".claude.json")}
	r.own = r.far
	if inFile {
		r.own = filepath.Join(other, ".credentials.json")
		r.signInAgain(t, 0)
	}
	r.touch(t, r.own, 0)
	r.touch(t, r.machine, 0)

	env := map[string]string{configDirVar: other}
	startOn(t, e, "on-screen", env)
	startOn(t, e, "beside", env)
	e.f.setCapture("%on-screen", fixtureSignInRequired)
	if got := r.read(t, idleFixtureFor("beside")); got != fleet.AccountSignInRequired {
		t.Fatalf("refused account reads %s", got)
	}
	return r
}

func (r *refusedFolder) touch(t *testing.T, path string, after time.Duration) {
	t.Helper()
	at := folderSignedInAt.Add(after)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// signInAgain writes the folder's sign-in file, dated after.
func (r *refusedFolder) signInAgain(t *testing.T, after time.Duration) {
	t.Helper()
	if r.inFile {
		if err := os.WriteFile(r.own, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.touch(t, r.own, after)
}

// read lists the sessions with beside showing that screen, then gives the
// folder's state in the account list.
func (r *refusedFolder) read(t *testing.T, beside string) fleet.AccountState {
	t.Helper()
	r.e.f.setCapture("%beside", beside)
	if _, err := r.e.d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	return listAccounts(t, r.e)["other"].State
}

// A refused account folder stays refused when files that are not its sign-in
// change while a session on it is mid-turn.
func TestARefusedAccountFolderStaysRefusedWhenOtherFilesChange(t *testing.T) {
	for name, inFile := range folderSignInLayouts {
		t.Run(name, func(t *testing.T) {
			r := newRefusedFolder(t, inFile)
			r.touch(t, r.machine, time.Hour)
			if inFile {
				r.touch(t, r.far, time.Hour)
			}
			if got := r.read(t, workingFixture); got != fleet.AccountSignInRequired {
				t.Fatalf("still refused, but reads %s", got)
			}
			if !inFile {
				return
			}
			// Signing out is not signing in again.
			if err := os.Remove(r.own); err != nil {
				t.Fatal(err)
			}
			if got := r.read(t, workingFixture); got != fleet.AccountSignInRequired {
				t.Fatalf("signed out, but reads %s", got)
			}
		})
	}
}

// A new sign-in in the folder, and only there, ends the refusal once a session
// on it is served.
func TestARefusedAccountFolderClearsOnItsOwnSignIn(t *testing.T) {
	for name, inFile := range folderSignInLayouts {
		t.Run(name, func(t *testing.T) {
			r := newRefusedFolder(t, inFile)
			r.signInAgain(t, 2*time.Hour)
			if got := r.read(t, idleFixtureFor("beside")); got != fleet.AccountSignInRequired {
				t.Fatalf("a new sign-in with nothing served yet reads %s", got)
			}
			if got := r.read(t, workingFixture); got != fleet.AccountOK {
				t.Fatalf("signed in again and served, but reads %s", got)
			}
		})
	}
}

// A sign-in file newer than the state file, then removed, leaves an older time
// behind. That is no new sign-in (muster #794).
func TestARefusedAccountFolderStaysRefusedWhenItsSignInFileGoes(t *testing.T) {
	for name, inFile := range folderSignInLayouts {
		t.Run(name, func(t *testing.T) {
			e, _, other := accountListEnv(t)
			e.d.signInInFile = inFile
			r := &refusedFolder{e: e, inFile: inFile, machine: filepath.Join(e.home, ".claude.json"),
				far: filepath.Join(other, ".claude.json")}
			file := filepath.Join(other, ".credentials.json")
			if err := os.WriteFile(file, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			r.touch(t, r.far, 0)
			r.touch(t, r.machine, 0)
			r.touch(t, file, time.Hour)
			env := map[string]string{configDirVar: other}
			startOn(t, e, "on-screen", env)
			startOn(t, e, "beside", env)
			e.f.setCapture("%on-screen", fixtureSignInRequired)
			if got := r.read(t, idleFixtureFor("beside")); got != fleet.AccountSignInRequired {
				t.Fatalf("refused account reads %s", got)
			}
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if got := r.read(t, workingFixture); got != fleet.AccountSignInRequired {
				t.Errorf("its sign-in file removed, it reads %s", got)
			}
		})
	}
}

// Where one file says when the sign-in was made, a different time is a new one,
// also an earlier one: a restored file, or a clock that stepped back.
func TestARefusedSignInDatedEarlierStillEndsTheRefusal(t *testing.T) {
	t.Run("an account folder's sign-in file", func(t *testing.T) {
		r := newRefusedFolder(t, true)
		r.signInAgain(t, -time.Hour)
		if got := r.read(t, workingFixture); got != fleet.AccountOK {
			t.Errorf("signed in again and served, but reads %s", got)
		}
	})
	t.Run("the machine's own, read from its state file", func(t *testing.T) {
		e, _, other := accountListEnv(t)
		e.d.signInInFile = false
		r := &refusedFolder{e: e, machine: filepath.Join(e.home, ".claude.json"),
			far: filepath.Join(other, ".claude.json")}
		r.touch(t, r.machine, 0)
		startOn(t, e, "on-screen", nil)
		startOn(t, e, "beside", nil)
		e.f.setCapture("%on-screen", fixtureSignInRequired)
		r.read(t, idleFixtureFor("beside"))
		if got := listAccounts(t, e)[primaryAccountID].State; got != fleet.AccountSignInRequired {
			t.Fatalf("refused, but reads %s", got)
		}
		r.touch(t, r.machine, -time.Hour)
		r.read(t, workingFixture)
		if got := listAccounts(t, e)[primaryAccountID].State; got != fleet.AccountOK {
			t.Errorf("signed in again and served, but reads %s", got)
		}
	})
}

// An add that renews an account replaces only its sign-in file (muster #794),
// so that ends the refusal on both layouts, once a session is served.
func TestARefusedAccountFolderClearsOnARenewedSignInFile(t *testing.T) {
	for name, inFile := range folderSignInLayouts {
		t.Run(name, func(t *testing.T) {
			r := newRefusedFolder(t, inFile)
			renewed := filepath.Join(filepath.Dir(r.far), ".credentials.json")
			if err := os.WriteFile(renewed, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			r.touch(t, renewed, 2*time.Hour)
			if got := r.read(t, workingFixture); got != fleet.AccountOK {
				t.Fatalf("renewed and served, but reads %s", got)
			}
		})
	}
}

// A folder refused while it held no sign-in file clears when one appears.
func TestAFolderRefusedWhileSignedOutClearsOnSigningIn(t *testing.T) {
	e, _, other := accountListEnv(t)
	e.d.signInInFile = true
	r := &refusedFolder{e: e, inFile: true, own: filepath.Join(other, ".credentials.json")}
	env := map[string]string{configDirVar: other}
	startOn(t, e, "on-screen", env)
	startOn(t, e, "beside", env)
	e.f.setCapture("%on-screen", fixtureSignInRequired)
	r.read(t, idleFixtureFor("beside"))
	r.signInAgain(t, time.Hour)
	if got := r.read(t, workingFixture); got != fleet.AccountOK {
		t.Fatalf("signed in and served, but reads %s", got)
	}
}

// With no account named, the machine's own sign-in is not known to be signed out.
func TestTheMachinesOwnSignInWithNoAccountNamedIsUnknown(t *testing.T) {
	e, _, _ := accountListEnv(t)
	state := filepath.Join(e.home, ".claude.json")
	want := func(what string, s fleet.AccountState) {
		t.Helper()
		if a := listAccounts(t, e)[primaryAccountID]; a.State != s || a.Account != nil || a.Reason == "" {
			t.Errorf("%s = %+v, want %s with a reason and no address", what, a, s)
		}
	}
	if err := os.WriteFile(state, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	want("no identity", fleet.AccountUnknown)
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	want("no state file", fleet.AccountUnknown)
	e.d.mu.Lock()
	e.d.accountLocked(credentialDefault).block = &fleet.QuotaBlock{Since: e.now, Cause: fleet.QuotaCauseCredentialRefused}
	e.d.mu.Unlock()
	want("refused", fleet.AccountSignInRequired)
}

// sessionGenerationsOf lists the sessions and gives the generation each one
// reports.
func sessionGenerationsOf(t *testing.T, e *sandboxEnv) map[string]*fleet.Timestamp {
	t.Helper()
	col, err := e.d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*fleet.Timestamp{}
	for _, s := range col.Items() {
		out[s.ID] = s.State.CredentialGeneration
	}
	return out
}

func wantGeneration(t *testing.T, who string, got *fleet.Timestamp, want time.Time) {
	t.Helper()
	switch {
	case want.IsZero() && got != nil:
		t.Errorf("%s: credentialGeneration = %v, want absent", who, got)
	case !want.IsZero() && (got == nil || !got.Equal(want)):
		t.Errorf("%s: credentialGeneration = %v, want %v", who, got, want)
	}
}

// muster #833: a session on an account folder reports when its own folder was
// signed in, and a session on the machine's own sign-in reports the machine's.
func TestASessionOnAnAccountFolderReportsItsOwnSignInGeneration(t *testing.T) {
	for name, inFile := range folderSignInLayouts {
		t.Run(name, func(t *testing.T) {
			e, work, other := accountListEnv(t)
			e.d.signInInFile = inFile
			machine := filepath.Join(e.home, ".claude.json")
			own := filepath.Join(other, ".claude.json")
			if inFile {
				// Both sign-ins are then kept in a file of their own (#853).
				machine = filepath.Join(e.d.accounts.ConfigDir(), ".credentials.json")
				own = filepath.Join(other, ".credentials.json")
				if err := os.WriteFile(own, []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			touch := func(path string, at time.Time) {
				t.Helper()
				if err := os.Chtimes(path, at, at); err != nil {
					t.Fatal(err)
				}
			}
			machineAt, ownAt := time.Unix(1785100000, 0), time.Unix(1785200000, 0)
			touch(machine, machineAt)
			touch(own, ownAt)

			startOn(t, e, "on-primary", nil)
			startOn(t, e, "on-other", map[string]string{configDirVar: other})
			startOn(t, e, "token-on-other", map[string]string{configDirVar: other, "CLAUDE_CODE_OAUTH_TOKEN": "t"})
			startOn(t, e, "token-only", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "t"})
			startOn(t, e, "on-work", map[string]string{configDirVar: work})
			e.f.sessions = append(e.f.sessions,
				// Started before the account option existed: found by its credential.
				fakeSession{name: "older", paneID: "%older", managed: true,
					credential: credentialIdentity(map[string]string{configDirVar: other})},
				// On a folder this machine no longer holds.
				fakeSession{name: "removed", paneID: "%removed", managed: true, account: "removed"})

			// Leave work with no sign-in file and no state file (Create wrote
			// one): nobody can tell when it was signed in.
			if err := os.Remove(filepath.Join(work, ".claude.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			check := func(machineAt, ownAt time.Time) {
				t.Helper()
				got := sessionGenerationsOf(t, e)
				for _, id := range []string{"on-primary", "token-only"} {
					wantGeneration(t, id, got[id], machineAt)
				}
				for _, id := range []string{"on-other", "token-on-other", "older"} {
					wantGeneration(t, id, got[id], ownAt)
					st, err := e.d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: id})
					if err != nil {
						t.Fatal(err)
					}
					wantGeneration(t, "State "+id, st.CredentialGeneration, ownAt)
				}
				wantGeneration(t, "on-work", got["on-work"], time.Time{})
				wantGeneration(t, "removed", got["removed"], time.Time{})
			}
			check(machineAt, ownAt)

			// A new sign-in to the machine's own account is not one of the folder's.
			machineAt = machineAt.Add(48 * time.Hour)
			touch(machine, machineAt)
			check(machineAt, ownAt)

			// A new sign-in in the folder is seen.
			ownAt = ownAt.Add(96 * time.Hour)
			touch(own, ownAt)
			check(machineAt, ownAt)

			// The feature switched off is off for every session.
			e.d.credentialPath = ""
			for id, g := range sessionGenerationsOf(t, e) {
				wantGeneration(t, "switched off "+id, g, time.Time{})
			}
		})
	}
}

// muster #833: folders that cannot be read are "cannot tell", never the
// machine's own generation.
func TestAFolderSessionReportsNoGenerationWhenTheFoldersCannotBeRead(t *testing.T) {
	e, _, other := accountListEnv(t)
	machineAt := time.Unix(1785100000, 0)
	machine := filepath.Join(e.home, ".claude.json")
	if err := os.Chtimes(machine, machineAt, machineAt); err != nil {
		t.Fatal(err)
	}
	startOn(t, e, "on-primary", nil)
	startOn(t, e, "on-other", map[string]string{configDirVar: other})
	root := filepath.Dir(other)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := sessionGenerationsOf(t, e)
	wantGeneration(t, "on-primary", got["on-primary"], machineAt)
	wantGeneration(t, "on-other", got["on-other"], time.Time{})
}
