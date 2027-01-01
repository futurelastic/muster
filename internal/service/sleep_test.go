package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// sleepServer builds a service whose one local runtime is the given sleeping
// driver, with the given machine-wide bounds, served by the shared token.
func sleepServer(t *testing.T, d *stub.SleepingDriver, pol createpolicy.SleepPolicy) (*Service, *httptest.Server) {
	t.Helper()
	svc := New("test-machine")
	t.Cleanup(func() { svc.Close() })
	if err := svc.RegisterLocalDriver("sleepy", d); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetSleepPolicy(pol); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)
	return svc, srv
}

// sleepBody builds a create body for the sleeping runtime, naming the value
// under test (empty omits the field, as a caller who did not ask would).
func sleepCreateBody(sleepAfter string) map[string]any {
	b := map[string]any{"cwd": "/tmp", "name": "s1", "prompt": "hello", "runtime": "sleepy"}
	if sleepAfter != "" {
		b["sleepAfter"] = sleepAfter
	}
	return b
}

func postSleep(t *testing.T, srv *httptest.Server, path string, body any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "k-"+path)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(rawResp)
}

// A create that names a sleep time on a runtime that can sleep is accepted, and
// the session reports the value.
func TestSleep_ACreateWithASleepTimeIsAcceptedAndReported(t *testing.T) {
	d := &stub.SleepingDriver{}
	_, srv := sleepServer(t, d, createpolicy.SleepPolicy{})
	status, sess, raw := postCreateProof(t, srv, "test-machine", testToken, "s1", nil, sleepCreateBody("5m"))
	mustCreated(t, status, raw)
	if got := d.LastCreateSpec().SleepAfter; got != "5m" {
		t.Errorf("driver saw sleepAfter %q, want 5m", got)
	}
	if sess.SleepAfter != "5m" {
		t.Errorf("session reports sleepAfter %q, want 5m", sess.SleepAfter)
	}
}

// A create that names a sleep time on a runtime that cannot sleep is refused
// 501 sleep-unsupported, and the driver is never asked. `never` is handed over;
// an unset value leaves the runtime's own default alone (the config default is
// ignored, not materialised).
func TestSleep_ACreateNamingASleepTimeOnARuntimeThatCannotSleepIsRefused(t *testing.T) {
	d := &stub.SleepingDriver{CannotSleep: true}
	_, srv := sleepServer(t, d, createpolicy.SleepPolicy{Default: "5m"})

	status, _, raw := postCreateProof(t, srv, "test-machine", testToken, "r1", nil, sleepCreateBody("5m"))
	if status != http.StatusNotImplemented {
		t.Fatalf("create with 5m on a non-sleeping runtime = %d, want 501: %s", status, raw)
	}
	if !strings.Contains(raw, fleet.ReasonSleepUnsupported) {
		t.Errorf("refusal = %s, want reason %q", raw, fleet.ReasonSleepUnsupported)
	}
	if d.Creates() != 0 {
		t.Errorf("the driver was asked %d times for a create it should never have seen", d.Creates())
	}

	// never is not a sleep time: it reaches the driver, which keeps it.
	status, sess, raw := postCreateProof(t, srv, "test-machine", testToken, "r2", nil, sleepCreateBody(string(fleet.SleepNever)))
	mustCreated(t, status, raw)
	if got := d.LastCreateSpec().SleepAfter; got != fleet.SleepNever {
		t.Errorf("driver saw sleepAfter %q, want never", got)
	}
	if sess.SleepAfter != fleet.SleepNever {
		t.Errorf("session reports sleepAfter %q, want never", sess.SleepAfter)
	}

	// A create that names nothing gets nothing, not the 5m default.
	status, _, raw = postCreateProof(t, srv, "test-machine", testToken, "r3", nil, sleepCreateBody(""))
	mustCreated(t, status, raw)
	if got := d.LastCreateSpec().SleepAfter; got != "" {
		t.Errorf("driver saw sleepAfter %q for an unasked create, want empty", got)
	}
}

