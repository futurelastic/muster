package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
)

// The record and the turns, from the real keeper's journal.

func page(t *testing.T, d *Driver, s fleet.Session, q fleet.RecordQuery) fleet.RecordPage {
	t.Helper()
	p, err := d.Record(t.Context(), fleet.Request{}, s.SessionRef, q)
	must(t, err)
	if p.Format != fleet.RecordFormat || p.Messages == nil || (p.HasOlder == nil) != (q.Since != "") ||
		(p.Prev != "") != (p.HasOlder != nil && *p.HasOlder) || (p.Next == "") != (q.Before != "") {
		t.Errorf("%+v is answered %+v", q, p)
	}
	return p
}

// entryText is an entry in one line.
func entryText(m fleet.RecordMessage) string {
	out := string(m.Role) + " " + string(m.Kind) + " " + m.Text
	if m.Tool != nil {
		out = fmt.Sprintf("%s %s %s %s %s -> %s", m.Role, m.Kind, m.Tool.Name, m.Tool.Status, string(m.Tool.Input), m.Tool.Result)
	}
	if m.Error != "" {
		out += " [" + m.Error + "]"
	}
	return out
}

func entries(pages ...fleet.RecordPage) (out []string) {
	for _, p := range pages {
		for _, m := range p.Messages {
			out = append(out, entryText(m))
		}
	}
	return out
}

func all(t *testing.T, d *Driver, s fleet.Session) []string {
	t.Helper()
	return entries(page(t, d, s, fleet.RecordQuery{Limit: fleet.MaxRecordLimit}))
}

func turnsOf(t *testing.T, d *Driver, s fleet.Session, since string, limit int) ([]string, string) {
	t.Helper()
	p, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{Since: since, Limit: limit})
	must(t, err)
	out := []string{}
	for _, turn := range p.Turns {
		out = append(out, turn.Text)
	}
	return out, p.Next
}

// everyRead is what each way to read answers, byte for byte. first is a cursor
// from before the first entry.
func everyRead(t *testing.T, d *Driver, s fleet.Session, first, firstTurn string) string {
	t.Helper()
	newest := page(t, d, s, fleet.RecordQuery{Limit: 3})
	reads := []any{page(t, d, s, fleet.RecordQuery{Limit: 100}), newest}
	for since := first; ; {
		p := page(t, d, s, fleet.RecordQuery{Since: since, Limit: 2})
		reads = append(reads, p)
		if since = p.Next; len(p.Messages) == 0 {
			break
		}
	}
	for p := newest; p.Prev != ""; {
		p = page(t, d, s, fleet.RecordQuery{Before: p.Prev, Limit: 3})
		reads = append(reads, p)
	}
	turns, _ := turnsOf(t, d, s, "", 0)
	after, _ := turnsOf(t, d, s, firstTurn, 1)
	raw, err := json.MarshalIndent(append(reads, turns, after), "", " ")
	must(t, err)
	return string(raw)
}

