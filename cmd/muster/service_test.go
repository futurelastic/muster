package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeManager stands in for launchctl and systemctl: it keeps the two bits the
// installer reads (registered, running) and moves them the way the real
// commands do, and it records every command so a test can assert on the
// sequence. The doctor run (the installed binary invoked with "doctor") is
// answered here too, with the environment it was given.
type fakeManager struct {
	mu         sync.Mutex
	goos       string
	loaded     bool
	active     bool
	guiLoaded  bool // the unit's label is also (or only) loaded in gui/<uid>
	loginInGUI bool // the login item has run at a login and is loaded in gui/<uid>
	calls      []string
	doctorEnv  []string
	doctorArgs []string
	doctorFail bool
	failOn     string // a substring of a command line that fails
	stubborn   bool   // a bootout of the gui/<uid> copy does not remove it
	guiLeaves  bool   // the gui/<uid> copy would take its sessions with it when it stops
	// a command made to fail by failOn still leaves the unit loaded: another loader
	// (the login item) bootstrapped the same file first.
	loadsOnFailure bool
	// exitsOnStart makes every command that starts the unit leave it loaded but
	// not running, the way a service that dies while it comes up would (muster
	// #731). The manager still reports it registered; only its state differs.
	exitsOnStart bool
	// stopAt, when set, makes the unit read as not running from that instant on,
	// standing in for a service that stops after the wait was already extended
	// (muster #731).
	stopAt time.Time
	// pidBefore/pidAfter with pidSwitchAt model `Restart=on-failure`: the manager
	// keeps the unit running but its main process id changes at pidSwitchAt,
	// which must be told from the same process still starting (muster #731). An
	// empty pair means the manager names no main process.
	pidBefore   string
	pidAfter    string
	pidSwitchAt time.Time
	// a second unit, made by an operator under a label of its own, that --adopt
	// takes over (muster #492)
	other *fakeOtherUnit
	// what the installed binary prints for --version (the token after "muster"), and the build the
	// running service reports: a start or a restart makes the second the first, the way a process
	// started from the file on disk would (muster #523).
	version string
	running string
	stuckAt string // when set, a start brings up this build whatever the binary says
}

// launched is what every command that starts the unit does to the build it reports.
// The caller holds f.mu.
func (f *fakeManager) launched() {
	f.running = f.version
	if f.stuckAt != "" {
		f.running = f.stuckAt
	}
}

// runningBuild is the build the fake service reports at /v1/health.
func (f *fakeManager) runningBuild() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

// activeNow is running, with stopAt applied: a service that stops after the wait
// was extended reads as not running from stopAt on. The caller holds f.mu.
func (f *fakeManager) activeNow() bool {
	if !f.stopAt.IsZero() && time.Now().After(f.stopAt) {
		return false
	}
	return f.active
}

// pidNow is the main process the manager names, with a Restart=on-failure switch
// applied. "" means the manager names none. The caller holds f.mu.
func (f *fakeManager) pidNow() string {
	if f.pidAfter != "" && !f.pidSwitchAt.IsZero() && time.Now().After(f.pidSwitchAt) {
		return f.pidAfter
	}
	return f.pidBefore
}

func (f *fakeManager) run(_ context.Context, env []string, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := name + " " + strings.Join(args, " ")
	if len(args) > 0 && args[0] == "doctor" {
		f.calls = append(f.calls, "doctor")
		f.doctorEnv, f.doctorArgs = env, args
		if f.doctorFail {
			return []byte("FAIL     config.load   broken\n"), errors.New("exit status 1")
		}
		return []byte("PASS     config.load   ok\n"), nil
	}
	if len(args) > 0 && args[0] == "--version" {
		return []byte("muster " + f.version + " (abc, go1.26)\n"), nil
	}
	if f.failOn != "" && strings.Contains(line, f.failOn) {
		if f.loadsOnFailure {
			f.loaded, f.active = true, true
		}
		return []byte("boom"), errors.New("exit status 1")
	}
	if f.other != nil {
		if out, err, ok := f.other.handle(line); ok {
			if !strings.Contains(line, "launchctl print") && !strings.Contains(line, "is-active") && !strings.Contains(line, " show ") {
				f.calls = append(f.calls, line)
			}
			return out, err
		}
	}
	// Reads are not part of the sequence a test asserts on.
	read := strings.Contains(line, "launchctl print") || strings.Contains(line, "is-enabled") || strings.Contains(line, "is-active") || strings.Contains(line, " show ")
	if !read {
		f.calls = append(f.calls, line)
	}
	switch {
	case line == "launchctl print gui/501/com.futurelastic.muster.login":
		if !f.loginInGUI {
			return nil, errors.New("not found")
		}
		return []byte("state = not running\n"), nil
	case line == "launchctl print gui/501/com.futurelastic.muster":
		if !f.guiLoaded {
			return nil, errors.New("not found")
		}
		props := "properties = runatload | abandon process group | inferred program"
		if f.guiLeaves {
			props = "properties = runatload | inferred program"
		}
		return []byte("com.futurelastic.muster = {\n\tstate = running\n\t" + props + "\n}\n"), nil
	case strings.Contains(line, "launchctl print"):
		if !f.loaded {
			return nil, errors.New("not found")
		}
		if f.activeNow() {
			out := "state = running\n"
			if pid := f.pidNow(); pid != "" {
				out += "\tpid = " + pid + "\n"
			}
			return []byte(out), nil
		}
		return []byte("state = waiting\n"), nil
	case strings.Contains(line, "launchctl bootstrap user/"):
		// What launchd does: a label held in gui/<uid> refuses the same label in user/<uid>.
		if f.guiLoaded {
			return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
		}
		f.loaded, f.active = true, true
		if f.exitsOnStart {
			f.active = false
		} else {
			f.launched()
		}
	case strings.Contains(line, "enable --now"):
		f.loaded, f.active = true, true
		if f.exitsOnStart {
			f.active = false
		} else {
			f.launched()
		}
	case line == "launchctl bootout gui/501/com.futurelastic.muster.login":
		f.loginInGUI = false
	case line == "launchctl bootout gui/501/com.futurelastic.muster":
		f.guiLoaded = f.stubborn
	case strings.Contains(line, "launchctl bootout"), strings.Contains(line, "disable --now"):
		f.loaded, f.active = false, false
	case strings.Contains(line, "launchctl kickstart"), strings.Contains(line, "--user start"), strings.Contains(line, "--user restart"):
		if f.exitsOnStart {
			f.active = false
		} else {
			f.active = true
			f.launched()
		}
	case strings.Contains(line, " show "):
		// `systemctl show -p MainPID`: the main process the manager names, or 0
		// when it names none (muster #731).
		if !f.loaded {
			return nil, errors.New("not found")
		}
		return []byte("MainPID=" + f.pidNow() + "\nNRestarts=0\n"), nil
	case strings.Contains(line, "is-enabled"):
		if !f.loaded {
			return nil, errors.New("disabled")
		}
	case strings.Contains(line, "is-active"):
		if !f.activeNow() {
			return nil, errors.New("inactive")
		}
	}
	return nil, nil
}

func (f *fakeManager) sequence() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeManager) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

type svcFixture struct {
	env  svcEnv
	mgr  *fakeManager
	p    svcPaths
	out  *bytes.Buffer
	errb *bytes.Buffer
	srv  *httptest.Server
	exe  string
	tmux string
	// readyAt, when set (unix nanos), makes the health endpoint answer 503 until
	// that instant, standing in for a service that is still coming up (muster
	// #731). Zero means it answers at once.
	readyAt atomic.Int64
}

