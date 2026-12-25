package tmux

// muster #771: a session that reuses a name takes none of the old session's
// age. What this service remembers or saved about a name describes one RUN of
// it, told apart by its start time.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

const carriedWords = "carried from before this service restarted"

// sameNameRig is one multiplexer, one state store and one clock, with as many
// service processes over them as a test starts.
type sameNameRig struct {
	t   *testing.T
	f   *fakeMux
	dir string
	now time.Time
	// failCap makes the batched screen capture return nothing.
	failCap bool
}

func newSameNameRig(t *testing.T) *sameNameRig {
	return &sameNameRig{t: t, f: twoSessions(), dir: t.TempDir(), now: time.Unix(1785600010, 0)}
}

// start is a service process: a new driver with nothing in memory.
func (r *sameNameRig) start() *Driver {
	r.t.Helper()
	st, err := state.Open(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		// The batched capture is the only invocation that chains commands.
		if r.failCap && len(args) > 0 && args[0] == "display-message" {
			return nil, context.Canceled
		}
		return r.f.exec(ctx, name, args...)
	}
	return New("testbox", withExec(exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return r.now }), WithState(st))
}

// reuse ends the session named id and starts another under the same name ten
// seconds ago, on the same screen. It returns the new session's start time.
func (r *sameNameRig) reuse(id string) time.Time {
	r.t.Helper()
	started := r.now.Add(-10 * time.Second)
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for i := range r.f.sessions {
		if r.f.sessions[i].name == id {
			r.f.sessions[i].created = started.Unix()
			return started
		}
	}
	r.t.Fatalf("setup: no session %q", id)
	return time.Time{}
}

func (r *sameNameRig) state(d *Driver, id string) fleet.SessionState {
	r.t.Helper()
	st, err := d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: id})
	if err != nil {
		r.t.Fatal(err)
	}
	if st.Since == nil {
		r.t.Fatalf("state of %q carries no since: %+v", id, st)
	}
	return st
}

func (r *sameNameRig) list(d *Driver, filter driver.ListFilter) map[string]fleet.SessionState {
	r.t.Helper()
	col, err := d.List(context.Background(), testCaller, filter)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]fleet.SessionState{}
	for _, s := range col.Items() {
		out[s.ID] = s.State
	}
	return out
}

func requireOwnAge(t *testing.T, read string, st fleet.SessionState, started time.Time) {
	t.Helper()
	if st.Since == nil {
		t.Fatalf("%s: no since", read)
	}
	if st.Since.Before(started) {
		t.Errorf("%s: since is %s before the session started (evidence: %s)",
			read, started.Sub(*st.Since), st.Evidence)
	}
	if strings.Contains(st.Evidence, carriedWords) {
		t.Errorf("%s: evidence says the age was carried across a restart: %s", read, st.Evidence)
	}
}

// Both kinds of read, with the old session read by a listing or by a state read,
// and with or without a restart between the two sessions.
func TestAReusedNameTakesNoAgeFromTheOldSession(t *testing.T) {
	const id = "alpha💬"
	for _, restart := range []bool{false, true} {
		for _, probed := range []bool{false, true} {
			for _, readBy := range []string{"state", "list"} {
				name := readBy
				if restart {
					name += " after a restart"
				}
				if probed {
					name += " after a probe"
				}
				t.Run(name, func(t *testing.T) {
					r := newSameNameRig(t)
					d := r.start()
					r.list(d, driver.ListFilter{})
					old := r.state(d, id)

					r.now = r.now.Add(5 * time.Hour)
					if got := r.state(d, id); !got.Since.Equal(*old.Since) {
						t.Fatalf("setup: the old session's since moved: %s then %s", old.Since, got.Since)
					}
					started := r.reuse(id)
					if restart {
						d = r.start()
					}
					if probed && !d.ProbeSession(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: id}) {
						t.Fatal("setup: the probe did not find the session")
					}
					if readBy == "state" {
						requireOwnAge(t, "state", r.state(d, id), started)
					} else {
						requireOwnAge(t, "list", r.list(d, driver.ListFilter{})[id], started)
					}
					// Whatever that read stored describes the new run.
					r.now = r.now.Add(time.Minute)
					requireOwnAge(t, "a later list", r.list(d, driver.ListFilter{})[id], started)
					requireOwnAge(t, "a later state read", r.state(d, id), started)
				})
			}
		}
	}
}

// A listing that reads only other sessions still records statuses. What this
// process remembers of the old run must not be written under the new one.
func TestAFilteredListingDoesNotSaveTheOldRunsAgeForTheNewOne(t *testing.T) {
	const id = "alpha💬"
	for _, restart := range []bool{false, true} {
		name := "same process"
		if restart {
			name = "after a restart"
		}
		t.Run(name, func(t *testing.T) {
			r := newSameNameRig(t)
			d := r.start()
			r.list(d, driver.ListFilter{})

			r.now = r.now.Add(5 * time.Hour)
			started := r.reuse(id)
			r.list(d, driver.ListFilter{ID: "beta"})
			if restart {
				d = r.start()
			}
			requireOwnAge(t, "state", r.state(d, id), started)
		})
	}
}

