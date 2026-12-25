package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/state"
)

// muster #751. A create's audit record ends in what became of its prompt, on
// both machines of a relayed create, and is linked to a session after the fact
// only when the driver names the call that delivered.

// reportingDriver reports a prompt's outcome the way the real drivers do.
// inCreate, when set, is reported before the create answers.
type reportingDriver struct {
	createProofDriver
	omu      sync.Mutex
	outcomes driver.PromptOutcomes
	inCreate fleet.Outcome
	fail     error
}

func (d *reportingDriver) SetPromptOutcomes(p driver.PromptOutcomes) { d.outcomes = p }

func (d *reportingDriver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	sess, err := d.createProofDriver.Create(ctx, req, key, spec)
	d.omu.Lock()
	defer d.omu.Unlock()
	if d.inCreate != "" {
		d.outcomes.PromptSettled(req.DeliveryID, d.inCreate)
	}
	if d.fail != nil {
		return fleet.Session{}, d.fail
	}
	return sess, err
}

func outcomeServer(t *testing.T, d driver.Driver, dir string) (*Service, *httptest.Server) {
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
		t.Cleanup(func() { svc.Close() })
	}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	return svc, srv
}

func outcomeCreate(t *testing.T, srv *httptest.Server, key, prompt string) (int, fleet.Session, string) {
	t.Helper()
	return postCreateProof(t, srv, "owner", "creator-token", key, nil, createPromptBody(prompt))
}

func ownerRecord(t *testing.T, srv *httptest.Server, prompt string) InputRecord {
	t.Helper()
	return createRecordFor(t, srv, "owner", "auditor-token", prompt)
}

func TestCreateAudit_ASettleBeforeTheAnswerIsKept(t *testing.T) {
	d := &reportingDriver{createProofDriver: createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}, inCreate: fleet.OutcomeQueued}
	_, srv := outcomeServer(t, d, "")
	status, sess, raw := outcomeCreate(t, srv, "k", "settled first")
	mustCreated(t, status, raw)
	if r := ownerRecord(t, srv, "settled first"); r.Outcome != "queued" || r.Session != sess.ID {
		t.Errorf("record = %+v, want the reported outcome and the session", r)
	}
}

func TestCreateAudit_ALateSettleReplacesPending(t *testing.T) {
	dir := t.TempDir()
	d := &reportingDriver{createProofDriver: createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}}
	_, srv := outcomeServer(t, d, dir)
	status, sess, raw := outcomeCreate(t, srv, "k", "settled late")
	mustCreated(t, status, raw)
	if r := ownerRecord(t, srv, "settled late"); r.Outcome != inputOutcomePending {
		t.Fatalf("record = %+v, want pending before the prompt settles", r)
	}
	d.outcomes.PromptSettled(d.lastReq(t).DeliveryID, fleet.OutcomeRefused)
	if r := ownerRecord(t, srv, "settled late"); r.Outcome != "refused" || r.Session != sess.ID {
		t.Errorf("record = %+v, want the settled outcome, same session", r)
	}
	// A settled outcome is not replaced by a second report.
	d.outcomes.PromptSettled(d.lastReq(t).DeliveryID, fleet.OutcomeQueued)
	if r := ownerRecord(t, srv, "settled late"); r.Outcome != "refused" {
		t.Errorf("outcome = %q after a second report, want the first", r.Outcome)
	}
	logged := loggedRecords(t, dir)
	if len(logged) != 1 || logged[0].Outcome != "refused" {
		t.Errorf("log = %+v, want the settled outcome on disk", logged)
	}
}

func TestCreateAudit_APendingPromptReadsUnknownAfterARestart(t *testing.T) {
	dir := t.TempDir()
	d := &reportingDriver{createProofDriver: createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}}
	svc, srv := outcomeServer(t, d, dir)
	status, _, raw := outcomeCreate(t, srv, "k", "restarted")
	mustCreated(t, status, raw)
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	_, after := outcomeServer(t, &reportingDriver{createProofDriver: createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}}, dir)
	if r := ownerRecord(t, after, "restarted"); r.Outcome != inputOutcomeUnknown {
		t.Errorf("outcome = %q, want unknown", r.Outcome)
	}
}

