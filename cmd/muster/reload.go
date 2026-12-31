package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/machinelist"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/service"
)

// Live reload of principals and peers (muster #347).
//
// Enrolling a client, changing a grant, revoking one, or adding a peer used to
// mean a restart, and a restart drops every other client's open streams. The
// service now watches the config file it was started from and applies the two
// things that are tables — who may call it, and who it may call — to the running
// instance.
//
// # The rules the reload keeps
//
//   - All or nothing. The file is parsed and checked in full, every new peer
//     driver is built, and only then is anything swapped in. A file that fails
//     any step leaves the last good table in force and says why; there is no
//     state in which half a file is live.
//   - Only the two tables move. Every other setting in the file is read once at
//     startup, so a file that changes one of them is REFUSED, naming it, rather
//     than half-applied or silently ignored: running with a table the file no
//     longer describes would be the worse surprise. Bind addresses and the state
//     directory come from the environment, which an edit to this file cannot
//     change at all.
//   - A revoked credential loses its open streams and nobody else does.
//   - The owner-signed machine list is watched too (muster #354), by its own
//     contents. A list replaces the one in force only if it verifies and its
//     sequence is higher; any other list is refused as a whole and the last good
//     one stays. Where the list is and who signs it stay restart-only.
//
// The trigger is the file itself, polled by content (so an atomic replace that
// keeps the modification time is still seen), plus SIGHUP for an operator who
// wants it applied now. `muster principal add` already writes atomically, so the
// poll can never read a half-written table.

const (
	// reloadPollInterval is how often the file is checked. The check is a read and
	// a hash of a small file.
	reloadPollInterval = 2 * time.Second

	// reloadStatusFile is where the running service records what it last did with
	// the file, for `muster doctor` (which runs in another process).
	reloadStatusFile = "config-reload.json"
)

// reloadStatus is the record `muster doctor` reads.
type reloadStatus struct {
	// AppliedHash identifies the file contents the service is running on.
	AppliedHash string `json:"appliedHash"`
	AppliedAt   string `json:"appliedAt"`
	// AppliedReason is what applied it: "start" when the service came up on this
	// file (muster #370), otherwise the reload's trigger ("file changed", "SIGHUP").
	AppliedReason string `json:"appliedReason,omitempty"`
	// RefusedHash identifies the contents last refused, with Error saying why.
	// Empty when the file on disk is the applied one.
	RefusedHash string `json:"refusedHash,omitempty"`
	RefusedAt   string `json:"refusedAt,omitempty"`
	Error       string `json:"error,omitempty"`

	// The owner-signed machine list is watched on its own (muster #354): a new
	// list can be applied, or refused, while the config file is untouched.
	// ListAppliedHash identifies the list file the service is running on.
	ListAppliedHash string `json:"listAppliedHash,omitempty"`
	ListAppliedSeq  uint64 `json:"listAppliedSeq,omitempty"`
	ListAppliedAt   string `json:"listAppliedAt,omitempty"`
	// ListRefusedHash identifies the list last refused, with ListError saying why.
	// The last good list stays in force. Empty when the list on disk is the one in use.
	ListRefusedHash string `json:"listRefusedHash,omitempty"`
	ListRefusedAt   string `json:"listRefusedAt,omitempty"`
	ListError       string `json:"listError,omitempty"`
}

func contentHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// reloadAppliedLine is the line a principal subcommand prints about a running
// service after rewriting the config (muster #590). The service refuses a file
// whole when a restart-only key differs, so while the file on disk is the one it
// refused, this edit will be refused too and the live tables stay frozen. That
// is said at the edit, with the refusal's own reason (which names the
// restart-only keys), not only in `muster doctor`. rawBefore is the config as it
// was before the edit; stateDir is FLEET_STATE_DIR.
func reloadAppliedLine(stateDir string, rawBefore []byte) string {
	const applies = "a running service applies this within seconds, without a restart; `muster doctor` (row config.reload) says whether it did\n"
	if stateDir == "" {
		return applies
	}
	rawStatus, err := os.ReadFile(filepath.Join(stateDir, reloadStatusFile))
	if err != nil {
		return applies
	}
	var st reloadStatus
	if err := json.Unmarshal(rawStatus, &st); err != nil {
		return applies
	}
	if st.Error == "" || st.RefusedHash == "" || contentHash(rawBefore) != st.RefusedHash {
		return applies
	}
	return "warning: the running service refused the config file on disk and will not apply this edit either; " +
		"principal and peer edits stay frozen until the file is fixed or the service restarts: " + st.Error + "\n"
}

