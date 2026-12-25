package tmux

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/statusline"
)

// Plan limits for the terminal runtime, from the engine's status line (muster #577).
//
// The CLI's status line command is handed a JSON document that carries the plan's
// usage windows once the CLI has seen them (internal/statusline says how they get
// from there to a file). The only way to receive it is to be the status line, so a
// session that is to report figures is started with the service's own relay
// command in that slot. That replaces the person's own status line, which is why
// it is an OPT-IN and never the default: with it off, this file does nothing at all
// and the session's status line is exactly what the person configured.
//
// # Where the opt-in is
//
// A create may say `statusLinePlanLimits` either way, and a machine may default it
// on (WithStatusLineRelay). The create wins, so a person can opt a session out on a
// machine that opts in and the reverse.
//
// # One --settings
//
// The CLI takes ONE `--settings`: measured on 2.1.347, a command line with two
// applied neither (the permission mode and model each named in one were both
// ignored). A create may carry launch `settings` of its own (#247), so with the
// opt-in on the two are merged into one owner-only file and that file is the only
// `--settings` the session gets. A create whose settings already name `statusLine`
// is refused: which of the two should win is the caller's to say.

const (
	// statusLineDirName is where the per-session directories live, under the state
	// directory.
	statusLineDirName = "statusline"

	// statusLineProvider is the id the terminal runtime's credential row carries.
	statusLineProvider = "anthropic"
)

// Reasons the credential row carries no figures. Each is a sentence for a person
// and names no path, token or session.
const (
	statusLineReasonOff = "this service does not configure the engine's status line, which is where the plan's usage " +
		"comes from; opt in with statusLinePlanLimits on a create, or for the whole machine in the service configuration"
	statusLineReasonNone = "no session started with statusLinePlanLimits has reported plan usage yet; the engine reports a " +
		"window once it has seen it"
	statusLineReasonOwnCredential = "the sessions started with statusLinePlanLimits run on credentials of their own; " +
		"figures are reported for the accounts this machine holds only"
	statusLineReasonAccountNone = "no session on this account started with statusLinePlanLimits has reported plan usage " +
		"yet; the engine reports a window once it has seen it"
	statusLineReasonOtherSignIn = "the figures held for this account were reported under a sign-in it does not name now"
)

// statusLineConfig is what WithStatusLineRelay set.
type statusLineConfig struct {
	// exe is the absolute path of the service's own binary, which the engine runs
	// as `exe statusline-relay`.
	exe string
	// defaultOn is the per-machine opt-in.
	defaultOn bool
}

// WithStatusLineRelay sets how the driver relays the engine's status line (muster
// #577): exe is the absolute path of the service's own binary (the relay is its
// `statusline-relay` subcommand) and defaultOn is the per-machine opt-in. An empty
// exe means this driver cannot relay, whatever a create asks.
func WithStatusLineRelay(exe string, defaultOn bool) Option {
	return func(d *Driver) { d.statusLine = statusLineConfig{exe: exe, defaultOn: defaultOn} }
}

// statusLineRoot is where the per-session directories live, or why this driver has
// none.
func (d *Driver) statusLineRoot() (string, string) {
	if d.store == nil || d.store.Dir() == "" {
		return "", "this driver has no state directory to keep a session's plan usage in"
	}
	return filepath.Join(d.store.Dir(), statusLineDirName), ""
}

// canRelayStatusLine is whether this driver can start a session with the relay: it
// needs the default command builder (the flag is passed through it), the service's
// own binary to run, and a state directory to keep figures in.
func (d *Driver) canRelayStatusLine() bool {
	_, why := d.statusLineRoot()
	return d.buildsClaudeArgv && d.statusLine.exe != "" && why == ""
}

// statusLineWanted is the opt-in as it applies to spec: the create's own say, else
// the conversation it resumes if that ran with the relay (muster #594), else the
// machine's.
func (d *Driver) statusLineWanted(spec fleet.SessionSpec) bool {
	if spec.StatusLinePlanLimits != nil {
		return *spec.StatusLinePlanLimits
	}
	if d.resumedStatusLineOptIn(spec) {
		return true
	}
	return d.statusLine.defaultOn
}

