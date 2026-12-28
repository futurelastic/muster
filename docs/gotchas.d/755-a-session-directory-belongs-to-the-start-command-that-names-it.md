# A session's directory belongs to the start command that names it

A name is changed by a rename and reused after a session ends, so it cannot say
which files are whose. Every directory the terminal driver kept was named by a
hash of the name, and a renamed session lost all of them while it ran (#755).

Moving them is not an answer: the running agent holds the old absolute paths. The
command a session was **started with** holds them too, stays through a rename and
a restart, and is there for sessions that were already running. So it is the key
(`sessiondirs.go`).

The rules a new per-session directory must follow:

- **Name it in the start command.** A directory no start command names is swept.
  `<root>/<id>` as a path in an argument or a variable is enough, and its root
  goes in `dirRoots`.
- **One id per create** (`claimDirID`): the name's hash when nothing is there,
  random otherwise. Never remove or rebuild what is found under a name.
- **Read every pane** of the session, on its own server.
- **Match the directory's own name**, not the whole path: the multiplexer quotes
  and escapes the command it gives back.
- **Hold the id for as long as the directory has no name of its own**: a create
  from before it writes the directory until it returns, since nothing names it
  yet.
- **Remove only on a complete answer.** Every server read, every row ending in
  its mark, every listed session in it. A close reads **before** the kill:
  afterwards the command is gone, and the name may already be another create's.
  The read can show that already, and then the close is refused (#856).
- **Whoever removes holds the id** until the removal is done (`holdDirLocked`).
  A sweep and a close both run the multiplexer between deciding and removing.
  Without the hold the directory goes, the id reads as free, a create takes it,
  and the second removal takes the new session's files. A party that finds an id
  held leaves it. The sweep holds from before it asks what names the id. A close
  holds only after its read, and removes nothing unless its kill then ends the
  very session it read, by the multiplexer's id for it: that session named the
  directories until then.
- **A start that got no answer is named by nothing yet.** The hooks' directory
  (muster #749) is held back from the sweep while its create's key is pending and
  no hook has run there (`awaitedStartDirs`).
- **An id comes back** once its directories are gone. Whatever outlives a
  directory and points at it needs a token of its own (the hooks' `run` file).
- **Remove through `removeSessionDir`.** A directory holding something the service
  has yet to read is marked over and kept.

## "Names it" and "runs under it" are two questions

A start command also carries the working directory, and a confined agent makes
working directories inside its own private temporary directory.

- **Names it** (`all`) is loose on purpose: any mention keeps the directory.
- **Runs under it** (`confined`) must be exact, because it is what a listing
  reports: the command names the directory's policy file, ending an argument. A
  path below the directory, the temporary directory included, is not enough.

A new kind of directory that says anything about its session needs its own exact
test of the second kind; reading `all` for it reports another session's facts.

**A `sandbox` in a listing is a report, not a permission.** It is read from a
start command and a file, and says what a session was started under. Nothing may
allow a thing because a session is listed with one.

A report in a shared directory also has to be older than the session it
describes. Under a build that named directories by session name, a create wrote
over the report of a renamed session whose old name it took. A report written
into a directory of its own is marked so (`ownDirectory`) and is not dated
against the start: a clock set back during the create would hide it for good
(#856).

A pane closed with another window left open takes its start command with it, and
the directories are swept with it.
