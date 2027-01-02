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
	ID        string `json:"id"`
	Directory string `json:"directory"`
	Title     string `json:"title"`
	Agent     string `json:"agent"`
	// ParentID is the session this one was started inside: set on the session of
	// a delegated sub-task, empty on one a person or a client created (muster #531).
	ParentID string   `json:"parentID"`
	Time     wireTime `json:"time"`
	// Permissions is the ordered permission rule list the 2.x line carries on a
	// session (muster #697), each `{action,effect,resource}`. Under the #575
	// ruling's option A a create sends NO rule list, so a create answer holding
	// any stored rules is refused (they are rules the configuration did not
	// resolve), and a relaunch reads it back to confirm an empty update cleared
	// it. Absent on a 1.x answer, which is "the runtime named no rules", never
	// "the rules are empty".
	Permissions []json.RawMessage `json:"permissions"`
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
	// ParentID is the caller's message an assistant reply answers. Every reply of
	// one turn names the same one, which is how an abort is tied to its turn
	// (muster #992).
	ParentID string `json:"parentID"`
	Time     struct {
		Created int64 `json:"created"`
		// Completed is set once the runtime finished the message. An assistant
		// message without it, in a session no turn is running in, is a turn that
		// was cut off (muster #282).
		Completed int64 `json:"completed"`
	} `json:"time"`
	Error *wireAssistantError `json:"error"`
	// Finish is how the model stopped producing an assistant reply, as the
	// runtime recorded it (`stop`, `tool-calls`, `length`, …). "length" says the
	// answer was cut at the model's output limit (muster #1015); any other value
	// is carried, never interpreted here.
	Finish string `json:"finish"`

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

	// Variant is the reasoning effort (the model's `variant`) a message ran with,
	// as the runtime resolved it (muster #657). On an assistant message it is the
	// effort the turn RAN at — the record that lets an effort pin resolve, since
	// the create response only echoes whatever variant it was given, including one
	// it cannot run. Empty is a runtime that does not name it, which is "no
	// evidence", not "none".
	Variant string `json:"variant"`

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
	// A read-only shell holding a parked session's history copy answers here,
	// before anything else (muster #1033; history.go).
	if srv.copy != nil {
		return srv.copy.serve(d, method, path, out)
	}
	// A read of a message list is shared with whoever else is reading it, and every
	// request is held to the runtime's cap (engineflight.go, muster #562).
	if method == "GET" && body == nil && isMessageListPath(path) {
		return d.coalescedGet(ctx, srv, path, out)
	}
	err := d.exchangeBounded(ctx, srv, method, path, body, out, true)
	if method != "GET" {
		// A write changes what a read already on its way would have said.
		srv.status.recordMoved()
	}
	return err
}

// exchange is one request, sent. note says whether a request that runs out of
// time counts toward the wedge check: a shared read does not, its waiters do.
func (d *Driver) exchange(ctx context.Context, srv *server, method, path string, body, out any, note bool) error {
	// Every call this driver makes to one of its engines, by method and path with
	// the ids and the query left out of the key by engineCallName (#555).
	defer telemetry.Loop(engineCallName(method, path))()
	// muster #696: a server on the 2.x line speaks a different wire. The request
	// and its answer are translated at this one seam, so every call site above
	// keeps the 1.x shapes it was written against. The telemetry key stays the
	// 1.x path, so a call reads the same whichever line answered it.
	if srv.wire == wire2 {
		return d.exchangeWire2(ctx, srv, method, path, body, out, note)
	}
	resp, err := d.sendStatus(ctx, srv, method, path, body, path, note)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		// muster #673: a read whose body stalls past the deadline is the same
		// silence as a request that never got an answer, and has no typed error
		// today. Reads only: a write's headers already arrived, so "retry" must
		// not be implied here (the send path is #670's).
		if method == "GET" && isTimeout(err) {
			return d.silent(ctx, fmt.Sprintf("opencode: reading response from %s %s: %v", method, path, err))
		}
		return fmt.Errorf("opencode: decoding response from %s %s: %w", method, path, err)
	}
	return nil
}

