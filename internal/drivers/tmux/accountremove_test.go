package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #796: removing an account. The multiplexer is a fake; the folders,
// links, sign-in files and state store are real.

// removeEnv is bindEnv with a sign-in file in both account folders and the
// machine's own, kept in files as on Linux, and "other" prepared so it holds
// the links a used folder holds.
func removeEnv(t *testing.T) (e *sandboxEnv, work, other string) {
	t.Helper()
	e, work, other = bindEnv(t)
	e.d.signInInFile = true
	if _, err := e.d.accounts.Prepare(other); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{e.d.accounts.ConfigDir(), work, other} {
		writeFile(t, accountfolder.SignInFileIn(dir), "sign-in of "+filepath.Base(dir))
	}
	return e, work, other
}

func remove(e *sandboxEnv, id string, req driver.AccountRemoveRequest) (fleet.AccountRemoval, string, error) {
	return e.d.RemoveAccount(context.Background(), id, req)
}

// heldNow is the list by id. listAccounts holds it to the shape of a machine
// that removed nothing: one default, and the machine's own sign-in first.
func heldNow(t *testing.T, e *sandboxEnv) map[string]fleet.RuntimeAccount {
	t.Helper()
	list, err := e.d.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]fleet.RuntimeAccount{}
	for _, a := range list {
		out[a.ID] = a
	}
	return out
}

func isGone(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err != nil
}

