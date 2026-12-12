package opencode

import (
	"context"
	"errors"
	"fmt"
	"github.com/futurelastic/muster/internal/telemetry"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
)

// Create starts a session (§3), honouring the caller's idempotency key
// (§10) with an in-memory table — see the package doc's SupportsResume
// note for why this driver does not attempt to survive a restart.
//
// In the production (isolated) mode a create STARTS A SERVER: it builds the
// session's environment (env.go), makes its scoped directory, execs a fresh
// `opencode serve` in a process group of its own, waits for it to answer, and
// only then creates the session on it — opencode assigns the session id, so
// the id cannot be known before the process exists. A failure at any of those
// steps tears the server and its directory down again and stores no idempotency
// entry, so a retry starts clean. Because that takes seconds rather than
// milliseconds, two concurrent creates with the SAME key must not each start a
// server: the second waits for the first and then replays its result (§10).
//
// Agent, Model and Effort are §2.1's "hints, not guarantees": this driver
// passes Agent on every message it sends (the runtime chooses the agent per
// message, so the create body alone pins nothing — muster #362) and refuses one
// the runtime does not list; it carries Model in the create body and reports it
// unresolved until a turn's own record names the model it ran on (muster #373);
// and it REFUSES rather than silently drops Effort, McpConfig,
// Settings (muster #247), Resume and ConversationId (muster #224) — none of which
// this substrate has an honest mechanism for. ContextRef is honoured (muster
// #371): the file is read here, before anything starts, and its text rides on
// every prompt as the runtime's system field (context.go). PermissionMode
// "bypass" (muster #283) is honoured only together with a sandbox this driver
// enforces, and refused `unsupported` otherwise (permission.go). Env is honoured
// (muster #280) by building the session's environment; it is refused only in
// shared mode, where one server serves every session and has no way to give
// one a variable another does not see — and there IsolateEnvironment is
// refused too. TrustCwd and
// Consents are left as no-ops: a substrate with no such boot-time question
// honours them by having nothing to do (session.go's own rule for a HINT),
// and opencode's session.create is a plain REST call with no interactive
// dialog to pre-answer. RemoteControl is likewise a no-op — every opencode session
// is reachable over this driver's HTTP API, so there is no "local-only"
// mode either to grant or to refuse.
func (d *Driver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	if key == "" {
		return fleet.Session{}, &fleet.Error{
			Kind: fleet.ErrorInvalid, Message: "create: idempotency key is required (§10)", Machine: d.machine,
		}
	}
	// One create per key at a time: a repeat of a completed key replays it, a
	// repeat of an IN-FLIGHT key waits for it and then replays or, if it
	// failed, takes over.
	for {
		if ref, ok := d.idemLookup(key); ok {
			// A repeat of an already-completed create: report the same applied
			// facts the original create observed and cached (markSeen), not a
			// fresh echo of this call's own spec — muster #84 is exactly
			// the failure of reporting a request as if it were a fact.
			info, _ := d.wasSeen(ref.ID)
			return fleet.Session{
				SessionRef: ref, Cwd: spec.Cwd, Agent: fleet.AgentId(info.agent),
				// By now a turn may have run; its record is the one thing that can
				// resolve the agent pin (muster #362).
				Pins:         pinOutcomeForAgent(spec, d.turnEvidenceFor(ctx, info, ref.ID, spec)),
				Conversation: info.conversationRef(),
			}, nil
		}
		wait, leader := d.idemBegin(key)
		if leader {
			defer d.idemEnd(key)
			break
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return fleet.Session{}, ctx.Err()
		}
	}
	if spec.Cwd == "" {
		return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: cwd is required", Machine: d.machine}
	}
	// muster #509: a portable agent definition is checked before any side effect, and
	// its name is then the agent this session is pinned to — every message names it,
	// the runtime lists it from the session's own configuration (checkAgent below),
	// and the record keeps it, exactly as for a named agent.
	if err := d.checkAgentSpec(spec); err != nil {
		return fleet.Session{}, err
	}
	if spec.AgentSpec != nil {
		spec.Agent = fleet.AgentId(spec.AgentSpec.Name)
	}
	refused := map[string]bool{
		"effort":    spec.Effort != "",
		"mcpConfig": len(spec.McpConfig) > 0,
		// muster #247: launch-time CLI settings have no meaning for a runtime
		// with no CLI to hand them to.
		"settings": len(spec.Settings) > 0,
		"resume":   spec.Resume != "",
		// muster #224: opencode's session.create has no equivalent of
		// Claude Code's --session-id — this substrate assigns its own id and
		// this driver has no honest way to make it start under a caller's
		// instead. Refused for the same reason as resume, three lines above.
		"conversationId": spec.ConversationId != "",
		// muster #392: the server loads the account's own configuration (its
		// user-level config and tool servers) before any session exists, and has
		// no per-session switch that narrows what it loaded. Never offered, so
		// Capabilities.IsolatesConfiguration is false and the service refuses a
		// posture asking for it first (posture-unenforceable); this is the
		// driver's own refusal for a caller that sets the field directly.
		"isolateConfiguration": spec.IsolateConfiguration,
	}
	if d.shared != nil {
		// muster #280: one server for every session has no way to give one
		// session a variable another does not see, nor to isolate anything.
		refused["env"] = len(spec.Env) > 0
		refused["isolateEnvironment"] = spec.IsolateEnvironment
		// muster #466: nor a tool server only some sessions get.
		if err := d.checkToolServersShared(spec); err != nil {
			return fleet.Session{}, err
		}
	}
	if spec.Sandbox != nil {
		// muster #281: refuse, never degrade. The reason is the capability's own,
		// so a caller reading it learns what is missing rather than that "it failed".
		// muster #456: the answer is the measured one, taken now if it is stale, so a
		// runtime that cannot start under the policy is refused here, with the reason,
		// and not by a start that fails.
		measuring := time.Now()
		sup, why := d.sandboxCurrent(ctx, true)
		driver.NotePhase(ctx, phaseMeasure, measuring)
		if sup == nil {
			if ctx.Err() != nil {
				// muster #476: the measurement was cut short by the request's own
				// deadline (or the caller leaving). That is not the runtime being
				// unable to start under the policy, so it is not a refusal, and a
				// retry is the right answer.
				return fleet.Session{}, &driver.StepTimeout{Step: stepMeasure, Err: ctx.Err()}
			}
			return fleet.Session{}, &fleet.Error{
				Kind:    fleet.ErrorUnsupported,
				Message: "create: this driver cannot enforce a sandbox: " + why + " (refusing rather than start the session unconfined)",
				Machine: d.machine,
			}
		}
	}
	// muster #283: bypass is honoured inside an enforced sandbox only. Checked
	// after the sandbox refusal above so a host that cannot confine says so in
	// the capability's own words.
	if err := d.checkPermissionMode(spec); err != nil {
		return fleet.Session{}, err
	}
	for name, set := range refused {
		if set {
			return fleet.Session{}, &fleet.Error{
				Kind:    fleet.ErrorUnsupported,
				Message: fmt.Sprintf("create: this driver has no honest way to honour %q (§2.1: refuse rather than drop a hint silently)", name),
				Machine: d.machine,
			}
		}
	}

	// muster #371: the brief is read and validated before a process exists, so an
	// unreadable one costs nothing.
	contextText, err := d.readContext(spec.ContextRef)
	if err != nil {
		return fleet.Session{}, err
	}

	body := map[string]any{}
	if spec.Name != "" {
		body["title"] = spec.Name
	}
	if spec.Agent != "" {
		body["agent"] = string(spec.Agent)
	}
	if spec.Model != "" {
		providerID, modelID, ok := strings.Cut(spec.Model, "/")
		if !ok || providerID == "" || modelID == "" {
			return fleet.Session{}, &fleet.Error{
				Kind:    fleet.ErrorInvalid,
				Message: `create: model must be "provider/model" (opencode's own -m flag convention)`,
				Machine: d.machine,
			}
		}
		body["model"] = map[string]string{"providerID": providerID, "id": modelID}
		// muster #293: before a process exists, so a refusal costs nothing.
		if err := d.checkModelProvider(spec.Model); err != nil {
			return fleet.Session{}, err
		}
	}

	ctx, cancel := d.bounded(ctx)
	defer cancel()

	// Names only, taken before anything can touch the map (muster #282).
	callerEnvNames := envNames(spec.Env)

	srv := d.shared
	if srv == nil {
		started, err := d.startSessionServer(ctx, spec)
		if err != nil {
			return fleet.Session{}, err
		}
		srv = started
	}
	// muster #287: a wrong id would otherwise be accepted here and fail at the
	// first turn, opaquely. muster #293: a runtime with nothing the operator
	// allows would otherwise answer on whatever it has, so that is a refusal too —
	// read for every create, with or without a model. Refused before any session
	// exists, and the process started for it is torn down again.
	cataloging := time.Now()
	err = d.checkProviders(ctx, srv, spec.Model, spec.Cwd)
	driver.NotePhase(ctx, phaseCatalog, cataloging)
	if err != nil {
		d.discardServer(srv)
		return fleet.Session{}, err
	}
	// muster #362: an agent the runtime does not list would be echoed back by the
	// create and replaced by a default at the first turn. Refused here, on the same
	// terms and at the same point as a model outside the catalog.
	if err := d.checkAgent(ctx, srv, spec.Cwd, string(spec.Agent)); err != nil {
		d.discardServer(srv)
		return fleet.Session{}, err
	}
	// muster #466: the operator's tool servers this session was configured with must be
	// connected in its own runtime. Refused here on the same terms: before a session
	// exists, with the process started for it torn down again.
	if err := d.checkToolServers(ctx, srv, spec.Cwd); err != nil {
		d.discardServer(srv)
		return fleet.Session{}, err
	}

	// muster #419: a session is about to appear on this server, and a prompt may
	// start it; whatever was read of the server before is no longer the truth.
	defer d.invalidateStatus(srv)

	var sess wireSession
	path := "/session?directory=" + url.QueryEscape(string(spec.Cwd))
	if err := d.do(ctx, srv, "POST", path, body, &sess); err != nil {
		d.discardServer(srv)
		return fleet.Session{}, err
	}
	if _, dup := d.wasSeen(sess.ID); dup && d.shared == nil {
		// A fresh process was handed an id this driver already routes to
		// another one. Cannot happen with opencode's ids; refusing is safer
		// than letting two sessions share a key in the routing table.
		d.discardServer(srv)
		return fleet.Session{}, fmt.Errorf("create: the runtime returned session id %q, which another session already holds", sess.ID)
	}
	startedAt := time.UnixMilli(sess.Time.Created)
	ref := fleet.SessionRef{Machine: d.machine, ID: sess.ID, Name: sess.Title}
	cwd := fleet.AbsolutePath(sess.Directory)
	if cwd == "" {
		cwd = spec.Cwd
	}
	created := knownSession{
		srv: srv, cwd: cwd, name: sess.Title, agent: sess.Agent, specAgent: string(spec.Agent), specModel: spec.Model, startedAt: startedAt,
		contextRef: spec.ContextRef, context: contextText,
		// muster #378: the runtime named this session's id in its create response.
		conversation: capturedAtCreate(sess.ID),
	}
	if d.store != nil && d.shared == nil {
		// Before the session is announced or handed an id: a session the caller
		// can see but a restart cannot find would make SupportsResume a lie.
		rec := &sessionRecord{
			ID: sess.ID, Cwd: string(cwd), Name: sess.Title, Agent: sess.Agent,
			SpecAgent: string(spec.Agent), SpecMarker: spec.Marker, SpecModel: spec.Model,
			StartedAtMs: sess.Time.Created, Dir: srv.dir, EnvNames: callerEnvNames,
			Sandbox: spec.Sandbox, PermissionMode: recordedPermissionMode(spec.PermissionMode),
			// The path, never the text: a restart reads the file again (muster #371).
			ContextRef: string(spec.ContextRef),
			// The name and the access of a portable definition, never its text, which is in
			// the session's own directory (muster #509).
			AgentSpec: recordAgentSpec(spec),
		}
		if srv.sandbox != nil && srv.sandbox.PackageCache != nil {
			rec.CacheCopy = srv.sandbox.PackageCache.Copy
		}
		d.stampProcess(rec, srv)
		if err := d.store.write(rec); err != nil {
			d.discardServer(srv)
			return fleet.Session{}, err
		}
		srv.persisted.Store(true)
		created.dir = srv.dir
	}
	d.markSeen(sess.ID, created)
	// Before the opening prompt: a subscription connects to this session's bus
	// now, so the prompt's first change is on the stream (muster #284).
	d.announceCreated(srv, created, ref)

	if spec.Prompt != "" {
		if err := d.sendPrompt(ctx, srv, sess.ID, spec.Prompt, string(spec.Agent), contextText); err != nil {
			// The session exists but could not be started. Reported as a
			// failure of THIS create — a caller retrying with the same
			// idempotency key gets the session back (see below) and may
			// resend the prompt via Send.
			d.idemStore(key, ref)
			return fleet.Session{}, fmt.Errorf("create: session %s was started but its opening prompt failed: %w", sess.ID, err)
		}
		d.turnStarted(sess.ID) // muster #426
	}
	d.idemStore(key, ref)
	// No turn has run yet, so there is nothing to resolve the agent pin from.
	return fleet.Session{
		SessionRef: ref, Cwd: spec.Cwd, Agent: fleet.AgentId(sess.Agent),
		Pins:         pinOutcomeForAgent(spec, turnEvidence{}),
		Conversation: created.conversationRef(),
	}, nil
}

