# A report kept under a session name is believed only for the session started under it (#838)

The terminal driver keeps how a session is confined in a file under a hash of
its name. A confined session that ended by itself left the file behind, and a
shell opened by hand under the same name was listed as confined, also after a
restart, for as long as it lived.

The start time cannot settle it the way it does for saved status (#771): the
report is written before the session exists. What does is the **start command**
of the session's pane, which names the private directory (`TMPDIR`, the profile
path). The call that makes the session sets it, so there is no second write that
can fail, it stays through a rename and a restart, and sessions already running
carry it.

Since #755 a directory is not looked up by name at all: the start command says
which one is the session's. The rules for that are in the #755 entry here.
