package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// muster #605: a session reads who typed its current turn. These go through the
// real router with a real proof verifier, a real credential store and a driver
// that announces, marks, blocks and settles prompts as the real ones do.

// speakDriver is labelDriver with a Send a test scripts.
type speakDriver struct {
	*labelDriver
	smu sync.Mutex
	// script answers a send; nil announces and answers queued.
	script func(text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error)
	sends  []string
	// prompts is where a create prompt's outcome is told. prompt is what a
	// create with a prompt answers; inCreate is told before it answers.
	prompts  driver.PromptOutcomes
	prompt   *fleet.PromptDelivery
	inCreate fleet.Outcome
	// deliveries are the create calls' delivery ids.
	deliveries []string
	listErr    error
	unasked    func(string)
}

func newSpeakDriver() *speakDriver { return &speakDriver{labelDriver: newLabelDriver()} }

func (d *speakDriver) Send(_ context.Context, _ fleet.Request, _ fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.smu.Lock()
	d.sends = append(d.sends, text)
	script := d.script
	d.smu.Unlock()
	if script != nil {
		return script(text, opts)
	}
	opts.Writing()
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (d *speakDriver) answer(f func(text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error)) {
	d.smu.Lock()
	defer d.smu.Unlock()
	d.script = f
}

func (d *speakDriver) sent() int {
	d.smu.Lock()
	defer d.smu.Unlock()
	return len(d.sends)
}

func (d *speakDriver) SetPromptOutcomes(p driver.PromptOutcomes) { d.prompts = p }

func (d *speakDriver) SetUnaskedWrites(f func(string)) { d.unasked = f }

func (d *speakDriver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	sess, err := d.labelDriver.Create(ctx, req, key, spec)
	if err != nil {
		return sess, err
	}
	// A real start time: a read must not take the session for a later one than
	// what was just typed to it.
	now := time.Now()
	sess.StartedAt = &now
	d.mu.Lock()
	d.sessions[sess.ID] = sess
	d.mu.Unlock()
	if spec.Prompt != "" {
		d.smu.Lock()
		d.deliveries = append(d.deliveries, req.DeliveryID)
		d.smu.Unlock()
		sess.PromptDelivery = fleet.PromptPending(fleet.WaitingStarting, "not painted yet")
		if d.prompt != nil {
			sess.PromptDelivery = d.prompt
		}
		if d.inCreate != "" {
			d.prompts.PromptSettled(req.DeliveryID, d.inCreate)
		}
	}
	return sess, nil
}

func (d *speakDriver) List(ctx context.Context, req fleet.Request, f driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.smu.Lock()
	err := d.listErr
	d.smu.Unlock()
	if err != nil {
		return fleet.Collection[fleet.Session]{}, err
	}
	return d.labelDriver.List(ctx, req, f)
}

type speakRig struct {
	t     *testing.T
	svc   *Service
	srv   *httptest.Server
	d     *speakDriver
	creds *sessioncred.Store
	iss   *proofIssuer
	seq   int
}

func speakConfig() Config {
	return Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "viewer", Token: "viewer-token", Grants: []Grant{GrantSend, GrantCreate, GrantClose, GrantRename}},
		{Name: "host", Token: "host-token", Grants: []Grant{GrantRead}},
		{Name: "sender", Token: "sender-token", Grants: []Grant{GrantSend}},
	}}
}

// newSpeakRig builds a service on dir ("" for none) with proofs and session
// credentials on.
func newSpeakRig(t *testing.T, dir string, iss *proofIssuer, creds *sessioncred.Store, wrap ...func(*speakDriver) driver.Driver) *speakRig {
	t.Helper()
	svc := New("owner")
	if dir != "" {
		st, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if svc, err = NewWithState("owner", st); err != nil {
			t.Fatal(err)
		}
	}
	if iss == nil {
		iss = newProofIssuer(t)
	}
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	if creds == nil {
		creds = credStoreFor(t, t.TempDir())
	}
	svc.SetSessionCredentials(creds)
	d := newSpeakDriver()
	var registered driver.Driver = d
	for _, w := range wrap {
		registered = w(d)
	}
	if err := svc.RegisterLocalDriver("fake", registered); err != nil {
		t.Fatal(err)
	}
	// After the wrapper, so the service's loops stop before its folders go.
	t.Cleanup(func() { svc.Close() })
	srv := httptest.NewServer(NewMux(svc, speakConfig()))
	t.Cleanup(srv.Close)
	return &speakRig{t: t, svc: svc, srv: srv, d: d, creds: creds, iss: iss}
}

