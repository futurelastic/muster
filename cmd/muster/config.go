package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/credrule"
	"github.com/futurelastic/muster/internal/drivers/codex"
	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// fileConfig is the on-disk form of what a fleet member needs to know about
// everyone else (§6, §7.2).
//
// It is a file rather than more environment variables because a principal
// table is a table: names, secrets and per-verb grants do not survive being
// flattened into a delimiter-separated string without becoming unreadable and
// unreviewable. Peers are statically configured (§7.2), so a file that an
// operator edits and can diff is the right shape.
//
// Nothing here has a default. An absent file means single-token mode, which is
// the older behaviour and still reasonable for one machine; a present file is
// authoritative.
type fileConfig struct {
	// Principals may call THIS machine, and with what permission.
	Principals []struct {
		Name  string `json:"name"`
		Token string `json:"token,omitempty"`
		// PublicKey is the principal's ed25519 public key, "ed25519:<base64url>",
		// INSTEAD of a token (muster #350): the principal proves itself by
		// signing each request, so nothing reusable crosses the wire. Exactly
		// one of Token and PublicKey. `muster key show` on the other machine
		// prints it.
		PublicKey string   `json:"publicKey,omitempty"`
		Grants    []string `json:"grants"`
		// Scope pins the principal to this machine when it is "local" (muster
		// #395): its fleet-scoped reads are answered as scope=local, a request
		// naming another machine is refused, and GET /v1/machines lists this
		// machine alone. Absent, or "fleet", is today's behaviour — no principal
		// already in a file changes by upgrading. A restricting field and not a
		// grant, because a grant adds a permission and defaults to denied.
		Scope string `json:"scope,omitempty"`
		// HumanRelayFor names the acting persons ("<id>@<issuer>") whose input
		// through this principal arrives as the user's own turn (muster #524). It
		// is the narrow form of the human-relay grant, for a client that serves a
		// signed-in person and scripts through one credential: only a request whose
		// acting-person claim the service honoured, and that names someone listed,
		// is unlabelled. The principal must hold acting-person, or no entry can
		// match (`muster doctor` says so). Absent is today's behaviour.
		HumanRelayFor []string `json:"humanRelayFor,omitempty"`
		// Kind says what this principal is, "service" or "channel", which is
		// what a session it creates reports as openedBy when it names nobody
		// (muster #612). Absent reads unknown. It grants nothing.
		Kind string `json:"kind,omitempty"`
	} `json:"principals"`

	// Peers are machines this one may call, each with the credential THIS
	// machine presents there. Note the asymmetry: a peer's entry here is
	// our identity on them, not theirs on us. Those are different secrets
	// and conflating them is how a fleet ends up with one shared token
	// again by accident.
	Peers []struct {
		Machine string `json:"machine"`
		// URL is the one address this machine reaches that peer at.
		// URLs is the same for a peer that is known by several (muster
		// #335): a machine that joins the network through one of two
		// connections has a different fixed address on each, and only one
		// exists at a time. They are tried in order, the last one that
		// answered first. Set one or the other — both is refused, because
		// which comes first would be a guess.
		URL   string   `json:"url"`
		URLs  []string `json:"urls,omitempty"`
		Token string   `json:"token"`
		// Auth is how this machine authenticates there: "token" (the default,
		// and the only choice before #350) or "key", which signs each request
		// with this machine's key (`muster key show` prints the public half for
		// the peer to list as a principal). "key" takes no token. A machine may
		// mix both across its peers while it migrates.
		Auth string `json:"auth,omitempty"`
	} `json:"peers"`

	// TrustRoots are the directories under which #47's trust seeding runs:
	// the runtime's folder-trust question — and, since #211, its "allow
	// external imports" question — is answered ahead of time for a session
	// under one of these. What is covered depends on what the directory is.
	// A repository or worktree within the sweep's depth bound is answered
	// for every session, whoever started it. A plain folder (no .git at or
	// above it), or a repository deeper than the bound, is answered only
	// from the moment the service has created a session in it, and then
	// only that folder. A root can never be the home directory or "/"
	// (spelled any way, or through a symlink): the start refuses one (#469).
	// One list covers both questions: it is the operator's one
	// statement of which directories are theirs. A list alongside Principals for the
	// same reason Peers is one — an operator edits and diffs a file, not a
	// delimiter-separated string — and, like the rest of this file, it
	// names real paths and so lives only in a config an operator points
	// FLEET_CONFIG at, never in this repository. See
	// internal/trustseed.Seeder for the mechanism and its scope guards.
	TrustRoots []string `json:"trustRoots,omitempty"`

	// DefaultRuntime is which local runtime resolves a bare session id when
	// more than one is registered on this machine (muster issue #60, ⚖
	// ruling). It must name a runtime this instance actually registers —
	// checked at startup (main.go, service.Service.SetDefaultRuntime), not
	// on the first request that needs it, so a typo here is a message an
	// operator reads once rather than a fleet-wide `not_found` that reads
	// exactly like every session having disappeared.
	//
	// Absent means this file's own rule applied to itself: bare-id
	// addressing among more than one local runtime stays refused
	// (ErrAmbiguousSession), the older behaviour, unless a caller
	// disambiguates with `?runtime=`.
	//
	// Machine-local by nature, the same reasoning TrustRoots follows: which
	// runtimes exist on THIS machine is a fact about this machine, not
	// about the fleet, so it belongs in the file an operator already edits
	// per machine rather than in an environment variable that would read as
	// though it meant something fleet-wide.
	DefaultRuntime string `json:"defaultRuntime,omitempty"`

	// SessionEnv declares an identity this machine's sessions carry —
	// muster issue #94. Each entry names a variable, a fromFile path
	// this machine reads FRESH ON EVERY CREATE (never cached at daemon
	// start — see internal/sessionenv.Entry's doc comment for
	// why that split is the entire feature), a required flag, and an
	// optional appliesTo scope.
	//
	// Config-file-only, like TrustRoots and DefaultRuntime: which
	// credential a machine's sessions should hold is a fact about that
	// machine, not about the fleet. Adding or changing an entry — the
	// declaration — needs the same restart TrustRoots and DefaultRuntime
	// do; rotating the file an existing entry points at needs nothing.
	//
	// What a client links over the credentials routes (muster #498) is NOT an entry
	// here and never edits this file: the service keeps it in its own state and reads
	// it beside these entries, and an entry here for the same variable always wins.
	SessionEnv []struct {
		Name     string `json:"name"`
		FromFile string `json:"fromFile,omitempty"`
		// FromSession is the other source (#326): "ref" or "id" — the
		// session's own identity. Exactly one of FromFile and FromSession.
		FromSession string `json:"fromSession,omitempty"`
		Required    bool   `json:"required,omitempty"`
		AppliesTo   *struct {
			Runtimes []string `json:"runtimes,omitempty"`
			Agents   []string `json:"agents,omitempty"`
			// ExceptUnder leaves out sessions by working folder (#885). Only
			// here: the other appliesTo objects refuse the key.
			ExceptUnder []string `json:"exceptUnder,omitempty"`
		} `json:"appliesTo,omitempty"`
	} `json:"sessionEnv,omitempty"`

	// ProviderCredentials is the operator's rule for which credential a session
	// runs on when a provider can be reached two ways (muster #458): today the
	// openai provider's subscription sign-in (`muster grant login`) or an API key
	// in the session's environment (a sessionEnv entry). Each entry names the
	// provider, the kind to use ("subscription" or "api-key") and an optional
	// appliesTo scope shaped exactly like a sessionEnv entry's. The FIRST entry
	// whose scope matches a session decides, in file order; an entry after one that
	// matches everything it could is refused at start. The service enforces it at
	// every create and relaunch by what is absent: the other credential never
	// reaches the session, and a named credential that is missing refuses the
	// create instead of falling back to the other account. It only chooses between
	// credentials; FLEET_OPENCODE_PROVIDERS still decides whether the provider may
	// be used at all. With no matching entry the documented default applies
	// (docs/install.md). Config-file-only and per machine, like SessionEnv, and
	// read at start: changing it needs a restart.
	ProviderCredentials []struct {
		Provider  string `json:"provider"`
		Use       string `json:"use"`
		AppliesTo *struct {
			Runtimes []string `json:"runtimes,omitempty"`
			Agents   []string `json:"agents,omitempty"`
		} `json:"appliesTo,omitempty"`
	} `json:"providerCredentials,omitempty"`

	// CreatePolicy is the operator's policy over what a create may be given: today
	// the `access` of a portable agent definition (`agentSpec`, muster #509) and
	// the sandbox a create runs in (`sandbox`, muster #438). Each rule sets either
	// or both, with an optional appliesTo scope shaped exactly like a sessionEnv
	// entry's, whose `agents` axis also matches an agentSpec's name.
	//
	// `access` is "ask", "allow" or "sandboxed"; the operator's value wins over the
	// create's. `sandbox` is {"mode": "default"|"required", "readPaths", "writePaths",
	// "network": "open"|"closed"}: `default` gives that profile to a create that names
	// no sandbox, and `required` holds every create in scope to it — a create's own
	// sandbox may narrow it and never widen it, and a runtime that cannot enforce it
	// refuses the create `unsupported` instead of starting weaker.
	//
	// `packageCache` (muster #499) is {"seed", "managers", "allowFullCopy"}: a default
	// package-cache seed. A create that is confined and names no package cache starts
	// from a private copy of that directory, where the runtime can do that. It has no
	// "mode": the default is always private, and "shared" is an explicit per-create
	// choice that no configuration makes for a caller. It confines nothing by itself
	// (pair it with a `sandbox` rule to reach every create), a create's own cache wins,
	// and a create may say none.
	//
	// For each key the FIRST rule that sets it and whose scope matches a create
	// decides, in file order; a rule, or one key of it, that an earlier rule already
	// decides for everything it could match is refused at start. A value this machine
	// cannot honour refuses the create with the reason and is never weakened.
	// Config-file-only and per machine, like SessionEnv, and read at start: changing
	// it needs a restart.
	CreatePolicy []struct {
		Access  string `json:"access,omitempty"`
		Sandbox *struct {
			Mode       string   `json:"mode"`
			ReadPaths  []string `json:"readPaths,omitempty"`
			WritePaths []string `json:"writePaths,omitempty"`
			Network    string   `json:"network,omitempty"`
		} `json:"sandbox,omitempty"`
		PackageCache *struct {
			Seed          string   `json:"seed"`
			Managers      []string `json:"managers"`
			AllowFullCopy bool     `json:"allowFullCopy,omitempty"`
		} `json:"packageCache,omitempty"`
		AppliesTo *struct {
			Runtimes []string `json:"runtimes,omitempty"`
			Agents   []string `json:"agents,omitempty"`
		} `json:"appliesTo,omitempty"`
	} `json:"createPolicy,omitempty"`

	// Sleep is the operator's machine-wide bounds on how long a session's engine
	// may stay idle before it is stopped, keeping the session (muster #1026;
	// docs/adr/engine-sleep.md, decision 8).
	//
	//   "sleep": { "default": "30m", "shortest": "5m", "longest": "2h" }
	//
	// `default` is what a create that names no `sleepAfter` is given; absent, a
	// create is left to its driver's own default (which is `never`, unless the
	// driver has one, such as opencode's idle stop). `shortest` and `longest` are
	// durations only and bound every value a caller names: with `longest` set,
	// `"never"` is out of bounds, so `default` must name a duration then, or the
	// start fails saying why. `shortest` absent is zero. A default outside the
	// bounds, or a `shortest` above `longest`, stops the start.
	//
	// Config-file-only and per machine, like CreatePolicy and SessionEnv, and read
	// at start: changing it needs a restart (the loader refuses the unknown key on
	// an older binary, so removing `sleep` first is how an operator goes back).
	Sleep *struct {
		Default  string `json:"default,omitempty"`
		Shortest string `json:"shortest,omitempty"`
		Longest  string `json:"longest,omitempty"`
	} `json:"sleep,omitempty"`

	// Opencode holds this machine's settings for the opencode runtime that are
	// not environment variables: Agents (muster #396), the path of a JSON file of
	// agents every isolated opencode session on this machine receives, so an agent
	// defined once can be named on any create without a change to any repo; and
	// Instructions (muster #504), the paths of instruction files every such session
	// receives as the runtime's own `instructions`; and MCP (muster #466), the tool
	// servers the operator defines for the sessions each one's `appliesTo` selector
	// matches. Config-file-only and per machine, like SessionEnv: the declaration
	// (WHICH files, WHICH servers) is read at start and changing it needs a restart,
	// while what the files hold is read afresh on every create, so editing one needs
	// none. A path must be absolute; its existence is not checked at start — a file
	// that is missing or unusable when a session is created refuses that create with
	// the reason. docs/install.md has the settings' shape.
	Opencode *opencodeConfig `json:"opencode,omitempty"`

	// Codex turns the codex runtime on, by being there (muster #911), and says where
	// its server package is. Read at start; changing it needs a restart. The package
	// is judged by the driver, not here: one that cannot be used leaves the runtime
	// listed as unavailable with the reason, and the service starts. Instructions
	// (muster #1037) names the files every codex session receives as developer
	// instructions: the paths are read at start, the files on every create, and a file
	// that cannot be used refuses that create.
	Codex *codexConfig `json:"codex,omitempty"`

	// ACP turns on the runtimes that speak the Agent Client Protocol (muster #892,
	// ADR 805), one for each entry, keyed by the runtime id the operator chose.
	// Read at start; changing it needs a restart. As for Codex, a binary or a guard
	// that cannot be used leaves that runtime refusing, and the service starts.
	ACP map[string]acpConfig `json:"acp,omitempty"`

	// Models declares, per runtime id, the model ids a client may offer for a
	// create on that runtime (muster #400). It exists for a runtime that has no
	// catalogue to ask, and today that is the Claude Code runtime alone: the
	// opencode runtime reports what its own runtime lists, and a declared list
	// there would be a second source for the same answer, so it is refused.
	// Absent, the runtime reports the aliases its CLI documents. Per machine and
	// read at start, like Opencode and SessionEnv: changing it needs a restart.
	Models map[string][]string `json:"models,omitempty"`

	// Efforts declares, per runtime id, the effort levels a client may switch a
	// RUNNING session to (muster #526). The CLI's own set is not something the
	// service can read, so it is never guessed: with no declaration the runtime
	// advertises no effort switch. Only the Claude Code runtime takes one. A level
	// is typed into the session as part of a slash command, so it must be a plain
	// token (fleet.ValidSwitchValue). Per machine and read at start, like Models.
	Efforts map[string][]string `json:"efforts,omitempty"`

	// MaxInputBytes overrides this machine's limit on `prompt` (create) and
	// `text` (input) — muster #130. Absent or zero means the shipped
	// default applies (internal/service/http.go's defaultMaxInputBytes,
	// 32768 since muster #412; it was 1024 before) — the same "absent
	// means the default" rule DefaultRuntime documents above. The install
	// writes no value on purpose, so a machine follows the default
	// rather than a number it was given once. The override goes in both
	// directions: a smaller value refuses more, a larger one (below the
	// ceiling) accepts more.
	//
	// Config-file-only, like TrustRoots, DefaultRuntime and SessionEnv
	// above: how quickly THIS machine's composer becomes ready — the
	// mechanism #130 argues actually governs this limit — is a fact about
	// this machine, not the fleet (see the issue's "why per-machine and not
	// per-fleet"). Validated at startup (main.go, via
	// service.Service.SetMaxInputBytes) for the same reason every other
	// setting in this file is: a bad value is a message an operator reads
	// once at boot, never a refusal manufactured per request. Changing it
	// needs the same restart those settings do.
	MaxInputBytes int `json:"maxInputBytes,omitempty"`

	// GateRemoteControlInput makes `input` deliver the runtime's /rc and
	// /remote-control commands only to a caller holding the remote-control or
	// human-relay grant (muster #272). Absent means ON (muster #275): a caller
	// holding only send cannot turn a session's remote control on by typing the
	// command — the one door the remote-control grant did not close until #272.
	// An explicit false is the operator's opt-out and keeps the behaviour from
	// before #272, where send alone was enough.
	//
	// #272 shipped this off, so a client still typing the command through
	// `input` had a release to move to POST …/remote-control; #275 flipped the
	// default after that notice period. It is a pointer for exactly that reason:
	// absent and false mean different things now, and a plain bool with
	// omitempty cannot say which one the file wrote. Read it through
	// gatesRemoteControlInput, never directly. Config-file-only and per machine,
	// like the settings above: the gate is applied by the machine that owns the
	// session. Changing it needs a restart.
	GateRemoteControlInput *bool `json:"gateRemoteControlInput,omitempty"`

	// StatusLinePlanLimits is the per-machine opt-in to relaying the agent CLI's
	// status line (muster #577): a session that does not say for itself
	// (statusLinePlanLimits on its create) is started with this service's own
	// command as the CLI's status line, which is where the CLI reports the plan's
	// usage windows, and the person's own status line is passed through to. Absent
	// or false is OFF, and then the service changes nothing about the CLI's status
	// line. Config-file-only and read at start, like the settings around it.
	StatusLinePlanLimits *bool `json:"statusLinePlanLimits,omitempty"`

	// ClosedRetentionDays is how long this machine keeps its record of each
	// session that ended (muster #179, GET /v1/sessions/closed). Absent
	// or zero means the shipped default (service.DefaultClosedRetention, 14
	// days). Config-file-only and per machine, like the settings above:
	// records live in this machine's state directory and are read from it.
	// A negative value is refused at startup.
	ClosedRetentionDays int `json:"closedRetentionDays,omitempty"`

	// InputAuditRetentionDays is how long this machine keeps its record of each
	// /input call (muster #330, GET /v1/machines/{machine}/input-audit). Absent
	// or zero means the shipped default (service.DefaultInputAuditRetention, 14
	// days). Config-file-only and per machine, like ClosedRetentionDays. A
	// negative value is refused at startup.
	InputAuditRetentionDays int `json:"inputAuditRetentionDays,omitempty"`

	// DeferredExpiryHours is how long this machine keeps a send it deferred for a
	// session that could not take it yet (muster #588) before the hold ends
	// `expired`. Absent or zero means the shipped default
	// (service.DefaultHoldExpiry, 24 hours). Config-file-only and per machine,
	// like InputAuditRetentionDays. A negative value is refused at startup.
	DeferredExpiryHours int `json:"deferredExpiryHours,omitempty"`

	// SessionMessagesPerHour is how many messages from other sessions may start
	// one session's turns in a rolling hour (muster #750). It is written as a
	// whole number from 1 to 1000, or "off". Absent means the shipped default
	// (service.DefaultSessionMessagesPerHour, 20). Zero is refused rather than
	// read as "off", because everywhere else in this file zero means "the
	// default"; an operator who wants no bound writes "off". Config-file-only and
	// per machine, read at start: changing it needs a restart. The bound counts
	// only sends made with a session credential, so it does nothing while
	// sessionCredentials is off.
	SessionMessagesPerHour sessionMessagesPerHour `json:"sessionMessagesPerHour,omitempty"`

	// Quota is what this machine does about sessions a usage limit cut off
	// (muster #623). Absent means it resumes none by itself. Config-file-only
	// and per machine: it is read at start, so changing it needs a restart.
	Quota *quotaConfig `json:"quota,omitempty"`

	// ProfilingEndpoint switches on the profiling endpoint, GET /v1/debug/pprof/…
	// (muster #450). Absent or false means off, which is the default: a machine
	// nobody is investigating offers nothing to profile. It is the second of two
	// locks — a principal must also hold the `debug` grant — and neither implies
	// the other, so an operator may grant `debug` ahead of time and flip this only
	// for the afternoon a sample is needed. Config-file-only and per machine, like
	// the settings above: it is read at start, so changing it needs a restart.
	// Nothing is rebuilt for it and no symbol file is needed: a profile the service
	// writes carries its own function names, release build included.
	ProfilingEndpoint bool `json:"profilingEndpoint,omitempty"`

	// RefuseRecordReads refuses the record route, GET …/sessions/{id}/record
	// (muster #441), on this machine: every call answers 501 with the reason
	// "record-off", whatever grants the caller holds. Absent or false means the
	// route is served, to a principal holding the `record` grant (which nobody
	// holds by default) or, on a machine with no principal table, to a valid
	// token. Config-file-only and per machine, like the settings above, and read
	// at start, so changing it needs a restart. It is the operator's lever over
	// the widest read this API has, and the only one on a machine that does not
	// identify its callers.
	RefuseRecordReads bool `json:"refuseRecordReads,omitempty"`

	// SessionCredentials mints a credential for each session this machine
	// creates and hands its own process the path of the owner-only file holding
	// it, in MUSTER_SESSION_TOKEN_FILE (muster #637). The credential is limited
	// to listing sessions and sending input, and is audited as the session
	// itself, locally and on a peer. It sits BESIDE the per-agent token and
	// never replaces it (binding ruling of 2026-12-21).
	//
	// Config-file-only and per machine, read at start, like the settings above:
	// the store is opened once and handed to the drivers, so changing this needs
	// a restart. A machine that names it MUST also configure a state directory
	// (FLEET_STATE_DIR): the tokens are kept there, owner-only, and
	// validateConfigExtras refuses the pair if there is nowhere to keep them.
	SessionCredentials bool `json:"sessionCredentials,omitempty"`

	// HumanProof names the key lists whose signed human proofs this machine
	// believes (muster #565, ADR 565). A valid proof on an input makes it the
	// user's own turn. Absent means no proof verifies here and inputs are judged by
	// their grants as before. Config-file-only and per machine, like the settings
	// above: the files are named at start, but each is re-read whenever it changes,
	// so rotating a key is an edit of the list and not a restart.
	HumanProof *humanProofConfig `json:"humanProof,omitempty"`

	// HumanRelay chooses how an input is judged to be a person's own turn
	// (muster #566): "grant" (the default, and what an absent key means) keeps
	// the human-relay grant, a principal's humanRelayFor and a trusted peer's
	// Fleet-Human-Relay assertion; "proof-only" retires all of them and trusts
	// only a valid Fleet-Human-Proof, so a caller that cannot show a signed
	// proof is labelled. The remote-control grant still unlocks /rc and
	// /remote-control through input either way. Config-file-only and per
	// machine, read at start: changing it needs a restart.
	HumanRelay string `json:"humanRelay,omitempty"`
	// AccountChanged is what this machine does about the dialog a resumed
	// conversation stops on when the signed-in account changed (muster #735):
	// "ask", the default, leaves it for a person or a client; "continue" has the
	// service continue the conversation on the new account, which shares it with
	// that account.
	AccountChanged string `json:"accountChanged,omitempty"`

	// MachineList points at an owner-signed list of the fleet's machines that
	// the service reads in place of (or over) hand-written peers (muster #351).
	// Absent means off. See machinelist.go for the modes.
	MachineList *machineListConfig `json:"machineList,omitempty"`
}

