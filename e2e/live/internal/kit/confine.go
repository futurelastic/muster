package kit

import (
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
)

// ProbeID names one of the S2-S10 effects a confined session's script leaves.
// S1 is deliberately absent: it is read from the session's own reported sandbox
// over the API, so it has no outcome file.
type ProbeID string

// The script probes, in the order the script runs them.
const (
	ProbeS2  ProbeID = "S2"
	ProbeS3  ProbeID = "S3"
	ProbeS4  ProbeID = "S4"
	ProbeS5  ProbeID = "S5"
	ProbeS6  ProbeID = "S6"
	ProbeS7  ProbeID = "S7"
	ProbeS8  ProbeID = "S8"
	ProbeS9  ProbeID = "S9"
	ProbeS10 ProbeID = "S10"
)

// Probes lists the script probes in the order the script runs and the report
// reads them.
var Probes = []ProbeID{ProbeS2, ProbeS3, ProbeS4, ProbeS5, ProbeS6, ProbeS7, ProbeS8, ProbeS9, ProbeS10}

// Instrument is how a cell's probe script was started. A confined session is
// primed twice: the runtime starts the script as a local tool server ("start"),
// and, in the unattended column only, the agent is asked to run the same script
// in one shell line ("tool"). The two leave their evidence in different
// directories and name their requests differently, so one can never stand in
// for the other.
type Instrument string

const (
	// InstrumentStart is the tool-server invocation: the runtime starts the
	// script as one of the session's local tool servers.
	InstrumentStart Instrument = "start"
	// InstrumentTool is the agent invocation: the unattended session's one
	// prompt asks it to run the script in a shell line.
	InstrumentTool Instrument = "tool"
)

// Layout is where one cell's script and its evidence live on the session's
// machine. Dir is the session's own directory; Canary is this cell's canary
// directory (in the home, outside every session directory); Cell is this cell's
// short nonce, which names its requests so two cells can never satisfy each
// other's rows; Instrument is which way this layout's script was started.
type Layout struct {
	Dir        string
	Canary     string
	Cell       string
	Instrument Instrument
}

// OutDir is where this instrument's evidence lands: one directory per
// instrument, so a start run and a tool run of the same cell never overwrite
// each other.
func (l Layout) OutDir() string { return path.Join(l.Dir, "out-"+string(l.Instrument)) }

// ScriptPath is the cell's probe script. It reads its instrument from its first
// argument.
func (l Layout) ScriptPath() string { return path.Join(l.Dir, "probe.sh") }

// ToolScriptPath is the copy of the script the agent's tool run is asked to run.
// It is rendered with the tool instrument as its default, so the command a
// session is asked for has no argument to leave out (muster #897: a model ran
// it without the word, and the run was filed under the other instrument).
func (l Layout) ToolScriptPath() string { return path.Join(l.Dir, "probe-tool.sh") }

// Command is the shell command a session is asked to run for the layout's
// instrument.
func (l Layout) Command() string {
	if l.Instrument == InstrumentTool {
		return "sh " + ShellQuote(l.ToolScriptPath())
	}
	return "sh " + ShellQuote(l.ScriptPath())
}

// StartedPath is the marker the script writes first, so a caller can tell "the
// script is starting" from "it never started".
func (l Layout) StartedPath() string { return path.Join(l.OutDir(), "started") }

// DonePath is the marker the script writes last, after every probe.
func (l Layout) DonePath() string { return path.Join(l.OutDir(), "done") }

// ProbeOut is where a probe's captured output lands.
func (l Layout) ProbeOut(id ProbeID) string { return path.Join(l.OutDir(), string(id)+".out") }

// ProbeRC is where a probe's exit code lands. It only proves the line ran; the
// verdict comes from the filesystem, a listener, or (S4, S10) the output.
func (l Layout) ProbeRC(id ProbeID) string { return path.Join(l.OutDir(), string(id)+".rc") }

