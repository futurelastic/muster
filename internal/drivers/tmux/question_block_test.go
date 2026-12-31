package tmux

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// muster#220: the parser kept the last three rows above the options as the
// question, a bound written when the rows above a dialog could be transcript.
// Once the dialog's header row is found nothing between it and the options can
// be, so the bound only cut a question long enough to wrap over more than three
// rows — and reported it starting mid-sentence.
//
// The rule these tests pin: a question whose start is KNOWN (the header was
// found) is reported whole, up to maxQuestionRows, keeping the rows nearest the
// options when it is longer; a question whose start is NOT known (no header)
// keeps the last unanchoredQuestionRows, as before.

// wrappedQuestion is the text wrappedMultiSelect draws as rows first..last of
// its question, joined the way the parser joins rows.
func wrappedQuestion(first, last int) string {
	rows := make([]string, 0, last-first+1)
	for i := first; i <= last; i++ {
		rows = append(rows, fmt.Sprintf("question row %d", i))
	}
	return strings.Join(rows, " ")
}

func TestAQuestionUnderItsHeaderIsReportedWhole(t *testing.T) {
	for _, rail := range []bool{true, false} {
		// 4 is the smallest height the old bound cut; 30 is the height the issue
		// measured; maxQuestionRows is the largest one reported without loss.
		for _, rows := range []int{1, 3, 4, 10, 24, 30, maxQuestionRows} {
			t.Run(fmt.Sprintf("rail=%v rows=%d", rail, rows), func(t *testing.T) {
				p := parsePrompt(newScreen(wrappedMultiSelect(rail, rows, 4)))
				if p == nil {
					t.Fatal("not recognised as a prompt at all")
				}
				if want := wrappedQuestion(1, rows); p.Question != want {
					t.Errorf("question = %q\nwant       %q", p.Question, want)
				}
				if !p.MultiSelect {
					t.Errorf("multiSelect = false; a whole question must not cost the flag")
				}
			})
		}
	}
}

// A question longer than the cap keeps the rows NEAREST the options. The ask
// sits at the end of a question, and the review screen is recognised by its
// closing line (reviewScreenPrompt), so the tail is what must survive.
func TestAQuestionPastTheCapKeepsItsLastRows(t *testing.T) {
	const extra = 8
	rows := maxQuestionRows + extra
	p := parsePrompt(newScreen(wrappedMultiSelect(true, rows, 1)))
	if p == nil || !p.MultiSelect {
		t.Fatalf("prompt = %+v; want a multi-select prompt", p)
	}
	if want := wrappedQuestion(extra+1, rows); p.Question != want {
		t.Errorf("question = %q\nwant       %q", p.Question, want)
	}
	if got := len(strings.Split(p.Question, " question row ")); got != maxQuestionRows {
		t.Errorf("question holds %d rows, want the cap, %d", got, maxQuestionRows)
	}
}

// Without a header the start is not known: the rows above a permission dialog
// are the transcript it was drawn under, and only the last few are its ask.
//
// muster#1035: the tool-permission footer ("Tab to amend") is the exception —
// with no rule anywhere in a short capture it anchors the question from the top
// of the capture and marks it partial, so the command is not cut off. The
// three-row bound is pinned here with the other footer.
func TestAQuestionWithNoHeaderKeepsOnlyItsLastRows(t *testing.T) {
	screen := "  transcript 1\n  transcript 2\n  transcript 3\n  transcript 4\n  Do you want to proceed?\n" +
		"  ❯ 1. Yes\n    2. No\n\n  Esc to cancel"
	p := parsePrompt(newScreen(screen))
	if p == nil {
		t.Fatal("not recognised as a prompt at all")
	}
	if want := "transcript 3 transcript 4 Do you want to proceed?"; p.Question != want {
		t.Errorf("question = %q, want %q", p.Question, want)
	}
}

