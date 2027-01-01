package sessionenv

import (
	"os"
	"path/filepath"
	"testing"

	fleet "github.com/futurelastic/muster"
)

func TestSupplies(t *testing.T) {
	usable := writeValue(t, "secret-value")
	empty := writeValue(t, "")
	absent := filepath.Join(t.TempDir(), "missing")
	templatedDir := t.TempDir()
	templated := filepath.Join(templatedDir, "{agent}-key")
	if err := os.WriteFile(ResolveFromFile(templated, "reviewer"), []byte("value"), 0o600); err != nil {
		t.Fatal(err)
	}

	rt := fleet.RuntimeId("opencode")
	spec := fleet.SessionSpec{
		AgentSpec: &fleet.AgentSpec{Name: "reviewer"},
		Marker:    "blue",
	}

	for name, c := range map[string]struct {
		entries []Entry
		query   string
		spec    fleet.SessionSpec
		runtime fleet.RuntimeId
		want    Supply
	}{
		"usable file": {
			entries: []Entry{{Name: "KEY", FromFile: usable}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplySupplied,
		},
		"absent file": {
			entries: []Entry{{Name: "KEY", FromFile: absent}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplyMissing,
		},
		"unusable file": {
			entries: []Entry{{Name: "KEY", FromFile: empty}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplyMissing,
		},
		"another name": {
			entries: []Entry{{Name: "OTHER", FromFile: usable}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplyMissing,
		},
		"no entries": {
			entries: nil,
			query:   "KEY", spec: spec, runtime: rt, want: SupplyMissing,
		},
		"runtime matches": {
			entries: []Entry{{Name: "KEY", FromFile: usable, AppliesTo: Scope{Runtimes: []string{"opencode"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplySupplied,
		},
		"runtime differs": {
			entries: []Entry{{Name: "KEY", FromFile: usable, AppliesTo: Scope{Runtimes: []string{"codex"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplyMissing,
		},
		"empty runtime never matches a scoped entry": {
			entries: []Entry{{Name: "KEY", FromFile: usable, AppliesTo: Scope{Runtimes: []string{"opencode"}}}},
			query:   "KEY", spec: spec, runtime: "", want: SupplyMissing,
		},
		"agent list matches agentSpec name": {
			entries: []Entry{{Name: "KEY", FromFile: usable, AppliesTo: Scope{Agents: []string{"reviewer"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplySupplied,
		},
		"agent list differs": {
			entries: []Entry{{Name: "KEY", FromFile: usable, AppliesTo: Scope{Agents: []string{"builder"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplyMissing,
		},
		"marker list matches": {
			entries: []Entry{{Name: "KEY", FromFile: usable, AppliesTo: Scope{Markers: []string{"blue"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplySupplied,
		},
		"marker list differs": {
			entries: []Entry{{Name: "KEY", FromFile: usable, AppliesTo: Scope{Markers: []string{"green"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplyMissing,
		},
		"agents and markers is OR": {
			entries: []Entry{{Name: "KEY", FromFile: usable, AppliesTo: Scope{Agents: []string{"other"}, Markers: []string{"blue"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplySupplied,
		},
		"templated file present for agent": {
			entries: []Entry{{Name: "KEY", FromFile: templated}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplySupplied,
		},
		"templated file absent for agent": {
			entries: []Entry{{Name: "KEY", FromFile: templated}},
			query:   "KEY", spec: fleet.SessionSpec{AgentSpec: &fleet.AgentSpec{Name: "builder"}}, runtime: rt, want: SupplyMissing,
		},
		"templated session names no agent": {
			entries: []Entry{{Name: "KEY", FromFile: templated}},
			query:   "KEY", spec: fleet.SessionSpec{}, runtime: rt, want: SupplyMissing,
		},
		"templated agent not a safe segment": {
			entries: []Entry{{Name: "KEY", FromFile: templated}},
			query:   "KEY", spec: fleet.SessionSpec{AgentSpec: &fleet.AgentSpec{Name: "../reviewer"}}, runtime: rt, want: SupplyMissing,
		},
		"fromSession is always supplied": {
			entries: []Entry{{Name: "KEY", FromSession: SessionRef}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplySupplied,
		},
		"exceptUnder with usable file depends on folder": {
			entries: []Entry{{Name: "KEY", FromFile: usable, AppliesTo: Scope{ExceptUnder: []string{"/w"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplyDependsOnFolder,
		},
		"exceptUnder with missing file stays missing": {
			entries: []Entry{{Name: "KEY", FromFile: absent, AppliesTo: Scope{ExceptUnder: []string{"/w"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplyMissing,
		},
		"exceptUnder with fromSession depends on folder": {
			entries: []Entry{{Name: "KEY", FromSession: SessionID, AppliesTo: Scope{ExceptUnder: []string{"/w"}}}},
			query:   "KEY", spec: spec, runtime: rt, want: SupplyDependsOnFolder,
		},
		"supplied wins over depends": {
			entries: []Entry{
				{Name: "KEY", FromFile: usable, AppliesTo: Scope{ExceptUnder: []string{"/w"}}},
				{Name: "KEY", FromFile: usable},
			},
			query: "KEY", spec: spec, runtime: rt, want: SupplySupplied,
		},
		"depends wins over missing": {
			entries: []Entry{
				{Name: "KEY", FromFile: absent},
				{Name: "KEY", FromFile: usable, AppliesTo: Scope{ExceptUnder: []string{"/w"}}},
			},
			query: "KEY", spec: spec, runtime: rt, want: SupplyDependsOnFolder,
		},
	} {
		if got := Supplies(c.entries, c.query, c.spec, c.runtime); got != c.want {
			t.Errorf("%s: Supplies = %v, want %v", name, got, c.want)
		}
	}
}

func TestSupplyString(t *testing.T) {
	for s, want := range map[Supply]string{
		SupplyMissing:         "missing",
		SupplySupplied:        "supplied",
		SupplyDependsOnFolder: "depends-on-folder",
	} {
		if got := s.String(); got != want {
			t.Errorf("Supply(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}
