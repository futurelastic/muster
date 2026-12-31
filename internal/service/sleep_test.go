package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
