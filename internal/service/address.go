package service

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// This file is the resolver for a session addressed by (machine, address,
// runtimeHint) where address is an id, then a current name, then a name the
// session held earlier in its open run (muster #871). It replaces the
// driver-only answer of the older resolveSessionDriver: resolveSession returns
// the SESSION it found, so every later check, record and driver call uses
// target.Ref.ID and never the string in the path.
//
// resolveSessionDriver survives as the exact-id wrapper (Names off) that create
// and the internal callers keep — a hold, a wait or a relaunch must never be
// re-pointed by an earlier name.

// sessionAnswer is what one local runtime answered about the addressed id when
// probeHolders asked it. It is the read a name is confirmed live with, and the
// read handleGetSession reuses instead of reading again.
//
//   - FromState false: the driver is a driver.SessionReader and Read is its own
//     one-pass answer (Session non-nil = live, Session nil + err nil = `dead`,
//     Also = the other ids asked for).
//   - FromState true: the driver has no SessionReader, so Read.State is its
//     State() answer for the addressed id and Err its error. It says nothing
//     about the `also` ids; a match under such a driver is confirmed with a
//     State() of the match id directly (matchLive).
type sessionAnswer struct {
	Read      driver.SessionRead
	Err       error
	FromState bool
}

// deadAnswer reports that a read proves the addressed id has ended (as opposed
// to never having been seen, or a failed read). A zero sessionAnswer — a driver
// that answered by its own record or a cheap probe, with no read — is not dead.
func deadAnswer(a sessionAnswer) bool {
	return a.Err == nil && a.Read.Session == nil && a.Read.State.Status == fleet.StatusDead
}

// answerPtr returns a pointer to a copy of a, so a sessionTarget can carry the
// read without aliasing the probe map.
func answerPtr(a sessionAnswer) *sessionAnswer { return &a }

// sessionTarget is the session an address resolved to. Ref is the session
// found — for a peer, the caller's own string, since a relay resolves nothing.
type sessionTarget struct {
	Driver  driver.Driver
	Runtime fleet.RuntimeId
	Via     runtimeResolution
	Ref     fleet.SessionRef
	// OldName is true when the address resolved through a name the session
	// held earlier, not its current name. It is what the refusing verbs and
	// the Fleet-Name-Moved header branch on.
	OldName bool
	// read is the read the resolver already made for Driver, when it made one.
	read *sessionAnswer
}

// addressQuery is one call to the resolver.
type addressQuery struct {
	Machine  fleet.MachineId
	Address  string
	Runtime  fleet.RuntimeId
	Deadline time.Duration
	// Names turns on resolution by current and earlier name. It is false for a
	// caller that may not see the session by name (see namesVisible) and for
	// every internal caller (the exact-id wrapper leaves it false).
	Names bool
}