// The words say a restart happened, so they appear only after one. A state read
// saves nothing, so the saved status is older than what this process has since
// seen.
func TestAStatusSeenToChangeIsNotReportedAsCarriedAcrossARestart(t *testing.T) {
	const id = "alpha💬"
	r := newSameNameRig(t)
	d := r.start()
	idle := r.list(d, driver.ListFilter{})[id]
	if idle.Status != fleet.StatusIdle {
		t.Fatalf("setup: %q reads %s, want idle", id, idle.Status)
	}

	r.now = r.now.Add(5 * time.Hour)
	r.f.setCapture("%1", fixtureWorking)
	if got := r.state(d, id); got.Status != fleet.StatusWorking {
		t.Fatalf("setup: %q reads %s, want working", id, got.Status)
	}
	r.now = r.now.Add(time.Minute)
	r.f.setCapture("%1", idleFixtureFor("alpha"))

	got := r.state(d, id)
	if !got.Since.Equal(r.now) {
		t.Errorf("since = %s, want %s: the session was seen working in between", got.Since, r.now)
	}
	if strings.Contains(got.Evidence, carriedWords) {
		t.Errorf("no restart happened, evidence: %s", got.Evidence)
	}
}

// The other half of the rule: the same run still keeps its age across a restart,
// whichever read the new process makes first.
func TestARestartStillCarriesTheSameSessionsAge(t *testing.T) {
	const id = "alpha💬"
	probe := func(r *sameNameRig, d *Driver) {
		if !d.ProbeSession(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: id}) {
			r.t.Fatal("setup: the probe did not find the session")
		}
	}
	firsts := map[string]func(r *sameNameRig, d *Driver){
		"a state read": func(*sameNameRig, *Driver) {},
		"a probe":      probe,
		"a capture that failed": func(r *sameNameRig, d *Driver) {
			r.failCap = true
			if got := r.state(d, id); got.Status != fleet.StatusUnknown {
				r.t.Fatalf("setup: a failed capture reads %s", got.Status)
			}
			r.failCap = false
		},
		// muster #842: unlike a state read, a listing saves what it read.
		"a listing whose capture failed": func(r *sameNameRig, d *Driver) {
			r.failCap = true
			if got := r.list(d, driver.ListFilter{})[id]; got.Status != fleet.StatusUnknown {
				r.t.Fatalf("setup: a failed capture lists %s", got.Status)
			}
			r.failCap = false
		},
	}
	for name, first := range firsts {
		t.Run(name, func(t *testing.T) {
			r := newSameNameRig(t)
			old := r.list(r.start(), driver.ListFilter{})[id]

			r.now = r.now.Add(5 * time.Hour)
			d := r.start()
			first(r, d)
			got := r.state(d, id)
			if !got.Since.Equal(*old.Since) {
				t.Errorf("since = %s, want the saved %s (evidence: %s)", got.Since, old.Since, got.Evidence)
			}
			if !strings.Contains(got.Evidence, carriedWords) {
				t.Errorf("evidence does not say the age was carried: %s", got.Evidence)
			}
		})
	}
}

// Discard and Send read the same saved status to say the composer's text
// predates this process (#124, #131).
func TestAReusedNameCarriesNoRestartNoteOnDiscard(t *testing.T) {
	r := newSameNameRig(t)
	r.f.freezeComposer("%2")
	r.list(r.start(), driver.ListFilter{})

	r.now = r.now.Add(5 * time.Hour)
	r.reuse("beta")
	d := r.start()
	d.now = time.Now // the clear loop waits on a real timer

	digest := screenDigestOfComposer(t, r, "beta")
	_, err := d.Discard(context.Background(), testCaller,
		fleet.SessionRef{Machine: "testbox", ID: "beta"}, digest, driver.DiscardOptions{})
	if err == nil || !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Fatalf("setup: want the frozen pane's refusal, got %v", err)
	}
	if strings.Contains(err.Error(), carriedWords) {
		t.Errorf("the composer belongs to a session started seconds ago: %v", err)
	}
}

// screenDigestOfComposer reads the composer digest through a process of its own,
// so the driver under test still holds nothing in memory.
func screenDigestOfComposer(t *testing.T, r *sameNameRig, id string) string {
	t.Helper()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := New("testbox", withExec(r.f.exec), withNonce(func() string { return testNonce }), WithState(st))
	digest := r.list(d, driver.ListFilter{})[id].ComposerDigest
	if digest == "" {
		t.Fatal("setup: no composerDigest published")
	}
	return digest
}

// A rename made outside this service moves the saved record to the new name (the
// run is the same) but not what this process remembers. The age is still the
// session's own, and no restart stands behind it.
func TestAnOutsideRenameIsNotReportedAsCarriedAcrossARestart(t *testing.T) {
	r := newSameNameRig(t)
	d := r.start()
	r.now = r.now.Add(time.Minute) // the process is up before its first read
	old := r.list(d, driver.ListFilter{})["beta"]

	r.now = r.now.Add(5 * time.Hour)
	r.f.mu.Lock()
	r.f.sessions[1].name = "gamma"
	r.f.mu.Unlock()

	got := r.list(d, driver.ListFilter{})["gamma"]
	if got.Since == nil || !got.Since.Equal(*old.Since) {
		t.Errorf("since = %v, want the run's own %v", got.Since, old.Since)
	}
	if strings.Contains(got.Evidence, carriedWords) {
		t.Errorf("no restart happened, evidence: %s", got.Evidence)
	}
}

// The send gate reads the same memory before any read has looked at the new
// session: another run under the name is not the one that stopped drawing.
func TestAReusedNameIsNotRefusedAsTheOldSessionsStall(t *testing.T) {
	r := newStallRig(t)
	r.state()
	r.advance(2 * stallBound)

	r.f.mu.Lock()
	r.f.sessions[0].created = r.clock.Add(-10 * time.Second).Unix()
	r.f.mu.Unlock()

	receipt, err := r.d.Send(context.Background(), testCaller, r.ref, "carry on", driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Outcome == fleet.OutcomeStalled {
		t.Errorf("a session started ten seconds ago was refused as stalled: %s", receipt.Reason)
	}
}
