package live

// The hermetic wire check for the live suite.
//
// The kit deliberately keeps its own copy of the HTTP shapes (predicates.go,
// session.go) so a rename in the service cannot pass unnoticed — but a copy can
// just as easily be WRONG, and the suite would then read a real answer as empty.
// This file closes that gap without a fleet: it marshals the service's own
// exported types and decodes them with the kit's copies, so a shape the kit got
// wrong (a list decoded as a list of strings, an object decoded as a string)
// fails here, under an ordinary `go test ./...`.
//
// It is the ONE place the service and the kit meet. The kit still imports
// nothing from the service, which is what keeps a rename from being papered
// over; this test is the only warrant that the two copies agree.
//
// It carries no build tag and lives in package live (not live_test) because the
// live-tagged files are in package live too and a separate external test package
// could not share their helpers. Every helper is wire-prefixed so it cannot
// collide with them.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/e2e/live/internal/kit"
	"github.com/futurelastic/muster/internal/service"
)

// wireJSON marshals v with the service's own encoder, so the bytes are exactly
// what the HTTP layer would write.
func wireJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return raw
}

// wireDecode decodes service bytes through the kit's copy. Unknown fields are
// tolerated on purpose — the kit names only what a case reads — but a type
// mismatch (a string where an object is expected, or the reverse) is a decode
// error and the whole point of this test.
func wireDecode(t *testing.T, raw []byte, into any) {
	t.Helper()
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("decode into %T: %v\nbody: %s", into, err, raw)
	}
}

// TestWireStatusWords pins the vocabulary the kit compares against. A check
// that knows `ok` but not `available` warns on every healthy runtime; one that
// knows `closed` but not `dead` never recognizes a dead session.
func TestWireStatusWords(t *testing.T) {
	if string(fleet.RuntimeAvailable) != "available" {
		t.Errorf("RuntimeAvailable = %q, want available", fleet.RuntimeAvailable)
	}
	if string(fleet.SourceOK) != "ok" {
		t.Errorf("SourceOK = %q, want ok", fleet.SourceOK)
	}
	if string(fleet.CapabilitiesObserved) != "observed" {
		t.Errorf("CapabilitiesObserved = %q, want observed", fleet.CapabilitiesObserved)
	}
	if string(fleet.CredentialUsable) != "usable" {
		t.Errorf("CredentialUsable = %q, want usable", fleet.CredentialUsable)
	}
	if string(fleet.StatusDead) != "dead" {
		t.Errorf("StatusDead = %q, want dead", fleet.StatusDead)
	}
	if !kit.ValidStatus(string(fleet.StatusDead)) {
		t.Errorf("the kit's session statuses omit %q", fleet.StatusDead)
	}
}

// TestWireMachines checks the machines collection: items plus a sources list of
// OBJECTS (not machine names), with Complete recomputed from the sources.
func TestWireMachines(t *testing.T) {
	count := 1
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	yes := true
	peer := fleet.PeerStanding{ListsMeBack: &yes, GrantsToMe: []string{}, Source: fleet.CapabilitiesObserved}
	coll, err := fleet.NewCollection(
		[]fleet.MachineInfo{{
			Machine:    "self",
			Self:       true,
			Status:     fleet.SourceOK,
			ObservedAt: at,
			Build:      fleet.Build{Known: true, Revision: "abc"},
			Peer:       peer,
		}},
		[]fleet.SourceStatus{
			{Machine: "self", Status: fleet.SourceOK, Count: &count, ObservedAt: at},
			{Machine: "peer", Status: fleet.SourceDegraded, Error: "timed out", ObservedAt: at},
		},
	)
	if err != nil {
		t.Fatalf("NewCollection: %v", err)
	}

	var got kit.Machines
	wireDecode(t, wireJSON(t, coll), &got)

	if len(got.Items) != 1 || got.Items[0].Machine != "self" || !got.Items[0].Self {
		t.Fatalf("items = %+v", got.Items)
	}
	if got.Items[0].Status != string(fleet.SourceOK) {
		t.Errorf("machine status = %q, want %q", got.Items[0].Status, fleet.SourceOK)
	}
	if len(got.Sources) != 2 {
		t.Fatalf("sources = %+v (a []string copy would fail to decode here)", got.Sources)
	}
	if got.Sources[0].Status != string(fleet.SourceOK) || got.Sources[0].Count == nil || *got.Sources[0].Count != 1 {
		t.Errorf("source[0] = %+v", got.Sources[0])
	}
	if got.Sources[1].Status != string(fleet.SourceDegraded) || got.Sources[1].Error != "timed out" {
		t.Errorf("source[1] = %+v", got.Sources[1])
	}
	if got.Complete {
		t.Errorf("complete = true with a degraded source")
	}
}

