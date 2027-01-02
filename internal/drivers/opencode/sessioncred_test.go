package opencode

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// muster #637: a caller may never name the session-credential variable, whether
// or not per-session credentials are switched on. Naming it would let a create
// choose the file the session reads as its own credential, which is worse than
// the credential not existing — so the driver refuses at the door, like every
// other reserved name, before any side effect.
func TestCreate_RefusesTheReservedCredentialVariable(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)

	_, err := d.Create(context.Background(), fleet.RequestFrom(fleet.Caller{}), "key",
		fleet.SessionSpec{Cwd: "/work/x", Env: map[string]string{sessioncred.EnvName: "/some/chosen/path"}})
	if err == nil {
		t.Fatalf("Create naming %s succeeded, want a refusal", sessioncred.EnvName)
	}
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("error = %v (%T), want *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorInvalid {
		t.Errorf("kind = %q, want invalid", fe.Kind)
	}
	if !strings.Contains(fe.Message, sessioncred.EnvName) {
		t.Errorf("message %q must name the reserved variable", fe.Message)
	}
}

// credentialStoreForTest returns sessioncred's own store over a fresh directory,
// and that directory, so a create can be watched through what it leaves on disk.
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

// tokenFilesForTest counts the token files under a state directory — sessioncred's
// own layout, which a driver test reads to see what a create kept or removed.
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

// A successful create hands the session's OWN PROCESS the owner-only PATH of its
// token file through the environment, and nothing else: the path names a file, and
// the file's value is the session's own credential. The process really is started
// here, so what is asserted is what the operating system handed the child.
func TestCreate_DeliversTheSessionTokenFile(t *testing.T) {
	st, s := credentialStoreForTest(t)
	d, _ := newIsolatedDriver(t, WithSessionCredentials(s))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})

	vars := inside(t, d, sess.ID).vars()
	tokenPath := vars[sessioncred.EnvName]
	if tokenPath == "" {
		t.Fatalf("the session's process has no %s in its environment", sessioncred.EnvName)
	}
	if want := filepath.Join(st.Dir(), "session-tokens"); !strings.HasPrefix(tokenPath, want+string(filepath.Separator)) {
		t.Fatalf("%s = %q, want a path under %q", sessioncred.EnvName, tokenPath, want)
	}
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
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("reading the token file: %v", err)
	}
	id, ok := s.Lookup(strings.TrimSpace(string(raw)))
	if !ok {
		t.Fatal("the token in the delivered file does not look up")
	}
	if id.Runtime != DefaultRuntime || id.ID != sess.ID {
		t.Fatalf("the token looks up as %+v, want %s/%s", id, DefaultRuntime, sess.ID)
	}
}

