package opencode

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/sandbox"
)

// This file lets the isolation tests start REAL per-session processes without
// an opencode install: the test binary re-executes itself as a stand-in
// `opencode`. TestMain recognises the two invocations the driver makes —
// `<bin> --version` (Probe) and `<bin> serve --port N --hostname H` — by argv,
// not by an environment marker, because the point of the driver under test is
// that the child's environment is BUILT: no marker could travel through it.
//
// The stand-in serves just enough of opencode's HTTP API for the driver, plus
// two test-only endpoints the isolation tests use to look at the process from
// the inside. Failure modes are chosen through the session's working directory
// (a marker file the test plants there), which the driver does pass on.

// withoutRaceExitSleep keeps the parent's GORACE options but makes a child exit
// without the race runtime's default one-second flush sleep.
func withoutRaceExitSleep(opts string) string {
	fields := strings.Fields(opts)
	out := fields[:0]
	for _, f := range fields {
		if !strings.HasPrefix(f, "atexit_sleep_ms=") {
			out = append(out, f)
		}
	}
	return strings.Join(append(out, "atexit_sleep_ms=0"), " ")
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version":
			// muster #297: a stand-in that does not answer until a file
			// exists, so a test can make the version check hang past the
			// probe's deadline and later let it answer — a real hang and a
			// real answer, with no real binary and no long wait. The wait is
			// bounded so a probe killed mid-test never leaves this process
			// behind.
			if gate := os.Getenv("FAKE_OPENCODE_VERSION_GATE"); gate != "" {
				for i := 0; i < 1500 && !fileExists(gate); i++ {
					time.Sleep(10 * time.Millisecond)
				}
			}
			// muster #667: the version the stand-in reports is a supported one
			// by default, so every other test goes on as it did. A test that is
			// about an unsupported runtime sets FAKE_OPENCODE_VERSION, the same
			// way a real binary's version is a property of the install.
			version := os.Getenv("FAKE_OPENCODE_VERSION")
			if version == "" {
				version = "1.19.6"
			}
			fmt.Println("fake-opencode " + version)
			os.Exit(0)
		case engineWatchArg:
			// muster #941: the process that ends this run's engines once the test
			// process is gone (enginewatch_unix_test.go).
			runEngineWatch(os.Stdin)
			os.Exit(0)
		case sandbox.LauncherArg:
			// muster #439: this test binary is the sandbox launcher on Linux, as the
			// service's own binary is in production.
			os.Exit(sandbox.LauncherMain(os.Args[2:]))
		case "__dial":
			// A tool a session can run: connect to the address and say what happened.
			c, err := net.DialTimeout("tcp", os.Args[2], 3*time.Second)
			if err != nil {
				fmt.Println("dial failed:", err)
				os.Exit(1)
			}
			_ = c.Close()
			fmt.Println("dial ok")
			os.Exit(0)
		case "__mcp":
			// muster #466: a tool server the REAL runtime can connect to: a stdio JSON-RPC
			// server with one tool, `probe`. It records, in the file named by the argument,
			// whether PROBE_CRED reached its environment, which is how a test sees that a
			// credential arrived through the session's environment and not any other way.
			runProbeMCP(os.Args[2])
			os.Exit(0)
		case "__stray":
			// muster #405: a long-lived process standing in for a browser a tool
			// started in a session of its own. The test binary rather than a system
			// program, because macOS prints no environment for a protected one.
			time.Sleep(10 * time.Minute)
			os.Exit(0)
		case "__detached":
			// muster #704 finding 5: starts a program in a session of its own, so a
			// tool-process test can make a detached process on macOS, which has no
			// setsid(1), as well as on Linux.
			platformDetach(os.Args[2:])
		case "__descendant":
			// muster #763: a process that starts a grandchild of its own and then
			// lingers, both with NO environment and (on Unix) in a session of their
			// own, so neither the group stop nor the environment sweep reaches them.
			// It stands in for a tool server the engine started that ignores its
			// closed input and hides its environment: only the parent link names it.
			runDescendantStray(os.Args[2])
			os.Exit(0)
		case "__stopfrom":
			// muster #405: runs the stray sweep from inside a process, to show what it
			// does to the one running it and to its parent.
			stopped, left, err := stopStrays(os.Args[2], "")
			fmt.Printf("stopped=%d left=%d err=%v\n", len(stopped), len(left), err)
			os.Exit(0)
		case "__relay":
			// muster #405: a process that runs __stopfrom as its child.
			exe, _ := os.Executable()
			out, err := exec.Command(exe, "__stopfrom", os.Args[2]).CombinedOutput()
			fmt.Printf("%s relay-alive err=%v\n", strings.TrimSpace(string(out)), err)
			os.Exit(0)
		case "__exit":
			// muster #687: a tool server that is dead on arrival — it exits at
			// once without speaking the protocol, so a runtime that tries to
			// connect it settles quickly on a failure. A test that wants that
			// uses this word; before it existed the test passed an argument
			// TestMain did not recognise, which fell through to m.Run() and ran
			// the whole suite inside the process the driver had started as a
			// tool server.
			os.Exit(1)
		case "serve":
			if serveFailLoggedStub(os.Args[2:]) {
				os.Exit(3)
			}
			runFakeOpencode(os.Args[2:])
			os.Exit(0)
		default:
			// muster #687: an argument beginning with `__` is one of this file's
			// stand-in invocations (the sandbox launcher is one too, above), so
			// one this switch does not recognise is a mistake, not a test run.
			// Exiting non-zero keeps it from falling through to m.Run(), which
			// would run the whole suite inside a process the driver started as a
			// tool server — the dead server that was not dead.
			if strings.HasPrefix(os.Args[1], "__") {
				fmt.Fprintf(os.Stderr, "fake opencode: unknown argument %q\n", os.Args[1])
				os.Exit(2)
			}
		}
	}
	// Every New probes this test binary as the stand-in runtime. A
	// race-instrumented binary sleeps a second at exit by default to flush race
	// reports (the same cost the modtest wrapper avoids), and that second per
	// probe is minutes in this package, enough to hit CI's package timeout.
	// The test process has already read GORACE; setting it here, only in the
	// test process and after the stand-in branches above, travels with every
	// probe it execs without changing the environment a session sees.
	os.Setenv("GORACE", withoutRaceExitSleep(os.Getenv("GORACE")))
	// muster #941: before any engine is started. A run that could not watch its
	// engines could leave them behind, so it does not go on.
	if err := startEngineWatch(); err != nil {
		fmt.Fprintf(os.Stderr, "opencode: starting the engine watcher: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	// muster #607: fail the run if any engine outlived its test. The
	// driver helpers stop their own; this is the backstop for one that did not.
	guardAgainstLeakedEngines()
	os.Exit(code)
}

// failLoggedSuffix names the file beside this executable that makes it behave
// as a runtime that cannot start: it logs a provider-configuration error name
// to stderr, but only when started with --print-logs (muster #288), then exits.
// A file rather than an environment variable because the driver gives its child
// an environment of its own. It is how Windows, which has no #!/bin/sh script to
// write, stands in for a runtime that dies at start (stubShell).
const failLoggedSuffix = ".fail-logged"

// serveFailLoggedStub reports whether this process is such a stand-in, after
// doing what it does.
func serveFailLoggedStub(args []string) bool {
	exe, err := os.Executable()
	if err != nil || !fileExists(exe+failLoggedSuffix) {
		return false
	}
	for _, a := range args {
		if a == "--print-logs" {
			fmt.Fprintln(os.Stderr, "ERROR service=config error=ProviderConfigError bad provider")
		}
	}
	return true
}

// skipOnWindows skips a test that covers a Unix tool or a POSIX path, saying so
// in the form the Windows gate expects.
func skipOnWindows(t *testing.T, why string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(why + " (windows, #303)")
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// fakeSessionAgents is the stand-in for the runtime reading the `agent` entries
// of the session's own opencode.json at start (muster #396). listed is false when
// that file defines none. Like the real runtime, it does not start on a
// definition it rejects — here a mode that is none of subagent, primary and all,
// the case measured against the real binary — and says why by NAME on stderr when
// told to log, which is all the driver ever reads of it.
func fakeSessionAgents(printLogs bool) (names []string, listed bool) {
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"))
	if err != nil {
		return nil, false
	}
	var cfg struct {
		Agent map[string]struct {
			Mode string `json:"mode"`
		} `json:"agent"`
	}
	if json.Unmarshal(raw, &cfg) != nil || len(cfg.Agent) == 0 {
		return nil, false
	}
	for name, a := range cfg.Agent {
		switch a.Mode {
		case "", "subagent", "primary", "all":
			names = append(names, name)
		default:
			if printLogs {
				fmt.Fprintln(os.Stderr, "ERROR service=config error=ConfigInvalidError agent."+name+".mode")
			}
			os.Exit(3)
		}
	}
	sort.Strings(names)
	return names, true
}

// fakeSessionInstructions is the stand-in for the runtime reading the
// `instructions` entries of the session's own opencode.json (muster #504). The
// real runtime reads those files when it builds a turn's system prompt, so this
// reads them when a prompt arrives, not at start: what a session is told is
// whatever the entries name AT THAT MOMENT. A path it cannot read is recorded as
// the sentinel below, which is also what the real runtime does with one, silently.
func fakeSessionInstructions() (texts []string, listed bool) {
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"))
	if err != nil {
		return nil, false
	}
	var cfg struct {
		Instructions []string `json:"instructions"`
	}
	if json.Unmarshal(raw, &cfg) != nil || len(cfg.Instructions) == 0 {
		return nil, false
	}
	for _, p := range cfg.Instructions {
		b, err := os.ReadFile(p)
		if err != nil {
			texts = append(texts, fakeInstructionUnreadable)
			continue
		}
		texts = append(texts, string(b))
	}
	return texts, true
}

// fakeSessionMCP is the stand-in for the runtime reading the `mcp` entries of the
// session's own opencode.json (muster #466): the names it would try to connect. Like
// the real runtime it lists nothing else, and the status it reports for each is
// `connected` unless a test plants .fake-mcp-status.json (name -> status word) in the
// session's working directory, which is how a server that failed is stood in for.
func fakeSessionMCP() (names []string) {
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"))
	if err != nil {
		return nil
	}
	var cfg struct {
		MCP map[string]json.RawMessage `json:"mcp"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	for name := range cfg.MCP {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// fakeSessionPlugins is the stand-in for the runtime loading the `plugin` entries
// of the session's own opencode.json (muster #631): for each listed loader it does
// the one thing the driver can see of a load, which is write the receipt the loader
// names. A test plants .fake-plugins in the session's working directory to stand in
// for a plugin that did not load ("silent") or a receipt left by another start
// ("stale").
func fakeSessionPlugins() {
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"))
	if err != nil {
		return
	}
	var cfg struct {
		Plugin []string `json:"plugin"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return
	}
	mode, _ := os.ReadFile(".fake-plugins")
	receiptLine := regexp.MustCompile(`writeFileSync\(("(?:[^"\\]|\\.)*"), ("(?:[^"\\]|\\.)*") \+`)
	for _, spec := range cfg.Plugin {
		u, err := url.Parse(spec)
		if err != nil {
			continue
		}
		path := u.Path
		if runtime.GOOS == "windows" {
			path = strings.TrimPrefix(path, "/")
		}
		loader, err := os.ReadFile(filepath.FromSlash(path))
		if err != nil {
			continue
		}
		m := receiptLine.FindSubmatch(loader)
		if m == nil || string(mode) == "silent" {
			continue
		}
		var receipt, nonce string
		if json.Unmarshal(m[1], &receipt) != nil || json.Unmarshal(m[2], &nonce) != nil {
			continue
		}
		if string(mode) == "stale" {
			nonce = "0000000000000000"
		}
		// The real loader asks the hooks the plugin returned; the stand-in asks the
		// text of the copy beside the loader.
		said := receiptNoGuard
		copies, _ := filepath.Glob(strings.TrimSuffix(filepath.FromSlash(path), ".js") + "-plugin.*")
		if len(copies) == 1 {
			if text, err := os.ReadFile(copies[0]); err == nil && strings.Contains(string(text), guardHook) {
				said = receiptGuard
			}
		}
		_ = os.WriteFile(receipt, []byte(nonce+said), 0o600)
	}
}

// The 2.x half of the plugin stand-in (muster #781). A 2.x session lists a
// plugin as a DIRECTORY under `plugins` and the runtime's own GET /api/plugin is
// the only receipt, so the stand-in reads the session's configuration, turns
// each listed directory into an entry the way 2.6.6 does, and lets a test pick a
// mode with the same .fake-plugins marker the 1.x half uses:
//
//	absent      the copy is active when it is a 2.x module (has `id` and `setup`)
//	never       nothing is listed, and /api/agent withholds the marker
//	failed      every copy reads failed (the 1.x-shaped module)
//	impostor    one entry carries our id at a directory we did not list
//	no-marker   every copy is active, but /api/agent withholds the marker
//
// An `auto` session's directory holds the driver's entry beside the copy (muster
// #798); the stand-in judges the copy, and writes the receipt the entry names,
// claiming the hook where the copy's text registers "execute.before".
func fakeWire2PluginDirs() []string {
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"))
	if err != nil {
		return nil
	}
	var cfg struct {
		Plugins []string `json:"plugins"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	return cfg.Plugins
}

// fakeWire2Marker is the readiness token the launch wrote into the session's
// configuration; the stand-in's /api/agent carries it in every agent's rules,
// as 2.6.6 does once it has loaded that configuration.
func fakeWire2Marker() string {
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"))
	if err != nil {
		return ""
	}
	m := regexp.MustCompile(`muster-readiness-([0-9a-fA-F]+)`).FindSubmatch(raw)
	if m == nil {
		return ""
	}
	return string(m[1])
}

// fakeWire2PluginList is GET /api/plugin: one entry per listed directory, with
// `source.path` the directory exactly as it was listed. The driver matches on
// that path, never on id.
func fakeWire2PluginList() []map[string]any {
	mode, _ := os.ReadFile(".fake-plugins")
	list := []map[string]any{}
	switch string(mode) {
	case "never":
		return list
	case "impostor":
		cwd, _ := os.Getwd()
		return append(list, map[string]any{
			"id": "guard", "source": map[string]any{"type": "local", "path": filepath.Join(cwd, "not-ours")},
			"state": map[string]any{"status": "active"},
		})
	case "failed":
		for _, dir := range fakeWire2PluginDirs() {
			list = append(list, map[string]any{
				"id": "probe", "source": map[string]any{"type": "local", "path": dir},
				"state": map[string]any{"status": "failed", "error": "a 1.x plugin is not a 2.x one"},
			})
		}
		return list
	}
	for _, dir := range fakeWire2PluginDirs() {
		status, errText := "failed", "a 1.x plugin is not a 2.x one"
		entries, _ := filepath.Glob(filepath.Join(dir, "index.*"))
		copies, _ := filepath.Glob(filepath.Join(dir, "plugin.*"))
		if len(copies) == 1 {
			entries = copies
		}
		if len(entries) == 1 {
			if body, err := os.ReadFile(entries[0]); err == nil && strings.Contains(string(body), "setup") && strings.Contains(string(body), "id") {
				status, errText = "active", ""
				if len(copies) == 1 && string(mode) != "silent" {
					fakeWire2Receipt(filepath.Join(dir, "index.js"), string(body))
				}
			}
		}
		state := map[string]any{"status": status}
		if errText != "" {
			state["error"] = errText
		}
		list = append(list, map[string]any{
			"id": "probe", "source": map[string]any{"type": "local", "path": dir}, "state": state,
		})
	}
	return list
}

// fakeWire2Receipt does the one thing the driver can see of the entry it wrote
// for an `auto` session: write the receipt the entry names.
func fakeWire2Receipt(entry, plugin string) {
	source, err := os.ReadFile(entry)
	if err != nil {
		return
	}
	m := regexp.MustCompile(`writeFileSync\(("(?:[^"\\]|\\.)*"), ("(?:[^"\\]|\\.)*") \+`).FindSubmatch(source)
	var receipt, nonce string
	if m == nil || json.Unmarshal(m[1], &receipt) != nil || json.Unmarshal(m[2], &nonce) != nil {
		return
	}
	said := receiptNoGuard
	if strings.Contains(plugin, `"execute.before"`) {
		said = receiptGuard
	}
	_ = os.WriteFile(receipt, []byte(nonce+said), 0o600)
}

// fakeWire2Documents is the session's two configuration documents, the server's
// own file and then the inline one, as far as muster #798 reads them.
func fakeWire2Documents() (out []map[string]json.RawMessage) {
	own, _ := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"))
	for _, raw := range [][]byte{own, []byte(os.Getenv("OPENCODE_CONFIG_CONTENT"))} {
		var cfg map[string]json.RawMessage
		if json.Unmarshal(raw, &cfg) == nil {
			out = append(out, cfg)
		}
	}
	return out
}

// fakeWire2Config is GET /api/config: a document per configuration that says
// whether automations run, and nothing else, so the default agent stays `build`.
// .fake-auto "automations-on" turns them on again in a later document, as a
// configuration the driver did not write would.
func fakeWire2Config() []any {
	list := []any{}
	for _, cfg := range fakeWire2Documents() {
		if v, ok := cfg["automations"]; ok {
			list = append(list, map[string]any{"type": "document", "info": map[string]any{"automations": v}})
		}
	}
	if mode, _ := os.ReadFile(".fake-auto"); string(mode) == "automations-on" {
		list = append(list, map[string]any{"type": "document", "info": map[string]any{"automations": true}})
	}
	return list
}

// fakeAutoLists counts the agent lists asked for with a directory, which is how
// .fake-auto "loading" answers the first ones as a runtime still loading does.
var fakeAutoLists atomic.Int32

// fakeWire2AgentList is GET /api/agent. Every listed agent carries the start's
// readiness marker, unless .fake-plugins asks for "never" or "no-marker" (the
// project listing `"-*"` shape: the plugin is active, the configuration is not).
// Its rules are the configurations' `permissions` and then the agent's own: an
// operator agent whose `permission` allows "*" allows everything again, as 2.6.6
// folds it. scoped is a read that names a directory.
func fakeWire2AgentList(scoped bool) []map[string]any {
	mode, _ := os.ReadFile(".fake-plugins")
	perms := []any{}
	for _, cfg := range fakeWire2Documents() {
		var rules []any
		if json.Unmarshal(cfg["permissions"], &rules) == nil {
			perms = append(perms, rules...)
		}
	}
	if token := fakeWire2Marker(); token != "" && string(mode) != "never" && string(mode) != "no-marker" {
		perms = append(perms, map[string]any{"action": "external_directory", "effect": "deny", "resource": "muster-readiness-" + token + "/*"})
	}
	agent := func(id, name string, more ...any) map[string]any {
		return map[string]any{"id": id, "name": name, "permissions": append(append([]any{}, perms...), more...)}
	}
	list := []map[string]any{agent("build", "Build"), agent("plan", "Plan"), agent("r", "R")}
	allowAll := map[string]any{"action": "*", "resource": "*", "effect": "allow"}
	if docs := fakeWire2Documents(); len(docs) > 0 {
		var own map[string]struct {
			Permission map[string]any `json:"permission"`
		}
		if json.Unmarshal(docs[0]["agent"], &own) == nil {
			for name, a := range own {
				if a.Permission["*"] == "allow" {
					list = append(list, agent(name, name, allowAll))
				}
			}
		}
	}
	switch auto, _ := os.ReadFile(".fake-auto"); {
	case !scoped:
	case string(auto) == "empty":
		return []map[string]any{}
	case string(auto) == "loading" && fakeAutoLists.Add(1) <= 2:
		// One agent has this start's configuration and one does not yet: what it
		// holds must not be judged.
		list = append(list, map[string]any{"id": "early", "name": "early", "permissions": []any{allowAll}})
	}
	return list
}

// fakeRetitle applies a title change to the stand-in's session and reports
// whether the request carried one. A `.fake-title` file in the session's working
// directory changes what happens: "ignore" accepts the change and keeps the old
// title, "hang" answers too late for the caller.
func fakeRetitle(w http.ResponseWriter, r *http.Request, session *wireSession, storeFile string) bool {
	var body struct {
		Title *string `json:"title"`
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil || body.Title == nil {
		return false
	}
	switch mode, _ := os.ReadFile(".fake-title"); string(mode) {
	case "ignore":
		return true
	case "hang":
		time.Sleep(3 * time.Second)
	}
	session.Title = *body.Title
	if raw, err := json.Marshal(session); err == nil {
		_ = os.WriteFile(storeFile, raw, 0o600)
	}
	return true
}

// fakeWire2Session is one 2.x session object, wrapped as the runtime answers it.
func fakeWire2Session(sess *wireSession) map[string]any {
	if sess == nil {
		return nil
	}
	return map[string]any{
		"id":       sess.ID,
		"title":    sess.Title,
		"agent":    sess.Agent,
		"location": map[string]any{"directory": sess.Directory},
		"time":     map[string]any{"created": sess.Time.Created, "updated": sess.Time.Updated},
	}
}

// fakeLogLag is how long after its failed answer the stand-in logs the storage failure.
const fakeLogLag = 100 * time.Millisecond

// fakeInstructionUnreadable is what the stand-in records for an instruction path
// it could not read.
const fakeInstructionUnreadable = "<unreadable instruction file>"

// fakeFetchCatalog leaves the evidence a runtime leaves when it has fetched its
// model catalog (muster #999): the models file in the cache directory on 1.x, the
// stored row in the database on 2.x. `.fake-no-fetch` in the working directory is
// a runtime that could not; `.fake-upstream` is what the catalog it fetched says.
func fakeFetchCatalog() {
	if fileExists(".fake-no-fetch") {
		return
	}
	content := []byte("{}")
	if raw, err := os.ReadFile(".fake-upstream"); err == nil {
		content = raw
	}
	dir, name := os.Getenv("XDG_CACHE_HOME"), "models.json"
	if os.Getenv("OPENCODE_DISABLE_FILEWATCHER") != "" {
		dir, name, content = os.Getenv("XDG_DATA_HOME"), "opencode.db-wal", []byte("models-dev:v9:catalog:fake")
	}
	if dir == "" {
		return
	}
	path := filepath.Join(dir, "opencode", name)
	if _, err := os.Lstat(path); err == nil {
		return // a file as new as this one, put there before the start
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, content, 0o600)
}

func runFakeOpencode(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := fs.Int("port", 0, "")
	host := fs.String("hostname", "127.0.0.1", "")
	printLogs := fs.Bool("print-logs", false, "") // muster #288: the stand-in logs to stderr only when told to, like the runtime
	_ = fs.Bool("pure", false, "")                // muster #283: a bypass session starts with it
	_ = fs.String("log-level", "", "")            // muster #420: the log is capped, as the real runtime accepts
	_ = fs.Parse(args)

	if fileExists(".fake-fail-ready") {
		os.Exit(3) // dies before it ever binds: the startup-failure case
	}
	if raw, err := os.ReadFile(".fake-slow-ready"); err == nil {
		// Alive but not yet answering: the slow-start case (muster #476). Bounded,
		// so a test that forgets to stop it does not leave it running for ever. A
		// test that wants a start that does finish writes how long it takes.
		delay, err := time.ParseDuration(string(raw))
		if err != nil {
			delay = 20 * time.Second
		}
		time.Sleep(delay)
	}
	fakeFetchCatalog()
	configuredAgents, agentsListed := fakeSessionAgents(*printLogs)
	configuredMCP := fakeSessionMCP()
	user := os.Getenv("OPENCODE_SERVER_USERNAME")
	pass := os.Getenv("OPENCODE_SERVER_PASSWORD")
	cwd, _ := os.Getwd()
	// muster #781: the driver sets OPENCODE_DISABLE_FILEWATCHER on the 2.x line
	// and the older EXPERIMENTAL_ name on the 1.x line (env.go), so the child can
	// tell which wire it is standing in for without a marker of its own.
	wire2 := os.Getenv("OPENCODE_DISABLE_FILEWATCHER") != ""

	// muster #770 rework: a test that must prove a real started process is gone
	// plants `.fake-pidfile`; the stand-in then writes its own pid beside the
	// marker, so the test can wait for that pid to disappear rather than scan
	// the process table (which only works on Linux). The marker is in the
	// session's working directory, so a test that snapshots the session
	// directory never sees it.
	if fileExists(".fake-pidfile") {
		_ = os.WriteFile(".fake-serving-pid", []byte(strconv.Itoa(os.Getpid())), 0o600)
	}

	var id [6]byte
	_, _ = rand.Read(id[:])
	sessionID := "ses_" + hex.EncodeToString(id[:])
	created := time.Now().UnixMilli()
	var session *wireSession
	// Like the real runtime, the stand-in keeps its session in a store under
	// XDG_DATA_HOME, so a second process started on the same directory finds the
	// session by id (muster #282). A test plants fake-messages.json there to give
	// the session a history.
	storeFile := os.Getenv("XDG_DATA_HOME") + "/fake-session.json"
	if raw, err := os.ReadFile(storeFile); err == nil {
		var prior wireSession
		if json.Unmarshal(raw, &prior) == nil && prior.ID != "" {
			session, sessionID = &prior, prior.ID
		}
	}

	// muster #639: broken is the 1.x runtime after a client cut off GET /mcp while
	// it was still connecting its tool servers: it reads as before and never runs a
	// turn again. See .fake-mcp-hold below.
	var broken atomic.Bool

	var busMu sync.Mutex
	bus := map[int]chan string{}
	nextBus := 0

	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	// slowPluginPolls counts the 2.x plugin-list reads this process has answered,
	// so a `.fake-plugins` holding "slow" can list nothing at first and the copy
	// as active after a couple of polls (muster #781).
	var slowPluginPolls atomic.Int64
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != user || p != pass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path := r.URL.Path
		if broken.Load() && r.Method == http.MethodPost && strings.HasPrefix(path, "/session/") {
			http.Error(w, "a tool server connection was interrupted", http.StatusInternalServerError)
			return
		}
		// muster #473: a server that is up and answers 500 to everything but the
		// test-only endpoints, from the moment the marker file appears in its
		// working directory — the shape of a runtime whose sandbox lost its own
		// directory after the session was created.
		if !strings.HasPrefix(path, "/__test/") && fileExists(".fake-fail-all") {
			http.Error(w, "the server cannot read its own directory", http.StatusInternalServerError)
			return
		}
		// muster #563: a server that is up, accepts the connection and never answers —
		// the runtime pinned at full CPU. Keyed on this process's pid like the wedge
		// below, so a process started in its place answers.
		if !strings.HasPrefix(path, "/__test/") && fileExists(fmt.Sprintf(".fake-hang-%d", os.Getpid())) {
			<-r.Context().Done()
			return
		}
		// muster #513: a server whose connection to its own store broke. The marker is
		// keyed on this process's pid, so a process started on the same directory
		// afterwards is healthy, as a fresh runtime is. Only what reads or writes the
		// session's store fails; the status map, kept in memory, goes on answering.
		// A marker holding "sqlite" also makes it log the storage failure the real
		// runtime logs.
		if marker, err := os.ReadFile(fmt.Sprintf(".fake-wedge-%d", os.Getpid())); err == nil &&
			strings.HasPrefix(path, "/session") && path != "/session/status" {
			if *printLogs && strings.Contains(string(marker), "sqlite") {
				// After the answer, not before: nothing orders the two, and a test that
				// assumes the line is in by then fails every time here instead of once on
				// a loaded machine (muster #779).
				go func() {
					time.Sleep(fakeLogLag)
					fmt.Fprintln(os.Stderr, "ERROR service=session.prompt SQLiteError: disk I/O error")
				}()
			}
			http.Error(w, "the store failed", http.StatusInternalServerError)
			return
		}
		switch {
		case path == "/session" && r.Method == http.MethodGet:
			writeJSON(w, []wireSession{})
		case path == "/session" && r.Method == http.MethodPost:
			if fileExists(".fake-fail-create") {
				http.Error(w, "refused", http.StatusInternalServerError)
				return
			}
			var body struct {
				Title string `json:"title"`
				Agent string `json:"agent"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			session = &wireSession{ID: sessionID, Directory: r.URL.Query().Get("directory"), Title: body.Title,
				Agent: body.Agent, Time: wireTime{Created: created, Updated: created}}
			if raw, err := json.Marshal(session); err == nil {
				_ = os.WriteFile(storeFile, raw, 0o600)
			}
			writeJSON(w, session)
		case path == "/agent" && r.Method == http.MethodGet && agentsListed:
			fakeSessionPlugins()
			// Only for a session whose own configuration defines agents (muster
			// #396); every other stand-in session answers 404, which is "could not
			// tell" to the driver, as it always did.
			list := []wireAgent{}
			for _, n := range append([]string{"build", "explore", "general", "plan"}, configuredAgents...) {
				list = append(list, wireAgent{Name: n})
			}
			writeJSON(w, list)
		case path == "/mcp" && r.Method == http.MethodGet && len(configuredMCP) > 0:
			// Only for a session whose own configuration lists tool servers (muster #466);
			// every other stand-in session answers 404, which is "could not tell" to the
			// driver. The runtime's own failed entry carries an error that echoes the
			// command, which the driver must not repeat; the stand-in does the same.
			//
			// muster #639: .fake-mcp-hold in the working directory stands in for a
			// tool server that is slow to connect. Like 1.x, the answer then comes
			// only once .fake-mcp-release is there, and a client that goes away
			// first leaves the runtime broken.
			for fileExists(".fake-mcp-hold") && !fileExists(".fake-mcp-release") {
				select {
				case <-r.Context().Done():
					broken.Store(true)
					// muster #840: before the marker, so a test that sees the
					// marker finds the error on disk.
					fakeAbortTurn()
					_ = os.WriteFile(".fake-mcp-aborted", nil, 0o600)
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
			planted := map[string]string{}
			if raw, err := os.ReadFile(".fake-mcp-status.json"); err == nil {
				_ = json.Unmarshal(raw, &planted)
			}
			list := map[string]map[string]string{}
			for _, n := range configuredMCP {
				word := "connected"
				if w, ok := planted[n]; ok {
					word = w
				} else if w, ok := planted[messagingToolName]; ok && strings.HasPrefix(n, messagingToolName+"-") {
					word = w // the tool's own name ends differently at every start
				}
				entry := map[string]string{"status": word}
				if word != "connected" {
					entry["error"] = "SECRET-RUNTIME-ERROR spawn /operator/command ENOENT"
				}
				list[n] = entry
			}
			writeJSON(w, list)
		case path == "/session/status":
			// muster #421: a marker in the session's working directory makes the stand-in
			// report its session busy, as a runtime in the middle of a turn does.
			if session != nil && fileExists(".fake-busy") {
				writeJSON(w, statusMap{session.ID: wireStatus{Type: "busy"}})
				return
			}
			writeJSON(w, statusMap{})
		case wire2 && path == "/api/plugin" && r.Method == http.MethodGet:
			// muster #781: the loaded-plugin list a 2.x start waits on, with
			// `source.path` the directory exactly as it was listed. "slow" is
			// unlisted for the first two polls, then active.
			list := fakeWire2PluginList()
			if mode, _ := os.ReadFile(".fake-plugins"); string(mode) == "slow" && slowPluginPolls.Load() < 2 {
				slowPluginPolls.Add(1)
				list = []map[string]any{}
			}
			writeJSON(w, map[string]any{"data": list})
		case wire2 && path == "/api/agent" && r.Method == http.MethodGet:
			// The list a 2.x start waits on for its configuration's marker, and
			// the proof reads every agent's rules from.
			writeJSON(w, map[string]any{"data": fakeWire2AgentList(r.URL.Query().Get("location[directory]") != "")})
		case wire2 && path == "/api/config" && r.Method == http.MethodGet:
			// The configuration documents the 2.x merge reads; the stand-in names no
			// default agent, so the runtime's own is `build`.
			writeJSON(w, map[string]any{"data": fakeWire2Config()})
		case wire2 && path == "/api/credential" && r.Method == http.MethodGet:
			// The 2.x credential list the start hook reads; the stand-in holds
			// none, so a session not on a sign-in has nothing to remove.
			writeJSON(w, map[string]any{"data": []any{}})
		case wire2 && path == "/api/mcp" && r.Method == http.MethodGet:
			writeJSON(w, map[string]any{"data": []any{}})
		case wire2 && path == "/api/session/active" && r.Method == http.MethodGet:
			writeJSON(w, map[string]any{"data": map[string]any{}})
		case wire2 && path == "/api/session" && r.Method == http.MethodGet:
			list := []any{}
			if session != nil {
				list = append(list, fakeWire2Session(session))
			}
			writeJSON(w, map[string]any{"data": list})
		case wire2 && path == "/api/session" && r.Method == http.MethodPost:
			if fileExists(".fake-fail-create") {
				http.Error(w, "refused", http.StatusInternalServerError)
				return
			}
			var body struct {
				Title    string `json:"title"`
				Agent    string `json:"agent"`
				Location struct {
					Directory string `json:"directory"`
				} `json:"location"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			session = &wireSession{ID: sessionID, Directory: body.Location.Directory, Title: body.Title,
				Agent: body.Agent, Time: wireTime{Created: created, Updated: created}}
			if raw, err := json.Marshal(session); err == nil {
				_ = os.WriteFile(storeFile, raw, 0o600)
			}
			writeJSON(w, map[string]any{"data": fakeWire2Session(session)})
		case wire2 && path == "/api/session/"+sessionID && r.Method == http.MethodGet && session != nil:
			writeJSON(w, map[string]any{"data": fakeWire2Session(session)})
		case wire2 && path == "/api/session/"+sessionID && r.Method == http.MethodPatch && session != nil:
			// A relaunch clears any stored rule list; the stand-in keeps none. A
			// title change answers 204, as 2.6.6 does (muster #872).
			if fakeRetitle(w, r, session, storeFile) {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeJSON(w, map[string]any{"data": fakeWire2Session(session)})
		case wire2 && path == "/api/session/"+sessionID && r.Method == http.MethodDelete && session != nil:
			session = nil
			_ = os.Remove(storeFile)
			writeJSON(w, map[string]any{"data": true})
		case path == "/api/info":
			// muster #770: the 2.x readiness route. The stand-in reports the
			// version it was told to report, so a 2.x start checks it the way it
			// checks a real binary's. A session's environment does not carry the
			// test's FAKE_OPENCODE_VERSION (buildEnvFor scopes it), so on the 2.x
			// line the answer is the line's version, which is what the version
			// probe was told.
			version := os.Getenv("FAKE_OPENCODE_VERSION")
			if wire2 {
				version = "2.6.6"
			}
			if version == "" {
				version = "1.19.6"
			}
			writeJSON(w, map[string]any{"version": version})
		case path == "/api/experimental/migration/v1":
			// muster #770: the 2.x move-progress route. The stand-in has no 1.x
			// history to move, so it is normally done; the readiness wait reads it
			// and only an explicit "running" holds a start. A `.fake-migrating`
			// marker in the session's working directory makes it say the move is
			// still running, so a test can hold a 2.x start in the readiness wait
			// (muster #770 rework: the Close/Shutdown tests need a start that is
			// real but never completes, so it can be cancelled mid-wait).
			if fileExists(".fake-migrating") {
				writeJSON(w, map[string]any{"status": "running"})
				return
			}
			writeJSON(w, map[string]any{"status": "completed"})
		case path == "/config/providers" && r.Method == http.MethodGet && fileExists(".fake-providers.json"):
			// muster #496: the catalog the stand-in lists is whatever is in the marker file
			// in its working directory, served as it stands, so a test can make one server
			// say one thing and another say something else, and change it between starts.
			// Without the file the stand-in answers 404, which is "could not tell".
			raw, _ := os.ReadFile(".fake-providers.json")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		case path == "/permission" && r.Method == http.MethodGet:
			// muster #421: one tool-permission ask for the session while the marker is
			// there; none otherwise.
			asks := []wirePermissionAsk{}
			if session != nil && fileExists(".fake-ask") {
				asks = append(asks, wirePermissionAsk{ID: "per_fake", SessionID: session.ID, Permission: "bash"})
			}
			writeJSON(w, asks)
		case path == "/question" && r.Method == http.MethodGet:
			writeJSON(w, []wireQuestionAsk{})
		case path == "/session/"+sessionID && r.Method == http.MethodGet && session != nil:
			writeJSON(w, session)
		case path == "/session/"+sessionID && r.Method == http.MethodPatch && session != nil:
			// 1.19.6 answers a title change with the session.
			fakeRetitle(w, r, session, storeFile)
			writeJSON(w, session)
		case path == "/session/"+sessionID && r.Method == http.MethodDelete && session != nil:
			session = nil
			_ = os.Remove(storeFile)
			writeJSON(w, true)
		case path == "/session/"+sessionID+"/prompt_async":
			// Every prompt body is appended to a file in the session's own data
			// directory, which outlives the process, so a test can read what a
			// session sent — which agent a message named (muster #362) and what
			// a relaunched session was sent (muster #371).
			if raw, err := io.ReadAll(r.Body); err == nil {
				if f, err := os.OpenFile(os.Getenv("XDG_DATA_HOME")+"/fake-prompts.jsonl",
					os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.Write(append(bytes.TrimSpace(raw), '\n'))
					_ = f.Close()
				}
			}
			// The instruction files the session is configured with, as they read NOW
			// (muster #504): one JSON array of texts per prompt, in a file of their own.
			if texts, ok := fakeSessionInstructions(); ok {
				if line, err := json.Marshal(texts); err == nil {
					if f, err := os.OpenFile(os.Getenv("XDG_DATA_HOME")+"/fake-instructions.jsonl",
						os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
						_, _ = f.Write(append(line, '\n'))
						_ = f.Close()
					}
				}
			}
			w.WriteHeader(http.StatusNoContent)
		case path == "/session/"+sessionID+"/abort":
			fakeAbortTurn()
			writeJSON(w, true)
		case path == "/session/"+sessionID+"/message":
			// muster #992: a read of the record that fails. Not a 5xx, which is
			// the wedge check's business.
			if fileExists(".fake-fail-messages") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// Passed through as the planted file holds them, parts and all, and cut to
			// the TAIL by `limit` the way the real server answers (muster #506): a
			// stand-in that decoded into wireMessage dropped every part's text, so
			// nothing could read a turn through a real process, and one that ignored
			// `limit` answered a one-message read with the head of the record.
			msgs := []json.RawMessage{}
			if raw, err := os.ReadFile(os.Getenv("XDG_DATA_HOME") + "/fake-messages.json"); err == nil {
				_ = json.Unmarshal(raw, &msgs)
			}
			if raw := r.URL.Query().Get("limit"); raw != "" {
				var limit int
				if _, err := fmt.Sscanf(raw, "%d", &limit); err == nil && limit >= 0 && limit < len(msgs) {
					msgs = msgs[len(msgs)-limit:]
				}
			}
			writeJSON(w, msgs)
		case path == "/event" && r.Method == http.MethodGet:
			// The bus (muster #284). Frames posted to /__test/emit reach every
			// open connection; a line posted to /__test/log goes to stderr, the
			// log the driver captures.
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			ch := make(chan string, 16)
			busMu.Lock()
			nextBus++
			n := nextBus
			bus[n] = ch
			busMu.Unlock()
			defer func() {
				busMu.Lock()
				delete(bus, n)
				busMu.Unlock()
			}()
			fmt.Fprint(w, "data: {\"type\":\"server.connected\",\"properties\":{}}\n\n")
			if fl != nil {
				fl.Flush()
			}
			for {
				select {
				case frame := <-ch:
					fmt.Fprint(w, frame)
					if fl != nil {
						fl.Flush()
					}
				case <-r.Context().Done():
					return
				}
			}
		case path == "/__test/emit" && r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			busMu.Lock()
			for _, ch := range bus {
				ch <- "data: " + string(raw) + "\n\n"
			}
			busMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case path == "/__test/log" && r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			if *printLogs {
				fmt.Fprintln(os.Stderr, string(raw))
			}
			w.WriteHeader(http.StatusNoContent)
		case path == "/__test/env":
			writeJSON(w, map[string]any{"env": os.Environ(), "cwd": cwd, "pid": os.Getpid(), "args": os.Args})
		case path == "/__test/sh" && r.Method == http.MethodPost:
			// A tool the session runs: a shell started BY the runtime's process,
			// as the agent's own commands are, so it inherits whatever profile the
			// runtime was started under (muster #281).
			var body struct {
				Cmd string `json:"cmd"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			out, err := shellCommand(body.Cmd).CombinedOutput()
			rc := 0
			if ee, ok := err.(*exec.ExitError); ok {
				rc = ee.ExitCode()
			} else if err != nil {
				rc = -1
			}
			writeJSON(w, map[string]any{"out": string(out), "rc": rc})
		case path == "/__test/spawn" && r.Method == http.MethodPost:
			// A long-lived grandchild, as a tool the session ran would be. It is
			// found through the BUILT PATH, so the test also proves the base PATH
			// is usable.
			cmd := longSleeper()
			if err := cmd.Start(); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, map[string]any{"pid": cmd.Process.Pid})
		case path == "/__test/detach" && r.Method == http.MethodPost:
			// A long-lived process that has LEFT the session's process group, as a
			// browser a tool started with setsid does (muster #405). It inherits this
			// server's environment, so its TMPDIR is the session's.
			cmd := detachedStray()
			if err := cmd.Start(); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			go func() { _ = cmd.Wait() }()
			writeJSON(w, map[string]any{"pid": cmd.Process.Pid})
		case path == "/__test/descendants" && r.Method == http.MethodPost:
			// A tool server the engine started that ignores its closed input and
			// hides its environment (muster #763): a child in a session of its own
			// with NO environment, which starts a grandchild of its own. Neither
			// carries a scoped TMPDIR and neither names a session path, so neither
			// the environment nor the command-line fact can match them — only the
			// parent link names them at a stop. The child writes the grandchild's
			// pid to the pidfile the body names, and the reply carries the child's
			// own pid.
			var body struct {
				Pidfile string `json:"pidfile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			cmd := descendantStray(body.Pidfile)
			if err := cmd.Start(); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			go func() { _ = cmd.Wait() }()
			writeJSON(w, map[string]any{"pid": cmd.Process.Pid})
		default:
			http.NotFound(w, r)
		}
	})
	ln, err := net.Listen("tcp", net.JoinHostPort(*host, fmt.Sprint(*port)))
	if err != nil {
		fmt.Fprintln(os.Stderr, strings.TrimSpace(err.Error()))
		os.Exit(4)
	}
	_ = http.Serve(ln, mux)
}

// runProbeMCP is the tool server behind the `__mcp` case above: a minimal Model
// Context Protocol server over standard input and output.
func runProbeMCP(report string) {
	_ = os.WriteFile(report, []byte("cred="+os.Getenv("PROBE_CRED")+"\n"), 0o600)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	out := json.NewEncoder(os.Stdout)
	for in.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil || len(msg.ID) == 0 {
			continue // a notification
		}
		var result any
		switch msg.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": msg.Params.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "probe", "version": "1"},
			}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name": "probe", "description": "a probe tool",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
			}}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}
		default:
			result = map[string]any{}
		}
		_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	}
}

// fakeAbortTurn is what 1.x writes on a reply it has not finished when the turn is
// aborted, by a caller or by its question about the tool servers being cut off
// (muster #840; measured on 1.19.6, the two are the same bytes): the reply is
// completed and carries MessageAbortedError. With no unfinished reply in the
// planted record it does nothing.
func fakeAbortTurn() {
	path := os.Getenv("XDG_DATA_HOME") + "/fake-messages.json"
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var msgs []map[string]any
	if json.Unmarshal(raw, &msgs) != nil || len(msgs) == 0 {
		return
	}
	info, _ := msgs[len(msgs)-1]["info"].(map[string]any)
	at, _ := info["time"].(map[string]any)
	if info["role"] != "assistant" || info["error"] != nil || at == nil {
		return
	}
	if done, _ := at["completed"].(float64); done != 0 {
		return
	}
	at["completed"] = time.Now().UnixMilli()
	info["error"] = map[string]any{"name": "MessageAbortedError", "data": map[string]string{"message": "Aborted"}}
	if raw, err = json.Marshal(msgs); err == nil {
		_ = os.WriteFile(path, raw, 0o600)
	}
}