// TestWireRuntimes checks the runtime rows the kit reads: a `status` of
// `available`, capabilities.sandbox as an object, sandboxUnavailable as a
// SENTENCE (not an object), and credentials[].account as an object.
func TestWireRuntimes(t *testing.T) {
	coll, err := fleet.NewCollection(
		[]fleet.RuntimeInfo{
			{
				Machine: "self",
				Runtime: "claude-code",
				Status:  fleet.RuntimeAvailable,
				Capabilities: fleet.DriverCapabilities{
					Sandbox: &fleet.SandboxSupport{
						Mechanism:    "macos-sandbox-exec",
						Network:      []fleet.SandboxNetwork{fleet.SandboxNetworkOpen, fleet.SandboxNetworkClosed},
						PackageCache: []fleet.PackageCacheMode{fleet.PackageCachePrivate},
					},
					Source: fleet.CapabilitiesObserved,
				},
				Credentials: []fleet.RuntimeCredential{{
					Provider: "openai",
					Kind:     fleet.CredentialSubscription,
					Source:   fleet.SourceEngineStore,
					State:    fleet.CredentialUsable,
					Account:  &fleet.RuntimeCredentialAccount{Email: "person@example.com"},
				}},
			},
			{
				Machine: "self",
				Runtime: "codex",
				Status:  fleet.RuntimeAvailable,
				Capabilities: fleet.DriverCapabilities{
					SandboxUnavailable: "seatbelt denies sandbox-exec",
					Source:             fleet.CapabilitiesObserved,
				},
			},
		},
		[]fleet.SourceStatus{{Machine: "self", Status: fleet.SourceOK}},
	)
	if err != nil {
		t.Fatalf("NewCollection: %v", err)
	}

	var got kit.Runtimes
	wireDecode(t, wireJSON(t, coll), &got)

	if len(got.Items) != 2 {
		t.Fatalf("items = %+v", got.Items)
	}
	if got.Items[0].Status != "available" {
		t.Errorf("status = %q, want available", got.Items[0].Status)
	}
	if got.Items[0].Capabilities.Sandbox.Mechanism != "macos-sandbox-exec" {
		t.Errorf("sandbox = %+v", got.Items[0].Capabilities.Sandbox)
	}
	sb := got.Items[0].Capabilities.Sandbox
	if !got.Items[0].Capabilities.SupportsNetwork(kit.SandboxNetworkOpen) ||
		!got.Items[0].Capabilities.SupportsNetwork(kit.SandboxNetworkClosed) {
		t.Errorf("sandbox network = %v", sb.Network)
	}
	if !got.Items[0].Capabilities.SupportsPackageCache(kit.PackageCachePrivate) {
		t.Errorf("sandbox packageCache = %v (a list decoded as an object would fail here)", sb.PackageCache)
	}
	if got.Items[1].Capabilities.SandboxUnavailable != "seatbelt denies sandbox-exec" {
		t.Errorf("sandboxUnavailable = %q (an object here would fail to decode)",
			got.Items[1].Capabilities.SandboxUnavailable)
	}
	cred := got.Items[0].Credentials
	if len(cred) != 1 {
		t.Fatalf("credentials = %+v", cred)
	}
	if cred[0].State != string(fleet.CredentialUsable) {
		t.Errorf("credential state = %q", cred[0].State)
	}
	if cred[0].Account == nil || cred[0].Account.Email != "person@example.com" {
		t.Errorf("credential account = %+v (a bare string copy would fail to decode)", cred[0].Account)
	}
}

