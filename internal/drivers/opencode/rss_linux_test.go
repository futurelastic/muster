//go:build linux

package opencode

import (
	"syscall"
	"testing"
)

func TestGroupRSSCountsTheProcessGroup(t *testing.T) {
	got, ok := groupRSS(syscall.Getpgrp())
	if !ok || got <= 0 {
		t.Fatalf("groupRSS(own group) = %d, %v; want a positive figure", got, ok)
	}
	if got, ok := groupRSS(1 << 30); ok || got != 0 {
		t.Errorf("groupRSS(no such group) = %d, %v; want nothing", got, ok)
	}
}
