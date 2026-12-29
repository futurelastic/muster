- **On Windows, a renewed sign-in is no longer lost or misread while another handle has the file**
  (muster #1009, opencode 1.x and `muster grant`). A session whose server was reading its sign-in file
  could refuse the replacement, so it kept the old token until the next renewal; and a read of the
  stored grant made while it was being replaced could report it as unreadable. Both sides are now
  tried again for up to half a second. **What to do:** nothing.
