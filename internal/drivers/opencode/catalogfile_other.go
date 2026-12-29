//go:build !windows

package opencode

import "os"

// Elsewhere an open file can be replaced and a replaced one opened; see
// catalogfile_windows.go.

func openCatalogFile(path string) (*os.File, error) { return os.Open(path) }

func replaceCatalogFile(from, to string) error { return os.Rename(from, to) }
