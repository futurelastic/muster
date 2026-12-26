package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #631: the operator's plugin files, and the one way a session gets one.

const guardSource = "export default async () => ({})\n"

// pluginFile writes a plugin file in a directory no session works in.
func pluginFile(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustParsePlugins(t *testing.T, byName map[string]string) OperatorPlugins {
	t.Helper()
	raw, err := json.Marshal(byName)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParseOperatorPlugins(raw)
	if err != nil {
		t.Fatalf("ParseOperatorPlugins(%s): %v", raw, err)
	}
	return p
}

func withGuard(t *testing.T, path string) Option {
	t.Helper()
	return WithOperatorPlugins(mustParsePlugins(t, map[string]string{"guard": path}))
}

func guarded() *fleet.AgentSpec { return &fleet.AgentSpec{Name: "r", Plugins: []string{"guard"}} }

func refusedCreate(t *testing.T, d *Driver, spec fleet.SessionSpec) error {
	t.Helper()
	if spec.Cwd == "" {
		spec.Cwd = fleet.AbsolutePath(t.TempDir())
	}
	_, err := d.Create(context.Background(), testReq, "k-refused", spec)
	if err == nil {
		t.Fatal("the create was accepted")
	}
	return err
}

func pluginDirsOf2x(cfg map[string]any) []string {
	list, _ := cfg["plugins"].([]any)
	var out []string
	for _, v := range list {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

func pluginListOf(cfg map[string]any) []string {
	list, _ := cfg["plugin"].([]any)
	var out []string
	for _, v := range list {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

func TestParseOperatorPlugins(t *testing.T) {
	for _, none := range []string{"", "null", "{}"} {
		p, err := ParseOperatorPlugins(json.RawMessage(none))
		if err != nil || p.Len() != 0 {
			t.Errorf("ParseOperatorPlugins(%q) = %d, %v, want none", none, p.Len(), err)
		}
	}
	abs := jsonString(filepath.Join(t.TempDir(), "guard.ts"))
	if p, err := ParseOperatorPlugins(json.RawMessage(`{"guard":` + abs + `}`)); err != nil || p.Len() != 1 {
		t.Errorf("a .ts file: %d, %v", p.Len(), err)
	}
	for _, c := range []struct{ raw, want string }{
		{`[]`, "must be an object"},
		{`{"a":` + abs + `,"a":` + abs + `}`, "appears twice"},
		{`{"a b":` + abs + `}`, "is not 1 to 64"},
		{`{"a":1}`, "must be a string"},
		{`{"a":"guard.js"}`, "must be an absolute path"},
		{`{"a":` + jsonString(filepath.Join(t.TempDir(), "guard.json")) + `}`, ".js, .mjs or .ts"},
	} {
		if _, err := ParseOperatorPlugins(json.RawMessage(c.raw)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("ParseOperatorPlugins(%s) = %v, want %q", c.raw, err, c.want)
		}
	}
}

func TestOperatorPlugins_TheSessionGetsACopyAndALoader(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	source := pluginFile(t, "guard.mjs", guardSource)
	d, _ := newIsolatedDriver(t, withGuard(t, source))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{AgentSpec: guarded()})
	dir := mustSeen(t, d, sess.ID).srv.dir
	code := filepath.Join(dir, agentSpecDirName, pluginsDirName)

	got := pluginListOf(sessionConfigOf(t, d, sess.ID))
	if want := []string{fileURL(filepath.Join(code, "01.js"))}; !reflect.DeepEqual(got, want) {
		t.Fatalf("plugin = %v, want the loader alone, %v", got, want)
	}
	if body := readText(t, filepath.Join(code, "01-plugin.mjs")); body != guardSource {
		t.Errorf("the copy holds %q", body)
	}
	loader := readText(t, filepath.Join(code, "01.js"))
	if !strings.Contains(loader, fileURL(filepath.Join(code, "01-plugin.mjs"))) || strings.Contains(loader, source) {
		t.Errorf("the loader must import the copy and never name the operator's path:\n%s", loader)
	}
	if strings.Count(loader, "\nexport ") != 1 {
		t.Errorf("the runtime calls every function a module exports; the loader must export one:\n%s", loader)
	}
	if runtimeMode, err := os.Stat(filepath.Join(code, "01-plugin.mjs")); err != nil || runtimeMode.Mode().Perm()&0o077 != 0 {
		t.Errorf("the copy is not owner-only: %v %v", runtimeMode.Mode(), err)
	}
	// The name is stored, so a build that predates the parts finds no definition.
	stored, err := loadAgentSpecDefinition(dir)
	if err != nil || !reflect.DeepEqual(stored.Plugins, []string{"guard"}) {
		t.Errorf("stored definition = %+v, %v", stored, err)
	}

	// A session whose definition names none is given none.
	plain := mustCreate(t, d, "k2", fleet.SessionSpec{AgentSpec: &fleet.AgentSpec{Name: "p", Prompt: "x"}})
	if _, has := sessionConfigOf(t, d, plain.ID)["plugin"]; has {
		t.Error("a session that named no plugin was given one")
	}
}

func TestOperatorPlugins_Refusals(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	symlink := func(t *testing.T, target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	write := func(t *testing.T, path, body string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, c := range []struct {
		name string
		// make returns the configured path and the create.
		make func(t *testing.T) (string, fleet.SessionSpec)
		want string
	}{
		{"a pre-approved session", func(t *testing.T) (string, fleet.SessionSpec) {
			return pluginFile(t, "g.js", guardSource), fleet.SessionSpec{PermissionMode: fleet.PermissionModeBypass}
		}, "--pure"},
		{"a missing file", func(t *testing.T) (string, fleet.SessionSpec) {
			return filepath.Join(t.TempDir(), "g.js"), fleet.SessionSpec{}
		}, "missing or cannot be read"},
		{"a directory", func(t *testing.T) (string, fleet.SessionSpec) {
			p := filepath.Join(t.TempDir(), "g.js")
			if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
			return p, fleet.SessionSpec{}
		}, "not a regular file"},
		{"a file over the bound", func(t *testing.T) (string, fleet.SessionSpec) {
			return pluginFile(t, "g.js", strings.Repeat("/", operatorPluginMaxBytes+1)), fleet.SessionSpec{}
		}, "larger than"},
		{"a file in the working directory", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			return write(t, filepath.Join(cwd, "g.js"), guardSource), fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a link in the working directory to a file outside it", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			link := filepath.Join(cwd, "g.js")
			symlink(t, pluginFile(t, "g.js", guardSource), link)
			return link, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a link outside to a file in the working directory", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			link := filepath.Join(t.TempDir(), "g.js")
			symlink(t, write(t, filepath.Join(cwd, "g.js"), guardSource), link)
			return link, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a chain that passes through the working directory", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			middle := filepath.Join(cwd, "middle.js")
			symlink(t, pluginFile(t, "g.js", guardSource), middle)
			outer := filepath.Join(t.TempDir(), "g.js")
			symlink(t, middle, outer)
			return outer, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a directory link that lives in the working directory", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			kept := filepath.Dir(pluginFile(t, "g.js", guardSource))
			symlink(t, kept, filepath.Join(cwd, "plugins"))
			outer := filepath.Join(t.TempDir(), "p")
			symlink(t, filepath.Join(cwd, "plugins"), outer)
			return filepath.Join(outer, "g.js"), fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a working directory named through a link", func(t *testing.T) (string, fleet.SessionSpec) {
			real := t.TempDir()
			cwd := filepath.Join(t.TempDir(), "cwd")
			symlink(t, real, cwd)
			return write(t, filepath.Join(real, "g.js"), guardSource), fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a file in a writable knowledge home", func(t *testing.T) (string, fleet.SessionSpec) {
			home := t.TempDir()
			index := write(t, filepath.Join(home, "MEMORY.md"), "x")
			def := guarded()
			def.Knowledge = &fleet.AgentKnowledge{Index: fleet.AbsolutePath(index), Home: fleet.AbsolutePath(home), Write: true}
			return write(t, filepath.Join(home, "g.js"), guardSource), fleet.SessionSpec{AgentSpec: def}
		}, "can replace its file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, spec := c.make(t)
			d, root := newIsolatedDriver(t, withGuard(t, path))
			if spec.AgentSpec == nil {
				spec.AgentSpec = guarded()
			}
			err := refusedCreate(t, d, spec)
			if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), `"guard"`) {
				t.Fatalf("err = %v, want unsupported naming the plugin and saying %q", err, c.want)
			}
			if strings.Contains(err.Error(), filepath.Dir(path)) {
				t.Errorf("the refusal names a path: %v", err)
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
				t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
			}
		})
	}
}

// A read-only knowledge home is not somewhere the session can write.
func TestOperatorPlugins_AReadOnlyKnowledgeHomeIsNotRefused(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	home := t.TempDir()
	index, source := filepath.Join(home, "MEMORY.md"), filepath.Join(home, "g.js")
	for p, body := range map[string]string{index: "x", source: guardSource} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d, _ := newIsolatedDriver(t, withGuard(t, source))
	def := guarded()
	def.Knowledge = &fleet.AgentKnowledge{Index: fleet.AbsolutePath(index), Home: fleet.AbsolutePath(home)}
	mustCreate(t, d, "k1", fleet.SessionSpec{AgentSpec: def})
}

func TestOperatorPlugins_TheSandboxHalfOfTheJudgement(t *testing.T) {
	d := bareDriver(OperatorToolServers{})
	kept := filepath.Dir(pluginFile(t, "g.js", guardSource))
	plugins := []startPlugin{{name: "guard", through: pathsThrough(filepath.Join(kept, "g.js"))}}
	if err := d.checkPluginsSandbox(plugins, &sandboxPlan{network: fleet.SandboxNetworkOpen, write: []string{t.TempDir()}}, wire1); err != nil {
		t.Errorf("a plugin outside every writable path was refused: %v", err)
	}
	// A 2.x plugin fetches nothing, so loopback-only is not a reason to refuse it
	// (ADR 575, row 5).
	if err := d.checkPluginsSandbox(plugins, &sandboxPlan{network: fleet.SandboxNetworkClosed}, wire2); err != nil {
		t.Errorf("a 2.x plugin under a loopback-only sandbox was refused: %v", err)
	}
	for _, c := range []struct {
		plan *sandboxPlan
		want string
	}{
		{&sandboxPlan{network: fleet.SandboxNetworkClosed}, "loopback only"},
		{&sandboxPlan{network: fleet.SandboxNetworkOpen, write: []string{kept}}, "replace the file"},
		{&sandboxPlan{network: fleet.SandboxNetworkOpen, write: []string{filepath.Dir(kept)}}, "replace the file"},
	} {
		err := d.checkPluginsSandbox(plugins, c.plan, wire1)
		if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), c.want) {
			t.Errorf("plan %+v: err = %v, want %q", c.plan, err, c.want)
		}
	}
	// A file the session could replace is refused on 2.x too.
	if err := d.checkPluginsSandbox(plugins, &sandboxPlan{network: fleet.SandboxNetworkOpen, write: []string{kept}}, wire2); kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "replace the file") {
		t.Errorf("a replaceable 2.x plugin: err = %v", err)
	}
}

