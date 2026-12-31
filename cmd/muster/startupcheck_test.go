package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/drivers/tmux"
)

// muster #374: the start-up checks that need only the file and the environment are
// one function, called by main.go, by `muster doctor` (config.load) and by a
// reload's restart-only refusal. Before it, closedRetentionDays: -1 passed
// config.load and "the file passes start-up validation", and the restart stopped.

// startupDoc is a loadable config plus the given extra top-level settings.
func startupDoc(extra map[string]any) map[string]any {
	doc := rlDoc(rlPrincipal("op", "tok-op", "read"))
	for k, v := range extra {
		doc[k] = v
	}
	return doc
}

func loadStartupDoc(t *testing.T, doc map[string]any) *fileConfig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fleet.json")
	putCfg(t, path, doc)
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("the test's own config does not load: %v", err)
	}
	return cfg
}

func TestValidateConfigExtras_StartupSettings(t *testing.T) {
	if hostOS() == "windows" {
		t.Skip("the runtime set differs on Windows (ADR 303); the cases below name tmux")
	}
	tmux_ := map[string]string{"FLEET_RUNTIME": "tmux"}
	cases := []struct {
		name  string
		extra map[string]any
		env   map[string]string
		want  string // "" = the file starts
	}{
		{"nothing set", nil, tmux_, ""},

		{"closedRetentionDays below zero", map[string]any{"closedRetentionDays": -1}, tmux_,
			"closedRetentionDays must be positive, got -1"},
		{"closedRetentionDays positive", map[string]any{"closedRetentionDays": 30}, tmux_, ""},
		{"inputAuditRetentionDays below zero", map[string]any{"inputAuditRetentionDays": -7}, tmux_,
			"inputAuditRetentionDays must be positive, got -7"},
		{"inputAuditRetentionDays positive", map[string]any{"inputAuditRetentionDays": 90}, tmux_, ""},

		{"maxInputBytes below zero", map[string]any{"maxInputBytes": -5}, tmux_,
			"maxInputBytes must be positive, got -5"},
		{"maxInputBytes at the ceiling", map[string]any{"maxInputBytes": 1 << 20}, tmux_,
			"at or above the"},
		{"maxInputBytes in range", map[string]any{"maxInputBytes": 12345}, tmux_, ""},

		{"defaultRuntime typo", map[string]any{"defaultRuntime": "tmx"}, tmux_,
			`defaultRuntime "tmx" is not a runtime this machine runs (it runs: ` + string(tmux.DefaultRuntime) + `)`},
		// FLEET_RUNTIME=tmux names the choice; the id a default names is the
		// driver's own (claude-code-tmux), as it is to SetDefaultRuntime.
		{"defaultRuntime is the primary runtime's id", map[string]any{"defaultRuntime": string(tmux.DefaultRuntime)}, tmux_, ""},
		{"defaultRuntime opencode, not enabled", map[string]any{"defaultRuntime": string(opencode.DefaultRuntime)}, tmux_,
			`defaultRuntime "opencode" is not a runtime this machine runs`},
		{"defaultRuntime opencode, enabled",
			map[string]any{"defaultRuntime": string(opencode.DefaultRuntime)},
			map[string]string{"FLEET_RUNTIME": "tmux", "FLEET_RUNTIME_OPENCODE": "1"}, ""},
		{"defaultRuntime opencode alone, FLEET_RUNTIME=none",
			map[string]any{"defaultRuntime": string(opencode.DefaultRuntime)},
			map[string]string{"FLEET_RUNTIME": "none", "FLEET_RUNTIME_OPENCODE": "1"}, ""},
		{"defaultRuntime stub under FLEET_RUNTIME=stub", map[string]any{"defaultRuntime": "stub"},
			map[string]string{"FLEET_RUNTIME": "stub"}, ""},
		{"defaultRuntime tmux under FLEET_RUNTIME=none", map[string]any{"defaultRuntime": string(tmux.DefaultRuntime)},
			map[string]string{"FLEET_RUNTIME": "none"}, "it runs: none"},
		// A FLEET_RUNTIME the build cannot run stops the start before any default
		// runtime is looked at; the runtime row says it, this does not say it twice.
		{"defaultRuntime under an unknown FLEET_RUNTIME", map[string]any{"defaultRuntime": "tmx"},
			map[string]string{"FLEET_RUNTIME": "nonsense"}, ""},

		// muster #396: only the PATH of the operator's opencode agent file is judged at
		// the start. Its existence and content are judged on every create, because
		// what it holds is read then. A file shared by machines that do not all run
		// opencode is checked the same on each.
		{"opencode agents, absolute", map[string]any{"opencode": map[string]any{"agents": "/etc/fleet/agents.json"}}, tmux_, ""},
		{"opencode agents, a file that does not exist yet", map[string]any{"opencode": map[string]any{"agents": "/nonexistent/agents.json"}}, tmux_, ""},
		{"opencode agents, relative", map[string]any{"opencode": map[string]any{"agents": "agents.json"}}, tmux_,
			`opencode.agents "agents.json" must be an absolute path`},
		{"opencode agents, relative, runtime not enabled",
			map[string]any{"opencode": map[string]any{"agents": "agents.json"}},
			map[string]string{"FLEET_RUNTIME": "none"}, `opencode.agents "agents.json" must be an absolute path`},
		{"opencode object without agents", map[string]any{"opencode": map[string]any{}}, tmux_, ""},

		// muster #504: the same for the instruction files — only each PATH is judged
		// at the start; whether a file exists and holds text is judged on every create.
		{"opencode instructions, absolute", map[string]any{"opencode": map[string]any{"instructions": []string{"/etc/fleet/rules.md", "/etc/fleet/more.md"}}}, tmux_, ""},
		{"opencode instructions, a file that does not exist yet", map[string]any{"opencode": map[string]any{"instructions": []string{"/nonexistent/rules.md"}}}, tmux_, ""},
		{"opencode instructions, relative", map[string]any{"opencode": map[string]any{"instructions": []string{"/etc/fleet/rules.md", "rules.md"}}}, tmux_,
			`opencode.instructions[1] "rules.md" must be an absolute path`},
		{"opencode instructions, relative, runtime not enabled",
			map[string]any{"opencode": map[string]any{"instructions": []string{"rules.md"}}},
			map[string]string{"FLEET_RUNTIME": "none"}, `opencode.instructions[0] "rules.md" must be an absolute path`},
		{"opencode instructions, an empty entry", map[string]any{"opencode": map[string]any{"instructions": []string{""}}}, tmux_,
			`opencode.instructions[0] is empty`},
		{"opencode instructions, one path twice", map[string]any{"opencode": map[string]any{"instructions": []string{"/etc/fleet/rules.md", "/etc/fleet//rules.md"}}}, tmux_,
			`opencode.instructions lists "/etc/fleet//rules.md" twice`},
		{"opencode instructions, an empty list", map[string]any{"opencode": map[string]any{"instructions": []string{}}}, tmux_, ""},

		// muster #466: unlike the files above, the operator's tool servers are IN the
		// config file, so their whole shape is judged at the start, by the driver's own
		// parser: the start, the doctor and a reload agree.
		{"opencode mcp, a local server",
			map[string]any{"opencode": map[string]any{"mcp": map[string]any{"cards": map[string]any{
				"type": "local", "command": []string{"/usr/local/bin/cards", "--stdio"},
				"environment": map[string]string{"CARDS_KEY": "{env:CARDS_KEY}"},
				"appliesTo":   map[string]any{"agents": []string{"reviewer"}, "permissionModes": []string{"default", "bypass"}}}}}}, tmux_, ""},
		{"opencode mcp, a remote server",
			map[string]any{"opencode": map[string]any{"mcp": map[string]any{"issues": map[string]any{
				"type": "remote", "url": "https://tools.example/mcp",
				"headers": map[string]string{"Authorization": "Bearer {env:ISSUES_TOKEN}"}}}}}, tmux_, ""},
		{"opencode mcp, an empty object", map[string]any{"opencode": map[string]any{"mcp": map[string]any{}}}, tmux_, ""},
		{"opencode mcp, a credential written into a header",
			map[string]any{"opencode": map[string]any{"mcp": map[string]any{"issues": map[string]any{
				"type": "remote", "url": "https://tools.example/mcp",
				"headers": map[string]string{"Authorization": "Bearer abc123"}}}}}, tmux_,
			`opencode.mcp "issues": "headers" "Authorization" is not a reference`},
		{"opencode mcp, a permission key",
			map[string]any{"opencode": map[string]any{"mcp": map[string]any{"cards": map[string]any{
				"type": "local", "command": []string{"/usr/local/bin/cards"},
				"permission": map[string]string{"bash": "allow"}}}}}, tmux_,
			`opencode.mcp "cards": "permission" is not accepted`},
		{"opencode mcp, a relative executable",
			map[string]any{"opencode": map[string]any{"mcp": map[string]any{"cards": map[string]any{
				"type": "local", "command": []string{"cards"}}}}}, tmux_,
			`opencode.mcp "cards": "command"[0] must be the absolute path`},
		{"opencode mcp, an unusable setting, runtime not enabled",
			map[string]any{"opencode": map[string]any{"mcp": map[string]any{"cards": map[string]any{"type": "sse"}}}},
			map[string]string{"FLEET_RUNTIME": "none"}, `opencode.mcp "cards": "type" must be "local" or "remote"`},

		// muster #631: the operator's plugin files are judged by name and path.
		{"opencode plugins, a file by name",
			map[string]any{"opencode": map[string]any{"plugins": map[string]any{"guard": "/etc/fleet/guard.js"}}}, tmux_, ""},
		{"opencode plugins, an empty object", map[string]any{"opencode": map[string]any{"plugins": map[string]any{}}}, tmux_, ""},
		{"opencode plugins, a relative path",
			map[string]any{"opencode": map[string]any{"plugins": map[string]any{"guard": "guard.js"}}}, tmux_,
			`opencode.plugins.guard must be an absolute path`},
		{"opencode plugins, another kind of file",
			map[string]any{"opencode": map[string]any{"plugins": map[string]any{"guard": "/etc/fleet/guard.sh"}}}, tmux_,
			`opencode.plugins.guard must name a .js, .mjs or .ts file`},
		{"opencode plugins, a value that is not a path",
			map[string]any{"opencode": map[string]any{"plugins": map[string]any{"guard": map[string]any{"path": "/x.js"}}}}, tmux_,
			`opencode.plugins.guard must be a string`},
		{"opencode plugins, a name with a slash",
			map[string]any{"opencode": map[string]any{"plugins": map[string]any{"a/b": "/etc/fleet/guard.js"}}},
			map[string]string{"FLEET_RUNTIME": "none"}, `opencode.plugins: the name "a/b" is not`},

		// muster #1037: the codex runtime's instruction files, judged by path at start
		// like opencode.instructions. Whether a file exists and holds text is judged on
		// every create, and named by the runtime.codex.instructions doctor row.
		{"codex instructions, absolute", map[string]any{"codex": map[string]any{"package": "/package", "instructions": []string{"/etc/fleet/rules.md"}}}, tmux_, ""},
		{"codex instructions, a file that does not exist yet", map[string]any{"codex": map[string]any{"package": "/package", "instructions": []string{"/nonexistent/rules.md"}}}, tmux_, ""},
		{"codex instructions, relative", map[string]any{"codex": map[string]any{"package": "/package", "instructions": []string{"rules.md"}}}, tmux_,
			`codex.instructions[0] "rules.md" must be an absolute path`},
		{"codex instructions, an empty entry", map[string]any{"codex": map[string]any{"package": "/package", "instructions": []string{""}}}, tmux_,
			`codex.instructions[0] is empty`},
		{"codex instructions, one path twice", map[string]any{"codex": map[string]any{"package": "/package", "instructions": []string{"/etc/fleet/rules.md", "/etc/fleet//rules.md"}}}, tmux_,
			`codex.instructions lists "/etc/fleet//rules.md" twice`},

		// muster #400: a declared model list is the Claude Code runtime's alone.
		{"models, the terminal runtime", map[string]any{"models": map[string]any{string(tmux.DefaultRuntime): []string{"opus", "sonnet"}}}, tmux_, ""},
		{"models, an empty list", map[string]any{"models": map[string]any{string(tmux.DefaultRuntime): []string{}}}, tmux_, ""},
		{"models, the opencode runtime", map[string]any{"models": map[string]any{string(opencode.DefaultRuntime): []string{"deepseek/deepseek-flash"}}}, tmux_,
			"a declared list would be a second source"},
		{"models, a runtime that takes none", map[string]any{"models": map[string]any{"stub": []string{"x"}}}, tmux_,
			`models.stub: "stub" has no declared model list`},
		{"models, an id that is a flag", map[string]any{"models": map[string]any{string(tmux.DefaultRuntime): []string{"opus", "--dangerous"}}}, tmux_,
			`"--dangerous" is not a model id`},
		{"models, an empty id", map[string]any{"models": map[string]any{string(tmux.DefaultRuntime): []string{""}}}, tmux_,
			"is not a model id"},
		{"models, an id with a space", map[string]any{"models": map[string]any{string(tmux.DefaultRuntime): []string{"opus 4"}}}, tmux_,
			`"opus 4" is not a model id (it contains whitespace)`},
		{"models, a repeated id", map[string]any{"models": map[string]any{string(tmux.DefaultRuntime): []string{"opus", "opus"}}}, tmux_,
			`"opus" is listed more than once`},

		// Trust roots are the tmux driver's: another primary runtime never reads them.
		{"relative trust root, tmux", map[string]any{"trustRoots": []string{"work/repos"}}, tmux_,
			`trust root "work/repos" must be an absolute path`},
		{"absolute trust root, tmux", map[string]any{"trustRoots": []string{"/work/repos"}}, tmux_, ""},
		{"relative trust root, FLEET_RUNTIME=none", map[string]any{"trustRoots": []string{"work/repos"}},
			map[string]string{"FLEET_RUNTIME": "none"}, ""},
		{"relative trust root from the environment",
			nil,
			map[string]string{"FLEET_RUNTIME": "tmux", "FLEET_TRUST_ROOTS": "work/repos"},
			`trust root "work/repos" must be an absolute path`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := loadStartupDoc(t, startupDoc(c.extra))
			err := validateConfigExtras(cfg, envOf(c.env))
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("a file that starts was refused: %v", err)
			case c.want != "" && err == nil:
				t.Fatalf("a file whose start stops (%s) passed", c.want)
			case c.want != "" && !strings.Contains(err.Error(), c.want):
				t.Fatalf("refusal %q does not say %q", err, c.want)
			}
		})
	}
}

