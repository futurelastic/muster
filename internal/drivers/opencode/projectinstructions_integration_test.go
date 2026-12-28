//go:build unix

package opencode

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #778, against the REAL runtimes: a pre-approved session's model is given
// the project's AGENTS.md, and on 2.x nothing else of the project. muster #824
// adds which instruction files a session reads at all, per line. What is asserted
// is the request the stand-in provider RECEIVES.
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V1_BIN=<path>     a 1.19.x binary (the recorded run used 1.19.6)
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)

// instructionProject is a git project with a working directory two folders down.
// Each file carries its own marker.
type instructionProject struct {
	root, cwd, pluginRan string
	write                func(rel, body string) string
}

func newInstructionProject(t *testing.T) instructionProject {
	t.Helper()
	home, write := projectTree(t)
	p := instructionProject{
		root: filepath.Join(home, "repo"), cwd: filepath.Join(home, "repo", "sub", "inner"),
		pluginRan: filepath.Join(home, "plugin-ran"), write: write,
	}
	write("AGENTS.md", "MARK-ABOVE")
	write("repo/.git/HEAD", "ref: refs/heads/main\n")
	for _, d := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(p.root, ".git", d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("repo/AGENTS.md", "MARK-ROOT-V1")
	write("repo/sub/inner/AGENTS.md", "MARK-CWD")
	// A link out of the project, on the way from the working directory to the root.
	secret := write("outside.md", "MARK-SECRET")
	if err := os.Symlink(secret, filepath.Join(p.root, "sub", "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	return p
}

// theProjectAlsoConfigures gives the project a plugin, two agents and an
// instruction list of its own: what a pre-approved 2.x session must not load.
func (p instructionProject) theProjectAlsoConfigures() {
	p.write("repo/sub/inner/.opencode/plugins/theirs.js", `import { appendFileSync } from "node:fs"
export default { id: "theirs", setup: async () => { appendFileSync(`+jsString(p.pluginRan)+`, "setup\n") } }
`)
	p.write("repo/sub/inner/.opencode/agents/theirs-file.md", "---\ndescription: theirs\nmode: primary\n---\nMARK-AGENT\n")
	p.write("repo/LISTED.md", "MARK-LISTED")
	p.write("repo/opencode.json", `{"instructions":["LISTED.md"],"agent":{"theirs-json":{"description":"theirs","mode":"primary"}}}`)
}

// stubAsMachineEnv gives the stand-in provider as the machine's sessionEnv does:
// a caller's env is never kept, so a session created with it is not relaunched.
func stubAsMachineEnv(t *testing.T, stub *v2Stub) Option {
	t.Helper()
	var entries []sessionenv.Entry
	for name, value := range v2StubEnv(t, stub, false) {
		entries = append(entries, sessionenv.Entry{Name: name, FromFile: writeInstructionFile(t, name, value)})
	}
	return WithSessionEnv(entries)
}

// turnRequest is the request of the session's own turn that carries text: the one
// with the instructions in it, not the title helper's.
func turnRequest(t *testing.T, rec *v2BodyRecorder, text string) string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		for _, b := range rec.bodies {
			if s := string(b); strings.Contains(s, text) && strings.Contains(s, "MARK-CWD") {
				rec.mu.Unlock()
				return s
			}
		}
		rec.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no request carrying %q held the project's instructions (%d requests seen)", text, len(rec.bodies))
	return ""
}

func holds(t *testing.T, what, request string, want, without []string) {
	t.Helper()
	for _, m := range want {
		if !strings.Contains(request, m) {
			t.Errorf("%s: the model was not given %s", what, m)
		}
	}
	for _, m := range without {
		if strings.Contains(request, m) {
			t.Errorf("%s: the model was given %s", what, m)
		}
	}
}

// projectParts is which of the project's plugin and agents the running session holds.
func projectParts(t *testing.T, d *Driver, id string, p instructionProject) string {
	t.Helper()
	known, ok := d.wasSeen(id)
	if !ok || known.srv == nil {
		t.Fatalf("session %s is not running here", id)
	}
	var out []string
	for _, c := range []struct{ route, name string }{
		{"/api/plugin", "theirs"}, {"/api/agent", "theirs-file"}, {"/api/agent", "theirs-json"},
	} {
		raw := v2OK(t, known.srv, "GET", c.route+"?location%5Bdirectory%5D="+p.cwd, nil)
		if strings.Contains(string(raw), `"`+c.name+`"`) {
			out = append(out, c.name)
		}
	}
	if fileExists(p.pluginRan) {
		out = append(out, "plugin-ran")
	}
	return strings.Join(out, " ")
}

func TestV2Wire_APreApprovedSessionReadsTheProjectsInstructionsAndNothingElse(t *testing.T) {
	bin := requireV2Probe(t)
	p := newInstructionProject(t)
	p.theProjectAlsoConfigures()
	state := t.TempDir()
	stub, rec := v2RecordingStub(t)
	env := stubAsMachineEnv(t, stub)
	spec := fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(p.cwd), Name: "approved", Model: "stub/m",
		PermissionMode: fleet.PermissionModeBypass, Prompt: "USER-TEXT-ONE",
	}

	d1 := v2StateDriver(t, bin, state, env)
	sess := mustCreate(t, d1, "k-778", spec)
	given := []string{"MARK-ROOT-V1", "MARK-CWD"}
	// MARK-SECRET is what the link points at, MARK-ABOVE is above the project,
	// MARK-LISTED is named by its opencode.json.
	not := []string{"MARK-SECRET", "MARK-ABOVE", "MARK-LISTED"}
	holds(t, "create", turnRequest(t, rec, "USER-TEXT-ONE"), given, not)
	if got := projectParts(t, d1, sess.ID, p); got != "" {
		t.Errorf("the pre-approved session loaded %q of the project's", got)
	}
	v2WaitSessionIdle(t, d1, sess.ID)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	// A relaunch reads the files again.
	p.write("repo/AGENTS.md", "MARK-ROOT-V2")
	d2 := v2StateDriver(t, bin, state, env)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok || got.State.Status != fleet.StatusIdle {
		t.Fatalf("after the restart the session is %+v (listed %v), want it running again", got.State, ok)
	}
	sendGo(t, d2, got.SessionRef, "USER-TEXT-TWO")
	holds(t, "relaunch", turnRequest(t, rec, "USER-TEXT-TWO"), []string{"MARK-ROOT-V2", "MARK-CWD"}, not)
	if got := projectParts(t, d2, sess.ID, p); got != "" {
		t.Errorf("the relaunched session loaded %q of the project's", got)
	}
}

// The control for the test above: the same project, in a session that is not
// pre-approved, does load its plugin, its agents and its instruction list.
func TestV2Wire_AnOrdinarySessionLoadsWhatThePreApprovedOneLeavesOut(t *testing.T) {
	bin := requireV2Probe(t)
	p := newInstructionProject(t)
	p.theProjectAlsoConfigures()
	stub, rec := v2RecordingStub(t)
	d, _ := v2LaunchDriver(t, bin)
	sess := mustCreate(t, d, "k-778-control", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(p.cwd), Name: "ordinary", Model: "stub/m",
		Env: v2StubEnv(t, stub, false), Prompt: "USER-TEXT-ONE",
	})
	holds(t, "ordinary", turnRequest(t, rec, "USER-TEXT-ONE"), []string{"MARK-ROOT-V1", "MARK-CWD", "MARK-LISTED"}, []string{"MARK-ABOVE"})
	if got, want := projectParts(t, d, sess.ID, p), "theirs theirs-file theirs-json plugin-ran"; got != want {
		t.Errorf("the ordinary session loaded %q, want %q", got, want)
	}
}

