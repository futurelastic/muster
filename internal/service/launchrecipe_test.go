package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/state"
)

// muster #713: the launch recipe a create records — every kept field (the
// caller's environment by NAME, never its values), the sandbox the create asked
// for BEFORE the machine's policies, and what a later relaunch reads back.

// A create's environment is remembered by NAME, and never by value — the same
// rule a driver's own record follows (#282) — so a recipe is safe to persist and
// to hand to a peer. Every file the store wrote is read back to prove no value
// reached it.
func TestLaunchRecipe_KeepsEnvNamesNeverValues(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("confined", &confinedDriver{carryDriverImpl{Driver: stub.Driver{DeadlineMs: 1000}}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)

	body := `{"runtime":"confined","cwd":"/w","env":{"ZED":"secret-value-xyz","ALPHA":"another-secret-value"}}`
	if code, _, raw := carryCreate(t, srv, testToken, "k1", body); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}

	rec, ok := svc.history.seenRecipe("confined", "created-1")
	if !ok || rec.Launch == nil || rec.Launch.Recipe == nil {
		t.Fatalf("no recipe recorded: %+v %v", rec.Launch, ok)
	}
	if got := rec.Launch.Recipe.EnvNames; !slices.Equal(got, []string{"ALPHA", "ZED"}) {
		t.Errorf("envNames = %v, want the two names sorted", got)
	}

	// No file of the state directory carries a value: not only the history
	// document, every file the store wrote.
	values := []string{"secret-value-xyz", "another-secret-value"}
	named := false
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		for _, v := range values {
			if strings.Contains(string(data), v) {
				t.Errorf("%s carries the env value %q", path, v)
			}
		}
		if strings.Contains(string(data), "ALPHA") && strings.Contains(string(data), "ZED") {
			named = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !named {
		t.Error("no state file names the variables, want the recipe to keep them")
	}
}

// Every kept field rides one recipe: a direct build (a posture excludes the
// isolation flags, so one HTTP create cannot carry them all, and buildRecipe
// validates nothing), then the record is read back after a rename and after a
// restart. The first prompt, the agent definition's text and the environment
// values are never in it.
func TestLaunchRecipe_EveryKeptFieldSurvivesReloadAndRename(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st)
	if err != nil {
		t.Fatal(err)
	}

	remote, status := true, false
	body := &createSessionBody{
		Agent:                "builder",
		Model:                "provider/model",
		Effort:               "high",
		RemoteControl:        &remote,
		ContextRef:           "/srv/ctx/brief.md",
		McpConfig:            []fleet.AbsolutePath{"/srv/mcp/a.json", "/srv/mcp/b.json"},
		Sandbox:              &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{"/srv/data"}, Network: fleet.SandboxNetworkClosed},
		noPackageCache:       true,
		IsolateEnvironment:   true,
		IsolateConfiguration: true,
		TrustCwd:             true,
		StatusLinePlanLimits: &status,
		Consents:             []fleet.PromptKind{fleet.PromptResumeChooser, fleet.PromptFolderTrust},
		Env:                  map[string]string{"ZED": "secret-value-xyz", "ALPHA": "another-secret"},
		AgentSpec:            &fleet.AgentSpec{Name: "researcher"},
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	recipe := svc.buildRecipe(req, "confined", body)
	assertFullRecipe(t, recipe)

	started := time.Now()
	svc.history.created("confined", fleet.Session{SessionRef: fleet.SessionRef{ID: "s1"}, StartedAt: &started}, createdFacts{launch: &launchFacts{Recipe: recipe}})

	// In memory, beside the run it describes.
	rec, ok := svc.history.seenRecipe("confined", "s1")
	if !ok || rec.Launch == nil || !recipeEqual(recipe, rec.Launch.Recipe) {
		t.Fatalf("seenRecipe = %+v %v, want the recipe back", rec.Launch, ok)
	}

	// A rename carries the record, and the recipe with it.
	svc.history.renamed("confined", "s1", "s2", time.Now())
	rec, ok = svc.history.seenRecipe("confined", "s2")
	if !ok || rec.Launch == nil || !recipeEqual(recipe, rec.Launch.Recipe) {
		t.Fatalf("after rename = %+v %v, want the recipe", rec.Launch, ok)
	}
	if _, stale := svc.history.seenRecipe("confined", "s1"); stale {
		t.Error("the old id still holds a record after a rename")
	}

	// And across a restart.
	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc2, err := NewWithState("testbox", st2)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok = svc2.history.seenRecipe("confined", "s2")
	if !ok || rec.Launch == nil || !recipeEqual(recipe, rec.Launch.Recipe) {
		t.Fatalf("after reload = %+v %v, want the recipe", rec.Launch, ok)
	}
	assertFullRecipe(t, rec.Launch.Recipe)

	raw, err := json.Marshal(rec.Launch.Recipe)
	if err != nil {
		t.Fatal(err)
	}
	for _, never := range []string{"secret-value-xyz", "another-secret", "researcher"} {
		if strings.Contains(string(raw), never) {
			t.Errorf("the recipe carries %q: %s", never, raw)
		}
	}
}

