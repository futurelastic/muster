package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/toolserver"
)

// Operator tool servers (muster #466).
//
// An isolated session has its own HOME and XDG directories (env.go), so it reads
// no tool-server configuration the service user keeps, and the operator's agent
// file (operatoragents.go, #396) deliberately carries no tool server. A machine's
// operator who wants one tool server in front of every matching session, an
// interactive-card server say, had nowhere to say so. `opencode.mcp` in the file
// FLEET_CONFIG names is that place. The owner's ruling on the issue is the scope:
//
//   - ONLY THE OPERATOR adds one, there. A create still cannot: a per-create
//     `mcpConfig` stays refused on this runtime (ops.go), because starting a session
//     that also starts tool servers is a larger authority than starting a session.
//   - It NEVER WIDENS POLICY. A definition is parsed against an allowlist and
//     written back out by this driver, under the session's own `mcp` key and nowhere
//     else: no permission, provider, agent or tool-posture key can ride it (see
//     "Why it cannot widen" below). The permission posture and the provider policy
//     apply on top, unchanged.
//   - It is SCOPED. Each server carries an `appliesTo` selector shaped like a
//     sessionEnv entry's (runtimes, agents, markers) plus one axis of its own,
//     `permissionModes`. A bypass session (#283) is excluded unless that list names
//     "bypass" explicitly. See ToolServerScope.
//   - CREDENTIALS reach a server only through the machine's sessionEnv path. The
//     definition holds a REFERENCE, `{env:NAME}`, never a value: the runtime expands
//     it from the session's environment when it starts the server. A literal in
//     `environment` or `headers` is refused, so no secret sits in the setting, on a
//     command line or in a log.
//   - Like the operator's agents and instruction files, the declaration is fixed at
//     start (a change is restart-only), and what a session is given is judged again
//     on EVERY create and every relaunch; a running session keeps what it started
//     with. A definition that cannot be used refuses the create `unsupported`, with
//     the reason. It is never skipped: a session meant to have its tool server and
//     silently without it is the failure this exists to prevent.
//
// # Why it cannot widen
//
// The parser accepts a fixed set of keys per kind and refuses every other by name,
// so a definition cannot carry a `permission`, `tools`, `agent`, `provider`, `oauth`
// or `enabled`; the driver writes `enabled: true` itself and `oauth: false` for a
// remote server. What it renders is re-serialised from the parsed fields, never
// copied from the operator's text. writeSessionConfig puts it under `mcp`, a key
// nothing else there writes, so the provider keys, the agents, the instructions and
// the whole bypass `permission` block are computed exactly as before; a test pins
// that the configuration with servers, minus `mcp`, equals the one without.
//
// A tool server's calls are then judged by the posture the session already has,
// like a server a project defines today. A local server is a child of the runtime
// and runs inside the same sandbox launch. A remote server acts outside any sandbox
// by nature, which is why bypass is opt-in per server: naming "bypass" in
// `permissionModes` accepts that.
//
// # Measured against opencode 1.18.3 (the integration test pins it)
//
//   - `GET /mcp?directory=<cwd>` answers `{"<name>": {"status": ...}}` once every
//     server has settled (it waited for the connection attempts: about 0.3 s for a
//     local server, cached after). `connected` is the only status that means the
//     session has the server; a failed one says `failed` plus an `error` that echoes
//     the command, so a refusal here carries the status word and nothing else.
//   - `{env:NAME}` in `environment` is expanded from the runtime's own environment,
//     which is the session's (env.go): the credential arrives through sessionEnv.
//   - The session's opencode.json is the runtime's global level, so a project's own
//     `mcp` entry of the same name wins field by field, as for agents (#396). A
//     project can already define any server and name any variable in the session's
//     environment, so letting it override adds no authority.

// The refusal states. The reasons are written for an operator; none of them quotes
// a header value, an environment value or a runtime error.