// manualHolds keeps the release loop from starting, so the test says when a
// pass runs. Call it before the first hold (muster #1053).
func (r *speakRig) manualHolds() {
	r.svc.holds.mu.Lock()
	r.svc.holds.running = true
	r.svc.holds.mu.Unlock()
}

func (r *speakRig) create(prompt, person string) (fleet.Session, string) {
	r.t.Helper()
	r.seq++
	key := fmt.Sprintf("speak-%d", r.seq)
	body := map[string]any{"cwd": "/work"}
	header := map[string]string{"Idempotency-Key": key}
	if prompt != "" {
		body["prompt"] = prompt
		if person != "" {
			header[humanProofHeader] = r.iss.mint(r.t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "c-" + key, person: person})
		}
	}
	code, raw := labelCall(r.t, http.MethodPost, r.srv.URL+"/v1/machines/owner/sessions", "viewer-token", body, header)
	if code != http.StatusCreated {
		r.t.Fatalf("create = %d %s", code, raw)
	}
	sess := decodeSession(r.t, raw)
	p, err := r.creds.Mint("fake")
	if err != nil {
		r.t.Fatal(err)
	}
	if err := p.Bind(sess.ID); err != nil {
		r.t.Fatal(err)
	}
	p.Keep()
	return sess, readTokenFile(r.t, p.Path())
}

// input sends text to id, proven by person when one is named, with extra body
// fields.
func (r *speakRig) input(id, text, person string, extra map[string]any) (int, []byte) {
	r.t.Helper()
	r.seq++
	body := map[string]any{"text": text}
	for k, v := range extra {
		body[k] = v
	}
	var header map[string]string
	if person != "" {
		header = proofHeader(r.iss.mint(r.t, proofFor{aud: "owner", target: id, text: text, id: fmt.Sprintf("p-%d", r.seq), person: person}))
	}
	return labelCall(r.t, http.MethodPost, r.srv.URL+"/v1/machines/owner/sessions/"+id+"/input", "viewer-token", body, header)
}

func (r *speakRig) mustInput(id, text, person string) {
	r.t.Helper()
	if code, raw := r.input(id, text, person, nil); code != http.StatusOK {
		r.t.Fatalf("input = %d %s", code, raw)
	}
}

func (r *speakRig) read(id, token string) (int, string) {
	r.t.Helper()
	code, raw := labelCall(r.t, http.MethodGet, r.srv.URL+"/v1/machines/owner/sessions/"+id+"/speaker", token, nil, nil)
	return code, strings.TrimSpace(string(raw))
}

// person reads the speaker as the host and returns the id, "" for nobody. A
// nobody must be exactly {"person":null}.
func (r *speakRig) person(id string) string {
	r.t.Helper()
	code, body := r.read(id, "host-token")
	if code != http.StatusOK {
		r.t.Fatalf("speaker of %s = %d %s", id, code, body)
	}
	if body == `{"person":null}` {
		return ""
	}
	_, rest, ok := strings.Cut(body, `{"person":"`)
	if !ok {
		r.t.Fatalf("speaker of %s = %s", id, body)
	}
	person, _, _ := strings.Cut(rest, `"`)
	return person
}

func (r *speakRig) want(id, person, when string) {
	r.t.Helper()
	if got := r.person(id); got != person {
		r.t.Errorf("%s: person = %q, want %q", when, got, person)
	}
}

