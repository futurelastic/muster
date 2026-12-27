//go:build !windows

package tmux

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// This file exercises the driver against a real multiplexer holding real
// sessions, on a server the test starts and ends itself (newServerRig). It is
// opt-in (FLEET_TMUX_INTEGRATION=1) because it needs a multiplexer.
//
// It once read the machine's default server, which is where somebody's live
// work can be, and since the service moved to a server of its own name (#545)
// that server is normally empty, so these tests skipped (#861). The check at
// the foot of this file keeps any test from going back.

// ownRig is a private multiplexer with two sessions of the test's own on the
// server the driver runs on, each in a directory of its own.
type ownRig struct {
	*serverRig
	d *Driver
	// cwd is the directory of each session, by session name.
	cwd map[string]string
}

func newOwnRig(t *testing.T) *ownRig {
	t.Helper()
	r := &ownRig{serverRig: newServerRig(t), cwd: map[string]string{}}
	for _, name := range []string{"live-a", "live-b"} {
		r.start(name, resolvedTempDir(t))
	}
	r.d = New("local", WithBinary(r.wrapper), WithServer(r.name))
	return r
}

// start puts a session on the driver's server, beside the driver.
func (r *ownRig) start(name, dir string) {
	r.t.Helper()
	if o, err := r.mux("-L", r.name, "new-session", "-d", "-x", "80", "-y", "24",
		"-s", name, "-c", dir, "exec cat"); err != nil {
		r.t.Fatalf("starting session %q on the private server: %v %s", name, err, o)
	}
	r.cwd[name] = dir
}

// resolvedTempDir is a temp directory by its resolved path: the multiplexer
// reports a pane's resolved path, and on some systems the temp root is a
// symlink, so an unresolved prefix silently matches nothing.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func (r *ownRig) list(filter driver.ListFilter) fleet.Collection[fleet.Session] {
	r.t.Helper()
	got, err := r.d.List(context.Background(), testCaller, filter)
	if err != nil {
		r.t.Fatalf("List against a live multiplexer failed: %v", err)
	}
	return got
}

func sessionIDs(c fleet.Collection[fleet.Session]) []string {
	var ids []string
	for _, s := range c.Items() {
		ids = append(ids, s.ID)
	}
	slices.Sort(ids)
	return ids
}

// The point of the whole exercise: does the interface express what is
// actually out there?
func TestLiveListParsesRealSessions(t *testing.T) {
	r := newOwnRig(t)

	got := r.list(driver.ListFilter{})
	if len(got.Sources()) != 1 || got.Sources()[0].Status != fleet.SourceOK {
		t.Fatalf("expected one healthy source, got %+v", got.Sources())
	}
	if ids := sessionIDs(got); !slices.Equal(ids, []string{"live-a", "live-b"}) {
		t.Fatalf("listed %q, want the two sessions this test made", ids)
	}

	for _, s := range got.Items() {
		if string(s.Cwd) != r.cwd[s.ID] {
			t.Errorf("session %q: cwd %q, want %q", s.ID, s.Cwd, r.cwd[s.ID])
		}
		if s.State.Evidence == "" {
			t.Errorf("session %q has a status with no evidence (§2.3)", s.ID)
		}
		// §5.6, enforced rather than trusted: this driver reads screens,
		// so nothing it reports may claim to be observed.
		if s.State.Confidence != fleet.ConfidenceInferred {
			t.Errorf("session %q claims confidence %q; this substrate cannot observe",
				s.ID, s.State.Confidence)
		}
		// The status must be a member of the closed set (§2.3). Marshalling
		// is where that is enforced, so this catches a driver inventing one.
		if _, err := s.State.Status.MarshalJSON(); err != nil {
			t.Errorf("session %q has an invalid status: %v", s.ID, err)
		}
	}
}

// Filters must narrow without changing the envelope's shape.
func TestLiveListFilterNarrows(t *testing.T) {
	r := newOwnRig(t)

	narrowed := r.list(driver.ListFilter{CwdPrefix: r.cwd["live-a"]})
	if ids := sessionIDs(narrowed); !slices.Equal(ids, []string{"live-a"}) {
		t.Errorf("filtering by live-a's directory listed %q, want live-a alone", ids)
	}
	if len(narrowed.Sources()) != 1 {
		t.Errorf("a filtered response still carries exactly one source (§9), got %d",
			len(narrowed.Sources()))
	}
}