func assertFullRecipe(t *testing.T, r *launchRecipe) {
	t.Helper()
	if r == nil {
		t.Fatal("recipe is nil")
	}
	if r.Agent != "builder" || r.Model != "provider/model" || r.Effort != "high" {
		t.Errorf("agent/model/effort = %q/%q/%q", r.Agent, r.Model, r.Effort)
	}
	if r.LegacyMarker != "" {
		t.Errorf("a recipe built from a create carries a legacy marker %q (muster #935)", r.LegacyMarker)
	}
	if r.RemoteControl == nil || !*r.RemoteControl {
		t.Errorf("remoteControl = %v, want true", r.RemoteControl)
	}
	if r.StatusLinePlanLimits == nil || *r.StatusLinePlanLimits {
		t.Errorf("statusLinePlanLimits = %v, want false", r.StatusLinePlanLimits)
	}
	if r.ContextRef != "/srv/ctx/brief.md" {
		t.Errorf("contextRef = %q", r.ContextRef)
	}
	if !slices.Equal(r.McpConfig, []fleet.AbsolutePath{"/srv/mcp/a.json", "/srv/mcp/b.json"}) {
		t.Errorf("mcpConfig = %v", r.McpConfig)
	}
	if r.Sandbox == nil || r.Sandbox.Network != fleet.SandboxNetworkClosed ||
		!slices.Equal(r.Sandbox.ReadPaths, []fleet.AbsolutePath{"/srv/data"}) {
		t.Errorf("sandbox = %+v, want the create's own", r.Sandbox)
	}
	if r.SandboxUnknown {
		t.Error("sandboxUnknown = true, want false with no matching rule")
	}
	if !r.NoPackageCache || !r.IsolateEnvironment || !r.IsolateConfiguration || !r.TrustCwd {
		t.Errorf("flags = noCache:%v isolateEnv:%v isolateCfg:%v trustCwd:%v, want all true",
			r.NoPackageCache, r.IsolateEnvironment, r.IsolateConfiguration, r.TrustCwd)
	}
	if !slices.Equal(r.Consents, []fleet.PromptKind{fleet.PromptResumeChooser, fleet.PromptFolderTrust}) {
		t.Errorf("consents = %v", r.Consents)
	}
	if !slices.Equal(r.EnvNames, []string{"ALPHA", "ZED"}) {
		t.Errorf("envNames = %v, want the names sorted", r.EnvNames)
	}
	if !r.AgentSpecSet {
		t.Error("agentSpecSet = false, want true")
	}
}

