package tmux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
)

// muster #718 on conversations the real engine wrote (testdata/stops, recorded by
// stops_live_integration_test.go). T1 to T4 and W1 to W7 are the rows of the
// issue's plan.

func stopFixture(t *testing.T, name string) ([][]byte, []nextturn.StopRecord) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "stops", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stops []nextturn.StopRecord
	if said, err := os.ReadFile(filepath.Join("testdata", "stops", name+".stops.json")); err == nil && len(said) > 0 {
		if err := json.Unmarshal(said, &stops); err != nil {
			t.Fatal(err)
		}
	}
	return bytes.SplitAfter(bytes.TrimSpace(raw), []byte("\n")), stops
}

func rowTime(line []byte) time.Time {
	var row stopRow
	_ = json.Unmarshal(line, &row)
	return row.Timestamp
}

// stopLab is a transcript on disk and the hook's record beside it.
type stopLab struct {
	t     *testing.T
	path  string
	stops []nextturn.StopRecord
	scan  string
	busy  bool
	now   time.Time
}

func newStopLab(t *testing.T) *stopLab {
	return &stopLab{t: t, path: filepath.Join(t.TempDir(), "one.jsonl"), now: time.Now()}
}

func (l *stopLab) write(path string, lines ...[]byte) {
	l.t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		l.t.Fatal(err)
	}
	defer f.Close()
	for _, line := range lines {
		if _, err := f.Write(append(bytes.TrimSuffix(line, []byte("\n")), '\n')); err != nil {
			l.t.Fatal(err)
		}
	}
}

// poll is one pass, with the scan written and read again as the service does.
func (l *stopLab) poll(path string, number int, own ...int) driver.StopResult {
	l.t.Helper()
	r := stopReading{stopScan: &stopScan{}, watch: driver.StopWatch{Number: number, Own: append(own, number)}}
	if l.scan != "" {
		if err := json.Unmarshal([]byte(l.scan), r.stopScan); err != nil {
			l.t.Fatal(err)
		}
	}
	if err := r.follow(path, l.now, func() ([]nextturn.StopRecord, error) { return l.stops, nil }); err != nil {
		l.t.Fatal(err)
	}
	l.scan = r.String()
	return r.result(func() bool { return !l.busy })
}

