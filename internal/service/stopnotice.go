package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// What the machines of a request tell each other about a stop (muster #718): the
// notice, relayed to the machine that sent the request and written there into the
// session that sent it, and the read of the receiver's final message.

const (
	// stopPattern is where a peer says that its session stopped without replying.
	stopPattern = "POST /v1/machines/{machine}/requests/{request}/stop"
	// finalMessagePattern is where the final message kept for a request is read.
	finalMessagePattern = "GET /v1/machines/{machine}/requests/{request}/final-message"
)

// stopNoticePrincipal names who a notice comes from: one name for each receiving
// session, so the bounds on what waits are counted for each apart.
const stopNoticePrincipal = "muster:notice:"

// ---------------------------------------------------------------------------
// The receiving machine: relaying
// ---------------------------------------------------------------------------

// What became of handing a notice over.
type stopHandover int

const (
	stopTold  stopHandover = iota // the sending machine has it
	stopRetry                     // it could not be told now
	stopMoot                      // there is nobody to tell any more
)

// relayStops hands over every pending notice that is due, oldest request first and
// each request's own in the order they were found.
func (s *Service) relayStops(ctx context.Context) {
	ss := s.stops
	ss.mu.Lock()
	now := ss.now()
	var due []stopWatch
	for _, w := range ss.orderedLocked() {
		if len(w.Pending) > 0 && !now.Before(w.relay.at) {
			due = append(due, *w)
		}
	}
	ss.mu.Unlock()
	// One peer that did not answer is not asked again for its other requests in
	// the same pass.
	down := map[fleet.MachineId]bool{}
	for _, w := range due {
		if ctx.Err() != nil {
			return
		}
		later := down[w.Origin]
		for _, reason := range slices.Clone(w.Pending) {
			if later {
				break
			}
			if _, known := s.requests.inboundState(w.Origin, w.Request); !known {
				ss.forget(w.key())
				break
			}
			switch s.handOver(ctx, w.key(), reason) {
			case stopTold:
				ss.sent(w.key(), reason)
			case stopMoot:
				ss.end(w.key(), "")
			case stopRetry:
				later = true
				down[w.Origin] = w.Origin != s.self
			}
		}
		if later {
			ss.mu.Lock()
			if live := ss.watches[w.key()]; live != nil {
				live.relay.next(ss.now(), false, ss.least, ss.most)
			}
			ss.mu.Unlock()
		}
	}
}

// handOver tells the machine that sent a request about one stop.
func (s *Service) handOver(ctx context.Context, key stopKey, reason string) stopHandover {
	if key.origin == s.self {
		if ferr := s.noticeStop(ctx, key.request, reason, ""); ferr != nil {
			return stopVerdict(ferr)
		}
		return stopTold
	}
	peer, ok := s.peerDrivers()[key.origin].(driver.StopRelayer)
	if !ok {
		return stopRetry // not configured right now
	}
	if err := peer.RelayStop(ctx, s.peerRequest(), key.request, reason); err != nil {
		var ferr *fleet.Error
		if !errors.As(err, &ferr) {
			return stopRetry
		}
		return stopVerdict(ferr)
	}
	return stopTold
}

// stopVerdict reads why a notice was not taken. No such request, a sender that has
// closed and a machine that has no such route are all "nobody to tell". Everything
// else may pass; a gateway's bare 502 arrives here as "invalid".
func stopVerdict(ferr *fleet.Error) stopHandover {
	switch ferr.Kind {
	case fleet.ErrorNotFound, fleet.ErrorUnsupported:
		return stopMoot
	}
	return stopRetry
}

// ---------------------------------------------------------------------------
// The sending machine: telling the session
// ---------------------------------------------------------------------------

// stopNoticeText is the whole of a notice, composed on the sending machine. The id
// is the one the send named, cleaned as a label is; nothing in it is a peer's
// text. number is 0 when the sender was never told one.
func stopNoticeText(number int, id string, machine fleet.MachineId, reason string) string {
	name := driver.LabelName(id)
	if name == "" {
		name = "unidentified"
	}
	request := "request"
	if number > 0 {
		request += " #" + strconv.Itoa(number)
	}
	return request + ": session " + name + " on " + string(machine) + " stopped: " + reason
}

