package service

import (
	"encoding/json"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// # The API description (muster #744)
//
// GET /v1/openapi.json describes every route this build serves, so a client that
// holds only the installed service can learn what exists and what it answers.
//
// The table below is keyed by the router's own patterns, and a test holds the two
// sets equal: a route registered in buildMux needs a row here. The shapes are not
// written out, they are read off the Go types (openapi_schema.go). What IS written
// by hand, and nothing checks, is each route's query and header parameters: a
// handler that starts reading a new one needs it added to its row.
//
// The document is built from this build alone. It names no machine, no peer, no
// configured limit and no path, so two machines on one version serve the same
// bytes.

type apiParam struct {
	name, in, description string
	required, repeated    bool
	schema                map[string]any
}

type apiBody struct {
	t reflect.Type
	// required names the fields the route refuses a body without.
	required []string
	optional bool
	// strict says an unknown field is refused.
	strict bool
	// opaque describes a body that has no Go type here.
	opaque string
}

type apiAnswer struct {
	status      int
	description string
	// types are the JSON answer's type, or the several it may be.
	types []reflect.Type
	// lean adds the shapes the types take under ?detail=summary|list.
	lean bool
	// media are content types other than the JSON of types.
	media []apiMedia
}

type apiMedia struct {
	contentType string
	schema      map[string]any
}

type apiRoute struct {
	pattern string
	summary string
	// description says what the summary cannot, such as which grants a route
	// takes beyond the obvious one.
	description string
	params      []apiParam
	body        *apiBody
	answers     []apiAnswer
	// open routes do not authenticate with a bearer token.
	open string
}

func jsonBody[T any](required ...string) *apiBody {
	return &apiBody{t: reflect.TypeFor[T](), required: required}
}

func strictBody[T any](required ...string) *apiBody {
	b := jsonBody[T](required...)
	b.strict = true
	return b
}

func (b *apiBody) mayBeEmpty() *apiBody {
	b.optional = true
	return b
}

func answers[T any](status int, description string) apiAnswer {
	return apiAnswer{status: status, description: description, types: []reflect.Type{reflect.TypeFor[T]()}}
}

func okJSON[T any]() []apiAnswer { return []apiAnswer{answers[T](http.StatusOK, "OK")} }

func accepted[T any]() []apiAnswer { return []apiAnswer{answers[T](http.StatusAccepted, "Accepted")} }

var (
	stringSchema  = map[string]any{"type": "string"}
	integerSchema = map[string]any{"type": "integer"}
	timeSchema    = map[string]any{"type": "string", "format": "date-time"}
	binarySchema  = map[string]any{"type": "string", "format": "binary"}
)

func enumSchema(values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values}
}

func inQuery(name, description string) apiParam {
	return apiParam{name: name, in: "query", description: description, schema: stringSchema}
}

func inHeader(name, description string) apiParam {
	return apiParam{name: name, in: "header", description: description, schema: stringSchema}
}

func (p apiParam) as(schema map[string]any) apiParam { p.schema = schema; return p }
func (p apiParam) many() apiParam                    { p.repeated = true; return p }
func (p apiParam) must() apiParam                    { p.required = true; return p }

var (
	pDeadline = inHeader("Fleet-Deadline-Ms", "Shortens the time this call may take, in milliseconds. It never lengthens it.").as(integerSchema)
	pScope    = inQuery("scope", "`fleet` (the default) asks every machine, `local` only this one.").
			as(enumSchema(string(ScopeLocal), string(ScopeFleet)))
	pRuntime     = inQuery("runtime", "The runtime that holds the session, when the id alone does not say.")
	pStartedAt   = inQuery("startedAt", "Refuses the call if the session under this id started at another time.").as(timeSchema)
	pLabel       = inQuery("label", "`key:value`; every pair given must match.").many()
	pLimit       = inQuery("limit", "The most entries to answer.").as(integerSchema)
	pVerifyOne   = inQuery("machine", "Only this machine's own id is accepted; another is refused.")
	pIdemKey     = inHeader("Idempotency-Key", "Makes a repeat of this call answer as the first one did.")
	pHumanProof  = inHeader(humanProofHeader, "Proof that a person wrote this text, where the machine asks for one.")
	pCloseReason = inQuery("reason", "A label for why the session is closed, kept on its closed record (muster #993): "+
		"one line of at most 200 bytes, refused when longer. It is not content.")
	// pSessionProof is the create's and the close's (muster #914, #993).
	pSessionProof = inHeader(sessionProofHeader, "The calling session's own credential, beside the bearer: proof "+
		"of which session opens this one, recorded as `parent`. It grants nothing. Send it only to that session's own machine.")

	// onSession is what every route on one session reads.
	onSession     = []apiParam{pRuntime, pStartedAt, pDeadline}
	pActingPerson = inHeader(actingPersonHeader, "The person this call is made for.")
	pActingIssuer = inHeader(actingIssuerHeader, "Who vouches for that person.")
	// onChange is what a route that changes a session reads.
	onChange = with(onSession, pActingPerson, pActingIssuer)
	// onEvents selects what both event transports report.
	onEvents = []apiParam{pScope, inQuery("session", "A session id to report.").many(),
		inQuery("cwdPrefix", "Only sessions working under this directory."),
		inQuery("machine", "Only this machine."),
		inQuery("epoch", "The `epoch` the cursor came from.")}
)

