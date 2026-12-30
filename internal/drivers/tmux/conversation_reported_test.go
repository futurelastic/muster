package tmux

import (
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/nextturn"
)

// #1020: the runtime's own hook report of a session's conversation, as a third
// source beside the name record and the per-process record.

type reportBox struct {
	rep nextturn.ConversationReport
	ok  bool
	// reads counts calls, for tests that must not read on a peeked hit.
	reads int
}

func (b *reportBox) reader() func(conversationKey, string, string, int) (nextturn.ConversationReport, bool) {
	return func(conversationKey, string, string, int) (nextturn.ConversationReport, bool) {
		b.reads++
		return b.rep, b.ok
	}
}

var reportNow = time.Unix(1785760100, 0)

func newReportStore(t *testing.T, root string, box *reportBox) *conversationStore {
	t.Helper()
	s := newConversationStore(root)
	s.now = func() time.Time { return reportNow }
	s.reported = box.reader()
	return s
}

func reportAt(id, first string, ended []string, at time.Time) nextturn.ConversationReport {
	return nextturn.ConversationReport{First: first, Current: id, Ended: ended, At: at}
}

func TestConversationReportAnswersAnUntitledSession(t *testing.T) {
	root := t.TempDir()
	box := &reportBox{ok: true, rep: reportAt(resumedConv, resumedConv, nil, reportNow)}
	s := newReportStore(t, root, box)

	got := s.lookup(conversationKey{pane: "%1", created: sessionStart}, "/work/alpha", "alpha💬", sessionStart,
		processGeneration{pid: 100}, liveConversationSource{})
	if got == nil || !got.Known || got.ID != resumedConv {
		t.Fatalf("a report from the session's own hook must answer for an untitled session, got %+v", got)
	}
	if !strings.Contains(got.Evidence, hookReportSource) {
		t.Errorf("evidence must name the hook report: %q", got.Evidence)
	}
	if strings.Contains(got.Evidence, "per-process record, start time corroborated") {
		t.Errorf("evidence must not claim a per-process corroboration that did not happen: %q", got.Evidence)
	}
	if got.Source != fleet.ConversationDerived {
		t.Errorf("Source must stay %q, got %q", fleet.ConversationDerived, got.Source)
	}
}

func TestConversationReportAfterClearNeverReturnsOldConversation(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", resumedConv, "alpha💬", sessionStart.Add(4*time.Second))
	box := &reportBox{ok: true, rep: reportAt(clearedConv, resumedConv, []string{resumedConv}, reportNow)}
	s := newReportStore(t, root, box)

	key := conversationKey{pane: "%1", created: sessionStart}
	for i := 0; i < 3; i++ {
		got := s.lookup(key, "/work/alpha", "alpha💬", sessionStart, processGeneration{pid: 100}, liveConversationSource{})
		if got == nil || !got.Known || got.ID != clearedConv {
			t.Fatalf("lookup %d after /clear = %+v, want %s", i, got, clearedConv)
		}
	}
	// Even within the intent's 30 minutes, the old request no longer overlays
	// the answer the report superseded.
	resolved := fleet.ResolvedConversation(clearedConv, fleet.ConversationDerived, "test")
	rep, _ := s.readConversationReport(key, "/work/alpha", "alpha💬", 100)
	overlaid := conversationIntentAfterReport(resumedConv, resolved, rep, true)
	if overlaid == nil || overlaid.ID != clearedConv || overlaid != resolved {
		t.Fatalf("an intent for the left conversation must let the resolved answer stand, got %+v", overlaid)
	}
}

func TestConversationReportResumeAfterClearIsHonoured(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", resumedConv, "alpha💬", sessionStart.Add(4*time.Second))
	box := &reportBox{ok: true, rep: reportAt(resumedConv, resumedConv, []string{clearedConv}, reportNow)}
	s := newReportStore(t, root, box)

	got := s.lookup(conversationKey{pane: "%1", created: sessionStart}, "/work/alpha", "alpha💬", sessionStart,
		processGeneration{pid: 100}, liveConversationSource{})
	if got == nil || !got.Known || got.ID != resumedConv {
		t.Fatalf("a resumed conversation must resolve from the report, got %+v", got)
	}
	rep, _ := s.readConversationReport(conversationKey{pane: "%1", created: sessionStart}, "/work/alpha", "alpha💬", 100)
	out := resumeOutcomeAfterReport(clearedConv, got, rep, true)
	if out == nil || out.Honoured == nil || !*out.Honoured {
		t.Fatalf("resuming past the report's current conversation is not honoured: %+v", out)
	}
	if !strings.Contains(out.Evidence, "honoured; the session has since started another conversation") {
		t.Errorf("evidence must state the reason: %q", out.Evidence)
	}
}

func TestConversationReportAnswersWithoutAUsablePerProcessRecord(t *testing.T) {
	root := t.TempDir()
	box := &reportBox{ok: true, rep: reportAt(otherConv, otherConv, nil, reportNow)}
	s := newReportStore(t, root, box)

	// A per-process source that answers with no conversation, and no peek.
	got := s.lookup(conversationKey{pane: "%1", created: sessionStart}, "/work/alpha", "alpha💬", sessionStart,
		processGeneration{pid: 100}, liveUnable("the record names another working directory"))
	if got == nil || !got.Known || got.ID != otherConv {
		t.Fatalf("the report must answer when the per-process record could not, got %+v", got)
	}
	if !strings.Contains(got.Evidence, hookReportSource) || !strings.Contains(got.Evidence, "per-process record was not used") {
		t.Errorf("evidence must give both sources: %q", got.Evidence)
	}
	if strings.Contains(got.Evidence, "per-process record, start time corroborated") {
		t.Errorf("evidence must not claim corroboration: %q", got.Evidence)
	}
}

