package kit

import (
	"slices"
	"strings"
	"testing"
	"time"
)

var cfgNow = time.Date(2026, 12, 22, 5, 12, 34, 0, time.UTC)

func TestLoadConfigGatingAndDefaults(t *testing.T) {
	cfg, err := LoadConfig([]string{"MUSTER_E2E_URL=http://127.0.0.1:8787"}, cfgNow)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Enabled {
		t.Errorf("a run without %s=1 is enabled", EnvLive)
	}
	if cfg.Tier != defaultTier {
		t.Errorf("tier = %q, want %q", cfg.Tier, defaultTier)
	}
	if cfg.SweepAge != defaultSweep {
		t.Errorf("sweep age = %v, want %v", cfg.SweepAge, defaultSweep)
	}
	if !strings.HasSuffix(cfg.TokenFile, defaultToken) {
		t.Errorf("default token file = %q", cfg.TokenFile)
	}
	if cfg.RunID == "" {
		t.Errorf("run id is empty")
	}
}

func TestLoadConfigEnabled(t *testing.T) {
	cfg, err := LoadConfig([]string{
		"MUSTER_E2E_LIVE=1",
		"MUSTER_E2E_URL=http://127.0.0.1:8787",
		"MUSTER_E2E_TIER=full",
		"MUSTER_E2E_EXPECT=alpha, beta",
		"MUSTER_E2E_SWEEP_AGE=30m",
	}, cfgNow)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Enabled {
		t.Errorf("run not enabled")
	}
	if cfg.Tier != tierFull {
		t.Errorf("tier = %q", cfg.Tier)
	}
	if len(cfg.Expect) != 2 || cfg.Expect[0] != "alpha" || cfg.Expect[1] != "beta" {
		t.Errorf("expect = %v", cfg.Expect)
	}
	if cfg.SweepAge != 30*time.Minute {
		t.Errorf("sweep age = %v", cfg.SweepAge)
	}
}

func TestLoadConfigRejectsBadValues(t *testing.T) {
	for _, env := range [][]string{
		{"MUSTER_E2E_URL=x", "MUSTER_E2E_TIER=quick"},
		{"MUSTER_E2E_URL=x", "MUSTER_E2E_SWEEP_AGE=soon"},
		{"MUSTER_E2E_URL=x", "MUSTER_E2E_SWEEP_AGE=-5m"},
	} {
		if _, err := LoadConfig(env, cfgNow); err == nil {
			t.Errorf("LoadConfig(%v) accepted a bad value", env)
		}
	}
}

func TestLoadConfigReadsPerMachineKeys(t *testing.T) {
	cfg, err := LoadConfig([]string{
		"MUSTER_E2E_URL=x",
		"MUSTER_E2E_MACHINE_A_URL=http://10.0.0.1:8787",
		"MUSTER_E2E_MACHINE_A_SSH=user@10.0.0.1",
		"MUSTER_E2E_MACHINE_A_CWD=/tmp/scratch",
		"MUSTER_E2E_MACHINE_A_OS=darwin",
		"MUSTER_E2E_MACHINE_A_TOKEN_FILE=/etc/tok",
		"MUSTER_E2E_MACHINE_A_ADDR=10.0.0.1:9000",
		"MUSTER_E2E_MODEL_CLAUDE_CODE=haiku",
		"MUSTER_E2E_VERSION_MACHINE_A_CLAUDE_CODE=2.0",
	}, cfgNow)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	mc := cfg.Machine("machine-a")
	if mc.URL != "http://10.0.0.1:8787" || mc.SSH != "user@10.0.0.1" ||
		mc.CWD != "/tmp/scratch" || mc.OS != "darwin" || mc.TokenFile != "/etc/tok" ||
		mc.Addr != "10.0.0.1:9000" {
		t.Errorf("machine config = %+v", mc)
	}
	if m, ok := cfg.Model("claude-code"); !ok || m != "haiku" {
		t.Errorf("model = %q, %v", m, ok)
	}
	if v, ok := cfg.Version("machine-a", "claude-code"); !ok || v != "2.0" {
		t.Errorf("version = %q, %v", v, ok)
	}
	// A machine with no keys still resolves, to an empty config.
	if mc := cfg.Machine("machine-b"); mc.URL != "" || mc.Key != "MACHINE_B" {
		t.Errorf("absent machine = %+v", mc)
	}
}

