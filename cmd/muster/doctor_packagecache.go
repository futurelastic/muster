package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/sandbox"
)

// checkPackageCachePolicy is the packagecache.policy row (muster #499): the operator's
// default package-cache seeds, whether each can be used as written, and whether the
// runtimes it reaches on THIS machine can start a session from it.
//
//   - `pass` with no packageCache rule: a create gets a cache only when it names one.
//   - `fail` when a seed is not a directory that exists, or lacks the directory of a
//     manager it is said to serve: the driver refuses every create the rule reaches,
//     the same refusal an explicit seed meets, and the operator should learn it here.
//   - `warn` when a runtime a rule reaches cannot start a session from a private
//     cache: the default is not applied there and a create in scope runs without it.
//   - `pass` otherwise. The detail says that the seed reaches only creates that are
//     confined, so a machine that wants every create covered writes a `sandbox` rule too.
//
// host is called only when a packageCache rule exists, as for the sandbox row.
func checkPackageCachePolicy(policy createpolicy.Policy, enabled []fleet.RuntimeId, host func() *sandbox.HostReport) doctorRow {
	row := doctorRow{ID: "packagecache.policy", Refs: []int{499}}
	var rules []createpolicy.Rule
	sandboxRule := false
	for _, r := range policy {
		if r.PackageCache != nil {
			rules = append(rules, r)
		}
		if r.Sandbox != nil {
			sandboxRule = true
		}
	}
	if len(rules) == 0 {
		row.Status = statusPass
		row.Summary = "no default package cache — a create starts from a cache only when it names one"
		row.Detail = "a machine-wide default seed is a `packageCache` key on a `createPolicy` rule (`muster guide setup`); it is private only and read at start"
		return row
	}

	rep := host()
	offered := func(rt fleet.RuntimeId) (bool, string) {
		switch {
		case rt != opencode.DefaultRuntime:
			return false, "it starts no session from a package cache"
		case rep.Support == nil && rep.Mechanism == "":
			return false, "this platform has no sandbox mechanism"
		case rep.Support == nil:
			return false, "this host is not offered the sandbox — " + rep.Reason
		}
		return true, ""
	}

	var failing, warning, unreached, detail []string
	for i, r := range rules {
		pc := r.PackageCache
		desc := fmt.Sprintf("rule %d (%s, %s)", i+1, pc.Seed, describeRuleScope(r.AppliesTo))
		detail = append(detail, fmt.Sprintf("%s serves %s for %s", pc.Seed, managerList(pc.Managers), describeRuleScope(r.AppliesTo)))
		if info, err := os.Stat(string(pc.Seed)); err != nil || !info.IsDir() {
			failing = append(failing, desc+": the seed is not a directory that exists")
		} else {
			for _, m := range pc.Managers {
				if info, err := os.Lstat(filepath.Join(string(pc.Seed), string(m))); err != nil || !info.IsDir() {
					failing = append(failing, fmt.Sprintf("%s: it is said to serve %s but has no %s/ directory (a real directory, not a link)", desc, m, m))
				}
			}
		}
		reached := 0
		for _, rt := range enabled {
			if !r.AppliesTo.ReachesRuntime(rt) {
				continue
			}
			reached++
			if good, why := offered(rt); !good {
				warning = append(warning, fmt.Sprintf("%s on %s: %s", desc, rt, why))
			}
		}
		if reached == 0 {
			unreached = append(unreached, desc+" reaches no runtime this machine enables")
		}
	}
	row.Detail = strings.Join(detail, "; ") + ". Private only; the first matching rule decides, in file order; a create's own cache wins and a create may say none"
	if !sandboxRule {
		row.Detail += ". It reaches only creates that confine themselves: no `sandbox` rule gives the others a profile"
	}
	switch {
	case len(failing) > 0:
		row.Status = statusFail
		row.Summary = "a default package-cache seed cannot be used — every confined create it reaches is refused: " + strings.Join(failing, "; ")
	case len(warning) > 0:
		row.Status = statusWarn
		row.Summary = "a default package cache is not applied where it cannot be: " + strings.Join(warning, "; ")
	default:
		row.Status = statusPass
		row.Summary = fmt.Sprintf("%d default package-cache rule(s); every seed is usable and every enabled runtime they reach can start from it", len(rules))
	}
	if len(unreached) > 0 {
		row.Detail += ". " + strings.Join(unreached, "; ")
	}
	return row
}

func managerList(ms []fleet.PackageManager) string {
	s := make([]string, len(ms))
	for i, m := range ms {
		s[i] = string(m)
	}
	return strings.Join(s, ", ")
}
