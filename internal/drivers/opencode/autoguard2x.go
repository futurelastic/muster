package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// `auto` on the 2.x line (muster #798, docs/adr/656).
//
// In `auto` nothing is asked, so the operator's guard stands alone. On 2.6.6 its
// hook is not asked about everything that runs: an HTTP fetch from inside a Code
// Mode script, the shell command a stored automation runs later, and the start
// command of a new worktree (measured, ADR 575). So an `auto` session on 2.x is
// started without those, and the start proves it before it is answered:
//
//   - the project's configuration is disabled, as for bypass, so no project
//     agent can re-allow a tool and no project setting turns automations back on;
//   - the server's own configuration, and the inline one, deny those tools and
//     turn automations off;
//   - every agent the runtime lists folds each of those tools to deny, and the
//     configuration it reports has automations off (proveWire2AutoGuard) — which
//     is what catches an agent of the operator's, or one a session wrote into its
//     own configuration directory, that allows one again;
//   - a named plugin registered a hook that runs before a tool call
//     (wire2GuardEntry), since "active" says a plugin loaded, not that it checks.
//
// Every doubt refuses the start. None of it is done for another mode or for 1.x.

// wire2AutoDenyActions are the actions denied, resource `*`, in an `auto`
// session's configuration on 2.x.
var wire2AutoDenyActions = []string{"execute", "automation_*", "opencode_worktree_create"}

// wire2AutoDeniedTools are the tool names the proof requires every listed agent
// to deny: what those actions cover on 2.6.6, the one 2.x release admitted. The
// gated probe pins the whole list of tools such a session is offered
// (TestV2Plugin_M3_WhatAGuardedAutoSessionIsOffered).
var wire2AutoDeniedTools = []string{
	"execute",
	"automation_create", "automation_delete", "automation_list",
	"automation_pause", "automation_resume", "automation_update",
	"opencode_worktree_create",
}

// wire2ToolHook is the 2.x name of the hook that runs before every tool call and
// can refuse it (ADR 575). 1.x spells it guardHook.
const wire2ToolHook = "execute.before"

// wire2Rule is one entry of a 2.x `permissions` list, in a configuration and in
// what the runtime reports an agent holds.
type wire2Rule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// wire2UniversalResource matches a resource pattern the runtime reads as "every
// resource" (measured on 2.6.6): stars, and optionally the trailing ` *`.
var wire2UniversalResource = regexp.MustCompile(`^\*+(?: \*)?$`)

// wire2ActionDenied reports whether rules deny action outright, as 2.6.6 folds
// them: from {ask}, a rule whose action matches replaces the set of effects when
// its resource is universal and adds to it otherwise, and the action is denied
// only when the set is exactly {deny}. So a deny followed by a narrow allow is
// not a deny. ignoreCase is how the runtime matches on a Windows host.
//
// An error is a rule this driver cannot read, which decides nothing and refuses.
func wire2ActionDenied(rules []json.RawMessage, action string, ignoreCase bool) (bool, error) {
	fold := func(s string) string {
		if ignoreCase {
			return strings.ToLower(s)
		}
		return s
	}
	ask, allow, deny := true, false, false
	for _, raw := range rules {
		var r wire2Rule
		if err := json.Unmarshal(raw, &r); err != nil || r.Action == "" || r.Resource == "" {
			return false, errors.New("a permission rule could not be read")
		}
		if r.Effect != "allow" && r.Effect != "deny" && r.Effect != "ask" {
			return false, errors.New("a permission rule has an effect this driver does not know")
		}
		if !wire2ResourceMatches(fold(r.Action), fold(action)) {
			continue
		}
		if wire2UniversalResource.MatchString(r.Resource) {
			ask, allow, deny = false, false, false
		}
		switch r.Effect {
		case "ask":
			ask = true
		case "allow":
			allow = true
		case "deny":
			deny = true
		}
	}
	return deny && !ask && !allow, nil
}

