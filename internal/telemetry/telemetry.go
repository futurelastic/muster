// Package telemetry keeps the latency of the service's own work: every HTTP
// route and every internal loop, per caller, over a rolling day.
//
// # Why it exists (muster #555)
//
// The only hard latency data the service produced was a `took=` token on the
// audit line of a few content routes. Getting a table of route averages out of
// it took a grep and an awk over journal text, the list and status reads and
// the background loops were not timed at all, and a slow day could not be
// attributed to a caller. This package is the record those questions are asked
// of: one place a measurement is written, one place it is read back.
//
// # Shape
//
// A measurement is a duration under a key of (kind, name, principal). Kind is
// "route" for a request/response, "stream" for a response whose lifetime is the
// point (an event stream stays open for hours, so folding it into a route's
// percentiles would make every route's p95 a lie), and "loop" for work the
// service does on its own. Samples land in five-minute buckets that hold a
// count, a sum, a maximum, an error count and a latency histogram; a window is
// the merge of the buckets that overlap it, so 1 h and 24 h cost the same to
// keep as 24 h alone.
//
// The histogram is log-spaced (a factor of √2 per bucket from 1 ms up), so a
// percentile is read to within about 41 % of the true value and never worse,
// whatever the distribution. That is the trade for a fixed, small footprint: a
// key is at most 288 buckets of 48 counters, allocated only for the five-minute
// slots that saw a sample. The number of keys is capped too; a key past the cap
// is counted under a single overflow key, so a caller that invents a principal
// per request cannot grow the registry.
//
// Nothing here logs and nothing here blocks: Observe takes one short lock.
package telemetry

import (
	"math"
	"sort"
	"sync"
	"time"
)

// Kinds a measurement is filed under.
const (
	KindRoute  = "route"
	KindStream = "stream"
	KindLoop   = "loop"
)

const (
	bucketSpan = 5 * time.Minute
	// Retention is how far back the registry remembers. A 24 h window needs
	// every bucket of a day, so this is also the longest window it can answer.
	Retention  = 24 * time.Hour
	numBuckets = int(Retention / bucketSpan)

	// numBins histogram bins: bin 0 is under 1 ms; bin i (1..numBins-2) holds
	// [1ms·√2^(i-1), 1ms·√2^i); the last bin is everything above (~2.3 h).
	numBins = 48

	// maxKeys bounds the registry. At the cap a new key is folded into
	// OverflowName so its samples are still counted, only not attributable.
	maxKeys = 1024
	// OverflowName is the name a measurement is filed under once the registry
	// is at its key cap.
	OverflowName = "_other"
)

// binUpper is the upper edge, in nanoseconds, of histogram bin i (the last bin
// has none).
var binUpper [numBins - 1]float64

func init() {
	for i := range binUpper {
		binUpper[i] = float64(time.Millisecond) * math.Pow(math.Sqrt2, float64(i))
	}
}

func binOf(d time.Duration) int {
	f := float64(d)
	// Binary search over the fixed edges: 47 comparisons would be a measurable
	// tax on every request, six are not.
	return sort.Search(len(binUpper), func(i int) bool { return f < binUpper[i] })
}

type key struct{ kind, name, principal string }

type bucket struct {
	count  int64
	errors int64
	sum    time.Duration
	max    time.Duration
	bins   [numBins]int32
}

// series is one key's ring of buckets, indexed by (unix 5-minute slot) mod ring
// size. slot records which absolute slot a ring cell currently holds, so a cell
// from a day ago is recognised as stale instead of being merged into today.
type series struct {
	slot [numBuckets]int64
	b    [numBuckets]*bucket
}

// Registry is a set of latency series. The zero value is not usable; call New.
type Registry struct {
	now func() time.Time

	mu     sync.Mutex
	series map[key]*series
	start  time.Time
}

// New returns an empty registry.
func New() *Registry { return newAt(time.Now) }

func newAt(now func() time.Time) *Registry {
	return &Registry{now: now, series: map[key]*series{}, start: now()}
}

var defaultRegistry = New()

// Default is the process-wide registry: the one the service reports from, and
// the one a loop with no service handle records into.
func Default() *Registry { return defaultRegistry }

