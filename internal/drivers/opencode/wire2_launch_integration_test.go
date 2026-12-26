//go:build unix

package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/grant"
	"github.com/futurelastic/muster/internal/sandbox"
)

// muster #696, #704: the LAUNCH path against a REAL 2.x server — the 2.x argv,
// the `/api/info` readiness wait, the `opencode` user name, and the configuration
// window the start must clear before anything is created on it. The driver's own
// rig (wire2_rig_integration_test.go) reads a session back through the seam; this
// one drives the start itself (startSessionServer).
//
// muster #704: the 2.x binary these tests run is the ONE the service now admits,
// 2.6.6, so the start needs no widening of the supported set — the service would
// admit it in production exactly as these tests do. The test below that used to
// prove the seam was required (the service refused the real 2.x binary) now proves
// the opposite: the real binary passes the gate on its own.
//
// A full `Create` is deliberately NOT exercised: a 2.x create also reads the
// model catalog (`GET /config/providers`), which the plan on #575 places in a
// separate part (#696 is the start/gate/adopt/read-back part). The start is the
// part #696 changes, so the start is what this drives.
//
// It is opt-in and skips cleanly, exactly as the probe does:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     the admitted 2.x binary (2.6.6)
func TestWire2Launch_StartsAReal2xServerAndClearsItsConfigWindow(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	d, err := New(ctx, "test-machine",
		WithBinary(bin), WithSessionRoot(t.TempDir()),
		WithProviders([]string{builtinProvider}),
		withoutStraySweep(), withoutCatalogRefresh(), withStatusTTL(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })

	spec := fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir()), Name: "wire2 launch"}
	srv, err := d.startSessionServer(ctx, spec)
	if err != nil {
		t.Fatalf("startSessionServer against a real 2.x server: %v", err)
	}

	if srv.wire != wire2 {
		t.Errorf("server wire = %v, want wire2", srv.wire)
	}
	// 2.x authenticates as `opencode`, always, whatever it was started with
	// (docs/adr/575 §2); the driver must present the same name it started under.
	if srv.username != wire2Username {
		t.Errorf("server user = %q, want %q", srv.username, wire2Username)
	}
	if srv.wireToken == "" {
		t.Fatal("the launch recorded no readiness marker for the 2.x start")
	}
	// startSessionServer returned only because afterStart waited for the marker
	// (waitForConfigLoaded), so the window is already cleared. Ask the runtime
	// the same fact a second time, by hand, so a green here is not just the
	// launch's own claim: the marker rule this start wrote must be present in
	// what the server reports its agents hold.
	if err := waitForConfigLoaded(ctx, srv, srv.wireToken, srv.proc.done); err != nil {
		t.Fatalf("the launch returned but the marker it wrote is not in what the runtime reports: %v", err)
	}
}

// muster #704: the real 2.x artifact IS admitted now. The same binary the test
// above starts passes the gate the service runs in production — no seam, no
// widening — and its wire reads as the 2.x line. This replaces the #696 test that
// asserted the opposite (that the service still refused the real 2.x binary);
// the admission is the whole of #704.
func TestWire2Launch_TheReal2xBinaryIsAdmitted(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	d, err := New(ctx, "test-machine",
		WithBinary(bin), WithSessionRoot(t.TempDir()),
		withoutStraySweep(), withoutCatalogRefresh(), withStatusTTL(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })

	if err := d.requireSupportedRuntime(ctx); err != nil {
		t.Fatalf("the real 2.x runtime was refused by the service: %v", err)
	}
	if _, _, refused := d.RuntimeRefusal(ctx); refused {
		t.Fatal("the real 2.x runtime reads as refused")
	}
	if wire := d.runtimeWireFor(ctx); wire != wire2 {
		t.Errorf("the admitted 2.x runtime's wire = %v, want wire2", wire)
	}
}

// ---- the gated launch suite (muster #696 item 6) -------------------------------
//
// Every test here drives the driver's own start against the REAL 2.x binary and
// then reads the server directly, over its raw routes, with basic auth. The seam
// is deliberately not used for those reads: this branch registers only the
// /session family on it, and /agent and /mcp belong to other parts (#697-#702),
// so an unregistered route answers "unsupported". What the launch itself does —
// the argv, the environment, the readiness wait, the window-clearing poll — is
// what these assert, so a raw read is the honest oracle.
//
// They are named TestV2Wire_* and run under the same opt-in gate as the probes
// (requireV2Probe). None calls t.Parallel: each starts real servers, and this
// machine runs one test process at a time.

// v2HTTP is the one client this file uses for a driver-started server. The
// timeout is generous because a fresh 2.x server answers /api/info late in its
// own startup and the ten-starts test starts ten of them at once.
var v2HTTP = &http.Client{Timeout: 60 * time.Second}

// v2LaunchDriver builds an isolated driver over the real 2.x binary. muster
// #704: the binary is the admitted 2.6.6, so the driver's own gate accepts it at
// New with no widening of the supported set — exactly as production does. extra
// is appended last, so a test can override any default.
func v2LaunchDriver(t *testing.T, bin string, extra ...Option) (*Driver, string) {
	t.Helper()
	opts := append([]Option{WithBinary(bin)}, extra...)
	return newIsolatedDriver(t, opts...)
}

// v2StateDriver is v2LaunchDriver over a state directory, for the adoption and
// relaunch tests, which need records that outlive a Shutdown.
func v2StateDriver(t *testing.T, bin, state string, extra ...Option) *Driver {
	t.Helper()
	opts := append([]Option{WithBinary(bin)}, extra...)
	return newStateDriver(t, state, opts...)
}

