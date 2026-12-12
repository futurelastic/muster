package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// muster #480: on a Mac with a GUI login launchd restores only gui/<uid>, so a
// Background unit is not back after a reboot, and a copy that does land in
// gui/<uid> makes the next bootstrap into user/<uid> fail. These tests run the
// real install, restore, status and uninstall against a fake launchctl that
// refuses what launchd refuses (see fakeManager).

// seq is the manager commands since the last reset, doctor and reads left out.
func (f *svcFixture) seq() string { return strings.Join(f.mgr.sequence(), "\n") }

func TestInstallWritesALoginItemThatRunsRestoreAtLogin(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	got, err := os.ReadFile(f.p.LoginUnit)
	if err != nil {
		t.Fatalf("no login item: %v", err)
	}
	item := string(got)
	// It calls launchctl itself and not the muster binary: after a rollback that binary
	// is the previous release's and has no `restore`, and a login item that depended on
	// it would stop working with it. The bootstrap is guarded, so a login with the unit
	// already loaded is a no-op.
	for _, want := range []string{
		"<string>" + svcLoginLabel + "</string>",
		"<string>/bin/sh</string>\n\t\t<string>-c</string>",
		`/bin/launchctl print "user/$uid/` + svcLabel + `" &gt;/dev/null 2&gt;&amp;1 || `,
		`exec /bin/launchctl bootstrap "user/$uid" '` + f.p.Unit + `'`,
		"<key>RunAtLoad</key>\n\t<true/>",
	} {
		if !strings.Contains(item, want) {
			t.Errorf("login item lacks %q:\n%s", want, item)
		}
	}
	// What makes launchd load it into gui/<uid> at login is the ABSENCE of the
	// session-type limit; and it must run once, not be kept alive.
	for _, bad := range []string{"LimitLoadToSessionType", "KeepAlive", "AbandonProcessGroup"} {
		if strings.Contains(item, bad) {
			t.Errorf("login item must not carry %s:\n%s", bad, item)
		}
	}
	// The unit itself is still a Background job.
	if unit, _ := os.ReadFile(f.p.Unit); !strings.Contains(string(unit), "<key>LimitLoadToSessionType</key>\n\t<string>Background</string>") {
		t.Errorf("the unit lost its Background limit:\n%s", unit)
	}
	if !strings.Contains(f.out.String(), "login") || !strings.Contains(f.out.String(), f.p.LoginUnit) {
		t.Errorf("install did not report the login item:\n%s", f.out)
	}
	// It is written, never loaded: loading it would run `restore` beside this install.
	if strings.Contains(f.seq(), svcLoginLabel) || strings.Contains(f.seq(), f.p.LoginUnit) {
		t.Errorf("install loaded the login item:\n%s", f.seq())
	}

	// A second run changes nothing, the login item included.
	f.mgr.reset()
	if code := f.install(t); code != 0 {
		t.Fatalf("second install: %d\n%s%s", code, f.out, f.errb)
	}
	if !strings.Contains(f.out.String(), "login     unchanged") || !strings.Contains(f.out.String(), "Nothing to change") {
		t.Errorf("second run:\n%s", f.out)
	}
}

func TestLinuxWritesNoLoginItem(t *testing.T) {
	f := newSvcFixture(t, "linux")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	if f.p.LoginUnit != "" {
		t.Errorf("a Linux layout has no login item, got %q", f.p.LoginUnit)
	}
	for _, line := range strings.Split(f.out.String(), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "login ") {
			t.Errorf("a Linux install reported a login item: %q", line)
		}
	}
}

