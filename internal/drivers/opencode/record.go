package opencode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Reading back a session's record (muster #443, on the route of #441 and the kinds
// of #442).
//
// # The boundary, and where it is enforced
//
// What may be read is decided in recordclassify.go and nowhere downstream: this file
// walks and pages what that allow-list returns, and the service, the relay and the
// wire type carry it without looking.
//
// # The cursor
//
// The runtime pages its message list from the tail with `limit` and backwards with an
// opaque `before`; it has no "after". So `since` cannot be an offset: it names a
// position inside one message, and a read finds that message again by widening a tail
// window until it is inside it (the way turns does, turns.go). The cursor carries the
// session id and its start, so one presented against another conversation is told
// apart from one whose message the record no longer holds; both are the caller's stale
// belief, and both are ErrAmbiguousTarget.
//
// The position is: the message, how many of its parts are consumed, how many of the
// entries of the next part were sent (a completed call that returned images is one
// part and several entries, and a page may end between them), and the calls of that
// message that went out `running` and have not gone out again.
//
// # A message still being written
//
// An assistant message without a completion time is in flight. Unlike turns, which
// returns it whole once it is done, the record returns its SETTLED PARTS as they
// settle, so a viewer of a live session sees what the agent said and is doing now. A
// part settles when the runtime has written its end or has moved on to the next part;
// nothing past an unsettled part is read.
//
// A tool call goes out as soon as the runtime says it is running, with status
// "running", and its id is kept in the cursor. When a later read finds the call
// finished, the page carries that same message again, complete: the same `tool.id`,
// the call's own `at`, in front of whatever is new. The rule for a client is the one
// ADR 442 gives: a `tool` message whose `tool.id` you already hold replaces it. The
// cursor never leaves a message while one of its calls is pending, so the set it
// carries is the running calls of one model round and cannot grow without bound.
//
// A message the runtime never finished (a cut-off turn, muster #282) is passed over
// only when a LATER assistant message exists: the runtime is sequential within a
// session, so the earlier one can then only be a remnant. A call in it that never got
// an outcome goes out `error`, with no result, which is what an interrupted call is
// everywhere else in this record. A trailing unfinished message stays held, which
// fails closed and needs no status read.

// # Sub-tasks (muster #531)
//
// A `task` call's child session is read when the walk reaches the call, and its
// entries are emitted after the call's own, each with `parent` set to the call's id
// (recordchild.go says how the child is found and checked). The cursor then holds a
// position inside the child, `x`, nested the same way for a sub-task of a sub-task.
// While the call runs it is owed (`w`) and carries that position there.
//
// # A call carried past its message (muster #699)
//
// On the 2.x wire the runtime stamps a delegated sub-task's call completed the moment
// it is handed off, before the child has answered. The translator holds such a call
// running and marks it (`background`), and because the runtime also finishes the
// parent's message then, the reader meets the open call inside a message the runtime
// has already finished — the shape a remnant has, which everywhere else is closed as
// interrupted. These calls are instead CARRIED past their message: the cursor names
// the message (recordPending.Msg, which a call of a live message does not) and keeps
// the call, and a later read resolves it from the whole list, wherever the cursor has
// moved, so a call of an older message still completes. The read's window must then
// hold the carried call's message, not only the cursor's own. A call whose child can
// no longer report (its session is gone, or it named none) ends as an interrupted
// call and is let go, never carried for ever. Only a call the translator marked is
// carried: every other unfinished call in a finished message is an interrupted
// remnant, exactly as before.

const (
	recordCursorVersion = "o1"

	// recordMaxPending bounds the calls one cursor may carry, and so how much a
	// presented cursor can make a read do.
	recordMaxPending = 64
)

var (
	_ driver.RecordReader      = (*Driver)(nil)
	_ driver.RecordMediaReader = (*Driver)(nil)
)

// Record implements driver.RecordReader.
func (d *Driver) Record(ctx context.Context, req fleet.Request, ref fleet.SessionRef, q fleet.RecordQuery) (page fleet.RecordPage, err error) {
	limit := q.Limit
	if limit == 0 {
		limit = fleet.DefaultRecordLimit
	}
	if limit < 0 || limit > fleet.MaxRecordLimit {
		return fleet.RecordPage{}, fmt.Errorf("limit must be between 1 and %d", fleet.MaxRecordLimit)
	}
	// muster #673: a read whose session was closed while it waited answers
	// not_found, not unreachable.
	defer func() { err = d.goneSince(ref.ID, err) }()

	ctx, cancel := d.bounded(ctx)
	defer cancel()
	if q.Since != "" && q.Before == "" {
		if page, ok := d.recordUnchanged(req, ref, q.Since); ok {
			return page, nil
		}
	}
	srv, created, err := d.openRead(ctx, req, ref, "record")
	if err != nil {
		return fleet.RecordPage{}, err
	}
	gen := srv.status.recordGeneration()
	page, err = d.recordPage(ctx, srv, ref, created, q, limit)
	if err != nil {
		return page, err
	}
	if q.Since != "" && q.Before == "" && len(page.Messages) == 0 {
		srv.status.keepRecord(ref.ID, recordMemo{since: q.Since, next: page.Next, created: created, at: d.now()}, gen)
	}
	return page, err
}

