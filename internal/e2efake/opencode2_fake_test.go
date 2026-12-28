//go:build !windows

package e2efake

// The 2.x wire: the `/api…` routes of opencode 2.6.6, every answer wrapped in
// {data: …}, a message list newest first with its idle markers, over the
// scripted engine. No event route: the drivers under test are read, never
// streamed. TestOpencode2FakeMatchesRecordings holds its answers to the
// recorded ones.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func init() { registerOpencode("opencode-2x", oc2x{}) }

type oc2x struct{}

func (oc2x) Version() string { return "2.6.6" }

func (w oc2x) Handler(e *ocEngine) http.Handler {
	mux, _ := w.routes(e)
	return mux
}

const (
	// oc2xPageDefault and oc2xPageMax are the message list's page sizes.
	oc2xPageDefault = 50
	oc2xPageMax     = 200
	// oc2xRejected is the session field the wire keeps the refused calls in: the
	// engine has no refused tool call of its own.
	oc2xRejected = "rejected"
)

// routes is the wire's mux, and the patterns it serves.
func (oc2x) routes(e *ocEngine) (*http.ServeMux, []string) {
	mux := http.NewServeMux()
	var served []string
	handle := func(pattern string, h http.HandlerFunc) {
		served = append(served, pattern)
		mux.HandleFunc(pattern, h)
	}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	data := func(w http.ResponseWriter, v any) { reply(w, map[string]any{"data": v}) }
	// known answers 404 for a session the engine does not hold.
	known := func(h func(http.ResponseWriter, *http.Request, ocSession)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s, ok := e.Session(r.PathValue("id"))
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			h(w, r, s)
		}
	}
	// scoped wraps an answer of a route that reads a directory.
	scoped := func(w http.ResponseWriter, dir string, v any) {
		reply(w, map[string]any{"data": v, "location": map[string]string{"directory": dir}})
	}

	handle("GET /api/info", func(w http.ResponseWriter, _ *http.Request) {
		data(w, map[string]any{"version": oc2x{}.Version(), "pid": os.Getpid()})
	})
	handle("GET /api/agent", func(w http.ResponseWriter, r *http.Request) {
		rules, err := oc2xConfiguredRules()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		scoped(w, r.URL.Query().Get("location[directory]"), []any{map[string]any{
			"id": "build", "name": "Build", "mode": "primary", "hidden": false, "permissions": rules,
		}})
	})
	handle("GET /api/credential", func(w http.ResponseWriter, _ *http.Request) { data(w, []any{}) })

	handle("POST /api/session", func(w http.ResponseWriter, r *http.Request) {
		extra := map[string]json.RawMessage{}
		if err := json.NewDecoder(r.Body).Decode(&extra); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var location struct {
			Directory string `json:"directory"`
		}
		_ = json.Unmarshal(extra["location"], &location)
		data(w, oc2xSession(e.Create(location.Directory, extra), nil))
	})
	handle("GET /api/session/active", func(w http.ResponseWriter, _ *http.Request) {
		out := map[string]any{}
		for _, s := range e.Sessions() {
			if e.Busy(s.ID) {
				out[s.ID] = map[string]string{"type": "running"}
			}
		}
		data(w, out)
	})
	handle("GET /api/session/{id}", known(func(w http.ResponseWriter, _ *http.Request, s ocSession) {
		data(w, oc2xSession(s, e.Messages(s.ID)))
	}))
	handle("PATCH /api/session/{id}", known(func(w http.ResponseWriter, r *http.Request, s ocSession) {
		extra := map[string]json.RawMessage{}
		if err := json.NewDecoder(r.Body).Decode(&extra); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		e.Update(s.ID, extra)
		w.WriteHeader(http.StatusNoContent)
	}))
	handle("DELETE /api/session/{id}", known(func(w http.ResponseWriter, _ *http.Request, s ocSession) {
		e.Delete(s.ID)
		w.WriteHeader(http.StatusNoContent)
	}))

	// Newest first. A page offers the next one even when it is the last, and the
	// page after the last is empty.
	handle("GET /api/session/{id}/message", known(func(w http.ResponseWriter, r *http.Request, s ocSession) {
		limit := oc2xPageDefault
		if v := r.URL.Query().Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > oc2xPageMax {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			limit = n
		}
		all := oc2xMessages(s, e.Messages(s.ID))
		from := 0
		if v := r.URL.Query().Get("cursor"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			from = min(n, len(all))
		}
		page := all[from:min(from+limit, len(all))]
		cursor := map[string]any{}
		if len(page) > 0 {
			cursor["next"] = strconv.Itoa(from + len(page))
		}
		reply(w, map[string]any{"data": page, "cursor": cursor})
	}))

	handle("POST /api/session/{id}/prompt", known(func(w http.ResponseWriter, r *http.Request, s ocSession) {
		raw, err := io.ReadAll(r.Body)
		var body struct {
			Text string `json:"text"`
		}
		if err != nil || json.Unmarshal(raw, &body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id, ok := e.Prompt(s.ID, raw)
		if !ok {
			http.Error(w, "the session is busy", http.StatusConflict)
			return
		}
		data(w, map[string]any{"delivery": "steer", "id": id, "payload": map[string]string{"text": body.Text},
			"sessionID": s.ID, "time": map[string]int64{"created": time.Now().UnixMilli()}, "type": "user"})
	}))
	handle("POST /api/session/{id}/interrupt", known(func(w http.ResponseWriter, _ *http.Request, s ocSession) {
		reply(w, map[string]bool{"interrupted": e.Interrupt(s.ID)})
	}))
	// Clearing an instruction entry that was never set answers 404; no case sets
	// one.
	handle("DELETE /api/experimental/session/{id}/instructions/entries/{key}",
		known(func(w http.ResponseWriter, _ *http.Request, _ ocSession) { w.WriteHeader(http.StatusNotFound) }))

	handle("GET /api/permission/request", func(w http.ResponseWriter, _ *http.Request) {
		out, dir := []any{}, ""
		for _, a := range e.Asks("") {
			if a.Kind != askPermission {
				continue
			}
			if s, ok := e.Session(a.Session); ok {
				dir = s.Dir
			}
			ask := map[string]any{"id": a.ID, "sessionID": a.Session, "action": oc2xTool(a.Tool),
				"resources": []string{"make build"}, "save": []string{"make *"}}
			if a.CallID != "" {
				ask["source"] = map[string]string{"type": "tool", "id": a.CallID, "messageID": a.MessageID}
			}
			out = append(out, ask)
		}
		scoped(w, dir, out)
	})
	handle("GET /api/form", func(w http.ResponseWriter, _ *http.Request) {
		out, dir := []any{}, ""
		for _, a := range e.Asks("") {
			if a.Kind != askQuestion {
				continue
			}
			if s, ok := e.Session(a.Session); ok {
				dir = s.Dir
			}
			options := []any{}
			for _, o := range a.Options {
				options = append(options, map[string]string{"label": o, "value": o, "description": o})
			}
			metadata := map[string]any{"kind": "question"}
			if a.CallID != "" {
				metadata["tool"] = map[string]string{"id": a.CallID, "messageID": a.MessageID}
			}
			out = append(out, map[string]any{"id": a.ID, "sessionID": a.Session, "title": "Questions",
				"metadata": metadata, "fields": []any{map[string]any{"key": "q0", "type": "string", "title": "Question",
					"description": a.Title, "custom": true, "options": options}}})
		}
		scoped(w, dir, out)
	})
	handle("POST /api/session/{id}/form/{form}/reply",
		known(func(w http.ResponseWriter, r *http.Request, s ocSession) {
			var body struct {
				Answer map[string]string `json:"answer"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Answer) != 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			asks := e.Asks(s.ID)
			i := slices.IndexFunc(asks, func(a ocAsk) bool { return a.ID == r.PathValue("form") })
			if i < 0 || !e.AnswerQuestion(asks[i].ID, body.Answer["q0"]) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
	handle("POST /api/session/{id}/permission/{request}/reply",
		known(func(w http.ResponseWriter, r *http.Request, s ocSession) {
			var body struct {
				Decision string `json:"decision"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body.Decision {
			case "once", "always", "reject":
			default:
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			asks := e.Asks(s.ID)
			i := slices.IndexFunc(asks, func(a ocAsk) bool { return a.ID == r.PathValue("request") })
			if i < 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if body.Decision == "reject" && asks[i].CallID != "" {
				refused, _ := json.Marshal(append(oc2xRefused(s), asks[i].CallID))
				e.Update(s.ID, map[string]json.RawMessage{oc2xRejected: refused})
			}
			if !e.Answer(asks[i].ID, body.Decision) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
	return mux, served
}

// oc2xConfiguredRules is the permission rules of the session's own
// configuration, the file the driver wrote for this start. It carries the
// start's readiness marker, which the driver looks for in every agent's rules.
func oc2xConfiguredRules() ([]any, error) {
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"))
	if err != nil {
		return nil, err
	}
	var config struct {
		Permission map[string]json.RawMessage `json:"permission"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	rules := []any{}
	rule := func(action, resource, effect string) {
		rules = append(rules, map[string]string{"action": action, "resource": resource, "effect": effect})
	}
	for action, v := range config.Permission {
		var effect string
		if json.Unmarshal(v, &effect) == nil {
			rule(action, "*", effect)
			continue
		}
		var patterns map[string]string
		if err := json.Unmarshal(v, &patterns); err != nil {
			return nil, fmt.Errorf("permission %q: %w", action, err)
		}
		for resource, effect := range patterns {
			rule(action, resource, effect)
		}
	}
	return rules, nil
}

// oc2xTool is a tool's name on this line.
func oc2xTool(name string) string {
	if name == "bash" {
		return "shell"
	}
	return name
}

func oc2xRefused(s ocSession) []string {
	var out []string
	_ = json.Unmarshal(s.Extra[oc2xRejected], &out)
	return out
}

func oc2xTokens(turns int) map[string]any {
	return map[string]any{"input": 10 * turns, "output": 5 * turns, "reasoning": 0,
		"cache": map[string]int{"read": 0, "write": 0}}
}

func oc2xModel(s ocSession) map[string]any {
	model := map[string]any{"id": "fake-model", "providerID": "fake", "variant": "default"}
	_ = json.Unmarshal(s.Extra["model"], &model)
	return model
}

func oc2xSession(s ocSession, msgs []ocMessage) map[string]any {
	title := "New session"
	_ = json.Unmarshal(s.Extra["title"], &title)
	times := map[string]int64{"created": s.CreatedMs, "updated": s.CreatedMs}
	outcome, turns := "", 0
	for _, m := range msgs {
		if m.Outcome == "" {
			continue
		}
		outcome = m.Outcome
		times["busy"], times["idle"], times["updated"] = m.CreatedMs, m.CompletedMs, m.CompletedMs
		if m.Outcome == ocSucceeded {
			turns++
		}
	}
	out := map[string]any{"id": s.ID, "title": title, "time": times, "cost": 0, "tokens": oc2xTokens(turns),
		"model": oc2xModel(s), "projectID": "fake-project", "location": map[string]string{"directory": s.Dir}}
	if outcome != "" {
		out["outcome"] = outcome
	}
	var agent string
	if json.Unmarshal(s.Extra["agent"], &agent) == nil && agent != "" {
		out["agent"] = agent
	}
	var rules []json.RawMessage
	if json.Unmarshal(s.Extra["permissions"], &rules) == nil && len(rules) > 0 {
		out["permissions"] = rules
	}
	return out
}

// oc2xMessages is the session's record as this line lists it: newest first, with
// an idle marker after each turn that ended.
func oc2xMessages(s ocSession, msgs []ocMessage) []any {
	refused := oc2xRefused(s)
	out := []any{}
	for _, m := range msgs {
		if m.Role == "user" {
			var posted struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(m.Posted, &posted)
			out = append(out, map[string]any{"type": "user", "id": m.ID, "text": posted.Text,
				"time": map[string]int64{"created": m.CreatedMs}})
			continue
		}
		out = append(out, oc2xAssistant(s, m, refused))
		if m.Outcome == "" {
			continue
		}
		idle := map[string]any{"type": "idle", "id": m.ID + "_idle", "outcome": m.Outcome,
			"time": map[string]int64{"created": m.CompletedMs}}
		if m.Outcome == ocFailed {
			idle["error"] = oc2xError(m.Error)
		}
		out = append(out, idle)
	}
	slices.Reverse(out)
	return out
}

func oc2xAssistant(s ocSession, m ocMessage, refused []string) map[string]any {
	times := map[string]int64{"created": m.CreatedMs}
	if m.CompletedMs > 0 {
		times["completed"] = m.CompletedMs
		if len(m.Parts) > 0 {
			times["firstToken"], times["streamed"] = m.CreatedMs, m.CompletedMs
		}
	}
	finish, raw := "stop", "stop"
	content := []any{}
	for _, p := range m.Parts {
		if p.Kind == "text" {
			content = append(content, map[string]any{"type": "text", "text": p.Text})
			continue
		}
		finish, raw = "tool-calls", "tool_calls"
		state := map[string]any{"status": p.Status, "input": p.Input}
		ran := map[string]int64{"created": m.CreatedMs, "ran": m.CreatedMs}
		if m.CompletedMs > 0 {
			ran["completed"] = m.CompletedMs
		}
		switch {
		case slices.Contains(refused, p.CallID):
			state["status"] = "error"
			state["error"] = map[string]string{"type": "permission.rejected", "message": "the call was refused"}
		case p.Status == "completed":
			state["content"] = []any{map[string]string{"type": "text", "text": p.Output}}
			metadata := map[string]any{"truncated": false}
			switch oc2xTool(p.Tool) {
			case "shell":
				metadata["exit"], metadata["status"] = 0, "completed"
			case "question":
				metadata["answers"] = [][]string{{p.Output}}
			}
			state["metadata"] = metadata
		}
		content = append(content, map[string]any{"type": "tool", "executed": false, "id": p.CallID,
			"name": oc2xTool(p.Tool), "state": state, "time": ran})
	}
	out := map[string]any{"type": "assistant", "id": m.ID, "agent": "build", "model": oc2xModel(s),
		"time": times, "content": content}
	switch {
	case m.Error != nil:
		out["error"], out["finish"] = oc2xError(m.Error), "error"
	case m.CompletedMs > 0:
		out["finish"], out["rawFinish"], out["cost"], out["tokens"] = finish, raw, 0, oc2xTokens(1)
	}
	return out
}

// oc2xError is a turn's error: an interrupt, or what the provider answered.
func oc2xError(e *ocError) map[string]any {
	if e.Name == "MessageAbortedError" {
		return map[string]any{"type": "aborted", "message": "Step interrupted"}
	}
	return map[string]any{"type": "provider.invalid-request", "message": e.Message, "status": 400,
		"response": map[string]string{"body": e.Message}}
}

// The comparison with the recordings.

const oc2xRecordings = "../drivers/opencode/testdata/v2"

// oc2xReplays are the scenarios that make the engine do what each recording's
// server did.
var oc2xReplays = map[string]Scenario{
	"text-turn": turns(turn(echo(), says("done ok"), idle())),
	"tool-call": turns(turn(echo(), calls("bash", `{"command":"echo hi","description":"probe"}`), result("hi\n"),
		says("done ok"), idle())),
	"failed-turn": turns(turn(echo(), fails("stub provider refused"))),
	"abort":       turns(turn(echo(), says("w0 "), barrier("never"))),
	"permission-ask": turns(turn(echo(), calls("bash", `{"command":"echo hi","description":"probe"}`),
		asksPermission("bash"), result("hi\n"), says("done ok"), idle())),
	"permission-reject": turns(turn(echo(), calls("bash", `{"command":"echo hi","description":"probe"}`),
		asksPermission("bash"), says("done ok"), idle())),
	"question-form": turns(turn(echo(),
		calls("question", `{"questions":[{"question":"Pick one","header":"H","options":[{"label":"A","description":"a"}]}]}`),
		asksQuestion("Pick one", "A", "B"), result("A"), says("done ok"), idle())),
}

// oc2xHandBuilt are the files of that folder no server answered: they hold a
// sub-task, which no case has.
var oc2xHandBuilt = []string{"subagent", "subagent-failed"}

// What the comparison cannot cover, written out so that nothing goes
// uncompared silently.
var (
	// oc2xNoRecording are the routes served with no recorded answer: their
	// shapes are synthetic, written from what the driver reads.
	oc2xNoRecording = []string{
		"DELETE /api/experimental/session/{id}/instructions/entries/{key}",
		"DELETE /api/session/{id}",
		"GET /api/agent",
		"GET /api/credential",
		"GET /api/info",
		"PATCH /api/session/{id}",
	}
	// oc2xNotServed are the recorded requests the driver never makes, so the
	// fake does not answer them.
	oc2xNotServed = []string{
		"GET /api/session/<ses#1>/form",
		"GET /api/session/<ses#1>/permission",
	}
)

// shapes is, per route and object path, how many objects were seen there and
// what each of their keys held.
type shapes map[string]*shapeObject

type shapeObject struct {
	seen int
	keys map[string]*shapeKey
}

type shapeKey struct {
	seen  int
	types map[string]bool
}

// add walks one answer. An object with a `type` or a `status` is its own kind,
// an object keyed by ids is read as one key, and what the recorder replaced as
// volatile is not looked into.
func (s shapes) add(path string, v any) {
	switch x := v.(type) {
	case []any:
		for _, el := range x {
			s.add(path+"[]", el)
		}
	case map[string]any:
		for _, disc := range []string{"type", "status"} {
			if d, ok := x[disc].(string); ok {
				path += "(" + d + ")"
				break
			}
		}
		o := s[path]
		if o == nil {
			o = &shapeObject{keys: map[string]*shapeKey{}}
			s[path] = o
		}
		o.seen++
		for name, el := range x {
			if strings.HasPrefix(name, "ses_") || strings.HasPrefix(name, "<ses#") {
				name = "*"
			}
			k := o.keys[name]
			if k == nil {
				k = &shapeKey{types: map[string]bool{}}
				o.keys[name] = k
			}
			k.seen++
			switch name {
			case "location", "cursor", "projectID":
				k.types["volatile"] = true
				continue
			}
			k.types[jsonType(el)] = true
			s.add(path+"."+name, el)
		}
	}
}

func jsonType(v any) string {
	switch v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	}
	return "null"
}

// lines is the shapes as sorted text, one key a line.
func (s shapes) lines() []string {
	var out []string
	for path, o := range s {
		for name, k := range o.keys {
			var types []string
			for t := range k.types {
				types = append(types, t)
			}
			slices.Sort(types)
			line := path + "." + name + ": " + strings.Join(types, "|")
			if k.seen < o.seen {
				line += " (not always)"
			}
			out = append(out, line)
		}
	}
	slices.Sort(out)
	return out
}

// TestOpencode2FakeMatchesRecordings replays every recorded 2.6.6 exchange
// against the fake and holds each route's answers to the recorded ones: the same
// status, the same fields and the same types.
func TestOpencode2FakeMatchesRecordings(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(oc2xRecordings, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no recordings at %s: %v", oc2xRecordings, err)
	}
	recorded, faked := shapes{}, shapes{}
	compared, notServed := map[string]bool{}, map[string]bool{}
	var served []string
	replayed := 0
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		scenario, ok := oc2xReplays[name]
		if !ok {
			if !slices.Contains(oc2xHandBuilt, name) {
				t.Errorf("%s is a recording with no replay here", file)
			}
			continue
		}
		replayed++
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var recording struct {
			Steps []struct {
				Method   string          `json:"method"`
				Path     string          `json:"path"`
				Body     json.RawMessage `json:"body"`
				Status   int             `json:"status"`
				Response any             `json:"response"`
			} `json:"steps"`
		}
		if err := json.Unmarshal(raw, &recording); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		dir := t.TempDir()
		e, err := newOcEngine(filepath.Join(dir, "data"), stamp{Dir: dir, Scenario: scenario})
		if err != nil {
			t.Fatal(err)
		}
		mux, patterns := oc2x{}.routes(e)
		served = patterns
		session := ""
		for _, step := range recording.Steps {
			route := step.Method + " " + step.Path
			path := strings.ReplaceAll(step.Path, "<ses#1>", session)
			asks := e.Asks(session)
			for _, placeholder := range []string{"<per#1>", "<frm#1>"} {
				if strings.Contains(path, placeholder) {
					if len(asks) != 1 {
						t.Fatalf("%s: %s: the fake holds %d asks, want 1", name, route, len(asks))
					}
					path = strings.ReplaceAll(path, placeholder, asks[0].ID)
				}
			}
			req := httptest.NewRequest(step.Method, path, strings.NewReader(string(step.Body)))
			_, pattern := mux.Handler(req)
			if pattern == "" {
				notServed[route] = true
				// The turn goes on as it did for the server.
				if step.Method == http.MethodPost && len(asks) == 1 {
					e.Answer(asks[0].ID, "once")
				}
				continue
			}
			compared[pattern] = true
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			if res.Code != step.Status {
				t.Fatalf("%s: %s answered %d, recorded %d: %s", name, route, res.Code, step.Status, res.Body)
			}
			var got any
			if res.Body.Len() > 0 {
				if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
					t.Fatalf("%s: %s: %v", name, route, err)
				}
			}
			recorded.add(pattern+" $", step.Response)
			faked.add(pattern+" $", got)
			if step.Method == http.MethodPost && step.Path == "/api/session" {
				created, _ := got.(map[string]any)
				inner, _ := created["data"].(map[string]any)
				session, _ = inner["id"].(string)
			}
		}
	}
	if replayed != len(oc2xReplays) {
		t.Errorf("replayed %d recordings, want %d", replayed, len(oc2xReplays))
	}

	want, got := recorded.lines(), faked.lines()
	for _, l := range want {
		if !slices.Contains(got, l) {
			t.Errorf("recorded, and not in the fake's answers: %s", l)
		}
	}
	for _, l := range got {
		if !slices.Contains(want, l) {
			t.Errorf("in the fake's answers, and not recorded: %s", l)
		}
	}

	var uncompared []string
	for _, pattern := range served {
		if !compared[pattern] {
			uncompared = append(uncompared, pattern)
		}
	}
	slices.Sort(uncompared)
	var unserved []string
	for route := range notServed {
		unserved = append(unserved, route)
	}
	slices.Sort(unserved)
	t.Logf("served with no recording to compare with: %q", uncompared)
	t.Logf("recorded and not served: %q", unserved)
	if !slices.Equal(uncompared, oc2xNoRecording) {
		t.Errorf("served and not compared: %q, the list says %q", uncompared, oc2xNoRecording)
	}
	if !slices.Equal(unserved, oc2xNotServed) {
		t.Errorf("recorded and not served: %q, the list says %q", unserved, oc2xNotServed)
	}
}
