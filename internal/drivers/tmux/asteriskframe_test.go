package tmux

import (
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// One frame of the running spinner is an ASCII `*`, which opens prose rows too
// (muster#839). The painted rows below are as the runtime drew them (2.1.358,
// Linux), escape sequences included, because where the row starts and how it is
// painted are what tell a status from a row somebody wrote.

const (
	starStatus = "\x1b[38;5;174m*\x1b[39m \x1b[38;5;174mJulienning… \x1b[38;5;248m(4s · ↓\x1b[39m \x1b[38;5;248m6 tokens)\x1b[39m"
	// The colour drifts while the reply stream is silent.
	starStalled = "\x1b[38;5;211m*\x1b[39m \x1b[38;5;211mWaddling… \x1b[38;5;248m(36s · ↓\x1b[39m \x1b[38;5;248m6 tokens)\x1b[39m"
	// The shimmer repaints a few letters: at the end of the verb, and at its start.
	starShimmerEnd     = "\x1b[38;5;131m*\x1b[39m \x1b[38;5;131mCerebratin\x1b[38;5;95mg…\x1b[38;5;131m \x1b[38;5;240m(4s · ↓\x1b[39m \x1b[38;5;240m6 tokens)\x1b[39m"
	starShimmerStart   = "\x1b[38;5;215m*\x1b[39m \x1b[38;5;222mSu\x1b[38;5;215mblimating… \x1b[38;5;248m(6s · ↓\x1b[39m \x1b[38;5;248m6 tokens)\x1b[39m"
	starShimmerStartAI = "\x1b[91m*\x1b[39m \x1b[93mB\x1b[91meaming… \x1b[2m\x1b[37m(7s · ↓\x1b[0m \x1b[2m\x1b[37m6 tokens)\x1b[0m"
	// A row of a code block in the agent's answer, in the syntax colour.
	starCodeRow  = "  \x1b[38;5;153m* Contemplating… (13s · ↓ 5 tokens)\x1b[39m"
	starFinished = "\x1b[38;5;248m✻\x1b[39m \x1b[38;5;248mBaked for 0s · done 2:29 PM\x1b[39m"
	// While a tool runs the whole verb flashes another colour than the glyph
	// (muster#1011), and the space after it can be painted a third.
	starFlash = "\x1b[38;5;174m* \x1b[38;5;216mCooking…\x1b[38;5;180m \x1b[38;5;248m(13s · ↓ 472 tokens)\x1b[39m"
)

func TestAsteriskStatusLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  string
		want bool
	}{
		{"painted", starStatus, true},
		{"painted, a silent stream", starStalled, true},
		{"shimmer at the end of the verb", starShimmerEnd, true},
		{"shimmer at the start of the verb", starShimmerStart, true},
		{"shimmer under the ANSI theme", starShimmerStartAI, true},
		{"painted, no time counted yet", "\x1b[38;5;174m*\x1b[39m \x1b[38;5;174mJulienning…\x1b[39m", true},
		{"a flash while a tool runs", starFlash, true},
		{"a flash, a hook's note before the time", "\x1b[38;5;174m* \x1b[38;5;216mSprouting…\x1b[39m \x1b[38;5;248m(running PostToolUse hook · 13s · ↓ 598 tokens)\x1b[39m", true},
		{"a flash, the task's description before the time", "\x1b[38;5;174m* \x1b[38;5;216mSprouting…\x1b[39m \x1b[38;5;248m(Run the two commands (in order) · 2s)\x1b[39m", true},
		{"plain verb, a note before the time", "* Sprouting… (running PreToolUse hooks… 1/2 · 6s · ↓ 367 tokens)", true},
		// Known gap: a flash in the turn's first seconds has no time to show.
		{"a flash with no time counted", "\x1b[38;5;174m* \x1b[38;5;216mCooking…\x1b[39m", false},
		{"other colours and no time in the brackets", "\x1b[38;5;174m* \x1b[38;5;216mChecking…\x1b[39m \x1b[38;5;248m(5 files)\x1b[39m", false},
		{"one word of the phrase unpainted", "\x1b[38;5;174m* \x1b[38;5;216mChecking\x1b[39m logs… (13s)", false},
		// Colour off, as recorded, or a redacted capture: the time counted.
		{"plain verb and meter", "* Gusting… (3s · ↓ 6 tokens)", true},
		{"plain compaction", "* Compacting conversation… (1m 2s)", true},

		{"a painted bullet with words of another colour", "\x1b[38;5;231m*\x1b[39m Checking the logs…", false},
		{"a painted bullet and uncoloured words", "\x1b[38;5;174m*\x1b[39m Done, now checking… (13s · ↓ 5 tokens)", false},
		{"only the meter in the glyph's colour", "\x1b[38;5;248m*\x1b[39m Checking… \x1b[38;5;248m(13s)\x1b[39m", false},
		{"plain bullet", "* Checking…", false},
		{"plain bullet of several words", "* Done, now checking…", false},
		{"plain bullet with a bracket", "* Let me check the logs… (5 files)", false},
		{"plain bullet with no ellipsis", "* Fix the parser (13s)", false},
		{"lower case", "* checking… (13s)", false},
		{"not in the first column", "  * Gusting… (3s · ↓ 6 tokens)", false},
		{"a code block's row in the agent's answer", starCodeRow, false},
		{"another glyph", "✻ Gusting… (3s · ↓ 6 tokens)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScreen(tc.row)
			if got := asteriskStatus(s, 0); got != tc.want {
				t.Errorf("asteriskStatus(%q) = %v, want %v", tc.row, got, tc.want)
			}
		})
	}
}

