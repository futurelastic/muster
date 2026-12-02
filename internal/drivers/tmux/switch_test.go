package tmux

import (
	"context"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Switching a running session's model and effort (muster #526).

func switchCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestSwitchModelIsConfirmedByTheTranscriptAndRemembered(t *testing.T) {
	d, _, ref, recordOnSubmit := transcriptSession(t)
	d.buildsClaudeArgv = true
	recordOnSubmit(localCommandEcho("model", "sonnet"))

	got, err := d.SwitchModel(switchCtx(t), testCaller, ref, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeQueued || !strings.Contains(got.Reason, transcriptRecordedText) {
		t.Fatalf("receipt = %s (%s), want the command recorded by the transcript", got.Outcome, got.Reason)
	}
	if m, e := d.switchedFor(ref.ID); m != "sonnet" || e != "" {
		t.Fatalf("switchedFor = %q, %q, want sonnet and no effort", m, e)
	}
}

func TestSwitchEffortNeedsADeclaredSetAndIsRemembered(t *testing.T) {
	d, _, ref, recordOnSubmit := transcriptSession(t)
	d.buildsClaudeArgv = true

	// No declaration: no effort switch is advertised, and the verb is unsupported.
	if sup := d.switchSupport(); sup == nil || sup.Effort != nil {
		t.Fatalf("switch support = %+v, want models only", sup)
	}
	_, err := d.SwitchEffort(switchCtx(t), testCaller, ref, "high")
	if fe, ok := err.(*fleet.Error); !ok || fe.Kind != fleet.ErrorUnsupported || fe.Reason != fleet.ReasonSwitchUnsupported {
		t.Fatalf("undeclared effort → %v, want unsupported %s", err, fleet.ReasonSwitchUnsupported)
	}

	WithEfforts([]string{"low", "high"})(d)
	recordOnSubmit(localCommandEcho("effort", "high"))
	got, err := d.SwitchEffort(switchCtx(t), testCaller, ref, "high")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Reason, transcriptRecordedText) {
		t.Fatalf("receipt = %s (%s), want confirmed", got.Outcome, got.Reason)
	}
	if _, e := d.switchedFor(ref.ID); e != "high" {
		t.Fatalf("effort = %q, want high", e)
	}
}

// A value the driver does not advertise — or one that could add a second
// command — is refused before anything is pasted.
func TestSwitchRefusesValuesOutsideTheSetBeforeTyping(t *testing.T) {
	f := twoSessions()
	d := newTestDriver(f)
	d.buildsClaudeArgv = true
	WithEfforts([]string{"low", "high"})(d)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}

	for _, v := range []string{"gpt", "Opus", "opus\n/clear", "opus /exit", "/clear", "-x", "", "opus;"} {
		_, err := d.SwitchModel(context.Background(), testCaller, ref, v)
		if fe, ok := err.(*fleet.Error); !ok || fe.Kind != fleet.ErrorInvalid || fe.Reason != fleet.ReasonSwitchValueNotOffered {
			t.Errorf("model %q → %v, want invalid %s", v, err, fleet.ReasonSwitchValueNotOffered)
		}
	}
	if _, err := d.SwitchEffort(context.Background(), testCaller, ref, "opus"); err == nil {
		t.Error("a model name was accepted as an effort level")
	}
	if n := pastesIn(f.callsSnapshot()); n != 0 {
		t.Fatalf("a refused value was pasted %d time(s)", n)
	}
}

func TestSwitchOnADriverRunningSomeOtherProgramIsUnsupported(t *testing.T) {
	d := newTestDriver(twoSessions())
	d.buildsClaudeArgv = false // a replaced command builder: some other program
	if d.switchSupport() != nil || d.Capabilities().Switch != nil {
		t.Fatal("a driver that does not build the CLI's argv advertised a switch")
	}
	_, err := d.SwitchModel(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, "opus")
	if fe, ok := err.(*fleet.Error); !ok || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("→ %v, want unsupported", err)
	}
}

// A busy session is refused with nothing typed: the command is typed into it.
func TestSwitchRefusesASessionThatIsNotIdle(t *testing.T) {
	f := twoSessions() // beta holds unsent composer text
	d := newTestDriver(f)
	d.buildsClaudeArgv = true
	got, err := d.SwitchModel(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "beta"}, "opus")
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "nothing was typed") {
		t.Fatalf("receipt = %s (%s), want refused, nothing typed", got.Outcome, got.Reason)
	}
	if n := pastesIn(f.callsSnapshot()); n != 0 {
		t.Fatalf("a refused switch pasted %d time(s)", n)
	}
	if m, _ := d.switchedFor("beta"); m != "" {
		t.Fatalf("a refused switch was remembered: %q", m)
	}
}

// The exemption that lets a switch type its slash command is for that exact
// text: `input` (Send) still refuses every slash command without human-relay,
// including the switch's own, and the exemption does not stretch to a
// different command.
func TestSwitchExemptionIsExactAndNotReachableThroughSend(t *testing.T) {
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	for _, tc := range []struct {
		name    string
		allow   string
		text    string
		viaSend bool
	}{
		{"send of the switch's own text", "", "/model opus", true},
		{"a different command than the one allowed", "/model opus", "/model opus\n/clear", false},
		{"another command entirely", "/model opus", "/exit", false},
		{"the allowed text with a different value", "/model opus", "/model sonnet", false},
	} {
		f := twoSessions()
		d := newTestDriver(f)
		var got fleet.DeliveryReceipt
		var err error
		if tc.viaSend {
			got, err = d.Send(context.Background(), testCaller, ref, tc.text, driver.SendOptions{Submit: true})
		} else {
			got, err = d.sendAllowing(context.Background(), testCaller, ref, tc.text, driver.SendOptions{Submit: true}, tc.allow)
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "as a command") {
			t.Errorf("%s: receipt = %s (%s), want refused as a slash command", tc.name, got.Outcome, got.Reason)
		}
		if n := pastesIn(f.callsSnapshot()); n != 0 {
			t.Errorf("%s: a refused command was pasted", tc.name)
		}
	}
}

func TestSwitchSupportListsOnlyPlainTokenValues(t *testing.T) {
	d := newTestDriver(twoSessions())
	d.buildsClaudeArgv = true
	WithModels([]string{"opus", "my model", "x/y", "claude-opus-4-5", "-z"})(d)
	WithEfforts([]string{"low", "bad value"})(d)
	sup := d.switchSupport()
	if sup == nil || sup.Model == nil || sup.Effort == nil {
		t.Fatalf("support = %+v", sup)
	}
	if got := strings.Join(sup.Model.Values, ","); got != "opus,claude-opus-4-5" {
		t.Errorf("model values = %q, want only the plain tokens", got)
	}
	if got := strings.Join(sup.Effort.Values, ","); got != "low" {
		t.Errorf("effort values = %q", got)
	}
}
