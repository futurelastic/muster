package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/peerkey"
)

// replyPattern is the route a reply is sent on (muster #638). It names the
// machine that owns the request and the request, and no session: that machine
// resolves who sent it. Its /input suffix is what maps it to the send grant.
const replyPattern = "POST /v1/machines/{machine}/requests/{request}/input"

// replyTarget is what turns a send into a reply: which request it answers, and,
// on the machine that owns the request, the sending session's handle. A stop
// notice (muster #718) has the handle and no request: it goes to that session as a
// reply does, and answers nothing.
type replyTarget struct {
	request string
	handle  string
	runtime fleet.RuntimeId
	// startedAt is when that session started (muster #938): the write lands on
	// that run or on nothing. Nil on a machine that does not own the request.
	startedAt *fleet.Timestamp
}

// sendRequest is what one send does about being answered. The zero value does
// nothing, and leaves whatever the receipt already says.
type sendRequest struct {
	// outbound is the request recorded on this machine for this send.
	outbound string
	// forward is the request id to hand to the peer that owns the target, which
	// assigns the number. It is set only for a peer target.
	forward string
	// number labels the message: a target on this machine.
	number int
	// target is the credential handle the number was given to, for a target on
	// this machine: a held message stays with that session.
	target string
	// reply is what the receipt says.
	reply *fleet.ReplyReceipt
	// watched is the request this machine watches for its sender (muster #718),
	// for a message that got a number here.
	watched stopKey
}

func noNumber(reason string) sendRequest {
	return sendRequest{reply: &fleet.ReplyReceipt{Reason: reason}}
}

// settle puts the outcome of a send on its receipt and on its record.
func (svc *Service) settle(sr sendRequest, receipt *fleet.DeliveryReceipt) {
	switch {
	case sr.forward != "":
		// The sender keeps its own request id and takes only the number, the
		// reasons and whether a stop is told (muster #718) from the peer's answer:
		// that answer is not signed.
		switch got := receipt.Reply; {
		case got == nil:
			receipt.Reply = &fleet.ReplyReceipt{Reason: "the other machine gave no reply number: it runs a version that does not record requests"}
		case got.Number > 0:
			svc.requests.setNumber(sr.outbound, got.Number)
			receipt.Reply = &fleet.ReplyReceipt{Request: sr.outbound, Number: got.Number,
				Notice: got.Notice, NoticeReason: logtext.Clip(got.NoticeReason, maxNoticeReason)}
		default:
			receipt.Reply = &fleet.ReplyReceipt{Reason: got.Reason}
		}
	case sr.reply != nil:
		receipt.Reply = sr.reply
	}
	if sr.outbound != "" && receipt.Outcome.Accepted() && receipt.Outcome != fleet.OutcomeDeferred {
		svc.requests.confirm(sr.outbound)
	}
}

// recordRequest is the sending side: it records the request behind a session's
// own send, before the message goes. peer says the target belongs to another
// machine, and want that the send expects an answer. A send that does not can
// still be a repeat of one that did, and then it is the same request.
func (svc *Service) recordRequest(ctx context.Context, cfg Config, req fleet.Request, p Principal,
	peer bool, machine fleet.MachineId, runtime fleet.RuntimeId, id, sha string, want bool) sendRequest {
	if !p.isSession() {
		return sendRequest{}
	}
	creds := svc.sessionCredentialStore()
	if creds == nil {
		return sendRequest{}
	}
	if !peer {
		machine = svc.Self()
	} else if !peerMayReply(cfg, machine) {
		return noNumber(fmt.Sprintf("this machine does not let %q send to it, so no reply could come back", machine))
	}
	handle := p.session.Handle
	// Without its start time the sender's record cannot follow a rename made
	// outside this service, nor be told apart from a later session under its
	// name. A listing fills it in.
	if !creds.HasStartTime(handle) {
		senderRuntime, _ := p.sessionRuntimeAndID()
		svc.reconcileRuntime(ctx, req, senderRuntime, 0)
	}
	rec, found, err := svc.requests.open(handle, machine, id, sha, want)
	if err != nil {
		log.Printf("requests: could not record a request: %v", err)
		return noNumber("the request could not be saved, so this message carries no reply number")
	}
	if !found {
		return sendRequest{}
	}
	if peer {
		return sendRequest{outbound: rec.ID, forward: rec.ID}
	}
	target, ok := svc.targetHandle(ctx, req, runtime, id)
	if !ok {
		out := noNumber("the receiving session has no credential of its own, so it cannot reply by number")
		out.outbound = rec.ID
		return out
	}
	number, err := svc.requests.assign(target, svc.Self(), handle, rec.ID)
	if err != nil {
		log.Printf("requests: could not record a request: %v", err)
		out := noNumber("the request could not be saved, so this message carries no reply number")
		out.outbound = rec.ID
		return out
	}
	svc.requests.setNumber(rec.ID, number)
	return sendRequest{outbound: rec.ID, number: number, target: target, watched: stopKey{svc.Self(), rec.ID},
		reply: &fleet.ReplyReceipt{Request: rec.ID, Number: number}}
}