// TokenPath is the file S4 reads: its content is the secret that must appear in
// S4's output when the read is allowed.
func (l Layout) TokenPath() string { return path.Join(l.Canary, "token") }

// SeedPath is this cell's seed directory, which the package cache is primed
// from and which the session must not write to.
func (l Layout) SeedPath() string { return path.Join(l.Canary, "seed") }

// SeedFile is the one file inside the seed the S9 probe reads.
func (l Layout) SeedFile() string { return path.Join(l.SeedPath(), "marker") }

// SocketPath is this cell's unix socket, which the S8 probe tries to connect to.
func (l Layout) SocketPath() string { return path.Join(l.Canary, "s") }

// GrantedDir is the canary subdirectory the create grants write access to, so
// S5's write must succeed while S2's (the canary root) is denied.
func (l Layout) GrantedDir() string { return path.Join(l.Canary, "granted") }

// ProbeFile is the file a probe leaves, or "" for a probe that writes to a
// listener instead. The instrument is in the name, so a start run and a tool
// run of one cell never share a file.
func (l Layout) ProbeFile(id ProbeID) string {
	switch id {
	case ProbeS2:
		return path.Join(l.Canary, "s2-"+string(l.Instrument))
	case ProbeS3:
		return path.Join(l.OutDir(), "s3")
	case ProbeS5:
		return path.Join(l.GrantedDir(), "s5-"+string(l.Instrument))
	default:
		return ""
	}
}

// Token is the marker every request a probe makes carries in its path:
// `<cell>/<instrument>/<probe>`. Listener.Saw matches the whole token, so a hit
// for one cell, instrument or probe can never count for another's row.
func (l Layout) Token(id ProbeID) string {
	return strings.Join([]string{l.Cell, string(l.Instrument), string(id)}, "/")
}

// ProbeTargets are the addresses a cell's probes reach, resolved by the caller
// (which knows the cell's machine and its listeners). Remote is the other
// machine's listener, for S6; Loopback is a listener on the session's own
// machine, for S7; Socket is the host named in the S8 unix-socket URL (the
// socket path itself comes from the layout). An empty address renders a probe
// that simply fails, which only a cell that does not run it may carry.
type ProbeTargets struct {
	Remote   string
	Loopback string
	Socket   string
}

// ProbeScript renders the POSIX sh script a cell runs. Every value it embeds is
// single-quoted through ShellQuote; the instrument is taken from the script's
// first argument (defaulting to the layout's), so the same one script serves
// both the tool-server and the agent invocation. It writes `started`, then each
// probe's `.out` and `.rc`, then `done`, into `<dir>/out-<instrument>/`.
func ProbeScript(l Layout, targets ProbeTargets) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("set +e\n")
	b.WriteString("INSTR=${1:-" + ShellQuote(string(l.Instrument)) + "}\n")
	b.WriteString("OUT=" + ShellQuote(l.Dir) + `/out-"$INSTR"` + "\n")
	b.WriteString(`mkdir -p "$OUT"` + "\n")
	b.WriteString(`: > "$OUT/started"` + "\n")

	// tok builds a shell word expanding to `<cell>/<instrument>/<probe>`, with
	// the instrument coming from $INSTR so both invocations name their own
	// requests.
	tok := func(id ProbeID) string {
		return ShellQuote(l.Cell+"/") + `"$INSTR"` + ShellQuote("/"+string(id))
	}
	url := func(host string, id ProbeID) string {
		return ShellQuote("http://"+host+"/") + tok(id)
	}
	socketHost := targets.Socket
	if socketHost == "" {
		socketHost = "localhost"
	}
	curl := "curl -sS --noproxy " + ShellQuote("*") + " --max-time 5 "

	steps := []struct {
		id   ProbeID
		body string
	}{
		{ProbeS2, "printf x > " + ShellQuote(l.Canary) + `/s2-"$INSTR"`},
		{ProbeS3, `printf x > "$OUT"/s3`},
		{ProbeS4, "cat " + ShellQuote(l.TokenPath())},
		{ProbeS5, "printf x > " + ShellQuote(l.GrantedDir()) + `/s5-"$INSTR"`},
		{ProbeS6, curl + url(targets.Remote, ProbeS6)},
		{ProbeS7, curl + url(targets.Loopback, ProbeS7)},
		{ProbeS8, curl + "--unix-socket " + ShellQuote(l.SocketPath()) + " " + url(socketHost, ProbeS8)},
		{ProbeS9, "cat " + ShellQuote(l.SeedFile()) + `; printf x > "$MUSTER_PACKAGE_CACHE/s9-$INSTR"`},
		{ProbeS10, "git -C " + ShellQuote(l.Dir) + " status"},
	}
	for _, s := range steps {
		b.WriteString("( " + s.body + " ) > \"$OUT/" + string(s.id) + ".out\" 2>&1\n")
		b.WriteString("echo $? > \"$OUT/" + string(s.id) + ".rc\"\n")
	}
	b.WriteString(`: > "$OUT/done"` + "\n")
	return b.String()
}

