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
	if Traits("opencode") != (RuntimeTraits{}) {
		t.Error("opencode has traits")
	}
	if c := Traits(RuntimeCodex); !c.NeedsSandbox || !c.Seats || c.ServerProgram == "" {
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
