package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/service"
)

// muster #566: humanRelay is a per-machine mode, read at start. "grant" (the
// default, and an absent key) keeps every client-vouched path; "proof-only"
// retires them and trusts only a signed proof. These tests pin the loader, the
// restart-only comparison and the doctor row.

func writeConfigDoc(t *testing.T, doc map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func trustPath(t *testing.T) string { return filepath.Join(t.TempDir(), "keys.json") }

// onePrincipalDoc is a config document with the one principal the loader
// insists on (a file with nobody in it is refused before any setting is read),
// so a test can vary the setting under test without also proving the table.
func onePrincipalDoc(extra map[string]any) map[string]any {
	doc := map[string]any{"principals": []map[string]any{
		{"name": "op", "token": "op-token", "grants": []string{"read"}},
	}}
	for k, v := range extra {
		doc[k] = v
	}
	return doc
}

func TestHumanRelayModeConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		want bool
	}{
		{"absent means grant", "", false},
		{"grant", humanRelayModeGrant, false},
		{"proof-only", humanRelayModeProofOnly, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := onePrincipalDoc(map[string]any{"humanRelay": tc.mode})
			if tc.want {
				// The loader only checks the path is absolute; the file is read
				// at start.
				doc["humanProof"] = map[string]any{"trust": []string{trustPath(t)}}
			}
			cfg, err := loadConfig(writeConfigDoc(t, doc))
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if got := cfg.humanRelayProofOnly(); got != tc.want {
				t.Errorf("humanRelayProofOnly = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHumanRelayModeUnknownIsRefused(t *testing.T) {
	path := writeConfigDoc(t, onePrincipalDoc(map[string]any{"humanRelay": "proof"}))
	_, err := loadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "humanRelay") ||
		!strings.Contains(err.Error(), humanRelayModeGrant) || !strings.Contains(err.Error(), humanRelayModeProofOnly) {
		t.Fatalf("err = %v, want a humanRelay refusal naming both modes", err)
	}
	row := rowByID(t, runChecks(context.Background(), testDoctorEnv(map[string]string{
		"FLEET_MACHINE": "m1", "FLEET_CONFIG": path, "FLEET_RUNTIME": "stub",
	})), "config.load")
	if row.Status != statusFail || !strings.Contains(row.Detail, "humanRelay") {
		t.Fatalf("config.load = %+v, want the refusal named", row)
	}
}

func TestHumanRelayProofOnlyNeedsATrustedKeyList(t *testing.T) {
	path := writeConfigDoc(t, onePrincipalDoc(map[string]any{"humanRelay": humanRelayModeProofOnly}))
	_, err := loadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "humanRelay") || !strings.Contains(err.Error(), "humanProof.trust") {
		t.Fatalf("err = %v, want proof-only refused without a trusted key list", err)
	}
	rows := runChecks(context.Background(), testDoctorEnv(map[string]string{
		"FLEET_MACHINE": "m1", "FLEET_CONFIG": path, "FLEET_RUNTIME": "stub",
	}))
	if row := rowByID(t, rows, "config.load"); row.Status != statusFail || !strings.Contains(row.Detail, "humanProof.trust") {
		t.Fatalf("config.load = %+v, want the refusal named", row)
	}
	// The mode row cannot read what did not load, and says so rather than
	// disappearing.
	if row := rowByID(t, rows, "humanRelay"); row.Status != statusSkip || !strings.Contains(row.Summary, "config.load") {
		t.Fatalf("humanRelay = %+v, want a skip naming config.load", row)
	}
}

// An absent key and an explicit "grant" mean the same mode, so a reload must
// not report a restart for the rewrite alone.
func TestHumanRelayRestartOnlyComparesTheMode(t *testing.T) {
	if got := restartOnly(&fileConfig{}, &fileConfig{HumanRelay: humanRelayModeGrant}); len(got) != 0 {
		t.Errorf("absent -> grant reports %v, want no restart", got)
	}
	if got := restartOnly(&fileConfig{}, &fileConfig{HumanRelay: humanRelayModeProofOnly}); len(got) != 1 || got[0] != "humanRelay" {
		t.Errorf("absent -> proof-only reports %v, want humanRelay", got)
	}
}

func TestCheckHumanRelayMode(t *testing.T) {
	relay := service.Principal{Name: "relay", Grants: []service.Grant{service.GrantHumanRelay}}
	list := service.Principal{Name: "webui", HumanRelayFor: []string{"u-1@idp-a"}}
	agent := service.Principal{Name: "agent", Grants: []service.Grant{service.GrantSend}}

	cases := []struct {
		name       string
		cfg        *fileConfig
		principals []service.Principal
		want       rowStatus
		mentions   []string
		remedy     string
	}{
		{"grant, nobody vouches", &fileConfig{}, []service.Principal{agent}, statusPass,
			[]string{"no principal vouches"}, ""},
		{"grant, a grant holder", &fileConfig{}, []service.Principal{relay}, statusWarn,
			[]string{`human-relay on "relay"`, "vouch for a person without a proof"}, "proof-only"},
		{"grant, a list holder", &fileConfig{}, []service.Principal{list}, statusWarn,
			[]string{`humanRelayFor on "webui"`, "vouch for a person without a proof"}, "proof-only"},
		{"grant, both", &fileConfig{}, []service.Principal{relay, list}, statusWarn,
			[]string{`human-relay on "relay" and humanRelayFor on "webui"`}, "proof-only"},
		{"proof-only, nobody vouches", &fileConfig{HumanRelay: humanRelayModeProofOnly}, []service.Principal{agent}, statusPass,
			[]string{"only a valid signed human proof"}, ""},
		{"proof-only, the entries are inert", &fileConfig{HumanRelay: humanRelayModeProofOnly}, []service.Principal{relay, list}, statusWarn,
			[]string{`human-relay on "relay" and humanRelayFor on "webui"`, "inert now"}, "grant"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := checkHumanRelayMode(tc.cfg, tc.principals)
			if row.Status != tc.want {
				t.Fatalf("status = %s, want %s (%+v)", row.Status, tc.want, row)
			}
			for _, want := range tc.mentions {
				if !strings.Contains(row.Summary, want) {
					t.Errorf("summary must mention %q: %s", want, row.Summary)
				}
			}
			if len(row.Refs) == 0 || row.Refs[0] != 566 {
				t.Errorf("row must cite #566 first: %v", row.Refs)
			}
			if tc.remedy != "" && !strings.Contains(row.Detail, tc.remedy) {
				t.Errorf("a warning must name the way out (%q): %s", tc.remedy, row.Detail)
			}
		})
	}
}

func TestDoctorHumanRelayModeRow(t *testing.T) {
	cfg := writeConfigDoc(t, map[string]any{
		"humanRelay": humanRelayModeProofOnly,
		"humanProof": map[string]any{"trust": []string{trustPath(t)}},
		"principals": []map[string]any{
			{"name": "relay", "token": "relay-token", "grants": []string{"send", "human-relay"}},
		},
	})
	rows := runChecks(context.Background(), testDoctorEnv(map[string]string{
		"FLEET_MACHINE": "m1", "FLEET_CONFIG": cfg, "FLEET_RUNTIME": "stub",
	}))
	if row := rowByID(t, rows, "config.load"); row.Status != statusPass {
		t.Fatalf("config.load = %+v, want pass", row)
	}
	row := rowByID(t, rows, "humanRelay")
	if row.Status != statusWarn || !strings.Contains(row.Summary, "inert now") || !strings.Contains(row.Summary, `"relay"`) {
		t.Fatalf("humanRelay = %+v, want the inert entries named", row)
	}
}
