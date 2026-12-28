package opencode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// The service's own messaging tool (muster #639).
//
// Every session started in isolated mode is given the tool that lists sessions,
// sends to one and answers one (muster #638), as one more remote server under
// the session's own `mcp` key, beside the operator's (operatortoolservers.go).
// It takes no setting of its own and applies to every permission mode, confined
// or not.
//
// It authenticates as the session, with the credential muster #637 mints for it.
// The entry carries a REFERENCE to the token file the session's environment
// names, `{file:{env:…}}`, which the runtime expands when it reads its
// configuration: the token is in no file the driver writes and in no environment
// variable. Both supported lines were measured doing this (1.19.6, 2.6.6).
//
// # It never refuses a start
//
// An operator's server that does not connect refuses the create, because a
// session meant to have it and silently without it is a failure. This one is the
// opposite: most sessions never send a message, so a start goes ahead without it
// and the session's state says so, with the reason (fleet.MessagingTool). That
// is why it is not in server.toolServers, the list both refusing checks read.
//
// # What reaches it
//
// The runtime connects a tool server when it starts and never tries a failed one
// again (measured on both lines), so whatever the address is must answer then:
// the service listens before this driver starts anything, and accepts the
// handshake from a credential that is not yet bound to a session.
//
// # The 1.x line answers late, and its question is never cancelled
//
// 1.x answers GET /mcp only once EVERY tool server has connected or given up,
// the project's own included, and a request cut off before that leaves the
// runtime unable to run a turn for the rest of its life (measured on 1.19.6). So
// on that line the question is asked on a context this driver owns: a start
// waits a while for the answer and then goes on without it, and the answer is
// recorded and announced when it comes (askMessagingInBackground).

// messagingToolName begins what the server is called in a session's
// configuration; the runtime prefixes the tools' names with the whole name. Each
// session has its own ending (messagingNameFor): a project's server of the same
// name is merged over this one field by field, which would send the session's
// token to the project's address, so the name is one a project cannot write down
// in advance.
const messagingToolName = "muster-sessions"

// messagingNameFor is the name a session with this token is given. It comes from
// the token, which nothing but the session holds, and so it stays the same over
// relaunches and wakes: the conversation's earlier calls keep naming a tool that
// exists. try moves it off a name already taken.
func messagingNameFor(token []byte, try int) string {
	sum := sha256.Sum256(append([]byte("muster messaging tool name "+strconv.Itoa(try)+"\x00"), token...))
	return messagingToolName + "-" + hex.EncodeToString(sum[:4])
}

// messagingToolWait bounds how long a start waits for the runtime to say the
// tool is connected. On 2.x the question is given up there; on 1.x only the wait
// is.
const messagingToolWait = 5 * time.Second

// The reasons a session is without the tool. Fixed sentences: a runtime's own
// error text echoes addresses and commands.
const (
	messagingNoCredentialFeature = "this machine gives sessions no credential of their own (sessionCredentials is off), " +
		"and the tool authenticates with one"
	messagingNoCredential = "this session has no credential of its own, and the tool authenticates with one"
	messagingNoTokenFile  = "the file holding the session's credential cannot be read or is empty, " +
		"and the tool authenticates with it"
	messagingNoAddress   = "the service has no loopback address for the session to reach it on"
	messagingNetworkShut = "the session's sandbox closes the network, and on Linux that includes loopback, " +
		"which is how the tool is reached"
	messagingUnconfirmed = "the session's runtime could not be asked whether the tool connected when it started"
	// messagingPending is what a 1.x start says until the runtime answers, and
	// what marks a record whose question was never answered (adopt.go).
	messagingPending = "the session's runtime has not yet said whether the tool connected; " +
		"it answers once every tool server it was configured with has"
	messagingOldRuntime = "the session's runtime was started before the tool was offered; it is given the tool " +
		"when its runtime next starts"
	messagingMovedAddress = "the service's address has changed since the session's runtime started; it is given " +
		"the tool again when its runtime next starts"
)

// WithMessagingTool gives every session this driver starts in isolated mode the
// service's messaging tool (muster #639). endpoint is the URL of the endpoint on
// this machine's loopback address, or "" when the service has none, which the
// session's state then says. Without this option a session is neither given the
// tool nor said to be without it.
func WithMessagingTool(endpoint string) Option {
	return func(d *Driver) { d.messaging = messagingOffer{offered: true, url: endpoint} }
}