// toolServerMaxTimeoutMs bounds a server's connection timeout. Ten minutes is far
// past any real handshake and keeps a typo (a count of milliseconds written in
// seconds, the other way) from making a create wait for a day.
const toolServerMaxTimeoutMs = 600000

// toolServerConnectedStatus is the runtime's word for a server it is using.
const toolServerConnectedStatus = "connected"

// toolServerNameRe is what a server may be called, shared with the codex runtime.
var toolServerNameRe = toolserver.ServerNameRe

// ToolServerScope is the selector of one operator tool server: sessionenv's scope
// (runtimes AND (agents OR markers)) plus the permission modes the server applies
// to. It is the shared selector from internal/toolserver; PermissionModes is the
// bypass axis (auto counts as bypass).
type ToolServerScope = toolserver.Scope

// toolServer is one validated definition.
type toolServer struct {
	name  string
	local bool
	// local
	command []string
	cwd     string
	env     map[string]string // variable -> reference, exactly as written
	// remote
	url     string
	headers map[string]string // header -> value with a reference, exactly as written
	// both
	timeoutMs int
	scope     ToolServerScope
	// creds are the names of the environment variables the definition refers to,
	// sorted: each must reach the session through the machine's sessionEnv.
	creds []string
}

// OperatorToolServers are the operator's definitions, parsed and checked. The zero
// value (and nil) is "none".
type OperatorToolServers struct {
	servers []toolServer // sorted by name
}

// Len is how many servers are defined.
func (o OperatorToolServers) Len() int { return len(o.servers) }

// ParseOperatorToolServers reads the `opencode.mcp` object of the config file. It is
// called at start, by the doctor and by a reload, so the three agree; the error says
// what is wrong in words an operator can act on and never quotes a value. Nil or an
// empty input means no server. The shared parser in internal/toolserver owns every
// rule, so opencode and codex refuse the same shapes in the same words.
func ParseOperatorToolServers(raw json.RawMessage) (OperatorToolServers, error) {
	set, err := toolserver.Parse(raw, toolserver.Options{
		Setting:      "opencode.mcp",
		Runtime:      DefaultRuntime,
		Markers:      true,
		MaxTimeoutMs: toolServerMaxTimeoutMs,
		Owned:        ownedName,
	})
	if err != nil {
		return OperatorToolServers{}, err
	}
	out := OperatorToolServers{servers: make([]toolServer, 0, set.Len())}
	for _, s := range set.Servers() {
		out.servers = append(out.servers, toolServer{
			name:      s.Name,
			local:     s.Local,
			command:   s.Command,
			cwd:       s.Cwd,
			env:       s.Env,
			url:       s.URL,
			headers:   s.Headers,
			timeoutMs: s.TimeoutMs,
			scope:     s.Scope,
			creds:     s.Creds,
		})
	}
	return out, nil
}

// render is the definition as it is written into a session's opencode.json: the
// parsed fields, re-serialised, plus the keys the service sets itself. It never
// carries appliesTo and never anything the operator wrote that was not parsed.
func (s toolServer) render() map[string]any {
	out := map[string]any{"enabled": true}
	if s.local {
		out["type"] = "local"
		out["command"] = s.command
		if s.cwd != "" {
			out["cwd"] = s.cwd
		}
		if len(s.env) > 0 {
			out["environment"] = s.env
		}
	} else {
		out["type"] = "remote"
		out["url"] = s.url
		if len(s.headers) > 0 {
			out["headers"] = s.headers
		}
		// The service never lets the runtime start a sign-in of its own for a
		// remote server: a stored token is a credential this setting does not carry.
		out["oauth"] = false
	}
	if s.timeoutMs > 0 {
		out["timeout"] = s.timeoutMs
	}
	return out
}

// toolServerConfig is what one session start is given: the rendered definitions
// that apply to it, and their names for the status check after the runtime is up.
type toolServerConfig struct {
	servers  []toolServer
	rendered map[string]any
}

