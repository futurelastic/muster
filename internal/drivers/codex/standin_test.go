//go:build !windows

package codex

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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
)

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == filepath.Base(serverProgram) {
		standIn()
		leave()
	}
	os.Exit(m.Run())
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
	start, _ := json.Marshal(started{Pid: os.Getpid(), Args: os.Args[1:], Env: os.Environ(), Settings: string(settings)})
	if f, err := os.OpenFile(filepath.Join(pkg, "starts"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, string(start))
		f.Close()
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
					account = fmt.Sprintf(`{"type":"chatgpt","email":%q,"planType":"pro","workspaceName":null}`, strings.TrimPrefix(act, actApprove))
				}
				mu.Unlock()
				if !sc.NoFile {
					mode := sc.FileMode
					if mode == 0 {
						mode = 0o600
					}
					_ = os.WriteFile(auth, []byte(signInSecret), 0o600)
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
	for in.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(in.Bytes(), &m)
		switch m.Method {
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
			out(`{"id":%s,"result":{"account":%s,"userId":null,"requiresOpenaiAuth":true,"workspaceRouting":null}}`, m.ID, a)
		case "account/logout":
			_ = os.Remove(auth)
			note(pkg, "logouts")
			out(`{"id":%s,"result":{}}`, m.ID)
		}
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
}

// rig is a package with a stand-in in it and a state directory.
type rig struct {
	t     *testing.T
	pkg   string
	state string

	mu   sync.Mutex
	logs []string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, pkg: t.TempDir(), state: t.TempDir()}
	self, err := os.Executable()
	must(t, err)
	must(t, os.Mkdir(filepath.Join(r.pkg, "bin"), 0o755))
	must(t, os.Symlink(self, filepath.Join(r.pkg, serverProgram)))
	for _, h := range helperPrograms {
		must(t, os.WriteFile(filepath.Join(r.pkg, h), []byte("#!/bin/sh\n"), 0o755))
	}
	r.manifest(PinnedVersion)
	return r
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

func (r *rig) starts() []started {
	r.t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.pkg, "starts"))
	if os.IsNotExist(err) {
		return nil
	}
	must(r.t, err)
	var out []started
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var s started
		must(r.t, json.Unmarshal([]byte(line), &s))
		out = append(out, s)
	}
	return out
}

func quick() limits {
	return limits{lifetime: time.Minute, grace: time.Second, start: 20 * time.Second, name: 5 * time.Second,
		retry: 5 * time.Millisecond, logout: 5 * time.Second, stop: 5 * time.Second}
}

func (r *rig) config(l limits) Config {
	return Config{Machine: "testbox", Package: r.pkg, StateDir: r.state, goos: "linux", limits: &l,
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
	return d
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