func with(base []apiParam, more ...apiParam) []apiParam {
	return append(slices.Clone(base), more...)
}

const (
	machinePath    = "/v1/machines/{machine}"
	sessionPath    = machinePath + "/sessions/{id}"
	runtimePath    = "/v1/runtimes/{runtime}"
	credentialPath = runtimePath + "/credentials/{provider}"
)

// eventPayloads is which type each event kind carries in `payload`.
var eventPayloads = []struct {
	kinds []fleet.EventKind
	t     reflect.Type
}{
	{[]fleet.EventKind{fleet.EventSessionCreated}, reflect.TypeFor[fleet.Session]()},
	{[]fleet.EventKind{fleet.EventSessionState, fleet.EventSessionClosed}, reflect.TypeFor[fleet.SessionStatePayload]()},
	{[]fleet.EventKind{fleet.EventSessionRenamed}, reflect.TypeFor[fleet.SessionRenamed]()},
	{[]fleet.EventKind{fleet.EventSessionLabels}, reflect.TypeFor[fleet.SessionLabelsPayload]()},
	{[]fleet.EventKind{fleet.EventSessionRecord}, reflect.TypeFor[fleet.SessionRecordPayload]()},
	{[]fleet.EventKind{fleet.EventSessionLimited}, reflect.TypeFor[fleet.SessionLimitedPayload]()},
	{[]fleet.EventKind{fleet.EventSourceStatus}, reflect.TypeFor[fleet.SourceStatus]()},
	{[]fleet.EventKind{fleet.EventMachineQuota}, reflect.TypeFor[fleet.MachineQuotaPayload]()},
	{[]fleet.EventKind{fleet.EventMachineAccount}, reflect.TypeFor[fleet.MachineAccountPayload]()},
	{[]fleet.EventKind{fleet.EventControlResync}, reflect.TypeFor[fleet.ControlResyncPayload]()},
	{[]fleet.EventKind{fleet.EventDeliveryDeferred, fleet.EventDeliveryReleased, fleet.EventDeliveryEnded},
		reflect.TypeFor[fleet.DeliveryHoldPayload]()},
	{[]fleet.EventKind{fleet.EventSessionResumed}, reflect.TypeFor[fleet.SessionResumedPayload]()},
}

