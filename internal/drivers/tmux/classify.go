package tmux

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
)

// This file holds everything that reads a terminal screen and guesses what
// the agent behind it is doing. It is deliberately the only such place in
// the driver: §5.1 says the interface expresses questions ("state") and
// never mechanisms ("readScreen"), so the mechanism is quarantined here
// rather than smeared across the operations.
//
// # Why almost nothing here is certain
//
// Every function below returns fleet.ConfidenceInferred, never
// ConfidenceObserved, and that is not modesty — it is measured. Claude
// Code's TUI signals that a turn is in progress with a spinner line whose
// verb is drawn at random from a large set ("Zigzagging", "Brewed",
// "Sautéed", "Worked"), and distinguishes running from finished by that
// verb's grammatical tense plus the shape of its suffix:
//
//	✻ Zigzagging… (5m 57s · ↓ 21.3k tokens)   <- running
//	✻ Worked for 2m 7s                         <- finished
//
// A driver keying on that is keying on the tense of a randomly chosen
// English word in a UI with no compatibility contract. It works today. It
// is one release note away from being wrong, and — this is the part that
// matters — wrong *silently*, because a missing spinner reads exactly like
// a finished turn.
//
// So the classifier is built to fail toward fleet.StatusUnknown rather than
// toward a plausible answer (§5.6, "degrade, never emulate"). A caller that
// sees unknown can go look; a caller that sees a confident "idle" that is
// actually "working" cannot. §2.3 makes unknown a first-class answer for
// exactly this situation, and this driver is the reason to believe that was
// the right call.
//
// # The signals that ARE structural
//
// Three do not depend on prose, and they carry the weight:
//
//   - the composer box — the "❯ " line fenced between two horizontal rules —
//     is a layout feature, not a message. Text in it is input a human typed
//     and has not submitted, which is the §2.4 refusal case.
//   - the selection footer ("Enter to select · Tab/Arrow keys to navigate")
//     is emitted by a menu widget and means the session is blocked on a
//     human choosing, which is unambiguously waiting_input.
//   - process liveness comes from the OS, not the screen.

// SGR 2 is "dim/faint". The TUI renders the composer's PLACEHOLDER hint dim
// and real typed input at normal intensity, which is the only reliable way to
// tell them apart.
//
// Matching the hint's words instead would repeat the spinner-verb mistake:
// prose in an interface with no compatibility contract. Intensity is a
// rendering attribute the TUI must use for the hint to look like a hint.
const (
	sgrDimOn  = "\x1b[2m"
	sgrReset  = "\x1b[0m"
	sgrEscape = '\x1b'
	// oscBEL is the older of the two OSC terminators. Both are in use on this
	// substrate, so both are recognised — see stripEscapes.
	oscBEL = '\x07'
)

const (
	// composerRuneMarker begins the composer (input) line of the TUI.
	composerRuneMarker = "❯"

	// shellModeMarker is what the runtime draws in place of composerRuneMarker
	// when the composer is in shell mode — a leading "!" typed or pasted into it
	// (muster#569). The rest of the composer is unchanged: the same two rules, in
	// another colour, with the row between them. Text sent into it would run as a
	// shell command, so it is a composer holding input, not a screen without one.
	shellModeMarker = "!"
	// ruleRune is the box-drawing character the TUI fences the composer
	// with. Matching a run of them, rather than an exact width, keeps this
	// independent of terminal width.
	ruleRune = '─'
	// dividerRune is the dashed row a tool-permission dialog draws between the
	// call being approved and the question about it (muster#323). It is NOT a
	// rule: isRule fences composers and bounds usage-limit and turn-failure
	// notices, and a dashed row in a diff or a table in the transcript must never
	// become one. It is read only inside a menu (isDialogDivider).
	dividerRune = '╌'
	// promptScanDepth is how far up from the bottom a prompt may reach. A
	// numbered list further up is transcript, not a question.
	promptScanDepth = 24

	// maxPromptOptions bounds how many options a prompt may enumerate. See
	// parsePrompt: the index comes from the screen, and the screen is
	// attacker-influenced in the general case.
	maxPromptOptions = 32

	// unanchoredQuestionRows is how many rows above its options a question keeps
	// when nothing says where it starts. Without the dialog's header the rows
	// above the options can be the transcript the dialog was drawn under, and
	// only the last few are its ask.
	unanchoredQuestionRows = 3
	// maxQuestionRows bounds a question whose start IS known — the dialog's
	// header was found, so every row between it and the options is the
	// question (muster#220). The screen bounds it already, but a pane an
	// agent writes to can be as tall as the agent likes, and this text is
	// reported to every reader of the session's state, digested into its nonce
	// and quoted in refusals. A longer question keeps the rows nearest the
	// options, where its ask sits.
	maxQuestionRows = 32
	// maxOptionDescriptionRunes bounds one option's description for the same
	// reason maxQuestionRows bounds a question: the rows are written by an agent,
	// and the text is reported to every reader of the session's state.
	maxOptionDescriptionRunes = 1024

	// Menu footers. There is more than one, which cost a real incident: the
	// detector knew only "Enter to select", so a folder-trust prompt and a
	// session-resume prompt — both saying "Enter to confirm" — classified as
	// unknown instead of waiting_input. A supervisor cannot tell "blocked on
	// a question" from "I cannot read this screen", so it waits forever on
	// something that will never move by itself.
	selectFooter  = "Enter to select"
	confirmFooter = "Enter to confirm"
	// A tool-permission dialog uses neither of the above. Four footers on one
	// runtime is why detection is structural first and footer second.
	amendFooter = "Tab to amend"
	// The second question-card design (muster#822, see askheader.go) words two
	// more. A multi-select question's hint carries none of the three above, and
	// neither does the hint while its free-text row has the highlight.
	toggleFooter = "space to toggle · esc to cancel"
	submitFooter = "enter to submit ·"
	// spinnerRune is ONE of the glyphs that prefix the status line — see
	// hasSpinnerGlyph for why matching this exact character was a bug. Kept
	// as a fixture anchor for tests, not used for detection.
	spinnerRune = "✻"
	// runningSuffixMarker distinguishes a running spinner ("… (5m 57s · ↓
	// 21.3k tokens)") from a finished one ("for 2m 7s"). The ellipsis is
	// a single rune in the TUI's output, not three periods.
	runningSuffixMarker = "…"
	// finishedInfix is the finished spinner's shape: "<Verb> for <duration>".
	finishedInfix = " for "
	// responseBullet marks a line the AGENT produced. Chrome does not carry
	// it, which makes it the divider between "the runtime said this just now"
	// and "the agent has since carried on".
	//
	// It is one of two glyphs: ⏺ as recorded on macOS, ● on Linux (muster#827,
	// measured on 2.1.358). Read a row through cutResponseBullet rather than by
	// matching either one.
	responseBullet      = "⏺"
	linuxResponseBullet = "●"
)

// cutResponseBullet reports whether a screen row opens with the response bullet,
// and returns the bullet and what follows it. It takes the row as painted, with
// its indent.
//
// ⏺ counts at any indent. ● counts only in the first column, where the
// transcript draws it, because the runtime also uses that glyph in chrome: the
// effort indicator `● high · /effort` sits right-aligned just above the
// composer, between a usage-limit notice and the bottom of the screen, and
// reading it as agent output would report a refused session as idle.
func cutResponseBullet(row string) (bullet, rest string, ok bool) {
	if rest, ok = strings.CutPrefix(strings.TrimSpace(row), responseBullet); ok {
		return responseBullet, rest, true
	}
	if rest, ok = strings.CutPrefix(row, linuxResponseBullet); ok {
		return linuxResponseBullet, rest, true
	}
	return "", "", false
}

// menuFooterNeedles are the menu footers folded once, for hasMenuFooter.
//
// The footers are fixed UI chrome, and their capitalisation is not a contract:
// Claude Code 2.1.345 paints "enter to confirm" where earlier builds painted
// "Enter to confirm" (muster#542). Matching the words case-sensitively made a
// folder-trust dialog, a resume chooser and every other confirm menu read as
// unknown on that build. This is the one place the classifier's comparison
// lives, so a future spelling change is handled everywhere at once.
var menuFooterNeedles = []string{
	strings.ToLower(selectFooter),
	strings.ToLower(confirmFooter),
	strings.ToLower(amendFooter),
	toggleFooter,
	submitFooter,
}

// hasMenuFooter reports whether a row carries one of the runtime's menu
// footers, ignoring case.
func hasMenuFooter(line string) bool {
	lower := strings.ToLower(line)
	for _, needle := range menuFooterNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// hasAmendFooter reports whether a row carries the tool-permission dialog's
// footer. It is the one footer no other menu paints (see amendFooter), which is
// what lets a numbered Yes/No menu under it be named a tool permission.
func hasAmendFooter(line string) bool {
	return strings.Contains(strings.ToLower(line), strings.ToLower(amendFooter))
}

// hasAmendFooterFrom reports whether any row from the given index on carries
// the tool-permission dialog's footer. It is asked before the menu scan when a
// dialog's opening rule is above the capture window (muster#581).
func hasAmendFooterFrom(lines []string, from int) bool {
	if from < 0 {
		from = 0
	}
	for _, raw := range lines[from:] {
		if hasAmendFooter(strings.TrimSpace(raw)) {
			return true
		}
	}
	return false
}

// isHookSettingsHint reports whether a row is the runtime's pointer to where
// the hook that raised this dialog is configured: "[settings] Edit
// settings.json to update hooks". It is chrome under the hook's reason, not
// part of the question (muster#581).
func isHookSettingsHint(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	return strings.HasPrefix(lower, "[settings]") && strings.Contains(lower, "hooks")
}

// dialogOverflowRow is the row a dialog paints between its options and its
// footer when what it asks about is longer than it shows:
//
//	↑ 85 more lines · flagged by a hook
//
// The runtime draws it for a write a hook flagged (muster#544). It says how
// much of the preview above the question is cut off and why the dialog was
// raised; it is neither an option, nor a description, nor a question. The
// second group is whatever follows "more lines", reason and all.
var dialogOverflowRow = regexp.MustCompile(`^[↑↓] \d+ more lines?(.*)$`)

// dialogNoticeSuffixes are the reasons the runtime appends to the overflow row.
// They are fixed wording, listed because a row that ends in anything else is
// not read as chrome: the compat check F-DIALOG fails when the runtime stops
// printing one, which is how a reworded notice is found instead of
// rediscovered as a stuck session.
var dialogNoticeSuffixes = []string{"flagged by a hook"}

// dialogNoticeSeparator stands between the overflow row's count and its reason.
const dialogNoticeSeparator = " · "

// isDialogOverflowNotice reports whether a row is the dialog's overflow notice:
// an arrow, a count and "more lines", then at most one known reason.
//
// A pane too narrow for the row does not wrap it: the runtime cuts it and ends
// it in "…", at whatever character the width falls on — "· flagged…", "· fla…",
// or "·…" with none of the reason left (muster#825). What stands before the
// ellipsis must then be the beginning of a known reason's tail, and shorter
// than all of it: a whole reason with more cut off behind it is a longer,
// unknown one.
func isDialogOverflowNotice(line string) bool {
	m := dialogOverflowRow.FindStringSubmatch(line)
	if m == nil {
		return false
	}
	if m[1] == "" {
		return true
	}
	shown, cut := strings.CutSuffix(m[1], "…")
	for _, suffix := range dialogNoticeSuffixes {
		whole := dialogNoticeSeparator + suffix
		if !cut && strings.EqualFold(shown, whole) {
			return true
		}
		if cut && len(shown) < len(whole) && strings.EqualFold(shown, whole[:len(shown)]) {
			return true
		}
	}
	return false
}

// isYesNoMenu reports whether a menu's options read as a runtime permission
// dialog: it opens with a plain "Yes" and closes with a plain "No", whatever
// grants sit between them ("allow all edits this session"). A question an
// agent asked never has this shape — the runtime appends its own free-text and
// chat rows to those, so the last option is never "No".
func isYesNoMenu(options []string) bool {
	if len(options) < 2 {
		return false
	}
	first := strings.ToLower(strings.TrimSpace(options[0]))
	last := strings.ToLower(strings.TrimSpace(options[len(options)-1]))
	return first == "yes" && last == "no"
}

// screen is a pane's captured text, split into non-empty trailing lines
// with trailing whitespace removed. The classifier only ever looks at the
// tail: scrollback above the composer is transcript, and transcript is
// whatever the agent chose to print — including, potentially, text designed
// to look like the TUI's own chrome.
type screen struct {
	lines []string
	// raw keeps the escape sequences, because one signal cannot be read
	// from the text alone: the composer's placeholder is rendered dim.
	raw []string
	// visibleTop is the index of the first row of the VISIBLE pane. Rows
	// above it came from the `-S -N` history margin: frozen scrollback, which
	// a runtime redrawing its composer in place cannot update, and which on a
	// runtime using the alternate screen predates that screen altogether
	// (muster#169). Zero means the pane height was not known when the
	// capture was taken, and every row is treated as it always was.
	visibleTop int
	// blankBelow is how many blank rows the capture ended with, dropped from
	// lines above. capture-pane pads to the pane's height, so a capture whose
	// last non-blank row is ALSO its last row (blankBelow 0) has that row on the
	// pane's bottom edge: nothing more can be drawn below it because there is
	// no row below it (muster#216). A screen with blank rows under its
	// last content is a different fact — the runtime had room and painted
	// nothing there — and is never read as a row cut off by the pane.
	blankBelow int
}

func newScreen(raw string) screen {
	return newScreenVisible(raw, 0)
}

// newScreenVisible is newScreen for a capture whose pane height is known.
// capture-pane prints one newline-terminated row per pane row, history margin
// first, so the visible pane is the last paneHeight rows of the output. That
// boundary is counted BEFORE trailing blank rows are dropped, because dropping
// them only shortens the tail and never renumbers a row above it.
func newScreenVisible(raw string, paneHeight int) screen {
	s := splitScreen(raw)
	if paneHeight > 0 {
		rows := strings.Count(raw, "\n")
		if raw != "" && !strings.HasSuffix(raw, "\n") {
			rows++
		}
		if rows > paneHeight {
			s.visibleTop = rows - paneHeight
		}
	}
	return s
}

func splitScreen(raw string) screen {
	all := strings.Split(raw, "\n")
	out := make([]string, 0, len(all))
	raws := make([]string, 0, len(all))
	for _, l := range all {
		raws = append(raws, l)
		out = append(out, strings.TrimRight(stripEscapes(l), " \t\r"))
	}
	// Drop trailing blank lines: capture-pane pads to the pane height.
	dropTrailingBlanks := func() {
		for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
			out = out[:len(out)-1]
			raws = raws[:len(raws)-1]
		}
	}
	dropTrailingBlanks()
	// The session title the runtime draws under a dialog is not part of the
	// dialog (muster#799). Dropped here, the one place a screen is built, so no
	// reader of the dialog can take a title's words for its own.
	if dialogTitleRow(out) {
		out, raws = out[:len(out)-1], raws[:len(raws)-1]
		dropTrailingBlanks()
	}
	// The trailing newline of a capture ends its last row; it is not a row.
	dropped := len(all) - len(out)
	if strings.HasSuffix(raw, "\n") {
		dropped--
	}
	return screen{lines: out, raw: raws, blankBelow: max(dropped, 0)}
}

