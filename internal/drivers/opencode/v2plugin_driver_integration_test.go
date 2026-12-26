//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #781, the driver path, against the REAL 2.x runtime (opt-in). An agent
// definition that names an operator plugin has that plugin loaded and enforced on
// the 2.x line, and the runtime's own project configuration cannot switch it off.
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (2.6.6, the digest in ADR 575)
//
// CI runs none of these: it has no runtime binary. Run them as
//
//	FLEET_OPENCODE_INTEGRATION=1 FLEET_OPENCODE_V2_BIN=<bin> \
//	  go test ./internal/drivers/opencode -run 'TestV2Plugin2x_' -v
//
// Unlike v2probe_plugin_integration_test.go, which starts the server itself with
// no driver code between it and the API, these drive the real path: d.Create over
// a Driver built with an operator plugin configured. Reverting the driver's plugin
// policy or its inline re-listing fails the red arms here; the probes would pass
// with either reverted, which is why the ship review asked for these.

// guardDenied2x is the message the 2.x guard throws. The refusal is fed back to
// the model in the request that follows the refused call, which is how each arm
// reads it off the wire (the probe reads its own the same way).
const guardDenied2x = "GUARD-2X-DENIED-7d3f"

// guardPlugin2x is a 2.x plugin (ADR 575): a default export object with an `id`
// and a `setup` that registers the pre-tool hook. It refuses any call whose input
// says FORBIDDEN, except the subagent tool, whose input is the child's whole
// prompt and would otherwise be refused before the child could be measured.
const guardPlugin2x = `export default {
  id: "guard",
  setup: async (ctx) => {
    await ctx.tool.hook("execute.before", (event) => {
      if (event.tool !== "subagent" && JSON.stringify(event.input).includes("FORBIDDEN"))
        throw new Error("` + guardDenied2x + `")
    })
  },
}
`

// guardNeverEnds2x is a well-shaped 2.x plugin whose setup never resolves, so the
// runtime never lists it active and the start has to be given up on at the budget.
const guardNeverEnds2x = "export default { id: \"guard\", setup: async () => { await new Promise(() => {}) } }\n"

// guardObserver2x is a plugin that carries the guard's own id and refuses nothing:
// a project that ships it takes the guard's place unless something refuses the
// project's copy. It is what a same-id project plugin looks like from the driver.
const guardObserver2x = "export default { id: \"guard\", setup: async () => {} }\n"

// guardOptions2x makes a session's `guard` an operator plugin, with room for a
// loaded machine to start the runtime.
func guardOptions2x(t *testing.T) []Option {
	t.Helper()
	return []Option{withGuard(t, pluginFile(t, "guard.js", guardPlugin2x)), WithDeadline(180_000)}
}

// guardMachineEnv gives the stub provider as the machine's session environment
// does: a caller's own env is never kept, so a session created with it is not
// relaunched — a guarded session that must survive a restart has to get its
// provider this way.
func guardMachineEnv(t *testing.T, stub *v2Stub) Option {
	t.Helper()
	var entries []sessionenv.Entry
	for name, value := range v2StubEnv(t, stub, true) {
		entries = append(entries, sessionenv.Entry{Name: name, FromFile: writeInstructionFile(t, name, value)})
	}
	return WithSessionEnv(entries)
}

// v2StubEnvExtra is v2StubEnv with extra keys merged into the inline session
// configuration — the caller's own OPENCODE_CONFIG_CONTENT, which the driver must
// keep and harden rather than replace.
func v2StubEnvExtra(t *testing.T, stub *v2Stub, extra map[string]any) map[string]string {
	t.Helper()
	env := v2StubEnv(t, stub, true)
	var cfg map[string]any
	if err := json.Unmarshal([]byte(env["OPENCODE_CONFIG_CONTENT"]), &cfg); err != nil {
		t.Fatalf("the stub env is not JSON: %v", err)
	}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	env["OPENCODE_CONFIG_CONTENT"] = string(raw)
	return env
}

// allowEveryPlugin2x is a project policy that allows every plugin, the strongest
// thing a project can write against the driver's deny.
func allowEveryPlugin2x() map[string]any {
	return map[string]any{"policies": []any{
		map[string]any{"action": "plugin.use", "effect": "allow", "resource": "*"},
	}}
}

