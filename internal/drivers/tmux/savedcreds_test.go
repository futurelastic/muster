package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #628: the saved token files.

const (
	declaredToken = "sk-ant-oat01-declared-aaaaaaaaaaaaaaaa"
	besideToken   = "sk-ant-oat01-beside-bbbbbbbbbbbbbbbbbbbb"
	besideKey     = "sk-ant-api03-beside-cccccccccccccccccccc"
)

// savedEnv is a folder holding an operator's declared token file and two other
// tokens beside it, with things beside them that are not tokens.
type savedEnv struct {
	dir                       string
	declared, sibling, apiKey string
	d                         *Driver
	answers                   []any
}

func newSavedEnv(t *testing.T, extra ...SessionEnvEntry) *savedEnv {
	t.Helper()
	dir := t.TempDir()
	e := &savedEnv{dir: dir, declared: filepath.Join(dir, "operator"), sibling: filepath.Join(dir, "spare"),
		apiKey: filepath.Join(dir, "key")}
	writeFile(t, e.declared, declaredToken+"\n")
	writeFile(t, e.sibling, besideToken+"\n")
	writeFile(t, e.apiKey, besideKey)
	writeFile(t, filepath.Join(dir, "notes.txt"), "the token is "+besideToken+"\n")
	writeFile(t, filepath.Join(dir, "short"), "sk-ant-oat01")
	writeFile(t, filepath.Join(dir, "large"), "sk-ant-oat01-"+strings.Repeat("x", savedFileMax))
	mkdirs(t, filepath.Join(dir, "deeper"))
	writeFile(t, filepath.Join(dir, "deeper", "token"), "sk-ant-oat01-deeper-dddddddddddddddddddd")
	entries := append([]SessionEnvEntry{{Name: "CLAUDE_CODE_OAUTH_TOKEN", FromFile: e.declared, Required: true}},
		extra...)
	e.d = New("testbox", withExec((&fakeMux{}).exec), WithSessionEnv(entries))
	return e
}

func (e *savedEnv) list(t *testing.T) fleet.SavedCredentials {
	t.Helper()
	out, err := e.d.SavedCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.answers = append(e.answers, out)
	return out
}

func (e *savedEnv) remove(t *testing.T, digest string, force bool) (fleet.SavedCredentialRemoval, error) {
	t.Helper()
	out, err := e.d.RemoveSavedCredential(context.Background(), digest, force)
	e.answers = append(e.answers, out)
	if err != nil {
		e.answers = append(e.answers, err.Error())
	}
	return out, err
}

// noValueOrPath fails when anything answered so far spells a token or a path.
func (e *savedEnv) noValueOrPath(t *testing.T) {
	t.Helper()
	raw, err := json.Marshal(e.answers)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{declaredToken, besideToken, besideKey, e.dir} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("an answer carries %q: %s", secret, raw)
		}
	}
}

func savedDigestOf(variable, token string) string {
	return credentialIdentity(map[string]string{variable: token})
}

