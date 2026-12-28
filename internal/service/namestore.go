package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// This file is the part of the history store that keeps a name the service holds
// itself (muster #872): the name of a session whose id is fixed.

var (
	errNameInUse     = errors.New("name already in use")
	errRenameEnded   = errors.New("session ended before the rename")
	errRenameRunGone = errors.New("id holds another run")
)

// setName gives the run listed as live the name to, and holds it from now on.
// The in-use check and the write are one step under the lock, so two renames to
// one name cannot both win. served is the runtimes this machine serves: a record
// of any other names no session that can be addressed. began is when the rename
// started: a run whose end was recorded after that is not brought back.
//
// previous is the name the run had ("" when it had none); changed is false when
// it already had to. back is non-nil when a run recorded as ended turned out to
// be live, for the caller to restore its labels.
func (h *historyStore) setName(rt fleet.RuntimeId, live fleet.Session, to string, served map[fleet.RuntimeId]bool, began time.Time) (previous string, changed bool, back *revivedRun, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	k := labelKey{rt, live.ID}
	r, ok := h.seen[k]
	current := live.Name
	if ok {
		if !sameRun(r, live.StartedAt, time.Time{}) {
			return "", false, nil, errRenameRunGone
		}
		current = r.Name
	}
	// Keeping the name it already has takes nothing from anybody.
	if to != current && h.nameTakenLocked(k, to, served) {
		return "", false, nil, errNameInUse
	}
	if !ok {
		v, rv := h.afterEndLocked(k, live.StartedAt, began, began, now)
		if v == endIgnore {
			return "", false, nil, errRenameEnded
		}
		back = rv
		if h.seen[k] == nil {
			h.sightLocked(rt, live, now)
		}
		r = h.seen[k]
	}
	previous = r.Name
	r.Name, r.NameHeld = to, true
	if previous != to {
		r.pushPrevious(previous)
		changed = true
	}
	h.saveLocked(now)
	return previous, changed, back, nil
}

// nameTakenLocked reports whether a live session other than self answers to name
// now, as its id or as its current name, or whether a create or a rename in
// progress has claimed it. A name a session only used to have is not taken
// (ADR 870).
func (h *historyStore) nameTakenLocked(self labelKey, name string, served map[fleet.RuntimeId]bool) bool {
	if h.reservedLocked(name, "") {
		return true
	}
	for k, r := range h.seen {
		if k != self && served[k.runtime] && (k.id == name || r.Name == name) {
			return true
		}
	}
	return false
}

// heldName is the name this service holds for a session, for a frame a driver
// made with its own idea of the name. An ended run's kept record answers too: its
// close frame can arrive after the record moved there.
func (h *historyStore) heldName(rt fleet.RuntimeId, id string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := labelKey{rt, id}
	if r, ok := h.seen[k]; ok {
		return r.Name, r.NameHeld
	}
	if list := h.ended[k]; len(list) > 0 {
		e := list[len(list)-1]
		return e.Name, e.NameHeld
	}
	return "", false
}

// unknownNameHold is how long a create whose outcome was never learned keeps its
// name (muster #926): its session may still appear, and its retry asks for the
// same name again.
const unknownNameHold = 10 * time.Minute

// nameReservation is a name claimed by a call that has not finished, or kept for
// a retry of one whose outcome is unknown.
type nameReservation struct {
	// owner is what may claim the name again: a retry of the same create.
	owner string
	// call is the call that claimed it, and the only one that ends it.
	call uint64
	// until is when a kept name is let go; zero while the call runs.
	until time.Time
}

// reservedLocked reports whether name is claimed by an owner other than owner.
// An owner of "" owns none, so every reservation counts.
func (h *historyStore) reservedLocked(name, owner string) bool {
	r, ok := h.reserved[name]
	if !ok {
		return false
	}
	if !r.until.IsZero() && !h.now().Before(r.until) {
		delete(h.reserved, name)
		return false
	}
	return r.owner != owner
}

// takenForCreateLocked reports whether a create on rt may not take name: another
// call has claimed it, or a live session answers to it. A runtime whose ids move
// is not held to its own sessions here: its driver lists them itself, and a
// record of one that has ended would number a name that is free.
func (h *historyStore) takenForCreateLocked(owner string, rt fleet.RuntimeId, fixed bool, name string, served map[fleet.RuntimeId]bool) bool {
	if h.reservedLocked(name, owner) {
		return true
	}
	for k, r := range h.seen {
		if served[k.runtime] && (fixed || k.runtime != rt) && (k.id == name || r.Name == name) {
			return true
		}
	}
	return false
}

