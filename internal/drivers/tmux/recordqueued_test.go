package tmux

import (
	"fmt"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// A message a person sends while the agent is mid-turn is recorded by the runtime
// as a queue-operation enqueue (when it was sent), a queue-operation remove
// (absorbed_mid_turn) and one `queued_command` attachment line, written after the
// line of the tool result the agent was waiting on. No user line is written for it
// (muster #538). The shapes below were read off such a transcript; the words are
// made up for this file.

// queuedAttachment is the attachment line of an absorbed message. The line's own
// timestamp is when the message was SENT.
func queuedAttachment(t *testing.T, sentAt int, prompt string, attachment map[string]any) string {
	t.Helper()
	a := map[string]any{
		"type": "queued_command", "prompt": prompt, "commandMode": "prompt",
		"origin": map[string]any{"kind": "human"}, "humanTurn": true,
		"source_uuid": fmt.Sprintf("src-%d", sentAt), "delivery_id": fmt.Sprintf("dlv-%d", sentAt),
	}
	for k, v := range attachment {
		if v == nil {
			delete(a, k)
			continue
		}
		a[k] = v
	}
	return jsonLine(t, map[string]any{"type": "attachment", "timestamp": tsAt(sentAt), "attachment": a})
}

func queueOp(t *testing.T, i int, op, content string) string {
	t.Helper()
	m := map[string]any{"type": "queue-operation", "operation": op, "timestamp": tsAt(i), "content": content}
	if op == "remove" {
		m["reason"] = "absorbed_mid_turn"
	}
	return jsonLine(t, m)
}

// The oracle of the issue: the three lines of an absorbed message become one
// person entry, with the prompt as its text (relay prefix and all), sitting where
// the agent read it and timed there, between the entries around it.
func TestReadRecord_AnAbsorbedMessageIsAPersonEntryWhereTheAgentReadIt(t *testing.T) {
	const prompt = "[from: peer · host]\nplease also check the other file"
	p := writeTurnsRecord(t,
		user(t, 1, "start", nil),
		toolUse(t, 2, "t1", "Bash", map[string]any{"c": 1}),
		queueOp(t, 5, "enqueue", prompt),
		toolResult(t, 30, "t1", "r1", false),
		queueOp(t, 30, "remove", prompt),
		queuedAttachment(t, 5, prompt, nil),
		assistant(t, 31, textBlock("on it")),
	)
	page, err := readRecord(p, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"text:user:start", "tool:assistant:t1/completed", "text:user:" + prompt, "text:assistant:on it"}
	var got []string
	for _, m := range page.Messages {
		got = append(got, rec(m))
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("messages = %q, want %q", got, want)
	}
	absorbed := page.Messages[2]
	if absorbed.Role != fleet.RecordRoleUser || absorbed.Kind != fleet.RecordKindText || absorbed.Tool != nil {
		t.Errorf("the absorbed message is %+v", absorbed)
	}
	// Timed where it was read (the line before it), not when it was sent.
	if wantAt := mustUTC(tsAt(30)); !absorbed.At.Equal(wantAt) {
		t.Errorf("absorbed message at %v, want %v", absorbed.At, wantAt)
	}
}

// Nothing but a person's typed prompt comes in: every other queued command and
// every other attachment stays out, as before.
func TestReadRecord_OnlyAHumanQueuedPromptComesIn(t *testing.T) {
	const leak = "LEAK-MARKER"
	p := writeTurnsRecord(t,
		user(t, 1, "start", nil),
		queuedAttachment(t, 2, leak+" notification", map[string]any{
			"origin": map[string]any{"kind": "task-notification", "producer": "session-task"}, "commandMode": "task-notification", "humanTurn": nil}),
		queuedAttachment(t, 3, leak+" peer", map[string]any{
			"origin": map[string]any{"kind": "peer", "body": leak}, "humanTurn": nil}),
		queuedAttachment(t, 4, leak+" no origin", map[string]any{"origin": nil}),
		queuedAttachment(t, 5, leak+" odd origin", map[string]any{"origin": "human"}),
		queuedAttachment(t, 6, leak+" bash mode", map[string]any{"commandMode": "bash"}),
		queuedAttachment(t, 7, "<system-reminder>"+leak+"</system-reminder>", nil),
		queuedAttachment(t, 8, "   ", nil),
		queuedAttachment(t, 9, leak, map[string]any{"prompt": []any{leak}}),
		queuedAttachment(t, 10, leak+" other kind", map[string]any{"type": "hook_output"}),
		jsonLine(t, map[string]any{"type": "attachment", "timestamp": tsAt(11), "attachment": "not an object " + leak}),
		jsonLine(t, map[string]any{"type": "attachment", "timestamp": tsAt(12), "isMeta": true,
			"attachment": map[string]any{"type": "queued_command", "prompt": leak, "origin": map[string]any{"kind": "human"}}}),
		jsonLine(t, map[string]any{"type": "attachment", "timestamp": tsAt(13), "isSidechain": true,
			"attachment": map[string]any{"type": "queued_command", "prompt": leak, "origin": map[string]any{"kind": "human"}}}),
		queuedAttachment(t, 14, "the one that counts", nil),
	)
	page, err := readRecord(p, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(recordTexts(page), "|"), "user:start|user:the one that counts"; got != want {
		t.Fatalf("messages = %q, want %q", got, want)
	}
	if strings.Contains(string(mustJSON(t, page)), leak) {
		t.Errorf("the page leaks a marker of an excluded attachment: %s", mustJSON(t, page))
	}
}

// One entry per message, and no more: a message delivered while the agent was
// idle has only its user line, an absorbed one only its attachment, and the same
// words sent twice are two messages, not one.
func TestReadRecord_EachMessageIsOneEntryAndRepeatedTextIsNotMerged(t *testing.T) {
	p := writeTurnsRecord(t,
		user(t, 1, "same words", map[string]any{"promptSource": "queued"}),
		assistant(t, 2, textBlock("ok")),
		toolUse(t, 3, "t1", "Bash", map[string]any{}),
		toolResult(t, 20, "t1", "r", false),
		queuedAttachment(t, 4, "same words", nil),
		queuedAttachment(t, 5, "same words", nil),
		assistant(t, 21, textBlock("done")),
	)
	page, err := readRecord(p, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(recordTexts(page), "|")
	if want := "user:same words|assistant:ok|assistant:|user:same words|user:same words|assistant:done"; got != want {
		t.Fatalf("messages = %q, want %q", got, want)
	}
}

// absorbedRecord has absorbed messages sent long before the line they sit after,
// in a run of two, so its file order and the order of the lines' own times
// disagree. Every key below is the message text and its time.
func absorbedRecord(t *testing.T) string {
	return writeTurnsRecord(t,
		user(t, 1, "start", nil),
		toolUse(t, 2, "t1", "Bash", map[string]any{"c": 1}),
		queueOp(t, 3, "enqueue", "A"),
		toolResult(t, 30, "t1", "r1", false),
		queueOp(t, 30, "remove", "A"),
		queuedAttachment(t, 3, "A", nil),
		assistant(t, 31, textBlock("after A")),
		toolUse(t, 32, "t2", "Read", map[string]any{}),
		queueOp(t, 5, "enqueue", "B"),
		queueOp(t, 6, "enqueue", "C"),
		toolResult(t, 40, "t2", "r2", false),
		queueOp(t, 40, "remove", "B"),
		queueOp(t, 40, "remove", "C"),
		queuedAttachment(t, 5, "B", nil),
		queuedAttachment(t, 6, "C", nil),
		assistant(t, 41, textBlock("after B and C")),
		queuedAttachment(t, 7, "D", nil),
		assistant(t, 50, textBlock("end")),
	)
}

func atKeys(pages ...fleet.RecordPage) []string {
	var out []string
	for _, p := range pages {
		for _, m := range p.Messages {
			k := rec(m) + "#" + m.At.Format("04:05")
			if m.Tool != nil {
				k += "=" + m.Tool.Result
			}
			out = append(out, k)
		}
	}
	return out
}

// Pages read backward and pages read forward show the record exactly as one read
// does, whatever the page size and wherever the read's window begins (it can begin
// on an absorbed message's own line): nothing lost, nothing twice, and each
// message at the time of the line before it.
func TestReadRecord_AbsorbedMessagesKeepTheirPlaceAtAnyLimitAndWindow(t *testing.T) {
	p := absorbedRecord(t)
	now := mustUTC(tsAt(100))
	whole, err := readRecordAt(p, "", 100, now)
	if err != nil {
		t.Fatal(err)
	}
	want := atKeys(whole)
	wantMsgs := []string{"A#00:30", "B#00:40", "C#00:40", "D#00:41"}
	for _, w := range wantMsgs {
		text, at, _ := strings.Cut(w, "#")
		found := false
		for _, k := range want {
			if strings.HasPrefix(k, "text:user:"+text+"#"+at) {
				found = true
			}
		}
		if !found {
			t.Fatalf("message %s not at its time in\n %s", w, strings.Join(want, "\n "))
		}
	}
	// The whole record is in time order.
	for i := 1; i < len(whole.Messages); i++ {
		if whole.Messages[i].At.Before(whole.Messages[i-1].At) {
			t.Fatalf("entry %d is before entry %d: %s", i, i-1, strings.Join(want, "\n "))
		}
	}

	saved := turnsTailStart
	t.Cleanup(func() { turnsTailStart = saved })
	for _, window := range []int64{1, 60, 140, 260, 400, 777, saved} {
		turnsTailStart = window
		for limit := 1; limit <= len(want)+1; limit++ {
			pages := readBack(t, p, limit, now)
			var oldestFirst []fleet.RecordPage
			for i := len(pages) - 1; i >= 0; i-- {
				oldestFirst = append(oldestFirst, pages[i])
			}
			got := atKeys(oldestFirst...)
			if strings.Join(norm(got), "\n") != strings.Join(norm(want), "\n") {
				t.Fatalf("window %d limit %d: backward pages show\n %s\nthe whole record shows\n %s",
					window, limit, strings.Join(got, "\n "), strings.Join(want, "\n "))
			}
		}
	}

	turnsTailStart = saved
	for limit := 1; limit <= 6; limit++ {
		cur := recordCursor("conv-1", recPos{}, mustUTC(tsAt(0)).Add(recordWatermarkSlack), nil)
		var pages []fleet.RecordPage
		for n := 0; n < 200; n++ {
			pg, err := readRecordAt(p, cur, limit, now)
			if err != nil {
				t.Fatalf("limit %d: %v", limit, err)
			}
			pages = append(pages, pg)
			if len(pg.Messages) == 0 {
				break
			}
			cur = pg.Next
		}
		// A client replaces a held tool message by its id: a call read running on
		// one page and complete on a later one is one message.
		var got []string
		held := map[string]int{}
		for _, pg := range pages {
			for _, m := range pg.Messages {
				k := atKeys(fleet.RecordPage{Messages: []fleet.RecordMessage{m}})[0]
				if m.Tool != nil {
					if i, ok := held[m.Tool.ID]; ok {
						got[i] = k
						continue
					}
					held[m.Tool.ID] = len(got)
				}
				got = append(got, k)
			}
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("forward limit %d: pages show\n %s\nthe whole record shows\n %s", limit, strings.Join(got, "\n "), strings.Join(want, "\n "))
		}
	}
}

// A message absorbed before any line the scan could take a time from keeps the
// time it was sent, in a scan from the start and in one that begins after it.
func TestReadRecord_AnAbsorbedMessageWithNoLineBeforeItKeepsItsSendTime(t *testing.T) {
	p := writeTurnsRecord(t,
		queuedAttachment(t, 7, "first of all", nil),
		assistant(t, 8, textBlock("hello")),
	)
	page, err := readRecord(p, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 || !page.Messages[0].At.Equal(mustUTC(tsAt(7)).UTC()) {
		t.Fatalf("page = %+v", atKeys(page))
	}
}
