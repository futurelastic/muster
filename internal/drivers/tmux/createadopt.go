package tmux

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
)

// muster #757: a create whose start call gave no answer keeps its idempotency
// key. A later call with that key looks for the session THIS create started and
// adopts it. Only a successful look that does not find it lets the key start
// again, under the recorded name, so the multiplexer itself refuses a second
// session if the first one arrives late. An adopted create never types the
// prompt, and says so.

const (
	// createSettleQuiet is how long after an unknown outcome an absent session is
	// not yet believed: a killed client's command can still be waiting in a
	// stalled server. One default call deadline.
	createSettleQuiet = defaultDeadlineMs * time.Millisecond

	// createFinishTimeout bounds the steps that follow a start, which run even
	// when the caller's own context ended just after it.
	createFinishTimeout = 10 * time.Second

	// createMarkVar is the variable that carries the mark of a create with no
	// login-shell wrap, whose command line otherwise holds nothing of its own.
	createMarkVar = "MUSTER_CREATE"

	// adoptedPromptEvidence is what an adopted create answers about its prompt.
	adoptedPromptEvidence = "the create ended before its prompt was handed over. This service will " +
		"not deliver it on its own; send it with input if the session still needs it"

	// forgottenPromptEvidence is what a repeat answers when a prompt was, or may
	// have been, carried and no record says what became of it.
	forgottenPromptEvidence = "what became of this create's prompt is no longer remembered"
)

// errStartUnsure marks the error of a start call after which the session was
// seen, or could not be ruled out, although the context was still alive.
var errStartUnsure = errors.New("the session may have started")

// startOutcome is what a failed start call says about the session.
type startOutcome int

const (
	// startFailed: nothing was started.
	startFailed startOutcome = iota
	// startDuplicate: the multiplexer already holds a session of that name.
	startDuplicate
	// startUnknown: the answer never arrived; the session may have started.
	startUnknown
)

// classifyStart sorts a failed start call. asked is whether the context was
// still alive when the call was made: one that had ended asks the multiplexer
// nothing.
func classifyStart(ctx context.Context, asked bool, err error) startOutcome {
	if !asked {
		return startFailed
	}
	var said strings.Builder
	said.WriteString(err.Error())
	var exitErr *exec.ExitError
	exited := errors.As(err, &exitErr)
	if exited {
		said.WriteByte('\n')
		said.Write(exitErr.Stderr)
	}
	words := strings.ToLower(said.String())
	switch {
	case strings.Contains(words, "duplicate session"):
		return startDuplicate
	// A command killed because its context ended surfaces as "signal: killed",
	// which is neither context.DeadlineExceeded nor context.Canceled, so the
	// test is on the context.
	case ctx.Err() != nil, errors.Is(err, errStartUnsure):
		return startUnknown
	// A client killed by a signal has no exit status of its own.
	case exited && exitErr.ProcessState != nil && exitErr.ExitCode() == -1:
		return startUnknown
	case strings.Contains(words, "server exited"), strings.Contains(words, "lost server"):
		return startUnknown
	}
	return startFailed
}

// createOutcomeUnknown is the retryable answer for a create whose session is
// neither known to be there nor known to be absent. wait is how long the caller
// should leave before asking again, zero to say nothing about it. askedNothing
// is whether this call asked the multiplexer to start nothing.
func (d *Driver) createOutcomeUnknown(why string, wait time.Duration, askedNothing bool) *fleet.Error {
	return &fleet.Error{
		Kind:   fleet.ErrorUnreachable,
		Reason: fleet.ReasonCreateOutcomeUnknown,
		Message: "create: " + why + ". Retry with the same idempotency key: " +
			"the retry finds the session if it started (§10)",
		Machine:      d.machine,
		Retryable:    true,
		RetryAfter:   wait,
		AskedNothing: askedNothing,
	}
}

// startedSession is a session a look found to be one of a key's own.
type startedSession struct {
	name    string
	created time.Time
	attempt idemAttempt
	// latest is whether attempt is the last one recorded under the key.
	latest bool
}

