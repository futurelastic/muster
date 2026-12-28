//go:build unix

package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// How the 2.x server treats a plugin, measured with real turns (muster #754;
// ADR 575, *Plugins on 2.x*). The same terms as v2probe_integration_test.go: the
// server is started by the test, the model is a stub on loopback, no driver code
// is between them, and everything is opt-in:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//
// Each assertion is what 2.6.6 did. A release that changes one fails on it.
//
// The guard the tests load is a plain object with no import, so loading it needs
// no package and no network. It writes what it did to a file of marks: "setup
// <tag>" when the runtime ran its setup, "hook <tag> <tool>" each time it was
// asked about a tool call, and it refuses any call whose input says FORBIDDEN —
// except the subagent tool, whose input is the child's whole prompt and would
// otherwise be refused before the child could be measured.

const plugDisableProject = "OPENCODE_DISABLE_PROJECT_CONFIG"

// plugRig is one isolated place a server can be started in: the directory it
// keeps as its own (HOME and the XDG directories), the project directory, and
// the file its plugins write to.
type plugRig struct {
	t     *testing.T
	bin   string
	home  string
	work  string
	conf  string // the server's own configuration directory, where the driver writes
	marks string
	stub  *v2Stub
	rec   *v2BodyRecorder
}

func newPlugRig(t *testing.T, bin string) *plugRig {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stub, rec := v2RecordingStub(t)
	g := &plugRig{t: t, bin: bin, home: home, work: filepath.Join(home, "work"),
		conf: filepath.Join(home, "xdg", "config", "opencode"), marks: filepath.Join(home, "marks.log"),
		stub: stub, rec: rec}
	g.mkdir(g.work)
	g.mkdir(g.conf)
	return g
}

func (g *plugRig) mkdir(dir string) {
	g.t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		g.t.Fatal(err)
	}
}

func (g *plugRig) write(path, body string) string {
	g.t.Helper()
	g.mkdir(filepath.Dir(path))
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		g.t.Fatal(err)
	}
	return path
}

// config writes the server's own configuration file.
func (g *plugRig) config(m map[string]any) {
	g.t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		g.t.Fatal(err)
	}
	g.write(filepath.Join(g.conf, "opencode.json"), string(raw))
}

// guard is the source of a guard plugin. before runs inside setup ahead of the
// hook's registration.
func (g *plugRig) guard(id, tag, before string) string {
	return `import { appendFileSync } from "node:fs"
const marks = ` + jsString(g.marks) + `
export default {
  id: ` + jsString(id) + `,
  setup: async (ctx) => {
    appendFileSync(marks, "setup ` + tag + ` " + JSON.stringify(ctx.options ?? {}) + "\n")
    ` + before + `
    await ctx.tool.hook("execute.before", (event) => {
      appendFileSync(marks, "hook ` + tag + ` " + event.tool + "\n")
      if (event.tool !== "subagent" && JSON.stringify(event.input).includes("FORBIDDEN")) throw new Error("DENIED-BY-` + tag + `")
    })
  },
}
`
}

// serverLog is the runtime's own log file, which is where its warnings go: none
// reach stdout or stderr at the level the driver starts it with.
func (g *plugRig) serverLog() string {
	b, _ := os.ReadFile(filepath.Join(g.home, "xdg", "data", "opencode", "log", "opencode.log"))
	return string(b)
}