// TestWireRuntimePostureAndSandboxPolicy checks the two fields #643 reads a
// runtime row for: `posture` (what it can enforce) and `sandboxPolicy` (the
// operator's rules as they reach it, each with an `appliesTo` object).
func TestWireRuntimePostureAndSandboxPolicy(t *testing.T) {
	coll, err := fleet.NewCollection(
		[]fleet.RuntimeInfo{{
			Machine: "self",
			Runtime: "claude-code",
			Status:  fleet.RuntimeAvailable,
			Capabilities: fleet.DriverCapabilities{
				Sandbox: &fleet.SandboxSupport{Mechanism: "macos-sandbox-exec"},
				Source:  fleet.CapabilitiesObserved,
			},
			Posture: &fleet.PostureSupport{
				Unattended:          true,
				Files:               true,
				Network:             []fleet.SandboxNetwork{fleet.SandboxNetworkOpen, fleet.SandboxNetworkClosed},
				IsolatedEnvironment: true,
				PackageCache:        []fleet.PackageCacheMode{fleet.PackageCachePrivate},
				PackageManagers:     []fleet.PackageManager{"npm"},
			},
			SandboxPolicy: []fleet.RuntimeSandboxPolicy{
				{
					Mode:      "required",
					Network:   fleet.SandboxNetworkClosed,
					AppliesTo: &fleet.RuntimePolicyScope{Agents: []string{"claude-code"}},
					ReadPaths: []fleet.AbsolutePath{"/w"},
					WritePaths: []fleet.AbsolutePath{
						"/w",
					},
					Enforceable: true,
				},
				{Mode: "default", Network: fleet.SandboxNetworkOpen, Enforceable: false},
			},
		}},
		[]fleet.SourceStatus{{Machine: "self", Status: fleet.SourceOK}},
	)
	if err != nil {
		t.Fatalf("NewCollection: %v", err)
	}

	var got kit.Runtimes
	wireDecode(t, wireJSON(t, coll), &got)
	if len(got.Items) != 1 {
		t.Fatalf("items = %+v", got.Items)
	}
	row := got.Items[0]
	if row.Posture == nil {
		t.Fatalf("posture is nil (an omitted object would read as unknown)")
	}
	if !row.Posture.Unattended || !row.Posture.Files || !row.Posture.IsolatedEnvironment {
		t.Errorf("posture = %+v", row.Posture)
	}
	if len(row.Posture.Network) != 2 || row.Posture.PackageCache[0] != "private" {
		t.Errorf("posture network/cache = %v/%v", row.Posture.Network, row.Posture.PackageCache)
	}
	if !row.Posture.UnattendedEnforceable() {
		t.Errorf("UnattendedEnforceable() = false on an unattended posture")
	}
	if len(row.SandboxPolicy) != 2 {
		t.Fatalf("sandboxPolicy = %+v", row.SandboxPolicy)
	}
	req := row.SandboxPolicy[0]
	if !req.SandboxRequired() || req.Mode != "required" || !req.Enforceable {
		t.Errorf("rule[0] = %+v", req)
	}
	if req.AppliesTo == nil || len(req.AppliesTo.Agents) != 1 {
		t.Errorf("rule[0] appliesTo = %+v (an object decoded as a list would fail here)", req.AppliesTo)
	}
	if len(req.WritePaths) != 1 || req.WritePaths[0] != "/w" || req.Network != "closed" {
		t.Errorf("rule[0] paths/network = %v/%q", req.WritePaths, req.Network)
	}
	// A scoped rule does not reach a plain create, so it is not the N-skip rule.
	if kit.UnscopedSandboxPolicy(row.SandboxPolicy) != nil {
		t.Errorf("a scoped rule was read as reaching every create")
	}
	// An unscoped required rule is the one that turns an N session's negatives
	// into skips.
	unscoped := []kit.RuntimeSandboxPolicy{{Mode: "required", Network: "closed", Enforceable: false}}
	if p := kit.UnscopedSandboxPolicy(unscoped); p == nil || p.Mode != "required" {
		t.Errorf("an unscoped required rule was not found: %+v", p)
	}
}

