//go:build !windows

package privfs

import "os"

// Elsewhere an open file can be replaced and a replaced one opened; see
// inuse.go.

// Open is os.Open.
func Open(path string) (*os.File, error) { return os.Open(path) }

// Replace is os.Rename.
func Replace(from, to string) error { return os.Rename(from, to) }