// startSessionServer starts the one server a session will live on: resolves
// the session's environment (refusing before any side effect), makes its
// scoped directory, and execs the server. The directory is removed again if
// the server does not come up.
func (d *Driver) startSessionServer(ctx context.Context, spec fleet.SessionSpec) (*server, error) {
	return d.startServerIn(ctx, spec, "", "")
}

// isCtxErr reports whether err is the request's context ending, by deadline or
// by cancellation.
func isCtxErr(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// invalidStart is the refusal a failed step of a start becomes: invalid, with
// the step's own words. A step that failed because the request's context ended
// is not a refusal of anything the caller asked for (muster #476), so that error
// is returned as it is, chain intact, and the service answers it as running out
// of time, retryable, instead of as a 400 a client reads as final. None of the
// steps it is used for takes a context today; this keeps it true if one does.
func (d *Driver) invalidStart(err error) error {
	if isCtxErr(err) {
		return err
	}
	return &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + err.Error(), Machine: d.machine}
}

// startFailure is what a failed startServer becomes on the wire. A runtime that
// exited before it answered on every attempt is the machine failing to start it
// now, not a request the caller got wrong, so it is unreachable and retryable
// (muster #477); a client that reads a 400 as final would stop asking. The
// message is startServer's own, which names the attempts and at most the error
// name the runtime logged, never its text.
//
// A start that failed before the runtime ran (a port, a credential, the sandbox
// prefix, the exec, the attach: a spawnError) is answered the same way, and for
// the same reason, by its cause (muster #479). Unreachable and retryable is the
// default, since the usual causes (no process, memory, descriptor or port to spare)
// pass; a cause that lasts until somebody acts on the machine (the executable is
// missing, or may not be run) is unsupported and not retryable, the shape a
// runtime with no working driver has, and not invalid either: nothing in the
// request was wrong. The message is a fixed sentence for the step and the cause,
// never the cause's own text, which names the runtime's path.
//
// Every other failure of the start (the launcher's refusal, a readiness budget) is
// returned as it was.
func (d *Driver) startFailure(err error) error {
	var se *spawnError
	if errors.As(err, &se) {
		msg := "create: the runtime could not be started: " + se.step + " failed: " + se.cause()
		if se.lasting() {
			return &fleet.Error{Kind: fleet.ErrorUnsupported, Message: msg + "; asking again will not help until the machine is put right", Machine: d.machine}
		}
		return &fleet.Error{Kind: fleet.ErrorUnreachable, Message: msg + "; ask again", Machine: d.machine, Retryable: true}
	}
	if !errors.Is(err, errExitedBeforeReady) {
		return err
	}
	return &fleet.Error{Kind: fleet.ErrorUnreachable, Message: err.Error(), Machine: d.machine, Retryable: true}
}

