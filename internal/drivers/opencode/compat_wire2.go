package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/futurelastic/muster/internal/compat"
)

// muster #797: the 2.x suite of `muster compat --opencode`.
//
// # What differs from the 1.x one
//
// The wire: every route is under /api/, answers are wrapped, a session's
// directory is under `location`, and readiness has a route of its own
// (docs/adr/575). The check builds every request with the driver's own 2.x seam
// (wire2Request) and reads every answer twice: raw, against the shapes in
// compat_wire2_shape.go, so a change is named by its 2.x path; then translated
// by the same seam (wire2Response), against the 1.x shape the driver decodes.
//
// The turn: 2.x stores no user message without running one, so the check runs
// one, against a model it serves itself on loopback (compat_wire2_stub.go). The
// turn asks for a shell call under a rule that asks first, so the permission ask
// and the busy session are observed rather than passed on empty lists.

// wire2TurnBudget bounds the one turn. A turn against a loopback model takes
// about a second; the rest is room for a loaded machine.
const wire2TurnBudget = 60 * time.Second

// wire2ConfigBudget bounds the wait for the session's configuration to be in
// force (waitForConfigLoaded). Running out is not a probe failure: the agent
// list then carries no marker and O-AGENT says so.
const wire2ConfigBudget = 30 * time.Second

// wire2MaxFrames caps the event frames kept from one turn.
const wire2MaxFrames = 2000

// wire2Compat is what only the 2.x probes record.
type wire2Compat struct {
	stub *compatStub
	// token is the readiness marker written into the session's configuration;
	// launchEnv is the environment the server is given, less the stub's address.
	token     string
	launchEnv []string
	// pluginJSON is the opencode.json written for a 2.x session that names a
	// plugin, pluginDirs what it lists and pluginInline the value merged into
	// OPENCODE_CONFIG_CONTENT. All are O-SESSIONCONFIG's (muster #781).
	pluginJSON   []byte
	pluginDirs   []string
	pluginInline string
	// asked is true once a permission ask was listed; timedOut when the turn
	// did not finish within the budget; stopped when the check interrupted it
	// because its ask could not be read or answered.
	asked, timedOut, stopped bool
}

// wire2Suite assembles the 2.x probes and checks: the same IDs, in the same
// order, as the 1.x suite.
func (h *compatHarness) wire2Suite() compat.Suite {
	var s compat.Suite
	h.addWire2Static(&s)
	h.addWire2Server(&s)
	h.addWire2Session(&s)
	h.addWire2Reads(&s)
	h.addWire2Turn(&s)
	h.addWire2Checks(&s)
	return s
}

// addWire2Static writes the session's configuration as a pre-approved 2.x
// session gets it, with the marker rule, and builds its serve command.
func (h *compatHarness) addWire2Static(s *compat.Suite) {
	s.Probes = append(s.Probes, compat.Probe{
		ID: "static.config", Stage: 0, Budget: 30 * time.Second,
		Run: func(ctx context.Context) error {
			dir, err := os.MkdirTemp("", "muster-opencode-compat-")
			if err != nil {
				return fmt.Errorf("creating the session directory: %w", err)
			}
			h.dir = dir
			// The runtime reports a folder by its resolved path, and the driver
			// asks by it (wire2Workdir).
			if real, err := filepath.EvalSymlinks(dir); err == nil {
				h.dir = real
			}
			for _, sub := range sessionSubdirs() {
				if err := os.MkdirAll(filepath.Join(h.dir, sub), 0o700); err != nil {
					return fmt.Errorf("creating the session directory: %w", err)
				}
			}
			instructions := filepath.Join(h.dir, "AGENTS.md")
			if err := os.WriteFile(instructions, []byte("muster compatibility check.\n"), 0o600); err != nil {
				return fmt.Errorf("writing the session's instruction file: %w", err)
			}
			h.writeWire2Config(instructions)
			return nil
		},
	})
}

// writeWire2Config writes the configuration through the driver's own writers. A
// failure is evidence for O-SESSIONCONFIG, not an environment failure.
func (h *compatHarness) writeWire2Config(instructions string) {
	// Only the check's own model. The runtime's hosted provider stays disabled:
	// the turn below is real, and must reach nothing but this process.
	policy, err := newProviderPolicy([]string{compatStubProvider})
	if err != nil {
		h.configErr = err
		return
	}
	plan := &sandboxPlan{read: []string{h.dir}, write: []string{h.dir}}
	// The agent pins the check's model, and asks before a shell call although the
	// session is pre-approved: that is how the turn comes to park on an ask.
	agents := operatorAgents{"probe": json.RawMessage(
		`{"model":"` + compatStubRef + `","mode":"primary","permission":{"bash":"ask"}}`)}
	toolServers := map[string]any{"probe": map[string]any{"type": "local", "command": []string{"true"}}}
	if err := writeSessionConfig(h.dir, true, plan, policy, agents, []string{instructions}, withToolServers(toolServers)); err != nil {
		h.configErr = err
		return
	}
	if h.two.token, err = writeWire2ReadinessMarker(h.dir); err != nil {
		h.configErr = err
		return
	}
	if h.configJSON, h.configErr = os.ReadFile(filepath.Join(h.dir, permissionConfigRel)); h.configErr != nil {
		return
	}
	h.serveArgs = buildServeCmdFor(wire2, "opencode", h.dir, 1234, wire2Username, "secret", nil, nil).Args
	h.two.launchEnv = wire2CompatEnv(h.dir, h.getenv, "")
	if err := h.writeWire2PluginConfig(policy); err != nil {
		h.configErr = err
	}
}