func turn(t *testing.T, d *Driver, s fleet.Session, text string) {
	t.Helper()
	mustQueue(t, d, s, text)
	waitStatus(t, d, s, fleet.StatusIdle)
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s is\n%s\nwant\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

var spoken = []string{
	"user text SPEAK",
	"assistant reasoning thinking hard.",
	"assistant text Hello there.",
	`assistant tool bash completed {"command":"echo out"} -> out`,
	"assistant text - [completed] look\n- [pending] tell",
	"assistant text done",
}

// The record says what was said, and the same after a restart of the service and
// after a resume that replays the conversation (muster #895).
func TestRecord_TheSameAfterARestartAndAResumeThatReplays(t *testing.T) {
	r, cfg := sessionRig(t)
	r.script(script{NoResume: true}) // so the agent is taken up again by session/load
	d := open(t, cfg)
	if c := d.Capabilities(); c.ReadsRecord == nil || !*c.ReadsRecord || c.ReadsTurns == nil || !*c.ReadsTurns ||
		c.RecordFormat == nil || *c.RecordFormat != fleet.RecordFormat {
		t.Errorf("the capabilities are %+v", c)
	}
	s := mustCreate(t, d, in(t.TempDir()))
	if s.Conversation == nil || !s.Conversation.Known || s.Conversation.ID != s.ID {
		t.Errorf("the conversation is %+v", s.Conversation)
	}
	empty := page(t, d, s, fleet.RecordQuery{})
	_, noTurn := turnsOf(t, d, s, "", 0)
	if len(empty.Messages) != 0 || *empty.HasOlder {
		t.Errorf("a new session's record is %+v", empty)
	}

	turn(t, d, s, "SPEAK")
	turn(t, d, s, "LIMIT")
	turn(t, d, s, "OPEN")
	want := append(slices.Clone(spoken),
		"user text LIMIT", "assistant text cut off", "assistant system the turn reached the model's limit of output [max_tokens]",
		"user text OPEN", `assistant tool bash error {"command":"sleep"} -> `+turnOver, "assistant text done")
	equal(t, "the record", all(t, d, s), want)
	turns, _ := turnsOf(t, d, s, "", 0)
	equal(t, "the turns", turns, []string{"Hello there.", "done", "cut off", "done"})
	after, _ := turnsOf(t, d, s, noTurn, 1)
	equal(t, "the first turn after nothing", after, []string{"Hello there."})
	was := everyRead(t, d, s, empty.Next, noTurn)

	// A restart of the service.
	must(t, d.Shutdown())
	d = open(t, cfg)
	waitStatus(t, d, s, fleet.StatusIdle)
	if is := everyRead(t, d, s, empty.Next, noTurn); is != was {
		t.Errorf("after a restart the reads are\n%s\nwere\n%s", is, was)
	}

	// The agent is killed, and the next one is given the session by session/load,
	// which replays all of it into the journal.
	rec := d.find(s.ID).record()
	must(t, syscall.Kill(rec.Server.Pid, syscall.SIGKILL))
	eventually(t, "a new agent is up", func() bool {
		return d.find(s.ID).record().Server.Pid != rec.Server.Pid && statusOf(t, d, s) == fleet.StatusIdle
	})
	if !slices.Contains(r.methods(), "session/load") {
		t.Fatalf("the agent was not loaded: %v", r.methods())
	}
	if is := everyRead(t, d, s, empty.Next, noTurn); is != was {
		t.Errorf("after a resume that replays the reads are\n%s\nwere\n%s", is, was)
	}
	// And the cursor from before goes on over the new run.
	next := page(t, d, s, fleet.RecordQuery{Limit: 1}).Next
	turn(t, d, s, "after")
	equal(t, "what came since", entries(page(t, d, s, fleet.RecordQuery{Since: next})), []string{"user text after", "assistant text done"})
	must(t, d.Shutdown())
	d = open(t, cfg)
	waitStatus(t, d, s, fleet.StatusIdle)
	equal(t, "the record after another restart", all(t, d, s), append(want, "user text after", "assistant text done"))
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// An agent that sends no token deltas gives whole messages, each on its own.
func TestRecord_WholeMessages(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	turn(t, d, s, "WHOLE")
	equal(t, "the record", all(t, d, s), []string{"user text WHOLE", "assistant text the first whole one", "assistant text the second whole one",
		`assistant tool read completed {"filePath":"a"} -> alpha`, "assistant text done"})
}

// A turn under way: its message is in the record at once, the call that waits for
// a permission is running, and an interrupt is said.
func TestRecord_ATurnUnderWay(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "ASK")
	waitStatus(t, d, s, fleet.StatusWaitingInput)
	equal(t, "the record", all(t, d, s), []string{"user text ASK", `assistant tool bash running {"command":"make t1"} -> `})
	next := page(t, d, s, fleet.RecordQuery{}).Next
	_, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	waitStatus(t, d, s, fleet.StatusIdle)
	want := []string{`assistant tool bash error {"command":"make t1"} -> ` + turnOver, "assistant system " + reasonStopped}
	equal(t, "what came since", entries(page(t, d, s, fleet.RecordQuery{Since: next})), want)
	equal(t, "the record", all(t, d, s), append([]string{"user text ASK"}, want...))
}

// A turn that asks for permission is in the record the same before and after a
// restart of the service: while the request is open, and once it is answered,
// whichever way (muster #894, #895).
func TestRecord_ATurnThatAsksOverRestarts(t *testing.T) {
	for name, c := range map[string]struct {
		answer fleet.Response
		want   []string
	}{
		"allowed": {fleet.Response{Choice: 1}, []string{
			`assistant tool bash completed {"command":"make t1"} -> completed t1`, "assistant text done"}},
		"rejected": {fleet.Response{Choice: 2}, []string{
			`assistant tool bash error {"command":"make t1"} -> failed t1`, "assistant text done"}},
		"cancelled": {fleet.Response{Cancel: true}, []string{
			`assistant tool bash error {"command":"make t1"} -> ` + turnOver, "assistant system " + reasonStopped}},
	} {
		t.Run(name, func(t *testing.T) {
			_, cfg := sessionRig(t)
			d := open(t, cfg)
			s := mustCreate(t, d, in(t.TempDir()))
			first := page(t, d, s, fleet.RecordQuery{}).Next
			_, firstTurn := turnsOf(t, d, s, "", 0)
			restarted := func(what string) {
				t.Helper()
				was := everyRead(t, d, s, first, firstTurn)
				must(t, d.Shutdown())
				d = open(t, cfg)
				eventually(t, "the session is reached again", func() bool {
					st := statusOf(t, d, s)
					return st == fleet.StatusIdle || st == fleet.StatusWaitingInput
				})
				if is := everyRead(t, d, s, first, firstTurn); is != was {
					t.Errorf("%s, after a restart the reads are\n%s\nwere\n%s", what, is, was)
				}
			}

			mustQueue(t, d, s, "ASK")
			prompt := asked(t, d, s, "make t1")
			open1 := []string{"user text ASK", `assistant tool bash running {"command":"make t1"} -> `}
			equal(t, "the record with the request open", all(t, d, s), open1)
			restarted("with the request open")
			equal(t, "the record with the request open, after it", all(t, d, s), open1)

			answer := c.answer
			answer.Nonce = asked(t, d, s, "make t1").Nonce
			if answer.Nonce != prompt.Nonce {
				t.Errorf("the nonce moved from %q to %q", prompt.Nonce, answer.Nonce)
			}
			if receipt := respond(t, d, s, answer); receipt.Outcome != fleet.OutcomeQueued {
				t.Fatalf("the answer got %+v", receipt)
			}
			waitStatus(t, d, s, fleet.StatusIdle)
			want := append([]string{"user text ASK"}, c.want...)
			equal(t, "the record", all(t, d, s), want)
			restarted("once answered")
			equal(t, "the record after it", all(t, d, s), want)
			mustClose(t, d, s)
		})
	}
}

// Pages, and the cursors that are not one of this session's or of this route's.
func TestRecord_Cursors(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	turn(t, d, s, "SPEAK")
	newest := page(t, d, s, fleet.RecordQuery{Limit: 2})
	equal(t, "the newest", entries(newest), spoken[4:])
	before := page(t, d, s, fleet.RecordQuery{Before: newest.Prev, Limit: 3})
	equal(t, "the page before", entries(before), spoken[1:4])
	first := page(t, d, s, fleet.RecordQuery{Before: before.Prev, Limit: 3})
	equal(t, "the first page", entries(first), spoken[:1])
	if *first.HasOlder {
		t.Error("there is nothing before the first page")
	}
	if p := page(t, d, s, fleet.RecordQuery{Since: newest.Next}); len(p.Messages) != 0 || p.Next != newest.Next {
		t.Errorf("a poll with nothing new answered %+v", p)
	}
	_, turnsNext := turnsOf(t, d, s, "", 0)
	for name, q := range map[string]fleet.RecordQuery{
		"a turns cursor":        {Since: turnsNext},
		"a prev as since":       {Since: newest.Prev},
		"a next as before":      {Before: newest.Next},
		"not a cursor":          {Since: "x"},
		"since and before":      {Since: newest.Next, Before: newest.Prev},
		"a limit over the most": {Limit: fleet.MaxRecordLimit + 1},
	} {
		if _, err := d.Record(t.Context(), fleet.Request{}, s.SessionRef, q); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
	other := mustCreate(t, d, in(t.TempDir()))
	if _, err := d.Record(t.Context(), fleet.Request{}, other.SessionRef, fleet.RecordQuery{Since: newest.Next}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("a cursor of another session answered %v", err)
	}
}

// The journal's bound drops the oldest part. The record starts with a marker for
// it, at the first turn that is there whole, and a cursor behind it is refused.
func TestRecord_WhatTheBoundDropped(t *testing.T) {
	_, cfg := sessionRig(t)
	cfg.limits.journal = keeper.Config{Segment: 4 << 10, Bound: 24 << 10}
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	turn(t, d, s, "one")
	first := page(t, d, s, fleet.RecordQuery{Limit: 1}).Next
	_, firstTurn := turnsOf(t, d, s, "", 1)
	for i := range 30 {
		turn(t, d, s, fmt.Sprintf("message-%02d %s", i, strings.Repeat("x", 600)))
	}
	check := func(when string) []string {
		got := page(t, d, s, fleet.RecordQuery{Limit: fleet.MaxRecordLimit})
		if len(got.Messages) < 3 || *got.HasOlder {
			t.Fatalf("%s the record is %v", when, entries(got))
		}
		m := got.Messages[0]
		if m.Kind != fleet.RecordKindSystem || m.Text != droppedText || m.At.IsZero() {
			t.Errorf("%s the record starts with %q, not the marker", when, entryText(m))
		}
		if got := got.Messages[1]; got.Role != fleet.RecordRoleUser || strings.HasPrefix(got.Text, "one") {
			t.Errorf("%s the record goes on with %q, not a whole turn", when, entryText(got))
		}
		// The last page before the marker's: it has room for the marker or says
		// that there is more.
		n := len(got.Messages)
		full := page(t, d, s, fleet.RecordQuery{Limit: n - 1})
		if !*full.HasOlder || len(full.Messages) != n-1 {
			t.Fatalf("%s a page with no room for the marker is %v", when, entries(full))
		}
		rest := page(t, d, s, fleet.RecordQuery{Before: full.Prev})
		equal(t, when+" the page before", entries(rest), entries(got)[:1])
		if *rest.HasOlder {
			t.Errorf("%s the marker says there is more", when)
		}
		turns, _ := turnsOf(t, d, s, "", fleet.MaxTurnsLimit)
		if len(turns) != (n-1)/2 {
			t.Errorf("%s there are %d turns for %d entries", when, len(turns), n)
		}
		return entries(got)
	}
	was := check("live")
	if _, err := d.Record(t.Context(), fleet.Request{}, s.SessionRef, fleet.RecordQuery{Since: first}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("a cursor behind what was dropped answered %v", err)
	}
	if _, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{Since: firstTurn}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("a turns cursor behind what was dropped answered %v", err)
	}
	must(t, d.Shutdown())
	d = open(t, cfg)
	waitStatus(t, d, s, fleet.StatusIdle)
	equal(t, "after a restart the record", check("after a restart"), was)
}

type links struct {
	mu      sync.Mutex
	kept    []driver.DeliveryLink
	removed []string
}

func (l *links) PutLink(link driver.DeliveryLink) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	link.ID = fmt.Sprint("l", len(l.kept))
	l.kept = append(l.kept, link)
	return link.ID
}
func (l *links) RemoveLink(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.removed = append(l.removed, id)
}
func (l *links) Links(conversation, _ string) (out []driver.DeliveryLink) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, link := range l.kept {
		if link.Conversation == conversation {
			out = append(out, link)
		}
	}
	return out
}
func (l *links) SameSender(a, b string) bool { return a == b }

