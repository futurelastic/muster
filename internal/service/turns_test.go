package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// turnsDriver is stub.Driver that can read turns and remembers what it was asked.
type turnsDriver struct {
	stub.Driver
	mu   sync.Mutex
	got  []fleet.TurnsQuery
	reqs []fleet.Request
	page fleet.TurnsPage
	err  error
}

func (d *turnsDriver) Turns(_ context.Context, req fleet.Request, _ fleet.SessionRef, q fleet.TurnsQuery) (fleet.TurnsPage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.got = append(d.got, q)
	d.reqs = append(d.reqs, req)
	return d.page, d.err
}

func turnsServer(t *testing.T, d *turnsDriver, cfg Config) *httptest.Server {
	t.Helper()
	svc := New("owner")
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	if cfg.Token == "" && len(cfg.Principals) == 0 {
		cfg.Token = testToken
	}
	srv := httptest.NewServer(NewMux(svc, cfg))
	t.Cleanup(srv.Close)
	return srv
}

func getTurns(t *testing.T, srv *httptest.Server, token, query string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/machines/owner/sessions/s1/turns"+query, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func captureLog(t *testing.T) *lockedLog {
	t.Helper()
	buf := &lockedLog{}
	old := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

// lockedLog is a captured log that may be read while something still writes to
// it: a peer driver's background probe (muster #592) can reach a test server,
// and be logged there, after the call under test has been answered.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestTurns_ServesThePageAndForwardsTheQuery(t *testing.T) {
	at := time.Date(2026, 10, 4, 10, 0, 4, 0, time.UTC)
	d := &turnsDriver{Driver: stub.Driver{DeadlineMs: 500},
		page: fleet.TurnsPage{Turns: []fleet.Turn{{At: at, Text: "what the agent said"}}, Next: "cur-2"}}
	srv := turnsServer(t, d, Config{})
	logs := captureLog(t)

	started := "2026-10-04T09:00:00Z"
	resp, body := getTurns(t, srv, testToken, "?since=cur-1&limit=7&startedAt="+started)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	var page fleet.TurnsPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Turns) != 1 || page.Turns[0].Text != "what the agent said" || !page.Turns[0].At.Equal(at) || page.Next != "cur-2" {
		t.Fatalf("page = %+v", page)
	}
	if len(d.got) != 1 || d.got[0].Since != "cur-1" || d.got[0].Limit != 7 {
		t.Errorf("driver saw %+v", d.got)
	}
	if want := d.reqs[0].Expect.StartedAt; want == nil || want.UTC().Format(time.RFC3339) != started {
		t.Errorf("startedAt did not reach the driver: %v", want)
	}

	line := logs.String()
	for _, want := range []string{"audit:", "verb=read-turns", "owner/s1", "turns=1", "pending=0", "outcome=performed"} {
		if !strings.Contains(line, want) {
			t.Errorf("audit line lacks %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "what the agent said") {
		t.Errorf("the audit line carries the content it is auditing:\n%s", line)
	}
}

// muster #506: a poller that holds a cursor is told only what is new, so a run of
// turns=0 on its reads is the right answer — and the line used to read the same as
// a tail read that came back empty. The line now says which kind of read it was,
// and whether a cursor read moved, without ever carrying the cursor.
func TestTurns_TheAuditLineSaysWhetherTheReadWasFromACursor(t *testing.T) {
	const since = "SINCE-CURSOR-VALUE"
	const next = "NEXT-CURSOR-VALUE"
	at := time.Date(2026, 10, 4, 10, 0, 4, 0, time.UTC)
	cases := []struct {
		name    string
		query   string
		page    fleet.TurnsPage
		want    []string
		wantNot []string
	}{
		{
			name:    "a tail read that came back empty",
			query:   "",
			page:    fleet.TurnsPage{Next: next},
			want:    []string{"turns=0", " from=tail ", " took="},
			wantNot: []string{"moved="},
		},
		{
			name:  "a cursor read that found nothing new",
			query: "?since=" + since,
			page:  fleet.TurnsPage{Next: since},
			want:  []string{"turns=0", " from=cursor moved=0 took="},
		},
		{
			name:  "a cursor read that advanced without a turn",
			query: "?since=" + since,
			page:  fleet.TurnsPage{Next: next},
			want:  []string{"turns=0", " from=cursor moved=1 took="},
		},
		{
			name:  "a cursor read that returned a turn",
			query: "?since=" + since,
			page:  fleet.TurnsPage{Turns: []fleet.Turn{{At: at, Text: "words the line must not carry"}}, Next: next},
			want:  []string{"turns=1", " from=cursor moved=1 took="},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := turnsServer(t, &turnsDriver{Driver: stub.Driver{DeadlineMs: 500}, page: c.page}, Config{})
			logs := captureLog(t)
			if resp, body := getTurns(t, srv, testToken, c.query); resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d: %s", resp.StatusCode, body)
			}
			line := logs.String()
			for _, w := range c.want {
				if !strings.Contains(line, w) {
					t.Errorf("audit line lacks %q:\n%s", w, line)
				}
			}
			for _, w := range c.wantNot {
				if strings.Contains(line, w) {
					t.Errorf("audit line has %q:\n%s", w, line)
				}
			}
			// The cursor is the caller's to hold, and its content is the session's: the
			// line says only whether it moved.
			for _, secret := range []string{since, next, "words the line must not carry"} {
				if strings.Contains(line, secret) {
					t.Errorf("the audit line carries %q:\n%s", secret, line)
				}
			}
		})
	}
}