// lookForStarted looks for the session a pending record's attempts started. It
// has three answers: found; absent (nil, nil: the listing succeeded without it,
// and no server running is such an answer); and an error, which is not an answer
// at all.
//
// A session is an attempt's own only if a pane's start command holds its mark,
// so a renamed session is still found, and another session under the same name
// is never taken. An attempt with no mark (an older build) is matched by name
// and working directory.
func (d *Driver) lookForStarted(ctx context.Context, rec idemRecord) (*startedSession, error) {
	marked := false
	for _, a := range rec.Attempts {
		marked = marked || a.Mark != ""
	}
	if !marked {
		return d.lookByName(ctx, rec)
	}
	// Sessions are only ever made on this driver's own server.
	if d.server != "" {
		ctx = withServerTag(ctx, tagNamed)
	}
	rows, err := d.startCommands(ctx)
	if err != nil {
		return nil, fmt.Errorf("looking for the session: %w", err)
	}
	best := -1
	var hit startedSession
	for _, row := range rows {
		// The latest attempt whose session is there wins. A grouped view of a
		// session shows the same start command under another name, so of two
		// rows for one attempt the one under the attempt's own name is taken.
		for i := len(rec.Attempts) - 1; i >= 0; i-- {
			mark := rec.Attempts[i].Mark
			if mark == "" || !strings.Contains(row.command, mark) {
				continue
			}
			other := row.session
			if i > best || (i == best && row.session == rec.Attempts[i].Name) {
				other = hit.name
				best = i
				hit = startedSession{name: row.session, created: row.created, attempt: rec.Attempts[i], latest: i == len(rec.Attempts)-1}
			}
			if other != "" && other != hit.name {
				log.Printf("tmux: create: one idempotency key's start also shows under session %q, which is left as it is", other)
			}
			break
		}
	}
	if best < 0 {
		return nil, nil
	}
	return &hit, nil
}

// startedPane is one pane as a listing of start commands reports it.
type startedPane struct {
	session string
	created time.Time // zero when the multiplexer gave none
	command string
}

// startCommands lists every pane of one server, the one ctx is tagged for or the
// only one there is, with the command it was started with. A server that is not
// running has none; any other failure is no answer.
func (d *Driver) startCommands(ctx context.Context) ([]startedPane, error) {
	nonce := d.nonce()
	sep, end := nonce+"F", nonce+"R"
	// A start command holds newlines, so each row ends in its own separator.
	format := "#{session_name}" + sep + "#{session_created}" + sep + "#{pane_start_command}" + end
	out, err := d.run(ctx, d.bin, "list-panes", "-a", "-F", format)
	if err != nil {
		if noSessionsListed(err) {
			return nil, nil
		}
		return nil, err
	}
	rows := strings.Split(string(out), end)
	// Every row ends in the mark, so anything after the last one is a row cut
	// short: the answer is not all of it, and a session may be missing.
	if strings.TrimSpace(rows[len(rows)-1]) != "" {
		return nil, errors.New("the listing was cut short")
	}
	var panes []startedPane
	for _, row := range rows {
		fields := strings.SplitN(strings.TrimLeft(row, "\r\n"), sep, 3)
		if len(fields) != 3 {
			if strings.TrimSpace(row) != "" {
				return nil, errors.New("the listing was not in the form asked for")
			}
			continue
		}
		p := startedPane{session: fields[0], command: fields[2]}
		if secs, err := strconv.ParseInt(fields[1], 10, 64); err == nil && secs > 0 {
			p.created = time.Unix(secs, 0)
		}
		panes = append(panes, p)
	}
	return panes, nil
}

