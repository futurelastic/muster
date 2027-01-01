// Package toolserver parses the operator tool-server settings a runtime exposes
// (opencode.mcp and codex.mcp). It owns the refusal rules shared by both drivers:
// an allowlist of keys per kind, {env:NAME} references only, a selector of
// runtime, agent and permission mode, and checks before a process exists.
package toolserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// ServerNameRe is what a server may be called.
var ServerNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

var (
	envRefRe     = regexp.MustCompile(`^\{env:([A-Za-z_][A-Za-z0-9_]*)\}$`)
	headerRefRe  = regexp.MustCompile(`^(?:[A-Za-z][A-Za-z0-9-]{0,31} )?\{env:([A-Za-z_][A-Za-z0-9_]*)\}$`)
	headerNameRe = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_` + "`" + `|~-]+$`)
)

const (
	ModeDefault = "default"
	ModeBypass  = fleet.PermissionModeBypass
)

// Options are what differs between the drivers' settings.
type Options struct {
	Setting      string
	Runtime      fleet.RuntimeId
	Markers      bool
	MaxTimeoutMs int
	Owned        func(string) bool
	CheckName    func(string) error
}

// Scope is sessionenv's scope plus the permission modes the server applies to.
type Scope struct {
	sessionenv.Scope
	PermissionModes []string
}

// Matches reports whether a session falls inside the selector. auto counts as bypass.
func (s Scope) Matches(rt fleet.RuntimeId, spec fleet.SessionSpec) bool {
	if !s.Scope.Matches(rt, spec) {
		return false
	}
	mode := ModeDefault
	if spec.PermissionMode == string(fleet.PermissionModeBypass) || spec.PermissionMode == string(fleet.PermissionModeAuto) {
		mode = ModeBypass
	}
	modes := s.PermissionModes
	if len(modes) == 0 {
		modes = []string{ModeDefault}
	}
	for _, m := range modes {
		if m == mode {
			return true
		}
	}
	return false
}

// Server is one validated definition.
type Server struct {
	Name      string
	Local     bool
	Command   []string
	Cwd       string
	Env       map[string]string
	URL       string
	Headers   map[string]string
	TimeoutMs int
	Scope     Scope
	// Creds are the environment variables the definition refers to, sorted.
	Creds []string
}

// Set is the parsed definitions, sorted by name. Zero means none.
type Set struct {
	servers []Server
}

// Len is how many servers are defined.
func (s Set) Len() int { return len(s.servers) }

// Servers are the definitions, in name order.
func (s Set) Servers() []Server { return s.servers }

// Member is one entry of a JSON object, in the order written.
type Member struct {
	Key   string
	Value json.RawMessage
}

// Members reads raw as one JSON object and refuses duplicate keys.
func Members(raw []byte) ([]Member, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("it is not an object")
	}
	var out []Member
	seen := map[string]bool{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := kt.(string)
		if seen[key] {
			return nil, fmt.Errorf("%q appears twice", key)
		}
		seen[key] = true
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, Member{Key: key, Value: v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("there is more after the object")
	}
	return out, nil
}

// Parse reads a tool-server setting object.
func Parse(raw json.RawMessage, opt Options) (Set, error) {
	if opt.MaxTimeoutMs == 0 {
		opt.MaxTimeoutMs = 600000
	}
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return Set{}, nil
	}
	members, err := Members(raw)
	if err != nil {
		return Set{}, fmt.Errorf("%s must be an object of tool servers keyed by name: %w", opt.Setting, err)
	}
	out := Set{servers: make([]Server, 0, len(members))}
	seen := map[string]string{}
	for _, kv := range members {
		s, err := parseServer(kv.Key, kv.Value, opt)
		if err != nil {
			return Set{}, err
		}
		key := strings.ReplaceAll(s.Name, "-", "_")
		if prev, ok := seen[key]; ok {
			return Set{}, fmt.Errorf("%s: %q and %q are the same after - becomes _, so a guard cannot tell them apart", opt.Setting, prev, s.Name)
		}
		seen[key] = s.Name
		out.servers = append(out.servers, s)
	}
	sort.Slice(out.servers, func(i, j int) bool { return out.servers[i].Name < out.servers[j].Name })
	return out, nil
}

var forbiddenKeys = map[string]string{
	"permission": "permissions are set by the service",
	"tools":      "permissions are set by the service",
	"agent":      "agents are set by the operator's agent file",
	"agents":     "agents are set by the operator's agent file",
	"provider":   "providers are set by the service",
	"oauth":      "a tool server's sign-in is not carried by this setting",
	"enabled":    "the service enables a configured server itself; remove a server or narrow its appliesTo to turn it off",
}

