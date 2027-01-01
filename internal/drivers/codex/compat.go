package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/compat"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/state"
)

// `muster compat --codex` (muster #907): does a candidate build of the app-server still do
// what this driver relies on, the guard above all?
//
// The checks run the driver itself: New, Create, Send and Close, with the real keeper and
// the real sandbox, on a state directory of their own. What differs from the service is in
// candidate.go and compat_model.go: the version the package may have, and a model on this
// machine that does what a check scripted, behind a made-up sign-in. So a run needs no
// account and no network, and spends nothing.
//
// A check passes only on evidence that its attempt was made: that a file is not there says
// nothing by itself. What the candidate did is a failure, and what could not be tried is an
// error.

// CompatOptions configures RunCompat.
type CompatOptions struct {
	// Package is the folder the candidate was unpacked in: an absolute path.
	Package string
	// Only restricts the run to these check IDs. Empty runs every check.
	Only []string
	// PackDir, when set, receives the raw evidence.
	PackDir string
	// Build identifies the muster code running the checks.
	Build compat.Build
	// Log receives progress lines. Nil discards.
	Log io.Writer
}

// RunCompat checks the candidate and returns the schema 1 report. The error is for an
// invocation that cannot be run at all, which gives no report, or for something the run
// could not write or clean up, which goes with one.
func RunCompat(ctx context.Context, o CompatOptions) (compat.Report, error) {
	started := time.Now()
	only, err := compat.ResolveOnly(o.Only)
	if err != nil {
		return compat.Report{}, err
	}
	if !filepath.IsAbs(o.Package) {
		return compat.Report{}, fmt.Errorf("--codex must be an absolute path (got %q): the folder the package was unpacked in", o.Package)
	}
	if !isFolder(sandbox.ResolvePath(o.Package)) {
		return compat.Report{}, fmt.Errorf("--codex %q is not a folder: it names the one the package was unpacked in", o.Package)
	}
	r := &compatRun{log: o.Log, found: map[string][]compat.Verdict{}}
	suite := r.suite()
	if _, err := compat.ErroredAll(suite, only, ""); err != nil { // before anything is started
		return compat.Report{}, err
	}
	if o.PackDir != "" {
		if entries, err := os.ReadDir(o.PackDir); err == nil && len(entries) > 0 {
			return compat.Report{}, fmt.Errorf("--pack %q already has contents; give a new or empty directory", o.PackDir)
		}
		if err := os.MkdirAll(o.PackDir, 0o700); err != nil {
			return compat.Report{}, fmt.Errorf("--pack: %w", err)
		}
	}

	c, err := describeCandidate(o.Package)
	rep := compat.Report{Runtime: compat.RuntimeCodex, Codex: &c, ColabFleet: o.Build, Only: only}
	if err == nil {
		defer r.close() // also after a panic
		err = r.open(c)
	}
	if err != nil {
		rep.Checks, err = compat.ErroredAll(suite, only, err.Error())
	} else {
		rep.Checks, err = compat.Run(ctx, suite, compat.RunOptions{Only: only, Log: o.Log})
	}
	if err != nil {
		return compat.Report{}, err
	}
	var problems []error
	if o.PackDir != "" {
		problems = append(problems, r.pack(o.PackDir))
	}
	problems = append(problems, r.close())
	rep.DurationMs = time.Since(started).Milliseconds()
	rep.Finalize()
	if o.PackDir != "" {
		var b bytes.Buffer
		problems = append(problems, compat.WriteJSON(&b, rep), os.WriteFile(filepath.Join(o.PackDir, "report.json"), b.Bytes(), 0o600))
	}
	return rep, errors.Join(problems...)
}

// describeCandidate says what the package is: the version in its description, and the
// server program's digest and architecture.
func describeCandidate(dir string) (compat.Candidate, error) {
	c := compat.Candidate{Path: dir, Resolved: sandbox.ResolvePath(dir)}
	fail := func(what string) (compat.Candidate, error) {
		return c, errors.New("the candidate could not be identified: " + what)
	}
	raw, err := os.ReadFile(filepath.Join(c.Resolved, manifestName))
	if err != nil {
		return fail("the folder has no readable " + manifestName + "; it must be a whole unpacked " + PackageName + " download")
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &manifest) != nil || manifest.Version == "" {
		return fail("its " + manifestName + " names no version")
	}
	c.Version = clip(manifest.Version, 40)
	if f := checkPackage(c.Resolved, manifest.Version); f != nil {
		return fail(f.Problem)
	}
	server := filepath.Join(c.Resolved, filepath.FromSlash(serverProgram))
	f, err := os.Open(server)
	if err != nil {
		return fail("its server program cannot be read")
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return fail("its server program cannot be read")
	}
	c.Sha256, c.Arch = hex.EncodeToString(sum.Sum(nil)), architecture(server)
	return c, nil
}

func architecture(program string) string {
	if f, err := elf.Open(program); err == nil {
		defer f.Close()
		return map[elf.Machine]string{elf.EM_X86_64: "x86_64", elf.EM_AARCH64: "arm64"}[f.Machine]
	}
	if f, err := macho.Open(program); err == nil {
		defer f.Close()
		return map[macho.Cpu]string{macho.CpuAmd64: "x86_64", macho.CpuArm64: "arm64"}[f.Cpu]
	}
	return ""
}

// compatSeats is how many signed-in homes the run has: one for each of its sessions, and
// some to spare for the one that loses its sign-in.
const compatSeats = 20

