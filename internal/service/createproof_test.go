package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/state"
)

// muster #743. A create's initial prompt carries a signed human proof exactly as
// an input does: the same checks, in the same order, judged with verb "create"
// and target the create's Idempotency-Key. A missing or invalid proof never
// fails the create — it only decides whether the audit record reads as the
// user's own turn — and the two verbs can never stand in for each other.

// createProofDriver accepts every create and remembers what the service handed
// it, so a test can read the Request (including HumanProof, the field a relayed
// create forwards the header on) and the spec that actually reached delivery.
type createProofDriver struct {
	stub.Driver
	mu     sync.Mutex
	reqs   []fleet.Request
	specs  []fleet.SessionSpec
	keys   []string
	prompt *fleet.PromptDelivery
	n      int
}

func (d *createProofDriver) Create(_ context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	d.reqs = append(d.reqs, req)
	d.specs = append(d.specs, spec)
	d.keys = append(d.keys, key)
	sess := fleet.Session{
		SessionRef: fleet.SessionRef{Machine: spec.Machine, ID: fmt.Sprintf("created-%d", d.n), Name: spec.Name},
		Cwd:        spec.Cwd,
	}
	// A session's state is knowable the moment it is asked for. State is set
	// here rather than left to the handler's fallback so the fixture never
	// depends on stub.Driver.State (which answers ErrUnsupported).
	sess.State = fleet.ObservedState(fleet.StatusIdle, "createProof fixture", nil)
	if spec.Prompt != "" {
		// A prompt was carried: give it the ordinary asynchronous answer, so a
		// create's "pending" outcome is exercised. A test may override it.
		if d.prompt != nil {
			sess.PromptDelivery = d.prompt
		} else {
			sess.PromptDelivery = fleet.PromptPending(fleet.WaitingStarting, "the composer has not painted yet")
		}
	}
	return sess, nil
}

func (d *createProofDriver) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.reqs)
}

func (d *createProofDriver) lastReq(t *testing.T) fleet.Request {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.reqs) == 0 {
		t.Fatal("the driver was never asked to create")
	}
	return d.reqs[len(d.reqs)-1]
}

func (d *createProofDriver) lastSpec(t *testing.T) fleet.SessionSpec {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.specs) == 0 {
		t.Fatal("the driver was never asked to create")
	}
	return d.specs[len(d.specs)-1]
}

// replayCreateDriver is a driver with the Idempotency-Key memory the real ones
// have, which createProofDriver deliberately lacks: the first create for a key
// starts a session and records the prompt it was handed; a repeat of a completed
// key returns that SAME session with Replayed set and delivers nothing. This is
// what makes the difference visible — the handler must judge what this call
// actually delivered against the driver's answer, not against the key.
//
// failAfterDelivery makes a first create hand the prompt over and then fail (a
// runtime that "may still arrive", opencode ops.go:441); the key is still
// remembered, so a retry replays it. forget makes the next call for a key treat
// it as never seen (a key memory that lapsed — a TTL or a restart, finding 4).
type replayCreateDriver struct {
	stub.Driver
	mu        sync.Mutex
	byKey     map[string]fleet.Session
	delivered []replayedDelivery
	created   []string
	reqs      []fleet.Request
	calls     int
	n         int

	failAfterDelivery map[string]bool
	failOnce          map[string]bool
	forget            map[string]bool
	// ended makes a replay of the key answer what the terminal runtime
	// answers once the recorded session is gone: 409, nothing handed over.
	ended map[string]bool
	// names makes a replay say whose prompt the session was handed, as the real
	// drivers do (muster #751); delivery holds that call's id per key.
	names    bool
	delivery map[string]string
	entered  chan string
	hold     chan struct{}
}

type replayedDelivery struct {
	key, session, text string
}

func newReplayCreateDriver() *replayCreateDriver {
	return &replayCreateDriver{
		byKey:             map[string]fleet.Session{},
		failAfterDelivery: map[string]bool{},
		failOnce:          map[string]bool{},
		forget:            map[string]bool{},
		ended:             map[string]bool{},
		delivery:          map[string]string{},
	}
}

func (d *replayCreateDriver) Create(_ context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	d.reqs = append(d.reqs, req)
	if d.forget[key] {
		delete(d.forget, key)
		delete(d.byKey, key)
	}
	// failOnce fails THIS create before it can store or replay the key, so a
	// later retry gets no replay (the failure 4b covers: a failed retry of a
	// finished key). Unlike failAfterDelivery the key is not remembered.
	if d.failOnce[key] {
		delete(d.failOnce, key)
		return fleet.Session{}, fmt.Errorf("create: the runtime refused to start")
	}
	// entered/hold let a test observe the audit while a create is in flight:
	// entered is signalled non-blockingly, then the create waits for hold.
	if d.hold != nil {
		if d.entered != nil {
			select {
			case d.entered <- key:
			default:
			}
		}
		hold := d.hold
		d.mu.Unlock()
		<-hold
		d.mu.Lock()
	}
	if sess, ok := d.byKey[key]; ok {
		if d.ended[key] {
			return fleet.Session{}, &fleet.Error{
				Kind: fleet.ErrorConflict, Reason: fleet.ReasonReplayOfEndedSession,
				Message: "create: the key's session is no longer present", Machine: spec.Machine,
			}
		}
		sess.Replayed = true
		if d.names {
			sess.DeliveredBy = d.delivery[key]
		}
		return sess, nil
	}
	d.n++
	id := fmt.Sprintf("rsess-%d", d.n)
	sess := fleet.Session{
		SessionRef: fleet.SessionRef{Machine: spec.Machine, ID: id, Name: spec.Name},
		Cwd:        spec.Cwd,
	}
	sess.State = fleet.ObservedState(fleet.StatusIdle, "replayCreate fixture", nil)
	if spec.Prompt != "" {
		d.delivered = append(d.delivered, replayedDelivery{key: key, session: id, text: spec.Prompt})
		d.delivery[key] = req.DeliveryID
		sess.PromptDelivery = fleet.PromptPending(fleet.WaitingStarting, "the composer has not painted yet")
	}
	d.created = append(d.created, id)
	// The key is stored BEFORE any error: a create that fails after delivery is
	// still replayed by a retry (opencode ops.go:432).
	d.byKey[key] = sess
	if d.failAfterDelivery[key] {
		delete(d.failAfterDelivery, key)
		return fleet.Session{}, fmt.Errorf("create: session %s was started but its opening prompt may still arrive", id)
	}
	return sess, nil
}

// findings is the person's-own-turn finding (muster #951) each create reached
// the driver with, in order.
func (d *replayCreateDriver) findings() []bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]bool, len(d.reqs))
	for i, r := range d.reqs {
		out[i] = r.HumanRelay
	}
	return out
}

// callCount is how many times the driver's Create was asked.
func (d *replayCreateDriver) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func (d *replayCreateDriver) deliveredPrompts() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.delivered))
	for i, v := range d.delivered {
		out[i] = v.text
	}
	return out
}

// createProofServerUsing is createProofServer with a caller-supplied driver, for
// the tests that need the real replays replayCreateDriver models.
func createProofServerUsing(t *testing.T, iss *proofIssuer, d *replayCreateDriver) *httptest.Server {
	t.Helper()
	svc := New("owner")
	if iss != nil {
		keys := filepath.Join(t.TempDir(), "keys.json")
		iss.keyList(t, keys)
		svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	return srv
}

// createProofServerDurable is createProofServerUsing with a state directory, so
// the input-audit log is on disk and a test can read what was committed before a
// driver was asked to do anything.
func createProofServerDurable(t *testing.T, iss *proofIssuer, d *replayCreateDriver) (*httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("owner", st)
	if err != nil {
		t.Fatal(err)
	}
	if iss != nil {
		keys := filepath.Join(t.TempDir(), "keys.json")
		iss.keyList(t, keys)
		svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { svc.Close() })
	return srv, dir
}

// loggedRecords reads the on-disk input-audit log, folding each id to its last
// line (the final phase over the pending) and taking out what a drop line
// removes, so a test sees exactly what a restart would adopt.
func loggedRecords(t *testing.T, dir string) []InputRecord {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, inputAuditFile))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	last := map[string]InputRecord{}
	var order []string
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var l inputAuditLine
		if err := json.Unmarshal(line, &l); err != nil {
			t.Fatalf("audit line %q: %v", line, err)
		}
		if l.Drop != "" {
			delete(last, l.Drop)
			order = slices.DeleteFunc(order, func(id string) bool { return id == l.Drop })
		}
		if l.Rec == nil {
			continue
		}
		if _, seen := last[l.Rec.ID]; !seen {
			order = append(order, l.Rec.ID)
		}
		last[l.Rec.ID] = *l.Rec
	}
	out := make([]InputRecord, 0, len(order))
	for _, id := range order {
		out = append(out, last[id])
	}
	return out
}

