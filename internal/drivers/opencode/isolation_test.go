package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #280: one runtime process per session, with only the environment the
// create asked for. These tests start REAL child processes — the test binary
// re-executed as a stand-in opencode (fakeopencode_test.go) — so what they
// assert is what the operating system actually handed the child.

var testReq = fleet.RequestFrom(fleet.Caller{Principal: "isolation-test"})

func newIsolatedDriver(t *testing.T, extra ...Option) (*Driver, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	opts := append([]Option{WithBinary(exe), WithSessionRoot(root), withoutStraySweep(), withoutCatalogRefresh(), withStatusTTL(0, 0)}, extra...)
	d, err := New(context.Background(), "test-machine", opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })
	// With a state directory a close deletes in the background (muster #436); this
	// runs before the test's directories are removed, so the two do not race.
	t.Cleanup(func() { privfs.WaitDiscards(30 * time.Second) })
	// muster #607: stop every engine this test started, even one the driver's own
	// Shutdown above would only detach. Runs first (cleanups run LIFO).
	stopEnginesUnder(t, root)
	return d, root
}

func mustCreate(t *testing.T, d *Driver, key string, spec fleet.SessionSpec) fleet.Session {
	t.Helper()
	if spec.Cwd == "" {
		spec.Cwd = fleet.AbsolutePath(t.TempDir())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess, err := d.Create(ctx, testReq, key, spec)
	if err != nil {
		t.Fatalf("Create(%s): %v", key, err)
	}
	return sess
}

type insideView struct {
	Env  []string `json:"env"`
	Cwd  string   `json:"cwd"`
	Pid  int      `json:"pid"`
	Args []string `json:"args"`
}

func (v insideView) vars() map[string]string {
	m := map[string]string{}
	for _, kv := range v.Env {
		k, val, _ := strings.Cut(kv, "=")
		if k == "" {
			continue // Windows lists per-drive "=C:=..." entries
		}
		m[k] = val
	}
	return m
}

// inside asks the session's own process what its environment is.
func inside(t *testing.T, d *Driver, id string) insideView {
	t.Helper()
	known, ok := d.wasSeen(id)
	if !ok {
		t.Fatalf("session %s is not known to the driver", id)
	}
	req, _ := http.NewRequest(http.MethodGet, known.srv.baseURL+"/__test/env", nil)
	req.SetBasicAuth(known.srv.username, known.srv.password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("reading the session's environment: %v", err)
	}
	defer resp.Body.Close()
	var v insideView
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func waitGone(t *testing.T, what string, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !alive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s (pid %d) is still running", what, pid)
}

func kindOfErr(err error) fleet.ErrorKind {
	var fe *fleet.Error
	if errors.As(err, &fe) {
		return fe.Kind
	}
	return ""
}

// ---- Oracle 1: the service's own environment does not reach a session --------

func TestIsolation_ServiceEnvDoesNotReachSession(t *testing.T) {
	t.Setenv("MUSTER_TEST_SENTINEL", "leaked-from-the-service")
	t.Setenv("LANG", "C.UTF-8")
	d, root := newIsolatedDriver(t)
	cwd := t.TempDir()

	sess := mustCreate(t, d, "k1", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(cwd), Env: map[string]string{"LANE_KEY": "only-mine"},
	})
	v := inside(t, d, sess.ID)
	vars := v.vars()

	if _, leaked := vars["MUSTER_TEST_SENTINEL"]; leaked {
		t.Fatal("the service's sentinel variable reached the session")
	}
	if vars["LANE_KEY"] != "only-mine" {
		t.Errorf("the create's env was not delivered: %q", vars["LANE_KEY"])
	}
	allowed := map[string]bool{
		"PATH": true, "LANG": true, "HOME": true, "TMPDIR": true,
		"XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_STATE_HOME": true, "XDG_CACHE_HOME": true,
		"OPENCODE_DISABLE_CLAUDE_CODE": true, "OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER": true, "OPENCODE_SERVER_USERNAME": true, "OPENCODE_SERVER_PASSWORD": true,
		envKey("npm_config_audit"): true,
		"LANE_KEY":                 true,
	}
	for _, name := range platformSessionEnv {
		allowed[name] = true
	}
	for name := range vars {
		if !allowed[name] {
			t.Errorf("unexpected variable %s in the session's environment", name)
		}
	}
	if vars["OPENCODE_DISABLE_CLAUDE_CODE"] != "1" {
		t.Errorf("OPENCODE_DISABLE_CLAUDE_CODE = %q, want 1", vars["OPENCODE_DISABLE_CLAUDE_CODE"])
	}
	if vars["OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER"] != "1" {
		t.Errorf("OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER = %q, want 1", vars["OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER"])
	}
	if vars[envKey("npm_config_audit")] != "false" {
		t.Errorf("npm_config_audit = %q, want false (muster #722)", vars[envKey("npm_config_audit")])
	}
	if vars["LANG"] != "C.UTF-8" {
		t.Errorf("LANG = %q, want the service's value", vars["LANG"])
	}

	known, _ := d.wasSeen(sess.ID)
	for _, name := range []string{"HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		if !strings.HasPrefix(vars[name], known.srv.dir+string(filepath.Separator)) {
			t.Errorf("%s = %q, want it inside the session's directory %q", name, vars[name], known.srv.dir)
		}
	}
	if !strings.HasPrefix(known.srv.dir, root) {
		t.Errorf("session directory %q is not under the session root %q", known.srv.dir, root)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, p := range strings.Split(vars["PATH"], string(os.PathListSeparator)) {
			if p == home || strings.HasPrefix(p, home+string(filepath.Separator)) {
				t.Errorf("PATH entry %q is under the service user's home", p)
			}
		}
	}
	// The working directory is the one the create named; compare resolved
	// paths because a temp directory may sit behind a symlink.
	want, _ := filepath.EvalSymlinks(cwd)
	got, _ := filepath.EvalSymlinks(v.Cwd)
	if got != want {
		t.Errorf("cwd = %q, want %q", got, want)
	}
}

