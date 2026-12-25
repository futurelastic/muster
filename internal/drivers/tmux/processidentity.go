package tmux

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// ProcessIdentity is one OS process, resolved live and never cached across a
// call (muster #116). It is the (pid, start-time) analogue of the
// (Pane, Created) pairing docs/adr/97-identity-in-record.md already uses for
// the SESSION-NAME axis, and for the identical reason: a bare PID is a
// number the kernel recycles, so PID alone cannot tell "the process this
// driver resolved a moment ago" apart from "an unrelated process that has
// since been handed the same number". StartedAt is what makes the pair
// specific to one process's one run rather than to a slot the kernel reuses.
//
// # Why this lives here
//
// #116 was filed after a relay resolved a session name to a process by
// walking the process table and got a DIFFERENT session's process — a
// misroute that reported success. Its ask is an authoritative resolution, a
// pre-write verification, a refusal instead of a best guess, and a coverage
// check. This file is exactly that: it answers "which OS process is
// genuinely this session's runtime, right now, and is that still true a
// moment later" and stops there.
type ProcessIdentity struct {
	PID       int
	StartedAt time.Time
}

// ErrProcessIdentityUnresolved is returned by ResolveProcessIdentity and
// VerifyProcessIdentity whenever a process identity cannot be established
// with confidence — never in place of a best guess. Every wrapped instance
// gives a caller `errors.Is(err, ErrProcessIdentityUnresolved)` as a stable
// way to branch, the same shape ErrAmbiguousTarget already gives this
// package's other callers.
var ErrProcessIdentityUnresolved = errors.New(
	"tmux: could not establish an authoritative process identity for this session")

// counterProcessIdentityUnresolved is #116's own coverage signal, the same
// idiom counterIdentityContested already established for a different axis
// of identity (tmux.go, muster #97): a rate, not a one-off log line,
// because a coverage gap that appears once and is never checked again is
// indistinguishable from one that never happened. Incremented from both
// ResolveProcessIdentity (a single session a caller asked about) and
// ProcessIdentityCoverage (a sweep over everything this driver enumerates)
// — two call sites, one counter, because both report the same fact: a
// session this driver tracks had no resolvable process identity.
const counterProcessIdentityUnresolved = "identity.process_unresolved"

// psStartTimeLayout matches `ps -o lstart=`'s fixed-width, unquoted output
// on this driver's own platform (e.g. "Mon Aug 26 10:15:23 2026") — the
// layout ps has used for this field since long before this driver existed,
// not something this code invents or needs to configure.
const psStartTimeLayout = "Mon Jan _2 15:04:05 2006"

// ParseProcessStartTime parses a start-time value in the exact textual form
// processStartedAt already produces from `ps -o lstart=`, for a caller
// outside this package that needs to construct or compare such a value
// itself — chiefly a test building the ProcessIdentity.StartedAt it expects
// ResolveProcessIdentity to return.
//
// psStartTimeLayout carries no zone field, so this parses "as if local" —
// correct only for text genuinely produced by `ps` on THIS machine, in the
// zone this process is currently running in. It is not a general-purpose
// parser for "a start time from somewhere else": muster #146 originally
// proposed reusing it to parse a start time written by another program, on
// the theory that a plain field copy compared exactly needed no format
// conversion or clock reasoning. #147 measured that reasoning wrong — that
// writer renders in UTC, not this machine's zone, so parsing its output with
// time.Local silently produced the wrong instant on every call. Reach for this function only where the source text is actually `ps
// -o lstart=` output (or an exact stand-in for it, as in this package's own
// tests) — never for a value that may have crossed a process, a machine, or
// a serialization boundary in between.
func ParseProcessStartTime(s string) (time.Time, error) {
	return time.ParseInLocation(psStartTimeLayout, s, time.Local)
}

// ResolveProcessIdentity answers muster #116's first requirement:
// resolution from an authoritative source at send time, never a cached or
// inferred map. Every call re-enumerates the multiplexer AND re-queries the
// OS process table — nothing here is read from this driver's own memory of
// an earlier call, because the PID that memory would hold is exactly the
// stale, since-recycled value #116's own report measured going wrong.
//
// Refuses (wrapping ErrProcessIdentityUnresolved) rather than guessing
// whenever the session cannot be found, its pane is dead, the multiplexer
// reports no usable PID, or the OS no longer has a process at that PID by
// the time this call gets there — never falls through to a zero value or a
// stale one, which is #116's third requirement, not just its first.
func (d *Driver) ResolveProcessIdentity(ctx context.Context, ref fleet.SessionRef) (ProcessIdentity, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	rows, err := d.enumerateRowsOf(ctx, driver.PassProbe, ref.ID)
	if err != nil {
		return ProcessIdentity{}, fmt.Errorf("resolving process identity for %q: %w", ref.ID, err)
	}
	for _, r := range rows {
		if r.session != ref.ID {
			continue
		}
		if r.dead {
			return ProcessIdentity{}, fmt.Errorf("%w: %q: pane is dead", ErrProcessIdentityUnresolved, ref.ID)
		}
		if r.pid <= 0 {
			d.counters.incr(counterProcessIdentityUnresolved)
			return ProcessIdentity{}, fmt.Errorf("%w: %q: multiplexer reported no usable pid",
				ErrProcessIdentityUnresolved, ref.ID)
		}
		startedAt, err := d.processStartedAt(ctx, r.pid)
		if err != nil {
			d.counters.incr(counterProcessIdentityUnresolved)
			return ProcessIdentity{}, fmt.Errorf("%w: %q: %v", ErrProcessIdentityUnresolved, ref.ID, err)
		}
		return ProcessIdentity{PID: r.pid, StartedAt: startedAt}, nil
	}
	return ProcessIdentity{}, fmt.Errorf("%w: %q: no such session", ErrProcessIdentityUnresolved, ref.ID)
}

