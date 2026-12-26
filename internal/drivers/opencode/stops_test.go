package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #718 on what the real runtime recorded on both of its lines
// (testdata/stops, made by stops_integration_test.go), served again as it was. T1
// to T4 and W1 to W7 are the rows of the issue's plan.

const stopID = "ses_watched"

// stopRuntime serves one session's messages and the status map, oldest message
// first here whatever the line.
type stopRuntime struct {
	mu     sync.Mutex
	wire2  bool
	msgs   []json.RawMessage
	status map[string]any
	events chan string
	limits []string // the limit of every list that was read
}

func (r *stopRuntime) set(msgs []json.RawMessage, status map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs, r.status = msgs, status
}

func (r *stopRuntime) reads() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.limits...)
}

func (r *stopRuntime) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path := strings.TrimPrefix(req.URL.Path, "/api")
	if path == "/event" {
		w.Header().Set("Content-Type", "text/event-stream")
		first := `{"type":"server.connected","properties":{}}`
		if r.wire2 {
			first = `{"type":"server.connected","data":{}}`
		}
		fmt.Fprintf(w, "data: %s\n\n", first)
		w.(http.Flusher).Flush()
		for {
			select {
			case ev := <-r.events:
				fmt.Fprintf(w, "data: %s\n\n", ev)
				w.(http.Flusher).Flush()
			case <-req.Context().Done():
				return
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch path {
	case "/session/status":
		_ = json.NewEncoder(w).Encode(r.status)
	case "/session/active":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": r.status})
	case "/session/" + stopID + "/message":
		limit, _ := strconv.Atoi(req.URL.Query().Get("limit"))
		r.limits = append(r.limits, req.URL.Query().Get("limit"))
		end := len(r.msgs)
		if skip, err := strconv.Atoi(req.URL.Query().Get("cursor")); err == nil {
			end = max(0, end-skip)
		}
		start := 0
		if limit > 0 {
			start = max(0, end-limit)
		}
		page := append([]json.RawMessage{}, r.msgs[start:end]...)
		if !r.wire2 {
			_ = json.NewEncoder(w).Encode(page)
			return
		}
		for i, j := 0, len(page)-1; i < j; i, j = i+1, j-1 {
			page[i], page[j] = page[j], page[i]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page, "cursor": map[string]any{"next": strconv.Itoa(len(r.msgs) - start)}})
	default:
		http.NotFound(w, req)
	}
}

func newStopDriver(t *testing.T, twoX bool) (*Driver, *stopRuntime) {
	t.Helper()
	r := &stopRuntime{wire2: twoX, events: make(chan string, 8), status: map[string]any{}}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	opts := []Option{WithBaseURL(srv.URL), WithCredential("opencode", "pw"), withStatusTTL(0, 0)}
	if twoX {
		opts = append(opts, withSharedWire2())
	}
	d, err := New(context.Background(), "test-machine", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d.stopNextTurn()
		d.stopFeeds()
	})
	d.mu.Lock()
	d.seen[stopID] = knownSession{srv: d.shared}
	d.mu.Unlock()
	return d, r
}

