package tmux

import (
	fleet "github.com/futurelastic/muster"
)

// The write side of the credentials routes on the terminal runtime (muster
// #617). StartLogin and LoginStatus are in credlogin.go, and the revoking
// sign-out in credsignout.go (#628): the CLI's own subscription sign-in and
// sign-out are things this driver can run. The rest is not.
//
// # Why the key routes are unsupported
//
// A key is not how this runtime signs in: it runs Claude Code on a
// subscription, and the CLI stores that login itself (in the Keychain on
// macOS). Linking a provider key here would report a credential the sessions
// never actually use, which is worse than saying no.

// LinkKey implements driver.CredentialManager. The terminal runtime takes no
// provider API key through this service.
func (d *Driver) LinkKey(provider string, value []byte) (fleet.RuntimeCredential, error) {
	defer zeroBytes(value)
	return fleet.RuntimeCredential{}, d.errKeysUnsupported()
}

// UnlinkKey implements driver.CredentialManager.
func (d *Driver) UnlinkKey(provider string) (fleet.CredentialRemoval, error) {
	return fleet.CredentialRemoval{}, d.errKeysUnsupported()
}

// SignOut implements driver.CredentialManager. It runs nothing: signing this
// runtime out revokes the login at the provider, which this signature has no
// way to confirm. The route asks RevokeLogin instead.
func (d *Driver) SignOut(provider string) (fleet.CredentialRemoval, error) {
	if !d.canSignIn() {
		return fleet.CredentialRemoval{}, d.errUnsupportedSignIn()
	}
	return fleet.CredentialRemoval{}, d.errSignOutUnconfirmed()
}

// errKeysUnsupported is the refusal for the key routes on this runtime.
func (d *Driver) errKeysUnsupported() error {
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
		Message: "the terminal runtime runs Claude Code on a subscription and takes no provider API key through this service"}
}
