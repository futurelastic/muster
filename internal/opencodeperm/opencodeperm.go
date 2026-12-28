// Package opencodeperm holds what a pre-approved session of the opencode
// runtime is configured to allow. Two drivers write that configuration, one
// over the runtime's HTTP server and one over its Agent Client Protocol mode,
// and both start from this one list, so what is measured for one cannot be
// missing from the other (muster #976).
package opencodeperm

// PreApproved is the permission entries of a pre-approved session: what the
// runtime asks about by default, allowed. A call builds a new map, so a driver
// adds its own entries to what it gets. The directories outside the working
// directory are not here: each driver writes that rule from what confines its
// session.
//
// Three tool families are allowed whole. `read` is not: the runtime already
// allows a read and asks only for a file named `*.env` or `*.env.*`, one in the
// working directory included, so only those two patterns are answered (muster
// #882). The narrow shape is also what survives a project's own `read` rules on
// the 1.x line: the runtime merges its map with this one, where a plain "allow"
// would be replaced by it and the ask would return. A deny the project or an
// agent writes still wins.
//
// `doom_loop` is what the 1.x line asks when one model answer holds the same
// call three times over (muster #966, measured on 1.19.6). It is allowed, not
// denied: a deny ends the whole turn as failed and the model is never given the
// error. The question only ever covered the calls of one answer: the same call
// repeated answer after answer runs without it.
func PreApproved() map[string]any {
	return map[string]any{
		"edit":      "allow",
		"bash":      "allow",
		"webfetch":  "allow",
		"read":      map[string]string{"*.env": "allow", "*.env.*": "allow"},
		"doom_loop": "allow",
	}
}