// stopFixture is a recording: its messages, oldest first, and its status map with
// the watched session under stopID.
func stopFixture(t *testing.T, name string) (msgs []json.RawMessage, status map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "stops", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Messages json.RawMessage `json:"messages"`
		Status   map[string]any  `json:"status"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if data, ok := file.Status["data"].(map[string]any); ok {
		file.Status = data
	}
	own := ""
	if strings.HasPrefix(name, "2x-") {
		var list struct {
			Data []json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(file.Messages, &list); err != nil {
			t.Fatal(err)
		}
		for i := len(list.Data) - 1; i >= 0; i-- {
			msgs = append(msgs, list.Data[i])
		}
		// Its messages do not name their session. Of these recordings, only the ones
		// taken in the middle of the session's own turn have it in the status.
		if strings.HasPrefix(name, "2x-busy") && len(file.Status) == 1 {
			for id := range file.Status {
				own = id
			}
		}
	} else {
		if err := json.Unmarshal(file.Messages, &msgs); err != nil {
			t.Fatal(err)
		}
		var first struct {
			Info struct {
				SessionID string `json:"sessionID"`
			} `json:"info"`
		}
		_ = json.Unmarshal(msgs[0], &first)
		own = first.Info.SessionID
	}
	status = map[string]any{}
	for id, st := range file.Status {
		if id == own {
			id = stopID
		}
		status[id] = st
	}
	return msgs, status
}

func stopSaid(r driver.StopResult) string {
	out := string(r.State)
	if r.Limited {
		out += ", limited"
	}
	if r.Answer != nil {
		out += ": " + r.Answer.Text
	} else if r.NoAnswer != "" {
		out += " (" + r.NoAnswer + ")"
	}
	return out
}

func pollStop(t *testing.T, d *Driver, w *driver.StopWatch) string {
	t.Helper()
	got, err := d.StopPoll(context.Background(), fleet.SessionRef{ID: stopID}, "", []driver.StopWatch{*w})
	if err != nil || len(got) != 1 || got[0].Number != w.Number {
		t.Fatalf("poll = %+v, %v", got, err)
	}
	w.Scan = got[0].Scan
	return stopSaid(got[0])
}

func TestStops_WhatTheRuntimeRecorded(t *testing.T) {
	none := func(why string) string { return "finished (" + why + ")" }
	helperText := `answer to <background-result kind="`
	rows := []struct {
		row, fixture string
		number       int
		own          []int
		want         string
	}{
		{"T1 refused for the limit", "1x-limit", 1, nil, "usage_limit, limited"},
		{"T1 refused for the limit", "2x-limit", 1, nil, "usage_limit, limited"},
		{"T1, T4 aborted there and resumed", "2x-limit-resumed", 1, nil, "finished, limited: answer to continue"},
		{"T2 a failed turn", "1x-failed", 1, nil, "failed (" + driver.NoAnswerFailed + ")"},
		{"T2 a failed turn", "2x-failed", 1, nil, "failed (" + driver.NoAnswerFailed + ")"},
		{"an interrupted turn", "1x-interrupted", 2, nil, "failed (" + driver.NoAnswerFailed + ")"},
		{"an interrupted turn", "2x-interrupted", 2, nil, "failed (" + driver.NoAnswerFailed + ")"},
		{"the turn before it", "1x-interrupted", 1, nil, "failed (" + driver.NoAnswerFailed + ")"},
		{"the turn before it", "2x-interrupted", 1, nil, "failed (" + driver.NoAnswerFailed + ")"},

		{"W1 a message after the turn", "1x-prompted-in-final", 1, nil, "finished: held answer"},
		{"W1 a message after the turn", "2x-prompted-in-final", 1, nil, "finished: held answer"},
		{"its own turn", "1x-prompted-in-final", 2, nil, "finished: answer to [from #2: carol]\nSAY two"},
		{"its own turn", "2x-prompted-in-final", 2, nil, "finished: answer to [from #2: carol]\nSAY two"},
		{"W3 another sender's message absorbed", "1x-prompted-mid-turn", 1, nil, none(driver.NoAnswerShared)},
		{"W3 another sender's message absorbed", "2x-prompted-mid-turn", 1, nil, none(driver.NoAnswerShared)},
		{"W3 the same sender's", "1x-prompted-mid-turn", 1, []int{2}, "finished: answer to [from #2: carol]\nSAY two"},
		{"W3 the same sender's", "2x-prompted-mid-turn", 1, []int{2}, "finished: answer to [from #2: carol]\nSAY two"},
		{"W4 absorbed itself", "1x-prompted-mid-turn", 2, nil, none(driver.NoAnswerJoined)},
		{"W4 absorbed itself", "2x-prompted-mid-turn", 2, nil, none(driver.NoAnswerJoined)},
		{"W3 a waiting message handed to the turn", "1x-absorbed-waiting", 1, nil, none(driver.NoAnswerShared)},
		{"W3 a waiting message handed to the turn", "2x-absorbed-waiting", 1, nil, none(driver.NoAnswerShared)},
		{"W5 two turns", "1x-two-senders", 1, nil, "finished: answer to [from #1: alice]\nSAY one"},
		{"W5 two turns", "2x-two-senders", 1, nil, "finished: answer to [from #1: alice]\nSAY one"},
		{"the second", "1x-two-senders", 2, nil, "finished: after the tool"},
		{"the second", "2x-two-senders", 2, nil, "finished: after the tool"},
		{"W6 a sub-task's result after the first answer", "2x-child-done", 1, nil, "finished: " + helperText + "subagent"},
		{"W6 a shell's result after the first answer", "2x-background-shell-done", 1, nil, "finished: " + helperText + "shell"},
		{"a sub-task inside the turn", "1x-child-done", 1, nil, "finished: after the tool"},

		{"a running child", "1x-child-running", 1, nil, "running"},
		{"a running child", "2x-child-running", 1, nil, "running"},
		{"a running grandchild", "2x-grandchild-running", 1, nil, "running"},
		{"the grandchild is done", "2x-grandchild-done", 1, nil, "finished: " + helperText + "subagent"},
		{"a running shell", "1x-background-shell-running", 1, nil, "running"},
		{"a running shell", "2x-background-shell-running", 1, nil, "running"},
		{"the shell is done", "1x-background-shell-done", 1, nil, "finished: after the tool"},
		{"another number", "2x-prompted-in-final", 9, nil, "waiting"},
	}
	for _, row := range rows {
		t.Run(row.fixture+" "+row.row, func(t *testing.T) {
			msgs, status := stopFixture(t, row.fixture)
			d, r := newStopDriver(t, strings.HasPrefix(row.fixture, "2x-"))
			// A helper's report is quoted whole in the stand-in's answer.
			is := func(got string) bool {
				return got == row.want || strings.HasSuffix(row.want, helperText+"subagent") && strings.HasPrefix(got, row.want) ||
					strings.HasSuffix(row.want, helperText+"shell") && strings.HasPrefix(got, row.want)
			}
			r.set(msgs, status)
			w := driver.StopWatch{Number: row.number, Own: append(row.own, row.number)}
			if got := pollStop(t, d, &w); !is(got) {
				t.Fatalf("in one pass: %s, want %s", got, row.want)
			}

			// A pass after every message, the session busy until the last, ends the same
			// and says `finished` only once it is.
			w.Scan = ""
			for i := range msgs {
				if i+1 < len(msgs) {
					r.set(msgs[:i+1], map[string]any{stopID: map[string]any{"type": "busy"}})
				} else {
					r.set(msgs, status)
				}
				got := pollStop(t, d, &w)
				if done := strings.HasPrefix(got, "finished"); (done || i+1 == len(msgs)) && !is(got) {
					t.Fatalf("after message %d of %d: %s, want %s", i+1, len(msgs), got, row.want)
				} else if done {
					break
				}
			}
		})
	}
}

