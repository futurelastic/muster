package tmux

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// muster #637: the wrapper must drop an inherited credential variable BEFORE
// it applies the caller's staged environment. A value inherited from the
// service's own environment could name a different session's token file, and an
// inherited value must never win — dropping it after the staged file would
// instead make the inherited value the winner whenever the create did not set
// one, which is exactly the wrong session's credential.
func TestEnvScriptDropsTheCredentialBeforeStaging(t *testing.T) {
	i := strings.Index(envRecordScript, "unset "+sessioncred.EnvName)
	if i < 0 {
		t.Fatalf("the wrapper must unset %s", sessioncred.EnvName)
	}
	stage := strings.Index(envRecordScript, `export "$fleet_env_line"`)
	if stage < 0 {
		t.Fatal("the wrapper must apply the staged environment")
	}
	if stage < i {
		t.Fatalf("the unset of %s must come before the staged environment is applied", sessioncred.EnvName)
	}
}

// The real script, run through a real shell, with the variable inherited: the
// agent that starts must not see the inherited value at all.
func TestWrapperDropsAnInheritedTokenFile(t *testing.T) {
	sh := shellForTest(t)
	record := filepath.Join(t.TempDir(), "rec")

	cmd := exec.Command(sh, "-c", envRecordScript, "muster", record, "", "",
		"/bin/sh", "-c", `printf '%s' "$`+sessioncred.EnvName+`"`)
	cmd.Env = append(os.Environ(), sessioncred.EnvName+"=/some/other/session/token")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run wrapper: %v", err)
	}
	if got := string(out); got != "" {
		t.Fatalf("the agent saw %s=%q; an inherited value must be dropped", sessioncred.EnvName, got)
	}
}

// When the create does stage one, the staged value is what the agent sees, even
// though an inherited value was present in the service's own environment.
func TestEnvScriptStagedCredentialWins(t *testing.T) {
	sh := shellForTest(t)
	dir := t.TempDir()
	record := filepath.Join(dir, "rec")
	envPath := filepath.Join(dir, "env")
	const staged = "/staged/session/token"
	if err := os.WriteFile(envPath, []byte(sessioncred.EnvName+"="+staged+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(sh, "-c", envRecordScript, "muster", record, envPath, "",
		"/bin/sh", "-c", `printf '%s' "$`+sessioncred.EnvName+`"`)
	cmd.Env = append(os.Environ(), sessioncred.EnvName+"=/some/other/session/token")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run wrapper: %v", err)
	}
	if got := string(out); got != staged {
		t.Fatalf("the agent saw %s=%q, want the staged %q", sessioncred.EnvName, got, staged)
	}
}

// credentialStoreForTest returns a state directory and the session-credential
// store over it, so a create can be watched through what it leaves on disk.
func credentialStoreForTest(t *testing.T) (*state.Store, *sessioncred.Store) {
	t.Helper()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	s, err := sessioncred.Open(st)
	if err != nil {
		t.Fatalf("sessioncred.Open: %v", err)
	}
	return st, s
}

// tokenFilesForTest counts the token files under the state directory —
// sessioncred's own layout, which a driver test reads to see what a create kept
// or removed.
func tokenFilesForTest(t *testing.T, st *state.Store) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(st.Dir(), "session-tokens"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0
		}
		t.Fatalf("reading the token directory: %v", err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			n++
		}
	}
	return n
}

// The create's terminal step is the one step that can leave an unknown outcome:
// the multiplexer's answer never arrived because the call was killed, so the
// session may still have started. The credential must be SETTLED, not deleted —
// a token a live session may be holding must not vanish, and a later listing (or
// a retrying create) decides. Before this, the create tested the error for a
// context cause, but a killed command surfaces as "signal: killed", so it
// deleted the credential of a session that was still running.
func TestCreate_UnknownStartOutcomeKeepsTheCredential(t *testing.T) {
	st, s := credentialStoreForTest(t)
	f := twoSessions()
	f.failCreate = true

	ctx, cancel := context.WithCancel(context.Background())
	d := New("testbox",
		withExec(func(c context.Context, name string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "new-session" {
				// The caller went away while the multiplexer was starting the
				// session: the outcome is unknown, not a failure.
				cancel()
			}
			return f.exec(c, name, args...)
		}),
		withNonce(func() string { return testNonce }),
		WithSessionCredentials(s),
	)
	if _, err := d.Create(ctx, testCaller, "k", fleet.SessionSpec{Cwd: "/w", Name: "n"}); err == nil {
		t.Fatal("Create returned nil for a start whose answer never arrived")
	}
	if n := tokenFilesForTest(t, st); n != 1 {
		t.Fatalf("token files = %d, want 1: the credential of an unknown outcome must be kept", n)
	}
}

