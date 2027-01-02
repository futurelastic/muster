package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/privfs"
)

// --- helpers ------------------------------------------------------------------

type testPrincipal struct {
	Name   string   `json:"name"`
	Token  string   `json:"token"`
	Grants []string `json:"grants"`
	// HumanRelayFor is the #524 list; omitted from the file when empty.
	HumanRelayFor []string `json:"humanRelayFor,omitempty"`
}

type testPeer struct {
	Machine string   `json:"machine"`
	URL     string   `json:"url,omitempty"`
	URLs    []string `json:"urls,omitempty"`
	Token   string   `json:"token,omitempty"`
}

const supervisorList = "read,create,send,interrupt,close,rename,discard,keys"

func grants(list string) []string { return strings.Split(list, ",") }

func writeTestConfig(t *testing.T, dir string, principals []testPrincipal, peers []testPeer) string {
	t.Helper()
	doc := map[string]any{"principals": principals}
	if len(peers) > 0 {
		doc["peers"] = peers
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// testGetenv reads vars. An unset FLEET_RUNTIME reads as "tmux", the default
// these tests were written against: the service's own default is "none" on
// Windows (ADR 303), and a test about the terminal runtime's rows must mean the
// same thing on every platform. A test about the default itself sets nothing and
// asks defaultRuntime directly (runtime_test.go).
func testGetenv(vars map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := vars[k]; ok {
			return v
		}
		if k == "FLEET_RUNTIME" {
			return "tmux"
		}
		return ""
	}
}

func testDoctorEnv(vars map[string]string) doctorEnv {
	return doctorEnv{
		Getenv:   testGetenv(vars),
		Environ:  func() []string { return envList(vars) },
		Skip:     map[string]bool{},
		Timeout:  2 * time.Second,
		HTTP:     &http.Client{Timeout: 2 * time.Second},
		LookPath: func(string) (string, error) { return "tmux", nil },
	}
}

// envList renders vars as NAME=value for env.overrides, so a test's environment
// is exactly what the test named rather than whatever the machine the suite runs
// on happens to hold.
func envList(vars map[string]string) []string {
	out := make([]string, 0, len(vars))
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	return out
}

func rowByID(t *testing.T, rows []doctorRow, id string) doctorRow {
	t.Helper()
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("no row %q in %+v", id, rows)
	return doctorRow{}
}

func runDoctorTest(vars map[string]string, args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	// No working directory: the clone row (#201) is about whichever clone the
	// tests happen to run in, and is tested on its own in doctor_hooks_test.go.
	_, code = runDoctorAt("", append([]string{"doctor"}, args...), testGetenv(vars), &out, &errb)
	return code, out.String(), errb.String()
}

// exeSuffix is what a stand-in binary's name needs for the doctor to judge it
// executable on this platform: nothing on Unix (the mode bit does it), and an
// extension from PATHEXT on Windows, which has no mode bit (#312).
func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// executable writes a stand-in for the tmux binary: executable on Unix, and
// named so on Windows, where the extension is the whole answer.
func executable(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "fake-tmux"+exeSuffix())
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// notExecutable writes a file the doctor must judge not executable on this
// platform: a 0o644 file on Unix, and on Windows — which has no mode to take
// away — one whose extension is not in PATHEXT.
func notExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".txt"
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// --- rows ---------------------------------------------------------------------

// The #68 shape: a verified install whose supervising principal was never
// given keys. Named by --principal, it must fail and name the grant.
func TestDoctorConfigMissingKeysGrantFails(t *testing.T) {
	dir := t.TempDir()
	cfg := writeTestConfig(t, dir, []testPrincipal{{Name: "sup", Token: "tok-sup-secret", Grants: grants("read,send")}}, nil)
	vars := map[string]string{"FLEET_MACHINE": "m1", "FLEET_CONFIG": cfg, "FLEET_RUNTIME": "stub", "FLEET_ADDR": "127.0.0.1:9000"}

	code, out, _ := runDoctorTest(vars, "--principal=sup")
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, out)
	}
	env := testDoctorEnv(vars)
	env.Principal = "sup"
	row := rowByID(t, runChecks(context.Background(), env), "principals.supervisor")
	if row.Status != statusFail || !strings.Contains(row.Summary, "keys") {
		t.Fatalf("got %+v, want a fail naming keys", row)
	}

	env.Principal = "nobody"
	if row := rowByID(t, runChecks(context.Background(), env), "principals.supervisor"); row.Status != statusFail {
		t.Fatalf("unknown principal: got %+v, want fail", row)
	}
}

func TestDoctorSupervisorWithoutPrincipal(t *testing.T) {
	cases := []struct {
		name       string
		principals []testPrincipal
		want       rowStatus
	}{
		{"one full supervisor", []testPrincipal{
			{Name: "sup", Token: "a", Grants: grants(supervisorList)},
			{Name: "viewer", Token: "b", Grants: grants("read")},
		}, statusPass},
		{"a principal one grant short is drift", []testPrincipal{
			{Name: "sup", Token: "a", Grants: grants(supervisorList)},
			{Name: "sup-new-machine", Token: "b", Grants: grants("read,create,send,interrupt,close,discard,keys")},
		}, statusWarn},
		{"nobody can fully drive sessions", []testPrincipal{
			{Name: "viewer", Token: "b", Grants: grants("read,send")},
		}, statusFail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeTestConfig(t, t.TempDir(), tc.principals, nil)
			rows := runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_CONFIG": cfg, "FLEET_RUNTIME": "stub"}))
			row := rowByID(t, rows, "principals.supervisor")
			if row.Status != tc.want {
				t.Fatalf("got %+v, want %s", row, tc.want)
			}
			if tc.want == statusWarn && !strings.Contains(row.Summary, "rename") {
				t.Fatalf("warn must name the missing grant: %+v", row)
			}
		})
	}
}

func TestDoctorRelayRequiredOnlyWithPeers(t *testing.T) {
	peer := []testPeer{{Machine: "m2", URL: "http://192.0.2.1:9000", Token: "p"}}
	cases := []struct {
		name  string
		sup   string
		peers []testPeer
		want  rowStatus
	}{
		{"no peers", supervisorList, nil, statusSkip},
		{"peers, no relay", supervisorList, peer, statusFail},
		{"peers, relay", supervisorList + ",relay", peer, statusPass},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeTestConfig(t, t.TempDir(), []testPrincipal{
				{Name: "sup", Token: "a", Grants: grants(tc.sup)},
				{Name: "system:m1", Token: "s", Grants: grants("read")},
			}, tc.peers)
			env := testDoctorEnv(map[string]string{"FLEET_MACHINE": "m1", "FLEET_CONFIG": cfg, "FLEET_RUNTIME": "stub"})
			env.Offline = true
			if row := rowByID(t, runChecks(context.Background(), env), "principals.relay"); row.Status != tc.want {
				t.Fatalf("got %+v, want %s", row, tc.want)
			}
		})
	}

	// Single-token mode expresses relay as FLEET_ALLOW_RELAY.
	env := testDoctorEnv(map[string]string{"FLEET_MACHINE": "m1", "FLEET_TOKEN": "t", "FLEET_RUNTIME": "stub", "FLEET_PEERS": "m2=http://192.0.2.1:9000"})
	env.Offline = true
	if row := rowByID(t, runChecks(context.Background(), env), "principals.relay"); row.Status != statusFail {
		t.Fatalf("single-token without FLEET_ALLOW_RELAY: got %+v, want fail", row)
	}
}