// stopLater moves the times of a recording so that its message first was made a
// moment ago, and whatever ended it ends it in a moment.
func stopLater(t *testing.T, first json.RawMessage) func([]json.RawMessage) []json.RawMessage {
	t.Helper()
	times := regexp.MustCompile(`"(created|completed)": ?([0-9]{13})\b`)
	made, _ := strconv.ParseInt(times.FindStringSubmatch(string(first))[2], 10, 64)
	now := time.Now().UnixMilli()
	return func(msgs []json.RawMessage) (out []json.RawMessage) {
		for _, m := range msgs {
			out = append(out, times.ReplaceAllFunc(m, func(at []byte) []byte {
				f := times.FindSubmatch(at)
				ms, _ := strconv.ParseInt(string(f[2]), 10, 64)
				if ms += now - made; ms > now {
					ms += time.Minute.Milliseconds()
				}
				return fmt.Appendf(nil, `"%s":%d`, f[1], ms)
			}))
		}
		return out
	}
}

// Refused over and over, aborted and resumed: what 1.x says in its status and 2.x
// in its events alone. The message the abort leaves says nothing of it.
func TestStops_RefusedOverAndOver(t *testing.T) {
	for _, line := range []string{"1x-limit", "2x-busy"} {
		t.Run(line, func(t *testing.T) {
			d, r := newStopDriver(t, line == "2x-busy")
			w := driver.StopWatch{Number: 1, Own: []int{1}}
			msgs, status := stopFixture(t, line)
			aborted, _ := stopFixture(t, line+"-aborted")
			resumed, _ := stopFixture(t, line+"-resumed")
			r.set(aborted, nil)
			if got := pollStop(t, d, &w); got != "failed ("+driver.NoAnswerFailed+")" {
				t.Fatalf("aborted, and nobody saw why: %s", got)
			}

			// As if it were recorded now: when it was refused is told by the clock.
			later := stopLater(t, msgs[len(msgs)-1])
			msgs, aborted, resumed = later(msgs), later(aborted), later(resumed)
			w.Scan = ""
			r.set(msgs, status)
			if r.wire2 {
				if got := pollStop(t, d, &w); got != "running" {
					t.Fatalf("before the runtime said so: %s", got)
				}
				for _, attempt := range []int{limitAttempt - 1, limitAttempt} {
					r.events <- fmt.Sprintf(`{"type":"session.retry.scheduled","data":{"sessionID":%q,"attempt":%d,"error":{"type":"provider.rate-limit","message":"Too many requests"}}}`, stopID, attempt)
				}
			}
			waitFor(t, "the limit", func() bool { return pollStop(t, d, &w) == "usage_limit, limited" })
			r.set(aborted, nil)
			if got := pollStop(t, d, &w); got != "usage_limit, limited" {
				t.Fatalf("aborted: %s", got)
			}
			r.set(resumed, nil)
			if got := pollStop(t, d, &w); got != "finished, limited: answer to continue" {
				t.Fatalf("resumed: %s", got)
			}
		})
	}
}

