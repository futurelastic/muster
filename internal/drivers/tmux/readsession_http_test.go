package tmux

// muster #876: over the HTTP route, an id this machine never had and an id it
// watched end each cost one pane pass, and the two answers stay distinct. A name
// a session left costs no extra pass either.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/telemetry"
)

// getSession issues an authenticated GET of one session (path may carry a query)
// and returns the status and the raw body.
func getSession(t *testing.T, srv *httptest.Server, token, path string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/machines/testbox/sessions/"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, raw
}

// deleteSession issues an authenticated DELETE of one session (path may carry a
// query) and returns the status and the raw body.
func deleteSession(t *testing.T, srv *httptest.Server, token, path string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, srv.URL+"/v1/machines/testbox/sessions/"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, raw
}

// listSessions issues an authenticated local list, which is what folds the
// machine's sessions — and their startedAt — into the service's name history.
func listSessions(t *testing.T, srv *httptest.Server, token string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/sessions?scope=local", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list sessions = %d", resp.StatusCode)
	}
}

// readPasses is the passes a request made itself. When an address names no
// live session the resolver also schedules a background sweep (plan §3.5); that
// refresh is a separate reason and not part of the answer, so it is not counted
// here (plan: "the table asserts passes per reason").
func readPasses(byReason map[string]passFigures) int64 {
	var n int64
	for reason, f := range byReason {
		if reason == "sweep" {
			continue
		}
		n += f.passes
	}
	return n
}

// An id this machine never had, and one it watched end, each cost one pane pass
// over the route — with a runtime hint, without one across two runtimes, and on
// a machine with a single runtime. An ended id must read `dead` whichever
// runtime is the default, because the runtime that holds its record is a holder
// (muster #871); only a NEVER-SEEN id with no default stays the ambiguous
// refusal.
//
// A relayed row reads through a second service and the real peer driver: the one
// pass is counted on the machine that owns the session (muster #912).
func TestReadingAnAbsentSessionMakesOnePass(t *testing.T) {
	const token = "t876"
	cases := []struct {
		name      string
		ended     bool
		runtimes  int
		query     string
		defaultRT string // the default runtime when two are registered; "" = none
		relayed   bool   // read through a peer of the owning machine
	}{
		{"never had, two runtimes, no hint", false, 2, "", "tmux", false},
		{"never had, two runtimes, runtime hint", false, 2, "?runtime=tmux", "tmux", false},
		{"never had, one runtime", false, 1, "", "", false},
		{"ended, two runtimes, no hint", true, 2, "", "tmux", false},
		{"ended, two runtimes, runtime hint", true, 2, "?runtime=tmux", "tmux", false},
		{"ended, one runtime", true, 1, "", "", false},
		// The regression the fix closes: the terminal runtime holds beta's
		// ended record, but it is not the default (or there is no default), so
		// the bare id must still resolve to it and answer `dead`.
		{"ended, two runtimes, no default", true, 2, "", "", false},
		{"ended, two runtimes, other is the default", true, 2, "", "other", false},
		{"never had, relayed", false, 2, "", "tmux", true},
		{"ended, relayed", true, 2, "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := telemetry.New()
			f := twoSessions()
			d := countedDriver(f, reg)
			svc := service.New("testbox")
			if err := svc.RegisterLocalDriver("tmux", d); err != nil {
				t.Fatal(err)
			}
			if tc.runtimes == 2 {
				if err := svc.RegisterLocalDriver("other", &stub.Driver{DeadlineMs: 200}); err != nil {
					t.Fatal(err)
				}
				if tc.defaultRT != "" {
					if err := svc.SetDefaultRuntime(fleet.RuntimeId(tc.defaultRT)); err != nil {
						t.Fatal(err)
					}
				}
			}
			serve := func(svc *service.Service) *httptest.Server {
				srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: token, AllowPeerRelay: true}))
				t.Cleanup(srv.Close)
				return srv
			}
			srv := serve(svc)
			if tc.relayed {
				relay := service.New("relaybox")
				if err := relay.RegisterPeerDriver("testbox", remote.New("testbox", srv.URL,
					remote.WithSelf("relaybox"), remote.WithIdentity(token))); err != nil {
					t.Fatal(err)
				}
				srv = serve(relay)
			}

			id := "nobody"
			if tc.ended {
				id = "beta"
				if _, err := d.List(context.Background(), testCaller, listAll()); err != nil {
					t.Fatal(err)
				}
				f.mu.Lock()
				f.sessions = f.sessions[:1] // beta's process is gone
				f.mu.Unlock()
			}
			before, _ := passesOf(t, reg)

			code, raw := getSession(t, srv, token, id+tc.query)
			after, _ := passesOf(t, reg)
			if n := readPasses(after) - readPasses(before); n != 1 {
				t.Errorf("reading %q cost %d passes, want one", id, n)
			}

			if tc.ended {
				if code != http.StatusOK {
					t.Fatalf("GET %q = %d %s, want 200 with a dead state", id, code, raw)
				}
				var s fleet.Session
				if err := json.Unmarshal(raw, &s); err != nil {
					t.Fatalf("decoding %s: %v", raw, err)
				}
				if s.State.Status != fleet.StatusDead {
					t.Errorf("GET %q = %+v, want dead", id, s.State)
				}
				if tc.relayed && s.Runtime != "tmux" {
					t.Errorf("a relayed dead answer named runtime %q, want the peer's %q", s.Runtime, "tmux")
				}
			} else {
				if code != http.StatusNotFound {
					t.Fatalf("GET %q = %d %s, want 404 not_found", id, code, raw)
				}
			}
		})
	}
}