// stripEscapes removes the ANSI sequences a pane carries so text matching works
// on what a human sees rather than on how it is painted.
//
// Two families, because both were found on one screen:
//
//   - CSI (`ESC [ … m/K/H`) — colour and cursor movement. Matching without
//     removing these was the original reason this function exists.
//
//   - OSC (`ESC ] … BEL` or `ESC ] … ESC \`) — chiefly the hyperlink the
//     runtime wraps around link text. This one was NOT removed, and unlike a
//     colour code it does not merely disturb matching: the surviving bytes are
//     PUBLISHED. Measured on a live fleet, a folder-trust prompt's question
//     reached a client as
//
//     …only proceed if you trust this configuration. \x1b]8;id=…;https://…\x1b\\Security guide\x1b]8;;\x1b\\
//
//     A client rendering that shows escape debris to a human at exactly the
//     moment it is asking them to make a security decision.
//
// Both are consumed only when TERMINATED. A capture can cut a sequence at the
// right edge of the pane, and a scanner that swallowed to end-of-line on an
// unterminated one would eat visible text — silently, and the text it would eat
// is the text being classified.
func stripEscapes(s string) string {
	if !strings.ContainsRune(s, sgrEscape) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == sgrEscape && i+1 < len(s) {
			switch s[i+1] {
			case '[':
				j := i + 2
				for j < len(s) && s[j] != 'm' && s[j] != 'K' && s[j] != 'H' {
					j++
				}
				if j < len(s) {
					i = j + 1
					continue
				}
			case ']':
				// OSC ends at BEL, or at ST (`ESC \`).
				if j, ok := oscEnd(s, i+2); ok {
					i = j
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// oscEnd finds the index just past an OSC terminator, or reports that the
// sequence is unterminated in this fragment.
func oscEnd(s string, from int) (int, bool) {
	for j := from; j < len(s); j++ {
		if s[j] == oscBEL {
			return j + 1, true
		}
		if s[j] == sgrEscape && j+1 < len(s) && s[j+1] == '\\' {
			return j + 2, true
		}
	}
	return 0, false
}

// allDim reports whether every visible character of a raw fragment is
// rendered as the runtime's muted hint — the signature of a placeholder rather
// than typed input. Muted is either of the two ways the runtime paints it:
//
//   - dim (SGR 2), which the dark themes use; or
//   - a grey foreground, which the light themes use instead and which carries no
//     dim attribute at all: ESC[38;5;240m in one, ESC[90m in another (#606).
//
// Typed input is neither: it is painted at normal intensity in the default
// foreground, with no sequence in front of it. So a fragment that is muted from
// its first visible character to its last is a hint, and one with a single
// default-coloured character in it is not.
//
// The caller passes the text AFTER the prompt marker, not the whole line: the
// marker is painted at normal intensity even when the hint beside it is dim,
// so including it makes every placeholder look partly real. That detail cost a
// test, and would have cost the fix.
//
// Sequences are read by their meaning, not their bytes. A multiplexer does not
// always write "dim on" as the bare ESC[2m: a cell that follows bold or
// coloured cells opens with ESC[0;2m, and a styled hint can carry other
// parameters beside it (ESC[2;38;5;248m). Matching only the bare bytes took
// every such placeholder for a draft, and a session whose first prompt then
// waited behind "unsent input" that nobody had typed. So every SGR sequence is
// parsed (see sgrState.apply).
//
// Returns false for a fragment with no visible character, and for one with
// none of them muted: plain text is normal intensity, which is what real input
// looks like. A runtime with colour switched off paints the hint with no
// sequence at all, which this cannot tell from typed text.
func allDim(raw string) bool {
	cells := shownCells(raw)
	return len(cells) > 0 && allMuted(cells)
}

// emptyBoxHint reports whether what follows a prompt marker is the runtime's
// hint over an empty box. It is allDim with one rune excused: the runtime draws
// its cursor over the hint's first letter, in reverse video (SGR 7) and not
// muted, on the hint it shows after a failed turn (muster#788):
//
//	ESC[7mSESC[0;2mend a message to try againESC[0m          dark themes
//	ESC[7mSESC[0mESC[38;5;240mend a message to try again     light themes
//
// The excuse is for that one rune, first and in reverse video, with muted text
// after it, and only on the session's own input row, whose marker is followed
// by a no-break space. The runtime's agent view (Left on an empty box) paints
// its own box the same way behind an ordinary space,
//
//	ESC[38;5;248m❯ESC[39m ESC[7mdESC[0mESC[38;5;248mescribe a task for a new session
//
// and Enter there starts another session, so that row must stay unsent input
// and refuse a send (measured on 2.1.358). A person's draft with the cursor on
// its first letter is painted normally after that letter, and a one-letter draft
// under the cursor has nothing after it, so both still read as typed. Measured
// on 2.1.358, with typed text, a pasted block, a command with its muted argument
// hint and a highlighted keyword: each is normal or coloured after the cursor,
// never muted alone.
//
// One case the paint cannot tell apart: a typed letter under the cursor with a
// muted suggestion after it on the same row would read as empty. The runtime
// could not be made to draw that.
func emptyBoxHint(frag string) bool {
	cells := shownCells(frag)
	if len(cells) > 0 && cells[0].reverse && strings.HasPrefix(stripEscapes(frag), "\u00a0") {
		cells = cells[1:]
	}
	return len(cells) > 0 && allMuted(cells)
}

// shownCell is the style of one visible rune, as far as telling a hint from
// typed text goes.
type shownCell struct{ muted, reverse bool }

func allMuted(cells []shownCell) bool {
	for _, c := range cells {
		if !c.muted {
			return false
		}
	}
	return true
}

// shownCells is the style of every visible, non-blank rune of a raw fragment.
func shownCells(raw string) []shownCell {
	var cells []shownCell
	var st sgrState
	rs := []rune(raw)
	for i := 0; i < len(rs); {
		if rs[i] == sgrEscape && i+1 < len(rs) {
			switch rs[i+1] {
			case '[':
				// CSI: parameter bytes, intermediate bytes, one final byte.
				j := i + 2
				for j < len(rs) && rs[j] >= 0x20 && rs[j] <= 0x3f {
					j++
				}
				if j < len(rs) {
					if rs[j] == 'm' {
						st.apply(string(rs[i+2 : j]))
					}
					i = j + 1
					continue
				}
			case ']':
				if end, ok := oscEnd(string(rs[i:]), 2); ok {
					i += len([]rune(string(rs[i:])[:end]))
					continue
				}
			}
		}
		if !unicode.IsSpace(rs[i]) {
			cells = append(cells, shownCell{muted: st.dim || st.grey, reverse: st.reverse})
		}
		i++
	}
	return cells
}

// sgrState is the part of the text style allDim and emptyBoxHint care about.
type sgrState struct {
	dim     bool // SGR 2 is in force
	grey    bool // the foreground is an explicit grey
	reverse bool // SGR 7 is in force
}

// apply folds one SGR sequence's parameter list into the state: 0 and an empty
// list reset, 2 sets dim and 22 clears it, 7 sets reverse video and 27 clears
// it, 39 and every other foreground
// colour replace the foreground, and the arguments of an extended colour
// (38/48/58 ; 5 ; n or ; 2 ; r ; g ; b) are consumed, because the 2 in a
// truecolour value is not intensity.
func (st *sgrState) apply(params string) {
	if params == "" {
		*st = sgrState{}
		return
	}
	args := strings.FieldsFunc(params, func(r rune) bool { return r == ';' || r == ':' })
	if len(args) == 0 {
		// Only separators: every parameter is empty, and an empty one means 0.
		*st = sgrState{}
		return
	}
	num := func(k int) (int, bool) {
		if k >= len(args) {
			return 0, false
		}
		n, err := strconv.Atoi(args[k])
		return n, err == nil
	}
	for k := 0; k < len(args); k++ {
		n, ok := num(k)
		if !ok {
			continue
		}
		switch {
		case n == 0:
			*st = sgrState{}
		case n == 2:
			st.dim = true
		case n == 22:
			st.dim = false
		case n == 7:
			st.reverse = true
		case n == 27:
			st.reverse = false
		case n == 39 || (n >= 30 && n <= 37) || (n >= 91 && n <= 97):
			st.grey = false
		case n == 90:
			st.grey = true
		case n == 38 || n == 48 || n == 58:
			// 5;n or 2;r;g;b follow: a colour value, not attributes. Only the
			// foreground (38) decides whether the text is a grey hint.
			mode, _ := num(k + 1)
			switch mode {
			case 5:
				c, _ := num(k + 2)
				if n == 38 {
					st.grey = greyIndex(c)
				}
				k += 2
			case 2:
				r, _ := num(k + 2)
				g, _ := num(k + 3)
				b, _ := num(k + 4)
				if n == 38 {
					st.grey = greyRGB(r, g, b)
				}
				k += 4
			}
		}
	}
}

// greyIndex reports whether a 256-colour index is a grey: bright black, the
// greys of the colour cube, or the grey ramp.
func greyIndex(c int) bool {
	switch c {
	case 8, 59, 102, 145, 188:
		return true
	}
	return c >= 232 && c <= 255
}

// greyRGB reports whether a truecolour value is a grey: its three channels
// within a few steps of each other.
func greyRGB(r, g, b int) bool {
	hi, lo := max(r, g, b), min(r, g, b)
	return hi-lo <= 8
}

// afterMarker returns the raw fragment following the composer prompt glyph,
// escapes intact.
func afterMarker(raw string) string {
	if i := strings.Index(raw, composerRuneMarker); i >= 0 {
		return raw[i+len(composerRuneMarker):]
	}
	return raw
}

// isDialogDivider reports whether a line is the dashed divider inside a dialog:
// nothing but a run of dividerRune, with no label. It is deliberately stricter
// than isRule, which tolerates a centred label — a divider has none, and the
// predicate is only ever asked about rows already inside a menu.
func isDialogDivider(line string) bool {
	trimmed := strings.TrimSpace(line)
	n := 0
	for _, r := range trimmed {
		if r != dividerRune {
			return false
		}
		n++
	}
	return n >= 4
}

// isRule reports whether a line is one of the TUI's horizontal rules. The
// rule may carry a centred label (the session name), so this checks that
// the line is made predominantly of the box-drawing rune rather than
// requiring it to be uniform.
func isRule(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	rules := 0
	for _, r := range trimmed {
		if r == ruleRune {
			rules++
		}
	}
	// A small absolute count, and nothing proportional.
	//
	// Both stricter rules were tried and both failed on real screens. An
	// absolute width (eight) missed the ONE fence that carries content: the
	// opening rule is labelled with the session name, so a long name in a
	// narrow pane leaves few rule characters. Requiring rule characters to
	// outnumber the label failed for the same reason — the label is often
	// longer than the dashes around it.
	//
	// Failing to recognise a fence is the damaging direction. It means the
	// composer is not fenced, so unsent input goes undetected and gets
	// concatenated into a message a human was still typing — invisible when
	// it happens. Over-recognising merely refuses a send, which is visible
	// and recoverable.
	//
	// This character is box-drawing (U+2500); prose does not contain it, and
	// an em dash is a different rune entirely. Transcript tables do contain
	// it, which is harmless: the composer is anchored from the bottom of the
	// screen, and a table is always above it.
	return rules >= 3
}

// composerScan is composerSpan's three-valued verdict. A caller must never
// collapse composerClipped into either of the other two: only composerFound
// and composerAbsent license any inference about what the composer holds
// (muster#134).
type composerScan int

const (
	// composerFound: prompt and last are meaningful — a fenced composer was
	// located in full.
	composerFound composerScan = iota
	// composerAbsent: the screen structurally has no composer. Distinct from
	// composerClipped below — this is a POSITIVE finding (a rule with no
	// marker between it and another rule, or a real non-rule line sitting
	// where an opening fence would have to be), not merely "search ran out
	// of rows".
	composerAbsent
	// composerClipped: the search ran off the TOP of the captured lines
	// before it could rule the composer either in or out — the capture
	// ended above wherever this composer's opening fence and/or ❯-marked
	// row actually are. This is a statement about what this driver could
	// read, not about the session: a composer may be sitting there, taller
	// than captureForClassify's window (muster#134's field case: ~80
	// on-screen rows against a ~24-row scrollback margin). Callers must
	// treat this as "cannot tell", never as "empty" and never as "found
	// holding nothing" — see composerText's own contract.
	composerClipped
)

// composerSpan locates a composer's structural boundaries in s: prompt is
// the index of its ❯-marked line, last is the index of its closing rule.
// Both are meaningless unless scan is composerFound — this walks the
// identical rule/marker search composerText always has, extracted so a
// caller that needs the composer's SHAPE (composerVisualLines) is not
// forced to re-implement the search rather than just its result.
//
// The composer is identified structurally: a line beginning with the prompt
// marker that sits between two horizontal rules. Finding it by structure
// rather than by "the line starts with ❯" matters, because the transcript
// above also contains ❯-prefixed lines — they are how the TUI echoes
// commands the human already ran (see the /remote-control fixture). Those
// are history. Only the fenced one is live input.
func composerSpan(s screen) (prompt, last int, scan composerScan) {
	prompt, last, scan, _ = locateComposer(s)
	return prompt, last, scan
}

// locateComposer is composerSpan that also says why a composer reads clipped:
// unprovenTop is true when the whole box is on screen and only its top row
// cannot be told apart from text (muster#773).
func locateComposer(s screen) (prompt, last int, scan composerScan, unprovenTop bool) {
	// The pane's bottom edge cutting the composer's closing rule off. Asked
	// first, because the walk below cannot answer it: it takes the LAST rule on
	// screen for the closing fence, and here that rule is the OPENING one, so it
	// walks up out of the composer into whatever sits above it (muster#216).
	if bottomCutComposer(s) {
		return 0, 0, composerClipped, false
	}

	// Walk back to the closing rule.
	last = -1
	for i := len(s.lines) - 1; i >= 0; i-- {
		if isRule(s.lines[i]) {
			last = i
			break
		}
	}
	if last <= 0 {
		// No rule at all, or a rule sitting in the very first row with
		// nothing above it to be a composer's interior. Not classified as
		// clipped (muster#134 draws that line at the two walks below,
		// which at least have a rule to walk up FROM) — a screen with no
		// rule in view at all is the ordinary "not the TUI" shape most
		// captures are, and treating every one of those as clipped would
		// make the clipped predicate a catch-all, exactly what it must not
		// be (see composerClipped's own doc comment).
		return 0, 0, composerAbsent, false
	}

	// Find a prompt-marked line above it, stopping at another rule.
	prompt = -1
	// shell is the topmost shell-mode row seen on the way up (muster#569). A
	// ❯ row anywhere above it in the same box wins, so a continuation row of a
	// ❯ composer that happens to open with "!" is never taken for a prompt row.
	shell := -1
	for i := last - 1; i >= 0; i-- {
		if isRule(s.lines[i]) {
			if shell < 0 {
				// The runtime's own scroll label (muster#584): a composer taller
				// than its box draws only a window of its rows, and the opening
				// rule then reads "─── ↑ N more ───" with the ❯ row among the
				// rows scrolled out of view. Rows sit between this rule and the
				// closing one, so it is the opening fence of a composer whose
				// first rows are hidden, not the bottom of something above one.
				if dir, _, ok := composerScrollLabel(s.lines[i]); ok && dir == scrollUp && i+1 < last {
					// The same visible-pane rule the end of this function applies
					// (muster#169): a fence in the history margin is not read.
					if i < s.visibleTop {
						return 0, 0, composerClipped, false
					}
					return i + 1, last, composerFound, false
				}
				return 0, 0, composerAbsent, false // opening rule reached with no composer between
			}
			break
		}
		if strings.HasPrefix(strings.TrimSpace(s.lines[i]), composerRuneMarker) {
			prompt = i
			break
		}
		if isShellModeRow(s.lines[i]) {
			shell = i
		}
		// A shell-mode row's title row is the top of its box (muster#773): the
		// walk must not climb past it and take a command echoed in the
		// transcript for the prompt row.
		if shell == i+1 && titleRow(s, i, shell, last) != fenceNo {
			break
		}
	}
	if prompt < 0 {
		prompt = shell
	}
	if prompt < 0 {
		// Ran off the top of the CAPTURE without hitting either a rule
		// (which would have meant composerAbsent, above — this driver
		// looked and found no composer between the two rules) or a ❯-marked
		// row. Those are different findings: this one never got to look,
		// because the capture ended first. muster#134's own fixture is
		// exactly this shape — a tall composer's tail, no opening fence and
		// no prompt row anywhere in the captured lines.
		return 0, 0, composerClipped, false
	}

	// THE COMPOSER MUST BE FENCED, and this check is the whole reason this
	// function is not two lines long.
	//
	// The prompt glyph is not unique to the composer: the TUI marks the
	// SELECTED ITEM of a menu with the same character. A menu therefore
	// presents a ❯-prefixed line above a rule, which is indistinguishable
	// from a composer unless the opening fence is also required.
	//
	// Observed on a live session: a selection menu whose highlighted option
	// was read as pending input. Every send to that session would have been
	// refused, forever, with a reason naming input a human never typed —
	// a session stopped by text that was never there.
	//
	// So: the first non-blank line above the prompt must be a rule. A menu's
	// preceding line is menu text and fails this; a real composer's is its
	// opening fence, which openingFence also recognises when a long session
	// title has left it too few rule runes to read as one (muster#773).
	//
	// ranOffTop tracks whether the walk below ever found a non-blank line to
	// judge at all. If every row above the prompt down to the top of the
	// capture is blank, this driver never got to see whether an opening
	// fence was there — clipped, the same reasoning as the walk above — as
	// opposed to seeing a real, non-rule line and correctly ruling the
	// composer out (fixtureMenuSelected's own shape: a question line sits
	// right above the highlighted option, settling it as composerAbsent).
	fence := firstNonBlankAbove(s.lines, prompt)
	if fence < 0 {
		return 0, 0, composerClipped, false
	}
	switch openingFence(s, fence, prompt, last) {
	case fenceNo:
		return 0, 0, composerAbsent, false
	case fenceUnsure:
		return 0, 0, composerClipped, true
	}
	// A composer is only read from the VISIBLE pane (muster#169). When
	// its opening fence sits in the history margin above the pane, the rows
	// that settled "this is a fenced composer" are scrollback. They may be an
	// older frame of this composer, or on an alternate-screen runtime,
	// output from before the runtime drew anything. Nothing here can tell
	// which, so this is the same "cannot tell" as a fence above the capture
	// altogether — clipped, never found, and no digest is published for it
	// (docs/adr/169-a-composer-is-read-from-the-visible-pane.md). A fence
	// inside the pane leaves the prompt row and every text row inside it too,
	// since both sit below the fence.
	if fence < s.visibleTop {
		return 0, 0, composerClipped, false
	}
	return prompt, last, composerFound, false
}

// scrollDir is which edge of the composer's box a scroll label sits on.
type scrollDir int

const (
	scrollUp   scrollDir = iota + 1 // "↑ N more" on the opening rule: N rows above the window
	scrollDown                      // "↓ N more" on the closing rule: N rows below the window
)

// composerScrollLabel reads the runtime's scroll label off a composer's fence
// (muster#584). A composer holding more text than its box has rows for draws a
// window of it and says, on the rule at the edge where rows are hidden, how
// many: "─── ↑ 7 more ───────". Measured on a live runtime (2.1.347): the
// opening rule carries "↑ N more" once the text has scrolled past the top of the
// box (and the ❯ row is one of the rows gone), the closing rule carries
// "↓ N more" when the cursor has been moved up and rows are hidden below.
//
// The label is the whole of the rule's content: nothing but rule runes, spaces
// and these three words, so a line of prose that happens to say "more" is not
// one. The one exception is measured (muster#773): a named session's opening
// rule carries its name after the "↑ N more" label (see titledScrollLabel).
func composerScrollLabel(line string) (dir scrollDir, hidden int, ok bool) {
	body := strings.Trim(strings.TrimSpace(line), string(ruleRune)+" ")
	f := strings.Fields(body)
	if len(f) < 3 || f[2] != "more" || (len(f) > 3 && !(f[0] == "↑" && titledScrollLabel(line))) {
		return 0, 0, false
	}
	n, err := strconv.Atoi(f[1])
	if err != nil || n < 1 {
		return 0, 0, false
	}
	switch f[0] {
	case "↑":
		return scrollUp, n, true
	case "↓":
		return scrollDown, n, true
	}
	return 0, 0, false
}

// titledScrollLabel reports whether a scroll label's rule also carries the
// session's name, in the two shapes measured on 2.1.358: a name that leaves
// room keeps a run of rule between, "─── ↑ 14 more ────── a name ─", and one
// cut short follows two spaces, "─── ↑ 14 more  a long name… ─". Either way the
// row starts with rule and ends in a space and one rule rune.
func titledScrollLabel(line string) bool {
	if !isRule(line) || !strings.HasPrefix(line, string(ruleRune)) || !titleCapped(line) ||
		strings.HasSuffix(line, string(ruleRune)+string(ruleRune)) {
		return false
	}
	_, after, found := strings.Cut(line, " more")
	return found && (strings.HasPrefix(after, "  ") || strings.HasPrefix(after, " "+string(ruleRune)))
}

// composerHiddenRows is how many of a composer's rows are scrolled out of its
// box right now, from both labels (muster#584). Zero when none says so.
func composerHiddenRows(s screen) int {
	prompt, last, scan := composerSpan(s)
	if scan != composerFound {
		return 0
	}
	hidden := 0
	for _, i := range []int{prompt - 1, last} {
		if i < 0 || i >= len(s.lines) {
			continue
		}
		if _, n, ok := composerScrollLabel(s.lines[i]); ok {
			hidden += n
		}
	}
	return hidden
}

// bottomCutComposer reports whether the screen ends on a composer's opening
// rule and its prompt row, with the pane's bottom edge where the closing rule
// and the mode row would be (muster#216): a ❯ row that is the LAST row of
// the pane, opened by a rule, with no rule below it because there is no row
// below it.
//
// Anything tall enough above the composer does this on the 24-row pane a
// created session gets. The feedback-draft card is the measured case (#215),
// about seven rows, and any other notice of that height reproduces it.
//
// It is clipped, not absent: the composer is there, and its bottom is not
// visible. "Absent" is a positive finding that nothing is there to protect
// (composerText's contract), and reading it here let a discard answer "already
// clear" for a row it could not read.
//
// Three things keep the shape narrow, because it changes what send, keys and
// discard decide for every session:
//
//   - The row must be the last row of the CAPTURE, not merely the last
//     non-blank line. capture-pane pads to the pane's height, so this is the
//     pane's bottom edge; blank rows under the prompt row are the runtime
//     having had room and painted nothing there, which a bottom edge did not
//     cause and this does not claim.
//   - The row above must be a plain rule. A box's bottom border (`╰───╯`, the
//     card's own) has rule runes in it and is what the old walk mistook for the
//     opening fence.
//   - The row must not be a numbered option. A menu's highlighted option is
//     drawn with the same ❯; menus are read as prompts first by every verb, and
//     nothing here changes how a menu reads.
func bottomCutComposer(s screen) bool {
	n := len(s.lines)
	if n < 2 || s.blankBelow != 0 {
		return false
	}
	row := strings.TrimSpace(s.lines[n-1])
	if !strings.HasPrefix(row, composerRuneMarker) && !isShellModeRow(s.lines[n-1]) {
		return false
	}
	if _, _, numbered := numberedOption(strings.TrimSpace(strings.TrimPrefix(row, composerRuneMarker))); numbered {
		return false
	}
	fence := firstNonBlankAbove(s.lines, n-1)
	if fence < 0 {
		return false
	}
	if isRule(s.lines[fence]) {
		return !strings.ContainsAny(s.lines[fence], "╭╮╰╯│")
	}
	return titleRow(s, fence, n-1, -1) != fenceNo
}

// isShellModeRow reports whether a screen row is the prompt row of a composer
// in shell mode: the shell marker in the first column, then nothing or a space
// (the runtime follows it with a no-break space). Column zero is what keeps
// this narrow — a continuation row of a wrapped composer is indented, and so is
// everything the runtime prints under the composer.
//
// The composer text read from such a row keeps its "!": composerText strips
// only the ❯ marker, so an empty shell-mode composer reads as holding "!". That
// is the honest answer — the mode is itself unsent input — and it is what keeps
// send out (text pasted there is run, not sent) and lets discard finish the
// clear, since the first C-u on an empty shell-mode row leaves the mode
// (muster#569).
func isShellModeRow(line string) bool {
	if !strings.HasPrefix(line, shellModeMarker) {
		return false
	}
	rest := line[len(shellModeMarker):]
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return unicode.IsSpace(r)
}

// screenShape is the row-by-row structure of a screen with every character of
// its text left out: R a rule, P a row opening with the ❯ marker, S a
// shell-mode row, X a row carrying box-drawing other than a rule, B a blank row
// between content rows, T any other row. It is the one thing the service logs
// about a screen that reads composer-absent (muster#569): enough to say which
// shape the runtime drew, nothing a person or an agent wrote. The rows the
// capture ended on blank are counted, not drawn.
func screenShape(s screen) string {
	var b strings.Builder
	for _, line := range s.lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			b.WriteByte('B')
		case isRule(line):
			b.WriteByte('R')
		case strings.HasPrefix(trimmed, composerRuneMarker):
			b.WriteByte('P')
		case isShellModeRow(line):
			b.WriteByte('S')
		case strings.ContainsAny(line, otherBoxDrawing):
			b.WriteByte('X')
		default:
			b.WriteByte('T')
		}
	}
	return b.String()
}

// composerAbsentShape is screenShape for a capture whose composer reads
// composerAbsent, and nothing for any other verdict: it is asked only to name
// the screens the classifier could not attribute, so the next one can be told
// apart from the shapes it already knows (muster#569).
func composerAbsentShape(c paneCapture) (shape string, ok bool) {
	s := newScreenVisible(c.text, c.height)
	if _, _, scan := composerSpan(s); scan != composerAbsent {
		return "", false
	}
	return screenShape(s) + " below=" + strconv.Itoa(s.blankBelow) + " top=" + strconv.Itoa(s.visibleTop), true
}

// composerClippedCause names, for a refusal or a state read's evidence, why a
// composer read clipped: a clause that follows "the composer". The two causes
// need opposite words. A composer taller than the capture window is one whose
// top is out of reach; one cut off by the pane's bottom edge has its top in
// plain view and is missing its bottom, and a caller told the first about the
// second would look for a paste that is not there (muster#216).
func composerClippedCause(s screen) string {
	if bottomCutComposer(s) {
		return "is cut off by the bottom edge of the pane (its opening rule and prompt row are " +
			"the last rows shown, its closing rule is not drawn)"
	}
	if _, _, _, unproven := locateComposer(s); unproven {
		return "has a row above its prompt row that this driver cannot tell is the box's top edge"
	}
	return "is taller than this driver's capture window or reaches above the visible pane"
}

// clippedOnlyAboveVisiblePane reports whether s reads composerClipped solely
// because of #169's visible-pane rule: without the pane boundary, the same
// rows would read composerFound. A refusal site counts this separately, so
// the rate at which the rule refuses a composer the driver used to read is on
// record (the check #169 asked for before deciding).
func clippedOnlyAboveVisiblePane(s screen) bool {
	if s.visibleTop == 0 {
		return false
	}
	if _, _, scan := composerSpan(s); scan != composerClipped {
		return false
	}
	whole := s
	whole.visibleTop = 0
	_, _, scan := composerSpan(whole)
	return scan == composerFound
}

// composerText returns the text a human has typed into the input box but
// not submitted, and one of three verdicts about whether a composer is
// there to hold it (muster#134).
//
// # The contract every caller must honour
//
// text is only ever meaningful when scan is composerFound — "" otherwise.
// composerAbsent is a POSITIVE finding: this driver looked at the whole
// structure a composer would occupy and confirmed there is none. Callers
// may treat that exactly as before — "nothing to protect, nothing to
// refuse against". composerClipped is NOT that: it means this driver's own
// capture ended before the search could be completed, so "" here does NOT
// mean the composer is empty, and it does NOT mean there is no composer —
// it means this driver could not tell. A caller that folds composerClipped
// into "not found" reproduces #134's own false negative one level up:
// Discard would report a residue-holding composer already clear, and
// Send's busy-guard would never fire, both exactly as if a human's unsent
// text were not there.
func composerText(s screen) (string, composerScan) {
	prompt, last, scan := composerSpan(s)
	if scan != composerFound {
		return "", scan
	}

	// A wholly dim composer is the TUI's placeholder hint, not something a
	// human typed. Treating it as pending input refuses every send to a
	// FRESH session, forever — a session the supervisor can never speak to,
	// stuck for text nobody wrote. Observed live on a newly created session.
	if prompt < len(s.raw) && emptyBoxHint(afterMarker(s.raw[prompt])) {
		return "", composerFound
	}

	text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s.lines[prompt]), composerRuneMarker))
	// Continuation lines: a long message wraps below the prompt and is still
	// unsent input. Reading only the first line would under-report it, and
	// under-reporting is the direction that corrupts a human's message.
	for i := prompt + 1; i < last; i++ {
		if i < len(s.raw) && allDim(s.raw[i]) {
			continue
		}
		if seg := strings.TrimSpace(s.lines[i]); seg != "" {
			text += " " + seg
		}
	}
	return strings.TrimSpace(text), composerFound
}

