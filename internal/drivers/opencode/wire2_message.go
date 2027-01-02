package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
)

// Reading a session's messages from the 2.x wire (muster #699, docs/adr/575).
//
// Every reader in this package — the record (record.go, recordclassify.go), the
// turns (turns.go), the usage (usage.go) and the media read (recordmedia.go) —
// decodes the 1.x message list: an array, OLDEST first, of `{info, parts}`, where
// an `info` carries the runtime's own facts (id, role, modelID, providerID, agent,
// cost, tokens, time, error) and a `parts` carries the conversation (text,
// reasoning, tool calls). opencode 2.x answers a different shape: an object
// `{cursor, data:[…]}` whose `data` is NEWEST first, and whose entries are typed
// messages — `idle`, `assistant {content:[…]}` and `user {text}` — rather than the
// `{info, parts}` envelope. Rather than fork every reader, this file is the one
// translation at the exchange seam (client.go), so the readers keep the shape they
// were written against.
//
// # The list is paged, and the tail means what it says
//
// The readers take a short answer — `len(raw) < window` — to mean "this is the
// whole record" and stop widening (turns.go, record.go, usage.go), and they ask
// for a growing tail: 32, 128, 512, 2048, then 0 for the whole record. A 2.x
// read must answer the true newest-N for that to hold, and the whole record when
// none is asked. 2.x pages the list from the TAIL: `?limit=200` returns up to the
// newest 200 and a `cursor`; the cursor is followed for the rest (measured against
// 2.6.6, docs/adr/575). So the seam is taught to page for this one route: a
// request's `limit` is the size of ONE page (capped at 2.x's own
// wire2MessagePageMax), the answer is followed by its cursor until the caller's
// tail is reached or the list runs out (wire2MessagePages), and the pages are
// merged into one list before the translator reshapes it. The translator still
// keeps the LAST `limit` messages, so the readers' tail semantics are unchanged.
//
// A caller's `limit` is kept on every page. Whether 2.x accepts `limit` together
// with a `cursor` is NOT measured here (docs/adr/575): the cursor the runtime
// offers is taken at its word, and the page size is kept. The gated
// TestV2Wire_LongHistoryIsReadWhole and TestWire2Message_LongHistoryIsReadWhole_
// OnARealServer are where a real 2.x server answers both.
//
// # `idle` is dropped
//
// 2.x appends an `idle` marker — `{type:"idle", outcome}` — as the NEWEST message
// of a session whose turn has ended. The 1.x list has no such message: the newest
// entry after a turn is the assistant reply itself (with its error, if the turn
// failed). The readers depend on that. state.go's turnVerdict and resume.go's
// interruptedTurn read `?limit=1` and take the single newest message, requiring
// `info.role == "assistant"`; an `idle` marker there is a message with no role, so
// the failure would go unseen and a finished turn could read as interrupted. So
// the marker is dropped, and the assistant message that carries the outcome (2.x
// stamps the same error on it — failed-turn.json, abort.json) is the newest entry
// the readers see.
//
// # The subagent record
//
// A sub-task on 1.x is a `task` tool call whose `state.metadata.sessionId` names
// the child session (recordchild.go reads it, and the child's own parentID is
// checked before anything is read). 2.x records the same metadata, so the call
// passes it through unchanged and the record's child-walk works as it does on 1.x.
// What differs is the name — 2.x calls `task` `subagent` (wire2ToolName) — and when
// the call ends: 2.x runs the sub-task in the background, so the parent's call is
// stamped completed before the child has answered, and the child reports its
// result to the parent as a `type:"synthetic"` message carrying
// `metadata.source:"subagent"` and `metadata.childID` (measured, docs/adr/575).
// A sub-task call is therefore held `running` until that result message is in the
// list, and reads as completed — or failed, from `metadata.state` — with the
// result when it is. The call's own text is never the output: 2.x puts the
// sub-task's title/description there, not its answer.

