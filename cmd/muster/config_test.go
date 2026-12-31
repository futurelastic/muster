package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// #47: trustRoots is a plain, optional field on the same file principals and
// peers already live in — this asserts it round-trips and that a config
// with no trustRoots at all (the common case, and every config that existed
// before #47) still loads exactly as it did.
func TestLoadConfigReadsTrustRoots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{
		"principals": [{"name": "op", "token": "tok", "grants": ["read"]}],
		"trustRoots": ["/Users/someone/workspace", "/Users/someone/tools"]
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/Users/someone/workspace", "/Users/someone/tools"}
	if len(cfg.TrustRoots) != len(want) {
		t.Fatalf("TrustRoots = %v, want %v", cfg.TrustRoots, want)
	}
	for i, w := range want {
		if cfg.TrustRoots[i] != w {
			t.Errorf("TrustRoots[%d] = %q, want %q", i, cfg.TrustRoots[i], w)
		}
	}
}

func TestLoadConfigWithoutTrustRootsLeavesItEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TrustRoots) != 0 {
		t.Errorf("TrustRoots = %v, want empty", cfg.TrustRoots)
	}
}

// muster issue #60: defaultRuntime is a plain, optional field on the
// same file trustRoots lives on, and round-trips the same way.
func TestLoadConfigReadsDefaultRuntime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{
		"principals": [{"name": "op", "token": "tok", "grants": ["read"]}],
		"defaultRuntime": "tmux"
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultRuntime != "tmux" {
		t.Errorf("DefaultRuntime = %q, want %q", cfg.DefaultRuntime, "tmux")
	}
}

func TestLoadConfigWithoutDefaultRuntimeLeavesItEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultRuntime != "" {
		t.Errorf("DefaultRuntime = %q, want empty — absent means the older behaviour", cfg.DefaultRuntime)
	}
}

// muster #130: maxInputBytes is a plain, optional field on the same
// file defaultRuntime already lives on, and round-trips the same way.
func TestLoadConfigReadsMaxInputBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{
		"principals": [{"name": "op", "token": "tok", "grants": ["read"]}],
		"maxInputBytes": 4096
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxInputBytes != 4096 {
		t.Errorf("MaxInputBytes = %d, want 4096", cfg.MaxInputBytes)
	}
}

func TestLoadConfigWithoutMaxInputBytesLeavesItZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxInputBytes != 0 {
		t.Errorf("MaxInputBytes = %d, want 0 — absent means the shipped default applies unchanged (#130)", cfg.MaxInputBytes)
	}
}

// muster #272/#275: gateRemoteControlInput is an optional boolean whose ABSENCE
// means on — #272 shipped it off for one release and #275 flipped the default.
// Only an explicit false is the opt-out, so the file's three states must stay
// apart: a plain bool with omitempty would read "absent" and "false" as one.
func TestLoadConfigReadsGateRemoteControlInput(t *testing.T) {
	for body, want := range map[string]bool{
		`{"principals": [{"name": "op", "token": "tok"}], "gateRemoteControlInput": true}`:  true,
		`{"principals": [{"name": "op", "token": "tok"}], "gateRemoteControlInput": false}`: false,
		`{"principals": [{"name": "op", "token": "tok"}]}`:                                  true,
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.gatesRemoteControlInput(); got != want {
			t.Errorf("%s: gatesRemoteControlInput = %v, want %v", body, got, want)
		}
	}
}

// #275: a machine with no config file at all is the same default — on. main
// passes a nil *fileConfig for "no file", and the old `cfgFile != nil && ...`
// check read that as off.
func TestNoConfigFileGatesRemoteControlInput(t *testing.T) {
	var none *fileConfig
	if !none.gatesRemoteControlInput() {
		t.Error("a nil config (no config file) must gate /rc and /remote-control: the default is on (#275)")
	}
}

// #275: the option main hands the tmux driver follows the same three states,
// and a missing file is on. An off gate hands the driver nothing — its own zero
// value is off.
func TestRemoteControlInputGateOptions(t *testing.T) {
	off, on := false, true
	for _, tc := range []struct {
		name string
		cfg  *fileConfig
		want int // options handed to the driver
	}{
		{"no config file", nil, 1},
		{"key absent", &fileConfig{}, 1},
		{"explicit true", &fileConfig{GateRemoteControlInput: &on}, 1},
		{"explicit false opts out", &fileConfig{GateRemoteControlInput: &off}, 0},
	} {
		if got := len(remoteControlInputGateOptions(tc.cfg)); got != tc.want {
			t.Errorf("%s: %d options, want %d", tc.name, got, tc.want)
		}
	}
}