func TestOperatorPlugins_A2xRuntimeWritesItsOwnLayout(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	widenSupportedRuntime(t)
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	d, _ := newIsolatedDriver(t)
	if d.runtimeWireFor(context.Background()) != wire2 {
		t.Fatal("the seeded 2.6.6 verdict did not put the driver on the 2.x line")
	}
	parts := d.Capabilities().AgentSpecParts
	if parts == nil || !parts.Plugins || !parts.Commands || !parts.McpServers {
		t.Errorf("agentSpecParts on 2.x = %+v, want commands, mcpServers and plugins", parts)
	}

	const source = "export default { id: \"guard\", setup: async () => {} }\n"
	dir := t.TempDir()
	for _, sub := range sessionSubdirs() {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	listing, check, err := writePlugins(dir, dir, []startPlugin{{name: "guard", ext: ".js", data: []byte(source)}}, wire2)
	if err != nil {
		t.Fatalf("writePlugins: %v", err)
	}
	if len(listing) != 1 || check == nil || !reflect.DeepEqual(check.dirs, listing) || !reflect.DeepEqual(check.names, []string{"guard"}) {
		t.Fatalf("writePlugins = %v, %+v, want one directory and the name", listing, check)
	}
	if body := readText(t, filepath.Join(listing[0], "index.js")); body != source {
		t.Errorf("the copy holds %q", body)
	}
	// A listed single file is ignored on 2.x, so there is no 1.x loader and no
	// receipt: the runtime's own list is what is read instead.
	code := filepath.Join(dir, agentSpecDirName, pluginsDirName)
	if fileExists(filepath.Join(code, "01.js")) || fileExists(filepath.Join(code, "01-plugin.js")) {
		t.Error("a 2.x start wrote a 1.x loader or a suffixed copy")
	}
	if fileExists(filepath.Join(dir, agentSpecDirName, pluginsReceipts)) {
		t.Error("a 2.x start wrote a receipt directory")
	}
}

// assertNoWayAroundThePlugin is that a refusal tells no client to start the
// session without its plugin: no reason to fall back on, no advice to leave
// something out.
func assertNoWayAroundThePlugin(t *testing.T, err error) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Reason != "" || strings.Contains(fe.Message, "instead") ||
		strings.Contains(fe.Message, "send the definition") {
		t.Errorf("err = %v, want no reason and no way around the plugin", err)
	}
}

