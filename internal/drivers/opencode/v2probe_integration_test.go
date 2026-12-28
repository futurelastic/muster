//go:build unix

package opencode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// This file measures the opencode 2.x server with real turns (muster #668, the
// `probe` part of the plan on #575; ADR 575). It talks to the binary directly: it
// starts the server itself, puts a stub model provider on loopback in front of it
// (no credential, no spend), and checks what the server says. No driver code is
// involved, so it holds nothing the driver would have to change to be true.
//
// Everything here is opt-in and skips cleanly otherwise, on the same terms as
// integration_test.go:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//	FLEET_OPENCODE_V1_BIN=<path>     a 1.19.x binary, only for the tests that compare
//	FLEET_OPENCODE_V2_RECORD=1       write testdata/v2 instead of comparing with it
//	FLEET_OPENCODE_V2_BENCH=<n>      runs per arm for the speed and freeze tables
//
// The fixtures in testdata/v2 are the wire of one real 2.x server as it answered
// the stub: a turn with a tool call, a permission ask, a question form, an abort and
// a failed turn. A replay runs the same steps against the binary named above and
// compares what came back after the volatile parts (ids, times, paths) are replaced
// by placeholders. A 2.x release that changes a route or an event shape makes it fail
// on the line that changed.

const (
	v2BinEnv    = "FLEET_OPENCODE_V2_BIN"
	v1BinEnv    = "FLEET_OPENCODE_V1_BIN"
	v2RecordEnv = "FLEET_OPENCODE_V2_RECORD"
	v2BenchEnv  = "FLEET_OPENCODE_V2_BENCH"
	v2Password  = "pw"
	v2User      = "opencode"
)

func requireV2Probe(t *testing.T) string {
	t.Helper()
	if os.Getenv("FLEET_OPENCODE_INTEGRATION") != "1" {
		t.Skip("set FLEET_OPENCODE_INTEGRATION=1 to run against a real opencode server")
	}
	bin := os.Getenv(v2BinEnv)
	if bin == "" {
		t.Skip("set " + v2BinEnv + " to a 2.x opencode binary")
	}
	return v2ResolveBin(t, bin)
}

func requireV1Probe(t *testing.T) string {
	t.Helper()
	bin := os.Getenv(v1BinEnv)
	if bin == "" {
		t.Skip("set " + v1BinEnv + " to a 1.19.x opencode binary")
	}
	return v2ResolveBin(t, bin)
}

func v2ResolveBin(t *testing.T, bin string) string {
	t.Helper()
	abs, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatalf("%s: %v", bin, err)
	}
	return abs
}

func v2Version(t *testing.T, bin string) string {
	t.Helper()
	out, err := exec.Command(bin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("%s --version: %v: %s", bin, err, out)
	}
	return strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(string(out)), "opencode "), "v")
}

func v2Sum(t *testing.T, bin string) string {
	t.Helper()
	f, err := os.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ---- the stub model provider -------------------------------------------------

// v2Stub is an OpenAI-compatible chat-completions endpoint on loopback. What it
// answers is chosen by a marker in the last user message:
//
//	TOOL:<name> <arg>   a tool call (the shell tool takes a command; question and
//	                    the runtime's own `subagent` tool — muster #697 — and `execute`,
//	                    Code Mode, take JSON, as does 1.x's `task`)
//	SLOW                one word every 500 ms for half a minute, so a turn can be aborted
//	FAILTURN            a 400 the runtime does not retry
//	anything else       the text "done ok"
//
// A request that carries a tool result AFTER its last user message gets the text
// answer, so a turn with a tool call is two provider requests, as with a real
// model. The position matters, not the mere presence (muster #697): a session
// that runs a tool in one turn and is prompted again in a later turn must call a
// tool again, or a second TOOL: prompt would be answered with text and the call
// the test asked for would never happen.
//
// A marker that names `TOOL:` wins over SLOW and FAILTURN: a `subagent` call's
// argument may itself contain those words (its child's prompt), and the call must be
// made rather than the parent's turn being dragged out or refused.
type v2Stub struct {
	*httptest.Server
	mu       sync.Mutex
	hits     int
	lastAuth string // the Authorization header of the most recent request
	repeat   int    // how many identical calls one answer to "TOOL:" holds; 0 is one (muster #966)
}

func newV2Stub(t *testing.T) *v2Stub {
	t.Helper()
	s := &v2Stub{}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.Close)
	return s
}

func (s *v2Stub) requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

// lastAuthToken is the access token of the most recent provider request, "" when
// there has been none. It is the token the runtime put in the Authorization
// header, which is how a provider sign-in reaches a stub (muster #702): the
// renewed token must be the one on the turn that follows the renewal.
func (s *v2Stub) lastAuthToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimPrefix(s.lastAuth, "Bearer ")
}

