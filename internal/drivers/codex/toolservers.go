package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/toolserver"
)

// Operator tool servers on the codex runtime (muster #1038). The setting is
// codex.mcp; the rules shared with opencode.mcp live in internal/toolserver.
// This file selects, checks and renders them into the thread's mcp_servers.

const (
	defaultStartupTimeoutSec = 10
	maxStartupTimeoutSec     = 20
	operatorServerPrefix     = "muster-sessions"
	codexAppsName            = "codex_apps"
)

var operatorServerNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// ParseCodexToolServers reads the codex.mcp object of the config file.
func ParseCodexToolServers(raw json.RawMessage) (toolserver.Set, error) {
	return toolserver.Parse(raw, toolserver.Options{
		Setting:      "codex.mcp",
		Runtime:      DefaultRuntime,
		Markers:      false,
		MaxTimeoutMs: 20000,
		Owned:        reserved,
		CheckName:    checkOperatorServerName,
	})
}

func checkOperatorServerName(name string) error {
	if !operatorServerNameRe.MatchString(name) {
		return errors.New("its name must be 1 to 32 letters, digits, - and _ (Codex prefixes the tool names with it)")
	}
	if strings.Contains(name, "__") {
		return errors.New("a name may not contain __")
	}
	if strings.HasPrefix(name, operatorServerPrefix) {
		return errors.New("a name may not start with muster-sessions, which belongs to the service's messaging tool")
	}
	if name == codexAppsName {
		return errors.New("the name codex_apps belongs to Codex")
	}
	return nil
}

// toolServersStart is what one start gives the thread besides the messaging tool.
type toolServersStart struct {
	servers  []toolserver.Server
	rendered map[string]any // real, credentials resolved
	shown    map[string]any // journal form, credentials masked
	names    []string
	mode     string
	env      map[string]string
}

// selectToolServers chooses and checks the operator servers for one start. spec
// is the create's shape, env the session's environment (caller and machine).
func (d *Driver) selectToolServers(spec fleet.SessionSpec, env map[string]string, mode string, g grants) (toolServersStart, error) {
	var out toolServersStart
	fold := func(s string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(s)
		}
		return s
	}
	lookup := func(name string) (string, bool) {
		if v, ok := env[name]; ok {
			return v, true
		}
		for k, v := range env {
			if fold(k) == fold(name) {
				return v, true
			}
		}
		return "", false
	}
	for _, s := range d.toolServers.Servers() {
		if !s.Scope.Matches(DefaultRuntime, spec) {
			continue
		}
		// Check needs the resolved environment under its own name; build one.
		resolved := make(map[string]string, len(s.Creds))
		for _, name := range s.Creds {
			v, ok := lookup(name)
			if ok {
				resolved[name] = v
			}
		}
		if err := s.Check(spec.Env, resolved, fold); err != nil {
			return toolServersStart{}, d.toolServerRefusal(s.Name, err)
		}
		if s.Local {
			roots := append(append(append([]string{}, g.cwd), g.read...), g.write...)
			exe := s.Command[0]
			if !filepath.IsAbs(exe) {
				exe = filepath.Join(g.cwd, exe)
			}
			if !sandbox.CoversAny(roots, []string{exe}) {
				return toolServersStart{}, d.toolServerRefusal(s.Name, errors.New("its executable is not inside a folder this session may read or write"))
			}
		}
		real, shown, err := renderToolServer(s, resolved, mode)
		if err != nil {
			return toolServersStart{}, d.toolServerRefusal(s.Name, err)
		}
		out.servers = append(out.servers, s)
		out.names = append(out.names, s.Name)
		if out.rendered == nil {
			out.rendered, out.shown = map[string]any{}, map[string]any{}
		}
		out.rendered[s.Name], out.shown[s.Name] = real, shown
	}
	out.mode, out.env = mode, env
	if spec.AgentSpec != nil && len(spec.AgentSpec.McpServers) > 0 {
		all := make([]string, 0, d.toolServers.Len())
		for _, s := range d.toolServers.Servers() {
			all = append(all, s.Name)
		}
		if err := toolserver.CheckNamed(spec.AgentSpec.McpServers, out.names, all); err != nil {
			return toolServersStart{}, d.refuse(fleet.ErrorInvalid, "%v", err)
		}
	}
	return out, nil
}

// withSeatEnv gives local tool servers the seat's HOME and TMPDIR and the session's
// PATH and LANG. Credentials came from the caller's environment, never from these.
func (t toolServersStart) withSeatEnv(dir string) toolServersStart {
	if len(t.servers) == 0 {
		return t
	}
	upd := func(m map[string]any, seat bool) {
		for _, s := range t.servers {
			if !s.Local {
				continue
			}
			entry, _ := m[s.Name].(map[string]any)
			if entry == nil {
				entry = map[string]any{}
				m[s.Name] = entry
			}
			env, _ := entry["env"].(map[string]any)
			if env == nil {
				env = map[string]any{}
				entry["env"] = env
			}
			if seat {
				env["HOME"] = filepath.Join(dir, homeName)
				env["TMPDIR"] = filepath.Join(dir, tmpName)
			}
			env["PATH"] = systemPath()
			if lang := os.Getenv("LANG"); lang != "" {
				env["LANG"] = lang
			}
		}
	}
	upd(t.rendered, true)
	upd(t.shown, false)
	return t
}

