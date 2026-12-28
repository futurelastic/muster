package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// checkDeprecatedMarkers is the config.markers row (muster #934): every rule in the
// config whose `appliesTo` names a marker, by its place in the file.
//
// `marker` is deprecated and leaves in a later version. A rule that still names one
// then would no longer limit the sessions it limits today, so the operator has to
// hear of each before that version, and the config is the only place they are
// written down. It is a `warn`: the rules work as before today.
//
// There is no row when no rule names a marker, so such a machine's report is
// unchanged, and none when the file did not load: config.load has failed and says why.
func checkDeprecatedMarkers(cfg *fileConfig) (doctorRow, bool) {
	if cfg == nil {
		return doctorRow{}, false
	}
	var places []string
	found := func(place string, markers []string) {
		if len(markers) > 0 {
			places = append(places, place)
		}
	}
	for i, e := range cfg.SessionEnv {
		if e.AppliesTo != nil {
			found(fmt.Sprintf("sessionEnv[%d] (%s)", i, e.Name), e.AppliesTo.Markers)
		}
	}
	for i, e := range cfg.ProviderCredentials {
		if e.AppliesTo != nil {
			found(fmt.Sprintf("providerCredentials[%d] (%s)", i, e.Provider), e.AppliesTo.Markers)
		}
	}
	for i, e := range cfg.CreatePolicy {
		if e.AppliesTo != nil {
			found(fmt.Sprintf("createPolicy[%d]", i), e.AppliesTo.Markers)
		}
	}
	// The tool servers are kept as written (their shape is the opencode driver's,
	// which parsed them when the file loaded), so only the selector is read here.
	if raw := cfg.operatorToolServers(); len(raw) > 0 {
		var servers map[string]struct {
			AppliesTo struct {
				Markers []string `json:"markers"`
			} `json:"appliesTo"`
		}
		if err := json.Unmarshal(raw, &servers); err != nil {
			return doctorRow{ID: "config.markers", Status: statusUnknown, Refs: []int{934},
				Summary: "could not read opencode.mcp to look for rules that name a marker"}, true
		}
		var names []string
		for name, s := range servers {
			if len(s.AppliesTo.Markers) > 0 {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		for _, name := range names {
			places = append(places, fmt.Sprintf("opencode.mcp %q", name))
		}
	}
	if len(places) == 0 {
		return doctorRow{}, false
	}
	return doctorRow{ID: "config.markers", Status: statusWarn, Refs: []int{934},
		Summary: "`appliesTo.markers` is deprecated and these rules name one: " + strings.Join(places, "; "),
		Detail: "a later version removes `markers`, and a rule that still relies on it would leave sessions without the limit it sets. " +
			"Already today it matches no create that puts its icon only in `name`. Scope each rule by `agents` or `runtimes` instead",
	}, true
}
