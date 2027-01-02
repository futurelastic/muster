package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// nameDriver wraps labelDriver as a full delivery substrate for muster #871's
// verb matrix: it adds the optional capabilities labelDriver lacks (turns, keys,
// interrupt, discard) and records the id every verb was addressed to, so a test
// can show a verb reached the resolved session rather than the string in the
// path.
type nameDriver struct {
	*labelDriver
	mu       sync.Mutex
	ids      []string
	turns    fleet.TurnsPage
	notReady bool
}

func newNameDriver() *nameDriver {
	return &nameDriver{labelDriver: newLabelDriver()}
}

func (d *nameDriver) record(id string) {
	d.mu.Lock()
	d.ids = append(d.ids, id)
	d.mu.Unlock()
}

// forget clears the recorded ids, so a test can assert that a refused verb made
// no driver call at all.
func (d *nameDriver) forget() {
	d.mu.Lock()
	d.ids = nil
	d.mu.Unlock()
}

// saw reports whether id was the one a recorded verb acted on.
func (d *nameDriver) saw(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Contains(d.ids, id)
}

// calls is how many verbs were recorded since the last forget.
func (d *nameDriver) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.ids)
}

// put inserts a live session with a chosen id, so a test can begin from a known
// name rather than the driver's generated one.
func (d *nameDriver) put(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	ts := d.epoch.Add(time.Duration(d.n) * time.Second)
	d.sessions[id] = fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "test-machine", ID: id},
		StartedAt:  &ts,
		State:      fleet.ObservedState(fleet.StatusIdle, "nameDriver fixture", nil),
	}
}

// Send records only a message it takes. A held message is retried by the hold
// loop whenever that runs, so a refused attempt must not count as a call of
// whatever a test is checking (muster #957).
func (d *nameDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	notReady := d.notReady
	d.mu.Unlock()
	if notReady {
		return fleet.DeliveryReceipt{}, driver.ErrSessionNotReady
	}
	d.record(ref.ID)
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted}, nil
}

// refuseAsNotReady makes every Send answer ErrSessionNotReady, so the service
// holds the message instead of delivering it — the simplest way to put a real
// hold on a session without a full NextTurnDeliverer (muster #871).
func (d *nameDriver) refuseAsNotReady() {
	d.mu.Lock()
	d.notReady = true
	d.mu.Unlock()
}

// ready lets Send deliver again, so a held message can be released.
func (d *nameDriver) ready() {
	d.mu.Lock()
	d.notReady = false
	d.mu.Unlock()
}

func (d *nameDriver) Turns(ctx context.Context, req fleet.Request, ref fleet.SessionRef, q fleet.TurnsQuery) (fleet.TurnsPage, error) {
	d.record(ref.ID)
	return d.turns, nil
}

func (d *nameDriver) Keys(ctx context.Context, req fleet.Request, ref fleet.SessionRef, key fleet.KeyName, expectDigest string) (fleet.DeliveryReceipt, error) {
	d.record(ref.ID)
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted}, nil
}

func (d *nameDriver) Interrupt(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.record(ref.ID)
	return fleet.Ack{Accepted: true}, nil
}

func (d *nameDriver) Discard(ctx context.Context, req fleet.Request, ref fleet.SessionRef, expectDigest string, opts driver.DiscardOptions) (fleet.Ack, error) {
	d.record(ref.ID)
	return fleet.Ack{Accepted: true}, nil
}

func (d *nameDriver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.record(ref.ID)
	return d.labelDriver.Close(ctx, req, ref)
}

func (d *nameDriver) Rename(ctx context.Context, req fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error) {
	d.record(ref.ID)
	return d.labelDriver.Rename(ctx, req, ref, to)
}

// oldNameRig is a service over a nameDriver on its own state directory, so a
// test can restart it and watch what survives (muster #871).
type oldNameRig struct {
	t   *testing.T
	dir string
	d   *nameDriver
	srv *httptest.Server
	svc *Service
}

func newOldNameRig(t *testing.T) *oldNameRig {
	t.Helper()
	r := &oldNameRig{t: t, dir: t.TempDir(), d: newNameDriver()}
	r.start()
	t.Cleanup(r.close)
	return r
}

