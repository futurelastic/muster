package service

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Everything here is synthetic: fake drivers over generated rows (muster #574).

// leanTestFleet is syntheticFleet with what makes a real row heavy: an attach
// hint with two argv arrays, a pin whose outcome carries its own evidence
// sentence.
func leanTestFleet(n int, machine fleet.MachineId) []fleet.Session {
	rows := syntheticFleet(n)
	for i := range rows {
		rows[i].Machine = machine
		rows[i].Attach = &fleet.AttachHint{
			Kind:     "multiplexer",
			Target:   rows[i].ID,
			Command:  []string{"mux", "attach", "-t", rows[i].ID},
			ReadOnly: []string{"mux", "attach", "-r", "-t", rows[i].ID},
		}
	}
	return rows
}

// leanUsage is a usage block with everything a list row may carry and the one
// part detail=list leaves out, the last turn's figures (muster #608).
func leanUsage() *fleet.Usage {
	at := fleet.Timestamp(time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
	reasoning, cost := int64(40), 0.76
	figures := fleet.UsageFigures{Input: new(int64(311)), Output: new(int64(912)), CacheRead: new(int64(45210)), CacheWrite: new(int64(1204)), Reasoning: &reasoning, Cost: &cost}
	u := fleet.NewUsage(figures, fleet.ConfidenceObserved, at, fleet.NewTurnUsage(figures, at))
	u.Context = &fleet.ContextSize{Tokens: 46725, Model: "model-a", At: at}
	return u
}

func withUsage(rows []fleet.Session) []fleet.Session {
	for i := range rows {
		rows[i].State.Usage = leanUsage()
	}
	return rows
}

func replyObject(t *testing.T, r listReply) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("decoding %q: %v", r.body, err)
	}
	return m
}

// leanKeysUnder collects every object key below v, never descending into `labels`.
func leanKeysUnder(v any, into map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			into[k] = true
			if k != "labels" {
				leanKeysUnder(c, into)
			}
		}
	case []any:
		for _, c := range x {
			leanKeysUnder(c, into)
		}
	}
}

func TestLeanList_LeavesOutEvidenceAndAttachAndKeepsTheRest(t *testing.T) {
	rig := newListRig(t, 0)
	rig.d.Replace(leanTestFleet(20, "testbox"))

	full := listGet(t, rig.srv, "?scope=local", nil)
	lean := listGet(t, rig.srv, "?scope=local&detail=summary", nil)
	if full.code != 200 || lean.code != 200 {
		t.Fatalf("codes %d / %d", full.code, lean.code)
	}

	fullKeys, leanKeys := map[string]bool{}, map[string]bool{}
	leanKeysUnder(replyObject(t, full)["items"], fullKeys)
	leanKeysUnder(replyObject(t, lean)["items"], leanKeys)
	if !fullKeys["evidence"] || !fullKeys["attach"] {
		t.Fatalf("the full list lost what the lean one is measured against: %v", fullKeys)
	}
	if leanKeys["evidence"] || leanKeys["attach"] || leanKeys["command"] || leanKeys["readOnly"] {
		t.Fatalf("the lean list still carries prose or argv: %v", leanKeys)
	}
	// Every other key survives.
	for k := range fullKeys {
		if k == "evidence" || k == "attach" || k == "command" || k == "readOnly" || k == "target" || k == "kind" || k == "shared" {
			continue
		}
		if !leanKeys[k] {
			t.Errorf("the lean list dropped %q", k)
		}
	}

	col := lean.collection(t)
	if len(col.Items()) != 20 {
		t.Fatalf("lean list has %d items, want 20", len(col.Items()))
	}
	for _, it := range col.Items() {
		if it.Attach != nil {
			t.Fatalf("attach survived on %s", it.ID)
		}
		if it.State.Status != fleet.StatusIdle || it.ID == "" || it.Cwd == "" || it.StartedAt == nil {
			t.Fatalf("a machine-readable field was lost: %+v", it)
		}
	}
	// The envelope's own fields are untouched.
	lm, fm := replyObject(t, lean), replyObject(t, full)
	if lm["complete"] != fm["complete"] || len(lm["sources"].([]any)) != len(fm["sources"].([]any)) {
		t.Fatalf("the envelope changed: %v vs %v", lm, fm)
	}
	if len(lean.body)*2 > len(full.body) {
		t.Fatalf("lean body is %d bytes against %d: expected less than half for this shape", len(lean.body), len(full.body))
	}
}

