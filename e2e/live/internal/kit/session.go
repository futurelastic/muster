package kit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// The session-shaped wire types the lifecycle cases read. As with the other
// wire types, they are the harness's own copy of docs/api.md.
type (
	// Usage is a session's token and cost account. There is no model or
	// provider here: a session's usage is a property of the session, and the
	// session's model and effort live on the session itself (see Session.Model).
	Usage struct {
		// The four sums are nil when the runtime reports none, never zero.
		Input      *int64   `json:"input,omitempty"`
		Output     *int64   `json:"output,omitempty"`
		CacheRead  *int64   `json:"cacheRead,omitempty"`
		CacheWrite *int64   `json:"cacheWrite,omitempty"`
		Reasoning  int64    `json:"reasoning"`
		Cost       *float64 `json:"cost"`
		Credential string   `json:"credential"`
		Source     string   `json:"source"`
		AsOf       string   `json:"asOf"`
	}

	// Prompt is a question the session is blocked on. It is an object, not a
	// bare string: the service reports the question and, when it has them, the
	// choices it is offering.
	Prompt struct {
		Question string   `json:"question"`
		Options  []string `json:"options"`
		Kind     string   `json:"kind"`
		// Nonce changes whenever the prompt does; an answer names it.
		Nonce string `json:"nonce"`
	}

	// Pins is what a runtime said of the model and effort asked for, for the
	// runtimes that confirm a switch with the next turn.
	Pins struct {
		Model  *Pin `json:"model"`
		Effort *Pin `json:"effort"`
	}

	// Pin is one such value. Honoured is nil while nothing has confirmed it.
	Pin struct {
		Requested string `json:"requested"`
		Applied   string `json:"applied"`
		Honoured  *bool  `json:"honoured"`
		Source    string `json:"source"`
	}

	// State is a session's reported status.
	State struct {
		Status         string  `json:"status"`
		Prompt         *Prompt `json:"prompt"`
		Usage          Usage   `json:"usage"`
		PermissionMode string  `json:"permissionMode"`
		// Sandbox is the profile in force, absent when the session is not
		// sandboxed. X2 reads it to confirm a posture actually narrowed the
		// session rather than only being accepted.
		Sandbox *SandboxState `json:"sandbox"`
		// LastTurn says how the last turn ended, only when it did not simply
		// work: D1 reads `interrupted`.
		LastTurn *TurnEnd `json:"lastTurn"`
		// MessagingTool says whether the session has the service's messaging
		// tool, absent when the driver does not say. G1's tool half needs it
		// available; a runtime that reports it unavailable says why.
		MessagingTool *MessagingTool `json:"messagingTool,omitempty"`
	}

	// MessagingTool says whether a session was started with the service's
	// messaging tool (list_sessions, send_message, reply, read_answer).
	MessagingTool struct {
		// Available is true when the tool connected.
		Available bool `json:"available"`
		// Reason says why the tool is not available, empty when it is.
		Reason string `json:"reason,omitempty"`
	}

	// TurnEnd is how a turn ended.
	TurnEnd struct {
		Outcome string `json:"outcome"`
		Reason  string `json:"reason"`
	}

	// Conversation is what the driver knows about the session's conversation.
	Conversation struct {
		Known  bool   `json:"known"`
		ID     string `json:"id"`
		Source string `json:"source"`
	}

	// Session is the service's session object.
	Session struct {
		Machine      MachineID         `json:"machine"`
		ID           string            `json:"id"`
		Name         string            `json:"name"`
		Runtime      RuntimeID         `json:"runtime"`
		Cwd          string            `json:"cwd"`
		StartedAt    string            `json:"startedAt"`
		Labels       map[string]string `json:"labels"`
		Conversation Conversation      `json:"conversation"`
		State        State             `json:"state"`
		// Agent is what the session reports as its agent — the applied value
		// of an `agentSpec.name`, when the runtime can read it back. Empty
		// until the driver observed it, which is what X1 checks.
		Agent string `json:"agent"`
		// Model and Effort are the values last set through the service, by
		// create or by a confirmed switch — never proof of what the runtime
		// runs. A switch is stored only once the runtime confirmed it, which is
		// what lets L6 poll the session after one.
		Model  string `json:"model"`
		Effort string `json:"effort"`
		// ModelObserved is the model the runtime itself last named for this
		// run; empty until it named one.
		ModelObserved string `json:"modelObserved"`
		// Pins is absent on a runtime that pins nothing.
		Pins *Pins `json:"pins"`
	}

	// SessionList is `GET /v1/sessions`.
	SessionList struct {
		Items []Session `json:"items"`
		Next  string    `json:"next"`
		// Sources says which machines answered, and Complete whether all did:
		// an incomplete list cannot say which sessions are not there.
		Sources  []SourceStatus `json:"sources"`
		Complete bool           `json:"complete"`
	}

	// Turn is one assistant turn.
	Turn struct {
		At   string `json:"at"`
		Text string `json:"text"`
	}

	// Turns is `GET …/turns`.
	Turns struct {
		Turns []Turn `json:"turns"`
		Next  string `json:"next"`
	}

	// Environment is `GET …/environment`: what environment a session's process
	// actually received. `names` carries variable names and never values —
	// `path` is the one value present — so a reader can see that a variable
	// was set without learning what it held. `known: false` is an ordinary
	// 200 ("we never found out"), which is why Known is read first.
	Environment struct {
		Known bool   `json:"known"`
		Shell string `json:"shell"`
		// Login and Interactive say whether the session's shell is one.
		Login       bool `json:"login"`
		Interactive bool `json:"interactive"`
		// Names is the session environment's variable NAMES, never values.
		Names []string `json:"names"`
		// Path is the session's search path, the one value the endpoint
		// carries.
		Path []string `json:"path"`
		// ServiceNames and ServicePath are the same enumeration for the
		// service's own process, so a reader can see what the startup
		// contributed rather than only what the session ended up with.
		ServiceNames []string `json:"serviceNames"`
		ServicePath  []string `json:"servicePath"`
		CapturedAt   string   `json:"capturedAt"`
		// Reason is set with `known: false`.
		Reason string `json:"reason"`
	}

	// Delivery names how an input was routed.
	Delivery struct {
		Route string `json:"route"`
	}

	// Receipt is the answer to `POST …/input`.
	Receipt struct {
		Outcome  string   `json:"outcome"`
		Reason   string   `json:"reason"`
		Delivery Delivery `json:"delivery"`
	}
)

