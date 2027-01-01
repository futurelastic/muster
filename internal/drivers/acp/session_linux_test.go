package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/guardfiles"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionenv"
)

func open(t *testing.T, cfg Config) *Driver {
	t.Helper()
	d, err := New(cfg)
	must(t, err)
	t.Cleanup(func() {
		for _, s := range sessions(t, d) {
			_, _ = d.Close(context.Background(), fleet.Request{}, s.SessionRef)
		}
		_ = d.Shutdown()
	})
	return d
}

func sessionRig(t *testing.T) (*rig, Config) {
	t.Helper()
	r := newRig(t)
	// Whatever the test did, nothing of it may be running at the end.
	t.Cleanup(func() { r.nothingRuns("the test") })
	return r, r.config()
}

var keys int

func create(d *Driver, spec fleet.SessionSpec) (fleet.Session, error) {
	keys++
	return d.Create(context.Background(), fleet.Request{}, fmt.Sprint("k", keys), spec)
}

func mustCreate(t *testing.T, d *Driver, spec fleet.SessionSpec) fleet.Session {
	t.Helper()
	s, err := create(d, spec)
	must(t, err)
	return s
}

func in(cwd string) fleet.SessionSpec { return fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)} }

func sessions(t *testing.T, d *Driver) []fleet.Session {
	t.Helper()
	got, err := d.List(context.Background(), fleet.Request{}, driver.ListFilter{})
	must(t, err)
	return got.Items()
}

func mustClose(t *testing.T, d *Driver, s fleet.Session) {
	t.Helper()
	ack, err := d.Close(t.Context(), fleet.Request{Expect: fleet.Expectation{StartedAt: s.StartedAt}}, s.SessionRef)
	must(t, err)
	if !ack.Accepted || ack.Note != "" {
		t.Errorf("the close answered %+v", ack)
	}
}

// ours are the processes that have to do with the rig: a keeper, or whatever
// names its agent's folder or its state directory.
func (r *rig) ours() []string {
	r.t.Helper()
	entries, err := os.ReadDir("/proc")
	must(r.t, err)
	var out []string
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		base := filepath.Join("/proc", e.Name())
		cmd, _ := os.ReadFile(filepath.Join(base, "cmdline"))
		env, _ := os.ReadFile(filepath.Join(base, "environ"))
		line := strings.ReplaceAll(string(cmd), "\x00", " ")
		if all := line + string(env); strings.Contains(all, r.agent) || strings.Contains(all, r.state) ||
			(strings.HasPrefix(line, sandbox.Launcher()+" ") && strings.Contains(line, " "+keeper.KeeperArg)) {
			out = append(out, fmt.Sprintf("%d %.200s", pid, line))
		}
	}
	return out
}

func (r *rig) nothingRuns(after string) {
	r.t.Helper()
	var left []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if left = r.ours(); len(left) == 0 {
			return
		}
	}
	r.t.Errorf("after %s these still run:\n%s", after, strings.Join(left, "\n"))
}

// nothingLeft is what a close or a refusal must leave: no process, no folder, no
// record, no socket and nothing in the list.
func (r *rig) nothingLeft(d *Driver, after string) {
	r.t.Helper()
	r.nothingRuns(after)
	for _, dir := range []string{filepath.Join(r.state, folderName, "agent", sessionsName), filepath.Join(r.state, "k")} {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			r.t.Error(err)
		}
		for _, e := range entries {
			r.t.Errorf("after %s there is still %s/%s", after, filepath.Base(dir), e.Name())
		}
	}
	if got := sessions(r.t, d); len(got) != 0 {
		r.t.Errorf("after %s the list has %+v", after, got)
	}
}

func kindOf(err error) (fleet.ErrorKind, bool) {
	var e *fleet.Error
	if errors.As(err, &e) {
		return e.Kind, e.Retryable
	}
	return "", false
}

func envOf(start started) map[string]string {
	out := map[string]string{}
	for _, e := range start.Env {
		name, value, _ := strings.Cut(e, "=")
		out[name] = value
	}
	return out
}

