package opencode

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// The launch path: starting the one server a session lives on. It is kept apart
// from ops.go (muster #669) so a change to how a runtime is started does not
// collide with a change to what a session does once it is running.

// wire2StartHook is the seam a runtime whose configuration must be loaded into a
// running server — not merely written to a file before it starts — hooks into,
// for every credential kind (muster #696). It is declared here, in launch.go, so
// the part that owns the sign-in or the rules (#697, #702) can fill it from its
// own file without editing the start path; the start path runs it on the 2.x
// line after the configuration-loaded wait and stops the start if it fails
// (afterStart below). It is nil until such a part fills it, which is the
// ordinary case for a build that has no 2.x work in it: an unset hook is a start
// that needs no hook, not a missing step.
//
// It is given the driver as well as the server (muster #702): a part whose
// configuration lives in the machine's sign-in (or the operator's rules) reads it
// from the driver, exactly as the relaunch hook below does, rather than reaching
// for state the server does not carry.
var wire2StartHook func(ctx context.Context, d *Driver, srv *server) error

// wire2RelaunchHook is the seam a runtime whose 2.x session must be re-applied
// to its server hooks into on a relaunch (muster #696): the rules a park-and-wake
// drops, written back into the sense the running server reads. It is declared
// here and run by relaunchWith (resume.go) AFTER the session is read back and
// BEFORE the record is stamped, so a failure stops the relaunch the same way
// checkToolServers does; the part that owns the rules (#697) fills it from
// wire2_create.go. Nil until then, exactly like wire2StartHook above.
var wire2RelaunchHook func(ctx context.Context, d *Driver, srv *server, rec *sessionRecord) error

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
	// muster #667: the backstop. The service refuses a runtime outside the
	// supported range from its row before a create ever reaches the driver, but
	// a binary swapped while a start is in flight (or a driver asked directly)
	// is refused here, before any side effect.
	if err := d.requireSupportedRuntime(ctx); err != nil {
		return nil, err
	}
	// muster #696: which wire this start will speak. requireSupportedRuntime has
	// already let a 2.x runtime through only under the test seam, so this is the
	// 2.x line exactly when the version read as 2.x; otherwise the 1.x line. It
	// is fixed once here and carried onto the server, the argv, the environment
	// and the readiness wait, so no later step has to choose again.
	wire := d.runtimeWireFor(ctx)
	// muster #696 item 5: on the 2.x line the readiness route reports a version,
	// so the version the binary reported is remembered here and checked against
	// it once the server answers — the process listening must be the one this
	// start resolved, not another that took the port. 1.x has no version on its
	// readiness route, so there is nothing to compare and wantVersion stays empty.
	wantVersion := ""
	if wire == wire2 {
		if v, _ := d.runtimeGate.checkForStart(ctx, d.bin, d.probeTimeout); v.set {
			wantVersion = v.String()
		}
	}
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
	// muster #631: the names are judged here, against the definition this start
	// read and never against spec.AgentSpec, which at a relaunch holds only the name
	// and the access. No directory or process exists yet. The named plugins' files
	// are read here too.
	var plugins []startPlugin
	if agentDef != nil {
		if err := d.checkNamedToolServers(agentDef.def, toolServers); err != nil {
			return nil, err
		}
		if plugins, err = d.namedPlugins(agentDef.def, spec, wire); err != nil {
			return nil, err
		}
	}
	// muster #656: an auto session asks nothing, and the guard is what stands in
	// for the asking. Judged here, against the definition this start read, so a
	// relaunch of a session whose stored definition no longer names a plugin is
	// refused rather than run with every tool approved and nothing checking it.
	if spec.PermissionMode == permissionModeAuto && len(plugins) == 0 {
		return nil, d.permissionModeRefusal(spec.PermissionMode, "its agent definition names no plugin, so there is no guard")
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
	//
	// muster #637: a confined session must be able to read the token file its
	// environment points at. The path is added to a COPY of the sandbox, so the
	// record — which keeps the caller's own spec.Sandbox — never gains it.
	//
	// muster #639: only a file that is there. Linux refuses a grant of a path
	// that is not, and a start must not fail for a credential file that is gone:
	// the session starts, and its state says it is without the messaging tool.
	if spec.Sandbox != nil {
		if path := spec.Env[sessioncred.EnvName]; path != "" && fileThere(path) {
			held := *spec.Sandbox
			held.ReadPaths = append([]fleet.AbsolutePath(nil), spec.Sandbox.ReadPaths...)
			found := false
			for _, p := range held.ReadPaths {
				if p == fleet.AbsolutePath(path) {
					found = true
					break
				}
			}
			if !found {
				held.ReadPaths = append(held.ReadPaths, fleet.AbsolutePath(path))
			}
			spec.Sandbox = &held
		}
	}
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
		if err := d.checkPluginsSandbox(plugins, plan, wire); err != nil {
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
	// muster #639: the service's messaging tool, judged once the sandbox is known.
	messaging := d.messagingFor(spec, plan, toolServers)
	if messaging.entry != nil && wire == wire1 {
		exemptLoopbackFromProxy(extra)
	}
	var args []string
	bypass := spec.PermissionMode == fleet.PermissionModeBypass
	// muster #656: auto takes bypass's permission block and none of what follows
	// from --pure below.
	allowAll := preApproved(spec.PermissionMode)
	// muster #283, #293, #298: the tool posture, the outside-directory rules
	// (derived from the sandbox plan above) and the provider policy live in this
	// session's own directory, never in a file another session would read. The
	// provider policy goes to EVERY session — a session with no credential must
	// not fall back to the runtime's hosted provider — and is written again on a
	// relaunch, so a changed operator setting applies from the next start. The
	// operator's agents (muster #396) ride in the same file for the same reason.
	configuring := time.Now()
	// muster #798: an auto session on 2.x is bypass's posture there, and what its
	// guard's hook is not asked about is turned off and then proven off.
	autoOn2x := spec.PermissionMode == permissionModeAuto && wire == wire2
	// muster #778: with the project's configuration disabled the runtime reads none of
	// the project's AGENTS.md, so the service reads them here, ahead of the operator's
	// files, the order the runtime itself takes them in. Read again on a relaunch.
	if projectConfigDisabled(allowAll, wire) {
		instructions = append(d.projectInstructionsFor(spec.Cwd, plan), instructions...)
	}
	// The instruction files (the operator's, muster #504) are copied into the session's
	// own directory first, so the configuration names the copies this start took.
	instructionPaths, err := writeOperatorInstructions(dir, instructions)
	if err != nil {
		driver.NotePhase(ctx, phaseConfig, configuring)
		cleanup()
		return nil, d.invalidStart(err)
	}
	var configOpts []configOption
	var pluginsLoaded *pluginCheck
	// muster #466, #639: the operator's servers and the service's own tool share the
	// one `mcp` key.
	if servers := messaging.servers(toolServers.rendered); len(servers) > 0 {
		configOpts = append(configOpts, withToolServers(servers))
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
		// muster #631: after writeAgentSpecFiles, which rebuilds the directory the
		// copies and receipts go in.
		var pluginListing []string
		var pluginOpts []pluginOption
		if autoOn2x {
			pluginOpts = append(pluginOpts, withGuardProof())
		}
		pluginListing, pluginsLoaded, err = writePlugins(dir, string(spec.Cwd), plugins, wire, pluginOpts...)
		if err != nil {
			driver.NotePhase(ctx, phaseConfig, configuring)
			cleanup()
			return nil, d.invalidStart(err)
		}
		if len(pluginListing) > 0 {
			if wire == wire2 {
				// muster #781 red-arm seam: a gated test drops the policy or the
				// inline re-listing one at a time, to show which half keeps the
				// guard (both are set by nothing but a test).
				if d.noPluginPolicy {
					configOpts = append(configOpts, withPluginDirsNoPolicy(pluginListing))
				} else {
					configOpts = append(configOpts, withPluginDirs(pluginListing))
				}
				// muster #781: the inline configuration is applied after the
				// project's, so listing ours there undoes a project's removal of a
				// plugin by id. A session may already carry one; the dirs are
				// appended and every other member is kept.
				if !d.noInlineListing {
					merged, mergeErr := mergeInlinePluginDirs(extra[envKey(openCodeConfigContentEnv)], pluginListing)
					if mergeErr != nil {
						driver.NotePhase(ctx, phaseConfig, configuring)
						cleanup()
						return nil, d.invalidStart(mergeErr)
					}
					extra[envKey(openCodeConfigContentEnv)] = merged
				}
			} else {
				configOpts = append(configOpts, withPlugins(pluginListing))
			}
		}
		// muster #656: afterStart then holds an auto session to having a guard.
		if pluginsLoaded != nil {
			pluginsLoaded.needsGuard = spec.PermissionMode == permissionModeAuto
		}
		if k := agentDef.def.Knowledge; k != nil {
			configOpts = append(configOpts, withReadRoots(string(k.Home)))
		}
	}
	// muster #709: the 2.x line ships no default ask for a path outside the working
	// directory, so an ordinary session that is not pre-approved has to carry its
	// own. The 1.x line has one, so this is asked for on the 2.x wire only and its
	// file is unchanged.
	if wire == wire2 && !allowAll {
		configOpts = append(configOpts, withOutsideAskDefault())
	}
	// muster #798: in the file, and inline where nothing later can undo them.
	if autoOn2x {
		merged, mergeErr := mergeInlineAutoGuard(extra[envKey(openCodeConfigContentEnv)])
		if mergeErr != nil {
			driver.NotePhase(ctx, phaseConfig, configuring)
			cleanup()
			return nil, d.invalidStart(mergeErr)
		}
		extra[envKey(openCodeConfigContentEnv)] = merged
		configOpts = append(configOpts, withAutoGuardDenies())
	}
	if err := writeSessionConfig(dir, allowAll, plan, d.providers, agents, instructionPaths, configOpts...); err != nil {
		driver.NotePhase(ctx, phaseConfig, configuring)
		cleanup()
		return nil, d.invalidStart(err)
	}
	// muster #696: a 2.x server answers before it has loaded the configuration
	// just written, so a start that returned there would race the window. The
	// marker rule written into that configuration — and waited for below, once
	// the server is up — is how the start knows the runtime is running with it.
	// 1.x has no window and needs no marker.
	var wireToken string
	if wire == wire2 {
		wireToken, err = writeWire2ReadinessMarker(dir)
		if err != nil {
			driver.NotePhase(ctx, phaseConfig, configuring)
			cleanup()
			return nil, d.invalidStart(err)
		}
	}
	// muster #451: the machine's provider sign-in, as an access token only, before
	// the server starts — the runtime decides at its start whether the provider is
	// usable. Written on a relaunch too, so a parked session wakes with a token that
	// is current rather than the one it was parked with. Since #458 only a session the
	// rule (or the default) put on the subscription gets it; any other loses an entry
	// an earlier launch left. muster #702: on the 2.x line the sign-in is delivered
	// over the credential routes instead, from afterStart's hook, because a 2.x server
	// reads the file only once — applyCredential is told the wire and writes nothing.
	if err := d.applyCredential(dir, cred, wire); err != nil {
		driver.NotePhase(ctx, phaseConfig, configuring)
		cleanup()
		return nil, d.invalidStart(err)
	}
	// muster #999: a 1.x server fixes its model list from the catalog file it
	// finds, so it is given the one the list was last refreshed from. 2.x fetches
	// its own and picks it up while running.
	if wire != wire2 && !operatorOwnsCatalog(extra) {
		d.seedCatalogSource(ctx, dir)
	}
	// muster #420: the runtime's own log is owner-only before the runtime can write
	// to it, on a relaunch as on a first start.
	err = privateRuntimeLog(dir)
	driver.NotePhase(ctx, phaseConfig, configuring)
	if err != nil {
		cleanup()
		return nil, d.invalidStart(err)
	}
	// muster #283: a pre-approved (bypass) session should not run a plugin the
	// project it works in names — a plugin loads with every tool already
	// approved. Which line keeps that out, and how, is the wire's own decision
	// (permission.go): the 2.x line (no --pure flag) disables the project's own
	// configuration in the environment, which does keep a project's plugin out;
	// the 1.x line adds --pure, which keeps the USER's plugins out but not the
	// project's own (muster #692). The tool posture itself rides in the session's
	// own configuration either way, and the session's own config is still read,
	// so the pre-approval is untouched.
	if bypass {
		args = append(args, bypassSessionArgs(wire)...)
	}
	// muster #798: an auto session on 2.x reads none of the project's
	// configuration either; on 1.x it keeps the command line and environment of an
	// ordinary session.
	if projectConfigDisabled(allowAll, wire) {
		for k, v := range bypassSessionEnv(wire) {
			extra[k] = v
		}
	}
	// muster #696: a 2.x server authenticates as `opencode`, always, whatever
	// user it was started with; the 1.x line uses the driver's own name. The
	// name the process is started with and the one presented are the same.
	user := usernameForWire(wire, d.username)
	// muster #704 finding 4: a 2.x server resolves its own project directory to
	// the real path behind any symbolic link, so it is started on that same real
	// path — the working directory every directory-scoped question (this start's
	// proof, the create's location) then names. A 1.x server is started on the
	// path as given, as it always was.
	serverCwd := wire2Workdir(wire, spec.Cwd)
	srv, err := startServerPlaced(ctx, d.slice, wire, wantVersion, d.bin, string(serverCwd), user, d.buildEnvFor(wire, dir, extra), launch, args...)
	if err != nil {
		cleanup()
		// muster #722: when the readiness wait is what ran out and this start
		// loads the project's own plugins, name them in the answer. The runtime
		// installs the packages a project's plugins need before it answers, and on
		// 1.19.6 that install's npm AUDIT request did not finish, so the budget ran
		// out with the packages already in place. The driver removes that one cause
		// for a 1.x session (env.go, npm_config_audit=false); a slow registry, or a
		// line the setting is not measured on, can still use up the budget, and a
		// budget with no reason beside it sends the operator looking for the wrong
		// thing. A start that failed some other way (a refusal, a dead runtime)
		// carries no such step timeout and is left as it is.
		if startLoadsProjectPlugins(allowAll, wire, len(plugins) > 0) {
			addReadinessPluginHint(err, string(spec.Cwd))
		}
		addNamedPluginHint(err, plugins, wire)
		return nil, d.startFailure(err)
	}
	if preApproved(spec.PermissionMode) {
		srv.permission = fleet.PermissionModeState(spec.PermissionMode)
	}
	if plan != nil {
		srv.sandbox = plan.state()
		noteWorkdir(srv, plan, string(spec.Cwd))
	}
	srv.credential = cred.kind
	srv.toolServers = toolServers.names()
	srv.messagingName = messaging.name
	if messaging.absent != "" {
		srv.setMessaging(false, messaging.absent)
	}
	srv.plugins = pluginsLoaded
	if autoOn2x && !d.noAutoProof {
		srv.proveGuardIn = string(spec.Cwd)
	}
	srv.dir = dir
	// muster #696: the marker afterStart will wait for. startServerWire already
	// put the wire on srv.
	srv.wireToken = wireToken
	if !fresh {
		// A directory that already held a session is not this call's to remove,
		// whatever happens to the process now.
		srv.persisted.Store(true)
	}
	// muster #627: arm the OOM decision BEFORE trackServer starts watchExit, so the
	// announcers that race the process's end can wait on it. Arming it after (as it
	// was) let watchExit see no park yet and announce an OOM stop as a death.
	d.watchOOM(srv) // muster #534: a death by the kernel's OOM kill is told from any other
	if !d.trackServer(srv) {
		srv.pauseForShutdown()
		if fresh {
			_ = privfs.RemoveAll(dir)
		}
		return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Message: "create: this driver has been shut down", Machine: d.machine}
	}
	if err := d.afterStart(ctx, srv, cred.kind, dir); err != nil {
		// The hook refused the start after the process was tracked. Stopped and
		// unlisted like every other failed start; a directory that already held a
		// session is left for the next try, a fresh one is removed.
		srv.pauseForShutdown()
		if fresh {
			_ = privfs.RemoveAll(dir)
		}
		return nil, d.startFailure(err)
	}
	srv.touch(d.now()) // muster #421: a server that has just started is not idle
	return srv, nil
}

