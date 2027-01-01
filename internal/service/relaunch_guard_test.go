package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// The guards of a paced relaunch (muster #714) against losing a session,
// bringing one back with less confinement, or answering for a person.

// blockSaves makes every write of the runs' document fail, whoever runs the
// tests: a directory with something in it cannot be replaced by a file.
func blockSaves(t *testing.T, dir string) (unblock func()) {
	t.Helper()
	doc := filepath.Join(dir, relaunchStateName+".json")
	old, readErr := os.ReadFile(doc)
	_ = os.Remove(doc)
	if err := os.MkdirAll(filepath.Join(doc, "blocked"), 0o700); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.RemoveAll(doc); err != nil {
			t.Fatal(err)
		}
		if readErr == nil {
			if err := os.WriteFile(doc, old, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRelaunch_NothingIsClosedUnlessTheRunIsOnDisk(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(6)
	id := r.start(`{}`).ID
	unblock := blockSaves(t, r.dir)
	r.steps(8)
	if got := r.d.closedNames(); len(got) != 0 {
		t.Fatalf("closed %v with nothing on disk", got)
	}
	run := r.get(id)
	if run.Status != fleet.RelaunchStopped || run.Counts.Skipped != 6 || len(run.Warnings) == 0 {
		t.Fatalf("status=%s counts=%+v warnings=%v", run.Status, run.Counts, run.Warnings)
	}
	if r.svc.relaunch.marked(rlKind, "s01") {
		t.Fatal("the mark was left on")
	}
	// The stop reaches the disk as soon as the disk takes it, so a restart does
	// not take the run up again.
	unblock()
	r.step()
	r2 := bootRlRig(t, r.dir, r.d.clone(), r.clock, r.cwd, tokenCfg())
	r2.steps(8)
	if got := r2.get(id); got.Status != fleet.RelaunchStopped {
		t.Fatalf("after a restart: %s", got.Status)
	}
}

func TestRelaunch_ARunThatCannotBeSavedIsNotStarted(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	unblock := blockSaves(t, r.dir)
	code, raw := r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", testToken, `{}`,
		map[string]string{"Idempotency-Key": "unsaved"})
	if code != http.StatusGatewayTimeout {
		t.Fatalf("start = %d %s, want 504", code, raw)
	}
	r.steps(8)
	if len(r.d.closedNames()) != 0 || len(r.svc.relaunch.runs) != 0 {
		t.Fatalf("closed=%v runs=%d", r.d.closedNames(), len(r.svc.relaunch.runs))
	}
	// The same key starts it once the disk is back.
	unblock()
	code, raw = r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", testToken, `{}`,
		map[string]string{"Idempotency-Key": "unsaved"})
	if code != http.StatusAccepted {
		t.Fatalf("retry = %d %s", code, raw)
	}
}

func TestRelaunch_ACancelThatCannotBeSavedSaysSo(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	id := r.start(`{}`).ID
	blockSaves(t, r.dir)
	code, raw := r.call(http.MethodDelete, "/v1/runtimes/rl/relaunch/"+id, testToken, "", nil)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("cancel = %d %s, want 504", code, raw)
	}
	r.steps(8)
	if len(r.d.closedNames()) != 0 {
		t.Fatalf("closed %v after the cancel", r.d.closedNames())
	}
	// Asked again with the run already ended in memory, it still says so.
	if code, raw := r.call(http.MethodDelete, "/v1/runtimes/rl/relaunch/"+id, testToken, "", nil); code != http.StatusGatewayTimeout {
		t.Fatalf("second cancel = %d %s, want 504", code, raw)
	}
}

// A required sandbox scoped to an agent still applies to a renamed session,
// and the name it comes back under is the one it has.
func TestRelaunch_AnAgentScopedSandboxSurvivesARename(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	if err := r.svc.SetCreatePolicy(createpolicy.Policy{
		sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{Agents: []string{"builder"}}, workProfile)}); err != nil {
		t.Fatal(err)
	}
	r.create("work", `"agent":"builder"`)
	if r.d.createdSpecs()[0].spec.Sandbox == nil {
		t.Fatal("the rule did not apply to the first create")
	}
	r.d.reset()
	r.renameIn("work", "plain")
	r.svc.history.renamed(rlKind, "work", "plain", r.svc.history.now())
	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "plain"); row.State != fleet.RelaunchRowResumed {
		t.Fatalf("row = %+v", row)
	}
	spec := r.d.createdSpecs()[0].spec
	if spec.Sandbox == nil || spec.Name != "plain" || spec.Agent != "builder" {
		t.Fatalf("sandbox=%+v name=%q agent=%q", spec.Sandbox, spec.Name, spec.Agent)
	}
	if rec, ok := r.svc.history.seenRecipe(rlKind, "plain"); !ok || rec.Launch.Recipe.Agent != "builder" {
		t.Fatalf("the recipe lost the agent: %+v", rec)
	}
}