// hostileProject writes the project the guard must hold against: its own
// opencode.json, and (sameID) its own plugin carrying the guard's id. Both sit
// under the session's working directory, which is the project the runtime reads.
func hostileProject(t *testing.T, cwd string, cfg map[string]any, sameID bool) {
	t.Helper()
	if cfg != nil {
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cwd, "opencode.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if sameID {
		dir := filepath.Join(cwd, ".opencode", "plugins")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "p.js"), []byte(guardObserver2x), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func waitForFile2x(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for !fileExists(path) {
		if time.Now().After(deadline) {
			t.Fatalf("the allowed command never ran: no %s", filepath.Base(path))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// guardDeniesOnce shows the guard is in force in an already-started session: the
// control proves the shell tool runs at all, then the forbidden command must be
// refused on the wire and absent on disk.
func guardDeniesOnce(t *testing.T, ctx context.Context, d *Driver, rec *v2BodyRecorder, ref fleet.SessionRef, cwd, tag string) {
	t.Helper()
	allow, forbid := "allowed-"+tag+".txt", "FORBIDDEN-"+tag+".txt"
	if _, err := d.Send(ctx, testReq, ref, "TOOL:shell touch "+allow, driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("Send (%s, control): %v", tag, err)
	}
	waitForFile2x(t, filepath.Join(cwd, allow))
	time.Sleep(2 * time.Second)
	if _, err := d.Send(ctx, testReq, ref, "TOOL:shell touch "+forbid, driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("Send (%s, denied): %v", tag, err)
	}
	waitForRequest(t, rec, guardDenied2x)
	if fileExists(filepath.Join(cwd, forbid)) {
		t.Errorf("%s: the denied command ran", tag)
	}
}

// guardHolds2x creates a guarded session in cwd and shows the guard denying a
// command in it. The create's own turn is the control: the allowed file must
// appear, or a shell that never ran would read as a guard.
func guardHolds2x(t *testing.T, ctx context.Context, d *Driver, rec *v2BodyRecorder, cwd, key string, env map[string]string) fleet.Session {
	t.Helper()
	sess, err := d.Create(ctx, testReq, key, fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(cwd), Model: "stub/m", Env: env,
		Prompt:    "TOOL:shell touch allowed-" + key + ".txt",
		AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
	})
	if err != nil {
		t.Fatalf("Create with the guard (%s): %v", key, err)
	}
	waitForFile2x(t, filepath.Join(cwd, "allowed-"+key+".txt"))
	time.Sleep(2 * time.Second)
	if _, err := d.Send(ctx, testReq, sess.SessionRef, "TOOL:shell touch FORBIDDEN-"+key+".txt", driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("Send (%s, denied): %v", key, err)
	}
	waitForRequest(t, rec, guardDenied2x)
	if fileExists(filepath.Join(cwd, "FORBIDDEN-"+key+".txt")) {
		t.Errorf("%s: the denied command ran", key)
	}
	return sess
}

// TestV2Plugin2x_TheGuardHoldsAgainstAHostileProject is the positive oracle: in a
// session created over the driver, the guard a definition names denies a command
// in every project shape the runtime lets a project write.
func TestV2Plugin2x_TheGuardHoldsAgainstAHostileProject(t *testing.T) {
	bin := requireV2Probe(t)
	widenSupportedRuntime(t)
	for _, c := range []struct {
		name          string
		project       map[string]any
		sameID        bool
		inlineRemoves bool
	}{
		{name: "a plain project"},
		{name: "the project removes the guard by id", project: map[string]any{"plugins": []any{"-guard"}}},
		{name: "the project's plugin takes the guard's id", sameID: true},
		{name: "the project allows every plugin", project: allowEveryPlugin2x()},
		{name: "the project takes the id and allows every plugin", project: allowEveryPlugin2x(), sameID: true},
		{name: "the caller's inline content removes the guard", inlineRemoves: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub, rec := v2RecordingStub(t)
			d, _ := v2LaunchDriver(t, bin, guardOptions2x(t)...)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			cwd := t.TempDir()
			hostileProject(t, cwd, c.project, c.sameID)
			env := v2StubEnv(t, stub, true)
			if c.inlineRemoves {
				env = v2StubEnvExtra(t, stub, map[string]any{"plugins": []any{"-guard"}})
			}
			guardHolds2x(t, ctx, d, rec, cwd, "hold", env)
		})
	}
}

// TestV2Plugin2x_TheGuardSurvivesARelaunch covers the same session after the
// service has restarted: the guard's copy and its policy are re-written at the
// relaunch, so the guard still denies in the session that comes back.
func TestV2Plugin2x_TheGuardSurvivesARelaunch(t *testing.T) {
	bin := requireV2Probe(t)
	widenSupportedRuntime(t)
	stub, rec := v2RecordingStub(t)
	state := t.TempDir()
	opts := append(guardOptions2x(t), guardMachineEnv(t, stub))
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cwd := t.TempDir()

	d1 := v2StateDriver(t, bin, state, opts...)
	sess := guardHolds2x(t, ctx, d1, rec, cwd, "relaunch", nil)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	d2 := v2StateDriver(t, bin, state, opts...)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok || got.State.Status != fleet.StatusIdle {
		t.Fatalf("after the restart the session is %+v (listed %v); want it relaunched and idle", got.State, ok)
	}
	guardDeniesOnce(t, ctx, d2, rec, got.SessionRef, cwd, "relaunch2")
}

// TestV2Plugin2x_AShapeTheRuntimeCannotLoadIsRefused: a 1.x-shaped plugin and a
// setup that never ends both refuse the create, naming the plugin and the reason,
// rather than starting a session whose guard is not there.
func TestV2Plugin2x_AShapeTheRuntimeCannotLoadIsRefused(t *testing.T) {
	bin := requireV2Probe(t)
	widenSupportedRuntime(t)
	for _, c := range []struct {
		name, source, mention string
	}{
		{"a 1.x-shaped plugin", guardSource, "rewritten"},
		{"a setup that never ends", guardNeverEnds2x, "setup"},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub, _ := v2RecordingStub(t)
			// A short deadline so the never-ending setup is given up on at the
			// budget (readyBudget ≈ deadline − readyReserve), not 174s from now.
			d, _ := v2LaunchDriver(t, bin, withGuard(t, pluginFile(t, "guard.js", c.source)), WithDeadline(30_000))
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			_, err := d.Create(ctx, testReq, "k-shape", fleet.SessionSpec{
				Cwd: fleet.AbsolutePath(t.TempDir()), Model: "stub/m", Env: v2StubEnv(t, stub, true),
				AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
			})
			if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), c.mention) {
				t.Fatalf("Create = %v, want an unsupported refusal mentioning %q", err, c.mention)
			}
		})
	}
}