func (r *oldNameRig) start() {
	r.t.Helper()
	st, err := state.Open(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	svc, err := NewWithState("test-machine", st)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("fake", r.d); err != nil {
		r.t.Fatal(err)
	}
	r.svc = svc
	r.srv = httptest.NewServer(NewMux(svc, tokenCfg()))
}

func (r *oldNameRig) restart() {
	r.t.Helper()
	r.close()
	r.start()
}

func (r *oldNameRig) close() {
	if r.srv != nil {
		r.srv.Close()
		r.srv = nil
	}
	if r.svc != nil {
		_ = r.svc.Close()
		r.svc = nil
	}
}

// callHeader performs one request and returns status, response headers and body.
func callHeader(t *testing.T, method, u, token string, body any) (int, http.Header, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, u, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

// A session renamed twice still answers to each earlier name: a read, a send and
// a /turns all reach the session it is now, and the answer names it (muster
// #871).
func TestOldName_ReachesTheSession(t *testing.T) {
	t.Run("live", func(t *testing.T) { oldNameReaches(t, false) })
	t.Run("after restart", func(t *testing.T) { oldNameReaches(t, true) })
}

func oldNameReaches(t *testing.T, restart bool) {
	t.Helper()
	r := newOldNameRig(t)
	r.d.put("a")
	renameLocal(t, r.srv, "a", "b")
	renameLocal(t, r.srv, "b", "plan 💬")
	if restart {
		r.restart()
	}

	const present = "plan 💬"
	for _, old := range []string{"a", "b"} {
		code, body := labelCall(t, http.MethodGet,
			r.srv.URL+"/v1/machines/test-machine/sessions/"+url.PathEscape(old), testToken, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET by %q = %d %s", old, code, body)
		}
		got := decodeSession(t, body)
		if got.ID != present {
			t.Errorf("GET by %q answered for %q, want %q", old, got.ID, present)
		}
		if want := []string{"b", "a"}; !slices.Equal(got.PreviousNames, want) {
			t.Errorf("GET by %q previousNames = %v, want %v", old, got.PreviousNames, want)
		}

		code, hdr, body := callHeader(t, http.MethodPost,
			r.srv.URL+"/v1/machines/test-machine/sessions/"+url.PathEscape(old)+"/input", testToken,
			map[string]any{"text": "hello"})
		if code != http.StatusAccepted && code != http.StatusOK {
			t.Fatalf("send by %q = %d %s", old, code, body)
		}
		moved := hdr.Get("Fleet-Name-Moved")
		if moved == "" {
			t.Fatalf("send by %q carried no Fleet-Name-Moved header", old)
		}
		for i := 0; i < len(moved); i++ {
			if moved[i] > 0x7f {
				t.Fatalf("Fleet-Name-Moved %q is not ASCII", moved)
			}
		}
		name, err := url.PathUnescape(moved)
		if err != nil {
			t.Fatalf("Fleet-Name-Moved %q does not unescape: %v", moved, err)
		}
		if name != present {
			t.Errorf("Fleet-Name-Moved %q decodes to %q, want %q", moved, name, present)
		}

		code, body = labelCall(t, http.MethodGet,
			r.srv.URL+"/v1/machines/test-machine/sessions/"+url.PathEscape(old)+"/turns", testToken, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("turns by %q = %d %s", old, code, body)
		}
	}
	if !r.d.saw(present) {
		t.Errorf("the driver was never addressed by the present id %q", present)
	}

	// The name the header decodes to is itself a usable path segment.
	code, body := labelCall(t, http.MethodPost,
		r.srv.URL+"/v1/machines/test-machine/sessions/"+url.PathEscape(present)+"/input", testToken,
		map[string]any{"text": "again"}, nil)
	if code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("send by the decoded present name = %d %s", code, body)
	}
}

// Every changing verb addressed by an earlier name changes nothing and answers
// 409 stale-name, naming the present id, without reaching the driver (muster
// #871).
func TestOldName_FiveVerbsRefuse(t *testing.T) {
	r := newOldNameRig(t)
	r.d.put("a")
	renameLocal(t, r.srv, "a", "b")
	r.d.forget()

	verbs := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"interrupt", http.MethodPost, "/interrupt", nil},
		{"close", http.MethodDelete, "", nil},
		{"discard", http.MethodPost, "/discard", nil},
		{"rename", http.MethodPost, "/rename", map[string]any{"name": "x"}},
		{"keys", http.MethodPost, "/keys", map[string]any{"key": "Enter"}},
	}
	for _, v := range verbs {
		code, body := labelCall(t, v.method,
			r.srv.URL+"/v1/machines/test-machine/sessions/a"+v.path, testToken, v.body, nil)
		if code != http.StatusConflict {
			t.Errorf("%s by an earlier name = %d %s, want 409", v.name, code, body)
			continue
		}
		var wrapper struct {
			Error fleet.Error `json:"error"`
		}
		if err := json.Unmarshal(body, &wrapper); err != nil {
			t.Fatalf("decoding the %s refusal %s: %v", v.name, body, err)
		}
		if wrapper.Error.Reason != fleet.ReasonStaleName {
			t.Errorf("%s reason = %q, want %q", v.name, wrapper.Error.Reason, fleet.ReasonStaleName)
		}
		if wrapper.Error.Session == nil || wrapper.Error.Session.ID != "b" {
			t.Errorf("%s refusal names session %+v, want the present id %q", v.name, wrapper.Error.Session, "b")
		}
	}
	if n := r.d.calls(); n != 0 {
		t.Errorf("a refused verb reached the driver %d times, want none", n)
	}
}