// With no config file at all, the environment's own settings are still checked.
func TestValidateConfigExtras_NoConfigFile(t *testing.T) {
	if hostOS() == "windows" {
		t.Skip("tmux is not a choice on Windows (ADR 303)")
	}
	if err := validateConfigExtras(nil, envOf(map[string]string{"FLEET_RUNTIME": "tmux"})); err != nil {
		t.Fatalf("no config, nothing to refuse: %v", err)
	}
	err := validateConfigExtras(nil, envOf(map[string]string{"FLEET_RUNTIME": "tmux", "FLEET_TRUST_ROOTS": "rel"}))
	if err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
		t.Fatalf("a relative trust root from FLEET_TRUST_ROOTS with no config file = %v, want a refusal", err)
	}
}

// Only a list that is the sole source of peers stops the start. In prefer and
// shadow mode the service reports it and goes on.
func TestValidateConfigExtras_MachineList(t *testing.T) {
	for _, c := range []struct {
		mode string
		stop bool
	}{{"only", true}, {"prefer", false}, {"shadow", false}} {
		t.Run(c.mode, func(t *testing.T) {
			f, cfg := newListFixture(t, c.mode, 4)
			env := envOf(map[string]string{"FLEET_RUNTIME": "stub", "FLEET_STATE_DIR": f.stateDir})
			if err := validateConfigExtras(cfg, env); err != nil {
				t.Fatalf("a list that verifies was refused: %v", err)
			}
			if err := os.WriteFile(f.listPath, []byte("not a list"), 0o644); err != nil {
				t.Fatal(err)
			}
			err := validateConfigExtras(cfg, env)
			switch {
			case c.stop && err == nil:
				t.Fatal("mode only with a list that does not verify passed: the start stops on it")
			case c.stop && !strings.Contains(err.Error(), "does not verify"):
				t.Fatalf("refusal %q does not say the list does not verify", err)
			case !c.stop && err != nil:
				t.Fatalf("mode %s carries on without the list, but the check refused: %v", c.mode, err)
			}
		})
	}
}

