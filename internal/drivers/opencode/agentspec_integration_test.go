//go:build unix

package opencode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #631 against the REAL runtime (opt-in, FLEET_OPENCODE_INTEGRATION=1).
// The model is a stub on the loopback; nothing here needs a provider credential.
//
//	FLEET_OPENCODE_V1_BIN=<path>   a 1.19.x binary; `opencode` on PATH without it
//	FLEET_OPENCODE_V2_BIN=<path>   a 2.x binary, for the tests that run on it too
//
// CI runs none of these: it has no runtime binary.

// integrationRuntimes is the runtimes these tests were given, by line.
func integrationRuntimes(t *testing.T) (v1, v2 string) {
	t.Helper()
	if os.Getenv("FLEET_OPENCODE_INTEGRATION") != "1" {
		t.Skip("set FLEET_OPENCODE_INTEGRATION=1 to run against a real opencode server")
	}
	v1, v2 = os.Getenv(v1BinEnv), os.Getenv(v2BinEnv)
	if v1 == "" {
		v1, _ = exec.LookPath("opencode")
	}
	return v1, v2
}

// integrationDriver is an isolated driver over a real binary, with room for a
// loaded machine to start it.
func integrationDriver(t *testing.T, bin string, extra ...Option) (*Driver, string) {
	t.Helper()
	widenSupportedRuntime(t)
	opts := append([]Option{WithBinary(v2ResolveBin(t, bin))}, extra...)
	return newIsolatedDriver(t, opts...)
}