// composerVisualLines reports how many rows a composer's fenced box
// occupies on screen right now — prompt through last-1, one row for its
// first line plus one per continuation row below it — which is exactly how
// many C-u presses a clear pass should expect to need (muster#129):
// C-u (unix-line-discard) empties the ONE row the cursor sits on and leaves
// every row above it standing, and it is the on-screen row that matters,
// not the underlying logical line.
//
// # Why visual, not logical — measured, not assumed (#129's own instruction)
//
// composerText already collapses every continuation row into pending with a
// single joining space (see above), so pending's own text carries no line
// boundary a caller could count even if it wanted to. This counts the
// SCREEN's rows directly instead — which settles "visual vs logical" as a
// side effect, because a captured pane's rows are already wrapped at
// whatever width tmux rendered them at; there is no separate "logical" view
// to recover from a capture even in principle.
//
// That this is the right quantity, not merely the available one, has a real
// field measurement behind it: muster#32 recorded a composer holding
// 209 characters — continuous typed text, no line break the human put there
// — that rendered as four on-screen rows and needed four C-u presses to
// empty, corrupting on the third when the un-repeated fix of the day only
// sent one. A LOGICAL count would have read that same 209 characters as one
// line and predicted a single press was enough, which #32 is the record of
// disproving. #129's own sizing case (roughly 6.6 KB pasted, on the order of
// eighty rows at a typical pane width) is consistent with the same reading:
// a paste that size has few if any real line breaks in it, so eighty
// presses is a wrap count, not a paragraph count.
//
// scan reports exactly what composerText's own scan would report for this
// same screen — both walk composerSpan's identical structure — so a caller
// already holding a true composerFound result from composerText can treat
// this as reporting the same verdict without a separate check. A caller
// that has NOT already established composerFound must still branch on scan
// itself: 0 here means either "no composer" or "could not tell" (#134), and
// the two demand opposite handling — see composerText's own doc comment.
func composerVisualLines(s screen) (int, composerScan) {
	prompt, last, scan := composerSpan(s)
	if scan != composerFound {
		return 0, scan
	}
	// Rows scrolled out of the box still take a press each to clear (muster#584).
	return last - prompt + composerHiddenRows(s), composerFound
}

// composerCursorRowBlank reports whether the composer's BOTTOM content row —
// the row directly above the closing rule, where typing (and so the cursor)
// is assumed to sit — is empty right now (muster#132).
//
// # Why this has to be checked at all
//
// C-u is readline's unix-line-discard: kill from the cursor back to the
// START OF THE CURRENT LINE, nothing more. When that line already has
// nothing on it — the shape a payload ending in one or more real trailing
// newlines leaves behind, one blank row per newline — there is nothing to
// kill and the keystroke is a complete no-op. It does not cross the line
// boundary above it, because unix-line-discard was never defined to. A
// clear pass that only ever sends C-u is therefore stuck forever the moment
// it reaches such a row: every further press reports the identical capture,
// which reads as "genuinely stuck" (#87's futility signal) even though nothing
// about the surrounding text resists clearing at all.
//
// clearComposer uses this, each iteration, to choose the key that can
// actually make progress: BSpace crosses a line boundary — it deletes the
// one character behind the cursor, which on an empty row is the newline
// itself, merging the blank row into the end of the row above it — where
// C-u cannot.
//
// # Why the bottom row, not composerVisualLines' whole span
//
// Clearing walks backward one row at a time from wherever the cursor
// currently is, and every caller of this function has already reduced
// "where might the cursor be" to "the last row still standing" — the same
// row composerVisualLines' own count decreases from as rows disappear (see
// clearComposer). Checking any other row would be asking about text the
// cursor is not, at this moment, sitting on.
//
// scan is composerFound only in the cases composerSpan itself locates a
// composer in full; otherwise blank is meaningless and the caller gets the
// same composerAbsent/composerClipped split composerText does — a clipped
// composer's cursor row is exactly as unreadable as its text (muster
// #134), which #138's clearComposer must treat as "cannot assume blank",
// never as "assume blank". A composer that has shrunk to (or never had more
// than) its own ❯-marked line reports blank=false, never true: that line
// always carries the marker glyph as visible content, so it can never be
// the empty-row shape this exists to detect — and if the text after the
// marker is itself empty, composerText already reports the whole composer
// empty, which the clear loop treats as done before this is ever consulted.
func composerCursorRowBlank(s screen) (blank bool, scan composerScan) {
	prompt, last, scan := composerSpan(s)
	if scan != composerFound {
		return false, scan
	}
	row := last - 1
	if row <= prompt || row >= len(s.lines) {
		return false, composerFound
	}
	return strings.TrimSpace(s.lines[row]) == "", composerFound
}

// awaitingSelection reports whether the TUI is showing a menu that blocks
// on a human keypress.
func awaitingSelection(s screen) bool {
	_, blocked := selectionPrompt(s)
	return blocked
}

// parsePrompt extracts the full question a session is blocked on: every
// option in order, which one is highlighted, and a nonce over the whole thing.
//
// Options are recognised by their leading "N." rather than by any wording, so
// a new prompt from a future release is enumerated without a new matcher —
// which is the failure mode a sibling project named explicitly: "chasing them
// individually means a new matcher every time the CLI adds a screen". A menu
// that paints no numbers at all is recognised by its shape instead — see
// unnumberedMenu (muster#171).
func parsePrompt(s screen) *fleet.SessionPrompt {
	p, _ := parsePromptMenu(s)
	return p
}

// parsePromptMenu is parsePrompt plus the one fact about a menu's shape that
// ANSWERING it depends on: whether its options carry numbers.
//
// muster#171 measured the difference on the runtime. On a numbered menu
// a digit commits the answer (#168). On the unnumbered folder-trust menu a
// digit does nothing at all — the screen stayed byte-identical — and only
// arrow keys move the highlight, which Enter then confirms. A caller's
// Choice is the same 1-based index on both, but the keys that deliver it are
// not, so Respond has to know which kind of menu it is answering. The flag
// stays out of fleet.SessionPrompt: it is how this substrate delivers an
// answer, not something a caller answers differently.
func parsePromptMenu(s screen) (*fleet.SessionPrompt, bool) {
	p, shape := parsePromptShape(s)
	return p, shape.unnumbered
}

// parsePromptShape is parsePromptMenu with every fact about the menu's shape
// that answering it depends on (see menuShape), not only whether its options
// carry numbers. A menu drawn beside a preview pane is the second such fact
// (muster#204): its options are read from the list column alone, and a
// caller has to know a pane is there because a digit does not commit on it.
//
// A menu is read first. When there is none, the runtime's feedback-draft card
// is the other thing this reads (muster#215): a notice, not a menu, so it
// has no numbered options and no highlight, and it is a prompt only while it is
// what stands between a caller and the composer — see feedbackCard.answerable.
func parsePromptShape(s screen) (p *fleet.SessionPrompt, shape menuShape) {
	if p, shape = parseMenuShape(s); p != nil {
		shape.typing = textCursorOnHighlight(s, p, shape)
		return p, shape
	}
	if c, ok := liveFeedbackCard(s); ok && c.answerable() {
		return c.sessionPrompt(), menuShape{shortcuts: feedbackCardShortcuts()}
	}
	return nil, menuShape{}
}

// readPrompt is THE reading of a screen's prompt: what the state publishes as
// `state.prompt`, and what every verb that answers a prompt reads before it
// sends a key (muster#467).
//
// # Why one function, and what it does and does not promise
//
// A client draws its buttons from the state's prompt and then calls respond.
// Respond refuses a screen "that is not waiting on a prompt", so the two reads
// must be the SAME reading of whatever screen each was handed: a state that
// says "this is an external-imports question, here are its two options" and a
// respond that finds nothing on that screen would be a client shown buttons that
// cannot work. The state path and respond used to reach the parser through two
// different call chains (parsePrompt then classifyPromptKind, and
// parsePromptShape); the kind was attached on one side only. They are one call
// now, so a change to what counts as a prompt, or to its kind, lands on both.
//
// What it does NOT promise is that two captures agree: the state is built from
// one capture of the pane and a respond reads another, taken later. Over a
// screen that holds still the two readings are identical (a corpus-wide test
// pins that: TestStateAndRespondReadTheSamePromptOnEveryCorpusScreen); over a
// screen that moved between the captures they can differ, and respond says so
// instead of calling it "nothing is being asked" (see Respond).
//
// The returned prompt carries its kind (classifyPromptKind), which is the only
// thing the state added after parsing.
func readPrompt(s screen) (*fleet.SessionPrompt, menuShape) {
	p, shape := parsePromptShape(s)
	if p != nil {
		p.Kind = classifyPromptKind(p)
		if p.Kind == "" && shape.amend && !shape.unnumbered && isYesNoMenu(p.Options) {
			// A write-permission dialog offers only "Yes" and "No" (muster#544):
			// no "don't ask again" row for classifyPromptKind to key on, and its
			// question names the file, which that function never reads. What
			// names it is the footer only a tool-permission dialog paints, plus
			// options that open with Yes and close with No.
			p.Kind = fleet.PromptToolPermission
		}
	}
	return p, shape
}

