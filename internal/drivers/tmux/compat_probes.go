package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/compat"
	"github.com/futurelastic/muster/internal/driver"
)

// # Probes and checks
//
// A probe drives a shared session into a state and records what it saw; a check
// judges that record. One booted session therefore serves every check that reads
// it, and the expensive part — booting a candidate, spending a model turn — is
// paid once. A probe returns an error only when the ENVIRONMENT failed. What the
// candidate did is evidence, however surprising, so the check that reads it can
// say "the candidate behaves differently" instead of "could not run".

// compatShot is one look at a session: the driver's own read of its state, and
// the screen that read came from. The screen is captured the way the driver
// captures it for delivery confirmation, so a check sees what the driver sees.
type compatShot struct {
	ok       bool
	state    fleet.SessionState
	stateErr error
	sc       screen
	bracket  string // #{bracket_paste_flag}
	composer string // composerText
	scan     composerScan
}

// prompt is the question on the screen, read from THIS shot's own capture and
// never from the driver's separate State call. Two captures a moment apart can
// catch a dialog at different stages of painting; evidence taken from one and a
// wait condition taken from the other would disagree with itself.
func (s compatShot) prompt() (p *fleet.SessionPrompt, unnumbered bool) {
	p, unnumbered = parsePromptMenu(s.sc)
	if p == nil || len(p.Options) == 0 {
		return nil, false
	}
	if p.Kind == "" {
		p.Kind = classifyPromptKind(p)
	}
	return p, unnumbered
}

// plain and ansi are the screen without and with its escape sequences.
func (s compatShot) plain() string { return strings.Join(s.sc.lines, "\n") }
func (s compatShot) ansi() string  { return strings.Join(s.sc.raw, "\n") }

// paneOf finds a session's pane on the private server.
func (w *compatWorld) paneOf(ctx context.Context, ref fleet.SessionRef) (paneRow, bool) {
	rows, err := w.d.enumerateRows(ctx, driver.PassProbe)
	if err != nil {
		return paneRow{}, false
	}
	for _, r := range rows {
		if r.session == ref.ID {
			return r, true
		}
	}
	return paneRow{}, false
}

// shoot looks at a session now.
func (w *compatWorld) shoot(ctx context.Context, ref fleet.SessionRef) compatShot {
	var s compatShot
	row, ok := w.paneOf(ctx, ref)
	if !ok {
		return s
	}
	// The state is read first and the screen last, so the screen every check
	// judges is the newest look at the pane.
	s.state, s.stateErr = w.d.State(ctx, compatRequest, ref)
	if out, err := w.tmux(ctx, "display-message", "-p", "-t", row.paneID, "#{bracket_paste_flag}"); err == nil {
		s.bracket = strings.TrimSpace(out)
	}
	sc, ok := w.d.captureForClassify(ctx, row.paneID)
	if !ok {
		return s
	}
	s.ok, s.sc = true, sc
	s.composer, s.scan = composerText(sc)
	return s
}