// noticeStop writes one stop notice into the session that sent a request. from is
// the peer that says so, empty for this machine itself. Nil means this machine has
// the notice and need not be told again: it was delivered, is held for the
// session, was told before, or is no longer wanted because the request was
// answered or closed.
func (s *Service) noticeStop(ctx context.Context, request, reason string, from fleet.MachineId) *fleet.Error {
	rec, ok := s.requests.outbound(request)
	if !ok || (from != "" && from != rec.Machine) {
		return noSuchRequest(s.self)
	}
	if rec.closed() || slices.Contains(rec.Notified, reason) {
		return nil
	}
	// muster #739: the sender's list says so whether or not the notice can be
	// written into it just now.
	if stopReasonFinal(reason) {
		s.sent.stopped(request, reason)
	}
	// One at a time for a request: a relay repeated while the first is still being
	// written must not be answered as if that one had arrived.
	ss := s.stops
	ss.mu.Lock()
	if ss.delivering[request] {
		ss.mu.Unlock()
		return &fleet.Error{Kind: fleet.ErrorConflict, Machine: s.self, Retryable: true,
			Message: "a notice for this request is being written right now: send it again"}
	}
	ss.delivering[request] = true
	ss.mu.Unlock()
	defer func() {
		ss.mu.Lock()
		delete(ss.delivering, request)
		ss.mu.Unlock()
	}()

	// muster #766: a session being relaunched is told afterwards, not given up on.
	_, sender, ferr := s.requestSender(ctx, fleet.Request{}, request, 0)
	if ferr != nil {
		return ferr
	}
	// The mark of a paced relaunch is checked as for a reply.
	done, free := s.relaunch.admit(sender.ID, sender.Runtime)
	if !free {
		return relaunchingRefusal(s.self, sender.ID)
	}
	defer done()

	r, err := http.NewRequestWithContext(
		withPrincipal(ctx, Principal{Kind: PrincipalService, Name: stopNoticePrincipal + string(rec.Machine) + "/" + rec.Session}),
		http.MethodPost, "http://127.0.0.1/v1/machines/"+url.PathEscape(string(s.self))+"/sessions/"+url.PathEscape(sender.ID)+"/input", http.NoBody)
	if err != nil {
		return &fleet.Error{Kind: fleet.ErrorInvalid, Machine: s.self, Message: "the notice could not be addressed"}
	}
	r.SetPathValue("machine", string(s.self))
	r.SetPathValue("id", sender.ID)

	// Written down before it is sent, and taken back only when nothing was
	// written: a stop in between loses at most this one notice, and none is ever
	// delivered twice.
	if !s.requests.noteNotified(request, reason) {
		return nil
	}
	out := &bufferedResponse{header: http.Header{}}
	s.serveSend(out, r, Config{}, sendBody{
		Text: stopNoticeText(rec.Number, rec.Session, rec.Machine, reason),
		From: &fleet.MessageFrom{Agent: "muster"},
	}, &replyTarget{handle: rec.Handle, runtime: sender.Runtime, startedAt: sender.StartedAt})

	var receipt fleet.DeliveryReceipt
	if out.status == http.StatusOK && json.Unmarshal(out.body.Bytes(), &receipt) == nil &&
		(receipt.Outcome == fleet.OutcomeRefused || receipt.Outcome == fleet.OutcomeStalled) {
		s.requests.clearNotified(request, reason)
		return &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: s.self, Retryable: true,
			Message: "the notice was not written: " + receipt.Reason}
	}
	return nil
}

func noSuchRequest(machine fleet.MachineId) *fleet.Error {
	return &fleet.Error{Kind: fleet.ErrorNotFound, Machine: machine, Reason: fleet.ReasonNoSuchRequest,
		Message: "there is no such request for this caller"}
}

// stopBody is the body of stopPattern: the reason and nothing else, so no text of
// a peer's reaches a session.
type stopBody struct {
	Reason string `json:"reason"`
}