// The state.dir row answers "is this directory writable and private to its
// owner" with the platform's own vocabulary: a POSIX mode and access(2) on
// Unix, the directory's access list (privfs.Check) elsewhere. The rows that do
// not depend on that vocabulary run everywhere; the rest are written twice, so
// neither platform's answer is asserted through the other's mechanism.
func TestDoctorStateDir(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	type stateCase struct {
		name     string
		dir      string
		want     rowStatus
		needUser bool
	}
	cases := []stateCase{
		{"unset", "", statusWarn, false},
		{"a file", file, statusFail, false},
		{"not yet created", filepath.Join(root, "later", "state"), statusPass, false},
	}
	if runtime.GOOS != "windows" {
		mk := func(name string, mode os.FileMode) string {
			p := filepath.Join(root, name)
			if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, mode); err != nil {
				t.Fatal(err)
			}
			return p
		}
		cases = append(cases,
			// muster #920: an own directory without owner access is repaired at
			// start, so it warns; what this user cannot repair still fails.
			stateCase{"own, not writable", mk("ro", 0o500), statusWarn, false},
			stateCase{"own, closed", mk("closed", 0), statusWarn, false},
			stateCase{"another user's, not writable", "/", statusFail, true},
			stateCase{"too open", mk("open", 0o755), statusWarn, false},
			stateCase{"0700", mk("good", 0o700), statusPass, false},
		)
		t.Cleanup(func() {
			_ = os.Chmod(filepath.Join(root, "ro"), 0o700)
			_ = os.Chmod(filepath.Join(root, "closed"), 0o700)
		})
	} else {
		// Created the way the service creates it: the owner-only protected list
		// applied at creation, which the row must read back as a pass.
		good := filepath.Join(root, "good")
		if err := privfs.MkdirAll(good); err != nil {
			t.Fatal(err)
		}
		cases = append(cases, stateCase{"owner-only list", good, statusPass, false})
		// Created the ordinary way, it inherits the parent's list. Whether that
		// list names anyone else depends on the account and the runner's
		// temporary directory, so the expected row is whatever privfs reads —
		// and a list that happens to be owner-only already proves nothing.
		open := filepath.Join(root, "open")
		if err := os.Mkdir(open, 0o700); err != nil {
			t.Fatal(err)
		}
		switch rep := privfs.Check(open); rep.Verdict {
		case privfs.Loose:
			cases = append(cases, stateCase{"inherited list names someone else", open, statusWarn, false})
		case privfs.Unknown:
			cases = append(cases, stateCase{"inherited list unreadable", open, statusUnknown, false})
		default:
			t.Logf("the runner's temporary directory is already owner-only; the inherited-list row is not exercised (windows, #303)")
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.needUser && os.Geteuid() == 0 {
				t.Skip("root writes everywhere")
			}
			if row := checkStateDir(tc.dir); row.Status != tc.want {
				t.Fatalf("got %+v, want %s", row, tc.want)
			}
		})
	}
}

// muster #920: the row names the mode the next start gives back, and doctor,
// which only looks, leaves it as it is.
func TestDoctorStateDirNamesTheModeToBeRepaired(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX modes")
	}
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	row := checkStateDir(dir)
	if row.Status != statusWarn || !strings.Contains(row.Summary, "mode 0000,") || !strings.Contains(row.Detail, "becomes 0700") {
		t.Errorf("row = %+v", row)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0 {
		t.Errorf("doctor changed the directory: %v, %v", fi, err)
	}
}

func TestDoctorTokenSource(t *testing.T) {
	rows := runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_RUNTIME": "stub"}))
	if row := rowByID(t, rows, "token.source"); row.Status != statusFail {
		t.Fatalf("no token, no table: got %+v, want fail", row)
	}
	rows = runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_RUNTIME": "stub", "FLEET_TOKEN": "t"}))
	if row := rowByID(t, rows, "token.source"); row.Status != statusPass {
		t.Fatalf("token: got %+v, want pass", row)
	}
}

func TestDoctorConfigLoadFailureHidesPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"principals": [`), 0o600); err != nil {
		t.Fatal(err)
	}
	rows := runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_CONFIG": path, "FLEET_RUNTIME": "stub"}))
	row := rowByID(t, rows, "config.load")
	if row.Status != statusFail {
		t.Fatalf("got %+v, want fail", row)
	}
	if strings.Contains(row.Detail+row.Summary, dir) {
		t.Fatalf("row leaks the config path: %+v", row)
	}
	if row := rowByID(t, rows, "token.source"); row.Status != statusSkip {
		t.Fatalf("token.source must not decide on a config that failed: %+v", row)
	}

	// An unknown grant is the startup failure enrolment was built to prevent.
	cfg := writeTestConfig(t, t.TempDir(), []testPrincipal{{Name: "x", Token: "t", Grants: grants("read,superuser")}}, nil)
	if row := rowByID(t, runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_CONFIG": cfg})), "config.load"); row.Status != statusFail {
		t.Fatalf("unknown grant: got %+v, want fail", row)
	}
}

// #98: a table-only deployment has nothing to present for its own peer reads
// unless the table names system:<self>.
func TestDoctorSelfCredential98(t *testing.T) {
	peers := []testPeer{{Machine: "m2", URL: "http://192.0.2.1:9000", Token: "p"}}
	without := writeTestConfig(t, t.TempDir(), []testPrincipal{{Name: "sup", Token: "a", Grants: grants("read")}}, peers)
	with := writeTestConfig(t, t.TempDir(), []testPrincipal{
		{Name: "sup", Token: "a", Grants: grants("read")},
		{Name: "system:m1", Token: "s", Grants: grants("read")},
	}, peers)
	for cfg, want := range map[string]rowStatus{without: statusFail, with: statusPass} {
		env := testDoctorEnv(map[string]string{"FLEET_MACHINE": "m1", "FLEET_CONFIG": cfg, "FLEET_RUNTIME": "stub"})
		env.Offline = true
		if row := rowByID(t, runChecks(context.Background(), env), "peer.self-credential"); row.Status != want {
			t.Fatalf("got %+v, want %s", row, want)
		}
	}
}

// #517: a machine whose peers are all reached by signed requests (#350) has no
// token to present, so FLEET_TOKEN / system:<self> are not what it lacks — its
// signing key is. One token peer brings the token question back.
func TestDoctorSelfCredentialSignedPeers517(t *testing.T) {
	pub := newPub(t)
	write := func(peersJSON string) string {
		raw := `{"principals":[{"name":"sup","token":"a","grants":["read"]},{"name":"m2","publicKey":"` + pub + `","grants":["read"]}],"peers":` + peersJSON + `}`
		return writeCfg(t, raw)
	}
	keyPeer := `{"machine":"m2","url":"http://192.0.2.1:9000","auth":"key"}`
	tokenPeer := `{"machine":"m3","url":"http://192.0.2.2:9000","token":"p"}`

	withKey := t.TempDir()
	if _, _, err := ensureMachineKey(filepath.Join(withKey, machineKeyFile)); err != nil {
		t.Fatal(err)
	}
	noKey := t.TempDir()

	cases := []struct {
		name  string
		peers string
		state string
		want  rowStatus
	}{
		{"all peers sign, key present", "[" + keyPeer + "]", withKey, statusPass},
		{"all peers sign, no key", "[" + keyPeer + "]", noKey, statusFail},
		{"mixed fleet, no token credential", "[" + keyPeer + "," + tokenPeer + "]", withKey, statusFail},
		{"token peer only", "[" + tokenPeer + "]", withKey, statusFail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testDoctorEnv(map[string]string{
				"FLEET_MACHINE": "m1", "FLEET_CONFIG": write(tc.peers),
				"FLEET_RUNTIME": "stub", "FLEET_STATE_DIR": tc.state,
			})
			env.Offline = true
			row := rowByID(t, runChecks(context.Background(), env), "peer.self-credential")
			if row.Status != tc.want {
				t.Fatalf("got %+v, want %s", row, tc.want)
			}
		})
	}
}

func TestDoctorBindAddr(t *testing.T) {
	cases := map[string]rowStatus{
		"":               statusWarn,
		":0":             statusWarn,
		"0.0.0.0:9000":   statusWarn,
		"garbage":        statusFail,
		"10.0.0.5:9000":  statusPass,
		"127.0.0.1:9000": statusPass,
	}
	everythingHere := func(net.IP) bool { return true }
	for addr, want := range cases {
		row := checkBindWith(addr, everythingHere)
		if row.Status != want {
			t.Errorf("%q: got %+v, want %s", addr, row, want)
		}
		if strings.Contains(row.Summary+row.Detail, "10.0.0.5") {
			t.Errorf("%q: row echoes the address: %+v", addr, row)
		}
	}
	if row := checkBind("127.0.0.1:9000"); !strings.Contains(row.Summary, "loopback-only") {
		t.Errorf("loopback bind must say so: %+v", row)
	}
}

// #335: an entry whose address is not on this machine is waited for, and the
// row says which — by position, never by echoing the address.
func TestDoctorBindAddrReportsWaitingEntries(t *testing.T) {
	onlyB := func(ip net.IP) bool { return ip.Equal(net.ParseIP("10.2.2.5")) }
	row := checkBindWith("10.1.1.5:9000,10.2.2.5:9000", onlyB)
	if row.Status != statusPass {
		t.Errorf("one of two addresses absent is the expected state, not a warning: %+v", row)
	}
	if !strings.Contains(row.Summary, "1 of them waiting") {
		t.Errorf("summary must count the waiting entry: %+v", row)
	}
	if !strings.Contains(row.Detail, "entry 1 is not assigned") || !strings.Contains(row.Detail, "entry 2 is assigned here") {
		t.Errorf("detail must say which entry waits and which binds: %+v", row)
	}
	if strings.Contains(row.Summary+row.Detail, "10.1.1.5") || strings.Contains(row.Summary+row.Detail, "10.2.2.5") {
		t.Errorf("row echoes an address: %+v", row)
	}

	none := checkBindWith("10.1.1.5:9000,10.2.2.5:9000", func(net.IP) bool { return false })
	if none.Status != statusWarn || !strings.Contains(none.Summary, "none of the routable ones") {
		t.Errorf("every routable address absent must warn: it is reachable only from itself: %+v", none)
	}

	// A hostname cannot be judged from the interface list: not waiting.
	if row := checkBindWith("host.example:9000", func(net.IP) bool { return false }); row.Status != statusPass {
		t.Errorf("a hostname entry is not judged absent: %+v", row)
	}
}

func TestDoctorRuntime(t *testing.T) {
	dir := t.TempDir()
	bin := executable(t, dir)
	notExec := notExecutable(t, dir, "fake-tmux-noexec")
	notFound := func(string) (string, error) { return "", os.ErrNotExist }
	found := func(string) (string, error) { return "tmux", nil }
	cases := []struct {
		name, runtime, bin string
		look               func(string) (string, error)
		want               rowStatus
	}{
		{"stub", "stub", "", notFound, statusPass},
		{"explicit binary", "tmux", bin, notFound, statusPass},
		{"explicit binary missing", "tmux", bin + ".missing", found, statusFail},
		{"explicit file that is not executable", "tmux", notExec, found, statusFail},
		{"explicit path is a directory", "tmux", dir, found, statusFail},
		{"only on shell PATH", "tmux", "", found, statusWarn},
		{"bare name on PATH", "tmux", "tmux", found, statusWarn},
		{"bare name nowhere", "tmux", "tmux", notFound, statusFail},
		{"nowhere", "tmux", "", notFound, statusFail},
		{"unknown runtime", "screen", "", found, statusFail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if row := checkRuntimeOn("linux", tc.runtime, tc.bin, tc.look); row.Status != tc.want {
				t.Errorf("got %+v, want %s", row, tc.want)
			}
		})
	}
}

func TestDoctorPeerReachable(t *testing.T) {
	var gotAuth string
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/health" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"build":{"known":false}}`))
	}))
	defer ok.Close()
	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer refused.Close()
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()

	check := func(url string, offline bool) doctorRow {
		cfg := writeTestConfig(t, t.TempDir(), []testPrincipal{
			{Name: "sup", Token: "a", Grants: grants(supervisorList + ",relay")},
			{Name: "system:m1", Token: "s", Grants: grants("read")},
		}, []testPeer{{Machine: "m2", URL: url, Token: "peer-secret"}})
		env := testDoctorEnv(map[string]string{"FLEET_MACHINE": "m1", "FLEET_CONFIG": cfg, "FLEET_RUNTIME": "stub"})
		env.Offline = offline
		return rowByID(t, runChecks(context.Background(), env), "peer.m2.reachable")
	}

	if row := check(ok.URL, false); row.Status == statusFail || !strings.Contains(row.Summary, "credential accepted") {
		t.Fatalf("200: got %+v", row)
	}
	if gotAuth != "Bearer peer-secret" {
		t.Fatalf("probe presented %q, want the per-peer credential", gotAuth)
	}
	if row := check(refused.URL, false); row.Status != statusFail || !strings.Contains(row.Summary, "refused") {
		t.Fatalf("401: got %+v", row)
	}
	if row := check(closedURL, false); row.Status != statusFail || !strings.Contains(row.Summary, "unreachable") {
		t.Fatalf("closed: got %+v", row)
	}
	if row := check(ok.URL, true); row.Status != statusUnknown {
		t.Fatalf("offline: got %+v", row)
	}
}

