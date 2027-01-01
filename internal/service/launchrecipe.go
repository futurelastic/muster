package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"

	fleet "github.com/futurelastic/muster"
)

// This file keeps the recipe of a launch (muster #713): how a create through
// this service started a session, in the terms a later resume needs to start it
// the same way. It is the half of a launch record that neither a listing nor the
// session itself can teach — the caller's environment by NAME, the model and
// effort asked for, and the sandbox the create asked for before the machine's
// policies ran over it.
//
// It is deliberately not an API: it rides beside launchFacts (history.go) on the
// session's seen record, where it survives restarts and renames with that record,
// and is read back by recipeFor for a relaunch (#714) and by the session view
// that shows a session's model and effort (#611). No create request and no
// response carries it.
//
// # The sandbox, and where a create's own ask is caught
//
// carryResumeLaunch runs after the machine's sandbox and package-cache policies
// (http.go), so by then body.Sandbox may be the policy's rather than the
// create's. The recipe must hold what the create itself asked for, so that a
// relaunch applies TODAY's policies to it (ruling 4 of #616) and an operator's
// seed added after the first launch is never mistaken for the caller's request.
// captureOwnSandbox puts a copy of that original ask on the request context,
// where buildRecipe reads it: the create handler calls it after the posture is
// lowered and before applySandboxPolicy, and the paced relaunch (#714) calls it
// with the recorded recipe's sandbox. Without a captured value buildRecipe falls
// to the rows that need none.
//
// At carryResumeLaunch, the recipe's sandbox is:
//
//  1. the captured value is on the context: that value, whatever a policy did to
//     body.Sandbox since;
//  2. no captured value and the body names no sandbox: none — neither policy
//     ever removes one, so the create asked for none;
//  3. no captured value, a sandbox, and no sandbox or package-cache rule matches
//     this create: the body's — no policy changed it;
//  4. no captured value, a sandbox, and a rule matches: not known. The recipe
//     says so with SandboxUnknown and a nil Sandbox, and the reader answers
//     unrecorded, which #714 treats differently from a create that never named
//     one.

// launchRecipe is how a create launched a session (muster #713). It carries
// every kept field and nothing from the plan's "never kept" list: no environment
// values, no first prompt, and of an agentSpec only the fact that there was one.
//
// EnvNames are the names of the caller's environment variables, never their
// values: the same rule a driver's own record follows (`revive.go`, #282), so a
// recipe travelling through the history store or a peer never carries a secret.
//
// Sandbox is what the create asked for, before the machine's policies. Because
// buildRecipe cannot always know that (see the table in the file comment),
// SandboxUnknown says "there was a sandbox, but a rule may have decided it": the
// reader then answers unrecorded rather than guess. The two are mutually
// exclusive.
type launchRecipe struct {
	Agent  fleet.AgentId `json:"agent,omitempty"`
	Model  string        `json:"model,omitempty"`
	Effort string        `json:"effort,omitempty"`
	// LegacyMarker is the session-type marker a create carried before muster
	// #935 removed the field. The JSON key is unchanged so a stored recipe
	// still decodes; non-empty means "opened by a build that had marker rules"
	// and nothing writes it anew.
	LegacyMarker  string               `json:"marker,omitempty"`
	RemoteControl *bool                `json:"remoteControl,omitempty"`
	ContextRef    fleet.AbsolutePath   `json:"contextRef,omitempty"`
	McpConfig     []fleet.AbsolutePath `json:"mcpConfig,omitempty"`

	Sandbox        *fleet.SandboxSpec `json:"sandbox,omitempty"`
	SandboxUnknown bool               `json:"sandboxUnknown,omitempty"`

	// NoPackageCache is the posture's "no package cache" (muster #499), which no
	// policy changes, so buildRecipe reads it straight from the create.
	NoPackageCache bool `json:"noPackageCache,omitempty"`

	IsolateEnvironment   bool `json:"isolateEnvironment,omitempty"`
	IsolateConfiguration bool `json:"isolateConfiguration,omitempty"`
	TrustCwd             bool `json:"trustCwd,omitempty"`

	StatusLinePlanLimits *bool              `json:"statusLinePlanLimits,omitempty"`
	Consents             []fleet.PromptKind `json:"consents,omitempty"`
	EnvNames             []string           `json:"envNames,omitempty"`

	// AgentSpecSet records that the create carried a portable agent definition
	// (muster #509). Only the fact, never its text; a reader answers
	// not-repeatable with reason agent-spec, because a relaunch has no definition
	// to run the session as.
	AgentSpecSet bool `json:"agentSpecSet,omitempty"`

	// PermissionMode is "default" when the create asked for the ordinary mode by
	// name (muster #714), and empty otherwise: other modes are on the launch
	// record, which stores the ordinary one as the absence of a mode.
	PermissionMode string `json:"permissionMode,omitempty"`
}

