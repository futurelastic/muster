package driver

import (
	"context"

	fleet "github.com/futurelastic/muster"
)

// Tool server check (muster #1040): a client asks whether the tool servers an
// agent definition names are available on a runtime and whether they can be
// reached, before it moves an agent there.
//
// The contract is deliberately narrow: a driver answers typed rows or that the
// create would refuse the session, never an error and never a free string. No
// credential, address, command or error text a driver held can reach an answer.

// ToolServerCheckResult is one session's answer from CheckToolServers.
type ToolServerCheckResult struct {
	// Refused reports that a create of this session would be refused by the
	// driver before any process exists: the service answers every row
	// `create-refused`.
	Refused bool
	// Rows carries one judgement per name in the session's agentSpec.mcpServers,
	// in that order. Empty when Refused.
	Rows []fleet.ToolServerRow
}

// ToolServerChecker is an OPTIONAL capability: a driver whose runtime can judge
// the tool servers a definition names, at least which are available and how far
// it can tell reachability.
//
// A driver that does not declare it is answered `runtime-cannot-tell` by the
// service when its capabilities claim the runtime takes agent tool servers.
type ToolServerChecker interface {
	// ToolServerCheckMarkers returns the marker values that can change what
	// this driver answers for a tool server check: every marker named by a tool
	// server selector or a sessionEnv entry of this machine. The service adds
	// the markers named by create policy rules and builds one session per
	// candidate, so a row no marker can change keeps its answer.
	ToolServerCheckMarkers() []string

	// CheckToolServers judges each session in sessions and answers one result
	// per session, in the same order. It does no create: it starts no process
	// and takes no measurement beyond what the service already asks of a create
	// before that (see docs/spec/session-abstraction.md). Network checks are
	// shared across sessions, so several marker candidates do not multiply one
	// server's outbound request.
	CheckToolServers(ctx context.Context, sessions []fleet.SessionSpec) []ToolServerCheckResult
}

// ToolServerRelayOutcome is what a relaying driver made of a check forwarded to
// its peer. It carries no error text: a failure is one of the fixed machine-*
// reason codes, and a peer's 404 that is not a missing route asks the service to
// answer 404 with its own text.
type ToolServerRelayOutcome struct {
	// Check is the peer's answer, rebuilt and validated against the request,
	// when Reason is empty.
	Check fleet.ToolServerCheck
	// Reason is one of the machine-* codes when there is no usable answer.
	Reason fleet.ToolServerReason
	// NotFound reports a peer 404 that is not a missing route.
	NotFound bool
}

// ToolServerCheckRelayer is an OPTIONAL capability: a driver fronting a peer
// that can forward a tool server check to the machine that owns the runtime.
type ToolServerCheckRelayer interface {
	RelayToolServerCheck(ctx context.Context, req fleet.Request, runtime fleet.RuntimeId, check fleet.ToolServerCheckRequest) ToolServerRelayOutcome
}