// VerifyProcessIdentity answers muster #116's second requirement: a
// verification step BEFORE the write, not after. want is a ProcessIdentity
// ResolveProcessIdentity already returned; this re-queries the OS process
// table for that exact PID right now and confirms the process still
// starting-timestamp-matches what was resolved earlier.
//
// This closes the gap ResolveProcessIdentity alone cannot: time passes
// between resolving an identity and using it, and in that gap the resolved
// process can exit and the kernel can hand its PID to something else
// entirely. A caller that resolved once and later acted on the same value
// without calling this again would be back to trusting a cached mapping —
// exactly what #116 was filed to stop.
//
// Returns nil only when the same process, not merely the same PID, is still
// there. Every other outcome — the PID no longer running, or running as a
// process with a different start time (recycled) — wraps
// ErrProcessIdentityUnresolved rather than reporting a partial match.
func (d *Driver) VerifyProcessIdentity(ctx context.Context, want ProcessIdentity) error {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	if want.PID <= 0 {
		return fmt.Errorf("%w: no pid to verify", ErrProcessIdentityUnresolved)
	}
	now, err := d.processStartedAt(ctx, want.PID)
	if err != nil {
		return fmt.Errorf("%w: pid %d: %v", ErrProcessIdentityUnresolved, want.PID, err)
	}
	if !now.Equal(want.StartedAt) {
		return fmt.Errorf("%w: pid %d now belongs to a process started %s, not the one resolved at %s (recycled)",
			ErrProcessIdentityUnresolved, want.PID, now, want.StartedAt)
	}
	return nil
}

// ProcessIdentityCoverage answers muster #116's fourth requirement: do
// sessions this driver tracks always appear wherever the authoritative
// process mapping lives? total is every live (non-dead) session this
// enumeration found; unresolved names the ones among them
// ResolveProcessIdentity-equivalent logic could not resolve a process
// identity for. A gap here — unresolved non-empty — is exactly the failure
// #116's own report names: "a relay silently misses exactly the sessions we
// started".
//
// This is a query, not a background job: nothing in this package schedules
// it. A caller wanting a continuous signal runs it on an interval, the same
// way cmd/muster already schedules Driver.SeedTrustRoots; wiring that
// schedule is left to whoever picks that up, deliberately, so this change
// stays inside internal/drivers/tmux (see the ADR's "why no scheduling"
// note).
func (d *Driver) ProcessIdentityCoverage(ctx context.Context) (total int, unresolved []string, err error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	rows, err := d.enumerateRows(ctx, driver.PassProbe)
	if err != nil {
		return 0, nil, err
	}
	for _, r := range rows {
		if r.dead {
			continue
		}
		total++
		if r.pid <= 0 {
			d.counters.incr(counterProcessIdentityUnresolved)
			unresolved = append(unresolved, r.session)
			continue
		}
		if _, err := d.processStartedAt(ctx, r.pid); err != nil {
			d.counters.incr(counterProcessIdentityUnresolved)
			unresolved = append(unresolved, r.session)
		}
	}
	return total, unresolved, nil
}

// processStartedAt is the one place this file asks the OS, rather than the
// multiplexer, a question. `ps -o lstart=` is the same class of external
// call this driver already makes to `tmux` (execFunc, d.run) — same
// contract, same test seam, deliberately a separate field (d.psRun) so a
// fake built for one can never silently stand in for the other. Never
// cached: every caller above calls this fresh, which is what makes
// ResolveProcessIdentity's "authoritative, not cached" claim true rather
// than aspirational.
//
// A PID the OS no longer has, or one `ps` cannot answer for any other
// reason, both come back as a plain error here — this function draws no
// distinction between them, because #116's callers only ever ask "can I
// trust this identity right now", not "why not".
func (d *Driver) processStartedAt(ctx context.Context, pid int) (time.Time, error) {
	out, err := d.psRun(ctx, d.psBin, "-o", "lstart=", "-p", strconv.Itoa(pid))
	if err != nil {
		return time.Time{}, fmt.Errorf("pid %d: %w", pid, err)
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return time.Time{}, fmt.Errorf("pid %d: no such process", pid)
	}
	t, err := time.ParseInLocation(psStartTimeLayout, line, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("pid %d: unrecognised ps output %q: %w", pid, line, err)
	}
	return t, nil
}

