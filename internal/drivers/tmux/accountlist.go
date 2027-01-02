package tmux

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/statusline"
)

// The accounts of the terminal runtime (muster #792): the machine's own sign-in,
// in the default configuration folder, and one per account folder (#790). The
// list is read from files and from what this driver already holds: it runs no
// runtime program and asks no provider.
//
// The default account is recorded here and listed, and a create that names no
// account starts on it (muster #795, accountbind.go).

const (
	// accountOption is the tmux user option Create sets, on a session started on
	// an account folder, to that folder's account id. It is a session option for
	// the reasons credentialOption is one.
	accountOption = "@colab-account"
	// primaryAccountID is the machine's own sign-in. A folder's name is its id
	// and starts with a letter or a digit, so the two cannot collide.
	primaryAccountID = "_primary"
	// accountsDocument is the state document holding the default account.
	accountsDocument = "accounts"
)

// accountsState is what the driver keeps about accounts.
type accountsState struct {
	Default string `json:"default,omitempty"`
	// NoDefault says a person removed the default account and chose to have
	// none (muster #796).
	NoDefault bool `json:"noDefault,omitempty"`
	// OwnRemoved says the machine's own sign-in was removed (muster #796).
	OwnRemoved bool `json:"ownRemoved,omitempty"`
}

// heldAccount is one account this machine holds.
type heldAccount struct {
	id string
	// folder is the account folder, "" for the machine's own sign-in.
	folder string
	// digest is the name a session on this account, handed nothing else, has its
	// usage limits kept under (credentialIdentity).
	digest string
}

// heldAccounts lists the machine's own sign-in first, unless it was removed,
// then the folders by name.
func (d *Driver) heldAccounts() ([]heldAccount, error) {
	folders, err := d.accounts.Existing()
	if err != nil {
		return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
			Message: "the account folders could not be read"}
	}
	st, err := d.accountsRecord()
	if err != nil {
		return nil, err
	}
	return heldFrom(folders, d.ownSignInRemoved(st)), nil
}

// heldFrom is the accounts held: the machine's own sign-in, unless it was
// removed, and one per account folder.
func heldFrom(folders []string, ownRemoved bool) []heldAccount {
	var out []heldAccount
	if !ownRemoved {
		out = append(out, heldAccount{id: primaryAccountID, digest: credentialDefault})
	}
	for _, f := range folders {
		out = append(out, heldAccount{id: filepath.Base(f), folder: f,
			digest: credentialIdentity(map[string]string{configDirVar: f})})
	}
	return out
}

// startDefault is what the record says about a start that names no account: the
// id it goes on, "" when no default was chosen, or none when a person chose to
// have no default, so that nothing may be started.
func (st accountsState) startDefault() (id string, none bool) {
	if st.NoDefault {
		return "", true
	}
	return st.Default, false
}

// accountsRecord is what is recorded about accounts.
func (d *Driver) accountsRecord() (accountsState, error) {
	var st accountsState
	if _, err := d.store.Load(accountsDocument, &st); err != nil {
		return accountsState{}, &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
			Message: "the record of the default account could not be read"}
	}
	return st, nil
}

// saveAccounts records st.
func (d *Driver) saveAccounts(st accountsState) error {
	if err := d.store.Save(accountsDocument, st); err != nil {
		return &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
			Message: "the default account could not be recorded"}
	}
	return nil
}

// defaultAccount is the account the list marks as the default: the chosen one,
// or the machine's own sign-in when none was chosen. It is "" when the chosen
// one is no longer held, or none is to be had: no account stands in for it, and
// a create that names none is refused (muster #795, #796).
func (d *Driver) defaultAccount(held []heldAccount) (string, error) {
	st, err := d.accountsRecord()
	if err != nil || st.NoDefault {
		return "", err
	}
	want := st.Default
	if want == "" {
		want = primaryAccountID
	}
	for _, a := range held {
		if a.id == want {
			return a.id, nil
		}
	}
	return "", nil
}

