- **A session's screen is read again only when it changed, from two seconds after its last output** (muster #877).
  A listing, the event stream's included, served a screen from its last capture only after the session had printed
  nothing for two minutes; it now does after two seconds, so a machine reads far fewer screens between turns.
  `FLEET_CAPTURE_IDLE_AFTER` still sets the bound. **What to do:** nothing. Set it to `2m` for the earlier behaviour.