// goneSince turns a read failure into not_found when the session was forgotten
// while the read waited (muster #673). A close removes the id from this driver's
// own record; a read that was in flight when that happened is reading a session
// that is gone, not one whose runtime is merely silent. Without this, a read that
// met a closing session answers `unreachable` — and, at the service, a resolution
// probe that raced the close answers 400 about `?runtime=`, both wrong.
//
// A driver that has been shut down is a different case: Shutdown empties the
// record (opencode.go), so "no longer held" says nothing, and the session is
// still there after a restart. Such a read answers a plain, reasonless,
// retryable unreachable ("this service is stopping"), never not_found.
//
// The old error is not wrapped with %w: writeDriverError adopts any *fleet.Error
// it finds and would answer 504 again.
func (d *Driver) goneSince(id string, err error) error {
	if err == nil {
		return err
	}
	// A shut-down driver is checked FIRST: Shutdown empties the record, so a
	// read that met the emptied record answers ErrNoSuchSession ("no longer
	// held") even though the session is still there after a restart. That must
	// become the plain retryable unreachable below, not not_found (#673 rework).
	if d.shutDown() {
		if errors.Is(err, fleet.ErrNoSuchSession) {
			return &fleet.Error{
				Kind:      fleet.ErrorUnreachable,
				Message:   "opencode: this service is stopping; the session was not read",
				Machine:   d.machine,
				Retryable: true,
			}
		}
		return err
	}
	if errors.Is(err, fleet.ErrNoSuchSession) {
		return err
	}
	if _, ok := d.wasSeen(id); !ok {
		return fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, id)
	}
	return err
}

// recordUnchanged answers a `since` read from memory when the last read from the
// same cursor found nothing new and nothing since says the record moved (muster
// #558): no request to the runtime at all. The checks that need no request still
// run, so a parked, exited or unknown session gets its own answer from the full
// path, and so does a caller whose startedAt names another incarnation.
func (d *Driver) recordUnchanged(req fleet.Request, ref fleet.SessionRef, since string) (fleet.RecordPage, bool) {
	known, ok := d.wasSeen(ref.ID)
	if !ok || d.requireLive(known) != nil {
		return fleet.RecordPage{}, false
	}
	switch d.phaseOf(known.srv) {
	case phaseParked, phaseWedged, phaseExited:
		return fleet.RecordPage{}, false
	}
	m, ok := known.srv.status.recordUnchanged(ref.ID, since, d.now(), d.statusTTL.bus)
	if !ok {
		return fleet.RecordPage{}, false
	}
	if want := req.Expect.StartedAt; want != nil && !m.created.Equal(*want) {
		return fleet.RecordPage{}, false
	}
	return fleet.RecordPage{Messages: []fleet.RecordMessage{}, Next: m.next, Format: fleet.RecordFormat}, true
}

// recordHead is the cursor Record(since="") answers as `next` right now, read the
// way Record reads it and without a caller's request: what the stream mints a
// session.record event's cursor from (muster #444). One code path decides what a
// cursor means, so the event's cursor resumes after the last entry by construction.
// The page it reads is discarded; only the cursor and the session's start leave.
func (d *Driver) recordHead(ctx context.Context, ref fleet.SessionRef) (cursor string, started time.Time, err error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	srv, created, err := d.openRead(ctx, fleet.Request{}, ref, "record")
	if err != nil {
		return "", time.Time{}, err
	}
	page, err := d.recordPage(ctx, srv, ref, created, fleet.RecordQuery{}, 1)
	if err != nil {
		return "", time.Time{}, err
	}
	return page.Next, created, nil
}

// recordPage is the read Record and recordHead share, after the session has been
// opened and corroborated and the limit validated.
func (d *Driver) recordPage(ctx context.Context, srv *server, ref fleet.SessionRef, created time.Time, q fleet.RecordQuery, limit int) (fleet.RecordPage, error) {
	sc := recordScope{session: ref.ID, created: created.UnixMilli(), links: d.recordLinksOf(srv, ref.ID)}

	if q.Before != "" {
		if q.Since != "" {
			return fleet.RecordPage{}, errors.New("since and before are mutually exclusive")
		}
		return d.recordPageBefore(ctx, srv, sc, q.Before, limit)
	}

	var cur recordCursor
	if q.Since != "" {
		c, err := readRecordCursor(q.Since, sc)
		if err != nil {
			return fleet.RecordPage{}, err
		}
		cur = c
	}

	recs, whole, err := d.readRecordMessages(ctx, srv, sc, q.Since != "", cur, limit)
	if err != nil {
		return fleet.RecordPage{}, err
	}
	res := d.newRecordResolver(ctx, srv)

	if q.Since != "" {
		msgs, next, err := walkRecord(recs, cur, limit, sc, res)
		if err != nil {
			return fleet.RecordPage{}, err
		}
		if msgs == nil {
			msgs = []fleet.RecordMessage{}
		}
		return fleet.RecordPage{Messages: msgs, Next: next.encode(sc), Format: fleet.RecordFormat}, nil
	}

	all, next, marks, err := walkRecordMarked(recs, recordCursor{P: -1}, -1, sc, res)
	if err != nil {
		return fleet.RecordPage{}, err
	}
	start := 0
	if len(all) > limit {
		start = len(all) - limit
	}
	msgs := all[start:]
	if msgs == nil {
		msgs = []fleet.RecordMessage{}
	}
	page := fleet.RecordPage{Messages: msgs, Next: next.encode(sc), Format: fleet.RecordFormat}
	page.Prev, page.HasOlder = olderCursor(sc, recs, marks, start, whole)
	return page, nil
}