// A create that names a value outside the operator's bounds is refused
// 400 sleep-out-of-bounds, naming the bounds.
func TestSleep_ACreateOutsideTheBoundsIsRefused(t *testing.T) {
	d := &stub.SleepingDriver{}
	_, srv := sleepServer(t, d, createpolicy.SleepPolicy{Default: "30m", Shortest: "5m", Longest: "1h"})

	status, _, raw := postCreateProof(t, srv, "test-machine", testToken, "b1", nil, sleepCreateBody("2h"))
	if status != http.StatusBadRequest {
		t.Fatalf("create with 2h under longest 1h = %d, want 400: %s", status, raw)
	}
	if !strings.Contains(raw, fleet.ReasonSleepOutOfBounds) {
		t.Errorf("refusal = %s, want reason %q", raw, fleet.ReasonSleepOutOfBounds)
	}
	if !strings.Contains(raw, "1h") || !strings.Contains(raw, "5m") {
		t.Errorf("refusal = %s, want it to name both bounds", raw)
	}
	if d.Creates() != 0 {
		t.Errorf("the driver was asked %d times for a create this machine always refused", d.Creates())
	}

	status, _, raw = postCreateProof(t, srv, "test-machine", testToken, "b2", nil, sleepCreateBody("1m"))
	if status != http.StatusBadRequest {
		t.Fatalf("create with 1m under shortest 5m = %d, want 400: %s", status, raw)
	}
}

// A malformed sleepAfter is refused 400 at the HTTP boundary, whatever the
// machine's bounds and whatever the runtime can do: it is the caller's shape
// error, caught before any driver or bound is consulted (muster #1026).
func TestSleep_AMalformedValueIsRefusedAtTheBoundary(t *testing.T) {
	for _, bad := range []string{"soon", "300", "-5m", strings.Repeat("1ms", 11)} {
		t.Run(bad, func(t *testing.T) {
			d := &stub.SleepingDriver{}
			_, srv := sleepServer(t, d, createpolicy.SleepPolicy{Default: "30m", Shortest: "5m", Longest: "1h"})
			status, _, raw := postCreateProof(t, srv, "test-machine", testToken, "m1", nil, sleepCreateBody(bad))
			if status != http.StatusBadRequest {
				t.Fatalf("create with %q = %d, want 400: %s", bad, status, raw)
			}
			if !strings.Contains(raw, string(fleet.ErrorInvalid)) {
				t.Errorf("refusal = %s, want kind %q", raw, fleet.ErrorInvalid)
			}
			if d.Creates() != 0 {
				t.Errorf("the driver was asked for a create with the malformed %q", bad)
			}
		})
	}
}

// `never` is a promise a driver that stops idle engines by a setting of its own
// cannot keep, so under a `longest` it is out of bounds; with no bound it is
// accepted and kept (muster #1026).
func TestSleep_NeverUnderALongestIsRefusedOnlyForADriverThatStopsIdleEngines(t *testing.T) {
	stopping := &stub.SleepingDriver{CannotSleep: true, StopsIdle: true}
	_, srv := sleepServer(t, stopping, createpolicy.SleepPolicy{Default: "30m", Longest: "1h"})
	status, _, raw := postCreateProof(t, srv, "test-machine", testToken, "idle1", nil, sleepCreateBody(string(fleet.SleepNever)))
	if status != http.StatusBadRequest || !strings.Contains(raw, fleet.ReasonSleepOutOfBounds) {
		t.Fatalf("never under a longest on an idle-stopping runtime = %d %s, want 400 %s", status, raw, fleet.ReasonSleepOutOfBounds)
	}

	free := &stub.SleepingDriver{CannotSleep: true, StopsIdle: true}
	_, srv2 := sleepServer(t, free, createpolicy.SleepPolicy{})
	status, _, raw = postCreateProof(t, srv2, "test-machine", testToken, "idle2", nil, sleepCreateBody(string(fleet.SleepNever)))
	mustCreated(t, status, raw)
	if got := free.LastCreateSpec().SleepAfter; got != fleet.SleepNever {
		t.Errorf("driver saw sleepAfter %q, want never kept", got)
	}
}