// UsageKnown reports whether a usage reading carries anything at all. A zero
// reading is "not reported", not "none spent": a session that has not run yet
// and one whose runtime cannot account look the same.
func UsageKnown(u Usage) bool {
	some := func(n *int64) bool { return n != nil && *n != 0 }
	return some(u.Input) || some(u.Output) || some(u.CacheRead) || some(u.CacheWrite) ||
		u.Reasoning != 0 || u.Cost != nil || u.Source != ""
}

// PromptText is a prompt's question, or "" when there is no prompt. The state's
// prompt is a pointer, so callers that only want the text do not each repeat a
// nil check.
func PromptText(p *Prompt) string {
	if p == nil {
		return ""
	}
	return p.Question
}

// HasName reports whether the session environment named a variable. It is the
// only question a names-only record can answer, which is the point: the cross
// cases check for the presence of the session-credential variable's name, not
// its value.
func (e Environment) HasName(name string) bool {
	for _, n := range e.Names {
		if n == name {
			return true
		}
	}
	return false
}

// SubUsage returns the usage a session spent between two readings, or nil when
// either reading is unknown. An unknown delta must never read as zero.
func SubUsage(before, after Usage) *Usage {
	if !UsageKnown(before) || !UsageKnown(after) {
		return nil
	}
	return &Usage{
		Input:      subSum(after.Input, before.Input),
		Output:     subSum(after.Output, before.Output),
		CacheRead:  subSum(after.CacheRead, before.CacheRead),
		CacheWrite: subSum(after.CacheWrite, before.CacheWrite),
		Reasoning:  after.Reasoning - before.Reasoning,
		Source:     after.Source,
	}
}

