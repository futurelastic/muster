package tmux

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/promptevent"
)

// muster#581: a tool-permission dialog a PreToolUse hook raised with ask is
// taller than a 50-row screen when its command is a 40-line heredoc, so its
// opening rule is above the capture. The runtime's footer still identifies the
// dialog; the question must be anchored from the top of the capture rather
// than falling back to the last three rows (which dropped the command and the
// start of the hook's reason and left the settings hint looking like the ask).

var hookAskReason = []string{
	`Hook "PreToolUse:Bash" says: do not open issues directly.`,
	`File them as drafts so triage can label them first.`,
}

func hookAskDialogRows(cmdLines int) []string {
	rows := []string{
		strings.Repeat("─", 60),
		" Bash command",
		"",
		`   gh issue create --body "$(cat <<'EOF'`,
	}
	for i := 1; i <= cmdLines; i++ {
		rows = append(rows, "   issue body line "+strconv.Itoa(i))
	}
	rows = append(rows,
		"   EOF",
		`   )"`,
		"",
		strings.Repeat("╌", 60),
	)
	for _, line := range hookAskReason {
		rows = append(rows, " "+line)
	}
	return append(rows,
		"   [settings] Edit settings.json to update hooks",
		"",
		" Do you want to proceed?",
		" ❯ 1. Yes",
		"   2. No",
		"",
		" Esc to cancel · Tab to amend",
	)
}

func hookAskScreenText(rows []string) string { return strings.Join(rows, "\n") }

func TestHookAskDialogAnchorsQuestionWhenItsTopIsOffScreen(t *testing.T) {
	full := hookAskDialogRows(40)
	if len(full) <= 50 {
		t.Fatalf("fixture has %d rows; want more than 50 so the top is cut off", len(full))
	}
	clipped := full[len(full)-50:]
	p, _ := readPrompt(newScreen(hookAskScreenText(clipped)))
	if p == nil {
		t.Fatal("the clipped hook-ask dialog was not recognised as a prompt")
	}
	if !strings.Contains(p.Question, strings.Join(hookAskReason, " ")) {
		t.Errorf("question %q lost the hook's reason", p.Question)
	}
	if !strings.Contains(p.Question, "issue body line 40") {
		t.Errorf("question %q lost the visible command rows", p.Question)
	}
	if strings.ContainsRune(p.Question, dividerRune) {
		t.Errorf("question %q carries the divider", p.Question)
	}
	for _, banned := range []string{"[settings]", "Edit settings.json"} {
		if strings.Contains(p.Question, banned) {
			t.Errorf("question %q carries the settings hint row (%q)", p.Question, banned)
		}
	}
	if !p.QuestionPartial {
		t.Error("questionPartial = false; want true when the dialog top is off-screen")
	}
	if len(p.QuestionLines) == 0 || strings.Join(p.QuestionLines, " ") != p.Question {
		t.Errorf("questionLines = %q; want the rows of question %q", p.QuestionLines, p.Question)
	}
	reasonLines, askLine := 0, false
	for _, line := range p.QuestionLines {
		for _, want := range hookAskReason {
			if line == want {
				reasonLines++
			}
		}
		if line == "Do you want to proceed?" {
			askLine = true
		}
		if strings.Contains(line, "Edit settings.json") {
			t.Errorf("questionLines carries the settings hint: %q", line)
		}
	}
	if reasonLines != len(hookAskReason) {
		t.Errorf("questionLines kept %d of %d hook reason rows: %q", reasonLines, len(hookAskReason), p.QuestionLines)
	}
	if !askLine {
		t.Errorf("questionLines lost the ask row: %q", p.QuestionLines)
	}
	if len(p.Options) != 2 || p.Selected != 1 || p.Kind != fleet.PromptToolPermission {
		t.Errorf("options = %q selected = %d kind = %q", p.Options, p.Selected, p.Kind)
	}
}

func TestHookAskDialogOnATallScreenStaysAnchoredAtItsOpeningRule(t *testing.T) {
	p, _ := readPrompt(newScreen(hookAskScreenText(hookAskDialogRows(40))))
	if p == nil {
		t.Fatal("the hook-ask dialog was not recognised as a prompt")
	}
	if !strings.Contains(p.Question, strings.Join(hookAskReason, " ")) {
		t.Errorf("question %q lost the hook's reason", p.Question)
	}
	if strings.Contains(p.Question, "Edit settings.json") {
		t.Errorf("question %q carries the settings hint row", p.Question)
	}
	if p.QuestionPartial {
		t.Error("questionPartial = true; the whole dialog is on screen")
	}
	if len(p.QuestionLines) > maxQuestionRows {
		t.Errorf("questionLines has %d rows, want at most %d", len(p.QuestionLines), maxQuestionRows)
	}
	if len(p.Options) != 2 || p.Selected != 1 || p.Kind != fleet.PromptToolPermission {
		t.Errorf("options = %q selected = %d kind = %q", p.Options, p.Selected, p.Kind)
	}
}

