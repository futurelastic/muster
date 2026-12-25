package service

// muster #750: the count and the occurrence it opens, without the send path.

import (
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// An occurrence closes an hour after the last message it stopped, computed when
// the state is read, so no timer is needed.
func TestTurnLimit_AnOccurrenceEndsAnHourAfterTheLastStop(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newTurnLimitStore()
	s.perHour = 3
	s.now = func() time.Time { return now }

	for _, id := range []string{"m1", "m2", "m3"} {
		if _, ok := s.reserve("fake", "a", id); !ok {
			t.Fatalf("%s was refused", id)
		}
	}
	if !s.noteStopped("fake", "a") {
		t.Fatal("the first stopped message did not open an occurrence")
	}
	stoppedAt := now
	if _, ok := s.snapshot("fake", "a", 1); !ok {
		t.Fatal("no occurrence right after the first stop")
	}

	now = stoppedAt.Add(turnLimitWindow - time.Second)
	if _, ok := s.snapshot("fake", "a", 1); !ok {
		t.Fatal("the occurrence closed before an hour had passed")
	}

	now = stoppedAt.Add(turnLimitWindow + time.Second)
	if _, ok := s.snapshot("fake", "a", 1); ok {
		t.Fatal("the occurrence was still open more than an hour after its last stop")
	}
	// The record that held nothing but that occurrence is gone; a new stop
	// opens a new one rather than joining the closed one.
	if !s.noteStopped("fake", "a") {
		t.Fatal("a stop after the old occurrence expired did not open a new occurrence")
	}
}

// The count belongs to the session, not to the name it answers to or the
// credential it holds: a rename follows it, and a paced relaunch leaves it where
// the new credential adopts it.
func TestTurnLimit_TheCountFollowsTheSession(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	newStore := func() *turnLimitStore {
		s := newTurnLimitStore()
		s.perHour = 2
		s.now = func() time.Time { return now }
		return s
	}
	rebound := func(t *testing.T, s *turnLimitStore, id, why string) {
		t.Helper()
		if _, ok := s.reserve("fake", id, "one more"); ok {
			t.Fatalf("%s got a fresh hour", why)
		}
	}

	t.Run("a rename", func(t *testing.T) {
		s := newStore() // no handle, so the record is keyed by the id
		s.reserve("fake", "a", "d1")
		s.reserve("fake", "a", "d2")
		s.noteStopped("fake", "a")
		if !s.rekey("fake", "a", "b") {
			t.Fatal("the rename moved no record")
		}
		if _, ok := s.snapshot("fake", "b", 1); !ok {
			t.Fatal("the renamed session lost its occurrence")
		}
		rebound(t, s, "b", "the renamed session")
	})

	t.Run("a paced relaunch", func(t *testing.T) {
		handle := "h1"
		s := newStore()
		s.handleOf = func(_ fleet.RuntimeId, id string) (string, bool) {
			return handle, id == "a" && handle != ""
		}
		s.reserve("fake", "a", "d1")
		s.reserve("fake", "a", "d2")
		s.noteStopped("fake", "a")
		// The session closes: the record is spared to the id and the credential
		// goes away; the relaunch's new credential adopts the count by the id.
		s.spare("fake", "a")
		handle = "h2"
		if _, ok := s.snapshot("fake", "a", 1); !ok {
			t.Fatal("the relaunched session lost its occurrence")
		}
		rebound(t, s, "a", "the relaunched session")
	})
}

// A captured exit removes the count it read before the driver acted, not the
// count of a session that claimed the same name afterwards (muster #750): the
// handle is read as it stood at the exit time, so the newer session's hour is
// not dropped by the older one's close.
func TestTurnLimit_ACapturedExitLeavesASessionThatTookTheName(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	creds, err := sessioncred.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetSessionCredentials(creds)
	svc.turnLimit.now = time.Now
	svc.turnLimit.perHour = 2

	mintBound := func() *sessioncred.Pending {
		t.Helper()
		p, err := creds.Mint("fake")
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Bind("s"); err != nil {
			t.Fatal(err)
		}
		return p
	}

	first := mintBound()
	first.Keep()
	old, ok := creds.HandleOf("fake", "s")
	if !ok {
		t.Fatal("the first claim named no handle")
	}
	svc.turnLimit.reserve("fake", "s", "old-place")
	svc.turnLimit.noteStopped("fake", "s")
	at := time.Now() // the exit, read before the driver acted

	// A create has taken the name since, and settled: the old session's exit is
	// settled after it, but with the time it happened.
	second := mintBound()
	second.Keep()
	newer, ok := creds.HandleOf("fake", "s")
	if !ok || newer == old {
		t.Fatalf("handle = %q then %q", old, newer)
	}
	svc.turnLimit.reserve("fake", "s", "new-place")
	svc.turnLimit.noteStopped("fake", "s")

	svc.endTurnLimitAt("fake", "s", at)

	if _, ok := svc.turnLimit.snapshot("fake", "s", 1); !ok {
		t.Fatal("the older session's exit dropped the newer session's hour")
	}
}