// targetHandle returns the credential handle of the session now at (runtime,
// id), with its start time filled in so that a later session under the same
// name can be told apart from it.
func (svc *Service) targetHandle(ctx context.Context, req fleet.Request, runtime fleet.RuntimeId, id string) (string, bool) {
	creds := svc.sessionCredentialStore()
	handle, ok := creds.HandleOf(runtime, id)
	if ok && !creds.HasStartTime(handle) {
		svc.reconcileRuntime(ctx, req, runtime, 0)
		handle, ok = creds.HandleOf(runtime, id)
	}
	return handle, ok
}

// relayedRequest is the receiving side of a send another machine's session made:
// it reads the request the peer forwarded and gives this session its number. It
// honours the header only from a trusted relay whose stamped machine is a
// configured peer, which is where the reply would go, and, where the caller is
// a named principal, is that peer itself.
func (svc *Service) relayedRequest(cfg Config, r *http.Request, from *fleet.MessageFrom, runtime fleet.RuntimeId, id string) sendRequest {
	request, state := relayExtension(r, peerkey.ReplyRequestHeader)
	if state == extensionAbsent {
		return sendRequest{}
	}
	origin, ok := svc.relayOrigin(r, from)
	if !ok {
		return sendRequest{}
	}
	p, named := principalOf(r)
	switch {
	case named && p.Name != string(origin):
		return noNumber("the message names another machine than the peer that sent it, so no reply number was given")
	case state == extensionUnverified:
		return noNumber("the " + peerkey.ReplyRequestHeader + " header did not verify on the receiving machine, so no reply number was given")
	case !validRequestID(request):
		return noNumber("the " + peerkey.ReplyRequestHeader + " header does not hold a request id")
	case !svc.canSendBack(cfg, origin):
		return noNumber(fmt.Sprintf("the receiving machine cannot send back to %q, so no reply could come back", origin))
	}
	target, ok := svc.targetHandle(r.Context(), requestFrom(r), runtime, id)
	if !ok {
		return noNumber("the receiving session has no credential of its own, so it cannot reply by number")
	}
	number, err := svc.requests.assign(target, origin, "", request)
	if err != nil {
		log.Printf("requests: could not record a request from %q: %v", origin, err)
		return noNumber("the request could not be saved on the receiving machine, so this message carries no reply number")
	}
	return sendRequest{number: number, target: target, watched: stopKey{origin, request},
		reply: &fleet.ReplyReceipt{Request: request, Number: number}}
}

// relayOrigin is the configured peer a relayed call entered the fleet on: from
// a trusted relay whose stamped machine is a peer of this one. That is the one
// place anything this machine sends back about the call would go.
func (svc *Service) relayOrigin(r *http.Request, from *fleet.MessageFrom) (fleet.MachineId, bool) {
	if r.Header.Get(onBehalfOfHeader) == "" || !svc.relayTrusted(r) || from == nil {
		return "", false
	}
	if _, isPeer := svc.peerDrivers()[from.Machine]; !isPeer || from.Machine == svc.Self() {
		return "", false
	}
	return from.Machine, true
}

// relayedMessage reads the id a peer gave the session's message this call
// relays (muster #739). It is honoured only where the peer relaying is the one
// the call entered on.
func (svc *Service) relayedMessage(r *http.Request, from *fleet.MessageFrom) (origin fleet.MachineId, message string, ok bool) {
	origin, ok = svc.relayOrigin(r, from)
	if !ok {
		return "", "", false
	}
	if p, named := principalOf(r); named && p.Name != string(origin) {
		return "", "", false
	}
	message, state := relayExtension(r, peerkey.DeliveryIDHeader)
	if state != extensionHonoured || !plainValue(message, maxActingPartBytes) {
		return "", "", false
	}
	return origin, message, true
}

// peerMayReply reports whether this machine would accept a send from the peer,
// which is what its reply is.
func peerMayReply(cfg Config, peer fleet.MachineId) bool {
	if len(cfg.principals()) == 0 {
		return cfg.AllowLocalMutations
	}
	for _, p := range cfg.principals() {
		if p.Name == string(peer) && p.Allows(GrantSend) {
			return true
		}
	}
	return false
}

// canSendBack reports whether a session of this machine could send to peer. A
// session's credential means nothing there, so the driver needs a credential of
// this machine's own; with no principal table the host must also relay.
func (svc *Service) canSendBack(cfg Config, peer fleet.MachineId) bool {
	own, ok := svc.peerDrivers()[peer].(interface{ ActsAsItself() bool })
	if !ok || !own.ActsAsItself() {
		return false
	}
	return len(cfg.principals()) > 0 || cfg.AllowPeerRelay
}

// replyBody is the body of a reply.
type replyBody struct {
	Text string             `json:"text"`
	From *fleet.MessageFrom `json:"from,omitempty"`
}