// State and List must not disagree about the same session — they share a
// classifier precisely so they cannot.
func TestLiveStateAgreesWithList(t *testing.T) {
	r := newOwnRig(t)

	all := r.list(driver.ListFilter{})
	if len(all.Items()) == 0 {
		t.Fatal("the sessions this test made are not listed")
	}
	for _, target := range all.Items() {
		st, err := r.d.State(context.Background(), testCaller, target.SessionRef)
		if err != nil {
			t.Fatalf("State(%q) failed: %v", target.ID, err)
		}
		if st.Confidence != fleet.ConfidenceInferred {
			t.Errorf("State claims confidence %q", st.Confidence)
		}
		if st.Status != target.State.Status {
			t.Errorf("%q read as %q by List and %q by State", target.ID, target.State.Status, st.Status)
		}
	}
}

// §5.4's protection must hold against a real multiplexer too: a ref this
// driver has never observed is refused, and nothing is destroyed.
func TestLiveCloseRefusesUnobservedTargetWithoutKilling(t *testing.T) {
	r := newOwnRig(t)

	_, err := r.d.Close(context.Background(), testCaller,
		fleet.SessionRef{Machine: "local", ID: "a-session-id-this-driver-has-never-seen"})
	if err == nil {
		t.Fatal("closing an unobserved id must refuse (§5.4)")
	}
	t.Logf("refused as required: %v", err)
	for name := range r.cwd {
		if o, err := r.mux("-L", r.name, "has-session", "-t", "="+name); err != nil {
			t.Errorf("session %q is gone after a refused close: %v %s", name, err, o)
		}
	}
}

// What the fakes of the close tests take from the multiplexer, asked of a real
// one: a session carries an id no later session has, a kill of a gone id or of a
// gone exact name ends nothing, and each says so in the words the driver reads.
func TestLiveCloseEndsOnlyTheSessionItChecked(t *testing.T) {
	r := newOwnRig(t)
	dir := resolvedTempDir(t)
	r.start("probe", dir)
	first := listedRow(t, r.d, "probe")
	if first.sessionID == "" {
		t.Fatal("a listed session carries no id")
	}
	r.start("probe-2", dir)
	if o, err := r.mux("-L", r.name, "kill-session", "-t", exactSession("probe")); err != nil {
		t.Fatalf("ending the session: %v %s", err, o)
	}
	for _, target := range []string{first.sessionID, exactSession("probe")} {
		if o, err := r.mux("-L", r.name, "kill-session", "-t", target); err == nil || !strings.Contains(o, "can't find session") {
			t.Errorf("a kill of %q, which is gone: %v %q", target, err, o)
		}
	}
	listedRow(t, r.d, "probe-2")
	r.start("probe", dir)
	second := listedRow(t, r.d, "probe")
	if second.sessionID == first.sessionID {
		t.Errorf("the new session has the ended one's id %q", second.sessionID)
	}
	req := testCaller
	req.Expect.StartedAt = &second.created
	if _, err := r.d.Close(context.Background(), req, fleet.SessionRef{Machine: "local", ID: "probe", Name: "probe"}); err != nil {
		t.Fatalf("close: %v", err)
	}
	listedRow(t, r.d, "probe-2")
}