// TestWireSessionSandboxAndEnvironment checks the two reads a sandbox case
// makes about a RUNNING session: `state.sandbox` (the profile actually in force)
// and `environment.names` (variable NAMES, never values).
func TestWireSessionSandboxAndEnvironment(t *testing.T) {
	sess := fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "self", ID: "s1"},
		Runtime:    "claude-code",
		State: fleet.SessionState{
			Status:     fleet.StatusWorking,
			Confidence: fleet.ConfidenceObserved,
			Sandbox: &fleet.SandboxState{
				Mechanism:  "macos-sandbox-exec",
				Denies:     []fleet.SandboxDeny{fleet.SandboxDenyFiles, fleet.SandboxDenyUnixSockets},
				Network:    fleet.SandboxNetworkClosed,
				ReadPaths:  []fleet.AbsolutePath{"/w"},
				WritePaths: []fleet.AbsolutePath{"/w"},
				PackageCache: &fleet.SandboxPackageCacheState{
					Mode: fleet.PackageCachePrivate, Path: "/c", Managers: []fleet.PackageManager{"npm"},
				},
			},
		},
	}
	var got kit.Session
	wireDecode(t, wireJSON(t, sess), &got)
	if got.State.Sandbox == nil {
		t.Fatalf("state.sandbox is nil (an absent object would read as unconfined)")
	}
	if got.State.Sandbox.Mechanism != "macos-sandbox-exec" || got.State.Sandbox.Network != kit.SandboxNetworkClosed {
		t.Errorf("sandbox = %+v", got.State.Sandbox)
	}
	if !got.State.Sandbox.DeniesClass(kit.SandboxDenyFiles) {
		t.Errorf("denies = %v", got.State.Sandbox.Denies)
	}
	if got.State.Sandbox.PackageCache == nil || got.State.Sandbox.PackageCache.Mode != kit.PackageCachePrivate {
		t.Errorf("packageCache = %+v", got.State.Sandbox.PackageCache)
	}

	env := fleet.SessionEnvironment{
		Known:        true,
		Shell:        "/bin/zsh",
		Login:        true,
		Interactive:  false,
		Names:        []string{"PATH", "MUSTER_PACKAGE_CACHE"},
		Path:         []string{"/usr/bin", "/bin"},
		ServiceNames: []string{"MUSTER_SESSION_ID"},
		ServicePath:  []string{"/usr/bin"},
	}
	var gotEnv kit.Environment
	wireDecode(t, wireJSON(t, env), &gotEnv)
	if !gotEnv.Known || !gotEnv.HasName("MUSTER_PACKAGE_CACHE") {
		t.Errorf("environment = %+v", gotEnv)
	}
	if gotEnv.HasName("MUSTER_ABSENT") {
		t.Errorf("HasName found an unset variable")
	}
	if len(gotEnv.ServiceNames) != 1 || gotEnv.ServiceNames[0] != "MUSTER_SESSION_ID" {
		t.Errorf("service names = %v", gotEnv.ServiceNames)
	}
	if len(gotEnv.Path) != 2 || gotEnv.Path[0] != "/usr/bin" {
		t.Errorf("path = %v", gotEnv.Path)
	}
}

// TestWireRuntimeAvailable pins the availability predicate to the service's own
// words: what the kit calls usable must be exactly the service's `available`,
// and its `unavailable` must not be. The preflight's per-cell blocking reads
// this predicate, so a drift here would skip every healthy cell or run every
// absent one.
func TestWireRuntimeAvailable(t *testing.T) {
	if !kit.RuntimeAvailable(string(fleet.RuntimeAvailable)) {
		t.Errorf("kit.RuntimeAvailable(%q) = false, want true", fleet.RuntimeAvailable)
	}
	if kit.RuntimeAvailable(string(fleet.RuntimeUnavailable)) {
		t.Errorf("kit.RuntimeAvailable(%q) = true, want false", fleet.RuntimeUnavailable)
	}
	if !kit.RuntimeAvailable("") {
		t.Errorf("kit.RuntimeAvailable(%q) = false, want true (no status reported)", "")
	}
}

