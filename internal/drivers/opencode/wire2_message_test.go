package opencode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// ---- the request side ---------------------------------------------------------

// A message list is asked of 2.x one page at a time: the caller's `limit` becomes
// the size of one page (capped at 2.x's own cap, 200), and a read for the whole
// record asks for a full page and follows the cursor for the rest
// (wire2MessagePages). The 1.x tail itself is applied in the translator, after the
// pages are merged (muster #699, docs/adr/575).
func TestWire2Request_MessageListPagesFromTheTail(t *testing.T) {
	got, _, err := wire2Request("GET", "/session/ses_1/message?limit=8", nil)
	if err != nil {
		t.Fatalf("wire2Request: %v", err)
	}
	if got != "/api/session/ses_1/message?limit=8" {
		t.Errorf("path = %q, want /api/session/ses_1/message?limit=8", got)
	}
	// No limit asked for is a full page; the rest of the list is followed.
	got, _, err = wire2Request("GET", "/session/ses_1/message", nil)
	if err != nil {
		t.Fatalf("wire2Request: %v", err)
	}
	if got != "/api/session/ses_1/message?limit=200" {
		t.Errorf("path = %q, want a full page, /api/session/ses_1/message?limit=200", got)
	}
	// A window above 2.x's own cap is asked for as full pages, never refused.
	got, _, err = wire2Request("GET", "/session/ses_1/message?limit=1000", nil)
	if err != nil {
		t.Fatalf("wire2Request: %v", err)
	}
	if got != "/api/session/ses_1/message?limit=200" {
		t.Errorf("path = %q, want the cap, /api/session/ses_1/message?limit=200", got)
	}
}

// One message under the list moves under /api with its message id kept.
func TestWire2Request_MessageRoute(t *testing.T) {
	got, _, err := wire2Request("GET", "/session/ses_1/message/msg_2", nil)
	if err != nil {
		t.Fatalf("wire2Request: %v", err)
	}
	if got != "/api/session/ses_1/message/msg_2" {
		t.Errorf("path = %q, want /api/session/ses_1/message/msg_2", got)
	}
}

// ---- the answer side, over synthetic lists ------------------------------------