// A read addressed by a name the session left costs one pass and answers the
// present id; an absent id whose name the history still carries costs one too.
func TestReadingAnOldNameMakesOnePass(t *testing.T) {
	const token = "t876b"
	reg := telemetry.New()
	f := twoSessions()
	d := countedDriver(f, reg)
	svc := service.New("testbox")
	if err := svc.RegisterLocalDriver("tmux", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: token, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)

	listSessions(t, srv, token)
	// Rename beta to delta through the API, so the history carries the old name.
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/v1/machines/testbox/sessions/beta/rename", strings.NewReader(`{"name":"delta"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		t.Fatalf("rename = %d", resp.StatusCode)
	}

	// Reading by the name beta left costs one pass and answers the present id.
	before, _ := passesOf(t, reg)
	code, raw := getSession(t, srv, token, "beta")
	after, _ := passesOf(t, reg)
	if code != http.StatusOK {
		t.Fatalf("GET by the old name = %d %s", code, raw)
	}
	var s fleet.Session
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	if s.ID != "delta" {
		t.Errorf("GET by beta answered for %q, want delta", s.ID)
	}
	if n := readPasses(after) - readPasses(before); n != 1 {
		t.Errorf("an old-name read cost %d passes, want one", n)
	}

	// An absent id whose name the history still carries also costs one pass.
	f.mu.Lock()
	f.sessions = f.sessions[:1] // delta's process is gone
	f.mu.Unlock()
	before, _ = passesOf(t, reg)
	code, raw = getSession(t, srv, token, "beta")
	after, _ = passesOf(t, reg)
	if n := readPasses(after) - readPasses(before); n != 1 {
		t.Errorf("an absent old-name read cost %d passes, want one", n)
	}
	if code != http.StatusNotFound {
		t.Fatalf("GET the absent old name = %d %s, want 404 not_found", code, raw)
	}
}

// assertNotAbsence fails when a read that could not be made answered 404 or a
// `dead` state — the two answers that mean "the machine looked and found
// nothing", which a failed read must never be mistaken for (§5.7).
func assertNotAbsence(t *testing.T, code int, raw []byte) {
	t.Helper()
	if code == http.StatusNotFound {
		t.Fatalf("an unreadable read answered 404: %s", raw)
	}
	var s fleet.Session
	if err := json.Unmarshal(raw, &s); err == nil && s.State.Status == fleet.StatusDead {
		t.Fatalf("an unreadable read answered dead: %s", raw)
	}
}

// A multiplexer that cannot be read, and a default server that was not read,
// answer neither 404 nor `dead`: absence and failure are different answers
// (§5.7). The failing multiplexer is the service's own; the unread default
// server is the second server beside it (muster #857).
func TestReadingAnUnreadableSessionIsNotAbsence(t *testing.T) {
	t.Run("a failing multiplexer", func(t *testing.T) {
		const token = "t876-fail"
		f := twoSessions()
		d := countedDriver(f, telemetry.New())
		svc := service.New("testbox")
		if err := svc.RegisterLocalDriver("tmux", d); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: token}))
		t.Cleanup(srv.Close)

		f.setFailList(true)
		code, raw := getSession(t, srv, token, "beta")
		assertNotAbsence(t, code, raw)
	})

	t.Run("an unread default server", func(t *testing.T) {
		const token = "t876-unread"
		m := newTwoServerMux(t)
		m.say(brokenServerAnswer)
		svc := service.New("testbox")
		if err := svc.RegisterLocalDriver("tmux", m.driver()); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: token}))
		t.Cleanup(srv.Close)

		// An id this service's own server has never had may be on the server
		// that was not read: unknown, never "no such session".
		code, raw := getSession(t, srv, token, "nobody")
		assertNotAbsence(t, code, raw)
	})
}