func TestOperatorPlugins_ASharedDriverRefusesAPluginWithNoWayAround(t *testing.T) {
	d := bareDriver(OperatorToolServers{})
	d.shared = &server{}
	err := d.checkAgentSpec(fleet.SessionSpec{AgentSpec: guarded()})
	if kindOfErr(err) != fleet.ErrorUnsupported {
		t.Fatalf("err = %v, want unsupported", err)
	}
	assertNoWayAroundThePlugin(t, err)
	var fe *fleet.Error
	if err := d.checkAgentSpec(fleet.SessionSpec{AgentSpec: &fleet.AgentSpec{Name: "r"}}); !errors.As(err, &fe) || fe.Reason != fleet.ReasonAgentSpecUnsupported {
		t.Errorf("a definition with no plugin lost its reason: %v", err)
	}
}

func TestOperatorPlugins_AMissingOrStaleReceiptRefusesAndStopsTheServer(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	source := pluginFile(t, "g.js", guardSource)
	for _, mode := range []string{"silent", "stale"} {
		t.Run(mode, func(t *testing.T) {
			d, root := newIsolatedDriver(t, withGuard(t, source))
			cwd := t.TempDir()
			if err := os.WriteFile(filepath.Join(string(cwd), ".fake-plugins"), []byte(mode), 0o600); err != nil {
				t.Fatal(err)
			}
			err := refusedCreate(t, d, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), AgentSpec: guarded()})
			if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "did not load") || !strings.Contains(err.Error(), "exactly one function") {
				t.Fatalf("err = %v, want unsupported naming the contract", err)
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
				t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
			}
		})
	}
}