// A value a relaunch CARRIED, unlike one a caller named, is dropped to the
// default when the machine can no longer honour it: a sleep time must not cost a
// session (muster #1026).
func TestSleep_ACarriedValueThatIsNoLongerHonourableIsDroppedNotRefused(t *testing.T) {
	svc := New("test-machine")
	t.Cleanup(func() { svc.Close() })
	if err := svc.SetSleepPolicy(createpolicy.SleepPolicy{Default: "30m", Longest: "1h"}); err != nil {
		t.Fatal(err)
	}
	d := &stub.SleepingDriver{}
	carried := &createSessionBody{SleepAfter: "2h", sleepCarried: true}
	if ferr := svc.applySleepPolicy("test-machine", "sleepy", d, carried); ferr != nil {
		t.Fatalf("a carried out-of-bounds value was refused: %v", ferr)
	}
	if carried.SleepAfter != "30m" {
		t.Errorf("the carried value dropped to %q, want the default 30m", carried.SleepAfter)
	}

	// The same value a CALLER named is still refused.
	named := &createSessionBody{SleepAfter: "2h"}
	if ferr := svc.applySleepPolicy("test-machine", "sleepy", d, named); ferr == nil || ferr.Reason != fleet.ReasonSleepOutOfBounds {
		t.Fatalf("a named out-of-bounds value = %v, want sleep-out-of-bounds", ferr)
	}

	// A carried sleep time on a runtime that cannot sleep is dropped to empty
	// (the config default is ignored there).
	noSleep := &stub.SleepingDriver{CannotSleep: true}
	carriedTime := &createSessionBody{SleepAfter: "5m", sleepCarried: true}
	if ferr := svc.applySleepPolicy("test-machine", "sleepy", noSleep, carriedTime); ferr != nil {
		t.Fatalf("a carried sleep time on a non-sleeping runtime was refused: %v", ferr)
	}
	if carriedTime.SleepAfter != "" {
		t.Errorf("a carried sleep time on a non-sleeping runtime left %q, want empty", carriedTime.SleepAfter)
	}
}

// A machine default is what a create that names none is given, when the runtime
// can sleep.
func TestSleep_AMachineDefaultFillsACreateThatNamesNone(t *testing.T) {
	d := &stub.SleepingDriver{}
	_, srv := sleepServer(t, d, createpolicy.SleepPolicy{Default: "30m"})
	status, sess, raw := postCreateProof(t, srv, "test-machine", testToken, "d1", nil, sleepCreateBody(""))
	mustCreated(t, status, raw)
	if got := d.LastCreateSpec().SleepAfter; got != "30m" {
		t.Errorf("driver saw sleepAfter %q, want the default 30m", got)
	}
	if sess.SleepAfter != "30m" {
		t.Errorf("session reports sleepAfter %q, want 30m", sess.SleepAfter)
	}
}

// The route changes a running session's sleep time, refuses out-of-bounds values
// with the same 400, and refuses every value with 501 on a runtime that cannot
// sleep.
func TestSleep_TheRouteSetsTheSleepTime(t *testing.T) {
	d := &stub.SleepingDriver{}
	_, srv := sleepServer(t, d, createpolicy.SleepPolicy{Default: "10m", Longest: "1h"})
	status, sess, raw := postCreateProof(t, srv, "test-machine", testToken, "route1", nil, sleepCreateBody("10m"))
	mustCreated(t, status, raw)

	code, body := postSleep(t, srv, "/v1/machines/test-machine/sessions/"+sess.ID+"/sleep", map[string]any{"sleepAfter": "1h"})
	if code != http.StatusAccepted {
		t.Fatalf("sleep = %d %s, want 202", code, body)
	}
	if got := d.SleepAfterOf(sess.ID); got != "1h" {
		t.Errorf("sleepAfter in effect = %q, want 1h", got)
	}

	code, body = postSleep(t, srv, "/v1/machines/test-machine/sessions/"+sess.ID+"/sleep", map[string]any{"sleepAfter": "90m"})
	if code != http.StatusBadRequest || !strings.Contains(body, fleet.ReasonSleepOutOfBounds) {
		t.Fatalf("sleep 90m under longest 1h = %d %s, want 400 %s", code, body, fleet.ReasonSleepOutOfBounds)
	}
	if got := d.SleepAfterOf(sess.ID); got != "1h" {
		t.Errorf("a refused sleep changed the value to %q, want it left at 1h", got)
	}

	// A body with no sleepAfter is a caller error.
	code, body = postSleep(t, srv, "/v1/machines/test-machine/sessions/"+sess.ID+"/sleep", map[string]any{})
	if code != http.StatusBadRequest || !strings.Contains(body, "sleepAfter") {
		t.Fatalf("sleep with no value = %d %s, want 400 naming sleepAfter", code, body)
	}
}

func TestSleep_TheRouteRefusesARuntimeThatCannotSleep(t *testing.T) {
	d := &stub.SleepingDriver{CannotSleep: true}
	_, srv := sleepServer(t, d, createpolicy.SleepPolicy{})
	status, sess, raw := postCreateProof(t, srv, "test-machine", testToken, "no-sleep", nil, sleepCreateBody(""))
	mustCreated(t, status, raw)

	code, body := postSleep(t, srv, "/v1/machines/test-machine/sessions/"+sess.ID+"/sleep", map[string]any{"sleepAfter": "never"})
	if code != http.StatusNotImplemented {
		t.Fatalf("sleep on a non-sleeping runtime = %d %s, want 501", code, body)
	}
	if !strings.Contains(body, fleet.ReasonSleepUnsupported) {
		t.Errorf("refusal = %s, want reason %q", body, fleet.ReasonSleepUnsupported)
	}
}

