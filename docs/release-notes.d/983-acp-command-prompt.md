- **A person's own create now delivers a first prompt that is a command on `acp` sessions too** (muster #983). The
  create was refused `invalid` for every caller, although `input` took the same text from a person. It is now
  delivered as typed where the service finds the create to be a person's own turn, by the same rules as `input`.
  Without that it is refused as before. **What to do:** note that a client holding `human-relay` has its create's
  `/` prompt run as a command.