var (
	localKeys  = map[string]bool{"type": true, "command": true, "environment": true, "cwd": true, "timeout": true, "appliesTo": true}
	remoteKeys = map[string]bool{"type": true, "url": true, "headers": true, "timeout": true, "appliesTo": true}
)

func parseServer(name string, raw json.RawMessage, opt Options) (Server, error) {
	s := Server{Name: name}
	bad := func(format string, args ...any) (Server, error) {
		return Server{}, fmt.Errorf("%s %q: "+format, append([]any{opt.Setting, name}, args...)...)
	}
	if !ServerNameRe.MatchString(name) {
		return Server{}, fmt.Errorf("%s: %q is not a usable tool server name (1 to 64 letters, digits, - and _; it prefixes the tool names the server offers)", opt.Setting, name)
	}
	if opt.CheckName != nil {
		if err := opt.CheckName(name); err != nil {
			return Server{}, fmt.Errorf("%s %q: %v", opt.Setting, name, err)
		}
	}
	members, err := Members(raw)
	if err != nil {
		return bad("must be a JSON object: %v", err)
	}
	fields := make(map[string]json.RawMessage, len(members))
	for _, kv := range members {
		fields[kv.Key] = kv.Value
	}
	var kind string
	if v, ok := fields["type"]; !ok {
		return bad(`has no "type" ("local" or "remote")`)
	} else if err := json.Unmarshal(v, &kind); err != nil || (kind != "local" && kind != "remote") {
		return bad(`"type" must be "local" or "remote"`)
	}
	s.Local = kind == "local"
	allowed := remoteKeys
	if s.Local {
		allowed = localKeys
	}
	for _, kv := range members {
		if allowed[kv.Key] {
			continue
		}
		if why, ok := forbiddenKeys[kv.Key]; ok {
			return bad("%q is not accepted (%s)", kv.Key, why)
		}
		if localKeys[kv.Key] || remoteKeys[kv.Key] {
			return bad("%q is not a key of a %s server", kv.Key, kind)
		}
		return bad("%q is not a key this setting accepts (a %s server takes %s)", kv.Key, kind, acceptedKeys(allowed))
	}
	if s.Local {
		if err := parseLocal(&s, fields, opt, bad); err != nil {
			return Server{}, err
		}
	} else if err := parseRemote(&s, fields, opt, bad); err != nil {
		return Server{}, err
	}
	if v, ok := fields["timeout"]; ok {
		var n float64
		if err := json.Unmarshal(v, &n); err != nil || n != float64(int(n)) || n < 1 || n > float64(opt.MaxTimeoutMs) {
			return bad(`"timeout" must be a whole number of milliseconds from 1 to %d`, opt.MaxTimeoutMs)
		}
		s.TimeoutMs = int(n)
	}
	if v, ok := fields["appliesTo"]; ok {
		scope, err := parseScope(v, opt)
		if err != nil {
			return bad("appliesTo: %v", err)
		}
		s.Scope = scope
	}
	seen := map[string]bool{}
	for _, ref := range references(s.Env, s.Headers) {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		if !sessionenv.ValidName(ref) {
			return bad("refers to %q, which is not a usable variable name", ref)
		}
		if opt.Owned != nil && opt.Owned(ref) {
			return bad("refers to %s, a variable this driver sets for every session", ref)
		}
		s.Creds = append(s.Creds, ref)
	}
	sort.Strings(s.Creds)
	return s, nil
}

func acceptedKeys(m map[string]bool) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		keys[i] = `"` + k + `"`
	}
	return strings.Join(keys, ", ")
}

func plainText(field, v string) error {
	switch {
	case strings.Contains(v, "{file:"):
		return fmt.Errorf("%s uses {file:...}, which reads a file outside the machine's sessionEnv; a credential reaches a tool server only as {env:NAME} in environment or headers", field)
	case strings.Contains(v, "{env:"):
		return fmt.Errorf("%s uses {env:...}, which would put the value on a command line or in a url; a credential goes in environment or headers", field)
	}
	return nil
}

