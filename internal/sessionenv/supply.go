package sessionenv

import (
	fleet "github.com/futurelastic/muster"
)

// Supply is what this machine's sessionEnv would supply to one session for one
// variable name (muster #1040): a tool server check needs to know whether a
// server's credential reaches the session, without ever reading the value.
type Supply int

const (
	// SupplyMissing: no in-scope entry supplies the name, or the entry's file is
	// absent or unusable.
	SupplyMissing Supply = iota
	// SupplySupplied: an in-scope entry supplies the name in every case, the
	// entry's file being usable (or the entry exporting the session's own
	// identity).
	SupplySupplied
	// SupplyDependsOnFolder: the one entry that could supply the name is
	// excluded under some folders (a non-empty ExceptUnder), so whether the
	// session receives it depends on the session's working folder — which a
	// tool server check does not carry.
	SupplyDependsOnFolder
)

// String names the state for tests and diagnostics.
func (s Supply) String() string {
	switch s {
	case SupplySupplied:
		return "supplied"
	case SupplyDependsOnFolder:
		return "depends-on-folder"
	default:
		return "missing"
	}
}

// Supplies answers whether this machine's sessionEnv entries would supply name
// to a session on runtime with spec (muster #1040). It follows ProvisionReport's
// scope, {agent} and file rules and reads a fromFile only through CheckFile,
// which never returns the content.
//
// entries and name are compared as given: a driver whose environment folds names
// (envKey) folds both before asking, the way effectiveSessionEnv does. A
// caller-supplied value is not considered — a tool server check carries no
// session environment — and an entry that a driver leaves out through its own
// skip rule is the driver's to pass filtered entries for.
//
// A session with no working folder is every folder, so an entry with ExceptUnder
// is "depends on folder" when its file is usable and "missing" when it is not:
// excluded or not, an unusable file supplies nothing.
func Supplies(entries []Entry, name string, spec fleet.SessionSpec, runtime fleet.RuntimeId) Supply {
	out := SupplyMissing
	for _, e := range entries {
		if e.Name != name {
			continue
		}
		// Membership by scope alone: the folder axis is judged below, because a
		// check does not carry the session's folder.
		if !e.AppliesTo.ReachesRuntime(runtime) || !e.AppliesTo.selects(spec) {
			continue
		}
		s := supplyFromEntry(e, spec)
		if s == SupplyMissing {
			continue
		}
		if len(e.AppliesTo.ExceptUnder) > 0 {
			s = SupplyDependsOnFolder
		}
		if s == SupplySupplied {
			return SupplySupplied
		}
		out = SupplyDependsOnFolder
	}
	return out
}

// supplyFromEntry judges one in-scope entry's own source, with no folder axis.
func supplyFromEntry(e Entry, spec fleet.SessionSpec) Supply {
	if e.FromSession != "" {
		// The session's own identity is always known when the session is
		// created; a driver that cannot deliver it refuses such an entry at
		// construction (CheckSessionSource) or leaves it out, which a check of
		// the configured entries does not model.
		return SupplySupplied
	}
	path := e.FromFile
	if TemplatedFromFile(path) {
		agent := AgentName(spec)
		if agent == "" || !SafeAgentName(agent) {
			// ProvisionReport leaves a templated entry out for a session that
			// names no agent, or one that is not a safe path segment, even when
			// it is required.
			return SupplyMissing
		}
		path = ResolveFromFile(path, agent)
	}
	if st, _ := CheckFile(path); st == FileUsable {
		return SupplySupplied
	}
	return SupplyMissing
}
