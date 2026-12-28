- **The opencode model list is at most a day old** (muster #999, opencode). It was read once at start-up and
  at each create, often from the list compiled into the runtime or a catalog days old, so new models were
  missing and a create naming one could be refused. The service now refreshes it at start-up and every
  12 hours, from a short-lived server of its own, without restarting or prompting any session; a refresh
  that fails keeps the list. `muster doctor` warns, on row `runtime.opencode.models`, when the list is more
  than two days old. **What to do:** nothing. A 1.x session already running keeps the models it started with.