// recordPageBefore reads the entries before the place a backward cursor names
// (muster #529): the window widens until it holds the cursor's message and a
// page's worth of entries before it, or is the whole record.
func (d *Driver) recordPageBefore(ctx context.Context, srv *server, sc recordScope, before string, limit int) (fleet.RecordPage, error) {
	cut, err := readBeforeCursor(before, sc)
	if err != nil {
		return fleet.RecordPage{}, err
	}
	window := turnsWindowStart
	for {
		path := "/session/" + url.PathEscape(sc.session) + "/message"
		if window > 0 {
			path += "?limit=" + strconv.Itoa(window)
		}
		var raw []json.RawMessage
		if err := d.do(ctx, srv, "GET", path, nil, &raw); err != nil {
			if isNotFound(err) {
				return fleet.RecordPage{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, sc.session)
			}
			return fleet.RecordPage{}, err
		}
		recs := make([]recordMessage, 0, len(raw))
		for _, r := range raw {
			recs = append(recs, classifyRecordMessage(r, sc))
		}
		whole := window == 0 || len(raw) < window

		if indexOfRecord(recs, cut.M) >= 0 {
			all, _, marks, err := walkRecordMarked(recs, recordCursor{P: -1}, -1, sc, d.newRecordResolver(ctx, srv))
			if err != nil {
				return fleet.RecordPage{}, err
			}
			end, ok := entriesBefore(marks, cut)
			if !ok {
				return fleet.RecordPage{}, staleBeforeCursor()
			}
			if end >= limit || whole {
				start := end - limit
				if start < 0 {
					start = 0
				}
				msgs := all[start:end]
				if msgs == nil {
					msgs = []fleet.RecordMessage{}
				}
				page := fleet.RecordPage{Messages: msgs, Next: "", Format: fleet.RecordFormat}
				page.Prev, page.HasOlder = olderCursor(sc, recs, marks, start, whole)
				return page, nil
			}
		} else if whole {
			return fleet.RecordPage{}, staleBeforeCursor()
		}

		window *= turnsWindowGrowth
		if window > turnsWindowMax {
			window = 0
		}
	}
}

// recordMark says where one message's entries end in the flat list of a walk.
type recordMark struct {
	id  string
	end int
}

// entriesBefore is how many entries of the walk lie before the place a backward
// cursor names. False when the message is not in the walk or holds fewer entries
// than the cursor counted (it was edited since).
func entriesBefore(marks []recordMark, cut beforeCursor) (int, bool) {
	prev := 0
	for _, m := range marks {
		if m.id == cut.M {
			if cut.N > m.end-prev {
				return 0, false
			}
			return prev + cut.N, true
		}
		prev = m.end
	}
	return 0, false
}

// olderCursor is what a page whose first entry is entry `start` of the walk says
// about what lies before it: the cursor to read it from, and whether there is
// anything. Entries before `start` are older; so are the messages the window did
// not reach when it was not the whole record.
func olderCursor(sc recordScope, recs []recordMessage, marks []recordMark, start int, whole bool) (string, *bool) {
	older := start > 0 || !whole
	if !older {
		f := false
		return "", &f
	}
	cur := beforeCursor{}
	prev := 0
	for _, m := range marks {
		if m.end > start {
			cur = beforeCursor{M: m.id, N: start - prev}
			break
		}
		prev = m.end
	}
	if cur.M == "" || start == 0 {
		// The walk holds nothing before start: what lies behind is before the
		// first message the window read.
		for i := range recs {
			if recs[i].id != "" {
				cur = beforeCursor{M: recs[i].id}
				break
			}
		}
	}
	if cur.M == "" {
		f := false
		return "", &f
	}
	t := true
	return cur.encode(sc), &t
}

