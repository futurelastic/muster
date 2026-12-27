package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/machinelist"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/service"
)

// The owner-signed machine list in the service (muster #351).
//
// config.json says where the list is and what to trust:
//
//	"machineList": { "mode": "shadow", "path": "/etc/muster/machines.json",
//	                 "fleet": "my-fleet", "signer": "ed25519:...", "nextSigner": "ed25519:..." }
//
// The signer is pinned HERE, by a person; it is never read from the list.
//
// Modes:
//
//	off      the list is ignored (the default, and what an absent block means)
//	shadow   verify and report; peers and principals are exactly what the config says
//	prefer   the list's machines win over a hand-written peer of the same id;
//	         hand-written peers it does not name stay. A list that fails to verify is
//	         reported loudly and the hand-written config is used unchanged.
//	only     the list is the sole source of peers. A list that fails to verify stops
//	         the service from starting: it never falls back to hand-written peers.

const (
	listModeOff    = "off"
	listModeShadow = "shadow"
	listModePrefer = "prefer"
	listModeOnly   = "only"
)

// machineListConfig is the "machineList" block of the config file.
type machineListConfig struct {
	Mode  string `json:"mode,omitempty"`
	Path  string `json:"path,omitempty"`
	Fleet string `json:"fleet,omitempty"`
	// Signer is the pinned public key, "ed25519:<base64url>".
	Signer string `json:"signer,omitempty"`
	// NextSigner is the pre-pinned recovery key, optional.
	NextSigner string `json:"nextSigner,omitempty"`
}

// validate is the shape check loadConfig runs: nothing here reads the list.
func (m *machineListConfig) validate() error {
	if m == nil {
		return nil
	}
	switch m.Mode {
	case "", listModeOff, listModeShadow, listModePrefer, listModeOnly:
	default:
		return fmt.Errorf("machineList: mode %q is not off, shadow, prefer or only", m.Mode)
	}
	if m.mode() == listModeOff {
		return nil
	}
	if m.Path == "" {
		return errors.New("machineList: a mode other than off needs the list's path")
	}
	if strings.TrimSpace(m.Fleet) == "" {
		return errors.New("machineList: a mode other than off needs the fleet id this machine belongs to")
	}
	if _, err := m.pinned(); err != nil {
		return err
	}
	return nil
}

func (m *machineListConfig) mode() string {
	if m == nil || m.Mode == "" {
		return listModeOff
	}
	return m.Mode
}

// pinned is the locally pinned signing keys: the signer, then the recovery key.
func (m *machineListConfig) pinned() ([]ed25519.PublicKey, error) {
	if m.Signer == "" {
		return nil, errors.New("machineList: a mode other than off needs the signer's public key, pinned here")
	}
	k, err := peerkey.ParsePublicKey(m.Signer)
	if err != nil {
		return nil, fmt.Errorf("machineList: signer: %w", err)
	}
	out := []ed25519.PublicKey{k}
	if m.NextSigner != "" {
		n, err := peerkey.ParsePublicKey(m.NextSigner)
		if err != nil {
			return nil, fmt.Errorf("machineList: nextSigner: %w", err)
		}
		out = append(out, n)
	}
	return out, nil
}

// listOutcome is what reading the list gave: verified, or the reason it was not.
type listOutcome struct {
	mode     string
	path     string
	stateDir string
	self     fleet.MachineId

	// rawHash identifies the file contents this outcome was read from (or why it
	// could not be read), so a live reload can tell a changed list from the one it
	// already looked at (muster #354).
	rawHash  string
	verified *machinelist.Verified
	// raw is the exact bytes verified, kept only for a list that verified: what
	// GET /v1/machine-list serves is the list in force, not whatever is on disk
	// now (muster #352).
	raw []byte
	// principals are the list's machines as principals, grants already checked.
	principals []service.Principal
	err        error
}