// A relaunch holds only the name and the access, so the plugin is judged from the
// stored definition: the operator's setting, the runtime and the file as they are
// then, and a receipt of its own.
func TestOperatorPlugins_ARelaunchJudgesTheStoredName(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	widenSupportedRuntime(t)
	state, cwd := t.TempDir(), t.TempDir()
	source := pluginFile(t, "g.js", guardSource)
	first := newStateDriver(t, state, withGuard(t, source))
	sess := mustCreate(t, first, "k1", fleet.SessionSpec{Prompt: "go", Cwd: fleet.AbsolutePath(cwd), AgentSpec: guarded()})
	dir := mustSeen(t, first, sess.ID).srv.dir
	if err := first.Shutdown(); err != nil {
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
		if !fileExists(filepath.Join(dir, agentSpecDirName, agentSpecPartsFile)) {
			t.Errorf("%s: a refused relaunch did not keep the session's directory", label)
		}
		if err := d.Shutdown(); err != nil {
			t.Fatal(err)
		}
	}
	refused("the plugin removed from the setting", "has not configured")
	if err := os.WriteFile(filepath.Join(string(cwd), ".fake-plugins"), []byte("silent"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The first start's receipt is gone with its directory: this start has to earn one.
	refused("the plugin no longer loading", "did not load", withGuard(t, source))
	if err := os.Remove(filepath.Join(string(cwd), ".fake-plugins")); err != nil {
		t.Fatal(err)
	}

	// Repaired, it comes back, with the file as it is now.
	const changed = "export default async () => ({ changed: true })\n"
	if err := os.WriteFile(source, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	d := newStateDriver(t, state, withGuard(t, source))
	t.Cleanup(func() { _ = d.Shutdown() })
	if got, ok := listed(t, d)[sess.ID]; !ok || got.State.Status != fleet.StatusIdle {
		t.Fatalf("state = %+v (listed %v), want the session running again", got.State, ok)
	}
	if body := readText(t, filepath.Join(dir, agentSpecDirName, pluginsDirName, "01-plugin.js")); body != changed {
		t.Errorf("the relaunch kept an old copy: %q", body)
	}
}

// TestMergeInlinePluginDirs pins the inline listing: it is how a project's
// removal of the operator's plugin by id is undone, and the value must stay one
// line because a session environment value cannot hold a newline (muster #781).
func TestMergeInlinePluginDirs(t *testing.T) {
	name := envKey(openCodeConfigContentEnv)
	list := func(t *testing.T, raw string) []string {
		t.Helper()
		var cfg struct {
			Plugins []string `json:"plugins"`
		}
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatalf("the merged value %q is not readable: %v", raw, err)
		}
		return cfg.Plugins
	}

	got, err := mergeInlinePluginDirs("", []string{"/a", "/b"})
	if err != nil {
		t.Fatalf("unset: %v", err)
	}
	if want := []string{"/a", "/b"}; !reflect.DeepEqual(list(t, got), want) {
		t.Errorf("unset merged to %q, want %v", got, want)
	}

	// Every other member survives, in its order, and the existing list is kept
	// ahead of ours (the inline configuration is applied last).
	in := `{"model":"p/m","plugins":["/old"],"small":1}`
	got, err = mergeInlinePluginDirs(in, []string{"/a"})
	if err != nil {
		t.Fatalf("an existing list: %v", err)
	}
	if !strings.Contains(got, `"model":"p/m"`) || !strings.Contains(got, `"small":1`) {
		t.Errorf("a member was lost: %s", got)
	}
	if want := []string{"/old", "/a"}; !reflect.DeepEqual(list(t, got), want) {
		t.Errorf("an existing list merged to %v, want %v", list(t, got), want)
	}
	if strings.Contains(got, "\n") {
		t.Errorf("the merged value holds a newline: %q", got)
	}
	if err := sessionenv.CheckEnv(map[string]string{openCodeConfigContentEnv: got}); err != nil {
		t.Errorf("the merged value does not pass the session environment's check: %v", err)
	}

	// A project's own removal entry is a member like any other: kept, ahead of
	// ours, so the listing we append still names the directories we wrote.
	got, err = mergeInlinePluginDirs(`{"plugins":["-guard"]}`, []string{"/a"})
	if err != nil {
		t.Fatalf("an existing -guard: %v", err)
	}
	if want := []string{"-guard", "/a"}; !reflect.DeepEqual(list(t, got), want) {
		t.Errorf("an existing -guard merged to %v, want %v", list(t, got), want)
	}

	for _, c := range []struct{ name, in, want string }{
		{"not an object", `[]`, "one JSON object"},
		{"plugins not a list", `{"plugins":"/a"}`, "list of strings"},
		{"plugins holding a non-string", `{"plugins":[1]}`, "list of strings"},
		{"unreadable", `{"plugins":`, "one JSON object"},
	} {
		if _, err := mergeInlinePluginDirs(c.in, []string{"/a"}); err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v, want %q naming %s", c.name, err, c.want, name)
		}
	}
}

func TestWire2PluginState_MatchesSourcePathNeverID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "01")
	mk := func(id, typ, path, status string) wire2RuntimePlugin {
		var p wire2RuntimePlugin
		p.ID, p.Source.Type, p.Source.Path, p.State.Status = id, typ, path, status
		return p
	}
	list := []wire2RuntimePlugin{
		mk("builtin-x", "builtin", "", "active"),
		mk("", "file", "", "active"),
		// A project's plugin can take the operator's id; it must not count.
		mk("guard", "file", filepath.Join(t.TempDir(), "01"), "active"),
	}
	if active, failed := wire2PluginState(list, dir); active || failed {
		t.Errorf("an entry with another path counted: active=%v failed=%v", active, failed)
	}
	list = append(list, mk("renamed", "file", filepath.Join(dir, "."), "active"))
	if active, failed := wire2PluginState(list, dir); !active || failed {
		t.Errorf("the entry by path was not found: active=%v failed=%v", active, failed)
	}
	list = append(list, mk("renamed", "file", dir, "failed"))
	if active, failed := wire2PluginState(list, dir); !active || !failed {
		t.Errorf("an active and a failed entry: active=%v failed=%v", active, failed)
	}
}