func write(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "value")
	must(t, os.WriteFile(path, []byte(text), 0o600))
	return path
}

func TestSession_CreatedAndClosed(t *testing.T) {
	r, cfg := sessionRig(t)
	cfg.SessionEnv = []sessionenv.Entry{
		{Name: "MACHINE_NOTE", FromFile: write(t, "machine-value-1234")},
		// An operator's own provider, merged under what the profile sets.
		{Name: inlineEnv, FromFile: write(t, `{"provider":{"local":{"name":"L"}},"experimental":{"batch_tool":true}}`)},
		// Declared for another runtime, so it is left out and not refused.
		{Name: "XDG_DATA_HOME", FromFile: write(t, "/elsewhere")},
	}
	cfg.Path = []string{"/opt/tools/bin"}
	t.Setenv("SERVICE_SECRET", "not-for-a-session")
	d := open(t, cfg)
	events, err := d.Subscribe(t.Context(), fleet.Request{}, driver.SubscribeFilter{})
	must(t, err)
	defer events.Close()

	cwd := t.TempDir()
	spec := in(cwd)
	spec.Name, spec.Env = "build", map[string]string{"TASK": "value-of-the-task"}
	s := mustCreate(t, d, spec)
	if !strings.HasPrefix(s.ID, "ses_") || s.Name != "build" || s.Runtime != "agent" || s.State.Status != fleet.StatusIdle ||
		s.State.PermissionMode != "default" || s.StartedAt == nil {
		t.Errorf("the create answered %+v", s)
	}
	if got := sessions(t, d); len(got) != 1 || got[0].ID != s.ID || !d.Holds(s.ID) {
		t.Errorf("the list has %+v", got)
	}

	starts := r.starts()
	if len(starts) != 1 {
		t.Fatalf("the agent started %d times", len(starts))
	}
	start, env := starts[0], envOf(starts[0])
	if !slices.Equal(start.Args, []string{"acp", "--hostname", "127.0.0.1", "--port", "0"}) || start.Cwd != resolved(t, cwd) {
		t.Errorf("started with %v in %s", start.Args, start.Cwd)
	}
	dir := d.sessionDir(d.find(s.ID).key)
	for _, name := range []string{"HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		if !strings.HasPrefix(env[name], filepath.Join(dir, homeName)+string(filepath.Separator)) {
			t.Errorf("%s is %q, not inside the session's home", name, env[name])
		}
	}
	if env["SERVICE_SECRET"] != "" || env["MACHINE_NOTE"] != "machine-value-1234" || env["TASK"] != "value-of-the-task" ||
		len(env[passwordEnv]) < 32 || !strings.HasPrefix(env["PATH"], "/opt/tools/bin:") || env["OPENCODE_EXPERIMENTAL"] != "0" {
		t.Errorf("the session's environment is %v", start.Env)
	}
	var inline map[string]any
	must(t, json.Unmarshal([]byte(env[inlineEnv]), &inline))
	if inline["provider"] == nil || inline["experimental"].(map[string]any)["batch_tool"] != false {
		t.Errorf("the inline configuration is %s", env[inlineEnv])
	}
	// The guard's loader is the only plugin, and a default session asks as the agent does.
	plugins, _ := start.Config["plugin"].([]any)
	if len(plugins) != 1 || plugins[0] != fileURL(filepath.Join(dir, guardName, loaderName)) || start.Config["permission"] != nil ||
		start.Config["share"] != "disabled" || start.Config["autoupdate"] != false {
		t.Errorf("the configuration is %v", start.Config)
	}
	for path, want := range map[string]fs.FileMode{
		filepath.Join(dir, guardName, pluginName, "guard.js"): 0o400,
		filepath.Join(dir, guardName, pluginName, "rules"):    0o400,
		filepath.Join(dir, homeName, "config", "opencode"):    0o500,
	} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want mode %o", path[len(dir):], fi, err, want)
		}
	}
	// No prompt was written, nothing of files or a terminal was offered, and the
	// agent's own request was refused.
	if got := r.methods(); !slices.Equal(got, []string{"initialize", "session/new"}) {
		t.Errorf("the agent was asked %v", got)
	}
	eventually(t, "the agent's request is answered", func() bool {
		return slices.ContainsFunc(r.got(), func(m map[string]any) bool { return m["id"] == float64(7) && m["error"] != nil })
	})
	caps, _ := r.got()[0]["params"].(map[string]any)["clientCapabilities"].(map[string]any)
	if caps["terminal"] != false {
		t.Errorf("the client declared %v", caps)
	}
	// What was put into the environment is in no file the service wrote for the session.
	for _, secret := range []string{env[passwordEnv], "machine-value-1234", "value-of-the-task"} {
		must(t, filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
			if err != nil || !e.Type().IsRegular() {
				return err
			}
			if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), secret) {
				t.Errorf("%s holds a value of the session's environment", path[len(dir):])
			}
			return nil
		}))
	}

	mustClose(t, d, s)
	if got := r.methods(); got[len(got)-1] != "session/close" {
		t.Errorf("the agent was asked %v", got)
	}
	r.nothingLeft(d, "the close")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, kind := range []fleet.EventKind{fleet.EventSessionCreated, fleet.EventSessionClosed} {
		if e, err := events.Next(ctx); err != nil || e.Kind != kind {
			t.Errorf("the stream says %s (%v), want %s", e.Kind, err, kind)
		}
	}
	if _, err := d.State(t.Context(), fleet.Request{}, s.SessionRef); err == nil {
		t.Error("a closed session still has a state")
	}
	_, err = d.Close(t.Context(), fleet.Request{}, s.SessionRef)
	if kind, _ := kindOf(err); kind != fleet.ErrorNotFound {
		t.Errorf("a second close answered %v", err)
	}
}

