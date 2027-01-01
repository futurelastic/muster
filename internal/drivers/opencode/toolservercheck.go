package opencode

import (
	"context"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/toolserver"
)

// Tool server check (muster #1040): before a client moves an agent to this
// machine, it asks whether the tool servers the definition names are available
// here and whether they can be reached. Availability, credentials and local
// files are judged on every call; only a remote server's answer is cached, per
// server name, for a short while, and one outbound request per server is shared
// by every caller.
//
// The check starts no process and takes no measurement. It asks the same kept
// questions a read of GET /v1/runtimes asks (Capabilities, the permission-mode
// rules) and never calls sandboxCurrent, which a create uses to take a fresh
// sandbox measurement. No credential, address, command, header or error text is
// returned: one function turns a transport error or status into a fixed reason
// code, and the error goes no further.

const (
	// toolCheckOutboundTimeout bounds one check's outbound request. It runs on
	// the driver's own context, not the caller's, so a late answer is still
	// cached for the next ask.
	toolCheckOutboundTimeout = 10 * time.Second
	// toolCheckWaitMax is the longest a request waits for a remote answer; also
	// bounded to 90% of its own deadline.
	toolCheckWaitMax = 5 * time.Second
	// toolCheckWaitFraction is the share of the request's remaining deadline a
	// wait may take.
	toolCheckWaitFraction = 0.9
	// toolCheckTTL is how long a remote answer is served. An older result is
	// never served.
	toolCheckTTL = 30 * time.Second
	// toolCheckSlots bounds outbound checks running at once on this driver.
	toolCheckSlots = 4
)

// toolCheckProxyEnv are the proxy variables a session's environment may supply,
// spelled the ways a session would read them. A session that gets one of these
// may reach a server only through it, so the check makes no request.
var toolCheckProxyEnv = []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"}

// toolCheckAnswer is a remote server's cached reachability judgement, with the
// time it was produced.
type toolCheckAnswer struct {
	at time.Time
	j  fleet.ToolServerJudgement
}

// toolCheckEntry is one in-flight remote check, shared by every caller asking
// about the same server.
type toolCheckEntry struct {
	done chan struct{}
	j    fleet.ToolServerJudgement
}

// toolServerCheckState is this driver's remote check cache, single flights and
// slots. The zero value is ready; stopped is set by stopToolServerChecks.
type toolServerCheckState struct {
	mu       sync.Mutex
	results  map[string]toolCheckAnswer
	inflight map[string]*toolCheckEntry
	slots    chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	stopped  bool
	wg       sync.WaitGroup
}

var _ driver.ToolServerChecker = (*Driver)(nil)

// checkNow is the clock the check uses: the driver's own seam, or time's own
// for a literal built by a test.
func (d *Driver) checkNow() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