// TestCheckPlugins2_HoldsUntilEveryNamedPluginIsActive is the hold itself: an
// unlisted name is polled, a failed one refuses at once, and the match is by the
// source path the runtime lists.
func TestCheckPlugins2_HoldsUntilEveryNamedPluginIsActive(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	pluginDir := filepath.Join(dir, "01")
	var asked int
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path != "/api/plugin" {
			t.Errorf("the 2.x server was asked %q, want /api/plugin", path)
		}
		asked++
		if asked == 1 {
			// The runtime has seen the file but not finished setting it up.
			w.Write([]byte(`{"data":[{"id":"someone","source":{"type":"file","path":` + jsonString(other) + `},"state":{"status":"active"}}]}`))
			return
		}
		w.Write([]byte(`{"data":[{"id":"someone-else","source":{"type":"file","path":` + jsonString(other) + `},"state":{"status":"active"}},` +
			`{"id":"guard","source":{"type":"file","path":` + jsonString(pluginDir) + `},"state":{"status":"active"}}]}`))
	}}
	d, srv := newWire2Driver(t, s)
	c := &pluginCheck{cwd: dir, names: []string{"guard"}, dirs: []string{pluginDir}}
	if err := d.checkPlugins2(context.Background(), srv, c); err != nil {
		t.Fatalf("checkPlugins2: %v", err)
	}
	if asked < 2 {
		t.Errorf("the wait returned after %d ask(s), want it to poll past the unlisted name", asked)
	}
	if want := "location[directory]=" + url.QueryEscape(string(wire2Workdir(wire2, fleet.AbsolutePath(dir)))); s.lastQuery != want {
		t.Errorf("the directory reached the server as %q, want %q", s.lastQuery, want)
	}
}

