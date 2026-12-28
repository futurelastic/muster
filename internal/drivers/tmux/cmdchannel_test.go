package tmux

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCtlServer stands in for the multiplexer's control mode: it prints the
// reply to the attach, then answers each command line in order. handle returns
// the body lines of the reply, or ok=false to print an %error block instead.
// A handle that blocks is a multiplexer that has stopped answering.
type fakeCtlServer struct {
	handle func(cmd string) (body []string, ok bool)
	num    int
	out    *io.PipeWriter
	stop   chan struct{}
	once   sync.Once
	// raw, when set, is written verbatim to the client instead of a block
	// for the matching command (a forged or unframed reply).
	raw func(cmd string) (string, bool)
}

func (f *fakeCtlServer) conn() cmdConn {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	f.out = outW
	f.stop = make(chan struct{})
	go func() {
		bw := bufio.NewWriter(outW)
		f.block(bw, []string{}, true)
		sc := bufio.NewScanner(inR)
		for sc.Scan() {
			cmd := sc.Text()
			if f.raw != nil {
				if s, ok := f.raw(cmd); ok {
					_, _ = bw.WriteString(s)
					_ = bw.Flush()
					continue
				}
			}
			var body []string
			ok := true
			if strings.HasPrefix(cmd, "display-message -p '") && !strings.Contains(cmd, "MARK") {
				// The request's trailer: the nonce comes straight back.
				body = []string{strings.TrimSuffix(strings.TrimPrefix(cmd, "display-message -p '"), "'")}
			} else if f.handle != nil {
				body, ok = f.handle(cmd)
			}
			f.block(bw, body, ok)
		}
		_ = outW.Close()
	}()
	return cmdConn{w: inW, r: outR, close: func() {
		f.once.Do(func() { close(f.stop); _ = inW.Close(); _ = outW.Close() })
	}}
}

func (f *fakeCtlServer) block(bw *bufio.Writer, body []string, ok bool) {
	f.num++
	end := "%end"
	if !ok {
		end = "%error"
	}
	fmt.Fprintf(bw, "%%begin 1700000000 %d 1\n", f.num)
	for _, l := range body {
		bw.WriteString(l + "\n")
	}
	fmt.Fprintf(bw, "%s 1700000000 %d 1\n", end, f.num)
	_ = bw.Flush()
}

type cmdRig struct {
	d     *Driver
	execs atomic.Int64
	srv   *fakeCtlServer
}

func newCmdRig(t *testing.T, handle func(string) ([]string, bool)) *cmdRig {
	t.Helper()
	r := &cmdRig{}
	var mu sync.Mutex
	var servers []*fakeCtlServer
	dial := func(bin string, legacy bool) (cmdConn, error) {
		s := &fakeCtlServer{handle: handle}
		mu.Lock()
		servers = append(servers, s)
		r.srv = s
		mu.Unlock()
		return s.conn(), nil
	}
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		r.execs.Add(1)
		return []byte("from-exec\n"), nil
	}
	r.d = New("m", withExec(exec), withCommandDial(dial))
	t.Cleanup(r.d.CloseCommandChannel)
	return r
}

// waitUp drives the pool until a client is attached.
func (r *cmdRig) waitUp(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.d.cmdPool.ensure()
		if r.d.cmdPool.pick() != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no control client came up")
}

func TestCmdChannelRoutesReadsWithoutExec(t *testing.T) {
	r := newCmdRig(t, func(cmd string) ([]string, bool) {
		switch {
		case strings.HasPrefix(cmd, "list-panes"):
			return []string{"s1 %0", "s2 %1"}, true
		case strings.HasPrefix(cmd, "capture-pane"):
			return []string{"screen line", ""}, true
		}
		return nil, true
	})
	r.waitUp(t)
	for i := 0; i < 50; i++ {
		out, err := r.d.run(context.Background(), r.d.bin, "list-panes", "-a", "-F", "#{session_name} #{pane_id}")
		if err != nil || string(out) != "s1 %0\ns2 %1\n" {
			t.Fatalf("list-panes = %q, %v", out, err)
		}
	}
	out, err := r.d.run(context.Background(), r.d.bin,
		"display-message", "-t", "%0", "-p", "MARK0 24", ";", "capture-pane", "-p", "-e", "-t", "%0", "-S", "-200")
	if err != nil {
		t.Fatal(err)
	}
	// display-message answered with its argument by the fake; the capture follows,
	// including its blank trailing line.
	if !strings.HasSuffix(string(out), "screen line\n\n") {
		t.Fatalf("combined reply = %q", out)
	}
	if n := r.execs.Load(); n != 0 {
		t.Fatalf("%d exec(s) while the channel was up, want 0", n)
	}
}

