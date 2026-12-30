package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
)

// Reading a session's record and its turns (ADR 901 § 7). Both are pages over the marks
// (record.go); the turns are the agent's own words of them and nothing else (ADR 258).

// ---- cursors --------------------------------------------------------------------

// The tag of a cursor is the route it is for, and which way it goes.
const (
	tagRecord = "record"
	tagBefore = "before"
	tagTurns  = "turns"
	tagRest   = "rest"
)

// cursor names a place in a session's journal. A frame's number can be given again after
// a power cut, to another frame, so its time goes along.
type cursor struct {
	Tag     string `json:"c"`
	Thread  string `json:"t"`
	Started int64  `json:"s"`
	Seq     uint64 `json:"q"`
	N       int    `json:"n,omitempty"`
	// O is on a continuation cursor only (#1019): the UTF-8 byte offset into
	// the turn's whole text. The mark's number and time already name the frame.
	O int `json:"o,omitempty"`
	// At is 0 when the place is no entry's: there was none, and all up to Seq was gone.
	At int64 `json:"a,omitempty"`
}

// cursorAt is the cursor of a mark, or of a record without one whose frames up to floor
// are gone.
func cursorAt(tag string, rec record, m mark, floor uint64) string {
	c := cursor{Tag: tag, Thread: rec.ID, Started: rec.StartedAt.UnixMilli(), Seq: floor}
	if m.seq != 0 {
		c.Seq, c.N, c.At = m.seq, m.n, m.at.UnixNano()
	}
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func readCursor(field, tag, text string, rec record) (cursor, error) {
	var c cursor
	raw, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Tag != tag {
		return c, errors.New(field + " is not a cursor this route issued")
	}
	if c.Thread != rec.ID || c.Started != rec.StartedAt.UnixMilli() {
		return c, fmt.Errorf("%w: the cursor is of another session", fleet.ErrAmbiguousTarget)
	}
	return c, nil
}

// find is the position of the first mark after the cursor's place, and of the first that
// is not before it.
func (c cursor) find(marks []mark, floor uint64) (after, from int, err error) {
	if c.Seq < floor {
		return 0, 0, fmt.Errorf("%w: a part of the session's journal after the cursor is gone; read without a cursor to start again", fleet.ErrAmbiguousTarget)
	}
	if c.Seq == floor {
		return 0, 0, nil // also a place whose own entry is gone, and nothing after it
	}
	at, found := slices.BinarySearchFunc(marks, place{c.Seq, c.N}, func(m mark, p place) int {
		switch {
		case m.before(p):
			return -1
		case p.before(m.place):
			return 1
		}
		return 0
	})
	if !found || marks[at].at.UnixNano() != c.At {
		return 0, 0, fmt.Errorf("%w: the session's journal does not hold the place the cursor names; read without a cursor to start again", fleet.ErrAmbiguousTarget)
	}
	return at + 1, at, nil
}

// ---- pages ----------------------------------------------------------------------

// pick is an entry of a page: the frame that holds it, when it was, and, for a call that
// never ended, why it is over.
type pick struct {
	mark  mark // its place
	frame uint64
	over  markKind
}

// newestPicks are the last of the marks, before position end. A call is there once, where
// it began, and with its last state. older says that there is another one before them.
func newestPicks(marks []mark, end int, floor uint64, limit int) (picks []pick, older bool) {
	ended := map[uint64]pick{}
	for i, m := range slices.Backward(marks) {
		p := pick{mark: m, frame: m.seq}
		switch {
		case m.kind == markTurnOver || m.kind == markServerOver:
			ended[m.begin] = pick{frame: m.begin, over: m.kind}
			continue
		case m.kind == markResult && m.begin > floor:
			ended[m.begin] = p
			continue
		case i >= end:
			continue
		case len(picks) == limit:
			slices.Reverse(picks)
			return picks, true
		}
		if last, ok := ended[m.seq]; ok {
			p.frame, p.over = last.frame, last.over
		}
		picks = append(picks, p)
	}
	slices.Reverse(picks)
	return picks, false
}

// nextPicks are the first of the marks from position from on, each as it was said, and the
// last mark that is passed with them.
func nextPicks(marks []mark, from int, floor uint64, limit int) (picks []pick, last mark) {
	for _, m := range marks[from:] {
		p := pick{mark: m, frame: m.seq}
		if m.kind == markTurnOver || m.kind == markServerOver {
			p.frame, p.over = m.begin, m.kind
		}
		if p.frame > floor { // else the call it closes is gone
			if len(picks) == limit {
				break
			}
			picks = append(picks, p)
		}
		last = m
	}
	return picks, last
}

// read gives the entries of the picks, and the number up to which frames are gone.
func (d *Driver) read(s *session, picks []pick) (entries []entry, floor uint64, err error) {
	frames := map[uint64]*entry{}
	from, to := uint64(1), uint64(0)
	for _, p := range picks {
		if to == 0 || p.frame < from {
			from = p.frame
		}
		to = max(to, p.frame)
		frames[p.frame] = nil
	}
	floor, err = keeper.ReadJournal(d.journalOf(s), from, to, func(r keeper.Record) error {
		if _, wanted := frames[r.Seq]; wanted {
			var m taken
			if json.Unmarshal(r.Body, &m) == nil {
				if e, ok := entryOf(m.Method, m.Params); ok {
					frames[r.Seq] = &e
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	for _, p := range picks {
		e := frames[p.frame]
		if e == nil {
			if p.frame <= floor {
				return nil, floor, nil // the caller looks again
			}
			return nil, 0, fmt.Errorf("frame %d is not what it was", p.frame)
		}
		got := *e
		got.msg.At = p.mark.at
		if tool := got.msg.Tool; p.over != 0 && tool != nil {
			closed := *tool
			closed.Status, closed.Result = fleet.RecordToolError, "The turn ended before the call did."
			if p.over == markServerOver {
				closed.Result = "The session's server ended before the call did."
			}
			got.msg.Tool = &closed
		}
		entries = append(entries, got)
	}
	return entries, floor, nil
}

// known are the marks as they are now: a part of the index that nothing changes.
func (s *session) known(turns bool) (marks []mark, floor uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	marks, floor = s.index.marks[:len(s.index.marks):len(s.index.marks)], s.index.floor
	if turns {
		all := marks
		marks = nil
		for _, m := range all {
			if m.kind == markAnswer {
				marks = append(marks, m)
			}
		}
	}
	return marks, floor
}

// aPage is one read of either route.
type aPage struct {
	entries []entry
	marks   []mark
	next    string
	prev    string
	older   bool
}

// page reads one: after since, before before, or the newest.
func (d *Driver) page(ctx context.Context, req fleet.Request, ref fleet.SessionRef, tag, since, before string, limit int) (aPage, error) {
	var none aPage
	s := d.find(ref.ID)
	if s == nil {
		return none, d.noSession(ref)
	}
	rec := s.record()
	if want := req.Expect.StartedAt; want != nil && !rec.StartedAt.Equal(*want) {
		return none, fmt.Errorf("%w: id %q holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, rec.StartedAt.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
	var from cursor
	var err error
	switch {
	case since != "":
		from, err = readCursor("since", tag, since, rec)
	case before != "":
		from, err = readCursor("before", tagBefore, before, rec)
	}
	if err != nil {
		return none, err
	}
	if err := d.indexed(s); err != nil {
		return none, d.journalFailed(s, ref, err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return none, err
		}
		marks, floor := s.known(tag == tagTurns)
		var out aPage
		var picks []pick
		switch {
		case since != "":
			after, _, err := from.find(marks, floor)
			if err != nil {
				return none, err
			}
			var last mark
			picks, last = nextPicks(marks, after, floor, limit)
			if out.next = since; last.seq != 0 {
				out.next = cursorAt(tag, rec, last, 0)
			}
			if len(picks) == 0 {
				return out, nil // nothing new, and no file is read to say so
			}
		case before != "":
			end := 0
			if from.Seq > floor { // else all that was before it is gone
				if _, end, err = from.find(marks, floor); err != nil {
					return none, err
				}
			}
			picks, out.older = newestPicks(marks, end, floor, limit)
		default:
			picks, out.older = newestPicks(marks, len(marks), floor, limit)
			var last mark
			if len(marks) > 0 {
				last = marks[len(marks)-1]
			}
			out.next = cursorAt(tag, rec, last, floor)
		}
		if out.older {
			out.prev = cursorAt(tagBefore, rec, picks[0].mark, 0)
		}
		entries, gone, err := d.read(s, picks)
		if err != nil {
			return none, d.journalFailed(s, ref, err)
		}
		if gone > floor { // the page was made of what is not all there any more
			s.mu.Lock()
			s.index.drop(gone)
			s.mu.Unlock()
			continue
		}
		d.nameSenders(rec.ID, entries)
		out.entries = entries
		out.marks = make([]mark, 0, len(entries))
		for i := range entries {
			if i < len(picks) {
				out.marks = append(out.marks, picks[i].mark)
			}
		}
		return out, nil
	}
}

func pageLimit(limit, usual, most int) (int, error) {
	if limit == 0 {
		return usual, nil
	}
	if limit < 0 || limit > most {
		return 0, fmt.Errorf("limit must be between 1 and %d", most)
	}
	return limit, nil
}

// Record implements driver.RecordReader.
func (d *Driver) Record(ctx context.Context, req fleet.Request, ref fleet.SessionRef, q fleet.RecordQuery) (fleet.RecordPage, error) {
	limit, err := pageLimit(q.Limit, fleet.DefaultRecordLimit, fleet.MaxRecordLimit)
	if err == nil && q.Since != "" && q.Before != "" {
		err = errors.New("since and before cannot both be given")
	}
	if err != nil {
		return fleet.RecordPage{}, err
	}
	got, err := d.page(ctx, req, ref, tagRecord, q.Since, q.Before, limit)
	if err != nil {
		return fleet.RecordPage{}, err
	}
	out := fleet.RecordPage{Messages: []fleet.RecordMessage{}, Next: got.next, Prev: got.prev, Format: fleet.RecordFormat}
	if q.Since == "" {
		out.HasOlder = &got.older
	}
	for _, e := range got.entries {
		out.Messages = append(out.Messages, e.bounded())
	}
	return out, nil
}

// Turns implements driver.TurnReader.
func (d *Driver) Turns(ctx context.Context, req fleet.Request, ref fleet.SessionRef, q fleet.TurnsQuery) (fleet.TurnsPage, error) {
	if q.Rest != "" && (q.Since != "" || q.Limit != 0) {
		return fleet.TurnsPage{}, errors.New("rest reads the rest of one cut turn and cannot be combined with since or limit")
	}
	if q.Rest != "" {
		return d.turnsRest(ctx, req, ref, q.Rest)
	}
	limit, err := pageLimit(q.Limit, fleet.DefaultTurnsLimit, fleet.MaxTurnsLimit)
	if err != nil {
		return fleet.TurnsPage{}, err
	}
	got, err := d.page(ctx, req, ref, tagTurns, q.Since, "", limit)
	if err != nil {
		return fleet.TurnsPage{}, err
	}
	s := d.find(ref.ID)
	if s == nil {
		return fleet.TurnsPage{}, d.noSession(ref)
	}
	rec := s.record()
	out := fleet.TurnsPage{Turns: []fleet.Turn{}, Next: got.next}
	for i, e := range got.entries {
		whole := e.msg.Text
		text, short := shorten(whole)
		t := fleet.Turn{At: e.msg.At, Text: text, Truncated: short}
		if short && i < len(got.marks) {
			t.Rest = restCursor(rec, got.marks[i], len(text))
		}
		out.Turns = append(out.Turns, t)
	}
	return out, nil
}

func restCursor(rec record, m mark, offset int) string {
	c := cursor{Tag: tagRest, Thread: rec.ID, Started: rec.StartedAt.UnixMilli(),
		Seq: m.seq, N: m.n, At: m.at.UnixNano(), O: offset}
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// turnsRest reads the next chunk of the cut answer a continuation cursor names
// (muster #1019). The exact mark and its time must still be in the journal, so
// a rewritten or dropped frame is refused rather than continued as another turn.
func (d *Driver) turnsRest(ctx context.Context, req fleet.Request, ref fleet.SessionRef, rest string) (fleet.TurnsPage, error) {
	var none fleet.TurnsPage
	s := d.find(ref.ID)
	if s == nil {
		return none, d.noSession(ref)
	}
	rec := s.record()
	if want := req.Expect.StartedAt; want != nil && !rec.StartedAt.Equal(*want) {
		return none, fmt.Errorf("%w: id %q holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, rec.StartedAt.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
	c, err := readCursor("rest", tagRest, rest, rec)
	if err != nil {
		return none, err
	}
	if c.O <= 0 {
		return none, errors.New("rest is not a cursor this route issued")
	}
	if err := d.indexed(s); err != nil {
		return none, d.journalFailed(s, ref, err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return none, err
		}
		marks, floor := s.known(true)
		after, idx, err := c.find(marks, floor)
		if err != nil {
			if errors.Is(err, fleet.ErrAmbiguousTarget) {
				return none, fmt.Errorf("%w: the continuation cursor no longer names the same place in the session's journal; read turns again to start from a fresh page", fleet.ErrAmbiguousTarget)
			}
			return none, err
		}
		if after == 0 || marks[idx].kind != markAnswer {
			return none, fmt.Errorf("%w: the session's journal does not hold the turn the continuation cursor names; read turns again to start from a fresh page", fleet.ErrAmbiguousTarget)
		}
		picks := []pick{{mark: marks[idx], frame: marks[idx].seq}}
		entries, gone, err := d.read(s, picks)
		if err != nil {
			return none, d.journalFailed(s, ref, err)
		}
		if gone > floor {
			s.mu.Lock()
			s.index.drop(gone)
			s.mu.Unlock()
			continue
		}
		if len(entries) == 0 {
			return none, fmt.Errorf("%w: the session's journal does not hold the turn the continuation cursor names; read turns again to start from a fresh page", fleet.ErrAmbiguousTarget)
		}
		whole := entries[0].msg.Text
		chunk, end, ok := driver.TurnChunk(whole, c.O)
		if !ok {
			return none, errors.New("rest is not a cursor this route issued")
		}
		more := end < len(whole)
		t := fleet.Turn{At: entries[0].msg.At, Text: chunk, Truncated: more, Offset: c.O}
		if more {
			t.Rest = restCursor(rec, marks[idx], end)
		}
		return fleet.TurnsPage{Turns: []fleet.Turn{t}}, nil
	}
}