// When a new session takes a name an earlier one left, a message addressed by
// that name reaches the new session, with no Fleet-Name-Moved header, and a hold
// made before the rename stays with the first session (muster #871).
func TestOldName_TakenByANewSession(t *testing.T) {
	r := newOldNameRig(t)
	r.d.put("a")

	// A hold made while the first session still owns the name.
	r.d.refuseAsNotReady()
	code, raw := labelCall(t, http.MethodPost,
		r.srv.URL+"/v1/machines/test-machine/sessions/a/input", testToken,
		map[string]any{"text": "for the first"}, nil)
	var held fleet.DeliveryReceipt
	if code != http.StatusOK || json.Unmarshal(raw, &held) != nil {
		t.Fatalf("holding a send on a = %d %s", code, raw)
	}
	if held.Outcome != fleet.OutcomeDeferred || held.HoldID == "" {
		t.Fatalf("hold on a = %+v, want a deferred hold", held)
	}

	renameLocal(t, r.srv, "a", "b")
	// The hold followed the session to its new id.
	if n := len(r.svc.holds.queueOf("b")); n != 1 {
		t.Errorf("the hold queue under b holds %d, want the one made before the rename", n)
	}
	if n := len(r.svc.holds.queueOf("a")); n != 0 {
		t.Errorf("the hold queue under a holds %d, want none", n)
	}

	// A new session takes the name the first one left.
	r.d.put("a")
	r.d.ready()
	r.d.forget()

	code, hdr, body := callHeader(t, http.MethodPost,
		r.srv.URL+"/v1/machines/test-machine/sessions/a/input", testToken,
		map[string]any{"text": "for the new one"})
	if code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("send to the name a new session took = %d %s", code, body)
	}
	if moved := hdr.Get("Fleet-Name-Moved"); moved != "" {
		t.Errorf("a send to a name a live session holds carried Fleet-Name-Moved %q, want none", moved)
	}
	if !r.d.saw("a") {
		t.Errorf("the message did not reach the new session under %q", "a")
	}
}

// A session closed under its present name is gone under its earlier names too:
// addressing one is not found (muster #871).
func TestOldName_GoneAfterClose(t *testing.T) {
	r := newOldNameRig(t)
	r.d.put("a")
	renameLocal(t, r.srv, "a", "b")

	code, body := labelCall(t, http.MethodDelete,
		r.srv.URL+"/v1/machines/test-machine/sessions/b", testToken, nil, nil)
	if code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("close by the present name = %d %s", code, body)
	}

	for _, old := range []string{"a", "b"} {
		code, body := labelCall(t, http.MethodGet,
			r.srv.URL+"/v1/machines/test-machine/sessions/"+old, testToken, nil, nil)
		if code != http.StatusNotFound {
			t.Errorf("GET by %q after the close = %d %s, want 404", old, code, body)
		}
	}
}

