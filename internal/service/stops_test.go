package service

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

func TestStopNoticeText(t *testing.T) {
	cases := []struct {
		name    string
		number  int
		id      string
		machine fleet.MachineId
		reason  string
		want    string
	}{
		{
			name: "finished", number: 3, id: "alice", machine: "one", reason: stopReasonFinished,
			want: "request #3: session alice on one stopped: finished",
		},
		{
			name: "a doubtful id falls back", number: 12, id: "\x00\x01", machine: "peer-2", reason: stopReasonClosed,
			want: "request #12: session unidentified on peer-2 stopped: session closed",
		},
		{
			name: "an id holding a bracket cannot forge a label", number: 1, id: "a[b]c", machine: "m", reason: stopReasonWaiting,
			want: "request #1: session abc on m stopped: waiting for an answer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stopNoticeText(tc.number, tc.id, tc.machine, tc.reason); got != tc.want {
				t.Errorf("stopNoticeText = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStopReasons(t *testing.T) {
	cases := []struct {
		name string
		in   driver.StopResult
		want []stopNotice
	}{
		{name: "finished", in: driver.StopResult{State: driver.StopFinished}, want: []stopNotice{{stopReasonFinished, true}}},
		{name: "failed", in: driver.StopResult{State: driver.StopFailed}, want: []stopNotice{{stopReasonFailed, true}}},
		{name: "usage limit alone", in: driver.StopResult{State: driver.StopUsageLimit}, want: []stopNotice{{stopReasonUsageLimit, false}}},
		{name: "waiting", in: driver.StopResult{State: driver.StopWaiting}, want: []stopNotice{{stopReasonWaiting, false}}},
		{name: "running", in: driver.StopResult{State: driver.StopRunning}},
		{name: "unknown", in: driver.StopResult{State: driver.StopUnknown}},
		{
			// T4: one pass sees the limit and the finished, resumed turn; both
			// notices go out, usage limit first.
			name: "limit then finished",
			in:   driver.StopResult{State: driver.StopFinished, Limited: true},
			want: []stopNotice{{stopReasonUsageLimit, false}, {stopReasonFinished, true}},
		},
		{
			name: "limit then failed",
			in:   driver.StopResult{State: driver.StopFailed, Limited: true},
			want: []stopNotice{{stopReasonUsageLimit, false}, {stopReasonFailed, true}},
		},
		{
			// The flag without a newest outcome still names the limit, once.
			name: "flag with a running turn",
			in:   driver.StopResult{State: driver.StopRunning, Limited: true},
			want: []stopNotice{{stopReasonUsageLimit, false}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stopReasons(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("stopReasons = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("stopReasons = %+v, want %+v", got, tc.want)
				}
			}
		})
	}
}

func TestStopReasonFinal(t *testing.T) {
	final := map[string]bool{
		stopReasonFinished:   true,
		stopReasonFailed:     true,
		stopReasonClosed:     true,
		stopReasonWaiting:    false,
		stopReasonUsageLimit: false,
	}
	for reason, want := range final {
		if got := stopReasonFinal(reason); got != want {
			t.Errorf("stopReasonFinal(%q) = %v, want %v", reason, got, want)
		}
	}
}

// watching is the shape the send path arms: one inbound request on a session.
func watching(handle string, origin fleet.MachineId, request string, number int) stopWatch {
	return stopWatch{
		Handle: handle, Origin: origin, Request: request, Number: number,
		Runtime: "tmux", Instance: "run-1",
	}
}

func TestStopStore_ArmNoteSentDisarm(t *testing.T) {
	ss := newStopStore()
	ss.now = func() time.Time { return time.Unix(100, 0).UTC() }

	if _, ok := ss.get("bob", "alice-machine", "req-1"); ok {
		t.Fatal("a watch appeared before it was armed")
	}
	ss.arm(watching("bob", "alice-machine", "req-1", 4))
	if w, ok := ss.get("bob", "alice-machine", "req-1"); !ok || !w.Armed || w.Number != 4 {
		t.Fatalf("get after arm = %+v, %v", w, ok)
	}

	if added := ss.note("bob", "alice-machine", "req-1", stopReasonFinished, "scan-2", &storedStopAnswer{Text: "hi"}); !added {
		t.Fatal("a first reason must be added")
	}
	if w, _ := ss.get("bob", "alice-machine", "req-1"); len(w.Pending) != 1 || w.Pending[0] != stopReasonFinished || w.Scan != "scan-2" || w.Answer == nil {
		t.Fatalf("after note = %+v", w)
	}
	// At most once: the same reason is not added again.
	if added := ss.note("bob", "alice-machine", "req-1", stopReasonFinished, "scan-3", nil); added {
		t.Fatal("the same reason was added twice")
	}

	ss.sent("bob", "alice-machine", "req-1", stopReasonFinished)
	w, _ := ss.get("bob", "alice-machine", "req-1")
	if len(w.Pending) != 0 || len(w.Reasons) != 1 || w.Reasons[0] != stopReasonFinished {
		t.Fatalf("after sent = %+v", w)
	}
	// Confirmed reasons are never repeated.
	if added := ss.note("bob", "alice-machine", "req-1", stopReasonFinished, "scan-4", nil); added {
		t.Fatal("a confirmed reason was added again")
	}
	if !w.final() {
		t.Fatal("a sent finished must read as final")
	}

	if !ss.disarm("bob", "alice-machine", "req-1") {
		t.Fatal("disarm reported no watch")
	}
	if _, ok := ss.get("bob", "alice-machine", "req-1"); ok {
		t.Fatal("the watch survived disarm")
	}
	if ss.disarm("bob", "alice-machine", "req-1") {
		t.Fatal("disarm reported a watch twice")
	}
}

// A reason on a watch that was never armed records nothing: a refused send has
// nothing to be told about.
func TestStopStore_NoteOnUnarmedWatchDoesNothing(t *testing.T) {
	ss := newStopStore()
	ss.arm(stopWatch{Handle: "bob", Origin: "alice-machine", Request: "req-1", Number: 1})
	// Force the unarmed state the send path would leave on a refusal.
	w, _ := ss.get("bob", "alice-machine", "req-1")
	w.Armed = false
	ss.watches[stopKey("bob", "alice-machine", "req-1")] = &w

	if added := ss.note("bob", "alice-machine", "req-1", stopReasonFinished, "s", nil); added {
		t.Fatal("an unarmed watch recorded a reason")
	}
}

// "Waiting" keeps the request open: a waiting watch is not final.
func TestStopStore_WaitingIsNotFinal(t *testing.T) {
	ss := newStopStore()
	ss.arm(watching("bob", "alice-machine", "req-1", 1))
	ss.note("bob", "alice-machine", "req-1", stopReasonWaiting, "s", nil)
	ss.sent("bob", "alice-machine", "req-1", stopReasonWaiting)
	w, _ := ss.get("bob", "alice-machine", "req-1")
	if w.final() {
		t.Fatal("waiting must not close the request")
	}
}

// Pending relays are offered oldest watch first, even though the watches live in
// a map: a restart must not relay in map order.
func TestStopStore_PendingRelaysOldestFirst(t *testing.T) {
	ss := newStopStore()
	base := time.Unix(100, 0).UTC()
	clock := base
	ss.now = func() time.Time { return clock }
	for i, req := range []string{"req-old", "req-mid", "req-new"} {
		clock = base.Add(time.Duration(i) * time.Minute)
		ss.arm(watching("bob", "m", req, i+1))
		ss.note("bob", "m", req, stopReasonUsageLimit, "", nil)
	}
	got := ss.pendingRelays()
	if len(got) != 3 {
		t.Fatalf("pendingRelays = %d, want 3", len(got))
	}
	want := []string{"req-old", "req-mid", "req-new"}
	for i := range want {
		if got[i].Request != want[i] {
			t.Fatalf("pendingRelays order = %v, want %v", got, want)
		}
	}
}

// The stops document has a total size bound: when it is passed, the oldest
// answers are dropped first, and the newest survive.
func TestStopStore_AnswersDroppedOldestFirst(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ss := newStopStore()
	base := time.Unix(1000, 0).UTC()
	clock := base
	ss.now = func() time.Time { return clock }
	if err := ss.load(st); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 16<<10)
	const n = 90
	for i := 0; i < n; i++ {
		clock = base.Add(time.Duration(i) * time.Second)
		req := "req-" + strconv.Itoa(i)
		ss.arm(watching("bob", "m", req, i+1))
		ss.note("bob", "m", req, stopReasonFinished, "", &storedStopAnswer{Text: big, At: clock})
	}

	back := newStopStore()
	if err := back.load(st); err != nil {
		t.Fatal(err)
	}
	watches := back.armedNow() // oldest first
	if len(watches) != n {
		t.Fatalf("got %d watches after reload, want %d", len(watches), n)
	}
	if watches[len(watches)-1].Answer == nil {
		t.Fatal("the newest answer was dropped")
	}
	if watches[0].Answer != nil {
		t.Fatal("the oldest answer survived past the bound")
	}
	raw, err := json.MarshalIndent(back.docLocked(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > stopDocCap {
		t.Fatalf("document = %d bytes, over the %d cap", len(raw), stopDocCap)
	}
}

// A kept answer is dropped from the durable document but not from the live
// watch of this process.
func TestStopStore_TrimLeavesLiveWatch(t *testing.T) {
	ss := newStopStore()
	ss.now = func() time.Time { return time.Unix(5, 0).UTC() }
	ss.arm(watching("bob", "m", "req-1", 1))
	ss.note("bob", "m", "req-1", stopReasonFinished, "", &storedStopAnswer{Text: "kept"})
	doc := ss.docLocked()
	if len(doc.Watches) != 1 || doc.Watches[0].Answer == nil {
		t.Fatal("the answer is missing from the document under the cap")
	}
	w, _ := ss.get("bob", "m", "req-1")
	if w.Answer == nil {
		t.Fatal("the live watch lost its answer")
	}
}

// A saved-but-unconfirmed reason survives a restart and is offered again; a
// confirmed one is not.
func TestStopStore_SurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := newStopStore()
	a.now = func() time.Time { return time.Unix(200, 0).UTC() }
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	a.arm(watching("bob", "alice-machine", "req-1", 1))
	a.arm(watching("bob", "alice-machine", "req-2", 2))
	a.note("bob", "alice-machine", "req-1", stopReasonUsageLimit, "s1", nil) // stays open, unconfirmed
	a.note("bob", "alice-machine", "req-2", stopReasonFinished, "s2", nil)
	a.sent("bob", "alice-machine", "req-2", stopReasonFinished) // confirmed

	b := newStopStore()
	if err := b.load(st); err != nil {
		t.Fatal(err)
	}
	// Both watches came back armed.
	if got := b.armedNow(); len(got) != 2 {
		t.Fatalf("armedAfterRestart = %d watches, want 2", len(got))
	}
	// Only the unconfirmed reason is pending.
	pending := b.pendingRelays()
	if len(pending) != 1 || pending[0].Reason != stopReasonUsageLimit || pending[0].Request != "req-1" {
		t.Fatalf("pendingRelays = %+v", pending)
	}
	w2, _ := b.get("bob", "alice-machine", "req-2")
	if len(w2.Reasons) != 1 || w2.Reasons[0] != stopReasonFinished {
		t.Fatalf("the confirmed reason did not survive: %+v", w2)
	}
}
