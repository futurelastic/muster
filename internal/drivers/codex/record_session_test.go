//go:build linux || darwin

package codex

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/service"
)

// The record and the turns, with the real keeper and the real sandbox.

func (a *aTurn) record(q fleet.RecordQuery) fleet.RecordPage {
	a.t.Helper()
	p, err := a.d.Record(a.t.Context(), fleet.Request{}, a.s.SessionRef, q)
	must(a.t, err)
	if p.Format != fleet.RecordFormat || p.Messages == nil || (p.HasOlder == nil) != (q.Since != "") ||
		(p.Prev != "") != (p.HasOlder != nil && *p.HasOlder) || (p.Next == "") != (q.Before != "") {
		a.t.Errorf("%+v is answered %+v", q, p)
	}
	return p
}

func (a *aTurn) turns(since string, limit int) fleet.TurnsPage {
	a.t.Helper()
	p, err := a.d.Turns(a.t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{Since: since, Limit: limit})
	must(a.t, err)
	return p
}

// walk is every page after the cursor.
func (a *aTurn) walk(since string, limit int) (pages []fleet.RecordPage) {
	a.t.Helper()
	for {
		p := a.record(fleet.RecordQuery{Since: since, Limit: limit})
		pages = append(pages, p)
		if since = p.Next; len(p.Messages) == 0 {
			return pages
		}
	}
}

func saidBy(pages ...fleet.RecordPage) (out []string) {
	for _, p := range pages {
		for _, m := range p.Messages {
			out = append(out, said(m))
		}
	}
	return out
}

// everyRead is what each way to read answers, byte for byte. first is a cursor from before
// the first entry.
func (a *aTurn) everyRead(first, firstTurn string) string {
	a.t.Helper()
	newest := a.record(fleet.RecordQuery{Limit: 3})
	reads := []any{a.record(fleet.RecordQuery{Limit: 100}), a.walk(first, 2), newest, a.turns("", 0), a.turns(firstTurn, 1)}
	for p := newest; p.Prev != ""; {
		p = a.record(fleet.RecordQuery{Before: p.Prev, Limit: 3})
		reads = append(reads, p)
	}
	raw, err := json.MarshalIndent(reads, "", " ")
	must(a.t, err)
	return string(raw)
}

func (a *aTurn) sameReads(when, was, first, firstTurn string) {
	a.t.Helper()
	is := a.everyRead(first, firstTurn)
	if is == was {
		return
	}
	before, now := strings.Split(was, "\n"), strings.Split(is, "\n")
	for i := range min(len(before), len(now)) {
		if before[i] != now[i] {
			a.t.Fatalf("%s line %d of %d reads\n%s\nand it was, of %d,\n%s", when, i, len(now), now[i], len(before), before[i])
		}
	}
	a.t.Fatalf("%s there are %d lines, and there were %d", when, len(now), len(before))
}