func (s *v2Stub) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.hits++
	s.lastAuth = r.Header.Get("Authorization")
	s.mu.Unlock()
	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	last, toolResultAfter := "", false
	for _, m := range body.Messages {
		switch m.Role {
		case "tool":
			toolResultAfter = true
		case "user":
			// A new user message starts a new turn: any tool result before it
			// answered the PREVIOUS turn and must not suppress this one's call.
			toolResultAfter = false
			var text string
			if json.Unmarshal(m.Content, &text) != nil {
				var parts []struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(m.Content, &parts)
				for _, p := range parts {
					text += p.Text + " "
				}
			}
			last = text
		}
	}
	if strings.Contains(last, "FAILTURN") && !strings.Contains(last, "TOOL:") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"stub provider refused","type":"invalid_request_error","code":"bad"}}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	chunk := func(delta map[string]any, finish any, usage map[string]any) bool {
		o := map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		if usage != nil {
			o["usage"] = usage
		}
		raw, _ := json.Marshal(o)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
			return false
		}
		if fl != nil {
			fl.Flush()
		}
		return true
	}
	done := func() { _, _ = io.WriteString(w, "data: [DONE]\n\n"); fl.Flush() }
	usage := map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
	// emitTool streams one tool call, its arguments split across chunks the way
	// a real provider sends them.
	emitTool := func(name string, args any) {
		raw, _ := json.Marshal(args)
		for call := 0; call < max(s.repeat, 1); call++ {
			chunk(map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
				"index": call, "id": fmt.Sprintf("call_%d", call+1), "type": "function", "function": map[string]any{"name": name, "arguments": ""}}}}, nil, nil)
			for i := 0; i < len(raw); i += 20 {
				end := i + 20
				if end > len(raw) {
					end = len(raw)
				}
				chunk(map[string]any{"tool_calls": []any{map[string]any{"index": call, "function": map[string]any{"arguments": string(raw[i:end])}}}}, nil, nil)
			}
		}
		chunk(map[string]any{}, "tool_calls", usage)
		done()
	}

	switch {
	case strings.Contains(last, "SLOW") && !strings.Contains(last, "TOOL:"):
		chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)
		for i := 0; i < 60; i++ {
			if !chunk(map[string]any{"content": fmt.Sprintf("w%d ", i)}, nil, nil) {
				return
			}
			select {
			case <-time.After(500 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		chunk(map[string]any{}, "stop", usage)
		done()
	case strings.Contains(last, "TOOL:") && !toolResultAfter:
		spec := strings.TrimSpace(last[strings.Index(last, "TOOL:")+len("TOOL:"):])
		name, arg, _ := strings.Cut(spec, " ")
		var args any = map[string]any{"command": arg, "description": "probe"}
		if name == "question" || name == "subagent" || name == "task" || name == "write" || name == "read" || name == "execute" ||
			(name != "shell" && name != "bash" && strings.HasPrefix(arg, "{")) {
			// These call a tool whose arguments are JSON (a question's options, a
			// subagent's agent/description/prompt, the file-writing tool's
			// path/content, the file-reading tool's path/offset/limit), so the
			// marker after `TOOL:name ` is the whole argument object, not one shell
			// word. The read tool's path key is `path` on 2.6.6, measured, not
			// `filePath`: a wrong name would make a read test pass without proving
			// anything (muster #725).
			var q map[string]any
			_ = json.Unmarshal([]byte(arg), &q)
			args = q
		}
		emitTool(name, args)
	default:
		chunk(map[string]any{"role": "assistant", "content": "done"}, nil, nil)
		chunk(map[string]any{"content": " ok"}, nil, nil)
		chunk(map[string]any{}, "stop", usage)
		done()
	}
}

// ---- one runtime --------------------------------------------------------------

type v2Opts struct {
	bin    string
	v1     bool              // a 1.19.x server: other routes, other flags, other readiness
	env    map[string]string // added to the runtime's environment
	config map[string]any    // merged over the stub provider's configuration
	work   string            // working directory; a fresh empty one when empty
	home   string            // a directory that holds HOME and the XDG directories; a fresh one when empty
	wrap   launchFunc        // a command prefix the server is started under, given its port; none when nil
}

type v2Runtime struct {
	t       *testing.T
	opts    v2Opts
	cmd     *exec.Cmd
	port    int
	base    string
	dir     string
	work    string
	log     string
	started time.Time
	client  *http.Client
	done    chan struct{}
}

func v2FreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startV2 starts a server and returns at once; ready waits for it.
func startV2(t *testing.T, stub *v2Stub, o v2Opts) *v2Runtime {
	t.Helper()
	dir := o.home
	if dir == "" {
		dir = t.TempDir()
	}
	work := o.work
	if work == "" {
		work = filepath.Join(dir, "work")
	}
	for _, d := range []string{work, filepath.Join(dir, "home"), filepath.Join(dir, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := map[string]any{
		"provider": map[string]any{"stub": map[string]any{
			"npm": "@ai-sdk/openai-compatible", "name": "stub",
			"options": map[string]any{"baseURL": stub.URL + "/v1", "apiKey": "x"},
			"models": map[string]any{"m": map[string]any{"name": "m", "tool_call": true,
				"limit": map[string]any{"context": 100000, "output": 4000}}},
		}},
		"model": "stub/m", "small_model": "stub/m",
	}
	for k, v := range o.config {
		cfg[k] = v
	}
	rawCfg, _ := json.Marshal(cfg)
	env := []string{
		"HOME=" + filepath.Join(dir, "home"),
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + filepath.Join(dir, "tmp"),
		"LANG=C.UTF-8",
		"OPENCODE_DISABLE_CLAUDE_CODE=1",
		"OPENCODE_DISABLE_AUTOUPDATE=1",
		"OPENCODE_SERVER_PASSWORD=" + v2Password,
		"OPENCODE_CONFIG_CONTENT=" + string(rawCfg),
	}
	for _, k := range []string{"cache", "config", "data", "state"} {
		p := filepath.Join(dir, "xdg", k)
		_ = os.MkdirAll(p, 0o755)
		env = append(env, "XDG_"+strings.ToUpper(k)+"_HOME="+p)
	}
	for k, v := range o.env {
		env = append(env, k+"="+v)
	}
	port := v2FreePort(t)
	args := []string{"serve", "--port", strconv.Itoa(port), "--hostname", "127.0.0.1"}
	if o.v1 {
		args = append(args, "--print-logs", "--log-level", "WARN", "--pure")
	} else {
		args = append(args, "--log-level", "warn")
	}
	logPath := filepath.Join(dir, "server.log")
	lf, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	name := o.bin
	if o.wrap != nil {
		prefix, err := o.wrap(port)
		if err != nil {
			t.Fatal(err)
		}
		name, args = prefix[0], append(append(append([]string{}, prefix[1:]...), o.bin), args...)
	}
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = work, env, lf, lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r := &v2Runtime{t: t, opts: o, cmd: cmd, port: port, base: "http://127.0.0.1:" + strconv.Itoa(port),
		dir: dir, work: work, log: logPath, client: &http.Client{Timeout: 45 * time.Second}, done: make(chan struct{})}
	r.started = time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	noteEngine(cmd.Process.Pid, port) // muster #941: it goes with the test process
	go func() { _ = cmd.Wait(); _ = lf.Close(); close(r.done) }()
	t.Cleanup(r.stop)
	return r
}

// stop ends the server and everything in its process group at once.
func (r *v2Runtime) stop() {
	if r.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL)
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
	}
}

func (r *v2Runtime) call(method, path string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, r.base+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.SetBasicAuth(v2User, v2Password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func (r *v2Runtime) must(method, path string, body any) []byte {
	r.t.Helper()
	code, raw, err := r.call(method, path, body)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	if code/100 != 2 {
		r.t.Fatalf("%s %s: %d %s", method, path, code, truncate(raw, 300))
	}
	return raw
}

func truncate(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "..."
	}
	return string(b)
}

// readyPath is what each line of the server answers with 200 once it listens: 2.x has
// a route of its own for it; 1.19.x has none, and its session list does the same job.
func (r *v2Runtime) readyPath() string {
	if r.opts.v1 {
		return "/session"
	}
	return "/api/info"
}

// ready waits for the first 200 and returns how long the server took from its start.
func (r *v2Runtime) ready(limit time.Duration) (time.Duration, bool) {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		c := &http.Client{Timeout: 3 * time.Second}
		req, _ := http.NewRequest("GET", r.base+r.readyPath(), nil)
		req.SetBasicAuth(v2User, v2Password)
		if resp, err := c.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return time.Since(r.started), true
			}
		}
		select {
		case <-r.done:
			return 0, false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return 0, false
}

// ---- the event stream ---------------------------------------------------------

type v2Event struct {
	at   time.Time
	typ  string
	data json.RawMessage // the whole event object
}

type v2Events struct {
	mu     sync.Mutex
	events []v2Event
	cancel context.CancelFunc
}

func (r *v2Runtime) subscribe() *v2Events {
	path := "/api/event"
	if r.opts.v1 {
		path = "/event"
	}
	ctx, cancel := context.WithCancel(context.Background())
	ev := &v2Events{cancel: cancel}
	req, _ := http.NewRequestWithContext(ctx, "GET", r.base+path, nil)
	req.SetBasicAuth(v2User, v2Password)
	req.Header.Set("Accept", "text/event-stream")
	connected := make(chan struct{})
	go func() {
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			close(connected)
			return
		}
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 8<<20)
		first := true
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			raw := json.RawMessage(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			var h struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(raw, &h)
			ev.mu.Lock()
			ev.events = append(ev.events, v2Event{at: time.Now(), typ: h.Type, data: raw})
			ev.mu.Unlock()
			if first {
				first = false
				close(connected)
			}
		}
	}()
	select {
	case <-connected:
	case <-time.After(15 * time.Second):
	}
	r.t.Cleanup(cancel)
	return ev
}

func (e *v2Events) snapshot() []v2Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]v2Event(nil), e.events...)
}

