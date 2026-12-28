package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
)

// The MCP endpoint — muster #638. A session lists sessions, messages one and
// answers one, and reads what the receiver of its own message last wrote (muster
// #718), through four tools, served over MCP's streamable HTTP transport
// on this machine's loopback address, authenticated by the session's own
// credential (muster #637).
//
// # A tool call is an ordinary request
//
// Nothing here delivers anything. A tool call is turned into the HTTP request
// it stands for and served through the same mux, so the session gate, the
// grants, the holds, the labels, both audit trails and the startup reconcile
// refusal apply to it exactly as they apply to that request made by hand. The
// session, the machine and the request named in a tool call's arguments become
// the path values every one of those reads.
//
// # The transport, and what it leaves out
//
// Every answer is one application/json body. There is no stream, no server-sent
// message and no Mcp-Session-Id: the credential is the only state a call needs.

// MCPPath is where the tool endpoint is served. The service's start hands it to
// the drivers as part of the loopback URL a session's runtime connects to.
const MCPPath = "/v1/mcp"

const mcpPattern = "POST " + MCPPath

// The protocol revisions this endpoint speaks. Both open with `initialize`.
const (
	mcpVersionDefault = "2025-06-18"
	mcpVersionLater   = "2025-11-25"
)

func mcpSupported(version string) bool {
	return version == mcpVersionDefault || version == mcpVersionLater
}

// JSON-RPC error codes.
const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcNoSuchMethod   = -32601
	rpcInvalidParams  = -32602
)

// loopbackOnly refuses a request that did not arrive from this machine over its
// loopback address, naming it that way. The remote address, the address it was
// accepted on and Host must all be loopback, and so must Origin when a client
// sends one: a page in a browser on this machine reaches loopback too, and its
// origin is what tells it apart.
func loopbackOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		ok := local != nil && loopbackAddress(local.String()) &&
			loopbackAddress(r.RemoteAddr) && loopbackName(r.Host)
		for _, origin := range r.Header.Values("Origin") {
			u, err := url.Parse(origin)
			ok = ok && err == nil && loopbackName(u.Host)
		}
		if !ok {
			// 403 and not unauthorized's usual 401: the MCP transport asks for
			// 403 on a bad origin.
			writeErrorStatus(w, http.StatusForbidden, &fleet.Error{
				Kind: fleet.ErrorUnauthorized, Reason: fleet.ReasonNotLoopback,
				Message: "this endpoint serves only the loopback address: connect from this machine, naming " +
					"127.0.0.1, [::1] or localhost",
			})
			return
		}
		next(w, r)
	}
}

