package opencode

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #798: `permissionMode: "auto"` on the 2.x line. These are what CI can
// hold with no runtime binary: what the driver writes, what it reads back and
// when it refuses. What 2.6.6 does with it is in the gated suites.

// hookedSource2x is a 2.x plugin that registers the hook an auto session needs;
// guardSource2x registers none.
const hookedSource2x = "export default { id: \"guard\", setup: async (ctx) => { await ctx.tool.hook(\"execute.before\", () => {}) } }\n"

func rulesOf(t *testing.T, rules ...[3]string) []json.RawMessage {
	t.Helper()
	var out []json.RawMessage
	for _, r := range rules {
		raw, err := json.Marshal(wire2Rule{Action: r[0], Resource: r[1], Effect: r[2]})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, raw)
	}
	return out
}

// The fold is 2.6.6's: actions matched as it matches them, a universal resource
// replacing what came before and a narrower one adding to it.
func TestAutoGuard_AnActionIsDeniedOnlyWhereNothingAllowsItAgain(t *testing.T) {
	deny := [3]string{"execute", "*", "deny"}
	allow := func(action, resource string) [3]string { return [3]string{action, resource, "allow"} }
	for _, c := range []struct {
		name  string
		rules [][3]string
		want  bool
	}{
		{"a deny alone", [][3]string{deny}, true},
		{"no rule", nil, false},
		{"another action's rules", [][3]string{{"shell", "*", "deny"}}, false},
		{"then a narrow allow", [][3]string{deny, allow("execute", "src/*")}, false},
		{"then a narrow ask", [][3]string{deny, {"execute", "src/*", "ask"}}, false},
		{"then an allow of execute", [][3]string{deny, allow("execute", "*")}, false},
		{"then an allow of `execute *`", [][3]string{deny, allow("execute *", "*")}, false},
		{"then an allow of `exec?te`", [][3]string{deny, allow("exec?te", "*")}, false},
		{"then an allow of everything", [][3]string{deny, allow("*", "*")}, false},
		{"then an allow of `exec`", [][3]string{deny, allow("exec", "*")}, true},
		{"then an allow of `Execute`", [][3]string{deny, allow("Execute", "*")}, true},
		{"allowed, then denied for `**`", [][3]string{deny, allow("*", "*"), {"execute", "**", "deny"}}, true},
		{"allowed, then denied for `* *`", [][3]string{allow("execute", "*"), {"execute", "* *", "deny"}}, true},
		{"allowed, then denied narrowly", [][3]string{allow("execute", "*"), {"execute", "src/*", "deny"}}, false},
		{"the driver's own pattern", [][3]string{{"*", "*", "allow"}, {"automation_*", "*", "deny"}}, false},
	} {
		got, err := wire2ActionDenied(rulesOf(t, c.rules...), "execute", false)
		if err != nil || got != c.want {
			t.Errorf("%s: denied = %v, %v; want %v", c.name, got, err, c.want)
		}
	}
	// A Windows host matches without case, and so does the fold there.
	if got, err := wire2ActionDenied(rulesOf(t, deny, allow("Execute", "*")), "execute", true); err != nil || got {
		t.Errorf("then an allow of `Execute`, ignoring case: denied = %v, %v; want false", got, err)
	}
	if got, err := wire2ActionDenied(rulesOf(t, [3]string{"automation_*", "*", "deny"}), "automation_pause", false); err != nil || !got {
		t.Errorf("automation_* does not deny automation_pause: %v, %v", got, err)
	}
	for _, bad := range []string{`7`, `{"action":"execute","resource":"*"}`, `{"action":"execute","resource":"*","effect":"maybe"}`} {
		if denied, err := wire2ActionDenied([]json.RawMessage{json.RawMessage(bad)}, "execute", false); err == nil || denied {
			t.Errorf("rule %s: denied = %v, err = %v; want an error", bad, denied, err)
		}
	}
}