func TestLoadConfigDoesNotReadEntryKeysAsMachines(t *testing.T) {
	cfg, err := LoadConfig([]string{
		"MUSTER_E2E_LIVE=1",
		"MUSTER_E2E_URL=http://entry",
		"MUSTER_E2E_TOKEN_FILE=/tok",
		"MUSTER_E2E_REPORT_DIR=/out",
		"MUSTER_E2E_TIER=smoke",
		"MUSTER_E2E_SWEEP_AGE=1h",
		"MUSTER_E2E_EXPECT=alpha",
	}, cfgNow)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.machines) != 0 {
		t.Errorf("entry keys leaked into machines: %+v", cfg.machines)
	}
}

func TestConfigSensitiveStringsCoversAddresses(t *testing.T) {
	cfg, err := LoadConfig([]string{
		"MUSTER_E2E_URL=http://entry.invalid:8787",
		"MUSTER_E2E_TOKEN_FILE=/tok/entry",
		"MUSTER_E2E_MACHINE_A_URL=http://10.0.0.1:8787",
		"MUSTER_E2E_MACHINE_A_SSH=user@10.0.0.1",
		"MUSTER_E2E_MACHINE_A_CWD=/scratch/a",
		"MUSTER_E2E_MACHINE_A_TOKEN_FILE=/tok/a",
		"MUSTER_E2E_MACHINE_A_ADDR=10.0.0.1:9000",
		"MUSTER_E2E_MACHINE_B_URL=http://10.0.0.2:8787",
		"MUSTER_E2E_MACHINE_B_ADDR=10.0.0.1:9000", // same as A: must appear once
	}, cfgNow)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	secrets := cfg.SensitiveStrings()
	seen := map[string]int{}
	for _, s := range secrets {
		seen[s]++
	}
	for _, want := range []string{
		"http://entry.invalid:8787", "/tok/entry",
		"http://10.0.0.1:8787", "user@10.0.0.1", "/scratch/a", "/tok/a",
		"10.0.0.1:9000", "http://10.0.0.2:8787",
	} {
		if seen[want] == 0 {
			t.Errorf("%q missing from %v", want, secrets)
		}
	}
	if seen["10.0.0.1:9000"] != 1 {
		t.Errorf("a repeated address was not de-duplicated: %v", secrets)
	}
	if _, ok := seen[""]; ok {
		t.Errorf("an empty value reached the secrets: %v", secrets)
	}
	var nilCfg *Config
	if nilCfg.SensitiveStrings() != nil {
		t.Errorf("a nil config produced secrets")
	}
}

func TestResolveMachinesRejectsCollision(t *testing.T) {
	cfg, _ := LoadConfig([]string{"MUSTER_E2E_URL=x"}, cfgNow)
	if _, err := cfg.ResolveMachines([]string{"machine-a", "machine.a"}); err == nil {
		t.Errorf("two ids sharing an environment key were accepted")
	}
	byID, err := cfg.ResolveMachines([]string{"machine-a", "machine-b"})
	if err != nil {
		t.Fatalf("ResolveMachines: %v", err)
	}
	if len(byID) != 2 {
		t.Errorf("resolved %d machines", len(byID))
	}
}

