package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/service"
)

// These are the service-level cases of the #673 plan (its S-series): this driver
// behind the real routes, on a machine with a second local runtime that says it
// has no such session, asked by a bare id (no ?runtime=) with a 1 s deadline.

const silentToken = "silent-service-token"

// otherRuntime is the second local runtime. hold, when set, keeps its State
// probe open until it is closed; probed reports that a probe arrived.
type otherRuntime struct {
	stub.Driver
	hold   chan struct{}
	probed chan struct{}
	once   sync.Once
}

func (o *otherRuntime) State(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	if o.hold != nil {
		o.once.Do(func() { close(o.probed) })
		<-o.hold
	}
	return fleet.SessionState{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
}

type silentRig struct {
	f   *fakeServer
	d   *Driver
	srv *httptest.Server
	ref fleet.SessionRef
}

func newSilentRig(t *testing.T, other *otherRuntime, defaultRuntime bool) silentRig {
	t.Helper()
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-673-s")
	svc := service.New("test-machine")
	if err := svc.RegisterLocalDriver("opencode", d); err != nil {
		t.Fatal(err)
	}
	if other == nil {
		other = &otherRuntime{}
	}
	other.Driver = stub.Driver{DeadlineMs: 2000}
	if err := svc.RegisterLocalDriver("other", other); err != nil {
		t.Fatal(err)
	}
	if defaultRuntime {
		if err := svc.SetDefaultRuntime("opencode"); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: silentToken, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)
	return silentRig{f: f, d: d, srv: srv, ref: ref}
}

type wireAnswer struct {
	status int
	body   string
	err    fleet.Error
	took   time.Duration
}

// call makes one request with a 1 s deadline. It is safe on any goroutine: a
// request that could not be made comes back with status 0 and the cause as body.
func call(srv *httptest.Server, method, path, body string) wireAnswer {
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		return wireAnswer{body: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+silentToken)
	req.Header.Set("Fleet-Deadline-Ms", "1000")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	started := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return wireAnswer{body: err.Error()}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var env fleet.ErrorEnvelope
	_ = json.Unmarshal(raw, &env)
	return wireAnswer{status: resp.StatusCode, body: string(raw), err: env.Error, took: time.Since(started)}
}

func sessionPath(ref fleet.SessionRef) string {
	return "/v1/machines/test-machine/sessions/" + ref.ID
}

func holdEveryRead(t *testing.T, f *fakeServer) {
	t.Helper()
	gate := make(chan struct{})
	f.mu.Lock()
	f.getHoldAll = gate
	f.mu.Unlock()
	t.Cleanup(func() { close(gate) }) // before the stand-in's own Close
}

func assertSilentOnTheWire(t *testing.T, got wireAnswer) {
	t.Helper()
	if got.status != http.StatusGatewayTimeout || got.err.Kind != fleet.ErrorUnreachable ||
		got.err.Reason != fleet.ReasonRuntimeSilent || !got.err.Retryable {
		t.Fatalf("answer = %d %s, want 504 unreachable, retryable, runtime-silent", got.status, got.body)
	}
}

// S1: a silent runtime, read directly.
func TestSilentService_ABareIdRecordReadNamesTheRuntimeWithinOneDeadline(t *testing.T) {
	r := newSilentRig(t, nil, false)
	holdEveryRead(t, r.f)

	got := call(r.srv, http.MethodGet, sessionPath(r.ref)+"/record", "")
	assertSilentOnTheWire(t, got)
	if got.took > 1500*time.Millisecond {
		t.Errorf("took %s: finding the session and reading it must fit in one deadline", got.took)
	}
}

// S2: the same read through a relaying service. The reason is the peer's and is
// passed on; "no answer from peer" would name the machine.
func TestSilentService_ARelayedRecordReadKeepsThePeersReason(t *testing.T) {
	r := newSilentRig(t, nil, false)
	relay := service.New("relay-machine")
	peer := remote.New("test-machine", r.srv.URL, remote.WithIdentity(silentToken))
	if err := relay.RegisterPeerDriver("test-machine", peer); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(service.NewMux(relay, service.Config{Token: silentToken}))
	t.Cleanup(front.Close)
	holdEveryRead(t, r.f)

	got := call(front, http.MethodGet, sessionPath(r.ref)+"/record", "")
	assertSilentOnTheWire(t, got)
	if strings.Contains(got.err.Message, "from peer") {
		t.Errorf("message = %q, want the peer's own answer, not the relay's account of the peer", got.err.Message)
	}
}

// S3: the close goes through while the record read waits on the runtime.
func TestSilentService_ASessionClosedWhileItsRecordReadWaitsIsNotFound(t *testing.T) {
	for _, withDefault := range []bool{false, true} {
		t.Run(fmt.Sprintf("default runtime %v", withDefault), func(t *testing.T) {
			r := newSilentRig(t, nil, withDefault)
			gate := make(chan struct{})
			r.f.mu.Lock()
			r.f.getHoldOnce = gate // the read's own first request; the close's read passes
			r.f.mu.Unlock()
			t.Cleanup(func() { close(gate) })

			read := make(chan wireAnswer, 1)
			go func() { read <- call(r.srv, http.MethodGet, sessionPath(r.ref)+"/record", "") }()
			waitFor(t, "the read to be waiting on the runtime", func() bool { return countGets(r.f, r.ref.ID) == 1 })

			if del := call(r.srv, http.MethodDelete, sessionPath(r.ref)+"?runtime=opencode", ""); del.status != http.StatusAccepted {
				t.Fatalf("delete = %d %s", del.status, del.body)
			}
			if got := <-read; got.status != http.StatusNotFound || got.err.Kind != fleet.ErrorNotFound {
				t.Fatalf("read = %d %s, want 404 not_found", got.status, got.body)
			}
		})
	}
}

// S4: the close goes through while resolving still waits on the OTHER runtime's
// probe. The holder was taken from its own record first, so the read reaches it
// and is told the session is gone, not asked to pass ?runtime=.
func TestSilentService_ACloseDuringTheOtherRuntimesProbeIsNotFound(t *testing.T) {
	other := &otherRuntime{hold: make(chan struct{}), probed: make(chan struct{})}
	r := newSilentRig(t, other, false)

	read := make(chan wireAnswer, 1)
	go func() { read <- call(r.srv, http.MethodGet, sessionPath(r.ref)+"/record", "") }()
	<-other.probed
	del := call(r.srv, http.MethodDelete, sessionPath(r.ref)+"?runtime=opencode", "")
	close(other.hold)
	if del.status != http.StatusAccepted {
		t.Fatalf("delete = %d %s", del.status, del.body)
	}
	if got := <-read; got.status != http.StatusNotFound || got.err.Kind != fleet.ErrorNotFound {
		t.Fatalf("read = %d %s, want 404 not_found", got.status, got.body)
	}
}

// S5 (guard): a stopping driver never says the session is gone.
func TestSilentService_ADriverShutDownWhileTheReadWaitsDoesNotSayNotFound(t *testing.T) {
	r := newSilentRig(t, nil, false)
	holdEveryRead(t, r.f)

	read := make(chan wireAnswer, 1)
	go func() { read <- call(r.srv, http.MethodGet, sessionPath(r.ref)+"/record", "") }()
	waitFor(t, "the read to be waiting on the runtime", func() bool { return countGets(r.f, r.ref.ID) == 1 })
	if err := r.d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := <-read; got.status != http.StatusGatewayTimeout || got.err.Kind != fleet.ErrorUnreachable {
		t.Fatalf("read = %d %s, want a 504 unreachable, never not_found", got.status, got.body)
	}
}

// muster #740: the send's own case through the real route. The caller's
// Fleet-Deadline-Ms ends while the prompt waits for a request slot, so nothing
// was written and the 504 names the runtime.
func TestSilentService_ASendWhoseDeadlineEndsBeforeThePromptNamesTheRuntime(t *testing.T) {
	r := newSilentRig(t, nil, false)
	known, _ := r.d.wasSeen(r.ref.ID)
	for range engineMaxInflight {
		known.srv.slots() <- struct{}{}
	}

	got := call(r.srv, http.MethodPost, sessionPath(r.ref)+"/input", `{"text":"hello","submit":true}`)
	assertSilentOnTheWire(t, got)
	if n := len(r.f.promptsFor(r.ref.ID)); n != 0 {
		t.Errorf("the runtime received %d prompts, want 0", n)
	}
}