func TestAsteriskStatusSessionState(t *testing.T) {
	// The row the runtime draws under its spinner, its no-break space included.
	tip := "\x1b[38;5;248m  ⎿ \u00a0Tip: Use /memory to view and manage Claude memory\x1b[39m"
	for _, tc := range []struct {
		name string
		rows []string
		want fleet.Status
	}{
		{"a first turn", []string{starStatus + "\n" + tip}, fleet.StatusWorking},
		{"under an earlier finished turn", []string{"● ok", starFinished, starStatus + "\n" + tip}, fleet.StatusWorking},
		{"a finished turn under an answer's starred row", []string{"● Here is the list.", starCodeRow, starFinished}, fleet.StatusIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(rmScreen(tc.rows...), true); got.Status != tc.want {
				t.Errorf("status = %s (%s), want %s", got.Status, got.Evidence, tc.want)
			}
		})
	}
}

// While the reply streams there is no status line, and the mode indicator is
// what says a turn is running (muster#1011). Only that row says it: the agent's
// own words, a user's statusline and the background agents' list are on the
// same screen.
func TestFooterInterruptHint(t *testing.T) {
	rule := strings.Repeat("─", 80)
	screen := func(above string, below ...string) string {
		return above + "\n" + rule + "\n❯ \n" + rule + "\n" + strings.Join(below, "\n")
	}
	const auto = "  ⏵⏵ auto mode on (shift+tab to cycle)"
	finished := "● ok\n✻ Worked for 2m 7s\n❯ and again\n● Rivers are"
	for _, tc := range []struct {
		name string
		raw  string
		want fleet.Status
	}{
		{"streaming", screen("● Rivers are", auto+" · esc to interrupt"), fleet.StatusWorking},
		{"streaming under a finished turn", screen(finished, auto+" · esc to interrupt · ← for agents"), fleet.StatusWorking},
		{"streaming, manual mode", screen(finished, "  ⏸ manual mode on · esc to interrupt"), fleet.StatusWorking},
		{"streaming, under a statusline", screen(finished, "  main · 3 files", auto+" · esc to interrupt"), fleet.StatusWorking},
		{"the turn ended", screen(finished, auto+" · ← for agents"), fleet.StatusIdle},
		{"the words in the transcript", screen("✻ Worked for 2m 7s\n  ⏵⏵ auto mode on · esc to interrupt", auto), fleet.StatusIdle},
		{"the words in a statusline", screen(finished, "  press esc · esc to interrupt", auto), fleet.StatusIdle},
		{"the words in an agent's description", screen(finished, auto+" · ↓ to manage", "  ◯ general-purpose  auto mode on · esc to interrupt"), fleet.StatusIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(tc.raw, true); got.Status != tc.want {
				t.Errorf("status = %s (%s), want %s", got.Status, got.Evidence, tc.want)
			}
		})
	}
}

// A redacted corpus case replays the colour rule only if the colour is kept, and
// keeps nothing else.
func TestAsteriskStatusRedactionKeepsPaint(t *testing.T) {
	if got := redactLine(starFlash); got != starFlash {
		t.Errorf("redactLine = %q, want the painted row kept", got)
	}
	linked := "\x1b]8;;https://example.invalid/x\x1b\\" + starFlash
	if got := redactLine(linked); strings.Contains(got, "example.invalid") {
		t.Errorf("redactLine = %q, kept a hyperlink's address", got)
	}
}

// A list the agent wrote, with no finished line under it, must not read as a
// running turn.
func TestStarredRowsAreNotARunningTurn(t *testing.T) {
	for _, rows := range [][]string{
		{"● Here is the list.", starCodeRow},
		{"● Plan:\n  * Bullet one…\n  * Compiling the parser… (12s · ↓ 5 tokens)"},
		{"* Bullet points…"},
	} {
		if got := classify(rmScreen(rows...), true); got.Status == fleet.StatusWorking {
			t.Errorf("%q read as working (%s)", rows, got.Evidence)
		}
	}
}

// The usage-limit scan must weigh this frame exactly as it weighs the others.
func TestAsteriskStatusInUsageLimit(t *testing.T) {
	notice := "  ⎿  You've hit your weekly limit · resets Aug 10"
	running := rmScreen("● An earlier answer.", notice, starStatus)
	if _, blocked := usageLimit(newScreen(running)); blocked {
		t.Error("a running turn was read as refused")
	}
}

// The redactor keeps the row only when every word of it is the runtime's.
func TestAsteriskStatusRedaction(t *testing.T) {
	for _, row := range []string{
		"* Julienning… (4s · ↓ 6 tokens)",
		"* Compacting conversation… (15s)",
		"* Twisting… (15s · ↓ 130 tokens · still thinking)",
		"* Sprouting… (5s · ↓ 589 tokens · thought for 4s)",
		"* Sprouting… (9s · ↓ 1.2k tokens · thinking with medium effort)",
		"* Sprouting… (running PostToolUse hook · 13s · ↓ 598 tokens)",
	} {
		if got := redactLine(row); got != row {
			t.Errorf("redactLine(%q) = %q, want it kept", row, got)
		}
	}
	for _, row := range []string{
		"* Checking…",
		"* Fixing the billing export… (4s)",
		"* Deploying… (the north region)",
		"* Sprouting… (Run the billing export · 2s · ↓ 179 tokens)",
	} {
		if got := redactLine(row); got == row {
			t.Errorf("redactLine(%q) kept words the runtime did not write", row)
		}
	}
}
