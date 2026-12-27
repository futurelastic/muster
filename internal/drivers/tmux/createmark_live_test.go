//go:build !windows

package tmux

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// muster #757: what adoption rests on, measured on a real multiplexer rather
// than assumed. The mark of a create must come back whole from the start
// command of its session, a second new-session of a name must be refused in
// words the driver reads as a duplicate, and a killed client must leave an
// outcome the driver reads as unknown.
func TestCreateMarkLiveRealMultiplexer(t *testing.T) {
	r := newServerRig(t)
	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name))
	dir := t.TempDir()
	ctx := context.Background()

	start := func(ctx context.Context, name string, argv []string) (string, error) {
		record := filepath.Join(dir, "env-"+randomNonce())
		full := loginWrap("/bin/sh", record, "", dir, argv)
		_, err := d.newSession(ctx, name, append([]string{"new-session", "-d", "-s", name, "-c", dir, "--"}, full...))
		return filepath.Base(record), err
	}
	long := []string{"sleep", "600"}
	for i := range 200 {
		long = append(long, "--an-argument-of-some-length="+strconv.Itoa(i))
	}
	marks := map[string]string{}
	for name, argv := range map[string][]string{
		"plain": {"sleep", "600"},
		// The long and the confined shapes run a shell that only holds the
		// arguments.
		"long":     append([]string{"/bin/sh", "-c", "sleep 600", "x"}, long...),
		"confined": {"/bin/sh", "-c", "sleep 600", "x", "-p", "(version 1)\n(deny default)\n(allow file-read* (subpath \"/a b\"))", "--", "agent"},
	} {
		mark, err := start(ctx, name, argv)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		marks[name] = mark
		hit, err := d.lookForStarted(ctx, idemRecord{Attempts: []idemAttempt{{Mark: mark, Name: name}}})
		if err != nil || hit == nil || hit.name != name || hit.created.IsZero() {
			t.Errorf("%s: the mark was not found: %+v, %v", name, hit, err)
		}
	}
	// The service reads over persistent control clients by default, so the
	// start commands have to come back whole over one of those too.
	ch := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithCommandChannel())
	t.Cleanup(ch.CloseCommandChannel)
	if !cmdWaitFor(10*time.Second, func() bool {
		before := ch.counters.Snapshot()[counterCmdRequest]
		_, _ = ch.lookForStarted(ctx, idemRecord{Attempts: []idemAttempt{{Mark: "env-nobody"}}})
		return ch.counters.Snapshot()[counterCmdRequest] > before
	}) {
		t.Fatal("the lookup never went over a control client")
	}
	for name, mark := range marks {
		hit, err := ch.lookForStarted(ctx, idemRecord{Attempts: []idemAttempt{{Mark: mark, Name: name}}})
		if err != nil || hit == nil || hit.name != name {
			t.Errorf("%s over a control client: the mark was not found: %+v, %v", name, hit, err)
		}
	}
	if hit, err := d.lookForStarted(ctx, idemRecord{Attempts: []idemAttempt{{Mark: "env-nobody", Name: "plain"}}}); err != nil || hit != nil {
		t.Errorf("a mark no session holds: %+v, %v; want absent", hit, err)
	}

	// A grouped view of a session shows its start command under a second name,
	// one that may be listed first.
	if out, err := r.mux("-L", r.name, "new-session", "-d", "-t", "plain", "-s", "a-view"); err != nil {
		t.Fatalf("grouped view: %q %v", out, err)
	}
	if hit, err := d.lookForStarted(ctx, idemRecord{Attempts: []idemAttempt{{Mark: marks["plain"], Name: "plain"}}}); err != nil || hit == nil || hit.name != "plain" {
		t.Errorf("with a grouped view listed first: %+v, %v; want the session itself", hit, err)
	}

	_, err := start(ctx, "plain", []string{"sleep", "600"})
	if err == nil {
		t.Fatal("a second session of one name was accepted")
	}
	t.Logf("duplicate name: %v", err)
	if got := classifyStart(ctx, true, err); got != startDuplicate {
		t.Errorf("classified %d, want duplicate: %v", got, err)
	}

	// A stopped server: the client is killed when its context ends, and what it
	// asked for may or may not happen once the server runs again.
	out, merr := r.mux("-L", r.name, "display-message", "-p", "#{pid}")
	pid, perr := strconv.Atoi(strings.TrimSpace(out))
	if merr != nil || perr != nil {
		t.Fatalf("server pid: %q %v %v", out, merr, perr)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGCONT) }()
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// The client hands its output to the server, so the killed call returns only
	// once the server runs again: it is resumed from here, well after the
	// deadline.
	type answer struct {
		mark string
		err  error
	}
	answered := make(chan answer, 1)
	began := time.Now()
	go func() {
		mark, err := start(short, "stalled", []string{"sleep", "600"})
		answered <- answer{mark, err}
	}()
	time.Sleep(3 * time.Second)
	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	var got answer
	select {
	case got = <-answered:
	case <-time.After(30 * time.Second):
		t.Fatal("new-session did not return after the server resumed")
	}
	if got.err == nil {
		t.Fatal("new-session succeeded past its deadline")
	}
	if outcome := classifyStart(short, true, got.err); outcome != startUnknown {
		t.Errorf("classified %d, want unknown: %v", outcome, got.err)
	}
	time.Sleep(2 * time.Second)
	mark := got.mark
	hit, err := d.lookForStarted(ctx, idemRecord{Attempts: []idemAttempt{{Mark: mark, Name: "stalled"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("killed client on a stopped server (deadline 1s, returned after %s): %v; the session appeared afterwards: %v",
		time.Since(began).Round(time.Second), got.err, hit != nil)
}
