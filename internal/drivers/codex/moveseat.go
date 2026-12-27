package codex

import (
	"errors"
	"os"
	"slices"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
)

// Moving a session to another seat (ADR 901 § 1), for two reasons only: its seat has lost
// its sign-in, or it was not shown that nothing the session started still runs there. The
// other seat is a free one of the same account, always: this is no way round a limit, and
// no way to another account.
//
// The register is the truth of a move. It is written once: the new seat is the session's
// and the old one nobody's, in one step. The old one keeps what was found out about it in
// its own row, because the session's folder tells about the new one from then on.
//
// The second reason costs the account a seat until the machine starts again, and the next
// seat would go the same way: the keeper's folder cannot say "clear" any more in this
// boot. So a session is moved for it once in a boot (movedOff).

var errNoSpareSeat = errors.New("no signed-in home of the account is free")

// spare is a free, signed-in seat of the account, "" for none.
func (r *register) spare(account string) string {
	doc := r.view()
	for _, s := range doc.Seats {
		if s.Account == account && s.State == seatFree && lookAtSignIn(r.seatDir(s.ID)) == signInThere {
			return s.ID
		}
	}
	return ""
}

// movedOff reports whether the session has left a seat in this boot because that was not
// shown clear. Such a seat stays back until the machine starts again.
func (r *register) movedOff(key string) (bool, error) {
	boot, err := keeper.BootID()
	doc := r.view()
	return slices.ContainsFunc(doc.Seats, func(s seatRecord) bool {
		return s.Left == key && s.Tree == treeKept && s.Boot == boot && s.State == seatNotSettled
	}), err
}

// move takes the seat from away from holder and gives it to, which is looked at again: it
// must still be free, of the same account and signed in. lost says that from has lost its
// sign-in.
func (r *register) move(holder, from, to string, lost bool) error {
	boot, err := keeper.BootID()
	if err != nil {
		return err
	}
	return r.update(func(doc *registerDoc) error {
		old, next := doc.seat(from), doc.seat(to)
		if old == nil || holder == "" || old.Holder != holder || old.Tree == treeStarted {
			return &fleet.Error{Kind: fleet.ErrorConflict, Message: "this session cannot leave that signed-in home"}
		}
		if next == nil || next.State != seatFree || next.Account != old.Account || lookAtSignIn(r.seatDir(to)) != signInThere {
			return errNoSpareSeat
		}
		old.Holder, old.Left, old.State = "", holder, seatNotSettled
		if lost {
			old.State = seatSignInRequired
		}
		if old.Boot == "" { // shown clear, and in this boot
			old.Boot = boot
		}
		next.State, next.Holder, next.Tree, next.Boot = seatHeld, holder, treeNone, ""
		return nil
	})
}

// keepLeft writes down that what the session's folder now says cannot be shown clear, for
// the seats it has left as well: a keeper that came late may have run on one of them.
func (r *register) keepLeft(key string) error {
	boot, err := keeper.BootID()
	if err != nil {
		return err
	}
	return r.update(func(doc *registerDoc) error {
		for i := range doc.Seats {
			if s := &doc.Seats[i]; s.Left == key && key != "" && s.Boot == boot {
				s.Tree = treeKept
			}
		}
		return nil
	})
}

// settleLeft settles the seats the session has left, those that are clear: one without
// its sign-in is removed, another one is emptied and free again. The caller knows that no
// keeper of the session can start on them any more.
func (r *register) settleLeft(key string) { r.settle(func(s seatRecord) bool { return s.Left == key }) }

// settle is settleLeft for the seats that were left and that which names.
func (r *register) settle(which func(seatRecord) bool) {
	for _, s := range r.view().Seats {
		if s.Left == "" || !which(s) {
			continue
		}
		if clear, err := s.clear(); err != nil || !clear {
			continue
		}
		r.mu.Lock()
		now := r.doc.seat(s.ID)
		busy := r.emptying[s.ID] || now == nil || now.Left != s.Left
		if !busy {
			r.emptying[s.ID] = true
		}
		r.mu.Unlock()
		if busy {
			continue
		}
		if s.State != seatSignInRequired {
			_ = r.emptyAndFree(s.ID, false) // it logs, and the next start tries again
			continue
		}
		// The folder first: a row without one is dropped at the next start.
		r.removeSeat(s.ID)
		_, err := os.Lstat(r.seatDir(s.ID))
		r.mu.Lock()
		delete(r.emptying, s.ID)
		if errors.Is(err, os.ErrNotExist) {
			err = r.updateLocked(func(doc *registerDoc) error {
				doc.Seats = slices.DeleteFunc(doc.Seats, func(o seatRecord) bool { return o.ID == s.ID })
				return nil
			})
		}
		r.mu.Unlock()
		if err != nil {
			r.logf("codex: signed-in home %s, which has lost its sign-in, could not be taken out of the register: %s", s.ID, logtext.Text(bareCause(err), logMax))
		}
	}
}

// settleAtStart settles what an earlier run of the service left. sessions are the ones
// there are, by key: while one of them has no keeper, an old one of it can still be on
// its way to a seat it has left. In another boot none can.
func (r *register) settleAtStart(sessions map[string]bool) error {
	boot, err := keeper.BootID()
	if err != nil {
		return err
	}
	r.settle(func(s seatRecord) bool { return s.Boot != boot || !sessions[s.Left] })
	return nil
}