// parseMenuShape is the numbered, unnumbered and preview-pane menus'
// recogniser: everything parsePromptShape read before the feedback-draft card.
func parseMenuShape(s screen) (p *fleet.SessionPrompt, shape menuShape) {
	// Detection is STRUCTURAL, not footer-based.
	//
	// Four footers have been seen on one runtime — "Enter to select · Tab/Arrow
	// keys to navigate", "Enter to confirm · Esc to cancel", and a tool-permission
	// dialog reading "Esc to cancel · Tab to amend" — and matching them meant a
	// new matcher for every screen the runtime adds, which is how this class of
	// stall stays permanently one release behind.
	//
	// What every one of them has is the thing being asked: a run of numbered
	// options near the bottom of the screen with exactly one marked as
	// highlighted. That is the question, and it is what a caller has to answer.
	p = &fleet.SessionPrompt{}
	footer := false
	// amend: the footer read was the tool-permission dialog's (muster#544).
	amend := false
	tabBar := false
	// The second question-card design (muster#822): its header was read, and
	// the Submit/Next row under a multi-select question's boxes, highlighted or
	// not.
	askCard, closing, onClosing := false, false, false
	var question []string
	from := 0
	if len(s.lines) > promptScanDepth {
		from = len(s.lines) - promptScanDepth
	}

	// A preview pane is read first, because it decides both where the window
	// starts and what a row means (muster#204). It can be taller than the
	// window — the runtime clamps one to 24 content lines, which with its
	// borders and the dialog's chrome is more rows than promptScanDepth — and
	// then option 1, on the pane's top row, falls out of it and a session
	// blocked on the dialog reads as idle. So the window is widened to the
	// pane's top, and a few rows above it for the question and header.
	pane, hasPane := findPreviewPane(s.lines)
	if hasPane {
		shape.preview = true
		if want := pane.top - previewHeaderRows; want < from {
			from = max(want, 0)
		}
	} else {
		from = dialogTop(s.lines, from)
	}
	// header is the dialog's tab bar or chip, and headerRow its row.
	header, headerRow := "", -1
	// afterRule: the previous row read was a rule. A single-question header is
	// a lone chip, which is only believed directly under the dialog's opening
	// rule — a checklist item in the agent's own prose looks the same.
	afterRule := false
	// lastNumber is the number of the numbered row read last, and since is the
	// rows read after it that were not options. Together they find where the
	// LIVE menu starts (muster#322): a number that does not rise starts a new
	// menu, and `since` is then the new menu's question.
	lastNumber := 0
	var since []string
	// A tool-permission dialog puts the call it asks about above a dashed divider
	// and the question under it (muster#323). bodyStart is where, in question,
	// the rows under the last solid rule begin; it is only believed once a
	// divider was read as well, so a menu without one reads exactly as before.
	//
	// A window widened to the dialog's opening rule (dialogTop) starts on the row
	// under it, so that rule is known without having been read.
	bodyStart, dividerSeen := 0, false
	// descs[i] is the description read under option i+1, labelCol the screen
	// column its label starts at, and gap whether a blank row has stood between
	// the last option or description row and the row being read (muster#324).
	var descs []string
	labelCol, gap := 0, false
	// lastOptionRow is the screen row of the last numbered option read, or -1.
	// It is what a live composer below the options is measured against (see the
	// check before `structural`, muster#358).
	lastOptionRow := -1
	// stray is whether a row that is neither part of the numbered run nor chrome
	// has been read since the run's last option, and footerAdjacent and
	// footerStray say what the last footer read found above it: the run with
	// nothing but chrome between, or the run with something else between
	// (muster#382). A footer says a dialog stands on the screen; these are how
	// the footer branch below tells whether the run it would license is that
	// dialog or something higher up.
	stray, footerAdjacent, footerStray := false, false, false
	ruleSeen := from > 0 && isRule(s.lines[from-1])
	// A tool-permission dialog whose opening rule is above the capture still
	// paints its own footer. That footer is enough to know the rows above it
	// are the dialog's call and question rather than transcript, so read from
	// the top of the capture instead of only the fixed window (muster#581).
	topOffScreen := false
	if !hasPane && from > 0 && !ruleSeen && hasAmendFooterFrom(s.lines, from) {
		from = 0
		topOffScreen = true
	}
	// autoDeny is the seconds left on the unattended-session countdown, or -1
	// when the dialog shows none (muster#353).
	autoDeny := -1

	// Review fix (#180 review): mask OUT the active composer's own
	// fenced rows before scanning for a menu. numberedOption/selected below
	// have no way to tell a genuine menu option apart from a MULTI-LINE
	// composer message that merely starts with "1." — Claude Code echoes a
	// composer's continuation rows with the same ❯ leader a menu's
	// highlighted option uses (composerText's own doc comment: the row after
	// the prompt wraps below it), so "1. merge PR 12 once CI is green" /
	// "2. then deploy staging" typed into a live composer parsed as a
	// two-option menu with option 1 "selected", and confirmLandedV2's own
	// dialog-race gate (which calls this via awaitingSelection) refused the
	// send outright — the exact numbered-message wedge D2 was supposed to
	// have closed.
	//
	// composerSpan is the right test for "is this really a composer" rather
	// than "is this really a menu", because on an ACTUAL selection menu
	// composerSpan itself already reads composerAbsent (composerSpan's own
	// doc comment: the fenced-composer shape a menu occupies that SAME
	// visual position instead of, per muster#58's original finding) —
	// masking only ever removes rows a real composer owns, never a real
	// menu's.
	promptRow, lastRow, composerScan := composerSpan(s)
	// Not while a preview pane is on screen (muster#204). A pane's bottom
	// border is a rule to composerSpan, so a highlighted option BELOW a short
	// pane sits between two "rules" and reads as a fenced composer — and
	// masking it made the last option, and the highlight, vanish. A composer
	// is not drawn under a dialog and its pane, so there is nothing to mask.
	maskComposer := composerScan == composerFound && !hasPane

	// lastDivider is the row of the dialog's dashed divider nearest the bottom
	// of the window, or -1 when the window holds none. A wrapped countdown sits
	// below it, in the question; the command it asks about is above it, so a
	// command that quotes the sentence is never joined into one (#1035).
	lastDivider := -1
	for i := len(s.lines) - 1; i >= from; i-- {
		if isDialogDivider(strings.TrimSpace(s.lines[i])) {
			lastDivider = i
			break
		}
	}
	// skip is how many rows of a wrapped countdown are still to be dropped.
	skip := 0

	for i, raw := range s.lines[from:] {
		idx := from + i
		if maskComposer && idx >= promptRow && idx <= lastRow {
			continue
		}
		line := strings.TrimSpace(raw)
		if hasPane && pane.contains(idx) {
			// Inside the pane's span a row is the list column and the pane's
			// cells side by side. Only the list column is read: the label is
			// the text to the left of the pane, never the box art after it, and
			// a pane row with nothing to its left carries no option at all.
			prefix, _, _ := splitPaneRow(raw)
			line = strings.TrimSpace(prefix)
			if line == "" {
				continue
			}
			if _, _, numbered := numberedOption(strings.TrimSpace(strings.TrimPrefix(line, composerRuneMarker))); !numbered && len(p.Options) > 0 {
				// A long label wraps inside its column, and the continuation
				// has no number of its own: it is the same label, not a row to
				// drop (which would report the label cut short).
				p.Options[len(p.Options)-1] += " " + line
				continue
			}
		}
		if line == "" {
			gap = true
			continue
		}
		if skip > 0 {
			// A later row of a wrapped countdown already read and dropped
			// (#1035): leave every other state of the loop untouched.
			skip--
			continue
		}
		if !hasPane && idx > lastDivider {
			if n, secs := wrappedCountdown(s.lines, idx); n > 0 {
				// The countdown is the runtime's clock, not part of the
				// question, and on a narrow pane it wraps over several rows.
				// The whole sentence is read into AutoDenyAt and its rows are
				// dropped, leaving every other state of the loop as if it had
				// not been drawn (muster#353, #1035).
				autoDeny = secs
				skip = n - 1
				continue
			}
		}
		if secs, ok := autoDenyCountdown(line); ok {
			// The countdown is the runtime's clock, not part of the question:
			// it changes every second while the dialog does not. It is read
			// into AutoDenyAt and the row is dropped, leaving every other
			// state of the loop as if it had not been drawn (muster#353).
			autoDeny = secs
			continue
		}
		if len(p.Options) == 0 && isHookSettingsHint(line) {
			// Where the hook is configured is runtime chrome under its reason,
			// not part of the ask (muster#581).
			continue
		}
		wasGap := gap
		gap = false
		wasRule := afterRule
		afterRule = isRule(line)
		selected := strings.HasPrefix(line, composerRuneMarker)
		body := strings.TrimSpace(strings.TrimPrefix(line, composerRuneMarker))
		if n, text, ok := numberedOption(body); ok {
			if n <= lastNumber && len(p.Options) > 0 {
				// A menu's numbers only rise. A row that does not is the start
				// of another menu, and the screen is read as the LAST one
				// (muster#322): a numbered list above the dialog — the agent's
				// own prose, an answered dialog still in the history margin —
				// used to supply the question and the leading options, and the
				// live menu only overwrote them by index. Nothing of the earlier
				// run survives: its options, its highlight, its footer, its
				// header and its question are not the live menu's. The rows read
				// since its last option are the new menu's question.
				p.Options, p.Selected = nil, 0
				descs = nil
				footer, amend, tabBar = false, false, false
				header, headerRow = "", -1
				askCard = false
				question = since
				bodyStart, dividerSeen, ruleSeen = 0, false, false
			}
			lastNumber, since = n, nil
			closing, onClosing = false, false
			// A numbered row is the run itself, however it is bounded below, and
			// a footer read before it is above the run, not under it.
			stray, footerAdjacent, footerStray = false, false, false
			if n > maxPromptOptions {
				// Bounded on purpose. This parses a pane whose contents are
				// written by an agent that can print anything, and padding
				// a slice up to a parsed index is unbounded allocation
				// driven by untrusted input: one transcript line reading
				// "1000000. x" hung the service until it was killed.
				//
				// A menu with more options than this is not a menu.
				continue
			}
			lastOptionRow = idx
			for len(p.Options) < n-1 {
				// A gap means a line did not parse; keep indices honest
				// rather than silently renumbering what a caller will
				// submit by index.
				p.Options = append(p.Options, "")
			}
			if len(p.Options) == n-1 {
				p.Options = append(p.Options, text)
			} else if n-1 < len(p.Options) {
				p.Options[n-1] = text
			}
			if selected {
				p.Selected = n
			}
			if !hasPane {
				labelCol = labelColumn(raw, text)
			}
			continue
		}
		if hasMenuFooter(line) {
			footer = true
			amend = amend || hasAmendFooter(line)
			footerAdjacent, footerStray = len(p.Options) > 0 && !stray, len(p.Options) > 0 && stray
			continue
		}
		if len(p.Options) > 0 && isDialogOverflowNotice(line) {
			// The dialog's own chrome under its options (muster#544), read
			// like a rule: not an option, not a description, and not a row
			// that came between the run and its footer. Counted as stray, it
			// made every hook-flagged write dialog read as no prompt at all.
			continue
		}
		if wasRule && !hasPane && len(p.Options) > 0 && isAskHeader(line) {
			// A header under a rule opens a dialog, so whatever numbered rows
			// stood above it were transcript (muster#822), as a restarted
			// numbering is (#322).
			p.Options, p.Selected, lastNumber, since = nil, 0, 0, nil
			descs, question = nil, nil
			footer, amend, tabBar = false, false, false
			stray, footerAdjacent, footerStray = false, false, false
		}
		if len(p.Options) == 0 && (isDialogTabBar(line) || (wasRule && (isDialogChip(line) || isAskHeader(line)))) {
			// The dialog's header. Everything above it is the transcript the
			// dialog was drawn under, and the header itself is not the
			// question, so neither belongs in Question (muster#204: it
			// read "…tail of the agent's prose ← ☐ Layout ☐ Theme ✔ Submit →
			// Which layout do you prefer?"). The header is not lost: it is
			// part of the nonce, below.
			tabBar = tabBar || isDialogTabBar(line)
			askCard, closing, onClosing = isAskHeader(line), false, false
			header, headerRow = line, idx
			question = nil
			bodyStart, dividerSeen, ruleSeen = 0, false, false
			continue
		}
		if askCard && len(p.Options) > 0 && isClosingLabel(body) && (selected || rowIndent(raw) <= labelCol) {
			if _, _, box := checkboxLabel(p.Options[len(p.Options)-1]); box {
				// The row that closes a multi-select question's boxes
				// (muster#822). It is the dialog's own chrome: not an option,
				// not a description, and not a row between the run and its
				// footer.
				closing, onClosing = true, selected
				continue
			}
		}
		described := false
		if len(p.Options) > 0 && !hasPane && !wasGap && !isRule(line) && !isDialogDivider(line) &&
			rowIndent(raw) >= labelCol && labelCol > 0 && p.Options[len(p.Options)-1] != "" && questionRow(line) != "" {
			described = true
			// An unnumbered row indented to its label is the option's description
			// (muster#324). It is still offered to since below: until the next
			// option shows, it cannot be told from the question of a following
			// menu, and a following menu is what resets it.
			i := len(p.Options) - 1
			if joinsAccountChangedLabel(p.Options[i], p.Options) {
				// A wrapped label row is indented exactly like a description
				// (muster#629): the account-changed dialog's options wrap their
				// tails onto the next row — option 4's "→ <new account>", and
				// option 3's organisation name (muster#741) — and reading that
				// row as a description listed a phantom extra option and cut
				// the option short. The wording it belongs to is specific enough
				// not to catch an ordinary description.
				p.Options[i] = clipRunes(p.Options[i]+" "+questionRow(line), maxOptionDescriptionRunes)
			} else {
				for len(descs) <= i {
					descs = append(descs, "")
				}
				if row := questionRow(line); row != "" {
					if descs[i] != "" {
						descs[i] += " "
					}
					descs[i] = clipRunes(descs[i]+row, maxOptionDescriptionRunes)
				}
			}
		}
		if len(p.Options) == 0 && !dividerSeen {
			if isRule(line) {
				// The dialog's opening rule is the last solid rule above its
				// divider; what stands between them is the call being asked about.
				bodyStart, ruleSeen = len(question), true
			} else if isDialogDivider(line) {
				dividerSeen = true
				continue
			}
		} else if isDialogDivider(line) {
			continue
		}
		if !isRule(line) {
			if row := questionRow(line); row != "" {
				if len(p.Options) == 0 {
					question = append(question, row)
				} else {
					since = append(since, row)
					// A row under the options that is not one's description is
					// not the run's: whatever it belongs to, a footer below it
					// is not directly under the run (muster#382).
					stray = stray || !described
				}
			}
		}
	}
	// Structure OR footer — neither alone is sufficient.
	//
	// Structure (two or more options with one highlighted) catches dialogs
	// whose footer nobody has seen before, which is the case that kept
	// costing a new matcher per release. It ALSO requires the run to have no
	// gap (see optionsAreContiguous) — a measured incident (#58) found the
	// gap-fill padding this loop uses for honesty (see the comment above)
	// doubling as a false-positive tell when nothing legitimate produced the
	// gap: ordinary transcript text happened to contain a highlighted-looking
	// line at index 2 with nothing at index 1, and the empty pad at index 1
	// was reported as a real option. No real menu ships an option with no
	// label, so a gap here means the "menu" is not one.
	//
	// Footer catches the case structure misses: a long menu whose highlighted
	// option has scrolled above the captured window. That happens on real
	// panes, and requiring the marker would classify a genuinely blocked
	// session as merely unreadable. It gaps in exactly the same shape and is
	// deliberately NOT held to the contiguity rule above — see
	// TestMenuWithScrolledOffMarkerStillCounts — because the footer is
	// itself the corroboration this branch has instead.
	if footer {
		// A runtime footer is on screen, and what stands directly above it is the
		// menu it belongs to: the footer is what licenses looking for an
		// unnumbered one (muster#171).
		//
		// That block is asked about whether or not a numbered row was read higher
		// up (muster#380). A numbered row anywhere in the window is accumulated
		// into p.Options above, and an unnumbered dialog has nothing to reset it:
		// #322's reset needs a LATER numbered row. So a numbered list in the
		// session's own transcript, above a dialog whose options carry no
		// numbers, was returned as the dialog's options by the footer branch
		// below — measured with the remote-control dialog, which a switch-off
		// then refused on every retry because the transcript did not change.
		//
		// This cannot take a numbered dialog away from its own path:
		// unnumberedMenu refuses a block that holds a numbered row ("the numbered
		// path owns this shape") and one without a single marker row, and a
		// numbered menu's highlight is always on a numbered row.
		if menu := unnumberedMenu(s.lines[from:]); menu != nil {
			menu.Nonce = promptNonce(menu)
			return menu, menuShape{unnumbered: true}
		}
		if len(p.Options) == 0 {
			// No numbered option anywhere in the window and no menu above the
			// footer: nothing to read.
			return nil, menuShape{}
		}
		if footerStray && !hasPane {
			// A numbered run that does not stand directly above the footer is not
			// the dialog the footer belongs to (muster#382).
			//
			// #380 closed the instance the unnumbered reader above could read. This
			// is the rest: a footer-bearing dialog of a shape that reader refuses (a
			// wrapped option label, options separated by blank rows, a layout not
			// seen yet), drawn under a transcript holding a numbered list, would
			// still be answered from the list — the footer only says that a dialog
			// stands somewhere on the screen, and the licence below took any
			// numbered run in the window as that dialog. Rows of the dialog itself
			// sit between the list and the footer, which is what footerStray is: the
			// run's last option (or its descriptions) was followed by a row that is
			// neither blank, a rule, a divider nor a description before the footer.
			//
			// The cost is the pre-#171 behaviour, the same one unnumberedMenu names
			// for a layout it refuses: no prompt recognised, never a guessed option
			// list. Respond answers by index, and an index into a misread list is an
			// answer to a question nobody asked. It is not the damaging direction:
			// a dialog replaces the composer, so a screen with a footer and no
			// composer reads as unknown (nothing is sent to it), never as idle.
			// A genuine numbered dialog with a row of its own chrome between its
			// options and its footer would read the same way, which is visible and
			// recoverable where a wrong answer is neither; none of the corpus's
			// screens or numbered fixtures has one.
			return nil, menuShape{}
		}
	}
	// A numbered run standing ABOVE a live composer is transcript, not a menu
	// (muster#358).
	//
	// A person's own message written as a numbered list is echoed in the
	// scrollback with the same ❯ leader a menu's highlighted option uses:
	//
	//	❯ 1. two years
	//	  2. not yet
	//	  3. wildcard
	//
	// That is a run of contiguous numbers with one marked, which is all the
	// structural test below asks for, so the echo was read as a menu for as long
	// as it was the last list on screen: while the turn it started ran, and after
	// that turn was interrupted. A client trusting it showed an answer card, and
	// the keys that answered it went to a session that was working.
	//
	// What the echo does not have is what makes a dialog a dialog. A selection
	// menu REPLACES the composer (composerSpan's own account of the shape, and
	// muster#58's original finding), so a fenced composer that opens BELOW the
	// last numbered row means the rows above it are history. Both the running
	// turn (its status line, then the composer) and the interrupted one (its
	// notice, then the composer) draw one; no menu on any corpus screen does.
	//
	// The dialog's own footer wins over this. It is the corroboration a menu
	// carries and an echo cannot (it is chrome, not something a person types), so
	// a screen that shows one is believed whatever sits below it. A preview pane
	// is left alone as well: composerSpan reads a pane's bottom border as a rule
	// (see maskComposer), so it cannot be trusted to find a composer there.
	//
	// Deliberately NOT covered: a composer this driver could not read in full
	// (composerClipped). The check needs the composer's opening row, and a clipped
	// one does not have a position to compare.
	if !footer && !hasPane && lastOptionRow >= 0 && composerScan == composerFound && promptRow > lastOptionRow {
		return nil, menuShape{}
	}
	structural := len(p.Options) >= 2 && p.Selected > 0 && optionsAreContiguous(p.Options)
	if !structural && !(footer && len(p.Options) >= 1 && (hasPane || footerAdjacent)) {
		return nil, menuShape{}
	}
	// Where the question starts decides how much of it is one.
	//
	// With no header found, the rows above the options can be the transcript the
	// dialog was drawn under: the last couple are the ask, everything above is
	// not. With the header found, the loop above dropped everything before it, so
	// every row between the header and the options IS the question, and a bound
	// of three only cut a wrapped one off at the front (muster#220). It is
	// kept whole, up to maxQuestionRows — and then from the options' side.
	//
	// Either way the question is a function of the screen, not of the history the
	// capture carries above it: whatever the window reads above the header is
	// dropped at the header, and a window that starts inside a tall dialog is
	// widened to its opening rule and no further (dialogTop). So two reads of one
	// screen report one question and one nonce. A capture that itself cuts the
	// dialog off above its opening rule keeps the last few rows as it always did
	// — except for a tool-permission dialog, whose own footer anchors the
	// question from the top of the capture and marks it partial (muster#581),
	// and a dialog with no header or divider but a known opening rule, which is
	// anchored at that rule (muster#661, below).
	//
	// #1035: the #581 branch above only runs when the capture is taller than
	// the fixed window (from > 0). A capture no taller than the window never
	// takes it, so a tool-permission dialog whose opening rule is above a SHORT
	// capture kept only the last three rows and lost the command. Its own
	// footer is read (amend) and no rule stands anywhere in the capture, so the
	// rows from the top down to the options are the call and question, not
	// transcript.
	if amend && from == 0 && !hasPane && !ruleSeen && !slices.ContainsFunc(s.lines, isRule) {
		topOffScreen = true
	}
	keep := unanchoredQuestionRows
	unanchored := true
	if headerRow >= 0 {
		keep = maxQuestionRows
		unanchored = false
	} else if dividerSeen && ruleSeen {
		// A tool-permission dialog: its opening rule is known, so the rows under
		// it — the tool's title, the command, its description, then the ask — are
		// all the question, and a bound of three cut the command off (muster#323).
		question = question[min(bodyStart, len(question)):]
		keep = maxQuestionRows
		unanchored = false
	} else if amend && (ruleSeen || topOffScreen) {
		// A footer that identifies a tool-permission dialog anchors the question
		// even when its opening rule is above the capture (muster#581): the rows
		// from the top of the capture down to its options are the call and hook
		// reason, and a bound of three cut off both.
		if ruleSeen {
			question = question[min(bodyStart, len(question)):]
		}
		keep = maxQuestionRows
		unanchored = false
	} else if ruleSeen && structural && !hasPane && (!footer || footerAdjacent) {
		// A dialog with an opening rule but no header, dashed divider or
		// tool-permission footer still knows where its question starts
		// (muster#661). Its contiguous numbered run is the structure licence
		// the parser already accepts; a footer read on the screen must be the
		// run's own (directly under it, #382) or there is nothing that says
		// this run is the live dialog. The rows from the opening rule down to
		// the options are the question, so a bound of three no longer reports
		// it from part-way through a wrapped paragraph. Rows above the rule are
		// transcript and stay out (#322, #358).
		question = question[min(bodyStart, len(question)):]
		keep = maxQuestionRows
		unanchored = false
	}
	unanchoredCut := false
	if n := len(question); n > keep {
		question = question[n-keep:]
		unanchoredCut = unanchored
	}
	p.Question = strings.Join(question, " ")
	if len(question) > 0 {
		p.QuestionLines = append([]string(nil), question...)
	}
	p.QuestionPartial = (topOffScreen && !ruleSeen) || unanchoredCut
	if autoDeny >= 0 {
		at := promptNow().Add(time.Duration(autoDeny) * time.Second).Truncate(time.Second)
		p.AutoDenyAt = &at
	}
	if headerRow >= 0 {
		shape.headerAt = headerRow + 1
		rawHeader := header // no escapes to read a highlight from: the position stays unread
		if headerRow < len(s.raw) {
			rawHeader = s.raw[headerRow]
		}
		var tabs []fleet.PromptTab
		cur := -1
		switch {
		case askCard:
			tabs, cur, shape.tab = askTabs(rawHeader)
		case isDialogTabBar(header):
			shape.tab = dialogTabPosition(rawHeader)
			tabs, cur, _ = dialogTabs(rawHeader)
		default:
			shape.tab = dialogTabPosition(rawHeader)
		}
		if len(tabs) > 0 {
			p.Tabs = tabs
			if cur >= 0 {
				p.Tab = &cur
			}
		}
		p.Nonce = promptNonceWithHeader(p, header, shape.tab)
	} else {
		p.Nonce = promptNonce(p)
	}
	shape.closed, shape.onClosing = closing, onClosing
	shape.ask = askCard
	p.MultiSelect = (tabBar || closing) && multiSelectBoxes(p, closing) > 0
	p.FreeText = freeTextOffered(p, shape)
	preview := ""
	if hasPane {
		preview = panePreview(s.lines, pane)
	}
	p.OptionDetails = optionDetails(p.Options, descs, preview, p.Selected)
	shape.amend = amend
	return p, shape
}

// labelColumn is the screen column an option's label starts at on its row, in
// runes, or 0 when the row does not end in the label as read.
func labelColumn(raw, label string) int {
	row := strings.TrimRight(raw, " \t\r")
	if label == "" || !strings.HasSuffix(row, label) {
		return 0
	}
	return utf8.RuneCountInString(row[:len(row)-len(label)])
}

// rowIndent is how many columns of blank a row starts with.
func rowIndent(raw string) int {
	row := strings.TrimRight(raw, " \t\r")
	return utf8.RuneCountInString(row) - utf8.RuneCountInString(strings.TrimLeft(row, " \t"))
}

// joinsAccountChangedLabel reports whether a row indented to the option label
// is the wrapped tail of an account-changed dialog option rather than a
// description (muster #629, #741). A wrapped label and a description are
// structurally identical on the screen, so the decision has to come from the
// wording the option opens with.
//
// "Change login" is named whole. "Continue, and don't ask again for …" is
// matched by its opening words, because the account names that follow are what
// push it past one row. "Copy to <account> (<org>) and continue" is matched the
// same way (muster#741): a long organisation name wraps the option after
// "…(<org>", so its first row cannot be required to end with " and continue".
// That option is joined only while the dialog is the account-changed one — the
// options read so far carry its "Change login" sibling — so an unrelated menu
// option that merely opens with "Copy to" stays a description.
func joinsAccountChangedLabel(option string, options []string) bool {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(option), "’", "'"))
	if s == "change login" || strings.HasPrefix(s, "continue, and don't ask again for") {
		return true
	}
	if !strings.HasPrefix(s, "copy to ") {
		return false
	}
	for _, o := range options {
		if strings.ToLower(strings.ReplaceAll(strings.TrimSpace(o), "’", "'")) == "change login" {
			return true
		}
	}
	return false
}

// clipRunes keeps the first max runes of s.
func clipRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

// optionDetails assembles SessionPrompt.OptionDetails from the descriptions
// read under each option and the preview pane's text, which belongs to the
// highlighted option. It returns nil when there is nothing to report, so the
// field is absent rather than a list of empty entries.
func optionDetails(options, descs []string, preview string, selected int) []fleet.PromptOptionDetail {
	any := false
	out := make([]fleet.PromptOptionDetail, len(options))
	for i, label := range options {
		out[i].Label = label
		if i < len(descs) && descs[i] != "" {
			out[i].Description = descs[i]
			any = true
		}
		if preview != "" && i == selected-1 {
			out[i].Preview = preview
			any = true
		}
	}
	if !any {
		return nil
	}
	return out
}

// questionRail is the rule the runtime draws down the left edge of a question
// too long for one row (muster#219): every row of the wrapped question is
// painted `│ <text>`, and a row between paragraphs is the rail alone.
const questionRail = "│"

// questionRow reads one row of a question, without the rail a wrapped question
// is drawn with. "" says the row held nothing but the rail, and is no row of the
// question at all. Only a rail at the row's start is set aside: the row's own
// words are the caller's, and a `│` inside them is theirs.
func questionRow(line string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), questionRail))
}

// dialogTop returns the row a menu is read from: from, the top of the fixed
// window, unless that window starts inside the dialog, and then the row under
// the dialog's opening rule (muster#219).
//
// A dialog is as tall as its question and its option descriptions make it — a
// question that wraps over several rows, a description under every option —
// and the window is a fixed number of rows. When it starts below the dialog's
// header the multi-select question loses the tab bar that corroborates it and
// reads as an ordinary menu whose boxes nobody may tick; when it starts below
// the first option the run has a gap and is not read as a menu at all.
//
// A dialog opens with a rule, so a window with one above its first option
// reaches the top already, and is left as it is. A window with none starts
// inside the dialog: the opening rule is the nearest one above it, because the
// rule that divides the escape rows off is below the options. Nothing widens
// unless an option or a runtime footer is there to be read, and never past the
// nearest rule — the capture is the pane plus a margin of history, so that is
// bounded by what is on screen — which is what keeps the prose above a dialog,
// numbered lists included, out of the options.
func dialogTop(lines []string, from int) int {
	if from <= 0 {
		return from
	}
	opens := false
	for _, raw := range lines[from:] {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if isRule(line) {
			return from
		}
		if _, _, numbered := numberedOption(strings.TrimSpace(strings.TrimPrefix(line, composerRuneMarker))); numbered ||
			hasMenuFooter(line) {
			opens = true
			break
		}
	}
	if !opens {
		return from
	}
	for i := from - 1; i >= 0; i-- {
		if isRule(strings.TrimSpace(lines[i])) {
			return i + 1
		}
	}
	return from
}

// The checkbox glyphs a multi-select question paints in front of each option
// label (muster#176), measured live on one runtime build: a clear box and
// a ticked one. They stay in the option text — that text is what the nonce
// digests, so a changed tick is a changed prompt, which is exactly what makes
// an answer to a stale tick state refusable.
const (
	checkboxClear  = "[ ] "
	checkboxTicked = "[✔] "
)

