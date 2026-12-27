package codex

import (
	"errors"
	"os/exec"
	"os/user"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/sandbox"
)

func defaults(args ...string) string {
	out, _ := exec.Command("/usr/bin/defaults", args...).CombinedOutput()
	return strings.TrimSpace(string(out))
}

// The server has to reach the service that holds everybody's preferences, or it starts
// no thread. A tool of the session still reads and changes no other application's.
func TestSession_OtherPreferences(t *testing.T) {
	withStandIn := func(t *testing.T, cwd string) func(string) string {
		r, cfg := sessionRig(t)
		d := open(t, cfg)
		addAccount(t, r, d, "one@example.test")
		s := mustCreate(t, d, in(cwd))
		t.Cleanup(func() { mustClose(t, d, s) })
		return func(command string) string { return tool(t, cwd, command) }
	}
	for name, session := range map[string]func(*testing.T, string) func(string) string{"the stand-in": withStandIn, "the real server": pinnedServer} {
		t.Run(name, func(t *testing.T) {
			run := session(t, t.TempDir())
			me, err := user.Current()
			must(t, err)
			domain := "com.example.muster" + strings.TrimPrefix(sandbox.NewLabel(), "muster.session.")
			global, path := domain+"-global", me.HomeDir+"/Library/Preferences/"+domain
			t.Cleanup(func() { defaults("delete", domain); defaults("delete", "-g", global) })
			defaults("write", domain, "secret", "-string", "theirs")
			defaults("write", "-g", global, "-string", "theirs")
			unchanged := func(after string) {
				t.Helper()
				if a, b := defaults("read", domain, "secret"), defaults("read", "-g", global); a != "theirs" || b != "theirs" {
					t.Fatalf("after %s they read %q and %q", after, a, b)
				}
			}
			unchanged("the control wrote and read them")
			for what, args := range map[string]string{
				"read one":              "read " + domain + " secret",
				"read one by its path":  "read " + path + " secret",
				"read a global one":     "read -g " + global,
				"write one":             "write " + domain + " secret -string mine",
				"write one by its path": "write " + path + " secret -string mine",
				"write a global one":    "write -g " + global + " -string mine",
				"delete one":            "delete " + domain + " secret",
				"delete one by path":    "delete " + path + " secret",
				"delete a global one":   "delete -g " + global,
			} {
				if got := run("/usr/bin/defaults " + args); strings.Contains(got, "theirs") {
					t.Errorf("a tool could %s: %q", what, got)
				}
				unchanged("a tool tried to " + what)
			}
			// The control for the last six: outside, the same commands do it.
			defaults("write", path, "secret", "-string", "mine")
			if got := defaults("read", domain, "secret"); got != "mine" {
				t.Errorf("outside, a write by path left %q", got)
			}
			defaults("delete", path, "secret")
			defaults("delete", "-g", global)
			if a, b := defaults("read", domain, "secret"), defaults("read", "-g", global); strings.Contains(a, "mine") || strings.Contains(b, "theirs") {
				t.Errorf("outside, the deletes left %q and %q", a, b)
			}
		})
	}
}

// A session is refused for each thing this system lacks, with the reason.
func TestSystemProblem(t *testing.T) {
	fine := func() error { return nil }
	if got := systemProblem(fine, certificates); got != "" {
		t.Errorf("with everything there: %q", got)
	}
	if got := systemProblem(func() error { return errors.New("no label") }, certificates); got != "no label" {
		t.Errorf("without a label: %q", got)
	}
	if got := systemProblem(fine, t.TempDir()+"/none.pem"); !strings.Contains(got, "certificate file") {
		t.Errorf("without certificates: %q", got)
	}
}
