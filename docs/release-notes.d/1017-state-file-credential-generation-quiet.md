- **Ordinary state-file writes on macOS no longer re-announce every session**
  (muster #1017, claude-code). A credential generation read from the runtime's
  state file moved whenever the runtime wrote that file, so each write fired
  `machine.account` and re-announced every session as `session.state`; a change
  of `credentialGeneration` alone now announces neither where the value came
  from a state file, and the field still travels on every event that does fire.
  Account folders follow the same rule by which file their value came from, and
  Linux sign-in-file behavior is unchanged. **What to do:** nothing; a client
  reading `credentialGeneration` off an event still sees the latest value.
