package service

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

func TestStopNoticeText(t *testing.T) {
	for _, tc := range []struct {
		number  int
		id      string
		machine fleet.MachineId
		reason  string
		want    string
	}{
		{3, "alice", "one", stopReasonFinished, "request #3: session alice on one stopped: finished"},
		{12, "\x00\x01", "peer-2", stopReasonClosed, "request #12: session unidentified on peer-2 stopped: session closed"},
		// The number never reached this machine.
		{0, "alice", "one", stopReasonFailed, "request: session alice on one stopped: failed"},
	} {
		if got := stopNoticeText(tc.number, tc.id, tc.machine, tc.reason); got != tc.want {
			t.Errorf("stopNoticeText = %q, want %q", got, tc.want)
		}
	}
}

func TestStopReasons(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   driver.StopResult
		want []string
	}{
		{"finished", driver.StopResult{State: driver.StopFinished}, []string{stopReasonFinished}},
		{"failed", driver.StopResult{State: driver.StopFailed}, []string{stopReasonFailed}},
		{"usage limit", driver.StopResult{State: driver.StopUsageLimit}, []string{stopReasonUsageLimit}},
		{"usage limit, both ways", driver.StopResult{State: driver.StopUsageLimit, Limited: true}, []string{stopReasonUsageLimit}},
		{"the limit, then the resumed turn's end, in one pass", driver.StopResult{State: driver.StopFinished, Limited: true},
			[]string{stopReasonUsageLimit, stopReasonFinished}},
		{"the limit, then a failure", driver.StopResult{State: driver.StopFailed, Limited: true},
			[]string{stopReasonUsageLimit, stopReasonFailed}},
		{"resumed and still running", driver.StopResult{State: driver.StopRunning, Limited: true}, []string{stopReasonUsageLimit}},
		// Not taken yet is not a prompt, and unknown is not finished.
		{"waiting", driver.StopResult{State: driver.StopWaiting}, nil},
		{"running", driver.StopResult{State: driver.StopRunning}, nil},
		{"unknown", driver.StopResult{State: driver.StopUnknown}, nil},
	} {
		if got := stopReasons(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func stopStoreAt(t *testing.T, dir string, clock *time.Time) *stopStore {
	t.Helper()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ss := newStopStore()
	ss.now = func() time.Time { return *clock }
	if err := ss.load(st); err != nil {
		t.Fatal(err)
	}
	return ss
}

// watched arms a watch the way a send does.
func watched(ss *stopStore, request string, number int) stopKey {
	key := stopKey{"m", request}
	ss.prepare(stopWatch{Origin: "m", Request: request, Handle: "bob", Runtime: "r", Number: number, Checked: true})
	ss.settle(key, true)
	return key
}

// Each reason is offered once, whether it is still pending or was handed over, and
// nothing follows the one that closes the request.
func TestStopStore_EachReasonOnce(t *testing.T) {
	ss := newStopStore()
	key := watched(ss, "a", 1)
	limited := driver.StopResult{State: driver.StopUsageLimit, Limited: true, Scan: "s1"}
	ss.note(key, stopReasons(limited), &limited)
	ss.note(key, stopReasons(limited), &limited)
	if w, _ := ss.get(key); !slices.Equal(w.Pending, []string{stopReasonUsageLimit}) || w.State != stopArmed || !w.Taken || w.Scan != "s1" {
		t.Fatalf("after the limit: %+v", w)
	}
	ss.sent(key, stopReasonUsageLimit)
	done := driver.StopResult{State: driver.StopFinished, Limited: true, Answer: &driver.StopAnswer{Text: "hi"}, Scan: "s2"}
	ss.note(key, stopReasons(done), &done)
	w, _ := ss.get(key)
	if !slices.Equal(w.Pending, []string{stopReasonFinished}) || !slices.Equal(w.Reasons, []string{stopReasonUsageLimit}) ||
		w.State != stopEnded || w.Answer == nil || w.Answer.Text != "hi" || w.Scan != "" {
		t.Fatalf("after the end: %+v", w)
	}
	ss.note(key, []string{stopReasonClosed}, nil)
	if w, _ := ss.get(key); len(w.Pending) != 1 {
		t.Fatalf("something was added after the end: %+v", w)
	}
}

func TestStopStore_ARefusedSendIsNotWatched(t *testing.T) {
	ss := newStopStore()
	key := stopKey{"m", "a"}
	ss.prepare(stopWatch{Origin: "m", Request: "a", Handle: "bob"})
	ss.note(key, []string{stopReasonFinished}, nil)
	if w, _ := ss.get(key); len(w.Pending) != 0 {
		t.Fatalf("noted before the send had an outcome: %+v", w)
	}
	if ss.settle(key, false) {
		t.Fatal("a refused send is watched")
	}
	if _, ok := ss.get(key); ok {
		t.Fatal("its watch was kept")
	}
	// A refused repeat leaves the watch an earlier attempt armed.
	watched(ss, "a", 1)
	ss.prepare(stopWatch{Origin: "m", Request: "a", Handle: "bob"})
	if !ss.settle(key, false) {
		t.Fatal("a refused repeat dropped the first attempt's watch")
	}
}

// What was found and not handed over is offered again after a restart, oldest
// request first; what was handed over is not. A send whose outcome was never
// known is watched.
func TestStopStore_ARestart(t *testing.T) {
	dir, clock := t.TempDir(), time.Unix(1000, 0).UTC()
	ss := stopStoreAt(t, dir, &clock)
	var keys []stopKey
	for i, req := range []string{"c", "a", "b"} {
		clock = clock.Add(time.Minute)
		keys = append(keys, watched(ss, req, i+1))
		ss.note(keys[i], []string{stopReasonFinished}, nil)
	}
	ss.sent(keys[2], stopReasonFinished)
	ss.prepare(stopWatch{Origin: "m", Request: "interrupted", Handle: "bob"})

	back := stopStoreAt(t, dir, &clock)
	if !back.restored {
		t.Fatal("the loop does not wait for StartStops")
	}
	var pending []string
	for _, w := range back.orderedLocked() {
		if len(w.Pending) > 0 {
			pending = append(pending, w.Request)
		}
	}
	if !slices.Equal(pending, []string{"c", "a"}) {
		t.Fatalf("pending = %v", pending)
	}
	if w, _ := back.get(stopKey{"m", "interrupted"}); w.State != stopArmed {
		t.Fatalf("the interrupted send is %q", w.State)
	}
}

// Over the size bound the oldest answers are left out of the document, and no
// watch is.
func TestStopStore_TheOldestAnswersGoFirst(t *testing.T) {
	dir, clock := t.TempDir(), time.Unix(1000, 0).UTC()
	ss := stopStoreAt(t, dir, &clock)
	const n = 90
	text := strings.Repeat("x", driver.StopAnswerCap)
	for i := range n {
		clock = clock.Add(time.Second)
		key := watched(ss, strconv.Itoa(i), i+1)
		ss.note(key, []string{stopReasonFinished}, &driver.StopResult{State: driver.StopFinished, Answer: &driver.StopAnswer{Text: text}})
	}
	if raw, _ := json.MarshalIndent(ss.docLocked(), "", "  "); len(raw) > stopDocCap {
		t.Fatalf("the document is %d bytes", len(raw))
	}
	back := stopStoreAt(t, dir, &clock).orderedLocked()
	if len(back) != n || back[0].Answer != nil || back[n-1].Answer == nil {
		t.Fatalf("%d watches, the oldest has an answer: %v, the newest: %v", len(back), back[0].Answer != nil, back[n-1].Answer != nil)
	}
	if w, _ := ss.get(stopKey{"m", "0"}); w.Answer == nil {
		t.Fatal("the running service lost an answer it still holds")
	}
}

// A new reading state alone is written now and then, not on every pass.
func TestStopStore_AReadingStateIsNotWrittenEveryPass(t *testing.T) {
	dir, clock := t.TempDir(), time.Unix(1000, 0).UTC()
	ss := stopStoreAt(t, dir, &clock)
	key := watched(ss, "a", 1)
	read := func(scan string) string {
		ss.note(key, nil, &driver.StopResult{State: driver.StopRunning, Scan: scan})
		w, _ := stopStoreAt(t, dir, &clock).get(key)
		return w.Scan
	}
	if got := read("s1"); got != "s1" {
		t.Fatalf("the pass that saw the message taken wrote %q", got)
	}
	if got := read("s2"); got != "s1" {
		t.Fatalf("the next pass wrote %q", got)
	}
	clock = clock.Add(stopFlushEvery)
	if got := read("s3"); got != "s3" {
		t.Fatalf("after a while the document has %q", got)
	}
}

// The schedule: 2 s while something happens, doubling to 60 s when nothing does.
func TestStopDue_SlowsToAMinute(t *testing.T) {
	now := time.Unix(0, 0)
	var d stopDue
	var got []time.Duration
	for range 7 {
		d.next(now, false, stopPollMin, stopPollMax)
		got = append(got, d.at.Sub(now))
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute, time.Minute}
	if !slices.Equal(got, want) {
		t.Fatalf("intervals = %v, want %v", got, want)
	}
	if d.next(now, true, stopPollMin, stopPollMax); d.every != stopPollMin {
		t.Fatalf("a working session is read every %v", d.every)
	}
}

func TestNewStopAnswer(t *testing.T) {
	if driver.NewStopAnswer("") != nil {
		t.Fatal("no text is an answer")
	}
	if a := driver.NewStopAnswer("done"); a.Text != "done" || a.Truncated {
		t.Fatalf("answer = %+v", a)
	}
	a := driver.NewStopAnswer(strings.Repeat("é", driver.StopAnswerCap))
	if !a.Truncated || len(a.Text) > driver.StopAnswerCap || strings.Trim(a.Text, "é") != "" {
		t.Fatalf("cut to %d bytes, truncated=%v", len(a.Text), a.Truncated)
	}
}
