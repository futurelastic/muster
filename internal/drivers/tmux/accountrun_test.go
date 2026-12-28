package tmux

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #985: the environment a program started outside the service runs with.
// The driver that records the accounts is real; what reads them has only the
// state directory.

// runEnv is bindEnv with both account folders prepared, as an add through the
// service leaves them.
func runEnv(t *testing.T) (e *sandboxEnv, work, other string) {
	t.Helper()
	e, work, other = bindEnv(t)
	for _, folder := range []string{work, other} {
		if _, err := e.d.accounts.Prepare(folder); err != nil {
			t.Fatal(err)
		}
	}
	return e, work, other
}

// inherited is a caller's environment that asks for another credential in every
// way it can, one of them twice.
func inherited(e *sandboxEnv) []string {
	return []string{
		"HOME=" + e.home,
		"ANTHROPIC_API_KEY=planted-key",
		"ANTHROPIC_AUTH_TOKEN=planted-token",
		"KEPT=a=b",
		"CLAUDE_CODE_OAUTH_TOKEN=planted-oauth",
		"CLAUDE_CONFIG_DIR=/planted/folder",
		"ANTHROPIC_API_KEY=planted-again",
		"CLAUDE_CONFIG_DIR_NOT_IT=kept",
	}
}

func runOn(t *testing.T, e *sandboxEnv, environ []string) []string {
	t.Helper()
	got, err := DefaultAccountEnviron(e.d.store.Dir(), environ)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func wantEnviron(t *testing.T, got []string, configDir string, e *sandboxEnv) {
	t.Helper()
	want := []string{"HOME=" + e.home, "KEPT=a=b", "CLAUDE_CONFIG_DIR_NOT_IT=kept"}
	if configDir != "" {
		want = append(want, configDirVar+"="+configDir)
	}
	if !slices.Equal(got, want) {
		t.Errorf("environment = %q, want %q", got, want)
	}
}

func TestAccountRunFollowsAChangedDefault(t *testing.T) {
	e, work, other := runEnv(t)
	for _, step := range []struct{ id, folder string }{
		{"work", work}, {"other", other}, {primaryAccountID, ""}, {"work", work},
	} {
		if _, err := e.d.SetDefaultAccount(context.Background(), step.id); err != nil {
			t.Fatal(err)
		}
		wantEnviron(t, runOn(t, e, inherited(e)), step.folder, e)
	}
}

func TestAccountRunWithNoDefaultUsesTheMachinesOwnSignIn(t *testing.T) {
	e, _, _ := runEnv(t)
	wantEnviron(t, runOn(t, e, inherited(e)), "", e)

	// A runtime with another home folder would not find the default folder by
	// itself, so it is told.
	got := runOn(t, e, []string{"HOME=" + e.cwd, "CLAUDE_CONFIG_DIR=/planted/folder"})
	if want := []string{"HOME=" + e.cwd, configDirVar + "=" + e.cfg}; !slices.Equal(got, want) {
		t.Errorf("environment = %q, want %q", got, want)
	}
}

// The default folder can be anywhere the service's record root puts it, which a
// reader outside the service learns from the state directory alone.
func TestAccountRunSetsAMovedDefaultFolder(t *testing.T) {
	e, _, _ := runEnv(t)
	moved := filepath.Join(e.home, "moved")
	mkdirs(t, filepath.Join(moved, agentProjectsDir))
	New("testbox", WithState(e.d.store), WithRecordRoot(filepath.Join(moved, agentProjectsDir)),
		WithAccountFolders(AccountFolderOptions{}))
	wantEnviron(t, runOn(t, e, inherited(e)), moved, e)
}

func TestAccountRunRefusesAGoneDefault(t *testing.T) {
	for name, gone := range map[string]func(t *testing.T, e *sandboxEnv, work string){
		"the folder was removed": func(t *testing.T, e *sandboxEnv, work string) {
			if err := os.RemoveAll(work); err != nil {
				t.Fatal(err)
			}
		},
		"a person chose none": func(t *testing.T, e *sandboxEnv, _ string) {
			if err := e.d.saveAccounts(accountsState{NoDefault: true}); err != nil {
				t.Fatal(err)
			}
		},
		"the machine's own sign-in was removed": func(t *testing.T, e *sandboxEnv, _ string) {
			if err := os.Remove(filepath.Join(e.cfg, ".credentials.json")); err != nil {
				t.Fatal(err)
			}
			if err := e.d.saveAccounts(accountsState{Default: primaryAccountID, OwnRemoved: true}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, work, _ := runEnv(t)
			if _, err := e.d.SetDefaultAccount(context.Background(), "work"); err != nil {
				t.Fatal(err)
			}
			gone(t, e, work)
			got, err := DefaultAccountEnviron(e.d.store.Dir(), inherited(e))
			if err == nil || got != nil {
				t.Fatalf("got %q, %v; want a refusal", got, err)
			}
			noSecrets(t, e, err)
		})
	}
}

// noSecrets fails when the refusal names a variable's value, an account, a folder
// or an address.
func noSecrets(t *testing.T, e *sandboxEnv, err error) {
	t.Helper()
	// "work" and "other" are the account ids of this fixture.
	for _, secret := range []string{"planted", "work", "other", "bare", "@", e.home, e.d.store.Dir()} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the refusal %q holds %q", err, secret)
		}
	}
}