// createProofServer is an owning machine with a local "stub" driver and a
// principal table: a creator that may start sessions and an auditor that may
// read the log. iss nil means no trusted key list — a proof then verifies
// nothing, as on a machine that was never configured.
func createProofServer(t *testing.T, iss *proofIssuer) (*httptest.Server, *createProofDriver) {
	t.Helper()
	svc := New("owner")
	if iss != nil {
		keys := filepath.Join(t.TempDir(), "keys.json")
		iss.keyList(t, keys)
		svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	}
	d := &createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	return srv, d
}

// postCreateProof POSTs a create and returns the status, the decoded Session
// (only on 201) and the raw body.
func postCreateProof(t *testing.T, srv *httptest.Server, machine, token, key string, headers map[string]string, body map[string]any) (int, fleet.Session, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/"+machine+"/sessions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	var sess fleet.Session
	if resp.StatusCode == http.StatusCreated {
		if err := json.Unmarshal(rawResp, &sess); err != nil {
			t.Fatalf("create body %s: %v", rawResp, err)
		}
	}
	return resp.StatusCode, sess, string(rawResp)
}

// tryCreateProof is postCreateProof without t.Fatal, for the tests that issue a
// create from another goroutine (t.Fatal must not be called off the test's).
func tryCreateProof(srv *httptest.Server, machine, token, key string, headers map[string]string, body map[string]any) (int, string, error) {
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/"+machine+"/sessions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(rawResp), nil
}

func mustCreated(t *testing.T, status int, raw string) {
	t.Helper()
	if status != http.StatusCreated {
		t.Fatalf("create status = %d, want 201: %s", status, raw)
	}
}

// createRecordFor returns the one create record for prompt on machine, found by
// the hash of the text exactly as an input's is.
func createRecordFor(t *testing.T, srv *httptest.Server, machine, token, prompt string) InputRecord {
	t.Helper()
	_, page := getAudit(t, srv, machine, token, "sha256="+textSHA256(prompt))
	if len(page.Records) != 1 {
		t.Fatalf("records for prompt %q on %s = %+v", prompt, machine, page.Records)
	}
	return page.Records[0]
}

// recordsForPrompt returns every create record whose text hashes to prompt's,
// for the tests that must distinguish "exactly one" from "two records".
func recordsForPrompt(t *testing.T, srv *httptest.Server, machine, token, prompt string) []InputRecord {
	t.Helper()
	_, page := getAudit(t, srv, machine, token, "sha256="+textSHA256(prompt))
	return page.Records
}

func createPromptBody(prompt string) map[string]any {
	return map[string]any{"cwd": "/tmp", "name": "s1", "prompt": prompt}
}

// A valid create-verb proof makes the initial prompt the user's own turn: the
// driver receives it, this machine judged the proof (it did not forward its own
// audience), and the record reads "proof".
func TestCreateProof_AValidProofMakesThePromptTheUsersOwnTurn(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := createProofServer(t, iss)
	prompt := "start on the parser"
	proof := iss.mint(t, proofFor{aud: "owner", target: "create-key-1", verb: "create", text: prompt, id: "cp-1"})

	status, sess, raw := postCreateProof(t, srv, "owner", "creator-token", "create-key-1", proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	if got := d.lastSpec(t); got.Prompt != prompt {
		t.Errorf("driver prompt = %q, want %q", got.Prompt, prompt)
	}
	if got := d.lastReq(t); got.HumanProof != "" {
		t.Errorf("a local create forwarded its own proof (%q): the owner judges it here", got.HumanProof)
	}

	r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
	if !r.HumanRelay || r.Via != inputViaProof || r.Person != "boss" || r.Issuer != iss.fp || r.ProofRefused != "" {
		t.Errorf("record = %+v, want a proven turn", r)
	}
	if r.Direction != "local" || r.Machine != "owner" || r.Session != sess.ID {
		t.Errorf("record = %+v, want a local record for %s", r, sess.ID)
	}
	if r.Principal != "creator" || r.SHA256 != textSHA256(prompt) || r.Bytes != len(prompt) {
		t.Errorf("record = %+v, want the principal, hash and length of the prompt", r)
	}
	if r.Outcome != inputOutcomePending {
		t.Errorf("outcome = %q, want %q for an async prompt", r.Outcome, inputOutcomePending)
	}
}

// The verb binds the proof: an input's proof cannot make a create a person's
// own turn, and a create's proof cannot make an input one. Both are refused with
// CodeVerbMismatch (the target is deliberately correct, so the verb is what the
// check fails on).
func TestCreateProof_TheTwoVerbsNeverStandInForEachOther(t *testing.T) {
	// An input-verb proof on a create: target is the key (so target matches),
	// verb is "input" (so the verb is the check that fails).
	iss := newProofIssuer(t)
	srv, _ := createProofServer(t, iss)
	prompt := "a create prompt"
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-input-verb", verb: "input", text: prompt, id: "xv-1"})
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-input-verb", proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)
	if r := createRecordFor(t, srv, "owner", "auditor-token", prompt); r.HumanRelay || r.Via != "" || r.ProofRefused != humanproof.CodeVerbMismatch {
		t.Errorf("a create accepted an input's proof: record = %+v", r)
	}

	// A create-verb proof on an input: target is the session id (so target
	// matches), verb is "create".
	iss2 := newProofIssuer(t)
	psrv, pd := proofServer(t, iss2)
	text := "an input"
	proof2 := iss2.mint(t, proofFor{aud: "owner", target: "s1", verb: "create", text: text, id: "xv-2"})
	mustOK(t, postInput(t, psrv, "viewer-token", proofHeader(proof2), map[string]any{"text": text}))
	if got := pd.last(t); got.HumanRelay {
		t.Error("an input accepted a create's proof")
	}
	if r := recordFor(t, psrv, text); r.HumanRelay || r.Via != "" || r.ProofRefused != humanproof.CodeVerbMismatch {
		t.Errorf("an input accepted a create's proof: record = %+v", r)
	}
}

// Every way a proof can be wrong still creates the session, delivers the prompt
// untouched, and records the code. Nothing is dropped and the caller is never
// told which check failed. Each sub-case uses its own key and prompt, so no two
// share the deterministic record id and every proof is actually judged.
func TestCreateProof_AnythingWrongIsStillCreatedWithTheCodeRecorded(t *testing.T) {
	iss := newProofIssuer(t)
	other := newProofIssuer(t)
	now := time.Now()
	cases := []struct {
		name  string
		proof func(key, text string) string
		code  string
	}{
		{"another key", func(key, text string) string {
			return iss.mint(t, proofFor{aud: "owner", target: "not-" + key, verb: "create", text: text, id: "w1"})
		}, humanproof.CodeTargetMismatch},
		{"another machine", func(key, text string) string {
			return iss.mint(t, proofFor{aud: "elsewhere", target: key, verb: "create", text: text, id: "w2"})
		}, humanproof.CodeAudienceMismatch},
		{"another text", func(key, text string) string {
			return iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: text + "!", id: "w3"})
		}, humanproof.CodeBodyMismatch},
		{"expired", func(key, text string) string {
			return iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: text, id: "w4",
				iat: now.Add(-3 * time.Minute), exp: now.Add(-2 * time.Minute)})
		}, humanproof.CodeExpired},
		{"an unlisted key", func(key, text string) string {
			return other.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: text, id: "w5"})
		}, humanproof.CodeIssuerUnknown},
		{"not a proof", func(string, string) string { return "not-a-proof" }, humanproof.CodeMalformed},
	}
	srv, d := createProofServer(t, iss)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt := "text for " + tc.name
			key := "key-" + tc.name
			status, _, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(tc.proof(key, prompt)), createPromptBody(prompt))
			mustCreated(t, status, raw)
			if got := d.lastSpec(t); got.Prompt != prompt {
				t.Errorf("driver prompt = %q, want %q: a wrong proof must not change delivery", got.Prompt, prompt)
			}
			r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
			if r.HumanRelay || r.Via != "" || r.ProofRefused != tc.code {
				t.Errorf("record = %+v, want proofRefused %s", r, tc.code)
			}
		})
	}
}