// Accounts implements driver.AccountManager.
func (d *Driver) Accounts(ctx context.Context) ([]fleet.RuntimeAccount, error) {
	if !d.buildsClaudeArgv {
		return nil, d.errAccountsUnsupported()
	}
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	held, err := d.heldAccounts()
	if err != nil {
		return nil, err
	}
	def, err := d.defaultAccount(held)
	if err != nil {
		return nil, err
	}
	counts, err := d.sessionsPerAccount(ctx, held)
	if err != nil {
		return nil, err
	}
	figures := d.readSessionFigures()
	out := make([]fleet.RuntimeAccount, 0, len(held))
	for _, a := range held {
		row := d.describeAccount(a, figures)
		row.Default = a.id == def
		n := counts[a.id]
		row.Sessions = &n
		out = append(out, row)
	}
	return out, nil
}

// SetDefaultAccount implements driver.AccountManager. It writes one record and
// asks the multiplexer nothing, so no running session is touched.
func (d *Driver) SetDefaultAccount(_ context.Context, id string) (string, error) {
	if !d.buildsClaudeArgv {
		return "", d.errAccountsUnsupported()
	}
	if d.store == nil {
		return "", &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
			Message: "this machine keeps no state, so it has nowhere to record a default account"}
	}
	// Held to here, so that a remove cannot take the account between the look
	// and the record, nor be writing the record at the same time.
	d.accountUse.mu.Lock()
	defer d.accountUse.mu.Unlock()
	if len(d.accountUse.removing) > 0 {
		return "", &fleet.Error{Kind: fleet.ErrorConflict, Retryable: true, Machine: d.machine,
			Message: "an account is being removed; try again when the remove has answered"}
	}
	held, err := d.heldAccounts()
	if err != nil {
		return "", err
	}
	for _, a := range held {
		if a.id != id {
			continue
		}
		if err := d.recordDefault(id); err != nil {
			return "", err
		}
		return a.digest, nil
	}
	return "", &fleet.Error{Kind: fleet.ErrorNotFound, Machine: d.machine,
		Message: "this machine holds no account with that id"}
}

// recordDefault names id as the default account.
func (d *Driver) recordDefault(id string) error {
	d.accountUse.record.Lock()
	defer d.accountUse.record.Unlock()
	st, err := d.accountsRecord()
	if err != nil {
		return err
	}
	st.Default, st.NoDefault = id, false
	return d.saveAccounts(st)
}

func (d *Driver) errAccountsUnsupported() error {
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
		Message: "this runtime does not run the agent CLI, so it cannot say which accounts it holds"}
}

// sessionsPerAccount counts the live sessions this driver started on each
// account.
func (d *Driver) sessionsPerAccount(ctx context.Context, held []heldAccount) (map[string]int, error) {
	rows, err := d.sessionRowsByAccount(ctx, held)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for id, on := range rows {
		counts[id] = len(on)
	}
	return counts, nil
}

// sessionRowsByAccount is the live sessions this driver started, by account. A
// session handed a token and no account folder is bound to the token, so it is
// on none; a session this driver did not start is never guessed at.
func (d *Driver) sessionRowsByAccount(ctx context.Context, held []heldAccount) (map[string][]paneRow, error) {
	rows, err := d.enumerateRows(ctx, driver.PassOther)
	if err != nil {
		return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
			Message: "the sessions could not be listed, so the sessions on each account cannot be counted"}
	}
	byDigest := make(map[string]string, len(held))
	for _, a := range held {
		byDigest[a.digest] = a.id
	}
	out := map[string][]paneRow{}
	seen := map[string]bool{}
	for _, r := range rows {
		if r.dead || !r.managed || seen[r.session] {
			continue
		}
		seen[r.session] = true
		id := r.account
		if id == "" {
			id = byDigest[rowCredential(r)]
		}
		out[id] = append(out[id], r)
	}
	return out, nil
}