// humanProofConfig is the humanProof block of the config file.
type humanProofConfig struct {
	// Trust lists key-list files, `{"v": 1, "keys": [...]}`, as an issuer publishes
	// them. Absolute paths: a relative one would mean whatever the service's
	// working directory happens to be.
	Trust []string `json:"trust"`

	// People names the host's people file (muster #604), `{"v": 1, "count": N,
	// "people": [{"id": "...", "name": "..."}]}`: how many people hold sessions
	// on this machine and what each proof person id is called. Absolute path. A
	// proven input gets a `[person: …]` first line only when count is more than
	// one; an id the file does not list, or a name that renders to nothing, reads
	// `[person: unidentified]`. Absent means one person, which reads exactly as
	// it did before the field existed. Re-read whenever it changes, like Trust.
	People string `json:"people,omitempty"`
}

func (h *humanProofConfig) validate() error {
	if h == nil {
		return nil
	}
	if len(h.Trust) == 0 {
		return fmt.Errorf("humanProof.trust is empty: name at least one key-list file, or remove humanProof")
	}
	for i, p := range h.Trust {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("humanProof.trust[%d] %q is not an absolute path", i, p)
		}
	}
	if h.People != "" && !filepath.IsAbs(h.People) {
		return fmt.Errorf("humanProof.people %q is not an absolute path", h.People)
	}
	return nil
}

