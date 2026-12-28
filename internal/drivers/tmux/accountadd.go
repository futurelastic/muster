package tmux

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"path/filepath"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/statusline"
)

// Adding an account (muster #794): the sign-in of credlogin.go, run against a
// staging folder instead of the machine's own configuration folder. The scratch
// session, the address, the code and the watcher are the same; what differs is
// what `approved` needs and what happens to the folder.
//
// The account is listed only after the throwaway run has answered on it. Every
// other end of an attempt removes the folder. A restart forgets the attempt, and
// SweepAccountLogins removes what it left.
//
// An address the machine already holds in a folder renews that account: only its
// sign-in file is replaced, so its id, its default mark and the sessions on it
// stay. The machine's own address is refused, since replacing the machine's own
// sign-in is not an add.
//
// Nothing here reads or edits the system's keychain. On macOS the add is refused
// unless the session server is in the Background context, where the runtime
// writes a second folder's sign-in to a file (muster #719), and on every
// platform an account is listed only when that file is there.

// newAccountIDPrefix begins the folder name of an account added here. The rest
// is random and says nothing of the address.
const newAccountIDPrefix = "a-"

var _ driver.AccountAdder = (*Driver)(nil)

func (d *Driver) errCannotAdd(why string) error {
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine, Message: why}
}

// canAddAccounts reports whether this driver can sign in to a folder of its own.
func (d *Driver) canAddAccounts() bool {
	return d.canSignIn() && d.accounts != nil
}

// StartAccountLogin implements driver.AccountAdder.
func (d *Driver) StartAccountLogin(added func(digest string)) (fleet.CredentialLogin, error) {
	var none fleet.CredentialLogin
	if !d.canAddAccounts() {
		return none, d.errCannotAdd("this runtime keeps no account folders or cannot run the agent CLI in a session, " +
			"so it cannot add an account")
	}
	ctx := context.Background()
	if err := d.guardServerStart(ctx); err != nil {
		return none, err
	}
	if err := d.guardAccountAdd(ctx); err != nil {
		return none, err
	}
	env, err := d.signInEnv()
	if err != nil {
		return none, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine,
			Message: "the session environment could not be prepared"}
	}
	if name, ok := shadowingEnv(env); ok {
		return none, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
			Message: "the sessions' environment already carries " + name +
				", which would shadow a subscription sign-in; remove it first"}
	}
	m := d.signIn()
	d.sweepSignInSessions(ctx, m)

	m.mu.Lock()
	if m.signingOut {
		m.mu.Unlock()
		return none, d.errSigningOut()
	}
	// An attempt being proved is live past its deadline: replacing it would run
	// two adds at once.
	if a := m.adding; a != nil && !a.settled && (a.login.State == fleet.LoginProving || d.now().Before(a.deadline)) {
		out := a.login
		m.mu.Unlock()
		return out, nil
	}
	att := &signInAttempt{id: d.nonce(), deadline: d.now().Add(signInLifetime), added: added}
	att.name = reservedSignInPrefix + att.id
	att.folder = d.accounts.Staging(att.id)
	att.login = fleet.CredentialLogin{ID: att.id, State: fleet.LoginPending, NeedsCode: true,
		ExpiresAt: timestampPtr(att.deadline)}
	m.adding = att
	if m.staged == nil {
		m.staged = map[string]bool{}
	}
	// Named before it is made, so the sweep never takes a live one.
	m.staged[att.folder] = true
	m.mu.Unlock()

	abandon := func(err error) (fleet.CredentialLogin, error) {
		d.discardStaged(att.folder)
		m.mu.Lock()
		att.settled = true
		if m.adding == att {
			m.adding = nil
		}
		m.mu.Unlock()
		return none, err
	}
	if err := d.accounts.Stage(att.folder); err != nil {
		// The cause names paths, so it is not passed on.
		log.Printf("tmux: add account: the new folder could not be prepared")
		return abandon(&fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine,
			Message: "a folder for the new account could not be prepared"})
	}
	addEnv := inFolder(env, att.folder)
	// A key helper or a cloud provider set in the shared settings carries a
	// login into a folder nobody has signed in to.
	status, _, err := d.readAuthStatus(ctx, addEnv)
	if err != nil {
		return abandon(&fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine, Retryable: true,
			Message: "the runtime did not answer a status read, so the sign-in was not started"})
	}
	if status.LoggedIn && !status.isSubscription() {
		return abandon(&fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
			Message: "a new account folder already reads signed in with " + status.method() +
				", which would shadow a subscription sign-in"})
	}
	if err := d.startSignInSession(ctx, att, addEnv); err != nil {
		return abandon(err)
	}
	go d.watchSignIn(att)

	url := d.waitForURL(ctx, att)
	m.mu.Lock()
	// The watcher may have settled the attempt, or begun proving it, while we
	// waited.
	if att.settled || att.login.State != fleet.LoginPending {
		out := att.login
		m.mu.Unlock()
		return out, nil
	}
	if url != "" {
		att.url = url
		att.login.URL = url
		out := att.login
		m.mu.Unlock()
		return out, nil
	}
	// Claim the outcome, then remove, then show it.
	att.settled = true
	m.mu.Unlock()
	d.endSignInSession(ctx, att)
	m.mu.Lock()
	defer m.mu.Unlock()
	att.login.State = fleet.LoginFailed
	att.login.Reason = "the CLI did not print a sign-in address in time"
	att.login.NeedsCode = false
	return att.login, nil
}

