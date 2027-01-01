package main

// checkSleepPolicy is the sleep.policy row (muster #1026; docs/adr/engine-sleep.md,
// decision 8): the operator's machine-wide sleep bounds, in words.
//
// It is a `pass` that states what the machine will accept, not a measurement:
// the object is validated when the file loads (validateConfigExtras calls
// SleepPolicy.Validate), so a bad one has already failed in the config.load row
// and never reaches here. There is no row when the `sleep` key is absent, so an
// unconfigured machine's report is unchanged — the shipped behaviour is each
// runtime's own default, which is not a policy the operator set.
//
// A machine-wide object is read once at startup, so the detail says the change
// needs a restart: a reload reports `sleep` as restart-only, the same as the
// other one-shot settings.
func checkSleepPolicy(cfg *fileConfig) (doctorRow, bool) {
	if cfg == nil || cfg.Sleep == nil {
		return doctorRow{}, false
	}
	pol := cfg.sleepPolicy()
	return doctorRow{
		ID:      "sleep.policy",
		Status:  statusPass,
		Refs:    []int{1026},
		Summary: pol.Describe() + " (set in the config file; `sleep` needs a restart to change)",
		Detail: "A create that names `sleepAfter` is held to these bounds, and the sleep route judges the same way. " +
			"Remove the `sleep` key to go back to each runtime's own default and restart.",
	}, true
}
