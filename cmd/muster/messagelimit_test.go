package main

// muster #750: the per-machine setting that bounds how often messages from
// sessions may start one session's turn. It is read once at start, so a live
// edit must be named as needing a restart.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func messageLimitConfig(t *testing.T, body string) (*fileConfig, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return loadConfig(path)
}

func TestMessageLimitSetting(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want int
		set  bool
	}{
		"absent": {`{"principals":[{"name":"op","token":"tok"}]}`, 20, false},
		"twenty": {`{"principals":[{"name":"op","token":"tok"}],"sessionMessagesPerHour":20}`, 20, true},
		"one":    {`{"principals":[{"name":"op","token":"tok"}],"sessionMessagesPerHour":1}`, 1, true},
		"off":    {`{"principals":[{"name":"op","token":"tok"}],"sessionMessagesPerHour":"off"}`, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := messageLimitConfig(t, tc.body)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.sessionMessagesPerHour(); got != tc.want {
				t.Errorf("bound = %d, want %d", got, tc.want)
			}
			if cfg.SessionMessagesPerHour.set != tc.set {
				t.Errorf("set = %v, want %v", cfg.SessionMessagesPerHour.set, tc.set)
			}
		})
	}

	for name, value := range map[string]string{
		"zero":       `0`,
		"negative":   `-1`,
		"too high":   `1001`,
		"fraction":   `1.5`,
		"wrong word": `"none"`,
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			_, err := messageLimitConfig(t, `{"principals":[{"name":"op","token":"tok"}],"sessionMessagesPerHour":`+value+`}`)
			if err == nil {
				t.Fatalf("loadConfig accepted sessionMessagesPerHour %s", value)
			}
			if !strings.Contains(err.Error(), "sessionMessagesPerHour") {
				t.Errorf("error = %v, want it to name the setting", err)
			}
		})
	}
}

func TestMessageLimitNeedsARestartOnlyWhenItsMeaningChanges(t *testing.T) {
	plain := &fileConfig{}
	twenty := &fileConfig{SessionMessagesPerHour: sessionMessagesPerHour{perHour: 20, set: true}}
	off := &fileConfig{SessionMessagesPerHour: sessionMessagesPerHour{perHour: 0, set: true}}
	ten := &fileConfig{SessionMessagesPerHour: sessionMessagesPerHour{perHour: 10, set: true}}

	if got := restartOnly(plain, twenty); len(got) != 0 {
		t.Errorf("absent -> 20 = %v, want no restart", got)
	}
	if got := restartOnly(twenty, plain); len(got) != 0 {
		t.Errorf("20 -> absent = %v, want no restart", got)
	}
	for name, next := range map[string]*fileConfig{"off": off, "ten": ten} {
		got := restartOnly(plain, next)
		if len(got) != 1 || got[0] != "sessionMessagesPerHour" {
			t.Errorf("absent -> %s = %v, want sessionMessagesPerHour", name, got)
		}
	}
}