func TestShortHookAskDialogIsNotPartial(t *testing.T) {
	p, _ := readPrompt(newScreen(hookAskScreenText(hookAskDialogRows(3))))
	if p == nil {
		t.Fatal("the short hook-ask dialog was not recognised as a prompt")
	}
	if !strings.Contains(p.Question, strings.Join(hookAskReason, " ")) {
		t.Errorf("question %q lost the hook's reason", p.Question)
	}
	if !strings.Contains(p.Question, "gh issue create") {
		t.Errorf("question %q lost the command", p.Question)
	}
	if strings.Contains(p.Question, "Edit settings.json") {
		t.Errorf("question %q carries the settings hint row", p.Question)
	}
	if p.QuestionPartial {
		t.Error("questionPartial = true; the whole short dialog is on screen")
	}
	if len(p.QuestionLines) == 0 || strings.Join(p.QuestionLines, " ") != p.Question {
		t.Errorf("questionLines = %q; want the rows of question %q", p.QuestionLines, p.Question)
	}
}

func TestHookAskQuestionAndNonceAreStableAcrossReads(t *testing.T) {
	full := hookAskDialogRows(40)
	cases := map[string]string{
		"clipped": hookAskScreenText(full[len(full)-50:]),
		"full":    hookAskScreenText(full),
		"short":   hookAskScreenText(hookAskDialogRows(3)),
	}
	for name, raw := range cases {
		a, _ := readPrompt(newScreen(raw))
		b, _ := readPrompt(newScreen(raw))
		if a == nil || b == nil {
			t.Fatalf("%s: not recognised as a prompt", name)
		}
		if a.Question != b.Question {
			t.Errorf("%s: question moved between reads: %q vs %q", name, a.Question, b.Question)
		}
		if a.Nonce != b.Nonce {
			t.Errorf("%s: nonce moved between reads: %s vs %s", name, a.Nonce, b.Nonce)
		}
		if a.QuestionPartial != b.QuestionPartial {
			t.Errorf("%s: questionPartial moved between reads: %v vs %v", name, a.QuestionPartial, b.QuestionPartial)
		}
	}
}

// muster#1035: a tool-permission dialog cut off at the top of a SHORT capture
// (no taller than the fixed window) lost the command. The #581 anchor above
// only runs when the capture is taller than the window, so the question fell
// back to the last three rows — the end of the runtime's warning, the tail of a
// wrapped countdown, and the ask — and the hook's copy of the command was
// thrown away. The dialog's own footer anchors it from the top of the capture
// now, whatever the height, and the whole countdown sentence is dropped.

// cutPermissionCommand is the invented 7-line command the cut dialog asks
// about: long enough to wrap at 80 columns, so the dialog's opening rule and
// title are above a capture no taller than the fixed window.
func cutPermissionCommand() string {
	var lines []string
	for i := 1; i <= 7; i++ {
		lines = append(lines, fmt.Sprintf("echo step-%d %s end", i,
			strings.TrimSpace(strings.Repeat("payload ", 14))))
	}
	return strings.Join(lines, "\n")
}

// cutPermissionDialogRows is the dialog as the screen draws it, top cut so the
// opening rule and the "Bash command" title are above the capture. countdown is
// the countdown sentence's rows, already wrapped.
func cutPermissionDialogRows(command string, countdown []string) []string {
	var rows []string
	for _, line := range strings.Split(command, "\n") {
		for _, piece := range wrapWords(line, 77) {
			rows = append(rows, "   "+piece)
		}
	}
	rows = append(rows, "   Create a file and report back")
	rows = append(rows, strings.Repeat("╌", 60))
	rows = append(rows, " ⚠ Claude Code can't be sure it read this command the way the shell will, "+
		"so it can't rule out a dangerous removal. Read the command, and don't go ahead if you can't tell what it does.")
	for _, r := range countdown {
		rows = append(rows, " "+r)
	}
	return append(rows,
		" Do you want to proceed?",
		" ❯ 1. Yes",
		"   2. No",
		"",
		" Esc to cancel · Tab to amend",
	)
}

func bashEvent(t *testing.T, command string) promptevent.Event {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"command": command, "description": "Create a file and report back"})
	if err != nil {
		t.Fatal(err)
	}
	return promptevent.Event{Tool: "Bash", Input: raw}
}