func TestRestart_TheRecordIsTheSame(t *testing.T) {
	a := turnRig(t, func(_ *Config, spec *fleet.SessionSpec) { spec.PermissionMode = string(fleet.PermissionModeAuto) })
	empty, noTurns := a.record(fleet.RecordQuery{}), a.turns("", 0)
	if len(empty.Messages) != 0 || len(noTurns.Turns) != 0 || noTurns.Turns == nil {
		t.Fatalf("a new session's record is %+v, and its turns %+v", empty, noTurns)
	}
	first, firstTurn := empty.Next, noTurns.Next

	a.sent("show think it over; plan one, two; answer the first", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.sent("try echo DENYME", fleet.OutcomeSubmitted) // the guard refuses it
	a.reads(fleet.StatusIdle)
	a.sent("try echo fine", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.sent("run echo $$ > pid; exec sleep 300", fleet.OutcomeSubmitted) // goes on after its turn
	a.sent("and this", fleet.OutcomeSubmitted)                          // a steer
	a.finish()
	a.reads(fleet.StatusIdle)
	a.sent("show compact; answer the last", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	key := a.held().key
	eventually(t, "the view is saved after the last turn", func() bool {
		rec := a.held().record()
		return rec.View != nil && rec.View.Last != nil && rec.Cursor > a.held().newestMark()
	})

	want := []string{
		"user text: show think it over; plan one, two; answer the first",
		"assistant reasoning: it over",
		"assistant text: one, two",
		"assistant text: the first",
		"user text: try echo DENYME",
		"call_1 unknown  error: denied by the rules",
		"user text: try echo fine",
		`call_2 Bash {"command":"echo fine","cwd":"` + a.cwd + `"} completed: `,
		"user text: run echo $$ > pid; exec sleep 300",
		`call_3 Bash {"command":"echo $$ \u003e pid; exec sleep 300","cwd":"` + a.cwd + `"} running: `,
		"user text: and this",
		"user text: show compact; answer the last",
		"assistant summary: " + compactedText,
		"assistant text: the last",
	}
	if got := saidBy(a.record(fleet.RecordQuery{Limit: 100})); !slices.Equal(got, want) {
		t.Fatalf("the record is\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := saidBy(a.walk(first, 2)...); len(got) != len(want)+1 || got[7] != strings.Replace(want[7], "completed", "running", 1) || got[8] != want[7] {
		t.Errorf("forwards it is\n%s", strings.Join(got, "\n"))
	}
	if got := a.turns(firstTurn, 0).Turns; len(got) != 2 || got[0].Text != "the first" || got[1].Text != "the last" {
		t.Errorf("the turns are %+v", got)
	}
	was := a.everyRead(first, firstTurn)
	a.down()
	a.up()
	a.sameReads("after a restart", was, first, firstTurn)

	// What comes next is found from a cursor of before the restart, and by a reader that was
	// there all the time. The command ends with its server.
	next := a.record(fleet.RecordQuery{}).Next
	server := a.server()
	a.killServer()
	a.runs(server)
	a.sent("show answer afterwards", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	news := []string{strings.Replace(want[9], "running: ", "error: The session's server ended before the call did.", 1),
		"user text: show answer afterwards", "assistant text: afterwards"}
	if got := saidBy(a.walk(next, 0)...); !slices.Equal(got, news) {
		t.Errorf("after the server was started again there is\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(news, "\n"))
	}
	was = a.everyRead(first, firstTurn)
	a.down()
	a.up()
	a.sameReads("after a server and a restart", was, first, firstTurn)
	if a.held().key != key {
		t.Error("it is another session")
	}
}

// newestMark is the frame of the newest entry.
func (s *session) newestMark() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newest.seq
}

func TestSession_RecordRefusals(t *testing.T) {
	a := turnRig(t)
	a.sent("show answer one", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	page, turns := a.record(fleet.RecordQuery{Limit: 1}), a.turns("", 0)
	later := a.s.StartedAt.Add(time.Second)
	changed := func(text string, f func(*cursor)) string {
		var c cursor
		raw, _ := base64.RawURLEncoding.DecodeString(text)
		must(t, json.Unmarshal(raw, &c))
		f(&c)
		raw, _ = json.Marshal(c)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	for name, c := range map[string]struct {
		q     fleet.RecordQuery
		req   fleet.Request
		id    string
		stale bool
	}{
		"another start":        {req: fleet.Request{Expect: fleet.Expectation{StartedAt: &later}}, stale: true},
		"no cursor":            {q: fleet.RecordQuery{Since: "nonsense"}},
		"a turns cursor":       {q: fleet.RecordQuery{Since: turns.Next}},
		"prev as since":        {q: fleet.RecordQuery{Since: page.Prev}},
		"next as before":       {q: fleet.RecordQuery{Before: page.Next}},
		"both":                 {q: fleet.RecordQuery{Since: page.Next, Before: page.Prev}},
		"too many":             {q: fleet.RecordQuery{Limit: 101}},
		"less than none":       {q: fleet.RecordQuery{Limit: -1}},
		"another session's":    {q: fleet.RecordQuery{Since: changed(page.Next, func(c *cursor) { c.Thread = "x" })}, stale: true},
		"another start's":      {q: fleet.RecordQuery{Since: changed(page.Next, func(c *cursor) { c.Started++ })}, stale: true},
		"a frame that is new":  {q: fleet.RecordQuery{Since: changed(page.Next, func(c *cursor) { c.At++ })}, stale: true},
		"a frame not there":    {q: fleet.RecordQuery{Since: changed(page.Next, func(c *cursor) { c.Seq += 1000 })}, stale: true},
		"backwards from a new": {q: fleet.RecordQuery{Before: changed(page.Prev, func(c *cursor) { c.At++ })}, stale: true},
	} {
		_, err := a.d.Record(t.Context(), c.req, a.s.SessionRef, c.q)
		if err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) != c.stale {
			t.Errorf("%s is answered %v", name, err)
		}
	}
	if _, err := a.d.Turns(t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{Since: page.Next}); err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("a record cursor for the turns is answered %v", err)
	}
	var fe *fleet.Error
	if _, err := a.d.Record(t.Context(), fleet.Request{}, fleet.SessionRef{ID: "nobody"}, fleet.RecordQuery{}); !errors.As(err, &fe) || fe.Kind != fleet.ErrorNotFound {
		t.Errorf("a session that is not there is answered %v", err)
	}
}

// trimTo drops the journal's records up to one, while the service follows it.
func (a *aTurn) trimTo(through uint64) {
	a.t.Helper()
	s := a.held()
	s.mu.Lock()
	cl := s.link.cl
	s.mu.Unlock()
	must(a.t, cl.Trim(through))
	eventually(a.t, "the journal is trimmed", func() bool {
		floor, err := keeper.ReadJournal(a.d.journalOf(s), 1, 0, nil)
		must(a.t, err)
		return floor == through
	})
}

func TestSession_RecordAfterADrop(t *testing.T) {
	a := turnRig(t)
	for _, text := range []string{"one", "two", "three"} {
		a.sent("show answer "+text, fleet.OutcomeSubmitted)
		a.reads(fleet.StatusIdle)
	}
	all := a.record(fleet.RecordQuery{})
	if got := saidBy(all); len(got) != 6 || *all.HasOlder {
		t.Fatalf("the record is %q", got)
	}
	place := func(text string) cursor {
		c, err := readCursor("since", tagRecord, text, a.held().record())
		must(t, err)
		return c
	}
	var after []string // the cursor after each entry
	for next := a.record(fleet.RecordQuery{Limit: 1}); next.HasOlder != nil && *next.HasOlder; {
		c, err := readCursor("before", tagBefore, next.Prev, a.held().record())
		must(t, err)
		c.Tag = tagRecord
		raw, _ := json.Marshal(c)
		after = slices.Insert(after, 0, base64.RawURLEncoding.EncodeToString(raw))
		next = a.record(fleet.RecordQuery{Before: next.Prev, Limit: 1})
	}
	// after[i] names entry i+1: the first has none before it.
	back := a.record(fleet.RecordQuery{Limit: 5}).Prev // names the second
	middle := a.record(fleet.RecordQuery{Limit: 2}).Prev
	gone := place(after[1]).Seq // the third entry, and all before it
	a.trimTo(gone)

	check := func(when string) {
		t.Helper()
		page := a.record(fleet.RecordQuery{Limit: 3})
		if got := saidBy(page); *page.HasOlder || !slices.Equal(got, saidBy(all)[3:]) {
			t.Errorf("%s the record is %q, older %v", when, got, *page.HasOlder)
		}
		page = a.record(fleet.RecordQuery{Limit: 2})
		if !*page.HasOlder {
			t.Errorf("%s nothing is older than %q", when, saidBy(page))
		}
		if page = a.record(fleet.RecordQuery{Before: page.Prev}); *page.HasOlder || !slices.Equal(saidBy(page), saidBy(all)[3:4]) {
			t.Errorf("%s backwards there is %q, older %v", when, saidBy(page), *page.HasOlder)
		}
		if page = a.record(fleet.RecordQuery{Before: middle}); *page.HasOlder || !slices.Equal(saidBy(page), saidBy(all)[3:4]) {
			t.Errorf("%s backwards from an old cursor there is %q, older %v", when, saidBy(page), *page.HasOlder)
		}
		if page = a.record(fleet.RecordQuery{Before: back}); *page.HasOlder || len(page.Messages) != 0 {
			t.Errorf("%s backwards from what is gone there is %q, older %v", when, saidBy(page), *page.HasOlder)
		}
		if _, err := a.d.Record(t.Context(), fleet.Request{}, a.s.SessionRef, fleet.RecordQuery{Since: after[0]}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
			t.Errorf("%s a cursor with a dropped entry after it is answered %v", when, err)
		}
		for i := 1; i < len(after); i++ {
			if got := saidBy(a.walk(after[i], 0)...); !slices.Equal(got, saidBy(all)[i+2:]) {
				t.Errorf("%s after entry %d there is %q", when, i+1, got)
			}
		}
	}
	check("while the service is there")
	a.down()
	a.up()
	a.reads(fleet.StatusIdle)
	check("after a restart")
}

// memLinks keeps links as the service's store does.
type memLinks struct {
	mu   sync.Mutex
	all  []driver.DeliveryLink
	puts int
	put  func(driver.DeliveryLink)
}

func (m *memLinks) PutLink(l driver.DeliveryLink) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.put != nil {
		m.put(l)
	}
	m.puts++
	l.ID = "link-" + l.Delivery
	m.all = append(m.all, l)
	return l.ID
}

func (m *memLinks) RemoveLink(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.all = slices.DeleteFunc(m.all, func(l driver.DeliveryLink) bool { return l.ID == id })
}

func (m *memLinks) Links(conversation, _ string) (out []driver.DeliveryLink) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.all {
		if l.Conversation == conversation {
			out = append(out, l)
		}
	}
	return out
}

func (m *memLinks) SameSender(a, b string) bool { return a == b }

func TestSession_RecordNamesTheSender(t *testing.T) {
	const secret = "a value of the caller's"
	r, cfg := sessionRig(t)
	links := &memLinks{}
	a := &aTurn{t: t, r: r, cfg: cfg, cwd: t.TempDir(), d: open(t, cfg)}
	a.d.SetDeliveryLinks(links)
	addAccount(t, r, a.d, "one@example.test")
	spec := in(a.cwd)
	spec.Env, spec.Prompt = map[string]string{"TICKET": secret}, "the create's own"
	var err error
	a.s, err = a.d.Create(t.Context(), fleet.Request{DeliveryID: "created"}, "k", spec)
	must(t, err)
	eventually(t, "the prompt is read", func() bool { return len(a.asked("the create's own")) == 1 })
	a.reads(fleet.StatusIdle)

	links.put = func(l driver.DeliveryLink) {
		if l.Message == "" || slices.ContainsFunc(a.lines(linesFile), func(s string) bool { return strings.Contains(s, l.Message) }) {
			t.Errorf("the link of %s is kept after the message was written, or names none: %+v", l.Delivery, l)
		}
	}
	send := func(text, person, delivery string, want fleet.Outcome) {
		t.Helper()
		got, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, text, driver.SendOptions{Submit: true, Person: person, DeliveryID: delivery})
		must(t, err)
		if got.Outcome != want {
			t.Fatalf("%q is answered %+v", text, got)
		}
	}
	send("plain", "", "d1", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	send("with a line before it", "Ada", "d2", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	send("it holds "+secret, "", "d3", fleet.OutcomeSubmitted) // which the journal does not
	a.reads(fleet.StatusIdle)
	send("of no call", "", "", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	send("hold on", "", "d4", fleet.OutcomeSubmitted)
	a.file(busyFile, true)
	send("refused", "", "d5", fleet.OutcomeRefused)
	a.file(busyFile, false)
	a.file(deafFile, true)
	send("lost", "", "d6", fleet.OutcomeQueued) // and written again, once the turn is over
	a.interrupt()
	eventually(t, "the second try has begun its turn", func() bool { return len(a.calls("lost")) == 2 })
	a.file(deafFile, false)
	eventually(t, "it is read", func() bool { return len(a.asked("lost")) == 1 })
	a.reads(fleet.StatusIdle)

	want := map[string]string{"the create's own": "", "plain": "d1", "[person: Ada]\nwith a line before it": "d2 [person: Ada]",
		"of no call": "", "hold on": "d4", "lost": "d6"}
	names := func(when string) {
		t.Helper()
		seen := map[string]string{}
		for _, m := range a.record(fleet.RecordQuery{}).Messages {
			switch {
			case m.Role != fleet.RecordRoleUser:
			case strings.HasPrefix(m.Text, "it holds "):
				if strings.Contains(m.Text, secret) || m.Delivery != "" || m.Sender == nil || m.Sender.Kind != fleet.SenderUnknown {
					t.Errorf("%s a text that a mask changed reads %+v", when, m)
				}
			default:
				seen[m.Text] = strings.TrimSpace(m.Delivery + " " + m.LabelLine)
				if m.Sender != nil {
					t.Errorf("%s %q reads %+v", when, m.Text, m.Sender)
				}
			}
		}
		if !reflect.DeepEqual(seen, want) {
			t.Errorf("%s the senders are %q, want %q", when, seen, want)
		}
	}
	names("at first")
	if n := len(links.all); n != 5 || links.puts != 6 {
		t.Errorf("%d links are kept of %d", n, links.puts)
	}
	a.down()
	a.up()
	a.d.SetDeliveryLinks(links)
	names("after a restart")
}

func TestSession_RecordIsSaid(t *testing.T) {
	a := turnRig(t)
	events := a.events(driver.SubscribeFilter{})
	cursors := func() (out []string) {
		for _, e := range events(fleet.EventSessionRecord) {
			p := e.Payload.(fleet.SessionRecordPayload)
			if p.Ref.ID != a.s.ID || p.StartedAt == nil || !p.StartedAt.Equal(*a.s.StartedAt) {
				t.Errorf("an event says %+v", p)
			}
			out = append(out, p.Cursor)
		}
		return out
	}
	begun := time.Now()
	a.sent("show "+strings.Repeat("answer x; ", 40)+"answer last", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	next := a.record(fleet.RecordQuery{}).Next
	eventually(t, "the last entry is said", func() bool { all := cursors(); return len(all) > 0 && all[len(all)-1] == next })
	if n, most := len(cursors()), int(time.Since(begun)/recordWindow)+1; n > most {
		t.Errorf("%d events in %s", n, time.Since(begun))
	}
	if got := saidBy(a.record(fleet.RecordQuery{Since: next})); got != nil {
		t.Errorf("after the event's cursor there is %q", got)
	}
	// A call that its server leaves open is an entry of nobody's saying.
	server := a.server()
	a.sent("leave exec sleep 300", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.killServer()
	a.runs(server)
	next = a.record(fleet.RecordQuery{}).Next
	eventually(t, "its end is said", func() bool { all := cursors(); return all[len(all)-1] == next })
	if got := saidBy(a.record(fleet.RecordQuery{Limit: 1})); len(got) != 1 || !strings.Contains(got[0], "error: The session's server ended") {
		t.Errorf("the newest entry is %q", got)
	}
}

func TestRoutes_TheRecordAndTheTurns(t *testing.T) {
	r, cfg := sessionRig(t)
	c := serveAs(t, cfg, service.New("testbox"))
	c.signIn(r, "one@example.test")
	if caps := c.row().Capabilities; caps.ReadsRecord == nil || !*caps.ReadsRecord || caps.ReadsTurns == nil || !*caps.ReadsTurns ||
		caps.RecordFormat == nil || *caps.RecordFormat != fleet.RecordFormat || caps.ReportsConversation == nil || !*caps.ReportsConversation {
		t.Errorf("the row says %+v", caps)
	}
	var s fleet.Session
	c.call("POST", "/v1/machines/testbox/sessions", `{"cwd":"`+t.TempDir()+`","runtime":"codex","sandbox":{}}`, 201, &s)
	if s.Conversation == nil || !s.Conversation.Known || s.Conversation.ID != s.ID {
		t.Errorf("the conversation is %+v", s.Conversation)
	}
	path := "/v1/machines/testbox/sessions/" + s.ID
	t.Cleanup(func() { c.call("DELETE", path, "", 202, nil) })
	c.call("POST", path+"/input", `{"text":"show answer hello"}`, 200, nil)
	var page fleet.RecordPage
	eventually(t, "both entries", func() bool { c.call("GET", path+"/record", "", 200, &page); return len(page.Messages) == 2 })
	if m := page.Messages[0]; m.Sender == nil || m.Sender.Machine != "testbox" || m.LabelLine == "" || m.Text != m.LabelLine+"\nshow answer hello" {
		t.Errorf("the message reads %+v, from %+v", m, m.Sender)
	}
	var turns fleet.TurnsPage
	c.call("GET", path+"/turns", "", 200, &turns)
	if len(turns.Turns) != 1 || turns.Turns[0].Text != "hello" {
		t.Errorf("the turns are %+v", turns)
	}
	c.call("GET", path+"/record?since="+turns.Next, "", 400, nil)
}
