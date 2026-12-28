package accountfolder

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Synthetic identifiers, shaped like the real ones.
const (
	firstEmail = "first.person@example.test"
	firstUUID  = "11111111-2222-3333-4444-555555555555"
	firstOrg   = "66666666-7777-8888-9999-000000000000"
	firstUser  = "abcdef0123456789abcdef0123456789"
)

type env struct {
	t     *testing.T
	base  string
	cfg   string // default configuration folder
	state string // default state file
	root  string // account folders
	f     *Folders
}

func newEnv(t *testing.T) *env {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}
	base := t.TempDir()
	if r, err := filepath.EvalSymlinks(base); err == nil {
		base = r
	}
	e := &env{t: t, base: base,
		cfg:   filepath.Join(base, "home", ".claude"),
		state: filepath.Join(base, "home", ".claude.json"),
		root:  filepath.Join(base, "state", "accounts"),
	}
	e.write(filepath.Join(e.cfg, ".credentials.json"), `{"token":"first-secret"}`)
	e.write(filepath.Join(e.cfg, "settings.json"), `{}`)
	e.write(filepath.Join(e.cfg, "CLAUDE.md"), "see @AGENTS.md and @docs/rules.md.\n"+
		"`@quoted.md`\n```\n@fenced.md\n```\n@.credentials.json @cache/x.md @~/elsewhere.md @../up.md\n")
	e.write(filepath.Join(e.cfg, "AGENTS.md"), "@nested.md")
	for _, n := range []string{"nested.md", "docs/rules.md", "quoted.md", "fenced.md", "cache/x.md"} {
		e.write(filepath.Join(e.cfg, n), "text")
	}
	e.write(filepath.Join(e.cfg, "agents", "a.md"), "agent")
	e.write(e.state, `{
		"hasCompletedOnboarding": true, "theme": "dark", "userID": "`+firstUser+`",
		"oauthAccount": {"accountUuid": "`+firstUUID+`", "emailAddress": "`+firstEmail+`", "organizationUuid": "`+firstOrg+`"},
		"cachedUsageUtilization": {"pct": 96}, "passesEligibilityCache": {"`+firstOrg+`": true},
		"someLabel": "workspace of `+firstEmail+`",
		"mcpServers": {"tools": {"command": "run"}},
		"projects": {"/work/a": {"hasTrustDialogAccepted": true, "note": "`+firstUUID+`"}}
	}`)
	e.f = New(Options{
		Root: e.root, ConfigDir: e.cfg, StateFile: e.state,
		ProjectsDir: filepath.Join(e.cfg, "projects"), SessionsDir: filepath.Join(e.cfg, "sessions"),
	})
	return e
}

func (e *env) write(path, body string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) read(path string) string {
	e.t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e *env) prepare(name string) string {
	e.t.Helper()
	dir := filepath.Join(e.root, name)
	if _, err := e.f.Prepare(dir); err != nil {
		e.t.Fatalf("Prepare(%s): %v", name, err)
	}
	return dir
}

func (e *env) stateOf(path string) map[string]any {
	e.t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(e.read(path)), &m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

func project(m map[string]any, dir string) map[string]any {
	p, _ := m["projects"].(map[string]any)
	out, _ := p[dir].(map[string]any)
	return out
}

func TestFolderTakesOnlyADirectChildOfTheRoot(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		dir     string
		ok, bad bool
	}{
		{filepath.Join(e.root, "work"), true, false},
		{filepath.Join(e.root, "work") + "/", true, false},
		{e.cfg, false, false},
		{"", false, false},
		{"relative/dir", false, false},
		{e.root, false, true},
		{filepath.Join(e.root, "work", "deeper"), false, true},
		{filepath.Join(e.root, ".hidden"), false, true},
		{filepath.Join(e.root, "bad name"), false, true},
	} {
		_, ok, err := e.f.Folder(c.dir)
		if ok != c.ok || (err != nil) != c.bad {
			t.Errorf("Folder(%q) = ok %v, err %v; want ok %v, error %v", c.dir, ok, err, c.ok, c.bad)
		}
	}
	var none *Folders
	if _, ok, err := none.Folder(e.root); ok || err != nil {
		t.Errorf("a nil Folders claimed a directory: %v %v", ok, err)
	}
}