// compatPluginSource2x is the plugin of the 2.x check's plugin session: the least
// a 2.x plugin may be. Nothing loads it; the check reads what is written.
const compatPluginSource2x = "export default { id: \"probe\", setup: async () => {} }\n"

// writeWire2PluginConfig writes, through the driver's own writers, what a 2.x
// session that names a plugin gets (muster #781): one directory per plugin under
// `plugins`, a `plugin.use` policy that denies every plugin then allows that
// directory, and the same directory merged into OPENCODE_CONFIG_CONTENT. It goes
// in a directory of its own, so the configuration the running server reads is not
// changed.
func (h *compatHarness) writeWire2PluginConfig(policy providerPolicy) error {
	dir := filepath.Join(h.dir, "with-plugin")
	for _, sub := range sessionSubdirs() {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return err
		}
	}
	dirs, _, err := writePlugins(dir, dir, []startPlugin{{name: "probe", ext: ".js", data: []byte(compatPluginSource2x)}}, wire2)
	if err != nil {
		return err
	}
	if err := writeSessionConfig(dir, false, nil, policy, nil, nil, withPluginDirs(dirs)); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dir, permissionConfigRel))
	if err != nil {
		return err
	}
	inline, err := mergeInlinePluginDirs("", dirs)
	if err != nil {
		return err
	}
	h.two.pluginJSON, h.two.pluginDirs, h.two.pluginInline = raw, dirs, inline
	return nil
}

// addWire2Server starts the check's model and then the candidate, as the driver
// starts a 2.x server.
func (h *compatHarness) addWire2Server(s *compat.Suite) {
	s.Probes = append(s.Probes, compat.Probe{
		ID: "server.up", Stage: 1, Needs: []string{"static.config"}, Budget: 2 * time.Minute,
		Run: func(ctx context.Context) error {
			if h.shared {
				return nil // already running; the checks talk to it
			}
			if h.configErr != nil {
				return fmt.Errorf("the session configuration could not be written: %w", h.configErr)
			}
			stub, err := startCompatStub()
			if err != nil {
				return err
			}
			h.two.stub = stub
			inline, err := stub.config()
			if err != nil {
				return err
			}
			srv, err := startServerWire(ctx, wire2, h.version, h.resolved, h.dir, wire2Username,
				wire2CompatEnv(h.dir, h.getenv, inline), nil)
			if err != nil {
				return err
			}
			h.srv = srv
			h.baseURL, h.username, h.password = srv.baseURL, srv.username, srv.password
			// The server answers before its configuration is loaded.
			wctx, cancel := context.WithTimeout(ctx, wire2ConfigBudget)
			defer cancel()
			if err := waitForConfigLoaded(wctx, srv, h.two.token, srv.proc.done); err != nil {
				if errors.Is(err, errExitedBeforeReady) {
					return err
				}
				if h.log != nil {
					fmt.Fprintf(h.log, "the session's configuration did not come into force: %v\n", err)
				}
			}
			return nil
		},
	})
}

// wire2Call sends one of the driver's 1.x requests as its 2.x seam sends it, and
// captures the raw 2.x answer.
func (h *compatHarness) wire2Call(ctx context.Context, method, path string, body any) opencodeCapture {
	wpath, wbody, err := wire2Request(method, path, body)
	if err != nil {
		return opencodeCapture{method: method, route: path, err: err}
	}
	return h.request(ctx, method, wpath, wbody, "")
}

func (h *compatHarness) wire2SessionPath() string {
	return "/session/" + url.PathEscape(h.sessionID)
}

func (h *compatHarness) wire2DirQuery() string { return "?directory=" + url.QueryEscape(h.dir) }

