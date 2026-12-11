package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/futurelastic/muster/internal/telemetry"
	"io"
	"net/http"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
)

// wireTime is the {created, updated} shape opencode stamps on a session,
// in epoch milliseconds.
type wireTime struct {
	Created int64 `json:"created"`
	Updated int64 `json:"updated"`
}

// wireSession is the subset of opencode's Session schema this driver
// reads. Every other field (cost, tokens, share, permission, revert, ...)
// is left undecoded — encoding/json ignores fields with no matching tag,
// and this driver has no use for them.
type wireSession struct {
	ID        string   `json:"id"`
	Directory string   `json:"directory"`
	Title     string   `json:"title"`
	Agent     string   `json:"agent"`
	Time      wireTime `json:"time"`
}

// wireStatus is one entry of GET /session/status's response map — the
// three-variant union from #55's measured findings (idle | busy | retry).
// The "idle" arm is decoded defensively even though the measured behaviour
// never puts it in the map (absence means idle instead) — see state.go's
// classify.
type wireStatus struct {
	Type    string `json:"type"`
	Attempt int    `json:"attempt"`
	Message string `json:"message"`
	Next    int    `json:"next"`
}

// statusMap is GET /session/status's whole response: session id to status,
// present only for a session with something to report.
type statusMap map[string]wireStatus

// wireAssistantError is the error union opencode's AssistantMessage.error
// carries when a turn ends without a reply (muster #77). Measured
// against a real server's own OpenAPI document: eight distinct error
// "name" values, each with its own "data" shape. Seven of the eight nest a
// human-readable "message" under data; the eighth (MessageOutputLengthError)
// carries an empty data object, so Data.Message decodes to "" for it —
// honestly, since the runtime itself says nothing further, not a gap this
// type papers over. IsRetryable is only ever populated by the runtime for
// the "APIError" variant; every other Name leaves it at its zero value,
// which lastTurnFailure reads as "not claimed retryable" rather than "not
// retryable" — the runtime never said either way for those.
//
// This driver never branches on Name or the message text — the same
// discipline TurnEnd.Reason already holds itself to everywhere else in
// this model — it only carries enough to report that a turn failed and
// why, for a human.
type wireAssistantError struct {
	Name string `json:"name"`
	Data struct {
		Message     string `json:"message"`
		IsRetryable bool   `json:"isRetryable"`
	} `json:"data"`
}