// muster issue #94: sessionEnv is a plain, optional field on the same
// file trustRoots and defaultRuntime already live on, and round-trips the
// same way — including appliesTo, which is itself optional within an entry.
func TestLoadConfigReadsSessionEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{
		"principals": [{"name": "op", "token": "tok", "grants": ["read"]}],
		"sessionEnv": [
			{"name": "FLEET_IDENTITY", "fromFile": "/etc/fleet/identity", "required": true,
			 "appliesTo": {"runtimes": ["opencode"], "agents": ["sid"], "markers": ["filing"]}},
			{"name": "FLEET_NICE_TO_HAVE", "fromFile": "/etc/fleet/optional"}
		]
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.SessionEnv) != 2 {
		t.Fatalf("SessionEnv = %v, want 2 entries", cfg.SessionEnv)
	}

	entries := cfg.sessionEnv()
	if len(entries) != 2 {
		t.Fatalf("sessionEnv() = %v, want 2 entries", entries)
	}

	first := entries[0]
	if first.Name != "FLEET_IDENTITY" || first.FromFile != "/etc/fleet/identity" || !first.Required {
		t.Errorf("first entry = %+v, want the required identity entry", first)
	}
	if len(first.AppliesTo.Runtimes) != 1 || first.AppliesTo.Runtimes[0] != "opencode" {
		t.Errorf("first entry AppliesTo.Runtimes = %v, want [\"opencode\"]", first.AppliesTo.Runtimes)
	}
	if len(first.AppliesTo.Agents) != 1 || first.AppliesTo.Agents[0] != "sid" {
		t.Errorf("first entry AppliesTo.Agents = %v, want [\"sid\"]", first.AppliesTo.Agents)
	}
	if len(first.AppliesTo.Markers) != 1 || first.AppliesTo.Markers[0] != "filing" {
		t.Errorf("first entry AppliesTo.Markers = %v, want [\"filing\"]", first.AppliesTo.Markers)
	}

	second := entries[1]
	if second.Name != "FLEET_NICE_TO_HAVE" || second.Required {
		t.Errorf("second entry = %+v, want a non-required entry with the default appliesTo (matches everything)", second)
	}
	if len(second.AppliesTo.Runtimes) != 0 || len(second.AppliesTo.Agents) != 0 || len(second.AppliesTo.Markers) != 0 {
		t.Errorf("second entry AppliesTo = %+v, want the zero value — no appliesTo block was given", second.AppliesTo)
	}
}

func TestLoadConfigWithoutSessionEnvLeavesItEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.SessionEnv) != 0 {
		t.Errorf("SessionEnv = %v, want empty", cfg.SessionEnv)
	}
	if entries := cfg.sessionEnv(); entries != nil {
		t.Errorf("sessionEnv() = %v, want nil so WithSessionEnv's off-by-default check "+
			"(len == 0) still sees an unconfigured driver", entries)
	}
}

