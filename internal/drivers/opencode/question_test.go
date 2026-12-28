package opencode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Structured questions (muster #812): the answer mapping, and the exact requests
// each wire line is sent.

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

func opts(labels ...string) []wireQuestionOption {
	var out []wireQuestionOption
	for _, l := range labels {
		out = append(out, wireQuestionOption{Label: l, Value: l, Description: "about " + l})
	}
	return out
}

// threeQuestions is one single choice, one multiple choice and one that takes no
// words of the caller's own.
func threeQuestions() []wireQuestion {
	return []wireQuestion{
		{Question: "Pick one", Header: "H1", Options: opts("A", "B"), Key: "q0"},
		{Question: "Pick many", Header: "H2", Options: opts("X", "Y"), Multiple: true, Key: "q1"},
		{Question: "Only these", Header: "H3", Options: opts("C", "D"), Custom: no(), Key: "q2"},
	}
}

type write struct{ method, path, body string }

// questionLine is a runtime of one wire line holding one question ask for ses_1.
type questionLine struct {
	name    string
	d       *Driver
	srv     *server
	askID   string
	replyTo write // method and path a reply goes to
	dismiss write // method and path a dismissal goes to

	mu     sync.Mutex
	held   []wireQuestion
	writes []write
	reads  int
	status int // forced status for a write; 0 answers as the line does
}

func (l *questionLine) sent() []write {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]write(nil), l.writes...)
}

func (l *questionLine) setStatus(n int) {
	l.mu.Lock()
	l.status = n
	l.mu.Unlock()
}

func questionLines(t *testing.T, qs []wireQuestion) []*questionLine {
	t.Helper()
	one := &questionLine{name: "1.x", askID: "que_0123456789abcdefghij", held: qs,
		replyTo: write{method: "POST", path: "/question/que_0123456789abcdefghij/reply"},
		dismiss: write{method: "POST", path: "/question/que_0123456789abcdefghij/reject"}}
	two := &questionLine{name: "2.x", askID: "ses_1|frm_1", held: qs,
		replyTo: write{method: "POST", path: "/api/session/ses_1/form/frm_1/reply"},
		dismiss: write{method: "DELETE", path: "/api/session/ses_1/form/frm_1"}}
	for _, l := range []*questionLine{one, two} {
		l := l
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			l.mu.Lock()
			defer l.mu.Unlock()
			switch {
			case r.Method == "GET" && r.URL.Path == "/permission":
				_, _ = w.Write([]byte(`[]`))
			case r.Method == "GET" && r.URL.Path == "/api/permission/request":
				_, _ = w.Write([]byte(`{"data":[]}`))
			case r.Method == "GET" && r.URL.Path == "/question":
				l.reads++
				_ = json.NewEncoder(w).Encode([]wireQuestionAsk{{ID: l.askID, SessionID: "ses_1", Questions: l.held}})
			case r.Method == "GET" && r.URL.Path == "/api/form":
				l.reads++
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{
					"id": "frm_1", "sessionID": "ses_1", "metadata": map[string]any{"kind": "question"},
					"fields": formFields(l.held),
				}}})
			case r.Method == "POST" || r.Method == "DELETE":
				l.writes = append(l.writes, write{r.Method, r.URL.Path, strings.TrimSpace(string(body))})
				switch {
				case l.status != 0:
					w.WriteHeader(l.status)
					_, _ = w.Write([]byte(`{"message":"the runtime's own words"}`))
				case l.name == "2.x":
					w.WriteHeader(http.StatusNoContent)
				default:
					_, _ = w.Write([]byte(`true`))
				}
			default:
				t.Errorf("%s: unexpected %s %s", l.name, r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(ts.Close)
		extra := []Option{WithBaseURL(ts.URL), WithCredential("opencode", "pw"), withStatusTTL(0, 0)}
		if l.name == "2.x" {
			extra = append(extra, withSharedWire2())
		}
		d, err := New(context.Background(), "test-machine", extra...)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(d.stopFeeds)
		l.d, l.srv = d, d.shared
		d.markSeen("ses_1", knownSession{srv: d.shared})
	}
	return []*questionLine{one, two}
}

// formFields is qs as a 2.x question form carries them.
func formFields(qs []wireQuestion) []map[string]any {
	out := []map[string]any{}
	for _, q := range qs {
		typ := "string"
		if q.Multiple {
			typ = "multiselect"
		}
		out = append(out, map[string]any{"key": q.Key, "type": typ, "title": q.Header,
			"description": q.Question, "options": q.Options, "custom": q.custom()})
	}
	return out
}