// afterStart is the one step taken after a started server is tracked, for every
// credential kind the session runs on. It is the seam a runtime whose sign-in
// reaches the running server, rather than a file written before the start, hooks
// into (wire2StartHook), and the seam a runtime that needs its own configuration
// loaded into the running server hooks into too (muster #696). It runs inside
// startServerIn, so a create and a relaunch both gate on it: a non-nil error
// stops the start (the caller stops the process and does not return the server),
// which is what the relaunch path needs as much as the create path.
//
// muster #451: on 1.x a subscription's token is read again and written if it
// moved, because a renewal between the write before the start and the tracking
// just done reached nobody. Any other kind has nothing to catch up. muster #696:
// on 2.x the same hook runs for EVERY credential kind — the runtime's own
// configuration window has to be closed for any of them — and a hook that fails
// stops the start.
func (d *Driver) afterStart(ctx context.Context, srv *server, kind fleet.CredentialKind, dir string) error {
	// muster #631: a session whose definition names a plugin is not answered until
	// the plugin has said it loaded.
	if srv != nil {
		if err := d.checkPlugins(ctx, srv); err != nil {
			return err
		}
	}
	if srv != nil && srv.wire == wire2 {
		// muster #696: a 2.x server answers HTTP before it has loaded this start's
		// configuration, so a create or a turn sent now would race the window. Wait
		// for the marker the launch wrote into that configuration to appear in what
		// the runtime reports its agents hold. A server with no marker (a shared one)
		// waits for nothing.
		if srv.wireToken != "" {
			if err := waitForConfigLoaded(ctx, srv, srv.wireToken, srv.proc.done); err != nil {
				return err
			}
		}
		// The every-kind start hook, for the part that fills it (#697, #702). A
		// failure there is a start that must stop, the same as a failed window wait.
		if wire2StartHook != nil {
			if err := wire2StartHook(ctx, d, srv); err != nil {
				return err
			}
		}
		// muster #798: an auto session is not answered until the runtime shows
		// that nothing its guard is not asked about can run.
		if srv.proveGuardIn != "" {
			if err := d.proveWire2AutoGuard(ctx, srv, srv.proveGuardIn); err != nil {
				return err
			}
		}
		// muster #704: the agents can hold this start's configuration before the
		// runtime lists its tool servers. Asked last, so nothing above is left to
		// run after the list was read.
		return d.awaitToolServersListed(ctx, srv)
	}
	// muster #451: 1.x keeps today's subscription-only catch-up.
	if kind == fleet.CredentialSubscription {
		d.catchUpGrant(ctx, dir)
	}
	return nil
}