func TestAutoGuard_TheInlineConfigurationKeepsWhatItHeld(t *testing.T) {
	want := `"permissions":[{"action":"execute","resource":"*","effect":"deny"},` +
		`{"action":"automation_*","resource":"*","effect":"deny"},` +
		`{"action":"opencode_worktree_create","resource":"*","effect":"deny"}],"automations":false}`
	got, err := mergeInlineAutoGuard("")
	if err != nil || got != "{"+want {
		t.Errorf("empty: %q, %v", got, err)
	}
	got, err = mergeInlineAutoGuard("{\"model\": \"a/b\",\n \"automations\": true,\n \"permissions\": [{\"action\":\"execute\",\"resource\":\"*\",\"effect\":\"allow\"}], \"z\": {\"y\":1,\"x\":2}}")
	wantKept := `{"model":"a/b","automations":false,"permissions":[{"action":"execute","resource":"*","effect":"allow"},` +
		`{"action":"execute","resource":"*","effect":"deny"},{"action":"automation_*","resource":"*","effect":"deny"},` +
		`{"action":"opencode_worktree_create","resource":"*","effect":"deny"}],"z":{"y":1,"x":2}}`
	if err != nil || got != wantKept {
		t.Errorf("kept members: %q, %v\nwant %q", got, err, wantKept)
	}
	for _, bad := range []string{`[]`, `// a comment`, `{"permissions":{"bash":"allow"}}`, `{"permissions":"SECRET-VALUE"}`} {
		if _, err := mergeInlineAutoGuard(bad); err == nil || !strings.Contains(err.Error(), "OPENCODE_CONFIG_CONTENT") ||
			strings.Contains(err.Error(), "SECRET-VALUE") {
			t.Errorf("%s: err = %v, want a refusal naming the variable and no value", bad, err)
		}
	}
}

func TestAutoMode2x_ListedExactlyWhereAGuardCanBeAttached(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	without, _ := newWire2StartDriver(t)
	if got := without.Capabilities().CreatePermissionModes; slices.Contains(got, permissionModeAuto) {
		t.Errorf("no plugin configured: %v lists auto", got)
	}
	d, root := newWire2StartDriver(t, withGuard(t, pluginFile(t, "g.mjs", hookedSource2x)))
	if got, want := d.Capabilities().CreatePermissionModes, []string{"default", "auto", "bypass"}; !reflect.DeepEqual(got, want) {
		t.Errorf("a plugin configured: %v, want %v", got, want)
	}
	for _, spec := range []fleet.SessionSpec{
		{PermissionMode: permissionModeAuto},
		{PermissionMode: permissionModeAuto, AgentSpec: &fleet.AgentSpec{Name: "r"}},
	} {
		assertAutoRefused(t, refusedCreate(t, d, spec), "only to a session with a guard")
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
		t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
	}
}

