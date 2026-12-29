- **A send that a close stopped before it was written is always answered the
  same way** (muster #1012, opencode). Depending on timing it was answered
  `unreachable` (nothing sent) or "no such session". It is now always the
  retryable `unreachable`, with no `reason`. **What to do:** nothing.