// peerBuilder makes the driver for one peer. It is the startup code that used to
// sit inline in main, moved so a reload builds peers exactly the way a start does.
type peerBuilder struct {
	self     fleet.MachineId
	stateDir string
	// token is FLEET_TOKEN, presented on the capability probe.
	token     string
	selfBuild fleet.Build

	mu     sync.Mutex
	signer *peerkey.Signer
}

func (b *peerBuilder) signerFor() (*peerkey.Signer, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.signer == nil {
		s, err := openMachineSigner(b.stateDir, b.self)
		if err != nil {
			return nil, err
		}
		b.signer = s
	}
	return b.signer, nil
}

// peerSpec is everything that decides how a peer driver is built; two equal
// specs mean the running driver already is the one a reload would make.
type peerSpec struct {
	URLs  []string
	Auth  string
	Token string
}

func specFor(pe peerEntry, cfg *fileConfig) peerSpec {
	auth := pe.auth
	if auth == "" {
		auth = cfg.peerAuthFor(pe.machine)
	}
	spec := peerSpec{URLs: pe.urls, Auth: auth}
	if auth != peerAuthKey && cfg != nil {
		if tok, ok := cfg.peerTokenFor(pe.machine); ok {
			spec.Token = tok
		}
	}
	return spec
}

func (b *peerBuilder) build(pe peerEntry, spec peerSpec) (*remote.Driver, error) {
	if pe.machine == b.self {
		return nil, fmt.Errorf("peer %q is this machine; fan-out is one hop and peers never recurse", pe.machine)
	}
	// The driver gets this machine's own credential on that peer (a key or a
	// token) when there is one: it then authenticates as this machine and the
	// caller travels as an assertion. With neither it forwards the caller's
	// credential and holds none of its own (§13, ADR 860). WithSelf lets the
	// probe ask the peer whether it lists this machine back (muster #154).
	opts := []remote.Option{remote.WithDeadline(3 * time.Second), remote.WithSelf(b.self)}
	switch {
	case spec.Auth == peerAuthKey:
		// This machine signs its requests to that peer (muster #350): no token,
		// nothing reusable on the wire. One key serves every key peer.
		signer, err := b.signerFor()
		if err != nil {
			return nil, fmt.Errorf("peer %q authenticates by key: %w", pe.machine, err)
		}
		opts = append(opts, remote.WithSigner(signer))
	case spec.Token != "":
		opts = append(opts, remote.WithIdentity(spec.Token))
	}
	// More than one address: the first is the ordinary one, the rest are tried
	// only when it cannot be connected to (#335).
	if len(spec.URLs) > 1 {
		opts = append(opts, remote.WithFallbackURLs(spec.URLs[1:]...))
	}
	return remote.New(pe.machine, spec.URLs[0], opts...), nil
}

// announce learns the peer's declared deadline so this driver does not abandon
// calls the peer would have completed (§14 D7), and says out loud when the two
// builds differ. Best effort: a peer that is down stays configured (§5.7).
func (b *peerBuilder) announce(p *remote.Driver, m fleet.MachineId) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := p.RefreshCapabilities(ctx, fleet.Request{
			Caller: fleet.Caller{Principal: "system:self", Credential: b.token},
		}); err != nil {
			// The error can carry the peer's own message (muster #759).
			log.Printf("muster: peer %s capabilities unknown for now: %s", m, logtext.Text(err.Error(), logPeerTextMax))
			return
		}
		log.Printf("muster: peer %s deadline learned: %dms", m, p.Capabilities().DeadlineMs)

		// Version skew, said out loud. SameAs deliberately refuses to call unknown
		// or dirty builds equal, so this warns in the cases where a comparison
		// cannot be trusted rather than staying quiet about them.
		if why := b.selfBuild.DifferenceFrom(p.Build()); why != "" {
			log.Printf("muster: NOTE peer %s build %s vs ours %s — %s; "+
				"a disagreement between these two may be skew rather than a bug",
				m, logtext.Field(p.Build().Short()), b.selfBuild.Short(), why)
		}
	}()
}