// A message that waited for the next turn is read by the turn a prompt starts: one
// answer to two.
func TestStops_AWaitingMessageBeforeAPrompt(t *testing.T) {
	for _, line := range []string{"1x", "2x"} {
		msgs, status := stopFixture(t, line+"-waiting-then-prompt")
		d, r := newStopDriver(t, line == "2x")
		r.set(msgs, status)
		for number, own := range map[int][]int{1: {1}, 2: {2}} {
			w := driver.StopWatch{Number: number, Own: own}
			if got := pollStop(t, d, &w); got != "finished ("+driver.NoAnswerShared+")" {
				t.Fatalf("%s #%d: %s", line, number, got)
			}
			w = driver.StopWatch{Number: number, Own: []int{1, 2}}
			if got := pollStop(t, d, &w); !strings.HasPrefix(got, "finished: ") {
				t.Fatalf("%s #%d, both of one sender's: %s", line, number, got)
			}
		}
	}
}

func wire2Message(t *testing.T, m map[string]any, id string, at int64) json.RawMessage {
	t.Helper()
	tm := map[string]any{"created": at}
	if m["type"] == "assistant" && m["finish"] != nil {
		tm["completed"] = at + 1
	}
	m["id"], m["time"] = id, tm
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A helper's report starts a turn: until its answer is there the session is not
// done, and a report nothing came of does not hold it for ever.
func TestStops_AHelpersReportIsNotTheEnd(t *testing.T) {
	msgs, status := stopFixture(t, "2x-background-shell-done")
	d, r := newStopDriver(t, true)
	r.set(msgs[:5], status) // idle by the status
	w := driver.StopWatch{Number: 1, Own: []int{1}}
	if got := pollStop(t, d, &w); got != "running" {
		t.Fatalf("one look: %s", got)
	}
	if got := pollStop(t, d, &w); got != "finished: after the tool" {
		t.Fatalf("two looks: %s", got)
	}
}

// W5: another turn begins, with a helper of the first running and with none.
func TestStops_ANewTurn(t *testing.T) {
	running, _ := stopFixture(t, "2x-background-shell-running")
	after, _ := stopFixture(t, "2x-prompted-in-final")
	next := after[2:] // carol's prompt, its answer and the end
	d, r := newStopDriver(t, true)
	w := driver.StopWatch{Number: 1, Own: []int{1}}
	r.set(append(append([]json.RawMessage{}, running...), next...), nil)
	if got := pollStop(t, d, &w); got != "running" {
		t.Fatalf("its helper still runs: %s", got)
	}
	done, _ := stopFixture(t, "2x-background-shell-done")
	var ends []json.RawMessage
	for _, m := range done[len(running):] {
		ends = append(ends, m)
	}
	// The helper of this recording has the id of the other's.
	r.set(append(append(append([]json.RawMessage{}, done[:len(running)]...), next...), ends...), nil)
	if got := pollStop(t, d, &w); got != "finished ("+driver.NoAnswerCutShort+")" {
		t.Fatalf("its helper ended in a later turn: %s", got)
	}
	r.set(append(append([]json.RawMessage{}, done...), next...), nil)
	if got := pollStop(t, d, &w); !strings.HasPrefix(got, "finished: answer to <background-result") {
		t.Fatalf("no helper left when it began: %s", got)
	}
}

// T3: a good turn, then another sender's that fails.
func TestStops_ALaterTurnFails(t *testing.T) {
	for _, line := range []string{"1x", "2x"} {
		good, _ := stopFixture(t, line+"-two-senders")
		n := 2 // the prompt and its answer
		if line == "2x" {
			n = 3 // and the end of the turn
		}
		bad, _ := stopFixture(t, line+"-failed")
		bad[0] = json.RawMessage(strings.Replace(string(bad[0]), "[from #1: alice]", "[from #2: carol]", 1))
		d, r := newStopDriver(t, line == "2x")
		r.set(append(append([]json.RawMessage{}, good[:n]...), bad...), nil)
		one, two := driver.StopWatch{Number: 1, Own: []int{1}}, driver.StopWatch{Number: 2, Own: []int{2}}
		if got := pollStop(t, d, &one); got != "finished: answer to [from #1: alice]\nSAY one" {
			t.Fatalf("%s, the good one: %s", line, got)
		}
		if got := pollStop(t, d, &two); got != "failed ("+driver.NoAnswerFailed+")" {
			t.Fatalf("%s, the other: %s", line, got)
		}
	}
}

// A server that was stopped took its helpers and its turns with it.
func TestStops_TheServerWasStartedAgain(t *testing.T) {
	msgs, _ := stopFixture(t, "2x-background-shell-restarted")
	d, r := newStopDriver(t, true)
	r.set(msgs, nil)
	w := driver.StopWatch{Number: 1, Own: []int{1}}
	if got := pollStop(t, d, &w); got != "running" {
		t.Fatalf("before: %s", got)
	}
	d.shared.proc = &process{started: time.Now()}
	if got := pollStop(t, d, &w); got != "finished: after the tool" {
		t.Fatalf("after: %s", got)
	}

	msgs, status := stopFixture(t, "2x-busy")
	d, r = newStopDriver(t, true)
	r.set(msgs, status)
	w.Scan = ""
	if got := pollStop(t, d, &w); got != "running" {
		t.Fatalf("before: %s", got)
	}
	d.shared.proc = &process{started: time.Now()}
	r.set(msgs, nil)
	if got := pollStop(t, d, &w); got != "failed ("+driver.NoAnswerFailed+")" {
		t.Fatalf("a turn that went with it: %s", got)
	}
}

// W7: nothing is started to look at a parked session, and nothing is read.
func TestStops_AParkedServerIsNotAsked(t *testing.T) {
	d, _ := newStopDriver(t, true)
	note := &parkNote{}
	srv := &server{wire: wire2}
	srv.park.Store(note)
	d.shared = nil
	d.seen[stopID] = knownSession{srv: srv}
	scan := func(s stopScan) driver.StopWatch {
		raw, _ := json.Marshal(s)
		return driver.StopWatch{Number: 1, Scan: string(raw)}
	}
	said := func(s stopScan) string {
		w := scan(s)
		return pollStop(t, d, &w)
	}
	if got := said(stopScan{}); got != "unknown" {
		t.Fatalf("nothing known: %s", got)
	}
	answered := &driver.StopWindow{Seen: true, Outcome: driver.OutcomeAnswer, Text: "done"}
	if got := said(stopScan{Answered: answered}); got != "finished: done" {
		t.Fatalf("only helpers were left: %s", got)
	}
	if got := said(stopScan{Going: true}); got != "unknown" {
		t.Fatalf("a turn that was running, and no word of its end: %s", got)
	}
	for _, note := range []*parkNote{{cause: causeMemoryLimit}, {lastTurn: &fleet.TurnEnd{Outcome: "interrupted"}}} {
		srv.park.Store(note)
		if got := said(stopScan{Going: true}); got != "failed ("+driver.NoAnswerFailed+")" {
			t.Fatalf("a turn cut off by the stop: %s", got)
		}
	}
	d.shared = &server{}
}

// A session that is gone, and a message that is in the record no more.
func TestStops_Gone(t *testing.T) {
	d, r := newStopDriver(t, false)
	ctx := context.Background()
	if _, _, err := d.StopCheck(ctx, fleet.SessionRef{ID: "ses_other"}); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("check: %v", err)
	}
	if _, err := d.StopPoll(ctx, fleet.SessionRef{ID: "ses_other"}, "", nil); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("poll: %v", err)
	}
	if _, cannot, err := d.StopCheck(ctx, fleet.SessionRef{ID: stopID}); cannot != "" || err != nil {
		t.Fatalf("check: %q %v", cannot, err)
	}
	msgs, status := stopFixture(t, "1x-child-running")
	r.set(msgs, status)
	w := driver.StopWatch{Number: 1, Own: []int{1}}
	if got := pollStop(t, d, &w); got != "running" {
		t.Fatalf("got %s", got)
	}
	r.set(msgs[:0], map[string]any{})
	if got := pollStop(t, d, &w); got != "failed ("+driver.NoAnswerReplaced+")" {
		t.Fatalf("got %s", got)
	}
}