// resolveSession finds the session an address names, in order: a peer, the
// hinted runtime, the only runtime, or existence across every local runtime;
// and, when Names is set, the sessions this machine's own name history says the
// address names.
//
// The no-match path is exactly the older resolveSessionDriver's: no existence
// check is added for a hinted or single runtime, so polls for absent ids cost
// what they always did.
func (s *Service) resolveSession(ctx context.Context, req fleet.Request, q addressQuery) (sessionTarget, *fleet.Error) {
	if q.Machine != s.self && q.Machine != "" {
		s.mu.RLock()
		d, ok := s.peers[q.Machine]
		s.mu.RUnlock()
		if !ok {
			return sessionTarget{}, &fleet.Error{Kind: fleet.ErrorNotFound, Message: "unknown machine", Machine: q.Machine}
		}
		return sessionTarget{
			Driver:  d,
			Runtime: "",
			Via:     resolvedPeer,
			Ref:     fleet.SessionRef{Machine: q.Machine, ID: q.Address},
		}, nil
	}

	s.mu.RLock()
	if q.Runtime != "" {
		d, ok := s.local[q.Runtime]
		u, down := s.unavailable[q.Runtime]
		s.mu.RUnlock()
		if !ok {
			if down {
				// Enabled, and not usable right now: say so, rather than the
				// "unknown runtime" an id nobody configured gets (muster #297).
				return sessionTarget{}, unavailableError(q.Machine, q.Runtime, u)
			}
			return sessionTarget{}, &fleet.Error{Kind: fleet.ErrorNotFound, Message: "unknown runtime", Machine: q.Machine}
		}
		scope := map[fleet.RuntimeId]driver.Driver{q.Runtime: d}
		return s.resolveWithin(ctx, req, q, scope, nil, q.Runtime, resolvedExplicit)
	}

	// Snapshot under the lock, then release it before any driver call — a
	// probe below may reach a real substrate, and holding this mutex across
	// that would block every other registration and lookup for as long as
	// the slowest candidate driver takes to answer.
	local := make(map[fleet.RuntimeId]driver.Driver, len(s.local))
	for rt, d := range s.local {
		local[rt] = d
	}
	defaultRuntime := s.defaultRuntime
	// Enabled runtimes still being retried count as candidates (muster #297):
	// they cannot be asked and cannot be routed to yet, but routing as if they
	// did not exist would send every create to the one that happens to be up,
	// and move bare ids elsewhere the moment the late runtime answers.
	pending := s.retryingRuntimesLocked()
	s.mu.RUnlock()

	switch {
	case len(local) == 0 && len(pending) == 0:
		return sessionTarget{}, &fleet.Error{Kind: fleet.ErrorNotFound, Message: "no local drivers registered", Machine: q.Machine}
	case len(local) == 1 && len(pending) == 0:
		for rt := range local {
			return s.resolveWithin(ctx, req, q, local, nil, rt, resolvedSole)
		}
	case len(local) == 0:
		for rt, u := range pending {
			return sessionTarget{}, unavailableError(q.Machine, rt, u)
		}
	}

	// More than one local driver, and the caller named none. A nonempty id
	// means an existing session is being addressed, so it is resolved
	// existence-first before the default is ever consulted. reads holds the
	// probe's answer for the default runtime, carried into defaultTarget so a
	// GET does not read the same absent id twice (muster #876).
	var reads map[fleet.RuntimeId]sessionAnswer
	if q.Address != "" {
		matches := s.nameMatches(ctx, q, local)
		if len(matches) > 0 {
			return s.resolveByName(ctx, req, q, local, pending, matches, "")
		}
		var holders, inconclusive map[fleet.RuntimeId]driver.Driver
		holders, inconclusive, reads = s.probeHolders(ctx, req, local, q.Address, nil, q.Deadline)
		for rt := range pending {
			// Cannot be asked: not evidence of absence (§7.1a guardrail 3).
			inconclusive[rt] = nil
		}
		switch {
		case len(holders) == 1:
			for rt, d := range holders {
				return sessionTarget{Driver: d, Runtime: rt, Via: resolvedExistence,
					Ref:  fleet.SessionRef{Machine: s.self, ID: q.Address},
					read: answerPtr(reads[rt])}, nil
			}
		case len(holders) > 1:
			return sessionTarget{}, &fleet.Error{
				Kind: fleet.ErrorInvalid,
				Message: "session id is present under more than one local runtime (" +
					strings.Join(runtimeNames(holders), ", ") +
					"); pass ?runtime= to disambiguate (§5.4)",
				Machine: q.Machine,
			}
		case len(inconclusive) > 0:
			return sessionTarget{}, &fleet.Error{
				Kind: fleet.ErrorInvalid,
				Message: "more than one local runtime is registered and existence could not be " +
					"confirmed against all of them (" + strings.Join(runtimeNames(inconclusive), ", ") +
					"); pass ?runtime= to disambiguate (api-http.md §3.3)",
				Machine: q.Machine,
			}
			// else: confirmed absent from every local driver — a genuine
			// miss, falls through to the same handling create's own
			// ambiguous case gets, below.
		}
	}

	return s.defaultTarget(q, local, pending, defaultRuntime, reads)
}

// resolveWithin resolves an address when exactly one driver is already chosen
// (a hinted runtime, or the only one). With no name match it returns that
// driver directly, exactly as the older resolver did; with a match it resolves
// the name within that one driver's scope.
func (s *Service) resolveWithin(ctx context.Context, req fleet.Request, q addressQuery, scope map[fleet.RuntimeId]driver.Driver, pending map[fleet.RuntimeId]unavailableRuntime, exactRT fleet.RuntimeId, viaExact runtimeResolution) (sessionTarget, *fleet.Error) {
	if q.Address != "" {
		if matches := s.nameMatches(ctx, q, scope); len(matches) > 0 {
			return s.resolveByName(ctx, req, q, scope, pending, matches, viaExact)
		}
	}
	for _, d := range scope {
		return sessionTarget{Driver: d, Runtime: exactRT, Via: viaExact,
			Ref: fleet.SessionRef{Machine: s.self, ID: q.Address}}, nil
	}
	// Unreachable: the caller only builds a nonempty scope.
	return sessionTarget{}, &fleet.Error{Kind: fleet.ErrorNotFound, Message: "no local drivers registered", Machine: q.Machine}
}