// handleStop answers stopPattern. Only the peer a request was sent to may say that
// its session stopped; with no principal table, whoever holds the id may.
func handleStop(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		request := r.PathValue("request")
		var body stopBody
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil || !validStopReason(body.Reason) {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine,
				Message: "a stop carries \"reason\" alone, one of: " + strings.Join([]string{stopReasonFinished, stopReasonFailed,
					stopReasonClosed, stopReasonWaiting, stopReasonUsageLimit}, ", ")})
			return
		}
		p, named := principalOf(r)
		if machine != svc.Self() || !validRequestID(request) || p.isSession() {
			writeError(w, noSuchRequest(machine))
			return
		}
		from := fleet.MachineId("")
		if named {
			from = fleet.MachineId(p.Name)
		}
		// This service's own send from here on: a peer that stops waiting for the
		// answer must not cut it short, and asks again.
		if ferr := svc.noticeStop(svc.stops.ctx, request, body.Reason, from); ferr != nil {
			writeError(w, ferr)
			return
		}
		writeJSON(w, http.StatusOK, fleet.Ack{Accepted: true})
	}
}

// ---------------------------------------------------------------------------
// The final message
// ---------------------------------------------------------------------------

// finalMessage is what this machine kept for a request one of its sessions got.
func (s *Service) finalMessage(key stopKey) fleet.FinalMessage {
	none := func(reason string) fleet.FinalMessage {
		return fleet.FinalMessage{Status: fleet.FinalMessageNone, Reason: reason}
	}
	w, ok := s.stops.get(key)
	answered, _ := s.requests.inboundState(key.origin, key.request)
	switch {
	case answered:
		return none(stopReplied)
	case !ok:
		return none("nothing is kept for this request")
	case w.Answer != nil:
		return fleet.FinalMessage{Status: fleet.FinalMessageAnswer, Text: w.Answer.Text, Truncated: w.Answer.Truncated}
	case w.NoAnswer != "":
		return none(w.NoAnswer)
	case w.has(stopReasonFinished) || w.has(stopReasonFailed):
		return none("the final message is no longer kept")
	case w.has(stopReasonClosed):
		return none("the session closed before its turn was seen to end")
	case w.Cannot != "":
		return none(w.Cannot)
	}
	return fleet.FinalMessage{Status: fleet.FinalMessageNotFinished, Reason: "the session has not finished with this request yet"}
}

// ownsRequest reports whether a principal is the very session that sent a request
// of this machine.
func (s *Service) ownsRequest(p Principal, request string) (outboundRequest, bool) {
	rec, ok := s.requests.outbound(request)
	return rec, ok && p.isSession() && p.session.Handle == rec.Handle
}

// handleFinalMessage answers finalMessagePattern. machine is the one that sent the
// request. There, the session that sent it reads, and a request that went to a
// peer is asked of that peer; on the peer, only the machine that sent it may ask,
// which has made the check on the session. Everybody else is told there is no such
// request.
func handleFinalMessage(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := fleet.MachineId(r.PathValue("machine"))
		request := r.PathValue("request")
		p, named := principalOf(r)
		if named && !p.Allows(GrantSend) {
			denied := &fleet.Error{Kind: fleet.ErrorUnauthorized, Machine: origin,
				Message: "principal " + p.Name + " does not hold the send grant (§6), which reading the final message " +
					"of a request takes: the same grant as sending the request. Every grant defaults to denied."}
			logDenied(p, GrantSend, origin, r, denied)
			writeError(w, denied)
			return
		}
		if !validRequestID(request) {
			writeError(w, noSuchRequest(origin))
			return
		}
		if origin != svc.Self() {
			if _, known := svc.requests.inboundState(origin, request); !known || (named && p.Name != string(origin)) {
				writeError(w, noSuchRequest(origin))
				return
			}
			writeJSON(w, http.StatusOK, svc.finalMessage(stopKey{origin, request}))
			return
		}
		rec, owns := svc.ownsRequest(p, request)
		if rec.ID == "" || (named && !owns) {
			writeError(w, noSuchRequest(origin))
			return
		}
		if rec.Machine == svc.Self() {
			writeJSON(w, http.StatusOK, svc.finalMessage(stopKey{origin, request}))
			return
		}
		d := svc.peerDrivers()[rec.Machine]
		relay, ok := d.(driver.StopRelayer)
		if !ok {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: rec.Machine,
				Message: "the machine this request went to is not one this service can ask"})
			return
		}
		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(r.Context(), deadline)
		defer cancel()
		out, err := relay.FinalMessage(ctx, requestFrom(r), origin, request)
		if err != nil {
			writeDriverError(w, rec.Machine, deadline, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}