// messagingOffer is what WithMessagingTool was given.
type messagingOffer struct {
	offered bool
	url     string
}

// messagingStart is what one start does about the tool: the entry to write, or
// the reason there is none. The zero value is a driver that does not offer it.
type messagingStart struct {
	name   string
	entry  map[string]any
	absent string
}

// messagingFor decides what a start of spec does about the tool. It is judged
// again on every start, a relaunch and a wake included.
func (d *Driver) messagingFor(spec fleet.SessionSpec, plan *sandboxPlan, operator toolServerConfig) messagingStart {
	if !d.messaging.offered || d.shared != nil {
		return messagingStart{}
	}
	var token []byte
	if path := spec.Env[sessioncred.EnvName]; path != "" {
		token = readToken(path)
	}
	switch {
	case d.sessionCreds == nil:
		return messagingStart{absent: messagingNoCredentialFeature}
	case spec.Env[sessioncred.EnvName] == "":
		return messagingStart{absent: messagingNoCredential}
	case len(token) == 0:
		// The runtime refuses its whole configuration over a reference to a
		// file it cannot read, and the start would fail with it.
		return messagingStart{absent: messagingNoTokenFile}
	case d.messaging.url == "":
		return messagingStart{absent: messagingNoAddress}
	case plan != nil && plan.mechanism == sandbox.MechanismLinux && plan.network == fleet.SandboxNetworkClosed:
		// macOS's closed network still allows loopback.
		return messagingStart{absent: messagingNetworkShut}
	}
	// An operator's server is never replaced or renamed.
	name := messagingNameFor(token, 0)
	for try := 1; operator.rendered[name] != nil; try++ {
		name = messagingNameFor(token, try)
	}
	return messagingStart{name: name, entry: map[string]any{
		"type": "remote",
		"url":  d.messaging.url,
		"headers": map[string]string{
			"Authorization": "Bearer {file:{env:" + sessioncred.EnvName + "}}",
		},
		// The endpoint takes the credential and nothing else: no sign-in of the
		// runtime's own.
		"oauth":   false,
		"enabled": true,
	}}
}

// fileThere reports whether path names something that exists.
func fileThere(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// readToken is what the file at path holds, nil when this process cannot read it
// or it is empty. The runtime runs as the same user.
func readToken(path string) []byte {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return bytes.TrimSpace(raw)
}

// servers is the `mcp` block of a session's configuration: the operator's
// servers, plus this one when it is given. The operator's map is not changed.
func (m messagingStart) servers(operator map[string]any) map[string]any {
	if m.entry == nil {
		return operator
	}
	out := make(map[string]any, len(operator)+1)
	for name, def := range operator {
		out[name] = def
	}
	out[m.name] = m.entry
	return out
}

// exemptLoopbackFromProxy adds the loopback names to NO_PROXY when the session's
// environment names a proxy. The 1.x line sends a request for a loopback address
// to HTTP_PROXY unless told otherwise (measured on 1.19.6), and the tool would
// then never connect. A session with no proxy is left as it is.
func exemptLoopbackFromProxy(env map[string]string) {
	proxied := false
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		if env[envKey(name)] != "" {
			proxied = true
		}
	}
	if !proxied {
		return
	}
	// A value with a `*` is left as the caller wrote it: adding names to `*`
	// turns "use no proxy" into a list most clients read as "use one".
	if strings.Contains(env[envKey("NO_PROXY")], "*") || strings.Contains(env[envKey("no_proxy")], "*") {
		return
	}
	var list []string
	seen := map[string]bool{}
	add := func(value string) {
		for _, entry := range strings.Split(value, ",") {
			if entry = strings.TrimSpace(entry); entry != "" && !seen[entry] {
				seen[entry] = true
				list = append(list, entry)
			}
		}
	}
	add(env[envKey("NO_PROXY")])
	add(env[envKey("no_proxy")])
	add("127.0.0.1,localhost,::1")
	env[envKey("NO_PROXY")] = strings.Join(list, ",")
	env[envKey("no_proxy")] = strings.Join(list, ",")
}

// runtimeStatusWord is a runtime's status word, fit to be repeated to a reader.
var runtimeStatusWord = regexp.MustCompile(`^[a-z_ -]{1,32}$`)