// resolveByName confirms the live sessions an address names and picks one. The
// id itself wins when it is held live; several runtimes holding it, or a
// runtime that could not be asked, refuse as they always did. Otherwise the
// current-name tier is preferred to the earlier-name tier, and one live session
// in a tier resolves to it.
func (s *Service) resolveByName(ctx context.Context, req fleet.Request, q addressQuery, scope map[fleet.RuntimeId]driver.Driver, pending map[fleet.RuntimeId]unavailableRuntime, matches []nameMatch, viaExact runtimeResolution) (sessionTarget, *fleet.Error) {
	also := make([]string, 0, len(matches))
	for _, m := range matches {
		also = append(also, m.Ref.ID)
	}
	holders, inconclusive, reads := s.probeHolders(ctx, req, scope, q.Address, also, q.Deadline)
	for rt := range pending {
		inconclusive[rt] = nil
	}

	// The addressed id, held live, is the caller's first and strongest key.
	var liveID []fleet.RuntimeId
	for rt := range holders {
		if !deadAnswer(reads[rt]) {
			liveID = append(liveID, rt)
		}
	}
	switch {
	case len(liveID) == 1:
		rt := liveID[0]
		return sessionTarget{Driver: scope[rt], Runtime: rt, Via: viaOr(viaExact, resolvedExistence),
			Ref: fleet.SessionRef{Machine: s.self, ID: q.Address}, read: answerPtr(reads[rt])}, nil
	case len(liveID) > 1:
		return sessionTarget{}, &fleet.Error{
			Kind: fleet.ErrorInvalid,
			Message: "session id is present under more than one local runtime (" +
				strings.Join(runtimeNames(subset(scope, liveID)), ", ") +
				"); pass ?runtime= to disambiguate (§5.4)",
			Machine: q.Machine,
		}
	}
	if len(inconclusive) > 0 {
		return sessionTarget{}, &fleet.Error{
			Kind: fleet.ErrorInvalid,
			Message: "more than one local runtime is registered and existence could not be " +
				"confirmed against all of them (" + strings.Join(runtimeNames(inconclusive), ", ") +
				"); pass ?runtime= to disambiguate (api-http.md §3.3)",
			Machine: q.Machine,
		}
	}

	// Confirm the matches live and split them into the current-name tier and
	// the earlier-name tier.
	var current, older []nameMatch
	for _, m := range matches {
		if !s.matchLive(ctx, req, scope[m.Runtime], m, reads, q.Deadline) {
			continue
		}
		if m.Current {
			current = append(current, m)
		} else {
			older = append(older, m)
		}
	}
	switch {
	case len(current) == 1:
		return s.matchTarget(current[0], scope, viaExact, reads), nil
	case len(current) > 1:
		return sessionTarget{}, s.ambiguousNameError(q.Machine, q.Address, current)
	case len(older) == 1:
		return s.matchTarget(older[0], scope, viaExact, reads), nil
	case len(older) > 1:
		return sessionTarget{}, s.ambiguousNameError(q.Machine, q.Address, older)
	}

	// None confirmed: the reads already made are today's answer. Ask for a
	// sweep so the history is fresh next time, and, if the addressed string
	// was itself held (an ended id, say), report it so a GET can answer `dead`.
	s.requestSweep()
	for rt := range holders {
		return sessionTarget{Driver: scope[rt], Runtime: rt, Via: resolvedExistence,
			Ref: fleet.SessionRef{Machine: s.self, ID: q.Address}, read: answerPtr(reads[rt])}, nil
	}
	if viaExact != "" {
		// A runtime was already chosen (a hint, or the only one): a genuine
		// miss is that runtime's own answer, never the default or the
		// ambiguous refusal. Carry the probe's read so the answer costs no
		// second pass (muster #876).
		for rt, d := range scope {
			t := sessionTarget{Driver: d, Runtime: rt, Via: viaExact,
				Ref: fleet.SessionRef{Machine: s.self, ID: q.Address}}
			if a, ok := reads[rt]; ok {
				t.read = answerPtr(a)
			}
			return t, nil
		}
	}
	return s.defaultTarget(q, scope, pending, s.defaultRuntimeLocked(), reads)
}