// A create with no proof at all: a record with none of the proof fields, as an
// input without one.
func TestCreateProof_NoProofRecordsNoProofFields(t *testing.T) {
	srv, _ := createProofServer(t, newProofIssuer(t))
	prompt := "just a prompt"
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "plain-key", nil, createPromptBody(prompt))
	mustCreated(t, status, raw)
	r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
	if r.HumanRelay || r.Via != "" || r.ProofRefused != "" || r.Person != "" || r.Issuer != "" {
		t.Errorf("record = %+v, want no proof fields", r)
	}
}

// A create with no prompt is not an audited delivery: it writes no record at all.
func TestCreateProof_ACreateWithNoPromptWritesNoRecord(t *testing.T) {
	srv, d := createProofServer(t, nil)
	status, sess, raw := postCreateProof(t, srv, "owner", "creator-token", "noprompt-key", nil,
		map[string]any{"cwd": "/tmp", "name": "s1"})
	mustCreated(t, status, raw)
	if d.calls() != 1 {
		t.Fatalf("driver calls = %d, want 1", d.calls())
	}
	_, page := getAudit(t, srv, "owner", "auditor-token", "session="+sess.ID)
	if len(page.Records) != 0 {
		t.Errorf("a create with no prompt wrote records: %+v", page.Records)
	}
}

// A replay of the same create writes no second record and spends no second
// proof. The retry is judged, answered "replayed" (the id is spent) and takes
// the first use's decision; the driver — still consulted, the Idempotency-Key is the caller's to it —
// answers with the same session and Replayed set, so nothing new is handed over
// and nothing new is recorded.
func TestCreateProof_AReplayedCreateWritesOneRecord(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "only once"
	key := "replay-key"
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "replay-1"})

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	if d.callCount() != 2 {
		t.Fatalf("driver calls = %d, want 2: the audit replay must not have skipped the create", d.callCount())
	}
	if got := d.deliveredPrompts(); len(got) != 1 || got[0] != prompt {
		t.Fatalf("driver delivered %q, want the prompt exactly once: a replay hands over nothing", got)
	}
	_, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(prompt))
	if len(page.Records) != 1 {
		t.Fatalf("records = %+v, want exactly one", page.Records)
	}
	// Had the replay judged the proof again, the second Verify would have refused
	// it as replayed; the record must still read as the valid first use.
	if r := page.Records[0]; !r.HumanRelay || r.Via != inputViaProof || r.ProofRefused != "" {
		t.Errorf("record = %+v, want the first, valid use kept", r)
	}
}

// A create that fails after the driver has taken the prompt still leaves an
// honest record: the text was delivered (the driver says so), the outcome is
// "error", no session is claimed, and the caller is told the create failed. The
// pending record is written and synced before the delivery and settled on the
// answer, so a crash between the two cannot erase it.
func TestCreateProof_ACreateThatFailsAfterDeliveryLeavesARecord(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failAfterDelivery["fail-key"] = true
	srv := createProofServerUsing(t, iss, d)
	prompt := "handed over then refused"
	proof := iss.mint(t, proofFor{aud: "owner", target: "fail-key", verb: "create", text: prompt, id: "fail-1"})

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "fail-key", proofHeader(proof), createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("create status = %d, want 400: %s", status, raw)
	}
	if got := d.deliveredPrompts(); len(got) != 1 || got[0] != prompt {
		t.Fatalf("driver delivered %q, want %q: the fixture must fail after delivery", got, prompt)
	}
	r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
	if r.Outcome != inputOutcomeError || r.Session != "" {
		t.Errorf("record = %+v, want outcome %q and no session", r, inputOutcomeError)
	}
	if !r.HumanRelay || r.Via != inputViaProof || r.ProofRefused != "" {
		t.Errorf("record = %+v, want the valid proof kept beside the error", r)
	}
}

// A create that failed after it may have delivered keeps its own record: its own
// judged proof, outcome "error", no session id. An exact retry that replays the
// session hands nothing over, so it neither completes that record nor adds one.
func TestCreateProof_AReplayLeavesTheFailedCreatesRecordAsItWas(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failAfterDelivery["key-r"] = true
	srv := createProofServerUsing(t, iss, d)
	prompt := "spent once"
	key := "key-r"
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "r-1"})

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	_, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(prompt))
	if len(page.Records) != 1 {
		t.Fatalf("records = %+v, want exactly one", page.Records)
	}
	r := page.Records[0]
	if !r.HumanRelay || r.Via != inputViaProof || r.Person != "boss" || r.ProofRefused != "" {
		t.Errorf("record = %+v, want the first call's own judged proof", r)
	}
	if r.Session != "" || r.Outcome != inputOutcomeError {
		t.Errorf("record = %+v, want outcome error and no session", r)
	}
}

// The failed first attempt for a key leaves an undelivered record; a retry that
// the driver does NOT replay (its key memory lapsed) is a NEW delivery, and it
// keeps its own record naming the session it actually started. Here the first
// attempt fails before the driver can remember anything, and there is no proof
// either.
func TestCreateProof_ARetryThatWasNotReplayedRecordsTheNewDelivery(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failOnce["key-n"] = true
	srv := createProofServerUsing(t, iss, d)
	prompt := "delivered on the second try"
	key := "key-n"

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", key, nil, createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	status, retried, raw := postCreateProof(t, srv, "owner", "creator-token", key, nil, createPromptBody(prompt))
	mustCreated(t, status, raw)

	if got := d.callCount(); got != 2 {
		t.Fatalf("driver was asked %d times, want 2", got)
	}
	recs := recordsForPrompt(t, srv, "owner", "auditor-token", prompt)
	var delivered, failed int
	for _, r := range recs {
		switch {
		case r.Session == retried.ID && r.Outcome == inputOutcomePending:
			delivered++
		case r.Session == "" && r.Outcome == inputOutcomeError:
			failed++
		}
	}
	if delivered != 1 || failed != 1 || len(recs) != 2 {
		t.Errorf("records = %+v, want one delivered for %s and one failed attempt", recs, retried.ID)
	}
	for _, r := range recs {
		if r.ProofRefused != "" {
			t.Errorf("record %s was refused though no proof was sent: %+v", r.ID, r)
		}
	}
}

// Case A of finding 1. The first create delivers "agent text" with no proof and
// then fails after delivery; the retry uses the same key with a valid proof for
// a DIFFERENT text. The driver replays the key, so "person text" is never handed
// over — and the fix must not record it as a proven turn. The only record is the
// honest one of what was actually delivered.
func TestCreateProof_ARetryThatReplayedTheKeyDoesNotRecordTheNewPrompt(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failAfterDelivery["key-a"] = true
	srv := createProofServerUsing(t, iss, d)
	agentText := "agent text"
	personText := "person text"

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-a", nil, createPromptBody(agentText))
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-a", verb: "create", text: personText, id: "a-1"})
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", "key-a", proofHeader(proof), createPromptBody(personText))
	mustCreated(t, status, raw)

	if got := d.deliveredPrompts(); len(got) != 1 || got[0] != agentText {
		t.Fatalf("driver delivered %q, want only %q: the retry replayed the key", got, agentText)
	}
	if _, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(personText)); len(page.Records) != 0 {
		t.Errorf("the undelivered %q was recorded: %+v", personText, page.Records)
	}
	r := createRecordFor(t, srv, "owner", "auditor-token", agentText)
	if r.Outcome != inputOutcomeError {
		t.Errorf("record for the delivered text = %+v, want outcome %q", r, inputOutcomeError)
	}
}

// Case B of finding 1. A key first used to create a session with NO prompt: the
// driver remembers the key, the first create is not an audited delivery. A later
// create that reuses the key with a prompt and a valid proof gets a replayed key
// — no prompt is handed over — so it must not be recorded as a proven turn.
func TestCreateProof_AKeyUsedWithNoPromptDoesNotProveALaterPrompt(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-b", nil,
		map[string]any{"cwd": "/tmp", "name": "s1"})
	mustCreated(t, status, raw)

	later := "later text"
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-b", verb: "create", text: later, id: "b-1"})
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", "key-b", proofHeader(proof), createPromptBody(later))
	mustCreated(t, status, raw)

	if got := d.deliveredPrompts(); len(got) != 0 {
		t.Fatalf("driver delivered %q, want nothing: the key was replayed", got)
	}
	if _, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(later)); len(page.Records) != 0 {
		t.Errorf("a prompt the driver never took was recorded as proven: %+v", page.Records)
	}
}

