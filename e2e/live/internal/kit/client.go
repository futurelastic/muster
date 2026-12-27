package kit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client is a thin JSON client for one service: a bearer token, an optional
// per-call deadline advertised to the service, and a bounded read. It never
// puts the token in a message, an error or a String(), because the suite's
// output is attached to a public issue.
type Client struct {
	baseURL  string
	token    string
	http     *http.Client
	deadline time.Duration
}

// NewClient builds a client for baseURL with the given bearer token. A zero
// timeout means the default (30s).
func NewClient(baseURL, token string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		token:    token,
		http:     &http.Client{Timeout: timeout + 5*time.Second},
		deadline: timeout,
	}
}

// URL returns the base URL, which is safe to log.
func (c *Client) URL() string { return c.baseURL }

// String deliberately omits the token.
func (c *Client) String() string { return "kit.Client{" + c.baseURL + "}" }

// Response is one reply: the status, the headers and the raw body (kept so a
// case can assert on bytes a decode would hide).
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Decode unmarshals the body into v.
func (r *Response) Decode(v any) error {
	if err := json.Unmarshal(r.Body, v); err != nil {
		return fmt.Errorf("decode %d response: %w (body: %s)", r.Status, err, truncate(r.Body, 400))
	}
	return nil
}

// OK reports a 2xx status.
func (r *Response) OK() bool { return r.Status >= 200 && r.Status < 300 }

// Expect returns an error unless the status is one of want, naming the status
// and a short, token-free slice of the body. The error is a *StatusError, not a
// formatted string, so a caller can still read the code — kit.IsNotFound must
// work on an Expect result, and a plain string would hide it.
func (r *Response) Expect(want ...int) *StatusError {
	for _, s := range want {
		if r.Status == s {
			return nil
		}
	}
	return &StatusError{Status: r.Status, Body: r.Body, Want: want}
}

// Do sends one request. body may be nil, a []byte sent verbatim, or anything
// JSON-marshalled. headers are added after the defaults, so a caller can
// override Content-Type or add Idempotency-Key.
func (c *Client) Do(ctx context.Context, method, path string, body any, headers map[string]string) (*Response, error) {
	var reader io.Reader
	switch b := body.(type) {
	case nil:
		// no body
	case []byte:
		reader = bytes.NewReader(b)
	case io.Reader:
		reader = b
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		reader = bytes.NewReader(raw)
	}

	url := path
	if !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		url = c.baseURL + path
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "application/json")
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.deadline > 0 {
		req.Header.Set("Fleet-Deadline-Ms", fmt.Sprintf("%d", c.deadline.Milliseconds()))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// An http error can echo the URL; the URL carries no token.
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read %d response: %w", resp.StatusCode, err)
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: raw}, nil
}

// Get is Do for a GET.
func (c *Client) Get(ctx context.Context, path string) (*Response, error) {
	return c.Do(ctx, http.MethodGet, path, nil, nil)
}

// Post is Do for a POST with a JSON body.
func (c *Client) Post(ctx context.Context, path string, body any) (*Response, error) {
	return c.Do(ctx, http.MethodPost, path, body, nil)
}

// Delete is Do for a DELETE.
func (c *Client) Delete(ctx context.Context, path string) (*Response, error) {
	return c.Do(ctx, http.MethodDelete, path, nil, nil)
}

// IsNotFound reports a 404, which several callers treat as success (a close of
// an already-closed session, for instance).
func IsNotFound(err error) bool {
	var e *StatusError
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// StatusError is a non-2xx answer, for callers that want the code without
// parsing the body. Want is the set of statuses the caller accepted (empty for
// an error built by AsStatusError, which accepts nothing).
type StatusError struct {
	Status int
	Body   []byte
	Want   []int
}

func (e *StatusError) Error() string {
	if len(e.Want) > 0 {
		return fmt.Sprintf("unexpected status %d (wanted %v): %s", e.Status, e.Want, truncate(e.Body, 300))
	}
	return fmt.Sprintf("status %d: %s", e.Status, truncate(e.Body, 300))
}

// AsStatusError turns a Response that is not 2xx into a *StatusError, else nil.
func (r *Response) AsStatusError() error {
	if r.OK() {
		return nil
	}
	return &StatusError{Status: r.Status, Body: r.Body}
}

// ErrorUnauthorized is the wire kind a refused grant carries. The service's
// DefaultHTTPStatus has no 403 at all: a missing or denied grant is a 401 of
// this kind, so a suite that only looks for 403 sees nothing.
const ErrorUnauthorized = "unauthorized"

// errorEnvelope is the service's error body, `{"error":{"kind":…,"message":…}}`.
// `reason` is a stable code that further classifies some kinds (muster #268,
// #438): it is NOT the message, so a case that reads it must not use the
// message reader.
type errorEnvelope struct {
	Error struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
		Reason  string `json:"reason"`
	} `json:"error"`
}

// ErrorKind reads the error kind out of a body, or "" when the body is not the
// service's envelope.
func ErrorKind(body []byte) string {
	var env errorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	return env.Error.Kind
}

// ErrorReason reads the service's message out of a body, falling back to the
// kind and then to a short, trimmed slice of the raw body. It never returns the
// whole body: a reason travels into the public report, so it is capped.
func ErrorReason(body []byte) string {
	var env errorEnvelope
	if err := json.Unmarshal(body, &env); err == nil {
		if env.Error.Message != "" {
			return env.Error.Message
		}
		if env.Error.Kind != "" {
			return env.Error.Kind
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// ErrorReasonCode reads the error `reason` code out of a body, or "" when the
// body is not the service's envelope or carries no reason. It is deliberately a
// different reader from ErrorReason, which returns the human message: a case
// that wants to tell a `sandbox-required` refusal from any other 400 must read
// the code, never the sentence.
func ErrorReasonCode(body []byte) string {
	var env errorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	return env.Error.Reason
}

// ErrorRetryable reports whether an error body says the call may be tried
// again.
func ErrorRetryable(body []byte) bool {
	var env struct {
		Error struct {
			Retryable bool `json:"retryable"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &env) == nil && env.Error.Retryable
}

// GrantRefusal classifies an answer that could be a refused grant. It returns
// nil when the answer is not one, so a caller keeps its own handling for every
// other status. A refusal is a 401 (the service's status for kind
// `unauthorized`, and its only one — there is no 403) or, defensively, a 403.
//
// On a relayed call — one that goes through a peer — a refusal skips the case
// with the service's own message: the peer's grants are not this run's to fix,
// and an `assumed` peer (one nobody read) must not read a refusal as a failure.
// On the entry the same refusal is a plain error, because the entry's own grant
// is the setup the run must hold; a case then fails, as it should.
func GrantRefusal(status int, body []byte, relayed bool) error {
	if status != http.StatusUnauthorized && status != http.StatusForbidden &&
		ErrorKind(body) != ErrorUnauthorized {
		return nil
	}
	reason := ErrorReason(body)
	if reason == "" {
		reason = fmt.Sprintf("status %d", status)
	}
	if relayed {
		return Skipf("grant refused: %s", reason)
	}
	return fmt.Errorf("grant refused: %s", reason)
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}