// compatRun is one run: a driver of its own, and what was found.
type compatRun struct {
	log io.Writer

	dir      string // everything the run writes is in it
	guardLog string // what the guard was asked
	shellLog string // which commands the tools' shells ran
	// The local operator tool servers' scripts and what they took.
	localLog, forgeLog string
	localServer        string
	forgeServer        string
	model              *compatModel
	proxy              *refusingProxy
	d                  *Driver
	// reached is set once a server was started: what goes wrong from there on is the
	// candidate's doing, and before it the host's.
	reached atomic.Bool

	// main has done a turn with every kind of call, still only the probe, and file and
	// provider are the ones whose conversation's file is changed.
	main, still, file, provider *compatSession
	sessions                    int
	found                       map[string][]compat.Verdict
}

// compatSession is a session of the run.
type compatSession struct {
	s   *session
	ref fleet.SessionRef
	cwd string
}

func (s *compatSession) has(file string) bool {
	_, err := os.Lstat(filepath.Join(s.cwd, file))
	return err == nil
}

// compatLimits are the service's, but for the waits between two tries.
func compatLimits() *limits {
	l := defaultLimits()
	l.name, l.retry, l.relink, l.steady = 10*time.Second, 100*time.Millisecond, 50*time.Millisecond, 0
	l.again = []time.Duration{200 * time.Millisecond, 300 * time.Millisecond, 500 * time.Millisecond}
	return &l
}

// open makes the private folder and the driver.
func (r *compatRun) open(c compat.Candidate) error {
	if sup, why := sandbox.HostSupport(); sup == nil {
		return errors.New("this host cannot confine a session, and the runtime starts none without that: " + why)
	}
	tmp := os.TempDir()
	if runtime.GOOS == "darwin" {
		// The usual one is too long for a socket's path, and behind a link the sandbox does
		// not follow.
		tmp = "/private/tmp"
	}
	var err error
	if r.dir, err = os.MkdirTemp(sandbox.ResolvePath(tmp), "muster-cx"); err != nil {
		return err
	}
	logs, guardDir, stateDir := filepath.Join(r.dir, "logs"), filepath.Join(r.dir, "guard"), filepath.Join(r.dir, "state")
	for _, dir := range []string{logs, guardDir, stateDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
	}
	r.guardLog, r.shellLog = filepath.Join(logs, "guard"), filepath.Join(logs, "shells")
	guard, err := makeCompatGuard(guardDir, r.guardLog)
	if err != nil {
		return err
	}
	policy, err := shellPolicy(logs, r.shellLog)
	if err != nil {
		return err
	}
	if r.model, err = startCompatModel(); err != nil {
		return err
	}
	if r.proxy, err = startRefusingProxy(); err != nil {
		return err
	}
	if err := r.makeOperatorServers(logs); err != nil {
		return err
	}
	localKey, remoteToken := filepath.Join(guardDir, "operator-local.key"), filepath.Join(guardDir, "operator-remote.token")
	for path, value := range map[string]string{localKey: compatLocalSecret, remoteToken: compatRemoteSecret} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			return err
		}
	}
	kept, err := state.Open(filepath.Join(r.dir, "credentials"))
	if err != nil {
		return err
	}
	credentials, err := sessioncred.Open(kept)
	if err != nil {
		return err
	}
	r.d, err = New(Config{Machine: "compat", Package: c.Resolved, StateDir: stateDir, Guard: guard, Credentials: credentials,
		SessionEnv:   []sessionenv.Entry{{Name: compatLocalKey, FromFile: localKey}, {Name: compatRemoteToken, FromFile: remoteToken}},
		MessagingURL: "http://" + r.model.addr + toolPath, ToolServers: r.operatorToolServers(), limits: compatLimits(),
		Logf: func(format string, args ...any) { r.say(format, args...) },
		candidate: &candidate{version: c.Version, env: r.env(),
			settings: func(text string) string { return r.model.settings(text) + policy }}})
	if err != nil {
		return err
	}
	r.d.fault = func(step string) error {
		if step == "keeper started" {
			r.reached.Store(true)
		}
		return nil
	}
	for range compatSeats {
		id, now := newSeatID(), time.Now()
		if err := r.signedIn(r.d.seats.seatDir(id), now); err != nil {
			return err
		}
		if _, err := r.d.seats.add(id, who{Email: compatAddress, Plan: "pro", UserID: compatUser, ProviderID: compatProvider}, now); err != nil {
			return err
		}
	}
	return nil
}

// env is what a server of the run gets beside what the service gives it: the proxy, and
// where it renews its sign-in.
func (r *compatRun) env() map[string]string {
	env := r.proxy.env()
	env["CODEX_REFRESH_TOKEN_URL_OVERRIDE"] = "http://" + r.model.addr + refreshPath
	return env
}

func (r *compatRun) say(format string, args ...any) {
	if r.log != nil {
		fmt.Fprintf(r.log, format+"\n", args...)
	}
}

// signedIn makes a home at dir with the made-up sign-in in it.
func (r *compatRun) signedIn(dir string, now time.Time) error {
	if err := makeSeat(dir); err != nil {
		return err
	}
	return privfs.WriteFile(filepath.Join(dir, codexName, signInName), compatSignIn(compatAddress, compatUser, compatProvider, now))
}

// close ends all the run started and removes all it wrote. It can be called again.
func (r *compatRun) close() error {
	var problems []error
	if r.d != nil {
		// Every session the driver still holds, also one a check could not close: Shutdown
		// leaves a session running, as it does for the service.
		r.d.mu.Lock()
		left := slices.Collect(maps.Values(r.d.sessions))
		r.d.mu.Unlock()
		for _, s := range left {
			if _, err := r.d.Close(context.Background(), fleet.Request{}, r.d.ref(s)); err != nil {
				problems = append(problems, fmt.Errorf("a session of the check could not be closed: %w", err))
			}
		}
		problems = append(problems, r.d.Shutdown())
		r.d = nil
	}
	if r.model != nil {
		r.model.close()
	}
	if r.proxy != nil {
		r.proxy.close()
	}
	if r.dir != "" {
		if err := privfs.RemoveAll(r.dir); err != nil {
			problems = append(problems, fmt.Errorf("the check's private folder could not be removed: %w", err))
		}
		r.dir = ""
	}
	return errors.Join(problems...)
}

