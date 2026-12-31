- **A session can be given a sleep time** (muster #1026, every runtime that can stop
  and start its own engine). A create may name `sleepAfter` — a duration like
  `"30m"` or `"never"` — and a running session's value can be changed with
  `POST /v1/machines/{machine}/sessions/{id}/sleep`, so an idle session's engine
  stops and starts again on the next message instead of holding a process open
  forever. A session reports the value it is held to as `sleepAfter`, and its
  engine state as `state.engine.status` (`awake`/`waking`/`asleep`); a read never
  wakes a sleeping session. A runtime that cannot sleep answers
  `501 sleep-unsupported` for a create that asks and for every sleep-route call,
  `never` included; `never` is still accepted on such a runtime, and a create
  that names no value is left to the runtime's own default. An operator bounds
  the values with one config key, `sleep` (`{"default","shortest","longest"}`),
  validated at startup and shown by `muster doctor` as the `sleep.policy` row;
  a value outside the bounds is refused `400 sleep-out-of-bounds`, the message
  naming both. **No runtime actually sleeps yet**: this lands the contract, the
  config and the route, and every runtime shipped with this release declares
  `sleep` false, so the route answers `501` everywhere until a runtime is taught
  to stop and start its engine (opencode is #1033, more runtimes are #1029). The
  awake limit (#1031) is not in this release. **What to do:** nothing is required
  — with no `sleep` key every create behaves as before and each runtime keeps its
  own default. To use it, add the `sleep` key to the config file and restart, or
  name `sleepAfter` on a create. **Before adding the `sleep` key, every binary
  that reads that config file must be at this release or later**: an older build
  refuses the unknown key at startup. An older build also ignores `sleepNever` in
  a session record, so a session created here with `sleepAfter: "never"` is not
  exempt from opencode's idle stop until that build is upgraded (#1033).