// exchangeWire2 is exchange on a 2.x server (muster #696). The 1.x route is
// translated and sent, its answer — a list the runtime pages (muster #699) —
// followed and merged, and the whole reshaped into the 1.x bytes out decodes. A
// route no part has registered is answered `unsupported`, naming the route,
// before any HTTP call is made: an untranslated request sent on as it was could
// be answered with a valid 1.x-looking shape and read as the truth, which is
// worse than a refusal.
func (d *Driver) exchangeWire2(ctx context.Context, srv *server, method, path string, body, out any, note bool) error {
	r, err := wire2RouteFor(method, path)
	if err != nil {
		return d.unsupportedRoute(err)
	}
	// muster #704 finding 4: a 2.x request that names the session's folder names
	// the REAL directory the served process resolves to (the kernel's getcwd), not
	// a link into it — the folder the runtime keys its project by. This is the ONE
	// place it happens, so every 2.x request (a create, the agent list, the config,
	// a tool-server check, the relaunch's questions) is covered whether or not its
	// caller resolved. The service's records and answers still keep the caller's
	// path: the original path is what the response is keyed by and what telemetry
	// sees.
	//
	// rework 3: a linked folder is NOT a different project. Measured on 2.6.6, it
	// gets the session's configuration, only late — the runtime loads configuration
	// per folder on first use (the readiness marker was missing at 375 ms and
	// present at 619 ms) — and a folder unrelated to the session does the same.
	sendPath, sendBody := r.toRequest(method, wire2ResolveDirectory(path), body)
	resp, err := d.sendStatus(ctx, srv, method, sendPath, sendBody, path, note)
	if err != nil {
		return err
	}
	if out == nil {
		resp.Body.Close()
		return nil
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		// muster #673: see exchange — a read whose body stalls past the deadline
		// is this session's runtime going silent.
		if method == "GET" && isTimeout(err) {
			return d.silent(ctx, fmt.Sprintf("opencode: reading response from %s %s: %v", method, path, err))
		}
		return fmt.Errorf("opencode: reading response from %s %s: %w", method, path, err)
	}
	// muster #699: only a route that says its answer is paged makes more than one
	// request. The pages are fetched here, before the answer is reshaped, so the
	// rest of the seam sees one 1.x-shaped list. A page that cannot be read fails
	// the whole read: a partial list read as the whole is the failure mode.
	if r.pages != nil {
		get := func(pagePath string) ([]byte, error) {
			presp, err := d.sendStatus(ctx, srv, "GET", pagePath, nil, path, note)
			if err != nil {
				return nil, err
			}
			b, err := io.ReadAll(presp.Body)
			presp.Body.Close()
			if err != nil {
				// muster #673: a page that stalls past the deadline is the same
				// silence (the route is read with GET, so the caller may retry).
				if isTimeout(err) {
					return nil, d.silent(ctx, fmt.Sprintf("opencode: reading response from GET %s: %v", path, err))
				}
				return nil, fmt.Errorf("opencode: reading response from GET %s: %w", path, err)
			}
			return b, nil
		}
		raw, err = r.pages(get, path, sendPath, raw)
		if err != nil {
			return d.unsupportedRoute(err)
		}
	}
	mapped, err := wire2Response(method, path, raw)
	if err != nil {
		return d.unsupportedRoute(err)
	}
	if err := json.Unmarshal(mapped, out); err != nil {
		return fmt.Errorf("opencode: decoding response from %s %s: %w", method, path, err)
	}
	return nil
}

