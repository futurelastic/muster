package fleet

import "sort"

// Tool server check (muster #1040): a client asks whether the tool servers an
// agent definition names are available on a machine and runtime, and whether
// they can be reached. Every state and reason is a fixed code; no credential,
// URL, command, header or error text ever appears in an answer.
//
// "not-known" is a state of its own: it is neither ready nor failing. A
// runtime that cannot tell, a peer that did not answer, or a check that ran out
// of time all read as not-known with the reason saying which.

// ToolServerState is the closed set of states one judgement takes.
type ToolServerState string

const (
	ToolServerStateYes      ToolServerState = "yes"
	ToolServerStateNo       ToolServerState = "no"
	ToolServerStateNotKnown ToolServerState = "not-known"
)

// ToolServerEvidence says what a reachable "yes" rests on.
type ToolServerEvidence string

const (
	// ToolServerEvidenceAnswered: a remote server answered a request.
	ToolServerEvidenceAnswered ToolServerEvidence = "answered"
	// ToolServerEvidenceProgramFound: a local server's program was found as a
	// regular executable file. It was not started.
	ToolServerEvidenceProgramFound ToolServerEvidence = "program-found"
)

// ToolServerReason is the fixed reason code of a judgement that is not "yes".
type ToolServerReason string

const (
	// available: no
	ReasonToolServerNotConfigured    ToolServerReason = "not-configured"
	ReasonToolServerOutsideSelector  ToolServerReason = "outside-selector"
	ReasonToolServerRuntimeTakesNone ToolServerReason = "runtime-takes-none"

	// available: not-known
	ReasonToolServerRuntimeUnavailable    ToolServerReason = "runtime-unavailable"
	ReasonToolServerRuntimeCannotTell     ToolServerReason = "runtime-cannot-tell"
	ReasonToolServerCreateRefused         ToolServerReason = "create-refused"
	ReasonToolServerDependsOnMarker       ToolServerReason = "depends-on-marker"
	ReasonToolServerMachineUnreachable    ToolServerReason = "machine-unreachable"
	ReasonToolServerMachinePredatesCheck  ToolServerReason = "machine-predates-check"
	ReasonToolServerMachineRefused        ToolServerReason = "machine-refused"
	ReasonToolServerMachineAnswerUnusable ToolServerReason = "machine-answer-unusable"

	// reachable: no
	ReasonToolServerCannotConnect        ToolServerReason = "cannot-connect"
	ReasonToolServerServerUnavailable    ToolServerReason = "server-unavailable"
	ReasonToolServerProgramMissing       ToolServerReason = "program-missing"
	ReasonToolServerProgramNotExecutable ToolServerReason = "program-not-executable"
	ReasonToolServerCredentialMissing    ToolServerReason = "credential-missing"
	ReasonToolServerNetworkClosed        ToolServerReason = "network-closed"

	// reachable: not-known
	ReasonToolServerNotAvailable              ToolServerReason = "not-available"
	ReasonToolServerCredentialDependsOnFolder ToolServerReason = "credential-depends-on-folder"
	ReasonToolServerTimedOut                  ToolServerReason = "timed-out"
	ReasonToolServerUnclearAnswer             ToolServerReason = "unclear-answer"
	ReasonToolServerCheckNotMade              ToolServerReason = "check-not-made"

	// either field, any non-yes state: a peer sent a reason this build does not know.
	ReasonToolServerOther ToolServerReason = "other"
)

// ToolServerJudgement is one field's answer for one named server.
type ToolServerJudgement struct {
	State ToolServerState `json:"state"`
	// Reason is present unless State is yes.
	Reason ToolServerReason `json:"reason,omitempty"`
	// Evidence is present only on a reachable yes.
	Evidence ToolServerEvidence `json:"evidence,omitempty"`
	// CheckedAt is when a reachability check produced this answer, on reachable.
	CheckedAt *Timestamp `json:"checkedAt,omitempty"`
}

// ToolServerRow is one requested server in a check's answer.
type ToolServerRow struct {
	Name      string              `json:"name"`
	Available ToolServerJudgement `json:"available"`
	Reachable ToolServerJudgement `json:"reachable"`
}

// ToolServerCheckRequest is the body of POST
// /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check and what one
// machine relays to a peer: only the fields that decide availability. The
// client body may carry a whole definition; after the request checks the service
// keeps these fields and drops the rest (no prompt, knowledge or model crosses
// to a peer).
type ToolServerCheckRequest struct {
	AgentSpec      *AgentSpec   `json:"agentSpec"`
	PermissionMode string       `json:"permissionMode,omitempty"`
	Posture        *Posture     `json:"posture,omitempty"`
	Sandbox        *SandboxSpec `json:"sandbox,omitempty"`
}

// ToolServerCheck is the answer of POST
// /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check.
type ToolServerCheck struct {
	Machine MachineId `json:"machine"`
	Runtime RuntimeId `json:"runtime"`
	// CheckedAt is absent when the owning machine did not answer.
	CheckedAt *Timestamp      `json:"checkedAt,omitempty"`
	Servers   []ToolServerRow `json:"servers"`
}