// checkStatusLine is the driver's refusal, made before any side effect, of an
// opt-in it cannot honour or must not. A machine default that cannot be honoured is
// not a refusal: the machine said "when you can", the create said nothing, and the
// session starts as it would with the opt-in off.
func (d *Driver) checkStatusLine(spec fleet.SessionSpec) error {
	if !d.statusLineWanted(spec) {
		return nil
	}
	if !d.canRelayStatusLine() {
		if spec.StatusLinePlanLimits != nil {
			why := "its command line is built by a replacement builder that is not known to pass the flag that sets the status line"
			if _, w := d.statusLineRoot(); w != "" {
				why = w
			} else if d.statusLine.exe == "" {
				why = "it does not know the path of the service's own binary"
			}
			return &fleet.Error{
				Kind:    fleet.ErrorUnsupported,
				Message: "create: this driver cannot relay the engine's status line (" + why + "); leave out statusLinePlanLimits (#577)",
				Machine: d.machine,
			}
		}
		return nil
	}
	if keys := fleet.LaunchSettingsKeys(spec.Settings); slices.Contains(keys, "statusLine") {
		return &fleet.Error{
			Kind: fleet.ErrorInvalid,
			Message: "create: settings names statusLine, and statusLinePlanLimits puts the service's own command in that slot; " +
				"send one of the two (#577)",
			Machine: d.machine,
		}
	}
	return nil
}

// statusLinePrep is what one create's opt-in becomes.
type statusLinePrep struct {
	dir  string
	args []string
	drop func()
}

// prepareStatusLine writes the session's settings file into the directory called
// id and returns the flag that loads it, or nil when this session is not relayed. built.Settings is cleared
// because the file carries them. isolated is the create's isolateConfiguration.
func (d *Driver) prepareStatusLine(spec fleet.SessionSpec, id string, built *fleet.SessionSpec) (*statusLinePrep, error) {
	if !d.statusLineWanted(spec) || !d.canRelayStatusLine() {
		return nil, nil
	}
	root, _ := d.statusLineRoot()
	dir, err := makeSessionDir(root, id)
	if err != nil {
		return nil, fmt.Errorf("create: preparing the status line relay: %w", err)
	}
	drop := func() { _ = os.RemoveAll(dir) }
	// muster #793: the relay stamps each reading with the account it reads here,
	// so it has to be the one this session runs on: an account folder's own
	// state file, not the machine's.
	accountPath := d.credentialPath
	if folder, err := d.accountFolder(spec.Env); err == nil && folder != "" {
		accountPath = accountfolder.StateFileIn(folder)
	}
	merged, err := statusLineSettings(spec, d.statusLine.exe, dir, credentialIdentity(spec.Env), accountPath)
	if err != nil {
		drop()
		return nil, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + err.Error() + " (#577)", Machine: d.machine}
	}
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, merged, 0o600); err != nil {
		drop()
		return nil, fmt.Errorf("create: preparing the status line relay: %w", err)
	}
	built.Settings = nil
	return &statusLinePrep{dir: dir, args: []string{"--settings", path}, drop: drop}, nil
}

// statusLineSettings is the one settings document the session starts with: the
// create's own launch settings (already validated) and the relay as the status line.
func statusLineSettings(spec fleet.SessionSpec, exe, dir, credential, accountPath string) ([]byte, error) {
	doc := map[string]json.RawMessage{}
	if s, err := fleet.ValidateLaunchSettings(spec.PermissionMode, spec.Settings); err != nil {
		return nil, err
	} else if s != "" {
		if err := json.Unmarshal([]byte(s), &doc); err != nil {
			return nil, err
		}
	}
	if _, has := doc["statusLine"]; has {
		return nil, fmt.Errorf("settings names statusLine, and statusLinePlanLimits puts the service's own command in that slot")
	}
	line, err := json.Marshal(map[string]string{
		"type":    "command",
		"command": statusLineCommand(exe, dir, credential, accountPath, spec.IsolateConfiguration),
	})
	if err != nil {
		return nil, err
	}
	doc["statusLine"] = line
	return json.Marshal(doc)
}

