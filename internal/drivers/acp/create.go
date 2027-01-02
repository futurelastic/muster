package acp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/pluginloader"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// protocolVersion is the one version of the protocol this driver speaks.
const protocolVersion = 1

// startError is why a started agent was refused. Its text is the service's own
// and names no path.
type startError struct {
	kind fleet.ErrorKind
	text string
}

func (e *startError) Error() string { return e.text }

// refusal is the answer of ADR 805 § 6 to every failure of a start: the create
// is refused `unsupported`, and is never tried again without the guard.
func refusal(format string, args ...any) *startError {
	return &startError{kind: fleet.ErrorUnsupported, text: fmt.Sprintf(format, args...)}
}

func (d *Driver) fail(kind fleet.ErrorKind, retryable bool, msg string) error {
	return &fleet.Error{Kind: kind, Retryable: retryable, Machine: d.machine, Message: msg}
}

func (d *Driver) refuse(kind fleet.ErrorKind, format string, args ...any) error {
	return d.fail(kind, false, "create: "+fmt.Sprintf(format, args...))
}

// Create implements driver.Driver. A refusal, at any step, leaves no process and
// no folder.
func (d *Driver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	if key == "" {
		return fleet.Session{}, d.refuse(fleet.ErrorInvalid, "idempotency key is required (§10)")
	}
	prior, release, err := d.creates.Begin(ctx, key, d.now())
	if err != nil {
		return fleet.Session{}, err
	}
	defer release()
	if prior != nil {
		return d.replay(key, *prior, req)
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fleet.Session{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	d.wg.Add(1)
	d.mu.Unlock()
	defer d.wg.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(d.ctx, cancel)()

	s, err := d.create(ctx, spec, req.DeliveryID, req.HumanRelay)
	if err != nil {
		if d.ctx.Err() != nil {
			err = d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
		}
		return fleet.Session{}, err
	}
	d.creates.Done(key, driver.Created{ID: s.record().ID, Digest: req.BodyDigest, At: d.now()})
	return d.describe(s), nil
}

// replay answers a repeat of a completed create with the session it made.
func (d *Driver) replay(key string, prior driver.Created, req fleet.Request) (fleet.Session, error) {
	if fleet.BodyChanged(prior.Digest, req.BodyDigest) {
		return fleet.Session{}, fleet.KeyReusedError(key, d.machine)
	}
	s := d.find(prior.ID)
	if s == nil {
		return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine, Reason: fleet.ReasonReplayOfEndedSession,
			Message: "create: the session this idempotency key made has been closed; use a new key for a new session"}
	}
	out := d.describe(s)
	out.Replayed = true
	return out, nil
}

// admission is what the checks before a process settled.
type admission struct {
	cwd    string
	env    map[string]string
	mode   string
	model  string
	effort string
	// confine is the sandbox the session is started in, nil for none.
	confine *confinement
}

func (a admission) preApproved() bool { return a.mode != string(fleet.PermissionModeDefault) }

// admit refuses what can be refused before anything of the session exists.
// humanRelay is the service's finding that the create is a person's own turn
// (fleet.Request.HumanRelay).
func (d *Driver) admit(ctx context.Context, spec fleet.SessionSpec, humanRelay bool) (admission, error) {
	var a admission
	for _, f := range []struct {
		field string
		set   bool
	}{
		{"account", spec.Account != ""},
		{"agent", spec.Agent != ""}, {"agentSpec", spec.AgentSpec != nil}, {"resume", spec.Resume != ""},
		{"conversationId", spec.ConversationId != ""}, {"mcpConfig", len(spec.McpConfig) > 0}, {"settings", len(spec.Settings) > 0},
		{"isolateConfiguration", spec.IsolateConfiguration}, {"contextRef", spec.ContextRef != ""},
		{"remoteControl", spec.RemoteControl != nil && *spec.RemoteControl},
		{"statusLinePlanLimits", spec.StatusLinePlanLimits != nil && *spec.StatusLinePlanLimits},
	} {
		if f.set {
			return a, d.refuse(fleet.ErrorUnsupported, "the %s runtime cannot honour %q", d.runtime, f.field)
		}
	}
	if err := d.checkSandboxShape(spec); err != nil {
		return a, err
	}
	// The same rule as Send's (muster #983): only a person's own turn sends a
	// command.
	if d.profile.readsAsCommand(spec.Prompt) && !humanRelay {
		return a, d.refuse(fleet.ErrorInvalid, `"prompt": this agent reads a message beginning with %q as a command of its own; `+
			`only a caller holding the human-relay grant sends one`, d.profile.commandPrefix)
	}
	a.mode = spec.PermissionMode
	if a.mode == "" {
		a.mode = string(fleet.PermissionModeDefault)
	}
	if !slices.Contains(d.Capabilities().CreatePermissionModes, a.mode) {
		return a, d.refuse(fleet.ErrorUnsupported, "permissionMode %q is not one the %s runtime has", a.mode, d.runtime)
	}
	if err := d.judgeEffort(spec); err != nil {
		return a, err
	}
	if _, why, refused := d.RuntimeRefusal(ctx); refused {
		return a, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine, Reason: fleet.ReasonRuntimeUnavailable, Message: "create: " + why}
	}
	a.model, a.effort = spec.Model, spec.Effort
	var err error
	if a.env, err = d.callerEnv(spec); err != nil {
		return a, err
	}
	if a.cwd, err = d.checkCwd(spec.Cwd); err != nil {
		return a, err
	}
	a.confine, err = d.checkSandbox(ctx, spec, a.cwd)
	return a, err
}