func TestCreateAudit_AnErrorAnswerKeepsAReportedOutcomeAndTakesALaterOne(t *testing.T) {
	d := &reportingDriver{createProofDriver: createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}}
	_, srv := outcomeServer(t, d, "")
	d.fail = context.DeadlineExceeded
	if status, _, raw := outcomeCreate(t, srv, "k1", "errored then settled"); status == http.StatusCreated {
		t.Fatalf("create succeeded: %s", raw)
	}
	d.outcomes.PromptSettled(d.lastReq(t).DeliveryID, fleet.OutcomeQueued)
	if r := ownerRecord(t, srv, "errored then settled"); r.Outcome != "queued" || r.Session != "" {
		t.Errorf("record = %+v, want the late outcome and no session", r)
	}
	d.inCreate = fleet.OutcomeQueued
	outcomeCreate(t, srv, "k2", "settled then errored")
	if r := ownerRecord(t, srv, "settled then errored"); r.Outcome != "queued" {
		t.Errorf("outcome = %q, want the reported one, not the error's", r.Outcome)
	}
}

// --- Which call delivered. ---

func replayServer(t *testing.T) (*replayCreateDriver, *Service, *httptest.Server) {
	t.Helper()
	d := newReplayCreateDriver()
	d.names = true
	svc, srv := outcomeServer(t, d, "")
	return d, svc, srv
}

func TestCreateDelivery_AFailedDeliveryIsLinkedByItsReplay(t *testing.T) {
	d, _, srv := replayServer(t)
	d.failAfterDelivery["k"] = true
	if status, _, raw := outcomeCreate(t, srv, "k", "delivered then failed"); status == http.StatusCreated {
		t.Fatalf("create succeeded: %s", raw)
	}
	status, sess, raw := outcomeCreate(t, srv, "k", "delivered then failed")
	mustCreated(t, status, raw)
	// Exactly one record: the replay adds none.
	if r := ownerRecord(t, srv, "delivered then failed"); r.Session != sess.ID {
		t.Errorf("record = %+v, want session %s", r, sess.ID)
	}
}

func TestCreateDelivery_ACallThatDeliveredNothingIsNeverLinked(t *testing.T) {
	// A fails before delivering; B delivers; a replay names B.
	d, _, srv := replayServer(t)
	d.failOnce["k"] = true
	outcomeCreate(t, srv, "k", "never delivered")
	status, _, raw := outcomeCreate(t, srv, "k", "delivered")
	mustCreated(t, status, raw)
	status, _, raw = outcomeCreate(t, srv, "k", "delivered")
	mustCreated(t, status, raw)
	if r := ownerRecord(t, srv, "never delivered"); r.Session != "" {
		t.Errorf("record = %+v, want no session: that call delivered nothing", r)
	}
}

func TestCreateDelivery_TheLinkRules(t *testing.T) {
	queued := fleet.PromptDelivered(fleet.OutcomeQueued, "e")
	newStore := func() (*inputAuditStore, createClaim) {
		a := newInputAuditStore()
		c := a.claimCreate("owner", "k", "h", "", a.now(), InputRecord{Machine: "owner"}, func() proofDecision { return proofDecision{} })
		a.settleCreate(c, "", inputOutcomeError, false)
		return a, c
	}
	a, c := newStore()
	a.linkDelivery(c.id, "", "other", "s1", queued)
	a.linkDelivery(c.id, c.id, "owner", "s1", queued)
	a.linkDelivery("no-such-record", "", "owner", "s1", queued)
	if r := a.byID[c.id]; r.Session != "" {
		t.Errorf("record = %+v, want no link: wrong machine, or the replay's own claim", r)
	}
	a.PromptSettled(c.id, fleet.OutcomeRefused)
	a.linkDelivery(c.id, "", "owner", "s1", queued)
	if r := a.byID[c.id]; r.Session != "" {
		t.Errorf("record = %+v, want no link for a refused prompt", r)
	}

	a, c = newStore()
	a.linkDelivery(c.id, "", "owner", "s1", queued)
	a.linkDelivery(c.id, "", "owner", "s2", queued)
	// The call's own answer arriving after the link: an error, with no session.
	a.settleCreate(c, "", inputOutcomeError, false)
	if r := a.byID[c.id]; r.Session != "s1" || r.Outcome != "queued" {
		t.Errorf("record = %+v, want the first link kept", r)
	}
}

// --- A relayed create. ---

type relayRig struct {
	entry, other, owner *httptest.Server
	ownerSvc            *Service
}