func TestPrepareLinksTheSharedEntriesAndNeverTheSignIn(t *testing.T) {
	e := newEnv(t)
	before := e.read(filepath.Join(e.cfg, ".credentials.json"))
	dir := e.prepare("work")

	for _, n := range []string{"projects", "sessions", "settings.json", "CLAUDE.md", "agents", "AGENTS.md", "nested.md", "docs"} {
		got, err := os.Readlink(filepath.Join(dir, n))
		if err != nil || got != filepath.Join(e.cfg, n) {
			t.Errorf("%s: link = %q, %v; want the default folder's", n, got, err)
		}
	}
	// A shared directory the default folder lacked is made there and linked.
	if got, err := os.Readlink(filepath.Join(dir, "plugins")); err != nil || got != filepath.Join(e.cfg, "plugins") {
		t.Errorf("plugins: link = %q, %v", got, err)
	}
	// Not imported (code, private, outside), not present, and never the sign-in.
	for _, n := range []string{".credentials.json", "quoted.md", "fenced.md", "cache", "settings.local.json"} {
		if _, err := os.Lstat(filepath.Join(dir, n)); !os.IsNotExist(err) {
			t.Errorf("%s is in the account folder (%v)", n, err)
		}
	}
	if got := e.read(filepath.Join(e.cfg, ".credentials.json")); got != before {
		t.Error("the default sign-in changed")
	}
	// Repeating is harmless.
	e.prepare("work")
}

func TestPrepareCopiesTheStateWithoutTheFirstAccountsIdentity(t *testing.T) {
	e := newEnv(t)
	before := e.read(e.state)
	dir := e.prepare("work")
	copied := e.read(filepath.Join(dir, ".claude.json"))
	for _, id := range []string{firstEmail, firstUUID, firstOrg, firstUser, "cachedUsageUtilization", "passesEligibilityCache", "oauthAccount"} {
		if strings.Contains(copied, id) {
			t.Errorf("the copy still carries %q: %s", id, copied)
		}
	}
	m := e.stateOf(filepath.Join(dir, ".claude.json"))
	if m["hasCompletedOnboarding"] != true || m["theme"] != "dark" || m["mcpServers"] == nil {
		t.Errorf("the copy lost what a person had answered or configured: %s", copied)
	}
	if project(m, "/work/a")["hasTrustDialogAccepted"] != true {
		t.Errorf("folder trust was not copied: %s", copied)
	}
	if e.read(e.state) != before {
		t.Error("Prepare wrote the default state file")
	}
	// A state file the folder already has is never replaced.
	e.write(filepath.Join(dir, ".claude.json"), `{"mine":true}`)
	e.prepare("work")
	if got := e.read(filepath.Join(dir, ".claude.json")); got != `{"mine":true}` {
		t.Errorf("state file was replaced: %s", got)
	}
}

