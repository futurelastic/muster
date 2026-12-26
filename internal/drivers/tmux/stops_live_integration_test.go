//go:build !windows

package tmux

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// muster #718 on the real engine, against a stand-in model on loopback: no
// account and no spend. It needs a multiplexer (FLEET_TMUX_INTEGRATION=1) and the
// engine's binary (MUSTER_LIVE_CLAUDE=<path>). MUSTER_RECORD_STOPS=<dir> also
// writes each conversation and its stop records there: that is how testdata/stops
// was made.

// stopsModel answers each request of the session's own turns with the next step of
// a script. A sub-agent's request is told by its prompt, and any other request
// (a title) has no tools.
type stopsModel struct {
	mu     sync.Mutex
	steps  []modelStep
	served int
	child  chan struct{} // what a sub-agent's answer waits for
	bodies []string
}

// modelStep is one answer: text, tool calls or a failed request. gate, when set, is
// waited for after the text has started; reached is closed once it is asked.
type modelStep struct {
	text    string
	tools   []modelTool
	status  int
	gate    chan struct{}
	reached chan struct{}
}

type modelTool struct {
	name  string
	input map[string]any
}

const childPrompt = "LIVE-CHILD"

func (m *stopsModel) script(steps ...modelStep) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steps = append(m.steps, steps...)
}

func (m *stopsModel) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.served
}

func (m *stopsModel) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.NotFound(w, req)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(req.Body, 16<<20))
	if strings.Contains(req.URL.Path, "count_tokens") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":1}`)
		return
	}
	var ask struct {
		Model    string            `json:"model"`
		Stream   bool              `json:"stream"`
		Tools    []json.RawMessage `json:"tools"`
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &ask)
	step := modelStep{text: "ok"}
	switch {
	case len(ask.Tools) == 0:
	case len(ask.Messages) > 0 && bytes.Contains(ask.Messages[0].Content, []byte(childPrompt)) &&
		!bytes.Contains(ask.Messages[0].Content, []byte("[from #")):
		step.text = "the child is done"
		step.gate = m.child
	default:
		m.mu.Lock()
		m.bodies = append(m.bodies, string(body))
		if len(m.steps) > 0 {
			step, m.steps = m.steps[0], m.steps[1:]
		} else {
			step.text = "unscripted"
		}
		m.served++
		m.mu.Unlock()
	}
	if step.status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(step.status)
		kind := "api_error"
		if step.status == http.StatusTooManyRequests {
			kind = "rate_limit_error"
		}
		_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":%q,"message":"stand-in refusal"}}`, kind)
		return
	}
	m.stream(w, req, ask.Model, step)
}