// apiRoutes is one row for every pattern buildMux registers.
func apiRoutes() []apiRoute {
	sessions := answers[fleet.Collection[fleet.Session]](http.StatusOK,
		"OK. `detail=summary` and `detail=list` leave fields out, which is the second shape.")
	sessions.lean = true

	eventStream := apiAnswer{status: http.StatusOK,
		description: "A server-sent event stream. Each frame's `data` is one event, and `id` its cursor."}

	media := apiAnswer{status: http.StatusOK, description: "The image"}
	for _, contentType := range fleet.RecordMediaTypes {
		media.media = append(media.media, apiMedia{contentType, binarySchema})
	}

	login := okJSON[fleet.CredentialLogin]()

	return []apiRoute{
		{pattern: "GET /v1/health", summary: "This service's version, features and runtimes",
			answers: okJSON[healthAnswer]()},
		{pattern: "GET /v1/whoami", summary: "What the caller's credential may do",
			params: []apiParam{inQuery("machine", "Ask about this machine."),
				inQuery("peer", "Ask what this peer is granted here.")},
			answers: okJSON[fleet.GrantReport]()},
		{pattern: "GET /v1/machines", summary: "This machine and its peers",
			params:  []apiParam{inQuery("verify", "`1` asks every peer again first.").as(enumSchema("1")), pDeadline},
			answers: okJSON[fleet.Collection[fleet.MachineInfo]]()},
		{pattern: "GET /v1/runtimes", summary: "The runtimes a session can be created on",
			answers: okJSON[fleet.Collection[fleet.RuntimeInfo]]()},
		{pattern: "POST /v1/peer-key", summary: "Replace the calling peer's signing key",
			open: "A request signed with the key being replaced, in `Authorization`. A bearer token is refused.",
			body: jsonBody[peerKeyBody]("publicKey"), answers: okJSON[peerKeyAnswer]()},

		{pattern: "PUT " + credentialPath + "/api-key", summary: "Link a provider's API key",
			body: strictBody[apiKeyBody]("value"), answers: okJSON[fleet.RuntimeCredential]()},
		{pattern: "DELETE " + credentialPath + "/api-key", summary: "Unlink a provider's API key",
			answers: okJSON[fleet.CredentialRemoval]()},
		{pattern: "POST " + credentialPath + "/subscription/login", summary: "Start a subscription sign-in",
			answers: login},
		{pattern: "GET " + credentialPath + "/subscription/login", summary: "Where the current sign-in stands",
			answers: login},
		{pattern: "GET " + credentialPath + "/subscription/login/{id}", summary: "Where one sign-in stands",
			answers: login},
		{pattern: "PUT " + credentialPath + "/subscription/login/{id}", summary: "Submit the sign-in page's code",
			body: strictBody[loginCodeBody]("code"), answers: login},
		{pattern: "DELETE " + credentialPath + "/subscription", summary: "Sign out of a subscription",
			params: []apiParam{pVerifyOne,
				inQuery("confirmRevoke", "`true` confirms that the login is revoked at the provider, on every "+
					"machine it was issued to. A runtime whose sign-out revokes refuses the call without it.").as(enumSchema("true")),
				inQuery("account", "The account to sign out, by its id in the account list. Needed where the "+
					"machine holds more than one.")},
			answers: okJSON[fleet.CredentialRemoval]()},
		{pattern: "GET " + runtimePath + "/saved-credentials", summary: "Token files saved on this machine",
			params: []apiParam{pVerifyOne}, answers: okJSON[fleet.SavedCredentials]()},
		{pattern: "DELETE " + runtimePath + "/saved-credentials/{digest}", summary: "Remove a saved token file",
			params: []apiParam{pVerifyOne,
				inQuery("force", "`true` removes a file a sessionEnv entry still points at.").as(enumSchema("true"))},
			answers: okJSON[fleet.SavedCredentialRemoval]()},

		{pattern: "GET " + runtimePath + "/accounts", summary: "The runtime's accounts",
			params: []apiParam{pVerifyOne}, answers: okJSON[fleet.RuntimeAccounts]()},
		{pattern: "PUT " + runtimePath + "/accounts/default", summary: "Name the account new sessions use",
			params: []apiParam{pVerifyOne}, body: strictBody[defaultAccountBody]("id"),
			answers: okJSON[fleet.AccountDefault]()},
		{pattern: "DELETE " + runtimePath + "/accounts/{id}", summary: "Remove an account from this machine",
			params: []apiParam{pVerifyOne,
				inQuery("newDefault", "The id of the default account afterwards, when the one removed is the default."),
				inQuery("noDefault", "`true` leaves no default, when the one removed is the default.").as(enumSchema("true"))},
			answers: okJSON[fleet.AccountRemoval]()},
		{pattern: "POST " + runtimePath + "/accounts/login", summary: "Start adding an account",
			params: []apiParam{pVerifyOne}, answers: login},
		{pattern: "GET " + runtimePath + "/accounts/login/{id}", summary: "Where adding an account stands",
			params: []apiParam{pVerifyOne}, answers: login},
		{pattern: "PUT " + runtimePath + "/accounts/login/{id}", summary: "Submit the code for a new account",
			params: []apiParam{pVerifyOne}, body: strictBody[loginCodeBody]("code"), answers: login},

		{pattern: "POST /v1/posture/dry-run", summary: "What a posture would become on each runtime",
			body: strictBody[postureDryRunBody]("posture"), answers: okJSON[postureDryRunAnswer]()},

		{pattern: "POST " + machinePath + "/runtimes/{runtime}/tool-servers/check",
			summary: "Whether the tool servers an agent definition names are available and reachable",
			description: "Takes the `read` grant. One row per named server, in request order, with fixed states " +
				"(`yes`, `no`, `not-known`) and reason codes. Starts no process and takes no measurement beyond " +
				"what GET /v1/runtimes asks; it may send one credential-less request to a remote server the " +
				"operator configured. A runtime or peer that cannot answer reads `not-known`. No credential, " +
				"address, command or error text appears in the answer.",
			params:  []apiParam{pDeadline},
			body:    strictBody[fleet.ToolServerCheckRequest]("agentSpec"),
			answers: okJSON[fleet.ToolServerCheck]()},

		{pattern: "GET /v1/sessions", summary: "The live sessions",
			params: []apiParam{pScope, inQuery("status", "Only sessions with this status."),
				inQuery("agent", "Only sessions running this agent."),
				inQuery("cwdPrefix", "Only sessions working under this directory."),
				inQuery("machine", "Only this machine."), pLabel,
				inQuery("detail", "How much of each session is answered.").
					as(enumSchema("full", string(DetailSummary), string(DetailList))),
				inHeader("If-None-Match", "An `ETag` from an earlier answer."), pDeadline},
			answers: []apiAnswer{sessions, {status: http.StatusNotModified, description: "Unchanged since the `ETag` sent"}}},
		{pattern: "GET /v1/sessions/closed", summary: "Records of sessions that ended",
			params: []apiParam{pScope, inQuery("since", "Closed at or after this time.").as(timeSchema),
				inQuery("before", "Closed before this time, to page back.").as(timeSchema), pLimit, pLabel, pDeadline},
			answers: okJSON[fleet.Collection[fleet.ClosedSession]]()},
		{pattern: "GET /v1/sessions/watch", summary: "Wait for events (long poll)",
			params: with(onEvents, inQuery("since", "The `cursor` of the last answer.").as(integerSchema),
				inQuery("wait", "The longest to wait, in milliseconds.").as(integerSchema), pDeadline),
			answers: okJSON[watchResponse]()},
		{pattern: "POST " + machinePath + "/sessions", summary: "Create a session",
			description: "Takes the `create` grant. A body with `env`, `trustCwd`, `consents`, `mcpConfig` or " +
				"`settings`, or one whose `permissionMode`, `posture` or `agentSpec` lets the session act without " +
				"asking, takes `send` as well; the refusal names the field. An empty `env` takes nothing more.",
			params: []apiParam{pIdemKey.must(), pHumanProof, pSessionProof, pDeadline, pActingPerson, pActingIssuer},
			body:   jsonBody[createSessionBody]("cwd"), answers: []apiAnswer{answers[fleet.Session](http.StatusCreated, "Created")}},
		{pattern: "GET " + sessionPath, summary: "One session", params: onSession, answers: okJSON[fleet.Session]()},
		{pattern: "GET " + sessionPath + "/environment", summary: "The environment a session was given",
			params: onSession, answers: okJSON[fleet.SessionEnvironment]()},
		{pattern: "GET " + sessionPath + "/turns", summary: "What the session said",
			description: "A turn over 64 KiB is `truncated`; when this service can continue it, `rest` is the opaque cursor for the next chunk of that turn.",
			params: with(onSession, inQuery("since", "The `next` of an earlier answer."),
				inQuery("rest", "The `rest` of a cut turn. Not with `since` or `limit`."), pLimit),
			answers: okJSON[fleet.TurnsPage]()},
		{pattern: "GET " + sessionPath + "/record", summary: "The session's record",
			params: with(onSession, inQuery("since", "Read forward from this cursor. Not with `before`."),
				inQuery("before", "Read the entries behind this cursor."), pLimit),
			answers: okJSON[fleet.RecordPage]()},
		{pattern: "GET " + sessionPath + "/record/media/{ref}", summary: "One image of the record",
			params: onSession, answers: []apiAnswer{media}},
		{pattern: sentPattern, summary: "What the session sent to other sessions",
			description: "Takes the `record` grant and follows the record switch. Lists the sends made with the session's " +
				"own credential, with how each ended and which message answered it.",
			params: with(onSession, pLimit), answers: okJSON[fleet.SentPage]()},
		{pattern: sentOutcomePattern, summary: "Say how a held message ended",
			description: "For the machine a message was sent to, which held it. `machine` is the sending session's and " +
				"`message` the id it gave.",
			params: []apiParam{pDeadline}, body: strictBody[fleet.SentReport]("state"), answers: okJSON[fleet.Ack]()},
		{pattern: "GET " + sessionPath + "/composer", summary: "Text typed into the session and not sent",
			params: onSession, answers: okJSON[fleet.ComposerRead]()},
		{pattern: "POST " + sessionPath + "/input", summary: "Send a message",
			params: with(onChange, pIdemKey, pHumanProof), body: strictBody[sendBody]("text"),
			answers: []apiAnswer{answers[fleet.DeliveryReceipt](http.StatusOK,
				"A receipt. A refused delivery answers 200 too: read `outcome`.")}},
		{pattern: replyPattern, summary: "Reply to a request a session sent",
			params: []apiParam{pIdemKey, pDeadline, pActingPerson, pActingIssuer},
			body:   strictBody[replyBody]("text"), answers: okJSON[fleet.DeliveryReceipt]()},
		{pattern: stopPattern, summary: "Tell a request's sender that its receiver stopped",
			description: "For the machine the request was sent to, which says that the session there stopped without " +
				"replying. `machine` is the one that sent the request. Repeating a reason delivers nothing twice.",
			params: []apiParam{pDeadline}, body: strictBody[stopBody]("reason"), answers: okJSON[fleet.Ack]()},
		{pattern: finalMessagePattern, summary: "The receiver's final message for a request",
			description: "Takes the `send` grant. Answered to the session that sent the request and, on the machine " +
				"that received it, to the machine that sent it. `machine` is the one that sent the request.",
			params: []apiParam{pDeadline}, answers: okJSON[fleet.FinalMessage]()},
		{pattern: "GET " + sessionPath + "/holds", summary: "Sends held for a session",
			params: onSession, answers: okJSON[fleet.HoldList]()},
		{pattern: "DELETE " + sessionPath + "/holds/{holdId}", summary: "Cancel a held send",
			params: onChange, answers: okJSON[fleet.Hold]()},
		{pattern: "GET " + machinePath + "/input-audit", summary: "What this machine accepted as input",
			params: []apiParam{inQuery("session", "A session id."), inQuery("principal", "Who sent."),
				inQuery("sha256", "The sha256 of the message text, in hex."),
				inQuery("since", "From this time.").as(timeSchema), inQuery("until", "Up to this time.").as(timeSchema), pLimit},
			answers: okJSON[InputAuditPage]()},
		{pattern: speakerPattern, summary: "Who typed the input the session is acting on",
			description: "Takes the `read` grant. A session's own credential reads its own session and no other. " +
				"`person` is null when the last input carried no valid human proof, or whose text the session is " +
				"acting on cannot be told.",
			params: onSession, answers: okJSON[fleet.Speaker]()},
		{pattern: "POST " + sessionPath + "/respond", summary: "Answer the session's question",
			params: onChange, body: jsonBody[fleet.Response](), answers: okJSON[fleet.DeliveryReceipt]()},
		{pattern: "POST " + sessionPath + "/interrupt", summary: "Interrupt the turn",
			params: onChange, answers: accepted[fleet.Ack]()},
		{pattern: "POST " + sessionPath + "/discard", summary: "Clear unsent text",
			params: with(onChange, inQuery("expect", "The composer digest last read."),
				inQuery("force", "`true` clears text this service did not place.").as(enumSchema("true", "false"))),
			answers: accepted[fleet.Ack]()},
		{pattern: "POST " + sessionPath + "/rename", summary: "Rename: a fixed id stays and only the name changes; otherwise the id moves with the name",
			params: onChange, body: jsonBody[renameBody]("name"), answers: accepted[fleet.RenameAck]()},
		{pattern: "POST " + sessionPath + "/keys", summary: "Press one named key",
			params: with(onChange, inQuery("expect", "The composer digest last read.")),
			body:   jsonBody[keysBody]("key"), answers: okJSON[fleet.DeliveryReceipt]()},
		{pattern: "POST " + sessionPath + "/labels", summary: "Set and delete labels",
			params: onChange, body: jsonBody[labelsBody]("labels"), answers: okJSON[fleet.Session]()},
		{pattern: "POST " + sessionPath + "/remote-control", summary: "Turn remote control on or off",
			params: onChange, body: jsonBody[remoteControlBody]("enabled"), answers: accepted[fleet.Ack]()},
		{pattern: "POST " + sessionPath + "/sleep", summary: "Change when an idle session's engine is stopped",
			description: "Takes the `send` grant. The value is held to the operator's `sleep` bounds; a runtime that cannot sleep answers `501`, reason `sleep-unsupported`.",
			params:      onChange, body: jsonBody[sleepBody]("sleepAfter"), answers: accepted[fleet.Ack]()},
		{pattern: "POST " + sessionPath + "/model", summary: "Switch a running session's model",
			params: onChange, body: jsonBody[switchModelBody]("model"), answers: okJSON[fleet.DeliveryReceipt]()},
		{pattern: "POST " + sessionPath + "/effort", summary: "Switch a running session's effort",
			params: onChange, body: jsonBody[switchEffortBody]("effort"), answers: okJSON[fleet.DeliveryReceipt]()},
		{pattern: "POST " + sessionPath + "/revive", summary: "Start a lost session again",
			description: "Takes the `create` and `send` grants: it starts a process with the caller's `env`.",
			params:      onChange, body: strictBody[fleet.ReviveRequest]("env"), answers: okJSON[fleet.Session]()},
		{pattern: "DELETE " + sessionPath, summary: "Close a session",
			description: "The closed record says who asked, in `closedFor`, with `reason` when one is given.",
			params:      with(onChange, pCloseReason, pSessionProof), answers: accepted[fleet.Ack]()},

		{pattern: "POST " + runtimePath + "/relaunch", summary: "Relaunch a runtime's sessions, a few at a time",
			params: []apiParam{pIdemKey.must(), pActingPerson, pActingIssuer},
			body:   strictBody[fleet.RelaunchRequest]().mayBeEmpty(), answers: accepted[fleet.RelaunchRun]()},
		{pattern: "GET " + runtimePath + "/relaunch/{id}", summary: "One relaunch run",
			answers: okJSON[fleet.RelaunchRun]()},
		{pattern: "DELETE " + runtimePath + "/relaunch/{id}", summary: "Cancel a relaunch run",
			params: []apiParam{pActingPerson, pActingIssuer}, answers: okJSON[fleet.RelaunchRun]()},
		{pattern: "POST " + runtimePath + "/quota/resume", summary: "Resume the sessions a usage limit stopped",
			params: []apiParam{pActingPerson, pActingIssuer}, body: strictBody[fleet.QuotaResumeRequest]().mayBeEmpty(),
			answers: []apiAnswer{answers[fleet.QuotaResumeStarted](http.StatusOK, "Nothing new was started"),
				answers[fleet.QuotaResumeStarted](http.StatusAccepted, "Started")}},

		{pattern: "GET /v1/events", summary: "The event stream",
			params: with(onEvents, inQuery("cursor", "Resume after this cursor.").as(integerSchema),
				inHeader("Last-Event-ID", "The same, as a reconnecting stream client sends it.")),
			answers: []apiAnswer{eventStream}},

		{pattern: "GET /v1/machine-list", summary: "The owner-signed machine list in force",
			answers: []apiAnswer{{status: http.StatusOK, description: "The signed list, byte for byte as signed",
				media: []apiMedia{{"application/json", map[string]any{"type": "object"}}}}}},
		{pattern: "PUT /v1/machine-list", summary: "Hand over a newer signed machine list",
			body: &apiBody{opaque: "A signed machine list, at most 1 MiB."}, answers: okJSON[fleet.MachineListReceipt]()},

		{pattern: "GET /v1/debug/pprof/{$}", summary: "The profiles this process offers",
			answers: okJSON[debugIndexBody]()},
		{pattern: "GET /v1/debug/pprof/{name}", summary: "One profile of this process",
			params: []apiParam{inQuery("seconds", "How long `profile` and `trace` sample.").as(integerSchema),
				inQuery("debug", "`1` or `2` answers text instead of the binary form.").as(integerSchema),
				inQuery("gc", "For `heap`: collect garbage first.")},
			answers: []apiAnswer{{status: http.StatusOK, description: "The profile",
				media: []apiMedia{{"application/octet-stream", binarySchema}, {"text/plain", stringSchema}}}}},

		{pattern: mcpPattern, summary: "Tools for a session, as JSON-RPC (loopback only, a session's own credential)",
			params: []apiParam{inHeader("MCP-Protocol-Version", "The protocol version the client speaks.")},
			body:   jsonBody[rpcRequest]("jsonrpc", "method"),
			answers: []apiAnswer{answers[rpcResponse](http.StatusOK, "A JSON-RPC result or error"),
				{status: http.StatusAccepted, description: "A notification was taken; no body"},
				{status: http.StatusBadRequest, description: "Not a message this endpoint takes",
					types: []reflect.Type{reflect.TypeFor[rpcResponse](), reflect.TypeFor[fleet.ErrorEnvelope]()}},
				{status: http.StatusRequestEntityTooLarge, description: "The body is too large",
					types: []reflect.Type{reflect.TypeFor[rpcResponse]()}}}},

		{pattern: "GET /v1/metrics", summary: "How long routes and loops take",
			params: []apiParam{inQuery("format", "`prometheus` answers text.").as(enumSchema("json", "prometheus")),
				inHeader("Accept", "`text/plain` answers text too.")},
			answers: []apiAnswer{{status: http.StatusOK, description: "OK",
				types: []reflect.Type{reflect.TypeFor[metricsBody]()},
				media: []apiMedia{{"text/plain", stringSchema}}}}},
		{pattern: "GET " + openAPIPath, summary: "This description",
			answers: []apiAnswer{{status: http.StatusOK, description: "An OpenAPI 3.1 document",
				media: []apiMedia{{"application/json", map[string]any{"type": "object"}}}}}},
	}
}