type appliedPeer struct {
	spec peerSpec
	drv  *remote.Driver
}

// reloader applies the config file's principals and peers to a running service.
type reloader struct {
	path    string
	getenv  func(string) string
	self    fleet.MachineId
	svc     *service.Service
	table   *service.PrincipalTable
	builder *peerBuilder
	// token is FLEET_TOKEN, which decides the service's own peer credential.
	token string
	// listOut is the machine list in force: the one read at startup, then the last
	// one a reload verified and applied. A list is a signed document with its own
	// anti-rollback sequence, so a reload replaces it only with a list that
	// verifies and carries a higher sequence (muster #354).
	listOut listOutcome
	// seenList identifies the list file contents already looked at, applied or
	// refused. Empty means "the one listOut was read from".
	seenList string
	// statusDir is where the status file goes; empty means none is written.
	statusDir string

	mu       sync.Mutex
	applied  *fileConfig
	lastHash string
	// appliedHash is the hash of the config contents in force; lastHash also moves
	// when a file is refused.
	appliedHash string
	peers       map[fleet.MachineId]appliedPeer
}

// setPeers registers the peers a start (or a reload) resolved, building every
// driver before registering any. At startup an error is fatal; at reload it
// leaves the running peer set as it was.
func (rl *reloader) planPeers(list []peerEntry, cfg *fileConfig) (build map[fleet.MachineId]appliedPeer, keep map[fleet.MachineId]bool, err error) {
	build = map[fleet.MachineId]appliedPeer{}
	keep = map[fleet.MachineId]bool{}
	for _, pe := range list {
		spec := specFor(pe, cfg)
		if cur, ok := rl.peers[pe.machine]; ok && reflect.DeepEqual(cur.spec, spec) {
			keep[pe.machine] = true
			continue
		}
		drv, berr := rl.builder.build(pe, spec)
		if berr != nil {
			for _, made := range build {
				made.drv.Shutdown()
			}
			return nil, nil, berr
		}
		build[pe.machine] = appliedPeer{spec: spec, drv: drv}
		keep[pe.machine] = true
	}
	return build, keep, nil
}

// commitPeers swaps a plan in and reports what changed.
func (rl *reloader) commitPeers(build map[fleet.MachineId]appliedPeer, keep map[fleet.MachineId]bool) (added, replaced, removed []string, err error) {
	for m, ap := range build {
		old, existed := rl.peers[m]
		if rerr := rl.svc.RegisterPeerDriver(m, ap.drv); rerr != nil {
			err = fmt.Errorf("registering peer %q: %w", m, rerr)
			continue
		}
		rl.peers[m] = ap
		rl.builder.announce(ap.drv, m)
		if existed {
			old.drv.Shutdown()
			replaced = append(replaced, string(m))
		} else {
			added = append(added, string(m))
		}
	}
	for m, old := range rl.peers {
		if keep[m] {
			continue
		}
		rl.svc.UnregisterPeerDriver(m)
		old.drv.Shutdown()
		delete(rl.peers, m)
		removed = append(removed, string(m))
	}
	sort.Strings(added)
	sort.Strings(replaced)
	sort.Strings(removed)
	return added, replaced, removed, err
}

// startPeers is the startup registration, logging the way a start always has.
func (rl *reloader) startPeers(list []peerEntry, cfg *fileConfig) error {
	build, keep, err := rl.planPeers(list, cfg)
	if err != nil {
		return err
	}
	if _, _, _, err := rl.commitPeers(build, keep); err != nil {
		return err
	}
	for _, pe := range list {
		log.Printf("muster: peer %s configured", pe.machine)
	}
	return nil
}

