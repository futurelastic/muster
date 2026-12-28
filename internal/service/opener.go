package service

// Who opened a session, decided by the create's own request (muster #612, #914).

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// maxMachineIDBytes bounds the machine id an acting session names.
const maxMachineIDBytes = 128

// sessionProofHeader carries, on a create, the calling session's own credential
// beside the normal bearer (muster #914, ADR 914). It is proof of which session
// is calling and grants nothing: the bearer alone decides whether the create is
// allowed. It is read on the machine that minted it and is never relayed.
const sessionProofHeader = "Fleet-Session-Proof"

// maxSessionProofBytes bounds the header's value; a credential is far shorter.
const maxSessionProofBytes = 128

// sessionProofResult is what this service decided about a create's session
// proof. The zero value means there was none to read. Dropped never holds the
// header's value.
type sessionProofResult struct {
	Session *fleet.ParentSession
	Dropped string
}

// resolveSessionProof names the session whose credential a create carries. With
// sessionCredentials off the header is not read at all.
func (svc *Service) resolveSessionProof(r *http.Request) sessionProofResult {
	store := svc.sessionCredentialStore()
	if store == nil {
		return sessionProofResult{}
	}
	values := r.Header.Values(sessionProofHeader)
	if len(values) == 0 {
		return sessionProofResult{}
	}
	drop := func(reason string) sessionProofResult { return sessionProofResult{Dropped: reason} }
	if len(values) != 1 || len(values[0]) > maxSessionProofBytes || !sessioncred.IsToken(values[0]) {
		return drop("the " + sessionProofHeader + " header is not one session credential")
	}
	if svc.relayedCall(r) {
		return drop("the request was relayed, and a proof is read only from a call made to the session's own machine")
	}
	const gone = "it names no live session of this machine: it is unknown here, or its session has ended"
	found, ok := store.Lookup(values[0])
	if !ok {
		return drop(gone)
	}
	held, ok := store.Resolve(found.Handle)
	if !ok {
		return drop(gone)
	}
	parent := &fleet.ParentSession{Machine: svc.self, ID: held.ID, StartedAt: held.StartedAt}
	// The credential's own start time comes from a complete listing. Before one,
	// the record of the run says it; while the run's create is still going,
	// that record may be an earlier session's, so the start is left out.
	if parent.StartedAt == nil && !held.Open {
		parent.StartedAt = svc.history.startOfRun(held.Runtime, held.ID)
	}
	return sessionProofResult{Session: parent}
}

// sameSession reports whether two claims name one session. A start time one of
// them does not give is not a disagreement.
func sameSession(a, b *fleet.ParentSession) bool {
	return a.Machine == b.Machine && a.ID == b.ID &&
		(a.StartedAt == nil || b.StartedAt == nil || a.StartedAt.Equal(*b.StartedAt))
}

// actingSessionResult is what this service decided about a create's claim to act
// for a session. The zero value means the request made none.
type actingSessionResult struct {
	Session *fleet.ParentSession
	Dropped string
}

// resolveActingSession decides whether a request's acting-session claim is
// trusted, by resolveActing's rule and grant: a session named by a caller the
// operator trusts to name whom it acts for.
func (svc *Service) resolveActingSession(r *http.Request) actingSessionResult {
	raw, state := relayExtension(r, peerkey.ActingSessionHeader)
	switch state {
	case extensionAbsent:
		return actingSessionResult{}
	case extensionUnverified:
		return actingSessionResult{Dropped: "the " + peerkey.ActingSessionHeader + " header did not verify or is not one extension value"}
	}
	drop := func(reason string) actingSessionResult { return actingSessionResult{Dropped: reason} }
	var said fleet.ParentSession
	if json.Unmarshal([]byte(raw), &said) != nil {
		return drop("the claim is not a JSON object with machine, id and an optional startedAt")
	}
	if !plainValue(string(said.Machine), maxMachineIDBytes) || !plainValue(said.ID, maxSessionIDBytes) {
		return drop("the claim needs a machine of at most 128 bytes and an id of at most 512, without control characters")
	}
	p, ok := principalOf(r)
	if !ok {
		return drop("this machine has no principal table, so no caller holds the " + string(GrantActingPerson) + " grant")
	}
	if svc.relayedCall(r) && !svc.relayTrusted(r) {
		return drop("the request was relayed by " + p.Name + ", which is not a configured peer")
	}
	if !p.Allows(GrantActingPerson) {
		return drop("principal " + p.Name + " does not hold the " + string(GrantActingPerson) + " grant")
	}
	return actingSessionResult{Session: &said}
}

// callerInfo is what a request says about who is asking: who opens a session on
// a create, who asks for a close (muster #993).
type callerInfo struct {
	openedBy *fleet.Opener
	// parent is also what a create relayed to a peer forwards as its acting
	// session, with sender.
	parent *fleet.ParentSession
	sender senderFacts
}

