package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/service"
)

// muster #758: a key belongs to the body it was first used with.

func bodyCaller(digest string) fleet.Request {
	req := fleet.RequestFrom(fleet.Caller{Principal: "test"})
	req.BodyDigest = digest
	return req
}

func assertKeyReused(t *testing.T, err error) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("answer = %v, want the 409 for a key used with another body", err)
	}
	if fe.Kind != fleet.ErrorConflict || fe.Reason != fleet.ReasonIdempotencyKeyReused || !fe.AskedNothing {
		t.Errorf("answer = %+v, want a 409 %q that asked for nothing", fe, fleet.ReasonIdempotencyKeyReused)
	}
}

func sessionCount(f *fakeServer) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sessions)
}

func TestCreate_ASecondBodyUnderAKeyIsRefused(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	spec := fleet.SessionSpec{Cwd: "/work/x", Name: "t"}
	first, err := d.Create(context.Background(), bodyCaller("one"), "key-1", spec)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Create(context.Background(), bodyCaller("two"), "key-1",
		fleet.SessionSpec{Cwd: "/work/y", Name: "u", Prompt: "something else"})
	assertKeyReused(t, err)
	again, err := d.Create(context.Background(), bodyCaller("one"), "key-1", spec)
	if err != nil || again.ID != first.ID || !again.Replayed {
		t.Errorf("an exact repeat = %q replayed=%v, %v; want %q", again.ID, again.Replayed, err, first.ID)
	}
	// A record with no digest answers as before.
	d.idemStore("key-old", first.SessionRef, "", nil)
	old, err := d.Create(context.Background(), bodyCaller("two"), "key-old", spec)
	if err != nil || old.ID != first.ID {
		t.Errorf("a record with no digest = %q, %v; want %q", old.ID, err, first.ID)
	}
	if n := sessionCount(f); n != 1 {
		t.Errorf("the runtime holds %d sessions, want 1", n)
	}
	if got := f.promptsFor(first.ID); len(got) != 0 {
		t.Errorf("a refused body delivered %v", got)
	}
}

func TestCreate_ASecondBodyWaitingOnAKeyIsRefused(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	hold := make(chan struct{})
	f.mu.Lock()
	f.createHold = hold
	f.mu.Unlock()
	spec := fleet.SessionSpec{Cwd: "/work/x", Name: "t"}

	first := make(chan error, 1)
	go func() {
		_, err := d.Create(context.Background(), bodyCaller("one"), "key-1", spec)
		first <- err
	}()
	held := func() bool {
		d.idemMu.Lock()
		defer d.idemMu.Unlock()
		return d.inflight["key-1"] != nil
	}
	for deadline := time.Now().Add(5 * time.Second); !held(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first create never took its key")
		}
	}
	time.AfterFunc(200*time.Millisecond, func() { close(hold) })
	_, err := d.Create(context.Background(), bodyCaller("two"), "key-1", spec)
	if ferr := <-first; ferr != nil {
		t.Fatalf("first create: %v", ferr)
	}
	assertKeyReused(t, err)
	if n := sessionCount(f); n != 1 {
		t.Errorf("the runtime holds %d sessions, want 1", n)
	}
}

// End to end: the service takes the digest from the request and this driver
// refuses the second body with the documented status and reason.
func TestCreate_ASecondBodyOverHTTPIsA409(t *testing.T) {
	const token = "t758"
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	svc := service.New("test-machine")
	if err := svc.RegisterLocalDriver(DefaultRuntime, d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: token, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)

	create := func(body string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", "k758")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	code, raw := create(`{"cwd":"/work/x","name":"t"}`)
	var first fleet.Session
	if err := json.Unmarshal([]byte(raw), &first); err != nil || code != http.StatusCreated {
		t.Fatalf("first create = %d %s: %v", code, raw, err)
	}
	code, raw = create(`{"cwd":"/work/elsewhere","name":"t"}`)
	var env fleet.ErrorEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("second body = %d %s: %v", code, raw, err)
	}
	if code != http.StatusConflict || env.Error.Reason != fleet.ReasonIdempotencyKeyReused {
		t.Errorf("second body = %d %s, want a 409 %q", code, raw, fleet.ReasonIdempotencyKeyReused)
	}
	// The same request spelled differently is still the same request.
	code, raw = create(`{ "name": "t", "cwd": "/work/x", "prompt": "" }`)
	var again fleet.Session
	if err := json.Unmarshal([]byte(raw), &again); err != nil || code != http.StatusCreated || again.ID != first.ID {
		t.Errorf("repeat = %d %s: %v; want the first session", code, raw, err)
	}
	if n := sessionCount(f); n != 1 {
		t.Errorf("the runtime holds %d sessions, want 1", n)
	}
}
