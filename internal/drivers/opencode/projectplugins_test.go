package opencode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/driver"
)

// muster #722: the project's own plugins, named for the answer.

func TestProjectPluginNames(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".opencode/plugin/discovered.ts", "export const Probe = async () => ({})\n")
	write(".opencode/plugins/also.js", "export const Probe = async () => ({})\n")
	write(".opencode/plugin/README.md", "not a plugin\n") // neither .js nor .ts
	write(".opencode/plugin/nested/ignored.js", "export const Probe = async () => ({})\n")
	write("opencode.jsonc", `{
  // a comment the runtime's own config reader allows
  "plugin": ["openai/extra", "./named.js", ["./with-options.js", {"x": 1}]]
}`)

	got := projectPluginNames(root)
	want := []string{
		".opencode/plugin/discovered.ts",
		".opencode/plugins/also.js",
		"openai/extra",
		"./named.js",
		"./with-options.js",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("projectPluginNames = %v, want %v", got, want)
	}
	if names := projectPluginNames(""); names != nil {
		t.Errorf("no working directory = %v, want none", names)
	}
	if names := projectPluginNames(t.TempDir()); len(names) != 0 {
		t.Errorf("a project with no plugins = %v, want none", names)
	}
}

// The configuration's `plugin` entry is a single string too, and a config file
// that cannot be parsed is skipped rather than guessed at.
func TestProjectPluginNames_SingleEntryAndBrokenConfig(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "opencode.json"), []byte(`{"plugin": "openai/single"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := projectPluginNames(root); !reflect.DeepEqual(got, []string{"openai/single"}) {
		t.Errorf("a single plugin = %v, want the one name", got)
	}

	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, "opencode.json"), []byte(`{"plugin": `), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := projectPluginNames(broken); got != nil {
		t.Errorf("an unparseable config = %v, want none", got)
	}
}

func TestPluginNamesPhrase(t *testing.T) {
	if got := pluginNamesPhrase([]string{"a.js"}); got != "`a.js`" {
		t.Errorf("one name = %q", got)
	}
	got := pluginNamesPhrase([]string{"a", "b", "c", "d", "e", "f"})
	if !strings.Contains(got, "`d`") || !strings.Contains(got, "and 2 more") || strings.Contains(got, "`e`") {
		t.Errorf("many names = %q, want four named and the rest counted", got)
	}
}

func TestStartLoadsProjectPlugins(t *testing.T) {
	cases := []struct {
		name   string
		bypass bool
		wire   wireProtocol
		named  bool
		want   bool
	}{
		{"an ordinary 1.x session", false, wire1, false, true},
		{"an ordinary 2.x session with no plugin", false, wire2, false, true},
		{"a 2.x session that names a plugin, kept out by its policy", false, wire2, true, false},
		{"a pre-approved 1.x session, --pure does not stop the project's own", true, wire1, false, true},
		{"a pre-approved 2.x session that names a plugin", true, wire2, true, false},
		{"a pre-approved 2.x session, project config disabled", true, wire2, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := startLoadsProjectPlugins(c.bypass, c.wire, c.named); got != c.want {
				t.Errorf("startLoadsProjectPlugins(%v, %v, %v) = %v, want %v", c.bypass, c.wire, c.named, got, c.want)
			}
		})
	}
}

func TestAddReadinessPluginHint(t *testing.T) {
	root := t.TempDir()
	pluginDir := filepath.Join(root, ".opencode", "plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "probe.js"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// A wrapped readiness timeout gains the hint.
	ready := &driver.StepTimeout{Step: stepReady, Budget: time.Second, Err: context.DeadlineExceeded}
	addReadinessPluginHint(fmt.Errorf("opencode: server did not become ready: %w", ready), root)
	if !strings.Contains(ready.Hint, "probe.js") {
		t.Errorf("Hint = %q, want it to name the project's plugin", ready.Hint)
	}

	// A different step is not the readiness wait, so it gains nothing.
	other := &driver.StepTimeout{Step: stepCatalog, Err: context.DeadlineExceeded}
	addReadinessPluginHint(fmt.Errorf("create: %w", other), root)
	if other.Hint != "" {
		t.Errorf("a catalog timeout gained a hint: %q", other.Hint)
	}

	// A project with no plugins changes nothing.
	bare := &driver.StepTimeout{Step: stepReady, Budget: time.Second, Err: context.DeadlineExceeded}
	addReadinessPluginHint(bare, t.TempDir())
	if bare.Hint != "" {
		t.Errorf("a project with no plugins gained a hint: %q", bare.Hint)
	}

	// Anything that is not a step timeout gains nothing, and does not panic.
	addReadinessPluginHint(errors.New("boom"), root)
}
