package service

import (
	"errors"
	"time"

	fleet "github.com/futurelastic/muster"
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
// now, as its id or as its current name. A name a session only used to have is
// not taken (ADR 870).
func (h *historyStore) nameTakenLocked(self labelKey, name string, served map[fleet.RuntimeId]bool) bool {
	for k, r := range h.seen {
		if k != self && served[k.runtime] && (k.id == name || r.Name == name) {
			return true
		}
	}
	return false
}

// heldByOther reports whether a session other than self has name as a name this
// service holds. It is what a rename that moves an id checks: the runtime that
// makes that rename cannot see such a name.
func (h *historyStore) heldByOther(self labelKey, name string, served map[fleet.RuntimeId]bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, r := range h.seen {
		if k != self && served[k.runtime] && r.NameHeld && r.Name == name {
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