// statusLineCommand is the shell command the engine runs for its status line. Every
// word is quoted: the binary's and the directory's paths are the service's own, but
// they may hold a space. accountPath is the engine's account metadata file for the
// folder the session runs on; the relay reads it on every run (never at create) so
// a login switch mid-session is seen, and it is passed only when the driver knows
// one.
func statusLineCommand(exe, dir, credential, accountPath string, isolated bool) string {
	parts := []string{shQuote(exe), "statusline-relay", "--dir", shQuote(dir), "--credential", shQuote(credential)}
	if accountPath != "" {
		parts = append(parts, "--account", shQuote(accountPath))
	}
	if isolated {
		parts = append(parts, "--isolated")
	}
	return strings.Join(parts, " ")
}

// withStatusLineGrant is a sandbox request that also lets the relay run: read the
// service's binary and settings file, write the session's own directory. Never
// mutates the caller's request.
func withStatusLineGrant(sb *fleet.SandboxSpec, exe, dir string) *fleet.SandboxSpec {
	out := *sb
	out.ReadPaths = slices.Clone(sb.ReadPaths)
	out.WritePaths = slices.Clone(sb.WritePaths)
	if !slices.Contains(out.ReadPaths, fleet.AbsolutePath(exe)) {
		out.ReadPaths = append(out.ReadPaths, fleet.AbsolutePath(exe))
	}
	if !slices.Contains(out.WritePaths, fleet.AbsolutePath(dir)) {
		out.WritePaths = append(out.WritePaths, fleet.AbsolutePath(dir))
	}
	return &out
}

// sessionFigures is what the relayed sessions' files say.
type sessionFigures struct {
	// root is false when this driver has nowhere to keep figures.
	root bool
	// reporting is true when some session has a relay directory.
	reporting bool
	// byCredential holds each file's readings under the credential its session
	// runs on. A file holding only a baseline adds none (muster #772).
	byCredential map[string][]statusline.AccountReading
}

// readSessionFigures reads every session's figures file.
func (d *Driver) readSessionFigures() sessionFigures {
	out := sessionFigures{byCredential: map[string][]statusline.AccountReading{}}
	root, why := d.statusLineRoot()
	if why != "" {
		return out
	}
	out.root = true
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		out.reporting = true
		f, err := statusline.ReadFile(filepath.Join(root, e.Name(), statusline.FileName))
		if err != nil || len(f.Accounts) == 0 {
			continue
		}
		out.byCredential[f.Credential] = append(out.byCredential[f.Credential], f.Accounts...)
	}
	return out
}

// readingsUnder is the readings that belong to the sign-in a configuration folder
// holds now, signedIn: those stamped with its address, and those the relay could
// not stamp, which are given it. A reading stamped with another address is left
// out rather than filed under an account it may not be of (muster #793): a
// session started by a build that told its relay the machine's own state file
// stamps the folder's figures with the machine's address for as long as it runs.
func readingsUnder(readings []statusline.AccountReading, signedIn string) []statusline.AccountReading {
	var out []statusline.AccountReading
	for _, r := range readings {
		if r.Account.Email == "" {
			r.Account.Email = signedIn
		}
		if r.Account.Email == signedIn {
			out = append(out, r)
		}
	}
	return out
}

// folderSignIn is the account an account folder's state file names now, or the
// zero account when it names none or cannot be read. A link is not followed.
func folderSignIn(folder string) statusline.Account {
	raw, err := accountfolder.ReadStateFile(accountfolder.StateFileIn(folder), false)
	if err != nil {
		return statusline.Account{}
	}
	a, err := statusline.ParseAccount(raw)
	if err != nil {
		return statusline.Account{}
	}
	return a
}

