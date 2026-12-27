package promptevent

// Matching an open event to the prompt on screen (muster #663).
//
// The rule everywhere is that the screen must show the event: an event fills in
// what the screen drew wrapped, joined or cut off, and never says something the
// screen contradicts. No match changes nothing. The nonce, the highlight and
// the number and order of the options are the screen's, so an answer lands
// where it did before.

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	fleet "github.com/futurelastic/muster"
)

const (
	toolAskUserQuestion = "AskUserQuestion"
	toolBash            = "Bash"
	toolWrite           = "Write"

	// maxQuestion bounds a question taken from an event, in bytes. A longer one
	// is left as the screen read it.
	maxQuestion = 16 << 10
	// maxExtraOptions is how many rows of its own the runtime puts after the
	// agent's options: the free-text row and the chat row.
	maxExtraOptions = 2
	// minTail is how much of a command's end a cut dialog must show before the
	// event's whole command may stand in for it.
	minTail = 32
)

// Apply is p filled in from the newest of events that matches it, and that
// event. ok is false when none does. p itself is not changed.
func Apply(p *fleet.SessionPrompt, events []Event) (filled *fleet.SessionPrompt, from Event, ok bool) {
	if p == nil {
		return nil, Event{}, false
	}
	for _, e := range events {
		var out *fleet.SessionPrompt
		switch e.Tool {
		case toolAskUserQuestion:
			out = askUserQuestion(p, e.Input)
		case toolBash:
			out = bashPermission(p, e.Input)
		case toolWrite:
			out = writePermission(p, e.Input)
		}
		if out == nil {
			continue
		}
		at := e.At
		out.ContentSource, out.ContentAt = fleet.PromptContentHook, &at
		return out, e, true
	}
	return p, Event{}, false
}

// clean drops control characters: an event's text is the agent's own and was
// never drawn by a terminal. Line breaks stay.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s)
}

// oneLine is s as the screen's reader joins wrapped rows: one line.
func oneLine(s string) string { return strings.Join(lines(s), " ") }

