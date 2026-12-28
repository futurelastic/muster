package opencode

import "testing"

// muster #992: what a start reads as cut by the end of the service.
func TestCutReply_Judgement(t *testing.T) {
	aborted := func(id, parent, name string) wireMessageInfo {
		n := wireMessageInfo{ID: id, Role: "assistant", ParentID: parent, Error: &wireAssistantError{Name: name}}
		n.Time.Completed = 1
		return n
	}
	unfinished := wireMessageInfo{ID: "r", Role: "assistant", ParentID: "u"}
	abort := aborted("r", "u", abortedErrorName)
	finished := wireMessageInfo{ID: "r", Role: "assistant", ParentID: "u"}
	finished.Time.Completed = 1
	asked := func(ended string, a *recordedAbort) *sessionRecord {
		return &sessionRecord{Asked: &askedRecord{EndedReply: ended, Abort: a}}
	}

	for name, tc := range map[string]struct {
		rec  *sessionRecord
		n    wireMessageInfo
		want bool
	}{
		"aborted with no abort recorded":  {asked("", nil), abort, true},
		"unfinished with no abort":        {asked("", nil), unfinished, true},
		"nothing was kept":                {&sessionRecord{}, abort, false},
		"it had ended before":             {asked("r", nil), abort, false},
		"an earlier start judged it":      {&sessionRecord{CutReply: "r"}, abort, true},
		"judged, then an idle abort":      {&sessionRecord{CutReply: "r", Asked: &askedRecord{Abort: &recordedAbort{}}}, abort, true},
		"the abort names the reply":       {asked("", &recordedAbort{Reply: "r"}), abort, false},
		"the abort names its turn":        {asked("", &recordedAbort{Turn: "u"}), abort, false},
		"an abort that could not be told": {asked("", &recordedAbort{}), abort, false},
		"an abort of an earlier turn":     {asked("", &recordedAbort{Reply: "old", Turn: "before"}), abort, true},
		"the reply names no turn":         {asked("", &recordedAbort{Turn: "u"}), aborted("r", "", abortedErrorName), false},
		"the runtime's own failure":       {asked("", nil), aborted("r", "u", "APIError"), false},
		"the runtime's failure, was cut":  {&sessionRecord{CutReply: "r"}, aborted("r", "u", "APIError"), false},
		"it finished":                     {&sessionRecord{CutReply: "r"}, finished, false},
		"a caller's message":              {asked("", nil), wireMessageInfo{ID: "u", Role: "user"}, false},
		"a reply without an id":           {asked("", nil), aborted("", "u", abortedErrorName), false},
	} {
		if got := cutByRestart(tc.rec, tc.n); got != tc.want {
			t.Errorf("%s: cut = %v, want %v", name, got, tc.want)
		}
	}
}