// restartOnly names the settings in next that differ from the running config and
// cannot take effect without a restart.
func restartOnly(running, next *fileConfig) []string {
	var out []string
	check := func(name string, a, b any) {
		if !reflect.DeepEqual(a, b) {
			out = append(out, name)
		}
	}
	check("trustRoots", running.TrustRoots, next.TrustRoots)
	check("defaultRuntime", running.DefaultRuntime, next.DefaultRuntime)
	check("sessionEnv", running.SessionEnv, next.SessionEnv)
	// The credential rule (#458) is handed to the opencode driver once, at start, so a
	// live edit would read as applied while every session kept the old choice.
	check("providerCredentials", running.ProviderCredentials, next.ProviderCredentials)
	// The create policy (#509) is handed to the service once, at start, so a live edit
	// would read as applied while every create kept the old decision.
	check("createPolicy", running.CreatePolicy, next.CreatePolicy)
	// The machine-wide sleep bounds (#1026) are handed to the service once, at
	// start, so a live edit would read as applied while every create and the
	// sleep route kept the old bounds.
	check("sleep", running.Sleep, next.Sleep)
	check("opencode", running.Opencode, next.Opencode)
	// The codex runtime (#911) is built once, at start.
	check("codex", running.Codex, next.Codex)
	// So are the Agent Client Protocol runtimes (#892).
	check("acp", running.ACP, next.ACP)
	check("models", running.Models, next.Models)
	check("efforts", running.Efforts, next.Efforts)
	check("maxInputBytes", running.MaxInputBytes, next.MaxInputBytes)
	// Compare what the setting MEANS, not what the file wrote: an absent key and an
	// explicit true are the same gate (#275), so adding or dropping the key must
	// not read as a change that needs a restart.
	check("gateRemoteControlInput", running.gatesRemoteControlInput(), next.gatesRemoteControlInput())
	// The status line opt-in (#577) is handed to the driver once, at start.
	check("statusLinePlanLimits", running.statusLinePlanLimitsOn(), next.statusLinePlanLimitsOn())
	check("closedRetentionDays", running.ClosedRetentionDays, next.ClosedRetentionDays)
	check("inputAuditRetentionDays", running.InputAuditRetentionDays, next.InputAuditRetentionDays)
	check("deferredExpiryHours", running.DeferredExpiryHours, next.DeferredExpiryHours)
	// The message bound (#750) is handed to the service once, at start. Compared
	// by meaning: an absent key and an explicit 20 are the same bound.
	check("sessionMessagesPerHour", running.sessionMessagesPerHour(), next.sessionMessagesPerHour())
	// The resume settings (muster #623) are handed to the service once, at
	// start. Compared by meaning: an absent object and an explicit "off" with
	// the default text are the same.
	runningMode, runningText := running.quotaResume()
	nextMode, nextText := next.quotaResume()
	check("quota", []string{string(runningMode), runningText}, []string{string(nextMode), nextText})
	// The list of key files (#565) is handed to the service once, at start; the
	// files themselves are re-read, but which files is not.
	check("humanProof", running.HumanProof, next.HumanProof)
	// The relay mode (#566) is handed to the service once, at start; a live edit
	// would read as applied while every input kept the old decision. Compared by
	// meaning: an absent key and an explicit "grant" are the same mode.
	check("humanRelay", running.humanRelayProofOnly(), next.humanRelayProofOnly())
	check("accountChanged", running.continuesAccountChanged(), next.continuesAccountChanged())
	// The profiling endpoint (#450) is wired into the mux at start, so an edit that
	// flipped it would otherwise read as applied while changing nothing. Compared
	// by meaning: the key written false and the key absent are the same switch.
	check("profilingEndpoint", running.ProfilingEndpoint, next.ProfilingEndpoint)
	// The record switch (#441) is read at start like the profiling one: it is
	// copied into the service's config once, so a live edit would read as applied
	// while changing nothing.
	check("refuseRecordReads", running.RefuseRecordReads, next.RefuseRecordReads)
	// The per-session credential store (#637) is opened once and handed to the
	// drivers and the service at start, so an edit that flipped it would read as
	// applied while every create either minted nothing or kept the old store.
	check("sessionCredentials", running.SessionCredentials, next.SessionCredentials)
	check("machineList", running.MachineList, next.MachineList)
	return out
}