// An address that fits more than one live session is refused with the
// candidates, newest first; a session that has ended is not a candidate (muster
// #871).
func TestOldName_Ambiguous(t *testing.T) {
	r := newOldNameRig(t)
	// Two runs both left the name "a": the first became x, the second y. Each
	// rename carries the run's startedAt, so the candidates have an order.
	r.d.put("a")
	renameAt(t, r.srv, "a", "x", r.d.epoch.Add(time.Second))
	r.d.put("a")
	renameAt(t, r.srv, "a", "y", r.d.epoch.Add(2*time.Second))

	code, body := labelCall(t, http.MethodGet,
		r.srv.URL+"/v1/machines/test-machine/sessions/a", testToken, nil, nil)
	if code != http.StatusConflict {
		t.Fatalf("GET by an ambiguous name = %d %s, want 409", code, body)
	}
	var wrapper struct {
		Error fleet.Error `json:"error"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		t.Fatalf("decoding the ambiguity %s: %v", body, err)
	}
	if wrapper.Error.Reason != fleet.ReasonAmbiguousName {
		t.Errorf("reason = %q, want %q", wrapper.Error.Reason, fleet.ReasonAmbiguousName)
	}
	got := make([]string, 0, len(wrapper.Error.Candidates))
	for _, c := range wrapper.Error.Candidates {
		got = append(got, c.ID)
	}
	if want := []string{"y", "x"}; !slices.Equal(got, want) {
		t.Errorf("candidates = %v, want %v (newest first)", got, want)
	}

	// An ended session is not a candidate: close the newer one, and the address
	// resolves to the one that is still live.
	code, body = labelCall(t, http.MethodDelete,
		r.srv.URL+"/v1/machines/test-machine/sessions/y", testToken, nil, nil)
	if code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("close y = %d %s", code, body)
	}
	code, body = labelCall(t, http.MethodGet,
		r.srv.URL+"/v1/machines/test-machine/sessions/a", testToken, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET by the name after one candidate ended = %d %s, want 200", code, body)
	}
	if got := decodeSession(t, body); got.ID != "x" {
		t.Errorf("after y ended, a resolved to %q, want %q", got.ID, "x")
	}
}

// A caller that holds no read grant resolves no names: an address that is an
// earlier name is treated as an unknown string, and the answer is the same
// not_found, apart from the address it names (muster #871).
func TestOldName_CallerWithoutRead(t *testing.T) {
	d := newNameDriver()
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	const token = "label-token"
	srv := httptest.NewServer(NewMux(svc, Config{
		Principals: []Principal{{
			Name:   "labeler",
			Token:  token,
			Grants: []Grant{GrantLabel, GrantRename},
		}},
	}))
	t.Cleanup(srv.Close)

	d.put("a")
	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/a/rename", token,
		map[string]any{"name": "b"}, nil)
	if code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("rename a -> b = %d %s", code, raw)
	}

	label := func(id string) (int, []byte) {
		return labelCall(t, http.MethodPost,
			srv.URL+"/v1/machines/test-machine/sessions/"+id+"/labels", token,
			map[string]any{"labels": map[string]any{"k": "v"}}, nil)
	}
	codeOld, bodyOld := label("a")
	codeUnknown, bodyUnknown := label("no-such-name")
	if codeOld != http.StatusNotFound || codeUnknown != http.StatusNotFound {
		t.Fatalf("labels by an earlier name = %d %s; by an unknown string = %d %s; want both 404",
			codeOld, bodyOld, codeUnknown, bodyUnknown)
	}

	var oldErr, unknownErr struct {
		Error fleet.Error `json:"error"`
	}
	if err := json.Unmarshal(bodyOld, &oldErr); err != nil {
		t.Fatalf("decoding the earlier-name answer %s: %v", bodyOld, err)
	}
	if err := json.Unmarshal(bodyUnknown, &unknownErr); err != nil {
		t.Fatalf("decoding the unknown-string answer %s: %v", bodyUnknown, err)
	}
	if oldErr.Error.Kind != unknownErr.Error.Kind {
		t.Errorf("kinds differ: earlier name %q, unknown string %q", oldErr.Error.Kind, unknownErr.Error.Kind)
	}
	norm := func(msg, addr string) string { return strings.ReplaceAll(msg, `"`+addr+`"`, `"<addr>"`) }
	if got, want := norm(oldErr.Error.Message, "a"), norm(unknownErr.Error.Message, "no-such-name"); got != want {
		t.Errorf("the earlier-name answer says %q, the unknown-string answer %q; want the same apart from the address",
			oldErr.Error.Message, unknownErr.Error.Message)
	}
}

// A changing verb addressed by an earlier name is refused while a paced relaunch
// holds the session under its present id: address re-admits the resolved id,
// which unlessRelaunching never saw because the path named the earlier name
// (muster #871).
func TestOldName_RelaunchingSessionIsRefused(t *testing.T) {
	r := newOldNameRig(t)
	r.d.put("a")
	renameLocal(t, r.srv, "a", "b")

	// A paced relaunch holds the session under the id it has now.
	if !r.svc.relaunch.mark("fake", "b") {
		t.Fatal("could not mark the session for a relaunch")
	}
	defer r.svc.relaunch.unmark("fake", "b")

	code, body := labelCall(t, http.MethodPost,
		r.srv.URL+"/v1/machines/test-machine/sessions/a/input", testToken,
		map[string]any{"text": "hello"}, nil)
	if code != http.StatusConflict {
		t.Fatalf("a send by an earlier name to a relaunching session = %d %s, want 409", code, body)
	}
	var wrapper struct {
		Error fleet.Error `json:"error"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		t.Fatalf("decoding the refusal %s: %v", body, err)
	}
	if wrapper.Error.Reason != fleet.ReasonRelaunching {
		t.Errorf("reason = %q, want %q", wrapper.Error.Reason, fleet.ReasonRelaunching)
	}
}

