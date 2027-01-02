package kit

import (
	"encoding/json"
	"strings"
	"testing"
)

func boolptr(b bool) *bool { return &b }

func TestSwitchCapReadsPresence(t *testing.T) {
	var caps Capabilities
	if err := json.Unmarshal([]byte(`{"switch":{"model":{"values":["opus","haiku"]}}}`), &caps); err != nil {
		t.Fatal(err)
	}
	if !caps.Switch.HasModel() || caps.Switch.HasEffort() {
		t.Fatalf("switch = %+v", caps.Switch)
	}
	if len(caps.Switch.Model.Values) != 2 || caps.Switch.Model.Values[1] != "haiku" {
		t.Fatalf("values = %v", caps.Switch.Model.Values)
	}
	var none Capabilities
	if err := json.Unmarshal([]byte(`{}`), &none); err != nil {
		t.Fatal(err)
	}
	if none.Switch.HasModel() || none.Switch.HasEffort() {
		t.Fatalf("an absent switch must offer nothing: %+v", none.Switch)
	}
}

func TestExpectedSandboxMechanism(t *testing.T) {
	cases := map[string]string{
		"darwin":  "macos-sandbox-exec",
		"linux":   "linux-landlock-seccomp",
		"windows": "",
		"":        "",
	}
	for goos, want := range cases {
		if got := ExpectedSandboxMechanism(goos); got != want {
			t.Errorf("ExpectedSandboxMechanism(%q) = %q, want %q", goos, got, want)
		}
	}
}

func TestValidStatus(t *testing.T) {
	for _, s := range SessionStatuses {
		if !ValidStatus(s) {
			t.Errorf("status %q not valid", s)
		}
	}
	if ValidStatus("running") {
		t.Errorf("unknown status accepted")
	}
}

func TestCheckP2(t *testing.T) {
	m := &Machines{Items: []MachineItem{
		{Machine: "self", Self: true, Status: "ok", Peer: PeerStanding{ListsMeBack: boolptr(true)}},
		{Machine: "peer", Status: "ok", Peer: PeerStanding{ListsMeBack: boolptr(true)}},
	}}
	if got := CheckP2(m, []string{"peer"}); len(got) != 0 {
		t.Fatalf("healthy fleet produced %v", got)
	}

	// A missing machine is fatal.
	got := CheckP2(m, []string{"peer", "ghost"})
	if len(got) != 1 || !got[0].Fatal || got[0].Machine != "ghost" {
		t.Fatalf("missing machine = %+v", got)
	}

	// A peer that does not list us back is fatal.
	m2 := &Machines{Items: []MachineItem{{Machine: "peer", Status: "ok", Peer: PeerStanding{ListsMeBack: boolptr(false)}}}}
	got = CheckP2(m2, []string{"peer"})
	if len(got) != 1 || !got[0].Fatal {
		t.Fatalf("unlisted peer = %+v", got)
	}
}

func TestCheckP2DefaultsToNonSelfPeers(t *testing.T) {
	m := &Machines{Items: []MachineItem{
		{Machine: "self", Self: true, Status: "ok"},
		{Machine: "peer", Status: "ok", Peer: PeerStanding{ListsMeBack: boolptr(true)}},
	}}
	if got := CheckP2(m, nil); len(got) != 0 {
		t.Fatalf("default peers = %+v", got)
	}
}

func TestCheckP2VersionSkewIsAWarning(t *testing.T) {
	v1, v2 := "1.0", "2.0"
	m := &Machines{Items: []MachineItem{
		{Machine: "a", Self: true, Status: "ok", Build: Build{Version: &v1, Revision: "aaa"}},
		{Machine: "b", Status: "ok", Build: Build{Version: &v2, Revision: "bbb"}, Peer: PeerStanding{ListsMeBack: boolptr(true)}},
	}}
	got := CheckP2(m, []string{"b"})
	if len(got) != 1 || !got[0].Warning || got[0].Fatal {
		t.Fatalf("skew = %+v", got)
	}
}

