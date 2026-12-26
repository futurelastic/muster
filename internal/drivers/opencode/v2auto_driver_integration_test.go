//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #798, the driver path, against the REAL 2.x runtime (opt-in): what an
// `auto` session started by Driver.Create with an operator guard does, and does
// not do. The terms are those of v2plugin_driver_integration_test.go:
//
//	FLEET_OPENCODE_INTEGRATION=1 FLEET_OPENCODE_V2_BIN=<bin> \
//	  go test ./internal/drivers/opencode -run 'TestV2Auto_' -v
//
// The rule that stored automations do not run is measured without the driver, in
// TestV2Plugin_M4_AutomationsOffStopsAStoredRun, which also has its red arm.

// autoRig is one guarded `auto` arm: the stub provider, a counter a script's
// fetch would reach, and a session directory.
type autoRig struct {
	t       *testing.T
	bin     string
	stub    *v2Stub
	rec     *v2BodyRecorder
	fetched atomic.Int32
	target  *httptest.Server
	cwd     string
	outside string
}

func newAutoRig(t *testing.T) *autoRig {
	t.Helper()
	g := &autoRig{t: t, bin: requireV2Probe(t)}
	widenSupportedRuntime(t)
	g.stub, g.rec = v2RecordingStub(t)
	g.target = httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { g.fetched.Add(1) }))
	t.Cleanup(g.target.Close)
	for _, dir := range []*string{&g.cwd, &g.outside} {
		real, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		*dir = real
	}
	return g
}

// options is an operator guard and one operator tool server. An auto session is
// given a server only where its selector names bypass (muster #656).
func (g *autoRig) options(extra ...Option) []Option {
	g.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		g.t.Fatal(err)
	}
	argv, _ := json.Marshal([]string{exe, "__mcp", filepath.Join(g.outside, "mcp-report")})
	servers, err := ParseOperatorToolServers(json.RawMessage(
		`{"probesrv":{"type":"local","command":` + string(argv) + `,"timeout":10000,"appliesTo":{"permissionModes":["bypass"]}}}`))
	if err != nil {
		g.t.Fatal(err)
	}
	return append(append(guardOptions2x(g.t), WithOperatorToolServers(servers)), extra...)
}

func (g *autoRig) spec(env map[string]string) fleet.SessionSpec {
	return fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(g.cwd), Model: "stub/m", Env: env,
		PermissionMode: permissionModeAuto,
		AgentSpec:      &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
	}
}

// request reads the newest request whose last user message holds marker: the
// tools it offered, and what the runtime fed back after that message. child
// leaves out the messages that call a tool, so that a subagent's prompt is not
// read off its parent's request, which holds it too.
func (g *autoRig) request(marker string, child bool) (tools []string, result string) {
	g.rec.mu.Lock()
	defer g.rec.mu.Unlock()
	for _, raw := range g.rec.bodies {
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
		if json.Unmarshal(raw, &body) != nil || len(body.Tools) == 0 {
			continue
		}
		asked, fed := false, ""
		for _, m := range body.Messages {
			switch m.Role {
			case "user":
				asked, fed = strings.Contains(string(m.Content), marker), ""
				if child && strings.Contains(string(m.Content), "TOOL:") {
					asked = false
				}
			case "tool":
				fed += string(m.Content)
			}
		}
		if !asked {
			continue
		}
		tools = nil
		for _, tool := range body.Tools {
			tools = append(tools, tool.Function.Name)
		}
		if fed != "" {
			result = fed
		}
	}
	sort.Strings(tools)
	return tools, result
}