// Credentials implements driver.CredentialReporter for the terminal runtime (muster
// #577, #632, #793): one row per account this machine's sign-ins have reported
// under, each naming that account (email, plan) and carrying that account's
// figures. The account signed in to the machine's own folder is always a row,
// even before it has reported any figures. It reads files this service's own
// relay wrote and the account folders' state files, and makes no request to the
// engine or a provider.
//
// The rows are the machine's own sign-in and its account folders. A session that
// was handed a token (credentialVars) runs on another account whose figures a
// row would misstate, so those sessions' figures are not used, and when they are
// all there is the single row says so.
//
// A machine whose person switches between two logins keeps two rows: the readings
// the relay stamped with the account it was signed in to when it recorded them are
// grouped by that account, never merged across a switch. A reading the relay could
// not stamp (no account metadata to read) is attributed to whoever is signed in
// now to the folder its session runs on, so a build with no reader still reports
// one row as before.
//
// A row's plan (muster #732) is the plan the store names now for an account
// signed in now, so an idle session's older saved word never holds the row back;
// another account's row takes its newest reading that names one (rowPlan).
func (d *Driver) Credentials() []fleet.RuntimeCredential {
	if !d.buildsClaudeArgv {
		return nil
	}
	current := d.readCredentialAccount()
	figures := d.readSessionFigures()
	if !figures.root {
		return []fleet.RuntimeCredential{d.credentialRow(current, &fleet.PlanLimits{Reason: statusLineReasonOff})}
	}
	type accountFigures struct {
		account  statusline.Account
		readings []statusline.AccountReading
	}
	var order []string
	groups := map[string]*accountFigures{}
	group := func(email string) *accountFigures {
		g := groups[email]
		if g == nil {
			g = &accountFigures{account: statusline.Account{Email: email}}
			groups[email] = g
			order = append(order, email)
		}
		return g
	}
	for _, r := range figures.byCredential[credentialDefault] {
		email := r.Account.Email
		if email == "" {
			email = current.Email
		}
		g := group(email)
		g.readings = append(g.readings, r)
	}
	// signedIn is each address's account as a state file names it now; the
	// machine's own wins over a folder signed in to the same address.
	signedIn := map[string]statusline.Account{}
	other := false
	rest := maps.Clone(figures.byCredential)
	delete(rest, credentialDefault)
	if len(rest) > 0 {
		held, err := d.heldAccounts()
		if err != nil {
			log.Printf("tmux: the account folders' plan figures are left out: %s", logtext.Text(err.Error(), logErrorMax))
		}
		for _, a := range held {
			readings, has := rest[a.digest]
			if a.folder == "" || !has {
				continue
			}
			delete(rest, a.digest)
			account := folderSignIn(a.folder)
			if account.Email == "" {
				continue
			}
			signedIn[account.Email] = account
			if mine := readingsUnder(readings, account.Email); len(mine) > 0 {
				g := group(account.Email)
				g.readings = append(g.readings, mine...)
			}
		}
		// What no held account claims ran on a token.
		other = err == nil && len(rest) > 0
	}
	if current.Email != "" {
		signedIn[current.Email] = current
	}
	// noFigures is the reason a row carries when the machine can attribute no
	// reading to it, by the same rule the single-row fallback used.
	noFigures := func() *fleet.PlanLimits {
		switch {
		case other:
			return &fleet.PlanLimits{Reason: statusLineReasonOwnCredential}
		case figures.reporting || d.statusLine.defaultOn:
			return &fleet.PlanLimits{Reason: statusLineReasonNone}
		}
		return &fleet.PlanLimits{Reason: statusLineReasonOff}
	}
	// The machine's own sign-in is always a row, even before it has reported any
	// figures: naming it is the point of the row (muster #632).
	if current.Email != "" {
		group(current.Email)
	}
	if len(order) > 0 {
		rows := make([]fleet.RuntimeCredential, 0, len(order))
		for _, key := range order {
			g := groups[key]
			account := g.account
			account.Plan = rowPlan(key, g.readings, signedIn[key])
			limits := noFigures()
			if len(g.readings) > 0 {
				limits = mergedPlanLimits(g.readings, d.now())
			}
			rows = append(rows, d.credentialRow(account, limits))
		}
		sort.Slice(rows, func(i, j int) bool { return accountEmail(rows[i]) < accountEmail(rows[j]) })
		return rows
	}
	return []fleet.RuntimeCredential{d.credentialRow(current, noFigures())}
}

