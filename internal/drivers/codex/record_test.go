package codex

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// The record, on every system: which frames are entries, and what each says.

func (j *aJournal) item(method, thread, turn, item string) {
	j.out(`{"method":%q,"params":{"threadId":%q,"turnId":%q,"item":%s}}`, method, thread, turn, item)
}

// done is an item that begins and ends at once.
func (j *aJournal) done(thread, turn, item string) {
	j.item("item/started", thread, turn, item)
	j.item("item/completed", thread, turn, item)
}

func (j *aJournal) records(from, to int) (out []keeper.Record) {
	for i := from; i < to; i++ {
		f := j.frames[i]
		out = append(out, keeper.Record{Kind: f.K, Seq: f.S, T: f.T, Head: f, Body: []byte(j.bodies[i])})
	}
	return out
}

func command(id, status string) string {
	return fmt.Sprintf(`{"type":"commandExecution","id":%q,"command":"make","cwd":"/w","status":%q,"aggregatedOutput":"built"}`, id, status)
}

// everything is a journal with each kind of entry, and with what is none.
func everything() *aJournal {
	j := probed()
	j.done(mainThread, "probe", `{"type":"userMessage","id":"p","clientId":null,"content":[{"type":"text","text":"probe text"}]}`)
	hello := messageID(1, "hello")
	j.start(2, hello, "hello")
	j.turn("turn/started", mainThread, "t1", "inProgress")
	j.done(mainThread, "t1", fmt.Sprintf(`{"type":"userMessage","id":"u","clientId":%q,"content":[{"type":"text","text":"hello"},{"type":"image","url":"data:SECRET"}]}`, hello))
	j.done(mainThread, "t1", `{"type":"reasoning","id":"r","summary":["first","then"],"content":["RAW"]}`)
	j.done(mainThread, "t1", `{"type":"reasoning","id":"r2","summary":[],"content":["RAW"]}`)
	j.done(mainThread, "t1", `{"type":"plan","id":"pl","text":"a plan"}`)
	j.item("item/started", mainThread, "t1", command("c1", "inProgress"))
	j.item("item/completed", mainThread, "t1", command("c1", "completed"))
	j.item("item/started", mainThread, "t1", command("c2", "inProgress")) // outlives its turn
	j.item("item/started", mainThread, "t1", `{"type":"fileChange","id":"f1","changes":[{"path":"/w/a","kind":{"type":"add"},"diff":"x"}],"status":"inProgress"}`)
	j.item("item/completed", mainThread, "t1", `{"type":"fileChange","id":"f1","changes":[{"path":"/w/a","kind":{"type":"add"},"diff":"x"}],"status":"declined"}`)
	j.done(mainThread, "t1", `{"type":"mcpToolCall","id":"m1","server":"notes","tool":"find","status":"completed","arguments":{"q":"x"},"result":{"content":[{"type":"text","text":"found"},{"type":"image","data":"SECRET"}]}}`)
	j.done(mainThread, "t1", `{"type":"mcpToolCall","id":"m2","server":"notes","tool":"find","status":"failed","arguments":null,"error":{"message":"no such note"}}`)
	j.done(mainThread, "t1", `{"type":"collabAgentToolCall","id":"a1","tool":"spawnAgent","status":"completed","senderThreadId":"x","receiverThreadIds":["sub"],"prompt":"look","agentsStates":{"sub":{"status":"completed","message":"SECRET"}}}`)
	j.done(mainThread, "t1", `{"type":"subAgentActivity","id":"a2","kind":"interacted","agentThreadId":"sub","agentPath":"/root/one"}`)
	j.done(otherThread, "sub", `{"type":"agentMessage","id":"theirs","text":"SECRET"}`)
	j.item("item/started", otherThread, "sub", command("theirs", "inProgress"))
	hook := `{"method":"hook/completed","params":{"threadId":%q,"turnId":"t1","run":{"id":"pre-tool-use:0:/a/b.toml:c9","eventName":%q,"status":%q,"entries":[{"kind":"feedback","text":"not here"}]}}}`
	j.out(hook, mainThread, "preToolUse", "blocked")
	j.out(hook, mainThread, "preToolUse", "completed")
	j.out(hook, mainThread, "postToolUse", "blocked")
	j.out(hook, otherThread, "preToolUse", "blocked")
	j.done(mainThread, "t1", `{"type":"contextCompaction","id":"k"}`)
	j.done(mainThread, "t1", `{"type":"webSearch","id":"w","query":"SECRET"}`)
	j.done(mainThread, "t1", `{"type":"hookPrompt","id":"h","fragments":[{"text":"SECRET"}]}`)
	j.item("item/started", mainThread, "t1", `{"type":"agentMessage","id":"g","text":""}`)
	j.item("item/completed", mainThread, "t1", `{"type":"agentMessage","id":"g","text":"all done"}`)
	j.item("item/started", mainThread, "t1", `{"type":"mcpToolCall","id":"m3","server":"notes","tool":"wait","status":"inProgress","arguments":{}}`)
	j.turn("turn/completed", mainThread, "t1", "interrupted")
	j.add(frameExit, "")
	j.add(frameStart, "")
	j.in(`{"id":1,"method":"turn/start","params":{"threadId":%q,"input":[{"type":"text","text":"GUARD-PROBE 2"}]}}`, mainThread)
	j.turn("turn/started", mainThread, "probe2", "inProgress")
	j.done(mainThread, "probe2", `{"type":"agentMessage","id":"g2","text":"SECRET"}`)
	j.out(`{"id":1,"result":{"turn":{"id":"probe2"}}}`)
	j.turn("turn/completed", mainThread, "probe2", "completed")
	j.turn("turn/started", mainThread, "t2", "inProgress")
	j.done(mainThread, "t2", `{"type":"agentMessage","id":"g3","text":"again"}`)
	return j
}