// principalDiff summarizes two principal tables for the log: names only, never a
// credential.
func principalDiff(before, after []service.Principal) (added, removed, changed []string) {
	prev := map[string]service.Principal{}
	for _, p := range before {
		prev[p.Name] = p
	}
	seen := map[string]bool{}
	for _, p := range after {
		seen[p.Name] = true
		old, ok := prev[p.Name]
		switch {
		case !ok:
			added = append(added, p.Name)
		case old.Token != p.Token || !bytes.Equal(old.PublicKey, p.PublicKey) || !reflect.DeepEqual(old.Grants, p.Grants) ||
			old.LocalOnly() != p.LocalOnly() || !reflect.DeepEqual(old.HumanRelayFor, p.HumanRelayFor) || old.Kind != p.Kind:
			changed = append(changed, p.Name)
		}
	}
	for _, p := range before {
		if !seen[p.Name] {
			removed = append(removed, p.Name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(changed)
	return
}

// listFileHash identifies the machine list file as it is on disk now, or "" when
// the running config does not use a list (mode off, or no block).
func (rl *reloader) listFileHash() string {
	ml := rl.applied.MachineList
	if ml == nil || ml.mode() == listModeOff || ml.Path == "" {
		return ""
	}
	raw, err := os.ReadFile(ml.Path)
	if err != nil {
		return "unreadable:" + err.Error()
	}
	return contentHash(raw)
}

func (rl *reloader) seenListHash() string {
	if rl.seenList != "" {
		return rl.seenList
	}
	return rl.listOut.rawHash
}

// check reads the config file and the machine list file and, if either differs
// from the last it looked at, tries to apply it. reason is for the log ("poll"
// is quiet unless something happens).
func (rl *reloader) check(reason string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.appliedHash == "" {
		rl.appliedHash = rl.lastHash
	}

	raw, err := os.ReadFile(rl.path)
	if err != nil {
		// A file briefly absent between an editor's unlink and rename is not news;
		// one that stays absent is, once.
		h := "unreadable:" + err.Error()
		if h != rl.lastHash {
			rl.lastHash = h
			rl.refuse(h, fmt.Errorf("cannot read %s: %w", filepath.Base(rl.path), err), reason)
		}
		return
	}
	hash := contentHash(raw)
	cfgChanged := hash != rl.lastHash
	listHash := rl.listFileHash()
	listChanged := listHash != rl.seenListHash()
	if !cfgChanged && !listChanged {
		if reason == "SIGHUP" {
			log.Printf("muster: config reload (%s): the file is unchanged", reason)
		}
		return
	}
	rl.lastHash = hash

	if err := rl.apply(raw, hash, reason, cfgChanged, listHash); err != nil {
		rl.refuse(hash, err, reason)
	}
}

func (rl *reloader) refuse(hash string, err error, reason string) {
	log.Printf("muster: config reload (%s) REFUSED, keeping the last good principals and peers: %v", reason, err)
	st := rl.readStatus()
	st.RefusedHash, st.RefusedAt, st.Error = hash, time.Now().UTC().Format(time.RFC3339), err.Error()
	rl.writeStatus(st)
}

// candidateList reads and verifies the list file now on disk against the
// pinned signer and the highest sequence accepted. A list is replaced only by a
// list with a HIGHER sequence than the one in force: an equal sequence with
// different bytes is refused too, since two documents cannot both be "the list
// at seq N" (muster #354).
func (rl *reloader) candidateList(cfg *fileConfig) (listOutcome, error) {
	cand := loadMachineList(cfg, rl.statusDir, rl.self)
	if cand.err != nil {
		return cand, redactErr(cand.err, cfg.MachineList.Path)
	}
	if cur := rl.listOut.verified; cur != nil {
		hi, err := rl.highestAccepted()
		if err != nil {
			return cand, err
		}
		if cand.verified.Document.Seq <= hi {
			return cand, fmt.Errorf("machine list: sequence %d is not higher than the list in force (%d); a rollback or a re-sign at the same sequence is refused",
				cand.verified.Document.Seq, hi)
		}
	}
	return cand, nil
}

// highestAccepted is the one number a list's sequence is measured against: the
// higher of the mark prefer and only record in the state directory and the
// sequence of the list in force, in any mode (shadow records no mark). The file
// reload and a pushed list (acceptPushed, muster #352) both use it, so they can
// never disagree about whether a list is newer. The caller holds rl.mu.
//
// With a list in force the two numbers agree, since the list in force verified
// against the mark; they differ only when NO list is in force (the start found
// the file missing or refused). There a hand-placed file equal to the mark is
// still taken by the reload, which is the restore-from-backup path, and a push
// of that sequence is refused: a push replaces, it does not restore.
func (rl *reloader) highestAccepted() (uint64, error) {
	var hi uint64
	if rl.statusDir != "" {
		n, err := machinelist.ReadSeq(rl.statusDir)
		if err != nil {
			return 0, err
		}
		hi = n
	}
	if cur := rl.listOut.verified; cur != nil && cur.Document.Seq > hi {
		hi = cur.Document.Seq
	}
	return hi, nil
}

// apply applies the config (when cfgChanged) and the machine list (when it
// changed) to the running service. The error it returns refuses the config as a
// whole; a machine list that is refused is recorded on its own and the last
// good list stays, so a bad list never blocks an unrelated principal edit.
func (rl *reloader) apply(raw []byte, hash, reason string, cfgChanged bool, listHash string) error {
	next := rl.applied
	if cfgChanged {
		var err error
		next, err = parseConfig(rl.path, raw)
		if err != nil {
			return redactErr(err, rl.path)
		}
		if names := restartOnly(rl.applied, next); len(names) > 0 {
			// "Only a restart applies" reads as "a restart will apply it". Say whether
			// that is true: the refusal is the message the operator reads before
			// restarting, and a restart onto a file that does not start is a
			// crash-loop under a process manager (muster #366).
			verdict := "; the file passes start-up validation"
			if serr := startupCheck(next, rl.getenv); serr != nil {
				verdict = ", and a restart would fail: " + redactErr(serr, rl.path).Error()
			}
			return fmt.Errorf("the file changes %s, which only a restart applies%s; "+
				"nothing from this edit was applied, including its principals and peers",
				strings.Join(names, ", "), verdict)
		}
	}
	basePrincipals, err := next.principals()
	if err != nil {
		return err
	}
	handPeers, err := resolvePeers(rl.getenv("FLEET_PEERS"), next)
	if err != nil {
		return fmt.Errorf("bad peer list: %w", err)
	}

	// The list: a candidate if the file changed, else the one in force. Anything
	// wrong with a candidate falls back to the list in force and is reported as
	// the list's own refusal.
	listOut := rl.listOut
	listChanged := listHash != rl.seenListHash()
	var listRefusal error
	if listChanged {
		cand, lerr := rl.candidateList(next)
		if lerr != nil {
			listRefusal = lerr
		} else {
			listOut = cand
		}
	}
	plan := func(lo listOutcome) (map[fleet.MachineId]appliedPeer, map[fleet.MachineId]bool, error) {
		return rl.planPeers(lo.peers(handPeers), next)
	}
	build, keep, err := plan(listOut)
	if err != nil && listOut.verified != rl.listOut.verified {
		// The new list's peers cannot be built (say, a key peer with no signing
		// key here): the list is refused, and the config edit still applies over
		// the list in force.
		listRefusal = fmt.Errorf("machine list: %w", err)
		listOut = rl.listOut
		build, keep, err = plan(listOut)
	}
	if err != nil {
		return err
	}
	if listChanged && listRefusal == nil {
		// The sequence is recorded as the last step that can fail, so a list that
		// was going to be refused never moves the rollback guard.
		if cerr := listOut.commit(); cerr != nil {
			listRefusal = fmt.Errorf("recording the machine list sequence: %w", cerr)
			for _, made := range build {
				made.drv.Shutdown()
			}
			listOut = rl.listOut
			if build, keep, err = plan(listOut); err != nil {
				return err
			}
		}
	}

	rl.swapIn(reason, next, hash, basePrincipals, handPeers, listOut, build, keep, cfgChanged, listChanged, listHash, listRefusal)
	return nil
}

// swapIn puts a plan into force: the principal table, the peers, the list. It is
// the tail of apply, where nothing can refuse any more, and it is shared with a
// pushed list (acceptPushed) so there is ONE path by which a list goes into force
// (muster #352). The caller holds rl.mu and has built every driver in build.
//
// cfgChanged says whether next is a new config (and so whether the config's own
// status moves); listChanged says whether listOut is a candidate list, and
// listRefusal that the candidate was refused and the list in force stays.
func (rl *reloader) swapIn(reason string, next *fileConfig, hash string, basePrincipals []service.Principal, handPeers []peerEntry,
	listOut listOutcome, build map[fleet.MachineId]appliedPeer, keep map[fleet.MachineId]bool,
	cfgChanged, listChanged bool, listHash string, listRefusal error) {

	// Everything that can fail has passed: from here on nothing refuses.
	principals := listOut.principalsFor(basePrincipals, handPeers)
	before := rl.table.Snapshot()
	oldCred := peerCredential(rl.token, rl.applied, rl.self)
	newCred := peerCredential(rl.token, next, rl.self)
	if oldCred != newCred {
		rl.svc.SetPeerCredential(newCred)
	}
	added, replaced, removed, perr := rl.commitPeers(build, keep)
	if perr != nil {
		// RegisterPeerDriver only refuses a driver that cannot describe itself,
		// which a remote driver always can; if it ever happens the table must
		// still agree with what is registered, so carry on and say so.
		log.Printf("muster: config reload: %v", perr)
	}
	closed := rl.table.Replace(principals)
	if len(added)+len(replaced)+len(removed) > 0 || oldCred != newCred {
		rl.svc.PeersChanged()
	}
	rl.applied = next
	rl.listOut = listOut
	if listChanged {
		rl.seenList = listHash
	}

	pAdded, pRemoved, pChanged := principalDiff(before, principals)
	log.Printf("muster: config reloaded (%s): principals +%v -%v ~%v; peers +%v -%v ~%v",
		reason, pAdded, pRemoved, pChanged, added, removed, replaced)
	for name, n := range closed {
		log.Printf("muster:   closed %d open stream(s) of %q: its credential is no longer accepted", n, name)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	st := rl.readStatus()
	if cfgChanged {
		rl.appliedHash = hash
		st.AppliedHash, st.AppliedAt, st.AppliedReason = hash, now, reason
		st.RefusedHash, st.RefusedAt, st.Error = "", "", ""
	}
	switch {
	case listRefusal != nil:
		log.Printf("muster: machine list reload (%s) REFUSED, keeping the last good list: %v", reason, listRefusal)
		st.ListRefusedHash, st.ListRefusedAt, st.ListError = listHash, now, listRefusal.Error()
	case listChanged:
		log.Printf("muster: machine list reloaded (%s): %s", reason, listOut.describe())
		if listOut.mode == listModeShadow {
			for _, line := range listOut.shadowDiff(handPeers) {
				log.Printf("muster:   (shadow, not applied) %s", line)
			}
		}
		st.ListAppliedHash, st.ListAppliedAt = listHash, now
		if listOut.verified != nil {
			st.ListAppliedSeq = listOut.verified.Document.Seq
		}
		st.ListRefusedHash, st.ListRefusedAt, st.ListError = "", "", ""
	}
	if listChanged && listRefusal != nil {
		rl.seenList = listHash
	}
	rl.writeStatus(st)
}

// startupCheck is what a restart onto cfg would meet in the file itself: the
// checks `muster doctor`'s config.load row runs (the principal table, then
// validateConfigExtras — every start-up check that needs only the file and the
// environment, which main.go calls too) and the peer list, each of which stops
// the start. cfg has already been through parseConfig.
//
// It is the doctor's answer, not a second opinion: settings that only the
// running process can judge (is the default runtime's driver registered right
// now) are not in it, and neither does doctor claim them (muster #374).
func startupCheck(cfg *fileConfig, getenv func(string) string) error {
	if _, err := cfg.principals(); err != nil {
		return err
	}
	if err := validateConfigExtras(cfg, getenv); err != nil {
		return err
	}
	if _, err := resolvePeers(getenv("FLEET_PEERS"), cfg); err != nil {
		return fmt.Errorf("bad peer list: %w", err)
	}
	return nil
}

// recordStart writes the status as the service starts: it is running on the file
// it loaded, from now, because it was started rather than reloaded (muster #370).
//
// A restart is how a restart-only edit finally takes effect, and how a refusal is
// resolved; without this the record kept the previous process's applied hash and
// any refusal it had made, and `muster doctor` reported a refusal the restart
// had already answered. The record is written whole, not merged into the old one,
// so nothing the previous process said survives to be believed.
//
// The machine list is recorded the way the start found it: the list it verified
// is the one in force, and one that did not verify (a mode that carries on
// without it) is a refusal, exactly as a reload would have recorded it.
func (rl *reloader) recordStart() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	rl.appliedHash = rl.lastHash
	st := reloadStatus{AppliedHash: rl.appliedHash, AppliedAt: now, AppliedReason: "start"}
	if lo := rl.listOut; lo.mode != listModeOff {
		switch {
		case lo.verified != nil:
			st.ListAppliedHash, st.ListAppliedSeq, st.ListAppliedAt = lo.rawHash, lo.verified.Document.Seq, now
		case lo.err != nil:
			st.ListRefusedHash, st.ListRefusedAt, st.ListError = lo.rawHash, now, lo.err.Error()
		}
	}
	rl.writeStatus(st)
}

func redactErr(err error, path string) error {
	return errors.New(strings.ReplaceAll(err.Error(), path, filepath.Base(path)))
}

func (rl *reloader) readStatus() reloadStatus {
	var st reloadStatus
	if rl.statusDir == "" {
		return st
	}
	if raw, err := os.ReadFile(filepath.Join(rl.statusDir, reloadStatusFile)); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	return st
}

func (rl *reloader) writeStatus(st reloadStatus) {
	if rl.statusDir == "" {
		return
	}
	if st.AppliedHash == "" {
		// The first record a service writes may be about the list or a refusal,
		// before any config edit was applied: the config in force is still known.
		st.AppliedHash, st.AppliedAt = rl.appliedHash, time.Now().UTC().Format(time.RFC3339)
	}
	if err := writeJSONAtomic(filepath.Join(rl.statusDir, reloadStatusFile), st); err != nil {
		log.Printf("muster: recording the reload status: %v", err)
	}
}

// run watches until ctx ends. A SIGHUP applies the file now.
func (rl *reloader) run(ctx context.Context, interval time.Duration) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			rl.check("SIGHUP")
		case <-t.C:
			rl.check("file changed")
		}
	}
}