// A create that fails demonstrably — the multiplexer answered, and the answer was
// an error with the caller still there — leaves no credential behind.
// A successful create hands the session the OWNER-ONLY PATH of its token file
// through the staged environment, and nothing else: the path names a file, and
// the value in that file is the session's credential. The caller's own spec.Env
// is never touched, so the session's identity is not overwritten by delivery.
func TestCreate_DeliversTheSessionTokenFile(t *testing.T) {
	st, s := credentialStoreForTest(t)
	f := twoSessions()
	d := New("testbox",
		withExec(f.exec),
		withNonce(func() string { return testNonce }),
		WithState(st),
		WithSessionCredentials(s),
	)
	spec := fleet.SessionSpec{Cwd: "/w", Name: "n"}
	sess, err := d.Create(context.Background(), testCaller, "k", spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if n := tokenFilesForTest(t, st); n != 1 {
		t.Fatalf("token files = %d, want 1 after a successful start", n)
	}

	// The staged file the session's wrapper reads: the create writes it under
	// the state directory, named after the nonce the test pins.
	envPath := filepath.Join(st.Dir(), "env", "spec-env-"+testNonce)
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("reading the staged environment: %v", err)
	}
	tokenPath := ""
	for _, line := range strings.Split(string(raw), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if ok && name == sessioncred.EnvName {
			tokenPath = value
		}
	}
	if tokenPath == "" {
		t.Fatalf("the staged environment did not name %s: %q", sessioncred.EnvName, string(raw))
	}
	if want := filepath.Join(st.Dir(), "session-tokens"); !strings.HasPrefix(tokenPath, want+string(filepath.Separator)) {
		t.Fatalf("%s = %q, want a path under %q", sessioncred.EnvName, tokenPath, want)
	}

	// What the session reads from that path is its own credential: the token
	// looks up as this session, and the file is owner-only.
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat %q: %v", tokenPath, err)
	}
	// Owner-only, by the same oracle across platforms: the Unix 0600 mode here,
	// and the file's access list on Windows, which has no POSIX mode bits to
	// compare (a bare mode read there reports a value the platform does not set).
	if runtime.GOOS == "windows" {
		if r := privfs.Check(tokenPath); r.Verdict != privfs.OwnerOnly {
			t.Fatalf("token file is %s (%s), want owner-only", r.Verdict, r.Detail)
		}
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file mode = %o, want 600", perm)
	}
	tok, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("reading the token file: %v", err)
	}
	token := strings.TrimSpace(string(tok))
	id, ok := s.Lookup(token)
	if !ok {
		t.Fatal("the token in the delivered file does not look up")
	}
	if id.Runtime != DefaultRuntime || id.ID != sess.ID {
		t.Fatalf("the token looks up as %+v, want %s/%s", id, DefaultRuntime, sess.ID)
	}

	// The credential reaches the session through the staged FILE, never on the
	// multiplexer's command line: an argument is visible to every process on the
	// machine. A create really ran the multiplexer — asserted first, so an empty
	// call list cannot pass this by having nothing to look at — and none of the
	// arguments the driver handed it carries the token.
	ranNewSession := false
	for _, call := range f.calls {
		if len(call) > 0 && call[0] == "new-session" {
			ranNewSession = true
		}
		for _, arg := range call {
			if strings.Contains(arg, token) {
				t.Fatalf("a multiplexer argument carries the session's token: %q", arg)
			}
		}
	}
	if !ranNewSession {
		t.Fatal("no new-session call was recorded; the argument scan would prove nothing")
	}

	// Delivery is through the file, not the spec: the caller's env is untouched.
	if v, ok := spec.Env[sessioncred.EnvName]; ok {
		t.Fatalf("the create put %s=%q into the caller's spec.Env", sessioncred.EnvName, v)
	}
}

func TestCreate_FailedStartLeavesNoCredential(t *testing.T) {
	st, s := credentialStoreForTest(t)
	f := twoSessions()
	f.failCreate = true
	d := New("testbox",
		withExec(f.exec),
		withNonce(func() string { return testNonce }),
		WithSessionCredentials(s),
	)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Cwd: "/w", Name: "n"}); err == nil {
		t.Fatal("Create returned nil for a failed start")
	}
	if n := tokenFilesForTest(t, st); n != 0 {
		t.Fatalf("token files = %d, want 0 for a clear failure", n)
	}
}