// Live subscription against a real control-mode client.
//
// This asserts the architecture's central claim: that ONE control client,
// attached to some arbitrary session, learns about sessions appearing and
// disappearing anywhere on the machine. The subscription is filtered to a
// directory only this test uses, so no pre-existing session gets a content
// client — the only thing that can deliver this event is the global
// lifecycle channel.
//
// An earlier version of this test asserted on a state change instead, and
// was wrong twice over: the probe session runs a plain shell rather than the
// agent TUI, so its classified status is unknown before AND after any output
// (correctly — no composer, nothing to read), and the temp directory needed
// symlink resolution before it could match a filter at all. Both failures
// produced "no event", which is also what a genuinely broken subscription
// produces. Recorded because it is the same trap as the marker bug: absence
// of an event is a weak signal, and a test built on one is a test that
// passes for the wrong reason just as easily as it fails for it.
func TestLiveSubscribeSeesASessionAppearAndDisappear(t *testing.T) {
	r := newOwnRig(t)
	// A directory no other session is in, so none of them gets a content
	// client: only the global lifecycle channel can deliver these events.
	dir := resolvedTempDir(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	stream, err := r.d.Subscribe(ctx, testCaller, driver.SubscribeFilter{CwdPrefix: dir})
	if err != nil {
		t.Fatalf("Subscribe against a live multiplexer failed: %v", err)
	}
	defer stream.Close()

	const name = "live-probe"
	r.start(name, dir)

	ev := awaitKind(t, ctx, stream, fleet.EventSessionCreated, 15*time.Second)
	sess, ok := ev.Payload.(fleet.Session)
	if !ok || sess.ID != name {
		t.Fatalf("created event carried %+v, want session %q", ev.Payload, name)
	}
	t.Logf("global lifecycle client saw a new session: %q", sess.ID)

	// And going away again.
	if o, err := r.mux("-L", r.name, "kill-session", "-t", "="+name); err != nil {
		t.Fatalf("ending the probe session: %v %s", err, o)
	}

	ev = awaitKind(t, ctx, stream, fleet.EventSessionClosed, 15*time.Second)
	p, ok := ev.Payload.(fleet.SessionStatePayload)
	if !ok || p.Ref.ID != name {
		t.Fatalf("closed event carried %+v, want session %q", ev.Payload, name)
	}
	if p.State.Status != fleet.StatusDead {
		t.Errorf("closed session reported %q, want dead", p.State.Status)
	}
	t.Logf("and saw it go: %q -> %s", p.Ref.ID, p.State.Status)
}

// awaitKind reads events until one of the wanted kind arrives. Other kinds
// are legitimate traffic (a source.status from an unrelated hiccup, a state
// change on another matching session) and must not fail the test.
func awaitKind(t *testing.T, ctx context.Context, s driver.EventStream,
	want fleet.EventKind, within time.Duration) fleet.Event {
	t.Helper()
	deadline, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for {
		ev, err := s.Next(deadline)
		if err != nil {
			t.Fatalf("waiting for %q: %v", want, err)
		}
		if ev.Kind == want {
			return ev
		}
		t.Logf("(skipping %q while waiting for %q)", ev.Kind, want)
	}
}

// muster #861: no test asks for, or uses, a multiplexer server it did not make
// itself. A test's own server is one it names (-L or -S), or the default server
// of a socket directory of its own, which it reaches through a wrapper that
// clears the environment (newServerRig). This reads every test file in the
// module, so it runs without a multiplexer and covers tests that skip.
func TestNoTestReachesTheMachinesDefaultServer(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("the module root is not where this test looks: %v", err)
	}
	var files int
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			// Hidden directories hold other checkouts of this repository.
			if path != root && (strings.HasPrefix(e.Name(), ".") || e.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		found, err := defaultServerUses(filepath.ToSlash(rel), string(src))
		if err != nil {
			return err
		}
		for _, f := range found {
			t.Error(f)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Fatalf("read only %d test files: the walk is not seeing the module", files)
	}
}

// The check above is only worth something if it can fail: the two shapes these
// files had, and their neighbours, are each found, and the private ones are not.
func TestDefaultServerCheckCanFail(t *testing.T) {
	const pkg = "package x\nimport (\"os/exec\"; \"testing\")\n"
	cases := []struct {
		name, path, body string
		want             int
	}{
		{"a bare has-session", "a_test.go",
			`func f() { _ = exec.Command("tmux", "has-session").Run() }`, 1},
		{"a bare command by a looked-up path", "a_test.go",
			`func f() { bin, _ := exec.LookPath("tmux"); _ = exec.Command(bin, "list-sessions").Run() }`, 1},
		{"with a context", "a_test.go",
			`func f() { _ = exec.CommandContext(nil, "tmux", "new-session").Run() }`, 1},
		{"a driver given no binary", "internal/drivers/tmux/a_test.go",
			`func f(t *testing.T) { _, _ = exec.LookPath("tmux"); _ = New("local") }`, 1},
		{"a driver given no binary, from another package", "internal/drivers/remote/a_test.go",
			`func f() { _, _ = exec.LookPath("tmux"); _ = tmuxdrv.New("peerbox") }`, 1},
		{"a socket of its own", "a_test.go",
			`func f() { _ = exec.Command("tmux", "-S", "/tmp/s", "kill-server").Run() }`, 0},
		{"a name of its own, appended", "a_test.go",
			`func f(a []string) { _ = exec.Command("tmux", append([]string{"-L", "n"}, a...)...).Run() }`, 0},
		{"asking the version", "a_test.go",
			`func f() { _ = exec.Command("tmux", "-V").Run() }`, 0},
		{"a driver with a scripted runner", "internal/drivers/tmux/a_test.go",
			`func f() { _, _ = exec.LookPath("tmux"); _ = New("local", withExec(nil)) }`, 0},
		{"a driver given a wrapper", "internal/drivers/tmux/a_test.go",
			`func f(w string) { _, _ = exec.LookPath("tmux"); _ = New("local", WithBinary(w)) }`, 0},
		{"a driver in a socket directory of the test's own", "internal/drivers/tmux/a_test.go",
			`func f(t *testing.T) { _, _ = exec.LookPath("tmux"); t.Setenv("TMUX", ""); t.Setenv("TMUX_TMPDIR", "/tmp/d"); _ = New("local") }`, 0},
	}
	for _, c := range cases {
		found, err := defaultServerUses(c.path, pkg+c.body)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(found) != c.want {
			t.Errorf("%s: found %d (%q), want %d", c.name, len(found), found, c.want)
		}
	}
}

// defaultServerUses reads one test file and says where it would reach a
// multiplexer server it did not make. Two shapes do: running the multiplexer
// with neither -L nor -S, and, in a file that drives a real multiplexer,
// building the driver with neither a binary of the test's own nor a scripted
// runner, which then runs the bare one. It reads source and follows no values,
// so a path handed through a parameter is not seen.
func defaultServerUses(path, src string) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, 0)
	if err != nil {
		return nil, err
	}

	literal := func(e ast.Expr) string {
		if l, ok := e.(*ast.BasicLit); ok && l.Kind == token.STRING {
			s, _ := strconv.Unquote(l.Value)
			return s
		}
		return ""
	}
	// called is "name" or "qualifier.name" of a call's function.
	called := func(e ast.Expr) (*ast.CallExpr, string) {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return nil, ""
		}
		switch fn := c.Fun.(type) {
		case *ast.Ident:
			return c, fn.Name
		case *ast.SelectorExpr:
			if x, ok := fn.X.(*ast.Ident); ok {
				return c, x.Name + "." + fn.Sel.Name
			}
		}
		return c, ""
	}
	findsMux := func(e ast.Expr) bool {
		c, name := called(e)
		if c == nil || len(c.Args) != 1 {
			return false
		}
		return name == "exec.LookPath" && literal(c.Args[0]) == "tmux" ||
			name == "os.Getenv" && literal(c.Args[0]) == "FLEET_TMUX_BIN"
	}

	// The names this file holds the multiplexer's path under, and whether it
	// drives a real one at all.
	held := map[string]bool{}
	real := false
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if len(n.Rhs) == 1 && findsMux(n.Rhs[0]) {
				if id, ok := n.Lhs[0].(*ast.Ident); ok {
					held[id.Name] = true
				}
			}
		case *ast.CallExpr:
			if _, name := called(n); findsMux(n) || name == "newServerRig" {
				real = true
			}
		case *ast.BasicLit:
			if literal(n) == "FLEET_TMUX_INTEGRATION" {
				real = true
			}
		}
		return true
	})

	// mentions reports whether any string under the expressions is one of want.
	mentions := func(exprs []ast.Expr, want ...string) bool {
		found := false
		for _, e := range exprs {
			ast.Inspect(e, func(n ast.Node) bool {
				if x, ok := n.(ast.Expr); ok && slices.Contains(want, literal(x)) {
					found = true
				}
				return true
			})
		}
		return found
	}

	// An unqualified New is this driver's only inside this driver's package.
	inDriver := strings.HasPrefix(path, "internal/drivers/tmux/")
	var found []string
	at := func(n ast.Node, what string) {
		found = append(found, path+":"+strconv.Itoa(fset.Position(n.Pos()).Line)+": "+what)
	}
	for _, decl := range file.Decls {
		// A test that clears $TMUX and names a socket directory of its own has
		// made the default server it then asks for.
		var clearsTmux, ownsDir bool
		ast.Inspect(decl, func(n ast.Node) bool {
			if e, ok := n.(ast.Expr); ok {
				if c, name := called(e); c != nil && strings.HasSuffix(name, ".Setenv") && len(c.Args) == 2 {
					clearsTmux = clearsTmux || literal(c.Args[0]) == "TMUX" && literal(c.Args[1]) == ""
					ownsDir = ownsDir || literal(c.Args[0]) == "TMUX_TMPDIR"
				}
			}
			return true
		})
		ast.Inspect(decl, func(n ast.Node) bool {
			e, ok := n.(ast.Expr)
			if !ok {
				return true
			}
			c, name := called(e)
			if c == nil {
				return true
			}
			argv := 0
			switch name {
			case "exec.Command":
			case "exec.CommandContext":
				argv = 1
			case "New", "tmux.New", "tmuxdrv.New":
				if !real || name == "New" && !inDriver || clearsTmux && ownsDir || c.Ellipsis.IsValid() {
					return true
				}
				for _, a := range c.Args {
					// withExec replaces the runner, so no binary is run at all.
					if _, opt := called(a); opt == "WithBinary" || strings.HasSuffix(opt, ".WithBinary") || opt == "withExec" {
						return true
					}
				}
				at(c, "a driver with no binary of the test's own runs the machine's multiplexer (muster #861)")
				return true
			default:
				return true
			}
			if len(c.Args) <= argv {
				return true
			}
			prog := c.Args[argv]
			id, isIdent := prog.(*ast.Ident)
			if filepath.Base(literal(prog)) != "tmux" && !(isIdent && held[id.Name]) {
				return true
			}
			if !mentions(c.Args[argv+1:], "-L", "-S", "-V") {
				at(c, "runs the multiplexer on a server it does not name; use newServerRig, -L or -S (muster #861)")
			}
			return true
		})
	}
	return found, nil
}