func TestCheckP3MechanismMismatchIsFatal(t *testing.T) {
	rows := []RuntimeRow{{
		Machine: "a", Runtime: "claude-code", Status: "available",
		Capabilities: Capabilities{Sandbox: &SandboxCap{Mechanism: "workspace-write"}},
	}}
	got := CheckP3(rows, map[MachineID]string{"a": "darwin"})
	if len(got) != 1 || !got[0].Fatal {
		t.Fatalf("mismatch = %+v", got)
	}
	// The right mechanism passes.
	rows[0].Capabilities.Sandbox.Mechanism = "macos-sandbox-exec"
	if got := CheckP3(rows, map[MachineID]string{"a": "darwin"}); len(got) != 0 {
		t.Fatalf("correct mechanism = %+v", got)
	}
}

func TestCheckP3SandboxUnavailableIsAWarning(t *testing.T) {
	// A driver that cannot confine omits `capabilities.sandbox` and may name a
	// sentence saying why. There is no mechanism to compare, so it is a warning.
	rows := []RuntimeRow{{
		Machine: "a", Runtime: "claude-code", Status: "available",
		Capabilities: Capabilities{
			SandboxUnavailable: "sandbox-exec not permitted by seatbelt profile",
		},
	}}
	got := CheckP3(rows, map[MachineID]string{"a": "darwin"})
	if len(got) != 1 || !got[0].Warning || got[0].Fatal {
		t.Fatalf("unavailable = %+v", got)
	}
	if !strings.Contains(got[0].Detail, "sandbox-exec not permitted") {
		t.Errorf("detail = %q, want the service's sentence", got[0].Detail)
	}
}

// TestCheckP3AvailableStatusIsHealthy pins the wire word: the service reports
// an available runtime as `available`, and an omitted status means the same.
// A check that only knew `ok` would warn on every healthy runtime.
func TestCheckP3AvailableStatusIsHealthy(t *testing.T) {
	for _, status := range []string{"available", ""} {
		rows := []RuntimeRow{{
			Machine: "a", Runtime: "claude-code", Status: status,
			Capabilities: Capabilities{Sandbox: &SandboxCap{Mechanism: "macos-sandbox-exec"}},
		}}
		if got := CheckP3(rows, map[MachineID]string{"a": "darwin"}); len(got) != 0 {
			t.Fatalf("status %q = %+v", status, got)
		}
	}
	rows := []RuntimeRow{{
		Machine: "a", Runtime: "claude-code", Status: "unavailable",
		Capabilities: Capabilities{Sandbox: &SandboxCap{Mechanism: "macos-sandbox-exec"}},
	}}
	if got := CheckP3(rows, map[MachineID]string{"a": "darwin"}); len(got) != 1 || !got[0].Warning {
		t.Fatalf("unavailable = %+v", got)
	}
}

func TestCheckP3UnknownOSSkipsMechanismCheck(t *testing.T) {
	rows := []RuntimeRow{{
		Machine: "a", Runtime: "x", Status: "available",
		Capabilities: Capabilities{Sandbox: &SandboxCap{Mechanism: "anything"}},
	}}
	if got := CheckP3(rows, map[MachineID]string{}); len(got) != 0 {
		t.Fatalf("unknown OS = %+v", got)
	}
}

func TestCheckP3UnavailableRuntimeIsAWarning(t *testing.T) {
	rows := []RuntimeRow{{Machine: "a", Runtime: "x", Status: "unavailable", Reason: "not installed"}}
	got := CheckP3(rows, nil)
	if len(got) != 1 || !got[0].Warning {
		t.Fatalf("unavailable runtime = %+v", got)
	}
}

func TestCheckP5EntryCoreMissingIsFatal(t *testing.T) {
	w := &Whoami{Grants: []string{"read", "create"}} // send, close missing
	got := CheckP5(w)
	var fatal int
	for _, f := range got {
		if f.Check != "P5" {
			t.Errorf("check = %q", f.Check)
		}
		if f.Fatal {
			fatal++
		}
	}
	if fatal != 2 {
		t.Fatalf("fatal findings = %d, want 2: %+v", fatal, got)
	}
}