// lookByName is lookForStarted for a record with no mark.
func (d *Driver) lookByName(ctx context.Context, rec idemRecord) (*startedSession, error) {
	rows, err := d.enumerateRowsOf(ctx, driver.PassCreate, rec.Name)
	if err != nil {
		return nil, fmt.Errorf("looking for the session: %w", err)
	}
	for _, r := range rows {
		if r.muxName() != rec.Name {
			continue
		}
		// Corroborate on more than the name (§5.4): a recycled name with a
		// different working directory is a different session, and adopting
		// it would hand a caller something it never asked for.
		if rec.Cwd != "" && r.cwd != rec.Cwd {
			continue
		}
		hit := &startedSession{name: r.muxName(), created: r.created, latest: true}
		if n := len(rec.Attempts); n > 0 {
			hit.attempt = rec.Attempts[n-1]
		}
		return hit, nil
	}
	return nil, nil
}

// finishStarted records on the session what a later listing reads back from it.
// Each step is its own invocation: chaining them into new-session would fail the
// whole create over one rejected option. All are best effort, and setting one
// twice is harmless, which is what lets adoption repeat them.
func (d *Driver) finishStarted(ctx context.Context, name string, a idemAttempt) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createFinishTimeout)
	defer cancel()
	// muster #873: the session's own copy of its id. The copy in this service's
	// state is written before the session is asked for.
	if a.SessionID != "" {
		if _, err := d.run(ctx, d.bin, "set-option", "-t", name, sessionIDOption, a.SessionID); err != nil {
			log.Printf("tmux: create %q: could not record its id on it: %s", name, logtext.Text(err.Error(), logErrorMax))
		}
	}
	// muster #235: keep this session's pane around after its own process
	// exits, so reapExited (below, called from List) can capture why before
	// removing it. Without this, a pane and whatever it could have said about
	// its own exit vanish together the instant the process dies, and the
	// service can only ever record `closedBy: absent`. remain-on-exit is a
	// WINDOW option — targeting the session by name here scopes it to that
	// session's own (only) window, never global: this driver's multiplexer
	// server may host other tools' sessions too, and -g would silently change
	// their behaviour as well. A failure leaves the session to vanish with its
	// process.
	if _, err := d.run(ctx, d.bin, "set-option", "-t", name, "remain-on-exit", "on"); err != nil {
		log.Printf("tmux: create %q: could not enable remain-on-exit, its own exit will not be captured: %s", name, logtext.Text(err.Error(), logErrorMax))
	}
	// muster #236: mark this session as one this driver started. reapDeadRows
	// reads this back (managedSessionOption) before ever killing a dead pane: a
	// session sharing this multiplexer server that this driver did not start
	// must never carry it. A session option, not -g and not -p: it is inherited
	// by the session's own panes without touching anything else on the server.
	// A failure leaves the session un-owned, its dead pane never reaped.
	if _, err := d.run(ctx, d.bin, "set-option", "-t", name, managedSessionOption, "1"); err != nil {
		log.Printf("tmux: create %q: could not mark it as managed, its dead pane will never be reaped: %s", name, logtext.Text(err.Error(), logErrorMax))
	}
	// muster #269: record whether the remote-control flag really went on the
	// command line — not what the caller asked for, which a missing name can
	// silently turn into "no flag" (claudeCodeCommand). `off` is only ever
	// claimed from this fact, never from the request. Without it the session
	// simply makes no launch-based claim.
	if a.LaunchRemoteControl != "" {
		if _, err := d.run(ctx, d.bin, "set-option", "-t", name, launchRemoteControlOption, a.LaunchRemoteControl); err != nil {
			log.Printf("tmux: create %q: could not record its remote-control launch, `off` will not be claimed for it: %s", name, logtext.Text(err.Error(), logErrorMax))
		}
	}
	// muster #490: name the credential the session was started with, where the
	// session is (credentialOption). Only a session handed a credential of its
	// own needs one: an unset option reads as credentialDefault, so the common
	// create costs nothing extra. It fails toward the default: without it the
	// session's block is the ambient credential's.
	if a.Credential != "" && a.Credential != credentialDefault {
		if _, err := d.run(ctx, d.bin, "set-option", "-t", name, credentialOption, a.Credential); err != nil {
			log.Printf("tmux: create %q: could not record which credential it runs on, its quota will be tracked with the ambient one: %s", name, logtext.Text(err.Error(), logErrorMax))
		}
	}
	// muster #792: name the account folder the session runs on, so the account
	// list can count it. Without it the session is counted by its credential's
	// name, which finds it unless it was also handed a token.
	if a.Account != "" {
		if _, err := d.run(ctx, d.bin, "set-option", "-t", name, accountOption, a.Account); err != nil {
			log.Printf("tmux: create %q: could not record which account folder it runs on: %s", name, logtext.Text(err.Error(), logErrorMax))
		}
	}
}