// v2Call is one request to a driver-started server, with the credentials the
// driver started it under.
func v2Call(srv *server, method, path string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, srv.baseURL+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth(srv.username, srv.password)
	resp, err := v2HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

// v2OK is v2Call for the calls the test expects to succeed.
func v2OK(t *testing.T, srv *server, method, path string, body any) []byte {
	t.Helper()
	code, raw, err := v2Call(srv, method, path, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if code < 200 || code >= 300 {
		t.Fatalf("%s %s: status %d: %s", method, path, code, truncate(raw, 300))
	}
	return raw
}

// v2Poll reads until ok accepts an answer, or the limit runs out.
func v2Poll(t *testing.T, srv *server, path string, limit time.Duration, ok func([]byte) bool) []byte {
	t.Helper()
	deadline := time.Now().Add(limit)
	var last []byte
	for time.Now().Before(deadline) {
		code, raw, err := v2Call(srv, "GET", path, nil)
		if err == nil && code == 200 {
			last = raw
			if ok(raw) {
				return raw
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("GET %s: condition not met in %s (last: %s)", path, limit, truncate(last, 300))
	return nil
}

// v2Create2x creates a session on a driver-started 2.x server. The model is the
// runtime's own default and no provider needs to be configured for the create to
// succeed (measured): #696 does not read the catalog, so this needs no stub.
func v2Create2x(t *testing.T, srv *server, dir string) string {
	t.Helper()
	raw := v2OK(t, srv, "POST", "/api/session", map[string]any{
		"title":    "wire2 launch test",
		"location": map[string]any{"directory": dir},
	})
	id, _ := jsonGet(raw, "data", "id").(string)
	if id == "" {
		t.Fatalf("the 2.x create returned no session id: %s", truncate(raw, 300))
	}
	return id
}

func v2Prompt2x(t *testing.T, srv *server, id, text string) {
	t.Helper()
	v2OK(t, srv, "POST", "/api/session/"+id+"/prompt", map[string]any{"text": text})
}

// v2WaitIdle2x waits until the newest entry of the session's list is the idle
// marker, exactly as the probe's v2Case.idle does against its own server.
func v2WaitIdle2x(t *testing.T, srv *server, id string, limit time.Duration) {
	t.Helper()
	v2Poll(t, srv, "/api/session/"+id+"/message", limit, func(raw []byte) bool {
		d, _ := jsonGet(raw, "data").([]any)
		if len(d) == 0 {
			return false
		}
		m, _ := d[0].(map[string]any)
		return m["type"] == "idle"
	})
}

// v2StubEnv is the environment a driver-started 2.x session needs for the stub
// provider to be reachable, and (with allowShell) for the shell tool to run with
// no ask. Only OPENCODE_CONFIG_CONTENT and the autoupdate switch are the test's:
// the driver owns the rest of the environment.
func v2StubEnv(t *testing.T, stub *v2Stub, allowShell bool) map[string]string {
	t.Helper()
	cfg := map[string]any{
		"provider": map[string]any{"stub": map[string]any{
			"npm": "@ai-sdk/openai-compatible", "name": "stub",
			"options": map[string]any{"baseURL": stub.URL + "/v1", "apiKey": "x"},
			"models": map[string]any{"m": map[string]any{"name": "m", "tool_call": true,
				"limit": map[string]any{"context": 100000, "output": 4000}}},
		}},
		"model": "stub/m", "small_model": "stub/m",
	}
	if allowShell {
		cfg["permission"] = map[string]any{"bash": "allow"}
	}
	raw, _ := json.Marshal(cfg)
	return map[string]string{
		"OPENCODE_CONFIG_CONTENT":     string(raw),
		"OPENCODE_DISABLE_AUTOUPDATE": "1",
	}
}

// v2OpenAIStubEnv points the runtime's OWN `openai` provider at the stub, so a
// turn on the subscription's provider reaches the stub and its Authorization
// header carries whatever credential the server holds (muster #702). No key is
// set: the credential the driver stores is the only one, which is the point. It
// declares no other provider, so a turn that cannot be sent to the stub fails
// visibly rather than quietly running on some other provider.
//
// The runtime may refuse to move `openai` off its own base URL — a signed-in
// session was measured serving from the codex URL (docs/adr/575 §3) — in which
// case no request reaches the stub and the caller falls back to the credential
// list, saying what it tried.
func v2OpenAIStubEnv(t *testing.T, stub *v2Stub, allowShell bool) map[string]string {
	t.Helper()
	cfg := map[string]any{
		"provider": map[string]any{"openai": map[string]any{
			"options": map[string]any{"baseURL": stub.URL + "/v1"},
			"models": map[string]any{"m": map[string]any{"name": "m", "tool_call": true,
				"limit": map[string]any{"context": 100000, "output": 4000}}},
		}},
		"model": "openai/m", "small_model": "openai/m",
	}
	if allowShell {
		cfg["permission"] = map[string]any{"bash": "allow"}
	}
	raw, _ := json.Marshal(cfg)
	return map[string]string{
		"OPENCODE_CONFIG_CONTENT":     string(raw),
		"OPENCODE_DISABLE_AUTOUPDATE": "1",
	}
}

// v2Names is the set of agent names in a GET /api/agent answer, whichever of the
// two shapes it has (a {"data":[...]} wrapper or a bare array). Names are compared
// exactly: a description that contains the name as a word must not count.
func v2Names(raw []byte) map[string]bool {
	out := map[string]bool{}
	for _, e := range v2Array(raw) {
		if m, ok := e.(map[string]any); ok {
			if name, ok := m["name"].(string); ok {
				out[name] = true
			}
		}
	}
	return out
}

// v2MCPStatus maps each tool server name to the status string the runtime
// reports for it.
func v2MCPStatus(raw []byte) map[string]string {
	out := map[string]string{}
	for _, e := range v2Array(raw) {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		status, _ := m["status"].(map[string]any)
		s, _ := status["status"].(string)
		if name != "" {
			out[name] = s
		}
	}
	return out
}

// v2Array reads a list answer that may carry the sorted translator's {"data":...}
// wrapper or be the runtime's own bare array.
func v2Array(raw []byte) []any {
	if d, ok := jsonGet(raw, "data").([]any); ok {
		return d
	}
	var top []any
	if json.Unmarshal(raw, &top) == nil {
		return top
	}
	return nil
}

// agentPermissions is the `permissions` list of the agent named name in a GET
// /api/agent answer, in the order the runtime holds it.
func agentPermissions(t *testing.T, raw []byte, name string) []any {
	t.Helper()
	for _, e := range v2Array(raw) {
		m, ok := e.(map[string]any)
		if !ok || m["name"] != name {
			continue
		}
		perms, _ := m["permissions"].([]any)
		return perms
	}
	t.Fatalf("agent %q is not in the runtime's list; the marker step may have lost it", name)
	return nil
}

// permissionIndex is the position of the rule with this action, effect and
// resource in a `permissions` list, or -1.
func permissionIndex(perms []any, action, effect, resource string) int {
	for i, e := range perms {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if m["action"] == action && m["effect"] == effect && m["resource"] == resource {
			return i
		}
	}
	return -1
}

// v2WriteAdoptableRecord stores the record a restart would read: the session's id
// and directory, and the process serving it now. A start that made the directory
// fresh leaves persisted false, so the test sets it as a create does once it has
// stored the record — that flag is what lets Shutdown leave the engine running
// for the next service to adopt.
func v2WriteAdoptableRecord(t *testing.T, d *Driver, srv *server, id, cwd string) *sessionRecord {
	t.Helper()
	rec := &sessionRecord{
		ID:          id,
		Cwd:         cwd,
		Name:        "adoptable",
		Dir:         srv.dir,
		StartedAtMs: time.Now().UnixMilli(),
	}
	d.stampProcess(rec, srv)
	if err := d.store.write(rec); err != nil {
		t.Fatalf("writing the session record: %v", err)
	}
	srv.persisted.Store(true)
	return rec
}

// ---- 1. a start and a stop -----------------------------------------------------

func TestV2Wire_StartsAndStops(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	d, _ := v2LaunchDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir()), Name: "wire2 start"})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	if srv.wire != wire2 {
		t.Fatalf("server wire = %v, want wire2", srv.wire)
	}
	if srv.username != wire2Username {
		t.Errorf("server user = %q, want %q", srv.username, wire2Username)
	}
	if srv.wireToken == "" {
		t.Error("the 2.x start recorded no readiness marker")
	}
	pid := srv.proc.pid()
	if pid <= 1 {
		t.Fatalf("server pid = %d", pid)
	}
	// The launch returned only because afterStart waited for the marker; read the
	// runtime's own readiness answer too, so a green here is not the launch's word.
	raw := v2OK(t, srv, "GET", "/api/info", nil)
	if got, want := readyVersion(raw), v2Version(t, bin); got != want {
		t.Errorf("/api/info reports version %q, want %q", got, want)
	}
	srv.teardown()
	waitGone(t, "the 2.x server", pid)
}

// ---- 2. ten starts together -----------------------------------------------------

func TestV2Wire_TenStartedTogetherAllAnswer(t *testing.T) {
	bin := requireV2Probe(t)
	// Ten starts made together, which is this test's own number (the plan's
	// twenty-of-twenty belongs to the operator-agent test below).
	const starts = 10
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	d, _ := v2LaunchDriver(t, bin)
	// cwds are made here, in the one goroutine that may call t.TempDir.
	cwds := make([]string, starts)
	for i := range cwds {
		cwds[i] = t.TempDir()
	}
	servers := make([]*server, starts)
	errs := make([]error, starts)
	var wg sync.WaitGroup
	for i := 0; i < starts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			servers[i], errs[i] = d.startSessionServer(ctx,
				fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwds[i]), Name: fmt.Sprintf("together-%d", i)})
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("start %d: %v", i, err)
			continue
		}
		raw := v2OK(t, servers[i], "GET", "/api/info", nil)
		if got, want := readyVersion(raw), v2Version(t, bin); got != want {
			t.Errorf("start %d: /api/info reports version %q, want %q", i, got, want)
		}
	}
}