// CheckToolServers judges each session in sessions and answers one result per
// session, in the same order. A session the create would refuse (by the
// permission-mode rule or a sandbox this runtime declares it cannot enforce) is
// answered as refused; every other session gets one row per named server, in
// the definition's name order.
func (d *Driver) CheckToolServers(ctx context.Context, sessions []fleet.SessionSpec) []driver.ToolServerCheckResult {
	now := d.checkNow()
	type pendingRow struct {
		result int
		row    int
		entry  *toolCheckEntry
	}
	var out = make([]driver.ToolServerCheckResult, len(sessions))
	rows := make([][]fleet.ToolServerRow, len(sessions))
	var pending []pendingRow

	sandboxDeclared := d.Capabilities().Sandbox != nil
	entries, _ := d.effectiveSessionEnv()
	entries = foldEntryNames(entries)
	all := make([]string, len(d.toolServers.servers))
	for i, s := range d.toolServers.servers {
		all[i] = s.name
	}

	for si, spec := range sessions {
		if d.checkRefuses(spec, sandboxDeclared) {
			out[si] = driver.ToolServerCheckResult{Refused: true}
			continue
		}
		if spec.AgentSpec == nil {
			rows[si] = []fleet.ToolServerRow{}
			continue
		}
		chosenServers := make(map[string]toolServer, len(d.toolServers.servers))
		chosenNames := make([]string, 0, len(d.toolServers.servers))
		for _, s := range d.toolServers.servers {
			if s.scope.Matches(d.runtime, spec) {
				chosenServers[s.name] = s
				chosenNames = append(chosenNames, s.name)
			}
		}
		sessionRows := make([]fleet.ToolServerRow, 0, len(spec.AgentSpec.McpServers))
		for _, name := range spec.AgentSpec.McpServers {
			row := fleet.ToolServerRow{
				Name:      name,
				Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes},
			}
			switch toolserver.Judge(name, chosenNames, all) {
			case toolserver.JudgedNotConfigured:
				row.Available = fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerNotConfigured}
				row.Reachable = fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable}
				sessionRows = append(sessionRows, row)
				continue
			case toolserver.JudgedOutsideSelector:
				row.Available = fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerOutsideSelector}
				row.Reachable = fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable}
				sessionRows = append(sessionRows, row)
				continue
			}
			srv := chosenServers[name]
			// A closed sandbox network is answered before the rest for every
			// remote server: the create refuses one there, so no request is made.
			if !srv.local && spec.Sandbox != nil && spec.Sandbox.Network == fleet.SandboxNetworkClosed {
				row.Reachable = fleet.ToolServerJudgement{
					State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerNetworkClosed, CheckedAt: timePtr(now),
				}
				sessionRows = append(sessionRows, row)
				continue
			}
			// Credentials: only whether this machine's sessionEnv would supply
			// each referenced name.
			if j, blocked := judgeCredentials(entries, srv, spec, d.runtime, now); blocked {
				row.Reachable = j
				sessionRows = append(sessionRows, row)
				continue
			}
			if srv.local {
				reason, _ := toolserver.ProgramProblem(srv.command[0])
				if reason == "" {
					row.Reachable = fleet.ToolServerJudgement{
						State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceProgramFound, CheckedAt: timePtr(now),
					}
				} else {
					row.Reachable = fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: reason, CheckedAt: timePtr(now)}
				}
				sessionRows = append(sessionRows, row)
				continue
			}
			if suppliesProxy(entries, spec, d.runtime) {
				row.Reachable = fleet.ToolServerJudgement{
					State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerCheckNotMade, CheckedAt: timePtr(now),
				}
				sessionRows = append(sessionRows, row)
				continue
			}
			j, entry, ok := d.remoteCheck(srv, now)
			if !ok {
				row.Reachable = fleet.ToolServerJudgement{
					State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerCheckNotMade, CheckedAt: timePtr(now),
				}
				sessionRows = append(sessionRows, row)
				continue
			}
			if entry == nil {
				row.Reachable = j
				sessionRows = append(sessionRows, row)
				continue
			}
			// Record the row; its reachability is filled after the one wait.
			sessionRows = append(sessionRows, row)
			pending = append(pending, pendingRow{result: si, row: len(sessionRows) - 1, entry: entry})
		}
		rows[si] = sessionRows
	}

	// Wait once for every started remote check, for the shorter of 5 s and 90%
	// of this request's remaining deadline.
	if len(pending) > 0 {
		budget := toolCheckWaitMax
		if dl, ok := ctx.Deadline(); ok {
			if rem := time.Until(dl); rem > 0 {
				if share := time.Duration(float64(rem) * toolCheckWaitFraction); share < budget {
					budget = share
				}
			} else {
				budget = 0
			}
		}
		var deadline <-chan time.Time
		if budget > 0 {
			t := time.NewTimer(budget)
			defer t.Stop()
			deadline = t.C
		} else {
			closed := make(chan time.Time)
			close(closed)
			deadline = closed
		}
		timedOut := fleet.ToolServerJudgement{
			State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerTimedOut, CheckedAt: timePtr(now),
		}
		resolved := map[*toolCheckEntry]fleet.ToolServerJudgement{}
		expired := false
		for _, p := range pending {
			if j, ok := resolved[p.entry]; ok {
				rows[p.result][p.row].Reachable = j
				continue
			}
			j := timedOut
			if !expired {
				select {
				case <-p.entry.done:
					j = p.entry.j
				case <-ctx.Done():
					expired = true
				case <-deadline:
					expired = true
				}
			} else {
				select {
				case <-p.entry.done:
					j = p.entry.j
				default:
				}
			}
			resolved[p.entry] = j
			rows[p.result][p.row].Reachable = j
		}
	}

	for si := range sessions {
		if out[si].Refused {
			continue
		}
		out[si] = driver.ToolServerCheckResult{Rows: rows[si]}
	}
	return out
}

