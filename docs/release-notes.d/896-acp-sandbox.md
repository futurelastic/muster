- **An Agent Client Protocol session can run inside the service's sandbox** (muster #896, `acp`
  runtimes, Linux and macOS). A create with `sandbox` was refused `unsupported`; it now starts the agent
  inside it, at every start of the agent, and `state.sandbox` says so. On Linux `network` can only be
  `open`: the agent calls its own server over loopback, so `closed` is refused `unsupported` with the
  reason. A build without this leaves a sandboxed session's record alone, so going back a version never
  starts its agent unconfined. **What to do:** a `createPolicy` rule that gives a sandbox now applies to
  these runtimes where it was refused before; on Linux it must not require a closed network for them.
