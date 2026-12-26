//go:build !windows

package acp

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/guardfiles"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
)

// The stand-in agent: this test binary, started under standInName from a folder a
// test made. Its messages have the shape the measured release wrote (1.19.6), and
// it does with the guard what that release does: it loads what the session's
// configuration names, and says nothing when a plugin does not load. A real
// process, so what a test says about processes, environment and files is about
// real ones.

const standInName = "agent-standin"

// What a test writes into a plugin file to choose how it behaves when loaded.
const (
	guardPlugin    = `export default async () => ({"tool.execute.before": async () => {}})`
	brokenPlugin   = `export default async () => { BROKEN`
	watcherPlugin  = `export default async () => ({"tool.execute.after": async () => {}})`
	brokenPluginIs = "BROKEN"
)

// script is what a stand-in does, read from script.json beside it.
type script struct {
	// Version is what `--version` prints and, unless Says is set, what the
	// handshake says.
	Version, Says string
	Name          string
	Protocol      int
	// VersionFails ends `--version` with an error.
	VersionFails bool
	// ExitAt ends the agent when this method arrives, MuteAt never answers it and
	// RefuseAt answers it with an error.
	ExitAt, MuteAt, RefuseAt string
	// StaleReceipt writes another start's nonce.
	StaleReceipt bool
	// NoClose does not declare session/close; Stubborn stays when its input closes.
	NoClose, Stubborn bool
}

// started is one start of the agent, as it saw itself.
type started struct {
	Args   []string
	Env    []string
	Cwd    string
	Config map[string]any
}

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == standInName {
		standIn()
		leave()
	}
	// The service's binary is also its keeper. syscall.Exit, because a race binary
	// waits a second in os.Exit.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case keeper.KeeperArg:
			syscall.Exit(keeper.KeeperMain(os.Stdin, os.Stdout))
		case keeper.KeeperExecArg:
			syscall.Exit(keeper.ExecMain())
		case sandbox.LauncherArg:
			syscall.Exit(sandbox.LauncherMain(os.Args[2:]))
		}
	}
	sandbox.SetLauncher(sandbox.SelfLauncher())
	os.Exit(m.Run())
}

// leave ends a stand-in at once: a binary built with the race detector waits a
// second before an ordinary exit.
func leave() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL) }

func appendLine(path string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(raw, '\n'))
}

func standIn() {
	dir := filepath.Dir(os.Args[0])
	var sc script
	raw, _ := os.ReadFile(filepath.Join(dir, "script.json"))
	_ = json.Unmarshal(raw, &sc)
	if sc.Version == "" {
		sc.Version = "1.19.6"
	}
	if sc.Says == "" {
		sc.Says = sc.Version
	}
	if sc.Name == "" {
		sc.Name = "OpenCode"
	}
	if sc.Protocol == 0 {
		sc.Protocol = 1
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		if sc.VersionFails {
			syscall.Exit(1)
		}
		fmt.Println(sc.Version)
		_ = os.Stdout.Sync()
		syscall.Exit(0)
	}

	start := started{Args: os.Args[1:], Env: os.Environ()}
	start.Cwd, _ = os.Getwd()
	configDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode")
	cfg, _ := os.ReadFile(filepath.Join(configDir, "opencode.json"))
	_ = json.Unmarshal(cfg, &start.Config)
	appendLine(filepath.Join(dir, "starts"), start)

	out := json.NewEncoder(os.Stdout)
	reply := func(id json.RawMessage, result any) {
		_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	refuse := func(id json.RawMessage, text string) {
		_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": text}})
	}
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	sessionID := "ses_" + hex.EncodeToString(id)
	models := []string{"a/one", "a/two"}
	option := func(current string) []any {
		choices := []any{}
		for _, m := range models {
			choices = append(choices, map[string]any{"value": m, "name": m})
		}
		return []any{map[string]any{"id": "model", "name": "Model", "category": "model", "type": "select",
			"currentValue": current, "options": choices}}
	}

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	for in.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
			Error  *rpcError       `json:"error"`
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		appendLine(filepath.Join(dir, "messages"), json.RawMessage(in.Bytes()))
		switch m.Method {
		case sc.ExitAt:
			if m.Method != "" {
				leave()
			}
		case sc.MuteAt:
			if m.Method != "" {
				continue
			}
		case sc.RefuseAt:
			if m.Method != "" {
				refuse(m.ID, "refused: /some/private/path")
				continue
			}
		}
		switch m.Method {
		case "initialize":
			caps := map[string]any{}
			if !sc.NoClose {
				caps["close"] = map[string]any{}
			}
			reply(m.ID, map[string]any{"protocolVersion": sc.Protocol,
				"agentCapabilities": map[string]any{"loadSession": true, "sessionCapabilities": caps},
				"agentInfo":         map[string]any{"name": sc.Name, "version": sc.Says}})
		case "session/new":
			loadGuard(start.Config, sc.StaleReceipt)
			// A request of its own, which the driver offers nothing for.
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "fs/read_text_file",
				"params": map[string]any{"sessionId": sessionID, "path": "x"}})
			reply(m.ID, map[string]any{"sessionId": sessionID, "configOptions": option(models[0])})
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update",
				"params": map[string]any{"sessionId": sessionID, "update": map[string]any{"sessionUpdate": "available_commands_update"}}})
		case "session/set_config_option":
			value, _ := m.Params["value"].(string)
			if !slices.Contains(models, value) {
				refuse(m.ID, "Invalid params: model not found: "+value)
				continue
			}
			reply(m.ID, map[string]any{"configOptions": option(value)})
		case "session/close":
			reply(m.ID, map[string]any{})
		}
	}
	if sc.Stubborn {
		time.Sleep(time.Hour)
	}
}