// startRead is one process's start time as one batched read answered it: the
// time, or the reason there is none. It carries the same two answers
// processStartedAt gives for one pid, so a caller cannot tell which read made it.
type startRead struct {
	at  time.Time
	err error
}

// processStartTimesChunk bounds how many pids one batched `ps` is asked about,
// so an unusually large fleet cannot build a command line the OS refuses.
const processStartTimesChunk = 256

// processStartTimes reads the start time of every pid in pids with one `ps` per
// processStartTimesChunk pids, instead of one per pid (#593). On a machine where
// a process spawn is the dear part of a lookup, a fleet's cold listing paid that
// spawn once per session.
//
// It is the same question processStartedAt asks, so it keeps that function's
// contract: the answer is read from the OS now and is never cached here. The
// caller holds the result for the one listing it was read for and drops it
// (listingStartTimes); a later listing reads again, which is what keeps #116's
// "authoritative, not cached" claim true of the batched path too.
//
// Each requested pid gets an entry. A pid the OS reported nothing for is "no such
// process", exactly as processStartedAt says it; a line that does not parse is
// that pid's own error, not the batch's. The returned error is non-nil only when
// the read as a whole could not be made (the program did not run, the caller gave
// up, nothing at all came back from a failed run), and the caller then asks
// per pid as it always did. A non-zero exit that still printed rows is `ps`
// saying some pid is gone, which is not a failed read.
func (d *Driver) processStartTimes(ctx context.Context, pids []int) (map[int]startRead, error) {
	out := make(map[int]startRead, len(pids))
	for len(pids) > 0 {
		n := len(pids)
		if n > processStartTimesChunk {
			n = processStartTimesChunk
		}
		chunk := pids[:n]
		pids = pids[n:]

		list := make([]string, len(chunk))
		for i, pid := range chunk {
			list[i] = strconv.Itoa(pid)
		}
		raw, err := d.psRun(ctx, d.psBin, "-o", "pid=,lstart=", "-p", strings.Join(list, ","))
		if killedMidRead(err) {
			// The read was cut short (the caller's deadline, a signal): whatever
			// was printed may be a part, and a pid missing from a part is not a
			// pid that is gone.
			return nil, err
		}
		rows := parsePIDStartTimes(string(raw))
		if err != nil && len(rows) == 0 {
			return nil, err
		}
		for _, pid := range chunk {
			if r, ok := rows[pid]; ok {
				out[pid] = r
			} else {
				out[pid] = startRead{err: fmt.Errorf("pid %d: no such process", pid)}
			}
		}
	}
	return out, nil
}

// killedMidRead reports whether err is the program ending on a signal rather
// than exiting by itself — which is what a cancelled command looks like. A
// program that exited with a status, the way `ps` does when a named pid does not
// exist, is not.
func killedMidRead(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() < 0
}

// parsePIDStartTimes parses `ps -o pid=,lstart=` output, one process a line.
// The start time is everything after the pid, with its own inner spacing kept:
// lstart pads a single-digit day, and psStartTimeLayout expects that.
func parsePIDStartTimes(out string) map[int]startRead {
	rows := map[int]startRead{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sp := strings.IndexAny(line, " \t")
		if sp < 0 {
			continue
		}
		pid, err := strconv.Atoi(line[:sp])
		if err != nil {
			continue
		}
		text := strings.TrimSpace(line[sp:])
		t, err := time.ParseInLocation(psStartTimeLayout, text, time.Local)
		if err != nil {
			rows[pid] = startRead{err: fmt.Errorf("pid %d: unrecognised ps output %q: %w", pid, text, err)}
			continue
		}
		rows[pid] = startRead{at: t}
	}
	return rows
}

// listingStartTimes serves the start times one listing's cold lookups need from
// one batched read, taken the first time any of them asks (#593). It lives for
// exactly one listing — the listing builds it and lets it go — so nothing is
// carried from one listing to the next.
//
// A listing in which every lookup hits the store's memo never asks, and costs no
// `ps` at all. If the batched read could not be made, each pid is asked for on
// its own, as before: slower, never wrong.
type listingStartTimes struct {
	d    *Driver
	pids []int

	mu   sync.Mutex
	read bool
	rows map[int]startRead
	took time.Duration
}

func (d *Driver) newListingStartTimes(pids []int) *listingStartTimes {
	return &listingStartTimes{d: d, pids: pids}
}

// startedAt has processStartedAt's signature and answers, so it plugs in where
// that function did.
func (l *listingStartTimes) startedAt(ctx context.Context, pid int) (time.Time, error) {
	l.mu.Lock()
	if !l.read {
		l.read = true
		start := time.Now()
		l.rows, _ = l.d.processStartTimes(ctx, l.pids)
		l.took = time.Since(start)
	}
	r, ok := l.rows[pid]
	l.mu.Unlock()
	if !ok {
		// The batch could not be made, or this pid was not in it.
		return l.d.processStartedAt(ctx, pid)
	}
	return r.at, r.err
}

// note records how long the batched read took, when one was made, so a startup
// line can say how much of a cold listing it was.
func (l *listingStartTimes) note(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.read && l.rows != nil {
		driver.NotePhase(ctx, "list.conversations.starttimes", time.Now().Add(-l.took))
	}
}