func TestConversationReportDoesNotOverrideAUsablePerProcessRecord(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", resumedConv, "alpha💬", sessionStart.Add(-72*time.Hour))
	box := &reportBox{ok: true, rep: reportAt(clearedConv, resumedConv, []string{resumedConv}, reportNow)}
	s := newReportStore(t, root, box)

	got := s.lookup(conversationKey{pane: "%1", created: sessionStart}, "/work/alpha", "alpha💬", sessionStart,
		processGeneration{pid: 100}, liveAnswering(otherConv, processStart))
	if got == nil || !got.Known || got.ID != otherConv {
		t.Fatalf("the corroborated per-process record must stay first, got %+v", got)
	}
	if !strings.Contains(got.Evidence, "per-process record, start time corroborated") {
		t.Errorf("evidence must still name the per-process rule: %q", got.Evidence)
	}
}

func TestConversationReportRejectsBadIdsAndCapsEnded(t *testing.T) {
	for _, tc := range []struct {
		name string
		rep  nextturn.ConversationReport
	}{
		{"not a uuid", reportAt("conv-1", "conv-1", nil, reportNow)},
		{"escapes", reportAt("../../outside", "../../outside", nil, reportNow)},
		{"no current", reportAt("", resumedConv, nil, reportNow)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newReportStore(t, t.TempDir(), &reportBox{ok: true, rep: tc.rep})
			got := s.lookup(conversationKey{pane: "%1", created: sessionStart}, "/work/alpha", "alpha💬", sessionStart,
				processGeneration{pid: 100}, liveConversationSource{})
			if got == nil || got.Known {
				t.Fatalf("a report %s must not answer, got %+v", tc.name, got)
			}
		})
	}

	// Only the last 16 ended ids are kept, and bad ones among them dropped.
	var ended []string
	for i := 0; i < 20; i++ {
		ended = append(ended, uuidForTest(i))
	}
	ended = append(ended, "not-a-uuid", otherConv)
	rep := reportAt(clearedConv, uuidForTest(19), ended, reportNow)
	s := newReportStore(t, t.TempDir(), &reportBox{ok: true, rep: rep})
	got, ok := s.readConversationReport(conversationKey{pane: "%1", created: sessionStart}, "/work/alpha", "alpha💬", 100)
	if !ok {
		t.Fatalf("valid report refused")
	}
	if len(got.ended) > maxReportedEnded {
		t.Errorf("kept %d ended ids, want at most %d", len(got.ended), maxReportedEnded)
	}
	for _, id := range got.ended {
		if id == "not-a-uuid" || !uuidShaped(id) {
			t.Errorf("invalid id kept: %q", id)
		}
	}
	if !got.supersedes(uuidForTest(19)) || !got.supersedes(otherConv) || got.supersedes(uuidForTest(0)) {
		t.Errorf("ended ids after cap/validation wrong: %+v", got.ended)
	}
}

func uuidForTest(i int) string {
	const hex = "0123456789abcdef"
	tail := string([]byte{hex[(i>>4)&15], hex[i&15], hex[(i>>8)&15], hex[(i>>12)&15]})
	return "00000000-0000-4000-8000-00000000" + tail
}

func TestConversationReportRelaunchBeforeReadAcceptsNewReportAndRefusesStale(t *testing.T) {
	root := t.TempDir()
	t1 := reportNow
	box := &reportBox{ok: true, rep: reportAt(resumedConv, resumedConv, nil, t1)}
	s := newReportStore(t, root, box)
	key := conversationKey{pane: "%1", created: sessionStart}
	oldStart := time.Unix(1785600000, 0)
	newStart := oldStart.Add(time.Minute)

	// Establish the old process's answer with a report read, so its last
	// observed report time is t1.
	first := s.lookup(key, "/work/alpha", "alpha💬", sessionStart,
		processGeneration{pid: 100, startedAt: oldStart}, liveAnswering(resumedConv, oldStart))
	if first == nil || !first.Known || first.ID != resumedConv {
		t.Fatalf("precondition: %+v", first)
	}

	// The process is replaced and its startup report, written after t1, is
	// already on disk when the replacement is first noticed.
	box.rep = reportAt(resumedConv, resumedConv, nil, t1.Add(time.Second))
	got := s.lookup(key, "/work/alpha", "alpha💬", sessionStart,
		processGeneration{pid: 200, startedAt: newStart}, liveConversationSource{})
	if got == nil || !got.Known || got.ID != resumedConv {
		t.Fatalf("a report newer than the retirement must bring the conversation back, got %+v", got)
	}

	// A stale report left by the replaced process is refused after a
	// replacement when the old answer's report time is known.
	oldStart2 := oldStart.Add(2 * time.Minute)
	newStart2 := oldStart.Add(3 * time.Minute)
	box.rep = reportAt(otherConv, otherConv, nil, t1)
	s2 := newReportStore(t, root, box)
	pre := s2.lookup(key, "/work/alpha", "alpha💬", sessionStart,
		processGeneration{pid: 300, startedAt: oldStart2}, liveAnswering(otherConv, oldStart2))
	if pre == nil || !pre.Known {
		t.Fatalf("precondition: %+v", pre)
	}
	// Same report time as the old answer: not newer, so refused.
	got = s2.lookup(key, "/work/alpha", "alpha💬", sessionStart,
		processGeneration{pid: 400, startedAt: newStart2}, liveConversationSource{})
	if got != nil && got.Known && got.ID == otherConv {
		t.Fatalf("a stale report must not revive the replaced process's conversation: %+v", got)
	}
}
