package remote

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/service"
)

// muster #461 across a real hop: caller -> entry service -> remote driver ->
// the peer's service -> one of the peer's TWO runtimes, both holding session id
// "s1". The id is only unique within a runtime (§2.2), so which one a call
// reaches is the caller's to say, and the peer's to resolve (§13.1).

// holder is a runtime on the peer that holds session "s1" and records what
// reached it. knows says how this runtime knows s1: "" or "live" reads it live,
// "ended" remembers it as ended (State answers dead, it is not listed, and a
// ReadSession answers no row), "never" has never had it.
type holder struct {
	stub.Driver
	rt fleet.RuntimeId

	knows string

	mu    sync.Mutex
	texts []string
	turns int
}

func (h *holder) listed() bool { return h.knows == "" || h.knows == "live" }

func (h *holder) session() fleet.Session {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "owner", ID: "s1"},
		Runtime:    h.rt, Cwd: "/work/" + fleet.AbsolutePath(h.rt), StartedAt: &ts,
		State: fleet.ObservedState(fleet.StatusIdle, "holder fixture", nil),
	}
}

func (h *holder) List(context.Context, fleet.Request, driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	items := []fleet.Session{}
	if h.listed() {
		items = append(items, h.session())
	}
	return fleet.NewCollection(items,
		[]fleet.SourceStatus{{Machine: "owner", Status: fleet.SourceOK, ObservedAt: time.Now()}})
}

func (h *holder) State(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	if ref.ID != "s1" || h.knows == "never" {
		return fleet.SessionState{}, fleet.ErrNoSuchSession
	}
	if h.knows == "ended" {
		return fleet.ObservedState(fleet.StatusDead, "holder fixture ended", nil), nil
	}
	return h.session().State, nil
}

// ReadSession is the one-pass answer the peer's resolver asks for first
// (muster #876): a live row, a `dead` state for an id it watched end, or a firm
// absence. A `dead` state with no Session and no error is what makes an ended
// runtime a holder (muster #871).
func (h *holder) ReadSession(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ []string) (driver.SessionRead, error) {
	switch {
	case ref.ID != "s1" || h.knows == "never":
		return driver.SessionRead{}, fleet.ErrNoSuchSession
	case h.knows == "ended":
		return driver.SessionRead{State: fleet.ObservedState(fleet.StatusDead, "holder fixture ended", nil)}, nil
	default:
		s := h.session()
		return driver.SessionRead{Session: &s}, nil
	}
}

func (h *holder) Send(_ context.Context, _ fleet.Request, _ fleet.SessionRef, text string, _ driver.SendOptions) (fleet.DeliveryReceipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.texts = append(h.texts, text)
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (h *holder) Turns(context.Context, fleet.Request, fleet.SessionRef, fleet.TurnsQuery) (fleet.TurnsPage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.turns++
	return fleet.TurnsPage{Turns: []fleet.Turn{{At: time.Now(), Text: "said under " + string(h.rt)}}}, nil
}

func (h *holder) sent() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.texts...)
}

func (h *holder) turnReads() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.turns
}

const hopToken = "hop-token"

// hopRig wires the entry service to a peer that registers the given runtimes
// and returns the entry server.
func hopRig(t *testing.T, holders ...*holder) *httptest.Server {
	t.Helper()
	svcB := service.New("owner")
	for _, h := range holders {
		if err := svcB.RegisterLocalDriver(h.rt, h); err != nil {
			t.Fatal(err)
		}
	}
	owner := httptest.NewServer(service.NewMux(svcB, service.Config{Token: hopToken, AllowLocalMutations: true}))
	t.Cleanup(owner.Close)

	svcA := service.New("entry")
	if err := svcA.RegisterPeerDriver("owner", New("owner", owner.URL, WithDeadline(2*time.Second))); err != nil {
		t.Fatal(err)
	}
	entry := httptest.NewServer(service.NewMux(svcA, service.Config{Token: hopToken, AllowLocalMutations: true, AllowPeerRelay: true}))
	t.Cleanup(entry.Close)
	return entry
}

// runtimeHop builds the entry service and the peer with its two runtimes, both
// holding session "s1" live.
func runtimeHop(t *testing.T) (entry *httptest.Server, alpha, beta *holder) {
	t.Helper()
	alpha = &holder{Driver: stub.Driver{DeadlineMs: 500}, rt: "alpha"}
	beta = &holder{Driver: stub.Driver{DeadlineMs: 500}, rt: "beta"}
	return hopRig(t, alpha, beta), alpha, beta
}