// What the listing shows running in a sandbox is never brought back without one,
// whatever the caller asks to assume.
func TestRelaunch_ASandboxedSessionIsNotClosedIfItWouldComeBackWithout(t *testing.T) {
	for name, forget := range map[string]bool{"unrecorded, assumed ordinary": true, "recorded without one": false} {
		t.Run(name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(1)
			st := idleState()
			st.Sandbox = &fleet.SandboxState{}
			r.d.setState("s01", st)
			if forget {
				delete(r.svc.history.seen, labelKey{rlKind, "s01"})
			}
			run := r.finish(r.start(`{"assumeOrdinaryLaunch":true}`).ID)
			if row := rowOf(t, run, "s01"); row.Reason != fleet.RelaunchSandboxLost || row.Closed {
				t.Fatalf("row = %+v", row)
			}
			if len(r.d.closedNames()) != 0 {
				t.Fatal("closed")
			}
		})
	}
}

// The policy that gave a session its sandbox is gone by the time it is created
// again: it is not started without one.
func TestRelaunch_ACreateThatWouldDropTheSandboxIsNotMade(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	if err := r.svc.SetCreatePolicy(createpolicy.Policy{
		sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, workProfile)}); err != nil {
		t.Fatal(err)
	}
	r.sessions(1)
	st := idleState()
	st.Sandbox = &fleet.SandboxState{}
	r.d.setState("s01", st)
	var dir string
	var left *rlDriver
	r.d.afterClose = func(string) { dir, left = pictureOf(t, r) }
	id := r.start(`{}`).ID
	r.finish(id)

	r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
	run := r2.finish(id)
	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowFailed || row.Reason != fleet.RelaunchSandboxLost || run.Counts.Lost != 1 {
		t.Fatalf("row = %+v counts=%+v", row, run.Counts)
	}
	if len(left.names()) != 0 {
		t.Fatalf("started %v without its sandbox", left.names())
	}
}

func TestRelaunch_TheNewSessionIsNotInAWiderPermissionMode(t *testing.T) {
	mode := func(m fleet.PermissionModeState) func(r *rlRig) {
		return func(r *rlRig) {
			st := idleState()
			st.PermissionMode = m
			r.d.setState("s01", st)
		}
	}
	// noRecord drops what the service saw and recorded of the session.
	noRecord := func(r *rlRig) {
		r.svc.history.mu.Lock()
		delete(r.svc.history.seen, labelKey{rlKind, "s01"})
		clear(r.svc.history.launches)
		r.svc.history.mu.Unlock()
	}
	cases := map[string]struct {
		create, body string
		arrange      []func(r *rlRig)
		want         string
		skip         bool
	}{
		"read as default":                   {want: "default"},
		"read as bypass":                    {arrange: []func(r *rlRig){mode(fleet.PermissionModeBypass)}, want: fleet.PermissionModeBypass},
		"not read, default asked by name":   {create: `"permissionMode":"default"`, arrange: []func(r *rlRig){mode("")}, want: "default"},
		"not read, nothing recorded":        {arrange: []func(r *rlRig){mode(""), noRecord}, body: `{"assumeOrdinaryLaunch":true}`, skip: true},
		"not read, create named no mode":    {arrange: []func(r *rlRig){mode("")}, skip: true},
		"read as a mode no create can name": {arrange: []func(r *rlRig){mode(fleet.PermissionModePlan)}, skip: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.create("s01", c.create)
			r.d.reset()
			for _, f := range c.arrange {
				f(r)
			}
			body := c.body
			if body == "" {
				body = `{}`
			}
			run := r.finish(r.start(body).ID)
			row := rowOf(t, run, "s01")
			if c.skip {
				if row.Reason != fleet.RelaunchModeUnknown || len(r.d.closedNames()) != 0 {
					t.Fatalf("row = %+v closed=%v", row, r.d.closedNames())
				}
				return
			}
			if row.State != fleet.RelaunchRowResumed {
				t.Fatalf("row = %+v", row)
			}
			if got := r.d.createdSpecs()[0].spec.PermissionMode; got != c.want {
				t.Fatalf("mode asked for = %q, want %q", got, c.want)
			}
		})
	}
}

// question is a prompt with no kind, as a runtime reports one it cannot class.
func question(options ...string) fleet.SessionState {
	st := fleet.ObservedState(fleet.StatusWaitingInput, "fake", nil)
	st.WaitingOn = fleet.WaitingPrompt
	st.Prompt = &fleet.SessionPrompt{Question: "What now?", Options: options, Nonce: "q1"}
	return st
}