// A message a caller sent names its delivery, and the record's growth is said
// with the cursor of where it has reached.
func TestRecord_WhoSentItAndThatItGrew(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	d.SetDeliveryLinks(&links{})
	events, err := d.Subscribe(t.Context(), fleet.Request{}, driver.SubscribeFilter{})
	must(t, err)
	defer events.Close()
	s := mustCreate(t, d, in(t.TempDir()))
	receipt, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, "linked", driver.SendOptions{Submit: true, DeliveryID: "in_1",
		From: &fleet.MessageFrom{Agent: "peer"}})
	must(t, err)
	if receipt.Outcome != fleet.OutcomeQueued {
		t.Fatalf("the send answered %+v", receipt)
	}
	waitStatus(t, d, s, fleet.StatusIdle)
	m := page(t, d, s, fleet.RecordQuery{}).Messages[0]
	if m.Delivery != "in_1" || (m.LabelLine != "") != strings.Contains(m.Text, "\n") {
		t.Errorf("the message is %+v", m)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		e, err := events.Next(ctx)
		must(t, err)
		p, ok := e.Payload.(fleet.SessionRecordPayload)
		if !ok || e.Kind != fleet.EventSessionRecord {
			continue
		}
		if p.Cursor == "" || p.Ref.ID != s.ID {
			t.Errorf("the event is %+v", p)
		}
		if got := page(t, d, s, fleet.RecordQuery{Since: p.Cursor}); len(got.Messages) == 0 {
			return // the event's cursor is where the record had reached
		}
	}
}