// loopbackAddress reports whether a "host:port" address is a loopback one.
func loopbackAddress(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// loopbackName reports whether a Host or Origin host names loopback, with or
// without a port.
func loopbackName(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type mcpServer struct {
	svc *Service
	// mux serves the requests tool calls stand for: the service's own.
	mux http.Handler
	// handshakeOnly answers what a client asks when it connects and refuses
	// every tool call (muster #639): the caller's session is not known yet, or
	// this service is not serving yet.
	handshakeOnly bool
}

func handleMCP(svc *Service, mux http.Handler) http.HandlerFunc {
	m := &mcpServer{svc: svc, mux: mux}
	return m.serve
}

// mcpEndpoint is POST /v1/mcp: a session's own credential gets the tools, and a
// token minted for a session that has no id yet gets the handshake alone.
//
// muster #639: a runtime connects its tool servers as soon as its process is up
// and never tries a failed one again, and on some runtimes the session is named
// only after that. Refusing the connection then would leave the session without
// the tool for its whole life, while the handshake and the tool list are the
// same for every session and say nothing about any.
func mcpEndpoint(svc *Service, cfg Config, mux http.Handler) http.HandlerFunc {
	full := withAuth(svc, cfg, handleMCP(svc, mux))
	early := &mcpServer{svc: svc, handshakeOnly: true}
	return loopbackOnly(func(w http.ResponseWriter, r *http.Request) {
		if svc.sessionCredentialStore().Unbound(bearerOf(r)) {
			early.serve(w, r)
			return
		}
		full(w, r)
	})
}

// StartupHandler serves this machine's loopback address before the service is
// ready (muster #639). The runtimes of the sessions it starts again at its own
// start connect the messaging tool then, and a tool server that could not be
// reached is never tried again.
//
// It answers the tool endpoint's handshake to a session credential and nothing
// else. Every other request is dropped without an answer, so that a probe reads
// "not up yet" exactly as it does of a port that is not open: an answer with a
// status would read as some other service on the address.
func (svc *Service) StartupHandler() http.Handler {
	early := &mcpServer{svc: svc, handshakeOnly: true}
	mux := http.NewServeMux()
	mux.HandleFunc(mcpPattern, loopbackOnly(func(w http.ResponseWriter, r *http.Request) {
		store := svc.sessionCredentialStore()
		token := bearerOf(r)
		if _, ok := store.Lookup(token); !ok && !store.Unbound(token) {
			panic(http.ErrAbortHandler)
		}
		early.serve(w, r)
	}))
	// Everything else is dropped, the mux's own 404 and 405 included. A GET of
	// the endpoint is the client's probe for a stream, and gets the answer it
	// gets once the service is up.
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	mux.HandleFunc("GET "+MCPPath, loopbackOnly(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	return mux
}

func (m *mcpServer) serve(w http.ResponseWriter, r *http.Request) {
	p := principalOrZero(r)
	if !m.handshakeOnly && !p.isSession() {
		writeError(w, &fleet.Error{Kind: fleet.ErrorUnauthorized, Reason: fleet.ReasonSessionOnly,
			Message: "this endpoint serves a session acting as itself: present the session's own credential, " +
				"from the file named by MUSTER_SESSION_TOKEN_FILE"})
		return
	}
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !mcpSupported(v) {
		writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
			Message: "unsupported MCP-Protocol-Version: this endpoint speaks " + mcpVersionDefault + " and " + mcpVersionLater})
		return
	}

	// JSON escaping can write one byte as six, so the body is allowed that much
	// more than a message's own limit, which the input route checks on the
	// decoded text.
	limit := 6*int64(m.svc.MaxInputBytes()) + 64<<10
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		writeRPCError(w, http.StatusRequestEntityTooLarge, nil, rpcInvalidRequest,
			"the request body is over the limit of "+strconv.FormatInt(limit, 10)+" bytes")
		return
	}
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '[' {
		writeRPCError(w, http.StatusBadRequest, nil, rpcInvalidRequest, "batches are not accepted: send one message")
		return
	}
	var msg rpcRequest
	if err := json.Unmarshal(data, &msg); err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, rpcParseError, "the body is not a JSON-RPC message")
		return
	}
	if msg.JSONRPC != "2.0" {
		writeRPCError(w, http.StatusBadRequest, msg.ID, rpcInvalidRequest, `the message must carry "jsonrpc": "2.0"`)
		return
	}
	// A notification, or a client's answer to something: there is nothing to say.
	if msg.ID == nil || msg.Method == "" {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch msg.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		// muster #640: the handshake is the one proof that a session's runtime
		// reached the tool, and its state says so from then on.
		m.svc.sessionCredentialStore().ToolConnected(bearerOf(r))
		version := mcpVersionDefault
		if mcpSupported(params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		build := "unstamped"
		if v := m.svc.build.Version; v != nil {
			build = *v
		}
		writeRPCResult(w, msg.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "muster", "version": build},
			"instructions":    mcpInstructions,
		})
	case "ping":
		writeRPCResult(w, msg.ID, map[string]any{})
	case "tools/list":
		writeRPCResult(w, msg.ID, map[string]any{"tools": mcpTools})
	case "tools/call":
		if m.handshakeOnly {
			writeRPCResult(w, msg.ID, toolResult(toolError{Kind: fleet.ErrorUnreachable,
				Message: "the session is still starting: nothing was done, try again"}, true))
			return
		}
		m.call(w, r, msg)
	default:
		writeRPCError(w, http.StatusOK, msg.ID, rpcNoSuchMethod, "unknown method "+strconv.Quote(msg.Method))
	}
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func writeRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	if id == nil {
		id = json.RawMessage("null")
	}
	writeJSON(w, status, rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}})
}

// The tools. Each description stands on its own: an agent with no other
// instructions has to be able to find a session, send to it, and read what
// happened.

