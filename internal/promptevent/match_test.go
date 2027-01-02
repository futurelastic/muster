package promptevent

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

var asked = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func event(t *testing.T, tool string, input any) Event {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	return Event{At: asked, Tool: tool, Input: raw}
}

// apply runs Apply and holds it to what never changes: p is left as it was, and
// whatever decides an answer is the screen's.
func apply(t *testing.T, p *fleet.SessionPrompt, events ...Event) (*fleet.SessionPrompt, bool) {
	t.Helper()
	before, _ := json.Marshal(p)
	out, matched, ok := Apply(p, events)
	if after, _ := json.Marshal(p); string(after) != string(before) {
		t.Fatalf("Apply changed the screen's prompt: %s -> %s", before, after)
	}
	if !ok {
		if out != p {
			t.Fatalf("no match, but another prompt came back: %+v", out)
		}
		return out, false
	}
	if out.ContentSource != fleet.PromptContentHook || out.ContentAt == nil || !out.ContentAt.Equal(matched[0].At) {
		t.Errorf("provenance = %q %v", out.ContentSource, out.ContentAt)
	}
	if out.Nonce != p.Nonce || out.Selected != p.Selected || out.Kind != p.Kind || out.FreeText != p.FreeText ||
		out.MultiSelect != p.MultiSelect || len(out.Options) != len(p.Options) {
		t.Errorf("what decides an answer moved: %+v", out)
	}
	return out, true
}

func askInput(questions ...map[string]any) map[string]any {
	return map[string]any{"questions": questions}
}

func ask(text string, multi bool, labels ...string) map[string]any {
	var options []map[string]any
	for _, l := range labels {
		options = append(options, map[string]any{"label": l, "description": "about\n" + l})
	}
	return map[string]any{"question": text, "multiSelect": multi, "options": options}
}

func TestAQuestionIsReadFromItsEvent(t *testing.T) {
	screen := &fleet.SessionPrompt{
		Question: "Which way should the thing", QuestionLines: []string{"Which way should", "the thing"},
		QuestionPartial: true, Options: []string{"Alpha pa th", "Beta", "Type something else"}, Selected: 2,
		FreeText: true, Nonce: "n1",
	}
	e := event(t, "AskUserQuestion", askInput(ask("Tell me.\nWhich way should the thing", false, "Alpha path", "Beta")))
	out, ok := apply(t, screen, e)
	if !ok {
		t.Fatal("no match")
	}
	if out.Question != "Tell me. Which way should the thing" || out.QuestionPartial ||
		!reflect.DeepEqual(out.QuestionLines, []string{"Tell me.", "Which way should the thing"}) {
		t.Errorf("question = %q %q partial=%v", out.Question, out.QuestionLines, out.QuestionPartial)
	}
	if !reflect.DeepEqual(out.Options, []string{"Alpha path", "Beta", "Type something else"}) {
		t.Errorf("options = %q", out.Options)
	}
	want := []fleet.PromptOptionDetail{{Label: "Alpha path", Description: "about Alpha path"},
		{Label: "Beta", Description: "about Beta"}, {Label: "Type something else"}}
	if !reflect.DeepEqual(out.OptionDetails, want) {
		t.Errorf("details = %+v", out.OptionDetails)
	}
}

func TestADescriptionTheEventDoesNotCarryKeepsTheScreens(t *testing.T) {
	screen := &fleet.SessionPrompt{Question: "Go?", Options: []string{"Yes", "No"},
		OptionDetails: []fleet.PromptOptionDetail{{Label: "Yes", Description: "off the screen", Preview: "drawn"}, {Label: "No"}}}
	out, ok := apply(t, screen, event(t, "AskUserQuestion", askInput(map[string]any{"question": "Go?",
		"options": []map[string]any{{"label": "Yes"}, {"label": "No"}}})))
	if !ok || !reflect.DeepEqual(out.OptionDetails, screen.OptionDetails) {
		t.Fatalf("%v %+v", ok, out.OptionDetails)
	}
}