func (h *compatHarness) addWire2Session(s *compat.Suite) {
	s.Probes = append(s.Probes, compat.Probe{
		ID: "session.create", Stage: 2, Needs: []string{"server.up"}, Budget: 30 * time.Second,
		Run: func(ctx context.Context) error {
			// A title, so the runtime makes no call of its own to write one.
			c := h.wire2Call(ctx, http.MethodPost, "/session"+h.wire2DirQuery(),
				map[string]any{"title": "muster compat check", "agent": "probe"})
			h.record("session.create", c)
			var out struct {
				Data struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if c.problem() == nil && json.Unmarshal(c.body, &out) == nil {
				h.sessionID = out.Data.ID
			}
			return nil
		},
	})
}

// addWire2Reads registers the reads that need no turn.
func (h *compatHarness) addWire2Reads(s *compat.Suite) {
	s.Probes = append(s.Probes, compat.Probe{
		ID: "session.get", Stage: 3, Needs: []string{"session.create"}, Budget: 30 * time.Second,
		Run: func(ctx context.Context) error {
			if h.sessionID == "" {
				h.record("session.get", opencodeCapture{method: http.MethodGet, route: "/api/session/<id>",
					err: errors.New("the session create returned no id to read")})
				return nil
			}
			h.record("session.get", h.wire2Call(ctx, http.MethodGet, h.wire2SessionPath(), nil))
			return nil
		},
	})
	read := func(id string, budget time.Duration, run func(ctx context.Context)) {
		s.Probes = append(s.Probes, compat.Probe{ID: id, Stage: 3, Needs: []string{"server.up"}, Budget: budget,
			Run: func(ctx context.Context) error { run(ctx); return nil }})
	}
	read("agent.list", 30*time.Second, func(ctx context.Context) {
		h.record("agent.list", h.wire2Call(ctx, http.MethodGet, "/agent"+h.wire2DirQuery(), nil))
	})
	read("config", 30*time.Second, func(ctx context.Context) {
		h.record("config", h.wire2Call(ctx, http.MethodGet, "/config"+h.wire2DirQuery(), nil))
	})
	// A provider the configuration names can be listed a moment after the server
	// is up, so the two catalog reads are repeated until they name the check's,
	// as long as the driver itself waits.
	for _, r := range []struct{ id, path string }{{"providers", "/api/provider"}, {"models", "/api/model"}} {
		r := r
		read(r.id, wire2WarmupSettle+30*time.Second, func(ctx context.Context) {
			until := time.Now().Add(wire2WarmupSettle)
			for {
				c := h.wire2Call(ctx, http.MethodGet, r.path, nil)
				h.record(r.id, c)
				if c.problem() != nil || strings.Contains(string(c.body), compatStubProvider) || time.Now().After(until) {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(readyPollInterval):
				}
			}
		})
	}
}

// wire2Events collects the frames of one event stream.
type wire2Events struct {
	mu     sync.Mutex
	frames []json.RawMessage
	head   opencodeCapture
	first  chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
}

// openWire2Events opens GET /api/event and returns once its first frame has
// arrived, or after a short wait: a prompt sent before the stream is open would
// lose the events of its own turn.
func (h *compatHarness) openWire2Events(ctx context.Context) *wire2Events {
	ectx, cancel := context.WithCancel(ctx)
	e := &wire2Events{
		head:  opencodeCapture{method: http.MethodGet, route: "/api/event"},
		first: make(chan struct{}), done: make(chan struct{}), cancel: cancel,
	}
	go func() {
		defer close(e.done)
		var once sync.Once
		defer once.Do(func() { close(e.first) })
		req, err := http.NewRequestWithContext(ectx, http.MethodGet, h.baseURL+"/api/event", nil)
		if err != nil {
			e.fail(err)
			return
		}
		req.SetBasicAuth(h.username, h.password)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := h.stream.Do(req)
		if err != nil {
			e.fail(err)
			return
		}
		defer resp.Body.Close()
		e.mu.Lock()
		e.head.status, e.head.contentType = resp.StatusCode, resp.Header.Get("Content-Type")
		e.mu.Unlock()
		if resp.StatusCode != http.StatusOK {
			return
		}
		_ = readSSE(resp.Body, compatCaptureLimit, func(data []byte) {
			e.mu.Lock()
			if len(e.frames) < wire2MaxFrames {
				frame := append([]byte(nil), data...)
				if !json.Valid(frame) {
					frame, _ = json.Marshal(string(frame))
				}
				e.frames = append(e.frames, frame)
			}
			e.mu.Unlock()
			once.Do(func() { close(e.first) })
		})
	}()
	select {
	case <-e.first:
	case <-time.After(compatEventWindow):
	}
	return e
}

func (e *wire2Events) fail(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.head.err = err
}

// ended reports whether the turn of session id has been seen to finish.
func (e *wire2Events) ended(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, f := range e.frames {
		var ev struct {
			Type string `json:"type"`
			Data struct {
				SessionID string `json:"sessionID"`
			} `json:"data"`
		}
		if json.Unmarshal(f, &ev) != nil || ev.Data.SessionID != id {
			continue
		}
		switch ev.Type {
		case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
			return true
		}
	}
	return false
}

// close stops the stream and returns it as one capture: its status and, as a
// JSON array, the frames it carried.
func (e *wire2Events) close() opencodeCapture {
	e.cancel()
	<-e.done
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.head
	if c.status == http.StatusOK {
		c.err = nil // the stream was closed by the check
		c.body, _ = json.Marshal(e.frames)
		c.noFrame = len(e.frames) == 0
	}
	return c
}

// addWire2Turn runs the one turn and records what the runtime showed while it ran
// and what it kept afterwards.
func (h *compatHarness) addWire2Turn(s *compat.Suite) {
	s.Probes = append(s.Probes, compat.Probe{
		ID: "session.turn", Stage: 3, Needs: []string{"session.create"},
		Budget: wire2TurnBudget + 2*compatEventWindow + 30*time.Second,
		Run: func(ctx context.Context) error {
			if h.sessionID == "" {
				none := opencodeCapture{method: http.MethodPost, route: "/api/session/<id>/prompt",
					err: errors.New("the session create returned no id to prompt")}
				h.record("session.prompt", none)
				return nil
			}
			events := h.openWire2Events(ctx)
			defer func() { h.record("event.stream", events.close()) }()
			prompt := h.wire2Call(ctx, http.MethodPost, h.wire2SessionPath()+"/prompt_async",
				map[string]any{"text": "Run the check's shell command."})
			h.record("session.prompt", prompt)
			if prompt.problem() != nil {
				return nil
			}
			h.followWire2Turn(ctx, events)
			h.record("session.message", h.wire2Call(ctx, http.MethodGet, h.wire2SessionPath()+"/message", nil))
			return nil
		},
	})
}

// followWire2Turn polls the running turn: it captures the permission list and
// the running sessions while the turn is parked on its ask, answers the ask, and
// returns once the turn has finished or cannot go on.
func (h *compatHarness) followWire2Turn(ctx context.Context, events *wire2Events) {
	began := time.Now()
	for {
		if !h.two.asked {
			list := h.wire2Call(ctx, http.MethodGet, "/permission", nil)
			h.record("permission.list", list)
			active := h.wire2Call(ctx, http.MethodGet, "/session/status", nil)
			if _, have := h.caps["session.active"]; !have || strings.Contains(string(active.body), h.sessionID) {
				h.record("session.active", active)
			}
			if wire2ListsAsk(list) {
				h.two.asked = true
				if !h.answerWire2Ask(ctx, list) {
					h.stopWire2Turn(ctx)
					return
				}
			} else if list.problem() != nil || wire2ShapeDiff(list, shapeWire2PermissionList) != nil {
				// An answer that cannot be read will never show the ask.
				h.stopWire2Turn(ctx)
				return
			}
		}
		if events.ended(h.sessionID) || h.wire2Idle(ctx, began) {
			// The last events can follow the answer that showed the turn done.
			for i := 0; i < 20 && !events.ended(h.sessionID); i++ {
				time.Sleep(50 * time.Millisecond)
			}
			return
		}
		if time.Since(began) > wire2TurnBudget || ctx.Err() != nil {
			h.two.timedOut = true
			h.interruptWire2Turn(ctx)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// wire2Idle reports whether the turn is over by the runtime's own record: the
// idle entry 2.x appends to the messages, or, once the turn has had time to
// start, the session no longer listed as running.
func (h *compatHarness) wire2Idle(ctx context.Context, began time.Time) bool {
	msgs := h.wire2Call(ctx, http.MethodGet, h.wire2SessionPath()+"/message", nil)
	var list struct {
		Data []struct {
			Type string `json:"type"`
		} `json:"data"`
	}
	if msgs.problem() == nil && json.Unmarshal(msgs.body, &list) == nil {
		for _, m := range list.Data {
			if m.Type == "idle" {
				return true
			}
		}
	}
	if time.Since(began) < 10*time.Second {
		return false
	}
	active := h.wire2Call(ctx, http.MethodGet, "/session/status", nil)
	return active.problem() == nil && !strings.Contains(string(active.body), h.sessionID)
}

// wire2ListsAsk reports whether a raw permission answer holds an entry.
func wire2ListsAsk(c opencodeCapture) bool {
	var out struct {
		Data []json.RawMessage `json:"data"`
	}
	return c.problem() == nil && json.Unmarshal(c.body, &out) == nil && len(out.Data) > 0
}

// answerWire2Ask approves the listed ask of this session, addressed as the
// driver addresses it, and reports whether the runtime accepted the reply.
func (h *compatHarness) answerWire2Ask(ctx context.Context, list opencodeCapture) bool {
	raw, err := wire2Response(http.MethodGet, "/permission", list.body)
	if err != nil {
		return false
	}
	var asks []wirePermissionAsk
	if json.Unmarshal(raw, &asks) != nil {
		return false
	}
	for _, a := range asks {
		if a.SessionID != h.sessionID || a.ID == "" {
			continue
		}
		reply := h.wire2Call(ctx, http.MethodPost, "/permission/"+url.PathEscape(a.ID)+"/reply",
			map[string]string{"reply": "once"})
		h.record("permission.reply", reply)
		return reply.problem() == nil
	}
	return false
}

// stopWire2Turn interrupts a turn that cannot go on. What it left behind is not
// judged as a finished turn's.
func (h *compatHarness) stopWire2Turn(ctx context.Context) {
	h.two.stopped = true
	h.interruptWire2Turn(ctx)
}

func (h *compatHarness) interruptWire2Turn(ctx context.Context) {
	h.record("session.interrupt", h.wire2Call(ctx, http.MethodPost, h.wire2SessionPath()+"/abort", nil))
}

func (h *compatHarness) addWire2Checks(s *compat.Suite) {
	s.Checks = append(s.Checks,
		compat.Check{ID: "O-SESSION", Probes: []string{"session.create", "session.get"}, Eval: h.judgeWire2Session},
		compat.Check{ID: "O-STATUS", Probes: []string{"session.turn"}, Eval: h.judgeWire2Status},
		compat.Check{ID: "O-MESSAGE", Probes: []string{"session.turn"}, Eval: h.judgeWire2Messages},
		compat.Check{ID: "O-PERMISSION", Probes: []string{"session.turn"}, Eval: h.judgeWire2Permission},
		compat.Check{ID: "O-AGENT", Probes: []string{"agent.list"}, Eval: h.judgeWire2Agents},
		compat.Check{ID: "O-CONFIG", Probes: []string{"config", "providers", "models"}, Eval: func() compat.Verdict {
			return firstNotPassed(h.judgeWire2Config(), h.judgeWire2Providers(), h.judgeWire2Models())
		}},
		compat.Check{ID: "O-EVENT", Probes: []string{"session.turn"}, Eval: h.judgeWire2Events},
		compat.Check{ID: "O-SESSIONCONFIG", Probes: []string{"static.config"}, Eval: h.judgeSessionConfig},
	)
}

// wire2ShapeDiff is the first difference between a capture's raw body and want,
// or nil when the body holds the shape. A body that is not JSON is a difference.
func wire2ShapeDiff(c opencodeCapture, want shapeNode) *shapeDiff {
	v, err := decodeShapeJSON(c.body)
	if err != nil {
		return &shapeDiff{Path: "the response", Want: "JSON", Got: "something else"}
	}
	return validateShape(want, v, "")
}

// wire2Answer reads a recorded capture and holds its raw body to want. The value
// is returned only with a passing verdict.
func (h *compatHarness) wire2Answer(name string, want shapeNode) (opencodeCapture, any, compat.Verdict) {
	c, ok := h.caps[name]
	switch {
	case !ok:
		return c, nil, compat.Errored("no evidence was recorded for " + name)
	case c.err != nil:
		return c, nil, compat.Errored(c.label() + ": " + c.err.Error())
	case c.status >= 400:
		return c, nil, compat.Failed(fmt.Sprintf("%s answered %d", c.label(), c.status))
	}
	v, err := decodeShapeJSON(c.body)
	if err != nil {
		return c, nil, compat.Failed(c.label() + ": the body is not JSON: " + err.Error())
	}
	if d := validateShape(want, v, ""); d != nil {
		return c, nil, compat.Failed(c.label() + ": " + d.String())
	}
	return c, v, compat.Passed(c.label() + ": the shape is unchanged")
}

// wire2Translated translates a capture as the driver does (path is the driver's
// 1.x path for it) and holds the result to the 1.x shape it decodes.
func wire2Translated(c opencodeCapture, path string, want shapeNode) ([]byte, compat.Verdict) {
	raw, err := wire2Response(c.method, path, c.body)
	if err != nil {
		return nil, compat.Failed(c.label() + ": not translated: " + err.Error())
	}
	v, err := decodeShapeJSON(raw)
	if err != nil {
		return nil, compat.Failed(c.label() + ": the translated answer is not JSON: " + err.Error())
	}
	if d := validateShape(want, v, ""); d != nil {
		return nil, compat.Failed(c.label() + ": translated for the driver: " + d.String())
	}
	return raw, compat.Passed("")
}

// wire2TurnProblem is why the turn cannot be judged, if it cannot.
func (h *compatHarness) wire2TurnProblem() (compat.Verdict, bool) {
	c, ok := h.caps["session.prompt"]
	switch {
	case !ok:
		return compat.Errored("no prompt was sent"), true
	case c.err != nil:
		return compat.Errored(c.label() + ": " + c.err.Error()), true
	case c.status >= 400:
		return compat.Failed(fmt.Sprintf("%s answered %d", c.label(), c.status)), true
	case h.two.timedOut:
		return compat.Errored(fmt.Sprintf("the turn did not finish within %s", wire2TurnBudget)), true
	case h.two.stopped:
		return compat.Errored("the check stopped the turn: its permission ask could not be read or answered (see O-PERMISSION)"), true
	}
	return compat.Verdict{}, false
}

func (h *compatHarness) judgeWire2Session() compat.Verdict {
	judge := func(name, path string) compat.Verdict {
		c, _, v := h.wire2Answer(name, shapeWire2Session)
		if !v.Pass {
			return v
		}
		raw, tv := wire2Translated(c, path, shapeSession)
		if !tv.Pass {
			return tv
		}
		if name == "session.create" {
			var sess wireSession
			if err := json.Unmarshal(raw, &sess); err != nil {
				return compat.Failed(c.label() + ": translated for the driver: " + err.Error())
			}
			if err := wire2RefuseStoredRules(&sess, "create"); err != nil {
				return compat.Failed(c.label() + ": the new session holds stored permission rules, which the driver refuses")
			}
		}
		return v
	}
	return firstNotPassed(
		judge("session.create", "/session"),
		judge("session.get", h.wire2SessionPath()),
	)
}

func (h *compatHarness) judgeWire2Status() compat.Verdict {
	if _, ok := h.caps["session.active"]; !ok {
		if v, bad := h.wire2TurnProblem(); bad {
			return v
		}
	}
	c, v, verdict := h.wire2Answer("session.active", wire2Data(anyObjShape))
	if !verdict.Pass {
		return verdict
	}
	data := v.(map[string]any)["data"].(map[string]any)
	for _, id := range sortedKeys(data) {
		if d := validateShape(shapeWire2Active, data[id], "data."+id); d != nil {
			return compat.Failed(c.label() + ": " + d.String())
		}
	}
	raw, err := wire2Response(http.MethodGet, "/session/status", c.body)
	if err != nil {
		return compat.Failed(c.label() + ": not translated: " + err.Error())
	}
	var statuses map[string]wireStatus
	if err := json.Unmarshal(raw, &statuses); err != nil {
		return compat.Failed(c.label() + ": translated for the driver: " + err.Error())
	}
	st, listed := statuses[h.sessionID]
	if listed && st.Type != "" && st.Type != "idle" {
		return compat.Passed(c.label() + ": the shape is unchanged, on the running session")
	}
	if h.two.asked {
		return compat.Failed(c.label() + ": a session parked on a permission ask is not listed as running, and the driver reads that as idle")
	}
	if v, bad := h.wire2TurnProblem(); bad {
		return v
	}
	return compat.Errored(c.label() + ": no running session was observed")
}

func (h *compatHarness) judgeWire2Permission() compat.Verdict {
	if _, ok := h.caps["permission.list"]; !ok {
		if v, bad := h.wire2TurnProblem(); bad {
			return v
		}
	}
	c, _, v := h.wire2Answer("permission.list", shapeWire2PermissionList)
	if !v.Pass {
		return v
	}
	if _, tv := wire2Translated(c, "/permission", shapePermissionList); !tv.Pass {
		return tv
	}
	if !h.two.asked {
		if v, bad := h.wire2TurnProblem(); bad {
			return v
		}
		return compat.Failed(c.label() + ": the turn finished and no permission ask was listed for its shell call")
	}
	reply, ok := h.caps["permission.reply"]
	switch {
	case !ok:
		return compat.Failed(c.label() + ": the listed ask does not name the session that raised it, so it cannot be answered")
	case reply.err != nil:
		return compat.Errored(reply.label() + ": " + reply.err.Error())
	case reply.problem() != nil:
		return compat.Failed(fmt.Sprintf("%s answered %d", reply.label(), reply.status))
	}
	return compat.Passed(c.label() + ": the shape is unchanged, on a listed ask that was then answered")
}

// wire2MessageDiff holds one raw message entry to the shape of its type. It
// reports the entry's own facts the check needs.
func wire2MessageDiff(entry any, path string) (kind, provider string, shellDone bool, d *shapeDiff) {
	m, _ := entry.(map[string]any)
	kind, _ = m["type"].(string)
	switch kind {
	case "user":
		return kind, "", false, validateShape(shapeWire2UserEntry, entry, path)
	case "assistant":
		if d = validateShape(shapeWire2AssistantEntry, entry, path); d != nil {
			return kind, "", false, d
		}
		model, _ := m["model"].(map[string]any)
		provider, _ = model["providerID"].(string)
		for i, item := range m["content"].([]any) {
			c := item.(map[string]any)
			at := fmt.Sprintf("%s.content[%d]", path, i)
			switch c["type"] {
			case "text", "reasoning":
				d = validateShape(shapeWire2Text, item, at)
			case "tool":
				if d = validateShape(shapeWire2ToolItem, item, at); d == nil {
					state := c["state"].(map[string]any)
					if c["name"] == wire2ToolShell && state["status"] == "completed" {
						shellDone = true
					}
				}
			}
			if d != nil {
				return kind, provider, false, d
			}
		}
	}
	return kind, provider, shellDone, nil
}

func (h *compatHarness) judgeWire2Messages() compat.Verdict {
	if v, bad := h.wire2TurnProblem(); bad {
		return v
	}
	c, v, verdict := h.wire2Answer("session.message", shapeWire2Messages)
	if !verdict.Pass {
		return verdict
	}
	var users, shells int
	var other string
	for i, entry := range v.(map[string]any)["data"].([]any) {
		kind, provider, shellDone, d := wire2MessageDiff(entry, fmt.Sprintf("data[%d]", i))
		if d != nil {
			return compat.Failed(c.label() + ": " + d.String())
		}
		if kind == "user" {
			users++
		}
		if kind == "assistant" && provider != compatStubProvider {
			other = provider
		}
		if shellDone {
			shells++
		}
	}
	if other != "" {
		return compat.Failed(fmt.Sprintf("%s: a message names the provider %q, not the check's own", c.label(), other))
	}
	if _, tv := wire2Translated(c, h.wire2SessionPath()+"/message", shapeMessageList); !tv.Pass {
		return tv
	}
	if users == 0 || shells == 0 {
		return compat.Errored(fmt.Sprintf(
			"%s: the turn's user message and completed shell call were not both recorded (user messages: %d, completed shell calls: %d), so no message record was observed",
			c.label(), users, shells))
	}
	return compat.Passed(fmt.Sprintf("%s: the shape is unchanged, on %d user message and %d completed shell call of one turn", c.label(), users, shells))
}

func (h *compatHarness) judgeWire2Agents() compat.Verdict {
	c, v, verdict := h.wire2Answer("agent.list", shapeWire2AgentList)
	if !verdict.Pass {
		return verdict
	}
	// The driver refuses a create unless every listed agent carries the rule it
	// wrote (wire2ProveRulesInForce).
	for i, a := range v.(map[string]any)["data"].([]any) {
		perms, _ := a.(map[string]any)["permissions"].([]any)
		marked := false
		for _, p := range perms {
			rule, _ := p.(map[string]any)
			if res, _ := rule["resource"].(string); h.two.token != "" && strings.Contains(res, h.two.token) {
				marked = true
			}
		}
		if !marked {
			return compat.Failed(fmt.Sprintf("%s: data[%d].permissions does not carry the configuration's marker rule, so the driver would refuse the create", c.label(), i))
		}
	}
	raw, tv := wire2Translated(c, "/agent", shapeAgentList)
	if !tv.Pass {
		return tv
	}
	var agents []wireAgent
	if err := json.Unmarshal(raw, &agents); err != nil {
		return compat.Failed(c.label() + ": translated for the driver: " + err.Error())
	}
	for _, a := range agents {
		if a.ID != "probe" {
			continue
		}
		if a.Model == nil || a.Model.ProviderID+"/"+a.Model.ModelID != compatStubRef {
			return compat.Failed(c.label() + ": the agent that pins a model is listed without it, so the pin cannot be judged")
		}
		return compat.Passed(c.label() + ": the shape is unchanged, with the pinned model and the configuration's rules")
	}
	return compat.Failed(c.label() + ": the configuration's own agent is not listed")
}

func (h *compatHarness) judgeWire2Config() compat.Verdict {
	c, v, verdict := h.wire2Answer("config", shapeWire2Config)
	if !verdict.Pass {
		return verdict
	}
	for i, e := range v.([]any) {
		if e.(map[string]any)["type"] != "document" {
			continue
		}
		if d := validateShape(shapeWire2Document, e, fmt.Sprintf("[%d]", i)); d != nil {
			return compat.Failed(c.label() + ": " + d.String())
		}
	}
	raw, tv := wire2Translated(c, "/config", shapeConfig)
	if !tv.Pass {
		return tv
	}
	var cfg wireConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return compat.Failed(c.label() + ": translated for the driver: " + err.Error())
	}
	if cfg.Model == nil || *cfg.Model != compatStubRef {
		return compat.Failed(c.label() + ": translated for the driver: model: the model the configuration names is missing")
	}
	if providers, ok := wire2ConfigProviders(raw); !ok || providers[compatStubProvider] == nil {
		return compat.Failed(c.label() + ": translated for the driver: providers: the configured provider is missing")
	}
	if !wire2ProviderDenied(wire2ConfigPolicies(raw), builtinProvider) {
		return compat.Failed(c.label() + ": translated for the driver: policies: the provider the session disables is not denied")
	}
	return verdict
}

func (h *compatHarness) judgeWire2Providers() compat.Verdict {
	c, _, v := h.wire2Answer("providers", shapeWire2Providers)
	if !v.Pass {
		return v
	}
	if ps, ok := wire2ProviderSet(wire2Unwrap(c.body)); !ok || ps[compatStubProvider] == nil {
		return compat.Failed(c.label() + ": the configured provider is not listed")
	}
	return v
}

func (h *compatHarness) judgeWire2Models() compat.Verdict {
	c, _, v := h.wire2Answer("models", shapeWire2Models)
	if !v.Pass {
		return v
	}
	ps, ok := wire2ModelList(wire2Unwrap(c.body))
	if !ok {
		return compat.Failed(c.label() + ": the driver reads no model list from it")
	}
	if _, listed := ps[compatStubProvider][compatStubModel]; !listed {
		return compat.Failed(c.label() + ": the configured model is not listed")
	}
	return v
}

func (h *compatHarness) judgeWire2Events() compat.Verdict {
	c, ok := h.caps["event.stream"]
	if !ok {
		if v, bad := h.wire2TurnProblem(); bad {
			return v
		}
		return compat.Errored("no evidence was recorded for event.stream")
	}
	switch {
	case c.err != nil:
		return compat.Errored(c.label() + ": " + c.err.Error())
	case c.status >= 400:
		return compat.Failed(fmt.Sprintf("%s answered %d", c.label(), c.status))
	case !strings.Contains(c.contentType, "text/event-stream"):
		return compat.Failed(c.label() + ": answered " + c.contentType + ", not an event stream")
	}
	var frames []json.RawMessage
	if err := json.Unmarshal(c.body, &frames); err != nil && !c.noFrame {
		return compat.Errored(c.label() + ": the recorded frames cannot be read: " + err.Error())
	}
	want := map[string]bool{}
	for _, t := range wire2TurnEvents {
		want[t] = true
	}
	seen := map[string]bool{}
	for i, f := range frames {
		at := fmt.Sprintf("frame[%d]", i)
		v, err := decodeShapeJSON(f)
		if err != nil {
			return compat.Failed(c.label() + ": " + at + " is not JSON: " + err.Error())
		}
		if d := validateShape(shapeWire2Frame, v, at); d != nil {
			return compat.Failed(c.label() + ": " + d.String())
		}
		typ := v.(map[string]any)["type"].(string)
		if !want[typ] {
			continue
		}
		shape := shapeWire2TurnEvent
		if strings.HasPrefix(typ, "session.step.") {
			shape = shapeWire2StepEvent
		}
		if d := validateShape(shape, v, at); d != nil {
			return compat.Failed(c.label() + ": " + typ + ": " + d.String())
		}
		if v.(map[string]any)["data"].(map[string]any)["sessionID"] != h.sessionID {
			continue
		}
		if evs, ok := busEvents(wire2, f); ok && len(evs) > 0 {
			seen[typ] = true
		}
	}
	if v, bad := h.wire2TurnProblem(); bad {
		return v
	}
	var missing []string
	for _, t := range wire2TurnEvents {
		if !seen[t] {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return compat.Failed(c.label() + ": the turn showed no " + strings.Join(missing, ", "))
	}
	return compat.Passed(c.label() + ": the frame shape is unchanged, and the turn's events arrived")
}

// judgeWire2Launch is the 2.x half of O-SESSIONCONFIG: what differs from 1.x in
// what is written and how the server is started. There is no --pure; a project's
// configuration is kept out by environment instead. A session that names a plugin
// is offered on this line too (muster #781), so what is written for one is
// checked as judgePluginConfig does on 1.x.
func (h *compatHarness) judgeWire2Launch() compat.Verdict {
	if h.two.token == "" || !strings.Contains(string(h.configJSON), wire2MarkerPattern(h.two.token)) {
		return compat.Failed("the written session configuration carries no readiness marker rule")
	}
	for _, flag := range []string{pureFlag, "--print-logs"} {
		if containsArg(h.serveArgs, flag) {
			return compat.Failed("the 2.x serve command carries " + flag + ", which this line does not take")
		}
	}
	if i := indexOfArg(h.serveArgs, "--log-level"); i < 0 || i+1 >= len(h.serveArgs) || h.serveArgs[i+1] != strings.ToLower(runtimeLogLevel) {
		return compat.Failed("the 2.x serve command does not carry its log level in lower case")
	}
	if !containsArg(h.two.launchEnv, envKey(disableProjectConfigEnv)+"=1") {
		return compat.Failed("a pre-approved session's environment does not disable the project's configuration")
	}
	if v := h.judgeWire2PluginConfig(); !v.Pass {
		return v
	}
	return compat.Passed("the session configuration, the serve command and the environment carry what the driver writes, and a session that names a plugin lists and allows it")
}

// judgeWire2PluginConfig holds what was written for a 2.x session that names a
// plugin: one directory per plugin under `plugins`, its copy as that directory's
// entry file, a `plugin.use` policy that denies every plugin then allows the
// directory, and the same directory merged into the inline configuration so a
// project cannot remove it by id. The 1.x `plugin` key is not written.
func (h *compatHarness) judgeWire2PluginConfig() compat.Verdict {
	var cfg struct {
		Plugins  []string           `json:"plugins"`
		Policies []wire2PolicyEntry `json:"policies"`
		Plugin   json.RawMessage    `json:"plugin"`
	}
	if err := json.Unmarshal(h.two.pluginJSON, &cfg); err != nil {
		return compat.Failed("the configuration of a 2.x session that names a plugin is not readable: " + err.Error())
	}
	if len(cfg.Plugins) != 1 || len(h.two.pluginDirs) != 1 || cfg.Plugins[0] != h.two.pluginDirs[0] {
		return compat.Failed(fmt.Sprintf("the configuration of a 2.x session that names a plugin has no `plugins` list naming its copy's directory (it lists %d)", len(cfg.Plugins)))
	}
	if _, err := os.Stat(filepath.Join(h.two.pluginDirs[0], "index.js")); err != nil {
		return compat.Failed("the `plugins` entry of a 2.x session that names a plugin does not name a directory holding a written copy")
	}
	if len(cfg.Policies) != 2 ||
		cfg.Policies[0] != (wire2PolicyEntry{Action: "plugin.use", Effect: "deny", Resource: "*"}) ||
		cfg.Policies[1] != (wire2PolicyEntry{Action: "plugin.use", Effect: "allow", Resource: h.two.pluginDirs[0]}) {
		return compat.Failed("the `policies` of a 2.x session that names a plugin do not deny every plugin then allow its directory")
	}
	var inline struct {
		Plugins []string `json:"plugins"`
	}
	if err := json.Unmarshal([]byte(h.two.pluginInline), &inline); err != nil {
		return compat.Failed("the inline configuration of a 2.x session that names a plugin is not readable: " + err.Error())
	}
	if len(inline.Plugins) != 1 || inline.Plugins[0] != h.two.pluginDirs[0] {
		return compat.Failed("the inline configuration of a 2.x session that names a plugin does not list its copy's directory")
	}
	if len(cfg.Plugin) > 0 {
		return compat.Failed("the configuration of a 2.x session that names a plugin carries a 1.x `plugin` key")
	}
	return compat.Passed("the plugin is listed and allowed in the configuration, and kept in the inline configuration")
}

func indexOfArg(args []string, want string) int {
	for i, a := range args {
		if a == want {
			return i
		}
	}
	return -1
}