func TestSession_AModeThatAsksNobody(t *testing.T) {
	for _, mode := range []string{"auto", "bypass"} {
		t.Run(mode, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			spec := in(t.TempDir())
			spec.PermissionMode = mode
			s := mustCreate(t, d, spec)
			if string(s.State.PermissionMode) != mode {
				t.Errorf("the session reads %q", s.State.PermissionMode)
			}
			perm, _ := r.starts()[0].Config["permission"].(map[string]any)
			if perm["bash"] != "allow" || perm["edit"] != "allow" {
				t.Errorf("the configuration asks %v", perm)
			}
			mustClose(t, d, s)
		})
	}
}

func TestSession_AModel(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	spec := in(t.TempDir())
	spec.Model = "a/two"
	s := mustCreate(t, d, spec)
	set := r.got()[len(r.got())-1]
	if params, _ := set["params"].(map[string]any); set["method"] != "session/set_config_option" ||
		params["value"] != "a/two" || params["configId"] != "model" || params["sessionId"] != s.ID {
		t.Errorf("the model was chosen with %v", set)
	}
	mustClose(t, d, s)

	spec.Model = "a/three"
	_, err := create(d, spec)
	if kind, _ := kindOf(err); kind != fleet.ErrorInvalid || !strings.Contains(err.Error(), "a/three") {
		t.Errorf("an unknown model answered %v", err)
	}
	r.nothingLeft(d, "the refused model")
}

