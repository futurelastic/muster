//go:build !windows

package codex

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/refresh"
	"github.com/futurelastic/muster/internal/sandbox"
)

// The stand-in server: this test binary, started under the server's name inside a
// package folder a test made. Its messages are the ones the pinned release was seen
// to write (0.180.0, Linux), including the ones nobody asked for. A real process, so
// what a test says about processes, environment and files is about real ones.

// script is what a stand-in does, read from script.json in its package.
type script struct {
	Version string // of the handshake; PinnedVersion when empty
	// NoCode refuses the sign-in start, as an unreachable provider does.
	NoCode bool
	// Mute never answers the sign-in start.
	Mute bool
	// Account is the raw "account" of account/read once signed in, unless the
	// person's act names an address.
	Account string
	// AccountFails is how many account/read calls are refused first.
	AccountFails int
	// NoFile completes a sign-in and stores nothing; FileMode is the file's mode.
	NoFile   bool
	FileMode os.FileMode
	// Stubborn stays when its input closes.
	Stubborn bool

	// What a stand-in does in a session (standin_session_test.go).

	// SkipHooks runs no hook, as Codex does with one it does not trust.
	SkipHooks bool
	// TrustProjects loads a project's own configuration whatever the settings say.
	TrustProjects bool
	// ExitAt ends the server when this method arrives; MuteAt never answers it.
	ExitAt, MuteAt string
	// SandboxSays is the sandbox type it reports for the thread.
	SandboxSays string
	// HookShell runs the hooks, "" for the account's own shell, which is what the
	// server's source does. HookLogin makes it a login shell, and HookSocket gives it a
	// socket for its input in place of a pipe: neither was seen on the real server
	// (muster #907).
	HookShell             string
	HookLogin, HookSocket bool
	// PolicyReachesHooks gives the hooks the environment the thread's settings are for
	// the tools, the home above all. The guard must not be started like that.
	PolicyReachesHooks bool
	// SignedInAs replaces the account of a server that starts with a sign-in; "-" is none.
	SignedInAs string
	// NoModels refuses the list of models.
	NoModels bool
	// ModelPage is the whole list of models in place of the usual one.
	ModelPage string
	// ResumesAs is the id it gives a thread that is resumed, "" for the thread's own.
	ResumesAs string
	// ReviewerSays and ProviderSays replace what it reports for the thread.
	ReviewerSays, ProviderSays string
	// NoProviderID has it name no account of the provider's (an answer the source allows).
	NoProviderID bool
	// Breaks is the one thing it does otherwise than the real server when a model decides
	// what its turns do: a word of standin_model_test.go.
	Breaks string
}

// What the person does on the provider's page, written to a file named act.
const (
	actApprove = "approve " // + address
	actDeny    = "deny"
	actTimeout = "timeout"
	actExit    = "exit"
)

const (
	testCode = "WXYZ-12345"
	testPage = "https://auth.example.test/codex/device"
	// signInSecret is in every sign-in file the stand-in writes.
	signInSecret = "sekret-refresh-token"
	testUser     = "user-Zq83Lm2TtAb"
	// testProvider is the provider's id of an account, but for the address after it.
	testProvider = "3f0c1f5e-prov-4a4b-9a0a-"
)

// asTool are other programs the test binary is, for a tool of a session to run, by its
// first argument. They work on systems whose tests fill it in.
var asTool = map[string]func(args []string){}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && asTool[os.Args[1]] != nil {
		asTool[os.Args[1]](os.Args[2:])
	}
	if filepath.Base(os.Args[0]) == filepath.Base(serverProgram) {
		standIn()
		leave()
	}
	// The service's binary is also its keeper and its sandbox launcher. syscall.Exit,
	// because a race binary waits a second in os.Exit.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case keeper.KeeperArg:
			syscall.Exit(keeper.KeeperMain(os.Stdin, os.Stdout))
		case keeper.KeeperExecArg:
			syscall.Exit(keeper.ExecMain())
		case sandbox.LauncherArg:
			syscall.Exit(sandbox.LauncherMain(os.Args[2:]))
		}
	}
	sandbox.SetLauncher(sandbox.SelfLauncher())
	if len(os.Args) > 1 && os.Args[1] == serviceArg {
		aService(os.Args[2:])
	}
	if runtime.GOOS == "darwin" {
		// The usual one is long, and behind a link that the sandbox does not follow.
		_ = os.Setenv("TMPDIR", "/private/tmp")
	}
	os.Exit(m.Run())
}

