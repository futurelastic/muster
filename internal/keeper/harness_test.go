//go:build unix

package keeper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/filelock"
)

// Services, keepers and agents in these tests are real processes: the test
// binary run again (acceptance oracle, #890).

// requireIntegration, set by the CI jobs that must run the real-process tests,
// turns a refused socket into a failure. Without it (a session's sandbox refuses
// every unix socket) those tests skip; with it a host that cannot serve a socket
// cannot report a green run that did nothing.
var requireIntegration = os.Getenv("MUSTER_KEEPER_INTEGRATION") == "1"

// The modes the test binary is run again in, besides the keeper's own two.
const (
	argAgent   = "__agent"   // the scripted agent
	argService = "__service" // a service that starts a keeper and attaches
	argHolder  = "__holder"  // starts an agent held, and never releases it
)

// offers99 at the end of the executable's name makes a keeper that offers only a
// protocol no client here speaks.
const offers99 = "-offers-99"

// seesNothing at the end of the executable's name makes a keeper whose list of the
// processes below it is empty, as where /proc does not show them.
const seesNothing = "-sees-nothing"

// losesFolder at the end of the executable's name makes a keeper whose directory is
// removed between the opening of its lock file and the locking.
const losesFolder = "-loses-folder"

func TestMain(m *testing.M) {
	if strings.HasSuffix(os.Args[0], losesFolder) {
		acquire = func(path string) (*filelock.Guard, error) {
			g, err := filelock.Acquire(path)
			return g, errors.Join(err, os.RemoveAll(filepath.Dir(path)))
		}
	}
	if strings.HasSuffix(os.Args[0], offers99) {
		protocols = []int{99}
	}
	if strings.HasSuffix(os.Args[0], seesNothing) {
		seeNothing()
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case KeeperArg:
			os.Exit(KeeperMain(os.Stdin, os.Stdout))
		case KeeperExecArg:
			os.Exit(ExecMain())
		case argAgent:
			os.Exit(agentMain())
		case argService:
			os.Exit(serviceMain())
		case argHolder:
			os.Exit(holderMain())
		}
	}
	os.Exit(m.Run())
}

// ---- The scripted agent.

// agentMain does what AGENT says and keeps a ledger of its own: <LEDGER>.in is
// every line it read and <LEDGER>.out every line it wrote, byte for byte.
//
//	echo      copies each line back; "go N" is answered with N lines and "done"
//	gated     the same, but reads nothing until the file GATE exists
//	say       writes the content of the file SAY once it exists, then echoes
//	files     writes the files OUT and ERR to its two outputs, then echoes
//	exits     the same, and exits 3
//	stubborn  ignores the end of its input and SIGTERM
//	leaves    starts a stubborn process in its own group, then exits
//	scatters  starts a process that is out of every group of the agent's, with a
//	          child that is too, and exits 3 once the file GATE exists
//	detached  is that process
//
// With HEADLESS set, stubborn and detached end their main thread and go on in others.
//
//	touch     makes the file TOUCH and exits
func agentMain() int {
	mode := os.Getenv("AGENT")
	switch mode {
	case "stubborn":
		signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		if p := os.Getenv("PIDFILE"); p != "" {
			writePid(p)
		}
		stay()
		return 0
	case "leaves":
		exe, _ := os.Executable()
		c := exec.Command(exe, argAgent)
		c.Env = []string{"AGENT=stubborn", "PIDFILE=" + os.Getenv("PIDFILE")}
		if err := c.Start(); err != nil {
			return 1
		}
		waitFor(func() bool { b, _ := os.ReadFile(os.Getenv("PIDFILE")); return len(b) > 0 })
		return 0
	case "scatters", "detached":
		exe, _ := os.Executable()
		c := exec.Command(exe, argAgent)
		c.Dir = "/"
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		first := os.Getenv("PIDFILE")
		c.Env = []string{"AGENT=detached", "PIDFILE=" + first + ".child", "HEADLESS=" + os.Getenv("HEADLESS")}
		if mode == "detached" {
			signal.Ignore(syscall.SIGTERM)
			c.Env = []string{"AGENT=stubborn", "PIDFILE=" + first, "HEADLESS=" + os.Getenv("HEADLESS")}
			first = first[:len(first)-len(".child")]
		}
		if err := c.Start(); err != nil {
			return 1
		}
		if mode == "detached" {
			waitFor(func() bool { b, _ := os.ReadFile(first + ".child"); return len(b) > 0 })
			writePid(first)
			stay()
		}
		waitFor(func() bool { return exists(os.Getenv("GATE")) })
		return 3
	case "touch":
		_ = os.WriteFile(os.Getenv("TOUCH"), nil, 0o600)
		return 0
	case "gated":
		waitFor(func() bool { return exists(os.Getenv("GATE")) })
	}

	ledger := func(dir string, b []byte) {
		if p := os.Getenv("LEDGER"); p != "" {
			f, err := os.OpenFile(p+dir, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err == nil {
				_, _ = f.Write(b)
				_ = f.Close()
			}
		}
	}
	say := func(b []byte) {
		ledger(".out", b)
		_, _ = os.Stdout.Write(b)
	}
	switch mode {
	case "say":
		go func() {
			waitFor(func() bool { return exists(os.Getenv("SAY")) })
			b, _ := os.ReadFile(os.Getenv("SAY"))
			say(b)
		}()
	case "files", "exits":
		out, _ := os.ReadFile(os.Getenv("OUT"))
		errs, _ := os.ReadFile(os.Getenv("ERR"))
		_, _ = os.Stderr.Write(errs)
		say(out)
		if mode == "exits" {
			return 3
		}
	}
	r := bufio.NewReaderSize(os.Stdin, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return 0
		}
		ledger(".in", line)
		if n, ok := bytes.CutPrefix(line, []byte("go ")); ok {
			count, _ := strconv.Atoi(string(bytes.TrimSpace(n)))
			for i := 0; i < count; i++ {
				say([]byte(fmt.Sprintf("line %d %s\n", i, strings.Repeat("x", i%97))))
				time.Sleep(200 * time.Microsecond)
			}
			say([]byte("done\n"))
			continue
		}
		say(line)
	}
}