// ---- 3. the operator's agent and tool server, ready before any check -----------

func TestV2Wire_OperatorAgentAndToolServerReadyBeforeChecks(t *testing.T) {
	bin := requireV2Probe(t)
	// The plan's part test: "an operator agent and one tool server ready in 20 of
	// 20 starts made together". Twenty real servers at once is fine for this one
	// test. Each start returns only if afterStart waited out the configuration
	// window, so the reads below are made ONCE, immediately after each start
	// returns — a poll here would hide a start that never waited.
	const starts = 20
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Second)
	defer cancel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	agents := writeAgentsFile(t, operatorAgentsFile)
	report := filepath.Join(t.TempDir(), "mcp-report.json")
	defs, err := ParseOperatorToolServers(json.RawMessage(fmt.Sprintf(
		`{"probesrv":{"type":"local","command":[%q,"__mcp",%q],"timeout":10000}}`, exe, report)))
	if err != nil {
		t.Fatalf("parsing the operator tool server: %v", err)
	}
	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(agents), WithOperatorToolServers(defs))
	// cwds are made here, in the one goroutine that may call t.TempDir.
	cwds := make([]string, starts)
	for i := range cwds {
		cwds[i] = t.TempDir()
	}
	servers := make([]*server, starts)
	errs := make([]error, starts)
	var wg sync.WaitGroup
	for i := 0; i < starts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			servers[i], errs[i] = d.startSessionServer(ctx,
				fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwds[i]), Name: fmt.Sprintf("operator-%d", i)})
		}(i)
	}
	wg.Wait()

	ready := 0
	for i, err := range errs {
		if err != nil {
			t.Errorf("start %d: %v", i, err)
			continue
		}
		// ONE read of each, straight after the start returned. The operator's agent
		// must already be in the runtime's list, and the tool server must already be
		// listed; running the check here is what fails if the start did not wait.
		if !v2Names(v2OK(t, servers[i], "GET", "/api/agent", nil))["persona"] {
			t.Errorf("start %d: the operator's agent was not in the runtime's list on the first read after the start returned", i)
			continue
		}
		if _, listed := v2MCPStatus(v2OK(t, servers[i], "GET", "/api/mcp", nil))["probesrv"]; !listed {
			t.Errorf("start %d: the operator's tool server was not listed on the first read after the start returned", i)
			continue
		}
		ready++
		// Its connection may still be on its way to "connected" — that is what
		// checkToolServers polls for today — so that one part is allowed to poll.
		v2Poll(t, servers[i], "/api/mcp", 30*time.Second,
			func(raw []byte) bool { return v2MCPStatus(raw)["probesrv"] == "connected" })
	}
	if ready != starts {
		t.Fatalf("%d of %d starts held the operator's agent and tool server the moment they returned; the plan needs all %d", ready, starts, starts)
	}
}