// checkboxLabel splits an option into its label and its checkbox, if it has
// one.
func checkboxLabel(o string) (label string, ticked, box bool) {
	switch {
	case strings.HasPrefix(o, checkboxClear):
		return strings.TrimPrefix(o, checkboxClear), false, true
	case strings.HasPrefix(o, checkboxTicked):
		return strings.TrimPrefix(o, checkboxTicked), true, true
	}
	return o, false, false
}

// isEscapeAffordance reports whether an option label, whole, is one of the
// two rows the runtime appends to every agent-asked question: the free-text
// row and the chat row. Whole-label, not prefix: an agent's own option that
// merely begins with the words is still the agent's option.
func isEscapeAffordance(label string) bool {
	return isFreeTextLabel(label) || isChatLabel(label)
}

// isFreeTextLabel reports whether an option label, whole, is the runtime's
// free-text row as it reads BEFORE anyone types into it.
//
// Once text is typed the row's label becomes that text (measured, colab-
// fleet#206), so this recognises the placeholder and nothing else — which is
// why a row that already holds text is not found again, and why a driver that
// needs the row's position after typing has to carry the index it found first.
func isFreeTextLabel(label string) bool {
	switch normalisedAffordance(label) {
	case "type something", "type something else": // the second design's wording, muster#822
		return true
	}
	return false
}

func isChatLabel(label string) bool {
	return normalisedAffordance(label) == "chat about this"
}

func normalisedAffordance(label string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(label)), ".")
}

// freeTextRow returns the 1-based index of a prompt's free-text row, or 0 when
// no option reads as the placeholder. The checkbox a multi-select question
// paints in front of it is set aside first.
func freeTextRow(p *fleet.SessionPrompt) int {
	if p == nil {
		return 0
	}
	for i, o := range p.Options {
		label, _, _ := checkboxLabel(o)
		if isFreeTextLabel(label) {
			return i + 1
		}
	}
	return 0
}

// freeTextOffered decides SessionPrompt.FreeText: whether a driver has the
// measured key sequence for answering this prompt through its free-text row
// (muster#206).
//
// Every condition is required, and each one names a layout the sequence was
// NOT measured on — the answer to those is "not offered", never a guess:
//
//   - the row is there, and reads as the placeholder;
//   - the menu is numbered (an unnumbered menu is a trust dialog, which has no
//     such row) and has no preview pane (measured to have none, so a row that
//     did appear there would be an unmeasured layout);
//   - on a plain question no option carries a checkbox. A boxed list the
//     driver does not recognise as multi-select (no tab bar) is a checklist an
//     agent painted into its own prose, and on a real checkbox a digit
//     TOGGLES rather than moving to the row;
//   - on a multi-select question the row is the one directly after the
//     boxes, which is where multiSelectBoxes already requires the escape rows
//     to start.
func freeTextOffered(p *fleet.SessionPrompt, shape menuShape) bool {
	if p == nil || shape.unnumbered || shape.preview {
		return false
	}
	idx := freeTextRow(p)
	if idx == 0 || !optionsAreContiguous(p.Options) {
		return false
	}
	boxed := false
	for _, o := range p.Options {
		if _, _, box := checkboxLabel(o); box {
			boxed = true
			break
		}
	}
	if !boxed {
		return true
	}
	return p.MultiSelect && idx == multiSelectBoxes(p, shape.closed)+1
}

// isDialogTabBar recognises the tab row above a question in the runtime's
// question dialog: `←  ☐ <header>  ✔ Submit  →`, one `☐`/`☒` per question.
// Measured on a single-question multi-select dialog and a two-question one
// (muster#176); the same row #168 modelled for tabbed dialogs.
func isDialogTabBar(line string) bool {
	return strings.HasPrefix(line, "←") && strings.HasSuffix(line, "→") &&
		strings.Contains(line, "✔ Submit")
}

// multiSelectBoxes returns how many of a parsed prompt's options are the
// question's own checkboxes — the options a Response.Choices may name — or 0
// when the prompt is not recognised as multi-select at all.
//
// # What was measured (muster#176, one runtime build, live)
//
//	←  ☒ Fruit  ✔ Submit  →
//	Which fruits do you like?
//	❯ 1. [✔] Apple
//	  2. [ ] Banana
//	  3. [✔] Cherry
//	  4. [ ] Type something
//	     Submit
//	────────────────
//	  5. Chat about this
//	Enter to select · ↑/↓ to navigate · Esc to cancel
//
// The free-text row carries a box too, and is NOT a choice: selecting it
// opens a text field. So the answerable run is the leading boxed options up
// to the first escape affordance, and everything after that run must be one
// of the runtime's two escape rows. The unnumbered "Submit" row (or "Next",
// inside a multi-question dialog) is not an option at all and never parses
// as one.
//
// The second design (muster#822) has no chat row: the unnumbered Submit/Next
// row ends the boxes, and closed says the parser read one. There the free-text
// row, once it holds text, reads as one more box and is counted as one — as it
// is in the first design, where the chat row is what ends the run.
//
// Every condition is required, and failing one yields 0 — "not recognised",
// never a guess. The tab-bar (or closing-row) requirement is checked by the
// caller, from the raw lines: it is what keeps an agent's own `[ ] todo`
// checklist, painted into a transcript above an ordinary menu, from reading as
// a multi-select question.
func multiSelectBoxes(p *fleet.SessionPrompt, closed bool) int {
	if p == nil || !optionsAreContiguous(p.Options) {
		return 0
	}
	boxes := 0
	for _, o := range p.Options {
		label, _, box := checkboxLabel(o)
		if !box || isEscapeAffordance(label) {
			break
		}
		boxes++
	}
	if boxes == 0 || (boxes == len(p.Options) && !closed) {
		// No boxes, or nothing that ends them: not the measured shape.
		return 0
	}
	for _, o := range p.Options[boxes:] {
		label, _, _ := checkboxLabel(o)
		if !isEscapeAffordance(label) {
			return 0
		}
	}
	return boxes
}

// promptTicks reports which of a multi-select question's first boxes options
// are ticked, 0-based.
func promptTicks(p *fleet.SessionPrompt, boxes int) []bool {
	out := make([]bool, boxes)
	for i := 0; i < boxes && i < len(p.Options); i++ {
		_, out[i], _ = checkboxLabel(p.Options[i])
	}
	return out
}

// unnumberedMenu recognises a select menu whose options carry no numbers
// (muster#171). Measured on the runtime's folder-trust question in a
// directory it had never seen:
//
//	Security guide
//
//	❯ No, exit
//	  Yes, I trust this folder
//
//	Enter to confirm · Esc to cancel
//
// Without numbers, the only structure left is layout, and every piece of it
// is required, because each one alone is something ordinary transcript can
// paint:
//
//   - a runtime footer, with only blank rows between it and the options —
//     the corroboration the numbered path gets from its digits;
//   - a single block of two or more non-blank rows directly above it, ended
//     by a blank row or a rule;
//   - exactly one row in that block carrying the highlight marker;
//   - every other row indented to exactly the column where the marked row's
//     text starts, so the option labels line up.
//
// Anything that fails one of these is not read as a menu at all. The cost of
// a wrapped option label, or a layout this has not seen, is the pre-#171
// behaviour (no prompt recognised), never a guessed option list: Respond
// answers by index, and an index into a misread list is an answer to a
// question nobody asked.
func unnumberedMenu(lines []string) *fleet.SessionPrompt {
	footer := -1
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if hasMenuFooter(line) {
			footer = i
			break
		}
	}
	if footer < 0 {
		return nil
	}
	end := footer - 1
	for end >= 0 && strings.TrimSpace(lines[end]) == "" {
		end--
	}
	if end < 0 {
		return nil
	}
	start := end
	for start > 0 && strings.TrimSpace(lines[start-1]) != "" && !isRule(lines[start-1]) {
		start--
	}
	block := lines[start : end+1]
	if len(block) < 2 || len(block) > maxPromptOptions {
		return nil
	}

	marker, textCol := -1, -1
	for i, raw := range block {
		rest := strings.TrimLeft(raw, " ")
		if !strings.HasPrefix(rest, composerRuneMarker) {
			continue
		}
		if marker >= 0 {
			return nil // two highlights is not one menu
		}
		after := strings.TrimPrefix(rest, composerRuneMarker)
		gap := len(after) - len(strings.TrimLeft(after, " "))
		if gap == 0 {
			return nil
		}
		marker = i
		// Columns, not bytes: the marker is one cell wide and three bytes long.
		textCol = (len(raw) - len(rest)) + 1 + gap
	}
	if marker < 0 {
		return nil
	}

	p := &fleet.SessionPrompt{Selected: marker + 1}
	for i, raw := range block {
		if isRule(raw) {
			return nil
		}
		text := strings.TrimSpace(raw)
		if i == marker {
			text = strings.TrimSpace(strings.TrimPrefix(text, composerRuneMarker))
		} else if len(raw)-len(strings.TrimLeft(raw, " ")) != textCol {
			return nil
		}
		if text == "" {
			return nil
		}
		if _, _, numbered := numberedOption(text); numbered {
			return nil // parsePromptMenu's numbered path owns this shape
		}
		p.Options = append(p.Options, text)
	}

	// The question: the last few non-blank rows above the block, stopping at
	// a rule — the same "last couple of lines" parsePrompt keeps. A row still
	// standing above the three kept is a question the reader cut, so the
	// prompt says so rather than presenting the tail as the whole ask
	// (muster#661).
	var question []string
	partial := false
	for i := start - 1; i >= 0; i-- {
		if isRule(lines[i]) {
			break
		}
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if len(question) == unanchoredQuestionRows {
			partial = true
			break
		}
		question = append([]string{line}, question...)
	}
	p.Question = strings.Join(question, " ")
	if len(question) > 0 {
		p.QuestionLines = append([]string(nil), question...)
	}
	p.QuestionPartial = partial
	return p
}

// numberedOption parses "1. Some option" into its index and text.
func numberedOption(line string) (int, string, bool) {
	i := 0
	// At most four digits: a longer run is not an option number, and
	// accumulating it would overflow before it was ever rejected.
	for i < len(line) && i < 4 && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(line) || line[i] != '.' {
		return 0, "", false
	}
	n := 0
	for _, c := range line[:i] {
		n = n*10 + int(c-'0')
	}
	if n <= 0 {
		return 0, "", false
	}
	return n, strings.TrimSpace(line[i+1:]), true
}

// optionsAreContiguous reports whether a structural match's option run has
// no gap — see parsePrompt's own comment on why a gap is a stronger tell
// than any wording could be: the padding that keeps indices honest for a
// genuinely scrolled-off menu (the footer branch) is the same padding a
// coincidental structural false-positive produces, and a real menu never
// prints an option with no label.
func optionsAreContiguous(opts []string) bool {
	for _, o := range opts {
		if o == "" {
			return false
		}
	}
	return true
}

// promptFooterPresent reports whether one of the runtime's own menu footers
// is visible in the same window parsePrompt scans.
//
// A second, minimal scan rather than a second return value threaded through
// parsePrompt's dozen call sites: this is used in exactly one place — see
// classifyAgedDetail's companion-clause check below — to decide how much
// corroboration an accepted structural prompt already has, and that call
// site is the only one that needs the footer fact on its own, separate from
// whatever kind of prompt it turned out to be.
func promptFooterPresent(s screen) bool {
	from := 0
	if len(s.lines) > promptScanDepth {
		from = len(s.lines) - promptScanDepth
	}
	for _, raw := range s.lines[from:] {
		line := strings.TrimSpace(raw)
		if hasMenuFooter(line) {
			return true
		}
	}
	return false
}

// reviewQuestion and reviewOptions are the fixed chrome of the last screen of
// every multi-question dialog: after the tabbed questions, the runtime shows
// the answers given and asks for a final confirmation (#159). Both strings
// were read out of the runtime's own binary, where they are literals — the
// confirm and cancel labels of one confirm widget, and the line rendered
// directly above it — not sampled from a capture.
const reviewQuestion = "Ready to submit your answers?"

var reviewOptions = []string{"Submit answers", "Cancel"}

// reviewScreenPrompt reports whether a parsed prompt is a multi-question
// dialog's review screen.
//
// # Why this is corroboration, not a kind
//
// That screen renders no footer — the question tabs before it do, which is
// why they classified immediately — so without this it fell into #58's
// uncorroborated-structural hold, and it is the last step of EVERY
// multi-question dialog. What corroborates it is the same class of evidence
// a footer is: fixed runtime vocabulary nothing about the session varies.
// All three must hold: exactly these two options in this order, and the
// question ending on the runtime's own confirmation line, which sits
// immediately above them and so is always inside the scanned window.
//
// It deliberately does NOT get a PromptKind. A kind is what a client filters
// on before auto-answering, and "submit the answers somebody else chose" is
// not a question a client should be answering unattended. Recognised enough
// to report at once; not recognised enough to automate.
//
// An agent's OWN question cannot reach this shape: the runtime appends its
// free-text and chat affordances to every agent-asked menu (see
// classifyPromptKind), so such a menu never has exactly two options.
func reviewScreenPrompt(p *fleet.SessionPrompt) bool {
	if p == nil || len(p.Options) != len(reviewOptions) {
		return false
	}
	for i, o := range reviewOptions {
		if p.Options[i] != o {
			return false
		}
	}
	// The second design draws no such line (muster#822). Its header says the
	// same: a tab bar with its Submit tab painted, so no question is current.
	return p.Question == reviewQuestion || strings.HasSuffix(p.Question, " "+reviewQuestion) ||
		(len(p.Tabs) >= 2 && p.Tab == nil)
}

// promptNonce is a digest of what is being asked. It changes whenever the
// question or the options change, which is what makes a stale answer
// detectable rather than silently applied to a different menu.
// usageLimit reports whether the LIVE BOTTOM of the screen says this session is
// blocked by a usage limit, and any reset time it states.
//
// # Why the live bottom, and not the screen
//
// After a resume the runtime re-renders the transcript, so an OLD limit notice
// scrolls past again. A matcher that searched the whole capture would report a
// session blocked by a limit it hit yesterday and has long since recovered
// from — an operational runbook for this fleet records exactly that trap
// ("judge by the live bottom of the pane"). So this looks only below the last
// composer fence, which is the region the runtime redraws.
//
// # Why prose is matched here at all
//
// Reluctantly, and bounded the same way classifyPromptKind is: there is no
// structural signal for "the account ran out of quota" — no spinner, no menu,
// no dialog chrome. The screen simply says so in words. Matched loosely on the
// two shapes seen in the wild, and failing to "no limit" rather than to a
// guess.
func usageLimit(s screen) (resetHint string, blocked bool) {
	// The live region is the last few transcript lines ABOVE the composer, not
	// below it: the composer and its fences are the bottom of the screen, and
	// the runtime prints its notices just before them.
	end := len(s.lines)
	for i := len(s.lines) - 1; i >= 0 && i >= len(s.lines)-promptScanDepth; i-- {
		if strings.Contains(s.lines[i], composerRuneMarker) {
			// walk up past the opening fence
			end = i
			for end > 0 && isRule(s.lines[end-1]) {
				end--
			}
			break
		}
	}
	// muster#215: a feedback-draft card sits between the agent's output and
	// the composer, and its rows are the agent's own draft — prose about whatever
	// went wrong, which can carry the very words this reads as a runtime notice.
	// The live region ends above the card.
	if c, ok := liveFeedbackCard(s); ok && c.top < end {
		end = c.top
	}
	// The notice must be the last thing the AGENT printed — not literally the
	// last line, which was too strict and missed the real shape.
	//
	// Measured on a blocked machine: the runtime prints the notice, then its
	// own continuation line, then settles its status line. So the notice is
	// never last, and a one-line rule saw nothing on a fleet that had been
	// refusing work for days. The identical shape was already recorded for a
	// failed turn — error first, status line after — and this function was
	// written before that lesson was applied here.
	//
	// What still separates a live block from a replayed one is what comes
	// AFTER: a session that carried on has agent output below the notice, and
	// agent output is marked by the runtime's own response bullet. Chrome —
	// the status line, continuation lines, blanks — is not. So scan a window
	// upward, and stop at the bullet: with no notice below it, the agent said
	// something after whatever is above.
	//
	// With a notice already found below it, the bullet is output from BEFORE
	// the refusal — an earlier answer, or a tool call of the refused turn
	// (muster#826). But the rows between are not all the runtime's: the
	// agent's wrapped prose and its tool output sit under the same bullet and
	// can say "usage limit" in any words. So past a bullet the block stands
	// only on a row runtimeNoticeRow recognises, and never while a spinner is
	// running, when such a row is a running turn's own output.
	const liveTail = 8
	var found, refused, running bool
	var hint, refusedHint string
	seen := 0
	for i := end - 1; i >= 0 && seen < liveTail; i-- {
		line := strings.ToLower(strings.TrimSpace(s.lines[i]))
		// Nor a title row (muster#773): it is the box's top edge, in the words
		// of whoever named the session.
		if line == "" || isRule(s.lines[i]) || isTitleRow(s, i) {
			continue
		}
		seen++
		// The reduced-motion status line opens with ● (muster#832). It is the
		// runtime's row, not agent output, and never a notice.
		if reducedMotionStatus(s, i) {
			running = true
			continue
		}
		// Read as painted: statusLine keys on the verb's capital.
		if busy, ok := statusLine(strings.TrimSpace(s.lines[i])); (ok && busy) || asteriskStatus(s, i) || retryStatus(s, i) {
			running = true
		}
		// The runtime's response bullet means the agent produced output after
		// whatever is above it — so anything from here up is history.
		if _, _, ok := cutResponseBullet(s.lines[i]); ok {
			if refused && !running {
				return refusedHint, true
			}
			return "", false
		}
		hit := (strings.Contains(line, "limit") &&
			(strings.Contains(line, "hit your") || strings.Contains(line, "reached") ||
				strings.Contains(line, "usage"))) ||
			strings.Contains(line, "/usage-credits")
		if !hit {
			continue
		}
		// A reset time when the screen offers one — the number an operator
		// actually needs, and the difference between "wait" and "switch".
		//
		// Keep scanning after a hit that carries no time. The notice spans
		// more than one line ("…weekly limit · resets Aug 10" then
		// "/usage-credits to finish…"), and scanning upward meets the
		// continuation FIRST — so returning on the first hit found the block
		// and threw the reset time away, which is the one detail an operator
		// wants.
		found = true
		if hint == "" {
			if h, ok := resetHintIn(line); ok {
				hint = h
			}
		}
		// The hint as it stood at the refusal's own row: a row above it is not
		// part of the notice and must not lend it a reset time.
		if runtimeNoticeRow(line) {
			refused, refusedHint = true, hint
		}
	}
	return hint, found
}

// runtimeNoticeRow reports whether a trimmed, lowercased row opens a refusal
// the runtime itself drew: under its result gutter, in its own opening words
// (measured: "⎿  You've hit your 5-hour limit · resets …"). Tool output shares
// the gutter and prose shares the words; neither normally has both, because
// what a tool printed, or what the agent wrote about a limit, does not open
// with the runtime's sentence.
func runtimeNoticeRow(line string) bool {
	rest, ok := strings.CutPrefix(line, toolResultMarker)
	if !ok {
		return false
	}
	rest = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(rest)), "’", "'")
	return strings.HasPrefix(rest, "you've hit your") || strings.HasPrefix(rest, "you've reached your")
}

// resetHintIn looks for the runtime's own words about when a limit lifts, in
// one already-lowercased line of prose.
//
// Factored out so the same rule applies whether the prose comes from a live
// screen line (usageLimit) or from the runtime's own durable record
// (latestAPIError, #56) — both are the runtime's words, and a caller must not
// be able to tell which source produced a given hint from the rule that
// extracted it.
func resetHintIn(line string) (hint string, ok bool) {
	for _, marker := range []string{"resets ", "try again ", "available again "} {
		if k := strings.Index(line, marker); k >= 0 {
			rest := strings.TrimSpace(line[k+len(marker):])
			if len(rest) > 40 {
				rest = rest[:40]
			}
			return rest, true
		}
	}
	return "", false
}

// retryableWords reports whether already-lowercased prose says a failure is
// temporary, the same test lastTurnFailed and latestAPIError (#56) both make
// — from the runtime's own words, never from a status code decided here (see
// lastTurnFailed's own comment for why that distinction matters).
func retryableWords(lower string) bool {
	return strings.Contains(lower, "temporary") || strings.Contains(lower, "try again")
}

// trimToSentence keeps prose to roughly one sentence: the rest is usually a
// support URL or advice a human does not need repeated in every listing.
// Shared by lastTurnFailed (screen) and latestAPIError (record, #56) so a
// caller sees the same shape of Reason regardless of source.
func trimToSentence(s string, max int) string {
	s = strings.TrimSpace(s)
	if cut := strings.IndexAny(s, ".\n"); cut > 0 {
		s = s[:cut]
	}
	if len(s) > max {
		s = s[:max]
	}
	return s
}

