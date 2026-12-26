package service

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"slices"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// Requests and replies — muster #638. See
// docs/adr/638-a-session-is-answered-by-request-number.md for the decisions;
// this file is the store, reply.go is the flow over it.
//
// # Two halves of one request
//
// A session's send records a request. The machine of the SENDING session keeps
// the outbound half: a random id, which exact session sent it (its credential
// record's handle, which survives a rename and a restart and ends on close) and
// where it went. The machine of the RECEIVING session keeps the inbound half:
// the short number that session answers by, and which machine and request it
// stands for. A reply carries only the number; the receiver's machine turns it
// into the request, and the sender's machine turns the request into the session
// as it is called now.
//
// Nothing is removed because of how a send ended. A refused send, or one whose
// answer was lost, leaves its record: the message may be in the receiver's
// hands with the number on it. An unused record costs one slot.

// requestStateName is this store's document in the state directory.
const requestStateName = "requests"

const (
	// requestRetention is how long a record is kept.
	requestRetention = 30 * 24 * time.Hour
	// requestsPerSession bounds the records one session holds, each way. When
	// it is full, the records of whoever is adding go first (trimmed).
	requestsPerSession = 200
)

// outboundRequest is a request as the sending session's machine keeps it.
type outboundRequest struct {
	ID string `json:"id"`
	// Handle names the sending session's credential record.
	Handle string `json:"handle"`
	// Machine and Session are the target as the send named it.
	Machine fleet.MachineId `json:"machine"`
	Session string          `json:"session"`
	SHA256  string          `json:"sha256"`
	// Number is the one the receiver was given, 0 when none was.
	Number int `json:"number,omitempty"`
	// Confirmed is set once an attempt was submitted, queued or delivered. Until
	// then a repeat of the same text is the same request.
	Confirmed bool `json:"confirmed,omitempty"`
	// Notified holds the stop-notice reasons a peer has already relayed for
	// this request (muster #718). A peer retries a notice until it is
	// acknowledged, so this is what makes the origin deliver each reason once.
	Notified   []string   `json:"notified,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	AnsweredAt *time.Time `json:"answeredAt,omitempty"`
}

// inboundRequest is a request as the receiving session's machine keeps it.
type inboundRequest struct {
	// Handle names the receiving session's credential record.
	Handle string          `json:"handle"`
	Number int             `json:"number"`
	Origin fleet.MachineId `json:"origin"`
	// Sender is the sending session's handle when it is on this machine, and
	// empty for a peer's request. With Origin it says who filled a slot.
	Sender string `json:"sender,omitempty"`
	// Request is the id the origin machine gave it.
	Request    string     `json:"request"`
	CreatedAt  time.Time  `json:"createdAt"`
	AnsweredAt *time.Time `json:"answeredAt,omitempty"`
}

type requestDoc struct {
	Outbound []*outboundRequest `json:"outbound"`
	Inbound  []*inboundRequest  `json:"inbound"`
	// Last is the last number given on this machine, to any session. A number
	// is never given twice: a conversation that is resumed still shows the old
	// numbers, under a new credential.
	Last int `json:"last"`
}

type requestStore struct {
	mu sync.Mutex
	st *state.Store
	// out and in are in creation order, oldest first.
	out  []*outboundRequest
	in   []*inboundRequest
	last int
	now  func() time.Time
}

func newRequestStore() *requestStore {
	return &requestStore{now: time.Now}
}

func (rs *requestStore) load(st *state.Store) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.st = st
	var doc requestDoc
	found, err := st.Load(requestStateName, &doc)
	if err != nil || !found {
		return err
	}
	for _, r := range doc.Outbound {
		if r != nil && r.ID != "" && r.Handle != "" {
			rs.out = append(rs.out, r)
		}
	}
	for _, r := range doc.Inbound {
		if r != nil && r.Request != "" && r.Handle != "" && r.Number > 0 {
			rs.in = append(rs.in, r)
		}
	}
	rs.last = doc.Last
	for _, r := range rs.in {
		rs.last = max(rs.last, r.Number)
	}
	rs.expireLocked()
	return nil
}

func (rs *requestStore) saveLocked() error {
	if rs.st == nil {
		return nil
	}
	return rs.st.Save(requestStateName, requestDoc{Outbound: rs.out, Inbound: rs.in, Last: rs.last})
}

// persistLocked saves a change that only refines a record already on disk. A
// failure is logged: the record is in force for this process either way.
func (rs *requestStore) persistLocked() {
	if err := rs.saveLocked(); err != nil {
		log.Printf("requests: could not persist: %v", err)
	}
}

func (rs *requestStore) expireLocked() {
	cutoff := rs.now().Add(-requestRetention)
	rs.out = slices.DeleteFunc(rs.out, func(r *outboundRequest) bool { return r.CreatedAt.Before(cutoff) })
	rs.in = slices.DeleteFunc(rs.in, func(r *inboundRequest) bool { return r.CreatedAt.Before(cutoff) })
}

// trimmed returns list with one session's records cut to requestsPerSession.
// The records from the same source as added go first, so whoever fills the
// session's slots pushes out its own records before anyone else's. Within each
// group, answered ones go first, oldest first, then the oldest of the rest.
// added itself is never dropped.
func trimmed[T any](list []*T, added *T, handle string, handleOf func(*T) string, sameSource, answered func(*T) bool) []*T {
	held := 0
	for _, r := range list {
		if handleOf(r) == handle {
			held++
		}
	}
	excess := held - requestsPerSession
	for _, pass := range []struct{ ownOnly, answeredOnly bool }{{true, true}, {true, false}, {false, true}, {false, false}} {
		if excess <= 0 {
			break
		}
		list = slices.DeleteFunc(list, func(r *T) bool {
			if excess <= 0 || r == added || handleOf(r) != handle ||
				(pass.ownOnly && !sameSource(r)) || (pass.answeredOnly && !answered(r)) {
				return false
			}
			excess--
			return true
		})
	}
	return list
}

// open returns the request this send belongs to. A repeat reuses the request of
// an earlier attempt that is neither confirmed nor answered: same sending
// session, same target, same text. Otherwise a new one is recorded when create is
// set. The record is on disk before this returns, because it must exist before
// the message can reach anyone.
func (rs *requestStore) open(handle string, machine fleet.MachineId, session, sha string, create bool) (outboundRequest, bool, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	for _, r := range rs.out {
		if r.Handle == handle && r.Machine == machine && r.Session == session && r.SHA256 == sha &&
			!r.Confirmed && r.AnsweredAt == nil {
			return *r, true, nil
		}
	}
	if !create {
		return outboundRequest{}, false, nil
	}
	id, err := newRequestID()
	if err != nil {
		return outboundRequest{}, false, err
	}
	r := &outboundRequest{ID: id, Handle: handle, Machine: machine, Session: session, SHA256: sha, CreatedAt: rs.now()}
	before := slices.Clone(rs.out)
	rs.out = trimmed(append(rs.out, r), r, handle,
		func(o *outboundRequest) string { return o.Handle },
		func(*outboundRequest) bool { return true }, // all the sending session's own
		func(o *outboundRequest) bool { return o.AnsweredAt != nil })
	if err := rs.saveLocked(); err != nil {
		rs.out = before
		return outboundRequest{}, false, err
	}
	return *r, true, nil
}

func (rs *requestStore) outboundLocked(id string) *outboundRequest {
	for _, r := range rs.out {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// outbound returns the request this machine recorded under id.
func (rs *requestStore) outbound(id string) (outboundRequest, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	if r := rs.outboundLocked(id); r != nil {
		return *r, true
	}
	return outboundRequest{}, false
}

// ownNumbers returns every number this machine gave the session behind
// (handle, origin, request): the request itself and the siblings from the same
// sender. A StopPoll for the session covers all of them at once, so the loop
// needs the whole set, not the one number it armed on. Only records whose
// sender is a local session (a non-empty Sender) are eligible.
func (rs *requestStore) ownNumbers(handle string, origin fleet.MachineId, request string) []int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	base := rs.inboundLocked(handle, origin, request)
	if base == nil || base.Sender == "" {
		return nil
	}
	var numbers []int
	for _, r := range rs.in {
		if r.Handle == handle && r.Origin == origin && r.Sender == base.Sender {
			numbers = append(numbers, r.Number)
		}
	}
	return numbers
}

func (rs *requestStore) setNumber(id string, number int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.outboundLocked(id); r != nil && r.Number != number {
		r.Number = number
		rs.persistLocked()
	}
}

func (rs *requestStore) confirm(id string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.outboundLocked(id); r != nil && !r.Confirmed {
		r.Confirmed = true
		rs.persistLocked()
	}
}

// answeredOutbound records that a reply to id reached the sending session. The
// first time stays.
func (rs *requestStore) answeredOutbound(id string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.outboundLocked(id); r != nil && r.AnsweredAt == nil {
		now := rs.now()
		r.AnsweredAt = &now
		rs.persistLocked()
	}
}

// notifiedReason reports whether a stop notice for this reason was already
// handled for id. A peer retries a notice until it is acknowledged, so this is
// the origin's dedupe.
func (rs *requestStore) notifiedReason(id, reason string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r := rs.outboundLocked(id)
	if r == nil {
		return false
	}
	return slices.Contains(r.Notified, reason)
}

// noteNotified records that a reason was handled for id, and reports whether it
// was newly recorded. It is written before the notice is delivered, so a crash
// between the write and the delivery does not deliver it twice.
func (rs *requestStore) noteNotified(id, reason string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r := rs.outboundLocked(id)
	if r == nil || slices.Contains(r.Notified, reason) {
		return false
	}
	r.Notified = append(r.Notified, reason)
	rs.persistLocked()
	return true
}

// clearNotified undoes noteNotified when the delivery it guarded was refused,
// so the retry delivers again.
func (rs *requestStore) clearNotified(id, reason string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r := rs.outboundLocked(id)
	if r == nil {
		return
	}
	kept := r.Notified[:0]
	for _, x := range r.Notified {
		if x != reason {
			kept = append(kept, x)
		}
	}
	if len(kept) != len(r.Notified) {
		r.Notified = kept
		rs.persistLocked()
	}
}

// assign gives the receiving session handle its number for (origin, request).
// The same request always gets the same number. sender is the sending
// session's handle when it is on this machine. An error means nothing was
// recorded, and the message carries no number.
func (rs *requestStore) assign(handle string, origin fleet.MachineId, sender, request string) (int, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	if r := rs.inboundLocked(handle, origin, request); r != nil {
		return r.Number, nil
	}
	before := slices.Clone(rs.in)
	rs.last++
	added := &inboundRequest{Handle: handle, Number: rs.last, Origin: origin, Sender: sender, Request: request, CreatedAt: rs.now()}
	rs.in = trimmed(append(rs.in, added), added, handle,
		func(i *inboundRequest) string { return i.Handle },
		func(i *inboundRequest) bool { return i.Origin == origin && i.Sender == sender },
		func(i *inboundRequest) bool { return i.AnsweredAt != nil })
	if err := rs.saveLocked(); err != nil {
		rs.in = before
		rs.last--
		return 0, err
	}
	return added.Number, nil
}

func (rs *requestStore) inboundLocked(handle string, origin fleet.MachineId, request string) *inboundRequest {
	for _, r := range rs.in {
		if r.Handle == handle && r.Origin == origin && r.Request == request {
			return r
		}
	}
	return nil
}

// received reports whether the session handle got (origin, request): the one
// thing that lets a session call the reply route for it.
func (rs *requestStore) received(handle string, origin fleet.MachineId, request string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	return rs.inboundLocked(handle, origin, request) != nil
}

// byNumber returns what a number means in the session handle.
func (rs *requestStore) byNumber(handle string, number int) (inboundRequest, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	for _, r := range rs.in {
		if r.Handle == handle && r.Number == number {
			return *r, true
		}
	}
	return inboundRequest{}, false
}

// answeredInbound records that the session's reply was accepted, held included:
// it was told not to send again. The first time stays.
func (rs *requestStore) answeredInbound(handle string, origin fleet.MachineId, request string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.inboundLocked(handle, origin, request); r != nil && r.AnsweredAt == nil {
		now := rs.now()
		r.AnsweredAt = &now
		rs.persistLocked()
	}
}

// newRequestID is 128 random bits: an id a peer cannot guess is part of what
// keeps a reply from reaching a request it was never told about.
func newRequestID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// validRequestID accepts the shape a request id has, with room for a longer one.
// The value comes from a peer and goes into a URL path and a state document.
func validRequestID(s string) bool {
	if len(s) < 16 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