func TestAnEventThatIsNotTheDialogOnScreenChangesNothing(t *testing.T) {
	screen := &fleet.SessionPrompt{Question: "Which way?", Options: []string{"Alpha", "Beta", "Type something else"}, Nonce: "n"}
	for name, e := range map[string]Event{
		"another question":    event(t, "AskUserQuestion", askInput(ask("Which road?", false, "Alpha", "Beta"))),
		"the end of it alone": event(t, "AskUserQuestion", askInput(ask("So: Which way?", false, "Alpha", "Beta"))),
		"another label":       event(t, "AskUserQuestion", askInput(ask("Which way?", false, "Alpha", "Gamma"))),
		"labels reordered":    event(t, "AskUserQuestion", askInput(ask("Which way?", false, "Beta", "Alpha"))),
		"more options":        event(t, "AskUserQuestion", askInput(ask("Which way?", false, "Alpha", "Beta", "C", "D"))),
		"no rows of its own":  event(t, "AskUserQuestion", askInput(ask("Which way?", false))),
		"not an object":       {Tool: "AskUserQuestion", Input: json.RawMessage(`[1]`), At: asked},
		"a tool not read":     event(t, "Edit", map[string]any{"file_path": "/a"}),
	} {
		if out, ok := apply(t, screen, e); ok {
			t.Errorf("%s: matched: %+v", name, out)
		}
	}
	if _, ok := apply(t, screen); ok {
		t.Error("no events: matched")
	}
	if out, _, ok := Apply(nil, []Event{event(t, "Bash", map[string]any{"command": "ls"})}); ok || out != nil {
		t.Error("no prompt: the event raised one")
	}
}

func TestTheQuestionOfTheTabOnScreenIsTheOneRead(t *testing.T) {
	tab := 1
	screen := &fleet.SessionPrompt{
		Question: "Second?", Options: []string{"[ ] One", "[✔] Two", "Type something else"}, MultiSelect: true,
		Tabs: []fleet.PromptTab{{}, {}}, Tab: &tab, Nonce: "n",
	}
	e := event(t, "AskUserQuestion", askInput(ask("Second?", false, "No", "No"), ask("Second?", true, "One", "Two")))
	out, ok := apply(t, screen, e)
	if !ok || !reflect.DeepEqual(out.Options, []string{"[ ] One", "[✔] Two", "Type something else"}) {
		t.Fatalf("%v %+v", ok, out)
	}
	// The review screen lists no question: nothing to fill.
	review := &fleet.SessionPrompt{Question: "Second?", Options: []string{"Submit answers", "Cancel"}, Tabs: []fleet.PromptTab{{}, {}}}
	if _, ok := apply(t, review, event(t, "AskUserQuestion", askInput(ask("Second?", false, "Submit answers", "Cancel")))); ok {
		t.Error("the review screen was filled in")
	}
	// A dialog with fewer tabs than the event has questions is another call's.
	if _, ok := apply(t, screen, event(t, "AskUserQuestion", askInput(ask("Second?", true, "One", "Two")))); ok {
		t.Error("matched a call with another number of questions")
	}
}

func bashDialog(partial bool, rows ...string) *fleet.SessionPrompt {
	return &fleet.SessionPrompt{
		Question: strings.Join(rows, " "), QuestionLines: rows, QuestionPartial: partial,
		Options: []string{"Yes", "No"}, Kind: fleet.PromptToolPermission, Nonce: "n",
	}
}

func bash(t *testing.T, command string) Event {
	t.Helper()
	return event(t, "Bash", map[string]any{"command": command, "description": "Does a thing"})
}

func TestACommandIsReportedAsTheAgentWroteIt(t *testing.T) {
	const command = "printf '%s' aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa | wc -c\necho  done"
	screen := bashDialog(false, "Bash command", "printf '%s' aaaaaaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaa | wc -c", "echo  done",
		"Does a thing", "⚠ a warning of the runtime's own", "Do you want to proceed?")
	out, ok := apply(t, screen, bash(t, command))
	if !ok {
		t.Fatal("no match")
	}
	want := []string{"Bash command", "printf '%s' aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa | wc -c", "echo  done",
		"Does a thing", "⚠ a warning of the runtime's own", "Do you want to proceed?"}
	if !reflect.DeepEqual(out.QuestionLines, want) {
		t.Errorf("rows = %q", out.QuestionLines)
	}
}

// The screen's command is what a person approves. An event that reads the same
// only once spaces are ignored is another command.
func TestACommandThatDiffersByASpaceDoesNotStandIn(t *testing.T) {
	screen := bashDialog(false, "Bash command", "rm -rf build/a b", "Do you want to proceed?")
	for _, command := range []string{"rm -rf build/ab", "rm -rf build/a  b", "rm -rf build/a", "-rf build/a b", "rm -rf build/a b c"} {
		if out, ok := apply(t, screen, bash(t, command)); ok {
			t.Errorf("%q stood in for the screen's command: %q", command, out.QuestionLines)
		}
	}
	// Only a permission dialog takes a command at all.
	notPermission := bashDialog(false, "Bash command", "ls", "Do you want to proceed?")
	notPermission.Kind = ""
	if _, ok := apply(t, notPermission, bash(t, "ls")); ok {
		t.Error("a dialog of another kind was filled in")
	}
}

