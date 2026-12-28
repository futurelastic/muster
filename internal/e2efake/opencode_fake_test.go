//go:build !windows

package e2efake

// The 1.x wire: the unwrapped `/session…` routes of opencode 1.19.6 and its
// {info, parts} record, over the scripted engine. No event route: the drivers
// under test are read, never streamed.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
)

func init() { registerOpencode("opencode-1x", oc1x{}) }

type oc1x struct{}

func (oc1x) Version() string { return "1.19.6" }

func (oc1x) Handler(e *ocEngine) http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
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
	mux.HandleFunc("GET /session", func(w http.ResponseWriter, r *http.Request) {
		out := []any{}
		for _, s := range e.Sessions() {
			out = append(out, oc1xSession(s))
		}
		reply(w, out)
	})
	mux.HandleFunc("POST /session", func(w http.ResponseWriter, r *http.Request) {
		extra := map[string]json.RawMessage{}
		if err := json.NewDecoder(r.Body).Decode(&extra); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply(w, oc1xSession(e.Create(r.URL.Query().Get("directory"), extra)))
	})
	mux.HandleFunc("GET /session/status", func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{}
		for _, s := range e.Sessions() {
			if e.Busy(s.ID) {
				out[s.ID] = map[string]string{"type": "busy"}
			}
		}
		reply(w, out)
	})
	mux.HandleFunc("GET /session/{id}", known(func(w http.ResponseWriter, _ *http.Request, s ocSession) {
		reply(w, oc1xSession(s))
	}))
	mux.HandleFunc("DELETE /session/{id}", known(func(w http.ResponseWriter, _ *http.Request, s ocSession) {
		reply(w, e.Delete(s.ID))
	}))
	// The list is the TAIL of the record, oldest first.
	mux.HandleFunc("GET /session/{id}/message", known(func(w http.ResponseWriter, r *http.Request, s ocSession) {
		msgs := e.Messages(s.ID)
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n >= 0 && n < len(msgs) {
			msgs = msgs[len(msgs)-n:]
		}
		out := []any{}
		for _, m := range msgs {
			out = append(out, oc1xMessage(s.ID, m))
		}
		reply(w, out)
	}))
	mux.HandleFunc("GET /session/{id}/message/{message}", known(func(w http.ResponseWriter, r *http.Request, s ocSession) {
		for _, m := range e.Messages(s.ID) {
			if m.ID == r.PathValue("message") {
				reply(w, oc1xMessage(s.ID, m))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	mux.HandleFunc("POST /session/{id}/prompt_async", known(func(w http.ResponseWriter, r *http.Request, s ocSession) {
		var body json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, ok := e.Prompt(s.ID, body); !ok {
			http.Error(w, "the session is busy", http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /session/{id}/abort", known(func(w http.ResponseWriter, _ *http.Request, s ocSession) {
		reply(w, e.Interrupt(s.ID))
	}))
	mux.HandleFunc("GET /permission", func(w http.ResponseWriter, _ *http.Request) {
		out := []any{}
		for _, a := range e.Asks("") {
			if a.Kind == askPermission {
				out = append(out, map[string]any{"id": a.ID, "sessionID": a.Session, "permission": a.Tool,
					"patterns": []string{"make build"}})
			}
		}
		reply(w, out)
	})
	mux.HandleFunc("GET /question", func(w http.ResponseWriter, _ *http.Request) {
		out := []any{}
		for _, a := range e.Asks("") {
			if a.Kind == askQuestion {
				opts := []any{}
				for _, o := range a.Options {
					opts = append(opts, map[string]string{"label": o, "description": o})
				}
				out = append(out, map[string]any{"id": a.ID, "sessionID": a.Session,
					"questions": []any{map[string]any{"question": a.Title, "options": opts}}})
			}
		}
		reply(w, out)
	})
	mux.HandleFunc("POST /question/{id}/reply", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Answers [][]string `json:"answers"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Answers) != 1 || len(body.Answers[0]) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !e.AnswerQuestion(r.PathValue("id"), body.Answers[0][0]) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reply(w, true)
	})
	mux.HandleFunc("POST /permission/{id}/reply", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reply string `json:"reply"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.Reply {
		case "once", "always", "reject":
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !e.Answer(r.PathValue("id"), body.Reply) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reply(w, true)
	})
	return mux
}

func oc1xSession(s ocSession) map[string]any {
	out := map[string]any{"title": "New session"}
	for k, v := range s.Extra {
		out[k] = v
	}
	out["id"], out["directory"] = s.ID, s.Dir
	out["time"] = map[string]int64{"created": s.CreatedMs, "updated": s.CreatedMs}
	return out
}

func oc1xMessage(session string, m ocMessage) map[string]any {
	times := map[string]int64{"created": m.CreatedMs}
	if m.CompletedMs > 0 {
		times["completed"] = m.CompletedMs
	}
	info := map[string]any{"id": m.ID, "sessionID": session, "role": m.Role, "time": times}
	parts := []any{}
	// part adds the fields every part carries to one part's own.
	part := func(own map[string]any) {
		own["id"] = fmt.Sprintf("prt_%s_%d", m.ID, len(parts))
		own["messageID"], own["sessionID"] = m.ID, session
		parts = append(parts, own)
	}
	if m.Role == "user" {
		// The posted parts come back as they came, unknown fields and all.
		var posted struct {
			Parts []map[string]any `json:"parts"`
		}
		_ = json.Unmarshal(m.Posted, &posted)
		for _, p := range posted.Parts {
			part(p)
		}
		return map[string]any{"info": info, "parts": parts}
	}
	info["modelID"], info["providerID"] = "fake-model", "fake"
	if m.Error != nil {
		info["error"] = map[string]any{"name": m.Error.Name, "data": map[string]any{"message": m.Error.Message}}
	}
	for _, p := range m.Parts {
		window := map[string]int64{"start": m.CreatedMs}
		if m.CompletedMs > 0 {
			window["end"] = m.CompletedMs
		}
		if p.Kind == "text" {
			part(map[string]any{"type": "text", "text": p.Text, "time": window})
			continue
		}
		state := map[string]any{"status": p.Status, "input": p.Input, "time": window}
		if p.Status == "completed" {
			state["output"] = p.Output
		}
		part(map[string]any{"type": "tool", "callID": p.CallID, "tool": p.Tool, "state": state})
	}
	return map[string]any{"info": info, "parts": parts}
}