// renameAt renames a session through the API carrying the run's startedAt, so
// the history record it leaves has a real order to sort candidates by.
func renameAt(t *testing.T, srv *httptest.Server, id, to string, startedAt time.Time) {
	t.Helper()
	u := srv.URL + "/v1/machines/test-machine/sessions/" + id + "/rename?startedAt=" +
		url.QueryEscape(startedAt.Format(time.RFC3339Nano))
	code, raw := labelCall(t, http.MethodPost, u, testToken, map[string]any{"name": to}, nil)
	if code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("rename %s -> %s = %d %s", id, to, code, raw)
	}
}

// Every session route in the API description is classified by what it does with
// an address that is an earlier name, and each one either acts on the resolved
// id or refuses — a route added later fails here until it is listed (muster
// #871).
func TestAddress_EveryRouteUsesTheResolvedId(t *testing.T) {
	modes := map[string]addressMode{
		"GET " + sessionPath:                         actsOnOldName,
		"GET " + sessionPath + "/environment":        actsOnOldName,
		"GET " + sessionPath + "/turns":              actsOnOldName,
		"GET " + sessionPath + "/record":             actsOnOldName,
		"GET " + sessionPath + "/record/media/{ref}": actsOnOldName,
		"GET " + sessionPath + "/sent":               actsOnOldName,
		"GET " + sessionPath + "/composer":           actsOnOldName,
		"POST " + sessionPath + "/input":             actsOnOldName,
		"GET " + sessionPath + "/holds":              actsOnOldName,
		"GET " + sessionPath + "/speaker":            actsOnOldName,
		"DELETE " + sessionPath + "/holds/{holdId}":  actsOnOldName,
		"POST " + sessionPath + "/respond":           actsOnOldName,
		"POST " + sessionPath + "/labels":            actsOnOldName,
		"POST " + sessionPath + "/remote-control":    actsOnOldName,
		"POST " + sessionPath + "/sleep":             actsOnOldName,
		"POST " + sessionPath + "/model":             actsOnOldName,
		"POST " + sessionPath + "/effort":            actsOnOldName,
		"POST " + sessionPath + "/revive":            actsOnOldName,
		"POST " + sessionPath + "/interrupt":         refusesOldName,
		"DELETE " + sessionPath:                      refusesOldName,
		"POST " + sessionPath + "/discard":           refusesOldName,
		"POST " + sessionPath + "/rename":            refusesOldName,
		"POST " + sessionPath + "/keys":              refusesOldName,
	}

	// Completeness: every session route the description carries is classified.
	// A route added later fails here until it is listed.
	for _, rt := range apiRoutes() {
		if !isSessionRoute(rt.pattern) {
			continue
		}
		if _, ok := modes[rt.pattern]; !ok {
			t.Errorf("session route %q is not classified as acting or refusing", rt.pattern)
		}
	}
	for pattern := range modes {
		if !slices.ContainsFunc(apiRoutes(), func(rt apiRoute) bool { return rt.pattern == pattern }) {
			t.Errorf("the table lists %q, which is not a session route in the API description", pattern)
		}
	}

	for pattern, mode := range modes {
		t.Run(pattern, func(t *testing.T) {
			// A session a→b, with a hold that followed it to b.
			r := newOldNameRig(t)
			r.d.put("a")
			r.d.refuseAsNotReady()
			code, raw := labelCall(t, http.MethodPost,
				r.srv.URL+"/v1/machines/test-machine/sessions/a/input", testToken,
				map[string]any{"text": "held"}, nil)
			var held fleet.DeliveryReceipt
			if code != http.StatusOK || json.Unmarshal(raw, &held) != nil || held.HoldID == "" {
				t.Fatalf("holding a send on a = %d %s", code, raw)
			}
			renameLocal(t, r.srv, "a", "b")
			// The session stays not ready: a held message that could be
			// delivered would be counted as the route's own call (muster #957).
			r.d.forget()

			method, path, _ := strings.Cut(pattern, " ")
			u := r.srv.URL + strings.NewReplacer(
				"{machine}", "test-machine", "{id}", "a", "{holdId}", held.HoldID, "{ref}", "x",
			).Replace(path)
			code, hdr, body := callHeader(t, method, u, testToken, routeBody(pattern))

			if mode == refusesOldName {
				if code != http.StatusConflict {
					t.Fatalf("%s by an earlier name = %d %s, want 409", pattern, code, body)
				}
				var wrapper struct {
					Error fleet.Error `json:"error"`
				}
				if err := json.Unmarshal(body, &wrapper); err != nil {
					t.Fatalf("decoding the refusal %s: %v", body, err)
				}
				if wrapper.Error.Reason != fleet.ReasonStaleName {
					t.Errorf("%s reason = %q, want %q", pattern, wrapper.Error.Reason, fleet.ReasonStaleName)
				}
				if n := r.d.calls(); n != 0 {
					t.Errorf("%s reached the driver %d times, want none", pattern, n)
				}
				return
			}

			// The single-session GET carries the names in its body and suppresses
			// the header; every other acting route names the present id in the
			// header.
			if pattern == "GET "+sessionPath {
				if code != http.StatusOK {
					t.Fatalf("%s by an earlier name = %d %s", pattern, code, body)
				}
				if got := decodeSession(t, body); got.ID != "b" {
					t.Errorf("%s by an earlier name answered for %q, want %q", pattern, got.ID, "b")
				}
				return
			}
			moved := hdr.Get("Fleet-Name-Moved")
			if moved == "" {
				t.Fatalf("%s by an earlier name carried no Fleet-Name-Moved header (status %d: %s)", pattern, code, body)
			}
			name, err := url.PathUnescape(moved)
			if err != nil || name != "b" {
				t.Errorf("%s Fleet-Name-Moved %q decodes to %q, want %q", pattern, moved, name, "b")
			}
		})
	}
}

