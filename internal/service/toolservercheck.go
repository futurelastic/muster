package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Tool server check (muster #1040): POST
// /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check reports, for
// each tool server an agent definition names, whether it is available on the
// resolved runtime and whether it can be reached. Every answer is a fixed code
// (state, reason, evidence); no credential, address, command, header or error
// text is returned.
//
// The check starts nothing and takes no measurement of its own. Its grant is
// `read`, like POST /v1/posture/dry-run: it changes nothing, the caller picks
// no address, and the only work it adds beyond a read of GET /v1/runtimes is
// a bounded, credential-less request to a server the operator configured.
//
// The create stays the authority. Before a runtime is resolved the request is
// held to the same shape checks a create runs; once the runtime is resolved,
// the check builds the same session a create would (operator policy, posture
// lowering, sandbox policy) so a refusal is reported as `create-refused`.

const toolServerCheckMaxBody = 1 << 20

func handleToolServerCheck(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		runtime := fleet.RuntimeId(r.PathValue("runtime"))

		var req fleet.ToolServerCheckRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, toolServerCheckMaxBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeErrorStatus(w, http.StatusRequestEntityTooLarge, &fleet.Error{
					Kind:    fleet.ErrorInvalid,
					Message: "the tool server check body is over the 1 MiB limit (#1040)",
					Machine: machine,
				})
				return
			}
			// A field this endpoint does not define — handler, sleepAfter
			// included — is a caller error, never ignored.
			writeError(w, &fleet.Error{
				Kind:    fleet.ErrorInvalid,
				Message: "malformed JSON body: send agentSpec, permissionMode, posture and sandbox only (#1040)",
				Machine: machine,
			})
			return
		}
		if req.AgentSpec == nil {
			writeError(w, &fleet.Error{
				Kind: fleet.ErrorInvalid, Message: "agentSpec is required (#1040)", Machine: machine,
			})
			return
		}
		if len(req.AgentSpec.McpServers) == 0 {
			writeError(w, &fleet.Error{
				Kind: fleet.ErrorInvalid, Message: "agentSpec.mcpServers must name at least one tool server (#1040)", Machine: machine,
			})
			return
		}

		// The create's request checks, in the create's order, each answering
		// with the create's own message.
		body := createSessionBody{
			Runtime:        runtime,
			AgentSpec:      req.AgentSpec,
			PermissionMode: req.PermissionMode,
			Posture:        req.Posture,
			Sandbox:        req.Sandbox,
		}
		if ferr := checkCreatePermissionMode(body, machine); ferr != nil {
			writeError(w, ferr)
			return
		}
		if ferr := checkAgentSpecShape(body, machine); ferr != nil {
			writeError(w, ferr)
			return
		}
		if ferr := checkSandboxAndPosture(body, machine); ferr != nil {
			writeError(w, ferr)
			return
		}

		// After the request checks only what decides availability is kept: no
		// prompt, model, knowledge or command crosses to a peer or is judged.
		trimmed := &fleet.AgentSpec{
			Name:       req.AgentSpec.Name,
			Access:     req.AgentSpec.Access,
			McpServers: append([]string(nil), req.AgentSpec.McpServers...),
			Plugins:    append([]string(nil), req.AgentSpec.Plugins...),
		}
		names := trimmed.McpServers

		d, resolvedRuntime, via, resErr := svc.resolveSessionDriver(
			r.Context(), requestFrom(r), machine, "", runtime, parseDeadline(r))
		if resErr != nil {
			// A runtime that is enabled but down, retrying or otherwise unusable
			// answers, for every row, that it is unavailable. An unknown runtime
			// or machine is the create's own 404.
			if resErr.Reason == fleet.ReasonRuntimeUnavailable {
				writeToolServerCheck(w, machine, runtime, fleet.ToolServerStateNotKnown,
					names, fleet.ReasonToolServerRuntimeUnavailable)
				return
			}
			writeError(w, resErr)
			return
		}
		setResolutionHeaders(w, resolvedRuntime, via)

		ctx := r.Context()
		if deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r)); deadline > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, deadline)
			defer cancel()
		}

		relayReq := fleet.ToolServerCheckRequest{
			AgentSpec:      trimmed,
			PermissionMode: req.PermissionMode,
			Posture:        req.Posture,
			Sandbox:        req.Sandbox,
		}

		if via == resolvedPeer {
			relayer, ok := d.(driver.ToolServerCheckRelayer)
			if !ok {
				writeToolServerMachineReason(w, machine, runtime, names, fleet.ReasonToolServerMachinePredatesCheck)
				return
			}
			forwarded := relayReq
			forwarded.AgentSpec = &fleet.AgentSpec{
				Name:       trimmed.Name,
				Access:     trimmed.Access,
				McpServers: append([]string(nil), trimmed.McpServers...),
				Plugins:    append([]string(nil), trimmed.Plugins...),
			}
			outcome := relayer.RelayToolServerCheck(ctx, requestFrom(r), runtime, forwarded)
			if outcome.NotFound {
				writeError(w, &fleet.Error{
					Kind: fleet.ErrorNotFound, Message: "unknown runtime", Machine: machine,
				})
				return
			}
			if outcome.Reason != "" {
				reason := outcome.Reason
				if !toolServerMachineReason(reason) {
					reason = fleet.ReasonToolServerMachineAnswerUnusable
				}
				writeToolServerMachineReason(w, machine, runtime, names, reason)
				return
			}
			answer, ok := rebuildPeerToolServerCheck(outcome.Check, machine, runtime, names)
			if !ok {
				writeToolServerMachineReason(w, machine, runtime, names, fleet.ReasonToolServerMachineAnswerUnusable)
				return
			}
			writeJSON(w, http.StatusOK, answer)
			return
		}

		if _, down := svc.registeredRuntimeDown(ctx, resolvedRuntime, d); down {
			writeToolServerCheck(w, machine, runtime, fleet.ToolServerStateNotKnown,
				names, fleet.ReasonToolServerRuntimeUnavailable)
			return
		}

		caps := d.Capabilities()
		if caps.SupportsAgentSpec == nil || !*caps.SupportsAgentSpec || len(caps.AgentSpecParts.Missing(*trimmed)) > 0 {
			writeToolServerCheck(w, machine, runtime, fleet.ToolServerStateNo,
				names, fleet.ReasonToolServerRuntimeTakesNone)
			return
		}
		checker, ok := d.(driver.ToolServerChecker)
		if !ok {
			writeToolServerCheck(w, machine, runtime, fleet.ToolServerStateNotKnown,
				names, fleet.ReasonToolServerRuntimeCannotTell)
			return
		}

		sessionBody := createSessionBody{
			Runtime:        runtime,
			AgentSpec:      cloneTrimmedAgentSpec(trimmed),
			PermissionMode: req.PermissionMode,
			Posture:        clonePosture(req.Posture),
			Sandbox:        cloneSandboxPtr(req.Sandbox),
		}
		if ferr, ok := svc.toolServerCheckSession(r, machine, runtime, caps, &sessionBody); !ok {
			// The create would refuse this session. An invalid request is the
			// create's own 400; any other refusal answers every row
			// `create-refused`.
			if ferr.Kind == fleet.ErrorInvalid {
				writeError(w, ferr)
				return
			}
			writeToolServerCheckRows(w, machine, runtime, toolServerRefusedRows(names))
			return
		}

		results := checker.CheckToolServers(ctx, []fleet.SessionSpec{localSpec(machine, &sessionBody)})
		res := driver.ToolServerCheckResult{Rows: toolServerCannotTellRows(names)}
		if len(results) > 0 {
			res = results[0]
		}
		writeToolServerCheckRows(w, machine, runtime, toolServerRowsFromResult(res, names))
	}
}

