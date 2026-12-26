package tmux

import (
	"encoding/json"
	"testing"

	"github.com/futurelastic/muster/internal/compat"
	"github.com/futurelastic/muster/internal/nextturn"
)

// muster #718: only a runtime that names both running helpers, and none once they
// have ended, passes F-STOPTASKS.
func TestCompatStopTasks_OnlyWhatRunsIsListed(t *testing.T) {
	const (
		both = `{"background_tasks":[{"type":"shell","status":"running"},{"type":"subagent","status":"running"}]}`
		one  = `{"background_tasks":[{"type":"shell","status":"running"}]}`
		none = `{"background_tasks":[]}`
	)
	for name, tc := range map[string]struct {
		stops []string
		want  compat.Verdict
	}{
		"both, then none":       {[]string{both, none}, compat.Passed("")},
		"one after the other":   {[]string{both, one, none}, compat.Passed("")},
		"one is left out":       {[]string{one, none}, compat.Failed("")},
		"none is ever listed":   {[]string{none, none}, compat.Failed("")},
		"no list":               {[]string{`{}`, `{}`}, compat.Failed("")},
		"never cleared":         {[]string{both, one}, compat.Failed("")},
		"no turn at the end":    {[]string{both}, compat.Failed("")},
		"the hook did not run":  {nil, compat.Failed("")},
		"the model was not met": {nil, compat.Errored("")},
	} {
		h := &compatHarness{}
		if name != "the model was not met" {
			h.ev.stopTasks.requests = 1
		}
		for _, raw := range tc.stops {
			var in nextturn.HookInput
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				t.Fatal(err)
			}
			h.ev.stopTasks.stops = append(h.ev.stopTasks.stops, in)
		}
		got := h.evalStopTasks()
		got.Detail, tc.want.Detail = "", ""
		if got != tc.want {
			t.Errorf("%s: verdict %+v, want %+v", name, got, tc.want)
		}
	}
}