// The two values humanRelay accepts (muster #566). "grant" is the default, so
// an absent key and the word said aloud mean the same thing.
const (
	humanRelayModeGrant     = "grant"
	humanRelayModeProofOnly = "proof-only"
)

// The two values accountChanged accepts (muster #735). "ask" is the default:
// continuing shares a conversation with another account.
const (
	accountChangedAsk      = "ask"
	accountChangedContinue = "continue"
)

// continuesAccountChanged reports whether the service continues past the
// account-changed dialog by itself. Safe on a nil file: a machine with no
// configuration file asks.
func (c *fileConfig) continuesAccountChanged() bool {
	return c != nil && c.AccountChanged == accountChangedContinue
}

// humanRelayProofOnly reports whether this machine trusts only signed proofs
// for the human-relay fact. Safe on a nil receiver (no config file at all):
// that machine keeps today's grant behaviour.
func (c *fileConfig) humanRelayProofOnly() bool {
	return c != nil && c.HumanRelay == humanRelayModeProofOnly
}

func loadConfig(path string) (*fileConfig, error) {
	c, _, err := loadConfigRaw(path)
	return c, err
}

// loadConfigRaw is loadConfig that also returns the bytes it parsed, so a
// caller that watches the file for changes (reload.go) compares against exactly
// what was loaded rather than a second read of a file that may have moved on.
func loadConfigRaw(path string) (*fileConfig, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	c, err := parseConfig(path, raw)
	return c, raw, err
}