const mcpInstructions = "Tools to message other agent sessions. Use list_sessions to find a session, " +
	"send_message to send it text, and reply to answer a message whose first line reads " +
	"`[from #<number>: …]`. When a session you wrote to stops without replying you are told in a message " +
	"that begins `request #<number>:`; read_answer then gives its final message."

const mcpOutcomes = "The result's `outcome` says what happened to the text: " +
	"`submitted` or `delivered` — the session received it; " +
	"`queued` — accepted, submission not confirmed; " +
	"`deferred` — accepted and held: do not send it again. It is delivered when the session can take it, " +
	"or with `turn: \"next\"` when the session has another turn, unless it expires first; " +
	"`refused` — nothing was delivered, `reason` says why; " +
	"`stalled` — nothing was delivered, the session has stopped responding; " +
	"`ended` — the session's process exited during delivery; " +
	"`unknown` — it may or may not have arrived, do not assume either and do not blindly resend. " +
	"A `limited: true` on a deferred result says the receiving session had already taken its hour's " +
	"messages from sessions, so this one waits for its next turn; do not resend it. " +
	"An error marked `unreachable` may also have arrived."

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func mcpSchema(required []string, properties map[string]any) map[string]any {
	s := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func mcpProperty(kind, description string) map[string]any {
	return map[string]any{"type": kind, "description": description}
}

var mcpTools = []mcpTool{
	{
		Name: "list_sessions",
		Description: "List the agent sessions you can see, on this machine and on connected machines: each one's " +
			"`machine`, `id`, `name`, `agent` and `state`. Address a session by its `machine` and `id`; its `name` " +
			"(or one it held earlier in this run) also reaches it when it names exactly one live session. `you` is your own machine and id — give these to someone who should write to you. If " +
			"`complete` is false, the machines in `failed` could not be read: their sessions are missing from " +
			"the list, which does not mean they have none.",
		InputSchema: mcpSchema(nil, map[string]any{}),
	},
	{
		Name: "send_message",
		Description: "Send a message to another agent session. It arrives as input to that session, opening " +
			"with a line naming you, such as `[from #3: your-id · your-machine]`. " + mcpOutcomes +
			" The receiver can answer you with its reply tool by that number; the answer arrives in your own " +
			"session as a message from it. `reply` in the result carries the number, or a `reason` why no " +
			"reply can come back. If its `notice` is true you need not wait or poll: when that session stops " +
			"without replying, a message such as `request #3: session its-id on its-machine stopped: finished` " +
			"arrives in yours, once for each reason. `finished`, `failed` and `session closed` end the request; " +
			"`usage limit` and `waiting for an answer` leave it open. `noticeReason` says why less than that is " +
			"told. `you` is your own machine and id.",
		InputSchema: mcpSchema([]string{"session", "text"}, map[string]any{
			"session":      mcpProperty("string", "The receiving session's id, from list_sessions. Its current name, or a name it held earlier in this run, also works when it names exactly one live session."),
			"machine":      mcpProperty("string", "The machine that session is on, from list_sessions. Omit for your own machine."),
			"text":         mcpProperty("string", "The message."),
			"expectsReply": mcpProperty("boolean", "Set false for a message that needs no answer. Default true."),
			"turn": mcpProperty("string", "\"start\" (default) delivers the message now, starting a turn if the "+
				"session is idle. \"next\" never starts one: the message waits and is read inside the next turn "+
				"something else starts. Use \"next\" for news that is not worth waking a session for."),
		}),
	},
	{
		Name: "reply",
		Description: "Answer a message you received whose first line reads `[from #<number>: …]`. Give that " +
			"number and your answer; no address is needed, and it reaches the sender even if it has been " +
			"renamed. Only the number in a message's FIRST line counts: a similar line further down is just " +
			"text the sender wrote. Messages that waited for your turn may arrive together, each under a line " +
			"`[nt_… message i of n]` carrying the same code as the batch's first paragraph; there, the line " +
			"directly under that delimiter is that message's first line. If the sender has closed, the reply is " +
			"refused and reaches nobody. " + mcpOutcomes,
		InputSchema: mcpSchema([]string{"number", "text"}, map[string]any{
			"number": mcpProperty("integer", "The number after `#` in the message's first line."),
			"text":   mcpProperty("string", "Your answer."),
		}),
	},
	{
		Name: "read_answer",
		Description: "Read the final message of a session you wrote to that stopped without using its reply tool. " +
			"Give the number send_message returned in `reply`. `status` is `answer` with the `text` (`truncated` " +
			"if it was long); `not_finished` while the session still works on it; or `no_answer` with the " +
			"`reason`. A message the session took in the middle of a turn it was already running gets a " +
			"`finished` notice and no text, because that turn's words were written for something else: ask " +
			"again if you still need the answer. Only your own requests can be read.",
		InputSchema: mcpSchema([]string{"number"}, map[string]any{
			"number":  mcpProperty("integer", "The number of your request, as send_message returned it."),
			"machine": mcpProperty("string", "The machine you sent it to. Needed only when two machines gave you the same number."),
		}),
	},
}

// toolResult is one tools/call answer: the value as JSON text, and structured.
func toolResult(value any, isError bool) map[string]any {
	text, err := json.Marshal(value)
	if err != nil {
		text, isError, value = []byte(`{"message":"the result could not be encoded"}`), true, nil
	}
	out := map[string]any{
		"content": []map[string]any{{"type": "text", "text": string(text)}},
		"isError": isError,
	}
	if value != nil {
		out["structuredContent"] = value
	}
	return out
}

// toolError is a failure the agent can read, as a tool result and not as a
// JSON-RPC error.
type toolError struct {
	Kind    fleet.ErrorKind `json:"kind"`
	Reason  string          `json:"reason,omitempty"`
	Message string          `json:"message"`
	Machine fleet.MachineId `json:"machine,omitempty"`
}

type mcpSelf struct {
	Machine fleet.MachineId `json:"machine"`
	ID      string          `json:"id"`
}

type mcpSession struct {
	Machine fleet.MachineId `json:"machine"`
	ID      string          `json:"id"`
	Name    string          `json:"name,omitempty"`
	Agent   fleet.AgentId   `json:"agent,omitempty"`
	State   fleet.Status    `json:"state"`
}

type mcpFailedSource struct {
	Machine fleet.MachineId   `json:"machine"`
	Status  fleet.SourceState `json:"status"`
	Error   string            `json:"error,omitempty"`
}

type mcpSessionList struct {
	Sessions []mcpSession      `json:"sessions"`
	Complete bool              `json:"complete"`
	Failed   []mcpFailedSource `json:"failed,omitempty"`
	You      mcpSelf           `json:"you"`
}

type mcpDelivery struct {
	Outcome fleet.Outcome       `json:"outcome"`
	Reason  string              `json:"reason,omitempty"`
	HoldID  string              `json:"holdId,omitempty"`
	Limited bool                `json:"limited,omitempty"`
	Reply   *fleet.ReplyReceipt `json:"reply,omitempty"`
	You     mcpSelf             `json:"you"`
}

func (m *mcpServer) call(w http.ResponseWriter, r *http.Request, msg rpcRequest) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		writeRPCError(w, http.StatusOK, msg.ID, rpcInvalidParams, "tools/call needs a name and arguments")
		return
	}
	p := principalOrZero(r)
	_, id := p.sessionRuntimeAndID()
	you := mcpSelf{Machine: m.svc.Self(), ID: id}

	// arguments decodes strictly: a misspelled argument is refused by name
	// rather than ignored, the same rule the input route's body has (#320).
	arguments := func(into any) bool {
		raw := params.Arguments
		if len(raw) == 0 {
			raw = json.RawMessage("{}")
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(into); err != nil {
			writeRPCResult(w, msg.ID, toolResult(toolError{Kind: fleet.ErrorInvalid,
				Message: "bad arguments for " + params.Name + ": " + err.Error()}, true))
			return false
		}
		return true
	}
	invalid := func(message string) {
		writeRPCResult(w, msg.ID, toolResult(toolError{Kind: fleet.ErrorInvalid, Message: message}, true))
	}

	switch params.Name {
	case "list_sessions":
		var args struct{}
		if !arguments(&args) {
			return
		}
		status, body := m.replay(r, http.MethodGet, "/v1/sessions", nil)
		var col fleet.Collection[fleet.Session]
		if status != http.StatusOK || json.Unmarshal(body, &col) != nil {
			writeRPCResult(w, msg.ID, toolResult(failure(status, body), true))
			return
		}
		out := mcpSessionList{Sessions: []mcpSession{}, Complete: col.Complete(), You: you}
		for _, s := range col.Items() {
			out.Sessions = append(out.Sessions, mcpSession{Machine: s.Machine, ID: s.ID, Name: s.Name, Agent: s.Agent, State: s.State.Status})
		}
		for _, src := range col.Sources() {
			if src.Status != fleet.SourceOK {
				out.Failed = append(out.Failed, mcpFailedSource{Machine: src.Machine, Status: src.Status, Error: src.Error})
			}
		}
		writeRPCResult(w, msg.ID, toolResult(out, false))

	case "send_message":
		var args struct {
			Session      string          `json:"session"`
			Machine      fleet.MachineId `json:"machine"`
			Text         string          `json:"text"`
			ExpectsReply *bool           `json:"expectsReply"`
			Turn         string          `json:"turn"`
		}
		if !arguments(&args) {
			return
		}
		if args.Machine == "" {
			args.Machine = m.svc.Self()
		}
		// "." and ".." cannot be a path segment: the mux would answer with a
		// redirect to some other route.
		if args.Session == "" || args.Session == "." || args.Session == ".." {
			invalid("session is required: give the id list_sessions reports")
			return
		}
		if args.Machine == "." || args.Machine == ".." {
			invalid("machine is not a machine id")
			return
		}
		path := "/v1/machines/" + url.PathEscape(string(args.Machine)) + "/sessions/" + url.PathEscape(args.Session) + "/input"
		send := map[string]any{"text": args.Text, "expectsReply": args.ExpectsReply}
		if args.Turn != "" {
			send["turn"] = args.Turn
		}
		m.deliver(w, r, msg.ID, path, send, you)

	case "reply":
		var args struct {
			Number int    `json:"number"`
			Text   string `json:"text"`
		}
		if !arguments(&args) {
			return
		}
		request, ok := m.svc.requests.byNumber(p.session.Handle, args.Number)
		if !ok {
			if m.refuseRelaunching(w, msg.ID, p) {
				return
			}
			// The row may have ended, and moved the record, since the look above.
			request, ok = m.svc.requests.byNumber(p.session.Handle, args.Number)
		}
		if !ok {
			writeRPCResult(w, msg.ID, toolResult(toolError{Kind: fleet.ErrorNotFound, Reason: fleet.ReasonNoSuchRequest,
				Message: "this session holds no message numbered " + strconv.Itoa(args.Number)}, true))
			return
		}
		path := "/v1/machines/" + url.PathEscape(string(request.Origin)) + "/requests/" + url.PathEscape(request.Request) + "/input"
		m.deliver(w, r, msg.ID, path, map[string]any{"text": args.Text}, you)

	case "read_answer":
		var args struct {
			Number  int             `json:"number"`
			Machine fleet.MachineId `json:"machine"`
		}
		if !arguments(&args) {
			return
		}
		sent := m.svc.requests.sentAs(p.session.Handle, args.Number, args.Machine)
		if len(sent) == 0 {
			if m.refuseRelaunching(w, msg.ID, p) {
				return
			}
			sent = m.svc.requests.sentAs(p.session.Handle, args.Number, args.Machine)
		}
		if len(sent) == 0 {
			writeRPCResult(w, msg.ID, toolResult(toolError{Kind: fleet.ErrorNotFound, Reason: fleet.ReasonNoSuchRequest,
				Message: "this session sent no request numbered " + strconv.Itoa(args.Number)}, true))
			return
		}
		if len(sent) > 1 {
			// Each machine numbers what its own sessions receive.
			var where []string
			for _, r := range sent {
				where = append(where, r.Session+" on "+string(r.Machine))
			}
			invalid("number " + strconv.Itoa(args.Number) + " names more than one of your requests: to " +
				strings.Join(where, ", ") + ". Give `machine` too")
			return
		}
		status, body := m.replay(r, http.MethodGet, "/v1/machines/"+url.PathEscape(string(m.svc.Self()))+
			"/requests/"+url.PathEscape(sent[0].ID)+"/final-message", nil)
		var out fleet.FinalMessage
		if status != http.StatusOK || json.Unmarshal(body, &out) != nil {
			writeRPCResult(w, msg.ID, toolResult(failure(status, body), true))
			return
		}
		writeRPCResult(w, msg.ID, toolResult(out, false))

	default:
		writeRPCError(w, http.StatusOK, msg.ID, rpcInvalidParams, "unknown tool "+strconv.Quote(params.Name))
	}
}