// The three surfaces agree: for each setting a restart would stop on, doctor's
// config.load row fails with the function's own error, and a restart-only reload
// refusal says "a restart would fail" with the same words.
func TestStartupChecks_DoctorAndReloadAgreeWithTheStart(t *testing.T) {
	// The package must be absolute on every system, as "/x" is not on Windows.
	pkg := filepath.ToSlash(t.TempDir())
	cases := []struct {
		name  string
		extra map[string]any
		names string // the restart-only setting the refusal names
		want  string
	}{
		{"defaultRuntime", map[string]any{"defaultRuntime": "tmx"}, "defaultRuntime",
			`defaultRuntime "tmx" is not a runtime this machine runs`},
		{"maxInputBytes", map[string]any{"maxInputBytes": -5}, "maxInputBytes",
			"maxInputBytes must be positive, got -5"},
		{"closedRetentionDays", map[string]any{"closedRetentionDays": -1}, "closedRetentionDays",
			"closedRetentionDays must be positive, got -1"},
		{"inputAuditRetentionDays", map[string]any{"inputAuditRetentionDays": -1}, "inputAuditRetentionDays",
			"inputAuditRetentionDays must be positive, got -1"},
		{"codex instructions", map[string]any{"codex": map[string]any{"package": pkg, "instructions": []string{"rules.md"}}}, "codex",
			`codex.instructions[0] "rules.md" must be an absolute path`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc := startupDoc(c.extra)
			doc["principals"] = append(doc["principals"].([]any), rlPrincipal("new", "tok-new", "read"))

			// doctor: config.load.
			dir := t.TempDir()
			path := filepath.Join(dir, "fleet.json")
			putCfg(t, path, doc)
			rows := runChecks(context.Background(), testDoctorEnv(map[string]string{
				"FLEET_CONFIG": path, "FLEET_RUNTIME": "stub", "FLEET_STATE_DIR": dir}))
			row := rowByID(t, rows, "config.load")
			if row.Status != statusFail {
				t.Fatalf("config.load = %+v, want fail: the restart stops on this file", row)
			}
			if !strings.Contains(row.Detail, c.want) {
				t.Errorf("config.load detail %q does not say %q", row.Detail, c.want)
			}

			// a reload of a restart-only change onto the same file.
			r := newReloadRig(t, rlDoc(rlPrincipal("old", "tok-old", "read")))
			putCfg(t, r.path, doc)
			r.rl.check("test")
			refusal := checkReloadStatus(r.dir, r.path)
			if refusal.Status != statusWarn {
				t.Fatalf("reload status row = %+v, want a warn naming the refusal", refusal)
			}
			for _, want := range []string{c.names, "only a restart applies", "a restart would fail", c.want} {
				if !strings.Contains(refusal.Detail, want) {
					t.Errorf("the refusal %q does not say %q", refusal.Detail, want)
				}
			}
			if strings.Contains(refusal.Detail, "passes start-up validation") {
				t.Errorf("a file the restart stops on was called valid: %q", refusal.Detail)
			}
		})
	}
}