// The four rows of the sandbox table (launchrecipe.go): whether the create
// captured its own sandbox, and whether a machine rule had one for it. The seam
// here is #714's: captureOwnSandbox runs after the posture is lowered and before
// applySandboxPolicy, and the recipe holds what the create asked for.
func TestLaunchRecipe_SandboxTable(t *testing.T) {
	defaultWork := createpolicy.Policy{sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile)}
	requiredWork := createpolicy.Policy{sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, workProfile)}
	cacheDefault := createpolicy.Policy{cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo)}

	t.Run("row 1: a captured sandbox is what the create asked for, whatever the policy did", func(t *testing.T) {
		r := newPolicyRig(t, requiredWork)
		body := &createSessionBody{Runtime: "confined", Cwd: "/w",
			Sandbox: &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{"/srv/data"}}}
		req := captureOwnSandbox(httptest.NewRequest(http.MethodPost, "/", nil), body.Sandbox)
		if ferr := r.svc.applySandboxPolicy("testbox", "confined", r.confined.Capabilities(), body); ferr != nil {
			t.Fatalf("sandbox policy refused: %v", ferr)
		}
		r.svc.applyPackageCachePolicy("confined", r.confined.Capabilities(), body)
		// The required policy closed the network on the body...
		if body.Sandbox == nil || body.Sandbox.Network != fleet.SandboxNetworkClosed {
			t.Fatalf("the policy did not reshape the body: %+v", body.Sandbox)
		}
		recipe := r.svc.buildRecipe(req, "confined", body)
		// ...but the recipe holds what the create asked for: no network named.
		if recipe.Sandbox == nil || recipe.Sandbox.Network != "" || recipe.SandboxUnknown {
			t.Fatalf("recipe sandbox = %+v unknown=%v, want the captured ask with no network", recipe.Sandbox, recipe.SandboxUnknown)
		}
	})

	t.Run("row 1: a captured none stays none even when a default fills the body", func(t *testing.T) {
		r := newPolicyRig(t, defaultWork)
		body := &createSessionBody{Runtime: "confined", Cwd: "/w"}
		req := captureOwnSandbox(httptest.NewRequest(http.MethodPost, "/", nil), nil)
		_ = r.svc.applySandboxPolicy("testbox", "confined", r.confined.Capabilities(), body)
		r.svc.applyPackageCachePolicy("confined", r.confined.Capabilities(), body)
		if body.Sandbox == nil {
			t.Fatal("the default did not fill the body")
		}
		recipe := r.svc.buildRecipe(req, "confined", body)
		if recipe.Sandbox != nil || recipe.SandboxUnknown {
			t.Fatalf("recipe sandbox = %+v unknown=%v, want none and not unknown", recipe.Sandbox, recipe.SandboxUnknown)
		}
	})

	t.Run("row 2: no capture and no body sandbox is none", func(t *testing.T) {
		r := newPolicyRig(t, nil)
		body := &createSessionBody{Runtime: "confined", Cwd: "/w"}
		recipe := r.svc.buildRecipe(httptest.NewRequest(http.MethodPost, "/", nil), "confined", body)
		if recipe.Sandbox != nil || recipe.SandboxUnknown {
			t.Fatalf("recipe sandbox = %+v unknown=%v, want none and not unknown", recipe.Sandbox, recipe.SandboxUnknown)
		}
	})

	t.Run("row 3: no capture, an own sandbox, no rule matches is the body's", func(t *testing.T) {
		r := newPolicyRig(t, nil)
		body := &createSessionBody{Runtime: "confined", Cwd: "/w",
			Sandbox: &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{"/elsewhere"}, Network: fleet.SandboxNetworkOpen}}
		recipe := r.svc.buildRecipe(httptest.NewRequest(http.MethodPost, "/", nil), "confined", body)
		if recipe.SandboxUnknown || recipe.Sandbox == nil ||
			recipe.Sandbox.Network != fleet.SandboxNetworkOpen ||
			!slices.Equal(recipe.Sandbox.ReadPaths, []fleet.AbsolutePath{"/elsewhere"}) {
			t.Fatalf("recipe sandbox = %+v unknown=%v, want the body's own", recipe.Sandbox, recipe.SandboxUnknown)
		}
	})

	t.Run("row 4: no capture and a matching sandbox rule is unknown", func(t *testing.T) {
		r := newPolicyRig(t, defaultWork)
		body := &createSessionBody{Runtime: "confined", Cwd: "/w",
			Sandbox: &fleet.SandboxSpec{Network: fleet.SandboxNetworkOpen}}
		recipe := r.svc.buildRecipe(httptest.NewRequest(http.MethodPost, "/", nil), "confined", body)
		if recipe.Sandbox != nil || !recipe.SandboxUnknown {
			t.Fatalf("recipe sandbox = %+v unknown=%v, want nil and unknown", recipe.Sandbox, recipe.SandboxUnknown)
		}
	})

	t.Run("row 4: no capture and a matching package-cache rule is unknown", func(t *testing.T) {
		r := newPolicyRig(t, cacheDefault)
		body := &createSessionBody{Runtime: "confined", Cwd: "/w",
			Sandbox: &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{"/srv/data"}}}
		recipe := r.svc.buildRecipe(httptest.NewRequest(http.MethodPost, "/", nil), "confined", body)
		if recipe.Sandbox != nil || !recipe.SandboxUnknown {
			t.Fatalf("recipe sandbox = %+v unknown=%v, want nil and unknown", recipe.Sandbox, recipe.SandboxUnknown)
		}
	})
}