// startServerIn is startSessionServer for a session that may already have its
// directory (muster #282): a relaunch passes the directory the previous process
// used, so the runtime finds its database there, and never removes it on failure
// — a session that could not be relaunched keeps what it had for the next try.
func (d *Driver) startServerIn(ctx context.Context, spec fleet.SessionSpec, existingDir, priorCopy string) (*server, error) {
	extra, err := d.sessionEnvFor(spec)
	if err != nil {
		return nil, err
	}
	if extra == nil {
		extra = map[string]string{}
	}
	// muster #458: which of the provider's two credentials this session runs on, and
	// the other one taken out of its environment, decided before any directory or
	// process exists so a refusal costs nothing.
	crediting := time.Now()
	cred, err := d.planCredential(ctx, spec, extra)
	driver.NotePhase(ctx, phaseCredential, crediting)
	if err != nil {
		return nil, err
	}
	// muster #432: a variable this session's package cache sets for a manager is
	// this driver's for the session, so one the caller (or this machine's
	// sessionEnv) already names is refused here, before a directory or a copy
	// exists. Unlike HOME it is owned only while a cache serves that manager: a
	// create with no cache may set CARGO_HOME as it always could.
	if spec.Sandbox != nil && spec.Sandbox.PackageCache != nil {
		for _, m := range spec.Sandbox.PackageCache.Managers {
			if _, set := extra[envKey(m.EnvVar())]; set {
				return nil, &fleet.Error{
					Kind: fleet.ErrorInvalid, Machine: d.machine,
					Message: fmt.Sprintf("create: env: %s is set by this driver for this session because its package cache serves %s, so it may not be supplied",
						m.EnvVar(), string(m)),
				}
			}
		}
	}
	// muster #396: the operator's agents are read here, before a directory or a
	// process exists, on every create and every relaunch — an unusable file
	// refuses the start, it is never skipped.
	agents, err := d.operatorAgentsFor()
	if err != nil {
		return nil, err
	}
	// muster #504: the same for the operator's instruction files — read here, before
	// any side effect, and an unusable one refuses the start.
	instructions, err := d.operatorInstructionsFor()
	if err != nil {
		return nil, err
	}
	// muster #466: the operator's tool servers that apply to this session, judged here
	// too, before any side effect: one that cannot be given to it refuses the start.
	toolServers, err := d.operatorToolServersFor(spec, extra)
	if err != nil {
		return nil, err
	}
	// muster #509: a portable agent definition is read here too, the knowledge index
	// with it, before any side effect — an unusable one refuses the start.
	agentDef, err := d.agentSpecFor(spec, existingDir, agents)
	if err != nil {
		return nil, err
	}
	// A bypass session with no sandbox is started only where the operator's policy
	// grants it, at a create and again at every relaunch (muster #509).
	unconfined := spec.PermissionMode == fleet.PermissionModeBypass && spec.Sandbox == nil
	if unconfined && !d.policyGrantsAllow(spec) {
		return nil, &fleet.Error{
			Kind: fleet.ErrorUnsupported, Machine: d.machine,
			Message: "create: this driver starts a pre-approved session with no sandbox only where this machine's createPolicy " +
				"grants that access to the agent, and it does not (now)",
		}
	}
	d.mu.RLock()
	closed := d.closed
	d.mu.RUnlock()
	if closed {
		return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Message: "create: this driver has been shut down", Machine: d.machine}
	}
	dir := existingDir
	fresh := existingDir == ""
	if fresh {
		making := time.Now()
		dir, err = sessionDirs(d.sessionRoot)
		driver.NotePhase(ctx, phaseDirs, making)
		if err != nil {
			return nil, err
		}
	}
	cleanup := func() {
		if fresh {
			_ = privfs.RemoveAll(dir)
		}
	}
	// muster #281: the sandbox request is resolved and validated here, before a
	// process exists, so a refusal costs nothing but the directory removed below.
	var plan *sandboxPlan
	var launch launchFunc
	if spec.Sandbox != nil {
		planning := time.Now()
		plan, err = d.planSandboxFor(ctx, spec, dir, priorCopy)
		if err == nil {
			launch, err = plan.launcher()
			if err != nil {
				err = d.invalidStart(err)
			}
		}
		driver.NotePhase(ctx, phaseSandbox, planning)
		if err != nil {
			cleanup()
			return nil, err
		}
		// muster #466: a remote tool server is not reachable from a loopback-only sandbox.
		if err := d.checkToolServersNetwork(toolServers, plan); err != nil {
			cleanup()
			return nil, err
		}
		// muster #484: where the toolchain behind `git` is, when the one the host
		// selected is not readable. Set here, with the other variables the plan
		// decides, and owned so a create cannot name it.
		if plan.developerDir != "" {
			extra[envKey(developerDirEnv)] = plan.developerDir
		}
		// muster #505: and where the shim keeps its lookup cache. Its default is the
		// per-user temporary directory the profile (rightly) refuses to write, so
		// the cache goes inside the session's own directory instead.
		for k, v := range xcrunCacheEnv(runtime.GOOS, dir) {
			extra[envKey(k)] = v
		}
		if plan.cache != nil {
			extra[packageCacheEnv] = string(plan.cache.Path)
			// muster #432: each manager reads its own directory of the copy.
			for k, v := range managerEnv(string(plan.cache.Path), plan.cache.Managers) {
				extra[envKey(k)] = v
			}
		}
	}
	var args []string
	bypass := spec.PermissionMode == fleet.PermissionModeBypass
	// muster #283, #293, #298: the tool posture, the outside-directory rules
	// (derived from the sandbox plan above) and the provider policy live in this
	// session's own directory, never in a file another session would read. The
	// provider policy goes to EVERY session — a session with no credential must
	// not fall back to the runtime's hosted provider — and is written again on a
	// relaunch, so a changed operator setting applies from the next start. The
	// operator's agents (muster #396) ride in the same file for the same reason.
	configuring := time.Now()
	// The operator's instruction files (muster #504) are copied into the session's own
	// directory first, so the configuration names the copies this start took.
	instructionPaths, err := writeOperatorInstructions(dir, instructions)
	if err != nil {
		driver.NotePhase(ctx, phaseConfig, configuring)
		cleanup()
		return nil, d.invalidStart(err)
	}
	var configOpts []configOption
	if unconfined {
		configOpts = append(configOpts, withUnconfinedBypass())
	}
	if len(toolServers.rendered) > 0 {
		configOpts = append(configOpts, withToolServers(toolServers.rendered))
	}
	if agentDef != nil {
		entry, defPaths, err := writeAgentSpecFiles(dir, agentDef)
		if err != nil {
			driver.NotePhase(ctx, phaseConfig, configuring)
			cleanup()
			return nil, d.invalidStart(err)
		}
		withDef := make(operatorAgents, len(agents)+1)
		for k, v := range agents {
			withDef[k] = v
		}
		withDef[agentDef.def.Name] = entry
		agents = withDef
		instructionPaths = append(instructionPaths, defPaths...)
		if k := agentDef.def.Knowledge; k != nil {
			configOpts = append(configOpts, withReadRoots(string(k.Home)))
		}
	}
	if err := writeSessionConfig(dir, bypass, plan, d.providers, agents, instructionPaths, configOpts...); err != nil {
		driver.NotePhase(ctx, phaseConfig, configuring)
		cleanup()
		return nil, d.invalidStart(err)
	}
	// muster #451: the machine's provider sign-in, as an access token only, before
	// the server starts — the runtime decides at its start whether the provider is
	// usable. Written on a relaunch too, so a parked session wakes with a token that
	// is current rather than the one it was parked with. Since #458 only a session the
	// rule (or the default) put on the subscription gets it; any other loses an entry
	// an earlier launch left.
	if err := d.applyCredential(dir, cred); err != nil {
		driver.NotePhase(ctx, phaseConfig, configuring)
		cleanup()
		return nil, d.invalidStart(err)
	}
	// muster #420: the runtime's own log is owner-only before the runtime can write
	// to it, on a relaunch as on a first start.
	err = privateRuntimeLog(dir)
	driver.NotePhase(ctx, phaseConfig, configuring)
	if err != nil {
		cleanup()
		return nil, d.invalidStart(err)
	}
	if bypass {
		args = bypassArgs()
	}
	srv, err := startServer(ctx, d.bin, string(spec.Cwd), d.username, d.buildEnv(dir, extra), launch, args...)
	if err != nil {
		cleanup()
		return nil, d.startFailure(err)
	}
	if spec.PermissionMode == fleet.PermissionModeBypass {
		srv.permission = fleet.PermissionModeBypass
	}
	if plan != nil {
		srv.sandbox = plan.state()
		noteWorkdir(srv, plan, string(spec.Cwd))
	}
	srv.credential = cred.kind
	srv.toolServers = toolServers.names()
	srv.dir = dir
	if !fresh {
		// A directory that already held a session is not this call's to remove,
		// whatever happens to the process now.
		srv.persisted.Store(true)
	}
	if !d.trackServer(srv) {
		srv.pauseForShutdown()
		if fresh {
			_ = privfs.RemoveAll(dir)
		}
		return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Message: "create: this driver has been shut down", Machine: d.machine}
	}
	// muster #451: a renewal between the write above and the tracking just done
	// reached nobody; read the token again and write it if it moved.
	if cred.kind == fleet.CredentialSubscription {
		d.catchUpGrant(ctx, dir)
	}
	srv.touch(d.now()) // muster #421: a server that has just started is not idle
	d.watchOOM(srv)    // muster #534: a death by the kernel's OOM kill is told from any other
	return srv, nil
}