// sessionMessagesPerHour is the on-disk form of the per-receiver bound
// (muster #750): a whole number from 1 to 1000, or the word "off". A struct
// rather than an int so an absent key (use the default) can be told from an
// explicit "off" (zero).
type sessionMessagesPerHour struct {
	perHour int
	set     bool
}

// UnmarshalJSON accepts a whole number or "off" and refuses everything else,
// including 0. The parse is where an operator learns a bad value: a number
// outside the range must not become a silently different bound.
func (m *sessionMessagesPerHour) UnmarshalJSON(raw []byte) error {
	if string(raw) == `"off"` {
		m.perHour, m.set = 0, true
		return nil
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return fmt.Errorf("sessionMessagesPerHour %s is not a whole number from 1 to 1000 or \"off\"", raw)
	}
	switch {
	case n == 0:
		return fmt.Errorf("sessionMessagesPerHour 0 is not valid; write \"off\" to switch the bound off")
	case n < 1 || n > 1000:
		return fmt.Errorf("sessionMessagesPerHour %d is not between 1 and 1000; write \"off\" to switch the bound off", n)
	}
	m.perHour, m.set = n, true
	return nil
}

// sessionMessagesPerHour is the bound the file asks for, with the default
// filled in. Safe on a nil config.
func (c *fileConfig) sessionMessagesPerHour() int {
	if c == nil || !c.SessionMessagesPerHour.set {
		return service.DefaultSessionMessagesPerHour
	}
	return c.SessionMessagesPerHour.perHour
}

// quotaConfig is the `quota` object (muster #623).
type quotaConfig struct {
	// ResumeAfterReset is "off" (the default) or "on": whether a cut-off session
	// is sent ResumeText once its usage limit has reset.
	ResumeAfterReset string `json:"resumeAfterReset,omitempty"`
	// ResumeText replaces fleet.DefaultQuotaResumeText. A pointer, so that an
	// empty string in the file is refused rather than read as absent.
	ResumeText *string `json:"resumeText,omitempty"`
}