// sendStatus sends one request and maps its answer's status (muster #696). On a
// 2xx it returns the response with its Body OPEN, for the caller to read and
// close. On any other answer it closes the body and returns the typed error: a
// transport failure is unreachable, never not_found, because nothing answered;
// 401 is unauthorized; 404 not_found; 5xx is a runtimeFailure (unreachable on the
// wire, but not a transport failure: see runtimeFailure); any other 4xx is
// invalid and carries the runtime's own words (muster #477).
//
// path is the 1.x path the caller asked for — what the telemetry, the errors and
// noteAnswer name — while sendPath and sendBody are the request actually sent
// (on 2.x, the translated route). note says whether a request that runs out of
// time counts toward the wedge check: a shared read does not, its waiters do
// (muster #563).
func (d *Driver) sendStatus(ctx context.Context, srv *server, method, sendPath string, sendBody any, path string, note bool) (*http.Response, error) {
	var rdr io.Reader
	if sendBody != nil {
		raw, err := json.Marshal(sendBody)
		if err != nil {
			return nil, fmt.Errorf("opencode: encoding request: %w", err)
		}
		rdr = bytes.NewReader(raw)
	}
	// muster #670/#673: a caller that asked to be told whether the request was on
	// the wire carries a probe; the GotConn hook marks the moment the connection
	// is obtained, which is the point past which the runtime may have read it.
	ctx = traceProbe(ctx)
	req, err := http.NewRequestWithContext(ctx, method, srv.baseURL+sendPath, rdr)
	if err != nil {
		return nil, fmt.Errorf("opencode: building request: %w", err)
	}
	req.SetBasicAuth(srv.username, srv.password)
	if sendBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	started := time.Now()
	resp, err := d.client.Do(req)
	if err != nil {
		// A request that ran out of time with no answer is evidence of a runtime that
		// is alive and stuck (muster #563, wedge.go). One the caller gave up on does not
		// count: only the bound running out does.
		if note && isTimeout(err) && !errors.Is(context.Cause(ctx), context.Canceled) {
			d.noteTimeout(srv, time.Since(started))
		}
		// A transport failure is unreachable, never not_found: nothing
		// answered, so nothing at all is known (api-http.md §2, the same
		// rule the remote driver's `do` follows for a peer). muster #673: it
		// carries the runtime-silent reason — this driver's own runtime is the
		// part that gave no answer, and the machine is up — unless the caller
		// itself hung up, which says nothing about the runtime.
		return nil, d.silent(ctx, fmt.Sprintf("no answer from the local opencode server: %v", err))
	}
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
		resp.Body.Close()
		return nil, &fleet.Error{
			Kind:    fleet.ErrorUnauthorized,
			Message: "opencode: the local server rejected this driver's own credential",
			Machine: d.machine,
		}
	case resp.StatusCode == http.StatusNotFound:
		resp.Body.Close()
		return nil, &fleet.Error{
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
		resp.Body.Close()
		return nil, &runtimeFailure{status: resp.StatusCode, err: &fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   fmt.Sprintf("opencode: %s %s: the runtime answered %d", method, pathOnly(path), resp.StatusCode),
			Machine:   d.machine,
			Retryable: true,
		}}
	case resp.StatusCode >= 400:
		// A 4xx is the runtime refusing what it was asked: the one place its own
		// words are the useful answer, so they stay.
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, &fleet.Error{
			Kind:    fleet.ErrorInvalid,
			Message: fmt.Sprintf("opencode: %s %s: %d %s", method, path, resp.StatusCode, string(b)),
			Machine: d.machine,
		}
	}
	return resp, nil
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

// silent is the error a caller gets when this driver asked its own runtime for
// something and got no answer (muster #673). It is a plain unreachable — 504,
// retryable — on the wire, but its Reason names the RUNTIME behind the session,
// not the machine, as the part that is silent: the machine answered for every
// other session, and nothing is said about it.
//
// When the context was CANCELLED the request learned nothing about the runtime —
// the caller hung up, or the service is stopping — so no Reason is set and the
// answer stays the old bare unreachable. A deadline is not a cancel: it is the
// runtime that ran out of time, which is exactly the silence this reason names.
func (d *Driver) silent(ctx context.Context, message string) *fleet.Error {
	fe := &fleet.Error{
		Kind:      fleet.ErrorUnreachable,
		Message:   message,
		Machine:   d.machine,
		Retryable: true,
	}
	if !errors.Is(context.Cause(ctx), context.Canceled) {
		fe.Reason = fleet.ReasonRuntimeSilent
	}
	return fe
}

// unsupportedRoute is the typed refusal a 2.x seam miss becomes on the wire
// (muster #696): the 1.x route the caller asked for has no translation
// registered, so nothing was sent. Any other error is handed back as it is.
func (d *Driver) unsupportedRoute(err error) error {
	var missing *wire2UnsupportedRoute
	if errors.As(err, &missing) {
		return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine, Message: err.Error()}
	}
	return err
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
		if i > 0 && idSegment(s) {
			segs[i] = ":id"
		}
	}
	return "opencode.engine " + method + " /" + strings.Join(segs, "/")
}

// idSegment reports whether a path segment is an id rather than a route word
// (muster #555, #696): the runtime's ids carry a typed prefix (ses_, msg_,
// prt_) or are long enough that no route word is, which is what lets the seam
// table fold `/session/ses_1` and `/session/:id` to the same key.
func idSegment(s string) bool {
	return strings.HasPrefix(s, "ses_") || strings.HasPrefix(s, "msg_") || strings.HasPrefix(s, "prt_") || len(s) > 20
}
