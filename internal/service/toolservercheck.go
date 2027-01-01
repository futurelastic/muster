package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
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
			// A field this endpoint does not define — handler, marker,
			// sleepAfter included — is a caller error, never ignored.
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

		candidates := svc.toolServerCheckCandidates(r, machine, runtime, caps, relayReq, checker)
		active := make([]int, 0, len(candidates))
		sessions := make([]fleet.SessionSpec, 0, len(candidates))
		for i := range candidates {
			if candidates[i].refused != nil {
				continue
			}
			active = append(active, i)
			sessions = append(sessions, candidates[i].spec)
		}
		if len(active) == 0 {
			// Every candidate was refused. If all were invalid the create
			// would answer 400 and so does this route; otherwise every row is
			// `create-refused`.
			if candidates[0].invalidAll {
				writeError(w, candidates[0].refused)
				return
			}
			writeToolServerCheckRows(w, machine, runtime, toolServerRefusedRows(names))
			return
		}

		results := checker.CheckToolServers(ctx, sessions)
		// Map driver results back onto every candidate, including refused ones
		// (a refused candidate contributes `create-refused` rows to the merge).
		candidateRows := make([][]fleet.ToolServerRow, len(candidates))
		ri := 0
		for i := range candidates {
			if candidates[i].refused != nil {
				candidateRows[i] = toolServerRefusedRows(names)
				continue
			}
			var res driver.ToolServerCheckResult
			if ri < len(results) {
				res = results[ri]
			} else {
				res = driver.ToolServerCheckResult{Rows: toolServerCannotTellRows(names)}
			}
			ri++
			candidateRows[i] = toolServerRowsFromResult(res, names)
		}

		merged := mergeToolServerRows(names, candidateRows)
		writeToolServerCheckRows(w, machine, runtime, merged)
	}
}

// toolServerCheckCandidate is one session the service builds the way a create
// would, for one marker value. refused is set when the create would refuse the
// session; invalidAll marks a candidate refused as `invalid` (the whole request
// is a 400 only when every candidate is invalid).
type toolServerCheckCandidate struct {
	spec       fleet.SessionSpec
	refused    *fleet.Error
	invalidAll bool
}

// toolServerCheckCandidates builds one session per marker candidate: no
// marker, one stand-in no rule names, and each marker named by a createPolicy
// rule, a tool server selector or a sessionEnv entry (#935 still leaves marker
// rules in place). A refusal here is the create's own: `invalid` is stored as
// the create's error and otherwise every row reads `create-refused`.
func (s *Service) toolServerCheckCandidates(r *http.Request, machine fleet.MachineId, runtime fleet.RuntimeId, caps fleet.DriverCapabilities, req fleet.ToolServerCheckRequest, checker driver.ToolServerChecker) []toolServerCheckCandidate {
	markers := s.toolServerCheckMarkers(checker)
	named := make(map[string]bool, len(markers))
	for _, m := range markers {
		named[m] = true
	}
	standIn := "muster-tool-server-check-stand-in"
	for i := 0; named[standIn]; i++ {
		standIn = fmt.Sprintf("muster-tool-server-check-stand-in-%d", i)
	}
	values := make([]string, 0, len(markers)+2)
	values = append(values, "", standIn)
	values = append(values, markers...)

	out := make([]toolServerCheckCandidate, 0, len(values))
	allInvalid := true
	for _, marker := range values {
		body := createSessionBody{
			Runtime:        runtime,
			AgentSpec:      cloneTrimmedAgentSpec(req.AgentSpec),
			PermissionMode: req.PermissionMode,
			Posture:        clonePosture(req.Posture),
			Sandbox:        cloneSandboxPtr(req.Sandbox),
			Marker:         marker,
		}
		cand := toolServerCheckCandidate{}
		access, _, ferr := s.agentSpecAccess(r, machine, runtime, caps, &body)
		if ferr != nil {
			cand.refused = ferr
			cand.invalidAll = ferr.Kind == fleet.ErrorInvalid
			if !cand.invalidAll {
				allInvalid = false
			}
			out = append(out, cand)
			continue
		}
		if ferr := lowerAgentSpecAccess(machine, &body, access); ferr != nil {
			cand.refused = ferr
			cand.invalidAll = ferr.Kind == fleet.ErrorInvalid
			if !cand.invalidAll {
				allInvalid = false
			}
			out = append(out, cand)
			continue
		}
		if body.Posture != nil {
			mapped, perr := body.Posture.Lower(caps)
			if perr != nil {
				var fe *fleet.Error
				if errors.As(perr, &fe) {
					fe.Machine = machine
					ferr = fe
				} else {
					ferr = &fleet.Error{Kind: fleet.ErrorInvalid, Message: perr.Error(), Machine: machine}
				}
				cand.refused = ferr
				cand.invalidAll = ferr.Kind == fleet.ErrorInvalid
				if !cand.invalidAll {
					allInvalid = false
				}
				out = append(out, cand)
				continue
			}
			body.PermissionMode, body.Sandbox, body.IsolateEnvironment = mapped.PermissionMode, mapped.Sandbox, mapped.IsolateEnvironment
			body.IsolateConfiguration = mapped.IsolateConfiguration
			body.noPackageCache = mapped.NoPackageCache
		}
		if ferr := s.applySandboxPolicy(machine, runtime, caps, &body); ferr != nil {
			cand.refused = ferr
			cand.invalidAll = ferr.Kind == fleet.ErrorInvalid
			if !cand.invalidAll {
				allInvalid = false
			}
			out = append(out, cand)
			continue
		}
		allInvalid = false
		cand.spec = localSpec(machine, &body)
		out = append(out, cand)
	}
	// Every candidate invalid: the first error is the create's answer. Mark
	// every candidate only when ALL were invalid; one invalid candidate beside
	// an unsupported one counts as `create-refused`, not as a 400.
	for i := range out {
		out[i].invalidAll = allInvalid && len(out) > 0
	}
	return out
}