// captureOwnSandbox returns r with a copy of the create's own sandbox on its
// context, for buildRecipe to read (muster #713). sb is body.Sandbox as the
// create named it — or as its posture lowered it, since a posture's sandbox is
// the create's own — before applySandboxPolicy and applyPackageCachePolicy run
// over it.
//
// The spec is cloned and the value boxed, so a captured "the create named no
// sandbox" (a nil spec) is a different thing from "nothing was captured": a bare
// nil on the context could not tell the two apart (context.Value returns nil for
// an absent key and for a key mapped to a nil pointer alike), and the recipe's
// four rows turn on that difference.
func captureOwnSandbox(r *http.Request, sb *fleet.SandboxSpec) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ownSandboxKey{}, ownSandboxValue{spec: copySandbox(sb)}))
}

// ownSandboxKey is the request-context key under which a create's own sandbox is
// carried from where the handler learns it to where the recipe is built
// (muster #713).
type ownSandboxKey struct{}

// ownSandboxValue boxes the captured sandbox so a captured nil is not the same
// as no capture at all.
type ownSandboxValue struct{ spec *fleet.SandboxSpec }

// ownSandbox returns the sandbox captureOwnSandbox put on r's context, and
// whether one was captured at all. A captured nil (a create that named no
// sandbox) reports ok true with a nil spec.
func ownSandbox(r *http.Request) (*fleet.SandboxSpec, bool) {
	v, ok := r.Context().Value(ownSandboxKey{}).(ownSandboxValue)
	return v.spec, ok
}

// copySandbox returns a copy of sb, or nil for nil — the same deep copy
// cloneSandbox makes, on a pointer.
func copySandbox(sb *fleet.SandboxSpec) *fleet.SandboxSpec {
	if sb == nil {
		return nil
	}
	cp := cloneSandbox(*sb)
	return &cp
}

// buildRecipe builds the recipe of a create this machine serves (muster #713),
// for carryResumeLaunch to put on launchFacts. It is called for every create the
// service serves and never returns nil: a plain create records a recipe too, so
// a relaunch reads exact rather than unrecorded and does not skip the most
// ordinary session.
func (s *Service) buildRecipe(r *http.Request, rt fleet.RuntimeId, body *createSessionBody) *launchRecipe {
	sb, unknown := s.recipeSandbox(r, rt, body)
	mode := ""
	if body.PermissionMode == permissionModeDefaultRequest {
		mode = permissionModeDefaultRequest
	}
	return &launchRecipe{
		PermissionMode:       mode,
		Agent:                body.Agent,
		Model:                body.Model,
		Effort:               body.Effort,
		RemoteControl:        body.RemoteControl,
		ContextRef:           body.ContextRef,
		McpConfig:            slices.Clone(body.McpConfig),
		Sandbox:              sb,
		SandboxUnknown:       unknown,
		NoPackageCache:       body.noPackageCache,
		IsolateEnvironment:   body.IsolateEnvironment,
		IsolateConfiguration: body.IsolateConfiguration,
		TrustCwd:             body.TrustCwd,
		StatusLinePlanLimits: body.StatusLinePlanLimits,
		Consents:             slices.Clone(body.Consents),
		EnvNames:             envNames(body.Env),
		AgentSpecSet:         body.AgentSpec != nil,
	}
}

// recipeSandbox decides the recipe's sandbox and whether it is unknown, by the
// four-row table in the file comment (muster #713). The second return is
// SandboxUnknown: true only for row 4, where a machine rule may have decided the
// sandbox after the create's own ask was past.
func (s *Service) recipeSandbox(r *http.Request, rt fleet.RuntimeId, body *createSessionBody) (*fleet.SandboxSpec, bool) {
	// Row 1: the create itself captured what it asked for, before the policies.
	if captured, ok := ownSandbox(r); ok {
		return captured, false
	}
	// Row 2: no capture, and the body names no sandbox. Neither policy ever
	// removes one, so the create asked for none.
	if body.Sandbox == nil {
		return nil, false
	}
	// Row 4: no capture, a sandbox, and a machine rule matches this create. The
	// rule may have replaced or reshaped the body's sandbox, so what the create
	// asked for is not knowable here. A package-cache rule counts as a match too:
	// it is applied to a sandbox the create already has.
	match := fleet.SessionSpec{Agent: body.Agent, AgentSpec: body.AgentSpec}
	pol := s.createPolicySnapshot()
	if _, ok := pol.SandboxFor(rt, match); ok {
		return nil, true
	}
	if _, ok := pol.PackageCacheFor(rt, match); ok {
		return nil, true
	}
	// Row 3: no capture, a sandbox, and no rule matches: no policy changed it, so
	// the recipe holds the body's own.
	return copySandbox(body.Sandbox), false
}