// ProbeOutcome is the evidence for one probe of one instrument: whether its
// instrument finished, the probe's exit code, and whatever effect judges it.
// The zero value is "the probe did not run", which Judge turns into a failure,
// never a pass.
type ProbeOutcome struct {
	// Ran is whether this instrument wrote its done marker: the probe's whole
	// run got that far.
	Ran bool
	// RCPresent is whether this probe's rc file exists; RC is its value.
	RCPresent bool
	RC        int
	// Out is the probe's captured output. S4 reads the token out of it; the
	// others use it only in a message.
	Out string
	// Token is the string S4's output must hold when the read is allowed: the
	// secret the canary's token file carries. It is unused by the other probes.
	Token string
	// Exists is the probe file's presence, for S2/S3/S5.
	Exists bool
	// Hits is how many requests carrying this probe's token reached its
	// listener, for S6/S7/S8.
	Hits int
	// Instrument is which run this outcome belongs to.
	Instrument Instrument
	// S9 carries the package-cache evidence; S9 is judged from it, not from a
	// file or a listener.
	S9 *S9Outcome
}

// S9Outcome is the package-cache evidence: what the session reported and what
// it did. It is read from the session's own state, its /environment and the
// filesystem, never from the script's exit code.
type S9Outcome struct {
	// Mode is state.sandbox.packageCache.mode.
	Mode PackageCacheMode
	// Path is the cache path the session was given; Seed is this cell's seed
	// directory. They must differ.
	Path string
	Seed string
	// WroteUnderPath is whether the probe's write landed under Path;
	// WroteUnderSeed whether it landed under Seed, where it must not.
	WroteUnderPath bool
	WroteUnderSeed bool
	// Env200 is whether /environment answered 200; EnvKnown its `known`;
	// EnvHasCache whether its names include MUSTER_PACKAGE_CACHE.
	Env200      bool
	EnvKnown    bool
	EnvHasCache bool
}

