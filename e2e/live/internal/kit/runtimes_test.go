package kit

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestSeatlessRuntimesLeadThePairs(t *testing.T) {
	rows := []RuntimeRow{{Runtime: RuntimeCodex}, {Runtime: "claude-code-tmux"}, {Runtime: "opencode"}}
	got := SeatlessFirst(rows)
	if len(got) != 3 || got[0].Runtime != "claude-code-tmux" || got[1].Runtime != "opencode" || got[2].Runtime != RuntimeCodex {
		t.Fatalf("order = %+v", got)
	}
	if seated := SeatRuntimes(rows); len(seated) != 1 || seated[0] != RuntimeCodex {
		t.Fatalf("seated = %v", seated)
	}
}

func TestOnlyASeatRuntimeHasTraits(t *testing.T) {
	if Traits("claude-code-tmux") != (RuntimeTraits{}) {
		t.Error("claude-code-tmux has traits")
	}
	if c := Traits(RuntimeCodex); !c.NeedsSandbox || !c.Seats || c.ServerProgram == "" ||
		!c.GuardCells || c.GuardByAgentSpec || c.ProjectToolConfig || c.HoldsSends {
		t.Errorf("codex traits = %+v", c)
	}
}

// TestEveryAddedCellIsDocumented keeps the run's cells and its document
// together: each has a row of its own in docs/live-suite.md.
func TestEveryAddedCellIsDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../../../docs/live-suite.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range append(slices.Clone(CodexCellIDs), "D4") {
		if !strings.Contains(string(doc), "\n| `"+id+"` |") {
			t.Errorf("docs/live-suite.md has no row for %s", id)
		}
	}
}

func TestSkipsNetworkRow(t *testing.T) {
	for _, c := range []struct {
		rt     RuntimeID
		row    string
		closed bool
		want   bool
	}{
		{RuntimeCodex, "S6", false, true},
		{RuntimeCodex, "S7", false, true},
		{RuntimeCodex, "S8", false, false},
		{RuntimeCodex, "S6", true, false},
		{"opencode", "S6", false, false},
	} {
		if got := SkipsNetworkRow(c.rt, c.row, c.closed); got != c.want {
			t.Errorf("SkipsNetworkRow(%q, %q, %v) = %v", c.rt, c.row, c.closed, got)
		}
	}
}

func TestDeclareACP(t *testing.T) {
	t.Cleanup(func() { DeclareACP(nil) })
	if Traits("my-agent") != (RuntimeTraits{}) {
		t.Fatal("an undeclared id has traits")
	}
	DeclareACP([]RuntimeID{"my-agent"})
	got := Traits("my-agent")
	if !got.ProjectToolConfig || !got.GuardCells || !got.HoldsSends || got.GuardByAgentSpec || got.NoToolConfig {
		t.Errorf("acp traits: %+v", got)
	}
	if !IsServer("/opt/agent/opencode acp --hostname 127.0.0.1 --port 0", got.ServerProgram) {
		t.Error("the agent in its protocol mode is not found as the server")
	}
	if !got.RestartsItself {
		t.Error("an acp runtime starts an ended agent again, so D2 has to hold it")
	}
	if IsServer("/opt/agent/opencode serve --port 4096", got.ServerProgram) {
		t.Error("a native server is taken for an acp one")
	}
	native := Traits(RuntimeOpencode)
	if !native.GuardByAgentSpec || native.HoldsSends || native.ServerProgram != "" {
		t.Errorf("native traits: %+v", native)
	}
	DeclareACP(nil)
	if Traits("my-agent") != (RuntimeTraits{}) {
		t.Error("a new declaration keeps the old ids")
	}
}