func TestNormalizeID(t *testing.T) {
	cases := map[string]string{
		"machine-a":   "MACHINE_A",
		"machine.a":   "MACHINE_A",
		"Machine A":   "MACHINE_A",
		"claude-code": "CLAUDE_CODE",
		"":            "",
	}
	for in, want := range cases {
		if got := NormalizeID(in); got != want {
			t.Errorf("NormalizeID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExpandHome(t *testing.T) {
	if got := ExpandHome("~/x/y", "/home/me"); got != "/home/me/x/y" {
		t.Errorf("got %q", got)
	}
	if got := ExpandHome("~", "/home/me"); got != "/home/me" {
		t.Errorf("got %q", got)
	}
	if got := ExpandHome("/abs", "/home/me"); got != "/abs" {
		t.Errorf("got %q", got)
	}
	if got := ExpandHome("~/x", ""); got != "~/x" {
		t.Errorf("got %q", got)
	}
}

func TestLoadConfigDisruptiveNeedsTheFlag(t *testing.T) {
	base := []string{"MUSTER_E2E_URL=http://127.0.0.1:8787", "MUSTER_E2E_TIER=disruptive"}
	for _, bad := range []string{"", "0", "yes", "Shared"} {
		env := append(append([]string(nil), base...), "MUSTER_E2E_DISRUPTIVE="+bad)
		if _, err := LoadConfig(env, cfgNow); err == nil {
			t.Errorf("flag %q: no configuration error", bad)
		}
	}
	for _, good := range []string{DisruptiveOnly, DisruptiveShared} {
		env := append(append([]string(nil), base...), "MUSTER_E2E_DISRUPTIVE="+good)
		cfg, err := LoadConfig(env, cfgNow)
		if err != nil {
			t.Fatalf("flag %q: %v", good, err)
		}
		if cfg.Disruptive != good || cfg.RestartWait != DefaultRestartWait {
			t.Errorf("flag %q: disruptive = %q, wait = %s", good, cfg.Disruptive, cfg.RestartWait)
		}
	}
	// Another tier ignores the flag and the restart settings entirely.
	cfg, err := LoadConfig([]string{
		"MUSTER_E2E_URL=http://127.0.0.1:8787", "MUSTER_E2E_DISRUPTIVE=shared",
		"MUSTER_E2E_RESTART_WAIT=nonsense", "MUSTER_E2E_ALPHA_RESTART=pkill muster",
	}, cfgNow)
	if err != nil {
		t.Fatalf("smoke with disruptive settings: %v", err)
	}
	if cfg.Disruptive != "" {
		t.Errorf("smoke tier carries disruptive = %q", cfg.Disruptive)
	}
}

func TestLoadConfigReadsRestartKeys(t *testing.T) {
	env := []string{
		"MUSTER_E2E_URL=http://127.0.0.1:8787", "MUSTER_E2E_TIER=disruptive",
		"MUSTER_E2E_DISRUPTIVE=1", "MUSTER_E2E_RESTART_WAIT=8m",
		"MUSTER_E2E_ALPHA_RESTART=systemctl --user restart muster.service",
	}
	cfg, err := LoadConfig(env, cfgNow)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := cfg.Machine("alpha").Restart; got != "systemctl --user restart muster.service" {
		t.Errorf("restart command = %q", got)
	}
	if cfg.RestartWait != 8*time.Minute {
		t.Errorf("wait = %s", cfg.RestartWait)
	}
	found := false
	for _, s := range cfg.SensitiveStrings() {
		found = found || s == cfg.Machine("alpha").Restart
	}
	if !found {
		t.Errorf("the restart command is not scrubbed from the report")
	}
	if _, err := LoadConfig(append(env, "MUSTER_E2E_BETA_RESTART=tmux kill-server"), cfgNow); err == nil {
		t.Errorf("a command reaching the multiplexer was accepted")
	}
	for _, bad := range []string{"soon", "-1m"} {
		if _, err := LoadConfig(append(env, "MUSTER_E2E_RESTART_WAIT="+bad), cfgNow); err == nil {
			t.Errorf("wait %q accepted", bad)
		}
	}
}

func TestDeniedCommandAndRevoke(t *testing.T) {
	cfg, err := LoadConfig([]string{
		"MUSTER_E2E_M1_DENIED_COMMAND=drop-it {file}",
		"MUSTER_E2E_M1_REVOKE=1",
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	mc := cfg.Machine("m1")
	if mc.DeniedCommand != "drop-it {file}" || mc.Revoke != "1" {
		t.Fatalf("machine config = %+v", mc)
	}
	if !slices.Contains(cfg.SensitiveStrings(), "drop-it {file}") {
		t.Error("the denied command is not scrubbed from the report")
	}
}

func TestLoadConfigGuardedRuntimes(t *testing.T) {
	cfg, err := LoadConfig([]string{
		EnvACPRuntimes + "=my-agent, other-agent",
		"MUSTER_E2E_MACHINE_A_TEST_GUARD=e2eguard",
	}, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.ACPRuntimes, "|"); got != "my-agent|other-agent" {
		t.Errorf("acp runtimes = %q", got)
	}
	if got := cfg.Machine("machine-a").TestGuard; got != "e2eguard" {
		t.Errorf("test guard = %q", got)
	}
}