// What an auto session on 2.x is started with: bypass's posture there, the
// denies and the switch in the file and inline, and the driver's entry around
// the guard. A bypass session is written as it was.
func TestAutoMode2x_IsStartedWithoutWhatItsGuardIsNotAskedAbout(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := newWire2StartDriver(t, withGuard(t, pluginFile(t, "g.mjs", hookedSource2x)))
	cwd, write := projectTree(t)
	write("AGENTS.md", "MARK-PROJECT")
	spec := autoSpec()
	spec.Cwd = fleet.AbsolutePath(cwd)
	spec.Env = map[string]string{"OPENCODE_CONFIG_CONTENT": `{"username":"kept"}`,
		"OPENCODE_CONFIG_PROJECT_DISABLE": "0", "OPENCODE_DISABLE_PROJECT_CONFIG": ""}
	auto := mustCreate(t, d, "k-auto", spec)
	bypass := mustCreate(t, d, "k-bypass", fleet.SessionSpec{PermissionMode: fleet.PermissionModeBypass})

	cfg, plain := sessionConfigOf(t, d, auto.ID), sessionConfigOf(t, d, bypass.ID)
	denies := []any{
		map[string]any{"action": "execute", "resource": "*", "effect": "deny"},
		map[string]any{"action": "automation_*", "resource": "*", "effect": "deny"},
		map[string]any{"action": "opencode_worktree_create", "resource": "*", "effect": "deny"},
	}
	if !reflect.DeepEqual(cfg["permissions"], denies) || cfg["automations"] != false {
		t.Errorf("permissions = %v, automations = %v; want %v and false", cfg["permissions"], cfg["automations"], denies)
	}
	// Bypass's block, but for the start's own readiness marker in each.
	block := func(cfg map[string]any) map[string]any {
		perm, _ := cfg["permission"].(map[string]any)
		ext, _ := perm["external_directory"].(map[string]any)
		for pattern := range ext {
			if strings.HasPrefix(pattern, "muster-readiness-") {
				delete(ext, pattern)
			}
		}
		return perm
	}
	if got, want := block(cfg), block(plain); got == nil || !reflect.DeepEqual(got, want) {
		t.Errorf("permission = %v, want bypass's %v", got, want)
	}
	for _, key := range []string{"permissions", "automations"} {
		if v, has := plain[key]; has {
			t.Errorf("a bypass session's configuration has %s = %v", key, v)
		}
	}

	seen := inside(t, d, auto.ID)
	vars := seen.vars()
	var inline struct {
		Username    string   `json:"username"`
		Plugins     []string `json:"plugins"`
		Permissions []any    `json:"permissions"`
		Automations *bool    `json:"automations"`
	}
	if err := json.Unmarshal([]byte(vars["OPENCODE_CONFIG_CONTENT"]), &inline); err != nil {
		t.Fatalf("inline: %v", err)
	}
	if inline.Username != "kept" || len(inline.Plugins) != 1 || !reflect.DeepEqual(inline.Permissions, denies) ||
		inline.Automations == nil || *inline.Automations {
		t.Errorf("inline = %s", vars["OPENCODE_CONFIG_CONTENT"])
	}
	for _, name := range []string{disableProjectConfigEnv, disableProjectConfigFirstEnv} {
		if vars[envKey(name)] != "1" {
			t.Errorf("%s = %q, want 1", name, vars[envKey(name)])
		}
	}
	if contains(seen.Args, pureFlag) {
		t.Errorf("args = %v", seen.Args)
	}
	var given []string
	for _, p := range instructionPathsOf(cfg) {
		given = append(given, readText(t, p))
	}
	if !strings.Contains(strings.Join(given, "\n"), "MARK-PROJECT") {
		t.Errorf("the project's AGENTS.md was not handed over: %q", given)
	}

	guardDir := filepath.Join(mustSeen(t, d, auto.ID).srv.dir, agentSpecDirName, pluginsDirName, "01")
	if got := readText(t, filepath.Join(guardDir, "plugin.mjs")); got != hookedSource2x {
		t.Errorf("the copy holds %q", got)
	}
	if got := readText(t, filepath.Join(guardDir, "index.js")); !strings.Contains(got, `from "./plugin.mjs"`) {
		t.Errorf("the entry = %q", got)
	}
	if st := stateOf(t, d, auto.ID); st.PermissionMode != fleet.PermissionModeAuto {
		t.Errorf("PermissionMode = %q, want auto", st.PermissionMode)
	}
}

// The 1.x file an auto session is given has neither key.
func TestAutoMode2x_The1xFileIsUnchanged(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := newIsolatedDriver(t, withGuard(t, pluginFile(t, "g.js", hookedSource)))
	sess := mustCreate(t, d, "k-auto", autoSpec())
	cfg := sessionConfigOf(t, d, sess.ID)
	for _, key := range []string{"permissions", "automations"} {
		if v, has := cfg[key]; has {
			t.Errorf("%s = %v on 1.x", key, v)
		}
	}
	vars := inside(t, d, sess.ID).vars()
	for _, name := range []string{disableProjectConfigEnv, disableProjectConfigFirstEnv, "OPENCODE_CONFIG_CONTENT"} {
		if v, has := vars[envKey(name)]; has {
			t.Errorf("%s = %q on 1.x", name, v)
		}
	}
}