func (m *stopsModel) stream(w http.ResponseWriter, req *http.Request, model string, step modelStep) {
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(ev map[string]any) {
		raw, _ := json.Marshal(ev)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], raw)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	id := "msg_" + randomNonce()[:12]
	send(map[string]any{"type": "message_start", "message": map[string]any{"id": id, "type": "message", "role": "assistant",
		"model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}})
	n := 0
	wait := func() {
		if step.reached != nil {
			close(step.reached)
		}
		if step.gate != nil {
			select {
			case <-step.gate:
			case <-req.Context().Done():
			}
		}
	}
	if step.text == "" {
		wait()
	}
	if step.text != "" {
		send(map[string]any{"type": "content_block_start", "index": n, "content_block": map[string]any{"type": "text", "text": ""}})
		send(map[string]any{"type": "content_block_delta", "index": n, "delta": map[string]any{"type": "text_delta", "text": step.text}})
		wait()
		send(map[string]any{"type": "content_block_stop", "index": n})
		n++
	}
	reason := "end_turn"
	for _, tool := range step.tools {
		reason = "tool_use"
		input, _ := json.Marshal(tool.input)
		send(map[string]any{"type": "content_block_start", "index": n, "content_block": map[string]any{"type": "tool_use",
			"id": "toolu_" + randomNonce()[:12], "name": tool.name, "input": map[string]any{}}})
		send(map[string]any{"type": "content_block_delta", "index": n, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
		send(map[string]any{"type": "content_block_stop", "index": n})
		n++
	}
	send(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": reason, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": 1}})
	send(map[string]any{"type": "message_stop"})
}

// stopsRig is one session of the real engine, started by the real driver on a
// scratch multiplexer server, with a home of its own.
type stopsRig struct {
	t     *testing.T
	w     *compatWorld
	d     *Driver
	model *stopsModel
	ref   fleet.SessionRef
	home  string
}

func newStopsRig(t *testing.T, settings map[string]any) *stopsRig {
	t.Helper()
	engine := os.Getenv("MUSTER_LIVE_CLAUDE")
	if os.Getenv("FLEET_TMUX_INTEGRATION") != "1" || engine == "" {
		t.Skip("set FLEET_TMUX_INTEGRATION=1 and MUSTER_LIVE_CLAUDE to run the real engine")
	}
	engine, err := filepath.EvalSymlinks(engine)
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "muster")
	if out, err := exec.Command("go", "build", "-o", exe, "github.com/futurelastic/muster/cmd/muster").CombinedOutput(); err != nil {
		t.Fatalf("building the hook's binary: %v\n%s", err, out)
	}
	model := &stopsModel{child: make(chan struct{})}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: model, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	// The driver puts the session's settings right after the program's name, so the
	// environment goes into a program of its own, which becomes the engine.
	launcher := filepath.Join(t.TempDir(), "engine")
	h := harnessFor(t, launcher)
	home := h.getenv("HOME")
	script := "#!/bin/sh\n"
	for _, kv := range [][2]string{{"HOME", home}, {"CLAUDE_CONFIG_DIR", home}, {"ANTHROPIC_BASE_URL", "http://" + l.Addr().String()},
		{"ANTHROPIC_API_KEY", compatPermKey}, {"NO_PROXY", "127.0.0.1"}, {"DISABLE_TELEMETRY", "1"}, {"DISABLE_ERROR_REPORTING", "1"},
		{"CLAUDE_CODE_MAX_RETRIES", "0"}, {"SHELL", "/bin/sh"}} {
		script += "export " + kv[0] + "=" + shQuote(kv[1]) + "\n"
	}
	if err := os.WriteFile(launcher, []byte(script+"exec "+shQuote(engine)+` "$@"`+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	inner := h.getenv
	h.getenv = func(name string) string {
		switch name {
		case "FLEET_TRUST_STATE_PATH":
			return filepath.Join(home, ".claude.json")
		case "SHELL":
			return "/bin/sh"
		}
		return inner(name)
	}
	ctx := context.Background()
	if err := h.startWorld(ctx); err != nil {
		t.Fatal(err)
	}
	w := h.world
	seed, _ := json.Marshal(map[string]any{
		"hasCompletedOnboarding": true,
		"projects":               map[string]any{w.dirs["p"]: map[string]any{"hasTrustDialogAccepted": true}},
		"customApiKeyResponses":  map[string]any{"approved": []string{compatPermKey}},
	})
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), seed, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range []Option{WithState(st), WithNextTurnHook(exe)} {
		opt(w.d)
	}

	r := &stopsRig{t: t, w: w, d: w.d, home: home, model: model}
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	r.ref, err = w.create(ctx, "stops", "p", func(sp *fleet.SessionSpec) {
		sp.PermissionMode = fleet.PermissionModeBypass
		if settings != nil {
			sp.Settings = raw
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if shot, ok := w.waitShot(ctx, r.ref, compatBootWait, compatReady); !ok {
		t.Fatalf("the session never showed a composer:\n%s", shot.plain())
	}
	r.until("the hooks have run", func() bool { return r.box().Ready() })
	return r
}

func (r *stopsRig) until(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	shot := r.w.shoot(context.Background(), r.ref)
	r.t.Fatalf("timed out waiting: %s\n%s\n%s", what, shot.plain(), r.transcript())
}

func (r *stopsRig) box() spoolView { return spoolView{r} }

// spoolView finds the session's directory each time: it exists only once the
// create has made it.
type spoolView struct{ r *stopsRig }

func (v spoolView) target() (driver.NextTurnTarget, string) {
	target, reason, err := v.r.d.NextTurnCheck(context.Background(), v.r.ref)
	if err != nil {
		return target, err.Error()
	}
	return target, reason
}

func (v spoolView) Ready() bool { _, reason := v.target(); return reason == "" }

func (v spoolView) stops() []byte {
	target, _ := v.target()
	s, _, _ := v.r.d.nextTurnSpool(target.Instance)
	raw, _ := os.ReadFile(filepath.Join(s.Box(), "stops"))
	return raw
}

func (r *stopsRig) transcripts() []string {
	files, _ := filepath.Glob(filepath.Join(r.home, "projects", "*", "*.jsonl"))
	return files
}

func (r *stopsRig) transcript() string {
	var b strings.Builder
	for _, f := range r.transcripts() {
		raw, _ := os.ReadFile(f)
		b.Write(raw)
	}
	return b.String()
}

func (r *stopsRig) send(text string) {
	r.t.Helper()
	receipt, err := r.d.Send(context.Background(), compatRequest, r.ref, text, driver.SendOptions{Submit: true})
	if err != nil || !receipt.Outcome.Accepted() {
		r.t.Fatalf("send %q = %+v, %v", text, receipt, err)
	}
}

func (r *stopsRig) key(keys ...string) {
	r.t.Helper()
	row, ok := r.w.paneOf(context.Background(), r.ref)
	if !ok {
		r.t.Fatal("the session is gone")
	}
	if out, err := r.w.tmux(context.Background(), append([]string{"send-keys", "-t", row.paneID}, keys...)...); err != nil {
		r.t.Fatalf("send-keys: %v: %s", err, out)
	}
}

// typed is what a person at the keyboard does.
func (r *stopsRig) typed(text string) {
	r.t.Helper()
	r.key("-l", text)
	time.Sleep(300 * time.Millisecond)
	r.key("C-m")
}

// ended waits for n ends of a turn.
func (r *stopsRig) ended(n int) {
	r.t.Helper()
	r.until(fmt.Sprintf("%d stop records", n), func() bool {
		var recs []json.RawMessage
		_ = json.Unmarshal(r.box().stops(), &recs)
		return len(recs) >= n
	})
}

// keep writes the conversation down when the run records.
func (r *stopsRig) keep(name string) {
	r.t.Helper()
	time.Sleep(500 * time.Millisecond)
	dir := os.Getenv("MUSTER_RECORD_STOPS")
	if dir == "" {
		return
	}
	for i, f := range r.transcripts() {
		raw, err := os.ReadFile(f)
		if err != nil {
			r.t.Fatal(err)
		}
		suffix := ""
		if i > 0 {
			suffix = fmt.Sprintf("-%d", i+1)
		}
		if os.Getenv("MUSTER_RECORD_RAW") != "" {
			if err := os.WriteFile(filepath.Join(dir, name+suffix+".raw.jsonl"), raw, 0o600); err != nil {
				r.t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, name+suffix+".jsonl"), trimRecord(raw), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, name+".stops.json"), r.box().stops(), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// trimRecord keeps the rows a turn is read from, and of those the fields that say
// what they are. The rest is the engine's own prompt and the machine it ran on.
func trimRecord(raw []byte) []byte {
	var out bytes.Buffer
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var row map[string]any
		if json.Unmarshal(line, &row) != nil {
			continue
		}
		kept := map[string]any{}
		for _, k := range []string{"type", "subtype", "timestamp", "isMeta", "isSidechain", "isApiErrorMessage", "error",
			"apiErrorStatus", "origin", "promptSource", "turnOrigin", "isCompactSummary", "isVisibleInTranscriptOnly"} {
			if v, ok := row[k]; ok {
				kept[k] = v
			}
		}
		switch row["type"] {
		case "user", "assistant":
			msg, _ := row["message"].(map[string]any)
			m := map[string]any{}
			for _, k := range []string{"id", "role", "model", "stop_reason", "content"} {
				if v, ok := msg[k]; ok {
					m[k] = v
				}
			}
			kept["message"] = m
		case "attachment":
			att, _ := row["attachment"].(map[string]any)
			if att["type"] != "queued_command" {
				continue
			}
			kept["attachment"] = att
		case "system":
			if row["subtype"] != "turn_duration" && row["subtype"] != "api_error" && row["subtype"] != "compact_boundary" {
				continue
			}
		default:
			continue
		}
		b, _ := json.Marshal(kept)
		out.Write(b)
		out.WriteByte('\n')
	}
	return scratchPath.ReplaceAll(out.Bytes(), []byte("/scratch"))
}

// scratchPath is where a run kept its files: different every time, and nothing a
// turn is read from.
var scratchPath = regexp.MustCompile(`/tmp/[^\s'"<\\]+`)

func bash(command string, background bool) modelTool {
	in := map[string]any{"command": command, "description": "a helper"}
	if background {
		in["run_in_background"] = true
	}
	return modelTool{name: "Bash", input: in}
}

// liveWatch reads one message's turn through the driver, as the service does.
type liveWatch struct {
	r     *stopsRig
	check driver.StopCheck
	w     driver.StopWatch
}

// watch is to be called before the message with number is sent.
func (r *stopsRig) watch(number int, own ...int) *liveWatch {
	r.t.Helper()
	check, cannot, err := r.d.StopCheck(context.Background(), r.ref)
	if err != nil || cannot != "" {
		r.t.Fatalf("check = %q, %v", cannot, err)
	}
	return &liveWatch{r: r, check: check, w: driver.StopWatch{Number: number, Own: append(own, number), Scan: check.Scan}}
}

func (w *liveWatch) poll() string {
	w.r.t.Helper()
	got, err := w.r.d.StopPoll(context.Background(), w.r.ref, w.check.Instance, []driver.StopWatch{w.w})
	if err != nil || len(got) != 1 {
		w.r.t.Fatalf("poll = %+v, %v", got, err)
	}
	w.w.Scan = got[0].Scan
	return said(got[0])
}

// says polls until the driver says want, and fails on a `finished` that is not it.
func (w *liveWatch) says(want string) {
	w.r.t.Helper()
	last := ""
	w.r.until("the driver says "+want, func() bool {
		if got := w.poll(); got != last {
			w.r.t.Logf("#%d: %s", w.w.Number, got)
			last = got
		}
		if strings.HasPrefix(last, "finished") && last != want {
			w.r.t.Fatalf("#%d is %s, want %s", w.w.Number, last, want)
		}
		return last == want
	})
}

func TestLiveStops_Plain(t *testing.T) {
	r := newStopsRig(t, nil)
	one, two := r.watch(1), r.watch(2)
	r.model.script(modelStep{text: "first answer"}, modelStep{text: "second answer"})
	r.send("[from #1: alice]\ndo this")
	r.ended(1)
	one.says("finished: first answer")
	r.send("[from #2: carol]\nand that")
	r.ended(2)
	r.keep("two-senders")
	two.says("finished: second answer")

	r.model.script(modelStep{text: "third answer"})
	three := r.watch(3)
	r.send("[from #3: carol]\n" + strings.Repeat("a long message, line by line\n", 100))
	three.says("finished: third answer")
}

func TestLiveStops_LaterTurnFails(t *testing.T) {
	r := newStopsRig(t, nil)
	r.model.script(modelStep{text: "first answer"}, modelStep{status: 401}, modelStep{status: 401}, modelStep{status: 401})
	r.send("[from #1: alice]\ndo this")
	r.ended(1)
	r.send("[from #2: carol]\nand that")
	r.until("the failure", func() bool { return strings.Contains(r.transcript(), `"isApiErrorMessage":true`) })
	r.keep("later-turn-fails")
}

func TestLiveStops_LimitThenResume(t *testing.T) {
	t.Run("person", func(t *testing.T) { liveLimit(t, "limit-resumed", "continue") })
	t.Run("another session", func(t *testing.T) { liveLimit(t, "limit-other", "[from #2: carol]\nand that") })
}

func liveLimit(t *testing.T, name, then string) {
	r := newStopsRig(t, nil)
	r.model.script(modelStep{status: 429}, modelStep{text: "resumed answer"})
	one := r.watch(1)
	r.send("[from #1: alice]\ndo this")
	one.says("usage_limit, limited")
	r.until("the limit", func() bool { return strings.Contains(r.transcript(), `"isApiErrorMessage":true`) })
	r.keep("limit")
	r.send(then)
	r.ended(1)
	r.keep(name)
	if name == "limit-resumed" {
		one.says("finished, limited: resumed answer")
	} else {
		one.says("finished, limited (" + driver.NoAnswerShared + ")")
	}
}

func TestLiveStops_Helpers(t *testing.T) {
	r := newStopsRig(t, nil)
	r.model.script(
		modelStep{text: "starting helpers", tools: []modelTool{bash("while [ ! -e release ]; do sleep 0.1; done", true),
			{name: "Agent", input: map[string]any{"description": "a child", "prompt": childPrompt, "subagent_type": "general-purpose", "run_in_background": true}}}},
		modelStep{text: "helpers are running"},
		modelStep{text: "one helper is done"},
		modelStep{text: "both are done"})
	one := r.watch(1)
	r.send("[from #1: alice]\ndo this")
	r.ended(1)
	r.keep("helpers-running")
	one.says("running")
	close(r.model.child)
	r.ended(2)
	r.keep("helpers-one-left")
	one.says("running")
	if err := os.WriteFile(filepath.Join(r.w.dirs["p"], "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.ended(3)
	r.keep("helpers-done")
	one.says("finished: both are done")
}

func TestLiveStops_AbsorbedMidTurn(t *testing.T) {
	for name, from := range map[string]string{"absorbed-other": "[from #2: carol]\nand that", "absorbed-own": "[from #2: alice]\nand that",
		"absorbed-person": "a person says"} {
		t.Run(name, func(t *testing.T) {
			r := newStopsRig(t, nil)
			r.model.script(modelStep{text: "working", tools: []modelTool{bash("while [ ! -e release ]; do sleep 0.1; done", false)}},
				modelStep{text: "the final answer"})
			r.send("[from #1: alice]\ndo this")
			r.until("the tool runs", func() bool { return strings.Contains(r.transcript(), `"tool_use"`) })
			r.send(from)
			time.Sleep(500 * time.Millisecond)
			if err := os.WriteFile(filepath.Join(r.w.dirs["p"], "release"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			r.ended(1)
			r.keep(name)
		})
	}
}

// A message sent while the final answer is being written ends up in a turn of its
// own, after a Stop that knows nothing of it.
func TestLiveStops_QueuedDuringTheFinalAnswer(t *testing.T) {
	r := newStopsRig(t, nil)
	gate, reached := make(chan struct{}), make(chan struct{})
	second := make(chan struct{})
	r.model.script(modelStep{text: "the final answer", gate: gate, reached: reached}, modelStep{text: "the next answer", gate: second})
	r.send("[from #1: alice]\ndo this")
	<-reached
	r.send("[from #2: carol]\nand that")
	time.Sleep(500 * time.Millisecond)
	close(gate)
	r.ended(1)
	r.until("the next request", func() bool { return r.model.count() == 2 })
	r.keep("queued-in-final-running")
	close(second)
	r.ended(2)
	r.keep("queued-in-final")
}

func TestLiveStops_Handover(t *testing.T) {
	t.Run("two", func(t *testing.T) {
		liveHandover(t, "handover", "[from #2: carol]\nnews", "[from #3: dave]\nmore news")
	})
	t.Run("one", func(t *testing.T) { liveHandover(t, "handover-one", "[from #2: carol]\nnews") })
}

func liveHandover(t *testing.T, name string, texts ...string) {
	r := newStopsRig(t, nil)
	gate, reached := make(chan struct{}), make(chan struct{})
	r.model.script(modelStep{text: "the first answer", gate: gate, reached: reached}, modelStep{text: "to the batch"})
	r.send("[from #1: alice]\ndo this")
	<-reached
	target, _ := r.box().target()
	for i, text := range texts {
		if err := r.d.StageNextTurn(context.Background(), r.ref, driver.NextTurnMessage{ID: fmt.Sprintf("m%d", i), Seq: int64(i + 1), Text: text,
			Instance: target.Instance, ExpiresAt: fleet.Timestamp(time.Now().Add(time.Hour))}); err != nil {
			t.Fatal(err)
		}
	}
	close(gate)
	r.ended(2)
	r.keep(name)
}

func TestLiveStops_Interrupted(t *testing.T) {
	r := newStopsRig(t, nil)
	reached := make(chan struct{})
	never := make(chan struct{})
	r.model.script(modelStep{gate: never, reached: reached}, modelStep{text: "to the person"})
	r.send("[from #1: alice]\ndo this")
	<-reached
	r.key("Escape")
	time.Sleep(time.Second)
	r.keep("interrupted-early")
	// The engine puts the text back in the composer: a person clears it and types.
	r.key("C-u", "BSpace", "C-u")
	r.typed("something else")
	r.ended(1)
	r.keep("interrupted-early-then-new")
}

func TestLiveStops_InterruptedAfterOutput(t *testing.T) {
	r := newStopsRig(t, nil)
	r.model.script(modelStep{text: "working on it", tools: []modelTool{bash("sleep 60", false)}}, modelStep{text: "to the person"})
	r.send("[from #1: alice]\ndo this")
	r.until("the tool runs", func() bool { return strings.Contains(r.transcript(), `"tool_use"`) })
	time.Sleep(500 * time.Millisecond)
	r.key("Escape")
	time.Sleep(time.Second)
	r.keep("interrupted")
	r.send("something else")
	r.ended(1)
	r.keep("interrupted-then-new")
}

func TestLiveStops_AnotherHook(t *testing.T) {
	r := newStopsRig(t, map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"matcher": "", "hooks": []any{map[string]any{
		"type": "command", "timeout": 10,
		"command": `case "$(cat)" in *'"stop_hook_active":true'*) exit 0 ;; esac; echo "run the linter" >&2; exit 2`}}}}}})
	r.model.script(modelStep{text: "the first answer"}, modelStep{text: "after the linter"})
	r.send("[from #1: alice]\ndo this")
	r.ended(2)
	r.keep("other-hook")
}

func TestLiveStops_Cleared(t *testing.T) {
	r := newStopsRig(t, nil)
	reached := make(chan struct{})
	r.model.script(modelStep{gate: make(chan struct{}), reached: reached}, modelStep{text: "to the person"})
	one := r.watch(1)
	r.send("[from #1: alice]\ndo this")
	<-reached
	r.key("Escape")
	time.Sleep(time.Second)
	r.key("C-u", "BSpace", "C-u")
	r.typed("/clear")
	r.until("a new conversation", func() bool { return len(r.transcripts()) > 1 })
	r.send("something else")
	r.ended(1)
	r.keep("cleared")
	one.says("failed (" + driver.NoAnswerReplaced + ")")
}

// Two messages wait behind one final answer: how the turn after it takes both.
func TestLiveStops_TwoQueuedDuringTheFinalAnswer(t *testing.T) {
	r := newStopsRig(t, nil)
	gate, reached := make(chan struct{}), make(chan struct{})
	r.model.script(modelStep{text: "the final answer", gate: gate, reached: reached}, modelStep{text: "the next answer"}, modelStep{text: "one more"})
	r.send("[from #1: alice]\ndo this")
	<-reached
	r.send("[from #2: carol]\nand that")
	r.send("[from #3: dave]\nand more")
	time.Sleep(500 * time.Millisecond)
	close(gate)
	r.ended(2)
	time.Sleep(time.Second)
	r.keep("two-queued-in-final")
}

// The request itself arrives in the middle of a person's turn.
func TestLiveStops_RequestAbsorbed(t *testing.T) {
	r := newStopsRig(t, nil)
	r.model.script(modelStep{text: "working", tools: []modelTool{bash("while [ ! -e release ]; do sleep 0.1; done", false)}},
		modelStep{text: "about both"})
	r.send("a person asks")
	r.until("the tool runs", func() bool { return strings.Contains(r.transcript(), `"tool_use"`) })
	r.send("[from #1: alice]\ndo this")
	time.Sleep(500 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(r.w.dirs["p"], "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.ended(1)
	r.keep("request-absorbed")
}

// A new turn starts while a helper of the first still runs.
func TestLiveStops_NewTurnWhileAHelperRuns(t *testing.T) {
	r := newStopsRig(t, nil)
	r.model.script(modelStep{text: "starting", tools: []modelTool{bash("while [ ! -e release ]; do sleep 0.1; done", true)}},
		modelStep{text: "a helper is running"}, modelStep{text: "to carol"}, modelStep{text: "the helper is done"})
	r.send("[from #1: alice]\ndo this")
	r.ended(1)
	r.send("[from #2: carol]\nand that")
	r.ended(2)
	r.keep("new-turn-helper-running")
	if err := os.WriteFile(filepath.Join(r.w.dirs["p"], "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.ended(3)
	r.keep("new-turn-helper-done")
}

// A helper a person stops by hand, from the engine's own list of tasks.
func TestLiveStops_HelperStoppedByHand(t *testing.T) {
	r := newStopsRig(t, nil)
	r.model.script(modelStep{text: "starting", tools: []modelTool{bash("sleep 600", true)}}, modelStep{text: "a helper is running"},
		modelStep{text: "the helper was stopped"})
	r.send("[from #1: alice]\ndo this")
	r.ended(1)
	r.typed("/tasks")
	time.Sleep(time.Second)
	r.key("x")
	time.Sleep(3 * time.Second)
	if screen := r.w.shoot(context.Background(), r.ref).plain(); strings.Contains(screen, "still running") {
		t.Fatalf("the helper was not stopped:\n%s", screen)
	}
	r.keep("helper-stopped-by-hand")
}
