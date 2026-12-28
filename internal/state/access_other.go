//go:build !unix

package state

// Where there are no POSIX modes there are no owner bits to lose (muster #920):
// access is the directory's protected list, which nothing here rewrites.

// LostAccess reports nothing on this platform.
func LostAccess(string) []ModeRepair { return nil }

// RepairAccess changes nothing on this platform.
func RepairAccess(string) ([]ModeRepair, error) { return nil, nil }