// muster #396: opencode.agents is an optional object on the same file, and reads
// as "none" through the accessor whether the object, the key or the file is absent.
func TestLoadConfigReadsOpencodeAgents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}], "opencode": {"agents": "/etc/fleet/opencode-agents.json"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.operatorAgentsFile(); got != "/etc/fleet/opencode-agents.json" {
		t.Errorf("operatorAgentsFile() = %q, want the configured path", got)
	}

	if err := os.WriteFile(path, []byte(`{"principals": [{"name": "op", "token": "tok"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.operatorAgentsFile(); got != "" {
		t.Errorf("operatorAgentsFile() = %q with no opencode object, want none", got)
	}
	var none *fileConfig
	if got := none.operatorAgentsFile(); got != "" {
		t.Errorf("operatorAgentsFile() on no config file = %q, want none", got)
	}
}

// muster #400: the models object is read per runtime id, safe on no file, and an
// unknown key beside it still fails the load (DisallowUnknownFields).
func TestLoadConfigReadsDeclaredModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}], "models": {"claude-code-tmux": ["opus", "sonnet"]}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.declaredModels("claude-code-tmux"); len(got) != 2 || got[0] != "opus" || got[1] != "sonnet" {
		t.Errorf("declaredModels = %v, want the configured two", got)
	}
	if got := cfg.declaredModels("opencode"); got != nil {
		t.Errorf("declaredModels(opencode) = %v, want none", got)
	}
	var none *fileConfig
	if got := none.declaredModels("claude-code-tmux"); got != nil {
		t.Errorf("declaredModels on no config file = %v, want none", got)
	}
}

// A typo inside the opencode object fails the load, like one inside a sessionEnv
// entry: an `agent` that should have been `agents` must not silently define none.
func TestLoadConfigRejectsATypoInsideTheOpencodeObject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}], "opencode": {"agent": "/etc/fleet/a.json"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("loadConfig accepted an unknown field inside opencode")
	}
}

// muster #504: opencode.instructions is a list of paths on the same object, and
// reads as "none" through the accessor whether the list, the object or the file is
// absent.
func TestLoadConfigReadsOpencodeInstructions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}],
  "opencode": {"agents": "/etc/fleet/a.json", "instructions": ["/etc/fleet/rules.md", "/etc/fleet/more.md"]}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.operatorInstructionFiles(); len(got) != 2 || got[0] != "/etc/fleet/rules.md" || got[1] != "/etc/fleet/more.md" {
		t.Errorf("operatorInstructionFiles() = %v, want the two configured paths, in order", got)
	}
	if got := cfg.operatorAgentsFile(); got != "/etc/fleet/a.json" {
		t.Errorf("operatorAgentsFile() = %q, want it unchanged beside the instruction files", got)
	}

	if err := os.WriteFile(path, []byte(`{"principals": [{"name": "op", "token": "tok"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.operatorInstructionFiles(); len(got) != 0 {
		t.Errorf("operatorInstructionFiles() = %v with no opencode object, want none", got)
	}
	var none *fileConfig
	if got := none.operatorInstructionFiles(); len(got) != 0 {
		t.Errorf("operatorInstructionFiles() on no config file = %v, want none", got)
	}
}

// muster #1037: codex.instructions is a list of paths on the codex object, and reads
// as "none" through the accessor whether the list, the object or the file is absent.
func TestLoadConfigReadsCodexInstructions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}],
  "codex": {"package": "/package", "instructions": ["/etc/fleet/rules.md", "/etc/fleet/more.md"]}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.codexInstructions(); len(got) != 2 || got[0] != "/etc/fleet/rules.md" || got[1] != "/etc/fleet/more.md" {
		t.Errorf("codexInstructions() = %v, want the two configured paths, in order", got)
	}
	if dir, on := cfg.codexPackage(); !on || dir != "/package" {
		t.Errorf("codexPackage() = %q, %v, want it unchanged beside the instruction files", dir, on)
	}

	if err := os.WriteFile(path, []byte(`{"principals": [{"name": "op", "token": "tok"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.codexInstructions(); len(got) != 0 {
		t.Errorf("codexInstructions() = %v with no codex object, want none", got)
	}
	var none *fileConfig
	if got := none.codexInstructions(); len(got) != 0 {
		t.Errorf("codexInstructions() on no config file = %v, want none", got)
	}
}

// A path given as one string where the list is expected fails the load: a single
// file must not silently define none.
func TestLoadConfigRejectsInstructionsThatAreNotAList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}], "opencode": {"instructions": "/etc/fleet/rules.md"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("loadConfig accepted a string where the list of instruction files belongs")
	}
}

// The loader's DisallowUnknownFields (muster issue #94's finding 1: the
// code ships before the config entry, never the reverse) must keep applying
// inside a sessionEnv entry, not just at the top level — a typo here is
// exactly the kind of mistake that should fail the daemon at startup rather
// than silently produce an entry with a zero-value field.
func TestLoadConfigRejectsATypoInsideASessionEnvEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{
		"principals": [{"name": "op", "token": "tok"}],
		"sessionEnv": [{"nam": "FLEET_IDENTITY", "fromFile": "/etc/fleet/identity"}]
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("a misspelled field inside a sessionEnv entry was accepted silently")
	}
}

func TestTrustSeedIntervalDefaultsAndValidates(t *testing.T) {
	t.Setenv("FLEET_TRUST_SEED_INTERVAL", "")
	if got := trustSeedInterval(); got != 2*time.Minute {
		t.Errorf("default = %s, want 2m", got)
	}

	t.Setenv("FLEET_TRUST_SEED_INTERVAL", "30s")
	if got := trustSeedInterval(); got != 30*time.Second {
		t.Errorf("30s = %s, want 30s", got)
	}

	// An invalid or non-positive value falls back to the default rather
	// than producing a zero or negative ticker interval, which
	// time.NewTicker panics on.
	for _, bad := range []string{"not-a-duration", "-5m", "0s"} {
		t.Setenv("FLEET_TRUST_SEED_INTERVAL", bad)
		if got := trustSeedInterval(); got != 2*time.Minute {
			t.Errorf("bad value %q = %s, want the 2m default", bad, got)
		}
	}
}

// muster #95: main.go's FLEET_TOKEN gate is only safe to relax for a
// missing token when loadConfig's own guards are trustworthy — an
// unreadable file, a malformed one, and a file naming no principals must
// all still refuse to load, exactly as before. These three had no direct
// test; the pipeline this issue touches is only as sound as they are, so
// pin all three here rather than trust that main.go's log.Fatal on any
// loadConfig error was ever exercised.
func TestLoadConfigRejectsAnUnreadableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.json")
	if _, err := loadConfig(path); err == nil {
		t.Fatal("a config path that does not exist was accepted silently")
	}
}

func TestLoadConfigRejectsMalformedJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}` // truncated, no closing brackets
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("malformed JSON was accepted silently")
	}
}

// This is the guard that decides whether an "empty-principal-table" startup
// is even reachable: loadConfig refuses it outright, so main.go's
// requireToken(cfgFile) can safely read cfgFile != nil as "a validated,
// non-empty table" rather than having to re-check emptiness itself.
func TestLoadConfigRejectsAnEmptyPrincipalTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": []}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("a config naming no principals was accepted silently")
	}
}

// muster #98: selfCredential is what lets a table-only deployment give
// its own outbound peer identity a credential — Service.peerRequest already
// names that identity "system:"+self, so the table only needs to carry a
// principal by that exact name.
func TestSelfCredentialFindsTheMatchingPrincipal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [
		{"name": "op", "token": "op-tok"},
		{"name": "system:machine-a", "token": "self-tok"}
	]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	tok, ok := cfg.selfCredential("machine-a")
	if !ok || tok != "self-tok" {
		t.Errorf("selfCredential(\"machine-a\") = (%q, %v), want (\"self-tok\", true)", tok, ok)
	}
}