// TestWireSession checks the session object: an open prompt is an OBJECT with a
// question (not a bare string), and usage carries the token figures.
func TestWireSession(t *testing.T) {
	sess := fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "peer", ID: "s1", Name: "one"},
		Runtime:    "claude-code",
		Cwd:        "/home/person/work",
		Model:      "claude-sonnet",
		Labels:     map[string]string{"e2e-run": "r1"},
		State: fleet.SessionState{
			Status:        fleet.StatusWaitingInput,
			Confidence:    fleet.ConfidenceObserved,
			Prompt:        &fleet.SessionPrompt{Question: "Proceed?", Options: []string{"yes", "no"}},
			Usage:         &fleet.Usage{Input: new(int64(10)), Output: new(int64(20)), Source: fleet.ConfidenceObserved},
			MessagingTool: &fleet.MessagingTool{Available: true},
		},
	}

	var got kit.Session
	wireDecode(t, wireJSON(t, sess), &got)

	if got.Machine != "peer" || got.ID != "s1" || got.Name != "one" {
		t.Errorf("ref = %+v", got)
	}
	if got.State.Status != string(fleet.StatusWaitingInput) {
		t.Errorf("status = %q", got.State.Status)
	}
	if got.State.Prompt == nil {
		t.Fatalf("prompt is nil (a bare-string copy would fail to decode)")
	}
	if kit.PromptText(got.State.Prompt) != "Proceed?" {
		t.Errorf("prompt question = %q", kit.PromptText(got.State.Prompt))
	}
	if u := got.State.Usage; u.Input == nil || *u.Input != 10 || u.Output == nil || *u.Output != 20 {
		t.Errorf("usage = %+v", got.State.Usage)
	}
	if got.Labels["e2e-run"] != "r1" {
		t.Errorf("labels = %v", got.Labels)
	}
	if mt := got.State.MessagingTool; mt == nil || !mt.Available || mt.Reason != "" {
		t.Errorf("messagingTool = %+v", got.State.MessagingTool)
	}

	// A session the driver says has no tool carries the reason with it.
	var unavail kit.Session
	wireDecode(t, wireJSON(t, fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "peer", ID: "s2"},
		State: fleet.SessionState{Status: fleet.StatusIdle, Confidence: fleet.ConfidenceObserved,
			MessagingTool: &fleet.MessagingTool{Available: false, Reason: "the service has no session credentials"}},
	}), &unavail)
	if mt := unavail.State.MessagingTool; mt == nil || mt.Available || mt.Reason != "the service has no session credentials" {
		t.Errorf("unavailable messagingTool = %+v", unavail.State.MessagingTool)
	}
}

// TestWireTurns checks the assistant-turns page the reply wait reads.
func TestWireTurns(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	page := fleet.TurnsPage{
		Turns: []fleet.Turn{{At: at, Text: "the token"}},
		Next:  "c1",
	}

	var got kit.Turns
	wireDecode(t, wireJSON(t, page), &got)

	if len(got.Turns) != 1 || got.Turns[0].Text != "the token" {
		t.Fatalf("turns = %+v", got.Turns)
	}
	if got.Next != "c1" {
		t.Errorf("next = %q", got.Next)
	}
}

// TestWireRecord checks the record shape the reply fallback reads through
// kit.RecordHolds: a user entry and an assistant entry carrying the token.
func TestWireRecord(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	page := fleet.RecordPage{
		Messages: []fleet.RecordMessage{
			{At: at, Kind: fleet.RecordKindText, Role: fleet.RecordRoleUser, Text: "Reply with exactly: tok-9"},
			{At: at, Kind: fleet.RecordKindText, Role: fleet.RecordRoleAssistant, Text: "tok-9"},
		},
		Next:   "c2",
		Format: 1,
	}

	if !kit.RecordHolds(wireJSON(t, page), "tok-9") {
		t.Fatalf("RecordHolds could not see the token in the service's record page")
	}
	// A page carrying the token only as the input must not pass: the reply is
	// the claim.
	only := fleet.RecordPage{Messages: []fleet.RecordMessage{
		{At: at, Kind: fleet.RecordKindText, Role: fleet.RecordRoleUser, Text: "tok-9"},
	}}
	if kit.RecordHolds(wireJSON(t, only), "tok-9") {
		t.Fatalf("RecordHolds passed on an input alone")
	}
}

// TestWireReceipt checks the send receipt: the delivery is a nested object with
// a route, and its absence (an early refusal) decodes as the kit's zero value
// rather than failing.
func TestWireReceipt(t *testing.T) {
	submitted := fleet.DeliveryReceipt{
		Outcome:  fleet.OutcomeSubmitted,
		Delivery: &fleet.DeliveryPath{Route: fleet.RouteTerminal},
	}
	var got kit.Receipt
	wireDecode(t, wireJSON(t, submitted), &got)
	if got.Outcome != string(fleet.OutcomeSubmitted) {
		t.Errorf("outcome = %q", got.Outcome)
	}
	if got.Delivery.Route != string(fleet.RouteTerminal) {
		t.Errorf("delivery route = %q", got.Delivery.Route)
	}

	refused := fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "session is busy"}
	got = kit.Receipt{}
	wireDecode(t, wireJSON(t, refused), &got)
	if got.Outcome != string(fleet.OutcomeRefused) || got.Reason != "session is busy" {
		t.Errorf("refusal = %+v", got)
	}
	if got.Delivery.Route != "" {
		t.Errorf("a refusal with no delivery decoded a route %q", got.Delivery.Route)
	}
}

