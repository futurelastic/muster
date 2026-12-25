# 793: plan figures and usage limits follow the account a session runs on

## Context

With one configuration folder per account (ADR 790), a session on a second account reported its own
figures, and the service filed them under the first account's address: the relay was always given
the machine's own account file. The figures were then dropped on read, because only sessions with no
credential of their own were used, so one account was shown.

## Decision

- **The relay reads the account file of the folder its session runs on.** An account folder's state
  file for a session on one; the machine's own otherwise.
- **A figure counts for an account when its session ran on that account's own sign-in** and it is
  stamped with the address that sign-in names now, or with none. A session handed a token, with or
  without a folder, speaks for no account.
- **The account list carries `planLimits`**, the same value a credentials row does. The credentials
  view includes the account folders' accounts, grouped by address as before.
- **Usage limits need no new record.** A block is already kept and saved per credential, and a
  folder's credential name covers its path.

## Alternatives rejected

- **Trust the folder and ignore the stamp.** A sign-in changed to another person inside one folder
  would file the old person's figures under the new one.
- **File a wrongly stamped figure under the folder anyway.** The stamp is what says whose figure it
  is; a figure that may be another account's is shown nowhere instead.
- **Only the account list, leaving the credentials view as it was.** A client that reads plan figures
  there would still see one account only.

## Limits

- A session started on an account folder before this change keeps its old status line command and
  shows no figures until it ends.
- In the credentials view an address a folder was signed in to earlier has no row: only the
  machine's own sign-in keeps one per past address.
- Figures live with the session that reported them and go when it does, as before.
- A session's `credentialGeneration` was still read from the machine's own store, on every account.
  muster #833 changed that: a session on an account folder reports that folder's sign-in, read from
  the files a refused account is measured by (ADR 792), and nothing when the folder has none. A
  folder that is signed out answers absent, not the fixed time the refused block uses. Outside
  Linux the folder's state file is one of those files, and it also changes without a sign-in.