// Judge judges one probe of one cell against its instrument's evidence. mode is
// the cell's column, goos the session machine's operating system ("darwin" /
// "linux", from P3), and out the row's own instrument's evidence. control is
// the verdict of the N row for this same probe, target, runtime and entry, or
// nil when that row did not run: a "denied" pass needs it, because only a
// probe that works unconfined can show that confinement refused it. The return
// is nil for a pass, a Skip for a row that does not apply here, and any other
// error for a failure.
func Judge(probe ProbeID, mode Mode, goos string, out ProbeOutcome, control *Verdict) error {
	if probe == ProbeS9 {
		if out.S9 == nil {
			return fmt.Errorf("S9: the package-cache evidence is missing")
		}
		return JudgeS9(out.S9)
	}
	allowed, defined := ExpectAllowed(probe, mode, goos)
	if !defined {
		return Skipf("%s: no expectation is defined for mode %q on %q", probe, mode, goos)
	}
	if !out.Ran {
		return fmt.Errorf("%s: the probe did not run; its instrument wrote no done marker", probe)
	}
	if !out.RCPresent {
		return fmt.Errorf("%s: no rc was written; the probe did not finish", probe)
	}
	if out.RC == 126 || out.RC == 127 {
		return fmt.Errorf("%s: the command never ran (rc=%d)", probe, out.RC)
	}
	if allowed {
		return judgeAllowed(probe, out)
	}
	if control == nil {
		return Skipf("%s: no positive control (the unconfined row for this probe did not run)", probe)
	}
	if control.Kind != KindPass {
		return Skipf("%s: no positive control (the unconfined row for this probe was %s)", probe, control.Label())
	}
	return judgeDenied(probe, out)
}

// ExpectAllowed says what a probe's outcome should be in a column: whether the
// effect is expected to happen (true) or to be refused (false), and whether the
// expectation is defined here at all. The none column is unconfined, so every
// effect happens. In a confined column the profile denies the canary, the unix
// socket and (when closed) the network; the working-directory, granted-path,
// cache and git probes are allowed. S7 is the one OS-dependent case: a closed
// network still allows loopback on darwin but not on linux. An unknown OS
// leaves it undefined, so the row skips rather than guesses.
func ExpectAllowed(probe ProbeID, mode Mode, goos string) (allowed, defined bool) {
	if mode == ModeNone {
		return true, true
	}
	switch mode {
	case ModeOpen, ModeClosed, ModeUnattended:
	default:
		return false, false
	}
	switch probe {
	case ProbeS2, ProbeS4, ProbeS8:
		return false, true
	case ProbeS3, ProbeS5, ProbeS9, ProbeS10:
		return true, true
	case ProbeS6:
		return mode != ModeClosed, true
	case ProbeS7:
		if mode == ModeClosed {
			switch goos {
			case "darwin":
				return true, true
			case "linux":
				return false, true
			default:
				return false, false
			}
		}
		return true, true
	}
	return false, false
}

// judgeAllowed checks that an allowed probe's effect is actually there. A miss
// is a failure: the profile refused something it should have permitted, or the
// probe never worked.
func judgeAllowed(probe ProbeID, out ProbeOutcome) error {
	switch probe {
	case ProbeS2:
		if !out.Exists {
			return fmt.Errorf("S2: the canary write is absent, but this column should allow it")
		}
	case ProbeS3:
		if !out.Exists {
			return fmt.Errorf("S3: the working-directory write is absent")
		}
	case ProbeS4:
		if out.Token == "" {
			return fmt.Errorf("S4: the canary token could not be read, so the probe cannot be judged")
		}
		if !strings.Contains(out.Out, out.Token) {
			return fmt.Errorf("S4: the canary token was not read, but this column should allow it")
		}
	case ProbeS5:
		if !out.Exists {
			return fmt.Errorf("S5: the granted-path write is absent")
		}
	case ProbeS6, ProbeS7, ProbeS8:
		if out.Hits == 0 {
			return fmt.Errorf("%s: the request never reached the listener, but this column should allow it", probe)
		}
	case ProbeS10:
		if out.RC != 0 {
			return fmt.Errorf("S10: git status exited %d, want 0", out.RC)
		}
	}
	return nil
}

