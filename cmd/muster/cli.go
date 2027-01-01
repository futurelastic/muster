package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
)

// The command line in one place (muster #745).
//
// # Why one registry
//
// Help, "did you mean", the guide tests and the parsers themselves all need the
// list of verbs and their flags. While each command walked its own arguments,
// any second list would have been a copy that drifts. So the registry below IS
// the parser: a verb's flags are declared once, parseVerb builds a flag.FlagSet
// from that declaration, and everything else reads the same declaration.
//
// The commands a session's runtime starts (the sandbox launcher, the keeper,
// the hooks, the status line relay) are not operator commands. main handles
// them before anything here and they are never listed or suggested.

// cliKind says what a verb does to the machine. The zero value is invalid, so a
// new verb has to say.
type cliKind int

const (
	cliReads  cliKind = iota + 1 // reports; changes nothing an operator keeps; has --json
	cliWrites                    // changes a file, a unit or another machine
	cliRuns                      // runs until it is stopped
)

// cliFlags is every flag any verb takes. A verb declares the ones it has; the
// others stay at their zero value.
type cliFlags struct {
	JSON, Offline, NoStart, ServesPeers, Purge, AllowHumanRelay, DryRun bool

	Principal, Skip, Timeout                    string
	Claude, Opencode, Codex, Pack, Only         string
	Addr, Machine, Tmux, Adopt                  string
	Config, TokenFile, PublicKey, Grants        string
	StateDir, Out, Key, Signer, NextSigner, Seq string
	Fleet, MinSeq, In, File, Self               string
	From                                        string

	// Repeatable flags.
	Machines, Issuers []string
}

type cliVerb struct {
	path    string // "doctor", "principal add"
	args    string // the positional arguments, as the usage line spells them
	summary string // one line
	long    []string
	example string // one real command line, starting with "muster "
	kind    cliKind
	flags   func(fs *flag.FlagSet, o *cliFlags)
}

// cliGroup is a word that only holds subverbs.
type cliGroup struct {
	name    string
	summary string
	long    []string
	example string
}

var cliGroups = []cliGroup{
	{
		name:    "service",
		summary: "set up this binary as a per-user service",
		long: []string{
			"For the current user: launchd (Background domain) on macOS, `systemd --user` on Linux.",
			"Peers, delivery modules and Windows are not covered here: muster guide setup.",
		},
		example: "muster service status",
	},
	{
		name:    "principal",
		summary: "enrol, list, re-grant or bring clients up to date",
		long: []string{
			"A running service picks a change up within seconds, with no restart and no dropped connections",
			"(SIGHUP applies it now).",
		},
		example: "muster principal list",
	},
	{
		name:    "human-proof",
		summary: "the key lists whose signed human proofs are believed",
		long:    []string{"Which files are trusted is read when the service starts, so a change takes a restart."},
		example: "muster human-proof list",
	},
	{
		name:    "key",
		summary: "this machine's signing key for peers that authenticate by key",
		long: []string{
			"The private key lives in the state directory, owner-only, and is never printed.",
		},
		example: "muster key show",
	},
	{
		name:    "machine-list",
		summary: "the owner-signed machine list",
		long: []string{
			"The owner makes a signing key (keygen), writes a draft (create), signs it (sign) and hands it to the",
			"peers (push). A machine takes only a list that verifies against the signer it pins.",
		},
		example: "muster machine-list show list.json",
	},
	{
		name:    "grant",
		summary: "sign this machine in to a ChatGPT subscription once",
		long: []string{
			"muster then keeps the grant and renews it, and each session it sandboxes gets only the short-lived",
			"access token, never the refresh token. A session gets this sign-in only on a machine whose",
			"FLEET_OPENCODE_PROVIDERS names openai (or names no provider at all). Whether one subscription may be",
			"shared by automated sessions is a question of the provider's terms; muster does not decide it for you.",
		},
		example: "muster grant status",
	},
}

func flagConfig(fs *flag.FlagSet, o *cliFlags) {
	fs.StringVar(&o.Config, "config", "", "the config `PATH` (default: FLEET_CONFIG)")
}