// A message that nothing of reached the agent gives up its delivery link, so
// that no later entry is taken for it.
func TestRecord_AMessageNotTakenHasNoLink(t *testing.T) {
	_, cfg := sessionRig(t)
	cfg.limits.journal = keeper.Config{MaxLine: 16 << 10}
	d := open(t, cfg)
	kept := &links{}
	d.SetDeliveryLinks(kept)
	s := mustCreate(t, d, in(t.TempDir()))
	receipt, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, strings.Repeat("x", 64<<10),
		driver.SendOptions{Submit: true, DeliveryID: "in_1"})
	must(t, err)
	if receipt.Outcome != fleet.OutcomeRefused || !strings.Contains(receipt.Reason, "the message is one") {
		t.Fatalf("the send answered %+v", receipt)
	}
	kept.mu.Lock()
	defer kept.mu.Unlock()
	if len(kept.kept) != 1 || !slices.Equal(kept.removed, []string{kept.kept[0].ID}) {
		t.Errorf("the links kept are %+v, the removed %q", kept.kept, kept.removed)
	}
}

// A session whose agent stopped and cannot be taken up again keeps its record,
// with what the stop left.
func TestRecord_OfADeadSession(t *testing.T) {
	r, cfg := sessionRig(t)
	r.script(script{NoResume: true, NoLoad: true})
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "DIE")
	waitStatus(t, d, s, fleet.StatusDead)
	equal(t, "the record", all(t, d, s), []string{"user text DIE", "assistant system " + reasonLost})
}