// newSvcFixture builds a home, a running binary to install, a fake tmux and a
// health endpoint that answers 200 only with the supervisor's token.
func newSvcFixture(t *testing.T, goos string) *svcFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		// The fixture lays out a unix home and a fake executable by mode bits;
		// the command itself refuses Windows, which a test below covers.
		t.Skip("per-user service units are written on macOS and Linux")
	}
	home := t.TempDir()
	dir := t.TempDir()
	exe := filepath.Join(dir, "muster-src")
	if err := os.WriteFile(exe, []byte("binary v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	tmux := filepath.Join(dir, "tmux")
	if err := os.WriteFile(tmux, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &svcFixture{mgr: &fakeManager{goos: goos, version: "v9.9.9"}, out: &bytes.Buffer{}, errb: &bytes.Buffer{}, exe: exe, tmux: tmux}
	var token func() string
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/health" || r.Header.Get("Authorization") != "Bearer "+token() {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if at := f.readyAt.Load(); at != 0 && time.Now().UnixNano() < at {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"build":{"version":"` + f.mgr.runningBuild() + `"}}`))
	}))
	t.Cleanup(f.srv.Close)
	p, err := svcLayout(goos, home)
	if err != nil {
		t.Fatal(err)
	}
	f.p = p
	token = func() string { return readToken(p) }
	f.env = svcEnv{
		GOOS: goos, Home: home, UID: 501, Exe: exe, Hostname: "Test-Host.example",
		LookPath: func(string) (string, error) { return "", errors.New("not on PATH") },
		Run:      f.mgr.run,
		HTTP:     f.srv.Client(),
		Out:      f.out, Err: f.errb,
		HealthWait: 2 * time.Second, HealthPoll: 10 * time.Millisecond,
		BootoutWait: 400 * time.Millisecond,
	}
	return f
}

func (f *svcFixture) addr() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func (f *svcFixture) run(t *testing.T, args ...string) int {
	t.Helper()
	f.out.Reset()
	f.errb.Reset()
	return runServiceWith(context.Background(), f.env, args)
}

func (f *svcFixture) install(t *testing.T, extra ...string) int {
	t.Helper()
	return f.run(t, append([]string{"install", "--addr", f.addr(), "--tmux", f.tmux}, extra...)...)
}

func TestServiceInstallLinuxFirstRunThenNoChange(t *testing.T) {
	f := newSvcFixture(t, "linux")
	if code := f.install(t); code != 0 {
		t.Fatalf("first install exit %d\nout: %s\nerr: %s", code, f.out, f.errb)
	}
	// The binary is at the fixed path, executable, byte for byte.
	if b, err := os.ReadFile(f.p.Bin); err != nil || string(b) != "binary v1" {
		t.Fatalf("installed binary: %q %v", b, err)
	}
	if st, _ := os.Stat(f.p.Bin); st.Mode().Perm() != 0o755 {
		t.Errorf("binary mode %v", st.Mode().Perm())
	}
	if st, err := os.Stat(f.p.StateDir); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("state dir: %v %v", st, err)
	}
	// The table has the supervisor, and the token file is private.
	c, err := loadConfig(f.p.Config)
	if err != nil || len(c.Principals) != 1 || c.Principals[0].Name != svcPrincipal {
		t.Fatalf("table: %+v %v", c, err)
	}
	if st, _ := os.Stat(f.p.Token); st.Mode().Perm() != 0o600 {
		t.Errorf("token mode %v", st.Mode().Perm())
	}
	unit, _ := os.ReadFile(f.p.Unit)
	for _, want := range []string{
		`ExecStart="` + f.p.Bin + `" serve`,
		`Environment="FLEET_ADDR=` + f.addr() + `"`,
		`Environment="FLEET_MACHINE=test-host"`,
		`Environment="FLEET_TMUX_BIN=` + f.tmux + `"`,
		"KillMode=process", "Restart=on-failure", "OOMPolicy=continue", "WantedBy=default.target",
	} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(string(unit), "FLEET_TOKEN") {
		t.Errorf("no secret belongs in the unit:\n%s", unit)
	}
	// doctor ran under the unit's environment and nothing else.
	if got := strings.Join(f.mgr.doctorEnv, " "); got != strings.Join(svcEnviron(f.p, svcSettings{Machine: "test-host", Addr: f.addr(), Tmux: f.tmux}), " ") {
		t.Errorf("doctor environment %q", got)
	}
	if !contains(f.mgr.doctorArgs, "--principal=supervisor") {
		t.Errorf("doctor args %v", f.mgr.doctorArgs)
	}
	if got := withoutReload(f.mgr.sequence()); strings.Join(got, "|") != "doctor|systemctl --user enable --now muster.service" {
		t.Errorf("sequence %v", got)
	}
	if !strings.Contains(f.out.String(), "health    ok") || !strings.Contains(f.out.String(), "v9.9.9") {
		t.Errorf("no health line:\n%s", f.out)
	}

	// A second run changes nothing and says so.
	f.mgr.reset()
	tokBefore, _ := os.ReadFile(f.p.Token)
	if code := f.install(t); code != 0 {
		t.Fatalf("second install exit %d\n%s%s", code, f.out, f.errb)
	}
	if !strings.Contains(f.out.String(), "Nothing to change") {
		t.Errorf("second run did not say it changed nothing:\n%s", f.out)
	}
	if got := f.mgr.sequence(); len(got) != 1 || got[0] != "doctor" {
		t.Errorf("second run touched the manager: %v", got)
	}
	if tokAfter, _ := os.ReadFile(f.p.Token); !bytes.Equal(tokBefore, tokAfter) {
		t.Error("the second run replaced the token")
	}
}

// withoutReload drops the daemon-reload the real run issues after writing a
// unit: it is needed then and not otherwise, and the order around it is what
// the test is about.
func withoutReload(seq []string) []string {
	var out []string
	for _, c := range seq {
		if !strings.Contains(c, "daemon-reload") {
			out = append(out, c)
		}
	}
	return out
}

func TestServiceInstallAfterUpgradeUpdatesBinaryAndRestarts(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newSvcFixture(t, goos)
			if code := f.install(t); code != 0 {
				t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
			}
			if err := os.WriteFile(f.exe, []byte("binary v2"), 0o755); err != nil {
				t.Fatal(err)
			}
			f.mgr.reset()
			if code := f.install(t); code != 0 {
				t.Fatalf("upgrade install: %d\n%s%s", code, f.out, f.errb)
			}
			if b, _ := os.ReadFile(f.p.Bin); string(b) != "binary v2" {
				t.Errorf("binary not updated: %q", b)
			}
			if !strings.Contains(f.out.String(), "restarted") {
				t.Errorf("no restart reported:\n%s", f.out)
			}
			seq := strings.Join(f.mgr.sequence(), "\n")
			restart := "systemctl --user restart muster.service"
			if goos == "darwin" {
				restart = "launchctl bootstrap user/501 " + f.p.Unit
			}
			if !strings.Contains(seq, restart) {
				t.Errorf("sequence lacks %q:\n%s", restart, seq)
			}
			if f.mgr.loaded != true || f.mgr.active != true {
				t.Error("the service is not running after the upgrade")
			}
		})
	}
}

// muster #523: an update that stopped short of the restart leaves the installed binary new and the
// process old, and the next run used to see nothing it had changed and say so.
func TestServiceInstallRestartsAServiceRunningAnOlderBuild(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newSvcFixture(t, goos)
			if code := f.install(t); code != 0 {
				t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
			}
			// What the run that was refused at doctor used to leave behind: the new binary at
			// its installed path, the service still on the old build, the unit as written.
			if err := os.WriteFile(f.exe, []byte("binary v2"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.p.Bin, []byte("binary v2"), 0o755); err != nil {
				t.Fatal(err)
			}
			f.mgr.version = "v9.9.10"
			f.mgr.reset()
			if code := f.install(t); code != 0 {
				t.Fatalf("rerun: %d\n%s%s", code, f.out, f.errb)
			}
			out := f.out.String()
			if strings.Contains(out, "Nothing to change") {
				t.Errorf("a service on the old build was called unchanged:\n%s", out)
			}
			for _, want := range []string{"the service runs v9.9.9, the installed binary is v9.9.10", "restarted", "(build v9.9.10)"} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if got := f.mgr.runningBuild(); got != "v9.9.10" {
				t.Errorf("the service runs %q after the rerun, want v9.9.10", got)
			}
			// And a run after that has nothing left to do.
			f.mgr.reset()
			if code := f.install(t); code != 0 || !strings.Contains(f.out.String(), "Nothing to change") {
				t.Errorf("third run: exit %d\n%s%s", code, f.out, f.errb)
			}
			if got := f.mgr.sequence(); len(got) != 1 || got[0] != "doctor" {
				t.Errorf("third run touched the manager: %v", got)
			}
		})
	}
}