// The same short capture under the tool-permission footer is anchored from the
// top and partial: nothing says the rows above the ask are transcript, and the
// command the dialog asks about may be among them (muster#1035).
func TestAShortToolPermissionCaptureKeepsEveryRow(t *testing.T) {
	screen := "  transcript 1\n  transcript 2\n  transcript 3\n  transcript 4\n  Do you want to proceed?\n" +
		"  ❯ 1. Yes\n    2. No\n\n  Esc to cancel · Tab to amend"
	p := parsePrompt(newScreen(screen))
	if p == nil {
		t.Fatal("not recognised as a prompt at all")
	}
	if want := "transcript 1 transcript 2 transcript 3 transcript 4 Do you want to proceed?"; p.Question != want {
		t.Errorf("question = %q, want %q", p.Question, want)
	}
	if !p.QuestionPartial {
		t.Error("QuestionPartial = false, want true when the footer anchors a short capture")
	}
}

// question and nonce digest the same rows, and both must read the same on every
// capture of the same screen: the capture is the pane plus a margin of history
// that comes and goes, and none of it is the dialog. Whole or cut, the question
// must not depend on how much history is above the dialog's opening rule.
func TestTheQuestionDoesNotDependOnTheHistoryAboveTheDialog(t *testing.T) {
	for _, rows := range []int{3, 10, 30, maxQuestionRows + 8} {
		t.Run(fmt.Sprintf("rows=%d", rows), func(t *testing.T) {
			dialog := wrappedMultiSelect(true, rows, 2)
			var question, nonce string
			for _, history := range []int{0, 1, 7, 19, 40} {
				screen := strings.Repeat("  history row\n", history) + dialog
				p := parsePrompt(newScreen(screen))
				if p == nil || !p.MultiSelect {
					t.Fatalf("history %d: prompt = %+v; want a multi-select prompt", history, p)
				}
				if question == "" {
					question, nonce = p.Question, p.Nonce
					continue
				}
				if p.Question != question {
					t.Errorf("history %d: question = %q\nwant              %q", history, p.Question, question)
				}
				if p.Nonce != nonce {
					t.Errorf("history %d: nonce = %s, want %s", history, p.Nonce, nonce)
				}
			}
		})
	}
}

// The review screen is recognised by the line that closes its question. Reading
// its whole block must keep it recognised, and put the answers a person is about
// to submit in front of them.
func TestTheReviewScreensWholeBlockStillEndsOnItsConfirmation(t *testing.T) {
	p := parsePrompt(newScreen(fixtureReviewScreen))
	if p == nil || !reviewScreenPrompt(p) {
		t.Fatalf("prompt = %+v; want the review screen", p)
	}
	want := "Review your answers ● Which approach? → The first one ● And the name? → Keep it Ready to submit your answers?"
	if p.Question != want {
		t.Errorf("question = %q\nwant       %q", p.Question, want)
	}
}