// loadMachineList reads and verifies the list the config points at. It never
// fails the caller: a failure is the outcome's err, and what to do about it is
// decided by mode (fatal, or reported).
func loadMachineList(cfg *fileConfig, stateDir string, self fleet.MachineId) listOutcome {
	o := listOutcome{mode: listModeOff, stateDir: stateDir, self: self}
	if cfg == nil || cfg.MachineList == nil {
		return o
	}
	ml := cfg.MachineList
	o.mode, o.path = ml.mode(), ml.Path
	if o.mode == listModeOff {
		return o
	}
	pins, err := ml.pinned()
	if err != nil {
		o.err = err
		return o
	}
	// Rollback protection needs somewhere durable to remember the highest list
	// accepted. Without it prefer and only could be fed an old genuine file.
	if stateDir == "" && (o.mode == listModePrefer || o.mode == listModeOnly) {
		o.err = errors.New("machine list: FLEET_STATE_DIR is not set, and the highest list accepted is remembered there (without it an older genuine list could be replayed)")
		return o
	}
	var minSeq uint64
	if stateDir != "" {
		if minSeq, err = machinelist.ReadSeq(stateDir); err != nil {
			o.err = err
			return o
		}
	}
	raw, err := os.ReadFile(ml.Path)
	if err != nil {
		o.rawHash = "unreadable:" + err.Error()
		o.err = fmt.Errorf("machine list: %w", err)
		return o
	}
	o.rawHash = contentHash(raw)
	return o.verifyRaw(ml, pins, raw, minSeq)
}

// verifyRaw verifies raw against the pinned signers and checks its grants. It is
// the one function a list read from the file and a list pushed by a peer both go
// through, so the two can never disagree about what verifies (muster #352). minSeq
// is what Verify refuses anything below.
func (o listOutcome) verifyRaw(ml *machineListConfig, pins []ed25519.PublicKey, raw []byte, minSeq uint64) listOutcome {
	v, err := machinelist.Verify(raw, machinelist.Verifier{Fleet: ml.Fleet, Signers: pins, MinSeq: minSeq})
	if err != nil {
		o.err = err
		return o
	}
	principals, err := machinePrincipals(v.Document)
	if err != nil {
		o.err = err
		return o
	}
	o.verified, o.principals, o.raw = &v, principals, raw
	return o
}

// errListGrant marks a refusal of a list over a grant it names: one this build
// does not know, or one a list may not give. Both refuse the whole list.
var errListGrant = errors.New("machine list: grant")

type listGrantError struct{ msg string }

func (e listGrantError) Error() string        { return e.msg }
func (e listGrantError) Is(target error) bool { return target == errListGrant }

// machinePrincipals turns the list's machines into principals: a machine in the
// list may call this one with the grants the list gives it, proving itself by
// its key. Every grant must be one this build knows, or the whole list is
// refused — a grant silently dropped would be a machine quietly given less, or
// one that a newer owner meant to withhold, given more by a typo. The local-only
// grants a list may never give are refused the same way, from the one set in
// localGrants (muster #502).
func machinePrincipals(doc machinelist.Document) ([]service.Principal, error) {
	var out []service.Principal
	for _, m := range doc.Machines {
		var grants []service.Grant
		for _, g := range m.Grants {
			gr := service.Grant(g)
			if !service.ValidGrant(gr) {
				return nil, listGrantError{fmt.Sprintf("machine list: machine %q: unknown grant %q", m.ID, g)}
			}
			// A grant the list may not give is refused whole, as an unknown grant
			// is, rather than dropped: dropping it would be a machine quietly
			// given less than the owner wrote. The set and each member's reason
			// live in localGrants(), written once so a client validator and the
			// replacement rule can never disagree about it (muster #502).
			if isLocalGrant(gr) {
				return nil, listGrantError{fmt.Sprintf("machine list: machine %q: a list cannot give %q; an operator grants it on this machine, in the config", m.ID, g)}
			}
			grants = append(grants, gr)
		}
		k, err := peerkey.ParsePublicKey(m.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("machine list: machine %q: %w", m.ID, err)
		}
		out = append(out, service.Principal{Name: m.ID, PublicKey: k, Grants: grants})
	}
	return out, nil
}