// judgeEffort refuses an effort level before anything starts, where that can be
// told (§2.1, muster #956). A level is a model's own, so it needs one named; it is
// judged against the levels the read of the models found for it. A model that
// read did not reach is carried unchecked, and its own new session judges it.
func (d *Driver) judgeEffort(spec fleet.SessionSpec) error {
	if spec.Effort == "" {
		return nil
	}
	if spec.Model == "" {
		return d.refuse(fleet.ErrorInvalid, `"effort": a level is one of a model's own, so it needs a "model" beside it`)
	}
	levels, read := d.Models().Efforts[spec.Model]
	switch {
	case !read || slices.Contains(levels, spec.Effort):
		return nil
	case len(levels) == 0:
		return d.refuse(fleet.ErrorUnsupported, "model %q takes no effort level", plain(spec.Model, 120))
	}
	return d.refuse(fleet.ErrorUnsupported, "the model %q does not take the effort level %q; it takes %s",
		plain(spec.Model, 120), plain(spec.Effort, 120), plain(strings.Join(levels, ", "), 200))
}

// checkCwd resolves the working folder. One that holds the session's guard or
// home, or the guard the next start copies, is refused (ADR 805 § 6).
func (d *Driver) checkCwd(cwd fleet.AbsolutePath) (string, error) {
	if !filepath.IsAbs(string(cwd)) {
		return "", d.refuse(fleet.ErrorInvalid, "cwd: %q is not an absolute path", string(cwd))
	}
	r := sandbox.ResolvePath(string(cwd))
	if fi, err := os.Stat(r); err != nil || !fi.IsDir() {
		return "", d.refuse(fleet.ErrorInvalid, "cwd %q is not a directory", string(cwd))
	}
	if sandbox.CoversAny([]string{r}, []string{d.stateDir}) || sandbox.CoversAny([]string{d.stateDir}, []string{r}) {
		return "", d.refuse(fleet.ErrorInvalid, "cwd %q contains, or lies in, this service's state directory, which holds each session's guard and home", string(cwd))
	}
	if sandbox.CoversAny([]string{r}, d.guard.Through()) {
		return "", d.refuse(fleet.ErrorInvalid, "the session could write its own guard: keep the guard's files outside the working folder")
	}
	return r, nil
}

