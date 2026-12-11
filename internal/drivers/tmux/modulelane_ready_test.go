package tmux

// #537: the first send into a session created a moment earlier arrives while the
// session's lane is still coming up. It is held (bounded) for the lane, and when
// the lane is still not there it is refused as retryable — never carried by a
// terminal path that races the agent's start-up, never a 400.

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/delivery/modclient/modtest"
	"github.com/futurelastic/muster/internal/driver"
)

// comingUp puts the rig's lane back into the state the first second after a
// create leaves it in: prepared, not live, with the attach poll still running.
func comingUp(r *modRig, id string) {
	h := r.d.mods
	h.mu.Lock()
	defer h.mu.Unlock()
	rec := h.lanes[id]
	rec.Live, rec.State, rec.attaching = false, laneStatePrepared, true
	rec.Reason = "waiting for the agent process to come up"
}

// laneUp is what the poll's applyAttach does when the agent arrives.
func laneUp(r *modRig, id string) {
	h := r.d.mods
	h.mu.Lock()
	defer h.mu.Unlock()
	rec := h.lanes[id]
	rec.Live, rec.State, rec.attaching, rec.Reason = true, laneStateLive, false, ""
	rec.gen = h.clients[rec.Module].Generation()
}

func sendAuto(r *modRig, ctx context.Context, id, text string) (fleet.DeliveryReceipt, error) {
	return r.d.Send(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: id}, text,
		driver.SendOptions{Submit: true, From: agentFrom})
}

func TestLaneReady_SendHeldUntilLaneLive(t *testing.T) {
	r, id := liveRig(t, modtest.Behaviour{})
	comingUp(r, id)
	go func() {
		time.Sleep(150 * time.Millisecond)
		laneUp(r, id)
	}()
	got, err := sendAuto(r, context.Background(), id, "first prompt")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got.RouteOf() != fleet.RouteModule || r.sends() != 1 || r.pastes() != 0 {
		t.Fatalf("receipt = %+v, module sends = %d, pastes = %d; want the lane, not the terminal", got, r.sends(), r.pastes())
	}
	if r.counter(counterSendLaneWaitedLive) != 1 {
		t.Errorf("counters: %v", r.d.Counters())
	}
}

func TestLaneReady_StillComingUpIsRetryableNotInvalid(t *testing.T) {
	r := newModRig(t, rigOptions{tune: func(c *ModulesConfig) { c.ReadyWait = 120 * time.Millisecond }})
	sess := r.create("lane1", nil)
	r.waitLive(sess.ID)
	comingUp(r, sess.ID)
	start := time.Now()
	got, err := sendAuto(r, context.Background(), sess.ID, "first prompt")
	if !errors.Is(err, driver.ErrSessionNotReady) {
		t.Fatalf("err = %v, receipt = %+v; want ErrSessionNotReady", err, got)
	}
	if took := time.Since(start); took < 100*time.Millisecond || took > 2*time.Second {
		t.Errorf("held for %v, want about the 120ms bound", took)
	}
	if !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("error %q does not say nothing was written", err)
	}
	if r.sends() != 0 || r.pastes() != 0 {
		t.Errorf("module sends = %d, pastes = %d; want nothing written on any path", r.sends(), r.pastes())
	}
	if r.counter(counterSendLaneNotReady) != 1 {
		t.Errorf("counters: %v", r.d.Counters())
	}
	// And it is the SAME text a retry then delivers once the lane is up.
	laneUp(r, sess.ID)
	again, err := sendAuto(r, context.Background(), sess.ID, "first prompt")
	if err != nil || again.RouteOf() != fleet.RouteModule {
		t.Fatalf("the retry: receipt = %+v, err = %v; want the lane", again, err)
	}
}

// A lane nobody is attaching any more keeps the path it always had: no wait, the
// built-in path carries the send.
func TestLaneReady_NotAttachingKeepsTheOldFallback(t *testing.T) {
	r := newModRig(t, rigOptions{tune: func(c *ModulesConfig) { c.ReadyWait = 5 * time.Second }})
	sess := r.create("lane1", nil)
	r.waitLive(sess.ID)
	comingUp(r, sess.ID)
	r.d.mods.mu.Lock()
	r.d.mods.lanes[sess.ID].attaching = false
	r.d.mods.mu.Unlock()
	start := time.Now()
	got, err := sendAuto(r, context.Background(), sess.ID, "hello")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got.RouteOf() != fleet.RouteTerminal || r.pastes() != 1 {
		t.Errorf("receipt = %+v, pastes = %d; want the built-in path", got, r.pastes())
	}
	if time.Since(start) > time.Second {
		t.Errorf("waited %v for a lane nothing is attaching", time.Since(start))
	}
}

