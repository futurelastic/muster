package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
)

// Tool permissions (muster #283).
//
// opencode asks before it runs a tool the configuration does not already allow,
// and a session nobody is watching then stops at the ask for ever. This driver
// answers that in two separate halves, and keeps them apart on purpose.
//
// # Pre-approval: the send-gated bypass, as on the terminal runtime
//
// `permissionMode: "bypass"` pre-approves every tool in the session, and a
// caller needs the `send` grant to ask for it: the service requires it on the
// create and on a revive, exactly as for the terminal runtime's own bypass
// (muster #655). The driver adds no rule of its own about it — a create that
// also names a sandbox is configured from that plan (below), and one that names
// none is configured unconfined, with the outside of its working directory not
// asked about either. An operator who wants a stricter rule says so with the
// machine's `createPolicy` (`access`, `sandbox`), which the service applies to
// both runtimes alike. Shared mode alone still refuses it: one runtime serves
// every session there, so the posture could not belong to one of them.
//
// The posture reaches the runtime through the session's OWN configuration —
// opencode.json under that session's XDG_CONFIG_HOME, which is inside the
// per-session directory env.go builds — and `--pure` on its command line, which
// keeps the USER's plugins out but NOT a plugin the project it is started in
// names (muster #692: measured on the supported 1.19.x line, a project's plugin
// runs under --pure just the same). Neither is ever taken from a machine-wide
// file another session would also read: the environment is built, so the user's
// config is not in it.
//
// # Auto: pre-approval with a guard (muster #656)
//
// `permissionMode: "auto"` asks nothing, exactly as bypass does, and writes the
// same permission block and outside-directory rules. What differs is what stands
// in for the asking: the session's agent definition names at least one of the
// operator's plugins (operatorplugins.go), which sees every tool call and may
// deny it with a reason. So an auto session is started WITHOUT --pure, which
// would keep that plugin out, and it is otherwise the command line of an ordinary
// session. It is refused, never started as bypass, where no guard can be attached:
// no definition naming a plugin, none configured on this machine, or shared mode.
// It is also refused where every named plugin loaded and none has a hook that
// runs before a tool call (operatorplugins.go): such a session would be checked
// by nothing. On the 2.x line, where the hook is not asked about everything that
// runs, it is further started without those things and refused where the runtime
// does not show that (autoguard2x.go, muster #798). A relaunch and a revive are
// judged the same way again. Whether a hook's rules are any good is the
// operator's choice of what to list.
//
// # A path outside the working directory (muster #298)
//
// The three families above are not the only thing a bypass session is asked
// about. A tool that names a path outside the working directory directly — a
// read, a write, a listing — raises a separate `external_directory` ask, and an
// unattended session parks on it until somebody interrupts it. Under a sandbox
// the ask protects nothing: the sandbox is the boundary, and the same path
// reached through a shell is refused by the sandbox and the turn goes on. So a
// confined bypass session's configuration answers that question in advance, from
// the sandbox plan it is already running under: the paths the sandbox itself
// opens (read, write, the session's own directory and its package cache) are
// allowed, and everything else is denied. A deny is an error the model can read,
// not an ask, so the turn never parks. An unconfined bypass session has no plan
// to derive from, so its configuration allows the outside directory too: the
// `send`-gated grant is the boundary, exactly as it is for the terminal
// runtime's bypass (muster #655). Without bypass, the tool posture and the plan's
// rules are not written; a 2.x session that is not pre-approved carries only its
// outside-directory rule (muster #709), and a parked ask is still a blocked
// session, as below.
//
// Two properties of the runtime's matching are load-bearing, and the entry is
// built around them rather than left to map ordering:
//
//   - The LAST matching rule wins. The catch-all deny must come first and the
//     allows after it; written the other way round, it would deny the paths it
//     just allowed. externalDirectoryRules keeps the order explicit.
//   - A rule is a glob where `*` crosses directory separators and `?` is any one
//     character. The runtime asks about `<parent directory>/*`, so allowing
//     `<root>/*` covers everything beneath root and not root's siblings. A root
//     containing either metacharacter would match more than it names, so it is
//     left out: a deny that is too narrow is a readable error, an allow that is
//     too wide is not a boundary at all.
//
// # A parked ask reads as blocked, never as busy
//
// A session can still park on an ask the configuration did not cover (a tool
// outside the three it names, or a project file in the working directory that
// sets its own rules). The status endpoint calls such a session `busy` — its turn
// has not ended — so a supervisor reading only status would wait for a turn that
// never will. GET /permission lists what the runtime is waiting to be told;
// readState consults it whenever the status is busy and, finding an ask for this
// session, reports `waiting_input` with a `tool-permission` prompt. The prompt
// carries the three answers Respond takes (below), and the ask's own id as its
// nonce.
//
// A failed read of that list is not "nothing pending" (§5.7): the state stays
// `working` and its evidence says the question could not be asked.
//
// # Answering an ask (muster #296)
//
// Respond answers the ask a session is parked on through the runtime's own
// permission-reply endpoint, with one of three replies the prompt's options name
// in order: 1 "Allow once", 2 "Allow always", 3 "Reject". "Always" is the
// runtime's own meaning of it — the patterns the ask offers are approved for the
// rest of that session — and is never narrowed or widened here.
//
// What is refused, and why each is a refusal and not a guess:
//
//   - No choice (0). On a menu that is "accept whatever is highlighted"; this
//     prompt highlights nothing, and the one default a driver could pick is to run
//     a tool nobody read. An unattended caller must name its answer.
//   - Cancel. Dismissing the ask is rejecting it, and rejecting is a decision the
//     caller makes by naming option 3, not one inferred from a dismissal.
//   - Choices and Text. The ask is single-choice with no free-text row.
//   - A nonce that is not the ask now pending. The nonce is the ask's id, which
//     the runtime never reuses, so an answer meant for an ask that has since been
//     resolved can never be applied to the next one. Nothing is sent.
//   - Nothing pending. Answering a session that is not parked is refused, not
//     queued: the runtime has no ask to attach it to.
//
// The reply names the ask by id, so even an answer sent without a nonce lands on
// the ask that was read a moment ago and on no other; what the missing nonce
// loses is the caller's check that it is the one they SHOWED somebody, and the
// receipt says so (the tmux driver's wording, §5.6).
//
// A runtime "question" (its structured ask-the-user surface, a different list
// from permissions) is not mapped onto this shape. A session parked on one is
// answered `unsupported` with the reason, never a guessed choice.