func TestRelaunch_AnAgentsOwnQuestionIsNeverAnswered(t *testing.T) {
	for name, st := range map[string]fleet.SessionState{
		"an option that only begins like the menu's": question("Retry now and overwrite the table", "Leave it"),
		"a question offering free text":              question("Retry now", "Leave it", "Type something."),
		"a question offering a chat":                 question("Retry now", "Chat about this"),
		"two of them":                                question("Retry now", "Retry now"),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(1)
			r.d.onStart = func(_ string, got *fleet.SessionState) { *got = st }
			run := r.finish(r.start(`{}`).ID)
			if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowHeld || len(r.d.responds) != 0 {
				t.Fatalf("row = %+v responds=%+v", row, r.d.responds)
			}
		})
	}
}

// Whatever a session shows first after a restart of the service, even the
// startup menu itself, is left for a person.
func TestRelaunch_APromptFirstSeenAfterARestartIsNotAnswered(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.onStart = func(_ string, st *fleet.SessionState) {
		*st = fleet.ObservedState(fleet.StatusStarting, "fake", nil)
	}
	id := r.start(`{}`).ID
	r.steps(4)
	if row := rowOf(t, r.get(id), "s01"); row.State != fleet.RelaunchRowSettling {
		t.Fatalf("row = %+v", row)
	}
	dir, left := pictureOf(t, r)
	left.setState("s01", menuState("n1"))
	r.clock.advance(2 * time.Hour)
	r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
	run := r2.finish(id)
	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowHeld || row.Reason != fleet.RelaunchStartupMenu || len(left.responds) != 0 {
		t.Fatalf("row = %+v responds=%+v", row, left.responds)
	}
}

// Busy sessions under at-idle are judged from the listing: no read of each one,
// and nothing written while nothing changes.
func TestRelaunch_WaitingForBusySessionsCostsNoReadsAndNoWrites(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(60)
	for _, n := range r.d.names() {
		r.d.setState(n, fleet.ObservedState(fleet.StatusWorking, "fake", nil))
	}
	id := r.start(`{"when":"at-idle"}`).ID
	r.steps(2)
	reads := 0
	r.d.stateRead = func(string) { reads++ }
	doc := filepath.Join(r.dir, relaunchStateName+".json")
	before, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		r.svc.relaunchStep(context.Background())
		r.clock.advance(time.Second)
	}
	after, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	// Every write replaces the file, so the same file means no write.
	if reads != 0 || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("reads=%d rewritten=%v", reads, !os.SameFile(before, after))
	}
	if run := r.get(id); run.Counts.Waiting != 60 {
		t.Fatalf("counts = %+v", run.Counts)
	}
}

// twin puts a second live session holding conversation in the runtime.
func twin(r *rlRig, d *rlDriver, name, conversation string) {
	started := r.clock.now().Truncate(time.Second).Add(time.Second)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessions[name] = &rlSession{state: idleState(), s: fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "testbox", ID: name, Name: name},
		Runtime:    rlKind, Cwd: fleet.AbsolutePath(r.cwd), StartedAt: &started,
		Conversation: &fleet.ConversationRef{Known: true, ID: conversation},
	}}
}

func TestRelaunch_AConversationIsNeverRunTwice(t *testing.T) {
	t.Run("already live before the close", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		twin(r, r.d, "other", r.d.sessions["s01"].s.Conversation.ID)
		run := r.finish(r.start(`{"sessions":["s01"]}`).ID)
		if row := rowOf(t, run, "s01"); row.Reason != fleet.RelaunchConversationLive || len(r.d.closedNames()) != 0 {
			t.Fatalf("row = %+v closed=%v", row, r.d.closedNames())
		}
	})
	t.Run("resumed by someone else after the close", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		conv := r.d.sessions["s01"].s.Conversation.ID
		r.d.afterClose = func(string) { twin(r, r.d, "other", conv) }
		run := r.finish(r.start(`{}`).ID)
		row := rowOf(t, run, "s01")
		if row.Reason != fleet.RelaunchConversationLive || row.NewSession != "other" || run.Counts.Lost != 0 {
			t.Fatalf("row = %+v counts=%+v", row, run.Counts)
		}
		if len(r.d.createdSpecs()) != 0 {
			t.Fatalf("created %+v", r.d.createdSpecs())
		}
	})
}

func TestRelaunch_AStopInTheMiddleOfABatchClosesNoFurtherSession(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(4)
	r.d.afterClose = func(string) {
		rr := r.svc.relaunch
		rr.mu.Lock()
		rr.closed = true // what StopRelaunches sets
		rr.mu.Unlock()
	}
	r.start(`{}`)
	r.steps(6)
	if got := r.d.closedNames(); !slices.Equal(got, []string{"s01"}) {
		t.Fatalf("closed = %v, want only the one already being closed", got)
	}
	if len(r.d.names()) != 4 {
		t.Fatalf("live = %v: the closed one was not brought back", r.d.names())
	}
}