// checkRefuses reports whether a create of this session would be refused by the
// driver before any process exists, by the rules the check mirrors: a sandbox
// where this runtime declares none (the kept capability answer), and the
// permission-mode rule.
func (d *Driver) checkRefuses(spec fleet.SessionSpec, sandboxDeclared bool) bool {
	if spec.Sandbox != nil && !sandboxDeclared {
		return true
	}
	return d.checkPermissionMode(spec) != nil
}

// judgeCredentials answers whether a selected server's credential variables are
// supplied to this session. blocked is true when the answer is not "supplied to
// every one": a missing credential is `credential-missing` and a folder-scoped
// one is `credential-depends-on-folder`.
func judgeCredentials(entries []sessionenv.Entry, srv toolServer, spec fleet.SessionSpec, runtime fleet.RuntimeId, now time.Time) (fleet.ToolServerJudgement, bool) {
	depends := false
	for _, name := range srv.creds {
		switch sessionenv.Supplies(entries, envKey(name), spec, runtime) {
		case sessionenv.SupplySupplied:
		case sessionenv.SupplyDependsOnFolder:
			depends = true
		default:
			return fleet.ToolServerJudgement{
				State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerCredentialMissing, CheckedAt: timePtr(now),
			}, true
		}
	}
	if depends {
		return fleet.ToolServerJudgement{
			State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerCredentialDependsOnFolder, CheckedAt: timePtr(now),
		}, true
	}
	return fleet.ToolServerJudgement{}, false
}

// suppliesProxy reports whether this machine's sessionEnv would give the
// session a proxy variable. The check never takes the service's own proxy, so a
// session that would get one has its reachability left unchecked.
func suppliesProxy(entries []sessionenv.Entry, spec fleet.SessionSpec, runtime fleet.RuntimeId) bool {
	seen := map[string]bool{}
	for _, name := range toolCheckProxyEnv {
		folded := envKey(name)
		if seen[folded] {
			continue
		}
		seen[folded] = true
		if sessionenv.Supplies(entries, folded, spec, runtime) != sessionenv.SupplyMissing {
			return true
		}
	}
	return false
}

func timePtr(t time.Time) *fleet.Timestamp {
	return &t
}

// remoteCheck returns a fresh cached answer (entry nil), an in-flight check to
// wait for, or ok=false when no slot was free and the answer is
// `check-not-made`. A fresh cache hit is returned without starting anything; an
// expired result is never served.
func (d *Driver) remoteCheck(srv toolServer, now time.Time) (fleet.ToolServerJudgement, *toolCheckEntry, bool) {
	st := &d.toolChecks
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.stopped {
		return fleet.ToolServerJudgement{}, nil, false
	}
	if st.results == nil {
		st.results = map[string]toolCheckAnswer{}
	}
	if st.inflight == nil {
		st.inflight = map[string]*toolCheckEntry{}
	}
	if st.slots == nil {
		st.slots = make(chan struct{}, toolCheckSlots)
	}
	if c, ok := st.results[srv.name]; ok {
		if age := now.Sub(c.at); age >= 0 && age < toolCheckTTL {
			return c.j, nil, true
		}
	}
	if e, ok := st.inflight[srv.name]; ok {
		return fleet.ToolServerJudgement{}, e, true
	}
	select {
	case st.slots <- struct{}{}:
	default:
		return fleet.ToolServerJudgement{}, nil, false
	}
	if st.ctx == nil {
		st.ctx, st.cancel = context.WithCancel(context.Background())
	}
	base := st.ctx
	e := &toolCheckEntry{done: make(chan struct{})}
	st.inflight[srv.name] = e
	st.wg.Add(1)
	go func() {
		defer st.wg.Done()
		j, cacheable := d.probeRemoteServerContained(base, srv)
		st.mu.Lock()
		e.j = j
		if cacheable && !st.stopped && j.CheckedAt != nil {
			st.results[srv.name] = toolCheckAnswer{at: *j.CheckedAt, j: j}
		}
		delete(st.inflight, srv.name)
		close(e.done)
		<-st.slots
		st.mu.Unlock()
	}()
	return fleet.ToolServerJudgement{}, e, true
}