func TestCheckPlugins2_RefusesAFailedPluginAtOnce(t *testing.T) {
	dir := t.TempDir()
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[{"id":"guard","source":{"type":"file","path":` + jsonString(dir) + `},"state":{"status":"failed","error":"boom"}}]}`))
	}}
	d, srv := newWire2Driver(t, s)
	c := &pluginCheck{cwd: dir, names: []string{"guard"}, dirs: []string{dir}}
	err := d.checkPlugins2(context.Background(), srv, c)
	if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "1.x plugin has to be rewritten") || !strings.Contains(err.Error(), `"guard"`) {
		t.Fatalf("err = %v, want unsupported saying the plugin failed and how to rewrite it", err)
	}
	assertNoWayAroundThePlugin(t, err)
	if strings.Contains(err.Error(), dir) {
		t.Errorf("the refusal names a path: %v", err)
	}
}

// TestCheckPlugins2_RefusesAnEntryUnderOurIDAtAnotherPath is the impostor: a
// project's plugin that takes the operator's id is listed active under it, while
// the operator's directory is not listed at all. Matching by id would accept it
// (ADR 575, row 2).
func TestCheckPlugins2_RefusesAnEntryUnderOurIDAtAnotherPath(t *testing.T) {
	old := readyTimeout
	readyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { readyTimeout = old })
	dir, impostor := t.TempDir(), t.TempDir()
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[{"id":"guard","source":{"type":"file","path":` + jsonString(impostor) + `},"state":{"status":"active"}}]}`))
	}}
	d, srv := newWire2Driver(t, s)
	c := &pluginCheck{cwd: dir, names: []string{"guard"}, dirs: []string{filepath.Join(dir, "01")}}
	err := d.checkPlugins2(context.Background(), srv, c)
	if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), `"guard"`) {
		t.Fatalf("err = %v, want unsupported saying the plugin is not the one listed", err)
	}
	assertNoWayAroundThePlugin(t, err)
	if strings.Contains(err.Error(), impostor) || strings.Contains(err.Error(), dir) {
		t.Errorf("the refusal names a path: %v", err)
	}
}

func TestCheckPlugins2_RefusesWhenTheSetupNeverEnds(t *testing.T) {
	old := readyTimeout
	readyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { readyTimeout = old })
	dir := t.TempDir()
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[]}`))
	}}
	d, srv := newWire2Driver(t, s)
	c := &pluginCheck{cwd: dir, names: []string{"guard"}, dirs: []string{dir}}
	err := d.checkPlugins2(context.Background(), srv, c)
	if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "not listed active") || !strings.Contains(err.Error(), `"guard"`) {
		t.Fatalf("err = %v, want unsupported saying the plugin is not listed active", err)
	}
}

func TestCheckPlugins2_StopsWhenTheCallerCancels(t *testing.T) {
	dir := t.TempDir()
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[]}`))
	}}
	d, srv := newWire2Driver(t, s)
	c := &pluginCheck{cwd: dir, names: []string{"guard"}, dirs: []string{dir}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.checkPlugins2(ctx, srv, c); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the caller's cancellation passed through", err)
	}
}

