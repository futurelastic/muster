package codex

import "maps"

// candidate is what `muster compat --codex` changes in a driver, so that the driver itself
// can be run on a build it does not run yet, against a model on this machine (muster #907).
// The driver's own checks are not among it: the account, the provider, the approval and
// sandbox settings and the proof of the guard are asked for as in the service.
//
// Only this package can set it, and nothing but the check does: no configuration, flag or
// create reaches it. nil, which is the service, changes nothing.
type candidate struct {
	// version is what the package and its server may say they are, "" for PinnedVersion.
	version string
	// settings changes the text of a seat's settings file.
	settings func(string) string
	// env is added to a server's environment, after everything else.
	env map[string]string
}

// runs is the one version the driver runs.
func (c *candidate) runs() string {
	if c == nil || c.version == "" {
		return PinnedVersion
	}
	return c.version
}

func (c *candidate) checkPackage(dir string) *PackageFault { return checkPackage(dir, c.runs()) }

func (c *candidate) settingsOf(text string) string {
	if c == nil || c.settings == nil {
		return text
	}
	return c.settings(text)
}

func (c *candidate) addEnv(env map[string]string) {
	if c != nil {
		maps.Copy(env, c.env)
	}
}