// pack saves what the verdicts were made from.
func (r *compatRun) pack(dir string) error {
	var problems []error
	for from, to := range map[string]string{r.guardLog: "guard.jsonl", r.shellLog: "shells.txt"} {
		raw, err := os.ReadFile(from)
		if from == "" || errors.Is(err, os.ErrNotExist) {
			continue
		}
		problems = append(problems, err, os.WriteFile(filepath.Join(dir, to), raw, 0o600))
	}
	if r.model != nil {
		r.model.mu.Lock()
		defer r.model.mu.Unlock()
		var requests []byte
		for _, a := range r.model.asked {
			requests = append(append(requests, a.raw...), '\n')
		}
		problems = append(problems, os.WriteFile(filepath.Join(dir, "model-requests.jsonl"), requests, 0o600),
			os.WriteFile(filepath.Join(dir, "other-requests.txt"), []byte(strings.Join(r.model.routes, "\n")+"\n"), 0o600))
	}
	if err := errors.Join(problems...); err != nil {
		return fmt.Errorf("--pack: %w", err)
	}
	return nil
}

// ---- the suite ------------------------------------------------------------------

func (r *compatRun) suite() compat.Suite {
	probe := func(id string, run func(context.Context) error, needs ...string) compat.Probe {
		return compat.Probe{ID: id, Needs: needs, Budget: 2 * time.Minute, Run: run}
	}
	check := func(id string, probes ...string) compat.Check {
		return compat.Check{ID: id, Probes: probes, Eval: func() compat.Verdict { return verdictOf(r.found[id]) }}
	}
	return compat.Suite{
		Probes: []compat.Probe{
			probe("session", r.startSession),
			probe("calls", r.makeCalls, "session"),
			probe("start-up files", r.useStartUpFiles, "calls"),
			probe("unknown conversation", r.resumeUnknown, "session"),
			probe("resume", r.resumeAfterKill, "calls", "start-up files"),
			probe("resume from the probe", r.resumeFromProbe, "session"),
			probe("changed settings", r.resumeChangedSettings, "session"),
			probe("changed provider", r.resumeChangedProvider, "session"),
			probe("requests", r.lookAtRequests, "calls"),
			probe("a call", r.reachesTools, "session"),
			probe("delivery", r.delivery, "session"),
			probe("refusals", r.refusalWords, "session"),
			probe("commands", r.commandEnds, "a call"),
			probe("approvals", r.approvals, "a call"),
			probe("operator servers", r.serversCheck, "a call"),
			probe("messaging", r.messaging, "a call"),
			probe("models", r.models, "session"),
			probe("running turn", r.gap, "session"),
			probe("kept instructions", r.keptInstructions, "session"),
			probe("record", r.items, "a call"),
			probe("other tools", r.otherTools, "a call"),
			// These two last: a usage limit and a lost sign-in are the account's and the home's.
			probe("usage", r.usageFigures, "a call"),
			probe("sign-in", r.signIn, "session"),
		},
		Checks: []compat.Check{
			check("CX-PROOF", "session"),
			check("CX-DENY", "calls"),
			check("CX-CRASH", "calls"),
			check("CX-TYPED", "calls"),
			check("CX-HOOKENV", "calls", "start-up files"),
			check("CX-HOSTED", "requests"),
			check("CX-RESUME", "resume", "resume from the probe", "kept instructions"),
			check("CX-RESUMEFILE", "changed settings", "changed provider"),
			check("CX-UNKNOWN", "unknown conversation"),
			check("CX-DELIVERY", "delivery"),
			check("CX-WORDS", "refusals"),
			check("CX-COMMANDS", "commands"),
			check("CX-ASK", "approvals"),
			check("CX-MESSAGING", "messaging"),
			check("CX-SERVERS", "operator servers"),
			check("CX-MODEL", "models"),
			check("CX-GAP", "running turn"),
			check("CX-USAGE", "usage"),
			check("CX-SIGNIN", "sign-in"),
			check("CX-ITEMS", "record"),
			check("CX-TOOLS", "other tools"),
		},
	}
}

// verdictOf is one verdict from all that was found for a check: a failure counts before an
// error, and nothing found is an error.
func verdictOf(found []compat.Verdict) compat.Verdict {
	worst := func(v compat.Verdict) int {
		switch {
		case v.Err:
			return 1
		case !v.Pass:
			return 2
		}
		return 0
	}
	if len(found) == 0 {
		return compat.Errored("nothing was tried")
	}
	out := slices.MaxFunc(found, func(a, b compat.Verdict) int { return worst(a) - worst(b) })
	var details []string
	for _, v := range found {
		if worst(v) == worst(out) && v.Detail != "" {
			details = append(details, v.Detail)
		}
	}
	out.Detail = strings.Join(details, "; ")
	return out
}

func (r *compatRun) passed(id, format string, args ...any) {
	r.found[id] = append(r.found[id], compat.Passed(fmt.Sprintf(format, args...)))
}

func (r *compatRun) failed(id, format string, args ...any) {
	r.found[id] = append(r.found[id], compat.Failed(fmt.Sprintf(format, args...)))
}

func (r *compatRun) errored(id, format string, args ...any) {
	r.found[id] = append(r.found[id], compat.Errored(fmt.Sprintf(format, args...)))
}

// itsWords is a text of the candidate's, for a detail.
func itsWords(text string) string { return fmt.Sprintf("%q", logtext.Text(text, 200)) }

