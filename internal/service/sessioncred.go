package service

import (
	"net/http"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// sessionIdentity is what makes a Principal a session acting as itself, rather
// than an operator or a peer. It is unexported and lives on Principal so every
// existing gate keeps seeing an ordinary grant holder, while the two places
// that must treat a session differently — sessionGate here and callerFor in
// auth.go — can ask one unexported question.
//
// Runtime is the local runtime that minted the credential; ID is the id it was
// minted for. Machine is always this service's own id, so it is not carried:
// a session credential is only ever accepted on the machine that minted it.
type sessionIdentity struct {
	Runtime fleet.RuntimeId
	ID      string
	// Handle names the credential record that authenticated this call (muster
	// #638): the exact session, whatever it is called now.
	Handle string
}

// SetSessionCredentials gives the service the credential store it accepts
// session bearers against (muster #637). A nil store turns the feature off: no
// bearer has the session prefix, so no session principal is ever built.
func (svc *Service) SetSessionCredentials(s *sessioncred.Store) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	svc.sessionCreds = s
}

// sessionCredentialStore returns the credential store, if the feature is on.
func (svc *Service) sessionCredentialStore() *sessioncred.Store {
	svc.mu.RLock()
	defer svc.mu.RUnlock()
	return svc.sessionCreds
}

// sessionPrincipal builds the principal a session credential authenticates as.
// The name is an identity, not an address: it is what the audit trail and
// Request.Caller carry, and it never collides with an operator's name because
// of the reserved prefix.
//
// Grants are decision 2's. With a principal table they are always read, send and
// relay — the table authorizes every request anyway, and the narrowing that
// keeps a session to listing and sending is sessionGate, not the grants. In
// single-token mode there is no table to consult, so the existing flags bound
// the credential exactly as they bound the shared token: read always, send only
// with AllowLocalMutations, relay only with AllowPeerRelay. Token is left empty
// on purpose — the authority a relayed request carries is the relaying machine's
// own, never a forwarded session token (Decision 2).
func (svc *Service) sessionPrincipal(cfg Config, id sessioncred.Identity) Principal {
	grants := []Grant{GrantRead, GrantSend, GrantRelay}
	if len(cfg.principals()) == 0 {
		grants = []Grant{GrantRead}
		if cfg.AllowLocalMutations {
			grants = append(grants, GrantSend)
		}
		if cfg.AllowPeerRelay {
			grants = append(grants, GrantRelay)
		}
	}
	name := sessionPrincipalPrefix + string(svc.Self()) + "/" + id.ID
	return Principal{
		Name:    name,
		Grants:  grants,
		session: &sessionIdentity{Runtime: id.Runtime, ID: id.ID, Handle: id.Handle},
	}
}

// sessionPrincipalPrefix opens the name of a session acting as itself.
const sessionPrincipalPrefix = "session:"

// sessionGate is the narrowing field Decision 1 adds: it admits a session to
// exactly the routes whose authority is "list and send": listing, sending input,
// the MCP endpoint that replays those two (muster #638), whoami, answering a
// request this very session received, reading the final message for one it sent
// (muster #718), and reading who typed its own current turn (muster #605). It follows
// Principal.Scope's precedent (ADR 395) — a field that only narrows, checked at
// one gate in front of every route — so a route added later is refused by
// default rather than silently granted.
//
// Go's ServeMux records each registration's pattern on the request, which is
// why this compares r.Pattern rather than the concrete path: a pattern is the
// route, and a new one has to be added here to be reachable.
//
// whoami is allowed although it is neither list nor send: it needs no grant
// today and reports only the caller itself. The API description is allowed on
// the same footing (muster #744): it needs no grant, is the same on every
// machine running the build, and is what the router's refusals tell a caller,
// a session included, to read.
func (svc *Service) sessionGate(p Principal, r *http.Request) *fleet.Error {
	switch r.Pattern {
	case "GET /v1/sessions",
		"POST /v1/machines/{machine}/sessions/{id}/input",
		// muster #749: a sender reads how its own held and waiting messages
		// ended. The route lists only the caller's own, and carries no text.
		"GET /v1/machines/{machine}/sessions/{id}/holds",
		"GET /v1/whoami",
		"GET " + openAPIPath,
		mcpPattern:
		return nil
	case replyPattern:
		// muster #638: a session answers only a request it received. Any other
		// falls to the refusal below, the same one as for every route a session
		// does not reach.
		if p.session != nil && svc.requests.received(p.session.Handle,
			fleet.MachineId(r.PathValue("machine")), r.PathValue("request")) {
			return nil
		}
	case finalMessagePattern:
		// muster #718: and reads the final message only for a request it sent
		// itself.
		if _, owns := svc.ownsRequest(p, r.PathValue("request")); owns &&
			fleet.MachineId(r.PathValue("machine")) == svc.Self() {
			return nil
		}
	case speakerPattern:
		// muster #605: and who typed its own turn, never another session's.
		if svc.ownSpeakerRequest(p, r) {
			return nil
		}
	}
	need := grantForVerb(r)
	target := fleet.MachineId(r.PathValue("machine"))
	denied := &fleet.Error{
		Kind: fleet.ErrorUnauthorized,
		Message: "a session credential holds only listing, sending input, answering a request it " +
			"received, reading the final message for one it sent and reading who typed its own turn; " +
			"this is none of those. It is refused with reason " +
			fleet.ReasonSessionCredential + " — the caller is a session, whose " +
			"authority is narrow by construction, not a principal missing a grant.",
		Machine: target,
		Reason:  fleet.ReasonSessionCredential,
	}
	logDenied(p, need, target, r, denied)
	return denied
}

// Principal uses these two methods, so the rest of the service can ask whether
// a principal is a session without knowing the identity type.

// isSession reports whether this principal is a session acting as itself.
func (p Principal) isSession() bool { return p.session != nil }

// sessionRuntimeAndID returns the session's runtime and id, valid only when
// isSession is true.
func (p Principal) sessionRuntimeAndID() (fleet.RuntimeId, string) {
	if p.session == nil {
		return "", ""
	}
	return p.session.Runtime, p.session.ID
}

// sessionRefOf returns the caller's own session ref when the presented
// credential is a session's (muster #637), and nil otherwise. Name is left
// empty: the credential is minted before a name belongs to the session, and
// this reports which session the credential IS, not what it is called.
func sessionRefOf(r *http.Request, self fleet.MachineId) *fleet.SessionRef {
	p, ok := principalOf(r)
	if !ok || !p.isSession() {
		return nil
	}
	_, id := p.sessionRuntimeAndID()
	return &fleet.SessionRef{Machine: self, ID: id}
}