// newClaimCall numbers one call that will claim names.
func (h *historyStore) newClaimCall() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.claimCalls++
	return h.claimCalls
}

// claimForCreate takes name for a create, when takenForCreateLocked says it may.
// Checking and taking are one step, so two creates cannot take one name.
func (h *historyStore) claimForCreate(owner string, call uint64, rt fleet.RuntimeId, fixed bool, name string, served map[fleet.RuntimeId]bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.takenForCreateLocked(owner, rt, fixed, name, served) {
		return false
	}
	h.reserved[name] = nameReservation{owner: owner, call: call}
	return true
}

// claimForRename takes name for a rename that moves an id, so that no create or
// fixed rename takes it while the runtime makes the move. Such a runtime refuses
// its own sessions' names itself, so only held names and claims are looked at.
func (h *historyStore) claimForRename(call uint64, self labelKey, name string, served map[fleet.RuntimeId]bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reservedLocked(name, "") {
		return false
	}
	for k, r := range h.seen {
		if k != self && served[k.runtime] && r.NameHeld && r.Name == name {
			return false
		}
	}
	h.reserved[name] = nameReservation{owner: fmt.Sprintf("rename/%d", call), call: call}
	return true
}

// nameClaimEnd is what becomes of the names one call claimed.
type nameClaimEnd int

const (
	// claimDone: the session is recorded, so its record holds the name. A name
	// an earlier attempt of the same create left behind is let go too.
	claimDone nameClaimEnd = iota
	// claimFailed: no session was made under them.
	claimFailed
	// claimUnknown: a session may still appear under them.
	claimUnknown
)

func (h *historyStore) endNameClaim(owner string, call uint64, end nameClaimEnd) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, r := range h.reserved {
		switch {
		case r.call == call && end == claimUnknown:
			r.until = h.now().Add(unknownNameHold)
			h.reserved[name] = r
		case r.call == call,
			end == claimDone && r.owner == owner && !r.until.IsZero(),
			// Every expired name goes here, asked about again or not.
			!r.until.IsZero() && !h.now().Before(r.until):
			delete(h.reserved, name)
		}
	}
}

// createNameListTimeout bounds the listing a create makes to find out whether a
// session that seems to hold its name has ended.
const createNameListTimeout = 2 * time.Second

// beginCreateName puts on a local create's context the claim its driver asks
// before it uses a name (muster #926), so the create is numbered around a name
// another live session answers to. owner names the create across its retries.
//
// end is called with the driver's error once the session, if any, is recorded.
// Calls after the first do nothing.
func (s *Service) beginCreateName(ctx context.Context, req fleet.Request, d driver.Driver, rt fleet.RuntimeId, owner string, spec fleet.SessionSpec) (context.Context, func(error)) {
	served, fixed := s.servedRuntimes(), fixedIDs(d)
	call := s.history.newClaimCall()
	taken := func(name string) bool {
		s.history.mu.Lock()
		defer s.history.mu.Unlock()
		return s.history.takenForCreateLocked(owner, rt, fixed, name, served)
	}
	if spec.Name != "" && (taken(spec.Name) || taken(spec.Name+spec.Marker)) {
		// A session that has ended must not keep its name: the listing ends its
		// record. When it fails the name is only numbered, so the error is left.
		lctx, cancel := context.WithTimeout(ctx, createNameListTimeout)
		_, _ = s.ListSessions(lctx, req, ScopeLocal, driver.ListFilter{}, 0)
		cancel()
	}
	ctx = driver.WithNameClaim(ctx, func(name string) bool {
		return s.history.claimForCreate(owner, call, rt, fixed, name, served)
	})
	var once sync.Once
	return ctx, func(err error) {
		once.Do(func() {
			end := claimDone
			var fe *fleet.Error
			switch {
			case errors.As(err, &fe) && fe.Reason == fleet.ReasonCreateOutcomeUnknown:
				end = claimUnknown
			case err != nil:
				end = claimFailed
			}
			s.history.endNameClaim(owner, call, end)
		})
	}
}

// stampHeldName puts the name this service holds on a local driver's frame about
// one session. session.created is described whole where it is published.
func (s *Service) stampHeldName(rt fleet.RuntimeId, ev fleet.Event) fleet.Event {
	stamp := func(ref *fleet.SessionRef) {
		if name, held := s.history.heldName(rt, ref.ID); held {
			ref.Name = name
		}
	}
	switch p := ev.Payload.(type) {
	case fleet.SessionStatePayload:
		stamp(&p.Ref)
		ev.Payload = p
	case fleet.SessionRecordPayload:
		stamp(&p.Ref)
		ev.Payload = p
	}
	return ev
}