// describeAccount is one account without its default mark or session count.
func (d *Driver) describeAccount(a heldAccount, figures sessionFigures) fleet.RuntimeAccount {
	stateFile, follow, configDir := d.credentialPath, true, d.accounts.ConfigDir()
	if a.folder != "" {
		stateFile, follow, configDir = accountfolder.StateFileIn(a.folder), false, a.folder
	}
	account, state, reason := d.storedSignIn(stateFile, follow, configDir)
	// The machine's own sign-in with no account named is not known to be signed
	// out: a session may be signed in by a token in its environment, and the
	// credentials view reads usable.
	if a.folder == "" && state == fleet.AccountSignInRequired && account.Email == "" {
		state, reason = fleet.AccountUnknown, "no account is named here; a session may be signed in another way"
	}
	out := fleet.RuntimeAccount{ID: a.id, Provider: statusLineProvider,
		Account: credentialAccount(account), State: state, Reason: reason,
		PlanLimits: d.accountPlanLimits(a, account.Email, figures)}
	if state == fleet.AccountSignInRequired {
		return out
	}
	// A block is something the service saw the provider do, so it outranks a
	// stored sign-in, and a state file that could not be read.
	q, _ := d.quotaBlockFor(a.digest)
	switch {
	case q == nil:
	case q.Cause == fleet.QuotaCauseCredentialRefused:
		out.State, out.Reason = fleet.AccountSignInRequired, "the sign-in was refused"
	default:
		out.State, out.Reason = fleet.AccountLimited, "the account is at a usage limit"
		out.ResetsAt = q.ResetsAt
	}
	return out
}

// storedSignIn is what the files say about one configuration folder's sign-in.
// No sentence here names a path or an address.
func (d *Driver) storedSignIn(stateFile string, follow bool, configDir string) (statusline.Account, fleet.AccountState, string) {
	const nobody = "nobody is signed in to this account"
	const unread = "the account's sign-in could not be read"
	var none statusline.Account
	if stateFile == "" {
		return none, fleet.AccountUnknown, "this service is not told where the sign-in is kept"
	}
	raw, err := accountfolder.ReadStateFile(stateFile, follow)
	if errors.Is(err, fs.ErrNotExist) {
		return none, fleet.AccountSignInRequired, nobody
	}
	if err != nil {
		return none, fleet.AccountUnknown, unread
	}
	account, err := statusline.ParseAccount(raw)
	if err != nil {
		return none, fleet.AccountUnknown, unread
	}
	if account.Email == "" {
		return none, fleet.AccountSignInRequired, nobody
	}
	if d.signInInFile && configDir != "" {
		switch _, err := os.Stat(accountfolder.SignInFileIn(configDir)); {
		case errors.Is(err, fs.ErrNotExist):
			return account, fleet.AccountSignInRequired, "the account's sign-in is no longer stored"
		case err != nil:
			return account, fleet.AccountUnknown, unread
		}
	}
	return account, fleet.AccountOK, ""
}

// signedOut is the generation of an account folder whose sign-in file is not
// there. It is a time, so that signing in is a change from it, and it is never
// itself a change: an account just signed out has not signed in again.
var signedOut = time.Unix(0, 0)

// folderSignInTime is when the sign-in of the account folder was last written:
// the modification time of its sign-in file where the runtime keeps one, else of
// its state file. The second result says the time came from the sign-in file
// rather than the state file (muster #1017), which decides whether a change of
// the value alone is announced. The error matches fs.ErrNotExist when the file
// is not there.
func (d *Driver) folderSignInTime(folder string) (time.Time, bool, error) {
	file := accountfolder.StateFileIn(folder)
	if d.signInInFile {
		file = accountfolder.SignInFileIn(folder)
	}
	info, err := os.Lstat(file)
	if err != nil {
		return time.Time{}, d.signInInFile, err
	}
	t := info.ModTime()
	fromSignIn := d.signInInFile
	// Elsewhere the sign-in file counts too: an add that renews an account
	// replaces only that file (muster #794).
	if !d.signInInFile {
		if renewed, err := os.Lstat(accountfolder.SignInFileIn(folder)); err == nil && renewed.ModTime().After(t) {
			t = renewed.ModTime()
			fromSignIn = true
		}
	}
	return t, fromSignIn, nil
}