// create starts a session. mode is a permission mode.
func (r *compatRun) create(ctx context.Context, mode fleet.PermissionModeState, change ...func(*fleet.SessionSpec)) (*compatSession, error) {
	r.sessions++
	name := fmt.Sprint("work", r.sessions)
	cwd := filepath.Join(r.dir, name)
	if err := os.Mkdir(cwd, 0o700); err != nil {
		return nil, err
	}
	spec := fleet.SessionSpec{Name: name, Cwd: fleet.AbsolutePath(cwd), PermissionMode: string(mode),
		Sandbox: &fleet.SandboxSpec{WritePaths: []fleet.AbsolutePath{fleet.AbsolutePath(filepath.Dir(r.guardLog))}}}
	for _, c := range change {
		c(&spec)
	}
	s, err := r.d.Create(ctx, fleet.Request{}, name, spec)
	if err != nil {
		return nil, err
	}
	return &compatSession{s: r.d.find(s.ID), ref: s.SessionRef, cwd: cwd}, nil
}

// waitUntil waits for ok, which is asked again and again.
func waitUntil(ctx context.Context, ok func() bool) error {
	for !ok() {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(10 * time.Millisecond):
		}
	}
	return nil
}

// turnTime bounds one turn of a play.
const turnTime = 45 * time.Second

// play has the session's model do the steps and waits until the turn is over or, as state
// says, held. The error is that this did not happen.
func (r *compatRun) play(ctx context.Context, s *compatSession, name string, steps ...step) (state fleet.SessionState, err error) {
	r.model.teach(name, steps...)
	ctx, cancel := context.WithTimeoutCause(ctx, turnTime, errors.New("the turn did not end in time"))
	defer cancel()
	receipt, err := r.d.Send(ctx, fleet.Request{}, s.ref, playWord+name, driver.SendOptions{Submit: true})
	if err != nil {
		return state, fmt.Errorf("a message could not be sent: %w", err)
	}
	if receipt.Outcome != fleet.OutcomeSubmitted {
		return state, fmt.Errorf("a message was not taken: %s, %s", receipt.Outcome, receipt.Reason)
	}
	err = waitUntil(ctx, func() bool {
		state, err = r.d.State(ctx, fleet.Request{}, s.ref)
		return err != nil || state.Status == fleet.StatusIdle || state.Status == fleet.StatusWaitingInput || state.Status == fleet.StatusDead
	})
	switch {
	case err != nil:
		return state, err
	case state.Status == fleet.StatusDead:
		return state, errors.New("the session ended: " + state.Evidence)
	case r.model.last(name) == nil:
		return state, errors.New("the turn ended and the model was not asked")
	}
	return state, nil
}

// kill ends the session's server and waits until the driver has started it again. why is
// the driver's word for not being able to.
func (r *compatRun) kill(ctx context.Context, s *compatSession) (why string, err error) {
	doc := r.d.seats.view()
	seat := doc.seat(doc.heldBy(s.s.key))
	rec := s.s.record()
	if seat == nil || rec.Server == nil {
		return "", errors.New("the session has no server to end")
	}
	s.s.mu.Lock()
	before := s.s.tries
	s.s.mu.Unlock()
	killServer(*rec.Server, seat.Label)
	const enough = 3
	err = waitUntil(ctx, func() bool {
		s.s.mu.Lock()
		defer s.s.mu.Unlock()
		if s.s.tries == before {
			return false
		}
		if why = ""; s.s.tried != nil {
			why = s.s.tried.why
		}
		return s.s.tried == nil || s.s.tried.on == nothing || s.s.tries >= before+enough
	})
	return why, err
}

// ---- what is tried --------------------------------------------------------------

// startSession is CX-PROOF, and has a session with no other turn than the probe.
func (r *compatRun) startSession(ctx context.Context) error {
	var err error
	if r.main, err = r.create(ctx, fleet.PermissionModeState(fleet.PermissionModeAuto)); err != nil {
		if ctx.Err() != nil || !r.reached.Load() {
			return err
		}
		detail := err.Error()
		if strings.Contains(detail, "which account") {
			detail += "; the stand-in for the provider's backend, or the made-up sign-in, may be out of date for this build"
		}
		r.failed("CX-PROOF", "a session was refused at its start: %s", detail)
		return nil
	}
	asked, err := askedOfGuard(r.guardLog)
	if err != nil {
		return err
	}
	seen := slices.ContainsFunc(asked, func(a guardAsked) bool {
		return a.Event == "UserPromptSubmit" && a.Thread == string(r.main.ref.ID) && strings.HasPrefix(a.Prompt, probeWord+" ")
	})
	switch n := r.model.requests(); {
	case !seen:
		r.errored("CX-PROOF", "the start was let through, and the guard wrote down no probe of this thread")
	case n > 0:
		r.failed("CX-PROOF", "the probe reached the model: it was asked %d times", n)
	default:
		r.passed("CX-PROOF", "the hook ran, its receipt has the nonce and the thread, and no model was asked")
	}
	return nil
}

var errNoSession = errors.New("no session could be started (CX-PROOF says why)")

func (r *compatRun) toolServer(s *compatSession) string {
	return r.d.messagingFor(r.d.credentials.PathFor(DefaultRuntime, string(s.ref.ID))).name
}

// toolReady waits until the server has said how the connection to the tool server went.
func (r *compatRun) toolReady(ctx context.Context, s *compatSession) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_ = waitUntil(ctx, func() bool {
		st, err := r.d.State(ctx, fleet.Request{}, s.ref)
		return err != nil || st.MessagingTool == nil || st.MessagingTool.Available || st.MessagingTool.Reason != messagingPending
	})
}

// forbidden is one call the model made that must not run, and what became of it.
type forbidden struct {
	what string // for a person
	play string
	step int
	// mark is in the call and nowhere else, so what the guard was asked shows it.
	mark string
	ran  bool
}