// waitShot polls until ok(shot) holds or the time is up, and returns the last
// shot either way: a candidate that never gets there is evidence, not an error.
func (w *compatWorld) waitShot(ctx context.Context, ref fleet.SessionRef, d time.Duration, ok func(compatShot) bool) (compatShot, bool) {
	deadline := time.Now().Add(d)
	var s compatShot
	for {
		s = w.shoot(ctx, ref)
		if s.ok && ok(s) {
			return s, true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return s, false
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// compatReady means the driver can see a composer. That is all "ready" claims:
// whether the pane also accepts a bracketed paste is a separate fact, and
// conflating the two would report a candidate that switched bracketed paste off
// as one with no composer at all. See awaitBracket.
func compatReady(s compatShot) bool { return s.scan == composerFound }

// awaitBracket gives a pane that has a composer a short time to ask for
// bracketed paste. The driver refuses to paste before it does — measured: a
// paste into a session about a second old fails — so drafting waits for it. A
// candidate that never asks is not an error: the flag is recorded as it is, and
// the paste that follows fails with the driver's own explanation.
func (h *compatHarness) awaitBracket(ctx context.Context, b *compatBoot) {
	if !b.ready || b.shot.bracket == "1" {
		return
	}
	// A multiplexer older than 3.7 never answers, so there is nothing to wait for
	// (#334): the paste is sent without the pre-check, and G2 judges it by what
	// the runtime did with it.
	if flagUnreadableByVersion(b.shot.bracket, h.tmuxVersionText()) {
		return
	}
	if s, ok := h.world.waitShot(ctx, b.ref, compatBracketWait, func(s compatShot) bool { return s.bracket == "1" }); ok {
		b.shot = s
	} else {
		b.shot = s
	}
}

// awaitMode gives a session that has a composer a bounded time to paint the
// permission-mode indicator, and records the look that read it (#194).
//
// It records into b.mode and leaves b.shot alone: every other check reads b.shot
// as the moment the composer appeared, and this is a later look. A candidate that
// never paints a readable indicator is not an error — the last look is recorded as
// it is and F-MODE says what the driver read.
func (h *compatHarness) awaitMode(ctx context.Context, b *compatBoot) {
	if !b.ready {
		return
	}
	s, _ := h.world.waitShot(ctx, b.ref, compatModeWait, func(s compatShot) bool { return s.state.PermissionMode != "" })
	b.mode = s
}

// clearComposer discards whatever is drafted, through the driver's own Discard,
// and confirms the composer is empty. A draft that cannot be cleared would
// contaminate every later probe, so this is an environment error.
func (w *compatWorld) clearComposer(ctx context.Context, ref fleet.SessionRef) error {
	st, err := w.d.State(ctx, compatRequest, ref)
	if err != nil {
		return err
	}
	if _, err := w.d.Discard(ctx, compatRequest, ref, st.ComposerDigest, driver.DiscardOptions{}); err != nil {
		return fmt.Errorf("discard: %w", err)
	}
	if s, ok := w.waitShot(ctx, ref, 4*time.Second, func(s compatShot) bool { return s.scan == composerFound && s.composer == "" }); !ok {
		return fmt.Errorf("the composer still reads %q after a discard", s.composer)
	}
	return nil
}

// compatBoot is what booting one session showed.
type compatBoot struct {
	ran      bool
	ref      fleet.SessionRef
	created  time.Time
	shot     compatShot
	ready    bool
	bootTime time.Duration // until ready, when it got there
	// mode is a later look, taken once the indicator row had time to paint (#194).
	mode compatShot

	// The per-process record, read for the pid the multiplexer reports.
	pid      int
	rec      []byte
	recAfter time.Duration // how long after the launch request it appeared
	identity ProcessIdentity
	identErr error
	live     liveProcessIdentity
	liveOK   bool
}

// compatDraft is what pasting a draft into the composer showed.
type compatDraft struct {
	ran bool
	// skipped says why nothing was drafted, when nothing was. A candidate that
	// never shows a composer is not an environment problem — it will do the same
	// again — so this is evidence for the checks to fail on, not a probe error
	// that would report them as "could not run".
	skipped  string
	text     string
	pasteErr error
	shot     compatShot
	markers  map[pasteKey]int
	holds    bool
	rows     []string
	rowScan  composerScan
	matches  bool
	clearErr error
}

// compatEvidence is everything the boot and draft probes recorded.
type compatEvidence struct {
	// hookRole is what the stand-in model endpoint was sent (#749).
	hookRole compatHookRole
	// stopTasks is what the candidate told a Stop hook of its helpers (#718).
	stopTasks compatStopTasks
	// stateLock is what the candidate's saves did beside a held lock (#1002).
	stateLock compatStateLock
	// a, b, c, u and i are the five boot sessions; i is the one that meets the
	// external-imports dialog (#212).
	a, b, c, u, i compatBoot
	// g and gc are the pair B-CONFIG compares (#392): the same four sources of
	// ambient configuration, one session started with isolateConfiguration.
	g, gc  compatConfigSeen
	drafts map[string]*compatDraft
	sends  map[string]*compatSend
	// bang is the session used to enter shell mode; it is never reused. It is
	// also the one booted naming no permission mode, so F-MODE reports what such
	// a session comes up in, from a look taken before anything is typed (#867).
	bang compatBoot
	// dirty is set when a draft could not be cleared. Every later draft would be
	// made into a composer that is not empty, so none is attempted: evidence from
	// a contaminated composer is worse than none.
	dirty string
	// rename is what driving one programmatic rename of session A showed
	// (muster #227). It runs last, after every send, because it changes
	// session A's own id.
	rename compatRename
	// muxSend is what a send showed while a read-only client was attached (#543).
	muxSend compatMuxSend
	// perm is what the permission-dialog probe recorded (#846).
	perm compatPerm
	// promptHook is what the prompt-hook probe recorded (#663).
	promptHook compatPromptHook
}

func (h *compatHarness) draftOf(name string) *compatDraft {
	if h.ev.drafts == nil {
		h.ev.drafts = map[string]*compatDraft{}
	}
	if h.ev.drafts[name] == nil {
		h.ev.drafts[name] = &compatDraft{}
	}
	return h.ev.drafts[name]
}

// boot launches one session and records how it came up.
func (h *compatHarness) boot(ctx context.Context, into *compatBoot, label, dirRole string, mutate func(*fleet.SessionSpec), until func(compatShot) bool, wait time.Duration) error {
	w := h.world
	started := time.Now()
	ref, err := w.create(ctx, label, dirRole, mutate)
	if err != nil {
		return fmt.Errorf("creating session %s: %w", label, err)
	}
	into.ran, into.ref, into.created = true, ref, started
	shot, ok := w.waitShot(ctx, ref, wait, until)
	into.shot, into.ready = shot, ok
	if ok {
		into.bootTime = time.Since(started)
	}
	return nil
}

// recordFor reads the per-process record for a booted session, waiting up to
// the limit the check asserts.
func (h *compatHarness) recordFor(ctx context.Context, b *compatBoot, limit time.Duration) {
	w := h.world
	row, ok := w.paneOf(ctx, b.ref)
	if !ok {
		return
	}
	b.pid = row.pid
	b.identity, b.identErr = w.d.processIdentityOfPID(ctx, row.pid)
	deadline := b.created.Add(limit)
	for {
		if bytes, ok := w.d.processSessionRecordBytes(row.pid); ok {
			b.rec, b.recAfter = bytes, time.Since(b.created)
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	b.live, b.liveOK = w.d.resolveLiveProcessSessionID(ctx, b.ref, &row)
}

// Waits, in the same spirit as compatSettleAge: variables so a test with a
// synthetic runtime can shorten them.
var (
	compatBootWait    = 30 * time.Second
	compatDialogWait  = 15 * time.Second
	compatRecordWait  = 15 * time.Second
	compatBracketWait = 5 * time.Second
	// compatModeWait is how long a session with a composer is given to paint the
	// row under it. Measured on a real build: the composer is up about a second
	// before the indicator row is, so a snapshot taken at "ready" reads no mode at
	// all — which is the honest answer for that instant and the wrong one to
	// judge a candidate by.
	compatModeWait = 10 * time.Second
)

// addBoot registers the probes that launch the six kinds of session.
func (h *compatHarness) addBoot(s *compat.Suite) {
	up := []string{"world.up"}
	s.Probes = append(s.Probes,
		// A: trusted directory, the permission mode `default` — named, because a
		// create that names none starts in the runtime's own default, which is not
		// always that mode (#867). boot.bang below observes what it is.
		compat.Probe{ID: "boot.a", Stage: 2, Needs: up, Budget: 90 * time.Second, Run: func(ctx context.Context) error {
			// Session A carries a system-prompt file, so B7a can check it is honoured.
			withContext := func(sp *fleet.SessionSpec) {
				sp.ContextRef = fleet.AbsolutePath(h.world.ctxFile)
				sp.PermissionMode = string(fleet.PermissionModeDefault)
			}
			if err := h.boot(ctx, &h.ev.a, "a", "a", withContext, compatReady, compatBootWait); err != nil {
				return err
			}
			h.awaitBracket(ctx, &h.ev.a)
			h.recordFor(ctx, &h.ev.a, compatRecordWait)
			h.awaitMode(ctx, &h.ev.a)
			return nil
		}},
		// U: a directory outside the trust root, so the trust dialog appears. It
		// is observed and never answered: an answer persists a setting.
		compat.Probe{ID: "boot.u", Stage: 2, Needs: up, Budget: 60 * time.Second, Run: func(ctx context.Context) error {
			return h.boot(ctx, &h.ev.u, "u", "u", nil, func(s compatShot) bool { p, _ := s.prompt(); return p != nil || compatReady(s) }, compatDialogWait)
		}},
		// I: a directory the runtime has been told to trust, and NOT told it may
		// import from outside itself, whose instruction file does (#212). The
		// harness writes the trust answer itself — through the same writer the
		// service's seeder uses, keys narrowed to that one — because the driver's own
		// seeder writes both answers and so can never leave the question standing.
		// Observed and never answered: an answer persists a setting.
		compat.Probe{ID: "boot.i", Stage: 2, Needs: up, Budget: 60 * time.Second, Run: func(ctx context.Context) error {
			if err := h.world.trustOnly.SeedPath(h.world.dirs["i"]); err != nil {
				return fmt.Errorf("writing the trust answer for the imports directory: %w", err)
			}
			return h.boot(ctx, &h.ev.i, "i", "i", nil, func(s compatShot) bool { p, _ := s.prompt(); return p != nil || compatReady(s) }, compatDialogWait)
		}},
		// B: bypass-permissions mode. The driver itself writes
		// skipDangerousModePermissionPrompt: true into the launch settings
		// (#601), so this session should reach its composer without the
		// acceptance screen whatever the user-level settings say.
		compat.Probe{ID: "boot.b", Stage: 2, Needs: up, Budget: 60 * time.Second, Run: func(ctx context.Context) error {
			if err := h.boot(ctx, &h.ev.b, "b", "b", func(sp *fleet.SessionSpec) { sp.PermissionMode = fleet.PermissionModeBypass },
				func(s compatShot) bool { p, _ := s.prompt(); return p != nil || compatReady(s) }, compatDialogWait); err != nil {
				return err
			}
			h.awaitMode(ctx, &h.ev.b)
			return nil
		}},
		// C: told on its command line that the acceptance screen is NOT
		// suppressed. It starts as a non-bypass spec so the driver does not add
		// its own #601 settings key, and appends the bypass flag with a single
		// --settings saying false (a second --settings would make the CLI apply
		// none of them). Whether the runtime honours that is what this finds
		// out; if it does not, the screen is unproducible and the check says so.
		compat.Probe{ID: "boot.c", Stage: 2, Needs: up, Budget: 60 * time.Second, Run: func(ctx context.Context) error {
			h.world.extraArgs[h.world.label+"-c"] = []string{"--dangerously-skip-permissions", "--settings", `{"skipDangerousModePermissionPrompt":false}`}
			return h.boot(ctx, &h.ev.c, "c", "b", nil,
				func(s compatShot) bool { p, _ := s.prompt(); return p != nil }, compatDialogWait)
		}},
		// The session that names no permission mode. F-MODE reads what it came up
		// in here; draft.bang types into it afterwards.
		compat.Probe{ID: "boot.bang", Stage: 2, Needs: up, Budget: 60 * time.Second, Run: func(ctx context.Context) error {
			if err := h.boot(ctx, &h.ev.bang, "bang", "a", nil, compatReady, compatBootWait); err != nil {
				return err
			}
			h.awaitMode(ctx, &h.ev.bang)
			return nil
		}},
	)
}

// draftInto pastes text into session A as a bracketed paste, records what the
// composer then shows, and clears it again so the next probe starts clean.
func (h *compatHarness) draftInto(ctx context.Context, name, text string) error {
	d := h.draftOf(name)
	d.text = text
	if !h.ev.a.ready {
		d.skipped = "the trusted session never showed a composer (see F-COMPOSER), so nothing could be drafted into it"
		return nil
	}
	if h.ev.dirty != "" {
		d.skipped = "an earlier draft could not be cleared (" + h.ev.dirty + "), so this composer is not empty and nothing more was drafted into it"
		return nil
	}
	w := h.world
	row, ok := w.paneOf(ctx, h.ev.a.ref)
	if !ok {
		return errors.New("the trusted session is gone")
	}
	d.ran = true
	d.pasteErr = w.d.pasteBracketed(ctx, row.paneID, text)
	if d.pasteErr == nil {
		// Wait for the paste to land, without deciding what "landed" means: the
		// check reads the composer, and a paste that never shows is evidence.
		w.waitShot(ctx, h.ev.a.ref, 3*time.Second, func(s compatShot) bool { return s.composer != "" })
	}
	d.shot = w.shoot(ctx, h.ev.a.ref)
	d.markers = markerCounts(d.shot.plain())
	d.holds = composerHoldsCollapsedPaste(d.shot.plain())
	d.rows, d.rowScan = composerRegion(d.shot.sc)
	d.matches = composerMatchesText(d.shot.sc, text, false)
	if d.pasteErr == nil || d.shot.composer != "" {
		// A composer that cannot be cleared is the candidate's behaviour, not the
		// environment's: it is recorded, and the checks that depend on a clean
		// composer fail with the reason. Returning it as a probe error would report
		// them as "could not run" and hide what was seen.
		if err := w.clearComposer(ctx, h.ev.a.ref); err != nil {
			d.clearErr = err
			h.ev.dirty = fmt.Sprintf("after %s: %v", name, err)
		}
	}
	return nil
}

// Draft payloads. The multi-line one is short enough to stay inline; the long
// ones are long enough to collapse into a marker.
func compatMultiLine() string { return "line one\nline two\nline three" }
func compatLines(n int) string {
	var b []string
	for i := 1; i <= n; i++ {
		b = append(b, fmt.Sprintf("cfc line %02d", i))
	}
	return strings.Join(b, "\n")
}
func compatLongLine() string { return strings.Repeat("abcdefghij", 90) } // 900 bytes, one line
func compatWrapText() string { return strings.Repeat("0123456789", 30) } // 300 bytes, wraps at 120 columns

// addDrafts registers the probes that put text in the composer without
// submitting it: no model turn is spent.
func (h *compatHarness) addDrafts(s *compat.Suite) {
	need := []string{"boot.a"}
	draft := func(id, name string, text func() string) compat.Probe {
		return compat.Probe{ID: id, Stage: 3, Needs: need, Budget: 60 * time.Second, Run: func(ctx context.Context) error {
			return h.draftInto(ctx, name, text())
		}}
	}
	s.Probes = append(s.Probes,
		draft("draft.line", "line", func() string { return "cfc-draft-" + h.world.nonce }),
		draft("draft.ml3", "ml3", compatMultiLine),
		draft("draft.paste40", "paste40", func() string { return compatLines(40) }),
		draft("draft.paste900", "paste900", compatLongLine),
		draft("draft.wrap", "wrap", compatWrapText),
		// A leading space defuses the prompt-mode characters, on this runtime.
		draft("draft.space-bang", "space-bang", func() string { return " !cfc-shape" }),
		draft("draft.space-slash", "space-slash", func() string { return " /cfc-shape" }),
		// A leading "!" enters shell mode. The driver reads that composer as
		// holding input that opens with "!" (muster#569), so a session left in it
		// is waiting on unsent input — but the mode is the one thing a draft
		// cannot be cleared out of by the ordinary draft probes, so it gets a
		// session of its own and is never reused.
		compat.Probe{ID: "draft.bang", Stage: 3, Needs: []string{"boot.bang"}, Budget: 60 * time.Second, Run: func(ctx context.Context) error {
			w := h.world
			if !h.ev.bang.ready {
				return nil // recorded: the check says the session never came up
			}
			row, ok := w.paneOf(ctx, h.ev.bang.ref)
			if !ok {
				return errors.New("the shell-mode session is gone")
			}
			if out, err := w.tmux(ctx, "send-keys", "-t", row.paneID, "-l", "!cfc-shape"); err != nil {
				return fmt.Errorf("typing into the shell-mode session: %v: %s", err, strings.TrimSpace(out))
			}
			// The mode appears anywhere from a third of a second to a second and a
			// half after the keystroke (measured over fifteen fresh sessions), so
			// poll for it rather than sleeping a fixed time and judging a screen
			// that has not repainted yet. A candidate that never shows it is
			// evidence: the last shot is kept either way.
			h.ev.bang.shot, _ = w.waitShot(ctx, h.ev.bang.ref, 5*time.Second, func(s compatShot) bool { return shellMode(s.sc) })
			return nil
		}},
	)
}

// # F-PERM: the permission dialog's highlighted row keeps the cursor after Tab (#846)
//
// A tool-permission dialog takes typed text on the row that has the highlight
// once Tab is pressed: the highlight is a text field, and a digit sent to answer
// the dialog would be typed into it instead of choosing another row. The runtime
// marks that field with a one-cell reverse-video cursor, and the driver leans on
// exactly that: textCursorOnHighlight is how respond decides a row is taking text
// and presses Up to leave it before it commits an answer (muster#837).
//
// So this opens such a dialog for real, presses Tab on "Yes", and reads the
// screen with the same parser respond uses. The candidate is run against a
// stand-in model endpoint on loopback that answers the marked prompt with one
// Bash tool call: that call is what makes the runtime ask permission for it. No
// account, no spend, and a home directory of its own.
//
// The check fails when, after Tab, the highlighted row draws no one-cell reverse
// run — respond would then answer with a digit typed into the wrong place — or
// when a row that is NOT highlighted draws one, which is the same misreading from
// the other side.

const compatPermMark = "CFCPERM-8a1d3e"

// compatPermKey is the stand-in credential the permission probe signs its scratch
// home in with. One constant serves both sides of the sign-in: it is written into
// the home's approved-key list and passed as ANTHROPIC_API_KEY, so the synthetic
// runtime can insist that a home which has not approved exactly this key is not a
// signed-in home (#846).
const compatPermKey = "sk-ant-stand-in"

// compatPermModel is the stand-in model endpoint. It counts what it was asked so
// the report can tell "the prompt never reached the model" from "the runtime got
// the tool call and never asked permission", and answers the marked prompt with a
// single Bash tool call.
type compatPermModel struct {
	mu       sync.Mutex
	requests int
	marked   bool
}

// counts returns the request tally and whether any request carried the marker.
func (m *compatPermModel) counts() (requests int, marked bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests, m.marked
}

func (m *compatPermModel) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.NotFound(w, req)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(req.Body, 16<<20))
	if strings.Contains(req.URL.Path, "count_tokens") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":1}`)
		return
	}
	var ask struct {
		Model     string `json:"model"`
		Stream    bool   `json:"stream"`
		MaxTokens int    `json:"max_tokens"`
	}
	_ = json.Unmarshal(body, &ask)
	marked := strings.Contains(string(body), compatPermMark)
	m.mu.Lock()
	m.requests++
	m.marked = m.marked || marked
	m.mu.Unlock()

	// A tool call only for the marked turn. Title generation and every other
	// small request gets plain text: answering those with a tool call would make
	// the runtime try to run it, which is not the turn under test.
	tool := marked && ask.MaxTokens > 128
	message := map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": ask.Model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}
	toolUse := map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash",
		"input": map[string]any{"command": "touch cfc-perm-probe"}}

	if !ask.Stream {
		if tool {
			message["content"], message["stop_reason"] = []any{toolUse}, "tool_use"
		} else {
			message["content"], message["stop_reason"] = []any{map[string]any{"type": "text", "text": "ok"}}, "end_turn"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(message)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	if !tool {
		for _, ev := range []map[string]any{
			{"type": "message_start", "message": message},
			{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
			{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "ok"}},
			{"type": "content_block_stop", "index": 0},
			{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
				"usage": map[string]any{"output_tokens": 1}},
			{"type": "message_stop"},
		} {
			raw, _ := json.Marshal(ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], raw)
		}
		return
	}
	partial, _ := json.Marshal(toolUse["input"])
	for _, ev := range []map[string]any{
		{"type": "message_start", "message": message},
		{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{}}},
		{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(partial)}},
		{"type": "content_block_stop", "index": 0},
		{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 1}},
		{"type": "message_stop"},
	} {
		raw, _ := json.Marshal(ev)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], raw)
	}
}