// createMarkHeaders are what an owner built before muster #751 does not send.
var createMarkHeaders = []string{peerkey.CreateDeliveryHeader, peerkey.CreateDeliveredByHeader}

type stripResponse struct{ http.ResponseWriter }

func (s stripResponse) WriteHeader(code int) {
	for _, h := range createMarkHeaders {
		s.Header().Del(h)
	}
	s.ResponseWriter.WriteHeader(code)
}

// newRelayRig wires two entry machines to one owner. oldOwner answers without
// the #751 headers; oldEntry's requests arrive without the delivery id.
func newRelayRig(t *testing.T, d driver.Driver, oldOwner, oldEntry bool, creator ...Principal) relayRig {
	t.Helper()
	ownerSvc := New("owner")
	if err := ownerSvc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	for _, peer := range []fleet.MachineId{"entrybox", "otherbox"} {
		if err := ownerSvc.RegisterPeerDriver(peer, &stub.Driver{}); err != nil {
			t.Fatal(err)
		}
	}
	mux := NewMux(ownerSvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantCreate, GrantRead, GrantActingPerson}},
		{Name: "otherbox", Token: "other-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}})
	rig := relayRig{ownerSvc: ownerSvc}
	rig.owner = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if oldEntry {
			r.Header.Del(peerkey.DeliveryIDHeader)
		}
		if oldOwner {
			w = stripResponse{w}
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(rig.owner.Close)
	entry := func(name, token string) *httptest.Server {
		svc := New(fleet.MachineId(name))
		if err := svc.RegisterLocalDriver("stub", &stub.Driver{}); err != nil {
			t.Fatal(err)
		}
		if err := svc.RegisterPeerDriver("owner", remote.New("owner", rig.owner.URL,
			remote.WithIdentity(token), remote.WithSelf(fleet.MachineId(name)))); err != nil {
			t.Fatal(err)
		}
		principals := append([]Principal{
			{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRelay}},
			{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
		}, creator...)
		srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: principals}))
		t.Cleanup(srv.Close)
		return srv
	}
	rig.entry, rig.other = entry("entrybox", "peer-token"), entry("otherbox", "other-token")
	return rig
}

func (r relayRig) create(t *testing.T, key, prompt string) (int, fleet.Session, string) {
	t.Helper()
	return postCreateProof(t, r.entry, "owner", "creator-token", key, nil, createPromptBody(prompt))
}

func (r relayRig) entryRecords(t *testing.T, prompt string) []InputRecord {
	t.Helper()
	return recordsForPrompt(t, r.entry, "entrybox", "auditor-token", prompt)
}

func (r relayRig) ownerRecords(t *testing.T, prompt string) []InputRecord {
	t.Helper()
	return recordsForPrompt(t, r.owner, "owner", "auditor-token", prompt)
}

// sessions lists the session ids of records, in order.
func sessions(records []InputRecord) []string {
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = r.Session
	}
	return out
}

func namingDriver() *replayCreateDriver {
	d := newReplayCreateDriver()
	d.names = true
	return d
}

func TestRelayedCreate_AFailureIsRecordedOnBothMachines(t *testing.T) {
	d := namingDriver()
	d.failOnce["k"] = true
	rig := newRelayRig(t, d, false, false)
	if status, _, raw := rig.create(t, "k", "relay fails"); status == http.StatusCreated {
		t.Fatalf("create succeeded: %s", raw)
	}
	for name, got := range map[string][]InputRecord{"entry": rig.entryRecords(t, "relay fails"), "owner": rig.ownerRecords(t, "relay fails")} {
		if len(got) != 1 || got[0].Outcome != inputOutcomeError || got[0].Session != "" {
			t.Errorf("%s records = %+v, want one error record", name, got)
		}
	}
}

func TestRelayedCreate_AReplayAddsNoRecordOnEitherMachine(t *testing.T) {
	d := namingDriver()
	rig := newRelayRig(t, d, false, false)
	// Made on the owner itself: the entry machine has no record for this key.
	status, _, raw := postCreateProof(t, rig.owner, "owner", "creator-token", "k", nil, createPromptBody("first text"))
	mustCreated(t, status, raw)
	status, _, raw = rig.create(t, "k", "second text")
	mustCreated(t, status, raw)
	if got := rig.entryRecords(t, "second text"); len(got) != 0 {
		t.Errorf("entry records = %+v, want none for a replay", got)
	}
	if got := rig.ownerRecords(t, "second text"); len(got) != 0 {
		t.Errorf("owner records = %+v, want none for a replay", got)
	}
}

