package tmux

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
)

// Removing an account from this machine (muster #796): its stored sign-in and
// its account folder are deleted. Nothing is run and nothing is revoked at the
// provider — the revoking sign-out is another action (credsignout.go).
//
// An account is not removed while a session is bound to it. What would bind one
// while the remove runs is kept out: a create (accountUse), and a sign-in, an
// add and a sign-out (the slot claimSignOut takes).
//
// # The machine's own sign-in
//
// It lives in the runtime's own configuration folder, which stays, as does its
// state file. Only the sign-in file is deleted, so it is removable only where
// the sign-in is known to be a file. _primary is then not listed until a sign-in
// file is there again.

// accountUse keeps a create and a remove of one account apart. A create binds
// its session and reserves the account under mu; a remove refuses a reserved
// account and reserves the removal under mu too.
type accountUse struct {
	mu       sync.Mutex
	starting map[string]int
	removing map[string]bool
	// record keeps one change of the accounts record at a time. It is taken
	// after mu, and never held while the accounts are listed.
	record sync.Mutex
}

// reserveLocked counts a session being started on id, "" for none, and returns
// what ends that. It refuses an account that is being removed. u.mu is held.
func (d *Driver) reserveLocked(id string) (func(), error) {
	u := &d.accountUse
	if id == "" {
		return func() {}, nil
	}
	if u.removing[id] {
		return nil, &fleet.Error{Kind: fleet.ErrorConflict, Retryable: true, Machine: d.machine,
			Message: "create: the account is being removed; try again when the remove has answered"}
	}
	if u.starting == nil {
		u.starting = map[string]int{}
	}
	u.starting[id]++
	return sync.OnceFunc(func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.starting[id]--; u.starting[id] <= 0 {
			delete(u.starting, id)
		}
	}), nil
}

// bindAndReserve is bindAccount with the bound account reserved for the create,
// in one step, so a remove cannot come between them.
func (d *Driver) bindAndReserve(spec fleet.SessionSpec) (accountBinding, func(), error) {
	d.accountUse.mu.Lock()
	defer d.accountUse.mu.Unlock()
	bound, err := d.bindAccount(spec)
	if err != nil {
		return accountBinding{}, nil, err
	}
	release, err := d.reserveLocked(bound.id)
	return bound, release, err
}

// reserveUnbound reserves the account a session bound to none will still be
// counted on: the account folder its environment names, or the machine's own
// sign-in when it is handed nothing else.
func (d *Driver) reserveUnbound(folder string, env map[string]string) (func(), error) {
	id := ""
	switch {
	case folder != "":
		id = filepath.Base(folder)
	case credentialIdentity(env) == credentialDefault:
		id = primaryAccountID
	}
	d.accountUse.mu.Lock()
	defer d.accountUse.mu.Unlock()
	return d.reserveLocked(id)
}

// beginRemove reserves the removal of id.
func (d *Driver) beginRemove(id string) (func(), error) {
	u := &d.accountUse
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.starting[id] > 0 || u.removing[id] {
		return nil, &fleet.Error{Kind: fleet.ErrorConflict, Retryable: true, Machine: d.machine,
			Message: "a session is being started on this account, or it is already being removed; try again"}
	}
	if u.removing == nil {
		u.removing = map[string]bool{}
	}
	u.removing[id] = true
	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		delete(u.removing, id)
	}, nil
}

// ownSignInRemoved reports whether the machine's own sign-in was removed and has
// not come back. A file that cannot be asked about is taken to be there.
func (d *Driver) ownSignInRemoved(st accountsState) bool {
	if !st.OwnRemoved || d.accounts == nil {
		return false
	}
	gone, back := ownSignInState(st, d.accounts.ConfigDir())
	if back {
		d.forgetOwnRemoved()
	}
	return gone
}

// ownSignInState is what the record and the sign-in file of the default folder
// cfg say together: gone while the removed sign-in has not come back, back when
// the record says removed and a sign-in file is there again. It only reads.
func ownSignInState(st accountsState, cfg string) (gone, back bool) {
	if !st.OwnRemoved {
		return false, false
	}
	_, err := os.Lstat(accountfolder.SignInFileIn(cfg))
	return errors.Is(err, fs.ErrNotExist), err == nil
}

// forgetOwnRemoved takes the mark out once a sign-in file is there again, so that
// a later sign-out leaves _primary listed like any signed-out account. A record
// that cannot be written is tried again at the next look.
func (d *Driver) forgetOwnRemoved() {
	d.accountUse.record.Lock()
	defer d.accountUse.record.Unlock()
	// Looked at again: a remove may have been deleting the file.
	st, err := d.accountsRecord()
	if err != nil || !st.OwnRemoved {
		return
	}
	if _, err := os.Lstat(accountfolder.SignInFileIn(d.accounts.ConfigDir())); err != nil {
		return
	}
	st.OwnRemoved = false
	if err := d.saveAccounts(st); err != nil {
		log.Printf("tmux: accounts: it could not be recorded that the machine's own sign-in is back")
	}
}