func TestRelaunch_ASessionThatExitsAtOnceIsCountedLost(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.afterCreate = func(name string) {
		r.d.mu.Lock()
		delete(r.d.sessions, name)
		r.d.mu.Unlock()
	}
	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "s01"); row.Reason != fleet.RelaunchExited || run.Counts.Lost != 1 {
		t.Fatalf("row = %+v counts=%+v", row, run.Counts)
	}
}

// A session left on the startup menu is looked at every second between answers;
// looking writes nothing.
func TestRelaunch_WatchingAMenuWritesNothing(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.onStart = func(_ string, st *fleet.SessionState) { *st = menuState("n") }
	r.d.onRespond = func(*rlSession) {}
	id := r.start(`{}`).ID
	for range 20 {
		r.steps(1)
		if len(r.d.responds) == 1 {
			break
		}
	}
	doc := filepath.Join(r.dir, relaunchStateName+".json")
	before, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		r.svc.relaunchStep(context.Background())
		r.clock.advance(time.Second)
	}
	after, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.d.responds) != 1 || !os.SameFile(before, after) {
		t.Fatalf("responds=%d rewritten=%v row=%+v", len(r.d.responds), !os.SameFile(before, after), rowOf(t, r.get(id), "s01"))
	}
}

// Every listing, read, close and create a run makes is counted as the run's, the
// listing that starts it included.
func TestRelaunch_ItsPassesAreNamedAsItsOwn(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	r.d.onStart = func(_ string, st *fleet.SessionState) { *st = menuState("n") }
	r.d.mu.Lock()
	r.d.reasons = nil
	r.d.mu.Unlock()
	r.finish(r.start(`{}`).ID)
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if len(r.d.reasons) != 1 || r.d.reasons[driver.PassRelaunch] == 0 {
		t.Fatalf("passes by reason = %v, want every one relaunch", r.d.reasons)
	}
}

// The guards below are against closing a session over the background work it
// still waits for (muster #973).

func openTask(kind fleet.OpenTaskKind, id string) []fleet.OpenTask {
	return []fleet.OpenTask{{ID: id, Kind: kind, Tool: "Tool-" + id}}
}

// wantRow checks one row's state and reason.
func wantRow(t *testing.T, run fleet.RelaunchRun, id string, st fleet.RelaunchRowState, reason string) fleet.RelaunchRow {
	t.Helper()
	row := rowOf(t, run, id)
	if row.State != st || row.Reason != reason {
		t.Fatalf("row = %+v, want %s %q", row, st, reason)
	}
	return row
}

func TestRelaunch_ASessionWithOpenTasksIsLeftUnderNow(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(5)
	kinds := map[string]fleet.OpenTaskKind{
		"s01": fleet.OpenTaskShell, "s02": fleet.OpenTaskMCP, "s03": fleet.OpenTaskAgent, "s04": "newer-kind",
	}
	for id, kind := range kinds {
		r.d.setTasks(id, openTask(kind, "t-"+id))
	}
	run := r.finish(r.start(`{}`).ID)
	for id, kind := range kinds {
		row := wantRow(t, run, id, fleet.RelaunchRowSkipped, fleet.RelaunchOpenTasks)
		if want := "open tasks: " + string(kind) + " t-" + id + " (Tool-t-" + id + ")"; row.Error != want {
			t.Errorf("%s error = %q, want %q", id, row.Error, want)
		}
	}
	wantRow(t, run, "s05", fleet.RelaunchRowResumed, "")
	if got := r.d.closedNames(); !slices.Equal(got, []string{"s05"}) {
		t.Fatalf("closed %v, want only the one with no open task", got)
	}
}

func TestRelaunch_IgnoreOpenTasksGoesAhead(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(3)
	r.d.setTasks("s01", openTask(fleet.OpenTaskShell, "a"))
	r.d.setTasks("s02", nil)
	r.d.setState("s03", fleet.ObservedState(fleet.StatusWorking, "fake", nil))
	run := r.finish(r.start(`{"ignoreOpenTasks":true}`).ID)
	wantRow(t, run, "s01", fleet.RelaunchRowResumed, "")
	wantRow(t, run, "s02", fleet.RelaunchRowResumed, "")
	wantRow(t, run, "s03", fleet.RelaunchRowSkipped, fleet.RelaunchWorking)
	if n := r.d.taskReadCount(); n != 0 {
		t.Fatalf("tasks were read %d times", n)
	}
}

