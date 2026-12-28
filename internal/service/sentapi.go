package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
)

// The routes over what a session sent (muster #739): the read, and the report a
// peer makes of how a message it held ended.

const (
	// sentPattern is where what one session sent is read.
	sentPattern = "GET /v1/machines/{machine}/sessions/{id}/sent"
	// sentOutcomePattern is where a peer says how a held message ended. machine
	// is the sending session's, and message the id of its entry there.
	sentOutcomePattern = "POST /v1/machines/{machine}/sent/{message}/outcome"
)

const (
	defaultSentLimit = 50
	maxSentLimit     = sentPerSession
)

// isSentPath and isSentOutcomePath match the two routes' exact shapes: a session
// may be named "sent" or "outcome", so a suffix says nothing.
func isSentPath(path string) bool {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	return len(seg) == 6 && seg[0] == "v1" && seg[1] == "machines" && seg[3] == "sessions" && seg[5] == "sent"
}

func isSentOutcomePath(path string) bool {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	return len(seg) == 6 && seg[0] == "v1" && seg[1] == "machines" && seg[3] == "sent" && seg[5] == "outcome"
}

// handleSent answers sentPattern. It gives back message text, so it sits behind
// the record grant (recordGate) and the operator's record switch, and leaves the
// same content-read line. The machine of the sending session answers from its own
// store and asks no peer about any message.
func handleSent(svc *Service, refuse bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		id := r.PathValue("id")
		r = withTiming(r)

		aw := &auditWriter{ResponseWriter: w}
		w = aw
		entries := 0
		read := contentRead{}
		reason := ""
		defer func() { logContentRead(r, machine, id, entries, aw, read, reason) }()

		if refuse {
			reason = fleet.ReasonRecordOff
			writeError(w, &fleet.Error{
				Kind:    fleet.ErrorUnsupported,
				Reason:  fleet.ReasonRecordOff,
				Machine: svc.Self(),
				Message: "this machine does not serve what sessions wrote: its operator set \"refuseRecordReads\": true " +
					"in the config file (#441), which covers what a session sent too (#739). The operator of " +
					string(svc.Self()) + " decides this.",
			})
			return
		}

		limit := defaultSentLimit
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > maxSentLimit {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine,
					Message: "limit must be an integer from 1 to " + strconv.Itoa(maxSentLimit)})
				return
			}
			limit = n
		}
		req := requestFrom(r)
		if r.URL.Query().Get("startedAt") != "" && req.Expect.StartedAt == nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine,
				Message: "startedAt is not an RFC 3339 timestamp"})
			return
		}
		read.kind, read.limit = "sent", limit

		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		d, runtime := a.Target.Driver, a.Target.Runtime
		id = a.Target.Ref.ID

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		var page fleet.SentPage
		if machine == svc.Self() {
			var ferr *fleet.Error
			if page, ferr = svc.sentBy(ctx, req, runtime, id, limit, parseDeadline(r)); ferr != nil {
				writeError(w, ferr)
				return
			}
		} else {
			reader, ok := d.(driver.SentReader)
			if !ok {
				writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: machine,
					Message: "this runtime cannot report what a session sent"})
				return
			}
			var err error
			if page, err = reader.Sent(ctx, req, fleet.SessionRef{Machine: machine, ID: id}, limit); err != nil {
				writeDriverError(w, machine, deadline, err)
				return
			}
		}
		if page.Messages == nil {
			page.Messages = []fleet.SentMessage{}
		}
		entries = len(page.Messages)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, page)
	}
}