// matchTarget builds the target for a confirmed name match. The Ref carries
// the session's present id and name, and OldName records that the caller's
// string was an earlier name. When the read probeHolders already made holds the
// matched session's own row, that row is carried as the target's read so a GET
// answers from it rather than reading again. The read's own Err is about the
// ADDRESSED string (which may be an old name the driver no longer holds), not
// about the matched id in Also, so it does not disqualify the row.
func (s *Service) matchTarget(m nameMatch, scope map[fleet.RuntimeId]driver.Driver, viaExact runtimeResolution, reads map[fleet.RuntimeId]sessionAnswer) sessionTarget {
	ref := m.Ref
	ref.Machine = s.self
	t := sessionTarget{
		Driver:  scope[m.Runtime],
		Runtime: m.Runtime,
		Via:     viaOr(viaExact, resolvedExistence),
		Ref:     ref,
		OldName: !m.Current,
	}
	if a, ok := reads[m.Runtime]; ok && !a.FromState {
		for _, row := range a.Read.Also {
			if row.ID == m.Ref.ID && sameStarted(row.StartedAt, m.StartedAt) {
				cp := row
				t.read = answerPtr(sessionAnswer{Read: driver.SessionRead{Session: &cp}})
				break
			}
		}
	}
	return t
}

// matchLive reports whether m's session is live now. It uses the read
// probeHolders already made when that read can speak about m (a SessionReader's
// Also rows), and one State() of m's id otherwise.
func (s *Service) matchLive(ctx context.Context, req fleet.Request, d driver.Driver, m nameMatch, reads map[fleet.RuntimeId]sessionAnswer, callerDeadline time.Duration) bool {
	if d == nil {
		return false
	}
	if a, ok := reads[m.Runtime]; ok && !a.FromState {
		for _, row := range a.Read.Also {
			if row.ID == m.Ref.ID && sameStarted(row.StartedAt, m.StartedAt) {
				return true
			}
		}
		return false
	}
	// No SessionReader (or no read at all): ask the match id directly.
	deadline := effectiveDeadline(d.Capabilities().DeadlineMs, callerDeadline)
	callCtx, cancel := context.WithTimeout(driver.WithPassReason(ctx, driver.PassProbe), deadline)
	defer cancel()
	st, err := d.State(callCtx, req, m.Ref)
	return err == nil && st.Status != fleet.StatusDead
}

// defaultTarget is the genuine-miss ending: the configured default runtime when
// there is one, else the ambiguous-session refusal. reads carries the probe
// already made against that runtime, when there was one, so a GET answers from
// it rather than reading the same id a second time (muster #876).
func (s *Service) defaultTarget(q addressQuery, local map[fleet.RuntimeId]driver.Driver, pending map[fleet.RuntimeId]unavailableRuntime, defaultRuntime fleet.RuntimeId, reads map[fleet.RuntimeId]sessionAnswer) (sessionTarget, *fleet.Error) {
	if defaultRuntime != "" {
		if d, ok := local[defaultRuntime]; ok {
			t := sessionTarget{Driver: d, Runtime: defaultRuntime, Via: resolvedDefault,
				Ref: fleet.SessionRef{Machine: s.self, ID: q.Address}}
			if a, ok := reads[defaultRuntime]; ok {
				t.read = answerPtr(a)
			}
			return t, nil
		}
		if u, ok := pending[defaultRuntime]; ok {
			return sessionTarget{}, unavailableError(q.Machine, defaultRuntime, u)
		}
		// SetDefaultRuntime refuses a value that does not name a registered
		// driver, so this is defensive rather than reachable in practice.
		return sessionTarget{}, &fleet.Error{Kind: fleet.ErrorNotFound, Message: "configured default runtime is not registered", Machine: q.Machine}
	}
	return sessionTarget{}, &fleet.Error{Kind: fleet.ErrorInvalid, Message: ErrAmbiguousSession.Error(), Machine: q.Machine}
}

// defaultRuntimeLocked reads the configured default under the service lock.
func (s *Service) defaultRuntimeLocked() fleet.RuntimeId {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.defaultRuntime
}

