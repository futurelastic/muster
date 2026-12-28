- **A stopped tmux 3.6a server is no longer lost after an event stream is closed beside it** (muster #1001,
  terminal runtime). A stream started its control clients together; when the server had stopped before they
  attached, closing the stream could still make the server crash as it was resumed, taking every session with it.
  A stream now starts one only after the one before it has attached, so a subscription attaches its sessions one
  after another, and a stream closed while one has not attached ends the others only once it has; the new counter
  `stream.attach_held` counts a client that was not started. **What to do:** nothing.