var pathParams = map[string]string{
	"machine":  "A machine id, from GET /v1/machines.",
	"id":       "The id the route before it names: a session, a sign-in attempt or a relaunch run. For a session it is an address — the id, the current name, or a name the open session used to hold (muster #871).",
	"runtime":  "A runtime id, from GET /v1/runtimes.",
	"provider": "A provider id of that runtime.",
	"ref":      "The reference an image entry of the record carries.",
	"holdId":   "The `holdId` of a held send.",
	"message":  "The id of a sent message, as the sending machine knows it.",
	"request":  "The number of the request being answered.",
	"name":     "A profile name, from GET /v1/debug/pprof/.",
	"digest":   "A saved credential's digest, from the saved-credentials list.",
}

var wildcard = regexp.MustCompile(`\{([A-Za-z0-9_]+)\}`)

// openAPIRoutePath turns a router pattern into the method and path a document
// files it under.
func openAPIRoutePath(pattern string) (method, path string) {
	method, path, _ = strings.Cut(pattern, " ")
	return strings.ToLower(method), strings.ReplaceAll(path, "{$}", "")
}

const openAPIDescription = "Every route of this build of the service.\n\n" +
	"**Errors.** A request that fails answers a non-2xx status with `ErrorEnvelope`: " +
	"`{\"error\": {\"kind\": …, \"message\": …}}`, with `reason` where a caller can act on it. " +
	"A path with no route answers 404 with reason `" + fleet.ReasonNoSuchRoute + "`, and a method a path does not " +
	"serve answers 405 with reason `" + fleet.ReasonMethodNotAllowed + "` and an `Allow` header.\n\n" +
	"**Lists.** A plural read answers `{\"items\": […], \"sources\": […], \"complete\": …}`, never a bare list. " +
	"`complete: false` means a machine did not answer, so an empty `items` is not \"none\".\n\n" +
	"**Session addresses (muster #871).** A `{id}` in a session route is an address: the session's id, its " +
	"current name, or a name the open session used to hold, resolved in that order. A read returns the session " +
	"with `previousNames` (newest first, absent when none); a call answered with a receipt rather than a session " +
	"carries the response header `Fleet-Name-Moved` — the current name, percent-encoded UTF-8 — present exactly " +
	"when the address resolved through an old name. An old name that fits several live sessions is refused `409` " +
	"with reason `ambiguous-name`; `close`, `interrupt`, `discard`, `keys` and `rename` through an old name are " +
	"refused `409` with reason `stale-name`.\n\n" +
	"**Times** are RFC 3339. **Response headers:** `Fleet-Clock` is this machine's time, `Fleet-Runtime` the " +
	"runtime that served the call, `Fleet-Runtime-Resolution: default` that it was chosen as the default, " +
	"`ETag` marks a session list, and `Retry-After` says when to ask again.\n\n" +
	"**Access.** A bearer token on every route that does not say otherwise; what a caller may do is its grants " +
	"(GET /v1/whoami)."