func queued(opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	opts.Writing()
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

// Done-when: a proven input answers its sender to the session's own credential,
// an unproven one answers nobody, and another session's credential is refused.
func TestSpeaker_TheDoneWhen(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, own := r.create("", "")
	_, other := r.create("", "")

	r.mustInput(sess.ID, "from a person", "alice")
	code, body := r.read(sess.ID, own)
	if code != http.StatusOK {
		t.Fatalf("own read = %d %s", code, body)
	}
	_, page := getAudit(t, r.srv, "owner", "host-token", "sha256="+textSHA256("from a person"))
	if len(page.Records) != 1 {
		t.Fatalf("records = %+v", page.Records)
	}
	for _, want := range []string{`"person":"alice"`, `"issuer":"` + r.iss.fp + `"`, `"inputId":"` + page.Records[0].ID + `"`, `"at":"`} {
		if !strings.Contains(body, want) {
			t.Errorf("own read lacks %s: %s", want, body)
		}
	}

	before := r.d.sent()
	for _, path := range []string{sess.ID + "/speaker", sess.ID + "/speaker?runtime=other"} {
		token := other
		if strings.Contains(path, "runtime") {
			token = own
		}
		code, raw := labelCall(t, http.MethodGet, r.srv.URL+"/v1/machines/owner/sessions/"+path, token, nil, nil)
		if code != http.StatusUnauthorized || decodeEnvelope(t, raw).Error.Reason != fleet.ReasonSessionCredential {
			t.Errorf("GET %s = %d %s, want 401 %s", path, code, raw, fleet.ReasonSessionCredential)
		}
	}
	if r.d.sent() != before {
		t.Error("a refused read reached the driver")
	}
	if code, body := r.read(sess.ID+"?runtime=fake", own); code != http.StatusOK && code != http.StatusUnauthorized {
		t.Errorf("own read with its runtime = %d %s", code, body)
	}

	r.mustInput(sess.ID, "from an agent", "")
	if code, body := r.read(sess.ID, own); code != http.StatusOK || body != `{"person":null}` {
		t.Errorf("after an unproven send = %d %s", code, body)
	}
}

// Another session's answer, and text only staged, are nobody's turn. The reply
// carries a proof that would be valid for an input, so this fails once a reply's
// proof is read and believed.
func TestSpeaker_DirectReplyHeldReplyAndStagedTextNameNobody(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	asker, askerToken := r.create("", "")
	answerer, answererToken := r.create("", "")

	// ask sends as the asker, so that the answerer has a request to reply to.
	ask := func(text string) string {
		t.Helper()
		code, raw := labelCall(t, http.MethodPost, r.srv.URL+"/v1/machines/owner/sessions/"+answerer.ID+"/input",
			askerToken, map[string]any{"text": text}, nil)
		var got fleet.DeliveryReceipt
		if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Reply == nil || got.Reply.Request == "" {
			t.Fatalf("ask = %d %s", code, raw)
		}
		return got.Reply.Request
	}
	reply := func(request, text string, want fleet.Outcome) {
		t.Helper()
		r.seq++
		header := proofHeader(r.iss.mint(t, proofFor{aud: "owner", target: asker.ID, text: text,
			id: fmt.Sprintf("p-%d", r.seq), person: "bob"}))
		code, raw := labelCall(t, http.MethodPost, r.srv.URL+"/v1/machines/owner/requests/"+request+"/input",
			answererToken, map[string]any{"text": text}, header)
		var got fleet.DeliveryReceipt
		if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Outcome != want {
			t.Fatalf("reply %q = %d %s, want %s", text, code, raw, want)
		}
	}

	request := ask("first question")
	r.mustInput(asker.ID, "typed", "alice")
	r.want(asker.ID, "alice", "before the reply")
	reply(request, "the answer", fleet.OutcomeQueued)
	r.want(asker.ID, "", "after a reply")

	// The same for a reply that waits first: nothing is written while it is
	// held, and its release names nobody. The release pass runs only when the
	// test says so: a background pass whose Send is in flight reads nobody,
	// which is what the speaker promises while a send is in flight (muster
	// #1053).
	request = ask("second question")
	r.mustInput(asker.ID, "typed again", "alice")
	r.manualHolds()
	var ready atomic.Bool
	var during string
	released := false
	r.d.answer(func(_ string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
		if !ready.Load() {
			return fleet.DeliveryReceipt{}, driver.ErrSessionNotReady
		}
		during = r.person(asker.ID)
		released = true
		return queued(opts)
	})
	reply(request, "the later answer", fleet.OutcomeDeferred)
	r.want(asker.ID, "alice", "while the reply is held")
	ready.Store(true)
	r.svc.releaseHolds()
	if !released {
		t.Fatal("the held reply was never released")
	}
	if during != "" {
		t.Errorf("while the release was in flight: person = %q, want none", during)
	}
	if r.svc.holds.openFor(asker.ID) {
		t.Fatal("the released hold stays open")
	}
	r.want(asker.ID, "", "after the release of a held reply")

	r.d.answer(nil)
	r.mustInput(asker.ID, "typed once more", "alice")
	if code, raw := r.input(asker.ID, "staged", "alice", map[string]any{"submit": false}); code != http.StatusOK {
		t.Fatalf("staged = %d %s", code, raw)
	}
	r.want(asker.ID, "", "after submit:false")
}

func TestSpeaker_WhoElseMayRead(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("", "")
	r.mustInput(sess.ID, "typed", "alice")
	r.want(sess.ID, "alice", "the host")
	if code, body := r.read(sess.ID, "sender-token"); code != http.StatusForbidden && code != http.StatusUnauthorized {
		t.Errorf("without read = %d %s", code, body)
	}
	code, raw := labelCall(t, http.MethodGet, r.srv.URL+"/v1/machines/elsewhere/sessions/"+sess.ID+"/speaker", "host-token", nil, nil)
	if code != http.StatusBadRequest {
		t.Errorf("another machine = %d %s", code, raw)
	}
	if code, body := r.read("no-such", "host-token"); code != http.StatusNotFound {
		t.Errorf("unknown session = %d %s", code, body)
	}
	r.d.smu.Lock()
	r.d.listErr = &fleet.Error{Kind: fleet.ErrorUnreachable, Message: "the runtime did not answer"}
	r.d.smu.Unlock()
	if code, body := r.read(sess.ID, "host-token"); code != http.StatusGatewayTimeout {
		t.Errorf("failing listing = %d %s", code, body)
	}
	resp, err := http.NewRequest(http.MethodGet, r.srv.URL+"/v1/machines/owner/sessions/"+sess.ID+"/speaker", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.d.smu.Lock()
	r.d.listErr = nil
	r.d.smu.Unlock()
	resp.Header.Set("Authorization", "Bearer host-token")
	answer, err := http.DefaultClient.Do(resp)
	if err != nil {
		t.Fatal(err)
	}
	answer.Body.Close()
	if got := answer.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
}

func TestSpeaker_Outcomes(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("", "")
	r.mustInput(sess.ID, "typed", "alice")

	outcome := func(o fleet.Outcome, announce bool) {
		r.d.answer(func(_ string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
			if announce {
				opts.Writing()
			}
			return fleet.DeliveryReceipt{Outcome: o, Reason: "scripted"}, nil
		})
	}
	outcome(fleet.OutcomeRefused, false)
	r.mustInput(sess.ID, "refused", "")
	r.want(sess.ID, "alice", "after a refusal")

	r.d.answer(func(string, driver.SendOptions) (fleet.DeliveryReceipt, error) {
		return fleet.DeliveryReceipt{}, driver.ErrSessionNotReady
	})
	r.input(sess.ID, "not ready", "", map[string]any{"submit": true, "resumeIfStranded": true})
	r.want(sess.ID, "alice", "after not ready")

	r.d.answer(func(string, driver.SendOptions) (fleet.DeliveryReceipt, error) {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "busy", ClearsByItself: true}, nil
	})
	r.mustInput(sess.ID, "held", "bob")
	r.want(sess.ID, "alice", "while held")
	r.d.answer(nil)
	r.svc.StartHolds()
	r.svc.kickHolds()
	waitFor(t, func() bool { return r.person(sess.ID) == "bob" }, "the release sets the held sender")

	outcome(fleet.OutcomeUnknown, true)
	r.mustInput(sess.ID, "maybe", "bob")
	r.want(sess.ID, "bob", "unknown from the same person")
	r.mustInput(sess.ID, "maybe other", "alice")
	r.want(sess.ID, "", "unknown from another person")

	outcome(fleet.OutcomeQueued, false)
	r.mustInput(sess.ID, "never announced", "alice")
	r.want(sess.ID, "", "accepted and never announced")

	r.d.answer(nil)
	r.mustInput(sess.ID, "back", "alice")
	r.d.answer(func(_ string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
		opts.Writing()
		return fleet.DeliveryReceipt{}, errors.New("the pipe broke")
	})
	r.input(sess.ID, "broken", "", nil)
	r.want(sess.ID, "", "after a driver failure")
}

// nextTurnSpeaker is speakDriver on a runtime that keeps next-turn messages.
type nextTurnSpeaker struct {
	*speakDriver
	*turnBox
}

func (d nextTurnSpeaker) Capabilities() fleet.DriverCapabilities {
	c := d.speakDriver.Capabilities()
	c.DeliversNextTurn = true
	return c
}

// A message kept for the next turn starts none: the name does not change.
func TestSpeaker_NextTurnLeavesTheName(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil, func(d *speakDriver) driver.Driver {
		return nextTurnSpeaker{d, newTurnBox(t, func(string) bool { return true })}
	})
	sess, _ := r.create("", "")
	r.mustInput(sess.ID, "typed", "alice")
	code, raw := r.input(sess.ID, "for later", "bob", map[string]any{"turn": "next"})
	if code != http.StatusOK || !strings.Contains(string(raw), `"deferred"`) {
		t.Fatalf("turn next = %d %s", code, raw)
	}
	r.want(sess.ID, "alice", "after turn next")
}