// No principal named for this machine's own system identity is "nothing
// configured", not an error — main.go's peerCredential must be free to fall
// through to an empty credential (fail closed) rather than treat this as a
// malformed table. Also covers the "no principals at all for this identity,
// but the table names OTHER principals" case, which is the one an operator
// who has never heard of #98 will actually have.
func TestSelfCredentialWithNoMatchingPrincipalIsNotFound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "op-tok"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if tok, ok := cfg.selfCredential("machine-a"); ok || tok != "" {
		t.Errorf("selfCredential(\"machine-a\") = (%q, %v), want (\"\", false) — no principal names this machine's system identity", tok, ok)
	}
	// A different machine's identity must not match either — this is a
	// per-machine name, not a wildcard.
	if tok, ok := cfg.selfCredential("machine-b"); ok || tok != "" {
		t.Errorf("selfCredential(\"machine-b\") = (%q, %v), want (\"\", false)", tok, ok)
	}
}

func TestLoadConfigRejectsAPrincipalMissingATokenOrName(t *testing.T) {
	cases := []string{
		`{"principals": [{"name": "op"}]}`,
		`{"principals": [{"token": "tok"}]}`,
	}
	for _, body := range cases {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil {
			t.Errorf("body %s: a principal missing a name or token was accepted silently", body)
		}
	}
}