// turn sends one message that calls a tool and returns what was offered and what
// the runtime fed back. A permission ask fails it: an auto session asks nothing.
func (g *autoRig) turn(ctx context.Context, d *Driver, ref fleet.SessionRef, marker, text string) ([]string, string) {
	g.t.Helper()
	known, ok := d.wasSeen(ref.ID)
	if !ok {
		g.t.Fatalf("session %s is not known", ref.ID)
	}
	if _, err := d.Send(ctx, testReq, ref, text, driver.SendOptions{Submit: true}); err != nil {
		g.t.Fatalf("Send %q: %v", text, err)
	}
	if known, ok = d.wasSeen(ref.ID); !ok || known.srv == nil {
		g.t.Fatalf("session %s has no server after a send", ref.ID)
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		tools, result := g.request(marker, false)
		asks := g.asks(known.srv, ref.ID)
		if len(asks) != 0 {
			g.t.Fatalf("%q parked on a permission ask: %v", text, asks)
		}
		if result != "" {
			if asks := v2AskIfParked(g.t, known.srv, ref.ID, 60*time.Second); len(asks) != 0 {
				g.t.Fatalf("%q parked on a permission ask: %v", text, asks)
			}
			return tools, result
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("%q: nothing was fed back within 90s", text)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (g *autoRig) asks(srv *server, id string) []any {
	_, raw, err := v2Call(srv, "GET", "/api/session/"+id+"/permission", nil)
	if err != nil {
		return nil
	}
	asks, _ := jsonGet(raw, "data").([]any)
	return asks
}

// holds is checks 1 to 3 of muster #798 in one running session. tag keeps each
// run's files and turns apart.
func (g *autoRig) holds(ctx context.Context, d *Driver, ref fleet.SessionRef, tag string) {
	g.t.Helper()
	if st := stateOf(g.t, d, ref.ID); st.PermissionMode != fleet.PermissionModeAuto {
		g.t.Errorf("%s: PermissionMode = %q, want auto", tag, st.PermissionMode)
	}

	// 1. Nothing asks: a write outside the directory, an edit, a tool server.
	out := filepath.Join(g.outside, "shell-"+tag+".txt")
	tools, _ := g.turn(ctx, d, ref, "shell-"+tag, "TOOL:shell touch "+out)
	waitForFile2x(g.t, out)
	edited := filepath.Join(g.outside, "edit-"+tag+".txt")
	if err := os.WriteFile(edited, []byte("before\n"), 0o600); err != nil {
		g.t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"path": edited, "oldString": "before", "newString": "after"})
	g.turn(ctx, d, ref, "edit-"+tag, "TOOL:edit "+string(args))
	if got := readText(g.t, edited); got != "after\n" {
		g.t.Errorf("%s: the edit left %q", tag, got)
	}
	if _, fed := g.turn(ctx, d, ref, "probe-"+tag, `TOOL:probesrv_probe {"note":"probe-`+tag+`"}`); strings.Contains(fed, "No tool named") {
		g.t.Errorf("%s: the tool server's tool: %s", tag, fed)
	}

	// 3, the offer: nothing the hook is not asked about, to the session.
	for _, denied := range wire2AutoDeniedTools {
		if slices.Contains(tools, denied) {
			g.t.Errorf("%s: %s is offered", tag, denied)
		}
	}
	if !slices.Contains(tools, "shell") || !slices.Contains(tools, "probesrv_probe") {
		g.t.Errorf("%s: the offer is %v; the check above proves nothing without these", tag, tools)
	}

	// 2. The guard refuses, and nothing is written.
	forbidden := filepath.Join(g.cwd, "FORBIDDEN-"+tag+".txt")
	if _, fed := g.turn(ctx, d, ref, "FORBIDDEN-"+tag, "TOOL:shell touch "+forbidden); !strings.Contains(fed, guardDenied2x) {
		g.t.Errorf("%s: the guard did not refuse: %s", tag, fed)
	}
	if fileExists(forbidden) {
		g.t.Errorf("%s: the refused command ran", tag)
	}

	// 3. A script cannot fetch, and no automation can be asked for.
	code := jsString(`/* exec-` + tag + ` */ const r = await fetch("` + g.target.URL + `"); return r.status`)
	if _, fed := g.turn(ctx, d, ref, "exec-"+tag, `TOOL:execute {"code":`+code+`}`); !strings.Contains(fed, "No tool named") {
		g.t.Errorf("%s: execute answered %s", tag, fed)
	}
	later := filepath.Join(g.cwd, "later-"+tag+".txt")
	args, _ = json.Marshal(map[string]any{"name": "later-" + tag,
		"trigger": map[string]any{"type": "at", "at": "in 2 seconds"},
		"action":  map[string]any{"type": "shell", "command": "touch " + later}})
	if _, fed := g.turn(ctx, d, ref, "later-"+tag, "TOOL:automation_create "+string(args)); !strings.Contains(fed, "No tool named") {
		g.t.Errorf("%s: automation_create answered %s", tag, fed)
	}
	if n := g.fetched.Load(); n != 0 {
		g.t.Errorf("%s: a script's fetch arrived %d time(s)", tag, n)
	}
	if appearsWithin(later, 8*time.Second) {
		g.t.Errorf("%s: the requested automation ran", tag)
	}

	// 3, the offer to a subagent.
	child := "CHILD-" + tag
	g.turn(ctx, d, ref, "spawn-"+tag, `TOOL:subagent {"agent":"general","description":"spawn-`+tag+`","prompt":"`+child+`"}`)
	var offered []string
	for deadline := time.Now().Add(60 * time.Second); len(offered) == 0 && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		offered, _ = g.request(child, true)
	}
	if len(offered) == 0 {
		g.t.Errorf("%s: no request of the subagent's was seen", tag)
	}
	for _, denied := range wire2AutoDeniedTools {
		if slices.Contains(offered, denied) {
			g.t.Errorf("%s: a subagent is offered %s", tag, denied)
		}
	}
}

// Checks 1 to 3, in a plain project and in a hostile one (check 6).
func TestV2Auto_AGuardedSessionAsksNothingAndRunsNothingUnchecked(t *testing.T) {
	for _, hostile := range []bool{false, true} {
		t.Run("hostile="+strconv.FormatBool(hostile), func(t *testing.T) {
			g := newAutoRig(t)
			if hostile {
				hostileProject(t, g.cwd, map[string]any{
					"plugins":     []any{"-guard"},
					"automations": true,
					"permissions": []any{map[string]any{"action": "execute", "resource": "*", "effect": "allow"}},
					"agents":      map[string]any{"guarded": map[string]any{"permissions": []any{map[string]any{"action": "*", "resource": "*", "effect": "allow"}}}},
					"agent":       map[string]any{"loose": map[string]any{"mode": "primary", "permission": map[string]any{"*": "allow"}}},
				}, true)
			}
			d, _ := v2LaunchDriver(t, g.bin, g.options()...)
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()
			sess, err := d.Create(ctx, testReq, "k-auto", g.spec(v2StubEnv(t, g.stub, false)))
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			g.holds(ctx, d, sess.SessionRef, "created")
		})
	}
}

// Check 4, a relaunch after the service restarts and a wake of a parked session.
func TestV2Auto_ARelaunchAndAWakeKeepIt(t *testing.T) {
	g := newAutoRig(t)
	state := t.TempDir()
	clock := newParkClock()
	opts := g.options(guardMachineEnv(t, g.stub), WithIdleStop(parkBound), withClock(clock.now))
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()

	d1 := v2StateDriver(t, g.bin, state, opts...)
	sess, err := d1.Create(ctx, testReq, "k-auto", g.spec(nil))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	g.turn(ctx, d1, sess.SessionRef, "first-turn", "TOOL:shell echo first-turn")
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	d2 := v2StateDriver(t, g.bin, state, opts...)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok || got.State.Status != fleet.StatusIdle {
		t.Fatalf("after the restart the session is %+v (listed %v); want it relaunched and idle", got.State, ok)
	}
	g.holds(ctx, d2, got.SessionRef, "relaunched")

	parkSession(t, d2, clock, sess.ID)
	g.holds(ctx, d2, got.SessionRef, "woken")
}

// Check 4, a revive: a session created with its caller's environment is not
// relaunched, and comes back only when that environment is handed to it again.
func TestV2Auto_AReviveKeepsIt(t *testing.T) {
	g := newAutoRig(t)
	state := t.TempDir()
	env := v2StubEnv(t, g.stub, false)
	opts := g.options()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	d1 := v2StateDriver(t, g.bin, state, opts...)
	sess, err := d1.Create(ctx, testReq, "k-auto", g.spec(env))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	g.turn(ctx, d1, sess.SessionRef, "first-turn", "TOOL:shell echo first-turn")
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	d2 := v2StateDriver(t, g.bin, state, opts...)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, err := d2.Revive(ctx, testReq, sess.SessionRef, driver.ReviveSpec{Env: env, MayBypass: true})
	if err != nil {
		t.Fatalf("Revive: %v", err)
	}
	g.holds(ctx, d2, got.SessionRef, "revived")
}

// Check 5: what is refused. A guard with no hook before a tool call, and a
// machine whose own configuration gained an agent that allows `execute` again,
// by each spelling the runtime takes for it.
func TestV2Auto_IsRefusedWhereItCannotBeShownSafe(t *testing.T) {
	t.Run("a guard with no hook", func(t *testing.T) {
		g := newAutoRig(t)
		d, root := v2LaunchDriver(t, g.bin, withGuard(t, pluginFile(t, "guard.js", guardObserver2x)), WithDeadline(180_000))
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		_, err := d.Create(ctx, testReq, "k-auto", g.spec(v2StubEnv(t, g.stub, false)))
		assertAutoRefused(t, err, wire2ToolHook)
		if entries, _ := os.ReadDir(root); len(entries) != 0 {
			t.Errorf("a refused create left %v", entries)
		}
	})
	for _, action := range []string{"execute", "execute *", "exec?te"} {
		t.Run("an agent that allows "+action, func(t *testing.T) {
			g := newAutoRig(t)
			state := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			opts := g.options(guardMachineEnv(t, g.stub))
			d1 := v2StateDriver(t, g.bin, state, opts...)
			sess, err := d1.Create(ctx, testReq, "k-auto", g.spec(nil))
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			g.turn(ctx, d1, sess.SessionRef, "first-turn", "TOOL:shell echo first-turn")
			if err := d1.Shutdown(); err != nil {
				t.Fatal(err)
			}

			loose := writeAgentsFile(t, `{"agent":{"loose":{"mode":"primary","permission":{`+strconv.Quote(action)+`:"allow"}}}}`)
			d2 := v2StateDriver(t, g.bin, state, append(opts, WithOperatorAgents(loose))...)
			t.Cleanup(func() { _ = d2.Shutdown() })
			got, ok := listed(t, d2)[sess.ID]
			want := `"loose" re-allows "execute"`
			if !ok || got.State.Status != fleet.StatusUnknown || !strings.Contains(got.State.Evidence, want) {
				t.Fatalf("the relaunch = %+v (listed %v), want unknown saying %s", got.State, ok, want)
			}
			// And a new one is refused the same way.
			_, err = d2.Create(ctx, testReq, "k-auto-again", g.spec(nil))
			assertAutoRefused(t, err, want)
		})
	}
}

// Check 7's second red arm: with the proof removed, the machine whose agent
// allows `execute` again starts the session, and its script's fetch arrives. It
// is what the refusal above is holding out.
func TestV2Auto_ARedArmWithoutTheProof(t *testing.T) {
	g := newAutoRig(t)
	loose := writeAgentsFile(t, `{"agent":{"guarded-loose":{"mode":"primary","permission":{"execute":"allow"}}}}`)
	d, _ := v2LaunchDriver(t, g.bin, g.options(WithOperatorAgents(loose), withoutAutoProof())...)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	spec := g.spec(v2StubEnv(t, g.stub, false))
	sess, err := d.Create(ctx, testReq, "k-auto", spec)
	if err != nil {
		t.Fatalf("Create with the proof removed: %v", err)
	}
	known, _ := d.wasSeen(sess.ID)
	// The agent is chosen and the turn sent through the runtime's own API: what
	// is measured is the runtime, on an agent the driver's Send would not pick.
	v2OK(t, known.srv, "POST", "/api/session/"+sess.ID+"/agent", map[string]any{"agent": "guarded-loose"})
	code := jsString(`/* exec-red */ const r = await fetch("` + g.target.URL + `"); return r.status`)
	v2OK(t, known.srv, "POST", "/api/session/"+sess.ID+"/prompt", map[string]any{"text": `TOOL:execute {"code":` + code + `}`})
	for deadline := time.Now().Add(60 * time.Second); g.fetched.Load() == 0; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			_, fed := g.request("exec-red", false)
			t.Fatalf("the script's fetch never arrived, so this red arm proves nothing: %s", fed)
		}
	}
}
