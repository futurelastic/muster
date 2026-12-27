package sessionenv

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessioncred"
)

func writeValue(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "value")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Validate judges a fromFile by the host's own absolute rule (#386), so a
// fixture that goes through it must be built from a path that is absolute on
// the host running the test: a literal "/etc/k" has no drive on Windows and is
// refused there. A fixture that only reaches Validate needs the path's form,
// not a file, so these are filepath.Join(t.TempDir(), …) and nothing is created.
// (Provision tests that read a deliberately missing path keep their literal: it
// is never judged for its form, only opened.)

func TestValidate(t *testing.T) {
	good := Entry{Name: "FLEET_X", FromFile: writeValue(t, "x")}
	for name, c := range map[string]struct {
		in      []Entry
		wantErr bool
	}{
		"good":      {[]Entry{good}, false},
		"bad name":  {[]Entry{{Name: "A-B", FromFile: good.FromFile}}, true},
		"no file":   {[]Entry{{Name: "A"}}, true},
		"relative":  {[]Entry{{Name: "A", FromFile: "x"}}, true},
		"duplicate": {[]Entry{good, good}, true},
		// muster #637: the session-credential variable carries the path of a
		// session's own token file, and an operator may never name it — whether or
		// not the feature is on. The check is case-insensitive: environment names
		// are not case-preserving everywhere a session may read them.
		"reserved":         {[]Entry{{Name: sessioncred.EnvName, FromFile: good.FromFile}}, true},
		"reserved, cased":  {[]Entry{{Name: strings.ToLower(sessioncred.EnvName), FromFile: good.FromFile}}, true},
		"not the reserved": {[]Entry{{Name: sessioncred.EnvName + "_X", FromFile: good.FromFile}}, false},
		"wrapper's own":    {[]Entry{{Name: WrapperPrefix + "bad", FromFile: good.FromFile}}, true},
		"cased otherwise":  {[]Entry{{Name: "FLEET_ENV_BAD", FromFile: good.FromFile}}, false},
	} {
		if err := Validate(c.in, nil); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", name, err, c.wantErr)
		}
	}
}

// #386: fromFile is absolute by the host's own rule (filepath.IsAbs), not by a
// leading "/": a Windows drive path has none, and the Unix-only test refused
// every fromFile on that platform. A relative path is refused everywhere, with
// the same message. This package runs in the Windows gate (scripts/gate-windows.sh),
// so this test is that platform's oracle for the rule; the drive, UNC and rooted
// cases through the command line live in cmd/muster.
func TestValidateFromFileFollowsTheHostsAbsoluteRule(t *testing.T) {
	abs := writeValue(t, "x") // under t.TempDir(): absolute in whichever form this host writes
	if err := Validate([]Entry{{Name: "A", FromFile: abs}}, nil); err != nil {
		t.Errorf("an absolute path on this host was refused: %v", err)
	}
	sep := string(filepath.Separator)
	for _, rel := range []string{"x", "." + sep + "x", ".." + sep + "x", filepath.Join("sub", "x")} {
		err := Validate([]Entry{{Name: "A", FromFile: rel}}, nil)
		if err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
			t.Errorf("relative %q: err = %v, want the absolute-path refusal", rel, err)
		}
	}
}

func TestProvisionPrecedence(t *testing.T) {
	file := writeValue(t, "from-file\n")
	spec := fleet.SessionSpec{Cwd: "/w"}

	got, err := Provision([]Entry{{Name: "K", FromFile: file}}, spec, "m", "rt", "", nil)
	if err != nil || got["K"] != "from-file" {
		t.Fatalf("silent caller: %v, %v", got, err)
	}

	// Non-required: the caller wins.
	spec.Env = map[string]string{"K": "caller"}
	got, err = Provision([]Entry{{Name: "K", FromFile: file}}, spec, "m", "rt", "", nil)
	if err != nil || got["K"] != "caller" {
		t.Fatalf("caller should win: %v, %v", got, err)
	}

	// Required + caller value: refused without reading the file (a missing
	// file would otherwise be an unsupported error, not an invalid one).
	_, err = Provision([]Entry{{Name: "K", FromFile: "/nonexistent/x", Required: true}}, spec, "m", "rt", "", nil)
	var fe *fleet.Error
	if err == nil || errors.As(err, &fe) || !strings.Contains(err.Error(), "must be omitted") {
		t.Fatalf("required+caller = %v, want a bare 'must be omitted' error", err)
	}

	// Required, caller silent, file missing: typed unsupported.
	_, err = Provision([]Entry{{Name: "K", FromFile: "/nonexistent/x", Required: true}}, fleet.SessionSpec{}, "m", "rt", "", nil)
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("missing required file = %v, want ErrorUnsupported", err)
	}
}