// #294: appliesTo.runtimes is checked at startup against the ids this build
// can register — the same call main.go and `muster doctor` make — so a typo is
// a message an operator reads once, and an optional runtime that is merely
// switched off on this machine is not.
func TestSessionEnvRuntimeIdsAreCheckedAgainstTheBuildsKnownSet(t *testing.T) {
	// Absolute on this host (#386): Validate judges fromFile by filepath.IsAbs,
	// so a literal "/etc/..." is relative on Windows, where this test runs too.
	tokenFile, err := json.Marshal(filepath.Join(t.TempDir(), "token"))
	if err != nil {
		t.Fatal(err)
	}
	load := func(runtimes string) []sessionenv.Entry {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.json")
		body := `{"principals": [{"name": "op", "token": "tok", "grants": ["read"]}],
			"sessionEnv": [{"name": "TOKEN", "fromFile": ` + string(tokenFile) + `, "required": true,
				"appliesTo": {"runtimes": ` + runtimes + `}}]}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.sessionEnv()
	}

	known := knownRuntimeIDs()
	for _, id := range known {
		if err := sessionenv.Validate(load(`["`+string(id)+`"]`), known); err != nil {
			t.Errorf("registered runtime id %q refused: %v", id, err)
		}
	}
	err = sessionenv.Validate(load(`["opencod"]`), known)
	if err == nil {
		t.Fatal("a misspelled runtime id was accepted at startup")
	}
	if !strings.Contains(err.Error(), `"opencod"`) {
		t.Errorf("error = %v, want it to name the offending id", err)
	}
	if !strings.Contains(err.Error(), "opencode") {
		t.Errorf("error = %v, want it to list the ids that would have been accepted", err)
	}
}

// #326: the wire shape carries fromSession through to the entry, and the shared
// validator names the entry when the one-source rule is broken.
func TestSessionEnvFromSessionIsLoadedAndOneSourceIsEnforced(t *testing.T) {
	load := func(entry string) []sessionenv.Entry {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.json")
		body := `{"principals": [{"name": "op", "token": "tok", "grants": ["read"]}], "sessionEnv": [` + entry + `]}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.sessionEnv()
	}
	known := knownRuntimeIDs()

	good := load(`{"name": "SESSION_REF", "fromSession": "ref", "required": true}`)
	if len(good) != 1 || good[0].FromSession != "ref" || good[0].FromFile != "" {
		t.Fatalf("entry = %+v, want FromSession ref and no FromFile", good)
	}
	if err := sessionenv.Validate(good, known); err != nil {
		t.Errorf("a fromSession entry was refused: %v", err)
	}
	for name, entry := range map[string]string{
		"both":    `{"name": "X", "fromSession": "id", "fromFile": "/etc/x"}`,
		"neither": `{"name": "X"}`,
	} {
		err := sessionenv.Validate(load(entry), known)
		if err == nil || !strings.Contains(err.Error(), `"X"`) {
			t.Errorf("%s: err = %v, want a startup refusal naming the entry", name, err)
		}
	}
}

// #395: a principal can be pinned to this machine with "scope": "local". The
// field only narrows, so absent and "fleet" load as the unrestricted principal
// every config written before it describes, and a misspelling is an error at
// load rather than a restriction silently not applied.
func TestLoadConfigReadsAPrincipalScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [
		{"name": "ui", "token": "t1", "grants": ["read"], "scope": "local"},
		{"name": "ops", "token": "t2", "grants": ["read"], "scope": "fleet"},
		{"name": "old", "token": "t3", "grants": ["read"]}
	]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := cfg.principals()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"ui": true, "ops": false, "old": false}
	for _, p := range ps {
		if p.LocalOnly() != want[p.Name] {
			t.Errorf("principal %s: LocalOnly = %v, want %v", p.Name, p.LocalOnly(), want[p.Name])
		}
	}
}

func TestLoadConfigRejectsAMisspelledPrincipalScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "ui", "token": "t", "grants": ["read"], "scope": "locla"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadConfig(path)
	if err == nil || !strings.Contains(err.Error(), `scope "locla"`) || !strings.Contains(err.Error(), `"ui"`) {
		t.Errorf("loadConfig error = %v, want one naming the principal and the bad scope", err)
	}
}