// noteStartFacts writes what a create knows about the session it started, before
// the key is marked complete: the next repeat and every listing then read the
// same answer. delivery is the prompt's settled outcome for an adopted session,
// and empty for one whose delivery is about to start. A renamed session keeps
// the name it has: asserting the recorded one would rename it back. run says
// whether this call started the session or adopted it (muster #843).
func (d *Driver) noteStartFacts(id, name, cwd string, a idemAttempt, promptCarried bool, delivery fleet.Outcome, renamed bool, run createRun) {
	if a.Resume != "" {
		// #72: recorded now, before there is any way yet to tell whether
		// the runtime actually honoured it — see resumeintent.go.
		d.noteResumeIntent(id, cwd, a.Resume)
	}
	if a.ConversationId != "" {
		// #224: recorded now, for the mirror reason resume is recorded above.
		// See conversationintent.go.
		d.noteConversationIntent(id, cwd, a.ConversationId)
	}
	// #84/#85/#86: recorded now, before there is any way yet to tell what
	// became of the pin, the surface, or the prompt — see createrecord.go.
	rec := createRecord{
		Cwd: cwd, At: d.now(),
		Agent: a.Agent, Model: a.Model, Effort: a.Effort,
		SurfaceRequested: a.SurfaceRequested,
		PromptCarried:    promptCarried,
	}
	if promptCarried && delivery != "" {
		rec.PromptOutcome, rec.PromptEvidence = string(delivery), adoptedPromptEvidence
	}
	if id != name {
		rec.LaunchName = a.Name // muster #873
	}
	d.putCreateRecord(id, rec)
	// muster #96/#97: the marker decision, and the identity List and
	// reassertNames put back if the runtime ever disagrees with it.
	// Cwd/Pane/Created are filled in by noteSessionSet on this session's
	// first List.
	if !renamed {
		d.noteAssertedName(id, cwd, name, a.Marker, a.MarkerApplied, run)
	}
}

// replayPrompt is what a repeat says about the create's prompt. A carried prompt
// is never reported as absent.
func replayPrompt(rec idemRecord, cr createRecord, found bool, spec fleet.SessionSpec) *fleet.PromptDelivery {
	if found && (cr.PromptCarried || !rec.PromptCarried) {
		return promptDeliveryFor(cr)
	}
	if rec.PromptCarried || (rec.Version == 0 && spec.Prompt != "") {
		return fleet.PromptDelivered(fleet.OutcomeUnknown, forgottenPromptEvidence)
	}
	return nil
}

// replayOf answers a repeat with the session its key already has. prompt is the
// repeat's own spec, read only for what it says it carried.
func (d *Driver) replayOf(ref fleet.SessionRef, rec idemRecord, spec fleet.SessionSpec, conversationID string) fleet.Session {
	cwd := rec.Cwd
	if cwd == "" {
		cwd = string(spec.Cwd)
	}
	cr, found := d.createRecordFor(ref.ID, cwd)
	pins, surface, _ := sessionFactsFor(cr, found, ref.ID)
	return fleet.Session{
		SessionRef: ref, Cwd: fleet.AbsolutePath(cwd),
		Pins: pins, RuntimeSurface: surface,
		Account: rec.Account, AccountDigest: rec.AccountDigest,
		PromptDelivery:    replayPrompt(rec, cr, found, spec),
		Conversation:      conversationCapturedRef(conversationID),
		IdentityAssertion: d.identityAssertionForCreate(ref.ID),
		Marker:            d.markerForCreate(ref.ID),
		// muster #743: this call started nothing and delivered nothing, so its
		// prompt and proof must not be attributed to this session.
		Replayed: true,
		// muster #751: whose prompt it was, if any call's was handed over.
		DeliveredBy: rec.DeliveredBy,
	}
}

