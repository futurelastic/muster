package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/statusline"
)

// muster #577: the opt-in to relaying the engine's status line, and the plan
// figures that come back through it.

const testRelayExe = "/opt/muster dir/muster"

var statusLineNow = time.Unix(1785760000, 0)

func relayDriver(t *testing.T, f *fakeMux, exe string, defaultOn bool, opts ...Option) (*Driver, string) {
	t.Helper()
	return specDriver(t, f, append([]Option{WithStatusLineRelay(exe, defaultOn)}, opts...)...)
}

// settingsArgs is every value the command line gives the CLI's --settings.
func settingsArgs(argv []string) []string {
	var out []string
	for i := 0; i < len(argv)-1; i++ {
		if argv[i] == "--settings" {
			out = append(out, argv[i+1])
		}
	}
	return out
}

func readRelaySettings(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(readAgentFile(t, path)), &doc); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return doc
}

func TestStatusLine_OffByDefaultTheServiceChangesNothingAboutTheStatusLine(t *testing.T) {
	f := twoSessions()
	d, stateDir := relayDriver(t, f, testRelayExe, false)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Name: "plain", Cwd: "/work/x"}); err != nil {
		t.Fatal(err)
	}
	argv := agentArgv(newSessionArgv(f))
	if got := settingsArgs(argv); len(got) != 0 {
		t.Errorf("a session that did not opt in got --settings %v", got)
	}
	if strings.Contains(strings.Join(argv, " "), "statusLine") || strings.Contains(strings.Join(argv, " "), "statusline-relay") {
		t.Errorf("the status line reached the command line: %v", argv)
	}
	if _, err := os.Stat(filepath.Join(stateDir, statusLineDirName)); !os.IsNotExist(err) {
		t.Errorf("a session that did not opt in left a relay directory: %v", err)
	}
}