// promptEchoRows returns the rows of the runtime's echo of the user's own
// prompt, above the composer: the ❯-prefixed first row and the rows that
// continue it, indented by two spaces. A prompt long enough to wrap (or one
// carrying a line break) is drawn that way — `testdata/corpus/
// numbered-list-echo-over-running-turn` shows it — so leaving out only the ❯
// row is not enough.
//
// The echo ends at the runtime's own marks: a row that starts at the left
// margin (its bullet, its spinner line, the next ❯), a rule, or its result
// gutter at the continuation rows' own indent. The gutter is how it draws a
// refusal directly under a prompt, with no blank row between (`testdata/corpus/
// usage-limit-under-earlier-answer`). A blank row alone does not end the echo:
// an empty line in a prompt is drawn as one, and the prompt goes on below it
// (muster#883). A gutter the user pasted keeps its own leading spaces, so it
// sits deeper than the runtime's and stays part of the echo.
//
// muster#821: a human asking "why do I get API Error: 500 here" puts the very
// words lastTurnFailed reads as a runtime notice into that echo, and the
// runtime's own refusal is never part of it. So every echo row must be left
// out of the window; the refusal below (or above) it is still found.
func promptEchoRows(s screen, end int) map[int]bool {
	rows := map[int]bool{}
	for i := 0; i < end; i++ {
		if !strings.HasPrefix(strings.TrimSpace(s.lines[i]), composerRuneMarker) {
			continue
		}
		rows[i] = true
		for j := i + 1; j < end; j++ {
			if blankRow(s.lines[j]) {
				continue
			}
			if !strings.HasPrefix(s.lines[j], "  ") || isRule(s.lines[j]) || isResultGutterRow(s.lines[j]) {
				break
			}
			rows[j] = true
		}
	}
	return rows
}

// isResultGutterRow reports whether a row opens with the runtime's result
// gutter where the runtime draws it, two columns in.
func isResultGutterRow(line string) bool {
	return indentOf(line) == pendingContinuationIndent &&
		strings.HasPrefix(line[pendingContinuationIndent:], toolResultMarker)
}

// lastTurnFailed reports whether the live region shows the most recent turn
// ending in an error, and what the runtime said about it.
//
// # Why a window here, and exactly one line for the usage limit
//
// usageLimit demands the notice be the LAST live line, because a limit notice
// with work beneath it is history. This one cannot: the runtime prints the
// error and THEN settles its status line, so the error is never last. The
// window is a few lines, and the same replay hazard is handled differently —
// a session that errored and then carried on has that later work in the
// window, pushing the error out of it.
//
// # What "retryable" means, and where it comes from
//
// From the screen, not from us. The runtime says "usually temporary — try
// again in a moment" when it believes the failure is transient, and that
// sentence is the difference between a supervisor poking the session and a
// human being called. Inferring it from a status code instead would mean
// deciding, here, which of somebody else's error codes are worth retrying.
func lastTurnFailed(s screen) (*fleet.TurnEnd, bool) {
	end := len(s.lines)
	for i := len(s.lines) - 1; i >= 0 && i >= len(s.lines)-promptScanDepth; i-- {
		if strings.Contains(s.lines[i], composerRuneMarker) {
			end = i
			for end > 0 && isRule(s.lines[end-1]) {
				end--
			}
			break
		}
	}
	// muster#215: a feedback-draft card sits between the agent's output and
	// the composer, and its rows are the agent's own draft — prose about whatever
	// went wrong, which can carry the very words this reads as a runtime notice.
	// The live region ends above the card.
	if c, ok := liveFeedbackCard(s); ok && c.top < end {
		end = c.top
	}
	echo := promptEchoRows(s, end)
	const window = 6
	var seen []string
	for i := end - 1; i >= 0 && len(seen) < window; i-- {
		line := strings.TrimSpace(s.lines[i])
		if line == "" || isRule(s.lines[i]) || isTitleRow(s, i) {
			continue
		}
		// muster#821: the TUI echoes the user's OWN prompt above the
		// composer, ❯-prefixed, and a human asking "why do I get API Error:
		// 500" puts the very words this reads as a runtime notice into that
		// echo. The whole echo is left out — not only its first row — because a
		// prompt long enough to wrap (or one with a line break) is drawn as
		// continuation rows, and matching one would call a turn failed before
		// one had answered, with no runtime record yet to correct it.
		if echo[i] {
			continue
		}
		seen = append([]string{line}, seen...)
	}
	joined := strings.Join(seen, " ")
	lower := strings.ToLower(joined)

	// Matched on the runtime's error banner rather than on any status code:
	// the banner is what the runtime prints when a turn dies, and the code is
	// an implementation detail that has already changed shape once.
	marker := "api error"
	k := strings.Index(lower, marker)
	if k < 0 {
		return nil, false
	}
	reason := trimToSentence(joined[k:], 120)
	return &fleet.TurnEnd{
		Outcome:   "failed",
		Reason:    reason,
		Retryable: retryableWords(lower),
	}, true
}

// noteLastTurn adds the failed-turn footnote to a state that would otherwise
// read as a session merely up and waiting for work, when the live region shows
// the most recent turn died.
//
// muster#821: a turn refused before it painted a spinner — a sign-in refused
// on its first turn, for one — leaves a screen with no spinner line at all, so
// the branch that used to be the only caller of lastTurnFailed (a FINISHED
// spinner line) is never reached and the failed turn goes unrecorded. The
// footnote is the same one that branch carries; only the evidence differs,
// because there is no spinner line to name.
func noteLastTurn(st fleet.SessionState, s screen) fleet.SessionState {
	if turn, failed := lastTurnFailed(s); failed {
		st.LastTurn = turn
		st.Evidence = "turn ended in an error; session is up and will accept input"
	}
	return st
}

// classifyPromptKind recognises which question a prompt is asking (§2.7's
// Kind), or returns empty when it does not recognise it.
//
// # This is prose matching, and that is the point
//
// Everything else in this file avoids matching the runtime's words. This
// function does the opposite deliberately, for one reason: the alternative is
// not "no prose matching" — it is prose matching in every client that wants to
// answer a prompt safely, which is the same fragility multiplied. Quarantining
// it here means it fails to EMPTY, and one place needs fixing when the runtime
// rewords a screen.
//
// # It reads the OPTIONS only. Never the question.
//
// This rule was learned in production, twenty minutes after the first version
// shipped. A ship-decision prompt was labelled bypass-permissions because the
// AGENT had written "No auth bypass" in its question text — and a client
// filtering on that kind would have auto-answered somebody's merge decision.
//
// The question is written by the agent. The options of a RUNTIME dialog are
// fixed strings the runtime emits. Matching agent-authored text is not merely
// fragile, it is injectable: an agent that writes "resume from summary" in its
// own question could have its decision auto-answered by a client that trusts
// the kind. Only the runtime's own option text is eligible.
//
// # And a question the agent asked is never a runtime dialog
//
// When an agent asks its own question, the runtime appends affordances no
// runtime dialog has — an escape hatch to type freely, or to chat instead.
// Their presence is a structural tell that this prompt belongs to the agent,
// and it disqualifies classification outright rather than being weighed.
func classifyPromptKind(p *fleet.SessionPrompt) fleet.PromptKind {
	if p == nil || len(p.Options) == 0 {
		return ""
	}
	// A kind the parser established from STRUCTURE stands (muster#215): the
	// feedback-draft card is recognised by its box and its key row, not by its
	// options, whose words ("review", "send", "dismiss") are ordinary and would
	// match anything. Nothing below runs on option text alone for this kind.
	if p.Kind != "" {
		return p.Kind
	}
	lower := make([]string, 0, len(p.Options))
	for _, o := range p.Options {
		// A multi-select question paints a checkbox in front of every label,
		// the free-text row's included (muster#176). Stripped here so
		// the agent-question guard below still sees "type something" at the
		// start of that row — with the box left on, the guard missed, and an
		// agent's checkbox option reading "allow this" could be labelled a
		// tool permission.
		label, _, _ := checkboxLabel(o)
		// The runtime prints a typographic apostrophe ("don’t") in this row on
		// current builds and an ASCII one on older ones; both are the same text
		// to a needle written once (muster#323).
		label = strings.ReplaceAll(label, "’", "'")
		lower = append(lower, strings.ToLower(label))
	}
	// Agent-authored question → not a runtime dialog, whatever it resembles.
	for _, o := range lower {
		if strings.HasPrefix(o, "type something") || strings.HasPrefix(o, "chat about") {
			return ""
		}
	}
	// All needles must appear in ONE option. Spreading them across the set
	// is how unrelated words combine into a false match.
	hasOption := func(needles ...string) bool {
		for _, o := range lower {
			all := true
			for _, n := range needles {
				if !strings.Contains(o, n) {
					all = false
					break
				}
			}
			if all {
				return true
			}
		}
		return false
	}
	switch {
	case hasOption("resume", "summary"):
		return fleet.PromptResumeChooser
	case hasOption("trust", "folder"):
		return fleet.PromptFolderTrust
	case hasOption("trust", "settings"):
		return fleet.PromptSettingsTrust
	case hasOption("allow", "external", "imports") && hasOption("disable", "external", "imports"):
		// Both halves, each in ONE option: the runtime offers this question as
		// an accept and a decline of the same thing, and a screen that carries
		// only one of them is a screen this rule has not been measured on. It
		// fails to empty rather than to a kind a consent would then answer
		// (muster #211).
		return fleet.PromptExternalImports
	case hasOption("retry now") && hasOption("sign in again"):
		// The start-failure screen of a refused credential (muster #614). Both
		// halves, each in ONE option, like external-imports: a screen carrying
		// only "Retry now" is a retry offer for some other failure and is not
		// named a credential problem.
		return fleet.PromptSignInRequired
	case hasOption("change login") && hasOption("continue, and don't ask again for"):
		// The dialog a resumed conversation stops on when the signed-in account
		// changed (muster #629). It must be read before the "don't ask again"
		// rule below, which otherwise claims it as a tool permission. Both
		// halves, each in ONE option: a screen carrying only "Change login" is
		// not enough to name this dialog.
		return fleet.PromptAccountChanged
	case hasOption("change login"), hasOption("continue, and don't ask again for"):
		// A reworded account-changed dialog may still offer one of the two
		// options, including the "don't ask again" wording that the rule below
		// would claim as a tool permission. Failing to empty would let the
		// tool-permission rule claim it again (muster #629).
		return ""
	case hasOption("don't ask again"), hasOption("allow this"):
		return fleet.PromptToolPermission
	}
	// Nothing here matches the permission-mode ACCEPTANCE screen, and that is a
	// finding rather than an omission.
	//
	// A rule for it existed and could never fire. It required "bypass" and
	// "permissions" to appear in one option, and the runtime's binary — read
	// directly, rather than sampled from a capture — contains no such option.
	// The complete set of boot-screen options it ships is:
	//
	//	Yes, I trust this folder        No, continue without these permissions
	//	Yes, I trust these settings     No, exit Claude Code
	//	Yes, I accept                   No, exit
	//	Yes, allow external imports     No, disable external imports
	//
	// (The last pair was added when the second boot question, about a directory's
	// instruction files importing a file from outside it, was measured on a
	// session that never got past it — muster #211. Unlike the rows above
	// it IS classified, because both of its options carry its identifying words.)
	//
	// (Read from one installed build; this repository's README pins the span
	// it is tested against, and that build sits outside it. A fact read from one
	// build is evidence about that build, not a guarantee across the span.)
	//
	// The words that identify that screen — "Bypass Permissions mode" — are in
	// its QUESTION. Its options are generic, and exactly one other screen's
	// negative opens with the identical words — "No, exit Claude Code" — so a
	// rule keyed on that phrase would not even isolate this screen alone.
	//
	// So it cannot be classified here without reading the question, and the
	// question is exactly what this function must not read: it is written by the
	// agent, and a ship decision was once labelled with this very kind because
	// the AGENT had typed "No auth bypass" into its own prompt. A rule that
	// matched a generic "accept" would be worse still — it would put a kind on
	// screens this driver has never seen, and a client filtering on kind before
	// auto-answering would then answer them.
	//
	// The consent path reaches that screen a different way, and the difference
	// is the whole point: the driver knows it started the session in that mode,
	// so it identifies the screen by what it DID rather than by what the screen
	// says. See consentableKinds and settleNewSession. Provenance is available
	// there and is not available here, which is why the answer differs by
	// caller rather than by wording.
	return ""
}

// promptNow is the clock AutoDenyAt is computed against. A seam so a test can
// freeze it.
var promptNow = time.Now

// autoDenyRow matches the unattended-session countdown a tool-permission dialog
// carries in recent runtime versions. The row has been worded two ways, and
// installs run mixed runtime versions, so both are read:
//
//	⚠ Claude Code will automatically deny this request in 1:13, to avoid blocking progress on an unattended session
//	⚠ Claude Code will automatically block this request in 1:08, to avoid holding up an unattended session
//
// Anchored on the structure, not on a verb: "automatically <one word> this
// request in <clock>". The verb was the first thing to change (muster#429), so
// it is the one part that is not matched literally; the rest of the row is not
// matched at all. A miss here only means the old behaviour (a nonce that moves
// every second), never a wrong answer, but a row with no clock is not a
// countdown and is left in the question.
var autoDenyRow = regexp.MustCompile(`(?i)automatically\s+[a-z]+\s+this request in\s+(?:(\d+):)?(\d+):(\d{2})`)

// autoDenyCountdown reports the seconds left on a countdown row, and whether
// the row is one.
func autoDenyCountdown(line string) (int, bool) {
	m := autoDenyRow.FindStringSubmatch(line)
	if m == nil {
		return 0, false
	}
	return countdownSeconds(m), true
}

// maxCountdownRows bounds how many rows a wrapped countdown sentence may span.
// The sentence is two or three rows on a narrow pane; a longer run is not one.
const maxCountdownRows = 8

// countdownHead matches the start of the unattended-session countdown sentence
// and captures its clock. It is anchored at the row start: the sentence opens
// with the warning glyph, "Claude" and the runtime's own phrasing, so a command
// that merely quotes the words does not open it (muster#1035).
var countdownHead = regexp.MustCompile(`(?i)^⚠\x{fe0f}?\s*Claude(?:\s+Code)?\s+will\s+automatically\s+[a-z]+\s+this\s+request\s+in\s+(?:(\d+):)?(\d+):(\d{2})`)

// countdownTail matches the end of the countdown sentence under the wordings
// seen so far. A reworded tail is handled by wrappedCountdown as a shorter
// drop, so the nonce still holds.
var countdownTail = regexp.MustCompile(`(?i)unattended session\.?$`)

// countdownSeconds is the clock in a countdown match, in seconds.
func countdownSeconds(m []string) int {
	atoi := func(s string) int {
		n, _ := strconv.Atoi(s)
		return n
	}
	return atoi(m[1])*3600 + atoi(m[2])*60 + atoi(m[3])
}

// wrappedCountdown reads the unattended-session countdown as a sentence, not a
// row (muster#1035). On a narrow pane the runtime wraps it over several rows,
// and dropping only the row that carries the clock left the rest of the
// sentence in the question, where it took a row the command needed.
//
// lines[i] must be the sentence's first row, after questionRow. rows is how
// many rows it spans, 0 when lines[i] does not open the sentence; secs is the
// clock. Rows are joined with one space, the way the reader joins a wrapped
// question, and the sentence must end at a row end: a looser rule would eat the
// ask or the command.
func wrappedCountdown(lines []string, i int) (rows, secs int) {
	if i < 0 || i >= len(lines) {
		return 0, 0
	}
	if first := questionRow(lines[i]); !strings.HasPrefix(first, "⚠") {
		return 0, 0
	}
	var joined []string
	clockAt := 0
	for j := i; j < len(lines) && len(joined) < maxCountdownRows; j++ {
		row := questionRow(lines[j])
		if j > i {
			// Another notice, a blank row, a rule or a divider ends the
			// sentence: none of them is part of it.
			if row == "" || isRule(row) || isDialogDivider(row) || strings.HasPrefix(row, "⚠") {
				break
			}
		}
		joined = append(joined, row)
		text := strings.Join(joined, " ")
		m := countdownHead.FindStringSubmatch(text)
		if m == nil {
			// The head is anchored at the start; a row break inside it keeps
			// the sentence open until the clock completes.
			continue
		}
		if clockAt == 0 {
			clockAt = len(joined)
		}
		if countdownTail.MatchString(text) {
			return len(joined), countdownSeconds(m)
		}
	}
	if clockAt == 0 {
		return 0, 0
	}
	// The tail was reworded: drop the rows through the clock so the nonce still
	// holds from tick to tick, leaving the rest as the screen drew it.
	if m := countdownHead.FindStringSubmatch(strings.Join(joined[:clockAt], " ")); m != nil {
		return clockAt, countdownSeconds(m)
	}
	return 0, 0
}

