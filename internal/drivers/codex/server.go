package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/futurelastic/muster/internal/procgroup"
)

// maxLine bounds one message of the server. A sign-in's are a few hundred bytes.
const maxLine = 4 << 20

// server is one app-server process on one seat, with its pipes in this process. It is
// for signing in: it has no thread, no keeper and no journal, so nothing records the
// code (ADR 901 § 1).
type server struct {
	*conn
	cmd   *exec.Cmd
	group *procgroup.Group
	stdin io.WriteCloser
	// signedIn carries the notices that a sign-in ended.
	signedIn chan loginCompleted
}

type loginCompleted struct {
	LoginID string `json:"loginId"`
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

// startServer starts the package's server on the seat at dir and shakes hands. A
// server that does not name the pinned version is stopped. c is nil but in `muster compat`.
func startServer(ctx context.Context, pkg, dir string, stop time.Duration, c *candidate) (*server, error) {
	cmd := exec.Command(filepath.Join(pkg, filepath.FromSlash(serverProgram)), "--listen", "stdio://")
	cmd.Dir = filepath.Join(dir, homeName)
	env := seatEnv(dir)
	c.addEnv(env)
	cmd.Env = envList(env)
	procgroup.Prepare(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s := &server{cmd: cmd, stdin: stdin, signedIn: make(chan loginCompleted, 4)}
	var writing sync.Mutex
	s.conn = newConn(func(_ int64, l line) error {
		writing.Lock()
		defer writing.Unlock()
		_, err := stdin.Write(append(l.raw, '\n'))
		return err
	}, s.heard)
	s.version = c.runs()
	if s.group, err = procgroup.Attach(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	go s.read(stdout)
	if err := s.handshake(ctx, nil); err != nil {
		s.stop(stop)
		return nil, err
	}
	return s, nil
}

// read takes the server's messages until it closes its output, then reaps it.
func (s *server) read(stdout io.Reader) {
	in := bufio.NewScanner(stdout)
	in.Buffer(make([]byte, 0, 64<<10), maxLine)
	for in.Scan() {
		s.take(in.Bytes())
	}
	if in.Err() != nil {
		// A line over the bound: nothing after it can be read.
		_ = s.group.Kill()
	}
	_ = s.cmd.Wait()
	close(s.done)
}

func (s *server) heard(m message) {
	var c loginCompleted
	if m.Method != "account/login/completed" || json.Unmarshal(m.Params, &c) != nil {
		return
	}
	select {
	case s.signedIn <- c:
	default: // more of them than one attempt can have
	}
}

// stop ends the server: closing its input ends it cleanly (measured), and after
// grace its whole process group is killed. It returns once the process is gone.
func (s *server) stop(grace time.Duration) {
	_ = s.stdin.Close()
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-s.done:
	case <-t.C:
	}
	_ = s.group.Kill() // also what it may have started and left
	<-s.done
	_ = s.group.Close()
}
