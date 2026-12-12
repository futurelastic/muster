package service

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/telemetry"
)

// Timing every route, and reading it back (muster #555).
//
// # Why it is a mux, not a wrapper on each route
//
// The audit line's `took=` was added route by route, and a route nobody
// remembered stayed unmeasured: the list and status reads, the stream routes and
// every read that writes no audit line at all. A measurement that depends on the
// author of each handler remembering it is the bug this replaces, so the clock is
// started where a route is REGISTERED. NewMux builds its routes on a timedMux, whose
// HandleFunc wraps whatever it is given, so a route added next year is timed by
// being added (TestEveryRegisteredRouteIsTimed holds that).
//
// # What is recorded
//
// One observation per request, filed under the route's PATTERN (never the URL, so
// the key set is the size of the route table and not of the session list) and the
// caller's principal. Its duration is the whole handler: authentication, the grant
// check and the work. A 5xx is counted as a failure. The two routes whose
// response stays open for as long as the caller listens are kind "stream", read as
// a lifetime rather than a latency.

// streamRoutes are the patterns whose duration is how long a caller listened.
var streamRoutes = map[string]bool{
	"GET /v1/events":         true,
	"GET /v1/sessions/watch": true,
}

// principalSlot carries the name of the principal a request authenticated as out
// of the middleware that resolves it and back to the timer that wraps it. The
// timer sits OUTSIDE authentication (so a refused request is timed too) and the
// request it hands inward is replaced by every layer that adds to its context, so a
// value stored in the context would never be seen from outside: a slot is.
type principalSlot struct{ name string }

type principalSlotKey struct{}

// notePrincipal is called where a principal is attached to a request, and tells
// the timer who the request is from. A request with no timer above it is left
// alone.
func notePrincipal(ctx context.Context, name string) {
	if s, ok := ctx.Value(principalSlotKey{}).(*principalSlot); ok {
		s.name = name
	}
}

// timedWriter records the status a response was given, and passes everything
// else through, flushing included: a stream route depends on it.
type timedWriter struct {
	http.ResponseWriter
	status int
}

func (w *timedWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *timedWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *timedWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *timedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// timed wraps h so every call to it is measured under pattern.
func (s *Service) timed(pattern string, h http.HandlerFunc) http.HandlerFunc {
	kind := telemetry.KindRoute
	if streamRoutes[pattern] {
		kind = telemetry.KindStream
	}
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		slot := &principalSlot{}
		r = r.WithContext(context.WithValue(r.Context(), principalSlotKey{}, slot))
		tw := &timedWriter{ResponseWriter: w}
		panicked := true
		defer func() {
			// A handler that panics never wrote a status; the server recovers
			// it, and the measurement is still made, as a failure.
			s.metrics.Observe(kind, pattern, slot.name, time.Since(start), tw.status >= 500 || panicked)
		}()
		h(tw, r)
		panicked = false
	}
}

// timedMux is an http.ServeMux whose every registration is timed.
type timedMux struct {
	*http.ServeMux
	svc *Service
	// registered is every pattern, in registration order, for the test that
	// holds the invariant.
	registered []string
}

func (m *timedMux) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	m.registered = append(m.registered, pattern)
	m.ServeMux.HandleFunc(pattern, m.svc.timed(pattern, h))
}

// Metrics is the registry the service reports from. The loops outside this
// package record into the same process-wide default.
func (s *Service) Metrics() *telemetry.Registry { return s.metrics }

// metricsBody is GET /v1/metrics as JSON.
type metricsBody struct {
	telemetry.Snapshot
	Machine fleet.MachineId `json:"machine"`
	Process processStats    `json:"process"`
	// Engines is what the runtimes' own processes hold right now. Absent when no
	// session has a process of its own to measure (a parked session, a driver that
	// serves every session from one process).
	Engines *engineStats `json:"engines,omitempty"`
}