// The failed update in the issue: the unit sits in gui/<uid>, and install must
// move it before it bootstraps, instead of failing with "did not come up healthy".
func TestInstallMovesACopyLoadedInTheGuiDomain(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	// An update ran while the unit was loaded only in gui/<uid>.
	f.mgr.loaded, f.mgr.active, f.mgr.guiLoaded = false, false, true
	if err := os.WriteFile(f.exe, []byte("binary v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.mgr.reset()
	if code := f.install(t); code != 0 {
		t.Fatalf("install with a gui copy: %d\n%s%s", code, f.out, f.errb)
	}
	seq := f.seq()
	out := "launchctl bootout gui/501/" + svcLabel
	in := "launchctl bootstrap user/501 " + f.p.Unit
	if !strings.Contains(seq, out) || !strings.Contains(seq, in) || strings.Index(seq, out) > strings.Index(seq, in) {
		t.Errorf("the gui copy must be booted out before the bootstrap:\n%s", seq)
	}
	if f.mgr.guiLoaded || !f.mgr.loaded || !f.mgr.active {
		t.Errorf("after the move: gui=%v user loaded=%v active=%v", f.mgr.guiLoaded, f.mgr.loaded, f.mgr.active)
	}
	for _, want := range []string{"domain", "moved out of gui/501 into user/501", "serverContext", "health    ok"} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("install did not say %q:\n%s", want, f.out)
		}
	}
}

func TestInstallSaysWhenTheGuiCopyWillNotGo(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	f.mgr.guiLoaded, f.mgr.stubborn = true, true
	code := f.install(t)
	if code != 1 || !strings.Contains(f.errb.String(), "loaded in gui/501") || !strings.Contains(f.errb.String(), "launchctl bootout gui/501/"+svcLabel) {
		t.Errorf("exit %d, stderr: %s", code, f.errb)
	}
	if strings.Contains(f.seq(), "launchctl bootstrap user/") {
		t.Errorf("bootstrapped into user/ over a copy that is still in gui/:\n%s", f.seq())
	}
}

func TestInstallNoStartLeavesBothDomainsAlone(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	f.mgr.guiLoaded = true
	if code := f.install(t, "--no-start"); code != 0 {
		t.Fatalf("install --no-start: %d\n%s%s", code, f.out, f.errb)
	}
	if got := f.mgr.sequence(); len(got) != 1 || got[0] != "doctor" {
		t.Errorf("--no-start touched the manager: %v", got)
	}
	if _, err := os.Stat(f.p.LoginUnit); err != nil {
		t.Errorf("--no-start still writes the files, the login item included: %v", err)
	}
}

func TestRestore(t *testing.T) {
	type step struct {
		name     string
		goos     string
		setup    func(f *svcFixture)
		wantCode int
		seqHas   []string
		seqNot   []string
		outHas   []string
	}
	start := "launchctl bootstrap user/501 "
	for _, tc := range []step{
		{
			name: "after a reboot nothing is loaded: it is bootstrapped into user/<uid>", goos: "darwin",
			setup:  func(f *svcFixture) { f.mgr.loaded, f.mgr.active = false, false },
			seqHas: []string{start}, seqNot: []string{"bootout"},
			outHas: []string{"service   changed    started", "health    ok"},
		},
		{
			name: "loaded but stopped: kickstarted, not reloaded", goos: "darwin",
			setup:  func(f *svcFixture) { f.mgr.active = false },
			seqHas: []string{"launchctl kickstart -k user/501/" + svcLabel}, seqNot: []string{"bootstrap", "bootout"},
			outHas: []string{"started"},
		},
		{
			name: "already loaded and running: nothing to change", goos: "darwin",
			setup:  func(f *svcFixture) {},
			seqNot: []string{"bootstrap", "bootout", "kickstart"},
			outHas: []string{"service   unchanged  running", "Nothing to change"},
		},
		{
			name: "a copy in gui/<uid> is moved, said aloud", goos: "darwin",
			setup:  func(f *svcFixture) { f.mgr.loaded, f.mgr.active, f.mgr.guiLoaded = false, false, true },
			seqHas: []string{"launchctl bootout gui/501/" + svcLabel, start},
			outHas: []string{"moved out of gui/501 into user/501"},
		},
		{
			name: "linux: registered but stopped is started", goos: "linux",
			setup:  func(f *svcFixture) { f.mgr.active = false },
			seqHas: []string{"systemctl --user start muster.service"},
			outHas: []string{"started"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSvcFixture(t, tc.goos)
			if code := f.install(t); code != 0 {
				t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
			}
			unitBefore, _ := os.ReadFile(f.p.Unit)
			tc.setup(f)
			f.mgr.reset()
			if code := f.run(t, "restore"); code != tc.wantCode {
				t.Fatalf("restore exit %d, want %d\n%s%s", code, tc.wantCode, f.out, f.errb)
			}
			seq := f.seq()
			for _, w := range tc.seqHas {
				if !strings.Contains(seq, w) {
					t.Errorf("sequence lacks %q:\n%s", w, seq)
				}
			}
			for _, w := range tc.seqNot {
				if strings.Contains(seq, w) {
					t.Errorf("sequence has %q:\n%s", w, seq)
				}
			}
			for _, w := range tc.outHas {
				if !strings.Contains(f.out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, f.out)
				}
			}
			// restore writes no file: it is safe at any time and as often as you like.
			if unitAfter, _ := os.ReadFile(f.p.Unit); string(unitAfter) != string(unitBefore) {
				t.Error("restore rewrote the unit")
			}
			if !f.mgr.loaded || !f.mgr.active || f.mgr.guiLoaded {
				t.Errorf("after restore: user loaded=%v active=%v gui=%v", f.mgr.loaded, f.mgr.active, f.mgr.guiLoaded)
			}
			if strings.Contains(seq, "doctor") {
				t.Errorf("restore ran doctor, which is install's step:\n%s", seq)
			}
		})
	}
}