// mergeInlineAutoGuard appends an `auto` session's denies to the `permissions`
// list of an inline OPENCODE_CONFIG_CONTENT value and sets `automations` false
// in it. The inline configuration is applied after the files', so these are the
// later rules. Every other member is kept as it was written, and the result is
// compacted to one line, as mergeInlinePluginDirs does. A `permissions` that is
// not a list refuses the start, naming the variable and never its value.
func mergeInlineAutoGuard(existing string) (string, error) {
	name := envKey(openCodeConfigContentEnv)
	var members []member
	if trimmed := bytes.TrimSpace([]byte(existing)); len(trimmed) > 0 {
		decoded, err := decodeObject(trimmed)
		if err != nil {
			return "", fmt.Errorf("%s must be one JSON object: %w", name, err)
		}
		members = decoded
	}
	var list []json.RawMessage
	at := memberIndex(members, "permissions")
	if at >= 0 {
		value := bytes.TrimSpace(members[at].value)
		if len(value) == 0 || value[0] != '[' {
			return "", fmt.Errorf("%s: permissions must be a list of rules", name)
		}
		if err := json.Unmarshal(value, &list); err != nil {
			return "", fmt.Errorf("%s: permissions must be a list of rules", name)
		}
	}
	for _, rule := range wire2AutoDenyRules() {
		raw, err := json.Marshal(rule)
		if err != nil {
			return "", fmt.Errorf("%s: permissions cannot be written: %w", name, err)
		}
		list = append(list, raw)
	}
	value, err := json.Marshal(list)
	if err != nil {
		return "", fmt.Errorf("%s: permissions cannot be written: %w", name, err)
	}
	members = setMember(members, at, "permissions", value)
	members = setMember(members, memberIndex(members, "automations"), "automations", json.RawMessage("false"))
	encoded, err := encodeOrderedObject(members)
	if err != nil {
		return "", fmt.Errorf("%s cannot be written: %w", name, err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, encoded); err != nil {
		return "", fmt.Errorf("%s cannot be written: %w", name, err)
	}
	return compact.String(), nil
}

// wire2AutoDenyRules is wire2AutoDenyActions as the rules a configuration lists.
func wire2AutoDenyRules() []wire2Rule {
	rules := make([]wire2Rule, 0, len(wire2AutoDenyActions))
	for _, action := range wire2AutoDenyActions {
		rules = append(rules, wire2Rule{Action: action, Resource: "*", Effect: "deny"})
	}
	return rules
}

// wire2GuardEntry is the entry file of a plugin's directory in an `auto` session
// on 2.x: it loads the copy, keeps everything the plugin exports, and calls its
// `setup` with a context that notes whether a hook before a tool call was
// registered, then writes the receipt a 1.x loader writes (pluginLoader). The
// runtime says a plugin is `active`; only this says it can refuse a call.
//
// A default export with no `setup` function is handed to the runtime as it is,
// with a receipt that claims no hook: whether it loads is the runtime's answer.
// A hook registered after `setup` has returned is not seen, which refuses.
func wire2GuardEntry(copyName, receipt, nonce string) string {
	return "// Written by the service for this start (muster #798).\n" +
		"import * as module from " + jsString("./"+copyName) + ";\n" +
		"import { writeFileSync } from \"node:fs\";\n" +
		"\n" +
		"const plugin = module.default;\n" +
		"const note = (guard) => writeFileSync(" + jsString(receipt) + ", " + jsString(nonce) +
		" + (guard ? " + jsString(receiptGuard) + " : " + jsString(receiptNoGuard) + "), { mode: 0o600 });\n" +
		"const wrapped = plugin !== null && typeof plugin === \"object\" && typeof plugin.setup === \"function\";\n" +
		"if (!wrapped) note(false);\n" +
		"\n" +
		"export default !wrapped ? plugin : {\n" +
		"  ...plugin,\n" +
		"  setup: async (ctx) => {\n" +
		"    let guard = false;\n" +
		"    const hook = (name, ...rest) => {\n" +
		"      const registered = ctx.tool.hook(name, ...rest);\n" +
		"      if (name === " + jsString(wire2ToolHook) + " && typeof rest[0] === \"function\") guard = true;\n" +
		"      return registered;\n" +
		"    };\n" +
		"    const result = await plugin.setup({ ...ctx, tool: { ...ctx.tool, hook } });\n" +
		"    note(guard);\n" +
		"    return result;\n" +
		"  },\n" +
		"};\n"
}

// wire2AutoRefusalNameMax bounds an agent's name in a refusal: it is text from a
// configuration file.
const wire2AutoRefusalNameMax = 64

// proveWire2AutoGuard holds an `auto` session's 2.x start until the runtime
// shows that nothing it leaves unchecked can run: every agent it lists for the
// session's directory denies each of wire2AutoDeniedTools, and its
// configuration has automations off. The configuration this driver wrote says so
// already; this asks what the runtime resolved, which also holds the operator's
// agents and anything a session wrote into its configuration directory.
//
// Every listed agent is judged, not the session's own: a subagent can run as any
// of them. A runtime that did not answer is returned as it is (retryable);
// everything else that falls short is a refusal.
func (d *Driver) proveWire2AutoGuard(ctx context.Context, srv *server, cwd string) error {
	refuse := func(why string) error {
		return d.permissionModeRefusal(permissionModeAuto, why+" (#798)")
	}
	unanswered := func(err error) bool { return isUnreachable(err) || isCtxErr(err) }
	dir := url.QueryEscape(string(wire2Workdir(wire2, fleet.AbsolutePath(cwd))))

	budget := readyBudget(ctx)
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	ticker := time.NewTicker(readyPollInterval)
	defer ticker.Stop()
	var exited <-chan struct{}
	if srv.proc != nil {
		exited = srv.proc.done
	}
	// waited is the answer when the budget, or the caller, ran out before the
	// runtime listed agents that hold this start's configuration.
	waited := func() error {
		if err := ctx.Err(); err != nil {
			return &driver.StepTimeout{Step: stepConfig, Err: err}
		}
		return &driver.StepTimeout{Step: stepConfig, Budget: budget, Err: context.DeadlineExceeded}
	}
	var agents []wireAgent
	for {
		agents = nil
		if err := d.do(cctx, srv, "GET", "/agent?directory="+dir, nil, &agents); err != nil {
			switch {
			case ctx.Err() != nil || cctx.Err() != nil:
				return waited()
			case unanswered(err):
				return err
			}
			return refuse("the runtime's agent list could not be read, so it cannot be shown what the guard is not asked about")
		}
		if len(agents) == 0 {
			return refuse("the runtime lists no agent, so it cannot be shown what the guard is not asked about")
		}
		// A list without this start's marker is not loaded yet, and is never judged.
		loaded := true
		for _, a := range agents {
			loaded = loaded && wire2CarriesMarker(a.Permissions, srv.wireToken)
		}
		if loaded {
			break
		}
		select {
		case <-cctx.Done():
			return waited()
		case <-exited:
			return errExitedBeforeReady
		case <-ticker.C:
		}
	}
	for _, a := range agents {
		for _, tool := range wire2AutoDeniedTools {
			denied, err := wire2ActionDenied(a.Permissions, tool, runtime.GOOS == "windows")
			name := agentLabel(a)
			if r := []rune(name); len(r) > wire2AutoRefusalNameMax {
				name = string(r[:wire2AutoRefusalNameMax]) + "…"
			}
			if err != nil {
				return refuse(fmt.Sprintf("the rules of the agent %q cannot be read: %s", name, err))
			}
			if !denied {
				return refuse(fmt.Sprintf("the agent %q re-allows %q, which the guard cannot check", name, tool))
			}
		}
	}

	var config struct {
		Automations *bool `json:"automations"`
	}
	if err := d.do(ctx, srv, "GET", "/config?directory="+dir, nil, &config); err != nil {
		if unanswered(err) {
			return err
		}
		return refuse("the runtime's configuration could not be read, so it cannot be shown that automations are off")
	}
	if config.Automations == nil || *config.Automations {
		return refuse("the runtime does not have automations turned off, and a stored one runs with nothing checking it")
	}
	return nil
}