// A session with a sleep time stops when its answer finishes, a read reports it
// without waking it, and a message wakes it (muster #1026).
func TestSleep_AReadReportsASleepingEngineAndAMessageWakesIt(t *testing.T) {
	d := &stub.SleepingDriver{}
	_, srv := sleepServer(t, d, createpolicy.SleepPolicy{})
	status, sess, raw := postCreateProof(t, srv, "test-machine", testToken, "life", nil, sleepCreateBody("0s"))
	mustCreated(t, status, raw)

	d.FinishAnswer(sess.ID)

	code, body := labelCall(t, http.MethodGet, srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID, testToken, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET a sleeping session = %d %s, want 200", code, body)
	}
	var read fleet.Session
	if err := json.Unmarshal(body, &read); err != nil {
		t.Fatal(err)
	}
	if read.State.Engine == nil || read.State.Engine.Status != fleet.EngineAsleep {
		t.Fatalf("GET reported engine %+v, want asleep", read.State.Engine)
	}
	if w := d.Wakes(sess.ID); w != 0 {
		t.Fatalf("a read woke the engine %d times, want 0", w)
	}

	code, gotRaw := postSleep(t, srv, "/v1/machines/test-machine/sessions/"+sess.ID+"/input", map[string]any{"text": "wake up"})
	if code != http.StatusOK {
		t.Fatalf("send to a sleeping session = %d %s, want 200", code, gotRaw)
	}
	if got := d.Engine(sess.ID); got != fleet.EngineWaking {
		t.Fatalf("engine after a send = %q, want waking", got)
	}
}

// A sleeping engine is woken by a message and by nothing else: every other reader
// over HTTP — a read, a subscription, an interrupt, a respond, a rename, a change
// of its sleep time — leaves it asleep, with no turn started and the session
// reading idle (muster #1026).
func TestSleep_NothingButAMessageWakesASleepingEngine(t *testing.T) {
	d := &stub.SleepingDriver{}
	svc, srv := sleepServer(t, d, createpolicy.SleepPolicy{Default: "10m", Longest: "1h"})
	status, sess, raw := postCreateProof(t, srv, "test-machine", testToken, "quiet", nil, sleepCreateBody("0s"))
	mustCreated(t, status, raw)
	d.FinishAnswer(sess.ID) // "0s": the engine stops as soon as the answer is done

	base := srv.URL + "/v1/machines/test-machine/sessions/" + sess.ID
	assertAsleep := func(step string) {
		t.Helper()
		if w := d.Wakes(sess.ID); w != 0 {
			t.Fatalf("%s woke the engine %d times, want 0", step, w)
		}
		if e := d.Engine(sess.ID); e != fleet.EngineAsleep {
			t.Fatalf("engine after %s = %q, want asleep", step, e)
		}
		code, body := labelCall(t, http.MethodGet, base, testToken, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET after %s = %d, want 200: %s", step, code, body)
		}
		var read fleet.Session
		if err := json.Unmarshal(body, &read); err != nil {
			t.Fatal(err)
		}
		if read.State.Status != fleet.StatusIdle || read.State.Engine == nil || read.State.Engine.Status != fleet.EngineAsleep {
			t.Fatalf("after %s the session reads %s engine=%+v, want idle and asleep", step, read.State.Status, read.State.Engine)
		}
	}

	// A read.
	assertAsleep("a read")

	// A subscription: open the event stream, let the service attach its pump, close.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for svc.events.subscriberCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if svc.events.subscriberCount() == 0 {
		t.Fatal("the events subscription never attached")
	}
	_ = resp.Body.Close()
	assertAsleep("a subscription")

	// An interrupt.
	code, body := labelCall(t, http.MethodPost, base+"/interrupt", testToken, nil, nil)
	if code >= 300 {
		t.Fatalf("interrupt = %d, want a success: %s", code, body)
	}
	assertAsleep("an interrupt")

	// A respond.
	code, body = labelCall(t, http.MethodPost, base+"/respond", testToken, map[string]any{"text": "yes"}, nil)
	if code >= 300 {
		t.Fatalf("respond = %d, want a success: %s", code, body)
	}
	if e := d.Engine(sess.ID); e != fleet.EngineAsleep {
		t.Fatalf("engine after a respond = %q, want asleep: answering never starts a turn", e)
	}
	assertAsleep("a respond")

	// A rename.
	code, body = labelCall(t, http.MethodPost, base+"/rename", testToken, map[string]any{"name": "renamed"}, nil)
	if code >= 300 {
		t.Fatalf("rename = %d, want a success: %s", code, body)
	}
	assertAsleep("a rename")
	if got := d.SleepAfterOf(sess.ID); got != "0s" {
		t.Errorf("a rename changed the sleep time to %q, want 0s kept with the session", got)
	}

	// A change of its sleep time.
	code, body = labelCall(t, http.MethodPost, base+"/sleep", testToken, map[string]any{"sleepAfter": "30m"}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("sleep route = %d, want 202: %s", code, body)
	}
	assertAsleep("a sleep-time change")

	// Only a message wakes it, and it comes back through waking to awake.
	code, raw = postSleep(t, srv, "/v1/machines/test-machine/sessions/"+sess.ID+"/input", map[string]any{"text": "wake up"})
	if code != http.StatusOK {
		t.Fatalf("send to a sleeping session = %d, want 200: %s", code, raw)
	}
	if w := d.Wakes(sess.ID); w != 1 {
		t.Fatalf("the send woke the engine %d times, want exactly 1", w)
	}
	if e := d.Engine(sess.ID); e != fleet.EngineWaking {
		t.Fatalf("engine right after the send = %q, want waking", e)
	}
	if !d.FinishWake(sess.ID) {
		t.Fatal("FinishWake: the session was not waking")
	}
	if e := d.Engine(sess.ID); e != fleet.EngineAwake {
		t.Fatalf("engine after the wake completes = %q, want awake", e)
	}
	code, body = labelCall(t, http.MethodGet, base, testToken, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET after the wake = %d, want 200: %s", code, body)
	}
	var read fleet.Session
	if err := json.Unmarshal(body, &read); err != nil {
		t.Fatal(err)
	}
	if read.State.Engine == nil || read.State.Engine.Status != fleet.EngineAwake {
		t.Errorf("after the wake the session reads engine=%+v, want awake", read.State.Engine)
	}
}