const (
	// The measured shape of a sub-task's result message: the parent carries it as
	// `type:"synthetic"`, `metadata.source:"subagent"` and `metadata.childID` (the
	// link back to the call), and its text is a `<background-result
	// kind="subagent">` element. Recognising it by type and metadata, not by text,
	// keeps a stray mention of the tag from being read as a result.
	wire2SubagentResultType   = "synthetic"
	wire2SubagentResultSource = "subagent"
	wire2SubagentResultChild  = "childID"
	wire2SubagentResultState  = "state"
	wire2BackgroundResultOpen = "<background-result"
	wire2BackgroundResultEnd  = "</background-result>"

	// 2.x's tool names, and the 1.x spelling the readers and the record's
	// classification expect: 2.x renamed `bash` to `shell` and `task` to
	// `subagent`. Every other name is passed through unchanged.
	wire2ToolShell    = "shell"
	wire2ToolBash     = "bash"
	wire2ToolSubagent = "subagent"
	wire2ToolTask     = "task"
	// The file-writing tool, spelled the same on both lines.
	wire2ToolWrite = "write"

	// wire2MessagePageMax is 2.x's own cap on one page of the message list: a
	// `limit` above it is refused (docs/adr/575, measured: limit=1000 answered
	// `InvalidRequestError: at most 200`).
	wire2MessagePageMax = 200
)

// wire2ToolNames maps a 2.x tool name to its 1.x spelling. A name not here is its
// own on both lines.
var wire2ToolNames = map[string]string{
	wire2ToolShell:    wire2ToolBash,
	wire2ToolSubagent: wire2ToolTask,
}

// The message routes this part owns: a session's message list, and one message
// under it (the record media read). Each is registered here so #697–#702 never
// touch this file.
func init() {
	registerWire2Route("GET", "/session/:id/message", wire2Route{
		toRequest:    wire2MessageListRequest,
		fromResponse: wire2MessageListRoute,
		pages:        wire2MessagePages,
	})
	registerWire2Route("GET", "/session/:id/message/:id", wire2Route{
		toRequest:    wire2MessageRequest,
		fromResponse: wire2MessageRoute,
	})
}

// wire2MessageListRequest moves a message-list read under /api and sets the
// page size: the caller's `limit` (capped at 2.x's own cap), or a full page when
// the caller asked for none. The 1.x tail itself is applied in the translator
// (wire2MessageListRoute), not by 2.x: 2.x pages from the tail, so a page smaller
// than the caller's tail would hide the rest of it. Any other query the caller
// set is kept.
func wire2MessageListRequest(method, path string, body any) (string, any) {
	p, q := splitPath(path)
	q.Set("limit", strconv.Itoa(wire2MessagePageSize(wire2MessageLimit(path))))
	return "/api" + p + querySuffix(q), body
}

// wire2MessageRequest moves a single-message read under /api, its message id kept.
func wire2MessageRequest(method, path string, body any) (string, any) {
	p, _ := splitPath(path)
	return "/api" + p, body
}

// wire2MessagePageSize is how many messages to ask 2.x for at once. A caller's
// window larger than 2.x's cap is asked for as repeated full pages
// (wire2MessagePages) rather than one request.
func wire2MessagePageSize(limit int) int {
	if limit <= 0 || limit > wire2MessagePageMax {
		return wire2MessagePageMax
	}
	return limit
}

// wire2MessagePages follows a paged 2.x message list by its cursor until the
// caller's tail is reached (wire2MessageLimit) or the list runs out, and merges
// the pages into one list. It is the `pages` hook of this part's list route, run
// at the seam before the answer is reshaped (client.go, exchangeWire2). A single
// page — the common case, and every already-tested one — is handed back untouched.
//
// The caller's `limit` is kept on every page, together with the cursor; a real 2.x
// server accepts the pair (muster #699, docs/adr/575).
func wire2MessagePages(get wire2PageGetter, path, sendPath string, raw []byte) ([]byte, error) {
	limit := wire2MessageLimit(path)
	pages := [][]byte{raw}
	seen := wire2TranslatedCount(raw)
	for cursor := wire2NextCursor(raw); cursor != "" && (limit <= 0 || seen < limit); {
		body, err := get(wire2PagePath(sendPath, cursor))
		if err != nil {
			return nil, err
		}
		data, ok := wire2PageData(body)
		if !ok {
			// A page that cannot be read is not the end of the list: a read that
			// cannot see the whole record must FAIL, not report a partial one as
			// the truth (muster #699).
			return nil, fmt.Errorf("opencode: the message list page after cursor %q is not readable", cursor)
		}
		// 2.x offers a cursor even on the last page, and the page after it is
		// empty (docs/adr/575): an empty page is the end of the list.
		if len(data) == 0 {
			break
		}
		pages = append(pages, body)
		seen += wire2TranslatedCount(body)
		cursor = wire2NextCursor(body)
	}
	if len(pages) == 1 {
		return raw, nil
	}
	return wire2MergePages(pages)
}