// The fields are appended after status=, so anything that read the line up to
// there still reads it, and a refusal's kind and reason still come last.
func TestTurns_TheNewAuditFieldsComeAfterStatusAndBeforeARefusalsReason(t *testing.T) {
	d := &turnsDriver{Driver: stub.Driver{DeadlineMs: 500}, err: &fleet.Error{Kind: fleet.ErrorConflict, Message: "turns: this session is parked", Machine: "owner"}}
	srv := turnsServer(t, d, Config{})
	logs := captureLog(t)
	if resp, _ := getTurns(t, srv, testToken, "?since=c"); resp.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409", resp.StatusCode)
	}
	line := logs.String()
	idx := func(sub string) int { return strings.Index(line, sub) }
	if !(idx(" status=409") >= 0 && idx(" status=409") < idx(" from=cursor") && idx(" from=cursor") < idx(" took=") && idx(" took=") < idx(" kind=conflict")) {
		t.Errorf("fields out of order: %s", line)
	}
	if strings.Contains(line, "moved=") {
		t.Errorf("a refused read has no moved=: it was never answered: %s", line)
	}
}

func TestTurns_NothingNewIsAnEmptyListNotNull(t *testing.T) {
	d := &turnsDriver{Driver: stub.Driver{DeadlineMs: 500}, page: fleet.TurnsPage{Next: "cur"}}
	_, body := getTurns(t, turnsServer(t, d, Config{}), testToken, "")
	if !strings.Contains(string(body), `"turns":[]`) {
		t.Errorf("body = %s", body)
	}
}

func TestTurns_RefusalsAndErrorKinds(t *testing.T) {
	cases := []struct {
		name  string
		query string
		err   error
		kind  fleet.ErrorKind
	}{
		{"limit not a number", "?limit=lots", nil, fleet.ErrorInvalid},
		{"limit zero", "?limit=0", nil, fleet.ErrorInvalid},
		{"limit over the cap is refused, not clamped", "?limit=101", nil, fleet.ErrorInvalid},
		{"startedAt unparseable is not silently dropped", "?startedAt=yesterday", nil, fleet.ErrorInvalid},
		{"any other driver failure", "", errors.New("x"), fleet.ErrorInvalid},
		{"stale", "", fleet.ErrAmbiguousTarget, fleet.ErrorConflict},
		{"no such session", "", fleet.ErrNoSuchSession, fleet.ErrorNotFound},
		{"no record yet", "", fleet.ErrNoTurnRecord, fleet.ErrorNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &turnsDriver{Driver: stub.Driver{DeadlineMs: 500}, err: c.err}
			resp, body := getTurns(t, turnsServer(t, d, Config{}), testToken, c.query)
			var env fleet.ErrorEnvelope
			if err := json.Unmarshal(body, &env); err != nil {
				t.Fatalf("%d %s", resp.StatusCode, body)
			}
			if env.Error.Kind != c.kind {
				t.Errorf("kind = %s (%d), want %s: %s", env.Error.Kind, resp.StatusCode, c.kind, env.Error.Message)
			}
			if c.err == fleet.ErrNoTurnRecord && !env.Error.Retryable {
				t.Error("a record that is not there yet should be retryable")
			}
			if c.query != "" && len(d.got) != 0 {
				t.Error("a malformed query reached the driver")
			}
		})
	}
}