// A key that starts a NEW session — its memory lapsed, so the driver did not
// replay — gets its own record, with the decision of the proof it carries. The
// old idea that a key maps to one record forever is what hid finding 4.
func TestCreateProof_AReusedKeyThatStartsANewSessionGetsItsOwnRecord(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "the same text twice"
	key := "key-lapse"

	proof1 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "l-1"})
	status, first, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof1), createPromptBody(prompt))
	mustCreated(t, status, raw)

	// The key's memory lapses (a TTL or a restart): the next call starts a fresh
	// session and hands the prompt over again, so it must be recorded again.
	d.forget[key] = true
	proof2 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "l-2"})
	status, second, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof2), createPromptBody(prompt))
	mustCreated(t, status, raw)

	if first.ID == second.ID {
		t.Fatalf("both creates returned %s: the fixture must start a new session", first.ID)
	}
	if got := d.deliveredPrompts(); len(got) != 2 {
		t.Fatalf("driver delivered %q, want the prompt twice", got)
	}
	_, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(prompt))
	if len(page.Records) != 2 {
		t.Fatalf("records = %+v, want one per session", page.Records)
	}
	sessions := map[string]bool{}
	for _, r := range page.Records {
		if !r.HumanRelay || r.Via != inputViaProof || r.ProofRefused != "" {
			t.Errorf("record = %+v, want a proven turn", r)
		}
		sessions[r.Session] = true
	}
	if !sessions[first.ID] || !sessions[second.ID] {
		t.Errorf("records cover sessions %v, want %s and %s", sessions, first.ID, second.ID)
	}
}

// A key reused for DIFFERENT text whose driver no longer remembers the key (a
// lapse) starts a new session and delivers the new text: it gets its own record,
// judged on its own proof, beside the first key's record — the two prompts are
// never conflated.
func TestCreateProof_AKeyReusedForNewTextThatDeliversGetsItsOwnRecord(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	first := "first text"
	second := "second text"
	key := "key-reuse"

	proof1 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: first, id: "ru-1"})
	status, s1, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof1), createPromptBody(first))
	mustCreated(t, status, raw)

	// The key's memory lapses, and the retry carries DIFFERENT text: a new session
	// is started and the new text is handed over, so it must be recorded too.
	d.forget[key] = true
	proof2 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: second, id: "ru-2"})
	status, s2, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof2), createPromptBody(second))
	mustCreated(t, status, raw)

	if s1.ID == s2.ID {
		t.Fatalf("both creates returned %s: the fixture must start a new session", s1.ID)
	}
	if got := d.deliveredPrompts(); len(got) != 2 || got[0] != first || got[1] != second {
		t.Fatalf("driver delivered %q, want %q then %q", got, first, second)
	}
	r1 := createRecordFor(t, srv, "owner", "auditor-token", first)
	if !r1.HumanRelay || r1.Via != inputViaProof || r1.Session != s1.ID {
		t.Errorf("record for %q = %+v, want a proven turn for %s", first, r1, s1.ID)
	}
	r2 := createRecordFor(t, srv, "owner", "auditor-token", second)
	if !r2.HumanRelay || r2.Via != inputViaProof || r2.Session != s2.ID {
		t.Errorf("record for %q = %+v, want a proven turn for %s", second, r2, s2.ID)
	}
}

// A create from a principal that holds GrantHumanRelay is the person's own turn
// even without a proof header, exactly as an input is. The record says so, so a
// create is not the one hole a relay grant falls through.
func TestCreateProof_TheHumanRelayGrantMakesThePromptTheUsersOwnTurn(t *testing.T) {
	svc := New("owner")
	d := newReplayCreateDriver()
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "operator", Token: "operator-token", Grants: []Grant{GrantCreate, GrantHumanRelay, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)

	prompt := "the operator's own words"
	status, _, raw := postCreateProof(t, srv, "owner", "operator-token", "grant-key", nil, createPromptBody(prompt))
	mustCreated(t, status, raw)
	r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
	if !r.HumanRelay || r.Via != inputViaGrant || r.Direction != "local" {
		t.Errorf("record = %+v, want a local turn via the human-relay grant", r)
	}
	if got := d.findings(); !slices.Equal(got, []bool{true}) {
		t.Errorf("the driver was handed %v, want the grant's finding (#951)", got)
	}
}

// A proof for a session another machine owns is not judged where it entered: the
// entering machine forwards the header untouched and records that it relayed the
// call; the owning machine checks it, with its own id as the audience, and
// records the person's own turn.
func TestCreateProof_VerifiedOnTheOwningMachineAfterARelay(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)

	ownerSvc := New("owner")
	ownerSvc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	od := &createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := ownerSvc.RegisterLocalDriver("stub", od); err != nil {
		t.Fatal(err)
	}
	if err := ownerSvc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	owner := httptest.NewServer(NewMux(ownerSvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(owner.Close)

	// The entering machine trusts no key list: it cannot judge a proof meant for
	// another machine, and must not try.
	entrySvc := New("entrybox")
	if err := entrySvc.RegisterLocalDriver("stub", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	if err := entrySvc.RegisterPeerDriver("owner",
		remote.New("owner", owner.URL, remote.WithIdentity("peer-token"), remote.WithSelf("entrybox"))); err != nil {
		t.Fatal(err)
	}
	entry := httptest.NewServer(NewMux(entrySvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRelay}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(entry.Close)

	prompt := "across the wire create"
	key := "relay-create-key"
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "relay-1"})
	status, _, raw := postCreateProof(t, entry, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	if got := od.lastSpec(t); got.Prompt != prompt {
		t.Errorf("owner driver prompt = %q, want %q", got.Prompt, prompt)
	}
	if got := od.lastReq(t); got.HumanProof != "" {
		t.Errorf("the owner forwarded its own proof (%q) instead of judging it", got.HumanProof)
	}
	if got := od.lastReq(t); !got.HumanRelay || got.HumanRelayPerson {
		t.Errorf("the owner's driver was handed relay=%v person=%v, want a proven turn (#951)",
			got.HumanRelay, got.HumanRelayPerson)
	}

	or := createRecordFor(t, owner, "owner", "auditor-token", prompt)
	if !or.HumanRelay || or.Via != inputViaProof || or.Person != "boss" || or.Issuer != iss.fp || or.Direction != "relayed-in" {
		t.Errorf("owner's record = %+v, want a relayed-in proven turn", or)
	}
	if !strings.Contains(or.Principal, "entrybox") {
		t.Errorf("owner's principal = %q, want it to name the relaying peer", or.Principal)
	}

	er := createRecordFor(t, entry, "entrybox", "auditor-token", prompt)
	if er.Direction != "relayed-out" || er.HumanRelay || er.Via != "" || er.ProofRefused != "" {
		t.Errorf("entry's record = %+v, want a relayed-out record with no proof conclusion", er)
	}

	// Across the same wire with no proof, the owner hands its driver no finding.
	status, _, raw = postCreateProof(t, entry, "owner", "creator-token", "relay-bare-key", nil,
		createPromptBody("/some-skill"))
	mustCreated(t, status, raw)
	if got := od.lastReq(t); got.HumanRelay {
		t.Error("an unproven relayed create reached the owner's driver as a person's turn")
	}
}

// A create-record id is derived from the machine and the key, so a replay folds
// to one record, and it is prefixed so it can never collide with an input's.
func TestCreateRecordID_IsDeterministicAndPrefixed(t *testing.T) {
	a := createRecordID("owner", "k1")
	if a != createRecordID("owner", "k1") {
		t.Error("the same machine and key did not hash the same")
	}
	if a == createRecordID("owner", "k2") || a == createRecordID("other", "k1") {
		t.Error("a different machine or key collided")
	}
	if !strings.HasPrefix(a, "create-") {
		t.Errorf("id = %q, want a create- prefix", a)
	}
}

// --- Rework 2 (muster #743). The rule behind findings 1-4: a record may say
// "proof" only if THIS call's own proof was judged for the text the driver says
// that session received. The tests below drive the sequences the reviewer
// reproduced; each is red against the code it fixes. ---

// Finding 1a. A person creates with a valid proof; the key's memory lapses; a
// later call with the SAME key and text carries NO proof. The reuse of the
// stored decision is what let this new session be recorded as the person's own
// turn. The new session must get its own, unproven record.
func TestCreateProof_ALapsedKeyWithNoProofDoesNotReuseTheStoredProof(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "start the parser"
	key := "key-1a"

	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "1a-1"})
	status, first, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	// The key's memory lapses: the same key and text, this time with no proof,
	// starts a new session.
	d.forget[key] = true
	status, second, raw := postCreateProof(t, srv, "owner", "creator-token", key, nil, createPromptBody(prompt))
	mustCreated(t, status, raw)
	if first.ID == second.ID {
		t.Fatalf("both creates returned %s: the fixture must start a new session", first.ID)
	}

	recs := recordsForPrompt(t, srv, "owner", "auditor-token", prompt)
	if len(recs) != 2 {
		t.Fatalf("records = %+v, want one per session", recs)
	}
	for _, r := range recs {
		switch r.Session {
		case first.ID:
			if !r.HumanRelay || r.Via != inputViaProof {
				t.Errorf("the proof-bearing create's record = %+v, want a proven turn", r)
			}
		case second.ID:
			if r.HumanRelay || r.Via != "" || r.ProofRefused != "" {
				t.Errorf("the proofless create's record = %+v, want no proof conclusion (the stored decision was reused)", r)
			}
		default:
			t.Errorf("record names an unexpected session: %+v", r)
		}
	}
}

