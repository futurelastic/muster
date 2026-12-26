package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	fleet "github.com/futurelastic/muster"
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
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("the server refused the call (%d)", e.Code) }

var (
	errServerGone    = errors.New("the server stopped")
	errServerVersion = errors.New("the server is not of the pinned version")
)

// conn is one conversation with a server.
type conn struct {
	// put writes one line. id is the request's, 0 for any other message.
	put func(id int64, line []byte) error
	// notice receives what the server says unasked. It must not block.
	notice func(message)
	// done is closed when nothing more can come from the server.
	done chan struct{}

	mu      sync.Mutex
	last    int64
	waiting map[int64]chan message
}

func newConn(put func(int64, []byte) error, notice func(message)) *conn {
	return &conn{put: put, notice: notice, done: make(chan struct{}), waiting: map[int64]chan message{}}
}

func (c *conn) write(id int64, m message) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return c.put(id, raw)
}

// line takes one line the server wrote. One that is not a message is left out.
func (c *conn) line(raw []byte) {
	var m message
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	switch {
	case m.Method != "" && m.ID != nil:
		// The server asks for something. Nothing it can ask is served here, and an
		// unanswered request would hold it up.
		_ = c.write(0, message{ID: m.ID, Error: &rpcError{Code: -32601, Message: "not served"}})
	case m.Method != "":
		c.notice(m)
	default:
		var id int64
		if json.Unmarshal(m.ID, &id) == nil {
			c.answer(id, m)
		}
	}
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
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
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
	if err := c.write(id, message{ID: json.RawMessage(fmt.Sprint(id)), Method: method, Params: raw}); err != nil {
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
	if first, _, _ := strings.Cut(hello.UserAgent, " "); first != clientName+"/"+PinnedVersion {
		return errServerVersion
	}
	return c.write(0, message{Method: "initialized"})
}

// who is the account a server is signed in to.
type who struct{ Email, Plan, UserID string }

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
		UserID *string `json:"userId"`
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
	if a.Plan = clip(answer.Account.PlanType, 40); a.Plan == "unknown" {
		a.Plan = ""
	}
	return a, true, false, nil
}