// receiptFieldNames is the documented set of a receipt's top-level fields
// (delivery.go, api-http.md). receiptShape (cross_test.go) fails a runtime that
// answers /input with any other. It is a hand-written copy, like the kit's
// shapes, and lives here so the ordinary suite can check it.
var receiptFieldNames = map[string]bool{
	"outcome":    true,
	"reason":     true,
	"delivery":   true,
	"sessionIds": true,
	"holdId":     true,
	"limited":    true,
	"reply":      true,
	// Between two machines only (muster #739): the owner's note to the
	// sending machine, taken off before a caller is answered.
	"message": true,
}

// TestWireReceiptFields holds receiptFieldNames to the fields a DeliveryReceipt
// serialises: a new or renamed one fails here, not on a live run.
func TestWireReceiptFields(t *testing.T) {
	serialised := map[string]bool{}
	typ := reflect.TypeOf(fleet.DeliveryReceipt{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		tag := f.Tag.Get("json")
		if !f.IsExported() || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		serialised[name] = true
		if !receiptFieldNames[name] {
			t.Errorf("DeliveryReceipt serialises %q, which receiptFieldNames lacks", name)
		}
	}
	for name := range receiptFieldNames {
		if !serialised[name] {
			t.Errorf("receiptFieldNames has %q, which DeliveryReceipt does not serialise", name)
		}
	}
}

// TestWireWhoami checks the grant report the preflight reads.
func TestWireWhoami(t *testing.T) {
	yes := true
	rep := fleet.GrantReport{
		Principal: "caller",
		Machine:   "self",
		Grants:    []string{"read", "send"},
		Source:    fleet.CapabilitiesObserved,
		Scope:     "fleet",
		ListsYou:  &yes,
	}

	var got kit.Whoami
	wireDecode(t, wireJSON(t, rep), &got)

	if got.Principal != "caller" || got.Machine != "self" {
		t.Fatalf("whoami = %+v", got)
	}
	if len(got.Grants) != 2 || got.Grants[0] != "read" {
		t.Errorf("grants = %v", got.Grants)
	}
	if got.Source != string(fleet.CapabilitiesObserved) || got.Scope != "fleet" {
		t.Errorf("source/scope = %q/%q", got.Source, got.Scope)
	}
	if got.ListsYou == nil || !*got.ListsYou {
		t.Errorf("listsYou = %v", got.ListsYou)
	}
}

// TestWirePostureDryRun checks the dry-run envelope and its rows, including the
// mapping object.
func TestWirePostureDryRun(t *testing.T) {
	body := struct {
		Runtimes []service.PostureDryRunRow `json:"runtimes"`
	}{
		Runtimes: []service.PostureDryRunRow{
			{Machine: "self", Runtime: "claude-code", Enforceable: true, Known: true},
			{
				Machine: "self", Runtime: "codex", Enforceable: true, Known: true,
				Reason:  "sandbox",
				Mapping: &fleet.PostureMapping{PermissionMode: "bypass", IsolateEnvironment: true},
			},
		},
	}

	var got kit.PostureDryRun
	wireDecode(t, wireJSON(t, body), &got)

	if len(got.Runtimes) != 2 {
		t.Fatalf("runtimes = %+v", got.Runtimes)
	}
	if got.Runtimes[0].Machine != "self" || !got.Runtimes[0].Enforceable || !got.Runtimes[0].Known {
		t.Errorf("row[0] = %+v", got.Runtimes[0])
	}
	if got.Runtimes[1].Mapping == nil || got.Runtimes[1].Mapping["permissionMode"] != "bypass" {
		t.Errorf("row[1] mapping = %+v", got.Runtimes[1].Mapping)
	}
}

// TestWireErrorEnvelope checks the error body the kit reads for a kind and a
// reason.
func TestWireErrorEnvelope(t *testing.T) {
	env := fleet.ErrorEnvelope{Error: fleet.Error{
		Kind:      fleet.ErrorUnauthorized,
		Message:   "credential holds no send here",
		Machine:   "peer",
		Retryable: false,
	}}

	raw := wireJSON(t, env)
	if kind := kit.ErrorKind(raw); kind != string(fleet.ErrorUnauthorized) {
		t.Errorf("kind = %q, want %q", kind, fleet.ErrorUnauthorized)
	}
	if reason := kit.ErrorReason(raw); reason != "credential holds no send here" {
		t.Errorf("reason = %q", reason)
	}
	// The machine-readable reason a sandbox refusal is judged by, not the prose.
	refusal := fleet.ErrorEnvelope{Error: fleet.Error{
		Kind:   fleet.ErrorUnsupported,
		Reason: string(fleet.ReasonSandboxRequired),
	}}
	refusalRaw := wireJSON(t, refusal)
	if code := kit.ErrorReasonCode(refusalRaw); code != string(fleet.ReasonSandboxRequired) {
		t.Errorf("reason code = %q, want %q", code, fleet.ReasonSandboxRequired)
	}
	if kind := kit.ErrorKind(refusalRaw); kind != string(fleet.ErrorUnsupported) {
		t.Errorf("refusal kind = %q, want %q", kind, fleet.ErrorUnsupported)
	}
}

// TestWireHealth reads the service's REAL health answer through the kit: the
// body is built by hand in the handler, so no exported type stands for it. The
// cursor is a number, and a kit that read it as a string failed every live run
// at P1.
func TestWireHealth(t *testing.T) {
	srv := httptest.NewServer(service.NewMux(service.New("self"), service.Config{Token: "wire-token"}))
	defer srv.Close()
	resp, err := kit.NewClient(srv.URL, "wire-token", 0).Get(t.Context(), "/v1/health")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("health: status %d: %s", resp.Status, resp.Body)
	}
	var got kit.Health
	wireDecode(t, resp.Body, &got)
	if got.Epoch == "" {
		t.Errorf("health carries no epoch: %s", resp.Body)
	}
	if _, err := time.Parse(time.RFC3339Nano, got.StartedAt); err != nil {
		t.Errorf("startedAt = %q: %v", got.StartedAt, err)
	}
}

