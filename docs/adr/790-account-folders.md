# 790: an account folder shares everything but the sign-in

## Context

A second account for the terminal runtime is a second configuration folder
(`CLAUDE_CONFIG_DIR`). An empty one starts a session that asks every first-run question again, has
none of the user's configuration, and writes its transcript and per-process record where the service
and the programs that attach to a session by process id do not look.

## Decision

The service keeps account folders under its state directory, one level deep, and prepares one before
a session starts on it.

- **Linked to the default folder:** transcripts, per-process records, and the user's configuration.
  Per-process records are linked because a delivery module finds a session through the default
  folder's records; without the link its lane never comes up. It also means nothing in the service
  has to know which folder a process id belongs to.
- **Never linked or copied:** the sign-in.
- **Copied once:** the state file, without identity and account-scoped caches. It is never
  overwritten, because the runtime writes it.
- **Answers are carried afterwards, adding only,** in both directions, at each create and on an
  interval. Only values a person gives once are carried; identity, caches and counters stay put. Two
  folders that answered one question differently pass on neither answer. The browser-tools question
  is the exception (muster #887): the default folder's answer is carried to the folders that have
  none, whatever another folder answered, because the person answered it on the machine's own
  sign-in. Where the default folder has none, the folders must agree.
- **Tool servers come from the default state file only.**
- **A confined session is kept out.** What a folder holds decides what the next session on it may do,
  and through the answers what every account may. So a sandbox may read its own folder and the shared
  entries, never writes any account folder, and does not follow a link out of one. A state file is
  read only when it is a plain file.
- **A default grant that would take the state directory in leaves all of it out** (the agent installed
  above it, say). Only directories beside the way down are listed: the service's own temporary files
  come and go there, and a grant of a file that has gone stops the session on Linux. What a session
  needs in the state directory is granted by name.
- **One lock with the trust seeder** for the default state file, and a last check just before the
  rename.

A `CLAUDE_CONFIG_DIR` outside the account root keeps its old behaviour.

## Alternatives rejected

- **Link the whole state file.** It holds the identity, so both sessions would present one account.
- **Resolve each session's folder from its process id.** More code in every read path, and programs
  outside the service would still read the default folder only.
- **Prepare any `CLAUDE_CONFIG_DIR`.** The service would write links into folders it does not own.
- **Copy the configuration instead of linking it.** It drifts the first time a person edits either.
- **Refuse a session whose default grants take the account root in.** An agent installed above the
  state directory would then never start confined.
- **Leave out the account root only.** The rest of the state directory would be listed file by file,
  and any of those may be gone by the launch.

## Limits

- Removing an answer or a tool server under one account does not remove it under the others.
- A sandboxed session cannot renew its token, as on the default account.
- The service reads and writes each state file under the runtime's own lock of it (muster #981,
  read off build 2.1.358, not a documented contract). A writer that takes no lock can still lose a
  write it makes between the service's last check and its rename.
- A session without a sandbox has the service user's full access, account folders included.
- Verified on Linux. On macOS, where the sign-in is stored and whether the profile is enough have
  not been measured here.
