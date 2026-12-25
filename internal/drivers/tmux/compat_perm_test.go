package tmux

import (
	"strconv"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/compat"
)

// muster #846: after Tab on "Yes" the highlighted row, and no other, must draw
// the one-cell reverse-video cursor respond reads to know a row is taking text.
// These feed the evaluator the screens the probe would have captured, so the
// three verdicts (pass, no cursor, cursor on the wrong row) are pinned without
// a multiplexer or a model.

// permAfterScreen is the permission dialog after Tab, drawn the way the
// synthetic runtime draws it for each FAKE_PERMISSION knob (see faketui.py): row
// 1 is the amend field; mode "" draws its cursor, "no-cursor" drops it, and
// "wrong-row" draws one on row 1 AND a stray one on row 2. The footer no longer
// offers Tab, exactly as the measured dialog drops it.
func permAfterScreen(mode string) string {
	labels := []string{"Yes", "Yes, and switch to auto mode", "Yes, and allow it here", "No"}
	var b strings.Builder
	b.WriteString(" Bash command\n touch cfc-perm-probe\n Do you want to proceed?\n")
	for i, label := range labels {
		n := i + 1
		head := "   " + tdGrey + strconv.Itoa(n) + ". " + tdPlain
		if n == 1 {
			head = " " + tdAccent + composerRuneMarker + tdPlain + " " + tdGrey + "1. " + tdAccent
		}
		row := head + label + tdPlain
		switch {
		case n == 1 && mode == "no-cursor":
			row = head + label + ", " + tdPlain + "and tell Claude what to do next" + "\x1b[0m"
		case n == 1 && mode == "continuation":
			// The cursor is on the row the label wraps onto, not on the numbered
			// row itself: textCursorOnHighlight finds it, but no option row does.
			row = head + label + ",\n    " + tdPlain + "\x1b[7m" + tdPlain + "a" + "\x1b[0;2m" + "nd tell Claude what to do next" + "\x1b[0m"
		case n == 1:
			row = head + label + ", " + "\x1b[7m" + tdPlain + "a" + "\x1b[0;2m" + "nd tell Claude what to do next" + "\x1b[0m"
		case n == 2 && mode == "wrong-row":
			row = head + label + "\x1b[7m \x1b[0m"
		}
		b.WriteString(row + "\n")
	}
	b.WriteString("\n " + tdGrey + "esc to cancel" + tdPlain)
	return b.String()
}

func TestCompatPermission_OnlyTheHighlightedRowPasses(t *testing.T) {
	arm := func(mode string) *compatHarness {
		h := &compatHarness{}
		r := &h.ev.perm
		r.ran, r.ready, r.beforeOK, r.tabSent = true, true, true, true
		r.after = compatShot{ok: true, sc: splitScreen(permAfterScreen(mode))}
		return h
	}

	for name, tc := range map[string]struct {
		mode     string
		want     compat.Verdict
		inDetail string
	}{
		"the highlighted row draws it": {"", compat.Passed(""), "the only one drawing a one-cell reverse run"},
		"no row draws it":              {"no-cursor", compat.Failed(""), "the highlighted row draws no one-cell reverse run"},
		"a row below draws it too":     {"wrong-row", compat.Failed(""), "a row that is not taking text draws the one-cell reverse run"},
		// muster #846: the cursor can sit on the row the highlighted label wraps
		// onto, which no option row owns. The check must call that out rather than
		// credit the numbered row.
		"the cursor is on a continuation row, not an option row": {"continuation", compat.Failed(""), "no option row draws the one-cell reverse run"},
	} {
		got := arm(tc.mode).evalPermission()
		if got.Pass != tc.want.Pass || got.Err != tc.want.Err {
			t.Errorf("%s: verdict %+v, want %+v", name, got, tc.want)
			continue
		}
		if !strings.Contains(got.Detail, tc.inDetail) {
			t.Errorf("%s: detail %q does not mention %q", name, got.Detail, tc.inDetail)
		}
	}
}

func TestCompatPermission_NothingJudgedSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(r *compatPerm)
		want   compat.Verdict
	}{
		"no session ran": {func(r *compatPerm) { r.ran = false }, compat.Errored("")},
		"never reached a composer": {func(r *compatPerm) {
			r.ran, r.ready, r.homeless = true, false, ""
		}, compat.Errored("")},
		"no dialog, the marked prompt never arrived": {func(r *compatPerm) {
			r.ran, r.ready, r.beforeOK = true, true, false
		}, compat.Errored("")},
		"no dialog although the model answered": {func(r *compatPerm) {
			r.ran, r.ready, r.beforeOK = true, true, false
			r.model.marked = true
		}, compat.Failed("")},
		"Tab was never sent": {func(r *compatPerm) {
			r.ran, r.ready, r.beforeOK, r.tabSent = true, true, true, false
		}, compat.Errored("")},
		"Tab was pressed but the pane could not be read back": {func(r *compatPerm) {
			r.ran, r.ready, r.beforeOK, r.tabSent = true, true, true, true
			r.after = compatShot{ok: false}
		}, compat.Errored("")},
	} {
		h := &compatHarness{}
		tc.mutate(&h.ev.perm)
		got := h.evalPermission()
		got.Detail, tc.want.Detail = "", ""
		if got != tc.want {
			t.Errorf("%s: verdict %+v, want %+v", name, got, tc.want)
		}
	}
}