func TestRelaunch_AtIdleWaitsForOpenTasksAndSaysSo(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.setTasks("s01", openTask(fleet.OpenTaskAgent, "a"))
	id := r.start(`{"when":"at-idle"}`).ID
	r.steps(120)
	row := wantRow(t, r.get(id), "s01", fleet.RelaunchRowWaiting, fleet.RelaunchOpenTasks)
	if !strings.Contains(row.Error, "agent a (Tool-a)") || len(r.d.closedNames()) != 0 {
		t.Fatalf("row = %+v closed=%v", row, r.d.closedNames())
	}
	if r.svc.relaunch.marked(rlKind, "s01") {
		t.Fatal("a session waiting on its tasks is held")
	}
	// A turn starts: the row no longer waits on tasks, and says nothing.
	r.d.setState("s01", fleet.ObservedState(fleet.StatusWorking, "fake", nil))
	r.steps(1)
	if row := wantRow(t, r.get(id), "s01", fleet.RelaunchRowWaiting, ""); row.Error != "" {
		t.Fatalf("row = %+v", row)
	}
	r.d.setState("s01", idleState())
	r.d.setTasks("s01", []fleet.OpenTask{})
	if row := wantRow(t, r.finish(id), "s01", fleet.RelaunchRowResumed, ""); row.Error != "" {
		t.Fatalf("row = %+v", row)
	}
}

func TestRelaunch_ANeverEndingShellEndsWithItsReason(t *testing.T) {
	for _, end := range []struct {
		reason string
		status fleet.RelaunchStatus
		cancel bool
	}{
		{fleet.RelaunchExpiredRow, fleet.RelaunchExpired, false},
		{fleet.RelaunchCancelledRow, fleet.RelaunchCancelled, true},
	} {
		t.Run(end.reason, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(2)
			r.d.setTasks("s01", openTask(fleet.OpenTaskShell, "dev-server"))
			id := r.start(`{"when":"at-idle","expiresInHours":1}`).ID
			r.steps(120)
			wantRow(t, r.get(id), "s02", fleet.RelaunchRowResumed, "")
			if end.cancel {
				if code, raw := r.call(http.MethodDelete, "/v1/runtimes/rl/relaunch/"+id, testToken, "", nil); code != http.StatusOK {
					t.Fatalf("cancel = %d %s", code, raw)
				}
			} else {
				r.clock.advance(time.Hour)
			}
			run := r.finish(id)
			row := wantRow(t, run, "s01", fleet.RelaunchRowSkipped, end.reason)
			if run.Status != end.status || !strings.Contains(row.Error, "dev-server") {
				t.Fatalf("status=%s row=%+v", run.Status, row)
			}
			if got := r.d.closedNames(); !slices.Equal(got, []string{"s02"}) {
				t.Fatalf("closed %v", got)
			}
		})
	}
}

func TestRelaunch_WaitingForOpenTasksIsThrottledAndWritesNothing(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(8)
	for _, n := range r.d.names() {
		r.d.setTasks(n, openTask(fleet.OpenTaskShell, "a"))
	}
	id := r.start(`{"when":"at-idle"}`).ID
	r.steps(2)
	states := 0
	r.d.stateRead = func(string) { states++ }
	tasks := r.d.taskReadCount()
	doc := filepath.Join(r.dir, relaunchStateName+".json")
	before, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	r.steps(25)
	after, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	if states != 0 || r.d.taskReadCount() != tasks || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("states=%d tasks=%d->%d rewritten=%v", states, tasks, r.d.taskReadCount(), !os.SameFile(before, after))
	}
	// Past the gap each is read once more, and an unchanged row is not written.
	r.steps(10)
	after, err = os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.d.taskReadCount() - tasks; got != 8 || !os.SameFile(before, after) {
		t.Fatalf("task reads = %d, rewritten=%v", got, !os.SameFile(before, after))
	}
	if run := r.get(id); run.Counts.Waiting != 8 {
		t.Fatalf("counts = %+v", run.Counts)
	}
}