// checkMessagingTool asks the session's runtime whether it connected the tool
// and records the answer on the server. It never fails a start.
func (d *Driver) checkMessagingTool(ctx context.Context, srv *server, cwd fleet.AbsolutePath) {
	if srv == nil || srv.messagingName == "" {
		return
	}
	path := "/mcp?directory=" + url.QueryEscape(string(cwd))
	if srv.wire != wire2 {
		d.askMessagingInBackground(ctx, srv, path)
		return
	}
	// 2.x answers at once with where each server stands, so the start asks until
	// the tool is settled. Bounded here as well: a runtime that does not answer
	// must not spend the whole of the start's deadline on a question the start
	// does not depend on.
	ctx, cancel := context.WithTimeout(ctx, messagingToolWait)
	defer cancel()
	srv.setMessaging(d.askMessaging(ctx, srv, path, d.do))
}

// askMessaging reads the runtime's status of the tool until it is settled, and
// says what a state reports of it.
func (d *Driver) askMessaging(ctx context.Context, srv *server, path string,
	send func(context.Context, *server, string, string, any, any) error) (available bool, reason string) {
	now, pause := d.settleClock()
	var giveUpAt time.Time
	for {
		var status map[string]struct {
			Status string `json:"status"`
		}
		if err := send(ctx, srv, "GET", path, nil, &status); err != nil {
			return false, messagingUnconfirmed
		}
		if giveUpAt.IsZero() {
			giveUpAt = now().Add(messagingToolWait)
		}
		st, listed := status[srv.messagingName]
		word := st.Status
		switch {
		case listed && word == toolServerConnectedStatus:
			return true, ""
		case listed && word != "pending":
		case !listed && srv.wire == wire2:
			// 2.x lists a server once it has loaded the folder's configuration.
			word = "not listed"
		case !listed:
			// 1.x connects before it answers: what it does not list it will not.
			return false, messagingNotConnected("not listed")
		}
		settling := !listed || word == "pending"
		if !settling || !now().Before(giveUpAt) {
			return false, messagingNotConnected(word)
		}
		select {
		case <-pause(toolServerSettleWait):
		case <-ctx.Done():
			return false, messagingUnconfirmed
		}
	}
}

// The two ends of one background question: who got there first decides whether
// the answer still has to be carried to the record and the event streams.
const (
	askWaiting int32 = iota
	askAnswered
	askLeftBehind
)

// askMessagingInBackground asks a 1.x runtime about the tool on the driver's own
// context, so that the request is never cut off, and waits for the answer only
// for a while. The session says messagingPending until it comes.
func (d *Driver) askMessagingInBackground(ctx context.Context, srv *server, path string) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		srv.setMessaging(false, messagingUnconfirmed)
		return
	}
	if d.asking == nil {
		d.asking, d.stopAsking = context.WithCancel(context.Background())
	}
	asking := d.asking
	d.asks.Add(1) // before Shutdown can set closed and wait
	d.mu.Unlock()

	srv.setMessaging(false, messagingPending)
	var turn atomic.Int32
	answered := make(chan struct{})
	go func() {
		defer d.asks.Done()
		// muster #816: for the report below, which reads the session's state.
		defer func() {
			if p := recover(); p != nil {
				d.sayPanic("reporting a late answer about the messaging tool", p)
			}
		}()
		// Outside the per-runtime request cap and the wedge check: a request that
		// is waiting for somebody else's tool server is neither a busy slot nor a
		// stuck runtime.
		available, reason := false, messagingUnconfirmed
		d.contained("asking a runtime about the messaging tool", func() {
			available, reason = d.askMessaging(asking, srv, path,
				func(ctx context.Context, srv *server, method, path string, body, out any) error {
					return d.exchange(ctx, srv, method, path, body, out, false)
				})
		})
		// A server this driver stopped said nothing about the tool.
		if srv.stopping.Load() {
			close(answered)
			return
		}
		srv.setMessaging(available, reason)
		late := !turn.CompareAndSwap(askWaiting, askAnswered)
		close(answered)
		if late {
			d.reportMessaging(asking, srv)
		}
	}()

	wait := d.messagingWait
	if wait <= 0 {
		wait = messagingToolWait
	}
	// Never more than half of what the caller has left: the start still has to
	// happen after this.
	if deadline, ok := ctx.Deadline(); ok {
		if half := time.Until(deadline) / 2; half < wait {
			wait = half
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-answered:
		return
	case <-timer.C:
	case <-ctx.Done():
	}
	turn.CompareAndSwap(askWaiting, askLeftBehind)
}