// fatal reports whether the service must refuse to start: only-mode, and the
// list did not verify.
func (o listOutcome) fatal() error {
	if o.mode == listModeOnly && o.err != nil {
		return fmt.Errorf("machine list is the only source of peers and does not verify: %w", o.err)
	}
	return nil
}

// active reports whether a verified list is changing anything.
func (o listOutcome) active() bool {
	return o.verified != nil && (o.mode == listModePrefer || o.mode == listModeOnly)
}

// peers is the effective peer list. In shadow and off it is base, untouched.
func (o listOutcome) peers(base []peerEntry) []peerEntry {
	if o.fatal() != nil {
		return nil
	}
	if !o.active() {
		return base
	}
	fromList := map[fleet.MachineId]peerEntry{}
	var order []fleet.MachineId
	for _, m := range o.verified.Document.Machines {
		id := fleet.MachineId(m.ID)
		// This machine is in its own list; it is not its own peer. A machine with
		// no address can call others but cannot be called.
		if id == o.self || len(m.Addresses) == 0 {
			continue
		}
		fromList[id] = peerEntry{machine: id, urls: append([]string(nil), m.Addresses...), auth: peerAuthKey}
		order = append(order, id)
	}
	var out []peerEntry
	if o.mode == listModePrefer {
		for _, b := range base {
			if _, ok := fromList[b.machine]; !ok {
				out = append(out, b)
			}
		}
	}
	for _, id := range order {
		out = append(out, fromList[id])
	}
	return out
}

// principalsFor is the effective principal table. Principals that are clients
// (an operator's token, say) are never touched: the list is about machines. A
// principal the list names replaces a hand-written one of the same name; in
// only mode a hand-written principal named after a hand-written peer is dropped
// too, since that peer no longer exists. A machine removed from the list keeps
// any principal the config gave it under another route — the config owns those.
func (o listOutcome) principalsFor(base []service.Principal, handPeers []peerEntry) []service.Principal {
	if !o.active() {
		return base
	}
	listed := map[string]bool{}
	for _, p := range o.principals {
		if fleet.MachineId(p.Name) != o.self {
			listed[p.Name] = true
		}
	}
	dropped := map[string]bool{}
	if o.mode == listModeOnly {
		for _, h := range handPeers {
			dropped[string(h.machine)] = true
		}
	}
	var out []service.Principal
	hand := map[string]service.Principal{}
	for _, p := range base {
		hand[p.Name] = p
		if listed[p.Name] || dropped[p.Name] {
			continue
		}
		out = append(out, p)
	}
	for _, p := range o.principals {
		if listed[p.Name] {
			if carried := carriesLocalGrants(hand[p.Name], p); len(carried) > 0 {
				p.Grants = append(append([]service.Grant(nil), p.Grants...), carried...)
			}
			out = append(out, p)
		}
	}
	return out
}

// localGrants are the grants a signed list may not give and an operator writes by
// hand on this machine. Each is a decision about THIS machine, so a list that names
// one is refused whole (machinePrincipals), and in prefer and only each is carried
// across from a hand-written principal of the same name (carriesLocalGrants). The
// set is defined here, once, and read by both through isLocalGrant; muster #502.
//
//   - push-list (muster #352): who may hand this machine its next list is decided
//     HERE, by an operator, like the pinned signer; a signed list cannot name its
//     own pushers.
//   - debug (muster #450): whether this machine's process may be profiled, and by
//     whom, is as local a decision as the pinned signer; a list that named it would
//     let one owner-signed file read this process's internals everywhere at once.
//   - credentials (muster #498): who may change which provider account this
//     machine's sessions bill, or hand them a different key; a list that named it
//     would widen that on every machine at once.
//   - record (muster #455, the owner's ruling on #441): a session's full record is
//     whatever its agent printed or read, so which machine may read it is for the
//     machine that owns the sessions to say; one list that named it would open every
//     machine's session content to a peer at once.
func localGrants() []service.Grant {
	return []service.Grant{
		service.GrantPushList, service.GrantDebug, service.GrantCredentials, service.GrantRecord,
	}
}