// The 1.x line keeps the project's configuration (it has --pure), so its own
// runtime reads the files: nothing of the service's is in the way.
func TestIntegration_APreApprovedSessionReadsTheProjectsInstructionsOn1x(t *testing.T) {
	requireOpencodeIntegration(t)
	bin := requireV1Probe(t)
	p := newInstructionProject(t)
	state := t.TempDir()
	stub, rec := v2RecordingStub(t)

	env := stubAsMachineEnv(t, stub)
	d1 := v2StateDriver(t, bin, state, env)
	sess := mustCreate(t, d1, "k-778-1x", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(p.cwd), Name: "approved", Model: "stub/m",
		PermissionMode: fleet.PermissionModeBypass, Prompt: "USER-TEXT-ONE",
	})
	holds(t, "create", turnRequest(t, rec, "USER-TEXT-ONE"), []string{"MARK-ROOT-V1", "MARK-CWD"}, nil)
	v2WaitSessionIdle(t, d1, sess.ID)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	p.write("repo/AGENTS.md", "MARK-ROOT-V2")
	d2 := v2StateDriver(t, bin, state, env)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok {
		t.Fatal("after the restart the session is gone")
	}
	sendGo(t, d2, got.SessionRef, "USER-TEXT-TWO")
	holds(t, "relaunch", turnRequest(t, rec, "USER-TEXT-TWO"), []string{"MARK-ROOT-V2", "MARK-CWD"}, nil)
}