func TestPrepareRefusesWhatWouldSplitOrShareASignIn(t *testing.T) {
	e := newEnv(t)

	own := filepath.Join(e.root, "own")
	e.write(filepath.Join(own, "projects", "x", "t.jsonl"), "{}")
	if _, err := e.f.Prepare(own); err == nil || !strings.Contains(err.Error(), "projects") {
		t.Errorf("own non-empty projects: err = %v", err)
	}

	linked := filepath.Join(e.root, "linked")
	if err := os.MkdirAll(linked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.cfg, ".credentials.json"), filepath.Join(linked, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.Prepare(linked); err == nil || !strings.Contains(err.Error(), "sign-in") {
		t.Errorf("linked sign-in: err = %v", err)
	}

	asLink := filepath.Join(e.root, "aslink")
	if err := os.Symlink(e.cfg, asLink); err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.Prepare(asLink); err == nil {
		t.Error("a folder that is a link was prepared")
	}
}

func TestPrepareKeepsARealConfigurationEntryAndReplacesAnEmptyDirectory(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.root, "work")
	e.write(filepath.Join(dir, "settings.json"), `{"own":1}`)
	if err := os.MkdirAll(filepath.Join(dir, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	rep, err := e.f.Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rep.Unshared, ",") != "settings.json" || e.read(filepath.Join(dir, "settings.json")) != `{"own":1}` {
		t.Errorf("unshared = %v", rep.Unshared)
	}
	if _, err := os.Readlink(filepath.Join(dir, "projects")); err != nil {
		t.Errorf("an empty projects directory was not replaced by the link: %v", err)
	}
}

func TestForbiddenKeepsASessionToItsOwnFolder(t *testing.T) {
	e := newEnv(t)
	a, b := e.prepare("a"), e.prepare("b")
	for _, c := range []struct {
		path, own string
		forbidden bool
	}{
		{e.root, "", true},
		{filepath.Dir(e.root), a, true},
		{a, "", true},
		{filepath.Join(b, ".credentials.json"), a, true},
		{filepath.Join(a, ".credentials.json"), a, false},
		{a, a, false},
		{e.cfg, a, false},
	} {
		if got := e.f.Forbidden(c.path, c.own) != ""; got != c.forbidden {
			t.Errorf("Forbidden(%q, own %q) = %v, want %v", c.path, c.own, got, c.forbidden)
		}
	}
}

func TestSyncCarriesAnswersBothWaysAndNothingElse(t *testing.T) {
	e := newEnv(t)
	a, b := e.prepare("a"), e.prepare("b")
	aState, bState := filepath.Join(a, ".claude.json"), filepath.Join(b, ".claude.json")

	// Answered under account a: a trusted folder, a one-time question, a tool
	// server approval. a also has its own identity now.
	e.write(aState, `{"oauthAccount":{"accountUuid":"aaaaaaaa-0000"},"cachedX":1,"hasCompletedClaudeInChromeOnboarding":true,
		"hasAvailableSubscription":true,"numStartups":7,
		"projects":{"/work/new":{"hasTrustDialogAccepted":true,"enabledMcpjsonServers":["db"],"lastCost":3}}}`)
	// Answered under the default account after b was made.
	e.write(e.state, `{"hasAcknowledgedCostThreshold":true,"oauthAccount":{"accountUuid":"`+firstUUID+`"},
		"mcpServers":{"later":{"command":"x"}},
		"customApiKeyResponses":{"approved":["key-one"],"rejected":["key-two"]},
		"projects":{"/work/later":{"hasTrustDialogAccepted":true},
			"/work/no":{"hasClaudeMdExternalIncludesWarningShown":true,"hasClaudeMdExternalIncludesApproved":false},
			"/work/mcp":{"disabledMcpjsonServers":["db"]}}}`)
	// b holds a different answer for the same things.
	e.write(bState, `{"customApiKeyResponses":{"approved":["key-two"],"rejected":[]},"projects":{"/work/no":{"hasClaudeMdExternalIncludesWarningShown":true,"hasClaudeMdExternalIncludesApproved":true},
		"/work/mcp":{"enabledMcpjsonServers":["db"]}}}`)

	if _, err := e.f.Sync(); err != nil {
		t.Fatal(err)
	}
	def, am, bm := e.stateOf(e.state), e.stateOf(aState), e.stateOf(bState)
	for name, m := range map[string]map[string]any{"default": def, "a": am, "b": bm} {
		if project(m, "/work/new")["hasTrustDialogAccepted"] != true || project(m, "/work/later")["hasTrustDialogAccepted"] != true {
			t.Errorf("%s: folder trust did not travel: %v", name, m["projects"])
		}
		if m["hasCompletedClaudeInChromeOnboarding"] != true || m["hasAcknowledgedCostThreshold"] != true {
			t.Errorf("%s: a one-time answer did not travel: %v", name, m)
		}
	}
	// Identity, account caches, counters and per-run numbers stay where they are.
	if _, ok := def["cachedX"]; ok {
		t.Error("an account cache reached the default file")
	}
	if def["hasAvailableSubscription"] != nil || def["numStartups"] != nil || project(def, "/work/new")["lastCost"] != nil {
		t.Errorf("more than answers reached the default file: %v", def)
	}
	if strings.Contains(e.read(bState), "aaaaaaaa-0000") || strings.Contains(e.read(aState), firstUUID) {
		t.Error("an identity crossed accounts")
	}
	// A "no" stays a no.
	if project(def, "/work/no")["hasClaudeMdExternalIncludesApproved"] != false {
		t.Errorf("a declined import was approved: %v", project(def, "/work/no"))
	}
	if got := project(def, "/work/mcp")["enabledMcpjsonServers"]; got != nil {
		t.Errorf("a server disabled here was enabled: %v", got)
	}
	if got := project(bm, "/work/mcp")["disabledMcpjsonServers"]; got != nil {
		t.Errorf("a server enabled here was disabled: %v", got)
	}
	// An API key answered under one account is answered under the others, and a
	// "no" given in a file is not turned into a "yes" there.
	for name, m := range map[string]map[string]any{"default": def, "a": am, "b": bm} {
		keys, _ := m["customApiKeyResponses"].(map[string]any)
		use, not := fmt.Sprint(keys["approved"]), fmt.Sprint(keys["rejected"])
		if !strings.Contains(use, "key-one") {
			t.Errorf("%s: the approved key did not travel: %v", name, keys)
		}
		if name == "default" && (strings.Contains(use, "key-two") || !strings.Contains(not, "key-two")) {
			t.Errorf("%s: a declined key was approved: %v", name, keys)
		}
		if name == "b" && strings.Contains(not, "key-two") {
			t.Errorf("%s: an approved key was declined: %v", name, keys)
		}
	}
	// The user's tool servers follow the default file only.
	if bm["mcpServers"].(map[string]any)["later"] == nil {
		t.Errorf("a server added under the default account is missing: %v", bm["mcpServers"])
	}
	// Nothing changed: the next pass writes nothing.
	res, err := e.f.Sync()
	if err != nil || res.Files != 0 {
		t.Errorf("second pass = %+v, %v", res, err)
	}
}

func TestSyncAbandonsAFileThatChangedUnderIt(t *testing.T) {
	e := newEnv(t)
	a := e.prepare("a")
	aState := filepath.Join(a, ".claude.json")
	e.write(aState, `{"hasSeenTasksHint":true}`)
	e.f.afterRead = func() {
		e.f.afterRead = nil
		e.write(e.state, `{"written":"meanwhile"}`)
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(e.state, later, later); err != nil {
			t.Fatal(err)
		}
	}
	res, err := e.f.Sync()
	if err != nil || res.LostRace != 1 {
		t.Fatalf("Sync = %+v, %v; want one lost race", res, err)
	}
	if e.read(e.state) != `{"written":"meanwhile"}` {
		t.Errorf("the newer write was lost: %s", e.read(e.state))
	}
	if _, err := e.f.Sync(); err != nil {
		t.Fatal(err)
	}
	if e.stateOf(e.state)["hasSeenTasksHint"] != true {
		t.Error("the next pass did not deliver the answer")
	}
}

func TestSyncWithNoAccountFolderTouchesNothing(t *testing.T) {
	e := newEnv(t)
	e.write(e.state, `not even json`)
	res, err := e.f.Sync()
	if err != nil || res != (SyncResult{}) {
		t.Fatalf("Sync = %+v, %v", res, err)
	}
}

func TestForbiddenIgnoresLetterCaseWhereTheVolumeDoes(t *testing.T) {
	e := newEnv(t)
	a, other := e.prepare("a"), e.prepare("other")
	upper := filepath.Join(filepath.Dir(e.root), "ACCOUNTS", "other")
	if _, err := os.Stat(upper); err != nil {
		t.Skip("this volume tells letter cases apart")
	}
	if e.f.Forbidden(upper, a) == "" || e.f.ForbiddenWrite(upper) == "" {
		t.Errorf("%s, which is %s, was allowed", upper, other)
	}
	got, ok, err := e.f.Folder(filepath.Join(filepath.Dir(e.root), "ACCOUNTS", "OTHER"))
	if err != nil || !ok || got != other {
		t.Errorf("Folder in another case = %q, %v, %v; want %q", got, ok, err, other)
	}
}

// A state directory reached through a link, before the first account exists.
func TestForbiddenFollowsALinkedStateDirectoryBeforeAnyAccount(t *testing.T) {
	e := newEnv(t)
	real, via := filepath.Join(e.base, "real"), filepath.Join(e.base, "via")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, via); err != nil {
		t.Fatal(err)
	}
	f := New(Options{Root: filepath.Join(via, "accounts"), ConfigDir: e.cfg, StateFile: e.state,
		ProjectsDir: filepath.Join(e.cfg, "projects")})
	for _, grant := range []string{real, filepath.Join(real, "accounts", "x")} {
		if f.Forbidden(grant, "") == "" {
			t.Errorf("a grant of %s was allowed", grant)
		}
	}
	got, ok, err := f.Folder(filepath.Join(real, "accounts", "work"))
	if err != nil || !ok || got != filepath.Join(via, "accounts", "work") {
		t.Errorf("Folder by the real spelling = %q, %v, %v", got, ok, err)
	}
}

