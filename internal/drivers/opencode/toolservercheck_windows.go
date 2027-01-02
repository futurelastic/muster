//go:build windows

package opencode

import (
	"errors"
	"net"
	"syscall"
)

// Winsock's own error numbers: syscall.ECONNREFUSED and friends are values Go
// invents for portable code on Windows, never produced by the operating system
// (see cmd/muster/neterr_windows.go).
const (
	wsaeconnrefused syscall.Errno = 10061
	wsaehostunreach syscall.Errno = 10065
	wsaenetunreach  syscall.Errno = 10051
	wsaetimedout    syscall.Errno = 10060
)

// isDNSNotFound reports whether err is a name that does not exist.
func isDNSNotFound(err error) bool {
	var dns *net.DNSError
	return errors.As(err, &dns) && dns.IsNotFound
}

// isCannotConnect reports whether err is a refusal or no route to the host or
// network. A timeout is not this: it is judged before this is asked.
func isCannotConnect(err error) bool {
	return errors.Is(err, wsaeconnrefused) ||
		errors.Is(err, wsaehostunreach) ||
		errors.Is(err, wsaenetunreach) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH)
}

// isConnectTimeout reports whether err is the operating system's own connect
// timeout.
func isConnectTimeout(err error) bool {
	return errors.Is(err, wsaetimedout) || errors.Is(err, syscall.ETIMEDOUT)
}