// TestPluginLoaderSaysWhetherTheGuardHookIsThere is the text half of the 1.x
// receipt: the loader decides guard/no-guard from the hook the plugin returned,
// and an auto session's judgement rests on that word (muster #656, #781).
func TestPluginLoaderSaysWhetherTheGuardHookIsThere(t *testing.T) {
	loader := pluginLoader("file:///tmp/p.mjs", "/tmp/receipt", "nonce")
	if !strings.Contains(loader, `typeof hooks["`+guardHook+`"] === "function"`) {
		t.Errorf("the loader does not decide the guard from %q:\n%s", guardHook, loader)
	}
	if !strings.Contains(loader, `(guard ? " guard" : " no-guard")`) {
		t.Errorf("the loader does not write the guard word:\n%s", loader)
	}
	if strings.Count(loader, "\nexport ") != 1 {
		t.Errorf("the loader must export one function:\n%s", loader)
	}
}

func TestWritePlugins2x_RefusesADirectoryThatHoldsAWildcard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a wildcard cannot be part of a Windows file name")
	}
	dir := filepath.Join(t.TempDir(), "a*b")
	for _, sub := range sessionSubdirs() {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := writePlugins(dir, dir, []startPlugin{{name: "guard", ext: ".js", data: []byte("x")}}, wire2)
	if err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("err = %v, want a refusal naming the wildcard", err)
	}
}

// A 2.x plugin is a module, not a factory (ADR 575): the copy written for a
// guarded 2.x session is a default export with an id and a setup function.
const guardSource2x = "export default { id: \"guard\", setup: async () => ({}) }\n"

// newWire2StartDriver is a real child-process driver on the 2.x line, with the
// runtime gate widened so the stand-in's 2.6.6 answer is judged supported.
func newWire2StartDriver(t *testing.T, extra ...Option) (*Driver, string) {
	t.Helper()
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	widenSupportedRuntime(t)
	d, root := newIsolatedDriver(t, extra...)
	if d.runtimeWireFor(context.Background()) != wire2 {
		t.Fatal("the driver did not judge the stand-in as a 2.x runtime")
	}
	return d, root
}

// The whole start on 2.x: the copy's directory goes into the session's own
// configuration, the runtime's list is the receipt, and the session comes back
// only once every named plugin is active there.
func TestCheckPlugins2_AFullStartWaitsForTheRuntimesOwnList(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	source := pluginFile(t, "guard.mjs", guardSource2x)
	d, _ := newWire2StartDriver(t, withGuard(t, source))
	sess := mustCreate(t, d, "k2", fleet.SessionSpec{AgentSpec: guarded()})
	srv := mustSeen(t, d, sess.ID).srv
	if srv.wire != wire2 {
		t.Fatalf("the server is on wire %v; want wire2", srv.wire)
	}
	cfg := sessionConfigOf(t, d, sess.ID)
	dirs := pluginDirsOf2x(cfg)
	code := filepath.Join(srv.dir, agentSpecDirName, pluginsDirName)
	if want := []string{filepath.Join(code, "01")}; !reflect.DeepEqual(dirs, want) {
		t.Fatalf("plugins = %v; want the directory our copy is in, %v", dirs, want)
	}
	if body := readText(t, filepath.Join(code, "01", "index.mjs")); body != guardSource2x {
		t.Errorf("the copy holds %q", body)
	}
}

// Never listed is not active: the start is refused with the plugin refusal (not
// a timeout), it names the plugin and no path, and it leaves no directory and no
// server behind.
func TestCheckPlugins2_AFullStartThatIsNeverListedLeavesNothing(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	old := readyTimeout
	readyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { readyTimeout = old })
	source := pluginFile(t, "guard.mjs", guardSource2x)
	d, root := newWire2StartDriver(t, withGuard(t, source), WithDeadline(2000))
	cwd := fleet.AbsolutePath(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(cwd), ".fake-plugins"), []byte("never"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := refusedCreate(t, d, fleet.SessionSpec{Cwd: cwd, AgentSpec: guarded()})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("err = %v (%T); want an unsupported plugin refusal", err, err)
	}
	if !strings.Contains(err.Error(), `"guard"`) || strings.Contains(err.Error(), "guard.mjs") {
		t.Errorf("the refusal = %q; want it to name the plugin and no path", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
		t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
	}
}