// toolServerCheckSession builds the session a create would from the trimmed
// request: operator policy, posture lowering and sandbox policy. A refusal is
// returned as the create's own error; ok is false when the create would refuse.
func (s *Service) toolServerCheckSession(r *http.Request, machine fleet.MachineId, runtime fleet.RuntimeId, caps fleet.DriverCapabilities, body *createSessionBody) (ferr *fleet.Error, ok bool) {
	access, _, ferr := s.agentSpecAccess(r, machine, runtime, caps, body)
	if ferr != nil {
		return ferr, false
	}
	if ferr := lowerAgentSpecAccess(machine, body, access); ferr != nil {
		return ferr, false
	}
	if body.Posture != nil {
		mapped, perr := body.Posture.Lower(caps)
		if perr != nil {
			var fe *fleet.Error
			if errors.As(perr, &fe) {
				fe.Machine = machine
				return fe, false
			}
			return &fleet.Error{Kind: fleet.ErrorInvalid, Message: perr.Error(), Machine: machine}, false
		}
		body.PermissionMode, body.Sandbox, body.IsolateEnvironment = mapped.PermissionMode, mapped.Sandbox, mapped.IsolateEnvironment
		body.IsolateConfiguration = mapped.IsolateConfiguration
		body.noPackageCache = mapped.NoPackageCache
	}
	if ferr := s.applySandboxPolicy(machine, runtime, caps, body); ferr != nil {
		return ferr, false
	}
	return nil, true
}