func said(r driver.StopResult) string {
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

func TestStops_WhatTheEngineRecorded(t *testing.T) {
	none := func(why string) string { return "finished (" + why + ")" }
	rows := []struct {
		row, fixture string
		number       int
		own          []int
		want         string
	}{
		{"T1 refused for the limit", "limit", 1, nil, "usage_limit, limited"},
		{"T1, T4 resumed by a person", "limit-resumed", 1, nil, "finished, limited: resumed answer"},
		{"T1 resumed by another session's message", "limit-other", 1, nil, "finished, limited (" + driver.NoAnswerShared + ")"},
		{"the message that resumed another's turn", "limit-other", 2, nil, "finished: resumed answer"},
		{"T2, T3 a later turn that fails", "later-turn-fails", 2, nil, "failed (" + driver.NoAnswerFailed + ")"},
		{"T3 a good turn before it", "later-turn-fails", 1, nil, "finished: first answer"},

		{"W1 a batch from two others after the turn", "handover", 1, nil, "finished: the first answer"},
		{"W1 a batch from one other", "handover-one", 1, nil, "finished: the first answer"},
		{"W4 alone in a batch", "handover-one", 2, nil, "finished: to the batch"},
		{"W4 in a mixed batch", "handover", 2, nil, none(driver.NoAnswerShared)},
		{"W4 in a batch of one sender's", "handover", 2, []int{3}, "finished: to the batch"},
		{"W2 another hook's feedback", "other-hook", 1, nil, "finished: after the linter"},
		{"W3 another sender's message absorbed", "absorbed-other", 1, nil, none(driver.NoAnswerShared)},
		{"W3 a person's words absorbed", "absorbed-person", 1, nil, none(driver.NoAnswerShared)},
		{"W3 the same sender's absorbed", "absorbed-own", 1, []int{2}, "finished: the final answer"},
		{"W4 absorbed itself", "request-absorbed", 1, nil, none(driver.NoAnswerJoined)},
		{"W5 a new turn while a helper runs", "new-turn-helper-running", 1, nil, "running"},
		{"W5 the helper is done later", "new-turn-helper-done", 1, nil, none(driver.NoAnswerCutShort)},
		{"W5 a new turn with no helper", "two-senders", 1, nil, "finished: first answer"},
		{"the turn after it", "two-senders", 2, nil, "finished: second answer"},
		{"W6 a helper's report after the answer", "helpers-done", 1, nil, "finished: both are done"},

		{"helpers running", "helpers-running", 1, nil, "running"},
		{"one helper left", "helpers-one-left", 1, nil, "running"},
		{"a helper stopped by hand", "helper-stopped-by-hand", 1, nil, "running"},
		{"queued while the answer is written, first end", "queued-in-final-running", 2, nil, "waiting"},
		{"the one being answered meanwhile", "queued-in-final-running", 1, nil, "finished: the final answer"},
		{"queued while the answer is written, second end", "queued-in-final", 2, nil, "finished: the next answer"},
		{"two queued", "two-queued-in-final", 2, nil, none(driver.NoAnswerShared)},
		{"two queued by one sender", "two-queued-in-final", 3, []int{2}, "finished: the next answer"},
		{"interrupted before any output", "interrupted-early", 1, nil, "waiting"},
		{"and then something else", "interrupted-early-then-new", 1, nil, none(driver.NoAnswerShared)},
		{"interrupted", "interrupted", 1, nil, "running"},
		{"interrupted, then something else", "interrupted-then-new", 1, nil, none(driver.NoAnswerCutShort)},
		{"another number", "two-senders", 9, nil, "waiting"},
	}
	for _, row := range rows {
		t.Run(row.row, func(t *testing.T) {
			lines, stops := stopFixture(t, row.fixture)
			whole := newStopLab(t)
			whole.write(whole.path, lines...)
			whole.stops = stops
			if got := said(whole.poll(whole.path, row.number, row.own...)); got != row.want {
				t.Fatalf("in one pass: %s, want %s", got, row.want)
			}

			// A pass after every row, with the hook's records as they were by then and a
			// screen that says nothing, ends the same and says `finished` only once it is.
			step := newStopLab(t)
			step.busy = true
			var last driver.StopResult
			finished := ""
			for i, line := range lines {
				step.write(step.path, line)
				step.stops = nil
				for _, s := range stops {
					if i+1 == len(lines) || !s.At.After(rowTime(lines[i+1])) {
						step.stops = append(step.stops, s)
					}
				}
				last = step.poll(step.path, row.number, row.own...)
				if last.State == driver.StopFinished && finished == "" {
					finished = said(last)
				}
			}
			if got := said(last); got != row.want {
				t.Fatalf("row by row: %s, want %s", got, row.want)
			}
			if finished != "" && finished != row.want {
				t.Fatalf("first finished as %s, want %s", finished, row.want)
			}
		})
	}
}

// The screen, and another `Stop` hook that is still at work, may say the turn goes
// on. The row that closes a turn settles it.
func TestStops_TheTurnIsNotOverYet(t *testing.T) {
	lines, stops := stopFixture(t, "two-senders")
	l := newStopLab(t)
	l.write(l.path, lines[:2]...) // no closing row
	l.stops, l.busy = stops[:1], true
	if got := l.poll(l.path, 1); got.State != driver.StopRunning {
		t.Fatalf("a busy session: %s", said(got))
	}
	l.busy = false
	if got := said(l.poll(l.path, 1)); got != "finished: first answer" {
		t.Fatalf("at rest: %s", got)
	}
}

// Not known is not none: an engine that does not list its helpers never finishes a
// turn, and a turn that was handed messages has not ended.
func TestStops_WithoutTheListNothingFinishes(t *testing.T) {
	lines, stops := stopFixture(t, "two-senders")
	for i := range stops {
		stops[i].TasksKnown = false
	}
	l := newStopLab(t)
	l.write(l.path, lines...)
	l.stops = stops
	if got := l.poll(l.path, 2); got.State != driver.StopRunning {
		t.Fatalf("no list: %s", said(got))
	}
	lines, stops = stopFixture(t, "handover-one")
	l = newStopLab(t)
	l.write(l.path, lines[0], lines[1])
	l.stops = stops[:1]
	if got := l.poll(l.path, 1); !stops[0].Handover || got.State != driver.StopRunning {
		t.Fatalf("handed over: %s", said(got))
	}
}

// W7: the session is on another conversation.
func TestStops_TheConversationIsReplaced(t *testing.T) {
	old, stops := stopFixture(t, "cleared")
	next, _ := stopFixture(t, "cleared-2")
	l := newStopLab(t)
	other := filepath.Join(filepath.Dir(l.path), "two.jsonl")
	l.write(l.path, old...)
	if got := l.poll(l.path, 1); got.State != driver.StopWaiting {
		t.Fatalf("before: %s", said(got))
	}
	l.write(other, next...)
	l.stops = stops
	if got := l.poll(other, 1); got.State != driver.StopWaiting {
		t.Fatalf("one look is not believed: %s", said(got))
	}
	for range 2 {
		if got := said(l.poll(other, 1)); got != "failed ("+driver.NoAnswerReplaced+")" {
			t.Fatalf("after: %s", got)
		}
	}

	// The message was carried into the other one.
	lines, stops := stopFixture(t, "helpers-done")
	l = newStopLab(t)
	l.write(l.path, lines[:3]...)
	l.stops = stops
	other = filepath.Join(filepath.Dir(l.path), "two.jsonl")
	l.poll(l.path, 1)
	l.write(other, lines...)
	l.poll(other, 1)
	if got := said(l.poll(other, 1)); got != "finished: both are done" {
		t.Fatalf("carried over: %s", got)
	}

	// It had not been taken at all, and is in the other one.
	l = newStopLab(t)
	l.write(l.path, next...)
	l.stops = stops
	other = filepath.Join(filepath.Dir(l.path), "two.jsonl")
	l.poll(l.path, 1)
	l.poll(other, 1)
	if l.poll(other, 1).State != driver.StopWaiting {
		t.Fatal("a transcript not written yet")
	}
	other = filepath.Join(filepath.Dir(l.path), "three.jsonl")
	l.write(other, lines...)
	l.poll(other, 1)
	if got := said(l.poll(other, 1)); got != "finished: both are done" {
		t.Fatalf("written there: %s", got)
	}

	// The answer was whole before the session left; and it was cut off.
	for _, whole := range []bool{true, false} {
		lines, stops := stopFixture(t, "two-senders")
		l := newStopLab(t)
		other := filepath.Join(filepath.Dir(l.path), "two.jsonl")
		l.write(other, next...)
		if l.write(l.path, lines[:2]...); whole {
			l.write(l.path, lines[2])
			l.stops = stops[:1]
		}
		l.poll(l.path, 1)
		l.poll(other, 1)
		l.poll(other, 1)
		l.stops = stops // a turn of the other conversation ended
		want := "finished: first answer"
		if !whole {
			want = "finished (" + driver.NoAnswerCutShort + ")"
		}
		if got := said(l.poll(other, 1)); got != want {
			t.Fatalf("whole=%v: %s", whole, got)
		}
	}
}

func TestStops_ATranscriptWrittenAnewIsReadAgain(t *testing.T) {
	lines, stops := stopFixture(t, "two-senders")
	l := newStopLab(t)
	l.write(l.path, lines...)
	l.poll(l.path, 9)
	if err := os.Truncate(l.path, 0); err != nil {
		t.Fatal(err)
	}
	l.write(l.path, lines[:3]...)
	l.stops = stops
	if got := said(l.poll(l.path, 1)); got != "finished: first answer" {
		t.Fatalf("got %s", got)
	}
}

func line(t *testing.T, at time.Time, id string, row map[string]any) []byte {
	t.Helper()
	row["timestamp"], row["uuid"] = at.UTC().Format(time.RFC3339Nano), id
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func userLine(t *testing.T, at time.Time, id, text string) []byte {
	return line(t, at, id, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
}

func answerLine(t *testing.T, at time.Time, id, message, text string) []byte {
	return line(t, at, id, map[string]any{"type": "assistant", "message": map[string]any{"id": message, "model": "m",
		"content": []any{map[string]any{"type": "text", "text": text}}}})
}

// Rows this driver's fixtures do not hold: a row written twice (muster #851), a
// long message in the engine's wrapper, one answer in two rows, an answer over the
// cap, and slash commands.
func TestStops_OddRows(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sec := func(n int) time.Time { return at.Add(time.Duration(n) * time.Second) }
	ended := func(ns ...int) (out []nextturn.StopRecord) {
		for _, n := range ns {
			out = append(out, nextturn.StopRecord{At: sec(n), TasksKnown: true})
		}
		return out
	}
	ask := userLine(t, sec(1), "00000001", "[from #1: alice]\ndo this")
	first := answerLine(t, sec(2), "00000002", "m1", "one")
	for name, c := range map[string]struct {
		lines [][]byte
		stops []nextturn.StopRecord
		want  string
	}{
		"a row twice": {[][]byte{ask, first, ask, answerLine(t, sec(4), "00000004", "m2", "two")}, ended(5), "finished: two"},
		"a wrapper": {[][]byte{userLine(t, sec(1), "00000001", "\n<pasted_content id=\"7\">\n[from #1: alice]\nlong\n</pasted_content id=\"7\">"), first},
			ended(3), "finished: one"},
		"two rows of one answer": {[][]byte{ask, first, answerLine(t, sec(3), "00000003", "m1", "more")}, ended(4), "finished: one\n\nmore"},
		"a command that asks the model": {[][]byte{ask, first, userLine(t, sec(4), "00000004", "<command-name>/review</command-name>"),
			answerLine(t, sec(5), "00000005", "m2", "reviewed")}, ended(3, 6), "finished: one"},
		"a command of the engine's own": {[][]byte{ask, first, userLine(t, sec(4), "00000004", "<command-name>/model</command-name>"),
			userLine(t, sec(4), "00000005", "<local-command-stdout>set</local-command-stdout>"),
			answerLine(t, sec(5), "00000006", "m2", "a helper reported")}, ended(3, 6), "finished: a helper reported"},
		"no text": {[][]byte{ask, answerLine(t, sec(2), "00000002", "m1", "")}, ended(3), "finished (" + driver.NoAnswerNoText + ")"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newStopLab(t)
			l.write(l.path, c.lines...)
			l.stops = c.stops
			if got := said(l.poll(l.path, 1)); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
	l := newStopLab(t)
	l.write(l.path, ask, answerLine(t, sec(2), "00000002", "m1", strings.Repeat("é", driver.StopAnswerCap)))
	l.stops = ended(3)
	if got := l.poll(l.path, 1); got.Answer == nil || !got.Answer.Truncated || len(got.Answer.Text) > driver.StopAnswerCap {
		t.Fatalf("a long answer: %+v", got)
	}
}

// The driver's own calls, on a session it started: what cannot be told is said
// before the send, and a run that took over has none of the last one's helpers.
func TestStops_CheckAndPoll(t *testing.T) {
	ctx := context.Background()
	records := t.TempDir()
	r := newRetryEnv(t, WithNextTurnHook(testHookExe), WithRecordRoot(records))
	ref := fleet.SessionRef{ID: "gamma"}
	if _, cannot, err := r.d.StopCheck(ctx, fleet.SessionRef{ID: "beta"}); err != nil || cannot != noStopHook {
		t.Fatalf("a session of somebody else's: %q %v", cannot, err)
	}
	if _, _, err := r.d.StopCheck(ctx, fleet.SessionRef{ID: "nobody"}); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("no such session: %v", err)
	}
	if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	dir := hookDirOf(t, r.startArgs(0))
	if _, cannot, err := r.d.StopCheck(ctx, ref); cannot == "" && err == nil {
		t.Fatal("a session whose hooks never ran can say when a turn ends")
	}
	(nextturn.Spool{Dir: dir}).Hook(nextturn.HookInput{Event: "SessionStart"}, time.Now())
	if _, err := r.d.StopPoll(ctx, ref, instanceIn(t, dir)+"x", []driver.StopWatch{{Number: 1}}); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("another run: %v", err)
	}
	got, err := r.d.StopPoll(ctx, ref, instanceIn(t, dir), []driver.StopWatch{{Number: 1}, {Number: 2, Scan: "not json"}})
	if err != nil || len(got) != 2 || got[0].State != driver.StopUnknown || got[1].Number != 2 {
		t.Fatalf("no conversation yet: %+v %v", got, err)
	}

	bare := newRetryEnv(t)
	if _, cannot, err := bare.d.StopCheck(ctx, fleet.SessionRef{ID: "beta"}); err != nil || cannot != noStopHookSetting {
		t.Fatalf("no hooks here: %q %v", cannot, err)
	}
}

// A relaunch takes the helpers with it: the turn that left them running is done.
func TestStops_ARelaunchEndsTheHelpers(t *testing.T) {
	lines, stops := stopFixture(t, "helpers-running")
	l := newStopLab(t)
	l.write(l.path, lines...)
	l.stops = stops
	if got := l.poll(l.path, 1); got.State != driver.StopRunning {
		t.Fatalf("before: %s", said(got))
	}
	var scan stopScan
	_ = json.Unmarshal([]byte(l.scan), &scan)
	scan.Restarted = time.Now()
	l.scan, l.stops = scan.String(), nil
	if got := said(l.poll(l.path, 1)); got != "finished: helpers are running" {
		t.Fatalf("after: %s", got)
	}
}