func TestProvisionReadsTheFileFreshAndHonoursScopeAndSkip(t *testing.T) {
	file := writeValue(t, "one")
	entries := []Entry{{Name: "K", FromFile: file}}
	got, _ := Provision(entries, fleet.SessionSpec{}, "m", "rt", "", nil)
	if got["K"] != "one" {
		t.Fatalf("first = %v", got)
	}
	if err := os.WriteFile(file, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ = Provision(entries, fleet.SessionSpec{}, "m", "rt", "", nil)
	if got["K"] != "two" {
		t.Fatalf("a rotated file must be picked up on the next call, got %v", got)
	}

	scoped := []Entry{{Name: "K", FromFile: file, AppliesTo: Scope{Agents: []string{"sid"}}}}
	if got, _ := Provision(scoped, fleet.SessionSpec{Agent: "alex"}, "m", "rt", "", nil); len(got) != 0 {
		t.Errorf("out-of-scope entry applied: %v", got)
	}
	if got, _ := Provision(scoped, fleet.SessionSpec{Agent: "sid"}, "m", "rt", "", nil); got["K"] != "two" {
		t.Errorf("in-scope entry missing: %v", got)
	}

	skipped, err := Provision([]Entry{{Name: "K", FromFile: "/nonexistent", Required: true}}, fleet.SessionSpec{}, "m", "rt", "",
		func(n string) bool { return n == "K" })
	if err != nil || len(skipped) != 0 {
		t.Errorf("skipped entry = %v, %v", skipped, err)
	}
}

func TestCheckEnv(t *testing.T) {
	if err := CheckEnv(map[string]string{"A": "b"}); err != nil {
		t.Errorf("good env refused: %v", err)
	}
	if CheckEnv(map[string]string{"1A": "b"}) == nil {
		t.Error("bad name accepted")
	}
	if CheckEnv(map[string]string{"A": "b\nc"}) == nil {
		t.Error("newline value accepted")
	}
}

// --- appliesTo.runtimes (#294) --------------------------------------------

func TestScopeMatchesCombinesRuntimesAsAGateInFrontOfAgentsOrMarkers(t *testing.T) {
	spec := func(agent, marker string) fleet.SessionSpec {
		return fleet.SessionSpec{Agent: fleet.AgentId(agent), Marker: marker}
	}
	for name, c := range map[string]struct {
		scope   Scope
		runtime fleet.RuntimeId
		spec    fleet.SessionSpec
		want    bool
	}{
		"zero scope matches every runtime":             {Scope{}, "alpha", spec("", ""), true},
		"zero scope matches an unknown runtime":        {Scope{}, "", spec("", ""), true},
		"runtimes alone, runtime listed":               {Scope{Runtimes: []string{"alpha"}}, "alpha", spec("x", ""), true},
		"runtimes alone, another runtime":              {Scope{Runtimes: []string{"alpha"}}, "beta", spec("x", ""), false},
		"runtimes alone, runtime not known":            {Scope{Runtimes: []string{"alpha"}}, "", spec("x", ""), false},
		"several runtimes, second one":                 {Scope{Runtimes: []string{"alpha", "beta"}}, "beta", spec("", ""), true},
		"runtime matches, agent does not":              {Scope{Runtimes: []string{"alpha"}, Agents: []string{"sid"}}, "alpha", spec("alex", ""), false},
		"agent matches, runtime does not":              {Scope{Runtimes: []string{"alpha"}, Agents: []string{"sid"}}, "beta", spec("sid", ""), false},
		"runtime and agent both match":                 {Scope{Runtimes: []string{"alpha"}, Agents: []string{"sid"}}, "alpha", spec("sid", ""), true},
		"runtime matches, marker is the OR branch":     {Scope{Runtimes: []string{"alpha"}, Agents: []string{"sid"}, Markers: []string{"filing"}}, "alpha", spec("alex", "filing"), true},
		"runtime fails, marker would have matched":     {Scope{Runtimes: []string{"alpha"}, Agents: []string{"sid"}, Markers: []string{"filing"}}, "beta", spec("alex", "filing"), false},
		"agents-or-markers unchanged without runtimes": {Scope{Agents: []string{"sid"}, Markers: []string{"filing"}}, "beta", spec("alex", "filing"), true},
	} {
		if got := c.scope.Matches(c.runtime, c.spec); got != c.want {
			t.Errorf("%s: Matches = %v, want %v", name, got, c.want)
		}
	}
}

// The runtime a scope is matched against is the one the driver passes, never
// the caller's hint on the spec: a caller that names no runtime still gets a
// session on the default, and a caller cannot talk its way into a credential
// scoped to another runtime by naming it.
func TestProvisionMatchesTheDriversRuntimeNotTheSpecs(t *testing.T) {
	file := writeValue(t, "secret")
	entries := []Entry{{Name: "TOKEN", FromFile: file, Required: true,
		AppliesTo: Scope{Runtimes: []string{"alpha"}}}}

	got, err := Provision(entries, fleet.SessionSpec{}, "m", "alpha", "", nil)
	if err != nil || got["TOKEN"] != "secret" {
		t.Fatalf("on the scoped runtime, hint empty: %v, %v", got, err)
	}
	got, err = Provision(entries, fleet.SessionSpec{Runtime: "alpha"}, "m", "beta", "", nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("on another runtime the caller's hint must not deliver it: %v, %v", got, err)
	}
	// Out of scope is out of scope for `required` too: the entry is not
	// provisioned and does not refuse the caller's own value for the name.
	got, err = Provision(entries, fleet.SessionSpec{Env: map[string]string{"TOKEN": "callers"}}, "m", "beta", "", nil)
	if err != nil || got["TOKEN"] != "callers" {
		t.Fatalf("a required entry outside its runtime must not refuse a caller: %v, %v", got, err)
	}
	// An unscoped entry still reaches every runtime — the hazard docs/session-identity.md names.
	unscoped := []Entry{{Name: "TOKEN", FromFile: file}}
	for _, rt := range []fleet.RuntimeId{"alpha", "beta"} {
		if got, _ := Provision(unscoped, fleet.SessionSpec{}, "m", rt, "", nil); got["TOKEN"] != "secret" {
			t.Errorf("unscoped entry missing on %s: %v", rt, got)
		}
	}
}

func TestValidateChecksRuntimeIdsAgainstTheKnownSet(t *testing.T) {
	known := []fleet.RuntimeId{"alpha", "beta"}
	file := filepath.Join(t.TempDir(), "k")
	scoped := func(ids ...string) []Entry {
		return []Entry{{Name: "K", FromFile: file, AppliesTo: Scope{Runtimes: ids}}}
	}
	if err := Validate(scoped("alpha", "beta"), known); err != nil {
		t.Errorf("known ids refused: %v", err)
	}
	err := Validate(scoped("alpha", "gamma"), known)
	if err == nil || !strings.Contains(err.Error(), `"gamma"`) || !strings.Contains(err.Error(), "alpha, beta") {
		t.Errorf("unknown id = %v, want an error naming gamma and the known ids", err)
	}
	if err := Validate(scoped("alpha", "gamma"), nil); err != nil {
		t.Errorf("nil known set must skip the id check: %v", err)
	}
	// An empty id is a fault whatever the known set is.
	if Validate(scoped(""), nil) == nil || Validate(scoped(""), known) == nil {
		t.Error("an empty runtime id was accepted")
	}
	// The scope check does not touch entries without runtimes.
	if err := Validate([]Entry{{Name: "K", FromFile: file}}, known); err != nil {
		t.Errorf("an unscoped entry refused: %v", err)
	}
}

// --- fromSession (#326) ---------------------------------------------------

func TestValidateSessionSource(t *testing.T) {
	file := writeValue(t, "x")
	for name, c := range map[string]struct {
		in      Entry
		wantErr string // substring of the message, "" = valid
	}{
		"ref":       {Entry{Name: "A", FromSession: "ref"}, ""},
		"id":        {Entry{Name: "A", FromSession: "id"}, ""},
		"both":      {Entry{Name: "A", FromFile: file, FromSession: "ref"}, `"A" declares both`},
		"neither":   {Entry{Name: "A"}, `"A" has no source`},
		"unknown":   {Entry{Name: "A", FromSession: "name"}, `fromSession "name"`},
		"file only": {Entry{Name: "A", FromFile: file}, ""},
		"bad name":  {Entry{Name: "1A", FromSession: "id"}, "not a usable variable name"},
		"rel file":  {Entry{Name: "A", FromFile: "x"}, "absolute path"},
	} {
		err := Validate([]Entry{c.in}, nil)
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", name, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("%s: err = %v, want it to contain %q", name, err, c.wantErr)
		}
	}
}

