package filelock

import (
	"errors"
	"path/filepath"
	"testing"
)

// TestAcquire: one holder at a time, told apart from any other failure, and the
// lock is free again as soon as it is given up.
func TestAcquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	first, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if first.Path() != filepath.Dir(path) {
		t.Errorf("Path = %s", first.Path())
	}
	if _, err := Acquire(path); !errors.Is(err, ErrHeld) {
		t.Fatalf("a second holder = %v, want ErrHeld", err)
	}
	if err := errors.Join(first.Release(), first.Release()); err != nil {
		t.Fatal(err)
	}
	second, err := Acquire(path)
	if err != nil {
		t.Fatalf("after Release: %v", err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(filepath.Join(t.TempDir(), "missing", "x.lock")); err == nil || errors.Is(err, ErrHeld) {
		t.Fatalf("a folder that is not there = %v, want an error that is not ErrHeld", err)
	}
	var none *Guard
	if none.Release() != nil || none.Path() != "" {
		t.Error("a nil Guard is not safe")
	}
}