func promptNonce(p *fleet.SessionPrompt) string {
	h := sha256.New()
	h.Write([]byte(p.Question))
	for _, o := range p.Options {
		h.Write([]byte{0})
		h.Write([]byte(o))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// promptNonceWithHeader is promptNonce for a prompt under a dialog header (a
// tab bar or a chip), with the header and the current tab folded in.
//
// The header used to reach the nonce by accident: it sat inside Question, so
// answering one tab flipped its ☐ to ☒ and the next tab's nonce differed even
// when two tabs asked the same thing (muster#168's gotcha). Question no
// longer carries it (#204), so it goes in on purpose — and with the current
// tab, which the plain text cannot show: two tabs with the same question, the
// same options and neither answered read alike, and an answer meant for one
// must not land on the other.
func promptNonceWithHeader(p *fleet.SessionPrompt, header string, tab tabPosition) string {
	h := sha256.New()
	h.Write([]byte(p.Question))
	for _, o := range p.Options {
		h.Write([]byte{0})
		h.Write([]byte(o))
	}
	h.Write([]byte{0, 1})
	h.Write([]byte(strings.TrimSpace(header)))
	h.Write([]byte{0})
	h.Write([]byte(strconv.Itoa(tab.At)))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// selectionPrompt reports whether a blocking prompt is on screen and, if so,
// what it is asking — the highlighted option, so a supervisor reading the
// state knows what it would be agreeing to.
//
// Both footers are matched. Knowing only one was a real incident: a
// folder-trust prompt and a session-resume prompt both say "Enter to confirm",
// and both classified as unknown, which reads as "cannot determine" rather
// than "blocked on a human".
func selectionPrompt(s screen) (string, bool) {
	if p := parsePrompt(s); p != nil {
		return highlightedOption(p), true
	}
	return "", false
}

// highlightedOption names a prompt's highlighted row as "N. text", or "" when
// no row is marked (a footer-only match whose marker scrolled out of the
// capture).
func highlightedOption(p *fleet.SessionPrompt) string {
	if p.Selected > 0 && p.Selected <= len(p.Options) {
		return strconv.Itoa(p.Selected) + ". " + p.Options[p.Selected-1]
	}
	return ""
}

// awaitingSelection reports whether the TUI is showing a menu that blocks
// on a human keypress.

// spinner reports the most recent status line and whether it indicates a
// turn still in progress. Second return is false when no spinner line was
// found at all, which is a different fact from "found, and it was
// finished".
func spinner(s screen) (running bool, found bool) {
	// Never scan below the composer's own closing rule, when one is found.
	//
	// muster#229: a footer NOTICE the runtime paints under the composer
	// — "⚠ Transcript writes are failing (disk full — ENOSPC) · recent
	// messages may …" — has exactly the shape statusLine matches: a single
	// non-ASCII symbol, a space, a capitalised word, and (because the
	// runtime truncated the notice with an ellipsis) the running tense's own
	// marker. A backward scan that does not stop at the composer reads that
	// notice before it ever reaches the real, finished spinner line drawn
	// ABOVE the composer — and unlike a spinner, a footer notice does not
	// clear until the runtime next redraws the whole screen, so the false
	// "working" this produces can outlive the condition that caused it by
	// hours (measured: 1-2h after the disk that triggered it was freed).
	//
	// The turn-status line is transcript, and the TUI never draws it beneath
	// the composer — only chrome (the mode indicator, this notice, keyboard
	// hints) lives there. So bounding the scan at the composer's closing
	// rule is a structural fact about the layout, not a rule about this one
	// notice's wording: it holds for any footer content this driver has not
	// been told about yet, not only the ENOSPC case that found it.
	//
	// Only when a composer is actually FOUND: composerAbsent and
	// composerClipped mean this driver does not know where the composer
	// (and so the boundary) is, and the scan falls back to the whole screen
	// exactly as it always has for those.
	top := len(s.lines) - 1
	if _, last, scan := composerSpan(s); scan == composerFound {
		top = last
	}
	// Scan upward for the LAST line that is a status line in one of its two
	// shapes, rather than stopping at the first line that merely begins with
	// a symbol.
	//
	// The earlier version did stop at the first, which was safe only because
	// it matched exactly one glyph. Widening the glyph test (see
	// hasSpinnerGlyph) immediately broke it: the composer's own `❯` is below
	// the status line and begins with a symbol too, so every screen "found" a
	// spinner line in neither shape and gave up. Chrome is full of symbols —
	// `❯`, `⏵⏵`, `▸`, `⎿` — and a matcher loose enough to survive an
	// animation frame must not treat the first symbol it meets as decisive.
	for i := top; i >= 0; i-- {
		// A title cut short ends in the running tense's "…" (muster#773), so a
		// title opening with a symbol would read as a live status line.
		if isTitleRow(s, i) {
			continue
		}
		// Before statusLine, which reads one retry row as a finished turn and
		// can read the note under it as one too (muster#835).
		if reducedMotionStatus(s, i) || asteriskStatus(s, i) || underRetryStatus(s, i) {
			return true, true
		}
		if running, ok := statusLine(strings.TrimSpace(s.lines[i])); ok {
			return running, true
		}
	}
	return false, false
}

// interruptHint is what the mode indicator under the composer offers while a
// turn runs, and only then.
const interruptHint = "esc to interrupt"

// footerOffersInterrupt reports whether the mode indicator under the composer
// offers to interrupt the turn, `⏵⏵ auto mode on (shift+tab to cycle) · esc to
// interrupt` (muster#1011, measured on 2.1.358 on Linux).
//
// It is the second witness that a turn is running, and the only one while the
// reply streams: the runtime then draws no status line at all, for seconds at a
// time, so the screen read `unknown`, or `idle` under an earlier finished line.
// The hint was gone once the turn ended, with a background shell or a background
// agent still running too.
//
// Only the indicator row is read. It is the row that opens with a mode's glyph
// and name: a user's own statusline and the list of background agents are drawn
// under the composer too, and hold words that are not the runtime's.
func footerOffersInterrupt(s screen) bool {
	_, closing, found := composerSpan(s)
	if found != composerFound {
		return false
	}
	for _, line := range s.lines[closing+1:] {
		segments := strings.Split(strings.ToLower(strings.TrimSpace(line)), " · ")
		if !opensPermissionMode(segments[0]) {
			continue
		}
		for _, segment := range segments[1:] {
			if segment == interruptHint {
				return true
			}
		}
	}
	return false
}

// statusLine reports whether a line is the TUI's turn-status line, and whether
// that status is running.
//
// Three conditions, all structural, none of them a particular character:
//
//   - it begins with a single non-ASCII symbol followed by a space — the
//     status line's shape, and the part that varies (five animation frames
//     were live at once on one machine);
//   - the next word is capitalised, which is what the TUI's verb always is and
//     what tool-output lines below the transcript generally are not;
//   - it carries one of the two tense markers, `…` for running and " for " for
//     finished.
//
// The verb itself is deliberately not matched. It is drawn at random from a
// large set, and enumerating it would be the same mistake as enumerating
// footers (F37) or glyphs (F42).
func statusLine(line string) (running bool, ok bool) {
	if !hasSpinnerGlyph(line) {
		return false, false
	}
	_, size := utf8.DecodeRuneInString(line)
	rest := strings.TrimLeft(line[size:], " ")
	first, _ := utf8.DecodeRuneInString(rest)
	if !unicode.IsUpper(first) {
		return false, false
	}
	switch {
	case strings.Contains(rest, runningSuffixMarker):
		return true, true
	case strings.Contains(rest, finishedInfix):
		return false, true
	}
	return false, false
}

// reducedMotionStatus reports whether row i is the running status line as the
// runtime draws it with reduced motion on: a filled circle in the first column,
// `● Nucleating…`, in place of an animation frame (muster#832, measured on
// 2.1.358 on Linux). The finished line keeps its own glyph and is statusLine's.
//
// statusLine cannot take this row by admitting one more glyph: ● is also the
// response bullet on Linux (muster#827), so a tool call and an answer open the
// same way, and an answer can be worded exactly like a status,
// `● Done, now checking…`. What tells them apart is paint. The status line's
// words are drawn in the glyph's own colour; a row the agent wrote has its
// bullet in one colour and its words in another.
//
// With no colour on the bullet (colour switched off, or a redacted capture) only
// the words are left, and then only the shapes the runtime's own words take are
// read: one word and its ellipsis, or a phrase with the elapsed time after it.
func reducedMotionStatus(s screen, i int) bool {
	rest, ok := strings.CutPrefix(s.lines[i], linuxResponseBullet+" ")
	if !ok {
		return false
	}
	if first, _ := utf8.DecodeRuneInString(rest); !unicode.IsUpper(first) {
		return false
	}
	phrase, meter, ok := strings.Cut(rest, runningSuffixMarker)
	if !ok || (meter != "" && !strings.HasPrefix(meter, " (")) {
		return false
	}
	if glyph, words := bulletPaint(s, i); glyph != "" {
		return words == glyph
	}
	if meter == "" {
		return !strings.Contains(phrase, " ")
	}
	return elapsedMeter.MatchString(meter)
}

// asteriskStatus reports whether row i is the running status line caught on the
// spinner's ASCII frame, `* Contemplating… (13s · ↓ 5 tokens)` (muster#839,
// measured on 2.1.358 on Linux: about one capture in eight of a running turn).
//
// statusLine cannot take this row by admitting one more glyph: ASCII
// punctuation is how transcript and prose rows open (see hasSpinnerGlyph). Two
// things tell this one apart. The spinner sits in the first column, where
// nothing the agent wrote is drawn, and its verb is painted. Usually a letter of
// it has the glyph's own colour: a shimmer runs along the verb and repaints a
// few letters at a time, so one letter is enough.
//
// While a tool runs the whole verb flashes another colour than its glyph
// (muster#1011, measured on 2.1.358 on Linux), so no letter shares it. Then
// every letter has to be painted some colour and the time the runtime counts
// has to be in the brackets after the ellipsis.
//
// With no colour on the glyph (colour switched off, or a redacted capture) the
// counted time alone decides. A verb alone is not enough, so the turn's first
// seconds are missed on this frame in that case, and in a flash.
func asteriskStatus(s screen, i int) bool {
	rest, ok := strings.CutPrefix(s.lines[i], asteriskFrame+" ")
	if !ok {
		return false
	}
	if first, _ := utf8.DecodeRuneInString(rest); !unicode.IsUpper(first) {
		return false
	}
	phrase, meter, ok := strings.Cut(rest, runningSuffixMarker)
	if !ok || (meter != "" && !strings.HasPrefix(meter, " (")) {
		return false
	}
	words := 0
	for _, r := range phrase + runningSuffixMarker {
		if !unicode.IsSpace(r) {
			words++
		}
	}
	seen, shared, painted := 0, false, true
	var glyph string
	paintRows(s.raw, i, func(row int, r rune, p paint) {
		if row != i || unicode.IsSpace(r) {
			return
		}
		switch {
		case seen == 0:
			glyph = p.fg
		case seen <= words:
			shared = shared || p.fg == glyph
			painted = painted && p.fg != ""
		}
		seen++
	})
	if glyph != "" && shared {
		return true
	}
	return (glyph == "" || painted) && countedMeter.MatchString(meter)
}

// countedMeter is elapsedMeter with room for what the runtime can put before the
// time: a note such as `running PostToolUse hook · ` or the running task's own
// description (muster#1011).
var countedMeter = regexp.MustCompile(`^ \((?:.*? · )??(?:\d+[dhms] ?)+(?:\)| ·)`)

// asteriskFrame is the one frame of the running spinner that is ASCII.
const asteriskFrame = "*"

// elapsedMeter is what follows a status line's ellipsis once the runtime counts
// the turn's time: ` (5s)`, ` (1m 2s · ↓ 3.1k tokens)`.
var elapsedMeter = regexp.MustCompile(`^ \((?:\d+[dhms] ?)+(?:\)| ·)`)

// bulletPaint is the foreground of row i's first visible rune and of the next
// one, "" for the terminal's default.
func bulletPaint(s screen, i int) (glyph, words string) {
	seen := 0
	paintRows(s.raw, i, func(row int, r rune, p paint) {
		if row != i || unicode.IsSpace(r) {
			return
		}
		switch seen {
		case 0:
			glyph = p.fg
		case 1:
			words = p.fg
		}
		seen++
	})
	return glyph, words
}

// retryStatus reports whether row i opens the status row the runtime draws in
// place of its spinner line while a turn waits on the API (muster#835, measured
// on 2.1.358 on Linux, the same with reduced motion off and on):
//
//	✻ 529 Overloaded · retrying in 3s · attempt 4/10
//	✻ Waiting for API response · will retry in 4m 11s · check your network
//
// The turn is still running: the runtime retries by itself. statusLine reads
// neither. The first opens with a digit, and the second carries " for ", which
// made it a finished turn. The words before the countdown say what failed and
// vary with it, so only the countdown is read.
//
// Those words can be long enough to wrap on an 80-column pane, the size a
// session is created at, so the row is read together with the rows it wrapped
// onto.
func retryStatus(s screen, i int) bool {
	head := s.lines[i]
	if !opensRetryStatus(head) {
		return false
	}
	for j := i + 1; j < len(s.lines) && j <= i+retryStatusRows && continuesRow(s.lines[j]); j++ {
		if strings.HasPrefix(strings.TrimSpace(s.lines[j]), toolResultMarker) {
			break // the runtime's note under the row, not the row's own words
		}
		head += " " + strings.TrimSpace(s.lines[j])
	}
	return retryCountdown.MatchString(head)
}

// underRetryStatus reports whether row i belongs to a retry status row: it is
// that row, or one of the indented rows under it, which are its wrapped words and
// the runtime's `⎿` note. An upward scan meets those first, and the note opens
// with a symbol and a capital, so statusLine could read it as a turn status.
func underRetryStatus(s screen, i int) bool {
	for n := 0; n < retryStatusRows && i > 0 && continuesRow(s.lines[i]); n++ {
		i--
	}
	return retryStatus(s, i)
}

// retryStatusRows bounds how many rows under a retry status row are read as
// part of it.
const retryStatusRows = 8

// retryCountdown is what the runtime appends to a status row while it waits to
// try the request again.
var retryCountdown = regexp.MustCompile(
	` · (?:retrying in (?:\d+[dhms] ?)+ · attempt \d+/\d+|will retry in (?:\d+[dhms] ?)+ · )`)

// opensRetryStatus reports whether a row can be the first row of a retry status:
// a status glyph in the first column. The composer's marker and the response
// bullet are symbols too, and what follows them is somebody's words.
func opensRetryStatus(row string) bool {
	if !hasSpinnerGlyph(row) || strings.HasPrefix(row, composerRuneMarker) {
		return false
	}
	_, _, bullet := cutResponseBullet(row)
	return !bullet
}

// continuesRow reports whether a row is indented under the one above it.
func continuesRow(row string) bool {
	return indentOf(row) >= 2 && strings.TrimSpace(row) != ""
}

// hasSpinnerGlyph reports whether a line begins with the status line's leading
// symbol.
//
// # Why this is a shape and not a character
//
// It was one character — `✻` — and that was wrong in a way nothing reported.
// The glyph is an ANIMATION FRAME: a live fleet was using five of them
// (`✻ ✽ ✢ ✶ ✳`) at the same instant, so a session's status line was
// legible or invisible depending on which frame the capture happened to catch.
//
// The consequence was not a cosmetic miss. A session 21 minutes into a turn,
// with a perfectly good running spinner on screen, fell through to "no spinner
// line" and was reported `unknown` — 16% of one machine's sessions, entirely
// at random, refreshing every few hundred milliseconds.
//
// F37 said it about footers and it is true here: **match what the line is FOR,
// not how it is decorated.** What the line is for is announcing a turn, and
// the parts that carry that meaning are the ellipsis and the "for <duration>"
// — both already matched below. The leading glyph only has to be recognised as
// "a symbol, not text", which is a property of the character class rather than
// of any particular character.
func hasSpinnerGlyph(line string) bool {
	if line == "" {
		return false
	}
	r, size := utf8.DecodeRuneInString(line)
	if r == utf8.RuneError {
		return false
	}
	// Must be a symbol or punctuation glyph, not a letter or digit: this is
	// the part that keeps ordinary transcript prose from matching.
	if !unicode.IsSymbol(r) && !unicode.IsPunct(r) {
		return false
	}
	// ASCII punctuation is excluded deliberately. Transcript lines routinely
	// begin with `-`, `*`, `>`, `#` and `|`, and admitting those would make
	// every bulleted list a candidate status line.
	if r < utf8.RuneSelf {
		return false
	}
	// Box drawing and block elements are chrome, never a status glyph.
	//
	// Found on a live session: the runtime's welcome screen draws a panel
	// whose rows begin with `│`, and its "what's new" list is full of
	// truncated lines ending in `…`. That is a non-ASCII symbol, a space, a
	// capitalised word and an ellipsis — every condition below — so the splash
	// screen classified as a RUNNING SPINNER, and a freshly started session
	// reported `working` forever while it sat idle at its own welcome panel.
	//
	// This is the cost of loosening the glyph test (F42) arriving in a second
	// place. The first was the composer's own `❯`, caught by tests; this one
	// needed a live session, because no fixture contained a splash screen.
	if (r >= 0x2500 && r <= 0x259F) || (r >= 0x25A0 && r <= 0x25FF) {
		return false
	}
	// A single glyph followed by a space, which is the status line's shape.
	// Box-drawing rules and other chrome fail this because they run.
	rest := line[size:]
	return strings.HasPrefix(rest, " ")
}

// classifyPane is what callers use. It separates "the driver failed to read
// this pane" from "the driver read this pane and it was empty" — two facts
// that a single classify(text, alive) signature collapses into one
// indistinguishable `unknown`.
//
// That collapse is not hypothetical. A marker-corruption bug in the batched
// enumeration once caused every capture to be misfiled, so every session
// received an empty string, and every session classified as `unknown` with
// the evidence "pane captured empty". The driver reported a plausible fleet
// view, returned no error, and passed every unit test — because a driver
// that cannot read any screen at all is, at this signature, shaped exactly
// like a fleet of sessions that happen to be unreadable.
//
// This is §5.7 ("absence and failure are different answers") applied one
// level below where the spec states it. The spec makes the distinction for
// plural responses across machines; the same confusion is available inside
// a single driver, between a pane it failed to read and a pane with nothing
// in it, and it is just as capable of producing a confident wrong answer.
func classifyPaneAged(raw string, captured, alive, young bool) fleet.SessionState {
	st, _ := classifyPaneRemembering(raw, captured, alive, young, paneMemory{}, time.Time{})
	return st
}

// classifyPaneRemembering classifies a pane using what the driver saw of it
// last time, and returns the digest to remember for next time.
//
// A first sighting (prior.known == false) behaves exactly as before — which is
// the honest floor, since one capture genuinely cannot settle the ambiguity
// resolveAmbiguity settles.
func classifyPaneRemembering(raw string, captured, alive, young bool, prior paneMemory, now time.Time) (fleet.SessionState, string) {
	return classifyCaptureRemembering(paneCapture{text: raw}, captured, alive, young, prior, now)
}

// classifyCaptureRemembering is classifyPaneRemembering for a capture that
// carries its pane height, so the composer is read from the visible pane only
// (muster#169). The digest stays a digest of the whole capture: it
// fingerprints what was read, and the pane boundary changes nothing about that.
func classifyCaptureRemembering(c paneCapture, captured, alive, young bool, prior paneMemory, now time.Time) (fleet.SessionState, string) {
	raw := c.text
	if !captured {
		// No digest is returned for a failed capture: remembering the
		// fingerprint of a screen we did not read would make the next
		// comparison agree with nothing, or worse, agree with an earlier
		// failure and call two failures a stable screen.
		return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityCaptureFailed,
			"driver failed to capture this pane's screen; this is a driver "+
				"malfunction, not an observation about the session"), ""
	}
	st, amb := classifyAgedDetailVisible(raw, c.height, alive, young)
	digest := screenDigest(raw)
	return resolveAmbiguity(st, amb, prior, digest, now), digest
}

func classifyPane(raw string, captured, alive bool) fleet.SessionState {
	if !captured {
		return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityCaptureFailed,
			"driver failed to capture this pane's screen; this is a driver "+
				"malfunction, not an observation about the session")
	}
	return classify(raw, alive)
}

// classify infers a session's state from its pane text and process
// liveness.
//
// alive is the only input here that is not a guess; it comes from the
// process table. Everything else is screen-reading, and the returned
// SessionState says so.
func classify(raw string, alive bool) fleet.SessionState {
	return classifyAged(raw, alive, false)
}

// ambiguity names a classification that a single screen cannot settle but a
// second look at the same screen can.
//
// # Why this is a return value rather than a comment
//
// Two branches below refuse to commit because "no spinner" has two readings: a
// session sitting at a fresh prompt, and a turn that began so recently it has
// not painted one yet. From one capture those are identical, and guessing
// either way is how a stalled session reads as busy or a busy one gets
// interrupted.
//
// From two captures they are not identical at all. A turn that had just begun
// paints within a second; a screen that is byte-for-byte unchanged seconds
// later was not mid-anything. That evidence exists in the driver's memory
// already — §8's `since` is stamped from it — so the resolution is passive,
// costs no extra capture, and never touches the session (the same reasoning
// as F34).
//
// The alternative was string-matching the evidence text at the call site,
// which makes a prose field load-bearing. Naming the ambiguity keeps the
// question in the type.
//
// # This driver's fold, named (#54)
//
// Every case below is this classifier folding together the same two named
// facts, and it is worth saying so once rather than leaving it to be
// noticed. `classifyPaneRemembering`'s five positional inputs are, in fold
// terms, two SOURCES:
//
//   - the screen — this read's own capture, timestamped `now`. Everything
//     `classifyAgedDetail` computes (spinner, composer, prompt, usage limit,
//     turn outcome) comes from here, and it comes from here ALONE: this
//     driver never observes anything else (classify.go's package comment).
//   - the screen's own history — `prior` (`paneMemory`: a digest and the
//     time it was taken), this same pane's previous read. Not a second
//     signal in the sense #52 means it (a second driver, a runtime's own
//     record) — it is TIME applied to the one signal this driver has. That
//     is why every resolution below can only narrow toward less activity,
//     never invent a new fact the screen itself never carried.
//
// `ambNoSpinnerEmpty` and `ambNoSpinnerPending` are the screen reporting
// itself unable to decide, resolved by asking the history source whether
// the screen has held still long enough that "a turn just began" stops being
// plausible. `ambUnrecognisedPrompt`, added for #58, is the same two sources
// used for a different question: not "can the screen decide", but "has the
// screen's own candidate answer earned the confidence it was built with" —
// see resolveUnrecognisedPrompt.
//
// # The screen is upgrade-only — stated once, made explicit
//
// #54's rule, and every branch of resolveAmbiguity obeys it: a resolution
// may only ever move a classification toward a MORE SPECIFIC state working
// FROM less activity, never invent activity from silence — `ambNoSpinnerPending`
// promotes toward `waiting_input`, never toward `working`; a screen that
// CHANGED between observations is left unresolved rather than called
// `working`, because content moves for reasons other than a turn (§5.6,
// "degrade, never emulate"). `ambUnrecognisedPrompt` does not violate this:
// upgrade-only says nothing about withholding a promotion the screen
// reports it cannot itself corroborate, which is a second and independent
// rule (#58's companion clause) — see resolveUnrecognisedPrompt's own
// comment for why "upgrade-only" alone would not have prevented that
// incident.
type ambiguity int

const (
	ambNone ambiguity = iota
	// ambNoSpinnerEmpty: no spinner, composer painted and empty.
	ambNoSpinnerEmpty
	// ambNoSpinnerPending: no spinner, composer holds unsent text.
	ambNoSpinnerPending
	// ambUnrecognisedPrompt: a structural prompt match with no footer to
	// corroborate it, and a kind classifyPromptKind does not recognise —
	// exactly the shape that produced #58. See resolveUnrecognisedPrompt.
	ambUnrecognisedPrompt
)

// spinnerPaintGrace is how long a turn is allowed to have started without
// having painted a spinner. Generous by an order of magnitude: the cost of
// waiting is a slightly later answer, while the cost of being wrong is
// reporting a working session as idle.
const spinnerPaintGrace = 2 * time.Second

// screenDigest fingerprints a captured screen so two observations can be
// compared without keeping the text.
//
// Keeping the text would be the obvious implementation and is the wrong one:
// pane content is somebody's actual work, and a driver that retains it has
// turned a state cache into a transcript store.
func screenDigest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

// resolveAmbiguity settles a classification using what the same pane looked
// like last time, or leaves it unknown when there is nothing to settle it
// with.
//
// It only ever resolves toward *less* activity, and only on evidence of
// stability. A screen that CHANGED between observations is deliberately left
// unknown rather than called working: content moves for reasons other than a
// turn (a redraw, a resize, a notification), and §5.6 says degrade rather than
// emulate. One direction here has evidence behind it; the other would be a
// guess wearing a status.
func resolveAmbiguity(st fleet.SessionState, amb ambiguity, prior paneMemory, digest string, now time.Time) fleet.SessionState {
	// ambUnrecognisedPrompt inverts the shape every other case here uses: st
	// already IS the confident candidate — see classifyAgedDetail — and what
	// this decides is whether it has EARNED that confidence yet, not what it
	// should become. Handled first and separately because the early return
	// just below assumes the opposite default (an unresolved st, returned
	// as-is when there is nothing to promote it with), which is exactly
	// backwards for a candidate that must be held DOWN, not left AS IS,
	// absent corroboration.
	if amb == ambUnrecognisedPrompt {
		return resolveUnrecognisedPrompt(st, prior, digest, now)
	}
	if amb == ambNone || !prior.known || prior.digest != digest {
		return st
	}
	stable := now.Sub(prior.at)
	if stable < spinnerPaintGrace {
		return st
	}
	age := stable.Round(time.Second).String()
	// Both branches below MUTATE the candidate st and return it, rather than
	// building a fresh SessionState the way this code used to (muster
	// #76). InferredState only ever set Status, Confidence, Evidence and
	// Since — every other field the candidate carried (ControlChannel, most
	// concretely: measured landing a real corpus case, a session's genuinely
	// active channel read as absent a few seconds later, once this exact
	// promotion ran) was silently dropped, because nothing here re-attached
	// it and nobody had reason to notice: the promotion is upgrade-only, so
	// the session it fires on always looks healthy either way.
	//
	// Mutating st is the fix that cannot repeat the mistake: it carries
	// forward whatever the candidate had, known fields and any future one
	// alike, the same way resolveUnrecognisedPrompt's own corroborated
	// branch already returns st unchanged rather than rebuilding it. The
	// two fields set below are exactly the ones this promotion is actually
	// deciding; everything else on st is left as classifyAgedDetail built
	// it.
	//
	// Checked deliberately rather than assumed: Prompt is untouched here
	// because selectionPrompt's branch (above) returns before this switch is
	// ever reached, so it is always nil on a candidate carrying either of
	// these two ambiguities. ScreenDigest, Quota, LastTurn and
	// CredentialGeneration are stamped by callers in tmux.go AFTER this
	// function returns, so they were never at risk from this rebuild either
	// way — only ControlChannel (set inside classifyAgedDetail, before this
	// runs) was actually being lost.
	switch amb {
	case ambNoSpinnerEmpty:
		st.Status = fleet.StatusIdle
		st.Ambiguity = "" // the reading is no longer unknown (#582)
		st.Confidence = fleet.ConfidenceInferred
		st.Evidence = "no spinner, and the screen is unchanged after " + age +
			" — a turn that had just begun would have painted one by now"
		return st
	case ambNoSpinnerPending:
		// Unsent text on a screen that has stopped moving is the same
		// situation as the finished-turn case above: blocked on a human
		// pressing enter. §8's `since` then carries the age, which is the
		// discriminator between an operator mid-thought and a pane nobody
		// is coming back to.
		st.Status = fleet.StatusWaitingInput
		st.Ambiguity = "" // the reading is no longer unknown (#582)
		st.Confidence = fleet.ConfidenceInferred
		st.Evidence = "composer holds unsent input; screen unchanged after " + age
		st.WaitingOn = fleet.WaitingUnsentInput
		// ComposerDigest is NOT reassigned here (the prior version copied it
		// from itself under a different name): the candidate already
		// carries the value classifyAgedDetail computed from the composer
		// text — NOT the screen digest this function was handed, which
		// fingerprints something else and is not what discard compares
		// against.
		return st
	}
	return st
}

// resolveUnrecognisedPrompt implements #58's companion clause to #54's rule:
// a promotion made on evidence the source itself reports as unrecognised is
// not a promotion, it is unknown — until something corroborates it.
//
// # Why "the screen is upgrade-only" did not already prevent the incident
//
// The promotion #58 measured was working (or idle) -> waiting_input, which
// is precisely the direction resolveAmbiguity's upgrade-only rule permits.
// What was missing was not a direction check but a SECOND, independent
// question: did the source that produced this candidate recognise what it
// saw. `classifyPromptKind` returning empty is that source's own admission
// that it did not — see its package-level doc: "fails to empty, never to a
// guess" — and classifyAgedDetail was discarding that admission before the
// verdict formed, exactly as #58 named it.
//
// # The corroboration is the fold's EXISTING second source, reused
//
// st already carries the full candidate — Prompt, WaitingOn, evidence — built
// as if trusted. This does not rebuild it: it is either released unchanged
// (corroborated) or replaced with an honest `unknown` (not yet). The
// corroboration reuses screen-history, the same source ambNoSpinnerEmpty and
// ambNoSpinnerPending already fold in: the same screen, held past
// spinnerPaintGrace. A false read built from ordinary transcript text moving
// past does not sit still that long — the text was never the same "menu"
// twice, because it was never a menu. A real dialog this classifier has not
// been taught a kind for yet does sit still, because it is genuinely
// blocking on a human. That asymmetry is what makes the wait a real test and
// not merely a delay.
//
// First sighting (prior.known == false) takes the same honest floor every
// other ambiguity here takes: one capture cannot corroborate itself.
func resolveUnrecognisedPrompt(st fleet.SessionState, prior paneMemory, digest string, now time.Time) fleet.SessionState {
	if prior.known && prior.digest == digest && now.Sub(prior.at) >= spinnerPaintGrace {
		return st
	}
	return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityUnrecognisedPrompt,
		"screen shows what looks like a selection prompt, but its kind was not "+
			"recognised and no runtime footer corroborates it; treated as "+
			"unrecognised evidence (#58) rather than a confident prompt until it "+
			"is seen unchanged")
}