// serviceArg makes the test binary a service that stays, so that a test can kill a real
// one: package and state directory, and to have it create one session also the guard, its
// rules and the cwd.
const serviceArg = "__service"

func aService(args []string) {
	l := quick()
	cfg := Config{Machine: "testbox", Package: args[0], StateDir: args[1], limits: &l}
	creates := len(args) > 2 // with no guard it only starts
	if creates {
		cfg.Guard = Guard{Program: args[2], Files: args[3:4]}
	} else {
		l.models = time.Hour // its read of the models is what gets killed
	}
	d, err := New(cfg)
	if err == nil && creates {
		_, err = d.Create(context.Background(), fleet.Request{}, "k", fleet.SessionSpec{Cwd: fleet.AbsolutePath(args[4]), Sandbox: &fleet.SandboxSpec{}})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		syscall.Exit(1)
	}
	time.Sleep(time.Hour)
}

// leave ends a stand-in at once: a binary built with the race detector waits a
// second before an ordinary exit.
func leave() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL) }

func standIn() {
	pkg := filepath.Dir(filepath.Dir(os.Args[0]))
	var sc script
	raw, _ := os.ReadFile(filepath.Join(pkg, "script.json"))
	_ = json.Unmarshal(raw, &sc)
	if sc.Version == "" {
		sc.Version = PinnedVersion
	}
	home := os.Getenv("CODEX_HOME")

	settings, _ := os.ReadFile(filepath.Join(home, settingsName))
	var there []string
	_ = filepath.WalkDir(filepath.Dir(home), func(p string, e os.DirEntry, _ error) error {
		if !e.IsDir() {
			there = append(there, strings.TrimPrefix(p, filepath.Dir(home)+"/"))
		}
		return nil
	})
	start, _ := json.Marshal(started{Pid: os.Getpid(), Args: os.Args[1:], Env: os.Environ(), Settings: string(settings), Seat: there})
	// A confined one cannot write in its package, only in its working folder.
	for _, dir := range []string{pkg, "."} {
		if f, err := os.OpenFile(filepath.Join(dir, "starts"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintln(f, string(start))
			f.Close()
			break
		}
	}
	// What a run leaves behind (measured).
	for _, d := range []string{"skills/.system", "tmp/arg0"} {
		_ = os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	for _, f := range []string{"state_5.sqlite", "installation_id", "auth.lock", "skills/.system/SKILL.md"} {
		_ = os.WriteFile(filepath.Join(home, f), []byte("x"), 0o644)
	}

	var mu sync.Mutex
	out := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Printf(format+"\n", args...)
	}
	auth := filepath.Join(home, signInName)
	account := "null"
	chatgpt := func(address string) string {
		return fmt.Sprintf(`{"type":"chatgpt","email":%q,"planType":"pro","workspaceName":null}`, address)
	}
	// The sign-in file also says whose it is, for the servers started on it later.
	claimed := "" // the provider's id of the account, where the file names one
	if raw, err := os.ReadFile(auth); err == nil {
		claimed = claimedProvider(raw)
		_, address, _ := strings.Cut(string(raw), "\n")
		if of := signedInAs(raw); of != "" {
			address = of
		}
		if sc.SignedInAs == "" && address != "" {
			account = chatgpt(address)
		} else if sc.SignedInAs != "-" {
			account = chatgpt(sc.SignedInAs)
		}
	}
	threads := &standInThreads{sc: sc, out: out, signOut: func() {
		mu.Lock()
		defer mu.Unlock()
		account = "null"
	}}
	completed := func(login string, ok bool, why string) {
		errText := "null"
		if why != "" {
			errText = fmt.Sprintf("%q", why)
		}
		out(`{"method":"account/login/completed","params":{"loginId":%q,"success":%v,"error":%s,"onboardingEntrypoint":null},"emittedAtMs":1}`, login, ok, errText)
	}
	login := "0b8f3f0e-5a55-4a4b-9a0a-000000000001"
	watch := func() {
		act := filepath.Join(pkg, "act")
		for {
			time.Sleep(5 * time.Millisecond)
			raw, err := os.ReadFile(act)
			if err != nil {
				continue
			}
			_ = os.Remove(act)
			switch act := string(raw); {
			case act == actDeny:
				completed(login, false, "device auth failed at https://auth.example.test/with/a/path")
			case act == actTimeout:
				completed(login, false, "device auth timed out after 15 minutes")
			case act == actExit:
				leave()
			default:
				mu.Lock()
				account = sc.Account
				if account == "" {
					account = chatgpt(strings.TrimPrefix(act, actApprove))
				}
				mu.Unlock()
				if !sc.NoFile {
					mode := sc.FileMode
					if mode == 0 {
						mode = 0o600
					}
					_ = os.WriteFile(auth, []byte(signInSecret+"\n"+strings.TrimPrefix(act, actApprove)), 0o600)
					_ = os.Chmod(auth, mode)
				}
				// Another attempt's notice first: it must not be taken for ours.
				completed("0b8f3f0e-5a55-4a4b-9a0a-ffffffffffff", false, "Login was not completed")
				completed(login, true, "")
				out(`{"method":"account/updated","params":{"authMode":"chatgpt","planType":"pro","reason":null}}`)
			}
		}
	}

	in := bufio.NewScanner(os.Stdin)
	// The 200 KiB continuation oracle sends a prompt over the default 64 KiB
	// scanner limit; the stand-in accepts lines as long as the server's own.
	in.Buffer(make([]byte, 0, 64<<10), maxLine)
	for in.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(in.Bytes(), &m)
		if m.Method != "" && m.Method == sc.ExitAt {
			leave()
		}
		if m.Method != "" && m.Method == sc.MuteAt {
			continue
		}
		switch m.Method {
		case "thread/start", "thread/resume", "thread/compact/start", "turn/start", "turn/steer", "turn/interrupt", "thread/read", "thread/turns/list", "thread/list",
			"thread/backgroundTerminals/list", "thread/backgroundTerminals/terminate", "thread/backgroundTerminals/clean":
			threads.take(m.Method, m.ID, m.Params)
		case "":
			threads.answered(m.ID, in.Text())
		case "model/list":
			if sc.NoModels {
				out(`{"error":{"code":-32603,"message":"could not read https://models.example.test/list"},"id":%s}`, m.ID)
				continue
			}
			var p struct{ Cursor string }
			_ = json.Unmarshal(m.Params, &p)
			page := cmp.Or(sc.ModelPage, modelPages[p.Cursor])
			if setting("openai_base_url") != "" { // the check changes between two that share an effort
				page = strings.Replace(page, `{"reasoningEffort":"max"}`, `{"reasoningEffort":"high"},{"reasoningEffort":"max"}`, 1)
			}
			out(`{"id":%s,"result":%s}`, m.ID, page)
		case "initialize":
			out(`{"id":%s,"result":{"userAgent":"muster/%s (Ubuntu 26.4.0; x86_64) unknown (muster; dev)","codexHome":%q,"platformFamily":"unix","platformOs":"linux"}}`, m.ID, sc.Version, home)
			out(`{"method":"remoteControl/status/changed","params":{"status":"disabled"},"emittedAtMs":1}`)
			out(`{"id":900,"method":"currentTime/read","params":{}}`)
		case "account/login/start":
			switch {
			case sc.Mute:
			case sc.NoCode:
				out(`{"error":{"code":-32603,"message":"failed to request device code: error sending request for url (https://auth.example.test/api)"},"id":%s}`, m.ID)
			default:
				out(`{"id":%s,"result":{"type":"chatgptDeviceCode","loginId":%q,"verificationUrl":%q,"userCode":%q}}`, m.ID, login, testPage, testCode)
				go watch()
			}
		case "account/read":
			if sc.AccountFails > 0 {
				sc.AccountFails--
				out(`{"error":{"code":-32603,"message":"could not read https://auth.example.test/me"},"id":%s}`, m.ID)
				continue
			}
			mu.Lock()
			a := account
			mu.Unlock()
			switch raw, _ := os.ReadFile(accountFile); string(raw) { // in a session's folder
			case "none", "none in " + home:
				a = "null"
			case "fails":
				out(`{"error":{"code":-32603,"message":"could not read https://auth.example.test/me"},"id":%s}`, m.ID)
				continue
			}
			out(`{"id":%s,"result":{"account":%s,"userId":%s,"requiresOpenaiAuth":true,"workspaceRouting":%s}}`, m.ID, a, userID(a), routing(sc, a, claimed))
		case "account/rateLimits/read":
			appendTo(limitReads, string(m.Params))
			if setting("openai_base_url") != "" { // the check's provider has no such route
				out(`{"error":{"code":-32603,"message":"failed to fetch codex rate limits: 404 Not Found"},"id":%s}`, m.ID)
				continue
			}
			mu.Lock()
			a := account
			mu.Unlock()
			out(`{"id":%s,"result":%s}`, m.ID, planAnswer(a))
		case "account/logout":
			_ = os.Remove(auth)
			note(pkg, "logouts")
			out(`{"id":%s,"result":{}}`, m.ID)
		}
	}
	threads.keep("last", "written when its input closed")
	if raw, err := os.ReadFile(lastUseFile); err == nil { // a request that ends with the server
		n, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		out("%s", spentNotice(threads.id, "t", in100(n), in100(1)))
	}
	for sc.Stubborn {
		time.Sleep(time.Hour)
	}
}