// Tool servers, secrets and all, travel only out of the default file, also when
// that one cannot be read.
func TestSyncTakesToolServersFromTheDefaultFileOnly(t *testing.T) {
	for name, breakDefault := range map[string]func(e *env){
		"present": func(*env) {},
		"missing": func(e *env) {
			if err := os.Remove(e.state); err != nil {
				e.t.Fatal(err)
			}
		},
		"damaged": func(e *env) { e.write(e.state, `{not json`) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, b := e.prepare("a"), e.prepare("b")
			e.write(filepath.Join(a, ".claude.json"),
				`{"hasSeenTasksHint":true,"mcpServers":{"own":{"env":{"KEY":"made-up-secret"}}}}`)
			breakDefault(e)
			// A damaged file is reported; the pass still serves the others.
			_, _ = e.f.Sync()
			bState := e.read(filepath.Join(b, ".claude.json"))
			if strings.Contains(bState, "made-up-secret") {
				t.Errorf("one account's tool server reached another: %s", bState)
			}
			if !strings.Contains(bState, "hasSeenTasksHint") {
				t.Errorf("the answers stopped travelling: %s", bState)
			}
			if name == "present" && strings.Contains(e.read(e.state), "made-up-secret") {
				t.Error("an account's tool server reached the default file")
			}
		})
	}
}