// isLocalGrant reports whether g is a grant a signed list may not give (localGrants).
func isLocalGrant(g service.Grant) bool {
	return slices.Contains(localGrants(), g)
}

// localGrantsOf lists the local-only grants a principal holds, in localGrants'
// order.
func localGrantsOf(p service.Principal) []service.Grant {
	var out []service.Grant
	for _, g := range localGrants() {
		if p.Allows(g) {
			out = append(out, g)
		}
	}
	return out
}

// carriesLocalGrants are the local-only grants a listed machine keeps from its
// hand-written principal of the same name. The list replaces that principal, and
// a list cannot give these grants, so without this an operator could never grant
// any of them to a listed machine in prefer or only (muster #502, generalizing
// the push-list rule of #352). They are carried only when the hand-written
// principal names the same public key: a list that rotates the machine's key lets
// them lapse, which is the safe direction, and `muster doctor` says so.
func carriesLocalGrants(hand, listed service.Principal) []service.Grant {
	if len(hand.PublicKey) == 0 || !bytes.Equal(hand.PublicKey, listed.PublicKey) {
		return nil
	}
	return localGrantsOf(hand)
}

// commit records the list's seq as the highest accepted, so an older genuine
// list is refused from now on. Shadow does not: it changes nothing.
func (o listOutcome) commit() error {
	if !o.active() || o.stateDir == "" {
		return nil
	}
	return machinelist.WriteSeq(o.stateDir, o.verified.Document.Seq)
}

// resolveEffectivePeers is the one reading of the peer list the service and
// `muster doctor` share: resolvePeers, then the machine list over it.
func resolveEffectivePeers(getenv func(string) string, cfg *fileConfig) ([]peerEntry, listOutcome, error) {
	self := fleet.MachineId(getenv("FLEET_MACHINE"))
	if self == "" {
		self = "local"
	}
	base, err := resolvePeers(getenv("FLEET_PEERS"), cfg)
	o := loadMachineList(cfg, getenv("FLEET_STATE_DIR"), self)
	return o.peers(base), o, err
}

// describe is the one-line account of an outcome, for the log and for doctor.
func (o listOutcome) describe() string {
	switch {
	case o.mode == listModeOff:
		return "machine list off"
	case o.err != nil:
		return fmt.Sprintf("machine list (%s) does not verify: %v", o.mode, o.err)
	default:
		d := o.verified.Document
		s := fmt.Sprintf("machine list (%s): fleet %q seq %d, signed by %s, %d machine(s)",
			o.mode, d.Fleet, d.Seq, peerkey.Fingerprint(o.verified.Signer), len(d.Machines))
		if o.verified.Recovery {
			s += " — signed by the recovery key: pin it as the signer"
		}
		return s
	}
}

// shadowDiff says what prefer or only would change, for a machine running in
// shadow. It is the whole reason shadow exists: read this, then switch.
func (o listOutcome) shadowDiff(base []peerEntry) []string {
	if o.verified == nil {
		return nil
	}
	have := map[fleet.MachineId]peerEntry{}
	for _, b := range base {
		have[b.machine] = b
	}
	var out []string
	listed := map[fleet.MachineId]bool{}
	for _, m := range o.verified.Document.Machines {
		id := fleet.MachineId(m.ID)
		if id == o.self || len(m.Addresses) == 0 {
			continue
		}
		listed[id] = true
		h, ok := have[id]
		switch {
		case !ok:
			out = append(out, "+ "+m.ID+" (in the list, not in the config)")
		case strings.Join(h.urls, ",") != strings.Join(m.Addresses, ","):
			out = append(out, "~ "+m.ID+" (addresses differ from the config)")
		}
	}
	for _, b := range base {
		if !listed[b.machine] {
			out = append(out, "- "+string(b.machine)+" (in the config, not in the list: kept by prefer, dropped by only)")
		}
	}
	return out
}