// A receipt answered from an earlier send wrote nothing: it changes no name,
// and while it is in flight it gives none that another's text replaced.
func TestSpeaker_ARepeatThatWroteNothing(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("", "")
	answer := func(o fleet.Outcome, announce, nothing bool) {
		r.d.answer(func(_ string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
			if announce {
				opts.Writing()
			}
			return fleet.DeliveryReceipt{Outcome: o, NothingWritten: nothing}, nil
		})
	}
	answer(fleet.OutcomeUnknown, true, false)
	r.mustInput(sess.ID, "go on", "alice")
	answer(fleet.OutcomeQueued, true, false)
	r.mustInput(sess.ID, "other text", "")
	var during string
	r.d.answer(func(string, driver.SendOptions) (fleet.DeliveryReceipt, error) {
		during = r.person(sess.ID)
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued, NothingWritten: true}, nil
	})
	r.mustInput(sess.ID, "go on", "alice")
	if during != "" {
		t.Errorf("while the repeat was in flight: %q", during)
	}
	r.want(sess.ID, "", "after the repeat")

	answer(fleet.OutcomeQueued, true, false)
	r.mustInput(sess.ID, "typed", "alice")
	answer(fleet.OutcomeQueued, false, true)
	r.mustInput(sess.ID, "typed again", "")
	r.want(sess.ID, "alice", "a marked repeat over alice")
}

