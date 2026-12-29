- **`muster compat` checks that a candidate build still waits for the lock on its state file**
  (muster #1002, the terminal runtime). The service keeps the folder-trust answer of a new session
  by writing it under the runtime's own lock of that file (muster #981), and no check covered it.
  The new `must` check `F-STATELOCK` fails a build that saves while the lock is held, saves another
  file, or drops what was written under the lock. It spends no model turn and adds a few seconds to
  a run. **What to do:** nothing; a build that fails it can leave new sessions on the folder-trust
  dialog.
