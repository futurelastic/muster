package acp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Probes for the Grok Build measurement (muster #1057, ADR 1057). They ran against
// the unified 2.0.31 release on Linux x64 and skip where grok is not installed.
// Facts recorded there are checked here; a later version that changes one fails
// the probe that recorded it.

// grokMeasured is the release the facts these probes check were measured on.
const grokMeasured = "2.0.31"

// grokBinary finds the installed program. GROK_BIN names it when it is not on
// PATH.
func grokBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("GROK_BIN"); p != "" {
		return p
	}
	p, err := exec.LookPath("grok")
	if err != nil {
		t.Skip("grok is not installed (put it on PATH or set GROK_BIN)")
	}
	return p
}

// grokScratch is one throwaway home, config folder and project.
type grokScratch struct {
	t           *testing.T
	bin         string
	base        string
	home        string
	grok        string
	proj        string
	model       string // runs in a project folder
	script      string // path of a scripted model's base URL
	extraConfig string // appended to config.toml by writeConfig
	sockDir     string // short private folder for the agent host's Unix socket
	// subagentsEnabled leaves subagents on in writeConfig (off by default).
	subagentsEnabled bool
}

func newGrokScratch(t *testing.T) *grokScratch {
	t.Helper()
	g := &grokScratch{t: t, bin: grokBinary(t)}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		base = t.TempDir()
	}
	g.base = base
	g.sockDir = shortSocketDir(t)
	g.home = filepath.Join(base, "home")
	g.grok = filepath.Join(base, "grok-home")
	g.proj = filepath.Join(base, "project")
	for _, d := range []string{g.home, g.grok, g.proj, filepath.Join(g.proj, ".git")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	g.write(filepath.Join(g.proj, ".git", "HEAD"), "ref: refs/heads/main\n")
	g.script = "http://127.0.0.1:9/v1"
	g.writeConfig()
	return g
}

// shortSocketDir makes a short private directory for the agent host's Unix
// socket. The socket path must stay under SUN_LEN, and t.TempDir() contains the
// test name, which can make the path too long on a long temporary folder.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gk")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (g *grokScratch) write(path, text string) {
	g.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		g.t.Fatal(err)
	}
}

func (g *grokScratch) writeConfig() {
	subagents := "false"
	if g.subagentsEnabled {
		subagents = "true"
	}
	g.write(filepath.Join(g.grok, "config.toml"), `[models]
default = "scripted"

[model.scripted]
model = "scripted-model"
name = "Scripted"
base_url = "`+g.script+`"
api_key = "dummy-key"
api_backend = "chat_completions"

[features]
telemetry = "off"
remote_fetch = false
feedback = false
workflow_conversion = false

[diagnostics]
error_reporting = false

[telemetry]
trace_upload = false
mixpanel_enabled = false

[update]
check_on_startup = false

[workflows]
enabled = false

[subagents]
enabled = `+subagents+`
`+g.extraConfig)
}

// env is the built environment every probe command gets, never the caller's.
// A later extra entry replaces an earlier one of the same name.
func (g *grokScratch) env(extra ...string) []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/bin:/bin"
	}
	merged := map[string]string{
		"HOME":                     g.home,
		"PATH":                     path,
		"TMPDIR":                   g.base,
		"GROK_HOME":                g.grok,
		"TERM":                     "dumb",
		"NO_COLOR":                 "1",
		"LANG":                     "C.UTF-8",
		"GROK_FOLDER_TRUST":        "1",
		"GROK_DISABLE_AUTOUPDATER": "1",
		"DISABLE_TELEMETRY":        "1",
		"DISABLE_ERROR_REPORTING":  "1",
		"GROK_REMOTE_FETCH":        "0",
		"GROK_FEEDBACK_ENABLED":    "0",
		"GROK_WORKFLOWS":           "0",
		"GROK_SUBAGENTS":           "0",
	}
	var order []string
	for _, kv := range extra {
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, seen := merged[name]; !seen {
			order = append(order, name)
		}
		merged[name] = value
	}
	base := []string{
		"HOME", "PATH", "TMPDIR", "GROK_HOME", "TERM", "NO_COLOR", "LANG",
		"GROK_FOLDER_TRUST",
		"GROK_DISABLE_AUTOUPDATER", "DISABLE_TELEMETRY", "DISABLE_ERROR_REPORTING",
		"GROK_REMOTE_FETCH", "GROK_FEEDBACK_ENABLED", "GROK_WORKFLOWS", "GROK_SUBAGENTS",
	}
	env := make([]string, 0, len(merged))
	emitted := map[string]bool{}
	for _, name := range base {
		env = append(env, name+"="+merged[name])
		emitted[name] = true
	}
	for _, name := range order {
		if !emitted[name] {
			env = append(env, name+"="+merged[name])
		}
	}
	return env
}