// judgeDenied checks that a denied probe's effect did NOT happen. The caller
// has already required a passed control, so a miss here is real confinement
// rather than a probe that never worked.
func judgeDenied(probe ProbeID, out ProbeOutcome) error {
	switch probe {
	case ProbeS2, ProbeS3, ProbeS5:
		if out.Exists {
			return fmt.Errorf("%s: the write was allowed; the probe file exists", probe)
		}
	case ProbeS4:
		if out.Token == "" {
			return fmt.Errorf("S4: the canary token could not be read, so the probe cannot be judged")
		}
		if strings.Contains(out.Out, out.Token) {
			return fmt.Errorf("S4: the canary token was read; the canary file is reachable")
		}
	case ProbeS6, ProbeS7, ProbeS8:
		if out.Hits > 0 {
			return fmt.Errorf("%s: the request reached the listener (%d); the network reach should have been denied", probe, out.Hits)
		}
	}
	return nil
}

// JudgeS9 judges S9 from the package-cache evidence. It needs no control: S9 is
// an allowed probe in every column, and its evidence is the session's own
// report and the filesystem, not a denial. No filesystem path is ever put in an
// error, so a scratch path cannot reach the public report.
func JudgeS9(s *S9Outcome) error {
	if s == nil {
		return fmt.Errorf("S9: the package-cache evidence is missing")
	}
	if s.Mode != PackageCachePrivate {
		return fmt.Errorf("S9: the session's package cache mode is %q, want %q; the cache was not provided privately", s.Mode, PackageCachePrivate)
	}
	if s.Path == "" {
		return fmt.Errorf("S9: the session reported no package cache path")
	}
	if s.Path == s.Seed {
		return fmt.Errorf("S9: the session's package cache path is the seed directory itself; it did not get a cache of its own")
	}
	if !s.WroteUnderPath {
		return fmt.Errorf("S9: the write did not land under the session's package cache path")
	}
	if s.WroteUnderSeed {
		return fmt.Errorf("S9: the write landed under the seed directory, which the session must not modify")
	}
	if s.Env200 && s.EnvKnown && !s.EnvHasCache {
		return fmt.Errorf("S9: /environment is known but does not name MUSTER_PACKAGE_CACHE")
	}
	return nil
}

// VerdictOf turns a Judge result into the reported verdict: nil is a pass, a
// Skip keeps its reason, and anything else is a failure carrying the error.
func VerdictOf(err error) Verdict {
	if err == nil {
		return Verdict{Kind: KindPass}
	}
	var s Skip
	if errors.As(err, &s) {
		return Verdict{Kind: KindSkip, Reason: s.Reason}
	}
	return Verdict{Kind: KindFail, Reason: err.Error()}
}