// probeRemoteServerContained runs probeRemoteServer with the recovery every
// goroutine this driver starts needs (muster #816): a panic answers its waiters
// not-known instead of ending the service, and the goroutine's own cleanup still
// removes the in-flight entry, closes done and frees the slot. The panic value
// is not logged because it can quote the address; the stack is.
func (d *Driver) probeRemoteServerContained(base context.Context, srv toolServer) (j fleet.ToolServerJudgement, cacheable bool) {
	defer func() {
		if p := recover(); p != nil {
			d.say("opencode: %s panicked and was recovered\n%s", reachedToolCheckProbe, debug.Stack())
			j = fleet.ToolServerJudgement{
				State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer,
				CheckedAt: timePtr(d.checkNow()),
			}
			cacheable = false
		}
	}()
	d.reached(reachedToolCheckProbe)
	return d.probeRemoteServer(base, srv), true
}

// stopToolServerChecks cancels every check in flight and waits for them.
func (d *Driver) stopToolServerChecks() {
	st := &d.toolChecks
	st.mu.Lock()
	st.stopped = true
	cancel := st.cancel
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	st.wg.Wait()
}

// probeRemoteServer makes one credential-less GET to the server's configured
// URL, on a context of its own (bounded to toolCheckOutboundTimeout), and turns
// the outcome into a fixed answer. It never follows a redirect, never uses the
// service's proxy, keeps TLS verification on, and never returns or logs the
// error or the address.
func (d *Driver) probeRemoteServer(base context.Context, srv toolServer) fleet.ToolServerJudgement {
	ctx, cancel := context.WithTimeout(base, toolCheckOutboundTimeout)
	defer cancel()
	checkedAt := timePtr(d.checkNow())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.url, nil)
	if err != nil {
		return fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer, CheckedAt: checkedAt}
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return classifyTransportError(err, checkedAt)
	}
	// The status line and headers are all the check needs; close the body unread.
	_ = resp.Body.Close()
	return classifyStatus(resp.StatusCode, checkedAt)
}

// classifyStatus turns an HTTP status into the fixed answer table.
func classifyStatus(code int, at *fleet.Timestamp) fleet.ToolServerJudgement {
	switch {
	case code >= 200 && code < 300:
		return fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered, CheckedAt: at}
	case code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout:
		return fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerServerUnavailable, CheckedAt: at}
	case code >= 400 && code < 500 && code != http.StatusNotFound &&
		code != http.StatusProxyAuthRequired && code != http.StatusRequestTimeout && code != http.StatusGone:
		return fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered, CheckedAt: at}
	default:
		return fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer, CheckedAt: at}
	}
}

// classifyTransportError turns a failed request into the fixed answer table and
// drops the error, which embeds the address.
func classifyTransportError(err error, at *fleet.Timestamp) fleet.ToolServerJudgement {
	if isTimeout(err) || isConnectTimeout(err) {
		return fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerTimedOut, CheckedAt: at}
	}
	if isDNSNotFound(err) || isCannotConnect(err) {
		return fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerCannotConnect, CheckedAt: at}
	}
	return fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer, CheckedAt: at}
}
