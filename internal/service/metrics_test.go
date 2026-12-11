package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/telemetry"
)

// muster #555: every route is timed, per caller, and GET /v1/metrics reads it back.

func metricsRig(t *testing.T, ps ...Principal) (*Service, *httptest.Server, *timedMux) {
	t.Helper()
	svc := New("testbox")
	svc.metrics = telemetry.New() // not the process-wide default: tests must not see each other
	if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 1000}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Principals: ps, Profiling: true}
	if len(ps) == 0 {
		cfg.Token = "tok"
	}
	m := buildMux(svc, cfg)
	srv := httptest.NewServer(m.ServeMux)
	t.Cleanup(srv.Close)
	return svc, srv, m
}

func metricsCall(t *testing.T, srv *httptest.Server, method, path, token string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func rowsOf(svc *Service) map[string]telemetry.Row {
	out := map[string]telemetry.Row{}
	for _, r := range svc.metrics.Snapshot().Rows {
		out[r.Kind+"|"+r.Name+"|"+r.Principal] = r
	}
	return out
}

// Every pattern NewMux registers is timed, whatever its handler does. A request with no
// credential is refused by the route's own authentication, and that is still a timed
// request: the timer sits outside it.
func TestEveryRegisteredRouteIsTimed(t *testing.T) {
	svc, srv, m := metricsRig(t)
	if len(m.registered) < 40 {
		t.Fatalf("only %d routes registered; the table was not read", len(m.registered))
	}
	for _, pattern := range m.registered {
		method, path, _ := strings.Cut(pattern, " ")
		path = strings.ReplaceAll(path, "{$}", "")
		for _, w := range []string{"machine", "id", "runtime", "provider", "ref", "name"} {
			path = strings.ReplaceAll(path, "{"+w+"}", "x")
		}
		if method == "GET" && (strings.HasSuffix(pattern, "/events") || strings.HasSuffix(pattern, "/watch")) {
			continue // would stream; covered below with a handler that returns
		}
		metricsCall(t, srv, method, path, "")
	}
	rows := rowsOf(svc)
	for _, pattern := range m.registered {
		if streamRoutes[pattern] {
			continue
		}
		if _, ok := rows["route|"+pattern+"|-"]; !ok {
			t.Errorf("route %q was requested and has no timing row", pattern)
		}
	}
}

func TestStreamRoutesAreFiledAsStreams(t *testing.T) {
	svc := New("testbox")
	svc.metrics = telemetry.New()
	h := svc.timed("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush() // a stream handler flushes through the timer
	})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest("GET", "/v1/events", nil))
	if _, ok := rowsOf(svc)["stream|GET /v1/events|-"]; !ok {
		t.Fatalf("rows = %+v", rowsOf(svc))
	}
	if !rec.Flushed {
		t.Error("the flush did not reach the response")
	}
}

func TestAPanickingHandlerIsAFailureAndStillMeasured(t *testing.T) {
	svc := New("testbox")
	svc.metrics = telemetry.New()
	h := svc.timed("GET /boom", func(http.ResponseWriter, *http.Request) { panic("x") })
	func() {
		defer func() { _ = recover() }()
		h(httptest.NewRecorder(), httptest.NewRequest("GET", "/boom", nil))
	}()
	row, ok := rowsOf(svc)["route|GET /boom|-"]
	if !ok || row.Day.Count != 1 || row.Day.Errors != 1 {
		t.Fatalf("row = %+v ok=%v", row, ok)
	}
}

func TestA5xxCountsAsAFailureAnd4xxDoesNot(t *testing.T) {
	svc := New("testbox")
	svc.metrics = telemetry.New()
	for _, code := range []int{200, 404, 500, 503} {
		code := code
		svc.timed("GET /c", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })(
			httptest.NewRecorder(), httptest.NewRequest("GET", "/c", nil))
	}
	row := rowsOf(svc)["route|GET /c|-"]
	if row.Day.Count != 4 || row.Day.Errors != 2 {
		t.Fatalf("count=%d errors=%d, want 4 and 2", row.Day.Count, row.Day.Errors)
	}
}

func TestMetricsAreBrokenDownByPrincipal(t *testing.T) {
	alice := Principal{Name: "alice", Token: "tok-a", Grants: []Grant{GrantRead}}
	bob := Principal{Name: "bob", Token: "tok-b", Grants: []Grant{GrantRead}}
	svc, srv, _ := metricsRig(t, alice, bob)
	for i := 0; i < 3; i++ {
		metricsCall(t, srv, "GET", "/v1/health", "tok-a")
	}
	metricsCall(t, srv, "GET", "/v1/health", "tok-b")
	metricsCall(t, srv, "GET", "/v1/health", "wrong") // refused: nobody to name
	rows := rowsOf(svc)
	if rows["route|GET /v1/health|alice"].Day.Count != 3 || rows["route|GET /v1/health|bob"].Day.Count != 1 ||
		rows["route|GET /v1/health|-"].Day.Count != 1 {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestMetricsRoute(t *testing.T) {
	reader := Principal{Name: "reader", Token: "tok-r", Grants: []Grant{GrantRead}}
	nobody := Principal{Name: "nobody", Token: "tok-n"}
	svc, srv, _ := metricsRig(t, reader, nobody)
	svc.metrics.Observe(telemetry.KindLoop, "tmux.enumerate", "", 40*time.Millisecond, false)
	metricsCall(t, srv, "GET", "/v1/health", "tok-r")

	code, body, _ := metricsCall(t, srv, "GET", "/v1/metrics", "tok-r")
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	var got struct {
		Machine string `json:"machine"`
		Rows    []struct {
			Kind, Name, Principal string
			Hour                  struct{ Count int64 } `json:"1h"`
			Day                   struct {
				Count int64
				P95Ms float64
			} `json:"24h"`
		} `json:"rows"`
		Process struct{ Goroutines int } `json:"process"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Machine != "testbox" || got.Process.Goroutines == 0 {
		t.Errorf("machine/process = %q/%d", got.Machine, got.Process.Goroutines)
	}
	seen := map[string]bool{}
	for _, r := range got.Rows {
		seen[r.Kind+"|"+r.Name+"|"+r.Principal] = true
	}
	for _, want := range []string{"loop|tmux.enumerate|-", "route|GET /v1/health|reader"} {
		if !seen[want] {
			t.Errorf("row %q missing from %s", want, body)
		}
	}

	code, body, hdr := metricsCall(t, srv, "GET", "/v1/metrics?format=prometheus", "tok-r")
	if code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "text/plain") ||
		!strings.Contains(string(body), `muster_work_count{kind="loop",name="tmux.enumerate"`) ||
		!strings.Contains(string(body), "muster_process_goroutines") {
		t.Errorf("prometheus: %d %q\n%s", code, hdr.Get("Content-Type"), body)
	}
	if code, _, _ := metricsCall(t, srv, "GET", "/v1/metrics?format=xml", "tok-r"); code != 400 {
		t.Errorf("unknown format answered %d, want 400", code)
	}
	if code, _, _ := metricsCall(t, srv, "GET", "/v1/metrics", "tok-n"); code != 401 {
		t.Errorf("a principal without read answered %d, want 401", code)
	}
}