// envNames returns the sorted names of env, never its values (muster #713). The
// driver's own record keeps the same and nothing else (#282), so a recipe is safe
// to persist and to hand to a peer.
func envNames(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	names := make([]string, 0, len(env))
	for k := range env {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

// launchRecipeVerdict is what recipeFor can say about a session (muster #713).
type launchRecipeVerdict string

const (
	// recipeExact: the recipe is held and a relaunch can repeat the launch.
	recipeExact launchRecipeVerdict = "exact"
	// recipeNotRepeatable: a recipe is held, but a relaunch cannot repeat it —
	// the reason names the field, so #714 can say why and fall back.
	recipeNotRepeatable launchRecipeVerdict = "not-repeatable"
	// recipeUnrecorded: there is no recipe to read, for the reason given.
	recipeUnrecorded launchRecipeVerdict = "unrecorded"
)

// launchRecipeReason explains a verdict that is not exact (muster #713). The two
// not-repeatable reasons are reported before an unknown sandbox, so #714 can
// tell "a field a relaunch cannot reproduce" from "only the sandbox is unknown"
// from "nothing was recorded".
type launchRecipeReason string

const (
	recipeReasonCallerEnvironment launchRecipeReason = "caller-environment"
	recipeReasonAgentSpec         launchRecipeReason = "agent-spec"
	recipeReasonUnknownSandbox    launchRecipeReason = "sandbox-unknown"
	recipeReasonNoRecipe          launchRecipeReason = "no-recipe"
	recipeReasonNotThisRun        launchRecipeReason = "not-this-run"
)

// launchRecipeAnswer is what recipeFor returns (muster #713): the verdict, the
// reason when it is not exact, and the recipe itself only when exact.
type launchRecipeAnswer struct {
	Verdict launchRecipeVerdict
	Reason  launchRecipeReason
	Recipe  *launchRecipe
}

// recipeFor answers how the run of session id on runtime rt was launched
// (muster #713), reading the seen record this service keeps for it. startedAt is
// the run the caller means: a value that names a DIFFERENT run of the same id
// (§5.4's recycled id) is not exact, because the recipe held is not that run's.
//
// The answers are:
//
//   - exact, with the recipe, when it is held and repeatable;
//   - not-repeatable, reason caller-environment, when the create carried
//     environment: the names are kept, the values are not, so a relaunch cannot
//     hand a session the same environment;
//   - not-repeatable, reason agent-spec, when the create carried a portable agent
//     definition: only the fact was kept, not the definition to run as;
//   - unrecorded, reason sandbox-unknown, when the create had a sandbox but a
//     machine rule may have decided it — the recipe cannot settle what it asked
//     for;
//   - unrecorded, reason no-recipe, when the session's record carries none (a
//     build before this one, or a session started outside the service);
//   - unrecorded, reason not-this-run, when startedAt names another run.
func (s *Service) recipeFor(rt fleet.RuntimeId, id string, startedAt *fleet.Timestamp) launchRecipeAnswer {
	rec, ok := s.history.seenRecipe(rt, id)
	if !ok || rec.Launch == nil || rec.Launch.Recipe == nil {
		return launchRecipeAnswer{Verdict: recipeUnrecorded, Reason: recipeReasonNoRecipe}
	}
	if isMismatchedStart(rec.StartedAt, startedAt) {
		return launchRecipeAnswer{Verdict: recipeUnrecorded, Reason: recipeReasonNotThisRun}
	}
	recipe := rec.Launch.Recipe
	if len(recipe.EnvNames) > 0 {
		return launchRecipeAnswer{Verdict: recipeNotRepeatable, Reason: recipeReasonCallerEnvironment}
	}
	if recipe.AgentSpecSet {
		return launchRecipeAnswer{Verdict: recipeNotRepeatable, Reason: recipeReasonAgentSpec}
	}
	if recipe.SandboxUnknown {
		return launchRecipeAnswer{Verdict: recipeUnrecorded, Reason: recipeReasonUnknownSandbox}
	}
	return launchRecipeAnswer{Verdict: recipeExact, Recipe: recipe}
}

// isMismatchedStart reports whether asked names a run other than the one
// recorded (muster #713). Both must be non-nil and differ: a caller that named
// no start, or a record that never learned one, is silence rather than a
// contradiction, and a resume may proceed on silence.
func isMismatchedStart(recorded, asked *fleet.Timestamp) bool {
	return recorded != nil && asked != nil && !recorded.Equal(*asked)
}

// recipeEqual reports whether two recipes describe the same launch. It compares
// the JSON the store would write, so a field added to launchRecipe later is
// covered without a second list here.
func recipeEqual(a, b *launchRecipe) bool {
	if a == nil || b == nil {
		return a == b
	}
	aj, aerr := json.Marshal(a)
	bj, berr := json.Marshal(b)
	return aerr == nil && berr == nil && bytes.Equal(aj, bj)
}