func TestAccountRunUsesADefaultAtItsLimit(t *testing.T) {
	e, work, _ := runEnv(t)
	if _, err := e.d.SetDefaultAccount(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	reset := fleet.Timestamp(e.now.Add(3 * 3600e9))
	cred := credentialIdentity(map[string]string{configDirVar: work})
	e.d.mu.Lock()
	e.d.accountLocked(cred).block = &fleet.QuotaBlock{Since: e.now, ResetsAt: &reset}
	e.d.mu.Unlock()
	if a := listAccounts(t, e)["work"]; a.State != fleet.AccountLimited {
		t.Fatalf("fixture: %+v is not at its limit", a)
	}
	wantEnviron(t, runOn(t, e, inherited(e)), work, e)
}

// What the run takes out is what a bound session is denied: the same names, and
// the same configuration folder for the machine's own sign-in.
func TestAccountRunDeniesWhatABoundSessionIsDenied(t *testing.T) {
	e, work, _ := runEnv(t)
	for _, b := range []accountBinding{{id: primaryAccountID}, {id: "work", folder: work}} {
		if _, err := e.d.SetDefaultAccount(context.Background(), b.id); err != nil {
			t.Fatal(err)
		}
		var denied []string
		argv := e.d.accountCommand(b)
		for i, a := range argv {
			if a == "-u" {
				denied = append(denied, argv[i+1])
			}
		}
		if len(denied) == 0 {
			t.Fatalf("fixture: %v denies nothing", argv)
		}
		var environ []string
		for _, name := range denied {
			environ = append(environ, name+"=planted")
		}
		for _, entry := range runOn(t, e, append(environ, "HOME="+os.Getenv("HOME"))) {
			if strings.Contains(entry, "planted") {
				t.Errorf("%s: %q is denied a bound session and was passed on", b.id, entry)
			}
		}
	}
}

func TestAccountRunRefusesWhatItCannotRead(t *testing.T) {
	refused := func(t *testing.T, e *sandboxEnv, dir, want string) {
		t.Helper()
		got, err := DefaultAccountEnviron(dir, inherited(e))
		if err == nil || got != nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %q, %v; want a refusal saying %q", got, err, want)
		}
		noSecrets(t, e, err)
	}
	write := func(t *testing.T, e *sandboxEnv, document, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(e.d.store.Dir(), document+".json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("a state directory that is not there is not made", func(t *testing.T) {
		e, _, _ := runEnv(t)
		dir := filepath.Join(e.home, "absent")
		refused(t, e, dir, "no muster service")
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("the directory was made: %v", err)
		}
	})
	t.Run("a service that keeps no accounts", func(t *testing.T) {
		e, _, _ := runEnv(t)
		New("testbox", WithState(e.d.store), WithAccountFolders(AccountFolderOptions{}))
		refused(t, e, e.d.store.Dir(), "no muster service")
	})
	for _, document := range []string{accountsDocument, accountLayoutDocument} {
		t.Run("a corrupt "+document, func(t *testing.T) {
			e, _, _ := runEnv(t)
			write(t, e, document, "{")
			refused(t, e, e.d.store.Dir(), "could not be read")
		})
	}
	t.Run("a folder no session was prepared on", func(t *testing.T) {
		e, work, _ := runEnv(t)
		bare := filepath.Join(filepath.Dir(work), "bare")
		mkdirs(t, bare)
		write(t, e, accountsDocument, `{"default":"bare"}`)
		refused(t, e, e.d.store.Dir(), "not ready")
		if entries, err := os.ReadDir(bare); err != nil || len(entries) != 0 {
			t.Errorf("the folder was written: %v, %v", entries, err)
		}
	})
}

// tree is every entry under dir, with what it holds.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		line := fmt.Sprintf("%s %s %d", path, info.Mode(), info.ModTime().UnixNano())
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			to, err := os.Readlink(path)
			if err != nil {
				return err
			}
			line += " -> " + to
		case info.Mode().IsRegular():
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			line += fmt.Sprintf(" %x", sha256.Sum256(raw))
		}
		out = append(out, line)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAccountRunWritesNothing(t *testing.T) {
	e, work, _ := runEnv(t)
	for _, st := range []accountsState{
		// The record says the machine's own sign-in was removed, and it is back:
		// the service would rewrite the record at its next look, a run must not.
		{Default: primaryAccountID, OwnRemoved: true},
		{Default: "work"},
	} {
		if err := e.d.saveAccounts(st); err != nil {
			t.Fatal(err)
		}
		// The state directory holds the account folders too.
		dirs := []string{e.d.store.Dir(), work, e.cfg}
		var before [][]string
		for _, dir := range dirs {
			before = append(before, tree(t, dir))
		}
		runOn(t, e, inherited(e))
		for i, dir := range dirs {
			if got := tree(t, dir); !slices.Equal(got, before[i]) {
				t.Errorf("%+v: %s changed:\n%q\n%q", st, dir, before[i], got)
			}
		}
	}
}