// subSum is after minus before, nil when either reading lacked the sum.
func subSum(after, before *int64) *int64 {
	if after == nil || before == nil {
		return nil
	}
	d := *after - *before
	return &d
}

// AddSum adds two sums. One that was not reported contributes nothing, and the
// result is nil when neither was.
func AddSum(a, b *int64) *int64 {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	s := *a + *b
	return &s
}

// FormatSum prints a sum for a report: "?" for one that was not reported.
func FormatSum(n *int64) string {
	if n == nil {
		return "?"
	}
	return strconv.FormatInt(*n, 10)
}

// CreateOpts is what a lifecycle case passes to Create. Only Cell is required;
// the rest is filled from config by the caller.
type CreateOpts struct {
	Cell      Cell
	Case      string
	Attempt   int
	Cwd       string
	Model     string
	Prompt    string
	AgentSpec map[string]any
	Labels    map[string]string
	TrustCwd  bool
	// Posture asks the service to lower an attendance posture on the session
	// (the `posture` object of the create body). Nil omits it: a lifecycle
	// cell does not need a posture, FX1's unattended session does.
	Posture map[string]any
	// PermissionMode is the engine-neutral prompt policy, spelled the
	// runtime's own way (the `permissionMode` field of the create body). X6's
	// "no sandbox" sender sets it to "bypass" with no posture, which is
	// prompt-free and unconfined. Empty omits it.
	PermissionMode string
	// Env is the caller-supplied environment the create carries (the `env`
	// object). The cross cases use it to hand a sender session the entry
	// service's own URL (`FLEET_URL`), which the session credential file
	// beside it does not name. Nil omits the field.
	Env map[string]string
	// Resume names a conversation to continue; mutually exclusive with a new
	// conversation id, which this harness never sends.
	Resume string
	// IdempotencyKey overrides the derived one (replay uses the same value).
	IdempotencyKey string
	// Sandbox is the create's `sandbox` object: the profile the caller asks
	// for (network, paths, package cache). Nil omits it, which is the
	// unconfined none row and every lifecycle cell that wants no sandbox.
	Sandbox map[string]any
	// NoSandbox keeps the create without a sandbox on a runtime that would
	// otherwise be given one (see RuntimeTraits.NeedsSandbox): only a cell
	// about that refusal sets it.
	NoSandbox bool
	// McpConfig lists the local tool-server config files the runtime should
	// start with the session (the `mcpConfig` array). A confined cell starts
	// its probe script this way: a tool server is a child of the confined
	// process, so it runs inside the profile without a model turn. Empty omits
	// the field.
	McpConfig []string
}

// Sessions is the create/get/wait/send/close helper for one entry client. It
// remembers every session it created so teardown can close them, and caps how
// many it holds open per machine.
type Sessions struct {
	Client *Client
	RunID  string

	// Entry is the entry machine's id. A call naming any other machine is
	// relayed through the entry service to a peer, so a refused grant there is
	// the peer's business and skips with the service's message (see
	// GrantRefusal); on the entry the same refusal fails, because the entry's
	// own grant is the setup the run must hold. Empty means every call is
	// treated as local, which is how the kit's own tests drive it.
	Entry MachineID

	// MaxPerMachine caps sessions open at once per machine. Zero means 2, the
	// plan's limit; a third create is an error, not a wait.
	MaxPerMachine int

	// ReconcileWait is how long a change refused because the service is still
	// reconciling after its start is retried (zero means DefaultRestartWait),
	// and ReconcilePoll the pause between tries (zero means 5s).
	ReconcileWait time.Duration
	ReconcilePoll time.Duration

	// RawSeatRefusals returns a create refused for want of a seat as the
	// service answered it, for the cell that is about that refusal. Otherwise
	// it is a Skip saying how many seats the case needs.
	RawSeatRefusals bool

	created map[string]struct{}
	open    map[string]MachineID
}

// NewSessions binds a helper to a client and run id.
func NewSessions(client *Client, runID string) *Sessions {
	return &Sessions{
		Client:  client,
		RunID:   runID,
		created: map[string]struct{}{},
		open:    map[string]MachineID{},
	}
}