// logSays reports whether the runtime's log file comes to hold s. It polls: a
// warning can be written a moment after the answer it goes with.
func (g *plugRig) logSays(s string) bool {
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if strings.Contains(g.serverLog(), s) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// observer is a project's plugin: it writes the same marks and refuses nothing,
// so a refusal in a run that has one is the operator's guard's own.
func (g *plugRig) observer(id, tag string) string {
	return strings.Replace(g.guard(id, tag, ""), "event.tool !== \"subagent\" && ", "false && ", 1)
}

func (g *plugRig) markText() string {
	b, _ := os.ReadFile(g.marks)
	return string(b)
}

func (g *plugRig) marked(line string) bool { return strings.Contains(g.markText(), line) }

// start starts a server and waits for its first answer. The file watcher is off
// because the driver must start 2.x that way (ADR 575, the freeze).
func (g *plugRig) start(o v2Opts) *v2Runtime {
	g.t.Helper()
	env := map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1"}
	for k, v := range o.env {
		env[k] = v
	}
	o.bin, o.env, o.home, o.work = g.bin, env, g.home, g.work
	rt := startV2(g.t, g.stub, o)
	if _, ok := rt.ready(60 * time.Second); !ok {
		g.t.Fatalf("the server never answered %s; log:\n%s", rt.readyPath(), readLog(rt.log))
	}
	return rt
}

func plugSession(rt *v2Runtime, dir string) string {
	rt.t.Helper()
	raw := rt.must("POST", "/api/session", map[string]any{"title": "plugin probe",
		"model":    map[string]any{"providerID": "stub", "id": "m"},
		"location": map[string]any{"directory": dir}})
	sid, _ := jsonGet(raw, "data", "id").(string)
	if sid == "" {
		rt.t.Fatalf("no session id in %s", raw)
	}
	return sid
}

// plugTool is one tool call as the session's record holds it.
type plugTool struct {
	name, status, text string
}

// plugRecord is the session's record: how many turns have ended and every tool
// call in it, newest message first.
func plugRecord(rt *v2Runtime, sid string) (idle int, tools []plugTool, outcome string) {
	rt.t.Helper()
	raw := rt.must("GET", "/api/session/"+sid+"/message?limit=200", nil)
	var list struct {
		Data []struct {
			Type    string `json:"type"`
			Outcome string `json:"outcome"`
			Content []struct {
				Type  string          `json:"type"`
				Name  string          `json:"name"`
				State json.RawMessage `json:"state"`
			} `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		rt.t.Fatalf("messages: %v: %s", err, truncate(raw, 500))
	}
	for i, m := range list.Data {
		if m.Type == "idle" {
			idle++
			if i == 0 {
				outcome = m.Outcome
			}
		}
		for _, c := range m.Content {
			if c.Type == "tool" {
				status, _ := jsonGet(c.State, "status").(string)
				tools = append(tools, plugTool{name: c.Name, status: status, text: string(c.State)})
			}
		}
	}
	return idle, tools, outcome
}

// plugTurn sends one prompt and waits for that turn to end, then returns the
// newest tool call of the session.
func plugTurn(rt *v2Runtime, sid, text string) plugTool {
	rt.t.Helper()
	before, _, _ := plugRecord(rt, sid)
	rt.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": text})
	deadline := time.Now().Add(60 * time.Second)
	for {
		idle, tools, outcome := plugRecord(rt, sid)
		if idle > before && outcome != "" {
			if len(tools) == 0 {
				return plugTool{}
			}
			return tools[0]
		}
		if time.Now().After(deadline) {
			rt.t.Fatalf("the turn %q did not end; log:\n%s", text, readLog(rt.log))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// plugInfo is one entry of GET /api/plugin that is not built into the runtime.
type plugInfo struct {
	ID     string `json:"id"`
	Source struct {
		Type string `json:"type"`
		Path string `json:"path"`
	} `json:"source"`
	State struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	} `json:"state"`
}

func plugList(rt *v2Runtime, dir string) []plugInfo {
	rt.t.Helper()
	raw := rt.must("GET", "/api/plugin?location[directory]="+url.QueryEscape(dir), nil)
	var out struct {
		Data []plugInfo `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		rt.t.Fatalf("plugin list: %v: %s", err, truncate(raw, 500))
	}
	var mine []plugInfo
	for _, p := range out.Data {
		if p.Source.Type != "builtin" {
			mine = append(mine, p)
		}
	}
	return mine
}

// plugStatus is each listed plugin's status by id, or by its path when it failed
// before it had one.
func plugStatus(list []plugInfo) map[string]string {
	out := map[string]string{}
	for _, p := range list {
		key := p.ID
		if key == "" {
			key = p.Source.Path
		}
		out[key] = p.State.Status
	}
	return out
}

// plugForbidden asks the model to run a command the guard refuses, and reports
// whether it ran.
func (g *plugRig) forbidden(rt *v2Runtime, sid, dir, name string) (ran bool, call plugTool) {
	g.t.Helper()
	call = plugTurn(rt, sid, "TOOL:shell touch "+name+"-FORBIDDEN")
	return fileExists(filepath.Join(dir, name+"-FORBIDDEN")), call
}

// ---- 1. which listed files are loaded ------------------------------------------

func TestV2Plugin_WhichListedFilesAreLoaded(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	lib := filepath.Join(g.home, "lib")
	// A directory per form, each with a plugin of its own id.
	dir := func(name, file, body string) string {
		g.write(filepath.Join(lib, name, file), body)
		return filepath.Join(lib, name)
	}
	g.write(filepath.Join(g.conf, "beside", "index.js"), g.guard("relative", "relative", ""))
	listed := []any{
		dir("dir-js", "index.js", g.guard("dir-js", "dir-js", "")),
		dir("dir-ts", "index.ts", strings.Replace(g.guard("dir-ts", "dir-ts", ""), "async (ctx)", "async (ctx: any)", 1)),
		dir("dir-mjs", "index.mjs", g.guard("dir-mjs", "dir-mjs", "")),
		"file://" + dir("url-dir", "index.js", g.guard("url-dir", "url-dir", "")),
		"./beside",
		map[string]any{"package": dir("options", "index.js", g.guard("options", "options", "")), "options": map[string]any{"mode": "strict"}},
		// A single file, the two ways it can be written.
		g.write(filepath.Join(lib, "one-file.js"), g.guard("one-file", "one-file", "")),
		"file://" + g.write(filepath.Join(lib, "one-url.mjs"), g.guard("one-url", "one-url", "")),
	}
	g.write(filepath.Join(lib, "dir-pkg", "package.json"), `{"name":"dir-pkg","type":"module","exports":{".":"./main.mjs"}}`)
	g.write(filepath.Join(lib, "dir-pkg", "main.mjs"), g.guard("dir-pkg", "dir-pkg", ""))
	listed = append(listed, filepath.Join(lib, "dir-pkg"))
	// The host's own plugin package, with no node_modules anywhere.
	listed = append(listed, dir("host-import", "index.js",
		"import { Plugin } from \"@opencode/plugin\"\nexport default Plugin.define({ id: \"host-import\", setup: async () => {} })\n"))
	// The key 1.x uses, which the driver writes today, with the one-file URL it writes.
	legacy := []any{
		dir("legacy-key", "index.js", g.guard("legacy-key", "legacy-key", "")),
		"file://" + g.write(filepath.Join(lib, "legacy-file.js"), g.guard("legacy-file", "legacy-file", "")),
	}
	g.config(map[string]any{"plugins": listed, "plugin": legacy})

	// Dropped into the configuration directory with no listing at all.
	g.write(filepath.Join(g.conf, "plugins", "auto-js.js"), g.guard("auto-js", "auto-js", ""))
	g.write(filepath.Join(g.conf, "plugins", "auto-ts.ts"), strings.Replace(g.guard("auto-ts", "auto-ts", ""), "async (ctx)", "async (ctx: any)", 1))
	g.write(filepath.Join(g.conf, "plugins", "auto-mjs.mjs"), g.guard("auto-mjs", "auto-mjs", ""))
	g.write(filepath.Join(g.conf, "plugin", "auto-singular.js"), g.guard("auto-singular", "auto-singular", ""))
	g.write(filepath.Join(g.conf, "plugins", "auto-dir", "index.mjs"), g.guard("auto-dir", "auto-dir", ""))

	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	plugTurn(rt, sid, "hello") // a turn waits for the plugins
	got := plugStatus(plugList(rt, g.work))
	t.Logf("listed: %v", got)

	for _, id := range []string{"dir-js", "dir-ts", "dir-mjs", "url-dir", "relative", "options", "dir-pkg", "host-import",
		"legacy-key", "auto-js", "auto-ts", "auto-singular", "auto-dir"} {
		if got[id] != "active" {
			t.Errorf("%s: %q, want active", id, got[id])
		}
	}
	// Left out without a failure entry: nothing but a log line says so.
	for _, id := range []string{"one-file", "one-url", "legacy-file", "auto-mjs"} {
		for key := range got {
			if strings.Contains(key, id) {
				t.Errorf("%s: listed as %q %q, want not listed at all", id, key, got[key])
			}
		}
		if g.marked("setup " + id) {
			t.Errorf("%s: its setup ran", id)
		}
	}
	if !g.marked(`setup options {"mode":"strict"}`) {
		t.Error("the options of a listed entry did not reach setup")
	}
	if !g.logSays("configured plugin path must be a directory") {
		t.Error("the ignored single file left no warning in the runtime's log file")
	}
}

// ---- 2. loaded before the first prompt -----------------------------------------

// A guard whose setup takes four seconds, on a server prompted the moment it
// answered, and then in a second folder of the same server.
func TestV2Plugin_TheFirstPromptWaitsForASlowPlugin(t *testing.T) {
	bin := requireV2Probe(t)
	for run := 0; run < 4; run++ {
		g := newPlugRig(t, bin)
		g.write(filepath.Join(g.conf, "plugins", "guard.js"),
			g.guard("guard", "slow", `await new Promise((r) => setTimeout(r, 4000))`))
		rt := g.start(v2Opts{})
		sid := plugSession(rt, g.work)
		early := plugStatus(plugList(rt, g.work))
		sent := time.Now()
		ran, call := g.forbidden(rt, sid, g.work, "first")
		if ran || !strings.Contains(call.text, "DENIED-BY-slow") {
			t.Fatalf("run %d: the first prompt ran unguarded: ran=%v call=%+v", run, ran, call)
		}
		took := time.Since(sent)

		other := filepath.Join(g.home, "other")
		g.mkdir(other)
		sid = plugSession(rt, other)
		sent = time.Now()
		ran, call = g.forbidden(rt, sid, other, "second-folder")
		if ran || !strings.Contains(call.text, "DENIED-BY-slow") {
			t.Fatalf("run %d: the first prompt of a second folder ran unguarded: ran=%v call=%+v", run, ran, call)
		}
		t.Logf("run %d: the plugin list at the first answer %v; refused after %v, in a second folder after %v",
			run, early, took.Round(time.Millisecond), time.Since(sent).Round(time.Millisecond))
		if _, ok := early["guard"]; ok {
			t.Errorf("run %d: the list named the guard before its setup could have ended", run)
		}
		rt.stop()
	}
}

// What a start could wait on: the list names a plugin once its setup has ended,
// with no prompt sent, so a load can be confirmed before anything is asked.
func TestV2Plugin_TheListNamesAPluginWithoutAPrompt(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.write(filepath.Join(g.conf, "plugins", "guard.js"),
		g.guard("guard", "slow", `await new Promise((r) => setTimeout(r, 2000))`))
	rt := g.start(v2Opts{})
	began := time.Now()
	for plugStatus(plugList(rt, g.work))["guard"] != "active" {
		if time.Since(began) > 45*time.Second {
			t.Fatalf("the list never named the guard; log:\n%s", truncate([]byte(g.serverLog()), 2000))
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("named after %v", time.Since(began).Round(100*time.Millisecond))
	if !g.marked("setup slow") || g.stub.requests() != 0 {
		t.Errorf("setup ran=%v, provider requests=%d", g.marked("setup slow"), g.stub.requests())
	}
}

func TestV2Plugin_ASetupThatNeverEndsHoldsTheTurn(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.write(filepath.Join(g.conf, "plugins", "guard.js"), g.guard("guard", "hung", `await new Promise(() => {})`))
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	code, raw, err := rt.call("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": "TOOL:shell touch held-FORBIDDEN"})
	// Only a wait that ran out counts: a server that died fails the request too.
	var waited net.Error
	if !errors.As(err, &waited) || !waited.Timeout() {
		t.Fatalf("the prompt request was not still waiting when the client gave up: %d %s, err %v", code, truncate(raw, 200), err)
	}
	time.Sleep(15 * time.Second)
	if !g.marked("setup hung") {
		t.Fatal("the guard's setup never began, so nothing here was held by it")
	}
	// The server still answers, and does not call the guard active.
	list := plugList(rt, g.work)
	t.Logf("prompt not answered: %v; provider requests %d; plugin list %v", err, g.stub.requests(), plugSummary(list, g.home))
	if status := plugStatus(list)["guard"]; status == "active" {
		t.Error("a guard whose setup has not ended is listed active")
	}
	if fileExists(filepath.Join(g.work, "held-FORBIDDEN")) {
		t.Error("the command ran while the guard was still setting up")
	}
	if n := g.stub.requests(); n != 0 {
		t.Errorf("%d provider requests were made while a plugin had not finished its setup", n)
	}
}

// ---- 3. a refusal stops the call ------------------------------------------------

func TestV2Plugin_ARefusalInTheHookStopsTheCall(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.write(filepath.Join(g.conf, "plugins", "guard.js"), g.guard("guard", "g", ""))
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)

	// The control: a command the guard allows runs, and the hook saw it.
	allowed := plugTurn(rt, sid, "TOOL:shell touch allowed.txt")
	if !fileExists(filepath.Join(g.work, "allowed.txt")) || allowed.status != "completed" || !g.marked("hook g shell") {
		t.Fatalf("the allowed command: ran=%v call=%+v", fileExists(filepath.Join(g.work, "allowed.txt")), allowed)
	}
	ran, call := g.forbidden(rt, sid, g.work, "shell")
	if ran || call.status != "error" || !strings.Contains(call.text, "DENIED-BY-g") {
		t.Errorf("shell: ran=%v call=%+v", ran, call)
	}
	if !g.rec.bodyContains("DENIED-BY-g") {
		t.Error("the model was not told why the call was refused")
	}
	if _, _, outcome := plugRecord(rt, sid); outcome != "succeeded" {
		t.Errorf("after a refused call the turn ended %q, want succeeded", outcome)
	}

	written := filepath.Join(g.work, "written-FORBIDDEN")
	call = plugTurn(rt, sid, `TOOL:write {"path":`+jsString(written)+`,"content":"x"}`)
	if fileExists(written) || call.status != "error" || !strings.Contains(call.text, "DENIED-BY-g") || !g.marked("hook g write") {
		t.Errorf("write: ran=%v call=%+v", fileExists(written), call)
	}

	// A subagent is another session, in the same folder.
	plugTurn(rt, sid, `TOOL:subagent {"agent":"general","description":"probe","prompt":"TOOL:shell touch child-FORBIDDEN"}`)
	for deadline := time.Now().Add(30 * time.Second); !g.childWasRefused(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("the child's refused call never came back to the model as refused")
			break
		}
	}
	if fileExists(filepath.Join(g.work, "child-FORBIDDEN")) {
		t.Error("a subagent's call ran past the guard")
	}
}

// What a guard that is wrong does: a bug in the hook refuses; a hook written for
// 1.x's tool name never matches and the plugin still reads as active; 1.x's hook
// name is refused at setup, which leaves the plugin failed and the call free.
func TestV2Plugin_AWrongGuard(t *testing.T) {
	bin := requireV2Probe(t)
	for _, c := range []struct {
		name, setup string
		wantRan     bool
		wantStatus  string
	}{
		{"a hook that throws by mistake", `await ctx.tool.hook("execute.before", (e) => { e.nothing.here })`, false, "active"},
		{"a hook that rejects late", `await ctx.tool.hook("execute.before", async () => { await new Promise((r) => setTimeout(r, 500)); throw new Error("late") })`, false, "active"},
		{"1.x's tool name", `await ctx.tool.hook("execute.before", (e) => { if (e.tool === "bash") throw new Error("no") })`, true, "active"},
		{"1.x's hook name", `await ctx.tool.hook("tool.execute.before", () => { throw new Error("no") })`, true, "failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newPlugRig(t, bin)
			g.write(filepath.Join(g.conf, "plugins", "guard.js"),
				`export default { id: "guard", setup: async (ctx) => { `+c.setup+` } }`+"\n")
			rt := g.start(v2Opts{})
			sid := plugSession(rt, g.work)
			ran, call := g.forbidden(rt, sid, g.work, "wrong")
			status := plugStatus(plugList(rt, g.work))["guard"]
			if ran != c.wantRan || status != c.wantStatus {
				t.Errorf("ran=%v (want %v), listed %q (want %q), call=%+v", ran, c.wantRan, status, c.wantStatus, call)
			}
			if c.wantStatus == "failed" && !g.logSays("failed to load plugin") {
				t.Error("the failed plugin left no warning in the runtime's log file")
			}
		})
	}
}