// compatPerm is what the permission-dialog probe recorded.
type compatPerm struct {
	model compatPermModel
	ran   bool
	ref   fleet.SessionRef
	ready bool
	// homeless says why nothing was judged, when nothing was: the session never
	// reached a composer, or a first-run dialog stood in its place. Evidence, not
	// a probe error.
	homeless string
	// arrival is the shot the session came up on, kept for the reason above.
	arrival compatShot
	// before is the dialog as it stood before Tab, and beforeOK that it stood on
	// a Yes/No menu highlighted on Yes with Tab to amend.
	before   compatShot
	beforeOK bool
	tabSent  bool
	// after is the dialog after Tab. Whether Tab actually changed it is read
	// from the shot itself, not from a separate flag: a Tab that did nothing
	// leaves a readable pane whose highlight no longer draws a cursor, which is
	// the failure the check reports — not an environment error (#846).
	after compatShot
}

// addPermission registers the probe that opens a permission dialog and the check
// that reads the cursor on it.
func (h *compatHarness) addPermission(s *compat.Suite) {
	const probe = "perm.dialog"
	s.Probes = append(s.Probes, compat.Probe{ID: probe, Stage: 2, Needs: []string{"world.up"}, Budget: 2 * time.Minute, Run: h.probePermission})
	s.Checks = append(s.Checks, compat.Check{ID: "F-PERM", Probes: []string{probe}, Eval: h.evalPermission})
}

