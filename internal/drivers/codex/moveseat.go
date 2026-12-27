package codex

import (
	"context"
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
// Each reason has a limit of its own, or one session could take every seat of its account.
//
//   - Not shown clear costs the account a seat until the machine starts again, and the next
//     seat would go the same way: the keeper's folder cannot say "clear" any more in this
//     boot. So a session is moved for it once in a boot (movedOff).
//   - A sign-in that is lost costs the account the seat for good, and what says so can be
//     wrong for every seat of the account. So a session is moved for it once, and again
//     only after a person has signed in a seat of the account (lostMove).
//
// A move for both reasons needs both, and counts for both (Driver.another).

// lostMove is a session's newest move after a lost sign-in. It is in the session's record,
// written before the register moves the session: while the session is still on From, the
// move did not come about.
type lostMove struct {
	From string `json:"from"`
	// Seats are the ones the account had then. A person has signed one in since when it has
	// another.
	Seats []string `json:"seats"`
}

// spent reports whether the session has had its move, on the seat it holds now.
func (m *lostMove) spent(doc *registerDoc, on seatRecord) bool {
	return m != nil && m.From != on.ID && !slices.ContainsFunc(doc.Seats, func(s seatRecord) bool {
		return s.Account == on.Account && !slices.Contains(m.Seats, s.ID)
	})
}

func seatsOf(doc *registerDoc, account string) (ids []string) {
	for _, s := range doc.Seats {
		if s.Account == account {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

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

// movedOff reports whether the session has left a seat in this boot that was not shown
// clear, whether or not that one has lost its sign-in too. Such a seat stays back until
// the machine starts again, or until the system shows it clear.
func (r *register) movedOff(key string) (bool, error) {
	boot, err := keeper.BootID()
	doc := r.view()
	return slices.ContainsFunc(doc.Seats, func(s seatRecord) bool {
		return s.Left == key && s.Tree == treeKept && s.Boot == boot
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
		next.State, next.Holder, next.Tree, next.Boot, next.Label = seatHeld, holder, treeNone, "", ""
		return nil
	})
}

// keepLeft writes down that what the session's folder now says cannot be shown clear, for
// the seats it has left as well: a keeper that came late may have run on one of them. One
// with a label is asked about by it (askLeft).
func (r *register) keepLeft(key string) error {
	boot, err := keeper.BootID()
	if err != nil {
		return err
	}
	return r.update(func(doc *registerDoc) error {
		for i := range doc.Seats {
			if s := &doc.Seats[i]; s.Left == key && key != "" && s.Boot == boot && s.Label == "" {
				s.Tree = treeKept
			}
		}
		return nil
	})
}

// askLeft is keepLeft where the seats have labels: each has its own, so each is asked for
// itself, and what still carries one is stopped.
func (r *register) askLeft(key string) error {
	for _, s := range r.view().Seats {
		if s.Left != key || s.Label == "" {
			continue
		}
		clear, err := r.shownClear(s)
		if err != nil {
			return err
		}
		if err := r.markLeft(s, clear); err != nil {
			return err
		}
	}
	return nil
}

// markLeft writes down what was found out about a seat that was left.
func (r *register) markLeft(was seatRecord, clear bool) error {
	return r.update(func(doc *registerDoc) error {
		if s := doc.seat(was.ID); s != nil && s.Left == was.Left {
			if s.Tree = treeKept; clear {
				s.Tree = treeClear
			}
		}
		return nil
	})
}

// settleLeft settles the seats the session has left, those that are clear: one without
// its sign-in is removed, another one is emptied and free again. The caller knows that no
// keeper of the session can start on them any more. What ctx stops is done the next time.
func (r *register) settleLeft(ctx context.Context, key string) {
	r.settle(ctx, func(s seatRecord) bool { return s.Left == key })
}

// settle is settleLeft for the seats that were left and that which names. The seats before
// one can take long, so which is asked about its row as it is when its turn comes. It is
// asked under the register's lock.
func (r *register) settle(ctx context.Context, which func(seatRecord) bool) {
	for _, listed := range r.view().Seats {
		if ctx.Err() != nil {
			return
		}
		if s, ok := r.startSettling(listed.ID, which); ok {
			r.settleOne(ctx, s)
		}
	}
}

// startSettling puts the seat into emptying and returns its row, if it is one to settle.
func (r *register) startSettling(id string, which func(seatRecord) bool) (seatRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.doc.seat(id)
	if s == nil || s.Left == "" || r.emptying[id] || !which(*s) {
		return seatRecord{}, false
	}
	r.emptying[id] = true
	return *s, true
}

// stillLeftAs reports whether a seat that was left can be given on, now that it is
// emptied: its row is the one that was judged, and nothing has been found out since that
// keeps the seat back. If not, the row stays, and a later pass judges it again.
func (r *registerDoc) stillLeftAs(was seatRecord) (bool, error) {
	s := r.seat(was.ID)
	if s == nil || s.Left != was.Left || s.State != was.State || s.Boot != was.Boot || s.Label != was.Label {
		return false, nil
	}
	return s.clear()
}

// settleOne is settle for one seat, which the caller has put into emptying. s is its row
// as it was then.
func (r *register) settleOne(ctx context.Context, s seatRecord) {
	done := func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.emptying, s.ID)
	}
	clear, err := r.shownClear(s)
	if s.Label != "" && err == nil {
		err = r.markLeft(s, clear)
	}
	if err != nil || !clear {
		done()
		return
	}
	if s.State != seatSignInRequired {
		_ = r.emptyAndFree(ctx, s, false) // it logs, and the next start tries again
		return
	}
	defer done()
	// The folder first: a row without one is dropped at the next start.
	r.removeSeat(ctx, s.ID)
	if _, err = os.Lstat(r.seatDir(s.ID)); errors.Is(err, os.ErrNotExist) {
		err = r.update(func(doc *registerDoc) error {
			same, err := doc.stillLeftAs(s)
			if same {
				doc.Seats = slices.DeleteFunc(doc.Seats, func(o seatRecord) bool { return o.ID == s.ID })
			}
			return err
		})
	}
	if err != nil {
		r.logf("codex: signed-in home %s, which has lost its sign-in, could not be taken out of the register: %s", s.ID, logtext.Text(bareCause(err), logMax))
	}
}

// settleAtStart returns what settles the seats an earlier run of the service left, which
// can take long. sessions are the ones there are, by key: while one of them has no keeper,
// an old one of it can still be on its way to a seat it has left. In another boot none can.
// It is called before there can be a new session: a seat that one leaves is its own to settle.
func (r *register) settleAtStart(sessions map[string]bool) (settle func(context.Context), err error) {
	boot, err := keeper.BootID()
	gone := map[string]bool{} // the sessions that left a seat and are no more
	for _, s := range r.view().Seats {
		if s.Left != "" && !sessions[s.Left] {
			gone[s.Left] = true
		}
	}
	return func(ctx context.Context) {
		r.settle(ctx, func(s seatRecord) bool { return s.Boot != boot || gone[s.Left] })
	}, err
}
