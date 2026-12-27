//go:build linux || darwin

package codex

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// The conversation's file (rollout.go), whose place a session can change at will.

// takes is a driver and a session on a seat, with nothing running.
func takes(t *testing.T) (d *Driver, s *session, seat, file string) {
	t.Helper()
	r := newRig(t)
	d = r.driver(quick())
	const thread = "thread-1"
	seat = newSeatID()
	s = newSession(newSeatID(), record{Version: recordVersion, ID: thread, Seat: seat,
		Start: &startRecord{Rollout: filepath.Join(codexName, "sessions", "2026", "01", "rollout-"+thread+".jsonl")}})
	must(t, os.MkdirAll(d.sessionDir(s.key), 0o700))
	file = filepath.Join(d.seats.seatDir(seat), s.rec.Start.Rollout)
	must(t, os.MkdirAll(filepath.Dir(file), 0o700))
	must(t, os.WriteFile(filepath.Join(d.seats.seatDir(seat), codexName, signInName), []byte(signInSecret), 0o600))
	must(t, os.WriteFile(file, []byte("the conversation"), 0o600))
	return d, s, seat, file
}

func TestRollout_Take(t *testing.T) {
	const secret = "of another file"
	outside := func(t *testing.T) string {
		dir := t.TempDir()
		must(t, os.WriteFile(filepath.Join(dir, "rollout-thread-1.jsonl"), []byte(secret), 0o600))
		return dir
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, s *session, file string)
		want   error // nil: it is taken
	}{
		"as it is":   {change: func(*testing.T, *session, string) {}},
		"it is gone": {func(t *testing.T, _ *session, file string) { must(t, os.Remove(file)) }, rolloutGone},
		"a link as the file": {func(t *testing.T, _ *session, file string) {
			must(t, os.Remove(file))
			must(t, os.Symlink(filepath.Join(outside(t), filepath.Base(file)), file))
		}, rolloutNotIts},
		"a link to a file beside it": {func(t *testing.T, _ *session, file string) {
			must(t, os.Rename(file, file+".real"))
			must(t, os.Symlink(filepath.Base(file)+".real", file))
		}, rolloutNotIts},
		"a link as a folder in its path": {func(t *testing.T, _ *session, file string) {
			must(t, os.RemoveAll(filepath.Dir(file)))
			must(t, os.Symlink(outside(t), filepath.Dir(file)))
		}, rolloutNotIts},
		"a pipe": {func(t *testing.T, _ *session, file string) {
			must(t, os.Remove(file))
			must(t, syscall.Mkfifo(file, 0o600))
		}, rolloutNotIts},
		"a folder": {func(t *testing.T, _ *session, file string) {
			must(t, os.Remove(file))
			must(t, os.Mkdir(file, 0o700))
		}, rolloutNotIts},
		"a second name":         {func(t *testing.T, _ *session, file string) { must(t, os.Link(file, file+".too")) }, rolloutNotIts},
		"too large":             {func(t *testing.T, _ *session, file string) { must(t, os.Truncate(file, rolloutMaxBytes+1)) }, rolloutTooBig},
		"no path":               {func(_ *testing.T, s *session, _ string) { s.rec.Start.Rollout = "" }, rolloutNowhere},
		"a path to the sign-in": {func(_ *testing.T, s *session, _ string) { s.rec.Start.Rollout = codexName + "/" + signInName }, rolloutNotIts},
		"a path out of the conversations": {func(t *testing.T, s *session, file string) {
			s.rec.Start.Rollout = filepath.Join(codexName, filepath.Base(file))
			must(t, os.WriteFile(filepath.Join(filepath.Dir(file), "..", "..", "..", filepath.Base(file)), []byte(secret), 0o600))
		}, rolloutNotIts},
		"a path that leads up": {func(_ *testing.T, s *session, _ string) {
			s.rec.Start.Rollout = codexName + "/sessions/../" + signInName
		}, rolloutNotIts},
		"another thread's": {func(t *testing.T, s *session, file string) {
			s.rec.Start.Rollout = strings.Replace(s.rec.Start.Rollout, "thread-1", "thread-2", 1)
			must(t, os.WriteFile(strings.Replace(file, "thread-1", "thread-2", 1), []byte(secret), 0o600))
		}, rolloutNotIts},
	} {
		t.Run(name, func(t *testing.T) {
			d, s, seat, file := takes(t)
			tc.change(t, s, file)
			err := d.takeRollout(t.Context(), s, seat, "another")
			var why final
			if tc.want == nil && err != nil || tc.want != nil && (!errors.Is(err, tc.want) || !errors.As(err, &why)) {
				t.Errorf("it answered %v, want %v", err, tc.want)
			}
			left, err := os.ReadDir(d.sessionDir(s.key))
			must(t, err)
			if tc.want != nil {
				if len(left) != 0 {
					t.Errorf("there is a copy: %v", left)
				}
				return
			}
			raw, err := os.ReadFile(d.rolloutCopy(s.key, "another"))
			must(t, err)
			if len(left) != 1 || string(raw) != "the conversation" {
				t.Errorf("the copies are %v, and it is %q", left, raw)
			}
		})
	}
}