// refuseRelaunching answers a number the caller does not hold yet: a paced
// relaunch is still bringing the caller up, and the records of the session it
// replaces have not moved to it (muster #766).
func (m *mcpServer) refuseRelaunching(w http.ResponseWriter, id json.RawMessage, p Principal) bool {
	if !m.svc.relaunch.replacingSession(p.session.Runtime, p.session.ID, p.session.Handle) {
		return false
	}
	refusal := relaunchingRefusal(m.svc.Self(), p.session.ID)
	writeRPCResult(w, id, toolResult(toolError{Kind: refusal.Kind, Reason: refusal.Reason, Message: refusal.Message}, true))
	return true
}

// deliver replays one send and reports its receipt. A receipt of any outcome is
// a normal result; an error answer is a tool error.
func (m *mcpServer) deliver(w http.ResponseWriter, r *http.Request, id json.RawMessage, path string, body map[string]any, you mcpSelf) {
	raw, err := json.Marshal(body)
	if err != nil {
		writeRPCResult(w, id, toolResult(toolError{Kind: fleet.ErrorInvalid, Message: "the message could not be encoded"}, true))
		return
	}
	status, answer := m.replay(r, http.MethodPost, path, raw)
	var receipt fleet.DeliveryReceipt
	if status != http.StatusOK || json.Unmarshal(answer, &receipt) != nil {
		writeRPCResult(w, id, toolResult(failure(status, answer), true))
		return
	}
	writeRPCResult(w, id, toolResult(mcpDelivery{
		Outcome: receipt.Outcome, Reason: receipt.Reason, HoldID: receipt.HoldID,
		Limited: receipt.Limited, Reply: receipt.Reply, You: you,
	}, false))
}

