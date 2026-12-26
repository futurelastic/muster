package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/futurelastic/muster/internal/compat"
)

// muster #797: the 2.x suite of the compat check, against a synthetic runtime
// that answers what 2.6.6 answered in one recorded run of the check
// (testdata/v2compat: that run's captures, with ids, the directory, the port and
// the marker replaced by placeholders).

var v2CompatMarker = regexp.MustCompile(`muster-readiness-([0-9a-f]{32})`)

func v2CompatSample(t *testing.T, name string) any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "v2compat", name+".json"))
	if err != nil {
		t.Fatalf("reading the sample: %v", err)
	}
	v, err := decodeShapeJSON(raw)
	if err != nil {
		t.Fatalf("decoding the sample %s: %v", name, err)
	}
	return v
}

// v2CompatServer is a 2.x runtime for one turn: a prompt parks the session on
// the ask, the reply finishes it.
type v2CompatServer struct {
	*httptest.Server
	t *testing.T

	mutate      map[string]func(any)
	noAsk       bool
	noMessages  bool
	refuseSends bool

	mu            sync.Mutex
	dir           string
	parked, ended bool
	frames        chan any
	paths         []string
}

func newV2CompatServer(t *testing.T, tune func(*v2CompatServer)) *v2CompatServer {
	t.Helper()
	s := &v2CompatServer{t: t, mutate: map[string]func(any){}, frames: make(chan any, 100)}
	if tune != nil {
		tune(s)
	}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

// sample is the named answer, changed as the test asked, with the placeholders a
// real server would fill from the session filled in.
func (s *v2CompatServer) sample(name string) any {
	v := v2CompatSample(s.t, name)
	if m := s.mutate[name]; m != nil {
		m(v)
	}
	raw, _ := json.Marshal(v)
	s.mu.Lock()
	dir := s.dir
	s.mu.Unlock()
	token := ""
	if cfg, err := os.ReadFile(filepath.Join(dir, permissionConfigRel)); err == nil {
		if m := v2CompatMarker.FindSubmatch(cfg); m != nil {
			token = string(m[1])
		}
	}
	quoted, _ := json.Marshal(dir)
	raw = bytes.ReplaceAll(raw, []byte(`\u003cdir\u003e`), quoted[1:len(quoted)-1])
	raw = bytes.ReplaceAll(raw, []byte(`\u003cmarker\u003e`), []byte(token))
	out, err := decodeShapeJSON(raw)
	if err != nil {
		s.t.Errorf("filling the sample %s: %v", name, err)
	}
	return out
}

// emit sends the sample's frames of the given types on the event stream.
func (s *v2CompatServer) emit(types ...string) {
	frames := s.sample("events").([]any)
	for _, typ := range types {
		for _, f := range frames {
			if f.(map[string]any)["type"] == typ {
				s.frames <- f
			}
		}
	}
}

func (s *v2CompatServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	s.mu.Lock()
	s.paths = append(s.paths, path)
	parked, ended := s.parked, s.ended
	s.mu.Unlock()
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	set := func(parked, ended bool) {
		s.mu.Lock()
		s.parked, s.ended = parked, ended
		s.mu.Unlock()
	}
	switch {
	case path == "/api/event":
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v any) {
			raw, _ := json.Marshal(v)
			_, _ = io.WriteString(w, "data: "+string(raw)+"\n\n")
			w.(http.Flusher).Flush()
		}
		send(map[string]any{"type": "server.connected", "data": map[string]any{}})
		for {
			select {
			case f := <-s.frames:
				send(f)
			case <-r.Context().Done():
				return
			}
		}
	case path == "/api/session" && r.Method == http.MethodPost:
		var body struct {
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.dir = body.Location.Directory
		s.mu.Unlock()
		reply(s.sample("session"))
	case path == "/api/session/ses_sample":
		reply(s.sample("session"))
	case strings.HasSuffix(path, "/prompt"):
		if s.refuseSends {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		set(!s.noAsk, s.noAsk)
		if s.noAsk {
			s.emit("session.execution.started", "session.step.started", "session.step.ended", "session.execution.succeeded")
		} else {
			s.emit("session.execution.started", "session.step.started", "permission.asked")
		}
		reply(map[string]any{"data": map[string]any{}})
	case strings.HasSuffix(path, "/reply"):
		set(false, true)
		s.emit("permission.replied", "session.step.ended", "session.execution.succeeded")
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(path, "/interrupt"):
		set(false, true)
		w.WriteHeader(http.StatusNoContent)
	case path == "/api/permission/request":
		v := s.sample("permissions")
		if !parked {
			v = map[string]any{"data": []any{}}
		}
		reply(v)
	case path == "/api/session/active":
		v := s.sample("active")
		if !parked {
			v = map[string]any{"data": map[string]any{}}
		}
		reply(v)
	case path == "/api/session/ses_sample/message":
		if !ended || s.noMessages {
			reply(map[string]any{"data": []any{}})
			return
		}
		reply(s.sample("messages"))
	case path == "/api/agent":
		reply(s.sample("agents"))
	case path == "/api/config":
		reply(s.sample("config"))
	case path == "/api/provider":
		reply(s.sample("providers"))
	case path == "/api/model":
		reply(s.sample("models"))
	default:
		s.t.Errorf("the check asked a route no 2.x session uses: %s %s", r.Method, path)
		http.NotFound(w, r)
	}
}

func runV2Compat(t *testing.T, version string, tune func(*v2CompatServer)) (map[string]compat.Result, compat.Report, *v2CompatServer) {
	t.Helper()
	srv := newV2CompatServer(t, tune)
	rep, err := RunCompat(context.Background(), CompatOptions{
		BaseURL: srv.URL, Version: version, Username: wire2Username, Password: "secret",
		Log: io.Discard, Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("RunCompat: %v", err)
	}
	checks := map[string]compat.Result{}
	for _, c := range rep.Checks {
		checks[c.ID] = c
	}
	return checks, rep, srv
}

func TestOpencodeCompatWire2PassesOnTheRecordedAnswers(t *testing.T) {
	checks, rep, _ := runV2Compat(t, "2.6.6", nil)
	if !rep.Pass || len(checks) != len(compat.CatalogueFor(compat.RuntimeOpencode)) {
		t.Errorf("pass=%v with %d checks", rep.Pass, len(checks))
	}
	for id, c := range checks {
		if !c.Pass {
			t.Errorf("%s did not pass: %s", id, c.Detail)
		}
	}
	// The two that 1.x can only pass on empty lists observe an entry here.
	for id, want := range map[string]string{"O-PERMISSION": "on a listed ask", "O-STATUS": "on the running session"} {
		if !strings.Contains(checks[id].Detail, want) {
			t.Errorf("%s does not say an entry was observed: %s", id, checks[id].Detail)
		}
	}
}

// at walks a decoded sample: a string steps into an object, an int into an array.
func at(v any, steps ...any) any {
	for _, s := range steps {
		switch k := s.(type) {
		case string:
			v = v.(map[string]any)[k]
		case int:
			v = v.([]any)[k]
		}
	}
	return v
}

func renameKey(v any, key string) {
	m := v.(map[string]any)
	m[key+"Renamed"] = m[key]
	delete(m, key)
}

// messageOfType is the first recorded message of a type.
func messageOfType(v any, typ string) any {
	for _, m := range at(v, "data").([]any) {
		if m.(map[string]any)["type"] == typ {
			return m
		}
	}
	return nil
}

func TestOpencodeCompatWire2NamesAChangedAnswerByItsPath(t *testing.T) {
	for _, tc := range []struct {
		name, sample, check, want string
		mutate                    func(any)
	}{
		{"permission action renamed", "permissions", "O-PERMISSION", "data[0].action",
			func(v any) { renameKey(at(v, "data", 0), "action") }},
		{"permission envelope renamed", "permissions", "O-PERMISSION", "data: want array",
			func(v any) { renameKey(v, "data") }},
		{"session directory renamed", "session", "O-SESSION", "data.location.directory",
			func(v any) { renameKey(at(v, "data", "location"), "directory") }},
		{"token count retyped", "messages", "O-MESSAGE", "tokens.cache.read",
			func(v any) {
				at(messageOfType(v, "assistant"), "tokens", "cache").(map[string]any)["read"] = "0"
			}},
		{"message type renamed", "messages", "O-MESSAGE", "data[0].type",
			func(v any) { renameKey(at(v, "data", 0), "type") }},
		{"config info renamed", "config", "O-CONFIG", "[0].info",
			func(v any) { renameKey(at(v, 0), "info") }},
		{"config model renamed", "config", "O-CONFIG", "model",
			func(v any) { renameKey(at(v, 2, "info", "model"), "model") }},
		{"agent model id renamed", "agents", "O-AGENT", "data[1].model.id",
			func(v any) { renameKey(at(v, "data", 1, "model"), "id") }},
		{"an agent without the marker", "agents", "O-AGENT", "data[0].permissions",
			func(v any) { at(v, "data", 0).(map[string]any)["permissions"] = []any{} }},
		{"model provider renamed", "models", "O-CONFIG", "data[0].providerID",
			func(v any) { renameKey(at(v, "data", 0), "providerID") }},
		{"event session renamed", "events", "O-EVENT", "session.step.started",
			func(v any) {
				for _, f := range v.([]any) {
					if at(f, "type") == "session.step.started" {
						renameKey(at(f, "data"), "sessionID")
					}
				}
			}},
		{"stored rules on a new session", "session", "O-SESSION", "stored permission rules",
			func(v any) { at(v, "data").(map[string]any)["permissions"] = []any{map[string]any{}} }},
		{"a message from another provider", "messages", "O-MESSAGE", `"elsewhere"`,
			func(v any) {
				at(messageOfType(v, "assistant"), "model").(map[string]any)["providerID"] = "elsewhere"
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks, rep, _ := runV2Compat(t, "2.6.6", func(s *v2CompatServer) { s.mutate[tc.sample] = tc.mutate })
			c := checks[tc.check]
			if rep.Pass && c.Gate == compat.GateMust {
				t.Error("the run certified a changed answer")
			}
			if c.Pass || c.Error {
				t.Fatalf("%s: pass=%v error=%v, want a failure: %s", tc.check, c.Pass, c.Error, c.Detail)
			}
			if !strings.Contains(c.Detail, tc.want) {
				t.Errorf("%s does not name %q: %s", tc.check, tc.want, c.Detail)
			}
		})
	}
}

func TestOpencodeCompatWire2FailsATurnThatNeverAsks(t *testing.T) {
	checks, _, _ := runV2Compat(t, "2.6.6", func(s *v2CompatServer) { s.noAsk = true })
	if c := checks["O-PERMISSION"]; c.Pass || c.Error || !strings.Contains(c.Detail, "no permission ask") {
		t.Errorf("O-PERMISSION passed on an empty list: pass=%v error=%v %s", c.Pass, c.Error, c.Detail)
	}
}

func TestOpencodeCompatWire2NeverPassesAnEmptyMessageList(t *testing.T) {
	checks, _, _ := runV2Compat(t, "2.6.6", func(s *v2CompatServer) { s.noMessages = true })
	if c := checks["O-MESSAGE"]; c.Pass {
		t.Errorf("O-MESSAGE passed on an empty list: %s", c.Detail)
	}
}

func TestOpencodeCompatWire2FailsARefusedPrompt(t *testing.T) {
	checks, _, _ := runV2Compat(t, "2.6.6", func(s *v2CompatServer) { s.refuseSends = true })
	for _, id := range []string{"O-STATUS", "O-MESSAGE", "O-PERMISSION", "O-EVENT"} {
		if c := checks[id]; c.Pass || c.Error || !strings.Contains(c.Detail, "answered 400") {
			t.Errorf("%s: pass=%v error=%v %s", id, c.Pass, c.Error, c.Detail)
		}
	}
}

// TestOpencodeCompatJudgesABuildItDoesNotSupport: certifying is not supporting. A
// newer 2.x build gets the 2.x suite, and supportedRuntime still refuses it.
func TestOpencodeCompatJudgesABuildItDoesNotSupport(t *testing.T) {
	_, rep, srv := runV2Compat(t, "2.7.0", nil)
	if !rep.Pass {
		t.Error("a 2.7.0 build answering as 2.6.6 did was not certified")
	}
	for _, p := range srv.paths {
		if !strings.HasPrefix(p, "/api/") {
			t.Fatalf("a 2.x candidate was asked the 1.x route %s", p)
		}
	}
	if supportedRuntime.supports(parseRuntimeVersion("2.7.0")) {
		t.Error("supportedRuntime admits 2.7.0: certifying must not widen what a machine may run")
	}
}

// staticHarness runs only the static probe of a line, as --only O-SESSIONCONFIG does.
func staticHarness(t *testing.T, wire wireProtocol) *compatHarness {
	t.Helper()
	h := newTestHarness()
	h.wire = wire
	t.Cleanup(h.teardown)
	s := newOpencodeCompatSuite(h)
	if err := s.Probes[0].Run(context.Background()); err != nil {
		t.Fatalf("the static probe: %v", err)
	}
	return h
}

// TestOpencodeCompatWire2TurnReachesOnlyTheChecksOwnModel pins the provider
// allowlist: the 2.x check runs a real turn, so the runtime's hosted provider
// must stay disabled.
func TestOpencodeCompatWire2TurnReachesOnlyTheChecksOwnModel(t *testing.T) {
	h := staticHarness(t, wire2)
	var cfg struct {
		Enabled []string `json:"enabled_providers"`
	}
	if err := json.Unmarshal(h.configJSON, &cfg); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Enabled, []string{compatStubProvider}) {
		t.Errorf("enabled_providers = %v, want only %s", cfg.Enabled, compatStubProvider)
	}
}

func TestOpencodeCompatSessionConfigFailsWhenAPluginSessionLacksIt(t *testing.T) {
	h := staticHarness(t, wire1)
	if v := h.judgeSessionConfig(); !v.Pass {
		t.Fatalf("what the driver writes did not pass: %s", v.Detail)
	}
	var cfg map[string]any
	if err := json.Unmarshal(h.pluginJSON, &cfg); err != nil {
		t.Fatal(err)
	}
	delete(cfg, "plugin")
	h.pluginJSON, _ = json.Marshal(cfg)
	if v := h.judgeSessionConfig(); v.Pass || v.Err || !strings.Contains(v.Detail, "plugin") {
		t.Errorf("a plugin session's configuration without the plugin was accepted: %+v", v)
	}
}

// TestOpencodeCompatWire2ChecksThePluginSessionItWrites is the 2.x half of the
// plugin check (muster #781): what is written for a session that names a plugin
// is listed, allowed, and kept in the inline configuration, and a missing piece
// fails the check rather than passing unread.
func TestOpencodeCompatWire2ChecksThePluginSessionItWrites(t *testing.T) {
	h := staticHarness(t, wire2)
	if v := h.judgeWire2Launch(); !v.Pass {
		t.Fatalf("what the driver writes did not pass: %s", v.Detail)
	}

	// The `plugins` list is what makes the runtime load the directory.
	var cfg map[string]any
	if err := json.Unmarshal(h.two.pluginJSON, &cfg); err != nil {
		t.Fatal(err)
	}
	delete(cfg, "plugins")
	h.two.pluginJSON, _ = json.Marshal(cfg)
	if v := h.judgeWire2PluginConfig(); v.Pass || v.Err || !strings.Contains(v.Detail, "plugins") {
		t.Errorf("a plugin session's configuration without the list was accepted: %+v", v)
	}

	// The deny-then-allow policy is what keeps every other plugin out.
	h = staticHarness(t, wire2)
	if err := json.Unmarshal(h.two.pluginJSON, &cfg); err != nil {
		t.Fatal(err)
	}
	delete(cfg, "policies")
	h.two.pluginJSON, _ = json.Marshal(cfg)
	if v := h.judgeWire2PluginConfig(); v.Pass || v.Err || !strings.Contains(v.Detail, "policies") {
		t.Errorf("a plugin session's configuration without the policy was accepted: %+v", v)
	}

	// The inline listing is what undoes a project's removal by id.
	h = staticHarness(t, wire2)
	h.two.pluginInline = `{}`
	if v := h.judgeWire2PluginConfig(); v.Pass || v.Err || !strings.Contains(v.Detail, "inline") {
		t.Errorf("a plugin session's empty inline configuration was accepted: %+v", v)
	}
}

// TestOpencodeCompatWire2StaticCheckStartsNoServer drives a real, non-shared run
// restricted to the static check, with a stand-in that only answers --version.
func TestOpencodeCompatWire2StaticCheckStartsNoServer(t *testing.T) {
	skipOnWindows(t, "the stand-in is a #!/bin/sh script")
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-opencode")
	started := filepath.Join(dir, "started")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 2.6.6; else : > " + started + "; fi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rep, err := RunCompat(context.Background(), CompatOptions{Bin: bin, Only: []string{"O-SESSIONCONFIG"}, Log: io.Discard})
	if err != nil {
		t.Fatalf("RunCompat: %v", err)
	}
	if len(rep.Checks) != 1 || !rep.Checks[0].Pass || !strings.Contains(rep.Checks[0].Detail, "environment") {
		t.Errorf("the 2.x static check did not pass: %+v", rep.Checks)
	}
	if _, err := os.Stat(started); err == nil {
		t.Error("the candidate was started for a static check")
	}
}

// TestOpencodeCompatWire2ShapesMatchWhatIsRead ties the struct-decoded 2.x
// shapes to their structs, as TestOpencodeShapesMatchWireTypes does for 1.x.
func TestOpencodeCompatWire2ShapesMatchWhatIsRead(t *testing.T) {
	raw := reflect.TypeOf(json.RawMessage(nil))
	for _, tc := range []struct {
		name  string
		shape shapeNode
		typ   any
	}{
		{"permission", *shapeWire2PermissionList.fields[0].node.elem, wire2Permission{}},
		{"event frame", shapeWire2Frame, wire2Event{}},
	} {
		if msg := shapeMatchesType(tc.shape, reflect.TypeOf(tc.typ), raw, tc.name); msg != "" {
			t.Error(msg)
		}
	}
}

// keyPaths lists the path of every object key in v.
func keyPaths(v any, base []any, out *[][]any) {
	switch t := v.(type) {
	case map[string]any:
		keys := sortedKeys(t)
		for _, k := range keys {
			p := append(append([]any(nil), base...), k)
			*out = append(*out, p)
			keyPaths(t[k], p, out)
		}
	case []any:
		for i, e := range t {
			keyPaths(e, append(append([]any(nil), base...), i), out)
		}
	}
}

// pinned reports whether the shape names the key at path. under is true for a
// key inside an object the shape carries whole, which the pin says nothing about.
func pinned(n shapeNode, path []any) (named, under bool) {
	for i, step := range path {
		if n.kind == kindObject && len(n.fields) == 0 {
			return false, i > 0
		}
		switch k := step.(type) {
		case int:
			if n.elem == nil {
				return false, false
			}
			n = *n.elem
		case string:
			found := false
			for _, f := range n.fields {
				if f.name == k {
					n, found = f.node, true
					break
				}
			}
			if !found {
				return false, false
			}
		}
	}
	return true, false
}

func pathString(path []any) string {
	var parts []string
	for _, p := range path {
		switch k := p.(type) {
		case string:
			parts = append(parts, k)
		case int:
			parts = append(parts, strconv.Itoa(k))
		}
	}
	return strings.Join(parts, ".")
}

// TestOpencodeCompatWire2PinsWhatTheTranslatorsRead ties the raw shapes to the
// translators that read maps, which reflection cannot: on the recorded answers,
// removing a pinned field changes what the driver ends up with, and removing an
// unpinned one does not. The exceptions say why.
func TestOpencodeCompatWire2PinsWhatTheTranslatorsRead(t *testing.T) {
	translate := func(method, path string) func([]byte) string {
		return func(raw []byte) string {
			out, err := wire2Response(method, path, raw)
			if err != nil {
				t.Fatal(err)
			}
			v, _ := decodeShapeJSON(out)
			norm, _ := json.Marshal(v)
			return string(norm)
		}
	}
	agents := func(raw []byte) string {
		var list []wireAgent
		_ = json.Unmarshal([]byte(translate("GET", "/agent")(raw)), &list)
		out, _ := json.Marshal(list)
		return string(out)
	}
	messageShape := func(sample any) func([]any) (bool, bool) {
		return func(path []any) (bool, bool) {
			if len(path) < 3 {
				return pinned(shapeWire2Messages, path)
			}
			entry := at(sample, "data", path[1])
			rest := path[2:]
			n := shapeWire2Message
			switch at(entry, "type") {
			case "user":
				n = shapeWire2UserEntry
			case "assistant":
				n = shapeWire2AssistantEntry
				if len(rest) > 2 && rest[0] == "content" {
					switch at(entry, "content", rest[1], "type") {
					case "tool":
						n, rest = shapeWire2ToolItem, rest[2:]
					case "text":
						n, rest = shapeWire2Text, rest[2:]
					}
					if len(path[2:]) > 2 && len(rest) == 1 && rest[0] == "type" {
						return true, false // the content item's own type
					}
				}
			}
			if len(rest) == 1 && rest[0] == "type" {
				// An entry of a type the driver does not read is pinned by name
				// only so that a renamed `type` is seen.
				if typ := at(entry, "type"); typ != "user" && typ != "assistant" {
					return false, true
				}
				return true, false
			}
			return pinned(n, rest)
		}
	}
	config := objectShape(field("type", strShape), field("info", shapeWire2Document.fields[0].node))
	for _, tc := range []struct {
		sample string
		read   func([]byte) string
		shape  func(any) func([]any) (bool, bool)
		// bothWays is false for a translator that carries every member through:
		// an unpinned field then changes its output without being read.
		bothWays bool
		except   *regexp.Regexp
	}{
		{"session", translate("GET", "/session/ses_sample"),
			func(any) func([]any) (bool, bool) {
				return func(p []any) (bool, bool) { return pinned(shapeWire2Session, p) }
			}, true, nil},
		{"active", translate("GET", "/session/status"),
			func(any) func([]any) (bool, bool) {
				return func(p []any) (bool, bool) {
					if len(p) == 3 {
						return pinned(shapeWire2Active, p[2:])
					}
					return true, false // the envelope and the session-id key
				}
			}, true, nil},
		{"permissions", translate("GET", "/permission"),
			func(any) func([]any) (bool, bool) {
				return func(p []any) (bool, bool) { return pinned(shapeWire2PermissionList, p) }
			}, true, regexp.MustCompile(`^location`)},
		{"messages", translate("GET", "/session/ses_sample/message"), messageShape, true,
			// state.metadata is carried for a sub-task's session id (not a shell
			// call); a text content item of a tool result is read for its text
			// only; the content of a tool result is pinned by type for files.
			regexp.MustCompile(`state\.metadata|state\.content\.\d+\.type`)},
		{"config", translate("GET", "/config"),
			func(any) func([]any) (bool, bool) {
				return func(p []any) (bool, bool) { return pinned(arrayShape(config), p) }
			}, false,
			// Only a "document" entry is read: the directory entry's type is not.
			regexp.MustCompile(`^1\.type$`)},
		{"agents", agents,
			func(any) func([]any) (bool, bool) {
				return func(p []any) (bool, bool) { return pinned(shapeWire2AgentList, p) }
			}, false, regexp.MustCompile(`model\.variant`)},
	} {
		t.Run(tc.sample, func(t *testing.T) {
			sample := v2CompatSample(t, tc.sample)
			original, _ := json.Marshal(sample)
			want := tc.read(original)
			var paths [][]any
			keyPaths(sample, nil, &paths)
			isPinned := tc.shape(sample)
			checked := 0
			var wrong []string
			for _, p := range paths {
				name := pathString(p)
				if tc.except != nil && tc.except.MatchString(name) {
					continue
				}
				named, under := isPinned(p)
				if under || (!named && !tc.bothWays) {
					continue
				}
				v, _ := decodeShapeJSON(original)
				delete(at(v, p[:len(p)-1]...).(map[string]any), p[len(p)-1].(string))
				raw, _ := json.Marshal(v)
				changed := tc.read(raw) != want
				switch {
				case named && !changed:
					wrong = append(wrong, name+": pinned, but the driver ends up the same without it")
				case !named && changed:
					wrong = append(wrong, name+": read, but not pinned")
				}
				if named {
					checked++
				}
			}
			sort.Strings(wrong)
			for _, w := range wrong {
				t.Error(w)
			}
			if checked == 0 {
				t.Error("no pinned field was exercised")
			}
		})
	}
}