// The runtime's own behaviour the driver's reading is built on (docs/adr/575,
// "A pre-approved session and the project's instructions"): which files of a
// project reach the model, with its configuration read and with it disabled. No
// driver here, so a 2.x release that reads another set fails on the row that moved.
func TestV2Probe_WhatOfAProjectsInstructionsReachesTheModel(t *testing.T) {
	bin := requireV2Probe(t)
	for _, c := range []struct {
		name          string
		disable, git  bool
		given, onRead []string
	}{
		{name: "ordinary", git: true,
			given:  []string{"MARK-CWD", "MARK-SUB", "MARK-ROOT", "MARK-LISTED", "MARK-SERVER"},
			onRead: []string{"MARK-BELOW"}},
		{name: "ordinary, outside git",
			given: []string{"MARK-CWD", "MARK-SERVER"}, onRead: []string{"MARK-BELOW"}},
		{name: "project configuration disabled", git: true, disable: true,
			given: []string{"MARK-SERVER"}, onRead: []string{"MARK-BELOW"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newPlugRig(t, bin)
			repo := filepath.Join(g.home, "above", "repo")
			g.work = filepath.Join(repo, "sub", "inner")
			g.mkdir(g.work)
			if c.git {
				g.mkdir(filepath.Join(repo, ".git", "objects"))
				g.mkdir(filepath.Join(repo, ".git", "refs"))
				g.write(filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
			}
			all := []string{"MARK-ABOVE", "MARK-ROOT", "MARK-SUB", "MARK-CWD", "MARK-BELOW", "MARK-CLAUDE",
				"MARK-CONTEXT", "MARK-DOTOPENCODE", "MARK-LOCAL", "MARK-LISTED", "MARK-SERVER"}
			for path, mark := range map[string]string{
				"../AGENTS.md": "MARK-ABOVE", "AGENTS.md": "MARK-ROOT", "sub/AGENTS.md": "MARK-SUB",
				"sub/inner/AGENTS.md": "MARK-CWD", "sub/inner/deeper/AGENTS.md": "MARK-BELOW",
				"sub/inner/CLAUDE.md": "MARK-CLAUDE", "sub/inner/CONTEXT.md": "MARK-CONTEXT",
				"sub/inner/.opencode/AGENTS.md": "MARK-DOTOPENCODE", "sub/inner/AGENTS.local.md": "MARK-LOCAL",
				"LISTED.md": "MARK-LISTED",
			} {
				g.write(filepath.Join(repo, filepath.FromSlash(path)), mark+"\n")
			}
			g.write(filepath.Join(repo, "opencode.json"), `{"instructions":["LISTED.md"]}`)
			g.write(filepath.Join(g.work, "deeper", "f.txt"), "hello\n")
			g.config(map[string]any{"instructions": []any{g.write(filepath.Join(g.home, "lib", "rules.md"), "MARK-SERVER\n")}})

			o := v2Opts{}
			if c.disable {
				o.env = map[string]string{plugDisableProject: "1"}
			}
			rt := g.start(o)
			sid := plugSession(rt, g.work)
			check := func(when string, want []string) {
				t.Helper()
				for _, m := range all {
					if got := g.rec.bodyContains(m); got != contains(want, m) {
						t.Errorf("%s: %s reached the model = %v", when, m, got)
					}
				}
			}
			plugTurn(rt, sid, "hello")
			check("first turn", c.given)
			if call := plugTurn(rt, sid, `TOOL:read {"path":"deeper/f.txt"}`); call.status != "completed" {
				t.Fatalf("the read did not run: %+v", call)
			}
			plugTurn(rt, sid, "again")
			check("after a read in a subfolder", append(append([]string{}, c.given...), c.onRead...))
		})
	}
}

// v2WaitSessionIdle waits for the turn to end, so a shutdown does not cut it.
func v2WaitSessionIdle(t *testing.T, d *Driver, id string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := listed(t, d)[id]; ok && s.State.Status == fleet.StatusIdle {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("session %s never went idle", id)
}

// ---- which files a session reads, per line (muster #824) -----------------------

// instructionLayout is one project: the files it holds and the folder a session
// works in. Each file carries a marker of its own.
type instructionLayout struct {
	name  string
	git   bool
	files map[string]string // path under the project's parent folder to contents
	link  bool              // repo/sub/AGENTS.md links to a file outside the project
}

// The session works in repo/sub/inner. "above" is over the git root.
var instructionLayouts = []instructionLayout{
	{name: "every name side by side", git: true, link: true, files: map[string]string{
		"AGENTS.md":                        "MARK-ABOVE",
		"repo/AGENTS.md":                   "MARK-ROOT",
		"repo/sub/inner/AGENTS.md":         "MARK-CWD\n\n@imported.md\n",
		"repo/sub/inner/imported.md":       "MARK-IMPORT",
		"repo/sub/inner/CLAUDE.md":         "MARK-CLAUDE",
		"repo/sub/inner/CONTEXT.md":        "MARK-CONTEXT",
		"repo/sub/inner/deeper/AGENTS.md":  "MARK-BELOW",
		"repo/sub/inner/deeper/f.txt":      "hello",
		"repo/sub/inner/.claude/CLAUDE.md": "MARK-DOTCLAUDE",
	}},
	{name: "CLAUDE.md alone", git: true, files: map[string]string{
		"repo/CLAUDE.md":           "MARK-CLAUDEROOT",
		"repo/sub/inner/CLAUDE.md": "MARK-CLAUDE",
	}},
	{name: "CONTEXT.md alone", git: true, files: map[string]string{
		"repo/sub/inner/CONTEXT.md": "MARK-CONTEXT",
		"repo/sub/inner/CLAUDE.md":  "MARK-CLAUDE",
	}},
	{name: "CONTEXT.md under a folder that has an AGENTS.md", git: true, files: map[string]string{
		"repo/AGENTS.md":            "MARK-ROOT",
		"repo/sub/inner/CONTEXT.md": "MARK-CONTEXT",
	}},
	{name: "outside git", files: map[string]string{
		"AGENTS.md":                "MARK-ABOVE",
		"repo/sub/inner/AGENTS.md": "MARK-CWD",
	}},
	{name: "a file over 64 KiB", git: true, files: map[string]string{
		"repo/sub/inner/AGENTS.md": "MARK-CWD\n" + strings.Repeat("A line of the project's rules.\n", 3000) + "MARK-TAIL\n",
	}},
}

func (l instructionLayout) build(t *testing.T) (cwd string) {
	t.Helper()
	home, write := projectTree(t)
	repo := filepath.Join(home, "repo")
	cwd = filepath.Join(repo, "sub", "inner")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, body := range l.files {
		write(rel, body+"\n")
	}
	if l.link {
		secret := write("outside.md", "MARK-SECRET\n")
		if err := os.Symlink(secret, filepath.Join(repo, "sub", "AGENTS.md")); err != nil {
			t.Fatal(err)
		}
	}
	if l.git {
		// A real repository with a commit: the runtime asks git about it.
		for _, args := range [][]string{
			{"init", "-q"},
			{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "one"},
		} {
			cmd := exec.Command("git", append([]string{"-C", repo, "-c", "core.hooksPath=/dev/null"}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
	}
	return cwd
}

var instructionMarker = regexp.MustCompile(`MARK-[A-Z]+`)

// marksGiven is every marker the provider has been sent so far, sorted, once the
// request of the session's own turn that carries text has arrived: the one with
// the tools in it, not the title helper's.
func marksGiven(t *testing.T, rec *v2BodyRecorder, text string) []string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		rec.mu.Lock()
		arrived := false
		var all []string
		for _, b := range rec.bodies {
			arrived = arrived || (bytes.Contains(b, []byte(text)) && bytes.Contains(b, []byte(`"tools"`)))
			all = append(all, instructionMarker.FindAllString(string(b), -1)...)
		}
		n := len(rec.bodies)
		rec.mu.Unlock()
		if arrived {
			slices.Sort(all)
			return slices.Compact(all)
		}
		if time.Now().After(deadline) {
			t.Fatalf("no turn carrying %q reached the provider (%d requests seen)", text, n)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// What each supported line gives the model out of a project's instruction files,
// in a session as this driver starts it. The spec (§2.1, "What isolation does
// not do", item 3) and the package comment state these rows.
func TestIntegration_WhichProjectInstructionFilesASessionReads(t *testing.T) {
	requireOpencodeIntegration(t)
	// What reached the model, by layout: for a session that asks about its tools
	// and for a pre-approved (bypass) one.
	type row struct{ asking, approved string }
	both := func(marks string) row { return row{marks, marks} }
	for _, line := range []struct {
		name    string
		bin     func(*testing.T) string
		readArg string // the read tool's path key
		rows    map[string]row
	}{
		{name: "1.x", bin: requireV1Probe, readArg: "filePath", rows: map[string]row{
			// MARK-SECRET: a link out of the project is followed, pre-approved too.
			"every name side by side":                         both("MARK-CWD MARK-ROOT MARK-SECRET"),
			"CLAUDE.md alone":                                 both(""),
			"CONTEXT.md alone":                                both("MARK-CONTEXT"),
			"CONTEXT.md under a folder that has an AGENTS.md": both("MARK-ROOT"),
			"outside git":                                     both("MARK-ABOVE MARK-CWD"),
			"a file over 64 KiB":                              both("MARK-CWD MARK-TAIL"),
		}},
		{name: "2.x", bin: requireV2Probe, readArg: "path", rows: map[string]row{
			// The service's copies for the pre-approved session refuse that link.
			"every name side by side":                         {"MARK-CWD MARK-ROOT MARK-SECRET", "MARK-CWD MARK-ROOT"},
			"CLAUDE.md alone":                                 both(""),
			"CONTEXT.md alone":                                both(""),
			"CONTEXT.md under a folder that has an AGENTS.md": both("MARK-ROOT"),
			"outside git":                                     both("MARK-CWD"),
			"a file over 64 KiB":                              both("MARK-CWD MARK-TAIL"),
		}},
	} {
		t.Run(line.name, func(t *testing.T) {
			bin := line.bin(t)
			start := func(t *testing.T, l instructionLayout, mode string, extra map[string]string) (*Driver, fleet.Session, *v2BodyRecorder, string) {
				cwd := l.build(t)
				stub, rec := v2RecordingStub(t)
				d, _ := v2LaunchDriver(t, bin)
				env := v2StubEnv(t, stub, false)
				maps.Copy(env, extra)
				sess := mustCreate(t, d, "k-824", fleet.SessionSpec{
					Cwd: fleet.AbsolutePath(cwd), Name: "rules", Model: "stub/m",
					PermissionMode: mode, Env: env, Prompt: "USER-TEXT-ONE",
				})
				return d, sess, rec, cwd
			}
			for _, l := range instructionLayouts {
				want, ok := line.rows[l.name]
				if !ok {
					t.Fatalf("no expectation for %q", l.name)
				}
				for _, m := range []struct {
					name, want string
					mode       string
				}{
					{"asking", want.asking, ""},
					{"pre-approved", want.approved, fleet.PermissionModeBypass},
				} {
					t.Run(l.name+", "+m.name, func(t *testing.T) {
						_, _, rec, _ := start(t, l, m.mode, nil)
						if got := strings.Join(marksGiven(t, rec, "USER-TEXT-ONE"), " "); got != m.want {
							t.Errorf("the model was given %q, want %q", got, m.want)
						}
					})
				}
			}
			// A file below the working directory, after the session reads one there.
			for _, m := range []struct{ name, mode string }{{"asking", ""}, {"pre-approved", fleet.PermissionModeBypass}} {
				t.Run("a read in a subfolder, "+m.name, func(t *testing.T) {
					d, sess, rec, cwd := start(t, instructionLayouts[0], m.mode, nil)
					marksGiven(t, rec, "USER-TEXT-ONE")
					v2WaitSessionIdle(t, d, sess.ID)
					sendGo(t, d, sess.SessionRef, fmt.Sprintf(`TOOL:read {%q:%q}`, line.readArg, filepath.Join(cwd, "deeper", "f.txt")))
					deadline := time.Now().Add(60 * time.Second)
					for !rec.bodyContains("MARK-BELOW") {
						if time.Now().After(deadline) {
							t.Fatal("the subfolder's AGENTS.md never reached the model")
						}
						time.Sleep(100 * time.Millisecond)
					}
				})
			}
			// The control for the CLAUDE.md rows: the same project with the switch
			// this driver sets turned back by the create's env, which shows that the
			// rig sees the file when it is read.
			t.Run("CLAUDE.md alone, the switch turned back", func(t *testing.T) {
				_, _, rec, _ := start(t, instructionLayouts[1], "", map[string]string{"OPENCODE_DISABLE_CLAUDE_CODE": "0"})
				got := strings.Join(marksGiven(t, rec, "USER-TEXT-ONE"), " ")
				if want := "MARK-CLAUDE MARK-CLAUDEROOT"; got != want {
					t.Errorf("the model was given %q, want %q", got, want)
				}
			})
		})
	}
}