func TestTurns_RuntimeThatCannotReadTurnsIsUnsupported(t *testing.T) {
	svc := New("owner")
	if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 500}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken}))
	t.Cleanup(srv.Close)
	resp, _ := getTurns(t, srv, testToken, "")
	if resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("status = %d, want 501", resp.StatusCode)
	}
}

// Content is gated on the grant that already governs speaking to a session; no
// new grant exists, and read alone is not enough.
func TestTurns_RequiresTheSendGrantUnderAPrincipalTable(t *testing.T) {
	d := &turnsDriver{Driver: stub.Driver{DeadlineMs: 500}, page: fleet.TurnsPage{Next: "c"}}
	srv := turnsServer(t, d, Config{Principals: []Principal{
		{Name: "watcher", Token: "tok-watch", Grants: []Grant{GrantRead}},
		{Name: "operator", Token: "tok-op", Grants: []Grant{GrantSend}},
		{Name: "nobody", Token: "tok-none"},
	}})
	logs := captureLog(t)

	for _, tok := range []string{"tok-watch", "tok-none"} {
		for _, q := range []string{"", "?rest=c"} {
			resp, _ := getTurns(t, srv, tok, q)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %q: status = %d, want 401", tok, q, resp.StatusCode)
			}
		}
	}
	if len(d.got) != 0 {
		t.Error("a refused caller reached the driver")
	}
	if !strings.Contains(logs.String(), "outcome=DENIED") {
		t.Errorf("a refusal left no audit line:\n%s", logs.String())
	}
	if resp, body := getTurns(t, srv, "tok-op", ""); resp.StatusCode != http.StatusOK {
		t.Errorf("operator: status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(logs.String(), `actor="operator"`) {
		t.Errorf("the audit line does not name the caller:\n%s", logs.String())
	}
	if resp, _ := getTurns(t, srv, "wrong", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unknown token: status = %d", resp.StatusCode)
	}
}

