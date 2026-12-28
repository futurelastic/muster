package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// muster #735: the accountChanged setting.
func TestAccountChangedSetting(t *testing.T) {
	load := func(t *testing.T, body string) (*fileConfig, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.json")
		// A file with no principal is refused whatever else it says.
		body = `{"principals":[{"name":"op","token":"tok","grants":["read"]}]` + body + `}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig(path)
	}
	for body, continues := range map[string]bool{
		``:                             false,
		`,"accountChanged":""`:         false,
		`,"accountChanged":"ask"`:      false,
		`,"accountChanged":"continue"`: true,
	} {
		cfg, err := load(t, body)
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if got := cfg.continuesAccountChanged(); got != continues {
			t.Errorf("%s: continues = %v, want %v", body, got, continues)
		}
	}
	for _, body := range []string{`,"accountChanged":"yes"`, `,"accountChanged":"Continue"`, `,"accountChanged":true`} {
		if _, err := load(t, body); err == nil {
			t.Errorf("%s: loaded, want a refusal", body)
		}
	}
	if (*fileConfig)(nil).continuesAccountChanged() {
		t.Error("no configuration file continues")
	}
}

func TestAccountChangedContinueNeedsAStateDirectory(t *testing.T) {
	cfg := &fileConfig{AccountChanged: accountChangedContinue}
	if err := validateConfigExtras(cfg, func(string) string { return "" }); err == nil {
		t.Error("continue with no state directory passed")
	}
	dir := t.TempDir()
	env := func(k string) string {
		if k == "FLEET_STATE_DIR" {
			return dir
		}
		return ""
	}
	if err := validateConfigExtras(cfg, env); err != nil {
		t.Errorf("continue with a state directory: %v", err)
	}
}

func TestAccountChangedIsRestartOnly(t *testing.T) {
	ask, cont := &fileConfig{AccountChanged: accountChangedAsk}, &fileConfig{AccountChanged: accountChangedContinue}
	for name, tc := range map[string]struct {
		running, next *fileConfig
		restart       bool
	}{
		"absent to ask":      {&fileConfig{}, ask, false},
		"ask to continue":    {ask, cont, true},
		"continue to absent": {cont, &fileConfig{}, true},
		"no change":          {cont, cont, false},
	} {
		if got := slices.Contains(restartOnly(tc.running, tc.next), "accountChanged"); got != tc.restart {
			t.Errorf("%s: restart = %v, want %v", name, got, tc.restart)
		}
	}
}