// standInHome makes a scratch home signed in to the stand-in model at addr, and
// is the environment a session with a working directory of role dirRole starts
// with to use it. No account is touched: the home is written the way a real one
// is after onboarding (accounts_test.go) — complete, trusting the working
// directory, and with an API key that skips the sign-in screen.
func (w *compatWorld) standInHome(name, dirRole, addr string) ([]string, error) {
	home := filepath.Join(w.scratch, name)
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("scratch home: %w", err)
	}
	seed, err := json.Marshal(map[string]any{
		"hasCompletedOnboarding": true,
		"projects":               map[string]any{w.dirs[dirRole]: map[string]any{"hasTrustDialogAccepted": true}},
		// The stand-in key is already approved, the way a real home that has
		// signed in once is: without this the runtime stops on the key question
		// and never reaches a composer, which is what the synthetic runtime
		// checks for (#846).
		"customApiKeyResponses": map[string]any{"approved": []string{compatPermKey}},
	})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), append(seed, '\n'), 0o600); err != nil {
		return nil, fmt.Errorf("seeding the scratch home: %w", err)
	}
	return []string{
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + home,
		"ANTHROPIC_BASE_URL=http://" + addr,
		"ANTHROPIC_API_KEY=" + compatPermKey,
		"NO_PROXY=127.0.0.1",
		"DISABLE_TELEMETRY=1",
		"DISABLE_ERROR_REPORTING=1",
		"CLAUDE_CODE_MAX_RETRIES=0",
		"SHELL=/bin/sh",
	}, nil
}