// permissionConfigRel is where the runtime reads the session's own configuration,
// relative to the session directory.
var permissionConfigRel = filepath.Join("xdg", "config", "opencode", "opencode.json")

// runtimeDataRel is the 2.x runtime's own data directory, relative to a session's
// directory: the environment points XDG_DATA_HOME at <dir>/xdg/data (env_unix.go,
// scopedEnv) and the runtime appends its own name.
var runtimeDataRel = filepath.Join("xdg", "data", "opencode")

// runtimeOutputSubdirs are the directories under runtimeDataRel where the 2.x
// runtime saves a tool result too large to show inline and reads it back itself
// (muster #725). A read of a saved result names a path outside the session's
// working directory, so the catch-all ask #709 writes would park the session on
// its own output; these two are allowed after it. They are the only part of the
// data directory that is: the directory itself also holds the session's
// credentials and its conversation database, which stay behind the ask.
var runtimeOutputSubdirs = []string{"shell", "tool-output"}

// pureFlag keeps the USER's plugins out of a pre-approved session: a plugin
// loaded from the user's own package list would run with every tool already
// approved. It does NOT keep a project's own plugins out on the 1.x line (muster
// #692: measured on the supported 1.19.x runtime, a plugin the project the
// session is started in names runs under --pure just the same).
const pureFlag = "--pure"

// bypassPermissions is the posture a bypass session is configured with: what the
// runtime asks about by default, allowed. It is what writeSessionConfig writes
// into the session's own config (below). It is never sent in a create body: on the
// 2.x line a create sends NO rule list (muster #697, docs/adr/575 section 2, the
// #575 ruling's option A) — the rules that are in force are the ones the
// session's own configuration resolves, because an allow in the create body beats
// an agent's deny and would turn an operator's deny into an allow.
//
// Three tool families are allowed whole. `read` is not: the runtime already allows
// a read and asks only for a file named `*.env` or `*.env.*`, one in the working
// directory included, so only those two patterns are answered (muster #882). The
// narrow shape is also what survives a project's own `read` rules on the 1.x line:
// the runtime merges its map with this one, where a plain "allow" would be
// replaced by it and the ask would return. A deny the project or an agent writes
// still wins. A path outside the working directory stays `external_directory`'s to
// decide.
//
// `doom_loop` is what the 1.x line asks when one model answer holds the same call
// three times over (muster #966, measured on 1.19.6). It is allowed, not denied:
// a deny ends the whole turn as failed and the model is never given the error. The
// question only ever covered the calls of one answer: the same call repeated
// answer after answer runs without it.
var bypassPermissions = map[string]any{
	"edit":      "allow",
	"bash":      "allow",
	"webfetch":  "allow",
	"read":      map[string]string{"*.env": "allow", "*.env.*": "allow"},
	"doom_loop": "allow",
}