// masks are the credential values the journal must never carry.
func (t toolServersStart) masks(env map[string]string) []keeper.Mask {
	var out []keeper.Mask
	for _, s := range t.servers {
		for _, name := range s.Creds {
			if v := env[name]; v != "" {
				out = append(out, keeper.Mask{Name: tokenMask, Value: v})
			}
		}
	}
	return out
}

func approvalModeFor(mode string) string {
	if mode == string(fleet.PermissionModeAuto) || mode == string(fleet.PermissionModeBypass) {
		return "approve"
	}
	return "prompt"
}

func startupTimeoutSec(ms int) int {
	if ms <= 0 {
		return defaultStartupTimeoutSec
	}
	sec := (ms + 999) / 1000
	if sec < 1 {
		sec = 1
	}
	if sec > maxStartupTimeoutSec {
		sec = maxStartupTimeoutSec
	}
	return sec
}

func renderToolServer(s toolserver.Server, env map[string]string, mode string) (real, shown map[string]any, err error) {
	real, shown = map[string]any{}, map[string]any{}
	approval := approvalModeFor(mode)
	for _, m := range []map[string]any{real, shown} {
		m["default_tools_approval_mode"] = approval
		m["startup_timeout_sec"] = startupTimeoutSec(s.TimeoutMs)
	}
	if s.Local {
		args := append([]string{}, s.Command[1:]...)
		for _, m := range []map[string]any{real, shown} {
			m["command"] = s.Command[0]
			if len(args) > 0 {
				m["args"] = args
			}
		}
		if s.Cwd != "" {
			real["cwd"], shown["cwd"] = s.Cwd, s.Cwd
		}
		realEnv, shownEnv := map[string]any{}, map[string]any{}
		for k, v := range s.Env {
			name := envRefName(v)
			realEnv[k] = env[name]
			shownEnv[k] = masked(name)
		}
		// The local server runs in the session's own environment. HOME and TMPDIR
		// are the seat's when the session environment carries them, never the service's.
		if h, ok := env["HOME"]; ok && h != "" {
			realEnv["HOME"], shownEnv["HOME"] = h, h
		}
		if t, ok := env["TMPDIR"]; ok && t != "" {
			realEnv["TMPDIR"], shownEnv["TMPDIR"] = t, t
		}
		if path := os.Getenv("PATH"); path != "" {
			realEnv["PATH"], shownEnv["PATH"] = path, path
		}
		if lang := os.Getenv("LANG"); lang != "" {
			realEnv["LANG"], shownEnv["LANG"] = lang, lang
		}
		if len(realEnv) > 0 {
			real["env"], shown["env"] = realEnv, shownEnv
		}
		return real, shown, nil
	}
	real["url"], shown["url"] = s.URL, s.URL
	if len(s.Headers) > 0 {
		rh, sh := map[string]any{}, map[string]any{}
		for k, v := range s.Headers {
			name := headerRefName(v)
			val, ok := env[name]
			if !ok {
				return nil, nil, fmt.Errorf("it needs %s in the session's environment, and none of this machine's sessionEnv entries supplies it to this session", name)
			}
			rh[k] = expandHeader(v, val)
			sh[k] = expandHeaderMasked(v, name)
		}
		real["http_headers"], shown["http_headers"] = rh, sh
	}
	return real, shown, nil
}

var envNameRe = regexp.MustCompile(`^\{env:([A-Za-z_][A-Za-z0-9_]*)\}$`)
var headerEnvRe = regexp.MustCompile(`^(?:([A-Za-z][A-Za-z0-9-]{0,31}) )?\{env:([A-Za-z_][A-Za-z0-9_]*)\}$`)

func envRefName(v string) string {
	if g := envNameRe.FindStringSubmatch(v); g != nil {
		return g[1]
	}
	return ""
}

func headerRefName(v string) string {
	if g := headerEnvRe.FindStringSubmatch(v); g != nil {
		return g[2]
	}
	return ""
}

func expandHeader(v, val string) string {
	if g := headerEnvRe.FindStringSubmatch(v); g != nil {
		if g[1] != "" {
			return g[1] + " " + val
		}
		return val
	}
	return v
}

func expandHeaderMasked(v, name string) string {
	if g := headerEnvRe.FindStringSubmatch(v); g != nil {
		if g[1] != "" {
			return g[1] + " " + masked(name)
		}
		return masked(name)
	}
	return v
}

// toolServerRefusal is the refusal for an operator's definition that cannot be used.
func (d *Driver) toolServerRefusal(name string, cause error) error {
	return d.refuse(fleet.ErrorUnsupported, "this machine's codex tool server %q cannot be given to this session: %v; "+
		"an operator must repair that, and retrying this create will not help until they do", name, cause)
}
