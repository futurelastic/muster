package service

import (
	"encoding/json"
	"net/http"
	"unicode"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/peerkey"
)

// The kinds a principal can be configured with (muster #612). Left out, a
// principal's kind reads unknown.
const (
	PrincipalService = string(fleet.OpenerService)
	PrincipalChannel = string(fleet.OpenerChannel)
)

// ValidPrincipalKind reports whether a configured kind is one a principal can
// have. The one definition anything parsing configuration goes through.
func ValidPrincipalKind(k string) bool {
	return k == "" || k == PrincipalService || k == PrincipalChannel
}

// senderFacts is what this service verified about the caller of a request
// (muster #612, #738). Its JSON is the Fleet-Sender header a relaying machine
// sends.
type senderFacts = driver.SenderFacts

var unknownSender = senderFacts{Kind: fleet.OpenerUnknown}

// relayedCall reports whether a request reached this machine from another one:
// it says whom it acts for, or its principal is named after a configured peer.
// Such a call's own principal never says what its caller is.
func (svc *Service) relayedCall(r *http.Request) bool {
	if r.Header.Get(onBehalfOfHeader) != "" {
		return true
	}
	p, ok := principalOf(r)
	if !ok {
		return false
	}
	_, isPeer := svc.peerDrivers()[fleet.MachineId(p.Name)]
	return isPeer
}

// relayedSender reads the Fleet-Sender header of a relayed call. It is honoured
// only from a principal named after a configured peer, with the header's
// signature judged by relayExtension, and only speaking for that same peer.
// What the header says about the caller is for the reader to accept or not.
func (svc *Service) relayedSender(r *http.Request) (senderFacts, bool) {
	p, ok := principalOf(r)
	if !ok || p.isSession() {
		return senderFacts{}, false
	}
	if _, isPeer := svc.peerDrivers()[fleet.MachineId(p.Name)]; !isPeer {
		return senderFacts{}, false
	}
	raw, state := relayExtension(r, peerkey.SenderHeader)
	if state != extensionHonoured {
		return senderFacts{}, false
	}
	var said senderFacts
	if json.Unmarshal([]byte(raw), &said) != nil || said.Machine != fleet.MachineId(p.Name) {
		return senderFacts{}, false
	}
	return said, true
}

// relayedDeliveryID reads the Fleet-Delivery-Id of a relayed create and returns
// "<peer>/<id>", "" when the call did not come from a configured peer or carries
// none (muster #751). The peer's name is this machine's own finding; only the id
// is the peer's word, and it is only ever handed back to that peer.
func (svc *Service) relayedDeliveryID(r *http.Request) string {
	p, ok := principalOf(r)
	if !ok || p.isSession() {
		return ""
	}
	if _, isPeer := svc.peerDrivers()[fleet.MachineId(p.Name)]; !isPeer {
		return ""
	}
	id, state := relayExtension(r, peerkey.DeliveryIDHeader)
	if state != extensionHonoured || !plainValue(id, maxActingPartBytes) {
		return ""
	}
	return p.Name + "/" + id
}

// relayedPrincipal accepts what a peer says of a service or a channel: a peer
// can relay what its operator configured, and no more.
func relayedPrincipal(said senderFacts) (senderFacts, bool) {
	if (said.Kind != fleet.OpenerService && said.Kind != fleet.OpenerChannel) || !plainValue(said.Name, maxActingPartBytes) {
		return senderFacts{}, false
	}
	return senderFacts{Kind: said.Kind, Name: said.Name, Machine: said.Machine}, true
}

// callerFacts says what the caller of a create request is.
//
// A call that entered here is judged by the calling principal's configured kind.
// A relayed one is judged by the peer's Fleet-Sender header, and only for a
// service or a channel. A session's own call reads unknown here: a create names
// its parent separately.
func (svc *Service) callerFacts(r *http.Request) senderFacts {
	p, ok := principalOf(r)
	if !ok || p.isSession() {
		return unknownSender
	}
	if !svc.relayedCall(r) {
		if p.Kind == "" || !ValidPrincipalKind(p.Kind) {
			return unknownSender
		}
		return senderFacts{Kind: fleet.OpenerKind(p.Kind), Name: p.Name, Machine: svc.self}
	}
	if said, ok := svc.relayedSender(r); ok {
		if f, ok := relayedPrincipal(said); ok {
			return f
		}
	}
	return unknownSender
}

// sendCallerFacts says what the caller of a send or a reply is (muster #738),
// before any human proof is weighed. It differs from callerFacts in that a
// session is one: here with its own credential, or as a peer relays it.
func (svc *Service) sendCallerFacts(r *http.Request) senderFacts {
	p, ok := principalOf(r)
	if ok && p.isSession() {
		rt, id := p.sessionRuntimeAndID()
		name := svc.history.nameOf(rt, id)
		if name == "" {
			name = id
		}
		return senderFacts{Kind: fleet.OpenerSession, Name: name, Session: id, Machine: svc.self}
	}
	if !svc.relayedCall(r) {
		if f := svc.callerFacts(r); f.Kind != fleet.OpenerUnknown {
			return f
		}
		return senderFacts{Kind: fleet.OpenerUnknown, Machine: svc.self}
	}
	said, ok := svc.relayedSender(r)
	if !ok {
		return unknownSender
	}
	if said.Kind == fleet.OpenerSession && said.Session != "" && len(said.Session) <= maxSessionIDBytes &&
		utf8.ValidString(said.Session) && !containsControl(said.Session) {
		name := said.Name
		if !plainValue(name, maxActingPartBytes) {
			name = ""
		}
		return senderFacts{Kind: fleet.OpenerSession, Name: name, Session: said.Session, Machine: said.Machine}
	}
	if f, ok := relayedPrincipal(said); ok {
		return f
	}
	return senderFacts{Kind: fleet.OpenerUnknown, Machine: said.Machine}
}

// recordSender is the sender a send's audit record keeps: the caller's facts,
// with the human proof weighed. First match wins: a session, a channel, a proven
// person, a service, else unknown. A proof that verified here names its person
// whatever the kind; the human-relay grant and an acting-person claim never do.
func (svc *Service) recordSender(caller senderFacts, proof proofDecision, from *fleet.MessageFrom) *fleet.RecordSender {
	s := &fleet.RecordSender{
		Kind:        fleet.SenderKind(caller.Kind),
		Name:        caller.Name,
		Session:     caller.Session,
		Machine:     caller.Machine,
		ClaimsRelay: from != nil && from.RelayOfHuman,
	}
	if proof.Valid {
		s.Person = proof.Claims.Person
		if caller.Kind != fleet.OpenerSession && caller.Kind != fleet.OpenerChannel {
			s.Kind, s.Name = fleet.SenderPerson, svc.personDisplayName(proof.Claims.Person)
		}
	}
	return s
}

// personDisplayName is the name this machine's people file gives an id, reduced
// to one printable line, or "".
func (svc *Service) personDisplayName(id string) string {
	people := svc.peopleReader()
	if people == nil {
		return ""
	}
	_, name, found := people.Lookup(id)
	if !found {
		return ""
	}
	return driver.PersonName(name)
}

// plainValue reports whether a caller's value can be kept and shown: present,
// bounded, valid UTF-8 and with no control character.
func plainValue(s string, max int) bool {
	return s != "" && len(s) <= max && utf8.ValidString(s) && !containsControl(s)
}

func containsControl(s string) bool {
	for _, c := range s {
		if unicode.IsControl(c) {
			return true
		}
	}
	return false
}