// nameMatches returns the sessions an address names, or nil when Names is off:
// this machine's name history, a memory read, and, where that has no current
// holder of the name, a runtime that keeps a fixed id apart from the name it
// holds (muster #873), which may know a session no listing of this service has
// shown yet.
func (s *Service) nameMatches(ctx context.Context, q addressQuery, scope map[fleet.RuntimeId]driver.Driver) []nameMatch {
	if !q.Names || q.Address == "" {
		return nil
	}
	matches := s.history.named(q.Address, q.Runtime)
	if slices.ContainsFunc(matches, func(m nameMatch) bool { return m.Current }) {
		return matches
	}
	for rt, d := range scope {
		namer, ok := d.(driver.HandleNamer)
		if !ok {
			continue
		}
		id, startedAt, ok := namer.SessionOfHandle(ctx, q.Address)
		if !ok {
			continue
		}
		matches = slices.DeleteFunc(matches, func(m nameMatch) bool { return m.Runtime == rt && m.Ref.ID == id })
		matches = append(matches, nameMatch{Runtime: rt, Ref: fleet.SessionRef{ID: id, Name: q.Address},
			Current: true, StartedAt: &startedAt})
	}
	return matches
}

// ambiguousNameError is the 409 an address that fits several live sessions
// answers (muster #871). Candidates are ordered by startedAt, newest first,
// then by id.
func (s *Service) ambiguousNameError(machine fleet.MachineId, address string, cands []nameMatch) *fleet.Error {
	refs := make([]fleet.SessionRef, 0, len(cands))
	for _, m := range cands {
		ref := m.Ref
		ref.Machine = s.self
		refs = append(refs, ref)
	}
	sort.SliceStable(refs, func(i, j int) bool {
		si, sj := startedKey(cands, refs[i].ID), startedKey(cands, refs[j].ID)
		if !si.Equal(sj) {
			return si.After(sj)
		}
		return refs[i].ID < refs[j].ID
	})
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.ID)
	}
	return &fleet.Error{
		Kind: fleet.ErrorConflict,
		Message: fmt.Sprintf("%q names %d live sessions on this machine (%s); address one by its id (muster #871)",
			address, len(refs), strings.Join(ids, ", ")),
		Machine:    machine,
		Reason:     fleet.ReasonAmbiguousName,
		Candidates: refs,
	}
}

// staleNameError is the 409 a changing verb answers when the caller addressed a
// session by an earlier name (muster #871): nothing was changed, and the answer
// names the present id and current name.
func staleNameError(machine fleet.MachineId, address string, ref fleet.SessionRef) *fleet.Error {
	return &fleet.Error{
		Kind: fleet.ErrorConflict,
		Message: fmt.Sprintf("%q is an earlier name of session %s, now %q; nothing was changed — "+
			"address it by its id (muster #871)", address, ref.ID, ref.Name),
		Machine: machine,
		Reason:  fleet.ReasonStaleName,
		Session: &ref,
	}
}

// startedKey returns the startedAt of the candidate with id, as a time (zero
// when unknown), for ordering candidates newest first.
func startedKey(cands []nameMatch, id string) time.Time {
	for _, m := range cands {
		if m.Ref.ID == id && m.StartedAt != nil {
			return *m.StartedAt
		}
	}
	return time.Time{}
}

// sameStarted reports whether two startedAt stamps name the same run. A nil on
// either side is not a match: the whole point is to avoid attributing one run's
// row to another.
func sameStarted(a *fleet.Timestamp, b *fleet.Timestamp) bool {
	return a != nil && b != nil && a.Equal(*b)
}

// subset returns the drivers of scope whose runtime is in rts, for an error
// message naming only the runtimes that claimed the id.
func subset(scope map[fleet.RuntimeId]driver.Driver, rts []fleet.RuntimeId) map[fleet.RuntimeId]driver.Driver {
	out := make(map[fleet.RuntimeId]driver.Driver, len(rts))
	for _, rt := range rts {
		if d, ok := scope[rt]; ok {
			out[rt] = d
		}
	}
	return out
}

// viaOr prefers the resolution the caller already had (a named or sole
// runtime); otherwise the session was found by existence.
func viaOr(via, fallback runtimeResolution) runtimeResolution {
	if via != "" {
		return via
	}
	return fallback
}

// ---------------------------------------------------------------------------
// The handler entry point
// ---------------------------------------------------------------------------