// toolServerCheckMarkers returns every marker that can change what the check
// answers: those named by createPolicy rules and those the driver reports for
// its own selectors and sessionEnv entries, sorted.
func (s *Service) toolServerCheckMarkers(checker driver.ToolServerChecker) []string {
	seen := map[string]bool{}
	add := func(markers []string) {
		for _, m := range markers {
			if m != "" {
				seen[m] = true
			}
		}
	}
	for _, rule := range s.createPolicySnapshot() {
		add(rule.AppliesTo.Markers)
	}
	add(checker.ToolServerCheckMarkers())
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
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

// mergeToolServerRows combines the per-candidate rows of one request: per row
// and per field, all candidates agreeing yields that answer; a difference is
// `not-known` with `depends-on-marker`. If `available` differs, `reachable`
// reads the same, even when the reachable answers happened to agree.
func mergeToolServerRows(names []string, perCandidate [][]fleet.ToolServerRow) []fleet.ToolServerRow {
	out := make([]fleet.ToolServerRow, len(names))
	for i, name := range names {
		row := fleet.ToolServerRow{Name: name}
		first := perCandidate[0][i]
		availSame, reachSame := true, true
		for c := 1; c < len(perCandidate); c++ {
			other := perCandidate[c][i]
			if !sameJudgement(first.Available, other.Available) {
				availSame = false
			}
			if !sameJudgement(first.Reachable, other.Reachable) {
				reachSame = false
			}
		}
		if availSame {
			row.Available = first.Available
		} else {
			row.Available = toolServerJudgement(fleet.ToolServerStateNotKnown, fleet.ReasonToolServerDependsOnMarker)
		}
		if availSame && reachSame {
			row.Reachable = latestCheckedReach(first.Reachable, perCandidate, i)
		} else {
			row.Reachable = toolServerJudgement(fleet.ToolServerStateNotKnown, fleet.ReasonToolServerDependsOnMarker)
		}
		out[i] = row
	}
	return out
}

func sameJudgement(a, b fleet.ToolServerJudgement) bool {
	return a.State == b.State && a.Reason == b.Reason && a.Evidence == b.Evidence
}

func latestCheckedReach(first fleet.ToolServerJudgement, perCandidate [][]fleet.ToolServerRow, i int) fleet.ToolServerJudgement {
	best := first
	for c := 1; c < len(perCandidate); c++ {
		j := perCandidate[c][i].Reachable
		if j.CheckedAt == nil {
			continue
		}
		if best.CheckedAt == nil || j.CheckedAt.After(*best.CheckedAt) {
			best = j
		}
	}
	return best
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
