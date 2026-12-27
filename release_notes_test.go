package fleet_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// muster #879: docs/release-notes.md kept every entry under "Next version" for
// twelve finals, because renaming the heading was a step a person had to
// remember. scripts/release-notes-guard.sh refuses the next candidate until it
// is done. These drive it in a scratch clone with tags of its own.

const releasedEntry = "- **The first change**\n  (muster #1) did something.\n"

func notes(sections ...string) string { return "# Release notes\n\n" + strings.Join(sections, "\n") }

func nextVersion(entries ...string) string {
	return "## Next version (unreleased)\n\n" + strings.Join(entries, "\n")
}

type notesRepo struct {
	t   *testing.T
	dir string
}

func newNotesRepo(t *testing.T) notesRepo {
	t.Helper()
	requireBash(t)
	if runtime.GOOS == "windows" {
		t.Skip("the guard runs in the release job, on Linux")
	}
	r := notesRepo{t, t.TempDir()}
	r.git("init", "-q", "-b", "main")
	return r
}

// gitEnv keeps the developer's own git configuration (hooks, signing) out.
func gitEnv() []string {
	return append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
}

func (r notesRepo) git(args ...string) {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = r.dir, gitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (r notesRepo) write(body string) {
	r.t.Helper()
	path := filepath.Join(r.dir, "docs", "release-notes.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r notesRepo) commit(body string) {
	r.t.Helper()
	r.write(body)
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", "c")
}

func guardNotes(t *testing.T, dir string) (string, int) {
	t.Helper()
	script, err := filepath.Abs("scripts/release-notes-guard.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script)
	cmd.Dir, cmd.Env = dir, gitEnv()
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

func wantGuard(t *testing.T, r notesRepo, code int, says string) {
	t.Helper()
	out, got := guardNotes(t, r.dir)
	if got != code || !strings.Contains(out, says) {
		t.Fatalf("exit %d, want %d, saying %q:\n%s", got, code, says, out)
	}
}

func TestReleaseNotesGuardRefusesAReleasedEntryStillUnreleased(t *testing.T) {
	r := newNotesRepo(t)
	r.commit(notes(nextVersion(releasedEntry)))
	r.git("tag", "-a", "v0.1.0", "-m", "v0.1.0")
	wantGuard(t, r, 1, "  - The first change")

	// Rewrapping the entry does not hide it.
	r.write(notes(nextVersion("- **The first\n  change** (muster #1) did something.\n")))
	wantGuard(t, r, 1, "v0.1.0 already carries")

	// Filed under its version, with a later entry waiting: nothing is owed.
	r.commit(notes(nextVersion("- **A later change** (muster #2).\n"), "## v0.1.0\n\n"+releasedEntry))
	wantGuard(t, r, 0, "filed up to v0.1.0")
}

func TestReleaseNotesGuardJudgesTheNewestFinalOnly(t *testing.T) {
	r := newNotesRepo(t)
	r.commit(notes(nextVersion(releasedEntry)))
	r.git("tag", "v0.9.0")
	second := "- **The second change** (muster #2).\n"
	r.commit(notes(nextVersion(second), "## v0.9.0\n\n"+releasedEntry))
	r.git("tag", "v0.10.0") // newer than v0.9.0 by version, older by text
	wantGuard(t, r, 1, "v0.10.0 already carries")
}

func TestReleaseNotesGuardIgnoresCandidatesAndUnreachedFinals(t *testing.T) {
	r := newNotesRepo(t)
	r.commit(notes(nextVersion()))
	r.git("checkout", "-q", "-b", "side")
	r.commit(notes(nextVersion(releasedEntry)))
	r.git("tag", "v0.2.0")
	r.git("checkout", "-q", "main")
	// Not the bytes of the side commit: made in the same second they would be
	// one commit, and the final would be behind main after all.
	r.commit(notes(nextVersion(releasedEntry, "- **Trunk's own change** (muster #3).\n")))
	r.git("tag", "v0.3.0-rc.1")
	wantGuard(t, r, 0, "no final yet")
}

// A check that cannot see the tags must not pass: a default CI checkout is
// shallow and holds none.
func TestReleaseNotesGuardRefusesToGuess(t *testing.T) {
	r := newNotesRepo(t)
	r.commit(notes(nextVersion(), "## v0.1.0\n\n"+releasedEntry))
	wantGuard(t, r, 2, "were tags fetched?")

	r.commit(notes(nextVersion(releasedEntry)))
	shallow := notesRepo{t, filepath.Join(t.TempDir(), "shallow")}
	r.git("clone", "-q", "--depth", "1", "file://"+r.dir, shallow.dir)
	wantGuard(t, shallow, 2, "shallow")
}

func TestReleaseWorkflowFilesTheNotesBeforeItCuts(t *testing.T) {
	yml, err := os.ReadFile(".github/workflows/release-auto.yml")
	if err != nil {
		t.Fatal(err)
	}
	guard := strings.Index(string(yml), "run: scripts/release-notes-guard.sh")
	cut := strings.Index(string(yml), "release cut --auto --json")
	if guard < 0 || cut < 0 || guard > cut {
		t.Errorf("release-auto.yml must run scripts/release-notes-guard.sh before it cuts (guard at %d, cut at %d)", guard, cut)
	}
}