// checkReloadStatus is the `muster doctor` row for live reload: what the running
// service did with the config file as it is on disk right now.
//
// It reads the status file the service writes, so it describes a service that is
// running, not one that merely could be. No state directory, or no status yet,
// is a skip: there is nothing to compare, and saying "fine" would claim a check
// that did not happen.
func checkReloadStatus(stateDir, cfgPath string) doctorRow {
	row := doctorRow{ID: "config.reload", Refs: []int{347}}
	if stateDir == "" {
		row.Status, row.Summary = statusSkip, "FLEET_STATE_DIR unset — the service has nowhere to record what it did with the config"
		return row
	}
	rawStatus, err := os.ReadFile(filepath.Join(stateDir, reloadStatusFile))
	if err != nil {
		row.Status, row.Summary = statusSkip, "no reload status recorded yet — the service has not started with this state directory"
		return row
	}
	var st reloadStatus
	if err := json.Unmarshal(rawStatus, &st); err != nil {
		row.Status, row.Summary = statusWarn, "the reload status file is unreadable"
		return row
	}
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		row.Status, row.Summary = statusWarn, "the config file cannot be read to compare with what the service applied"
		return row
	}
	on := contentHash(rawCfg)
	switch {
	case on == st.AppliedHash:
		row.Status = statusPass
		row.Summary = "the running service is using the config as it is on disk (applied " + st.AppliedAt + ")"
	case st.Error != "" && on == st.RefusedHash:
		row.Status = statusWarn
		row.Summary = "the running service refused the config on disk and keeps the last good principals and peers; " +
			"principal and peer edits are frozen until the file is fixed or the service restarts"
		row.Detail = st.Error + " (refused " + st.RefusedAt + "; last applied " + st.AppliedAt + ")"
	default:
		row.Status = statusWarn
		row.Summary = "the config on disk is not the one the running service applied"
		row.Detail = "the service checks every " + reloadPollInterval.String() +
			"; if it has been longer, it is not running, or it was started before live reload (restart it once)"
	}

	// The machine list is watched on its own (muster #354): a list the service
	// refused is a warning even when the config itself was applied.
	if cfg, perr := parseConfig(cfgPath, rawCfg); perr == nil && cfg.MachineList != nil && cfg.MachineList.mode() != listModeOff {
		if rawList, lerr := os.ReadFile(cfg.MachineList.Path); lerr == nil &&
			st.ListError != "" && contentHash(rawList) == st.ListRefusedHash {
			detail := st.ListError + " (list refused " + st.ListRefusedAt + "; the last good list stays"
			if st.ListAppliedSeq > 0 {
				detail += fmt.Sprintf(", seq %d", st.ListAppliedSeq)
			}
			detail += ")"
			if row.Status == statusPass {
				row.Status = statusWarn
				row.Summary = "the running service refused the machine list on disk and keeps the last good list"
				row.Detail = detail
			} else {
				row.Detail += "; " + detail
			}
		}
	}
	return row
}