func TestRelaunch_UnknownOpenTasksAreLookedAtAgain(t *testing.T) {
	for _, when := range []fleet.RelaunchWhen{fleet.RelaunchNow, fleet.RelaunchAtIdle} {
		body := `{"when":"` + string(when) + `"}`
		t.Run(string(when)+"/known in time", func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(1)
			r.d.setTasks("s01", nil)
			id := r.start(body).ID
			r.steps(20)
			wantRow(t, r.get(id), "s01", fleet.RelaunchRowWaiting, fleet.RelaunchOpenTasksUnknown)
			r.d.setTasks("s01", []fleet.OpenTask{})
			wantRow(t, r.finish(id), "s01", fleet.RelaunchRowResumed, "")
		})
		t.Run(string(when)+"/never known", func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(1)
			r.d.setTasks("s01", nil)
			id := r.start(body).ID
			r.steps(58)
			wantRow(t, r.get(id), "s01", fleet.RelaunchRowWaiting, fleet.RelaunchOpenTasksUnknown)
			r.steps(5)
			row := wantRow(t, r.get(id), "s01", fleet.RelaunchRowSkipped, fleet.RelaunchOpenTasksUnknown)
			if row.Error == "" || len(r.d.closedNames()) != 0 {
				t.Fatalf("row = %+v closed=%v", row, r.d.closedNames())
			}
		})
	}
	// The wait is for one stretch of not knowing: a turn in between starts it again.
	t.Run("a turn starts the wait again", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		r.d.setTasks("s01", nil)
		id := r.start(`{"when":"at-idle"}`).ID
		r.steps(50)
		r.d.setState("s01", fleet.ObservedState(fleet.StatusWorking, "fake", nil))
		r.steps(3)
		r.d.setState("s01", idleState())
		r.steps(30)
		wantRow(t, r.get(id), "s01", fleet.RelaunchRowWaiting, fleet.RelaunchOpenTasksUnknown)
	})
}

func TestRelaunch_ARuntimeThatCannotTellOpenTasksRelaunchesAsBefore(t *testing.T) {
	for _, c := range []struct {
		body     string
		warnings int
	}{{`{}`, 1}, {`{"ignoreOpenTasks":true}`, 0}} {
		r := newRlRig(t, tokenCfg())
		r.d.cannotTellTasks = true
		r.sessions(1)
		run := r.finish(r.start(c.body).ID)
		wantRow(t, run, "s01", fleet.RelaunchRowResumed, "")
		if len(run.Warnings) != c.warnings || r.d.taskReadCount() != 0 {
			t.Fatalf("%s: warnings=%v taskReads=%d", c.body, run.Warnings, r.d.taskReadCount())
		}
	}
}

func TestRelaunch_AFailedTaskReadIsNotNone(t *testing.T) {
	t.Run("now", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		r.d.taskReadFails = errors.New("the record is gone")
		run := r.finish(r.start(`{}`).ID)
		row := wantRow(t, run, "s01", fleet.RelaunchRowSkipped, fleet.RelaunchStateUnread)
		if row.Error != "the record is gone" || len(r.d.closedNames()) != 0 {
			t.Fatalf("row = %+v closed=%v", row, r.d.closedNames())
		}
	})
	t.Run("at-idle", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		r.d.taskReadFails = errors.New("the record is gone")
		id := r.start(`{"when":"at-idle"}`).ID
		r.steps(90)
		row := wantRow(t, r.get(id), "s01", fleet.RelaunchRowWaiting, fleet.RelaunchStateUnread)
		if row.Error != "the record is gone" || len(r.d.closedNames()) != 0 {
			t.Fatalf("row = %+v closed=%v", row, r.d.closedNames())
		}
		r.d.mu.Lock()
		r.d.taskReadFails = nil
		r.d.mu.Unlock()
		wantRow(t, r.finish(id), "s01", fleet.RelaunchRowResumed, "")
	})
}

func TestRelaunch_AnUnknownConversationKeepsItsOwnReason(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	r.d.sessions["s01"].s.Conversation = &fleet.ConversationRef{}
	r.d.records[r.d.sessions["s02"].s.Conversation.ID] = 0
	r.d.setTasks("s01", nil)
	r.d.setTasks("s02", nil)
	run := r.finish(r.start(`{}`).ID)
	wantRow(t, run, "s01", fleet.RelaunchRowSkipped, fleet.RelaunchConversationUnknown)
	wantRow(t, run, "s02", fleet.RelaunchRowSkipped, fleet.RelaunchConversationEmpty)
}

func TestRelaunch_WhatChangesBetweenTheReadsStopsTheClose(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		arrange      func(r *rlRig)
	}{
		{"a task starts", fleet.RelaunchOpenTasks, func(r *rlRig) {
			r.d.taskRead = func(name string) { r.d.setTasks(name, openTask(fleet.OpenTaskShell, "late")) }
		}},
		// The list reads empty and the turn that took the result in has begun:
		// the state read after it is the one that sees it.
		{"a turn starts after the last task read", fleet.RelaunchWorking, func(r *rlRig) {
			reads := 0
			r.d.taskRead = func(name string) {
				if reads++; reads == 2 {
					r.d.setState(name, fleet.ObservedState(fleet.StatusWorking, "fake", nil))
				}
			}
		}},
		{"another run takes the id", fleet.RelaunchSessionReplaced, func(r *rlRig) {
			r.d.stateRead = func(name string) {
				later := r.clock.now().Add(time.Hour)
				r.d.mu.Lock()
				r.d.sessions[name].s.StartedAt = &later
				r.d.mu.Unlock()
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(1)
			id := r.start(`{}`).ID
			c.arrange(r)
			run := r.finish(id)
			wantRow(t, run, "s01", fleet.RelaunchRowSkipped, c.reason)
			if len(r.d.closedNames()) != 0 || r.svc.relaunch.marked(rlKind, "s01") {
				t.Fatalf("closed=%v marked=%v", r.d.closedNames(), r.svc.relaunch.marked(rlKind, "s01"))
			}
		})
	}
}

