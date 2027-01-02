package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// muster #935: a config that still names markers in an appliesTo is refused.
// Every such rule is named at once, and the message says what to do instead.

// rulesScopedBy is one rule of every kind that takes an appliesTo, all scoped the
// same way, with one rule of each kind that must not be named.
func rulesScopedBy(t *testing.T, scope map[string]any) map[string]any {
	t.Helper()
	second := map[string]any{"access": "allow", "appliesTo": scope}
	// A package-cache seed is a POSIX path, which a Windows config cannot hold (#303).
	if runtime.GOOS != "windows" {
		second["packageCache"] = map[string]any{"seed": "/srv/seed", "managers": []any{"npm"}}
	}
	return map[string]any{
		"sessionEnv": []any{
			map[string]any{"name": "PLAIN", "fromSession": "id"},
			map[string]any{"name": "SCOPED", "fromSession": "ref", "appliesTo": scope},
		},
		"providerCredentials": []any{map[string]any{"provider": "openai", "use": "api-key", "appliesTo": scope}},
		"createPolicy": []any{
			map[string]any{"sandbox": map[string]any{"mode": "default", "network": "closed"}, "appliesTo": scope},
			second,
		},
		"opencode": map[string]any{"mcp": map[string]any{
			"cards": map[string]any{"type": "remote", "url": "http://127.0.0.1:9/mcp", "appliesTo": scope},
		}},
		"codex": map[string]any{"package": filepath.ToSlash(t.TempDir()), "mcp": map[string]any{
			"cards": map[string]any{"type": "remote", "url": "http://127.0.0.1:9/mcp", "appliesTo": scope},
		}},
	}
}

func markerLabels() []string {
	return []string{
		"sessionEnv[1] (SCOPED)",
		"providerCredentials[0] (openai)",
		"createPolicy[0]",
		"createPolicy[1]",
		`opencode.mcp "cards"`,
		`codex.mcp "cards"`,
	}
}

func TestConfig_RefusesEveryRuleThatNamesAMarker(t *testing.T) {
	doc := startupDoc(rulesScopedBy(t, map[string]any{"markers": []any{"*"}}))
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	_, err = parseConfig("fleet.json", raw)
	if err == nil {
		t.Fatal("a config naming markers in appliesTo loaded; want it refused")
	}
	msg := err.Error()
	for _, want := range append([]string{
		"appliesTo.markers", "#935",
		"agents", "runtimes",
		"session opened before the upgrade", "close and reopen",
	}, markerLabels()...) {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not say %q", msg, want)
		}
	}
	if strings.Contains(msg, "sessionEnv[0]") {
		t.Errorf("refusal names a rule that names no marker: %q", msg)
	}

	path := filepath.Join(t.TempDir(), "fleet.json")
	putCfg(t, path, doc)
	rows := runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_CONFIG": path, "FLEET_RUNTIME": "none"}))
	load := rowByID(t, rows, "config.load")
	if load.Status != statusFail || !strings.Contains(load.Detail, "appliesTo.markers") {
		t.Fatalf("config.load = %+v, want fail naming appliesTo.markers", load)
	}
	for _, want := range markerLabels() {
		if !strings.Contains(load.Detail, want) {
			t.Errorf("config.load detail does not name %q: %q", want, load.Detail)
		}
	}
	if row := rowByID(t, rows, "runtime.codex.mcp"); row.Status != statusSkip {
		t.Errorf("runtime.codex.mcp = %+v, want skip while config.load fails", row)
	}
}

func TestConfig_RefusesEmptyMarkersAndAnotherSpelling(t *testing.T) {
	cases := map[string]map[string]any{
		"an empty markers list":           {"markers": []any{}},
		"the key spelled Markers":         {"Markers": []any{"x"}},
		"the scope key spelled AppliesTo": map[string]any{"markers": []any{"x"}},
	}
	for name, scope := range cases {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(name, "AppliesTo") {
				doc := startupDoc(map[string]any{
					"sessionEnv": []any{map[string]any{"name": "SCOPED", "fromSession": "ref", "AppliesTo": scope}},
				})
				raw, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := parseConfig("fleet.json", raw); err == nil || !strings.Contains(err.Error(), "sessionEnv[0] (SCOPED)") {
					t.Fatalf("parseConfig = %v, want the entry named", err)
				}
				return
			}
			raw, err := json.Marshal(startupDoc(rulesScopedBy(t, scope)))
			if err != nil {
				t.Fatal(err)
			}
			_, err = parseConfig("fleet.json", raw)
			if err == nil {
				t.Fatal("a config with this markers key loaded; want it refused")
			}
			for _, want := range markerLabels() {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not name %q", err, want)
				}
			}
		})
	}
}

func TestConfig_NamesAnAppliesToUnderAnyKeyByItsPath(t *testing.T) {
	raw, err := json.Marshal(startupDoc(map[string]any{
		"later": []any{map[string]any{"appliesTo": map[string]any{"markers": []any{"x"}}}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseConfig("fleet.json", raw); err == nil || !strings.Contains(err.Error(), "later[0]") {
		t.Fatalf("parseConfig = %v, want later[0] named", err)
	}
}

func TestConfig_ARuleScopedByAgentsLoads(t *testing.T) {
	doc := startupDoc(rulesScopedBy(t, map[string]any{"agents": []any{"researcher"}}))
	path := filepath.Join(t.TempDir(), "fleet.json")
	putCfg(t, path, doc)
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("a config scoped by agents was refused: %v", err)
	}
	if err := validateConfigExtras(cfg, testGetenv(map[string]string{"FLEET_RUNTIME": "none"})); err != nil {
		t.Fatalf("a config scoped by agents does not start: %v", err)
	}
	rows := runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_CONFIG": path, "FLEET_RUNTIME": "none"}))
	if load := rowByID(t, rows, "config.load"); load.Status != statusPass {
		t.Fatalf("config.load = %+v, want pass", load)
	}
	for _, r := range rows {
		if r.ID == "config.markers" {
			t.Errorf("a machine with no marker rule still has a config.markers row: %+v", r)
		}
	}
}

func TestReload_ARefusedMarkerRuleKeepsTheOldConfig(t *testing.T) {
	r := newReloadRig(t, rlDoc(rlPrincipal("old", "tok-old", "read")))
	doc := rlDoc(rlPrincipal("old", "tok-old", "read"), rlPrincipal("new", "tok-new", "read"))
	doc["sessionEnv"] = []any{map[string]any{
		"name": "X", "fromFile": "/etc/x", "appliesTo": map[string]any{"markers": []any{"m"}},
	}}
	putCfg(t, r.path, doc)
	r.rl.check("test")
	if code, _ := r.get("/v1/health", "tok-new"); code != 401 {
		t.Errorf("a principal from the refused file = %d, want 401", code)
	}
	if code, _ := r.get("/v1/health", "tok-old"); code != 200 {
		t.Errorf("the last good principal = %d, want 200", code)
	}
	row := checkReloadStatus(r.dir, r.path)
	if row.Status != statusWarn || !strings.Contains(row.Detail, "appliesTo.markers") ||
		!strings.Contains(row.Detail, "sessionEnv[0] (X)") {
		t.Errorf("reload row = %+v, want the marker refusal named", row)
	}
}
