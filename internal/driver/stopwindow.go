package driver

import (
	"regexp"
	"slices"
	"strconv"
	"time"
)

// Why a message's turn has no answer to give its sender.
const (
	NoAnswerShared   = "the session's answer was also for a message of somebody else"
	NoAnswerJoined   = "the message joined a turn that was already working on something else"
	NoAnswerCutShort = "another turn began before the session was done with this one"
	NoAnswerNoText   = "the session wrote no answer"
	NoAnswerFailed   = "the turn failed"
	NoAnswerReplaced = "the conversation was replaced before the session answered"
)

// StopOutcome is how a session's newest request to its model went.
type StopOutcome string

const (
	// OutcomeGoing: it was made and has no end yet.
	OutcomeGoing  StopOutcome = "going"
	OutcomeAnswer StopOutcome = "answer"
	OutcomeFailed StopOutcome = "failed"
	OutcomeLimit  StopOutcome = "limit"
)

// StopWindow is the part of a conversation that belongs to one watched message
// (muster #718, docs/adr/718 has the rule). A driver tells it, in the order of the
// record, what the session was given (Given) and what the model did (Answered,
// Say); the two runtimes differ in how those are found and not in what they mean.
//
// It opens where the model first answers the message, and ends where a turn begins
// that the session did not start itself. What the session is given between two
// answers is taken together: the next answer is to all of it.
type StopWindow struct {
	Group StopGroup `json:"group,omitzero"`
	// Seen is that the message is in the conversation. Outcome is the newest one in
	// the window, at At, and empty until there is one.
	Seen    bool        `json:"seen,omitempty"`
	Outcome StopOutcome `json:"outcome,omitempty"`
	At      time.Time   `json:"at,omitzero"`
	// Asks is that the answer called a tool, so its turn goes on.
	Asks bool `json:"asks,omitempty"`
	// Limited is set by any usage limit in the window, and stays.
	Limited bool `json:"limited,omitempty"`
	// Closed is when the window ended.
	Closed time.Time `json:"closed,omitzero"`

	// Text is the last model text in the window, of the message TextOf, and None
	// why it may not be given to the sender.
	Text   string `json:"text,omitempty"`
	Cut    bool   `json:"cut,omitempty"`
	TextOf string `json:"textOf,omitempty"`
	None   string `json:"none,omitempty"`
}

// StopGroup is what a session was given between two answers of its model.
type StopGroup struct {
	// Mine is that the watched message is in it, and MineOpens that it opened a
	// turn instead of joining one.
	Mine      bool `json:"mine,omitempty"`
	MineOpens bool `json:"mineOpens,omitempty"`
	// Session and Person are that another session's or a person's message is.
	Session bool `json:"session,omitempty"`
	Person  bool `json:"person,omitempty"`
	// Joined is that a message joined the running turn, the sender's own too.
	Joined bool `json:"joined,omitempty"`
	// Opens is when the first message that opened a turn came.
	Opens time.Time `json:"opens,omitzero"`
}

// fromLinePattern is the line FromLine writes.
var fromLinePattern = regexp.MustCompile(`^\[from(?: #([0-9]{1,18}))?: [^\]\n]*\](?:\n|$)`)

// LabelNumber reads the line FromLine opens a session's message with. labelled is
// that there is one, and number the reply number in it, 0 for none.
func LabelNumber(text string) (number int, labelled bool) {
	m := fromLinePattern.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	number, _ = strconv.Atoi(m[1])
	return number, true
}

// Given notes a message the session was given at at. mine is that it is the
// watched one, which its label also says. opens is that it opens a turn.
func (s *StopWindow) Given(w StopWatch, text string, at time.Time, mine, opens bool) {
	number, labelled := LabelNumber(text)
	g := &s.Group
	switch {
	case mine, number != 0 && number == w.Number:
		g.Mine, s.Seen = true, true
		g.MineOpens = g.MineOpens || opens
	case number != 0 && slices.Contains(w.Own, number):
	case labelled:
		g.Session = true
	default:
		g.Person = true
	}
	if !opens {
		g.Joined = true
	} else if g.Opens.IsZero() {
		g.Opens = at
	}
}

// Answered takes what the model did at at with what the session was given before
// it. asks is that the answer calls a tool. ended is that the turn before was
// over, so a message that joined it opened one after all. quiet says whether the
// session's turn had ended, with no helper running, when another one began.
func (s *StopWindow) Answered(at time.Time, outcome StopOutcome, asks, ended bool, quiet func(by time.Time) bool) {
	g := s.Group
	s.Group = StopGroup{}
	if g.Opens.IsZero() && g.Joined && ended {
		g.Opens, g.MineOpens = at, g.Mine
	}
	opens := !g.Opens.IsZero()
	switch {
	case !s.Closed.IsZero(), s.Outcome == "" && !g.Mine:
		return
	case s.Outcome == "" && (g.Session || g.Person):
		s.None = NoAnswerShared
	case s.Outcome == "" && !g.MineOpens:
		s.None = NoAnswerJoined
	case s.Outcome == "":
	case opens && s.Outcome != OutcomeLimit:
		s.Close(g.Opens, quiet)
		return
	case g.Session, g.Person && !opens:
		s.None = NoAnswerShared
	}
	s.Outcome, s.At, s.Asks = outcome, at, asks
	s.Limited = s.Limited || outcome == OutcomeLimit
}

// Say keeps text as the window's last. A runtime that records one message in
// several pieces names it, and the pieces are put together.
func (s *StopWindow) Say(message, text string) {
	if text == "" || s.Outcome == "" || !s.Closed.IsZero() {
		return
	}
	if message != "" && message == s.TextOf {
		if s.Cut {
			return
		}
		text = s.Text + "\n\n" + text
	}
	a := NewStopAnswer(text)
	s.Text, s.Cut, s.TextOf = a.Text, a.Truncated, message
}

// Close ends the window at at. Its answer stands when it was a whole one.
func (s *StopWindow) Close(at time.Time, quiet func(by time.Time) bool) {
	s.Closed = at
	if s.None == "" && (s.Outcome == OutcomeGoing || s.Outcome == OutcomeAnswer && (s.Asks || !quiet(at))) {
		s.None = NoAnswerCutShort
	}
}

// Finished is the answer of a window whose turn ended, or why it has none.
func (s *StopWindow) Finished() (*StopAnswer, string) {
	switch {
	case s.None != "":
		return nil, s.None
	case s.Text == "":
		return nil, NoAnswerNoText
	}
	return &StopAnswer{Text: s.Text, Truncated: s.Cut}, ""
}