var (
	loaderImport  = regexp.MustCompile(`(?m)^import \* as plugin from ("(?:[^"\\]|\\.)*");$`)
	loaderReceipt = regexp.MustCompile(`writeFileSync\(("(?:[^"\\]|\\.)*"), ("(?:[^"\\]|\\.)*") \+ `)
)

// loadGuard does with the configured plugins what the agent does: each is loaded,
// and one that does not load is left out without a word. The loader the service
// wrote is read for the plugin it imports and the receipt it writes.
func loadGuard(config map[string]any, stale bool) {
	plugins, _ := config["plugin"].([]any)
	for _, p := range plugins {
		text := func(address string) string {
			u, err := url.Parse(address)
			if err != nil {
				return ""
			}
			raw, _ := os.ReadFile(u.Path)
			return string(raw)
		}
		address, _ := p.(string)
		loader := text(address)
		imported, receipt := loaderImport.FindStringSubmatch(loader), loaderReceipt.FindStringSubmatch(loader)
		if imported == nil || receipt == nil {
			continue
		}
		var module, path, nonce string
		if json.Unmarshal([]byte(imported[1]), &module) != nil || json.Unmarshal([]byte(receipt[1]), &path) != nil ||
			json.Unmarshal([]byte(receipt[2]), &nonce) != nil {
			continue
		}
		plugin := text(module)
		if plugin == "" || strings.Contains(plugin, brokenPluginIs) {
			continue
		}
		if stale {
			nonce = strings.Repeat("0", len(nonce))
		}
		said := " no-guard"
		if strings.Contains(plugin, "tool.execute.before") {
			said = " guard"
		}
		_ = os.WriteFile(path, []byte(nonce+said), 0o600)
	}
}

// rig is one test's machine: the agent's folder, the service's state directory and
// the operator's guard.
type rig struct {
	t                 *testing.T
	agent, state, own string
	log               *strings.Builder
	logMu             chan struct{}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, agent: resolved(t, t.TempDir()), state: resolved(t, t.TempDir()), own: resolved(t, t.TempDir()),
		log: &strings.Builder{}, logMu: make(chan struct{}, 1)}
	self, err := os.Executable()
	must(t, err)
	must(t, os.Symlink(self, r.binary()))
	r.plugin(guardPlugin)
	return r
}

func resolved(t *testing.T, dir string) string {
	t.Helper()
	got, err := filepath.EvalSymlinks(dir)
	must(t, err)
	return got
}

func (r *rig) binary() string { return filepath.Join(r.agent, standInName) }

func (r *rig) guard() guardfiles.Set {
	return guardfiles.Set{Program: filepath.Join(r.own, "guard.js"), Files: []string{filepath.Join(r.own, "rules")}}
}

func (r *rig) plugin(source string) {
	r.t.Helper()
	g := r.guard()
	must(r.t, os.WriteFile(g.Program, []byte(source), 0o600))
	must(r.t, os.WriteFile(g.Files[0], []byte("DENYME"), 0o600))
}

func (r *rig) script(sc script) {
	r.t.Helper()
	raw, err := json.Marshal(sc)
	must(r.t, err)
	must(r.t, os.WriteFile(filepath.Join(r.agent, "script.json"), raw, 0o600))
}

func lines[T any](t *testing.T, path string) []T {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	must(t, err)
	var out []T
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var v T
		must(t, json.Unmarshal([]byte(line), &v))
		out = append(out, v)
	}
	return out
}

func (r *rig) starts() []started { return lines[started](r.t, filepath.Join(r.agent, "starts")) }

// got are the messages the agent was sent, as it read them.
func (r *rig) got() []map[string]any {
	return lines[map[string]any](r.t, filepath.Join(r.agent, "messages"))
}

func (r *rig) methods() (out []string) {
	for _, m := range r.got() {
		if method, ok := m["method"].(string); ok {
			out = append(out, method)
		}
	}
	return out
}

func quick() limits {
	return limits{version: 20 * time.Second, start: 10 * time.Second, receipt: 300 * time.Millisecond,
		closeAsk: 2 * time.Second, relink: 50 * time.Millisecond}
}

func (r *rig) config() Config {
	l := quick()
	return Config{Machine: "testbox", Runtime: fleet.RuntimeId("agent"), Profile: ProfileOpencode, Binary: r.binary(),
		Guard: r.guard(), StateDir: r.state, limits: &l, Logf: func(format string, args ...any) {
			r.logMu <- struct{}{}
			defer func() { <-r.logMu }()
			fmt.Fprintf(r.log, format+"\n", args...)
		}}
}

func (r *rig) logged() string {
	r.logMu <- struct{}{}
	defer func() { <-r.logMu }()
	return r.log.String()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