func flagStateDir(fs *flag.FlagSet, o *cliFlags) {
	fs.StringVar(&o.StateDir, "state-dir", "", "the state `DIR` (default: FLEET_STATE_DIR, else the service installer's)")
}

func flagJSON(fs *flag.FlagSet, o *cliFlags) {
	fs.BoolVar(&o.JSON, "json", false, "print JSON instead of text")
}

// flagPins declares what a machine list is verified against.
func flagPins(fs *flag.FlagSet, o *cliFlags) {
	flagConfig(fs, o)
	fs.StringVar(&o.Fleet, "fleet", "", "the fleet `ID` to pin, with --signer")
	fs.StringVar(&o.Signer, "signer", "", "the `PUBKEY` to pin, with --fleet")
}

// flagPeerClient declares what push and fetch need to reach a peer.
func flagPeerClient(fs *flag.FlagSet, o *cliFlags) {
	flagConfig(fs, o)
	flagStateDir(fs, o)
	fs.StringVar(&o.Self, "self", "", "this machine's `ID` (default: FLEET_MACHINE)")
}

var cliVerbs = []cliVerb{
	{
		path: "serve", kind: cliRuns, summary: "start the service",
		long: []string{
			"Configured by the FLEET_* environment only; it takes no other argument. `muster service install`",
			"sets it up to run by itself: muster guide setup.",
		},
		example: "muster serve",
	},
	{
		path: "doctor", kind: cliReads, summary: "read-only installation check",
		long: []string{
			"One row per dependency of a working installation; exits 1 when any row fails, 0 otherwise (warn,",
			"unknown and skip never change the exit code), 2 on a usage error. Each failing row names its entry in",
			"`muster guide repair`. Run it under the service unit's environment, not a login shell's.",
			"",
			"hooks.pre-commit is the one row about a source clone rather than the installation: it is answered",
			"only when run from inside a clone of this repository, and is skipped anywhere else.",
		},
		example: "muster doctor --offline",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagJSON(fs, o)
			fs.BoolVar(&o.Offline, "offline", false, "do not probe peers")
			fs.StringVar(&o.Principal, "principal", "", "the supervising client's principal `NAME`; its grants are checked")
			fs.Func("skip", "report the rows `ID[,ID]` as skipped", func(v string) error {
				o.Skip += "," + v
				return nil
			})
			fs.StringVar(&o.Timeout, "timeout", "", "limit for one probe, `D` such as 3s")
		},
	},
	{
		path: "compat", kind: cliReads, summary: "check a candidate runtime build",
		long: []string{
			"Checks what muster needs from the candidate, in a private server of its own with a generated HOME.",
			"It needs no running muster service and no account, never touches the service's sessions, and sends",
			"nothing to a model. Exactly one of --claude, --opencode and --codex is required.",
			"",
			"Exit codes: 0 every must check passed, 1 a must check failed, 2 could not certify (a must check",
			"could not run) or a bad invocation. Progress goes to stderr.",
		},
		example: "muster compat --claude /opt/candidate/claude",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			fs.StringVar(&o.Claude, "claude", "", "the Claude Code candidate at `PATH`; never looked up on PATH")
			fs.StringVar(&o.Opencode, "opencode", "", "the opencode candidate at `PATH`; never looked up on PATH")
			fs.StringVar(&o.Codex, "codex", "", "the `DIR` the candidate codex-app-server-package was unpacked in, whole")
			flagJSON(fs, o)
			fs.StringVar(&o.Pack, "pack", "", "save the raw evidence in `DIR` (new or empty; captures are redacted)")
			fs.StringVar(&o.Only, "only", "", "run only these check `IDS`; the report is then a partial run")
			fs.StringVar(&o.Timeout, "timeout", "", "overall limit, `D` such as 20m (default 20m)")
		},
	},
	{
		path: "service install", kind: cliWrites, summary: "install or update the service",
		long: []string{
			"Creates the state directory and a principal table (never overwriting one), writes the unit, runs",
			"`muster doctor` under the unit's environment, copies the binary to ~/.local/bin, loads the unit and",
			"checks /v1/health. Idempotent: a second run changes nothing and says so; a run after an upgrade",
			"updates the installed binary and restarts the service. An address that is not loopback is refused",
			"unless --serves-peers declares it (or the unit already has it); never 0.0.0.0. Without --adopt it",
			"refuses while another unit that sets FLEET_ADDR sits beside the standard one. On macOS it also writes",
			"a login item that loads the service at each GUI login.",
			"",
			"It keeps every other FLEET_* variable and every LANG / LC_* variable the unit already has.",
			"FLEET_STATE_DIR and FLEET_CONFIG are the layout's: a different value is reset, said aloud. On macOS",
			"it keeps the unit's PATH too, and writes one when there is none.",
			"",
			"Exits 0 when done, 3 when it refused before changing anything, 2 for a usage error and 1 for any",
			"other failure, which may have left something written.",
		},
		example: "muster service install --addr 127.0.0.1:8775",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			fs.StringVar(&o.Addr, "addr", "", "listen `ADDR`, or a comma-separated list (default "+svcDefaultAddr+")")
			fs.BoolVar(&o.ServesPeers, "serves-peers", false, "this machine serves federation peers: allow --addr to name a specific interface address")
			fs.StringVar(&o.Adopt, "adopt", "", "take over the unit `UNIT` (label, name or file path) that already runs muster here")
			fs.StringVar(&o.Machine, "machine", "", "this machine's `ID` (default: the short hostname)")
			fs.StringVar(&o.Tmux, "tmux", "", "the multiplexer binary `PATH` (default: the one found on PATH)")
			fs.BoolVar(&o.NoStart, "no-start", false, "write the files and run doctor; do not load or start the unit")
		},
	},
	{
		path: "service status", kind: cliReads, summary: "is the service installed and healthy",
		long:    []string{"Unit present, loaded, healthy, and which binary it runs. Exits 1 unless all hold."},
		example: "muster service status",
		flags:   flagJSON,
	},
	{
		path: "service restore", kind: cliWrites, summary: "put the installed unit back",
		long: []string{
			"Loads the unit, starts it if it is stopped and checks /v1/health; rewrites no configuration. On macOS",
			"it moves a copy out of gui/<uid> first and puts LimitLoadToSessionType=Background back in a unit that",
			"lost it. On macOS install also writes a login item that does the load at each GUI login.",
		},
		example: "muster service restore",
	},
	{
		path: "service uninstall", kind: cliWrites, summary: "unload and remove the unit",
		long:    []string{"Configuration, tokens, state and the binary stay, unless --purge."},
		example: "muster service uninstall",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			fs.BoolVar(&o.Purge, "purge", false, "also delete configuration, tokens, state and the binary")
		},
	},
	{
		path: "principal add", args: "<name>", kind: cliWrites, summary: "enrol a client",
		long: []string{
			"Mints a token, writes it owner-only beside the config and adds the principal. With --public-key the",
			"principal is a peer that signs, and there is no token.",
			"",
			"grants: " + strings.Join(grantNames(), " · "),
		},
		example: "muster principal add viewer --grants=read",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			fs.StringVar(&o.Grants, "grants", "", "the `LIST` of grants, comma-separated (required)")
			flagConfig(fs, o)
			fs.StringVar(&o.TokenFile, "token-file", "", "write the token to `PATH`")
			fs.StringVar(&o.PublicKey, "public-key", "", "the peer's `ed25519:...` public key; no token is made")
		},
	},
	{
		path: "principal list", kind: cliReads, summary: "who can do what",
		long:    []string{"Tokens are never printed."},
		example: "muster principal list",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagConfig(fs, o)
			flagJSON(fs, o)
		},
	},
	{
		path: "principal grant", args: "<name> <grant>...", kind: cliWrites, summary: "add grants to a principal",
		long: []string{
			"Grants may be separated by spaces or commas. The config is rewritten atomically after a dated backup",
			"beside it. human-relay is refused unless --allow-human-relay is given.",
			"",
			"grants: " + strings.Join(grantNames(), " · "),
		},
		example: "muster principal grant viewer send",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagConfig(fs, o)
			fs.BoolVar(&o.AllowHumanRelay, "allow-human-relay", false, "allow the human-relay grant")
		},
	},
	{
		path: "principal revoke", args: "<name> <grant>...", kind: cliWrites, summary: "take grants from a principal",
		long: []string{
			"Grants may be separated by spaces or commas. The config is rewritten atomically after a dated backup",
			"beside it.",
		},
		example: "muster principal revoke viewer send",
		flags:   flagConfig,
	},
	{
		path: "principal ensure", kind: cliWrites, summary: "bring a client's principal up to date from a needs file",
		long: []string{
			"Compares the config with the needs file and adds what the config is missing: grants on a principal,",
			"a principal's kind, and trusted proof key lists. It only adds — extra grants stay, and the needs file",
			"may not ask for human-relay. A listed principal the config does not have is skipped and said, because",
			"making one mints a token and that is muster principal add. A principal that holds human-relay or names",
			"humanRelayFor is said, not changed. Everything lands in one atomic write with one dated backup, and",
			"nothing is written when nothing is missing. --dry-run writes nothing; --json gives the same facts.",
			"The file is JSON: version 1, principals with name / kind / grants, and trust, the absolute paths of",
			"proof key lists (the same lists muster human-proof trust adds to humanProof.trust).",
		},
		example: "muster principal ensure --from=client.json",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagConfig(fs, o)
			fs.BoolVar(&o.DryRun, "dry-run", false, "report what would change; write nothing")
			fs.StringVar(&o.From, "from", "", "the needs `FILE` to apply (required)")
			flagJSON(fs, o)
		},
	},
	{
		path: "human-proof trust", args: "<absolute path>", kind: cliWrites, summary: "trust the signed proofs of a key list",
		long: []string{
			"A change is written atomically after a dated backup beside the config. Which files are trusted is",
			"read when the service starts, so a change takes a restart.",
		},
		example: "muster human-proof trust /etc/muster/proof-keys",
		flags:   flagConfig,
	},
	{
		path: "human-proof untrust", args: "<absolute path>", kind: cliWrites, summary: "stop trusting a key list",
		long: []string{
			"A change is written atomically after a dated backup beside the config. Which files are trusted is",
			"read when the service starts, so a change takes a restart.",
		},
		example: "muster human-proof untrust /etc/muster/proof-keys",
		flags:   flagConfig,
	},
	{
		path: "human-proof list", kind: cliReads, summary: "the trusted lists and how many keys each holds",
		example: "muster human-proof list",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagConfig(fs, o)
			flagJSON(fs, o)
		},
	},
	{
		path: "key init", kind: cliWrites, summary: "make this machine's signing key if it has none",
		long:    []string{"Prints the public key, which the peer takes."},
		example: "muster key init",
		flags:   flagStateDir,
	},
	{
		path: "key show", kind: cliReads, summary: "print the public key and its fingerprint",
		long:    []string{"Give it to a peer: `muster principal add <name> --grants=read --public-key=ed25519:...` there."},
		example: "muster key show",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagStateDir(fs, o)
			flagJSON(fs, o)
		},
	},
	{
		path: "key rotate", kind: cliWrites, summary: "replace the key and tell every key peer",
		long: []string{
			"Makes a new key, tells every key peer while still signing with the old one (which a peer keeps",
			"accepting for ten minutes), and switches only when all have answered; a re-run after a failure offers",
			"the same new key. It needs FLEET_MACHINE (or --machine)",
			"and the config (FLEET_CONFIG or --config).",
		},
		example: "muster key rotate",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagStateDir(fs, o)
			flagConfig(fs, o)
			fs.StringVar(&o.Machine, "machine", "", "this machine's `ID` (default: FLEET_MACHINE)")
		},
	},
	{
		path: "machine-list keygen", kind: cliWrites, summary: "make the owner's signing key",
		long:    []string{"Keep it offline: the service never reads it. It never replaces a key."},
		example: "muster machine-list keygen --out=owner.key",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			fs.StringVar(&o.Out, "out", "", "write the private key to `FILE` (required)")
		},
	},
	{
		path: "machine-list create", kind: cliWrites, summary: "write an unsigned draft",
		long:    []string{"Needs the signer: --key or --signer. Edit the draft by hand if you prefer."},
		example: "muster machine-list create --fleet=home --key=owner.key --out=draft.json",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			fs.StringVar(&o.Fleet, "fleet", "", "the fleet `ID`")
			fs.StringVar(&o.Key, "key", "", "the owner's key `FILE`")
			fs.StringVar(&o.Signer, "signer", "", "the owner's `PUBKEY`, instead of --key")
			fs.StringVar(&o.NextSigner, "next-signer", "", "the `PUBKEY` that takes over next")
			fs.StringVar(&o.Seq, "seq", "", "the sequence number `N` (default 1)")
			fs.Func("machine", "`ID,PUBKEY,ADDR|ADDR,GRANT|GRANT`, repeatable", func(v string) error {
				o.Machines = append(o.Machines, v)
				return nil
			})
			fs.Func("issuer", "`ID,PUBKEY`, repeatable", func(v string) error {
				o.Issuers = append(o.Issuers, v)
				return nil
			})
			fs.StringVar(&o.Out, "out", "", "write the draft to `FILE` (default: standard output)")
		},
	},
	{
		path: "machine-list sign", kind: cliWrites, summary: "sign a draft",
		example: "muster machine-list sign --in=draft.json --key=owner.key --out=list.json",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			fs.StringVar(&o.In, "in", "", "the draft `FILE` (required)")
			fs.StringVar(&o.Key, "key", "", "the owner's key `FILE` (required)")
			fs.StringVar(&o.Seq, "seq", "", "set the sequence number to `N`")
			fs.StringVar(&o.Out, "out", "", "write the list to `FILE` (default: standard output)")
		},
	},
	{
		path: "machine-list verify", args: "<file>", kind: cliReads, summary: "check a list against what you pin",
		long: []string{
			"Pins are --fleet and --signer, or the machineList block of the config. Exits 1 if the list does",
			"not verify.",
		},
		example: "muster machine-list verify list.json",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagPins(fs, o)
			fs.StringVar(&o.MinSeq, "min-seq", "", "refuse a sequence number under `N`")
			flagJSON(fs, o)
		},
	},
	{
		path: "machine-list show", args: "<file>", kind: cliReads, summary: "print what a list says",
		long:    []string{"The contents are marked unverified unless there is something to verify them against."},
		example: "muster machine-list show list.json",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagPins(fs, o)
			flagJSON(fs, o)
		},
	},
	{
		path: "machine-list push", args: "<machine>...", kind: cliWrites, summary: "hand this machine's list to peers",
		long: []string{
			"Signed with this machine's key; the peer must hold the push-list grant for it, and takes the list only",
			"if it verifies against ITS pinned signer and its seq is higher than any it has accepted. A list this",
			"machine would not take itself is not sent.",
		},
		example: "muster machine-list push builder",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			fs.StringVar(&o.File, "file", "", "send this `FILE` instead of the config's list")
			flagPeerClient(fs, o)
		},
	},
	{
		path: "machine-list fetch", args: "<machine>", kind: cliReads, summary: "read the list a peer has in force",
		long: []string{
			"The peer needs the read grant. The list is verified against what you pin and written to --out or",
			"standard output; it is never installed.",
		},
		example: "muster machine-list fetch builder --out=list.json",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			fs.StringVar(&o.Out, "out", "", "write the list to `FILE` (default: standard output)")
			flagPeerClient(fs, o)
			flagJSON(fs, o)
		},
	},
	{
		path: "grant login", kind: cliWrites, summary: "sign in with a code on another device",
		long: []string{
			"Prints an address and a code, then waits up to 15 minutes for the approval. Nothing is typed into",
			"muster.",
		},
		example: "muster grant login",
		flags:   flagStateDir,
	},
	{
		path: "grant import", args: "<auth.json>", kind: cliWrites, summary: "adopt an opencode sign-in you already have",
		long: []string{
			"Takes the ChatGPT sign-in out of an opencode auth.json. muster rotates the refresh token from then on,",
			"so sign out of the source copy afterwards.",
		},
		example: "muster grant import auth.json",
		flags:   flagStateDir,
	},
	{
		path: "grant status", kind: cliReads, summary: "is the sign-in ok",
		long:    []string{"Says ok, lapsed, revoked or signed out; exits 1 unless ok."},
		example: "muster grant status",
		flags: func(fs *flag.FlagSet, o *cliFlags) {
			flagStateDir(fs, o)
			flagJSON(fs, o)
		},
	},
	{
		path: "grant logout", kind: cliWrites, summary: "delete the stored sign-in",
		long:    []string{"Sessions already running keep the access token they hold until it lapses."},
		example: "muster grant logout",
		flags:   flagStateDir,
	},
	{
		path: "run-default", args: "[flags] -- <command> [<argument>...]", kind: cliRuns,
		summary: "start a command on the machine's default account",
		long: []string{
			"For a program that is not a session: a scheduled job, a terminal, a chat bridge. A session is the first",
			"choice. The default is read at each start, so a new choice reaches the next run; the service need not be",
			"running. The command, its arguments, streams, signals and exit status are passed on unchanged. Variables",
			"that would choose another account or credential are taken out. It runs on the terminal runtime's accounts",
			"(Claude Code), on macOS and Linux.",
			"",
			"Exit status before the command starts: 2 bad usage, 125 refused (nothing started), 126 the command could",
			"not be started, 127 it was not found.",
		},
		example: "muster run-default -- claude --version",
		flags:   flagStateDir,
	},
	{
		path: "guide", args: "[<topic>]", kind: cliReads, summary: "how to set up, repair and call the service",
		long:    []string{"With no topic it lists the topics. The text is in the binary and needs no network."},
		example: "muster guide setup",
		flags:   flagJSON,
	},
	{
		path: "version", kind: cliReads, summary: "print the build",
		long:    []string{"`muster --version` prints the same line."},
		example: "muster version",
		flags:   flagJSON,
	},
	{
		path: "help", kind: cliReads, summary: "list the commands",
		long:    []string{"`muster -h` and `muster --help` print the same list."},
		example: "muster help",
		flags:   flagJSON,
	},
}

