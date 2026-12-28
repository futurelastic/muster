//go:build !linux && !darwin

package main

// execOnDefault refuses: the accounts it reads are the terminal runtime's, and
// this platform has no terminal driver.
func execOnDefault(string, []string) (code int, reason string) {
	return runRefused, "this platform has no terminal runtime, so there is no default account to run on"
}
