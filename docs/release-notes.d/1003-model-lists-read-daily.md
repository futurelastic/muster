- **The Codex and Agent Client Protocol model lists are at most a day old** (muster #1003, codex and acp).
  On a service that ran for weeks they could be weeks old: nothing read them again unless a session was
  created or resumed. Each is now read again when it is half a day old, in the background, with no prompt,
  no spend and no session disturbed. A read that fails keeps the list, is logged once and is made again
  after an hour, so a list is older than a day only when the reads keep failing. An Agent Client Protocol
  runtime starts its agent for a moment each time it reads.
  **What to do:** nothing.
