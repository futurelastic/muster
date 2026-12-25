//go:build !windows

package nextturn

// A sandboxed session may write its spool's box. Nothing it puts there may
// reach another directory, keep the service waiting, or grow what it reads.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// within fails the test when f does not return.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

func put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSpool_APipeInTheBoxKeepsNobodyWaiting(t *testing.T) {
	r := newRig(t)
	for _, name := range []string{waitDir, takenDir, doneDir} {
		if err := syscall.Mkfifo(filepath.Join(r.s.Dir, name, fileName(1, "p")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(r.s.Dir, readyName), 0o600); err != nil {
		t.Fatal(err)
	}
	within(t, "a look into the spool", func() {
		if r.s.Ready() || r.s.Waiting() != 0 || len(r.s.Claimed()) != 0 || len(r.s.Results()) != 0 {
			t.Error("a pipe was taken for what it stands in")
		}
		r.s.Take(now, Taken{}, nil)
		r.s.Withdraw("p")
		r.s.Forget("p")
	})
	pipe := filepath.Join(t.TempDir(), "transcript")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	r.stage(1, "a", "x")
	r.stop()
	within(t, "a look into a transcript that is a pipe", func() { r.s.Confirm(pipe) })
}

func TestSpool_ALinkDoesNotLeadToAnotherSessionsMessages(t *testing.T) {
	theirs := newRig(t)
	theirs.stage(1, "secret", "[from: a]\nfor them alone")

	for _, linked := range []string{waitDir, boxName} {
		mine := newRig(t)
		if err := os.RemoveAll(filepath.Join(mine.s.Dir, linked)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(theirs.s.Dir, linked), filepath.Join(mine.s.Dir, linked)); err != nil {
			t.Fatal(err)
		}
		if got := mine.s.Take(now, Taken{}, nil); len(got) != 0 {
			t.Fatalf("%s linked: took %+v", linked, got)
		}
		if mine.s.Withdraw("secret") {
			t.Fatalf("%s linked: a folder that is not there read as never written", linked)
		}
		mine.s.Forget("secret")
	}
	// A link to one file is not a message either.
	mine := newRig(t)
	name := fileName(1, "secret")
	if err := os.Symlink(filepath.Join(theirs.s.Dir, waitDir, name), filepath.Join(mine.s.Dir, waitDir, name)); err != nil {
		t.Fatal(err)
	}
	if got := mine.s.Take(now, Taken{}, nil); len(got) != 0 {
		t.Fatalf("a linked file was taken: %+v", got)
	}
	if theirs.s.Waiting() != 1 {
		t.Fatal("their message is gone")
	}
}

func TestSpool_WhatIsReadIsBounded(t *testing.T) {
	r := newRig(t)
	put(t, filepath.Join(r.s.Dir, waitDir, fileName(1, "huge")),
		`{"id":"huge","text":"`+strings.Repeat("a", maxMessageBytes)+`"}`)
	if got := r.s.Take(now, Taken{}, nil); len(got) != 0 {
		t.Fatal("a file over the bound was read")
	}
	// Also one whose first part alone would read as a message.
	put(t, filepath.Join(r.s.Dir, waitDir, fileName(2, "padded")),
		`{"id":"padded","text":"x"}`+strings.Repeat(" ", maxMessageBytes))
	if got := r.s.Take(now, Taken{}, nil); len(got) != 0 {
		t.Fatal("part of a file over the bound was read")
	}
	put(t, filepath.Join(r.s.Dir, doneDir, fileName(1, "made")),
		`{"id":"made","outcome":"submitted","reason":"not one of ours"}`)
	put(t, filepath.Join(r.s.Dir, doneDir, fileName(2, "long")),
		`{"id":"long","outcome":"unknown","reason":"`+strings.Repeat("b", 4000)+`"}`)
	got := r.s.Results()
	if len(got) != 1 || got[0].ID != "long" || got[0].Outcome != fleet.OutcomeUnknown || len(got[0].Reason) != maxReasonRunes {
		t.Fatalf("results = %+v", got)
	}
	// Too many to search is not "nothing there".
	for i := range maxEntries + 1 {
		put(t, filepath.Join(r.s.Dir, waitDir, "n"+strconv.Itoa(i)), "")
	}
	if r.s.Withdraw("absent") {
		t.Fatal("a folder too crowded to search read as never written")
	}
}