// openRead is what a turns read, a record read and a media read all do before they
// read anything: find the session this driver holds, refuse one that is parked or not
// running, and — §5.4 — read it live so that a recycled id does not hand one
// session's words to a caller who meant another's. The caller bounds ctx.
func (d *Driver) openRead(ctx context.Context, req fleet.Request, ref fleet.SessionRef, what string) (*server, time.Time, error) {
	known, ok := d.wasSeen(ref.ID)
	if !ok {
		return nil, time.Time{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	if err := d.requireLive(known); err != nil {
		return nil, time.Time{}, err
	}
	if d.phaseOf(known.srv) == phaseParked {
		// muster #421: the history lives in the runtime's store, which only its process
		// reads, and a read does not start one (a poll would keep the session awake).
		return nil, time.Time{}, d.parkedError(what)
	}
	srv := known.srv
	if d.phaseOf(srv) == phaseWedged {
		// muster #513: its runtime failed every request and is being replaced; the
		// history is in the store the new process will read, so the read can be repeated.
		return nil, time.Time{}, d.wedgedError(what)
	}
	if d.phaseOf(srv) == phaseExited {
		// muster #506: the fact State reports, not "no answer from the server": a
		// caller told the server is unreachable retries, and one told the session is
		// empty reads a zero — neither is what happened.
		return nil, time.Time{}, &fleet.Error{
			Kind:    fleet.ErrorConflict,
			Message: what + ": " + d.exitedEvidence(srv) + ", so there is nothing to read it from",
			Machine: d.machine,
		}
	}

	var sess wireSession
	if err := d.do(ctx, srv, "GET", "/session/"+url.PathEscape(ref.ID), nil, &sess); err != nil {
		if isNotFound(err) {
			return nil, time.Time{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
		}
		return nil, time.Time{}, err
	}
	created := time.UnixMilli(sess.Time.Created)
	if want := req.Expect.StartedAt; want != nil && !created.Equal(*want) {
		return nil, time.Time{}, fmt.Errorf(
			"%w: id %q now holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, created.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	return srv, created, nil
}

// readRecordMessages reads the smallest tail of the session's message record that
// answers the query, classified. For a read from a cursor that is a tail holding the
// cursor's message and every message a carried call belongs to; for a read of the
// most recent entries it is a tail holding enough of them; a read from the start of
// the record needs all of it. The window widens until it does, and a record that does
// not hold the cursor's message even when read whole is the caller's stale belief.
//
// A carried call (muster #699) names its message, which may be OLDER than the
// cursor's own — the read has moved past it while the call is still open. Missing it
// from a window that is not the whole record would drop the call as if its message
// were deleted, so the window must hold every message a carried call belongs to. One
// that the whole record no longer holds is let go, not an error: the record moved on.
func (d *Driver) readRecordMessages(ctx context.Context, srv *server, sc recordScope, fromCursor bool, cur recordCursor, limit int) ([]recordMessage, bool, error) {
	// A cursor with no anchor is "from the start", which the tail window answers when
	// the record is short, and which widens to the whole record only when it is not
	// (muster #562): a poll with a cursor minted on an empty record, in the first turn
	// of a session, no longer reads everything on every call.
	anchor := cur.M
	held := carriedMessages(cur)
	window := turnsWindowStart
	for {
		path := "/session/" + url.PathEscape(sc.session) + "/message"
		if window > 0 {
			path += "?limit=" + strconv.Itoa(window)
		}
		var raw []json.RawMessage
		if err := d.do(ctx, srv, "GET", path, nil, &raw); err != nil {
			if isNotFound(err) {
				return nil, false, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, sc.session)
			}
			return nil, false, err
		}
		recs := make([]recordMessage, 0, len(raw))
		for _, r := range raw {
			recs = append(recs, classifyRecordMessage(r, sc))
		}
		whole := window == 0 || len(raw) < window

		switch {
		case fromCursor && (anchor != "" || len(held) > 0):
			if recordHolds(recs, anchor) && recordHoldsAll(recs, held) {
				return recs, whole, nil
			}
			if whole {
				if anchor != "" && !recordHolds(recs, anchor) {
					return nil, false, fmt.Errorf(
						"%w: the cursor points at a message this session's record no longer holds (it was deleted or reverted since); read without `since` to start again",
						fleet.ErrAmbiguousTarget)
				}
				// The cursor's message is here (or the cursor is from the start);
				// only a carried call's message it named is gone. Let the call go.
				return recs, whole, nil
			}
		case whole:
			return recs, whole, nil
		case !fromCursor:
			// Without the sub-tasks: they only add entries, so a window that holds a
			// page's worth without them holds one with them.
			if msgs, _, _ := walkRecord(recs, recordCursor{P: -1}, -1, sc, nil); len(msgs) >= limit {
				return recs, whole, nil
			}
		}

		window *= turnsWindowGrowth
		if window > turnsWindowMax {
			window = 0
		}
	}
}

// recordHolds reports whether the window holds the message with this id. An empty
// id is not a message, so it is not one the window must hold.
func recordHolds(recs []recordMessage, id string) bool {
	return id == "" || indexOfRecord(recs, id) >= 0
}

// recordHoldsAll reports whether the window holds every message in ids.
func recordHoldsAll(recs []recordMessage, ids []string) bool {
	for _, id := range ids {
		if !recordHolds(recs, id) {
			return false
		}
	}
	return true
}

// carriedMessages is every message a cursor's carried calls belong to, at the
// cursor's own level: what readRecordMessages must keep in its window (muster #699).
func carriedMessages(c recordCursor) []string {
	var out []string
	for i := range c.W {
		if c.W[i].Msg != "" {
			out = append(out, c.W[i].Msg)
		}
	}
	return out
}

// indexOfRecord is the position of the message with this id, or -1.
func indexOfRecord(recs []recordMessage, id string) int {
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].id == id {
			return i
		}
	}
	return -1
}

// recordCursor is a position in the record: everything before it has been sent.
type recordCursor struct {
	// M is the message the position is in. Empty means before the first message.
	M string `json:"m"`
	// P is the number of M's parts consumed; -1 means M is done and the position is
	// just after it.
	P int `json:"p"`
	// K is how many of the entries of part P were sent already.
	K int `json:"k,omitempty"`
	// W is the calls of M that went out `running` and have not gone out complete.
	W []recordPending `json:"w,omitempty"`
	// X is the position inside the sub-task of part P, a `task` call whose own entries
	// are being sent after it (muster #531): the child session's own position, which
	// nests the same way for a sub-task of a sub-task.
	X *recordCursor `json:"x,omitempty"`
}

// recordPending is a call that went out running. K is how many entries of its
// finished form (the call, then its images) went out already.
type recordPending struct {
	ID string `json:"i"`
	K  int    `json:"k,omitempty"`
	// Msg is the message the call belongs to, set only for a call the translator
	// marked as an open sub-task (muster #699, part.background): such a call is
	// carried PAST its message and resolved on a later read, because 2.x stamps the
	// parent's call completed before the child answers. Empty for every call a 1.x
	// message holds, and for a call of a message still being written.
	Msg string `json:"m,omitempty"`
	// X is how far the call's sub-task has been sent, while the call runs.
	X *recordCursor `json:"x,omitempty"`
}

type recordCursorWire struct {
	V string `json:"v"`
	S string `json:"s"`
	C int64  `json:"c"`
	recordCursor
}

func (c recordCursor) encode(sc recordScope) string {
	b, _ := json.Marshal(recordCursorWire{V: recordCursorVersion, S: sc.session, C: sc.created, recordCursor: c})
	return base64.RawURLEncoding.EncodeToString(b)
}

// readRecordCursor returns the position a cursor names, provided it was issued
// against this same session, started at this same time. A value that is not a record
// cursor — including a turns cursor — is a plain error, which the service maps to
// `invalid`.
func readRecordCursor(cursor string, sc recordScope) (recordCursor, error) {
	invalid := errors.New("since is not a cursor this API issued for the record")
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return recordCursor{}, invalid
	}
	var w recordCursorWire
	if json.Unmarshal(raw, &w) != nil || w.V != recordCursorVersion {
		return recordCursor{}, invalid
	}
	c := w.recordCursor
	if !validRecordCursor(&c) || pendingCount(&c) > recordMaxPending || cursorDepth(&c) > recordMaxDepth {
		return recordCursor{}, invalid
	}
	if w.S != sc.session || w.C != sc.created {
		return recordCursor{}, fmt.Errorf(
			"%w: the cursor was issued for another conversation; this id now holds a different session. Read the turns again from a fresh page (without `since` or `rest`) to start again",
			fleet.ErrAmbiguousTarget)
	}
	return c, nil
}

// validRecordCursor reports whether a cursor, and every sub-task position in it, is
// well-formed. A sub-task position is only ever kept once it is in a message.
func validRecordCursor(c *recordCursor) bool {
	if c.P < -1 || c.K < 0 || (c.M == "" && (c.P != -1 || c.K != 0 || len(c.W) != 0 || c.X != nil)) {
		return false
	}
	if c.M != "" && len(c.M) > maxCallIDBytes {
		return false
	}
	if c.X != nil && (c.X.M == "" || !validRecordCursor(c.X)) {
		return false
	}
	for i := range c.W {
		p := &c.W[i]
		if p.ID == "" || len(p.ID) > maxCallIDBytes || p.K < 0 || len(p.Msg) > maxCallIDBytes {
			return false
		}
		if p.X != nil && (p.X.M == "" || !validRecordCursor(p.X)) {
			return false
		}
	}
	return len(c.W) <= recordMaxPending
}

// stale is the error for a position the record does not hold any more.
func staleRecordCursor() error {
	return fmt.Errorf(
		"%w: the cursor points at a position this session's record no longer holds (a message was edited since); read without `since` to start again",
		fleet.ErrAmbiguousTarget)
}

// walkRecord returns the entries of recs from the position `from`, oldest first, at
// most max of them (max < 0 means all of them), and the position after the last entry
// it returned. A message still being written stops the walk after its settled parts.
// res reads the sessions of sub-tasks; nil leaves them out.
func walkRecord(recs []recordMessage, from recordCursor, max int, sc recordScope, res *recordResolver) ([]fleet.RecordMessage, recordCursor, error) {
	out, pos, _, err := walkRecordMarked(recs, from, max, sc, res)
	return out, pos, err
}

// walkRecordMarked is walkRecord that also says where each message's entries end
// in what it returned (muster #529), which is how a backward cursor names a place
// in the flat list of entries without numbering them.
func walkRecordMarked(recs []recordMessage, from recordCursor, max int, sc recordScope, res *recordResolver) ([]fleet.RecordMessage, recordCursor, []recordMark, error) {
	w := recordWalker{max: max, res: res, session: sc.session, total: pendingCount(&from)}
	var marks []recordMark
	pos := from
	if _, _, err := w.messages(recs, &pos, false, &marks); err != nil {
		return nil, from, nil, err
	}
	if w.out == nil {
		w.out = []fleet.RecordMessage{}
	}
	return w.out, pos, marks, nil
}

// recordWalker accumulates the entries of one page.
type recordWalker struct {
	out []fleet.RecordMessage
	max int

	// res reads a sub-task's session; session is the one being walked and parent the
	// id of the call whose sub-task it is ("" at the top), which every entry the
	// walk emits carries; depth is how many sub-tasks deep the walk is (muster #531).
	res     *recordResolver
	session string
	parent  string
	depth   int
	// total is how many running calls the cursor being built holds, at every depth.
	total int
}

// room reports whether another entry fits.
func (w *recordWalker) room() bool { return w.max < 0 || len(w.out) < w.max }

// emit appends the entries of group from index k on while there is room and returns
// the new k.
func (w *recordWalker) emit(group []fleet.RecordMessage, k int) int {
	for k < len(group) && w.room() {
		m := group[k]
		m.Parent = w.parent
		w.out = append(w.out, m)
		k++
	}
	return k
}

// messages walks recs from the position in pos, which it advances. force reads a
// message the runtime has not finished as final, which is what the messages of a
// sub-task are once its call has an outcome. done reports that everything there is
// was consumed; full that the page ran out of room.
func (w *recordWalker) messages(recs []recordMessage, pos *recordCursor, force bool, marks *[]recordMark) (done, full bool, err error) {
	recs = oneMessagePerID(recs)

	// A call carried past its message (muster #699) is resolved from the whole
	// list, before the walk resumes: a call of an older message must be able to
	// complete even when the walk has moved on past it. It is resolved here, and
	// not from `start`, so a completed call and the child's remaining entries go
	// out ahead of what is new.
	if resolved, err := w.resolveCarried(recs, pos); err != nil {
		return false, false, err
	} else if resolved == pageFull {
		return false, true, nil
	}

	start := 0
	if pos.M != "" {
		i := indexOfRecord(recs, pos.M)
		if i < 0 {
			return false, false, staleRecordCursor()
		}
		if pos.P == -1 {
			start = i + 1
		} else {
			start = i
		}
	}

	lastAssistant := -1
	for i := range recs {
		if recs[i].assistant {
			lastAssistant = i
		}
	}

	for i := start; i < len(recs); i++ {
		m := &recs[i]
		if m.id == "" {
			continue
		}
		if pos.M != m.id {
			pos.M, pos.P, pos.K, pos.X = m.id, 0, 0, nil
			pos.W = carriedPends(pos.W) // a call carried past its own message goes with us
		}
		// An unfinished assistant message is a remnant when a later assistant message
		// exists, and in flight when it is the last one.
		final := force || m.finished() || i < lastAssistant
		msgDone, msgFull, err := w.message(m, final, pos)
		if err != nil {
			return false, false, err
		}
		if marks != nil {
			*marks = append(*marks, recordMark{id: m.id, end: len(w.out)})
		}
		if msgFull || !msgDone {
			return false, msgFull, nil
		}
		pos.M, pos.P, pos.K, pos.X = m.id, -1, 0, nil
		pos.W = carriedPends(pos.W) // ...and past the message after it, until it resolves
	}
	return true, false, nil
}

// oneMessagePerID returns recs with one message for each id (muster #800). The
// cursor names a message by its id, so two copies of one id are two places it
// cannot tell apart: the walk indexed parts[-1] on the second of two adjacent
// copies, and sent a copy further on twice. The message keeps the place of its
// first copy, so a cursor already past it does not send it again, and takes the
// content of the last finished copy, else of the last copy: a late unfinished
// copy must not hold back an answer that was already whole.
//
// It sees only what the read holds. If the copies are so far apart that a tail
// window holds only the later one, a cursor resting on that id resumes after the
// later copy.
//
// The turns reader holds to the same rule (muster #807), so the record and turns
// routes answer one conversation alike.
func oneMessagePerID[M any, P listedMessage[M]](recs []M) []M {
	at := make(map[string]int, len(recs))
	out := make([]M, 0, len(recs))
	for _, m := range recs {
		id := P(&m).messageID()
		j, repeat := at[id]
		switch {
		case id == "":
			out = append(out, m) // not a message: the walk passes over it
		case !repeat:
			at[id] = len(out)
			out = append(out, m)
		case P(&m).finished() || !P(&out[j]).finished():
			out[j] = m
		}
	}
	return out
}

// listedMessage is one message of the runtime's list, as either reader classified
// it.
type listedMessage[M any] interface {
	*M
	messageID() string // empty when the runtime gave no readable one
	finished() bool    // the runtime is done writing it
}

// pageFull and pageOpen are what resolveCarried reports: whether the page ran out
// of room while resolving a carried call.
type pageState bool

const (
	pageOpen pageState = false
	pageFull           = true
)

// resolveCarried acts on the calls a cursor carries past their message (muster
// #699): a sub-task call the 2.x translator held running, because the runtime had
// stamped the parent's call completed before the child answered. Each is looked up
// by its message id — not by the cursor's own message — so a call of a message the
// read has already moved past still resolves.
//
// A call whose message or part the record no longer holds is let go: the record
// moved on, and it can never resolve. A call whose child can no longer report (its
// session is gone, or it named none) ends as interrupted, the same answer an
// interrupted call gets everywhere else. One whose child is still there and still
// working stays carried, and what its sub-task has done since goes out now.
func (w *recordWalker) resolveCarried(recs []recordMessage, pos *recordCursor) (pageState, error) {
	for i := 0; i < len(pos.W); {
		pend := &pos.W[i]
		if pend.Msg == "" {
			i++ // not carried: the message's own walk owns it
			continue
		}
		m := findRecord(recs, pend.Msg)
		var part *recordPart
		if m != nil {
			part = findCall(m, pend.ID)
		}
		if part == nil {
			w.dropPending(pos, i) // the record no longer holds it: let it go
			continue
		}
		if !part.terminal() {
			can, err := w.res.reports(w.session, part, w.depth)
			if err != nil {
				return pageOpen, err
			}
			if !can {
				// The child can no longer report: the call ends interrupted, as a
				// remnant's does, and is not carried for ever.
				if !w.room() {
					return pageFull, nil
				}
				w.emit([]fleet.RecordMessage{part.interrupted()}, 0)
				w.dropPending(pos, i)
				continue
			}
			// Still working: send what its sub-task has done since, and carry on.
			if _, subFull, err := w.subtask(part, &pend.X, false); err != nil {
				return pageOpen, err
			} else if subFull {
				return pageFull, nil
			}
			i++
			continue
		}
		group := part.group()
		if !w.room() {
			return pageFull, nil
		}
		pend.K = w.emit(group, pend.K)
		if pend.K < len(group) {
			return pageFull, nil
		}
		if _, subFull, err := w.subtask(part, &pend.X, true); err != nil {
			return pageOpen, err
		} else if subFull {
			return pageFull, nil
		}
		w.dropPending(pos, i)
	}
	return pageOpen, nil
}

// findRecord returns the message with this id, or nil.
func findRecord(recs []recordMessage, id string) *recordMessage {
	if i := indexOfRecord(recs, id); i >= 0 {
		return &recs[i]
	}
	return nil
}

// carriedPends keeps only the calls a cursor carries past their message; a call of
// the message itself is the message's own walk to resolve.
func carriedPends(pends []recordPending) []recordPending {
	var out []recordPending
	for _, p := range pends {
		if p.Msg != "" {
			out = append(out, p)
		}
	}
	return out
}

// blockingPending reports whether the cursor holds a call that keeps its message
// open: one that is not carried past it. A carried call does not hold its message.
func blockingPending(pends []recordPending) bool {
	for _, p := range pends {
		if p.Msg == "" {
			return true
		}
	}
	return false
}

// subtask walks the entries of the session of a `task` call from *x, after the
// call itself, each carrying the call's id as its `parent`. A call with no session
// to read has no entries, which is done. force is whether the call has its outcome.
func (w *recordWalker) subtask(p *recordPart, x **recordCursor, force bool) (done, full bool, err error) {
	if p.child == "" || w.res == nil {
		return true, false, nil
	}
	recs, err := w.res.children(w.session, p, w.depth)
	if err != nil {
		return false, false, err
	}
	if recs == nil {
		return true, false, nil
	}
	pos := recordCursor{}
	if *x != nil {
		pos = **x
	}
	session, parent := w.session, w.parent
	w.session, w.parent, w.depth = p.child, p.callID, w.depth+1
	done, full, err = w.messages(recs, &pos, force, nil)
	w.session, w.parent, w.depth = session, parent, w.depth-1
	if err != nil {
		return false, false, err
	}
	if pos.M == "" && len(pos.W) == 0 {
		*x = nil
	} else {
		*x = &pos
	}
	return done, full, nil
}

// dropPending removes the running call at index i and what its sub-task still holds.
func (w *recordWalker) dropPending(pos *recordCursor, i int) {
	w.total -= 1 + pendingCount(pos.W[i].X)
	pos.W = append(pos.W[:i], pos.W[i+1:]...)
}

// message walks one message from the position in pos, which it advances as it goes.
// done reports that the message is finished and fully consumed; full that the page
// ran out of room.
func (w *recordWalker) message(m *recordMessage, final bool, pos *recordCursor) (done, full bool, err error) {
	if pos.P > len(m.parts) {
		return false, false, staleRecordCursor()
	}

	// Calls that went out running and are still owed: where one has finished, it goes
	// out again, complete, in front of what is new. A call with a sub-task sends what
	// the sub-task has done since, first.
	for i := 0; i < len(pos.W); {
		pend := &pos.W[i]
		if pend.Msg != "" {
			// Carried past its message: resolveCarried owns it (muster #699). It is
			// not this message's call to complete or interrupt.
			i++
			continue
		}
		part := findCall(m, pend.ID)
		if part == nil {
			w.dropPending(pos, i) // the record no longer holds it: let it go
			continue
		}
		over := part.terminal() || final || !m.admitted
		if m.admitted {
			_, subFull, err := w.subtask(part, &pend.X, over)
			if err != nil {
				return false, false, err
			}
			if subFull {
				return false, true, nil
			}
		}
		var group []fleet.RecordMessage
		switch {
		case part.terminal() && m.admitted:
			group = part.group()
		case final || !m.admitted:
			group = []fleet.RecordMessage{part.interrupted()}
		default:
			i++ // still running
			continue
		}
		if !w.room() {
			return false, true, nil
		}
		pend.K = w.emit(group, pend.K)
		if pend.K < len(group) {
			return false, true, nil
		}
		w.dropPending(pos, i)
	}

	if !m.admitted {
		// Not readable, and nothing more is owed. One the runtime is still writing is
		// held, as turns holds it, until it is known what it is.
		return final, false, nil
	}

	for pos.P < len(m.parts) {
		part := &m.parts[pos.P]
		if part.kind == partSkip {
			pos.P, pos.K, pos.X = pos.P+1, 0, nil
			continue
		}
		if !part.settled && !final {
			return false, false, nil // the runtime is still writing it
		}
		if !w.room() {
			return false, true, nil
		}
		switch part.kind {
		case partEntry:
			w.emit([]fleet.RecordMessage{part.entry}, 0)
		case partTool:
			switch {
			case part.terminal():
				// The call, complete (or, for a remnant, closed), then its sub-task.
				group := part.group()
				if pos.K > len(group) {
					return false, false, staleRecordCursor()
				}
				pos.K = w.emit(group, pos.K)
				if pos.K < len(group) {
					return false, true, nil
				}
				if _, subFull, err := w.subtask(part, &pos.X, true); err != nil {
					return false, false, err
				} else if subFull {
					return false, true, nil
				}
			case part.background:
				// A sub-task whose child has not reported back, held running by the
				// translator (muster #699). 2.x stamps the parent's call completed
				// before the child answers, so the call may already be in a finished
				// message; it is CARRIED past the message rather than closed as
				// interrupted, whether the message has finished or is still being
				// written, and a later read resolves it (resolveCarried).
				if w.total >= recordMaxPending {
					return false, false, nil // more calls at once than a cursor can carry: wait
				}
				w.emit([]fleet.RecordMessage{part.running()}, 0)
				pos.W = append(pos.W, recordPending{ID: part.callID, Msg: m.id})
				w.total++
				pos.P, pos.K, pos.X = pos.P+1, 0, nil
				// What its sub-task has done so far follows at once, so that a read
				// of the head of the record and a read from a cursor agree.
				if _, subFull, err := w.subtask(part, &pos.W[len(pos.W)-1].X, false); err != nil {
					return false, false, err
				} else if subFull {
					return false, true, nil
				}
				continue
			case final:
				// A call the runtime wrote no outcome for, in a finished message:
				// interrupted, as a remnant's is.
				group := []fleet.RecordMessage{part.interrupted()}
				if pos.K > len(group) {
					return false, false, staleRecordCursor()
				}
				pos.K = w.emit(group, pos.K)
				if pos.K < len(group) {
					return false, true, nil
				}
				if _, subFull, err := w.subtask(part, &pos.X, true); err != nil {
					return false, false, err
				} else if subFull {
					return false, true, nil
				}
			case part.status == "running":
				if w.total >= recordMaxPending {
					return false, false, nil // more calls at once than a cursor can carry: wait
				}
				w.emit([]fleet.RecordMessage{part.running()}, 0)
				pos.W = append(pos.W, recordPending{ID: part.callID})
				w.total++
				pos.P, pos.K, pos.X = pos.P+1, 0, nil
				// What its sub-task has done so far follows at once, so that a read of
				// the head of the record and a read from a cursor agree on where it is.
				if _, subFull, err := w.subtask(part, &pos.W[len(pos.W)-1].X, false); err != nil {
					return false, false, err
				} else if subFull {
					return false, true, nil
				}
				continue
			default:
				return false, false, nil // pending: its input is still arriving
			}
		}
		pos.P, pos.K, pos.X = pos.P+1, 0, nil
	}
	// Every part is consumed. A message the runtime has not finished stays the
	// position, and so does one with a call still owed — but a call carried past
	// its message (muster #699) does not hold the message open.
	return final && !blockingPending(pos.W), false, nil
}

// findCall returns the tool part of m with this call id, or nil.
func findCall(m *recordMessage, id string) *recordPart {
	for i := range m.parts {
		if m.parts[i].kind == partTool && m.parts[i].callID == id {
			return &m.parts[i]
		}
	}
	return nil
}

// beforeCursor is a place in the record named by a message and a count: the
// entries before it are every entry of the messages ahead of M, and the first N
// of M's own (muster #529). It is what Prev carries.
type beforeCursor struct {
	M string `json:"m"`
	N int    `json:"n,omitempty"`
}

type beforeCursorWire struct {
	V string `json:"v"`
	S string `json:"s"`
	C int64  `json:"c"`
	beforeCursor
}

// recordBeforeVersion tells this cursor from a forward one: neither parameter
// accepts the other's.
const recordBeforeVersion = "ob1"

func (c beforeCursor) encode(sc recordScope) string {
	b, _ := json.Marshal(beforeCursorWire{V: recordBeforeVersion, S: sc.session, C: sc.created, beforeCursor: c})
	return base64.RawURLEncoding.EncodeToString(b)
}

// readBeforeCursor returns the place a backward cursor names, provided it was
// issued against this same session, started at this same time. Anything that is
// not a backward cursor, a forward one included, is a plain error.
func readBeforeCursor(cursor string, sc recordScope) (beforeCursor, error) {
	invalid := errors.New("before is not a cursor this API issued (it is the `prev` of a record page)")
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return beforeCursor{}, invalid
	}
	var w beforeCursorWire
	if json.Unmarshal(raw, &w) != nil || w.V != recordBeforeVersion || w.M == "" || w.N < 0 || len(w.M) > maxCallIDBytes {
		return beforeCursor{}, invalid
	}
	if w.S != sc.session || w.C != sc.created {
		return beforeCursor{}, fmt.Errorf(
			"%w: the cursor was issued for another conversation; this id now holds a different session. Read without `before` to start again",
			fleet.ErrAmbiguousTarget)
	}
	return w.beforeCursor, nil
}

func staleBeforeCursor() error {
	return fmt.Errorf(
		"%w: the cursor points at a message this session's record no longer holds, or holds differently (it was deleted, reverted or edited since); read without `before` to start again",
		fleet.ErrAmbiguousTarget)
}
