package filelock

import (
	"errors"
	"os"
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
	if there, err := second.InPlace(); err == nil || there {
		t.Errorf("a released lock is in place: %v, %v", there, err)
	}
	var none *Guard
	if none.Release() != nil || none.Path() != "" {
		t.Error("a nil Guard is not safe")
	}
}

// TestInPlace: a lock on a file whose name is gone, or is another file's by now, says so.
func TestInPlace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	path := filepath.Join(dir, "x.lock")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	g, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Release()
	if there, err := g.InPlace(); err != nil || !there {
		t.Errorf("a lock just taken: %v, %v", there, err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Skip("this system does not move a file that is open: ", err)
	}
	if there, err := g.InPlace(); err != nil || there {
		t.Errorf("with its name gone: %v, %v", there, err)
	}
	other, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	if there, err := g.InPlace(); err != nil || there {
		t.Errorf("with its name another file's: %v, %v", there, err)
	}
}