// muster #450: profilingEndpoint is off unless the file says true, and an absent
// key must not read as on.
func TestLoadConfigReadsProfilingEndpoint(t *testing.T) {
	for body, want := range map[string]bool{
		`{"principals": [{"name": "op", "token": "tok"}], "profilingEndpoint": true}`:  true,
		`{"principals": [{"name": "op", "token": "tok"}], "profilingEndpoint": false}`: false,
		`{"principals": [{"name": "op", "token": "tok"}]}`:                             false,
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ProfilingEndpoint != want {
			t.Errorf("%s: ProfilingEndpoint = %v, want %v", body, cfg.ProfilingEndpoint, want)
		}
	}
}

// And the debug grant is one a config can name, like any other.
func TestConfigCanGrantDebug(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok", "grants": ["debug"]}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := cfg.principals()
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || !ps[0].Allows(service.GrantDebug) {
		t.Errorf("principals = %+v, want op holding debug", ps)
	}
}

// And the credentials grant (muster #498), which is the one an operator writes
// down by hand and nothing else supplies.
func TestConfigCanGrantCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok", "grants": ["credentials"]}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := cfg.principals()
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || !ps[0].Allows(service.GrantCredentials) {
		t.Errorf("principals = %+v, want op holding credentials", ps)
	}
}

// muster #441: refuseRecordReads is off unless the file says true, and an absent
// key must not read as on.
func TestLoadConfigReadsRefuseRecordReads(t *testing.T) {
	for body, want := range map[string]bool{
		`{"principals": [{"name": "op", "token": "tok"}], "refuseRecordReads": true}`:  true,
		`{"principals": [{"name": "op", "token": "tok"}], "refuseRecordReads": false}`: false,
		`{"principals": [{"name": "op", "token": "tok"}]}`:                             false,
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.RefuseRecordReads != want {
			t.Errorf("%s: RefuseRecordReads = %v, want %v", body, cfg.RefuseRecordReads, want)
		}
	}
}

// And the record grant is one a config can name, like any other.
func TestConfigCanGrantRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok", "grants": ["record"]}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := cfg.principals()
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || !ps[0].Allows(service.GrantRecord) || ps[0].Allows(service.GrantSend) {
		t.Fatalf("principals = %+v, want one holding record and not send", ps)
	}
}

// muster #466: opencode.mcp is the operator's tool servers on the same object. The
// setting stays raw (the driver owns its shape) and compact, so a reformatted file
// reads as the same setting; the accessor reads as "none" whether the key, the
// object or the file is absent.
func TestLoadConfigReadsOpencodeToolServers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}],
  "opencode": {"instructions": ["/etc/fleet/rules.md"],
    "mcp": {
      "cards": {"type": "local", "command": ["/usr/local/bin/cards"],
                "appliesTo": {"agents": ["reviewer"]}}
    }}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"cards":{"type":"local","command":["/usr/local/bin/cards"],"appliesTo":{"agents":["reviewer"]}}}`
	if got := string(cfg.operatorToolServers()); got != want {
		t.Errorf("operatorToolServers() = %s, want the setting compacted: %s", got, want)
	}
	if got := cfg.operatorInstructionFiles(); len(got) != 1 {
		t.Errorf("operatorInstructionFiles() = %v, want it unchanged beside the tool servers", got)
	}

	if err := os.WriteFile(path, []byte(`{"principals": [{"name": "op", "token": "tok"}], "opencode": {}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.operatorToolServers(); len(got) != 0 {
		t.Errorf("operatorToolServers() = %s with no mcp key, want none", got)
	}
	var none *fileConfig
	if got := none.operatorToolServers(); len(got) != 0 {
		t.Errorf("operatorToolServers() on no config file = %s, want none", got)
	}
}

// muster #631: opencode.plugins stays raw and compact like opencode.mcp.
func TestLoadConfigReadsOpencodePlugins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [{"name": "op", "token": "tok"}],
  "opencode": {"plugins": {
      "guard": "/etc/fleet/guard.js"
  }}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(cfg.operatorPlugins()), `{"guard":"/etc/fleet/guard.js"}`; got != want {
		t.Errorf("operatorPlugins() = %s, want the setting compacted: %s", got, want)
	}
	var none *fileConfig
	if got := none.operatorPlugins(); len(got) != 0 {
		t.Errorf("operatorPlugins() on no config file = %s, want none", got)
	}
}