// waitFor returns the first event after index from that the predicate accepts.
func (e *v2Events) waitFor(from int, limit time.Duration, pred func(v2Event) bool) (v2Event, int, bool) {
	deadline := time.Now().Add(limit)
	for {
		evs := e.snapshot()
		for i := from; i < len(evs); i++ {
			if pred(evs[i]) {
				return evs[i], i, true
			}
		}
		if time.Now().After(deadline) {
			return v2Event{}, len(evs), false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func jsonGet(raw []byte, path ...string) any {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

// ---- normalising what a run recorded ------------------------------------------

var (
	v2IDPattern = regexp.MustCompile(`^(ses|msg|per|frm|evt|prj|sh|pty|cred|prt|call)_[0-9A-Za-z]+$`)
	v2IDInside  = regexp.MustCompile(`\b(ses|msg|per|frm|evt|prj|sh|pty|cred|prt)_[0-9A-Za-z]{8,}`)
	// v2WordStream recognises the streaming text the SLOW stub emits: one or more
	// words of `w0 w1 …`, each with a trailing space, and nothing else. Only such a
	// whole run is read as its first word, so a run of any length matches the
	// recorded one (how many words had arrived when the interrupt landed is timing)
	// while text that is not the words is compared as it is, not partly dropped
	// (muster #704 finding 1, rework 3).
	v2WordStream = regexp.MustCompile(`^(w[0-9]+ )(?:w[0-9]+ )*$`)
	v2Volatile   = map[string]bool{"created": true, "updated": true, "busy": true, "idle": true, "ran": true,
		"completed": true, "firstToken": true, "streamed": true, "started": true, "at": true, "expires": true, "pid": true}
)

// v2Norm replaces the parts of a recording that differ between two runs of the same
// steps: ids by their order of appearance, times by 0, the working directory by a
// word. What is left is the shape and the words the server chose. stream marks a
// case whose streaming text depends on when an interrupt landed rather than on what
// the turn did (the abort case): accumulated words are read as the first, so the
// verdict does not turn on how many arrived.
type v2Norm struct {
	ids    map[string]string
	kind   map[string]int
	work   string
	ver    string
	stream bool
}

func newV2Norm(work, ver string) *v2Norm {
	return &v2Norm{ids: map[string]string{}, kind: map[string]int{}, work: work, ver: ver}
}

func (n *v2Norm) id(s string) string {
	if v, ok := n.ids[s]; ok {
		return v
	}
	k := s[:strings.Index(s, "_")]
	n.kind[k]++
	v := fmt.Sprintf("<%s#%d>", k, n.kind[k])
	n.ids[s] = v
	return v
}

func (n *v2Norm) str(s string) string {
	if v2IDPattern.MatchString(s) {
		return n.id(s)
	}
	if n.stream {
		// The accumulated text of an interrupted turn reads as its first word, so a
		// turn stopped after one word (`w0 `) and one stopped after two (`w0 w1 `)
		// agree. Only a whole run of the stub's words is so read; anything else is
		// compared as it is (see v2WordStream).
		if m := v2WordStream.FindStringSubmatch(s); m != nil {
			s = m[1]
		}
	}
	s = strings.ReplaceAll(s, n.work, "<work>")
	return v2IDInside.ReplaceAllStringFunc(s, n.id)
}

// muster #704 finding 1 (rework 3): in a streaming case only a whole run of the
// stub's `w<N> ` words is read as its first word, so a turn interrupted after one
// word and one interrupted after two compare equal, while any other text is left
// alone instead of being partly dropped. This needs no server, so it runs ungated.
func TestV2Norm_StreamingWordsOnly(t *testing.T) {
	n := newV2Norm("/work", "2.6.6")
	n.stream = true
	for _, tc := range []struct{ in, want string }{
		{"w0 ", "w0 "},
		{"w0 w1 ", "w0 "},
		{"w0 w1 w2 ", "w0 "},
		{"w0", "w0"},           // no trailing space: not the stub's word run
		{"w0 junk", "w0 junk"}, // not only the words: compared as it is
		{"done", "done"},       // the plain answer is not touched
		{"", ""},               // nothing streamed yet
		{"w10 w11 ", "w10 "},   // two digits
	} {
		if got := n.str(tc.in); got != tc.want {
			t.Errorf("str(%q) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

// muster #704 finding 7 (rework 3): the abort fixture must fail on a text delta the
// runtime streams after it recorded the stop, told apart from a delta already in
// flight when the interrupt request returned. This pins that reading, which needs
// no server, so it runs ungated. See deltasAfterInterrupt.
func TestDeltasAfterInterrupt_OnlyAfterTheRuntimesStop(t *testing.T) {
	ev := func(typ, sid string) v2Event {
		return v2Event{typ: typ, data: json.RawMessage(`{"data":{"sessionID":"` + sid + `"}}`)}
	}
	// notRead: the stream holds no stop for the session, so there is nothing to
	// read "after" and the answer must not pass for "no delta".
	const notRead = -1
	for _, tc := range []struct {
		name string
		sid  string
		evs  []v2Event
		want int
	}{
		{"no stop recorded, a delta still running", "s1", []v2Event{ev("session.text.delta", "s1")}, notRead},
		{"a delta after the stop", "s1", []v2Event{ev("session.execution.interrupted", "s1"), ev("session.text.delta", "s1")}, 1},
		{"a delta before the stop is in flight, not after it", "s1", []v2Event{ev("session.text.delta", "s1"), ev("session.execution.interrupted", "s1")}, 0},
		{"two deltas after the stop", "s1", []v2Event{ev("session.execution.interrupted", "s1"), ev("session.text.delta", "s1"), ev("session.text.delta", "s1")}, 2},
		{"a delta after another session's stop is not this one", "s1", []v2Event{ev("session.execution.interrupted", "s2"), ev("session.text.delta", "s1")}, notRead},
		{"the last stop is the one that counts", "s1", []v2Event{ev("session.execution.interrupted", "s1"), ev("session.text.delta", "s1"), ev("session.execution.interrupted", "s1")}, 0},
		{"a non-delta after the stop is not counted", "s1", []v2Event{ev("session.execution.interrupted", "s1"), ev("session.text.ended", "s1")}, 0},
		{"no session named", "", []v2Event{ev("session.execution.interrupted", "s1"), ev("session.text.delta", "s1")}, notRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, found := deltasAfterInterrupt(tc.evs, tc.sid)
			if !found {
				got = notRead
			}
			if got != tc.want {
				t.Errorf("deltasAfterInterrupt = %d; want %d", got, tc.want)
			}
		})
	}
}

// A closing event that never comes must fail the case and say so, and one that
// comes late must be waited for. Needs no server, so it runs ungated.
func TestV2Events_AwaitClosing(t *testing.T) {
	ev := func(typ, sid string) v2Event {
		return v2Event{typ: typ, data: json.RawMessage(`{"data":{"sessionID":"` + sid + `"}}`)}
	}
	const closing = "session.execution.interrupted"
	e := &v2Events{events: []v2Event{ev("session.step.streamed", "s1"), ev(closing, "s2")}}
	err := e.awaitClosing("s1", closing, 50*time.Millisecond)
	if err == nil {
		t.Fatal("another session's closing event passed for this one's")
	}
	for _, want := range []string{closing, "did not arrive", "1 event(s) did: session.step.streamed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure does not say %q: %v", want, err)
		}
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		e.mu.Lock()
		defer e.mu.Unlock()
		e.events = append(e.events, ev(closing, "s1"))
	}()
	if err := e.awaitClosing("s1", closing, v2ClosingLimit); err != nil {
		t.Errorf("a late closing event was not waited for: %v", err)
	}
}

func (n *v2Norm) value(key string, v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if k == "durable" || k == "location" || k == "cursor" || k == "slug" || k == "projectID" || k == "stream" || k == "hostname" || k == "paths" || k == "urls" {
				out[k] = "<volatile>"
				continue
			}
			out[n.str(k)] = n.value(k, e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = n.value(key, e)
		}
		return out
	case float64:
		if v2Volatile[key] {
			return 0
		}
		return x
	case string:
		if key == "version" && x == n.ver {
			return "<version>"
		}
		return n.str(x)
	}
	return v
}

func (n *v2Norm) raw(b []byte) any {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "<not json: " + truncate(b, 40) + ">"
	}
	return n.value("", v)
}

// ---- the fixtures -------------------------------------------------------------

type v2Step struct {
	Method   string `json:"method"`
	Path     string `json:"path"`
	Body     any    `json:"body,omitempty"`
	Status   int    `json:"status"`
	Response any    `json:"response,omitempty"`
}

type v2Fixture struct {
	Case   string   `json:"case"`
	Binary string   `json:"binary"` // the version that was recorded, for the reader; a replay does not compare it
	Steps  []v2Step `json:"steps"`
	Events []any    `json:"events"`
}

// v2Skipped are events whose presence depends on timing, not on what the turn did.
var v2Skipped = map[string]bool{"session.instructions.updated": true, "session.tool.progress": true,
	"session.inbox.delivery.changed": true, "session.usage.recorded": true, "session.viewed": true}

type v2Case struct {
	t    *testing.T
	rt   *v2Runtime
	ev   *v2Events
	norm *v2Norm
	fx   v2Fixture
	sid  string
	// interrupted marks the abort case, so finish can fail on a text delta that
	// arrives after the turn was told to stop (muster #704 finding 1, rework 3).
	interrupted bool
	// closing is the event the scenario's turn ends with, which finish waits for.
	closing string
}

// do performs a step and records it.
func (c *v2Case) do(method, path string, body any) []byte {
	c.t.Helper()
	code, raw, err := c.rt.call(method, path, body)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	c.fx.Steps = append(c.fx.Steps, v2Step{Method: method, Path: c.norm.str(path), Body: c.norm.raw(v2JSON(body)), Status: code, Response: c.norm.raw(raw)})
	return raw
}

func v2JSON(v any) []byte {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	return b
}

// poll reads without recording: how often a client had to ask is not part of the wire.
func (c *v2Case) poll(path string, until func(raw []byte) bool, limit time.Duration) []byte {
	c.t.Helper()
	deadline := time.Now().Add(limit)
	for {
		code, raw, err := c.rt.call("GET", path, nil)
		if err == nil && code == 200 && until(raw) {
			return raw
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("GET %s: condition not met in %s (last: %d %v %s)", path, limit, code, err, truncate(raw, 200))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (c *v2Case) create(body map[string]any) {
	c.t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	body["title"] = "probe"
	body["model"] = map[string]any{"providerID": "stub", "id": "m"}
	raw := c.do("POST", "/api/session", body)
	c.sid, _ = jsonGet(raw, "data", "id").(string)
	if c.sid == "" {
		c.t.Fatalf("no session id in %s", raw)
	}
	c.norm.str(c.sid)
}

func (c *v2Case) prompt(text string) {
	c.t.Helper()
	c.do("POST", "/api/session/"+c.sid+"/prompt", map[string]any{"text": text})
}

// idle waits until the newest entry of the session's list is the idle marker.
func (c *v2Case) idle() []byte {
	c.t.Helper()
	return c.poll("/api/session/"+c.sid+"/message", func(raw []byte) bool {
		d, _ := jsonGet(raw, "data").([]any)
		if len(d) == 0 {
			return false
		}
		m, _ := d[0].(map[string]any)
		return m["type"] == "idle"
	}, 30*time.Second)
}

// eventSessionID is the session an event names, empty when it names none.
func eventSessionID(e v2Event) string {
	var o struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(e.data, &o)
	sid, _ := o.Data["sessionID"].(string)
	return sid
}

// deltasAfterInterrupt is how many text deltas for sid arrive in the stream after
// the last session.execution.interrupted for sid — the runtime's own record that it
// acted on the interrupt. AFTER is read inside the stream, not against a wall clock:
// the interrupt request returning is not the runtime acting on it, so a delta already
// in flight is delivered a few ms later by scheduling alone. A single SSE stream is
// ordered, so a delta past the interrupted event was generated after the runtime
// recorded the stop, which a wall clock taken at the request cannot say. found is
// false when the stream holds no such event for sid (or sid is empty): then nothing
// was checked, which the caller must not read as no delta (muster #704 finding 1,
// rework 3).
func deltasAfterInterrupt(evs []v2Event, sid string) (n int, found bool) {
	if sid == "" {
		return 0, false
	}
	after := -1
	for i, e := range evs {
		if e.typ == "session.execution.interrupted" && eventSessionID(e) == sid {
			after = i
		}
	}
	if after < 0 {
		return 0, false
	}
	for i, e := range evs {
		if i > after && e.typ == "session.text.delta" && eventSessionID(e) == sid {
			n++
		}
	}
	return n, true
}

// v2ClosingLimit bounds the wait for a scenario's closing event. It is far past
// any delay a loaded machine adds: reaching it means the event is not coming.
const v2ClosingLimit = 30 * time.Second

// awaitClosing waits until the stream holds the closing event of sid's turn. The
// event stream is read apart from the HTTP routes, so the session's list showing
// idle says nothing about how far the stream has been read. The error lists what
// did arrive, so an event the runtime never sent reads as that.
func (e *v2Events) awaitClosing(sid, closing string, limit time.Duration) error {
	if _, _, ok := e.waitFor(0, limit, func(ev v2Event) bool {
		return ev.typ == closing && eventSessionID(ev) == sid
	}); ok {
		return nil
	}
	var got []string
	for _, ev := range e.snapshot() {
		if s := eventSessionID(ev); s == "" || s == sid {
			got = append(got, ev.typ)
		}
	}
	return fmt.Errorf("the closing event %s of session %s did not arrive on the event stream within %s; %d event(s) did: %s",
		closing, sid, limit, len(got), strings.Join(got, ", "))
}

func (c *v2Case) finish() v2Fixture {
	c.t.Helper()
	if err := c.ev.awaitClosing(c.sid, c.closing, v2ClosingLimit); err != nil {
		c.t.Fatal(err)
	}
	// Anything the runtime sends after the closing event belongs in the comparison
	// too. Nothing announces that there is no more, so this one stays a fixed wait:
	// it can miss an extra event, never fail a run for a late one.
	time.Sleep(400 * time.Millisecond)
	// A text delta that arrives after the turn was told to stop means the runtime
	// kept streaming after the interrupt: a real difference, not timing, so the run
	// fails instead of the delta being dropped along with the ones the count hides
	// (the collapse below; muster #704 finding 1, rework 3).
	if c.interrupted {
		n, found := deltasAfterInterrupt(c.ev.snapshot(), c.sid)
		switch {
		case !found:
			c.t.Error("the stream holds no session.execution.interrupted for the session, so text after the interrupt was not checked")
		case n > 0:
			c.t.Errorf("%d text delta(s) arrived after the interrupt", n)
		}
	}
	// A streaming case collapses consecutive deltas to the first per message: how
	// many words had arrived when the interrupt landed is timing, not the turn's
	// shape (muster #704 finding 1). Only the first delta is kept, the way the
	// accumulated text is read as its first word above.
	seenDelta := map[string]bool{}
	for _, e := range c.ev.snapshot() {
		if !(strings.HasPrefix(e.typ, "session.") || strings.HasPrefix(e.typ, "permission.") || strings.HasPrefix(e.typ, "form.")) || v2Skipped[e.typ] {
			continue
		}
		var o struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(e.data, &o)
		if sid, _ := o.Data["sessionID"].(string); sid != "" && sid != c.sid {
			continue
		}
		if c.norm.stream && o.Type == "session.text.delta" {
			aid, _ := o.Data["assistantMessageID"].(string)
			if seenDelta[aid] {
				continue
			}
			seenDelta[aid] = true
		}
		c.fx.Events = append(c.fx.Events, map[string]any{"type": o.Type, "data": c.norm.value("data", o.Data)})
	}
	return c.fx
}

type v2CaseDef struct {
	name string
	// closing is the last event of the scenario's turn, as its fixture records it.
	closing string
	run     func(c *v2Case)
}

var v2Cases = []v2CaseDef{
	{"text-turn", "session.execution.succeeded", func(c *v2Case) {
		c.create(nil)
		c.prompt("say done")
		c.idle()
		c.do("GET", "/api/session/"+c.sid+"/message", nil)
		c.do("GET", "/api/session/"+c.sid, nil)
	}},
	{"tool-call", "session.execution.succeeded", func(c *v2Case) {
		c.create(nil)
		c.prompt("TOOL:shell echo hi")
		c.idle()
		c.do("GET", "/api/session/"+c.sid+"/message", nil)
	}},
	{"permission-ask", "session.execution.succeeded", func(c *v2Case) {
		// The rule rides on the create body, so it is in force from the first prompt.
		c.create(map[string]any{"permissions": []any{map[string]any{"action": "shell", "resource": "*", "effect": "ask"}}})
		c.prompt("TOOL:shell echo hi")
		raw := c.poll("/api/session/"+c.sid+"/permission", func(raw []byte) bool { d, _ := jsonGet(raw, "data").([]any); return len(d) > 0 }, 30*time.Second)
		rid, _ := jsonGet(raw, "data").([]any)[0].(map[string]any)["id"].(string)
		c.do("GET", "/api/session/"+c.sid+"/permission", nil)
		c.do("GET", "/api/permission/request", nil)
		c.do("GET", "/api/session/active", nil)
		c.do("POST", "/api/session/"+c.sid+"/permission/"+rid+"/reply", map[string]any{"decision": "once"})
		c.idle()
		c.do("GET", "/api/session/"+c.sid+"/message", nil)
	}},
	{"permission-reject", "session.execution.succeeded", func(c *v2Case) {
		c.create(map[string]any{"permissions": []any{map[string]any{"action": "shell", "resource": "*", "effect": "ask"}}})
		c.prompt("TOOL:shell echo hi")
		raw := c.poll("/api/session/"+c.sid+"/permission", func(raw []byte) bool { d, _ := jsonGet(raw, "data").([]any); return len(d) > 0 }, 30*time.Second)
		rid, _ := jsonGet(raw, "data").([]any)[0].(map[string]any)["id"].(string)
		c.do("POST", "/api/session/"+c.sid+"/permission/"+rid+"/reply", map[string]any{"decision": "reject", "message": "not here"})
		c.idle()
		c.do("GET", "/api/session/"+c.sid+"/message", nil)
	}},
	{"question-form", "session.execution.succeeded", func(c *v2Case) {
		c.create(nil)
		c.prompt(`TOOL:question {"questions":[{"question":"Pick one","header":"H","options":[{"label":"A","description":"a"},{"label":"B","description":"b"}]}]}`)
		raw := c.poll("/api/session/"+c.sid+"/form", func(raw []byte) bool { d, _ := jsonGet(raw, "data").([]any); return len(d) > 0 }, 30*time.Second)
		fid, _ := jsonGet(raw, "data").([]any)[0].(map[string]any)["id"].(string)
		c.do("GET", "/api/session/"+c.sid+"/form", nil)
		c.do("GET", "/api/form", nil)
		c.do("GET", "/api/session/active", nil)
		c.do("POST", "/api/session/"+c.sid+"/form/"+fid+"/reply", map[string]any{"answer": map[string]any{"q0": "A"}})
		c.idle()
		c.do("GET", "/api/session/"+c.sid+"/message", nil)
	}},
	{"abort", "session.execution.interrupted", func(c *v2Case) {
		// How many words had streamed when the interrupt landed is timing, not the
		// turn: read the accumulated text as its first word and keep only the first
		// delta, so the comparison does not turn on the interrupt's moment. But a
		// delta that arrives AFTER the interrupt is not timing — the runtime was
		// told to stop — and finish() fails on one (muster #704 finding 1, rework 3).
		c.norm.stream = true
		c.create(nil)
		c.prompt("SLOW go")
		if _, _, ok := c.ev.waitFor(0, 30*time.Second, func(e v2Event) bool { return e.typ == "session.text.delta" }); !ok {
			c.t.Fatal("the turn never started streaming")
		}
		c.do("GET", "/api/session/active", nil)
		c.do("POST", "/api/session/"+c.sid+"/interrupt", map[string]any{})
		c.interrupted = true
		c.idle()
		c.do("GET", "/api/session/"+c.sid+"/message", nil)
		c.do("GET", "/api/session/"+c.sid, nil)
	}},
	{"failed-turn", "session.execution.failed", func(c *v2Case) {
		c.create(nil)
		c.prompt("FAILTURN")
		c.idle()
		c.do("GET", "/api/session/"+c.sid+"/message", nil)
		c.do("GET", "/api/session/"+c.sid, nil)
	}},
}

func v2FixturePath(name string) string { return filepath.Join("testdata", "v2", name+".json") }

func v2Canon(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

// v2FirstDiff names the first line where two canonical renderings differ.
func v2FirstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var a, b string
		if i < len(w) {
			a = w[i]
		}
		if i < len(g) {
			b = g[i]
		}
		if a != b {
			return fmt.Sprintf("line %d\n  recorded: %s\n  this run: %s", i+1, strings.TrimSpace(a), strings.TrimSpace(b))
		}
	}
	return "identical"
}

func TestV2Probe_Binary(t *testing.T) {
	bin := requireV2Probe(t)
	ver := v2Version(t, bin)
	t.Logf("binary %s version %s sha256 %s", bin, ver, v2Sum(t, bin))
	if !strings.HasPrefix(ver, "2.") {
		t.Fatalf("%s is %s, not a 2.x release", bin, ver)
	}
}

// Every case runs against its own server, so one case's session never changes
// what another sees, and a replay cannot pass on state an earlier case left.
func TestV2Probe_Fixtures(t *testing.T) {
	bin := requireV2Probe(t)
	ver := v2Version(t, bin)
	record := os.Getenv(v2RecordEnv) == "1"
	for _, def := range v2Cases {
		def := def
		t.Run(def.name, func(t *testing.T) {
			stub := newV2Stub(t)
			// OPENCODE_DISABLE_FILEWATCHER is what keeps a start from freezing (ADR 575);
			// the probe turns it on so that what it records is the turn, not the freeze.
			rt := startV2(t, stub, v2Opts{bin: bin, env: map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1"}})
			if _, ok := rt.ready(60 * time.Second); !ok {
				t.Fatalf("the server never answered %s; log:\n%s", rt.readyPath(), readLog(rt.log))
			}
			c := &v2Case{t: t, rt: rt, ev: rt.subscribe(), norm: newV2Norm(rt.work, ver), closing: def.closing}
			c.fx = v2Fixture{Case: def.name, Binary: ver}
			def.run(c)
			got := c.finish()
			if record {
				if err := os.MkdirAll(filepath.Dir(v2FixturePath(def.name)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(v2FixturePath(def.name), []byte(v2Canon(got)+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			raw, err := os.ReadFile(v2FixturePath(def.name))
			if err != nil {
				t.Fatalf("no fixture (record one with %s=1): %v", v2RecordEnv, err)
			}
			var want v2Fixture
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			// What a replay compares is the wire, not the version that recorded it.
			want.Binary, got.Binary = "", ""
			if w, g := v2Canon(want), v2Canon(got); w != g {
				t.Fatalf("%s: the server's answers differ from testdata/v2/%s.json, first at %s", def.name, def.name, v2FirstDiff(w, g))
			}
		})
	}
}

func readLog(path string) string {
	b, _ := os.ReadFile(path)
	return truncate(b, 2000)
}

// ---- permission rules from the first prompt -----------------------------------

// A 2.x server answers HTTP before it has loaded its configuration. In that window
// its default agent holds the default rules, and a rule only the configuration
// names is not in it yet (the log line below says whether the window was seen).
// What this test holds is the part that matters: a prompt sent in the window is not
// run under the default rules. The runtime holds the prompt until the configuration
// is loaded, and a rule sent in the session-create body is in force from the start.
func TestV2Probe_PermissionRulesHoldFromFirstPrompt(t *testing.T) {
	bin := requireV2Probe(t)
	ask := []any{map[string]any{"action": "shell", "resource": "*", "effect": "ask"}}
	for _, arm := range []string{"create-body", "config-file"} {
		arm := arm
		t.Run(arm, func(t *testing.T) {
			for run := 0; run < 4; run++ {
				stub := newV2Stub(t)
				o := v2Opts{bin: bin, env: map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1"}}
				if arm == "config-file" {
					o.config = map[string]any{"permission": map[string]any{"bash": "ask"}}
				}
				rt := startV2(t, stub, o)
				if _, ok := rt.ready(60 * time.Second); !ok {
					t.Fatalf("never ready: %s", readLog(rt.log))
				}
				// The default agent's rules at the moment the server first answered.
				_, raw, _ := rt.call("GET", "/api/agent/build", nil)
				early := strings.Contains(string(raw), `"effect":"ask","resource":"*"`) || strings.Contains(string(raw), `"resource":"*","effect":"ask"`)
				body := map[string]any{"title": "p", "model": map[string]any{"providerID": "stub", "id": "m"}}
				if arm == "create-body" {
					body["permissions"] = ask
				}
				sid, _ := jsonGet(rt.must("POST", "/api/session", body), "data", "id").(string)
				rt.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": "TOOL:shell echo hi"})
				asked := false
				for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline) && !asked; time.Sleep(50 * time.Millisecond) {
					_, raw, _ := rt.call("GET", "/api/session/"+sid+"/permission", nil)
					d, _ := jsonGet(raw, "data").([]any)
					asked = len(d) > 0
					if _, raw, _ := rt.call("GET", "/api/session/"+sid+"/message", nil); strings.Contains(string(raw), `"status":"completed"`) && !asked {
						t.Fatalf("run %d: the shell tool ran with no ask, under rules the %s names", run, arm)
					}
				}
				if !asked {
					t.Fatalf("run %d: no ask in 30 s; log:\n%s", run, readLog(rt.log))
				}
				t.Logf("%s run %d: ask raised; the default agent lacked the %s rule when the server first answered (the window was open): %v", arm, run, arm, !early)
				rt.stop()
			}
		})
	}
}

// ---- tool processes and the server --------------------------------------------

func v2Alive(marker string) bool {
	return exec.Command("pgrep", "-f", marker).Run() == nil
}

// A process the model starts through the shell tool: does it end when the server is
// ended? Ended two ways: SIGKILL to the server's process group, which is how a
// supervisor ends it, and SIGTERM to the server alone.
func TestV2Probe_ToolProcessesDieWithServer(t *testing.T) {
	bin := requireV2Probe(t)
	for _, mode := range []string{"sigkill-group", "sigterm-server"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			stub := newV2Stub(t)
			rt := startV2(t, stub, v2Opts{bin: bin, env: map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1"}})
			if _, ok := rt.ready(60 * time.Second); !ok {
				t.Fatalf("never ready: %s", readLog(rt.log))
			}
			n := 31000 + os.Getpid()%9000 + len(mode)
			dtArg := fmt.Sprintf("%d3", n)
			fg, bg, dt := fmt.Sprintf("sleep %d1", n), fmt.Sprintf("sleep %d2", n), "sleep "+dtArg
			defer func() {
				for _, m := range []string{fg, bg, dt} {
					_ = exec.Command("pkill", "-f", m).Run()
				}
			}()
			for _, cmd := range []string{fg, bg + " & echo started", detachedCommand("sleep", dtArg) + " & echo detached"} {
				sid, _ := jsonGet(rt.must("POST", "/api/session", map[string]any{"title": "p", "model": map[string]any{"providerID": "stub", "id": "m"}}), "data", "id").(string)
				rt.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": "TOOL:shell " + cmd})
			}
			appeared := time.Now()
			deadline := time.Now().Add(30 * time.Second)
			for !(v2Alive(fg) && v2Alive(bg) && v2Alive(dt)) && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if !v2Alive(fg) {
				t.Fatal("the model's foreground process never started")
			}
			t.Logf("%s: the three processes appeared within %s of the last prompt (muster #770)",
				mode, time.Since(appeared).Round(time.Millisecond))
			if mode == "sigkill-group" {
				_ = syscall.Kill(-rt.cmd.Process.Pid, syscall.SIGKILL)
			} else {
				_ = rt.cmd.Process.Signal(syscall.SIGTERM)
			}
			<-rt.done
			ended := time.Now()
			// Time for what the server ended to be gone. A foreground process that
			// should have died is given longer before it counts as a survivor.
			time.Sleep(2 * time.Second)
			for deadline := time.Now().Add(30 * time.Second); v2Alive(fg) && time.Now().Before(deadline); {
				time.Sleep(100 * time.Millisecond)
			}
			t.Logf("%s: the foreground process was gone %s after the server ended (the 2s settle included, muster #770)",
				mode, time.Since(ended).Round(time.Millisecond))
			t.Logf("%s: after the server ended — foreground survives: %v, backgrounded with &: %v, detached: %v",
				mode, v2Alive(fg), v2Alive(bg), v2Alive(dt))
			if v2Alive(fg) {
				t.Errorf("a process the model started in the foreground outlived the server")
			}
		})
	}
}

// ---- speed, freeze and memory, two versions side by side ------------------------

type v2Arm struct {
	name string
	v1   bool
	bin  string
	env  map[string]string
}

func v2Arms(t *testing.T) []v2Arm {
	t.Helper()
	v2 := requireV2Probe(t)
	v1 := requireV1Probe(t)
	return []v2Arm{
		{"1.x default", true, v1, nil},
		{"1.x EXPERIMENTAL_DISABLE_FILEWATCHER", true, v1, map[string]string{"OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER": "1"}},
		{"2.x default", false, v2, nil},
		{"2.x EXPERIMENTAL_DISABLE_FILEWATCHER", false, v2, map[string]string{"OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER": "1"}},
		{"2.x DISABLE_FILEWATCHER", false, v2, map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1"}},
	}
}

func v2BenchRuns(t *testing.T) int {
	t.Helper()
	n, _ := strconv.Atoi(os.Getenv(v2BenchEnv))
	if n <= 0 {
		t.Skip("set " + v2BenchEnv + "=<runs per arm> to measure")
	}
	return n
}

func v2RSSKB(pid int) int {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return -1
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return n
}

// v2CPUTicks is the process's own user plus system time, in clock ticks (Linux).
func v2CPUTicks(pid int) int {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return -1
	}
	s := string(raw)
	f := strings.Fields(s[strings.LastIndex(s, ")")+2:])
	if len(f) < 13 {
		return -1
	}
	u, _ := strconv.Atoi(f[11])
	k, _ := strconv.Atoi(f[12])
	return u + k
}

// a turn, in either line's own words
type v2Turn struct {
	rt      *v2Runtime
	ev      *v2Events
	sid     string
	idles   int
	deltaAt time.Time
	idleAt  time.Time
	sentAt  time.Time
	accept  time.Duration
}

func (r *v2Runtime) newSession() string {
	r.t.Helper()
	if r.opts.v1 {
		sid, _ := jsonGet(r.must("POST", "/session", map[string]any{}), "id").(string)
		return sid
	}
	sid, _ := jsonGet(r.must("POST", "/api/session", map[string]any{"title": "p", "model": map[string]any{"providerID": "stub", "id": "m"}}), "data", "id").(string)
	return sid
}

func (r *v2Runtime) isDelta(e v2Event) bool {
	if r.opts.v1 {
		return e.typ == "message.part.delta"
	}
	return e.typ == "session.text.delta"
}

func (r *v2Runtime) isIdle(e v2Event) bool {
	if r.opts.v1 {
		return e.typ == "session.idle"
	}
	return e.typ == "session.execution.succeeded" || e.typ == "session.execution.failed"
}

// turn sends one prompt and waits for the session to go idle; ok is false when it
// did not within the limit.
func (r *v2Runtime) turn(ev *v2Events, sid, text string, limit time.Duration) (tr v2Turn, ok bool) {
	from := len(ev.snapshot())
	tr = v2Turn{rt: r, ev: ev, sid: sid, sentAt: time.Now()}
	var code int
	var err error
	if r.opts.v1 {
		code, _, err = r.call("POST", "/session/"+sid+"/prompt_async", map[string]any{
			"model": map[string]any{"providerID": "stub", "modelID": "m"},
			"parts": []any{map[string]any{"type": "text", "text": text}}})
	} else {
		code, _, err = r.call("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": text})
	}
	tr.accept = time.Since(tr.sentAt)
	if err != nil || code/100 != 2 {
		return tr, false
	}
	if d, _, ok := ev.waitFor(from, limit, r.isDelta); ok {
		tr.deltaAt = d.at
	}
	e, _, ok := ev.waitFor(from, limit, r.isIdle)
	tr.idleAt = e.at
	return tr, ok
}

// completedAt is the server's own time for the end of the newest answer.
func (r *v2Runtime) completedAt(sid string) time.Time {
	var best float64
	if r.opts.v1 {
		_, raw, _ := r.call("GET", "/session/"+sid+"/message", nil)
		var ms []struct {
			Info struct {
				Role string `json:"role"`
				Time struct {
					Completed float64 `json:"completed"`
				} `json:"time"`
			} `json:"info"`
		}
		_ = json.Unmarshal(raw, &ms)
		for _, m := range ms {
			if m.Info.Role == "assistant" && m.Info.Time.Completed > best {
				best = m.Info.Time.Completed
			}
		}
	} else {
		_, raw, _ := r.call("GET", "/api/session/"+sid+"/message", nil)
		var ms struct {
			Data []struct {
				Type string `json:"type"`
				Time struct {
					Completed float64 `json:"completed"`
				} `json:"time"`
			} `json:"data"`
		}
		_ = json.Unmarshal(raw, &ms)
		for _, m := range ms.Data {
			if m.Type == "assistant" && m.Time.Completed > best {
				best = m.Time.Completed
			}
		}
	}
	if best == 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(best))
}

type v2Sample struct {
	hung                            bool
	ready, accept, first, idle, lag float64 // milliseconds
	rssStart, rssLong               int     // KiB, main process
	silence                         float64 // longest stretch with no answer to a probe, milliseconds
	peakCPU                         float64 // busiest second, in cores
	zombies                         int
	unreadyOrHungReason             string
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// v2Probe watches a runtime from outside while it works: a probe every 250 ms, and
// the process's CPU. It stops when stop is closed.
func v2Probe(r *v2Runtime, stop <-chan struct{}) (maxGap time.Duration, peakCPU float64) {
	last := time.Now()
	c := &http.Client{Timeout: time.Second}
	prevT, prevTicks := time.Now(), v2CPUTicks(r.cmd.Process.Pid)
	for {
		select {
		case <-stop:
			return
		case <-time.After(250 * time.Millisecond):
		}
		req, _ := http.NewRequest("GET", r.base+r.readyPath(), nil)
		req.SetBasicAuth(v2User, v2Password)
		if resp, err := c.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if gap := time.Since(last); gap > maxGap {
				maxGap = gap
			}
			last = time.Now()
		}
		if gap := time.Since(last); gap > maxGap {
			maxGap = gap
		}
		now, ticks := time.Now(), v2CPUTicks(r.cmd.Process.Pid)
		if ticks >= 0 && prevTicks >= 0 && now.Sub(prevT) >= time.Second {
			if cpu := float64(ticks-prevTicks) / 100 / now.Sub(prevT).Seconds(); cpu > peakCPU {
				peakCPU = cpu
			}
			prevT, prevTicks = now, ticks
		}
	}
}

func v2Zombies(pid int) int {
	out, _ := exec.Command("ps", "-o", "stat=", "--ppid", strconv.Itoa(pid)).Output()
	n := 0
	for _, l := range strings.Fields(string(out)) {
		if strings.HasPrefix(l, "Z") {
			n++
		}
	}
	return n
}

// sample starts one runtime and takes what the tables need. long is the number of
// further turns to run before the second memory reading.
func v2SampleOne(t *testing.T, stub *v2Stub, a v2Arm, work string, long int) v2Sample {
	t.Helper()
	home, err := os.MkdirTemp("", "v2probe-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	rt := startV2(t, stub, v2Opts{bin: a.bin, v1: a.v1, env: a.env, work: work, home: home})
	defer rt.stop()
	var s v2Sample
	d, ok := rt.ready(45 * time.Second)
	if !ok {
		s.hung, s.unreadyOrHungReason = true, "never answered"
		return s
	}
	s.ready = ms(d)
	stop := make(chan struct{})
	gapC := make(chan [2]float64, 1)
	go func() {
		g, c := v2Probe(rt, stop)
		gapC <- [2]float64{ms(g), c}
	}()
	ev := rt.subscribe()
	sid := rt.newSession()
	tr, ok := rt.turn(ev, sid, "say done", 40*time.Second)
	close(stop)
	g := <-gapC
	s.silence, s.peakCPU = g[0], g[1]
	if !ok {
		s.hung, s.unreadyOrHungReason = true, "first turn never finished"
		return s
	}
	s.accept, s.first, s.idle = ms(tr.accept), ms(tr.deltaAt.Sub(tr.sentAt)), ms(tr.idleAt.Sub(tr.sentAt))
	if c := rt.completedAt(sid); !c.IsZero() {
		s.lag = ms(tr.idleAt.Sub(c))
	}
	s.zombies = v2Zombies(rt.cmd.Process.Pid)
	time.Sleep(2 * time.Second)
	s.rssStart = v2RSSKB(rt.cmd.Process.Pid)
	for i := 0; i < long; i++ {
		if _, ok := rt.turn(ev, sid, "TOOL:"+map[bool]string{true: "bash", false: "shell"}[a.v1]+" echo "+strconv.Itoa(i), 40*time.Second); !ok {
			break
		}
	}
	time.Sleep(time.Second)
	s.rssLong = v2RSSKB(rt.cmd.Process.Pid)
	return s
}

func v2Quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return -1
	}
	c := append([]float64(nil), xs...)
	for i := 1; i < len(c); i++ {
		for j := i; j > 0 && c[j] < c[j-1]; j-- {
			c[j], c[j-1] = c[j-1], c[j]
		}
	}
	i := int(q*float64(len(c))+0.5) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(c) {
		i = len(c) - 1
	}
	return c[i]
}

func v2Report(t *testing.T, title string, rows [][]string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("\n" + title + "\n")
	for i, r := range rows {
		b.WriteString("| " + strings.Join(r, " | ") + " |\n")
		if i == 0 {
			b.WriteString("|" + strings.Repeat("---|", len(r)) + "\n")
		}
	}
	t.Log(b.String())
	if out := os.Getenv("FLEET_OPENCODE_V2_BENCH_OUT"); out != "" {
		f, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = f.WriteString(b.String())
			f.Close()
		}
	}
}

func f0(x float64) string { return strconv.FormatFloat(x, 'f', 0, 64) }

// The arms run one after another in turn, so a slow minute on the machine lands on
// every arm alike. Each run is a fresh server in an empty directory.
func TestV2Probe_Speed(t *testing.T) {
	arms := v2Arms(t)
	runs := v2BenchRuns(t)
	long := 30
	if v := os.Getenv("FLEET_OPENCODE_V2_LONG_TURNS"); v != "" {
		long, _ = strconv.Atoi(v)
	}
	stub := newV2Stub(t)
	samples := make([][]v2Sample, len(arms))
	for i := 0; i < runs; i++ {
		for k, a := range arms {
			work, _ := os.MkdirTemp("", "v2probe-work-")
			samples[k] = append(samples[k], v2SampleOne(t, stub, a, work, long))
			os.RemoveAll(work)
		}
	}
	for k, a := range arms {
		t.Logf("%s: %s", a.name, v2Version(t, a.bin))
		_ = k
	}
	rows := [][]string{{"arm (median / p95, ms)", "runs", "hung", "start to ready", "prompt accepted", "to first token", "to idle", "event lag", "RSS after start MiB", "RSS after " + strconv.Itoa(long) + " turns MiB"}}
	for k, a := range arms {
		var rd, ac, fi, id, lg, r0, r1 []float64
		hung := 0
		for _, s := range samples[k] {
			if s.hung {
				hung++
				continue
			}
			rd, ac, fi, id, lg = append(rd, s.ready), append(ac, s.accept), append(fi, s.first), append(id, s.idle), append(lg, s.lag)
			r0, r1 = append(r0, float64(s.rssStart)/1024), append(r1, float64(s.rssLong)/1024)
		}
		cell := func(x []float64) string { return f0(v2Quantile(x, .5)) + " / " + f0(v2Quantile(x, .95)) }
		rows = append(rows, []string{a.name, strconv.Itoa(len(samples[k])), strconv.Itoa(hung), cell(rd), cell(ac), cell(fi), cell(id), cell(lg), cell(r0), cell(r1)})
	}
	v2Report(t, "Speed, one server at a time, empty working directory", rows)
}

// A mid-size repository with one real worktree per runtime, so the start-of-turn git
// work is real. The files are small and many: it is the count that costs.
func v2MidRepo(t *testing.T) string {
	t.Helper()
	repo, err := os.MkdirTemp("", "v2probe-repo-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(repo) })
	git := func(dir string, args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "user.email=probe@example.invalid", "-c", "user.name=probe", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git(repo, "init", "-q", "-b", "main")
	for d := 0; d < 60; d++ {
		dir := filepath.Join(repo, fmt.Sprintf("pkg%02d", d))
		_ = os.MkdirAll(dir, 0o755)
		for f := 0; f < 50; f++ {
			_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%03d.txt", f)), []byte(strings.Repeat(fmt.Sprintf("line %d %d\n", d, f), 40)), 0o644)
		}
	}
	git(repo, "add", "-A")
	git(repo, "commit", "-q", "-m", "seed")
	return repo
}

// N servers started together, each in its own git worktree, each given one turn.
// Per server: whether it answered at all, how long until the first streamed token,
// the longest stretch it answered nothing, its busiest second, and any child left
// unreaped.
func TestV2Probe_StartedTogether(t *testing.T) {
	arms := v2Arms(t)
	runs := v2BenchRuns(t)
	k := 10
	if v := os.Getenv("FLEET_OPENCODE_V2_PARALLEL"); v != "" {
		k, _ = strconv.Atoi(v)
	}
	rounds := (runs + k - 1) / k
	repo := v2MidRepo(t)
	stub := newV2Stub(t)
	rows := [][]string{{"arm", "servers", "froze", "to first token ms (median / p95)", "longest silence ms (median / max)", "busiest second, cores (median / max)", "unreaped children"}}
	for _, a := range arms {
		var all []v2Sample
		for r := 0; r < rounds; r++ {
			out := make([]v2Sample, k)
			var wg sync.WaitGroup
			for i := 0; i < k; i++ {
				wt, _ := os.MkdirTemp("", "v2probe-wt-")
				os.RemoveAll(wt)
				cmd := exec.Command("git", "worktree", "add", "-q", "--detach", wt)
				cmd.Dir = repo
				if o, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("worktree: %v %s", err, o)
				}
				wg.Add(1)
				go func(i int, wt string) {
					defer wg.Done()
					defer os.RemoveAll(wt)
					out[i] = v2SampleOne(t, stub, a, wt, 0)
				}(i, wt)
			}
			wg.Wait()
			all = append(all, out...)
		}
		var first, sil, cpu []float64
		froze, zomb := 0, 0
		for _, s := range all {
			zomb += s.zombies
			if s.hung {
				froze++
				continue
			}
			first, sil, cpu = append(first, s.first), append(sil, s.silence), append(cpu, s.peakCPU)
		}
		rows = append(rows, []string{a.name, strconv.Itoa(len(all)), strconv.Itoa(froze),
			f0(v2Quantile(first, .5)) + " / " + f0(v2Quantile(first, .95)),
			f0(v2Quantile(sil, .5)) + " / " + f0(v2Quantile(sil, 1)),
			strconv.FormatFloat(v2Quantile(cpu, .5), 'f', 2, 64) + " / " + strconv.FormatFloat(v2Quantile(cpu, 1), 'f', 2, 64),
			strconv.Itoa(zomb)})
	}
	v2Report(t, fmt.Sprintf("%d servers started together, each in its own worktree of a repository of 3000 files", k), rows)
}

// ---- a session made on one line, opened on the other ----------------------------

func v2Copy(t *testing.T, src, dst string) {
	t.Helper()
	if out, err := exec.Command("cp", "-a", src, dst).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
}

func v2MessageCount(rt *v2Runtime, sid string) int {
	if rt.opts.v1 {
		_, raw, _ := rt.call("GET", "/session/"+sid+"/message", nil)
		var a []any
		_ = json.Unmarshal(raw, &a)
		return len(a)
	}
	_, raw, _ := rt.call("GET", "/api/session/"+sid+"/message", nil)
	a, _ := jsonGet(raw, "data").([]any)
	return len(a)
}

// A 1.x session that holds messages and a tool call is opened on 2.x, and the copy
// 2.x has touched is opened again on 1.x. Work is on copies throughout.
func TestV2Probe_SessionDataBothWays(t *testing.T) {
	v2 := requireV2Probe(t)
	v1 := requireV1Probe(t)
	stub := newV2Stub(t)
	root := t.TempDir()
	work := filepath.Join(root, "work")
	_ = os.MkdirAll(work, 0o755)
	origin := filepath.Join(root, "origin")
	rt := startV2(t, stub, v2Opts{bin: v1, v1: true, home: origin, work: work, env: map[string]string{"OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER": "1"}})
	if _, ok := rt.ready(60 * time.Second); !ok {
		t.Fatalf("1.x never ready: %s", readLog(rt.log))
	}
	ev := rt.subscribe()
	sid := rt.newSession()
	for _, text := range []string{"say done", "TOOL:bash echo hi"} {
		if _, ok := rt.turn(ev, sid, text, 40*time.Second); !ok {
			t.Fatalf("1.x turn %q did not finish", text)
		}
	}
	n1 := v2MessageCount(rt, sid)
	rt.stop()
	t.Logf("1.x wrote a session with %d messages", n1)

	open := func(label, home string, bin string, isV1 bool) *v2Runtime {
		o := v2Opts{bin: bin, v1: isV1, home: home, work: work, env: map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1", "OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER": "1"}}
		r := startV2(t, stub, o)
		if _, ok := r.ready(60 * time.Second); !ok {
			t.Logf("%s: the server never answered. log:\n%s", label, readLog(r.log))
			return nil
		}
		return r
	}
	onTwo := filepath.Join(root, "on2")
	control := filepath.Join(root, "control")
	v2Copy(t, origin, onTwo)
	v2Copy(t, origin, control)

	r2 := open("2.x on a copy", onTwo, v2, false)
	if r2 == nil {
		t.Fatal("2.x did not start on a 1.x data directory")
	}
	if _, raw, _ := r2.call("GET", "/api/experimental/migration/v1", nil); len(raw) > 0 {
		t.Logf("2.x migration status: %s", truncate(raw, 300))
	}
	// The server may answer before the move is done, but mostly answers nothing
	// while it runs; until GET /api/experimental/migration/v1 says "completed" a
	// moved session can read as not found, and an interrupted move starts again
	// from zero. So "the move is complete before the server answers" is not a
	// guarantee (muster #770).
	var (
		code   int
		raw    []byte
		listed bool
	)
	listedSince := time.Now()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		code, raw, _ = r2.call("GET", "/api/session", nil)
		if listed = strings.Contains(string(raw), sid); listed || time.Now().After(deadline) {
			break
		}
	}
	t.Logf("2.x lists the 1.x session: %v (status %d) after %s", listed, code, time.Since(listedSince).Round(time.Millisecond))
	n2 := v2MessageCount(r2, sid)
	t.Logf("2.x reads %d messages of the session (1.x wrote %d)", n2, n1)
	ev2 := r2.subscribe()
	_, continued := r2.turn(ev2, sid, "say done", 40*time.Second)
	t.Logf("2.x continues the 1.x session with a new prompt: %v; messages now %d", continued, v2MessageCount(r2, sid))
	r2.stop()
	if !listed {
		t.Errorf("2.x does not list a session 1.x wrote")
	}

	if r := open("1.x on the copy 2.x touched", onTwo, v1, true); r != nil {
		t.Logf("1.x on the copy 2.x touched: answers; messages %d", v2MessageCount(r, sid))
		r.stop()
	} else {
		t.Logf("1.x on the copy 2.x touched: does not start")
	}
	if r := open("1.x on the untouched copy", control, v1, true); r != nil {
		t.Logf("1.x on the untouched copy: answers; messages %d", v2MessageCount(r, sid))
		r.stop()
	} else {
		t.Errorf("1.x does not start on its own, untouched data")
	}
}