// Created returns the ids created so far, for teardown.
func (s *Sessions) Created() []string {
	out := make([]string, 0, len(s.created))
	for id := range s.created {
		out = append(out, id)
	}
	return out
}

// Forget drops a session from the teardown registry (after a confirmed close).
func (s *Sessions) Forget(id string) {
	delete(s.created, id)
	delete(s.open, id)
}

func (s *Sessions) openOn(machine MachineID) int {
	n := 0
	for _, m := range s.open {
		if m == machine {
			n++
		}
	}
	return n
}

func (s *Sessions) maxPerMachine() int {
	if s.MaxPerMachine > 0 {
		return s.MaxPerMachine
	}
	return 2
}

// relayed reports whether a call naming machine goes through the entry service
// to a peer. With no Entry set nothing is relayed, so a refusal is always read
// as the entry's.
func (s *Sessions) relayed(machine MachineID) bool {
	return s.Entry != "" && machine != s.Entry
}

// refusal classifies an answer to a call on machine that could be a refused
// grant: a relayed refusal skips with the service's message, the entry's fails.
// It returns nil for every other status, so the caller keeps its own handling.
// Every read, send and close goes through here so a missing grant is a skip on
// a relayed call rather than an "unexpected status 401".
func (s *Sessions) refusal(machine MachineID, resp *Response) error {
	return GrantRefusal(resp.Status, resp.Body, s.relayed(machine))
}

// IdempotencyKey derives the key a create uses when the caller does not supply
// one: it is a function of the run, the case and the attempt, so a replay in
// the same attempt is idempotent.
func (s *Sessions) IdempotencyKey(caseID string, attempt int) string {
	return fmt.Sprintf("e2e-%s-%s-%d", s.RunID, caseID, attempt)
}

// Create starts a session. The response is the session object; a 201 or 200
// is success. The session is registered for teardown, and a third open
// session on one machine is refused before the request is sent.
func (s *Sessions) Create(ctx context.Context, opts CreateOpts) (*Session, error) {
	if s.openOn(opts.Cell.Target) >= s.maxPerMachine() {
		return nil, fmt.Errorf("already %d sessions open on %s", s.maxPerMachine(), opts.Cell.Target)
	}
	body := map[string]any{
		"runtime": string(opts.Cell.Runtime),
	}
	if opts.Cwd != "" {
		body["cwd"] = opts.Cwd
	}
	if opts.Model != "" {
		body["model"] = opts.Model
	}
	if opts.Prompt != "" {
		body["prompt"] = opts.Prompt
	}
	if opts.TrustCwd {
		body["trustCwd"] = true
	}
	if opts.Resume != "" {
		body["resume"] = opts.Resume
	}
	if opts.AgentSpec != nil {
		body["agentSpec"] = opts.AgentSpec
	}
	if opts.Posture != nil {
		body["posture"] = opts.Posture
	}
	if opts.PermissionMode != "" {
		body["permissionMode"] = opts.PermissionMode
	}
	if len(opts.Env) > 0 {
		body["env"] = opts.Env
	}
	switch {
	case opts.Sandbox != nil:
		body["sandbox"] = opts.Sandbox
	case opts.Posture == nil && !opts.NoSandbox && Traits(opts.Cell.Runtime).NeedsSandbox:
		// A posture that confines lowers into a sandbox of its own, and the
		// service refuses the two together.
		body["sandbox"] = OpenSandbox()
	}
	if len(opts.McpConfig) > 0 {
		body["mcpConfig"] = opts.McpConfig
	}
	labels := map[string]string{"e2e-run": s.RunID}
	if opts.Case != "" {
		labels["e2e-case"] = opts.Case
	}
	for k, v := range opts.Labels {
		labels[k] = v
	}
	body["labels"] = labels

	key := opts.IdempotencyKey
	if key == "" {
		key = s.IdempotencyKey(opts.Case, opts.Attempt)
	}
	resp, err := s.change(ctx, "POST", sessionsPath(opts.Cell.Target),
		body, map[string]string{"Idempotency-Key": key})
	if err != nil {
		return nil, err
	}
	if resp.Status != 201 && resp.Status != 200 {
		// A StatusError, not a formatted string: a caller must be able to tell
		// a 403 (grant), a 400 (credential) and a 501 (unsupported posture)
		// apart to decide whether to skip with the service's own reason.
		serr := resp.AsStatusError()
		if !s.RawSeatRefusals {
			if skip := SeatRefusal(serr, opts.Cell.Runtime, opts.Cell.Target, opts.Case); skip != nil {
				return nil, skip
			}
		}
		return nil, serr
	}
	var sess Session
	if err := resp.Decode(&sess); err != nil {
		return nil, err
	}
	s.created[sess.ID] = struct{}{}
	s.open[sess.ID] = opts.Cell.Target
	return &sess, nil
}

