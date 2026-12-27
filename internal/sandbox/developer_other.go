//go:build !darwin

package sandbox

// HostDeveloperToolchain names nothing here: only macOS has a shim that loads its
// toolchain from a chosen directory.
func HostDeveloperToolchain() (selected, clt string) { return "", "" }