// writePid puts this process's pid at path whole: it is written beside the path and
// renamed, so a test that sees the file never reads it empty (#975).
func writePid(path string) {
	tmp := path + ".tmp"
	if os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

// endMainThread ends the main thread and nothing else, where a test sets it.
var endMainThread = func() {}

// stay keeps an agent running until it is killed.
func stay() {
	if os.Getenv("HEADLESS") == "1" {
		endMainThread()
	}
	time.Sleep(time.Hour)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// waitFor polls until cond holds or 20 seconds pass.
func waitFor(cond func() bool) bool {
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// ---- A service.

// seen is one frame as a service received it, one line in its log.
type seen struct {
	K    string
	S    uint64
	ID   string
	Body []byte
}

// serviceMain starts a keeper, attaches, sends the lines in SENDS and logs what
// it receives until it is killed.
func serviceMain() int {
	exe, _ := os.Executable()
	dir := os.Getenv("DIR")
	_, err := Start(StartOptions{
		Dir: dir, Socket: os.Getenv("SOCKET"), Argv: []string{exe, argAgent},
		Env: []string{"AGENT=echo", "LEDGER=" + os.Getenv("LEDGER")},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cl, err := Attach(dir, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for i, line := range strings.Split(os.Getenv("SENDS"), ",") {
		if err := cl.Send(fmt.Sprintf("a%d", i), []byte(line), nil, nil); err != nil {
			return 1
		}
	}
	log, err := os.OpenFile(os.Getenv("LOG"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 1
	}
	for {
		f, body, err := cl.Next()
		if err != nil {
			return 1
		}
		if f.S == 0 {
			continue
		}
		b, _ := json.Marshal(seen{K: f.K, S: f.S, ID: f.ID, Body: body})
		_, _ = log.Write(append(b, '\n'))
	}
}

// holderMain starts an agent held, says so, and waits to be killed.
func holderMain() int {
	exe, _ := os.Executable()
	a, err := startAgent(execSpec{Argv: []string{exe, argAgent}, Env: []string{"AGENT=touch", "TOUCH=" + os.Getenv("TOUCH")}})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(a.info.Pid)
	time.Sleep(time.Hour)
	return 0
}

// ---- Starting and stopping.

// needSockets skips a real-process test where no unix socket can be made, and
// fails it when the run must not skip.
func needSockets(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("unix", testSocket(t))
	if err == nil {
		_ = ln.Close()
		return
	}
	if errors.Is(err, fs.ErrPermission) && !requireIntegration {
		t.Skip("unix sockets are not permitted here; set MUSTER_KEEPER_INTEGRATION=1 to require them")
	}
	t.Fatalf("this host refuses a unix socket: %v", err)
}

func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// tempDir is t.TempDir with a short name, for paths that end up in a socket.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// testSocket is a socket path of its own for every caller: a keeper removes its
// socket when it ends, so two keepers that shared a path would take it from each
// other.
func testSocket(t *testing.T) string {
	t.Helper()
	p := filepath.Join(tempDir(t), "s")
	if len(p) > socketPathMax {
		t.Fatalf("the temporary directory is too long for a unix socket (%d > %d): set TMPDIR", len(p), socketPathMax)
	}
	return p
}

// keeperOptions are the options of a keeper whose agent runs in the given mode.
func keeperOptions(t *testing.T, dir, mode string, cfg Config, env ...string) StartOptions {
	t.Helper()
	return StartOptions{
		Dir: dir, Socket: testSocket(t),
		Argv: []string{testExe(t), argAgent}, Env: append([]string{"AGENT=" + mode}, env...),
		Config: cfg,
	}
}

// start starts a keeper and has it stopped, with its agent, when the test ends.
func start(t *testing.T, opt StartOptions) *Handle {
	t.Helper()
	needSockets(t)
	h, err := Start(opt)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := Stop(h.Dir); err != nil {
			t.Errorf("Stop at the end of the test: %v", err)
		}
		if h.Run.Agent != nil && !waitGroupEmpty(h.Run.Agent.Pgrp, 5*time.Second) {
			t.Errorf("the agent's group outlived the keeper")
			endGroup(h.Run.Agent.Pgrp, 0)
		}
	})
	return h
}

func startMode(t *testing.T, dir, mode string, cfg Config, env ...string) *Handle {
	t.Helper()
	return start(t, keeperOptions(t, dir, mode, cfg, env...))
}

func attach(t *testing.T, dir string, from uint64) *Client {
	t.Helper()
	cl, err := Attach(dir, from)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

func send(t *testing.T, cl *Client, id, line string) {
	t.Helper()
	if err := cl.Send(id, []byte(line), nil, nil); err != nil {
		t.Fatalf("send %s: %v", id, err)
	}
}

// got is one frame a test received.
type got struct {
	Frame
	body []byte
}

func (g got) String() string {
	b, _ := json.Marshal(g.Frame)
	return fmt.Sprintf("%s %.60q", b, g.body)
}

// until reads frames up to and including the first that want accepts, and fails
// the test when the stream ends or 20 seconds pass before that.
func until(t *testing.T, cl *Client, what string, want func(got) bool) []got {
	t.Helper()
	var all []got
	_ = cl.c.SetReadDeadline(time.Now().Add(20 * time.Second))
	defer cl.c.SetReadDeadline(time.Time{})
	for {
		f, body, err := cl.Next()
		if err != nil {
			t.Fatalf("waiting for %s: %v; received %v", what, err, all)
		}
		all = append(all, got{f, body})
		if want(all[len(all)-1]) {
			return all
		}
	}
}

func kind(k string) func(got) bool { return func(g got) bool { return g.K == k } }

func outLine(line string) func(got) bool {
	return func(g got) bool { return g.K == kOut && string(g.body) == line }
}

func last(all []got) got { return all[len(all)-1] }

// bodies joins the bodies of one kind of record, each with its LF back, the way
// the agent's ledger has them.
func bodies(all []got, k string) []byte {
	var b []byte
	for _, g := range all {
		if g.K == k {
			b = append(append(b, g.body...), '\n')
		}
	}
	return b
}

// whereOnDisk names the files under dir that hold b.
func whereOnDisk(t *testing.T, dir string, b string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(p)
		if bytes.Contains(data, []byte(b)) {
			found = append(found, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func running(t *testing.T, pid int) bool {
	t.Helper()
	_, err := processStart(pid)
	if err != nil && !errors.Is(err, errNoProcess) {
		t.Fatal(err)
	}
	return err == nil
}

// killKeeper ends a keeper the hard way and waits until its lock is free.
func killKeeper(t *testing.T, h *Handle) {
	t.Helper()
	if err := syscall.Kill(h.Run.Keeper.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if free, err := waitLockFree(h.Dir, 10*time.Second); err != nil || !free {
		t.Fatalf("the lock of a killed keeper is not free: %v", err)
	}
}