// bypassArgs are the command-line arguments a 1.x bypass session's server is
// started with, beyond the ones every session gets.
func bypassArgs() []string { return []string{pureFlag} }

// disableProjectConfigEnv is how the 2.x line keeps a pre-approved session free
// of the project's own configuration (docs/adr/575): 2.x has no --pure flag, so a
// bypass session there is started with the project config disabled instead. The
// runtime reads this variable as `config.project` being off, which stops it
// loading a project's `opencode.json` — and with it any plugin or agent the
// project names — while the session's own configuration (its permission posture
// and the readiness marker) is still read. It is an environment variable rather
// than an argument because 2.x decides this at startup from its environment.
const disableProjectConfigEnv = "OPENCODE_DISABLE_PROJECT_CONFIG"

// disableProjectConfigFirstEnv is the name 2.6.6 reads before
// disableProjectConfigEnv (muster #886, measured): it falls back to the other one
// only when this one is not set at all, so an empty value or `0` here turns the
// project's configuration back on. The driver therefore sets both, over whatever
// the session's environment holds.
const disableProjectConfigFirstEnv = "OPENCODE_CONFIG_PROJECT_DISABLE"

// bypassSessionArgs are the extra command-line arguments a pre-approved
// (bypass) session's server is started with on this wire (muster #283): --pure on
// the 1.x line, nothing on the 2.x line, which has no such flag and gets its
// project-config exclusion from bypassSessionEnv instead. Passed on every start —
// a create and a relaunch alike. --pure keeps the user's plugins out but not a
// project's own (muster #692).
func bypassSessionArgs(wire wireProtocol) []string {
	if wire == wire1 {
		return bypassArgs()
	}
	return nil
}

// projectConfigDisabled reports whether a start reads none of the project's own
// configuration: a pre-approved session, bypass or auto (muster #798), on the 2.x
// line. What the runtime then no longer reads and the session still needs, the
// service hands it (projectinstructions.go).
func projectConfigDisabled(preApproved bool, wire wireProtocol) bool {
	return preApproved && wire == wire2
}

// bypassSessionEnv is the environment a pre-approved session's server is started
// with beyond every session's (muster #283): the 2.x line disables the project's
// own configuration in place of 1.x's --pure, so a plugin the project names — or
// an agent or instruction its opencode.json names — cannot load into a session
// whose tools are already approved. Its AGENTS.md is kept out with them, so the
// service gives the runtime copies (muster #778). The 1.x line sets nothing
// here: it has --pure, which keeps the USER's plugins out but, unlike the 2.x
// exclusion, does not keep the project's own plugins out (muster #692).
func bypassSessionEnv(wire wireProtocol) map[string]string {
	if wire == wire2 {
		return map[string]string{
			envKey(disableProjectConfigEnv):      "1",
			envKey(disableProjectConfigFirstEnv): "1",
		}
	}
	return nil
}

// externalDirectoryRule is one pattern of the `external_directory` permission and
// the action taken for a path it matches.
type externalDirectoryRule struct {
	pattern, action string
}

// externalDirectoryRules is the ordered rule list of the `external_directory`
// permission. It marshals as a JSON object with its keys in slice order — the
// runtime reads an object's entries in the order they are written and lets the
// last match win, so a Go map (keys sorted) would make the result depend on how
// the characters happen to collate.
type externalDirectoryRules []externalDirectoryRule

func (r externalDirectoryRules) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, rule := range r {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(rule.pattern)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(rule.action)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}