func absent(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

func TestSavedCredentialsListAndRemove(t *testing.T) {
	e := newSavedEnv(t)
	list := e.list(t)
	if !list.Complete || len(list.Credentials) != 3 {
		t.Fatalf("list = %+v, want three complete", list)
	}
	byDigest := map[string]fleet.SavedCredential{}
	for _, c := range list.Credentials {
		byDigest[c.Digest] = c
	}
	declared := savedDigestOf("CLAUDE_CODE_OAUTH_TOKEN", declaredToken)
	spare := savedDigestOf("CLAUDE_CODE_OAUTH_TOKEN", besideToken)
	key := savedDigestOf("ANTHROPIC_API_KEY", besideKey)
	if c := byDigest[declared]; c.Kind != fleet.SavedLongLivedToken || c.Copies != 1 || c.ModifiedAt == nil ||
		len(c.ReferencedBy) != 1 || c.ReferencedBy[0] != (fleet.CredentialReference{Variable: "CLAUDE_CODE_OAUTH_TOKEN", Required: true}) {
		t.Errorf("declared = %+v", c)
	}
	if c := byDigest[spare]; c.Kind != fleet.SavedLongLivedToken || len(c.ReferencedBy) != 0 {
		t.Errorf("spare = %+v", c)
	}
	if c := byDigest[key]; c.Kind != fleet.SavedAPIKey {
		t.Errorf("key = %+v", c)
	}

	out, err := e.remove(t, spare, false)
	if err != nil || !out.Removed || out.CopiesRemoved != 1 || out.Revoked || !absent(e.sibling) {
		t.Fatalf("remove = %+v, %v", out, err)
	}
	if got := e.list(t); len(got.Credentials) != 2 {
		t.Fatalf("after the remove: %+v", got)
	}

	// The file sessionEnv points at is refused, then removed when forced.
	var fe *fleet.Error
	if _, err := e.remove(t, declared, false); !errors.As(err, &fe) || fe.Kind != fleet.ErrorConflict ||
		fe.Reason != fleet.ReasonCredentialReferenced || !strings.Contains(fe.Message, "CLAUDE_CODE_OAUTH_TOKEN (required)") {
		t.Fatalf("referenced remove = %v", err)
	}
	if absent(e.declared) {
		t.Fatal("a refused remove removed the file")
	}
	out, err = e.remove(t, declared, true)
	if err != nil || !out.Removed || len(out.ReferencedBy) != 1 || !absent(e.declared) || out.Reason == "" {
		t.Fatalf("forced remove = %+v, %v", out, err)
	}
	if _, err := e.remove(t, declared, true); !isKind(err, fleet.ErrorNotFound) {
		t.Fatalf("removing it again = %v, want not-found", err)
	}
	e.noValueOrPath(t)
}

// A token declared as another variable keeps the digest its sessions have.
func TestSavedCredentialDigestFollowsTheDeclaringVariable(t *testing.T) {
	e := newSavedEnv(t)
	e.d.sessionEnv = []SessionEnvEntry{{Name: "ANTHROPIC_AUTH_TOKEN", FromFile: e.declared}}
	want := savedDigestOf("ANTHROPIC_AUTH_TOKEN", declaredToken)
	for _, c := range e.list(t).Credentials {
		if c.Digest == want {
			return
		}
	}
	t.Errorf("no row has the session's digest %s", want)
}

func TestSavedCredentialCopiesAreAllRemoved(t *testing.T) {
	e := newSavedEnv(t)
	second := filepath.Join(e.dir, "spare-again")
	writeFile(t, second, besideToken)
	digest := savedDigestOf("CLAUDE_CODE_OAUTH_TOKEN", besideToken)
	for _, c := range e.list(t).Credentials {
		if c.Digest == digest && c.Copies != 2 {
			t.Errorf("copies = %d, want 2", c.Copies)
		}
	}
	out, err := e.remove(t, digest, false)
	if err != nil || out.CopiesRemoved != 2 || out.CopiesLeft != 0 || !absent(second) || !absent(e.sibling) {
		t.Fatalf("remove = %+v, %v", out, err)
	}
}

// An entry of another runtime, under any variable, still holds a file.
func TestSavedCredentialReferencedByAnotherRuntimeIsRefused(t *testing.T) {
	e := newSavedEnv(t)
	e.d.sessionEnv = append(e.d.sessionEnv, SessionEnvEntry{Name: "OTHER_TOKEN", FromFile: e.sibling,
		AppliesTo: SessionEnvScope{Runtimes: []string{"another"}}})
	_, err := e.remove(t, savedDigestOf("CLAUDE_CODE_OAUTH_TOKEN", besideToken), false)
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Reason != fleet.ReasonCredentialReferenced || absent(e.sibling) {
		t.Fatalf("remove = %v", err)
	}
}

func TestSavedCredentialBehindALinkIsRefusedEvenWithForce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need a privilege there")
	}
	e := newSavedEnv(t)
	away := filepath.Join(t.TempDir(), "kept")
	writeFile(t, away, "sk-ant-oat01-linked-eeeeeeeeeeeeeeeeeeee")
	link := filepath.Join(e.dir, "current")
	if err := os.Symlink(away, link); err != nil {
		t.Fatal(err)
	}
	e.d.sessionEnv = []SessionEnvEntry{{Name: "CLAUDE_CODE_OAUTH_TOKEN", FromFile: link}}
	digest := savedDigestOf("CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-linked-eeeeeeeeeeeeeeeeeeee")
	if _, err := e.remove(t, digest, true); !isKind(err, fleet.ErrorConflict) {
		t.Fatalf("remove through a link = %v, want a conflict", err)
	}
	if absent(link) || absent(away) {
		t.Error("something was removed")
	}
}

