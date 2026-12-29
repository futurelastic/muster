- **A model that takes no reasoning effort is an empty list again, not `null`** (muster #1000, opencode).
  `GET /v1/runtimes` sent `null` in `models.efforts` for such a model, where the API promises an empty list,
  so a client reading a list of strings failed on it. It is `[]` after a fresh read, after a restart and
  from a peer, including for a list an earlier build stored. **What to do:** nothing.