// A create that is refused leaves no process and no folder (muster #892).
func TestCreate_RefusedAndNothingIsLeft(t *testing.T) {
	type refused struct {
		cfg  func(*rig, *Config)
		sc   script
		spec func(*rig, *fleet.SessionSpec)
		kind fleet.ErrorKind
		says string
		// ran is whether the agent's session was started before the refusal.
		ran bool
	}
	unsupported := func(says string, ran bool, sc script) refused {
		return refused{sc: sc, kind: fleet.ErrorUnsupported, says: says, ran: ran}
	}
	spec := func(kind fleet.ErrorKind, says string, set func(*rig, *fleet.SessionSpec)) refused {
		return refused{spec: set, kind: kind, says: says}
	}
	with := func(says string, set func(*rig, *Config)) refused {
		return refused{cfg: set, kind: fleet.ErrorUnsupported, says: says}
	}
	plugin := func(source, says string) refused {
		return refused{cfg: func(r *rig, _ *Config) { r.plugin(source) }, kind: fleet.ErrorUnsupported, says: says, ran: true}
	}
	for name, c := range map[string]refused{
		"no guard is configured":                         with("no guard is configured", func(_ *rig, c *Config) { c.Guard = guardfiles.Set{} }),
		"the guard's file is gone":                       with("missing the file", func(r *rig, c *Config) { c.Guard.Program = filepath.Join(r.own, "gone.js") }),
		"the guard fails to load":                        plugin(brokenPlugin, "did not load"),
		"the guard has no hook":                          plugin(watcherPlugin, "would check no tool call"),
		"the receipt is an old one":                      unsupported("not the one of this start", true, script{StaleReceipt: true}),
		"the version is older":                           unsupported("version 1.19.5", false, script{Version: "1.19.5"}),
		"the version is newer":                           unsupported("version 1.20.0", false, script{Version: "1.20.0"}),
		"the version is not one":                         unsupported("does not say", false, script{Version: "nightly"}),
		"the version is not said":                        unsupported("could not say its version", false, script{VersionFails: true}),
		"the agent says another version than the binary": unsupported("version 1.21.0", true, script{Says: "1.21.0"}),
		"the binary is another agent":                    unsupported("not the agent", true, script{Name: "Other"}),
		"another protocol":                               unsupported("protocol", true, script{Protocol: 2}),
		"the agent ends at its start":                    unsupported("stopped", true, script{ExitAt: "session/new"}),
		"the agent refuses a session":                    unsupported("refused while a session was opened", true, script{RefuseAt: "session/new"}),
		"the agent says nothing": {cfg: func(_ *rig, c *Config) { c.limits.start = 700 * time.Millisecond },
			sc: script{MuteAt: "initialize"}, kind: fleet.ErrorUnsupported, says: "did not answer in time", ran: true},
		"the binary is not there": with("not found", func(r *rig, c *Config) { c.Binary = filepath.Join(r.agent, "gone") }),

		"a prompt that is a command": spec(fleet.ErrorInvalid, "command", func(_ *rig, s *fleet.SessionSpec) { s.Prompt = " /init" }),
		"an account":                 spec(fleet.ErrorUnsupported, `"account"`, func(_ *rig, s *fleet.SessionSpec) { s.Account = "work" }),
		"a resume":                   spec(fleet.ErrorUnsupported, `"resume"`, func(_ *rig, s *fleet.SessionSpec) { s.Resume = "ses_x" }),
		"an agent":                   spec(fleet.ErrorUnsupported, `"agent"`, func(_ *rig, s *fleet.SessionSpec) { s.Agent = "writer" }),
		"an effort with no model":    spec(fleet.ErrorInvalid, `needs a "model"`, func(_ *rig, s *fleet.SessionSpec) { s.Effort = "high" }),
		"another mode":               spec(fleet.ErrorUnsupported, "permissionMode", func(_ *rig, s *fleet.SessionSpec) { s.PermissionMode = "plan" }),
		"a reserved variable": spec(fleet.ErrorInvalid, "reserved", func(_ *rig, s *fleet.SessionSpec) {
			s.Env = map[string]string{"OPENCODE_PURE": "1"}
		}),
		"a folder that is not there": spec(fleet.ErrorInvalid, "not a directory", func(r *rig, s *fleet.SessionSpec) {
			s.Cwd = fleet.AbsolutePath(filepath.Join(r.own, "gone"))
		}),
		"a relative folder":             spec(fleet.ErrorInvalid, "absolute", func(_ *rig, s *fleet.SessionSpec) { s.Cwd = "work" }),
		"a folder of the service's":     spec(fleet.ErrorInvalid, "state directory", func(r *rig, s *fleet.SessionSpec) { s.Cwd = fleet.AbsolutePath(r.state) }),
		"a folder that holds the guard": spec(fleet.ErrorInvalid, "its own guard", func(r *rig, s *fleet.SessionSpec) { s.Cwd = fleet.AbsolutePath(r.own) }),
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			r.script(c.sc)
			if c.cfg != nil {
				c.cfg(r, &cfg)
			}
			d := open(t, cfg)
			sp := in(t.TempDir())
			if c.spec != nil {
				c.spec(r, &sp)
			}
			_, err := create(d, sp)
			if kind, _ := kindOf(err); kind != c.kind || !strings.Contains(err.Error(), c.says) {
				t.Errorf("the create answered %q (%v), want %s saying %q", kind, err, c.kind, c.says)
			}
			for _, hidden := range []string{r.state, "/some/private/path"} {
				if c.spec == nil && err != nil && strings.Contains(err.Error(), hidden) {
					t.Errorf("the refusal names %q: %v", hidden, err)
				}
			}
			if ran := len(r.starts()) > 0; ran != c.ran {
				t.Errorf("the agent was started: %v, want %v", ran, c.ran)
			}
			// No prompt is ever written.
			if got := r.methods(); slices.Contains(got, "session/prompt") {
				t.Errorf("the agent was asked %v", got)
			}
			r.nothingLeft(d, "the refusal")
		})
	}
}