func said(m fleet.RecordMessage) string {
	if m.Tool == nil {
		return fmt.Sprintf("%s %s: %s", m.Role, m.Kind, m.Text)
	}
	return fmt.Sprintf("%s %s %s %s: %s", m.Tool.ID, m.Tool.Name, string(m.Tool.Input), m.Tool.Status, m.Tool.Result)
}

// texts are the picks as a page would say them.
func (j *aJournal) texts(t *testing.T, picks []pick) (out []string) {
	t.Helper()
	for _, p := range picks {
		var m taken
		_ = json.Unmarshal([]byte(j.bodies[p.frame-1]), &m)
		e, ok := entryOf(m.Method, m.Params)
		if !ok {
			t.Fatalf("frame %d is no entry", p.frame)
		}
		text := said(e.bounded())
		if p.over != 0 {
			text = fmt.Sprintf("%s over %d", e.msg.Tool.ID, p.over)
		}
		out = append(out, text)
	}
	return out
}

func TestView_WhatIsInTheRecord(t *testing.T) {
	j := everything()
	marks, _, _, err := olderMarks(mainThread, readerOf(j.records(0, len(j.frames))))
	if err != nil {
		t.Fatal(err)
	}
	const make = `{"command":"make","cwd":"/w"}`
	const patch = `{"changes":[{"path":"/w/a","kind":{"type":"add"},"diff":"x"}]}`
	want := []string{
		"user text: hello",
		"assistant reasoning: first\n\nthen",
		"assistant text: a plan",
		"c1 Bash " + make + " running: ",
		"c1 Bash " + make + " completed: built",
		"c2 Bash " + make + " running: ",
		"f1 apply_patch " + patch + " running: ",
		"f1 apply_patch " + patch + " error: The call was not approved, and it was not made.",
		`m1 mcp__notes__find {"q":"x"} running: `,
		`m1 mcp__notes__find {"q":"x"} completed: found`,
		"m2 mcp__notes__find  running: ",
		"m2 mcp__notes__find  error: no such note",
		`a1 spawnAgent {"agents":["sub"],"prompt":"look"} running: `,
		`a1 spawnAgent {"agents":["sub"],"prompt":"look"} completed: `,
		`a2 subAgentActivity {"activity":"interacted","agent":"sub","path":"/root/one"} running: `,
		`a2 subAgentActivity {"activity":"interacted","agent":"sub","path":"/root/one"} completed: `,
		"c9 unknown  error: not here",
		"assistant summary: " + compactedText,
		"assistant text: all done",
		"m3 mcp__notes__wait {} running: ",
		fmt.Sprint("m3 over ", markTurnOver),
		fmt.Sprint("c2 over ", markServerOver),
		"assistant text: again",
	}
	picks, last := nextPicks(marks, 0, 0, 1000)
	if got := j.texts(t, picks); !reflect.DeepEqual(got, want) {
		t.Errorf("the record is\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if last != marks[len(marks)-1] {
		t.Errorf("the walk ended at %+v", last)
	}

	// From the newest: each call once, where it began, and as it ended.
	var once []string
	for i, line := range want {
		id, _, _ := strings.Cut(line, " ")
		switch {
		case strings.HasSuffix(line, " running: "):
			for _, later := range want[i+1:] {
				if strings.HasPrefix(later, id+" ") {
					once = append(once, later)
					break
				}
			}
		case strings.Contains(line, " over "), strings.Contains(strings.Join(want[:i], "\n"), id+" ") && !strings.HasPrefix(line, "user") && !strings.HasPrefix(line, "assistant"):
		default:
			once = append(once, line)
		}
	}
	for limit := 1; limit <= len(once)+1; limit++ {
		var back []string
		for end, older := len(marks), true; older; {
			picks, older = newestPicks(marks, end, 0, limit)
			back = append(j.texts(t, picks), back...)
			_, end, _ = cursor{Seq: picks[0].mark.seq, N: picks[0].mark.n, At: picks[0].mark.at.UnixNano()}.find(marks, 0)
		}
		if !reflect.DeepEqual(back, once) {
			t.Fatalf("backwards by %d it is\n%s\nwant\n%s", limit, strings.Join(back, "\n"), strings.Join(once, "\n"))
		}
	}

	var turns []string
	for _, m := range marks {
		if m.kind == markAnswer {
			turns = append(turns, j.texts(t, []pick{{mark: m, frame: m.seq}})...)
		}
	}
	if !reflect.DeepEqual(turns, []string{"assistant text: all done", "assistant text: again"}) {
		t.Errorf("the turns are %q", turns)
	}
}

// A probe whose turn nothing names any more is still in no record.
func TestView_AProbeWithoutItsStart(t *testing.T) {
	j := &aJournal{}
	j.done(mainThread, "probe", `{"type":"userMessage","id":"p","clientId":null,"content":[{"type":"text","text":"GUARD-PROBE 1"}]}`)
	if marks, _, _, _ := olderMarks(mainThread, readerOf(j.records(0, 2))); marks != nil {
		t.Errorf("it is at %+v", marks)
	}
}

func readerOf(all []keeper.Record) func(func(keeper.Record) error) (uint64, error) {
	return func(each func(keeper.Record) error) (uint64, error) {
		for _, r := range all {
			if err := each(r); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}
}

// The marks are one fold: the service can stop after any frame and go on from the view it
// saved, and whoever reads then finds what one pass over all frames says.
func TestView_TheRecordIsOneFold(t *testing.T) {
	j := everything()
	whole, _, _, _ := olderMarks(mainThread, readerOf(j.records(0, len(j.frames))))
	if len(whole) < 20 {
		t.Fatalf("there are %d marks", len(whole))
	}
	for at := range len(j.frames) + 1 {
		v := &view{Run: "run", Thread: mainThread}
		for _, r := range j.records(0, at) {
			v.apply(r.Head, r.Body)
		}
		// The journal can have grown when it is read, by some frames or by all.
		for _, read := range []int{at, (at + len(j.frames)) / 2, len(j.frames)} {
			live, x := saved(t, v), &index{}
			for _, r := range j.records(at, len(j.frames)) {
				x.take(live.apply(r.Head, r.Body).marks)
			}
			older, through, _, _ := olderMarks(mainThread, readerOf(j.records(0, read)))
			x.fill(older, through)
			if !reflect.DeepEqual(x.marks, whole) {
				t.Fatalf("saved after frame %d and read to %d: %d marks, want %d\n%+v\n%+v", at, read, len(x.marks), len(whole), x.marks, whole)
			}
			// Another keeper run gives the frames again from the first.
			live.startRun("another")
			for _, r := range j.records(0, len(j.frames)) {
				x.take(live.apply(r.Head, r.Body).marks)
			}
			if !reflect.DeepEqual(x.marks, whole) {
				t.Fatalf("read again by another run: %d marks, want %d", len(x.marks), len(whole))
			}
		}
	}
}

func TestView_LongFieldsAreCut(t *testing.T) {
	long := strings.Repeat("é", fleet.MaxRecordFieldBytes) // twice too long, and the limit is inside a character at an odd one
	raw, _ := json.Marshal("a" + long)
	for name, item := range map[string]string{
		"a text":    fmt.Sprintf(`{"type":"agentMessage","id":"x","text":%s}`, raw),
		"an input":  fmt.Sprintf(`{"type":"mcpToolCall","id":"x","server":"s","tool":"t","status":"completed","arguments":{"a":%s}}`, raw),
		"an output": fmt.Sprintf(`{"type":"commandExecution","id":"x","command":"c","cwd":"/","status":"completed","aggregatedOutput":%s}`, raw),
	} {
		e, ok := entryOf("item/completed", json.RawMessage(`{"threadId":"t","turnId":"u","item":`+item+`}`))
		if !ok {
			t.Fatalf("%s is no entry", name)
		}
		m := e.bounded()
		text := m.Text
		if name == "an output" {
			text = m.Tool.Result
		} else if name == "an input" {
			if err := json.Unmarshal(m.Tool.Input, &text); err != nil {
				t.Errorf("%s is %v", name, err)
			}
		}
		if !m.Truncated || len(text) > fleet.MaxRecordFieldBytes || len(text) < fleet.MaxRecordFieldBytes-1 || strings.ContainsRune(text, '\uFFFD') {
			t.Errorf("%s is %d bytes, truncated %v", name, len(text), m.Truncated)
		}
	}
}