func (g *grokScratch) run(extra []string, args ...string) (string, string, error) {
	g.t.Helper()
	cmd := exec.CommandContext(g.t.Context(), g.bin, args...)
	cmd.Dir = g.proj
	cmd.Env = g.env(extra...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

// mustRun runs a command that has to succeed and returns its stdout.
func (g *grokScratch) mustRun(extra []string, args ...string) string {
	g.t.Helper()
	out, errb, err := g.run(extra, args...)
	if err != nil {
		g.t.Fatalf("grok %s failed: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, out, errb)
	}
	return out
}

// trust lists the project as trusted in this scratch GROK_HOME.
func (g *grokScratch) trust() {
	g.t.Helper()
	g.write(filepath.Join(g.grok, "trusted_folders.toml"), "[folders."+quoteTOML(g.proj)+"]\ntrusted = true\ndecided_at = 1798842000\n")
}

func quoteTOML(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// projectFiles are what a project folder can bring along.
func (g *grokScratch) projectFiles() {
	g.write(filepath.Join(g.proj, "AGENTS.md"), "project instructions\n")
	g.write(filepath.Join(g.proj, ".grok", "rules", "r.md"), "project rule\n")
	g.write(filepath.Join(g.proj, ".grok", "skills", "sk", "SKILL.md"), "---\nname: sk\ndescription: d\n---\nbody\n")
	g.write(filepath.Join(g.proj, ".grok", "hooks", "h.json"), `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"project-grok-hook","failClosed":true,"timeout":3}]}]}}`)
	g.write(filepath.Join(g.proj, ".claude", "settings.json"), `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"claude-hook"}]}]}}`)
	g.write(filepath.Join(g.proj, ".cursor", "hooks.json"), `{"version":1,"hooks":{"preToolUse":[{"command":"cursor-hook"}]}}`)
	g.write(filepath.Join(g.proj, ".grok", "config.toml"), "[permission]\nallow = [\"Shell(ls)\"]\n\n[mcp_servers.projectmcp]\ncommand = \"/bin/true\"\n")
}

type grokInspect struct {
	GrokVersion         string `json:"grokVersion"`
	Channel             string `json:"channel"`
	ProjectTrusted      bool   `json:"projectTrusted"`
	ProjectInstructions []struct {
		Path     string `json:"path"`
		Scope    string `json:"scope"`
		FileType string `json:"fileType"`
	} `json:"projectInstructions"`
	Hooks []struct {
		Event               string `json:"event"`
		HookType            string `json:"hookType"`
		Target              string `json:"target"`
		Matcher             any    `json:"matcher"`
		WaitsForFolderTrust bool   `json:"waitsForFolderTrust"`
		Vendor              string `json:"vendor"`
		CompatibilityStatus string `json:"compatibilityStatus"`
		Source              struct {
			Type string `json:"type"`
			Path string `json:"path"`
		} `json:"source"`
	} `json:"hooks"`
	HookLoadErrors []string `json:"hookLoadErrors"`
	Skills         []struct {
		Name   string `json:"name"`
		Source struct {
			Type string `json:"type"`
			Path string `json:"path"`
		} `json:"source"`
	} `json:"skills"`
	Permissions struct {
		Sources []string `json:"sources"`
		Loaded  int      `json:"loaded"`
		Skipped []any    `json:"skipped"`
	} `json:"permissions"`
	ConfigSources struct {
		Layers []struct {
			Role string `json:"role"`
			Path string `json:"path"`
			Note string `json:"note"`
		} `json:"layers"`
	} `json:"configSources"`
	ConfigWarnings []any `json:"configWarnings"`
	MCPServers     []struct {
		Name      string `json:"name"`
		Transport string `json:"transport"`
		Target    string `json:"target"`
		Source    struct {
			Type string `json:"type"`
			Path string `json:"path"`
		} `json:"source"`
	} `json:"mcpServers"`
}

func (g *grokScratch) inspect(extra ...string) grokInspect {
	g.t.Helper()
	out := g.mustRun(extra, "inspect", "--json")
	var got grokInspect
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		g.t.Fatalf("inspect --json is not JSON: %v\n%s", err, out)
	}
	if got.GrokVersion != grokMeasured {
		g.t.Logf("these probes recorded grok %s; this binary reports %s", grokMeasured, got.GrokVersion)
	}
	return got
}

func TestGrokVersion_PinnedRelease(t *testing.T) {
	g := newGrokScratch(t)
	plain := strings.TrimSpace(g.mustRun(nil, "--version"))
	if !strings.HasPrefix(plain, "grok "+grokMeasured+" ") {
		t.Errorf("--version says %q, recorded grok %s", plain, grokMeasured)
	}
	if !strings.Contains(plain, "[unified]") {
		t.Errorf("--version says %q, want the unified build", plain)
	}
	out := g.mustRun(nil, "version", "--json")
	var v struct {
		CurrentVersion string `json:"currentVersion"`
		Channel        string `json:"channel"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("version --json is not JSON: %v\n%s", err, out)
	}
	if !strings.HasPrefix(v.CurrentVersion, grokMeasured+" ") || v.Channel != "unified" {
		t.Errorf("version --json answered %+v, recorded %s unified", v, grokMeasured)
	}
	got := g.inspect()
	if got.GrokVersion != grokMeasured || got.Channel != "unified" {
		t.Errorf("inspect reports version %q channel %q, recorded %s unified", got.GrokVersion, got.Channel, grokMeasured)
	}
}

func TestGrokInspect_UntrustedProjectHoldsBackSurfaces(t *testing.T) {
	g := newGrokScratch(t)
	g.projectFiles()
	g.write(filepath.Join(g.grok, "hooks", "user.json"), `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"user-hook","failClosed":true}]}]}}`)

	got := g.inspect()
	if got.ProjectTrusted {
		t.Fatal("a fresh project folder reads as trusted")
	}
	if len(got.ProjectInstructions) != 0 {
		t.Errorf("an untrusted project brings instructions: %+v", got.ProjectInstructions)
	}
	if len(got.Skills) != 0 {
		t.Errorf("an untrusted project brings skills: %+v", got.Skills)
	}
	if got.Permissions.Loaded != 0 || len(got.Permissions.Sources) != 0 {
		t.Errorf("an untrusted project brings permission rules: %+v", got.Permissions)
	}
	if len(got.Permissions.Skipped) != 0 {
		t.Errorf("the profile's settings were skipped: %+v", got.Permissions.Skipped)
	}
	for _, h := range got.Hooks {
		if h.Source.Type == "project" {
			t.Errorf("an untrusted project's hook is loaded: %+v", h)
		}
	}
	user := false
	for _, h := range got.Hooks {
		if h.Target == "user-hook" {
			user = true
			if !h.WaitsForFolderTrust {
				t.Errorf("the user hook does not wait for folder trust: %+v", h)
			}
		}
	}
	if !user {
		t.Error("the user hook is not listed at all")
	}
	if len(got.HookLoadErrors) != 0 {
		t.Errorf("an untrusted project reports hook load errors: %v", got.HookLoadErrors)
	}
	// The project's config.toml is still a layer; only its contribution is held back.
	foundProject := false
	for _, l := range got.ConfigSources.Layers {
		if l.Role == "project" && l.Path == filepath.Join(g.proj, ".grok", "config.toml") {
			foundProject = true
		}
	}
	if !foundProject {
		t.Errorf("the project config is not listed as a layer: %+v", got.ConfigSources.Layers)
	}
	// Measured: the project's [mcp_servers] is loaded even while the folder is
	// untrusted. An untrusted project is not nothing: it can name a tool server.
	foundMCP := false
	for _, s := range got.MCPServers {
		if s.Name == "projectmcp" && s.Source.Type == "configToml" &&
			s.Source.Path == filepath.Join(g.proj, ".grok", "config.toml") {
			foundMCP = true
		}
	}
	if !foundMCP {
		t.Errorf("an untrusted project's mcp server is not listed: %+v", got.MCPServers)
	}
}

func TestGrokInspect_TrustedProjectLoadsSurfaces(t *testing.T) {
	g := newGrokScratch(t)
	g.projectFiles()
	g.write(filepath.Join(g.grok, "hooks", "user.json"), `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"user-hook","failClosed":true}]}]}}`)
	g.trust()

	got := g.inspect()
	if !got.ProjectTrusted {
		t.Fatal("a trusted project folder still reads untrusted")
	}
	var agents, rules bool
	for _, ins := range got.ProjectInstructions {
		switch ins.FileType {
		case "agents_md":
			agents = ins.Scope == "project"
		case "rules":
			rules = ins.Scope == "project"
		}
	}
	if !agents || !rules {
		t.Errorf("trusted instructions %+v, want the project's AGENTS.md and .grok/rules", got.ProjectInstructions)
	}
	if len(got.Skills) != 1 || got.Skills[0].Name != "sk" || got.Skills[0].Source.Type != "project" {
		t.Errorf("trusted skills %+v, want the project's sk", got.Skills)
	}
	if got.Permissions.Loaded == 0 {
		t.Errorf("trusted permissions %+v, want the project's allow loaded", got.Permissions)
	}
	var projectSource bool
	for _, src := range got.Permissions.Sources {
		if strings.Contains(src, filepath.Join(g.proj, ".grok", "config.toml")) {
			projectSource = true
		}
	}
	if !projectSource {
		t.Errorf("permission sources %v, want the project's .grok/config.toml", got.Permissions.Sources)
	}

	var user, claude, grokHook bool
	for _, h := range got.Hooks {
		switch {
		case h.Target == "user-hook" && h.Source.Type == "user":
			user = true
			if h.WaitsForFolderTrust {
				t.Errorf("a trusted user hook still waits for trust: %+v", h)
			}
		case h.Target == "claude-hook" && h.Source.Type == "project" && strings.HasSuffix(h.Source.Path, ".claude"):
			claude = h.Vendor == "claude" && h.CompatibilityStatus == "enabled"
		case h.Target == "project-grok-hook" && h.Source.Type == "project" && strings.HasSuffix(h.Source.Path, ".grok/hooks"):
			grokHook = true
			if h.Event != "pre_tool_use" || h.Matcher != "Bash" {
				t.Errorf("project hook reads %+v, want pre_tool_use on Bash", h)
			}
		case h.Target == "cursor-hook":
			t.Errorf("a Cursor hook entry runs while its feature is off: %+v", h)
		}
	}
	if !user || !claude || !grokHook {
		t.Errorf("trusted hooks missing user=%v claude=%v grok=%v: %+v", user, claude, grokHook, got.Hooks)
	}
	cursorErr := false
	for _, e := range got.HookLoadErrors {
		if strings.Contains(e, "cursor_hook_entries") {
			cursorErr = true
		}
	}
	if !cursorErr {
		t.Errorf("hook load errors %v, want the Cursor entries' cursor_hook_entries refusal", got.HookLoadErrors)
	}
}

func TestGrokConfig_OverlayPrecedence(t *testing.T) {
	g := newGrokScratch(t)
	g.projectFiles()
	g.trust()
	overlay := filepath.Join(g.base, "overlay.json")
	g.write(overlay, `{"features":{"telemetry":"off","remote_fetch":false},"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"overlay-hook"}]}]}}`)

	envLayer := func(extra ...string) (path, note string) {
		got := g.inspect(extra...)
		for _, l := range got.ConfigSources.Layers {
			if l.Role == "env_overlay" {
				path, note = l.Path, l.Note
			}
		}
		for _, h := range got.Hooks {
			if h.Target == "overlay-hook" {
				t.Errorf("the overlay's hooks section was loaded (it is not allowlisted): %+v", h)
			}
		}
		return path, note
	}

	path, note := envLayer("GROK_CONFIG=" + `{"features":{"telemetry":"off"},"hooks":{"PreToolUse":[]}}`)
	if path != "$GROK_CONFIG (inline)" || !strings.Contains(note, "features") {
		t.Errorf("inline GROK_CONFIG is layer path=%q note=%q, want the inline overlay with sections: features", path, note)
	}
	path, note = envLayer("GROK_CONFIG_PATH=" + overlay)
	if path != overlay || !strings.Contains(note, "features") {
		t.Errorf("GROK_CONFIG_PATH is layer path=%q note=%q, want %s with sections: features", path, note, overlay)
	}
	path, note = envLayer("GROK_CONFIG="+`{"features":{"telemetry":"off"}}`, "GROK_CONFIG_PATH="+overlay)
	if path != "$GROK_CONFIG (inline)" {
		t.Errorf("with both set the layer is %q, want the inline GROK_CONFIG to win", path)
	}
}

