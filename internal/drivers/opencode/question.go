package opencode

import (
	"context"
	"errors"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"

	fleet "github.com/futurelastic/muster"
)

// Structured questions (muster #812).
//
// The runtime's `question` tool stops a turn on an ask that holds one or more
// questions, each a single or a multiple choice, each usually open to words of
// the caller's own. Both wire lines take ONE reply for the whole ask, and both
// accept a reply that answers only some of it: the model is then told the rest is
// "Unanswered" (measured on 1.19.6 and 2.6.6). So this driver shows one question
// at a time, keeps the earlier answers in memory, and sends nothing until the
// last one is answered. A service restart loses what was kept, and the prompt
// reads question 1 again, which is the truth: the runtime was told nothing.
//
// The shape a caller sees is the API's own question prompt (no kind, multiSelect,
// freeText, tabs), so nothing here needs a field of its own.

// wireQuestionAsk is one entry of GET /question: an ask the runtime is waiting
// on. The 2.x form list is translated into this shape (wire2_ask.go).
type wireQuestionAsk struct {
	ID        string         `json:"id"`
	SessionID string         `json:"sessionID"`
	Questions []wireQuestion `json:"questions,omitempty"`
}

type wireQuestion struct {
	Question string               `json:"question"`
	Header   string               `json:"header"`
	Options  []wireQuestionOption `json:"options"`
	Multiple bool                 `json:"multiple,omitempty"`
	// Custom is whether words of the caller's own are taken. Absent means they
	// are, which is the 1.x tool's own default.
	Custom *bool `json:"custom,omitempty"`
	// Key names the question in a 2.x reply; empty on 1.x, which answers by
	// position.
	Key string `json:"key,omitempty"`
}

type wireQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	// Value is what a 2.x reply carries for this option; empty on 1.x, where
	// the label is the answer.
	Value string `json:"value,omitempty"`
}

func (q wireQuestion) custom() bool { return q.Custom == nil || *q.Custom }

// readable reports whether this driver can show and answer every question of the
// ask. One that cannot be is never half-shown.
func (a *wireQuestionAsk) readable() bool {
	if len(a.Questions) == 0 {
		return false
	}
	for _, q := range a.Questions {
		if len(q.Options) == 0 && !q.custom() {
			return false
		}
	}
	return true
}

// keptAnswers is what a session's caller has answered of an ask that has not been
// sent yet: one entry per answered question, in order.
type keptAnswers struct {
	askID   string
	answers [][]string
}

// at is the index of the question of ask to show now.
func (k keptAnswers) at(ask *wireQuestionAsk) int {
	if k.askID != ask.ID || len(k.answers) >= len(ask.Questions) {
		return 0
	}
	return len(k.answers)
}

// freeTextRow is the label of the row that takes the caller's own words: the text
// the API documents for it, which the service also reads to tell an agent's own
// question from a menu it may answer by itself.
const freeTextRow = "Type something"

// Bounds on the agent's own words in a prompt.
const (
	questionTextMax        = 4000
	questionLabelMax       = 500
	questionDescriptionMax = 1000
)

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// questionNonce names one question of one ask, so an answer to the first cannot
// be applied to the second.
func questionNonce(ask *wireQuestionAsk, i int) string {
	return ask.ID + "#" + strconv.Itoa(i)
}

// questionPrompt is question i of ask as a caller reads it.
func questionPrompt(ask *wireQuestionAsk, i int) *fleet.SessionPrompt {
	q := ask.Questions[i]
	p := &fleet.SessionPrompt{
		MultiSelect: q.Multiple,
		FreeText:    q.custom(),
		Nonce:       questionNonce(ask, i),
	}
	var rows []string
	for _, row := range strings.Split(q.Question, "\n") {
		if row = strings.TrimSpace(row); row != "" {
			rows = append(rows, row)
		}
	}
	p.Question = strings.Join(rows, " ")
	if len([]rune(p.Question)) > questionTextMax {
		p.Question = clipRunes(p.Question, questionTextMax)
	} else {
		p.QuestionLines = rows
	}

	box := ""
	if q.Multiple {
		box = "[ ] "
	}
	details := false
	for _, o := range q.Options {
		label := box + clipRunes(o.Label, questionLabelMax)
		p.Options = append(p.Options, label)
		p.OptionDetails = append(p.OptionDetails, fleet.PromptOptionDetail{
			Label: label, Description: clipRunes(o.Description, questionDescriptionMax),
		})
		details = details || o.Description != ""
	}
	if q.custom() {
		p.Options = append(p.Options, box+freeTextRow)
		p.OptionDetails = append(p.OptionDetails, fleet.PromptOptionDetail{Label: box + freeTextRow})
	}
	if !details {
		p.OptionDetails = nil
	}

	if len(ask.Questions) > 1 {
		for j, other := range ask.Questions {
			state := fleet.PromptTabPending
			switch {
			case j < i:
				state = fleet.PromptTabAnswered
			case j == i:
				state = fleet.PromptTabCurrent
			}
			p.Tabs = append(p.Tabs, fleet.PromptTab{Header: clipRunes(other.Header, questionLabelMax), State: state})
		}
		tab := i
		p.Tab = &tab
	}
	return p
}

