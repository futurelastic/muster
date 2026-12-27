package codex

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// The app-server's protocol: JSON-RPC, a message a line and without its version
// field. It is the same whether this service holds the server's pipes itself (a
// sign-in, server.go) or a keeper does (a session, link.go).

// clientName is how this service names itself to the server, which repeats it in
// front of its own version.
const clientName = "muster"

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
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
	// unsent: it is the keeper's, which passed nothing on to the server.
	unsent bool
}

func (e *rpcError) Error() string { return fmt.Sprintf("the server refused the call (%d)", e.Code) }

var (
	errServerGone    = errors.New("the server stopped")
	errServerVersion = errors.New("the server is not of the pinned version")
)

// conn is one conversation with a server.
type conn struct {
	// put writes one line. id is the request's, 0 for any other message.
	put func(id int64, l line) error
	// notice receives what the server says unasked. It must not block.
	notice func(message)
	// person reports whether a request of the server waits for a person, who answers it
	// with Respond. nil: nobody is asked, and each is refused.
	person func(message) bool
	// done is closed when nothing more can come from the server.
	done chan struct{}

	mu      sync.Mutex
	last    int64
	waiting map[int64]chan message
	// hidden go with the next line that is written (hide).
	hidden []keeper.Mask
	// version is the one the server has to name itself.
	version string
}

// line is one message as it is written. recorded, when not nil, is what a journal is
// given in its place, and mask names the secrets in it.
type line struct {
	raw, recorded []byte
	mask          []keeper.Mask
}

// newConn counts its requests from a random number. A server that is spoken to over a
// second connection may still answer what the first one asked, and that must not be
// taken for the answer to something else.
func newConn(put func(int64, line) error, notice func(message)) *conn {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return &conn{put: put, notice: notice, version: PinnedVersion, done: make(chan struct{}), waiting: map[int64]chan message{},
		last: int64(binary.BigEndian.Uint64(b[:]) >> 12)} // below 2^52: every reader of JSON keeps it exact
}

// hide has the journal leave these values out from the next line on. Until then it cannot
// be told: a keeper takes a secret with a line.
func (c *conn) hide(values []keeper.Mask) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hidden = append(c.hidden, values...)
}

func (c *conn) write(id int64, m message) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return c.put(id, line{raw: raw})
}

// take takes one line the server wrote. One that is not a message is left out.
func (c *conn) take(raw []byte) {
	var m message
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	switch {
	case m.Method != "" && m.ID != nil:
		if c.person == nil || !c.person(m) {
			c.refuse(m.ID, m.Method)
		}
	case m.Method != "":
		c.notice(m)
	default:
		var id int64
		if json.Unmarshal(m.ID, &id) == nil {
			c.answer(id, m)
		}
	}
}

// refuse answers a request of the server that nobody is asked about, because one without an
// answer holds the turn. What asks for an approval is declined, which the agent is told and
// which lets its turn go on, and anything else is not served.
func (c *conn) refuse(id json.RawMessage, method string) {
	answer := message{ID: id}
	switch method {
	case askCommand, askChange, askTool:
		answer.Result = (&ask{Method: method}).verdict(verdictRefuse)
	default:
		answer.Error = &rpcError{Code: -32601, Message: "not served"}
	}
	_ = c.write(0, answer)
}

// number is a new one for a line.
func (c *conn) number() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last++
	return c.last
}

// answer hands m to whoever waits for the request id.
func (c *conn) answer(id int64, m message) {
	c.mu.Lock()
	waiting := c.waiting[id]
	delete(c.waiting, id)
	c.mu.Unlock()
	if waiting != nil {
		waiting <- m
	}
}

// call sends one request and waits for its answer, ctx, or the server's end.
func (c *conn) call(ctx context.Context, method string, params, into any) error {
	return c.callAs(ctx, method, params, nil, nil, into)
}

// callAs is call for a request that holds secrets: recorded is what a journal gets as
// its parameters, nil for the parameters themselves.
func (c *conn) callAs(ctx context.Context, method string, params, recorded any, mask []keeper.Mask, into any) error {
	answer := make(chan message, 1)
	c.mu.Lock()
	c.last++
	id := c.last
	c.waiting[id] = answer
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiting, id)
		c.mu.Unlock()
	}()
	encode := func(params any) ([]byte, error) {
		raw, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		return json.Marshal(message{ID: json.RawMessage(fmt.Sprint(id)), Method: method, Params: raw})
	}
	c.mu.Lock()
	l := line{mask: append(slices.Clone(mask), c.hidden...)}
	c.hidden = nil
	c.mu.Unlock()
	var err error
	if l.raw, err = encode(params); err == nil && recorded != nil {
		l.recorded, err = encode(recorded)
	}
	if err != nil {
		return err
	}
	if err := c.put(id, l); err != nil {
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
	case <-c.done:
		return errServerGone
	case <-ctx.Done():
		return ctx.Err()
	}
}

// handshake opens the conversation. A server that does not name the pinned version
// is errServerVersion. capabilities is left out when nil.
func (c *conn) handshake(ctx context.Context, capabilities map[string]any) error {
	var hello struct {
		UserAgent string `json:"userAgent"`
	}
	params := map[string]any{"clientInfo": map[string]string{
		"name": clientName, "title": "Muster", "version": fleet.SelfBuild().Short()}}
	if capabilities != nil {
		params["capabilities"] = capabilities
	}
	if err := c.call(ctx, "initialize", params, &hello); err != nil {
		return err
	}
	// "muster/0.180.0 (Ubuntu …) …"
	if first, _, _ := strings.Cut(hello.UserAgent, " "); first != clientName+"/"+c.version {
		return errServerVersion
	}
	return c.write(0, message{Method: "initialized"})
}

// who is the account a server is signed in to.
type who struct {
	Email, Plan, UserID string
	// ProviderID is the provider's id of the account the sign-in is for, "" for not said.
	ProviderID string
}

// readAccount asks the server whose sign-in it has. named is false when it answers
// that there is none, or one of another kind; other says which. An error means "not
// known", never "nobody".
func (c *conn) readAccount(ctx context.Context) (a who, named, other bool, err error) {
	var answer struct {
		Account *struct {
			Type     string  `json:"type"`
			Email    *string `json:"email"`
			PlanType string  `json:"planType"`
		} `json:"account"`
		UserID  *string `json:"userId"`
		Routing *struct {
			AccountID string `json:"chatgptAccountId"`
		} `json:"workspaceRouting"`
	}
	if err := c.call(ctx, "account/read", map[string]bool{"refreshToken": false}, &answer); err != nil {
		return who{}, false, false, err
	}
	if answer.Account == nil {
		return who{}, false, false, nil
	}
	if answer.Account.Type != "chatgpt" {
		return who{}, false, true, nil
	}
	if answer.Account.Email != nil {
		a.Email = strings.TrimSpace(*answer.Account.Email)
	}
	if answer.UserID != nil {
		a.UserID = *answer.UserID
	}
	if answer.Routing != nil {
		a.ProviderID = answer.Routing.AccountID
	}
	if a.Plan = clip(answer.Account.PlanType, 40); a.Plan == "unknown" {
		a.Plan = ""
	}
	return a, true, false, nil
}