// The machine list case of the same agreement: a list that must verify and does
// not fails config.load and a restart-only refusal, not only the machine-list row.
func TestStartupChecks_DoctorAndReloadAgreeOnAMachineListThatMustVerify(t *testing.T) {
	r, l := newListRig(t, "only", 1, map[string]string{"m-a": "http://127.0.0.1:1"})
	// In production the reloader's environment is the process's, so it names the
	// state directory the list's sequence is remembered in; the rig does not.
	r.rl.getenv = func(k string) string {
		if k == "FLEET_STATE_DIR" {
			return r.dir
		}
		return ""
	}

	// A restart-only edit (the list's path moves to a file that is not there).
	doc := rlDoc(rlPrincipal("op", "tok-op", "read"))
	doc["machineList"] = map[string]any{"mode": "only", "path": l.path + ".gone", "fleet": "fleet-1", "signer": listPub(l.owner)}
	putCfg(t, r.path, doc)
	r.rl.check("test")

	refusal := checkReloadStatus(r.dir, r.path)
	// The reason is the list file that is not there, named by its file name: the
	// operating system's own wording for a missing file differs by platform.
	gone := filepath.Base(l.path) + ".gone"
	for _, want := range []string{"machineList", "a restart would fail", "does not verify", gone} {
		if !strings.Contains(refusal.Detail, want) {
			t.Errorf("the refusal %q does not say %q", refusal.Detail, want)
		}
	}

	rows := runChecks(context.Background(), testDoctorEnv(map[string]string{
		"FLEET_CONFIG": r.path, "FLEET_RUNTIME": "stub", "FLEET_STATE_DIR": r.dir}))
	row := rowByID(t, rows, "config.load")
	if row.Status != statusFail || !strings.Contains(row.Detail, "does not verify") || !strings.Contains(row.Detail, gone) {
		t.Errorf("config.load = %+v, want a fail naming the list", row)
	}
}