func TestWithCredentialGrant(t *testing.T) {
	const path = "/var/lib/muster/session-tokens/abc.token"

	if got := withCredentialGrant(nil, path); got != nil {
		t.Fatalf("a nil spec stays nil, got %+v", got)
	}

	sb := &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{"/existing"}}
	if got := withCredentialGrant(sb, ""); got != sb {
		t.Fatal("an empty path must return the spec unchanged")
	}

	got := withCredentialGrant(sb, path)
	if !reflect.DeepEqual(got.ReadPaths, []fleet.AbsolutePath{"/existing", path}) {
		t.Fatalf("ReadPaths = %v", got.ReadPaths)
	}
	if !reflect.DeepEqual(sb.ReadPaths, []fleet.AbsolutePath{"/existing"}) {
		t.Fatalf("the caller's spec was mutated: %v", sb.ReadPaths)
	}

	again := withCredentialGrant(got, path)
	if !reflect.DeepEqual(again.ReadPaths, got.ReadPaths) {
		t.Fatalf("adding the same path twice must not duplicate it: %v", again.ReadPaths)
	}
}

// A replayed create mints nothing: a completed key's session is returned as it
// is, and it already has the one token file its create made. Minting again would
// leave a second file for a session that was never started.
func TestCreate_ReplayMintsNothing(t *testing.T) {
	st, s := credentialStoreForTest(t)
	f := twoSessions()
	d := New("testbox",
		withExec(f.exec),
		withNonce(func() string { return testNonce }),
		WithState(st),
		WithSessionCredentials(s),
	)
	spec := fleet.SessionSpec{Cwd: "/w", Name: "n"}
	first, err := d.Create(context.Background(), testCaller, "replay-k", spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if n := tokenFilesForTest(t, st); n != 1 {
		t.Fatalf("token files = %d, want 1 after the first create", n)
	}
	// #234: the replay is corroborated against what is actually running, so the
	// first create's session must be listed live for the key to be replayed.
	f.addSession(fakeSession{name: first.ID, paneID: "%" + first.ID, cwd: "/w", pid: 901,
		created: 1785760000, title: "2_1_220"}, idleFixtureFor(first.ID))
	second, err := d.Create(context.Background(), testCaller, "replay-k", spec)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("replay returned %q, want the recorded %q", second.ID, first.ID)
	}
	if n := tokenFilesForTest(t, st); n != 1 {
		t.Fatalf("token files = %d, want 1: a replayed create must not mint a second credential", n)
	}
}

// A duplicate requested name is resolved to a numbered one, and each credential
// is bound to the name its own session actually carries — the earlier holder of
// the requested name keeps its own, and the newcomer is not handed it. The pair
// of cases below differ in whether the newcomer starts: one resolves to the SAME
// name and fails, one is numbered and lives. Either way the winner keeps its own.
func TestCreate_DuplicateNameLeavesTheWinnersCredential(t *testing.T) {
	// The losing create resolves to the name the winner already carries (the
	// winner is not live in the fake, so the name is free to resolve to again),
	// mints and binds its own credential — and then the multiplexer refuses to
	// start it. Its minted credential must go, and the winner's must remain,
	// still bound to "n".
	t.Run("a failed duplicate create leaves the winner's", func(t *testing.T) {
		st, s := credentialStoreForTest(t)
		f := twoSessions()
		d := New("testbox",
			withExec(f.exec),
			withNonce(func() string { return testNonce }),
			WithState(st),
			WithSessionCredentials(s),
		)
		spec := fleet.SessionSpec{Cwd: "/w", Name: "n"}
		first, err := d.Create(context.Background(), testCaller, "k1", spec)
		if err != nil {
			t.Fatalf("first create: %v", err)
		}
		if first.ID != "n" {
			t.Fatalf("first create resolved to %q, want %q", first.ID, "n")
		}
		winnerPath := s.PathFor(DefaultRuntime, "n")
		if winnerPath == "" {
			t.Fatal("the winning create left no credential record for n")
		}
		winnerRaw, err := os.ReadFile(winnerPath)
		if err != nil {
			t.Fatalf("reading the winner's token file: %v", err)
		}
		winnerToken := strings.TrimSpace(string(winnerRaw))

		// The winner is deliberately NOT added to the fake's sessions, so this
		// next create resolves to the same "n" and then fails at new-session.
		f.failCreate = true
		if _, err := d.Create(context.Background(), testCaller, "k2", spec); err == nil {
			t.Fatal("a duplicate create whose start failed returned no error")
		}

		if n := tokenFilesForTest(t, st); n != 1 {
			t.Fatalf("token files = %d, want 1: a failed duplicate must leave only the winner's", n)
		}
		if got := s.PathFor(DefaultRuntime, "n"); got != winnerPath {
			t.Fatalf("the credential for n is now %q, want the winner's %q", got, winnerPath)
		}
		if owners := tokenOwners(t, st, s); len(owners) != 1 || owners[0] != "n" {
			t.Fatalf("token owners = %v, want only the winning session %q", owners, "n")
		}
		raw, err := os.ReadFile(winnerPath)
		if err != nil {
			t.Fatalf("the winner's token file did not survive the failed duplicate: %v", err)
		}
		if got := strings.TrimSpace(string(raw)); got != winnerToken {
			t.Fatal("the surviving token file is not the one the winning create wrote")
		}
	})

	// The newcomer starts, is numbered because the name is taken, and keeps its
	// own credential beside the winner's.
	t.Run("a numbered newcomer keeps its own", func(t *testing.T) {
		st, s := credentialStoreForTest(t)
		f := twoSessions()
		d := New("testbox",
			withExec(f.exec),
			withNonce(func() string { return testNonce }),
			WithState(st),
			WithSessionCredentials(s),
		)
		spec := fleet.SessionSpec{Cwd: "/w", Name: "n"}
		first, err := d.Create(context.Background(), testCaller, "k1", spec)
		if err != nil {
			t.Fatalf("first create: %v", err)
		}
		if first.ID != "n" {
			t.Fatalf("first create resolved to %q, want %q", first.ID, "n")
		}
		// The requested name is taken now, so the next create must be numbered.
		f.addSession(fakeSession{name: "n", paneID: "%n", cwd: "/w", pid: 901,
			created: 1785760000, title: "2_1_220"}, idleFixtureFor("n"))
		second, err := d.Create(context.Background(), testCaller, "k2", spec)
		if err != nil {
			t.Fatalf("second create: %v", err)
		}
		if second.ID != "n-2" {
			t.Fatalf("a duplicate name resolved to %q, want %q", second.ID, "n-2")
		}

		owners := tokenOwners(t, st, s)
		if len(owners) != 2 {
			t.Fatalf("token owners = %v, want exactly the two sessions", owners)
		}
		for _, want := range []string{"n", "n-2"} {
			if !containsString(owners, want) {
				t.Errorf("no token file looks up as %q: %v", want, owners)
			}
		}
	})
}