// Observe records one measurement. failed marks it as a failure (a 5xx answer,
// a loop pass that returned an error) so the summary can say how many of the
// count did not go well. An empty principal is filed as "-".
func (r *Registry) Observe(kind, name, principal string, d time.Duration, failed bool) {
	if r == nil {
		return
	}
	if d < 0 {
		d = 0
	}
	if principal == "" {
		principal = "-"
	}
	t := r.now()
	slot := t.Unix() / int64(bucketSpan/time.Second)
	k := key{kind, name, principal}

	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.series[k]
	if s == nil {
		if len(r.series) >= maxKeys {
			k = key{kind, OverflowName, "-"}
			s = r.series[k]
		}
		if s == nil {
			s = &series{}
			r.series[k] = s
		}
	}
	i := int(slot % int64(numBuckets))
	b := s.b[i]
	if b == nil || s.slot[i] != slot {
		if b == nil {
			b = &bucket{}
			s.b[i] = b
		} else {
			*b = bucket{}
		}
		s.slot[i] = slot
	}
	b.count++
	b.sum += d
	if d > b.max {
		b.max = d
	}
	if failed {
		b.errors++
	}
	b.bins[binOf(d)]++
}

// Loop starts timing a unit of internal work and returns the function that ends
// it, for `defer telemetry.Loop("tmux.enumerate")()`. The measurement goes to
// the Default registry under no principal.
func Loop(name string) func() { return Default().Loop(name) }

// Loop is the registry's own form of the package-level Loop.
func (r *Registry) Loop(name string) func() {
	start := time.Now()
	return func() { r.Observe(KindLoop, name, "", time.Since(start), false) }
}

// Window is a summary of one key over one span of time.
type Window struct {
	Count  int64 `json:"count"`
	Errors int64 `json:"errors,omitempty"`
	// Milliseconds, to three places: a sub-millisecond loop is a real answer.
	P50Ms  float64 `json:"p50Ms"`
	P95Ms  float64 `json:"p95Ms"`
	MaxMs  float64 `json:"maxMs"`
	MeanMs float64 `json:"meanMs"`
}

// Row is one key's summary over both windows.
type Row struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Principal string `json:"principal"`
	Hour      Window `json:"1h"`
	Day       Window `json:"24h"`
}

// Snapshot is the registry read at one instant.
type Snapshot struct {
	At time.Time `json:"at"`
	// Since is when the registry started recording. Every figure resets on a
	// restart, so a 24 h window younger than 24 h says so here instead of
	// reading as a quiet day.
	Since time.Time `json:"since"`
	Rows  []Row     `json:"rows"`
}

type merged struct {
	count, errors int64
	sum, max      time.Duration
	bins          [numBins]int64
}

func (m *merged) add(b *bucket) {
	m.count += b.count
	m.errors += b.errors
	m.sum += b.sum
	if b.max > m.max {
		m.max = b.max
	}
	for i, n := range b.bins {
		m.bins[i] += int64(n)
	}
}

// quantile returns the upper edge of the bin holding the q-th sample, clipped to
// the observed maximum so a quantile never exceeds the largest thing seen.
func (m *merged) quantile(q float64) time.Duration {
	if m.count == 0 {
		return 0
	}
	rank := int64(math.Ceil(q * float64(m.count)))
	if rank < 1 {
		rank = 1
	}
	var seen int64
	for i, n := range m.bins {
		seen += n
		if seen >= rank {
			if i >= len(binUpper) {
				return m.max
			}
			up := time.Duration(binUpper[i])
			if up > m.max {
				return m.max
			}
			return up
		}
	}
	return m.max
}

func ms(d time.Duration) float64 { return math.Round(float64(d)/float64(time.Millisecond)*1000) / 1000 }

func (m *merged) window() Window {
	w := Window{Count: m.count, Errors: m.errors, P50Ms: ms(m.quantile(0.50)), P95Ms: ms(m.quantile(0.95)), MaxMs: ms(m.max)}
	if m.count > 0 {
		w.MeanMs = ms(m.sum / time.Duration(m.count))
	}
	return w
}

// Snapshot reads every key. Rows come out slowest-first by 24 h p95 (then name),
// so the head of the list is the answer to "what is slow".
func (r *Registry) Snapshot() Snapshot {
	now := r.now()
	cur := now.Unix() / int64(bucketSpan/time.Second)
	hourSlots := int64(time.Hour / bucketSpan)

	r.mu.Lock()
	rows := make([]Row, 0, len(r.series))
	for k, s := range r.series {
		var hour, day merged
		for i, b := range s.b {
			if b == nil {
				continue
			}
			age := cur - s.slot[i]
			if age < 0 || age >= int64(numBuckets) {
				continue
			}
			day.add(b)
			if age < hourSlots {
				hour.add(b)
			}
		}
		if day.count == 0 {
			continue
		}
		rows = append(rows, Row{Kind: k.kind, Name: k.name, Principal: k.principal, Hour: hour.window(), Day: day.window()})
	}
	start := r.start
	r.mu.Unlock()

	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Day.P95Ms != b.Day.P95Ms {
			return a.Day.P95Ms > b.Day.P95Ms
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Principal < b.Principal
	})
	return Snapshot{At: now.UTC(), Since: start.UTC(), Rows: rows}
}