func (c toolServerConfig) names() []string {
	out := make([]string, 0, len(c.servers))
	for _, s := range c.servers {
		out = append(out, s.name)
	}
	return out
}

// operatorToolServersFor selects the operator's servers for one session start and
// checks what can be checked before a process exists. Called before any side effect,
// at create and again at relaunch. extra is the session's environment as the
// machine's sessionEnv and the create's own `env` merged it, names folded.
func (d *Driver) operatorToolServersFor(spec fleet.SessionSpec, extra map[string]string) (toolServerConfig, error) {
	var out toolServerConfig
	for _, s := range d.toolServers.servers {
		if !s.scope.Matches(d.runtime, spec) {
			continue
		}
		if err := d.checkToolServer(s, spec, extra); err != nil {
			return toolServerConfig{}, d.toolServerRefusal(s.name, err)
		}
		out.servers = append(out.servers, s)
	}
	if len(out.servers) == 0 {
		return toolServerConfig{}, nil
	}
	out.rendered = make(map[string]any, len(out.servers))
	for _, s := range out.servers {
		out.rendered[s.name] = s.render()
	}
	return out, nil
}

// toolServerRefusal is the refusal for a definition that cannot be used on this
// start. The operator's setting is at fault, not the request, so it is the kind the
// operator's agent file and instruction files answer with.
func (d *Driver) toolServerRefusal(name string, cause error) error {
	return &fleet.Error{
		Kind: fleet.ErrorUnsupported,
		Message: fmt.Sprintf("create: this machine's opencode tool server %q cannot be given to this session: %v; "+
			"an operator must repair that, and retrying this create will not help until they do", name, cause),
		Machine: d.machine,
	}
}

// toolServerTimeout is the answer for a server that was still on its way when
// the wait for it ended. Unlike toolServerRefusal it is not final: a server that
// is only slow to start may make it the next time, so it is unreachable and
// retryable, the kind any step that ran out of its own budget has (muster #764;
// api-http.md §2). A server the runtime settled on as not connected (failed,
// disabled, signed out) is toolServerRefusal's and stays unsupported.
//
// Retryable is for the caller. Nothing here tries again: a restart gives a
// session one relaunch attempt whatever the kind (resumeOne).
func (d *Driver) toolServerTimeout(name, word string, waited time.Duration) error {
	return &fleet.Error{
		Kind:      fleet.ErrorUnreachable,
		Retryable: true,
		Message: fmt.Sprintf("create: this machine's opencode tool server %q was not connected to this session: "+
			"the session's runtime still reports it %s after waiting %s for it (a local server's command must run inside "+
			"the session's sandbox, a remote server's address must answer); a server that was only slow to start may "+
			"connect on a later try, and otherwise an operator must repair it", name, word, waited.Round(100*time.Millisecond)),
		Machine: d.machine,
	}
}

// checkToolServersShared refuses a create on a driver in shared mode when any of the
// operator's servers applies to it. One runtime for every session has no way to give
// one session a tool server another does not get, nor a credential only this session
// has. Refused, unlike the instruction files, which a shared runtime ignores: a
// silently missing tool server is the failure this exists to prevent. Called by
// Create, since a shared-mode create never starts a server of its own.
func (d *Driver) checkToolServersShared(spec fleet.SessionSpec) error {
	for _, s := range d.toolServers.servers {
		if s.scope.Matches(d.runtime, spec) {
			return d.toolServerRefusal(s.name, errors.New("this driver runs in shared mode, which cannot give one session a tool server another does not get"))
		}
	}
	return nil
}

