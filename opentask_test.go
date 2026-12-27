package fleet

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// muster #963: "none" and "not known" are two answers, and they stay two on the
// wire and back, which is what a relayed read depends on.
func TestOpenTasksNoneAndNotKnownStayApartOnTheWire(t *testing.T) {
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, c := range []struct {
		name  string
		tasks []OpenTask
		wire  string // "" when the field must be absent
	}{
		{"not known", nil, ""},
		{"none", []OpenTask{}, `"openTasks":[]`},
		{"one", []OpenTask{{ID: "t1", Kind: OpenTaskShell, Tool: "Bash", Since: since}},
			`"openTasks":[{"id":"t1","kind":"shell","tool":"Bash","since":"2026-01-02T03:04:05Z"}]`},
		{"a kind this build does not know", []OpenTask{{ID: "t2", Kind: "later", Tool: "X", Since: since}},
			`"openTasks":[{"id":"t2","kind":"later","tool":"X","since":"2026-01-02T03:04:05Z"}]`},
	} {
		b, err := json.Marshal(SessionState{Status: StatusIdle, Confidence: ConfidenceObserved, OpenTasks: c.tasks})
		if err != nil {
			t.Fatal(err)
		}
		if c.wire == "" && strings.Contains(string(b), "openTasks") || !strings.Contains(string(b), c.wire) {
			t.Errorf("%s: wire is %s", c.name, b)
		}
		var back SessionState
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if (back.OpenTasks == nil) != (c.tasks == nil) || len(back.OpenTasks) != len(c.tasks) {
			t.Errorf("%s: came back as %#v", c.name, back.OpenTasks)
		}
	}
}