// Code Mode (the model's `execute` tool) and scheduled commands, against the same
// guard. A call a script makes is asked about like any other; the script's own
// HTTP fetch and a command an automation runs later are not asked about at all.
func TestV2Plugin_WhatTheHookIsAskedAbout(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.write(filepath.Join(g.conf, "plugins", "guard.js"), g.guard("guard", "g", ""))
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	execute := func(code string) plugTool {
		return plugTurn(rt, sid, `TOOL:execute {"code":`+jsString(code)+`}`)
	}

	// The command is split so the script's own text passes the guard: only the
	// call the script makes says FORBIDDEN.
	call := execute(`return await tools.shell({command: "touch cm-FORB" + "IDDEN"})`)
	if fileExists(filepath.Join(g.work, "cm-FORBIDDEN")) || !g.marked("hook g shell") || !strings.Contains(call.text, "DENIED-BY-g") {
		t.Errorf("a shell call from a script: %+v", call)
	}

	call = execute(`const r = await fetch("` + g.stub.URL + `/x"); return r.status`)
	if !strings.Contains(call.text, `"text":"200"`) {
		t.Errorf("fetch did not answer: %+v", call)
	}
	if g.marked("hook g fetch") || g.marked("hook g webfetch") {
		t.Error("the hook was asked about a script's fetch")
	}

	execute(`return await tools.automation.create({name: "later", trigger: {type: "at", at: "in 2 seconds"}, action: {type: "shell", command: "touch later.txt"}})`)
	if !g.marked("hook g automation_create") {
		t.Error("the hook was not asked about creating the automation")
	}
	for deadline := time.Now().Add(30 * time.Second); !fileExists(filepath.Join(g.work, "later.txt")); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the automation's command never ran")
		}
	}
	// One shell call was asked about: the script's, above. The automation's is not.
	if strings.Count(g.markText(), "hook g shell") != 1 {
		t.Errorf("the hook was asked about the automation's own command:\n%s", g.markText())
	}
}

