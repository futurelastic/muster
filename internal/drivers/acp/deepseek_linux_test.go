package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// deepseekSessionRig is a rig whose agent is the DeepSeek Harness stand-in with
// a guard that is a package: the plugin's files carry a package.json naming it
// (muster #819).
func deepseekSessionRig(t *testing.T, sc script) (*rig, Config) {
	t.Helper()
	r := newRig(t)
	r.deepseekPlugin(dshGuardPlugin)
	r.deepseekScript(sc)
	t.Cleanup(func() { r.nothingRuns("the test") })
	return r, r.deepseekConfig()
}

// muster #819: a DeepSeek Harness create is refused, with the reason, when its
// guard is missing, cannot be loaded, registers no final guard check, is not
// required by the acp row's inject, or answers with another start's receipt.
func TestDeepseek_CreateRefusedWithoutItsGuard(t *testing.T) {
	unsupported := func(says string, ran bool, setup func(*rig, *Config)) struct {
		setup func(*rig, *Config)
		kind  fleet.ErrorKind
		says  string
		ran   bool
	} {
		return struct {
			setup func(*rig, *Config)
			kind  fleet.ErrorKind
			says  string
			ran   bool
		}{setup: setup, kind: fleet.ErrorUnsupported, says: says, ran: ran}
	}
	setPackage := func(r *rig, text string) {
		r.t.Helper()
		must(r.t, os.WriteFile(filepath.Join(r.own, "package.json"), []byte(text), 0o600))
	}
	for name, c := range map[string]struct {
		setup func(*rig, *Config)
		kind  fleet.ErrorKind
		says  string
		ran   bool
	}{
		"no guard service is named": unsupported("no guard service is named", false, func(_ *rig, cfg *Config) {
			cfg.GuardService = ""
		}),
		"the guard service is not a plain name": unsupported("must be a plain service name", false, func(_ *rig, cfg *Config) {
			cfg.GuardService = "not a service!"
		}),
		"the guard has no package.json": unsupported(`missing the file "package.json"`, false, func(r *rig, _ *Config) {
			must(r.t, os.Remove(filepath.Join(r.own, "package.json")))
		}),
		"the guard package has no name": unsupported("names no package", false, func(r *rig, _ *Config) {
			setPackage(r, `{"type":"module","main":"guard.js"}`)
		}),
		"the guard package is not a plain name": unsupported("not a plain package name", false, func(r *rig, _ *Config) {
			setPackage(r, `{"name":"../bad","type":"module","main":"guard.js"}`)
		}),
		"the guard fails to load": unsupported("the guard did not load", true, func(r *rig, _ *Config) {
			r.deepseekPlugin(brokenPlugin)
		}),
		"the guard registers no final guard check": unsupported("registered no final guard check", true, func(r *rig, _ *Config) {
			r.deepseekPlugin(dshWatcherPlugin)
		}),
		"the guard is not required by the acp row's inject": unsupported("must be required by the acp row's inject", true, func(r *rig, _ *Config) {
			r.deepseekScript(script{NoGuardInject: true})
		}),
		"the receipt is an old one": unsupported("not the one of this start", true, func(r *rig, _ *Config) {
			r.deepseekScript(script{StaleReceipt: true})
		}),
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := deepseekSessionRig(t, script{})
			c.setup(r, &cfg)
			d := open(t, cfg)
			_, err := create(d, in(t.TempDir()))
			if kind, _ := kindOf(err); err == nil || kind != c.kind || !strings.Contains(err.Error(), c.says) {
				t.Errorf("the create answered %q (%v), want %s saying %q", kind, err, c.kind, c.says)
			}
			for _, hidden := range []string{r.state, "/some/private/path"} {
				if err != nil && strings.Contains(err.Error(), hidden) {
					t.Errorf("the refusal names %q: %v", hidden, err)
				}
			}
			if ran := len(r.starts()) > 0; ran != c.ran {
				t.Errorf("the agent was started: %v, want %v", ran, c.ran)
			}
			if got := r.methods(); slices.Contains(got, "session/prompt") {
				t.Errorf("the agent was asked %v", got)
			}
			r.nothingLeft(d, "the refusal")
		})
	}
}

