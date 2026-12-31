package tmux

import (
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// muster#353: recent runtime versions add an unattended-session countdown to a
// tool-permission dialog. It sat in the question and so in the nonce, which
// then moved every second and refused every /respond.
//
// muster#429: the runtime then reworded the row ("deny" became "block", and
// the tail changed), and a matcher anchored on the verb stopped reading it.
// Installs run mixed runtime versions, so every wording seen is kept here.

// countdownWording is one way the runtime has drawn the row: the verb and the
// tail after the clock.
type countdownWording struct {
	name, verb, tail string
}

var countdownWordings = []countdownWording{
	{"deny", "deny", ", to avoid blocking progress on an unattended session"},
	{"block", "block", ", to avoid holding up an unattended session"},
	// A verb nobody has seen: the matcher must not need to know it.
	{"unseen verb", "cancel", ", so an unattended session is not held up"},
}

// countdownDialog is the permission dialog under the original ("deny")
// wording; the tests that are not about wording use it.
func countdownDialog(countdown string) string {
	return countdownDialogWith(countdownWordings[0], countdown)
}

func countdownDialogWith(w countdownWording, countdown string) string {
	d := permissionDialog("touch /tmp/probe && echo done", "1")
	if countdown == "" {
		return d
	}
	row := " ⚠ Claude Code will automatically " + w.verb + " this request in " + countdown + w.tail
	return strings.Replace(d, " Do you want to proceed?", row+"\n Do you want to proceed?", 1)
}

func freezeClock(t *testing.T, at time.Time) {
	t.Helper()
	old := promptNow
	promptNow = func() time.Time { return at }
	t.Cleanup(func() { promptNow = old })
}

func TestTheAutoDenyCountdownDoesNotMoveTheNonceOrTheQuestion(t *testing.T) {
	a := parsePrompt(newScreen(countdownDialog("1:13")))
	b := parsePrompt(newScreen(countdownDialog("1:11")))
	plain := parsePrompt(newScreen(countdownDialog("")))
	if a == nil || b == nil || plain == nil {
		t.Fatal("the dialog was not recognised as a prompt")
	}
	if a.Nonce != b.Nonce {
		t.Errorf("nonce moved with the countdown: %s vs %s", a.Nonce, b.Nonce)
	}
	if a.Question != b.Question {
		t.Errorf("question moved with the countdown: %q vs %q", a.Question, b.Question)
	}
	if a.Nonce != plain.Nonce || a.Question != plain.Question {
		t.Errorf("a dialog with a countdown differs from the same one without: %q/%s vs %q/%s",
			a.Question, a.Nonce, plain.Question, plain.Nonce)
	}
	if strings.Contains(a.Question, "automatically") {
		t.Errorf("question %q carries the countdown", a.Question)
	}
	if !strings.Contains(a.Question, "This command requires approval Do you want to proceed?") {
		t.Errorf("question %q lost the rows around the countdown", a.Question)
	}
	if len(a.Options) != 4 || a.Selected != 1 {
		t.Errorf("options = %q selected = %d", a.Options, a.Selected)
	}
}

func TestTheAutoDenyDeadlineIsReportedAndOnlyWhenShown(t *testing.T) {
	now := time.Date(2026, 10, 23, 4, 0, 0, 0, time.UTC)
	freezeClock(t, now)
	p := parsePrompt(newScreen(countdownDialog("1:13")))
	if p == nil || p.AutoDenyAt == nil {
		t.Fatalf("no deadline reported: %+v", p)
	}
	if want := now.Add(73 * time.Second); !p.AutoDenyAt.Equal(want) {
		t.Errorf("autoDenyAt = %s, want %s", p.AutoDenyAt, want)
	}
	if plain := parsePrompt(newScreen(countdownDialog(""))); plain.AutoDenyAt != nil {
		t.Errorf("a dialog with no countdown reports a deadline: %s", plain.AutoDenyAt)
	}
	if s := parsePrompt(newScreen(countdownDialog("0:05"))); s.AutoDenyAt == nil || !s.AutoDenyAt.Equal(now.Add(5*time.Second)) {
		t.Errorf("0:05 read as %v", s.AutoDenyAt)
	}
}

// muster#429: whichever way the row is worded, it is read out of the question,
// the nonce holds still from one tick to the next and equals the nonce of the
// dialog without a countdown, and the deadline is reported.
func TestTheCountdownIsReadUnderEveryWording(t *testing.T) {
	now := time.Date(2026, 11, 8, 4, 0, 0, 0, time.UTC)
	freezeClock(t, now)
	plain := parsePrompt(newScreen(countdownDialog("")))
	if plain == nil {
		t.Fatal("the dialog was not recognised as a prompt")
	}
	for _, w := range countdownWordings {
		t.Run(w.name, func(t *testing.T) {
			a := parsePrompt(newScreen(countdownDialogWith(w, "1:08")))
			b := parsePrompt(newScreen(countdownDialogWith(w, "1:06")))
			if a == nil || b == nil {
				t.Fatal("the dialog was not recognised as a prompt")
			}
			if a.Nonce != b.Nonce {
				t.Errorf("nonce moved with the countdown: %s vs %s", a.Nonce, b.Nonce)
			}
			if a.Nonce != plain.Nonce || a.Question != plain.Question {
				t.Errorf("a dialog with a countdown differs from the same one without: %q/%s vs %q/%s",
					a.Question, a.Nonce, plain.Question, plain.Nonce)
			}
			if strings.Contains(a.Question, "automatically") || strings.Contains(a.Question, "1:08") {
				t.Errorf("question %q carries the countdown", a.Question)
			}
			if a.AutoDenyAt == nil {
				t.Fatalf("no deadline reported: %+v", a)
			}
			if want := now.Add(68 * time.Second); !a.AutoDenyAt.Equal(want) {
				t.Errorf("autoDenyAt = %s, want %s", a.AutoDenyAt, want)
			}
			if len(a.Options) != 4 || a.Selected != 1 {
				t.Errorf("options = %q selected = %d", a.Options, a.Selected)
			}
		})
	}
}

// A dialog that differs in what it asks is still a different dialog.
func TestADifferentDialogUnderACountdownHasADifferentNonce(t *testing.T) {
	a := parsePrompt(newScreen(countdownDialog("1:13")))
	other := strings.Replace(countdownDialog("1:13"), "   4. No", "   4. No, and tell Claude why", 1)
	b := parsePrompt(newScreen(other))
	if a == nil || b == nil {
		t.Fatal("not recognised")
	}
	if a.Nonce == b.Nonce {
		t.Errorf("different options share nonce %s", a.Nonce)
	}
	c := parsePrompt(newScreen(strings.Replace(countdownDialog("1:13"), "touch /tmp/probe", "touch /tmp/other", 1)))
	if c.Nonce == a.Nonce {
		t.Errorf("a different command shares nonce %s", a.Nonce)
	}
}

func TestTheCountdownIsMatchedLooselyAroundItsAnchor(t *testing.T) {
	for _, row := range []string{
		"⚠ Claude Code will automatically deny this request in 1:13, to avoid blocking progress",
		"│ Claude will automatically deny this request in 12:05 │",
		"AUTOMATICALLY DENY THIS REQUEST IN 0:09",
		// muster#429: the reworded row, and a verb nobody has seen.
		"⚠ Claude Code will automatically block this request in 1:08, to avoid holding up an unattended session",
		"│ Claude will automatically cancel this request in 1:02:03 │",
		"automatically   block   this request in 0:09",
	} {
		if _, ok := autoDenyCountdown(row); !ok {
			t.Errorf("%q not read as a countdown", row)
		}
	}
	for _, row := range []string{
		"Do you want to proceed?",
		"automatically deny this request",
		"automatically block this request",
		"deny this request in 1:13",
		"block this request in 1:13",
		// The structure is the anchor: a clock without the sentence round it,
		// or the sentence with something other than a clock, is no countdown.
		"automatically block this request in a moment",
		"automatically this request in 1:13",
		"automatically block the request in 1:13",
		"automatically block and deny this request in 1:13",
	} {
		if _, ok := autoDenyCountdown(row); ok {
			t.Errorf("%q read as a countdown", row)
		}
	}
}

// countdownSentence is the countdown as the runtime draws it, one row.
func countdownSentence(w countdownWording, countdown string) string {
	return "⚠ Claude Code will automatically " + w.verb + " this request in " + countdown + w.tail
}

// countdownDialogRows is countdownDialogWith for a sentence drawn on the given
// rows, each without its leading space.
func countdownDialogRows(rows []string) string {
	d := permissionDialog("touch /tmp/probe && echo done", "1")
	var block []string
	for _, r := range rows {
		block = append(block, " "+r)
	}
	return strings.Replace(d, " Do you want to proceed?", strings.Join(block, "\n")+"\n Do you want to proceed?", 1)
}

// wrapWords breaks s into rows of at most width runes, at spaces, the way a
// terminal wraps a sentence. width <= 0 leaves s on one row.
func wrapWords(s string, width int) []string {
	if width <= 0 {
		return []string{s}
	}
	var rows []string
	line := ""
	for _, word := range strings.Fields(s) {
		switch {
		case line == "":
			line = word
		case utf8.RuneCountInString(line)+1+utf8.RuneCountInString(word) <= width:
			line += " " + word
		default:
			rows = append(rows, line)
			line = word
		}
	}
	if line != "" {
		rows = append(rows, line)
	}
	return rows
}

// splitAtSpaces is s split in two at every space, the way a terminal may break
// a sentence at any word boundary.
func splitAtSpaces(s string) [][2]string {
	var out [][2]string
	runes := []rune(s)
	for i, r := range runes {
		if r == ' ' {
			out = append(out, [2]string{string(runes[:i]), string(runes[i+1:])})
		}
	}
	return out
}

// muster#1035: on a narrow pane the runtime wraps the countdown sentence over
// several rows. Dropping only the row that carries the clock left the rest of
// the sentence in the question, where it took a row the command needed and
// moved the nonce. The whole sentence is dropped now, whatever row it breaks
// on, and the clock still sets autoDenyAt.
func TestAWrappedCountdownIsDroppedWhole(t *testing.T) {
	now := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	freezeClock(t, now)
	plain := parsePrompt(newScreen(countdownDialog("")))
	if plain == nil {
		t.Fatal("the dialog was not recognised as a prompt")
	}
	// The two real wordings; the third is a verb nobody has seen and is
	// covered by TestARewordedWrappedCountdownKeepsTheNonceStill.
	for _, w := range countdownWordings[:2] {
		sentence := countdownSentence(w, "1:08")
		check := func(t *testing.T, rows []string) {
			t.Helper()
			a := parsePrompt(newScreen(countdownDialogRows(rows)))
			b := parsePrompt(newScreen(countdownDialogRows(rowsWithClock(rows, "1:06"))))
			if a == nil || b == nil {
				t.Fatal("the dialog was not recognised as a prompt")
			}
			if a.Nonce != b.Nonce {
				t.Errorf("nonce moved with the countdown: %s vs %s", a.Nonce, b.Nonce)
			}
			if a.Nonce != plain.Nonce || a.Question != plain.Question {
				t.Errorf("a dialog with a countdown differs from the same one without: %q/%s vs %q/%s",
					a.Question, a.Nonce, plain.Question, plain.Nonce)
			}
			for _, row := range a.QuestionLines {
				if strings.Contains(row, "automatically") || strings.Contains(row, "unattended") ||
					strings.Contains(row, "1:08") {
					t.Errorf("questionLines carries the countdown: %q", a.QuestionLines)
				}
			}
			if a.AutoDenyAt == nil || !a.AutoDenyAt.Equal(now.Add(68*time.Second)) {
				t.Errorf("autoDenyAt = %v, want %v", a.AutoDenyAt, now.Add(68*time.Second))
			}
		}
		for _, width := range []int{60, 80, 120} {
			t.Run(w.name+"/width="+strconv.Itoa(width), func(t *testing.T) {
				check(t, wrapWords(sentence, width))
			})
		}
		for i, pair := range splitAtSpaces(sentence) {
			t.Run(w.name+"/split="+strconv.Itoa(i), func(t *testing.T) {
				check(t, pair[:])
			})
		}
	}
}

// rowsWithClock is rows with the first "1:08" replaced by another clock. The
// wrapping is the same because the clock has the same width.
func rowsWithClock(rows []string, clock string) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = strings.Replace(row, "1:08", clock, 1)
	}
	return out
}

