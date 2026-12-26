//go:build linux || darwin

package main

// muster #639, end to end: the real service, a real opencode runtime and a
// stand-in model, so that "a session sends a message to another through the
// tool" is something a runner of each platform does and not something a
// stand-in runtime says.
//
//	FLEET_OPENCODE_INTEGRATION=1 FLEET_OPENCODE_BIN=/path/to/opencode \
//	  go test ./cmd/muster -run MessagingToolWithARealRuntime -count=1 -v
//
// Park and wake are not here: the shortest idle bound is five minutes.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// standInModel is an OpenAI-compatible model that does one thing: told to
// "SEND <session> <marker>", it calls the messaging tool with them.
type standInModel struct {
	mu    sync.Mutex
	shown []string // the last user text of every turn
}

func (m *standInModel) saw(marker string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, text := range m.shown {
		if strings.Contains(text, marker) && !strings.Contains(text, "SEND ") {
			return true
		}
	}
	return false
}

// numberOf is the number the message with marker was given where it arrived.
func (m *standInModel) numberOf(marker string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, text := range m.shown {
		if at := fromNumber.FindStringSubmatch(text); at != nil && strings.Contains(text, marker) {
			return at[1]
		}
	}
	return ""
}

var (
	fromNumber          = regexp.MustCompile(`\[from #([0-9]+): `)
	sendOrder           = regexp.MustCompile(`SEND (\S+) (\S+)`)
	messagingSendTool   = regexp.MustCompile(`^muster-sessions-[0-9a-f]{8}_send_message$`)
	messagingServerName = regexp.MustCompile(`muster-sessions-[0-9a-f]{8}`)
)

func (m *standInModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	offered := map[string]bool{}
	// The tool's name ends differently at every start: 1.x offers it in the list,
	// 2.x names it in what it tells the model about `execute`.
	direct := ""
	for _, tool := range body.Tools {
		offered[tool.Function.Name] = true
		if messagingSendTool.MatchString(tool.Function.Name) {
			direct = tool.Function.Name
		}
	}
	server := messagingServerName.FindString(string(raw))
	var out bytes.Buffer
	chunk := func(delta any, finish any) {
		raw, _ := json.Marshal(map[string]any{"id": "c", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
		fmt.Fprintf(&out, "data: %s\n\n", raw)
	}
	say := func(text string) {
		chunk(map[string]any{"role": "assistant", "content": text}, nil)
		chunk(map[string]any{}, "stop")
	}
	call := func(name string, args any) {
		raw, _ := json.Marshal(args)
		chunk(map[string]any{"role": "assistant", "content": "sending"}, nil)
		chunk(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_%d", time.Now().UnixNano()),
			"type": "function", "function": map[string]any{"name": name, "arguments": string(raw)}}}}, nil)
		chunk(map[string]any{}, "tool_calls")
	}
	// The last thing the user said, which a runtime sends as a string or as parts.
	text := ""
	for i := len(body.Messages) - 1; i >= 0; i-- {
		if body.Messages[i].Role != "user" {
			continue
		}
		if json.Unmarshal(body.Messages[i].Content, &text) != nil {
			var parts []struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(body.Messages[i].Content, &parts)
			for _, p := range parts {
				text += p.Text + " "
			}
		}
		break
	}
	switch {
	case len(body.Tools) == 0: // the runtime's own title call
		say("a title")
	case len(body.Messages) > 0 && body.Messages[len(body.Messages)-1].Role == "tool":
		say("sent")
	default:
		m.mu.Lock()
		m.shown = append(m.shown, text)
		m.mu.Unlock()
		want := sendOrder.FindStringSubmatch(text)
		switch {
		case want == nil:
			say("ok")
		case direct != "": // 1.x offers each tool
			call(direct, map[string]string{"session": want[1], "text": want[2]})
		case offered["execute"] && server != "": // 2.x offers them inside `execute`
			args, _ := json.Marshal(map[string]string{"session": want[1], "text": want[2]})
			call("execute", map[string]string{"code": `return await tools["` + server + `"].send_message(` + string(args) + `)`})
		default:
			say("no messaging tool was offered")
		}
	}
	out.WriteString("data: [DONE]\n\n")
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write(out.Bytes())
}