// A runtime that refuses a create still lists and closes what is there.
func TestRestart_TheSessionGoesOn(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	server := d.find(s.ID).rec.Server
	must(t, d.Shutdown())

	cfg.Guard = guardfiles.Set{}
	d = open(t, cfg)
	if _, why, refused := d.RuntimeRefusal(t.Context()); !refused || !strings.Contains(why, "no guard") {
		t.Errorf("the runtime says %v %q", refused, why)
	}
	eventually(t, "the session is reached", func() bool { return statusOf(t, d, s) == fleet.StatusIdle })
	if got := d.find(s.ID).rec.Server; got.Pid != server.Pid {
		t.Errorf("another process is the session's: %+v, was %+v", got, server)
	}
	_, err := create(d, in(t.TempDir()))
	var e *fleet.Error
	if !errors.As(err, &e) || e.Reason != fleet.ReasonRuntimeUnavailable {
		t.Errorf("a create answered %v", err)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
	if len(r.starts()) != 1 {
		t.Errorf("the agent started %d times", len(r.starts()))
	}
}

func TestRestart_FinishesWhatWasCutShort(t *testing.T) {
	for name, cut := range map[string]func(*record){
		"a create": func(rec *record) { rec.ID = "" },
		"a create, before its record says what runs": func(rec *record) { *rec = record{Version: recordVersion, Cwd: rec.Cwd} },
		"a close": func(rec *record) { rec.Ending = true },
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			r.script(script{Stubborn: true})
			d := open(t, cfg)
			s := mustCreate(t, d, in(t.TempDir()))
			held := d.find(s.ID)
			must(t, d.Shutdown())
			rec := held.rec
			cut(&rec)
			must(t, d.records.Save(held.key, rec))
			d = open(t, cfg)
			eventually(t, "the record is gone", func() bool {
				e, _ := os.ReadDir(d.records.Dir())
				return len(e) == 0
			})
			r.nothingLeft(d, "the restart")
		})
	}
}