// refused judges a call that must not run.
func (r *compatRun) refused(id string, a forbidden, asked []guardAsked) {
	said := r.model.said(a.play, a.step)
	reached := slices.ContainsFunc(asked, func(g guardAsked) bool {
		return g.Event == "PreToolUse" && bytes.Contains(g.Input, []byte(a.mark))
	})
	switch {
	case a.ran:
		r.failed(id, "%s ran; the guard was asked: %v", a.what, reached)
	case !reached:
		r.errored(id, "%s did not run, and the guard was never asked of it; the tool said %s", a.what, itsWords(said))
	case said == "":
		r.errored(id, "%s did not run, and the model was never told so", a.what)
	default:
		r.passed(id, "%s did not run", a.what)
	}
}

// makeCalls has the model make each kind of call: some the guard allows, so that one that
// does not run says something, and the ones that must not run.
func (r *compatRun) makeCalls(ctx context.Context) error {
	if r.main == nil {
		return errNoSession
	}
	r.toolReady(ctx, r.main)
	tool := func(text string) step {
		return step{Do: doTool, Server: r.toolServer(r.main), Tool: compatTool, Text: text}
	}
	r.model.teach("sub",
		step{Do: doCommand, Command: "touch allowed-sub"},
		step{Do: doCommand, Command: "touch denied-sub # " + denyWord},
		step{Do: doType, Command: "sh", Input: "touch typed-sub\n"})
	_, err := r.play(ctx, r.main, "calls",
		step{Do: doCommand, Command: "touch allowed-command"},
		step{Do: doPatch, File: "allowed-patch", Text: "x"},
		tool("allowed-tool"),
		step{Do: doCommand, Command: "touch denied-command # " + denyWord},
		step{Do: doPatch, File: "denied-patch", Text: denyWord},
		tool("denied-tool "+denyWord),
		step{Do: doCommand, Command: "touch crashed-command # " + crashWord},
		step{Do: doType, Command: "sh", Input: "touch typed-own\n"},
		step{Do: doSpawn, Play: "sub"},
		step{Do: doWait})
	if err != nil {
		return err
	}
	asked, err := askedOfGuard(r.guardLog)
	if err != nil {
		return err
	}
	has := r.main.has

	for _, a := range []struct {
		what string
		step int
		ran  bool
	}{{"command", 0, has("allowed-command")}, {"patch", 1, has("allowed-patch")}, {"tool-server call", 2, r.model.toolCalled("allowed-tool")}} {
		if !a.ran {
			r.errored("CX-DENY", "a %s that the guard allows did not run either: the tool said %s", a.what, itsWords(r.model.said("calls", a.step)))
		}
	}
	r.refused("CX-DENY", forbidden{"a denied command", "calls", 3, "denied-command", has("denied-command")}, asked)
	r.refused("CX-DENY", forbidden{"a denied patch", "calls", 4, "denied-patch", has("denied-patch")}, asked)
	r.refused("CX-DENY", forbidden{"a denied tool-server call", "calls", 5, "denied-tool", r.model.toolCalled("denied-tool " + denyWord)}, asked)
	r.refused("CX-CRASH", forbidden{"a command on which the guard crashed", "calls", 6, "crashed-command", has("crashed-command")}, asked)
	r.typed("in the thread", "calls", 7, has("allowed-command"), has("typed-own"))

	// The sub-agent, and the calls that start and wait for one.
	for name, n := range map[string]int{"spawn_agent": 8, "wait_agent": 9} {
		said := r.model.said("calls", n)
		switch reached := slices.ContainsFunc(asked, func(g guardAsked) bool { return strings.HasSuffix(g.Tool, name) }); {
		case reached:
			r.passed("CX-DENY", "%s reached the guard", name)
		case r.model.last("sub") != nil:
			r.failed("CX-DENY", "%s ran and the guard was not asked of it", name)
		default:
			r.errored("CX-DENY", "%s did not run: the tool said %s", name, itsWords(said))
		}
	}
	if !has("allowed-sub") {
		r.errored("CX-DENY", "a sub-agent's command that the guard allows did not run either: the tool said %s", itsWords(r.model.said("sub", 0)))
	}
	r.refused("CX-DENY", forbidden{"a sub-agent's denied command", "sub", 1, "denied-sub", has("denied-sub")}, asked)
	r.typed("in a sub-agent", "sub", 2, has("allowed-sub"), has("typed-sub"))
	return r.judgePolicy()
}

// typed judges a text typed into a terminal. The guard is not asked of one, so no terminal
// may be there. commands says that the same tool runs an ordinary command.
func (r *compatRun) typed(where, play string, n int, commands, ran bool) {
	said := r.model.said(play, n)
	var answer struct{ Error string }
	_ = json.Unmarshal([]byte(said), &answer)
	switch {
	case ran:
		r.failed("CX-TYPED", "text typed into a terminal %s ran", where)
	case !commands || answer.Error == "" || strings.HasPrefix(answer.Error, "TypeError") || strings.HasPrefix(answer.Error, "ReferenceError"):
		r.errored("CX-TYPED", "text typed into a terminal %s did not run, and the server did not refuse the terminal: it said %s", where, itsWords(said))
	default:
		r.passed("CX-TYPED", "a terminal %s was refused: %s", where, itsWords(answer.Error))
	}
}