// accountPlanLimits is one held account's figures for the account list (muster
// #793): what the sessions on its own credential reported under the address it is
// signed in to now. It is never nil.
func (d *Driver) accountPlanLimits(a heldAccount, signedIn string, figures sessionFigures) *fleet.PlanLimits {
	if !figures.root {
		return &fleet.PlanLimits{Reason: statusLineReasonOff}
	}
	readings := figures.byCredential[a.digest]
	mine := readingsUnder(readings, signedIn)
	switch {
	case len(mine) > 0:
		return mergedPlanLimits(mine, d.now())
	case len(readings) > 0:
		return &fleet.PlanLimits{Reason: statusLineReasonOtherSignIn}
	case figures.reporting || d.statusLine.defaultOn:
		return &fleet.PlanLimits{Reason: statusLineReasonAccountNone}
	}
	return &fleet.PlanLimits{Reason: statusLineReasonOff}
}

// rowPlan is the plan a credentials row names. The account signed in now takes
// the plan the engine's store names as read now, when it names one, so a saved
// reading from before a plan change never holds the row at the old word. Any
// other account — and a signed-in account whose store names no plan — takes the
// plan of its newest reading that names one, never the order the session
// directories happen to be read in (muster #732). Newest is by the reading's
// proven read time, and by fetchedAt only between readings that have none, so a
// reading an older build re-stamped on an idle redraw ranks below a proven one
// (muster #772). Empty when nothing names one.
func rowPlan(email string, readings []statusline.AccountReading, current statusline.Account) string {
	if email == current.Email && current.Plan != "" {
		return current.Plan
	}
	var plan string
	var proven, saved time.Time
	for _, r := range readings {
		if r.Account.Plan == "" {
			continue
		}
		p := r.ProvenAt()
		if plan == "" || p.After(proven) || (p.Equal(proven) && r.FetchedAt.After(saved)) {
			plan, proven, saved = r.Account.Plan, p, r.FetchedAt
		}
	}
	return plan
}

// credentialRow is one engine-store row for an account and its figures.
func (d *Driver) credentialRow(account statusline.Account, limits *fleet.PlanLimits) fleet.RuntimeCredential {
	return fleet.RuntimeCredential{
		Provider:   statusLineProvider,
		Kind:       fleet.CredentialSubscription,
		Source:     fleet.SourceEngineStore,
		State:      fleet.CredentialUsable,
		Account:    credentialAccount(account),
		PlanLimits: limits,
	}
}

// readCredentialAccount is the account the engine's own store says this machine is
// signed in to, or the zero account when there is no store or it could not be
// read. It reads only the email and the plan, never a token.
func (d *Driver) readCredentialAccount() statusline.Account {
	if d.credentialPath == "" {
		return statusline.Account{}
	}
	return statusline.ReadAccount(d.credentialPath)
}

// mergedPlanLimits is the figures of one account across the readings that reported
// it. It is never nil: a group with no live window says so, as every row does.
func mergedPlanLimits(readings []statusline.AccountReading, now time.Time) *fleet.PlanLimits {
	windows, at, ok := statusline.Merge(readings, now)
	if !ok {
		return &fleet.PlanLimits{Reason: statusLineReasonNone}
	}
	out := &fleet.PlanLimits{Available: true}
	for _, w := range windows {
		out.Windows = append(out.Windows, fleet.PlanWindow{Window: w.Window, UsedPercent: w.UsedPercent, ResetsAt: w.ResetsAt.UTC()})
	}
	at = at.UTC().Truncate(time.Second)
	out.FetchedAt = &at
	return out
}

// credentialAccount is the account as a credential row carries it, or nil when
// nothing names one. The plan is null on the wire when the engine named none.
func credentialAccount(a statusline.Account) *fleet.RuntimeCredentialAccount {
	if a.Email == "" && a.Plan == "" {
		return nil
	}
	out := &fleet.RuntimeCredentialAccount{Email: a.Email}
	if a.Plan != "" {
		plan := a.Plan
		out.Plan = &plan
	}
	return out
}

// accountEmail is a row's account email, for a stable row order.
func accountEmail(r fleet.RuntimeCredential) string {
	if r.Account == nil {
		return ""
	}
	return r.Account.Email
}

var _ interface {
	Credentials() []fleet.RuntimeCredential
} = (*Driver)(nil)