// A link nobody declared is not followed.
func TestSavedCredentialsSkipUndeclaredLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need a privilege there")
	}
	e := newSavedEnv(t)
	away := filepath.Join(t.TempDir(), "elsewhere")
	writeFile(t, away, "sk-ant-oat01-elsewhere-ffffffffffffffffff")
	if err := os.Symlink(away, filepath.Join(e.dir, "shortcut")); err != nil {
		t.Fatal(err)
	}
	if got := e.list(t); len(got.Credentials) != 3 {
		t.Errorf("list = %+v", got)
	}
}

func TestSavedCredentialChangedBeforeItsRemovalIsKept(t *testing.T) {
	e := newSavedEnv(t)
	if got := removeSavedFile(savedFile{path: e.sibling}, besideKey); got != savedKept || absent(e.sibling) {
		t.Errorf("a changed file: %v", got)
	}
	if got := removeSavedFile(savedFile{path: filepath.Join(e.dir, "absent")}, besideKey); got != savedGone {
		t.Errorf("an absent file: %v", got)
	}
}

// The account folders, the default folder's sign-in and the state directory are
// never looked at, whatever an entry points at.
func TestSavedCredentialsSkipListedAccountsAndTheServiceState(t *testing.T) {
	e, work, _ := accountListEnv(t)
	inAccount := filepath.Join(work, "token")
	writeFile(t, inAccount, besideToken)
	inState := filepath.Join(e.d.store.Dir(), "token")
	writeFile(t, inState, besideKey)
	cfg := e.d.accounts.ConfigDir()
	own := filepath.Join(cfg, ".credentials.json")
	writeFile(t, own, declaredToken)
	e.d.sessionEnv = []SessionEnvEntry{
		{Name: "CLAUDE_CODE_OAUTH_TOKEN", FromFile: inAccount},
		{Name: "ANTHROPIC_API_KEY", FromFile: inState},
		{Name: "ANTHROPIC_AUTH_TOKEN", FromFile: own},
	}
	got, err := e.d.SavedCredentials(context.Background())
	if err != nil || len(got.Credentials) != 0 {
		t.Fatalf("list = %+v, %v; want none", got, err)
	}
}

func TestSavedCredentialsOfATemplatedEntry(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "ana.token"), besideToken)
	writeFile(t, filepath.Join(dir, "bo.token"), "a value of no known shape at all")
	d := New("testbox", withExec((&fakeMux{}).exec), WithSessionEnv([]SessionEnvEntry{
		{Name: "CLAUDE_CODE_OAUTH_TOKEN", FromFile: filepath.Join(dir, "{agent}.token")}}))
	got, err := d.SavedCredentials(context.Background())
	if err != nil || len(got.Credentials) != 2 || !got.Complete {
		t.Fatalf("list = %+v, %v", got, err)
	}
	for _, c := range got.Credentials {
		if len(c.ReferencedBy) != 1 {
			t.Errorf("%+v is not held by the entry", c)
		}
	}
}

// A place that cannot be read whole is said, and a digest not found in it is not
// "not there".
func TestSavedCredentialsSayWhenTheyAreNotComplete(t *testing.T) {
	t.Run("a folder named by the agent", func(t *testing.T) {
		d := New("testbox", withExec((&fakeMux{}).exec), WithSessionEnv([]SessionEnvEntry{
			{Name: "CLAUDE_CODE_OAUTH_TOKEN", FromFile: filepath.Join(t.TempDir(), "{agent}", "token")}}))
		got, err := d.SavedCredentials(context.Background())
		if err != nil || got.Complete || got.Reason == "" {
			t.Fatalf("list = %+v, %v", got, err)
		}
		if _, err := d.RemoveSavedCredential(context.Background(), "c-000000000000", false); !isKind(err, fleet.ErrorUnreachable) {
			t.Errorf("remove = %v, want unreachable", err)
		}
	})
	t.Run("more names than are read", func(t *testing.T) {
		e := newSavedEnv(t)
		for i := range savedEntriesMax + 1 {
			writeFile(t, filepath.Join(e.dir, "n"+strconv.Itoa(i)), "x")
		}
		got := e.list(t)
		if got.Complete || got.Reason != savedTooMany {
			t.Fatalf("list = complete %v, %q", got.Complete, got.Reason)
		}
		// The declared file is read first, so a crowded folder cannot push it out.
		for _, c := range got.Credentials {
			if len(c.ReferencedBy) == 1 {
				return
			}
		}
		t.Error("the declared file was lost among the others")
	})
}