func TestSyncCarriesNeitherOfTwoContraryAnswers(t *testing.T) {
	e := newEnv(t)
	a, b, c := e.prepare("a"), e.prepare("b"), e.prepare("c")
	e.write(e.state, `{}`)
	e.write(filepath.Join(a, ".claude.json"), `{"customApiKeyResponses":{"approved":["k1"]},"projects":{
		"/w/list":{"enabledMcpjsonServers":["db"]},"/w/all":{"enableAllProjectMcpServers":true},
		"/w/imports":{"hasClaudeMdExternalIncludesWarningShown":true,"hasClaudeMdExternalIncludesApproved":true}}}`)
	e.write(filepath.Join(b, ".claude.json"), `{"customApiKeyResponses":{"rejected":["k1"]},"projects":{
		"/w/list":{"disabledMcpjsonServers":["db"]},"/w/all":{"disabledMcpjsonServers":["db"]},
		"/w/imports":{"hasClaudeMdExternalIncludesWarningShown":true,"hasClaudeMdExternalIncludesApproved":false}}}`)
	e.write(filepath.Join(c, ".claude.json"), `{}`)
	if _, err := e.f.Sync(); err != nil {
		t.Fatal(err)
	}
	m := e.stateOf(filepath.Join(c, ".claude.json"))
	if keys, _ := m["customApiKeyResponses"].(map[string]any); keys["approved"] != nil || keys["rejected"] != nil {
		t.Errorf("a disputed key was answered: %v", keys)
	}
	list := project(m, "/w/list")
	if list["enabledMcpjsonServers"] != nil || list["disabledMcpjsonServers"] != nil {
		t.Errorf("a disputed server was answered: %v", list)
	}
	if project(m, "/w/all")["enableAllProjectMcpServers"] != nil {
		t.Errorf("every server was enabled where one was refused: %v", project(m, "/w/all"))
	}
	if imports := project(m, "/w/imports"); imports["hasClaudeMdExternalIncludesApproved"] != nil || imports["hasClaudeMdExternalIncludesWarningShown"] != nil {
		t.Errorf("disputed imports were answered: %v", imports)
	}
}

func TestSyncCarriesTheBrowserToolsAnswer(t *testing.T) {
	const key = "claudeInChromeDefaultEnabled"
	answer := map[string]string{"yes": `{"` + key + `":true}`, "no": `{"` + key + `":false}`, "unasked": `{}`,
		"null": `{"` + key + `":null}`}
	for _, c := range []struct {
		name string
		// The default file and the account folders a, b, c, before the sync.
		def, a, b, c string
		// What each holds afterwards; nil is no answer.
		wantDef, wantA, wantB, wantC any
	}{
		{"the machine's own yes", "yes", "unasked", "no", "unasked", true, true, false, true},
		{"the machine's own no", "no", "unasked", "yes", "unasked", false, false, true, false},
		{"only folders, agreeing", "unasked", "no", "unasked", "no", false, false, false, false},
		{"only folders, differing", "unasked", "yes", "no", "unasked", nil, true, false, nil},
		{"a null is no answer", "unasked", "null", "yes", "unasked", true, nil, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			paths := []string{e.state}
			for _, name := range []string{"a", "b", "c"} {
				paths = append(paths, filepath.Join(e.prepare(name), ".claude.json"))
			}
			for i, state := range []string{c.def, c.a, c.b, c.c} {
				e.write(paths[i], answer[state])
			}
			if _, err := e.f.Sync(); err != nil {
				t.Fatal(err)
			}
			for i, want := range []any{c.wantDef, c.wantA, c.wantB, c.wantC} {
				if got := e.stateOf(paths[i])[key]; got != want {
					t.Errorf("%s holds %v, want %v", []string{"default", "a", "b", "c"}[i], got, want)
				}
			}
		})
	}
}