// externalDirectoryFor renders the plan as the `external_directory` rules a
// bypass session is configured with: deny everything, then allow each path the
// sandbox opens. Deny comes first because the last matching rule wins.
//
// plan.read already holds every path plan.write holds (planSandboxFor), so one
// list is the whole set the sandbox opens.
func externalDirectoryFor(plan *sandboxPlan) externalDirectoryRules {
	rules := externalDirectoryRules{{pattern: "*", action: "deny"}}
	for _, root := range plan.read {
		if root == "" || root == string(filepath.Separator) || strings.ContainsAny(root, "*?") {
			continue
		}
		rules = append(rules, externalDirectoryRule{
			pattern: strings.TrimRight(root, string(filepath.Separator)) + "/*", action: "allow",
		})
	}
	return rules
}

// configOption adjusts what writeSessionConfig writes beyond the arguments every
// caller has. Variadic so the callers that never needed one are unchanged.
type configOption func(*configExtras)

type configExtras struct {
	// readRoots are directories a session that is not pre-approved may read without
	// asking (muster #509: a definition's knowledge home).
	readRoots []string
	// outsideAskDefault writes a catch-all `external_directory` ask ahead of the read
	// roots (muster #709). The 2.x line, unlike 1.x, ships no default ask for a write
	// outside the working directory, so a session that is not pre-approved has to
	// carry one to keep asking. Only the 2.x wire asks for it; the 1.x file is
	// unchanged, which a test pins.
	outsideAskDefault bool
	// toolServers are the operator's tool servers for this session, rendered, keyed
	// by name (muster #466). They go under `mcp`, a key nothing else here writes.
	toolServers map[string]any
	// plugins are the loaders of the plugins this session's definition names
	// (muster #631), as file URLs, on 1.x.
	plugins []string
	// pluginDirs are the directories of the plugins this session's definition
	// names on 2.x (muster #781): each is listed under `plugins` and allowed by
	// a `plugin.use` policy, which is what keeps a project from removing it.
	pluginDirs []string
	// pluginDirsNoPolicy writes those directories without the policy beside them.
	// A red-arm seam of muster #781: only a test sets it, to show that the
	// policy is what stops a project's configuration removing the guard.
	pluginDirsNoPolicy bool
	// autoGuard writes what a 2.x `auto` session does not run (muster #798):
	// the denies of wire2AutoDenyActions under `permissions`, and automations off.
	autoGuard bool
}

// withToolServers writes the operator's rendered tool servers under `mcp` (muster
// #466). It changes nothing else: the provider keys, the agents, the instructions and
// the permission block are computed as they are without it, which a test pins.
func withToolServers(servers map[string]any) configOption {
	return func(c *configExtras) { c.toolServers = servers }
}

func withPlugins(urls []string) configOption {
	return func(e *configExtras) { e.plugins = urls }
}

// withPluginDirs writes what a 2.x session needs both to load its definition's
// plugins and to keep a project from removing them (muster #781): the
// directories under `plugins`, and a `plugin.use` policy that denies every
// plugin then allows each of those directories. The earliest-loaded policy wins
// on 2.x, so this file outranks the project's (ADR 575).
func withPluginDirs(dirs []string) configOption {
	return func(e *configExtras) { e.pluginDirs = dirs }
}

// withPluginDirsNoPolicy writes the same `plugins` list but no `plugin.use`
// policy beside it. A red-arm seam of muster #781: only a gated integration
// test uses it, to show which arm of the suite the policy holds up.
func withPluginDirsNoPolicy(dirs []string) configOption {
	return func(e *configExtras) { e.pluginDirs, e.pluginDirsNoPolicy = dirs, true }
}

// withAutoGuardDenies turns off, in a 2.x `auto` session's configuration, what
// its guard's hook is not asked about (muster #798, autoguard2x.go).
func withAutoGuardDenies() configOption {
	return func(e *configExtras) { e.autoGuard = true }
}

func withReadRoots(roots ...string) configOption {
	return func(c *configExtras) { c.readRoots = append(c.readRoots, roots...) }
}

// withOutsideAskDefault makes a session that is not pre-approved carry its own ask
// for a path outside the working directory (muster #709). The 2.x line has no such
// default, so without this an unapproved session would write outside its directory
// without asking. The catch-all ask is written ahead of the surrounding narrowings
// — the runtime's own tool-output directories (muster #725) and any named read root
// (muster #509) — so the last-match-wins order lets each still be allowed.
func withOutsideAskDefault() configOption {
	return func(c *configExtras) { c.outsideAskDefault = true }
}