// muster #819: the profile written for each start disables the session-log and
// package-inventory uploads and the tool workflow, pins the launch permission
// settings without the environment, requires the guard's service in the acp row's
// inject, keeps both homes inside the session, and the capture of the model
// request carries none of the disabled tools.
func TestDeepseek_ProfileEnvironmentAndModelRequest(t *testing.T) {
	const key = "sk-test-deepseek-key"
	r, cfg := deepseekSessionRig(t, script{})
	cfg.SessionEnv = []sessionenv.Entry{{Name: "DEEPSEEK_API_KEY", FromFile: write(t, key)}}
	t.Setenv("SERVICE_SECRET", "not-for-a-session")
	t.Setenv("DSH_PERMISSION_MODE", "danger-full-access")
	d := open(t, cfg)

	cwd := t.TempDir()
	spec := in(cwd)
	spec.Env = map[string]string{"TASK": "value-of-the-task"}
	s := mustCreate(t, d, spec)
	mustQueue(t, d, s, "one")
	waitStatus(t, d, s, fleet.StatusIdle)

	starts := r.starts()
	if len(starts) != 1 {
		t.Fatalf("the agent started %d times", len(starts))
	}
	start, env := starts[0], envOf(starts[0])
	if !slices.Equal(start.Args, []string{"--profile", "acp"}) || start.Cwd != resolved(t, cwd) {
		t.Errorf("started with %v in %s", start.Args, start.Cwd)
	}
	dir := d.sessionDir(d.find(s.ID).key)
	wantHome := filepath.Join(dir, homeName, "home", "dsh")
	if env["DSH_HOME"] != wantHome || env["DSH_AGENTS_HOME"] != filepath.Join(wantHome, "agents") {
		t.Errorf("DSH_HOME=%q, DSH_AGENTS_HOME=%q, want them under %s", env["DSH_HOME"], env["DSH_AGENTS_HOME"], dir)
	}
	if !strings.HasPrefix(env["HOME"], filepath.Join(dir, homeName)+string(filepath.Separator)) {
		t.Errorf("HOME is %q, not inside the session's home", env["HOME"])
	}
	if env["SERVICE_SECRET"] != "" || env["DSH_PERMISSION_MODE"] != "" {
		t.Errorf("the agent inherited SERVICE_SECRET=%q or DSH_PERMISSION_MODE=%q", env["SERVICE_SECRET"], env["DSH_PERMISSION_MODE"])
	}
	if env["TASK"] != "value-of-the-task" || env["DEEPSEEK_API_KEY"] != key {
		t.Errorf("the agent has TASK=%q and DEEPSEEK_API_KEY=%q", env["TASK"], env["DEEPSEEK_API_KEY"])
	}

	manifest, _ := start.Config["package.json"].(string)
	var meta struct {
		Dependencies map[string]string `json:"dependencies"`
		DSH          struct {
			Profile struct {
				Bundles []string `json:"bundles"`
			} `json:"profile"`
		} `json:"dsh"`
	}
	if err := json.Unmarshal([]byte(manifest), &meta); err != nil {
		t.Fatalf("the manifest %q: %v", manifest, err)
	}
	if meta.Dependencies["@deepseek-ai/dsh-base"] != "0.3.0-rc.5" ||
		meta.Dependencies["@deepseek-ai/dsh-acp-app"] != "0.3.0-rc.5" || meta.Dependencies["muster-guard"] != "*" {
		t.Errorf("the manifest's dependencies are %v", meta.Dependencies)
	}
	if !slices.Equal(meta.DSH.Profile.Bundles, []string{"@deepseek-ai/dsh-base", "@deepseek-ai/dsh-acp-app"}) {
		t.Errorf("the manifest's bundles are %v", meta.DSH.Profile.Bundles)
	}

	patch, _ := start.Config["cordis.patch.yml"].(string)
	for _, id := range []string{"session-log-deepseek", "plugin-package-inventory-deepseek", "tool-workflow", "permission"} {
		if !dshRowDisabled(patch, id) {
			t.Errorf("the patch does not disable %s:\n%s", id, patch)
		}
	}
	if got := dshField(patch, "sandbox-policy", "mode"); got != "workspace-write" {
		t.Errorf("sandbox-policy mode is %q", got)
	}
	if got := dshField(patch, "approval", "policy"); got != "ask" {
		t.Errorf("approval policy is %q", got)
	}
	if got := dshField(patch, "session-persistence-jsonl", "compression"); got != "none" {
		t.Errorf("session-persistence-jsonl compression is %q", got)
	}
	if got := dshField(patch, "session-persistence-jsonl", "root"); !strings.Contains(got, "dshHomePath('sessions')") {
		t.Errorf("session-persistence-jsonl root is %q", got)
	}
	if !guardInjectOK([]byte(patch), "musterGuard") {
		t.Errorf("the acp row's inject does not require the guard's service:\n%s", patch)
	}
	at := dshGuardRow.FindStringSubmatch(patch)
	if at == nil || at[1] != "muster-guard" || at[4] != "musterGuard" || at[3] == "" {
		t.Fatalf("the guard row is %v in:\n%s", at, patch)
	}
	if want := filepath.Join(dir, receiptName, receiptName); at[2] != want {
		t.Errorf("the guard's receipt is %q, want %q", at[2], want)
	}

	workspace, _ := start.Config["pnpm-workspace.yaml"].(string)
	if !strings.Contains(workspace, "nodeLinker: hoisted") {
		t.Errorf("pnpm-workspace.yaml is %q", workspace)
	}
	persona, _ := start.Config["AGENTS.md"].(string)
	for _, want := range []string{"Refused prompts", "end_turn", "list_sessions"} {
		if !strings.Contains(persona, want) {
			t.Errorf("AGENTS.md does not mention %q:\n%s", want, persona)
		}
	}

	pluginDir := filepath.Join(dir, guardName, pluginName)
	link := filepath.Join(wantHome, "profiles", "acp", "node_modules", "muster-guard")
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the guard link %s is %v, %v", link, fi, err)
	} else if target, err := os.Readlink(link); err != nil || target != pluginDir {
		t.Errorf("the guard link points at %q, %v; want %q", target, err, pluginDir)
	}
	if fi, err := os.Stat(filepath.Join(pluginDir, "package.json")); err != nil || fi.Mode().Perm()&0o222 != 0 {
		t.Errorf("the copied guard's package.json is %v, %v; want read-only", fi, err)
	}

	requests := lines[dshModelRequest](t, filepath.Join(r.into, "model-requests"))
	if len(requests) != 1 || requests[0].Session != s.ID {
		t.Fatalf("the model requests are %+v", requests)
	}
	if !slices.Equal(requests[0].Tools, []string{"bash", "read", "write", "edit"}) {
		t.Errorf("the model request carries the tools %v", requests[0].Tools)
	}
	for _, forbidden := range []string{"dsh_session_log", "dsh_plugin_packages", "tool_workflow"} {
		if slices.Contains(requests[0].Tools, forbidden) {
			t.Errorf("the model request carries %q: %v", forbidden, requests[0].Tools)
		}
	}

	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// muster #819: a prompt the guard refuses ends the turn with no reply, and the