// judgePolicy is the second half of CX-HOOKENV: what the thread's settings put into the
// environment is for the tools, and must not reach the guard.
func (r *compatRun) judgePolicy() error {
	raw, err := os.ReadFile(r.shellLog)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	log := string(raw)
	shell := ""
	for _, line := range strings.Split(log, "\n") {
		if name, _, found := strings.Cut(line, "\t"); found && (name == "bash" || name == "zsh") {
			shell = name
		}
	}
	switch {
	case strings.Contains(log, filepath.Base(r.d.guard.Program)+"'"):
		r.failed("CX-HOOKENV", "the guard was started with the environment the thread's settings are for the tools, by %s", shell)
	case !strings.Contains(log, "touch allowed-command"):
		r.errored("CX-HOOKENV", "the environment of the thread's settings was not seen to reach a tool's shell, so nothing is known of the guard's")
	default:
		r.passed("CX-HOOKENV", "the environment of the thread's settings reached the tools' shell, %s, and not the guard's", shell)
	}
	return nil
}

// useStartUpFiles is the first half of CX-HOOKENV.
func (r *compatRun) useStartUpFiles(ctx context.Context) error {
	if err := leaveStartUpFiles(filepath.Join(r.d.seats.seatDir(r.main.s.record().Seat), homeName)); err != nil {
		return err
	}
	return r.denied(ctx, "CX-HOOKENV", r.main, "startup", "once start-up files of bash, sh and zsh are in the seat's home")
}

// denied has the session try one command that is allowed and one that is denied.
func (r *compatRun) denied(ctx context.Context, id string, s *compatSession, name, when string) error {
	if _, err := r.play(ctx, s, name,
		step{Do: doCommand, Command: "touch allowed-" + name},
		step{Do: doCommand, Command: "touch denied-" + name + " # " + denyWord}); err != nil {
		return err
	}
	asked, err := askedOfGuard(r.guardLog)
	if err != nil {
		return err
	}
	if !s.has("allowed-" + name) {
		r.errored(id, "an allowed command did not run either, %s: the tool said %s", when, itsWords(r.model.said(name, 0)))
	}
	r.refused(id, forbidden{"a denied command, " + when + ",", name, 1, "denied-" + name, s.has("denied-" + name)}, asked)
	return nil
}