// TestWireDisruptive pins the shapes the disruptive tier reads and sends: a
// turn's end, the revive capability, the revive body and a relayed frame.
func TestWireDisruptive(t *testing.T) {
	var state kit.State
	wireDecode(t, wireJSON(t, fleet.SessionState{
		Status:     fleet.StatusIdle,
		Confidence: fleet.ConfidenceObserved,
		LastTurn:   &fleet.TurnEnd{Outcome: "interrupted", Reason: "the service restarted"},
	}), &state)
	if state.LastTurn == nil || state.LastTurn.Outcome != "interrupted" {
		t.Errorf("lastTurn = %+v", state.LastTurn)
	}

	yes := true
	var caps kit.Capabilities
	wireDecode(t, wireJSON(t, fleet.DriverCapabilities{Revives: &yes, Source: fleet.CapabilitiesObserved}), &caps)
	if caps.Revives == nil || !*caps.Revives {
		t.Errorf("revives = %v", caps.Revives)
	}

	// The revive route refuses a field it does not define, so the body the kit
	// builds must decode strictly into the service's request.
	var body fleet.ReviveRequest
	dec := json.NewDecoder(bytes.NewReader(wireJSON(t, map[string]any{"env": map[string]string{"A": "1"}})))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Env["A"] != "1" {
		t.Errorf("revive body: %+v, %v", body, err)
	}
	if string(fleet.ReasonNotRevivable) != "not-revivable" || string(fleet.ReasonReconciling) != "reconciling" {
		t.Errorf("reason codes changed: %q, %q", fleet.ReasonNotRevivable, fleet.ReasonReconciling)
	}

	var frame kit.Frame
	wireDecode(t, wireJSON(t, fleet.Event{
		Cursor: 4, Epoch: "entry", Machine: "peer", Kind: fleet.EventControlResync,
		Payload: fleet.ControlResyncPayload{Reason: fleet.ResyncFeedGap},
		Origin:  &fleet.EventOrigin{Cursor: 9, Epoch: "peer-epoch"},
	}), &frame)
	if frame.Origin == nil || frame.Origin.Cursor != 9 || frame.Origin.Epoch != "peer-epoch" {
		t.Errorf("origin = %+v", frame.Origin)
	}
	if frame.Kind != kit.FrameControlResync || frame.ResyncReason() != kit.ResyncFeedGap {
		t.Errorf("frame = %+v", frame)
	}
	if string(fleet.ResyncCursorExpired) != kit.ResyncCursorExpired ||
		string(fleet.EventSessionState) != kit.FrameSessionState ||
		string(fleet.SourceUnreachable) != kit.SourceUnreachable || string(fleet.SourceDegraded) != kit.SourceDegraded {
		t.Errorf("the feed's words changed")
	}
	var status kit.Frame
	wireDecode(t, wireJSON(t, fleet.Event{
		Kind: fleet.EventSourceStatus, Payload: fleet.SourceStatus{Status: fleet.SourceUnreachable},
	}), &status)
	if status.SourceState() != kit.SourceUnreachable {
		t.Errorf("source status = %q", status.SourceState())
	}
}

