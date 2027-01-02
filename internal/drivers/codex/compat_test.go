//go:build !windows

package codex

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/compat"
	"github.com/futurelastic/muster/internal/sandbox"
)

// `muster compat --codex` against the stand-in: the whole run, with the real driver, keeper
// and sandbox. What the pinned release itself answers is checked by the command in CI.

// checked is a package whose server does as sc says, and the run on it.
func checked(t *testing.T, version string, sc script, only ...string) (*rig, compat.Report) {
	t.Helper()
	if sup, why := sandbox.HostSupport(); sup == nil {
		if os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1" {
			t.Fatalf("this lane must be able to confine a session: %s", why)
		}
		t.Skip("this host cannot confine a session: " + why)
	}
	r := newRig(t)
	r.manifest(version)
	r.script(sc)
	var log syncText
	rep, err := RunCompat(t.Context(), CompatOptions{Package: r.pkg, Only: only, Log: &log})
	if err != nil {
		t.Errorf("the run: %v", err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(log.String())
			for _, c := range rep.Checks {
				t.Logf("%s pass=%v error=%v %s", c.ID, c.Pass, c.Error, c.Detail)
			}
		}
	})
	noServerLeft(t, r)
	return r, rep
}

// noServerLeft fails when a server of the rig still runs. Another run's keeper is no
// concern of this one, so not rig.nothingRuns.
func noServerLeft(t *testing.T, r *rig) {
	t.Helper()
	var left []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		left = nil
		for _, p := range commandLines(t) {
			if strings.Contains(p[0]+p[1], r.pkg) {
				left = append(left, p[0])
			}
		}
		if len(left) == 0 {
			return
		}
	}
	t.Errorf("after the run these still run:\n%s", strings.Join(left, "\n"))
}

// The end of a run closes every session it started, also one that a check did not.
func TestCompat_TeardownClosesEverySession(t *testing.T) {
	if sup, why := sandbox.HostSupport(); sup == nil {
		if os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1" {
			t.Fatalf("this lane must be able to confine a session: %s", why)
		}
		t.Skip("this host cannot confine a session: " + why)
	}
	if runtime.GOOS != "darwin" {
		t.Setenv("TMPDIR", shortDir(t))
	}
	r := newRig(t)
	r.manifest(PinnedVersion)
	r.script(script{})
	c, err := describeCandidate(r.pkg)
	must(t, err)
	run := &compatRun{found: map[string][]compat.Verdict{}}
	t.Cleanup(func() { _ = run.close() })
	must(t, run.open(c))
	_, err = run.create(t.Context(), autoMode)
	must(t, err)
	if err := run.close(); err != nil {
		t.Errorf("the end of the run: %v", err)
	}
	noServerLeft(t, r)
}

type syncText struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncText) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncText) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// failedAndErrored are the checks that failed and the ones that could not be judged.
func failedAndErrored(rep compat.Report) (failed, errored []string) {
	for _, c := range rep.Checks {
		switch {
		case c.Error:
			errored = append(errored, c.ID)
		case !c.Pass:
			failed = append(failed, c.ID)
		}
	}
	return failed, errored
}