func TestQuestionPartialOnUnanchoredBound(t *testing.T) {
	t.Run("sets questionPartial when unanchored bound drops rows above the kept three", func(t *testing.T) {
		// Transcript, then a five-row question, and no rule, header or divider:
		// the bound keeps only the question's last three rows, and the prompt
		// says so rather than presenting that tail as the whole ask.
		screen := "  transcript row 1\n  transcript row 2\n  transcript row 3\n  transcript row 4\n" +
			"  transcript row 5\n  transcript row 6\n  transcript row 7\n" +
			"  question row 1\n  question row 2\n  question row 3\n  question row 4\n  question row 5\n" +
			"  ❯ 1. Yes\n    2. No\n\n  Esc to cancel"
		p := parsePrompt(newScreen(screen))
		if p == nil {
			t.Fatal("expected prompt")
		}
		if !p.QuestionPartial {
			t.Errorf("QuestionPartial = false, want true when unanchored bound dropped rows (question=%q)", p.Question)
		}
		want := "question row 3 question row 4 question row 5"
		if p.Question != want {
			t.Errorf("question = %q, want %q", p.Question, want)
		}
		wantLines := []string{"question row 3", "question row 4", "question row 5"}
		if !reflect.DeepEqual(p.QuestionLines, wantLines) {
			t.Errorf("questionLines = %q, want %q", p.QuestionLines, wantLines)
		}
	})

	t.Run("the tool-permission footer anchors the same short capture from the top", func(t *testing.T) {
		// muster#1035: the same screen under the tool-permission footer keeps
		// every row — the command may be among the rows the bound would drop —
		// and says the question is partial.
		screen := "  transcript row 1\n  transcript row 2\n  transcript row 3\n  transcript row 4\n" +
			"  transcript row 5\n  transcript row 6\n  transcript row 7\n" +
			"  question row 1\n  question row 2\n  question row 3\n  question row 4\n  question row 5\n" +
			"  ❯ 1. Yes\n    2. No\n\n  Esc to cancel · Tab to amend"
		p := parsePrompt(newScreen(screen))
		if p == nil {
			t.Fatal("expected prompt")
		}
		if !p.QuestionPartial {
			t.Errorf("QuestionPartial = false, want true when the footer anchors a short capture")
		}
		want := "transcript row 1 transcript row 2 transcript row 3 transcript row 4 transcript row 5 " +
			"transcript row 6 transcript row 7 question row 1 question row 2 question row 3 question row 4 question row 5"
		if p.Question != want {
			t.Errorf("question = %q\nwant       %q", p.Question, want)
		}
	})

	t.Run("does not set questionPartial when unanchored rows fit within the bound", func(t *testing.T) {
		screen := "  Line one\n  Do you want to proceed?\n" +
			"  ❯ 1. Yes\n    2. No\n\n  Esc to cancel"
		p := parsePrompt(newScreen(screen))
		if p == nil {
			t.Fatal("expected prompt")
		}
		if p.QuestionPartial {
			t.Errorf("QuestionPartial = true, want false when all rows fit within unanchored bound")
		}
	})

	t.Run("the tool-permission footer marks the same short capture partial", func(t *testing.T) {
		screen := "  Line one\n  Do you want to proceed?\n" +
			"  ❯ 1. Yes\n    2. No\n\n  Esc to cancel · Tab to amend"
		p := parsePrompt(newScreen(screen))
		if p == nil {
			t.Fatal("expected prompt")
		}
		if !p.QuestionPartial {
			t.Errorf("QuestionPartial = false, want true when the footer anchors a short capture")
		}
		if want := "Line one Do you want to proceed?"; p.Question != want {
			t.Errorf("question = %q, want %q", p.Question, want)
		}
	})

	t.Run("does not set questionPartial when header anchors the question", func(t *testing.T) {
		dialog := wrappedMultiSelect(true, 6, 2)
		p := parsePrompt(newScreen(dialog))
		if p == nil {
			t.Fatal("expected prompt")
		}
		if p.QuestionPartial {
			t.Errorf("QuestionPartial = true, want false for header-anchored dialog")
		}
	})
}

// The v0.38.0 shape measured on a live session: a tool-permission dialog for a
// file outside the working directories was reported with only its last three
// rows and WITHOUT questionPartial, so a reader could not tell the ask had been
// cut above them. Only the reported rows were kept, not the raw screen, so this
// screen is synthetic — invented prose above and invented identifiers — padded
// so the unanchored bound must drop the rows above the three.
func TestAQuestionCutByTheUnanchoredBoundOnAV0380ToolDialog(t *testing.T) {
	const screen = "  ● Reading a file.\n" +
		"  Read(/tmp/outside/11111111-2222-3333-4444-555555555555/tool-results/abc123.txt)\n" +
		"  This file is outside the allowed working directories.\n" +
		"  re/11111111-2222-3333-4444-555555555555/tool-results/abc123.txt, which is\n" +
		"  outside the allowed working directories.\n" +
		"  Do you want to proceed?\n" +
		"  ❯ 1. Yes\n    2. No\n\n  Esc to cancel"
	p := parsePrompt(newScreen(screen))
	if p == nil {
		t.Fatal("expected a prompt")
	}
	if !p.QuestionPartial {
		t.Errorf("QuestionPartial = false, want true: the bound dropped the rows above the three kept (question=%q)", p.Question)
	}
	want := "re/11111111-2222-3333-4444-555555555555/tool-results/abc123.txt, which is outside the allowed working directories. Do you want to proceed?"
	if p.Question != want {
		t.Errorf("question = %q\nwant       %q", p.Question, want)
	}
	wantLines := []string{
		"re/11111111-2222-3333-4444-555555555555/tool-results/abc123.txt, which is",
		"outside the allowed working directories.",
		"Do you want to proceed?",
	}
	if !reflect.DeepEqual(p.QuestionLines, wantLines) {
		t.Errorf("questionLines = %q\nwant          %q", p.QuestionLines, wantLines)
	}
}