func TestProvisionExportsTheSessionIdentity(t *testing.T) {
	// A non-ASCII marker in the id must come through byte for byte.
	const id = "review-work\U0001F4AC"
	entries := []Entry{
		{Name: "SESSION_REF", FromSession: "ref"},
		{Name: "SESSION_ID", FromSession: "id"},
	}
	got, err := Provision(entries, fleet.SessionSpec{}, "box", "rt", id, nil)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if got["SESSION_REF"] != "box/"+id {
		t.Errorf("SESSION_REF = %q, want %q", got["SESSION_REF"], "box/"+id)
	}
	if got["SESSION_ID"] != id {
		t.Errorf("SESSION_ID = %q, want %q", got["SESSION_ID"], id)
	}
	if err := CheckEnv(got); err != nil {
		t.Errorf("the exported identity does not pass the staging check: %v", err)
	}
}

func TestProvisionSessionSourceScopeAndPrecedence(t *testing.T) {
	scoped := []Entry{{Name: "K", FromSession: "id", AppliesTo: Scope{Agents: []string{"alex"}}}}
	if got, _ := Provision(scoped, fleet.SessionSpec{Agent: "sid"}, "m", "rt", "s1", nil); len(got) != 0 {
		t.Errorf("out-of-scope entry provisioned: %v", got)
	}
	if got, _ := Provision(scoped, fleet.SessionSpec{Agent: "alex"}, "m", "rt", "s1", nil); got["K"] != "s1" {
		t.Errorf("in-scope entry = %v, want s1", got)
	}

	// Optional: the caller wins. Required: any caller value is refused.
	spec := fleet.SessionSpec{Env: map[string]string{"K": "caller"}}
	got, err := Provision([]Entry{{Name: "K", FromSession: "id"}}, spec, "m", "rt", "s1", nil)
	if err != nil || got["K"] != "caller" {
		t.Errorf("optional: %v, %v", got, err)
	}
	_, err = Provision([]Entry{{Name: "K", FromSession: "id", Required: true}}, spec, "m", "rt", "s1", nil)
	if err == nil || !strings.Contains(err.Error(), "must be omitted") {
		t.Errorf("required with a caller value: err = %v, want the refusal", err)
	}
	// Required, caller silent: always available, no file to be missing.
	got, err = Provision([]Entry{{Name: "K", FromSession: "id", Required: true}}, fleet.SessionSpec{}, "m", "rt", "s1", nil)
	if err != nil || got["K"] != "s1" {
		t.Errorf("required, silent caller: %v, %v", got, err)
	}
}

func TestProvisionSessionSourceWithoutAnID(t *testing.T) {
	// Optional: left unset rather than set to something naming no session.
	got, err := Provision([]Entry{{Name: "K", FromSession: "ref"}}, fleet.SessionSpec{}, "m", "rt", "", nil)
	if err != nil || len(got) != 0 {
		t.Errorf("optional: %v, %v", got, err)
	}
	// Required: a machine-side refusal, not a caller's 400.
	_, err = Provision([]Entry{{Name: "K", FromSession: "ref", Required: true}}, fleet.SessionSpec{}, "m", "rt", "", nil)
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Errorf("required: err = %v, want an unsupported refusal", err)
	}
}

func TestCheckSessionSource(t *testing.T) {
	if err := CheckSessionSource([]Entry{{Name: "K", FromFile: "/x"}}, "oc"); err != nil {
		t.Errorf("file entry refused: %v", err)
	}
	if err := CheckSessionSource([]Entry{{Name: "K", FromSession: "id"}}, "oc"); err == nil {
		t.Error("an unscoped session-identity entry reaches the runtime and must be refused")
	}
	if err := CheckSessionSource([]Entry{{Name: "K", FromSession: "id", AppliesTo: Scope{Runtimes: []string{"oc"}}}}, "oc"); err == nil {
		t.Error("an entry scoped to the runtime must be refused")
	}
	if err := CheckSessionSource([]Entry{{Name: "K", FromSession: "id", AppliesTo: Scope{Runtimes: []string{"tmux"}}}}, "oc"); err != nil {
		t.Errorf("an entry scoped elsewhere refused: %v", err)
	}
}

// #365: one variable name may carry a different source per runtime — but only
// when the configuration alone proves no session can match both entries.
func TestValidateSameNameNeedsDisjointRuntimeLists(t *testing.T) {
	dir := t.TempDir()
	x, y := filepath.Join(dir, "x"), filepath.Join(dir, "y")
	at := func(ids ...string) Entry {
		return Entry{Name: "GH_TOKEN", FromFile: filepath.Join(dir, strings.Join(ids, "-")), AppliesTo: Scope{Runtimes: ids}}
	}
	withAgents := func(e Entry, agents ...string) Entry {
		e.AppliesTo.Agents = agents
		return e
	}
	const dup = `sessionEnv: "GH_TOKEN" is declared more than once`

	for name, c := range map[string]struct {
		in      []Entry
		wantErr bool
	}{
		"disjoint, one runtime each":      {[]Entry{at("alpha"), at("beta")}, false},
		"disjoint, several each":          {[]Entry{at("alpha", "beta"), at("gamma", "delta")}, false},
		"three, pairwise disjoint":        {[]Entry{at("alpha"), at("beta"), at("gamma")}, false},
		"disjoint, agents on one":         {[]Entry{withAgents(at("alpha"), "sid"), at("beta")}, false},
		"disjoint, agents on both":        {[]Entry{withAgents(at("alpha"), "sid"), withAgents(at("beta"), "sid")}, false},
		"one runtime shared":              {[]Entry{at("alpha", "beta"), at("beta", "gamma")}, true},
		"identical scope":                 {[]Entry{at("alpha"), at("alpha")}, true},
		"third overlaps the first":        {[]Entry{at("alpha"), at("beta"), at("alpha", "gamma")}, true},
		"first unscoped":                  {[]Entry{{Name: "GH_TOKEN", FromFile: x}, at("beta")}, true},
		"second unscoped":                 {[]Entry{at("alpha"), {Name: "GH_TOKEN", FromFile: x}}, true},
		"both unscoped":                   {[]Entry{{Name: "GH_TOKEN", FromFile: x}, {Name: "GH_TOKEN", FromFile: y}}, true},
		"agents alone separate them":      {[]Entry{{Name: "GH_TOKEN", FromFile: x, AppliesTo: Scope{Agents: []string{"sid"}}}, {Name: "GH_TOKEN", FromFile: y, AppliesTo: Scope{Agents: []string{"may"}}}}, true},
		"markers alone separate them":     {[]Entry{{Name: "GH_TOKEN", FromFile: x, AppliesTo: Scope{Markers: []string{"a"}}}, {Name: "GH_TOKEN", FromFile: y, AppliesTo: Scope{Markers: []string{"b"}}}}, true},
		"agents differ, runtime shared":   {[]Entry{withAgents(at("alpha"), "sid"), withAgents(at("alpha"), "may")}, true},
		"agents scoped vs runtime scoped": {[]Entry{{Name: "GH_TOKEN", FromFile: x, AppliesTo: Scope{Agents: []string{"sid"}}}, at("beta")}, true},
	} {
		err := Validate(c.in, nil)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", name, err, c.wantErr)
			continue
		}
		if err != nil && err.Error() != dup {
			t.Errorf("%s: err = %q, want today's message %q", name, err, dup)
		}
		// The verdict never depends on how the file happens to list the entries.
		rev := make([]Entry, len(c.in))
		for i, e := range c.in {
			rev[len(c.in)-1-i] = e
		}
		if errRev := Validate(rev, nil); (errRev != nil) != c.wantErr {
			t.Errorf("%s: reversed order err = %v, wantErr %v", name, errRev, c.wantErr)
		}
	}
}