// Finding 1b. The reverse: the first create carries no proof; the key lapses; a
// later call with the same text carries a FRESH valid proof. That proof must be
// judged, so the new session's record reads as the person's own turn.
func TestCreateProof_AFreshProofOnALapsedKeyIsJudged(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "start the parser"
	key := "key-1b"

	status, first, raw := postCreateProof(t, srv, "owner", "creator-token", key, nil, createPromptBody(prompt))
	mustCreated(t, status, raw)

	d.forget[key] = true
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "1b-1"})
	status, second, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)
	if first.ID == second.ID {
		t.Fatalf("both creates returned %s: the fixture must start a new session", first.ID)
	}

	recs := recordsForPrompt(t, srv, "owner", "auditor-token", prompt)
	if len(recs) != 2 {
		t.Fatalf("records = %+v, want one per session", recs)
	}
	var found bool
	for _, r := range recs {
		if r.Session == second.ID {
			found = true
			if !r.HumanRelay || r.Via != inputViaProof || r.Person != "boss" {
				t.Errorf("the proven create's record = %+v, want the fresh proof judged", r)
			}
		}
	}
	if !found {
		t.Errorf("no record for the new session %s: %+v", second.ID, recs)
	}
}

// Finding 2. Person text proven in session 1; the key lapses; agent text under
// the same key starts session 2; person text again (no proof) replays session 2.
// The proven record must keep naming session 1 — the replay must not move it to
// a session that ran other text.
func TestCreateProof_ARetryNeverMovesAProvenRecordToAnotherSessionsText(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	key := "key-2"
	person, agent := "person text", "agent text"

	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: person, id: "2-1"})
	status, s1, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(person))
	mustCreated(t, status, raw)

	// The key's memory lapses; agent text under the same key starts a new session.
	d.forget[key] = true
	status, s2, raw := postCreateProof(t, srv, "owner", "creator-token", key, nil, createPromptBody(agent))
	mustCreated(t, status, raw)
	if s1.ID == s2.ID {
		t.Fatalf("both creates returned %s: the fixture must start a new session", s1.ID)
	}

	// Person text again, no proof: the driver replays session 2 (which ran the
	// agent's text), so this call delivers nothing.
	status, replayed, raw := postCreateProof(t, srv, "owner", "creator-token", key, nil, createPromptBody(person))
	mustCreated(t, status, raw)
	if replayed.ID != s2.ID {
		t.Fatalf("the retry returned %s, want the replay of %s", replayed.ID, s2.ID)
	}
	if got := d.deliveredPrompts(); len(got) != 2 || got[0] != person || got[1] != agent {
		t.Fatalf("driver delivered %q, want %q then %q", got, person, agent)
	}

	recPerson := recordsForPrompt(t, srv, "owner", "auditor-token", person)
	if len(recPerson) != 1 {
		t.Fatalf("records for the person's text = %+v, want exactly one", recPerson)
	}
	if recPerson[0].Session != s1.ID {
		t.Errorf("the proven record names session %q, want %s (its text ran there)", recPerson[0].Session, s1.ID)
	}
	if !recPerson[0].HumanRelay || recPerson[0].Via != inputViaProof {
		t.Errorf("the record = %+v, want the proven turn it always was", recPerson[0])
	}
}

// Finding 3. A create with no prompt starts session 1 (the driver keeps the key
// with an empty first-prompt hash). A second create with the same key, a prompt
// and a proof fails and leaves an error record. Its retry replays session 1
// (which received no prompt) — the prompt must not be recorded as delivered and
// proven against that session.
func TestCreateProof_APromptThatReplaysANoPromptSessionIsNotDelivered(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	key := "key-3"

	// No prompt: not an audited delivery, but the driver remembers the key.
	status, s1, raw := postCreateProof(t, srv, "owner", "creator-token", key, nil,
		map[string]any{"cwd": "/tmp", "name": "s1"})
	mustCreated(t, status, raw)

	prompt := "never delivered"
	d.failOnce[key] = true
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "3-1"})
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("the failing create status = %d, want 400: %s", status, raw)
	}

	// The retry replays the no-prompt session; it hands nothing over.
	status, retried, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)
	if retried.ID != s1.ID {
		t.Fatalf("the retry returned %s, want the replay of %s", retried.ID, s1.ID)
	}
	if got := d.deliveredPrompts(); len(got) != 0 {
		t.Fatalf("driver delivered %q, want nothing: no prompt was ever handed over", got)
	}

	recs := recordsForPrompt(t, srv, "owner", "auditor-token", prompt)
	if len(recs) != 1 {
		t.Fatalf("records = %+v, want exactly one", recs)
	}
	if recs[0].Session != "" {
		t.Errorf("a prompt that was never delivered was recorded against session %q", recs[0].Session)
	}
}

// Finding 4b. A key that already produced a session, now ended: the retry is
// refused with 409 and hands nothing over, so it adds no row — the earlier
// record stands.
func TestCreateProof_AReplayOfAnEndedSessionAddsNoRow(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "the delivered text"
	key := "key-4b"

	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "4b-1"})
	status, first, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	d.ended[key] = true
	proof2 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "4b-2"})
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof2), createPromptBody(prompt))
	if status != http.StatusConflict {
		t.Fatalf("the retry status = %d, want 409: %s", status, raw)
	}

	recs := recordsForPrompt(t, srv, "owner", "auditor-token", prompt)
	if len(recs) != 1 {
		t.Fatalf("records = %+v, want only the delivered one (the refused retry added a row)", recs)
	}
	if recs[0].Session != first.ID || recs[0].Outcome == inputOutcomeError {
		t.Errorf("record = %+v, want the delivered, non-error record for %s", recs[0], first.ID)
	}
}

// Finding 4c. A lapsed key that delivers the same text again must write its
// pending record to disk BEFORE the driver runs: a crash between claim and
// settle would otherwise leave the delivered text with no record. While the
// driver is held mid-create the log on disk already shows the second record.
func TestCreateProof_ALapsedKeyWritesItsRecordBeforeDelivery(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv, dir := createProofServerDurable(t, iss, d)
	prompt := "the same text"
	key := "key-4c"

	proof1 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "4c-1"})
	status, s1, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof1), createPromptBody(prompt))
	mustCreated(t, status, raw)

	// Lapse the key and hold the next create inside the driver, after the claim.
	// release is deferred so a failed assertion still lets the held request
	// finish, or httptest's Close would block on it.
	d.forget[key] = true
	d.hold = make(chan struct{})
	d.entered = make(chan string, 1)
	release := sync.OnceFunc(func() { close(d.hold) })
	defer release()
	proof2 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "4c-2"})
	type result struct {
		status int
		raw    string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		status, raw, err := tryCreateProof(srv, "owner", "creator-token", key, proofHeader(proof2), createPromptBody(prompt))
		done <- result{status, raw, err}
	}()

	select {
	case <-d.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the driver was never entered")
	}

	recs := loggedRecords(t, dir)
	var pending, settled bool
	for _, r := range recs {
		if r.SHA256 != textSHA256(prompt) {
			continue
		}
		switch r.Session {
		case s1.ID:
			settled = true
		case "":
			if r.Outcome == inputOutcomePending {
				pending = true
			}
		}
	}
	if !settled || !pending {
		t.Errorf("on-disk records = %+v, want one settled for %s and one pending already written", recs, s1.ID)
	}

	release()
	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	mustCreated(t, res.status, res.raw)
}