// --- the muster machine-list command ----------------------------------------

type listFlags struct {
	one  map[string]string
	many map[string][]string
	pos  []string
}

// runMachineList handles `muster machine-list ...`.
func runMachineList(args []string, getenv func(string) string, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) == 0 || args[0] != "machine-list" {
		return false, 0
	}
	verb, rest, done, err := groupArgs("machine-list", args[1:], stdout)
	if done {
		return true, 0
	}
	var p parsedVerb
	if err == nil {
		p, done, err = parseVerb(verb, rest, stdout)
		if done {
			return true, 0
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return true, 2
	}
	f := listFlags{one: p.set, many: map[string][]string{"machine": p.Machines, "issuer": p.Issuers}, pos: p.pos}
	switch verb {
	case "machine-list keygen":
		if err = noArgs(verb, p.pos); err == nil {
			err = listKeygen(f, stdout)
		}
	case "machine-list create":
		if err = noArgs(verb, p.pos); err == nil {
			err = listCreate(f, stdout)
		}
	case "machine-list sign":
		if err = noArgs(verb, p.pos); err == nil {
			err = listSign(f, stdout)
		}
	case "machine-list verify":
		err = listVerify(f, getenv, stdout)
	case "machine-list show":
		err = listShow(f, getenv, stdout)
	case "machine-list push":
		err = listPush(f, getenv, stdout)
	case "machine-list fetch":
		err = listFetch(f, getenv, stdout, stderr)
	}
	if isUsage(err) {
		fmt.Fprintln(stderr, err)
		return true, 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "muster machine-list:", err)
		return true, 1
	}
	return true, 0
}

func listKeygen(f listFlags, stdout io.Writer) error {
	out := f.one["out"]
	if out == "" {
		return errors.New("keygen needs --out=FILE for the private key")
	}
	if _, err := os.Stat(out); err == nil {
		return fmt.Errorf("%s already exists: this never replaces a key", out)
	}
	pub, priv, err := peerkey.Generate()
	if err != nil {
		return err
	}
	if err := peerkey.SavePrivate(out, priv); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s\n", peerkey.FormatPublicKey(pub))
	return nil
}

func splitBar(s string) []string {
	var out []string
	for _, p := range strings.Split(s, "|") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func listCreate(f listFlags, stdout io.Writer) error {
	signer := f.one["signer"]
	if keyPath := f.one["key"]; keyPath != "" {
		priv, err := peerkey.LoadPrivate(keyPath)
		if err != nil {
			return err
		}
		signer = peerkey.FormatPublicKey(priv.Public().(ed25519.PublicKey))
	}
	if signer == "" {
		return errors.New("create needs the signer: --key=FILE or --signer=PUBKEY")
	}
	seq := uint64(1)
	if s := f.one["seq"]; s != "" {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return fmt.Errorf("--seq=%s is not a number", s)
		}
		seq = n
	}
	doc := machinelist.Document{
		Format:     machinelist.Format,
		Fleet:      f.one["fleet"],
		Seq:        seq,
		IssuedAt:   time.Now().UTC().Format(time.RFC3339),
		Signers:    []string{signer},
		NextSigner: f.one["next-signer"],
		Machines:   []machinelist.Machine{},
		Issuers:    []machinelist.Issuer{},
	}
	for _, spec := range f.many["machine"] {
		parts := strings.Split(spec, ",")
		if len(parts) != 4 {
			return fmt.Errorf("--machine=%s: want ID,PUBKEY,ADDR|ADDR,GRANT|GRANT", spec)
		}
		doc.Machines = append(doc.Machines, machinelist.Machine{
			ID: strings.TrimSpace(parts[0]), PublicKey: strings.TrimSpace(parts[1]),
			Addresses: splitBar(parts[2]), Grants: splitBar(parts[3]),
		})
	}
	for _, spec := range f.many["issuer"] {
		id, key, ok := strings.Cut(spec, ",")
		if !ok {
			return fmt.Errorf("--issuer=%s: want ID,PUBKEY", spec)
		}
		doc.Issuers = append(doc.Issuers, machinelist.Issuer{ID: strings.TrimSpace(id), PublicKey: strings.TrimSpace(key)})
	}
	if err := machinelist.Validate(doc); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeOut(f.one["out"], append(raw, '\n'), stdout)
}