func parseLocal(s *Server, fields map[string]json.RawMessage, opt Options, bad func(string, ...any) (Server, error)) error {
	rawCmd, ok := fields["command"]
	if !ok {
		_, err := bad(`a local server needs a "command"`)
		return err
	}
	if err := json.Unmarshal(rawCmd, &s.Command); err != nil || len(s.Command) == 0 {
		_, err := bad(`"command" must be a non-empty array of strings`)
		return err
	}
	if !filepath.IsAbs(s.Command[0]) {
		_, err := bad(`"command"[0] must be the absolute path of the executable (the service's own PATH is not the session's)`)
		return err
	}
	for i, a := range s.Command {
		if err := plainText(fmt.Sprintf(`"command"[%d]`, i), a); err != nil {
			_, e := bad("%v", err)
			return e
		}
	}
	if v, ok := fields["cwd"]; ok {
		if err := json.Unmarshal(v, &s.Cwd); err != nil || !filepath.IsAbs(s.Cwd) {
			_, e := bad(`"cwd" must be an absolute path`)
			return e
		}
		if err := plainText(`"cwd"`, s.Cwd); err != nil {
			_, e := bad("%v", err)
			return e
		}
	}
	if v, ok := fields["environment"]; ok {
		m, err := stringObject(v)
		if err != nil {
			_, e := bad(`"environment" must be an object of strings: %v`, err)
			return e
		}
		for k, val := range m {
			if !sessionenv.ValidName(k) {
				_, e := bad(`"environment" names %q, which is not a usable variable name`, k)
				return e
			}
			if err := credentialSlot(`"environment"`, k, val, envRefRe); err != nil {
				_, e := bad("%v", err)
				return e
			}
		}
		s.Env = m
	}
	return nil
}

func parseRemote(s *Server, fields map[string]json.RawMessage, opt Options, bad func(string, ...any) (Server, error)) error {
	rawURL, ok := fields["url"]
	if !ok {
		_, err := bad(`a remote server needs a "url"`)
		return err
	}
	if err := json.Unmarshal(rawURL, &s.URL); err != nil || s.URL == "" {
		_, e := bad(`"url" must be a string`)
		return e
	}
	if err := plainText(`"url"`, s.URL); err != nil {
		_, e := bad("%v", err)
		return e
	}
	u, err := url.Parse(s.URL)
	if err != nil || u.Host == "" {
		_, e := bad(`"url" is not a usable address`)
		return e
	}
	switch {
	case u.User != nil:
		_, e := bad(`"url" carries a user name or password; a credential goes in headers as {env:NAME}`)
		return e
	case u.RawQuery != "" || u.ForceQuery:
		_, e := bad(`"url" carries a query string, which can hold a credential; a credential goes in headers as {env:NAME}`)
		return e
	case u.Fragment != "":
		_, e := bad(`"url" carries a fragment`)
		return e
	case u.Scheme == "https":
	case u.Scheme == "http" && isLoopbackHost(u.Hostname()):
	default:
		_, e := bad(`"url" must be https (plain http only to a loopback address)`)
		return e
	}
	if v, ok := fields["headers"]; ok {
		m, err := stringObject(v)
		if err != nil {
			_, e := bad(`"headers" must be an object of strings: %v`, err)
			return e
		}
		for k, val := range m {
			if !headerNameRe.MatchString(k) {
				_, e := bad(`"headers" names %q, which is not a header field name`, k)
				return e
			}
			if err := credentialSlot(`"headers"`, k, val, headerRefRe); err != nil {
				_, e := bad("%v", err)
				return e
			}
		}
		s.Headers = m
	}
	return nil
}

func credentialSlot(field, key, value string, form *regexp.Regexp) error {
	if strings.Contains(value, "{file:") {
		return fmt.Errorf("%s %q uses {file:...}, which reads a file outside the machine's sessionEnv; use {env:NAME}", field, key)
	}
	if !form.MatchString(value) {
		return fmt.Errorf("%s %q is not a reference: a value here is {env:NAME} (a header may add a scheme before it, `Bearer {env:NAME}`), "+
			"so a credential is never written into this setting; the machine's sessionEnv supplies it", field, key)
	}
	return nil
}

func references(env, headers map[string]string) []string {
	var out []string
	add := func(m map[string]string, form *regexp.Regexp) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if g := form.FindStringSubmatch(m[k]); g != nil {
				out = append(out, g[1])
			}
		}
	}
	add(env, envRefRe)
	add(headers, headerRefRe)
	return out
}