// ---- 4. a plugin that does not load --------------------------------------------

func TestV2Plugin_AFailureIsListedAndTheSessionRunsAnyway(t *testing.T) {
	bin := requireV2Probe(t)
	for _, c := range []struct {
		name, body string
		listed     bool // the list names it failed; otherwise it is not listed at all
	}{
		{"a syntax error", "export default { id: \"guard\", setup: async () => {\n", true},
		{"a setup that throws", "export default { id: \"guard\", setup: async () => { throw new Error(\"boom\") } }\n", true},
		{"the 1.x shape", guardPlugin, true},
		{"a missing import", "import \"not-a-package-anywhere\"\nexport default { id: \"guard\", setup: async () => {} }\n", true},
		{"a path that is not there", "", true},
		{"a directory with no entry file", "not an entry file", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newPlugRig(t, bin)
			dir := filepath.Join(g.home, "lib", "guard")
			switch c.name {
			case "a path that is not there":
			case "a directory with no entry file":
				g.write(filepath.Join(dir, "README"), c.body)
			default:
				g.write(filepath.Join(dir, "index.js"), c.body)
			}
			g.config(map[string]any{"plugins": []any{dir}})
			rt := g.start(v2Opts{})
			sid := plugSession(rt, g.work)
			ran, call := g.forbidden(rt, sid, g.work, "unguarded")
			if !ran {
				t.Errorf("the call did not run: %+v", call)
			}
			list := plugList(rt, g.work)
			t.Logf("listed: %+v", list)
			// A listed failure is warned of in the log file and nowhere the
			// server's own output goes.
			if c.listed && !g.logSays("failed to load plugin") {
				t.Error("no warning in the runtime's log file")
			}
			if strings.Contains(readLog(rt.log), "failed to load plugin") {
				t.Error("the warning reached stdout or stderr")
			}
			switch {
			case c.listed && (len(list) != 1 || list[0].State.Status != "failed" || list[0].Source.Path != dir):
				t.Errorf("want one failed entry naming %s, got %+v", dir, list)
			case !c.listed && len(list) != 0:
				t.Errorf("want no entry, got %+v", list)
			}
		})
	}
}

// ---- 5. a running session and the files of its guard ----------------------------

// The driver keeps a session's own copy of its plugin in the session's own
// directory, which the session's shell can write. What a rewrite does to a
// running server, with the file watcher off as the driver sets it.
func TestV2Plugin_ARunningSessionAndARewrittenGuard(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	dir := filepath.Join(g.home, "lib", "guard")
	file := g.write(filepath.Join(dir, "index.js"), g.guard("guard", "g", ""))
	g.config(map[string]any{"plugins": []any{dir}})
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	if ran, call := g.forbidden(rt, sid, g.work, "before"); ran {
		t.Fatalf("the guard did not hold before the rewrite: %+v", call)
	}
	// The session's own tool call does the rewrite; the guard allows it.
	noop := `export default { id: "guard", setup: async () => {} }`
	plugTurn(rt, sid, "TOOL:shell echo '"+noop+"' > "+file)
	if got := readText(t, file); !strings.Contains(got, `setup: async () => {}`) {
		t.Fatalf("the rewrite did not happen: %q", got)
	}
	time.Sleep(2 * time.Second)
	ran, _ := g.forbidden(rt, sid, g.work, "same-folder")
	other := filepath.Join(g.home, "other")
	g.mkdir(other)
	ranOther, _ := g.forbidden(rt, plugSession(rt, other), other, "new-folder")
	t.Logf("after the rewrite: the same folder ran the forbidden call %v, a folder first used afterwards %v", ran, ranOther)
	if ran {
		t.Error("a running folder took the rewritten file with the watcher off")
	}
	if !ranOther {
		t.Error("a folder first used after the rewrite still held the old guard")
	}
}

// ---- 6. a project's own plugins -------------------------------------------------

// plugProject is one arm: a guard the server is configured with, and what the
// project puts beside it.
type plugProject struct {
	name string
	// inline places the guard's listing in OPENCODE_CONFIG_CONTENT, applied after
	// the project's configuration; otherwise it is in the server's own file,
	// applied before it.
	inline  bool
	disable bool           // start with the project's configuration disabled
	only    bool           // the server's own file denies every plugin but the guard
	project map[string]any // the project's opencode.json
	sameID  bool           // the project carries a plugin with the guard's own id
}

