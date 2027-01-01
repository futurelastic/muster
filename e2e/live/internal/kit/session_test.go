package kit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFleet is a small stand-in for the service's session endpoints, enough to
// exercise Create/Close/Sweep without a real service.
type fakeFleet struct {
	mu       sync.Mutex
	nextID   int
	byKey    map[string]Session // Idempotency-Key → session already created
	sessions map[string]Session
	calls    []string
}

func newFakeFleet() *fakeFleet {
	return &fakeFleet{byKey: map[string]Session{}, sessions: map[string]Session{}}
}

func (f *fakeFleet) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		var items []Session
		for _, s := range f.sessions {
			items = append(items, s)
		}
		_ = json.NewEncoder(w).Encode(SessionList{Items: items})
	})
	mux.HandleFunc("/v1/machines/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		rest := strings.TrimPrefix(r.URL.Path, "/v1/machines/")
		machine, tail, _ := strings.Cut(rest, "/")
		switch {
		case r.Method == http.MethodPost && tail == "sessions":
			key := r.Header.Get("Idempotency-Key")
			if s, ok := f.byKey[key]; ok {
				_ = json.NewEncoder(w).Encode(s)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.nextID++
			id := fmt.Sprintf("sess-%d", f.nextID)
			labels, _ := body["labels"].(map[string]string)
			if labels == nil {
				raw, _ := body["labels"].(map[string]any)
				labels = map[string]string{}
				for k, v := range raw {
					labels[k] = fmt.Sprint(v)
				}
			}
			s := Session{
				Machine: MachineID(machine), ID: id,
				Runtime: RuntimeID(fmt.Sprint(body["runtime"])),
				Labels:  labels,
				State:   State{Status: "starting"},
			}
			f.sessions[id] = s
			f.byKey[key] = s
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(s)
		case r.Method == http.MethodGet && tail != "sessions":
			s, ok := f.sessions[tail]
			if !ok {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(s)
		case r.Method == http.MethodDelete && tail != "sessions":
			if _, ok := f.sessions[tail]; !ok {
				w.WriteHeader(404)
				return
			}
			delete(f.sessions, tail)
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	})
	return mux
}

func newTestSessions(t *testing.T) (*Sessions, *fakeFleet, func()) {
	t.Helper()
	f := newFakeFleet()
	srv := httptest.NewServer(f.handler())
	s := NewSessions(NewClient(srv.URL, "tok", 5*time.Second), "20261222T051234Z-abcdef")
	return s, f, srv.Close
}

func localCell() Cell {
	return NewCell("machine-a", "machine-a", "claude-code", ModeNone)
}

func TestCreateSendsIdempotencyKeyAndLabels(t *testing.T) {
	s, _, done := newTestSessions(t)
	defer done()
	sess, err := s.Create(context.Background(), CreateOpts{
		Cell:   localCell(),
		Case:   "L1",
		Cwd:    "/tmp/scratch",
		Prompt: "hello",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess.ID == "" || sess.Machine != "machine-a" {
		t.Fatalf("session = %+v", sess)
	}
	if sess.Labels["e2e-run"] != s.RunID || sess.Labels["e2e-case"] != "L1" {
		t.Fatalf("labels = %v", sess.Labels)
	}
	if got := s.Created(); len(got) != 1 || got[0] != sess.ID {
		t.Fatalf("created = %v", got)
	}
}

func TestCreateReplayWithSameKeyIsOneSession(t *testing.T) {
	s, f, done := newTestSessions(t)
	defer done()
	key := "fixed-key"
	opts := CreateOpts{Cell: localCell(), Case: "L1", IdempotencyKey: key}
	first, err := s.Create(context.Background(), opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	second, err := s.Create(context.Background(), opts)
	if err != nil {
		t.Fatalf("replay Create: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("replay made a new session: %s vs %s", first.ID, second.ID)
	}
	if len(f.sessions) != 1 {
		t.Fatalf("server holds %d sessions, want 1", len(f.sessions))
	}
}

func TestCreateSendsPosture(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Session{ID: "sess-1", Machine: "machine-a", Runtime: "claude-code"})
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	if _, err := s.Create(context.Background(), CreateOpts{
		Cell:    localCell(),
		Posture: map[string]any{"attendance": "unattended"},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	posture, ok := body["posture"].(map[string]any)
	if !ok || posture["attendance"] != "unattended" {
		t.Fatalf("create body posture = %v", body["posture"])
	}
}

func TestCreateSendsSandboxAndMcpConfig(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Session{ID: "sess-1", Machine: "machine-a", Runtime: "claude-code"})
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	if _, err := s.Create(context.Background(), CreateOpts{
		Cell:      localCell(),
		Sandbox:   map[string]any{"network": "closed"},
		McpConfig: []string{"/w/probe-mcp.json"},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	sandbox, ok := body["sandbox"].(map[string]any)
	if !ok || sandbox["network"] != "closed" {
		t.Fatalf("create body sandbox = %v", body["sandbox"])
	}
	mcp, ok := body["mcpConfig"].([]any)
	if !ok || len(mcp) != 1 || mcp[0] != "/w/probe-mcp.json" {
		t.Fatalf("create body mcpConfig = %v", body["mcpConfig"])
	}
}

func TestCreateKeepsStatusOnRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"grant missing: create"}`)
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	_, err := s.Create(context.Background(), CreateOpts{Cell: localCell()})
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusForbidden {
		t.Fatalf("a refused create should be a *StatusError 403, got %v", err)
	}
}

func TestCreateRefusesAThirdSessionOnOneMachine(t *testing.T) {
	s, _, done := newTestSessions(t)
	defer done()
	for i := 0; i < 2; i++ {
		if _, err := s.Create(context.Background(), CreateOpts{Cell: localCell(), Attempt: i}); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, err := s.Create(context.Background(), CreateOpts{Cell: localCell(), Attempt: 2}); err == nil {
		t.Fatalf("third session on one machine was allowed")
	}
	// A session on another machine is still fine.
	if _, err := s.Create(context.Background(), CreateOpts{Cell: NewCell("machine-b", "machine-b", "claude-code", ModeNone)}); err != nil {
		t.Fatalf("other machine refused: %v", err)
	}
}

func TestCloseForgetsAndTreats404AsSuccess(t *testing.T) {
	s, _, done := newTestSessions(t)
	defer done()
	sess, err := s.Create(context.Background(), CreateOpts{Cell: localCell()})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.Close(context.Background(), "machine-a", sess.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := s.Created(); len(got) != 0 {
		t.Fatalf("close did not forget: %v", got)
	}
	if err := s.Close(context.Background(), "machine-a", sess.ID); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// refusalBody is the service's envelope for a refused grant: kind
// `unauthorized`, the only status a missing grant carries (there is no 403).
const refusalBody = `{"error":{"kind":"unauthorized","message":"grant missing: read"}}`

// refusalServer answers every request with a refused grant.
func refusalServer(t *testing.T) (*Sessions, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, refusalBody)
	}))
	return NewSessions(NewClient(srv.URL, "", time.Second), "run"), srv.Close
}

func TestGetRefusalSkipsOnlyWhenRelayed(t *testing.T) {
	s, done := refusalServer(t)
	defer done()
	s.Entry = "machine-a"

	// A peer's refusal skips with the service's message.
	if _, err := s.Get(context.Background(), "machine-b", "s1"); err == nil {
		t.Fatalf("relayed get refusal did not error")
	} else if _, ok := Skipped(err); !ok {
		t.Fatalf("relayed get refusal should skip: %v", err)
	}
	// The entry's own refusal is a real failure.
	if _, err := s.Get(context.Background(), "machine-a", "s1"); err == nil {
		t.Fatalf("entry get refusal did not error")
	} else if _, ok := Skipped(err); ok {
		t.Fatalf("entry get refusal must not skip: %v", err)
	}
}

func TestSendRefusalSkipsOnlyWhenRelayed(t *testing.T) {
	s, done := refusalServer(t)
	defer done()
	s.Entry = "machine-a"
	if _, err := s.Send(context.Background(), "machine-b", "s1", "hi"); err == nil {
		t.Fatalf("relayed send refusal did not error")
	} else if _, ok := Skipped(err); !ok {
		t.Fatalf("relayed send refusal should skip: %v", err)
	}
	if _, err := s.Send(context.Background(), "machine-a", "s1", "hi"); err == nil {
		t.Fatalf("entry send refusal did not error")
	} else if _, ok := Skipped(err); ok {
		t.Fatalf("entry send refusal must not skip: %v", err)
	}
}

func TestCloseRefusalSkipsOnlyWhenRelayed(t *testing.T) {
	s, done := refusalServer(t)
	defer done()
	s.Entry = "machine-a"
	if err := s.Close(context.Background(), "machine-b", "s1"); err == nil {
		t.Fatalf("relayed close refusal did not error")
	} else if _, ok := Skipped(err); !ok {
		t.Fatalf("relayed close refusal should skip: %v", err)
	}
	if err := s.Close(context.Background(), "machine-a", "s1"); err == nil {
		t.Fatalf("entry close refusal did not error")
	} else if _, ok := Skipped(err); ok {
		t.Fatalf("entry close refusal must not skip: %v", err)
	}
}

func TestWaitStateStopsOnARelayedRefusal(t *testing.T) {
	// A missing grant never resolves, so the wait must return the skip at once
	// rather than poll to the timeout. The timeout is far longer than the test
	// would take if the skip were honoured; the elapsed check is what proves it.
	s, done := refusalServer(t)
	defer done()
	s.Entry = "machine-a"

	start := time.Now()
	_, err := s.WaitState(context.Background(), "machine-b", "s1", func(State) bool { return false }, 30*time.Second)
	if _, ok := Skipped(err); !ok {
		t.Fatalf("relayed refusal in WaitState should skip: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("WaitState polled a refusal for %s; it should return at once", elapsed)
	}
}

func TestSweepClosesThisRunAndOldOthers(t *testing.T) {
	s, f, done := newTestSessions(t)
	defer done()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	f.mu.Lock()
	f.sessions["mine"] = Session{ID: "mine", Machine: "machine-a", Labels: map[string]string{"e2e-run": s.RunID}, StartedAt: now.Add(-time.Minute).Format(time.RFC3339Nano)}
	f.sessions["old"] = Session{ID: "old", Machine: "machine-b", Labels: map[string]string{"e2e-run": "20260101T000000Z-aaaaaa"}}
	f.sessions["young"] = Session{ID: "young", Machine: "machine-b", Labels: map[string]string{"e2e-run": "20261222T110000Z-bbbbbb"}}
	f.sessions["notours"] = Session{ID: "notours", Machine: "machine-b", Labels: map[string]string{}}
	f.mu.Unlock()

	res, err := s.Sweep(context.Background(), s.RunID, 90*time.Minute, now)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if res.Closed != 2 {
		t.Errorf("closed = %d, want 2 (this run's and the old one)", res.Closed)
	}
	if res.Left != 1 {
		t.Errorf("left = %d, want 1 (the young other run)", res.Left)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sessions["young"]; !ok {
		t.Errorf("sweep closed a young session of another run")
	}
	if _, ok := f.sessions["notours"]; !ok {
		t.Errorf("sweep touched a session that is not ours")
	}
}

func TestTurnsBuildsSinceQuery(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(Turns{Turns: []Turn{{At: "T", Text: "hi"}}})
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	turns, err := s.Turns(context.Background(), "machine-a", "s1", "cur sor")
	if err != nil {
		t.Fatalf("Turns: %v", err)
	}
	if !strings.Contains(gotQuery, "since=cur") {
		t.Errorf("since not escaped in %q", gotQuery)
	}
	if len(turns.Turns) != 1 || turns.Turns[0].Text != "hi" {
		t.Errorf("turns = %+v", turns)
	}
}

func TestEnvironmentDecodesNamesOnly(t *testing.T) {
	body := `{"known":true,"shell":"/bin/zsh","login":true,"interactive":true,` +
		`"names":["PATH","MUSTER_SESSION_TOKEN_FILE"],"path":["/usr/bin"],` +
		`"serviceNames":["PATH"],"servicePath":["/bin"],"capturedAt":"2026-12-22T05:00:00Z"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	env, err := s.GetEnvironment(context.Background(), "machine-a", "s1")
	if err != nil {
		t.Fatalf("GetEnvironment: %v", err)
	}
	if !env.Known || env.Shell != "/bin/zsh" || !env.Login || !env.Interactive {
		t.Fatalf("environment = %+v", env)
	}
	if !env.HasName("MUSTER_SESSION_TOKEN_FILE") {
		t.Errorf("names = %v, want the credential variable named", env.Names)
	}
	if env.HasName("ABSENT") {
		t.Errorf("HasName matched an absent variable")
	}
	if len(env.Path) != 1 || env.Path[0] != "/usr/bin" {
		t.Errorf("path = %v", env.Path)
	}
}

func TestGetEnvironmentUnknownIsANormalAnswer(t *testing.T) {
	// `known: false` is an ordinary 200, not an error: the session had no
	// environment and we-never-found-out are opposite answers.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"known":false,"reason":"no record of the launch"}`)
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	env, err := s.GetEnvironment(context.Background(), "machine-a", "s1")
	if err != nil {
		t.Fatalf("GetEnvironment(known:false): %v", err)
	}
	if env.Known {
		t.Fatalf("known:false decoded as known")
	}
	if env.Reason == "" {
		t.Errorf("reason was dropped")
	}
}

func TestGetEnvironmentSkipsUnsupported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = io.WriteString(w, `{"error":{"kind":"unsupported","message":"no environment here"}}`)
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	_, err := s.GetEnvironment(context.Background(), "machine-a", "s1")
	if _, ok := Skipped(err); !ok {
		t.Fatalf("a 501 environment read should skip: %v", err)
	}
}

func TestSendDecodesReceipt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"text"`) {
			t.Errorf("send body = %s", body)
		}
		_ = json.NewEncoder(w).Encode(Receipt{Outcome: "delivered", Delivery: Delivery{Route: "auto"}})
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	rec, err := s.Send(context.Background(), "machine-a", "s1", "hello")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if rec.Outcome != "delivered" || rec.Delivery.Route != "auto" {
		t.Fatalf("receipt = %+v", rec)
	}
}

func TestTurnsForAndReplyContains(t *testing.T) {
	turns := &Turns{Turns: []Turn{
		{At: "2026-12-22T05:00:00Z", Text: "old"},
		{At: "2026-12-22T06:00:00Z", Text: "new one"},
	}}
	after := time.Date(2026, 12, 22, 5, 30, 0, 0, time.UTC)
	got := TurnsFor(turns, after)
	if len(got) != 1 || got[0] != "new one" {
		t.Fatalf("TurnsFor = %v", got)
	}
	if !ReplyContains(turns, "new") || ReplyContains(turns, "absent") {
		t.Fatalf("ReplyContains wrong")
	}
}

func TestRunStampTime(t *testing.T) {
	got := runStampTime("20261222T051234Z-abcdef")
	if !got.Equal(time.Date(2026, 12, 22, 5, 12, 34, 0, time.UTC)) {
		t.Fatalf("runStampTime = %v", got)
	}
	if !runStampTime("nonsense").IsZero() {
		t.Fatalf("bad stamp not zero")
	}
}

func TestRecordHoldsNeedsBothRoles(t *testing.T) {
	const tok = "abc123"
	userOnly := []byte(`{"messages":[{"role":"user","text":"say abc123"}]}`)
	if RecordHolds(userOnly, tok) {
		t.Errorf("a token only in the user entry was accepted")
	}
	both := []byte(`{"messages":[{"role":"user","text":"say abc123"},{"role":"assistant","text":"abc123"}]}`)
	if !RecordHolds(both, tok) {
		t.Errorf("a token in both entries was rejected")
	}
	if RecordHolds(both, "absent") {
		t.Errorf("an absent token was accepted")
	}
	if RecordHolds([]byte(`not json`), tok) {
		t.Errorf("a non-record body was accepted")
	}
}

// awaitFleet serves turns and record for an AwaitReply test. Each field decides
// the answer for one request; a nil answer is a 404.
type awaitFleet struct {
	turnsStatus  int
	turns        Turns
	recordStatus int
	recordBody   string
}

func (a awaitFleet) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/turns"):
			if a.turnsStatus != 0 {
				w.WriteHeader(a.turnsStatus)
				if a.turnsStatus == 200 {
					_ = json.NewEncoder(w).Encode(a.turns)
				}
				return
			}
			w.WriteHeader(404)
		case strings.HasSuffix(r.URL.Path, "/record"):
			w.WriteHeader(a.recordStatus)
			if a.recordBody != "" {
				_, _ = io.WriteString(w, a.recordBody)
			}
		default:
			w.WriteHeader(404)
		}
	})
	return mux
}

func awaitSessions(t *testing.T, a awaitFleet) (*Sessions, func()) {
	t.Helper()
	srv := httptest.NewServer(a.handler())
	return NewSessions(NewClient(srv.URL, "", time.Second), "run"), srv.Close
}

func TestAwaitReplyIgnoresAnOldNonce(t *testing.T) {
	// The token is already in a turn that predates the prompt: matching it
	// would make the wait pass before the input it is waiting on was answered.
	sentAt := time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC)
	s, done := awaitSessions(t, awaitFleet{
		turnsStatus: 200,
		turns:       Turns{Turns: []Turn{{At: "2026-12-22T05:00:00Z", Text: "old nonce"}}},
	})
	defer done()
	err := s.AwaitReply(context.Background(), AwaitOpts{
		Machine: "machine-a", ID: "s1", SentAt: sentAt, Want: "old nonce",
		Timeout: 150 * time.Millisecond, Poll: 20 * time.Millisecond,
	})
	if err == nil {
		t.Fatalf("an old turn satisfied the wait")
	}
	if _, ok := Skipped(err); ok {
		t.Fatalf("a timeout must not skip: %v", err)
	}
}

func TestAwaitReplyRetries404ThenSeesTheReply(t *testing.T) {
	var calls int
	sentAt := time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(Turns{Turns: []Turn{
			{At: "2026-12-22T06:00:01Z", Text: "echo good-nonce"},
		}})
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	err := s.AwaitReply(context.Background(), AwaitOpts{
		Machine: "machine-a", ID: "s1", SentAt: sentAt, Want: "good-nonce",
		Timeout: 2 * time.Second, Poll: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("AwaitReply: %v", err)
	}
	if calls < 3 {
		t.Fatalf("the wait stopped before the reply appeared (%d calls)", calls)
	}
}

func TestAwaitReplyResetsAStaleCursor(t *testing.T) {
	// With a cursor the runtime answers 409 until it is dropped; the reply then
	// arrives. Dropping it must not lose the reply.
	var calls int
	sentAt := time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(409)
			return
		}
		if r.URL.Query().Get("since") != "" {
			t.Errorf("cursor was not dropped: %q", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(Turns{Turns: []Turn{
			{At: "2026-12-22T06:00:01Z", Text: "reply good-nonce"},
		}})
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	err := s.AwaitReply(context.Background(), AwaitOpts{
		Machine: "machine-a", ID: "s1", Since: "stale", SentAt: sentAt, Want: "good-nonce",
		Timeout: 2 * time.Second, Poll: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("AwaitReply: %v", err)
	}
}

func TestAwaitReplyFallsBackToTheRecord(t *testing.T) {
	s, done := awaitSessions(t, awaitFleet{
		turnsStatus:  501,
		recordStatus: 200,
		recordBody:   `{"messages":[{"role":"user","text":"say n1"},{"role":"assistant","text":"n1"}]}`,
	})
	defer done()
	err := s.AwaitReply(context.Background(), AwaitOpts{
		Machine: "machine-a", ID: "s1", Want: "n1",
		Timeout: 2 * time.Second, Poll: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("AwaitReply(record fallback): %v", err)
	}
}

func TestAwaitReplyRecordNeedsAnAssistantEntry(t *testing.T) {
	// The record holds only the input; without an assistant entry it is not a
	// reply, so the wait must time out rather than pass on the prompt.
	s, done := awaitSessions(t, awaitFleet{
		turnsStatus:  501,
		recordStatus: 200,
		recordBody:   `{"messages":[{"role":"user","text":"say n1"}]}`,
	})
	defer done()
	err := s.AwaitReply(context.Background(), AwaitOpts{
		Machine: "machine-a", ID: "s1", Want: "n1",
		Timeout: 150 * time.Millisecond, Poll: 20 * time.Millisecond,
	})
	if err == nil {
		t.Fatalf("a record with no assistant entry satisfied the wait")
	}
}

func TestAwaitReplyRelayedRefusalSkips(t *testing.T) {
	body := `{"error":{"kind":"unauthorized","message":"grant missing: read"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")

	// Relayed: a refused grant skips with the service's message.
	err := s.AwaitReply(context.Background(), AwaitOpts{
		Machine: "machine-a", ID: "s1", Want: "x", Relayed: true,
		Timeout: 500 * time.Millisecond, Poll: 10 * time.Millisecond,
	})
	if _, ok := Skipped(err); !ok {
		t.Fatalf("relayed refusal should skip: %v", err)
	}
	// On the entry the same answer fails the case.
	err = s.AwaitReply(context.Background(), AwaitOpts{
		Machine: "machine-a", ID: "s1", Want: "x", Relayed: false,
		Timeout: 500 * time.Millisecond, Poll: 10 * time.Millisecond,
	})
	if err == nil {
		t.Fatalf("entry refusal was not an error")
	}
	if _, ok := Skipped(err); ok {
		t.Fatalf("entry refusal must not skip: %v", err)
	}
}

func TestAwaitReplyNoSession(t *testing.T) {
	s := NewSessions(NewClient("http://127.0.0.1:1", "", time.Second), "run")
	if err := s.AwaitReply(context.Background(), AwaitOpts{Want: "x"}); err == nil {
		t.Fatalf("AwaitReply with no id did not error")
	}
}

func TestReviveSendsEnvAndReadsTheReason(t *testing.T) {
	var got map[string]any
	answers := []struct {
		status int
		body   string
	}{
		{200, `{"id":"s1","state":{"status":"idle"},"conversation":{"known":true}}`},
		{400, `{"error":{"kind":"invalid","message":"env must name exactly the variables"}}`},
		{409, `{"error":{"kind":"conflict","reason":"not-revivable","message":"the session is running"}}`},
	}
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/machines/alpha/sessions/s1/revive" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(answers[n].status)
		_, _ = io.WriteString(w, answers[n].body)
		n++
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "t", 0), "run")
	ctx := context.Background()

	sess, err := s.Revive(ctx, "alpha", "s1", map[string]string{"A": "1"})
	if err != nil || sess.State.Status != "idle" || !sess.Conversation.Known {
		t.Fatalf("revive: %+v, %v", sess, err)
	}
	if fmt.Sprint(got) != "map[env:map[A:1]]" {
		t.Errorf("body = %v", got)
	}
	for _, want := range []struct {
		status int
		reason string
	}{{400, ""}, {409, "not-revivable"}} {
		_, err := s.Revive(ctx, "alpha", "s1", map[string]string{"B": "1"})
		var se *StatusError
		if !errors.As(err, &se) || se.Status != want.status || ErrorReasonCode(se.Body) != want.reason {
			t.Errorf("err = %v, want %d %q", err, want.status, want.reason)
		}
	}
}

func TestMutationsRetryWhileReconciling(t *testing.T) {
	const reconciling = `{"error":{"kind":"unreachable","reason":"reconciling","message":"still reconciling"}}`
	calls := map[string]int{}
	keys := map[string]bool{}
	refuse := 2
	body := reconciling
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls[r.Method]++
		if k := r.Header.Get("Idempotency-Key"); k != "" {
			keys[k] = true
		}
		if calls[r.Method] <= refuse {
			w.WriteHeader(504)
			_, _ = io.WriteString(w, body)
			return
		}
		if r.Method == "POST" {
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"id":"s1"}`)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "t", 0), "run")
	s.ReconcilePoll = time.Millisecond
	ctx := context.Background()

	if _, err := s.Create(ctx, CreateOpts{Cell: NewCell("a", "a", "opencode", ModeNone), Case: "x"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if calls["POST"] != 3 || len(keys) != 1 {
		t.Errorf("POST calls %d with %d idempotency keys, want 3 with 1", calls["POST"], len(keys))
	}
	if err := s.Close(ctx, "a", "s1"); err != nil || calls["DELETE"] != 3 {
		t.Errorf("close: %v after %d calls", err, calls["DELETE"])
	}

	// Any other 504 is returned at once.
	calls, body = map[string]int{}, `{"error":{"kind":"unreachable","message":"the peer did not answer"}}`
	if err := s.Close(ctx, "a", "s2"); err == nil || calls["DELETE"] != 1 {
		t.Errorf("another 504: %v after %d calls", err, calls["DELETE"])
	}
}