// muster#1035: a reworded tail is not matched by the sentence's end anchor, so
// only the rows through the clock are dropped. The rest of the sentence is left
// as the screen drew it, but the nonce still holds from tick to tick.
func TestARewordedWrappedCountdownKeepsTheNonceStill(t *testing.T) {
	w := countdownWording{"reworded", "cancel", ", so an unattended session is not held up"}
	sentence := countdownSentence(w, "1:08")
	for _, width := range []int{60, 80} {
		t.Run("width="+strconv.Itoa(width), func(t *testing.T) {
			rows := wrapWords(sentence, width)
			a := parsePrompt(newScreen(countdownDialogRows(rows)))
			b := parsePrompt(newScreen(countdownDialogRows(rowsWithClock(rows, "1:06"))))
			if a == nil || b == nil {
				t.Fatal("the dialog was not recognised as a prompt")
			}
			if a.Nonce != b.Nonce {
				t.Errorf("nonce moved with the countdown: %s vs %s", a.Nonce, b.Nonce)
			}
			if a.AutoDenyAt == nil {
				t.Error("no deadline reported")
			}
		})
	}
}

// muster#1035: the wrapped reader joins rows only below the dialog's divider.
// A command that quotes the sentence, split between "in" and the clock so
// neither row matches alone, is above it and keeps both rows.
func TestACommandQuotingTheCountdownKeepsItsRows(t *testing.T) {
	command := "echo \"⚠ Claude Code will automatically block this request in\"\n" +
		"echo \"1:08, to avoid holding up an unattended session\""
	screen := strings.Replace(permissionDialog("PLACEHOLDER", "1"), "   PLACEHOLDER",
		"   "+strings.ReplaceAll(command, "\n", "\n   "), 1)
	p := parsePrompt(newScreen(screen))
	if p == nil {
		t.Fatal("not recognised")
	}
	for _, want := range []string{"this request in", "1:08, to avoid holding up an unattended session"} {
		if !strings.Contains(p.Question, want) {
			t.Errorf("question %q lost the command row %q", p.Question, want)
		}
	}
	if p.AutoDenyAt != nil {
		t.Errorf("a command quoting the sentence set a deadline: %s", p.AutoDenyAt)
	}
}

// muster#1035: a warning notice directly above the countdown is its own row.
// The wrapped reader stops at a row that opens with the warning glyph, so the
// warning stays in the question and only the countdown sentence is dropped.
func TestAWarningAboveTheCountdownStays(t *testing.T) {
	warning := "⚠ Claude Code can't be sure it read this command the way the shell will, " +
		"so it can't rule out a dangerous removal. Read the command, and don't go ahead " +
		"if you can't tell what it does."
	rows := append(wrapWords(warning, 80), wrapWords(countdownSentence(countdownWordings[1], "1:08"), 80)...)
	p := parsePrompt(newScreen(countdownDialogRows(rows)))
	if p == nil {
		t.Fatal("not recognised")
	}
	if !strings.Contains(p.Question, "can't tell what it does") {
		t.Errorf("question %q lost the warning", p.Question)
	}
	for _, row := range p.QuestionLines {
		if strings.Contains(row, "automatically") || strings.Contains(row, "unattended") {
			t.Errorf("questionLines carries the countdown: %q", p.QuestionLines)
		}
	}
	if p.AutoDenyAt == nil {
		t.Error("no deadline reported")
	}
}
