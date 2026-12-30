- **An opencode answer cut at the model's output limit now reads as a failed turn**
  (muster #1015, opencode). A turn whose newest assistant message ended with
  `finish: "length"` and no stored error left the session `idle` with no
  `state.lastTurn`, so a client took the cut answer for finished work; it now reads
  `{"outcome": "failed", "reason": "the answer was cut at the model's output limit",
  "retryable": false}` in the single-session read, in listings and in the session
  state event. `finish: "stop"` and `"tool-calls"` read as before, and an unknown
  `finish` is not treated as a failure. **What to do:** nothing; a client that checks
  `state.lastTurn` now sees the cut turn. The cut was measured on the 1.x line; on
  2.x the field is carried through the translation, but the cut has not been
  measured against a live 2.x server.
