package fleet

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// muster #297 (m): RuntimeInfo gained status, cause and reason. A row from a
// build that predates them must still decode, and read as available.
func TestRuntimeInfo_RowWithoutStatusReadsAsAvailable(t *testing.T) {
	raw := `{"machine":"m","runtime":"r","capabilities":{"deadlineMs":5000,"source":"observed"}}`
	var ri RuntimeInfo
	if err := json.Unmarshal([]byte(raw), &ri); err != nil {
		t.Fatal(err)
	}
	if !ri.Available() {
		t.Errorf("a row with no status read as unavailable: %+v", ri)
	}
	if ri.Status != "" || ri.Cause != "" || ri.Reason != "" {
		t.Errorf("absent fields decoded as %+v", ri)
	}
}

func TestRuntimeInfo_UnavailableRoundTripsAndAnUnknownCauseDecodes(t *testing.T) {
	in := RuntimeInfo{
		Machine: "m", Runtime: "r", Status: RuntimeUnavailable,
		Cause: CauseProbeTimeout, Reason: "did not answer in time",
		Capabilities: DriverCapabilities{DeadlineMs: 30000}.Assumed(),
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"status":"unavailable"`, `"cause":"probe-timeout"`, `"reason":"did not answer in time"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s missing from %s", want, raw)
		}
	}
	var out RuntimeInfo
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Available() || out.Cause != CauseProbeTimeout || !out.Cause.Retryable() {
		t.Errorf("round trip = %+v", out)
	}

	// A later build may name a cause this one has never heard of.
	var future RuntimeInfo
	err = json.Unmarshal([]byte(`{"machine":"m","runtime":"r","status":"unavailable","cause":"quota-exhausted","capabilities":{"deadlineMs":1,"source":"assumed"}}`), &future)
	if err != nil {
		t.Fatalf("an unknown cause did not decode: %v", err)
	}
	if future.Available() || future.Cause.Retryable() {
		t.Errorf("unknown cause = %+v, want unavailable and not retryable", future)
	}
}

// An available row omits the three fields rather than writing empty ones, so
// a peer's response stays byte-compatible with what an older reader expects.
func TestRuntimeInfo_AvailableRowOmitsCauseAndReason(t *testing.T) {
	raw, _ := json.Marshal(RuntimeInfo{Machine: "m", Runtime: "r", Status: RuntimeAvailable,
		Capabilities: DriverCapabilities{DeadlineMs: 1}.Assumed()})
	if strings.Contains(string(raw), "cause") || strings.Contains(string(raw), "reason") {
		t.Errorf("available row carries cause/reason: %s", raw)
	}
}

// muster #400: RuntimeInfo gained models. A row from a build that predates it
// decodes with none, and a list never reaches the wire with a null in it.
func TestRuntimeInfo_ModelsRoundTripAndOlderRowsDecode(t *testing.T) {
	old := `{"machine":"m","runtime":"r","capabilities":{"deadlineMs":5000,"source":"observed"}}`
	var ri RuntimeInfo
	if err := json.Unmarshal([]byte(old), &ri); err != nil {
		t.Fatal(err)
	}
	if ri.Models != nil {
		t.Errorf("a row without models decoded as %+v, want nil (the service reads that as none)", ri.Models)
	}

	at := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
	def := "deepseek/deepseek-flash"
	in := RuntimeInfo{Machine: "m", Runtime: "r",
		Capabilities: DriverCapabilities{DeadlineMs: 5000, Source: CapabilitiesObserved}, Models: &RuntimeModels{
			Source: ModelsFromRuntime, ReadAt: &at, IDs: []string{def}, Default: &def,
		}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var back RuntimeInfo
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Models == nil || back.Models.Source != ModelsFromRuntime || !back.Models.ReadAt.Equal(at) ||
		len(back.Models.IDs) != 1 || *back.Models.Default != def {
		t.Errorf("round trip lost the block: %s -> %+v", b, back.Models)
	}
}

// muster #665: the block carries each model's input modalities and context size
// where the runtime named them, under the wire names `input` and `context`, and
// omits both when nothing was named, so a client that does not know them reads
// the row it always did.
func TestRuntimeModels_InputAndContextRoundTripAndOmitWhenAbsent(t *testing.T) {
	at := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
	with := RuntimeModels{
		Source: ModelsFromRuntime, ReadAt: &at, IDs: []string{"a/b", "a/c"},
		Input:   map[string][]string{"a/b": {"text", "image"}},
		Context: map[string]int{"a/b": 200000},
	}
	b, err := json.Marshal(with)
	if err != nil {
		t.Fatal(err)
	}
	var back RuntimeModels
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if mods := back.Input["a/b"]; len(mods) != 2 || mods[0] != "text" || mods[1] != "image" {
		t.Errorf("input round trip = %v, want [text image]", back.Input)
	}
	if back.Context["a/b"] != 200000 {
		t.Errorf("context round trip = %v, want 200000", back.Context)
	}
	if _, ok := back.Input["a/c"]; ok {
		t.Errorf("input[%q] present, want absent — the runtime named none for it", "a/c")
	}

	// Nothing named: both keys are off the wire entirely, under their own names.
	plain := RuntimeModels{Source: ModelsFromRuntime, ReadAt: &at, IDs: []string{"a/b"}}
	b, err = json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != `{"source":"runtime","readAt":"2026-11-04T09:00:00Z","ids":["a/b"],"default":null}` {
		t.Errorf("a list naming no modalities or sizes = %s, want no input/context key at all", got)
	}
}

func TestRuntimeModels_NoneHasNoNullAndNormalizedFixesLooseValues(t *testing.T) {
	b, err := json.Marshal(NoModels())
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != `{"source":"none","ids":[],"default":null}` {
		t.Errorf("NoModels() = %s", got)
	}
	// A source nobody stated is "none": a list with no origin is not offered.
	if got := (RuntimeModels{IDs: []string{"x"}}).Normalized(); got.Source != ModelsNone || len(got.IDs) != 0 {
		t.Errorf("a list with no source: %+v, want none and no ids", got)
	}
	// A declared list with nil ids keeps its source and gets an empty list.
	if got := (RuntimeModels{Source: ModelsDeclared}).Normalized(); got.Source != ModelsDeclared || got.IDs == nil {
		t.Errorf("a declared list with nil ids: %+v, want declared and []", got)
	}
}

// muster #536: a list may carry display names, keyed by id, so a client shows
// what the runtime shows instead of the raw id. Optional and additive: absent
// changes no bytes a client that predates it already read, and an id with no
// name stays its own name.
func TestRuntimeModels_LabelsAreOptionalDisplayNames(t *testing.T) {
	m := RuntimeModels{
		Source: ModelsDeclared,
		IDs:    []string{"opus", "opus[1m]", "opusplan"},
		Labels: map[string]string{"opus[1m]": "Opus (1M context)", "opusplan": "Opus Plan"},
	}.Normalized()
	if got := m.Label("opus[1m]"); got != "Opus (1M context)" {
		t.Errorf("Label(opus[1m]) = %q", got)
	}
	if got := m.Label("opus"); got != "opus" {
		t.Errorf("Label(opus) = %q, want the id itself when no name is given", got)
	}

	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back RuntimeModels
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back.Labels, m.Labels) {
		t.Errorf("labels round trip = %v, want %v", back.Labels, m.Labels)
	}

	// A label for an id the list does not name, or with a blank name, is not
	// offered; and an emptied map is omitted from the wire.
	loose := RuntimeModels{Source: ModelsDeclared, IDs: []string{"opus"},
		Labels: map[string]string{"sonnet": "Sonnet", "opus": ""}}.Normalized()
	if loose.Labels != nil {
		t.Errorf("Normalized kept labels nothing names: %v", loose.Labels)
	}
	b, err = json.Marshal(RuntimeModels{Source: ModelsDeclared, IDs: []string{"opus"}}.Normalized())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "labels") {
		t.Errorf("a list with no names carries a labels key: %s", b)
	}
}