// AccountLoginStatus implements driver.AccountAdder.
func (d *Driver) AccountLoginStatus(id string) (fleet.CredentialLogin, error) {
	m := d.signIn()
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.adding
	if a == nil || a.id != id {
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorNotFound, Machine: d.machine,
			Message: "no sign-in attempt \"" + clipProvider(id) + "\" is in progress"}
	}
	return a.login, nil
}

// SubmitAccountLoginCode implements driver.AccountAdder.
func (d *Driver) SubmitAccountLoginCode(id string, code []byte) (fleet.CredentialLogin, error) {
	defer zeroBytes(code)
	return d.submitCode(id, code, func(m *signInManager) *signInAttempt { return m.adding })
}

// SweepAccountLogins removes the staging folders no live add is using: what a
// previous instance of the service left, and what an attempt could not remove.
// Meant to be called at start and on an interval. With none it asks the
// multiplexer nothing.
func (d *Driver) SweepAccountLogins() {
	// What a remove of an account could not delete (muster #796).
	if err := d.accounts.SweepRemoved(); err != nil {
		log.Printf("tmux: remove account: part of a removed folder is left and is tried again")
	}
	if !d.canAddAccounts() {
		return
	}
	// List first and read the live set second: an add names its folder before
	// making it, so a listed live one is always named.
	left, err := d.accounts.Staged()
	if err != nil {
		log.Printf("tmux: add account: the account folders could not be read")
		return
	}
	if len(left) == 0 {
		return
	}
	m := d.signIn()
	// A leftover session could write its folder back.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d.sweepSignInSessions(ctx, m)
	for _, path := range left {
		m.mu.Lock()
		live := m.staged[path]
		m.mu.Unlock()
		if !live {
			d.discardStaged(path)
		}
	}
}

// discardStaged removes a staging folder, and stops counting it as live whether
// or not that worked: the next sweep tries again, and it is never listed.
func (d *Driver) discardStaged(path string) {
	var err error
	// A CLI just killed may still be writing.
	for try := 0; try < 5; try++ {
		if err = d.accounts.Discard(path); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		log.Printf("tmux: add account: an unused folder could not be removed; it is tried again")
	}
	m := d.signIn()
	m.mu.Lock()
	delete(m.staged, path)
	m.mu.Unlock()
}

// guardAccountAdd refuses an add, on macOS, where the runtime could keep the new
// sign-in in the system's keychain instead of the account's folder: outside the
// Background context. Unlike guardServerStart it asks about the server the
// sign-in would run in, and the operator's override does not apply.
func (d *Driver) guardAccountAdd(ctx context.Context) error {
	where, err := d.outsideFolderContext(ctx,
		"the context the sign-in would run in could not be read, so it was not started")
	if err != nil || where == "" {
		return err
	}
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Reason: fleet.ReasonUnsafeServerContext, Machine: d.machine,
		Message: "a new account's sign-in would run in the " + where + " context, where it can be stored in the " +
			"system's keychain instead of the account's folder; run the service and its session server " +
			"in the Background context"}
}