func listSign(f listFlags, stdout io.Writer) error {
	if f.one["in"] == "" || f.one["key"] == "" {
		return errors.New("sign needs --in=DRAFT and --key=FILE")
	}
	rawDraft, err := os.ReadFile(f.one["in"])
	if err != nil {
		return err
	}
	var doc machinelist.Document
	dec := json.NewDecoder(strings.NewReader(string(rawDraft)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("%s: %w", f.one["in"], err)
	}
	if s := f.one["seq"]; s != "" {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return fmt.Errorf("--seq=%s is not a number", s)
		}
		doc.Seq = n
	}
	priv, err := peerkey.LoadPrivate(f.one["key"])
	if err != nil {
		return err
	}
	signed, err := machinelist.Sign(doc, priv)
	if err != nil {
		return err
	}
	return writeOut(f.one["out"], signed, stdout)
}

func writeOut(path string, data []byte, stdout io.Writer) error {
	if path == "" {
		_, err := stdout.Write(data)
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// pinsFor reads what to verify against: the flags, else the config's block.
func pinsFor(f listFlags, getenv func(string) string) (machinelist.Verifier, bool, error) {
	if f.one["fleet"] != "" || f.one["signer"] != "" {
		if f.one["fleet"] == "" || f.one["signer"] == "" {
			return machinelist.Verifier{}, false, errors.New("--fleet and --signer go together")
		}
		var pins []ed25519.PublicKey
		for _, s := range strings.Split(f.one["signer"], ",") {
			k, err := peerkey.ParsePublicKey(s)
			if err != nil {
				return machinelist.Verifier{}, false, fmt.Errorf("--signer: %w", err)
			}
			pins = append(pins, k)
		}
		v := machinelist.Verifier{Fleet: f.one["fleet"], Signers: pins}
		if s := f.one["min-seq"]; s != "" {
			n, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				return v, false, fmt.Errorf("--min-seq=%s is not a number", s)
			}
			v.MinSeq = n
		}
		return v, true, nil
	}
	cfgPath := f.one["config"]
	if cfgPath == "" {
		cfgPath = getenv("FLEET_CONFIG")
	}
	if cfgPath == "" {
		return machinelist.Verifier{}, false, nil
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return machinelist.Verifier{}, false, err
	}
	if cfg.MachineList == nil || cfg.MachineList.Signer == "" {
		return machinelist.Verifier{}, false, errors.New("the config has no machineList block with a pinned signer")
	}
	pins, err := cfg.MachineList.pinned()
	if err != nil {
		return machinelist.Verifier{}, false, err
	}
	v := machinelist.Verifier{Fleet: cfg.MachineList.Fleet, Signers: pins}
	if dir := getenv("FLEET_STATE_DIR"); dir != "" {
		if v.MinSeq, err = machinelist.ReadSeq(dir); err != nil {
			return v, false, err
		}
	}
	return v, true, nil
}

func listVerify(f listFlags, getenv func(string) string, stdout io.Writer) error {
	if len(f.pos) != 1 {
		return errors.New("verify takes one file")
	}
	v, ok, err := pinsFor(f, getenv)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("nothing to verify against: pass --fleet and --signer, or --config=PATH with a machineList block")
	}
	raw, err := os.ReadFile(f.pos[0])
	if err != nil {
		return err
	}
	got, err := machinelist.Verify(raw, v)
	if err != nil {
		return err
	}
	if _, err := machinePrincipals(got.Document); err != nil {
		return err
	}
	if f.one["json"] == "true" {
		return writeJSON(stdout, map[string]any{
			"verified": true, "fleet": got.Document.Fleet, "seq": got.Document.Seq,
			"fingerprint": peerkey.Fingerprint(got.Signer), "machines": len(got.Document.Machines),
			"recovery": got.Recovery,
		})
	}
	fmt.Fprintf(stdout, "ok: fleet %q seq %d signed by %s, %d machine(s)\n",
		got.Document.Fleet, got.Document.Seq, peerkey.Fingerprint(got.Signer), len(got.Document.Machines))
	if got.Recovery {
		fmt.Fprintln(stdout, "note: signed by the recovery key; pin it as the signer")
	}
	return nil
}

