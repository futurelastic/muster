- **The machine's `credentialGeneration` now moves on a sign-in, not on ordinary use, where the sign-in is kept in a
  file** (muster #853, terminal runtime). On Linux it was the time of the runtime's state file, which is rewritten all
  the time, so `machine.account` fired and sessions read older than the sign-in in force with no new sign-in. It is now
  the sign-in file's time, and absent where there is no such file (a machine signed in by an environment token). A
  refused block on the machine's own sign-in likewise no longer ends on a state write. Elsewhere nothing changes.
  **What to do:** treat an absent value as "cannot tell"; off Linux, do not read a move as proof of a sign-in.