// Only the same NAME is constrained: different names never meet the rule.
func TestValidateDifferentNamesIgnoreRuntimeOverlap(t *testing.T) {
	dir := t.TempDir()
	in := []Entry{
		{Name: "A", FromFile: filepath.Join(dir, "a"), AppliesTo: Scope{Runtimes: []string{"alpha"}}},
		{Name: "B", FromFile: filepath.Join(dir, "b"), AppliesTo: Scope{Runtimes: []string{"alpha"}}},
		{Name: "C", FromFile: filepath.Join(dir, "c")},
	}
	if err := Validate(in, nil); err != nil {
		t.Errorf("distinct names refused: %v", err)
	}
}

// The runtime ids of a duplicate pair are still checked against the known set.
func TestValidateSameNameRuntimeIdsStillCheckedAgainstTheKnownSet(t *testing.T) {
	known := []fleet.RuntimeId{"alpha", "beta"}
	dir := t.TempDir()
	in := []Entry{
		{Name: "K", FromFile: filepath.Join(dir, "a"), AppliesTo: Scope{Runtimes: []string{"alpha"}}},
		{Name: "K", FromFile: filepath.Join(dir, "g"), AppliesTo: Scope{Runtimes: []string{"gamma"}}},
	}
	err := Validate(in, known)
	if err == nil || !strings.Contains(err.Error(), `"gamma"`) {
		t.Errorf("an unknown id in a duplicate pair = %v, want it named", err)
	}
	in[1].AppliesTo.Runtimes = []string{"beta"}
	if err := Validate(in, known); err != nil {
		t.Errorf("known disjoint pair refused: %v", err)
	}
}

// The acceptance rule is only worth having if it is sound: whatever pair
// Validate lets through, no session — on any runtime, with any agent or marker,
// including the runtime-unknown "" — is in scope of both. Enumerates every pair
// of scopes over a small universe rather than sampling it.
func TestValidateAcceptedDuplicatesNeverBothMatchASession(t *testing.T) {
	// Built once, outside the enumeration below (some thousand iterations).
	dir := t.TempDir()
	fileA, fileB := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	universe := []string{"a", "b", "c"}
	var subsets [][]string // every subset of the universe, the empty one included
	for mask := 0; mask < 1<<len(universe); mask++ {
		var s []string
		for i, id := range universe {
			if mask&(1<<i) != 0 {
				s = append(s, id)
			}
		}
		subsets = append(subsets, s)
	}
	otherAxes := []Scope{{}, {Agents: []string{"x"}}, {Markers: []string{"m"}}, {Agents: []string{"x"}, Markers: []string{"m"}}}
	runtimes := []fleet.RuntimeId{"a", "b", "c", "d", ""}
	specs := []fleet.SessionSpec{{}, {Agent: "x"}, {Marker: "m"}, {Agent: "x", Marker: "m"}, {Agent: "y"}}

	accepted := 0
	for _, ra := range subsets {
		for _, rb := range subsets {
			for _, xa := range otherAxes {
				for _, xb := range otherAxes {
					sa, sb := xa, xb
					sa.Runtimes, sb.Runtimes = ra, rb
					ea := Entry{Name: "K", FromFile: fileA, AppliesTo: sa}
					eb := Entry{Name: "K", FromFile: fileB, AppliesTo: sb}

					// The rule as the issue states it, written independently of
					// the implementation.
					shared := false
					for _, x := range ra {
						for _, y := range rb {
							shared = shared || x == y
						}
					}
					want := len(ra) > 0 && len(rb) > 0 && !shared
					got := Validate([]Entry{ea, eb}, nil) == nil
					if got != want {
						t.Fatalf("runtimes %v vs %v (axes %+v / %+v): accepted = %v, want %v", ra, rb, xa, xb, got, want)
					}
					if !got {
						continue
					}
					accepted++
					for _, rt := range runtimes {
						for _, spec := range specs {
							if sa.Matches(rt, spec) && sb.Matches(rt, spec) {
								t.Fatalf("accepted pair %v / %v both match runtime %q spec %+v", ra, rb, rt, spec)
							}
						}
					}
				}
			}
		}
	}
	if accepted == 0 {
		t.Fatal("the enumeration never reached the accepting case; the test proves nothing")
	}
}

// #365: a session on each runtime gets its own value for the shared name, never
// the other's, and never reads the other's file.
func TestProvisionGivesEachRuntimeItsOwnValueForASharedName(t *testing.T) {
	alphaFile := writeValue(t, "alpha-secret\n")
	betaFile := writeValue(t, "beta-secret\n")
	entries := []Entry{
		{Name: "GH_TOKEN", FromFile: alphaFile, Required: true, AppliesTo: Scope{Runtimes: []string{"alpha"}}},
		{Name: "GH_TOKEN", FromFile: betaFile, Required: true, AppliesTo: Scope{Runtimes: []string{"beta"}}},
	}
	if err := Validate(entries, nil); err != nil {
		t.Fatalf("disjoint pair refused: %v", err)
	}
	reversed := []Entry{entries[1], entries[0]}

	for _, set := range [][]Entry{entries, reversed} {
		for rt, want := range map[fleet.RuntimeId]string{"alpha": "alpha-secret", "beta": "beta-secret"} {
			got, err := Provision(set, fleet.SessionSpec{Cwd: "/w"}, "m", rt, "", nil)
			if err != nil || got["GH_TOKEN"] != want {
				t.Errorf("runtime %s: GH_TOKEN = %q, %v; want %q", rt, got["GH_TOKEN"], err, want)
			}
		}
		// A runtime neither entry names gets neither, and — the entries being
		// required — a caller's own value for the name is not refused there.
		got, err := Provision(set, fleet.SessionSpec{Env: map[string]string{"GH_TOKEN": "callers"}}, "m", "gamma", "", nil)
		if err != nil || got["GH_TOKEN"] != "callers" {
			t.Errorf("unlisted runtime: %v, %v; want the caller's value untouched", got, err)
		}
		got, err = Provision(set, fleet.SessionSpec{}, "m", "gamma", "", nil)
		if err != nil || len(got) != 0 {
			t.Errorf("unlisted runtime: %v, %v; want nothing delivered", got, err)
		}
		// The runtime the driver serves decides, not the caller's hint.
		got, err = Provision(set, fleet.SessionSpec{Runtime: "beta"}, "m", "alpha", "", nil)
		if err != nil || got["GH_TOKEN"] != "alpha-secret" {
			t.Errorf("a hint naming the other runtime changed the credential: %v, %v", got, err)
		}
	}

	// The other runtime's entry is out of scope, so it is not read either: its
	// missing file refuses only the runtime that owns it.
	broken := []Entry{entries[0], {Name: "GH_TOKEN", FromFile: "/nonexistent/beta", Required: true, AppliesTo: Scope{Runtimes: []string{"beta"}}}}
	if got, err := Provision(broken, fleet.SessionSpec{}, "m", "alpha", "", nil); err != nil || got["GH_TOKEN"] != "alpha-secret" {
		t.Errorf("alpha session met beta's missing file: %v, %v", got, err)
	}
	var fe *fleet.Error
	if _, err := Provision(broken, fleet.SessionSpec{}, "m", "beta", "", nil); !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Errorf("beta session with its own file missing = %v, want ErrorUnsupported", err)
	}
}