func (l *questionLine) answer(t *testing.T, resp fleet.Response) fleet.DeliveryReceipt {
	t.Helper()
	rc, err := l.d.answerAsk(context.Background(), l.srv, "ses_1", resp)
	if err != nil {
		t.Fatalf("%s: answerAsk(%+v): %v", l.name, resp, err)
	}
	return rc
}

func (l *questionLine) nonce(i int) string {
	return questionNonce(&wireQuestionAsk{ID: l.askID}, i)
}

func text(s string) *string { return &s }

// What one answer sends, by the kind of question and of answer.
func TestQuestion_OneQuestionSendsWhatWasChosen(t *testing.T) {
	single := threeQuestions()[:1]
	multi := threeQuestions()[1:2]
	for _, tc := range []struct {
		name     string
		qs       []wireQuestion
		resp     fleet.Response
		one, two string
	}{
		{"choice", single, fleet.Response{Choice: 2}, `{"answers":[["B"]]}`, `{"answer":{"q0":"B"}}`},
		{"own words", single, fleet.Response{Text: text("  neither, C  ")},
			`{"answers":[["neither, C"]]}`, `{"answer":{"q0":"neither, C"}}`},
		{"a set", multi, fleet.Response{Choices: []int{2, 1}}, `{"answers":[["X","Y"]]}`, `{"answer":{"q1":["X","Y"]}}`},
		{"a set and words", multi, fleet.Response{Choices: []int{1}, Text: text("Z")},
			`{"answers":[["X","Z"]]}`, `{"answer":{"q1":["X","Z"]}}`},
		{"words alone on a multiple choice", multi, fleet.Response{Text: text("Z")},
			`{"answers":[["Z"]]}`, `{"answer":{"q1":["Z"]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, l := range questionLines(t, tc.qs) {
				tc.resp.Nonce = l.nonce(0)
				rc := l.answer(t, tc.resp)
				if rc.Outcome != fleet.OutcomeSubmitted {
					t.Fatalf("%s: %s (%s), want submitted", l.name, rc.Outcome, rc.Reason)
				}
				want := l.replyTo
				want.body = tc.one
				if l.name == "2.x" {
					want.body = tc.two
				}
				if got := l.sent(); !reflect.DeepEqual(got, []write{want}) {
					t.Errorf("%s: sent %+v, want %+v", l.name, got, want)
				}
			}
		})
	}
}

// An answer that does not fit the question is refused and nothing is sent: an
// option is never picked that the caller did not name.
func TestQuestion_AnAnswerThatDoesNotFitSendsNothing(t *testing.T) {
	qs := threeQuestions()
	for _, tc := range []struct {
		name string
		q    wireQuestion
		resp fleet.Response
	}{
		{"nothing", qs[0], fleet.Response{}},
		{"a set on a single choice", qs[0], fleet.Response{Choices: []int{1}}},
		{"past the last option", qs[0], fleet.Response{Choice: 4}},
		{"the free-text row by number", qs[0], fleet.Response{Choice: 3}},
		{"a bare choice on a multiple choice", qs[1], fleet.Response{Choice: 1}},
		{"nothing on a multiple choice", qs[1], fleet.Response{}},
		{"the free-text row in a set", qs[1], fleet.Response{Choices: []int{1, 3}}},
		{"words where none are taken", qs[2], fleet.Response{Text: text("no")}},
		{"the row that is not there", qs[2], fleet.Response{Choice: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, l := range questionLines(t, []wireQuestion{tc.q}) {
				tc.resp.Nonce = l.nonce(0)
				if rc := l.answer(t, tc.resp); rc.Outcome != fleet.OutcomeRefused {
					t.Errorf("%s: %s (%s), want refused", l.name, rc.Outcome, rc.Reason)
				}
				if got := l.sent(); len(got) != 0 {
					t.Errorf("%s: sent %+v, want nothing", l.name, got)
				}
			}
		})
	}
}

// Several questions are answered one at a time, and the runtime gets ONE reply
// with every answer: a partial one would be taken, and the rest read to the model
// as unanswered.
func TestQuestion_SeveralQuestionsAreSentTogether(t *testing.T) {
	for _, l := range questionLines(t, threeQuestions()) {
		steps := []fleet.Response{{Choice: 1}, {Choices: []int{2}, Text: text("Z")}, {Choice: 2}}
		for i, resp := range steps {
			resp.Nonce = l.nonce(i)
			rc := l.answer(t, resp)
			if rc.Outcome != fleet.OutcomeSubmitted {
				t.Fatalf("%s step %d: %s (%s)", l.name, i, rc.Outcome, rc.Reason)
			}
			if i < 2 {
				if got := l.sent(); len(got) != 0 {
					t.Fatalf("%s step %d: sent %+v before the last answer", l.name, i, got)
				}
				// The same answer sent again is for a question no longer shown.
				if again := l.answer(t, resp); again.Outcome != fleet.OutcomeRefused {
					t.Errorf("%s step %d resent: %s, want refused", l.name, i, again.Outcome)
				}
			}
		}
		want := l.replyTo
		want.body = `{"answers":[["A"],["Y","Z"],["D"]]}`
		if l.name == "2.x" {
			want.body = `{"answer":{"q0":"A","q1":["Y","Z"],"q2":"D"}}`
		}
		if got := l.sent(); !reflect.DeepEqual(got, []write{want}) {
			t.Errorf("%s: sent %+v, want %+v", l.name, got, want)
		}
	}
}

// Without a nonce an answer to one of several questions could be applied to the
// next one, so it is refused. A lone question takes it, and says so.
func TestQuestion_TheNonce(t *testing.T) {
	for _, l := range questionLines(t, threeQuestions()) {
		for _, resp := range []fleet.Response{{Choice: 1}, {Choice: 1, Nonce: l.nonce(1)}, {Cancel: true, Nonce: "other"}} {
			if rc := l.answer(t, resp); rc.Outcome != fleet.OutcomeRefused {
				t.Errorf("%s %+v: %s, want refused", l.name, resp, rc.Outcome)
			}
		}
		if got := l.sent(); len(got) != 0 {
			t.Errorf("%s: sent %+v, want nothing", l.name, got)
		}
	}
	for _, l := range questionLines(t, threeQuestions()[:1]) {
		rc := l.answer(t, fleet.Response{Choice: 1})
		if rc.Outcome != fleet.OutcomeSubmitted || !strings.Contains(rc.Reason, "without a nonce") {
			t.Errorf("%s: %s (%s), want submitted and said to be unverified", l.name, rc.Outcome, rc.Reason)
		}
	}
}

// Two callers answering one question: exactly one answer is kept.
func TestQuestion_TwoAnswersToOneQuestionKeepOne(t *testing.T) {
	for _, l := range questionLines(t, threeQuestions()) {
		var wg sync.WaitGroup
		out := make(chan fleet.Outcome, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rc, err := l.d.answerAsk(context.Background(), l.srv, "ses_1", fleet.Response{Choice: 1, Nonce: l.nonce(0)})
				if err != nil {
					t.Error(err)
				}
				out <- rc.Outcome
			}()
		}
		wg.Wait()
		close(out)
		submitted := 0
		for o := range out {
			if o == fleet.OutcomeSubmitted {
				submitted++
			}
		}
		if submitted != 1 || len(l.d.keptFor("ses_1").answers) != 1 {
			t.Errorf("%s: %d submitted, kept %v; want one", l.name, submitted, l.d.keptFor("ses_1").answers)
		}
	}
}

// What the runtime answers to the reply. A refusal of it drops what was kept, so
// the ask reads from the first question again; a runtime that failed keeps it, and
// the same call can be made again.
func TestQuestion_TheRuntimeRefusesTheReply(t *testing.T) {
	two := threeQuestions()[:2]
	for _, status := range []int{400, 404, 409, 500} {
		for _, l := range questionLines(t, two) {
			l.answer(t, fleet.Response{Choice: 1, Nonce: l.nonce(0)})
			l.setStatus(status)
			last := fleet.Response{Choices: []int{1}, Nonce: l.nonce(1)}
			rc, err := l.d.answerAsk(context.Background(), l.srv, "ses_1", last)
			kept := len(l.d.keptFor("ses_1").answers)
			if status == 500 {
				if err == nil || kept != 1 {
					t.Errorf("%s %d: err %v, kept %d; want an error and the answer kept", l.name, status, err, kept)
				}
				l.setStatus(0)
				if rc := l.answer(t, last); rc.Outcome != fleet.OutcomeSubmitted {
					t.Errorf("%s %d: retried: %s (%s)", l.name, status, rc.Outcome, rc.Reason)
				}
				continue
			}
			if err != nil || rc.Outcome != fleet.OutcomeRefused || kept != 0 {
				t.Errorf("%s %d: %s (%s), err %v, kept %d; want refused and nothing kept",
					l.name, status, rc.Outcome, rc.Reason, err, kept)
			}
		}
	}
}

// Cancel dismisses the whole ask through the line's own route, mid-way or not.
func TestQuestion_CancelDismissesTheAsk(t *testing.T) {
	for _, l := range questionLines(t, threeQuestions()) {
		l.answer(t, fleet.Response{Choice: 1, Nonce: l.nonce(0)})
		rc := l.answer(t, fleet.Response{Cancel: true, Nonce: l.nonce(1)})
		if rc.Outcome != fleet.OutcomeSubmitted {
			t.Fatalf("%s: %s (%s)", l.name, rc.Outcome, rc.Reason)
		}
		if got := l.sent(); !reflect.DeepEqual(got, []write{l.dismiss}) {
			t.Errorf("%s: sent %+v, want %+v", l.name, got, l.dismiss)
		}
		if n := len(l.d.keptFor("ses_1").answers); n != 0 {
			t.Errorf("%s: %d answers kept after a dismissal", l.name, n)
		}
	}
}

// The prompt of each question, as a caller reads it, on both lines.
func TestQuestion_ThePromptAsRead(t *testing.T) {
	for _, l := range questionLines(t, threeQuestions()) {
		ask, err := l.d.pendingQuestion(context.Background(), l.srv, "ses_1")
		if err != nil || ask == nil || !ask.readable() {
			t.Fatalf("%s: %+v, %v", l.name, ask, err)
		}
		first, second, third := questionPrompt(ask, 0), questionPrompt(ask, 1), questionPrompt(ask, 2)
		if !reflect.DeepEqual(first.Options, []string{"A", "B", "Type something"}) || !first.FreeText || first.MultiSelect {
			t.Errorf("%s: first = %+v", l.name, first)
		}
		if !reflect.DeepEqual(second.Options, []string{"[ ] X", "[ ] Y", "[ ] Type something"}) || !second.MultiSelect {
			t.Errorf("%s: second = %+v", l.name, second)
		}
		if !reflect.DeepEqual(third.Options, []string{"C", "D"}) || third.FreeText {
			t.Errorf("%s: third = %+v", l.name, third)
		}
		if first.Question != "Pick one" || first.Kind != "" || first.Selected != 0 || first.Nonce != l.askID+"#0" {
			t.Errorf("%s: first = %+v", l.name, first)
		}
		if second.Tab == nil || *second.Tab != 1 || len(second.Tabs) != 3 ||
			second.Tabs[0].State != fleet.PromptTabAnswered || second.Tabs[1].State != fleet.PromptTabCurrent ||
			second.Tabs[2].State != fleet.PromptTabPending || second.Tabs[2].Header != "H3" {
			t.Errorf("%s: tabs = %+v", l.name, second.Tabs)
		}
		if len(first.OptionDetails) != 3 || first.OptionDetails[1].Description != "about B" ||
			first.OptionDetails[1].Label != "B" {
			t.Errorf("%s: details = %+v", l.name, first.OptionDetails)
		}
	}
	lone := questionPrompt(&wireQuestionAsk{ID: "a", Questions: []wireQuestion{{Question: "one\ntwo", Custom: yes()}}}, 0)
	if lone.Tabs != nil || lone.Tab != nil || lone.Question != "one two" ||
		!reflect.DeepEqual(lone.QuestionLines, []string{"one", "two"}) || lone.OptionDetails != nil {
		t.Errorf("a lone question = %+v", lone)
	}
}

// A form holding a field of a type that was never measured is not half-shown.
func TestQuestion_AnUnknownFieldTypeMakesTheAskUnreadable(t *testing.T) {
	raw, err := wire2QuestionListRoute("/question", []byte(`{"data":[{"id":"frm_1","sessionID":"ses_1",
		"metadata":{"kind":"question"},"fields":[{"key":"q0","type":"string","options":[{"value":"A","label":"A"}]},
		{"key":"q1","type":"boolean"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var out []wireQuestionAsk
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].readable() {
		t.Errorf("out = %+v, want the ask listed and unreadable", out)
	}
}

// State, a listing and the stream all say the same: waiting, on the question to
// answer now, and on the next one once it is answered.
func TestQuestion_StateListAndStreamShowTheQuestionToAnswer(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-812")
	s := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })

	f.setBusy(ref.ID)
	f.emit("session.status", status(ref.ID, "busy"))
	if got := statePayload(t, next(t, s)).State.Status; got != fleet.StatusWorking {
		t.Fatalf("busy -> %s", got)
	}
	f.mu.Lock()
	f.questions = []wireQuestionAsk{{ID: "que_1", SessionID: ref.ID, Questions: threeQuestions()[:2]}}
	f.mu.Unlock()
	f.emit("question.asked", map[string]any{"sessionID": ref.ID})

	check := func(where string, st fleet.SessionState, question string) string {
		t.Helper()
		if st.Status != fleet.StatusWaitingInput || st.WaitingOn != fleet.WaitingPrompt ||
			st.Prompt == nil || st.Prompt.Question != question {
			t.Fatalf("%s: %+v (prompt %+v), want waiting on %q", where, st, st.Prompt, question)
		}
		return st.Prompt.Nonce
	}
	nonce := check("stream", statePayload(t, next(t, s)).State, "Pick one")
	st, err := d.State(context.Background(), testReq, ref)
	if err != nil {
		t.Fatal(err)
	}
	check("State", st, "Pick one")
	list, err := d.List(context.Background(), testReq, driver.ListFilter{})
	if err != nil || len(list.Items()) != 1 {
		t.Fatalf("List: %v, %v", list, err)
	}
	check("List", list.Items()[0].State, "Pick one")

	mustRespond(t, d, ref.ID, fleet.Response{Choice: 1, Nonce: nonce})
	nonce = check("stream after the first", statePayload(t, next(t, s)).State, "Pick many")
	if st, err = d.State(context.Background(), testReq, ref); err != nil {
		t.Fatal(err)
	}
	check("State after the first", st, "Pick many")

	mustRespond(t, d, ref.ID, fleet.Response{Choices: []int{1}, Nonce: nonce})
	f.emit("question.replied", map[string]any{"sessionID": ref.ID})
	if got := statePayload(t, next(t, s)).State.Status; got != fleet.StatusIdle {
		t.Errorf("after the last answer -> %s, want idle", got)
	}
}

// An ask is reported before a question.
func TestQuestion_APermissionAskComesFirst(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := parkOnAsk(t, f, d, "per_1")
	f.mu.Lock()
	f.questions = []wireQuestionAsk{{ID: "que_1", SessionID: ref.ID, Questions: threeQuestions()[:1]}}
	f.mu.Unlock()
	st, err := d.State(context.Background(), testReq, ref)
	if err != nil || st.Prompt == nil || st.Prompt.Kind != fleet.PromptToolPermission {
		t.Fatalf("State = %+v, %v; want the permission ask", st.Prompt, err)
	}
}

// Another session's question is never shown or answered.
func TestQuestion_AnotherSessionsQuestionIsNotThisOnes(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-812")
	f.setBusy(ref.ID)
	f.mu.Lock()
	f.questions = []wireQuestionAsk{{ID: "que_1", SessionID: "ses_somebody_else", Questions: threeQuestions()[:1]}}
	f.mu.Unlock()
	st, err := d.State(context.Background(), testReq, ref)
	if err != nil || st.Status != fleet.StatusWorking || st.Prompt != nil {
		t.Fatalf("State = %+v, %v; want working", st, err)
	}
	if rc := mustRespond(t, d, ref.ID, fleet.Response{Choice: 1}); rc.Outcome != fleet.OutcomeRefused {
		t.Errorf("Respond = %+v, want refused", rc)
	}
}

// The question list is read once per window however often a busy session is
// read, and not at all for an idle one.
func TestQuestion_TheListIsReadOnceAWindowAndNeverForAnIdleSession(t *testing.T) {
	f := newFakeServer(t)
	d, err := newDriverWithOptions(t, f, withStatusTTL(time.Minute, time.Minute))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-812")
	reads := func() (n int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, r := range f.requests {
			if r.path == "/question" {
				n++
			}
		}
		return n
	}
	state := func(times int) {
		for i := 0; i < times; i++ {
			if _, err := d.State(context.Background(), testReq, ref); err != nil {
				t.Fatal(err)
			}
		}
	}
	state(3)
	if n := reads(); n != 0 {
		t.Fatalf("an idle session cost %d question reads", n)
	}
	f.setBusy(ref.ID)
	// Past the settling the create's own write asks for, with nothing kept.
	d.shared.status.mu.Lock()
	d.shared.status.holdUntil = time.Time{}
	d.shared.status.drop()
	d.shared.status.mu.Unlock()
	state(50)
	if n := reads(); n != 1 {
		t.Errorf("50 reads of a busy session cost %d question reads, want 1", n)
	}
}