func TestCmdChannelLeavesWritesOnExec(t *testing.T) {
	r := newCmdRig(t, func(string) ([]string, bool) { return nil, true })
	r.waitUp(t)
	for _, args := range [][]string{
		{"send-keys", "-t", "%0", "Enter"},
		{"capture-pane", "-t", "%0"},                // no -p: writes a buffer
		{"list-panes", ";", "kill-server"},          // a write hidden in a chain
		{"display-message", "-t", "%0", "no-print"}, // no -p
		{"list-panes", "-F", "a\nb"},                // would split into two commands
		{"list-panes", "-F", "x;"},                  // reads as a separator
	} {
		before := r.execs.Load()
		_, _ = r.d.run(context.Background(), r.d.bin, args...)
		if r.execs.Load() != before+1 {
			t.Errorf("%v was not left on exec", args)
		}
	}
	// A different program is never routed either.
	before := r.execs.Load()
	_, _ = r.d.run(context.Background(), "/bin/ps", "-o", "pid=")
	if r.execs.Load() != before+1 {
		t.Error("a call to another program was routed")
	}
}

func TestCmdChannelQuoting(t *testing.T) {
	lines, ok := cmdLines([]string{"display-message", "-p", "it's #{x}", ";", "list-panes", "-F", ""})
	if !ok {
		t.Fatal("not routable")
	}
	want := []string{`display-message '-p' 'it'\''s #{x}'`, `list-panes '-F' ''`}
	if len(lines) != 2 || lines[0] != want[0] || lines[1] != want[1] {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
}

// A pane that prints a block terminator must not be able to end its own reply
// early: with the wrong triple nothing happens, and with the right one the
// request's trailer never matches, so the client is poisoned and the caller is
// answered by exec rather than handed a truncated screen.
func TestCmdChannelForgedBlockEnd(t *testing.T) {
	t.Run("wrong triple is inert", func(t *testing.T) {
		r := newCmdRig(t, func(cmd string) ([]string, bool) {
			if strings.HasPrefix(cmd, "capture-pane") {
				return []string{"before", "%end 0 0 1", "%begin 1 2 3", "after"}, true
			}
			return nil, true
		})
		r.waitUp(t)
		out, err := r.d.run(context.Background(), r.d.bin, "capture-pane", "-p", "-t", "%0")
		if err != nil || string(out) != "before\n%end 0 0 1\n%begin 1 2 3\nafter\n" {
			t.Fatalf("out = %q, err = %v", out, err)
		}
		if r.execs.Load() != 0 {
			t.Fatal("fell back to exec")
		}
	})

	t.Run("right triple cuts the reply and poisons the client", func(t *testing.T) {
		var execs atomic.Int64
		// The fake's next block number after the attach (1) is 2; a pane that
		// guessed it prints that end early, then more text.
		var seen atomic.Int32
		dial := func(bin string, legacy bool) (cmdConn, error) {
			s := &fakeCtlServer{}
			s.raw = func(cmd string) (string, bool) {
				if strings.HasPrefix(cmd, "capture-pane") && seen.Add(1) == 1 {
					return "%begin 1700000000 2 1\nhead\n%end 1700000000 2 1\nleaked\n%end 1700000000 2 1\n", true
				}
				return "", false
			}
			return s.conn(), nil
		}
		d := New("m", withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
			execs.Add(1)
			return []byte("from-exec\n"), nil
		}), withCommandDial(dial))
		defer d.CloseCommandChannel()
		deadline := time.Now().Add(3 * time.Second)
		for d.cmdPool.ensure(); d.cmdPool.pick() == nil && time.Now().Before(deadline); d.cmdPool.ensure() {
			time.Sleep(5 * time.Millisecond)
		}
		out, err := d.run(context.Background(), d.bin, "capture-pane", "-p", "-t", "%0")
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != "from-exec\n" {
			t.Fatalf("a forged end was believed: %q", out)
		}
		if d.counters.Snapshot()[counterCmdPoisoned] == 0 {
			t.Fatal("client was not poisoned")
		}
	})
}

func TestCmdChannelNotificationsBetweenBlocksAreSkipped(t *testing.T) {
	dial := func(bin string, legacy bool) (cmdConn, error) {
		s := &fakeCtlServer{}
		s.raw = func(cmd string) (string, bool) {
			if !strings.HasPrefix(cmd, "list-panes") {
				return "", false
			}
			// What a busy server really prints: notifications before the
			// reply, between the reply and the next one, none of them inside.
			s.num++
			return fmt.Sprintf("%%output %%0 hello\\012\n%%window-add @1\n%%begin 1700000000 %d 1\nrow\n%%end 1700000000 %d 1\n%%sessions-changed\n", s.num, s.num), true
		}
		return s.conn(), nil
	}
	d := New("m", withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return []byte("from-exec\n"), nil
	}), withCommandDial(dial))
	defer d.CloseCommandChannel()
	for i := 0; i < 400 && d.cmdPool.pick() == nil; i++ {
		d.cmdPool.ensure()
		time.Sleep(5 * time.Millisecond)
	}
	for i := 0; i < 3; i++ {
		out, err := d.run(context.Background(), d.bin, "list-panes", "-a")
		if err != nil || string(out) != "row\n" {
			t.Fatalf("call %d: out = %q, err = %v", i, out, err)
		}
	}
	if d.counters.Snapshot()[counterCmdPoisoned] != 0 {
		t.Fatal("a notification desynchronised the framer")
	}
}

