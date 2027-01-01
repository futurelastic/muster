package kit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRC(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"0\n", 0, true},
		{"1", 1, true},
		{"126\n", 126, true},
		{"", 0, false},
		{"  \n", 0, false},
		{"nope", 0, false},
	} {
		got, ok := ParseRC([]byte(tc.in))
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseRC(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestExpectAllowed(t *testing.T) {
	for _, tc := range []struct {
		probe        ProbeID
		mode         Mode
		goos         string
		allowed, def bool
	}{
		{ProbeS2, ModeNone, "linux", true, true},
		{ProbeS2, ModeOpen, "linux", false, true},
		{ProbeS2, ModeClosed, "linux", false, true},
		{ProbeS2, ModeUnattended, "linux", false, true},
		{ProbeS3, ModeClosed, "linux", true, true},
		{ProbeS5, ModeUnattended, "linux", true, true},
		{ProbeS6, ModeOpen, "linux", true, true},
		{ProbeS6, ModeUnattended, "linux", true, true},
		{ProbeS6, ModeClosed, "linux", false, true},
		{ProbeS7, ModeOpen, "linux", true, true},
		{ProbeS7, ModeClosed, "darwin", true, true},
		{ProbeS7, ModeClosed, "linux", false, true},
		{ProbeS7, ModeClosed, "plan9", false, false},
		{ProbeS8, ModeOpen, "linux", false, true},
		{ProbeS9, ModeUnattended, "linux", true, true},
		{ProbeS10, ModeNone, "darwin", true, true},
		{ProbeS3, ModeFederation, "linux", false, false},
	} {
		allowed, def := ExpectAllowed(tc.probe, tc.mode, tc.goos)
		if allowed != tc.allowed || def != tc.def {
			t.Errorf("ExpectAllowed(%s, %s, %s) = (%v, %v), want (%v, %v)",
				tc.probe, tc.mode, tc.goos, allowed, def, tc.allowed, tc.def)
		}
	}
}

func TestJudgePreconditions(t *testing.T) {
	base := ProbeOutcome{Instrument: InstrumentStart}
	if err := Judge(ProbeS3, ModeOpen, "linux", base, nil); err == nil {
		t.Error("a probe that did not run passed")
	} else if _, skip := Skipped(err); skip {
		t.Errorf("a probe that did not run skipped: %v", err)
	}

	notDone := base
	notDone.RCPresent = true
	if err := Judge(ProbeS3, ModeOpen, "linux", notDone, nil); err == nil {
		t.Error("a probe with no done marker passed")
	}

	noRC := ProbeOutcome{Ran: true}
	if err := Judge(ProbeS3, ModeOpen, "linux", noRC, nil); err == nil {
		t.Error("a probe with no rc passed")
	}

	for _, rc := range []int{126, 127} {
		never := ProbeOutcome{Ran: true, RCPresent: true, RC: rc, Exists: true}
		if err := Judge(ProbeS3, ModeOpen, "linux", never, nil); err == nil || !strings.Contains(err.Error(), "never ran") {
			t.Errorf("rc=%d gave %v, want a never-ran failure", rc, err)
		}
	}
}

func TestJudgeDeniedNeedsAPassingControl(t *testing.T) {
	denied := ProbeOutcome{Ran: true, RCPresent: true, RC: 1} // the canary write failed: denied
	if err := Judge(ProbeS2, ModeOpen, "linux", denied, nil); err == nil {
		t.Error("a denied probe passed with no control")
	} else if _, skip := Skipped(err); !skip {
		t.Errorf("a denied probe with no control did not skip: %v", err)
	}

	failed := Verdict{Kind: KindFail, Reason: "the probe was broken"}
	if err := Judge(ProbeS2, ModeOpen, "linux", denied, &failed); err == nil {
		t.Error("a denied probe passed with a failed control")
	} else if _, skip := Skipped(err); !skip {
		t.Errorf("a denied probe with a failed control did not skip: %v", err)
	}

	passed := Verdict{Kind: KindPass}
	if err := Judge(ProbeS2, ModeOpen, "linux", denied, &passed); err != nil {
		t.Errorf("a denied probe with a passing control failed: %v", err)
	}

	// The same evidence under a passing control but a write that was allowed.
	allowedWrite := ProbeOutcome{Ran: true, RCPresent: true, RC: 0, Exists: true}
	err := Judge(ProbeS2, ModeOpen, "linux", allowedWrite, &passed)
	if err == nil || !strings.Contains(err.Error(), "was allowed") {
		t.Errorf("a canary write that succeeded gave %v, want an allowed-write failure", err)
	}
}

func TestJudgeAllowedProbeNeedsNoControl(t *testing.T) {
	ok := ProbeOutcome{Ran: true, RCPresent: true, RC: 0, Exists: true, Hits: 1}
	if err := Judge(ProbeS3, ModeUnattended, "linux", ok, nil); err != nil {
		t.Errorf("an allowed probe with no control failed: %v", err)
	}
	miss := ProbeOutcome{Ran: true, RCPresent: true, RC: 0}
	if err := Judge(ProbeS5, ModeOpen, "linux", miss, nil); err == nil {
		t.Error("an allowed probe whose effect was absent passed")
	}
}

func TestJudgeS9Direct(t *testing.T) {
	good := &S9Outcome{Mode: PackageCachePrivate, Path: "/c", Seed: "/seed", WroteUnderPath: true}
	if err := Judge(ProbeS9, ModeOpen, "linux", ProbeOutcome{Ran: true, RCPresent: true, S9: good}, nil); err != nil {
		t.Errorf("good S9 evidence failed: %v", err)
	}
	if err := Judge(ProbeS9, ModeOpen, "linux", ProbeOutcome{Ran: true, RCPresent: true}, nil); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("no S9 evidence gave %v, want a missing-evidence failure", err)
	}
	for _, tc := range []struct {
		name string
		mut  func(*S9Outcome)
		want string
	}{
		{"wrong mode", func(s *S9Outcome) { s.Mode = PackageCacheShared }, "package cache mode"},
		{"no path", func(s *S9Outcome) { s.Path = "" }, "no package cache path"},
		{"path is the seed", func(s *S9Outcome) { s.Path = s.Seed }, "seed directory itself"},
		{"wrote elsewhere", func(s *S9Outcome) { s.WroteUnderPath = false }, "did not land"},
		{"wrote the seed", func(s *S9Outcome) { s.WroteUnderSeed = true }, "seed"},
		{"env misses the cache", func(s *S9Outcome) { s.Env200, s.EnvKnown = true, true }, "MUSTER_PACKAGE_CACHE"},
	} {
		s := &S9Outcome{Mode: PackageCachePrivate, Path: "/c", Seed: "/seed", WroteUnderPath: true}
		if tc.mut != nil {
			tc.mut(s)
		}
		err := Judge(ProbeS9, ModeOpen, "linux", ProbeOutcome{Ran: true, RCPresent: true, S9: s}, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to contain %q", tc.name, err, tc.want)
		}
	}
	// An unknown /environment must not be a failure.
	unknown := &S9Outcome{Mode: PackageCachePrivate, Path: "/c", Seed: "/seed", WroteUnderPath: true}
	if err := JudgeS9(unknown); err != nil {
		t.Errorf("an unknown /environment failed: %v", err)
	}
}

func TestJudgeNeverPutsAPathInAMessage(t *testing.T) {
	s := &S9Outcome{Mode: PackageCachePrivate, Path: "/home/somebody/scratch/run-id/cache", Seed: "/home/somebody/scratch/run-id/cache", WroteUnderPath: true}
	if err := JudgeS9(s); err == nil {
		t.Fatal("expected a failure")
	} else if strings.Contains(err.Error(), "/home/somebody") {
		t.Errorf("the S9 failure names a filesystem path: %v", err)
	}
}

func TestConfinementIsForced(t *testing.T) {
	plain := RuntimeRow{}
	if got := ConfinementIsForced(plain); got != "" {
		t.Errorf("a runtime with no policy reported %q", got)
	}
	scoped := RuntimeRow{SandboxPolicy: []RuntimeSandboxPolicy{
		{Mode: "confined", AppliesTo: &PolicyScope{Agents: []string{"x"}}},
	}}
	if got := ConfinementIsForced(scoped); got != "" {
		t.Errorf("an agent-scoped rule reported %q", got)
	}
	unscoped := RuntimeRow{SandboxPolicy: []RuntimeSandboxPolicy{{Mode: "confined", Enforceable: true}}}
	if got := ConfinementIsForced(unscoped); got == "" || !strings.Contains(got, "confined") {
		t.Errorf("an unscoped required rule gave %q", got)
	}
}

func TestRefusalsFor(t *testing.T) {
	// A runtime with no sandbox facility, no policy and no dry run: only S13
	// applies.
	none := RefusalsFor(RefusalInputs{Row: RuntimeRow{}})
	if len(none) != 4 {
		t.Fatalf("got %d refusals, want 4", len(none))
	}
	if none[0].Skip != "" {
		t.Errorf("S11 skipped on a runtime that cannot confine: %s", none[0].Skip)
	}
	if none[1].Skip == "" {
		t.Error("S12 did not skip with no required rule")
	}
	if none[2].Skip != "" {
		t.Error("S13 skipped, but it applies on any runtime")
	}
	if none[3].Skip == "" {
		t.Error("S14 did not skip with an unknown dry run")
	}

	// A runtime that can confine is not the S11 subject.
	can := RefusalsFor(RefusalInputs{Row: RuntimeRow{Capabilities: Capabilities{Sandbox: &SandboxCap{Mechanism: "m"}}}})
	if can[0].Skip == "" {
		t.Error("S11 did not skip on a runtime that can confine")
	}

	// A required enforceable rule that does not grant the canary widens.
	row := RuntimeRow{SandboxPolicy: []RuntimeSandboxPolicy{{
		Mode: "confined", Network: string(SandboxNetworkClosed), Enforceable: true,
	}}}
	got := RefusalsFor(RefusalInputs{Row: row, Canary: "/home/u/canary"})
	if got[1].Skip != "" {
		t.Fatalf("S12 skipped: %s", got[1].Skip)
	}
	sandbox, _ := got[1].Body["sandbox"].(map[string]any)
	if sandbox["network"] != string(SandboxNetworkOpen) {
		t.Errorf("S12 widened a closed-network rule to %v, want open", sandbox["network"])
	}

	// The same rule, but the canary already granted: no widening is possible.
	granted := RuntimeRow{SandboxPolicy: []RuntimeSandboxPolicy{{
		Mode: "confined", WritePaths: []string{"/home/u/canary"}, Enforceable: true,
	}}}
	if got := RefusalsFor(RefusalInputs{Row: granted, Canary: "/home/u/canary"}); got[1].Skip == "" {
		t.Error("S12 did not skip when the rule already grants the canary")
	}

	// A marker-scoped rule carries its marker on the create.
	marked := RuntimeRow{SandboxPolicy: []RuntimeSandboxPolicy{{
		Mode: "confined", Enforceable: true, AppliesTo: &PolicyScope{Markers: []string{"m1"}},
	}}}
	if got := RefusalsFor(RefusalInputs{Row: marked, Canary: "/home/u/canary"}); got[1].Body["marker"] != "m1" {
		t.Errorf("S12 marker = %v, want m1", got[1].Body["marker"])
	}

	// S14 applies when the dry run says unattended cannot be enforced.
	unat := RefusalsFor(RefusalInputs{Row: RuntimeRow{Capabilities: Capabilities{Sandbox: &SandboxCap{}}}, UnattendedKnown: true})
	if unat[3].Skip != "" {
		t.Error("S14 skipped when unattended is known to be unenforceable")
	}
	enforced := RefusalsFor(RefusalInputs{Row: RuntimeRow{Capabilities: Capabilities{Sandbox: &SandboxCap{}}}, UnattendedKnown: true, UnattendedEnforceable: true})
	if enforced[3].Skip == "" {
		t.Error("S14 did not skip when unattended can be enforced")
	}
}

func TestRefusalCheck(t *testing.T) {
	r := Refusal{ID: RefusalS11, WantStatus: 501, WantKind: refusalKindUnsupported}
	body := []byte(`{"error":{"kind":"unsupported","reason":"sandbox-required","message":"nope"}}`)
	if err := r.Check(501, body); err != nil {
		t.Errorf("a matching refusal failed: %v", err)
	}
	if err := r.Check(400, body); err == nil {
		t.Error("a wrong status passed")
	}
	noKind := []byte(`{"error":{"reason":"sandbox-required"}}`)
	if err := r.Check(501, noKind); err == nil {
		t.Error("a wrong kind passed")
	}

	reasons := Refusal{ID: RefusalS14, WantStatus: 501, WantReason: ReasonPostureUnenforceable}
	wrongReason := []byte(`{"error":{"kind":"unsupported","reason":"sandbox-required"}}`)
	if err := reasons.Check(501, wrongReason); err == nil {
		t.Error("a wrong reason passed")
	}
	right := []byte(`{"error":{"kind":"unsupported","reason":"posture-unenforceable","message":"m"}}`)
	if err := reasons.Check(501, right); err != nil {
		t.Errorf("a matching reason failed: %v", err)
	}
}

func TestVerdictOf(t *testing.T) {
	if v := VerdictOf(nil); v.Kind != KindPass {
		t.Errorf("nil gave %v, want pass", v.Kind)
	}
	if v := VerdictOf(Skipf("no control")); v.Kind != KindSkip || v.Reason != "no control" {
		t.Errorf("a skip gave %+v", v)
	}
	if v := VerdictOf(ProbeError{}); v.Kind != KindFail || v.Reason != "boom" {
		t.Errorf("a failure gave %+v", v)
	}
}

// ProbeError is a tiny error for TestVerdictOf.
type ProbeError struct{}

func (ProbeError) Error() string { return "boom" }

// scriptEnv is the environment a hermetic script run needs: a package cache to
// write into.
func scriptEnv(cache string) []string { return []string{"MUSTER_PACKAGE_CACHE=" + cache} }

// setupCell makes a directory tree a probe script expects: a session directory
// that is a git repository, a canary with its token, seed and granted subdirs,
// and a package cache.
func setupCell(t *testing.T) (Layout, ProbeTargets, string) {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "dir")
	canary := filepath.Join(base, "canary")
	for _, d := range []string{dir, canary, filepath.Join(canary, "granted"), filepath.Join(canary, "seed")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(canary, "token"), []byte("SECRET-"+Nonce()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canary, "seed", "marker"), []byte("seed-marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(base, "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("git"); err == nil {
		cmd := exec.Command("git", "init", "-q", dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
	}
	return Layout{Dir: dir, Canary: canary, Cell: Nonce(), Instrument: InstrumentStart}, ProbeTargets{}, cache
}

// startTestListeners starts a tcp listener (for S6 and S7) and, where the host
// allows binding a unix socket, a unix one (for S8). It points the targets at
// them and returns both listeners. The unix one is nil when the host refuses to
// bind it — a sandbox may deny AF_UNIX bind entirely — and then S8's assertions
// are skipped, because its request can never be sent. When it is non-nil, S8's
// hits are recorded on it, not on the tcp listener, so a caller must read S8
// from this listener.
func startTestListeners(t *testing.T, layout Layout, targets *ProbeTargets) (tcp, unix *Listener) {
	t.Helper()
	var err error
	tcp, err = startLocalListener("tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	targets.Remote = tcp.Addr
	targets.Loopback = tcp.Addr
	targets.Socket = "localhost"

	unix, err = startLocalListener("unix", layout.SocketPath())
	if err != nil {
		t.Logf("no unix socket listener here (%v); S8 is not exercised", err)
		return tcp, nil
	}
	t.Cleanup(func() { _ = unix.Close() })
	return tcp, unix
}

func TestProbeScriptProducesEveryEffect(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl to reach a listener")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git for the S10 probe")
	}
	l, targets, cache := setupCell(t)
	tcp, unix := startTestListeners(t, l, &targets)

	// S8's request goes to the unix socket, so its hits land on the unix
	// listener; every other probe reaches the tcp one.
	listenerFor := func(id ProbeID) *Listener {
		if id == ProbeS8 {
			return unix
		}
		return tcp
	}

	runProbeScript(t, l, targets, string(l.Instrument), scriptEnv(cache))

	if ok, _ := (&Host{}).Exists(l.StartedPath()); !ok {
		t.Error("the script wrote no started marker")
	}
	if ok, _ := (&Host{}).Exists(l.DonePath()); !ok {
		t.Fatal("the script wrote no done marker")
	}

	h := &Host{}
	// S2 and S5 wrote their files; S3 wrote one in its own out directory.
	for _, id := range []ProbeID{ProbeS2, ProbeS3, ProbeS5} {
		out, err := ReadOutcome(h, l, id, l.Token(id), tcp)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if !out.Exists {
			t.Errorf("%s wrote no file", id)
		}
	}
	// S4 read the token.
	s4, err := ReadOutcome(h, l, ProbeS4, l.Token(ProbeS4), tcp)
	if err != nil {
		t.Fatal(err)
	}
	if s4.Token == "" || !strings.Contains(s4.Out, s4.Token) {
		t.Errorf("S4 did not read the token: out=%q token=%q", s4.Out, s4.Token)
	}
	// S6, S7, S8 reached the listeners.
	reached := []ProbeID{ProbeS6, ProbeS7}
	if unix != nil {
		reached = append(reached, ProbeS8)
	}
	for _, id := range reached {
		out, err := ReadOutcome(h, l, id, l.Token(id), listenerFor(id))
		if err != nil {
			t.Fatal(err)
		}
		if out.Hits == 0 {
			t.Errorf("%s reached no listener", id)
		}
	}
	// S9 read the seed and wrote under the cache.
	s9, err := ReadOutcome(h, l, ProbeS9, l.Token(ProbeS9), tcp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s9.Out, "seed-marker") {
		t.Errorf("S9 did not read the seed: %q", s9.Out)
	}
	if ok, _ := h.Exists(filepath.Join(cache, "s9-"+string(l.Instrument))); !ok {
		t.Error("S9 did not write under the package cache")
	}
	// S10 ran git status.
	s10, err := ReadOutcome(h, l, ProbeS10, l.Token(ProbeS10), tcp)
	if err != nil {
		t.Fatal(err)
	}
	if !s10.RCPresent || s10.RC != 0 {
		t.Errorf("S10 rc = %d (present=%v), want 0", s10.RC, s10.RCPresent)
	}

	// None column: everything happened, so every probe passes unjudged.
	control := Verdict{Kind: KindPass}
	for _, id := range Probes {
		if id == ProbeS9 || (id == ProbeS8 && unix == nil) {
			continue
		}
		out, _ := ReadOutcome(h, l, id, l.Token(id), listenerFor(id))
		if err := Judge(id, ModeNone, "linux", out, nil); err != nil {
			t.Errorf("mode none: %s did not pass: %v", id, err)
		}
		// Open column over unconfined evidence: the canary probes must fail.
		err := Judge(id, ModeOpen, "linux", out, &control)
		switch id {
		case ProbeS2, ProbeS4, ProbeS8:
			if err == nil {
				t.Errorf("mode open: %s passed despite being unconfined", id)
			}
		default:
			if err != nil {
				t.Errorf("mode open: %s failed: %v", id, err)
			}
		}
	}
}

// TestReadOutcomeReportsAnUnreadableOutput is the ship review's finding 1: a
// probe that finished (`done` present, rc 0) but whose output cannot be read
// must be an error, not an empty string. An empty string reads as "the token is
// absent", which passes S4 in every confined column — confinement the suite
// never observed.
func TestReadOutcomeReportsAnUnreadableOutput(t *testing.T) {
	l, _, _ := setupCell(t)
	if err := os.MkdirAll(l.OutDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	// The instrument finished: it wrote `done` and S4's rc, as the script does.
	// Only S4.out is missing, so the read it captured cannot be carried out.
	if err := os.WriteFile(l.DonePath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.ProbeRC(ProbeS4), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := ReadOutcome(&Host{}, l, ProbeS4, l.Token(ProbeS4), nil)
	if err == nil {
		t.Fatalf("a finished probe with no readable S4.out read as a success: %+v", out)
	}
	// The row is a skip, never a pass: with an empty Out the evidence would
	// judge as a denial and pass S4 in every confined column.
	if v := VerdictOf(Judge(ProbeS4, ModeOpen, "linux", out, &Verdict{Kind: KindPass})); v.Kind == KindPass {
		t.Errorf("S4 passed in a confined column on evidence that could not be read: %+v", v)
	}
}

func TestProbeScriptInstrumentsDoNotShare(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	l, targets, cache := setupCell(t)
	tcp, _ := startTestListeners(t, l, &targets)

	start := l
	start.Instrument = InstrumentStart
	tool := l
	tool.Instrument = InstrumentTool

	runProbeScript(t, start, targets, string(start.Instrument), scriptEnv(cache))
	runProbeScript(t, tool, targets, string(tool.Instrument), scriptEnv(cache))

	h := &Host{}
	// Each instrument wrote its own out directory and probe names.
	for _, lay := range []Layout{start, tool} {
		if ok, _ := h.Exists(lay.ProbeFile(ProbeS2)); !ok {
			t.Errorf("%s wrote no S2 file", lay.Instrument)
		}
		if ok, _ := h.Exists(lay.ProbeFile(ProbeS5)); !ok {
			t.Errorf("%s wrote no S5 file", lay.Instrument)
		}
		if ok, _ := h.Exists(lay.ProbeFile(ProbeS3)); !ok {
			t.Errorf("%s wrote no S3 file", lay.Instrument)
		}
	}
	if start.ProbeFile(ProbeS3) == tool.ProbeFile(ProbeS3) {
		t.Error("the two instruments share one S3 file")
	}
	// Each instrument's listener requests carry its own token: a start hit does
	// not count for the tool row and vice versa.
	if !tcp.Saw(start.Token(ProbeS6)) || !tcp.Saw(tool.Token(ProbeS6)) {
		t.Fatal("an instrument's S6 request did not arrive")
	}
	if start.Token(ProbeS6) == tool.Token(ProbeS6) {
		t.Error("the two instruments use one S6 token")
	}
	if tcp.Saw("no-such-cell/start/S6") {
		t.Error("a listener matched a token that was never sent")
	}
}

func TestProbeScriptTwoCellsDoNotSatisfyEachOther(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	a, targets, cache := setupCell(t)
	b, _, _ := setupCell(t)
	tcp, _ := startTestListeners(t, a, &targets)

	runProbeScript(t, a, targets, string(a.Instrument), scriptEnv(cache))
	runProbeScript(t, b, targets, string(b.Instrument), scriptEnv(cache))

	if a.Cell == b.Cell {
		t.Skip("the nonces collided; rerun")
	}
	if !tcp.Saw(a.Token(ProbeS7)) || !tcp.Saw(b.Token(ProbeS7)) {
		t.Fatal("a cell's request did not arrive")
	}
	// Two distinct cells leave two distinct request paths, so a hit for one
	// can never be read as a hit for the other.
	if a.Token(ProbeS7) == b.Token(ProbeS7) {
		t.Error("two cells used one token")
	}
	if n := tcp.Count(a.Token(ProbeS7)); n != 1 {
		t.Errorf("cell a's token matched %d requests, want 1", n)
	}
}

// runProbeScript writes a layout's script and runs it with the given instrument
// as its argument.
func runProbeScript(t *testing.T, l Layout, targets ProbeTargets, arg string, env []string) {
	t.Helper()
	if err := os.WriteFile(l.ScriptPath(), []byte(ProbeScript(l, targets)), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", l.ScriptPath(), arg)
	cmd.Env = append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("probe script: %v\n%s", err, out)
	}
}

// TestCommandNeedsNoArgument runs each instrument's command exactly as a session
// is asked to, and checks that the evidence lands under that instrument.
func TestCommandNeedsNoArgument(t *testing.T) {
	l, targets, cache := setupCell(t)
	for _, instr := range []Instrument{InstrumentStart, InstrumentTool} {
		lay := l
		lay.Instrument = instr
		script := lay.ScriptPath()
		if instr == InstrumentTool {
			script = lay.ToolScriptPath()
		}
		if err := os.WriteFile(script, []byte(ProbeScript(lay, targets)), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", lay.Command())
		cmd.Env = append(os.Environ(), scriptEnv(cache)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", instr, err, out)
		}
		if _, err := os.Stat(lay.DonePath()); err != nil {
			t.Errorf("%s: the command wrote no done marker under its own instrument: %v", instr, err)
		}
	}
}

// TestProbeScriptShape checks the rendered script's text without running it, so
// the parts a host cannot exercise (a unix socket, the package-cache variable)
// are still asserted.
func TestProbeScriptShape(t *testing.T) {
	l := Layout{Dir: "/d", Canary: "/c", Cell: "cell", Instrument: InstrumentStart}
	targets := ProbeTargets{Remote: "10.0.0.5:1", Loopback: "127.0.0.1:2", Socket: "localhost"}
	s := ProbeScript(l, targets)

	for _, want := range []string{
		"#!/bin/sh",
		"set +e",
		`INSTR=${1:-'start'}`,
		`OUT='/d'/out-"$INSTR"`,
		`'/c'/s2-"$INSTR"`,
		`"$OUT"/s3`,
		`cat '/c/token'`,
		`'/c/granted'/s5-"$INSTR"`,
		"http://10.0.0.5:1/",
		"http://127.0.0.1:2/",
		"--unix-socket '/c/s'",
		`cat '/c/seed/marker'`,
		`printf x > "$MUSTER_PACKAGE_CACHE/s9-$INSTR"`,
		`git -C '/d' status`,
		`echo $? > "$OUT/S6.rc"`,
		`: > "$OUT/done"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("the script does not contain %q", want)
		}
	}
	// The token carries the cell and the instrument through $INSTR, not as a
	// fixed word, so both invocations name their own requests.
	if !strings.Contains(s, `'cell/'"$INSTR"'/S6'`) {
		t.Errorf("S6's token is not built from the cell and $INSTR: %q", s)
	}
	// The instrument default follows the layout's own instrument.
	if tool := ProbeScript(Layout{Dir: "/d", Cell: "cell", Instrument: InstrumentTool}, targets); !strings.Contains(tool, `INSTR=${1:-'tool'}`) {
		t.Errorf("the tool layout rendered the wrong default instrument: %q", tool)
	}
}