func listShow(f listFlags, getenv func(string) string, stdout io.Writer) error {
	if len(f.pos) != 1 {
		return errors.New("show takes one file")
	}
	raw, err := os.ReadFile(f.pos[0])
	if err != nil {
		return err
	}
	env, doc, err := machinelist.Decode(raw)
	if err != nil {
		return err
	}
	state, why := "not-verified", "nothing to verify against"
	if v, ok, perr := pinsFor(f, getenv); perr != nil {
		why = perr.Error()
	} else if ok {
		if _, verr := machinelist.Verify(raw, v); verr != nil {
			state, why = "refused", verr.Error()
		} else {
			state, why = "verified", ""
		}
	}
	if f.one["json"] == "true" {
		out := map[string]any{"signature": map[string]string{"status": state, "detail": why}, "document": doc}
		if k, err := peerkey.ParsePublicKey(env.Signer); err == nil {
			out["signedBy"] = map[string]string{"publicKey": env.Signer, "fingerprint": peerkey.Fingerprint(k)}
		}
		return writeJSON(stdout, out)
	}
	status := state
	switch state {
	case "not-verified":
		status = "NOT VERIFIED (" + why + ")"
	case "refused":
		status = "REFUSED: " + why
	}
	fmt.Fprintf(stdout, "signature: %s\n", status)
	fmt.Fprintf(stdout, "fleet:     %s\nseq:       %d\nissued:    %s\n", doc.Fleet, doc.Seq, doc.IssuedAt)
	if k, err := peerkey.ParsePublicKey(env.Signer); err == nil {
		fmt.Fprintf(stdout, "signed by: %s (%s)\n", env.Signer, peerkey.Fingerprint(k))
	}
	fmt.Fprintf(stdout, "signers:   %s\n", strings.Join(doc.Signers, ", "))
	if doc.NextSigner != "" {
		fmt.Fprintf(stdout, "next:      %s\n", doc.NextSigner)
	}
	fmt.Fprintf(stdout, "machines:  %d\n", len(doc.Machines))
	for _, m := range doc.Machines {
		k, _ := peerkey.ParsePublicKey(m.PublicKey)
		fmt.Fprintf(stdout, "  %-20s key %s  grants [%s]\n", m.ID, peerkey.Fingerprint(k), strings.Join(m.Grants, " "))
		for _, a := range m.Addresses {
			fmt.Fprintf(stdout, "  %-20s   %s\n", "", a)
		}
	}
	fmt.Fprintf(stdout, "issuers:   %d\n", len(doc.Issuers))
	for _, is := range doc.Issuers {
		k, _ := peerkey.ParsePublicKey(is.PublicKey)
		fmt.Fprintf(stdout, "  %-20s key %s\n", is.ID, peerkey.Fingerprint(k))
	}
	return nil
}