func note(pkg, name string) {
	if f, err := os.OpenFile(filepath.Join(pkg, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, "x")
		f.Close()
	}
}

// started is what a stand-in recorded of its own start.
type started struct {
	Pid      int
	Args     []string
	Env      []string
	Settings string
	// Seat is what was in the seat when it started.
	Seat []string
}

// userID is the provider's id of the person, which it names with the account.
func userID(account string) string {
	if account == "null" {
		return "null"
	}
	return `"` + testUser + `"`
}

// routing is what it says of the provider's own account.
func routing(sc script, account, claimed string) string {
	if account == "null" || sc.NoProviderID {
		return "null"
	}
	return fmt.Sprintf(`{"chatgptAccountId":%q,"backendOrigin":"https://api.example.test","accountRoutingOverride":"NO_CONSTRAINT"}`, cmp.Or(claimed, providerOf(account)))
}

// providerOf is one id for each address.
func providerOf(account string) string {
	var a struct{ Email string }
	_ = json.Unmarshal([]byte(account), &a)
	return testProvider + strings.ToUpper(strings.ReplaceAll(a.Email, "@", "-at-"))
}

// planAnswer is how much of the plan is used: what the file planFile in the session's
// folder says, as in sayPlan, or a little.
func planAnswer(account string) string {
	said := "codex 5h=1 weekly=2"
	if raw, err := os.ReadFile(planFile); err == nil {
		said = strings.TrimSpace(string(raw))
	}
	var all []string
	for _, one := range strings.Split(said, ";") {
		id, windows := planLimitOf(one)
		all = append(all, fmt.Sprintf("%q:%s", id, aLimit(id, windows...)))
	}
	id, windows := planLimitOf(said)
	return fmt.Sprintf(`{"ordinaryUsageAllowed":true,"rateLimits":%s,"rateLimitsByLimitId":{%s},"rateLimitResetCredits":null,"accountId":%q,"rateLimitUpsell":null}`,
		aLimit(id, windows...), strings.Join(all, ","), providerOf(account))
}