func TestCheckP5PeerIsNeverFatal(t *testing.T) {
	w := &Whoami{Grants: nil}
	for _, f := range CheckP5For(w, "peer") {
		if f.Fatal {
			t.Fatalf("peer finding is fatal: %+v", f)
		}
	}
}

func TestCheckP5CompleteIsClean(t *testing.T) {
	all := []string{"read", "create", "send", "close", "record", "rename", "label", "relay", "interrupt", "model", "effort"}
	if got := CheckP5(&Whoami{Grants: all}); len(got) != 0 {
		t.Fatalf("complete principal = %+v", got)
	}
}

func TestCapabilitySandboxAccessors(t *testing.T) {
	var none Capabilities
	if none.HasSandbox() || none.SupportsNetwork(SandboxNetworkClosed) || none.SupportsPackageCache(PackageCachePrivate) {
		t.Fatalf("a runtime with no sandbox offered confinement: %+v", none)
	}
	caps := Capabilities{Sandbox: &SandboxCap{
		Network:      []string{"open", "closed"},
		PackageCache: []string{"private"},
	}}
	if !caps.HasSandbox() {
		t.Error("HasSandbox = false with a sandbox declared")
	}
	if !caps.SupportsNetwork(SandboxNetworkClosed) || !caps.SupportsPackageCache(PackageCachePrivate) {
		t.Errorf("declared facilities not reported: %+v", caps.Sandbox)
	}
	if caps.SupportsNetwork(SandboxNetwork("sideways")) || caps.SupportsPackageCache(PackageCacheShared) {
		t.Errorf("an undeclared facility was reported: %+v", caps.Sandbox)
	}
}

func TestUnattendedEnforceable(t *testing.T) {
	var absent *PostureSupport
	if absent.UnattendedEnforceable() {
		t.Error("an absent posture read as enforceable")
	}
	if (&PostureSupport{}).UnattendedEnforceable() {
		t.Error("a posture that forbids unattended read as enforceable")
	}
	if !(&PostureSupport{Unattended: true}).UnattendedEnforceable() {
		t.Error("an enforceable unattended posture read as not")
	}
}

func TestUnscopedSandboxPolicy(t *testing.T) {
	unefDefault := RuntimeSandboxPolicy{Mode: "default", Network: "closed", Enforceable: false}
	if got := UnscopedSandboxPolicy([]RuntimeSandboxPolicy{unefDefault}); got != nil {
		t.Errorf("an unenforceable default rule was read as confining N: %+v", got)
	}

	required := RuntimeSandboxPolicy{Mode: "required", Network: "closed", Enforceable: false}
	if got := UnscopedSandboxPolicy([]RuntimeSandboxPolicy{required}); got == nil {
		t.Error("a required rule did not confine N, though the create would be refused")
	}

	enforceableDefault := RuntimeSandboxPolicy{Mode: "default", Network: "open", Enforceable: true}
	if got := UnscopedSandboxPolicy([]RuntimeSandboxPolicy{enforceableDefault}); got == nil {
		t.Error("an enforceable default rule did not confine N")
	}

	scoped := RuntimeSandboxPolicy{Mode: "required", Enforceable: true, AppliesTo: &PolicyScope{Agents: []string{"bot"}}}
	if got := UnscopedSandboxPolicy([]RuntimeSandboxPolicy{scoped}); got != nil {
		t.Errorf("an agent-scoped rule was read as reaching a plain create: %+v", got)
	}
	// An appliesTo with no key this suite knows is still scoped, not everyone.
	unknown := RuntimeSandboxPolicy{Mode: "required", Enforceable: true, AppliesTo: &PolicyScope{}}
	if got := UnscopedSandboxPolicy([]RuntimeSandboxPolicy{unknown}); got != nil {
		t.Errorf("a scoped rule whose keys this suite does not know was read as reaching a plain create: %+v", got)
	}

	// A scoped rule that does not reach N is skipped, but a later unscoped one
	// is not.
	rows := []RuntimeSandboxPolicy{scoped, required}
	if got := UnscopedSandboxPolicy(rows); got == nil || got.Mode != "required" {
		t.Errorf("a later unscoped rule was missed: %+v", got)
	}
}