func TestRelayedCreate_ALapsedKeyGetsItsOwnEntryRecord(t *testing.T) {
	d := namingDriver()
	rig := newRelayRig(t, d, false, false)
	status, first, raw := rig.create(t, "k", "lapsed")
	mustCreated(t, status, raw)
	d.mu.Lock()
	d.forget["k"] = true
	d.mu.Unlock()
	status, second, raw := rig.create(t, "k", "lapsed")
	mustCreated(t, status, raw)
	got := sessions(rig.entryRecords(t, "lapsed"))
	if len(got) != 2 || got[0] != first.ID || got[1] != second.ID {
		t.Errorf("entry sessions = %v, want %s then %s", got, first.ID, second.ID)
	}
}

func TestRelayedCreate_ALostAnswerIsLinkedOnTheEntryMachine(t *testing.T) {
	d := namingDriver()
	d.failAfterDelivery["k"] = true
	rig := newRelayRig(t, d, false, false)
	rig.create(t, "k", "lost answer")
	status, sess, raw := rig.create(t, "k", "lost answer")
	mustCreated(t, status, raw)
	for name, got := range map[string][]InputRecord{"entry": rig.entryRecords(t, "lost answer"), "owner": rig.ownerRecords(t, "lost answer")} {
		if len(got) != 1 || got[0].Session != sess.ID {
			t.Errorf("%s records = %+v, want the one record linked to %s", name, got, sess.ID)
		}
		if len(got) == 1 && got[0].RelayedID != "" {
			t.Errorf("%s read carries relayedId %q", name, got[0].RelayedID)
		}
	}
}

// Both entry machines hold a record under the same local id, made from the
// owner and the key. Only the one that delivered is told which.
func TestRelayedCreate_AnotherPeersReplayLinksNothing(t *testing.T) {
	d := namingDriver()
	d.failOnce["k"] = true
	rig := newRelayRig(t, d, false, false)
	other := func(prompt string) {
		postCreateProof(t, rig.other, "owner", "creator-token", "k", nil, createPromptBody(prompt))
	}
	other("other's undelivered")
	d.mu.Lock()
	d.failAfterDelivery["k"] = true
	d.mu.Unlock()
	rig.create(t, "k", "entry's delivered")
	other("other's retry")
	got := recordsForPrompt(t, rig.other, "otherbox", "auditor-token", "other's undelivered")
	if len(got) != 1 || got[0].Session != "" {
		t.Errorf("otherbox records = %+v, want no session: its call delivered nothing", got)
	}
}

func TestRelayedCreate_ARepeatThatAskedNothingAddsNoRecord(t *testing.T) {
	d := &reportingDriver{createProofDriver: createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}}
	rig := newRelayRig(t, d, false, false)
	status, _, raw := rig.create(t, "k", "asked once")
	mustCreated(t, status, raw)
	d.omu.Lock()
	d.fail = &fleet.Error{Kind: fleet.ErrorUnreachable, Message: "not settled yet", AskedNothing: true}
	d.omu.Unlock()
	rig.create(t, "k", "asked once")
	if got := rig.entryRecords(t, "asked once"); len(got) != 1 {
		t.Errorf("entry records = %+v, want only the first call's", got)
	}
	if got := rig.ownerRecords(t, "asked once"); len(got) != 1 {
		t.Errorf("owner records = %+v, want only the first call's", got)
	}
}

func TestRelayedCreate_AGrantHolderIsHumanAtTheOwner(t *testing.T) {
	listed := Principal{Name: "webui", Token: "webui-token", Grants: []Grant{GrantCreate, GrantRelay, GrantActingPerson}, HumanRelayFor: []string{listedPerson}}
	typed := Principal{Name: "typed", Token: "typed-token", Grants: []Grant{GrantCreate, GrantRelay, GrantHumanRelay}}
	for name, tc := range map[string]struct {
		token   string
		headers map[string]string
	}{
		"the grant":       {"typed-token", nil},
		"a listed person": {"webui-token", actingHeaders("u-1", "idp-a")},
	} {
		d := namingDriver()
		rig := newRelayRig(t, d, false, false, listed, typed)
		status, _, raw := postCreateProof(t, rig.entry, "owner", tc.token, "k", tc.headers, createPromptBody("human"))
		mustCreated(t, status, raw)
		got := rig.ownerRecords(t, "human")
		if len(got) != 1 || !got[0].HumanRelay || got[0].Via != inputViaPeer {
			t.Errorf("%s: owner records = %+v, want a human turn asserted by the peer", name, got)
		}
	}
}