type processStats struct {
	Goroutines int       `json:"goroutines"`
	HeapBytes  uint64    `json:"heapBytes"`
	SysBytes   uint64    `json:"sysBytes"`
	GCPauseMs  float64   `json:"gcPauseTotalMs"`
	StartedAt  time.Time `json:"startedAt"`
}

type engineStats struct {
	// Processes is how many local sessions report a process group of their own.
	Processes int `json:"processes"`
	// RSSBytes is the resident memory of all of them together, as each session's
	// own driver last measured it (#535).
	RSSBytes int64 `json:"rssBytes"`
}

func (s *Service) processStats() processStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return processStats{
		Goroutines: runtime.NumGoroutine(),
		HeapBytes:  m.HeapAlloc,
		SysBytes:   m.Sys,
		GCPauseMs:  float64(m.PauseTotalNs) / 1e6,
		StartedAt:  s.startedAt.UTC(),
	}
}

// engineStats counts the runtimes' processes through the same local read the
// list route answers from its snapshot, so a scrape does not make the drivers
// enumerate their sessions again when nothing has changed.
func (s *Service) engineStats(ctx context.Context, req fleet.Request) *engineStats {
	body, err := s.localListBody(ctx, req)
	if err != nil {
		return nil
	}
	var parsed struct {
		Items []struct {
			Memory *fleet.ResidentMemory `json:"memory"`
		} `json:"items"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return nil
	}
	var out engineStats
	for _, it := range parsed.Items {
		if it.Memory != nil {
			out.Processes++
			out.RSSBytes += it.Memory.Bytes
		}
	}
	if out.Processes == 0 {
		return nil
	}
	return &out
}

func (s *Service) localListBody(ctx context.Context, req fleet.Request) ([]byte, error) {
	served, err := s.listFromSnapshot(ctx, req, ScopeLocal, driver.ListFilter{}, DetailFull, 0, "")
	if err == nil && served != nil && !served.notModified {
		return served.body, nil
	}
	col, lerr := s.ListSessions(ctx, req, ScopeLocal, driver.ListFilter{}, 5*time.Second)
	if lerr != nil {
		return nil, lerr
	}
	return json.Marshal(col)
}

func metricsGauges(b metricsBody) []telemetry.Gauge {
	g := []telemetry.Gauge{
		{Name: "muster_process_goroutines", Help: "Goroutines in the service process.", Value: float64(b.Process.Goroutines)},
		{Name: "muster_process_heap_bytes", Help: "Live heap of the service process.", Value: float64(b.Process.HeapBytes)},
		{Name: "muster_process_sys_bytes", Help: "Memory the service process obtained from the system.", Value: float64(b.Process.SysBytes)},
	}
	if e := b.Engines; e != nil {
		g = append(g,
			telemetry.Gauge{Name: "muster_engine_processes", Help: "Local sessions with a runtime process of their own.", Value: float64(e.Processes)},
			telemetry.Gauge{Name: "muster_engine_rss_bytes", Help: "Resident memory of those runtime processes together.", Value: float64(e.RSSBytes)})
	}
	return g
}

// handleMetrics answers GET /v1/metrics: per route and per loop, per caller, how
// many, how slow (p50, p95, max) and how many failed, over the last hour and the
// last day; plus the service process and the runtimes' processes. JSON by default,
// Prometheus text with ?format=prometheus (or an Accept of text/plain).
func handleMetrics(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		format := r.URL.Query().Get("format")
		if format == "" && r.Header.Get("Accept") == "text/plain" {
			format = "prometheus"
		}
		if format != "" && format != "json" && format != "prometheus" {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "format must be 'json' or 'prometheus'"})
			return
		}
		body := metricsBody{
			Snapshot: svc.metrics.Snapshot(),
			Machine:  svc.Self(),
			Process:  svc.processStats(),
			Engines:  svc.engineStats(r.Context(), requestFrom(r)),
		}
		if format == "prometheus" {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_ = telemetry.WritePrometheus(w, body.Snapshot, metricsGauges(body))
			return
		}
		writeJSON(w, http.StatusOK, body)
	}
}
