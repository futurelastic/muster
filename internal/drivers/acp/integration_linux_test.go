package acp

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// The real agent, when this machine has it and the run asks for it
// (FLEET_OPENCODE_INTEGRATION=1). It needs no credential and costs nothing: the
// tests of a turn use a model that is a server of the test. It is what keeps the
// stand-in honest.
func realRig(t *testing.T) (*rig, Config) {
	t.Helper()
	if os.Getenv("FLEET_OPENCODE_INTEGRATION") != "1" {
		t.Skip("set FLEET_OPENCODE_INTEGRATION=1 to run against the installed agent")
	}
	binary, err := exec.LookPath("opencode")
	must(t, err)
	r, cfg := sessionRig(t)
	// The service's own bounds, with no probe beside what a test counts.
	bounds := defaultLimits()
	bounds.probe = nil
	cfg.Binary, cfg.limits = binary, &bounds
	return r, cfg
}

func TestRealAgent_CreatedAndClosed(t *testing.T) {
	r, cfg := realRig(t)
	d := open(t, cfg)
	if _, why, refused := d.RuntimeRefusal(t.Context()); refused {
		t.Fatal(why)
	}
	s := mustCreate(t, d, in(t.TempDir()))
	if !strings.HasPrefix(s.ID, "ses_") || s.State.Status != fleet.StatusIdle {
		t.Errorf("the create answered %+v", s)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// The agent takes the configuration of a session that asks nobody.
func TestRealAgent_AModeThatAsksNobody(t *testing.T) {
	r, cfg := realRig(t)
	d := open(t, cfg)
	spec := in(t.TempDir())
	spec.PermissionMode = "bypass"
	s := mustCreate(t, d, spec)
	if s.State.PermissionMode != "bypass" {
		t.Errorf("the session reads %q", s.State.PermissionMode)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

func TestRealAgent_ARefusedGuard(t *testing.T) {
	for name, c := range map[string]struct{ source, says string }{
		"it does not parse":   {brokenPlugin, "did not load"},
		"it throws":           {`export default async () => { throw new Error("no") }`, "did not load"},
		"it exports two":      {`export default async () => ({"tool.execute.before": async () => {}}); export const b = async () => ({})`, "did not load"},
		"it has no such hook": {watcherPlugin, "would check no tool call"},
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := realRig(t)
			r.plugin(c.source)
			d := open(t, cfg)
			_, err := create(d, in(t.TempDir()))
			if kind, _ := kindOf(err); kind != fleet.ErrorUnsupported || !strings.Contains(err.Error(), c.says) {
				t.Errorf("the create answered %v", err)
			}
			r.nothingLeft(d, "the refusal")
		})
	}
}

func TestRealAgent_AModel(t *testing.T) {
	r, cfg := realRig(t)
	d := open(t, cfg)
	spec := in(t.TempDir())
	spec.Model = "nope/nothing"
	_, err := create(d, spec)
	if kind, _ := kindOf(err); kind != fleet.ErrorInvalid {
		t.Errorf("an unknown model answered %v", err)
	}
	r.nothingLeft(d, "the refused model")
}

// The agent names its models to a probe (muster #919), a create takes one of
// them, and nothing of the probe stays.
func TestRealAgent_ListsItsModels(t *testing.T) {
	r, cfg := realRig(t)
	cfg.limits.probe = defaultLimits().probe
	d := open(t, cfg)
	got := waitModels(t, d)
	r.nothingLeft(d, "the probe")
	spec := in(t.TempDir())
	spec.Model = got.IDs[len(got.IDs)-1]
	s := mustCreate(t, d, spec)
	mustClose(t, d, s)
}