// A relaunch judges the plugins again: the receipt is the runtime's list, so a
// copy that no longer loads keeps the session unknown and says why.
func TestCheckPlugins2_ARelaunchJudgesThePluginsAgain(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	old := readyTimeout
	readyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { readyTimeout = old })
	source := pluginFile(t, "guard.mjs", guardSource2x)
	state := t.TempDir()
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	widenSupportedRuntime(t)
	d1 := newStateDriver(t, state, withGuard(t, source), WithDeadline(2000))
	cwd := fleet.AbsolutePath(t.TempDir())
	sess := mustCreate(t, d1, "k3", fleet.SessionSpec{Cwd: cwd, AgentSpec: guarded()})
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(string(cwd), ".fake-plugins"), []byte("never"), 0o600); err != nil {
		t.Fatal(err)
	}
	d2 := newStateDriver(t, state, withGuard(t, source), WithDeadline(2000))
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok || got.State.Status != fleet.StatusUnknown {
		t.Fatalf("the session after the restart = %+v (listed: %v); want unknown", got.State, ok)
	}
	if !strings.Contains(got.State.Evidence, `"guard"`) {
		t.Errorf("evidence = %q; want it to name the plugin that did not load", got.State.Evidence)
	}
}

// Revive hands the caller's environment to the same start a create uses, so a
// plugin that does not load refuses it the same way and leaves the session
// unknown and still revivable.
func TestCheckPlugins2_AReviveJudgesThePluginsAgain(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	old := readyTimeout
	readyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { readyTimeout = old })
	source := pluginFile(t, "guard.mjs", guardSource2x)
	state := t.TempDir()
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	widenSupportedRuntime(t)
	env := map[string]string{"MODEL_KEY": "v"}
	d1 := newStateDriver(t, state, withGuard(t, source), WithDeadline(2000))
	sess := mustCreate(t, d1, "k4", fleet.SessionSpec{Env: env, AgentSpec: guarded()})
	cwd := sess.Cwd
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(string(cwd), ".fake-plugins"), []byte("never"), 0o600); err != nil {
		t.Fatal(err)
	}
	d2 := newStateDriver(t, state, withGuard(t, source), WithDeadline(2000))
	t.Cleanup(func() { _ = d2.Shutdown() })
	_, err := reviveWith(d2, sess, env)
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("revive = %v (%T); want an unsupported plugin refusal", err, err)
	}
	k, _ := d2.wasSeen(sess.ID)
	if k.srv != nil || k.unknown == "" {
		t.Errorf("the session after the refused revive = %+v; want unchanged: unknown and no server", k)
	}
}

// The hold is a wait, not a one-shot check: a copy the runtime lists a couple of
// polls after the session starts is accepted.
func TestCheckPlugins2_AFullStartAcceptsAPluginListedActiveLate(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	old := readyTimeout
	readyTimeout = time.Second
	t.Cleanup(func() { readyTimeout = old })
	source := pluginFile(t, "guard.mjs", guardSource2x)
	d, _ := newWire2StartDriver(t, withGuard(t, source), WithDeadline(2000))
	cwd := fleet.AbsolutePath(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(cwd), ".fake-plugins"), []byte("slow"), 0o600); err != nil {
		t.Fatal(err)
	}
	sess := mustCreate(t, d, "k-slow", fleet.SessionSpec{Cwd: cwd, AgentSpec: guarded()})
	if st := mustSeen(t, d, sess.ID); st.srv.wire != wire2 {
		t.Fatalf("the server is on wire %v; want wire2", st.srv.wire)
	}
}

// A plugin that is active but whose configuration never reports the marker is
// not a plugin that blocked the start: the answer is the configuration step's
// timeout, and nothing is left behind.
func TestCheckPlugins2_AnActivePluginWithNoMarkerAnswersWithTheConfigTimeout(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	old := readyTimeout
	readyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { readyTimeout = old })
	source := pluginFile(t, "guard.mjs", guardSource2x)
	d, root := newWire2StartDriver(t, withGuard(t, source), WithDeadline(1500))
	cwd := fleet.AbsolutePath(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(cwd), ".fake-plugins"), []byte("no-marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := refusedCreate(t, d, fleet.SessionSpec{Cwd: cwd, AgentSpec: guarded()})
	var st *driver.StepTimeout
	if !errors.As(err, &st) || st.Step != stepConfig {
		t.Fatalf("err = %v (%T); want a %s timeout", err, err, stepConfig)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
		t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
	}
}