// guardAccountSignOut is guardAccountAdd for a sign-out of an account folder
// (muster #628): elsewhere the CLI could act on a keychain entry instead of the
// folder's file.
func (d *Driver) guardAccountSignOut(ctx context.Context) error {
	where, err := d.outsideFolderContext(ctx,
		"the context the sign-out would run in could not be read, so nothing was signed out")
	if err != nil || where == "" {
		return err
	}
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Reason: fleet.ReasonUnsafeServerContext, Machine: d.machine,
		Message: "a sign-out of this account would run in the " + where + " context, where it can act on the " +
			"system's keychain instead of the account's folder; run the service and its session server " +
			"in the Background context"}
}

// outsideFolderContext is the context a sign-in or sign-out of an account
// folder would run in when that is not the one the folder's file is kept in,
// and "" when it is. unread is what to say when it cannot be told.
func (d *Driver) outsideFolderContext(ctx context.Context, unread string) (string, error) {
	if !d.contextAware() {
		return "", nil
	}
	cannot := &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine, Retryable: true, Message: unread}
	running, err := d.serverRunning(ctx)
	if err != nil {
		return "", cannot
	}
	var where string
	if running {
		probe, cancel := context.WithTimeout(ctx, d.serverProbeTimeout())
		defer cancel()
		d.sctxCache.mu.Lock()
		where = d.measureServer(probe).Context
		d.sctxCache.mu.Unlock()
	} else {
		where = d.ownContext(ctx)
	}
	switch where {
	case contextBackground:
		return "", nil
	case contextUnknown:
		return "", cannot
	}
	return where, nil
}

// inFolder is env with the runtime pointed at folder, over any value env held.
func inFolder(env map[string]string, folder string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for k, v := range env {
		out[k] = v
	}
	out[configDirVar] = folder
	return out
}