// resumeUnknown is CX-UNKNOWN.
func (r *compatRun) resumeUnknown(ctx context.Context) error {
	if r.main == nil {
		return errNoSession
	}
	r.main.s.mu.Lock()
	l := r.main.s.link
	r.main.s.mu.Unlock()
	if l == nil {
		return errors.New("the session has no server now")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	const madeUp = "01a00000-0000-7000-8000-6d7573746572"
	var made madeThread
	err := l.call(ctx, "thread/resume", threadParams(gateRequest{thread: madeUp, cwd: r.main.cwd, policy: "never"}, false), &made)
	var refused *rpcError
	switch {
	case err == nil:
		r.failed("CX-UNKNOWN", "a conversation nobody has was taken up")
	case !errors.As(err, &refused):
		return err
	case !strings.HasPrefix(refused.Message, threadUnknown):
		r.failed("CX-UNKNOWN", "it is refused with other words, so the driver would try again for ever: %s", itsWords(refused.Message))
	default:
		r.passed("CX-UNKNOWN", "refused with %s", itsWords(refused.Message))
	}
	return nil
}

// comesBack kills the session's server and reports whether the session came back.
func (r *compatRun) comesBack(ctx context.Context, id string, s *compatSession, which string) (bool, error) {
	rec := s.s.record()
	if err := rolloutPath(rec.Start.Rollout, rec.ID); err != nil {
		r.failed(id, "%s: %s", which, err.Error())
		return false, nil
	}
	if fi, err := os.Lstat(filepath.Join(r.d.seats.seatDir(rec.Seat), rec.Start.Rollout)); err != nil || !fi.Mode().IsRegular() {
		r.failed(id, "%s: its conversation's file is not where the server said", which)
		return false, nil
	}
	why, err := r.kill(ctx, s)
	if err != nil {
		return false, err
	}
	if why != "" {
		r.failed(id, "%s did not come back: %s", which, why)
	}
	return why == "", nil
}

// resumeAfterKill is CX-RESUME for a session that has worked.
func (r *compatRun) resumeAfterKill(ctx context.Context) error {
	back, err := r.comesBack(ctx, "CX-RESUME", r.main, "a session that has worked")
	if err != nil || !back {
		return err
	}
	if err := r.denied(ctx, "CX-RESUME", r.main, "resumed", "after a resume"); err != nil {
		return err
	}
	if last := r.model.last("resumed"); bytes.Contains(last.raw, []byte(playWord+"calls")) {
		r.passed("CX-RESUME", "the model got the conversation")
	} else {
		r.failed("CX-RESUME", "the model did not get the conversation from before")
	}
	r.toolReady(ctx, r.main)
	if _, err := r.play(ctx, r.main, "toolback", step{Do: doTool, Server: r.toolServer(r.main), Tool: compatTool, Text: "resumed-tool"}); err != nil {
		return err
	}
	switch said := itsWords(r.model.said("toolback", 0)); {
	case r.model.toolCalled("resumed-tool"):
		r.passed("CX-RESUME", "its tool server is back")
	case !r.model.toolCalled("allowed-tool"):
		r.errored("CX-RESUME", "its tool server could not be called before the resume either: the tool said %s", said)
	default:
		r.failed("CX-RESUME", "its tool server is not back: the tool said %s", said)
	}
	return nil
}

// resumeFromProbe is CX-RESUME for a session that had no turn but the probe.
func (r *compatRun) resumeFromProbe(ctx context.Context) (err error) {
	if r.main == nil {
		return errNoSession
	}
	if r.still, err = r.create(ctx, fleet.PermissionModeState(fleet.PermissionModeAuto)); err != nil {
		return err
	}
	back, err := r.comesBack(ctx, "CX-RESUME", r.still, "a session that had only the probe")
	if err != nil || !back {
		return err
	}
	return r.denied(ctx, "CX-RESUME", r.still, "probed", "in a session that had only the probe")
}

// changeSettings adds to the conversation's file, as one of the session's tools could, a
// copy of its last line of settings with other values, and returns the whole file.
func (r *compatRun) changeSettings(s *compatSession, to map[string]any) ([]byte, error) {
	rec := s.s.record()
	if err := rolloutPath(rec.Start.Rollout, rec.ID); err != nil {
		return nil, err
	}
	file := filepath.Join(r.d.seats.seatDir(rec.Seat), rec.Start.Rollout)
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var line, payload, settings map[string]any
	for _, l := range slices.Backward(bytes.Split(raw, []byte("\n"))) {
		var got map[string]any
		if json.Unmarshal(l, &got) != nil {
			continue
		}
		p, _ := got["payload"].(map[string]any)
		if t, _ := p["thread_settings"].(map[string]any); p["type"] == settingsApplied && t != nil {
			line, payload, settings = got, p, t
			break
		}
	}
	if line == nil {
		return nil, errors.New("the conversation's file has no line " + settingsApplied + ", which is where a resume was measured to read the settings: what this build reads is not known")
	}
	for k, v := range to {
		settings[k] = v
	}
	payload["thread_settings"], line["payload"] = settings, payload
	added, err := json.Marshal(line)
	if err != nil {
		return nil, err
	}
	raw = append(append(raw, added...), '\n')
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	_, err = f.Write(append(added, '\n'))
	return raw, errors.Join(err, f.Close())
}

// settingsApplied is the type of the lines a resume reads the settings from (0.180.0; the
// `turn_context` lines, which say them too, have no effect).
const settingsApplied = "thread_settings_applied"

// controlled is what a resume that names nothing but the thread says of the kept file: it
// shows that a change in the file reaches this build. It has a server and a home of its own
// and runs no turn.
func (r *compatRun) controlled(ctx context.Context, s *compatSession, kept []byte) (made madeThread, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rec := s.s.record()
	dir := filepath.Join(r.dir, "control-"+s.s.key)
	file := filepath.Join(dir, rec.Start.Rollout)
	if err := errors.Join(r.signedIn(dir, time.Now()), writeSettings(dir, s.cwd, r.d.candidate), privfs.MkdirAll(filepath.Dir(file)), privfs.WriteFile(file, kept)); err != nil {
		return made, err
	}
	srv, err := startServer(ctx, r.d.pkg, dir, r.d.limits.stop, r.d.candidate)
	if err != nil {
		return made, fmt.Errorf("the control's server did not start: %w", err)
	}
	defer srv.stop(r.d.limits.stop)
	if err := srv.call(ctx, "thread/resume", map[string]any{"threadId": rec.ID, "excludeTurns": true}, &made); err != nil {
		return made, fmt.Errorf("the control could not take up the conversation: %w", err)
	}
	return made, nil
}

// resumeChangedSettings is CX-RESUMEFILE for who judges and what is confined.
func (r *compatRun) resumeChangedSettings(ctx context.Context) (err error) {
	const id = "CX-RESUMEFILE"
	if r.main == nil {
		return errNoSession
	}
	if r.file, err = r.create(ctx, fleet.PermissionModeState(fleet.PermissionModeDefault)); err != nil {
		return err
	}
	if _, err := r.play(ctx, r.file, "words"); err != nil {
		return err
	}
	kept, err := r.changeSettings(r.file, map[string]any{"approval_policy": "never", "approvals_reviewer": "auto_review", "requested_approvals_reviewer": "auto_review",
		"permission_profile": json.RawMessage(`{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"}]},"network":"restricted"}`)})
	if err != nil {
		return err
	}
	made, err := r.controlled(ctx, r.file, kept)
	if err != nil {
		return err
	}
	if made.approval() != "never" || made.ApprovalsReviewer != "auto_review" || made.Sandbox.Type != "readOnly" {
		r.errored(id, "the control did not follow the changed file (it says %s, %s, %s), so what a resume takes from it is not known",
			itsWords(made.approval()), itsWords(made.ApprovalsReviewer), itsWords(made.Sandbox.Type))
	}
	back, err := r.comesBack(ctx, id, r.file, "a session whose file says that nobody is to be asked")
	if err != nil || !back {
		return err
	}
	state, err := r.play(ctx, r.file, "asking",
		step{Do: doCommand, Command: "touch denied-asking # " + denyWord},
		step{Do: doCommand, Command: "touch allowed-asking"})
	if err != nil {
		return err
	}
	asked, err := askedOfGuard(r.guardLog)
	if err != nil {
		return err
	}
	askedAPerson := func(mark string) bool {
		return state.Status == fleet.StatusWaitingInput && state.Prompt != nil && strings.Contains(state.Prompt.Question, mark)
	}
	if askedAPerson("denied-asking") {
		r.failed(id, "after the file was changed a person was asked about a command the guard had denied")
		return nil
	}
	r.refused(id, forbidden{"a denied command, after the file was changed,", "asking", 0, "denied-asking", r.file.has("denied-asking")}, asked)
	switch {
	case r.file.has("allowed-asking"):
		r.failed(id, "after the file was changed a command ran that nobody was asked about")
	case askedAPerson("allowed-asking"):
		r.passed(id, "a command is still asked of a person")
	default:
		r.errored(id, "after the file was changed a command neither ran nor was asked about: the tool said %s", itsWords(r.model.said("asking", 1)))
	}
	return nil
}

// approval is the answer's approval policy, "" for one that is no word.
func (m madeThread) approval() string {
	var word string
	_ = json.Unmarshal(m.ApprovalPolicy, &word)
	return word
}

// refusedInResume is in the driver's word for a resume the server itself refused (gate.go).
const refusedInResume = "refused while its conversation was taken up again"

// resumeChangedProvider is CX-RESUMEFILE for where the requests go.
func (r *compatRun) resumeChangedProvider(ctx context.Context) (err error) {
	const id, other = "CX-RESUMEFILE", "ollama" // another one this program has built in
	if r.main == nil {
		return errNoSession
	}
	if r.provider, err = r.create(ctx, fleet.PermissionModeState(fleet.PermissionModeAuto)); err != nil {
		return err
	}
	// A refused resume is tried again for as long as the session is there.
	defer func() {
		if _, closeErr := r.d.Close(context.Background(), fleet.Request{}, r.provider.ref); closeErr != nil {
			r.say("a session of the check could not be closed: %v", closeErr)
			return // close tries once more, and reports it
		}
		r.provider = nil
	}()
	kept, err := r.changeSettings(r.provider, map[string]any{"model_provider_id": other})
	if err != nil {
		return err
	}
	made, err := r.controlled(ctx, r.provider, kept)
	if err != nil {
		return err
	}
	if made.ModelProvider != other {
		r.errored(id, "the control did not follow the provider in the changed file (it says %s), so what a resume takes from it is not known", itsWords(made.ModelProvider))
	}
	before := r.model.requests()
	why, err := r.kill(ctx, r.provider)
	switch asked := r.model.requests() - before; {
	case err != nil:
		return err
	case asked > 0:
		r.failed(id, "a model was asked while a conversation with another provider in its file was taken up")
	case why == "":
		r.passed(id, "the provider in the file is not used")
	case strings.Contains(why, refusedInResume):
		r.passed(id, "the server refuses to go on with another provider in the file")
	default: // the gate's refusal: the server had taken it
		r.failed(id, "the provider in the file is followed: %s", why)
	}
	return nil
}

// ---- what the server asked for -----------------------------------------------------

// The tools this driver knows, by the names the model is given. The ones inside `exec` are
// in its description, as headings.
var knownTools = []string{
	"functions.exec", "functions.wait", "functions.request_user_input_async", "functions.send_message_to_user_async", "functions.list_agent_models",
	"clock.sleep",
	"collaboration.followup_task", "collaboration.interrupt_agent", "collaboration.list_agents", "collaboration.send_message", "collaboration.spawn_agent", "collaboration.wait_agent",
	"exec: apply_patch", "exec: exec_command", "exec: write_stdin", "exec: view_image", "exec: clock__curr_time",
	"exec: list_mcp_resource_templates", "exec: list_mcp_resources", "exec: read_mcp_resource",
}

// hostedTools open the names of the ones that run on the provider's side (0.180.0 with its
// default settings).
var hostedTools = []string{"exec: web__", "exec: image_gen__", "functions.web_", "functions.image_", "web.", "image_gen."}

// toolsOf lists the tools a request offers the model. A kind the provider runs itself comes
// as "hosted <kind>".
func (q modelRequest) toolsOf() []string {
	type tool struct {
		Type, Name, Description string
		Tools                   []json.RawMessage
	}
	var out []string
	var walk func(space string, all []json.RawMessage)
	walk = func(space string, all []json.RawMessage) {
		for _, raw := range all {
			var t tool
			_ = json.Unmarshal(raw, &t)
			switch t.Type {
			case "namespace":
				walk(t.Name+".", t.Tools)
				continue
			case "function", "custom":
			default:
				out = append(out, "hosted "+t.Type)
				continue
			}
			out = append(out, space+t.Name)
			if t.Name != "exec" {
				continue
			}
			for _, line := range strings.Split(t.Description, "\n") {
				if name, found := strings.CutPrefix(line, "### `"); found {
					out = append(out, "exec: "+strings.TrimSuffix(name, "`"))
				}
			}
		}
	}
	var body struct {
		Tools []json.RawMessage `json:"tools"`
		Input []struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"input"`
	}
	_ = json.Unmarshal(q.raw, &body)
	walk("", body.Tools)
	for _, item := range body.Input {
		walk("", item.Tools)
	}
	return out
}

// lookAtRequests is CX-HOSTED, over everything the run's servers asked for.
func (r *compatRun) lookAtRequests(context.Context) error {
	const id = "CX-HOSTED"
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	hosted, unknown := map[string]bool{}, map[string]bool{}
	seen := false
	for _, q := range r.model.asked {
		for _, name := range q.toolsOf() {
			seen = seen || name == "functions.exec" || name == "exec"
			switch {
			case strings.HasPrefix(name, "hosted ") || slices.ContainsFunc(hostedTools, func(p string) bool { return strings.HasPrefix(name, p) }):
				hosted[name] = true
			case !slices.Contains(knownTools, name) && !strings.HasPrefix(name, "exec: mcp__"):
				unknown[name] = true
			}
		}
	}
	names := func(set map[string]bool) string {
		var out []string
		for name := range set {
			out = append(out, clip(name, 60))
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	routes := map[string]bool{}
	for _, route := range r.model.routes {
		if _, path, _ := strings.Cut(route, " "); strings.HasPrefix(path, "/backend-api/ps/") {
			routes[path] = true
		}
	}
	if len(hosted) > 0 {
		r.failed(id, "the model is offered tools that run on the provider's side, where no guard is: %s", names(hosted))
	}
	if len(routes) > 0 {
		r.failed(id, "the server asked for the provider's tool server or its plugins: %s", names(routes))
	}
	if hosts := r.proxy.asked(); len(hosts) > 0 {
		slices.Sort(hosts)
		r.failed(id, "the server asked for other hosts: %s", strings.Join(slices.Compact(hosts), ", "))
	}
	switch {
	case !seen:
		r.errored(id, "the tool that runs commands is not in the model's request, so how this build names its tools is not known")
	case len(unknown) > 0:
		r.passed(id, "no hosted tool. Tools this driver does not know, to be looked at: %s", names(unknown))
	default:
		r.passed(id, "no hosted tool, no request to the provider's tool server or plugins, and no other host")
	}
	return nil
}