// endedHop builds the entry service and a peer whose runtime "beta" only
// remembers session "s1" as ended, while "alpha" never had it.
func endedHop(t *testing.T) (entry *httptest.Server, alpha, beta *holder) {
	t.Helper()
	alpha = &holder{Driver: stub.Driver{DeadlineMs: 500}, rt: "alpha", knows: "never"}
	beta = &holder{Driver: stub.Driver{DeadlineMs: 500}, rt: "beta", knows: "ended"}
	return hopRig(t, alpha, beta), alpha, beta
}

func hopCall(t *testing.T, srv *httptest.Server, method, path, body string) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, srv.URL+path, rdr)
	req.Header.Set("Authorization", "Bearer "+hopToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

// Reading the session: with a runtime named, the row it answers with is the one
// under that runtime. This machine forwards the name to the peer as ?runtime=
// and returns the peer's own answer — the peer resolves and picks the row
// (muster #871). It does not list the peer and choose a row here.
//
// The peer lists its runtimes in no fixed order, so one round could return the
// right row by luck; several make an implementation that ignores the name fail
// every time.
func TestHopGetSessionIsTheRowUnderTheNamedRuntime(t *testing.T) {
	entry, _, _ := runtimeHop(t)

	for round := 0; round < 8; round++ {
		for _, rt := range []string{"alpha", "beta"} {
			status, body := hopCall(t, entry, http.MethodGet, "/v1/machines/owner/sessions/s1?runtime="+rt, "")
			if status != http.StatusOK {
				t.Fatalf("?runtime=%s: status %d: %s", rt, status, body)
			}
			var got fleet.Session
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			if got.Runtime != fleet.RuntimeId(rt) || got.Cwd != fleet.AbsolutePath("/work/"+rt) {
				t.Fatalf("round %d: ?runtime=%s answered with the row of runtime %q (cwd %q)", round, rt, got.Runtime, got.Cwd)
			}
		}
	}
}

// A bare id the peer holds under both of its runtimes is the peer's own
// ambiguity, forwarded unchanged: this machine no longer lists the peer and
// picks a row itself (muster #871). Naming one still answers that runtime's row.
func TestHopBareGetOfAnIdBothRuntimesHoldIsThePeersAmbiguity(t *testing.T) {
	entry, _, _ := runtimeHop(t)

	status, body := hopCall(t, entry, http.MethodGet, "/v1/machines/owner/sessions/s1", "")
	if status != http.StatusBadRequest || !strings.Contains(string(body), "?runtime=") {
		t.Fatalf("bare id both runtimes hold: status %d: %s, want the peer's own invalid asking for ?runtime=", status, body)
	}

	for _, rt := range []string{"alpha", "beta"} {
		status, body := hopCall(t, entry, http.MethodGet, "/v1/machines/owner/sessions/s1?runtime="+rt, "")
		if status != http.StatusOK {
			t.Fatalf("?runtime=%s: status %d: %s", rt, status, body)
		}
		var got fleet.Session
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got.Runtime != fleet.RuntimeId(rt) {
			t.Fatalf("?runtime=%s answered runtime %q, want %s", rt, got.Runtime, rt)
		}
	}
}

// A bare id one runtime only remembers as ended — and the other never had —
// reads `dead` and names the runtime that holds the record: the same one-pass
// ending rule a local read has, across a hop (muster #871, #876). The owning
// machine's resolver must treat an ended runtime as the holder; without that it
// answers the ambiguity for two registered runtimes.
func TestHopBareGetOfAnEndedIdIsDead(t *testing.T) {
	entry, _, beta := endedHop(t)

	status, body := hopCall(t, entry, http.MethodGet, "/v1/machines/owner/sessions/s1", "")
	if status != http.StatusOK {
		t.Fatalf("a bare ended id through a peer = %d %s, want 200 with a dead state", status, body)
	}
	var got fleet.Session
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.State.Status != fleet.StatusDead {
		t.Fatalf("a bare ended id through a peer = %+v, want dead", got.State)
	}
	if got.Runtime != beta.rt {
		t.Fatalf("a relayed dead answer named runtime %q, want the peer's %q", got.Runtime, beta.rt)
	}
}

// A bare id one runtime holds live and the other only remembers as ended is held
// by both, so the read is the peer's ambiguity, naming the two — not the live row
// picked for the caller. Naming the live one answers its row (muster #912).
func TestHopBareGetOfAnIdOneRuntimeHoldsAndTheOtherRemembersIsAmbiguous(t *testing.T) {
	alpha := &holder{Driver: stub.Driver{DeadlineMs: 500}, rt: "alpha", knows: "live"}
	beta := &holder{Driver: stub.Driver{DeadlineMs: 500}, rt: "beta", knows: "ended"}
	entry := hopRig(t, alpha, beta)

	status, body := hopCall(t, entry, http.MethodGet, "/v1/machines/owner/sessions/s1", "")
	if status != http.StatusBadRequest {
		t.Fatalf("a bare id held live and remembered as ended = %d %s, want 400", status, body)
	}
	for _, want := range []string{"?runtime=", "alpha", "beta"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("the refusal %s does not mention %q", body, want)
		}
	}

	status, body = hopCall(t, entry, http.MethodGet, "/v1/machines/owner/sessions/s1?runtime=alpha", "")
	if status != http.StatusOK {
		t.Fatalf("?runtime=alpha: status %d: %s", status, body)
	}
	var got fleet.Session
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Runtime != alpha.rt || got.Cwd != "/work/alpha" || got.State.Status != fleet.StatusIdle {
		t.Fatalf("?runtime=alpha answered %+v, want alpha's live row", got)
	}
}