// paneMemory is the screen-history fold source (#54): what the driver
// remembers about one pane from its previous observation — a digest and
// when it was taken, never the text itself (see screenDigest). Empty
// (known == false) is the first sighting, and every resolution above treats
// that the same way: nothing to corroborate against yet.
type paneMemory struct {
	known  bool
	digest string
	at     time.Time
}

// classifyAged adds whether the session is young enough to plausibly still be
// starting — see the default branch for why that distinction matters.
func classifyAged(raw string, alive, young bool) fleet.SessionState {
	st, _ := classifyAgedDetail(raw, alive, young)
	return st
}

func classifyAgedDetail(raw string, alive, young bool) (st fleet.SessionState, amb ambiguity) {
	return classifyAgedDetailVisible(raw, 0, alive, young)
}

// classifyAgedDetailVisible is classifyAgedDetail with the capture's pane
// height, 0 when unknown (muster#169; see screen.visibleTop).
func classifyAgedDetailVisible(raw string, paneHeight int, alive, young bool) (st fleet.SessionState, amb ambiguity) {
	if !alive {
		// §8: dead is terminal. This is the one status this driver can
		// state without reading a screen, and still it is inferred: the
		// process being gone is observed, but "this session is dead"
		// infers that the process was the session.
		return fleet.InferredState(fleet.StatusDead, "pane process not present in process table", nil), ambNone
	}

	s := newScreenVisible(raw, paneHeight)

	// Stamped on every path below rather than at each return.
	//
	// The control channel is orthogonal to what the session is DOING: it is
	// true of a working session, an idle one, one blocked on a prompt and one
	// blocked by a usage limit alike, and every one of those leaves this
	// function by a different return. Threading it through each of them is how
	// a branch added later quietly stops reporting it — and a field that
	// silently stops being reported reads exactly like a healthy channel, which
	// is the failure it exists to end.
	//
	// The dead branch above returns before this is armed, deliberately: a pane
	// whose process is gone has no runtime left to be describing itself.
	//
	// The permission mode (#194) is stamped in the same place for the same
	// reason: it is a fact about the runtime's indicator row, true of a working
	// session, an idle one and one blocked on a prompt alike, and a branch added
	// later that returned around it would make the field read as "not observed"
	// exactly when a client cycling toward a mode most needs an answer.
	// Warnings (muster#230) is stamped in this same deferred block for
	// the identical reason ControlChannel and PermissionMode are: a footer
	// notice is true of a working session, an idle one, and one blocked on a
	// prompt alike, and a branch added later that returned around this would
	// make the field read as "nothing to report" exactly when a caller most
	// needs the answer.
	defer func() {
		st.ControlChannel = controlChannelOf(s)
		st.PermissionMode = permissionModeOf(s)
		st.Warnings = warningsOf(s)
	}()

	if len(s.lines) == 0 {
		return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityEmptyCapture, "pane captured empty"), ambNone
	}

	// readPrompt, not selectionPrompt + parsePrompt: the prompt the state
	// publishes and the prompt respond reads are one reading (muster#467).
	if prompt, _ := readPrompt(s); prompt != nil {
		evidence := "blocked on a prompt awaiting a keypress"
		if option := highlightedOption(prompt); option != "" {
			// Name what it is asking. A supervisor deciding whether to
			// accept the default needs to know what the default IS.
			evidence += "; highlighted option: " + option
		}
		st := fleet.InferredState(fleet.StatusWaitingInput, evidence, nil)
		st.WaitingOn = fleet.WaitingPrompt
		st.Prompt = prompt
		if st.Prompt != nil && st.Prompt.Kind == fleet.PromptFeedbackReview {
			// muster#215: the card is not a menu awaiting a keypress in the
			// sense every other prompt is, and saying so would be the wrong
			// thing to hand a person. Name what it is and why it is reported.
			st.Evidence = "the runtime is showing its feedback-draft card over the composer, which " +
				"pushes the composer's closing rule off the bottom of this pane: nothing can be " +
				"delivered until a person answers the card (review, send or dismiss) or the pane " +
				"is made taller"
		}

		// Companion clause, #58: a structural-only match (no footer) whose
		// kind classifyPromptKind also would not name is exactly the shape
		// that wedged a healthy session — the classifier's own admission
		// that it could not classify what it saw, reported as a confident
		// answer anyway. That admission must survive into the verdict
		// rather than being discarded here, so this is not reported at full
		// confidence on a single read; see resolveUnrecognisedPrompt.
		//
		// A footer-corroborated match, or one classifyPromptKind DID name,
		// is unaffected — the footer, or the recognised kind, is already
		// independent corroboration and this driver has trusted either one
		// immediately since before #58.
		if st.Prompt != nil && st.Prompt.Kind == "" && !promptFooterPresent(s) &&
			!reviewScreenPrompt(st.Prompt) {
			return st, ambUnrecognisedPrompt
		}
		return st, ambNone
	}

	// The composer is read BEFORE the usage-limit notice, because the two can
	// sit on the same screen and the composer's text is the more specific fact.
	//
	// The runtime prints the notice, then the composer below it, and a human
	// types into the composer after the refusal without sending — a send is
	// refused, so nothing clears the text. The composer's text is an
	// observation of the present (a human is one keystroke from sending); the
	// notice is a remembered fact about the CREDENTIAL, which settleCredential
	// already refuses to let overwrite "unsent text ... observed just now".
	// Reading the notice first reported quota_blocked with WaitingOn and
	// ComposerDigest unset, and once the credential was seen serving again
	// settleCredential rewrote that to idle: a session that read "waiting for
	// you" while a human's text sat in its composer (#625).
	pending, composerScanResult := composerText(s)
	hasComposer := composerScanResult == composerFound
	// clipped (muster#134): a composer is structurally there, this driver just
	// could not read it in full. Handled as its own branch below, ahead of
	// every case that would otherwise assert "composer empty" from hasComposer
	// being false — clipped must never be read as empty, and must never be read
	// as absent (see composerText's contract).
	clipped := composerScanResult == composerClipped

	// Checked before anything that could resolve to idle. A session blocked by
	// a usage limit paints exactly like a healthy one waiting for work — empty
	// composer, no spinner — and `idle` is the single status that means "send
	// it work", so this is the one misreading that actively causes harm.
	if hint, blocked := usageLimit(s); blocked {
		// A notice AND unsent text on one screen: the text wins the STATUS,
		// because it is what a caller must act on, and the block rides along on
		// Quota so the credential fact is not lost. This is the same precedence
		// the switch below applies to a finished turn holding text.
		if hasComposer && pending != "" {
			held := fleet.InferredState(fleet.StatusWaitingInput,
				"composer holds unsent input, and a usage-limit notice is on screen", nil)
			held.WaitingOn = fleet.WaitingUnsentInput
			held.ComposerDigest = composerTextDigest(pending)
			held.Quota = &fleet.QuotaBlock{ResetHint: hint}
			return held, ambNone
		}
		evidence := "blocked by a usage limit"
		if hint != "" {
			evidence += "; resets " + hint
		}
		// waiting_input, deliberately: the session is blocked and only a human
		// unblocks it (wait it out, or switch accounts). Prompt stays nil —
		// there is nothing to answer, and §2.7 is optional for exactly this
		// reason.
		// quota_blocked, which §2.3 has defined since the first commit as
		// "alive but refused by its provider" and §8 gives transitions for.
		// It was reported as waiting_input for several hours because nobody
		// checked the enum — see F52. waiting_input was always slightly false
		// here: the session is not blocked on a HUMAN, it is blocked on a
		// clock or an account, and no answer from a caller unblocks it.
		st := fleet.InferredState(fleet.StatusQuotaBlocked, evidence, nil)
		st.Quota = &fleet.QuotaBlock{ResetHint: hint}
		return st, ambNone
	}

	// muster#215: the feedback-draft card over a composer this driver cannot
	// read as a whole, and not the answerable key row: text on its ❯ row that a
	// key would be appended to, or (muster#217) one of the card's other
	// states — the send confirmation, the in-flight line, the send error — whose
	// wrapped text takes rows the key row does not, so that even the ❯ row is
	// off the bottom. None is a prompt (a person answers them at the terminal),
	// and none is idle: the finished-spinner branch below would say "composer
	// empty" for a composer this driver did not find, which is the false idle the
	// card produced.
	if c, ok := liveFeedbackCard(s); ok && !c.composerFound && !c.answerable() {
		return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityFeedbackCard, c.evidence()), ambNone
	}

	// muster#217: the runtime's feedback panel replaces the composer. The
	// spinner line above it still reads as a finished turn, and the branch below
	// would call the screen idle with an empty composer that is not there.
	if _, ok := liveFeedbackPanel(s); ok {
		return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityFeedbackCard, feedbackPanelEvidence), ambNone
	}

	running, foundSpinner := spinner(s)

	// pending, hasComposer and clipped were read above, before the usage-limit
	// check, so that a notice and unsent text on one screen can be told apart.
	// A running turn with queued input is still working — the queued text is a
	// send hazard (§2.4), not a state — which is why the spinner branch below
	// still takes precedence over the unsent-text branch.

	switch {
	case foundSpinner && running:
		return fleet.InferredState(fleet.StatusWorking, "spinner line in running form", nil), ambNone

	case footerOffersInterrupt(s):
		// muster#1011: before every branch below, each of which reads a
		// screen with no running status line as a turn that is not running.
		return fleet.InferredState(fleet.StatusWorking,
			"the mode indicator offers to interrupt the turn", nil), ambNone

	case foundSpinner && !running && hasComposer && pending != "":
		// Turn finished, and a human has typed something they have not
		// sent. The session is not working and not merely idle: it is
		// holding input. waiting_input is the honest §2.3 member — the
		// session is blocked on a human (to press enter).
		held := fleet.InferredState(fleet.StatusWaitingInput,
			"turn finished; composer holds unsent input", nil)
		held.WaitingOn = fleet.WaitingUnsentInput
		held.ComposerDigest = composerTextDigest(pending)
		return held, ambNone

	case foundSpinner && !running && clipped:
		// muster#134: the turn finished, but this driver's own capture
		// ended above the composer's opening fence — it genuinely cannot
		// tell whether a human left unsent text sitting there. The
		// composer-empty branch just below must not fire for this screen:
		// asserting "empty" here is the exact false negative that lets
		// Discard report an untouched composer already clear.
		return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityComposerClipped,
			"turn finished; composer "+composerClippedCause(s)+", cannot confirm it is empty"), ambNone

	case foundSpinner && !running && !hasComposer:
		// muster#216: the turn finished and no composer was found. The
		// branch below says "composer empty", which is a claim about a composer
		// and this screen has none this driver read — it used to fall through to
		// it, so a screen the send gate refuses ("no composer has been painted")
		// read `idle`, the one status that means "send it work". Nothing on
		// screen says the session will take input, so nothing says idle.
		return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityNoComposer,
			"turn finished; no composer found in the pane, cannot confirm the session will "+
				"take input (a full-screen interface has none of its own to paint)"), ambNone

	case foundSpinner && !running:
		// Idle is the honest status: the session is up and will take input.
		// But a turn that DIED here looks identical to one that finished, and
		// collapsing those two is how abandoned work goes unnoticed — so the
		// state carries a footnote when the screen says the last turn failed.
		return noteLastTurn(fleet.InferredState(fleet.StatusIdle,
			"spinner line in finished form; composer empty", nil), s), ambNone

	case !foundSpinner && clipped:
		// Same reasoning as the spinner-finished clipped case above, for the
		// no-spinner branches below: none of them may assert composer-empty
		// or composer-absent for a screen this driver could not fully read.
		return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityComposerClipped,
			"no spinner line; composer "+composerClippedCause(s)+", cannot confirm it is empty"), ambNone

	case !foundSpinner && hasComposer && pending == "" && young:
		// A young session with a painted composer, no spinner and nothing
		// typed has not had a turn yet — so the "a turn may have just
		// begun" ambiguity below cannot apply to it. It is up and waiting
		// for work.
		//
		// This matters beyond tidiness: a caller asking "did this spawn
		// actually produce a running agent" needs an answer, and `unknown`
		// for a session whose interface is visibly painted is the reading
		// that let a dead spawn look the same as a healthy one.
		//
		// muster#821: a turn refused before it painted a spinner leaves
		// exactly this screen, so the failed turn is noted here too — the
		// noteLastTurn helper carries the footnote the finished-spinner
		// branch above would have set.
		return noteLastTurn(fleet.InferredState(fleet.StatusIdle,
			"interface painted, composer empty, no turn yet", nil), s), ambNone

	case !foundSpinner && hasComposer && pending == "":
		// No spinner at all and an empty composer: most likely a session
		// sitting at a fresh prompt. "Most likely" is not good enough to
		// claim idle over working — a turn that has just begun may not
		// have painted a spinner yet.
		//
		// muster#821: a turn refused before it painted a spinner leaves
		// this screen as well (the refusal is on the transcript, not in a
		// spinner line). The footnote is set on the candidate so it survives
		// resolveAmbiguity, which mutates this state rather than rebuilding
		// it: a session that failed reads with lastTurn whether or not the
		// ambiguity has settled by then.
		return noteLastTurn(fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityNoSpinnerComposerEmpty,
			"no spinner line; composer present and empty"), s), ambNoSpinnerEmpty

	case !foundSpinner && hasComposer && pending != "":
		pendingState := fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityNoSpinnerComposerPending,
			"no spinner line; composer holds unsent input")
		// Computed HERE, where the composer text exists. The resolution path
		// below has only the screen digest, and publishing that instead made
		// the field useless: a caller quoted back a fingerprint of the whole
		// screen while discard compared the text, so a correct call could
		// never match.
		pendingState.ComposerDigest = composerTextDigest(pending)
		return pendingState, ambNoSpinnerPending

	default:
		// No composer found. Two very different situations share this
		// shape, and a caller needs them apart: a runtime still painting
		// its interface, and a pane that is not running the runtime at all.
		//
		// §8 has `starting` for the first and §2.3 has `unknown` for the
		// second, and returning `unknown` for both was why a spawn that
		// never got past a boot screen "read as healthy" — nothing could
		// distinguish "not up yet" from "cannot tell".
		//
		// Age is the discriminator, and it is honest: young means plausibly
		// still booting, old means something else is going on. The caller
		// gets the distinction; the confidence stays inferred.
		if young {
			return fleet.InferredState(fleet.StatusStarting,
				"no TUI composer yet; session is young enough to still be starting", nil), ambNone
		}
		// muster #64: "pane may not be running the expected runtime" names
		// only one of the two situations this shape actually covers, and picks
		// the one that makes the pane sound broken. The other, measured
		// directly: the runtime takes the whole screen for a full-screen
		// interface — a control-channel dialog, for one — which has no
		// composer of its own to paint and looks identical to a pane running
		// the wrong thing from here. Composer absence is the only fact this
		// branch has established; naming just one cause as if it were the
		// finding is what #64 measured going wrong.
		return fleet.UnknownBecause(fleet.ConfidenceInferred, fleet.AmbiguityNoComposer,
			"no TUI composer found in pane; this may be a full-screen interface "+
				"with no composer of its own (a dialog, for one), or the pane may "+
				"not be running the expected runtime — composer absence alone "+
				"cannot tell those apart"), ambNone
	}
}
