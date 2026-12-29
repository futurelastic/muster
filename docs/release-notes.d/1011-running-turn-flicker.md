- **A running Claude Code session no longer flickers to `unknown` or `idle`**
  (muster #1011, claude-code). While a tool ran, one frame of the spinner was
  passed over because its verb flashes another colour, and while the reply
  streamed the runtime draws no status line at all. Both now read `working`; for
  the second the evidence is `the mode indicator offers to interrupt the turn`.
  **What to do:** nothing.
