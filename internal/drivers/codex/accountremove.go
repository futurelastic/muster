package codex

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
)

// Removing an account of this runtime (muster #796): every seat of it, its
// sign-in first. No sign-out is run, so nothing is revoked at the provider.
//
// The register's lock keeps a create apart: a seat is taken and the account is
// removed under it. A sign-in could add a seat to the account afterwards, so
// none runs beside a remove.

// accountHeld is what removeAccount answers when sessions hold seats of the
// account: the holders' keys.
type accountHeld struct{ holders []string }

func (accountHeld) Error() string { return "sessions hold signed-in homes of this account" }

// removeAccount takes account id and its seats out of the register, their
// sign-in files deleted first, and answers the seats' ids, whose folders the
// caller removes, and the default account afterwards.
func (r *register) removeAccount(id string, req driver.AccountRemoveRequest) (seats []string, def string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	err = r.updateLocked(func(doc *registerDoc) error {
		if doc.account(id) == nil {
			return &fleet.Error{Kind: fleet.ErrorNotFound, Reason: fleet.ReasonAccountUnknown,
				Message: "this machine holds no account with that id; see the account list"}
		}
		var holders []string
		unsettled := false
		for _, s := range doc.Seats {
			switch {
			case s.Account != id:
			case s.Holder != "":
				holders = append(holders, s.Holder)
			case s.State == seatNotSettled || r.emptying[s.ID]:
				unsettled = true
			}
		}
		if len(holders) > 0 {
			return accountHeld{holders}
		}
		if unsettled {
			return &fleet.Error{Kind: fleet.ErrorConflict, Retryable: true,
				Message: "a signed-in home of this account is kept back until nothing of its last session can run there, " +
					"so the account is not removed; restart the service, or this machine, and try again"}
		}
		was := doc.defaultAccount()
		held := make([]string, 0, len(doc.Accounts))
		for _, a := range doc.Accounts {
			held = append(held, a.ID)
		}
		if refusal := req.Check(id, id == was, held); refusal != nil {
			return refusal
		}
		for _, s := range doc.Seats {
			if s.Account != id {
				continue
			}
			if err := deleteSignIn(r.seatDir(s.ID)); err != nil {
				r.logf("codex: a stored sign-in could not be deleted: %s", logtext.Text(bareCause(err), logMax))
				return &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true,
					Message: "a stored sign-in of the account could not be deleted, so it is still listed; try again"}
			}
			seats = append(seats, s.ID)
		}
		switch {
		case req.NoDefault:
			doc.Default, doc.NoDefault = "", true
		case req.NewDefault != "":
			doc.Default, doc.NoDefault = req.NewDefault, false
		default:
			// Written down, so that the default does not move with the count.
			doc.Default = was
		}
		def = doc.Default
		doc.Seats = slices.DeleteFunc(doc.Seats, func(s seatRecord) bool { return s.Account == id })
		doc.Accounts = slices.DeleteFunc(doc.Accounts, func(a accountRecord) bool { return a.ID == id })
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return seats, def, nil
}

// deleteSignIn deletes the sign-in file of the seat at dir. A CODEX_HOME that
// is not the seat's own folder is left alone: what is behind it is not this
// seat's.
func deleteSignIn(dir string) error {
	home, err := os.Lstat(filepath.Join(dir, codexName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !home.IsDir():
		return nil
	}
	if err := os.Remove(filepath.Join(dir, codexName, signInName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// RemoveAccount implements driver.AccountRemover. The id is the account's
// opaque digest already.
func (d *Driver) RemoveAccount(_ context.Context, id string, req driver.AccountRemoveRequest) (fleet.AccountRemoval, string, error) {
	var none fleet.AccountRemoval
	d.mu.Lock()
	switch {
	case d.closed:
		d.mu.Unlock()
		return none, "", d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	case d.removing:
		d.mu.Unlock()
		return none, "", d.fail(fleet.ErrorConflict, true, "an account is already being removed; try again")
	case d.attempt != nil && !d.attempt.settled:
		d.mu.Unlock()
		return none, "", d.fail(fleet.ErrorConflict, true,
			"a sign-in is in progress; finish it or let it expire, then try again")
	}
	d.removing = true
	d.wg.Add(1)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.removing = false
		d.mu.Unlock()
		d.wg.Done()
	}()

	defer d.keepSeats()() // a read of the models is no session of the account
	digest := ""
	if doc := d.seats.view(); doc.account(id) != nil {
		digest = id
	}
	seats, def, err := d.seats.removeAccount(id, req)
	var held accountHeld
	if errors.As(err, &held) {
		return none, digest, &fleet.Error{Kind: fleet.ErrorConflict, Reason: fleet.ReasonAccountInUse,
			Machine: d.machine, Sessions: d.holderRefs(held.holders),
			Message: "sessions are bound to this account; close them first. Nothing was removed"}
	}
	if err != nil {
		var fe *fleet.Error
		if errors.As(err, &fe) {
			out := *fe
			out.Machine = d.machine
			return none, digest, &out
		}
		return none, digest, err
	}
	for _, seat := range seats {
		// One that cannot be removed holds no sign-in any more and is in no
		// register, so the next start takes it.
		d.seats.removeSeat(context.WithoutCancel(d.ctx), seat)
	}
	return fleet.AccountRemoval{ID: id, Removed: true, Default: def}, digest, nil
}

// holderRefs names the sessions that hold seats under these keys. One whose
// create has not finished is named from its record, and one with no record by
// its key: a holder is never left out.
func (d *Driver) holderRefs(keys []string) []fleet.SessionRef {
	d.mu.Lock()
	live := make([]*session, 0, len(d.sessions))
	for _, s := range d.sessions {
		live = append(live, s)
	}
	d.mu.Unlock()
	out := make([]fleet.SessionRef, 0, len(keys))
	for _, key := range keys {
		var rec record
		if i := slices.IndexFunc(live, func(s *session) bool { return s.key == key }); i >= 0 {
			rec = live[i].record()
		} else if _, err := d.records.Load(key, &rec); err != nil {
			rec = record{}
		}
		ref := d.refTo(rec)
		if ref.ID == "" {
			ref.ID = ref.Name
		}
		if ref.ID == "" {
			ref.ID = key
		}
		out = append(out, ref)
	}
	slices.SortFunc(out, func(a, b fleet.SessionRef) int { return strings.Compare(a.ID, b.ID) })
	return out
}

var _ driver.AccountRemover = (*Driver)(nil)
