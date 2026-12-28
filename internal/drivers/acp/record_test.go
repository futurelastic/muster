package acp

import (
	"bufio"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// The frames of three turns and a session/load as the measured release wrote
// them (opencode 1.19.6, against a model that was a stub): the plain answer, a
// shell call and a call the guard refused.
func measuredFrames(t *testing.T) (records []keeper.Record, sessionID string) {
	t.Helper()
	f, err := os.Open("testdata/opencode-1.19.6-frames.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var got struct {
			keeper.Frame
			Line json.RawMessage `json:"line"`
		}
		if err := json.Unmarshal(lines.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		records = append(records, keeper.Record{Kind: got.K, Seq: got.S, T: got.T, Head: got.Frame, Body: got.Line})
		var l line
		if json.Unmarshal(got.Line, &l) == nil && l.Params.SessionID != "" {
			sessionID = l.Params.SessionID
		}
	}
	return records, sessionID
}

func TestRecord_TheMeasuredFrames(t *testing.T) {
	records, sessionID := measuredFrames(t)
	marks, _, _, err := olderMarks(sessionID, func(each func(keeper.Record) error) (uint64, error) {
		for _, r := range records {
			if err := each(r); err != nil {
				return 0, err
			}
		}
		return 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	picks, older := newestPicks(marks, len(marks), 0, 100)
	if older {
		t.Error("there is nothing before the first entry")
	}
	var all []*building
	for _, p := range picks {
		all = append(all, &building{mark: p})
	}
	for _, r := range records {
		feed(all, sessionID, r)
	}
	var got []string
	for _, b := range all {
		m := b.done().msg
		out := string(m.Role) + " " + string(m.Kind) + " " + m.Text
		if m.Tool != nil {
			var input struct {
				Command string `json:"command"`
			}
			if err := json.Unmarshal(m.Tool.Input, &input); err != nil {
				t.Errorf("the input of %s is %s", m.Tool.ID, m.Tool.Input)
			}
			out = strings.Join([]string{string(m.Role), string(m.Kind), m.Tool.Name, m.Tool.Status, input.Command, m.Tool.Result}, " | ")
		}
		got = append(got, out)
	}
	answer := []string{"assistant reasoning thinking hard.", "assistant text Hello there, friend."}
	want := slices.Concat(
		[]string{"user text plain message"}, answer,
		[]string{"user text RUN", "assistant text Before the call. ", "assistant | tool | bash | completed | echo out; exit 0 | out\n"}, answer,
		[]string{"user text DENY", "assistant text Before the call. ",
			"assistant | tool | bash | error | echo DENYME | refused by the guard: DENYME is not allowed"}, answer)
	// What the load sent again is in the frames and not in the record.
	if !slices.Equal(got, want) {
		t.Errorf("the record is\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A drop that is heard while the index is being made takes nothing that came
// meanwhile: the turn it belongs to began before it.
func TestRecord_ADropWhileTheIndexIsMade(t *testing.T) {
	at := func(seq uint64, kind markKind) mark {
		return mark{place: place{seq, 0}, kind: kind, from: seq, to: seq}
	}
	x := &index{}
	x.take([]mark{at(9, markText)})
	x.drop(2)
	x.fill([]mark{at(1, markPrompt), at(4, markPrompt)}, 8)
	var got []uint64
	for _, m := range x.marks {
		got = append(got, m.seq)
	}
	if !slices.Equal(got, []uint64{4, 9}) {
		t.Errorf("the index holds %v", got)
	}
}

// pageOf is the record of a journal of some lines, after a message of the
// caller's: its marks, and the entries of its newest page.
type pageOf struct {
	marks  []mark
	newest []fleet.RecordMessage
	build  func([]mark) []fleet.RecordMessage
}

func recordOf(t *testing.T, lines ...string) pageOf {
	t.Helper()
	var records []keeper.Record
	add := func(kind, body string) {
		f := keeper.Frame{K: kind, S: uint64(len(records) + 1), T: "2026-01-02T03:04:05Z"}
		records = append(records, keeper.Record{Kind: f.K, Seq: f.S, T: f.T, Head: f, Body: []byte(body)})
	}
	add(frameIn, prompt)
	for _, l := range lines {
		add(frameOut, l)
	}
	marks, _, _, err := olderMarks("s1", func(each func(keeper.Record) error) (uint64, error) {
		for _, r := range records {
			if err := each(r); err != nil {
				return 0, err
			}
		}
		return 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	out := pageOf{marks: marks, build: func(picks []mark) (entries []fleet.RecordMessage) {
		var all []*building
		for _, p := range picks {
			all = append(all, &building{mark: p})
		}
		for _, r := range records {
			feed(all, "s1", r)
		}
		for _, b := range all {
			entries = append(entries, b.done().msg)
		}
		return entries
	}}
	picks, _ := newestPicks(marks, len(marks), 0, 100)
	out.newest = out.build(picks)
	return out
}

// A call made an entry again by a request is listed once by a page, and is given
// again, with what the request said, to a caller that holds the entry from before.
func TestRecord_ACallMadeAnEntryAgain(t *testing.T) {
	lines := []string{
		toldOf("s1", "tool_call", `"toolCallId":"c1","title":"bash","status":"in_progress","rawInput":{"cwd":"/w"}`),
		asks(0, `{"toolCallId":"c1","rawInput":{"command":"ls"}}`, offered),
	}
	read := recordOf(t, lines...)
	// The message, the call, and the call again at the request.
	if len(read.marks) != 3 || len(read.newest) != 2 {
		t.Fatalf("there are %d marks and the newest page has %d entries", len(read.marks), len(read.newest))
	}
	since, last := nextPicks(read.marks, 2, 0, 100)
	if len(since) != 1 || last.seq != 3 {
		t.Fatalf("a poll from before the request is given %+v", since)
	}
	got := read.build(since)[0].Tool
	if got == nil || got.ID != "c1" || got.Status != fleet.RecordToolRunning || string(got.Input) != `{"command":"ls","cwd":"/w"}` {
		t.Errorf("and reads %+v", got)
	}
}

// A request for permission says of its call what no notice has said yet, and
// only a part of it: the call's entry holds both, as the question does. A call
// nobody asked about holds what its newest notice said.
func TestRecord_TheInputOfACallThatWaitsForPermission(t *testing.T) {
	announced := func(status, input string) string {
		return toldOf("s1", "tool_call", `"toolCallId":"c1","title":"bash","kind":"execute","status":"`+status+`","rawInput":`+input)
	}
	told := func(status, input string) string {
		return toldOf("s1", "tool_call_update", `"toolCallId":"c1","status":"`+status+`","rawInput":`+input)
	}
	request := asks(0, `{"toolCallId":"c1","title":"ls","status":"pending","rawInput":{"command":"ls"}}`, offered)
	const cwd, whole = `{"cwd":"/w"}`, `{"command":"ls","description":"d","cwd":"/w"}`
	const joinedTwo, joinedThree = `{"command":"ls","cwd":"/w"}`, `{"command":"ls","cwd":"/w","description":"d"}`

	for name, c := range map[string]struct {
		lines  []string
		status string
		input  string
	}{
		"the request makes it an entry": {
			[]string{announced("pending", cwd), request}, fleet.RecordToolRunning, joinedTwo},
		"a request for a call that is an entry already": {
			[]string{announced("in_progress", cwd), request}, fleet.RecordToolRunning, joinedTwo},
		"a notice between the entry and the request": {
			[]string{announced("in_progress", cwd), told("in_progress", `{"description":"d"}`), request}, fleet.RecordToolRunning, joinedThree},
		"the turn is cut with no further notice": {
			[]string{announced("pending", cwd), request, answer("cancelled")}, fleet.RecordToolError, joinedTwo},
		"cut, for a call that was an entry already": {
			[]string{announced("in_progress", cwd), request, answer("cancelled")}, fleet.RecordToolError, joinedTwo},
		"a later notice repeats only a part": {
			[]string{announced("pending", cwd), request, told("completed", `{"description":"d","cwd":"/w"}`)}, fleet.RecordToolCompleted, joinedThree},
		// The stated limit: what only a notice after the request says is not in the
		// waiting entry, and is in the entry of the result.
		"a notice after the request, while it waits": {
			[]string{announced("pending", cwd), request, told("in_progress", whole)}, fleet.RecordToolRunning, joinedTwo},
		"the same, once it is over": {
			[]string{announced("pending", cwd), request, told("in_progress", whole), told("completed", `null`)}, fleet.RecordToolCompleted, whole},
		"a request that names the call only": {
			[]string{announced("pending", whole), asks(0, `{"toolCallId":"c1"}`, offered)}, fleet.RecordToolRunning, whole},
		"a request that names the call only, after two partial notices": {
			[]string{announced("pending", cwd), told("in_progress", `{"command":"ls"}`), asks(0, `{"toolCallId":"c1"}`, offered)},
			fleet.RecordToolRunning, joinedTwo},
		"nobody asked": {
			[]string{announced("pending", cwd), told("in_progress", `{"command":"ls"}`)}, fleet.RecordToolRunning, `{"command":"ls"}`},
		"a request of another session": {
			[]string{announced("in_progress", cwd), strings.Replace(request, `"sessionId":"s1"`, `"sessionId":"s2"`, 1)}, fleet.RecordToolRunning, cwd},
	} {
		t.Run(name, func(t *testing.T) {
			entries := recordOf(t, c.lines...).newest
			var calls []*fleet.RecordTool
			for _, e := range entries {
				if e.Tool != nil {
					calls = append(calls, e.Tool)
				}
			}
			if len(calls) != 1 {
				t.Fatalf("the call is there %d times: %+v", len(calls), entries)
			}
			if got := calls[0]; got.Status != c.status || string(got.Input) != c.input {
				t.Errorf("the entry is %s %s, want %s %s", got.Status, got.Input, c.status, c.input)
			}
		})
	}
}