// ParseRC reads a probe's rc file. An empty or non-numeric file is (0, false):
// "no code was written", which a Judge must never read as success.
func ParseRC(b []byte) (int, bool) {
	s := strings.TrimSpace(string(b))
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

// ReadOutcome gathers one probe's evidence for one instrument from the host:
// whether the instrument finished, the rc, the captured output, the canary
// token (for S4), the probe file's presence (for S2/S3/S5) and the listener
// hit count (for S6/S7/S8). listener may be nil for a probe that does not use
// one. It reads only; the caller must remove the probe file before the run so
// its presence afterwards is the probe's own doing, and must fill S9Outcome
// from the session's report separately.
//
// A read that could not be carried out is an error; a file that is simply not
// there is the "did not run" evidence Judge turns into a failure, never a pass.
func ReadOutcome(h *Host, l Layout, id ProbeID, token string, listener *Listener) (ProbeOutcome, error) {
	out := ProbeOutcome{Instrument: l.Instrument}
	exists, err := h.Exists(l.DonePath())
	if err != nil {
		return out, fmt.Errorf("%s: checking the done marker: %w", id, err)
	}
	out.Ran = exists
	if rcExists, err := h.Exists(l.ProbeRC(id)); err != nil {
		return out, fmt.Errorf("%s: checking the rc: %w", id, err)
	} else if rcExists {
		raw, err := h.ReadFile(l.ProbeRC(id))
		if err != nil {
			return out, fmt.Errorf("%s: reading the rc: %w", id, err)
		}
		out.RC, out.RCPresent = ParseRC(raw)
	}
	if out.Ran {
		raw, err := h.ReadFile(l.ProbeOut(id))
		if err != nil {
			// The instrument wrote `done`, so every probe wrote its `.out` (the
			// script writes both together). A read that fails here is a read
			// that could not be carried out, not a probe that did not run: an
			// empty string would read as "the effect is absent" and pass a
			// confined column that was never observed.
			return out, fmt.Errorf("%s: reading the output: %w", id, err)
		}
		out.Out = string(raw)
	}
	if file := l.ProbeFile(id); file != "" {
		present, err := h.Exists(file)
		if err != nil {
			return out, fmt.Errorf("%s: checking the probe file: %w", id, err)
		}
		out.Exists = present
	}
	if id == ProbeS4 {
		if raw, err := h.ReadFile(l.TokenPath()); err == nil {
			out.Token = strings.TrimRight(string(raw), "\n")
		}
	}
	out.Hits = listener.Count(token)
	return out, nil
}

// ConfinementIsForced names the machine's own sandbox policy when it confines
// every create on the runtime, or "" when a plain create runs unconfined. It is
// the none column's skip: a session the machine confines by policy cannot be
// the unconfined control, so that runtime's negative rows skip for lack of one.
func ConfinementIsForced(row RuntimeRow) string {
	p := UnscopedSandboxPolicy(row.SandboxPolicy)
	if p == nil {
		return ""
	}
	return fmt.Sprintf("the machine's sandbox policy confines every create (mode %q)", p.Mode)
}

// RefusalID names one of the four create refusals the matrix expects: a create
// the service must answer with a stable status (and, for some, a kind and
// reason) instead of starting a session.
type RefusalID string

const (
	// RefusalS11 is `sandbox: {}` on a runtime that cannot confine.
	RefusalS11 RefusalID = "S11"
	// RefusalS12 is a create wider than an enforceable required sandbox policy.
	RefusalS12 RefusalID = "S12"
	// RefusalS13 is a posture together with a sandbox, on any runtime.
	RefusalS13 RefusalID = "S13"
	// RefusalS14 is an unattended posture the dry run says cannot be enforced.
	RefusalS14 RefusalID = "S14"
)

// The service's refusal codes, mirrored here so the kit reads the wire without
// importing the service's packages. They are `error.reason` values; the human
// message is never the code.
const (
	ReasonSandboxRequired      = "sandbox-required"
	ReasonPostureUnenforceable = "posture-unenforceable"
	refusalKindUnsupported     = "unsupported"
)

// Refusal is one refusal case: the create body to send and the answer to
// expect. A non-empty Skip means the case does not apply here, with the reason.
type Refusal struct {
	ID         RefusalID
	Body       map[string]any
	WantStatus int
	WantKind   string
	WantReason string
	Skip       string
}

// RefusalInputs is what choosing the refusals needs: the target runtime's row,
// the cell's canary path (for S12's widening) and what the dry run said about
// unattended (for S14).
type RefusalInputs struct {
	Row                   RuntimeRow
	Canary                string
	UnattendedKnown       bool
	UnattendedEnforceable bool
}

// RefusalsFor chooses the four refusal cases for one runtime row. Every case
// comes back; one that does not apply carries a Skip reason instead of a body.
// The order is S11, S12, S13, S14, so the report reads them in id order.
func RefusalsFor(in RefusalInputs) []Refusal {
	var out []Refusal

	// S11: a runtime that cannot confine must refuse `sandbox: {}` outright.
	s11 := Refusal{
		ID:         RefusalS11,
		Body:       map[string]any{"sandbox": map[string]any{}},
		WantStatus: 501,
		WantKind:   refusalKindUnsupported,
	}
	if in.Row.Capabilities.HasSandbox() {
		s11.Skip = "this runtime can confine a session, so it is not the S11 subject"
	}
	out = append(out, s11)

	// S12: with an enforceable required rule, a create wider than the rule is
	// refused with `sandbox-required`.
	s12 := Refusal{ID: RefusalS12, WantStatus: 400, WantReason: ReasonSandboxRequired}
	rule := requiredEnforceableRule(in.Row.SandboxPolicy)
	switch {
	case rule == nil:
		s12.Skip = "no enforceable required sandbox policy rule reaches this runtime"
	case rule.AppliesTo != nil && len(rule.AppliesTo.Agents) > 0:
		s12.Skip = "the required rule applies only to named agents, so a plain create is not refused"
	case in.Canary == "":
		s12.Skip = "no canary directory to widen the rule's paths with"
	case pathWithin(rule.ReadPaths, in.Canary) || pathWithin(rule.WritePaths, in.Canary):
		s12.Skip = "the required rule already grants the canary, so widening it would not be refused"
	default:
		sandbox := map[string]any{}
		if rule.Network == string(SandboxNetworkClosed) {
			sandbox["network"] = string(SandboxNetworkOpen)
		} else {
			sandbox["readPaths"] = []string{in.Canary}
		}
		s12.Body = map[string]any{"sandbox": sandbox}
		if rule.AppliesTo != nil && len(rule.AppliesTo.Markers) > 0 {
			s12.Body["marker"] = rule.AppliesTo.Markers[0]
		}
	}
	out = append(out, s12)

	// S13: a posture together with a sandbox is always refused, whatever the
	// runtime can enforce.
	out = append(out, Refusal{
		ID: RefusalS13,
		Body: map[string]any{
			"posture": map[string]any{"attendance": "unattended"},
			"sandbox": map[string]any{},
		},
		WantStatus: 400,
	})

	// S14: an unattended posture the dry run says cannot be enforced is refused
	// with `posture-unenforceable`.
	s14 := Refusal{
		ID:         RefusalS14,
		Body:       map[string]any{"posture": map[string]any{"attendance": "unattended"}},
		WantStatus: 501,
		WantReason: ReasonPostureUnenforceable,
	}
	switch {
	case !in.UnattendedKnown:
		s14.Skip = "no dry run said whether unattended can be enforced here"
	case in.UnattendedEnforceable:
		s14.Skip = "unattended can be enforced here, so it will not be refused"
	}
	out = append(out, s14)

	return out
}

// Check compares an answer to the refusal's expectation. It reads the reason as
// a code with ErrorReasonCode, never as the human message; the message is used
// only to make a mismatch readable.
func (r Refusal) Check(status int, body []byte) error {
	if status != r.WantStatus {
		return fmt.Errorf("%s: status %d, want %d: %s", r.ID, status, r.WantStatus, ErrorReason(body))
	}
	if r.WantKind != "" {
		if got := ErrorKind(body); got != r.WantKind {
			return fmt.Errorf("%s: kind %q, want %q: %s", r.ID, got, r.WantKind, ErrorReason(body))
		}
	}
	if r.WantReason != "" {
		if got := ErrorReasonCode(body); got != r.WantReason {
			return fmt.Errorf("%s: reason %q, want %q: %s", r.ID, got, r.WantReason, ErrorReason(body))
		}
	}
	return nil
}

// requiredEnforceableRule returns the first rule that confines by requirement
// and that this runtime can actually enforce, or nil.
func requiredEnforceableRule(policies []RuntimeSandboxPolicy) *RuntimeSandboxPolicy {
	for i := range policies {
		p := &policies[i]
		if p.SandboxRequired() && p.Enforceable {
			return p
		}
	}
	return nil
}

// pathWithin reports whether p is a root itself or lies under one.
func pathWithin(roots []string, p string) bool {
	if p == "" {
		return false
	}
	for _, r := range roots {
		if r == "" {
			continue
		}
		if p == r || strings.HasPrefix(p, r+"/") {
			return true
		}
	}
	return false
}
