//go:build !linux && !darwin

package main

// osPhysicalMemoryBytes reports no figure on a platform whose physical memory this
// service does not know how to read; the default memory bound is then left off and
// the startup note says why (muster #541).
func osPhysicalMemoryBytes() (int64, bool) { return 0, false }
