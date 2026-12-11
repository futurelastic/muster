package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// muster #565: the humanProof block — how the file is read, judged at start, and
// what doctor says about each trust file.

func TestHumanProofConfig_ReadAndValidated(t *testing.T) {
	cfg := loadStartupDoc(t, startupDoc(map[string]any{"humanProof": map[string]any{"trust": []any{filepath.Join(t.TempDir(), "issuer-keys.json")}}}))
	if cfg.HumanProof == nil || len(cfg.HumanProof.Trust) != 1 {
		t.Fatalf("humanProof = %+v", cfg.HumanProof)
	}
	for name, hp := range map[string]any{
		"an empty list":    map[string]any{"trust": []any{}},
		"a relative path":  map[string]any{"trust": []any{"keys.json"}},
		"an unknown field": map[string]any{"trust": []any{filepath.Join(t.TempDir(), "a")}, "shared": true},
	} {
		path := filepath.Join(t.TempDir(), "fleet.json")
		putCfg(t, path, startupDoc(map[string]any{"humanProof": hp}))
		if _, err := loadConfig(path); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

func TestHumanProofConfig_ChangingItNeedsARestart(t *testing.T) {
	a := loadStartupDoc(t, startupDoc(nil))
	b := loadStartupDoc(t, startupDoc(map[string]any{"humanProof": map[string]any{"trust": []any{filepath.Join(t.TempDir(), "k.json")}}}))
	found := false
	for _, n := range restartOnly(a, b) {
		found = found || n == "humanProof"
	}
	if !found {
		t.Fatal("an edit of humanProof reads as applied while the service keeps the old files")
	}
}

func TestHumanProofDoctor_OneRowPerFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	os.WriteFile(good, []byte(`{"v":1,"keys":[{"alg":"ed25519","publicKey":"MCowBQYDK2VwAyEA11l5O7wTooGagnx2rbb7qKSa7gB_SfLQmS2ZuCWtLEg"}]}`), 0o600)
	empty := filepath.Join(dir, "empty.json")
	os.WriteFile(empty, []byte(`{"v":1,"keys":[]}`), 0o600)
	rows := checkHumanProof([]string{good, empty, filepath.Join(dir, "missing.json")})
	want := []rowStatus{statusPass, statusWarn, statusFail}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v", rows)
	}
	for i, r := range rows {
		if r.Status != want[i] || !strings.HasPrefix(r.ID, "humanProof.") {
			t.Errorf("row %d = %+v, want %s", i, r, want[i])
		}
	}
}