func TestRelaunch_TheOpenTasksChoiceSurvivesARestart(t *testing.T) {
	for _, c := range []struct {
		body, reason string
		state        fleet.RelaunchRowState
	}{
		{`{"ignoreOpenTasks":true}`, "", fleet.RelaunchRowResumed},
		{`{}`, fleet.RelaunchOpenTasks, fleet.RelaunchRowSkipped},
	} {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		r.d.setTasks("s01", openTask(fleet.OpenTaskShell, "a"))
		id := r.start(c.body).ID
		dir, left := pictureOf(t, r)
		r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
		wantRow(t, r2.finish(id), "s01", c.state, c.reason)
	}
}

func TestRelaunch_ARowQuotesABoundedPartOfItsTasks(t *testing.T) {
	var tasks []fleet.OpenTask
	for range relaunchTasksNamed + 3 {
		tasks = append(tasks, fleet.OpenTask{ID: strings.Repeat("x", 10000), Kind: fleet.OpenTaskShell, Tool: "a\nb"})
	}
	got := openTasksText(tasks)
	if !strings.HasSuffix(got, ", and 3 more") || strings.Contains(got, "\n") || len(got) > 1000 {
		t.Fatalf("len=%d text=%q", len(got), got)
	}
}

// The profile a session reports running under (SandboxState), as a session state.
func withRan(sb fleet.SandboxState) fleet.SessionState {
	st := idleState()
	st.Sandbox = &sb
	return st
}

var ranClosed = fleet.SandboxState{
	Mechanism:  "test",
	Network:    fleet.SandboxNetworkClosed,
	ReadPaths:  []fleet.AbsolutePath{"/srv/data"},
	WritePaths: []fleet.AbsolutePath{"/srv/work"},
}

var openFallback = fleet.SandboxSpec{
	ReadPaths:  []fleet.AbsolutePath{"/srv/data"},
	WritePaths: []fleet.AbsolutePath{"/srv/work"},
	Network:    fleet.SandboxNetworkOpen,
}