func TestACutDialogGetsTheWholeCommandOnlyWhenItShowsItsEnd(t *testing.T) {
	var rows []string
	for i := 1; i <= 20; i++ {
		rows = append(rows, "touch file-"+strconv.Itoa(i))
	}
	command := strings.Join(rows, "\n")
	screen := bashDialog(true, append(append([]string(nil), rows[15:]...), "Do you want to proceed?")...)
	out, ok := apply(t, screen, bash(t, command))
	if !ok {
		t.Fatal("no match")
	}
	want := append(append([]string{"Bash command", "Does a thing"}, rows...), "Do you want to proceed?")
	if !reflect.DeepEqual(out.QuestionLines, want) || out.QuestionPartial {
		t.Errorf("partial=%v rows = %q", out.QuestionPartial, out.QuestionLines)
	}
	if _, ok := apply(t, screen, bash(t, command+"\nrm -rf /")); ok {
		t.Error("a command that goes on past what is on screen matched")
	}
	// Too little of the end to tell one command from another.
	little := bashDialog(true, "touch file-20", "Do you want to proceed?")
	if _, ok := apply(t, little, bash(t, command)); ok {
		t.Error("one short row stood for the whole command")
	}
	// A dialog that is not cut must show the whole of it.
	whole := bashDialog(false, screen.QuestionLines...)
	if _, ok := apply(t, whole, bash(t, command)); ok {
		t.Error("an uncut dialog showing part of a command matched")
	}
}

func TestACutDialogShowsTheDescriptionOnce(t *testing.T) {
	var command []string
	for i := 1; i <= 20; i++ {
		command = append(command, "touch file-"+strconv.Itoa(i))
	}
	whole := strings.Join(command, "\n")
	seen := command[15:]
	for name, tc := range map[string]struct {
		descriptionRows []string
		want            []string
	}{
		"drawn on one row below the command": {
			descriptionRows: []string{"Does a thing"},
			want:            append(append([]string{"Bash command"}, command...), "Does a thing", "Do you want to proceed?"),
		},
		"wrapped below the command": {
			descriptionRows: []string{"Does a", "thing"},
			want:            append(append([]string{"Bash command"}, command...), "Does a", "thing", "Do you want to proceed?"),
		},
		"not on the screen": {
			want: append(append([]string{"Bash command", "Does a thing"}, command...), "Do you want to proceed?"),
		},
	} {
		rows := append(append([]string(nil), seen...), tc.descriptionRows...)
		rows = append(rows, "Do you want to proceed?")
		screen := bashDialog(true, rows...)
		out, ok := apply(t, screen, bash(t, whole))
		if !ok {
			t.Errorf("%s: no match", name)
			continue
		}
		if out.QuestionPartial || !reflect.DeepEqual(out.QuestionLines, tc.want) {
			t.Errorf("%s: partial=%v rows = %q\nwant %q", name, out.QuestionPartial, out.QuestionLines, tc.want)
		}
	}
}

func writeDialog(rows ...string) *fleet.SessionPrompt {
	return &fleet.SessionPrompt{
		Question: strings.Join(rows, " "), QuestionLines: rows, QuestionPartial: true,
		Options: []string{"Yes", "No"}, Kind: fleet.PromptToolPermission, Nonce: "n",
	}
}

func TestACutNewFileDialogGetsTheWholeFile(t *testing.T) {
	content := "first\nsecond\n\n    a long third line that the dialog\twraps\nfourth\n"
	screen := writeDialog("cond", "3 ", "4     a long third line", "that the dialog wraps", "5 fourth",
		"Do you want to create notes.txt?")
	write := func(c string) Event {
		return event(t, "Write", map[string]any{"file_path": "/work/notes.txt", "content": c})
	}
	// Rows above the first number are what is left of a line cut off.
	out, ok := apply(t, screen, write(content))
	if !ok {
		t.Fatal("no match")
	}
	want := []string{"Create file", "/work/notes.txt", "1 first", "2 second", "3 ", "4     a long third line that the dialog wraps",
		"5 fourth", "Do you want to create notes.txt?"}
	if !reflect.DeepEqual(out.QuestionLines, want) || out.QuestionPartial {
		t.Errorf("rows = %q", out.QuestionLines)
	}
	for name, c := range map[string]string{
		"goes on past the screen": content + "sixth\n",
		"a longer last line":      strings.Replace(content, "fourth", "fourth and more", 1),
		"a longer wrapped line":   strings.Replace(content, "wraps", "wraps; then more", 1),
		"another line":            strings.Replace(content, "a long third", "a short third", 1),
		"another line cut off":    strings.Replace(content, "second", "secret", 1),
	} {
		if out, ok := apply(t, screen, write(c)); ok {
			t.Errorf("%s: matched: %q", name, out.QuestionLines)
		}
	}
	if _, ok := apply(t, screen, event(t, "Write", map[string]any{"file_path": "/work/other.txt", "content": content})); ok {
		t.Error("another file matched")
	}
	whole := writeDialog(screen.QuestionLines...)
	whole.QuestionPartial = false
	if _, ok := apply(t, whole, write(content)); ok {
		t.Error("an uncut dialog was rewritten")
	}
}