// writeSessionConfig writes the session's own opencode.json under dir. Called
// for a fresh session and again for a relaunch, so the file always matches the
// record and the operator's current settings.
//
// Every session this driver starts gets one: it carries the provider policy
// (provider.go, muster #293) and, for a bypass session only, the tool posture
// (muster #283) and the outside-directory rules derived from plan (muster #298).
// A session that is not pre-approved writes no tool posture, but it DOES carry an
// `external_directory` entry: the 2.x line has no default ask for a write outside
// the working directory (muster #709), so the caller asks for a catch-all ask with
// withOutsideAskDefault, followed by an allow for the runtime's own tool-output
// directories (muster #725) and then any read root it names (muster #509). The 1.x
// line has its own default ask, so nothing is written for it and the file is what
// it always was, which a test pins. The operator's agents (operatoragents.go,
// muster #396) go under `agent`, a key nothing else here writes; none configured
// means no such key, so the file is what it was before they existed. The same holds
// for the operator's instruction files (operatorinstructions.go, muster #504):
// their copies' paths go under `instructions`, a key nothing else here writes. And
// for the operator's tool servers (operatortoolservers.go, muster #466): they go
// under `mcp`, the only key they may write, and never reach the permission block
// above.
func writeSessionConfig(dir string, bypass bool, plan *sandboxPlan, providers providerPolicy, agents operatorAgents, instructions []string, opts ...configOption) error {
	var extras configExtras
	for _, o := range opts {
		o(&extras)
	}
	path := filepath.Join(dir, permissionConfigRel)
	if err := privfs.MkdirAll(filepath.Dir(path)); err != nil {
		return fmt.Errorf("opencode: creating the session's config directory: %w", err)
	}
	cfg := map[string]any{"$schema": "https://opencode.ai/config.json"}
	for k, v := range providers.configKeys() {
		cfg[k] = v
	}
	if len(agents) > 0 {
		cfg["agent"] = agents
	}
	if len(instructions) > 0 {
		cfg["instructions"] = instructions
	}
	if len(extras.toolServers) > 0 {
		cfg["mcp"] = extras.toolServers
	}
	if len(extras.plugins) > 0 {
		cfg["plugin"] = extras.plugins
	}
	if len(extras.pluginDirs) > 0 {
		cfg["plugins"] = extras.pluginDirs
		if !extras.pluginDirsNoPolicy {
			policies := make([]wire2PolicyEntry, 0, len(extras.pluginDirs)+1)
			policies = append(policies, wire2PolicyEntry{Action: "plugin.use", Effect: "deny", Resource: "*"})
			for _, d := range extras.pluginDirs {
				policies = append(policies, wire2PolicyEntry{Action: "plugin.use", Effect: "allow", Resource: d})
			}
			cfg["policies"] = policies
		}
	}
	if extras.autoGuard {
		cfg["permissions"] = wire2AutoDenyRules()
		cfg["automations"] = false
	}
	if bypass {
		perm := make(map[string]any, len(bypassPermissions)+1)
		for k, v := range bypassPermissions {
			perm[k] = v
		}
		if plan != nil {
			perm["external_directory"] = externalDirectoryFor(plan)
		} else {
			// No sandbox was asked for, and nothing is the boundary: a path outside
			// the working directory is not asked about, the same as every other tool
			// is not. Only a caller holding the send grant gets here (muster #655).
			perm["external_directory"] = externalDirectoryRules{{pattern: "*", action: "allow"}}
		}
		cfg["permission"] = perm
	} else if extras.outsideAskDefault || len(extras.readRoots) > 0 {
		// A session that is not pre-approved asks before it touches a path outside
		// its working directory, and parks on the ask. On the 2.x line that ask is
		// not the runtime's own default — there is none (muster #709) — so the
		// catch-all ask is written first and the runtime's last-match-wins order lets
		// the rules after it narrow it. Two narrowings come before a read root:
		// the runtime's own tool-output directories, which it reads back itself and
		// would otherwise park on (muster #725, below), and a definition's knowledge
		// home, named by the caller as somewhere the agent reads (muster #509). On
		// the 1.x line with no outsideAskDefault the catch-all is not written and the
		// runtime's own default ask stays in force; only a read root, if any, narrows
		// it.
		rules := externalDirectoryRules{}
		if extras.outsideAskDefault {
			rules = append(rules, externalDirectoryRule{pattern: "*", action: "ask"})
			// muster #725: the runtime reads a tool result too large to show inline
			// back from its own data directory, and a read of it names a path outside
			// the working directory, so the catch-all ask above parks an ordinary
			// session on its own output. Allow exactly the two directories it saves
			// to and NOT the data directory itself: the session's credentials and its
			// conversation database live there and stay behind the ask. A root with a
			// glob metacharacter is left out, the same as a read root below.
			for _, sub := range runtimeOutputSubdirs {
				root := filepath.Join(dir, runtimeDataRel, sub)
				if root == "" || root == string(filepath.Separator) || strings.ContainsAny(root, "*?") {
					continue
				}
				rules = append(rules, externalDirectoryRule{
					pattern: strings.TrimRight(root, string(filepath.Separator)) + "/*", action: "allow",
				})
			}
		}
		for _, root := range extras.readRoots {
			if root == "" || root == string(filepath.Separator) || strings.ContainsAny(root, "*?") {
				continue
			}
			rules = append(rules, externalDirectoryRule{
				pattern: strings.TrimRight(root, string(filepath.Separator)) + "/*", action: "allow",
			})
		}
		if len(rules) > 0 {
			cfg["permission"] = map[string]any{"external_directory": rules}
		}
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("opencode: encoding the session's config: %w", err)
	}
	if err := privfs.WriteFile(path, append(raw, '\n')); err != nil {
		return fmt.Errorf("opencode: writing the session's config: %w", err)
	}
	return nil
}