// Pin: the pending record is written and synced to disk BEFORE the driver is
// asked to create anything. Remove that and this test fails — a crash in the
// driver would leave delivered text with no record.
func TestCreateProof_ThePendingRecordIsWrittenBeforeDelivery(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv, dir := createProofServerDurable(t, iss, d)
	prompt := "written before delivery"
	key := "key-pin-1"

	d.hold = make(chan struct{})
	d.entered = make(chan string, 1)
	release := sync.OnceFunc(func() { close(d.hold) })
	defer release()
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "p1-1"})
	done := make(chan struct{})
	go func() {
		defer close(done)
		status, raw, err := tryCreateProof(srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
		if err == nil && status != http.StatusCreated {
			t.Errorf("create status = %d, want 201: %s", status, raw)
		}
	}()
	select {
	case <-d.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the driver was never entered")
	}

	var pending *InputRecord
	for _, r := range loggedRecords(t, dir) {
		if r.SHA256 == textSHA256(prompt) {
			if r.Session != "" || r.Outcome != inputOutcomePending {
				t.Fatalf("on-disk record = %+v, want a pending record with no session yet", r)
			}
			rr := r
			pending = &rr
		}
	}
	if pending == nil {
		t.Fatal("no pending record on disk before the driver was asked: the write was not made before delivery")
	}

	release()
	<-done
}

// Pin: on a relayed create the entering machine forwards the human-proof header
// unchanged, even for a repeated call for the same key. Remove that and the
// owner cannot judge the fresh proof a legitimate retry carries.
func TestCreateProof_ARelayForwardsTheHeaderOnARepeatedKey(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)

	ownerSvc := New("owner")
	ownerSvc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	od := &createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := ownerSvc.RegisterLocalDriver("stub", od); err != nil {
		t.Fatal(err)
	}
	owner := httptest.NewServer(NewMux(ownerSvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(owner.Close)

	entrySvc := New("entrybox")
	if err := entrySvc.RegisterLocalDriver("stub", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	if err := entrySvc.RegisterPeerDriver("owner",
		remote.New("owner", owner.URL, remote.WithIdentity("peer-token"), remote.WithSelf("entrybox"))); err != nil {
		t.Fatal(err)
	}
	entry := httptest.NewServer(NewMux(entrySvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRelay}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(entry.Close)

	prompt := "across the wire twice"
	key := "relay-repeat-key"
	proof1 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "rep-1"})
	status, _, raw := postCreateProof(t, entry, "owner", "creator-token", key, proofHeader(proof1), createPromptBody(prompt))
	mustCreated(t, status, raw)

	// The same key again — a legitimate retry — with a FRESH proof. The entry
	// must forward it; the owner judges it and records the person's own turn.
	proof2 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "rep-2"})
	status, _, raw = postCreateProof(t, entry, "owner", "creator-token", key, proofHeader(proof2), createPromptBody(prompt))
	mustCreated(t, status, raw)

	recs := recordsForPrompt(t, owner, "owner", "auditor-token", prompt)
	if len(recs) != 2 {
		t.Fatalf("owner records = %+v, want one per relayed create", recs)
	}
	for _, r := range recs {
		if !r.HumanRelay || r.Via != inputViaProof || r.Person != "boss" {
			t.Errorf("owner record = %+v, want a proven turn: the entry stopped forwarding the header", r)
		}
	}
}

// --- Rework 3 (muster #743). ---

// Finding 1. A person's create fails, the service restarts, and somebody else
// sends the same key and text with no proof. The new delivery is not a proven
// turn: the restarted service has judged nothing.
func TestCreateProof_ARestartDoesNotLendTheStoredProofToAProoflessCreate(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failOnce["key-rs"] = true
	dir := t.TempDir()
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	start := func() (*httptest.Server, func()) {
		st, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		svc, err := NewWithState("owner", st)
		if err != nil {
			t.Fatal(err)
		}
		svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
		if err := svc.RegisterLocalDriver("stub", d); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
			{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
			{Name: "other", Token: "other-token", Grants: []Grant{GrantCreate, GrantRead}},
		}}))
		return srv, func() { srv.Close(); svc.Close() }
	}
	prompt := "typed before the restart"

	srv, stop := start()
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-rs", verb: "create", text: prompt, id: "rs-1"})
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-rs", proofHeader(proof), createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	stop()

	srv, stop = start()
	defer stop()
	status, sess, raw := postCreateProof(t, srv, "owner", "other-token", "key-rs", nil, createPromptBody(prompt))
	mustCreated(t, status, raw)

	var found bool
	for _, r := range recordsForPrompt(t, srv, "owner", "other-token", prompt) {
		if r.Session != sess.ID {
			continue
		}
		found = true
		if r.Via != "" || r.HumanRelay || r.Person != "" {
			t.Errorf("record = %+v, want no proof conclusion for a proofless create", r)
		}
	}
	if !found {
		t.Errorf("no record for %s", sess.ID)
	}
}

// Finding 2. A header backs one delivery at most: once the key's create has been
// delivered, the same header starting another session is judged as the spent
// proof it is.
func TestCreateProof_AHeaderThatBackedADeliveryProvesNoLaterSession(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failOnce["key-2x"] = true
	srv := createProofServerUsing(t, iss, d)
	prompt := "once, not twice"
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-2x", verb: "create", text: prompt, id: "2x-1"})
	post := func() (int, fleet.Session, string) {
		return postCreateProof(t, srv, "owner", "creator-token", "key-2x", proofHeader(proof), createPromptBody(prompt))
	}

	status, _, raw := post()
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	status, s1, raw := post()
	mustCreated(t, status, raw)
	d.forget["key-2x"] = true
	status, s2, raw := post()
	mustCreated(t, status, raw)

	for _, r := range recordsForPrompt(t, srv, "owner", "auditor-token", prompt) {
		switch r.Session {
		case s1.ID:
			if r.Via != inputViaProof {
				t.Errorf("first delivery = %+v, want the proven turn", r)
			}
		case s2.ID:
			if r.Via != "" || r.ProofRefused != humanproof.CodeReplayed {
				t.Errorf("second delivery = %+v, want the spent header refused", r)
			}
		}
	}
}

// Finding 2, expiry. A header that expired between a failed create and its retry
// fails as expired, though nothing was delivered under it yet.
func TestCreateProof_AnExpiredHeaderOnARetryIsRefusedAsExpired(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failOnce["key-ex"] = true
	srv := createProofServerUsing(t, iss, d)
	prompt := "too late"
	// Expires (skew included) about a second from now.
	exp := time.Now().Add(time.Second - humanproof.SkewMs*time.Millisecond)
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-ex", verb: "create", text: prompt, id: "ex-1",
		iat: exp.Add(-time.Minute), exp: exp})

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-ex", proofHeader(proof), createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	time.Sleep(time.Until(exp.Add(humanproof.SkewMs*time.Millisecond)) + 100*time.Millisecond)
	status, sess, raw := postCreateProof(t, srv, "owner", "creator-token", "key-ex", proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	for _, r := range recordsForPrompt(t, srv, "owner", "auditor-token", prompt) {
		if r.Session == sess.ID && (r.Via != "" || r.ProofRefused != humanproof.CodeExpired) {
			t.Errorf("record = %+v, want proofRefused %s", r, humanproof.CodeExpired)
		}
	}
}

// Finding 3. The record of a delivered retry carries the time of the call, so a
// read bounded by since finds it and retention does not take it early.
func TestCreateProof_ADeliveredRetryIsDated(t *testing.T) {
	d := newReplayCreateDriver()
	d.failOnce["key-at"] = true
	srv := createProofServerUsing(t, nil, d)
	prompt := "dated"
	begin := time.Now().Add(-time.Second)

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-at", nil, createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	status, sess, raw := postCreateProof(t, srv, "owner", "creator-token", "key-at", nil, createPromptBody(prompt))
	mustCreated(t, status, raw)

	recs := recordsForPrompt(t, srv, "owner", "auditor-token", prompt)
	if len(recs) != 2 {
		t.Fatalf("records = %+v, want two", recs)
	}
	for _, r := range recs {
		if r.At.Before(begin) {
			t.Errorf("record for session %q (delivered: %s) is dated %s", r.Session, sess.ID, r.At)
		}
	}
}

// Finding 4. A key that finished and lapsed, reused for new text that reaches
// the runtime while the driver answers "may still arrive": the delivery keeps
// its record.
func TestCreateProof_TextHandedOverOnAReusedKeyKeepsItsRecord(t *testing.T) {
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, nil, d)

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-may", nil, createPromptBody("first"))
	mustCreated(t, status, raw)
	d.forget["key-may"] = true
	d.failAfterDelivery["key-may"] = true
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", "key-may", nil, createPromptBody("second"))
	if status != http.StatusBadRequest {
		t.Fatalf("second create status = %d, want 400: %s", status, raw)
	}
	if got := d.deliveredPrompts(); len(got) != 2 {
		t.Fatalf("driver delivered %q, want both", got)
	}
	recs := recordsForPrompt(t, srv, "owner", "auditor-token", "second")
	if len(recs) != 1 || recs[0].Outcome != inputOutcomeError {
		t.Errorf("records = %+v, want one error record for the delivered text", recs)
	}
}