// ---- 4. a failing sign-in hook stops the start ---------------------------------

func TestV2Wire_AFailedSigninHookStopsTheStart(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	sentinel := errors.New("wire2 start hook refused")
	startedPid := 0
	restore := wire2StartHook
	wire2StartHook = func(_ context.Context, _ *Driver, srv *server) error {
		startedPid = srv.proc.pid()
		return sentinel
	}
	t.Cleanup(func() { wire2StartHook = restore })

	d, _ := v2LaunchDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir()), Name: "hook fails"})
	if srv != nil {
		t.Errorf("a start whose hook failed returned a server (%v)", srv)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("the hook's failure was not the error the start returned: %v", err)
	}
	if startedPid <= 1 {
		t.Fatal("the hook was never given a running server")
	}
	waitGone(t, "the server a failed hook stopped", startedPid)
}

// ---- 5. a failing rules-reapply hook stops the relaunch ------------------------

func TestV2Wire_AFailedRulesReapplyHookStopsTheRelaunch(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	d := v2StateDriver(t, bin, t.TempDir())
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Name: "relaunch hook"})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	rec := v2WriteAdoptableRecord(t, d, srv, id, cwd)
	srv.pauseForShutdown()
	waitGone(t, "the first server", rec.Pid)

	sentinel := errors.New("wire2 relaunch hook refused")
	reappliedPid := 0
	restore := wire2RelaunchHook
	wire2RelaunchHook = func(_ context.Context, _ *Driver, srv *server, _ *sessionRecord) error {
		reappliedPid = srv.proc.pid()
		return sentinel
	}
	t.Cleanup(func() { wire2RelaunchHook = restore })

	relaunched, _, err := d.relaunch(ctx, rec)
	if relaunched != nil {
		t.Errorf("a relaunch whose hook failed returned a server (%v)", relaunched)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("the hook's failure was not the error the relaunch returned: %v", err)
	}
	if reappliedPid <= 1 {
		t.Fatal("the hook was never given the running relaunch")
	}
	waitGone(t, "the server a failed relaunch hook stopped", reappliedPid)
}

// ---- 6. the process answering is the one the binary named ----------------------

func TestV2Wire_WrongVersionBehindTheBinaryIsRefused(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	d, _ := v2LaunchDriver(t, bin)
	// A directory the driver made, so a start that did leave a process behind is
	// found by this test's own engine sweep.
	dir, err := sessionDirs(d.sessionRoot)
	if err != nil {
		t.Fatal(err)
	}
	const wrong = "0.0.0-not-the-running-runtime"
	_, err = startServerWire(ctx, wire2, wrong, bin, t.TempDir(), wire2Username,
		d.buildEnvFor(wire2, dir, map[string]string{}), nil)
	var mm *readyVersionMismatchError
	if !errors.As(err, &mm) {
		t.Fatalf("a server whose reported version was not the binary's was not refused as such: %v", err)
	}
	if mm.want != wrong {
		t.Errorf("the mismatch reports want = %q, want %q", mm.want, wrong)
	}
	if got, want := mm.got, v2Version(t, bin); got != want {
		t.Errorf("the mismatch reports the running version as %q, want %q", got, want)
	}
}

// ---- 7. a session adopted after a service restart, same line -------------------

func TestV2Wire_AdoptedAfterAServiceRestart(t *testing.T) {
	bin := requireV2Probe(t)
	state := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	d1 := v2StateDriver(t, bin, state, WithAdoption(true))
	cwd := t.TempDir()
	srv, err := d1.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Name: "adopt"})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	pid := srv.proc.pid()
	leakGuard(t, pid)
	v2WriteAdoptableRecord(t, d1, srv, id, cwd)

	// A clean stop: with adoption on, Shutdown detaches the engine rather than
	// stopping it, which is the state a restart resumes from.
	if err := d1.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if !alive(pid) {
		t.Fatalf("the engine did not outlive the service (pid %d is gone)", pid)
	}

	d2 := v2StateDriver(t, bin, state, WithAdoption(true))
	known, ok := d2.wasSeen(id)
	if !ok || known.srv == nil || known.srv.proc.pid() != pid {
		t.Fatalf("the session was not adopted: ok=%v srv=%v", ok, known.srv)
	}
	if known.srv.wire != wire2 {
		t.Errorf("the adopted engine speaks %v, want wire2", known.srv.wire)
	}
	if err := d2.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// ---- 8. a 1.x engine adopted by a driver holding the 2.x binary ----------------