func TestTheNewestMatchingEventIsTaken(t *testing.T) {
	screen := bashDialog(false, "Bash command", "ls", "Do you want to proceed?")
	newer, older := bash(t, "ls"), bash(t, "ls")
	older.At = asked.Add(-time.Hour)
	out, ok := apply(t, screen, event(t, "Bash", map[string]any{"command": "pwd"}), newer, older)
	if !ok || !out.ContentAt.Equal(asked) {
		t.Fatalf("%v %v", ok, out.ContentAt)
	}
}

// Two open requests can both fit what is on screen. The screen cannot say which
// of them it is asking about, so where they would not say the same words its own
// read stands, whichever of them came last.
func TestEventsThatFitTheDialogAndDisagreeChangeNothing(t *testing.T) {
	const end = "echo the first line both of them end with\necho and the second"
	cutCommand := bashDialog(true, "echo the first line both of them end with", "echo and the second", "Do you want to proceed?")
	cutFile := writeDialog("2 second", "3 third", "Do you want to create notes.txt?")
	write := func(path string) Event {
		return event(t, "Write", map[string]any{"file_path": path, "content": "first\nsecond\nthird\n"})
	}
	long := "echo " + strings.Repeat("a", maxQuestion) + "\n" + end
	question := &fleet.SessionPrompt{Question: "Which way?", Options: []string{"Alpha", "Beta"}}
	described := func(about string) Event {
		return event(t, "AskUserQuestion", askInput(map[string]any{"question": "Which way?",
			"options": []map[string]any{{"label": "Alpha", "description": about}, {"label": "Beta"}}}))
	}
	for name, c := range map[string]struct {
		screen       *fleet.SessionPrompt
		older, newer Event
	}{
		"two commands with one end": {cutCommand, bash(t, "cp safe /a\n"+end), bash(t, "rm -rf /b\n"+end)},
		"two files with one end":    {cutFile, write("/a/notes.txt"), write("/b/notes.txt")},
		// Too long to report is not the same as not on screen.
		"one too long to report": {cutCommand, bash(t, "cp safe /a\n"+end), bash(t, long)},
		// A space lost where a row ends reads like none.
		"two commands a row cannot tell apart": {
			bashDialog(false, "Bash command", "echo aaaa", "bbbb", "Do you want to proceed?"),
			bash(t, "echo aaaa bbbb"), bash(t, "echo aaaabbbb")},
		"two descriptions of one question": {question, described("keeps the data"), described("deletes the data")},
	} {
		for order, events := range map[string][]Event{"newer first": {c.newer, c.older}, "older first": {c.older, c.newer}} {
			if out, ok := apply(t, c.screen, events...); ok {
				t.Errorf("%s, %s: matched: %q %+v", name, order, out.QuestionLines, out.OptionDetails)
			}
		}
	}
}

func TestEventsThatFitTheDialogAndAgreeFillItIn(t *testing.T) {
	const command = "cp safe /a\necho the first line both of them end with\necho and the second"
	cut := bashDialog(true, "echo the first line both of them end with", "echo and the second", "Do you want to proceed?")
	out, ok := apply(t, cut, bash(t, command), bash(t, command))
	if !ok || out.QuestionPartial || out.QuestionLines[2] != "cp safe /a" {
		t.Fatalf("%v %+v", ok, out)
	}
}

// One call's questions can end alike too, and a cut dialog has lost the tab bar
// that says which of them is on screen.
func TestQuestionsOfOneCallThatFitAndDisagreeChangeNothing(t *testing.T) {
	cut := &fleet.SessionPrompt{Question: "Go on?", QuestionPartial: true, Options: []string{"Yes", "No"}}
	e := event(t, "AskUserQuestion", askInput(
		ask("Delete the old copy.\nGo on?", false, "Yes", "No"), ask("Keep the old copy.\nGo on?", false, "Yes", "No")))
	if out, ok := apply(t, cut, e); ok {
		t.Errorf("matched: %q", out.QuestionLines)
	}
}

// An event's text was never drawn by a terminal.
func TestControlCharactersAreDropped(t *testing.T) {
	screen := &fleet.SessionPrompt{Question: "Go?", Options: []string{"[31mYes", "No"}}
	out, ok := apply(t, screen, event(t, "AskUserQuestion", askInput(ask("Go?\x1b\x07", false, "\x1b[31mYes", "No"))))
	if !ok {
		t.Fatal("no match")
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), `\u001b`) || strings.Contains(string(b), `\u0007`) {
		t.Errorf("control characters came through: %s", b)
	}
}