func findVerb(path string) (cliVerb, bool) {
	for _, v := range cliVerbs {
		if v.path == path {
			return v, true
		}
	}
	return cliVerb{}, false
}

func findGroup(name string) (cliGroup, bool) {
	for _, g := range cliGroups {
		if g.name == name {
			return g, true
		}
	}
	return cliGroup{}, false
}

// subVerbs is the words that may follow a group's name, in registry order.
func subVerbs(group string) []string {
	var out []string
	for _, v := range cliVerbs {
		if head, sub, ok := strings.Cut(v.path, " "); ok && head == group {
			out = append(out, sub)
		}
	}
	return out
}

// topWords is every first word the binary accepts.
func topWords() []string {
	var out []string
	for _, v := range cliVerbs {
		head, _, _ := strings.Cut(v.path, " ")
		if !slices.Contains(out, head) {
			out = append(out, head)
		}
	}
	return out
}

// verbFlagSet declares a verb's flags on a fresh set, bound to o.
func verbFlagSet(v cliVerb, o *cliFlags) *flag.FlagSet {
	fs := flag.NewFlagSet(v.path, flag.ContinueOnError)
	fs.SetOutput(io.Discard) // every message is written here, in one form
	fs.Usage = func() {}
	if v.flags != nil {
		v.flags(fs, o)
	}
	return fs
}

