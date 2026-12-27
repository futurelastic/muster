package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// This file is rename for a session whose id is fixed (muster #872, ADR 870):
// the runtime addresses it by an id of its own, so only the name changes. The
// service holds that name (namestore.go), and nothing kept by id — labels,
// holds, waiting messages, the turn limit, credentials — moves.

// maxHeldNameBytes bounds a name the service holds: a longer one could not be
// used as an address.
const maxHeldNameBytes = 512

// fixedIDs reports whether d's sessions keep their ids through a rename.
func fixedIDs(d driver.Driver) bool {
	f, ok := d.(driver.FixedIDHolder)
	return ok && f.FixedIDs()
}

// servedRuntimes is the local runtimes this machine serves, registered or still
// being retried: the ones whose sessions can hold a name.
func (s *Service) servedRuntimes() map[fleet.RuntimeId]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[fleet.RuntimeId]bool, len(s.local))
	for rt := range s.local {
		out[rt] = true
	}
	for rt := range s.retryingRuntimesLocked() {
		out[rt] = true
	}
	return out
}

// badHeldName says why name cannot be held, "" when it can. The name is refused
// as it stands, never cleaned (muster #223's rule).
func badHeldName(name string) string {
	switch {
	case !utf8.ValidString(name):
		return "rename: the name is not valid UTF-8"
	case strings.ContainsFunc(name, unicode.IsControl):
		return "rename: the name holds a control character"
	case len(name) > maxHeldNameBytes:
		return fmt.Sprintf("rename: the name is longer than %d bytes", maxHeldNameBytes)
	}
	return ""
}

func nameInUse(machine fleet.MachineId, name string) *fleet.Error {
	return &fleet.Error{
		Kind:    fleet.ErrorConflict,
		Message: fmt.Sprintf("rename: %q is already in use on this machine", name),
		Machine: machine,
	}
}

// claimMovingName takes name for a rename that moves an id: the runtime that
// makes it sees only its own sessions, so another session's held name and a name
// being created are refused here (muster #872, #926). A refusal is checked again
// after a listing, so a session that has ended does not keep its name. release
// is called when the rename has been recorded, and calls after the first do
// nothing.
func (svc *Service) claimMovingName(ctx context.Context, req fleet.Request, rt fleet.RuntimeId, id, name string) (release func(), ok bool) {
	self := labelKey{rt, id}
	call := svc.history.newClaimCall()
	if !svc.history.claimForRename(call, self, name, svc.servedRuntimes()) {
		// An error leaves the record as it was, and the name stays refused.
		_, _ = svc.ListSessions(ctx, req, ScopeLocal, driver.ListFilter{}, 0)
		if !svc.history.claimForRename(call, self, name, svc.servedRuntimes()) {
			return nil, false
		}
	}
	var once sync.Once
	return func() { once.Do(func() { svc.history.endNameClaim("", call, claimFailed) }) }, true
}

// renameFixed serves a rename of a local session whose id is fixed. The driver's
// Rename is not called: there is no handle to move.
func (svc *Service) renameFixed(ctx context.Context, w http.ResponseWriter, req fleet.Request, a *addressed, name string, deadline time.Duration) {
	machine := fleet.MachineId(a.Target.Ref.Machine)
	d, rt, id := a.Target.Driver, a.Target.Runtime, a.Target.Ref.ID
	if why := badHeldName(name); why != "" {
		writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: why, Machine: machine})
		return
	}
	began := svc.history.now()

	// An unfiltered listing first: it ends the records of sessions that are gone,
	// so their names are not reported taken, and it is where startedAt is.
	col, err := svc.ListSessions(ctx, req, ScopeLocal, driver.ListFilter{}, 0)
	if err != nil {
		writeDriverError(w, machine, deadline, err)
		return
	}
	var live *fleet.Session
	for _, s := range col.Items() {
		if s.ID == id && s.Runtime == rt {
			s := s
			live = &s
			break
		}
	}
	ref := fleet.SessionRef{Machine: machine, ID: id}
	if live == nil {
		state, err := d.State(ctx, req, ref)
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		if state.Status == fleet.StatusDead {
			writeError(w, &fleet.Error{Kind: fleet.ErrorNotFound, Message: "no such session", Machine: machine})
			return
		}
		live = &fleet.Session{SessionRef: ref, Runtime: rt, State: state}
	}
	if want := req.Expect.StartedAt; want != nil && !startedAtMatches(want, live.StartedAt) {
		msg := "startedAt disagrees with the live session: it has been replaced since you looked (§5.4)"
		if live.StartedAt == nil {
			msg = "startedAt was supplied and this session's start time is unknown, so the rename cannot be corroborated (§5.4)"
		}
		writeError(w, &fleet.Error{Kind: fleet.ErrorConflict, Message: msg, Machine: machine})
		return
	}

	previous, changed, back, err := svc.history.setName(rt, *live, name, svc.servedRuntimes(), began)
	switch {
	case errors.Is(err, errNameInUse):
		writeError(w, nameInUse(machine, name))
		return
	case errors.Is(err, errRenameEnded):
		writeError(w, &fleet.Error{Kind: fleet.ErrorNotFound, Message: "no such session", Machine: machine})
		return
	case errors.Is(err, errRenameRunGone):
		writeError(w, &fleet.Error{Kind: fleet.ErrorConflict, Message: "the session was replaced during the rename (§5.4)", Machine: machine})
		return
	case err != nil:
		writeDriverError(w, machine, deadline, err)
		return
	}
	svc.restoreLabels(back)
	// Announced before the title is synced, as for a rename that moves the id
	// (muster #222).
	if changed {
		svc.publishFixedRename(machine, id, name, previous, live.StartedAt)
	}
	title := syncTitle(ctx, d, req, fleet.SessionRef{Machine: machine, ID: id, Name: name})
	writeJSON(w, http.StatusAccepted, fleet.RenameAck{Accepted: true, ID: id, Title: title})
}