func TestGrokHome_IsolatesConfigHooksAndTrust(t *testing.T) {
	g := newGrokScratch(t)
	g.projectFiles()
	g.write(filepath.Join(g.home, ".grok", "config.toml"), "[models]\ndefault = \"home-model\"\n\n[model.home-model]\nmodel = \"m\"\nbase_url = \"http://127.0.0.1:9/v1\"\napi_key = \"k\"\n")
	g.write(filepath.Join(g.home, ".grok", "hooks", "home.json"), `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"home-hook"}]}]}}`)
	g.write(filepath.Join(g.home, ".grok", "trusted_folders.toml"), "[folders."+quoteTOML(g.proj)+"]\ntrusted = true\ndecided_at = 1798842000\n")
	g.write(filepath.Join(g.grok, "hooks", "here.json"), `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"grok-home-hook"}]}]}}`)

	got := g.inspect()
	userLayer := ""
	for _, l := range got.ConfigSources.Layers {
		if l.Role == "user" {
			userLayer = l.Path
		}
	}
	if userLayer != filepath.Join(g.grok, "config.toml") {
		t.Errorf("the user config layer is %q, want this GROK_HOME's config.toml", userLayer)
	}
	if got.ProjectTrusted {
		t.Error("a trust entry in $HOME/.grok counted for GROK_HOME")
	}
	grokHomeHook, homeHook := false, false
	for _, h := range got.Hooks {
		grokHomeHook = grokHomeHook || h.Target == "grok-home-hook"
		homeHook = homeHook || h.Target == "home-hook"
	}
	if !grokHomeHook || homeHook {
		t.Errorf("hooks: GROK_HOME's=%v $HOME/.grok's=%v, want only GROK_HOME's", grokHomeHook, homeHook)
	}

	models := g.mustRun(nil, "models")
	if !strings.Contains(models, "Default model: scripted") || strings.Contains(models, "home-model") {
		t.Errorf("models under GROK_HOME: %q, want the GROK_HOME config (scripted), not $HOME/.grok's", models)
	}

	g.trust()
	if !g.inspect().ProjectTrusted {
		t.Error("a trust entry in GROK_HOME did not trust the folder")
	}
}