// discardServer tears down a server whose session never came to exist. A
// no-op in shared mode, where the server is not this driver's to stop.
func (d *Driver) discardServer(srv *server) {
	if d.shared == nil {
		srv.teardown()
	}
}

// idemBegin claims key for one create. leader is true when the caller now owns
// it; otherwise wait is closed when the create that does own it finishes.
func (d *Driver) idemBegin(key string) (wait <-chan struct{}, leader bool) {
	d.idemMu.Lock()
	defer d.idemMu.Unlock()
	if ch, ok := d.inflight[key]; ok {
		return ch, false
	}
	d.inflight[key] = make(chan struct{})
	return nil, true
}

// idemEnd releases key and wakes anyone waiting on it.
func (d *Driver) idemEnd(key string) {
	d.idemMu.Lock()
	defer d.idemMu.Unlock()
	if ch, ok := d.inflight[key]; ok {
		delete(d.inflight, key)
		close(ch)
	}
}

// pinOutcomeForAgent reports what this driver actually knows about the two
// pins it accepts (muster #84).
//
// Both are resolved only from the runtime's own record of a turn that ran
// (muster #362 for the agent, #373 for the model; agents.go). The create response
// is NOT that record: the runtime echoes back whatever agent name it was given,
// listed or not, and a message sent without an agent runs as the default one — so
// an echo that matched the request proved nothing, and reading it as "honoured"
// was the defect this replaced. The same response names no model at all. Until a
// turn's record names the agent (or the model) the pin is unresolved, with the
// reason; once it does, honoured says whether the turn ran as the agent that was
// asked for (or on the model that was), and applied names the one it did run as —
// the model as "provider/model", the spelling a create asks for.
//
// The two resolve apart: an assistant message that names the model and not the
// agent resolves the model pin and leaves the agent pin unresolved, and the other
// way round. Effort refuses at Create rather than reaching here at all (§2.1), so
// it never appears.
func pinOutcomeForAgent(spec fleet.SessionSpec, ev turnEvidence) *fleet.PinOutcome {
	return pinOutcomeFrom(string(spec.Agent), spec.Model, ev, "")
}

// pinOutcomeFrom is pinOutcomeForAgent for the requested agent and model as plain
// strings, which is all a session read has (muster #437: the spec itself is not
// kept). unread, when set, is why no turn record was consulted by this report: it
// replaces the standing "no turn has run yet" reason of an unresolved pin, which
// would be false for a read that simply did not look.
func pinOutcomeFrom(agent, model string, ev turnEvidence, unread string) *fleet.PinOutcome {
	out := &fleet.PinOutcome{}
	why := func(standing string) string {
		if unread != "" {
			return unread
		}
		return standing
	}
	if agent != "" {
		if ev.ran {
			out.Agent = fleet.PinResolved(agent, ev.agent, agent == ev.agent, fleet.PinObserved,
				"the runtime's own record of the session's newest assistant message names the agent that turn ran as")
		} else {
			out.Agent = fleet.PinUnresolved(agent, why(pinAgentUnresolvedEvidence))
		}
	}
	if model != "" {
		if ev.modelRan {
			out.Model = fleet.PinResolved(model, ev.modelUsed, model == ev.modelUsed, fleet.PinObserved,
				"the runtime's own record of the session's newest assistant message names the provider and model that turn ran on")
		} else {
			out.Model = fleet.PinUnresolved(model, why(pinModelUnresolvedEvidence))
		}
	}
	if out.Agent == nil && out.Model == nil {
		return nil
	}
	return out
}

// sendPrompt is the shared body of Create's optional opening message and
// Send's ordinary delivery.
//
// agent is the session's requested agent, or empty for none. It rides on EVERY
// message (muster #362): in this runtime the agent is chosen per message, and one
// sent without it runs as the default agent whatever the session was created
// with. Empty is the session that never asked for one, which runs as the default
// by its own choice.
//
// system is the session's context (muster #371), or empty for a session with
// none. It rides on EVERY prompt as the runtime's own system field and never in
// the user part: the field applies to the one prompt that carries it, so a prompt
// sent without it runs without the context (context.go has the measurement).
func (d *Driver) sendPrompt(ctx context.Context, srv *server, id, text, agent, system string) error {
	body := map[string]any{
		"parts": []map[string]string{{"type": "text", "text": text}},
	}
	if agent != "" {
		body["agent"] = agent
	}
	if system != "" {
		body["system"] = system
	}
	path := "/session/" + url.PathEscape(id) + "/prompt_async"
	return d.do(ctx, srv, "POST", path, body, nil)
}