// A rename does not cost a session its sleep time: the time stays with the
// session, readable under its new name as under its id (muster #1026).
func TestSleep_ARenameKeepsTheSleepTime(t *testing.T) {
	d := &stub.SleepingDriver{}
	_, srv := sleepServer(t, d, createpolicy.SleepPolicy{Default: "10m", Longest: "1h"})
	status, sess, raw := postCreateProof(t, srv, "test-machine", testToken, "named", nil, sleepCreateBody("30m"))
	mustCreated(t, status, raw)
	base := srv.URL + "/v1/machines/test-machine/sessions/" + sess.ID

	// Change it through the route, then rename.
	code, body := postSleep(t, srv, "/v1/machines/test-machine/sessions/"+sess.ID+"/sleep", map[string]any{"sleepAfter": "1h"})
	if code != http.StatusAccepted {
		t.Fatalf("sleep route = %d, want 202: %s", code, body)
	}
	code, rawB := labelCall(t, http.MethodPost, base+"/rename", testToken, map[string]any{"name": "after"}, nil)
	if code >= 300 {
		t.Fatalf("rename = %d, want a success: %s", code, rawB)
	}

	if got := d.SleepAfterOf(sess.ID); got != "1h" {
		t.Errorf("after a rename the sleep time in effect = %q, want 1h", got)
	}
	// Read by the new name: the session is still the same one with the same time.
	code, rawB = labelCall(t, http.MethodGet, srv.URL+"/v1/machines/test-machine/sessions/after", testToken, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET by the new name = %d, want 200: %s", code, rawB)
	}
	var read fleet.Session
	if err := json.Unmarshal(rawB, &read); err != nil {
		t.Fatal(err)
	}
	if read.ID != sess.ID || read.Name != "after" {
		t.Errorf("after the rename the session is %s %q, want id %s name after", read.ID, read.Name, sess.ID)
	}
	if read.SleepAfter != "1h" {
		t.Errorf("read by the new name: sleepAfter = %q, want 1h", read.SleepAfter)
	}
}

