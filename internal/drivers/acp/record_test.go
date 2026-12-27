package acp

import (
	"bufio"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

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