func TestRestoreRefusesWhatIsNotInstalledAndReportsWhatNeverComesUp(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.run(t, "restore"); code != 1 || !strings.Contains(f.errb.String(), "not installed as a service") || len(f.mgr.sequence()) != 0 {
		t.Errorf("before install: exit %d, stderr %q, calls %v", code, f.errb, f.mgr.sequence())
	}
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	// The address the unit names has nothing listening.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	if code := f.run(t, "install", "--addr", dead, "--tmux", f.tmux, "--no-start"); code != 0 {
		t.Fatalf("install --no-start: %d\n%s%s", code, f.out, f.errb)
	}
	f.env.HealthWait = 100 * time.Millisecond
	f.mgr.loaded, f.mgr.active = false, false
	if code := f.run(t, "restore"); code != 1 || !strings.Contains(f.errb.String(), "did not become healthy") || !strings.Contains(f.errb.String(), "muster.log") {
		t.Errorf("an unhealthy restore: exit %d, stderr %q", code, f.errb)
	}
}

func TestStatusNamesAGuiCopyAndAMissingLoginItem(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	if code := f.run(t, "status"); code != 0 || !strings.Contains(f.out.String(), "domain    ok") || !strings.Contains(f.out.String(), "login     ok") {
		t.Fatalf("a healthy install: exit %d\n%s", code, f.out)
	}

	// The unit is in gui/<uid> and not in user/<uid>.
	f.mgr.loaded, f.mgr.active, f.mgr.guiLoaded = false, false, true
	code := f.run(t, "status")
	if code != 1 || !strings.Contains(f.out.String(), "domain    NOT OK   loaded in gui/501, not user/501") || !strings.Contains(f.out.String(), "muster service restore") {
		t.Errorf("a gui copy: exit %d\n%s", code, f.out)
	}

	// An install from before the login item: it works until the next reboot.
	f.mgr.loaded, f.mgr.active, f.mgr.guiLoaded = true, true, false
	if err := os.Remove(f.p.LoginUnit); err != nil {
		t.Fatal(err)
	}
	code = f.run(t, "status")
	if code != 1 || !strings.Contains(f.out.String(), "login     NOT OK") || !strings.Contains(f.out.String(), "muster service install") {
		t.Errorf("no login item: exit %d\n%s", code, f.out)
	}
}

func TestUninstallRemovesTheGuiCopyAndTheLoginItem(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	// launchd has run the login item at a login, so it is loaded in gui/<uid>, and a
	// copy of the unit is there too.
	f.mgr.loginInGUI, f.mgr.guiLoaded, f.mgr.loaded, f.mgr.active = true, true, false, false
	f.mgr.reset()
	if code := f.run(t, "uninstall"); code != 0 {
		t.Fatalf("uninstall: %d\n%s%s", code, f.out, f.errb)
	}
	if f.mgr.guiLoaded || f.mgr.loginInGUI || f.mgr.loaded {
		t.Errorf("still loaded: gui copy=%v login item=%v user=%v", f.mgr.guiLoaded, f.mgr.loginInGUI, f.mgr.loaded)
	}
	for _, gone := range []string{f.p.Unit, f.p.LoginUnit} {
		if _, err := os.Stat(gone); err == nil {
			t.Errorf("%s is still there", gone)
		}
	}
	for _, want := range []string{"domain    removed", "login     removed"} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("uninstall did not say %q:\n%s", want, f.out)
		}
	}
	// Again: nothing is there, and that is not an error.
	if code := f.run(t, "uninstall"); code != 0 || !strings.Contains(f.out.String(), "login     absent") {
		t.Errorf("second uninstall: exit %d\n%s", code, f.out)
	}
}

func TestServiceDomainRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    serviceDomains
		want rowStatus
		has  string
	}{
		{"a copy in gui/<uid> is a warning that names the fix", serviceDomains{UID: 501, GUI: true}, statusWarn, "muster service restore"},
		{"a copy in gui/<uid> with the session server running is still only a warning", serviceDomains{UID: 501, GUI: true, Server: serverRunning}, statusWarn, "muster service restore"},
		{"a copy in gui/<uid> and a server that could not be asked about is a warning", serviceDomains{UID: 501, GUI: true, Server: serverUnknown}, statusWarn, "muster service restore"},
		{"in both, a missing server is not the failure: the Background copy serves", serviceDomains{UID: 501, GUI: true, User: true, Server: serverAbsent}, statusWarn, "gui/501"},
		// muster #567: the service is in the desktop context and has no server to
		// create into, so every create is refused. Nothing else shows it.
		{"a copy in gui/<uid> with no session server FAILS and names the fix", serviceDomains{UID: 501, GUI: true, Server: serverAbsent}, statusFail, "muster service restore"},
		{"in both, the gui copy is what is wrong", serviceDomains{UID: 501, GUI: true, User: true}, statusWarn, "gui/501"},
		{"only in user/<uid> is right", serviceDomains{UID: 501, User: true}, statusPass, "user/501"},
		{"loaded nowhere is a skip, so the row exists wherever launchd does", serviceDomains{UID: 501}, statusSkip, "not loaded in either"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := judgeServiceDomain(tc.d)
			if row.ID != "service.domain" || row.Status != tc.want || !strings.Contains(row.Summary+row.Detail, tc.has) {
				t.Errorf("row %+v, want %s containing %q", row, tc.want, tc.has)
			}
		})
	}
}

// The row is there on every macOS host, so that `--skip=service.domain` means the
// same on all of them. It fails only for a copy in gui/<uid> with no session server
// (muster #567); install skips it, being the command that moves the copy.
func TestServiceDomainRowSitsInTheRun(t *testing.T) {
	old := doctorServiceDomain
	defer func() { doctorServiceDomain = old }()
	doctorServiceDomain = func(func(string) string) (serviceDomains, bool) { return serviceDomains{UID: 501, GUI: true}, true }
	rows := runChecks(context.Background(), testDoctorEnv(nil))
	if row := rowByID(t, rows, "service.domain"); row.Status != statusWarn {
		t.Errorf("through runChecks: %+v", row)
	}

	doctorServiceDomain = func(func(string) string) (serviceDomains, bool) { return serviceDomains{UID: 501}, true }
	if row := rowByID(t, runChecks(context.Background(), testDoctorEnv(nil)), "service.domain"); row.Status != statusSkip {
		t.Errorf("loaded nowhere: %+v", row)
	}
	env := testDoctorEnv(nil)
	env.Skip = map[string]bool{"service.domain": true}
	if row := rowByID(t, runChecks(context.Background(), env), "service.domain"); row.Status != statusSkip || !strings.Contains(row.Summary, "--skip") {
		t.Errorf("--skip: %+v", row)
	}

	// The failing state fails the run, and --skip still hides it.
	doctorServiceDomain = func(func(string) string) (serviceDomains, bool) {
		return serviceDomains{UID: 501, GUI: true, Server: serverAbsent}, true
	}
	if row := rowByID(t, runChecks(context.Background(), testDoctorEnv(nil)), "service.domain"); row.Status != statusFail {
		t.Errorf("a gui copy with no server: %+v", row)
	}
	if row := rowByID(t, runChecks(context.Background(), env), "service.domain"); row.Status != statusSkip {
		t.Errorf("--skip of the failing row: %+v", row)
	}

	// A host that is not macOS has no such row (as service.task has none off Windows).
	doctorServiceDomain = func(func(string) string) (serviceDomains, bool) { return serviceDomains{}, false }
	for _, r := range runChecks(context.Background(), testDoctorEnv(nil)) {
		if r.ID == "service.domain" {
			t.Errorf("a host with no launchd got the row: %+v", r)
		}
	}
}

