- **Closing the event stream while the multiplexer server is stopped no longer loses its sessions on multiplexer
  3.6a** (muster #990, terminal runtime). A control client that had not yet attached was killed after two
  seconds, and a 3.6a server built from the release tarball could die when it resumed. Such a client is now
  left to leave by itself once the server runs, so it can outlive the service until then. **What to do:**
  nothing.