// recipeFor reads the seen record for the session's own id and answers how its
// run was launched: exact, not-repeatable with the field that stops a relaunch,
// or unrecorded with the reason. The order matters — caller-environment and
// agent-spec are reported before an unknown sandbox, so "a field is not
// repeatable" is never hidden behind "the sandbox is not known".
func TestLaunchRecipe_ReaderVerdicts(t *testing.T) {
	svc := New("testbox")
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	t2 := t1.Add(time.Hour)

	seeds := map[string]struct {
		start  *fleet.Timestamp
		launch *launchFacts
	}{
		"exact":       {start: &t1, launch: &launchFacts{Recipe: &launchRecipe{Agent: "builder", Model: "m"}}},
		"nostart":     {launch: &launchFacts{Recipe: &launchRecipe{Agent: "builder"}}},
		"norecipe":    {launch: &launchFacts{}},
		"nolaunch":    {},
		"env":         {launch: &launchFacts{Recipe: &launchRecipe{EnvNames: []string{"K"}, SandboxUnknown: true}}},
		"spec":        {launch: &launchFacts{Recipe: &launchRecipe{AgentSpecSet: true}}},
		"specunknown": {launch: &launchFacts{Recipe: &launchRecipe{AgentSpecSet: true, SandboxUnknown: true}}},
		"envspec":     {launch: &launchFacts{Recipe: &launchRecipe{EnvNames: []string{"K"}, AgentSpecSet: true}}},
		"unknown":     {launch: &launchFacts{Recipe: &launchRecipe{SandboxUnknown: true}}},
	}
	for id, s := range seeds {
		svc.history.created("confined", fleet.Session{SessionRef: fleet.SessionRef{ID: id}, StartedAt: s.start}, createdFacts{launch: s.launch})
	}

	cases := []struct {
		name    string
		id      string
		ask     *fleet.Timestamp
		verdict launchRecipeVerdict
		reason  launchRecipeReason
	}{
		{"exact with a matching start", "exact", &t1, recipeExact, ""},
		{"exact on silence about the start", "nostart", nil, recipeExact, ""},
		{"a record with no recipe", "norecipe", nil, recipeUnrecorded, recipeReasonNoRecipe},
		{"a record with no launch", "nolaunch", nil, recipeUnrecorded, recipeReasonNoRecipe},
		{"an unknown session", "missing", nil, recipeUnrecorded, recipeReasonNoRecipe},
		{"another run of the same id", "exact", &t2, recipeUnrecorded, recipeReasonNotThisRun},
		{"caller environment before an unknown sandbox", "env", nil, recipeNotRepeatable, recipeReasonCallerEnvironment},
		{"an agent definition", "spec", nil, recipeNotRepeatable, recipeReasonAgentSpec},
		{"an agent definition before an unknown sandbox", "specunknown", nil, recipeNotRepeatable, recipeReasonAgentSpec},
		{"an environment before an agent definition", "envspec", nil, recipeNotRepeatable, recipeReasonCallerEnvironment},
		{"only the sandbox is unknown", "unknown", nil, recipeUnrecorded, recipeReasonUnknownSandbox},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ans := svc.recipeFor("confined", tc.id, tc.ask)
			if ans.Verdict != tc.verdict || ans.Reason != tc.reason {
				t.Fatalf("recipeFor = %q/%q, want %q/%q", ans.Verdict, ans.Reason, tc.verdict, tc.reason)
			}
			if tc.verdict == recipeExact && ans.Recipe == nil {
				t.Error("exact with no recipe")
			}
		})
	}
}