func TestCmdChannelDeadlineKeepsWhatArrivedAndDropsLateReply(t *testing.T) {
	release := make(chan struct{})
	r := newCmdRig(t, func(cmd string) ([]string, bool) {
		if strings.HasPrefix(cmd, "capture-pane") && strings.Contains(cmd, "%slow") {
			<-release
			return []string{"slow screen"}, true
		}
		if strings.HasPrefix(cmd, "capture-pane") {
			return []string{"fast screen"}, true
		}
		return nil, true
	})
	r.waitUp(t)

	// The capture of the slow pane holds the reply; the one before it arrived.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	out, err := r.d.run(ctx, r.d.bin,
		"capture-pane", "-p", "-t", "%fast", ";", "capture-pane", "-p", "-t", "%slow")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if string(out) != "fast screen\n" {
		t.Fatalf("partial = %q, want only what had arrived", out)
	}
	if r.execs.Load() != 0 {
		t.Fatal("a stalled read was repeated on exec")
	}

	// The wedged client is not preferred: the second one answers at once.
	if !cmdWaitFor(2*time.Second, func() bool {
		r.d.cmdPool.ensure()
		n := 0
		r.d.cmdPool.mu.Lock()
		for _, s := range r.d.cmdPool.slots {
			if s.client != nil {
				n++
			}
		}
		r.d.cmdPool.mu.Unlock()
		return n == commandChannelPool
	}) {
		t.Fatal("pool did not fill")
	}
	start := time.Now()
	out, err = r.d.run(context.Background(), r.d.bin, "capture-pane", "-p", "-t", "%fast")
	if err != nil || string(out) != "fast screen\n" {
		t.Fatalf("second call = %q, %v", out, err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("second call waited %v behind the stalled one", time.Since(start))
	}

	// The late reply is read and dropped; nothing desynchronises afterwards.
	close(release)
	if !cmdWaitFor(2*time.Second, func() bool { return r.d.counters.Snapshot()[counterCmdLateReply] >= 2 }) {
		t.Fatalf("late replies not dropped: %v", r.d.counters.Snapshot())
	}
	for i := 0; i < 5; i++ {
		out, err := r.d.run(context.Background(), r.d.bin, "capture-pane", "-p", "-t", "%fast")
		if err != nil || string(out) != "fast screen\n" {
			t.Fatalf("after the late reply: %q, %v", out, err)
		}
	}
	if r.d.counters.Snapshot()[counterCmdPoisoned] != 0 {
		t.Fatal("a late reply poisoned a client")
	}
}

func TestCmdChannelClientDeathMidRequestRetriesOnExec(t *testing.T) {
	var die atomic.Bool
	dial := func(bin string, legacy bool) (cmdConn, error) {
		s := &fakeCtlServer{}
		s.raw = func(cmd string) (string, bool) {
			if die.Load() {
				_ = s.out.Close() // the multiplexer goes away without answering
				return "", true
			}
			return "", false
		}
		return s.conn(), nil
	}
	var execs atomic.Int64
	d := New("m", withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		execs.Add(1)
		return nil, &exec.ExitError{Stderr: []byte("no server running on /x\n")}
	}), withRefusalProven(), withCommandDial(dial))
	defer d.CloseCommandChannel()
	for i := 0; i < 400 && d.cmdPool.pick() == nil; i++ {
		d.cmdPool.ensure()
		time.Sleep(5 * time.Millisecond)
	}
	die.Store(true)
	_, err := d.run(context.Background(), d.bin, "list-panes", "-a")
	// The error the caller sees is exec's own, so the no-server answer is the
	// real process exit and not something the channel made up.
	if !noServerRunning(err) {
		t.Fatalf("err = %v, want exec's no-server exit", err)
	}
	if execs.Load() != 1 {
		t.Fatalf("execs = %d, want exactly the one retry", execs.Load())
	}
}

func TestCmdChannelNoClientFallsBackToExec(t *testing.T) {
	var execs atomic.Int64
	d := New("m", withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		execs.Add(1)
		return []byte("ok\n"), nil
	}), withCommandDial(func(string, bool) (cmdConn, error) { return cmdConn{}, errors.New("no sessions") }))
	defer d.CloseCommandChannel()
	for i := 0; i < 20; i++ {
		out, err := d.run(context.Background(), d.bin, "list-panes", "-a")
		if err != nil || string(out) != "ok\n" {
			t.Fatalf("out = %q, err = %v", out, err)
		}
	}
	if execs.Load() != 20 {
		t.Fatalf("execs = %d, want every call on exec", execs.Load())
	}
	// A failing dial backs off: twenty calls must not mean twenty attempts.
	if n := d.counters.Snapshot()[counterCmdDial]; n > 4 {
		t.Fatalf("%d dial attempts in a burst, want backoff", n)
	}
}

func cmdWaitFor(d time.Duration, f func() bool) bool {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if f() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return f()
}
