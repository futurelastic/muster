//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #639 across a restart that takes a running runtime over, or finds a
// session parked.

// pendingSession is a session whose 1.x runtime is still being asked about its tool
// servers, with one turn waiting on the answer: an unfinished reply in its record.
func pendingSession(t *testing.T, d *Driver, spec fleet.SessionSpec) (fleet.Session, int, func()) {
	t.Helper()
	cwd := t.TempDir()
	release := holdTheTool(t, cwd)
	spec.Cwd = fleet.AbsolutePath(cwd)
	sess := mustCreate(t, d, "k1", spec)
	pid := inside(t, d, sess.ID).Pid
	leakGuard(t, pid)
	plantReply(t, d, sess.ID, "")
	return sess, pid, release
}

// plantReply puts one unfinished reply in the session's record, or with errName a
// finished one carrying that error.
func plantReply(t *testing.T, d *Driver, id, errName string) {
	t.Helper()
	known, _ := d.wasSeen(id)
	msg := wireMessage{Info: wireMessageInfo{ID: "msg_1", Role: "assistant"}}
	if errName != "" {
		msg.Info.Time.Completed = time.Now().UnixMilli()
		msg.Info.Error = &wireAssistantError{Name: errName}
	}
	raw, err := json.Marshal([]wireMessage{msg})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(known.srv.dir, "xdg", "data", "fake-messages.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// pendingDrivers starts drivers that offer the tool and adopt, over one state
// directory and one credential store: each call is the service starting again.
func pendingDrivers(t *testing.T) func() (*Driver, *parkLog) {
	t.Helper()
	skipOnWindows(t, "adoption is not offered on this platform")
	if !adoptSupported {
		t.Skip("adoption is not supported on this platform")
	}
	_, creds := credentialStoreForTest(t)
	state := t.TempDir()
	return func() (*Driver, *parkLog) {
		return adoptDriver(t, state, WithSessionCredentials(creds), WithMessagingTool(messagingTestURL), shortMessagingWait())
	}
}

// wantCut fails unless every read of the session says its turn was cut by the
// restart: the state, a listing of it alone, and the whole listing.
func wantCut(t *testing.T, d *Driver, ref fleet.SessionRef, when string) {
	t.Helper()
	st, err := d.State(context.Background(), testReq, ref)
	if err != nil {
		t.Fatalf("%s: State: %v", when, err)
	}
	one, err := d.List(context.Background(), testReq, driver.ListFilter{ID: ref.ID})
	if err != nil || len(one.Items()) != 1 {
		t.Fatalf("%s: List by id = %v, %v", when, one.Items(), err)
	}
	for read, turn := range map[string]*fleet.TurnEnd{
		"State": st.LastTurn, "List by id": one.Items()[0].State.LastTurn, "List": listed(t, d)[ref.ID].State.LastTurn,
	} {
		if turn == nil || turn.Outcome != "interrupted" || !turn.Retryable {
			t.Errorf("%s: %s says lastTurn = %+v, want interrupted and retryable", when, read, turn)
		}
	}
}

// muster #840: a clean stop ends a runtime that is still being asked, instead of
// cutting the question under it. A 1.x runtime writes MessageAbortedError on its
// turn when the question is cut, which then read as the turn's own failure.
func TestMessagingTool_ATurnCutByARestartWhileStillAskedReadsInterrupted(t *testing.T) {
	start := pendingDrivers(t)
	d1, _ := start()
	sess, pid, _ := pendingSession(t, d1, fleet.SessionSpec{})
	cwd := string(sess.Cwd)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	waitGone(t, "the runtime still being asked", pid)
	if fileThere(filepath.Join(cwd, ".fake-mcp-aborted")) {
		t.Error("the question was cut under a runtime that was still running")
	}

	// The tool server is still slow, so the next runtime is pending too and the
	// second restart goes the same way.
	d2, _ := start()
	wantCut(t, d2, sess.SessionRef, "after the restart")
	if err := d2.Shutdown(); err != nil {
		t.Fatal(err)
	}
	d3, _ := start()
	t.Cleanup(func() { _ = d3.Shutdown() })
	wantCut(t, d3, sess.SessionRef, "after a second restart")
}

// The same for a session its caller has to revive: its runtime is not left
// running either.
func TestMessagingTool_ARevivedSessionCutWhileStillAskedReadsInterrupted(t *testing.T) {
	start := pendingDrivers(t)
	d1, _ := start()
	env := map[string]string{"MODEL_KEY": reviveSecret}
	sess, pid, release := pendingSession(t, d1, fleet.SessionSpec{Env: env})
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	waitGone(t, "the runtime still being asked", pid)
	release()
	d2, _ := start()
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, err := reviveWith(d2, sess, env)
	if err != nil {
		t.Fatalf("Revive: %v", err)
	}
	if turn := got.State.LastTurn; turn == nil || turn.Outcome != "interrupted" || !turn.Retryable {
		t.Errorf("lastTurn = %+v, want interrupted and retryable", turn)
	}
}

// muster #840: what ended on its own, or by the caller, before the stop still reads
// as it did, although the runtime was still being asked.
func TestMessagingTool_AnAbortedOrFailedTurnStillReadsFailedAfterARestart(t *testing.T) {
	cases := map[string]struct {
		end  func(t *testing.T, d *Driver, sess fleet.Session)
		name string
	}{
		"the caller aborted it": {func(t *testing.T, d *Driver, sess fleet.Session) {
			if _, err := d.Interrupt(context.Background(), testReq, sess.SessionRef); err != nil {
				t.Fatalf("Interrupt: %v", err)
			}
		}, "MessageAbortedError"},
		"the runtime failed it": {func(t *testing.T, d *Driver, sess fleet.Session) {
			plantReply(t, d, sess.ID, "APIError")
		}, "APIError"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			start := pendingDrivers(t)
			d1, _ := start()
			sess, pid, release := pendingSession(t, d1, fleet.SessionSpec{})
			tc.end(t, d1, sess)
			if err := d1.Shutdown(); err != nil {
				t.Fatal(err)
			}
			waitGone(t, "the runtime still being asked", pid)
			release()
			d2, _ := start()
			t.Cleanup(func() { _ = d2.Shutdown() })
			st, err := d2.State(context.Background(), testReq, sess.SessionRef)
			if err != nil {
				t.Fatalf("State: %v", err)
			}
			if turn := st.LastTurn; turn == nil || turn.Outcome != "failed" || turn.Retryable || !strings.Contains(turn.Reason, tc.name) {
				t.Errorf("lastTurn = %+v, want failed, not retryable, naming %s", turn, tc.name)
			}
		})
	}
}

// A service that ended without a clean stop, or one from before muster #840, left
// such a runtime running with its question cut: it is not taken over, a new one is
// started.
func TestMessagingTool_ARuntimeLeftWithItsQuestionCutIsNotTakenOver(t *testing.T) {
	start := pendingDrivers(t)
	d1, _ := start()
	sess, pid, release := pendingSession(t, d1, fleet.SessionSpec{})
	known, _ := d1.wasSeen(sess.ID)
	known.srv.detach()
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	// Ending the service ends the question all the same.
	aborted := filepath.Join(string(sess.Cwd), ".fake-mcp-aborted")
	for deadline := time.Now().Add(5 * time.Second); !fileThere(aborted); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the question about the tool was not cut")
		}
	}

	release() // the next runtime answers at once
	d2, log := start()
	t.Cleanup(func() { _ = d2.Shutdown() })
	if after := inside(t, d2, sess.ID); after.Pid == pid {
		t.Fatal("the runtime whose question was cut off was taken over")
	}
	if !log.has("still connecting its tool servers") {
		t.Errorf("log %v does not say why", log.lines)
	}
	if got := toolStateOf(t, d2, sess.ID); got == nil || !got.Available {
		t.Errorf("messagingTool of the new runtime = %+v, want available", got)
	}
}