// #335: a peer known by several addresses is probed on each in order. An
// absent one before the answering one is detail, not a failure; every one
// absent is a failure naming how many.
func TestDoctorPeerWithSeveralAddresses(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"build":{"known":false}}`))
	}))
	defer ok.Close()
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()

	check := func(urls ...string) []doctorRow {
		cfg := writeTestConfig(t, t.TempDir(), []testPrincipal{
			{Name: "system:m1", Token: "s", Grants: grants("read")},
		}, []testPeer{{Machine: "m2", URLs: urls, Token: "peer-secret"}})
		env := testDoctorEnv(map[string]string{"FLEET_MACHINE": "m1", "FLEET_CONFIG": cfg, "FLEET_RUNTIME": "stub"})
		return runChecks(context.Background(), env)
	}

	rows := check(closedURL, ok.URL)
	if row := rowByID(t, rows, "peer.m2.url"); row.Status != statusPass || !strings.Contains(row.Summary, "2 addresses") {
		t.Errorf("url row: %+v", row)
	}
	row := rowByID(t, rows, "peer.m2.reachable")
	if row.Status == statusFail || !strings.Contains(row.Summary, "address 2 of 2") || !strings.Contains(row.Detail, "address 1") {
		t.Errorf("an absent first address must be detail, the second must answer: %+v", row)
	}
	for _, leak := range []string{ok.URL, closedURL, strings.TrimPrefix(ok.URL, "http://")} {
		if strings.Contains(row.Summary+row.Detail, leak) {
			t.Errorf("row echoes an address %q: %+v", leak, row)
		}
	}

	rows = check(closedURL, closedURL)
	if row := rowByID(t, rows, "peer.m2.reachable"); row.Status != statusFail || !strings.Contains(row.Summary, "all 2 addresses") {
		t.Errorf("none answering: %+v", row)
	}
}

// The triage ruling for #160: whether a peer grants this machine keys is not
// readable locally until #154. The row ships now and says so — never a guess.
func TestDoctorPeerGrantsUnknownWhenOffline(t *testing.T) {
	cfg := writeTestConfig(t, t.TempDir(), []testPrincipal{{Name: "system:m1", Token: "s", Grants: grants("read")}},
		[]testPeer{{Machine: "m2", URL: "http://192.0.2.1:9000", Token: "p"}, {Machine: "m3", URL: "http://192.0.2.2:9000", Token: "q"}})
	env := testDoctorEnv(map[string]string{"FLEET_MACHINE": "m1", "FLEET_CONFIG": cfg, "FLEET_RUNTIME": "stub"})
	env.Offline = true
	rows := runChecks(context.Background(), env)
	for _, id := range []string{"peer.m2.grants", "peer.m3.grants"} {
		row := rowByID(t, rows, id)
		if row.Status != statusUnknown || len(row.Refs) == 0 || row.Refs[0] != 154 {
			t.Fatalf("%s: got %+v, want unknown citing #154", id, row)
		}
	}
}

func TestDoctorNeverPrintsSecretsOrPaths(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	cfg := writeTestConfig(t, dir, []testPrincipal{
		{Name: "sup", Token: "SECRET-principal-token", Grants: grants("read")},
	}, []testPeer{{Machine: "m2", URL: srv.URL, Token: "SECRET-peer-token"}})
	vars := map[string]string{
		"FLEET_MACHINE": "m1", "FLEET_CONFIG": cfg, "FLEET_TOKEN": "SECRET-env-token",
		"FLEET_STATE_DIR": state, "FLEET_TMUX_BIN": executable(t, dir),
		"FLEET_ADDR": "10.0.0.5:9000",
	}
	host := strings.TrimPrefix(srv.URL, "http://")
	for _, args := range [][]string{nil, {"--json"}} {
		_, out, errOut := runDoctorTest(vars, args...)
		for _, leak := range []string{"SECRET-", dir, host, "10.0.0.5"} {
			if strings.Contains(out+errOut, leak) {
				t.Fatalf("output %v contains %q:\n%s", args, leak, out)
			}
		}
	}
}

func TestDoctorIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	cfg := writeTestConfig(t, dir, []testPrincipal{{Name: "sup", Token: "t", Grants: grants("read")}}, nil)
	state := filepath.Join(dir, "state-not-created")

	snapshot := func() string {
		var b strings.Builder
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			// os.Stat, not d.Info(): on Windows a DirEntry carries the metadata
			// the PARENT's listing cached, which lags a child created since —
			// the directory's own mtime reads old until something refreshes
			// it, and a snapshot taken twice then disagrees with itself.
			info, err := os.Stat(p)
			if err != nil {
				return err
			}
			b.WriteString(p + " " + info.Mode().String() + " " + info.ModTime().String() + "\n")
			return nil
		})
		return b.String()
	}
	before := snapshot()
	runDoctorTest(map[string]string{
		"FLEET_CONFIG": cfg, "FLEET_STATE_DIR": state,
		"FLEET_TMUX_BIN": "/nonexistent",
	}, "--offline")
	if after := snapshot(); after != before {
		t.Fatalf("doctor changed the filesystem:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("doctor created the state directory (err=%v)", err)
	}
}

func TestDoctorExitCodes(t *testing.T) {
	warnOnly := map[string]string{
		"FLEET_MACHINE": "m1", "FLEET_TOKEN": "t", "FLEET_RUNTIME": "stub",
		"FLEET_ADDR": "127.0.0.1:9000", "FLEET_ALLOW_MUTATIONS": "1",
	}
	if code, out, _ := runDoctorTest(warnOnly); code != 0 {
		t.Fatalf("warn-only: exit %d, want 0\n%s", code, out)
	}
	if code, _, _ := runDoctorTest(map[string]string{"FLEET_RUNTIME": "stub"}); code != 1 {
		t.Fatalf("no token: exit %d, want 1", code)
	}
	if code, _, _ := runDoctorTest(warnOnly, "--bogus"); code != 2 {
		t.Fatalf("unknown flag: exit %d, want 2", code)
	}
	if code, _, errOut := runDoctorTest(warnOnly, "--skip=no.such.row"); code != 2 || !strings.Contains(errOut, "no.such.row") {
		t.Fatalf("a --skip naming no row must be a usage error: exit %d, %q", code, errOut)
	}
	if code, out, _ := runDoctorTest(warnOnly, "--help"); code != 0 || !strings.Contains(out, "usage") {
		t.Fatalf("--help: exit %d", code)
	}
	if handled, _ := runDoctor([]string{"principal", "list"}, os.Getenv, &bytes.Buffer{}, &bytes.Buffer{}); handled {
		t.Fatal("doctor must not consume other subcommands")
	}
}

func TestDoctorJSONShape(t *testing.T) {
	_, out, _ := runDoctorTest(map[string]string{"FLEET_RUNTIME": "stub", "FLEET_PEERS": "m2=http://192.0.2.1:9000", "FLEET_TOKEN": "t", "FLEET_MACHINE": "m1"}, "--json", "--offline")
	var doc struct {
		Build   string            `json:"build"`
		Machine string            `json:"machine"`
		Rows    []doctorRow       `json:"rows"`
		Counts  map[rowStatus]int `json:"counts"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if doc.Machine != "m1" || len(doc.Rows) == 0 {
		t.Fatalf("unexpected document: %+v", doc)
	}
	seen := map[string]bool{}
	total := 0
	for _, r := range doc.Rows {
		if seen[r.ID] {
			t.Fatalf("duplicate row id %q", r.ID)
		}
		seen[r.ID] = true
	}
	for _, n := range doc.Counts {
		total += n
	}
	if total != len(doc.Rows) {
		t.Fatalf("counts sum to %d, rows are %d", total, len(doc.Rows))
	}
}

