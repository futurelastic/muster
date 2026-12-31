//go:build linux || darwin

package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// Operator instruction files (muster #1037): the operator's rules reach every codex
// session as developer instructions, in front of the definition and the contextRef, and
// are kept with the session and sent again as they were on every start.

// TestInstructions_ReachTheModelWithoutADefinition covers the first "done when" line: a
// session created with no definition and one with a definition both get the rule, also
// after a restart of the service. The rule stands only in the listed file.
func TestInstructions_ReachTheModelWithoutADefinition(t *testing.T) {
	const rule = "Rule: answer in exactly one line."
	for name, withDefinition := range map[string]bool{"no definition": false, "a definition": true} {
		t.Run(name, func(t *testing.T) {
			rules := write(t, rule+"\n")
			a := turnRig(t, func(c *Config, spec *fleet.SessionSpec) {
				c.Instructions = []string{rules}
				if withDefinition {
					spec.AgentSpec = &fleet.AgentSpec{Name: "pilot", Prompt: "You are a pilot."}
				}
			})
			text := instructed(t, a.cwd)
			at := strings.Index(text, rule)
			if at < 0 {
				t.Fatalf("the instructions lack the rule:\n%s", text)
			}
			if withDefinition {
				if ai := strings.Index(text, "You are the agent `pilot`."); ai < 0 || at > ai {
					t.Errorf("the rules are not in front of the definition:\n%s", text)
				}
			}
			// The record says there is a kept text even with no contextRef, so a resume
			// finds it (the triage's finding).
			start := a.held().record().Start
			want := definitionOnly
			if !withDefinition {
				want = instructionsOnly
			}
			if start.ContextRef != want || start.ContextDigest == "" {
				t.Errorf("the record says %+v, want contextRef %q and a digest", start, want)
			}

			// Sent again as it was, after the service and the server both went away.
			server := a.server()
			a.down()
			a.killServer()
			a.up()
			a.runs(server)
			if got := instructed(t, a.cwd); got != text {
				t.Errorf("after the restart the instructions are\n%s\nwant\n%s", got, text)
			}
			a.reads(fleet.StatusIdle)
		})
	}
}

// TestInstructions_AFileThatCannotBeUsedRefusesTheCreate is the second "done when" line:
// a missing file refuses the create and names the path, never what the file holds. Every
// unusable file is refused the same way, and nothing is left.
func TestInstructions_AFileThatCannotBeUsedRefusesTheCreate(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	const secret = "a secret of somebody else"
	dir := t.TempDir()
	named := func(name, body string) string {
		p := filepath.Join(dir, name)
		must(t, os.WriteFile(p, []byte(body), 0o600))
		return p
	}
	pipe := filepath.Join(dir, "pipe")
	must(t, syscall.Mkfifo(pipe, 0o600))
	for name, tc := range map[string]struct {
		path string
		say  string
	}{
		"missing":     {filepath.Join(dir, "gone"), "cannot be read"},
		"a directory": {dir, "a directory, not a file"},
		"a pipe":      {pipe, "not a regular file"},
		"empty":       {named("empty", "  \n"), "is empty"},
		"too large":   {named("big", strings.Repeat("x", instructionsMaxBytes+1)), "larger than"},
		"not a text":  {named("nottext", "a\xff"), "UTF-8"},
		"usable":      {named("secret", secret), ""},
	} {
		t.Run(name, func(t *testing.T) {
			d.instructionFiles = []string{tc.path}
			spec := in(t.TempDir())
			s, err := create(d, spec)
			if tc.say == "" {
				must(t, err)
				if got := instructed(t, string(spec.Cwd)); !strings.Contains(got, secret) {
					t.Errorf("a usable file did not reach the model: %q", got)
				}
				mustClose(t, d, s)
				return
			}
			if kind, _, _ := kindOf(err); kind != fleet.ErrorUnsupported ||
				!strings.Contains(fmt.Sprint(err), tc.path) || !strings.Contains(fmt.Sprint(err), tc.say) ||
				strings.Contains(fmt.Sprint(err), secret) {
				t.Errorf("refused with %v", err)
			}
			r.nothingLeft(d, "the refusal")
		})
	}
}

// The files reach the model as ONE developer text with the definition and the memory
// index, so the three limits are stated together and the total is checked (muster #1037).
func TestInstructions_TheFilesTogetherAreBounded(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	half := strings.Repeat("x", instructionsMaxTotalBytes/2+1)
	one, two := write(t, half), write(t, half)
	d.instructionFiles = []string{one, two}
	_, err := create(d, in(t.TempDir()))
	if kind, _, _ := kindOf(err); kind != fleet.ErrorUnsupported ||
		!strings.Contains(fmt.Sprint(err), "together") || !strings.Contains(fmt.Sprint(err), two) {
		t.Errorf("refused with %v", err)
	}
	r.nothingLeft(d, "the refusal")
}

// ReadInstructions is the one read `muster doctor` and a create both make.
func TestReadInstructions_JoinsInOrderAndRefusesWhatCannotBeUsed(t *testing.T) {
	if got, err := ReadInstructions(nil); err != nil || got != "" {
		t.Errorf("no files reads %q, %v", got, err)
	}
	one, two := write(t, "first"), write(t, "second")
	got, err := ReadInstructions([]string{one, two})
	if err != nil || got != "first\n\nsecond" {
		t.Errorf("two files read %q, %v", got, err)
	}
	for name, tc := range map[string]struct {
		paths []string
		say   string
	}{
		"missing":    {[]string{write(t, "x"), filepath.Join(t.TempDir(), "gone")}, "cannot be read"},
		"relative":   {[]string{"relative.md"}, "absolute"},
		"empty":      {[]string{write(t, "   ")}, "empty"},
		"not a text": {[]string{write(t, "a\xff")}, "UTF-8"},
		"too large":  {[]string{write(t, strings.Repeat("x", instructionsMaxBytes+1))}, "larger than"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadInstructions(tc.paths); err == nil || !strings.Contains(err.Error(), tc.say) {
				t.Errorf("read %v, want an error holding %q", err, tc.say)
			}
		})
	}
}