// buildOpenAPI writes the document for a set of routes.
func buildOpenAPI(routes []apiRoute) ([]byte, error) {
	g := newSchemaGen()

	g.overrides[fieldKey{reflect.TypeFor[createSessionBody](), "permissionMode"}] = func(schemaUse) map[string]any {
		return enumSchema(fleet.CreatePermissionModes()...)
	}
	g.overrides[fieldKey{reflect.TypeFor[eventEnvelope](), "payload"}] = func(schemaUse) map[string]any {
		var shapes []any
		for _, p := range eventPayloads {
			shapes = append(shapes, g.of(p.t, useAnswer))
		}
		return map[string]any{"anyOf": shapes, "description": eventPayloadNote()}
	}

	// muster #934: `marker` leaves in two steps; this one only says so.
	g.deprecated[fieldKey{reflect.TypeFor[createSessionBody](), "marker"}] = "Deprecated: " +
		"put the icon at the end of `name`."
	g.deprecated[fieldKey{reflect.TypeFor[fleet.Session](), "marker"}] = "Deprecated: " +
		"read the icon from the end of `name`."
	g.deprecated[fieldKey{reflect.TypeFor[fleet.RuntimePolicyScope](), "markers"}] = "Deprecated: " +
		"scope a rule by `agents`, or by runtime."

	// The envelope every failure answers, and the event both transports carry.
	errorRef := g.of(reflect.TypeFor[fleet.ErrorEnvelope](), useAnswer)
	eventRef := g.of(reflect.TypeFor[eventEnvelope](), useAnswer)

	paths := map[string]map[string]any{}
	for _, route := range routes {
		method, path := openAPIRoutePath(route.pattern)
		op := map[string]any{"summary": route.summary, "operationId": operationID(method, path)}

		params := []any{}
		for _, m := range wildcard.FindAllStringSubmatch(path, -1) {
			description, known := pathParams[m[1]]
			if !known {
				g.fail("%s: path parameter %q has no description", route.pattern, m[1])
			}
			params = append(params, map[string]any{"name": m[1], "in": "path", "required": true,
				"description": description, "schema": stringSchema})
		}
		for _, p := range route.params {
			one := map[string]any{"name": p.name, "in": p.in, "description": p.description, "schema": p.schema}
			if p.required {
				one["required"] = true
			}
			if p.repeated {
				one["schema"] = map[string]any{"type": "array", "items": p.schema}
				one["explode"] = true
			}
			params = append(params, one)
		}
		if len(params) > 0 {
			op["parameters"] = params
		}

		if b := route.body; b != nil {
			op["requestBody"] = g.requestBody(b)
		}
		if route.description != "" {
			op["description"] = route.description
		}
		if route.open != "" {
			op["security"] = []any{map[string]any{"peerSignature": []any{}}}
			op["description"] = route.open
		}

		responses := map[string]any{"default": map[string]any{
			"description": "Refused or failed",
			"content":     jsonContent(errorRef),
		}}
		for _, a := range route.answers {
			one := map[string]any{"description": a.description}
			content := map[string]any{}
			var shapes []any
			for _, t := range a.types {
				shapes = append(shapes, g.of(t, useAnswer))
				if a.lean {
					shapes = append(shapes, g.of(t, useLean))
				}
			}
			switch {
			case len(shapes) == 1:
				content["application/json"] = map[string]any{"schema": shapes[0]}
			case len(shapes) > 1:
				content["application/json"] = map[string]any{"schema": map[string]any{"anyOf": shapes}}
			}
			for _, m := range a.media {
				content[m.contentType] = map[string]any{"schema": m.schema}
			}
			if route.pattern == "GET /v1/events" && a.status == http.StatusOK {
				content["text/event-stream"] = map[string]any{"schema": eventRef}
			}
			if len(content) > 0 {
				one["content"] = content
			}
			responses[strconv.Itoa(a.status)] = one
		}
		op["responses"] = responses

		if paths[path] == nil {
			paths[path] = map[string]any{}
		}
		if _, twice := paths[path][method]; twice {
			g.fail("%s is described twice", route.pattern)
		}
		paths[path][method] = op
	}
	if g.err != nil {
		return nil, g.err
	}
	return json.Marshal(map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title": "muster",
			// The version of the API, not of the build: GET /v1/health says which
			// build is running.
			"version":     "1",
			"description": openAPIDescription,
		},
		// The address the description was read from: no machine is named.
		"servers":  []any{map[string]any{"url": "/"}},
		"security": []any{map[string]any{"bearer": []any{}}},
		"paths":    paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"bearer":        map[string]any{"type": "http", "scheme": "bearer"},
				"peerSignature": map[string]any{"type": "apiKey", "in": "header", "name": "Authorization"},
			},
			"schemas": g.components,
		},
	})
}