func TestStatusLine_OffLeavesTheCreatesOwnSettingsExactlyAsTheyWere(t *testing.T) {
	f := twoSessions()
	d, _ := relayDriver(t, f, testRelayExe, false)
	_, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
		Name: "plain", Cwd: "/work/x", PermissionMode: fleet.PermissionModeBypass,
		Settings: json.RawMessage(`{"skipDangerousModePermissionPrompt": true}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := settingsArgs(agentArgv(newSessionArgv(f)))
	if len(got) != 1 || got[0] != `{"skipDangerousModePermissionPrompt":true}` {
		t.Errorf("--settings = %v, want the create's own, compacted", got)
	}
}

func TestStatusLine_OptInPutsTheRelayInTheOnlySettingsFile(t *testing.T) {
	f := twoSessions()
	d, stateDir := relayDriver(t, f, testRelayExe, false)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
		Name: "relayed", Cwd: "/work/x", StatusLinePlanLimits: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	argv := agentArgv(newSessionArgv(f))
	got := settingsArgs(argv)
	if len(got) != 1 {
		t.Fatalf("--settings given %d times: %v (the CLI applies none of several)", len(got), got)
	}
	if !strings.HasPrefix(got[0], filepath.Join(stateDir, statusLineDirName)) {
		t.Errorf("--settings %q is not a file under the state directory's statusline directory", got[0])
	}
	if info, err := os.Stat(got[0]); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("settings file: %v %v, want owner-only", info, err)
	}
	doc := readRelaySettings(t, got[0])
	var line struct{ Type, Command string }
	if err := json.Unmarshal(doc["statusLine"], &line); err != nil || line.Type != "command" {
		t.Fatalf("statusLine = %s (%v)", doc["statusLine"], err)
	}
	dir := filepath.Dir(got[0])
	want := "'" + testRelayExe + "' statusline-relay --dir '" + dir + "' --credential 'default'"
	if line.Command != want {
		t.Errorf("command =\n  %s\nwant\n  %s", line.Command, want)
	}
	if strings.Contains(line.Command, "--isolated") {
		t.Errorf("an ordinary session's relay was told it is isolated: %s", line.Command)
	}
}

func TestStatusLine_TheRelayIsToldWhenTheSessionReadsOnlyTheProjectsSettings(t *testing.T) {
	f := twoSessions()
	d, _ := relayDriver(t, f, testRelayExe, true)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
		Name: "iso", Cwd: "/work/x", IsolateConfiguration: true,
	}); err != nil {
		t.Fatal(err)
	}
	argv := agentArgv(newSessionArgv(f))
	doc := readRelaySettings(t, settingsArgs(argv)[0])
	if !strings.Contains(string(doc["statusLine"]), "--isolated") {
		t.Errorf("statusLine = %s, want --isolated", doc["statusLine"])
	}
	if _, ok := flagValue(argv, "--setting-sources"); !ok {
		t.Errorf("the isolation flags were lost: %v", argv)
	}
}

func TestStatusLine_TheCreatesOwnSettingsAndTheRelayAreOneFile(t *testing.T) {
	f := twoSessions()
	d, _ := relayDriver(t, f, testRelayExe, false)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
		Name: "both", Cwd: "/work/x", PermissionMode: fleet.PermissionModeBypass, StatusLinePlanLimits: boolPtr(true),
		Settings: json.RawMessage(`{"skipDangerousModePermissionPrompt":true}`),
	}); err != nil {
		t.Fatal(err)
	}
	got := settingsArgs(agentArgv(newSessionArgv(f)))
	if len(got) != 1 {
		t.Fatalf("--settings given %d times: %v", len(got), got)
	}
	doc := readRelaySettings(t, got[0])
	if string(doc["skipDangerousModePermissionPrompt"]) != "true" || doc["statusLine"] == nil {
		t.Errorf("the one file = %v, want the create's settings and the status line", doc)
	}
}

// muster #601: the consent suppression key rides into the relay settings file,
// which is the session's only --settings, so the relay cannot hide it.
func TestStatusLine_BypassRelayFileSuppressesTheAcceptanceScreen(t *testing.T) {
	f := twoSessions()
	d, _ := relayDriver(t, f, testRelayExe, false)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
		Name: "relayed-bypass", Cwd: "/work/x", PermissionMode: fleet.PermissionModeBypass,
		StatusLinePlanLimits: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	got := settingsArgs(agentArgv(newSessionArgv(f)))
	if len(got) != 1 {
		t.Fatalf("--settings given %d times: %v", len(got), got)
	}
	doc := readRelaySettings(t, got[0])
	if string(doc["skipDangerousModePermissionPrompt"]) != "true" || doc["statusLine"] == nil {
		t.Errorf("the one file = %v, want the consent suppression key and the status line", doc)
	}
}

func TestStatusLine_ASettingsObjectThatNamesStatusLineIsRefusedWhenOptedIn(t *testing.T) {
	f := twoSessions()
	d, _ := relayDriver(t, f, testRelayExe, false)
	_, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
		Name: "clash", Cwd: "/work/x", PermissionMode: fleet.PermissionModeBypass, StatusLinePlanLimits: boolPtr(true),
		Settings: json.RawMessage(`{"statusLine":{"type":"command","command":"echo hi"}}`),
	})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorInvalid || !strings.Contains(fe.Message, "statusLine") {
		t.Fatalf("err = %v, want invalid naming statusLine", err)
	}
	if newSessionArgv(f) != nil {
		t.Error("a refused create started a session")
	}
	// The same settings with the opt-in off are the caller's own business.
	f2 := twoSessions()
	d2, _ := relayDriver(t, f2, testRelayExe, false)
	if _, err := d2.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
		Name: "clash", Cwd: "/work/x", PermissionMode: fleet.PermissionModeBypass,
		Settings: json.RawMessage(`{"statusLine":{"type":"command","command":"echo hi"}}`),
	}); err != nil {
		t.Errorf("a create with its own statusLine and no opt-in was refused: %v", err)
	}
}

func TestStatusLine_TheCreateOverridesTheMachineDefaultEitherWay(t *testing.T) {
	for _, c := range []struct {
		name      string
		defaultOn bool
		spec      *bool
		want      bool
	}{
		{"machine on, create silent", true, nil, true},
		{"machine on, create off", true, boolPtr(false), false},
		{"machine off, create silent", false, nil, false},
		{"machine off, create on", false, boolPtr(true), true},
	} {
		f := twoSessions()
		d, _ := relayDriver(t, f, testRelayExe, c.defaultOn)
		if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Name: "n", Cwd: "/work/x", StatusLinePlanLimits: c.spec}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := len(settingsArgs(agentArgv(newSessionArgv(f)))) == 1; got != c.want {
			t.Errorf("%s: relayed = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestStatusLine_ADriverThatCannotRelayRefusesAnExplicitAskAndIgnoresADefault(t *testing.T) {
	cases := map[string]func() (*Driver, *fakeMux){
		"no binary path": func() (*Driver, *fakeMux) {
			f := twoSessions()
			d, _ := relayDriver(t, f, "", true)
			return d, f
		},
		"a replacement builder": func() (*Driver, *fakeMux) {
			f := twoSessions()
			d, _ := relayDriver(t, f, testRelayExe, true, WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"agent"} }))
			return d, f
		},
	}
	for name, mk := range cases {
		d, f := mk()
		_, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Name: "n", Cwd: "/work/x", StatusLinePlanLimits: boolPtr(true)})
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
			t.Errorf("%s: explicit ask: err = %v, want unsupported", name, err)
		}
		if newSessionArgv(f) != nil {
			t.Errorf("%s: a refused create started a session", name)
		}
		d2, f2 := mk()
		if _, err := d2.Create(context.Background(), testCaller, "k2", fleet.SessionSpec{Name: "n2", Cwd: "/work/x"}); err != nil {
			t.Errorf("%s: a machine default the driver cannot honour refused a create that said nothing: %v", name, err)
		}
		if got := settingsArgs(agentArgv(newSessionArgv(f2))); len(got) != 0 {
			t.Errorf("%s: --settings %v on a session that cannot be relayed", name, got)
		}
	}
}

func TestStatusLine_ASandboxedSessionMayRunTheRelayAndWriteItsOwnDirectory(t *testing.T) {
	in := &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{"/srv/a"}}
	out := withStatusLineGrant(in, "/opt/muster", "/state/statusline/s-1")
	if len(in.ReadPaths) != 1 || len(in.WritePaths) != 0 {
		t.Fatalf("the caller's request was changed: %+v", in)
	}
	if len(out.ReadPaths) != 2 || out.ReadPaths[1] != "/opt/muster" || len(out.WritePaths) != 1 || out.WritePaths[0] != "/state/statusline/s-1" {
		t.Errorf("grant = %+v", out)
	}
}

func TestStatusLine_ASessionThatNeverStartsLeavesNothingBehind(t *testing.T) {
	f := twoSessions()
	f.failCreate = true
	d, stateDir := relayDriver(t, f, testRelayExe, true)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Name: "doomed", Cwd: "/work/x"}); err == nil {
		t.Fatal("the create succeeded although the multiplexer refused it")
	}
	if entries, _ := os.ReadDir(filepath.Join(stateDir, statusLineDirName)); len(entries) != 0 {
		t.Errorf("a create that did not start left %v behind", entries)
	}
}

func TestStatusLine_CloseRemovesTheSessionsDirectoryAndTheSweepOnlyWhatNobodyOwns(t *testing.T) {
	f := twoSessions()
	now := statusLineNow
	d, stateDir := relayDriver(t, f, testRelayExe, true, withClock(func() time.Time { return now }))
	root := filepath.Join(stateDir, statusLineDirName)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Name: "closeme", Cwd: "/work/x"}); err != nil {
		t.Fatal(err)
	}
	name := sessionNameOf(newSessionArgv(f))
	dir := statusLineDirFor(root, name)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("no directory where the session's name says: %v", err)
	}
	closeStarted(t, d, f)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the directory outlived its session: %v", err)
	}

	mk := func(session string, age time.Duration) string {
		p := statusLineDirFor(root, session)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		at := now.Add(-age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	live, young, orphan := mk("live", time.Hour), mk("young", time.Minute), mk("orphan", time.Hour)
	f.addSession(fakeSession{name: "live", paneID: "%live", cwd: "/work/x", pid: 900, created: 1785760000,
		title: "2_1_220", startCmd: "agent --settings " + filepath.Join(live, "settings.json")}, idleFixtureFor("live"))
	now = now.Add(sandboxSweepEvery + time.Second)
	sweepListed(t, d)
	for _, c := range []struct {
		name string
		dir  string
		kept bool
	}{{"live", live, true}, {"young", young, true}, {"orphan", orphan, false}} {
		if _, err := os.Stat(c.dir); (err == nil) != c.kept {
			t.Errorf("%s: kept = %v, want %v", c.name, err == nil, c.kept)
		}
	}
}

// --- the credential row ----------------------------------------------------

func credentialRow(t *testing.T, d *Driver) fleet.RuntimeCredential {
	t.Helper()
	rows := d.Credentials()
	if len(rows) != 1 {
		t.Fatalf("credentials = %+v, want one row", rows)
	}
	r := rows[0]
	if r.PlanLimits == nil {
		t.Fatalf("the row carries no planLimits at all: %+v", r)
	}
	return r
}

func recordFigures(t *testing.T, d *Driver, session, credential string, at time.Time, windows ...statusline.Window) {
	t.Helper()
	recordFiguresAs(t, d, session, credential, statusline.Account{}, at, windows...)
}

// recordFiguresAs records a session's figures stamped with an account, as the
// relay does when it reads the engine's account metadata: a redraw before the
// answer and the redraw that carries it.
func recordFiguresAs(t *testing.T, d *Driver, session, credential string, account statusline.Account, at time.Time, windows ...statusline.Window) {
	t.Helper()
	redrawStatusLine(t, d, session, credential, account, true, at)
	redrawStatusLine(t, d, session, credential, account, true, at, windows...)
}

// redrawCounter is the API time counter the test redraws share: it only grows.
var redrawCounter atomic.Int64

// redrawStatusLine is one redraw of a session's status line; answered says an
// answer arrived since the previous one, so the counter grew.
func redrawStatusLine(t *testing.T, d *Driver, session, credential string, account statusline.Account, answered bool, at time.Time, windows ...statusline.Window) {
	t.Helper()
	if answered {
		redrawCounter.Add(1)
	}
	n := float64(redrawCounter.Load())
	root, _ := d.statusLineRoot()
	redraw := statusline.Redraw{SessionID: "c-1", APIDurationMS: &n, Windows: windows}
	if err := statusline.Write(statusLineDirFor(root, session), credential, account, redraw, at); err != nil {
		t.Fatal(err)
	}
}

func TestStatusLine_TheRowSaysWhyThereAreNoFiguresAndNamesTheOptIn(t *testing.T) {
	d, _ := relayDriver(t, twoSessions(), testRelayExe, false)
	r := credentialRow(t, d)
	if r.Provider != "anthropic" || r.Kind != fleet.CredentialSubscription || r.State != fleet.CredentialUsable {
		t.Errorf("row = %+v", r)
	}
	if r.PlanLimits.Available || len(r.PlanLimits.Windows) != 0 || !strings.Contains(r.PlanLimits.Reason, "statusLinePlanLimits") {
		t.Errorf("planLimits = %+v, want unavailable with a reason naming the opt-in", r.PlanLimits)
	}
	// Opted in (here by the machine) but nothing reported yet.
	d2, _ := relayDriver(t, twoSessions(), testRelayExe, true)
	if pl := credentialRow(t, d2).PlanLimits; pl.Available || !strings.Contains(pl.Reason, "no session") {
		t.Errorf("planLimits = %+v, want unavailable, nothing reported yet", pl)
	}
}

func TestStatusLine_TheRowCarriesTheFiguresASessionReported(t *testing.T) {
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true)
	soon := statusLineNow.Add(3 * time.Hour)
	week := statusLineNow.Add(5 * 24 * time.Hour)
	recordFigures(t, d, "s1", credentialDefault, statusLineNow.Add(-time.Minute),
		statusline.Window{Window: "5h", UsedPercent: 12, ResetsAt: soon})
	recordFigures(t, d, "s2", credentialDefault, statusLineNow.Add(-10*time.Second),
		statusline.Window{Window: "weekly", UsedPercent: 94, ResetsAt: week},
		statusline.Window{Window: "5h", UsedPercent: 15, ResetsAt: soon})
	pl := credentialRow(t, d).PlanLimits
	if !pl.Available || pl.Reason != "" || pl.FetchedAt == nil {
		t.Fatalf("planLimits = %+v", pl)
	}
	if !pl.FetchedAt.Equal(statusLineNow.Add(-10 * time.Second)) {
		t.Errorf("fetchedAt = %v, want the newest reading used", pl.FetchedAt)
	}
	if len(pl.Windows) != 2 || pl.Windows[0].Window != "5h" || pl.Windows[0].UsedPercent != 15 ||
		pl.Windows[1].Window != "weekly" || pl.Windows[1].UsedPercent != 94 || !pl.Windows[1].ResetsAt.Equal(week) {
		t.Errorf("windows = %+v, want 5h from the newest reading and weekly", pl.Windows)
	}
}

// writeAccountStore writes an engine account-metadata file for a test: the
// shape the engine's own store has, email and plan under oauthAccount.
func writeAccountStore(t *testing.T, email, plan string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "store.json")
	body, err := json.Marshal(map[string]any{
		"oauthAccount": map[string]string{"emailAddress": email, "subscriptionType": plan},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// writeAccountStoreJSON writes an engine account-metadata file verbatim, for a
// store shape the simple helper above does not cover (#732).
func writeAccountStoreJSON(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "store.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStatusLine_TheRowNamesTheAccountTheEngineIsSignedInTo(t *testing.T) {
	store := writeAccountStore(t, "a@example.com", "max")
	d, _ := relayDriver(t, twoSessions(), testRelayExe, false, WithCredentialPath(store))
	r := credentialRow(t, d)
	if r.Account == nil || r.Account.Email != "a@example.com" || r.Account.Plan == nil || *r.Account.Plan != "max" {
		t.Fatalf("account = %+v, want the engine store's account", r.Account)
	}
}

// TestStatusLine_TheSignedInRowsPlanComesFromTheStoreAsReadNow is #732: the store
// reads "ultra" for the account signed in now, while a saved reading of that same
// account still says "max"; the row says "ultra", so an idle session's old word
// does not hold the row back.
func TestStatusLine_TheSignedInRowsPlanComesFromTheStoreAsReadNow(t *testing.T) {
	store := writeAccountStoreJSON(t, `{"oauthAccount":{"emailAddress":"a@example.com","planDisplayName":"Ultra",`+
		`"organizationType":"claude_max","organizationRateLimitTier":"default_claude_max_20x","userRateLimitTier":null}}`)
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true, WithCredentialPath(store))
	recordFiguresAs(t, d, "s1", credentialDefault, statusline.Account{Email: "a@example.com", Plan: "max"},
		statusLineNow, statusline.Window{Window: "weekly", UsedPercent: 10, ResetsAt: statusLineNow.Add(time.Hour)})
	r := credentialRow(t, d)
	if r.Account == nil || r.Account.Email != "a@example.com" || r.Account.Plan == nil || *r.Account.Plan != "ultra" {
		t.Fatalf("account = %+v, want ultra from the store as read now", r.Account)
	}
}

// TestStatusLine_AnOtherAccountsRowTakesItsNewestReadingsPlan is #732: an account
// that is not signed in now has two saved readings with different plans; the row
// takes the newest one's plan, whichever session directory is read first.
func TestStatusLine_AnOtherAccountsRowTakesItsNewestReadingsPlan(t *testing.T) {
	store := writeAccountStore(t, "b@example.com", "pro")
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true, WithCredentialPath(store))
	root, _ := d.statusLineRoot()
	// Put the older reading in whichever session directory sorts first, so the row
	// taking its plan from directory order rather than fetchedAt would fail here.
	first, second := "s1", "s2"
	if statusLineDirFor(root, second) < statusLineDirFor(root, first) {
		first, second = second, first
	}
	recordFiguresAs(t, d, first, credentialDefault, statusline.Account{Email: "a@example.com", Plan: "max"},
		statusLineNow.Add(-time.Hour), statusline.Window{Window: "weekly", UsedPercent: 10, ResetsAt: statusLineNow.Add(time.Hour)})
	recordFiguresAs(t, d, second, credentialDefault, statusline.Account{Email: "a@example.com", Plan: "max_20x"},
		statusLineNow, statusline.Window{Window: "weekly", UsedPercent: 11, ResetsAt: statusLineNow.Add(time.Hour)})
	rows := d.Credentials()
	if len(rows) != 2 {
		t.Fatalf("credentials = %+v, want a row for each of a and the signed-in b", rows)
	}
	a := rows[0]
	if accountEmail(a) != "a@example.com" {
		t.Fatalf("row order = %q, %q, want ordered by email", accountEmail(rows[0]), accountEmail(rows[1]))
	}
	if a.Account == nil || a.Account.Plan == nil || *a.Account.Plan != "max_20x" {
		t.Fatalf("account a = %+v, want the newest reading's plan max_20x", a.Account)
	}
}

func TestStatusLine_ARowWithNoReadableAccountCarriesNone(t *testing.T) {
	d, _ := relayDriver(t, twoSessions(), testRelayExe, false)
	if r := credentialRow(t, d); r.Account != nil {
		t.Errorf("account = %+v, want none when the driver knows no store", r.Account)
	}
}

func TestStatusLine_APlanTheEngineDoesNotNameIsNull(t *testing.T) {
	store := writeAccountStore(t, "a@example.com", "")
	d, _ := relayDriver(t, twoSessions(), testRelayExe, false, WithCredentialPath(store))
	r := credentialRow(t, d)
	if r.Account == nil || r.Account.Email != "a@example.com" || r.Account.Plan != nil {
		t.Errorf("account = %+v, want the email with a null plan", r.Account)
	}
}

// TestStatusLine_ALoginSwitchKeepsTwoRowsOnePerAccount: ONE session that records
// under account a and then under the account signed in now, b, keeps both rows
// with their own figures. A switch never erases the account that is gone (#632).
func TestStatusLine_ALoginSwitchKeepsTwoRowsOnePerAccount(t *testing.T) {
	store := writeAccountStore(t, "b@example.com", "pro")
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true, WithCredentialPath(store))
	soon := statusLineNow.Add(3 * time.Hour)
	week := statusLineNow.Add(5 * 24 * time.Hour)
	recordFiguresAs(t, d, "s1", credentialDefault, statusline.Account{Email: "a@example.com", Plan: "max"},
		statusLineNow.Add(-time.Minute), statusline.Window{Window: "weekly", UsedPercent: 70, ResetsAt: week})
	recordFiguresAs(t, d, "s1", credentialDefault, statusline.Account{Email: "b@example.com", Plan: "pro"},
		statusLineNow.Add(-10*time.Second), statusline.Window{Window: "5h", UsedPercent: 12, ResetsAt: soon})
	rows := d.Credentials()
	if len(rows) != 2 {
		t.Fatalf("credentials = %+v, want one row per account", rows)
	}
	if accountEmail(rows[0]) != "a@example.com" || accountEmail(rows[1]) != "b@example.com" {
		t.Fatalf("row order = %q, %q, want ordered by email", accountEmail(rows[0]), accountEmail(rows[1]))
	}
	if pl := rows[0].PlanLimits; !pl.Available || len(pl.Windows) != 1 || pl.Windows[0].Window != "weekly" || pl.Windows[0].UsedPercent != 70 {
		t.Errorf("account a planLimits = %+v, want its own weekly window", pl)
	}
	if pl := rows[1].PlanLimits; !pl.Available || len(pl.Windows) != 1 || pl.Windows[0].Window != "5h" || pl.Windows[0].UsedPercent != 12 {
		t.Errorf("account b planLimits = %+v, want its own 5h window", pl)
	}
}

// TestStatusLine_TheSignedInAccountIsAlwaysARow: when the only figures on file
// belong to another account, the account signed in now is still a row, with
// available:false and the reason it has no figures (muster #632).
func TestStatusLine_TheSignedInAccountIsAlwaysARow(t *testing.T) {
	store := writeAccountStore(t, "b@example.com", "pro")
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true, WithCredentialPath(store))
	recordFiguresAs(t, d, "s1", credentialDefault, statusline.Account{Email: "a@example.com", Plan: "max"},
		statusLineNow, statusline.Window{Window: "weekly", UsedPercent: 70, ResetsAt: statusLineNow.Add(time.Hour)})
	rows := d.Credentials()
	if len(rows) != 2 {
		t.Fatalf("credentials = %+v, want a row for each of a and the signed-in b", rows)
	}
	if accountEmail(rows[0]) != "a@example.com" || accountEmail(rows[1]) != "b@example.com" {
		t.Fatalf("row order = %q, %q, want ordered by email", accountEmail(rows[0]), accountEmail(rows[1]))
	}
	if pl := rows[0].PlanLimits; !pl.Available || len(pl.Windows) != 1 {
		t.Errorf("account a planLimits = %+v, want its figures", pl)
	}
	b := rows[1]
	if b.Account == nil || b.Account.Email != "b@example.com" || b.Account.Plan == nil || *b.Account.Plan != "pro" {
		t.Fatalf("the signed-in account is missing: %+v", b.Account)
	}
	if pl := b.PlanLimits; pl.Available || len(pl.Windows) != 0 || !strings.Contains(pl.Reason, "no session") {
		t.Errorf("signed-in b planLimits = %+v, want unavailable with the existing reason", pl)
	}
}

// TestStatusLine_ARedrawAfterALoginSwitchDoesNotReachTheNewAccount: a redraw
// with no new answer still carries the previous account's figures, and they stay
// with that account (muster #632, #772).
func TestStatusLine_ARedrawAfterALoginSwitchDoesNotReachTheNewAccount(t *testing.T) {
	store := writeAccountStore(t, "b@example.com", "pro")
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true, WithCredentialPath(store))
	w := statusline.Window{Window: "weekly", UsedPercent: 70, ResetsAt: statusLineNow.Add(5 * 24 * time.Hour)}
	recordFiguresAs(t, d, "s1", credentialDefault, statusline.Account{Email: "a@example.com", Plan: "max"}, statusLineNow, w)
	redrawStatusLine(t, d, "s1", credentialDefault, statusline.Account{Email: "b@example.com", Plan: "pro"}, false, statusLineNow.Add(time.Minute), w)
	rows := d.Credentials()
	if len(rows) != 2 {
		t.Fatalf("credentials = %+v, want a and b rows", rows)
	}
	if pl := rows[0].PlanLimits; !pl.Available || len(pl.Windows) != 1 || pl.Windows[0].Window != "weekly" {
		t.Errorf("account a planLimits = %+v, want its weekly window", pl)
	}
	if pl := rows[1].PlanLimits; pl.Available || len(pl.Windows) != 0 {
		t.Errorf("account b planLimits = %+v, want the old figures left out", pl)
	}
}

// TestStatusLine_AnOlderBuildsLaterStampDoesNotChooseThePlan is #772: a reading
// an older build saved was stamped by any redraw, so a later stamp on it does not
// outrank a proven reading's plan.
func TestStatusLine_AnOlderBuildsLaterStampDoesNotChooseThePlan(t *testing.T) {
	store := writeAccountStore(t, "b@example.com", "pro")
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true, WithCredentialPath(store))
	recordFiguresAs(t, d, "s1", credentialDefault, statusline.Account{Email: "a@example.com", Plan: "max_20x"},
		statusLineNow, statusline.Window{Window: "weekly", UsedPercent: 11, ResetsAt: statusLineNow.Add(time.Hour)})
	root, _ := d.statusLineRoot()
	dir := statusLineDirFor(root, "s2")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := `{"credential":"default","accounts":[{"account":{"email":"a@example.com","plan":"max"},` +
		`"windows":[{"window":"weekly","usedPercent":10,"resetsAt":"2030-01-01T00:00:00Z"}],` +
		`"fetchedAt":"2030-01-01T00:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, statusline.FileName), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	a := d.Credentials()[0]
	if accountEmail(a) != "a@example.com" || a.Account.Plan == nil || *a.Account.Plan != "max_20x" {
		t.Fatalf("account a = %+v, want the proven reading's plan", a.Account)
	}
	if pl := a.PlanLimits; len(pl.Windows) != 1 || pl.Windows[0].UsedPercent != 11 || !pl.FetchedAt.Equal(statusLineNow) {
		t.Errorf("account a planLimits = %+v, want the proven figure and its read time", pl)
	}
}

// A session that has only redrawn has reported nothing, whatever it runs on.
func TestStatusLine_ARedrawWithNoProvenFigureIsNotAReport(t *testing.T) {
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true)
	redrawStatusLine(t, d, "s1", "c-abc123", statusline.Account{}, true, statusLineNow)
	pl := credentialRow(t, d).PlanLimits
	if pl.Available || !strings.Contains(pl.Reason, "no session") {
		t.Errorf("planLimits = %+v, want nothing reported yet", pl)
	}
}

func TestStatusLine_AnUnstampedFigureIsAttributedToWhoeverIsSignedInNow(t *testing.T) {
	store := writeAccountStore(t, "b@example.com", "pro")
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true, WithCredentialPath(store))
	recordFigures(t, d, "s1", credentialDefault, statusLineNow,
		statusline.Window{Window: "weekly", UsedPercent: 10, ResetsAt: statusLineNow.Add(time.Hour)})
	r := credentialRow(t, d)
	if r.Account == nil || r.Account.Email != "b@example.com" {
		t.Errorf("account = %+v, want the current sign-in for an unstamped figure", r.Account)
	}
	if pl := r.PlanLimits; !pl.Available || len(pl.Windows) != 1 {
		t.Errorf("planLimits = %+v, want the unstamped figure's window", pl)
	}
}

func TestStatusLine_AWindowThatHasResetIsNotReportedAsUsed(t *testing.T) {
	d, _ := relayDriver(t, twoSessions(), testRelayExe, false)
	recordFigures(t, d, "s1", credentialDefault, statusLineNow.Add(-time.Hour),
		statusline.Window{Window: "5h", UsedPercent: 99, ResetsAt: statusLineNow.Add(-time.Minute)})
	pl := credentialRow(t, d).PlanLimits
	if pl.Available || len(pl.Windows) != 0 {
		t.Errorf("planLimits = %+v, want a window past its reset left out", pl)
	}
}

func TestStatusLine_ASessionOnACredentialOfItsOwnDoesNotSpeakForTheMachinesSignIn(t *testing.T) {
	d, _ := relayDriver(t, twoSessions(), testRelayExe, false)
	recordFigures(t, d, "s1", "c-abc123", statusLineNow, statusline.Window{Window: "weekly", UsedPercent: 70, ResetsAt: statusLineNow.Add(time.Hour)})
	pl := credentialRow(t, d).PlanLimits
	if pl.Available || !strings.Contains(pl.Reason, "credentials of their own") {
		t.Errorf("planLimits = %+v, want unavailable and why", pl)
	}
	recordFigures(t, d, "s2", credentialDefault, statusLineNow, statusline.Window{Window: "weekly", UsedPercent: 10, ResetsAt: statusLineNow.Add(time.Hour)})
	pl = credentialRow(t, d).PlanLimits
	if !pl.Available || len(pl.Windows) != 1 || pl.Windows[0].UsedPercent != 10 {
		t.Errorf("planLimits = %+v, want only the ambient credential's figure", pl)
	}
}

func TestStatusLine_NoRowFromADriverWhoseCommandLineIsNotTheDefaultBuilders(t *testing.T) {
	d, _ := relayDriver(t, twoSessions(), testRelayExe, true, WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"agent"} }))
	if got := d.Credentials(); got != nil {
		t.Errorf("credentials = %+v, want none for a builder this driver knows nothing about", got)
	}
}
