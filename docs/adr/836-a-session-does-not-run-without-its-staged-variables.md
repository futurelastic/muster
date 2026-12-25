# A session does not run without its staged variables (muster #836)

## Context

A session's variables reach it through a staged file that its login shell reads
and unlinks. The service withdraws that file 20 s after the session is made. A
shell slower than that found nothing and started the agent with none of them,
including the account folder, so the session ran on the machine's own account
while the account list still counted it under the folder it was asked for.

## Decision

- **The wrapper fails closed.** A staged file it was named and cannot take is a
  refusal: it prints why and exits with status 78, before the agent starts. This
  applies to every launch that stages one, a sign-in included.
- **Removing the file is the claim.** The wrapper unlinks it from a descriptor
  already open, then applies it. Only one of the wrapper and the service's
  withdrawal can remove it, so the service knows from its own removal that the
  session will not start, and says so on the session's environment read.
- **One variable that cannot be set is the same refusal.** A name the shell
  holds read-only itself (bash: `UID`, `EUID`, `PPID` and others), or one a
  startup file made so, leaves the agent on the machine's own value. A client
  that copies a whole environment into `env` is therefore refused. Each name is
  tried in a subshell before it is set, because in zsh, dash and ash the failed
  set itself ends or strands the shell.
- **A refusal replaces the shell** (`exec`) instead of asking it to `exit`. The
  wrapper runs in an interactive shell after the startup files, and such a shell
  may decline `exit` while it has jobs, or an EXIT trap may change the status.
  Measured before the change: zsh with a background job ended 0, bash with
  `checkjobs` and dash and ash with a stopped job went on to start the agent.
- **A sign-in needs more than status 0.** The wrapper writes a record just before
  it starts the program; a sign-in with no record is `failed`, so a startup file
  that ends the shell with 0 cannot be read as an approval.
- **The 20 s window is unchanged.**

## Rejected

- **Name the account folder on the create command**, as #794 does for a sign-in.
  Once the wrapper refuses, that command is never reached, and the other
  variables would still be missing.
- **Keep the file until the session reads it or ends.** A slow shell would then
  start properly instead of being refused, but a file of values would live for as
  long as a shell hangs. Worth revisiting if machines are seen ending sessions
  with status 78.
- **Block the create until the file is read.** A create would then take as long
  as the slowest startup file, to report something that is read back afterwards.
- **Run the wrapper in a shell that reads no startup files.** It would end these
  cases at the root, and the agent would lose the environment the login shell is
  there to give it.

## Consequences

- A machine whose shell startup takes more than 20 s can no longer create a
  session that stages variables, or add an account: it fails and says why. Before,
  it appeared to work.
- An account add on such a machine used to succeed, with the folder named on the
  command (#794). It now answers `failed`. The folder stays on the command as a
  second guard.
- The create has already answered `201` when the refusal happens.
- A variable that cannot be set is told by the exit status and the pane only.
- Names beginning `fleet_env_` are the wrapper's own, and are refused from a
  caller and from the operator's `sessionEnv`.
- Still outside the wrapper's reach: a startup file that ends or replaces the
  shell before the wrapper runs (the session ends or stays in that other program,
  and the file is withdrawn and reported), and one that redefines the shell's own
  words the wrapper is written in, such as `export`.
