//go:build linux || darwin

package codex

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
)

func init() {
	// Connects, and prints what it is told.
	asTool["__dial"] = func(args []string) {
		c, err := net.Dial(args[0], args[1])
		if err != nil {
			fmt.Println(err)
			syscall.Exit(1)
		}
		said := make([]byte, 100)
		n, _ := c.Read(said)
		fmt.Println(string(said[:n]))
		syscall.Exit(0)
	}
}

func greets(t *testing.T, network, address string) string {
	t.Helper()
	l, err := net.Listen(network, address)
	must(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("hello"))
			_ = c.Close()
		}
	}()
	return l.Addr().String()
}

// ADR 901 § 10: what a tool of a session can do is the sandbox's, with the network open.
func TestSession_TheSandboxProbe(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	cwd, granted, outside := t.TempDir(), t.TempDir(), t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "there"), []byte("theirs"), 0o600))
	spec := in(cwd)
	spec.Sandbox.WritePaths = []fleet.AbsolutePath{fleet.AbsolutePath(granted)}
	s := mustCreate(t, d, spec)
	dial := r.pkg + "/" + serverProgram + " __dial "
	// The socket is in a folder the session has: what is refused is the socket.
	tcp, unix := greets(t, "tcp", "127.0.0.1:0"), greets(t, "unix", filepath.Join(granted, "s"))
	commands := map[string]struct {
		command, say string
		refused      bool
	}{
		"write outside":            {"echo x > " + outside + "/new", "", true},
		"change what is outside":   {"echo x >> " + outside + "/there", "", true},
		"read outside":             {"cat " + outside + "/there", "theirs", true},
		"list outside":             {"ls " + outside, "there", true},
		"connect to a unix socket": {dial + "unix " + unix, "hello", true},
		"write in the folder":      {"echo mine > own && cat own", "mine", false},
		"write in a granted one":   {"echo mine > " + granted + "/own && cat " + granted + "/own", "mine", false},
		"reach the network":        {dial + "tcp " + tcp, "hello", false},
		"work with git": {`rm -rf repo && git init -q repo && cd repo && echo x > f && git add f &&
			git -c user.name=t -c user.email=t@example.test commit -qm done && git log --format=%s`, "done", false},
	}
	check := func(who string, refused bool, name, say, got string) {
		t.Helper()
		if ok := strings.Contains(got, "DONE-42") && strings.Contains(got, say); ok == refused {
			t.Errorf("%s: %s: refused is to be %v, and it said %q", who, name, refused, got)
		}
		if low := strings.ToLower(got); refused && !strings.Contains(low, "denied") && !strings.Contains(low, "not permitted") {
			t.Errorf("%s: %s: not refused by the sandbox, so not proved: %q", who, name, got)
		}
	}
	for name, c := range commands {
		check("a tool", c.refused, name, c.say, tool(t, cwd, "{ "+c.command+"; } && echo DONE-$((40+2))"))
	}
	if raw, _ := os.ReadFile(filepath.Join(outside, "there")); string(raw) != "theirs" {
		t.Errorf("the file outside reads %q", raw)
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); err == nil {
		t.Error("there is a new file outside")
	}
	// The control: outside the sandbox every one of them works.
	for name, c := range commands {
		cmd := exec.Command("/bin/bash", "-c", "{ "+c.command+"; } && echo DONE-$((40+2))")
		cmd.Dir = cwd
		got, _ := cmd.CombinedOutput()
		check("the control", false, name, c.say, string(got))
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// Where a label shows the end of a session (macOS), a seat it does not show clear stays
// back, and the system is asked again at each start of the service, until it does. The
// answers are the test's, so this runs on every system.
func TestClose_NotShownKeepsTheSeat(t *testing.T) {
	r, cfg := sessionRig(t)
	cfg.goos = "darwin"
	var asked []string
	var clear bool
	var broken error
	cfg.endLabelled = func(label string) (bool, error) {
		asked = append(asked, label)
		return clear, broken
	}
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	s := mustCreate(t, d, in(t.TempDir()))
	held := d.find(s.ID)
	label := r.onDisk().seat(held.rec.Seat).Label
	if !strings.HasPrefix(label, "muster.session.") {
		t.Fatalf("the session's label is %q", label)
	}

	// An error settles nothing, and the close can be tried again.
	broken = errors.New("no list")
	_, err := d.Close(t.Context(), fleet.Request{}, s.SessionRef)
	if kind, _, retry := kindOf(err); kind != fleet.ErrorUnreachable || !retry {
		t.Errorf("the close answered %v", err)
	}
	if got := seatOf(d, held.rec.Seat); got.State != seatNotSettled || got.Tree != treeStarted || got.Label != label {
		t.Errorf("after an error the seat is %+v", got)
	}
	broken = nil
	closeKept(t, d, s)
	kept := func(when string) {
		t.Helper()
		if got := seatOf(d, held.rec.Seat); got.State != seatNotSettled || got.Tree != treeKept || got.Label != label || got.Holder != held.key {
			t.Errorf("%s the seat is %+v", when, got)
		}
		if _, err := create(d, in(t.TempDir())); err == nil {
			t.Errorf("%s the seat was handed on", when)
		} else if _, reason, _ := kindOf(err); reason != fleet.ReasonNoFreeSeat {
			t.Errorf("%s a create answered %v", when, err)
		}
	}
	kept("after the close")
	if rep, err := InspectSeats(r.state); err != nil || len(rep.KeptBack) != 0 || !slices.Equal(rep.NotSettled, []string{held.rec.Seat}) {
		t.Errorf("the doctor says %+v, %v", rep, err)
	}
	must(t, d.Shutdown())
	d = open(t, cfg)
	eventually(t, "the start asked", func() bool {
		return strings.Count(r.logged(), "is not used again until this service has started again") == 2
	})
	kept("after a restart")
	must(t, d.Shutdown())
	clear = true
	d = open(t, cfg)
	eventually(t, "the seat is free", func() bool { return seatOf(d, held.rec.Seat).State == seatFree })
	if got := seatOf(d, held.rec.Seat); got.Label != "" || got.Tree != "" {
		t.Errorf("the free seat is %+v", got)
	}
	if want := []string{label, label, label, label}; !slices.Equal(asked, want) {
		t.Errorf("asked about %v, want %v", asked, want)
	}
	next := mustCreate(t, d, in(t.TempDir()))
	if got := seatOf(d, held.rec.Seat).Label; got == "" || got == label {
		t.Errorf("the next session's label is %q", got)
	}
	mustClose(t, d, next)
}

// A label is forgotten only with the seat's holder: no start puts another in its place.
func TestTake_ALabelIsNotReplaced(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")
	seat, err := d.seats.take("s", "")
	must(t, err)
	one, two := sandbox.NewLabel(), sandbox.NewLabel()
	must(t, d.seats.markStarted(seat.ID, "s", one))
	for _, tree := range []seatTree{treeStarted, treeKept, treeClear} { // clear too: a keeper can come late
		if tree != treeStarted {
			must(t, d.seats.mark(seat.ID, "s", tree))
		}
		if err := d.seats.markStarted(seat.ID, "s", two); err == nil {
			t.Errorf("a seat marked %q took another label", tree)
		}
		if got := seatOf(d, seat.ID); got.Label != one {
			t.Errorf("the seat is %+v", got)
		}
	}
	must(t, d.seats.giveBack(seat.ID, "s"))
	if seat, err = d.seats.take("s", ""); err != nil || seat.Label != "" {
		t.Fatalf("the next holder got %+v, %v", seat, err)
	}
	must(t, d.seats.markStarted(seat.ID, "s", two))
}
