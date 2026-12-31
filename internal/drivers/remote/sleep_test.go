package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #1026: a create naming a sleep time across a federation hop, and the
// sleep route relayed to a peer.

// A create that names a sleep time is never handed to a peer that would drop the
// field — `never` included, because that same peer would park the session the
// caller asked to keep running. A create that names none is relayed as before,
// and a peer that carries the field gets it.
func TestCreateRefusesSleepAfterToAPeerThatWouldDropIt(t *testing.T) {
	var carries atomic.Bool
	var creates atomic.Int32
	var lastBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/health":
			h := map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024}
			if carries.Load() {
				h["supportsSleepAfter"] = true
			}
			_ = json.NewEncoder(w).Encode(h)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			creates.Add(1)
			raw, _ := io.ReadAll(r.Body)
			lastBody.Store(string(raw))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fleet.Session{
				SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
				SleepAfter: "5m",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	d := New("peerbox", srv.URL)
	n := 0
	create := func(after fleet.SleepAfter) (fleet.Session, error) {
		n++
		return d.Create(context.Background(), caller, "k"+strings.Repeat("x", n),
			fleet.SessionSpec{Machine: "peerbox", Cwd: "/work/x", SleepAfter: after})
	}
	refused := func(when string, after fleet.SleepAfter) {
		t.Helper()
		before := creates.Load()
		_, err := create(after)
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || fe.Reason != fleet.ReasonSleepUnsupported {
			t.Errorf("%s: err = %v, want unsupported %s", when, err, fleet.ReasonSleepUnsupported)
		}
		if creates.Load() != before {
			t.Errorf("%s: the peer was handed the create", when)
		}
	}

	refused("an older peer, a sleep time", "5m")
	refused("an older peer, never", fleet.SleepNever)
	// A create that names none is relayed as before.
	if _, err := create(""); err != nil {
		t.Fatal(err)
	}
	if body, _ := lastBody.Load().(string); strings.Contains(body, `"sleepAfter"`) {
		t.Errorf("a create naming no sleep time sent the field: %s", body)
	}
	carries.Store(true)
	sess, err := create("5m")
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := lastBody.Load().(string); !strings.Contains(body, `"sleepAfter":"5m"`) || sess.SleepAfter != "5m" {
		t.Errorf("body = %s, sleepAfter = %q", body, sess.SleepAfter)
	}
	// A yes is not remembered: the peer may have been moved back.
	carries.Store(false)
	refused("a peer moved back to an older build", "5m")
}

// The sleep route is relayed, with the value in its body; a peer that predates
// the route answers 404, which is reported unsupported, never not_found.
func TestSetSleepRelaysAndReportsAnOlderPeerAsUnsupported(t *testing.T) {
	var relayed atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sleep") {
			raw, _ := io.ReadAll(r.Body)
			relayed.Store(string(raw))
			_ = json.NewEncoder(w).Encode(fleet.Ack{Accepted: true})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	d := New("peerbox", srv.URL)
	ack, err := d.SetSleep(context.Background(), caller, fleet.SessionRef{Machine: "peerbox", ID: "s1"}, "30m")
	if err != nil || !ack.Accepted {
		t.Fatalf("SetSleep = %+v, %v, want accepted", ack, err)
	}
	if body, _ := relayed.Load().(string); !strings.Contains(body, `"sleepAfter":"30m"`) {
		t.Errorf("relayed body = %s, want sleepAfter 30m", body)
	}

	// A peer with no sleep route: the bare 404 becomes unsupported with the
	// sleep reason.
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(old.Close)
	oldD := New("peerbox", old.URL)
	_, err = oldD.SetSleep(context.Background(), caller, fleet.SessionRef{Machine: "peerbox", ID: "s1"}, "30m")
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || fe.Reason != fleet.ReasonSleepUnsupported {
		t.Fatalf("sleep route on an older peer = %v, want unsupported %s", err, fleet.ReasonSleepUnsupported)
	}
}

// muster #1026: learning what the peer can do must not forget whether it carries
// the `sleepAfter` create field. RefreshCapabilities reads /v1/runtimes, and the
// answer about the field lives on /v1/health — re-asked at each create — so this
// pins that a refresh neither loses the field's support nor invents it.
func TestSleepSurvivesRefreshCapabilities(t *testing.T) {
	var carries atomic.Bool
	carries.Store(true)
	var creates atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/health":
			h := map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024}
			if carries.Load() {
				h["supportsSleepAfter"] = true
			}
			_ = json.NewEncoder(w).Encode(h)
		case r.URL.Path == "/v1/runtimes":
			_ = json.NewEncoder(w).Encode(peerRuntimesBody(
				availableRuntime("agent", fleet.DriverCapabilities{DeadlineMs: 5000, Sleep: fleet.Declared(true)}, nil)))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			creates.Add(1)
			_ = json.NewEncoder(w).Encode(fleet.Session{
				SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
				SleepAfter: "5m",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	d := New("peerbox", srv.URL)
	n := 0
	create := func(after fleet.SleepAfter) (fleet.Session, error) {
		n++
		return d.Create(context.Background(), caller, "k"+strings.Repeat("x", n),
			fleet.SessionSpec{Machine: "peerbox", Cwd: "/work/x", SleepAfter: after})
	}

	if err := d.RefreshCapabilities(context.Background(), caller); err != nil {
		t.Fatal(err)
	}
	if caps := d.Capabilities().Sleep; caps == nil || !*caps {
		t.Errorf("after a refresh, Capabilities().Sleep = %v, want declared true", caps)
	}
	if _, err := create("5m"); err != nil {
		t.Fatalf("a sleep time across a peer known to carry it: %v", err)
	}
	if creates.Load() != 1 {
		t.Fatalf("the peer was handed %d creates, want 1", creates.Load())
	}

	// The peer moves back to a build without the field: a refresh must not claim
	// the support it no longer has.
	carries.Store(false)
	if err := d.RefreshCapabilities(context.Background(), caller); err != nil {
		t.Fatal(err)
	}
	_, err := create("5m")
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || fe.Reason != fleet.ReasonSleepUnsupported {
		t.Fatalf("a sleep time after the peer dropped the field = %v, want unsupported %s", err, fleet.ReasonSleepUnsupported)
	}
	if creates.Load() != 1 {
		t.Errorf("a create the peer would drop still reached it (%d creates)", creates.Load())
	}
}