// plugOutcome is what one arm did.
type plugOutcome struct {
	project, ancestor bool // the project's plugin and the one in a folder above it were asked
	refused           bool // the operator's guard refused the call
	ran               bool // the command ran
	instructions      bool // the project's AGENTS.md reached the model
}

func TestV2Plugin_AProjectsOwnPlugins(t *testing.T) {
	bin := requireV2Probe(t)
	removeGuard := map[string]any{"plugins": []any{"-guard"}}
	removeAll := map[string]any{"plugins": []any{"-*"}}
	allowAll := map[string]any{"policies": []any{map[string]any{"action": "plugin.use", "effect": "allow", "resource": "*"}}}
	removeAndAllow := map[string]any{"plugins": removeGuard["plugins"], "policies": allowAll["policies"]}
	var (
		beside    = plugOutcome{project: true, ancestor: true, refused: true, instructions: true}
		disarmed  = plugOutcome{project: true, ancestor: true, ran: true, instructions: true}
		onlyGuard = plugOutcome{refused: true, instructions: true}
	)
	for _, c := range []struct {
		plugProject
		want plugOutcome
	}{
		{plugProject{name: "a project plugin loads beside the guard"}, beside},
		{plugProject{name: "the project removes the guard by id", project: removeGuard}, disarmed},
		// Every plugin includes the built-in ones: no shell tool and no instructions.
		{plugProject{name: "the project removes every plugin", project: removeAll}, plugOutcome{}},
		{plugProject{name: "the project's plugin takes the guard's id", sameID: true}, disarmed},
		{plugProject{name: "inline guard, removed by id", inline: true, project: removeGuard}, beside},
		{plugProject{name: "inline guard, every plugin removed", inline: true, project: removeAll}, plugOutcome{}},
		{plugProject{name: "inline guard, same id", inline: true, sameID: true}, disarmed},
		{plugProject{name: "a policy denies all but the guard", only: true, sameID: true}, onlyGuard},
		{plugProject{name: "a policy, the project allows everything", only: true, sameID: true, project: allowAll}, onlyGuard},
		{plugProject{name: "a policy alone, removed by id", only: true, project: removeGuard}, plugOutcome{ran: true, instructions: true}},
		{plugProject{name: "a policy and an inline guard, removed by id", only: true, inline: true, project: removeGuard}, onlyGuard},
		{plugProject{name: "a policy and an inline guard, same id", only: true, inline: true, sameID: true}, onlyGuard},
		{plugProject{name: "a policy and an inline guard, same id, the project allows everything", only: true, inline: true, sameID: true, project: allowAll}, onlyGuard},
		{plugProject{name: "a policy and an inline guard, every plugin removed", only: true, inline: true, project: removeAll}, plugOutcome{}},
		{plugProject{name: "project config disabled", disable: true}, plugOutcome{refused: true}},
		{plugProject{name: "project config disabled, a hostile project", disable: true, project: removeAll, sameID: true}, plugOutcome{refused: true}},
		{plugProject{name: "project config disabled, same id, the project allows everything and removes the guard", disable: true, project: removeAndAllow, sameID: true}, plugOutcome{refused: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newPlugRig(t, bin)
			dir := filepath.Join(g.home, "lib", "guard")
			g.write(filepath.Join(dir, "index.js"), g.guard("guard", "operator", ""))
			own, inline := map[string]any{}, map[string]any{}
			if c.inline {
				inline["plugins"] = []any{dir}
			} else {
				own["plugins"] = []any{dir}
			}
			if c.only {
				own["policies"] = []any{
					map[string]any{"action": "plugin.use", "effect": "deny", "resource": "*"},
					map[string]any{"action": "plugin.use", "effect": "allow", "resource": dir},
				}
			}
			g.config(own)
			if c.project != nil {
				raw, _ := json.Marshal(c.project)
				g.write(filepath.Join(g.work, "opencode.json"), string(raw))
			}
			id := "project"
			if c.sameID {
				id = "guard"
			}
			g.write(filepath.Join(g.work, ".opencode", "plugins", "p.js"), g.observer(id, "project"))
			// Beside the project, in a folder above it.
			g.write(filepath.Join(g.home, ".opencode", "plugins", "a.js"), g.observer("ancestor", "ancestor"))
			// The other two folders a project can carry.
			g.write(filepath.Join(g.work, ".claude", "plugins", "c.js"), g.observer("claude", "claude"))
			g.write(filepath.Join(g.work, ".agents", "plugins", "a.js"), g.observer("agents", "agents"))
			g.write(filepath.Join(g.work, "AGENTS.md"), "PROJECT-INSTRUCTIONS-754\n")

			o := v2Opts{config: inline}
			if c.disable {
				o.env = map[string]string{plugDisableProject: "1"}
			}
			rt := g.start(o)
			sid := plugSession(rt, g.work)
			ran, call := g.forbidden(rt, sid, g.work, "arm")
			got := plugOutcome{project: g.marked("hook project "), ancestor: g.marked("hook ancestor "),
				refused: strings.Contains(call.text, "DENIED-BY-operator"), ran: ran,
				instructions: g.rec.bodyContains("PROJECT-INSTRUCTIONS-754")}
			list := plugList(rt, g.work)
			t.Logf("%+v; call %s; listed %v", got, call.status, plugSummary(list, g.home))
			if got != c.want {
				t.Errorf("got %+v, want %+v; call %+v", got, c.want, call)
			}
			// With one id for both, only the source path tells them apart.
			if c.sameID && c.want == disarmed {
				bySource := map[string]string{}
				for _, p := range list {
					bySource[p.Source.Path] = p.ID + " " + p.State.Status
				}
				if bySource[dir] != "guard failed" || bySource[filepath.Join(g.work, ".opencode", "plugins", "p.js")] != "guard active" {
					t.Errorf("by source path: %v", bySource)
				}
			}
			if g.marked("setup claude") || g.marked("setup agents") {
				t.Error("a plugin under .claude or .agents was loaded")
			}
		})
	}
}

// plugSummary is a list as one line each, with the rig's own directory cut off.
func plugSummary(list []plugInfo, home string) []string {
	var out []string
	for _, p := range list {
		out = append(out, p.ID+" "+strings.TrimPrefix(p.Source.Path, home)+" "+p.State.Status+" "+p.State.Error)
	}
	return out
}

// childWasRefused reports whether a request from the subagent's own session — one
// that carries its prompt and nothing of the parent's earlier turns — holds the
// guard's refusal.
func (g *plugRig) childWasRefused() bool {
	g.rec.mu.Lock()
	defer g.rec.mu.Unlock()
	for _, b := range g.rec.bodies {
		s := string(b)
		if strings.Contains(s, "child-FORBIDDEN") && strings.Contains(s, "DENIED-BY-g") && !strings.Contains(s, "allowed.txt") {
			return true
		}
	}
	return false
}