// adoptStarted answers a repeat with the session an earlier attempt under its key
// started and never heard about. Every value comes from the stored facts of the
// attempt whose mark matched, never from the repeat's body.
func (d *Driver) adoptStarted(ctx context.Context, req fleet.Request, key string, rec idemRecord, hit *startedSession, spec fleet.SessionSpec) (fleet.Session, error) {
	a, name := hit.attempt, hit.name
	// muster #873: the id a listing already serves this run under, else the one
	// the attempt was started to have, else its name.
	id, fixed := d.idForRun(name, hit.created)
	if !fixed {
		id = cmp.Or(a.SessionID, name)
	}
	if id != name {
		a.SessionID = id
	}
	ref := fleet.SessionRef{Machine: d.machine, ID: id, Name: name}
	marked := a.Mark != ""
	renamed := marked && name != a.Name
	cwd := rec.Cwd
	if cwd == "" {
		cwd = string(spec.Cwd)
	}
	// Only a mark proves the session is this create's, so only then is anything
	// written on it or about it.
	if marked {
		if a.SessionID != "" && !fixed {
			if _, err := d.reserveID(ctx, a.SessionID, name); err != nil {
				return fleet.Session{}, fmt.Errorf("create: recording the session's id: %w", err)
			}
		}
		d.finishStarted(ctx, name, a)
		if hit.latest {
			d.mods.launched(id)
		}
		// An earlier attempt's lane was replaced by the later one's, and a
		// renamed session's may be left under the old name. Closed only when no
		// other session holds that name now; the terminal then carries input.
		// A fixed id's lane is under its id, which no rename moves.
		if !hit.latest || renamed && a.SessionID == "" {
			d.closeStaleLane(ctx, cmp.Or(a.SessionID, a.Name), id)
		}
		d.beginEnvironment(id, a.EnvPath, a.RecordPath)
		d.adoptStagedFiles(rec, a)
		if a.RecordPath != "" {
			go d.captureEnvironment(a.RecordPath)
		}
		d.forgetServerContext()
		d.noteStartFacts(id, name, cwd, a, rec.PromptCarried, fleet.OutcomeRefused, renamed,
			createRun{adopted: true, started: hit.created})
	}
	// An adopted session's prompt is never typed, so no call delivered it.
	accountID, accountDigest := d.runningAccount(a.Account, a.Credential)
	if err := d.idem.complete(key, ref, "", accountID, accountDigest); err != nil {
		return fleet.Session{}, fmt.Errorf("create: recording result: %w", err)
	}
	// muster #751: the call that started it was answered before anyone knew
	// what became of its prompt. It is known now.
	if marked && a.PromptCarried {
		d.reportPrompt(a.Delivery, fleet.OutcomeRefused)
	}
	// The boot questions were consented to by the create that started the
	// session; an answer is bound to the live screen's nonce. No prompt.
	if marked && (a.TrustCwd || len(a.Consents) > 0) {
		go d.settleNewSession(req, ref, fleet.SessionSpec{
			Machine: d.machine, Cwd: fleet.AbsolutePath(cwd), Name: name,
			PermissionMode: a.PermissionMode, TrustCwd: a.TrustCwd, Consents: a.Consents,
		})
	}
	// Legacy records complete with Version 0, so a later repeat reads the prompt
	// the same way this one does.
	done := rec
	done.Cwd = cwd
	done.Account, done.AccountDigest = accountID, accountDigest
	s := d.replayOf(ref, done, spec, a.ConversationId)
	if !hit.created.IsZero() {
		created := hit.created
		s.StartedAt = &created
	}
	labels := rec.Labels
	if rec.Version == 0 {
		// An older build stored none; the repeat's are what there is.
		labels = spec.Labels
	}
	s.Adopted = &fleet.Adoption{FirstAsked: rec.FirstAt, Labels: fleet.CopyLabels(labels)}
	return s, nil
}