// Once a replay has shown that the key has a session, the key's first decision
// is taken no more.
func TestCreateProof_NothingIsLentAfterAReplayShowedASession(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failAfterDelivery["key-sc"] = true
	srv := createProofServerUsing(t, iss, d)
	prompt := "settled by a replay"
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-sc", verb: "create", text: prompt, id: "sc-1"})
	post := func() (int, fleet.Session, string) {
		return postCreateProof(t, srv, "owner", "creator-token", "key-sc", proofHeader(proof), createPromptBody(prompt))
	}

	status, _, raw := post()
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	status, _, raw = post()
	mustCreated(t, status, raw)
	d.forget["key-sc"] = true
	status, s2, raw := post()
	mustCreated(t, status, raw)

	for _, r := range recordsForPrompt(t, srv, "owner", "auditor-token", prompt) {
		if r.Session == s2.ID && (r.Via != "" || r.ProofRefused != humanproof.CodeReplayed) {
			t.Errorf("record = %+v, want the spent header refused", r)
		}
	}
}

// The sequence that made a replay stop completing records. Two proofless creates
// overlap, so one unproven session exists; a proven create for the key then
// errors in the driver, and its exact retry replays that session. The errored
// create delivered nothing to it, and its record must not name it.
func TestCreateProof_AReplayNeverRecordsAnotherCallsSessionAsProven(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "agent text"
	overlapCreates(t, srv, d, "key-hc", prompt, nil)

	proof := proofHeader(iss.mint(t, proofFor{aud: "owner", target: "key-hc", verb: "create", text: prompt, id: "hc-1"}))
	d.failOnce["key-hc"] = true
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-hc", proof, createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("the failing create status = %d, want 400: %s", status, raw)
	}
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", "key-hc", proof, createPromptBody(prompt))
	mustCreated(t, status, raw)

	for _, r := range recordsForPrompt(t, srv, "owner", "auditor-token", prompt) {
		if r.Via == inputViaProof && r.Session != "" {
			t.Errorf("record = %+v: a session made by a proofless create is recorded as proven", r)
		}
	}
}

// The text check of an exact repeat. The verifier refuses another text before it
// ever answers "replayed", so this holds the store to the rule by itself.
func TestCreateAudit_AnotherTextNeverTakesTheStoredDecision(t *testing.T) {
	st := newInputAuditStore()
	at := time.Now()
	base := func(text string) InputRecord {
		return InputRecord{Machine: "owner", SHA256: textSHA256(text), Bytes: len(text)}
	}
	st.claimCreate("owner", "k", textSHA256("a"), "h", at, base("a"), func() proofDecision {
		return proofDecision{Valid: true}
	})
	c := st.claimCreate("owner", "k", textSHA256("b"), "h", at, base("b"), func() proofDecision {
		return proofDecision{Refused: humanproof.CodeReplayed}
	})
	st.settleCreate(c, "s1", inputOutcomePending, false)
	if r := st.byID[c.id]; r.Via != "" || r.ProofRefused != humanproof.CodeReplayed {
		t.Errorf("record = %+v, want its own refusal", r)
	}
}

// overlapCreates sends one create, holds it inside the driver after its claim,
// runs an identical one to completion (so that one delivers), then releases the
// first, which the driver answers as a replay.
func overlapCreates(t *testing.T, srv *httptest.Server, d *replayCreateDriver, key, prompt string, headers map[string]string) {
	t.Helper()
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	entered := make(chan string, 1)
	d.mu.Lock()
	d.hold, d.entered = hold, entered
	d.mu.Unlock()

	type result struct {
		status int
		raw    string
		err    error
	}
	first := make(chan result, 1)
	go func() {
		status, raw, err := tryCreateProof(srv, "owner", "creator-token", key, headers, createPromptBody(prompt))
		first <- result{status, raw, err}
	}()
	defer release()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the driver was never entered")
	}
	d.mu.Lock()
	d.hold = nil
	d.mu.Unlock()

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", key, headers, createPromptBody(prompt))
	mustCreated(t, status, raw)
	release()
	res := <-first
	if res.err != nil {
		t.Fatal(res.err)
	}
	mustCreated(t, res.status, res.raw)
}

// A replay never completes its own claim. The create that claimed the key's
// record delivered nothing, so that record goes, and a later proven create that
// is only replayed leaves none either.
func TestCreateProof_AnOvertakenFirstCreateLeavesNoRecordToProve(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "agent text"
	overlapCreates(t, srv, d, "key-ov", prompt, nil)

	proof := iss.mint(t, proofFor{aud: "owner", target: "key-ov", verb: "create", text: prompt, id: "ov-1"})
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-ov", proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	recs := recordsForPrompt(t, srv, "owner", "auditor-token", prompt)
	if len(recs) != 1 || recs[0].Via != "" || len(d.deliveredPrompts()) != 1 {
		t.Errorf("records = %+v, want only the one delivery, unproven", recs)
	}
}

// The same with one client sending one proven create three times, two of them
// overlapping: one delivery, one record, and no refused row beside it.
func TestCreateProof_ThreeSendsOfOneProvenCreateLeaveOneRecord(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "person text"
	proof := proofHeader(iss.mint(t, proofFor{aud: "owner", target: "key-3x", verb: "create", text: prompt, id: "3x-1"}))
	overlapCreates(t, srv, d, "key-3x", prompt, proof)
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-3x", proof, createPromptBody(prompt))
	mustCreated(t, status, raw)

	recs := recordsForPrompt(t, srv, "owner", "auditor-token", prompt)
	if len(recs) != 1 || recs[0].Via != inputViaProof || recs[0].ProofRefused != "" {
		t.Errorf("records = %+v, want one, proven", recs)
	}
}

// The key's record has left the log while the driver still knows the key: a
// proven create that is only replayed writes no record.
func TestCreateProof_AReplayAfterTheRecordWasPrunedProvesNothing(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	svc := New("owner")
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	prompt := "agent text"
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-pr", nil, createPromptBody(prompt))
	mustCreated(t, status, raw)
	svc.inputAudit.setRetention(time.Nanosecond)
	svc.inputAudit.query(inputAuditQuery{}) // a read prunes
	svc.inputAudit.setRetention(time.Hour)
	if recs := recordsForPrompt(t, srv, "owner", "creator-token", prompt); len(recs) != 0 {
		t.Fatalf("records = %+v, want the first one pruned", recs)
	}

	proof := iss.mint(t, proofFor{aud: "owner", target: "key-pr", verb: "create", text: prompt, id: "pr-1"})
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", "key-pr", proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)
	if recs := recordsForPrompt(t, srv, "owner", "creator-token", prompt); len(recs) != 0 {
		t.Errorf("records = %+v, want none: nothing was handed over", recs)
	}
}

// syncRecorder notes, per line written to the log, whether a sync followed it.
type syncRecorder struct {
	auditLogFile
	synced []bool
}

func (f *syncRecorder) Write(p []byte) (int, error) {
	f.synced = append(f.synced, false)
	return f.auditLogFile.Write(p)
}

func (f *syncRecorder) Sync() error {
	if n := len(f.synced); n > 0 {
		f.synced[n-1] = true
	}
	return f.auditLogFile.Sync()
}

func durableAuditStore(t *testing.T) (*inputAuditStore, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.close() })
	return a, dir
}

// The pending line is synced before the claim returns: a line only in the page
// cache is not a record of a delivery that has already happened.
func TestCreateAudit_ThePendingLineIsSynced(t *testing.T) {
	a, _ := durableAuditStore(t)
	rec := &syncRecorder{auditLogFile: a.f}
	a.f = rec
	a.claimCreate("owner", "k", textSHA256("t"), "", time.Now(), InputRecord{Machine: "owner", SHA256: textSHA256("t")},
		func() proofDecision { return proofDecision{} })
	if len(rec.synced) != 1 || !rec.synced[0] {
		t.Errorf("lines synced = %v, want the one pending line, synced", rec.synced)
	}
}

// Dropping a replayed create's record takes it out of the log, so a restart does
// not read it back.
func TestCreateAudit_ADroppedRecordLeavesTheLog(t *testing.T) {
	a, dir := durableAuditStore(t)
	c := a.claimCreate("owner", "k", textSHA256("t"), "", time.Now(), InputRecord{Machine: "owner", SHA256: textSHA256("t")},
		func() proofDecision { return proofDecision{} })
	a.settleCreate(c, "s1", inputOutcomePending, true)
	if recs := loggedRecords(t, dir); len(recs) != 0 {
		t.Errorf("on-disk records = %+v, want none", recs)
	}
}