// permissionModeAuto is the create-time spelling of the guarded pre-approved
// mode (muster #656): the same word state.permissionMode reports for it.
const permissionModeAuto = string(fleet.PermissionModeAuto)

// preApproved reports whether a session in mode runs its tools without asking:
// bypass, and auto (muster #656), which is that posture with a guard plugin
// attached. Everything that follows from "nothing is asked" goes through here;
// what follows from --pure or from bypass's own word does not.
func preApproved(mode string) bool {
	return mode == fleet.PermissionModeBypass || mode == permissionModeAuto
}

// autoUnavailable is why this machine can attach no guard to a session, so that
// auto cannot be offered here (muster #656). Empty when it can. Shared mode is
// judged by the caller, which refuses bypass for the same reason.
func (d *Driver) autoUnavailable() string {
	if d.plugins.Len() == 0 {
		return "this machine's operator has configured no plugin (opencode.plugins), so there is no guard to attach"
	}
	return ""
}

// createPermissionModes is what this driver declares a create may ask for. auto
// is listed only where a guard can be attached (muster #656); whether a given
// create names one is judged by the create.
func (d *Driver) createPermissionModes() []string {
	modes := []string{string(fleet.PermissionModeDefault)}
	if d.shared == nil && d.autoUnavailable() == "" {
		modes = append(modes, permissionModeAuto)
	}
	return append(modes, fleet.PermissionModeBypass)
}

// permissionModeRefusal is the refusal of a create's permissionMode. No Reason is
// set and no other mode is suggested: a client that fell back to bypass would run
// the session without the guard it asked for.
func (d *Driver) permissionModeRefusal(mode, why string) error {
	return &fleet.Error{
		Kind:    fleet.ErrorUnsupported,
		Message: "create: permissionMode " + fmt.Sprintf("%q", mode) + " is refused: " + why,
		Machine: d.machine,
	}
}

// checkPermissionMode decides whether a create asking for permissionMode may
// proceed. Nil when it did not ask, or asked for the ordinary mode (#329: that
// is what an absent value already is, so nothing changes). A non-nil error is the refusal to return as-is.
//
// Bypass is accepted whether or not a sandbox is named: the `send` grant the
// service required on the create is what decides it, as on the terminal runtime
// (muster #655), and a bypass create with no sandbox that reaches this driver
// already holds it. A sandbox that was named but cannot be enforced is refused
// earlier in Create, with the capability's own reason, so bypass never reaches a
// session that asked to be confined and was not.
func (d *Driver) checkPermissionMode(spec fleet.SessionSpec) error {
	mode := spec.PermissionMode
	if mode == "" || mode == string(fleet.PermissionModeDefault) {
		return nil
	}
	if !preApproved(mode) {
		return d.permissionModeRefusal(mode, "this driver accepts only \"default\", \"auto\" and \"bypass\"")
	}
	if d.shared != nil {
		return d.permissionModeRefusal(mode, "shared mode runs one runtime for every session, so a permission posture cannot be given to one of them")
	}
	if mode != permissionModeAuto {
		return nil
	}
	// muster #656: auto is bypass's posture with a guard. No guard, no auto.
	if why := d.autoUnavailable(); why != "" {
		return d.permissionModeRefusal(mode, why)
	}
	if spec.AgentSpec == nil || len(spec.AgentSpec.Plugins) == 0 {
		return d.permissionModeRefusal(mode, "it asks nothing, so it is given only to a session with a guard: "+
			"send an agentSpec whose plugins name one this machine's operator configured (#656)")
	}
	return nil
}