// refusalGeneration is what a refused block on credential measures a new sign-in
// against: for an account folder, folderSignInTime; for any other credential,
// the machine's own sign-in (machineRefusalGeneration). nil when it cannot be
// told.
func (d *Driver) refusalGeneration(credential string) *fleet.Timestamp {
	if credential == credentialDefault {
		return d.machineRefusalGeneration()
	}
	held, err := d.heldAccounts()
	if err != nil {
		return nil
	}
	for _, a := range held {
		if a.folder == "" || a.digest != credential {
			continue
		}
		t, _, err := d.folderSignInTime(a.folder)
		switch {
		case d.signInInFile && errors.Is(err, fs.ErrNotExist):
			t = signedOut
		case err != nil:
			return nil
		}
		return &t
	}
	return d.machineRefusalGeneration()
}

// machineRefusalGeneration is credentialGeneration, except that a sign-in file
// that is not there is signedOut, as for an account folder: a block that began
// with nobody signed in then ends on the sign-in that follows (muster #853).
func (d *Driver) machineRefusalGeneration() *fleet.Timestamp {
	if file, signInFile := d.machineSignInFile(); signInFile {
		if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
			t := signedOut
			return &t
		}
	}
	return d.credentialGeneration()
}

// generationStamp is one session's CredentialGeneration together with whether
// it came from a sign-in file rather than a state file (muster #1017).
type generationStamp struct {
	at     *fleet.Timestamp
	signIn bool
}

// sessionGenerations is each row's SessionState.CredentialGeneration, by pane id
// (muster #833): for a session on an account folder, folderSignInTime of that
// folder; for every other, the machine's own store (machineCredentialGeneration).
// A row with no entry is one this read cannot tell: its folder has no sign-in to
// stat, is no longer held, or the folders could not be read. Never the machine's
// own generation in its place.
//
// Each file is stat'ed once per call, so sessions on one account answer the same
// instant, and the folders are not read at all when no row names a credential.
func (d *Driver) sessionGenerations(rows []paneRow) map[string]generationStamp {
	out := make(map[string]generationStamp, len(rows))
	// No credential store configured switches the field off (#12), folders too.
	if d.credentialPath == "" {
		return out
	}
	machineAt, machineSignIn := d.machineCredentialGeneration()
	machine := generationStamp{at: machineAt, signIn: machineSignIn}
	var (
		held    []heldAccount
		heldErr error
		listed  bool
		folders map[string]generationStamp
	)
	for _, r := range rows {
		credential := rowCredential(r)
		if r.account == primaryAccountID || (r.account == "" && credential == credentialDefault) {
			out[r.paneID] = machine
			continue
		}
		if !listed {
			held, heldErr = d.heldAccounts()
			listed, folders = true, map[string]generationStamp{}
		}
		if heldErr != nil {
			continue
		}
		// The account Create recorded, else the folder the credential names —
		// the rule sessionsPerAccount counts by.
		i := slices.IndexFunc(held, func(a heldAccount) bool {
			if a.folder == "" {
				return false
			}
			if r.account != "" {
				return a.id == r.account
			}
			return a.digest == credential
		})
		if i < 0 {
			// A token, or a configuration folder that is not one of this
			// machine's accounts. A recorded account that is gone has no answer.
			if r.account == "" {
				out[r.paneID] = machine
			}
			continue
		}
		a := held[i]
		gen, seen := folders[a.id]
		if !seen {
			at, signIn, err := d.folderSignInTime(a.folder)
			if err == nil {
				gen = generationStamp{at: &at, signIn: signIn}
			} else {
				gen = generationStamp{signIn: signIn}
			}
			folders[a.id] = gen
		}
		out[r.paneID] = gen
	}
	return out
}

var _ driver.AccountManager = (*Driver)(nil)