// resolveAdd proves a sign-in the CLI reported done and, when it holds, lists
// the account. The folder is gone or listed before the outcome is visible.
func (d *Driver) resolveAdd(ctx context.Context, att *signInAttempt) {
	d.killSignInSession(ctx, att.name)
	m := d.signIn()
	m.mu.Lock()
	if att.settled {
		m.mu.Unlock()
		return
	}
	att.login.State = fleet.LoginProving
	att.login.NeedsCode = false
	att.login.URL = ""
	m.mu.Unlock()

	out, digest := d.proveAndList(ctx, att.folder)
	// After a renewal the staging folder is still there; after a new account it
	// has been renamed away and this removes nothing.
	d.discardStaged(att.folder)
	if out.State == fleet.LoginApproved && att.added != nil {
		att.added(digest)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out.ID, out.ExpiresAt = att.id, att.login.ExpiresAt
	att.login = out
	att.settled = true
}

// proveAndList checks the sign-in in the staging folder and lists it. It answers
// the attempt's outcome and, when approved, the account's digest. No reason
// names an address or a path.
func (d *Driver) proveAndList(ctx context.Context, staged string) (fleet.CredentialLogin, string) {
	failed := func(reason string) (fleet.CredentialLogin, string) {
		return fleet.CredentialLogin{State: fleet.LoginFailed, Reason: reason}, ""
	}
	env, err := d.signInEnv()
	if err != nil {
		return failed("the session environment could not be prepared after the sign-in")
	}
	env = inFolder(env, staged)
	status, _, err := d.readAuthStatus(ctx, env)
	switch {
	case err != nil:
		return failed("the runtime did not answer a status read after the sign-in")
	case !status.LoggedIn:
		return failed("the sign-in did not store a credential")
	case !status.isSubscription():
		return failed("the runtime reported a sign-in method other than a Claude subscription (" + status.method() + ")")
	}
	address := strings.TrimSpace(status.Email)
	if address == "" {
		return failed("the runtime named no address for the sign-in, so it cannot be told from the accounts already held")
	}
	// Refused here, it costs no proof run.
	if _, refusal := d.placeFor(address); refusal != "" {
		return failed(refusal)
	}
	if !accountfolder.SignInStored(staged) {
		return failed("the sign-in was not stored in the account's folder, so no account was added; " +
			"the runtime may have put it in the system's own store")
	}
	out := d.proveStatus(ctx, status, env)
	if out.State != fleet.LoginApproved {
		out.Reason = out.Proof.Reason + ", so no account was added or changed; " +
			"an account at its usage limit may not answer until the limit lifts"
		return out, ""
	}
	// The list reads the address from the folder, not from the status read.
	if named, err := folderAddress(accountfolder.StateFileIn(staged), false); err != nil || !strings.EqualFold(named, address) {
		return failed("the account's folder does not name the address the sign-in reported")
	}
	// The proof can take 90 s, and a sign-in by hand can land in that time, so
	// where this one belongs is read again just before it is put there.
	folder, refusal := d.placeFor(address)
	if refusal != "" {
		return failed(refusal)
	}
	if folder != "" {
		err = d.accounts.ReplaceSignIn(staged, folder)
	} else {
		folder, err = d.accounts.Publish(staged, newAccountIDPrefix+d.nonce())
	}
	if err != nil {
		log.Printf("tmux: add account: the proved sign-in could not be put in place: %s",
			logtext.Text(bareCause(err), logErrorMax))
		return failed("the proved sign-in could not be put in place")
	}
	out.AccountID = filepath.Base(folder)
	return out, credentialIdentity(map[string]string{configDirVar: folder})
}

// placeFor is where a sign-in of address belongs now: the account folder it
// renews, or "" for a new account. refusal is why it may be put nowhere.
func (d *Driver) placeFor(address string) (folder, refusal string) {
	own, err := d.ownAddress()
	if err != nil {
		return "", "the address of this machine's own sign-in could not be read, so a second copy of it cannot be ruled out"
	}
	if strings.EqualFold(own, address) {
		return "", "this is the account the machine is already signed in to; renew it with the subscription sign-in instead"
	}
	folder, err = d.folderWithAddress(address)
	if err != nil {
		return "", "an account folder could not be read, so a second copy of this account cannot be ruled out"
	}
	return folder, ""
}

// bareCause is the innermost cause of err, without the paths a filesystem error
// carries.
func bareCause(err error) string {
	for unwrapped := errors.Unwrap(err); unwrapped != nil; unwrapped = errors.Unwrap(err) {
		err = unwrapped
	}
	return err.Error()
}

// folderAddress is the address a state file names, "" when the file is missing
// or names nobody. An unreadable one is an error: it is not "nobody".
func folderAddress(stateFile string, follow bool) (string, error) {
	raw, err := accountfolder.ReadStateFile(stateFile, follow)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	account, err := statusline.ParseAccount(raw)
	if err != nil {
		return "", err
	}
	return account.Email, nil
}

// ownAddress is the address of the machine's own sign-in.
func (d *Driver) ownAddress() (string, error) {
	// A removed sign-in leaves its address in the state file, which the runtime
	// owns: the machine no longer holds that account (muster #796).
	if d.store != nil {
		st, err := d.accountsRecord()
		if err != nil {
			return "", err
		}
		if d.ownSignInRemoved(st) {
			return "", nil
		}
	}
	path := d.credentialPath
	if path == "" {
		path = d.accounts.StateFile()
	}
	return folderAddress(path, true)
}

// folderWithAddress is the account folder signed in to address, the first by
// name, or "".
func (d *Driver) folderWithAddress(address string) (string, error) {
	folders, err := d.accounts.Existing()
	if err != nil {
		return "", err
	}
	for _, f := range folders {
		named, err := folderAddress(accountfolder.StateFileIn(f), false)
		if err != nil {
			return "", err
		}
		if strings.EqualFold(named, address) {
			return f, nil
		}
	}
	return "", nil
}