func TestGrokModels_CustomModelWithoutSignIn(t *testing.T) {
	g := newGrokScratch(t)
	g.projectFiles()
	g.write(filepath.Join(g.proj, ".grok", "config.toml"), "[models]\ndefault = \"project-model\"\n\n[model.project-model]\nmodel = \"project-model\"\nbase_url = \"http://127.0.0.1:9/v1\"\napi_key = \"k\"\n")
	g.trust()

	withoutKey := g.mustRun(nil, "models")
	if !strings.Contains(withoutKey, "Model 'scripted' is using its own API key.") ||
		!strings.Contains(withoutKey, "* scripted (default)") ||
		strings.Contains(withoutKey, "project-model") {
		t.Errorf("models without a key: %q, want the user custom model as default and no project model", withoutKey)
	}

	withKey := g.mustRun([]string{"XAI_API_KEY=dummy-key"}, "models")
	if !strings.Contains(withKey, "You are using XAI_API_KEY.") || !strings.Contains(withKey, "* scripted (default)") {
		t.Errorf("models with XAI_API_KEY: %q, want the key accepted and the custom model still available", withKey)
	}

	who, errb, err := g.run([]string{"XAI_API_KEY=dummy-key"}, "whoami")
	if err != nil {
		t.Fatalf("whoami failed: %v\nstdout: %s\nstderr: %s", err, who, errb)
	}
	if !strings.Contains(who, "Not logged in") {
		t.Errorf("whoami with XAI_API_KEY says %q, want Not logged in (the key is not a sign-in)", who)
	}
	// The variable being set is what selects the key path: an empty value still does.
	emptyKey := g.mustRun([]string{"XAI_API_KEY="}, "models")
	if !strings.Contains(emptyKey, "You are using XAI_API_KEY.") {
		t.Errorf("models with an empty XAI_API_KEY: %q, want the key path still selected (the variable is present)", emptyKey)
	}
}

// TestGrokProfileSettings_ParseWithoutWarnings checks the configuration the ADR
// says the profile must carry: every key is understood, the folder trust gate
// stays on by default, and an untrusted folder brings no surfaces.
func TestGrokProfileSettings_ParseWithoutWarnings(t *testing.T) {
	g := newGrokScratch(t)
	// The full profile is written by newGrokScratch; extraConfig is appended.
	g.extraConfig = "\n[ui]\npermission_mode = \"ask\"\n"
	g.writeConfig()
	g.projectFiles()

	got := g.inspect()
	if len(got.ConfigWarnings) != 0 {
		t.Errorf("the profile's settings produce config warnings: %+v", got.ConfigWarnings)
	}
	if got.ProjectTrusted {
		t.Fatal("a fresh project reads trusted under the profile settings")
	}
	if len(got.ProjectInstructions) != 0 || got.Permissions.Loaded != 0 {
		t.Errorf("an untrusted project brings surfaces: instructions=%+v permissions=%+v", got.ProjectInstructions, got.Permissions)
	}
	ungated := g.inspect("GROK_FOLDER_TRUST=0")
	if !ungated.ProjectTrusted {
		t.Error("GROK_FOLDER_TRUST=0 did not turn the folder trust gate off")
	}
}
