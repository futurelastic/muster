//go:build unix

package opencode

// What a finished, limited, failed or replaced turn looks like in a real runtime
// (muster #718): the record and the event stream the stop reader is written
// against. It runs a real server of each line against a model in this process:
//
//	FLEET_OPENCODE_INTEGRATION=1 FLEET_OPENCODE_V2_BIN=<2.x> [FLEET_OPENCODE_V1_BIN=<1.x>]
//	MUSTER_RECORD_STOPS=<dir>    writes what was read, as test data

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// stopsStub is the model. The last user message says what it answers: SAY <text>,
// HOLD (an answer that waits for release), TOOL (a shell call that waits for a
// file), BACKGROUND (the same, in the background where the runtime has that),
// CHILD and GRANDCHILD (a sub-task, whose own prompt says HOLD), LIMIT (refused as
// a used-up plan), BUSY (refused as too many requests), REFUSE.
type stopsStub struct {
	*v2Stub
	mu      sync.Mutex
	v1      bool
	release chan struct{}
	limited bool
}

func newStopsStub(t *testing.T, v1 bool) *stopsStub {
	s := &stopsStub{v1: v1, release: make(chan struct{}), limited: true, v2Stub: &v2Stub{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *stopsStub) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tools    json.RawMessage `json:"tools"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	last, toolDone := "", false
	for _, m := range body.Messages {
		switch m.Role {
		case "tool":
			toolDone = true
		case "user":
			toolDone, last = false, v2WireText(m.Content)
		}
	}
	fl := w.(http.Flusher)
	chunk := func(delta map[string]any, finish any) {
		b, _ := json.Marshal(map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		fl.Flush()
	}
	say := func(text string) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunk(map[string]any{"role": "assistant", "content": text}, nil)
		chunk(map[string]any{}, "stop")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}
	call := func(name string, args map[string]any) {
		w.Header().Set("Content-Type", "text/event-stream")
		a, _ := json.Marshal(args)
		chunk(map[string]any{"role": "assistant", "content": "working", "tool_calls": []any{map[string]any{
			"index": 0, "id": fmt.Sprintf("call_%d", time.Now().UnixNano()), "type": "function",
			"function": map[string]any{"name": name, "arguments": string(a)}}}}, nil)
		chunk(map[string]any{}, "tool_calls")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}
	if os.Getenv("MUSTER_STOPS_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "stub v1=%v tools=%d done=%v last=%q\n", s.v1, len(body.Tools), toolDone, last)
	}
	if len(body.Tools) < 5 { // the runtime asks for a title
		say("a title")
		return
	}
	s.mu.Lock()
	release, limited := s.release, s.limited
	s.mu.Unlock()
	shell, task := wire2ToolShell, wire2ToolSubagent
	if s.v1 {
		shell, task = wire2ToolBash, wire2ToolTask
	}
	sub := func(prompt string) {
		args := map[string]any{"description": "a child", "prompt": prompt, "subagent_type": "general"}
		if !s.v1 {
			args = map[string]any{"description": "a child", "prompt": prompt, "agent": "general"}
		}
		call(task, args)
	}
	switch {
	case toolDone:
		say("after the tool")
	case strings.Contains(last, "GRANDCHILD"):
		sub("CHILD of a child")
	case strings.Contains(last, "CHILD"):
		sub("HOLD")
	case strings.Contains(last, "HOLD"):
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		say("held answer")
	case strings.Contains(last, "BACKGROUND"):
		call(shell, map[string]any{"command": "while [ ! -e release ]; do sleep 0.1; done", "description": "a helper", "background": true})
	case strings.Contains(last, "TOOL"):
		call(shell, map[string]any{"command": "while [ ! -e release ]; do sleep 0.1; done", "description": "a helper"})
	case strings.Contains(last, "LIMIT") && limited:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"The usage limit has been reached","type":"usage_limit_reached","code":"rate_limit_exceeded"}}`)
	case strings.Contains(last, "BUSY") && limited:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"Too many requests","type":"rate_limit_error","code":"rate_limit"}}`)
	case strings.Contains(last, "REFUSE"):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"stand-in refusal","type":"invalid_request_error","code":"bad"}}`)
	default:
		say("answer to " + strings.TrimSpace(last))
	}
}

func (s *stopsStub) letGo() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.release)
	s.release = make(chan struct{})
}

type stopsServer struct {
	*v2Runtime
	line string
	stub *stopsStub
	sid  string
}