// ---- Oracle 2: two concurrent sessions each see only their own ---------------

func TestIsolation_ConcurrentSessionsSeeOnlyTheirOwnEnv(t *testing.T) {
	d, _ := newIsolatedDriver(t)
	var wg sync.WaitGroup
	ids := make([]string, 2)
	for i, lane := range []string{"a", "b"} {
		wg.Add(1)
		go func(i int, lane string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			sess, err := d.Create(ctx, testReq, "lane-"+lane, fleet.SessionSpec{
				Cwd: fleet.AbsolutePath(t.TempDir()),
				Env: map[string]string{"LANE": lane, "ONLY_" + strings.ToUpper(lane): "yes"},
			})
			if err != nil {
				t.Errorf("Create(%s): %v", lane, err)
				return
			}
			ids[i] = sess.ID
		}(i, lane)
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	a, b := inside(t, d, ids[0]).vars(), inside(t, d, ids[1]).vars()
	if a["LANE"] != "a" || b["LANE"] != "b" {
		t.Fatalf("LANE = %q / %q, want a / b", a["LANE"], b["LANE"])
	}
	if _, leak := a["ONLY_B"]; leak {
		t.Error("session a sees session b's variable")
	}
	if _, leak := b["ONLY_A"]; leak {
		t.Error("session b sees session a's variable")
	}
	if a["HOME"] == b["HOME"] || a["OPENCODE_SERVER_PASSWORD"] == b["OPENCODE_SERVER_PASSWORD"] {
		t.Error("the two sessions share a home directory or a server credential")
	}
	ka, _ := d.wasSeen(ids[0])
	kb, _ := d.wasSeen(ids[1])
	if ka.srv == kb.srv || ka.srv.baseURL == kb.srv.baseURL {
		t.Error("the two sessions share a server")
	}
}

// ---- Oracle: close takes the whole process group, and the directory ----------

func TestClose_KillsTheSessionsProcessGroup(t *testing.T) {
	d, root := newIsolatedDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	v := inside(t, d, sess.ID)

	// A long-lived grandchild, as a tool the session ran would be.
	req, _ := http.NewRequest(http.MethodPost, known.srv.baseURL+"/__test/spawn", nil)
	req.SetBasicAuth(known.srv.username, known.srv.password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var spawned struct{ Pid int }
	if err := json.NewDecoder(resp.Body).Decode(&spawned); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !alive(spawned.Pid) {
		t.Fatalf("the grandchild (pid %d) never started", spawned.Pid)
	}

	if _, err := d.Close(context.Background(), testReq, sess.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitGone(t, "the grandchild", spawned.Pid)
	waitGone(t, "the session's server", v.Pid)
	if _, err := os.Stat(known.srv.dir); !os.IsNotExist(err) {
		t.Errorf("the session directory survived Close: %v", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("session root is not empty after Close: %v", entries)
	}
	if _, err := d.State(context.Background(), testReq, sess.SessionRef); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("State after Close = %v, want ErrNoSuchSession", err)
	}
}

func TestShutdown_StopsEverySessionAndLeavesNoDescendant(t *testing.T) {
	d, root := newIsolatedDriver(t)
	var pids []int
	for _, key := range []string{"s1", "s2"} {
		sess := mustCreate(t, d, key, fleet.SessionSpec{})
		known, _ := d.wasSeen(sess.ID)
		pids = append(pids, inside(t, d, sess.ID).Pid)
		req, _ := http.NewRequest(http.MethodPost, known.srv.baseURL+"/__test/spawn", nil)
		req.SetBasicAuth(known.srv.username, known.srv.password)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var spawned struct{ Pid int }
		_ = json.NewDecoder(resp.Body).Decode(&spawned)
		resp.Body.Close()
		pids = append(pids, spawned.Pid)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	for _, pid := range pids {
		waitGone(t, "a session process", pid)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("session root is not empty after Shutdown: %v", entries)
	}
	if err := d.Shutdown(); err != nil {
		t.Errorf("a second Shutdown = %v, want nil", err)
	}
	_, err := d.Create(context.Background(), testReq, "after", fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	if err == nil {
		t.Error("Create succeeded after Shutdown")
	}
}

// A session whose process died under it is dead — read from the process, not
// reported as an unreachable server.
func TestState_ReportsDeadWhenTheSessionsProcessExited(t *testing.T) {
	d, _ := newIsolatedDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	_ = known.srv.proc.group.Kill()
	select {
	case <-known.srv.proc.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the process did not exit")
	}
	st, err := d.State(context.Background(), testReq, sess.SessionRef)
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if st.Status != fleet.StatusDead {
		t.Errorf("Status = %q, want dead", st.Status)
	}
}

// ---- Oracle: a create that fails leaves nothing behind -----------------------

func TestCreate_FailedSpawnLeavesNothingBehind(t *testing.T) {
	for _, marker := range []string{".fake-fail-ready", ".fake-fail-create"} {
		t.Run(marker, func(t *testing.T) {
			d, root := newIsolatedDriver(t)
			cwd := t.TempDir()
			if err := os.WriteFile(filepath.Join(cwd, marker), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := d.Create(ctx, testReq, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}); err == nil {
				t.Fatal("Create succeeded against a server that cannot come up")
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 {
				t.Errorf("session root is not empty after a failed create: %v", entries)
			}
			d.mu.RLock()
			live := len(d.live)
			d.mu.RUnlock()
			if live != 0 {
				t.Errorf("%d server(s) still tracked after a failed create", live)
			}
			// No idempotency entry was stored: the same key, now able to
			// succeed, creates a session rather than replaying a failure.
			if err := os.Remove(filepath.Join(cwd, marker)); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Create(ctx, testReq, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}); err != nil {
				t.Fatalf("retry with the same key: %v", err)
			}
		})
	}
}

// ---- Oracle: this machine's sessionEnv reaches the session -------------------

func TestIsolation_SessionEnvPrecedenceAndFreshRead(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "absent")
	d, _ := newIsolatedDriver(t, WithSessionEnv([]sessionenv.Entry{
		{Name: "MACHINE_IDENTITY", FromFile: secret, Required: true},
		{Name: "NICE_TO_HAVE", FromFile: secret},
		{Name: "NEEDS_REPAIR", FromFile: missing, Required: true, AppliesTo: sessionenv.Scope{Agents: []string{"broken"}}},
	}))

	// Configured values arrive; the caller wins on a non-required entry.
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Env: map[string]string{"NICE_TO_HAVE": "mine"}})
	vars := inside(t, d, sess.ID).vars()
	if vars["MACHINE_IDENTITY"] != "v1" || vars["NICE_TO_HAVE"] != "mine" {
		t.Errorf("MACHINE_IDENTITY=%q NICE_TO_HAVE=%q", vars["MACHINE_IDENTITY"], vars["NICE_TO_HAVE"])
	}

	// The file is read fresh on every create.
	if err := os.WriteFile(secret, []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	sess2 := mustCreate(t, d, "k2", fleet.SessionSpec{})
	if got := inside(t, d, sess2.ID).vars()["MACHINE_IDENTITY"]; got != "v2" {
		t.Errorf("a rotated file was not picked up: %q", got)
	}

	// A required entry refuses ANY caller value, without reading the file.
	_, err := d.Create(context.Background(), testReq, "k3", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(t.TempDir()), Env: map[string]string{"MACHINE_IDENTITY": "x"},
	})
	if kindOfErr(err) != fleet.ErrorInvalid {
		t.Errorf("required entry + caller value = %v, want ErrorInvalid", err)
	}

	// A required entry this machine cannot back is the operator's problem.
	_, err = d.Create(context.Background(), testReq, "k4", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(t.TempDir()), Agent: "broken",
	})
	if kindOfErr(err) != fleet.ErrorUnsupported {
		t.Errorf("missing required file = %v, want ErrorUnsupported", err)
	}
}

// ---- Oracle: appliesTo.runtimes scopes a credential to one runtime (#294) -----

func TestIsolation_SessionEnvIsScopedByRuntime(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, _ := newIsolatedDriver(t, WithSessionEnv([]sessionenv.Entry{
		{Name: "FOR_THIS_RUNTIME", FromFile: secret, Required: true,
			AppliesTo: sessionenv.Scope{Runtimes: []string{string(DefaultRuntime)}}},
		// Required, and scoped to another runtime: it must neither reach this
		// runtime's session nor refuse the create for a file it never reads.
		{Name: "FOR_ANOTHER_RUNTIME", FromFile: filepath.Join(t.TempDir(), "absent"), Required: true,
			AppliesTo: sessionenv.Scope{Runtimes: []string{"claude-code-tmux"}}},
		{Name: "FOR_EVERY_RUNTIME", FromFile: secret},
	}))

	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	vars := inside(t, d, sess.ID).vars()
	if vars["FOR_THIS_RUNTIME"] != "v1" {
		t.Errorf("FOR_THIS_RUNTIME = %q, want it delivered to a session on the scoped runtime", vars["FOR_THIS_RUNTIME"])
	}
	if v, ok := vars["FOR_ANOTHER_RUNTIME"]; ok {
		t.Errorf("FOR_ANOTHER_RUNTIME = %q reached a session on a different runtime", v)
	}
	if vars["FOR_EVERY_RUNTIME"] != "v1" {
		t.Errorf("an unscoped entry = %q, want it on every runtime", vars["FOR_EVERY_RUNTIME"])
	}
}

// #365: the same variable name declared once per runtime. A session on this
// runtime holds this runtime's value — in its real process environment — and
// the other runtime's entry is neither delivered nor read, in either file order.
func TestIsolation_SameNameOnDisjointRuntimesGivesThisRuntimeItsOwnValue(t *testing.T) {
	mine := filepath.Join(t.TempDir(), "mine")
	if err := os.WriteFile(mine, []byte("narrow-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries := []sessionenv.Entry{
		{Name: "GH_TOKEN", FromFile: mine, Required: true,
			AppliesTo: sessionenv.Scope{Runtimes: []string{string(DefaultRuntime)}}},
		{Name: "GH_TOKEN", FromFile: filepath.Join(t.TempDir(), "broad-absent"), Required: true,
			AppliesTo: sessionenv.Scope{Runtimes: []string{"claude-code-tmux"}}},
	}
	// The pair is also accepted at startup. This is the call that failed on the
	// Windows runner while #365 was wrapped — a temp path is absolute there but
	// has no leading "/" — until Validate judged fromFile by the host's rule (#386).
	if err := sessionenv.Validate(entries, nil); err != nil {
		t.Fatalf("a pair that is disjoint by runtime, over host-absolute files, was refused at startup: %v", err)
	}
	for i, order := range [][]sessionenv.Entry{entries, {entries[1], entries[0]}} {
		d, _ := newIsolatedDriver(t, WithSessionEnv(order))
		sess := mustCreate(t, d, "same-name-"+strconv.Itoa(i), fleet.SessionSpec{})
		if got := inside(t, d, sess.ID).vars()["GH_TOKEN"]; got != "narrow-token" {
			t.Errorf("order %d: GH_TOKEN = %q, want this runtime's own value", i, got)
		}
	}
}

func TestNew_RefusesASessionEnvEntryNamingAVariableTheDriverOwns(t *testing.T) {
	exe, _ := os.Executable()
	_, err := New(context.Background(), "test-machine", WithBinary(exe),
		WithSessionEnv([]sessionenv.Entry{{Name: "HOME", FromFile: "/etc/x"}}))
	if err == nil {
		t.Fatal("New accepted a sessionEnv entry naming HOME")
	}
}

// #326: this runtime learns a session's id only after its server is up, so an
// entry exporting the session's own identity cannot be honoured — refused at
// construction unless scoped away from this runtime.
func TestNew_RefusesASessionIdentityEntryThatReachesThisRuntime(t *testing.T) {
	exe, _ := os.Executable()
	_, err := New(context.Background(), "test-machine", WithBinary(exe),
		WithSessionEnv([]sessionenv.Entry{{Name: "SESSION_REF", FromSession: "ref"}}))
	if err == nil {
		t.Fatal("New accepted an unscoped session-identity entry it cannot honour")
	}
	if _, err := New(context.Background(), "test-machine", WithBinary(exe),
		WithSessionEnv([]sessionenv.Entry{{Name: "SESSION_REF", FromSession: "ref",
			AppliesTo: sessionenv.Scope{Runtimes: []string{"other-runtime"}}}})); err != nil {
		t.Errorf("an entry scoped to another runtime was refused: %v", err)
	}
}

func TestNew_RefusesARuntimePathUnderTheHomeOrRelative(t *testing.T) {
	exe, _ := os.Executable()
	if _, err := New(context.Background(), "m", WithBinary(exe), WithRuntimePath([]string{"relative/bin"})); err == nil {
		t.Error("a relative runtime path was accepted")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if _, err := New(context.Background(), "m", WithBinary(exe), WithRuntimePath([]string{filepath.Join(home, ".local", "bin")})); err == nil {
			t.Error("a runtime path under the home directory was accepted")
		}
	}
	if _, err := New(context.Background(), "m", WithBinary(exe), WithRuntimePath([]string{absToolsDir()})); err != nil {
		t.Errorf("a system runtime path was refused: %v", err)
	}
}

func TestIsolation_RuntimePathReachesTheSession(t *testing.T) {
	d, _ := newIsolatedDriver(t, WithRuntimePath([]string{absToolsDir()}))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	path := inside(t, d, sess.ID).vars()["PATH"]
	if !strings.HasPrefix(path, absToolsDir()+string(os.PathListSeparator)) {
		t.Errorf("PATH = %q, want the allow-listed directory first", path)
	}
}

// ---- Oracle: names the driver owns are refused, and nothing starts -----------

func TestCreate_RefusesEnvNamingAVariableTheDriverOwns(t *testing.T) {
	for _, name := range []string{"HOME", "OPENCODE_SERVER_PASSWORD", "XDG_DATA_HOME"} {
		d, root := newIsolatedDriver(t)
		_, err := d.Create(context.Background(), testReq, "k-"+name, fleet.SessionSpec{
			Cwd: fleet.AbsolutePath(t.TempDir()), Env: map[string]string{name: "x"},
		})
		if kindOfErr(err) != fleet.ErrorInvalid {
			t.Errorf("env %s = %v, want ErrorInvalid", name, err)
		}
		if entries, _ := os.ReadDir(root); len(entries) != 0 {
			t.Errorf("env %s: a session directory was made before the refusal", name)
		}
		d.mu.RLock()
		live := len(d.live)
		d.mu.RUnlock()
		if live != 0 {
			t.Errorf("env %s: a server was started before the refusal", name)
		}
	}
}

// ---- Oracle: the same key, concurrently, starts ONE process ------------------

func TestCreate_ConcurrentCreatesWithOneKeyStartOneProcess(t *testing.T) {
	d, _ := newIsolatedDriver(t)
	cwd := fleet.AbsolutePath(t.TempDir())
	var wg sync.WaitGroup
	ids := make([]string, 3)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			sess, err := d.Create(ctx, testReq, "same-key", fleet.SessionSpec{Cwd: cwd})
			if err != nil {
				t.Errorf("Create: %v", err)
				return
			}
			ids[i] = sess.ID
		}(i)
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	if ids[0] == "" || ids[0] != ids[1] || ids[1] != ids[2] {
		t.Fatalf("ids = %v, want one id three times", ids)
	}
	d.mu.RLock()
	live := len(d.live)
	d.mu.RUnlock()
	if live != 1 {
		t.Errorf("%d servers are running, want exactly 1", live)
	}
}

// ---- Capabilities and shared mode --------------------------------------------

func TestCapabilities_IsolationIsDeclaredByMode(t *testing.T) {
	iso, _ := newIsolatedDriver(t)
	if !iso.Capabilities().IsolatesEnvironment {
		t.Error("an isolated-mode driver reports IsolatesEnvironment: false")
	}
	shared := newTestDriver(t, newFakeServer(t))
	if shared.Capabilities().IsolatesEnvironment {
		t.Error("a shared-mode driver reports IsolatesEnvironment: true")
	}
}

func TestSharedMode_RefusesEnvAndIsolateEnvironmentAsUnsupported(t *testing.T) {
	d := newTestDriver(t, newFakeServer(t))
	for name, spec := range map[string]fleet.SessionSpec{
		"env":                {Cwd: "/w", Env: map[string]string{"A": "b"}},
		"isolateEnvironment": {Cwd: "/w", IsolateEnvironment: true},
	} {
		_, err := d.Create(context.Background(), testReq, "k-"+name, spec)
		if kindOfErr(err) != fleet.ErrorUnsupported {
			t.Errorf("%s in shared mode = %v, want ErrorUnsupported", name, err)
		}
	}
}

func TestIsolatedMode_HonoursIsolateEnvironment(t *testing.T) {
	d, _ := newIsolatedDriver(t)
	mustCreate(t, d, "k1", fleet.SessionSpec{IsolateEnvironment: true})
}

// muster #392: the server loads the account's own configuration before any
// session exists, so there is nothing per session to narrow. The capability is
// never declared, and a create that sets the field is refused — in both modes,
// including the one that isolates the environment.
func TestIsolateConfigurationIsRefusedAndNeverDeclared(t *testing.T) {
	iso, _ := newIsolatedDriver(t)
	shared := newTestDriver(t, newFakeServer(t))
	for name, d := range map[string]*Driver{"isolated": iso, "shared": shared} {
		if d.Capabilities().IsolatesConfiguration {
			t.Errorf("%s: the driver declares IsolatesConfiguration", name)
		}
		_, err := d.Create(context.Background(), testReq, "k-cfg-"+name, fleet.SessionSpec{Cwd: "/w", IsolateConfiguration: true})
		if kindOfErr(err) != fleet.ErrorUnsupported {
			t.Errorf("%s: Create = %v, want ErrorUnsupported", name, err)
		}
	}
}

// muster #682: the runtime's file watcher hangs first turns, so a started
// runtime has it off; the create's own value replaces the default.
func TestBuildEnv_FileWatcherIsOffUnlessTheCallerSaysOtherwise(t *testing.T) {
	const name = "OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER"
	if ownedName(name) {
		t.Fatalf("%s is an owned name, so a caller could not replace it", name)
	}
	d, _ := newIsolatedDriver(t)
	value := func(extra map[string]string) string {
		for _, kv := range d.buildEnv(t.TempDir(), extra) {
			if k, v, ok := strings.Cut(kv, "="); ok && k == envKey(name) {
				return v
			}
		}
		return "<unset>"
	}
	if got := value(nil); got != "1" {
		t.Errorf("default %s = %q, want 1", name, got)
	}
	if got := value(map[string]string{name: "0"}); got != "0" {
		t.Errorf("%s with the caller's 0 = %q, want 0", name, got)
	}
}

// muster #722: the runtime's npm audit of a project's plugin install does not
// finish on 1.19.6, so a started runtime has the audit off; a sessionEnv entry or
// the create's own value replaces the default, like the file watcher above.
func TestBuildEnv_AuditIsOffUnlessTheCallerSaysOtherwise(t *testing.T) {
	const name = "npm_config_audit"
	if ownedName(name) {
		t.Fatalf("%s is an owned name, so a caller could not replace it", name)
	}
	d, _ := newIsolatedDriver(t)
	value := func(extra map[string]string) string {
		for _, kv := range d.buildEnv(t.TempDir(), extra) {
			if k, v, ok := strings.Cut(kv, "="); ok && k == envKey(name) {
				return v
			}
		}
		return "<unset>"
	}
	if got := value(nil); got != "false" {
		t.Errorf("default %s = %q, want false", name, got)
	}
	if got := value(map[string]string{name: "true"}); got != "true" {
		t.Errorf("%s with the caller's true = %q, want true", name, got)
	}
}

// muster #886: a pre-approved 2.x session's server gets both names that switch the
// project's configuration off, with the driver's value, whatever the create or
// the machine's sessionEnv put there. 2.6.6 reads one before the other, so one
// name left to the caller would turn the project back on.
func TestIsolation_APreApproved2xSessionGetsBothProjectConfigSwitches(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	widenSupportedRuntime(t)
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	names := []string{"OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_CONFIG_PROJECT_DISABLE"}
	for _, c := range []struct {
		name    string
		create  map[string]string
		machine map[string]string
	}{
		{name: "neither set"},
		{name: "the create sets both empty", create: map[string]string{names[0]: "", names[1]: ""}},
		{name: "the create sets both to 0", create: map[string]string{names[0]: "0", names[1]: "0"}},
		{name: "the machine sets both to 0", machine: map[string]string{names[0]: "0", names[1]: "0"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var entries []sessionenv.Entry
			for name, value := range c.machine {
				entries = append(entries, sessionenv.Entry{Name: name, FromFile: writeInstructionFile(t, name, value)})
			}
			d, _ := newIsolatedDriver(t, WithSessionEnv(entries))
			sess := mustCreate(t, d, "k-switches", fleet.SessionSpec{
				PermissionMode: fleet.PermissionModeBypass, Env: c.create,
			})
			vars := inside(t, d, sess.ID).vars()
			for _, name := range names {
				if got := vars[envKey(name)]; got != "1" {
					t.Errorf("%s = %q in the server's environment, want 1", name, got)
				}
			}
		})
	}
}

// ---- Oracle: appliesTo.exceptUnder keeps a folder's sessions out (#885) -------

// A session under an excluded folder is started without the variable, on the
// create and again when a restart of the service relaunches it; so is one that
// reaches the folder through a link. The agent's other sessions, a sibling folder
// sharing the prefix among them, keep it.
func TestIsolation_SessionEnvLeavesOutAnExceptedFolder(t *testing.T) {
	root := t.TempDir()
	chat := filepath.Join(root, "chat")
	room := filepath.Join(chat, "room")
	sibling := filepath.Join(root, "chat-archive")
	work := filepath.Join(root, "work")
	for _, p := range []string{room, sibling, work} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secret := filepath.Join(root, "secret")
	if err := os.WriteFile(secret, []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cwds := map[string]string{"ordinary": work, "sibling": sibling, "under": room}
	link := filepath.Join(root, "into-chat")
	if os.Symlink(room, link) == nil {
		cwds["linked"] = link
	}
	want := map[string]bool{"ordinary": true, "sibling": true, "under": false, "linked": false}

	env := WithSessionEnv([]sessionenv.Entry{{Name: "MACHINE_IDENTITY", FromFile: secret, Required: true,
		AppliesTo: sessionenv.Scope{Agents: []string{"build"}, ExceptUnder: []string{chat}}}})
	state := t.TempDir()
	d1 := newStateDriver(t, state, env)
	ids := map[string]string{}
	check := func(d *Driver, when string) {
		t.Helper()
		for name, id := range ids {
			if got := inside(t, d, id).vars()["MACHINE_IDENTITY"] == "v1"; got != want[name] {
				t.Errorf("%s: the %s session was given the variable: %v, want %v", when, name, got, want[name])
			}
		}
	}
	for name, cwd := range cwds {
		ids[name] = mustCreate(t, d1, "k-"+name, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Agent: "build"}).ID
	}
	check(d1, "after the create")
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	d2 := newStateDriver(t, state, env)
	t.Cleanup(func() { _ = d2.Shutdown() })
	listed(t, d2)
	check(d2, "after a restart")
}