// callerOf decides openedBy and parent. First match wins: an honoured
// acting person; a session (parent); the caller's kind, when it is a service or
// a channel; else unknown. parent is the session a verified proof names, or the
// honoured acting session, so a person acting from a session gives both. A proof
// and a claim that name two different sessions give neither.
func (svc *Service) callerOf(r *http.Request) callerInfo {
	claim := svc.resolveActingSession(r)
	proof := svc.resolveSessionProof(r)
	dropped := func(what, reason string) {
		p, _ := principalOf(r)
		log.Printf("audit: %s dropped actor=%q route=%s reason=%q",
			what, auditActor(callerFor(p, r).Principal), routeOf(r), reason)
	}
	if claim.Dropped != "" {
		dropped("acting-session", claim.Dropped)
	}
	if proof.Dropped != "" {
		dropped("session-proof", proof.Dropped)
	}
	out := callerInfo{sender: svc.callerFacts(r)}
	var parent *fleet.ParentSession
	switch named, proven := claim.Session, proof.Session; {
	case proven == nil:
		if named != nil {
			kept := *named
			if kept.Machine == svc.self && kept.StartedAt == nil {
				kept.StartedAt = svc.history.startOf(kept.ID)
			}
			parent = &kept
		}
	case named == nil:
		parent = proven
	case sameSession(proven, named):
		parent = proven
		if parent.StartedAt == nil {
			parent.StartedAt = named.StartedAt
		}
	default:
		dropped("parent", fmt.Sprintf("the session proof names %q on %q and the acting-session claim names %q on %q; neither is recorded",
			proven.ID, proven.Machine, named.ID, named.Machine))
	}
	out.parent = parent
	switch person := actingOf(r).Person; {
	case person != nil:
		out.openedBy = &fleet.Opener{Kind: fleet.OpenerPerson, ID: person.ID, Issuer: person.Issuer}
	case out.parent != nil:
		out.openedBy = &fleet.Opener{Kind: fleet.OpenerSession, ID: out.parent.ID, Machine: out.parent.Machine}
	default:
		out.openedBy = &fleet.Opener{Kind: out.sender.Kind, ID: out.sender.Name, Machine: out.sender.Machine}
		if out.sender.Kind == fleet.OpenerUnknown {
			out.openedBy = &fleet.Opener{Kind: fleet.OpenerUnknown}
		}
	}
	return out
}

// nameOf is the name this service last saw the session of runtime and id under,
// "" when it holds no record of it.
func (h *historyStore) nameOf(rt fleet.RuntimeId, id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r, ok := h.seen[labelKey{rt, id}]; ok {
		return r.Name
	}
	return ""
}

// startOf is the start time of the one live session this service holds a record
// of under id, nil when there is none or more than one runtime has one.
func (h *historyStore) startOf(id string) *fleet.Timestamp {
	h.mu.Lock()
	defer h.mu.Unlock()
	var found *fleet.Timestamp
	n := 0
	for k, r := range h.seen {
		if k.id == id {
			found, n = r.StartedAt, n+1
		}
	}
	if n != 1 || found == nil {
		return nil
	}
	at := time.Time(*found)
	return &at
}

// startOfRun is the start time of the session this service holds a record of
// under runtime and id, nil when it holds none or the record has none.
func (h *historyStore) startOfRun(rt fleet.RuntimeId, id string) *fleet.Timestamp {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.seen[labelKey{rt, id}]
	if !ok || r.StartedAt == nil {
		return nil
	}
	at := *r.StartedAt
	return &at
}

// knownNotAPerson reports the kinds a session's credential reads in full. The set
// is open: a kind a newer peer adds is not known to name no person.
func knownNotAPerson(k fleet.OpenerKind) bool {
	switch k {
	case fleet.OpenerSession, fleet.OpenerService, fleet.OpenerChannel, fleet.OpenerUnknown:
		return true
	}
	return false
}

// sessionView is a listing as a session's own credential reads it (muster #612):
// that a person opened a session, not which one, and the same of any kind it
// does not know. Text a session reads can drive it, and it has no need of the
// name. It works on a copy, after peers have answered, so it covers their rows
// too.
func sessionView(col fleet.Collection[fleet.Session]) fleet.Collection[fleet.Session] {
	items := col.Items()
	var out []fleet.Session
	for i, s := range items {
		if s.OpenedBy == nil || knownNotAPerson(s.OpenedBy.Kind) {
			continue
		}
		if out == nil {
			out = append(out, items...)
		}
		out[i].OpenedBy = &fleet.Opener{Kind: s.OpenedBy.Kind}
	}
	if out == nil {
		return col
	}
	view, err := fleet.NewCollection(out, col.Sources())
	if err != nil {
		return col // unreachable: col was built with these sources
	}
	if f := col.Feed(); f != nil {
		view = view.WithFeed(f.Cursor, f.Epoch)
	}
	return view
}