// sentBy reads what the session now at (runtime, id) of this machine sent. The
// runtime is listed first, which ends the credentials of sessions that are gone
// or replaced, so a session never reads what an earlier holder of its name sent,
// except what a paced relaunch moved to it as the same conversation (muster #978).
func (s *Service) sentBy(ctx context.Context, req fleet.Request, runtime fleet.RuntimeId, id string, limit int,
	deadline time.Duration) (fleet.SentPage, *fleet.Error) {
	rows, complete := s.reconcileRuntime(ctx, req, runtime, deadline)
	unsure := &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: s.self, Retryable: true,
		Message: "this machine could not verify which session is under that id: ask again"}
	if want := req.Expect.StartedAt; want != nil {
		i := slices.IndexFunc(rows, func(row fleet.Session) bool { return row.ID == id })
		if i < 0 && !complete {
			return fleet.SentPage{}, unsure
		}
		if i < 0 || rows[i].StartedAt == nil || !rows[i].StartedAt.Equal(*want) {
			return fleet.SentPage{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: s.self,
				Message: "the session under that id is not the one that started at that time"}
		}
	}
	handle := ""
	if creds := s.sessionCredentialStore(); creds != nil {
		if h, ok := creds.HandleOf(runtime, id); ok {
			if !complete && !creds.Shows(h, rows) {
				return fleet.SentPage{}, unsure
			}
			handle = h
		}
	}
	// A session with no credential of its own has sent nothing under one.
	return s.sent.page(handle, limit), nil
}

// handleSentOutcome answers sentOutcomePattern. Only the peer a message went to
// may say how it ended; with no principal table, whoever holds the id may.
func handleSentOutcome(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		message := r.PathValue("message")
		var body fleet.SentReport
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil || !validSentReport(body) {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine,
				Message: "a report carries \"state\" (released, expired, cancelled, refused or ended) and, optionally, " +
					"\"outcome\", \"reason\" and \"holdId\""})
			return
		}
		missing := &fleet.Error{Kind: fleet.ErrorNotFound, Machine: machine,
			Message: "there is no such sent message for this caller"}
		p, named := principalOf(r)
		if machine != svc.Self() || p.isSession() || !plainValue(message, maxActingPartBytes) {
			writeError(w, missing)
			return
		}
		from := fleet.MachineId("")
		if named {
			from = fleet.MachineId(p.Name)
		}
		if !svc.sent.report(message, from, sentUpdate{
			outcome: sentOutcomeOfEnding(body.State, body.Outcome), receipt: body.Outcome,
			reason: body.Reason, holdID: body.HoldID,
		}) {
			writeError(w, missing)
			return
		}
		writeJSON(w, http.StatusOK, fleet.Ack{Accepted: true})
	}
}

func validSentReport(b fleet.SentReport) bool {
	switch b.State {
	case fleet.HoldReleased, fleet.HoldExpired, fleet.HoldCancelled, fleet.HoldRefused, fleet.HoldEnded:
	default:
		return false
	}
	return (b.Outcome == "" || b.Outcome.Accepted() || b.Outcome == fleet.OutcomeRefused ||
		b.Outcome == fleet.OutcomeStalled || b.Outcome == fleet.OutcomeUnknown || b.Outcome == fleet.OutcomeEnded) &&
		(b.HoldID == "" || plainValue(b.HoldID, maxActingPartBytes))
}

// relayReports hands over every due report of how a held message ended, through
// the loop that relays stop notices. A report stays until the peer has it, says
// it knows no such message or has no such route, or it expires.
func (s *Service) relayReports(ctx context.Context) {
	ss := s.stops
	down := map[fleet.MachineId]bool{}
	for _, r := range ss.dueReports() {
		if ctx.Err() != nil {
			return
		}
		if down[r.Origin] {
			ss.delayReport(r)
			continue
		}
		peer, ok := s.peerDrivers()[r.Origin].(driver.OutcomeRelayer)
		if !ok {
			ss.delayReport(r) // not configured right now
			continue
		}
		err := peer.RelayOutcome(ctx, s.peerRequest(), r.Message, r.Report)
		var ferr *fleet.Error
		switch {
		case err == nil:
			ss.dropReport(r)
		case errors.As(err, &ferr) && stopVerdict(ferr) == stopMoot:
			ss.dropReport(r)
		default:
			down[r.Origin] = true
			ss.delayReport(r)
		}
	}
}

// messageReceipt is what a send that a peer's session made is told about the
// session it reached and about what follows. Nil when the send named no message
// id, or it cannot be believed.
func (s *Service) messageReceipt(cfg Config, origin fleet.MachineId, runtime fleet.RuntimeId, id string) *fleet.MessageReceipt {
	name := s.history.nameOf(runtime, id)
	if name == "" {
		name = id
	}
	return &fleet.MessageReceipt{Session: id, Name: logtext.Clip(name, maxSessionIDBytes), OutcomeFollows: s.canSendBack(cfg, origin)}
}