// wireMessageInfo is the subset of GET /session/{id}/message's per-message
// "info" object this driver reads. Deliberately excludes "parts" — the
// field the real endpoint nests each message's actual conversation content
// under. Not decoding it here is what makes reading it impossible by
// construction, the same discipline ScreenDigest already holds the tmux
// driver to: this answers "did the last turn fail and why", never "what
// was said".
type wireMessageInfo struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	Time struct {
		Created int64 `json:"created"`
		// Completed is set once the runtime finished the message. An assistant
		// message without it, in a session no turn is running in, is a turn that
		// was cut off (muster #282).
		Completed int64 `json:"completed"`
	} `json:"time"`
	Error *wireAssistantError `json:"error"`

	// ProviderID and ModelID are the provider and model an assistant message
	// ran on, as the runtime resolved them (muster #293) — not what a create
	// asked for, which the runtime may have replaced with a default.
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`

	// Agent is the agent a message was handled by, as the runtime resolved it
	// (muster #362). On an assistant message it is the agent the turn RAN as —
	// the only record of that this substrate keeps, and so the only evidence an
	// agent pin was honoured: the create response echoes whatever name it was
	// given, and a message sent without an agent runs as the default one.
	// Empty is a runtime that does not name it, which is "no evidence", not "none".
	Agent string `json:"agent"`

	// Cost and Tokens are the runtime's own account of what the message spent
	// (muster #285). Pointers: absent on the wire is "the runtime said nothing",
	// which usage.go keeps apart from a reported zero. For a message that took
	// several steps these are the message's final figures, which a reader must
	// not prefer over the per-step records (see wirePart).
	Cost   *float64    `json:"cost"`
	Tokens *wireTokens `json:"tokens"`
}

// wireTokens is the token breakdown opencode attaches to an assistant message
// and to each step-finish part (muster #285). Reasoning is reported apart
// from Output, not inside it.
type wireTokens struct {
	Input     int64  `json:"input"`
	Output    int64  `json:"output"`
	Reasoning *int64 `json:"reasoning"`
	Cache     struct {
		Read  int64 `json:"read"`
		Write int64 `json:"write"`
	} `json:"cache"`
}

// wirePart is the only part of a message's "parts" this driver decodes: a
// step-finish record's token and cost figures (muster #285). Per step, which is
// the grain the runtime reports at and the one a sum has to be taken over — the
// message's own figures hold the last step's tokens, and summing those
// understates a long turn by an order of magnitude. Every other part (text,
// tool calls, files — the conversation's content) is skipped by decoding only
// Type; the discipline wireMessageInfo states for content holds here too.
type wirePart struct {
	Type   string      `json:"type"`
	Cost   *float64    `json:"cost"`
	Tokens *wireTokens `json:"tokens"`
}

// wireMessage is one entry of GET /session/{id}/message's response array —
// the {info, parts} envelope the real server's OpenAPI schema documents.
type wireMessage struct {
	Info  wireMessageInfo `json:"info"`
	Parts []wirePart      `json:"parts,omitempty"`
}

// do performs one request against one of this driver's own opencode servers
// (the session's, in isolated mode), authenticating as this driver (never as the caller — see Driver.password's
// doc comment; a local driver ignores fleet.Caller.Credential entirely).
//
// A transport failure and an HTTP error status are both turned into a
// *fleet.Error here, at the one place that can tell them apart from a
// genuine "the runtime looked and answered" 2xx. Every caller in ops.go
// therefore receives either a clean decode or a typed error — never a
// response that merely looks empty, which is the distinction §5.7 and
// #55's second trap both turn on.
func (d *Driver) do(ctx context.Context, srv *server, method, path string, body, out any) error {
	// Every call this driver makes to one of its engines, by method and path with
	// the ids and the query left out of the key by engineCallName (#555).
	defer telemetry.Loop(engineCallName(method, path))()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("opencode: encoding request: %w", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, srv.baseURL+path, rdr)
	if err != nil {
		return fmt.Errorf("opencode: building request: %w", err)
	}
	req.SetBasicAuth(srv.username, srv.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	started := time.Now()
	resp, err := d.client.Do(req)
	if err != nil {
		// A request that ran out of time with no answer is evidence of a runtime that
		// is alive and stuck (muster #563, wedge.go). One the caller gave up on does not
		// count: only the bound running out does.
		if isTimeout(err) && !errors.Is(context.Cause(ctx), context.Canceled) {
			d.noteTimeout(srv, time.Since(started))
		}
		// A transport failure is unreachable, never not_found: nothing
		// answered, so nothing at all is known (api-http.md §2, the same
		// rule the remote driver's `do` follows for a peer).
		return &fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   fmt.Sprintf("no answer from the local opencode server: %v", err),
			Machine:   d.machine,
			Retryable: true,
		}
	}
	defer resp.Body.Close()
	d.noteAnswer(srv, path, resp.StatusCode) // muster #513: the one place every answer passes

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		// This driver generated its own credential and holds it for the
		// lifetime of the server it started; a 401 here means the two
		// have drifted apart (a bug in this package, or the server having
		// been restarted independently), not a caller-permission problem.
		// It still maps to unauthorized rather than a generic failure —
		// #55's read-failure discriminator applies to this driver's own
		// reads of ITS OWN server exactly as it would to any other.
		return &fleet.Error{
			Kind:    fleet.ErrorUnauthorized,
			Message: "opencode: the local server rejected this driver's own credential",
			Machine: d.machine,
		}
	case resp.StatusCode == http.StatusNotFound:
		return &fleet.Error{
			Kind:    fleet.ErrorNotFound,
			Message: fmt.Sprintf("opencode: %s %s: no such session", method, path),
			Machine: d.machine,
		}
	case resp.StatusCode >= 500:
		// The runtime failed on this request. That is not something the caller
		// got wrong, and a client that reads a 400 as final stops retrying a
		// create that only met a busy host (muster #477): it is unreachable and
		// retryable, the same answer a transport failure gets, because in both
		// the machine could not do it now. The body is not read: a runtime's own
		// text can carry a directory or an address, and the path is cut at its
		// query for the same reason (a create's names the working directory).
		return &runtimeFailure{status: resp.StatusCode, err: &fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   fmt.Sprintf("opencode: %s %s: the runtime answered %d", method, pathOnly(path), resp.StatusCode),
			Machine:   d.machine,
			Retryable: true,
		}}
	case resp.StatusCode >= 400:
		// A 4xx is the runtime refusing what it was asked: the one place its own
		// words are the useful answer, so they stay.
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &fleet.Error{
			Kind:    fleet.ErrorInvalid,
			Message: fmt.Sprintf("opencode: %s %s: %d %s", method, path, resp.StatusCode, string(b)),
			Machine: d.machine,
		}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("opencode: decoding response from %s %s: %w", method, path, err)
	}
	return nil
}

// runtimeFailure is the error do returns when the runtime ANSWERED with a status
// of 500 or above (muster #477). On the wire it is a plain unreachable,
// retryable *fleet.Error (Unwrap returns it, so errors.As and the service's
// adoption of a typed error see exactly that), but inside the driver it is not a
// transport failure and must not be read as one:
//
//   - isUnreachable means "nothing answered", and the optional reads that treat
//     it as fatal (the catalog, the agent list, the configured model) tolerate
//     every other failure as "this driver could not tell". A 5xx on one of them
//     is the second kind, as it was when it was an invalid error. It is a
//     different Go type from *fleet.Error on purpose, so isUnreachable's type
//     assertion does not match it.
//   - sourceStateFor reads it as degraded, not unreachable: the runtime answered,
//     and is broken.
//   - answeredWithAnError counts it: a runtime that fails every request because
//     its directory moved (muster #474) fails them with a 5xx.
type runtimeFailure struct {
	status int
	err    *fleet.Error
}

func (e *runtimeFailure) Error() string { return e.err.Error() }
func (e *runtimeFailure) Unwrap() error { return e.err }

// pathOnly is path without its query string.
func pathOnly(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		return path[:i]
	}
	return path
}

// isNotFound reports whether err is the ErrorNotFound this driver's own do
// produces for a 404 — the signal ops.go uses to decide between
// fleet.ErrNoSuchSession and fleet.InferredState(fleet.StatusDead, ...)
// via seen.
func isNotFound(err error) bool {
	fe, ok := err.(*fleet.Error)
	return ok && fe.Kind == fleet.ErrorNotFound
}

// isUnreachable reports whether err is the ErrorUnreachable do produces for a
// transport failure — nothing answered. A runtime that answered with a 5xx is
// unreachable on the wire but is NOT this: see runtimeFailure.
func isUnreachable(err error) bool {
	fe, ok := err.(*fleet.Error)
	return ok && fe.Kind == fleet.ErrorUnreachable
}

// sourceStateFor maps a transport-level failure onto the closed SourceState
// set (§9), the same discrimination remote.go's sourceStateFor makes for a
// peer — unauthorized and unreachable are kept distinct because they are
// different operational problems (a stale credential vs. a dead process)
// with different fixes.
func sourceStateFor(err error) fleet.SourceState {
	if fe, ok := err.(*fleet.Error); ok {
		switch fe.Kind {
		case fleet.ErrorUnauthorized:
			return fleet.SourceUnauthorized
		case fleet.ErrorUnreachable:
			return fleet.SourceUnreachable
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fleet.SourceUnreachable
	}
	return fleet.SourceDegraded
}

// engineCallName is the name an engine call is timed under: the method and the
// path with every id-shaped segment replaced, so the key set is the size of the
// engine's route table and not of the session list (#555).
func engineCallName(method, path string) string {
	segs := strings.Split(strings.TrimPrefix(pathOnly(path), "/"), "/")
	for i, s := range segs {
		if i > 0 && (strings.HasPrefix(s, "ses_") || strings.HasPrefix(s, "msg_") || strings.HasPrefix(s, "prt_") || len(s) > 20) {
			segs[i] = ":id"
		}
	}
	return "opencode.engine " + method + " /" + strings.Join(segs, "/")
}