// muster #487: an optional entry may be absent, and the create goes on without
// it. A file that does not exist is the legitimate reason and stays quiet; a file
// that is there and unusable is an operator mistake and is reported.
func TestProvisionReportsAnOptionalFileThatIsThereButUnusable(t *testing.T) {
	unreadable := t.TempDir() // a directory: present, and not a file the service can read as a value
	cases := []struct {
		name       string
		file       string
		wantReason string
	}{
		{"an interior newline", writeValue(t, "a\nb"), "newline"},
		{"JSON followed by something else", writeValue(t, "{\n  \"agent\": {}\n} x\n"), "newline"},
		{"a NUL", writeValue(t, "a\x00b"), "NUL"},
		{"an empty file", writeValue(t, ""), "empty"},
		{"nothing but a newline", writeValue(t, "\n"), "empty"},
		{"a path that is a directory", unreadable, ""}, // the OS words this; only "named, path-free" is asserted
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := []Entry{{Name: "OPTIONAL_VAR", FromFile: tc.file}}
			env, notices, err := ProvisionReport(entries, fleet.SessionSpec{}, "m", "rt", "", nil)
			if err != nil {
				t.Fatalf("an optional entry must never refuse the create, got %v", err)
			}
			if _, set := env["OPTIONAL_VAR"]; set {
				t.Fatalf("the unusable file's value reached the session: %v", env)
			}
			if len(notices) != 1 || notices[0].Name != "OPTIONAL_VAR" {
				t.Fatalf("notices = %+v, want exactly one naming OPTIONAL_VAR", notices)
			}
			if !strings.Contains(notices[0].Reason, tc.wantReason) {
				t.Errorf("reason %q does not say %q", notices[0].Reason, tc.wantReason)
			}
			line := notices[0].String()
			if !strings.Contains(line, "OPTIONAL_VAR") || !strings.Contains(line, notices[0].Reason) {
				t.Errorf("the log line %q must name the entry and the reason", line)
			}
			if strings.Contains(line, tc.file) || strings.Contains(notices[0].Reason, tc.file) {
				t.Errorf("a notice carries the file's path: %q / %q", line, notices[0].Reason)
			}
			// Provision is the same answer without the list, for a caller with nowhere to say it.
			plain, perr := Provision(entries, fleet.SessionSpec{}, "m", "rt", "", nil)
			if perr != nil || len(plain) != 0 {
				t.Errorf("Provision = %v, %v; want the same omission", plain, perr)
			}
		})
	}
}

func TestProvisionStaysQuietForAnAbsentOptionalFile(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "never-written")
	env, notices, err := ProvisionReport([]Entry{{Name: "OPTIONAL_VAR", FromFile: gone}},
		fleet.SessionSpec{}, "m", "rt", "", nil)
	if err != nil || len(env) != 0 {
		t.Fatalf("absent optional file = %v, %v; want an omission, no error", env, err)
	}
	if len(notices) != 0 {
		t.Fatalf("an absent file is legitimate and must not be reported: %+v", notices)
	}
}

// A notice never carries the value: a pretty-printed file is a credential file as
// often as not, and the log line is the one place it would outlive the create.
func TestProvisionNoticeNeverCarriesTheValue(t *testing.T) {
	const secret = "sk-very-secret"
	file := writeValue(t, secret+"\nsecond-line")
	_, notices, _ := ProvisionReport([]Entry{{Name: "K", FromFile: file}}, fleet.SessionSpec{}, "m", "rt", "", nil)
	if len(notices) != 1 {
		t.Fatalf("notices = %+v", notices)
	}
	if got := notices[0].String(); strings.Contains(got, secret) || strings.Contains(got, "second-line") {
		t.Fatalf("the log line carries the file's content: %q", got)
	}
}

func TestProvisionReportOnlySpeaksWhenTheSessionStartsWithoutTheVariable(t *testing.T) {
	bad := writeValue(t, "a\nb")
	opt := []Entry{{Name: "K", FromFile: bad}}

	// The caller supplied its own value, so the session has the variable.
	_, notices, _ := ProvisionReport(opt, fleet.SessionSpec{Env: map[string]string{"K": "mine"}}, "m", "rt", "", nil)
	if len(notices) != 0 {
		t.Errorf("a caller's own value wins; nothing was left out: %+v", notices)
	}
	// Out of scope: never met.
	scoped := []Entry{{Name: "K", FromFile: bad, AppliesTo: Scope{Agents: []string{"sid"}}}}
	if _, notices, _ := ProvisionReport(scoped, fleet.SessionSpec{Agent: "alex"}, "m", "rt", "", nil); len(notices) != 0 {
		t.Errorf("an entry outside the session's scope is not reported: %+v", notices)
	}
	// Skipped by the driver: never read.
	if _, notices, _ := ProvisionReport(opt, fleet.SessionSpec{}, "m", "rt", "", func(string) bool { return true }); len(notices) != 0 {
		t.Errorf("a skipped entry is not reported: %+v", notices)
	}
	// A required entry is already loud: it refuses, and there is no notice beside it.
	req := []Entry{{Name: "K", FromFile: bad, Required: true}}
	if _, notices, err := ProvisionReport(req, fleet.SessionSpec{}, "m", "rt", "", nil); err == nil || len(notices) != 0 {
		t.Errorf("a required entry with an unusable file = %+v, %v; want the refusal and no notice", notices, err)
	}
	// A session-identity entry has no file to be unusable.
	idEntry := []Entry{{Name: "K", FromSession: SessionID}}
	if _, notices, _ := ProvisionReport(idEntry, fleet.SessionSpec{}, "m", "rt", "", nil); len(notices) != 0 {
		t.Errorf("a fromSession entry with no id is not a file problem: %+v", notices)
	}
	// One line per entry, each naming its own variable.
	two := []Entry{{Name: "A", FromFile: bad}, {Name: "B", FromFile: writeValue(t, "")}}
	_, notices, _ = ProvisionReport(two, fleet.SessionSpec{}, "m", "rt", "", nil)
	if len(notices) != 2 || notices[0].Name != "A" || notices[1].Name != "B" {
		t.Errorf("notices = %+v, want one each for A and B in entry order", notices)
	}
}