// listDoctorRow is `muster doctor`'s account of the list.
func listDoctorRow(o listOutcome, base []peerEntry, handPrincipals []service.Principal) doctorRow {
	row := doctorRow{ID: "machine-list"}
	switch {
	case o.mode == listModeOff:
		row.Status, row.Summary = statusSkip, "no machine list configured"
	case o.err != nil && o.mode == listModeOnly:
		row.Status, row.Summary = statusFail, "the machine list does not verify — the service refuses to start (mode only)"
		row.Detail = o.err.Error()
	case o.err != nil:
		row.Status, row.Summary = statusWarn, fmt.Sprintf("the machine list does not verify (mode %s)", o.mode)
		row.Detail = o.err.Error()
		if o.mode == listModePrefer {
			row.Detail += "; the hand-written peers are used unchanged"
		}
	default:
		row.Status = statusPass
		if o.verified.Recovery {
			row.Status = statusWarn
		}
		row.Summary = o.describe()
		if o.mode == listModeShadow {
			if diff := o.shadowDiff(base); len(diff) > 0 {
				row.Detail = "shadow changes nothing; prefer/only would change:\n" + strings.Join(diff, "\n")
			} else {
				row.Detail = "shadow changes nothing; the list and the config agree"
			}
		}
	}
	if o.mode != listModeOff {
		held, lapsed := localGrantNotes(o, handPrincipals)
		var notes []string
		if len(held) > 0 {
			notes = append(notes, "local-only grants an operator wrote here, which a list cannot give: "+strings.Join(held, ", "))
		}
		if len(lapsed) > 0 {
			notes = append(notes, "these local-only grants are NOT carried over to the listed machine(s) "+strings.Join(lapsed, ", ")+
				", whose key in the list differs from the one the config names: re-grant them with the key the list now gives them")
			if row.Status == statusPass {
				row.Status = statusWarn
			}
		}
		if len(notes) > 0 {
			if row.Detail != "" {
				row.Detail += "\n"
			}
			row.Detail += strings.Join(notes, "\n")
		}
	}
	return row
}

// localGrantNotes says which local-only grants an operator wrote under the config,
// and which of them a prefer or only list would strip because the list gives that
// machine a different key than the config names (muster #352, extended to every
// local grant by #502). A listed machine keeps them when the key matches; a key
// rotation in the list lets them lapse, the safe direction.
func localGrantNotes(o listOutcome, hand []service.Principal) (held, lapsed []string) {
	listed := map[string]service.Principal{}
	for _, p := range o.principals {
		listed[p.Name] = p
	}
	for _, h := range hand {
		gs := localGrantsOf(h)
		if len(gs) == 0 {
			continue
		}
		held = append(held, h.Name+" ("+localGrantList(gs)+")")
		if o.verified == nil || !o.active() {
			continue
		}
		lp, ok := listed[h.Name]
		if !ok || fleet.MachineId(h.Name) == o.self {
			continue
		}
		// Name every grant this machine lapses, in the same `name (grant, grant)`
		// form the held note uses, so the warning says which grants an operator
		// must re-grant, not only that something lapsed (the owner's ruling on
		// #502). The rule is all-or-nothing — a match keeps all, a rotated key
		// drops all — so the difference is every grant in gs.
		kept := carriesLocalGrants(h, lp)
		var missed []service.Grant
		for _, g := range gs {
			if !slices.Contains(kept, g) {
				missed = append(missed, g)
			}
		}
		if len(missed) > 0 {
			lapsed = append(lapsed, h.Name+" ("+localGrantList(missed)+")")
		}
	}
	sort.Strings(held)
	sort.Strings(lapsed)
	return held, lapsed
}

// localGrantList renders grants for a doctor note, comma-separated.
func localGrantList(gs []service.Grant) string {
	names := make([]string, len(gs))
	for i, g := range gs {
		names[i] = string(g)
	}
	return strings.Join(names, ", ")
}