// Answers an ask takes (muster #296): the prompt's options, in the order a
// caller's 1-based choice indexes them, and the reply each one sends.
var (
	askOptions = []string{"Allow once", "Allow always", "Reject"}
	askReplies = []string{"once", "always", "reject"}
)

// wirePermissionAsk is one entry of GET /permission: a tool the runtime is
// waiting to be told it may run. Only what a supervisor needs is decoded.
type wirePermissionAsk struct {
	ID         string   `json:"id"`
	SessionID  string   `json:"sessionID"`
	Permission string   `json:"permission"`
	Patterns   []string `json:"patterns"`
}

// pendingAsk returns the oldest ask the runtime is holding for session id, or
// nil when the read succeeded and there is none. An error means the question
// could not be asked, which is not the same as "no".
//
// This read is never served from memory: the answer to an ask (answerAsk) must be
// made to the ask that exists now, not to the one a listing saw a moment ago.
func (d *Driver) pendingAsk(ctx context.Context, srv *server, id string) (*wirePermissionAsk, error) {
	var asks []wirePermissionAsk
	if err := d.do(ctx, srv, "GET", "/permission", nil, &asks); err != nil {
		return nil, err
	}
	return askListedFor(asks, id), nil
}

// pendingAskShared is pendingAsk for a state read: the list of asks is read once
// per window and shared (statuscache.go), because a session parked on an ask is
// listed as working and would otherwise cost one read of the list per listing.
func (d *Driver) pendingAskShared(ctx context.Context, srv *server, id string) (*wirePermissionAsk, error) {
	asks, err := d.asksOf(ctx, srv)
	if err != nil {
		return nil, err
	}
	return askListedFor(asks, id), nil
}

// askListedFor picks the oldest ask listed for session id, or nil.
func askListedFor(asks []wirePermissionAsk, id string) *wirePermissionAsk {
	for i := range asks {
		if asks[i].SessionID == id {
			a := asks[i] // a copy: the list may be shared
			return &a
		}
	}
	return nil
}

// askQuestionMax bounds the question text: a pattern is a command line and can be long.
const askQuestionMax = 240

// blockedOnAsk is the state of a session whose turn is stopped on ask.
func blockedOnAsk(ask *wirePermissionAsk) fleet.SessionState {
	q := "the runtime is asking permission to use " + ask.Permission
	if len(ask.Patterns) > 0 {
		q += ": " + strings.Join(ask.Patterns, ", ")
	}
	if r := []rune(q); len(r) > askQuestionMax {
		q = string(r[:askQuestionMax]) + "…"
	}
	st := fleet.ObservedState(fleet.StatusWaitingInput,
		"the runtime holds a tool-permission ask for this session; its turn cannot end until the ask is answered", nil)
	st.WaitingOn = fleet.WaitingPrompt
	st.Prompt = &fleet.SessionPrompt{
		Question: q,
		// What Respond takes, in order (muster #296). No Selected: nothing is
		// highlighted, so there is no default for a bare answer to accept.
		Options: append([]string(nil), askOptions...),
		Kind:    fleet.PromptToolPermission,
		Nonce:   ask.ID,
	}
	return st
}

// withPermission refines a state classify gave a session that is not idle: if the
// runtime is holding an ask for it, the session is blocked, not busy. Any other
// status is returned unchanged.
//
// asked is false when the runtime could not be asked, so a working state says
// nothing about whether the turn is stopped on an ask (stampBusy).
func (d *Driver) withPermission(ctx context.Context, srv *server, id string, st fleet.SessionState) (_ fleet.SessionState, asked bool) {
	if st.Status != fleet.StatusWorking {
		return st, true
	}
	ask, err := d.pendingAskShared(ctx, srv, id)
	if err != nil {
		st.Evidence += " (whether the runtime is waiting on a permission ask could not be read: " + err.Error() + ")"
		return st, false
	}
	if ask == nil {
		return st, true
	}
	blocked := blockedOnAsk(ask)
	blocked.LastTurn = st.LastTurn
	return blocked, true
}