// Oracle 7 (muster #1026): a relaunch records the session's sleep time on the
// run's row, saves it with the run, and carries it into the create that replaces
// the session. A value the machine can no longer honour is dropped to the
// default — the session still comes back, because a sleep time must not cost one.
func TestSleep_ARelaunchCarriesTheSleepTime(t *testing.T) {
	t.Run("across a service restart", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.d.canSleep = true
		r.create("work", `"sleepAfter":"30m"`)
		r.d.reset()

		// The row is recorded and saved when the run starts, before anything is closed.
		run := r.start(`{}`)
		dir, left := pictureOf(t, r)
		r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())

		done := r2.finish(run.ID)
		if row := rowOf(t, done, "work"); row.State != fleet.RelaunchRowResumed {
			t.Fatalf("row = %+v, want the session resumed", row)
		}
		specs := r2.d.createdSpecs()
		if len(specs) != 1 || specs[0].spec.SleepAfter != "30m" {
			t.Fatalf("creates = %+v, want exactly one carrying the saved sleepAfter 30m", specs)
		}
	})

	t.Run("under tightened bounds the value is dropped, not refused", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.d.canSleep = true
		r.create("work", `"sleepAfter":"30m"`)
		r.d.reset()
		// The bounds tighten between the create and the relaunch: 30m is now outside.
		if err := r.svc.SetSleepPolicy(createpolicy.SleepPolicy{Default: "5m", Longest: "10m"}); err != nil {
			t.Fatal(err)
		}

		done := r.finish(r.start(`{}`).ID)
		if row := rowOf(t, done, "work"); row.State != fleet.RelaunchRowResumed {
			t.Fatalf("row = %+v, want the session resumed despite the carried value", row)
		}
		specs := r.d.createdSpecs()
		if len(specs) != 1 || specs[0].spec.SleepAfter != "5m" {
			t.Fatalf("creates = %+v, want exactly one with the default 5m", specs)
		}
	})

	t.Run("on a runtime that cannot sleep the value is dropped", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.d.canSleep = true
		r.create("work", `"sleepAfter":"30m"`)
		r.d.reset()
		// The runtime no longer declares sleep when the relaunch runs.
		r.d.canSleep = false

		done := r.finish(r.start(`{}`).ID)
		if row := rowOf(t, done, "work"); row.State != fleet.RelaunchRowResumed {
			t.Fatalf("row = %+v, want the session resumed despite the carried value", row)
		}
		specs := r.d.createdSpecs()
		if len(specs) != 1 || specs[0].spec.SleepAfter != "" {
			t.Fatalf("creates = %+v, want exactly one with no sleep time", specs)
		}
	})
}

// A listing shows a sleeping session as the session it is: idle and addressable,
// with its engine asleep and the sleep time it is held to (muster #1026). This is
// the list case: a caller that only lists sessions must still see that one is
// asleep, or it cannot tell an idle engine from a stopped one. Every detail
// value carries the same three facts and wakes nothing.
func TestSleep_TheListingShowsASleepingSession(t *testing.T) {
	d := &stub.SleepingDriver{}
	_, srv := sleepServer(t, d, createpolicy.SleepPolicy{})
	status, sess, raw := postCreateProof(t, srv, "test-machine", testToken, "list1", nil, sleepCreateBody("10m"))
	mustCreated(t, status, raw)
	d.FinishAnswer(sess.ID)     // the answer is done: the idle clock starts
	d.Advance(11 * time.Minute) // past the sleep time: the engine stops

	for _, tc := range []struct{ name, query string }{
		{"default", ""},
		{"full", "&detail=full"},
		{"summary", "&detail=summary"},
		{"list", "&detail=list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := d.Wakes(sess.ID)
			code, items, rawB := listLocal(t, srv, tc.query)
			if code != http.StatusOK {
				t.Fatalf("list = %d, want 200: %s", code, rawB)
			}
			var got *fleet.Session
			for i := range items {
				if items[i].ID == sess.ID {
					got = &items[i]
					break
				}
			}
			if got == nil {
				t.Fatalf("the sleeping session is not in the listing: %s", rawB)
			}
			if got.State.Status != fleet.StatusIdle {
				t.Errorf("listed status = %q, want idle: a sleeping session is addressable", got.State.Status)
			}
			if got.State.Engine == nil || got.State.Engine.Status != fleet.EngineAsleep {
				t.Errorf("listed engine = %+v, want asleep", got.State.Engine)
			}
			if got.SleepAfter != "10m" {
				t.Errorf("listed sleepAfter = %q, want 10m", got.SleepAfter)
			}
			if after := d.Wakes(sess.ID); after != before {
				t.Errorf("the listing woke the engine (%d → %d), want none", before, after)
			}
		})
	}
}