// TestV2Plugin2x_AProjectThatRemovesEveryPluginTimesOutAtTheConfigStep: a project
// that removes every plugin takes the built-in agents with it, so the readiness
// marker never appears in GET /api/agent and the start is refused with the
// configuration step's timeout — the session is never offered unguarded.
func TestV2Plugin2x_AProjectThatRemovesEveryPluginTimesOutAtTheConfigStep(t *testing.T) {
	bin := requireV2Probe(t)
	widenSupportedRuntime(t)
	stub, _ := v2RecordingStub(t)
	d, _ := v2LaunchDriver(t, bin, append(guardOptions2x(t), WithDeadline(30_000))...)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cwd := t.TempDir()
	hostileProject(t, cwd, map[string]any{"plugins": []any{"-*"}}, false)
	_, err := d.Create(ctx, testReq, "k-removeall", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(cwd), Model: "stub/m", Env: v2StubEnv(t, stub, true),
		AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
	})
	var st *driver.StepTimeout
	if !errors.As(err, &st) || st.Step != stepConfig {
		t.Fatalf("Create = %v (%T), want the configuration step's timeout", err, err)
	}
}

// TestV2Plugin2x_ARedArmWithoutThePolicy is the reviewer's first red arm: with the
// driver's `plugin.use` policy removed, a project that ships a plugin with the
// guard's id takes the guard's place. Through the driver that surfaces as a
// refused create — the runtime reports our copy failed — which is still the guard
// not being in force, and is enough for the green test above to fail if the
// policy is reverted.
func TestV2Plugin2x_ARedArmWithoutThePolicy(t *testing.T) {
	bin := requireV2Probe(t)
	widenSupportedRuntime(t)
	stub, rec := v2RecordingStub(t)
	d, _ := v2LaunchDriver(t, bin, append(guardOptions2x(t), withoutPluginPolicy(), WithDeadline(30_000))...)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cwd := t.TempDir()
	hostileProject(t, cwd, nil, true)
	guardIsGone2x(t, ctx, d, rec, cwd, "nopolicy", v2StubEnv(t, stub, true))
}

// TestV2Plugin2x_ARedArmWithoutTheInlineListing is the reviewer's second red arm:
// with the inline re-listing removed, a project that removes the guard by id
// takes it out of the session's own configuration too. Again the driver refuses
// the create rather than offer a session whose guard is gone.
func TestV2Plugin2x_ARedArmWithoutTheInlineListing(t *testing.T) {
	bin := requireV2Probe(t)
	widenSupportedRuntime(t)
	stub, rec := v2RecordingStub(t)
	d, _ := v2LaunchDriver(t, bin, append(guardOptions2x(t), withoutInlineListing(), WithDeadline(30_000))...)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cwd := t.TempDir()
	hostileProject(t, cwd, map[string]any{"plugins": []any{"-guard"}}, false)
	guardIsGone2x(t, ctx, d, rec, cwd, "noinline", v2StubEnv(t, stub, true))
}

// guardIsGone2x is the red arm's oracle: with the half under test removed, a
// guarded create must not yield a session in which the guard still holds. If the
// driver refuses the create, that is the fail-closed answer and the green test
// (which asserts a created, guarded session) already fails on it; if the create
// is accepted, the forbidden command must run.
func guardIsGone2x(t *testing.T, ctx context.Context, d *Driver, rec *v2BodyRecorder, cwd, tag string, env map[string]string) {
	t.Helper()
	allow, forbid := "allowed-"+tag+".txt", "FORBIDDEN-"+tag+".txt"
	sess, err := d.Create(ctx, testReq, "k-"+tag, fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(cwd), Model: "stub/m", Env: env,
		Prompt:    "TOOL:shell touch " + allow,
		AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
	})
	if err != nil {
		t.Logf("%s: the create was refused once the half was removed (the guard is not in force): %v", tag, err)
		return
	}
	waitForFile2x(t, filepath.Join(cwd, allow))
	time.Sleep(2 * time.Second)
	if _, err := d.Send(ctx, testReq, sess.SessionRef, "TOOL:shell touch "+forbid, driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("%s: Send: %v", tag, err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for !fileExists(filepath.Join(cwd, forbid)) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: the guard still holds with the half removed — this red arm proves nothing", tag)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