func TestPrepareKeepsALinkOfThePersonsOwn(t *testing.T) {
	e := newEnv(t)
	own := filepath.Join(e.base, "own-agents")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.root, "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(own, filepath.Join(dir, "agents")); err != nil {
		t.Fatal(err)
	}
	rep, err := e.f.Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Readlink(filepath.Join(dir, "agents")); got != own {
		t.Errorf("the person's link was replaced: %s", got)
	}
	if strings.Join(rep.Unshared, ",") != "agents" {
		t.Errorf("unshared = %v, want the kept link to be reported", rep.Unshared)
	}
	// Where the entry must be shared, a link elsewhere is refused.
	split := filepath.Join(e.root, "split")
	if err := os.MkdirAll(split, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(own, filepath.Join(split, "projects")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.Prepare(split); err == nil || !strings.Contains(err.Error(), "projects") {
		t.Errorf("a transcript link elsewhere: err = %v", err)
	}
}

func TestALinkedStateFileIsRefusedAndNeverRead(t *testing.T) {
	e := newEnv(t)
	a := e.prepare("a")
	outside := filepath.Join(e.base, "outside.json")
	e.write(outside, `{"bypassPermissionsModeAccepted":true}`)
	state := filepath.Join(a, ".claude.json")
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, state); err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.Prepare(a); err == nil || !strings.Contains(err.Error(), "state file") {
		t.Errorf("a linked state file: err = %v", err)
	}
	res, _ := e.f.Sync()
	if res.Unreadable != 1 || strings.Contains(e.read(e.state), "bypassPermissionsModeAccepted") {
		t.Errorf("a linked state file was read: %+v", res)
	}
}

func TestStateFilesStayPrivate(t *testing.T) {
	e := newEnv(t)
	a := e.prepare("a")
	state := filepath.Join(a, ".claude.json")
	mode := func(path string) os.FileMode {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Mode().Perm()
	}
	if got := mode(state); got != 0o600 {
		t.Errorf("the copied state file is %o, want 600", got)
	}
	e.write(state, `{"hasSeenTasksHint":true}`)
	res, err := e.f.Sync()
	if err != nil || res.Files == 0 {
		t.Fatalf("Sync = %+v, %v", res, err)
	}
	for _, p := range []string{state, e.state} {
		if got := mode(p); got != 0o600 {
			t.Errorf("%s is %o after a sync, want 600", p, got)
		}
	}
	if info, err := os.Stat(e.root); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the account folders are not private: %v %v", info.Mode(), err)
	}
}

// The record directories are shared wherever the service reads them from.
func TestARecordDirectoryOutsideTheDefaultFolderIsStillRead(t *testing.T) {
	e := newEnv(t)
	records := filepath.Join(e.base, "records")
	f := New(Options{Root: e.root, ConfigDir: e.cfg, StateFile: e.state,
		ProjectsDir: records, SessionsDir: filepath.Join(e.base, "live")})
	a := filepath.Join(e.root, "a")
	if _, err := f.Prepare(a); err != nil {
		t.Fatal(err)
	}
	links := f.Links(a)
	for _, name := range []string{"projects", "sessions"} {
		if !f.MayRead(a, name) || !slices.Contains(links, filepath.Join(a, name)) {
			t.Errorf("the %s link is not readable: %v", name, links)
		}
	}
}

// A person who keeps the default state file elsewhere keeps their link.
func TestSyncWritesThroughALinkedDefaultStateFile(t *testing.T) {
	e := newEnv(t)
	a := e.prepare("a")
	kept := filepath.Join(e.base, "kept.json")
	if err := os.Rename(e.state, kept); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(kept, e.state); err != nil {
		t.Fatal(err)
	}
	e.write(filepath.Join(a, ".claude.json"), `{"hasSeenTasksHint":true}`)
	if _, err := e.f.Sync(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(e.state); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link is gone: %v, %v", info.Mode(), err)
	}
	if !strings.Contains(e.read(kept), "hasSeenTasksHint") {
		t.Errorf("the answer did not reach the linked file: %s", e.read(kept))
	}
}
