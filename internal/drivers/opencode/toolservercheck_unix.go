//go:build unix

package opencode

import (
	"errors"
	"net"
	"syscall"
)

// Tool server check transport classifiers, split by platform because the
// operating system's error numbers differ (toolservercheck_windows.go).

// isDNSNotFound reports whether err is a name that does not exist.
func isDNSNotFound(err error) bool {
	var dns *net.DNSError
	return errors.As(err, &dns) && dns.IsNotFound
}

// isCannotConnect reports whether err is a refusal or no route to the host or
// network. A timeout is not this: it is judged before this is asked.
func isCannotConnect(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH)
}

// isConnectTimeout reports whether err is the operating system's own connect
// timeout (net.Error.Timeout covers most, this is the bare errno).
func isConnectTimeout(err error) bool {
	return errors.Is(err, syscall.ETIMEDOUT)
}