func TestSpeaker_InFlight(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("", "")
	r.mustInput(sess.ID, "agent's turn", "")

	var before, after string
	r.d.answer(func(_ string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
		before = r.person(sess.ID)
		opts.Writing()
		after = r.person(sess.ID)
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
	})
	r.mustInput(sess.ID, "typed", "alice")
	if before != "" || after != "alice" {
		t.Errorf("proven over an agent's turn: before the write %q, after %q", before, after)
	}

	r.d.answer(func(string, driver.SendOptions) (fleet.DeliveryReceipt, error) {
		before = r.person(sess.ID)
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused}, nil
	})
	r.mustInput(sess.ID, "agent refused", "")
	if before != "" {
		t.Errorf("unproven over alice, in flight: %q", before)
	}
	r.want(sess.ID, "alice", "refused unproven send")

	// Two writes that overlapped, by different senders, in both finishing
	// orders.
	for _, first := range []string{"one", "two"} {
		r.d.answer(nil)
		r.mustInput(sess.ID, "reset "+first, "alice")
		started := map[string]chan struct{}{"one": make(chan struct{}), "two": make(chan struct{})}
		let := map[string]chan struct{}{"one": make(chan struct{}), "two": make(chan struct{})}
		r.d.answer(func(text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
			name := text[:3]
			opts.Writing()
			close(started[name])
			<-let[name]
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
		})
		done := map[string]chan struct{}{"one": make(chan struct{}), "two": make(chan struct{})}
		go func() {
			defer close(done["one"])
			r.input(sess.ID, "one "+first, "alice", nil)
		}()
		<-started["one"]
		go func() {
			defer close(done["two"])
			r.input(sess.ID, "two "+first, "bob", nil)
		}()
		<-started["two"]
		r.want(sess.ID, "", "both in flight")
		second := "two"
		if first == "two" {
			second = "one"
		}
		close(let[first])
		<-done[first]
		r.want(sess.ID, "", first+" finished first")
		close(let[second])
		<-done[second]
		r.want(sess.ID, "", "both finished, "+first+" first")
	}
}

