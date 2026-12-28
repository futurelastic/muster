//go:build !windows

package e2efake

// The scripted engine behind the opencode stand-ins: sessions, turns, messages
// and asks, with no knowledge of a wire. A wire file turns these into one
// version's routes and record shapes, and stores nothing itself.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/privfs"
)

// ocWire is one version of the runtime's HTTP API over the engine.
type ocWire interface {
	// Version is what `--version` prints.
	Version() string
	// Handler serves the version's routes. Authentication is done already.
	Handler(e *ocEngine) http.Handler
}

var ocWires = map[string]ocWire{}

// registerOpencode adds a runtime played over w; a wire file calls it from init.
func registerOpencode(runtime string, w ocWire) {
	ocWires[runtime] = w
	registerRuntime(ocRuntime(runtime))
}

const (
	ocFake = "opencode"
	// ocLifetime bounds a stand-in that nothing stopped.
	ocLifetime = 3 * time.Minute

	ocStateFile   = "e2efake-state.json"
	ocWritesLog   = "writes.log"
	ocAnswersLog  = "answers.log"
	ocPidDir      = "pids"
	ocBarrierPref = "barrier-"
)

type ocSession struct {
	ID        string                     `json:"id"`
	Dir       string                     `json:"dir"`
	CreatedMs int64                      `json:"createdMs"`
	Extra     map[string]json.RawMessage `json:"extra,omitempty"`
}

const (
	ocSucceeded   = "succeeded"
	ocFailed      = "failed"
	ocInterrupted = "interrupted"
)

type ocMessage struct {
	ID          string   `json:"id"`
	Role        string   `json:"role"`
	CreatedMs   int64    `json:"createdMs"`
	CompletedMs int64    `json:"completedMs,omitempty"`
	Outcome     string   `json:"outcome,omitempty"`
	Error       *ocError `json:"error,omitempty"`
	Parts       []ocPart `json:"parts,omitempty"`
	// Posted is the prompt body a user message was made from, as it came.
	Posted json.RawMessage `json:"posted,omitempty"`
}

type ocError struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