// The wait never spends the caller's own deadline.
func TestLaneReady_WaitStaysInsideTheCallersDeadline(t *testing.T) {
	r := newModRig(t, rigOptions{tune: func(c *ModulesConfig) { c.ReadyWait = 30 * time.Second }})
	sess := r.create("lane1", nil)
	r.waitLive(sess.ID)
	comingUp(r, sess.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := sendAuto(r, ctx, sess.ID, "hello")
	if !errors.Is(err, driver.ErrSessionNotReady) {
		t.Fatalf("err = %v, want ErrSessionNotReady", err)
	}
	if took := time.Since(start); took > 1400*time.Millisecond {
		t.Errorf("held %v of a 1.5s deadline", took)
	}
}

func TestRunReal_ErrorCarriesTheMultiplexersStderr(t *testing.T) {
	_, err := runReal(context.Background(), "sh", "-c", "echo 'no space for new pane' >&2; exit 1")
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(err.Error(), "exit status 1") || !strings.Contains(err.Error(), "no space for new pane") {
		t.Errorf("error %q lacks the exit status or the stderr", err)
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || !strings.Contains(string(ee.Stderr), "no space") {
		t.Errorf("errors.As(*exec.ExitError) lost the stderr: %v", err)
	}
	// noServerRunning reads Stderr through errors.As: still true for the wrapped error.
	_, err = runReal(context.Background(), "sh", "-c", "echo 'no server running on /tmp/x' >&2; exit 1")
	if !noServerRunning(err) {
		t.Errorf("noServerRunning(%v) = false", err)
	}
	// Silent failure keeps the plain error.
	_, err = runReal(context.Background(), "sh", "-c", "exit 1")
	if err == nil || err.Error() != "exit status 1" {
		t.Errorf("silent failure error = %v", err)
	}
}

func exitErr(t *testing.T) error {
	t.Helper()
	_, err := runReal(context.Background(), "sh", "-c", "echo refused >&2; exit 1")
	if err == nil {
		t.Fatal("want an error")
	}
	return err
}

func TestSubmitKeys_RetriesAFailedCallOnce(t *testing.T) {
	var calls atomic.Int32
	fail := exitErr(t)
	d := New("testbox", withExec(func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if calls.Add(1) == 1 {
			return nil, fail
		}
		return nil, nil
	}))
	if _, err := d.submitKeys(context.Background(), "%1"); err != nil {
		t.Fatalf("submitKeys: %v", err)
	}
	if calls.Load() != 2 || d.Counters()[counterSubmitRetried] != 1 {
		t.Errorf("calls = %d, counters = %v", calls.Load(), d.Counters())
	}
}

func TestSubmitKeys_ReturnsTheSecondFailureWithItsStderr(t *testing.T) {
	var calls atomic.Int32
	fail := exitErr(t)
	d := New("testbox", withExec(func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		calls.Add(1)
		return nil, fail
	}))
	_, err := d.submitKeys(context.Background(), "%1")
	if err == nil || !strings.Contains(err.Error(), "refused") || calls.Load() != 2 {
		t.Errorf("err = %v, calls = %d; want one retry and the stderr in the error", err, calls.Load())
	}
}

func TestSubmitKeys_NeverRepeatsACallThatMayHaveDelivered(t *testing.T) {
	for name, errOf := range map[string]func() error{
		"not an exit error": func() error { return errors.New("pipe broke") },
		"deadline exceeded": func() error { return context.DeadlineExceeded },
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			d := New("testbox", withExec(func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				calls.Add(1)
				return nil, errOf()
			}))
			if _, err := d.submitKeys(context.Background(), "%1"); err == nil || calls.Load() != 1 {
				t.Errorf("err = %v, calls = %d; want the failure after ONE call", err, calls.Load())
			}
		})
	}
	// A context that ended during the first call: not repeated.
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	fail := exitErr(t)
	d := New("testbox", withExec(func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		calls.Add(1)
		cancel()
		return nil, fail
	}))
	if _, err := d.submitKeys(ctx, "%1"); err == nil || calls.Load() != 1 {
		t.Errorf("err = %v, calls = %d; want one call after the caller went away", err, calls.Load())
	}
}