// The case #523 was measured on, end to end: refused at doctor, the row fixed, run again.
func TestServiceInstallAfterADoctorRefusalRestartsOnTheRerun(t *testing.T) {
	f := newSvcFixture(t, "linux")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	if err := os.WriteFile(f.exe, []byte("binary v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.mgr.version = "v9.9.10"
	f.mgr.doctorFail = true
	f.mgr.reset()
	if code := f.install(t); code != 1 {
		t.Fatalf("refused run: exit %d\n%s%s", code, f.out, f.errb)
	}
	// The refusal leaves the installed binary and the running service as they were.
	if b, _ := os.ReadFile(f.p.Bin); string(b) != "binary v1" {
		t.Errorf("a refused install replaced the installed binary: %q", b)
	}
	if got := f.mgr.runningBuild(); got != "v9.9.9" {
		t.Errorf("the refused run changed the running service to %q", got)
	}
	for _, c := range f.mgr.sequence() {
		if c != "doctor" && !strings.Contains(c, "daemon-reload") {
			t.Errorf("a refused run reached the manager: %v", f.mgr.sequence())
		}
	}
	f.mgr.doctorFail = false
	if code := f.install(t); code != 0 {
		t.Fatalf("rerun: exit %d\n%s%s", code, f.out, f.errb)
	}
	if got := f.mgr.runningBuild(); got != "v9.9.10" {
		t.Errorf("after the rerun the service runs %q, want v9.9.10\n%s", got, f.out)
	}
	if strings.Contains(f.out.String(), "Nothing to change") {
		t.Errorf("the rerun said nothing changed:\n%s", f.out)
	}
}

// A restart that does not land on the installed binary is not reported as an update.
func TestServiceInstallFailsWhenTheRestartDoesNotTake(t *testing.T) {
	f := newSvcFixture(t, "linux")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	if err := os.WriteFile(f.exe, []byte("binary v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The binary on disk is v2, but whatever starts is still v9.9.9.
	f.mgr.version = "v9.9.10"
	f.mgr.stuckAt = "v9.9.9"
	if code := f.install(t); code != 1 || !strings.Contains(f.errb.String(), "still reports build v9.9.9") {
		t.Errorf("exit %d, stderr: %s\nstdout: %s", code, f.errb, f.out)
	}
}

// Builds that cannot be compared are not a difference: an unstamped service, an unknown binary.
func TestBuildsDifferNeedsBothSides(t *testing.T) {
	v := func(s string) healthBuild { return healthBuild{Version: &s} }
	for _, tc := range []struct {
		name      string
		running   healthBuild
		installed string
		want      bool
	}{
		{"same tag", v("v0.22.1"), "v0.22.1", false},
		{"other tag", v("v0.21.0"), "v0.22.1", true},
		{"same revision", healthBuild{Revision: "0123456789abcdef0123"}, "0123456789ab", false},
		{"other revision", healthBuild{Revision: "ffffffffffff1111"}, "0123456789ab", true},
		{"stamped service, unstamped binary", v("v0.21.0"), "0123456789ab", true},
		{"service names no build", healthBuild{}, "v0.22.1", false},
		{"binary names no build", v("v0.22.1"), "", false},
	} {
		if got := buildsDiffer(tc.running, tc.installed); got != tc.want {
			t.Errorf("%s: buildsDiffer = %v, want %v", tc.name, got, tc.want)
		}
	}
	for line, want := range map[string]string{
		"muster v0.22.1 (0123456789ab, go1.26)\n": "v0.22.1",
		"muster 0123456789ab (go1.26)":            "0123456789ab",
		"muster 0123456789ab+dirty (go1.26)":      "0123456789ab",
		"muster unknown (go1.26)":                 "",
		"cannot run it":                           "",
		"":                                        "",
	} {
		if got := installedBuild(line); got != want {
			t.Errorf("installedBuild(%q) = %q, want %q", line, got, want)
		}
	}
}

// muster #523: status reads the health row against the binary row.
func TestServiceStatusFailsWhenTheServiceRunsAnOlderBuild(t *testing.T) {
	f := newSvcFixture(t, "linux")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	f.mgr.version = "v9.9.10" // the installed binary is replaced, the process is not
	code := f.run(t, "status")
	out := f.out.String()
	if code != 1 || !strings.Contains(out, "NOT OK") || !strings.Contains(out, "(build v9.9.9)") || !strings.Contains(out, "v9.9.10") {
		t.Errorf("exit %d, want 1 with a health row naming both builds:\n%s", code, out)
	}
}

func TestServiceInstallKeepsAnExistingTable(t *testing.T) {
	f := newSvcFixture(t, "linux")
	if err := os.MkdirAll(f.p.ConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mine := `{"principals":[{"name":"mine","token":"abc","grants":["read"]}]}`
	if err := os.WriteFile(f.p.Config, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.install(t, "--no-start"); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, f.out, f.errb)
	}
	if b, _ := os.ReadFile(f.p.Config); string(b) != mine {
		t.Errorf("the existing table was rewritten:\n%s", b)
	}
	if _, err := os.Stat(f.p.Token); err == nil {
		t.Error("a token file was minted beside someone else's table")
	}
	if contains(f.mgr.doctorArgs, "--principal=supervisor") {
		t.Errorf("doctor asked about a principal the table does not have: %v", f.mgr.doctorArgs)
	}
	if !strings.Contains(f.out.String(), "not loaded") {
		t.Errorf("--no-start did not say so:\n%s", f.out)
	}
	if got := f.mgr.sequence(); len(got) != 1 {
		t.Errorf("--no-start called the manager: %v", got)
	}
}

func TestServiceInstallDoesNotStartWhenDoctorFails(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.mgr.doctorFail = true
	code := f.install(t)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(f.out.String(), "FAIL     config.load") {
		t.Errorf("doctor's output was not printed:\n%s", f.out)
	}
	if !strings.Contains(f.errb.String(), "not started") {
		t.Errorf("error does not say nothing was started: %s", f.errb)
	}
	if got := f.mgr.sequence(); len(got) != 1 {
		t.Errorf("manager called after a doctor failure: %v", got)
	}
}

func TestServiceInstallReportsAServiceThatNeverBecomesHealthy(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.env.HealthWait = 100 * time.Millisecond
	// A service that dies as it starts: the manager still reports it registered,
	// but it is not running, so the ordinary wait is all it gets (muster #731).
	f.mgr.exitsOnStart = true
	// A port nothing listens on.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	code := f.run(t, "install", "--addr", dead, "--tmux", f.tmux)
	if code != 1 || !strings.Contains(f.errb.String(), "did not become healthy") || !strings.Contains(f.errb.String(), "journalctl") {
		t.Errorf("exit %d, stderr: %s", code, f.errb)
	}
}

// muster #731: an update restarts a service that re-adopts its sessions before it
// binds. On a busy machine that outlasts the ordinary 30 s wait, and rolling the
// update back because the port was not open yet was wrong. A service the manager
// still reports running is given longer; here 300 ms of a 50 ms wait.
func TestServiceInstallWaitsOutASlowRestart(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.env.HealthWait = 50 * time.Millisecond
	f.env.HealthPoll = 5 * time.Millisecond
	f.env.HealthStartWait = 2 * time.Second
	// The same process is running throughout; only its port is late.
	f.mgr.pidBefore = "4242"
	f.readyAt.Store(time.Now().Add(300 * time.Millisecond).UnixNano())
	if code := f.install(t); code != 0 {
		t.Fatalf("exit %d, want 0\nout: %s\nerr: %s", code, f.out, f.errb)
	}
	if !strings.Contains(f.out.String(), "health    ok") {
		t.Errorf("install did not report health:\n%s", f.out)
	}
}

// The other half of #731: a service that exits as it starts still fails quickly,
// even with the longer bound available. Its unit is loaded, so only the state
// check tells it from a service that is still coming up.
func TestServiceInstallFailsWhenTheServiceExitsAtStart(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.env.HealthWait = 50 * time.Millisecond
	f.env.HealthPoll = 5 * time.Millisecond
	f.env.HealthStartWait = 2 * time.Second
	f.mgr.exitsOnStart = true
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	start := time.Now()
	code := f.run(t, "install", "--addr", dead, "--tmux", f.tmux)
	if code != 1 || !strings.Contains(f.errb.String(), "did not become healthy") {
		t.Fatalf("exit %d, stderr: %s", code, f.errb)
	}
	if strings.Contains(f.errb.String(), "still starting") {
		t.Errorf("a service that exited was called still starting: %s", f.errb)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("a dead service waited %v, not the ordinary %v", took, f.env.HealthWait)
	}
}

// The extension is not a licence to wait on anything: it holds only while the
// same process keeps running, so a service that stops after the wait was already
// extended fails then and there, not when the longer bound runs out (muster
// #731). Without the re-read this sits on the 2 s bound; the test forbids that.
func TestServiceInstallFailsSoonAfterASlowStartStops(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.env.HealthWait = 50 * time.Millisecond
	f.env.HealthPoll = 5 * time.Millisecond
	f.env.HealthStartWait = 2 * time.Second
	f.mgr.pidBefore = "4242"
	// Running when the wait is extended, stopped ~500 ms in, well before 2 s.
	f.mgr.stopAt = time.Now().Add(500 * time.Millisecond)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	start := time.Now()
	code := f.run(t, "install", "--addr", dead, "--tmux", f.tmux)
	if code != 1 || !strings.Contains(f.errb.String(), "did not become healthy") {
		t.Fatalf("exit %d, stderr: %s", code, f.errb)
	}
	if strings.Contains(f.errb.String(), "still starting") {
		t.Errorf("a service that stopped was called still starting: %s", f.errb)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("a service that stopped waited %v, not until it stopped", took)
	}
}

// Running the whole time is not enough either: `Restart=on-failure` brings the
// unit back as a new process, which is a failed start, not a slow one, so it
// fails rather than being waited on for the wrong service (muster #731).
func TestServiceInstallFailsWhenTheServiceRestartsDuringTheWait(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.env.HealthWait = 50 * time.Millisecond
	f.env.HealthPoll = 5 * time.Millisecond
	f.env.HealthStartWait = 2 * time.Second
	f.mgr.pidBefore = "111"
	f.mgr.pidAfter = "222"
	f.mgr.pidSwitchAt = time.Now().Add(500 * time.Millisecond)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	start := time.Now()
	code := f.run(t, "install", "--addr", dead, "--tmux", f.tmux)
	if code != 1 || !strings.Contains(f.errb.String(), "did not become healthy") {
		t.Fatalf("exit %d, stderr: %s", code, f.errb)
	}
	if strings.Contains(f.errb.String(), "still starting") {
		t.Errorf("a service that restarted was called still starting: %s", f.errb)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("a service that restarted waited %v, not until the process changed", took)
	}
}

// The fixture scales the durations so the test runs in milliseconds; this holds
// the production figures the incident measured, so the scaled test really stands
// for an update that passes 30 s.
func TestServiceInstallDefaultWaitsFarLongerThanTheOrdinaryHealthWait(t *testing.T) {
	env, err := defaultSvcEnv(io.Discard, io.Discard)
	if err != nil {
		t.Fatalf("defaultSvcEnv: %v", err)
	}
	if env.HealthWait != 30*time.Second {
		t.Errorf("HealthWait = %v, want the 30 s the incident measured", env.HealthWait)
	}
	if env.HealthStartWait < 10*time.Minute {
		t.Errorf("HealthStartWait = %v, want a much larger bound than HealthWait for a slow re-adoption", env.HealthStartWait)
	}
}

// muster #494: the release installer rolls back a failed install, so it must be able to tell a refusal that changed
// nothing from a failure that may have left something behind. The status follows what was written, not the kind of
// error: the refusals above exit svcExitNothingChanged and leave no binary, and a failure after the binary was copied
// exits 1, rollback and all.
func TestServiceInstallStatusSaysWhetherAnythingWasWritten(t *testing.T) {
	t.Run("a failure after the binary was written exits 1", func(t *testing.T) {
		f := newSvcFixture(t, "linux")
		f.mgr.doctorFail = true
		if code := f.install(t); code != 1 {
			t.Fatalf("exit %d, want 1\n%s%s", code, f.out, f.errb)
		}
		// The binary is copied after doctor passes (muster #523), so the first write a refused
		// run makes is the state directory, which is what makes the failure not "nothing changed".
		if _, err := os.Stat(f.p.StateDir); err != nil {
			t.Errorf("the test no longer reaches a failure after the first write: %v", err)
		}
	})
	t.Run("a service that never becomes healthy exits 1", func(t *testing.T) {
		f := newSvcFixture(t, "linux")
		f.env.HealthWait = 100 * time.Millisecond
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		dead := l.Addr().String()
		l.Close()
		if code := f.run(t, "install", "--addr", dead, "--tmux", f.tmux); code != 1 {
			t.Fatalf("exit %d, want 1\n%s%s", code, f.out, f.errb)
		}
	})
	t.Run("a refusal before the first write exits svcExitNothingChanged and writes nothing", func(t *testing.T) {
		f := newSvcFixture(t, "linux")
		before := snapshotTree(t, f.env.Home)
		if code := f.run(t, "install", "--tmux", "tmux"); code != svcExitNothingChanged {
			t.Fatalf("exit %d, want %d\n%s%s", code, svcExitNothingChanged, f.out, f.errb)
		}
		if after := snapshotTree(t, f.env.Home); len(after) != len(before) {
			t.Errorf("a refusal wrote: %d entries before, %d after", len(before), len(after))
		}
	})
	t.Run("other commands keep exit 1", func(t *testing.T) {
		f := newSvcFixture(t, "linux")
		if code := f.run(t, "status"); code != 1 {
			t.Fatalf("status of nothing installed exited %d, want 1", code)
		}
	})
}

func TestServiceInstallRefusals(t *testing.T) {
	f := newSvcFixture(t, "linux")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"wildcard bind", []string{"install", "--addr", "0.0.0.0:9470", "--tmux", f.tmux}, "not a loopback"},
		{"lan address", []string{"install", "--addr", "192.168.1.5:9470", "--tmux", f.tmux}, "not a loopback"},
		{"ephemeral port", []string{"install", "--addr", "127.0.0.1:0", "--tmux", f.tmux}, "fixed port"},
		{"no port", []string{"install", "--addr", "127.0.0.1", "--tmux", f.tmux}, "HOST:PORT"},
		{"relative tmux", []string{"install", "--tmux", "tmux"}, "absolute path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code := f.run(t, tc.args...); code != svcExitNothingChanged || !strings.Contains(f.errb.String(), tc.want) {
				t.Errorf("exit %d, stderr %q, want exit %d and %q", code, f.errb, svcExitNothingChanged, tc.want)
			}
		})
	}
	// Nothing was written by any refusal.
	if _, err := os.Stat(f.p.Bin); err == nil {
		t.Error("a refused install still copied the binary")
	}

	w := newSvcFixture(t, "linux")
	w.env.GOOS = "windows"
	if code := w.run(t, "install"); code != svcExitNothingChanged || !strings.Contains(w.errb.String(), "Windows") {
		t.Errorf("windows: exit %d, stderr %q", code, w.errb)
	}
}

