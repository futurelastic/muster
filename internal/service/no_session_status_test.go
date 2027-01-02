package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/acp"
	"github.com/futurelastic/muster/internal/drivers/codex"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/state"
)

// muster #1055: the acp and codex runtimes answer a session they do not hold
// with a typed *fleet.Error wrapping fleet.ErrNoSuchSession, so existence
// across runtimes does not treat them as "could not be asked". Without the
// wrap, a bare id on a machine with one of them beside another runtime answers
// 400 instead of 404 — for an id nobody ever had and for a session just closed.
// A live fixed-id session also failed to resolve by its present or earlier name
// for the same reason.

// toyHoldingDriver is the second runtime beside the real acp/codex driver. It
// behaves like a runtime that keeps live sessions and answers an unknown or
// closed id with ErrNoSuchSession.
type toyHoldingDriver struct {
	stub.Driver
	mu   sync.Mutex
	live map[string]bool
}

func newToyHoldingDriver(ids ...string) *toyHoldingDriver {
	d := &toyHoldingDriver{Driver: stub.Driver{DeadlineMs: 200}, live: map[string]bool{}}
	for _, id := range ids {
		d.live[id] = true
	}
	return d
}

func (d *toyHoldingDriver) State(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.live[ref.ID] {
		return fleet.ObservedState(fleet.StatusIdle, "toy fixture", nil), nil
	}
	return fleet.SessionState{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
}

func (d *toyHoldingDriver) Close(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.live[ref.ID] {
		return fleet.Ack{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	delete(d.live, ref.ID)
	return fleet.Ack{Accepted: true}, nil
}

func newACPBeside(t *testing.T, id fleet.RuntimeId) driver.Driver {
	t.Helper()
	d, err := acp.New(acp.Config{
		Machine:  "test-machine",
		Runtime:  id,
		Profile:  acp.ProfileOpencode,
		Binary:   filepath.Join(t.TempDir(), "no-such-agent"),
		StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("acp.New: %v", err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })
	return d
}

func newCodexBeside(t *testing.T) driver.Driver {
	t.Helper()
	pkg := t.TempDir()
	if err := os.WriteFile(filepath.Join(pkg, "codex-package.json"),
		[]byte(`{"version":"`+codex.PinnedVersion+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bin/codex-app-server", "bin/codex-code-mode-host", "bin/codex-exec-server"} {
		p := filepath.Join(pkg, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d, err := codex.New(codex.Config{
		Machine:  "test-machine",
		Package:  pkg,
		StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("codex.New: %v", err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })
	return d
}

func errorEnvelopeOf(t *testing.T, raw []byte) fleet.ErrorEnvelope {
	t.Helper()
	var env fleet.ErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decoding error envelope %s: %v", raw, err)
	}
	return env
}

// checkNoSessionAnswers runs the #1055 status and wire-body checks for one real
// runtime registered beside a toy runtime carrying a live session.
func checkNoSessionAnswers(t *testing.T, realRuntime fleet.RuntimeId, realDriver driver.Driver, notFoundMessage string) {
	t.Helper()
	svc := New("test-machine")
	t.Cleanup(func() { _ = svc.Close() })
	if err := svc.RegisterLocalDriver(realRuntime, realDriver); err != nil {
		t.Fatalf("RegisterLocalDriver(%s): %v", realRuntime, err)
	}
	if err := svc.RegisterLocalDriver("toy", newToyHoldingDriver("ses-closed")); err != nil {
		t.Fatalf("RegisterLocalDriver(toy): %v", err)
	}
	// A default is what turns a confirmed absence into the runtime's own
	// 404 instead of ErrAmbiguousSession (documented behaviour; see #1055).
	if err := svc.SetDefaultRuntime("toy"); err != nil {
		t.Fatalf("SetDefaultRuntime: %v", err)
	}
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)
	base := srv.URL + "/v1/machines/test-machine/sessions/"

	checkNotFound := func(stage, method, path string) {
		t.Helper()
		code, raw := labelCall(t, method, base+path, testToken, nil, nil)
		if code != http.StatusNotFound {
			t.Fatalf("%s: %s %s = %d %s; want 404", stage, method, path, code, raw)
		}
		env := errorEnvelopeOf(t, raw)
		if env.Error.Kind != fleet.ErrorNotFound {
			t.Fatalf("%s: %s %s kind = %q, want not_found; body %s", stage, method, path, env.Error.Kind, raw)
		}
	}

	checkNotFound("unknown id", http.MethodGet, "never-existed")
	checkNotFound("unknown id", http.MethodDelete, "never-existed")

	code, raw := labelCall(t, http.MethodDelete, base+"ses-closed", testToken, nil, nil)
	if code != http.StatusAccepted {
		t.Fatalf("first DELETE of live session = %d %s; want 202", code, raw)
	}
	checkNotFound("closed id", http.MethodGet, "ses-closed")
	checkNotFound("repeated DELETE of closed id", http.MethodDelete, "ses-closed")

	// The driver's own not-found answer, asked directly with ?runtime=, keeps
	// its typed kind, message and session ref now that it is wrapped.
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		code, raw := labelCall(t, method, base+"never-existed?runtime="+string(realRuntime), testToken, nil, nil)
		if code != http.StatusNotFound {
			t.Fatalf("%s ?runtime=%s = %d %s; want 404", method, realRuntime, code, raw)
		}
		env := errorEnvelopeOf(t, raw)
		if env.Error.Kind != fleet.ErrorNotFound || env.Error.Message != notFoundMessage {
			t.Fatalf("%s ?runtime=%s body = kind %q message %q; want not_found %q; raw %s",
				method, realRuntime, env.Error.Kind, env.Error.Message, notFoundMessage, raw)
		}
		if env.Error.Session == nil || env.Error.Session.ID != "never-existed" {
			t.Fatalf("%s ?runtime=%s session = %+v; want id never-existed; raw %s",
				method, realRuntime, env.Error.Session, raw)
		}
	}
}

func TestNoSessionStatus_ACPRuntimeBesideAnother(t *testing.T) {
	rt := fleet.RuntimeId("acp-agent")
	checkNoSessionAnswers(t, rt, newACPBeside(t, rt),
		"the acp-agent runtime has no session with this id")
}

func TestNoSessionStatus_CodexRuntimeBesideAnother(t *testing.T) {
	rt := fleet.RuntimeId("codex-agent")
	checkNoSessionAnswers(t, rt, newCodexBeside(t),
		"the codex runtime has no session with this id")
}

// A live fixed-id session answers by its id, present name and an earlier name
// without ?runtime=, even with an acp or codex runtime registered beside it.
func TestNoSessionStatus_FixedIDNameResolvesBesideACPAndCodex(t *testing.T) {
	for _, tc := range []struct {
		name    string
		runtime fleet.RuntimeId
		make    func(t *testing.T) driver.Driver
	}{
		{"acp", "acp-agent", func(t *testing.T) driver.Driver { return newACPBeside(t, "acp-agent") }},
		{"codex", "codex-agent", newCodexBeside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			svc, err := NewWithState("test-machine", st)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = svc.Close() })
			fixed := &fixedDriver{nameDriver: newNameDriver()}
			if err := svc.RegisterLocalDriver("fixed", fixed); err != nil {
				t.Fatal(err)
			}
			if err := svc.RegisterLocalDriver(tc.runtime, tc.make(t)); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(NewMux(svc, tokenCfg()))
			t.Cleanup(srv.Close)
			fixed.add("ses_1", "first")

			code, raw := labelCall(t, http.MethodPost,
				srv.URL+"/v1/machines/test-machine/sessions/ses_1/rename",
				testToken, map[string]any{"name": "second"}, nil)
			if code != http.StatusAccepted {
				t.Fatalf("rename = %d %s; want 202", code, raw)
			}
			for _, address := range []string{"ses_1", "second", "first"} {
				code, raw := labelCall(t, http.MethodGet,
					srv.URL+"/v1/machines/test-machine/sessions/"+address, testToken, nil, nil)
				if code != http.StatusOK {
					t.Fatalf("GET %q = %d %s; want 200", address, code, raw)
				}
				if s := decodeSession(t, raw); s.ID != "ses_1" || s.Name != "second" {
					t.Fatalf("GET %q = id %q name %q; want ses_1 / second", address, s.ID, s.Name)
				}
			}
		})
	}
}