func TestValidateEffortsConfig(t *testing.T) {
	if err := validateEffortsConfig(nil); err != nil {
		t.Fatalf("no efforts: %v", err)
	}
	if err := validateEffortsConfig(map[string][]string{"claude-code-tmux": {"low", "high"}}); err != nil {
		t.Fatalf("a plain list: %v", err)
	}
	for name, in := range map[string]map[string][]string{
		"another runtime": {"opencode": {"low"}},
		"unknown runtime": {"nope": {"low"}},
		"space":           {"claude-code-tmux": {"very high"}},
		"newline":         {"claude-code-tmux": {"low\n/clear"}},
		"leading slash":   {"claude-code-tmux": {"/clear"}},
		"empty":           {"claude-code-tmux": {""}},
		"repeat":          {"claude-code-tmux": {"low", "low"}},
	} {
		if err := validateEffortsConfig(in); err == nil {
			t.Errorf("%s: accepted, want refused", name)
		}
	}
}

// muster #612: a principal says what it is, so a session it opens can say what
// opened it.
func TestLoadConfigReadsAPrincipalKind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"principals": [
		{"name": "bot", "token": "t1", "grants": ["read"], "kind": "service"},
		{"name": "chat", "token": "t2", "grants": ["read"], "kind": "channel"},
		{"name": "old", "token": "t3", "grants": ["read"]}
	]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := cfg.principals()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"bot": "service", "chat": "channel", "old": ""}
	for _, p := range ps {
		if p.Kind != want[p.Name] {
			t.Errorf("principal %s: kind = %q, want %q", p.Name, p.Kind, want[p.Name])
		}
	}
}

// A person and a session are proven per request; a config cannot declare one.
func TestPrincipalKind_RefusesUnknownAndPerson(t *testing.T) {
	for _, kind := range []string{"person", "session", "unknown", "Service", "robot"} {
		path := filepath.Join(t.TempDir(), "config.json")
		body := `{"principals": [{"name": "ui", "token": "t", "grants": ["read"], "kind": "` + kind + `"}]}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "kind") {
			t.Errorf("kind %q: err = %v, want it refused", kind, err)
		}
	}
}

// muster #885: appliesTo.exceptUnder reaches a sessionEnv entry, is checked at
// startup, and is refused on the other appliesTo objects, which would ignore it
// in their overlap checks.
func TestSessionEnvExceptUnderIsLoadedAndOnlyThere(t *testing.T) {
	load := func(section string) (*fileConfig, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.json")
		body := `{"principals": [{"name": "op", "token": "tok", "grants": ["read"]}], ` + section + `}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig(path)
	}
	quoted := func(p string) string {
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	folder := filepath.Join(t.TempDir(), "chat")
	source := quoted(filepath.Join(t.TempDir(), "value"))

	cfg, err := load(`"sessionEnv": [{"name": "TOKEN", "fromFile": ` + source +
		`, "appliesTo": {"agents": ["sid"], "exceptUnder": [` + quoted(folder) + `]}}]`)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	entries := cfg.sessionEnv()
	if len(entries) != 1 || !slices.Equal(entries[0].AppliesTo.ExceptUnder, []string{folder}) {
		t.Fatalf("sessionEnv() = %+v, want exceptUnder %q", entries, folder)
	}
	if err := sessionenv.Validate(entries, knownRuntimeIDs()); err != nil {
		t.Errorf("an absolute folder was refused: %v", err)
	}

	relative, err := load(`"sessionEnv": [{"name": "TOKEN", "fromFile": ` + source +
		`, "appliesTo": {"exceptUnder": ["chat"]}}]`)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if err := sessionenv.Validate(relative.sessionEnv(), knownRuntimeIDs()); err == nil ||
		!strings.Contains(err.Error(), "exceptUnder") {
		t.Errorf("a relative folder: err = %v, want a startup refusal", err)
	}

	for key, rule := range map[string]string{
		"providerCredentials": `{"provider": "openai", "use": "api-key", "appliesTo": {"exceptUnder": []}}`,
		"createPolicy":        `{"access": "ask", "appliesTo": {"exceptUnder": []}}`,
	} {
		if _, err := load(`"` + key + `": [` + rule + `]`); err == nil || !strings.Contains(err.Error(), "exceptUnder") {
			t.Errorf("%s with exceptUnder: err = %v, want it refused as an unknown key", key, err)
		}
	}
}