// A file the start accepts is still called valid: the new checks add refusals only
// where the start refuses.
func TestStartupChecks_AFileThatStartsStillPassesBothSurfaces(t *testing.T) {
	doc := startupDoc(map[string]any{
		"defaultRuntime": "stub", "maxInputBytes": 12345,
		"closedRetentionDays": 30, "inputAuditRetentionDays": 90,
	})
	doc["principals"] = append(doc["principals"].([]any), rlPrincipal("new", "tok-new", "read"))

	dir := t.TempDir()
	path := filepath.Join(dir, "fleet.json")
	putCfg(t, path, doc)
	rows := runChecks(context.Background(), testDoctorEnv(map[string]string{
		"FLEET_CONFIG": path, "FLEET_RUNTIME": "stub", "FLEET_STATE_DIR": dir}))
	if row := rowByID(t, rows, "config.load"); row.Status != statusPass {
		t.Errorf("config.load = %+v, want pass", row)
	}
}

// #365: the same variable name may be declared once per runtime when the
// entries' runtime lists share no id. The service's start (validateConfigExtras)
// and `muster doctor`'s config.load row give the same verdict on every shape,
// because they are the same check — and a refusal keeps today's message.
func TestSessionEnvSameNameStartAndDoctorAgree(t *testing.T) {
	if hostOS() == "windows" {
		t.Skip("the runtime set differs on Windows (ADR 303); the cases below name tmux")
	}
	tmuxID, ocID := string(tmux.DefaultRuntime), string(opencode.DefaultRuntime)
	entry := func(file string, runtimes ...string) map[string]any {
		e := map[string]any{"name": "GH_TOKEN", "fromFile": file, "required": true}
		if len(runtimes) > 0 {
			e["appliesTo"] = map[string]any{"runtimes": runtimes}
		}
		return e
	}
	agentOnly := func(file, agent string) map[string]any {
		e := entry(file)
		e["appliesTo"] = map[string]any{"agents": []string{agent}}
		return e
	}
	const dup = `"GH_TOKEN" is declared more than once`

	cases := []struct {
		name    string
		entries []any
		want    string // "" = the file starts
	}{
		{"disjoint runtimes", []any{entry("/etc/broad", tmuxID), entry("/etc/narrow", ocID)}, ""},
		{"disjoint runtimes, other order", []any{entry("/etc/narrow", ocID), entry("/etc/broad", tmuxID)}, ""},
		{"overlapping runtimes", []any{entry("/etc/a", tmuxID, ocID), entry("/etc/b", ocID)}, dup},
		{"one unscoped", []any{entry("/etc/a"), entry("/etc/b", ocID)}, dup},
		{"both unscoped", []any{entry("/etc/a"), entry("/etc/b")}, dup},
		{"agents alone", []any{agentOnly("/etc/a", "sid"), agentOnly("/etc/b", "may")}, dup},
		{"disjoint but one id is a typo", []any{entry("/etc/a", tmuxID), entry("/etc/b", "opencod")}, `"opencod"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "fleet.json")
			putCfg(t, path, startupDoc(map[string]any{"sessionEnv": c.entries}))
			cfg, err := loadConfig(path)
			if err != nil {
				t.Fatalf("the test's own config does not load: %v", err)
			}

			startErr := validateConfigExtras(cfg, envOf(map[string]string{"FLEET_RUNTIME": "tmux"}))
			rows := runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_CONFIG": path, "FLEET_RUNTIME": "tmux"}))
			row := rowByID(t, rows, "config.load")

			if c.want == "" {
				if startErr != nil {
					t.Fatalf("a file that starts was refused: %v", startErr)
				}
				if row.Status != statusPass {
					t.Fatalf("config.load = %+v, want pass", row)
				}
				return
			}
			if startErr == nil || !strings.Contains(startErr.Error(), c.want) {
				t.Fatalf("start = %v, want a refusal saying %q", startErr, c.want)
			}
			if row.Status != statusFail || !strings.Contains(row.Detail, c.want) {
				t.Fatalf("config.load = %+v, want a fail saying %q", row, c.want)
			}
			if strings.Contains(row.Detail+row.Summary, "/etc/") {
				t.Fatalf("config.load leaks a fromFile path: %+v", row)
			}
		})
	}
}

// muster #401: the opencode provider policy lives in the environment, so an entry
// that cannot be one stops the start with no config file at all, and only where
// the opencode runtime is enabled.
func TestValidateConfigExtras_OpencodeProviderPolicy(t *testing.T) {
	if hostOS() == "windows" {
		t.Skip("the runtime set differs on Windows (ADR 303)")
	}
	on := map[string]string{"FLEET_RUNTIME": "tmux", "FLEET_RUNTIME_OPENCODE": "1"}
	with := func(policy string) func(string) string {
		env := map[string]string{"FLEET_OPENCODE_PROVIDERS": policy}
		for k, v := range on {
			env[k] = v
		}
		return envOf(env)
	}
	if err := validateConfigExtras(nil, with("deepseek,opencode/deepseek-v4-pro,!opencode/*-free")); err != nil {
		t.Fatalf("a valid policy was refused: %v", err)
	}
	err := validateConfigExtras(nil, with("deepseek,opencode/"))
	if err == nil || !strings.Contains(err.Error(), "FLEET_OPENCODE_PROVIDERS") || !strings.Contains(err.Error(), `"opencode/"`) {
		t.Fatalf("a malformed entry = %v, want a refusal naming the variable and the entry", err)
	}
	// With the runtime off, nothing reads the policy, so it is not judged.
	off := envOf(map[string]string{"FLEET_RUNTIME": "tmux", "FLEET_OPENCODE_PROVIDERS": "opencode/"})
	if err := validateConfigExtras(nil, off); err != nil {
		t.Fatalf("a policy no runtime reads stopped the start: %v", err)
	}
}
