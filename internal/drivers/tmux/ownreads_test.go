//go:build !windows

package tmux

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #960: a command on the service's own server, run as its own process.

const ownSocket = "/tmp/tmux-501/muster-x"

// wantOwnUnread fails unless err says the server's sessions are unknown: nothing
// a reader takes for "empty" or "no such session".
func wantOwnUnread(t *testing.T, err error) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable || fe.Machine != "testbox" {
		t.Errorf("err = %v, want a retryable unreachable from this machine", err)
		return
	}
	if noSessionsListed(err) || noSuchTarget(err) || namesNoSuchSession(err) || errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("an unread server reads as empty: %v", err)
	}
}

// A client that waits on a stopped server, and whose output that server holds,
// does not keep its caller past the deadline.
func TestReadOfAStoppedOwnServerAnswersByItsDeadline(t *testing.T) {
	const limit = 500 * time.Millisecond
	for _, server := range []string{"", "muster-x"} {
		opts := []Option{}
		if server != "" {
			opts = append(opts, WithServer(server))
		}
		d, _ := scriptDriver(t, "sleep 20 & wait", opts...)
		t.Cleanup(d.StopDefaultReads)
		for _, args := range [][]string{
			{"list-sessions"},
			{"has-session", "-t", "=a"},
			{readCaptureCommand, "-p", "-t", "%1"},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			begun := time.Now()
			_, err := d.run(ctx, d.bin, args...)
			took := time.Since(begun)
			cancel()
			if took > limit+3*time.Second {
				t.Errorf("server %q: %s took %s with a deadline of %s", server, args[0], took, limit)
			}
			if err == nil || noSessionsListed(err) {
				t.Errorf("server %q: %s: err = %v", server, args[0], err)
			}
			if args[0] != readCaptureCommand {
				wantOwnUnread(t, err)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("server %q: %s: err = %v, want to say the deadline passed", server, args[0], err)
				}
			}
		}
	}
}

// However many reads are made, no more than the cap wait on the server, every
// caller returns, and none is told the server holds nothing.
func TestOwnReadsAreCappedAndNeverEmpty(t *testing.T) {
	var mu sync.Mutex
	cur, worst := 0, 0
	d := gateDriver(t, withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		cur++
		worst = max(worst, cur)
		mu.Unlock()
		defer func() {
			mu.Lock()
			cur--
			mu.Unlock()
		}()
		<-ctx.Done() // a stopped server: the client waits until the gate closes it
		return nil, ctx.Err()
	}))

	read := func(most time.Duration) {
		ctx, cancel := context.WithTimeout(context.Background(), most)
		defer cancel()
		begun := time.Now()
		_, err := d.run(ctx, d.bin, "list-sessions")
		wantOwnUnread(t, err)
		if took := time.Since(begun); took > most+2*time.Second {
			t.Errorf("a read took %s with a limit of %s", took.Round(time.Millisecond), most)
		}
	}
	for i := 0; i < 20; i++ {
		read(20 * time.Millisecond) // in turn
	}
	var wg sync.WaitGroup
	for i := 0; i < 128; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			read(60 * time.Millisecond) // at once
		}()
	}
	wg.Wait()

	mu.Lock()
	top := worst
	mu.Unlock()
	if top > defaultReadCap {
		t.Errorf("%d reads were unfinished at once, over the cap of %d", top, defaultReadCap)
	}

	// A stopping service ends the waiting clients, and reads nothing more.
	d.StopDefaultReads()
	if n := d.ownReads.inflightCount(); n != 0 {
		t.Errorf("%d reads outlived the stop", n)
	}
	begun := time.Now()
	_, err := d.run(context.Background(), d.bin, "list-sessions")
	wantOwnUnread(t, err)
	if took := time.Since(begun); took > 100*time.Millisecond {
		t.Errorf("a read after the stop took %s", took)
	}
}