func TestRelayedCreate_ACallersOwnRelayHeadersAreIgnored(t *testing.T) {
	plain := Principal{Name: "agent", Token: "agent-token", Grants: []Grant{GrantCreate, GrantRelay}}
	rig := newRelayRig(t, namingDriver(), false, false, plain)
	status, _, raw := postCreateProof(t, rig.entry, "owner", "agent-token", "k", map[string]string{
		humanRelayHeader: "1", peerkey.DeliveryIDHeader: peerkey.EncodeExtension([]byte("forged")),
	}, createPromptBody("forged"))
	mustCreated(t, status, raw)
	for name, got := range map[string][]InputRecord{"entry": rig.entryRecords(t, "forged"), "owner": rig.ownerRecords(t, "forged")} {
		if len(got) != 1 || got[0].HumanRelay {
			t.Errorf("%s records = %+v, want an ordinary caller", name, got)
		}
	}
	// A direct caller of the owner that is no peer gets no relayed id stored.
	status, _, raw = postCreateProof(t, rig.owner, "owner", "creator-token", "k2", map[string]string{
		peerkey.DeliveryIDHeader: peerkey.EncodeExtension([]byte("forged")),
	}, createPromptBody("direct"))
	mustCreated(t, status, raw)
	rig.ownerSvc.inputAudit.mu.Lock()
	defer rig.ownerSvc.inputAudit.mu.Unlock()
	for _, r := range rig.ownerSvc.inputAudit.recs {
		if r.RelayedID != "" && (r.Direction != "relayed-in" || r.RelayedID == "entrybox/forged") {
			t.Errorf("record = %+v, want no relayed id a caller chose", r)
		}
	}
}

// An owner built before #751 says neither whether it replayed nor who delivered.
func TestRelayedCreate_AnOwnerThatSendsNoMark(t *testing.T) {
	d := namingDriver()
	rig := newRelayRig(t, d, true, false)
	status, first, raw := rig.create(t, "k", "old owner")
	mustCreated(t, status, raw)
	// A repeat of a key already seen with a session adds nothing, as before.
	status, _, raw = rig.create(t, "k", "old owner")
	mustCreated(t, status, raw)
	if got := sessions(rig.entryRecords(t, "old owner")); len(got) != 1 || got[0] != first.ID {
		t.Errorf("entry sessions = %v, want only %s", got, first.ID)
	}
	// After a call that failed, the repeat's text keeps a record, with no
	// session: whose text the session has is not known.
	d.mu.Lock()
	d.failAfterDelivery["k2"] = true
	d.mu.Unlock()
	rig.create(t, "k2", "old owner, lost answer")
	status, _, raw = rig.create(t, "k2", "old owner, lost answer")
	mustCreated(t, status, raw)
	got := rig.entryRecords(t, "old owner, lost answer")
	if len(got) != 2 || got[0].Session != "" || got[1].Session != "" || got[1].Outcome != inputOutcomeUnknown {
		t.Errorf("entry records = %+v, want two without a session", got)
	}
}

// An entry machine built before #751 sends no delivery id: the owner links its
// own record and has nothing to tell that peer.
func TestRelayedCreate_AnEntryThatSendsNoDeliveryID(t *testing.T) {
	d := namingDriver()
	d.failAfterDelivery["k"] = true
	rig := newRelayRig(t, d, false, true)
	rig.create(t, "k", "old entry")
	status, sess, raw := rig.create(t, "k", "old entry")
	mustCreated(t, status, raw)
	if got := rig.ownerRecords(t, "old entry"); len(got) != 1 || got[0].Session != sess.ID {
		t.Errorf("owner records = %+v, want its own record linked", got)
	}
	if got := rig.entryRecords(t, "old entry"); len(got) != 1 || got[0].Session != "" {
		t.Errorf("entry records = %+v, want no session", got)
	}
}

// The entry machine's record id is kept in the log for that peer alone, so the
// API description must not offer it as part of a record.
func TestCreateAudit_APIDescriptionOmitsThePeersRecordID(t *testing.T) {
	for _, f := range jsonFields(reflect.TypeFor[InputRecord]()) {
		if f.name == "relayedId" {
			t.Fatal("relayedId is described as a field of an input record")
		}
	}
}