// What a taken-over and a parked session say of the tool is what their runtime
// was started with — and only while the credential it read still exists.
func TestMessagingTool_ATakenOverOrParkedSessionSaysWhatItHas(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	_, creds := credentialStoreForTest(t)
	opts := []Option{WithSessionCredentials(creds), WithMessagingTool(messagingTestURL)}

	t.Run("parked", func(t *testing.T) {
		d, clock, _, _ := newParkDriver(t, opts...)
		sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
		parkSession(t, d, clock, sess.ID)
		if got := parkState(t, d, sess.SessionRef).MessagingTool; got == nil || !got.Available {
			t.Errorf("parked: State says %+v, want available", got)
		}
		if got := toolStateOf(t, d, sess.ID); got == nil || !got.Available {
			t.Errorf("parked: a listing says %+v, want available", got)
		}
	})

	t.Run("taken over", func(t *testing.T) {
		if !adoptSupported {
			t.Skip("adoption is not supported on this platform")
		}
		state := t.TempDir()
		d1, _ := adoptDriver(t, state, opts...)
		sess := mustCreate(t, d1, "k1", fleet.SessionSpec{})
		before := inside(t, d1, sess.ID)
		leakGuard(t, before.Pid)
		if err := d1.Shutdown(); err != nil {
			t.Fatal(err)
		}
		d2, _ := adoptDriver(t, state, opts...)
		if got := toolStateOf(t, d2, sess.ID); got == nil || !got.Available {
			t.Errorf("taken over: %+v, want available", got)
		}
		if after := inside(t, d2, sess.ID); after.Pid != before.Pid {
			t.Fatalf("pid %d after the restart, %d before: not taken over", after.Pid, before.Pid)
		}
		if err := d2.Shutdown(); err != nil {
			t.Fatal(err)
		}

		// The setting went off for a start in between, which ends every
		// credential: the store here is one that never held this session's.
		_, purged := credentialStoreForTest(t)
		d3, _ := adoptDriver(t, state, WithSessionCredentials(purged), WithMessagingTool(messagingTestURL))
		t.Cleanup(func() { _ = d3.Shutdown() })
		want := fleet.MessagingTool{Reason: messagingNoCredential}
		if got := toolStateOf(t, d3, sess.ID); got == nil || *got != want {
			t.Errorf("taken over after the credential ended: %+v, want %+v", got, want)
		}
	})
}