// A send waiting its turn to write is not spoiled by one that wrote before it.
func TestSpeaker_ASendStillWaitingIsNotSpoiled(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("", "")
	waiting, let := make(chan struct{}), make(chan struct{})
	r.d.answer(func(text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
		if text == "typed" {
			close(waiting)
			<-let
		}
		return queued(opts)
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.input(sess.ID, "typed", "alice", nil)
	}()
	<-waiting
	r.mustInput(sess.ID, "agent first", "")
	close(let)
	<-done
	r.want(sess.ID, "alice", "alice wrote after the agent")
}

// An announcement after Send returned still wrote.
func TestSpeaker_ALateWriteIsNotIgnored(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("", "")
	var late func()
	r.d.answer(func(_ string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
		late = opts.OnWrite
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown}, nil
	})
	r.mustInput(sess.ID, "given up on", "")
	r.d.answer(nil)
	r.mustInput(sess.ID, "typed", "alice")
	late()
	r.want(sess.ID, "", "after the older text was written")
}

// A driver that writes on its own leaves nobody named.
func TestSpeaker_AnUnaskedWrite(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("", "")
	r.mustInput(sess.ID, "typed", "alice")
	r.d.unasked(sess.ID)
	r.want(sess.ID, "", "after an unasked write")
}

func TestSpeaker_CreatePrompt(t *testing.T) {
	// settle is when the outcome is told: in the create, or after it.
	for _, settle := range []string{"in the create", "after it"} {
		r := newSpeakRig(t, "", nil, nil)
		if settle == "in the create" {
			r.d.inCreate = fleet.OutcomeQueued
		}
		sess, _ := r.create("start on this", "alice")
		r.want(sess.ID, "alice", settle+": after the create")
		if settle == "after it" {
			r.d.prompts.PromptSettled(r.d.deliveries[0], fleet.OutcomeQueued)
			r.want(sess.ID, "alice", settle+": once settled")
		}
		r.d.prompts.PromptSettled(r.d.deliveries[0], fleet.OutcomeUnknown)
		r.want(sess.ID, "alice", settle+": a second report")
		r.mustInput(sess.ID, "then me", "bob")
		r.want(sess.ID, "bob", settle+": a later send")
	}

	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("an agent's prompt", "")
	r.want(sess.ID, "", "unproven prompt")

	// The answer already carries the outcome.
	queuedNow := fleet.OutcomeQueued
	r.d.prompt = fleet.PromptDelivered(queuedNow, "typed")
	sess, _ = r.create("delivered at once", "alice")
	r.want(sess.ID, "alice", "outcome in the answer")

	// Another's text while the prompt is still pending.
	r.d.prompt = nil
	sess, _ = r.create("pending", "alice")
	r.mustInput(sess.ID, "overtakes", "bob")
	r.d.prompts.PromptSettled(r.d.deliveries[len(r.d.deliveries)-1], fleet.OutcomeQueued)
	r.want(sess.ID, "", "prompt overtaken by another's send")
}

func TestSpeaker_Lifecycle(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("", "")
	r.mustInput(sess.ID, "typed", "alice")

	// Rename: the name follows.
	code, raw := labelCall(t, http.MethodPost, r.srv.URL+"/v1/machines/owner/sessions/"+sess.ID+"/rename", "viewer-token", map[string]any{"name": "renamed"}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("rename = %d %s", code, raw)
	}
	r.want("renamed", "alice", "after a rename")

	// A later run under the name.
	r.d.mu.Lock()
	s := r.d.sessions["renamed"]
	later := time.Now().Add(time.Hour)
	s.StartedAt = &later
	r.d.sessions["renamed"] = s
	r.d.mu.Unlock()
	r.want("renamed", "", "a session started after the input")

	// Close, then the same name again.
	other, _ := r.create("", "")
	r.mustInput(other.ID, "typed here", "alice")
	code, raw = labelCall(t, http.MethodDelete, r.srv.URL+"/v1/machines/owner/sessions/"+other.ID, "viewer-token", nil, nil)
	if code != http.StatusAccepted {
		t.Fatalf("close = %d %s", code, raw)
	}
	now := time.Now()
	r.d.mu.Lock()
	r.d.sessions[other.ID] = fleet.Session{SessionRef: fleet.SessionRef{Machine: "owner", ID: other.ID}, StartedAt: &now,
		State: fleet.ObservedState(fleet.StatusIdle, "again", nil)}
	r.d.mu.Unlock()
	r.want(other.ID, "", "closed and the name taken again")

	// A captured exit, and a session a complete listing no longer holds.
	for _, how := range []string{"exit", "vanish"} {
		gone, _ := r.create("", "")
		r.mustInput(gone.ID, "typed "+how, "alice")
		if how == "exit" {
			r.d.exitVia(gone.ID, 0, "")
		} else {
			r.d.vanish(gone.ID)
		}
		if code, raw := labelCall(t, http.MethodGet, r.srv.URL+"/v1/sessions", "host-token", nil, nil); code != http.StatusOK {
			t.Fatalf("list = %d %s", code, raw)
		}
		if _, ok := r.svc.speakers.read(labelKey{"fake", gone.ID}); ok {
			t.Errorf("%s: the name outlived its session", how)
		}
	}
}

