# A kill names what was checked, on that server only

`kill-session -t <name>` is not a kill of the session called `<name>`. Once no
session has the name exactly, the multiplexer takes it as a **prefix**, and ends
`<name>-2` if that is the only one left (#863). A listing before the kill does not
help: the session can end, and another take its name, between the two (#856).

The rules for a kill (`killCorroborated`):

- **The session a listing checked is killed by its id** (`#{session_id}`, `$3`),
  which the listing carries. No later session of that server has it.
- **A kill by name pins it** (`exactSession`, `=name`), where there is no id to
  name: a scratch session the service made itself.
- **Send it to the row's own server only** (`pinnedToServer`). A target the
  service's own server does not have is otherwise asked of the default server
  (`installServerRoute`), where the same id, or the same name, is someone else's
  session.
- **A server that is started again counts its ids from the start.** A close
  that reads the start commands before its kill sees that as another name or
  start time. A close that makes no such read, or whose read failed, rests on
  the id alone.