// slowToolServer is a project's own remote tool server that takes delay to
// answer anything.
func slowToolServer(t *testing.T, delay time.Duration) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		switch {
		case r.Method != http.MethodPost:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case m.ID == nil:
			w.WriteHeader(http.StatusAccepted)
		default:
			result := `{"tools":[]}`
			if m.Method == "initialize" {
				result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"slow","version":"1"}}`
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, m.ID, result)
		}
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func TestServeMessagingToolWithARealRuntime(t *testing.T) {
	bin := os.Getenv("FLEET_OPENCODE_BIN")
	if os.Getenv("FLEET_OPENCODE_INTEGRATION") != "1" || bin == "" {
		t.Skip("set FLEET_OPENCODE_INTEGRATION=1 and FLEET_OPENCODE_BIN to run a real runtime")
	}
	model := &standInModel{}
	modelServer := httptest.NewServer(model)
	t.Cleanup(modelServer.Close)

	root := t.TempDir()
	config := filepath.Join(root, "muster.json")
	if err := os.WriteFile(config, []byte(`{"sessionCredentials":true,"principals":[{"name":"operator","token":"op",`+
		`"grants":["read","create","send","close"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"HOME=" + home, "FLEET_RUNTIME=none", "FLEET_RUNTIME_OPENCODE=1", "FLEET_OPENCODE_BIN=" + bin,
		"FLEET_STATE_DIR=" + filepath.Join(root, "state"), "FLEET_CONFIG=" + config, "FLEET_ADDR=" + addr,
		"FLEET_ALLOW_MUTATIONS=1", "FLEET_TOKEN=", "FLEET_MACHINE=testbox", "FLEET_PEERS=",
		"FLEET_LOG_FILE=", "FLEET_OPENCODE_IDLE_STOP=", "FLEET_OPENCODE_SANDBOX_READ=" + filepath.Dir(bin),
	}

	api := func(method, path string, body, out any) int {
		t.Helper()
		var reader io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, "http://"+addr+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer op")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", fmt.Sprintf("k%d", time.Now().UnixNano()))
		resp, err := (&http.Client{Timeout: 3 * time.Minute}).Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if out != nil {
			_ = json.Unmarshal(raw, out)
		}
		if resp.StatusCode >= 300 && resp.StatusCode != http.StatusGatewayTimeout {
			t.Logf("%s %s = %d %s", method, path, resp.StatusCode, raw)
		}
		return resp.StatusCode
	}

	var logs struct {
		sync.Mutex
		lines []string
	}
	var sessions []string
	start := func() (stop func()) {
		t.Helper()
		cmd, lines := startServe(t, env...)
		listening := make(chan struct{})
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			seen := false
			for lines.Scan() {
				logs.Lock()
				logs.lines = append(logs.lines, lines.Text())
				logs.Unlock()
				if !seen && strings.Contains(lines.Text(), "listening on "+addr+" ") {
					seen = true
					close(listening)
				}
			}
		}()
		// Registered after startServe's kill, so it runs before it: a session
		// left open would leave its runtime running.
		t.Cleanup(func() {
			if cmd.ProcessState != nil {
				return
			}
			for _, id := range sessions {
				api(http.MethodDelete, "/v1/machines/testbox/sessions/"+id, nil, nil)
			}
			sessions = nil
		})
		select {
		case <-listening:
		case <-time.After(3 * time.Minute):
			logs.Lock()
			defer logs.Unlock()
			t.Fatalf("the service did not start listening:\n%s", strings.Join(logs.lines, "\n"))
		}
		return func() {
			t.Helper()
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			<-drained
			if err := cmd.Wait(); err != nil {
				t.Fatalf("the service did not stop cleanly: %v", err)
			}
		}
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		logs.Lock()
		defer logs.Unlock()
		t.Logf("service log:\n%s", strings.Join(logs.lines, "\n"))
	})
	stop := start()

	// mcp is the project's own `mcp` block, "" for none.
	createWith := func(name, mcp string, sandbox map[string]any) string {
		t.Helper()
		cwd := filepath.Join(root, "projects", name)
		if err := os.MkdirAll(cwd, 0o700); err != nil {
			t.Fatal(err)
		}
		provider := `{"$schema":"https://opencode.ai/config.json","provider":{"standin":{"npm":"@ai-sdk/openai-compatible",` +
			`"options":{"baseURL":"` + modelServer.URL + `/v1","apiKey":"x"},"models":{"m":{"name":"m"}}}}`
		if mcp != "" {
			provider += `,"mcp":` + mcp
		}
		provider += "}"
		if err := os.WriteFile(filepath.Join(cwd, "opencode.json"), []byte(provider), 0o600); err != nil {
			t.Fatal(err)
		}
		body := map[string]any{"runtime": "opencode", "cwd": cwd, "name": name, "model": "standin/m"}
		if sandbox != nil {
			body["sandbox"] = sandbox
		}
		var out struct {
			ID string `json:"id"`
		}
		deadline := time.Now().Add(time.Minute)
		code := api(http.MethodPost, "/v1/machines/testbox/sessions", body, &out)
		for code == http.StatusGatewayTimeout && time.Now().Before(deadline) {
			time.Sleep(time.Second)
			code = api(http.MethodPost, "/v1/machines/testbox/sessions", body, &out)
		}
		if code >= 300 || out.ID == "" {
			t.Fatalf("create %s = %d", name, code)
		}
		sessions = append(sessions, out.ID)
		return out.ID
	}
	create := func(name string, sandbox map[string]any) string {
		t.Helper()
		return createWith(name, "", sandbox)
	}
	wantTool := func(label, id string, available bool) {
		t.Helper()
		var out struct {
			State struct {
				MessagingTool *struct {
					Available bool   `json:"available"`
					Reason    string `json:"reason"`
				} `json:"messagingTool"`
			} `json:"state"`
		}
		api(http.MethodGet, "/v1/machines/testbox/sessions/"+id, nil, &out)
		got := out.State.MessagingTool
		if got == nil || got.Available != available || (!available && got.Reason == "") {
			t.Errorf("%s: messagingTool = %+v, want available=%v", label, got, available)
			return
		}
		t.Logf("%s: messagingTool = %+v", label, *got)
	}
	waitIdle := func(id string) {
		t.Helper()
		// Twice running: a send is answered before the turn it starts is listed.
		idle := 0
		for deadline := time.Now().Add(time.Minute); idle < 3; time.Sleep(time.Second) {
			var out struct {
				State struct {
					Status string `json:"status"`
				} `json:"state"`
			}
			api(http.MethodGet, "/v1/machines/testbox/sessions/"+id, nil, &out)
			if out.State.Status == "idle" {
				idle++
			} else {
				idle = 0
			}
			if time.Now().After(deadline) {
				t.Fatalf("session %s stayed %s", id, out.State.Status)
			}
		}
	}
	send := func(label, from, to string) {
		t.Helper()
		marker := fmt.Sprintf("mark-%d", time.Now().UnixNano())
		var out struct {
			Outcome string `json:"outcome"`
		}
		body := map[string]any{"text": "SEND " + to + " " + marker, "submit": true}
		deadline := time.Now().Add(time.Minute)
		for api(http.MethodPost, "/v1/machines/testbox/sessions/"+from+"/input", body, &out) == http.StatusGatewayTimeout && time.Now().Before(deadline) {
			time.Sleep(time.Second)
		}
		deadline = time.Now().Add(90 * time.Second)
		for !model.saw(marker) {
			if time.Now().After(deadline) {
				t.Errorf("%s: the message did not arrive (the order was %s)", label, out.Outcome)
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		// The target says "ok" and does not reply: its sender is told so, and can read
		// the "ok" (muster #718).
		number := model.numberOf(marker)
		notice := "request #" + number + ": session " + to + " on testbox stopped: finished"
		for deadline = time.Now().Add(time.Minute); !model.saw(notice); time.Sleep(200 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Errorf("%s: the sender was not told %q", label, notice)
				return
			}
		}
		answer := ""
		tokens, _ := filepath.Glob(filepath.Join(root, "state", "session-tokens", "*"))
		for _, file := range tokens {
			token, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/mcp", strings.NewReader(
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_answer","arguments":{"number":`+number+`}}}`))
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			// Only the sender's own credential reads it.
			if strings.Contains(string(raw), `\"status\":\"answer\"`) {
				answer += string(raw)
			}
		}
		if strings.Count(answer, `\"text\":\"ok\"`) != 1 {
			t.Errorf("%s: read_answer #%s = %s", label, number, answer)
		}
		t.Logf("%s: arrived, and %q", label, notice)
	}

	target := create("target", nil)
	sender := create("sender", nil)
	wantTool("unsandboxed", sender, true)
	send("unsandboxed", sender, target)

	open := create("boxed-open", map[string]any{"network": "open"})
	wantTool("sandboxed, network open", open, true)
	send("sandboxed, network open", open, target)

	// A closed network still reaches loopback on macOS and not on Linux.
	closed := create("boxed-closed", map[string]any{"network": "closed"})
	wantTool("sandboxed, network closed", closed, runtime.GOOS == "darwin")
	if runtime.GOOS == "darwin" {
		send("sandboxed, network closed", closed, target)
	}

	// A project's own tool server that is slow to connect. 1.x answers for every
	// server at once, so the answer about ours is as late, and asking must not
	// be what breaks the runtime.
	slow := createWith("slow-project-server",
		`{"slowone":{"type":"remote","url":"`+slowToolServer(t, 12*time.Second)+`/mcp"}}`, nil)
	send("beside a slow project server", slow, target)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
		var out struct {
			State struct {
				MessagingTool struct{ Available bool } `json:"messagingTool"`
			} `json:"state"`
		}
		api(http.MethodGet, "/v1/machines/testbox/sessions/"+slow, nil, &out)
		if out.State.MessagingTool.Available || time.Now().After(deadline) {
			break
		}
	}
	wantTool("beside a slow project server", slow, true)

	stop()
	stop = start()
	wantTool("after a restart", sender, true)
	send("after a restart", sender, target)

	// Without adoption every runtime is started again while the service is still
	// starting, so the tool's address has to be listening by then. The turn
	// that sent is let finish first: a turn cut off by the stop is another matter.
	waitIdle(sender)
	stop()
	env = append(env, "FLEET_OPENCODE_ADOPT=off")
	stop = start()
	wantTool("relaunched", sender, true)
	send("relaunched", sender, target)

	// No configuration file holds a token.
	tokens, err := os.ReadDir(filepath.Join(root, "state", "session-tokens"))
	if err != nil || len(tokens) == 0 {
		t.Fatalf("no token files: %v", err)
	}
	configs := 0
	err = filepath.WalkDir(filepath.Join(root, "state"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "opencode.json" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		configs++
		for _, f := range tokens {
			token, err := os.ReadFile(filepath.Join(root, "state", "session-tokens", f.Name()))
			if err == nil && len(token) > 0 && bytes.Contains(raw, bytes.TrimSpace(token)) {
				t.Errorf("%s holds a session's token", path)
			}
		}
		return nil
	})
	if err != nil || configs == 0 {
		t.Errorf("read %d session configurations: %v", configs, err)
	}
}