func TestServiceStatus(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newSvcFixture(t, goos)
			if code := f.run(t, "status"); code != 1 || !strings.Contains(f.out.String(), "not installed") {
				t.Errorf("before install: exit %d\n%s", code, f.out)
			}
			if code := f.install(t); code != 0 {
				t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
			}
			if code := f.run(t, "status"); code != 0 {
				t.Fatalf("status exit %d\n%s%s", code, f.out, f.errb)
			}
			for _, want := range []string{f.p.Bin, "muster v9.9.9", "v9.9.9", "loaded", "running"} {
				if !strings.Contains(f.out.String(), want) {
					t.Errorf("status lacks %q:\n%s", want, f.out)
				}
			}
			f.mgr.active = false
			if code := f.run(t, "status"); code != 1 || !strings.Contains(f.out.String(), "NOT OK") {
				t.Errorf("a stopped service: exit %d\n%s", code, f.out)
			}
		})
	}
}

func TestServiceUninstallKeepsDataUnlessPurged(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newSvcFixture(t, goos)
			if code := f.install(t); code != 0 {
				t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
			}
			if code := f.run(t, "uninstall"); code != 0 {
				t.Fatalf("uninstall exit %d\n%s%s", code, f.out, f.errb)
			}
			if _, err := os.Stat(f.p.Unit); err == nil {
				t.Error("the unit is still there")
			}
			if f.mgr.loaded {
				t.Error("the unit is still loaded")
			}
			for _, keep := range []string{f.p.Config, f.p.Token, f.p.StateDir, f.p.Bin} {
				if _, err := os.Stat(keep); err != nil {
					t.Errorf("uninstall removed %s", keep)
				}
			}
			// The fixture loads no real job, so stand in for what launchd writes.
			if f.p.Log != "" {
				if err := os.WriteFile(f.p.Log, []byte("a line\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// Again: nothing to do, and no error.
			if code := f.run(t, "uninstall"); code != 0 || !strings.Contains(f.out.String(), "absent") {
				t.Errorf("second uninstall: exit %d\n%s", code, f.out)
			}
			if code := f.run(t, "uninstall", "--purge"); code != 0 {
				t.Fatalf("purge exit %d\n%s%s", code, f.out, f.errb)
			}
			gonePaths := []string{f.p.ConfigDir, f.p.StateDir, f.p.Bin}
			if f.p.Log != "" {
				gonePaths = append(gonePaths, f.p.Log)
			}
			for _, gone := range gonePaths {
				if _, err := os.Stat(gone); err == nil {
					t.Errorf("--purge left %s", gone)
				}
			}
		})
	}
}