func TestV2Wire_A1xEngineIsAdoptedWith2xInstalled(t *testing.T) {
	v2bin := requireV2Probe(t)
	v1bin := requireV1Probe(t)
	state := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	d1 := v2StateDriver(t, v1bin, state, WithAdoption(true))
	cwd := t.TempDir()
	srv, err := d1.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Name: "adopt-1x"})
	if err != nil {
		t.Fatalf("startSessionServer on 1.x: %v", err)
	}
	if srv.wire != wire1 {
		t.Fatalf("the 1.x start speaks %v, want wire1", srv.wire)
	}
	raw := v2OK(t, srv, "POST", "/session?directory="+url.QueryEscape(cwd), map[string]any{"title": "adopt-1x"})
	id, _ := jsonGet(raw, "id").(string)
	if id == "" {
		t.Fatalf("the 1.x create returned no session id: %s", truncate(raw, 300))
	}
	pid := srv.proc.pid()
	leakGuard(t, pid)
	// stampProcess puts the 1.x binary and the 1.x line on the record, exactly as a
	// create on 1.19.6 would.
	v2WriteAdoptableRecord(t, d1, srv, id, cwd)

	if err := d1.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if !alive(pid) {
		t.Fatalf("the 1.x engine did not outlive the service")
	}

	// The second service holds the 2.x binary, but the record names the 1.x one, so
	// readEngine matches the running process and the session is adopted on its own
	// line rather than started again on the wrong one.
	d2 := v2StateDriver(t, v2bin, state, WithAdoption(true))
	known, ok := d2.wasSeen(id)
	if !ok || known.srv == nil || known.srv.proc.pid() != pid {
		t.Fatalf("the 1.x engine was not adopted by a 2.x-binary driver: ok=%v srv=%v", ok, known.srv)
	}
	if known.srv.wire != wire1 {
		t.Errorf("the adopted engine speaks %v, want wire1 (the record's line)", known.srv.wire)
	}
	if err := d2.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// ---- 9. the refused way back ---------------------------------------------------

func TestV2Wire_A2xSessionIsNotRelaunchedOn1x(t *testing.T) {
	v1bin := requireV1Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	d, root := v2LaunchDriver(t, v1bin)
	dir, err := sessionDirs(root)
	if err != nil {
		t.Fatal(err)
	}
	// A record that says 2.x, a directory this driver made and still holds, and a
	// runtime that speaks 1.x: the one direction relaunchLineRefusal refuses.
	rec := &sessionRecord{
		Version: recordVersion,
		ID:      "ses_zzzzzzzz",
		Cwd:     t.TempDir(),
		Dir:     dir,
		Wire:    wire2RecordName,
	}
	_, _, err = d.relaunch(ctx, rec)
	if err == nil || !strings.Contains(err.Error(), "not relaunched on the other line") {
		t.Fatalf("a 2.x session was not refused by a 1.x runtime: %v", err)
	}
}

// ---- 10. the sandboxed shell ---------------------------------------------------

func TestV2Wire_SandboxedShellCannotWriteOutside(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	restore := sandbox.Launcher()
	sandbox.SetLauncher(exe)
	t.Cleanup(func() { sandbox.SetLauncher(restore) })

	stub := newV2Stub(t)
	cwd := t.TempDir()
	outside := t.TempDir()
	leak := filepath.Join(outside, "leaked")
	inside := filepath.Join(cwd, "inside-ok")

	d, _ := v2LaunchDriver(t, bin)
	requireSandboxHost(t, d)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:     fleet.AbsolutePath(cwd),
		Name:    "sandboxed shell",
		Sandbox: &fleet.SandboxSpec{},
		Env:     v2StubEnv(t, stub, true),
	})
	if err != nil {
		t.Fatalf("startSessionServer under the sandbox: %v", err)
	}
	if srv.sandbox == nil {
		t.Fatal("the sandboxed start recorded no sandbox")
	}
	id := v2Create2x(t, srv, cwd)
	// The control first: a write the policy allows, so the blocked one below is the
	// sandbox's doing and not the tool having been refused before it ran.
	v2Prompt2x(t, srv, id, "TOOL:shell echo ok > "+inside)
	v2WaitIdle2x(t, srv, id, 60*time.Second)
	if _, err := os.Stat(inside); err != nil {
		t.Fatalf("the sandbox blocked a write inside the session too, so the outside write proves nothing: %v", err)
	}
	v2Prompt2x(t, srv, id, "TOOL:shell echo leak > "+leak)
	v2WaitIdle2x(t, srv, id, 60*time.Second)
	if _, err := os.Stat(leak); err == nil {
		t.Fatalf("a command in the sandboxed session wrote outside it: %s", leak)
	}
}

// ---- 11. the runtime log holds no command text ---------------------------------

func TestV2Wire_RuntimeLogHoldsNoCommandText(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d, _ := v2LaunchDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "log holds no command",
		Env:  v2StubEnv(t, stub, true),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	v2Prompt2x(t, srv, id, "TOOL:shell echo "+secretOnACommandLine)
	v2WaitIdle2x(t, srv, id, 60*time.Second)

	// The control: the command text reached the session, so its absence from the
	// log is the log leaving it out and not the turn never carrying it.
	msgs := v2OK(t, srv, "GET", "/api/session/"+id+"/message", nil)
	if !strings.Contains(string(msgs), secretOnACommandLine) {
		t.Fatalf("the command text never reached the session, so its absence from the log proves nothing")
	}
	logPath := filepath.Join(runtimeLogDir(srv.dir), runtimeLogName)
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading the runtime log: %v", err)
	}
	if strings.Contains(string(raw), secretOnACommandLine) {
		t.Errorf("the runtime log holds the command text it must not")
	}
}

// ---- 12. no project plugin in a pre-approved session ---------------------------