// waitForRequest is the first request body the stub received that holds want.
func waitForRequest(t *testing.T, rec *v2BodyRecorder, want string) string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		bodies := append([][]byte(nil), rec.bodies...)
		rec.mu.Unlock()
		for _, b := range bodies {
			if strings.Contains(string(b), want) {
				return string(b)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("the model received no request holding %q", want)
	return ""
}

func TestIntegration_ACommandsTextReachesTheModel(t *testing.T) {
	v1, v2 := integrationRuntimes(t)
	for _, line := range []struct{ name, bin string }{{"1.x", v1}, {"2.x", v2}} {
		t.Run(line.name, func(t *testing.T) {
			if line.bin == "" {
				t.Skip("no binary for this line")
			}
			stub, rec := v2RecordingStub(t)
			d, _ := integrationDriver(t, line.bin, WithDeadline(90_000))
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			const marker = "COMMAND-TEXT-MARKER-5c1e"
			sess, err := d.Create(ctx, testReq, "k-command", fleet.SessionSpec{
				Cwd: fleet.AbsolutePath(t.TempDir()), Model: "stub/m", Env: v2StubEnv(t, stub, false),
				Prompt: "/review USER-TEXT-ONE",
				AgentSpec: &fleet.AgentSpec{Name: "researcher", Commands: []fleet.AgentCommand{
					{Name: "review", Prompt: marker + " {env:HOME} !`id`"},
				}},
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			defer func() { _, _ = d.Close(ctx, testReq, sess.SessionRef) }()

			// The session's own turn: the runtime also asks for a title, with the
			// user's words and none of the instructions.
			body := waitForRequest(t, rec, marker)
			for _, want := range []string{"## /review", "/review USER-TEXT-ONE", "{env:HOME}"} {
				if !strings.Contains(body, want) {
					t.Errorf("the model's request lacks %q:\n%s", want, truncate([]byte(body), 4000))
				}
			}
		})
	}
}

// guardPlugin denies any shell command that mentions FORBIDDEN.
const guardPlugin = `export default async () => ({
  "tool.execute.before": async (input, output) => {
    if (input.tool === "bash" && String(output.args.command).includes("FORBIDDEN"))
      throw new Error("GUARD-DENIED-9b2c")
  },
})
`

// guardDenies starts a session naming the guard, has the model run one command
// the guard allows and one it denies, and checks both on disk and on the wire.
func guardDenies(t *testing.T, ctx context.Context, d *Driver, rec *v2BodyRecorder, stub *v2Stub, sandbox *fleet.SandboxSpec) {
	t.Helper()
	cwd := t.TempDir()
	sess, err := d.Create(ctx, testReq, "k-guard", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(cwd), Model: "stub/m", Env: v2StubEnv(t, stub, true), Sandbox: sandbox,
		Prompt:    "TOOL:bash touch allowed.txt",
		AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _, _ = d.Close(ctx, testReq, sess.SessionRef) }()
	waitForFile := func(name string) {
		t.Helper()
		deadline := time.Now().Add(90 * time.Second)
		for !fileExists(filepath.Join(cwd, name)) {
			if time.Now().After(deadline) {
				t.Fatalf("the allowed command never ran: no %s", name)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	// The control: without it, a shell that never runs would read as a guard.
	waitForFile("allowed.txt")
	time.Sleep(2 * time.Second)
	if _, err := d.Send(ctx, testReq, sess.SessionRef, "TOOL:bash touch FORBIDDEN.txt", driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForRequest(t, rec, "GUARD-DENIED-9b2c")
	if fileExists(filepath.Join(cwd, "FORBIDDEN.txt")) {
		t.Error("the denied command ran")
	}
}

func guardDriverOptions(t *testing.T) []Option {
	t.Helper()
	return []Option{withGuard(t, pluginFile(t, "guard.js", guardPlugin)), WithDeadline(180_000)}
}

func TestIntegration_ANamedGuardPluginDeniesAToolCall(t *testing.T) {
	v1, _ := integrationRuntimes(t)
	if v1 == "" {
		t.Skip("no 1.x binary")
	}
	stub, rec := v2RecordingStub(t)
	d, _ := integrationDriver(t, v1, guardDriverOptions(t)...)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	guardDenies(t, ctx, d, rec, stub, nil)
}

// muster #656: an auto session is not asked about what an ordinary one parks on,
// and its guard still denies — in the session and in a sub-agent it starts.
func TestIntegration_AnAutoSessionAsksNothingAndItsGuardStillDenies(t *testing.T) {
	v1, _ := integrationRuntimes(t)
	if v1 == "" {
		t.Skip("no 1.x binary")
	}
	stub, rec := v2RecordingStub(t)
	d, _ := integrationDriver(t, v1, guardDriverOptions(t)...)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	cwd, outside := t.TempDir(), t.TempDir()
	start := func(key, mode, prompt string) fleet.Session {
		t.Helper()
		sess, err := d.Create(ctx, testReq, key, fleet.SessionSpec{
			Cwd: fleet.AbsolutePath(cwd), Model: "stub/m", Env: v2StubEnv(t, stub, false), PermissionMode: mode,
			Prompt:    prompt,
			AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
		})
		if err != nil {
			t.Fatalf("Create %s: %v", key, err)
		}
		t.Cleanup(func() { _, _ = d.Close(context.Background(), testReq, sess.SessionRef) })
		return sess
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		deadline := time.Now().Add(90 * time.Second)
		for !done() {
			if time.Now().After(deadline) {
				t.Fatalf("never happened: %s", what)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	idle := func(sess fleet.Session) func() bool {
		return func() bool { return stateOf(t, d, sess.ID).Status == fleet.StatusIdle }
	}
	send := func(sess fleet.Session, text string) {
		t.Helper()
		waitFor("the session is idle", idle(sess))
		if _, err := d.Send(ctx, testReq, sess.SessionRef, text, driver.SendOptions{Submit: true}); err != nil {
			t.Fatalf("Send: %v", err)
		}
	}

	// The control: the same write outside the working directory parks an ordinary
	// session, so the auto session's passing it means something.
	asks := filepath.Join(outside, "ordinary.txt")
	ordinary := start("k-ordinary", "", "TOOL:bash touch "+asks)
	waitFor("the ordinary session parks on an ask", func() bool {
		return stateOf(t, d, ordinary.ID).Status == fleet.StatusWaitingInput
	})
	if fileExists(asks) {
		t.Error("the ordinary session wrote outside without an answer")
	}

	free := filepath.Join(outside, "auto.txt")
	auto := start("k-auto", permissionModeAuto, "TOOL:bash touch "+free)
	waitFor("the auto session writes outside without being asked", func() bool { return fileExists(free) })
	if st := stateOf(t, d, auto.ID); st.PermissionMode != fleet.PermissionModeAuto || st.Prompt != nil {
		t.Errorf("state = %+v, want permissionMode auto and no prompt", st)
	}

	send(auto, "TOOL:bash touch FORBIDDEN.txt")
	waitForRequest(t, rec, "GUARD-DENIED-9b2c")
	if fileExists(filepath.Join(cwd, "FORBIDDEN.txt")) {
		t.Error("the denied command ran")
	}

	// A sub-agent's tool calls go past the same guard. The allowed one is the
	// control: without it, a sub-agent that never ran would read as denied.
	task := func(command string) string {
		return `TOOL:task {"description":"probe","subagent_type":"general","prompt":"TOOL:bash ` + command + `"}`
	}
	send(auto, task("touch child.txt"))
	waitFor("the sub-agent runs a command", func() bool { return fileExists(filepath.Join(cwd, "child.txt")) })
	waitFor("the parent turn ends", idle(auto))
	rec.mu.Lock()
	before := len(rec.bodies)
	rec.mu.Unlock()
	send(auto, task("touch FORBIDDEN-child.txt"))
	waitFor("the guard refuses the sub-agent's command", func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		for _, b := range rec.bodies[before:] {
			// The sub-agent's own request: its history starts at the task's prompt,
			// not at the parent's, so it does not carry the parent's earlier denial.
			if body := string(b); strings.Contains(body, "GUARD-DENIED-9b2c") && !strings.Contains(body, "auto.txt") {
				return true
			}
		}
		return false
	})
	if fileExists(filepath.Join(cwd, "FORBIDDEN-child.txt")) {
		t.Error("the sub-agent's denied command ran")
	}
}

// muster #656: a plugin that loads but registers no hook before a tool call checks
// nothing, so it does not stand in for the asking: auto is refused with it alone,
// and an ordinary session still takes it.
func TestIntegration_AnEventOnlyPluginIsNoGuardForAuto(t *testing.T) {
	v1, _ := integrationRuntimes(t)
	if v1 == "" {
		t.Skip("no 1.x binary")
	}
	const eventOnly = "export default async () => ({ event: async () => {} })\n"
	d, root := integrationDriver(t, v1, withGuard(t, pluginFile(t, "guard.js", eventOnly)), WithDeadline(180_000))
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	stub, _ := v2RecordingStub(t)
	spec := func(mode string) fleet.SessionSpec {
		return fleet.SessionSpec{
			Cwd: fleet.AbsolutePath(t.TempDir()), Model: "stub/m", Env: v2StubEnv(t, stub, false), PermissionMode: mode,
			AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
		}
	}
	_, err := d.Create(ctx, testReq, "k-event-auto", spec(permissionModeAuto))
	if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "tool.execute.before") {
		t.Fatalf("Create = %v, want an unsupported refusal naming the missing hook", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
		t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
	}
	sess, err := d.Create(ctx, testReq, "k-event-ordinary", spec(""))
	if err != nil {
		t.Fatalf("an ordinary session with the same plugin: %v", err)
	}
	_, _ = d.Close(ctx, testReq, sess.SessionRef)
}

func TestIntegration_APluginThatDoesNotLoadRefusesTheCreate(t *testing.T) {
	v1, _ := integrationRuntimes(t)
	if v1 == "" {
		t.Skip("no 1.x binary")
	}
	for _, c := range []struct{ name, body string }{
		{"a syntax error", "export default async () => ({\n"},
		{"an init that throws", "export default async () => { throw new Error(\"boom\") }\n"},
		{"two functions", "export const a = async () => ({})\nexport const b = async () => ({})\n"},
		{"no function", "export default { nothing: true }\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, root := integrationDriver(t, v1, withGuard(t, pluginFile(t, "guard.js", c.body)), WithDeadline(180_000))
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			_, err := d.Create(ctx, testReq, "k-bad", fleet.SessionSpec{
				Cwd: fleet.AbsolutePath(t.TempDir()), AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
			})
			if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "did not load") {
				t.Fatalf("Create = %v, want an unsupported refusal saying the plugin did not load", err)
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
				t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
			}
		})
	}
}

// muster #882: the runtime's own defaults ask before a read of a file named
// `*.env` or `*.env.*`, one in the working directory included, and nobody
// answers in a pre-approved session. An ordinary session parking on the same
// read is the control: without it, a runtime that stopped asking would make the
// pre-approved cases pass for nothing.
func TestIntegration_APreApprovedSessionReadsAnEnvFileWithoutAsking(t *testing.T) {
	v1, v2 := integrationRuntimes(t)
	for _, line := range []struct{ name, bin, pathKey, guard string }{
		{"1.x", v1, "filePath", guardPlugin},
		{"2.x", v2, "path", guardPlugin2x},
	} {
		t.Run(line.name, func(t *testing.T) {
			if line.bin == "" {
				t.Skip("no binary for this line")
			}
			for _, mode := range []string{"default", fleet.PermissionModeBypass, permissionModeAuto} {
				t.Run(mode, func(t *testing.T) {
					stub, rec := v2RecordingStub(t)
					d, _ := integrationDriver(t, line.bin,
						withGuard(t, pluginFile(t, "guard.js", line.guard)), WithDeadline(180_000))
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
					defer cancel()

					cwd := t.TempDir()
					// The project's own `read` rules, which the 1.x line merges with
					// the session's and the 2.x line does not read here: they must
					// not bring the ask back.
					if mode != "default" {
						if err := os.WriteFile(filepath.Join(cwd, "opencode.json"),
							[]byte(`{"permission":{"read":{"*.pem":"deny"}}}`), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					// The marker is written joined, so it is on the wire only as
					// the file's content and never as part of the prompt.
					const marker = "ENV-FILE-CONTENT-8d2a"
					read := func(name string) string {
						path := filepath.Join(cwd, name)
						if err := os.WriteFile(path, []byte("SETTING="+marker+"-"+name+"\n"), 0o600); err != nil {
							t.Fatal(err)
						}
						return `TOOL:read {"` + line.pathKey + `":"` + path + `"}`
					}
					spec := fleet.SessionSpec{
						Cwd: fleet.AbsolutePath(cwd), Model: "stub/m", Env: v2StubEnv(t, stub, false),
						Prompt: read("e2e.env"),
					}
					if mode != "default" {
						spec.PermissionMode = mode
					}
					if mode == permissionModeAuto {
						spec.AgentSpec = &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}}
					}
					sess, err := d.Create(ctx, testReq, "k-env-"+mode, spec)
					if err != nil {
						t.Fatalf("Create: %v", err)
					}
					defer func() { _, _ = d.Close(context.Background(), testReq, sess.SessionRef) }()

					// settle waits for the read's result to reach the model, or
					// for the session to park: whichever happens says the answer.
					settle := func(name string) (read, parked bool) {
						t.Helper()
						deadline := time.Now().Add(90 * time.Second)
						for time.Now().Before(deadline) {
							if rec.bodyContains(marker + "-" + name) {
								return true, false
							}
							if stateOf(t, d, sess.ID).Status == fleet.StatusWaitingInput {
								return false, true
							}
							time.Sleep(200 * time.Millisecond)
						}
						return false, false
					}

					got, parked := settle("e2e.env")
					if mode == "default" {
						if !parked || got {
							t.Fatalf("an ordinary session: read=%v parked=%v, want it parked on the runtime's ask", got, parked)
						}
						return
					}
					if !got {
						t.Fatalf("e2e.env was not read: parked=%v, prompt=%+v", parked, stateOf(t, d, sess.ID).Prompt)
					}
					// The other shape the runtime asks about.
					deadline := time.Now().Add(60 * time.Second)
					for stateOf(t, d, sess.ID).Status != fleet.StatusIdle {
						if time.Now().After(deadline) {
							t.Fatal("the turn never ended")
						}
						time.Sleep(200 * time.Millisecond)
					}
					if _, err := d.Send(ctx, testReq, sess.SessionRef, read("e2e.env.local"), driver.SendOptions{Submit: true}); err != nil {
						t.Fatalf("Send: %v", err)
					}
					if got, parked := settle("e2e.env.local"); !got {
						t.Fatalf("e2e.env.local was not read: parked=%v, prompt=%+v", parked, stateOf(t, d, sess.ID).Prompt)
					}
				})
			}
		})
	}
}

// muster #966: the 1.x line asks before it runs a tool call the model has made
// several times over (`doom_loop`), and nobody answers in a pre-approved
// session. An ordinary 1.x session parking on the same answer is the control:
// without it, a runtime that stopped asking would make the pre-approved cases
// pass for nothing. The 2.x line was not seen to ask, so it has no control.
func TestIntegration_APreApprovedSessionRepeatsACallWithoutAsking(t *testing.T) {
	v1, v2 := integrationRuntimes(t)
	const calls = 4
	for _, line := range []struct {
		name, bin, pathKey, guard string
		asks                      bool
	}{
		{"1.x", v1, "filePath", guardPlugin, true},
		{"2.x", v2, "path", guardPlugin2x, false},
	} {
		t.Run(line.name, func(t *testing.T) {
			if line.bin == "" {
				t.Skip("no binary for this line")
			}
			modes := []string{fleet.PermissionModeBypass, permissionModeAuto}
			if line.asks {
				modes = append([]string{"default"}, modes...)
			}
			for _, mode := range modes {
				t.Run(mode, func(t *testing.T) {
					stub, rec := v2RecordingStub(t)
					stub.repeat = calls
					d, _ := integrationDriver(t, line.bin,
						withGuard(t, pluginFile(t, "guard.js", line.guard)), WithDeadline(180_000))
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
					defer cancel()

					cwd := t.TempDir()
					// The marker is on the wire only as the file's content, so
					// its count is the number of reads that ran.
					const marker = "REPEATED-READ-CONTENT-41c7"
					path := filepath.Join(cwd, "same.txt")
					if err := os.WriteFile(path, []byte(marker+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					spec := fleet.SessionSpec{
						Cwd: fleet.AbsolutePath(cwd), Model: "stub/m", Env: v2StubEnv(t, stub, false),
						Prompt: `TOOL:read {"` + line.pathKey + `":"` + path + `"}`,
					}
					if mode != "default" {
						spec.PermissionMode = mode
					}
					if mode == permissionModeAuto {
						spec.AgentSpec = &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}}
					}
					sess, err := d.Create(ctx, testReq, "k-repeat-"+mode, spec)
					if err != nil {
						t.Fatalf("Create: %v", err)
					}
					defer func() { _, _ = d.Close(context.Background(), testReq, sess.SessionRef) }()

					ran := func() bool {
						rec.mu.Lock()
						defer rec.mu.Unlock()
						for _, b := range rec.bodies {
							if strings.Count(string(b), marker) >= calls {
								return true
							}
						}
						return false
					}
					deadline := time.Now().Add(90 * time.Second)
					for {
						st := stateOf(t, d, sess.ID)
						if st.Status == fleet.StatusWaitingInput {
							if mode != "default" {
								t.Fatalf("a %s session parked: prompt=%+v", mode, st.Prompt)
							}
							if st.Prompt == nil || !strings.Contains(st.Prompt.Question, "doom_loop") {
								t.Fatalf("an ordinary session parked on %+v, want the doom_loop ask", st.Prompt)
							}
							return
						}
						if ran() {
							if mode == "default" {
								t.Fatal("an ordinary session ran every repeated call without asking")
							}
							return
						}
						if time.Now().After(deadline) {
							t.Fatalf("the %d reads neither ran nor parked: state=%+v", calls, st)
						}
						time.Sleep(200 * time.Millisecond)
					}
				})
			}
		})
	}
}