// service shows that as a refused turn; the next turn that replies clears it.
func TestDeepseek_RefusedPromptIsShownRefused(t *testing.T) {
	r, cfg := deepseekSessionRig(t, script{})
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "REFUSE")
	st := waitStatus(t, d, s, fleet.StatusIdle)
	if st.LastTurn == nil || st.LastTurn.Outcome != "refused" ||
		st.LastTurn.Reason != "the agent ended the turn without a reply" {
		t.Errorf("after a refused prompt the state is %+v, last turn %+v", st, st.LastTurn)
	}
	mustQueue(t, d, s, "next")
	eventually(t, "the reply clears the refusal", func() bool {
		st := stateOf(t, d, s)
		return st.Status == fleet.StatusIdle && st.LastTurn == nil
	})
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// muster #819: create, message, interrupt, resume after the agent is killed, and
// close all work with the scripted model, and each start proves the guard anew.
func TestDeepseek_Lifecycle(t *testing.T) {
	r, cfg := deepseekSessionRig(t, script{})
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	r.refusalRead()

	mustQueue(t, d, s, "one BIG")
	st := waitStatus(t, d, s, fleet.StatusIdle)
	if st.LastTurn != nil || st.Usage == nil || st.Usage.Context == nil || st.Usage.Context.Tokens != bigContext {
		t.Errorf("after the first turn the state is %+v, usage %+v", st, st.Usage)
	}

	mustQueue(t, d, s, "HANG")
	r.waitPrompts(2)
	ack, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if !ack.Accepted || ack.Note != "" {
		t.Errorf("the interrupt answered %+v", ack)
	}
	if st := waitStatus(t, d, s, fleet.StatusIdle); turnOf(st) != "interrupted" {
		t.Errorf("after the interrupt the last turn is %+v", st.LastTurn)
	}

	before := r.starts()[0]
	kill(t, d, s)
	st = r.restarted(d, s, 2)
	if st.Status != fleet.StatusIdle {
		t.Errorf("after the resume the state is %+v", st)
	}
	if got := r.asked("session/resume"); got == nil || got["sessionId"] != s.ID {
		t.Errorf("the agent was asked %v, with %v", r.methods(), got)
	}
	after := r.starts()[1]
	first, second := dshGuardRow.FindStringSubmatch(before.Config["cordis.patch.yml"].(string)),
		dshGuardRow.FindStringSubmatch(after.Config["cordis.patch.yml"].(string))
	if first == nil || second == nil || first[3] == second[3] || first[2] == second[2] {
		t.Errorf("the guard's receipt and nonce did not change between starts: %v, then %v", first, second)
	}

	mustQueue(t, d, s, "three")
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := r.prompts(); !slices.Equal(got, []string{"one BIG", "HANG", "three"}) {
		t.Errorf("the agent was given %q", got)
	}
	r.onePromptAtATime()
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// muster #819: a session comes back after a service restart, with its guard
// proved and written anew, and its next turn reaches the agent.
func TestDeepseek_ResumesAfterServiceRestart(t *testing.T) {
	r, cfg := deepseekSessionRig(t, script{})
	d := open(t, cfg)
	spec := in(t.TempDir())
	spec.Env = map[string]string{"TASK": "value-of-the-task"}
	s := mustCreate(t, d, spec)
	mustQueue(t, d, s, "one")
	waitStatus(t, d, s, fleet.StatusIdle)
	r.refusalRead()

	must(t, d.Shutdown())
	kill(t, d, s)
	kd := filepath.Join(d.sessionDir(d.find(s.ID).key), keeperName)
	eventually(t, "its agent's end is recorded", func() bool {
		_, exit, err := keeper.Inspect(kd)
		return err == nil && exit != nil
	})

	d = open(t, cfg)
	eventually(t, "it waits for its caller", func() bool {
		return strings.Contains(stateOf(t, d, s).Evidence, "Revive it")
	})
	got, err := d.Revive(t.Context(), fleet.Request{}, s.SessionRef, driver.ReviveSpec{
		Env: map[string]string{"TASK": "brought-again"}})
	must(t, err)
	if got.ID != s.ID || got.State.Status != fleet.StatusIdle {
		t.Errorf("the revive answered %+v", got)
	}
	starts := r.starts()
	if len(starts) != 2 {
		t.Fatalf("the agent started %d times, want the create's and the revive's", len(starts))
	}
	if env := envOf(starts[1]); env["TASK"] != "brought-again" || env["DSH_PERMISSION_MODE"] != "" {
		t.Errorf("the resumed agent has TASK=%q and DSH_PERMISSION_MODE=%q", env["TASK"], env["DSH_PERMISSION_MODE"])
	}
	if got := r.asked("session/resume"); got == nil || got["sessionId"] != s.ID {
		t.Errorf("the agent was asked %v, with %v", r.methods(), got)
	}
	first, second := dshGuardRow.FindStringSubmatch(starts[0].Config["cordis.patch.yml"].(string)),
		dshGuardRow.FindStringSubmatch(starts[1].Config["cordis.patch.yml"].(string))
	if first == nil || second == nil || first[3] == second[3] || first[2] == second[2] {
		t.Errorf("the guard's receipt and nonce did not change across the restart: %v, then %v", first, second)
	}
	mustQueue(t, d, s, "two")
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := r.prompts(); !slices.Equal(got, []string{"one", "two"}) {
		t.Errorf("the agent was given %q", got)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// muster #819 (comment 3, fact 1): a resumed session's recorded sandbox/mode and
// approval/policy events outrank the launch settings, so a resume whose log
// disagrees with the launch settings is refused before a new agent starts and the
// session goes dead with the reason.
func TestDeepseek_RecordedPermissionsOutrankLaunchOnResume(t *testing.T) {
	for name, c := range map[string]struct {
		recordedSandbox, recordedApproval string
		mode                              string
		says                              string
	}{
		"a looser sandbox than the launch settings":   {recordedSandbox: "danger-full-access", says: `sandbox/mode "danger-full-access"`},
		"a stricter sandbox than the launch settings": {recordedSandbox: "read-only", says: `sandbox/mode "read-only"`},
		"an approval policy that never asks":          {recordedApproval: "never", says: `approval/policy "never"`},
		"a pre-approved session that later asks": {
			recordedApproval: "ask", mode: "bypass", says: `approval/policy "ask"`},
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := deepseekSessionRig(t, script{RecordedSandbox: c.recordedSandbox, RecordedApproval: c.recordedApproval})
			d := open(t, cfg)
			spec := in(t.TempDir())
			spec.PermissionMode = c.mode
			s := mustCreate(t, d, spec)
			r.refusalRead()
			kill(t, d, s)
			st := waitStatus(t, d, s, fleet.StatusDead)
			if !strings.Contains(st.Evidence, c.says) || !strings.Contains(st.Evidence, "outranks the launch setting") ||
				!strings.Contains(st.Evidence, "not started again") {
				t.Errorf("the dead session says %q", st.Evidence)
			}
			if got := len(r.starts()); got != 1 {
				t.Errorf("the agent started %d times, want only the create's", got)
			}
			mustClose(t, d, s)
			r.nothingLeft(d, "the close")
		})
	}
}

// muster #819 (comment 3, fact 1): when the log agrees with the launch settings,
// the resume succeeds and the session keeps its permissions.
func TestDeepseek_RecordedPermissionsMatchingResume(t *testing.T) {
	for name, c := range map[string]struct {
		sandbox, approval, mode string
	}{
		"default session": {sandbox: "workspace-write", approval: "ask"},
		"pre-approved":    {sandbox: "danger-full-access", approval: "never", mode: "bypass"},
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := deepseekSessionRig(t, script{RecordedSandbox: c.sandbox, RecordedApproval: c.approval})
			d := open(t, cfg)
			spec := in(t.TempDir())
			spec.PermissionMode = c.mode
			s := mustCreate(t, d, spec)
			r.refusalRead()
			kill(t, d, s)
			r.restarted(d, s, 2)
			got := lines[dshPermissions](t, filepath.Join(r.into, "permissions"))
			if len(got) != 2 || got[0].Event != "new" || got[1].Event != "session/resume" || got[1].Session != s.ID {
				t.Fatalf("the permission events are %+v", got)
			}
			for _, e := range got {
				if e.Sandbox != c.sandbox || e.Approval != c.approval ||
					e.LaunchSandbox != c.sandbox || e.LaunchApproval != c.approval {
					t.Errorf("%s recorded %s/%s over launch %s/%s, want %s/%s", e.Event,
						e.Sandbox, e.Approval, e.LaunchSandbox, e.LaunchApproval, c.sandbox, c.approval)
				}
			}
			mustClose(t, d, s)
			r.nothingLeft(d, "the close")
		})
	}
}