// A label is the caller's: one keyed "evidence" is not ours to remove, and a
// label VALUE that spells a dropped key is just a value.
func TestLeanList_ACallersLabelIsNotOurs(t *testing.T) {
	body := []byte(`{"items":[{"id":"a","labels":{"evidence":"mine","attach":"also mine"},"state":{"evidence":"prose"}}],"complete":true}`)
	out, err := leanBody(body, DetailSummary)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Items []struct {
			Labels map[string]string `json:"labels"`
			State  map[string]any    `json:"state"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	it := got.Items[0]
	if it.Labels["evidence"] != "mine" || it.Labels["attach"] != "also mine" {
		t.Fatalf("labels were touched: %v", it.Labels)
	}
	if _, has := it.State["evidence"]; has {
		t.Fatalf("state evidence survived: %s", out)
	}
}

func TestLeanList_ANumberIsNotRewritten(t *testing.T) {
	body := []byte(`{"items":[{"id":"a","attach":{"kind":"x"},"state":{"evidence":"e","usage":{"input":12345678901234567890}}}],"complete":true}`)
	out, err := leanBody(body, DetailSummary)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "12345678901234567890") || strings.Contains(string(out), "attach") || strings.Contains(string(out), "evidence") {
		t.Fatalf("lean body: %s", out)
	}
}

func TestLeanList_DetailIsPartOfTheKey(t *testing.T) {
	rig := newListRig(t, 0)
	rig.d.Replace(withUsage(leanTestFleet(5, "testbox")))

	queries := []string{"?scope=local", "?scope=local&detail=summary", "?scope=local&detail=list"}
	first := map[string]listReply{}
	seen := map[string]string{}
	for _, q := range queries {
		got := listGet(t, rig.srv, q, nil)
		if got.code != 200 || got.etag() == "" {
			t.Fatalf("%s: code %d etag %q", q, got.code, got.etag())
		}
		if other, dup := seen[got.etag()]; dup {
			t.Fatalf("%s and %s share a validator: two shapes must not", q, other)
		}
		first[q], seen[got.etag()] = got, q
	}
	// One shape's validator is not honoured for another.
	for _, q := range queries {
		for _, other := range queries {
			want := http.StatusOK
			if q == other {
				want = http.StatusNotModified
			}
			if got := listGet(t, rig.srv, q, inm(first[other].etag())); got.code != want {
				t.Fatalf("%s with the validator of %s: %d, want %d", q, other, got.code, want)
			}
		}
	}
	// Each is kept: a second read of any enumerates nothing more.
	before := rig.d.Enumerations()
	for _, q := range queries {
		if again := listGet(t, rig.srv, q, nil); again.etag() != first[q].etag() {
			t.Fatalf("%s was not served from the snapshot (%q vs %q)", q, again.etag(), first[q].etag())
		}
	}
	listGet(t, rig.srv, "?scope=local&detail=full", nil)
	if n := rig.d.Enumerations() - before; n != 0 {
		t.Fatalf("%d more enumerations", n)
	}
}

func TestLeanList_AnUncachedReadIsLeanToo(t *testing.T) {
	// A fleet read with a peer is never kept (listsnapshot.go), so it takes the
	// handler's own encoding path: the shape must be the same there.
	rig := newListRig(t, 0)
	rig.d.Replace(withUsage(leanTestFleet(3, "testbox")))
	peer := newFleetFakeDriver(withUsage(leanTestFleet(2, "peerbox")))
	peer.source = &fleet.SourceStatus{Machine: "peerbox", Status: fleet.SourceOK}
	if err := rig.svc.RegisterPeerDriver("peerbox", peer); err != nil {
		t.Fatal(err)
	}
	for _, detail := range []string{"summary", "list"} {
		got := listGet(t, rig.srv, "?scope=fleet&detail="+detail, nil)
		if got.code != 200 || got.etag() != "" {
			t.Fatalf("%s: code %d etag %q", detail, got.code, got.etag())
		}
		keys := map[string]bool{}
		leanKeysUnder(replyObject(t, got)["items"], keys)
		if keys["evidence"] || keys["attach"] {
			t.Fatalf("an uncached %s read carries %v", detail, keys)
		}
		items := got.collection(t).Items()
		if len(items) != 5 {
			t.Fatalf("%s: items = %d, want 5", detail, len(items))
		}
		for _, it := range items {
			if it.State.Usage == nil || it.State.Usage.Context == nil {
				t.Fatalf("%s lost the usage totals or context on %s", detail, it.ID)
			}
			if has, want := it.State.Usage.LastTurn != nil, detail == "summary"; has != want {
				t.Fatalf("an uncached %s read: usage.lastTurn present = %v, want %v", detail, has, want)
			}
		}
	}
}

func TestLeanList_AnUnknownDetailIsRefused(t *testing.T) {
	rig := newListRig(t, 1)
	if got := listGet(t, rig.srv, "?scope=local&detail=tiny", nil); got.code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", got.code)
	}
}

// ---------------------------------------------------- detail=list (muster #608)

// richRow carries every part of a row a lean list treats differently from the
// full one, and a neighbour of each that must survive: every record that holds
// an `evidence` sentence, the attach argv, how the last turn ended and what it
// cost.
func richRow() fleet.Session {
	started := fleet.Timestamp(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	yes := true
	row := leanTestFleet(1, "testbox")[0]
	row.ID, row.Name = "rich", "rich"
	row.Attach.Shared = true
	row.Agent, row.Model, row.Effort, row.Marker = "agent-a", "model-a", "high", "m"
	pin := func(v string) *fleet.PinResult {
		return &fleet.PinResult{Requested: v, Honoured: &yes, Applied: v, Source: fleet.PinObserved, Evidence: "pin read back"}
	}
	row.Pins = &fleet.PinOutcome{Agent: pin("agent-a"), Model: pin("model-a"), Effort: pin("high")}
	row.RuntimeSurface = &fleet.RuntimeSurfaceRef{Known: &yes, Kind: "web", Target: "s-1",
		Source: fleet.RuntimeSurfaceObserved, Evidence: "surface read"}
	row.Conversation = &fleet.ConversationRef{Known: true, ID: "c-1",
		Source: fleet.ConversationDerived, Evidence: "the only record with this name"}
	row.ResumeOutcome = &fleet.ResumeOutcome{Requested: "c-1", Honoured: &yes, Evidence: "resumed"}
	row.Carried = &fleet.CarriedLaunch{PermissionMode: "plan"}
	row.PromptDelivery = fleet.PromptDelivered(fleet.OutcomeSubmitted, "the composer emptied")
	row.Delivery = &fleet.DeliveryLane{Lane: fleet.DeliveryLaneTerminal, Evidence: "no module", Since: started}
	row.IdentityAssertion = fleet.IdentityHeld("rich", started, "asserted at create")
	row.State.Since = &started
	row.State.LastTurn = &fleet.TurnEnd{Outcome: "failed", Reason: "rate limited", Retryable: true}
	row.State.Usage = leanUsage()
	return row
}

// leanLeaves flattens a decoded row to path → value. An array and an empty
// object are values of their own, so neither can vanish unnoticed.
func leanLeaves(path string, v any, into map[string]any) {
	if m, ok := v.(map[string]any); ok && len(m) > 0 {
		for k, c := range m {
			p := k
			if path != "" {
				p = path + "." + k
			}
			leanLeaves(p, c, into)
		}
		return
	}
	into[path] = v
}

func rowLeaves(t *testing.T, body []byte, list bool) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decoding %q: %v", body, err)
	}
	if list {
		items, _ := m["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("want one row, got %q", body)
		}
		m, _ = items[0].(map[string]any)
	}
	out := map[string]any{}
	leanLeaves("", m, out)
	return out
}

// The list shapes leave fields out; the single-session read is where a client
// gets them. Both omitted sets are literal, so widening a drop fails here until
// it is written down, and each omitted field is looked up in that read.
func TestLeanList_TheSessionReadCarriesEveryFieldAListOmits(t *testing.T) {
	rig := newListRig(t, 0)
	rig.d.Replace([]fleet.Session{richRow()})

	read := func(path string, list bool) map[string]any {
		t.Helper()
		resp, err := http.DefaultClient.Do(authedRequest(t, http.MethodGet, rig.srv.URL+path, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
		}
		return rowLeaves(t, body, list)
	}
	full := read("/v1/sessions?scope=local", true)
	single := read("/v1/machines/testbox/sessions/rich", false)

	summaryOmits := []string{
		"attach.command", "attach.kind", "attach.readOnly", "attach.shared", "attach.target",
		"conversation.evidence",
		"delivery.evidence",
		"identityAssertion.evidence",
		"pins.agent.evidence", "pins.effort.evidence", "pins.model.evidence",
		"promptDelivery.evidence",
		"resumeOutcome.evidence",
		"runtimeSurface.evidence",
		"state.evidence",
	}
	listOmits := append([]string{
		"state.usage.lastTurn.at",
		"state.usage.lastTurn.cacheRead", "state.usage.lastTurn.cacheWrite",
		"state.usage.lastTurn.cost", "state.usage.lastTurn.input",
		"state.usage.lastTurn.output", "state.usage.lastTurn.reasoning",
	}, summaryOmits...)

	for detail, want := range map[string][]string{"summary": summaryOmits, "list": listOmits} {
		lean := read("/v1/sessions?scope=local&detail="+detail, true)
		var omitted []string
		for path, v := range full {
			if _, kept := lean[path]; kept {
				continue
			}
			omitted = append(omitted, path)
			if got, ok := single[path]; !ok || !reflect.DeepEqual(got, v) {
				t.Errorf("detail=%s omits %s, and the session read has %v (present %v), want %v", detail, path, got, ok, v)
			}
		}
		for path, v := range lean {
			if got, ok := full[path]; !ok || !reflect.DeepEqual(got, v) {
				t.Errorf("detail=%s: %s = %v is not the full row's value %v (present %v)", detail, path, v, got, ok)
			}
		}
		sort.Strings(omitted)
		sort.Strings(want)
		if !reflect.DeepEqual(omitted, want) {
			t.Errorf("detail=%s omits\n  %v\nwant\n  %v", detail, omitted, want)
		}
	}

	// What a list row draws from, said outright rather than left to the sets.
	lean := read("/v1/sessions?scope=local&detail=list", true)
	for _, path := range []string{
		"state.lastTurn.outcome", "state.lastTurn.reason", "state.lastTurn.retryable",
		"state.usage.input", "state.usage.output", "state.usage.cost",
		"state.usage.source", "state.usage.asOf", "state.usage.context.tokens",
	} {
		if _, ok := lean[path]; !ok {
			t.Errorf("detail=list lost %s", path)
		}
	}
	if v, ok := lean["state.usage.context.window"]; !ok || v != nil {
		t.Errorf("detail=list: context.window = %v (present %v), want an explicit null", v, ok)
	}
}

func TestLeanList_ARowWithoutUsageGainsNone(t *testing.T) {
	body := []byte(`{"items":[{"id":"a","state":{"evidence":"e"}},{"id":"b"},{"id":"c","state":{"lastTurn":{"outcome":"failed"},"usage":{"input":12345678901234567890}}}],"complete":true}`)
	out, err := leanBody(body, DetailList)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"complete":true,"items":[{"id":"a","state":{}},{"id":"b"},{"id":"c","state":{"lastTurn":{"outcome":"failed"},"usage":{"input":12345678901234567890}}}]}`
	if string(out) != want {
		t.Fatalf("lean body:\n  %s\nwant\n  %s", out, want)
	}
}

// The issue's bar: the list view is at most 70% of the full answer.
func TestLeanList_TheListIsAtMostSeventyPercentOfTheFullBody(t *testing.T) {
	rig := newListRig(t, 0)
	rig.d.Replace(withUsage(leanTestFleet(20, "testbox")))
	full := listGet(t, rig.srv, "?scope=local", nil)
	lean := listGet(t, rig.srv, "?scope=local&detail=list", nil)
	if full.code != 200 || lean.code != 200 {
		t.Fatalf("codes %d / %d", full.code, lean.code)
	}
	if len(lean.body)*10 > len(full.body)*7 {
		t.Fatalf("list body is %d bytes against %d: more than 70%%", len(lean.body), len(full.body))
	}
	t.Logf("list %d bytes, full %d", len(lean.body), len(full.body))
}

// ------------------------------------------------------------- ?machine=

type leanMachineRig struct {
	*listRig
	peerB  *fleetFakeDriver
	peerC  *fleetFakeDriver
	local  *fleetFakeDriver
	peerBM fleet.MachineId
}

func newLeanMachineRig(t *testing.T) *leanMachineRig {
	t.Helper()
	rig := newListRig(t, 0)
	rig.d.Replace(leanTestFleet(3, "testbox"))
	mk := func(name fleet.MachineId, n int) *fleetFakeDriver {
		d := newFleetFakeDriver(leanTestFleet(n, name))
		d.source = &fleet.SourceStatus{Machine: name, Status: fleet.SourceOK}
		if err := rig.svc.RegisterPeerDriver(name, d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	b, c := mk("peerb", 2), mk("peerc", 4)
	return &leanMachineRig{listRig: rig, peerB: b, peerC: c, local: rig.d, peerBM: "peerb"}
}

func itemsByMachine(col fleet.Collection[fleet.Session]) map[fleet.MachineId]int {
	out := map[fleet.MachineId]int{}
	for _, it := range col.Items() {
		out[it.Machine]++
	}
	return out
}

func sourcesByMachine(col fleet.Collection[fleet.Session]) map[fleet.MachineId]bool {
	out := map[fleet.MachineId]bool{}
	for _, s := range col.Sources() {
		out[s.Machine] = true
	}
	return out
}

func TestMachineFilter_APeerThatIsNotAskedForIsNotRead(t *testing.T) {
	r := newLeanMachineRig(t)

	// A peer named: only that peer is read, and only it is a source.
	l0, b0, c0 := r.local.Enumerations(), r.peerB.Enumerations(), r.peerC.Enumerations()
	col := listGet(t, r.srv, "?scope=fleet&machine=peerb", nil).collection(t)
	if got := itemsByMachine(col); len(got) != 1 || got["peerb"] != 2 {
		t.Fatalf("items by machine = %v, want only peerb's 2", got)
	}
	if got := sourcesByMachine(col); len(got) != 1 || !got["peerb"] {
		t.Fatalf("sources = %v, want only peerb", got)
	}
	if r.local.Enumerations() != l0 || r.peerC.Enumerations() != c0 || r.peerB.Enumerations() != b0+1 {
		t.Fatalf("enumerations local +%d peerb +%d peerc +%d, want 0/1/0",
			r.local.Enumerations()-l0, r.peerB.Enumerations()-b0, r.peerC.Enumerations()-c0)
	}

	// This machine named: no peer is read, whatever the scope.
	l0, b0, c0 = r.local.Enumerations(), r.peerB.Enumerations(), r.peerC.Enumerations()
	col = listGet(t, r.srv, "?scope=fleet&machine=testbox", nil).collection(t)
	if got := itemsByMachine(col); len(got) != 1 || got["testbox"] != 3 {
		t.Fatalf("items by machine = %v, want only testbox's 3", got)
	}
	if got := sourcesByMachine(col); len(got) != 1 || !got["testbox"] {
		t.Fatalf("sources = %v, want only testbox", got)
	}
	if r.peerB.Enumerations() != b0 || r.peerC.Enumerations() != c0 || r.local.Enumerations() != l0+1 {
		t.Fatalf("enumerations local +%d peerb +%d peerc +%d, want 1/0/0",
			r.local.Enumerations()-l0, r.peerB.Enumerations()-b0, r.peerC.Enumerations()-c0)
	}

	// No machine: every source, as before.
	col = listGet(t, r.srv, "?scope=fleet", nil).collection(t)
	if got := itemsByMachine(col); len(got) != 3 {
		t.Fatalf("items by machine = %v, want all three", got)
	}
}

func TestMachineFilter_ComposesWithTheOtherFilters(t *testing.T) {
	r := newLeanMachineRig(t)
	col := listGet(t, r.srv, "?scope=fleet&machine=peerc", nil).collection(t)
	if got := itemsByMachine(col); len(got) != 1 || got["peerc"] != 4 {
		t.Fatalf("items by machine = %v", got)
	}
	// ANDed with a label that nothing carries: the service applies it to what
	// the named source returned, so the answer is empty rather than unfiltered.
	col = listGet(t, r.srv, "?scope=fleet&machine=peerc&label=kind:other", nil).collection(t)
	if len(col.Items()) != 0 {
		t.Fatalf("a label that matches nothing returned %d items", len(col.Items()))
	}
}

func TestMachineFilter_AnUnknownMachineIsNotFound(t *testing.T) {
	r := newLeanMachineRig(t)
	if got := listGet(t, r.srv, "?scope=fleet&machine=nowhere", nil); got.code != http.StatusNotFound {
		t.Fatalf("unknown machine: %d, want 404", got.code)
	}
	// A peer is not reachable through scope=local, which never reads one.
	if got := listGet(t, r.srv, "?scope=local&machine=peerb", nil); got.code != http.StatusNotFound {
		t.Fatalf("a peer under scope=local: %d, want 404", got.code)
	}
	if got := listGet(t, r.srv, "?scope=local&machine=testbox", nil); got.code != 200 {
		t.Fatalf("this machine under scope=local: %d, want 200", got.code)
	}
}

func TestMachineFilter_ThisMachineIsKeptEvenWithPeersConfigured(t *testing.T) {
	r := newLeanMachineRig(t)
	a := listGet(t, r.srv, "?scope=fleet&machine=testbox", nil)
	if a.etag() == "" {
		t.Fatal("a read that asked no peer was not offered a validator")
	}
	before := r.local.Enumerations()
	b := listGet(t, r.srv, "?scope=fleet&machine=testbox", nil)
	if b.etag() != a.etag() || r.local.Enumerations() != before {
		t.Fatalf("not served from the snapshot: %q vs %q, +%d enumerations", b.etag(), a.etag(), r.local.Enumerations()-before)
	}
	// And it is its own question, apart from the unfiltered local one.
	if c := listGet(t, r.srv, "?scope=local", nil); c.etag() == a.etag() {
		t.Fatal("the machine filter is not part of the key")
	}
	// A peer's list is never kept: it is fetched with the caller's credential.
	if got := listGet(t, r.srv, "?scope=fleet&machine=peerb", nil); got.etag() != "" {
		t.Fatal("a read of a peer was offered a validator")
	}
}

// ------------------------------------------------------ the event plane

func TestMachineFilter_StreamsOnlyFromTheAskedPeers(t *testing.T) {
	svc := New("testbox")
	svc.events.linger = 0
	local, b, c := newRecordingDriver(), newRecordingDriver(), newRecordingDriver()
	for name, d := range map[fleet.MachineId]driver.Driver{"peerb": b, "peerc": c} {
		if err := svc.RegisterPeerDriver(name, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.RegisterLocalDriver("fake", local); err != nil {
		t.Fatal(err)
	}
	svc.SetPeerCredential("peer-token")

	// Naming this machine opens no peer stream at all.
	subscribe(t, svc, ScopeFleet, driver.SubscribeFilter{Machine: "testbox"})
	waitSubscribes(t, local, 1)
	settle()
	if len(b.Filters())+len(c.Filters()) != 0 {
		t.Fatalf("peers subscribed (%d, %d) for a subscriber that asked for this machine", len(b.Filters()), len(c.Filters()))
	}

	// Naming one peer opens that peer's stream and not the other's.
	subscribe(t, svc, ScopeFleet, driver.SubscribeFilter{Machine: "peerb"})
	waitSubscribes(t, b, 1)
	settle()
	if len(c.Filters()) != 0 {
		t.Fatalf("peerc subscribed %d times for a subscriber that asked for peerb", len(c.Filters()))
	}

	// A subscriber that names nothing needs every peer: the lane widens.
	subscribe(t, svc, ScopeFleet, driver.SubscribeFilter{})
	waitSubscribes(t, c, 1)
	if len(local.Filters()) != 1 {
		t.Fatalf("the local pump restarted (%d subscriptions): the machine filter must not touch it", len(local.Filters()))
	}
}

func TestMachineFilter_ALocalScopedSubscriberOpensNoPeer(t *testing.T) {
	svc, local, peer := pushdownService(t)
	subscribe(t, svc, ScopeLocal, driver.SubscribeFilter{Machine: "testbox"})
	waitSubscribes(t, local, 1)
	settle()
	if len(peer.Filters()) != 0 {
		t.Fatal("a local-scoped subscriber opened a peer stream")
	}
}

func TestMachineFilter_ASubscriberIsSentOnlyItsMachinesFrames(t *testing.T) {
	h := newHub("testbox", "e1")
	chOf := func(m fleet.MachineId) chan fleet.Event {
		s, _, _ := h.add(ScopeFleet, driver.SubscribeFilter{Machine: m}, 0, "")
		return s.ch
	}
	all, onlyB, onlySelf := chOf(""), chOf("peerb"), chOf("testbox")

	ev := func(m fleet.MachineId) fleet.Event {
		return fleet.Event{Machine: m, Kind: fleet.EventMachineQuota}
	}
	h.publish(ev("peerb"))
	h.publish(ev("peerc"))
	h.publish(ev("")) // this machine's own frame carries no machine
	h.publish(ev("testbox"))

	count := func(ch chan fleet.Event) (n int) {
		for {
			select {
			case <-ch:
				n++
			case <-time.After(20 * time.Millisecond):
				return
			}
		}
	}
	if got := count(all); got != 4 {
		t.Errorf("the unfiltered subscriber saw %d frames, want 4", got)
	}
	if got := count(onlyB); got != 1 {
		t.Errorf("the peerb subscriber saw %d frames, want 1", got)
	}
	if got := count(onlySelf); got != 2 {
		t.Errorf("the own-machine subscriber saw %d frames, want 2 (named and unnamed)", got)
	}
}