// checkToolServer is the part of the judgement that needs the session.
func (d *Driver) checkToolServer(s toolServer, spec fleet.SessionSpec, extra map[string]string) error {
	for _, name := range s.creds {
		if callerSets(spec.Env, name) {
			// The caller's value would beat a non-required sessionEnv entry; the
			// credential for an operator's server is the machine's own, never a caller's.
			return fmt.Errorf("the create supplies %s, which the server's definition takes from the machine's sessionEnv; omit it from the request", name)
		}
		if _, ok := extra[envKey(name)]; !ok {
			return fmt.Errorf("it needs %s in the session's environment, and none of this machine's sessionEnv entries supplies it to this session", name)
		}
	}
	if s.local {
		info, err := os.Stat(s.command[0])
		switch {
		case err != nil:
			return fmt.Errorf("its executable cannot be read: %v", errors.Unwrap(err))
		case !info.Mode().IsRegular():
			return errors.New("its executable is not a regular file")
		case runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0:
			return errors.New("its executable is not executable")
		}
	}
	return nil
}

// callerSets reports whether a create's env names a variable, the way the platform's
// environment compares names.
func callerSets(env map[string]string, name string) bool {
	for k := range env {
		if envKey(k) == envKey(name) {
			return true
		}
	}
	return false
}

// checkToolServersNetwork refuses a remote server for a session whose sandbox
// allows loopback only: the runtime could never reach it, and the status check
// after the start would report that as a bare "failed".
func (d *Driver) checkToolServersNetwork(cfg toolServerConfig, plan *sandboxPlan) error {
	if plan == nil || plan.network != fleet.SandboxNetworkClosed {
		return nil
	}
	for _, s := range cfg.servers {
		if !s.local {
			return d.toolServerRefusal(s.name, errors.New("it is a remote server and this session's sandbox allows loopback only"))
		}
	}
	return nil
}

// toolServerSettle paces the status check while a server is still on its way:
// how often it asks again, and, on the 1.x line, how many times at most.
const (
	toolServerSettleAttempts = 10
	toolServerSettleWait     = 300 * time.Millisecond
)

// settleClock is the clock and the pause the waits below read, time's own unless a
// test replaced them.
func (d *Driver) settleClock() (func() time.Time, func(time.Duration) <-chan time.Time) {
	now, pause := d.now, d.settlePause
	if now == nil {
		now = time.Now
	}
	if pause == nil {
		pause = time.After
	}
	return now, pause
}