// muster #964: launchd starts no job whose log it cannot open, so neither macOS
// job may log into the state directory, whose lost owner access the service
// itself repairs once it runs.
func TestServiceMacOSLogIsOutsideTheStateDirectory(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if want := filepath.Join(f.env.Home, "Library", "Logs", "muster.log"); f.p.Log != want {
		t.Fatalf("the log is %s, want %s", f.p.Log, want)
	}
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	if st, err := os.Stat(filepath.Dir(f.p.Log)); err != nil || !st.IsDir() {
		t.Errorf("install left no folder for the log: %v", err)
	}
	for _, unit := range []string{f.p.Unit, f.p.LoginUnit} {
		b, err := os.ReadFile(unit)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"StandardOutPath", "StandardErrorPath"} {
			if want := "<key>" + key + "</key>\n\t<string>" + xmlEscape(f.p.Log) + "</string>"; !strings.Contains(string(b), want) {
				t.Errorf("%s: %s is not %s", filepath.Base(unit), key, f.p.Log)
			}
		}
	}
}

// A rerun without flags keeps what the unit already says, so a machine id or
// address an operator chose is not undone by the next upgrade.
func TestServiceInstallKeepsEarlierChoices(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.run(t, "install", "--addr", f.addr(), "--tmux", f.tmux, "--machine", "chosen", "--no-start"); code != 0 {
		t.Fatalf("%d\n%s%s", code, f.out, f.errb)
	}
	if code := f.run(t, "install", "--no-start"); code != 0 {
		t.Fatalf("%d\n%s%s", code, f.out, f.errb)
	}
	if !strings.Contains(f.out.String(), "unit      unchanged") || !strings.Contains(f.out.String(), `machine "chosen"`) {
		t.Errorf("a rerun changed the unit:\n%s", f.out)
	}
	unit, _ := os.ReadFile(f.p.Unit)
	if !strings.Contains(string(unit), "<string>chosen</string>") {
		t.Errorf("unit lost the machine id:\n%s", unit)
	}
}

func TestUnitsRoundTripAwkwardPaths(t *testing.T) {
	p := svcPaths{Bin: `/home/a b/"q"/50%/muster`, ConfigDir: "/c", Config: `/c/x&y.json`, StateDir: "/s", Log: `/s/<l>.log`}
	s := svcSettings{Machine: "m", Addr: "127.0.0.1:1", Tmux: `/t m/tmux`, Carried: [][2]string{
		{"FLEET_OPENCODE_BIN", `/o p/"q"/50%/open&code`}, {"FLEET_OPENCODE_PROVIDERS", "deepseek,!x/<y>"}, {"LANG", "en_US.UTF-8"},
	}}
	for goos, render := range map[string]func(svcPaths, svcSettings) string{"linux": renderSystemdUnit, "darwin": renderLaunchdPlist} {
		got, bin := parseUnit(goos, render(p, s))
		if !reflect.DeepEqual(got, s) || bin != p.Bin {
			t.Errorf("%s: parsed %+v %q, want %+v %q", goos, got, bin, s, p.Bin)
		}
	}
	if !strings.Contains(renderLaunchdPlist(p, s), "x&amp;y.json") || !strings.Contains(renderLaunchdPlist(p, s), "&lt;l&gt;") {
		t.Error("the plist did not escape XML")
	}
}