// A long record is read from its end, and no further back than the message. While
// a long turn runs with nothing new given to it, one short read settles a pass.
func TestStops_ALongRecord(t *testing.T) {
	d, r := newStopDriver(t, true)
	var msgs []json.RawMessage
	add := func(m map[string]any) {
		msgs = append(msgs, wire2Message(t, m, fmt.Sprintf("msg_%05d", len(msgs)), int64(1000+10*len(msgs))))
	}
	answer := func(text, finish string) map[string]any {
		return map[string]any{"type": "assistant", "finish": finish, "content": []any{map[string]any{"type": "text", "text": text}}}
	}
	for i := range 400 {
		add(map[string]any{"type": "user", "text": "words"})
		add(answer(fmt.Sprint("old ", i), "stop"))
		add(map[string]any{"type": "idle", "outcome": "succeeded"})
	}
	add(map[string]any{"type": "user", "text": "[from #1: alice]\ngo"})
	for range 300 {
		add(answer("step", "tool-calls"))
	}
	busy := map[string]any{stopID: map[string]any{"type": "running"}}
	r.set(msgs, busy)
	w := driver.StopWatch{Number: 1, Own: []int{1}}
	if got := pollStop(t, d, &w); got != "running" {
		t.Fatalf("got %s", got)
	}
	before := len(r.reads())
	if got := pollStop(t, d, &w); got != "running" {
		t.Fatalf("got %s", got)
	}
	if reads := r.reads()[before:]; len(reads) != 1 || reads[0] != "32" {
		t.Fatalf("a pass over a running turn read %v", reads)
	}
	add(answer("the end", "stop"))
	add(map[string]any{"type": "idle", "outcome": "succeeded"})
	r.set(msgs, nil)
	if got := pollStop(t, d, &w); got != "finished: the end" {
		t.Fatalf("got %s", got)
	}
}

// The follow of a session's events ends with the driver, and by itself when no pass
// asks any more.
func TestStops_TheFollowEnds(t *testing.T) {
	d, r := newStopDriver(t, true)
	msgs, status := stopFixture(t, "2x-busy")
	r.set(msgs, status)
	w := driver.StopWatch{Number: 1, Own: []int{1}}
	pollStop(t, d, &w)
	d.waitMu.Lock()
	f := d.stopFollows[stopID]
	f.timer.Reset(time.Millisecond)
	d.waitMu.Unlock()
	waitFor(t, "the follow to end", func() bool {
		d.waitMu.Lock()
		defer d.waitMu.Unlock()
		return f.dead && d.stopFollows[stopID] == nil
	})
	pollStop(t, d, &w)
	d.stopNextTurn() // returns only when every follow has ended
	pollStop(t, d, &w)
}