// muster #751. A record left at "error" by a lost answer is not linked by a
// replay that says the prompt was refused.
func TestCreateDelivery_AReplayOfARefusedPromptLinksNothing(t *testing.T) {
	a := newInputAuditStore()
	c := a.claimCreate("owner", "k", "h", "", a.now(), InputRecord{Machine: "owner"}, func() proofDecision { return proofDecision{} })
	a.settleCreate(c, "", inputOutcomeError, false)
	a.linkDelivery(c.id, "", "owner", "s1", fleet.PromptDelivered(fleet.OutcomeRefused, "e"))
	if r := a.byID[c.id]; r.Session != "" || r.Outcome != inputOutcomeError {
		t.Errorf("record = %+v, want it unchanged", r)
	}
}

// With an owner that sends no mark, the entry service restarts between a failed
// call and its retry: the retry's record is kept, as without the restart.
func TestRelayedCreate_AnOwnerThatSendsNoMark_RetryAfterARestart(t *testing.T) {
	for name, firstSession := range map[string]string{"the key has no session": "", "the key has a session": "s1"} {
		dir := t.TempDir()
		open := func() *Service {
			st, err := state.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			s, err := NewWithState("entry", st)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		claim := func(s *Service) createClaim {
			return s.inputAudit.claimCreate("owner", "k", "h", "", s.inputAudit.now(),
				InputRecord{Machine: "owner", SHA256: "h"}, func() proofDecision { return proofDecision{} })
		}
		s := open()
		s.inputAudit.settleUnmarked(claim(s), firstSession, inputOutcomeError)
		s.Close()
		s = open()
		s.inputAudit.settleUnmarked(claim(s), "s1", "queued")

		want := []string{"", ""}
		if firstSession != "" {
			want = []string{"s1"}
		}
		var got []string
		for _, r := range s.inputAudit.recs {
			got = append(got, r.Session)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: record sessions = %q, want %q", name, got, want)
		}
		if last := s.inputAudit.recs[len(s.inputAudit.recs)-1]; firstSession == "" && last.Outcome != inputOutcomeUnknown {
			t.Errorf("%s: the retry's record reads %q, want unknown", name, last.Outcome)
		}
		s.Close()
	}
}

// An exact retry takes the key's first decision. What was already reported about
// the retry's own prompt stays.
func TestCreateAudit_ALentDecisionKeepsTheReportedOutcome(t *testing.T) {
	a := newInputAuditStore()
	claim := func(d proofDecision) createClaim {
		return a.claimCreate("owner", "k", "h", "header", a.now(), InputRecord{Machine: "owner", SHA256: "h"}, func() proofDecision { return d })
	}
	first := claim(proofDecision{Valid: true, Claims: humanproof.Claims{Person: "p", Iss: "i"}})
	a.settleCreate(first, "", inputOutcomeError, false)
	retry := claim(proofDecision{Refused: humanproof.CodeReplayed})
	a.PromptSettled(retry.id, fleet.OutcomeQueued)
	a.settleCreate(retry, "s1", inputOutcomePending, false)

	r := a.byID[retry.id]
	if r.Via != inputViaProof || r.Session != "s1" || r.Outcome != string(fleet.OutcomeQueued) {
		t.Errorf("record = %+v, want the proof, s1 and queued", r)
	}
}

// The owner names a peer's record only for the session that record is of, and
// only to the peer it came from.
func TestCreateDelivery_TheOwnerChecksSessionAndPeerBeforeNamingARecord(t *testing.T) {
	a := newInputAuditStore()
	c := a.claimCreate("owner", "k", "h", "", a.now(), InputRecord{Machine: "owner", RelayedID: "entrybox/d1"},
		func() proofDecision { return proofDecision{} })
	a.settleCreate(c, "s1", inputOutcomePending, false)
	for _, tc := range []struct{ peer, session, want string }{
		{"entrybox", "s1", "d1"}, {"entrybox", "s2", ""}, {"entrybox", "", ""}, {"otherbox", "s1", ""},
	} {
		if got := a.relayedDelivery(c.id, tc.peer, tc.session); got != tc.want {
			t.Errorf("relayedDelivery(%s, %q) = %q, want %q", tc.peer, tc.session, got, tc.want)
		}
	}
}
