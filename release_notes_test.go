package fleet_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// muster #986: each new entry is a file of its own. Every branch used to add its
// entry at the top of one section, so two branches always conflicted there, and
// merge=union cut a shared last line off one of the two entries.

const (
	entryA = "- **Entry A** (muster #2) says a thing\n  about A.\n  **What to do:** nothing.\n"
	entryB = "- **Entry B** (muster #3) says a thing\n  about B.\n  **What to do:** nothing.\n"
)

func (r notesRepo) put(name, body string) {
	r.t.Helper()
	path := filepath.Join(r.dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r notesRepo) read(name string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, filepath.FromSlash(name)))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

func (r notesRepo) commitAll() {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "c")
}

func fileNotes(t *testing.T, dir string) (string, int) {
	t.Helper()
	script, err := filepath.Abs("scripts/release-notes-guard.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script, "--file")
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

func TestTwoBranchesThatEachAddAReleaseNoteBothLandWhole(t *testing.T) {
	r := newNotesRepo(t)
	r.commit(notes(nextVersion()))
	for branch, f := range map[string][2]string{
		"a": {"docs/release-notes.d/2-a.md", entryA},
		"b": {"docs/release-notes.d/3-b.md", entryB},
	} {
		r.git("checkout", "-q", "-b", branch, "main")
		r.put(f[0], f[1])
		r.commitAll()
	}
	r.git("checkout", "-q", "main")
	// Landed as the ship tool lands a branch; a conflict fails the helper.
	for _, branch := range []string{"a", "b"} {
		r.git("merge", "-q", "--squash", branch)
		r.commitAll()
	}
	if a, b := r.read("docs/release-notes.d/2-a.md"), r.read("docs/release-notes.d/3-b.md"); a != entryA || b != entryB {
		t.Fatalf("the merged entries read %q and %q", a, b)
	}

	r.git("tag", "v0.1.0")
	wantGuard(t, r, 1, "  - Entry A")
	if out, code := fileNotes(t, r.dir); code != 0 {
		t.Fatalf("filing exited %d:\n%s", code, out)
	}
	filed := r.read("docs/release-notes.md")
	_, under, found := strings.Cut(filed, "\n## v0.1.0\n\n")
	for _, entry := range []string{entryA, entryB} {
		if !found || strings.Count(filed, entry) != 1 || !strings.Contains(under, entry) {
			t.Errorf("an entry is not under its version, whole and once:\n%s", filed)
		}
	}
	for _, name := range []string{"2-a.md", "3-b.md"} {
		if _, err := os.Stat(filepath.Join(r.dir, "docs", "release-notes.d", name)); !os.IsNotExist(err) {
			t.Errorf("%s is still there once filed (%v)", name, err)
		}
	}
	if strings.Contains(filed, "\n\n\n") {
		t.Errorf("filing left a doubled blank line:\n%q", filed)
	}
	wantGuard(t, r, 0, "filed up to v0.1.0")
}

// Only what the final carries is filed: an entry merged after the tag stays
// unreleased, and so does one under "Next version" that came later.
func TestFilingLeavesWhatCameAfterTheFinal(t *testing.T) {
	r := newNotesRepo(t)
	older := "- **An old release** (muster #0).\n"
	released := "- **Written in the file** (muster #1).\n"
	later := "- **Written in the file, later** (muster #4).\n"
	r.put("docs/release-notes.d/README.md", "- **Not an entry**\n")
	r.put("docs/release-notes.d/2-a.md", entryA)
	r.commit(notes(nextVersion(released), "## v0.1.0\n\n"+older))
	r.git("tag", "v0.1.0")
	r.commit(notes(nextVersion(released), "## v0.1.0\n\n"+older))
	r.git("tag", "v0.2.0")
	r.put("docs/release-notes.d/3-b.md", entryB)
	r.put("docs/release-notes.md", notes(nextVersion(later, released), "## v0.1.0\n\n"+older))
	r.commitAll()

	if out, code := fileNotes(t, r.dir); code != 0 {
		t.Fatalf("filing exited %d:\n%s", code, out)
	}
	want := notes(nextVersion(later), "## v0.2.0\n\n"+entryA+"\n"+released, "## v0.1.0\n\n"+older)
	if got := r.read("docs/release-notes.md"); got != want {
		t.Errorf("filed notes:\n%q\nwant:\n%q", got, want)
	}
	if got := r.read("docs/release-notes.d/3-b.md"); got != entryB {
		t.Errorf("the later entry reads %q", got)
	}
	r.read("docs/release-notes.d/README.md")
	wantGuard(t, r, 0, "filed up to v0.2.0")
}

// The repository's own entry files, held to the shape filing relies on.
func TestEveryReleaseNoteFileIsOneEntry(t *testing.T) {
	files, err := filepath.Glob("docs/release-notes.d/*.md")
	if err != nil {
		t.Fatal(err)
	}
	name := regexp.MustCompile(`^[0-9]+-[a-z0-9-]+\.md$`)
	for _, path := range files {
		if filepath.Base(path) == "README.md" {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		body := strings.ReplaceAll(string(b), "\r\n", "\n")
		if !name.MatchString(filepath.Base(path)) {
			t.Errorf("%s: name it <issue>-<slug>.md", path)
		}
		if !strings.HasPrefix(body, "- **") || !strings.HasSuffix(body, "\n") ||
			strings.Contains(body, "\n- ") || strings.Contains(body, "\n#") {
			t.Errorf("%s: want one entry and nothing else, starting \"- **\"", path)
		}
	}
}

// Past a pipe's buffer, a title found early must still read as released.
func TestReleaseNotesGuardReadsAVeryLongReleasedList(t *testing.T) {
	r := newNotesRepo(t)
	long := releasedEntry
	for i := range 3000 {
		long += fmt.Sprintf("- **Filler number %d, with words enough to make the list long** (muster #9).\n", i)
	}
	r.commit(notes(nextVersion(), "## v0.1.0\n\n"+long))
	r.git("tag", "v0.1.0")
	r.put("docs/release-notes.d/1-first.md", releasedEntry)
	wantGuard(t, r, 1, "  - The first change")
	if out, code := fileNotes(t, r.dir); code != 2 || !strings.Contains(out, "by hand") {
		t.Fatalf("filing onto a heading that is there exited %d:\n%s", code, out)
	}
}