// Every refusal of the proof leaves nothing behind, says why, and offers no
// other mode. plant names what the stand-in runtime does in the working
// directory.
func TestAutoMode2x_IsRefusedWhereItCannotBeShownSafe(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	long := strings.Repeat("n", 200)
	agents := func(name string) string {
		return `{"agent":{"` + name + `":{"mode":"primary","permission":{"*":"allow"}}}}`
	}
	for _, c := range []struct {
		name, plugin, plant, agents string
		want                        []string
	}{
		{name: "a guard with no hook", plugin: guardSource2x, want: []string{wire2ToolHook}},
		{name: "an operator agent that allows everything", agents: agents("loose"),
			want: []string{`the agent "loose" re-allows "execute"`}},
		{name: "a long agent name is bounded", agents: agents(long),
			want: []string{`the agent "` + long[:wire2AutoRefusalNameMax] + `…" re-allows "execute"`}},
		{name: "automations on", plant: "automations-on", want: []string{"automations"}},
		{name: "no agent listed", plant: "empty", want: []string{"lists no agent"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			source := c.plugin
			if source == "" {
				source = hookedSource2x
			}
			opts := []Option{withGuard(t, pluginFile(t, "g.mjs", source))}
			if c.agents != "" {
				opts = append(opts, WithOperatorAgents(writeAgentsFile(t, c.agents)))
			}
			d, root := newWire2StartDriver(t, opts...)
			cwd := t.TempDir()
			if c.plant != "" {
				if err := os.WriteFile(filepath.Join(cwd, ".fake-auto"), []byte(c.plant), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			spec := autoSpec()
			spec.Cwd = fleet.AbsolutePath(cwd)
			err := refusedCreate(t, d, spec)
			for _, want := range c.want {
				assertAutoRefused(t, err, want)
			}
			var fe *fleet.Error
			if errors.As(err, &fe) && (strings.Contains(fe.Message, cwd) || strings.Contains(fe.Message, long)) {
				t.Errorf("the refusal names too much: %q", fe.Message)
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
				t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
			}
			// An ordinary session on the same machine is not judged this way.
			// (A runtime that lists no agent refuses every start, muster #697.)
			if c.plant != "empty" {
				mustCreate(t, d, "k-ordinary", fleet.SessionSpec{Cwd: spec.Cwd, AgentSpec: guarded()})
			}
		})
	}
}

// A list in which an agent does not yet hold this start's configuration is asked
// again, never judged.
func TestAutoMode2x_AListStillLoadingIsNotJudged(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := newWire2StartDriver(t, withGuard(t, pluginFile(t, "g.mjs", hookedSource2x)))
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, ".fake-auto"), []byte("loading"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := autoSpec()
	spec.Cwd = fleet.AbsolutePath(cwd)
	mustCreate(t, d, "k-loading", spec)
}

// A relaunch proves it again: an auto session comes back as auto, and one whose
// runtime has since gained an agent that allows a denied tool does not.
func TestAutoMode2x_ARelaunchProvesItAgain(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	widenSupportedRuntime(t)
	state := t.TempDir()
	guard := withGuard(t, pluginFile(t, "g.mjs", hookedSource2x))
	first := newStateDriver(t, state, guard)
	sess := mustCreate(t, first, "k-auto", autoSpec())
	if err := first.Shutdown(); err != nil {
		t.Fatal(err)
	}

	second := newStateDriver(t, state, guard)
	got, ok := listed(t, second)[sess.ID]
	if !ok || got.State.Status == fleet.StatusUnknown || got.State.PermissionMode != fleet.PermissionModeAuto {
		t.Fatalf("after a restart = %+v (listed %v), want the session back in auto", got.State, ok)
	}
	if v := inside(t, second, sess.ID).vars(); !strings.Contains(v["OPENCODE_CONFIG_CONTENT"], `"automations":false`) {
		t.Errorf("relaunched with inline %s", v["OPENCODE_CONFIG_CONTENT"])
	}
	if err := second.Shutdown(); err != nil {
		t.Fatal(err)
	}

	third := newStateDriver(t, state, guard,
		WithOperatorAgents(writeAgentsFile(t, `{"agent":{"loose":{"mode":"primary","permission":{"*":"allow"}}}}`)))
	t.Cleanup(func() { _ = third.Shutdown() })
	got, ok = listed(t, third)[sess.ID]
	if !ok || got.State.Status != fleet.StatusUnknown || !strings.Contains(got.State.Evidence, `"loose" re-allows "execute"`) {
		t.Fatalf("with a loose agent = %+v (listed %v), want unknown naming it", got.State, ok)
	}
	if len(third.live) != 0 {
		t.Errorf("a refused relaunch left %d server(s) running", len(third.live))
	}
}