// wire2RawList translates a 2.x list body (the `data` array) for a message route
// and returns each translated message as it will be decoded — raw, so a test can
// read fields the driver's own structs (wirePart) do not carry.
func wire2RawList(t *testing.T, path string, data []any) []json.RawMessage {
	t.Helper()
	raw := []byte(mustJSON(t, map[string]any{"cursor": "c1", "data": data}))
	out, err := wire2Response("GET", path, raw)
	if err != nil {
		t.Fatalf("wire2Response: %v", err)
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(out, &arr); err != nil {
		t.Fatalf("decode the translated list: %v (out=%s)", err, out)
	}
	return arr
}

// wire2List is wire2RawList decoded into the driver's own message type.
func wire2List(t *testing.T, path string, data []any) []wireMessage {
	t.Helper()
	arr := wire2RawList(t, path, data)
	msgs := make([]wireMessage, len(arr))
	for i, r := range arr {
		if err := json.Unmarshal(r, &msgs[i]); err != nil {
			t.Fatalf("decode message %d: %v", i, err)
		}
	}
	return msgs
}

// wire2Parts is one translated message's parts as raw maps, the way the record's
// allow-list decodes them (wireRecordPart reads text, callID, tool, state).
func wire2Parts(t *testing.T, raw json.RawMessage) []map[string]any {
	t.Helper()
	var env struct {
		Parts []map[string]any `json:"parts"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode parts: %v", err)
	}
	return env.Parts
}

func wire2Idle(outcome string) map[string]any {
	return map[string]any{"type": "idle", "id": "msg_idle", "outcome": outcome, "time": map[string]any{"created": 9}}
}

func wire2User(id, text string) map[string]any {
	return map[string]any{"type": "user", "id": id, "text": text, "time": map[string]any{"created": 1}}
}

func wire2Assistant(id string, content []any) map[string]any {
	return map[string]any{
		"type": "assistant", "id": id, "agent": "build", "cost": 0.5,
		"model":   map[string]any{"id": "m", "providerID": "stub"},
		"tokens":  map[string]any{"input": 10, "output": 5, "reasoning": 0, "cache": map[string]any{"read": 1, "write": 2}},
		"time":    map[string]any{"created": 2, "completed": 8},
		"content": content,
	}
}

// The `idle` marker a 2.x turn ends with has no 1.x counterpart and is dropped, and
// the newest-first list is reversed to the 1.x oldest-first record (wire2_message.go).
func TestWire2MessageList_DropsIdleAndReverses(t *testing.T) {
	msgs := wire2List(t, "/session/ses_1/message", []any{
		wire2Idle("succeeded"),
		wire2Assistant("msg_a", []any{map[string]any{"type": "text", "text": "hi"}}),
		wire2User("msg_u", "hello"),
	})
	if len(msgs) != 2 {
		t.Fatalf("the idle marker was not dropped: %d messages", len(msgs))
	}
	if msgs[0].Info.Role != "user" || msgs[1].Info.Role != "assistant" {
		t.Fatalf("the list was not reversed to oldest-first: %q then %q", msgs[0].Info.Role, msgs[1].Info.Role)
	}
	if msgs[0].Info.ID != "msg_u" || msgs[1].Info.ID != "msg_a" {
		t.Errorf("ids = %q, %q", msgs[0].Info.ID, msgs[1].Info.ID)
	}
}

// The caller's tail is applied by the translator, after the reversal, so a
// `?limit=1` read is the newest message — the one state.go's turnVerdict and
// resume.go's interruptedTurn read.
func TestWire2MessageList_TailKeepsTheNewest(t *testing.T) {
	list := []any{
		wire2Idle("succeeded"),
		wire2Assistant("msg_a", []any{map[string]any{"type": "text", "text": "hi"}}),
		wire2User("msg_u", "hello"),
	}
	msgs := wire2List(t, "/session/ses_1/message?limit=1", list)
	if len(msgs) != 1 {
		t.Fatalf("limit=1 gave %d messages", len(msgs))
	}
	if msgs[0].Info.ID != "msg_a" || msgs[0].Info.Role != "assistant" {
		t.Errorf("the tail is %q/%q, want the newest assistant msg_a", msgs[0].Info.Role, msgs[0].Info.ID)
	}
}

// No limit is the whole translated record.
func TestWire2MessageList_NoLimitIsWhole(t *testing.T) {
	list := []any{
		wire2Idle("succeeded"),
		wire2Assistant("msg_a", []any{map[string]any{"type": "text", "text": "hi"}}),
		wire2User("msg_u", "hello"),
	}
	if msgs := wire2List(t, "/session/ses_1/message", list); len(msgs) != 2 {
		t.Fatalf("a no-limit read gave %d messages, want the whole list", len(msgs))
	}
}

// A long history is read whole: the request asks for a full page (2.x refuses
// more), the cursor is followed for the rest, and the reply keeps every non-idle
// message rather than one page. This is the seam-level half of
// TestV2Wire_LongHistoryIsReadWhole (muster #699).
func TestWire2Message_LongHistoryIsReadWhole(t *testing.T) {
	const n = turnsWindowStart + 5 // longer than the window the readers start with
	list := make([]any, 0, n+1)
	list = append(list, wire2Idle("succeeded"))
	for i := n; i > 0; i-- { // newest-first: msg_uN is the newest
		list = append(list, wire2User("msg_u"+strconv.Itoa(i), "line "+strconv.Itoa(i)))
	}
	// The request carries a full page; the rest of the list is followed by cursor
	// (wire2MessagePages), so the tail is reached rather than hidden by one page.
	if got, _, _ := wire2Request("GET", "/session/ses_1/message", nil); !strings.Contains(got, "limit=200") {
		t.Errorf("the whole-list read did not ask for a page size: %q", got)
	}
	msgs := wire2List(t, "/session/ses_1/message", list)
	if len(msgs) != n {
		t.Fatalf("a long history gave %d messages, want the whole %d", len(msgs), n)
	}
	// len(raw) >= the window is what tells the readers this is the whole record.
	if len(msgs) < turnsWindowStart {
		t.Fatalf("the translated list is shorter than the window: %d", len(msgs))
	}
	if want := "msg_u" + strconv.Itoa(n); msgs[len(msgs)-1].Info.ID != want {
		t.Errorf("the newest message is %q, want %q", msgs[len(msgs)-1].Info.ID, want)
	}
}

// An assistant message's info and parts: the model and its provider under the
// names the readers use, the message's own time, and text, reasoning and tool parts.
func TestWire2Message_AssistantInfoAndParts(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		wire2Assistant("msg_a", []any{
			map[string]any{"type": "text", "text": "the answer"},
			map[string]any{"type": "reasoning", "text": "weighing it up"},
			map[string]any{"type": "tool", "id": "call_1", "name": "shell",
				"state": map[string]any{
					"status":  "completed",
					"input":   map[string]any{"command": "echo hi"},
					"content": []any{map[string]any{"type": "text", "text": "hi\n"}},
				},
				"time": map[string]any{"created": 3, "completed": 4},
			},
		}),
	})
	if len(raws) != 1 {
		t.Fatalf("messages = %d", len(raws))
	}
	var env struct {
		Info wireMessageInfo `json:"info"`
	}
	if err := json.Unmarshal(raws[0], &env); err != nil {
		t.Fatalf("decode info: %v", err)
	}
	info := env.Info
	if info.Role != "assistant" || info.ModelID != "m" || info.ProviderID != "stub" || info.Agent != "build" {
		t.Errorf("info = %+v", info)
	}
	if info.Time.Created != 2 || info.Time.Completed != 8 {
		t.Errorf("time = %+v", info.Time)
	}
	if info.Tokens == nil || info.Tokens.Input != 10 || info.Tokens.Output != 5 {
		t.Errorf("tokens = %+v", info.Tokens)
	}
	parts := wire2Parts(t, raws[0])
	if len(parts) != 3 {
		t.Fatalf("parts = %d, want text, reasoning and tool", len(parts))
	}
	if parts[0]["type"] != "text" || parts[0]["text"] != "the answer" {
		t.Errorf("text part = %v", parts[0])
	}
	if parts[1]["type"] != "reasoning" || parts[1]["text"] != "weighing it up" {
		t.Errorf("reasoning part = %v", parts[1])
	}
	tool := parts[2]
	// 2.x calls a shell call `shell`; the 1.x record calls it `bash`.
	if tool["type"] != "tool" || tool["callID"] != "call_1" || tool["tool"] != "bash" {
		t.Errorf("tool part = %v", tool)
	}
	st := tool["state"].(map[string]any)
	if st["status"] != "completed" || st["output"] != "hi\n" {
		t.Errorf("tool state = %v", st)
	}
	tm := st["time"].(map[string]any)
	if tm["start"] != float64(3) || tm["end"] != float64(4) {
		t.Errorf("tool time = %v", tm)
	}
}

// muster #1015: 2.x records how the model ended the reply as `finish`, and the
// 1.x turn reader must get it through the translation so a cut at the output
// limit reads as cut on 2.x too.
func TestWire2Message_FinishIsCarriedThrough(t *testing.T) {
	for _, finish := range []string{"length", "stop", "tool-calls", "future-finish"} {
		raw := wire2Assistant("msg_a", []any{map[string]any{"type": "text", "text": "answer"}})
		raw["finish"] = finish
		msgs := wire2List(t, "/session/ses_1/message", []any{raw})
		if len(msgs) != 1 {
			t.Fatalf("finish %q: messages = %d, want 1", finish, len(msgs))
		}
		if got := msgs[0].Info.Finish; got != finish {
			t.Errorf("finish %q translated to %q, want it carried unchanged", finish, got)
		}
	}
	missing := wire2Assistant("msg_b", []any{})
	msgs := wire2List(t, "/session/ses_1/message", []any{missing})
	if len(msgs) != 1 || msgs[0].Info.Finish != "" {
		t.Errorf("a message with no finish read as %+v, want empty", msgs)
	}
}

// muster #710: 2.x records the variant a turn ran with under the model
// (`model.variant`), where 1.x puts it at the top level. The driver maps it to
// the message's `variant` — the only record an effort pin can resolve from on
// 2.x — and a model that names none leaves it empty, which reads as "no
// evidence", not "no effort".
func TestWire2Message_ModelVariantBecomesTheMessageVariant(t *testing.T) {
	withVariant := wire2Assistant("msg_a", []any{map[string]any{"type": "text", "text": "hi"}})
	withVariant["model"] = map[string]any{"id": "m", "providerID": "stub", "variant": "high"}
	msgs := wire2List(t, "/session/ses_1/message", []any{
		withVariant,
		wire2Assistant("msg_b", []any{map[string]any{"type": "text", "text": "hi"}}),
	})
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2", len(msgs))
	}
	byID := map[string]string{}
	for _, m := range msgs {
		byID[m.Info.ID] = m.Info.Variant
	}
	if byID["msg_a"] != "high" {
		t.Errorf("the message whose model names variant \"high\" read as %q, want \"high\"", byID["msg_a"])
	}
	if byID["msg_b"] != "" {
		t.Errorf("a message whose model names no variant read as %q, want \"\"", byID["msg_b"])
	}
}

// A user message's text is its one part.
func TestWire2Message_UserTextIsOnePart(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", []any{wire2User("msg_u", "hello there")})
	if len(raws) != 1 {
		t.Fatalf("messages = %d", len(raws))
	}
	parts := wire2Parts(t, raws[0])
	if len(parts) != 1 || parts[0]["type"] != "text" || parts[0]["text"] != "hello there" {
		t.Errorf("parts = %v", parts)
	}
}

// A 2.x error becomes the 1.x `{name, data:{message}}` the readers decode, and the
// assistant message that carries it is the newest non-idle message.
func TestWire2Message_ErrorMapsToNameAndMessage(t *testing.T) {
	failed := wire2Assistant("msg_a", []any{})
	failed["error"] = map[string]any{"message": "stub provider refused", "status": 400, "type": "provider.invalid-request"}
	msgs := wire2List(t, "/session/ses_1/message?limit=1", []any{wire2Idle("failed"), failed, wire2User("msg_u", "go")})
	if len(msgs) != 1 {
		t.Fatalf("limit=1 gave %d messages", len(msgs))
	}
	if msgs[0].Info.Role != "assistant" || msgs[0].Info.Error == nil {
		t.Fatalf("the newest message is not the failed assistant: %+v", msgs[0].Info)
	}
	if msgs[0].Info.Error.Name != "provider.invalid-request" || msgs[0].Info.Error.Data.Message != "stub provider refused" {
		t.Errorf("error = %+v", msgs[0].Info.Error)
	}
}

// A content item of a type this translator does not know contributes nothing —
// never a guessed part.
func TestWire2Message_UnknownContentIsLeftOut(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		wire2Assistant("msg_a", []any{
			map[string]any{"type": "step-finish", "cost": 1},
			map[string]any{"type": "text", "text": "kept"},
		}),
	})
	parts := wire2Parts(t, raws[0])
	if len(parts) != 1 || parts[0]["text"] != "kept" {
		t.Errorf("parts = %v, want only the text", parts)
	}
}

// The single-message route answers one message, and an `idle` marker — no 1.x
// counterpart — as JSON `null`.
func TestWire2Message_SingleRouteDropsIdleToNull(t *testing.T) {
	one := wire2Assistant("msg_a", []any{map[string]any{"type": "text", "text": "hi"}})
	raw := []byte(mustJSON(t, map[string]any{"data": one}))
	out, err := wire2Response("GET", "/session/ses_1/message/msg_a", raw)
	if err != nil {
		t.Fatalf("wire2Response: %v", err)
	}
	var m wireMessage
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("decode: %v (out=%s)", err, out)
	}
	if m.Info.ID != "msg_a" || m.Info.Role != "assistant" {
		t.Errorf("message = %+v", m.Info)
	}

	idle := []byte(mustJSON(t, map[string]any{"data": wire2Idle("succeeded")}))
	out, err = wire2Response("GET", "/session/ses_1/message/msg_idle", idle)
	if err != nil {
		t.Fatalf("wire2Response: %v", err)
	}
	if strings.TrimSpace(string(out)) != "null" {
		t.Errorf("an idle message translated to %s, want null", out)
	}
}

// ---- files --------------------------------------------------------------------

// A file a person attached is a 2.x user message's `files`: the bytes under `data`
// with no scheme. The translator makes the 1.x `file` part the record and the media
// read know, after the text, with an inline data URL (muster #699).
func TestWire2Message_UserFilesBecomeFileParts(t *testing.T) {
	_, url := pngData()
	data := strings.TrimPrefix(url, "data:image/png;base64,")
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		wire2Assistant("msg_a", []any{map[string]any{"type": "text", "text": "got it"}}),
		map[string]any{"type": "user", "id": "msg_u", "text": "look at this", "time": map[string]any{"created": 1},
			"files": []any{map[string]any{"data": data, "mime": "image/png",
				"source": map[string]any{"type": "inline"}, "name": "x.png"}}},
	})
	parts := wire2Parts(t, raws[0]) // the user, after the reversal
	if len(parts) != 2 || parts[0]["type"] != "text" || parts[1]["type"] != "file" {
		t.Fatalf("user parts = %v, want the text then the file", parts)
	}
	if parts[1]["mime"] != "image/png" || parts[1]["url"] != url {
		t.Errorf("the file part = %v, want mime image/png and the inline data URL", parts[1])
	}

	// A file with no inline bytes cannot be served and is left out, not guessed.
	raws = wire2RawList(t, "/session/ses_1/message", []any{
		map[string]any{"type": "user", "id": "msg_u", "text": "a link", "time": map[string]any{"created": 1},
			"files": []any{map[string]any{"mime": "image/png", "name": "x.png"}}},
	})
	if parts := wire2Parts(t, raws[0]); len(parts) != 1 || parts[0]["type"] != "text" {
		t.Errorf("a file without bytes became %v, want only the text", parts)
	}
}

// A file a call returned is among its 2.x `state.content` with the bytes in a data
// `uri`. The translator makes the 1.x `state.attachments` the record and the media
// read know (muster #699).
func TestWire2Message_ToolFilesBecomeAttachments(t *testing.T) {
	_, url := pngData()
	call := map[string]any{"type": "tool", "id": "call_read", "name": "read",
		"state": map[string]any{"status": "completed", "input": map[string]any{"path": "/p.png"},
			"content": []any{map[string]any{"type": "text", "text": "read it"},
				map[string]any{"type": "file", "mime": "image/png", "name": "p.png", "uri": url}}},
		"time": map[string]any{"created": 3, "completed": 4}}
	raws := wire2RawList(t, "/session/ses_1/message", []any{wire2Assistant("msg_a", []any{call})})
	st := wire2ToolIn(t, raws)["state"].(map[string]any)
	atts, ok := st["attachments"].([]any)
	if !ok || len(atts) != 1 {
		t.Fatalf("attachments = %v, want one", st["attachments"])
	}
	if a := atts[0].(map[string]any); a["type"] != "file" || a["mime"] != "image/png" || a["url"] != url {
		t.Errorf("attachment = %v, want the inline data URL", a)
	}
	if st["output"] != "read it" {
		t.Errorf("the call's text result was lost: %v", st["output"])
	}
}

// ---- the subagent record ------------------------------------------------------

// wire2TaskCall is a 2.x sub-task call: 2.x renamed 1.x's `task` to `subagent`,
// keeps the child under `metadata.sessionID`, and stamps its OWN content status
// (`completed` here) and its own content text ("working in the background") before
// the child has answered — neither says anything about the sub-task (muster #699).
func wire2TaskCall(id, child, metadataStatus string) map[string]any {
	st := map[string]any{
		"status":   "completed",
		"input":    map[string]any{"description": "sub", "prompt": "go", "subagent_type": "general"},
		"metadata": map[string]any{"sessionID": child, "status": metadataStatus, "truncated": false},
		"content":  []any{map[string]any{"type": "text", "text": "working in the background"}},
	}
	return map[string]any{"type": "tool", "id": id, "name": "subagent", "state": st,
		"time": map[string]any{"created": 3, "completed": 4}}
}

// wire2Result is a 2.x sub-task result message: `type:"synthetic"` carrying the
// child and its outcome under metadata and the child's words as a
// `<background-result>` element in its text (measured, muster #699).
func wire2Result(child, state, body string) map[string]any {
	return map[string]any{
		"type": "synthetic", "id": "msg_r",
		"metadata": map[string]any{"source": "subagent", "childID": child, "agent": "General", "state": state},
		"text":     `<background-result kind="subagent" sessionID="` + child + `" state="` + state + `">` + body + `</background-result>`,
	}
}

// wire2ToolIn finds the one translated tool part across a list, for a test that
// does not care which message carried it.
func wire2ToolIn(t *testing.T, raws []json.RawMessage) map[string]any {
	t.Helper()
	for _, r := range raws {
		for _, p := range wire2Parts(t, r) {
			if p["type"] == "tool" {
				return p
			}
		}
	}
	t.Fatal("no tool call was translated")
	return nil
}

// A sub-task call names its child session, which the record walks. While the child
// has not reported, the call is held running — never completed on 2.x's own
// completed-looking status, which arrived before the child answered (muster #699).
func TestWire2Message_SubagentHeldRunningUntilResult(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		wire2Assistant("msg_a", []any{wire2TaskCall("call_task", "ses_child", "running")}),
		wire2User("msg_u", "delegate"),
	})
	tool := wire2Parts(t, raws[1])[0] // assistant, after the reversal
	st := tool["state"].(map[string]any)
	if st["status"] != "running" {
		t.Errorf("a sub-task with no result is %v, want running", st["status"])
	}
	if _, guessed := st["output"]; guessed {
		t.Errorf("an output was invented for a sub-task that has not answered: %v", st)
	}
	if md := st["metadata"].(map[string]any); md["sessionID"] != "ses_child" {
		t.Errorf("the child session id was not passed through: %v", md)
	}
}

// The call the translator holds running is MARKED (`state.background`) so the
// record carries it past its finished message; one it has completed is not marked.
// 1.x never writes the key, which is what keeps every 1.x record unchanged (muster
// #699).
func TestWire2Message_SubagentHeldRunningIsMarked(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		wire2Assistant("msg_a", []any{wire2TaskCall("call_task", "ses_child", "running")}),
		wire2User("msg_u", "delegate"),
	})
	st := wire2ToolIn(t, raws)["state"].(map[string]any)
	if st["background"] != true {
		t.Errorf("an open sub-task call was not marked to be carried: %v", st)
	}

	raws = wire2RawList(t, "/session/ses_1/message", []any{
		wire2Result("ses_child", "completed", "done"),
		wire2Assistant("msg_a", []any{wire2TaskCall("call_task", "ses_child", "running")}),
		wire2User("msg_u", "delegate"),
	})
	st = wire2ToolIn(t, raws)["state"].(map[string]any)
	if st["status"] != "completed" {
		t.Fatalf("with a result the call is %v, want completed", st["status"])
	}
	if _, marked := st["background"]; marked {
		t.Errorf("a completed sub-task call is still marked to be carried: %v", st)
	}
}

// A sub-task call's own content text — the runtime's "working in the background"
// note — is NEVER the output: even a 2.x `completed` call is held running until
// the child's result message arrives (muster #699).
func TestWire2Message_SubagentOwnTextIsNeverTheOutput(t *testing.T) {
	call := wire2TaskCall("call_task", "ses_child", "running")
	raws := wire2RawList(t, "/session/ses_1/message", []any{wire2Assistant("msg_a", []any{call})})
	st := wire2ToolIn(t, raws)["state"].(map[string]any)
	if st["status"] != "running" {
		t.Errorf("a sub-task with no result is %v, want running", st["status"])
	}
	if out, guessed := st["output"]; guessed {
		t.Errorf("the call's own text was taken as the result: %v", out)
	}
}

// When the child's result message is in the list, the call completes with it —
// and the result message itself is dropped, not turned into a spurious user turn
// (1.x has no message for a sub-task's report; the result is the call's output).
func TestWire2Message_SubagentCompletedWithResult(t *testing.T) {
	// The result message is the newest (the child reports back after the call), so
	// it is last after the reversal; the call sits just before it.
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		wire2Result("ses_child", "completed", "the child's final words"),
		wire2Assistant("msg_a", []any{wire2TaskCall("call_task", "ses_child", "running")}),
		wire2User("msg_u", "delegate"),
	})
	if len(raws) != 2 {
		t.Fatalf("the list gave %d messages, want the user and the assistant; the sub-task result message must be dropped", len(raws))
	}
	tool := wire2ToolIn(t, raws)
	st := tool["state"].(map[string]any)
	if st["status"] != "completed" || st["output"] != "the child's final words" {
		t.Errorf("sub-task state = %v, want completed with the child's result", st)
	}
}

// A result message is recognised by its TYPE and metadata, not by its text: a
// `synthetic` message with no subagent metadata is not one (and has no 1.x
// counterpart), so it neither completes the call nor becomes a message.
func TestWire2Message_SubagentResultIsMatchedByType(t *testing.T) {
	impostor := map[string]any{
		"type": "synthetic", "id": "msg_x",
		"metadata": map[string]any{"source": "other"},
		"text":     `<background-result kind="subagent" sessionID="ses_child">not a result</background-result>`,
	}
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		impostor,
		wire2Assistant("msg_a", []any{wire2TaskCall("call_task", "ses_child", "running")}),
		wire2User("msg_u", "delegate"),
	})
	if len(raws) != 2 {
		t.Fatalf("messages = %d, want the user and the assistant", len(raws))
	}
	st := wire2ToolIn(t, raws)["state"].(map[string]any)
	if st["status"] != "running" {
		t.Errorf("a synthetic of another source completed the sub-task: %v", st["status"])
	}
}

// A plain message that merely CONTAINS the result tag is not a sub-task result:
// recognising one by its text would drop this user message and complete the call.
// Recognition is by type and metadata (muster #699).
func TestWire2Message_TagInATextIsNotAResult(t *testing.T) {
	tag := `<background-result kind="subagent" sessionID="ses_child">quoted</background-result>`
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		wire2User("msg_u2", tag),
		wire2Assistant("msg_a", []any{wire2TaskCall("call_task", "ses_child", "running")}),
		wire2User("msg_u", "delegate"),
	})
	if len(raws) != 3 {
		t.Fatalf("messages = %d, want the tag-carrying user kept", len(raws))
	}
	st := wire2ToolIn(t, raws)["state"].(map[string]any)
	if st["status"] != "running" {
		t.Errorf("a tag in a plain message completed the sub-task: %v", st["status"])
	}
}

// A result whose metadata state is not `completed` fails the call, carrying the
// child's own words as the error (muster #699).
func TestWire2Message_SubagentErrorState(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		wire2Result("ses_child", "error", "the child blew up"),
		wire2Assistant("msg_a", []any{wire2TaskCall("call_task", "ses_child", "running")}),
		wire2User("msg_u", "delegate"),
	})
	st := wire2ToolIn(t, raws)["state"].(map[string]any)
	if st["status"] != "error" || st["error"] != "the child blew up" {
		t.Errorf("sub-task state = %v, want error with the child's words", st)
	}
}

// When a child reports more than once, the call is answered by the FIRST result
// after it in time. 2.x is newest-first, so that is the result with the largest
// index below the call's own — not a later correction, and not an older result
// (muster #699).
func TestWire2Message_SubagentFirstResultAfterTheCall(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", []any{
		wire2Result("ses_child", "completed", "a later correction"), // index 0, newest
		wire2Result("ses_child", "completed", "the first answer"),   // index 1
		wire2Assistant("msg_a", []any{wire2TaskCall("call_task", "ses_child", "running")}),
		wire2User("msg_u", "delegate"),
	})
	st := wire2ToolIn(t, raws)["state"].(map[string]any)
	if st["status"] != "completed" || st["output"] != "the first answer" {
		t.Errorf("sub-task state = %v, want the first result after the call", st)
	}
}

// ---- over the recorded 2.x wire -----------------------------------------------

// v2MessageData is the recorded answer to GET /api/session/{id}/message out of a
// testdata/v2 fixture — the wire a real 2.x server sent, not a hand-written shape.
func v2MessageData(t *testing.T, name string) []any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "v2", name+".json"))
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	var rec struct {
		Steps []struct {
			Method   string          `json:"method"`
			Path     string          `json:"path"`
			Response json.RawMessage `json:"response"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("parsing the fixture: %v", err)
	}
	for _, s := range rec.Steps {
		if s.Method != "GET" || !strings.HasSuffix(s.Path, "/message") {
			continue
		}
		var resp struct {
			Data []any `json:"data"`
		}
		if err := json.Unmarshal(s.Response, &resp); err != nil {
			t.Fatalf("parsing the message answer: %v", err)
		}
		if resp.Data == nil {
			t.Fatalf("the fixture's message answer holds no data: %s", name)
		}
		return resp.Data
	}
	t.Fatalf("the fixture holds no GET .../message answer: %s", name)
	return nil
}

// The recorded text turn reads as the 1.x record does: a user text, then the
// assistant text, the idle marker dropped.
func TestWire2Fixture_TextTurnReadsAsOneAssistantTurn(t *testing.T) {
	data := v2MessageData(t, "text-turn")
	msgs := wire2List(t, "/session/ses_1/message", data)
	if len(msgs) != 2 {
		t.Fatalf("the text turn gave %d messages, want user then assistant", len(msgs))
	}
	if msgs[0].Info.Role != "user" || msgs[1].Info.Role != "assistant" || msgs[1].Info.ModelID != "m" {
		t.Fatalf("messages = %+v, %+v", msgs[0].Info, msgs[1].Info)
	}
	raws := wire2RawList(t, "/session/ses_1/message", data)
	parts := wire2Parts(t, raws[1])
	if len(parts) != 1 || parts[0]["type"] != "text" || parts[0]["text"] != "done ok" {
		t.Errorf("assistant parts = %v", parts)
	}
}

// The recorded tool call reads as a completed `bash` call carrying its result.
func TestWire2Fixture_ToolCallIsClassified(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", v2MessageData(t, "tool-call"))
	var tool map[string]any
	for _, r := range raws {
		for _, p := range wire2Parts(t, r) {
			if p["type"] == "tool" {
				tool = p
			}
		}
	}
	if tool == nil {
		t.Fatal("the tool call was not translated")
	}
	// 2.x names the call `shell`; the 1.x record names it `bash`.
	if tool["tool"] != "bash" || tool["callID"] == "" {
		t.Errorf("tool = %v", tool)
	}
	st := tool["state"].(map[string]any)
	if st["status"] != "completed" || st["output"] != "hi\n" {
		t.Errorf("tool state = %v", st)
	}
	if md := st["metadata"].(map[string]any); md["exit"] != float64(0) {
		t.Errorf("tool metadata = %v", md)
	}
}

// The recorded failed turn: the newest non-idle message is the assistant, and it
// carries the runtime's own error — which is what state.go's turnVerdict reads.
func TestWire2Fixture_FailedTurnCarriesTheError(t *testing.T) {
	msgs := wire2List(t, "/session/ses_1/message?limit=1", v2MessageData(t, "failed-turn"))
	if len(msgs) != 1 {
		t.Fatalf("limit=1 gave %d messages", len(msgs))
	}
	info := msgs[0].Info
	if info.Role != "assistant" || info.Error == nil {
		t.Fatalf("the newest message is not the failed assistant: %+v", info)
	}
	if info.Error.Name != "provider.invalid-request" || info.Error.Data.Message != "stub provider refused" {
		t.Errorf("error = %+v", info.Error)
	}
}

// The recorded abort: the newest non-idle message is the assistant, and it carries
// the runtime's `{message, type}` error with no `response` — mapped without a guess.
func TestWire2Fixture_AbortCarriesTheError(t *testing.T) {
	msgs := wire2List(t, "/session/ses_1/message?limit=1", v2MessageData(t, "abort"))
	if len(msgs) != 1 {
		t.Fatalf("limit=1 gave %d messages", len(msgs))
	}
	info := msgs[0].Info
	if info.Role != "assistant" || info.Error == nil {
		t.Fatalf("the newest message is not the interrupted assistant: %+v", info)
	}
	if info.Error.Name != "aborted" || info.Error.Data.Message != "Step interrupted" {
		t.Errorf("error = %+v", info.Error)
	}
	if info.Error.Data.IsRetryable {
		t.Errorf("an abort was claimed retryable: %+v", info.Error)
	}
}

// The recorded messages, run through the record's own allow-list: an assistant
// message with a model is admitted, its tool part classified, the child empty (a
// shell call starts no session).
func TestWire2Fixture_RecordAllowListAdmitsTheToolCall(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", v2MessageData(t, "tool-call"))
	var sawTool bool
	for _, r := range raws {
		rec := classifyRecordMessage(r, recordScope{session: "ses_1", created: 1})
		if !rec.admitted {
			continue
		}
		for i := range rec.parts {
			p := rec.parts[i]
			if p.kind != partTool {
				continue
			}
			sawTool = true
			// 2.x names the call `shell`; the 1.x record names it `bash`.
			if p.status != "completed" || p.tool.Tool.Name != "bash" || p.result != "hi\n" {
				t.Errorf("classified tool = status %q, name %q, result %q", p.status, p.tool.Tool.Name, p.result)
			}
			if p.child != "" {
				t.Errorf("a shell call claimed a child session: %q", p.child)
			}
		}
	}
	if !sawTool {
		t.Fatal("the record's allow-list did not classify the tool call")
	}
}

// The subagent fixture (testdata/v2/subagent.json — a hand-built case in the
// measured shape: the 2.x probe's stub does not start a subagent, so this is not a
// recording, and it pins the measured shape and nothing more). The `subagent` call
// is completed by its child's result message, the result message is dropped (not a
// spurious user turn), and the record's allow-list names the child the call
// delegated to.
func TestWire2Fixture_SubagentCompletesFromTheResult(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", v2MessageData(t, "subagent"))
	// The user and the assistant: the idle marker and the sub-task's result
	// message are both dropped.
	if len(raws) != 2 {
		t.Fatalf("the subagent fixture gave %d messages, want the user and the assistant", len(raws))
	}
	var tool map[string]any
	var toolRaw json.RawMessage
	for _, r := range raws {
		for _, p := range wire2Parts(t, r) {
			if p["type"] == "tool" {
				tool, toolRaw = p, r
			}
		}
	}
	if tool == nil {
		t.Fatal("the task call was not translated")
	}
	if tool["tool"] != "task" || tool["callID"] != "call_task" {
		t.Errorf("tool = %v", tool)
	}
	st := tool["state"].(map[string]any)
	if st["status"] != "completed" || st["output"] != "the child summed it up" {
		t.Errorf("sub-task state = %v, want completed with the child's result", st)
	}
	if md := st["metadata"].(map[string]any); md["sessionID"] != "ses_child" {
		t.Errorf("the child session id was not passed through: %v", md)
	}
	// The record's allow-list names the child from the call's metadata, which is
	// what recordchild.go walks.
	rec := classifyRecordMessage(toolRaw, recordScope{session: "ses_parent", created: 1})
	if !rec.admitted {
		t.Fatal("the record's allow-list refused the assistant carrying the task call")
	}
	var child string
	for i := range rec.parts {
		if rec.parts[i].kind == partTool && rec.parts[i].tool.Tool.Name == "task" {
			child = rec.parts[i].child
		}
	}
	if child != "ses_child" {
		t.Errorf("the record's allow-list named child %q, want ses_child from the call's metadata", child)
	}
}

// A sub-task that FAILED reports through the same synthetic result message as one
// that succeeded, only with metadata.state "error" and the child's failure words in
// the <background-result> body (subagent-failed.json — the failure variant of the
// hand-built subagent fixture). The task call must read as a failed call carrying
// those words, not as a completed one and not as a call left running.
func TestWire2Fixture_SubagentFailureReadsAsAnError(t *testing.T) {
	raws := wire2RawList(t, "/session/ses_1/message", v2MessageData(t, "subagent-failed"))
	if len(raws) != 2 {
		t.Fatalf("the failed-subagent fixture gave %d messages, want the user and the assistant", len(raws))
	}
	var tool map[string]any
	var toolRaw json.RawMessage
	for _, r := range raws {
		for _, p := range wire2Parts(t, r) {
			if p["type"] == "tool" {
				tool, toolRaw = p, r
			}
		}
	}
	if tool == nil {
		t.Fatal("the task call was not translated")
	}
	if tool["tool"] != "task" || tool["callID"] != "call_task" {
		t.Errorf("tool = %v", tool)
	}
	st := tool["state"].(map[string]any)
	if st["status"] != "error" {
		t.Errorf("sub-task state status = %v, want error after the child failed", st["status"])
	}
	if st["error"] != "stub provider refused" {
		t.Errorf("sub-task state error = %v, want the child's failure words", st["error"])
	}
	if _, completed := st["output"]; completed {
		t.Errorf("a failed sub-task still carries an output: %v", st)
	}
	// The record reads the same call as a failed tool carrying the child's words.
	rec := classifyRecordMessage(toolRaw, recordScope{session: "ses_parent", created: 1})
	if !rec.admitted {
		t.Fatal("the record's allow-list refused the assistant carrying the failed task call")
	}
	var part *recordPart
	for i := range rec.parts {
		if rec.parts[i].kind == partTool && rec.parts[i].tool.Tool.Name == "task" {
			part = &rec.parts[i]
		}
	}
	if part == nil {
		t.Fatal("the record holds no task call after the child failed")
	}
	if part.status != "error" || part.result != "stub provider refused" {
		t.Errorf("the record's task call = status %q result %q, want error with the child's words", part.status, part.result)
	}
	if part.child != "ses_child" {
		t.Errorf("the record's allow-list named child %q, want ses_child from the call's metadata", part.child)
	}
}

// A 2.x write keeps "did the file exist" only in its result sentence (muster
// #530). The items are as opencode 2.6.6 recorded them, captured from a real
// server driven by a stub model, with the directory made generic; the reworded
// sentence is made up, standing for a release that changed it.
func TestWire2Message_AWriteSaysWhetherTheFileExisted(t *testing.T) {
	write := func(status, text string) map[string]any {
		st := map[string]any{"status": status, "input": map[string]any{"content": "a", "path": "/work/x/a.txt"}}
		if status == "error" {
			st["error"] = map[string]any{"type": "tool.execution", "message": text}
		} else {
			st["content"] = []any{map[string]any{"type": "text", "text": text}}
			st["metadata"] = map[string]any{"truncated": false}
		}
		return map[string]any{"type": "tool", "id": "call_1", "name": "write", "executed": false, "state": st,
			"time": map[string]any{"created": 3, "ran": 3, "completed": 4}}
	}
	cases := []struct {
		name, status, text, want string
	}{
		{"a new file", "completed", "Created file successfully: a.txt", "false"},
		{"a replaced file", "completed", "Wrote file successfully: a.txt", "true"},
		{"a reworded sentence", "completed", "Saved a.txt", "absent"},
		{"a failed write", "error", "Unable to write /work/x", "absent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raws := wire2RawList(t, "/session/ses_1/message", []any{
				wire2Assistant("msg_a", []any{write(tc.status, tc.text)}),
				wire2User("msg_u", "write it"),
			})
			rec := classifyRecordMessage(raws[1], recordScope{session: "ses_1"})
			if len(rec.parts) != 1 || rec.parts[0].kind != partTool {
				t.Fatalf("parts = %+v", rec.parts)
			}
			m := rec.parts[0].group()[0]
			if got := fileExisted(m); got != tc.want {
				t.Errorf("fileExisted = %s, want %s", got, tc.want)
			}
			if m.Tool.Result != tc.text {
				t.Errorf("result = %q, want %q unchanged", m.Tool.Result, tc.text)
			}
		})
	}
}

// The translation copies the runtime's metadata map before adding to it, and adds
// nothing for any other tool that answers with the same words (muster #530).
func TestWire2Message_OnlyAWriteGainsExistsAndTheRuntimesMapIsUntouched(t *testing.T) {
	item := func(name string, meta map[string]any) map[string]any {
		return map[string]any{"type": "tool", "id": "call_1", "name": name, "state": map[string]any{
			"status": "completed", "metadata": meta,
			"content": []any{map[string]any{"type": "text", "text": "Created file successfully: a.txt"}}}}
	}
	meta := map[string]any{"truncated": false}
	state := wire2ToolToWire1(item("write", meta), nil, 0)["state"].(map[string]any)
	if got := state["metadata"].(map[string]any); got["exists"] != false || got["truncated"] != false {
		t.Errorf("a write's translated metadata = %v", got)
	}
	if _, added := meta["exists"]; added {
		t.Errorf("the runtime's own map was written into: %v", meta)
	}
	state = wire2ToolToWire1(item("shell", meta), nil, 0)["state"].(map[string]any)
	if got := state["metadata"].(map[string]any); got["exists"] != nil {
		t.Errorf("another tool gained exists: %v", got)
	}
}