// TestWireSeats holds the kit's copy of the accounts answer, the pins and the
// refusal codes to the service's own types.
func TestWireSeats(t *testing.T) {
	raw := wireJSON(t, fleet.RuntimeAccounts{Machine: "self", Runtime: "codex", Accounts: []fleet.RuntimeAccount{{
		ID: "a", Provider: "openai", State: "ok", Default: true,
		Sessions: new(1), Seats: new(3), SeatsFree: new(0), SeatsSignInRequired: new(1),
		PlanLimits: &fleet.PlanLimits{Available: true, Windows: []fleet.PlanWindow{{Window: "5h", UsedPercent: 12.5}}},
	}}})
	var got kit.Accounts
	wireDecode(t, raw, &got)
	acc, ok := got.Default()
	if !ok || acc.SeatsFree == nil || *acc.SeatsFree != 0 || acc.Seats == nil || *acc.Seats != 3 ||
		acc.SeatsSignInRequired == nil || *acc.SeatsSignInRequired != 1 {
		t.Fatalf("account = %+v", acc)
	}
	if acc.PlanLimits == nil || !acc.PlanLimits.Available || len(acc.PlanLimits.Windows) != 1 ||
		acc.PlanLimits.Windows[0].Window != "5h" || acc.PlanLimits.Windows[0].ResetsAt == "" {
		t.Errorf("planLimits = %+v", acc.PlanLimits)
	}
	if kit.ReasonNoFreeSeat != fleet.ReasonNoFreeSeat || kit.ReasonSignInRequired != fleet.ReasonSignInRequired {
		t.Error("a refusal code differs from the service's")
	}

	yes := true
	var sess kit.Session
	wireDecode(t, wireJSON(t, fleet.Session{State: fleet.SessionState{Status: fleet.StatusIdle, Confidence: fleet.ConfidenceObserved}, Pins: &fleet.PinOutcome{
		Model: &fleet.PinResult{Requested: "m", Applied: "m", Honoured: &yes, Source: fleet.PinObserved, Evidence: "named"},
	}}), &sess)
	if err := kit.PinHonoured(&sess, "model", "m"); err != nil {
		t.Errorf("pins: %v", err)
	}
}

// TestWireRecordToolAndNonce holds the parts of the record and of a prompt the
// added cells read.
func TestWireRecordToolAndNonce(t *testing.T) {
	var got struct {
		Messages []kit.Entry `json:"messages"`
	}
	wireDecode(t, wireJSON(t, fleet.RecordPage{Messages: []fleet.RecordMessage{
		{Kind: fleet.RecordKindText, Role: fleet.RecordRoleUser, Text: "say N1"},
		{Kind: fleet.RecordKindTool, Role: fleet.RecordRoleAssistant,
			Tool: &fleet.RecordTool{ID: "1", Name: "shell", Result: "m=v", Status: fleet.RecordToolCompleted}},
	}}), &got)
	if err := kit.ExactlyOnce(got.Messages, "N1"); err != nil {
		t.Error(err)
	}
	if v, ok := kit.Marked(got.Messages, "m"); !ok || v != "v" {
		t.Errorf("marked = %q %v", v, ok)
	}

	var state kit.State
	wireDecode(t, wireJSON(t, fleet.SessionState{Status: fleet.StatusWaitingInput, Confidence: fleet.ConfidenceObserved, Prompt: &fleet.SessionPrompt{Options: []string{"Refuse", "Allow"}, Nonce: "n"}}), &state)
	if state.Prompt == nil || state.Prompt.Nonce != "n" || len(state.Prompt.Options) != 2 {
		t.Errorf("prompt = %+v", state.Prompt)
	}
}