// muster #297 (o): the runtime.opencode row names what the install can be
// asked without running it, and never runs the binary. (The runtime.opencode.version
// row, added by #667, is the one row that DOES run it; TestMain stubs it out, so
// any execution seen here is the row under test.)
func TestDoctorOpencodeRuntimeRow(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "was-run")
	// A binary that records being executed: the doctor must never do that —
	// whether it answers in time is the running service's to report.
	runnable := filepath.Join(dir, "opencode"+exeSuffix())
	script := "#!/bin/sh\ntouch " + marker + "\n"
	if err := os.WriteFile(runnable, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	notRunnable := notExecutable(t, dir, "opencode-noexec")
	tmuxBin := executable(t, dir)

	cases := []struct {
		name    string
		vars    map[string]string
		path    string
		want    rowStatus
		summary string // a substring the row's summary must carry, when set
	}{
		{"not enabled", map[string]string{"FLEET_TMUX_BIN": tmuxBin}, "", statusSkip, ""},
		{"enabled, absolute path to an executable", map[string]string{
			"FLEET_TMUX_BIN": tmuxBin, "FLEET_RUNTIME_OPENCODE": "1", "FLEET_OPENCODE_BIN": runnable}, "", statusPass, ""},
		{"enabled, absolute path that is missing", map[string]string{
			"FLEET_TMUX_BIN": tmuxBin, "FLEET_RUNTIME_OPENCODE": "1", "FLEET_OPENCODE_BIN": filepath.Join(dir, "nope")}, "", statusFail, "not found"},
		{"enabled, a file that cannot be run", map[string]string{
			"FLEET_TMUX_BIN": tmuxBin, "FLEET_RUNTIME_OPENCODE": "1", "FLEET_OPENCODE_BIN": notRunnable}, "", statusFail, "cannot be run"},
		{"enabled, bare name found on this shell's PATH", map[string]string{
			"FLEET_TMUX_BIN": tmuxBin, "FLEET_RUNTIME_OPENCODE": "1"}, dir, statusWarn, "bare name"},
		{"enabled, bare name found nowhere", map[string]string{
			"FLEET_TMUX_BIN": tmuxBin, "FLEET_RUNTIME_OPENCODE": "1"}, t.TempDir(), statusFail, "not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.path != "" {
				t.Setenv("PATH", tc.path)
			}
			rows := runChecks(context.Background(), testDoctorEnv(tc.vars))
			row := rowByID(t, rows, "runtime.opencode")
			if row.Status != tc.want {
				t.Fatalf("got %+v, want %s", row, tc.want)
			}
			if !strings.Contains(row.Summary, tc.summary) {
				t.Errorf("summary %q does not say %q", row.Summary, tc.summary)
			}
			// Paste-safe: a row names the variable, never the path.
			if strings.Contains(row.Summary+row.Detail, dir) {
				t.Errorf("row carries a filesystem path: %+v", row)
			}
		})
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the doctor executed the opencode binary")
	}
}

// muster #398: the runtime.opencode.servers row counts opencode servers that run
// with no session record, so a leak is visible without counting processes by hand.
func TestDoctorOpencodeServersRow(t *testing.T) {
	scanning := func(pids []int, uninspected int, err error) func(string) ([]int, int, error) {
		return func(string) ([]int, int, error) { return pids, uninspected, err }
	}
	notCalled := func(string) ([]int, int, error) {
		t.Fatal("the scan ran for a row that is skipped")
		return nil, 0, nil
	}
	cases := []struct {
		name     string
		enabled  bool
		stateDir string
		scan     func(string) ([]int, int, error)
		want     rowStatus
		summary  string
		detail   string
	}{
		{"runtime not enabled", false, "/state", notCalled, statusSkip, "not 1", ""},
		{"no state directory", true, "", notCalled, statusSkip, "FLEET_STATE_DIR", ""},
		{"platform cannot list processes", true, "/state", scanning(nil, 0, opencode.ErrScanUnsupported), statusSkip, "cannot list", ""},
		{"the listing failed", true, "/state", scanning(nil, 0, errors.New("ps: not found")), statusUnknown, "could not be listed", "ps: not found"},
		{"none without a session", true, "/state", scanning(nil, 0, nil), statusPass, "no opencode server runs", ""},
		{"servers with no session", true, "/state", scanning([]int{101, 202}, 0, nil), statusWarn, "2 opencode server", "pid 101, 202"},
		{"servers that could not be inspected", true, "/state", scanning(nil, 3, nil), statusWarn, "3 process(es)", "service user"},
		{"both", true, "/state", scanning([]int{101}, 2, nil), statusWarn, "1 opencode server", "2 more"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := checkOpencodeServers(tc.enabled, tc.stateDir, tc.scan)
			if row.ID != "runtime.opencode.servers" || row.Status != tc.want {
				t.Fatalf("got %+v, want status %s", row, tc.want)
			}
			if !strings.Contains(row.Summary, tc.summary) {
				t.Errorf("summary %q does not say %q", row.Summary, tc.summary)
			}
			if !strings.Contains(row.Detail, tc.detail) {
				t.Errorf("detail %q does not say %q", row.Detail, tc.detail)
			}
			if strings.Contains(row.Summary+row.Detail, tc.stateDir+"/") && tc.stateDir != "" {
				t.Errorf("row carries a filesystem path: %+v", row)
			}
		})
	}

	// Through the whole check run: the seam is used, the row sits beside the
	// runtime.opencode row, and a warning never fails the run.
	env := testDoctorEnv(map[string]string{"FLEET_RUNTIME_OPENCODE": "1", "FLEET_STATE_DIR": t.TempDir()})
	env.OpencodeOrphans = scanning([]int{4242}, 0, nil)
	rows := runChecks(context.Background(), env)
	if row := rowByID(t, rows, "runtime.opencode.servers"); row.Status != statusWarn || !strings.Contains(row.Detail, "4242") {
		t.Errorf("through runChecks: %+v", row)
	}
}

// muster #678: a doctor run by a user who cannot read the service's state
// directory must not pass without having looked. The state directory is mode
// 0700, so from another user the stat of it is "permission denied", not "does
// not exist"; an unenterable parent stands in, and the row must say it could not
// tell. Before the fix ownerUIDOfRoot fell back to the caller's own uid, the
// scan skipped every server of the real owner, and the row passed.
func TestDoctorOpencodeServersRowUnreadableOwner(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the process scan reads the environment of another process, which only macOS and Linux offer")
	}
	if os.Getuid() == 0 {
		t.Skip("root traverses a directory whatever its mode")
	}
	parent := t.TempDir()
	state := filepath.Join(parent, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

	row := checkOpencodeServers(true, state, opencode.OrphanServers)
	if row.Status == statusPass {
		t.Fatalf("row = %+v, want not a pass: the owner could not be read", row)
	}
	if row.Status != statusUnknown {
		t.Errorf("row = %+v, want unknown", row)
	}
	if strings.Contains(row.Summary+row.Detail, state) {
		t.Errorf("row names a directory: %+v", row)
	}
}