const reset5h, resetWeekly = 4000000000, 4000500000 // in the year 2096

// planLimitOf reads "codex 5h=40 weekly=10".
func planLimitOf(said string) (id string, windows []string) {
	said, _, _ = strings.Cut(said, ";")
	words := strings.Fields(said)
	for _, w := range words[1:] {
		name, used, _ := strings.Cut(w, "=")
		n, _ := strconv.ParseInt(used, 10, 64)
		if name == "5h" {
			windows = append(windows, aWindow(n, 300, reset5h))
		} else {
			windows = append(windows, aWindow(n, 10080, resetWeekly))
		}
	}
	return words[0], windows
}

// rig is a package with a stand-in in it and a state directory.
type rig struct {
	t     *testing.T
	pkg   string
	state string
	// guardUsed is the guard of the test's driver, where a test needs its place.
	guardUsed Guard
	// service are the service's own files, where a test names them.
	service []string

	// cannotTell: it is not shown of any label that nothing carries it (endLabelled).
	cannotTell atomic.Bool

	mu         sync.Mutex
	logs       []string
	askedAbout []string // the labels
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, pkg: t.TempDir(), state: shortDir(t)}
	self, err := os.Executable()
	must(t, err)
	must(t, os.Mkdir(filepath.Join(r.pkg, "bin"), 0o755))
	// Not a symbolic link: a confined session is let at the package, and at nothing it
	// points to.
	if server := filepath.Join(r.pkg, serverProgram); os.Link(self, server) != nil {
		raw, err := os.ReadFile(self)
		must(t, err)
		must(t, os.WriteFile(server, raw, 0o755))
	}
	for _, h := range helperPrograms {
		must(t, os.WriteFile(filepath.Join(r.pkg, h), []byte("#!/bin/sh\n"), 0o755))
	}
	r.manifest(PinnedVersion)
	return r
}