// wireQuestionAsk is one entry of GET /question: a structured question the
// runtime is waiting on. Only the owner is decoded — this driver never answers
// one, it only needs to know that one is the reason a session is parked.
type wireQuestionAsk struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionID"`
}

// pendingQuestion reports whether the runtime holds a question for session id. A
// failed read is "do not know", which the caller treats as no question: the only
// use of the answer is to word a refusal more precisely.
func (d *Driver) pendingQuestion(ctx context.Context, srv *server, id string) bool {
	var qs []wireQuestionAsk
	if err := d.do(ctx, srv, "GET", "/question", nil, &qs); err != nil {
		return false
	}
	for i := range qs {
		if qs[i].SessionID == id {
			return true
		}
	}
	return false
}

// answerAsk applies resp to the ask the runtime is holding for session id.
// Everything that can be decided from the request alone is decided first, so a
// malformed answer costs no round trip and never reaches the runtime.
func (d *Driver) answerAsk(ctx context.Context, srv *server, id string, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	refuse := func(reason string) (fleet.DeliveryReceipt, error) {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, nil
	}
	if err := resp.Validate(); err != nil {
		return refuse(err.Error())
	}
	switch {
	case resp.Cancel:
		return refuse("cancel is not accepted on a tool-permission ask: dismissing it is rejecting it, " +
			"and that is a decision to name. Answer with choice 3 (Reject) if that is what is meant")
	case len(resp.Choices) > 0 || resp.Text != nil:
		return refuse("a tool-permission ask is a single choice with no free-text row: answer it with " +
			"choice (1 Allow once, 2 Allow always, 3 Reject), not choices or text")
	case resp.Choice < 1:
		return refuse("a tool-permission ask highlights nothing, so there is no default to accept: " +
			"answer with choice 1 (Allow once), 2 (Allow always) or 3 (Reject)")
	case resp.Choice > len(askOptions):
		return refuse("no such option on this prompt")
	}

	ask, err := d.pendingAsk(ctx, srv, id)
	if err != nil {
		return fleet.DeliveryReceipt{}, err // an unreadable list is not "nothing pending" (§5.7)
	}
	if ask == nil {
		if d.pendingQuestion(ctx, srv, id) {
			return fleet.DeliveryReceipt{}, &fleet.Error{
				Kind: fleet.ErrorUnsupported,
				Message: "respond: the runtime is holding a structured question for this session, not a " +
					"tool-permission ask. This driver answers tool-permission asks only: a question is never " +
					"mapped onto a guessed choice (§5.6). Interrupt the session to abandon the turn",
				Machine: d.machine,
			}
		}
		return refuse("session is not waiting on a tool-permission ask; nothing was sent")
	}
	if resp.Nonce != "" && resp.Nonce != ask.ID {
		return refuse("the ask changed since it was read; answering now would answer a different " +
			"tool request. Nothing was sent")
	}

	reply := askReplies[resp.Choice-1]
	var applied *bool
	path := "/permission/" + url.PathEscape(ask.ID) + "/reply"
	switch err := d.do(ctx, srv, "POST", path, map[string]string{"reply": reply}, &applied); {
	case err == nil, errors.Is(err, io.EOF):
		// io.EOF: an empty body on a 2xx is the runtime accepting without a verdict.
	case isNotFound(err):
		// Resolved between the read and the reply — by a human at the runtime, by
		// another client, or by the turn being aborted. Refused, not a missing session.
		return refuse("the ask was resolved before this answer arrived; nothing was applied")
	default:
		return fleet.DeliveryReceipt{}, err
	}

	answered := "chose option " + strconv.Itoa(resp.Choice) + " (" + askOptions[resp.Choice-1] + ")"
	if resp.Nonce == "" {
		answered += "; answered without a nonce, so nothing verified the ask had not changed " +
			"since it was read"
	}
	if applied != nil && !*applied {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeUnknown,
			Reason:  answered + "; the runtime reported that it did not process the reply",
		}, nil
	}
	d.endWait(id) // muster #733
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted, Reason: answered}, nil
}
