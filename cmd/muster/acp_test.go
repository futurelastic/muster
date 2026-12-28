package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #892: an entry of the "acp" object turns a runtime on under the id the
// operator chose, a shape that cannot be one stops the start, and an edit asks for
// a restart.
func TestACPSetting(t *testing.T) {
	env := testGetenv(map[string]string{"FLEET_RUNTIME": "none"})
	there := filepath.ToSlash(t.TempDir()) // absolute on every system, as "/x" is not
	cfg, err := parseConfig("c.json", []byte(`{"principals":[{"name":"a","token":"tok-a","grants":["read"]}],
		"acp":{"second":{"profile":"opencode","binary":"`+there+`/agent"},
			"first":{"profile":"opencode","binary":"`+there+`/agent","guard":{"plugin":"`+there+`/guard.js","files":["`+there+`/rules"]},
				"path":["`+there+`"]}},
		"defaultRuntime":"first",
		"createPolicy":[{"appliesTo":{"runtimes":["first"]},"sandbox":{"mode":"required"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateConfigExtras(cfg, env); err != nil {
		t.Errorf("a whole setting was refused: %v", err)
	}
	if got := cfg.acpRuntimes(); !slices.Equal(got, []fleet.RuntimeId{"first", "second"}) {
		t.Errorf("the runtimes are %v", got)
	}
	if ids, ok := enabledLocalRuntimes(env, cfg); !ok || !slices.Equal(ids, []fleet.RuntimeId{"first", "second"}) {
		t.Errorf("this machine runs %v", ids)
	}
	if g := cfg.ACP["first"].guard(); g.Program != there+"/guard.js" || !reflect.DeepEqual(g.Files, []string{there + "/rules"}) {
		t.Errorf("the guard reads %+v", g)
	}
	if got := restartOnly(&fileConfig{}, cfg); !slices.Contains(got, "acp") {
		t.Errorf("an edit asks for a restart because of %v", got)
	}
	if got := (*fileConfig)(nil).acpRuntimes(); len(got) != 0 {
		t.Errorf("no config file has %v", got)
	}

	abs := there + "/agent"
	for name, c := range map[string]struct {
		id    string
		entry acpConfig
		says  string
	}{
		"an id with a slash":   {"a/b", acpConfig{Profile: "opencode", Binary: abs}, "lower-case"},
		"an id with a capital": {"Agent", acpConfig{Profile: "opencode", Binary: abs}, "lower-case"},
		"a built-in id":        {"codex", acpConfig{Profile: "opencode", Binary: abs}, "own"},
		"no profile":           {"x", acpConfig{Binary: abs}, "x.profile is required"},
		"an unknown profile":   {"x", acpConfig{Profile: "other", Binary: abs}, "not one this build has"},
		"a binary by name":     {"x", acpConfig{Profile: "opencode", Binary: "opencode"}, "absolute"},
		"a guard with no plugin": {"x", acpConfig{Profile: "opencode", Binary: abs, Guard: &acpGuardConfig{}},
			"x.guard"},
		"a relative guard file": {"x", acpConfig{Profile: "opencode", Binary: abs,
			Guard: &acpGuardConfig{Plugin: abs, Files: []string{"rules"}}}, "x.guard"},
		"a relative path folder": {"x", acpConfig{Profile: "opencode", Binary: abs, Path: []string{"bin"}}, "x.path"},
	} {
		bad := &fileConfig{ACP: map[string]acpConfig{c.id: c.entry}}
		if err := validateConfigExtras(bad, env); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A sessionEnv entry may name a configured runtime, and only a configured one.
	scoped := func(rt string) *fileConfig {
		got, err := parseConfig("c.json", []byte(`{"principals":[{"name":"a","token":"tok-a","grants":["read"]}],
			"acp":{"mine":{"profile":"opencode","binary":"`+abs+`"}},
			"sessionEnv":[{"name":"NOTE","fromFile":"`+abs+`","appliesTo":{"runtimes":["`+rt+`"]}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if err := validateConfigExtras(scoped("mine"), env); err != nil {
		t.Errorf("an entry for a configured runtime: %v", err)
	}
	if err := validateConfigExtras(scoped("yours"), env); err == nil {
		t.Error("an entry for a runtime nobody configured was accepted")
	}
}

func TestDoctorACPRows(t *testing.T) {
	rows := func(cfg *fileConfig, stateDir, goos string, skip map[string]bool) map[string]doctorRow {
		c := &checker{env: doctorEnv{Skip: skip}}
		checkACP(context.Background(), c, cfg, stateDir, goos)
		out := map[string]doctorRow{}
		for _, r := range c.rows {
			out[r.ID] = r
		}
		return out
	}
	if got := rows(nil, "/s", "linux", nil); got["runtime.acp"].Status != statusSkip || len(got) != 1 {
		t.Errorf("with none configured: %+v", got)
	}
	gone := filepath.Join(t.TempDir(), "gone")
	cfg := &fileConfig{ACP: map[string]acpConfig{"mine": {Profile: "opencode", Binary: gone}}}
	got := rows(cfg, t.TempDir(), "linux", nil)
	if r := got["runtime.acp.mine"]; r.Status != statusFail || !strings.Contains(r.Summary, "not found") {
		t.Errorf("the runtime row is %+v", r)
	}
	if r := got["runtime.acp.mine.guard"]; r.Status != statusFail || !strings.Contains(r.Summary, "no guard") {
		t.Errorf("the guard row is %+v", r)
	}
	for id, r := range got {
		if raw, _ := json.Marshal(r); strings.Contains(string(raw), gone) {
			t.Errorf("%s names the binary's path: %s", id, raw)
		}
	}
	if r := rows(cfg, "", "linux", nil)["runtime.acp.mine"]; r.Status != statusFail || !strings.Contains(r.Summary, "FLEET_STATE_DIR") {
		t.Errorf("with no state directory: %+v", r)
	}
	if r := rows(cfg, "/s", "windows", nil); r["runtime.acp.mine"].Status != statusSkip || r["runtime.acp.mine.guard"].Status != statusSkip {
		t.Errorf("on Windows: %+v", r)
	}
	skipped := rows(cfg, "/s", "linux", map[string]bool{"runtime.acp.mine": true})
	if r := skipped["runtime.acp.mine"]; r.Status != statusSkip || !strings.Contains(r.Summary, "--skip") {
		t.Errorf("a skipped row is %+v", r)
	}
}

// Such a runtime is confined like any other, but on Linux it cannot close the
// network, and the doctor says so before the first create is refused.
func TestDoctorACPSandbox(t *testing.T) {
	for name, c := range map[string]struct {
		mechanism string
		network   fleet.SandboxNetwork
		want      rowStatus
	}{
		"open on Linux":   {sandbox.MechanismLinux, fleet.SandboxNetworkOpen, statusPass},
		"closed on Linux": {sandbox.MechanismLinux, fleet.SandboxNetworkClosed, statusFail},
		"closed on macOS": {sandbox.Mechanism, fleet.SandboxNetworkClosed, statusPass},
	} {
		host := func() *sandbox.HostReport {
			return &sandbox.HostReport{Support: &fleet.SandboxSupport{Mechanism: c.mechanism}}
		}
		policy := createpolicy.Policy{{AppliesTo: sessionenv.Scope{Runtimes: []string{"mine"}},
			Sandbox: &createpolicy.SandboxRule{Mode: createpolicy.SandboxRequired, Spec: fleet.SandboxSpec{Network: c.network}}}}
		row := checkSandboxPolicy(policy, []fleet.RuntimeId{"mine"}, false, host, "mine")
		if row.Status != c.want || (c.want == statusFail && !strings.Contains(row.Summary, "loopback")) {
			t.Errorf("%s: the row is %+v", name, row)
		}
	}
}
