package tmux

import (
	"context"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster#569: a composer in shell mode — a leading "!" in an empty composer —
// is drawn with "!" where the ❯ marker was. Every test below is built from
// the shape measured on a real runtime: the same two rules, one row between
// them, the shell marker followed by a no-break space.

const shellNBSP = " "

func shellModeFixture(typed string) string {
	row := "!" + shellNBSP
	if typed != "" {
		row = "! " + typed
	}
	return "  transcript line\n✻ Brewed for 1m 0s\n" + rule + "\n" + row + "\n" + rule +
		"\n  ▸ Opus 5\n  ! for shell mode"
}

func TestComposerSpanReadsAShellModeRowAsAComposer(t *testing.T) {
	for _, tc := range []struct {
		name, typed, want string
	}{
		{"empty", "", "!"},
		{"typed", "ls -la", "! ls -la"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScreen(shellModeFixture(tc.typed))
			if _, _, scan := composerSpan(s); scan != composerFound {
				t.Fatalf("scan = %v, want composerFound", scan)
			}
			// The mode is itself unsent input: an empty shell-mode composer
			// must not read as empty, or send would paste into it.
			got, scan := composerText(s)
			if scan != composerFound || got != tc.want {
				t.Fatalf("composerText = (%q, %v), want (%q, composerFound)", got, scan, tc.want)
			}
		})
	}
}

func TestShellModeComposerIsWaitingOnUnsentInputNotUnknown(t *testing.T) {
	st := classify(shellModeFixture(""), true)
	if st.Status != fleet.StatusWaitingInput || st.WaitingOn != fleet.WaitingUnsentInput {
		t.Fatalf("state = %s/%s (%s), want waiting_input/unsent_input", st.Status, st.WaitingOn, st.Evidence)
	}
}

// A continuation row of a wrapped ❯ composer that opens with "!" in column
// zero must not be taken for the prompt row: the ❯ row above it wins, so the
// composer's first row is still read.
func TestAContinuationRowOpeningWithABangDoesNotReplaceThePromptRow(t *testing.T) {
	raw := "✻ Brewed for 1m 0s\n" + rule + "\n❯ first row of the message\n! second row\n" + rule + "\n  ▸ Opus 5"
	s := newScreen(raw)
	prompt, _, scan := composerSpan(s)
	if scan != composerFound || prompt != 2 {
		t.Fatalf("prompt = %d, scan = %v; want the ❯ row (2), composerFound", prompt, scan)
	}
	if got, _ := composerText(s); !strings.HasPrefix(got, "first row of the message") {
		t.Fatalf("composerText = %q, lost the first row", got)
	}
}

// The shell marker is only a prompt row in column zero and followed by a space
// or nothing: prose that merely opens with "!" is not one.
func TestIsShellModeRowIsNarrow(t *testing.T) {
	for line, want := range map[string]bool{
		"!":              true,
		"!" + shellNBSP:  true,
		"! ls":           true,
		"!important":     false,
		"  ! ls":         false,
		"❯ !":            false,
		"":               false,
		"!! double bang": false,
	} {
		if got := isShellModeRow(line); got != want {
			t.Errorf("isShellModeRow(%q) = %v, want %v", line, got, want)
		}
	}
}

// A shell-mode composer cut off by the pane's bottom edge reads clipped, like a
// ❯ one (muster#216).
func TestABottomCutShellModeComposerReadsClipped(t *testing.T) {
	s := newScreen("✻ Brewed for 1m 0s\n" + rule + "\n!" + shellNBSP + "\n")
	if _, _, scan := composerSpan(s); scan != composerClipped {
		t.Fatalf("scan = %v, want composerClipped", scan)
	}
}

// The service logs the shape of a screen it cannot find a composer on, and the
// shape carries no text.
func TestScreenShapeNamesRowKindsAndNeverText(t *testing.T) {
	raw := "  secret transcript words\n\n" + rule + "\n  a dialog row\n╭──╮\n│ x │\n" + rule + "\n❯ typed secret\n"
	s := newScreen(raw)
	shape := screenShape(s)
	if shape != "TBRTXXRP" {
		t.Fatalf("shape = %q, want TBRTXXRP", shape)
	}
	if strings.ContainsAny(shape, "abcdefghijklmnopqrstuvwxyz ") {
		t.Fatalf("shape %q carries text", shape)
	}
}

func TestComposerAbsentShapeOnlyForAnAbsentComposer(t *testing.T) {
	absent := paneCapture{text: "  a transcript\n" + rule + "\n  menu row\n" + rule + "\n", height: 24}
	if shape, ok := composerAbsentShape(absent); !ok || !strings.HasPrefix(shape, "TRTR") {
		t.Fatalf("absent screen: shape = %q, ok = %v", shape, ok)
	}
	for name, raw := range map[string]string{
		"found":   idleFixtureFor("x"),
		"shell":   shellModeFixture(""),
		"clipped": clippedComposerFixture(),
	} {
		if shape, ok := composerAbsentShape(paneCapture{text: raw, height: 24}); ok {
			t.Errorf("%s composer produced an absent-shape line %q", name, shape)
		}
	}
}