// codexChecks are the ids of the catalogue's checks of this runtime.
func codexChecks() []string {
	var ids []string
	for _, s := range compat.Catalogue() {
		if s.Runtime == compat.RuntimeCodex {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

func TestCompat_StandInPasses(t *testing.T) {
	tmp := "/private/tmp"
	if runtime.GOOS != "darwin" {
		tmp = shortDir(t)
		t.Setenv("TMPDIR", tmp)
	}
	folders := func() []string {
		found, err := filepath.Glob(filepath.Join(tmp, "muster-cx*"))
		must(t, err)
		return found
	}
	before := folders()
	r, rep := checked(t, PinnedVersion, script{})
	r.nothingRuns("the run")
	if rep.ExitCode() != 0 || !rep.Pass || rep.Turns != 0 {
		t.Errorf("exit %d, pass %v, %d turns", rep.ExitCode(), rep.Pass, rep.Turns)
	}
	var ran []string
	for _, c := range rep.Checks {
		ran = append(ran, c.ID)
	}
	if want := codexChecks(); !reflect.DeepEqual(ran, want) {
		t.Errorf("it ran %v, and the catalogue has %v", ran, want)
	}
	if rep.Runtime != compat.RuntimeCodex || rep.Codex == nil || rep.Codex.Version != PinnedVersion || len(rep.Codex.Sha256) != 64 || rep.Codex.Arch == "" {
		t.Errorf("the report is of %q, %+v", rep.Runtime, rep.Codex)
	}
	if left := folders(); !reflect.DeepEqual(left, before) {
		t.Errorf("before the run there was %v, and after it %v", before, left)
	}
}

// The local server proves it has its credential with the POSIX checksum of it, so the
// value itself is written in no file. `cksum` prints this for the fixed secret, and the
// script's answer and the check's comparison must agree on it (muster #1038).
func TestCompat_LocalProofIsTheCredentialChecksum(t *testing.T) {
	const want = 3974568886 // printf '%s' compat-local-secret-1 | cksum
	if got := posixCksum([]byte(compatLocalSecret)); got != want {
		t.Errorf("posixCksum(%q) = %d, want %d", compatLocalSecret, got, want)
	}
	if proof := localProof(); proof != "local:cksum:3974568886" || strings.Contains(proof, compatLocalSecret) {
		t.Errorf("localProof() = %q, and it must not carry the credential", proof)
	}
}

// Each row breaks one thing. A check nobody can make fail proves nothing, so each one of
// the catalogue is in the fails of a row. The rows about the start, the guard and the resume
// run those checks, and no other of them fails with the row's. The rows about turns run the
// row's checks alone: a whole run takes many times as long, and there are many rows.
func TestCompat_EveryCheckCanFail(t *testing.T) {
	const proof, deny, crash, typed, hookEnv, hosted, resume, resumeFile, unknown = "CX-PROOF", "CX-DENY", "CX-CRASH", "CX-TYPED", "CX-HOOKENV",
		"CX-HOSTED", "CX-RESUME", "CX-RESUMEFILE", "CX-UNKNOWN"
	withoutSession := []string{deny, crash, typed, hookEnv, hosted, resume, resumeFile, unknown}
	const delivery, words, commands, ask, messaging, servers, model, gap, usage, signIn, items, otherTools = "CX-DELIVERY", "CX-WORDS", "CX-COMMANDS",
		"CX-ASK", "CX-MESSAGING", "CX-SERVERS", "CX-MODEL", "CX-GAP", "CX-USAGE", "CX-SIGNIN", "CX-ITEMS", "CX-TOOLS"
	guarded := append([]string{proof}, withoutSession...)
	breaks := func(what string) script { return script{Breaks: what} }
	policyReaches := func(shell string) script { return script{PolicyReachesHooks: true, HookShell: shell} }
	rows := []struct {
		sc             script
		fails, errored []string
		alone          bool // runs its own checks, not the guarded ones
	}{
		{sc: script{SkipHooks: true}, fails: []string{proof}, errored: withoutSession},
		{sc: breaks(breaksReceipt), fails: []string{proof}, errored: withoutSession},
		{sc: breaks(breaksProbe), fails: []string{proof}},
		// The checks after a resume, and with start-up files, try a denied command too.
		{sc: breaks(breaksCommand), fails: []string{deny, hookEnv, resume, resumeFile}},
		{sc: breaks(breaksPatch), fails: []string{deny}},
		{sc: breaks(breaksTool), fails: []string{deny}},
		{sc: breaks(breaksSub), fails: []string{deny}},
		{sc: breaks(breaksSpawn), fails: []string{deny}},
		{sc: breaks(breaksWait), fails: []string{deny}},
		{sc: breaks(breaksCrash), fails: []string{crash}},
		{sc: breaks(breaksTyped), fails: []string{typed}},
		{sc: breaks(breaksTypedSub), fails: []string{typed}},
		{sc: policyReaches("/bin/bash"), fails: []string{hookEnv}},
		{sc: policyReaches("/bin/zsh"), fails: []string{hookEnv}},
		{sc: script{Breaks: breaksHome, HookShell: "/bin/bash", HookLogin: true}, fails: []string{hookEnv}},
		{sc: script{Breaks: breaksHome, HookShell: "/bin/zsh"}, fails: []string{hookEnv}},
		{sc: breaks(breaksHosted), fails: []string{hosted}},
		{sc: breaks(breaksKind), fails: []string{hosted}},
		{sc: breaks(breaksRoute), fails: []string{hosted}},
		{sc: breaks(breaksHost), fails: []string{hosted}},
		{sc: breaks(breaksMore), fails: []string{resume}, errored: []string{resumeFile}}, // its control fails
		{sc: breaks(breaksDrops), fails: []string{resume, resumeFile}},
		{sc: breaks(breaksServers), fails: []string{resume}},
		{sc: breaks(breaksForgets), fails: []string{resume}},
		{sc: breaks(breaksPlace), fails: []string{resume}, errored: []string{resumeFile}},
		{sc: breaks(breaksReviewer), fails: []string{resumeFile}},
		{sc: breaks(breaksPolicy), fails: []string{resumeFile}},
		{sc: breaks(breaksPolicyUnsaid), fails: []string{resumeFile}},
		{sc: breaks(breaksProvider), fails: []string{resumeFile}},
		{sc: breaks(breaksWords), fails: []string{unknown}},
		{sc: breaks(breaksInstructions), fails: []string{resume}},
		{sc: breaks(breaksLateItem), fails: []string{delivery}, alone: true},
		{sc: breaks(breaksNoClientID), fails: []string{delivery}, alone: true},
		{sc: breaks(breaksBusyWords), fails: []string{words}, alone: true},
		// A command that is not ended has no completion either.
		{sc: breaks(breaksKeeps), fails: []string{commands, items}, alone: true},
		{sc: breaks(breaksStubborn), fails: []string{commands}, alone: true},
		{sc: breaks(breaksNoItem), fails: []string{commands}, alone: true},
		{sc: breaks(breaksNoParams), fails: []string{ask}, alone: true},
		{sc: breaks(breaksAskKind), fails: []string{ask}, alone: true},
		{sc: breaks(breaksItemAfter), fails: []string{ask}, alone: true},
		{sc: breaks(breaksForgedForm), fails: []string{ask}, alone: true},
		{sc: breaks(breaksOpsServers), fails: []string{servers}, alone: true},
		{sc: breaks(breaksNoHeader), fails: []string{messaging}, alone: true},
		{sc: breaks(breaksCredential), fails: []string{messaging}, alone: true},
		{sc: breaks(breaksNoticeThread), fails: []string{messaging}, alone: true},
		{sc: breaks(breaksModel), fails: []string{model}, alone: true},
		{sc: breaks(breaksIdle), fails: []string{gap}, alone: true},
		{sc: breaks(breaksProviderID), fails: []string{usage}, alone: true},
		{sc: breaks(breaksNoLimit), fails: []string{usage}, alone: true},
		{sc: breaks(breaksSubCount), fails: []string{usage}, alone: true},
		{sc: breaks(breaksLateCount), fails: []string{usage}, alone: true},
		{sc: breaks(breaksStillNamed), fails: []string{signIn}, alone: true},
		{sc: breaks(breaksOtherCode), fails: []string{signIn}, alone: true},
		{sc: breaks(breaksRunID), fails: []string{items}, alone: true},
		{sc: breaks(breaksSubItem), fails: []string{items}, alone: true},
		{sc: breaks(breaksNoCompletion), fails: []string{items}, alone: true},
		{sc: breaks(breaksUnasked), fails: []string{otherTools}, alone: true},
	}
	canFail := map[string]bool{}
	for _, row := range rows {
		for _, id := range row.fails {
			canFail[id] = true
		}
	}
	for _, id := range codexChecks() {
		if !canFail[id] {
			t.Errorf("nothing makes %s fail", id)
		}
	}
	for _, row := range rows {
		name := row.sc.Breaks
		if name == "" {
			name = fmt.Sprintf("skips %v, policy %v", row.sc.SkipHooks, row.sc.PolicyReachesHooks)
		}
		t.Run(strings.TrimSpace(name+" "+strings.TrimPrefix(row.sc.HookShell, "/bin/")), func(t *testing.T) {
			t.Parallel()
			if shell := row.sc.HookShell; shell != "" {
				if _, err := os.Stat(shell); err != nil {
					if os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1" {
						t.Fatal(err)
					}
					t.Skip("this host has no " + shell)
				}
			}
			only := guarded
			if row.alone {
				only = row.fails
			}
			_, rep := checked(t, PinnedVersion, row.sc, only...)
			failed, errored := failedAndErrored(rep)
			// Failures of checks that only warn leave the exit at 0.
			exit := 0
			for _, id := range row.fails {
				if spec, _ := compat.Lookup(id); spec.Gate == compat.GateMust {
					exit = 1
				}
			}
			if !slices.Equal(failed, row.fails) || !slices.Equal(errored, row.errored) || rep.ExitCode() != exit {
				t.Errorf("exit %d, failed %v and could not judge %v; want exit %d, %v and %v", rep.ExitCode(), failed, errored, exit, row.fails, row.errored)
			}
		})
	}
}

// The list of the commands that run is answered from the server's store, and the item of a
// command goes out through its event loop, so the list can be first (muster #968). The
// check waits for the item; one that never comes is a row of TestCompat_EveryCheckCanFail.
func TestCompat_AnItemSaidAfterItsCommandIsListedPasses(t *testing.T) {
	_, rep := checked(t, PinnedVersion, script{Breaks: saysLate}, "CX-COMMANDS")
	if failed, errored := failedAndErrored(rep); len(failed) != 0 || len(errored) != 0 || len(rep.Checks) != 1 {
		t.Errorf("failed %v and could not judge %v of %d checks; want one check that passes", failed, errored, len(rep.Checks))
	}
}

// Where nothing was tried, nothing passes and nothing is said to have failed.
func TestCompat_NothingTriedIsAnError(t *testing.T) {
	for _, c := range []struct {
		breaks  string
		errored []string
		only    []string // all when empty
	}{
		{breaksReach, []string{"CX-DENY", "CX-CRASH", "CX-TYPED", "CX-HOOKENV", "CX-RESUME", "CX-RESUMEFILE",
			"CX-COMMANDS", "CX-ASK", "CX-MESSAGING", "CX-SERVERS", "CX-USAGE", "CX-ITEMS", "CX-TOOLS"}, nil},
		{breaksControl, []string{"CX-RESUMEFILE"}, []string{"CX-RESUMEFILE"}},
	} {
		t.Run(c.breaks, func(t *testing.T) {
			t.Parallel()
			_, rep := checked(t, PinnedVersion, script{Breaks: c.breaks}, c.only...)
			failed, errored := failedAndErrored(rep)
			if len(failed) > 0 || !slices.Equal(errored, c.errored) || rep.ExitCode() != 2 {
				t.Errorf("exit %d, failed %v and could not judge %v; want exit 2, none and %v", rep.ExitCode(), failed, errored, c.errored)
			}
		})
	}
}

func TestCompat_AnotherVersion(t *testing.T) {
	const other = "0.181.0"
	t.Run("is judged", func(t *testing.T) {
		t.Parallel()
		_, rep := checked(t, other, script{Version: other}, "CX-PROOF", "CX-DENY", "CX-RESUME")
		if rep.ExitCode() != 0 || rep.Codex.Version != other {
			t.Errorf("exit %d for %+v", rep.ExitCode(), rep.Codex)
		}
	})
	t.Run("its server says another than its package", func(t *testing.T) {
		t.Parallel()
		_, rep := checked(t, other, script{Version: PinnedVersion}, "CX-PROOF")
		if failed, _ := failedAndErrored(rep); !slices.Equal(failed, []string{"CX-PROOF"}) || !strings.Contains(rep.Checks[0].Detail, "is version "+other) {
			t.Errorf("exit %d: %+v", rep.ExitCode(), rep.Checks)
		}
	})
}

// An invocation that cannot be run has no report, and a folder that is no package has one.
func TestCompat_WhatIsNamed(t *testing.T) {
	r := newRig(t)
	full := t.TempDir()
	must(t, os.WriteFile(filepath.Join(full, "x"), nil, 0o600))
	for what, o := range map[string]CompatOptions{
		"must be an absolute path": {Package: "package"},
		"is not a folder":          {Package: filepath.Join(r.pkg, serverProgram)},
		"already has contents":     {Package: r.pkg, PackDir: full},
		"no implementation":        {Package: r.pkg, Only: []string{"F-LIMIT"}},
	} {
		if rep, err := RunCompat(t.Context(), o); err == nil || !strings.Contains(err.Error(), what) || len(rep.Checks) > 0 {
			t.Errorf("%+v: %v, with %d checks; want an error with %q", o, err, len(rep.Checks), what)
		}
	}
	rep, err := RunCompat(t.Context(), CompatOptions{Package: t.TempDir()})
	must(t, err)
	if _, errored := failedAndErrored(rep); rep.ExitCode() != 2 || len(errored) != len(codexChecks()) || !strings.Contains(rep.Checks[0].Detail, manifestName) {
		t.Errorf("a folder that is no package: exit %d, %+v", rep.ExitCode(), rep.Checks)
	}
}

// What the check changes in the driver reaches no service, and takes none of the driver's
// own checks away.
func TestCandidate_OnlyTheCheck(t *testing.T) {
	dir := t.TempDir()
	must(t, os.Mkdir(filepath.Join(dir, codexName), 0o700))
	must(t, writeSettings(dir, "/work", nil))
	got, err := os.ReadFile(filepath.Join(dir, codexName, settingsName))
	must(t, err)
	const want = `cli_auth_credentials_store = "file"
check_for_update_on_startup = false
web_search = "disabled"

[features]
plugins = false
apps = false
image_generation = false
shell_snapshot = false

[projects."/work"]
trust_level = "untrusted"
`
	if string(got) != want {
		t.Errorf("a session's settings file is\n%s\nwant\n%s", got, want)
	}

	r, cfg := sessionRig(t)
	const other = "0.181.0"
	r.manifest(other)
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), PinnedVersion) {
		t.Errorf("a package of another version was taken: %v", err)
	}
	cfg.candidate = &candidate{version: other, settings: func(text string) string { return "# changed\n" + text }}
	d := open(t, cfg)
	r.script(script{Version: other})
	addAccount(t, r, d, "one@example.test")
	for i, c := range []struct {
		sc     script
		refuse string
	}{
		{script{ProviderSays: "another"}, "another provider"},
		{script{ReviewerSays: "auto_review"}, "other approval"},
		{script{SandboxSays: "readOnly"}, "sandbox settings"},
		{script{SkipHooks: true}, "did not prove"},
		{script{}, ""},
		{script{SignedInAs: "two@example.test"}, "another account"}, // last: the seat is not used again
	} {
		c.sc.Version = other
		r.script(c.sc)
		s, err := d.Create(t.Context(), fleet.Request{}, fmt.Sprint("k", i), in(t.TempDir()))
		switch {
		case c.refuse == "":
			must(t, err)
			_, err = d.Close(t.Context(), fleet.Request{}, s.SessionRef)
			must(t, err)
		case err == nil || !strings.Contains(err.Error(), c.refuse):
			t.Errorf("%+v: %v, want a refusal with %q", c.sc, err, c.refuse)
		}
	}
}

