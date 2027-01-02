package kit

import "strings"

// RuntimeCodex is the runtime ADR 901 describes.
const RuntimeCodex RuntimeID = "codex"

// RuntimeOpencode is the native runtime of the agent whose own protocol mode is
// the first profile of the `acp` driver (ADR 805), and so its control.
const RuntimeOpencode RuntimeID = "opencode"

// GuardCellIDs are the cells ADR 805 §9 adds, in the order they run.
var GuardCellIDs = []string{"G1", "G2", "G3", "G4", "G5", "G6", "G7"}

// CodexCellIDs are the cells ADR 901 §10 adds for that runtime alone, in the
// order they run. D4, its cell of the disruptive tier, is not among them.
var CodexCellIDs = []string{"C1", "C2", "C3", "C4", "C5", "C6", "C7", "C8", "C9", "C10", "C11", "C12"}

// RuntimeTraits is what the suite has to do differently for a runtime. The zero
// value is a runtime that needs nothing special.
type RuntimeTraits struct {
	// NeedsSandbox: a create with no sandbox is refused, so every create names
	// one unless a cell is about that refusal.
	NeedsSandbox bool
	// Seats: each open session holds a sign-in of its own, so a cell may run
	// out of them.
	Seats bool
	// NoToolConfig: a create with `mcpConfig` is refused.
	NoToolConfig bool
	// SwitchPins: a model switch is confirmed with the next turn, in `pins`,
	// and not in the session's `model`.
	SwitchPins bool
	// ServerProgram is the word that names a session's server process on its
	// command line: the base name of the program its keeper starts, or `acp` for
	// an agent run in its protocol mode. Empty means a `serve` process.
	ServerProgram string
	// NoModelOK: with no model named, the account's default applies.
	NoModelOK bool
	// RestartsItself: the service starts an ended server again on its own, so
	// a cell that needs the session to stay down has to keep it from starting.
	RestartsItself bool
	// ProjectToolConfig: the suite gives a session a tool server through the
	// working folder's `opencode.json` (`mcp`), not a create's `mcpConfig`.
	ProjectToolConfig bool
	// GuardCells: the `G` cells run on it (ADR 805 §9).
	GuardCells bool
	// GuardByAgentSpec: a session is guarded only when its create names the
	// plugin in `agentSpec.plugins`. Without it the operator's configuration
	// guards every session of the runtime.
	GuardByAgentSpec bool
	// HoldsSends: a send into a running turn is held by the service and
	// answered `deferred`.
	HoldsSends bool
}

// acpRuntimes are the ids the run was told are `acp` runtimes. An id is the
// operator's choice, and no route says which driver serves it.
var acpRuntimes = map[RuntimeID]bool{}

// DeclareACP replaces the runtime ids that Traits reads as `acp` runtimes with
// the opencode profile. The harness calls it once, before anything runs.
func DeclareACP(ids []RuntimeID) {
	acpRuntimes = make(map[RuntimeID]bool, len(ids))
	for _, id := range ids {
		acpRuntimes[id] = true
	}
}

// Traits returns a runtime's traits.
func Traits(rt RuntimeID) RuntimeTraits {
	switch {
	case rt == RuntimeCodex:
		return RuntimeTraits{
			NeedsSandbox:  true,
			Seats:         true,
			NoToolConfig:  true,
			SwitchPins:    true,
			ServerProgram: "codex-app-server",
			NoModelOK:     true,

			GuardCells:     true,
			RestartsItself: true,
		}
	case rt == RuntimeOpencode:
		return RuntimeTraits{ProjectToolConfig: true, GuardCells: true, GuardByAgentSpec: true}
	case acpRuntimes[rt]:
		// The driver resumes an agent that ended (the `G7` cell), so D2 has to
		// keep it from starting, as it does on Codex.
		return RuntimeTraits{ProjectToolConfig: true, GuardCells: true, HoldsSends: true, ServerProgram: "acp",
			RestartsItself: true}
	}
	return RuntimeTraits{}
}

// OpenSandbox is the sandbox a create names when a cell asks for none of its
// own and the runtime will not start a session without one: the network open,
// which is the only network such a runtime declares.
func OpenSandbox() map[string]any { return map[string]any{"network": "open"} }

// PeakSeats is how many seats of one runtime on one machine a case holds at
// once. A case id may carry a suffix (`F4-s4`), which is ignored. C3 takes every
// free seat and reads the count itself.
func PeakSeats(caseID string) int {
	id, _, _ := strings.Cut(caseID, "-")
	switch id {
	case "F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9", "F10", "X4", "C11":
		// F1 leaves its session open for the cases after it, and they open one
		// of their own; X4 has both ends on this runtime.
		return 2
	case "C8":
		return 0
	}
	return 1
}

// SeatlessFirst returns the rows with those of runtimes that need no seat
// first, each group in the order given.
func SeatlessFirst(rows []RuntimeRow) []RuntimeRow {
	out := make([]RuntimeRow, 0, len(rows))
	for _, seated := range []bool{false, true} {
		for _, r := range rows {
			if Traits(r.Runtime).Seats == seated {
				out = append(out, r)
			}
		}
	}
	return out
}

// SeatRuntimes returns the runtimes among the rows that need a seat.
func SeatRuntimes(rows []RuntimeRow) []RuntimeID {
	var out []RuntimeID
	for _, r := range rows {
		if Traits(r.Runtime).Seats {
			out = append(out, r.Runtime)
		}
	}
	return out
}

// SkipsNetworkRow reports whether ADR 901 §10 skips a sandbox row of a runtime
// outright: `S6` and `S7` ask what a closed network reaches, and the runtime
// that needs a sandbox does not declare `closed`. Once it declares it they run.
func SkipsNetworkRow(rt RuntimeID, row string, declaresClosed bool) bool {
	return Traits(rt).NeedsSandbox && !declaresClosed && (row == "S6" || row == "S7")
}