// requestBody is one route's body. The fields it refuses a body without, and
// whether it refuses an unknown one, are stated on the component.
func (g *schemaGen) requestBody(b *apiBody) map[string]any {
	if b.t == nil {
		return map[string]any{"required": true, "description": b.opaque,
			"content": jsonContent(map[string]any{"type": "object"})}
	}
	ref := g.of(b.t, useInput)
	name := componentName(b.t, useInput)
	if component := g.components[name]; component != nil {
		if len(b.required) > 0 {
			required := slices.Sorted(slices.Values(b.required))
			props, _ := component["properties"].(map[string]any)
			for _, field := range required {
				if props[field] == nil {
					g.fail("%s requires %q, which %s does not have", name, field, b.t)
				}
			}
			component["required"] = required
		}
		if b.strict {
			component["additionalProperties"] = false
		}
	}
	return map[string]any{"required": !b.optional, "content": jsonContent(ref)}
}

func jsonContent(schema map[string]any) map[string]any {
	return map[string]any{"application/json": map[string]any{"schema": schema}}
}

func operationID(method, path string) string {
	var b strings.Builder
	b.WriteString(method)
	for _, part := range strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || r == '{' || r == '}' || r == '-' || r == '.'
	}) {
		b.WriteString("_" + part)
	}
	if strings.HasSuffix(path, "/") {
		b.WriteString("_index")
	}
	return b.String()
}

// eventPayloadNote says which event kind carries which payload.
func eventPayloadNote() string {
	var lines []string
	for _, p := range eventPayloads {
		var kinds []string
		for _, k := range p.kinds {
			kinds = append(kinds, "`"+string(k)+"`")
		}
		lines = append(lines, strings.Join(kinds, ", ")+": "+componentName(p.t, useAnswer))
	}
	return "Which one is decided by `kind` — " + strings.Join(lines, "; ") + "."
}

var openAPIDocument = sync.OnceValues(func() ([]byte, error) { return buildOpenAPI(apiRoutes()) })

// handleOpenAPI answers GET /v1/openapi.json.
func handleOpenAPI() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := openAPIDocument()
		if err != nil {
			// A defect in this build, which a test holds off: said as one.
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported,
				Message: "this build could not describe itself: " + err.Error()})
			return
		}
		w.Header().Set("Fleet-Clock", time.Now().Format(time.RFC3339Nano))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
}