// The header check: a spent header that is not the key's first create's takes
// nothing of that create's decision.
func TestCreateProof_AnotherSpentHeaderTakesNoDecision(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "two proofs"
	mk := func(id string) map[string]string {
		return proofHeader(iss.mint(t, proofFor{aud: "owner", target: "key-2h", verb: "create", text: prompt, id: id}))
	}
	first, second := mk("2h-1"), mk("2h-2")
	for _, h := range []map[string]string{first, second} {
		d.failOnce["key-2h"] = true
		status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-2h", h, createPromptBody(prompt))
		if status != http.StatusBadRequest {
			t.Fatalf("create status = %d, want 400: %s", status, raw)
		}
	}
	status, sess, raw := postCreateProof(t, srv, "owner", "creator-token", "key-2h", second, createPromptBody(prompt))
	mustCreated(t, status, raw)
	for _, r := range recordsForPrompt(t, srv, "owner", "auditor-token", prompt) {
		if r.Session == sess.ID && (r.Via != "" || r.ProofRefused != humanproof.CodeReplayed) {
			t.Errorf("record = %+v, want the spent header refused", r)
		}
	}
}

// A retry that does not deliver is lent nothing: its record reads as the
// verifier judged it.
func TestCreateProof_ARetryThatDoesNotDeliverIsLentNothing(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "failed twice"
	proof := proofHeader(iss.mint(t, proofFor{aud: "owner", target: "key-ft", verb: "create", text: prompt, id: "ft-1"}))
	for range 2 {
		d.failOnce["key-ft"] = true
		status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-ft", proof, createPromptBody(prompt))
		if status != http.StatusBadRequest {
			t.Fatalf("create status = %d, want 400: %s", status, raw)
		}
	}
	var proven, refused int
	for _, r := range recordsForPrompt(t, srv, "owner", "auditor-token", prompt) {
		switch {
		case r.Via == inputViaProof:
			proven++
		case r.ProofRefused == humanproof.CodeReplayed:
			refused++
		}
	}
	if proven != 1 || refused != 1 {
		t.Errorf("proven %d, refused %d, want 1 and 1", proven, refused)
	}
}

// Two exact retries in flight at once: the first to deliver takes the decision,
// and the other, though it delivers too, is lent nothing.
func TestCreateAudit_OneDecisionIsLentOnce(t *testing.T) {
	st := newInputAuditStore()
	at, hash := time.Now(), textSHA256("t")
	base := InputRecord{Machine: "owner", SHA256: hash}
	valid := func() proofDecision { return proofDecision{Valid: true} }
	spent := func() proofDecision { return proofDecision{Refused: humanproof.CodeReplayed} }

	st.settleCreate(st.claimCreate("owner", "k", hash, "h", at, base, valid), "", inputOutcomeError, false)
	a := st.claimCreate("owner", "k", hash, "h", at, base, spent)
	b := st.claimCreate("owner", "k", hash, "h", at, base, spent)
	st.settleCreate(a, "s1", inputOutcomePending, false)
	st.settleCreate(b, "s2", inputOutcomePending, false)
	if r := st.byID[a.id]; r.Via != inputViaProof {
		t.Errorf("first delivery = %+v, want the lent decision", r)
	}
	if r := st.byID[b.id]; r.Via != "" || r.ProofRefused != humanproof.CodeReplayed {
		t.Errorf("second delivery = %+v, want its own refusal", r)
	}
}

// One person, one proof, sent twice, overlapping: the second send delivers and
// the first is answered as a replay. The replay settling first must not take the
// decision away from the send that delivered.
func TestCreateAudit_AReplayDoesNotCancelADecisionAlreadyHeld(t *testing.T) {
	st := newInputAuditStore()
	at, hash := time.Now(), textSHA256("t")
	base := InputRecord{Machine: "owner", SHA256: hash}
	a := st.claimCreate("owner", "k", hash, "h", at, base, func() proofDecision { return proofDecision{Valid: true} })
	b := st.claimCreate("owner", "k", hash, "h", at, base, func() proofDecision {
		return proofDecision{Refused: humanproof.CodeReplayed}
	})
	st.settleCreate(a, "s1", inputOutcomePending, true)
	st.settleCreate(b, "s1", inputOutcomePending, false)
	if len(st.recs) != 1 || st.recs[0].Via != inputViaProof || st.recs[0].ProofRefused != "" {
		t.Errorf("records = %+v, want the one delivery, proven", st.recs)
	}
}

// muster #951: what the driver is handed decides whether a prompt that begins
// with "/" is typed, so it is the finding and nothing the caller can write.
func TestCreateProof_TheDriverIsHandedTheFinding(t *testing.T) {
	iss := newProofIssuer(t)
	other := newProofIssuer(t)
	srv, d := createProofServer(t, iss)
	prompt := "/some-skill"
	mint := func(i *proofIssuer, key, verb, text string) map[string]string {
		return proofHeader(i.mint(t, proofFor{aud: "owner", target: key, verb: verb, text: text, id: "f-" + key}))
	}
	for _, c := range []struct {
		name, key string
		headers   map[string]string
		want      bool
	}{
		{"a valid proof", "f-valid", mint(iss, "f-valid", "create", prompt), true},
		{"no proof", "f-none", nil, false},
		{"an input's proof", "f-verb", mint(iss, "f-verb", "input", prompt), false},
		{"another text's proof", "f-text", mint(iss, "f-text", "create", "/other"), false},
		{"an untrusted key", "f-key", mint(other, "f-key", "create", prompt), false},
		{"a relay assertion from no peer", "f-assert", map[string]string{
			humanRelayHeader: "1", onBehalfOfHeader: "someone",
		}, false},
	} {
		status, _, raw := postCreateProof(t, srv, "owner", "creator-token", c.key, c.headers, createPromptBody(prompt))
		mustCreated(t, status, raw)
		if got := d.lastReq(t); got.HumanRelay != c.want || got.HumanRelayPerson {
			t.Errorf("%s: driver handed relay=%v person=%v, want relay=%v", c.name, got.HumanRelay, got.HumanRelayPerson, c.want)
		}
	}

	// Nothing in the body sets it: the field is not one a create has.
	body := createPromptBody(prompt)
	body["humanRelay"] = true
	before := d.calls()
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "f-body", nil, body)
	if status == http.StatusCreated && d.lastReq(t).HumanRelay {
		t.Error("a body field made the create a person's own turn")
	}
	if status != http.StatusCreated && d.calls() != before {
		t.Errorf("refused (%d %s) after the driver was asked", status, raw)
	}
}

// The exact retry of a create that failed before delivering has its proof
// answered "replayed". When it is lent the key's first decision, its delivery
// goes by that decision too, so record and delivery agree (#951).
func TestCreateProof_AnExactRetryDeliversByTheDecisionItsRecordTakes(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "/some-skill"
	proof := proofHeader(iss.mint(t, proofFor{aud: "owner", target: "key-x", verb: "create", text: prompt, id: "x-1"}))

	d.failOnce["key-x"] = true
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-x", proof, createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("create status = %d, want 400: %s", status, raw)
	}
	status, sess, raw := postCreateProof(t, srv, "owner", "creator-token", "key-x", proof, createPromptBody(prompt))
	mustCreated(t, status, raw)
	// After a session, the spent header is offered nothing more.
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", "key-x", proof, createPromptBody(prompt))
	mustCreated(t, status, raw)

	if got := d.findings(); !slices.Equal(got, []bool{true, true, false}) {
		t.Errorf("findings = %v, want the retry to deliver by the first decision", got)
	}
	for _, r := range recordsForPrompt(t, srv, "owner", "auditor-token", prompt) {
		if r.Session == sess.ID && (!r.HumanRelay || r.Via != inputViaProof) {
			t.Errorf("record = %+v, want the proven turn that was delivered", r)
		}
	}
}

// A retry without the first create's exact header is lent nothing, for delivery
// as for the record.
func TestCreateProof_ARetryWithoutTheExactHeaderDeliversAsNobodys(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "/some-skill"
	proof := proofHeader(iss.mint(t, proofFor{aud: "owner", target: "key-y", verb: "create", text: prompt, id: "y-1"}))

	d.failOnce["key-y"] = true
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-y", proof, createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("create status = %d, want 400: %s", status, raw)
	}
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", "key-y", nil, createPromptBody(prompt))
	mustCreated(t, status, raw)
	if got := d.findings(); !slices.Equal(got, []bool{true, false}) {
		t.Errorf("findings = %v, want the bare retry unproven", got)
	}
}
