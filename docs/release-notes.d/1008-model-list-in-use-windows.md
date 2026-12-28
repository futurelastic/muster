- **On Windows, reading or storing the model list no longer fails while another handle has the file**
  (muster #1008, opencode). A read made while the list was being replaced failed, so `muster doctor`
  could report the list as unreadable and a service starting then came up without it; a write made
  while something was reading the list was refused and logged. Both are now tried again for up to half
  a second. **What to do:** nothing.