func eachStopsLine(t *testing.T, run func(t *testing.T, r *stopsServer)) {
	v1, v2 := integrationRuntimes(t)
	for _, line := range []struct{ name, bin string }{{"1x", v1}, {"2x", v2}} {
		t.Run(line.name, func(t *testing.T) {
			if line.bin == "" {
				t.Skip("no binary for this line")
			}
			t.Parallel()
			stub := newStopsStub(t, line.name == "1x")
			r := startV2(t, stub.v2Stub, v2Opts{bin: v2ResolveBin(t, line.bin), v1: stub.v1,
				// As the driver starts it: without these a start can freeze (docs/adr/575).
				env: map[string]string{"OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER": "1", "OPENCODE_DISABLE_FILEWATCHER": "1"}, config: map[string]any{
					"permission": map[string]any{"bash": "allow", "task": "allow"}}})
			if _, ok := r.ready(90 * time.Second); !ok {
				t.Fatalf("the server did not become ready:\n%s", readLog(r.log))
			}
			if stub.v1 {
				// In a home it has never used, 1.x stops answering for about a minute,
				// some seconds after it starts, whatever it is asked and however much
				// memory there is. A second start in the same home does not.
				r.client.Timeout = 2 * time.Minute
				for start := time.Now(); time.Since(start) < 20*time.Second; time.Sleep(500 * time.Millisecond) {
					asked := time.Now()
					if r.must("GET", "/session/status", nil); time.Since(asked) > 10*time.Second {
						break
					}
				}
			}
			s := &stopsServer{v2Runtime: r, line: line.name, stub: stub}
			body := map[string]any{"title": "stops"}
			path := "/session?directory=" + r.work
			if !stub.v1 {
				path, body["location"] = "/api/session", map[string]any{"directory": r.work}
			}
			created := r.must("POST", path, body)
			s.sid, _ = jsonGet(created, "id").(string)
			if s.sid == "" {
				s.sid, _ = jsonGet(created, "data", "id").(string)
			}
			run(t, s)
		})
	}
}

func (s *stopsServer) prompt(text string, wait bool) {
	s.t.Helper()
	if s.stub.v1 {
		s.must("POST", "/session/"+s.sid+"/prompt_async", map[string]any{"noReply": wait, "parts": []any{map[string]any{"type": "text", "text": text}}})
		return
	}
	body := map[string]any{"text": text}
	if wait {
		body["resume"] = false
	}
	s.must("POST", "/api/session/"+s.sid+"/prompt", body)
}

func (s *stopsServer) messages(sid string) string {
	path := "/session/" + sid + "/message"
	if !s.stub.v1 {
		path = "/api/session/" + sid + "/message?limit=200"
	}
	return string(s.must("GET", path, nil))
}

func (s *stopsServer) status() string {
	path := "/session/status"
	if !s.stub.v1 {
		path = "/api/session/active"
	}
	return string(s.must("GET", path, nil))
}

func (s *stopsServer) until(what string, ok func() bool) {
	s.t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	s.t.Fatalf("timed out waiting: %s\n%s\n%s", what, s.status(), s.messages(s.sid))
}

func (s *stopsServer) holds(text string) {
	s.t.Helper()
	s.until(text, func() bool { return strings.Contains(s.messages(s.sid), text) })
}

func (s *stopsServer) quiet() {
	s.t.Helper()
	s.until("idle", func() bool { return !strings.Contains(s.status(), s.sid) })
}