// callerEnv is what the create and this machine add to a session's environment,
// or why the create is refused. A machine entry for a reserved name is left out:
// it was declared for other runtimes.
func (d *Driver) callerEnv(spec fleet.SessionSpec) (map[string]string, error) {
	if err := sessionenv.CheckEnv(spec.Env); err != nil {
		return nil, d.refuse(fleet.ErrorInvalid, "%s", err.Error())
	}
	for name := range spec.Env {
		if reserved(name) {
			return nil, d.refuse(fleet.ErrorInvalid, "env: %s is reserved on the %s runtime, which sets it itself or keeps it from its sessions", name, d.runtime)
		}
	}
	env, notices, err := sessionenv.ProvisionReport(d.sessionEnv, spec, d.machine, d.runtime, "", reservedForMachine)
	if err != nil {
		if _, ok := err.(*fleet.Error); ok {
			return nil, err
		}
		return nil, d.refuse(fleet.ErrorInvalid, "%s", strings.TrimPrefix(err.Error(), "create: "))
	}
	for _, n := range notices {
		d.logf("%s: %s", d.runtime, n.String())
	}
	return env, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

func (d *Driver) create(ctx context.Context, spec fleet.SessionSpec, call string, humanRelay bool) (*session, error) {
	a, err := d.admit(ctx, spec, humanRelay)
	if err != nil {
		return nil, err
	}
	name := spec.Name
	if spec.Name != "" {
		// muster #926: numbered around a name another session answers to.
		var free bool
		if name, free = driver.ClaimNumbered(ctx, name); !free {
			return nil, d.refuse(fleet.ErrorConflict, "create: too many sessions already answer to %q", spec.Name)
		}
	}
	rec := record{Version: recordVersion, Cwd: string(spec.Cwd), Name: name,
		StartedAt: d.now().UTC().Truncate(time.Millisecond), Mode: fleet.PermissionModeState(a.mode),
		Start: &startRecord{Cwd: a.cwd, Model: spec.Model, Effort: spec.Effort,
			EnvNames: slices.Sorted(maps.Keys(spec.Env)), Sandbox: a.confine.asked()}}
	if a.confine != nil {
		rec.Version = confinedRecordVersion
	}
	if rec.Start.EnvNames == nil {
		rec.Start.EnvNames = []string{}
	}
	if spec.Prompt != "" {
		rec.Prompt = fleet.PromptPending("", "the prompt is written as the session's first message")
	}
	s := newSession(randomHex(16), rec)
	s.env = maps.Clone(spec.Env)
	if spec.Prompt != "" {
		s.opening, s.openedBy = true, call
	}
	// The record is written first: whatever is made after it, the next start of
	// the service can find and remove.
	if err := d.records.Save(s.key, s.rec); err != nil {
		return nil, d.storeFailed(err)
	}
	credential, err := d.credentials.Mint(d.runtime)
	if err != nil {
		d.logf("%s: a session's credential could not be made: %s", d.runtime, logtext.Text(bareCause(err), logMax))
		err = d.fail(fleet.ErrorUnreachable, true, "create: the session's credential could not be made")
	} else {
		err = d.start(ctx, s, a, credential)
	}
	if err != nil {
		credential.Drop()
		var refused *startError
		if errors.As(err, &refused) {
			err = &fleet.Error{Kind: refused.kind, Machine: d.machine, Message: "create: " + refused.text}
		} else if ctx.Err() != nil {
			err = &driver.StepTimeout{Step: "starting the agent and proving its guard", Err: ctx.Err()}
		}
		s.unlink()
		if terr := d.tearDown(s.key); terr != nil {
			d.logf("%s: what a refused create started could not be confirmed stopped; the next start of the service tries again: %s",
				d.runtime, logtext.Text(bareCause(terr), logMax))
		}
		return nil, err
	}
	credential.Keep()
	// The prompt is the first message: nobody can find the session before this call
	// holds its turn at writing.
	var release func()
	if spec.Prompt != "" {
		release, _ = s.hold(context.Background())
	}
	d.mu.Lock()
	d.sessions[s.record().ID] = s
	d.wg.Add(1)
	d.mu.Unlock()
	s.mu.Lock()
	s.told = true // the creation says the state
	s.mu.Unlock()
	d.announce(s.record(), fleet.EventSessionCreated, d.describe(s))
	go d.watch(s)
	d.probeSoon()
	if release != nil {
		d.wg.Add(1) // the create itself is counted until it returns
		go func() {
			defer d.wg.Done()
			d.openWith(s, spec.Prompt, release)
		}()
	}
	return s, nil
}

func (d *Driver) storeFailed(err error) error {
	d.logf("%s: a session's record or folder could not be written: %s", d.runtime, logtext.Text(bareCause(err), logMax))
	return d.fail(fleet.ErrorUnreachable, true, "create: the session's record could not be written")
}

// fileURL is path as the agent's configuration names a plugin.
func fileURL(path string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}

// prepared is what of a session's folders its start needs, and what its agent was
// started with.
type prepared struct {
	receipt, nonce string
	// sandbox is what the agent was started in, nil for none.
	sandbox *fleet.SandboxState
	env     *envRecord
}

// prepare writes the session's folders: the home, the guard written fresh with
// this start's nonce, and the configuration that names it. It is done for every
// start of the session's agent, so what the start before wrote, and whatever the
// session's tools did to it, goes first.
func (d *Driver) prepare(dir string, preApproved bool, tool string) (prepared, error) {
	if d.profile.harness {
		return d.prepareDeepseek(dir, preApproved)
	}
	var p prepared
	home := filepath.Join(dir, homeName)
	configDir := filepath.Join(home, "config", "opencode")
	// The home is the session's to write: a link it put in the place of a folder
	// is removed, so that nothing is written through it.
	for _, f := range []string{home, filepath.Join(home, "config")} {
		if fi, err := os.Lstat(f); err == nil && !fi.IsDir() {
			if err := os.Remove(f); err != nil {
				return p, err
			}
		}
	}
	for _, f := range []string{filepath.Join(dir, guardName), filepath.Join(dir, receiptName), configDir} {
		if err := privfs.RemoveAll(f); err != nil {
			return p, err
		}
	}
	folders := []string{dir, home, configDir, filepath.Join(dir, guardName), filepath.Join(dir, receiptName), filepath.Join(dir, keeperName)}
	for _, name := range homeFolders {
		folders = append(folders, filepath.Join(home, name))
	}
	for _, f := range folders {
		if err := privfs.MkdirAll(f); err != nil {
			return p, err
		}
	}
	plugin, err := d.guard.CopyTo(filepath.Join(dir, guardName, pluginName), 0o400)
	if err != nil {
		return p, err
	}
	p.nonce, p.receipt = randomHex(16), filepath.Join(dir, receiptName, receiptName)
	loader := filepath.Join(dir, guardName, loaderName)
	if err := privfs.WriteFile(loader, []byte(pluginloader.Source(fileURL(plugin), p.receipt, p.nonce))); err != nil {
		return p, err
	}
	cfg, err := sessionConfig(fileURL(loader), preApproved, tool)
	if err != nil {
		return p, err
	}
	if err := privfs.WriteFile(filepath.Join(configDir, "opencode.json"), cfg); err != nil {
		return p, err
	}
	// Read-only, so the agent installs no packages into it: a first start then
	// takes a second where it took over two minutes with no network (measured).
	return p, os.Chmod(configDir, 0o500)
}

// masks are the values a session's journal may not hold: everything that was put
// into its environment from outside, and its listener's password. A value that is
// spelled another way inside JSON is given both ways.
func masks(env map[string]string) []keeper.Mask {
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	slices.Sort(names)
	var out []keeper.Mask
	for _, name := range names {
		value := env[name]
		if value == "" {
			continue
		}
		out = append(out, keeper.Mask{Name: name, Value: value})
		if raw, err := json.Marshal(value); err == nil && string(raw[1:len(raw)-1]) != value {
			out = append(out, keeper.Mask{Name: name, Value: string(raw[1 : len(raw)-1])})
		}
	}
	return out
}

// said reports whether got, read from the journal, is want: the journal shows a
// value that was also put into the environment under its variable's name.
func said(got, want string, hidden []keeper.Mask) bool {
	if got == want {
		return true
	}
	for _, m := range hidden {
		if len(m.Value) >= 8 {
			want = strings.ReplaceAll(want, m.Value, "[secret:"+m.Name+"]")
		}
	}
	return got == want
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// launch writes the session's folders and starts its agent under a keeper, with
// the environment a session gets. It returns the run, what of the folders proves
// the guard, and the values the journal may not hold.
func (d *Driver) launch(key string, a admission, tool toolStart, credential string) (*keeper.Handle, prepared, []keeper.Mask, error) {
	dir := d.sessionDir(key)
	p, err := d.prepare(dir, a.preApproved(), tool.record.Name)
	if err != nil {
		var refused *startError
		if errors.As(err, &refused) {
			return nil, p, nil, refused
		}
		return nil, p, nil, d.storeFailed(err)
	}
	env := d.profile.baseEnv(filepath.Join(dir, homeName), d.path)
	secrets := map[string]string{}
	for k, v := range a.env {
		env[k], secrets[k] = v, v
	}
	if !d.profile.harness {
		secrets[passwordEnv] = randomHex(24)
		env[passwordEnv] = secrets[passwordEnv]
		if env[inlineEnv], err = inlineConfig(env[inlineEnv]); err != nil {
			return nil, p, nil, refusal("%s", err.Error())
		}
		exemptLoopback(env)
	}
	if credential != "" {
		env[sessioncred.EnvName] = credential
	}
	if tool.token != "" {
		secrets[tokenMask] = tool.token
	}
	hidden := masks(secrets)

	argv := append([]string{d.binary}, d.profile.args...)
	if a.confine != nil {
		plan, more := d.plan(a.confine, dir, credential)
		if argv, err = plan.WrapInline(argv); err != nil {
			d.logf("%s: a session's sandbox could not be prepared: %s", d.runtime, logtext.Text(err.Error(), logMax))
			return nil, p, nil, refusal("the sandbox could not be prepared")
		}
		maps.Copy(env, more)
		p.sandbox = plan.State()
	}
	keeperDir := filepath.Join(dir, keeperName)
	// After the sandbox's own variables, so the record names them too.
	p.env = d.startedWith(env)
	h, err := keeper.Start(keeper.StartOptions{Dir: keeperDir, Socket: keeper.SocketPath(d.stateDir, keeperDir),
		Argv: argv, Env: envList(env), WorkDir: a.cwd,
		Mask: hidden, Slice: d.slice, Exe: sandbox.Launcher(), Config: d.limits.journal})
	if err != nil {
		d.logf("%s: a session's agent could not be started: %s", d.runtime, logtext.Text(err.Error(), logMax))
		return nil, p, nil, refusal("the agent could not be started")
	}
	return h, p, hidden, nil
}

// join connects to the keeper that was just started and folds what it has.
func (d *Driver) join(ctx context.Context, s *session) (*link, error) {
	cl, err := attach(filepath.Join(d.sessionDir(s.key), keeperName), "", 0)
	if err != nil {
		return nil, err
	}
	return d.connect(ctx, s, cl)
}

// configOption is one setting a new session offers, as the protocol describes it:
// options may come in groups.
type configOption struct {
	ID       string         `json:"id"`
	Category string         `json:"category"`
	Options  []configChoice `json:"options"`
	// Current is the value the session has. It is not a string for every kind of
	// option.
	Current json.RawMessage `json:"currentValue"`
}

// current is the value the session has, "" where the agent does not say or it is
// not a word.
func (o configOption) current() string {
	var s string
	_ = json.Unmarshal(o.Current, &s)
	return s
}

type configChoice struct {
	Value string `json:"value"`
	// Name is what the agent calls the value (muster #997). Read as raw JSON, so
	// a value that is not a string costs that one name and not the whole answer.
	Name    json.RawMessage `json:"name,omitempty"`
	Options []configChoice  `json:"options"`
}

func offers(choices []configChoice, value string, hidden []keeper.Mask) bool {
	return slices.ContainsFunc(choices, func(c configChoice) bool {
		return (c.Value != "" && said(c.Value, value, hidden)) || offers(c.Options, value, hidden)
	})
}

// agentSays is what of its answer to `initialize` a start needs.
type agentSays struct {
	// closes: it takes a close of its session.
	closes bool
	// resume is how it takes a session up again: "resume", "load" or "".
	resume string
	// http: it takes a tool server over HTTP.
	http bool
}

// method is the request that takes a session up again, as resume names it.
var resumeMethods = map[string]string{"resume": "session/resume", "load": "session/load"}

// greet opens the protocol on a new link and judges the agent.
func (d *Driver) greet(ctx context.Context, l *link, hidden []keeper.Mask) (agentSays, error) {
	var says agentSays
	var hello struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession     bool `json:"loadSession"`
			McpCapabilities struct {
				HTTP bool `json:"http"`
			} `json:"mcpCapabilities"`
			SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
		AgentInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"agentInfo"`
	}
	if err := l.call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		// Neither files nor a terminal: the agent uses its own, which the guard sees.
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]string{"name": "muster", "title": "Muster", "version": fleet.SelfBuild().Short()},
	}, &hello); err != nil {
		return says, err
	}
	switch {
	case hello.ProtocolVersion != protocolVersion:
		return says, refusal("the agent does not speak version %d of the protocol", protocolVersion)
	case !said(hello.AgentInfo.Name, d.profile.agentName, hidden):
		return says, refusal("the binary is not the agent this profile is for")
	case !d.profile.noHandshakeVersion && !d.profile.supports(hello.AgentInfo.Version):
		return says, refusal("%s", d.profile.unsupported(hello.AgentInfo.Version).Problem)
	}
	caps := hello.AgentCapabilities
	_, says.closes = caps.SessionCapabilities["close"]
	says.http = caps.McpCapabilities.HTTP
	if _, ok := caps.SessionCapabilities["resume"]; ok {
		says.resume = "resume"
	} else if caps.LoadSession {
		says.resume = "load"
	}
	return says, nil
}

// stepError turns a failed step of a start into the service's own words: what the
// agent said is not repeated. outer is the context the step's bound is inside.
func stepError(outer context.Context, l *link, err error, what string) error {
	var refused *startError
	switch {
	case outer.Err() != nil:
		return outer.Err()
	case errors.As(err, &refused):
		return refused
	case errors.Is(err, errAgentGone):
		var exit *keeper.Exit
		if l != nil {
			exit = l.ended()
		}
		return refusal("the agent stopped while %s (%s)", what, exitText(exit))
	case errors.Is(err, context.DeadlineExceeded):
		return refusal("the agent did not answer in time while %s", what)
	}
	return refusal("the agent refused while %s", what)
}

// chooseModel sets the session's model, one of those the session offers, and
// returns what the session offers then.
func chooseModel(ctx context.Context, l *link, sessionID string, options []configOption, model string, hidden []keeper.Mask) ([]configOption, error) {
	if model == "" {
		return options, nil
	}
	o, found := modelSetting(options)
	if !found {
		return options, refusal("the agent offers no choice of model")
	}
	if !offers(o.Options, model, hidden) {
		return options, &startError{kind: fleet.ErrorInvalid, text: fmt.Sprintf("model %q is not one the agent lists", plain(model, 120))}
	}
	return setOption(ctx, l, sessionID, options, o.ID, model)
}

// chooseEffort sets the session's effort level, one of those its model takes, and
// returns what the session offers then.
func chooseEffort(ctx context.Context, l *link, sessionID string, options []configOption, effort string, hidden []keeper.Mask) ([]configOption, error) {
	if effort == "" {
		return options, nil
	}
	o, found := effortSetting(options)
	if !found || !offers(o.Options, effort, hidden) {
		return options, refusal("the session's model does not take the effort level %q", plain(effort, 120))
	}
	return setOption(ctx, l, sessionID, options, o.ID, effort)
}

// setOption sets one setting of a session. The answer is the whole of what the
// session offers then; an agent that sends none leaves what was known.
func setOption(ctx context.Context, l *link, sessionID string, before []configOption, id, value string) ([]configOption, error) {
	var got struct {
		ConfigOptions []configOption `json:"configOptions"`
	}
	if err := l.call(ctx, "session/set_config_option",
		map[string]any{"sessionId": sessionID, "configId": id, "value": value}, &got); err != nil {
		return before, err
	}
	if len(got.ConfigOptions) == 0 {
		return before, nil
	}
	return got.ConfigOptions, nil
}

// opened is a started agent's new session whose guard is proved.
type opened struct {
	link    *link
	says    agentSays
	id      string
	options []configOption
	tool    toolStart
	hidden  []keeper.Mask
	// ctx bounds what is left of the start, and done releases it.
	ctx  context.Context
	done context.CancelFunc
}

// openSession starts an agent and takes it to a new session whose guard is proved
// (ADR 805 § 6). No prompt is written. outer is what the start's own bound is
// inside, credential the file of the session's own, "" for none. The caller tears
// down after an error, and calls done without one.
func (d *Driver) openSession(outer context.Context, s *session, a admission, tool toolStart, credential string) (o opened, err error) {
	h, p, hidden, err := d.launch(s.key, a, tool, credential)
	if err != nil {
		return o, err
	}
	if err := d.change(s, false, func(r *record) { r.Server, r.Run, r.Env, r.Sandbox = h.Run.Agent, h.Run.Run, p.env, p.sandbox }); err != nil {
		return o, d.storeFailed(err)
	}

	ctx, cancel := context.WithTimeout(outer, d.limits.start)
	defer func() {
		if err != nil {
			cancel()
		}
	}()
	l, err := d.join(ctx, s)
	if err != nil {
		return o, stepError(outer, nil, err, "it was started")
	}
	says, err := d.greet(ctx, l, hidden)
	if err != nil {
		return o, stepError(outer, l, err, "it was started")
	}
	if !says.http {
		tool = tool.without(messagingNoHTTP)
	}

	var made struct {
		SessionID     string         `json:"sessionId"`
		ConfigOptions []configOption `json:"configOptions"`
	}
	if err := l.call(ctx, "session/new", map[string]any{"cwd": a.cwd, "mcpServers": tool.servers()}, &made); err != nil {
		return o, stepError(outer, l, err, "a session was opened")
	}
	if !isSessionID(made.SessionID) {
		return o, refusal("the agent named no usable session")
	}
	s.mu.Lock()
	s.view.Session, s.view.Tool = made.SessionID, tool.record.Name
	s.mu.Unlock()

	if err := d.proveGuard(ctx, p); err != nil {
		return o, stepError(outer, l, err, "its guard was looked for")
	}
	return opened{link: l, says: says, id: made.SessionID, options: made.ConfigOptions,
		tool: tool, hidden: hidden, ctx: ctx, done: cancel}, nil
}

// start starts a new session's agent, takes it to a session whose guard is proved
// and makes that the session of s. No prompt is written. The caller tears down
// after an error.
func (d *Driver) start(outer context.Context, s *session, a admission, credential *sessioncred.Pending) error {
	o, err := d.openSession(outer, s, a, d.toolFor(credential.Path()), credential.Path())
	if err != nil {
		return err
	}
	defer o.done()
	options, err := chooseModel(o.ctx, o.link, o.id, o.options, a.model, o.hidden)
	if err != nil {
		return stepError(outer, o.link, err, "the model was chosen")
	}
	options, err = chooseEffort(o.ctx, o.link, o.id, options, a.effort, o.hidden)
	if err != nil {
		return stepError(outer, o.link, err, "the effort level was chosen")
	}
	// The session is reported at the level asked for, so an answer that names
	// another one is a refusal.
	if set, found := effortSetting(options); found && a.effort != "" && set.current() != "" && !said(set.current(), a.effort, o.hidden) {
		return refusal("the agent says it has another effort level than the one that was asked for")
	}

	if d.find(o.id) != nil {
		return refusal("the agent gave the session the id of another one")
	}
	if err := credential.Bind(o.id); err != nil {
		return d.storeFailed(err)
	}
	s.mu.Lock()
	seen := s.view.atRest()
	s.mu.Unlock()
	if err := d.change(s, false, func(r *record) {
		r.ID, r.Closes, r.Resume, r.Tool = o.id, o.says.closes, o.says.resume, &o.tool.record
		r.Offers = offeredBy(options)
		r.Run, r.Cursor, r.View = seen.Run, seen.Seq, seen
	}); err != nil {
		return d.storeFailed(err)
	}
	s.mu.Lock()
	d.cameUp(s)
	s.mu.Unlock()
	return nil
}

// proveGuard waits for this start's receipt, written by the guard's loader. The
// agent says nothing of a plugin that did not load (measured), so without it the
// session would run unguarded.
func (d *Driver) proveGuard(ctx context.Context, p prepared) error {
	deadline := time.Now().Add(d.limits.receipt)
	for {
		got := readReceipt(p.receipt, p.nonce)
		switch {
		case got == receiptGuards:
			return nil
		case got == receiptWatches:
			if d.profile.harness {
				return refusal("the guard loaded and registered no final guard check, so it would check no tool call")
			}
			return refusal("the guard loaded and has no %s hook, so it would check no tool call", pluginloader.Hook)
		case time.Now().Before(deadline):
		case got == receiptStale:
			return refusal("the guard's receipt is not the one of this start")
		default:
			if d.profile.harness {
				return refusal("the guard did not load: the guard plugin must be required by the acp row's inject and register its final guard check")
			}
			return refusal("the guard did not load: the plugin must load on this agent and export exactly one function, which returns its hooks")
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// isSessionID bounds what becomes the session's id, which is part of an address.
func isSessionID(s string) bool {
	if s == "" || len(s) > 100 {
		return false
	}
	for _, c := range s {
		if c != '-' && c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}
