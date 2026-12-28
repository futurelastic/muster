package main

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// muster #934: the config.markers row names every rule whose appliesTo still
// names the deprecated marker.

func markerRows(t *testing.T, doc map[string]any) []doctorRow {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fleet.json")
	putCfg(t, path, startupDoc(doc))
	rows := runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_CONFIG": path, "FLEET_RUNTIME": "none"}))
	if load := rowByID(t, rows, "config.load"); load.Status != statusPass {
		t.Fatalf("the test's own config does not load: %+v", load)
	}
	var out []doctorRow
	for _, r := range rows {
		if r.ID == "config.markers" {
			out = append(out, r)
		}
	}
	return out
}

// rulesScopedBy is one rule of every kind that takes an appliesTo, all scoped the
// same way.
func rulesScopedBy(scope map[string]any) map[string]any {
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
	}
}

func TestDoctor_WarnsAboutEachRuleThatNamesAMarker(t *testing.T) {
	rows := markerRows(t, rulesScopedBy(map[string]any{"markers": []any{"*"}}))
	if len(rows) != 1 || rows[0].Status != statusWarn {
		t.Fatalf("config.markers = %+v, want one warn", rows)
	}
	for _, place := range []string{
		"sessionEnv[1] (SCOPED)",          // the environment rule
		"providerCredentials[0] (openai)", // the credential rule
		"createPolicy[0]",                 // the sandbox rule
		"createPolicy[1]",                 // the access and package-cache rule
		`opencode.mcp "cards"`,
	} {
		if !strings.Contains(rows[0].Summary, place) {
			t.Errorf("summary %q does not name %s", rows[0].Summary, place)
		}
	}
	if strings.Contains(rows[0].Summary, "sessionEnv[0]") {
		t.Errorf("summary %q names a rule that names no marker", rows[0].Summary)
	}
}

func TestDoctor_SaysNothingAboutMarkersWhereNoRuleNamesOne(t *testing.T) {
	for name, doc := range map[string]map[string]any{
		"no rules":              {},
		"rules scoped by agent": rulesScopedBy(map[string]any{"agents": []any{"researcher"}}),
		"an empty markers list": rulesScopedBy(map[string]any{"agents": []any{"researcher"}, "markers": []any{}}),
	} {
		if rows := markerRows(t, doc); len(rows) != 0 {
			t.Errorf("%s: config.markers = %+v, want no row", name, rows)
		}
	}
}