var toolServerAvailableNoReasons = []ToolServerReason{
	ReasonToolServerNotConfigured,
	ReasonToolServerOutsideSelector,
	ReasonToolServerRuntimeTakesNone,
	ReasonToolServerOther,
}

var toolServerAvailableNotKnownReasons = []ToolServerReason{
	ReasonToolServerRuntimeUnavailable,
	ReasonToolServerRuntimeCannotTell,
	ReasonToolServerCreateRefused,
	ReasonToolServerDependsOnMarker,
	ReasonToolServerMachineUnreachable,
	ReasonToolServerMachinePredatesCheck,
	ReasonToolServerMachineRefused,
	ReasonToolServerMachineAnswerUnusable,
	ReasonToolServerOther,
}

var toolServerReachableNoReasons = []ToolServerReason{
	ReasonToolServerCannotConnect,
	ReasonToolServerServerUnavailable,
	ReasonToolServerProgramMissing,
	ReasonToolServerProgramNotExecutable,
	ReasonToolServerCredentialMissing,
	ReasonToolServerNetworkClosed,
	ReasonToolServerOther,
}

// toolServerReachableNotKnownReasons includes every available not-known reason:
// a reachable answer cannot know more than availability does.
var toolServerReachableNotKnownReasons = []ToolServerReason{
	ReasonToolServerNotAvailable,
	ReasonToolServerRuntimeUnavailable,
	ReasonToolServerRuntimeCannotTell,
	ReasonToolServerCreateRefused,
	ReasonToolServerDependsOnMarker,
	ReasonToolServerMachineUnreachable,
	ReasonToolServerMachinePredatesCheck,
	ReasonToolServerMachineRefused,
	ReasonToolServerMachineAnswerUnusable,
	ReasonToolServerCredentialDependsOnFolder,
	ReasonToolServerTimedOut,
	ReasonToolServerUnclearAnswer,
	ReasonToolServerCheckNotMade,
	ReasonToolServerOther,
}

// ToolServerStates returns every state in the closed set.
func ToolServerStates() []ToolServerState {
	return []ToolServerState{ToolServerStateYes, ToolServerStateNo, ToolServerStateNotKnown}
}

// ToolServerEvidences returns every evidence code in the closed set.
func ToolServerEvidences() []ToolServerEvidence {
	return []ToolServerEvidence{ToolServerEvidenceAnswered, ToolServerEvidenceProgramFound}
}

// ToolServerReasons returns every reason code in this build's sets, sorted.
func ToolServerReasons() []ToolServerReason {
	seen := map[ToolServerReason]bool{}
	var out []ToolServerReason
	add := func(list []ToolServerReason) {
		for _, r := range list {
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	add(toolServerAvailableNoReasons)
	add(toolServerAvailableNotKnownReasons)
	add(toolServerReachableNoReasons)
	add(toolServerReachableNotKnownReasons)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ValidToolServerState reports whether s is a state this build knows.
func ValidToolServerState(s ToolServerState) bool {
	return s == ToolServerStateYes || s == ToolServerStateNo || s == ToolServerStateNotKnown
}

// ValidToolServerEvidence reports whether e is an evidence code this build knows.
func ValidToolServerEvidence(e ToolServerEvidence) bool {
	return e == ToolServerEvidenceAnswered || e == ToolServerEvidenceProgramFound
}

// ValidToolServerReason reports whether r is a reason code this build knows.
func ValidToolServerReason(r ToolServerReason) bool {
	for _, list := range [][]ToolServerReason{
		toolServerAvailableNoReasons, toolServerAvailableNotKnownReasons,
		toolServerReachableNoReasons, toolServerReachableNotKnownReasons,
	} {
		for _, x := range list {
			if x == r {
				return true
			}
		}
	}
	return false
}

func toolServerReasonIn(r ToolServerReason, list []ToolServerReason) bool {
	for _, x := range list {
		if x == r {
			return true
		}
	}
	return false
}

// ValidToolServerAvailable reports whether j is a well-formed `available`
// judgement: a state in the closed set, a reason unless yes, and no evidence or
// check time (availability is judged on every request, never checked remotely).
func ValidToolServerAvailable(j ToolServerJudgement) bool {
	if !ValidToolServerState(j.State) || j.Evidence != "" || j.CheckedAt != nil {
		return false
	}
	switch j.State {
	case ToolServerStateYes:
		return j.Reason == ""
	case ToolServerStateNo:
		return toolServerReasonIn(j.Reason, toolServerAvailableNoReasons)
	default:
		return toolServerReasonIn(j.Reason, toolServerAvailableNotKnownReasons)
	}
}

// ValidToolServerReachable reports whether j is a well-formed `reachable`
// judgement: a state in the closed set, a reason unless yes, and evidence only
// on yes.
func ValidToolServerReachable(j ToolServerJudgement) bool {
	if !ValidToolServerState(j.State) {
		return false
	}
	switch j.State {
	case ToolServerStateYes:
		return j.Reason == "" && ValidToolServerEvidence(j.Evidence)
	case ToolServerStateNo:
		return j.Evidence == "" && toolServerReasonIn(j.Reason, toolServerReachableNoReasons)
	default:
		return j.Evidence == "" && toolServerReasonIn(j.Reason, toolServerReachableNotKnownReasons)
	}
}