// awaitToolServersListed holds a 2.x start until the runtime lists every tool
// server the session was configured with, so that a session is never handed on
// while one is missing from the runtime altogether (muster #704). Measured on
// 2.6.6 under load: the agents held this start's configuration while GET /mcp
// still listed no server. It waits for the listing only, whatever status a server
// is listed with: checkToolServers judges that. A server that is still not listed
// when the window ends is refused here, by name.
func (d *Driver) awaitToolServersListed(ctx context.Context, srv *server) error {
	if len(srv.toolServers) == 0 {
		return nil
	}
	now, pause := d.settleClock()
	window := readyBudget(ctx)
	giveUpAt := now().Add(window)
	for {
		var status map[string]struct {
			Status string `json:"status"`
		}
		if err := d.do(ctx, srv, "GET", "/mcp", nil, &status); err != nil {
			if isUnreachable(err) || isCtxErr(err) {
				return err
			}
			// An answer that cannot be read is checkToolServers' to judge: it
			// asks again and refuses on it.
			return nil
		}
		missing := ""
		for _, name := range srv.toolServers {
			if _, listed := status[name]; !listed {
				missing = name
				break
			}
		}
		if missing == "" {
			return nil
		}
		if !now().Before(giveUpAt) {
			return d.toolServerTimeout(missing, "not listed", window)
		}
		select {
		case <-pause(toolServerSettleWait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// checkToolServers asks the session's own runtime whether it has connected every
// server this session was configured with. Called once the runtime is up, at create
// and at relaunch: a server whose command cannot run inside the session's sandbox, or
// whose endpoint does not answer, would otherwise show only as a tool the model never
// had. The refusal names the server and the runtime's status word and nothing else:
// the runtime's own error text echoes the command and the address.
func (d *Driver) checkToolServers(ctx context.Context, srv *server, cwd fleet.AbsolutePath) error {
	if srv == nil || len(srv.toolServers) == 0 {
		return nil
	}
	path := "/mcp?directory=" + url.QueryEscape(string(cwd))
	// refuse is the one place the refusal names the server and the runtime's own
	// status word, and nothing else: the runtime's error text echoes the command
	// and the address.
	refuse := func(name, word string) error {
		return d.toolServerRefusal(name, fmt.Errorf("the session's runtime reports it %s, not connected "+
			"(a local server's command must run inside the session's sandbox, a remote server's address must answer)", word))
	}
	// What may still be on its way differs by line.
	//
	// 1.x connects its tool servers before it answers, so a server it does not
	// list is one it will not connect ("not listed" is refused at once), and
	// `pending` is asked about toolServerSettleAttempts times. One still pending
	// then is a time-out like 2.x's (muster #764), not a settled failure.
	//
	// 2.x answers straight away (ADR 575): a folder's configuration is loaded on
	// its first use, so a configured server may not be listed yet, and then reads
	// `pending` until it has connected (muster #704). Both are waited out in ONE
	// window, the budget the start had for the runtime (readyBudget), counted from
	// the first read. One and not one each: they are two stages of the same wait,
	// and the window already takes what the request's deadline can spare for it,
	// so a second would run past the deadline. A server that never gets there is
	// still refused, never skipped. A server listed with any other status has
	// settled on both lines and is refused at once.
	onWire2 := srv.wire == wire2
	now, pause := d.settleClock()
	window := readyBudget(ctx)
	startedAt := now()
	giveUpAt := startedAt.Add(window)
	var status map[string]struct {
		Status string `json:"status"`
	}
	for attempt := 0; ; attempt++ {
		status = nil
		if err := d.do(ctx, srv, "GET", path, nil, &status); err != nil {
			if isUnreachable(err) || isCtxErr(err) {
				// muster #687, ask 3: a runtime that does not answer at all — a
				// transport failure, or the request's own deadline — is returned as
				// it is, retryable, and is NOT turned into a refusal naming a server.
				// The driver cannot tell a tool server that started but never
				// completed its handshake from a runtime that is itself unreachable
				// or wedged: both arrive here as the same unreachable error, with the
				// context error already flattened into its text. Naming a server
				// would be a guess, and it would answer a request that ran out of
				// time as a final refusal (#476), so a client would stop retrying a
				// create a replaced runtime would satisfy. The runtime's own `/mcp`
				// handler is the authority on a server it could not connect: it
				// settles on a status word (`failed`, `pending`) that the loop below
				// turns into a refusal naming the server. A timeout means it has not
				// settled yet, and the answer is to ask again.
				return err
			}
			return d.toolServerRefusal(srv.toolServers[0],
				errors.New("the runtime could not report whether its tool servers connected, and a session is not started on a guess"))
		}
		pending, unlisted := "", ""
		for _, name := range srv.toolServers {
			st, listed := status[name]
			switch {
			case listed && st.Status == toolServerConnectedStatus:
			case listed && st.Status == "pending":
				pending = name
			case !listed && onWire2:
				// Not listed yet on 2.x: the runtime may not have loaded this
				// folder's configuration. Hold the judgement, ask again.
				unlisted = name
			default:
				word := "not listed"
				if listed {
					word = st.Status
				}
				return refuse(name, word)
			}
		}
		if pending == "" && unlisted == "" {
			return nil
		}
		switch {
		case onWire2 && !now().Before(giveUpAt):
			if pending != "" {
				return d.toolServerTimeout(pending, "pending", window)
			}
			return d.toolServerTimeout(unlisted, "not listed", window)
		case !onWire2 && attempt+1 >= toolServerSettleAttempts:
			// The time it took and not a nominal one: a 1.x runtime may hold
			// each answer while it connects.
			return d.toolServerTimeout(pending, "pending", now().Sub(startedAt))
		}
		select {
		case <-pause(toolServerSettleWait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