func TestAShortCutPermissionDialogKeepsTheCommand(t *testing.T) {
	command := cutPermissionCommand()
	sentence := countdownSentence(countdownWordings[1], "1:08")
	for _, tc := range []struct {
		name      string
		countdown []string
	}{
		{"countdown-on-one-row", []string{sentence}},
		{"countdown-wrapped", wrapWords(sentence, 77)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := cutPermissionDialogRows(command, tc.countdown)
			if len(rows) > promptScanDepth {
				t.Fatalf("fixture has %d rows; want at most %d so the capture is short", len(rows), promptScanDepth)
			}
			p, _ := readPrompt(newScreen(strings.Join(rows, "\n")))
			if p == nil {
				t.Fatal("the cut dialog was not recognised as a prompt")
			}
			if p.Kind != fleet.PromptToolPermission {
				t.Errorf("kind = %q, want %q", p.Kind, fleet.PromptToolPermission)
			}
			if !p.QuestionPartial {
				t.Error("questionPartial = false; want true when the dialog top is off-screen")
			}
			if len(p.QuestionLines) <= unanchoredQuestionRows {
				t.Errorf("questionLines has %d rows; want more than the old bound, %d",
					len(p.QuestionLines), unanchoredQuestionRows)
			}
			for _, row := range p.QuestionLines {
				if strings.Contains(row, "automatically") || strings.Contains(row, "unattended") {
					t.Errorf("questionLines carries the countdown: %q", p.QuestionLines)
				}
			}
			out, _, ok := promptevent.Apply(p, []promptevent.Event{bashEvent(t, command)})
			if !ok {
				t.Fatalf("the hook event did not match: question = %q", p.Question)
			}
			if out.ContentSource != fleet.PromptContentHook {
				t.Errorf("contentSource = %q, want %q", out.ContentSource, fleet.PromptContentHook)
			}
			if out.QuestionPartial {
				t.Error("questionPartial = true after the hook filled in the whole command")
			}
			wantLines := strings.Split(command, "\n")
			start := -1
			for i, row := range out.QuestionLines {
				if row == wantLines[0] {
					start = i
					break
				}
			}
			if start < 0 || start+len(wantLines) > len(out.QuestionLines) {
				t.Fatalf("questionLines does not hold the command: %q", out.QuestionLines)
			}
			if got := out.QuestionLines[start : start+len(wantLines)]; !reflect.DeepEqual(got, wantLines) {
				t.Errorf("command lines out of order: %q\nwant %q", got, wantLines)
			}
		})
	}
}

// muster#1035: when the capture shows none of the command (a very short pane),
// the one open event is still not used. ADR 663's rule holds: an event is used
// only where the screen shows it, and the request carries no call id, so "the
// only open event" can be a stale one. The prompt stays partial.
func TestACutDialogWithNoCommandOnScreenStaysPartial(t *testing.T) {
	command := cutPermissionCommand()
	rows := cutPermissionDialogRows(command, []string{countdownSentence(countdownWordings[1], "1:08")})
	// Cut the capture below the command: the command rows are the first rows,
	// one or more per line as the 80-column pane wrapped them.
	commandRows := 0
	for _, line := range strings.Split(command, "\n") {
		commandRows += len(wrapWords(line, 77))
	}
	cut := rows[commandRows:]
	p, _ := readPrompt(newScreen(strings.Join(cut, "\n")))
	if p == nil {
		t.Fatal("the cut dialog was not recognised as a prompt")
	}
	if !p.QuestionPartial {
		t.Error("questionPartial = false; want true with no command on screen")
	}
	out, _, ok := promptevent.Apply(p, []promptevent.Event{bashEvent(t, command)})
	if ok {
		t.Errorf("the event matched with no command on screen: %q", out.QuestionLines)
	}
	if out.ContentSource != "" {
		t.Errorf("contentSource = %q, want none", out.ContentSource)
	}
}

// muster#1035: the anchor above must not fire when the capture holds a rule.
// A numbered list above the dialog resets ruleSeen (#322), so the guard is the
// rule anywhere in the capture: without it a short capture that does hold a
// rule would report transcript rows as the question.
func TestAShortCaptureThatHoldsARuleKeepsTheOldBound(t *testing.T) {
	screen := "  ❯ 1. first\n" +
		"    2. second\n" +
		"  " + strings.Repeat("─", 24) + "\n" +
		"  Bash command\n" +
		"  touch /tmp/probe\n" +
		"  ╌╌╌╌╌╌╌╌\n" +
		"  This command requires approval\n" +
		"  Do you want to proceed?\n" +
		"  ❯ 1. Yes\n" +
		"    2. No\n" +
		"  Esc to cancel · Tab to amend"
	p, _ := readPrompt(newScreen(screen))
	if p == nil {
		t.Fatal("not recognised as a prompt")
	}
	if want := "touch /tmp/probe This command requires approval Do you want to proceed?"; p.Question != want {
		t.Errorf("question = %q\nwant       %q", p.Question, want)
	}
	if !p.QuestionPartial {
		t.Error("questionPartial = false; want true when the unanchored bound dropped rows")
	}
}