// addressMode says what a route does when an address resolves through an
// earlier name: a read acts on the session found, a changing verb refuses.
type addressMode int

const (
	// actsOnOldName: the route acts on the session the name resolved to.
	actsOnOldName addressMode = iota
	// refusesOldName: the route refuses with 409 stale-name, changing nothing.
	refusesOldName
)

// addressed is the result of address(): the session found, the context a driver
// call should use (carrying the Fleet-Name-Moved callback for a relayed read),
// and a release to call when the handler is done.
type addressed struct {
	Target sessionTarget
	Ctx    context.Context

	release func()
}

// Release ends the extra relaunch admission address took on a resolved id, if
// any. Safe to call on a nil addressed.
func (a *addressed) Release() {
	if a != nil && a.release != nil {
		a.release()
	}
}

// address resolves the session a session route addresses, writes the answer's
// headers, and refuses an earlier name when mode says to. It returns false when
// it has already written an error and the handler should stop.
//
// The caller uses a.Target.Ref.ID for every later check, record and driver call,
// never the string in the path.
func (svc *Service) address(w http.ResponseWriter, r *http.Request, mode addressMode) (*addressed, bool) {
	machine := fleet.MachineId(r.PathValue("machine"))
	address := r.PathValue("id")
	req := requestFrom(r)
	q := addressQuery{
		Machine:  machine,
		Address:  address,
		Runtime:  fleet.RuntimeId(r.URL.Query().Get("runtime")),
		Deadline: parseDeadline(r),
		Names:    namesVisible(r),
	}

	// A local driver that moved the memory, or a relaying peer that read the
	// owner's header, reports the present name through this callback. The value
	// a peer relays is already percent-encoded UTF-8 by the machine that owns
	// the session, and this driver relays it verbatim; so it is set unchanged —
	// encoding it again would double-encode (muster #871).
	ctx := driver.WithNameMoved(r.Context(), func(name string) {
		w.Header().Set("Fleet-Name-Moved", name)
	})

	target, ferr := svc.resolveSession(ctx, req, q)
	if ferr != nil {
		writeError(w, ferr)
		return nil, false
	}
	setResolutionHeaders(w, target.Runtime, target.Via)

	if target.OldName {
		if mode == refusesOldName {
			writeError(w, staleNameError(machine, address, target.Ref))
			return nil, false
		}
		// The service knows the name moved even when no driver reported it
		// (a local resolution through history). The single-session GET is
		// the one route that carries the names in its body, so it suppresses
		// this header itself. The owner writes the name percent-encoded, and
		// sends none whose encoded form is over the limit the spec promises
		// (muster #871).
		if target.Ref.Name != "" {
			if enc := url.PathEscape(target.Ref.Name); len(enc) <= driver.MaxNameMovedBytes {
				w.Header().Set("Fleet-Name-Moved", enc)
			}
		}
	}

	out := &addressed{Target: target, Ctx: ctx}

	// A handler that keeps using the path id after this is the likeliest bug;
	// rewriting it here means the audit line and any later PathValue read name
	// the real session (precedent: reply.go).
	if target.Ref.ID != "" && target.Ref.ID != address {
		r.SetPathValue("id", target.Ref.ID)
		// unlessRelaunching admitted the PATH string, which was the earlier
		// name; admit the resolved id too, so a paced relaunch cannot take the
		// session mid-call — and refuse here when a run already holds it, the
		// same refusal unlessRelaunching would have written had the path named
		// the resolved id.
		if isChangingMethod(r.Method) {
			release, ok := svc.relaunch.admit(target.Ref.ID, target.Runtime)
			if !ok {
				writeError(w, relaunchingRefusal(machine, target.Ref.ID))
				return nil, false
			}
			out.release = release
		}
	}
	return out, true
}

// namesVisible reports whether a caller may resolve a session by a name other
// than its id (muster #871, default 1): a caller that holds `read`, a session
// (which may already list), or one running without a principal table. Anyone
// else takes the plain id path and gets the same not_found as any unknown
// string.
func namesVisible(r *http.Request) bool {
	p, ok := principalOf(r)
	if !ok {
		return true
	}
	if p.isSession() {
		return true
	}
	return p.Allows(GrantRead)
}

// isChangingMethod reports whether a method changes state, so address knows to
// re-admit a resolved id against a paced relaunch.
func isChangingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}