// Booting out a gui/<uid> job that does not abandon its process group takes the
// session server and every session with it. The service never does that on purpose,
// so it refuses, changes nothing and names the command for the person who accepts it.
func TestAGuiCopyThatWouldEndTheSessionsIsNotMoved(t *testing.T) {
	for _, verb := range []string{"install", "restore", "uninstall"} {
		t.Run(verb, func(t *testing.T) {
			f := newSvcFixture(t, "darwin")
			if code := f.install(t); code != 0 {
				t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
			}
			f.mgr.loaded, f.mgr.active, f.mgr.guiLoaded, f.mgr.guiLeaves = false, false, true, true
			f.mgr.reset()
			// install refuses before its first write (status 3: the release installer
			// then skips its rollback); the others are plain failures.
			var code, want int
			if verb == "install" {
				code, want = f.install(t), svcExitNothingChanged
			} else {
				code, want = f.run(t, verb), 1
			}
			msg := f.errb.String()
			if code != want || !strings.Contains(msg, "end every session") || !strings.Contains(msg, "launchctl bootout gui/501/"+svcLabel) {
				t.Errorf("exit %d, stderr: %s", code, msg)
			}
			if strings.Contains(f.seq(), "bootout") || strings.Contains(f.seq(), "bootstrap") {
				t.Errorf("it changed launchd anyway:\n%s", f.seq())
			}
			if !f.mgr.guiLoaded {
				t.Error("the gui copy is gone")
			}
			if _, err := os.Stat(f.p.Unit); err != nil {
				t.Errorf("the unit file was touched: %v", err)
			}
		})
	}
}

// The login item bootstraps the same file at a login. If it gets there between an
// update's unload and load, the update's own bootstrap is refused, and the unit is
// loaded from what is on disk, so that is not a failure.
func TestABootstrapRefusedBecauseTheUnitIsAlreadyLoadedIsNotAFailure(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	f.mgr.loaded, f.mgr.active = false, false
	f.mgr.failOn, f.mgr.loadsOnFailure = "launchctl bootstrap user/", true
	if code := f.run(t, "restore"); code != 0 {
		t.Fatalf("restore: %d\n%s%s", code, f.out, f.errb)
	}
	// ... but a refusal with nothing loaded afterwards is.
	f.mgr.loaded, f.mgr.active, f.mgr.loadsOnFailure = false, false, false
	if code := f.run(t, "restore"); code != 1 || !strings.Contains(f.errb.String(), "launchctl bootstrap") {
		t.Errorf("a bootstrap that loaded nothing: exit %d, stderr %s", code, f.errb)
	}
}

func TestLoginItemIsWrittenOnlyOnceDoctorPasses(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	f.mgr.doctorFail = true
	if code := f.install(t); code != 1 {
		t.Fatalf("install with a failing doctor: exit %d\n%s%s", code, f.out, f.errb)
	}
	if _, err := os.Stat(f.p.LoginUnit); err == nil {
		t.Error("a unit doctor rejected has a login item that would start it at the next login")
	}
	f.mgr.doctorFail = false
	if code := f.install(t, "--no-start"); code != 0 {
		t.Fatalf("install --no-start: %d\n%s%s", code, f.out, f.errb)
	}
	if _, err := os.Stat(f.p.LoginUnit); err != nil {
		t.Errorf("--no-start writes every file once doctor passes, the login item included: %v", err)
	}
}

func TestRestoreOnLinuxReloadsTheManagerBeforeItStarts(t *testing.T) {
	f := newSvcFixture(t, "linux")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	f.mgr.active = false
	f.mgr.reset()
	if code := f.run(t, "restore"); code != 0 {
		t.Fatalf("restore: %d\n%s%s", code, f.out, f.errb)
	}
	seq := f.seq()
	reload, start := strings.Index(seq, "daemon-reload"), strings.Index(seq, "--user start")
	if reload < 0 || start < 0 || reload > start {
		t.Errorf("a unit edited by hand must be read again before it is started:\n%s", seq)
	}
}

func TestShQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/h/Library/LaunchAgents/x.plist": `'/h/Library/LaunchAgents/x.plist'`,
		"/h/it's here/x.plist":            `'/h/it'\''s here/x.plist'`,
		"/h/a b/$HOME/`x`":                "'/h/a b/$HOME/`x`'",
	} {
		if got := shQuote(in); got != want {
			t.Errorf("shQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

// muster #567: a unit that lost LimitLoadToSessionType=Background cannot be
// bootstrapped into user/<uid> from any shell (launchd answers with an I/O error), so it
// stays in gui/<uid>. restore writes the key back, and only that.
func TestWithBackgroundLimit(t *testing.T) {
	const head = "<?xml version=\"1.0\"?>\n<plist version=\"1.0\">\n<dict>\n\t<key>Label</key>\n\t<string>x</string>\n"
	const tail = "\t<key>RunAtLoad</key>\n\t<true/>\n</dict>\n</plist>\n"
	limit := func(v string) string { return "\t<key>LimitLoadToSessionType</key>\n\t<string>" + v + "</string>\n" }
	for name, tc := range map[string]struct {
		in, want string
		changed  bool
	}{
		"missing: added before the end of the dict": {head + tail, head + tail[:0] + "\t<key>RunAtLoad</key>\n\t<true/>\n" + limit("Background") + "</dict>\n</plist>\n", true},
		"wrong value: replaced":                     {head + limit("Aqua") + tail, head + limit("Background") + tail, true},
		"present: untouched":                        {head + limit("Background") + tail, head + limit("Background") + tail, false},
		"no dict to place it in: untouched":         {"not a plist", "not a plist", false},
		"another shape: untouched":                  {head + "\t<key>LimitLoadToSessionType</key>\n\t<array/>\n" + tail, head + "\t<key>LimitLoadToSessionType</key>\n\t<array/>\n" + tail, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, changed := withBackgroundLimit(tc.in)
			if got != tc.want || changed != tc.changed {
				t.Errorf("changed=%v want %v\n got: %q\nwant: %q", changed, tc.changed, got, tc.want)
			}
		})
	}
	if unitLimitsToBackground(head+tail) || unitLimitsToBackground(head+limit("Aqua")+tail) || !unitLimitsToBackground(head+limit("Background")+tail) {
		t.Error("unitLimitsToBackground misreads the key")
	}
	// What install writes is what the check accepts.
	f := newSvcFixture(t, "darwin")
	if !unitLimitsToBackground(renderLaunchdPlist(f.p, svcSettings{Machine: "m", Addr: "127.0.0.1:1", Tmux: "/x/tmux"})) {
		t.Error("the unit install writes does not pass its own check")
	}
}

// stripLimit takes the key out of the installed unit, the way the incident's rewrite did.
func stripLimit(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(raw), unitLimitLine, "", 1)
	if text == string(raw) {
		t.Fatal("the unit has no limit line to strip")
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return text
}

// restore from a unit with no key: it writes the key back before it loads, nothing
// else in the unit moves, and the move out of gui/<uid> then goes through.
func TestRestorePutsTheBackgroundLimitBack(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	stripped := stripLimit(t, f.p.Unit)
	f.mgr.loaded, f.mgr.active, f.mgr.guiLoaded = false, false, true
	f.mgr.reset()
	if code := f.run(t, "restore"); code != 0 {
		t.Fatalf("restore: %d\n%s%s", code, f.out, f.errb)
	}
	got, _ := os.ReadFile(f.p.Unit)
	want, changed := withBackgroundLimit(stripped)
	if string(got) != want || !changed || !unitLimitsToBackground(string(got)) {
		t.Errorf("the unit after restore:\n%s", got)
	}
	if !strings.Contains(f.out.String(), "unit") || !strings.Contains(f.out.String(), "LimitLoadToSessionType=Background") {
		t.Errorf("restore did not say it:\n%s", f.out)
	}
	if f.mgr.guiLoaded || !f.mgr.loaded {
		t.Errorf("the unit was not moved: gui=%v loaded=%v", f.mgr.guiLoaded, f.mgr.loaded)
	}
	// With the key already there restore writes no file, as before.
	f.mgr.reset()
	before, _ := os.ReadFile(f.p.Unit)
	if code := f.run(t, "restore"); code != 0 {
		t.Fatalf("second restore: %d\n%s%s", code, f.out, f.errb)
	}
	if after, _ := os.ReadFile(f.p.Unit); string(after) != string(before) || strings.Contains(f.out.String(), "LimitLoadToSessionType") {
		t.Errorf("a unit with the key was written:\n%s", f.out)
	}
}

// install rewrites the whole unit, so a unit that lost the key comes back with it.
func TestInstallRewritesAUnitThatLostTheBackgroundLimit(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	stripLimit(t, f.p.Unit)
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	if raw, _ := os.ReadFile(f.p.Unit); !unitLimitsToBackground(string(raw)) {
		t.Errorf("the unit still lacks the key:\n%s", raw)
	}
}

// A refused bootstrap names the missing key as the cause: it is the one reason a person
// would not guess from "Input/output error".
func TestARefusedBootstrapNamesAMissingBackgroundLimit(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	f.mgr.loaded, f.mgr.active = false, false
	f.mgr.failOn = "launchctl bootstrap user/"
	err := f.env.load(context.Background(), f.p)
	if err == nil || strings.Contains(err.Error(), "LimitLoadToSessionType") {
		t.Fatalf("with the key present: %v", err)
	}
	stripLimit(t, f.p.Unit)
	err = f.env.load(context.Background(), f.p)
	if err == nil || !strings.Contains(err.Error(), "LimitLoadToSessionType=Background") || !strings.Contains(err.Error(), "muster service restore") {
		t.Errorf("with the key missing: %v", err)
	}
}

func TestStatusFlagsAUnitWithNoBackgroundLimit(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	f.run(t, "status")
	if !strings.Contains(f.out.String(), "limit     ok") {
		t.Errorf("status with the key:\n%s", f.out)
	}
	stripLimit(t, f.p.Unit)
	if code := f.run(t, "status"); code != 1 || !strings.Contains(f.out.String(), "limit     NOT OK") || !strings.Contains(f.out.String(), "LimitLoadToSessionType=Background") {
		t.Errorf("status without it: exit %d\n%s", code, f.out)
	}
}

func TestServiceUnitRow(t *testing.T) {
	for name, tc := range map[string]struct {
		u    unitLimit
		want rowStatus
	}{
		"no unit is a skip, so the row exists on every macOS host": {unitLimit{}, statusSkip},
		"the key is there":                       {unitLimit{Present: true, Limited: true}, statusPass},
		"the key is gone: a fail naming the fix": {unitLimit{Present: true}, statusFail},
	} {
		t.Run(name, func(t *testing.T) {
			row := judgeServiceUnit(tc.u)
			if row.ID != "service.unit" || row.Status != tc.want {
				t.Errorf("row %+v, want %s", row, tc.want)
			}
			if tc.want == statusFail && !strings.Contains(row.Summary+row.Detail, "muster service restore") {
				t.Errorf("a fail must name the fix: %+v", row)
			}
		})
	}
	old := doctorServiceUnit
	defer func() { doctorServiceUnit = old }()
	doctorServiceUnit = func() (unitLimit, bool) { return unitLimit{Present: true}, true }
	if row := rowByID(t, runChecks(context.Background(), testDoctorEnv(nil)), "service.unit"); row.Status != statusFail {
		t.Errorf("through runChecks: %+v", row)
	}
	doctorServiceUnit = func() (unitLimit, bool) { return unitLimit{}, false }
	for _, r := range runChecks(context.Background(), testDoctorEnv(nil)) {
		if r.ID == "service.unit" {
			t.Errorf("a host with no launchd got the row: %+v", r)
		}
	}
}

// Install is the command that moves the copy, so the doctor it runs first must not
// stop it on the row that fails for a copy in gui/<uid> (muster #567).
func TestInstallRunsDoctorWithTheServiceDomainRowSkippedOnMacOnly(t *testing.T) {
	for goos, want := range map[string]bool{"darwin": true, "linux": false} {
		f := newSvcFixture(t, goos)
		if code := f.install(t); code != 0 {
			t.Fatalf("%s install: %d\n%s%s", goos, code, f.out, f.errb)
		}
		got := strings.Contains(strings.Join(f.mgr.doctorArgs, " "), "--skip=service.domain")
		if got != want {
			t.Errorf("%s: doctor args %v, skip=%v want %v", goos, f.mgr.doctorArgs, got, want)
		}
	}
}

// The refusal for a copy that cannot be moved used to come from the load, after the
// binary was replaced; the copy's own restart then ran the new build in the desktop
// context. It is found first now.
func TestAnUnmovableGuiCopyIsRefusedBeforeTheBinaryIsReplaced(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	if code := f.install(t); code != 0 {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	f.mgr.loaded, f.mgr.active, f.mgr.guiLoaded, f.mgr.guiLeaves = false, false, true, true
	installed, _ := os.ReadFile(f.p.Bin)
	if err := os.WriteFile(f.exe, []byte("binary v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := f.install(t); code != svcExitNothingChanged {
		t.Fatalf("install: %d\n%s%s", code, f.out, f.errb)
	}
	if got, _ := os.ReadFile(f.p.Bin); string(got) != string(installed) {
		t.Errorf("the installed binary was replaced: %q", got)
	}
}

// probeTmuxServer says "absent" only for the multiplexer's own "no server" answer,
// and always names the server (-L), so it can never land on the one the caller sits in.
func TestProbeTmuxServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in multiplexer is a shell script, and only macOS and Linux have a session server to ask")
	}
	script := func(body string) string {
		p := filepath.Join(t.TempDir(), "tmux")
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	args := filepath.Join(t.TempDir(), "args")
	for name, tc := range map[string]struct {
		body string
		want serverState
	}{
		"it answers":                   {`echo "$@" >` + args + `; echo '$0'`, serverRunning},
		"no server":                    {`echo "no server running on /tmp/tmux-1/muster-ab" >&2; exit 1`, serverAbsent},
		"no socket":                    {`echo "error connecting to /tmp/tmux-1/x (No such file or directory)" >&2; exit 1`, serverAbsent},
		"any other failure is unknown": {`echo "server exited unexpectedly" >&2; exit 1`, serverUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			if got := probeTmuxServer(script(tc.body), "muster-ab"); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
	if b, _ := os.ReadFile(args); !strings.HasPrefix(string(b), "-L muster-ab list-sessions") {
		t.Errorf("the probe did not name the server first: %q", b)
	}
	if got := probeTmuxServer("", "muster-ab"); got != serverUnknown {
		t.Errorf("no binary: %v", got)
	}
	if got := probeTmuxServer(filepath.Join(t.TempDir(), "missing"), "x"); got != serverUnknown {
		t.Errorf("a binary that cannot run: %v", got)
	}
}

// A doctor run from a shell has none of the unit's variables; the server it asks
// about is the one the installed unit names, not a default that was never used.
func TestSessionServerComesFromTheUnitWhenTheShellHasNone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	p, err := svcLayout(hostOS(), home)
	if err != nil {
		t.Skip(err)
	}
	if err := os.MkdirAll(filepath.Dir(p.Unit), 0o755); err != nil {
		t.Fatal(err)
	}
	unit := renderSystemdUnit(p, svcSettings{Machine: "m", Addr: "127.0.0.1:1", Tmux: "/opt/x/tmux"})
	if hostOS() == "darwin" {
		unit = renderLaunchdPlist(p, svcSettings{Machine: "m", Addr: "127.0.0.1:1", Tmux: "/opt/x/tmux"})
	}
	if err := os.WriteFile(p.Unit, []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	none := func(string) string { return "" }
	bin, name := sessionServerOf(none)
	if bin != "/opt/x/tmux" || name != tmuxServerName(p.StateDir, "") {
		t.Errorf("from the unit: bin %q name %q (want /opt/x/tmux, %q)", bin, name, tmuxServerName(p.StateDir, ""))
	}
	// What the environment sets wins.
	env := map[string]string{"FLEET_TMUX_BIN": "/e/tmux", "FLEET_STATE_DIR": "/e/state", "FLEET_TMUX_SERVER": "mine"}
	if bin, name := sessionServerOf(func(k string) string { return env[k] }); bin != "/e/tmux" || name != "mine" {
		t.Errorf("from the environment: bin %q name %q", bin, name)
	}
}
