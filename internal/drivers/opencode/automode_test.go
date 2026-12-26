package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #656: `permissionMode: "auto"` — bypass's posture with a guard plugin
// attached, and nothing without one.

// hookedSource has the hook an auto session requires; guardSource (a plugin that
// loads and returns no hook) and eventOnlySource do not.
const (
	hookedSource    = "export default async () => ({ \"tool.execute.before\": async () => {} })\n"
	eventOnlySource = "export default async () => ({ event: async () => {} })\n"
)

func autoSpec() fleet.SessionSpec {
	return fleet.SessionSpec{PermissionMode: permissionModeAuto, AgentSpec: guarded()}
}

// assertAutoRefused is that a refusal is `unsupported`, says why, and gives a
// client no way to fall back to a session without the guard.
func assertAutoRefused(t *testing.T, err error, mention string) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || !strings.Contains(fe.Message, mention) {
		t.Fatalf("err = %v, want an unsupported refusal saying %q", err, mention)
	}
	if fe.Reason != "" || strings.Contains(fe.Message, "bypass") {
		t.Errorf("err = %v, want no reason and no other mode to fall back to", err)
	}
}

func TestAutoMode_ListedOnlyWhereAGuardCanBeAttached(t *testing.T) {
	without := []string{"default", "bypass"}
	with := []string{"default", "auto", "bypass"}
	source := pluginFile(t, "g.js", guardSource)

	plain, _ := newIsolatedDriver(t)
	if got := plain.Capabilities().CreatePermissionModes; !reflect.DeepEqual(got, without) {
		t.Errorf("no plugin configured: %v, want %v", got, without)
	}
	guardedDriver, _ := newIsolatedDriver(t, withGuard(t, source))
	if got := guardedDriver.Capabilities().CreatePermissionModes; !reflect.DeepEqual(got, with) {
		t.Errorf("a plugin configured: %v, want %v", got, with)
	}
	shared := newTestDriver(t, newFakeServer(t))
	shared.plugins = mustParsePlugins(t, map[string]string{"guard": source})
	if got := shared.Capabilities().CreatePermissionModes; !reflect.DeepEqual(got, without) {
		t.Errorf("shared mode: %v, want %v", got, without)
	}
}

func TestAutoMode_A2xRuntimeListsNoAutoAndRefusesIt(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	widenSupportedRuntime(t)
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	d, root := newIsolatedDriver(t, withGuard(t, pluginFile(t, "g.js", guardSource)))
	if slices.Contains(d.Capabilities().CreatePermissionModes, permissionModeAuto) {
		t.Error("auto is listed on the 2.x line")
	}
	assertAutoRefused(t, refusedCreate(t, d, fleet.SessionSpec{PermissionMode: permissionModeAuto}), "2.x")
	// A definition naming a plugin does not change it: the mode is not offered
	// on this line at all (#798).
	assertAutoRefused(t, refusedCreate(t, d, autoSpec()), "2.x")
	if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
		t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
	}
}

func TestAutoMode_IsRefusedWithoutAGuard(t *testing.T) {
	source := pluginFile(t, "g.js", guardSource)
	for _, c := range []struct {
		name string
		opts []Option
		spec fleet.SessionSpec
		want string
	}{
		{"no definition", []Option{withGuard(t, source)},
			fleet.SessionSpec{PermissionMode: permissionModeAuto}, "only to a session with a guard"},
		{"a named agent and no definition", []Option{withGuard(t, source)},
			fleet.SessionSpec{PermissionMode: permissionModeAuto, Agent: "build"}, "only to a session with a guard"},
		{"a definition naming no plugin", []Option{withGuard(t, source)},
			fleet.SessionSpec{PermissionMode: permissionModeAuto, AgentSpec: &fleet.AgentSpec{Name: "r"}}, "only to a session with a guard"},
		{"no plugin configured", nil,
			fleet.SessionSpec{PermissionMode: permissionModeAuto}, "configured no plugin"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, root := newIsolatedDriver(t, c.opts...)
			assertAutoRefused(t, refusedCreate(t, d, c.spec), c.want)
			if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
				t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
			}
		})
	}
}

func TestAutoMode_IsRefusedInSharedMode(t *testing.T) {
	d := newTestDriver(t, newFakeServer(t))
	_, err := d.Create(context.Background(), testReq, "k-auto-shared", fleet.SessionSpec{
		Cwd: "/work/x", PermissionMode: permissionModeAuto,
	})
	assertAutoRefused(t, err, "shared mode")
}