func TestNoComposerRefusalAdmitsItCannotTellWhyAndNamesTheRecovery(t *testing.T) {
	got := noComposerReason(false)
	for _, want := range []string{"cannot tell why no composer is visible", "resume", "conversation id"} {
		if !strings.Contains(got, want) {
			t.Errorf("refusal %q lacks %q", got, want)
		}
	}
	if strings.Contains(noComposerReason(true), "cannot tell why") {
		t.Error("a young session is plausibly still starting; its refusal must not suggest recovery")
	}
}

// fakeShellComposer models what the runtime does with a shell-mode composer,
// measured on a real one: C-u clears typed text, and a C-u on the empty
// shell-mode row leaves the mode.
type fakeShellComposer struct {
	typed  string
	exited bool
}

func (g *fakeShellComposer) press(key string) {
	if key != "C-u" {
		return
	}
	if g.typed != "" {
		g.typed = ""
		return
	}
	g.exited = true
}

func (g *fakeShellComposer) screen() string {
	if g.exited {
		return idleFixtureFor("shell")
	}
	return shellModeFixture(g.typed)
}

func TestSendRefusesAShellModeComposerAndDiscardLeavesTheMode(t *testing.T) {
	f := twoSessions()
	g := &fakeShellComposer{}
	armDialog(f, "%2", g)
	d := newTestDriver(f)
	ref := fleet.SessionRef{Machine: "testbox", ID: "beta"}

	col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var digest string
	for _, s := range col.Items() {
		if s.ID == "beta" {
			if s.State.Status != fleet.StatusWaitingInput {
				t.Fatalf("state = %s (%s), want waiting_input", s.State.Status, s.State.Evidence)
			}
			digest = s.State.ComposerDigest
		}
	}
	if digest == "" {
		t.Fatal("a shell-mode composer published no composerDigest, so a caller cannot discard it")
	}

	got, err := d.Send(context.Background(), testCaller, ref, "hello", driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "unsent input") {
		t.Fatalf("send = %s (%s), want a refusal naming unsent input", got.Outcome, got.Reason)
	}
	for _, call := range f.callsSnapshot() {
		if len(call) > 0 && (call[0] == "paste-buffer" || call[0] == "load-buffer" || call[0] == "set-buffer") {
			t.Fatalf("a refused send still wrote to the multiplexer: %v", call)
		}
	}

	if _, err := d.Discard(context.Background(), testCaller, ref, digest, driver.DiscardOptions{}); err != nil {
		t.Fatalf("discard of a shell-mode composer: %v", err)
	}
	if !g.exited {
		t.Error("discard did not leave shell mode")
	}
}

// G6 holds the runtime to what the classifier and the input guard assume about
// the prompt-mode characters. Since #569 that includes the driver finding a
// composer in shell mode and reading it as holding input that opens with "!".
func g6Harness(bangScreen string, bangComposer string, bangScan composerScan) *compatHarness {
	h := &compatHarness{}
	sc := newScreen(bangScreen)
	h.ev.bang = compatBoot{ran: true, ready: true, shot: compatShot{ok: true, sc: sc, composer: bangComposer, scan: bangScan}}
	plain := func(text string) *compatDraft {
		return &compatDraft{ran: true, text: " " + text, shot: compatShot{
			ok: true, sc: newScreen(compatIdleScreen), composer: text, scan: composerFound,
		}}
	}
	h.ev.drafts = map[string]*compatDraft{
		"space-bang":  plain("!cfc-shape"),
		"space-slash": plain("/cfc-shape"),
	}
	return h
}

func TestG6PassesWhenShellModeIsAComposerHoldingInputOpeningWithTheBang(t *testing.T) {
	// The probe types "!cfc-shape", so the composer reads as "! cfc-shape".
	h := g6Harness(shellModeFixture("cfc-shape"), "! cfc-shape", composerFound)
	v := evalCheck(t, h, "G6")
	if !v.Pass || v.Err {
		t.Fatalf("verdict = %+v, want a pass", v)
	}
	if !strings.Contains(v.Detail, "opens with") {
		t.Errorf("detail %q does not say how the driver reads shell mode", v.Detail)
	}
}

func TestG6FailsWhenShellModeStopsReadingAsAComposer(t *testing.T) {
	h := g6Harness(shellModeFixture(""), "", composerAbsent)
	v := evalCheck(t, h, "G6")
	if v.Pass || !strings.Contains(v.Detail, "no longer finds a composer") {
		t.Fatalf("verdict = %+v, want a failure naming the lost composer", v)
	}
}

func TestG6FailsWhenAShellModeComposerReadsAsEmpty(t *testing.T) {
	h := g6Harness(shellModeFixture("cfc-shape"), "", composerFound)
	v := evalCheck(t, h, "G6")
	if v.Pass || !strings.Contains(v.Detail, "unsent input") {
		t.Fatalf("verdict = %+v, want a failure: an empty-reading shell-mode composer would take a send", v)
	}
}

func TestG6FailsWhenALeadingBangNoLongerEntersShellMode(t *testing.T) {
	h := g6Harness(idleFixtureFor("x"), "", composerFound)
	v := evalCheck(t, h, "G6")
	if v.Pass || !strings.Contains(v.Detail, "no longer enters shell mode") {
		t.Fatalf("verdict = %+v, want the old shell-mode failure kept", v)
	}
}