func trimTo(t *testing.T, d *Driver, s fleet.Session, through uint64) {
	t.Helper()
	cl, err := keeper.Attach(d.journalOf(d.find(s.ID)), 0)
	must(t, err)
	must(t, cl.Trim(through))
	for {
		f, _, err := cl.Next()
		must(t, err)
		if f.K == "trimmed" {
			break
		}
	}
	must(t, cl.Close())
}

// A cut answer reaches its last character through the stand-in's one long
// message, for each prefix 0..3 bytes, and the cursor survives a restart.
func TestTurns_ACutAnswerThroughTheStandIn(t *testing.T) {
	for prefix := 0; prefix < 4; prefix++ {
		t.Run(fmt.Sprintf("prefix %d", prefix), func(t *testing.T) {
			_, cfg := sessionRig(t)
			d := open(t, cfg)
			s := mustCreate(t, d, in(t.TempDir()))
			whole := strings.Repeat("a", prefix) + strings.Repeat("😀", 52_000) + "·tail-visible"
			turn(t, d, s, fmt.Sprintf("LONG %d", prefix))

			page, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{})
			must(t, err)
			if len(page.Turns) != 1 || !page.Turns[0].Truncated || page.Turns[0].Rest == "" {
				t.Fatalf("first page = %+v", page)
			}
			first := page.Turns[0]
			// The journal and the cursor stay valid across a service restart.
			must(t, d.Shutdown())
			d = open(t, cfg)
			waitStatus(t, d, s, fleet.StatusIdle)

			cur := first
			var got strings.Builder
			got.WriteString(cur.Text)
			offset := len(cur.Text)
			if cur.Offset != 0 || !utf8.ValidString(cur.Text) || len(cur.Text) > fleet.MaxTurnTextBytes {
				t.Fatalf("first chunk offset=%d bytes=%d valid=%v", cur.Offset, len(cur.Text), utf8.ValidString(cur.Text))
			}
			for guard := 0; cur.Truncated && guard < 10; guard++ {
				next, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{Rest: cur.Rest})
				must(t, err)
				if len(next.Turns) != 1 || next.Next != "" {
					t.Fatalf("continuation = %+v", next)
				}
				cur = next.Turns[0]
				if cur.Offset != offset {
					t.Fatalf("offset = %d, want %d", cur.Offset, offset)
				}
				if !utf8.ValidString(cur.Text) || len(cur.Text) > fleet.MaxTurnTextBytes ||
					offset+len(cur.Text) > len(whole) || whole[offset:offset+len(cur.Text)] != cur.Text {
					t.Fatalf("chunk at %d differs (bytes=%d valid=%v)", offset, len(cur.Text), utf8.ValidString(cur.Text))
				}
				got.WriteString(cur.Text)
				offset += len(cur.Text)
			}
			if got.String() != whole {
				t.Fatalf("stitched %d bytes, want %d", got.Len(), len(whole))
			}

			// Old next as rest and rest as since are both refused on this route.
			turn(t, d, s, "after")
			later, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{Limit: 1})
			must(t, err)
			if later.Next == "" {
				t.Fatalf("a page of one turn has no next: %+v", later)
			}
			if _, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{Rest: later.Next}); err == nil {
				t.Error("next as rest was accepted")
			}
			if _, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{Since: first.Rest}); err == nil {
				t.Error("rest as since was accepted")
			}
		})
	}
}

// A frame dropped at the cursor's exact place is a conflict, never a fresh
// continuation.
func TestTurns_ADroppedFrameRefusesTheCursor(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	turn(t, d, s, "LONG 2")
	page, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{})
	must(t, err)
	cur, err := readCursor("rest", tagRest, page.Turns[0].Rest, d.find(s.ID).record())
	must(t, err)
	must(t, d.Shutdown())
	trimTo(t, d, s, cur.Seq)
	d = open(t, cfg)
	waitStatus(t, d, s, fleet.StatusIdle)
	_, err = d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{Rest: page.Turns[0].Rest})
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Fatalf("dropped frame at floor %d answered %v, want ErrAmbiguousTarget", cur.Seq, err)
	}
}