// CheckFile is what the doctor asks, and it answers from the same function a
// create's own report does.
func TestCheckFileAgreesWithProvision(t *testing.T) {
	if st, _ := CheckFile(writeValue(t, "fine\n")); st != FileUsable {
		t.Errorf("a one-line file = %v, want FileUsable", st)
	}
	if st, reason := CheckFile(filepath.Join(t.TempDir(), "gone")); st != FileAbsent || reason != "" {
		t.Errorf("a missing file = %v %q, want FileAbsent with no reason", st, reason)
	}
	for name, content := range map[string]string{"newline": "a\nb", "NUL": "a\x00b", "empty": ""} {
		st, reason := CheckFile(writeValue(t, content))
		if st != FileUnusable || !strings.Contains(reason, name) {
			t.Errorf("%s: CheckFile = %v %q, want FileUnusable naming it", name, st, reason)
		}
	}
}

// muster #497: a per-runtime listing asks whether an entry reaches a runtime at
// all, whatever the agent or marker, and must agree with Matches about it.
func TestScope_ReachesRuntimeIsTheRuntimeAxisAlone(t *testing.T) {
	cases := []struct {
		name    string
		scope   Scope
		runtime fleet.RuntimeId
		want    bool
	}{
		{"no axis reaches every runtime", Scope{}, "rt", true},
		{"no axis reaches an unnamed runtime too", Scope{}, "", true},
		{"a named runtime", Scope{Runtimes: []string{"rt"}}, "rt", true},
		{"another runtime", Scope{Runtimes: []string{"other"}}, "rt", false},
		{"an unnamed runtime is never reached by a runtime axis", Scope{Runtimes: []string{"rt"}}, "", false},
		{"agents and markers narrow sessions, not the runtime", Scope{Agents: []string{"a"}, Markers: []string{"m"}}, "rt", true},
		{"agents do not widen a runtime axis", Scope{Runtimes: []string{"other"}, Agents: []string{"a"}}, "rt", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.scope.ReachesRuntime(tc.runtime); got != tc.want {
				t.Fatalf("ReachesRuntime = %v, want %v", got, tc.want)
			}
			// A session that matches the scope is always on a runtime it reaches.
			if tc.scope.Matches(tc.runtime, fleet.SessionSpec{Agent: "a", Marker: "m"}) && !tc.scope.ReachesRuntime(tc.runtime) {
				t.Fatal("Matches accepts a runtime ReachesRuntime refuses")
			}
		})
	}
}

// A portable agent definition (muster #509) names the persona the way a named
// agent does, so a scope written for one agent reaches the other.
func TestScopeMatchesAnAgentSpecByItsName(t *testing.T) {
	scope := Scope{Agents: []string{"researcher"}}
	if !scope.Matches("opencode", fleet.SessionSpec{AgentSpec: &fleet.AgentSpec{Name: "researcher"}}) {
		t.Error("an agentSpec named for the scope's agent was not matched")
	}
	if scope.Matches("opencode", fleet.SessionSpec{AgentSpec: &fleet.AgentSpec{Name: "other"}}) {
		t.Error("an agentSpec with another name was matched")
	}
	if scope.Matches("opencode", fleet.SessionSpec{}) {
		t.Error("a create with neither an agent nor an agentSpec was matched by an agent scope")
	}
}