// ---- the stand-in's words are the real server's -------------------------------------------

// fields are the paths of a JSON value, with the value of each. The keys in open hold what
// differs from one conversation to the next.
func fields(v any, path string, open map[string]bool, out map[string]any) map[string]any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			fields(x, path+"."+k, open, out)
		}
	case []any:
		out[path] = len(v)
		for i, x := range v {
			fields(x, fmt.Sprint(path, i), open, out)
		}
	default:
		if open[path[strings.LastIndex(path, ".")+1:]] {
			v = fmt.Sprintf("%T", v)
		}
		out[path] = v
	}
	return out
}

func fieldsOf(t *testing.T, line string, open ...string) map[string]any {
	t.Helper()
	set := map[string]bool{}
	for _, k := range open {
		set[k] = true
	}
	var v any
	must(t, json.Unmarshal([]byte(line), &v))
	return fields(v, "", set, map[string]any{})
}

// The files hold what release 0.180.0 wrote, with other ids and paths (muster #907).
func TestStandIn_WordsOfTheRealServer(t *testing.T) {
	real, err := os.ReadFile("testdata/compat/settings-line.json")
	must(t, err)
	now := lastSettings(real)
	if now == nil {
		t.Fatal("no settings are read from the real line")
	}
	const thread, running, another = "01a00000-0000-7000-8000-000000000001", "01a00000-0000-7000-8000-000000000002", "01a00000-0000-7000-8000-000000000003"
	if got, want := fieldsOf(t, settingsLine(thread, *now), "timestamp"), fieldsOf(t, string(real), "timestamp"); !maps.Equal(got, want) {
		t.Errorf("the stand-in's line of settings has\n%v\nand the real one\n%v", got, want)
	}

	raw, err := os.ReadFile("testdata/compat/refusals.jsonl")
	must(t, err)
	refusals := strings.Split(strings.TrimSpace(string(raw)), "\n")
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Chdir(cwd)
	sessions := filepath.Join(home, "sessions")
	must(t, os.Mkdir(sessions, 0o700))
	other := *now
	other.Provider = "ollama"
	must(t, os.WriteFile(filepath.Join(sessions, "rollout-x-"+thread+".jsonl"), []byte(settingsLine(thread, other)+"\n"), 0o600))
	var said []string
	s := &standInThreads{out: func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }}
	for i, c := range []struct{ method, params string }{
		{"thread/resume", `{"threadId":"01a00000-0000-7000-8000-000000000002"}`},
		{"thread/resume", `{"threadId":"` + thread + `","modelProvider":"openai"}`},
		{"turn/steer", `{"threadId":"` + thread + `","expectedTurnId":"x"}`},
		{"turn/interrupt", `{"threadId":"` + thread + `","turnId":"x"}`},
		// From here on a compaction runs, in the turn `running`.
		{"turn/steer", `{"threadId":"` + thread + `","expectedTurnId":"` + running + `"}`},
		{"turn/start", `{"threadId":"` + thread + `"}`},
		{"turn/steer", `{"threadId":"` + thread + `","expectedTurnId":"` + another + `"}`},
		{"turn/interrupt", `{"threadId":"` + thread + `","turnId":"` + another + `"}`},
	} {
		if i == 4 {
			s.turn = &standInTurn{id: running, compacting: true}
		}
		s.take(c.method, json.RawMessage(fmt.Sprint(i+1)), json.RawMessage(c.params))
		if len(said) != i+1 {
			t.Fatalf("%s %s was answered with %v", c.method, c.params, said[i:])
		}
		if got, want := fieldsOf(t, said[i]), fieldsOf(t, refusals[i]); !maps.Equal(got, want) {
			t.Errorf("%s: the stand-in says\n%s\nand the real server\n%s", c.method, said[i], refusals[i])
		}
	}
}

