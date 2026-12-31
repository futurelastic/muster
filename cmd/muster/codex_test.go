package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/codex"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
)

// codexPackageDir is a folder CheckPackage accepts.
func codexPackageDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"codex-package.json": `{"version":"` + codex.PinnedVersion + `"}`,
		"bin/codex-app-server": "x", "bin/codex-code-mode-host": "x", "bin/codex-exec-server": "x"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func codexCfg(dir string) *fileConfig { return &fileConfig{Codex: &codexConfig{Package: dir}} }

// muster #911: the "codex" object turns the runtime on, a relative path stops the
// start and every other check of the file, and an edit asks for a restart.
func TestCodexSetting(t *testing.T) {
	env := testGetenv(map[string]string{"FLEET_RUNTIME": "none"})
	cfg, err := parseConfig("c.json", []byte(`{"principals":[{"name":"a","token":"tok-a","grants":["read"]}],
		"codex":{"package":"`+filepath.ToSlash(t.TempDir())+`"},"defaultRuntime":"codex"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateConfigExtras(cfg, env); err != nil {
		t.Errorf("a whole setting was refused: %v", err)
	}
	for _, dir := range []string{"", "codex"} {
		if err := validateConfigExtras(codexCfg(dir), env); err == nil || !strings.Contains(err.Error(), "codex.package") {
			t.Errorf("package %q: %v", dir, err)
		}
	}
	there := t.TempDir() // absolute on every system, as "/x" is not
	for _, g := range []codexGuardConfig{{}, {Program: "guard"}, {Program: there, Files: []string{"rules"}}} {
		bad := codexCfg(there)
		bad.Codex.Guard = &g
		if err := validateConfigExtras(bad, env); err == nil || !strings.Contains(err.Error(), "codex.guard") {
			t.Errorf("guard %+v: %v", g, err)
		}
	}
	whole, err := parseConfig("c.json", []byte(`{"principals":[{"name":"a","token":"tok-a","grants":["read"]}],
		"codex":{"package":"/package","guard":{"program":"/guard/run","files":["/guard/rules"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if g := whole.codexGuard(); g.Program != "/guard/run" || !reflect.DeepEqual(g.Files, []string{"/guard/rules"}) {
		t.Errorf("the guard reads %+v", g)
	}
	if err := validateConfigExtras(&fileConfig{DefaultRuntime: "codex"}, env); err == nil {
		t.Error("codex is the default runtime of a machine that does not run it")
	}
	if got := restartOnly(&fileConfig{}, cfg); !reflect.DeepEqual(got, []string{"defaultRuntime", "codex"}) {
		t.Errorf("an edit asks for a restart because of %v", got)
	}
	if dir, on := (*fileConfig)(nil).codexPackage(); on || dir != "" {
		t.Error("no config file turns the runtime on")
	}
}

// muster #917: the driver is told which files are the service's own.
func TestCodexDriverConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the runtime is not offered on Windows")
	}
	cfg := codexCfg("/package")
	cfg.Codex.Guard = &codexGuardConfig{Program: "/guard/run"}
	cfg.Codex.Instructions = []string{"/rules.md"}
	got, on := codexDriverConfig(cfg, testGetenv(map[string]string{"FLEET_CONFIG": "muster.json", "FLEET_STATE_DIR": "/state"}))
	if !on || got.Package != "/package" || got.StateDir != "/state" || got.Guard.Program != "/guard/run" ||
		!reflect.DeepEqual(got.Instructions, []string{"/rules.md"}) {
		t.Errorf("the driver is given %+v, %v", got, on)
	}
	abs, err := filepath.Abs("muster.json")
	if err != nil {
		t.Fatal(err)
	}
	if exe := sandbox.SelfLauncher(); exe == "" || !slices.Contains(got.ServiceFiles, exe) || !slices.Contains(got.ServiceFiles, abs) {
		t.Errorf("the service's own files are %q, want %q and %q in it", got.ServiceFiles, exe, abs)
	}
	if _, on := codexDriverConfig(nil, testGetenv(nil)); on {
		t.Error("no config file turns the runtime on")
	}
}

// A link the service was started by says which build runs next, so it counts too.
func TestServiceBinaryNamesTheLinkItWasStartedBy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the runtime is not offered on Windows")
	}
	exe := sandbox.SelfLauncher()
	link := filepath.Join(t.TempDir(), "muster")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	was := os.Args[0]
	t.Cleanup(func() { os.Args[0] = was })
	os.Args[0] = link
	if got := serviceBinary(); !slices.Contains(got, exe) || !slices.Contains(got, link) {
		t.Errorf("the binary is %q", got)
	}
}

// muster #1037: the "codex" object's instruction files are judged by their shape at
// start, as opencode.instructions is.
func TestCodexInstructionsSetting(t *testing.T) {
	env := testGetenv(map[string]string{"FLEET_RUNTIME": "none"})
	// The package must be absolute on every system, as "/x" is not on Windows.
	pkg := t.TempDir()
	abs := filepath.Join(t.TempDir(), "rules.md")
	with := func(paths ...string) *fileConfig {
		cfg := codexCfg(pkg)
		cfg.Codex.Instructions = paths
		return cfg
	}
	for name, tc := range map[string]struct {
		paths []string
		say   string
	}{
		"listed twice": {[]string{abs, abs}, "twice"},
		"relative":     {[]string{"rules.md"}, "absolute"},
		"empty":        {[]string{""}, "empty"},
	} {
		if err := validateConfigExtras(with(tc.paths...), env); err == nil || !strings.Contains(err.Error(), tc.say) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := validateConfigExtras(with(abs), env); err != nil {
		t.Errorf("a whole setting was refused: %v", err)
	}
}

// muster #1037: the runtime.codex.instructions row reads the files the way a create
// does and names the one that cannot be used.
func TestCheckCodexInstructions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the runtime is not offered on Windows")
	}
	dir := t.TempDir()
	rules := filepath.Join(dir, "rules.md")
	if err := os.WriteFile(rules, []byte("be careful"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("  "), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "gone")
	with := func(paths ...string) *fileConfig {
		cfg := codexCfg("/package")
		cfg.Codex.Instructions = paths
		return cfg
	}
	for name, tc := range map[string]struct {
		cfg  *fileConfig
		goos string
		want rowStatus
		say  string
	}{
		"off":     {nil, "linux", statusSkip, "not enabled"},
		"Windows": {with(rules), "windows", statusSkip, "Linux and macOS only"},
		"none":    {with(), "linux", statusPass, "no instruction files"},
		"good":    {with(rules), "linux", statusPass, "can be used"},
		"missing": {with(gone), "linux", statusFail, "cannot be read"},
		"empty":   {with(empty), "linux", statusFail, "empty"},
	} {
		row := checkCodexInstructions(tc.cfg, tc.goos)
		if row.Status != tc.want || !strings.Contains(row.Summary, tc.say) {
			t.Errorf("%s: %+v", name, row)
		}
	}
	if row := checkCodexInstructions(with(gone), "linux"); !strings.Contains(row.Summary, gone) {
		t.Errorf("the row does not name the file it cannot use: %+v", row)
	}
}

func TestCheckCodexRuntime(t *testing.T) {
	good := codexPackageDir(t)
	old := codexPackageDir(t)
	if err := os.WriteFile(filepath.Join(old, "codex-package.json"), []byte(`{"version":"0.179.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		cfg  *fileConfig
		goos string
		want rowStatus
		say  string
	}{
		"off":         {nil, "linux", statusSkip, "not enabled"},
		"Windows":     {codexCfg(good), "windows", statusSkip, "Linux and macOS only"},
		"macOS":       {codexCfg(good), "darwin", statusPass, codex.PinnedVersion},
		"whole":       {codexCfg(good), "linux", statusPass, codex.PinnedVersion},
		"other":       {codexCfg(old), "linux", statusFail, "0.179.0"},
		"not a thing": {codexCfg(t.TempDir()), "linux", statusFail, "not-installed"},
	} {
		row := checkCodexRuntime(tc.cfg, tc.goos)
		if row.Status != tc.want || !strings.Contains(row.Summary, tc.say) {
			t.Errorf("%s: %+v", name, row)
		}
		if strings.Contains(row.Summary+row.Detail, os.TempDir()) {
			t.Errorf("%s names a path: %+v", name, row)
		}
	}
}

// muster #902.
func TestCheckCodexGuardAndSandbox(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the runtime is not offered on Windows")
	}
	guard := filepath.Join(t.TempDir(), "guard")
	if err := os.WriteFile(guard, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	with := func(program string) *fileConfig {
		cfg := codexCfg("/package")
		cfg.Codex.Guard = &codexGuardConfig{Program: program}
		return cfg
	}
	for name, tc := range map[string]struct {
		cfg  *fileConfig
		goos string
		want rowStatus
		say  string
	}{
		"off":     {nil, "linux", statusSkip, "not enabled"},
		"Windows": {with(guard), "windows", statusSkip, "Linux and macOS only"},
		"macOS":   {with(guard), "darwin", statusPass, "guard"},
		"none":    {codexCfg("/package"), "linux", statusFail, "no guard is configured"},
		"missing": {with(guard + "-not-there"), "linux", statusFail, "missing"},
		"there":   {with(guard), "linux", statusPass, "guard"},
	} {
		if row := checkCodexGuard(tc.cfg, tc.goos); row.Status != tc.want || !strings.Contains(row.Summary, tc.say) || strings.Contains(row.Summary, os.TempDir()) {
			t.Errorf("guard, %s: %+v", name, row)
		}
	}

	asked := 0
	fine := func() string { asked++; return "" }
	host := func(rep sandbox.HostReport) func() *sandbox.HostReport {
		return func() *sandbox.HostReport { asked++; return &rep }
	}
	can := host(sandbox.HostReport{Support: &fleet.SandboxSupport{Mechanism: "m"}})
	cannot := host(sandbox.HostReport{Reason: "no Landlock"})
	if row := checkCodexSandbox(nil, "linux", can, fine); row.Status != statusSkip {
		t.Errorf("sandbox, off: %+v", row)
	}
	if row := checkCodexSandbox(with(guard), "windows", can, fine); row.Status != statusSkip {
		t.Errorf("sandbox, Windows: %+v", row)
	}
	if asked != 0 {
		t.Error("the host was measured for a runtime that is off")
	}
	for _, goos := range []string{"linux", "darwin"} {
		if row := checkCodexSandbox(with(guard), goos, can, fine); row.Status != statusPass {
			t.Errorf("sandbox, there, %s: %+v", goos, row)
		}
		row := checkCodexSandbox(with(guard), goos, can, func() string { return "no label" })
		if row.Status != statusFail || row.Detail != "no label" {
			t.Errorf("sandbox, there on a system that cannot show an end, %s: %+v", goos, row)
		}
	}
	if row := checkCodexSandbox(with(guard), "linux", cannot, fine); row.Status != statusFail || row.Detail != "no Landlock" {
		t.Errorf("sandbox, not there: %+v", row)
	}
}

func TestCheckCodexSeats(t *testing.T) {
	const a, b, c = "00000000000000000000000000000001", "00000000000000000000000000000002", "00000000000000000000000000000003"
	cfg := codexCfg(t.TempDir())
	if row := checkCodexSeats(nil, t.TempDir()); row.Status != statusSkip {
		t.Errorf("off: %+v", row)
	}
	if row := checkCodexSeats(cfg, ""); row.Status != statusFail {
		t.Errorf("no state directory: %+v", row)
	}
	state := t.TempDir()
	if row := checkCodexSeats(cfg, state); row.Status != statusPass {
		t.Errorf("never started: %+v", row)
	}
	if entries, _ := os.ReadDir(state); len(entries) != 0 {
		t.Error("the doctor made something")
	}
	if err := os.MkdirAll(filepath.Join(state, "codex", "seats", a), 0o700); err != nil {
		t.Fatal(err)
	}
	if row := checkCodexSeats(cfg, state); row.Status != statusFail || !strings.Contains(row.Summary, "no register") {
		t.Errorf("register lost: %+v", row)
	}
	raw, _ := json.Marshal(map[string]any{"version": 1, "salt": "x",
		"accounts": []any{map[string]any{"id": "acc", "address": "one@example.test"}},
		"seats": []any{map[string]any{"id": a, "account": "acc", "state": "not-settled", "holder": "s"},
			map[string]any{"id": b, "account": "acc", "state": "sign-in-required"}}})
	register := filepath.Join(state, "codex", "register.json")
	if err := os.WriteFile(register, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	row := checkCodexSeats(cfg, state)
	if row.Status != statusWarn || !strings.Contains(row.Detail, a) || !strings.Contains(row.Detail, "signing in again") {
		t.Errorf("two seats to look at: %+v", row)
	}
	if strings.Contains(row.Summary+row.Detail, "example.test") {
		t.Errorf("the row names an address: %+v", row)
	}
	if !strings.Contains(row.Detail, "tries again when it starts: "+a) || strings.Contains(row.Detail, "until this machine starts again") {
		t.Errorf("a seat the service tries again: %+v", row)
	}
	// One whose session may have left something running waits for a reboot (muster #917).
	if boot, err := keeper.BootID(); err == nil {
		kept, _ := json.Marshal(map[string]any{"version": 1, "salt": "x",
			"accounts": []any{map[string]any{"id": "acc", "address": "one@example.test"}},
			"seats": []any{map[string]any{"id": a, "account": "acc", "state": "not-settled", "holder": "s", "tree": "kept", "boot": boot},
				map[string]any{"id": b, "account": "acc", "state": "not-settled", "holder": "r", "tree": "kept", "boot": "another"},
				// On macOS the system can be asked again (muster #906).
				map[string]any{"id": c, "account": "acc", "state": "not-settled", "holder": "q", "tree": "kept", "boot": boot, "label": "l"}}})
		if err := os.WriteFile(register, kept, 0o600); err != nil {
			t.Fatal(err)
		}
		row := checkCodexSeats(cfg, state)
		_, after, _ := strings.Cut(row.Detail, "until this machine starts again")
		if row.Status != statusWarn || !strings.Contains(after, a) || strings.Contains(after, b) || strings.Contains(after, c) || !strings.Contains(row.Detail, "tries again when it starts: "+b+", "+c) {
			t.Errorf("a seat kept in this boot and one of another: %+v", row)
		}
	}
	if err := os.WriteFile(register, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if row := checkCodexSeats(cfg, state); row.Status != statusFail {
		t.Errorf("register damaged: %+v", row)
	}
}

// muster #1038: codex.mcp is the operator's tool servers for codex sessions, read by
// the driver's own parser at start, so the start, doctor and reload agree.
func TestValidateConfig_CodexToolServers(t *testing.T) {
	env := testGetenv(map[string]string{"FLEET_RUNTIME": "none"})
	pkg := filepath.Join(t.TempDir(), "codex")
	exe := filepath.Join(t.TempDir(), "cards")
	load := func(mcp string) *fileConfig {
		t.Helper()
		cfg, err := parseConfig("c.json", []byte(`{"principals":[{"name":"a","token":"tok-a","grants":["read"]}],
			"codex":{"package":`+quoteJSON(pkg)+`,"mcp":`+mcp+`}}`))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	valid := `{"cards":{"type":"local","command":[` + quoteJSON(exe) + `],"environment":{"CARDS_KEY":"{env:CARDS_KEY}"}},` +
		`"issues":{"type":"remote","url":"https://tools.example/mcp","headers":{"Authorization":"Bearer {env:ISSUES_TOKEN}"}}}`
	if err := validateConfigExtras(load(valid), env); err != nil {
		t.Errorf("a whole setting was refused: %v", err)
	}
	if err := validateConfigExtras(load(`{}`), env); err != nil {
		t.Errorf("an empty object was refused: %v", err)
	}
	for name, tc := range map[string]struct{ mcp, say string }{
		"not an object":        {`[]`, `codex.mcp`},
		"unknown type":         {`{"cards":{"type":"sse"}}`, `codex.mcp "cards": "type"`},
		"permission key":       {`{"cards":{"type":"local","command":[` + quoteJSON(exe) + `],"permission":{}}}`, `"permission" is not accepted`},
		"literal header":       {`{"issues":{"type":"remote","url":"https://x.example/mcp","headers":{"Authorization":"Bearer abc123"}}}`, `"headers" "Authorization" is not a reference`},
		"relative executable":  {`{"cards":{"type":"local","command":["cards"]}}`, `"command"[0]`},
		"markers refused":      {`{"cards":{"type":"local","command":[` + quoteJSON(exe) + `],"appliesTo":{"markers":["m"]}}}`, `"markers" is not accepted here`},
		"muster-sessions name": {`{"muster-sessions-x":{"type":"local","command":[` + quoteJSON(exe) + `]}}`, `muster-sessions or muster_sessions`},
		"muster_sessions name": {`{"muster_sessions_x":{"type":"local","command":[` + quoteJSON(exe) + `]}}`, `muster-sessions or muster_sessions`},
		"codex_apps name":      {`{"codex_apps":{"type":"local","command":[` + quoteJSON(exe) + `]}}`, `belongs to Codex`},
		"double underscore":    {`{"a__b":{"type":"local","command":[` + quoteJSON(exe) + `]}}`, `may not contain __`},
		"long name":            {`{"` + strings.Repeat("a", 33) + `":{"type":"local","command":[` + quoteJSON(exe) + `]}}`, `1 to 32`},
		"timeout too long":     {`{"cards":{"type":"local","command":[` + quoteJSON(exe) + `],"timeout":20001}}`, `"timeout"`},
	} {
		t.Run(name, func(t *testing.T) {
			err := validateConfigExtras(load(tc.mcp), env)
			if err == nil || !strings.Contains(err.Error(), tc.say) {
				t.Errorf("validateConfigExtras = %v, want %q", err, tc.say)
			}
			if strings.Contains(errString(err), "abc123") {
				t.Errorf("the refusal quotes a credential: %v", err)
			}
		})
	}
}

// TestDoctor_CodexToolServers is the runtime.codex.mcp row: it names servers, never
// values, and reports a bad setting as a failure.
func TestDoctor_CodexToolServers(t *testing.T) {
	with := func(raw string) *fileConfig {
		return &fileConfig{Codex: &codexConfig{MCP: json.RawMessage(raw)}}
	}
	exe, _ := json.Marshal(filepath.Join(t.TempDir(), "cards"))
	good := `{"cards":{"type":"local","command":[` + string(exe) + `],"environment":{"K":"{env:K}"}},"issues":{"type":"remote","url":"https://tools.example/mcp","headers":{"Authorization":"Bearer {env:T}"}}}`
	row := checkCodexMCP(with(good), false)
	if row.ID != "runtime.codex.mcp" || row.Status != statusPass || !strings.Contains(row.Summary, "2 operator tool server(s)") ||
		!strings.Contains(row.Summary, "cards") || !strings.Contains(row.Summary, "issues") {
		t.Errorf("row = %+v", row)
	}
	if row := checkCodexMCP(&fileConfig{Codex: &codexConfig{}}, false); row.Status != statusPass || !strings.Contains(row.Summary, "no operator tool servers") {
		t.Errorf("no servers row = %+v", row)
	}
	if row := checkCodexMCP(nil, false); row.Status != statusPass || !strings.Contains(row.Summary, "no operator tool servers") {
		t.Errorf("no config row = %+v", row)
	}
	if row := checkCodexMCP(with(good), true); row.Status != statusSkip {
		t.Errorf("config failed row = %+v", row)
	}
	bad := `{"cards":{"type":"local","command":[` + string(exe) + `],"environment":{"K":"literal-secret-value"}}}`
	row = checkCodexMCP(with(bad), false)
	if row.Status != statusFail || !strings.Contains(row.Summary, "codex.mcp") || strings.Contains(row.Summary, "literal-secret-value") {
		t.Errorf("bad setting row = %+v", row)
	}
	if !slices.Contains(row.Refs, 1038) {
		t.Errorf("row refs = %v", row.Refs)
	}
}

// quoteJSON is a JSON string for a setting built as text.
func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