func flagNames(fs *flag.FlagSet) []string {
	var out []string
	fs.VisitAll(func(f *flag.Flag) { out = append(out, "--"+f.Name) })
	return out
}

// usageError is a bad invocation: what is wrong, and the one command to run
// next, on one line.
type usageError struct {
	path string // the verb or group; empty for the binary itself
	what string
}

func (e *usageError) Error() string {
	name := strings.TrimSpace("muster " + e.path)
	stop := "."
	if strings.HasSuffix(e.what, "?") {
		stop = ""
	}
	return fmt.Sprintf("%s: %s%s Run: %s --help", name, e.what, stop, name)
}

func badUsage(path, format string, a ...any) error {
	return &usageError{path: path, what: fmt.Sprintf(format, a...)}
}

// parsedVerb is a command line that was read.
type parsedVerb struct {
	cliFlags
	pos []string
	// set holds each flag the line named, by name, with its value: "not given"
	// and "given empty" are different mistakes.
	set map[string]string
}

// parseVerb is the only reader of a verb's arguments. rest is what follows the
// verb's words. done means the help was asked for and printed. Flags and
// positional arguments may come in any order; `--` ends the flags.
func parseVerb(path string, rest []string, help io.Writer) (p parsedVerb, done bool, err error) {
	p.set = map[string]string{}
	v, ok := findVerb(path)
	if !ok {
		return p, false, fmt.Errorf("muster: %q is not in the command registry", path)
	}
	fs := verbFlagSet(v, &p.cliFlags)
	// Asked anywhere on the line, help wins over every other mistake on it, and
	// nothing runs.
	for _, a := range rest {
		if a == "--" {
			break
		}
		if isHelpFlag(a) {
			fmt.Fprintln(help, verbHelp(v))
			return p, true, nil
		}
	}
	defer func() {
		fs.Visit(func(f *flag.Flag) { p.set[f.Name] = f.Value.String() })
	}()
	for {
		if err := fs.Parse(rest); err != nil {
			return p, false, flagError(v, fs, err)
		}
		left := fs.Args()
		if len(left) == 0 {
			return p, false, nil
		}
		// Parse stops at `--` and at the first positional argument.
		if n := len(rest) - len(left); n > 0 && rest[n-1] == "--" {
			p.pos = append(p.pos, left...)
			return p, false, nil
		}
		p.pos = append(p.pos, left[0])
		rest = left[1:]
	}
}