func TestShortHost(t *testing.T) {
	for in, want := range map[string]string{
		"Mac-Studio.local": "mac-studio", "my_box": "my-box", "": "local", "...": "local", "Ünï": "n",
	} {
		if got := shortHost(in); got != want {
			t.Errorf("shortHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRunServiceClaimsOnlyItsOwnWord(t *testing.T) {
	if handled, _ := runService([]string{"doctor"}, &bytes.Buffer{}, &bytes.Buffer{}); handled {
		t.Error("runService claimed doctor")
	}
	var out, errb bytes.Buffer
	f := newSvcFixture(t, "linux")
	f.env.Out, f.env.Err = &out, &errb
	if code := runServiceWith(context.Background(), f.env, []string{"bogus"}); code != 2 {
		t.Errorf("unknown command exit %d", code)
	}
	if code := runServiceWith(context.Background(), f.env, nil); code != 2 {
		t.Errorf("no command exit %d", code)
	}
	if code := runServiceWith(context.Background(), f.env, []string{"-h"}); code != 0 || !strings.Contains(out.String(), "muster service install") {
		t.Errorf("help: exit %d %q", code, out.String())
	}
	if code := runServiceWith(context.Background(), f.env, []string{"status", "extra"}); code != 2 {
		t.Errorf("stray argument exit %d", code)
	}
	if !strings.Contains(usageTop(), "service") {
		t.Error("usageTop does not name the service command")
	}
}

// ---- muster #447: install keeps what an operator put in the unit -------------

// operatorVar is one variable an operator adds to the unit by hand.
type operatorVar struct{ name, value string }

// addToUnit adds variables to the unit install wrote, the way a person would:
// as plist keys on macOS, and on Linux as Environment= lines in the three styles
// systemd takes (quoted, bare, several on one line).
func addToUnit(t *testing.T, f *svcFixture, vars ...operatorVar) {
	t.Helper()
	raw, err := os.ReadFile(f.p.Unit)
	if err != nil {
		t.Fatal(err)
	}
	var add, anchor string
	switch f.env.GOOS {
	case "darwin":
		anchor = "\t</dict>\n\t<key>LimitLoadToSessionType</key>"
		for _, v := range vars {
			add += "\t\t<key>" + v.name + "</key>\n\t\t<string>" + xmlEscape(v.value) + "</string>\n"
		}
	default:
		anchor = "KillMode=process"
		for i, v := range vars {
			switch i % 3 {
			case 0:
				add += `Environment="` + v.name + "=" + v.value + `"` + "\n"
			case 1:
				add += "Environment=" + v.name + "=" + v.value + "\n"
			default:
				add += "Environment=" + v.name + "=" + v.value + ` "ZZ_` + v.name + `=ignored"` + "\n"
			}
		}
	}
	if !strings.Contains(string(raw), anchor) {
		t.Fatalf("the unit has no %q to add before:\n%s", anchor, raw)
	}
	out := strings.Replace(string(raw), anchor, add+anchor, 1)
	if err := os.WriteFile(f.p.Unit, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeOpencode is a binary that answers the version probe the way the runtime's
// driver asks, so a start with the runtime switched on finds it installed. The
// version is one the driver supports (muster #667): an unsupported one would be
// refused by name and never listed available.
func fakeOpencode(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 1.19.6\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// An update runs `service install` with no flags. Everything the operator added
// to the unit that the command does not own comes back in the unit it writes: the
// switches that turn a runtime on, the locale. Flags still win over the earlier
// value of what they set, the first-install default is untouched, and a variable
// install writes itself is never doubled.
func TestServiceInstallKeepsOperatorVariables(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newSvcFixture(t, goos)
			if code := f.install(t, "--machine", "first"); code != 0 {
				t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
			}
			oc := fakeOpencode(t)
			kept := []operatorVar{
				{"FLEET_RUNTIME_OPENCODE", "1"}, {"FLEET_OPENCODE_BIN", oc}, {"FLEET_OPENCODE_PROVIDERS", "deepseek,opencode/deepseek-v4-pro"},
				{"FLEET_OPENCODE_IDLE_STOP", "30m"}, {"FLEET_EXTRA_DIR", "/var/extra"}, {"LANG", "en_US.UTF-8"}, {"LC_ALL", "en_US.UTF-8"},
			}
			addToUnit(t, f, kept...)
			f.mgr.reset()

			// No flags: the update path.
			if code := f.run(t, "install"); code != 0 {
				t.Fatalf("update: %d\n%s%s", code, f.out, f.errb)
			}
			unit, _ := os.ReadFile(f.p.Unit)
			for _, v := range kept {
				want := `Environment="` + v.name + "=" + v.value + `"`
				if goos == "darwin" {
					want = "<key>" + v.name + "</key>\n\t\t<string>" + v.value + "</string>"
				}
				if !strings.Contains(string(unit), want) {
					t.Errorf("the update dropped %s:\n%s", v.name, unit)
				}
			}
			if strings.Contains(string(unit), "ignored") {
				t.Errorf("a variable outside FLEET_* and LANG/LC_* was carried:\n%s", unit)
			}
			// The earlier choices stayed too, once each.
			for _, name := range []string{"FLEET_MACHINE", "FLEET_ADDR", "FLEET_STATE_DIR", "FLEET_CONFIG", "FLEET_TMUX_BIN"} {
				if n := strings.Count(string(unit), name); n != 1 {
					t.Errorf("%s appears %d times in the unit:\n%s", name, n, unit)
				}
			}
			if !strings.Contains(string(unit), "first") {
				t.Errorf("the machine id chosen earlier was lost:\n%s", unit)
			}
			// doctor ran under the unit's whole environment, the carried part included.
			for _, v := range kept {
				if !contains(f.mgr.doctorEnv, v.name+"="+v.value) {
					t.Errorf("doctor did not run with %s=%s: %v", v.name, v.value, f.mgr.doctorEnv)
				}
			}
			if !strings.Contains(f.out.String(), "carried   7 variable(s)") {
				t.Errorf("install did not say what it kept:\n%s", f.out)
			}
			if strings.Contains(f.out.String(), "/var/extra") || strings.Contains(f.out.String(), "deepseek") {
				t.Errorf("install printed a carried value:\n%s", f.out)
			}

			// A second run is a no-op, then a flag wins over the earlier value only
			// for what it sets.
			f.mgr.reset()
			if code := f.run(t, "install"); code != 0 || !strings.Contains(f.out.String(), "Nothing to change") {
				t.Fatalf("a rerun: %d\n%s%s", code, f.out, f.errb)
			}
			if code := f.run(t, "install", "--machine", "second"); code != 0 {
				t.Fatalf("flagged: %d\n%s%s", code, f.out, f.errb)
			}
			unit, _ = os.ReadFile(f.p.Unit)
			if !strings.Contains(string(unit), "second") || strings.Contains(string(unit), "first") {
				t.Errorf("--machine did not win:\n%s", unit)
			}
			if !strings.Contains(string(unit), "FLEET_OPENCODE_IDLE_STOP") || !strings.Contains(string(unit), "LC_ALL") {
				t.Errorf("a flag took the carried set with it:\n%s", unit)
			}

			// status lists the names and leaves the values in the unit.
			if code := f.run(t, "status"); code != 0 {
				t.Fatalf("status: %d\n%s%s", code, f.out, f.errb)
			}
			if !strings.Contains(f.out.String(), "FLEET_OPENCODE_BIN") || !strings.Contains(f.out.String(), "LC_ALL") {
				t.Errorf("status does not list the carried set:\n%s", f.out)
			}
			if strings.Contains(f.out.String(), "/var/extra") {
				t.Errorf("status printed a carried value:\n%s", f.out)
			}
		})
	}
}

// muster #676: an update names every carried key and, for a FLEET_* name the
// table knows, its class; it drops a retired key from the unit it writes and
// says which; and no line it prints holds a value. Run for both writers: the
// systemd unit and the launchd plist.
func TestServiceInstallDropsRetiredAndNamesEachKey(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newSvcFixture(t, goos)
			if code := f.install(t); code != 0 {
				t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
			}
			// The issue's own pair: one temporary escape hatch (the table still
			// reads it, and says it is no longer needed) and one retired key (the
			// binary no longer reads it).
			addToUnit(t, f,
				operatorVar{"FLEET_TMUX_COMMAND_CHANNEL", "off"},
				operatorVar{"FLEET_INBOX_INDEX", "x"},
			)
			f.mgr.reset()

			if code := f.run(t, "install"); code != 0 {
				t.Fatalf("update: %d\n%s%s", code, f.out, f.errb)
			}
			unit, _ := os.ReadFile(f.p.Unit)
			// The escape hatch stays in the unit, value and all; the retired key is
			// gone.
			if !strings.Contains(string(unit), "FLEET_TMUX_COMMAND_CHANNEL") {
				t.Errorf("the update dropped the escape hatch:\n%s", unit)
			}
			if strings.Contains(string(unit), "FLEET_INBOX_INDEX") {
				t.Errorf("the update kept a retired variable:\n%s", unit)
			}

			out := f.out.String()
			// Each kept variable is named, and the escape hatch names its issue and
			// the release that fixed it.
			for _, want := range []string{
				"carried   1 variable(s)",
				"kept", "FLEET_TMUX_COMMAND_CHANNEL (escape-hatch)", "#543", "v0.23.2",
				"dropped", "FLEET_INBOX_INDEX (retired)", "v0.28.1", "#600",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("install report does not name %q:\n%s", want, out)
				}
			}
			// Never a value: not the escape hatch's, not the retired key's.
			for _, leak := range []string{"FLEET_TMUX_COMMAND_CHANNEL=off", "FLEET_INBOX_INDEX=x"} {
				if strings.Contains(out, leak) {
					t.Errorf("install printed a carried value %q:\n%s", leak, out)
				}
			}

			// status drops the retired key too: the env row names only what is kept.
			if code := f.run(t, "status"); code != 0 {
				t.Fatalf("status: %d\n%s%s", code, f.out, f.errb)
			}
			if !strings.Contains(f.out.String(), "FLEET_TMUX_COMMAND_CHANNEL") {
				t.Errorf("status does not list the kept escape hatch:\n%s", f.out)
			}
			if strings.Contains(f.out.String(), "FLEET_INBOX_INDEX") {
				t.Errorf("status lists a retired variable:\n%s", f.out)
			}
		})
	}
}

// muster #676: the key table's class words are the ones the install report and
// docs/install.md use.
func TestEnvClassLabels(t *testing.T) {
	cases := []struct {
		class envClass
		want  string
	}{
		{envLayout, "layout"},
		{envOrdinary, "ordinary"},
		{envEscape, "escape-hatch"},
		{envRetired, "retired"},
	}
	for _, c := range cases {
		if got := c.class.label(); got != c.want {
			t.Errorf("class %d label %q, want %q", c.class, got, c.want)
		}
	}
}

// muster #676: a retired key is not carried into the unit install writes — the
// binary no longer reads it — while an ordinary key, an escape hatch and the
// locale still carry. retiredCarriedNames names the dropped key so the install
// can say it dropped it.
func TestCarriedVarsDropsRetiredKeys(t *testing.T) {
	vars := map[string]string{
		"FLEET_RUNTIME_OPENCODE":     "1",
		"FLEET_TMUX_COMMAND_CHANNEL": "off",
		"FLEET_INBOX_INDEX":          "3",
		"FLEET_STATE_DIR":            "/elsewhere", // layout: install owns it
		"LANG":                       "en_US.UTF-8",
		"OTHER":                      "x", // not a carried name at all
	}
	want := [][2]string{{"FLEET_RUNTIME_OPENCODE", "1"}, {"FLEET_TMUX_COMMAND_CHANNEL", "off"}, {"LANG", "en_US.UTF-8"}}
	if got := carriedVars(vars); !reflect.DeepEqual(got, want) {
		t.Errorf("carriedVars = %v, want %v", got, want)
	}
	if got := retiredCarriedNames(vars); !reflect.DeepEqual(got, []string{"FLEET_INBOX_INDEX"}) {
		t.Errorf("retiredCarriedNames = %v, want [FLEET_INBOX_INDEX]", got)
	}
}

// muster #676: the per-key line names each kept variable and, for a FLEET_* the
// table knows, its class. An escape hatch also names the issue and the release
// that fixed it; an unknown FLEET_* name says the binary does not read it; a
// non-FLEET name (the locale) prints as a bare name with no class. No line holds
// a value.
func TestCarriedLineNamesEachKeyAndItsClass(t *testing.T) {
	cases := []struct {
		name string
		want []string
	}{
		{"FLEET_RUNTIME_OPENCODE", []string{"FLEET_RUNTIME_OPENCODE (ordinary)"}},
		{"FLEET_TMUX_COMMAND_CHANNEL", []string{"FLEET_TMUX_COMMAND_CHANNEL (escape-hatch)", "#543", "v0.23.2"}},
		{"FLEET_EXTRA_DIR", []string{"FLEET_EXTRA_DIR (unknown)", "does not read"}},
	}
	for _, c := range cases {
		got := carriedLine(c.name)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("carriedLine(%q) = %q, want it to contain %q", c.name, got, w)
			}
		}
		if strings.Contains(got, "=") {
			t.Errorf("carriedLine(%q) = %q prints a value", c.name, got)
		}
	}
	// The locale is not a FLEET_* key: it prints bare, as it always has.
	for _, name := range []string{"LANG", "LC_ALL"} {
		if got := carriedLine(name); got != name {
			t.Errorf("carriedLine(%q) = %q, want the bare name", name, got)
		}
	}
}

