package service

import (
	"encoding/json"
	"net/http"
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
	out, err := leanBody(body)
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
	out, err := leanBody(body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "12345678901234567890") || strings.Contains(string(out), "attach") || strings.Contains(string(out), "evidence") {
		t.Fatalf("lean body: %s", out)
	}
}

func TestLeanList_DetailIsPartOfTheKey(t *testing.T) {
	rig := newListRig(t, 0)
	rig.d.Replace(leanTestFleet(5, "testbox"))

	full := listGet(t, rig.srv, "?scope=local", nil)
	lean := listGet(t, rig.srv, "?scope=local&detail=summary", nil)
	if full.etag() == "" || lean.etag() == "" || full.etag() == lean.etag() {
		t.Fatalf("validators %q / %q: the two shapes must not share one", full.etag(), lean.etag())
	}
	if got := listGet(t, rig.srv, "?scope=local&detail=summary", inm(full.etag())); got.code != 200 {
		t.Fatalf("the full list's validator was honoured for the lean one: %d", got.code)
	}
	// Each is kept: a second read of either enumerates nothing more.
	before := rig.d.Enumerations()
	again := listGet(t, rig.srv, "?scope=local&detail=summary", nil)
	listGet(t, rig.srv, "?scope=local&detail=full", nil)
	if again.etag() != lean.etag() || rig.d.Enumerations() != before {
		t.Fatalf("the lean list was not served from the snapshot (%q vs %q, %d more enumerations)", again.etag(), lean.etag(), rig.d.Enumerations()-before)
	}
	if got := listGet(t, rig.srv, "?scope=local&detail=summary", inm(lean.etag())); got.code != http.StatusNotModified {
		t.Fatalf("conditional lean read: %d", got.code)
	}
}

func TestLeanList_AnUncachedReadIsLeanToo(t *testing.T) {
	// A fleet read with a peer is never kept (listsnapshot.go), so it takes the
	// handler's own encoding path: the shape must be the same there.
	rig := newListRig(t, 0)
	rig.d.Replace(leanTestFleet(3, "testbox"))
	peer := newFleetFakeDriver(leanTestFleet(2, "peerbox"))
	peer.source = &fleet.SourceStatus{Machine: "peerbox", Status: fleet.SourceOK}
	if err := rig.svc.RegisterPeerDriver("peerbox", peer); err != nil {
		t.Fatal(err)
	}
	got := listGet(t, rig.srv, "?scope=fleet&detail=summary", nil)
	if got.code != 200 || got.etag() != "" {
		t.Fatalf("code %d etag %q", got.code, got.etag())
	}
	keys := map[string]bool{}
	leanKeysUnder(replyObject(t, got)["items"], keys)
	if keys["evidence"] || keys["attach"] {
		t.Fatalf("an uncached lean read carries %v", keys)
	}
	if n := len(got.collection(t).Items()); n != 5 {
		t.Fatalf("items = %d, want 5", n)
	}
}

func TestLeanList_AnUnknownDetailIsRefused(t *testing.T) {
	rig := newListRig(t, 1)
	if got := listGet(t, rig.srv, "?scope=local&detail=tiny", nil); got.code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", got.code)
	}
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
