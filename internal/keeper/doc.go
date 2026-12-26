// Package keeper owns an agent's standard input and output so that a turn
// survives a restart of the service that started it (muster #890).
//
// # Why it exists
//
// A driver that holds an agent's pipes itself ends every running turn when the
// service restarts, because the pipes die with the process that holds them, and
// it would be written a second time as a supervisor. The keeper is one small
// process per agent server: it starts the agent, holds its standard input and
// output, and writes every line in both directions to a journal before
// forwarding it. The service can attach, detach and attach again; the turn goes
// on.
//
// # What it knows, and what it does not
//
// It knows line boundaries, bytes, a journal and a socket. It parses no part of
// any agent protocol — not JSON-RPC, not a method name, not an id — and it
// imports no driver. Both agents it serves (the Agent Client Protocol one and
// the Codex one) speak JSON-RPC, one message a line, on standard input and
// output, so a line is opaque bytes here. Where something needs protocol
// knowledge — which values in a line are secret — the driver supplies the
// recorded form of the line and a list of masks; the keeper only compares bytes.
//
// # The frozen surface
//
// A keeper outlives updates of its own binary: a build meets keepers and files
// an earlier or later build made. The wire protocol, the lock file, the socket
// path rule, run.json and the journal format are therefore frozen, and ADR 890
// is their specification. Later versions add; they never rename or repurpose.
//
// Standard library only.
package keeper