// failure reads the error envelope of a replayed request.
func failure(status int, body []byte) toolError {
	var env fleet.ErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil || env.Error.Kind == "" {
		return toolError{Kind: fleet.ErrorInvalid, Message: "the request was not served (status " + strconv.Itoa(status) + ")"}
	}
	return toolError{Kind: env.Error.Kind, Reason: env.Error.Reason, Message: env.Error.Message, Machine: env.Error.Machine}
}

// replay serves one request through the service's own mux as the caller of r.
// It starts empty: only the credential, the caller's deadline and the address it
// came from are carried over, so no header a client put on its MCP request —
// an on-behalf-of, a human-relay or acting-person assertion, a proof — reaches
// the request made for it.
func (m *mcpServer) replay(r *http.Request, method, path string, body []byte) (int, []byte) {
	// A context of its own, so nothing resolved for the MCP request is inherited,
	// that still ends when the client goes away.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := context.AfterFunc(r.Context(), cancel)
	defer stop()

	var reader io.Reader = http.NoBody
	if body != nil {
		reader = bytes.NewReader(body)
	}
	inner, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1"+path, reader)
	if err != nil {
		return http.StatusBadRequest, nil
	}
	inner.RemoteAddr = r.RemoteAddr
	for _, name := range []string{"Authorization", "Fleet-Deadline-Ms"} {
		if v := r.Header.Get(name); v != "" {
			inner.Header.Set(name, v)
		}
	}
	if body != nil {
		inner.Header.Set("Content-Type", "application/json")
	}
	out := &bufferedResponse{header: http.Header{}}
	m.mux.ServeHTTP(out, inner)
	if out.status == 0 {
		out.status = http.StatusOK
	}
	return out.status, out.body.Bytes()
}

// bufferedResponse keeps a replayed request's answer in memory.
type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header { return b.header }

func (b *bufferedResponse) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *bufferedResponse) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)
	return b.body.Write(p)
}

// SetReadDeadline and SetWriteDeadline exist so a handler that bounds its own
// I/O through http.ResponseController finds nothing to bound rather than an
// error.
func (b *bufferedResponse) SetReadDeadline(time.Time) error  { return nil }
func (b *bufferedResponse) SetWriteDeadline(time.Time) error { return nil }
