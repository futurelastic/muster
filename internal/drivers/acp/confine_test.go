package acp

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
)

// What differs on macOS is decided from the platform and the developer directory,
// so it is checked on every platform.
func TestPlan_OnMacOS(t *testing.T) {
	d := &Driver{goos: "darwin", binary: "/opt/agent/bin/agent", stateDir: "/var/state", support: &fleet.SandboxSupport{},
		toolchain: func() (string, string) {
			return "/Applications/Xcode_9.app/Contents/Developer", "/Library/Developer/CommandLineTools"
		}}
	c := &confinement{support: d.support, network: fleet.SandboxNetworkClosed, cwd: "/work"}
	p, env := d.plan(c, "/var/state/acp/a/sessions/k", "")
	if p.Network != fleet.SandboxNetworkClosed || p.Mechanism != "" || p.Session != nil {
		t.Errorf("planned %+v", p)
	}
	if env[sandbox.DeveloperDirEnv] != "/Library/Developer/CommandLineTools" ||
		env[sandbox.XcrunDBEnv] != "/var/state/acp/a/sessions/k/home/tmp/xcrun_db" {
		t.Errorf("the environment gets %v", env)
	}
	if !slices.Contains(p.Write, "/work") || !slices.Contains(p.Write, "/var/state/acp/a/sessions/k/home") ||
		!slices.Contains(p.Write, "/var/state/acp/a/sessions/k/receipt") || len(p.Write) != 3 {
		t.Errorf("writable %v", p.Write)
	}
}

// A grant inside a writable one is left out: the session could put a link in its
// place, and it adds nothing.
func TestPlan_NoGrantInsideAWritableOne(t *testing.T) {
	root := t.TempDir()
	at := func(parts ...string) string {
		dir := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	work, other, beside := at("work"), at("other"), at("work-beside")
	sub, notes, deep := at("work", "sub"), at("work", "notes"), at("other", "deep", "er")
	d := &Driver{goos: "linux", binary: "/opt/agent/bin/agent", stateDir: at("state"), support: &fleet.SandboxSupport{Mechanism: sandbox.MechanismLinux}}
	c := &confinement{support: d.support, network: fleet.SandboxNetworkOpen, cwd: work,
		write: []string{sub, other}, read: []string{notes, deep, beside}}
	p, _ := d.plan(c, at("state", "session"), "")
	for _, gone := range []string{sub, notes, deep} {
		if slices.Contains(p.Write, gone) || slices.Contains(p.Read, gone) {
			t.Errorf("%s is granted by itself: read %v, write %v", gone, p.Read, p.Write)
		}
	}
	for _, kept := range []string{work, other} {
		if !slices.Contains(p.Write, kept) || !slices.Contains(p.Read, kept) {
			t.Errorf("%s is not granted: read %v, write %v", kept, p.Read, p.Write)
		}
	}
	if !slices.Contains(p.Read, beside) {
		t.Errorf("%s is not inside a writable folder and was left out: %v", beside, p.Read)
	}
}

// The postures declared are the ones the agent works under.
func TestHostSandbox(t *testing.T) {
	both := []fleet.SandboxNetwork{fleet.SandboxNetworkOpen, fleet.SandboxNetworkClosed}
	for _, c := range []struct {
		mechanism string
		harness   bool
		want      []fleet.SandboxNetwork
	}{
		{sandbox.MechanismLinux, false, []fleet.SandboxNetwork{fleet.SandboxNetworkOpen}},
		{sandbox.Mechanism, false, both},
		// DeepSeek Harness opens no listener of its own, so Linux offers a
		// closed network too (muster #819).
		{sandbox.MechanismLinux, true, both},
		{sandbox.Mechanism, true, both},
	} {
		got, why := hostSandbox(func() (*fleet.SandboxSupport, string) {
			return &fleet.SandboxSupport{Mechanism: c.mechanism, Network: both,
				PackageCache: []fleet.PackageCacheMode{fleet.PackageCachePrivate}}, ""
		}, profile{harness: c.harness})
		if why != "" || !slices.Equal(got.Network, c.want) || len(got.PackageCache) != 0 {
			t.Errorf("%s harness=%v: declared %+v (%q)", c.mechanism, c.harness, got, why)
		}
	}
}