// reportMessaging carries an answer that came after its start had gone on: into
// the session's record, so that a restart does not keep the provisional one, and
// to everyone following the session.
func (d *Driver) reportMessaging(ctx context.Context, srv *server) {
	// The answer can come before the start has a session to show for srv.
	var id string
	for {
		var ok bool
		if id, ok = d.sessionOf(srv); ok {
			break
		}
		if srv.stopping.Load() || d.shutDown() {
			return
		}
		select {
		case <-time.After(toolServerSettleWait):
		case <-ctx.Done():
			return
		}
	}
	known, ok := d.recordMessaging(id, srv)
	if !ok {
		return
	}
	ref := fleet.SessionRef{Machine: d.machine, ID: id, Name: known.name}
	rctx, cancel := context.WithTimeout(ctx, parkReadTimeout)
	defer cancel()
	st, err := d.State(rctx, fleet.Request{}, ref)
	if err != nil {
		return // the next read and listing say it
	}
	d.publish(known, ref, fleet.Event{
		Machine: d.machine,
		Kind:    fleet.EventSessionState,
		Payload: fleet.SessionStatePayload{Ref: ref, State: st},
	})
}

// recordMessaging writes what srv now says of the tool into session id's record,
// under the session's lifecycle lock, if srv still serves it.
func (d *Driver) recordMessaging(id string, srv *server) (knownSession, bool) {
	defer d.lockLifecycle(id)()
	known, ok := d.wasSeen(id)
	if !ok || known.srv != srv || srv.stopping.Load() {
		return knownSession{}, false
	}
	if d.store != nil && d.shared == nil {
		if rec := d.store.load(id); rec != nil {
			rec.MessagingTool = d.messagingRecord(srv)
			// muster #992: the question is over, so no end of the service can cut it.
			rec.Asked = nil
			if err := d.store.write(rec); err != nil {
				d.say("opencode: could not record whether session %s has the messaging tool: %v", id, err)
			}
		}
	}
	return known, true
}

// stopMessagingAsks ends the questions still out and waits for them. Called once
// the servers are stopped or let go.
func (d *Driver) stopMessagingAsks() {
	d.mu.RLock()
	stop := d.stopAsking
	d.mu.RUnlock()
	if stop != nil {
		stop()
	}
	d.asks.Wait()
}

func messagingNotConnected(word string) string {
	if !runtimeStatusWord.MatchString(word) {
		word = "something else"
	}
	return "the session's runtime reported the tool " + word + ", not connected, when it started"
}

// setMessaging records what is known of the tool in this server's session.
func (s *server) setMessaging(available bool, reason string) {
	s.messaging.Store(&fleet.MessagingTool{Available: available, Reason: reason})
}

// messagingTool is what a state of this server's session reports, nil when the
// driver does not say.
func (s *server) messagingTool() *fleet.MessagingTool {
	if s == nil {
		return nil
	}
	held := s.messaging.Load()
	if held == nil {
		return nil
	}
	out := *held
	return &out
}

// recordedMessaging is what a session's record keeps of the tool, so that a
// session found parked, or a runtime taken over, after a restart is described
// by what its runtime was started with.
type recordedMessaging struct {
	URL       string `json:"url,omitempty"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// messagingRecord is what the record keeps for srv, nil when the driver does not
// offer the tool.
func (d *Driver) messagingRecord(srv *server) *recordedMessaging {
	held := srv.messagingTool()
	if held == nil {
		return nil
	}
	return &recordedMessaging{URL: d.messaging.url, Available: held.Available, Reason: held.Reason}
}

// restoreMessaging puts on srv, a server rebuilt from rec without a start, what
// can be said of the tool in the runtime that was started for it.
func (d *Driver) restoreMessaging(srv *server, rec *sessionRecord) {
	if !d.messaging.offered || d.shared != nil {
		return
	}
	was := rec.MessagingTool
	switch {
	case d.sessionCreds == nil:
		srv.setMessaging(false, messagingNoCredentialFeature)
	case was == nil:
		srv.setMessaging(false, messagingOldRuntime)
	case was.Available && d.sessionCreds.PathFor(d.runtime, rec.ID) == "":
		// The credential was ended since that runtime read it: the setting was
		// off for a start in between.
		srv.setMessaging(false, messagingNoCredential)
	case was.Available && was.URL != d.messaging.url:
		srv.setMessaging(false, messagingMovedAddress)
	default:
		srv.setMessaging(was.Available, was.Reason)
	}
}
