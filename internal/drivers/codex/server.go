package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/procgroup"
)

// clientName is how this service names itself to the server, which repeats it in
// front of its own version.
const clientName = "muster"

// maxLine bounds one message of the server. A sign-in's are a few hundred bytes.
const maxLine = 4 << 20

// server is one app-server process on one seat, spoken to in JSON-RPC, a message a
// line and without its version field, on its standard input and output. This one is for signing in: it has no
// thread, no keeper and no journal, so nothing records the code (ADR 901 § 1).
type server struct {
	cmd   *exec.Cmd
	group *procgroup.Group
	stdin io.WriteCloser
	// signedIn carries the notices that a sign-in ended.
	signedIn chan loginCompleted
	// done is closed when the process has ended and all it wrote was read.
	done chan struct{}

	mu      sync.Mutex
	last    int64
	waiting map[int64]chan message
}

type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

// rpcError is a refusal by the server. Its message is the server's own text, which
// can hold an address of the provider or a path: it is matched and never passed on.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("the server refused the call (%d)", e.Code) }

type loginCompleted struct {
	LoginID string `json:"loginId"`
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

var (
	errServerGone    = errors.New("the server stopped")
	errServerVersion = errors.New("the server is not of the pinned version")
)

// seatEnv is the whole environment of a server: built, never inherited, so no
// credential of the service and no setting of a person's own Codex reaches it.
func seatEnv(dir string) []string {
	path := "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	if runtime.GOOS == "darwin" {
		path = "/opt/homebrew/bin:" + path
	}
	env := []string{
		"PATH=" + path,
		"HOME=" + filepath.Join(dir, homeName),
		"CODEX_HOME=" + filepath.Join(dir, codexName),
		"TMPDIR=" + filepath.Join(dir, tmpName),
	}
	if lang := os.Getenv("LANG"); lang != "" {
		env = append(env, "LANG="+lang)
	}
	return env
}

// startServer starts the package's server on the seat at dir and shakes hands. A
// server that does not name the pinned version is stopped.
func startServer(ctx context.Context, pkg, dir string, stop time.Duration) (*server, error) {
	cmd := exec.Command(filepath.Join(pkg, filepath.FromSlash(serverProgram)), "--listen", "stdio://")
	cmd.Dir = filepath.Join(dir, homeName)
	cmd.Env = seatEnv(dir)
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
	s := &server{cmd: cmd, stdin: stdin, signedIn: make(chan loginCompleted, 4), done: make(chan struct{}),
		waiting: map[int64]chan message{}}
	if s.group, err = procgroup.Attach(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	go s.read(stdout)
	if err := s.handshake(ctx); err != nil {
		s.stop(stop)
		return nil, err
	}
	return s, nil
}

func (s *server) handshake(ctx context.Context) error {
	var hello struct {
		UserAgent string `json:"userAgent"`
	}
	err := s.call(ctx, "initialize", map[string]any{"clientInfo": map[string]string{
		"name": clientName, "title": "Muster", "version": fleet.SelfBuild().Short()}}, &hello)
	if err != nil {
		return err
	}
	// "muster/0.180.0 (Ubuntu …) …"
	if first, _, _ := strings.Cut(hello.UserAgent, " "); first != clientName+"/"+PinnedVersion {
		return errServerVersion
	}
	return s.write(message{Method: "initialized"})
}

// read takes the server's messages until it closes its output, then reaps it.
func (s *server) read(stdout io.Reader) {
	in := bufio.NewScanner(stdout)
	in.Buffer(make([]byte, 0, 64<<10), maxLine)
	for in.Scan() {
		var m message
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		s.take(m)
	}
	if in.Err() != nil {
		// A line over the bound: nothing after it can be read.
		_ = s.group.Kill()
	}
	_ = s.cmd.Wait()
	close(s.done)
}

func (s *server) take(m message) {
	switch {
	case m.Method != "" && m.ID != nil:
		// The server asks for something. Nothing it can ask is served here, and an
		// unanswered request would hold it up.
		_ = s.write(message{ID: m.ID, Error: &rpcError{Code: -32601, Message: "not served"}})
	case m.Method == "account/login/completed":
		var c loginCompleted
		if json.Unmarshal(m.Params, &c) == nil {
			select {
			case s.signedIn <- c:
			default: // more of them than one attempt can have
			}
		}
	case m.Method == "":
		var id int64
		if json.Unmarshal(m.ID, &id) != nil {
			return
		}
		s.mu.Lock()
		answer := s.waiting[id]
		delete(s.waiting, id)
		s.mu.Unlock()
		if answer != nil {
			answer <- m
		}
	}
}

func (s *server) write(m message) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.stdin.Write(append(raw, '\n'))
	return err
}

// call sends one request and waits for its answer, ctx, or the server's end.
func (s *server) call(ctx context.Context, method string, params, into any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	answer := make(chan message, 1)
	s.mu.Lock()
	s.last++
	id := s.last
	s.waiting[id] = answer
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiting, id)
		s.mu.Unlock()
	}()
	if err := s.write(message{ID: json.RawMessage(fmt.Sprint(id)), Method: method, Params: raw}); err != nil {
		return errServerGone
	}
	select {
	case m := <-answer:
		switch {
		case m.Error != nil:
			return m.Error
		case into == nil:
			return nil
		}
		return json.Unmarshal(m.Result, into)
	case <-s.done:
		return errServerGone
	case <-ctx.Done():
		return ctx.Err()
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