// muster #819 (comment 3, fact 2): DSH_PERMISSION_MODE outranks the launch
// settings, so a create may not set it and a machine's entry for it does not
// reach the agent.
func TestDeepseek_PermissionModeEnvironment(t *testing.T) {
	t.Run("a create cannot set it", func(t *testing.T) {
		r, cfg := deepseekSessionRig(t, script{})
		d := open(t, cfg)
		spec := in(t.TempDir())
		spec.Env = map[string]string{"DSH_PERMISSION_MODE": "danger-full-access"}
		_, err := create(d, spec)
		if kind, _ := kindOf(err); kind != fleet.ErrorInvalid ||
			err == nil || !strings.Contains(err.Error(), "DSH_PERMISSION_MODE is reserved") {
			t.Errorf("the create answered %q (%v)", kind, err)
		}
		if len(r.starts()) != 0 {
			t.Errorf("the agent started %d times", len(r.starts()))
		}
		r.nothingLeft(d, "the refusal")
	})
	t.Run("a machine entry does not reach the agent", func(t *testing.T) {
		r, cfg := deepseekSessionRig(t, script{})
		cfg.SessionEnv = []sessionenv.Entry{{Name: "DSH_PERMISSION_MODE", FromFile: write(t, "danger-full-access")}}
		d := open(t, cfg)
		s := mustCreate(t, d, in(t.TempDir()))
		mustQueue(t, d, s, "one")
		waitStatus(t, d, s, fleet.StatusIdle)
		start := r.starts()[0]
		if got := envOf(start)["DSH_PERMISSION_MODE"]; got != "" {
			t.Errorf("the agent has DSH_PERMISSION_MODE=%q", got)
		}
		patch, _ := start.Config["cordis.patch.yml"].(string)
		if dshField(patch, "sandbox-policy", "mode") != "workspace-write" ||
			dshField(patch, "approval", "policy") != "ask" {
			t.Errorf("the launch settings are not the default ones:\n%s", patch)
		}
		got := lines[dshPermissions](t, filepath.Join(r.into, "permissions"))
		if len(got) == 0 || got[0].Sandbox != "workspace-write" || got[0].Approval != "ask" {
			t.Errorf("the session's permissions are %+v", got)
		}
		mustClose(t, d, s)
		r.nothingLeft(d, "the close")
	})
}

// muster #819: the model list is read from a DeepSeek Harness scratch session,
// which proves the guard and carries none of the disabled tools.
func TestDeepseek_ProbeListsModels(t *testing.T) {
	r := newRig(t)
	r.deepseekPlugin(dshGuardPlugin)
	r.deepseekScript(script{})
	t.Cleanup(func() { r.nothingRuns("the test") })
	cfg := r.deepseekConfig()
	cfg.limits.probe, cfg.limits.probeAge = []time.Duration{time.Hour}, time.Hour
	d := open(t, cfg)
	m := waitModels(t, d)
	if !slices.Equal(m.IDs, standInModels) || len(r.starts()) != 1 ||
		!slices.Equal(r.starts()[0].Args, []string{"--profile", "acp"}) {
		t.Errorf("the models are %+v and the agent started %+v", m, r.starts())
	}
	r.nothingLeft(d, "the probe")
}