// blockedOnQuestion is the state of a session whose turn is stopped on question i
// of ask.
func blockedOnQuestion(ask *wireQuestionAsk, i int) fleet.SessionState {
	st := fleet.ObservedState(fleet.StatusWaitingInput,
		"the runtime holds a question for this session; its turn cannot end until it is answered or dismissed", nil)
	st.WaitingOn = fleet.WaitingPrompt
	st.Prompt = questionPrompt(ask, i)
	return st
}

// questionAnswer is what resp says about one question, as the runtime takes it.
// A non-empty why is a refusal: the answer does not fit the question, and nothing
// is guessed from it.
func questionAnswer(q wireQuestion, resp fleet.Response) (answer []string, why string) {
	listed := len(q.Options)
	rows := listed
	if q.custom() {
		rows++
	}
	pick := func(n int) (string, string) {
		switch {
		case n > rows:
			return "", "no such option on this prompt"
		case n > listed:
			return "", "option " + strconv.Itoa(n) + " is the free-text row: send text with the words"
		}
		o := q.Options[n-1]
		if o.Value != "" {
			return o.Value, ""
		}
		return o.Label, ""
	}
	if resp.Text != nil && !q.custom() {
		return nil, "this question takes no words of the caller's own: choose a listed option"
	}

	if q.Multiple {
		if resp.Choice != 0 {
			return nil, "this is a multi-select question: answer it with choices (every option to tick), not choice"
		}
		if len(resp.Choices) == 0 && resp.Text == nil {
			return nil, "a multi-select question has no default to accept: answer with choices, text, or both"
		}
		picks := slices.Clone(resp.Choices)
		slices.Sort(picks)
		for _, n := range picks {
			v, why := pick(n)
			if why != "" {
				return nil, why
			}
			answer = append(answer, v)
		}
		if resp.Text != nil {
			answer = append(answer, strings.TrimSpace(*resp.Text))
		}
		return answer, ""
	}

	switch {
	case len(resp.Choices) > 0:
		return nil, "this is a single-choice question: answer it with choice, not choices"
	case resp.Text != nil:
		return []string{strings.TrimSpace(*resp.Text)}, ""
	case resp.Choice < 1:
		return nil, "this question highlights nothing, so there is no default to accept: answer with choice or text"
	}
	v, why := pick(resp.Choice)
	if why != "" {
		return nil, why
	}
	return []string{v}, ""
}

// questionReply is the body of POST /question/{id}/reply. keys and multiple are
// what the 2.x translation needs to name each answer (wire2_ask.go); they are not
// part of the 1.x body.
type questionReply struct {
	Answers  [][]string `json:"answers"`
	keys     []string
	multiple []bool
}

// pendingQuestion returns the oldest question ask the runtime holds for session
// id, or nil when the read succeeded and there is none. Like pendingAsk it is
// never served from memory: an answer must go to the ask that exists now.
func (d *Driver) pendingQuestion(ctx context.Context, srv *server, id string) (*wireQuestionAsk, error) {
	asks, err := d.fetchQuestions(ctx, srv)
	if err != nil {
		return nil, err
	}
	return questionListedFor(asks, id), nil
}

// fetchQuestions is GET /question. A runtime with no such endpoint holds none.
func (d *Driver) fetchQuestions(ctx context.Context, srv *server) ([]wireQuestionAsk, error) {
	var asks []wireQuestionAsk
	if err := d.do(ctx, srv, "GET", "/question", nil, &asks); err != nil && !isNotFound(err) {
		return nil, err
	}
	return asks, nil
}

func questionListedFor(asks []wireQuestionAsk, id string) *wireQuestionAsk {
	for i := range asks {
		if asks[i].SessionID == id {
			a := asks[i] // a copy: the list may be shared
			return &a
		}
	}
	return nil
}

// keptFor is what has been answered of session id's ask and not yet sent.
func (d *Driver) keptFor(id string) keptAnswers {
	k, _ := d.wasSeen(id)
	return k.kept
}

// keep records answer as the answer to question i of ask, if that is still the
// question to answer. Two callers answering one question cannot both be kept.
func (d *Driver) keep(id string, ask *wireQuestionAsk, i int, answer []string) (kept bool) {
	d.refreshSeen(id, func(k *knownSession) {
		if k.kept.at(ask) != i {
			return
		}
		var answers [][]string
		if i > 0 {
			answers = slices.Clone(k.kept.answers)
		}
		k.kept = keptAnswers{askID: ask.ID, answers: append(answers, answer)}
		kept = true
	})
	return kept
}