// Get reads a session.
func (s *Sessions) Get(ctx context.Context, machine MachineID, id string) (*Session, error) {
	resp, err := s.Client.Get(ctx, sessionPath(machine, id))
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200); err != nil {
		if gerr := s.refusal(machine, resp); gerr != nil {
			return nil, gerr
		}
		return nil, err
	}
	var sess Session
	if err := resp.Decode(&sess); err != nil {
		return nil, err
	}
	return &sess, nil
}

// WaitState polls the session until pred is true or the timeout elapses,
// returning the last session and the last error. A `dead` status is returned
// at once: waiting longer cannot revive it. A relayed refused grant is returned
// at once too: a missing grant, unlike a not-yet-indexed session, will not
// resolve itself, so there is nothing to poll for (see GrantRefusal).
func (s *Sessions) WaitState(ctx context.Context, machine MachineID, id string, pred func(State) bool, timeout time.Duration) (*Session, error) {
	deadline := time.Now().Add(timeout)
	var last *Session
	var lastErr error
	for {
		sess, err := s.Get(ctx, machine, id)
		if err != nil {
			if _, ok := Skipped(err); ok {
				return last, err
			}
			lastErr = err
		} else {
			last = sess
			if pred(sess.State) {
				return sess, nil
			}
			if sess.State.Status == "dead" {
				return sess, fmt.Errorf("session is dead: %s", PromptText(sess.State.Prompt))
			}
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return last, lastErr
			}
			if last != nil {
				return last, fmt.Errorf("timeout waiting for state: last status %q (%s)", last.State.Status, PromptText(last.State.Prompt))
			}
			return nil, fmt.Errorf("timeout waiting for state: no reply read")
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Send delivers text and returns the receipt.
func (s *Sessions) Send(ctx context.Context, machine MachineID, id, text string) (*Receipt, error) {
	resp, err := s.change(ctx, "POST", sessionPath(machine, id)+"/input", map[string]any{"text": text}, nil)
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200, 202); err != nil {
		if gerr := s.refusal(machine, resp); gerr != nil {
			return nil, gerr
		}
		return nil, err
	}
	var r Receipt
	if err := resp.Decode(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Turns reads assistant turns after `since` (a cursor), oldest first.
func (s *Sessions) Turns(ctx context.Context, machine MachineID, id, since string) (*Turns, error) {
	u := sessionPath(machine, id) + "/turns"
	if since != "" {
		u += "?since=" + url.QueryEscape(since)
	}
	resp, err := s.Client.Get(ctx, u)
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200); err != nil {
		return nil, err
	}
	var t Turns
	if err := resp.Decode(&t); err != nil {
		return nil, err
	}
	return &t, nil
}

// Record reads the session's record (the raw, runtime-specific transcript).
func (s *Sessions) Record(ctx context.Context, machine MachineID, id string) ([]byte, error) {
	resp, err := s.Client.Get(ctx, sessionPath(machine, id)+"/record")
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200); err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// GetEnvironment reads what environment a session's process received. A 501 is
// returned as a Skip: a runtime that cannot report one is not a failure, and the
// cross cases that need the reading skip on it. A `known: false` body is a
// normal answer and comes back as an Environment with Known false.
func (s *Sessions) GetEnvironment(ctx context.Context, machine MachineID, id string) (*Environment, error) {
	resp, err := s.Client.Get(ctx, sessionPath(machine, id)+"/environment")
	if err != nil {
		return nil, err
	}
	if resp.Status == 501 {
		return nil, Skipf("environment unsupported here: %s", ErrorReason(resp.Body))
	}
	if err := resp.Expect(200); err != nil {
		if gerr := s.refusal(machine, resp); gerr != nil {
			return nil, gerr
		}
		return nil, err
	}
	var env Environment
	if err := resp.Decode(&env); err != nil {
		return nil, err
	}
	return &env, nil
}

// Close deletes a session. A 404 is success: it is already gone. A confirmed
// close removes it from the teardown registry.
func (s *Sessions) Close(ctx context.Context, machine MachineID, id string) error {
	resp, err := s.change(ctx, "DELETE", sessionPath(machine, id), nil, nil)
	if err != nil {
		return err
	}
	if resp.Status == 404 || resp.OK() {
		s.Forget(id)
		return nil
	}
	if err := resp.Expect(204, 200, 202); err != nil {
		if gerr := s.refusal(machine, resp); gerr != nil {
			return gerr
		}
		return err
	}
	return nil
}

// change sends a call that changes a session. A service that has just started
// answers it 504 with reason `reconciling` until it has compared its records
// with the machine; nothing was done, so it is sent again, the idempotency key
// included. Every other answer is returned as it is.
func (s *Sessions) change(ctx context.Context, method, path string, body any, headers map[string]string) (*Response, error) {
	wait, poll := s.ReconcileWait, s.ReconcilePoll
	if wait <= 0 {
		wait = DefaultRestartWait
	}
	if poll <= 0 {
		poll = 5 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		resp, err := s.Client.Do(ctx, method, path, body, headers)
		if err != nil || resp.Status != 504 || ErrorReasonCode(resp.Body) != reasonReconciling ||
			time.Now().After(deadline) {
			return resp, err
		}
		select {
		case <-ctx.Done():
			return resp, nil
		case <-time.After(poll):
		}
	}
}

// reasonReconciling is the service's error reason for that window.
const reasonReconciling = "reconciling"

// Revive brings back a session a restart left `unknown`, with the environment
// its create carried. A refusal is returned as a *StatusError so the caller can
// read the status and the reason code.
func (s *Sessions) Revive(ctx context.Context, machine MachineID, id string, env map[string]string) (*Session, error) {
	resp, err := s.change(ctx, "POST", sessionPath(machine, id)+"/revive", map[string]any{"env": env}, nil)
	if err != nil {
		return nil, err
	}
	if resp.Status != 200 {
		return nil, &StatusError{Status: resp.Status, Body: resp.Body, Want: []int{200}}
	}
	var sess Session
	if err := resp.Decode(&sess); err != nil {
		return nil, err
	}
	return &sess, nil
}

// ListLocal reads the sessions of the client's own machine.
func (s *Sessions) ListLocal(ctx context.Context) (*SessionList, error) {
	var list SessionList
	if err := s.getJSON(ctx, "/v1/sessions?scope=local", &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// ClosedSince returns the ids the client's own machine lists as closed since an
// instant.
func (s *Sessions) ClosedSince(ctx context.Context, since time.Time) (map[string]bool, error) {
	var list struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	q := "/v1/sessions/closed?scope=local&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	if err := s.getJSON(ctx, q, &list); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(list.Items))
	for _, it := range list.Items {
		out[it.ID] = true
	}
	return out, nil
}

func (s *Sessions) getJSON(ctx context.Context, path string, into any) error {
	resp, err := s.Client.Get(ctx, path)
	if err != nil {
		return err
	}
	if err := resp.Expect(200); err != nil {
		return err
	}
	return resp.Decode(into)
}

// SweepResult counts teardown's work.
type SweepResult struct {
	Closed int
	Left   int // another run's sessions, too young to touch
	Failed []string
}

// ListFleet reads GET /v1/sessions?scope=fleet.
func (s *Sessions) ListFleet(ctx context.Context) (*SessionList, error) {
	resp, err := s.Client.Get(ctx, "/v1/sessions?scope=fleet")
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200); err != nil {
		return nil, err
	}
	var list SessionList
	if err := resp.Decode(&list); err != nil {
		return nil, err
	}
	return &list, nil
}

// Sweep closes this run's leftover sessions across the fleet, and another
// run's that are older than age. A session whose age cannot be told is
// reported and left, never guessed at. A close that failed is collected in
// Failed rather than returned, so a cleanup failure can be judged as a case.
func (s *Sessions) Sweep(ctx context.Context, runID string, age time.Duration, now time.Time) (SweepResult, error) {
	list, err := s.ListFleet(ctx)
	if err != nil {
		return SweepResult{}, err
	}
	var res SweepResult
	for _, sess := range list.Items {
		stamp, ours := sess.Labels["e2e-run"]
		if !ours {
			continue
		}
		if stamp != runID {
			at := runStampTime(stamp)
			if at.IsZero() {
				if t, err := time.Parse(time.RFC3339Nano, sess.StartedAt); err == nil {
					at = t
				}
			}
			if at.IsZero() || now.Sub(at) < age {
				res.Left++
				continue
			}
		}
		if err := s.Close(ctx, sess.Machine, sess.ID); err != nil {
			res.Failed = append(res.Failed, sess.ID+": "+err.Error())
			continue
		}
		res.Closed++
	}
	return res, nil
}

// runStampTime reads the UTC timestamp a run id starts with.
func runStampTime(stamp string) time.Time {
	head, _, _ := strings.Cut(stamp, "-")
	t, err := time.ParseInLocation("20060102T150405Z", head, time.UTC)
	if err != nil {
		return time.Time{}
	}
	return t
}

// sessionsPath is the collection path for a machine, or the fleet path when
// machine is empty.
func sessionsPath(machine MachineID) string {
	if machine == "" {
		return "/v1/sessions"
	}
	return "/v1/machines/" + url.PathEscape(string(machine)) + "/sessions"
}

func sessionPath(machine MachineID, id string) string {
	return path.Join(sessionsPath(machine), url.PathEscape(id))
}

// TurnsFor is the text of assistant turns whose `at` is after a wall-clock
// instant, for a runtime whose cursor cannot be trusted. It is a fallback for
// AwaitReply.
func TurnsFor(t *Turns, after time.Time) []string {
	var out []string
	for _, turn := range t.Turns {
		at, err := time.Parse(time.RFC3339Nano, turn.At)
		if err != nil || at.After(after) {
			out = append(out, turn.Text)
		}
	}
	return out
}

// ReplyContains reports whether any turn holds text.
func ReplyContains(t *Turns, text string) bool {
	for _, turn := range t.Turns {
		if strings.Contains(turn.Text, text) {
			return true
		}
	}
	return false
}

// RecordHolds reports whether a raw record carries want in both a user entry
// and an assistant entry. The prompt itself puts the token in the user entry,
// so a check that searched the whole body would pass on the input alone; the
// reply is the claim, and requiring an assistant entry is what proves it. A
// body that is not the record shape can hold neither.
func RecordHolds(body []byte, want string) bool {
	var rec struct {
		Messages []struct {
			Role string `json:"role"`
			Text string `json:"text"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &rec); err != nil {
		return false
	}
	var user, assistant bool
	for _, m := range rec.Messages {
		if !strings.Contains(m.Text, want) {
			continue
		}
		switch m.Role {
		case "user":
			user = true
		case "assistant":
			assistant = true
		}
	}
	return user && assistant
}

// DefaultReplyTimeout bounds AwaitReply when the caller names none.
const DefaultReplyTimeout = 2 * time.Minute

// AwaitOpts is what AwaitReply needs to recognize one reply.
type AwaitOpts struct {
	Machine MachineID
	ID      string
	// Since is the turns cursor the wait trusts. Empty means match only turns
	// newer than SentAt.
	Since string
	// SentAt is when the prompt was sent, used when Since is empty.
	SentAt time.Time
	// Want is the token the reply must contain.
	Want string
	// Timeout bounds the wait; zero means DefaultReplyTimeout.
	Timeout time.Duration
	// Poll is the pause between attempts; zero means 2s.
	Poll time.Duration
	// Relayed is set when the call goes through a peer: a refused grant skips
	// with the service's message instead of failing (see GrantRefusal).
	Relayed bool
}

// AwaitReply polls a session until a reply holds the token Want. It prefers the
// turns stream and falls back to the raw record when a runtime answers 501; a
// 404 is retried (a just-sent input may not be indexed yet) and a 409 resets
// the cursor. The wait is deliberately here, in the service-free kit, so its
// logic is exercised by hermetic tests rather than only vetted with the tagged
// suite.
func (s *Sessions) AwaitReply(ctx context.Context, o AwaitOpts) error {
	if o.ID == "" {
		return errors.New("AwaitReply: no session id")
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultReplyTimeout
	}
	if o.Poll <= 0 {
		o.Poll = 2 * time.Second
	}
	deadline := time.Now().Add(o.Timeout)
	useRecord := false
	since := o.Since
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if useRecord {
			body, status, err := s.recordRaw(ctx, o.Machine, o.ID)
			switch {
			case err != nil:
				// transitory; retry until the deadline
			case status == 200:
				if RecordHolds(body, o.Want) {
					return nil
				}
			case status == 404:
				// a just-closed or not-yet-indexed record; retry
			case status == 501:
				return Skipf("turns and record both unavailable: %d", status)
			default:
				if gerr := GrantRefusal(status, body, o.Relayed); gerr != nil {
					return gerr
				}
				return fmt.Errorf("record: unexpected status %d: %s", status, ErrorReason(body))
			}
		} else {
			turns, body, status, err := s.turnsRaw(ctx, o.Machine, o.ID, since)
			switch {
			case err != nil:
				// transitory; retry until the deadline
			case status == 200:
				if replySeen(turns, since, o.SentAt, o.Want) {
					return nil
				}
			case status == 404:
				// retry
			case status == 501:
				// no turn stream here: switch to the record at once
				useRecord = true
				continue
			case status == 409:
				// the cursor is stale; drop it and match against SentAt
				since = ""
			default:
				if gerr := GrantRefusal(status, body, o.Relayed); gerr != nil {
					return gerr
				}
				return fmt.Errorf("turns: unexpected status %d: %s", status, ErrorReason(body))
			}
		}
		if time.Now().After(deadline) {
			what := "reply"
			if useRecord {
				what = "record"
			}
			return fmt.Errorf("no %s containing %q within %s", what, o.Want, o.Timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(o.Poll):
		}
	}
}

// replySeen reports whether the turns hold want. Without a cursor, only turns
// newer than sentAt count; with one, the runtime's own cursor is trusted.
func replySeen(turns *Turns, since string, sentAt time.Time, want string) bool {
	if turns == nil {
		return false
	}
	if since == "" {
		for _, text := range TurnsFor(turns, sentAt) {
			if strings.Contains(text, want) {
				return true
			}
		}
		return false
	}
	return ReplyContains(turns, want)
}

// turnsRaw reads a session's turns, returning the raw status so the wait can
// tell a 200 from the 501 (no stream), 409 (stale cursor) and 404 (not indexed
// yet) it must handle differently. The raw body comes back too, so a refusal
// served with an unexpected status is still read as one by kind.
func (s *Sessions) turnsRaw(ctx context.Context, machine MachineID, id, since string) (*Turns, []byte, int, error) {
	u := sessionPath(machine, id) + "/turns"
	if since != "" {
		u += "?since=" + url.QueryEscape(since)
	}
	resp, err := s.Client.Get(ctx, u)
	if err != nil {
		return nil, nil, 0, err
	}
	if resp.Status != 200 {
		return nil, resp.Body, resp.Status, nil
	}
	var t Turns
	if err := resp.Decode(&t); err != nil {
		return nil, resp.Body, resp.Status, err
	}
	return &t, resp.Body, resp.Status, nil
}

// recordRaw reads a session's raw record, returning the raw status for the same
// reason: 501 (no record) and a refused grant must be told from a real failure.
func (s *Sessions) recordRaw(ctx context.Context, machine MachineID, id string) ([]byte, int, error) {
	resp, err := s.Client.Get(ctx, sessionPath(machine, id)+"/record")
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.Status, nil
}
