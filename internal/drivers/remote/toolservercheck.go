package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// toolServerCheckAnswerLimit bounds a peer's answer to a tool server check
// (muster #1040). The answer is names and fixed codes; 64 KiB is far more than
// the largest request can produce (32 names).
const toolServerCheckAnswerLimit = 64 << 10

// toolServerCheckBody reads a peer's answer itself, with a hard size limit and
// no decoding yet: the answer is outside text and is validated before any of it
// is passed on.
type toolServerCheckBody struct {
	raw []byte
}

func (b *toolServerCheckBody) readBody(resp *http.Response, _ fleet.MachineId) error {
	data, err := io.ReadAll(io.LimitReader(resp.Body, toolServerCheckAnswerLimit+1))
	if err != nil {
		return err
	}
	if len(data) > toolServerCheckAnswerLimit {
		return errToolServerAnswerTooLarge
	}
	b.raw = data
	return nil
}

var errToolServerAnswerTooLarge = errors.New("tool server check answer is over the size limit")

// RelayToolServerCheck forwards a tool server check to the peer that owns the
// runtime (muster #1040). Implements driver.ToolServerCheckRelayer.
//
// It never copies a peer's error text: a failure is one of the fixed machine-*
// reason codes, or NotFound for a peer 404 that is not a missing route. A
// peer's answer is outside text too: it is read through a 64 KiB limit and
// rebuilt from the request's machine, runtime and names, with states and
// evidence in the closed sets, times parsed, and an unknown reason turned into
// `other`. A missing, repeated or contradictory row makes the answer unusable.
func (d *Driver) RelayToolServerCheck(ctx context.Context, req fleet.Request, runtime fleet.RuntimeId, check fleet.ToolServerCheckRequest) driver.ToolServerRelayOutcome {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	if check.AgentSpec == nil || len(check.AgentSpec.McpServers) == 0 {
		return driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachineAnswerUnusable}
	}
	names := append([]string(nil), check.AgentSpec.McpServers...)
	forwarded := fleet.ToolServerCheckRequest{
		AgentSpec: &fleet.AgentSpec{
			Name:       check.AgentSpec.Name,
			Access:     check.AgentSpec.Access,
			McpServers: names,
			Plugins:    append([]string(nil), check.AgentSpec.Plugins...),
		},
		PermissionMode: check.PermissionMode,
		Posture:        check.Posture,
		Sandbox:        check.Sandbox,
	}

	path := fmt.Sprintf("/v1/machines/%s/runtimes/%s/tool-servers/check",
		url.PathEscape(string(d.machine)), url.PathEscape(string(runtime)))
	var body toolServerCheckBody
	err := d.doWithHeaders(ctx, req, http.MethodPost, path, nil, forwarded, &body)
	if err == nil {
		answer, ok := rebuildToolServerCheck(body.raw, d.machine, runtime, names)
		if !ok {
			return driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachineAnswerUnusable}
		}
		return driver.ToolServerRelayOutcome{Check: answer}
	}
	return relayToolServerFailure(err)
}

func relayToolServerFailure(err error) driver.ToolServerRelayOutcome {
	if routeMissing(err) {
		return driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachinePredatesCheck}
	}
	if errors.Is(err, ErrNoCallerAuthority) {
		return driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachineUnreachable}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachineUnreachable}
	}
	var fe *fleet.Error
	if errors.As(err, &fe) {
		switch fe.Kind {
		case fleet.ErrorNotFound:
			return driver.ToolServerRelayOutcome{NotFound: true}
		case fleet.ErrorUnauthorized:
			return driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachineRefused}
		case fleet.ErrorUnreachable:
			return driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachineUnreachable}
		}
		return driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachineAnswerUnusable}
	}
	return driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachineAnswerUnusable}
}

// rebuildToolServerCheck validates a peer's answer against the request and
// rebuilds it: machine, runtime and names come from the request; only typed
// judgements in the closed sets survive.
func rebuildToolServerCheck(raw []byte, machine fleet.MachineId, runtime fleet.RuntimeId, names []string) (fleet.ToolServerCheck, bool) {
	var got fleet.ToolServerCheck
	if err := json.Unmarshal(raw, &got); err != nil {
		return fleet.ToolServerCheck{}, false
	}
	if len(got.Servers) != len(names) {
		return fleet.ToolServerCheck{}, false
	}
	byName := make(map[string]fleet.ToolServerRow, len(got.Servers))
	for _, row := range got.Servers {
		if _, dup := byName[row.Name]; dup {
			return fleet.ToolServerCheck{}, false
		}
		byName[row.Name] = row
	}
	rows := make([]fleet.ToolServerRow, 0, len(names))
	for _, name := range names {
		row, ok := byName[name]
		if !ok {
			return fleet.ToolServerCheck{}, false
		}
		avail, ok := rebuildToolServerJudgement(row.Available, false)
		if !ok {
			return fleet.ToolServerCheck{}, false
		}
		reach, ok := rebuildToolServerJudgement(row.Reachable, true)
		if !ok {
			return fleet.ToolServerCheck{}, false
		}
		rows = append(rows, fleet.ToolServerRow{Name: name, Available: avail, Reachable: reach})
	}
	return fleet.ToolServerCheck{
		Machine:   machine,
		Runtime:   runtime,
		CheckedAt: got.CheckedAt,
		Servers:   rows,
	}, true
}

// rebuildToolServerJudgement validates one judgement and maps an unknown reason
// with a valid state to `other`. evidence is true for the reachable field.
func rebuildToolServerJudgement(j fleet.ToolServerJudgement, reachable bool) (fleet.ToolServerJudgement, bool) {
	if !fleet.ValidToolServerState(j.State) {
		return fleet.ToolServerJudgement{}, false
	}
	out := fleet.ToolServerJudgement{
		State:     j.State,
		Reason:    j.Reason,
		Evidence:  j.Evidence,
		CheckedAt: j.CheckedAt,
	}
	if j.State != fleet.ToolServerStateYes {
		if j.Reason != "" && !fleet.ValidToolServerReason(j.Reason) {
			out.Reason = fleet.ReasonToolServerOther
		}
	}
	if reachable {
		if !reachableJudgementWellFormed(out) {
			return fleet.ToolServerJudgement{}, false
		}
	} else {
		if !availableJudgementWellFormed(out) {
			return fleet.ToolServerJudgement{}, false
		}
	}
	return out, true
}

func availableJudgementWellFormed(j fleet.ToolServerJudgement) bool {
	return fleet.ValidToolServerAvailable(j)
}

func reachableJudgementWellFormed(j fleet.ToolServerJudgement) bool {
	if j.Evidence != "" && !fleet.ValidToolServerEvidence(j.Evidence) {
		return false
	}
	return fleet.ValidToolServerReachable(j)
}

var _ driver.ToolServerCheckRelayer = (*Driver)(nil)
