# What is kept under a session name belongs to one run of it (#771)

A name is reused. The terminal driver keeps what it saw of a session in memory
and saves its status to disk, both keyed by name, so both must be matched to the
run by its **start time** before use. When neither was, a session ten seconds old
read as idle for 5 hours, with "carried from before this service restarted" and
no restart.

The rules new per-name state must follow:

- **A read path** calls `noteRunLocked` before it reads the memory; another run's
  observation is dropped there.
- **A path that reads by name alone** (the send gate, a restart note) compares
  the start time itself.
- **The saved record** is read through `persistedRecord(id, created)`, and
  written only from an observation whose start time is the record's. A listing
  filtered to other sessions still holds the old run's observation in memory.
- **"Carried across a restart"** needs both: this process has not read this
  run's screen, and the saved status is from before this process started. A
  rename made outside the service moves the record to the new name and leaves
  the memory behind, so the first condition alone is not enough.
- **A create's write** merges into the saved record only when that record is
  this run's (`createRun`, #843). A record with another start time, merged into,
  is replaced whole by the next listing, and the new session's facts go with it.