// Send delivers input (§3) via opencode's prompt_async, which starts the
// session working immediately — there is no staged "composer" this
// substrate holds text in ahead of submission, unlike the tmux driver's
// pane. So Submit:false has nothing honest to do: ErrUnsupported rather
// than silently submitting anyway (§5.6). The same absence of a composer
// means ResumeIfStranded and ReplaceIfStranded (muster #112) are both
// silently no-ops here rather than errors: there is nothing for either to
// act on, and neither opt-in changes this method's behaviour.
//
// This driver has one delivery path and no inbox, so a caller that INSISTS on
// the inbox (route "inbox", #184) is refused — with nothing sent — rather than
// quietly served by the only path there is. An explicit request is never
// downgraded. Auto and terminal are both this driver's one path; its receipts
// name no route, because there is nothing to distinguish.
func (d *Driver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	if opts.Route == fleet.RouteInbox {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  "route \"inbox\" was requested but this runtime has no inbox delivery. Nothing was written",
		}.WithRoute(fleet.RouteInbox), nil
	}
	// #185: a route naming an external delivery module (anything but auto,
	// terminal or inbox, which the service has already validated) cannot be
	// honoured here either: this runtime has one path and no modules.
	// Refused with nothing sent, never served by the one path there is.
	if opts.Route != "" && opts.Route != fleet.RouteAuto && opts.Route != fleet.RouteTerminal && opts.Route != fleet.RouteInbox {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  fmt.Sprintf("route %q names a delivery module but this runtime has none. Nothing was written", string(opts.Route)),
		}, nil
	}
	if !opts.Submit {
		return fleet.DeliveryReceipt{}, driver.ErrUnsupported
	}
	// muster #421: a session whose server was stopped for being idle is started
	// again here, under the session's lock, and held until the prompt is accepted.
	known, unlock, err := d.liveFor(ctx, ref.ID)
	if err != nil {
		return fleet.DeliveryReceipt{}, err
	}
	defer unlock()
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	// muster #419: the runtime accepts a prompt before it reports the session
	// working; a status read made in between must not be kept.
	defer d.invalidateStatus(known.srv)

	if err := d.sendPrompt(ctx, known.srv, ref.ID, text, known.specAgent, known.context); err != nil {
		if isNotFound(err) {
			return fleet.DeliveryReceipt{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
		}
		return fleet.DeliveryReceipt{}, err
	}
	// A new turn supersedes the one a restart interrupted (muster #282), and is
	// one a listing will have to read the end of (muster #426).
	d.turnStarted(ref.ID)
	// HTTP 204 from prompt_async means the runtime accepted the message
	// and will process it; it is not synchronous confirmation that the
	// agent has started reading it (that only shows up on the status
	// endpoint moments later, per #55's own measurement). ConfirmsDelivery
	// is false for exactly this reason, and Queued is the honest outcome
	// for it — not Submitted, which this driver has not verified.
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

// State reads current state (§3).
//
// This driver's session universe is bounded to what it has seen (package
// doc) — an id it never created or listed is ErrNoSuchSession without a
// round trip. For a known id, the status endpoint alone tells the whole
// story when the id is PRESENT (busy or retry); only an ABSENT id needs a
// second call, to tell "genuinely idle" apart from "no longer exists"
// (§5.7, and #55's own "idle-never-used vs idle-finished" collapse, which
// this driver does not attempt to resolve any further than the runtime
// itself can).
func (d *Driver) State(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	st, err := d.readState(ctx, ref)
	if err != nil {
		return st, err
	}
	// muster #281: the profile is a fact of the session's process, not of this
	// read, so it is stamped on whatever the read concluded — including dead.
	if known, ok := d.wasSeen(ref.ID); ok && known.srv != nil {
		st.Sandbox = known.srv.sandbox
		st.PermissionMode = known.srv.permission // muster #283
		// muster #285: only where the session has a live server to ask. A read
		// that failed or found the session gone has no figures worth adding.
		if st.Status != fleet.StatusDead && st.Status != fleet.StatusUnknown {
			if d.phaseOf(known.srv) == phaseParked {
				// muster #421: no process to ask, so what was read before the stop.
				st.Usage = d.usageSnapshot(ref.ID, true)
			} else {
				st.Usage = d.usageForState(ctx, known.srv, ref.ID, st.Status == fleet.StatusIdle)
			}
		}
		// muster #419, #431: the directory is measured, not the server asked, so a
		// session that is dead, or whose server could not be read, still has the
		// figure while its directory exists — it stays until the session is closed.
		// The last walk's figure, never a wait.
		st.Scratch = d.scratchOf(known.srv)
		// muster #535: the resident memory of the session's own process group,
		// measured here (or reused if fresher than rssRefresh). nil when there is
		// no process to measure — parked, dead, or shared mode.
		st.Memory = d.residentMemory(known.srv)
	}
	return st, nil
}

func (d *Driver) readState(ctx context.Context, ref fleet.SessionRef) (fleet.SessionState, error) {
	known, ok := d.wasSeen(ref.ID)
	if !ok {
		return fleet.SessionState{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	if known.srv == nil {
		// Listed, not running (muster #282): the reason is the whole answer.
		return fleet.UnknownState(fleet.ConfidenceObserved, known.unknown), nil
	}
	srv := known.srv
	// muster #280: in isolated mode the session IS its process. One that has
	// exited is a session that no longer exists — read from the process itself,
	// not inferred from a failed HTTP call (which would be "unreachable", a
	// different and retryable thing). Unless this driver stopped it on purpose
	// (muster #421): that is an idle session, read from memory — a state read never
	// starts a process.
	switch d.phaseOf(srv) {
	case phaseParked:
		return d.parkedState(known), nil
	case phaseWedged:
		return d.wedgedState(srv), nil // muster #513: being replaced; nothing is asked of it
	case phaseExited:
		return fleet.InferredState(fleet.StatusDead, d.exitedEvidence(srv), nil), nil
	}
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	statuses, err := d.statusOf(ctx, srv)
	if err != nil {
		// §5.7, applied at the single-session grain: the read failed, so
		// this is an error — never a synthesized idle. Propagated with its kind,
		// which the HTTP layer maps to 504/401 (writeDriverError adopts
		// a *fleet.Error's Kind verbatim), never a 200 carrying "idle". When the
		// runtime refused because its working directory moved (muster #474), the
		// message says so; the kind does not change.
		return fleet.SessionState{}, d.explainReadFailure(srv, err)
	}
	ws, present := statuses[ref.ID]
	d.observeStatus(srv, ref.ID, present, ws) // muster #458
	if present {
		// muster #283: busy is the runtime's word for "its turn has not ended",
		// which a turn stopped on a permission ask also satisfies.
		st := d.withPermission(ctx, srv, ref.ID, classify(true, ws))
		if st.Status == fleet.StatusWorking || st.Status == fleet.StatusWaitingInput {
			d.sawWorking(ref.ID) // muster #426: a turn is running, so the last one is no longer the newest
		}
		return st, nil
	}

	// Absent from a map we just read successfully. Confirm the session
	// still exists before calling it idle — a session this driver saw
	// before but that has since been deleted (by another client, or by
	// this driver's own Close) is `dead`, not `idle`.
	//
	// muster #419: what this confirmation reads is kept for the window
	// (statuscache.go), so a session polled while idle costs the runtime one
	// confirmation per window and not one per poll.
	var (
		sess     wireSession
		lastTurn *fleet.TurnEnd
	)
	if m, kept := d.idleFor(srv, ref.ID); kept {
		sess, lastTurn = m.sess, copyTurnEnd(m.lastTurn)
	} else {
		gen := srv.status.generation()
		err := d.do(ctx, srv, "GET", "/session/"+url.PathEscape(ref.ID), nil, &sess)
		switch {
		case err == nil:
			// #77: absent from the status map is idle ONLY when the last thing
			// that happened was not a turn the provider refused. classify has
			// no way to see that on its own — it only ever sees the status map
			// — so it is checked here, once, on the one path that reaches a
			// confirmed-idle verdict.
			res := d.turnVerdict(ctx, srv, ref.ID)
			lastTurn = res.turn
			// muster #426: what this read learned is kept for listings too, which
			// also puts the record right after a restart.
			d.noteTurn(ref.ID, known.turn.gen, res, false)
			d.keepIdle(srv, ref.ID, gen, idleMemo{sess: sess, lastTurn: copyTurnEnd(lastTurn)})
		case isNotFound(err):
			d.forgetIdle(srv, ref.ID)
			return fleet.InferredState(fleet.StatusDead,
				"session was previously observed and no longer exists on the runtime", nil), nil
		default:
			return fleet.SessionState{}, d.explainReadFailure(srv, err) // muster #474
		}
	}
	// Merged into the entry as it is now, not written back from the copy read above:
	// the session's server may have been replaced meanwhile (muster #421), and a
	// session closed meanwhile must not be put back.
	d.refreshSeen(sess.ID, func(k *knownSession) {
		k.cwd, k.name, k.agent = fleet.AbsolutePath(sess.Directory), sess.Title, sess.Agent
		k.startedAt = time.UnixMilli(sess.Time.Created)
	})
	st := classify(false, wireStatus{})
	st.LastTurn = lastTurn
	if st.LastTurn == nil {
		st.LastTurn = known.interrupted // muster #282
	}
	return st, nil
}

// exitedEvidence is what a session whose runtime process has exited is told, and
// what a client that closes it on `dead` is left holding when the session's
// directory is gone (muster #506): the fact, then how the process ended — the exit
// code or the signal — how long it had been up and how long after the session
// last did anything it went. Codes and durations only, never what it wrote.
func (d *Driver) exitedEvidence(srv *server) string {
	const fact = "the session's runtime process has exited"
	if detail := d.exitDetail(srv); detail != "" {
		return fact + " (" + detail + ")"
	}
	return fact
}

// exitDetail is exitedEvidence's parenthesis: "" until the process has exited.
func (d *Driver) exitDetail(srv *server) string {
	if srv == nil {
		return ""
	}
	detail := srv.proc.exitSummary()
	if detail == "" {
		return ""
	}
	if last := srv.lastActive.Load(); last > 0 {
		if quiet := srv.proc.exitedAt.Sub(time.Unix(0, last)); quiet >= 0 {
			detail += ", " + quiet.Round(time.Second).String() + " after the session last did anything"
		}
	}
	return detail
}

// copyTurnEnd returns a copy a caller may hold: a kept one is shared.
func copyTurnEnd(t *fleet.TurnEnd) *fleet.TurnEnd {
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

// usageForState is the usage figures State attaches. For a session that is idle
// they are kept for the window with the rest of its confirmation, so polling an
// idle session does not read its message record on every poll; for any other it
// reads, as before.
func (d *Driver) usageForState(ctx context.Context, srv *server, id string, idle bool) *fleet.Usage {
	if !idle {
		return d.usageOf(ctx, srv, id, false)
	}
	if m, kept := d.idleFor(srv, id); kept && m.haveUsage {
		return copyUsage(m.usage)
	}
	gen := srv.status.generation()
	u := d.usageOf(ctx, srv, id, true)
	d.keepIdleUsage(srv, id, gen, copyUsage(u))
	return u
}

// Respond answers the tool-permission ask a session is parked on (§3, muster
// #296): once, always or reject, through the runtime's own permission-reply
// endpoint. permission.go has the contract and what is refused.
//
// Only a tool-permission ask is answerable here. A runtime "question" is a
// different surface with a different shape, and mapping it onto this one would be
// the guessed mapping §5.6 forbids: such a session is answered `unsupported`,
// with the reason, and the caller still has Interrupt.
func (d *Driver) Respond(ctx context.Context, req fleet.Request, ref fleet.SessionRef, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	known, unlock, err := d.liveFor(ctx, ref.ID) // muster #421: starts a parked session again
	if err != nil {
		return fleet.DeliveryReceipt{}, err
	}
	defer unlock()
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	defer d.invalidateStatus(known.srv) // muster #419: an answered ask changes the status
	return d.answerAsk(ctx, known.srv, ref.ID, resp)
}

// Interrupt asks the runtime to abort a session's current turn (§3, 202
// intent-only semantics on the wire — see fleet.Ack).
func (d *Driver) Interrupt(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	known, unlock, err := d.liveFor(ctx, ref.ID) // muster #421: starts a parked session again
	if err != nil {
		return fleet.Ack{}, err
	}
	defer unlock()
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	defer d.invalidateStatus(known.srv) // muster #419: an aborted turn changes the status
	path := "/session/" + url.PathEscape(ref.ID) + "/abort"
	if err := d.do(ctx, known.srv, "POST", path, nil, nil); err != nil {
		if isNotFound(err) {
			return fleet.Ack{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
		}
		return fleet.Ack{}, err
	}
	return fleet.Ack{Accepted: true}, nil
}

// Close destroys a session (§3, §5.4).
//
// Corroboration follows the same shape the tmux driver's Close uses: the
// caller's own observed StartedAt, when supplied, is the strong guarantee;
// this driver's own last sighting (seen) is the weaker fallback when the
// caller supplied nothing. Both are §5.4's "at least one independent
// attribute", applied to the one attribute this substrate actually offers
// — time.created never changes for a given id here.
//
// In isolated mode closing the session closes its PROCESS (muster #280): the
// server's whole process group is killed and its scoped directory removed, so
// nothing the session started outlives it. One process holds one session, so
// an id cannot have been recycled inside it and an unreachable server is no
// reason to refuse — the caller's expectation is then checked against the
// cached start time, and the process is torn down regardless.
//
// # A server that answers, but not with an answer (muster #473)
//
// The same holds when the server is up and its read of the session FAILS — it
// answers 500 to everything, say, because the directory it was given has been
// moved from under its sandbox. A session whose server is broken is exactly the
// session its holder most needs to remove, and the read is only the runtime's
// confirmation of what this driver already knows from its own record. So in
// isolated mode every failure of that read but "no such session" is read the way
// an unreachable server is: the process is torn down and the record dropped, and
// the ack says the runtime's own confirmation was not available. A real 404 is
// still ErrNoSuchSession, and shared mode still refuses — there the server is
// every session's, and a failed read is no licence to guess about one.
func (d *Driver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	// muster #421: under the session's lock, so a close and a park or a start of the
	// same session do not interleave. muster #427: taken with or without an idle
	// bound, because a revive starts a server in the session's directory and a close
	// must not remove it from under one.
	defer d.lockLifecycle(ref.ID)()
	prior, seen := d.wasSeen(ref.ID)
	if !seen {
		return fleet.Ack{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	if prior.srv == nil {
		return d.closeUnlaunched(req, ref, prior)
	}
	if d.phaseOf(prior.srv) == phaseParked {
		// muster #421: no process to stop and none to ask, exactly as for a session
		// found on disk and never started: closing it is removing what it left. The
		// directory is the server's, so it is handed over here.
		prior.dir = prior.srv.dir
		return d.closeUnlaunched(req, ref, prior)
	}
	priorStart := prior.startedAt
	srv := prior.srv
	isolated := d.shared == nil
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	defer d.invalidateStatus(srv) // muster #419: in shared mode the server outlives the close

	var sess wireSession
	liveStart := priorStart
	// unconfirmed is set when the runtime's own read of the session failed and the
	// close goes ahead on this driver's record alone; it is what the ack says.
	var unconfirmed error
	err := d.do(ctx, srv, "GET", "/session/"+url.PathEscape(ref.ID), nil, &sess)
	switch {
	case err == nil:
		liveStart = time.UnixMilli(sess.Time.Created)
	case isNotFound(err):
		// #78: the runtime itself just confirmed this id is gone — the
		// cache entry describes a session that no longer exists, on
		// exactly the same authority Close's own success path relies
		// on below, so it is pruned here too rather than only there.
		d.forgetSeen(ref.ID)
		d.discardServer(srv)
		return fleet.Ack{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	case isolated:
		// The server is gone, not answering, or answering with an error of its own
		// (muster #473); the session's process is the session, so closing it is
		// exactly "tear it down". Corroborate with what this driver last saw
		// (liveStart == priorStart).
		unconfirmed = err
	default:
		return fleet.Ack{}, err
	}

	if want := req.Expect.StartedAt; want != nil {
		if !liveStart.Equal(*want) {
			return fleet.Ack{}, fmt.Errorf(
				"%w: id %q now holds a session started at %s; the caller meant the one started at %s",
				fleet.ErrAmbiguousTarget, ref.ID, liveStart.Format(time.RFC3339), want.Format(time.RFC3339))
		}
	} else if !liveStart.Equal(priorStart) {
		return fleet.Ack{}, fmt.Errorf(
			"%w: id %q was recycled since this driver last observed it (weak check: caller supplied no expected start time)",
			fleet.ErrAmbiguousTarget, ref.ID)
	}

	// A server that just failed to read the session is not asked to delete it: the
	// process is about to be killed, which removes the session more thoroughly.
	if unconfirmed != nil {
		d.forgetSeen(ref.ID)
		d.announceClosed(srv, prior, fleet.SessionRef{Machine: d.machine, ID: ref.ID, Name: prior.name})
		d.discardServer(srv)
		return fleet.Ack{Accepted: true, Note: unconfirmedNote(unconfirmed)}, nil
	}
	// muster #485: the runtime's record of what the session spent goes with it, so
	// the figure is read one last time while the record is still there. It is kept
	// when forgetSeen drops the memory below.
	d.readFinalUsage(ctx, srv, ref.ID)
	if err := d.do(ctx, srv, "DELETE", "/session/"+url.PathEscape(ref.ID), nil, nil); err != nil {
		switch {
		case isNotFound(err):
			d.forgetSeen(ref.ID)
			d.discardServer(srv)
			return fleet.Ack{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
		case isolated:
			// Best effort: the process is about to be killed, which removes the
			// session more thoroughly than the request would have.
		default:
			return fleet.Ack{}, err
		}
	}
	// #78: List answers entirely from this driver's own cache (knownIDs),
	// and nothing had ever pruned a closed session from it — a session the
	// runtime's own store had genuinely dropped kept being listed,
	// correctly attributed, indefinitely. The map itself stays: it is the
	// documented workaround for the runtime's own unreliable bulk listing,
	// not the defect. Only the missing prune on a confirmed close is.
	d.forgetSeen(ref.ID)
	// Announced before the teardown, and the server marked gone first, so the
	// bus connection ending with the process is not reported as a gap (#284).
	d.announceClosed(srv, prior, fleet.SessionRef{Machine: d.machine, ID: ref.ID, Name: prior.name})
	d.discardServer(srv)
	return fleet.Ack{Accepted: true}, nil
}

// unconfirmedNote is what a close says when it went ahead without the runtime's
// own confirmation (muster #473): prose for a person, with the reason the read
// gave, bounded because a server's error body is the server's to size.
func unconfirmedNote(err error) string {
	reason := err.Error()
	const max = 300
	if r := []rune(reason); len(r) > max {
		reason = string(r[:max]) + "…"
	}
	return "the runtime's own confirmation was not available (" + reason +
		"); the session's process was stopped and its record dropped on this service's own record of it"
}

// Holds reports whether this driver has a record of the session, from its own
// memory and never the runtime's (driver.RecordHolder, muster #473). It is what
// lets a close with no ?runtime= find a session whose server cannot be read.
func (d *Driver) Holds(id string) bool {
	_, ok := d.wasSeen(id)
	return ok
}

// Discard is not implemented. There is no composer holding unsent text on
// this substrate for the same reason Send refuses Submit:false — a message
// delivered here is delivered, not staged. ErrUnsupported (§5.6).
func (d *Driver) Discard(ctx context.Context, req fleet.Request, ref fleet.SessionRef, expectDigest string, opts driver.DiscardOptions) (fleet.Ack, error) {
	return fleet.Ack{}, driver.ErrUnsupported
}

// Rename is not implemented. opencode has a session title, not an
// addressable name this driver's ids are keyed on; renaming would change
// display text without changing the id callers actually address by,
// which is not what §3's rename means. ErrUnsupported (§5.6) rather than
// a rename that silently does something else.
func (d *Driver) Rename(ctx context.Context, req fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error) {
	return fleet.RenameAck{}, driver.ErrUnsupported
}

// List returns every session this driver knows about (see the package
// doc's scope-boundary note) in one Collection (§9, driver.Driver.List's
// doc comment on why the return type is Collection[Session] rather than a
// bare slice).
//
// # A measured finding this driver deliberately works around
//
// The obvious implementation calls GET /session for the whole listing and
// filters it down to known ids. That endpoint's behaviour is not what its
// OpenAPI description promises: measured live, a fresh server queried with
// no `directory` filter returned ZERO sessions for one this very driver had
// just created and could immediately read back by id (GET /session/{id}
// succeeded throughout). It appears to be scoped to some notion of a
// "current project" this driver never set, undocumented in the API
// description, and not worth depending on.
//
// So List never calls it. Every session this driver knows about already has
// its cwd, title and agent cached locally from the moment it was created or
// last read (see knownSession, markSeen) — the same memory State uses to
// tell "genuinely idle" apart from "no longer exists" — so this needs only
// ONE HTTP call regardless of how many sessions this driver knows about:
// GET /session/status for the whole busy/retry map. The tmux driver's List
// measured and documented an equivalent O(1)-spawns discipline for its own
// substrate; this is that same discipline reached by a different route
// after the substrate's own listing endpoint turned out not to be usable
// for it.
//
// # One call per server per window, not per listing (muster #419)
//
// In isolated mode every session has a server of its own, so that one call is
// one per live server, and a listing made once a second made every idle server
// answer a request every second — measured at about 2 % of a core per request
// per second, for servers that were doing nothing else. The status map is
// therefore read through a cache (statuscache.go): shared by concurrent
// listings, kept for a short window, and dropped as soon as the runtime's event
// stream or one of this driver's own writes says it changed. A listing can show
// a change the runtime made on its own up to the window late — 2 s with no event
// stream attached to the server, 30 s with one that went quiet while staying
// open — and never a change of this driver's making.
//
// The cost carried forward: a session this driver's cache still holds but
// that was deleted by another client (never through this driver's own
// Close) keeps appearing here — as idle, since it is absent from the status
// map — until a direct State() call on it discovers the 404 and reclassifies
// it as dead. This is the same class of staleness SupportsResume: false
// already declares, not a new one, and is stated here rather than hidden.
//
// # How the last turn ended (muster #363, #426)
//
// idle alone is not how a session's last turn ended, and the runtime's status map
// does not say: a turn the provider refused leaves the map and the session reads
// idle. The runtime's message record does say, at the price of one request per
// session. With filter.ID set the call is about ONE session, so that request is made
// (lastTurnFailure): the answer a supervisor polls for one session is State's. An
// unfiltered listing does not ask per session per call. It reports what this driver
// has learned (lastturn.go): the failure a turn's end reported on the event bus, a
// State read found, or a read this listing made itself (readFinishedTurns), which is
// one for a session that was seen working or was sent input since the last, and none
// for an idle session nothing has happened to. A listing therefore shows a failed
// turn whether or not anything is subscribed, and keeps its constant cost.
//
// What it cannot show is a failure the driver has not learned of: after a service
// restart the record is empty, so a row omits it until a turn runs or a read by id
// finds it. The read by id stays the authority.
//
// # Pins and the model (muster #437)
//
// A session that pinned an agent or a model reports its pins, and the model its
// newest turn ran on. Resolving them needs the runtime's own record of that turn
// (agents.go), so it is the read by id that makes the one extra request, and only
// for a session that pinned something: a listing never asks per session, which is
// what #339 and #426 keep constant. A listing, a session whose runtime is not
// there to ask, and a read that failed report each pin as requested and unresolved,
// with the reason it was not read (pinsOfRead).
func (d *Driver) List(ctx context.Context, req fleet.Request, filter driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	defer telemetry.Loop("opencode.list")() // #555
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	known := d.knownIDs()
	if filter.ID != "" {
		// muster #363: a caller that wants one session is not served by
		// reading the status of every server this driver runs.
		only := make(map[string]knownSession, 1)
		if info, ok := known[filter.ID]; ok {
			only[filter.ID] = info
		}
		known = only
	}
	now := d.now()
	sourceStatus := fleet.SourceOK

	// One status read per DISTINCT server, concurrently. In shared mode that is
	// one read; in isolated mode one per live session, and a session whose
	// process has exited is reported dead without any read.
	type statusRead struct {
		statuses statusMap
		err      error
		// moved is why the runtime's refusal may be its own sandbox denying a working
		// directory that has since moved (muster #474); empty when it is not, and
		// only ever worked out for a read that failed.
		moved string
		// ids are the sessions of the server this listing is about (muster #426).
		ids []string
		// budget bounds every read this listing makes of the server, so one busy
		// server cannot spend the whole request deadline (muster #549).
		budget context.Context
		cancel context.CancelFunc
		// stale is set when the status read missed its budget and r.statuses is
		// the last state this driver successfully read, at staleAt.
		stale   bool
		staleAt time.Time
		// refreshing is set when stale came from an earlier listing's missed
		// budget and a read is running behind this one (muster #572): this
		// listing did not wait at all.
		refreshing bool
	}
	reads := make(map[*server]*statusRead)
	for id, info := range known {
		if info.srv == nil {
			continue // listed, not running (muster #282): nothing to read
		}
		r, ok := reads[info.srv]
		if !ok {
			r = &statusRead{}
			reads[info.srv] = r
		}
		r.ids = append(r.ids, id)
	}
	var wg sync.WaitGroup
	for srv, r := range reads {
		if d.phaseOf(srv) != phaseRunning {
			continue // exited, or parked (muster #421): nothing to ask
		}
		r.budget, r.cancel = context.WithTimeout(ctx, d.listWait())
		wg.Add(1)
		go func(srv *server, r *statusRead) {
			defer wg.Done()
			r.statuses, r.staleAt, r.stale, r.refreshing, r.err = d.statusForListing(r.budget, ctx, srv)
			if r.stale {
				// The map is last known, not current: nothing in it may be
				// observed as today's state (muster #549).
				return
			}
			if r.err != nil && answeredWithAnError(r.err) {
				r.moved = d.cwdMoved(srv) // muster #474: one path resolution, next to a failed request
			}
			if r.err == nil && filter.ID == "" {
				d.readFinishedTurns(r.budget, srv, r.ids, r.statuses)
			}
		}(srv, r)
	}
	wg.Wait()
	defer func() {
		for _, r := range reads {
			if r.cancel != nil {
				r.cancel()
			}
		}
	}()

	out := make([]fleet.Session, 0, len(known))
	var firstErr error
	for id, info := range known {
		var r *statusRead
		if info.srv != nil {
			r = reads[info.srv]
		}
		// Every read about this session's server stops at the listing's budget,
		// not the driver's deadline (muster #549).
		readCtx := ctx
		if r != nil && r.budget != nil {
			readCtx = r.budget
		}
		var st fleet.SessionState
		// live: the session's runtime is up and its status read succeeded, so a
		// by-id read can ask it for the pins' evidence (muster #437).
		live := false
		switch {
		case info.srv == nil:
			st = fleet.UnknownState(fleet.ConfidenceObserved, info.unknown)
		case d.phaseOf(info.srv) == phaseParked:
			st = d.parkedState(info) // muster #421: idle, from memory; a listing never starts a process
		case d.phaseOf(info.srv) == phaseWedged:
			st = d.wedgedState(info.srv) // muster #513: being replaced
		case d.phaseOf(info.srv) == phaseExited:
			st = fleet.InferredState(fleet.StatusDead, d.exitedEvidence(info.srv), nil)
		case r.stale:
			// The server did not answer within a listing's budget, so this is
			// the last state a read actually observed — served so one busy
			// server does not stall the list, and marked inferred and degraded
			// so no caller takes it for a fresh answer (muster #549, §5.7).
			// When r.refreshing is set the wait was an earlier listing's: this
			// one served the state at once while a read runs behind it (#572).
			if firstErr == nil {
				if r.refreshing {
					firstErr = fmt.Errorf("the server missed an earlier listing's budget; reporting the last state read while it is refreshed in the background")
				} else {
					firstErr = fmt.Errorf("no status answer within the listing's %s budget; reporting the last state read", d.listWait())
				}
			}
			sourceStatus = fleet.SourceDegraded
			ws, present := r.statuses[id]
			st = classify(present, ws)
			st.Confidence = fleet.ConfidenceInferred
			st.Evidence = staleStatusEvidence(d.now().Sub(r.staleAt), d.listWait(), present, r.refreshing)
			if !present {
				st.LastTurn = d.recordedTurn(id)
			}
		case r.err != nil:
			// Session identity is known (this driver's own cache); which of
			// them are busy is not. Degraded, not unreachable — this machine
			// answered, only partially.
			if firstErr == nil {
				firstErr = r.err
			}
			sourceStatus = fleet.SourceDegraded
			evidence := fmt.Sprintf("session identity is known but its status could not be read: %v", r.err)
			if r.moved != "" {
				// muster #474: the runtime's own text is a bare 500; the cause is
				// the driver's to name, and the runtime's text stays beside it.
				evidence = fmt.Sprintf("%s (its status read failed: %v)", r.moved, r.err)
			}
			st = fleet.UnknownState(fleet.ConfidenceObserved, evidence)
		default:
			live = true
			ws, present := r.statuses[id]
			d.observeStatus(info.srv, id, present, ws) // muster #458
			st = classify(present, ws)
			if present {
				// One extra read per BUSY session, never per idle one: a
				// parked ask must not show as working in a listing either (#283).
				st = d.withPermission(readCtx, info.srv, id, st)
				if (st.Status == fleet.StatusWorking || st.Status == fleet.StatusWaitingInput) && !info.turn.seenWorking {
					d.sawWorking(id) // muster #426: the last turn is no longer the newest
				}
			}
			if !present {
				// muster #363: absent from the status map is idle, and idle
				// alone is not how the last turn ended. State reads the
				// runtime's newest message to say so; a read about ONE session
				// can afford the same single request.
				if filter.ID != "" {
					res := d.turnVerdict(readCtx, info.srv, id)
					d.noteTurn(id, info.turn.gen, res, false) // muster #426
					st.LastTurn = res.turn
					if st.LastTurn == nil {
						st.LastTurn = info.interrupted // muster #282
					}
				} else {
					// muster #426: a whole listing cannot, so it shows what this
					// driver learned of the turn's end; readFinishedTurns made the
					// one read a turn that just ended needs.
					st.LastTurn = d.recordedTurn(id)
				}
			}
		}

		if info.srv != nil {
			st.Sandbox = info.srv.sandbox           // muster #281
			st.PermissionMode = info.srv.permission // muster #283
			// muster #285: what a State read or a turn's end last learned, with no
			// request made here; AsOf says how old it is.
			st.Usage = d.usageSnapshot(id, st.Status == fleet.StatusIdle)
			// muster #419, #431: a dead session's directory outlives its process, so
			// the figure does too.
			st.Scratch = d.scratchOf(info.srv)
			// muster #535: unlike the directory, resident memory is a fact of the
			// process — nil for a session that is not running.
			st.Memory = d.residentMemory(info.srv)
		}
		startedAt := info.startedAt
		// muster #437: the pins and the observed model, which only a create and a
		// repeat of it used to report. One request, for one session read by id.
		pins, model := d.pinsOfRead(readCtx, info, id, filter.ID != "", live)
		sess := fleet.Session{
			SessionRef: fleet.SessionRef{Machine: d.machine, ID: id, Name: info.name},
			StartedAt:  &startedAt,
			Runtime:    d.runtime,
			Cwd:        info.cwd,
			Agent:      fleet.AgentId(info.agent),
			Model:      model,
			Pins:       pins,
			State:      st,
			// muster #378: the session's own id, captured at create.
			Conversation: info.conversationRef(),
		}
		if matchesFilter(sess, filter) {
			out = append(out, sess)
		}
	}

	src := fleet.SourceStatus{Machine: d.machine, Status: sourceStatus, ObservedAt: now}
	if firstErr != nil {
		src.Error = firstErr.Error()
	}
	return fleet.NewCollection(out, []fleet.SourceStatus{src})
}

// staleStatusEvidence words a row a listing served from the last state it read
// when a fresh read missed a listing's budget (muster #549). Whether the row is
// busy or idle, it must not read as current: the age says how old the answer is,
// and the absent case says what a missing key does and does not mean.
//
// refreshing says the budget this listing missed was an earlier listing's: it
// served the last state at once and a read is running behind it (muster #572).
// The wording must not claim this listing waited, because it did not.
func staleStatusEvidence(age, budget time.Duration, present, refreshing bool) string {
	if age < 0 {
		age = 0
	}
	state := fmt.Sprintf("last known state, read %s before this listing",
		age.Round(time.Millisecond))
	if refreshing {
		if present {
			return state + "; the server missed an earlier listing's budget and a read is refreshing it in the background"
		}
		return state + "; the server missed an earlier listing's budget and a read is refreshing it in the background, " +
			"so its absence from that map is not evidence the session is idle now"
	}
	if present {
		return fmt.Sprintf("%s; a fresh read did not answer within %s", state, budget)
	}
	return fmt.Sprintf("%s; a fresh read did not answer within %s, "+
		"so its absence from that map is not evidence the session is idle now", state, budget)
}