// closeStaleLane closes the delivery lane left under recorded, unless a session
// other than adopted now holds that name, whose lane it would then be.
func (d *Driver) closeStaleLane(ctx context.Context, recorded, adopted string) {
	if recorded != adopted {
		live, err := d.sessionLive(ctx, recorded)
		if err != nil || live {
			return
		}
	}
	d.mods.abandon(recorded)
}

// settlePending decides what a pending key's earlier attempts did. settled means
// the call is answered, with the session or the error. Otherwise nothing was
// started, or nothing survives, and the caller may start again; prior is then
// the record to start again under, nil when the key was freed.
func (d *Driver) settlePending(ctx context.Context, req fleet.Request, key string, rec idemRecord, spec fleet.SessionSpec) (s fleet.Session, prior *idemRecord, settled bool, err error) {
	hit, err := d.lookForStarted(ctx, rec)
	if err != nil {
		return fleet.Session{}, nil, true, d.createOutcomeUnknown(
			"the sessions on this machine could not be read, so what an earlier call with this key started is not known",
			0, true)
	}
	if hit != nil {
		s, err := d.adoptStarted(ctx, req, key, rec, hit, spec)
		return s, nil, true, err
	}
	if wait := createSettleQuiet - d.now().Sub(rec.unknownSince()); wait > 0 {
		return fleet.Session{}, nil, true, d.createOutcomeUnknown(
			"an earlier call with this key got no answer from the multiplexer and may still start its session",
			wait, true)
	}
	for _, a := range rec.Attempts {
		if a.Mark != "" {
			return fleet.Session{}, &rec, false, nil
		}
	}
	// An older build's record holds nothing a new attempt could be matched
	// against, so there is nothing to keep it for.
	_ = d.idem.release(key)
	return fleet.Session{}, nil, false, nil
}

// adoptStagedFiles gives the adopted attempt's staged environment the whole
// capture window, and removes the files of every other attempt.
func (d *Driver) adoptStagedFiles(rec idemRecord, adopted idemAttempt) {
	for _, a := range rec.Attempts {
		if a.Mark == adopted.Mark {
			continue
		}
		d.removeAttemptFiles(a)
	}
	if adopted.EnvPath != "" {
		go d.withdrawStagedEnv(adopted.EnvPath)
	}
}

func (d *Driver) removeAttemptFiles(a idemAttempt) {
	if a.EnvPath != "" {
		_ = os.Remove(a.EnvPath)
	}
	if a.RecordPath != "" {
		removeEnvRecord(a.RecordPath)
	}
}

// keepsStagedEnv is whether a staged environment file is somewhere the start-up
// sweep covers, so it may outlive the capture window while a key is unsettled.
func (d *Driver) keepsStagedEnv(envPath string) bool {
	return d.store != nil && filepath.Dir(envPath) == filepath.Join(d.store.Dir(), "env")
}

// stagedEnvPrefix starts the name of every staged environment file (stageEnv).
const stagedEnvPrefix = "spec-env-"

// sweepStagedOnStart removes staged environment files an earlier process left
// that no pending key names. A young one may belong to a session that is just
// starting, so it gets the rest of the capture window.
func (d *Driver) sweepStagedOnStart() {
	if d.store == nil {
		return
	}
	dir := filepath.Join(d.store.Dir(), "env")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return // absent is the ordinary case
	}
	named := d.idem.pendingEnvPaths()
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if !strings.HasPrefix(e.Name(), stagedEnvPrefix) || named[path] {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if left := d.envWindow - time.Since(info.ModTime()); left > 0 {
			time.AfterFunc(left, func() { _ = os.Remove(path) })
			continue
		}
		_ = os.Remove(path)
	}
}
