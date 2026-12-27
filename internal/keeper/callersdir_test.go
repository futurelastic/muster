//go:build !windows

package keeper

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func cleared(t *testing.T, dir string) bool {
	t.Helper()
	ok, err := Cleared(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// A keeper that starts when its directory was judged and removed starts nothing and
// makes nothing, at whatever point of that it comes.
func TestReapStartsNothingInAFolderThatWent(t *testing.T) {
	needSockets(t)
	for name, own := range map[string]func(*StartOptions){
		"a keeper that reaps":        func(opt *StartOptions) { opt.Reap = true },
		"the folder is the caller's": func(opt *StartOptions) { opt.CallersDir = true },
	} {
		if name == "a keeper that reaps" && !canReap {
			continue
		}
		t.Run(name, func(t *testing.T) { startsNothingInAFolderThatWent(t, own) })
	}
}

func startsNothingInAFolderThatWent(t *testing.T, own func(*StartOptions)) {
	late := func(t *testing.T, dir, exe string, want error) {
		t.Helper()
		touched := filepath.Join(tempDir(t), "touched")
		opt := keeperOptions(t, dir, "touch", Config{}, "TOUCH="+touched)
		opt.Exe = exe
		own(&opt)
		_, err := Start(opt)
		if err == nil {
			_ = Stop(dir)
		}
		if !errors.Is(err, want) {
			t.Errorf("Start = %v, want %v", err, want)
		}
		if exists(touched) {
			t.Error("the agent ran")
		}
	}
	gone := func(t *testing.T, dir string) {
		t.Helper()
		if exists(dir) {
			t.Error("there is a folder again")
		}
	}
	t.Run("it is held, then gone", func(t *testing.T) {
		dir := filepath.Join(tempDir(t), "keeper")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		held, err := Hold(dir, testSocket(t), "")
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()
		if !cleared(t, dir) {
			t.Error("a directory where nothing ran is not clear")
		}
		late(t, dir, "", ErrHeld)
		if err := held.Retire(); err != nil {
			t.Fatal(err)
		}
		late(t, dir, "", ErrStart)
		gone(t, dir)
		if !exists(dir + retiredSuffix) {
			t.Error("what was in it is not beside it")
		}
	})
	t.Run("it goes while the lock is taken", func(t *testing.T) {
		exe := filepath.Join(tempDir(t), "keeper"+losesFolder)
		if err := os.Symlink(testExe(t), exe); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(tempDir(t), "keeper")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		late(t, dir, exe, ErrStart)
		gone(t, dir)
	})
	t.Run("the keeper that settles a dead one", func(t *testing.T) {
		dir := filepath.Join(tempDir(t), "keeper")
		opt := keeperOptions(t, dir, "touch", Config{})
		opt.settles = true
		if _, err := Start(opt); !errors.Is(err, ErrStart) {
			t.Errorf("Start = %v", err)
		}
		gone(t, dir)
	})
}
