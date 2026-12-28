// Package acpprobe runs the live suite's sandbox probe against a session of the
// Agent Client Protocol runtime with the real agent (muster #896).
//
// The probe is the suite's own: its script (kit.ProbeScript), started by the agent
// as a local tool server of the session, so that it runs inside the confined
// process tree with no model turn, and its oracle (kit.Judge), which compares each
// confined column with an unconfined control. Beside it a second script tries to
// change the session's guard and journal and the keeper's socket.
//
// It needs the agent installed, and runs only when asked:
//
//	FLEET_OPENCODE_INTEGRATION=1 MUSTER_SANDBOX_REQUIRE=1 go test ./e2e/live/internal/acpprobe -v
//
// MUSTER_SANDBOX_REQUIRE=1 turns a host without a sandbox into a failure.
package acpprobe