// A copy for the session's own seat says that the seat's file may be cut short. A copy
// for another seat is made anew, and from the copy that is whole.
func TestRollout_ACopyForItsOwnSeatComesFirst(t *testing.T) {
	d, s, seat, file := takes(t)
	must(t, d.takeRollout(t.Context(), s, seat, seat))
	must(t, os.WriteFile(file, []byte("cut sh"), 0o600))
	must(t, os.WriteFile(d.rolloutCopy(s.key, "another"), []byte("older"), 0o600))
	must(t, d.takeRollout(t.Context(), s, seat, seat))
	must(t, d.takeRollout(t.Context(), s, seat, "another"))
	for _, to := range []string{seat, "another"} {
		if raw, err := os.ReadFile(d.rolloutCopy(s.key, to)); err != nil || string(raw) != "the conversation" {
			t.Errorf("the copy is %q, %v", raw, err)
		}
	}
	must(t, d.dropRollouts(s.key, seat))
	if _, err := os.Lstat(d.rolloutCopy(s.key, "another")); err == nil {
		t.Error("the copy for a seat that is not the session's is still there")
	}
	must(t, os.RemoveAll(filepath.Join(d.seats.seatDir(seat), codexName, "sessions")))
	must(t, d.putRollout(t.Context(), s, seat))
	if raw, err := os.ReadFile(file); err != nil || string(raw) != "the conversation" {
		t.Errorf("the seat has %q, %v", raw, err)
	}
	if _, err := os.Lstat(d.rolloutCopy(s.key, seat)); err == nil {
		t.Error("the copy is still there, and would replace a newer file")
	}
}

// Whatever step the service ends after, the next one goes on with all of it. What the
// server wrote last is newer than any copy.
func TestRollout_CutShort(t *testing.T) {
	for _, step := range []string{"stopped", "rollout copied", "conversation taken", "rollout put back", "seat filled", "folder given up", "keeper started", "guard proved"} {
		t.Run(step, func(t *testing.T) {
			a := turnRig(t)
			a.sent("the first", fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			a.cutAt(step)
			a.killServer()
			a.isCut()
			before := a.server()
			a.up()
			a.runs(before)
			a.sent("the second", fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			before = a.server()
			a.killServer()
			a.runs(before)
			got := a.history()
			for _, want := range []string{"the first", "the second"} {
				if strings.Count(got, want) != 1 {
					t.Errorf("the history has %q %d times:\n%s", want, strings.Count(got, want), got)
				}
			}
			if step == "guard proved" && !strings.Contains(got, `{"last":`) {
				t.Errorf("what the cut server wrote last is not in the history:\n%s", got)
			}
			if left, _ := filepath.Glob(filepath.Join(a.d.sessionDir(a.held().key), "*rollout-*")); len(left) != 0 {
				t.Errorf("there are still the copies %v", left)
			}
		})
	}
}
