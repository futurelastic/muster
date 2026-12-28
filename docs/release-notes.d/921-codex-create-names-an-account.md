- **A `codex` create can name the account, and the session says which one it runs on** (muster #921). A create
  with `account` takes a signed-in home of that account and of no other: an unknown id is `account-unknown`, none
  free is `no-free-seat`, and no working sign-in is `sign-in-required`. It was refused `501` before. Every `codex`
  session and its closed record now carry `account`, the default one included, and each create writes the
  `bind-account` audit line. **What to do:** to choose, send an id from the runtime's account list; a create that
  names none behaves as before.