func TestAutoMode_AsksNothingAndKeepsItsPlugin(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := newIsolatedDriver(t, withGuard(t, pluginFile(t, "g.js", hookedSource)))
	auto := mustCreate(t, d, "k-auto", autoSpec())
	bypass := mustCreate(t, d, "k-bypass", fleet.SessionSpec{PermissionMode: fleet.PermissionModeBypass})

	cfg := sessionConfigOf(t, d, auto.ID)
	if got, want := cfg["permission"], sessionConfigOf(t, d, bypass.ID)["permission"]; got == nil || !reflect.DeepEqual(got, want) {
		t.Errorf("permission = %v, want bypass's %v", got, want)
	}
	loader := fileURL(filepath.Join(mustSeen(t, d, auto.ID).srv.dir, agentSpecDirName, pluginsDirName, "01.js"))
	if got := pluginListOf(cfg); !reflect.DeepEqual(got, []string{loader}) {
		t.Errorf("plugin = %v, want the guard's loader %s", got, loader)
	}
	if args := inside(t, d, auto.ID).Args; contains(args, pureFlag) {
		t.Errorf("an auto session was started with %v: --pure keeps the guard out", args)
	}
	if st := stateOf(t, d, auto.ID); st.PermissionMode != fleet.PermissionModeAuto {
		t.Errorf("PermissionMode = %q, want auto", st.PermissionMode)
	}
	if raw, err := json.Marshal(stateOf(t, d, auto.ID)); err != nil || !strings.Contains(string(raw), `"permissionMode":"auto"`) {
		t.Errorf("state on the wire = %s, %v", raw, err)
	}
}

// An auto record is relaunched as auto, and is never run with its tools approved
// and no guard: not when the operator took the plugin away or its file lost the
// hook, and not when the stored definition lost the name.
func TestAutoMode_ARelaunchNeedsTheGuardAgain(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	state := t.TempDir()
	source := pluginFile(t, "g.js", hookedSource)
	first := newStateDriver(t, state, withGuard(t, source))
	spec := autoSpec()
	spec.Prompt = "go"
	sess := mustCreate(t, first, "k-auto", spec)
	dir := mustSeen(t, first, sess.ID).srv.dir
	if rec := first.store.load(sess.ID); rec == nil || rec.PermissionMode != permissionModeAuto {
		t.Fatalf("record = %+v, want permissionMode auto", rec)
	}
	if err := first.Shutdown(); err != nil {
		t.Fatal(err)
	}

	second := newStateDriver(t, state, withGuard(t, source))
	got, ok := listed(t, second)[sess.ID]
	if !ok || got.State.Status == fleet.StatusUnknown || got.State.PermissionMode != fleet.PermissionModeAuto {
		t.Fatalf("after a restart = %+v (listed %v), want the session back in auto", got.State, ok)
	}
	if args := inside(t, second, sess.ID).Args; contains(args, pureFlag) {
		t.Errorf("relaunched with %v", args)
	}
	if got := pluginListOf(sessionConfigOf(t, second, sess.ID)); len(got) != 1 {
		t.Errorf("relaunched with plugins %v, want the guard", got)
	}
	if err := second.Shutdown(); err != nil {
		t.Fatal(err)
	}

	refused := func(label, want string, opts ...Option) {
		t.Helper()
		d := newStateDriver(t, state, opts...)
		got, ok := listed(t, d)[sess.ID]
		if !ok || got.State.Status != fleet.StatusUnknown || !strings.Contains(got.State.Evidence, want) {
			t.Fatalf("%s: state = %+v (listed %v), want unknown saying %q", label, got.State, ok, want)
		}
		if len(d.live) != 0 {
			t.Errorf("%s: a refused relaunch left a server running", label)
		}
		if err := d.Shutdown(); err != nil {
			t.Fatal(err)
		}
	}
	refused("the operator removed the plugin", "has not configured")
	if err := os.WriteFile(source, []byte(eventOnlySource), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("the plugin's file lost the hook", guardHook, withGuard(t, source))
	if err := os.WriteFile(source, []byte(hookedSource), 0o600); err != nil {
		t.Fatal(err)
	}

	// The session can write its own directory: the stored definition is rewritten
	// here without the plugin, as such a session could.
	stored, err := loadAgentSpecDefinition(dir)
	if err != nil {
		t.Fatal(err)
	}
	stored.Plugins = nil
	raw, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, agentSpecDirName)
	if err := os.Remove(filepath.Join(base, agentSpecPartsFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, agentSpecDefinitionFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	refused("the stored definition lost the name", "no guard", withGuard(t, source))
}

// Reviving an auto session starts a session that asks nothing, so it needs the
// send grant, as reviving a bypass one does.
func TestAutoMode_ARevivedSessionNeedsMayBypass(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	state := t.TempDir()
	source := pluginFile(t, "g.js", hookedSource)
	first := newStateDriver(t, state, withGuard(t, source))
	spec := autoSpec()
	spec.Env = map[string]string{"MODEL_KEY": "v"}
	sess := mustCreate(t, first, "k-auto", spec)
	_ = first.Shutdown()

	second := newStateDriver(t, state, withGuard(t, source))
	t.Cleanup(func() { _ = second.Shutdown() })
	_, err := second.Revive(context.Background(), testReq, sess.SessionRef,
		driver.ReviveSpec{Env: spec.Env, MayBypass: false})
	if kindOfErr(err) != fleet.ErrorUnauthorized {
		t.Fatalf("a caller without send: %v; want unauthorized", err)
	}
	if k, _ := second.wasSeen(sess.ID); k.srv != nil {
		t.Error("a server was started for a caller who may not send")
	}
	// The send grant is not a guard: the plugin is judged again here too.
	if err := os.WriteFile(source, []byte(eventOnlySource), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = second.Revive(context.Background(), testReq, sess.SessionRef,
		driver.ReviveSpec{Env: spec.Env, MayBypass: true})
	if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), guardHook) {
		t.Fatalf("a revive whose plugin lost the hook: %v; want unsupported naming the hook", err)
	}
	if k, _ := second.wasSeen(sess.ID); k.srv != nil || len(second.live) != 0 {
		t.Error("a server was left for an auto session with no guard")
	}
	if err := os.WriteFile(source, []byte(hookedSource), 0o600); err != nil {
		t.Fatal(err)
	}
	revived, err := second.Revive(context.Background(), testReq, sess.SessionRef,
		driver.ReviveSpec{Env: spec.Env, MayBypass: true})
	if err != nil {
		t.Fatalf("Revive: %v", err)
	}
	if revived.State.PermissionMode != fleet.PermissionModeAuto {
		t.Errorf("revived in %q, want auto", revived.State.PermissionMode)
	}
}

// A tool server kept from pre-approved sessions is kept from auto ones: its tools
// run without asking there too.
func TestAutoMode_AToolServerSelectorReadsItAsBypass(t *testing.T) {
	const rt = fleet.RuntimeId("opencode")
	spec := fleet.SessionSpec{PermissionMode: permissionModeAuto}
	for _, c := range []struct {
		modes []string
		want  bool
	}{
		{nil, false},
		{[]string{"default"}, false},
		{[]string{"bypass"}, true},
		{[]string{"default", "bypass"}, true},
	} {
		s := ToolServerScope{Scope: sessionenv.Scope{}, PermissionModes: c.modes}
		if got := s.Matches(rt, spec); got != c.want {
			t.Errorf("permissionModes %v: matches = %v, want %v", c.modes, got, c.want)
		}
	}
}

// A plugin that loads and has no hook before a tool call checks nothing: it is
// no guard on its own, and remains a plugin an ordinary session may take.
func TestAutoMode_APluginWithoutTheHookIsNoGuard(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	plugins := WithOperatorPlugins(mustParsePlugins(t, map[string]string{
		"watcher": pluginFile(t, "w.js", eventOnlySource),
		"guard":   pluginFile(t, "g.js", hookedSource),
	}))
	named := func(mode string, names ...string) fleet.SessionSpec {
		return fleet.SessionSpec{PermissionMode: mode, AgentSpec: &fleet.AgentSpec{Name: "r", Plugins: names}}
	}
	d, root := newIsolatedDriver(t, plugins)
	assertAutoRefused(t, refusedCreate(t, d, named(permissionModeAuto, "watcher")), guardHook)
	if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
		t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
	}
	mustCreate(t, d, "k-ordinary", named("", "watcher"))
	// One plugin with the hook is enough, whatever order they are named in.
	mustCreate(t, d, "k-both", named(permissionModeAuto, "watcher", "guard"))
	mustCreate(t, d, "k-other-order", named(permissionModeAuto, "guard", "watcher"))
}