func cloneTrimmedAgentSpec(spec *fleet.AgentSpec) *fleet.AgentSpec {
	if spec == nil {
		return nil
	}
	return &fleet.AgentSpec{
		Name:       spec.Name,
		Access:     spec.Access,
		McpServers: append([]string(nil), spec.McpServers...),
		Plugins:    append([]string(nil), spec.Plugins...),
	}
}

func clonePosture(p *fleet.Posture) *fleet.Posture {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneSandboxPtr(s *fleet.SandboxSpec) *fleet.SandboxSpec {
	if s == nil {
		return nil
	}
	cp := cloneSandbox(*s)
	return &cp
}

func toolServerMachineReason(r fleet.ToolServerReason) bool {
	switch r {
	case fleet.ReasonToolServerMachineUnreachable,
		fleet.ReasonToolServerMachinePredatesCheck,
		fleet.ReasonToolServerMachineRefused,
		fleet.ReasonToolServerMachineAnswerUnusable:
		return true
	}
	return false
}

func toolServerJudgement(state fleet.ToolServerState, reason fleet.ToolServerReason) fleet.ToolServerJudgement {
	return fleet.ToolServerJudgement{State: state, Reason: reason}
}

// toolServerRowsFor answers every requested name with the same non-yes
// judgement on both fields.
func toolServerRowsFor(names []string, state fleet.ToolServerState, reason fleet.ToolServerReason) []fleet.ToolServerRow {
	j := toolServerJudgement(state, reason)
	rows := make([]fleet.ToolServerRow, len(names))
	for i, name := range names {
		rows[i] = fleet.ToolServerRow{Name: name, Available: j, Reachable: j}
	}
	return rows
}

// WriteToolServerCheck-style helper: runtime-takes-none has available no and
// reachable not-known not-available, not the same reason on both fields.
func writeToolServerCheck(w http.ResponseWriter, machine fleet.MachineId, runtime fleet.RuntimeId, state fleet.ToolServerState, names []string, reason fleet.ToolServerReason) {
	var rows []fleet.ToolServerRow
	if state == fleet.ToolServerStateNo && reason == fleet.ReasonToolServerRuntimeTakesNone {
		rows = make([]fleet.ToolServerRow, len(names))
		for i, name := range names {
			rows[i] = fleet.ToolServerRow{
				Name:      name,
				Available: toolServerJudgement(fleet.ToolServerStateNo, fleet.ReasonToolServerRuntimeTakesNone),
				Reachable: toolServerJudgement(fleet.ToolServerStateNotKnown, fleet.ReasonToolServerNotAvailable),
			}
		}
	} else {
		rows = toolServerRowsFor(names, state, reason)
	}
	writeToolServerCheckRows(w, machine, runtime, rows)
}

func writeToolServerCheckRows(w http.ResponseWriter, machine fleet.MachineId, runtime fleet.RuntimeId, rows []fleet.ToolServerRow) {
	at := time.Now().UTC()
	writeJSON(w, http.StatusOK, fleet.ToolServerCheck{
		Machine: machine, Runtime: runtime, CheckedAt: &at, Servers: rows,
	})
}

// writeToolServerMachineRows writes an answer where the machine owning the
// runtime did not answer: the top-level checkedAt is absent, because nothing
// on that machine was checked.
func writeToolServerMachineRows(w http.ResponseWriter, machine fleet.MachineId, runtime fleet.RuntimeId, rows []fleet.ToolServerRow) {
	writeJSON(w, http.StatusOK, fleet.ToolServerCheck{
		Machine: machine, Runtime: runtime, Servers: rows,
	})
}

func writeToolServerMachineReason(w http.ResponseWriter, machine fleet.MachineId, runtime fleet.RuntimeId, names []string, reason fleet.ToolServerReason) {
	writeToolServerMachineRows(w, machine, runtime, toolServerRowsFor(names, fleet.ToolServerStateNotKnown, reason))
}

func toolServerRefusedRows(names []string) []fleet.ToolServerRow {
	return toolServerRowsFor(names, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerCreateRefused)
}

func toolServerCannotTellRows(names []string) []fleet.ToolServerRow {
	return toolServerRowsFor(names, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerRuntimeCannotTell)
}

func toolServerRowsFromResult(res driver.ToolServerCheckResult, names []string) []fleet.ToolServerRow {
	if res.Refused {
		return toolServerRefusedRows(names)
	}
	if len(res.Rows) != len(names) {
		return toolServerCannotTellRows(names)
	}
	out := make([]fleet.ToolServerRow, len(names))
	for i := range names {
		if res.Rows[i].Name != names[i] {
			return toolServerCannotTellRows(names)
		}
		out[i] = fleet.ToolServerRow{
			Name:      names[i],
			Available: res.Rows[i].Available,
			Reachable: res.Rows[i].Reachable,
		}
	}
	return out
}

// rebuildPeerToolServerCheck rebuilds a peer's answer from the request's own
// machine, runtime and names. The answer was already validated by the driver
// that read it; this makes sure the rows match the request one-to-one and that
// nothing from the peer's text beyond the typed judgements survives.
func rebuildPeerToolServerCheck(check fleet.ToolServerCheck, machine fleet.MachineId, runtime fleet.RuntimeId, names []string) (fleet.ToolServerCheck, bool) {
	if len(check.Servers) != len(names) {
		return fleet.ToolServerCheck{}, false
	}
	byName := make(map[string]fleet.ToolServerRow, len(check.Servers))
	for _, row := range check.Servers {
		if _, dup := byName[row.Name]; dup {
			return fleet.ToolServerCheck{}, false
		}
		byName[row.Name] = row
	}
	rows := make([]fleet.ToolServerRow, len(names))
	for i, name := range names {
		row, ok := byName[name]
		if !ok {
			return fleet.ToolServerCheck{}, false
		}
		if !fleet.ValidToolServerAvailable(row.Available) || !fleet.ValidToolServerReachable(row.Reachable) {
			return fleet.ToolServerCheck{}, false
		}
		rows[i] = fleet.ToolServerRow{Name: name, Available: row.Available, Reachable: row.Reachable}
	}
	return fleet.ToolServerCheck{
		Machine: machine, Runtime: runtime, CheckedAt: check.CheckedAt, Servers: rows,
	}, true
}