// shortDir is a folder with a short name: the state directory's path ends up in that of a
// socket, which may have 103 bytes on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cx")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (r *rig) manifest(version string) {
	r.t.Helper()
	must(r.t, os.WriteFile(filepath.Join(r.pkg, manifestName),
		fmt.Appendf(nil, `{"layoutVersion":1,"version":%q,"variant":"codex-app-server"}`, version), 0o644))
}

func (r *rig) script(sc script) {
	r.t.Helper()
	raw, _ := json.Marshal(sc)
	must(r.t, os.WriteFile(filepath.Join(r.pkg, "script.json"), raw, 0o600))
}

// act does what a person would on the provider's page.
func (r *rig) act(what string) {
	r.t.Helper()
	tmp := filepath.Join(r.pkg, "act.tmp")
	must(r.t, os.WriteFile(tmp, []byte(what), 0o600))
	must(r.t, os.Rename(tmp, filepath.Join(r.pkg, "act")))
}

func (r *rig) starts() []started { return r.startsIn(r.pkg) }

func (r *rig) startsIn(dir string) []started {
	r.t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "starts"))
	if os.IsNotExist(err) {
		return nil
	}
	must(r.t, err)
	var out []started
	lines := strings.Split(string(raw), "\n")
	for _, line := range lines[:len(lines)-1] { // a server can be writing the last one now
		var s started
		must(r.t, json.Unmarshal([]byte(line), &s))
		out = append(out, s)
	}
	return out
}

func quick() limits {
	return limits{lifetime: time.Minute, grace: time.Second, start: 20 * time.Second, name: 5 * time.Second,
		retry: 5 * time.Millisecond, logout: 5 * time.Second, stop: 5 * time.Second,
		gate: 20 * time.Second, relink: 20 * time.Millisecond,
		models: 5 * time.Second, answer: 2 * time.Second, confirm: time.Second, commands: 3 * time.Second,
		again: []time.Duration{20 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond}, steady: 200 * time.Millisecond,
		askGap: 50 * time.Millisecond, resetGrace: 2 * time.Minute, list: refresh.Daily()}
}

func (r *rig) config(l limits) Config {
	return Config{Machine: "testbox", Package: r.pkg, StateDir: r.state, limits: &l,
		Logf: func(f string, a ...any) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.logs = append(r.logs, fmt.Sprintf(f, a...))
		}}
}

func (r *rig) logged() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.logs, "\n")
}

func (r *rig) driver(l limits) *Driver {
	r.t.Helper()
	d, err := New(r.config(l))
	must(r.t, err)
	r.t.Cleanup(func() { _ = d.Shutdown() })
	readDone(r.t, d)
	return d
}

func idle(d *Driver) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reading == nil
}

// readDone waits for the read of the models a start owes (#998), which has a seat while it
// runs: what a test then looks at does not change under it.
func readDone(t *testing.T, d *Driver) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !idle(d); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the read of the models never ended")
		}
	}
}

// folders are the entries of the seats folder.
func (r *rig) folders() []string {
	r.t.Helper()
	entries, err := os.ReadDir(filepath.Join(r.state, folderName, seatsName))
	must(r.t, err)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