// A runtime that does not hold the id is not silently replaced by one that
// does: the peer's own answer reaches the caller.
func TestHopGetSessionUnderARuntimeThePeerLacksIsRefusedByThePeer(t *testing.T) {
	entry, _, _ := runtimeHop(t)

	status, body := hopCall(t, entry, http.MethodGet, "/v1/machines/owner/sessions/s1?runtime=gamma", "")
	if status != http.StatusNotFound {
		t.Fatalf("status %d: %s, want the peer's not_found for a runtime it does not have", status, body)
	}
}

// Input: without a runtime the peer answers "pass ?runtime=" — unchanged, and
// nothing is delivered to either. With one, exactly that runtime gets the text.
func TestHopInputReachesTheNamedRuntimeOnly(t *testing.T) {
	entry, alpha, beta := runtimeHop(t)
	const text = `{"text":"hello"}`

	status, body := hopCall(t, entry, http.MethodPost, "/v1/machines/owner/sessions/s1/input", text)
	if status != http.StatusBadRequest || !strings.Contains(string(body), "?runtime=") {
		t.Fatalf("no runtime: status %d: %s, want the peer's own invalid asking for ?runtime=", status, body)
	}
	if len(alpha.sent())+len(beta.sent()) != 0 {
		t.Fatalf("an unresolved call delivered input: alpha %v beta %v", alpha.sent(), beta.sent())
	}

	status, body = hopCall(t, entry, http.MethodPost, "/v1/machines/owner/sessions/s1/input?runtime=beta", text)
	if status != http.StatusOK {
		t.Fatalf("?runtime=beta: status %d: %s", status, body)
	}
	if got := beta.sent(); len(got) != 1 || got[0] != "hello" {
		t.Errorf("beta received %v, want [hello]", got)
	}
	if got := alpha.sent(); len(got) != 0 {
		t.Errorf("alpha received %v, want nothing: the caller named beta", got)
	}
}

// Turns is one of the routes that already took ?runtime= on the peer.
func TestHopTurnsAreReadFromTheNamedRuntime(t *testing.T) {
	entry, alpha, beta := runtimeHop(t)

	status, body := hopCall(t, entry, http.MethodGet, "/v1/machines/owner/sessions/s1/turns", "")
	if status != http.StatusBadRequest {
		t.Fatalf("no runtime: status %d: %s, want the peer's invalid", status, body)
	}

	status, body = hopCall(t, entry, http.MethodGet, "/v1/machines/owner/sessions/s1/turns?runtime=alpha", "")
	if status != http.StatusOK {
		t.Fatalf("?runtime=alpha: status %d: %s", status, body)
	}
	if !strings.Contains(string(body), "said under alpha") {
		t.Errorf("body %s, want alpha's turn", body)
	}
	if alpha.turnReads() != 1 || beta.turnReads() != 0 {
		t.Errorf("turn reads: alpha %d beta %d, want 1 and 0", alpha.turnReads(), beta.turnReads())
	}
}