type ocPart struct {
	Kind   string          `json:"kind"` // text or tool
	Text   string          `json:"text,omitempty"`
	CallID string          `json:"callID,omitempty"`
	Tool   string          `json:"tool,omitempty"`
	Status string          `json:"status,omitempty"`
	Output string          `json:"output,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
}

type ocAsk struct {
	ID      string   `json:"id"`
	Session string   `json:"session"`
	Kind    string   `json:"kind"`
	Tool    string   `json:"tool,omitempty"`
	Title   string   `json:"title,omitempty"`
	Options []string `json:"options,omitempty"`
	// MessageID and CallID name the tool call the ask is about, when the turn
	// has one running.
	MessageID string `json:"messageID,omitempty"`
	CallID    string `json:"callID,omitempty"`
}

type ocTurnState struct {
	ocSession
	Messages []ocMessage `json:"messages"`
	// Next is the scripted turn the next prompt plays; Rest what is left of the
	// one running now; Prompt the message that started it.
	Next   int        `json:"next"`
	Rest   []Step     `json:"rest,omitempty"`
	Prompt *ocMessage `json:"prompt,omitempty"`
	// Open is one past the index of the assistant message being written, or 0.
	Open int    `json:"open,omitempty"`
	Ask  *ocAsk `json:"ask,omitempty"`
}

type ocState struct {
	Serial   int            `json:"serial"`
	LastMs   int64          `json:"lastMs"`
	Sessions []*ocTurnState `json:"sessions"`
}

type ocEngine struct {
	mu   sync.Mutex
	path string // the state file
	st   stamp
	s    ocState
}

func newOcEngine(dataDir string, st stamp) (*ocEngine, error) {
	e := &ocEngine{path: filepath.Join(dataDir, ocStateFile), st: st}
	raw, err := os.ReadFile(e.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return e, os.MkdirAll(dataDir, 0o700)
	case err != nil:
		return nil, err
	}
	return e, json.Unmarshal(raw, &e.s)
}

// save writes the state; the caller holds mu. A stand-in that cannot keep its
// record would answer a restart with an empty one, so it dies instead.
func (e *ocEngine) save() {
	raw, err := json.Marshal(e.s)
	if err == nil {
		err = os.WriteFile(e.path+".tmp", raw, 0o600)
	}
	if err == nil {
		err = os.Rename(e.path+".tmp", e.path)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2efake: saving state: %v\n", err)
		os.Exit(3)
	}
}

func (e *ocEngine) newID(prefix string) string {
	e.s.Serial++
	return fmt.Sprintf("%s_fake%04d", prefix, e.s.Serial)
}

// now is the clock of the record: milliseconds, never twice the same.
func (e *ocEngine) now() int64 {
	ms := time.Now().UnixMilli()
	if ms <= e.s.LastMs {
		ms = e.s.LastMs + 1
	}
	e.s.LastMs = ms
	return ms
}

func (e *ocEngine) find(id string) *ocTurnState {
	for _, s := range e.s.Sessions {
		if s.ID == id {
			return s
		}
	}
	return nil
}

func (e *ocEngine) Create(dir string, extra map[string]json.RawMessage) ocSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := &ocTurnState{ocSession: ocSession{ID: e.newID("ses"), Dir: dir, CreatedMs: e.now(), Extra: extra}}
	e.s.Sessions = append(e.s.Sessions, s)
	e.save()
	return s.ocSession
}

func (e *ocEngine) Session(id string) (ocSession, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := e.find(id); s != nil {
		return s.ocSession, true
	}
	return ocSession{}, false
}

func (e *ocEngine) Sessions() []ocSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []ocSession{}
	for _, s := range e.s.Sessions {
		out = append(out, s.ocSession)
	}
	return out
}

// Update merges extra into the session's own fields.
func (e *ocEngine) Update(id string, extra map[string]json.RawMessage) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.find(id)
	if s == nil {
		return false
	}
	if s.Extra == nil {
		s.Extra = map[string]json.RawMessage{}
	}
	for k, v := range extra {
		s.Extra[k] = v
	}
	e.save()
	return true
}

func (e *ocEngine) Delete(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := len(e.s.Sessions)
	e.s.Sessions = slices.DeleteFunc(e.s.Sessions, func(s *ocTurnState) bool { return s.ID == id })
	e.save()
	return len(e.s.Sessions) < n
}

// Prompt starts the session's next scripted turn and returns the id of the
// message it made: the one the body names, else one of its own. It runs the turn
// as far as it can go before it returns, so nothing about a turn that waits on
// nothing is left to timing. False for an unknown or busy session.
func (e *ocEngine) Prompt(id string, posted json.RawMessage) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.find(id)
	if s == nil || len(s.Rest) > 0 {
		return "", false
	}
	var named struct {
		MessageID string `json:"messageID"`
		ID        string `json:"id"`
	}
	_ = json.Unmarshal(posted, &named)
	msg := ocMessage{ID: named.MessageID, Role: "user", Posted: posted}
	if msg.ID == "" {
		msg.ID = named.ID
	}
	if msg.ID == "" {
		msg.ID = e.newID("msg")
	}
	msg.CreatedMs = e.now()
	s.Prompt = &msg
	// A prompt past the script gets a turn that says nothing and ends.
	s.Rest = []Step{idle()}
	if s.Next < len(e.st.Scenario.Turns) {
		s.Rest = slices.Clone(e.st.Scenario.Turns[s.Next])
	}
	s.Next++
	e.advance(s)
	e.save()
	return msg.ID, true
}

// open returns the assistant message being written, starting one if none is.
func (e *ocEngine) open(s *ocTurnState) *ocMessage {
	if s.Open == 0 {
		s.Messages = append(s.Messages, ocMessage{ID: e.newID("msg"), Role: "assistant", CreatedMs: e.now()})
		s.Open = len(s.Messages)
	}
	return &s.Messages[s.Open-1]
}

func (e *ocEngine) closeOpen(s *ocTurnState, outcome string) {
	if s.Open == 0 {
		return
	}
	m := &s.Messages[s.Open-1]
	m.CompletedMs, m.Outcome = e.now(), outcome
	s.Open = 0
}

// advance plays the running turn until it ends or has to wait; the caller holds
// mu.
func (e *ocEngine) advance(s *ocTurnState) {
	for len(s.Rest) > 0 {
		step := s.Rest[0]
		switch step.Kind {
		case stepEcho:
			e.closeOpen(s, ocSucceeded)
			s.Messages = append(s.Messages, *s.Prompt)
		case stepAssistant:
			m := e.open(s)
			m.Parts = append(m.Parts, ocPart{Kind: "text", Text: step.Text})
		case stepToolCall:
			m := e.open(s)
			m.Parts = append(m.Parts, ocPart{Kind: "tool", CallID: e.newID("call"), Tool: step.Tool,
				Input: step.Input, Status: "running"})
		case stepToolResult:
			m := e.open(s)
			for i := range m.Parts {
				if m.Parts[i].Kind == "tool" && m.Parts[i].Status == "running" {
					m.Parts[i].Status, m.Parts[i].Output = "completed", step.Text
					break
				}
			}
		case stepError:
			m := e.open(s)
			m.Error = &ocError{Name: "APIError", Message: step.Text}
			e.closeOpen(s, ocFailed)
		case stepAsk:
			if s.Ask == nil {
				prefix := "per"
				if step.Ask == askQuestion {
					prefix = "que"
				}
				s.Ask = &ocAsk{ID: e.newID(prefix), Session: s.ID, Kind: step.Ask, Tool: step.Tool,
					Title: step.Text, Options: step.Options}
				if s.Open != 0 {
					m := s.Messages[s.Open-1]
					for _, p := range m.Parts {
						if p.Kind == "tool" && p.Status == "running" {
							s.Ask.MessageID, s.Ask.CallID = m.ID, p.CallID
						}
					}
				}
			}
			return // Answer takes the step off
		case stepBarrier:
			if _, err := os.Stat(filepath.Join(e.st.Dir, ocBarrierPref+step.Barrier)); err != nil {
				go e.awaitBarrier(s.ID, step.Barrier)
				return
			}
		case stepIdle:
			e.closeOpen(s, ocSucceeded)
			s.Rest = nil
			return
		default:
			fmt.Fprintf(os.Stderr, "e2efake: unknown step %q\n", step.Kind)
			os.Exit(3)
		}
		s.Rest = s.Rest[1:]
	}
}

// awaitBarrier resumes a turn when the test makes the barrier's file.
func (e *ocEngine) awaitBarrier(id, name string) {
	for {
		time.Sleep(5 * time.Millisecond)
		_, statErr := os.Stat(filepath.Join(e.st.Dir, ocBarrierPref+name))
		e.mu.Lock()
		s := e.find(id)
		waiting := s != nil && len(s.Rest) > 0 && s.Rest[0].Kind == stepBarrier && s.Rest[0].Barrier == name
		if waiting && statErr == nil {
			e.advance(s)
			e.save()
		}
		e.mu.Unlock()
		if !waiting || statErr == nil {
			return
		}
	}
}

func (e *ocEngine) Busy(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.find(id)
	return s != nil && len(s.Rest) > 0
}

// Messages is the session's record, oldest first.
func (e *ocEngine) Messages(id string) []ocMessage {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.find(id)
	if s == nil {
		return []ocMessage{}
	}
	return append([]ocMessage{}, s.Messages...)
}

// Asks are the pending asks of a session, or of every session for "".
func (e *ocEngine) Asks(id string) []ocAsk {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []ocAsk{}
	for _, s := range e.s.Sessions {
		if s.Ask != nil && (id == "" || s.ID == id) {
			out = append(out, *s.Ask)
		}
	}
	return out
}

// Answer resolves an ask with the runtime's word for the choice and lets the
// turn go on.
func (e *ocEngine) Answer(askID, choice string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.s.Sessions {
		if s.Ask == nil || s.Ask.ID != askID {
			continue
		}
		s.Ask = nil
		appendLine(filepath.Join(e.st.Dir, ocAnswersLog), choice)
		s.Rest = s.Rest[1:]
		e.advance(s)
		e.save()
		return true
	}
	return false
}

// AnswerQuestion answers a question with one of its options, named by its words,
// and records which one by number. False is an ask or an option that is not held.
func (e *ocEngine) AnswerQuestion(askID, label string) bool {
	for _, a := range e.Asks("") {
		if i := slices.Index(a.Options, label); a.ID == askID && a.Kind == askQuestion && i >= 0 {
			return e.Answer(askID, strconv.Itoa(i+1))
		}
	}
	return false
}

// Interrupt cuts the running turn.
func (e *ocEngine) Interrupt(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.find(id)
	if s == nil {
		return false
	}
	if s.Open != 0 {
		s.Messages[s.Open-1].Error = &ocError{Name: "MessageAbortedError", Message: "the operation was aborted"}
		e.closeOpen(s, ocInterrupted)
	}
	s.Rest, s.Ask = nil, nil
	e.save()
	return true
}

// TestOpencodeEngineBarrier: a turn waits at a barrier until the test releases
// it, which no case of the list does yet.
func TestOpencodeEngineBarrier(t *testing.T) {
	dir := t.TempDir()
	e, err := newOcEngine(filepath.Join(dir, "data"), stamp{Dir: dir,
		Scenario: turns(turn(echo(), barrier("go"), says("after"), idle()))})
	if err != nil {
		t.Fatal(err)
	}
	id := e.Create(dir, nil).ID
	if _, ok := e.Prompt(id, json.RawMessage(`{"messageID":"msg_named"}`)); !ok {
		t.Fatal("the prompt was not taken")
	}
	if got := e.Messages(id); !e.Busy(id) || len(got) != 1 || got[0].ID != "msg_named" {
		t.Fatalf("at the barrier: busy %v, messages %+v", e.Busy(id), got)
	}
	(&ocBackend{dir: dir}).Release("go")
	for deadline := time.Now().Add(waitLimit); e.Busy(id); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the released turn never ended")
		}
	}
	if got := e.Messages(id); len(got) != 2 {
		t.Fatalf("after the barrier: %+v", got)
	}
}

func appendLine(path, line string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = fmt.Fprintln(f, strings.ReplaceAll(line, "\n", " "))
		f.Close()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2efake: logging: %v\n", err)
		os.Exit(3)
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

// runOpencode is the stand-in process: `--version`, or `serve`.
func runOpencode(st stamp, args []string) int {
	w, ok := ocWires[st.Runtime]
	if !ok {
		fmt.Fprintf(os.Stderr, "e2efake: no wire for %q\n", st.Runtime)
		return 2
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println(w.Version())
		return 0
	}
	if len(args) == 0 || args[0] != "serve" {
		fmt.Fprintf(os.Stderr, "e2efake: unknown arguments %q\n", args)
		return 2
	}
	host, port := "127.0.0.1", ""
	for i := 1; i+1 < len(args); i++ {
		switch args[i] {
		case "--port":
			port = args[i+1]
		case "--hostname":
			host = args[i+1]
		}
	}
	if err := os.WriteFile(filepath.Join(st.Dir, ocPidDir, strconv.Itoa(os.Getpid())), nil, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "e2efake: %v\n", err)
		return 3
	}
	e, err := newOcEngine(os.Getenv("XDG_DATA_HOME"), st)
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2efake: %v\n", err)
		return 3
	}
	user, pass := os.Getenv("OPENCODE_SERVER_USERNAME"), os.Getenv("OPENCODE_SERVER_PASSWORD")
	routes := w.Handler(e)
	handler := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != user || p != pass {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			appendLine(filepath.Join(st.Dir, ocWritesLog), r.Method+" "+r.URL.Path+" "+string(body))
		}
		routes.ServeHTTP(rw, r)
	})
	l, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2efake: %v\n", err)
		return 1
	}
	time.AfterFunc(ocLifetime, func() { os.Exit(4) })
	_ = http.Serve(l, handler)
	return 1
}

// ocRuntime is one registered wire, played by the real driver over a real
// process.
type ocRuntime string

func (r ocRuntime) Name() string { return string(r) }

// Parallel: every case has its own state directory and its own processes, and
// most of its time is the driver looking through the machine's processes when it
// starts and stops.
func (r ocRuntime) Parallel() int { return 4 }

func (r ocRuntime) Start(t *testing.T, sc Scenario) Backend {
	t.Helper()
	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	b := &ocBackend{dir: root, state: filepath.Join(root, "state")}
	for _, d := range []string{"bin", ocPidDir} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	b.bin = placeFake(t, filepath.Join(root, "bin"), "opencode",
		stamp{Fake: ocFake, Runtime: string(r), Dir: root, Scenario: sc})
	// Registered first, so it runs last: after every driver was stopped.
	t.Cleanup(func() {
		privfs.WaitDiscards(30 * time.Second)
		var pids []int
		entries, err := os.ReadDir(filepath.Join(root, ocPidDir))
		if err != nil {
			t.Error(err)
		}
		for _, en := range entries {
			pid, err := strconv.Atoi(en.Name())
			if err != nil {
				t.Error(err)
				continue
			}
			pids = append(pids, pid)
		}
		if len(pids) == 0 {
			t.Error("no stand-in engine ever served: the case did not run over the fake")
		}
		checkNoProcessLeft(t, pids)
	})
	return b
}

type ocBackend struct {
	dir, bin, state string
}

func (b *ocBackend) Root() string                 { return b.dir }
func (b *ocBackend) RuntimeID() fleet.RuntimeId   { return opencode.DefaultRuntime }
func (b *ocBackend) CreateFields() map[string]any { return nil }

func (b *ocBackend) Driver(t *testing.T) (driver.Driver, func()) {
	t.Helper()
	d, err := opencode.New(context.Background(), "owner", opencode.WithBinary(b.bin), opencode.WithStateDir(b.state))
	if err != nil {
		t.Fatalf("starting the opencode driver: %v", err)
	}
	return d, func() {
		if err := d.Shutdown(); err != nil {
			t.Errorf("stopping the opencode driver: %v", err)
		}
		privfs.WaitDiscards(30 * time.Second)
	}
}

func (b *ocBackend) Release(name string) {
	// A release that did not happen would read as a turn that hangs.
	if err := os.WriteFile(filepath.Join(b.dir, ocBarrierPref+name), nil, 0o600); err != nil {
		panic(err)
	}
}

func (b *ocBackend) Writes(t *testing.T) []string {
	return readLines(t, filepath.Join(b.dir, ocWritesLog))
}

// Answers are the choices the engine was given, as 1-based option numbers.
func (b *ocBackend) Answers(t *testing.T) []int {
	t.Helper()
	var out []int
	for _, l := range readLines(t, filepath.Join(b.dir, ocAnswersLog)) {
		n := map[string]int{"once": 1, "always": 2, "reject": 3}[l]
		if n == 0 {
			n, _ = strconv.Atoi(l) // a question's option, by number
		}
		if n == 0 {
			t.Fatalf("the engine was answered %q", l)
		}
		out = append(out, n)
	}
	return out
}

func init() { fakes[ocFake] = runOpencode }