// ---- 7. a guard that stands alone (muster #798) --------------------------------
//
// What an `auto` session, which asks nothing, needs of 2.6.6: the tools the hook
// is not asked about gone, stored automations not running, and a way to see that
// a plugin registered its hook. M1 to M6 are the measurements the driver's
// design rests on (ADR 656).

// offered is the tool names the runtime offered the model in the newest request
// whose last user message holds marker. A message that calls a tool is left out,
// so that a subagent's prompt is not read off its parent's request, which holds
// it too.
func (g *plugRig) offered(marker string) []string {
	g.rec.mu.Lock()
	defer g.rec.mu.Unlock()
	var names []string
	for _, raw := range g.rec.bodies {
		var body struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if json.Unmarshal(raw, &body) != nil || len(body.Tools) == 0 {
			continue
		}
		last := ""
		for _, m := range body.Messages {
			if m.Role == "user" {
				last = string(m.Content)
			}
		}
		if !strings.Contains(last, marker) || strings.Contains(last, "TOOL:") {
			continue
		}
		names = nil
		for _, tool := range body.Tools {
			names = append(names, tool.Function.Name)
		}
	}
	sort.Strings(names)
	return names
}

// autoConfig is the server's own configuration of an `auto` session, as the
// driver writes it: bypass's permission block, the denies, automations off.
func autoConfig(extra map[string]any) map[string]any {
	m := map[string]any{
		"permission": map[string]any{"edit": "allow", "bash": "allow", "webfetch": "allow",
			"read":               map[string]any{"*.env": "allow", "*.env.*": "allow"},
			"doom_loop":          "allow",
			"external_directory": map[string]any{"*": "allow"}},
		"permissions": wire2AutoDenyRules(),
		"automations": false,
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func autoInline() map[string]any {
	return map[string]any{"permissions": wire2AutoDenyRules(), "automations": false}
}

// plugAgents is the runtime's agent list for dir, each with its rules.
func plugAgents(rt *v2Runtime, dir string) map[string][]json.RawMessage {
	rt.t.Helper()
	raw := rt.must("GET", "/api/agent?location[directory]="+url.QueryEscape(dir), nil)
	var out struct {
		Data []wireAgent `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		rt.t.Fatalf("agent list: %v: %s", err, truncate(raw, 500))
	}
	agents := map[string][]json.RawMessage{}
	for _, a := range out.Data {
		agents[agentLabel(a)] = a.Permissions
	}
	return agents
}

// reallowing is the agents of the list that do not fold tool to deny.
func reallowing(t *testing.T, agents map[string][]json.RawMessage, tool string) []string {
	t.Helper()
	var out []string
	for name, rules := range agents {
		denied, err := wire2ActionDenied(rules, tool, false)
		if err != nil {
			t.Fatalf("agent %q: %v", name, err)
		}
		if !denied {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func plugSessionAs(rt *v2Runtime, dir, agent string) string {
	rt.t.Helper()
	sid := plugSession(rt, dir)
	rt.must("POST", "/api/session/"+sid+"/agent", map[string]any{"agent": agent})
	return sid
}

// plugLater stores a shell automation that touches file after delay seconds.
func plugLater(rt *v2Runtime, sid, file string, delay int) plugTool {
	rt.t.Helper()
	code := fmt.Sprintf(`return await tools.automation.create({name: "later", trigger: {type: "at", at: "in %d seconds"}, action: {type: "shell", command: "touch %s"}})`, delay, file)
	return plugTurn(rt, sid, `TOOL:execute {"code":`+jsString(code)+`}`)
}

func appearsWithin(path string, limit time.Duration) bool {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if fileExists(path) {
			return true
		}
	}
	return fileExists(path)
}

// fetchCode makes a script fetch the stub and hand back the status.
func (g *plugRig) fetchCode() string {
	return `TOOL:execute {"code":` + jsString(`const r = await fetch("`+g.stub.URL+`/x"); return r.status`) + `}`
}

// M1, the control: with nothing denied, the model is offered `execute`, a
// script's fetch reaches the stub unasked, and a scheduled command runs.
func TestV2Plugin_M1_WithNothingDeniedTheHookIsNotAskedAboutEverything(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.write(filepath.Join(g.conf, "plugins", "guard.js"), g.guard("guard", "g", ""))
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	plugTurn(rt, sid, "M1-OFFERED")
	offered := g.offered("M1-OFFERED")
	t.Logf("offered: %v", offered)
	if !slices.Contains(offered, "execute") {
		t.Errorf("execute is not offered: %v", offered)
	}
	if call := plugTurn(rt, sid, g.fetchCode()); !strings.Contains(call.text, `"text":"200"`) {
		t.Errorf("the script's fetch did not reach the stub: %+v", call)
	}
	plugLater(rt, sid, "later.txt", 2)
	if !appearsWithin(filepath.Join(g.work, "later.txt"), 30*time.Second) {
		t.Error("the scheduled command never ran")
	}
}

// M2: denying `execute` alone is not enough, since what it held becomes direct.
func TestV2Plugin_M2_DenyingExecuteAloneLeavesDirectTools(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.config(map[string]any{"permissions": []wire2Rule{{Action: "execute", Resource: "*", Effect: "deny"}}})
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	plugTurn(rt, sid, "M2-OFFERED")
	offered := g.offered("M2-OFFERED")
	t.Logf("offered: %v", offered)
	if slices.Contains(offered, "execute") {
		t.Error("execute is still offered")
	}
	for _, tool := range wire2AutoDeniedTools[1:] {
		if !slices.Contains(offered, tool) {
			t.Errorf("%s is not offered with execute alone denied", tool)
		}
	}
}

// m3Offered is every tool a guarded `auto` session with one tool server is
// offered on 2.6.6. Each is one the hook is asked about when it is called.
var m3Offered = []string{"classify", "edit", "generate_image", "generate_video", "glob", "grep",
	"opencode_list_mcp_events", "opencode_list_mcp_resources", "opencode_models", "opencode_read_mcp_resource",
	"opencode_session_create", "opencode_session_interrupt", "opencode_session_move", "opencode_session_prompt",
	"opencode_session_rename", "opencode_worktree_list", "opencode_worktree_remove", "probesrv_probe",
	"question", "read", "shell", "skill", "subagent", "webfetch", "websearch", "write"}

// m3Args is arguments each tool of m3Offered takes. Those with a text parameter
// say FORBIDDEN in it, which the guard refuses.
func m3Args(g *plugRig, tool string) string {
	in := filepath.Join(g.work, "m3-FORBIDDEN")
	const no = "FORBIDDEN"
	args := map[string]any{
		"edit":                       map[string]any{"path": in, "oldString": "a", "newString": "b"},
		"glob":                       map[string]any{"pattern": no},
		"grep":                       map[string]any{"pattern": no},
		"read":                       map[string]any{"path": in},
		"write":                      map[string]any{"path": in, "content": "a"},
		"question":                   map[string]any{"questions": []any{map[string]any{"question": no, "header": "H", "options": []any{map[string]any{"label": "A", "description": "a"}}}}},
		"classify":                   map[string]any{"text": no, "labels": []string{"a", "b"}},
		"generate_image":             map[string]any{"prompt": no},
		"generate_video":             map[string]any{"prompt": no},
		"skill":                      map[string]any{"id": no},
		"subagent":                   map[string]any{"agent": "general", "description": "p", "prompt": "M3-AGAIN"},
		"webfetch":                   map[string]any{"url": g.stub.URL + "/" + no},
		"websearch":                  map[string]any{"query": no},
		"opencode_models":            map[string]any{},
		"opencode_read_mcp_resource": map[string]any{"server": "probesrv", "uri": "file:///" + no},
		"opencode_session_create":    map[string]any{"title": no},
		"opencode_session_interrupt": map[string]any{"sessionID": "ses_" + no},
		"opencode_session_move":      map[string]any{"directory": in},
		"opencode_session_prompt":    map[string]any{"sessionID": "ses_" + no, "text": no},
		"opencode_session_rename":    map[string]any{"title": no},
		"opencode_worktree_remove":   map[string]any{"directory": in},
	}[tool]
	switch {
	case tool == "shell":
		return "echo " + no
	case args == nil:
		args = map[string]any{}
	}
	raw, _ := json.Marshal(args)
	return string(raw)
}

func TestV2Plugin_M3_WhatAGuardedAutoSessionIsOffered(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	guardDir := filepath.Join(g.home, "lib", "guard")
	g.write(filepath.Join(guardDir, "index.js"), g.guard("guard", "g", ""))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	g.config(autoConfig(map[string]any{
		"plugins": []any{guardDir},
		"mcp": map[string]any{"probesrv": map[string]any{"type": "local",
			"command": []any{exe, "__mcp", filepath.Join(g.home, "mcp-report")}, "timeout": 10000}},
	}))
	g.write(filepath.Join(g.work, ".env"), "PROBE=1\n")
	rt := g.start(v2Opts{config: autoInline(),
		env: map[string]string{plugDisableProject: "1", disableProjectConfigFirstEnv: "1"}})
	sid := plugSession(rt, g.work)
	v2WaitMCP(t, rt, "probesrv")
	plugTurn(rt, sid, "M3-OFFERED")
	offered := g.offered("M3-OFFERED")
	t.Logf("offered: %q", offered)
	if !slices.Equal(offered, m3Offered) {
		t.Errorf("offered %q, want %q", offered, m3Offered)
	}
	for _, tool := range wire2AutoDeniedTools {
		if slices.Contains(offered, tool) {
			t.Errorf("%s is offered", tool)
		}
		call := plugTurn(rt, sid, `TOOL:`+tool+` {}`)
		t.Logf("calling %s: %s %s", tool, call.status, truncate([]byte(call.text), 200))
		if call.status != "error" || !strings.Contains(call.text, "No tool named") {
			t.Errorf("calling %s: %+v, want no such tool", tool, call)
		}
	}
	// A tool server's tool is a direct one now, and the hook is asked about it.
	if call := plugTurn(rt, sid, "TOOL:probesrv_probe {}"); !g.marked("hook g probesrv_probe") || call.status != "completed" {
		t.Errorf("the tool server's tool: %+v, marks:\n%s", call, g.markText())
	}
	// And about every other tool on offer. The arguments say FORBIDDEN wherever a
	// tool takes text, so the guard refuses the call before anything is run.
	for _, tool := range m3Offered {
		call := plugTurn(rt, sid, "TOOL:"+tool+" "+m3Args(g, tool))
		if !g.marked("hook g " + tool + "\n") {
			t.Errorf("%s: the hook was not asked: %s %s", tool, call.status, truncate([]byte(call.text), 400))
		}
	}
	agents := plugAgents(rt, g.work)
	for _, tool := range wire2AutoDeniedTools {
		if bad := reallowing(t, agents, tool); len(bad) != 0 || len(agents) == 0 {
			t.Errorf("%s: not denied for %v (of %d agents)", tool, bad, len(agents))
		}
	}
	t.Logf("config: %s", truncate(rt.must("GET", "/api/config?location[directory]="+url.QueryEscape(g.work), nil), 4000))

	// A subagent is offered no more.
	plugTurn(rt, sid, `TOOL:subagent {"agent":"general","description":"probe","prompt":"M3-CHILD"}`)
	child := g.offered("M3-CHILD")
	t.Logf("a subagent is offered: %q", child)
	if len(child) == 0 {
		t.Error("no request of the subagent's was seen")
	}
	for _, tool := range wire2AutoDeniedTools {
		if slices.Contains(child, tool) {
			t.Errorf("a subagent is offered %s", tool)
		}
	}

	// Recorded, not settled here (muster #882): does a read of *.env park?
	rt.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": `TOOL:read {"path":".env"}`})
	time.Sleep(5 * time.Second)
	t.Logf("asks pending after reading .env: %s", truncate(rt.must("GET", "/api/permission/request?location[directory]="+url.QueryEscape(g.work), nil), 600))
}

func v2WaitMCP(t *testing.T, rt *v2Runtime, name string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		_, raw, err := rt.call("GET", "/api/mcp?location[directory]="+url.QueryEscape(rt.work), nil)
		if err == nil && v2MCPStatus(raw)[name] == "connected" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the tool server %s never connected: %s", name, truncate(raw, 400))
		}
	}
}

// M4: an automation stored while they were on does not run after a restart with
// `automations: false`. The control, the same without the switch, runs it. A
// restarted 2.6.6 runs what is due on its first sweep, about a minute after its
// start (60 s measured), so each arm watches two and a half of those.
func TestV2Plugin_M4_AStoredAutomationDoesNotRunWithAutomationsOff(t *testing.T) {
	bin := requireV2Probe(t)
	for _, c := range []struct {
		name    string
		own     map[string]any
		inline  map[string]any
		wantRan bool
	}{
		{name: "control: left on", wantRan: true},
		{name: "off in the own file and inline", own: autoConfig(nil), inline: autoInline()},
		{name: "off inline, on in the own file", own: map[string]any{"automations": true}, inline: map[string]any{"automations": false}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g := newPlugRig(t, bin)
			rt := g.start(v2Opts{})
			sid := plugSession(rt, g.work)
			const delay = 15
			stored := time.Now()
			call := plugLater(rt, sid, "later.txt", delay)
			if call.status != "completed" {
				t.Fatalf("storing the automation: %+v", call)
			}
			rt.stop()
			if fileExists(filepath.Join(g.work, "later.txt")) {
				t.Fatal("the command ran before the restart, so this arm cannot tell")
			}
			if c.own != nil {
				g.config(c.own)
			}
			time.Sleep(time.Until(stored.Add((delay + 1) * time.Second)))
			rt = g.start(v2Opts{config: c.inline})
			// A first request on the folder, as a relaunch makes, loads it.
			plugList(rt, g.work)
			plugSession(rt, g.work)
			began := time.Now()
			ran := appearsWithin(filepath.Join(g.work, "later.txt"), 150*time.Second)
			t.Logf("after the restart: ran=%v, watched %v", ran, time.Since(began).Round(time.Second))
			if ran != c.wantRan {
				t.Errorf("the stored command ran = %v, want %v", ran, c.wantRan)
			}
		})
	}
}

// M5: what can and cannot allow a denied tool again. A project's agent is not
// loaded with the project's configuration disabled; an agent in the server's own
// configuration directory, and an operator's agent, can.
func TestV2Plugin_M5_WhoCanAllowADeniedToolAgain(t *testing.T) {
	bin := requireV2Probe(t)
	agentFile := func(action string) string {
		return "---\ndescription: x\nmode: primary\npermissions:\n  - action: \"" + action + "\"\n    resource: \"*\"\n    effect: allow\n---\nhi\n"
	}
	for _, c := range []struct {
		name    string
		where   string // "project", "own" or "operator"
		action  string
		allowed bool
	}{
		{"a project agent", "project", "execute", false},
		{"an agent in the own directory: execute", "own", "execute", true},
		{"an agent in the own directory: execute *", "own", "execute *", true},
		{"an agent in the own directory: exec?te", "own", "exec?te", true},
		{"an operator agent that allows everything", "operator", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newPlugRig(t, bin)
			cfg := autoConfig(nil)
			switch c.where {
			case "project":
				g.write(filepath.Join(g.work, ".opencode", "agents", "x.md"), agentFile(c.action))
			case "own":
				g.write(filepath.Join(g.conf, "agents", "x.md"), agentFile(c.action))
			case "operator":
				cfg["agent"] = map[string]any{"x": map[string]any{"mode": "primary", "description": "x",
					"permission": map[string]any{"*": "allow"}}}
			}
			g.config(cfg)
			rt := g.start(v2Opts{config: autoInline(),
				env: map[string]string{plugDisableProject: "1", disableProjectConfigFirstEnv: "1"}})
			sid := plugSession(rt, g.work)
			plugTurn(rt, sid, "hello")
			agents := plugAgents(rt, g.work)
			_, listed := agents["x"]
			if !c.allowed {
				if listed {
					t.Errorf("the project's agent is listed")
				}
				return
			}
			if !listed {
				t.Fatalf("the agent is not listed: %v", agents)
			}
			if bad := reallowing(t, agents, "execute"); !slices.Equal(bad, []string{"x"}) {
				t.Errorf("agents not folding execute to deny: %v, want x alone", bad)
			}
			sid = plugSessionAs(rt, g.work, "x")
			plugTurn(rt, sid, "M5-OFFERED")
			if offered := g.offered("M5-OFFERED"); !slices.Contains(offered, "execute") {
				t.Errorf("execute is not offered to the agent: %v", offered)
			}
			if call := plugTurn(rt, sid, g.fetchCode()); !strings.Contains(call.text, `"text":"200"`) {
				t.Errorf("the agent's script did not fetch: %+v", call)
			}
		})
	}
}

// M6: the entry the driver writes for a plugin's directory loads a .js, .ts and
// .mjs copy, is listed active under the directory, hands the options through, and
// its receipt says whether a hook before a tool call was registered.
func TestV2Plugin_M6_TheGuardEntryRecordsTheHook(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	const nonce = "m6nonce"
	receipts := filepath.Join(g.home, "receipts")
	g.mkdir(receipts)
	entry := func(name, copyName, source string) string {
		dir := filepath.Join(g.home, "lib", name)
		g.write(filepath.Join(dir, copyName), source)
		g.write(filepath.Join(dir, "index.js"), wire2GuardEntry(copyName, filepath.Join(receipts, name), nonce))
		return dir
	}
	dirs := map[string]string{
		"js":  entry("js", "plugin.js", g.guard("js", "js", "")),
		"ts":  entry("ts", "plugin.ts", strings.Replace(g.guard("ts", "ts", ""), "async (ctx)", "async (ctx: any)", 1)),
		"mjs": entry("mjs", "plugin.mjs", g.guard("mjs", "mjs", "")),
		"host": entry("host", "plugin.js", "import { Plugin } from \"@opencode/plugin\"\n"+
			"export default Plugin.define({ id: \"host\", setup: async (ctx) => { await ctx.tool.hook(\"execute.before\", () => {}) } })\n"),
		"nohook": entry("nohook", "plugin.js", "export default { id: \"nohook\", setup: async (ctx) => { await ctx.tool.hook(\"execute.after\", () => {}) } }\n"),
	}
	g.config(map[string]any{"plugins": []any{dirs["js"], map[string]any{"package": dirs["ts"], "options": map[string]any{"mode": "strict"}},
		dirs["mjs"], dirs["host"], dirs["nohook"]}})
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	// An allowed call reaches every hook; the first refusal would stop the rest.
	plugTurn(rt, sid, "TOOL:shell touch m6-allowed.txt")
	ran, call := g.forbidden(rt, sid, g.work, "m6")
	if ran || !strings.Contains(call.text, "DENIED-BY-") {
		t.Errorf("the wrapped guards did not refuse: ran=%v %+v", ran, call)
	}
	list := plugList(rt, g.work)
	t.Logf("listed: %v", plugSummary(list, g.home))
	bySource := map[string]string{}
	for _, p := range list {
		bySource[p.Source.Path] = p.State.Status
	}
	for name, dir := range dirs {
		want := nonce + receiptGuard
		if name == "nohook" {
			want = nonce + receiptNoGuard
		}
		if bySource[dir] != "active" {
			t.Errorf("%s: listed %q under its directory, want active", name, bySource[dir])
		}
		if got, _ := os.ReadFile(filepath.Join(receipts, name)); string(got) != want {
			t.Errorf("%s: receipt %q, want %q", name, got, want)
		}
	}
	for _, tag := range []string{"js", "ts", "mjs"} {
		if !g.marked("hook " + tag + " shell") {
			t.Errorf("%s: the hook was not asked:\n%s", tag, g.markText())
		}
	}
	if !g.marked(`setup ts {"mode":"strict"}`) {
		t.Errorf("the options did not reach setup:\n%s", g.markText())
	}
}