// A create that fails demonstrably — the runtime answered, with the caller still
// there — leaves no credential behind: the token file the mint wrote is gone, so
// nothing on disk claims a session that was never started.
func TestCreate_FailedStartLeavesNoCredential(t *testing.T) {
	st, s := credentialStoreForTest(t)
	d, _ := newIsolatedDriver(t, WithSessionCredentials(s))
	cwd := t.TempDir()
	// The stand-in refuses the create when this marker sits in the session's own
	// working directory (fakeopencode_test.go).
	if err := os.WriteFile(filepath.Join(cwd, ".fake-fail-create"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := d.Create(ctx, testReq, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}); err == nil {
		t.Fatal("Create returned nil for a failed start")
	}
	if n := tokenFilesForTest(t, st); n != 0 {
		t.Fatalf("token files = %d, want 0 for a clear failure", n)
	}
}

// A relaunched session keeps the credential it was created with: the store still
// holds a record for its id, so the process started in its place is handed the SAME
// token file — across a service restart, which is exactly when nothing else of the
// create survives. The same holds whenever the driver starts the session's process
// again without re-creating the session: a park and its next input, a restart that
// left the session unknown and a revive, and — for a sandboxed session — the record
// it leaves behind, which must never gain the token's path.
func TestRelaunchKeepsTheSessionCredential(t *testing.T) {
	t.Run("a service restart", func(t *testing.T) {
		dir := t.TempDir()
		st1, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		s1, err := sessioncred.Open(st1)
		if err != nil {
			t.Fatal(err)
		}
		d1 := newStateDriver(t, dir, WithSessionCredentials(s1))
		sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "survivor"})
		tokenPath := inside(t, d1, sess.ID).vars()[sessioncred.EnvName]
		if tokenPath == "" {
			t.Fatalf("the created session has no %s", sessioncred.EnvName)
		}
		if err := d1.Shutdown(); err != nil {
			t.Fatal(err)
		}

		// The restart reloads the credential store from the same directory.
		st2, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		s2, err := sessioncred.Open(st2)
		if err != nil {
			t.Fatal(err)
		}
		d2 := newStateDriver(t, dir, WithSessionCredentials(s2))
		t.Cleanup(func() { _ = d2.Shutdown() })
		if _, ok := listed(t, d2)[sess.ID]; !ok {
			t.Fatalf("the session is not listed after the restart")
		}
		after := inside(t, d2, sess.ID).vars()
		if got := after[sessioncred.EnvName]; got != tokenPath {
			t.Fatalf("a relaunched session's %s = %q, want the created file %q", sessioncred.EnvName, got, tokenPath)
		}
		raw, err := os.ReadFile(tokenPath)
		if err != nil {
			t.Fatalf("the token file did not survive the restart: %v", err)
		}
		id, ok := s2.Lookup(strings.TrimSpace(string(raw)))
		if !ok || id.ID != sess.ID {
			t.Fatalf("the token looks up as %+v (ok=%v), want the relaunched session %s", id, ok, sess.ID)
		}
	})

	// A park stops the session's server; the next input starts it again on a NEW
	// process (park_test.go's model). The credential survives that, because the
	// session was never re-created, and the new process is handed the SAME file.
	t.Run("a park and its next input", func(t *testing.T) {
		_, s := credentialStoreForTest(t)
		d, clock, _, _ := newParkDriver(t, WithSessionCredentials(s))
		sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "parker"})
		before := inside(t, d, sess.ID).vars()[sessioncred.EnvName]
		if before == "" {
			t.Fatalf("the created session has no %s", sessioncred.EnvName)
		}
		parkSession(t, d, clock, sess.ID)

		if _, err := sendText(t, d, sess.SessionRef, "wake up"); err != nil {
			t.Fatalf("Send to a parked session: %v", err)
		}
		after := inside(t, d, sess.ID).vars()[sessioncred.EnvName]
		if after != before {
			t.Fatalf("an unparked session's %s = %q, want the created file %q", sessioncred.EnvName, after, before)
		}
	})

	// A restart that could not reach a session's runtime leaves it "needs
	// re-creation"; the caller brings it back with Revive, which starts a fresh
	// process (leftUnknown/reviveWith). That process, too, is handed the file the
	// create minted, which the shared store still holds.
	t.Run("a revive", func(t *testing.T) {
		_, s := credentialStoreForTest(t)
		d2, sess := leftUnknown(t, t.TempDir(), fleet.SessionSpec{Env: map[string]string{"MODEL_KEY": "v"}}, nil, WithSessionCredentials(s))
		want := s.PathFor(DefaultRuntime, sess.ID)
		if want == "" {
			t.Fatalf("the created session left no credential record for %s", sess.ID)
		}
		if _, err := reviveWith(d2, sess, map[string]string{"MODEL_KEY": "v"}); err != nil {
			t.Fatalf("Revive: %v", err)
		}
		if got := inside(t, d2, sess.ID).vars()[sessioncred.EnvName]; got != want {
			t.Fatalf("a revived session's %s = %q, want the created file %q", sessioncred.EnvName, got, want)
		}
	})

	// The other half of the driver's sandbox grant (launch.go): the path is added
	// to a COPY of the sandbox the create asked for, so the record — which keeps
	// the caller's own spec.Sandbox and its own environment names — never gains it.
	// The process itself really is handed the path, so the absence below is the
	// record's doing and not a create that minted nothing.
	t.Run("a sandboxed session's record", func(t *testing.T) {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		prev := sandbox.Launcher()
		sandbox.SetLauncher(exe)
		t.Cleanup(func() { sandbox.SetLauncher(prev) })

		dir := t.TempDir()
		_, s := credentialStoreForTest(t)
		d := newStateDriver(t, dir, WithSessionCredentials(s))
		t.Cleanup(func() { _ = d.Shutdown() })
		requireSandboxHost(t, d)

		cwd, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// A grant the create really has to carry, so the record's read paths are
		// not empty by accident: exactly the caller's, and never the token's.
		grant, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		sb := fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{fleet.AbsolutePath(grant)}}
		sess := mustCreate(t, d, "k-sbx", fleet.SessionSpec{
			Cwd:     fleet.AbsolutePath(cwd),
			Sandbox: &sb,
			Env:     map[string]string{"MODEL_KEY": "v"},
		})
		tokenPath := inside(t, d, sess.ID).vars()[sessioncred.EnvName]
		if tokenPath == "" {
			t.Fatalf("the sandboxed session was handed no %s", sessioncred.EnvName)
		}

		rec := parkedRecordOf(t, dir, sess.ID)
		if !containsString(rec.EnvNames, "MODEL_KEY") {
			t.Errorf("the record lost the caller's own environment names: %v", rec.EnvNames)
		}
		if containsString(rec.EnvNames, sessioncred.EnvName) {
			t.Errorf("the record names %s among the caller's environment names: %v", sessioncred.EnvName, rec.EnvNames)
		}
		if rec.Sandbox == nil {
			t.Fatal("the record of a sandboxed session states no sandbox, so its read paths cannot be checked")
		}
		if len(rec.Sandbox.ReadPaths) != 1 || rec.Sandbox.ReadPaths[0] != fleet.AbsolutePath(grant) {
			t.Errorf("the record's sandbox read paths = %v, want the caller's own [%s]", rec.Sandbox.ReadPaths, grant)
		}
		for _, p := range rec.Sandbox.ReadPaths {
			if string(p) == tokenPath {
				t.Errorf("the record's sandbox holds the token path %q; the grant belongs to a copy, not the caller's spec", tokenPath)
			}
		}
	})
}

// The catalog probe starts a runtime of its own to read the model list at
// start-up (refreshCatalog), through the same startServerIn a create uses — but
// it is not a create and must mint no session credential. Minting lives in
// Create, never in startServerIn, so the probe cannot leave a token behind. The
// control create below mints, which is what makes the zero above the probe's
// doing and not a driver that never mints at all.
func TestCatalogProbeMintsNothing(t *testing.T) {
	st, s := credentialStoreForTest(t)
	d, _ := newIsolatedDriver(t, WithSessionCredentials(s))
	// The start-up read waits out the runtime's settle window; a test should not
	// spend the default eight seconds on it.
	d.catalogSettle, d.catalogPoll = 100*time.Millisecond, 5*time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	d.refreshCatalog(ctx, true)
	if n := tokenFilesForTest(t, st); n != 0 {
		t.Fatalf("token files = %d after the catalog probe, want 0: the probe is not a create and mints no credential", n)
	}

	// The control: a create on the same driver does mint.
	mustCreate(t, d, "k1", fleet.SessionSpec{})
	if n := tokenFilesForTest(t, st); n != 1 {
		t.Fatalf("token files = %d after a create, want 1", n)
	}
}