// muster #399: the runtime.opencode.dirs row counts the session directories no
// record names, and says which of them the service removes by itself.
func TestDoctorOpencodeDirsRow(t *testing.T) {
	scanning := func(r opencode.OrphanDirReport, err error) func(string) (opencode.OrphanDirReport, error) {
		return func(string) (opencode.OrphanDirReport, error) { return r, err }
	}
	notCalled := func(string) (opencode.OrphanDirReport, error) {
		t.Fatal("the scan ran for a row that is skipped")
		return opencode.OrphanDirReport{}, nil
	}
	const mib = 1 << 20
	cases := []struct {
		name     string
		enabled  bool
		stateDir string
		scan     func(string) (opencode.OrphanDirReport, error)
		want     rowStatus
		summary  string
		detail   []string
	}{
		{"runtime not enabled", false, "/state", notCalled, statusSkip, "not 1", nil},
		{"no state directory", true, "", notCalled, statusSkip, "FLEET_STATE_DIR", nil},
		{"platform cannot list processes", true, "/state", scanning(opencode.OrphanDirReport{}, opencode.ErrScanUnsupported), statusSkip, "cannot list", nil},
		{"the listing failed", true, "/state", scanning(opencode.OrphanDirReport{}, errors.New("read: denied")), statusUnknown, "could not be listed", []string{"read: denied"}},
		{"none", true, "/state", scanning(opencode.OrphanDirReport{}, nil), statusPass, "no opencode session directory", nil},
		{"leftovers only", true, "/state", scanning(opencode.OrphanDirReport{Removable: 14, RemovableBytes: 42 * mib}, nil), statusWarn,
			"14 opencode session directory(ies)", []string{"14 (42.0 MiB) hold nothing a session owns", "hourly while it runs"}},
		{"a directory that may hold a conversation", true, "/state", scanning(opencode.OrphanDirReport{HoldStore: 2, HoldStoreBytes: 3 << 30}, nil), statusWarn,
			"2 opencode session directory(ies)", []string{"2 (3.0 GiB) may hold a session's conversation database", "never removed automatically"}},
		{"both kinds", true, "/state", scanning(opencode.OrphanDirReport{Removable: 1, RemovableBytes: 2048, HoldStore: 1, HoldStoreBytes: 5 * mib}, nil), statusWarn,
			"2 opencode session directory(ies)", []string{"1 (2 KiB) hold nothing", "1 (5.0 MiB) may hold"}},
		{"records and processes that could not be read", true, "/state", scanning(opencode.OrphanDirReport{Removable: 1, Unreadable: 2, Uninspected: 3}, nil), statusWarn,
			"1 opencode session directory(ies)", []string{"2 session record(s) could not be read", "3 process(es) look like opencode servers"}},
		{"nothing counted but the check was incomplete", true, "/state", scanning(opencode.OrphanDirReport{Unreadable: 1}, nil), statusWarn,
			"could not be checked completely", []string{"1 session record(s) could not be read"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := checkOpencodeDirs(tc.enabled, tc.stateDir, tc.scan)
			if row.ID != "runtime.opencode.dirs" || row.Status != tc.want {
				t.Fatalf("got %+v, want status %s", row, tc.want)
			}
			if !strings.Contains(row.Summary, tc.summary) {
				t.Errorf("summary %q does not say %q", row.Summary, tc.summary)
			}
			for _, want := range tc.detail {
				if !strings.Contains(row.Detail, want) {
					t.Errorf("detail %q does not say %q", row.Detail, want)
				}
			}
			if tc.stateDir != "" && strings.Contains(row.Summary+row.Detail, tc.stateDir+"/") {
				t.Errorf("row carries a filesystem path: %+v", row)
			}
		})
	}

	// Through the whole check run: the seam is used, the row sits beside the
	// servers row, and a warning never fails the run.
	env := testDoctorEnv(map[string]string{"FLEET_RUNTIME_OPENCODE": "1", "FLEET_STATE_DIR": t.TempDir()})
	env.OpencodeDirs = scanning(opencode.OrphanDirReport{Removable: 3}, nil)
	rows := runChecks(context.Background(), env)
	if row := rowByID(t, rows, "runtime.opencode.dirs"); row.Status != statusWarn || !strings.Contains(row.Summary, "3 opencode session directory") {
		t.Errorf("through runChecks: %+v", row)
	}
}

