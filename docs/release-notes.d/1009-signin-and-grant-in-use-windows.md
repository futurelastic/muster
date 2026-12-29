- **On Windows, a renewed sign-in is no longer lost or misread while another handle has the file**
  (muster #1009, opencode 1.x and `muster grant`). While a session's server was reading its sign-in
  file, the replacement could be refused, and the session kept the old token until the next renewal.
  A read of the stored grant made while it was being replaced could report it as unreadable. Reads and
  replacements of both files are now tried again for up to half a second. **What to do:** nothing.
