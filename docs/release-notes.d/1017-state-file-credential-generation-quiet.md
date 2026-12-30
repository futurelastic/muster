- **Ordinary state-file writes on macOS no longer re-announce every session**
  (muster #1017, #1018, claude-code). A credential generation read from the
  runtime's state file moved whenever the runtime wrote that file, so each write
  fired `machine.account` and re-announced every session as `session.state`; a
  change of `credentialGeneration` alone now announces neither where the value
  came from a state file, and the field still travels on every event that does
  fire. Account folders follow the same rule by which file their value came
  from, and Linux sign-in-file behavior is unchanged. A credential file the
  operator names (`FLEET_CREDENTIAL_PATH`) is read as it is: the default
  configuration folder's sign-in file is a sign-in file on every platform
  (muster #1018), so a change there still announces, while any other named file
  is not treated as a sign-in file for announcements. **What to do:** nothing; a
  client reading `credentialGeneration` off an event still sees the latest
  value.