// A pretty-printed JSON file is one value on one line once its whitespace is gone
// (muster #534): it is provisioned compacted instead of silently skipped, which left
// every session without its provider configuration.
func TestProvisionCompactsAMultiLineJSONFile(t *testing.T) {
	file := writeValue(t, "{\n  \"agent\": {\"a\": \"x y\"},\n  \"n\": [1, 2]\n}\n")
	entries := []Entry{{Name: "CFG", FromFile: file}}
	env, notices, err := ProvisionReport(entries, fleet.SessionSpec{}, "m", "r", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"agent":{"a":"x y"},"n":[1,2]}`; env["CFG"] != want {
		t.Errorf("CFG = %q, want %q", env["CFG"], want)
	}
	if len(notices) != 0 {
		t.Errorf("notices = %v, want none: the file is usable", notices)
	}
	if st, _ := CheckFile(file); st != FileUsable {
		t.Errorf("CheckFile = %v, want FileUsable: the doctor must agree with the create", st)
	}
}

// muster #647: {agent} is the one placeholder a fromFile may carry, any other
// brace is refused at startup, and the path must still be absolute on this host
// once the placeholder is filled.
func TestValidateAllowsOnlyTheAgentPlaceholder(t *testing.T) {
	if err := Validate([]Entry{{Name: "K", FromFile: filepath.Join(t.TempDir(), AgentPlaceholder+".key")}}, nil); err != nil {
		t.Errorf("{agent} in a fromFile was refused: %v", err)
	}
	// The placeholder may stand for a whole path component, too.
	if err := Validate([]Entry{{Name: "K", FromFile: filepath.Join(t.TempDir(), AgentPlaceholder, "key")}}, nil); err != nil {
		t.Errorf("{agent} as a path component was refused: %v", err)
	}
	for name, fromFile := range map[string]string{
		"another placeholder": filepath.Join(t.TempDir(), "{host}.key"),
		"an unclosed brace":   filepath.Join(t.TempDir(), "a{b"),
		"a stray brace":       filepath.Join(t.TempDir(), "a}b"),
	} {
		err := Validate([]Entry{{Name: "K", FromFile: fromFile}}, nil)
		if err == nil || !strings.Contains(err.Error(), "not the {agent} placeholder") {
			t.Errorf("%s: err = %v, want the unknown-brace refusal", name, err)
		}
	}
	// Filling the placeholder must leave a path that is absolute on this host.
	rel := AgentPlaceholder + string(filepath.Separator) + "x"
	if err := Validate([]Entry{{Name: "K", FromFile: rel}}, nil); err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
		t.Errorf("a relatively-filled fromFile: err = %v, want the absolute-path refusal", err)
	}
}

// muster #647: one templated entry gives each agent its own file. The value
// resolves to spec.Agent, or the name an agentSpec carries — the same value
// Scope.Matches reads.
func TestProvisionResolvesTheAgentPlaceholderPerAgent(t *testing.T) {
	dir := t.TempDir()
	for agent, content := range map[string]string{"sid": "sid-key", "alex": "alex-key"} {
		if err := os.WriteFile(filepath.Join(dir, agent+".key"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entries := []Entry{{Name: "K", FromFile: filepath.Join(dir, AgentPlaceholder+".key")}}

	if got, _, err := ProvisionReport(entries, fleet.SessionSpec{Agent: "sid"}, "m", "rt", "", nil); err != nil || got["K"] != "sid-key" {
		t.Fatalf("named agent: %v, %v", got, err)
	}
	if got, _, err := ProvisionReport(entries, fleet.SessionSpec{Agent: "alex"}, "m", "rt", "", nil); err != nil || got["K"] != "alex-key" {
		t.Fatalf("another agent: %v, %v", got, err)
	}
	if got, _, err := ProvisionReport(entries, fleet.SessionSpec{AgentSpec: &fleet.AgentSpec{Name: "sid"}}, "m", "rt", "", nil); err != nil || got["K"] != "sid-key" {
		t.Fatalf("an agentSpec's name: %v, %v", got, err)
	}
	if AgentName(fleet.SessionSpec{Agent: "sid", AgentSpec: &fleet.AgentSpec{Name: "alex"}}) != "sid" {
		t.Error("a named agent must win over an agentSpec's name")
	}
}

// A templated entry for a session that names no agent has no file to read: it
// is left out even when required, as an omission, not a refusal (muster #647).
func TestProvisionSkipsATemplatedEntryWhenNoAgentIsNamed(t *testing.T) {
	base := filepath.Join(t.TempDir(), AgentPlaceholder+".key")
	for _, required := range []bool{false, true} {
		for _, spec := range []fleet.SessionSpec{
			{},
			{AgentSpec: &fleet.AgentSpec{}},
		} {
			env, notices, err := ProvisionReport([]Entry{{Name: "K", FromFile: base, Required: required}}, spec, "m", "rt", "", nil)
			if err != nil {
				t.Fatalf("required=%v spec=%+v: %v", required, spec, err)
			}
			if _, ok := env["K"]; ok || len(notices) != 0 {
				t.Errorf("required=%v spec=%+v: got %v %+v, want the entry left out silently", required, spec, env, notices)
			}
		}
	}
	// A caller's own value for the name survives: the entry was skipped, not
	// refused, so the caller's value is not stripped.
	env, _, err := ProvisionReport([]Entry{{Name: "K", FromFile: base, Required: true}},
		fleet.SessionSpec{Env: map[string]string{"K": "mine"}}, "m", "rt", "", nil)
	if err != nil || env["K"] != "mine" {
		t.Errorf("a caller's value must survive a skipped templated entry: %v, %v", env, err)
	}
}

// An agent name that is not one safe path segment can never be substituted into
// a path: the entry is withheld with one notice, never a refusal (muster #647).
func TestProvisionWithholdsATemplatedEntryForAnUnsafeAgent(t *testing.T) {
	base := filepath.Join(t.TempDir(), AgentPlaceholder+".key")
	for _, agent := range []fleet.AgentId{"../x", "a/b", ".hidden", "-lead", "a b"} {
		env, notices, err := ProvisionReport([]Entry{{Name: "K", FromFile: base, Required: true}},
			fleet.SessionSpec{Agent: agent}, "m", "rt", "", nil)
		if err != nil {
			t.Fatalf("%q: %v", agent, err)
		}
		if _, ok := env["K"]; ok {
			t.Errorf("%q: the entry was provisioned for an unsafe agent: %v", agent, env)
		}
		if len(notices) != 1 || notices[0].Name != "K" || !notices[0].AgentUnsafe {
			t.Errorf("%q: notices = %+v, want one AgentUnsafe notice", agent, notices)
		}
	}
}

// A required templated entry whose agent has no file yet refuses the create and
// names the resolved path; an optional one is left out quietly (muster #647).
func TestProvisionRefusesARequiredTemplatedEntryWithNoFileYet(t *testing.T) {
	base := filepath.Join(t.TempDir(), AgentPlaceholder+".key")
	_, _, err := ProvisionReport([]Entry{{Name: "K", FromFile: base, Required: true}},
		fleet.SessionSpec{Agent: "sid"}, "m", "rt", "", nil)
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("err = %v, want ErrorUnsupported", err)
	}
	if !strings.Contains(err.Error(), "sid.key") {
		t.Errorf("the refusal must name the resolved path, got %v", err)
	}
	env, notices, err := ProvisionReport([]Entry{{Name: "K", FromFile: base}},
		fleet.SessionSpec{Agent: "sid"}, "m", "rt", "", nil)
	if err != nil || len(notices) != 0 {
		t.Fatalf("optional absent: %v, %+v", err, notices)
	}
	if _, ok := env["K"]; ok {
		t.Errorf("an optional absent entry must be left out: %v", env)
	}
}

func TestSafeAgentName(t *testing.T) {
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"sid", true}, {"alex-2", true}, {"A_9.x", true}, {"a", true},
		{"", false}, {".", false}, {"..", false}, {"../x", false}, {"a/b", false},
		{"a b", false}, {"-a", false}, {"_a", false}, {".a", false}, {"a\n", false},
	} {
		if got := SafeAgentName(c.name); got != c.ok {
			t.Errorf("SafeAgentName(%q) = %v, want %v", c.name, got, c.ok)
		}
	}
}

// AgentFiles is the doctor's per-agent listing: one finding per file the
// template matches, judged by CheckFile, in agent order, and it never carries
// the folder path (muster #647).
func TestAgentFilesListsTheFolderWithoutThePath(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"alpha.key": "one-line", "beta.key": "", "gamma.key": "a\nb", "noise.txt": "one-line",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	findings := AgentFiles(filepath.Join(dir, AgentPlaceholder+".key"))
	if len(findings) != 3 {
		t.Fatalf("findings = %+v, want three", findings)
	}
	want := map[string]FileState{"alpha": FileUsable, "beta": FileUnusable, "gamma": FileUnusable}
	for _, f := range findings {
		if f.State != want[f.Agent] {
			t.Errorf("%s = %v, want %v", f.Agent, f.State, want[f.Agent])
		}
		if strings.Contains(f.Reason, dir) {
			t.Errorf("%s's reason carries the path: %q", f.Agent, f.Reason)
		}
	}
	if findings[0].Agent != "alpha" || findings[1].Agent != "beta" || findings[2].Agent != "gamma" {
		t.Errorf("findings must be sorted by agent: %+v", findings)
	}
	if got := AgentFiles(filepath.Join(dir, AgentPlaceholder, "key")); got != nil {
		t.Errorf("a placeholder in a directory component = %+v, want nil", got)
	}
	if got := AgentFiles(filepath.Join(dir, "beta.key")); got != nil {
		t.Errorf("a plain fromFile = %+v, want nil", got)
	}
	if got := AgentFiles(filepath.Join(dir, "sub", AgentPlaceholder+".key")); got == nil || len(got) != 0 {
		t.Errorf("a missing folder = %+v, want an empty non-nil slice", got)
	}
}

// muster #885: appliesTo.exceptUnder takes a session out of an entry's reach by
// its working folder, whatever its agent or marker.
func TestScopeExceptUnderLeavesOutAFolderAndWhatIsUnderIt(t *testing.T) {
	root := t.TempDir()
	mkdir := func(parts ...string) string {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	chat := mkdir("chat")
	under := mkdir("chat", "room", "deep")
	sibling := mkdir("chat-archive")
	work := mkdir("work")

	s := Scope{Agents: []string{"sid"}, Markers: []string{"-bot"}, ExceptUnder: []string{chat}}
	matches := func(cwd string) bool {
		return s.Matches("r", fleet.SessionSpec{Agent: "sid", Cwd: fleet.AbsolutePath(cwd)})
	}
	for name, c := range map[string]struct {
		cwd  string
		want bool
	}{
		"an ordinary folder":              {work, true},
		"the parent of the folder":        {root, true},
		"a sibling with the same prefix":  {sibling, true},
		"the folder":                      {chat, false},
		"the folder, trailing separator":  {chat + string(filepath.Separator), false},
		"below the folder":                {under, false},
		"a relative folder":               {"chat", false},
		"a folder that is not there":      {filepath.Join(root, "gone"), false},
		"no folder, as a sign-in run has": {"", true},
	} {
		if got := matches(c.cwd); got != c.want {
			t.Errorf("%s (%q): matches = %v, want %v", name, c.cwd, got, c.want)
		}
	}

	// The exclusion wins over a marker too, and over a scope that names no axis.
	if s.Matches("r", fleet.SessionSpec{Marker: "-bot", Cwd: fleet.AbsolutePath(under)}) {
		t.Error("a session selected by its marker kept the entry under an excluded folder")
	}
	everyone := Scope{ExceptUnder: []string{chat}}
	if everyone.Matches("r", fleet.SessionSpec{Cwd: fleet.AbsolutePath(under)}) {
		t.Error("an entry for every session reached one under an excluded folder")
	}
	// An exclusion that is not there holds nothing, and takes nothing out.
	if s := (Scope{ExceptUnder: []string{filepath.Join(root, "never-made")}}); !s.Matches("r", fleet.SessionSpec{Cwd: fleet.AbsolutePath(work)}) {
		t.Error("a folder that does not exist excluded a session outside it")
	}
}

func TestScopeExceptUnderComparesFoldersNotSpellings(t *testing.T) {
	root := t.TempDir()
	chat := filepath.Join(root, "chat")
	room := filepath.Join(chat, "room")
	work := filepath.Join(root, "work", "project")
	for _, p := range []string{room, work} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target string, parts ...string) string {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.Symlink(target, p); err != nil {
			t.Skipf("symbolic links are not available here: %v", err)
		}
		return p
	}
	into := link(room, "into-chat")          // outside by name, inside in fact
	alias := link(chat, "chat-alias")        // another name for the folder itself
	out := link(work, "chat", "out-of-chat") // inside by name, outside in fact
	sep := string(filepath.Separator)
	// The kernel follows the link and then takes "..": work. A shell's cd drops
	// "link/.." from the text first: chat. Either is enough to leave it out.
	viaDots := chat + sep + "out-of-chat" + sep + ".."

	for name, c := range map[string]struct {
		except, cwd string
		want        bool
	}{
		"a link that leads into the folder":   {chat, into, false},
		"a folder named by a link":            {alias, room, false},
		"a link that leads out of the folder": {chat, out, true},
		"dot-dot behind a link":               {chat, viaDots, false},
	} {
		s := Scope{ExceptUnder: []string{c.except}}
		if got := s.Matches("r", fleet.SessionSpec{Cwd: fleet.AbsolutePath(c.cwd)}); got != c.want {
			t.Errorf("%s (%q): matches = %v, want %v", name, c.cwd, got, c.want)
		}
	}

	// On a volume that ignores letter case, another spelling is the same folder.
	upper := filepath.Join(root, "CHAT", "room")
	if _, err := os.Stat(upper); err == nil {
		s := Scope{ExceptUnder: []string{chat}}
		if s.Matches("r", fleet.SessionSpec{Cwd: fleet.AbsolutePath(upper)}) {
			t.Errorf("another letter case of an excluded folder (%q) kept the entry", upper)
		}
	}
}

// An entry left out by its folder is out of reach entirely: a required one does
// not refuse the create, whether its file is there or not.
func TestProvisionLeavesAnExcludedSessionAlone(t *testing.T) {
	chat := t.TempDir()
	entries := []Entry{
		{Name: "TOKEN", FromFile: writeValue(t, "secret"), Required: true,
			AppliesTo: Scope{ExceptUnder: []string{chat}}},
		{Name: "BROKEN", FromFile: filepath.Join(chat, "absent"), Required: true,
			AppliesTo: Scope{ExceptUnder: []string{chat}}},
	}
	got, err := Provision(entries, fleet.SessionSpec{Cwd: fleet.AbsolutePath(chat),
		Env: map[string]string{"TOKEN": "the-caller's-own"}}, "m", "r", "s1", nil)
	if err != nil {
		t.Fatalf("an excluded session was refused for an entry that does not reach it: %v", err)
	}
	if got["TOKEN"] != "the-caller's-own" || len(got) != 1 {
		t.Errorf("env = %v, want the caller's own and nothing of the machine's", got)
	}
}

func TestValidateRefusesARelativeExceptUnder(t *testing.T) {
	good := writeValue(t, "x")
	entry := func(paths ...string) []Entry {
		return []Entry{{Name: "A", FromFile: good, AppliesTo: Scope{ExceptUnder: paths}}}
	}
	if err := Validate(entry(t.TempDir(), filepath.Join(t.TempDir(), "not-made-yet")), nil); err != nil {
		t.Errorf("absolute folders were refused: %v", err)
	}
	sep := string(filepath.Separator)
	for _, rel := range []string{"", "chat", "." + sep + "chat", "~" + sep + "chat"} {
		err := Validate(entry(t.TempDir(), rel), nil)
		if err == nil || !strings.Contains(err.Error(), "exceptUnder") || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("%q: err = %v, want the absolute-path refusal naming exceptUnder", rel, err)
		}
	}
}