// stripRan removes the saved profile from a run document's row, as a row closed
// by a build that did not record one (muster #935).
func stripRan(t *testing.T, dir, id string) {
	t.Helper()
	path := filepath.Join(dir, relaunchStateName+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	rows, _ := doc["runs"].([]any)
	found := false
	for _, run := range rows {
		r, _ := run.(map[string]any)
		list, _ := r["rows"].([]any)
		for _, row := range list {
			m, _ := row.(map[string]any)
			if m["session"] == id {
				delete(m, "ran")
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no row %q in %s", id, raw)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

// markLegacyRecipe marks a session's stored launch recipe as one written by a
// build that had marker rules (muster #935).
func markLegacyRecipe(t *testing.T, r *rlRig, id string) {
	t.Helper()
	h := r.svc.history
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, ok := h.seen[labelKey{rlKind, id}]
	if !ok || rec.Launch == nil || rec.Launch.Recipe == nil {
		t.Fatalf("no launch recipe recorded for %q", id)
	}
	rec.Launch.Recipe.LegacyMarker = "+"
}

// A session opened by a build that had marker rules is never brought back wider
// than the profile it actually ran under, silently or otherwise (muster #935).
func TestRelaunch_ALegacySessionIsNeverWiderThanWhatRan(t *testing.T) {
	legacyRig := func(t *testing.T, extra string) *rlRig {
		t.Helper()
		r := newRlRig(t, tokenCfg())
		if err := r.svc.SetCreatePolicy(createpolicy.Policy{
			sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, workProfile),
		}); err != nil {
			t.Fatal(err)
		}
		r.create("work+", extra)
		markLegacyRecipe(t, r, "work+")
		return r
	}
	t.Run("legacy recipe, ran closed, an open fallback rule", func(t *testing.T) {
		r := legacyRig(t, "")
		r.d.setState("work+", withRan(ranClosed))
		if err := r.svc.SetCreatePolicy(createpolicy.Policy{
			sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, openFallback),
		}); err != nil {
			t.Fatal(err)
		}
		r.d.reset()
		run := r.finish(r.start(`{}`).ID)
		row := rowOf(t, run, "work+")
		if row.State != fleet.RelaunchRowSkipped || row.Reason != fleet.RelaunchSandboxLost || row.Closed || len(r.d.closedNames()) != 0 {
			t.Fatalf("row=%+v closed=%v", row, r.d.closedNames())
		}
		if !strings.Contains(row.Error, "network") {
			t.Fatalf("the wider grant is not named: %q", row.Error)
		}
	})
	t.Run("legacy recipe whose own sandbox named no network", func(t *testing.T) {
		r := legacyRig(t, `"sandbox":{}`)
		r.d.setState("work+", withRan(ranClosed))
		if err := r.svc.SetCreatePolicy(createpolicy.Policy{
			sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, openFallback),
		}); err != nil {
			t.Fatal(err)
		}
		r.d.reset()
		run := r.finish(r.start(`{}`).ID)
		row := rowOf(t, run, "work+")
		if row.State != fleet.RelaunchRowSkipped || row.Reason != fleet.RelaunchSandboxLost || row.Closed || len(r.d.closedNames()) != 0 {
			t.Fatalf("row=%+v closed=%v", row, r.d.closedNames())
		}
	})
	t.Run("equal profile resumes", func(t *testing.T) {
		r := legacyRig(t, "")
		r.d.setState("work+", withRan(ranClosed))
		r.d.reset()
		run := r.finish(r.start(`{}`).ID)
		if row := rowOf(t, run, "work+"); row.State != fleet.RelaunchRowResumed {
			t.Fatalf("row=%+v", row)
		}
		if specs := r.d.createdSpecs(); len(specs) == 0 || specs[0].spec.Sandbox == nil ||
			specs[0].spec.Sandbox.Network != fleet.SandboxNetworkClosed {
			t.Fatalf("created %+v", specs)
		}
	})
	t.Run("narrower profile resumes", func(t *testing.T) {
		r := legacyRig(t, "")
		r.d.setState("work+", withRan(ranClosed))
		narrow := fleet.SandboxSpec{
			ReadPaths:  []fleet.AbsolutePath{"/srv/data/sub"},
			WritePaths: []fleet.AbsolutePath{"/srv/work/sub"},
			Network:    fleet.SandboxNetworkClosed,
		}
		if err := r.svc.SetCreatePolicy(createpolicy.Policy{
			sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, narrow),
		}); err != nil {
			t.Fatal(err)
		}
		r.d.reset()
		run := r.finish(r.start(`{}`).ID)
		if row := rowOf(t, run, "work+"); row.State != fleet.RelaunchRowResumed {
			t.Fatalf("row=%+v", row)
		}
		if specs := r.d.createdSpecs(); len(specs) == 0 || specs[0].spec.Sandbox == nil ||
			slices.Equal(specs[0].spec.Sandbox.WritePaths, ranClosed.WritePaths) {
			t.Fatalf("created %+v", specs)
		}
	})
	t.Run("no legacy marker and a loosened rule resumes", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		if err := r.svc.SetCreatePolicy(createpolicy.Policy{
			sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, workProfile),
		}); err != nil {
			t.Fatal(err)
		}
		r.create("work", "")
		r.d.setState("work", withRan(ranClosed))
		if err := r.svc.SetCreatePolicy(createpolicy.Policy{
			sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, openFallback),
		}); err != nil {
			t.Fatal(err)
		}
		r.d.reset()
		run := r.finish(r.start(`{}`).ID)
		if row := rowOf(t, run, "work"); row.State != fleet.RelaunchRowResumed {
			t.Fatalf("row=%+v", row)
		}
		specs := r.d.createdSpecs()
		if len(specs) == 0 || specs[0].spec.Sandbox == nil || specs[0].spec.Sandbox.EffectiveNetwork() != fleet.SandboxNetworkOpen {
			t.Fatalf("created %+v", specs)
		}
	})
	t.Run("closed by the old build, sandboxed, no recorded profile", func(t *testing.T) {
		r := legacyRig(t, `"sandbox":{"network":"closed","readPaths":["/srv/data"],"writePaths":["/srv/work"]}`)
		r.d.setState("work+", withRan(ranClosed))
		r.d.reset()
		var dir string
		var left *rlDriver
		r.d.afterClose = func(string) { dir, left = pictureOf(t, r) }
		id := r.start(`{}`).ID
		r.finish(id)
		if left.names() != nil {
			t.Fatalf("the old build's close left %v", left.names())
		}
		stripRan(t, dir, "work+")
		r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
		run := r2.finish(id)
		row := rowOf(t, run, "work+")
		if row.State != fleet.RelaunchRowFailed || row.Reason != fleet.RelaunchSandboxLost || run.Counts.Lost != 1 {
			t.Fatalf("row=%+v counts=%+v", row, run.Counts)
		}
		if got := left.names(); len(got) != 0 {
			t.Fatalf("started %v with no recorded profile", got)
		}
	})
}