func TestSpeaker_AcrossARestart(t *testing.T) {
	dir := t.TempDir()
	creds := credStoreFor(t, t.TempDir())
	r := newSpeakRig(t, dir, nil, creds)
	kept, own := r.create("", "")
	replaced, _ := r.create("", "")
	midway, _ := r.create("", "")
	r.mustInput(kept.ID, "typed", "alice")
	r.mustInput(replaced.ID, "typed too", "alice")
	r.mustInput(replaced.ID, "an agent", "")
	r.mustInput(midway.ID, "typed three", "alice")

	// A stop in the middle of another's delivery: what was saved before the
	// write holds no name for it.
	block, let := make(chan struct{}), make(chan struct{})
	r.d.answer(func(_ string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
		opts.Writing()
		close(block)
		<-let
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.input(midway.ID, "agent in flight", "", nil)
	}()
	<-block
	saved, err := os.ReadFile(filepath.Join(dir, speakerStateName+".json"))
	if err != nil {
		t.Fatal(err)
	}
	close(let)
	<-done
	if !strings.Contains(string(saved), kept.ID) || strings.Contains(string(saved), `"`+replaced.ID+`"`) ||
		strings.Contains(string(saved), `"`+midway.ID+`"`) {
		t.Errorf("saved while another's text was in flight = %s", saved)
	}

	again := newSpeakRig(t, dir, r.iss, creds)
	r.d.mu.Lock()
	for id, s := range r.d.sessions {
		again.d.sessions[id] = s
	}
	r.d.mu.Unlock()
	again.want(kept.ID, "alice", "kept across a restart")
	again.want(replaced.ID, "", "replaced before the restart")
	if code, body := again.read(kept.ID, own); code != http.StatusOK || !strings.Contains(body, `"alice"`) {
		t.Errorf("own read after a restart = %d %s", code, body)
	}
}

func TestSpeaker_NoProofsNoDocument(t *testing.T) {
	dir := t.TempDir()
	r := newSpeakRig(t, dir, nil, nil)
	sess, _ := r.create("a prompt", "")
	r.mustInput(sess.ID, "an agent", "")
	r.want(sess.ID, "", "no proof")
	if _, err := os.Stat(filepath.Join(dir, speakerStateName+".json")); !os.IsNotExist(err) {
		t.Errorf("a machine with no proofs wrote the document: %v", err)
	}
}

// The stranded finisher submits older text: from its write on nobody is named,
// and a look that finishes nothing changes nothing.
func TestSpeaker_TheStrandFinisher(t *testing.T) {
	r := newSpeakRig(t, "", nil, nil)
	sess, _ := r.create("", "")
	r.mustInput(sess.ID, "typed", "alice")

	f := &speakFinisher{}
	f.run = func(func()) (fleet.DeliveryReceipt, bool, error) { return fleet.DeliveryReceipt{}, false, nil }
	r.svc.strands.tracks[strandKey{"fake", sess.ID}] = &strandTrack{backoff: time.Second}
	r.svc.finishOne(r.d, f, strandKey{"fake", sess.ID})
	r.want(sess.ID, "alice", "nothing to finish")

	var during string
	f.run = func(onWrite func()) (fleet.DeliveryReceipt, bool, error) {
		onWrite()
		during = r.person(sess.ID)
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, true, nil
	}
	r.svc.finishOne(r.d, f, strandKey{"fake", sess.ID})
	if during != "" {
		t.Errorf("from the finisher's write on: %q", during)
	}
	r.want(sess.ID, "", "after the finisher")
}

type speakFinisher struct {
	run func(onWrite func()) (fleet.DeliveryReceipt, bool, error)
}

func (f *speakFinisher) StrandedSessions() []string { return nil }

func (f *speakFinisher) FinishStranded(_ context.Context, _ fleet.Request, _ fleet.SessionRef, onWrite func()) (fleet.DeliveryReceipt, bool, error) {
	return f.run(onWrite)
}