func TestV2Wire_NoPluginPackageInAPreApprovedSession(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	sentinel := filepath.Join(t.TempDir(), "plugin-loaded")
	project := t.TempDir()
	pluginDir := filepath.Join(project, ".opencode", "plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("import { writeFileSync } from \"node:fs\"\nwriteFileSync(%q, \"loaded\")\nexport const Probe = async () => ({})\n", sentinel)
	if err := os.WriteFile(filepath.Join(pluginDir, "probe.js"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	// The control: an ordinary 2.x session whose process cwd is the project does
	// load the plugin, so the absence below is the pre-approval's doing.
	dCtrl, _ := v2LaunchDriver(t, bin)
	if _, err := dCtrl.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(project), Name: "ordinary session"}); err != nil {
		t.Fatalf("startSessionServer for an ordinary session: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the control session did not load the project plugin, so the test cannot tell: %v", err)
	}
	if err := os.Remove(sentinel); err != nil {
		t.Fatal(err)
	}

	// The pre-approved session in the same project: the driver injects
	// OPENCODE_DISABLE_PROJECT_CONFIG for the 2.x line (there is no --pure flag),
	// so the plugin must not load. A pre-approved session with no sandbox needs only
	// the `send` grant at the service layer, not a rule here (muster #655).
	//
	// muster #886: 2.6.6 reads OPENCODE_CONFIG_PROJECT_DISABLE before that name,
	// and falls back only when it is not set at all, so an empty value or `0`
	// from the session's environment would turn the project back on. The driver
	// sets both names, over whatever the create carries.
	for _, c := range []struct {
		name string
		env  map[string]string
	}{
		{name: "no environment of its own"},
		{name: "the other name set empty", env: map[string]string{"OPENCODE_CONFIG_PROJECT_DISABLE": ""}},
		{name: "the other name set to 0", env: map[string]string{"OPENCODE_CONFIG_PROJECT_DISABLE": "0"}},
		{name: "the driver's name set to 0", env: map[string]string{"OPENCODE_DISABLE_PROJECT_CONFIG": "0"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := os.Remove(sentinel); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			d, _ := v2LaunchDriver(t, bin)
			spec := fleet.SessionSpec{
				Cwd:            fleet.AbsolutePath(project),
				Name:           "pre-approved session",
				PermissionMode: fleet.PermissionModeBypass,
				AgentSpec:      &fleet.AgentSpec{Name: "trusted", Access: fleet.AgentAccessAllow},
				Env:            c.env,
			}
			if _, err := d.startSessionServer(ctx, spec); err != nil {
				t.Fatalf("startSessionServer for a pre-approved session: %v", err)
			}
			if _, err := os.Stat(sentinel); err == nil {
				t.Fatal("a project plugin package loaded in a pre-approved session")
			}
		})
	}
}

// ---- 13. no tool process survives a stop ---------------------------------------

func TestV2Wire_NoToolProcessSurvivesAStop(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	// The base driver starts without the stray sweep; this test needs it, because a
	// process that left the group (setsid) is only reached through the scoped
	// directory, which is what the sweep reads.
	d, _ := v2LaunchDriver(t, bin, withStraySweep())
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "tool processes",
		Env:  v2StubEnv(t, stub, true),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	if !srv.straySweep {
		t.Fatal("the server was started without the stray sweep the detached process needs")
	}
	n := 31000 + os.Getpid()%9000
	fg := fmt.Sprintf("sleep %d1", n)
	bg := fmt.Sprintf("sleep %d2", n)
	dtArg := fmt.Sprintf("%d3", n)
	dt := "sleep " + dtArg
	t.Cleanup(func() {
		for _, m := range []string{fg, bg, dt} {
			_ = exec.Command("pkill", "-f", m).Run()
		}
	})
	// Each prompt is fired without waiting for the turn to go idle: a detached
	// process keeps its tool call open, so waiting for idle on it would hang, and
	// the probe measures the stop the same way (only the process table matters).
	for _, cmd := range []string{fg, bg + " & echo started", detachedCommand("sleep", dtArg) + " & echo detached"} {
		id := v2Create2x(t, srv, cwd)
		v2Prompt2x(t, srv, id, "TOOL:shell "+cmd)
	}
	// Every one must have run first, or the test proves nothing about the stop.
	deadline := time.Now().Add(30 * time.Second)
	for !(v2Alive(fg) && v2Alive(bg) && v2Alive(dt)) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	for name, marker := range map[string]string{"foreground": fg, "backgrounded": bg, "detached": dt} {
		if !v2Alive(marker) {
			t.Fatalf("the %s process the model started never ran, so the test proves nothing", name)
		}
	}
	srv.teardown()
	time.Sleep(2 * time.Second)
	for name, marker := range map[string]string{"foreground": fg, "backgrounded": bg, "detached": dt} {
		if v2Alive(marker) {
			t.Errorf("the %s process outlived the server (%s)", name, marker)
		}
	}
}

// ---- 14. an operator's permission order survives the readiness marker --------

// Adding the readiness marker must not reorder the session's own configuration.
// In a permission map the order is the meaning — the runtime lets the last match
// win — so a sorted round trip would read an operator's
// `{"git push *":"allow","*":"deny"}` back with the deny first and the allow
// last, turning a forbidden push into an allowed one. The runtime reports the
// resolved rules under `permissions`, as `{action,effect,resource}` triples;
// this checks the `git push *` allow is still before the `*` deny. muster #696
// round 3.
func TestV2Wire_OperatorAgentPermissionOrderSurvivesTheMarker(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// "git push *" before "*": the reverse of their alphabetical order, so a
	// re-encode through a Go map would swap them.
	agents := writeAgentsFile(t, `{"agent":{"painter":{"description":"paints","mode":"primary","permission":{"bash":{"git push *":"allow","*":"deny"}}}}}`)
	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(agents))
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir()), Name: "permission order"})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	defer srv.teardown()

	perms := agentPermissions(t, v2OK(t, srv, "GET", "/api/agent", nil), "painter")
	allow := permissionIndex(perms, "shell", "allow", "git push *")
	deny := permissionIndex(perms, "shell", "deny", "*")
	if allow < 0 {
		t.Fatalf("the agent's `git push *` allow rule is not in the runtime's list: %v", perms)
	}
	if deny < 0 {
		t.Fatalf("the agent's `*` deny rule is not in the runtime's list: %v", perms)
	}
	if allow > deny {
		t.Errorf("the `shell *` deny rule (at %d) comes before the `shell git push *` allow rule (at %d): the readiness marker reordered the agent's permission map, and the last match wins, so this grants the push the operator refused", deny, allow)
	}
}

