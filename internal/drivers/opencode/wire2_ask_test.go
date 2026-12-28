package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #700: the permission and question routes on the 2.x wire. The call
// sites in permission.go ask in their 1.x shapes; these run them against a
// stand-in 2.x server and assert that (a) the request the server saw is the 2.x
// one, and (b) the answer the caller decodes is the 1.x one. No real binary is
// needed (wire2_exchange_test.go's reasoning).

func TestWire2Ask_PendingAskReadsThePermissionRequestList(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path != "/api/permission/request" {
			t.Errorf("the 2.x server was asked %q, want /api/permission/request", path)
		}
		w.Write([]byte(`{"data":[{"action":"shell","id":"per_1","resources":["echo hi"],"save":["echo *"],"sessionID":"ses_1","source":{"type":"tool"}}]}`))
	}}
	d, srv := newWire2Driver(t, s)

	ask, err := d.pendingAsk(context.Background(), srv, "ses_1")
	if err != nil {
		t.Fatalf("pendingAsk: %v", err)
	}
	if ask == nil {
		t.Fatalf("pendingAsk found nothing, want the held ask")
	}
	if ask.SessionID != "ses_1" || ask.Permission != "shell" {
		t.Errorf("ask = %+v, want shell on ses_1", ask)
	}
	if len(ask.Patterns) != 1 || ask.Patterns[0] != "echo hi" {
		t.Errorf("patterns = %v, want [echo hi] (2.x `resources`)", ask.Patterns)
	}
	// The id names both halves so the reply route can name the session.
	if ask.ID != "ses_1|per_1" {
		t.Errorf("ask id = %q, want the session and request ids joined", ask.ID)
	}
}