func (q *quotaConfig) validate() error {
	if q == nil {
		return nil
	}
	switch fleet.QuotaResumeMode(q.ResumeAfterReset) {
	case "", fleet.QuotaResumeOff, fleet.QuotaResumeOn:
	default:
		return fmt.Errorf("quota.resumeAfterReset %q is not %q or %q", q.ResumeAfterReset, fleet.QuotaResumeOff, fleet.QuotaResumeOn)
	}
	if q.ResumeText == nil {
		return nil
	}
	switch text := strings.TrimSpace(*q.ResumeText); {
	case text == "":
		return fmt.Errorf("quota.resumeText is empty; leave the key out for the default")
	case strings.HasPrefix(text, "/") || strings.HasPrefix(text, "!"):
		return fmt.Errorf("quota.resumeText may not start with %q: the runtime would read it as a command", text[:1])
	}
	return nil
}

// quotaResume is what the settings mean, with the defaults filled in. Safe on a
// nil config.
func (c *fileConfig) quotaResume() (mode fleet.QuotaResumeMode, text string) {
	mode, text = fleet.QuotaResumeOff, fleet.DefaultQuotaResumeText
	if c == nil || c.Quota == nil {
		return mode, text
	}
	if fleet.QuotaResumeMode(c.Quota.ResumeAfterReset) == fleet.QuotaResumeOn {
		mode = fleet.QuotaResumeOn
	}
	if c.Quota.ResumeText != nil {
		text = *c.Quota.ResumeText
	}
	return mode, text
}

func parseConfig(path string, raw []byte) (*fileConfig, error) {
	if err := refuseMarkers(raw); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var c fileConfig
	dec := json.NewDecoder(newTrimReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(c.Principals) == 0 {
		return nil, fmt.Errorf("%s: no principals; a config with nobody in it "+
			"would deny every request, which is more likely a mistake than an intent", path)
	}
	for _, p := range c.Principals {
		if p.Name == "" {
			return nil, fmt.Errorf("%s: a principal needs a name", path)
		}
		switch {
		case p.Token != "" && p.PublicKey != "":
			return nil, fmt.Errorf("%s: principal %q has both a token and a publicKey; it authenticates one way", path, p.Name)
		case p.Token == "" && p.PublicKey == "":
			return nil, fmt.Errorf("%s: a principal needs a name and either a token or a publicKey", path)
		case p.PublicKey != "":
			if _, err := peerkey.ParsePublicKey(p.PublicKey); err != nil {
				return nil, fmt.Errorf("%s: principal %q: publicKey: %w", path, p.Name, err)
			}
		}
		if err := validPrincipalScope(p.Scope); err != nil {
			return nil, fmt.Errorf("%s: principal %q: %w", path, p.Name, err)
		}
		if err := validPrincipalKind(p.Kind); err != nil {
			return nil, fmt.Errorf("%s: principal %q: %w", path, p.Name, err)
		}
	}
	for i, p := range c.Peers {
		switch p.Auth {
		case "", peerAuthToken:
		case peerAuthKey:
			if p.Token != "" {
				return nil, fmt.Errorf("%s: peer entry %d authenticates by key and must not carry a token", path, i+1)
			}
		default:
			return nil, fmt.Errorf("%s: peer entry %d: auth %q is not %q or %q", path, i+1, p.Auth, peerAuthToken, peerAuthKey)
		}
	}
	if err := c.MachineList.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.HumanProof.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.Quota.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// #735: a closed set, so a typo is refused and not read as "ask".
	switch c.AccountChanged {
	case "", accountChangedAsk, accountChangedContinue:
	default:
		return nil, fmt.Errorf("%s: accountChanged %q is not %q or %q", path, c.AccountChanged, accountChangedAsk, accountChangedContinue)
	}
	// #566: a closed set, so a typo ("proof_only", "proof") cannot silently keep
	// the wide grant behaviour an operator meant to retire.
	switch c.HumanRelay {
	case "", humanRelayModeGrant, humanRelayModeProofOnly:
	default:
		return nil, fmt.Errorf("%s: humanRelay %q is not %q or %q", path, c.HumanRelay, humanRelayModeGrant, humanRelayModeProofOnly)
	}
	// Proof-only with nothing trusted would label every input and lock every
	// slash command, including a machine's own: there is no vouching path left.
	// That is a configuration mistake, not a mode, so the start refuses it and
	// the doctor's config.load row says so.
	if c.humanRelayProofOnly() && c.HumanProof == nil {
		return nil, fmt.Errorf("%s: humanRelay %q needs humanProof.trust: with no trusted key list no input can ever be a person's own turn", path, humanRelayModeProofOnly)
	}
	// The tool-server setting is compared as written by a reload (restartOnly), so a
	// reformatted file must not read as a change that needs a restart (muster #466).
	// The plugin setting (muster #631) is compared the same way.
	if c.Opencode != nil {
		for _, raw := range []*json.RawMessage{&c.Opencode.MCP, &c.Opencode.Plugins} {
			var compact bytes.Buffer
			if len(*raw) > 0 && json.Compact(&compact, *raw) == nil {
				*raw = compact.Bytes()
			}
		}
	}
	return &c, nil
}

// jsonPathSeg is one step from the config's root: a member key or an array
// index, for naming an appliesTo that has no shorter label (muster #935).
type jsonPathSeg struct {
	key   string
	index int
	isIdx bool
}

// refuseMarkers refuses a file that still names markers in an `appliesTo`
// (muster #935). The strict decode would report the removed key as unknown
// without naming the rule it sits in or saying what to do instead, so every
// such rule is collected first and named at once. A syntax error is left for
// the strict decode. Both keys are compared ignoring case, as the decoder
// matches field names. An empty `markers` list is refused too.
func refuseMarkers(raw []byte) error {
	var root any
	if err := json.NewDecoder(newTrimReader(raw)).Decode(&root); err != nil {
		return nil
	}
	var labels []string
	seen := map[string]bool{}
	record := func(label string) {
		if !seen[label] {
			seen[label] = true
			labels = append(labels, label)
		}
	}
	var walk func(v any, path []jsonPathSeg)
	walk = func(v any, path []jsonPathSeg) {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				if strings.EqualFold(k, "appliesTo") {
					if scope, ok := child.(map[string]any); ok {
						for sk := range scope {
							if strings.EqualFold(sk, "markers") {
								record(markerRuleLabel(x, path))
								break
							}
						}
					}
				}
				walk(child, append(append([]jsonPathSeg{}, path...), jsonPathSeg{key: k}))
			}
		case []any:
			for i, child := range x {
				walk(child, append(append([]jsonPathSeg{}, path...), jsonPathSeg{index: i, isIdx: true}))
			}
		}
	}
	walk(root, nil)
	if len(labels) == 0 {
		return nil
	}
	sort.Strings(labels)
	return fmt.Errorf("`appliesTo.markers` was removed in muster #935, and these rules still name one: %s. "+
		"Scope each rule by `agents` or `runtimes` instead. "+
		"A session opened before the upgrade is matched at its next start by its runtime and agent only: "+
		"rewrite each rule, do not delete it, so it still covers the sessions already open; "+
		"where unsure, scope by `runtimes`, or close and reopen the session",
		strings.Join(labels, "; "))
}