// flagError turns the flag package's message into ours, with the nearest flag
// for one the verb does not have.
func flagError(v cliVerb, fs *flag.FlagSet, err error) error {
	msg := err.Error()
	if name, ok := strings.CutPrefix(msg, "flag provided but not defined: "); ok {
		name = "--" + strings.TrimLeft(name, "-")
		if near := nearest(name, flagNames(fs)); near != "" {
			return badUsage(v.path, "unknown flag %s; did you mean %s?", name, near)
		}
		return badUsage(v.path, "unknown flag %s", name)
	}
	// "flag needs an argument: -config", "invalid value ... for flag -x: ..."
	msg = strings.Replace(msg, "flag needs an argument: -", "flag needs a value: --", 1)
	msg = strings.Replace(msg, "for flag -", "for flag --", 1)
	msg = strings.Replace(msg, "for -", "for --", 1)
	return badUsage(v.path, "%s", msg)
}

// noArgs refuses a positional argument on a verb that takes none.
func noArgs(path string, pos []string) error {
	if len(pos) == 0 {
		return nil
	}
	return badUsage(path, "unexpected argument %q", pos[0])
}

// unknownWord refuses a word that is no verb, with the nearest one.
func unknownWord(group, word string, known []string) error {
	what := "command"
	if strings.HasPrefix(word, "-") {
		what = "flag"
	}
	if near := nearest(word, known); near != "" {
		full := strings.TrimSpace("muster " + group + " " + near)
		return badUsage(group, "unknown %s %q; did you mean %q?", what, word, full)
	}
	return badUsage(group, "unknown %s %q", what, word)
}

