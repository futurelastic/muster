package telemetry

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// Gauge is a point-in-time value that is not a latency: the engine process
// count, a resident-memory total.
type Gauge struct {
	Name   string
	Help   string
	Labels map[string]string
	Value  float64
}

// WritePrometheus renders s and gauges as Prometheus text exposition. A latency
// is exposed as a gauge per (window, quantile) rather than a histogram: the
// registry's bins are an internal estimate, and a scraper that computed its own
// quantiles over them would be answering a question the registry already
// answered once.
func WritePrometheus(w io.Writer, s Snapshot, gauges []Gauge) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP muster_telemetry_since_seconds Unix time the registry started recording; every figure resets on restart.\n# TYPE muster_telemetry_since_seconds gauge\nmuster_telemetry_since_seconds %d\n", s.Since.Unix())

	b.WriteString("# HELP muster_work_count Measurements of a route or loop in a window.\n# TYPE muster_work_count gauge\n")
	for _, r := range s.Rows {
		for _, win := range windows(r) {
			fmt.Fprintf(&b, "muster_work_count%s %d\n", labels(r, win.name), win.w.Count)
		}
	}
	b.WriteString("# HELP muster_work_errors Measurements that failed (5xx, or a loop pass that returned an error) in a window.\n# TYPE muster_work_errors gauge\n")
	for _, r := range s.Rows {
		for _, win := range windows(r) {
			fmt.Fprintf(&b, "muster_work_errors%s %d\n", labels(r, win.name), win.w.Errors)
		}
	}
	b.WriteString("# HELP muster_work_seconds Latency of a route or loop in a window: quantile 0.5 and 0.95 (estimated to within about 41%), and max (exact).\n# TYPE muster_work_seconds gauge\n")
	for _, r := range s.Rows {
		for _, win := range windows(r) {
			for _, q := range []struct {
				q string
				v float64
			}{{"0.5", win.w.P50Ms}, {"0.95", win.w.P95Ms}, {"1", win.w.MaxMs}} {
				fmt.Fprintf(&b, "muster_work_seconds%s %g\n", labels(r, win.name, "quantile", q.q), q.v/1000)
			}
		}
	}

	sort.SliceStable(gauges, func(i, j int) bool { return gauges[i].Name < gauges[j].Name })
	seen := map[string]bool{}
	for _, g := range gauges {
		if !seen[g.Name] {
			seen[g.Name] = true
			fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", g.Name, g.Help, g.Name)
		}
		fmt.Fprintf(&b, "%s%s %g\n", g.Name, labelSet(g.Labels), g.Value)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

type namedWindow struct {
	name string
	w    Window
}

func windows(r Row) []namedWindow {
	return []namedWindow{{"1h", r.Hour}, {"24h", r.Day}}
}

func labels(r Row, window string, extra ...string) string {
	m := map[string]string{"kind": r.Kind, "name": r.Name, "principal": r.Principal, "window": window}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i]] = extra[i+1]
	}
	return labelSet(m)
}

func labelSet(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + `="` + escapeLabel(m[k]) + `"`
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func escapeLabel(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}