// RemoveAccount implements driver.AccountRemover.
func (d *Driver) RemoveAccount(ctx context.Context, id string, req driver.AccountRemoveRequest) (fleet.AccountRemoval, string, error) {
	var none fleet.AccountRemoval
	if !d.buildsClaudeArgv {
		return none, "", d.errAccountsUnsupported()
	}
	if d.store == nil || d.accounts == nil {
		return none, "", &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
			Message: "this machine keeps no account folders, so it removes no account"}
	}
	// A caller that goes away must not stop a remove halfway.
	ctx = context.WithoutCancel(ctx)

	release, err := d.claimSignOut()
	if err != nil {
		return none, "", err
	}
	defer release()
	done, err := d.beginRemove(id)
	if err != nil {
		return none, "", err
	}
	defer done()

	held, err := d.heldAccounts()
	if err != nil {
		return none, "", err
	}
	i := slices.IndexFunc(held, func(a heldAccount) bool { return a.id == id })
	if i < 0 {
		return none, "", &fleet.Error{Kind: fleet.ErrorNotFound, Reason: fleet.ReasonAccountUnknown,
			Machine: d.machine, Message: "this machine holds no account with that id; see the account list"}
	}
	a := held[i]
	if a.folder == "" && !d.signInInFile {
		return none, a.digest, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
			Message: "on this system the machine's own sign-in can be kept in the system's own store, which this " +
				"service does not change, so it is not removed here"}
	}

	bound, err := d.boundSessions(ctx, held, a.id)
	if err != nil {
		return none, a.digest, err
	}
	if len(bound) > 0 {
		return none, a.digest, &fleet.Error{Kind: fleet.ErrorConflict, Reason: fleet.ReasonAccountInUse,
			Machine: d.machine, Sessions: bound,
			Message: "sessions are bound to this account; close them first. Nothing was removed"}
	}

	def, err := d.defaultAccount(held)
	if err != nil {
		return none, a.digest, err
	}
	ids := make([]string, 0, len(held))
	for _, h := range held {
		ids = append(ids, h.id)
	}
	if refusal := req.Check(a.id, a.id == def, ids); refusal != nil {
		refusal.Machine = d.machine
		return none, a.digest, refusal
	}
	out := fleet.AccountRemoval{ID: a.id, Removed: true}
	if !d.signInInFile && a.folder != "" && !accountfolder.SignInStored(a.folder) {
		out.Reason = "the account's folder held no sign-in file; one kept in the system's own store is not removed"
	}
	if err := d.deleteAndRecord(a, req); err != nil {
		return none, a.digest, err
	}
	if req.NewDefault != "" {
		out.Default = req.NewDefault
	} else if a.id != def {
		out.Default = def
	}
	if a.folder == "" {
		out.StillSignedInBy = d.declaredTokens(a)
	}
	return out, a.digest, nil
}

// deleteAndRecord records what takes the removed account's place and deletes its
// sign-in.
func (d *Driver) deleteAndRecord(a heldAccount, req driver.AccountRemoveRequest) error {
	d.accountUse.record.Lock()
	defer d.accountUse.record.Unlock()
	before, err := d.accountsRecord()
	if err != nil {
		return err
	}
	next := before
	switch {
	case req.NoDefault:
		next.Default, next.NoDefault = "", true
	case req.NewDefault != "":
		next.Default, next.NoDefault = req.NewDefault, false
	}
	if a.folder == "" {
		next.OwnRemoved = true
	}

	// The record first: an account whose files are gone must never leave a
	// default behind that a new folder of the same name would take over.
	if err := d.saveAccounts(next); err != nil {
		return err
	}
	if err := d.deleteSignIn(a); err != nil {
		if serr := d.saveAccounts(before); serr != nil {
			log.Printf("tmux: remove account: the record of the default account could not be put back")
		}
		return &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
			Message: "the remove did not finish; read the account list before trying again"}
	}
	return nil
}

// deleteSignIn deletes what the machine stores of account a.
func (d *Driver) deleteSignIn(a heldAccount) error {
	if a.folder != "" {
		err := d.accounts.Remove(a.folder)
		if errors.Is(err, accountfolder.ErrLeftBehind) {
			// The account and its sign-in are gone; the sweep takes the rest.
			log.Printf("tmux: remove account: part of the folder is left and is tried again: %s",
				logtext.Text(bareCause(err), logErrorMax))
			return nil
		}
		return err
	}
	file := accountfolder.SignInFileIn(d.accounts.ConfigDir())
	switch info, err := os.Lstat(file); {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		// Removing a link would leave the sign-in where it points.
		return errors.New("the sign-in file is a link or not a plain file")
	}
	return os.Remove(file)
}

// boundSessions is the sessions bound to account id: the ones the list counts on
// it, and a create on it whose outcome is not known, which may have started one.
func (d *Driver) boundSessions(ctx context.Context, held []heldAccount, id string) ([]fleet.SessionRef, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	rows, err := d.sessionRowsByAccount(ctx, held)
	if err != nil {
		return nil, err
	}
	var out []fleet.SessionRef
	named := map[string]bool{}
	for _, r := range rows[id] {
		named[r.muxName()] = true
		out = append(out, fleet.SessionRef{Machine: d.machine, ID: r.session, Name: r.muxName()})
	}
	for _, a := range d.idem.pendingOn(id) {
		if named[a.Name] {
			continue
		}
		named[a.Name] = true
		ref := fleet.SessionRef{Machine: d.machine, ID: a.SessionID, Name: a.Name}
		if ref.ID == "" {
			ref.ID = a.Name
		}
		out = append(out, ref)
	}
	slices.SortFunc(out, func(a, b fleet.SessionRef) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

var _ driver.AccountRemover = (*Driver)(nil)