func TestWire2Ask_PendingAskIsNilForASessionNotListed(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[{"action":"shell","id":"per_1","resources":[],"sessionID":"ses_2"}]}`))
	}}
	d, srv := newWire2Driver(t, s)

	ask, err := d.pendingAsk(context.Background(), srv, "ses_1")
	if err != nil {
		t.Fatalf("pendingAsk: %v", err)
	}
	if ask != nil {
		t.Errorf("pendingAsk found %+v for a session with no ask", ask)
	}
}

// A form is a question only when its metadata.kind says so; the ones that are
// not are dropped, and a question is never made up for one.
func TestWire2Ask_PendingQuestionKeepsOnlyTheQuestionForms(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path != "/api/form" {
			t.Errorf("the 2.x server was asked %q, want /api/form", path)
		}
		w.Write([]byte(`{"data":[
			{"id":"frm_1","sessionID":"ses_1","metadata":{"kind":"question"}},
			{"id":"frm_2","sessionID":"ses_1","metadata":{"kind":"approval"}},
			{"id":"frm_3","sessionID":"ses_2","metadata":{"kind":"question"}}
		]}`))
	}}
	d, srv := newWire2Driver(t, s)

	for sid, want := range map[string]string{"ses_1": "ses_1|frm_1", "ses_2": "ses_2|frm_3", "ses_3": ""} {
		q, err := d.pendingQuestion(context.Background(), srv, sid)
		if err != nil {
			t.Fatalf("pendingQuestion(%s): %v", sid, err)
		}
		got := ""
		if q != nil {
			got = q.ID
		}
		if got != want {
			t.Errorf("pendingQuestion(%s) = %q, want %q", sid, got, want)
		}
	}
}

// Answering an ask names the session in the path (2.x wants it there; the 1.x
// route does not), sends the reply word as `decision`, and reads the empty 204
// as the runtime accepting without a verdict.
func TestWire2Ask_AnswerSendsTheDecisionToTheSessionScopedRoute(t *testing.T) {
	var sawReply bool
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/permission/request":
			w.Write([]byte(`{"data":[{"action":"shell","id":"per_1","resources":["echo hi"],"sessionID":"ses_1"}]}`))
		case "/api/session/ses_1/permission/per_1/reply":
			sawReply = true
			w.WriteHeader(http.StatusNoContent) // 204, no body, as 2.x answers
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}}
	d, srv := newWire2Driver(t, s)

	rec, err := d.answerAsk(context.Background(), srv, "ses_1", fleet.Response{Choice: 1, Nonce: "ses_1|per_1"})
	if err != nil {
		t.Fatalf("answerAsk: %v", err)
	}
	if rec.Outcome != fleet.OutcomeSubmitted {
		t.Errorf("outcome = %q, want submitted", rec.Outcome)
	}
	if !sawReply {
		t.Fatalf("the reply never reached the session-scoped route")
	}
	if s.lastPath != "/api/session/ses_1/permission/per_1/reply" {
		t.Errorf("last path = %q", s.lastPath)
	}
	var sent map[string]string
	if err := json.Unmarshal([]byte(s.lastBody), &sent); err != nil {
		t.Fatalf("reply body %q is not JSON: %v", s.lastBody, err)
	}
	if sent["decision"] != "once" {
		t.Errorf("the decision sent was %q, want once (choice 1)", sent["decision"])
	}
}

// A question form this driver cannot read (no fields) is a typed refusal — it is
// never mapped onto a guessed choice (§5.6). This runs through the question route
// translation, so it proves the translated list is what the refusal reads.
func TestWire2Ask_AnswerRefusesAQuestionItCannotRead(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/permission/request":
			w.Write([]byte(`{"data":[]}`))
		case "/api/form":
			w.Write([]byte(`{"data":[{"id":"frm_1","sessionID":"ses_1","metadata":{"kind":"question"}}]}`))
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}}
	d, srv := newWire2Driver(t, s)

	_, err := d.answerAsk(context.Background(), srv, "ses_1", fleet.Response{Choice: 1})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("answering a question gave %v, want fleet.ErrorUnsupported", err)
	}
	if !strings.Contains(err.Error(), "structured question") {
		t.Errorf("the refusal does not name the question: %v", err)
	}
}

// The route translations on their own: the answer the runtime gave is reshaped
// to the 1.x shape the caller decodes, and a body the translator does not
// recognise is handed back rather than guessed at.
func TestWire2Ask_RouteTranslations(t *testing.T) {
	// The permission list: `action` -> permission, `resources` -> patterns.
	perm, err := wire2PermissionListRoute("/permission", []byte(
		`{"data":[{"action":"bash","id":"per_9","resources":["ls -la","pwd"],"sessionID":"ses_9"}]}`))
	if err != nil {
		t.Fatalf("permission list: %v", err)
	}
	var asks []wirePermissionAsk
	if err := json.Unmarshal(perm, &asks); err != nil {
		t.Fatalf("the translated permission list is not JSON: %v (%s)", err, perm)
	}
	if len(asks) != 1 || asks[0].ID != "ses_9|per_9" || asks[0].Permission != "bash" {
		t.Fatalf("translated ask = %+v", asks)
	}
	if len(asks[0].Patterns) != 2 || asks[0].Patterns[0] != "ls -la" {
		t.Errorf("patterns = %v, want the 2.x resources", asks[0].Patterns)
	}

	// The question list keeps only the question kinds.
	qs, err := wire2QuestionListRoute("/question", []byte(
		`{"data":[{"id":"frm_1","sessionID":"ses_1","metadata":{"kind":"question"}},{"id":"frm_2","sessionID":"ses_1","metadata":{"kind":"other"}}]}`))
	if err != nil {
		t.Fatalf("question list: %v", err)
	}
	var out []wireQuestionAsk
	if err := json.Unmarshal(qs, &out); err != nil {
		t.Fatalf("the translated question list is not JSON: %v (%s)", err, qs)
	}
	if len(out) != 1 || out[0].ID != "ses_1|frm_1" || out[0].SessionID != "ses_1" {
		t.Errorf("translated question list = %+v, want only the question form", out)
	}

	// An unrecognised body is handed back untouched, not guessed into a shape.
	raw := []byte(`{"unexpected":true}`)
	back, err := wire2QuestionListRoute("/question", raw)
	if err != nil {
		t.Fatalf("question list passthrough: %v", err)
	}
	if string(back) != string(raw) {
		t.Errorf("an unrecognised body was rewritten: %s", back)
	}

	// The empty 204 reply becomes the 1.x null, so a *bool stays nil (accepted,
	// nothing reported back).
	for _, in := range [][]byte{nil, {}} {
		got, err := wire2AcceptRoute("/permission/x/reply", in)
		if err != nil {
			t.Fatalf("accept route: %v", err)
		}
		if string(got) != "null" {
			t.Errorf("an empty reply body became %q, want null", got)
		}
	}
}