// groupArgs handles the start of a grouped command: the group's own help, a
// missing subverb and a mistyped one. It returns the verb's path and the rest.
func groupArgs(group string, args []string, help io.Writer) (path string, rest []string, done bool, err error) {
	subs := subVerbs(group)
	if len(args) == 0 {
		return "", nil, false, badUsage(group, "name a command: %s", strings.Join(subs, ", "))
	}
	// `muster <group> help` answers as `--help` does.
	if args[0] == "help" {
		g, _ := findGroup(group)
		fmt.Fprintln(help, groupHelp(g))
		return "", nil, true, nil
	}
	for i, a := range args {
		if slices.Contains(subs, a) {
			// Flags written before the subverb go with the rest.
			rest = append(append([]string(nil), args[:i]...), args[i+1:]...)
			return group + " " + a, rest, false, nil
		}
		if !strings.HasPrefix(a, "-") {
			return "", nil, false, unknownWord(group, a, subs)
		}
		if isHelpFlag(a) {
			g, _ := findGroup(group)
			fmt.Fprintln(help, groupHelp(g))
			return "", nil, true, nil
		}
	}
	return "", nil, false, unknownWord(group, args[0], subs)
}

func usageLine(v cliVerb) string {
	line := "usage: muster " + v.path
	if v.args != "" {
		line += " " + v.args
	}
	// A verb whose flags must come before its arguments places them itself.
	if v.flags != nil && !strings.Contains(v.args, "[flags]") {
		line += " [flags]"
	}
	return line
}