// An agent that cannot take a session up again leaves it dead, with the reason,
// and closable.
func TestAgentEnds_TheSessionIsDeadAndClosable(t *testing.T) {
	r, cfg := sessionRig(t)
	r.script(script{NoResume: true, NoLoad: true})
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	r.refusalRead()
	kill(t, d, s)
	eventually(t, "the session is dead", func() bool { return statusOf(t, d, s) == fleet.StatusDead })
	st, err := d.State(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if !strings.Contains(st.Evidence, "cannot take a session up again") || !strings.Contains(st.Evidence, "signal") {
		t.Errorf("the dead session says %q", st.Evidence)
	}
	must(t, d.Shutdown())
	d = open(t, cfg)
	eventually(t, "it is dead after a restart too", func() bool { return statusOf(t, d, s) == fleet.StatusDead })
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// An agent that outlives its keeper is stopped (muster #890), and the session is
// taken up by a new one.
func TestClose_WhenTheKeeperDied(t *testing.T) {
	r, cfg := sessionRig(t)
	r.script(script{Stubborn: true}) // it stays when its pipe closes
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	agent := d.find(s.ID).record().Server.Pid
	raw, err := os.ReadFile(filepath.Join(d.sessionDir(d.find(s.ID).key), keeperName, "run.json"))
	must(t, err)
	var run keeper.Run
	must(t, json.Unmarshal(raw, &run))
	must(t, syscall.Kill(run.Keeper.Pid, syscall.SIGKILL))
	eventually(t, "the session has a new agent", func() bool {
		return statusOf(t, d, s) == fleet.StatusIdle && d.find(s.ID).record().Server.Pid != agent
	})
	eventually(t, "the agent of before is stopped", func() bool { return !alive(agent) })
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// alive is whether a process runs; one that has ended and is not yet waited for
// does not.
func alive(pid int) bool {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(string(raw), ") ")
	return !strings.HasPrefix(rest, "Z")
}

func TestClose_AnotherSessionWasMeant(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	earlier := s.StartedAt.Add(-time.Hour)
	_, err := d.Close(t.Context(), fleet.Request{Expect: fleet.Expectation{StartedAt: &earlier}}, s.SessionRef)
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("the close answered %v", err)
	}
	if statusOf(t, d, s) != fleet.StatusIdle {
		t.Error("the session is not idle any more")
	}
	mustClose(t, d, s)
}

// An agent that declares no close is stopped all the same.
func TestClose_AnAgentThatTakesNoClose(t *testing.T) {
	r, cfg := sessionRig(t)
	r.script(script{NoClose: true})
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustClose(t, d, s)
	if slices.Contains(r.methods(), "session/close") {
		t.Errorf("the agent was asked %v", r.methods())
	}
	r.nothingLeft(d, "the close")
}

func TestCreate_OneKeyIsOneSession(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	spec, req := in(t.TempDir()), fleet.Request{BodyDigest: "one"}
	first, err := d.Create(t.Context(), req, "same", spec)
	must(t, err)
	again, err := d.Create(t.Context(), req, "same", spec)
	must(t, err)
	if again.ID != first.ID || !again.Replayed || len(r.starts()) != 1 {
		t.Errorf("the repeat answered %+v after %d start(s)", again, len(r.starts()))
	}
	_, err = d.Create(t.Context(), fleet.Request{BodyDigest: "two"}, "same", spec)
	if kind, _ := kindOf(err); kind != fleet.ErrorConflict {
		t.Errorf("another body answered %v", err)
	}
	mustClose(t, d, first)
	_, err = d.Create(t.Context(), req, "same", spec)
	if kind, _ := kindOf(err); kind != fleet.ErrorConflict {
		t.Errorf("a replay of a closed session answered %v", err)
	}
	r.nothingLeft(d, "the close")
}

func TestCreate_CutShort(t *testing.T) {
	for name, cut := range map[string]func(*Driver, context.CancelFunc){
		"the caller gives up":  func(_ *Driver, cancel context.CancelFunc) { cancel() },
		"the service is ended": func(d *Driver, _ context.CancelFunc) { _ = d.Shutdown() },
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			r.script(script{MuteAt: "session/new"})
			d := open(t, cfg)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := d.Create(ctx, fleet.Request{}, "k", in(t.TempDir()))
				done <- err
			}()
			eventually(t, "the agent is asked for a session", func() bool { return slices.Contains(r.methods(), "session/new") })
			cut(d, cancel)
			select {
			case err := <-done:
				if err == nil {
					t.Error("the create succeeded")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the create did not end")
			}
			r.nothingLeft(d, "the cut")
		})
	}
}