// isSessionRoute reports whether an API pattern addresses one session by its id.
func isSessionRoute(pattern string) bool {
	_, path, ok := strings.Cut(pattern, " ")
	if !ok {
		return false
	}
	return path == sessionPath || strings.HasPrefix(path, sessionPath+"/")
}

// routeBody is the smallest valid body each session route needs to reach its
// resolver, so a malformed body cannot be mistaken for a resolution failure.
func routeBody(pattern string) any {
	switch pattern {
	case "POST " + sessionPath + "/input":
		return map[string]any{"text": "hi"}
	case "POST " + sessionPath + "/respond":
		return map[string]any{"text": "hi"}
	case "POST " + sessionPath + "/labels":
		return map[string]any{"labels": map[string]any{"a": "b"}}
	case "POST " + sessionPath + "/remote-control":
		return map[string]any{"enabled": true}
	case "POST " + sessionPath + "/sleep":
		return map[string]any{"sleepAfter": "5m"}
	case "POST " + sessionPath + "/model":
		return map[string]any{"model": "opus"}
	case "POST " + sessionPath + "/effort":
		return map[string]any{"effort": "high"}
	case "POST " + sessionPath + "/revive":
		return map[string]any{"env": map[string]string{"FOO": "bar"}}
	case "POST " + sessionPath + "/rename":
		return map[string]any{"name": "x"}
	case "POST " + sessionPath + "/keys":
		return map[string]any{"key": "Enter"}
	default:
		return nil
	}
}