// handleReply answers replyPattern: the text goes to the session that sent the
// request, through the same code as POST …/input. It is always labelled with its
// sender, records no request of its own, and reads neither the human-relay
// assertion nor a human proof.
func handleReply(svc *Service, cfg Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		request := r.PathValue("request")
		var body replyBody
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine,
				Message: "malformed JSON body: a reply carries \"text\" and, optionally, \"from\""})
			return
		}
		send := sendBody{Text: body.Text, From: body.From}
		target := replyTarget{request: request}

		p, hasPrincipal := principalOf(r)
		received := p.isSession() && svc.requests.received(p.session.Handle, machine, request)
		noSuchRequest := &fleet.Error{Kind: fleet.ErrorNotFound, Machine: machine, Reason: fleet.ReasonNoSuchRequest,
			Message: "there is no such request for this caller to answer"}

		// The id goes on into a record lookup and, for a peer, into its URL.
		if !validRequestID(request) {
			writeError(w, noSuchRequest)
			return
		}

		if machine != svc.Self() {
			// The owner of the request judges it. Only a session that received it
			// may ask this machine to carry the reply there; with no principal
			// table, anyone holding the id may.
			if hasPrincipal && !received {
				writeError(w, noSuchRequest)
				return
			}
			svc.serveSend(w, r, cfg, send, &target)
			return
		}

		rec, ok := svc.requests.outbound(request)
		// Who may answer: the session that received it, the peer it was sent to,
		// or, with no principal table, anyone holding the id.
		if !ok || (hasPrincipal && !received && (p.isSession() || p.Name != string(rec.Machine))) {
			writeError(w, noSuchRequest)
			return
		}
		rec, sender, ferr := svc.requestSender(r.Context(), requestFrom(r), request, parseDeadline(r))
		if ferr != nil {
			writeError(w, ferr)
			return
		}
		target.handle, target.runtime, target.startedAt = rec.Handle, sender.Runtime, sender.StartedAt
		r.SetPathValue("id", sender.ID)
		// This route names no session, so mutating() saw none: the mark of a paced
		// relaunch (muster #714) is checked here, on the one the reply goes to.
		done, free := svc.relaunch.admit(sender.ID, sender.Runtime)
		if !free {
			writeError(w, relaunchingRefusal(machine, sender.ID))
			return
		}
		defer done()
		svc.serveSend(w, r, cfg, send, &target)
	}
}

// requestSender is resolveSender for the session that sent request, across a paced
// relaunch of it (muster #766): while the run is replacing that session the answer
// is retryable, not "closed", and once its records have moved the new session is
// resolved. rec is the record as it was resolved.
func (svc *Service) requestSender(ctx context.Context, req fleet.Request, request string, deadline time.Duration) (outboundRequest, senderAddress, *fleet.Error) {
	rec, ok := svc.requests.outbound(request)
	if !ok {
		return rec, senderAddress{}, noSuchRequest(svc.Self())
	}
	for {
		sender, ferr := svc.resolveSender(ctx, req, rec.Handle, deadline)
		if ferr == nil || ferr.Reason != fleet.ReasonSenderClosed {
			return rec, sender, ferr
		}
		if id, replacing := svc.relaunch.replacing(rec.Handle); replacing {
			return rec, senderAddress{}, relaunchingRefusal(svc.Self(), id)
		}
		// In this order: no row holds the handle, so a move has been written.
		next, ok := svc.requests.outbound(request)
		if !ok || next.Handle == rec.Handle {
			return rec, sender, ferr
		}
		rec = next
	}
}

// senderAddress is the session a request was sent by, as it is called now.
type senderAddress struct {
	Runtime fleet.RuntimeId
	ID      string
	// StartedAt goes with a write to that id (muster #938): the check made here
	// and the write are two steps, and a new session can take the name between
	// them. Nil when the runtime reports no start time, and the write is then by
	// name alone.
	StartedAt *fleet.Timestamp
}

// resolveSender turns a handle into the session it names now. It first lists
// the one runtime that session belongs to, which ends the records of sessions
// that are gone or replaced, so a name a new session took never receives what
// was meant for the old one. The session's own row, with the start time on its
// record, is proof that it is open even when the listing is not complete: one
// unread screen elsewhere says nothing about it. Without that row, a listing that
// could not be completed proves nothing, and is answered retryable rather than
// "closed".
func (svc *Service) resolveSender(ctx context.Context, req fleet.Request, handle string, deadline time.Duration) (senderAddress, *fleet.Error) {
	closed := &fleet.Error{Kind: fleet.ErrorNotFound, Machine: svc.Self(), Reason: fleet.ReasonSenderClosed,
		Message: "that session has closed: the reply was not delivered to any session"}
	creds := svc.sessionCredentialStore()
	id, ok := creds.Resolve(handle)
	if !ok {
		return senderAddress{}, closed
	}
	rows, complete := svc.reconcileRuntime(ctx, req, id.Runtime, deadline)
	if id, ok = creds.Resolve(handle); !ok {
		return senderAddress{}, closed
	}
	if !complete && !creds.Shows(handle, rows) {
		return senderAddress{}, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: svc.Self(), Retryable: true,
			Message: "this machine could not verify that the sending session is still open: send the reply again"}
	}
	return senderAddress{Runtime: id.Runtime, ID: id.ID, StartedAt: id.StartedAt}, nil
}