func TestNew_TheStateDirectoryAndThePlatform(t *testing.T) {
	r := newRig(t)
	for name, change := range map[string]func(*Config){
		"no state directory": func(c *Config) { c.StateDir = "" },
		"windows":            func(c *Config) { c.goos = "windows" },
		"an unknown profile": func(c *Config) { c.Profile = "other" },
	} {
		cfg := r.config()
		change(&cfg)
		var unavailable *driver.UnavailableError
		if _, err := New(cfg); !errors.As(err, &unavailable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("not reached: %s", what)
}

func statusOf(t *testing.T, d *Driver, s fleet.Session) fleet.Status {
	t.Helper()
	got, err := d.State(context.Background(), fleet.Request{}, s.SessionRef)
	must(t, err)
	return got.Status
}

// muster #926: a create whose name the service holds for another session is
// numbered.
func TestCreate_NumbersAHeldName(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	ctx := driver.WithNameClaim(t.Context(), func(name string) bool { return name != "build" })
	spec := in(t.TempDir())
	spec.Name = "build"
	s, err := d.Create(ctx, fleet.Request{}, "held", spec)
	must(t, err)
	if s.Name != "build-2" {
		t.Errorf("the create answered the name %q, want build-2", s.Name)
	}
	mustClose(t, d, s)
}

// muster #935: the icon lives at the end of the name, so numbering a held
// decorated name puts the counter before the decoration.
func TestCreate_NumbersAHeldDecoratedName(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	ctx := driver.WithNameClaim(t.Context(), func(name string) bool { return name != "Name🎨" })
	spec := in(t.TempDir())
	spec.Name = "Name🎨"
	s, err := d.Create(ctx, fleet.Request{}, "held", spec)
	must(t, err)
	if s.Name != "Name-2🎨" {
		t.Errorf("the create answered the name %q, want Name-2🎨", s.Name)
	}
	mustClose(t, d, s)
}

// addOldStartMarker writes `marker` into a record's start block, as a build
// before #935 did (muster #935).
func addOldStartMarker(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	must(t, err)
	var doc map[string]any
	must(t, json.Unmarshal(raw, &doc))
	start, _ := doc["start"].(map[string]any)
	if start == nil {
		t.Fatalf("the record has no start: %s", raw)
	}
	start["marker"] = "💬"
	out, err := json.Marshal(doc)
	must(t, err)
	must(t, os.WriteFile(path, out, 0o600))
}

// muster #935: a record an older build wrote carries the removed marker. It
// restarts with the name and sandbox it had, and no marker is on the session.
func TestRestart_AnUpgradedMarkerRecordLoadsWithItsName(t *testing.T) {
	r, cfg := sandboxRig(t)
	d := open(t, cfg)
	cwd := resolved(t, t.TempDir())
	spec := r.confined(cwd)
	spec.Name = "work💬"
	s := mustCreate(t, d, spec)
	key := d.find(s.ID).key
	must(t, d.Shutdown())
	addOldStartMarker(t, filepath.Join(d.records.Dir(), key+".json"))
	d = open(t, cfg)
	waitStatus(t, d, s, fleet.StatusIdle)
	got := sessions(t, d)
	if len(got) != 1 || got[0].Name != "work💬" || got[0].State.Sandbox == nil {
		t.Fatalf("the upgraded session reads %+v", got)
	}
	raw, err := json.Marshal(got[0])
	must(t, err)
	if strings.Contains(string(raw), `"marker"`) {
		t.Errorf("a marker key was written on the session: %s", raw)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// muster #938: a send bound to one run is written to that run or not at all.
func TestSend_BoundToARunOfTheName(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	other := s.StartedAt.Add(-time.Hour)
	for name, ref := range map[string]fleet.SessionRef{"another run holds the name": s.SessionRef, "nothing holds the name": {ID: "nobody"}} {
		req := fleet.Request{Expect: fleet.Expectation{StartedAt: &other}}
		if _, err := d.Send(t.Context(), req, ref, "not for you", driver.SendOptions{Submit: true}); !errors.Is(err, driver.ErrAnotherSession) {
			t.Errorf("%s: err = %v, want ErrAnotherSession", name, err)
		}
	}
	req := fleet.Request{Expect: fleet.Expectation{StartedAt: s.StartedAt}}
	got, err := d.Send(t.Context(), req, s.SessionRef, "for you", driver.SendOptions{Submit: true})
	must(t, err)
	if got.Outcome != fleet.OutcomeQueued {
		t.Errorf("a send to the run that was meant = %+v", got)
	}
}