// muster#266: the pending entry rides on the same route, behind the same
// grant, and its audit line says THAT a pending entry left, never what it said.
func TestTurns_PendingTextIsServedAndAuditedWithoutItsContent(t *testing.T) {
	observed := time.Date(2026, 10, 5, 3, 0, 0, 0, time.UTC)
	d := &turnsDriver{Driver: stub.Driver{DeadlineMs: 500}, page: fleet.TurnsPage{Next: "cur", Pending: &fleet.PendingTurn{
		ObservedAt: observed, Text: "words above the question", Source: fleet.PendingSourceScreen, Nonce: "n-1"}}}
	logs := captureLog(t)
	resp, body := getTurns(t, turnsServer(t, d, Config{}), testToken, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	var page fleet.TurnsPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	if page.Pending == nil || page.Pending.Text != "words above the question" || page.Pending.Source != "screen" ||
		page.Pending.Nonce != "n-1" || !page.Pending.ObservedAt.Equal(observed) {
		t.Fatalf("pending = %+v", page.Pending)
	}
	if !strings.Contains(string(body), `"turns":[]`) {
		t.Errorf("a page with only a pending entry must still carry an empty turns list: %s", body)
	}
	if line := logs.String(); !strings.Contains(line, "pending=1") || strings.Contains(line, "words above the question") {
		t.Errorf("audit line:\n%s", line)
	}

	// No prompt open: no field at all, not a null.
	d.page = fleet.TurnsPage{Next: "cur"}
	_, body = getTurns(t, turnsServer(t, d, Config{}), testToken, "")
	if strings.Contains(string(body), "pending") {
		t.Errorf("body mentions pending with no prompt open: %s", body)
	}
}

// #268: a driver that recognises the addressed id as a live session's
// conversation id answers not_found with a reason a client can branch on and
// the session ids to use — the message never claims the session is gone.
func TestTurns_ConversationIdAddressNamesTheSessionIds(t *testing.T) {
	d := &turnsDriver{Driver: stub.Driver{DeadlineMs: 500}, err: fmt.Errorf("probe: %w",
		&fleet.ConversationIdError{ID: "7f3a1c22-0b9e-4d51-9f2a-8e6b1d4c5a70", SessionIds: []string{"alpha"}})}
	resp, body := getTurns(t, turnsServer(t, d, Config{}), testToken, "")
	var env fleet.ErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if env.Error.Kind != fleet.ErrorNotFound || resp.StatusCode != http.StatusNotFound {
		t.Errorf("kind = %s (%d), want not_found", env.Error.Kind, resp.StatusCode)
	}
	if env.Error.Reason != fleet.ReasonConversationId {
		t.Errorf("reason = %q, want %q", env.Error.Reason, fleet.ReasonConversationId)
	}
	if len(env.Error.SessionIds) != 1 || env.Error.SessionIds[0] != "alpha" {
		t.Errorf("sessionIds = %v, want [alpha]", env.Error.SessionIds)
	}
	if !strings.Contains(env.Error.Message, `"alpha"`) || !strings.Contains(env.Error.Message, "conversation id") {
		t.Errorf("message = %q, want it to name the session id", env.Error.Message)
	}
}

// A rest query is a continuation, not a page: it reaches the driver alone, is
// audited as from=rest, and its errors are refusals before the driver (#1019).
func TestTurns_RestIsForwardedAuditedAndValidated(t *testing.T) {
	at := time.Date(2026, 10, 4, 10, 0, 4, 0, time.UTC)
	d := &turnsDriver{Driver: stub.Driver{DeadlineMs: 500}, page: fleet.TurnsPage{Turns: []fleet.Turn{
		{At: at, Text: "second chunk", Truncated: false, Offset: 65536}}}}
	srv := turnsServer(t, d, Config{})
	logs := captureLog(t)
	resp, body := getTurns(t, srv, testToken, "?rest=cursor-value")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	var page fleet.TurnsPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Turns) != 1 || page.Turns[0].Offset != 65536 || page.Turns[0].Text != "second chunk" {
		t.Fatalf("page = %+v", page)
	}
	if !strings.Contains(string(body), `"next":""`) || strings.Contains(string(body), `"pending"`) {
		t.Fatalf("continuation wire = %s, want next:\"\" and no pending", body)
	}
	if len(d.got) != 1 || d.got[0].Rest != "cursor-value" || d.got[0].Since != "" || d.got[0].Limit != 0 {
		t.Errorf("driver saw %+v", d.got)
	}
	line := logs.String()
	for _, want := range []string{"from=rest", "verb=read-turns", "turns=1"} {
		if !strings.Contains(line, want) {
			t.Errorf("audit line lacks %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "cursor-value") || strings.Contains(line, "second chunk") {
		t.Errorf("audit line carries cursor or text:\n%s", line)
	}

	if strings.Contains(line, "moved=") {
		t.Errorf("a continuation has no moved=:\n%s", line)
	}

	for _, q := range []string{"?rest=", "?rest=c&since=x", "?rest=c&limit=2"} {
		d.got = nil
		resp, _ := getTurns(t, srv, testToken, q)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, resp.StatusCode)
		}
		if len(d.got) != 0 {
			t.Errorf("%s reached the driver", q)
		}
	}
}

// muster #1019: an old client's answer keeps its exact JSON — no rest, offset,
// pending or extra whitespace appears on an ordinary whole-turn page.
func TestTurns_OldClientAnswerIsUnchanged(t *testing.T) {
	at := time.Date(2026, 10, 4, 10, 0, 4, 0, time.UTC)
	d := &turnsDriver{Driver: stub.Driver{DeadlineMs: 500}, page: fleet.TurnsPage{
		Turns: []fleet.Turn{{At: at, Text: "hello"}}, Next: "cursor-2"}}
	srv := turnsServer(t, d, Config{})
	resp, body := getTurns(t, srv, testToken, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	want := "{\"turns\":[{\"at\":\"2026-10-04T10:00:04Z\",\"text\":\"hello\"}],\"next\":\"cursor-2\"}\n"
	if string(body) != want {
		t.Fatalf("wire = %s\nwant   %s", body, want)
	}

	// A cut turn differs from today's answer by `rest` and nothing else.
	d.mu.Lock()
	d.page = fleet.TurnsPage{Turns: []fleet.Turn{{At: at, Text: "hel", Truncated: true, Rest: "rest-cursor"}}, Next: "cursor-2"}
	d.mu.Unlock()
	resp, body = getTurns(t, srv, testToken, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	const rest = `,"rest":"rest-cursor"`
	if strings.Count(string(body), rest) != 1 {
		t.Fatalf("a cut turn carries no rest: %s", body)
	}
	want = "{\"turns\":[{\"at\":\"2026-10-04T10:00:04Z\",\"text\":\"hel\",\"truncated\":true}],\"next\":\"cursor-2\"}\n"
	if got := strings.Replace(string(body), rest, "", 1); got != want {
		t.Fatalf("without rest = %s\nwant   %s", got, want)
	}
}