// muster #676: a dropped retired key's line names the key, the release that
// stopped reading it and the issue that retired it — never its value.
func TestRetiredCarriedLineNamesTheKeyAndRelease(t *testing.T) {
	got := retiredCarriedLine("FLEET_INBOX_INDEX")
	for _, w := range []string{"FLEET_INBOX_INDEX", "(retired)", "v0.28.1", "#600", "removed from the unit"} {
		if !strings.Contains(got, w) {
			t.Errorf("retiredCarriedLine = %q, want it to contain %q", got, w)
		}
	}
	if strings.Contains(got, "=") {
		t.Errorf("retiredCarriedLine = %q prints a value", got)
	}
}

// The state directory and the table are the layout's: a different value in the
// unit is not kept, and the install says it reset it instead of dropping it
// without a word.
func TestServiceInstallSaysWhenItResetsALayoutVariable(t *testing.T) {
	f := newSvcFixture(t, "linux")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	raw, _ := os.ReadFile(f.p.Unit)
	edited := strings.Replace(string(raw), `FLEET_STATE_DIR=`+f.p.StateDir, `FLEET_STATE_DIR=/elsewhere`, 1)
	if edited == string(raw) {
		t.Fatalf("no state directory line to edit:\n%s", raw)
	}
	if err := os.WriteFile(f.p.Unit, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := f.run(t, "install"); code != 0 {
		t.Fatalf("update: %d\n%s%s", code, f.out, f.errb)
	}
	if !strings.Contains(f.out.String(), "note      the unit sets FLEET_STATE_DIR=/elsewhere") {
		t.Errorf("no note about the reset:\n%s", f.out)
	}
	if unit, _ := os.ReadFile(f.p.Unit); !strings.Contains(string(unit), f.p.StateDir) || strings.Contains(string(unit), "/elsewhere") {
		t.Errorf("the layout's state directory was not written back:\n%s", unit)
	}
}

// systemd's own spellings of Environment= are read, an empty one clears what is
// above it, and only FLEET_* and the locale are taken.
func TestParseUnitReadsSystemdEnvironmentLikeSystemd(t *testing.T) {
	text := `[Service]
ExecStart="/bin/muster" serve
Environment="FLEET_MACHINE=gone"
Environment=
Environment="FLEET_MACHINE=m" FLEET_RUNTIME_OPENCODE=1 'LANG=en_US.UTF-8'
# Environment=FLEET_COMMENTED=1
Environment="FLEET_SPACED=a b" "NOT_OURS=1" FLEET_PCT=50%%
`
	got, bin := parseUnit("linux", text)
	want := [][2]string{{"FLEET_PCT", "50%"}, {"FLEET_RUNTIME_OPENCODE", "1"}, {"FLEET_SPACED", "a b"}, {"LANG", "en_US.UTF-8"}}
	if got.Machine != "m" || bin != "/bin/muster" || !reflect.DeepEqual(got.Carried, want) {
		t.Errorf("parsed %+v %q, want machine m and carried %v", got, bin, want)
	}
}

// The oracle of #447, whole: install, add the two variables that switch the
// opencode runtime on, install again with no flags, and then start the service
// the way the unit starts it. The runtime must still be listed, because the
// service reads only what the unit hands it.
func TestServiceInstallKeptRuntimeStillServes(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newSvcFixture(t, goos)
			if code := f.install(t); code != 0 {
				t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
			}
			oc := fakeOpencode(t)
			addToUnit(t, f, operatorVar{"FLEET_RUNTIME_OPENCODE", "1"}, operatorVar{"FLEET_OPENCODE_BIN", oc})
			if code := f.run(t, "install"); code != 0 {
				t.Fatalf("update: %d\n%s%s", code, f.out, f.errb)
			}

			// The unit as the manager would read it. The service is started as a child
			// of this test, so three things are set for it that a unit would not:
			// a free port, no terminal runtime (it needs tmux), and the test's marker.
			raw, _ := os.ReadFile(f.p.Unit)
			s, _ := parseUnit(goos, string(raw))
			var env []string
			for _, kv := range svcVars(f.p, s) {
				env = append(env, kv[0]+"="+kv[1])
			}
			env = append(env, "FLEET_ADDR=127.0.0.1:0", "FLEET_RUNTIME=none")
			// The unit is the service's whole environment, so nothing the machine
			// running this test exports may reach it: a machine that has the opencode
			// switch in its own environment would make this pass without the unit.
			set := map[string]bool{}
			for _, kv := range env {
				set[strings.SplitN(kv, "=", 2)[0]] = true
			}
			for _, kv := range os.Environ() {
				if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "FLEET_") && !set[name] {
					env = append(env, name+"=")
				}
			}
			_, sc := startServe(t, env...)

			var addr string
			lines := make(chan string)
			go func() {
				for sc.Scan() {
					lines <- sc.Text()
				}
				close(lines)
			}()
			deadline := time.After(20 * time.Second)
		wait:
			for {
				select {
				case l, ok := <-lines:
					if !ok {
						t.Fatal("the service exited before it listened")
					}
					if m := listeningRe.FindStringSubmatch(l); m != nil {
						addr = m[1]
						break wait
					}
				case <-deadline:
					t.Fatal("the service did not start listening")
				}
			}

			req, _ := http.NewRequest("GET", "http://"+addr+"/v1/runtimes", nil)
			req.Header.Set("Authorization", "Bearer "+readToken(f.p))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var body struct {
				Items []struct {
					Runtime string `json:"runtime"`
					Status  string `json:"status"`
				} `json:"items"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.StatusCode != 200 {
				t.Fatalf("GET /v1/runtimes = %d, %v", resp.StatusCode, err)
			}
			found := false
			for _, it := range body.Items {
				if it.Runtime == "opencode" {
					found = true
					if it.Status != "available" {
						t.Errorf("opencode is listed %q after the update, want available", it.Status)
					}
				}
			}
			if !found {
				t.Errorf("/v1/runtimes does not list opencode after an update that kept its variables: %+v", body.Items)
			}
		})
	}
}

// ---- muster #483: macOS install keeps the unit's PATH ------------------------

// plistPath reads the PATH a plist sets and how many PATH keys it has.
func plistPath(unit string) (value string, keys int) {
	re := regexp.MustCompile(`<key>PATH</key>\s*<string>([^<]*)</string>`)
	ms := re.FindAllStringSubmatch(unit, -1)
	if len(ms) == 0 {
		return "", 0
	}
	return html.UnescapeString(ms[0][1]), len(ms)
}

// setUnitPath rewrites the unit's PATH to a value, the way an operator editing the
// plist would: the key stays where install put it.
func setUnitPath(t *testing.T, f *svcFixture, value string) {
	t.Helper()
	raw, err := os.ReadFile(f.p.Unit)
	if err != nil {
		t.Fatal(err)
	}
	old, keys := plistPath(string(raw))
	if keys != 1 {
		t.Fatalf("the unit has %d PATH keys, want 1:\n%s", keys, raw)
	}
	out := strings.Replace(string(raw), "<string>"+xmlEscape(old)+"</string>", "<string>"+xmlEscape(value)+"</string>", 1)
	if out == string(raw) {
		t.Fatalf("no PATH value to replace in:\n%s", raw)
	}
	if err := os.WriteFile(f.p.Unit, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}

// dropUnitPath removes the PATH key, as a unit an earlier release wrote has none.
func dropUnitPath(t *testing.T, f *svcFixture) {
	t.Helper()
	raw, err := os.ReadFile(f.p.Unit)
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`\t\t<key>PATH</key>\n\t\t<string>[^<]*</string>\n`)
	if !re.Match(raw) {
		t.Fatalf("the unit has no PATH to drop:\n%s", raw)
	}
	if err := os.WriteFile(f.p.Unit, re.ReplaceAll(raw, nil), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A first install on macOS writes a PATH that has the installing user's
// ~/.local/bin, then Homebrew's and the system directories, and writes it once.
// A second install changes nothing. doctor runs under it, as the unit will.
func TestServiceInstallWritesADefaultPathOnMacOS(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	raw, _ := os.ReadFile(f.p.Unit)
	got, keys := plistPath(string(raw))
	if keys != 1 {
		t.Fatalf("the unit has %d PATH keys, want 1:\n%s", keys, raw)
	}
	dirs := strings.Split(got, ":")
	if want := filepath.Join(f.env.Home, ".local", "bin"); dirs[0] != want {
		t.Errorf("PATH starts with %q, want %q: %s", dirs[0], want, got)
	}
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		if !contains(dirs, d) {
			t.Errorf("the default PATH lacks %s: %s", d, got)
		}
	}
	if !strings.Contains(f.out.String(), "path      the unit set none; wrote the default: "+got) {
		t.Errorf("install did not say it wrote the default:\n%s", f.out)
	}
	if !contains(f.mgr.doctorEnv, "PATH="+got) {
		t.Errorf("doctor did not run under the unit's PATH: %v", f.mgr.doctorEnv)
	}

	if code := f.run(t, "install"); code != 0 || !strings.Contains(f.out.String(), "Nothing to change") {
		t.Fatalf("a second install: %d\n%s%s", code, f.out, f.errb)
	}
	again, _ := os.ReadFile(f.p.Unit)
	if !bytes.Equal(raw, again) {
		t.Errorf("a second install rewrote the unit:\n%s\n--- then ---\n%s", raw, again)
	}
}

// The ask of #483: a PATH the operator set survives the update, byte for byte, and
// install says so. The value has the characters an XML escape and a carried value
// have to get through, and the update runs with no flags and then with one.
func TestServiceInstallKeepsAnOperatorPathByteForByte(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t, "--machine", "first"); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	custom := `/Users/op/bin:/opt/my tools/bin:/x&y/<z>:/usr/bin:/bin`
	setUnitPath(t, f, custom)
	before, _ := os.ReadFile(f.p.Unit)

	if code := f.run(t, "install"); code != 0 {
		t.Fatalf("update: %d\n%s%s", code, f.out, f.errb)
	}
	after, _ := os.ReadFile(f.p.Unit)
	if !bytes.Equal(before, after) {
		t.Errorf("the update changed a unit whose PATH was the operator's:\n%s\n--- then ---\n%s", before, after)
	}
	if got, keys := plistPath(string(after)); got != custom || keys != 1 {
		t.Errorf("PATH is %q (%d keys), want %q once", got, keys, custom)
	}
	if !strings.Contains(f.out.String(), "path      kept from the unit: "+custom) || !strings.Contains(f.out.String(), "unit      unchanged") {
		t.Errorf("install did not say it kept the PATH and changed nothing:\n%s", f.out)
	}
	if !contains(f.mgr.doctorEnv, "PATH="+custom) {
		t.Errorf("doctor did not run under the operator's PATH: %v", f.mgr.doctorEnv)
	}

	// A flag changes what it sets and nothing else.
	if code := f.run(t, "install", "--machine", "second"); code != 0 {
		t.Fatalf("flagged: %d\n%s%s", code, f.out, f.errb)
	}
	flagged, _ := os.ReadFile(f.p.Unit)
	if got, keys := plistPath(string(flagged)); got != custom || keys != 1 {
		t.Errorf("a flag took the PATH with it: %q (%d keys)\n%s", got, keys, flagged)
	}
	if !strings.Contains(string(flagged), "second") {
		t.Errorf("--machine did not win:\n%s", flagged)
	}
}

// A PATH the operator put somewhere else in the plist (a hand-edited file puts a
// key where it likes) is found, kept, and written once in install's own place.
func TestServiceInstallKeepsAPathWhereverTheOperatorPutIt(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	dropUnitPath(t, f)
	custom := "/Users/op/bin:/usr/bin"
	addToUnit(t, f, operatorVar{"PATH", custom}, operatorVar{"FLEET_EXTRA_DIR", "/var/extra"})
	if code := f.run(t, "install"); code != 0 {
		t.Fatalf("update: %d\n%s%s", code, f.out, f.errb)
	}
	unit, _ := os.ReadFile(f.p.Unit)
	if got, keys := plistPath(string(unit)); got != custom || keys != 1 {
		t.Errorf("PATH is %q (%d keys), want %q once:\n%s", got, keys, custom, unit)
	}
	if !strings.Contains(string(unit), "FLEET_EXTRA_DIR") {
		t.Errorf("a carried variable was lost beside the PATH:\n%s", unit)
	}
	if strings.Contains(f.out.String(), "carried   2 variable(s)") || strings.Contains(f.out.String(), "kept from the unit: FLEET_EXTRA_DIR, PATH") {
		t.Errorf("PATH is reported among the carried names (it has its own line):\n%s", f.out)
	}
}

// A unit an earlier release wrote has no PATH: the update gives it the default,
// which is what puts ~/.local/bin back on a service that lost it. An empty PATH
// reads as none.
func TestServiceInstallGivesAUnitWithoutAPathTheDefault(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	want, _ := plistPath(readUnitText(t, f.p.Unit))
	for name, edit := range map[string]func(){
		"no PATH key":   func() { dropUnitPath(t, f) },
		"an empty PATH": func() { setUnitPath(t, f, "") },
	} {
		edit()
		if code := f.run(t, "install"); code != 0 {
			t.Fatalf("%s: update: %d\n%s%s", name, code, f.out, f.errb)
		}
		got, keys := plistPath(readUnitText(t, f.p.Unit))
		if got != want || keys != 1 {
			t.Errorf("%s: PATH is %q (%d keys), want the default %q once", name, got, keys, want)
		}
		if !strings.Contains(f.out.String(), "unit      changed") || !strings.Contains(f.out.String(), "wrote the default") {
			t.Errorf("%s: install did not say it wrote the default:\n%s", name, f.out)
		}
	}
}

func readUnitText(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A systemd unit is not given a PATH: the user manager supplies the service's own,
// and one written into the unit would override it.
func TestServiceInstallWritesNoPathOnLinux(t *testing.T) {
	f := newSvcFixture(t, "linux")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	unit := readUnitText(t, f.p.Unit)
	if strings.Contains(unit, "PATH") {
		t.Errorf("the systemd unit sets a PATH:\n%s", unit)
	}
	for _, kv := range f.mgr.doctorEnv {
		if strings.HasPrefix(kv, "PATH=") {
			t.Errorf("doctor ran under a PATH on Linux: %v", f.mgr.doctorEnv)
		}
	}
	if strings.Contains(f.out.String(), "path      ") {
		t.Errorf("install reported a PATH on Linux:\n%s", f.out)
	}
	if code := f.run(t, "status"); code != 0 || strings.Contains(f.out.String(), "path ") {
		t.Errorf("status on Linux: exit %d\n%s", code, f.out)
	}
}

// status shows the PATH the unit sets, so a service that lost it or never had one
// is visible; a unit with none is said to have none, and is not a failure.
func TestServiceStatusShowsThePath(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	custom := "/Users/op/bin:/usr/bin"
	setUnitPath(t, f, custom)
	if code := f.run(t, "status"); code != 0 || !strings.Contains(f.out.String(), "path      ok       "+custom) {
		t.Errorf("status with a PATH: exit %d\n%s", code, f.out)
	}
	dropUnitPath(t, f)
	code := f.run(t, "status")
	if code != 0 || !strings.Contains(f.out.String(), "the unit sets none, so launchd's default applies ("+launchdDefaultPath+")") ||
		!strings.Contains(f.out.String(), filepath.Join(f.env.Home, ".local", "bin")) {
		t.Errorf("status without a PATH: exit %d\n%s", code, f.out)
	}
}

// The plist and the settings round-trip a PATH with the characters XML escapes.
func TestLaunchdPlistRoundTripsAPath(t *testing.T) {
	p := svcPaths{Bin: "/b/muster", ConfigDir: "/c", Config: "/c/config.json", StateDir: "/s", Log: "/s/l.log"}
	s := svcSettings{Machine: "m", Addr: "127.0.0.1:1", Tmux: "/t/tmux", Path: `/h o/.local/bin:/a&b:/<x>:/usr/bin`, Carried: [][2]string{{"LANG", "en_US.UTF-8"}}}
	got, bin := parseUnit("darwin", renderLaunchdPlist(p, s))
	if !reflect.DeepEqual(got, s) || bin != p.Bin {
		t.Errorf("parsed %+v %q, want %+v %q", got, bin, s, p.Bin)
	}
}