func (d *Driver) dropKept(id string) {
	d.refreshSeen(id, func(k *knownSession) { k.kept = keptAnswers{} })
}

// answerQuestion applies resp to the question ask holds for session id. resp has
// passed Validate.
func (d *Driver) answerQuestion(ctx context.Context, srv *server, id string, ask *wireQuestionAsk, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	refuse := func(reason string) (fleet.DeliveryReceipt, error) {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: reason}, nil
	}
	if !ask.readable() {
		return fleet.DeliveryReceipt{}, &fleet.Error{
			Kind: fleet.ErrorUnsupported,
			Message: "respond: the runtime is holding a structured question for this session in a form this " +
				"driver cannot read, and it is never mapped onto a guessed choice (§5.6). Interrupt the session " +
				"to abandon the turn",
			Machine: d.machine,
		}
	}
	i := d.keptFor(id).at(ask)
	if resp.Nonce != "" && resp.Nonce != questionNonce(ask, i) {
		return refuse("the question changed since it was read; answering now would answer a different " +
			"one. Nothing was sent")
	}
	unverified := ""
	if resp.Nonce == "" {
		unverified = "; answered without a nonce, so nothing verified the question had not changed " +
			"since it was read"
	}

	if resp.Cancel {
		method, path := "POST", "/question/"+url.PathEscape(ask.ID)+"/reject"
		if srv.wire == wire2 {
			method, path = "DELETE", "/question/"+url.PathEscape(ask.ID)
		}
		switch err := d.do(ctx, srv, method, path, nil, nil); {
		case err == nil:
		case isNotFound(err) || isInvalid(err):
			d.dropKept(id)
			return refuse("the question was resolved before this dismissal arrived; nothing was applied")
		default:
			return fleet.DeliveryReceipt{}, err
		}
		d.dropKept(id)
		d.endWait(id) // muster #733
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted,
			Reason: "dismissed the question; no answer was given" + unverified}, nil
	}

	total := len(ask.Questions)
	if resp.Nonce == "" && total > 1 {
		return refuse("this ask holds " + strconv.Itoa(total) + " questions, so an answer must say which " +
			"one it is for: send the nonce of the prompt that was read")
	}
	q := ask.Questions[i]
	answer, why := questionAnswer(q, resp)
	if why != "" {
		return refuse(why)
	}
	position := "question " + strconv.Itoa(i+1) + " of " + strconv.Itoa(total)

	if i < total-1 {
		if !d.keep(id, ask, i, answer) {
			return refuse("the question changed while this answer was being applied; nothing was kept")
		}
		d.endWait(id) // muster #733: the next question is a new wait
		d.announceQuestion(srv, id)
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted,
			Reason: position + " answered and kept; nothing is sent to the runtime until the last is answered"}, nil
	}

	body := questionReply{}
	if i > 0 {
		body.Answers = slices.Clone(d.keptFor(id).answers)
	}
	body.Answers = append(body.Answers, answer)
	if len(body.Answers) != total {
		return refuse("the question changed while this answer was being applied; nothing was sent")
	}
	for _, each := range ask.Questions {
		body.keys = append(body.keys, each.Key)
		body.multiple = append(body.multiple, each.Multiple)
	}

	var applied *bool
	switch err := d.do(ctx, srv, "POST", "/question/"+url.PathEscape(ask.ID)+"/reply", body, &applied); {
	case err == nil, errors.Is(err, io.EOF):
	case isNotFound(err):
		d.dropKept(id)
		return refuse("the question was resolved before this answer arrived; nothing was applied")
	case isInvalid(err):
		// Already settled, or an answer the runtime will not take. Either way
		// what was kept is for a reply it refused.
		d.dropKept(id)
		reason := "the runtime refused the answer, and nothing was applied"
		if total > 1 {
			reason += "; the answers kept for this ask were dropped, so it reads from question 1 again"
		}
		return refuse(reason + ": " + err.Error())
	default:
		return fleet.DeliveryReceipt{}, err // what was kept stays: the same call can be made again
	}

	answered := "answered the question"
	if total > 1 {
		answered = "answered " + position + " and handed all " + strconv.Itoa(total) + " answers to the runtime"
	}
	if applied != nil && !*applied {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown,
			Reason: answered + unverified + "; the runtime reported that it did not process the reply"}, nil
	}
	d.dropKept(id)
	d.endWait(id) // muster #733
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted, Reason: answered + unverified}, nil
}

// isInvalid reports whether err is the runtime refusing what it was asked (a 4xx
// that is neither 401 nor 404).
func isInvalid(err error) bool {
	fe, ok := err.(*fleet.Error)
	return ok && fe.Kind == fleet.ErrorInvalid
}