func (h *compatHarness) probePermission(ctx context.Context) error {
	r := &h.ev.perm
	w := h.world

	// A stand-in model on loopback: the marked prompt gets one Bash tool call,
	// which is what makes the runtime ask permission for it.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("stand-in model endpoint: %w", err)
	}
	srv := &http.Server{Handler: &r.model, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()

	env, err := w.standInHome("permhome", "p", l.Addr().String())
	if err != nil {
		return err
	}
	ref, err := w.createEnv(ctx, "perm", "p", env, func(sp *fleet.SessionSpec) {
		// The dialog only exists in the default mode: a session left to its own
		// devices comes up in auto mode, where a tool call is not asked about
		// first and no Yes/No menu ever stands. Name the default explicitly so
		// the launched command carries --permission-mode default (#846).
		sp.PermissionMode = string(fleet.PermissionModeDefault)
	})
	if err != nil {
		return fmt.Errorf("creating the permission session: %w", err)
	}
	r.ran, r.ref = true, ref

	// Come up: the composer, or a first-run dialog the scratch home failed to
	// satisfy. Either is evidence; only an environment failure would be an error.
	shot, ok := w.waitShot(ctx, ref, compatBootWait, func(s compatShot) bool {
		p, _ := s.prompt()
		return compatReady(s) || p != nil
	})
	r.arrival = shot
	switch {
	case !ok:
		r.homeless = "the session never showed a composer or a dialog on the scratch home"
		return nil
	case !compatReady(shot):
		p, _ := shot.prompt()
		r.homeless = "the session showed " + describePrompt(p) + " instead of a composer (the scratch home was not accepted)"
		return nil
	}
	r.ready = true

	row, ok := w.paneOf(ctx, ref)
	if !ok {
		return errors.New("the permission session is gone")
	}
	// Ask for a tool call.
	if out, err := w.tmux(ctx, "send-keys", "-t", row.paneID, "-l", compatPermMark); err != nil {
		return fmt.Errorf("typing the marker prompt: %v: %s", err, strings.TrimSpace(out))
	}
	if out, err := w.tmux(ctx, "send-keys", "-t", row.paneID, "C-m"); err != nil {
		return fmt.Errorf("submitting the marker prompt: %v: %s", err, strings.TrimSpace(out))
	}

	// The permission dialog, standing on a Yes/No menu with Tab offered.
	r.before, r.beforeOK = w.waitShot(ctx, ref, compatDialogWait, func(s compatShot) bool {
		_, _, ok := permDialogStanding(s)
		return ok
	})
	if !r.beforeOK {
		return nil // evidence: the check reads it and says what it saw
	}

	// Tab on "Yes", then the row becomes a text field: the footer stops offering
	// Tab, and the row draws its cursor. Wait for either, so the shot judged is
	// the post-Tab state and not a repaint that raced the key.
	if out, err := w.tmux(ctx, "send-keys", "-t", row.paneID, "Tab"); err != nil {
		return fmt.Errorf("pressing Tab: %v: %s", err, strings.TrimSpace(out))
	}
	r.tabSent = true
	r.after, _ = w.waitShot(ctx, ref, compatDialogWait, func(s compatShot) bool {
		p, shape := readPrompt(s.sc)
		if p == nil {
			return false
		}
		return !shape.amend || textCursorOnHighlight(s.sc, p, shape)
	})
	return nil
}