// tokenOwners returns the session id every token file under the store's token
// directory looks up as, by reading each file's value.
func tokenOwners(t *testing.T, st *state.Store, s *sessioncred.Store) []string {
	t.Helper()
	dir := filepath.Join(st.Dir(), "session-tokens")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading the token directory: %v", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("reading %s: %v", e.Name(), err)
		}
		id, ok := s.Lookup(strings.TrimSpace(string(raw)))
		if !ok {
			t.Fatalf("token file %s does not look up", e.Name())
		}
		out = append(out, id.ID)
	}
	return out
}

// A confined session can read its own token file: the path the create handed it
// through the staged environment is granted in the generated profile, and the
// grant is the file alone — never the whole directory beside it. No real sandbox
// runs here; this is the profile text the launcher would apply.
func TestCreate_SandboxMayReadTheTokenFile(t *testing.T) {
	st, s := credentialStoreForTest(t)
	e := newSandboxEnv(t, WithState(st), WithSessionCredentials(s))
	sess, err := e.create("k1", "gamma", &fleet.SandboxSpec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// The session's own token path, from the staged environment it was handed.
	envPath := filepath.Join(st.Dir(), "env", "spec-env-"+testNonce)
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("reading the staged environment: %v", err)
	}
	tokenPath := ""
	for _, line := range strings.Split(string(raw), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if ok && name == sessioncred.EnvName {
			tokenPath = value
		}
	}
	if tokenPath == "" {
		t.Fatalf("the staged environment did not name %s", sessioncred.EnvName)
	}

	// The generated profile grants a read of exactly that path. The sandbox
	// directory follows the driver's state store, which the extra WithState above
	// replaced, so it is derived from st rather than the environment's own root.
	layout := newSandboxLayout(filepath.Join(st.Dir(), "sandbox"), sess.ID)
	b, err := os.ReadFile(layout.profile)
	if err != nil {
		t.Fatalf("reading the profile: %v", err)
	}
	prof := string(b)
	if !containsString(profileReads(t, prof), tokenPath) {
		t.Fatalf("the profile grants no read of the session's token file %q: %v", tokenPath, profileReads(t, prof))
	}
	if !strings.Contains(prof, `(subpath "`+tokenPath+`")`) {
		t.Fatalf("the profile does not name the token file %q as a read subpath", tokenPath)
	}
	// And it is the file, not everything beside it.
	if containsString(profileReads(t, prof), st.Dir()) {
		t.Errorf("the profile grants the whole state directory %q, not just the token file", st.Dir())
	}
}
