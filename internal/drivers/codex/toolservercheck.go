package codex

import (
	"context"
	"sort"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/toolserver"
)

// Tool server check (muster #1040): the codex runtime answers availability only.
// Whether a named server is given to a session is judged from the operator's
// configured servers and their selectors, with the same rules a create applies
// before anything of the session exists. Reachability is left as not known,
// because Codex's per-server rules (a credential of eight bytes or more, a
// program inside a folder the session may use) need the session's folders, which
// a check does not carry.
//
// The check starts nothing and measures no host: it calls checkDefinitionAccess,
// checkSandboxRequest and the mode table alone, never checkSandbox, mustConfine
// or lookAtHost.

var _ driver.ToolServerChecker = (*Driver)(nil)

// ToolServerCheckMarkers returns every marker named by this machine's tool
// server selectors and sessionEnv entries. The service adds the markers named by
// its create policy rules and asks once per candidate.
func (d *Driver) ToolServerCheckMarkers() []string {
	seen := map[string]bool{}
	add := func(markers []string) {
		for _, m := range markers {
			if m != "" {
				seen[m] = true
			}
		}
	}
	for _, s := range d.toolServers.Servers() {
		add(s.Scope.Markers)
	}
	for _, e := range d.sessionEnv {
		if !e.AppliesTo.ReachesRuntime(DefaultRuntime) {
			continue
		}
		add(e.AppliesTo.Markers)
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// CheckToolServers answers one result per session in sessions, in the same
// order. A session a create would refuse before any process exists (the
// definition's access rule, the sandbox request, or a permission mode this
// runtime does not have) is reported refused; every other session gets one row
// per named server: available yes or no, reachable not known with
// runtime-cannot-tell.
func (d *Driver) CheckToolServers(_ context.Context, sessions []fleet.SessionSpec) []driver.ToolServerCheckResult {
	all := make([]string, 0, d.toolServers.Len())
	for _, s := range d.toolServers.Servers() {
		all = append(all, s.Name)
	}
	out := make([]driver.ToolServerCheckResult, len(sessions))
	for i, spec := range sessions {
		if d.checkRefuses(spec) {
			out[i] = driver.ToolServerCheckResult{Refused: true}
			continue
		}
		if spec.AgentSpec == nil {
			out[i] = driver.ToolServerCheckResult{Rows: []fleet.ToolServerRow{}}
			continue
		}
		chosen := make([]string, 0, len(all))
		for _, s := range d.toolServers.Servers() {
			if s.Scope.Matches(DefaultRuntime, spec) {
				chosen = append(chosen, s.Name)
			}
		}
		rows := make([]fleet.ToolServerRow, 0, len(spec.AgentSpec.McpServers))
		for _, name := range spec.AgentSpec.McpServers {
			row := fleet.ToolServerRow{
				Name:      name,
				Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes},
				Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerRuntimeCannotTell},
			}
			switch toolserver.Judge(name, chosen, all) {
			case toolserver.JudgedNotConfigured:
				row.Available = fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerNotConfigured}
				row.Reachable = fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable}
			case toolserver.JudgedOutsideSelector:
				row.Available = fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerOutsideSelector}
				row.Reachable = fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable}
			}
			rows = append(rows, row)
		}
		out[i] = driver.ToolServerCheckResult{Rows: rows}
	}
	return out
}

// checkRefuses reports whether the create would be refused by the rules the
// check mirrors: the definition's access rule, the sandbox request, and the
// permission mode table. It never looks at the host.
func (d *Driver) checkRefuses(spec fleet.SessionSpec) bool {
	if spec.AgentSpec != nil {
		if err := d.checkDefinitionAccess(spec.AgentSpec, spec.Sandbox); err != nil {
			return true
		}
	}
	if err := d.checkSandboxRequest(spec.Sandbox); err != nil {
		return true
	}
	mode := spec.PermissionMode
	if mode == "" {
		mode = string(fleet.PermissionModeDefault)
	}
	return policies[mode] == ""
}