// muster #496: a list an earlier run of the service read is the same `runtime` list
// with a marker. The marker is absent when false, so every client that predates it
// is sent the bytes it always was, and present when true, so one that knows it can say
// so. It is not a source of its own: an unknown source reads as none.
func TestRuntimeModels_StoredIsAnAdditiveMarkerOnARuntimeList(t *testing.T) {
	at := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
	fresh := RuntimeModels{Source: ModelsFromRuntime, ReadAt: &at, IDs: []string{"a/b"}}
	b, err := json.Marshal(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != `{"source":"runtime","readAt":"2026-11-04T09:00:00Z","ids":["a/b"],"default":null}` {
		t.Errorf("a list read by this run = %s, want no stored key at all", got)
	}

	kept := fresh
	kept.Stored = true
	b, err = json.Marshal(kept)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != `{"source":"runtime","readAt":"2026-11-04T09:00:00Z","stored":true,"ids":["a/b"],"default":null}` {
		t.Errorf("a stored list = %s", got)
	}
	var back RuntimeModels
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !back.Stored || back.Source != ModelsFromRuntime || !back.ReadAt.Equal(at) {
		t.Errorf("round trip = %+v, want source runtime, the original readAt and stored", back)
	}
	if got := kept.Normalized(); !got.Stored || got.Source != ModelsFromRuntime {
		t.Errorf("Normalized dropped the marker from a runtime list: %+v", got)
	}
	// A list that is not from the runtime has nothing a restart could have kept.
	if got := (RuntimeModels{Source: ModelsNone, Stored: true}).Normalized(); got.Stored {
		t.Errorf("a none list kept the marker: %+v", got)
	}
}

// muster #997: makers are an additive map like labels: kept for a listed id,
// left out for an empty or over-long value and an unlisted id, and absent from
// the wire when nothing is left.
func TestRuntimeModels_MakersAndLongNames(t *testing.T) {
	long := strings.Repeat("n", modelTextMax+1)
	m := RuntimeModels{Source: ModelsFromRuntime, IDs: []string{"a/b", "a/c"},
		Labels: map[string]string{"a/b": long, "a/c": long[1:]},
		Makers: map[string]string{"a/b": "a", "a/c": "", "a/d": "a"}}.Normalized()
	if !reflect.DeepEqual(m.Labels, map[string]string{"a/c": long[1:]}) || !reflect.DeepEqual(m.Makers, map[string]string{"a/b": "a"}) {
		t.Errorf("labels = %v, makers = %v", m.Labels, m.Makers)
	}
	b, err := json.Marshal(RuntimeModels{Source: ModelsDeclared, IDs: []string{"a/b"}}.Normalized())
	if err != nil || strings.Contains(string(b), "makers") {
		t.Errorf("wire = %s, %v: an empty makers map must be left out", b, err)
	}
}