// A session left parked across a restart starts nothing, and still says which
// mode it will wake in.
func TestAutoMode_AParkedSessionReadsAutoAfterARestart(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	guard := withGuard(t, pluginFile(t, "g.js", hookedSource))
	d, clock, _, state := newParkDriver(t, guard)
	sess := mustCreate(t, d, "k-park", autoSpec())
	parkSession(t, d, clock, sess.ID)
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}

	again, _ := restartWith(t, state, parkBound, guard)
	known, ok := again.wasSeen(sess.ID)
	if !ok || known.srv == nil || again.phaseOf(known.srv) != phaseParked {
		t.Fatalf("after the restart the session is not parked%s", whyNotRunning(known))
	}
	if st := parkState(t, again, sess.SessionRef); st.PermissionMode != fleet.PermissionModeAuto {
		t.Errorf("PermissionMode = %q, want auto", st.PermissionMode)
	}
}

// A record made on 1.x in auto is not relaunched as auto on the 2.x line, where
// auto is not offered yet (muster #798): it stays unknown and says why.
func TestAutoMode_A1xAutoRecordIsRefusedWhenRelaunchedOn2x(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	state := t.TempDir()
	source := pluginFile(t, "g.js", hookedSource)
	first := newStateDriver(t, state, withGuard(t, source))
	spec := autoSpec()
	spec.Prompt = "go"
	sess := mustCreate(t, first, "k-auto-line", spec)
	if err := first.Shutdown(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	widenSupportedRuntime(t)
	second := newStateDriver(t, state, withGuard(t, source))
	t.Cleanup(func() { _ = second.Shutdown() })
	got, ok := listed(t, second)[sess.ID]
	if !ok || got.State.Status != fleet.StatusUnknown || !strings.Contains(got.State.Evidence, "2.x") {
		t.Fatalf("the session after the move = %+v (listed %v); want unknown saying 2.x", got.State, ok)
	}
	if len(second.live) != 0 {
		t.Errorf("a refused relaunch left %d server(s) running", len(second.live))
	}
}