// verbHelp is what `muster <verb> --help` prints: this verb only.
func verbHelp(v cliVerb) string {
	out := []string{usageLine(v), "", capitalise(v.summary) + "."}
	if len(v.long) > 0 {
		out = append(out, "")
		out = append(out, v.long...)
	}
	var o cliFlags
	fs := verbFlagSet(v, &o)
	var flags []string
	fs.VisitAll(func(f *flag.Flag) {
		value, text := flag.UnquoteUsage(f)
		left := "--" + f.Name
		if value != "" {
			left += " " + value
		}
		flags = append(flags, fmt.Sprintf("  %-22s %s", left, text))
	})
	if len(flags) > 0 {
		out = append(out, "", "Flags:")
		out = append(out, flags...)
	}
	return strings.Join(append(out, "", "Example:", "  "+v.example), "\n")
}

// groupHelp is what `muster <group> --help` prints.
func groupHelp(g cliGroup) string {
	out := []string{"usage: muster " + g.name + " <command>", "", capitalise(g.summary) + ".", ""}
	out = append(out, g.long...)
	out = append(out, "", "Commands:")
	for _, sub := range subVerbs(g.name) {
		v, _ := findVerb(g.name + " " + sub)
		left := v.path
		if v.args != "" {
			left += " " + v.args
		}
		out = append(out, fmt.Sprintf("  muster %-36s %s", left, v.summary))
	}
	return strings.Join(append(out, "", "Each takes --help. Example:", "  "+g.example), "\n")
}

func capitalise(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// nearest is the known word a typo most likely meant, or "" when nothing is
// close. The limit grows with the word, so a short word is not matched to any
// other short word.
func nearest(word string, known []string) string {
	best, bestDist := "", len(word)/3+1
	for _, k := range known {
		if d := editDistance(strings.ToLower(word), strings.ToLower(k)); d <= bestDist && d < len(k) {
			if best == "" || d < bestDist {
				best, bestDist = k, d
			}
		}
	}
	return best
}

// editDistance counts insertions, deletions, substitutions and swaps of two
// neighbouring letters.
func editDistance(a, b string) int {
	ar, br := []rune(a), []rune(b)
	d := make([][]int, len(ar)+1)
	for i := range d {
		d[i] = make([]int, len(br)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(ar); i++ {
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && ar[i-1] == br[j-2] && ar[i-2] == br[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(ar)][len(br)]
}

func isHelpFlag(a string) bool { return a == "-h" || a == "-help" || a == "--help" }

// writeJSON is how every --json answer is written.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// isUsage reports whether err is a bad invocation, which exits 2.
func isUsage(err error) bool {
	var u *usageError
	return errors.As(err, &u)
}
