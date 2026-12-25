package tmux

import (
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
	} {
		if got := redactLine(row); got != row {
			t.Errorf("redactLine(%q) = %q, want it kept", row, got)
		}
	}
	for _, row := range []string{
		"* Checking…",
		"* Fixing the billing export… (4s)",
		"* Deploying… (the north region)",
	} {
		if got := redactLine(row); got == row {
			t.Errorf("redactLine(%q) kept words the runtime did not write", row)
		}
	}
}