func stringObject(raw json.RawMessage) (map[string]string, error) {
	members, err := Members(raw)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(members))
	for _, kv := range members {
		var v string
		if err := json.Unmarshal(kv.Value, &v); err != nil {
			return nil, fmt.Errorf("the value of %q is not a string", kv.Key)
		}
		out[kv.Key] = v
	}
	return out, nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseScope(raw json.RawMessage, opt Options) (Scope, error) {
	var s Scope
	members, err := Members(raw)
	if err != nil {
		return s, fmt.Errorf("must be a JSON object: %v", err)
	}
	for _, kv := range members {
		var list []string
		if err := json.Unmarshal(kv.Value, &list); err != nil {
			return s, fmt.Errorf("%q must be an array of strings", kv.Key)
		}
		for _, v := range list {
			if strings.TrimSpace(v) == "" {
				return s, fmt.Errorf("%q has an empty entry", kv.Key)
			}
		}
		switch kv.Key {
		case "runtimes":
			s.Runtimes = list
		case "agents":
			s.Agents = list
		case "markers":
			if !opt.Markers {
				return s, errors.New(`"markers" is not accepted here; use "agents" or "runtimes"`)
			}
			s.Markers = list
		case "permissionModes":
			for _, m := range list {
				if m != ModeDefault && m != ModeBypass {
					return s, fmt.Errorf(`"permissionModes" entry %q is not "default" or "bypass"`, m)
				}
			}
			s.PermissionModes = list
		default:
			return s, fmt.Errorf("%q is not a key of appliesTo (runtimes, agents, markers, permissionModes)", kv.Key)
		}
	}
	if len(s.Runtimes) > 0 {
		reaches := false
		for _, r := range s.Runtimes {
			if r == string(opt.Runtime) {
				reaches = true
			}
		}
		if !reaches {
			return s, fmt.Errorf(`"runtimes" does not name %q, so the server could never apply to a session here`, string(opt.Runtime))
		}
	}
	return s, nil
}

// Check judges the part of a definition that needs the session: the credential is
// supplied, not by the caller, is at least eight bytes, and a local executable is
// readable and executable.
func (s Server) Check(callerEnv, env map[string]string, fold func(string) string) error {
	for _, name := range s.Creds {
		if callerSupplies(callerEnv, name, fold) {
			return fmt.Errorf("the create supplies %s, which the server's definition takes from the machine's sessionEnv; omit it from the request", name)
		}
		v, ok := env[name]
		if !ok {
			return fmt.Errorf("it needs %s in the session's environment, and none of this machine's sessionEnv entries supplies it to this session", name)
		}
		if len([]byte(v)) < 8 {
			return fmt.Errorf("the value of %s in the session's environment is shorter than 8 bytes, which the journal cannot mask safely", name)
		}
	}
	if s.Local {
		if _, err := ProgramProblem(s.Command[0]); err != nil {
			return err
		}
	}
	return nil
}

// ProgramProblem judges a local server's program without starting it: it exists,
// is a regular file and is executable. It returns the fixed reason and the text a
// create uses for the refusal, and "" and nil when the program can be run.
func ProgramProblem(path string) (fleet.ToolServerReason, error) {
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return fleet.ReasonToolServerProgramMissing, fmt.Errorf("its executable cannot be read: %v", errors.Unwrap(err))
	case !info.Mode().IsRegular():
		return fleet.ReasonToolServerProgramNotExecutable, errors.New("its executable is not a regular file")
	case runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0:
		return fleet.ReasonToolServerProgramNotExecutable, errors.New("its executable is not executable")
	}
	return "", nil
}

func callerSupplies(env map[string]string, name string, fold func(string) string) bool {
	if fold == nil {
		fold = func(s string) string { return s }
	}
	for k := range env {
		if fold(k) == fold(name) {
			return true
		}
	}
	return false
}

// Judgement is what the operator's setting says about one named server.
type Judgement int

const (
	// JudgedGiven: the server is configured and its selector includes the session.
	JudgedGiven Judgement = iota
	// JudgedNotConfigured: no server of that name is configured on this machine.
	JudgedNotConfigured
	// JudgedOutsideSelector: a server of that name is configured, and its
	// selector does not include this session.
	JudgedOutsideSelector
)

// Judge says whether a named server is given to the session, not configured on
// this machine, or configured and outside its selector. chosen are the names the
// selectors picked for the session; all are every configured name.
func Judge(name string, chosen, all []string) Judgement {
	for _, n := range chosen {
		if n == name {
			return JudgedGiven
		}
	}
	for _, n := range all {
		if n == name {
			return JudgedOutsideSelector
		}
	}
	return JudgedNotConfigured
}

// CheckNamed refuses a definition naming a server this session is not given.
func CheckNamed(names, chosen, all []string) error {
	for _, name := range names {
		switch Judge(name, chosen, all) {
		case JudgedGiven:
		case JudgedNotConfigured:
			return fmt.Errorf("agentSpec.mcpServers names %q, which this machine's operator has not configured", name)
		default:
			return fmt.Errorf("agentSpec.mcpServers names %q, whose appliesTo selector does not include this session "+
				"(its runtime, agent, marker or permission mode)", name)
		}
	}
	return nil
}