// muster #999: the model list is warned about past two days, by the age of the
// catalog it was fetched from, however recently it was read.
func TestCheckOpencodeModels(t *testing.T) {
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	for _, tc := range []struct {
		name                  string
		read, fetched, failed int64
		summary               string
		want                  rowStatus
	}{
		{name: "refreshed today", read: ago(time.Hour), fetched: ago(3 * time.Hour), want: statusPass, summary: "refreshed 3 hour(s) ago"},
		{name: "just under two days", read: ago(time.Hour), fetched: ago(47 * time.Hour), want: statusPass, summary: "refreshed 47 hour(s) ago"},
		{name: "read today, fetched last week", read: ago(time.Hour), fetched: ago(7 * 24 * time.Hour), failed: ago(time.Hour), want: statusWarn, summary: "7 days old; the last refresh, 1 hour(s) ago, failed"},
		{name: "one failure since a fresh list", read: ago(time.Hour), fetched: ago(13 * time.Hour), failed: ago(time.Hour), want: statusPass, summary: "failed"},
		{name: "never refreshed, the last try failed", read: ago(time.Hour), failed: ago(time.Hour), want: statusWarn, summary: "never been refreshed"},
		{name: "an older build's file, old", read: ago(72 * time.Hour), want: statusWarn, summary: "last read 3 days ago"},
		{name: "an older build's file, fresh", read: ago(time.Hour), want: statusPass, summary: "no refresh is recorded yet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			dir := filepath.Join(state, "opencode")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			raw := fmt.Sprintf(`{"version":1,"readAtMs":%d,"ids":["openai/a"],"fetchedAtMs":%d,"refreshFailedAtMs":%d}`, tc.read, tc.fetched, tc.failed)
			if err := os.WriteFile(filepath.Join(dir, "catalog.json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			row := checkOpencodeModels(true, state, now)
			if row.Status != tc.want || !strings.Contains(row.Summary, tc.summary) {
				t.Errorf("row = %s %q, want %s holding %q", row.Status, row.Summary, tc.want, tc.summary)
			}
		})
	}
	for name, row := range map[string]doctorRow{
		"not enabled":    checkOpencodeModels(false, t.TempDir(), now),
		"no state dir":   checkOpencodeModels(true, "", now),
		"nothing stored": checkOpencodeModels(true, t.TempDir(), now),
	} {
		if row.Status != statusSkip {
			t.Errorf("%s: status %s, want skip (%s)", name, row.Status, row.Summary)
		}
	}
}

// muster #445: the runtime.opencode.sessions row names the sessions a restart cannot
// relaunch, with each one's age and size, and deletes nothing.
func TestDoctorOpencodeSessionsRow(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	const (
		day = 24 * time.Hour
		mib = int64(1 << 20)
		gib = int64(1 << 30)
	)
	scanning := func(r opencode.UnknownReport, err error) func(string) (opencode.UnknownReport, error) {
		return func(string) (opencode.UnknownReport, error) { return r, err }
	}
	notCalled := func(string) (opencode.UnknownReport, error) {
		t.Fatal("the scan ran for a row that is skipped")
		return opencode.UnknownReport{}, nil
	}
	sess := func(id string, age time.Duration, bytes int64) opencode.UnknownSession {
		return opencode.UnknownSession{ID: id, StartedAt: ago(age), Bytes: bytes, Measured: true}
	}
	failed := func(id string, age time.Duration, bytes int64) opencode.UnknownSession {
		s := sess(id, age, bytes)
		s.RelaunchFailed = true
		return s
	}
	many := opencode.UnknownReport{}
	for i := 0; i < 13; i++ {
		many.Sessions = append(many.Sessions, sess("ses_"+string(rune('a'+i)), time.Duration(20-i)*day, mib))
	}
	cases := []struct {
		name     string
		enabled  bool
		stateDir string
		scan     func(string) (opencode.UnknownReport, error)
		want     rowStatus
		summary  []string
		detail   []string
		absent   []string
	}{
		{"runtime not enabled", false, "/state", notCalled, statusSkip, []string{"not 1"}, nil, nil},
		{"no state directory", true, "", notCalled, statusSkip, []string{"FLEET_STATE_DIR"}, nil, nil},
		{"platform cannot list processes", true, "/state", scanning(opencode.UnknownReport{}, opencode.ErrScanUnsupported), statusSkip, []string{"cannot list"}, nil, nil},
		{"the listing failed", true, "/state", scanning(opencode.UnknownReport{}, errors.New("ps: read /state/opencode/dirs: denied")), statusUnknown,
			[]string{"could not be listed"}, []string{"FLEET_STATE_DIR/opencode/dirs"}, []string{"/state/"}},
		{"none", true, "/state", scanning(opencode.UnknownReport{}, nil), statusPass, []string{"no opencode session without a server is waiting"}, nil, nil},
		{"processes that cannot be inspected hide nothing when nothing is counted", true, "/state", scanning(opencode.UnknownReport{Uninspected: 4}, nil), statusPass,
			[]string{"no opencode session without a server is waiting"}, nil, nil},
		{"two sessions, with age and size", true, "/state", scanning(opencode.UnknownReport{Sessions: []opencode.UnknownSession{
			sess("ses_old", 5*day+3*time.Hour, 1*gib), sess("ses_new", 2*time.Hour+10*time.Minute, 512*mib)}}, nil), statusWarn,
			[]string{"2 opencode session(s) run no server and were not relaunched by a restart", "hold 1.5 GiB", "(the oldest 5d old)"},
			[]string{"ses_old (5d old, 1.0 GiB); ses_new (2h old, 512.0 MiB)", "oldest first", "each was created with caller-supplied environment", "needs re-creation",
				"listed dead", "Nothing here removes them", "a restart relaunches it"}, []string{"relaunch failed"}},
		{"a session whose relaunch failed at the last start, with age and size", true, "/state", scanning(opencode.UnknownReport{Sessions: []opencode.UnknownSession{
			failed("ses_down", 3*day, 7*mib)}}, nil), statusWarn,
			[]string{"1 opencode session(s) run no server and were not relaunched by a restart", "hold 7.0 MiB", "(the oldest 3d old)"},
			[]string{"ses_down (3d old, 7.0 MiB, relaunch failed)", "it was marked \"relaunch failed\"", "listed such a session unknown because its relaunch failed",
				"takes the mark off the first time one works", "clears this after the next start, not before", "Nothing here removes them"},
			[]string{"caller-supplied environment", "needs re-creation"}},
		{"both classes in one list, each said apart", true, "/state", scanning(opencode.UnknownReport{Sessions: []opencode.UnknownSession{
			sess("ses_env", 6*day, mib), failed("ses_down", 2*day, 2*mib), failed("ses_down2", day, mib)}}, nil), statusWarn,
			[]string{"3 opencode session(s)", "hold 4.0 MiB"},
			[]string{"ses_env (6d old, 1.0 MiB); ses_down (2d old, 2.0 MiB, relaunch failed); ses_down2 (24h old, 1.0 MiB, relaunch failed)",
				"1 was created with caller-supplied environment", "2 were marked \"relaunch failed\""}, nil},
		{"an age below an hour is minutes, one below two days is hours", true, "/state", scanning(opencode.UnknownReport{Sessions: []opencode.UnknownSession{
			sess("ses_a", 47*time.Hour, mib), sess("ses_b", 59*time.Minute, mib)}}, nil), statusWarn,
			[]string{"(the oldest 47h old)"}, []string{"ses_a (47h old, 1.0 MiB); ses_b (59m old, 1.0 MiB)"}, nil},
		{"a size that is a lower bound, and one that is missing", true, "/state", scanning(opencode.UnknownReport{Sessions: []opencode.UnknownSession{
			{ID: "ses_cut", StartedAt: ago(3 * day), Bytes: 2 * gib, Measured: true, Partial: true},
			{ID: "ses_foreign", StartedAt: ago(2 * day)}}}, nil), statusWarn,
			[]string{"hold at least 2.0 GiB"}, []string{"ses_cut (3d old, at least 2.0 GiB)", "ses_foreign (2d old, size not measured)"}, nil},
		{"nothing measured at all", true, "/state", scanning(opencode.UnknownReport{Sessions: []opencode.UnknownSession{{ID: "ses_a", StartedAt: ago(day)}}}, nil), statusWarn,
			[]string{"hold an unmeasured amount"}, []string{"ses_a (24h old, size not measured)"}, nil},
		{"a record with no start time", true, "/state", scanning(opencode.UnknownReport{Sessions: []opencode.UnknownSession{
			{ID: "ses_blank", Bytes: mib, Measured: true}, sess("ses_dated", 4*day, mib)}}, nil), statusWarn,
			[]string{"(the oldest 4d old)"}, []string{"ses_blank (age unknown, 1.0 MiB); ses_dated (4d old, 1.0 MiB)"}, nil},
		{"more sessions than the detail names", true, "/state", scanning(many, nil), statusWarn,
			[]string{"13 opencode session(s)", "(the oldest 20d old)"}, []string{"ses_a (20d old", "ses_j (11d old", "and 3 more"}, []string{"ses_k"}},
		{"records and processes that could not be read", true, "/state", scanning(opencode.UnknownReport{Unreadable: 2, Uninspected: 3,
			Sessions: []opencode.UnknownSession{sess("ses_a", day, mib)}}, nil), statusWarn,
			[]string{"1 opencode session(s)"}, []string{"2 session record(s) could not be read", "3 process(es) look like opencode servers"}, nil},
		{"only a record that cannot be read", true, "/state", scanning(opencode.UnknownReport{Unreadable: 1}, nil), statusWarn,
			[]string{"1 opencode session record(s) could not be read"}, []string{"closing the session removes it"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := checkOpencodeSessions(tc.enabled, tc.stateDir, now, tc.scan)
			if row.ID != "runtime.opencode.sessions" || row.Status != tc.want {
				t.Fatalf("got %+v, want status %s", row, tc.want)
			}
			for _, want := range tc.summary {
				if !strings.Contains(row.Summary, want) {
					t.Errorf("summary %q does not say %q", row.Summary, want)
				}
			}
			for _, want := range tc.detail {
				if !strings.Contains(row.Detail, want) {
					t.Errorf("detail %q does not say %q", row.Detail, want)
				}
			}
			for _, bad := range tc.absent {
				if strings.Contains(row.Summary+row.Detail, bad) {
					t.Errorf("row says %q: %+v", bad, row)
				}
			}
			if tc.stateDir != "" && strings.Contains(row.Summary+row.Detail, tc.stateDir+"/") {
				t.Errorf("row carries a filesystem path: %+v", row)
			}
		})
	}

	// Through the whole check run: the seam and the clock are used, the row sits beside
	// the dirs row, and a warning never fails the run.
	env := testDoctorEnv(map[string]string{"FLEET_RUNTIME_OPENCODE": "1", "FLEET_STATE_DIR": t.TempDir()})
	env.OpencodeUnknown = scanning(opencode.UnknownReport{Sessions: []opencode.UnknownSession{sess("ses_x", 3*day, 7*mib)}}, nil)
	env.Now = func() time.Time { return now }
	rows := runChecks(context.Background(), env)
	if row := rowByID(t, rows, "runtime.opencode.sessions"); row.Status != statusWarn || !strings.Contains(row.Detail, "ses_x (3d old, 7.0 MiB)") {
		t.Errorf("through runChecks: %+v", row)
	}

	// --skip names the row and the walk behind it does not run at all.
	env = testDoctorEnv(map[string]string{"FLEET_RUNTIME_OPENCODE": "1", "FLEET_STATE_DIR": t.TempDir()})
	env.Skip["runtime.opencode.sessions"] = true
	env.OpencodeUnknown = notCalled
	rows = runChecks(context.Background(), env)
	if row := rowByID(t, rows, "runtime.opencode.sessions"); row.Status != statusSkip {
		t.Errorf("a skipped row: %+v", row)
	}
}

// muster #445, end to end through the real accessor: a state directory a restart
// left behind, read by the doctor, with nothing removed.
func TestDoctorOpencodeSessionsRowReadsARealStateDirectory(t *testing.T) {
	state := t.TempDir()
	storeDir := filepath.Join(state, "opencode", "sessions")
	root := filepath.Join(state, "opencode", "dirs")
	started := time.Now().Add(-26 * time.Hour).UnixMilli()
	write := func(name, body string) {
		t.Helper()
		path := filepath.Join(storeDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mkdir := func(name string, size int) string {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, "xdg", "data"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "xdg", "data", "opencode.db"), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	rec := func(id, dir string, env bool, extra ...string) string {
		m := map[string]any{"version": 1, "id": id, "startedAtMs": started, "dir": dir}
		if env {
			m["envNames"] = []string{"MODEL_KEY"}
		}
		if len(extra) > 0 { // muster #446: the mark a start that failed to relaunch the session leaves
			m["relaunchFailedAtMs"] = started
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	left := mkdir("muster-opencode-1", 3000)
	relaunched := mkdir("muster-opencode-2", 5000)
	failedDir := mkdir("muster-opencode-3", 4000)
	write("ses_left.json", rec("ses_left", left, true))
	write("ses_plain.json", rec("ses_plain", relaunched, false))
	write("ses_failed.json", rec("ses_failed", failedDir, false, "failed"))

	env := testDoctorEnv(map[string]string{"FLEET_RUNTIME_OPENCODE": "1", "FLEET_STATE_DIR": state})
	rows := runChecks(context.Background(), env)
	row := rowByID(t, rows, "runtime.opencode.sessions")
	if row.Status == statusSkip && strings.Contains(row.Summary, "cannot list") {
		t.Skip("this platform cannot list processes with their environment")
	}
	if row.Status != statusWarn || !strings.Contains(row.Summary, "2 opencode session(s)") {
		t.Fatalf("got %+v; want two sessions counted (the plain one is relaunched by a restart, no start has failed it)", row)
	}
	if !strings.Contains(row.Detail, "ses_left (26h old, 3 KiB)") || !strings.Contains(row.Detail, "ses_failed (26h old, 4 KiB, relaunch failed)") ||
		strings.Contains(row.Detail, "ses_plain") {
		t.Errorf("detail = %q; want ses_left and ses_failed with their age and size, and not ses_plain", row.Detail)
	}
	if strings.Contains(row.Summary+row.Detail, state) {
		t.Errorf("row carries a filesystem path: %+v", row)
	}
	// Nothing was removed or rewritten.
	for _, p := range []string{filepath.Join(storeDir, "ses_left.json"), filepath.Join(storeDir, "ses_plain.json"), filepath.Join(storeDir, "ses_failed.json"),
		filepath.Join(left, "xdg", "data", "opencode.db"), filepath.Join(relaunched, "xdg", "data", "opencode.db"), filepath.Join(failedDir, "xdg", "data", "opencode.db")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("the doctor removed %s: %v", filepath.Base(p), err)
		}
	}
}

func TestHumanSize(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1 KiB", 1025: "2 KiB", 5 << 20: "5.0 MiB", 3 << 30: "3.0 GiB"} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %q; want %q", n, got, want)
		}
	}
}

// muster #401: the runtime.opencode.providers row shows the policy the service
// will enforce, and fails — naming the entry — on one it will refuse to start on.
func TestCheckOpencodeProviders(t *testing.T) {
	cases := []struct {
		name    string
		enabled bool
		raw     string
		want    rowStatus
		summary string
		detail  []string
	}{
		{"runtime not enabled", false, "opencode/", statusSkip, "not 1", nil},
		{"unset", true, "", statusPass, `any provider except the runtime's built-in hosted provider "opencode"`, nil},
		{"providers alone", true, "deepseek, opencode", statusPass, `only "deepseek", "opencode"`, nil},
		{"an exact-model allowlist", true, "deepseek,opencode/deepseek-v4.1-flash,opencode/deepseek-v4-pro", statusPass,
			`only "deepseek", "opencode/deepseek-v4.1-flash", "opencode/deepseek-v4-pro"`,
			[]string{"model rules are checked when a session is created", "Name exact models", "not a free-tier"}},
		{"a deny glob", true, "deepseek,opencode,!opencode/*-free", statusPass, `denied: "!opencode/*-free"`,
			[]string{"model rules are checked"}},
		{"a malformed entry", true, "deepseek,opencode/", statusFail, "does not parse",
			[]string{`provider policy entry "opencode/"`, "nothing follows"}},
		{"a deny with no model", true, "!opencode", statusFail, "does not parse", []string{`entry "!opencode"`, "a deny names models"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := checkOpencodeProviders(tc.enabled, tc.raw)
			if row.ID != "runtime.opencode.providers" || row.Status != tc.want {
				t.Fatalf("got %+v, want status %s", row, tc.want)
			}
			if !strings.Contains(row.Summary, tc.summary) {
				t.Errorf("summary %q does not say %q", row.Summary, tc.summary)
			}
			for _, want := range tc.detail {
				if !strings.Contains(row.Detail, want) {
					t.Errorf("detail %q does not say %q", row.Detail, want)
				}
			}
			if tc.want == statusPass && tc.raw == "deepseek, opencode" && row.Detail != "" {
				t.Errorf("a policy of providers alone carries a model-rule note: %q", row.Detail)
			}
		})
	}

	// Through the whole run, with no FLEET_CONFIG: the policy is in the
	// environment, so the row does not depend on the file.
	env := testDoctorEnv(map[string]string{"FLEET_RUNTIME_OPENCODE": "1", "FLEET_OPENCODE_PROVIDERS": "opencode/"})
	rows := runChecks(context.Background(), env)
	if row := rowByID(t, rows, "runtime.opencode.providers"); row.Status != statusFail || !strings.Contains(row.Detail, `"opencode/"`) {
		t.Errorf("through runChecks: %+v", row)
	}
}

// muster #596: how often the driver stopped a runtime as wedged is on the row, whether
// or not any session is left unknown, so a regression shows without the service log.
func TestCheckOpencodeSessionsSaysHowOftenRuntimesWereStoppedAsWedged(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	scan := func(rep opencode.UnknownReport) func(string) (opencode.UnknownReport, error) {
		return func(string) (opencode.UnknownReport, error) { return rep, nil }
	}
	const want = "runtimes stopped as wedged: 2 in the last hour, 5 in the last 24 hours"

	row := checkOpencodeSessions(true, "/state", now, scan(opencode.UnknownReport{WedgeStopsHour: 2, WedgeStopsDay: 5}))
	if row.Status != statusPass || !strings.Contains(row.Detail, want) {
		t.Errorf("with no session left unknown: %+v; want a pass that says %q", row, want)
	}

	row = checkOpencodeSessions(true, "/state", now, scan(opencode.UnknownReport{
		WedgeStopsHour: 2, WedgeStopsDay: 5,
		Sessions: []opencode.UnknownSession{{ID: "ses_a", StartedAt: now.Add(-time.Hour), Measured: true}},
	}))
	if row.Status != statusWarn || !strings.Contains(row.Detail, want) {
		t.Errorf("with a session left unknown: %+v; want a warning that says %q", row, want)
	}

	row = checkOpencodeSessions(true, "/state", now, scan(opencode.UnknownReport{}))
	if !strings.Contains(row.Detail, "runtimes stopped as wedged: 0 in the last hour, 0 in the last 24 hours") {
		t.Errorf("no stop at all must still be said, as zero: %+v", row)
	}
}
