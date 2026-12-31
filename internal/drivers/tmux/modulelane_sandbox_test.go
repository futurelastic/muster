package tmux

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/delivery/modclient/modtest"
	"github.com/futurelastic/muster/internal/sandbox"
)

// linuxModRig is a module rig whose host measures as the Linux sandbox
// mechanism, with a launcher named. The launcher is process-wide, so these
// tests do not run in parallel. It also makes the directories a Linux create
// needs: the session's cwd, its config directory and the service's state.
func linuxModRig(t *testing.T, o rigOptions) (*modRig, string) {
	t.Helper()
	prev := sandbox.Launcher()
	sandbox.SetLauncher(testLauncher)
	t.Cleanup(func() { sandbox.SetLauncher(prev) })
	base := t.TempDir()
	if r, err := filepath.EvalSymlinks(base); err == nil {
		base = r
	}
	home := filepath.Join(base, "home")
	cfg := filepath.Join(home, ".claude")
	work := filepath.Join(base, "work")
	stateDir := filepath.Join(base, "state")
	for _, dir := range []string{cfg, work, stateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	o.driverOpts = append(o.driverOpts,
		WithRecordRoot(filepath.Join(cfg, agentProjectsDir)),
		WithSandbox(SandboxOptions{Root: filepath.Join(stateDir, "sandbox"), ConfigDir: cfg, Home: home}),
	)
	r := newModRig(t, o)
	m := &r.d.sandboxMeasured
	m.mu.Lock()
	m.sup, m.prog, m.why, m.at, m.valid = linuxSupport(), testAgentPath, "", r.d.now(), true
	m.mu.Unlock()
	return r, work
}

// A Linux sandbox denies creating the unix socket a module lane needs, so its
// first prompt must take the terminal path as soon as the session is ready —
// not after the attach window has run out waiting for a lane that cannot come up
// (#1043). The module is never asked for a lane at all.
func TestInitialPrompt_LinuxSandboxSkipsTheLaneAndTakesTheTerminal(t *testing.T) {
	stuck := modtest.JSON(map[string]any{"live": false, "state": "prepared", "reason": "socket-missing", "sinceMs": 1})
	r, work := linuxModRig(t, rigOptions{
		behaviour: modtest.Behaviour{Ops: map[string]modtest.OpScript{
			"attach": {Results: []json.RawMessage{stuck}},
		}},
		tune: func(c *ModulesConfig) {
			c.AttachRetryEvery = time.Hour
			c.AttachWait, c.ReadyWait = 100*time.Millisecond, 100*time.Millisecond
		},
	})
	const prompt = "start on the issue"
	spec := fleet.SessionSpec{
		Name: "sandboxed", Cwd: fleet.AbsolutePath(work), Prompt: prompt,
		Sandbox: &fleet.SandboxSpec{},
	}
	sess, err := r.d.Create(context.Background(), testCaller, "key-sandboxed", spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	r.addPane(sess.ID, work)

	var rec createRecord
	waitFor(t, "the prompt to be resolved on the terminal", func() bool {
		rec, _ = r.d.createRecordFor(sess.ID, work)
		return rec.PromptOutcome != ""
	})
	if rec.PromptOutcome != string(fleet.OutcomeQueued) {
		t.Errorf("record = %+v, want queued", rec)
	}
	if got := r.mux.pastedPayloads(); len(got) != 1 || got[0] != prompt || r.sends() != 0 {
		t.Errorf("pasted %q, module sends = %d; want the prompt typed once and nothing on the lane", got, r.sends())
	}
	lane, ok := r.record(sess.ID)
	if !ok || lane.Module != "" || !strings.Contains(lane.Reason, "Linux sandbox") {
		t.Errorf("lane record = %+v (present=%v), want a terminal lane naming the Linux sandbox", lane, ok)
	}
	if n := r.fake.CountOp("prepare-launch"); n != 0 {
		t.Errorf("module got %d prepare-launch call(s); a Linux-sandboxed session must not offer a lane", n)
	}
	if n := r.fake.CountOp("attach"); n != 0 {
		t.Errorf("module got %d attach call(s); a Linux-sandboxed session must not offer a lane", n)
	}
}

// The other side of the rule: without a sandbox, a lane that comes up while
// the prompt is held still carries it, once, and the terminal is untouched.
func TestInitialPrompt_NonSandboxedLateLaneStillCarriesItOnce(t *testing.T) {
	r := newModRig(t, rigOptions{
		tune: func(c *ModulesConfig) {
			c.AttachRetryEvery = 10 * time.Millisecond
			c.AttachWait, c.ReadyWait = 100*time.Millisecond, 100*time.Millisecond
		},
	})
	// The first attach reports the lane prepared; later polls wait until the test
	// ends, so bringing the lane up by hand is not overwritten by a retry.
	var attaches atomic.Int32
	later := newGate()
	r.fake.SetHandler(func(req modtest.Request) (any, *modtest.WireError, time.Duration) {
		if req.Op != "attach" {
			return nil, nil, 0
		}
		if attaches.Add(1) == 1 {
			return map[string]any{"live": false, "state": "prepared", "reason": "socket-missing", "sinceMs": 1}, nil, 0
		}
		later.wait(req.Ctx)
		return nil, nil, 0
	})
	const prompt = "start on the issue"
	cwd := "/work/lane-late"
	sess, err := r.d.Create(context.Background(), testCaller, "key-late",
		fleet.SessionSpec{Name: "lane-late", Cwd: fleet.AbsolutePath(cwd), Prompt: prompt})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	r.addPane(sess.ID, cwd)

	var held createRecord
	waitFor(t, "the prompt to be held for the lane", func() bool {
		rec, _ := r.d.createRecordFor(sess.ID, cwd)
		held = rec
		return rec.PromptOutcome == "" && strings.Contains(rec.PromptEvidence, "delivery lane")
	})
	if held.PromptWaitingOn != string(fleet.WaitingStarting) {
		t.Fatalf("record = %+v, want pending on starting", held)
	}
	waitFor(t, "the first attach to report the lane prepared", func() bool {
		lane, ok := r.record(sess.ID)
		return ok && lane.State == laneStatePrepared && lane.Reason == "socket-missing"
	})
	laneUp(r, sess.ID)

	var rec createRecord
	waitFor(t, "the prompt to be carried by the later lane", func() bool {
		rec, _ = r.d.createRecordFor(sess.ID, cwd)
		return rec.PromptOutcome != ""
	})
	if rec.PromptOutcome != string(fleet.OutcomeQueued) {
		t.Errorf("record = %+v, want queued", rec)
	}
	if r.sends() != 1 || r.pastes() != 0 || r.lastSendText() != prompt {
		t.Errorf("module sends = %d, pastes = %d, last send = %q; want the lane to carry it once and the terminal untouched",
			r.sends(), r.pastes(), r.lastSendText())
	}
}

func TestDeliveryLaneBlockedBySandbox(t *testing.T) {
	boxed := fleet.SessionSpec{Sandbox: &fleet.SandboxSpec{}}
	for _, tc := range []struct {
		name string
		spec fleet.SessionSpec
		mech string
		want bool
	}{
		{"no sandbox", fleet.SessionSpec{}, "", false},
		{"linux sandbox", boxed, sandbox.MechanismLinux, true},
		{"macos sandbox", boxed, "", false},
		{"other mechanism", boxed, sandbox.Mechanism, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := deliveryLaneBlockedBySandbox(tc.spec, tc.mech) != ""
			if got != tc.want {
				t.Errorf("blocked = %v, want %v", got, tc.want)
			}
		})
	}
}