// One read the server has not answered does not stop the others: this server
// carries every session.
func TestASlowOwnReadDoesNotRefuseOthers(t *testing.T) {
	d := gateDriver(t, withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if slices.Contains(args, "has-session") {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []byte("$1\n"), nil
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := d.run(ctx, d.bin, "has-session", "-t", "=a"); err == nil {
		t.Fatal("the hung read answered")
	}
	time.Sleep(defaultReadStaleAfter + 100*time.Millisecond)
	if out, err := d.run(context.Background(), d.bin, "list-sessions"); err != nil || string(out) != "$1\n" {
		t.Fatalf("a read beside a hung one: %q %v", out, err)
	}
}

// A listing the service's own server refuses is believed empty only with
// evidence the server is gone.
func TestOwnServerRefusalNeedsEvidence(t *testing.T) {
	refusal := exitError(t, "no server running on "+ownSocket)
	cases := []struct {
		name  string
		goos  string
		bound []string
		gone  bool
	}{
		{"macOS, the path is still bound", "darwin", []string{ownSocket}, false},
		{"macOS, the path is gone", "darwin", nil, true},
		{"Linux, the refusal is believed", "linux", []string{ownSocket}, true},
	}
	for _, tc := range cases {
		for _, server := range []string{"", "muster-x"} {
			t.Run(tc.name+" "+server, func(t *testing.T) {
				opts := []Option{
					withExec(func(context.Context, string, ...string) ([]byte, error) { return nil, refusal }),
					withNonce(func() string { return testNonce }),
					liveDeadline(), withGOOS(tc.goos), socketTable(tc.bound...),
				}
				if server != "" {
					opts = append(opts, WithServer(server))
				}
				d := New("testbox", opts...)
				t.Cleanup(d.StopDefaultReads)
				d.def.drained.Store(true) // only the service's own server is asked

				col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
				if err != nil {
					t.Fatal(err)
				}
				src := col.Sources()[0]
				if gone := src.Status == fleet.SourceOK; gone != tc.gone || len(col.Items()) != 0 {
					t.Errorf("source = %+v with %d sessions, want gone=%v", src, len(col.Items()), tc.gone)
				}
			})
		}
	}
}

// A change a server refuses with `no server running` is believed only with the
// evidence a read needs: unproven, the outcome is unknown, never "no such
// session".
func TestRefusedChangeNeedsEvidence(t *testing.T) {
	refusal := exitError(t, "no server running on /tmp/tmux-501/default")
	req := testCaller
	legacyStarted := fleet.Timestamp(time.Unix(1785600002, 0))
	req.Expect.StartedAt = &legacyStarted

	// driverWith refuses every kill; the table shows the path bound or gone.
	driverWith := func(t *testing.T, gone bool) (*Driver, *twoServerMux) {
		m := newTwoServerMux(t)
		table := socketTable("/tmp/tmux-501/default")
		if gone {
			table = socketTable()
		}
		d := m.driver(withGOOS("darwin"), table,
			withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if slices.Contains(args, "kill-session") {
					if args[0] == "-L" && slices.Contains(args, "=ghost") {
						return nil, errors.New("can't find session: ghost")
					}
					return nil, refusal
				}
				return m.exec(ctx, name, args...)
			}))
		t.Cleanup(d.StopDefaultReads)
		return d, m
	}
	wantUnknown := func(t *testing.T, err error) {
		t.Helper()
		wantOutcomeUnknown(t, err)
		if !isUnanswered(err) || noSessionsListed(err) || namesNoSuchSession(err) {
			t.Errorf("an unproven refusal was believed: %v", err)
		}
	}

	for name, ref := range map[string]fleet.SessionRef{
		"close on the default server": {Machine: "testbox", ID: "legacy"},
		"close on the service's own":  alphaChat,
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := driverWith(t, false)
			r := req
			if ref.ID == alphaChat.ID {
				ownStarted := fleet.Timestamp(time.Unix(1785600000, 0))
				r.Expect.StartedAt = &ownStarted
			}
			_, err := d.Close(context.Background(), r, ref)
			wantUnknown(t, err)
		})
	}

	// The by-name fallback: the service's own server has no such session, and
	// the default server's refusal proves nothing about it.
	t.Run("the fallback by name", func(t *testing.T) {
		d, _ := driverWith(t, false)
		_, err := d.run(context.Background(), d.bin, "kill-session", "-t", "=ghost")
		wantUnknown(t, err)
	})

	// A server shown to be gone is believed, as before.
	t.Run("proven gone", func(t *testing.T) {
		d, _ := driverWith(t, true)
		_, err := d.Close(context.Background(), req, fleet.SessionRef{Machine: "testbox", ID: "legacy"})
		if !errors.Is(err, fleet.ErrNoSuchSession) {
			t.Errorf("a proven-gone refusal was not kept: %v", err)
		}
	})
}
