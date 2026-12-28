# 985 — a command outside the service runs on the default account

Status: **accepted, built** (muster #985).

## Context

ADR 795 binds a create that names no account to the default one. A program that starts the runtime
itself (a scheduled job, a terminal, a chat bridge) goes through no create, so it stays on the
machine's original sign-in when a person names another default. A path or a variable written into each
such caller is a second copy of the choice, and goes stale at the next change. Only the service knows
where an account is stored.

## Decision

**`muster run-default [--state-dir=DIR] -- <command> [<argument>...]`** puts the command's environment
on the default account and then **replaces itself** with the command, so streams, signals, process id,
terminal and exit status need no code of ours in between. Before the command starts it exits `2` (bad
usage), `125` (refused), `126` (could not be started) or `127` (not found).

**The terminal runtime only.** Its account is a folder, selected by one variable. A Codex account is a
set of seats that the running driver hands to one holder at a time and writes down in its register; a
second process would have to write that register and give a seat back after a crash. There is no
`--runtime` flag; one can be added later without breaking anyone. Rejected too: guessing the runtime
from the command's name, which a wrapper can make anything.

**It reads the state directory and calls nothing**, so it works while the service is stopped, when
scheduled jobs still run. It creates nothing, writes nothing and does not take the directory's lock: a
state document is replaced by rename, so a reader sees one whole version. Rejected: refusing while the
service is stopped; asking the service first and reading the disk as a fallback, two paths that can
disagree; and a token for every caller.

**The service records where its accounts are**, in the `account-layout` state document, at each
start. A reader cannot work that out: the default folder follows variables of the service's own
environment. Without the document a wrong or empty state directory would read as "no default chosen"
and run on the original sign-in without a word, so a missing or empty document is a refusal. The cost
is that the service must have started once before the command works. Rejected: guessing the
conventional folder; asking each caller to repeat the service's variables.

**The same rules as a create** that names no account, shared in code: the record's default choice,
which accounts are held, the variables a bound session is denied, and when the machine's own sign-in
needs its folder named. No default chosen means the machine's own sign-in, and the credential
variables are **removed then too**: an inherited token or folder would not be that sign-in. A chosen
default that is gone, or a person's choice to have none, starts nothing. An account at its limit is
used. An account folder that no session was prepared on is refused: the runtime would keep its own
transcripts there, and the next create on that account would refuse the folder.

**Where a setting takes one path,** the caller's owner writes a two-line script (client-guide.md).
Rejected: a link whose name selects the command, which fails when the caller resolves the link,
depends on its `PATH` and has no place for a state directory; a new variable naming the command, which
such a program often cannot set; a subcommand that writes the script.

## Limits

- A remove does not see a command started this way, as it does not see a session the service did not
  start (ADR 796).
- `sessionEnv` entries are not applied. Where one hands a token to sessions that have no account, a
  create with no default and this command differ.
- A token or `apiKeyHelper` in the shared `settings.json`, and a variable that selects another
  provider, apply as they do to a session (ADR 795).
- One-time answers travel between account folders only while the service runs.
- **Not measured:** whether a program outside the service's context can use an account folder's
  sign-in on macOS, where it may be in the system's own store.