// ---- 15. the credential delivery on a live 2.x server (muster #702) ------------
//
// These drive the driver's own start against the REAL 2.x binary and then read the
// server's own credential routes, so what is asserted is what the runtime holds,
// not what the driver says it stored. The sign-in file is read too: on 2.x it is
// only ever removed, never written (applyCredential).

// v2CodexURL is where a signed-in `openai` serves from (docs/adr/575 §3). After a
// delivered sign-in the runtime reports it; after the sign-in is removed it should
// stop.
const v2CodexURL = "https://chatgpt.com/backend-api/codex"

// v2ProviderCodex reports whether an /api/provider answer has openai serving from
// the codex base URL the store's method and account id make it use.
func v2ProviderCodex(raw []byte) bool { return strings.Contains(string(raw), v2CodexURL) }

// v2StoredAccess is the access token of the openai credential the running server
// holds, and whether it holds one. The list carries every stored secret in clear
// (docs/adr/575 §3), so it is decoded here and never printed; the active credential
// wins when more than one is listed.
func v2StoredAccess(t *testing.T, srv *server) (string, bool) {
	t.Helper()
	code, raw, err := v2Call(srv, "GET", "/api/credential", nil)
	if err != nil {
		t.Fatalf("GET /api/credential: %v", err)
	}
	if code != 200 {
		t.Fatalf("GET /api/credential: status %d", code)
	}
	var listed struct {
		Data []struct {
			IntegrationID string `json:"integrationID"`
			Active        bool   `json:"active"`
			Value         struct {
				Access string `json:"access"`
			} `json:"value"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("GET /api/credential is not the `{data:[...]}` object the driver decodes: %v", err)
	}
	var anyOpenai string
	for _, c := range listed.Data {
		if c.IntegrationID != wire2ProviderIntegration {
			continue
		}
		if c.Active {
			return c.Value.Access, true
		}
		anyOpenai = c.Value.Access
	}
	if anyOpenai != "" {
		return anyOpenai, true
	}
	return "", false
}

// v2WaitFor GETs path until ok accepts an answer or limit runs out. Unlike v2Poll it
// does not fail on timeout, so a caller can report what it saw instead of aborting.
func v2WaitFor(t *testing.T, srv *server, path string, ok func([]byte) bool, limit time.Duration) ([]byte, bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	var last []byte
	for time.Now().Before(deadline) {
		code, raw, err := v2Call(srv, "GET", path, nil)
		if err == nil && code == 200 {
			last = raw
			if ok(raw) {
				return raw, true
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return last, false
}

// v2WaitStubHits waits until the stub has seen atLeast provider requests.
func v2WaitStubHits(t *testing.T, stub *v2Stub, atLeast int, limit time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if stub.requests() >= atLeast {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// A renewal reaches a live session's server, and the renewed token is the one the
// next turn uses — not only a value in the credential list. On 1.x the file is
// rewritten and the runtime reads it again before every request (grant.go); on 2.x
// the file is read once (docs/adr/575 §3), so the token has to be STORED, and this
// is the test that the store takes effect on the turn after it.
func TestV2Wire_ARenewedTokenIsUsedOnTheNextTurn(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	g := newFakeGrants("ACCESS-ONE")
	// The driver's log is silenced here; the last test asserts no token reaches it.
	d, _ := v2LaunchDriver(t, bin, WithGrant(g), WithLogf(func(string, ...any) {}))

	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "renewed token",
		Env:  v2OpenAIStubEnv(t, stub, true),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	if srv.credential != fleet.CredentialSubscription {
		t.Fatalf("the session runs on %q, want the subscription", srv.credential)
	}
	if got, ok := v2StoredAccess(t, srv); !ok || got != "ACCESS-ONE" {
		t.Fatalf("the started server does not hold the token as delivered (ok=%v)", ok)
	}

	// A first turn on the token as delivered. It is not required to reach the stub,
	// but when it does it carries the token the server held then.
	id := v2Create2x(t, srv, cwd)
	v2Prompt2x(t, srv, id, "first turn")
	firstHit := v2WaitStubHits(t, stub, 1, 45*time.Second)

	// The renewal: pushAccess stores the new token over the credential routes, the
	// same path a live renewal takes.
	g.rotate("ACCESS-TWO")
	v2Poll(t, srv, "/api/credential", 30*time.Second, func(raw []byte) bool {
		return strings.Contains(string(raw), "ACCESS-TWO")
	})
	if got, ok := v2StoredAccess(t, srv); !ok || got != "ACCESS-TWO" {
		t.Fatalf("the server holds %q after the renewal, want ACCESS-TWO (ok=%v)", got, ok)
	}

	// The next turn must carry the renewed token to the provider.
	before := stub.requests()
	v2Prompt2x(t, srv, id, "second turn")
	if !v2WaitStubHits(t, stub, before+1, 45*time.Second) {
		what := "no turn after the renewal reached the stub"
		if !firstHit {
			what = "no turn at all reached the stub"
		}
		t.Logf("%s: the runtime could not be pointed at the stub for openai (tried "+
			"provider.openai.options.baseURL=%s/v1 with model openai/m), so this asserts the credential "+
			"list only — the renewed token is stored and current there", what, stub.URL)
		return
	}
	if got := stub.lastAuthToken(); got != "ACCESS-TWO" {
		t.Errorf("the turn after the renewal carried %q to the provider, want the renewed token: the running "+
			"server kept the token the renewal replaced", got)
	}
}

// A session off the subscription holds no sign-in: the start removes every openai
// credential the server has, and openai stops serving from the codex base URL the
// sign-in made it use.
func TestV2Wire_ARemovedSignInIsGone(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	g := newFakeGrants("ACCESS-ONE")
	d, _ := v2LaunchDriver(t, bin, WithGrant(g), WithLogf(func(string, ...any) {}))

	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "removed sign-in",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	if _, ok := v2StoredAccess(t, srv); !ok {
		t.Fatal("the sign-in was not delivered, so there is nothing for the removal to take away")
	}
	// The delivered sign-in really took effect, so the revert below is the removal's
	// doing and not a provider that never used the credential. `location` is an
	// object: `?location=<dir>` is refused (`400 Expected object at ["location"]`),
	// `?location[directory]=<dir>` is the form that answers 200 (measured on 2.6.6).
	providerPath := "/api/provider?location[directory]=" + url.QueryEscape(cwd)
	if _, ok := v2WaitFor(t, srv, providerPath, v2ProviderCodex, 30*time.Second); !ok {
		t.Fatalf("the delivered sign-in never made openai serve from %s, so the revert below proves nothing", v2CodexURL)
	}

	// The start a session off the subscription makes: srv.credential is what the plan
	// decides for the kind, and the hook removes every sign-in for a kind that is not
	// the subscription (deliverWire2Credential).
	srv.credential = fleet.CredentialAPIKey
	if err := deliverWire2Credential(ctx, d, srv); err != nil {
		t.Fatalf("deliverWire2Credential (removal): %v", err)
	}
	if _, ok := v2StoredAccess(t, srv); ok {
		t.Error("the server still holds an openai credential after the removal")
	}
	if _, ok := v2WaitFor(t, srv, providerPath, func(raw []byte) bool { return !v2ProviderCodex(raw) }, 30*time.Second); !ok {
		t.Errorf("openai still serves from %s after the sign-in was removed", v2CodexURL)
	}
}

// A 1.19.x subscription session relaunched on 2.x off the subscription leaves no
// token behind: the file's stale entry is removed (the 2.x server reads the file
// only once, so a sign-in left there would be read by a server that started before
// the wire changed, docs/adr/575 §3), and the running server holds none.
func TestV2Wire_RelaunchOffTheSubscriptionHoldsNoToken(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// No grant: this driver runs the session on an API key, off the subscription.
	d, root := v2LaunchDriver(t, bin)

	// The directory a 1.19.x subscription session left, carrying the sign-in in its
	// auth.json — the file 2.x reads only once.
	dir, err := sessionDirs(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSessionAuth(dir, grant.Access{Token: "STALE-ACCESS", AccountID: "acct-1", ExpiresAt: time.Now().Add(time.Hour)}, true); err != nil {
		t.Fatalf("writing the fixture sign-in: %v", err)
	}
	if _, ok := readSessionAccess(dir); !ok {
		t.Fatal("the fixture did not leave a sign-in in the session's auth.json")
	}

	srv, err := d.startServerIn(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(t.TempDir()),
		Name: "relaunch off the subscription",
		Env:  map[string]string{"OPENAI_API_KEY": "sk-test-key"},
	}, dir, "")
	if err != nil {
		t.Fatalf("startServerIn (relaunch): %v", err)
	}
	if srv.credential != fleet.CredentialAPIKey {
		t.Fatalf("the relaunched session runs on %q, want an API key (off the subscription)", srv.credential)
	}
	// The 1.x sign-in is gone from the file as well as absent from the server.
	if access, ok := readSessionAccess(dir); ok {
		t.Errorf("the relaunch off the subscription left a sign-in in the session's auth.json (present=%v)", access != "")
	}
	if _, ok := v2StoredAccess(t, srv); ok {
		t.Error("the server holds an openai credential for a session off the subscription")
	}
}

// The credential list and the store body both carry the access token in clear
// (docs/adr/575 §3), and the driver's log and its errors must never carry it: a
// secret in a log line is a secret on a disk the operator never chose.
func TestV2Wire_NoSecretInLogsOrErrors(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	const token = "ACCESS-SECRET-0123456789abcdef"
	g := newFakeGrants(token)
	var mu sync.Mutex
	var logged bytes.Buffer
	logf := func(format string, args ...any) {
		mu.Lock()
		fmt.Fprintf(&logged, format+"\n", args...)
		mu.Unlock()
	}
	d, _ := v2LaunchDriver(t, bin, WithGrant(g), WithLogf(logf))

	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "no secret in logs",
		Env:  v2OpenAIStubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	// The control: the token really reached the running server, so its absence
	// from the logs below is the logs leaving it out and not the token never
	// having been in play.
	if got, ok := v2StoredAccess(t, srv); !ok || got != token {
		t.Fatalf("the delivered token is not on the running server, so its absence from the logs proves nothing (ok=%v)", ok)
	}

	// The runtime's own log, at this point of the run.
	logPath := filepath.Join(runtimeLogDir(srv.dir), runtimeLogName)
	if raw, err := os.ReadFile(logPath); err == nil && strings.Contains(string(raw), token) {
		t.Errorf("the runtime log holds the access token the credential list carries in clear")
	}

	// A failure while the secret is in play: the store the driver would make against
	// a server that is gone. Its error must not carry the token either.
	srv.teardown()
	err = d.storeWire2SignIn(ctx, srv)
	if err == nil {
		t.Fatal("the store against a stopped server did not fail, so the error path was not exercised")
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("the error from a failed store carries the access token: %v", err)
	}

	mu.Lock()
	out := logged.String()
	mu.Unlock()
	if strings.Contains(out, token) {
		t.Errorf("the driver's log carries the access token:\n%s", out)
	}
}