// lines are s's rows that hold something, without trailing space.
func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(clean(s), "\n") {
		if l = strings.TrimRightFunc(l, unicode.IsSpace); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// compact is s without any white space, which is what survives a terminal's
// wrapping.
func compact(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

type question struct {
	Question    string `json:"question"`
	MultiSelect bool   `json:"multiSelect"`
	Options     []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

// checkbox splits a multi-select option's tick box from its label.
func checkbox(option string, multi bool) (box, label string) {
	if multi && strings.HasPrefix(option, "[") {
		if i := strings.Index(option, "] "); i > 0 && i <= 5 {
			return option[:i+2], option[i+2:]
		}
	}
	return "", option
}

// askUserQuestion fills in the one question of the call that is on screen: the
// tab's, or the one whose text and option labels the screen shows.
func askUserQuestion(p *fleet.SessionPrompt, input json.RawMessage) *fleet.SessionPrompt {
	var in struct {
		Questions []question `json:"questions"`
	}
	if json.Unmarshal(input, &in) != nil {
		return nil
	}
	candidates := in.Questions
	switch {
	case p.Tab != nil:
		if len(p.Tabs) != len(in.Questions) || *p.Tab < 0 || *p.Tab >= len(in.Questions) {
			return nil
		}
		candidates = in.Questions[*p.Tab : *p.Tab+1]
	case p.Tabs != nil:
		return nil // the review screen: no question is on it
	}
	for _, q := range candidates {
		if out := fillQuestion(p, q); out != nil {
			return out
		}
	}
	return nil
}

func fillQuestion(p *fleet.SessionPrompt, q question) *fleet.SessionPrompt {
	n := len(q.Options)
	extra := len(p.Options) - n
	if n == 0 || extra < 0 || extra > maxExtraOptions || (p.MultiSelect && !q.MultiSelect) {
		return nil
	}
	shown, asked := compact(p.Question), compact(clean(q.Question))
	if asked == "" || (shown != asked && !(p.QuestionPartial && shown != "" && strings.HasSuffix(asked, shown))) {
		return nil
	}
	options := slices.Clone(p.Options)
	for i, o := range q.Options {
		box, label := checkbox(p.Options[i], q.MultiSelect)
		if compact(label) != compact(clean(o.Label)) {
			return nil
		}
		options[i] = box + oneLine(o.Label)
	}
	rows := lines(q.Question)
	joined := strings.Join(rows, " ")
	if len(joined) > maxQuestion {
		return nil
	}

	details := make([]fleet.PromptOptionDetail, len(options))
	drawn := false
	for i := range details {
		if len(p.OptionDetails) == len(options) {
			details[i] = p.OptionDetails[i]
		}
		details[i].Label = options[i]
		if i < n {
			// A preview stays the screen's: the pane is drawn for the
			// highlighted option alone, and is reported on it alone.
			// One the event does not carry keeps what the screen read.
			if d := oneLine(q.Options[i].Description); d != "" {
				details[i].Description = d
			}
		}
		drawn = drawn || details[i].Description != "" || details[i].Preview != ""
	}
	if !drawn {
		details = nil
	}

	out := *p
	out.Question, out.QuestionLines, out.QuestionPartial = joined, rows, false
	out.Options, out.OptionDetails = options, details
	return &out
}

// withQuestion is p asking rows.
func withQuestion(p *fleet.SessionPrompt, rows []string, partial bool) *fleet.SessionPrompt {
	joined := strings.Join(rows, " ")
	if len(joined) > maxQuestion {
		return nil
	}
	out := *p
	out.Question, out.QuestionLines, out.QuestionPartial = joined, rows, partial
	return &out
}

// wraps is whether rows are text as a dialog wraps it: each row is the next part
// of text exactly, spaces and all, and white space may be lost only where one row
// ends and the next begins. Anything looser would let a command that differs by
// one space stand in for the one a person is looking at.
func wraps(rows []string, text string) bool {
	rest := text
	for _, row := range rows {
		row = strings.TrimSpace(row)
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		if !strings.HasPrefix(rest, row) {
			return false
		}
		rest = rest[len(row):]
	}
	return strings.TrimSpace(rest) == ""
}

// wrapsEnd is wraps for rows that show only the end of text.
func wrapsEnd(rows []string, text string) bool {
	rest := text
	for i := len(rows) - 1; i >= 0; i-- {
		row := strings.TrimSpace(rows[i])
		rest = strings.TrimRightFunc(rest, unicode.IsSpace)
		if !strings.HasSuffix(rest, row) {
			return false
		}
		rest = rest[:len(rest)-len(row)]
	}
	return true
}

// bashPermission puts the command as the agent wrote it in place of the rows the
// dialog drew it on. A whole dialog must show the whole command; a cut one, the
// command's end from its first row on.
func bashPermission(p *fleet.SessionPrompt, input json.RawMessage) *fleet.SessionPrompt {
	var in struct {
		Command     string `json:"command"`
		Description string `json:"description"`
	}
	if p.Kind != fleet.PromptToolPermission || json.Unmarshal(input, &in) != nil {
		return nil
	}
	command := lines(in.Command)
	whole := strings.Join(command, "\n")
	want := compact(whole)
	rows := p.QuestionLines
	if want == "" || len(rows) < 2 {
		return nil
	}
	// The last row is the dialog's own ask; the command ends above it.
	from, to := findRows(rows[:len(rows)-1], whole)
	if to == 0 {
		if !p.QuestionPartial {
			return nil
		}
		for j := len(rows) - 1; j > 0; j-- {
			shown := compact(strings.Join(rows[:j], ""))
			if len(shown) >= min(minTail, len(want)) && wrapsEnd(rows[:j], whole) {
				from, to = 0, j
				break
			}
		}
		if to == 0 {
			return nil
		}
	}
	var out []string
	partial := p.QuestionPartial
	if from == 0 && partial {
		// Everything above the command was cut off with its start.
		out = append(out, "Bash command")
		if d := oneLine(in.Description); d != "" {
			out = append(out, d)
		}
		partial = false
	}
	out = append(out, rows[:from]...)
	out = append(out, command...)
	out = append(out, rows[to:]...)
	return withQuestion(p, out, partial)
}

// findRows is the last run of whole rows that reads text, as rows[from:to]; to
// is 0 when there is none.
func findRows(rows []string, text string) (from, to int) {
	want := len(compact(text))
	for i := len(rows) - 1; i >= 0; i-- {
		read := 0
		for j := i; j < len(rows) && read < want; j++ {
			read += len(compact(rows[j]))
			if read == want && wraps(rows[i:j+1], text) {
				return i, j + 1
			}
		}
	}
	return 0, 0
}

var numberedRow = regexp.MustCompile(`^(\d+)(?:\s+(.*))?$`)

// writePermission gives a cut new-file dialog the file's whole content. A whole
// one already shows it, so it is left alone.
func writePermission(p *fleet.SessionPrompt, input json.RawMessage) *fleet.SessionPrompt {
	var in struct {
		Path    string `json:"file_path"`
		Content string `json:"content"`
	}
	if p.Kind != fleet.PromptToolPermission || !p.QuestionPartial || json.Unmarshal(input, &in) != nil || in.Path == "" {
		return nil
	}
	rows := p.QuestionLines
	if len(rows) < 2 {
		return nil
	}
	ask := rows[len(rows)-1]
	title := ""
	switch name := filepath.Base(in.Path); {
	case strings.HasSuffix(ask, "create "+name+"?"):
		title = "Create file"
	case strings.HasSuffix(ask, "overwrite "+name+"?"):
		title = "Overwrite file"
	default:
		return nil
	}
	content := strings.Split(strings.TrimSuffix(clean(in.Content), "\n"), "\n")
	// The dialog is cut from the top, so what it shows must be the file's end:
	// numbered lines one after another, each read whole, up to the last one.
	n, part := 0, []string(nil)
	for _, row := range rows[:len(rows)-1] {
		if m := numberedRow.FindStringSubmatch(row); m != nil {
			k, err := strconv.Atoi(m[1])
			// A wrapped line may go on in a row that starts with digits, so
			// a number begins the next line only once this one is complete.
			if err == nil && k >= 1 && k <= len(content) && (n == 0 || (k == n+1 && wraps(part, content[n-1]))) &&
				strings.HasPrefix(strings.TrimSpace(content[k-1]), strings.TrimSpace(m[2])) {
				// What stands above the first number is the end of the line
				// before it, cut off with its own number, and nothing else.
				if n == 0 && len(part) > 0 && (k < 2 || !wrapsEnd(part, content[k-2])) {
					return nil
				}
				n, part = k, []string{m[2]}
				continue
			}
		}
		part = append(part, row)
	}
	if n == 0 || n != len(content) || !wraps(part, content[n-1]) {
		return nil
	}
	out := []string{title, clean(in.Path)}
	for i, l := range content {
		out = append(out, strconv.Itoa(i+1)+" "+l)
	}
	return withQuestion(p, append(out, ask), false)
}