// wire2PagePath is the next page's 2.x request: the first request's path and query
// — its page size included — with the cursor the runtime returned. A real 2.x
// server accepts `limit` and `cursor` together (muster #699).
func wire2PagePath(firstPath, cursor string) string {
	p, q := splitPath(firstPath)
	q.Set("cursor", cursor)
	return p + querySuffix(q)
}

// wire2MergePages concatenates the `data` of each 2.x page into one
// `{data: […]}` answer, in the order the pages came back (newest first, the order
// 2.x serves). The pages do not overlap: each is the one after the cursor the
// previous offered. A page that cannot be read fails the merge, so a partial list
// is never presented as the whole one (muster #699).
func wire2MergePages(pages [][]byte) ([]byte, error) {
	var all []json.RawMessage
	for _, p := range pages {
		data, ok := wire2PageData(p)
		if !ok {
			return nil, errors.New("opencode: a message list page is not readable")
		}
		all = append(all, data...)
	}
	merged, err := json.Marshal(map[string]any{"data": all})
	if err != nil {
		return nil, err
	}
	return merged, nil
}

// wire2NextCursor is the `cursor.next` a 2.x page offers, empty when there is
// none. An answer that is not the paged object offers nothing.
func wire2NextCursor(raw []byte) string {
	var obj struct {
		Cursor *struct {
			Next string `json:"next"`
		} `json:"cursor"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil || obj.Cursor == nil {
		return ""
	}
	return obj.Cursor.Next
}

// wire2PageData decodes one 2.x page's `data` array. False when the answer is not
// the paged shape — a page that cannot be read is not the end of the list
// (wire2MessagePages), so this is told apart from a genuinely empty page.
func wire2PageData(raw []byte) ([]json.RawMessage, bool) {
	var data []json.RawMessage
	if err := json.Unmarshal(wire2Unwrap(raw), &data); err != nil {
		return nil, false
	}
	return data, true
}

// wire2TranslatedCount is how many messages of a 2.x page become 1.x messages:
// the assistant and user entries, the ones the translator keeps. It is what
// decides whether the caller's tail has been reached (wire2MessagePages).
func wire2TranslatedCount(raw []byte) int {
	var list []map[string]any
	if err := json.Unmarshal(wire2Unwrap(raw), &list); err != nil {
		return 0
	}
	n := 0
	for _, m := range list {
		switch typ, _ := m["type"].(string); typ {
		case "assistant", "user":
			n++
		}
	}
	return n
}

// wire2ToolName is a 2.x tool name as the 1.x record spells it.
func wire2ToolName(name string) string {
	if v, ok := wire2ToolNames[name]; ok {
		return v
	}
	return name
}

// wire2MessageListRoute is a 2.x message list mapped to the 1.x list: unwrapped,
// translated, idle dropped, oldest-first, and cut to the caller's tail.
func wire2MessageListRoute(path string, raw []byte) ([]byte, error) {
	return wire2MessageListReply(raw, wire2MessageLimit(path))
}

// wire2MessageRoute is one 2.x message mapped to the 1.x `{info, parts}` shape.
// A message with no 1.x counterpart — an `idle` marker, or a sub-task's result
// message — is answered as JSON `null`, which the caller's classifier reads as
// nothing to serve. A sub-task call read on its own has no sibling result to
// complete it, so it reads running (wire2TaskState).
func wire2MessageRoute(path string, raw []byte) ([]byte, error) {
	body := wire2Unwrap(raw)
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body, nil
	}
	out, ok := wire2MessageToWire1(m, nil, 0)
	if !ok {
		return []byte("null"), nil
	}
	return json.Marshal(out)
}

// wire2MessageLimit is the tail the caller asked for, 0 for the whole record. A
// `limit` that is not a positive number is read as none, the same "the caller
// said nothing usable" the readers' own widening handles.
func wire2MessageLimit(path string) int {
	_, q := splitPath(path)
	v := q.Get("limit")
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// wire2MessageListReply maps a 2.x message list to the 1.x list. A body that is
// not an array is handed back as it was unwrapped, so the caller's decode fails
// honestly rather than over a guessed shape.
func wire2MessageListReply(raw []byte, limit int) ([]byte, error) {
	body := wire2Unwrap(raw)
	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil {
		return body, nil
	}
	// The sub-task results, read first, so a call in the list can be completed by
	// a result message that sits anywhere in it (the child's report arrives after
	// the call, which in 2.x's newest-first order is BEFORE it).
	results := wire2SubagentResults(list)

	out := make([]map[string]any, 0, len(list))
	for i, m := range list {
		if t, ok := wire2MessageToWire1(m, results, i); ok {
			out = append(out, t)
		}
	}
	// 2.x is newest-first; the 1.x record is oldest-first.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	// The 1.x tail: the last `limit` messages, or the whole list when none was asked.
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return json.Marshal(out)
}

// wire2MessageToWire1 maps one 2.x message to the 1.x `{info, parts}` envelope,
// and reports false for one with no 1.x counterpart: an `idle` marker, and the
// message a backgrounded sub-task reports back as (wire2IsSubagentResult).
// results completes a sub-task call whose child's result message is present, and
// index is this message's position in the parent's newest-first list, which
// places it against those results.
func wire2MessageToWire1(m map[string]any, results []*wire2ChildResult, index int) (map[string]any, bool) {
	if wire2IsSubagentResult(m) {
		// 2.x injects a child's result into its parent as this message; 1.x has no
		// such message — the result is the `task` call's output (wire2TaskState).
		// Kept, it would grow the parent's record a spurious user turn.
		return nil, false
	}
	switch typ, _ := m["type"].(string); typ {
	case "assistant":
		return wire2AssistantMessage(m, results, index), true
	case "user":
		return wire2UserMessage(m), true
	}
	return nil, false
}

// wire2AssistantMessage maps one 2.x assistant message. It reads only the fields
// the driver's readers decode, and leaves a field it does not recognise unknown —
// it is not copied, and nothing is put in its place.
func wire2AssistantMessage(m map[string]any, results []*wire2ChildResult, index int) map[string]any {
	info := map[string]any{"id": m["id"], "role": "assistant"}
	if t, ok := m["time"].(map[string]any); ok {
		info["time"] = map[string]any{"created": t["created"], "completed": t["completed"]}
	}
	// finish is the 2.x spelling of the 1.x field turnVerdict reads to tell a
	// turn cut at the model's output limit from a finished one (muster #1015).
	for _, k := range []string{"agent", "cost", "tokens", "finish"} {
		if v, ok := m[k]; ok {
			info[k] = v
		}
	}
	// modelID is what makes an assistant message admissible at all (record.go's
	// allow-list requires it); 2.x keeps it under `model`.
	if mod, ok := m["model"].(map[string]any); ok {
		if v, ok := mod["id"]; ok {
			info["modelID"] = v
		}
		if v, ok := mod["providerID"]; ok {
			info["providerID"] = v
		}
		// muster #710: 2.x records the variant a turn ran with under the model, as
		// `model.variant` — the same fact 1.x puts at the top level as `variant`
		// (measured on 2.6.6). It is what the effort pin resolves from, so dropping
		// it would leave the pin unresolved on 2.x forever.
		if v, ok := mod["variant"]; ok {
			info["variant"] = v
		}
	}
	if e, ok := m["error"]; ok && e != nil {
		info["error"] = wire2AssistantError(e)
	}
	return map[string]any{"info": info, "parts": wire2AssistantParts(m["content"], results, index)}
}

// wire2UserMessage maps one 2.x user message: its text is its first part, and any
// files it attached follow it, so the record's user entries read as they do on 1.x.
func wire2UserMessage(m map[string]any) map[string]any {
	info := map[string]any{"id": m["id"], "role": "user"}
	if t, ok := m["time"].(map[string]any); ok {
		info["time"] = map[string]any{"created": t["created"]}
	}
	parts := []map[string]any{}
	if text, _ := m["text"].(string); text != "" {
		parts = append(parts, map[string]any{"type": "text", "text": text})
	}
	parts = append(parts, wire2UserFiles(m["files"])...)
	return map[string]any{"info": info, "parts": parts}
}

// wire2UserFiles maps the files a 2.x user message carries — inline base64 uploads —
// to the 1.x `file` parts the record and the media read know (muster #699). 2.x
// keeps the bytes under `data` with no scheme and the type under `mime`; 1.x wants an
// inline data URL. A file that carries no inline bytes cannot be served and is left
// out, never guessed.
func wire2UserFiles(files any) []map[string]any {
	items, _ := files.([]any)
	parts := make([]map[string]any, 0, len(items))
	for _, it := range items {
		f, ok := it.(map[string]any)
		if !ok {
			continue
		}
		data, _ := f["data"].(string)
		mime, _ := f["mime"].(string)
		if data == "" || mime == "" {
			continue
		}
		parts = append(parts, map[string]any{
			"type": "file", "mime": mime, "url": "data:" + mime + ";base64," + data,
		})
	}
	return parts
}

// wire2AssistantError maps a 2.x error — `{message, status, type, response}` — to
// the 1.x `{name, data:{message}}` the readers decode. isRetryable is left unset:
// 2.x does not claim it here, and the driver reads absence as "not claimed", which
// is the honest answer.
func wire2AssistantError(e any) map[string]any {
	m, _ := e.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	out := map[string]any{"data": map[string]any{}}
	if v, ok := m["type"]; ok {
		out["name"] = v
	}
	if v, ok := m["message"]; ok {
		out["data"].(map[string]any)["message"] = v
	}
	return out
}

// wire2AssistantParts maps the 2.x `content` array to 1.x parts. A content item
// of a type this translator does not know contributes nothing, never a guess.
func wire2AssistantParts(content any, results []*wire2ChildResult, index int) []map[string]any {
	items, _ := content.([]any)
	parts := make([]map[string]any, 0, len(items))
	for _, it := range items {
		item, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if p, ok := wire2ContentToWire1(item, results, index); ok {
			parts = append(parts, p)
		}
	}
	return parts
}

// wire2ContentToWire1 maps one 2.x content item: text and reasoning carry their
// text, a tool call carries its call, and anything else is left out.
func wire2ContentToWire1(item map[string]any, results []*wire2ChildResult, index int) (map[string]any, bool) {
	switch typ, _ := item["type"].(string); typ {
	case "text":
		text, _ := item["text"].(string)
		return map[string]any{"type": "text", "text": text}, true
	case "reasoning":
		text, _ := item["text"].(string)
		return map[string]any{"type": "reasoning", "text": text}, true
	case "tool":
		return wire2ToolToWire1(item, results, index), true
	}
	return nil, false
}

// wire2ToolToWire1 maps one 2.x tool content item to the 1.x tool part. 2.x keeps
// the call's status, input and metadata under `state`, its result as a list of
// text pieces under `state.content`, and the call's own clock on the ITEM (not
// under `state` as 1.x does) — each is put where the 1.x reader looks for it. The
// name is mapped to the 1.x spelling (wire2ToolName). A sub-task call is decided
// by its child's result, not its own state (wire2TaskState).
func wire2ToolToWire1(item map[string]any, results []*wire2ChildResult, index int) map[string]any {
	state, _ := item["state"].(map[string]any)
	status, _ := state["status"].(string)
	name, _ := item["name"].(string)

	out := map[string]any{"status": status}
	if v, ok := state["input"]; ok {
		out["input"] = v
	}
	// The metadata passes through unchanged so the record's child-walk reads the
	// child session from it exactly as it does on 1.x (recordclassify.go, a
	// `task` call's sessionId/sessionID). A completed write is the one addition
	// (wire2WriteExisted below).
	if meta, ok := state["metadata"].(map[string]any); ok {
		out["metadata"] = meta
	}
	if t, ok := item["time"].(map[string]any); ok {
		st := map[string]any{}
		if v, ok := t["created"]; ok {
			st["start"] = v
		}
		if v, ok := t["completed"]; ok {
			st["end"] = v
		}
		out["time"] = st
	}

	// Files the call produced sit among its `state.content` on 2.x; 1.x keeps them
	// under `state.attachments`, where the record and the media read look (muster
	// #699).
	if files := wire2ToolFiles(state["content"]); len(files) > 0 {
		out["attachments"] = files
	}

	if name == wire2ToolSubagent {
		wire2TaskState(out, state, status, results, index)
	} else {
		// The result text: 2.x streams it as text pieces under `state.content`,
		// which 1.x keeps as one string.
		switch status {
		case "completed":
			text := wire2ContentText(state["content"])
			out["output"] = text
			if name == wire2ToolWrite {
				wire2WriteExisted(out, text)
			}
		case "error":
			out["error"] = wire2ErrorText(state)
		}
	}

	return map[string]any{
		"type":   "tool",
		"callID": item["id"],
		"tool":   wire2ToolName(name),
		"state":  out,
	}
}

// The two openings of the 2.x write tool's result sentence (measured on 2.6.6,
// muster #530). The tool builds it from whether the file was there before the
// write, and the runtime's own file summary reads it back the same way.
const (
	wire2WriteReplaced = "Wrote file successfully: "
	wire2WriteCreated  = "Created file successfully: "
)

// wire2WriteExisted puts what a completed 2.x write says about the file where
// 1.x records it, `metadata.exists`, so the record has one reader (muster #530).
// 2.x keeps the fact only in the result sentence: its metadata holds nothing of
// it. Any other sentence sets nothing, so a reworded runtime reads as unknown,
// never as the wrong one. The result text itself is left as it was, and the
// runtime's metadata map is copied, not written into.
//
// 2.x only: a 1.x write says "Wrote file successfully." in both cases.
func wire2WriteExisted(out map[string]any, text string) {
	var existed bool
	switch {
	case strings.HasPrefix(text, wire2WriteReplaced):
		existed = true
	case strings.HasPrefix(text, wire2WriteCreated):
		existed = false
	default:
		return
	}
	meta := map[string]any{}
	if have, ok := out["metadata"].(map[string]any); ok {
		maps.Copy(meta, have)
	}
	meta["exists"] = existed
	out["metadata"] = meta
}

// wire2ToolFiles maps the files a call returned — 2.x keeps them among
// `state.content` with the bytes already in a data `uri` — to the 1.x
// `state.attachments` the record reads (muster #699). Only a file naming both a type
// and an inline `uri` is mapped; anything else is left out, never guessed.
func wire2ToolFiles(content any) []map[string]any {
	items, _ := content.([]any)
	files := make([]map[string]any, 0, len(items))
	for _, it := range items {
		item, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := item["type"].(string); typ != "file" {
			continue
		}
		mime, _ := item["mime"].(string)
		uri, _ := item["uri"].(string)
		if mime == "" || uri == "" {
			continue
		}
		files = append(files, map[string]any{"type": "file", "mime": mime, "url": uri})
	}
	return files
}

// wire2TaskState decides a sub-task call's 1.x state. 2.x runs the sub-task in the
// background, so the call's own state says nothing about the sub-task and its own
// text is never the answer: the state comes from the child's result message
// (wire2ResultForCall), if one is in the list. No result yet — whether the call
// reads `running` or a completed-looking status — is running. A result whose state
// is `completed` completes the call with the child's words; any other result, or
// none, is an error carrying them. An error on the call itself is an error whatever
// the result says, and a call with no input is not a call yet.
func wire2TaskState(out, state map[string]any, status string, results []*wire2ChildResult, index int) {
	switch status {
	case "error":
		out["error"] = wire2ErrorText(state)
	case "pending":
		// The call has no input yet; it is not a call until the runtime writes one.
	default:
		child := wire2TaskChild(state)
		res := wire2ResultForCall(results, child, index)
		if res == nil {
			// No result is in this list. The call is held running (the answer may
			// still arrive), and it is MARKED as one the record must carry past its
			// message (muster #699): on 2.x the parent stamps the call completed
			// before the child answers, so its message may already be final while
			// the call has no outcome. The mark is a private key of this
			// translation — 1.x never writes it — and the reader carries only a
			// call that carries it.
			out["status"] = "running"
			out["background"] = true
			return
		}
		if res.state == "completed" {
			out["status"] = "completed"
			out["output"] = res.body
			return
		}
		out["status"] = "error"
		out["error"] = res.body
	}
}

// wire2TaskChild is the session a sub-task call started, from the metadata 2.x
// keeps where 1.x does. Empty when the call names none.
func wire2TaskChild(state map[string]any) string {
	meta, _ := state["metadata"].(map[string]any)
	if meta == nil {
		return ""
	}
	for _, k := range []string{"sessionId", "sessionID"} {
		if v, ok := meta[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// wire2ErrorText is a failed call's own words: a 2.x `state.error`, a string or an
// object with a message, else the text the runtime put under `state.content`.
func wire2ErrorText(state map[string]any) string {
	switch e := state["error"].(type) {
	case string:
		return e
	case map[string]any:
		if s, ok := e["message"].(string); ok {
			return s
		}
	}
	return wire2ContentText(state["content"])
}

// wire2ContentText joins a 2.x content list's text pieces. The pieces are the
// runtime's own streamed deltas, already contiguous, so they are concatenated with
// nothing between them.
func wire2ContentText(content any) string {
	items, _ := content.([]any)
	var b strings.Builder
	for _, it := range items {
		if item, ok := it.(map[string]any); ok {
			if t, ok := item["text"].(string); ok {
				b.WriteString(t)
			}
		}
	}
	return b.String()
}

// wire2ChildResult is one sub-task's report back into its parent, placed in the
// parent's newest-first list so a call can be matched to the result that answered
// it: the first result after the call, by position, for the same child.
type wire2ChildResult struct {
	index int    // position in the parent's newest-first list
	child string // the child session id the result names (metadata.childID)
	state string // the child's own outcome (metadata.state)
	body  string // the child's result text, trimmed
}

// wire2ResultForCall is the result that answered a sub-task call: the result for
// the same child whose position is the FIRST in time after the call. 2.x is
// newest-first, so a larger index is EARLIER: the first result after the call is
// the largest index strictly below the call's own. nil when no result sits after
// it — the sub-task has not reported back.
func wire2ResultForCall(results []*wire2ChildResult, child string, callIndex int) *wire2ChildResult {
	if child == "" {
		return nil
	}
	var best *wire2ChildResult
	for _, r := range results {
		if r.child != child || r.index >= callIndex {
			continue
		}
		if best == nil || r.index > best.index {
			best = r
		}
	}
	return best
}

// wire2SubagentResults reads the sub-task result messages out of a parent's list,
// each placed by its position, child and state (wire2IsSubagentResult). It is what
// lets a backgrounded sub-task call in the same list be shown completed — or
// failed — rather than running forever.
func wire2SubagentResults(list []map[string]any) []*wire2ChildResult {
	var out []*wire2ChildResult
	for i, m := range list {
		if !wire2IsSubagentResult(m) {
			continue
		}
		meta, _ := m["metadata"].(map[string]any)
		child, _ := meta[wire2SubagentResultChild].(string)
		if child == "" {
			continue
		}
		state, _ := meta[wire2SubagentResultState].(string)
		out = append(out, &wire2ChildResult{
			index: i,
			child: child,
			state: state,
			body:  wire2ParseBackgroundResult(wire2MessageText(m)),
		})
	}
	return out
}

// wire2IsSubagentResult reports whether m is the message a backgrounded sub-task
// reports back as (measured, docs/adr/575): a `type:"synthetic"` message carrying
// `metadata.source:"subagent"` and a non-empty `metadata.childID`. 1.x has no
// message for it — the child's result is the `task` call's output — so it is
// folded into that call (wire2TaskState) and dropped. Every other `synthetic`
// message, and every message that merely mentions the tag, is not one.
func wire2IsSubagentResult(m map[string]any) bool {
	if typ, _ := m["type"].(string); typ != wire2SubagentResultType {
		return false
	}
	meta, _ := m["metadata"].(map[string]any)
	if meta == nil {
		return false
	}
	if src, _ := meta["source"].(string); src != wire2SubagentResultSource {
		return false
	}
	child, _ := meta[wire2SubagentResultChild].(string)
	return child != ""
}

// wire2MessageText is a message's own text: a user message's `text`, else the
// text pieces of an assistant message's content.
func wire2MessageText(m map[string]any) string {
	if t, ok := m["text"].(string); ok && t != "" {
		return t
	}
	return wire2ContentText(m["content"])
}

// wire2ParseBackgroundResult reads the result text out of a
// `<background-result kind="subagent">` element: what lies between the opening tag
// and its close, trimmed. An element with no close takes the rest of the text.
func wire2ParseBackgroundResult(text string) string {
	i := strings.Index(text, wire2BackgroundResultOpen)
	if i < 0 {
		return ""
	}
	open := text[i:]
	gt := strings.IndexByte(open, '>')
	if gt < 0 {
		return ""
	}
	rest := open[gt+1:]
	if end := strings.Index(rest, wire2BackgroundResultEnd); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}