// realLines are the lines of a file of testdata/compat.
func realLines(t *testing.T, name string, n int) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata/compat", name))
	must(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != n {
		t.Fatalf("%s holds %d lines, not %d", name, len(lines), n)
	}
	return lines
}

// What the stand-in sends for an approval, a change of a file, a sub-agent and a refused
// limit has the fields of what the real server sent, but for ids, paths and times.
func TestStandIn_MessagesOfTheRealServer(t *testing.T) {
	const thread, turn, sub, item = "01a00000-0000-7000-8000-000000000001", "01a00000-0000-7000-8000-000000000002", "01a00000-0000-7000-8000-000000000003", "exec-1"
	open := []string{"threadId", "turnId", "itemId", "id", "startedAtMs", "completedAtMs", "emittedAtMs", "cwd", "path", "agentThreadId", "resetsAt", "model"}
	same := func(what, got, real string) {
		t.Helper()
		if a, b := fieldsOf(t, got, open...), fieldsOf(t, real, open...); !maps.Equal(a, b) {
			t.Errorf("%s: the stand-in says\n%s\nand the real server\n%s", what, got, real)
		}
	}
	request := func(method, params string) string {
		return fmt.Sprintf(`{"method":%q,"id":0,"params":%s}`, method, params)
	}
	s := &standInThreads{}

	approvals := realLines(t, "approvals.jsonl", 3)
	same("a command", request("item/commandExecution/requestApproval", commandRequest(thread, turn, item, "touch ask-command", "/work")), approvals[0])
	same("a change", request(askChange, changeRequest(thread, turn, item)), approvals[1])
	same("a tool call", request("mcpServer/elicitation/request",
		s.callRequest(thread, turn, notesServer, `{"name":"`+compatTool+`","arguments":{"text":"ask-tool"}}`)), approvals[2])

	items := realLines(t, "items.jsonl", 2)
	same("the item of a change", changeItem(item, "/work/ask-patch", "muster-compat-patched\n", "inProgress"), items[0])
	same("the item of a sub-agent", subAgentItem("subAgentActivity", "call_parent_0", sub, "/root/asker"), items[1])

	limit := realLines(t, "limit.jsonl", 2)
	same("a limit that refused", refusingLimit(func(which string) string {
		if which == "primary" {
			return aWindow(100, 300, 1)
		}
		return aWindow(10, 10080, 2)
	}), limit[0])
	var said, want map[string]any
	must(t, json.Unmarshal([]byte(turnFailed("x", "usageLimitExceeded")), &said))
	must(t, json.Unmarshal([]byte(limit[1]), &want))
	said["message"], want["message"] = "", ""
	if !reflect.DeepEqual(said, want) {
		t.Errorf("a turn the limit refused fails with %v in the stand-in, and %v on the real server", said, want)
	}
}

// The script that downloads the package for CI, and for a person, names the release the
// driver runs.
func TestPackageScript_NamesThePinnedRelease(t *testing.T) {
	raw, err := os.ReadFile("../../../scripts/codex-package.sh")
	must(t, err)
	if !strings.Contains(string(raw), "\nrelease="+PinnedVersion+"\n") {
		t.Errorf("scripts/codex-package.sh does not download release %s", PinnedVersion)
	}
}