func TestRemoveAccountDeletesItAndTouchesNoOtherSignIn(t *testing.T) {
	e, work, other := removeEnv(t)
	root := filepath.Dir(work)
	own := accountfolder.SignInFileIn(e.d.accounts.ConfigDir())
	ownBefore, workBefore := readFile(t, own), readFile(t, accountfolder.SignInFileIn(work))
	history := filepath.Join(e.d.accounts.ConfigDir(), "projects", "kept.jsonl")
	writeFile(t, history, "a conversation")

	out, digest, err := remove(e, "other", driver.AccountRemoveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Removed || out.ID != "other" || out.Default != primaryAccountID || out.Reason != "" {
		t.Errorf("answer: %+v", out)
	}
	if digest != credentialIdentity(map[string]string{configDirVar: other}) {
		t.Errorf("digest = %q", digest)
	}
	left, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Name() != "work" {
		t.Errorf("the account folders hold %v, want only work", left)
	}
	if readFile(t, own) != ownBefore || readFile(t, accountfolder.SignInFileIn(work)) != workBefore {
		t.Error("another account's sign-in changed")
	}
	// The folder's links were removed, never followed.
	if readFile(t, history) != "a conversation" || isGone(t, filepath.Join(e.d.accounts.ConfigDir(), "settings.json")) {
		t.Error("something shared with the default folder was deleted")
	}
	if _, listed := listAccounts(t, e)["other"]; listed {
		t.Error("the removed account is still listed")
	}
	_, err = e.d.Create(context.Background(), testCaller, "k", createSpec(e, "late", "other"))
	wantRefusal(t, err, fleet.ErrorInvalid, fleet.ReasonAccountUnknown)
	if !isGone(t, other) {
		t.Error("a refused create made the folder again")
	}
	_, _, err = remove(e, "other", driver.AccountRemoveRequest{})
	wantRefusal(t, err, fleet.ErrorNotFound, fleet.ReasonAccountUnknown)
}

func TestRemoveAccountIsRefusedWhileASessionIsBound(t *testing.T) {
	e, work, _ := removeEnv(t)
	bind(t, e, createSpec(e, "one", "work"))
	signInFile := accountfolder.SignInFileIn(work)
	before := readFile(t, signInFile)

	_, digest, err := remove(e, "work", driver.AccountRemoveRequest{})
	wantRefusal(t, err, fleet.ErrorConflict, fleet.ReasonAccountInUse)
	var fe *fleet.Error
	if errors.As(err, &fe) && (len(fe.Sessions) != 1 || fe.Sessions[0].ID != "one" || fe.Sessions[0].Machine != "testbox") {
		t.Errorf("sessions = %+v, want the one bound", fe.Sessions)
	}
	if digest == "" {
		t.Error("a refusal of a found account names it to the audit line")
	}
	if readFile(t, signInFile) != before {
		t.Error("a refused remove changed the sign-in")
	}
	// A dead pane is not a bound session.
	e.f.sessions[0].dead = true
	if _, _, err := remove(e, "work", driver.AccountRemoveRequest{}); err != nil {
		t.Errorf("remove after the session ended: %v", err)
	}
}

func TestRemoveAccountCountsASessionStartedWithItsFolderAlone(t *testing.T) {
	e, work, _ := removeEnv(t)
	startOn(t, e, "handed", map[string]string{configDirVar: work})
	_, _, err := remove(e, "work", driver.AccountRemoveRequest{})
	wantRefusal(t, err, fleet.ErrorConflict, fleet.ReasonAccountInUse)
}

func TestRemoveAccountAndACreateExcludeEachOther(t *testing.T) {
	e, _, _ := removeEnv(t)

	_, release, err := e.d.bindAndReserve(createSpec(e, "starting", "work"))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = remove(e, "work", driver.AccountRemoveRequest{})
	wantRefusal(t, err, fleet.ErrorConflict, "")
	release()

	// The default cannot be taken from under a create that names none.
	if _, err := e.d.SetDefaultAccount(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	done, err := e.d.beginRemove("work")
	if err != nil {
		t.Fatal(err)
	}
	for _, named := range []string{"work", ""} {
		_, err = e.d.Create(context.Background(), testCaller, "k"+named, createSpec(e, "late"+named, named))
		wantRefusal(t, err, fleet.ErrorConflict, "")
	}
	_, err = e.d.SetDefaultAccount(context.Background(), "other")
	wantRefusal(t, err, fleet.ErrorConflict, "")
	done()
	bind(t, e, createSpec(e, "after", "work"))
}

func TestRemoveOfTheDefaultAccountNamesANewOneOrNone(t *testing.T) {
	e, work, _ := removeEnv(t)
	if _, err := e.d.SetDefaultAccount(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		id     string
		req    driver.AccountRemoveRequest
		reason string
	}{
		"nothing said":       {"work", driver.AccountRemoveRequest{}, fleet.ReasonNewDefaultRequired},
		"itself":             {"work", driver.AccountRemoveRequest{NewDefault: "work"}, fleet.ReasonAccountUnknown},
		"unknown":            {"work", driver.AccountRemoveRequest{NewDefault: "nobody"}, fleet.ReasonAccountUnknown},
		"both":               {"work", driver.AccountRemoveRequest{NewDefault: "other", NoDefault: true}, ""},
		"not the default":    {"other", driver.AccountRemoveRequest{NoDefault: true}, ""},
		"not, naming itself": {"other", driver.AccountRemoveRequest{NewDefault: "work"}, ""},
	} {
		_, _, err := remove(e, c.id, c.req)
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Kind != fleet.ErrorInvalid || fe.Reason != c.reason {
			t.Errorf("%s: err = %v, want invalid with reason %q", name, err, c.reason)
		}
	}
	if isGone(t, work) || len(listAccounts(t, e)) != 3 {
		t.Fatal("a refused remove removed something")
	}

	out, _, err := remove(e, "work", driver.AccountRemoveRequest{NewDefault: "other"})
	if err != nil || out.Default != "other" {
		t.Fatalf("remove: %+v, %v", out, err)
	}
	if !listAccounts(t, e)["other"].Default {
		t.Error("the named account is not the default")
	}

	out, _, err = remove(e, "other", driver.AccountRemoveRequest{NoDefault: true})
	if err != nil || out.Default != "" {
		t.Fatalf("remove: %+v, %v", out, err)
	}
	for id, a := range heldNow(t, e) {
		if a.Default {
			t.Errorf("%s is marked default on a machine with none", id)
		}
	}
	_, err = e.d.Create(context.Background(), testCaller, "k", createSpec(e, "unnamed", ""))
	wantRefusal(t, err, fleet.ErrorConflict, fleet.ReasonDefaultAccountGone)

	if _, err := e.d.SetDefaultAccount(context.Background(), primaryAccountID); err != nil {
		t.Fatal(err)
	}
	bind(t, e, createSpec(e, "chosen", ""))
}

func TestRemoveOfTheMachinesOwnSignInKeepsItsFolder(t *testing.T) {
	e, work, _ := removeEnv(t)
	own := accountfolder.SignInFileIn(e.d.accounts.ConfigDir())
	state := readFile(t, e.d.credentialPath)
	workBefore := readFile(t, accountfolder.SignInFileIn(work))

	_, _, err := remove(e, primaryAccountID, driver.AccountRemoveRequest{})
	wantRefusal(t, err, fleet.ErrorInvalid, fleet.ReasonNewDefaultRequired)

	out, digest, err := remove(e, primaryAccountID, driver.AccountRemoveRequest{NewDefault: "work"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Default != "work" || digest != credentialDefault {
		t.Errorf("answer %+v, digest %q", out, digest)
	}
	if !isGone(t, own) {
		t.Error("the sign-in file is still there")
	}
	if readFile(t, e.d.credentialPath) != state || isGone(t, filepath.Join(e.d.accounts.ConfigDir(), "settings.json")) {
		t.Error("the runtime's own folder or state file changed")
	}
	if readFile(t, accountfolder.SignInFileIn(work)) != workBefore {
		t.Error("another account's sign-in changed")
	}
	if _, listed := heldNow(t, e)[primaryAccountID]; listed {
		t.Error("the removed sign-in is still listed")
	}
	_, err = e.d.Create(context.Background(), testCaller, "k", createSpec(e, "late", primaryAccountID))
	wantRefusal(t, err, fleet.ErrorInvalid, fleet.ReasonAccountUnknown)
	// The machine no longer holds that address, so it can be added as an account.
	if address, err := e.d.ownAddress(); err != nil || address != "" {
		t.Errorf("own address = %q, %v after the remove", address, err)
	}

	// Signing in again brings it back.
	writeFile(t, own, "signed in again")
	if _, listed := listAccounts(t, e)[primaryAccountID]; !listed {
		t.Error("a new sign-in is not listed")
	}
	if address, _ := e.d.ownAddress(); address != primaryAddress {
		t.Errorf("own address = %q", address)
	}
	// Once it has been back, a sign-out leaves it listed: it was not removed.
	if err := os.Remove(own); err != nil {
		t.Fatal(err)
	}
	if _, listed := heldNow(t, e)[primaryAccountID]; !listed {
		t.Error("a signed-out sign-in that was once removed is not listed")
	}
}

func TestRemoveOfTheMachinesOwnSignInIsRefusedWhereItMayNotBeAFile(t *testing.T) {
	e, work, _ := removeEnv(t)
	e.d.signInInFile = false
	own := accountfolder.SignInFileIn(e.d.accounts.ConfigDir())
	_, _, err := remove(e, primaryAccountID, driver.AccountRemoveRequest{NoDefault: true})
	wantRefusal(t, err, fleet.ErrorUnsupported, "")
	if isGone(t, own) {
		t.Error("a refused remove deleted the file")
	}
	// An account folder is removed there too, and says what it could not see.
	if err := os.Remove(accountfolder.SignInFileIn(work)); err != nil {
		t.Fatal(err)
	}
	out, _, err := remove(e, "work", driver.AccountRemoveRequest{})
	if err != nil || out.Reason == "" || !isGone(t, work) {
		t.Errorf("remove: %+v, %v", out, err)
	}
}

func TestRemoveAccountWaitsForASignOut(t *testing.T) {
	e, _, _ := removeEnv(t)
	release, err := e.d.claimSignOut()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, _, err = remove(e, "work", driver.AccountRemoveRequest{})
	wantRefusal(t, err, fleet.ErrorConflict, "")
}

func TestRemoveAccountIsRefusedWhileACreateOnItIsNotSettled(t *testing.T) {
	e, _, _ := removeEnv(t)
	if err := e.d.idem.attempt("k", e.cwd, "", nil,
		idemAttempt{Mark: "m", Name: "maybe", Account: "work", At: e.d.now(), UnknownAt: e.d.now()}); err != nil {
		t.Fatal(err)
	}
	_, _, err := remove(e, "work", driver.AccountRemoveRequest{})
	wantRefusal(t, err, fleet.ErrorConflict, fleet.ReasonAccountInUse)
	var fe *fleet.Error
	if errors.As(err, &fe) && !slices.ContainsFunc(fe.Sessions, func(r fleet.SessionRef) bool { return r.Name == "maybe" }) {
		t.Errorf("sessions = %+v", fe.Sessions)
	}
}