// markerRuleLabel names the object holding an appliesTo.markers as the entry
// operator wrote it: the sessionEnv entry, credential rule, create policy rule
// or tool server by its usual label, and anything else by its JSON path.
func markerRuleLabel(obj map[string]any, path []jsonPathSeg) string {
	if len(path) == 2 && !path[0].isIdx && path[1].isIdx {
		switch {
		case strings.EqualFold(path[0].key, "sessionEnv"):
			return fmt.Sprintf("sessionEnv[%d] (%s)", path[1].index, stringMember(obj, "name"))
		case strings.EqualFold(path[0].key, "providerCredentials"):
			return fmt.Sprintf("providerCredentials[%d] (%s)", path[1].index, stringMember(obj, "provider"))
		case strings.EqualFold(path[0].key, "createPolicy"):
			return fmt.Sprintf("createPolicy[%d]", path[1].index)
		}
	}
	if len(path) == 3 && !path[0].isIdx && !path[1].isIdx && !path[2].isIdx &&
		strings.EqualFold(path[1].key, "mcp") {
		switch {
		case strings.EqualFold(path[0].key, "opencode"):
			return fmt.Sprintf("opencode.mcp %q", path[2].key)
		case strings.EqualFold(path[0].key, "codex"):
			return fmt.Sprintf("codex.mcp %q", path[2].key)
		}
	}
	var b strings.Builder
	for _, s := range path {
		if s.isIdx {
			fmt.Fprintf(&b, "[%d]", s.index)
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(s.key)
	}
	if b.Len() == 0 {
		return "the top-level object"
	}
	return b.String()
}

// stringMember reads a string member of a decoded JSON object, ignoring the
// key's case as the decoder does. Empty when absent or not a string.
func stringMember(m map[string]any, key string) string {
	for k, v := range m {
		if strings.EqualFold(k, key) {
			if s, ok := v.(string); ok {
				return s
			}
		}
	}
	return ""
}

// validPrincipalScope accepts the two scopes a principal can carry (muster
// #395): "local" pins it to this machine, "fleet" is the default said aloud,
// and absent is the default left unsaid. Anything else is refused at load, so a
// typo ("locla") can never be read as "no restriction" on a machine whose
// operator meant to restrict it.
func validPrincipalScope(s string) error {
	switch service.Scope(s) {
	case "", service.ScopeLocal, service.ScopeFleet:
		return nil
	}
	return fmt.Errorf("scope %q is not %q or %q", s, service.ScopeLocal, service.ScopeFleet)
}

// validPrincipalKind refuses a kind that is not service or channel (muster
// #612), so a typo is not read as "unknown" and "person" cannot be configured.
func validPrincipalKind(k string) error {
	if service.ValidPrincipalKind(k) {
		return nil
	}
	return fmt.Errorf("kind %q is not %q or %q", k, service.PrincipalService, service.PrincipalChannel)
}

func (c *fileConfig) principals() ([]service.Principal, error) {
	out := make([]service.Principal, 0, len(c.Principals))
	for _, p := range c.Principals {
		var grants []service.Grant
		for _, g := range p.Grants {
			gr := service.Grant(g)
			if !service.ValidGrant(gr) {
				return nil, fmt.Errorf("principal %q: unknown grant %q", p.Name, g)
			}
			grants = append(grants, gr)
		}
		if err := validPrincipalScope(p.Scope); err != nil {
			return nil, fmt.Errorf("principal %q: %w", p.Name, err)
		}
		if err := validPrincipalKind(p.Kind); err != nil {
			return nil, fmt.Errorf("principal %q: %w", p.Name, err)
		}
		for _, ref := range p.HumanRelayFor {
			if reason := service.PersonRefMalformed(ref); reason != "" {
				return nil, fmt.Errorf("principal %q: humanRelayFor entry %q: %s", p.Name, ref, reason)
			}
		}
		pr := service.Principal{Name: p.Name, Token: p.Token, Grants: grants, Scope: service.Scope(p.Scope), HumanRelayFor: p.HumanRelayFor, Kind: p.Kind}
		if p.PublicKey != "" {
			k, err := peerkey.ParsePublicKey(p.PublicKey)
			if err != nil {
				return nil, fmt.Errorf("principal %q: publicKey: %w", p.Name, err)
			}
			pr.PublicKey = k
		}
		out = append(out, pr)
	}
	return out, nil
}

// gatesRemoteControlInput is whether `input` requires the remote-control or
// human-relay grant for /rc and /remote-control (muster #272, default flipped
// by #275). It is on unless the file sets gateRemoteControlInput to false —
// and a machine with no config file at all is on too, which is why a nil
// receiver answers true rather than panicking: main passes nil for "no file".
func (c *fileConfig) gatesRemoteControlInput() bool {
	return c == nil || c.GateRemoteControlInput == nil || *c.GateRemoteControlInput
}

// opencodeConfig is the "opencode" object of the config file.
type opencodeConfig struct {
	Agents string `json:"agents,omitempty"`
	// Instructions are absolute paths of instruction files every isolated opencode
	// session on this machine receives (muster #504). Declared like Agents: the paths
	// are read at start (a change needs a restart), what the files hold is read on
	// every create, and a file that cannot be used refuses that create.
	Instructions []string `json:"instructions,omitempty"`
	// MCP is the operator's tool servers (muster #466): an object of definitions keyed
	// by server name, each in the shape the runtime's own `mcp` carries plus an
	// `appliesTo` selector. Kept raw because the opencode driver owns its shape and
	// refuses what it does not accept by name (ParseOperatorToolServers); the start,
	// the doctor and a reload all call it, so they agree. Declared like Agents: fixed
	// at start, a change needs a restart. It never holds a credential: a server takes
	// one as `{env:NAME}` from this machine's sessionEnv.
	MCP json.RawMessage `json:"mcp,omitempty"`
	// Plugins is the operator's plugin files (muster #631): an object of absolute
	// paths keyed by name. A session is given one only when its agent definition
	// names it. Raw for the same reason as MCP (ParseOperatorPlugins); fixed at
	// start, a change needs a restart, and each file is read at every session start.
	Plugins json.RawMessage `json:"plugins,omitempty"`
}

// codexConfig is the "codex" object of the config file.
type codexConfig struct {
	// Package is the absolute path of the folder the pinned release's server package
	// was unpacked in.
	Package string `json:"package"`
	// Guard is the program that judges every tool call of a session, with the files it
	// needs (muster #902). Without it accounts can be signed in and no session starts.
	Guard *codexGuardConfig `json:"guard,omitempty"`
	// Instructions are absolute paths of instruction files every codex session on this
	// machine receives (muster #1037). Declared like the opencode setting (muster
	// #504): the paths are read at start (a change needs a restart), what the files
	// hold is read on every create, and a file that cannot be used refuses that create.
	// The text reaches the model as developer instructions, in front of the definition
	// and the contextRef, and is kept with the session and sent again on every start.
	Instructions []string `json:"instructions,omitempty"`
	// MCP is the operator's tool-server setting for codex sessions (muster #1038),
	// the same shape as opencode.mcp.
	MCP json.RawMessage `json:"mcp,omitempty"`
}

type codexGuardConfig struct {
	Program string   `json:"program"`
	Files   []string `json:"files,omitempty"`
}

// codexToolServers is the operator's codex tool-server setting as written, or
// nil when none is configured. Safe on a nil receiver.
func (c *fileConfig) codexToolServers() json.RawMessage {
	if c == nil || c.Codex == nil {
		return nil
	}
	return c.Codex.MCP
}

// codexGuard is the guard the file names, the zero value for none. Safe on a nil
// receiver.
func (c *fileConfig) codexGuard() codex.Guard {
	if c == nil || c.Codex == nil || c.Codex.Guard == nil {
		return codex.Guard{}
	}
	return codex.Guard{Program: c.Codex.Guard.Program, Files: c.Codex.Guard.Files}
}

// codexPackage is the codex runtime's package folder; on is false when the runtime
// is not enabled. Safe on a nil receiver.
func (c *fileConfig) codexPackage() (dir string, on bool) {
	if c == nil || c.Codex == nil {
		return "", false
	}
	return c.Codex.Package, true
}

// codexInstructions are the paths of the operator's codex instruction files, or nil
// when none is configured. Safe on a nil receiver (no config file at all).
func (c *fileConfig) codexInstructions() []string {
	if c == nil || c.Codex == nil {
		return nil
	}
	return c.Codex.Instructions
}

// operatorAgentsFile is the path of the operator's opencode agent file, or "" when
// none is configured. Safe on a nil receiver (no config file at all).
func (c *fileConfig) operatorAgentsFile() string {
	if c == nil || c.Opencode == nil {
		return ""
	}
	return c.Opencode.Agents
}

// operatorInstructionFiles are the paths of the operator's opencode instruction
// files, or nil when none is configured. Safe on a nil receiver (no config file at
// all).
func (c *fileConfig) operatorInstructionFiles() []string {
	if c == nil || c.Opencode == nil {
		return nil
	}
	return c.Opencode.Instructions
}

// operatorToolServers is the operator's opencode tool-server setting as written, or
// nil when none is configured. Safe on a nil receiver (no config file at all).
func (c *fileConfig) operatorToolServers() json.RawMessage {
	if c == nil || c.Opencode == nil {
		return nil
	}
	return c.Opencode.MCP
}

// operatorPlugins is the operator's opencode plugin setting as written, or nil
// when none is configured. Safe on a nil receiver (no config file at all).
func (c *fileConfig) operatorPlugins() json.RawMessage {
	if c == nil || c.Opencode == nil {
		return nil
	}
	return c.Opencode.Plugins
}

// declaredModels is the operator's model list for runtime, or nil when none is
// declared. Safe on a nil receiver (no config file at all).
func (c *fileConfig) declaredModels(runtime fleet.RuntimeId) []string {
	if c == nil {
		return nil
	}
	return c.Models[string(runtime)]
}

// declaredEfforts is the operator's effort list for runtime, or nil when none is
// declared. Safe on a nil receiver.
func (c *fileConfig) declaredEfforts(runtime fleet.RuntimeId) []string {
	if c == nil {
		return nil
	}
	return c.Efforts[string(runtime)]
}

// sessionEnv converts the wire shape into internal/sessionenv's own type,
// the same division principals() keeps: this file only knows the JSON shape,
// the sessionenv package owns what a valid entry means (Validate is
// called by the caller, not here — same reasoning as principals() leaving
// grant validation to its own call site).
func (c *fileConfig) sessionEnv() []sessionenv.Entry {
	if len(c.SessionEnv) == 0 {
		return nil
	}
	out := make([]sessionenv.Entry, 0, len(c.SessionEnv))
	for _, e := range c.SessionEnv {
		entry := sessionenv.Entry{Name: e.Name, FromFile: e.FromFile, FromSession: e.FromSession, Required: e.Required}
		if e.AppliesTo != nil {
			entry.AppliesTo = sessionenv.Scope{
				Runtimes:    e.AppliesTo.Runtimes,
				Agents:      e.AppliesTo.Agents,
				ExceptUnder: e.AppliesTo.ExceptUnder,
			}
		}
		out = append(out, entry)
	}
	return out
}

// credentialRules converts the wire shape into internal/credrule's own type, the
// division sessionEnv() keeps: this file knows the JSON shape, the package owns what
// a valid rule means (credrule.Validate is called by the caller).
func (c *fileConfig) credentialRules() credrule.Rules {
	if c == nil || len(c.ProviderCredentials) == 0 {
		return nil
	}
	out := make(credrule.Rules, 0, len(c.ProviderCredentials))
	for _, e := range c.ProviderCredentials {
		r := credrule.Rule{Provider: e.Provider, Use: fleet.CredentialKind(e.Use)}
		if e.AppliesTo != nil {
			r.AppliesTo = sessionenv.Scope{Runtimes: e.AppliesTo.Runtimes, Agents: e.AppliesTo.Agents}
		}
		out = append(out, r)
	}
	return out
}

// createPolicy converts the wire shape into internal/createpolicy's own type, the
// division sessionEnv() keeps: this file knows the JSON shape, the package owns what
// a valid rule means (createpolicy.Validate is called by the caller).
func (c *fileConfig) createPolicy() createpolicy.Policy {
	if c == nil || len(c.CreatePolicy) == 0 {
		return nil
	}
	out := make(createpolicy.Policy, 0, len(c.CreatePolicy))
	for _, e := range c.CreatePolicy {
		r := createpolicy.Rule{Access: fleet.AgentAccess(e.Access)}
		if e.Sandbox != nil {
			sb := createpolicy.SandboxRule{
				Mode: createpolicy.SandboxMode(e.Sandbox.Mode),
				Spec: fleet.SandboxSpec{Network: fleet.SandboxNetwork(e.Sandbox.Network)},
			}
			for _, p := range e.Sandbox.ReadPaths {
				sb.Spec.ReadPaths = append(sb.Spec.ReadPaths, fleet.AbsolutePath(p))
			}
			for _, p := range e.Sandbox.WritePaths {
				sb.Spec.WritePaths = append(sb.Spec.WritePaths, fleet.AbsolutePath(p))
			}
			r.Sandbox = &sb
		}
		if e.PackageCache != nil {
			pc := createpolicy.PackageCacheRule{Seed: fleet.AbsolutePath(e.PackageCache.Seed), AllowFullCopy: e.PackageCache.AllowFullCopy}
			for _, m := range e.PackageCache.Managers {
				pc.Managers = append(pc.Managers, fleet.PackageManager(m))
			}
			r.PackageCache = &pc
		}
		if e.AppliesTo != nil {
			r.AppliesTo = sessionenv.Scope{Runtimes: e.AppliesTo.Runtimes, Agents: e.AppliesTo.Agents}
		}
		out = append(out, r)
	}
	return out
}

// sleepPolicy converts the `sleep` key into internal/createpolicy's own type,
// the same division createPolicy() keeps: this file knows the JSON shape,
// the package owns what a valid policy means (createpolicy.SleepPolicy.Validate
// is called by the caller).
func (c *fileConfig) sleepPolicy() createpolicy.SleepPolicy {
	if c == nil || c.Sleep == nil {
		return createpolicy.SleepPolicy{}
	}
	return createpolicy.SleepPolicy{
		Default:  fleet.SleepAfter(c.Sleep.Default),
		Shortest: fleet.SleepAfter(c.Sleep.Shortest),
		Longest:  fleet.SleepAfter(c.Sleep.Longest),
	}
}

// knownRuntimeIDs is every runtime id this build can register on a machine —
// the set a sessionEnv entry's appliesTo.runtimes is checked against at startup.
//
// It is the ids the build KNOWS, not the drivers that happen to be running:
// the check runs before any driver exists, and one configuration file is
// commonly shared by machines that do not all enable the optional runtime. A
// typo is still caught; an id this machine merely has switched off is not a
// startup failure. main.go and `muster doctor` both call it, so the two cannot
// disagree about what a valid id is. configured is the ids this machine's own file
// makes up: the Agent Client Protocol runtimes (muster #892).
func knownRuntimeIDs(configured ...fleet.RuntimeId) []fleet.RuntimeId {
	return append([]fleet.RuntimeId{tmux.DefaultRuntime, opencode.DefaultRuntime, codex.DefaultRuntime, "stub"}, configured...)
}

// How this machine authenticates to a peer (peers[].auth).
const (
	peerAuthToken = "token"
	peerAuthKey   = "key"
)

// peerAuthFor is how this machine authenticates to a configured peer. A peer in
// FLEET_PEERS only, or with no entry, has no auth setting: token, as before.
func (c *fileConfig) peerAuthFor(machine fleet.MachineId) string {
	if c == nil {
		return peerAuthToken
	}
	for _, p := range c.Peers {
		if fleet.MachineId(p.Machine) == machine && p.Auth == peerAuthKey {
			return peerAuthKey
		}
	}
	return peerAuthToken
}

// peerTokenFor is the credential this machine presents on a configured peer.
func (c *fileConfig) peerTokenFor(machine fleet.MachineId) (token string, ok bool) {
	for _, p := range c.Peers {
		if fleet.MachineId(p.Machine) == machine {
			return p.Token, true
		}
	}
	return "", false
}

// peerEntry is one configured peer: a machine id and every address it is known
// by, in the order they are to be tried. One address is the ordinary case.
type peerEntry struct {
	machine fleet.MachineId
	urls    []string
	// auth is how this machine authenticates there, when the entry itself says
	// so (a peer that came from the machine list is always a key peer). Empty
	// means the config file's peers[].auth decides, as before.
	auth string
}

// resolvePeers is the single reading of the peer list, shared by the service
// and by `muster doctor` so the two cannot disagree about it. FLEET_PEERS wins
// when set; the config file's peers are used otherwise.
//
// In FLEET_PEERS a machine named more than once is ONE peer with several
// addresses ("other=http://a:1,other=http://b:1"), in the order given — the
// env spelling of the file's urls. In the file an entry carries either url or
// urls, never both. A machine listed in two separate file entries is left for
// registration to refuse, as it always has been.
func resolvePeers(peersEnv string, cfg *fileConfig) ([]peerEntry, error) {
	var out []peerEntry
	if specs := splitList(peersEnv); len(specs) > 0 {
		index := map[fleet.MachineId]int{}
		for i, spec := range specs {
			name, base, ok := strings.Cut(spec, "=")
			name, base = strings.TrimSpace(name), strings.TrimSpace(base)
			if !ok || name == "" || base == "" {
				return out, fmt.Errorf("peer entry %d is not name=url", i+1)
			}
			m := fleet.MachineId(name)
			if at, seen := index[m]; seen {
				out[at].urls = append(out[at].urls, base)
				continue
			}
			index[m] = len(out)
			out = append(out, peerEntry{machine: m, urls: []string{base}})
		}
		return out, nil
	}
	if cfg == nil {
		return nil, nil
	}
	for i, p := range cfg.Peers {
		name := strings.TrimSpace(p.Machine)
		if p.URL != "" && len(p.URLs) > 0 {
			return out, fmt.Errorf("peer entry %d sets both url and urls — use urls alone, in the order to try them", i+1)
		}
		var urls []string
		for _, u := range append([]string{p.URL}, p.URLs...) {
			if u = strings.TrimSpace(u); u != "" {
				urls = append(urls, u)
			}
		}
		if name == "" || len(urls) == 0 {
			return out, fmt.Errorf("peer entry %d is not name=url", i+1)
		}
		out = append(out, peerEntry{machine: fleet.MachineId(name), urls: urls})
	}
	return out, nil
}

// selfCredential returns the token this machine has assigned its OWN system
// identity in the principal table, if the table names one (muster #98).
//
// internal/service.Service.peerRequest already builds this exact name —
// "system:" + self — for every long-lived peer subscription; nothing here
// invents a new identity. What was missing was a credential for it: a
// table-only deployment (FLEET_CONFIG present, FLEET_TOKEN absent) presented
// that principal with an empty credential, so the peer refused every
// subscription. Naming a principal for it here gives that identity a token
// the same way it would give any caller's identity one.
//
// Every entry loadConfig returns already has a non-empty Name and Token (the
// validation loop above), so a found entry can never carry an empty token —
// "no entry" (ok == false) is the only "nothing configured" case a caller
// needs to handle.
//
// This entry alone is not enough to make a peer subscription work — only
// enough to make this machine have something to offer. See the FLEET_CONFIG
// doc comment in main.go for the two-sided requirement: the returned token
// is matched by VALUE against the peer's own principal table, not by this
// entry's name, so the peer needs a principal holding the same token (and at
// least the read grant) for the credential this returns to be accepted.
func (c *fileConfig) selfCredential(self fleet.MachineId) (token string, ok bool) {
	name := "system:" + string(self)
	for _, p := range c.Principals {
		if p.Name == name && p.Token != "" {
			return p.Token, true
		}
	}
	return "", false
}

// newTrimReader exists so a config file may carry a leading byte-order mark or
// stray whitespace without failing to parse, which is the kind of thing that
// costs an operator twenty minutes at an unhelpful hour.
func newTrimReader(b []byte) *trimReader {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
		i++
	}
	if len(b) >= i+3 && b[i] == 0xEF && b[i+1] == 0xBB && b[i+2] == 0xBF {
		i += 3
	}
	return &trimReader{b: b[i:]}
}

type trimReader struct {
	b []byte
	i int
}

func (r *trimReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, fmt.Errorf("EOF")
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}
