package fleet

// ResidentMemory is how much resident memory a session's runtime processes hold
// (muster #535): the figure a client reads to see a session grow before the
// memory limit stops it.
//
// # Why it is on the state
//
// The driver already measures this to enforce FLEET_OPENCODE_MEMORY_LIMIT
// (#534): a runtime whose processes hold more than the limit is stopped,
// and over hours a runaway grows by gigabytes. Until this field existed the
// only way to see that growth was to watch the stop happen, after the session
// had already been cut off. It is a fact about the session, so it travels with
// the state a poller already reads, on the same route as everything else.
// Limit (#541) is the effective bound beside it, so a reader can compare Bytes
// against the number the stop is decided on.
//
// # What the figure is
//
// Bytes is the sum of the resident set sizes of the processes that make up the
// runtime, as the kernel reports them. On the 1.x line that is its process group
// — the runtime and the tools it started that stayed in its group. On the 2.x
// line that group is joined by the runtime's descendants down to, but not below,
// the terminal daemon, because each tool server there is in a group of its own
// (muster #770). On Linux it is /proc, the same measurement the memory limit
// compares against (the driver's memguard), so a reader sees growth toward
// exactly the number the stop is decided on. Elsewhere it cannot be measured and
// the field is absent.
//
// It is measured, not live: a driver reuses a figure a few seconds old rather
// than walk /proc on every request, so AsOf says when the figure was taken. A
// reader that sees Bytes stop moving can tell a session that stopped growing
// from a reader that stopped reading.
//
// # Absent means there is no process of the session's own to measure
//
// A parked or dead session has no runtime process, and a shared-mode driver
// serves every session from one process, so neither has a per-session figure —
// absent, never zero (§5.7). DriverCapabilities.ReportsMemory says whether the
// figure can ever arrive on a driver: true means it looks, so an absent one is
// "no process to measure"; false means it never will (a non-Linux host, or a
// driver that does not measure at all).
//
// It is deliberately NOT a material change (MateriallyDiffers): resident memory
// moves with every allocation, so a feed that fired on it would storm. A poller
// reads it off the state.
type ResidentMemory struct {
	// Bytes is the resident memory of the runtime's processes, in
	// bytes — the same figure the driver's memory limit compares against.
	Bytes int64 `json:"bytes"`
	// AsOf is when the runtime was measured, not when this state was
	// read.
	AsOf Timestamp `json:"asOf"`
	// Limit is the effective per-session bound in bytes (muster #541), the
	// figure a client compares Bytes against to see how close a session is.
	// Absent when no bound is in force.
	Limit int64 `json:"limit,omitempty"`
}