func (s *stopsServer) free() {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.work, "release"), nil, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// keep records the message list as the runtime answered it, and the status map.
func (s *stopsServer) keep(name string) {
	s.t.Helper()
	msgs, status := s.messages(s.sid), s.status()
	s.t.Logf("%s %s status=%s", s.line, name, status)
	dir := os.Getenv("MUSTER_RECORD_STOPS")
	if dir == "" {
		return
	}
	clean := strings.NewReplacer(s.dir, "/scratch", strings.TrimPrefix(s.dir, "/"), "scratch")
	var v any
	if err := json.Unmarshal([]byte(clean.Replace(fmt.Sprintf(`{"status":%s,"messages":%s}`, status, msgs))), &v); err != nil {
		s.t.Fatal(err)
	}
	b, _ := json.MarshalIndent(v, "", " ")
	if err := os.WriteFile(filepath.Join(dir, s.line+"-"+name+".json"), append(b, '\n'), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// stopsWatch reads one message's turn through the real driver, as the service does:
// pass after pass, from before the message is sent.
type stopsWatch struct {
	s    *stopsServer
	stop chan struct{}
	done chan struct{}
	mu   sync.Mutex
	said []string // each answer that differs from the one before
}

func (s *stopsServer) watch(number int, own ...int) *stopsWatch {
	s.t.Helper()
	opts := []Option{WithBaseURL(s.base), WithCredential(v2User, v2Password), withStatusTTL(0, 0)}
	if !s.stub.v1 {
		opts = append(opts, withSharedWire2())
	}
	d, err := New(context.Background(), "test-machine", opts...)
	if err != nil {
		s.t.Fatal(err)
	}
	d.mu.Lock()
	d.seen[s.sid] = knownSession{srv: d.shared}
	d.mu.Unlock()
	w := &stopsWatch{s: s, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		ask := driver.StopWatch{Number: number, Own: append(own, number)}
		for {
			got, err := d.StopPoll(context.Background(), fleet.SessionRef{ID: s.sid}, "", []driver.StopWatch{ask})
			said := fmt.Sprint(err)
			if err == nil {
				ask.Scan, said = got[0].Scan, stopSaid(got[0])
			}
			w.mu.Lock()
			if n := len(w.said); n == 0 || w.said[n-1] != said {
				w.said = append(w.said, said)
			}
			w.mu.Unlock()
			select {
			case <-w.stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	s.t.Cleanup(func() {
		close(w.stop)
		<-w.done
		d.stopNextTurn()
		d.stopFeeds()
	})
	return w
}

// says waits for the driver to say what starts with want, which nothing that says
// the turn is over may come before.
func (w *stopsWatch) says(want string) {
	w.s.t.Helper()
	var all []string
	w.s.until("the driver says "+want, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		all = append([]string(nil), w.said...)
		return strings.HasPrefix(all[len(all)-1], want)
	})
	w.s.t.Logf("%s: %q", w.s.line, all)
	for _, said := range all[:len(all)-1] {
		if strings.HasPrefix(said, "finished") || strings.HasPrefix(said, "failed") {
			w.s.t.Fatalf("it said the turn was over too early: %q", all)
		}
	}
}

func TestIntegrationStops_TwoSenders(t *testing.T) {
	eachStopsLine(t, func(t *testing.T, s *stopsServer) {
		s.prompt("[from #1: alice]\nSAY one", false)
		s.holds("SAY one\"")
		s.until("answered", func() bool { return strings.Contains(s.messages(s.sid), "answer to") })
		s.quiet()
		s.prompt("[from #2: carol]\nTOOL", false)
		s.free()
		s.until("answered", func() bool { return strings.Contains(s.messages(s.sid), "after the tool") })
		s.quiet()
		s.keep("two-senders")
	})
}

func TestIntegrationStops_AbsorbedMidTurn(t *testing.T) {
	eachStopsLine(t, func(t *testing.T, s *stopsServer) {
		s.prompt("[from #1: alice]\nTOOL", false)
		s.holds("a helper")
		s.prompt("[from #2: carol]\nSAY two", true)
		time.Sleep(time.Second)
		s.free()
		s.until("answered", func() bool { return strings.Contains(s.messages(s.sid), "answer to") })
		s.quiet()
		s.keep("absorbed-waiting")
	})
}

func TestIntegrationStops_PromptedMidTurn(t *testing.T) {
	eachStopsLine(t, func(t *testing.T, s *stopsServer) {
		s.prompt("[from #1: alice]\nTOOL", false)
		s.holds("a helper")
		s.prompt("[from #2: carol]\nSAY two", false)
		time.Sleep(time.Second)
		s.free()
		s.until("answered", func() bool { return strings.Contains(s.messages(s.sid), "answer to") })
		s.quiet()
		s.keep("prompted-mid-turn")
	})
}

func TestIntegrationStops_PromptedInTheFinalAnswer(t *testing.T) {
	eachStopsLine(t, func(t *testing.T, s *stopsServer) {
		one, two := s.watch(1), s.watch(2)
		s.prompt("[from #1: alice]\nHOLD", false)
		time.Sleep(3 * time.Second)
		s.prompt("[from #2: carol]\nSAY two", false)
		time.Sleep(time.Second)
		s.stub.letGo()
		s.until("answered", func() bool { return strings.Contains(s.messages(s.sid), "answer to") })
		s.quiet()
		s.keep("prompted-in-final")
		one.says("finished: held answer")
		two.says("finished: answer to [from #2: carol]")
	})
}

func TestIntegrationStops_WaitingThenPrompt(t *testing.T) {
	eachStopsLine(t, func(t *testing.T, s *stopsServer) {
		s.prompt("SAY first", false)
		s.until("answered", func() bool { return strings.Contains(s.messages(s.sid), "answer to") })
		s.quiet()
		s.prompt("[from #2: carol]\nnews", true)
		s.prompt("[from #1: alice]\nSAY two", false)
		s.until("answered", func() bool { return strings.Count(s.messages(s.sid), "answer to") == 2 })
		s.quiet()
		s.keep("waiting-then-prompt")
	})
}

func TestIntegrationStops_Children(t *testing.T) {
	for _, prompt := range []string{"CHILD", "GRANDCHILD"} {
		t.Run(prompt, func(t *testing.T) {
			eachStopsLine(t, func(t *testing.T, s *stopsServer) {
				one := s.watch(1)
				s.prompt("[from #1: alice]\n"+prompt, false)
				s.holds("a child")
				time.Sleep(4 * time.Second)
				s.keep(strings.ToLower(prompt) + "-running")
				s.stub.letGo()
				time.Sleep(4 * time.Second)
				s.quiet()
				s.keep(strings.ToLower(prompt) + "-done")
				if s.stub.v1 {
					one.says("finished: after the tool")
				} else {
					one.says("finished: answer to <background-result")
				}
			})
		})
	}
}

func TestIntegrationStops_BackgroundShell(t *testing.T) {
	eachStopsLine(t, func(t *testing.T, s *stopsServer) {
		one := s.watch(1)
		s.prompt("[from #1: alice]\nBACKGROUND", false)
		s.holds("a helper")
		time.Sleep(3 * time.Second)
		s.keep("background-shell-running")
		one.says("running")
		s.free()
		time.Sleep(3 * time.Second)
		s.keep("background-shell-done")
		if s.stub.v1 {
			one.says("finished: after the tool")
		} else {
			one.says("finished: answer to <background-result")
		}
	})
}

// What becomes of a background shell when the turn that started it is over and the
// session is interrupted, and when the server itself is started again.
func TestIntegrationStops_BackgroundShellCutOff(t *testing.T) {
	eachStopsLine(t, func(t *testing.T, s *stopsServer) {
		if s.stub.v1 {
			t.Skip("this line has no background shell")
		}
		s.prompt("[from #1: alice]\nBACKGROUND", false)
		s.holds("after the tool")
		s.quiet()
		s.must("POST", "/api/session/"+s.sid+"/interrupt", nil)
		time.Sleep(2 * time.Second)
		s.keep("background-shell-interrupted")
		s.stop()
		s.v2Runtime = startV2(t, s.stub.v2Stub, v2Opts{bin: s.opts.bin, home: s.dir, env: s.opts.env, config: s.opts.config})
		if _, ok := s.ready(90 * time.Second); !ok {
			t.Fatalf("the server did not become ready again:\n%s", readLog(s.log))
		}
		s.messages(s.sid)
		time.Sleep(3 * time.Second)
		s.keep("background-shell-restarted")
		s.prompt("[from #2: carol]\nSAY two", false)
		s.until("answered", func() bool { return strings.Contains(s.messages(s.sid), "answer to") })
		s.quiet()
		s.keep("background-shell-restarted-then-new")
	})
}

func TestIntegrationStops_Limit(t *testing.T) { stopsRefused(t, "LIMIT", "limit") }

// The same status without the words of a used-up plan.
func TestIntegrationStops_TooManyRequests(t *testing.T) { stopsRefused(t, "BUSY", "busy") }

func stopsRefused(t *testing.T, prompt, name string) {
	eachStopsLine(t, func(t *testing.T, s *stopsServer) {
		ev := s.subscribe()
		one := s.watch(1)
		s.prompt("[from #1: alice]\n"+prompt, false)
		ev.waitFor(0, 60*time.Second, func(e v2Event) bool {
			raw := string(e.data)
			return strings.Contains(raw, `"attempt":3`) || strings.Contains(raw, "provider.quota")
		})
		for _, e := range ev.snapshot() {
			if strings.Contains(string(e.data), "retry") {
				t.Logf("%s %s %s", s.line, e.typ, truncate(e.data, 600))
			}
		}
		s.keep(name)
		one.says("usage_limit, limited")
		abort := "/session/" + s.sid + "/abort"
		if !s.stub.v1 {
			abort = "/api/session/" + s.sid + "/interrupt"
		}
		s.must("POST", abort, nil)
		s.quiet()
		s.keep(name + "-aborted")
		s.stub.mu.Lock()
		s.stub.limited = false
		s.stub.mu.Unlock()
		s.prompt("continue", false)
		s.until("answered", func() bool { return strings.Contains(s.messages(s.sid), "answer to") })
		s.quiet()
		s.keep(name + "-resumed")
		one.says("finished, limited: answer to continue")
	})
}

func TestIntegrationStops_FailedAndInterrupted(t *testing.T) {
	eachStopsLine(t, func(t *testing.T, s *stopsServer) {
		one, two := s.watch(1), s.watch(2)
		s.prompt("[from #1: alice]\nREFUSE", false)
		s.until("the refusal", func() bool { return strings.Contains(s.messages(s.sid), "stand-in refusal") })
		s.quiet()
		s.keep("failed")
		s.prompt("[from #2: alice]\nTOOL", false)
		s.holds("a helper")
		abort := "/session/" + s.sid + "/abort"
		if !s.stub.v1 {
			abort = "/api/session/" + s.sid + "/interrupt"
		}
		s.must("POST", abort, nil)
		s.quiet()
		s.keep("interrupted")
		one.says("failed")
		two.says("failed")
	})
}