// The most ordinary session: a plain create through this service reads exact,
// because buildRecipe records a recipe even when the create named nothing.
func TestLaunchRecipe_APlainCreateReadsExact(t *testing.T) {
	svc, _, srv := carryServer(t, nil)
	if code, _, raw := carryCreate(t, srv, testToken, "k1", `{"runtime":"stub","cwd":"/w"}`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	if ans := svc.recipeFor("stub", "created-1", nil); ans.Verdict != recipeExact || ans.Recipe == nil {
		t.Fatalf("recipeFor = %+v, want exact with the recipe", ans)
	}
}

// The create route captures the create's own sandbox before any machine rule runs
// over it (#714), so a rule that reshaped it does not leave the recipe unsettled:
// a relaunch applies today's rules to what the create asked for. Without the
// capture call in the handler this reads unrecorded/sandbox-unknown.
func TestLaunchRecipe_ARuleDecidedSandboxKeepsTheCreatesOwnAsk(t *testing.T) {
	r := newPolicyRig(t, createpolicy.Policy{sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile)})
	if code, _, raw := r.create(t, "confined", `"conversationId":"`+convBypass+`","sandbox":{"network":"open"}`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	ans := r.svc.recipeFor("confined", "created-1", nil)
	if ans.Verdict != recipeExact || ans.Recipe == nil || ans.Recipe.Sandbox == nil ||
		ans.Recipe.Sandbox.Network != fleet.SandboxNetworkOpen {
		t.Fatalf("recipeFor = %+v, want exact with the create's own sandbox", ans)
	}
}

// A create that named no sandbox, on a machine whose rule gives it one, records
// none: the rule's profile is not the caller's ask.
func TestLaunchRecipe_ARuleSandboxIsNotTheCreatesOwn(t *testing.T) {
	r := newPolicyRig(t, createpolicy.Policy{sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile)})
	if code, _, raw := r.create(t, "confined", `"conversationId":"`+convBypass+`"`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	ans := r.svc.recipeFor("confined", "created-1", nil)
	if ans.Verdict != recipeExact || ans.Recipe == nil || ans.Recipe.Sandbox != nil {
		t.Fatalf("recipeFor = %+v, want exact with no sandbox", ans)
	}
}

// A create carrying environment is not repeatable, whatever else it carries: the
// names are kept and the values are not, so the reason names the environment
// even when a rule also left the sandbox unknown.
func TestLaunchRecipe_CallerEnvironmentIsReportedBeforeTheSandbox(t *testing.T) {
	r := newPolicyRig(t, createpolicy.Policy{sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile)})
	if code, _, raw := r.create(t, "confined", `"conversationId":"`+convBypass+`","env":{"K":"v"},"sandbox":{"network":"open"}`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	ans := r.svc.recipeFor("confined", "created-1", nil)
	if ans.Verdict != recipeNotRepeatable || ans.Reason != recipeReasonCallerEnvironment {
		t.Fatalf("recipeFor = %+v, want not-repeatable/caller-environment", ans)
	}
}

// A create carrying a portable agent definition is not repeatable: only the fact
// was kept, not the definition to run the session as. It is reported before an
// unknown sandbox too — here a matching sandbox rule also left that unsettled.
func TestLaunchRecipe_AnAgentDefinitionIsNotRepeatable(t *testing.T) {
	r := newPolicyRig(t, createpolicy.Policy{sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile)})
	if code, _, raw := r.create(t, "spec", `"conversationId":"`+convBypass+`","agentSpec":{"name":"researcher"}`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	ans := r.svc.recipeFor("spec", "created-1", nil)
	if ans.Verdict != recipeNotRepeatable || ans.Reason != recipeReasonAgentSpec {
		t.Fatalf("recipeFor = %+v, want not-repeatable/agent-spec", ans)
	}
}

// A stored record with no recipe — a session this service did not launch, or one
// from before this build — loads as unrecorded, not as a guess, after a restart.
func TestLaunchRecipe_ARecordWithoutARecipeLoadsAsUnrecorded(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st)
	if err != nil {
		t.Fatal(err)
	}
	svc.history.created("confined", fleet.Session{SessionRef: fleet.SessionRef{ID: "outside"}}, createdFacts{})

	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc2, err := NewWithState("testbox", st2)
	if err != nil {
		t.Fatal(err)
	}
	ans := svc2.recipeFor("confined", "outside", nil)
	if ans.Verdict != recipeUnrecorded || ans.Reason != recipeReasonNoRecipe {
		t.Fatalf("recipeFor = %+v, want unrecorded/no-recipe after reload", ans)
	}
}

// The posture's "no package cache" needs no capture: it is the create's own
// answer past the lowering, and no policy changes it, so the recipe holds it.
func TestLaunchRecipe_RecordsThePosturesNoPackageCache(t *testing.T) {
	r := newPolicyRig(t, nil)
	if code, _, raw := r.create(t, "confined", `"conversationId":"`+convBypass+`","posture":{"packageCache":{"none":true}}`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	rec, ok := r.svc.history.seenRecipe("confined", "created-1")
	if !ok || rec.Launch == nil || rec.Launch.Recipe == nil {
		t.Fatalf("no recipe recorded: %+v %v", rec.Launch, ok)
	}
	if !rec.Launch.Recipe.NoPackageCache {
		t.Errorf("noPackageCache = false, want the posture's none kept")
	}
}
