package service

import (
	"slices"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
)

// This file is the service's half of the operator's default package cache (muster
// #499): which creates are started from a private copy of the machine's seed
// without having asked, and what a runtime reports of it. The rule and its scope are
// internal/createpolicy's, read from the `createPolicy` of the machine's config; how
// a driver makes the copy is the driver's (docs/spec/session-abstraction.md §2.1).
//
// # What the default is, and is not
//
//   - It is a DEFAULT: a create that names a package cache keeps it (shared or
//     private, the caller's seed), and a create may say none
//     (`sandbox.noPackageCache`, `posture.packageCache.none`). It is given only to a
//     caller who did not ask.
//   - It is PRIVATE only. The rule has no mode, so no configuration hands a caller a
//     writable cache shared with other sessions.
//   - It confines NOTHING. A package cache is a grant to a sandboxed session, and
//     making a session sandboxed removes access a caller may rely on; that is the
//     sandbox policy's decision, not a side effect of a cache. A create that ends up
//     with no sandbox is left as it was.
//   - It is not a grant to widen. Under a `required` sandbox the operator's seed is
//     not held to the profile's paths: the session gets its own copy under its own
//     directory, so nothing it writes reaches the seed.
//
// Like a default sandbox it is never the reason for a refusal: a runtime that cannot
// start a session from a private copy of it (or cannot point these managers at one)
// does not get it applied, and the runtime's row and `muster doctor` say so. A seed
// that cannot be used (missing, not a directory, a manager directory absent) is the
// driver's refusal, the same as an explicit one; the doctor's `packagecache.policy`
// row is where the operator learns that before a create does.

// packageCacheCannot says why a runtime declaring caps cannot start a session from a
// private copy serving the rule's managers, or "" when it can. Capabilities nobody has
// reached say "unknown", never "incapable" (see sandboxCannot).
func packageCacheCannot(caps fleet.DriverCapabilities, rule createpolicy.PackageCacheRule) string {
	if caps.Source == fleet.CapabilitiesAssumed {
		return ""
	}
	if caps.Sandbox == nil {
		return "it cannot confine a session, which a package cache needs"
	}
	if !slices.Contains(caps.Sandbox.PackageCache, fleet.PackageCachePrivate) {
		return "it cannot start a session from a private package cache"
	}
	for _, m := range rule.Managers {
		if !slices.Contains(caps.Sandbox.PackageManagers, m) {
			return "it cannot point " + string(m) + " at a package cache (" + m.EnvVar() + ")"
		}
	}
	return ""
}

// applyPackageCachePolicy runs on a create THIS machine serves, after the sandbox
// policy: it gives a create that is confined, names no package cache and has not
// said none the matching rule's seed. It never refuses and never confines.
//
// A relayed create never comes here: the machine that runs the session applies ITS
// policy.
func (s *Service) applyPackageCachePolicy(runtime fleet.RuntimeId, caps fleet.DriverCapabilities, body *createSessionBody) {
	match := fleet.SessionSpec{Agent: body.Agent, AgentSpec: body.AgentSpec}
	rule, ok := s.createPolicySnapshot().PackageCacheFor(runtime, match)
	if !ok {
		return
	}
	if body.Sandbox == nil || body.Sandbox.PackageCache != nil || body.Sandbox.NoPackageCache || body.noPackageCache {
		return
	}
	if packageCacheCannot(caps, rule) != "" {
		return
	}
	sb := cloneSandbox(*body.Sandbox)
	sb.PackageCache = rule.Cache()
	body.Sandbox = &sb
}

// packageCachePolicyOf is the default package-cache rules that can reach a create on
// runtime, for the runtime's row of `GET /v1/runtimes` (muster #499): in the order
// they are tried, each with the scope that decides whether it applies to a given
// create and whether this runtime can start from it now. Nil when no rule reaches the
// runtime.
func (s *Service) packageCachePolicyOf(runtime fleet.RuntimeId, caps fleet.DriverCapabilities) []fleet.RuntimePackageCachePolicy {
	rules := s.createPolicySnapshot().PackageCacheRulesFor(runtime)
	if len(rules) == 0 {
		return nil
	}
	out := make([]fleet.RuntimePackageCachePolicy, 0, len(rules))
	for _, r := range rules {
		e := fleet.RuntimePackageCachePolicy{
			Seed:          r.PackageCache.Seed,
			Managers:      slices.Clone(r.PackageCache.Managers),
			AllowFullCopy: r.PackageCache.AllowFullCopy,
			Enforceable:   packageCacheCannot(caps, *r.PackageCache) == "",
		}
		if len(r.AppliesTo.Agents) > 0 {
			e.AppliesTo = &fleet.RuntimePolicyScope{Agents: slices.Clone(r.AppliesTo.Agents)}
		}
		out = append(out, e)
	}
	return out
}
